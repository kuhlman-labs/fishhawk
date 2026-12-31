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
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/precedent"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// TestAPIError_Error pins the apiError.Error() rendering (#1548): a
// non-empty Details map appends a deterministic JSON suffix so callers that
// format the error via %v (e.g. run_children's between-wave transport
// warning) surface the real cause; an empty/nil Details map renders the
// concise form with no "details:" suffix.
func TestAPIError_Error(t *testing.T) {
	t.Run("with details surfaces the allow-listed keys", func(t *testing.T) {
		// Post-#2587 a 5xx body carries only allow-listed structured keys (the
		// raw cause is redacted server-side), so the rendered suffix surfaces
		// those keys — the rendering mechanism itself is unchanged.
		e := &apiError{
			StatusCode: 502,
			Code:       "slice_integration_error",
			Message:    "integrate-wave failed",
			Details:    map[string]any{"run_id": "run-abc"},
		}
		got := e.Error()
		if !strings.Contains(got, "slice_integration_error") {
			t.Errorf("missing code in %q", got)
		}
		if !strings.Contains(got, "details:") {
			t.Errorf("missing details suffix in %q", got)
		}
		if !strings.Contains(got, "run-abc") {
			t.Errorf("details key not surfaced in %q", got)
		}
	})
	t.Run("with error_ref appends the ref", func(t *testing.T) {
		e := &apiError{
			StatusCode: 502,
			Code:       "work_item_filing_failed",
			Message:    "provider could not file the work item",
			ErrorRef:   "req-xyz789",
		}
		got := e.Error()
		if !strings.Contains(got, "error_ref=req-xyz789") {
			t.Errorf("missing error_ref suffix in %q", got)
		}
		if strings.Contains(got, "details:") {
			t.Errorf("no details, but a details suffix rendered: %q", got)
		}
	})
	t.Run("error_ref and details both render", func(t *testing.T) {
		e := &apiError{
			StatusCode: 502,
			Code:       "work_item_filing_failed",
			Message:    "boom",
			Details:    map[string]any{"provider": "github_projects"},
			ErrorRef:   "req-both",
		}
		got := e.Error()
		if !strings.Contains(got, "github_projects") || !strings.Contains(got, "error_ref=req-both") {
			t.Errorf("want both details and error_ref in %q", got)
		}
	})
	t.Run("empty details omits the suffix", func(t *testing.T) {
		e := &apiError{StatusCode: 500, Code: "internal", Message: "boom"}
		got := e.Error()
		if strings.Contains(got, "details:") {
			t.Errorf("empty Details must not render a details suffix: %q", got)
		}
		if got != "fishhawk: HTTP 500 (internal): boom" {
			t.Errorf("unexpected concise render: %q", got)
		}
	})
	t.Run("no code, no details", func(t *testing.T) {
		e := &apiError{StatusCode: 503}
		if got := e.Error(); got != "fishhawk: HTTP 503" {
			t.Errorf("unexpected render: %q", got)
		}
	})
}

// TestCreateCampaign_OperatorAgentBytes_OmittedWhenNil pins the apiClient wire
// contract for the OPTIONAL campaign-level operator_agent override (E25.12 /
// #1451) at the HTTP-body layer, below the tool handler: a nil/empty
// operatorAgent argument omits the field entirely (json.RawMessage + omitempty),
// so a campaign without an override sends NO operator_agent key — the
// byte-identical default where each issue-run inherits its workflow contract.
func TestCreateCampaign_OperatorAgentBytes_OmittedWhenNil(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, err := r.api.CreateCampaign(context.Background(), campaignCreateRequest{Repo: "x/y", EpicRef: "#1"})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if len(fb.createCampaignBody.OperatorAgent) != 0 {
		t.Errorf("operator_agent present on a nil override: %s", fb.createCampaignBody.OperatorAgent)
	}
}

// TestCreateCampaign_OperatorAgentBytes_CarriedVerbatim proves a non-nil
// operatorAgent argument travels in the POST body verbatim as opaque JSON (the
// client does not parse or validate it — the backend is the validation
// authority) and the created Campaign decodes back.
func TestCreateCampaign_OperatorAgentBytes_CarriedVerbatim(t *testing.T) {
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	override := map[string]any{"may_waive": "solo_low"}
	fb.createCampaignResp = Campaign{
		ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "pending", PausePolicy: "pause_campaign",
		OperatorAgent: override,
	}
	r := newResolver(srv, nil)

	got, err := r.api.CreateCampaign(context.Background(), campaignCreateRequest{
		Repo: "x/y", EpicRef: "#25", OperatorAgent: json.RawMessage(`{"may_waive":"solo_low"}`)})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	var sent map[string]any
	if err := json.Unmarshal(fb.createCampaignBody.OperatorAgent, &sent); err != nil {
		t.Fatalf("operator_agent body not valid JSON: %v", err)
	}
	if sent["may_waive"] != "solo_low" {
		t.Errorf("sent operator_agent.may_waive = %v, want solo_low", sent["may_waive"])
	}
	if got.OperatorAgent["may_waive"] != "solo_low" {
		t.Errorf("decoded Campaign.OperatorAgent = %+v", got.OperatorAgent)
	}
}

// TestCreateCampaign_WorkingDir_BodyAndDecode pins the apiClient wire contract
// for the campaign-level checkout binding (E48.87 / #2527) at the HTTP-body
// layer, below the tool handler: a non-empty workingDir argument reaches the
// POST body, an empty one omits the key entirely (omitempty — an unbound
// campaign sends no working_dir), and a Campaign response carrying working_dir
// decodes onto the struct so the binding is visible in every campaign-returning
// tool result.
func TestCreateCampaign_WorkingDir_BodyAndDecode(t *testing.T) {
	const wd = "/Users/op/checkouts/fishhawk"
	fb, srv := newFakeBackend(t)
	fb.createCampaignResp = Campaign{
		ID: uuid.NewString(), Repo: "x/y", EpicRef: "#25", State: "pending",
		PausePolicy: "pause_campaign", WorkingDir: wd,
	}
	r := newResolver(srv, nil)

	got, err := r.api.CreateCampaign(context.Background(), campaignCreateRequest{Repo: "x/y", EpicRef: "#25", WorkingDir: wd})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if fb.createCampaignBody.WorkingDir != wd {
		t.Errorf("POST body working_dir = %q, want %q", fb.createCampaignBody.WorkingDir, wd)
	}
	if got.WorkingDir != wd {
		t.Errorf("decoded Campaign.WorkingDir = %q, want %q", got.WorkingDir, wd)
	}

	// Empty binding → no working_dir key on the wire at all.
	fb2, srv2 := newFakeBackend(t)
	r2 := newResolver(srv2, nil)
	if _, err := r2.api.CreateCampaign(context.Background(), campaignCreateRequest{Repo: "x/y", EpicRef: "#25"}); err != nil {
		t.Fatalf("CreateCampaign (unbound): %v", err)
	}
	if fb2.createCampaignBody.WorkingDir != "" {
		t.Errorf("unbound POST body working_dir = %q, want empty", fb2.createCampaignBody.WorkingDir)
	}
}

// TestCreateCampaign_RunnerKind_BodyAndDecode pins the apiClient wire
// contract for the campaign-level runner kind (#4485): a non-empty value
// reaches the POST body, an empty one omits the key, and a Campaign response
// carrying runner_kind decodes onto the struct.
func TestCreateCampaign_RunnerKind_BodyAndDecode(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.createCampaignResp = Campaign{
		ID: uuid.NewString(), Repo: "acme/widgets", EpicRef: "#25", State: "pending",
		PausePolicy: "pause_campaign", RunnerKind: "local",
	}
	r := newResolver(srv, nil)

	got, err := r.api.CreateCampaign(context.Background(), campaignCreateRequest{Repo: "acme/widgets", EpicRef: "#25", RunnerKind: "local"})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if fb.createCampaignBody.RunnerKind != "local" {
		t.Errorf("POST body runner_kind = %q, want local", fb.createCampaignBody.RunnerKind)
	}
	if got.RunnerKind != "local" {
		t.Errorf("decoded Campaign.RunnerKind = %q, want local", got.RunnerKind)
	}
	body, err := json.Marshal(campaignCreateRequest{Repo: "acme/widgets", EpicRef: "#25"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(body), "runner_kind") {
		t.Errorf("an unrecorded create body carries a runner_kind key: %s", body)
	}
}

// TestStartCampaignItemRun_DecodesRunnerKindResolution: the client decodes the
// 201 body's runner_kind_resolution block (#4485).
func TestStartCampaignItemRun_DecodesRunnerKindResolution(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunResp = StartCampaignItemRunResult{
		RunnerKindResolution: &campaignRunnerKindResolution{RunnerKind: "github_actions", Source: "default"},
	}
	r := newResolver(srv, nil)

	res, err := r.api.StartCampaignItemRun(context.Background(), uuid.New(), "issue:1", "feature_change", "", "", "", false)
	if err != nil {
		t.Fatalf("StartCampaignItemRun: %v", err)
	}
	if res.RunnerKindResolution == nil ||
		*res.RunnerKindResolution != (campaignRunnerKindResolution{RunnerKind: "github_actions", Source: "default"}) {
		t.Errorf("decoded runner_kind_resolution = %+v, want {github_actions default}", res.RunnerKindResolution)
	}
}

// TestCreateCampaign_SatisfiedDependencies_SurviveDecode is the MCP-boundary
// half of the #2953 seam (operator condition 5): a create response carrying a
// satisfied_dependencies block must survive the client decode and reach the tool
// output — not merely be emitted by the server. It drives the REAL startCampaign
// so the field flows all the way into StartCampaignOutput.Campaign.
func TestCreateCampaign_SatisfiedDependencies_SurviveDecode(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.createCampaignResp = Campaign{
		ID: uuid.NewString(), Repo: "x/y", EpicRef: "#25", State: "pending",
		PausePolicy: "pause_campaign",
		SatisfiedDependencies: []campaignSatisfiedDependency{
			{From: 2032, To: 1639, State: "closed", StateReason: "completed"},
		},
	}
	r := newResolver(srv, nil)

	_, out, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	got := out.Campaign.SatisfiedDependencies
	want := campaignSatisfiedDependency{From: 2032, To: 1639, State: "closed", StateReason: "completed"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("decoded Campaign.SatisfiedDependencies = %+v, want [%+v]", got, want)
	}

	// A response with nothing elided decodes to no entries (omitempty on the wire).
	fb2, srv2 := newFakeBackend(t)
	r2 := newResolver(srv2, nil)
	_, out2, err := r2.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err != nil {
		t.Fatalf("startCampaign (no elision): %v", err)
	}
	if len(out2.Campaign.SatisfiedDependencies) != 0 {
		t.Errorf("SatisfiedDependencies = %+v, want none when the response omits the block", out2.Campaign.SatisfiedDependencies)
	}
	_ = fb2
}

// TestFiledWorkItem_DecodesLabelCompleteness pins the MCP-side wire contract
// for the #1616 LOUD label-completeness report: a work-items response carrying
// defaulted_labels + missing_label_namespaces decodes into FiledWorkItem so the
// tool result surfaces them verbatim to the operator.
func TestFiledWorkItem_DecodesLabelCompleteness(t *testing.T) {
	const body = `{"type":"feature","title":"[E22.1] x","number":7,` +
		`"url":"https://example/7","provider":"github_projects",` +
		`"applied_labels":["type:feature","autonomy:medium"],` +
		`"defaulted_labels":["autonomy:medium"],` +
		`"missing_label_namespaces":["area"],"boarded":true,"epic_linked":true,"audited":false}`
	var got FiledWorkItem
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode FiledWorkItem: %v", err)
	}
	if len(got.DefaultedLabels) != 1 || got.DefaultedLabels[0] != "autonomy:medium" {
		t.Errorf("DefaultedLabels = %v, want [autonomy:medium]", got.DefaultedLabels)
	}
	if len(got.MissingLabelNamespaces) != 1 || got.MissingLabelNamespaces[0] != "area" {
		t.Errorf("MissingLabelNamespaces = %v, want [area]", got.MissingLabelNamespaces)
	}
}

// TestRunMirror_DecodesWorkingDir pins the client Run mirror's working_dir json
// tag against the backend's runResponse tag (E66.42 / #2482): the tags must be
// byte-identical or the mirror silently decodes to empty and every inheriting
// verb reverts to demanding the parameter (the #371-class trap). The literal
// key here is the backend's wire tag; a rename on either side breaks this.
func TestRunMirror_DecodesWorkingDir(t *testing.T) {
	const body = `{"id":"11111111-1111-1111-1111-111111111111","repo":"x/y",` +
		`"workflow_id":"feature_change","workflow_sha":"deadbeef","trigger_source":"cli",` +
		`"state":"running","working_dir":"/Users/dev/src/fishhawk",` +
		`"created_at":"2026-08-05T00:00:00Z","updated_at":"2026-08-05T00:00:00Z"}`
	var got Run
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode Run: %v", err)
	}
	if got.WorkingDir != "/Users/dev/src/fishhawk" {
		t.Errorf("Run.WorkingDir = %q, want the decoded binding (json tag mismatch?)", got.WorkingDir)
	}
}

// TestRunMirror_DecodesPredictedRuntimeMinutes pins the client Run mirror's
// predicted_runtime_minutes json tag against the backend's runResponse tag
// (E48.62 / #2489). Same #371-class trap as working_dir above, with a quieter
// failure: a tag mismatch decodes to zero, the derivation silently falls back
// to its elapsed branch, and the poll cadence is merely wrong rather than
// broken. The literal key here is the backend's wire tag.
//
// The omitted case is the mixed-version degrade — an older backend that does
// not emit the key at all — asserted to reach zero (the unstamped state the
// fallback branch handles) rather than any other sentinel.
func TestRunMirror_DecodesPredictedRuntimeMinutes(t *testing.T) {
	const head = `{"id":"11111111-1111-1111-1111-111111111111","repo":"x/y",` +
		`"workflow_id":"feature_change","workflow_sha":"deadbeef","trigger_source":"cli",` +
		`"state":"running",`
	const tail = `"created_at":"2026-08-05T00:00:00Z","updated_at":"2026-08-05T00:00:00Z"}`

	var got Run
	if err := json.Unmarshal([]byte(head+`"predicted_runtime_minutes":115,`+tail), &got); err != nil {
		t.Fatalf("decode Run: %v", err)
	}
	if got.PredictedRuntimeMinutes != 115 {
		t.Errorf("Run.PredictedRuntimeMinutes = %d, want 115 (json tag mismatch?)", got.PredictedRuntimeMinutes)
	}

	var omitted Run
	if err := json.Unmarshal([]byte(head+tail), &omitted); err != nil {
		t.Fatalf("decode Run (key omitted): %v", err)
	}
	if omitted.PredictedRuntimeMinutes != 0 {
		t.Errorf("Run.PredictedRuntimeMinutes = %d, want 0 when the key is omitted", omitted.PredictedRuntimeMinutes)
	}
}

// TestStageMirror_DecodesProgress pins the client Stage mirror's progress json
// tags against the backend stageResponse (#2541). Same #371-class trap as the
// Run mirrors above: a tag that does not byte-match the backend silently
// decodes to nil/zero, the stage-wait projection reports no progress, and the
// operator still sees one bit — the exact failure this issue exists to
// eliminate, shipped green. The literal keys here are the backend's wire tags.
func TestStageMirror_DecodesProgress(t *testing.T) {
	const head = `{"id":"11111111-1111-1111-1111-111111111111",` +
		`"run_id":"22222222-2222-2222-2222-222222222222","sequence":1,"type":"implement",` +
		`"executor":{"kind":"agent","ref":"claude"},"state":"running",`
	const tail = `"created_at":"2026-08-15T00:00:00Z","updated_at":"2026-08-15T00:00:00Z"}`
	const progress = `"progress":{"last_event":"assistant","turns_this_attempt":9,` +
		`"tokens_this_attempt":13402,"reported_at":"2026-08-15T00:00:00Z"},`

	var got Stage
	if err := json.Unmarshal([]byte(head+progress+tail), &got); err != nil {
		t.Fatalf("decode Stage: %v", err)
	}
	if got.Progress == nil {
		t.Fatal("Stage.Progress nil — json tag mismatch (#371 trap)?")
	}
	if got.Progress.LastEvent != "assistant" || got.Progress.TurnsThisAttempt != 9 || got.Progress.TokensThisAttempt != 13402 {
		t.Errorf("Stage.Progress = %+v, want the decoded heartbeat", *got.Progress)
	}

	// Mixed-version degrade: an older backend omits the key → nil, no progress.
	var omitted Stage
	if err := json.Unmarshal([]byte(head+tail), &omitted); err != nil {
		t.Fatalf("decode Stage (key omitted): %v", err)
	}
	if omitted.Progress != nil {
		t.Errorf("Stage.Progress = %+v, want nil when the key is omitted", *omitted.Progress)
	}
}

// TestStageProgress_CrossBoundaryEndToEnd (approval condition 2) carries a
// RUNNER-PRODUCED heartbeat all the way through the real seam chain: HTTP
// ingest -> Postgres persistence -> Stage response serialization -> MCP client
// decode -> StageWaitStatus projection, asserting the operator-visible
// last_event / turns_this_attempt / tokens_this_attempt at the FAR end.
// E1/E2/E3 each cover a segment; this one spans the whole backend path so the
// #371-class silent-nil failure (a json tag drift anywhere along it) cannot ship
// green. It also proves elapsed_seconds is derived server-side from started_at,
// NOT taken from the heartbeat (the heartbeat carries elapsed_seconds:999, which
// must not appear).
//
// RUNNER LEG IS SIMULATED — acknowledged limitation (#2541 fix-up, condition 2).
// The test starts from the verbatim heartbeat LINE the agent adapter emits, but
// it maps that line to the ingest body INLINE (below) rather than calling the
// runner's real parseStageProgressLine + upload.Client.ReportStageProgress:
// those live in runner/, a SEPARATE Go module this backend test tree cannot
// import. So the runner -> wire leg is pinned PIECEWISE, not spanned here —
// runner/internal/upload/upload_test.go's TestReportStageProgress_HappyPath
// asserts the literal wire keys ("last_event" / "turns_this_attempt" /
// "tokens_this_attempt") that the inline mapping here and the backend handler
// both mirror. Residual risk: those two files' string literals drift together
// (a runner-side key rename would then 400 on the backend's DisallowUnknownFields
// and be swallowed by the fail-open reporter — the exact #371-class condition).
// E2 (runner's TestRun_ProgressHeartbeatReachesBackend) likewise asserts
// fakeUploader args rather than a decoded httptest POST body, so it too stops
// short of the wire. This piecewise seam is called out in the PR body.
func TestStageProgress_CrossBoundaryEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)

	row, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := runRepo.TransitionRun(ctx, row.ID, runpkg.StateRunning); err != nil {
		t.Fatalf("transition run: %v", err)
	}
	stage, err := runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: row.ID, Sequence: 0, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning} {
		if _, err := runRepo.TransitionStage(ctx, stage.ID, to, nil); err != nil {
			t.Fatalf("transition stage %s: %v", to, err)
		}
	}

	// The ingest admits the run-bound token of THIS run (#4483), so the POST
	// carries a real fhm_ bearer minted for the seeded run with the runner's
	// heartbeat scopes, authenticated through the real bearerAuth middleware.
	mcpTokens := mcptoken.NewPostgresRepository(pool)
	runTok, err := mcpTokens.Issue(ctx, mcptoken.IssueParams{RunID: row.ID, Scopes: []string{"mcp:read"}})
	if err != nil {
		t.Fatalf("issue run-bound token: %v", err)
	}
	s := server.New(server.Config{RunRepo: runRepo, MCPTokenRepo: mcpTokens})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	// RUNNER WRITE: the exact stage_progress heartbeat LINE the agent adapter
	// emits (elapsed_seconds:999 is deliberately absurd — it must never surface).
	const heartbeat = `{"event":"stage_progress","elapsed_seconds":999,"turns":9,"tokens_so_far":13402,"last_event_kind":"assistant"}`
	var hb struct {
		Turns       int    `json:"turns"`
		TokensSoFar int    `json:"tokens_so_far"`
		LastEvent   string `json:"last_event_kind"`
	}
	if err := json.Unmarshal([]byte(heartbeat), &hb); err != nil {
		t.Fatalf("parse heartbeat line: %v", err)
	}
	// The runner reporter's field mapping (turns -> turns_this_attempt, etc.),
	// elapsed_seconds dropped because the backend derives it.
	report := map[string]any{
		"last_event":          hb.LastEvent,
		"turns_this_attempt":  hb.Turns,
		"tokens_this_attempt": hb.TokensSoFar,
	}
	// The five #4023 phase fields come from the SHARED runner/backend golden
	// (testdata/wire/stage_progress_phase.json), the same bytes the runner's
	// upload test asserts its marshalled body against, so a key drift on any hop
	// to the stage-wait projection fails here.
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "stage_progress_phase.json"))
	if err != nil {
		t.Fatalf("read shared golden: %v", err)
	}
	var goldenBody map[string]any
	if err := json.Unmarshal(golden, &goldenBody); err != nil {
		t.Fatalf("decode shared golden: %v", err)
	}
	for _, k := range []string{"phase", "phase_elapsed_seconds", "gate_budget_seconds", "gate_remaining_seconds", "gate_verifying"} {
		v, ok := goldenBody[k]
		if !ok {
			t.Fatalf("shared golden lacks %q", k)
		}
		report[k] = v
	}
	reportBody, _ := json.Marshal(report)

	// HTTP INGEST -> POSTGRES: POST the report to the real backend.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		ts.URL+"/v0/runs/"+row.ID.String()+"/stages/"+stage.ID.String()+"/progress",
		bytes.NewReader(reportBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+runTok.PlainText)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST progress: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST progress status = %d, want 204", resp.StatusCode)
	}

	// STAGE RESPONSE SERIALIZATION -> MCP CLIENT DECODE: read via the real client.
	client := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-e2e"})
	stages, err := client.ListRunStages(ctx, row.ID)
	if err != nil {
		t.Fatalf("ListRunStages: %v", err)
	}
	if len(stages) != 1 || stages[0].Progress == nil {
		t.Fatalf("decoded stages = %+v, want one with progress", stages)
	}

	// STAGEWAITSTATUS PROJECTION: the operator-visible far end.
	st := stageWaitStatusFor(stages, "implement", "running", 0, time.Now().UTC())
	if st == nil {
		t.Fatal("stage wait status nil")
	}
	if st.LastEvent != "assistant" || st.TurnsThisAttempt == nil || *st.TurnsThisAttempt != 9 ||
		st.TokensThisAttempt == nil || *st.TokensThisAttempt != 13402 {
		t.Errorf("far-end projection = {last_event:%q turns:%v tokens:%v}, want assistant/9/13402",
			st.LastEvent, st.TurnsThisAttempt, st.TokensThisAttempt)
	}
	// elapsed_seconds is derived from started_at (a few seconds), never 999.
	if st.ElapsedSeconds == 999 {
		t.Errorf("elapsed_seconds = 999 — it leaked from the heartbeat instead of started_at")
	}

	// The five #4023 phase fields survive every hop. The decoded mirror carries
	// the golden's values verbatim...
	p := stages[0].Progress
	if p.Phase != "gate" || p.PhaseElapsedSeconds == nil || *p.PhaseElapsedSeconds != 312 ||
		p.GateBudgetSeconds == nil || *p.GateBudgetSeconds != 5400 ||
		p.GateRemainingSeconds == nil || *p.GateRemainingSeconds != 4980 || !p.GateVerifying {
		t.Fatalf("decoded phase fields = {phase:%q elapsed:%v budget:%v remaining:%v verifying:%v}, want gate/312/5400/4980/true",
			p.Phase, fmtIntPtr(p.PhaseElapsedSeconds), fmtIntPtr(p.GateBudgetSeconds), fmtIntPtr(p.GateRemainingSeconds), p.GateVerifying)
	}
	// ...and the projection derives the gate-phase deadline from them. Both
	// extrapolations share one `since` (now - reported_at), so the identity
	// below holds whatever the host/DB clock skew is, while a dropped field
	// breaks it.
	if st.Phase != "gate" || st.GateBudgetSeconds != 5400 {
		t.Fatalf("projected phase/gate_budget = %q/%d, want gate/5400", st.Phase, st.GateBudgetSeconds)
	}
	if st.GateSecondsRemaining == nil || st.PhaseElapsedSeconds == nil || st.DeadlineSecondsRemaining == nil {
		t.Fatalf("projected gate remaining/phase elapsed/deadline = %v/%v/%v, want all present",
			fmtIntPtr(st.GateSecondsRemaining), fmtIntPtr(st.PhaseElapsedSeconds), fmtIntPtr(st.DeadlineSecondsRemaining))
	}
	if *st.DeadlineSecondsRemaining != *st.GateSecondsRemaining {
		t.Errorf("deadline_seconds_remaining = %d, want gate_seconds_remaining %d", *st.DeadlineSecondsRemaining, *st.GateSecondsRemaining)
	}
	if since := *st.PhaseElapsedSeconds - 312; since < 0 || 4980-*st.GateSecondsRemaining != since {
		t.Errorf("phase extrapolation mismatch: phase_elapsed %d (since %d), gate remaining %d (drained %d)",
			*st.PhaseElapsedSeconds, since, *st.GateSecondsRemaining, 4980-*st.GateSecondsRemaining)
	}
}

// TestDeferFiledIssue_DecodesLabelCompleteness pins the same wire contract on
// the defer path's filed-issue block (#1616).
func TestDeferFiledIssue_DecodesLabelCompleteness(t *testing.T) {
	const body = `{"type":"chore","title":"[E22.4] x","number":9,` +
		`"url":"https://example/9","provider":"github_projects",` +
		`"applied_labels":["type:chore","autonomy:medium"],` +
		`"defaulted_labels":["autonomy:medium"],"missing_label_namespaces":["area"]}`
	var got DeferFiledIssue
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode DeferFiledIssue: %v", err)
	}
	if len(got.DefaultedLabels) != 1 || got.DefaultedLabels[0] != "autonomy:medium" {
		t.Errorf("DefaultedLabels = %v, want [autonomy:medium]", got.DefaultedLabels)
	}
	if len(got.MissingLabelNamespaces) != 1 || got.MissingLabelNamespaces[0] != "area" {
		t.Errorf("MissingLabelNamespaces = %v, want [area]", got.MissingLabelNamespaces)
	}
}

// TestListRunAudit_EmitsAllowUnknownAndCategory is the #1764 binding-condition
// (1) client seam proof: ListRunAudit must actually serialize allow_unknown=true
// (and the category) into the request RawQuery, so the MCP-input →
// client-serialization → handler path cannot silently drop the param and leave
// the endpoint's known-category validation re-rejecting the tool's own polling
// calls for an operator-approved unknown category.
func TestListRunAudit_EmitsAllowUnknownAndCategory(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()

	_, _, err := r.api.ListRunAudit(context.Background(), runID, ListRunAuditFilter{
		Category:     "scope_amendment_pending", // an unknown category the operator opted into
		AllowUnknown: true,
	})
	if err != nil {
		t.Fatalf("ListRunAudit: %v", err)
	}
	q := fb.perRunAuditLastQueryByID[runID]
	for _, want := range []string{"allow_unknown=true", "category=scope_amendment_pending"} {
		if !strings.Contains(q, want) {
			t.Errorf("request RawQuery %q missing %q", q, want)
		}
	}
}

// TestListRunAudit_OmitsAllowUnknownWhenFalse proves the param is absent
// (byte-identical to the pre-#1764 request) when AllowUnknown is false — the
// omitempty half of the client contract.
func TestListRunAudit_OmitsAllowUnknownWhenFalse(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()

	_, _, err := r.api.ListRunAudit(context.Background(), runID, ListRunAuditFilter{
		Category: "implement_reviewed",
	})
	if err != nil {
		t.Fatalf("ListRunAudit: %v", err)
	}
	q := fb.perRunAuditLastQueryByID[runID]
	if strings.Contains(q, "allow_unknown") {
		t.Errorf("allow_unknown must be omitted when false; got %q", q)
	}
}

// TestGetRunLatency_CollapsesEmptyObject pins the apiClient no-data contract
// (#1702): the backend returns 200 + `{}` when no gate interval has resolved,
// and GetRunLatency must collapse that to (nil, nil) so callers branch on a nil
// pointer — the same presence-sentinel convention as GetRunCost.
func TestGetRunLatency_CollapsesEmptyObject(t *testing.T) {
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()
	// No seedRunLatency → the fake serves {}.

	rl, err := r.api.GetRunLatency(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRunLatency: %v", err)
	}
	if rl != nil {
		t.Errorf("empty object must collapse to nil, got %+v", rl)
	}
}

// TestGetRunLatency_DecodesGatedRollup proves a populated rollup decodes off the
// wire with its gates and totals intact.
func TestGetRunLatency_DecodesGatedRollup(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()
	seedRunLatency(fb, runID, RunLatency{
		Gates: []LatencyGate{
			{Gate: "plan_approval", WaitSeconds: 300},
		},
		TotalWaitOnHumanSeconds: 300,
		WallClockSeconds:        1200,
	})

	rl, err := r.api.GetRunLatency(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRunLatency: %v", err)
	}
	if rl == nil {
		t.Fatal("expected a rollup, got nil")
	}
	if len(rl.Gates) != 1 || rl.Gates[0].Gate != "plan_approval" || rl.Gates[0].WaitSeconds != 300 {
		t.Errorf("gates = %+v, want a single plan_approval/300", rl.Gates)
	}
	if rl.TotalWaitOnHumanSeconds != 300 || rl.WallClockSeconds != 1200 {
		t.Errorf("totals = wait %g wall %g, want 300 / 1200", rl.TotalWaitOnHumanSeconds, rl.WallClockSeconds)
	}
}

// releaseTestClient spins a bare httptest server around handler h and returns a
// wired apiClient — the release methods (E33.5 / #1590) are the only endpoints
// under test, so a self-contained server is simpler than the shared fakeBackend
// mux.
func releaseTestClient(t *testing.T, h http.HandlerFunc) *apiClient {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
}

// TestPreviewReleaseNotes_ReadsMarkdownBody proves the preview method reads the
// text/markdown body verbatim (NOT a JSON envelope) and sends the coordinates
// as query params on a GET (E33.2 / #1587).
func TestPreviewReleaseNotes_ReadsMarkdownBody(t *testing.T) {
	const md = "# Release v1.2.0\n\nsuggested bump: minor (because ...)\n"
	var gotMethod, gotPath, gotQuery string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = io.WriteString(w, md)
	})

	got, err := c.PreviewReleaseNotes(context.Background(), "x/y", "v1.1.0", "HEAD")
	if err != nil {
		t.Fatalf("PreviewReleaseNotes: %v", err)
	}
	if got != md {
		t.Errorf("markdown body = %q, want %q", got, md)
	}
	if gotMethod != http.MethodGet || gotPath != "/v0/releases/notes/preview" {
		t.Errorf("request = %s %s, want GET /v0/releases/notes/preview", gotMethod, gotPath)
	}
	for _, want := range []string{"repo=x%2Fy", "from=v1.1.0", "to=HEAD"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
}

// TestPreviewReleaseNotes_SurfacesAPIError proves a non-2xx markdown-endpoint
// response is still parsed as the OpenAPI error envelope and returned as
// *apiError, so the tool layer gets the same typed error surface as the JSON
// methods (the getText fail-closed branch).
func TestPreviewReleaseNotes_SurfacesAPIError(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"authentication_required","message":"an authenticated token is required"}}`)
	})

	_, err := c.PreviewReleaseNotes(context.Background(), "x/y", "v1.1.0", "HEAD")
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("error = %v, want *apiError", err)
	}
	if ae.StatusCode != http.StatusUnauthorized || ae.Code != "authentication_required" {
		t.Errorf("apiError = %d/%q, want 401/authentication_required", ae.StatusCode, ae.Code)
	}
}

// TestPersistReleaseNotes_PostsBodyAndDecodes proves the persist method POSTs
// the coordinates + stage_id as JSON and decodes the 201 body into the typed
// result (E33.2 / #1587).
func TestPersistReleaseNotes_PostsBodyAndDecodes(t *testing.T) {
	stageID := uuid.NewString()
	artID := uuid.NewString()
	var gotMethod, gotPath string
	var gotBody releaseNotesPersistRequest
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ReleaseNotesPersistResult{
			ArtifactID: artID, StageID: stageID, Repo: "x/y", From: "v1.1.0", To: "HEAD",
			ContentHash: "deadbeef", Markdown: "# notes",
		})
	})

	res, err := c.PersistReleaseNotes(context.Background(), "x/y", "v1.1.0", "HEAD", stageID)
	if err != nil {
		t.Fatalf("PersistReleaseNotes: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v0/releases/notes" {
		t.Errorf("request = %s %s, want POST /v0/releases/notes", gotMethod, gotPath)
	}
	if gotBody.Repo != "x/y" || gotBody.From != "v1.1.0" || gotBody.To != "HEAD" || gotBody.StageID != stageID {
		t.Errorf("sent body = %+v, want the coordinates + stage_id", gotBody)
	}
	if res.ArtifactID != artID || res.ContentHash != "deadbeef" || res.Markdown != "# notes" {
		t.Errorf("decoded result = %+v", res)
	}
}

// TestGetDigest_SendsSelectorAndDecodes proves GetDigest GETs /v0/digest with
// the selector as query params — zero sequences and an empty section OMITTED
// so the backend applies its watermark / chain-head defaults — and decodes the
// shared digest.Digest wire model (E75.6 / #3734).
func TestGetDigest_SendsSelectorAndDecodes(t *testing.T) {
	runID := uuid.New()
	var gotMethod, gotPath string
	var gotQuery []string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotQuery = append(gotQuery, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"repo":"x/y","to_sequence":9,"sections":[{"kind":"merges","items":[{"category":"merge_verdict_recorded","source_sequence":9,"source_entry_hash":"h9","run_id":"`+runID.String()+`","at":"2026-09-01T00:00:00Z"}],"complete":true,"truncated":false,"omitted_count":0}],"gaps":[],"degradations":[]}`)
	})

	d, err := c.GetDigest(context.Background(), "x/y", "", 0, 0)
	if err != nil {
		t.Fatalf("GetDigest: %v", err)
	}
	if _, err := c.GetDigest(context.Background(), "x/y", "pages", 4, 9); err != nil {
		t.Fatalf("GetDigest (selector): %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/v0/digest" {
		t.Errorf("request = %s %s, want GET /v0/digest", gotMethod, gotPath)
	}
	if gotQuery[0] != "repo=x%2Fy" {
		t.Errorf("default query = %q, want repo only", gotQuery[0])
	}
	if gotQuery[1] != "from_sequence=4&repo=x%2Fy&section=pages&to_sequence=9" {
		t.Errorf("selector query = %q", gotQuery[1])
	}
	if d.ToSequence != 9 || len(d.Sections) != 1 || len(d.Sections[0].Items) != 1 ||
		d.Sections[0].Items[0].RunID != runID || d.Sections[0].Items[0].SourceEntryHash != "h9" {
		t.Errorf("decoded digest = %+v", d)
	}
}

// TestMarkDigestRead_PostsBodyAndDecodes proves MarkDigestRead POSTs
// {repo, to_sequence} to /v0/digest/mark-read and decodes the flattened
// watermark result.
func TestMarkDigestRead_PostsBodyAndDecodes(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody digestMarkReadRequest
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"repo":"x/y","captain_subject":"captain:a","previous_sequence":0,"had_previous":false,"sequence":42,"advanced":true}`)
	})
	res, err := c.MarkDigestRead(context.Background(), "x/y", 42)
	if err != nil {
		t.Fatalf("MarkDigestRead: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v0/digest/mark-read" || gotBody.Repo != "x/y" || gotBody.ToSequence != 42 {
		t.Errorf("request = %s %s %+v, want POST /v0/digest/mark-read {x/y, 42}", gotMethod, gotPath, gotBody)
	}
	if !res.Advanced || res.Sequence != 42 || res.HadPrevious || res.CaptainSubject != "captain:a" {
		t.Errorf("decoded result = %+v", res)
	}
}

// TestDigestClient_SurfacesAPIError proves both digest methods surface a
// non-2xx as the typed *apiError (403 insufficient_scope here).
func TestDigestClient_SurfacesAPIError(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"insufficient_scope","message":"write:approvals required"}}`)
	})
	_, getErr := c.GetDigest(context.Background(), "x/y", "", 0, 0)
	_, markErr := c.MarkDigestRead(context.Background(), "x/y", 1)
	for name, err := range map[string]error{"GetDigest": getErr, "MarkDigestRead": markErr} {
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusForbidden || ae.Code != "insufficient_scope" {
			t.Errorf("%s err = %v, want *apiError 403 insufficient_scope", name, err)
		}
	}
}

// TestGetHandoverBrief_SendsSelectorAndDecodes proves GetHandoverBrief GETs
// /v0/handover-brief with the selector as query params — zero sequences and an
// empty section OMITTED so the backend derives its window from the captain
// record — and decodes the shared handoverbrief.Brief wire model, including
// the canonical brief_hash and a uuid-bearing cited item (E76.4 / #3767).
func TestGetHandoverBrief_SendsSelectorAndDecodes(t *testing.T) {
	runID := uuid.New()
	var gotMethod, gotPath string
	var gotQuery []string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotQuery = append(gotQuery, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"repo":"x/y","captain_subject":"github:alice","window":{"from_sequence":3,"to_sequence":9,"chain_head":9,"basis":"since_last_handover"},"sections":[{"kind":"what_changed","parts":[{"kind":"merges","items":[{"category":"merge_verdict_recorded","source_sequence":9,"source_entry_hash":"h9","run_id":"`+runID.String()+`","at":"2026-09-01T00:00:00Z"}],"complete":true,"truncated":false,"omitted_count":0}]}],"absent":[{"section":"adr_index","reason":"r","anchor":"E78"}],"gaps":[],"degradations":[],"brief_hash":"cafe","truncated":false}`)
	})

	b, err := c.GetHandoverBrief(context.Background(), "x/y", "", 0, 0)
	if err != nil {
		t.Fatalf("GetHandoverBrief: %v", err)
	}
	if _, err := c.GetHandoverBrief(context.Background(), "x/y", "in_flight", 4, 9); err != nil {
		t.Fatalf("GetHandoverBrief (selector): %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/v0/handover-brief" {
		t.Errorf("request = %s %s, want GET /v0/handover-brief", gotMethod, gotPath)
	}
	if gotQuery[0] != "repo=x%2Fy" {
		t.Errorf("default query = %q, want repo only", gotQuery[0])
	}
	if gotQuery[1] != "from_sequence=4&repo=x%2Fy&section=in_flight&to_sequence=9" {
		t.Errorf("selector query = %q", gotQuery[1])
	}
	if b.BriefHash != "cafe" || b.Window.FromSequence != 3 || b.Window.Basis != "since_last_handover" || b.CaptainSubject != "github:alice" {
		t.Errorf("decoded brief header = %+v", b)
	}
	if len(b.Sections) != 1 || len(b.Sections[0].Parts) != 1 || len(b.Sections[0].Parts[0].Items) != 1 ||
		b.Sections[0].Parts[0].Items[0].RunID != runID || b.Sections[0].Parts[0].Items[0].SourceEntryHash != "h9" {
		t.Errorf("decoded sections = %+v", b.Sections)
	}
	if len(b.Absent) != 1 || b.Absent[0].Section != "adr_index" {
		t.Errorf("decoded absent = %+v", b.Absent)
	}
}

// TestGetHandoverBrief_SurfacesAPIError proves a non-2xx surfaces as the typed
// *apiError with its code (503 handover_brief_unavailable here).
func TestGetHandoverBrief_SurfacesAPIError(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"handover_brief_unavailable","message":"the handover brief could not be established (window_read_failed)"}}`)
	})
	_, err := c.GetHandoverBrief(context.Background(), "x/y", "", 0, 0)
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusServiceUnavailable || ae.Code != "handover_brief_unavailable" {
		t.Errorf("err = %v, want *apiError 503 handover_brief_unavailable", err)
	}
}

// TestPersistReleaseNotes_SurfacesAPIError proves a 404 stage_not_found from the
// persist endpoint surfaces as *apiError (the do error passthrough).
func TestPersistReleaseNotes_SurfacesAPIError(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"stage_not_found","message":"no stage with that id"}}`)
	})

	_, err := c.PersistReleaseNotes(context.Background(), "x/y", "v1.1.0", "HEAD", uuid.NewString())
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("error = %v, want *apiError", err)
	}
	if ae.StatusCode != http.StatusNotFound || ae.Code != "stage_not_found" {
		t.Errorf("apiError = %d/%q, want 404/stage_not_found", ae.StatusCode, ae.Code)
	}
}

// bodyCap mirrors the backend's maxReapFailureBodyBytes
// (backend/internal/server/reap_failure.go) — the exact 32*1024 limit the
// reap-failure endpoint enforces (#1791).
const bodyCap = 32 * 1024

// TestReportStageFailure_OversizedReasonDetail_FitsCap is the #1791 client half:
// an oversized reason+detail (the multi-module verify dump the reaper re-POSTs)
// is truncated so the body fits the 32KB cap on the FIRST attempt — no 413, no
// retry — and the report succeeds.
func TestReportStageFailure_OversizedReasonDetail_FitsCap(t *testing.T) {
	var calls, gotLen int
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		gotLen = len(raw)
		if len(raw) > bodyCap {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "body_too_large"}})
			return
		}
		_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})
	})

	res, err := c.ReportStageFailure(context.Background(), uuid.New(), uuid.New(), 0, "C",
		strings.Repeat("r", 100*1024), strings.Repeat("d", 200*1024), 1)
	if err != nil {
		t.Fatalf("ReportStageFailure: %v", err)
	}
	if !res.Transitioned {
		t.Error("Transitioned = false, want true")
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (truncated body fits on first POST)", calls)
	}
	if gotLen > bodyCap {
		t.Errorf("posted body %d exceeds cap %d", gotLen, bodyCap)
	}
}

// TestReportStageFailure_413ThenAggressiveRetry drives EXACTLY ONE aggressive
// retry: a first POST that 413s re-marshals both fields with the aggressive cap
// and re-POSTs once with a strictly smaller body that succeeds.
func TestReportStageFailure_413ThenAggressiveRetry(t *testing.T) {
	var bodies [][]byte
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, raw)
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "body_too_large"}})
			return
		}
		_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})
	})

	if _, err := c.ReportStageFailure(context.Background(), uuid.New(), uuid.New(), 0, "C",
		"short reason", strings.Repeat("d", 200*1024), 2); err != nil {
		t.Fatalf("ReportStageFailure: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("calls = %d, want exactly 2 (413 then one aggressive retry)", len(bodies))
	}
	if len(bodies[1]) >= len(bodies[0]) {
		t.Errorf("aggressive body %d not smaller than first %d", len(bodies[1]), len(bodies[0]))
	}
	if len(bodies[1]) > bodyCap {
		t.Errorf("aggressive body %d exceeds cap %d", len(bodies[1]), bodyCap)
	}
}

// TestReportStageFailure_Persistent413_NoLoop asserts the aggressive retry is
// bounded: when even the aggressive-cap body 413s, ReportStageFailure surfaces
// the second 4xx after EXACTLY TWO requests (initial + one aggressive retry) —
// it does NOT keep retrying. Distinct from the 413-then-success and the
// 5xx-before-retry cases: only a persistent 4xx exercises the loop guard.
func TestReportStageFailure_Persistent413_NoLoop(t *testing.T) {
	var calls int
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "body_too_large"}})
	})

	_, err := c.ReportStageFailure(context.Background(), uuid.New(), uuid.New(), 0, "C",
		"reason", strings.Repeat("d", 200*1024), 1)
	if err == nil {
		t.Fatal("expected an error after a persistent 413")
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("err = %v, want *apiError with 413", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want exactly 2 (initial + one aggressive retry, no loop)", calls)
	}
}

// TestReportStageFailure_5xx_NotRescuedByAggressiveRetry asserts the retry is
// scoped to 4xx: a 5xx surfaces unchanged after a SINGLE attempt — the
// aggressive-truncation path never fires for a transient server error.
func TestReportStageFailure_5xx_NotRescuedByAggressiveRetry(t *testing.T) {
	var calls int
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "internal"}})
	})

	_, err := c.ReportStageFailure(context.Background(), uuid.New(), uuid.New(), 0, "C",
		"reason", strings.Repeat("d", 200*1024), 1)
	if err == nil {
		t.Fatal("expected an error on 5xx")
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusInternalServerError {
		t.Errorf("err = %v, want *apiError with 500", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (5xx must not trigger the aggressive retry)", calls)
	}
}

// TestAcceptanceDispatchAdmission_WireShape pins the apiClient method's exact
// wire contract (#1928): POST to /v0/stages/{id}/acceptance-admission with the
// bearer token, and the 200 body decoded into AcceptanceAdmissionResult. Both a
// short-circuit hit and the no-op false path are asserted, plus HTTP-error
// surfacing as *apiError.
func TestAcceptanceDispatchAdmission_WireShape(t *testing.T) {
	stageID := uuid.New()

	t.Run("short-circuit hit decodes", func(t *testing.T) {
		var gotMethod, gotPath, gotAuth string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"short_circuited":true,"kind":"all_skip_with_basis","basis":"all-skip-with-basis","criteria_total":2,"stage":{"id":"` + stageID.String() + `","type":"acceptance","state":"succeeded"}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.AcceptanceDispatchAdmission(context.Background(), stageID)
		if err != nil {
			t.Fatalf("AcceptanceDispatchAdmission: %v", err)
		}
		if gotMethod != http.MethodPost {
			t.Errorf("method = %q, want POST", gotMethod)
		}
		if gotPath != "/v0/stages/"+stageID.String()+"/acceptance-admission" {
			t.Errorf("path = %q", gotPath)
		}
		if gotAuth != "Bearer tok-test" {
			t.Errorf("auth = %q, want Bearer tok-test", gotAuth)
		}
		if !res.ShortCircuited || res.Kind != "all_skip_with_basis" || res.Basis != "all-skip-with-basis" || res.CriteriaTotal != 2 {
			t.Errorf("res = %+v, want a decoded short-circuit hit", res)
		}
		if res.Stage == nil || res.Stage.State != "succeeded" {
			t.Errorf("res.Stage = %+v, want a succeeded stage", res.Stage)
		}
	})

	t.Run("no-op false decodes", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"short_circuited":false}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		res, err := c.AcceptanceDispatchAdmission(context.Background(), stageID)
		if err != nil {
			t.Fatalf("AcceptanceDispatchAdmission: %v", err)
		}
		if res.ShortCircuited {
			t.Errorf("short_circuited = true, want false")
		}
		// An old-backend body without the new fields decodes to zero values so
		// the verb spawns as today (the mixed-version degrade).
		if res.NeedsTarget || len(res.TargetHosts) != 0 || res.ExpectedHeadSHA != "" {
			t.Errorf("needs_target block = (%v, %v, %q), want all zero on an old-backend body", res.NeedsTarget, res.TargetHosts, res.ExpectedHeadSHA)
		}
	})

	t.Run("needs_target block decodes (#1953)", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"short_circuited":false,"needs_target":true,"target_hosts":["localhost:8090","staging.example:443"],"expected_head_sha":"abc1234def"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		res, err := c.AcceptanceDispatchAdmission(context.Background(), stageID)
		if err != nil {
			t.Fatalf("AcceptanceDispatchAdmission: %v", err)
		}
		if res.ShortCircuited {
			t.Errorf("short_circuited = true, want false")
		}
		if !res.NeedsTarget {
			t.Errorf("needs_target = false, want true")
		}
		wantHosts := []string{"localhost:8090", "staging.example:443"}
		if len(res.TargetHosts) != 2 || res.TargetHosts[0] != wantHosts[0] || res.TargetHosts[1] != wantHosts[1] {
			t.Errorf("target_hosts = %v, want %v", res.TargetHosts, wantHosts)
		}
		if res.ExpectedHeadSHA != "abc1234def" {
			t.Errorf("expected_head_sha = %q, want abc1234def", res.ExpectedHeadSHA)
		}
	})

	t.Run("HTTP error surfaces as apiError", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"boom"}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		_, err := c.AcceptanceDispatchAdmission(context.Background(), stageID)
		if err == nil {
			t.Fatal("expected an error on 500")
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusInternalServerError {
			t.Errorf("err = %v, want *apiError with 500", err)
		}
	})
}

// TestHostDispatchStage_WireShape pins the tool -> client -> HTTP boundary for
// HostDispatchStage (#1912): the POST method, the
// /v0/runs/{run_id}/stages/{stage_id}/host-dispatch path, the Bearer auth
// header, the decode of the 200 body (transitioned + stage_state), and that a
// 4xx (409 dispatch_not_admissible) surfaces as *apiError so the callers can
// fail closed.
func TestHostDispatchStage_WireShape(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	wantPath := "/v0/runs/" + runID.String() + "/stages/" + stageID.String() + "/host-dispatch"

	t.Run("200 transitioned decodes", func(t *testing.T) {
		var gotMethod, gotPath, gotAuth string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if gotMethod != http.MethodPost {
			t.Errorf("method = %q, want POST", gotMethod)
		}
		if gotPath != wantPath {
			t.Errorf("path = %q, want %q", gotPath, wantPath)
		}
		if gotAuth != "Bearer tok-test" {
			t.Errorf("auth = %q, want Bearer tok-test", gotAuth)
		}
		if !res.Transitioned || res.StageState != "dispatched" {
			t.Errorf("res = %+v, want transitioned:true stage_state:dispatched", res)
		}
	})

	t.Run("200 idempotent no-op decodes", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"transitioned":false,"stage_state":"dispatched"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		res, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if res == nil || res.Transitioned || res.StageState != "dispatched" {
			t.Errorf("marker = %+v, want false with dispatched metadata", res)
		}
	})

	t.Run("409 surfaces as apiError", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"dispatch_not_admissible","message":"stage is not in a host-dispatchable state"}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		_, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err == nil {
			t.Fatal("expected an error on 409")
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusConflict || ae.Code != "dispatch_not_admissible" {
			t.Errorf("err = %v, want *apiError with 409 dispatch_not_admissible", err)
		}
		// A non-dependency 4xx is NOT annotated — the message stays the raw
		// apiError, with none of the wave-order guidance.
		if strings.Contains(err.Error(), "wave-order guard") {
			t.Errorf("dispatch_not_admissible must not gain the wave-order annotation: %v", err)
		}
	})

	// The wave-order refusal (409 dependency_not_satisfied) is annotated ONCE at
	// the client as a deliberate ordering refusal (#2546): the error still
	// errors.As into *apiError (so every fail-closed caller is unchanged) AND its
	// message carries the "dispatch the blocking sibling first" guidance pointing
	// at fishhawk_get_run_status children[]. Deleting the annotation makes the
	// message the raw apiError and drops the guidance — the counterfactual.
	t.Run("409 dependency_not_satisfied is annotated as an ordering refusal", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"dependency_not_satisfied","message":"slice 1 is blocked on dependency slice 0 (run abc, state pending)","details":{"blocking_run_id":"abc"}}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		_, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err == nil {
			t.Fatal("expected an error on 409 dependency_not_satisfied")
		}
		// Still typed — callers that switch on Code are unchanged.
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != "dependency_not_satisfied" {
			t.Errorf("err = %v, want the *apiError preserved in the chain", err)
		}
		// Annotated with the ordering guidance.
		if !strings.Contains(err.Error(), "dispatch the blocking sibling first") ||
			!strings.Contains(err.Error(), "fishhawk_get_run_status") {
			t.Errorf("err = %v, want the wave-order ordering guidance pointing at get_run_status children[]", err)
		}
	})

	// base_branch (#2363) decoded from a LITERAL body, not a re-marshal of
	// HostDispatchResult: a struct-marshalling fake shares the json tag with the
	// decoder, so a wrong tag round-trips symmetrically and is invisible. The
	// literal here is the client's half of that assertion; the fixture subtest
	// below is the half tied to the server's real bytes.
	t.Run("200 decodes base_branch from a literal body", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched","base_branch":"fishhawk/run-abc-consolidated"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		res, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if res.BaseBranch != "fishhawk/run-abc-consolidated" {
			t.Errorf("base_branch = %q, want fishhawk/run-abc-consolidated", res.BaseBranch)
		}
	})

	// A body that omits base_branch (every non-fan-out caller, and any older
	// backend) decodes to "" — which means "keep the base you already had".
	t.Run("200 without base_branch decodes empty", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		res, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if res.BaseBranch != "" {
			t.Errorf("base_branch = %q, want empty when the server omits it", res.BaseBranch)
		}
	})

	// THE REAL DECODE BOUNDARY. The server serves the bytes in
	// backend/internal/server/testdata/host_dispatch_dependent_child.json —
	// proven byte-identical to handleHostDispatchStage's own 200 body by
	// server.TestHostDispatch_DependentChild_ResponseMatchesWireFixture. Feeding
	// THOSE bytes (os.ReadFile of the file, never a re-marshal) to a REAL
	// apiClient is what makes a json-tag drift on either side fail: the fixture
	// cannot drift from the server, and the client cannot share a wrong tag with
	// it (#2660).
	t.Run("200 decodes the server's own wire fixture bytes", func(t *testing.T) {
		fixture, err := os.ReadFile(filepath.Join("..", "server", "testdata", "host_dispatch_dependent_child.json"))
		if err != nil {
			t.Fatalf("read server wire fixture: %v", err)
		}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture)
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		res, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if !res.Transitioned || res.StageState != "dispatched" {
			t.Errorf("res = %+v, want transitioned:true stage_state:dispatched", res)
		}
		if res.BaseBranch == "" {
			t.Fatal("base_branch decoded empty from the server's own wire bytes — the client json tag disagrees with hostDispatchResponse")
		}
		// Cross-check against the fixture's own value so the assertion cannot
		// pass on a stray non-empty string.
		var raw map[string]any
		if err := json.Unmarshal(fixture, &raw); err != nil {
			t.Fatalf("decode fixture: %v", err)
		}
		if want, _ := raw["base_branch"].(string); res.BaseBranch != want {
			t.Errorf("base_branch = %q, want %q (the fixture's value)", res.BaseBranch, want)
		}
	})

	// The per-wave integration refusal (409 wave_not_integrated, #2363) is
	// annotated ONCE at the client: the error still errors.As into *apiError (so
	// every fail-closed caller is unchanged) AND its message says the
	// predecessors are integrating server-side and the action is to WAIT —
	// deliberately different guidance from the wave-ORDER refusal, which says to
	// dispatch a blocking sibling first.
	t.Run("409 wave_not_integrated is annotated as an integration wait", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"wave_not_integrated","message":"slice 2 depends on slices [0 1]","details":{"missing_dependency_slices":[1]}}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		_, err := c.HostDispatchStage(context.Background(), runID, stageID)
		if err == nil {
			t.Fatal("expected an error on 409 wave_not_integrated")
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != "wave_not_integrated" {
			t.Errorf("err = %v, want the *apiError preserved in the chain", err)
		}
		if !strings.Contains(err.Error(), "not yet integrated") ||
			!strings.Contains(err.Error(), "retry the dispatch shortly") {
			t.Errorf("err = %v, want the integration-wait guidance", err)
		}
		// It must NOT inherit the wave-ORDER guidance: nothing needs dispatching
		// first, so telling the operator to dispatch a blocking sibling would be
		// wrong advice.
		if strings.Contains(err.Error(), "dispatch the blocking sibling first") {
			t.Errorf("wave_not_integrated must not carry the wave-order guidance: %v", err)
		}
	})
}

// TestRunMirror_DecodesDecompositionFields pins the client Run mirror's
// decomposed_from / slice_index / slice_depends_on json tags against the
// backend runResponse tags (E48.99 / #2546). A tag drift decodes the field to
// nil — the #371-class trap that lets childrenStatusFor silently report a
// blocked child as dispatchable. The omitted case is the mixed-version degrade
// (an older backend that omits the keys → nil).
func TestRunMirror_DecodesDecompositionFields(t *testing.T) {
	const head = `{"id":"11111111-1111-1111-1111-111111111111","repo":"x/y",` +
		`"workflow_id":"feature_change","workflow_sha":"deadbeef","trigger_source":"cli","state":"running",`
	const tail = `"created_at":"2026-08-05T00:00:00Z","updated_at":"2026-08-05T00:00:00Z"}`

	var got Run
	body := head + `"decomposed_from":"22222222-2222-2222-2222-222222222222","slice_index":1,"slice_depends_on":[0],` + tail
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode Run: %v", err)
	}
	if got.DecomposedFrom == nil || *got.DecomposedFrom != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("Run.DecomposedFrom = %v, want the decoded parent (json tag mismatch?)", got.DecomposedFrom)
	}
	if got.SliceIndex == nil || *got.SliceIndex != 1 {
		t.Errorf("Run.SliceIndex = %v, want 1 (json tag mismatch?)", got.SliceIndex)
	}
	if len(got.SliceDependsOn) != 1 || got.SliceDependsOn[0] != 0 {
		t.Errorf("Run.SliceDependsOn = %v, want [0] (json tag mismatch?)", got.SliceDependsOn)
	}

	var omitted Run
	if err := json.Unmarshal([]byte(head+tail), &omitted); err != nil {
		t.Fatalf("decode Run (keys omitted): %v", err)
	}
	if omitted.DecomposedFrom != nil || omitted.SliceIndex != nil || omitted.SliceDependsOn != nil {
		t.Errorf("older-backend Run = %+v, want all decomposition fields nil (mixed-version degrade)", omitted)
	}
}

// TestReviveRun_WireShape pins the tool -> client -> HTTP boundary for
// ReviveRun (#1915): the POST method, the /v0/runs/{run_id}/revive path, the
// Bearer auth header, and the decode of the revive 200 body (the re-opened run
// plus the per-stage re-park summary). The revive_run_test.go tests exercise the
// tool handler against a fakeBackend seam; this is the only test that crosses the
// real apiClient.do HTTP wire for the revive endpoint.
func TestReviveRun_WireShape(t *testing.T) {
	runID := uuid.New()

	t.Run("200 decodes run + restored stages", func(t *testing.T) {
		var gotMethod, gotPath, gotAuth string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run":{"id":"` + runID.String() + `","state":"running"},` +
				`"restored_stages":[{"stage_id":"11111111-1111-1111-1111-111111111111",` +
				`"type":"implement","prior_category":"A","prior_reason":"agent crashed",` +
				`"restored_state":"pending"}]}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.ReviveRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("ReviveRun: %v", err)
		}
		if gotMethod != http.MethodPost {
			t.Errorf("method = %q, want POST", gotMethod)
		}
		if gotPath != "/v0/runs/"+runID.String()+"/revive" {
			t.Errorf("path = %q", gotPath)
		}
		if gotAuth != "Bearer tok-test" {
			t.Errorf("auth = %q, want Bearer tok-test", gotAuth)
		}
		if res.Run.State != "running" {
			t.Errorf("run state = %q, want running", res.Run.State)
		}
		if len(res.RestoredStages) != 1 {
			t.Fatalf("restored %d stages, want 1", len(res.RestoredStages))
		}
		rs := res.RestoredStages[0]
		if rs.Type != "implement" || rs.PriorCategory != "A" || rs.RestoredState != "pending" {
			t.Errorf("restored stage = %+v, want implement/A/pending", rs)
		}
		// A clean revive omits audit_warning: absence decodes to the zero value
		// (proof an old-shape body without the field still decodes, #1943).
		if res.AuditWarning != "" {
			t.Errorf("audit_warning = %q, want empty on a clean revive", res.AuditWarning)
		}
	})

	t.Run("200 audit_warning decodes into the result", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run":{"id":"` + runID.String() + `","state":"running"},` +
				`"restored_stages":[],` +
				`"audit_warning":"run_revived audit append failed: audit store down — the revive is committed but no chained provenance record was written; see server logs"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.ReviveRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("ReviveRun: %v", err)
		}
		if res.Run.State != "running" {
			t.Errorf("run state = %q, want running (revive committed despite the audit warning)", res.Run.State)
		}
		if !strings.Contains(res.AuditWarning, "run_revived") {
			t.Errorf("audit_warning = %q, want it to name the run_revived append failure", res.AuditWarning)
		}
	})

	t.Run("422 revive_not_applicable surfaces as apiError", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"code":"revive_not_applicable","message":"run is not failed"}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		_, err := c.ReviveRun(context.Background(), runID)
		if err == nil {
			t.Fatal("expected an error on 422")
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusUnprocessableEntity || ae.Code != "revive_not_applicable" {
			t.Errorf("err = %v, want *apiError 422 revive_not_applicable", err)
		}
	})
}

// TestMergeRun_WireShape pins the apiClient.MergeRun request/response
// contract (E48.7 / #1954): the POST target + method + auth header + verdict
// body, the decoded 200 fields, the already_recorded idempotence signal, and
// the error envelope surfacing (502 merge_dispatch_failed → *apiError).
func TestMergeRun_WireShape(t *testing.T) {
	runID := uuid.New()

	t.Run("200 posts verdict body and decodes result", func(t *testing.T) {
		var gotMethod, gotPath, gotAuth string
		var gotBody mergeRunRequest
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"merge_queued":true,"verdict_sequence":42,` +
				`"pr_url":"https://github.com/x/y/pull/7","already_recorded":false}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.MergeRun(context.Background(), runID, "ship it")
		if err != nil {
			t.Fatalf("MergeRun: %v", err)
		}
		if gotMethod != http.MethodPost {
			t.Errorf("method = %q, want POST", gotMethod)
		}
		if gotPath != "/v0/runs/"+runID.String()+"/merge" {
			t.Errorf("path = %q", gotPath)
		}
		if gotAuth != "Bearer tok-test" {
			t.Errorf("auth = %q, want Bearer tok-test", gotAuth)
		}
		if gotBody.Verdict != "ship it" {
			t.Errorf("body verdict = %q, want 'ship it'", gotBody.Verdict)
		}
		if !res.MergeQueued || res.VerdictSequence != 42 || res.PRURL != "https://github.com/x/y/pull/7" || res.AlreadyRecorded {
			t.Errorf("result = %+v, want queued/seq42/pr/not-already-recorded", res)
		}
	})

	t.Run("200 already_recorded idempotence signal decodes", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"merge_queued":true,"verdict_sequence":42,"already_recorded":true}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.MergeRun(context.Background(), runID, "ship it")
		if err != nil {
			t.Fatalf("MergeRun: %v", err)
		}
		if !res.AlreadyRecorded || !res.MergeQueued {
			t.Errorf("result = %+v, want already_recorded + merge_queued (endpoint idempotence)", res)
		}
	})

	t.Run("502 merge_dispatch_failed surfaces as apiError", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"code":"merge_dispatch_failed","message":"verdict durable, queue retryable"}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		_, err := c.MergeRun(context.Background(), runID, "ship it")
		if err == nil {
			t.Fatal("expected an error on 502")
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadGateway || ae.Code != "merge_dispatch_failed" {
			t.Errorf("err = %v, want *apiError 502 merge_dispatch_failed", err)
		}
	})

	t.Run("409 merge_checks_pending surfaces as apiError with the verdict_sequence detail", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"merge_checks_pending",` +
				`"message":"required checks have not all passed",` +
				`"details":{"verdict_sequence":61595,"reason":"checks_pending"}}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		_, err := c.MergeRun(context.Background(), runID, "ship it")
		if err == nil {
			t.Fatal("expected an error on 409 merge_checks_pending")
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusConflict || ae.Code != "merge_checks_pending" {
			t.Fatalf("err = %v, want *apiError 409 merge_checks_pending", err)
		}
		// The verdict_sequence detail is the seam the tool's checks-pending
		// classification reads for the surfaced VerdictSequence.
		seq, ok := ae.Details["verdict_sequence"].(float64)
		if !ok || int64(seq) != 61595 {
			t.Errorf("details.verdict_sequence = %v, want 61595", ae.Details["verdict_sequence"])
		}
	})
}

// TestAutoDriveRunGate_DecodesDecisionRequired drives the REAL
// apiClient.AutoDriveRunGate JSON unmarshalling across an httptest server that
// returns a decision_required=true / decision_state=fixup_budget_exhausted body
// (the #2091 outcome), and asserts the decoded local AutoDriveOutcome carries
// DecisionRequired=true and DecisionState=fixup_budget_exhausted.
//
// This is the ONE test that catches a mistyped/wrong json tag on the client.go
// AutoDriveOutcome struct copy: a wrong `decision_required` tag would decode to
// the zero value (false) and silently route the driver to the observe-only
// default — every other planned test (which builds the AutoDriveOutcome value
// through the interface fake in drive_run_test.go) bypasses this wire decode and
// would still pass. Binding approval condition 1.
func TestAutoDriveRunGate_DecodesDecisionRequired(t *testing.T) {
	const body = `{
		"acted": false,
		"paged": false,
		"decision_required": true,
		"decision_state": "fixup_budget_exhausted",
		"action": "route_fixup",
		"note": "fixup budget exhausted"
	}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/auto-drive") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

	out, err := c.AutoDriveRunGate(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("AutoDriveRunGate: %v", err)
	}
	if !out.DecisionRequired {
		t.Errorf("DecisionRequired = false, want true (a wrong decision_required json tag drops it to the observe-only default)")
	}
	if out.DecisionState != "fixup_budget_exhausted" {
		t.Errorf("DecisionState = %q, want fixup_budget_exhausted", out.DecisionState)
	}
	// Sanity: the sibling flags decode as sent — this is a decision-required
	// outcome, not an acted/paged one.
	if out.Acted || out.Paged {
		t.Errorf("outcome = %+v, want a non-acted, non-paged decision_required decode", out)
	}
	if out.Action != "route_fixup" {
		t.Errorf("Action = %q, want route_fixup", out.Action)
	}
}

// TestAutoDriveRunGate_DecodesConcernIDs pins the #5390 concern_ids wire tag
// on the client's AutoDriveOutcome copy from a RAW JSON literal: drive_run's
// fake gate encodes the client's own struct, so only a literal body catches a
// tag drift here. A body without the key decodes nil (older backend, or any
// state other than fixup_no_changes_unaddressed).
func TestAutoDriveRunGate_DecodesConcernIDs(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want []string
	}{
		{"present", `{"acted":false,"paged":false,"decision_required":true,"decision_state":"fixup_no_changes_unaddressed","action":"route_fixup","concern_ids":["a","b"],"note":"n"}`, []string{"a", "b"}},
		{"absent", `{"acted":false,"paged":false,"decision_required":true,"decision_state":"fixup_budget_exhausted","action":"route_fixup","note":"n"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/auto-drive") {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

			out, err := c.AutoDriveRunGate(context.Background(), uuid.New())
			if err != nil {
				t.Fatalf("AutoDriveRunGate: %v", err)
			}
			if !reflect.DeepEqual(out.ConcernIDs, tc.want) {
				t.Errorf("ConcernIDs = %#v, want %#v (a wrong concern_ids json tag drops the ids)", out.ConcernIDs, tc.want)
			}
		})
	}
}

// TestRunReviewAuthority_WireShape pins the hand-maintained MCP wire mirror for
// the run-status review_authority block (E53.2 / #2225): the backend tags MUST
// byte-match Run.ReviewAuthority / RunReviewAuthority or the slice silently
// decodes to nil (the #371-class trap). A populated body decodes as sent, and
// an old-backend body that omits the field decodes to nil (the mixed-version
// degrade).
func TestRunReviewAuthority_WireShape(t *testing.T) {
	runID := uuid.New()
	serveRun := func(t *testing.T, body string) *Run {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		r, err := c.GetRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		return r
	}
	runBody := func(ra string) string {
		base := `{"id":"` + runID.String() + `","repo":"x/y","workflow_id":"feature_change","state":"running"`
		if ra != "" {
			base += `,"review_authority":` + ra
		}
		return base + `}`
	}

	t.Run("populated body decodes", func(t *testing.T) {
		r := serveRun(t, runBody(`[{"stage":"plan","stage_type":"plan","authority":"gating","source":"declared"},{"stage":"implement","stage_type":"implement","authority":"advisory","source":"derived"}]`))
		if len(r.ReviewAuthority) != 2 {
			t.Fatalf("ReviewAuthority = %+v, want 2 entries; the review_authority json tag may not byte-match the backend", r.ReviewAuthority)
		}
		if got := r.ReviewAuthority[0]; got.Stage != "plan" || got.StageType != "plan" || got.Authority != "gating" || got.Source != "declared" {
			t.Errorf("ReviewAuthority[0] = %+v, want {plan plan gating declared}", got)
		}
		if got := r.ReviewAuthority[1]; got.Stage != "implement" || got.Authority != "advisory" || got.Source != "derived" {
			t.Errorf("ReviewAuthority[1] = %+v, want {implement advisory derived}", got)
		}
	})

	t.Run("old-backend body omits the field -> nil", func(t *testing.T) {
		r := serveRun(t, runBody(""))
		if r.ReviewAuthority != nil {
			t.Errorf("ReviewAuthority = %+v, want nil when the backend omits review_authority (the mixed-version degrade)", r.ReviewAuthority)
		}
	})
}

// TestRunLiveValidation_WireShape pins the hand-maintained MCP wire mirror for
// the run-status / gate-view live_validation block (#2045, E48.35): the backend
// tags MUST byte-match Run.LiveValidation / GateView.LiveValidation or the
// pointer silently decodes to nil (the #371-class trap). Each of the three
// backend-emitted shapes decodes as sent — a healthy linked walk, a
// filing-failure marker, and a stranded intent-only marker — and an old-backend
// body that omits the field decodes to a nil pointer (the mixed-version degrade).
func TestRunLiveValidation_WireShape(t *testing.T) {
	runID := uuid.New()

	// serveRun serves GET /v0/runs/{id} with the given body so GetRun's decode
	// path (not a bespoke json.Unmarshal) is what is under test.
	serveRun := func(t *testing.T, body string) *Run {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		r, err := c.GetRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		return r
	}
	// A minimal Run body carrying the given live_validation object literal (or
	// none when lv == "").
	runBody := func(lv string) string {
		base := `{"id":"` + runID.String() + `","repo":"x/y","workflow_id":"feature_change","state":"succeeded"`
		if lv != "" {
			base += `,"live_validation":` + lv
		}
		return base + `}`
	}

	t.Run("healthy linked walk decodes", func(t *testing.T) {
		r := serveRun(t, runBody(`{"pending_criteria_count":3,"walk_ref":"#123","filing_failed":false}`))
		if r.LiveValidation == nil {
			t.Fatal("LiveValidation is nil; the live_validation json tag does not byte-match the backend")
		}
		lv := r.LiveValidation
		if lv.PendingCriteriaCount != 3 || lv.WalkRef != "#123" || lv.FilingFailed || lv.FilingIncomplete {
			t.Errorf("LiveValidation = %+v, want {3 #123 false false}", *lv)
		}
	})

	t.Run("rolling walk with checklist_anchor decodes", func(t *testing.T) {
		// #3323: the rolling per-epic walk carries this run's section anchor. The
		// json tag MUST byte-match the backend or checklist_anchor silently decodes
		// to "" (the #371-class trap this test exists to pin — a tag typo does NOT
		// break the build). Assert the exact string round-trips through the REAL
		// GetRun decode path.
		anchor := "run-" + runID.String()
		r := serveRun(t, runBody(`{"pending_criteria_count":3,"walk_ref":"#123","filing_failed":false,"checklist_anchor":"`+anchor+`"}`))
		if r.LiveValidation == nil {
			t.Fatal("LiveValidation is nil; the live_validation json tag does not byte-match the backend")
		}
		if got := r.LiveValidation.ChecklistAnchor; got != anchor {
			t.Errorf("ChecklistAnchor = %q, want %q (checklist_anchor tag mismatch decodes silently to empty)", got, anchor)
		}
	})

	t.Run("healthy walk omitting checklist_anchor decodes empty", func(t *testing.T) {
		// The backend tags the field omitempty, so it never emits a present-empty
		// value: the no-anchor state is deliberately collapsed with absent, and both
		// decode to "".
		r := serveRun(t, runBody(`{"pending_criteria_count":3,"walk_ref":"#123","filing_failed":false}`))
		if r.LiveValidation == nil {
			t.Fatal("LiveValidation is nil on a healthy body")
		}
		if got := r.LiveValidation.ChecklistAnchor; got != "" {
			t.Errorf("ChecklistAnchor = %q, want empty when the key is omitted", got)
		}
	})

	t.Run("filing-failure marker decodes", func(t *testing.T) {
		r := serveRun(t, runBody(`{"pending_criteria_count":2,"filing_failed":true}`))
		if r.LiveValidation == nil {
			t.Fatal("LiveValidation is nil on a filing-failure body")
		}
		lv := r.LiveValidation
		if lv.PendingCriteriaCount != 2 || lv.WalkRef != "" || !lv.FilingFailed || lv.FilingIncomplete {
			t.Errorf("LiveValidation = %+v, want {2 \"\" true false}", *lv)
		}
	})

	t.Run("stranded intent-only marker decodes", func(t *testing.T) {
		r := serveRun(t, runBody(`{"pending_criteria_count":1,"filing_failed":true,"filing_incomplete":true}`))
		if r.LiveValidation == nil {
			t.Fatal("LiveValidation is nil on an intent-only body")
		}
		lv := r.LiveValidation
		if lv.PendingCriteriaCount != 1 || lv.WalkRef != "" || !lv.FilingFailed || !lv.FilingIncomplete {
			t.Errorf("LiveValidation = %+v, want {1 \"\" true true}", *lv)
		}
	})

	t.Run("old-backend body omits the field -> nil", func(t *testing.T) {
		r := serveRun(t, runBody(""))
		if r.LiveValidation != nil {
			t.Errorf("LiveValidation = %+v, want nil when the backend omits live_validation (the mixed-version degrade)", r.LiveValidation)
		}
	})

	t.Run("gate-view mirrors the same block", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[],` +
				`"live_validation":{"pending_criteria_count":4,"walk_ref":"#77","filing_failed":false}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		gv, err := c.GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		if gv.LiveValidation == nil {
			t.Fatal("GateView.LiveValidation is nil; the live_validation json tag does not byte-match the backend")
		}
		if gv.LiveValidation.PendingCriteriaCount != 4 || gv.LiveValidation.WalkRef != "#77" || gv.LiveValidation.FilingFailed {
			t.Errorf("GateView.LiveValidation = %+v, want {4 #77 false ...}", *gv.LiveValidation)
		}
	})

	t.Run("gate-view old-backend body omits the field -> nil", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[]}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		gv, err := c.GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		if gv.LiveValidation != nil {
			t.Errorf("GateView.LiveValidation = %+v, want nil when the backend omits live_validation", gv.LiveValidation)
		}
	})
}

// TestGateIsolation_WireShape pins the hand-maintained MCP mirror of the
// backend's gate_isolation block (#2135): raw server-shaped JSON, written as a
// literal rather than marshalled from the mirror, is driven through
// GetGateView, so a tag that drifts from the backend decodes to a zero value
// and fails here.
func TestGateIsolation_WireShape(t *testing.T) {
	runID := uuid.New()
	serve := func(t *testing.T, extra string) *GateView {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[]` + extra + `}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		gv, err := c.GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		return gv
	}

	t.Run("block decodes field by field", func(t *testing.T) {
		gv := serve(t, `,"gate_isolation":{"stage_id":"s-new","sequence":20,"recorded_at":"2026-10-04T12:00:00Z",`+
			`"path":"container","class":"container","mode":"container","profile":"hosted","image":"img:1",`+
			`"runtime_kind":"podman","runtime_safe":true,"runtime_reason":"rr","runtime_version":"5.2.1",`+
			`"sandbox_available":true,"sandbox_reason":"sr","reason":"why","container_unavailable":"cu",`+
			`"worst_class":"fallback","worst_stage_id":"s-old","worst_sequence":10}`)
		gi := gv.GateIsolation
		if gi == nil {
			t.Fatal("GateView.GateIsolation is nil; the gate_isolation json tag does not byte-match the backend")
		}
		want := gateViewGateIsolation{
			StageID: "s-new", Sequence: 20, RecordedAt: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
			Path: "container", Class: "container", Mode: "container", Profile: "hosted", Image: "img:1",
			RuntimeKind: "podman", RuntimeSafe: true, RuntimeReason: "rr", RuntimeVersion: "5.2.1",
			SandboxAvailable: true, SandboxReason: "sr", Reason: "why", ContainerUnavailable: "cu",
			WorstClass: "fallback", WorstStageID: "s-old", WorstSequence: 10,
		}
		if *gi != want {
			t.Errorf("GateIsolation =\n%+v\nwant\n%+v", *gi, want)
		}
	})

	t.Run("old-backend body omits the block -> nil", func(t *testing.T) {
		if gv := serve(t, ""); gv.GateIsolation != nil {
			t.Errorf("GateIsolation = %+v, want nil when the backend omits gate_isolation", gv.GateIsolation)
		}
	})
}

// demandSourcesGateViewBlock is the gate-view demand_sources block the REAL
// backend handler renders in server's TestGateView_DemandSources_EndToEnd
// (approval condition C3). It MUST stay byte-identical to the literal in
// backend/internal/server/gateview_test.go —
// TestDemandSources_GateViewLiteralSharedWithMCPConsumer there fails
// otherwise — so a server-side shape change reddens this consumer test.
const demandSourcesGateViewBlock = `{"stages":[{"stage_id":"5996d6c1-0000-4000-8000-000000005996","sequence":7,"recorded_at":"2026-12-03T12:00:00Z","sources":[` +
	`{"field":"stages[].verify.max_iterations","source":"spec","level":"stage"},` +
	`{"field":"verify.timeout_seconds","source":"spec","level":"workflow"},` +
	`{"field":"stages[].gate_bounds.memory","source":"host_fallback","variable":"FISHHAWK_GATE_MEMORY"},` +
	`{"field":"stages[].agent_timeout_seconds","source":"default"},` +
	`{"field":"stages[].gate_container","source":"host_fallback","variable":"FISHHAWK_GATE_IMAGE","declared_unhonored":true},` +
	`{"field":"stages[].demand_probe","source":"unreported"}]}]}`

// TestDemandSources_WireShape drives the real handler's demand_sources body
// (the shared literal above) through GetGateView and asserts the mirror field
// by field; an old-backend body decodes to nil.
func TestDemandSources_WireShape(t *testing.T) {
	runID := uuid.New()
	serve := func(t *testing.T, extra string) *GateView {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[]` + extra + `}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		gv, err := c.GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		return gv
	}

	t.Run("block decodes field by field", func(t *testing.T) {
		ds := serve(t, `,"demand_sources":`+demandSourcesGateViewBlock).DemandSources
		if ds == nil {
			t.Fatal("GateView.DemandSources is nil; the demand_sources json tag does not byte-match the backend")
		}
		want := gateViewDemandSources{Stages: []gateViewDemandSourcesStage{{
			StageID:    "5996d6c1-0000-4000-8000-000000005996",
			Sequence:   7,
			RecordedAt: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
			Sources: []gateViewDemandSource{
				{Field: "stages[].verify.max_iterations", Source: "spec", Level: "stage"},
				{Field: "verify.timeout_seconds", Source: "spec", Level: "workflow"},
				{Field: "stages[].gate_bounds.memory", Source: "host_fallback", Variable: "FISHHAWK_GATE_MEMORY"},
				{Field: "stages[].agent_timeout_seconds", Source: "default"},
				{Field: "stages[].gate_container", Source: "host_fallback", Variable: "FISHHAWK_GATE_IMAGE", DeclaredUnhonored: true},
				{Field: "stages[].demand_probe", Source: "unreported"},
			},
		}}}
		if !reflect.DeepEqual(*ds, want) {
			t.Errorf("DemandSources =\n%+v\nwant\n%+v", *ds, want)
		}
	})

	t.Run("old-backend body omits the block -> nil", func(t *testing.T) {
		if gv := serve(t, ""); gv.DemandSources != nil {
			t.Errorf("DemandSources = %+v, want nil when the backend omits demand_sources", gv.DemandSources)
		}
	})
}

// TestGateViewReviewDiffTruncated_WireShape pins the hand-maintained MCP wire
// mirror for the gate-view review_diff_truncated block (#2875): the backend tags
// MUST byte-match GateView.ReviewDiffTruncated / gateViewReviewDiffTruncated or
// the pointer (and each field) silently decodes to its zero value (the #371-class
// trap), exactly like the sibling LiveValidation convention this file carries. A
// populated block decodes as sent (including the residual round-trip), and an
// old-backend body that omits the field decodes to nil (the mixed-version
// degrade).
func TestGateViewReviewDiffTruncated_WireShape(t *testing.T) {
	runID := uuid.New()
	serveGV := func(t *testing.T, rdt string) *GateView {
		t.Helper()
		body := `{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[]`
		if rdt != "" {
			body += `,"review_diff_truncated":` + rdt
		}
		body += `}`
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
		gv, err := c.GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		return gv
	}

	t.Run("populated block decodes including residual", func(t *testing.T) {
		gv := serveGV(t, `{"reason":"runner_patch_cap","changed_file_count":210,"omitted_file_count":205,`+
			`"omitted_files":["a.go (no hunks shown)"],"omitted_files_residual":5,"delta_re_review":true,"best_effort":true}`)
		rdt := gv.ReviewDiffTruncated
		if rdt == nil {
			t.Fatal("ReviewDiffTruncated is nil; the review_diff_truncated json tag does not byte-match the backend")
		}
		if rdt.Reason != "runner_patch_cap" || rdt.ChangedFileCount != 210 || rdt.OmittedFileCount != 205 ||
			len(rdt.OmittedFiles) != 1 || rdt.OmittedFilesResidual != 5 || !rdt.DeltaReReview || !rdt.BestEffort {
			t.Errorf("ReviewDiffTruncated = %+v, want every field decoded (a mistyped tag zeroes one silently)", *rdt)
		}
	})

	t.Run("old-backend body omits the field -> nil", func(t *testing.T) {
		gv := serveGV(t, "")
		if gv.ReviewDiffTruncated != nil {
			t.Errorf("ReviewDiffTruncated = %+v, want nil when the backend omits review_diff_truncated (the mixed-version degrade)", gv.ReviewDiffTruncated)
		}
	})
}

// TestReviewHeadMismatch_WireShape (G4, #3655) pins the hand-maintained MCP
// wire mirror for review_head_mismatch on BOTH surfaces it rides — the gate
// view and the run-status payload — driven from raw server-shaped bytes (not
// the Go struct), so a mistyped json tag fails loudly instead of silently
// decoding nil (the #371-class trap). An old-backend body that omits the key
// decodes nil (the mixed-version degrade).
func TestReviewHeadMismatch_WireShape(t *testing.T) {
	runID := uuid.New()
	const block = `{"stage_id":"s1","reviewed_tree_sha":"t1","pushed_tree_sha":"t2",` +
		`"review_round_sequence":7,"reviewed_head_sha":"h1","pushed_head_sha":"h2"}`
	want := gateViewReviewHeadMismatch{
		StageID: "s1", ReviewedTreeSHA: "t1", PushedTreeSHA: "t2",
		ReviewRoundSequence: 7, ReviewedHeadSHA: "h1", PushedHeadSHA: "h2",
	}
	serve := func(t *testing.T, body string) *apiClient {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		return newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	}
	gvBody := func(extra string) string {
		return `{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[]` + extra + `}`
	}
	runBody := func(extra string) string {
		return `{"id":"` + runID.String() + `","state":"succeeded","workflow_id":"feature_change"` + extra + `}`
	}

	t.Run("gate view populated", func(t *testing.T) {
		gv, err := serve(t, gvBody(`,"review_head_mismatch":`+block)).GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		if gv.ReviewHeadMismatch == nil || *gv.ReviewHeadMismatch != want {
			t.Fatalf("GateView.ReviewHeadMismatch = %+v, want %+v (a tag does not byte-match the backend)", gv.ReviewHeadMismatch, want)
		}
	})
	t.Run("gate view old backend -> nil", func(t *testing.T) {
		gv, err := serve(t, gvBody("")).GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		if gv.ReviewHeadMismatch != nil {
			t.Errorf("GateView.ReviewHeadMismatch = %+v, want nil", gv.ReviewHeadMismatch)
		}
	})
	t.Run("run populated", func(t *testing.T) {
		r, err := serve(t, runBody(`,"review_head_mismatch":`+block)).GetRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if r.ReviewHeadMismatch == nil || *r.ReviewHeadMismatch != want {
			t.Fatalf("Run.ReviewHeadMismatch = %+v, want %+v (a tag does not byte-match the backend)", r.ReviewHeadMismatch, want)
		}
	})
	t.Run("run old backend -> nil", func(t *testing.T) {
		r, err := serve(t, runBody("")).GetRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if r.ReviewHeadMismatch != nil {
			t.Errorf("Run.ReviewHeadMismatch = %+v, want nil", r.ReviewHeadMismatch)
		}
	})
}

// TestFanInVerifyUnavailable_WireShape (#4792) pins the hand-maintained MCP wire
// mirror for the run-status fan_in_verify_unavailable block, driven from raw
// server-shaped bytes (the keys backend/internal/server pins in
// TestFanInVerifyUnavailable_EndToEnd), not the Go struct, so a mistyped json tag
// fails loudly instead of silently decoding nil (the #371-class trap). An
// old-backend body that omits the key decodes nil (the mixed-version degrade).
func TestFanInVerifyUnavailable_WireShape(t *testing.T) {
	runID := uuid.New()
	const block = `{"reason":"forge_not_wired","detail":"github client not wired",` +
		`"acceptance_stage_id":"stage-acc","note":"acceptance was released on an unverified consolidated head"}`
	want := runFanInVerifyUnavailable{
		Reason: "forge_not_wired", Detail: "github client not wired",
		AcceptanceStageID: "stage-acc", Note: "acceptance was released on an unverified consolidated head",
	}
	serve := func(t *testing.T, body string) *apiClient {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		return newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	}
	runBody := func(extra string) string {
		return `{"id":"` + runID.String() + `","state":"running","workflow_id":"feature_change"` + extra + `}`
	}

	t.Run("run populated", func(t *testing.T) {
		r, err := serve(t, runBody(`,"fan_in_verify_unavailable":`+block)).GetRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if r.FanInVerifyUnavailable == nil || *r.FanInVerifyUnavailable != want {
			t.Fatalf("Run.FanInVerifyUnavailable = %+v, want %+v (a tag does not byte-match the backend)", r.FanInVerifyUnavailable, want)
		}
	})
	t.Run("run old backend -> nil", func(t *testing.T) {
		r, err := serve(t, runBody("")).GetRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if r.FanInVerifyUnavailable != nil {
			t.Errorf("Run.FanInVerifyUnavailable = %+v, want nil", r.FanInVerifyUnavailable)
		}
	})
}

// --- W1: the WHOLE MCP wire, gh subprocess → request body (#2226) ---
//
// The gap the operator named: issue_fetch_test.go ends at the decode and the
// StartRun tests begin at an already-populated IssueContext, so the
// orchestration BETWEEN them could drop labels entirely while every unit test
// passes — and every legitimate label-constrained run would then fail closed.
// This drives a fake `gh issue view` through the real ghIssueCommand seam into
// fetchIssueViaGh, hands the result to StartRun, and asserts on the JSON body
// the backend actually RECEIVES.
func TestStartRun_W1_IssueLabels_ReachTheRequestBody(t *testing.T) {
	withFakeGh(t, `{"title":"Bump dep","body":"b","url":"https://github.com/x/y/issues/9","number":9,"labels":[{"name":"dependencies"},{"name":"area:backend"}]}`)

	ic, err := fetchIssueViaGh("x/y", 9)
	if err != nil {
		t.Fatalf("fetchIssueViaGh: %v", err)
	}

	var received map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &received); err != nil {
			t.Errorf("backend received a body that is not JSON: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + uuid.NewString() + `","repo":"x/y","workflow_id":"feature_change","state":"pending"}`))
	}))
	defer ts.Close()

	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	if _, _, err := c.StartRun(context.Background(), StartRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc",
		TriggerSource: "github_issue", IssueContext: ic,
	}); err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	got, _ := received["issue_context"].(map[string]any)
	if got == nil {
		t.Fatalf("request body carried no issue_context: %+v", received)
	}
	labels, _ := got["labels"].([]any)
	if len(labels) != 2 || labels[0] != "dependencies" || labels[1] != "area:backend" {
		t.Errorf("issue_context.labels on the wire = %+v, want the two fetched names — a dropped field here fails closed on EVERY labels-declaring workflow", got["labels"])
	}
}

// TestStartRun_W1_AppliesToOverride_ReachesTheRequestBody is the same
// serialization proof for the escape hatch: an override the client silently
// drops leaves the operator with a rejection and no way past it.
func TestStartRun_W1_AppliesToOverride_ReachesTheRequestBody(t *testing.T) {
	var received map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + uuid.NewString() + `","repo":"x/y","workflow_id":"feature_change","state":"pending"}`))
	}))
	defer ts.Close()

	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	if _, _, err := c.StartRun(context.Background(), StartRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc",
		TriggerSource:     "cli",
		AppliesToOverride: true, AppliesToOverrideReason: "one-off backport",
	}); err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if received["applies_to_override"] != true {
		t.Errorf("applies_to_override on the wire = %v, want true", received["applies_to_override"])
	}
	if received["applies_to_override_reason"] != "one-off backport" {
		t.Errorf("applies_to_override_reason on the wire = %v, want the operator's reason", received["applies_to_override_reason"])
	}
}

// TestStartRun_W1_OverrideOmittedWhenUnset keeps the default request byte-
// identical to a pre-#2226 one: omitempty means an ordinary run sends neither
// key, so the backend's DisallowUnknownFields decoder and every recorded
// fixture stay unaffected.
func TestStartRun_W1_OverrideOmittedWhenUnset(t *testing.T) {
	var received map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + uuid.NewString() + `","repo":"x/y","workflow_id":"feature_change","state":"pending"}`))
	}))
	defer ts.Close()

	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	if _, _, err := c.StartRun(context.Background(), StartRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: "cli",
	}); err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	for _, k := range []string{"applies_to_override", "applies_to_override_reason"} {
		if _, present := received[k]; present {
			t.Errorf("%s present on an ordinary create request; omitempty must keep it off the wire", k)
		}
	}
}

// TestArbitrateAcceptance_ClientWireShape pins the acceptance-arbitration
// request/response wire contract (E66.37 / #2474). A mistyped json tag on
// outcome_sequence would silently decode to 0, which is exactly the value that
// aliases "no outcome recorded" in the correlation rule — so this is pinned
// rather than assumed.
func TestArbitrateAcceptance_ClientWireShape(t *testing.T) {
	var gotPath string
	var received map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"run_id":"r","acceptance_gate_state":"acceptance_arbitrated","outcome_sequence":60,"arbitration_sequence":62,"already_recorded":true}`))
	}))
	defer ts.Close()

	runID := uuid.New()
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	res, err := c.ArbitrateAcceptance(context.Background(), runID, "class-5 all-skip", true)
	if err != nil {
		t.Fatalf("ArbitrateAcceptance: %v", err)
	}
	if gotPath != "/v0/runs/"+runID.String()+"/acceptance-arbitration" {
		t.Errorf("path = %q", gotPath)
	}
	if received["reason"] != "class-5 all-skip" {
		t.Errorf("reason on the wire = %v", received["reason"])
	}
	if received["acknowledge_failed_criteria"] != true {
		t.Errorf("acknowledge_failed_criteria on the wire = %v, want true", received["acknowledge_failed_criteria"])
	}
	if res.AcceptanceGateState != "acceptance_arbitrated" {
		t.Errorf("acceptance_gate_state = %q", res.AcceptanceGateState)
	}
	if res.OutcomeSequence != 60 || res.ArbitrationSequence != 62 {
		t.Errorf("sequences = %d/%d, want 60/62", res.OutcomeSequence, res.ArbitrationSequence)
	}
	if !res.AlreadyRecorded {
		t.Error("already_recorded = false, want true")
	}
}

// TestGetRunStageWait_PathQueryAndEnvelope pins the fishhawk_await_stage api
// client read (#2491): the GET path is /v0/runs/{run}/stages/{stage}; a
// positive waitSeconds appends ?wait=<n> and is CLAMPED to
// awaitStagePerCallWaitSeconds; a non-positive value omits the query; and the
// top-level {state, terminal, failure_*} envelope decodes into RunStageWait.
func TestGetRunStageWait_PathQueryAndEnvelope(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	t.Run("wait forwarded and envelope decoded", func(t *testing.T) {
		var gotMethod, gotPath, gotQuery string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + stageID.String() + `","run_id":"` + runID.String() +
				`","type":"implement","state":"failed","terminal":true,"failure_category":"category-a","failure_reason":"boom"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		got, err := c.GetRunStageWait(context.Background(), runID, stageID, 10)
		if err != nil {
			t.Fatalf("GetRunStageWait: %v", err)
		}
		if gotMethod != http.MethodGet {
			t.Errorf("method = %q, want GET", gotMethod)
		}
		if gotPath != "/v0/runs/"+runID.String()+"/stages/"+stageID.String() {
			t.Errorf("path = %q", gotPath)
		}
		if gotQuery != "wait=10" {
			t.Errorf("query = %q, want wait=10", gotQuery)
		}
		if got.State != "failed" || !got.Terminal {
			t.Errorf("state/terminal = %q/%v, want failed/true", got.State, got.Terminal)
		}
		if got.Type != "implement" {
			t.Errorf("type = %q, want implement", got.Type)
		}
		if got.FailureCategory == nil || *got.FailureCategory != "category-a" {
			t.Errorf("failure_category = %v, want category-a", got.FailureCategory)
		}
		if got.FailureReason == nil || *got.FailureReason != "boom" {
			t.Errorf("failure_reason = %v, want boom", got.FailureReason)
		}
	})

	t.Run("wait clamped to the per-call ceiling", func(t *testing.T) {
		var gotQuery string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":"running","terminal":false}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		if _, err := c.GetRunStageWait(context.Background(), runID, stageID, 999); err != nil {
			t.Fatalf("GetRunStageWait: %v", err)
		}
		want := "wait=" + strconv.Itoa(awaitStagePerCallWaitSeconds)
		if gotQuery != want {
			t.Errorf("query = %q, want %q (clamped to the per-call ceiling)", gotQuery, want)
		}
	})

	t.Run("non-positive wait omits the query", func(t *testing.T) {
		var gotQuery string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":"succeeded","terminal":true}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		if _, err := c.GetRunStageWait(context.Background(), runID, stageID, 0); err != nil {
			t.Fatalf("GetRunStageWait: %v", err)
		}
		if gotQuery != "" {
			t.Errorf("query = %q, want empty (no ?wait for a single read)", gotQuery)
		}
	})

	t.Run("http error surfaces as apiError", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"boom"}}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		if _, err := c.GetRunStageWait(context.Background(), runID, stageID, 0); err == nil {
			t.Fatal("expected an error on a 500 response")
		}
	})
}

// TestSubmitApproval_SendsSliceAddScopeFilesBody pins the apiClient half of the
// #2515 wire contract directly against a real HTTP server: SubmitApproval must
// POST add_scope_files_to_slice to /v0/stages/{id}/approvals with keys and
// paths byte-identical to what the caller passed (the backend's
// DisallowUnknownFields decoder rejects any drift in the field name), and must
// OMIT the field entirely when the caller passes nil so a flat-plan approve
// body is unchanged by this change.
func TestSubmitApproval_SendsSliceAddScopeFilesBody(t *testing.T) {
	stageID := uuid.New()
	perSlice := map[string][]string{"tools slice": {"backend/internal/mcpserver/tools.go"}}

	var gotMethod, gotPath string
	var gotRaw map[string]any
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotRaw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+uuid.NewString()+`","state":"succeeded"}`)
	})

	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "restore the dropped file",
		"kuhlman-labs", nil, nil, perSlice, nil, nil, nil, false, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v0/stages/"+stageID.String()+"/approvals" {
		t.Errorf("request = %s %s, want POST /v0/stages/%s/approvals", gotMethod, gotPath, stageID)
	}
	raw, err := json.Marshal(gotRaw["add_scope_files_to_slice"])
	if err != nil {
		t.Fatalf("marshal decoded field: %v", err)
	}
	if want := `{"tools slice":["backend/internal/mcpserver/tools.go"]}`; string(raw) != want {
		t.Errorf("add_scope_files_to_slice on the wire = %s, want %s", raw, want)
	}

	// nil → the key must be absent, not present-and-null.
	gotRaw = nil
	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "plain approve",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, false, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval (no slice map): %v", err)
	}
	if _, present := gotRaw["add_scope_files_to_slice"]; present {
		t.Errorf("add_scope_files_to_slice present on a no-targeting approve body: %#v", gotRaw)
	}
}

// TestSubmitApproval_SendsAmendAcceptanceCriteriaBody pins the apiClient half of
// the #2581 wire contract against a real HTTP server: SubmitApproval must POST
// amend_acceptance_criteria with the id/action/reason/statement tags byte-
// identical to what the caller passed (the backend's DisallowUnknownFields
// decoder rejects any drift in a field name), and must OMIT the key entirely
// when the caller passes nil so an amendment-less approve body is unchanged.
func TestSubmitApproval_SendsAmendAcceptanceCriteriaBody(t *testing.T) {
	stageID := uuid.New()
	amendments := []AcceptanceCriteriaAmendment{
		{ID: "crit-2", Action: "retire", Reason: "condition 1 dropped the surface it asserts"},
		{ID: "crit-3", Action: "restate", Reason: "narrowed at the gate", Statement: "the gate refuses instead of warning"},
	}

	var gotRaw map[string]any
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotRaw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+uuid.NewString()+`","state":"succeeded"}`)
	})

	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "narrowed the design",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, false, amendments, "", ""); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	raw, err := json.Marshal(gotRaw["amend_acceptance_criteria"])
	if err != nil {
		t.Fatalf("marshal decoded field: %v", err)
	}
	// The handler decodes into map[string]any, so re-marshalling sorts keys —
	// the assertion is on the field NAMES and values, not their emitted order.
	want := `[{"action":"retire","id":"crit-2","reason":"condition 1 dropped the surface it asserts"},` +
		`{"action":"restate","id":"crit-3","reason":"narrowed at the gate","statement":"the gate refuses instead of warning"}]`
	if string(raw) != want {
		t.Errorf("amend_acceptance_criteria on the wire = %s, want %s", raw, want)
	}

	// nil → the key must be absent, not present-and-null.
	gotRaw = nil
	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "plain approve",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, false, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval (no amendments): %v", err)
	}
	if _, present := gotRaw["amend_acceptance_criteria"]; present {
		t.Errorf("amend_acceptance_criteria present on an amendment-less approve body: %#v", gotRaw)
	}
}

// TestHealthz_DecodesProcessStart pins the #2712 restart-boundary read: the
// client parses process_start into a time.Time and reports ProcessStartOK,
// and it sends NO Authorization header (the endpoint is unauthenticated by
// contract and carries no run-scoped data).
func TestHealthz_DecodesProcessStart(t *testing.T) {
	const iso = "2026-08-15T09:30:15.123456789Z"
	var gotAuth, gotPath string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","version":"dev","git_sha":"abc","start_nonce":"n1","process_start":"`+iso+`"}`)
	})

	info, err := c.Healthz(context.Background())
	if err != nil {
		t.Fatalf("Healthz: %v", err)
	}
	if gotPath != "/healthz" {
		t.Errorf("path = %q, want /healthz", gotPath)
	}
	if gotAuth != "" {
		t.Errorf("Authorization header = %q, want none (the probe is unauthenticated)", gotAuth)
	}
	if !info.ProcessStartOK {
		t.Fatal("ProcessStartOK = false for a well-formed process_start")
	}
	want, _ := time.Parse(time.RFC3339Nano, iso)
	if !info.ProcessStart.Equal(want) {
		t.Errorf("ProcessStart = %v, want %v", info.ProcessStart, want)
	}
	if info.StartNonce != "n1" || info.GitSHA != "abc" {
		t.Errorf("info = %+v, want the sibling fields decoded too", info)
	}
}

// TestHealthz_UndecidableBranches covers every way the boundary can fail to
// resolve. NONE may present a zero time.Time as a real boundary — a zero time
// compares as before every audit entry and would fabricate a strand.
func TestHealthz_UndecidableBranches(t *testing.T) {
	t.Run("absent process_start", func(t *testing.T) {
		c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"ok","version":"dev"}`)
		})
		info, err := c.Healthz(context.Background())
		if err != nil {
			t.Fatalf("Healthz: %v", err)
		}
		if info.ProcessStartOK {
			t.Error("ProcessStartOK = true with no process_start field")
		}
	})
	t.Run("unparseable process_start", func(t *testing.T) {
		c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"ok","process_start":"yesterday"}`)
		})
		info, err := c.Healthz(context.Background())
		if err != nil {
			t.Fatalf("Healthz: %v", err)
		}
		if info.ProcessStartOK {
			t.Error("ProcessStartOK = true for an unparseable process_start")
		}
		if !info.ProcessStart.IsZero() {
			t.Errorf("ProcessStart = %v, want the zero value left UNUSED (OK is the gate)", info.ProcessStart)
		}
	})
	t.Run("non-200", func(t *testing.T) {
		c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		if _, err := c.Healthz(context.Background()); err == nil {
			t.Fatal("want an error on a non-200 /healthz")
		}
	})
	t.Run("non-JSON body", func(t *testing.T) {
		c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "not json")
		})
		if _, err := c.Healthz(context.Background()); err == nil {
			t.Fatal("want an error on a non-JSON /healthz body")
		}
	})
	t.Run("unset baseURL", func(t *testing.T) {
		c := newAPIClient(config{})
		if _, err := c.Healthz(context.Background()); err == nil {
			t.Fatal("want an error when baseURL is unset")
		}
	})
}

// TestReconcileRunReviews_PostsAndDecodes pins the #2712 recovery call: a POST
// to the run-scoped path, the bearer forwarded, and the per-stage rows decoded.
func TestReconcileRunReviews_PostsAndDecodes(t *testing.T) {
	runID := uuid.New()
	var gotMethod, gotPath, gotAuth string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","terminated":true,"stages":[`+
			`{"stage":"plan","configured_agents":2,"landed_before":1,"synthesized":1},`+
			`{"stage":"implement","skipped":true,"skip_reason":"no_review_started_entry"}]}`)
	})

	res, err := c.ReconcileRunReviews(context.Background(), runID)
	if err != nil {
		t.Fatalf("ReconcileRunReviews: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if want := "/v0/runs/" + runID.String() + "/reviews/reconcile"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if gotAuth != "Bearer tok-test" {
		t.Errorf("Authorization = %q, want the bearer forwarded", gotAuth)
	}
	if !res.Terminated || len(res.Stages) != 2 {
		t.Fatalf("res = %+v, want terminated with 2 stage rows", res)
	}
	if res.Stages[0].Synthesized != 1 || res.Stages[0].LandedBefore != 1 || res.Stages[0].ConfiguredAgents != 2 {
		t.Errorf("plan row = %+v, want configured 2 / landed_before 1 / synthesized 1", res.Stages[0])
	}
	if !res.Stages[1].Skipped || res.Stages[1].SkipReason != "no_review_started_entry" {
		t.Errorf("implement row = %+v, want the skip reason decoded", res.Stages[1])
	}
}

// TestReconcileRunReviews_ErrorEnvelope covers the refusal path: the backend's
// typed envelope surfaces as *apiError rather than a decode failure.
func TestReconcileRunReviews_ErrorEnvelope(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"run_not_found","message":"no run with that id"}}`)
	})

	_, err := c.ReconcileRunReviews(context.Background(), uuid.New())
	if err == nil {
		t.Fatal("want an error on a 404")
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.Code != "run_not_found" || ae.StatusCode != http.StatusNotFound {
		t.Fatalf("error = %v, want a typed *apiError run_not_found/404", err)
	}
}

// TestRecordMergeObservation_PostsAndDecodes pins the #3136 observe call: a
// bodiless POST to the run-scoped path, the bearer forwarded, and every mirrored
// json tag round-tripped.
//
// merged_at and observed_at are seeded with two DISTINCT timestamps and asserted
// by VALUE. That is deliberate: self-paired identical values would let a
// transposed pair of json tags on the client mirror pass unnoticed (the #371
// hand-maintained-wire-mirror class).
func TestRecordMergeObservation_PostsAndDecodes(t *testing.T) {
	runID := uuid.New()
	var gotMethod, gotPath, gotAuth string
	var gotBody []byte
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","already_recorded":false,`+
			`"observation":{"pull_request_url":"https://github.com/kuhlman-labs/fishhawk/pull/7",`+
			`"pull_request_number":7,"merge_commit_sha":"f00dbabe",`+
			`"merged_at":"2026-09-20T10:00:00Z","observed_at":"2026-09-23T11:30:00Z"}}`)
	})

	res, err := c.RecordMergeObservation(context.Background(), runID)
	if err != nil {
		t.Fatalf("RecordMergeObservation: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if want := "/v0/runs/" + runID.String() + "/record-merge-observation"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if gotAuth != "Bearer tok-test" {
		t.Errorf("Authorization = %q, want the bearer forwarded", gotAuth)
	}
	// The endpoint takes NO request body; the client must not invent one.
	if len(gotBody) != 0 {
		t.Errorf("request body = %q, want empty — the endpoint reads only the run_id path value", gotBody)
	}
	if res.RunID != runID.String() || res.AlreadyRecorded {
		t.Fatalf("res = %+v, want the run id decoded and already_recorded false", res)
	}
	if res.Observation.PullRequestURL != "https://github.com/kuhlman-labs/fishhawk/pull/7" {
		t.Errorf("pull_request_url = %q", res.Observation.PullRequestURL)
	}
	if res.Observation.PullRequestNumber != 7 {
		t.Errorf("pull_request_number = %d, want 7", res.Observation.PullRequestNumber)
	}
	if res.Observation.MergeCommitSHA != "f00dbabe" {
		t.Errorf("merge_commit_sha = %q", res.Observation.MergeCommitSHA)
	}
	if res.Observation.MergedAt != "2026-09-20T10:00:00Z" {
		t.Errorf("merged_at = %q, want the FORGE timestamp; a transposed tag would land observed_at here",
			res.Observation.MergedAt)
	}
	if res.Observation.ObservedAt != "2026-09-23T11:30:00Z" {
		t.Errorf("observed_at = %q, want the observation timestamp; a transposed tag would land merged_at here",
			res.Observation.ObservedAt)
	}
}

// TestRecordMergeObservation_ErrorEnvelope covers the refusal path: a named 409
// surfaces as *apiError carrying the backend's code verbatim rather than being
// flattened into a decode failure.
func TestRecordMergeObservation_ErrorEnvelope(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"record_merge_observation_pr_not_merged","message":"not merged"}}`)
	})

	_, err := c.RecordMergeObservation(context.Background(), uuid.New())
	if err == nil {
		t.Fatal("want an error on a 409")
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.Code != "record_merge_observation_pr_not_merged" ||
		ae.StatusCode != http.StatusConflict {
		t.Fatalf("error = %v, want a typed *apiError record_merge_observation_pr_not_merged/409", err)
	}
}

// TestReconcileMerge_PostsAndDecodes pins the #3083 settle call: a bodiless POST
// to the run-scoped path with both row arrays and the run state decoded.
func TestReconcileMerge_PostsAndDecodes(t *testing.T) {
	runID := uuid.New()
	var gotMethod, gotPath, gotAuth string
	var gotBody []byte
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`",`+
			`"superseded":[{"stage_id":"11111111-1111-1111-1111-111111111111","stage_type":"acceptance",`+
			`"from_state":"awaiting_input","reason":"merge_superseded"}],`+
			`"repaired":[{"stage_id":"22222222-2222-2222-2222-222222222222","stage_type":"implement",`+
			`"from_state":"superseded","reason":"missing_audit_row"}],"run_state":"succeeded"}`)
	})

	res, err := c.ReconcileMerge(context.Background(), runID, false)
	if err != nil {
		t.Fatalf("ReconcileMerge: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if want := "/v0/runs/" + runID.String() + "/reconcile-merge"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if gotAuth != "Bearer tok-test" {
		t.Errorf("Authorization = %q, want the bearer forwarded", gotAuth)
	}
	// supersedeStranded=false must stay wire-identical to the pre-#4222 verb:
	// no body at all, not even {"supersede_stranded":false}.
	if len(gotBody) != 0 {
		t.Errorf("request body = %q, want empty — supersede_stranded=false sends no body", gotBody)
	}
	if res.RunState != "succeeded" {
		t.Errorf("run_state = %q, want succeeded", res.RunState)
	}
	if len(res.Superseded) != 1 || res.Superseded[0].StageID != "11111111-1111-1111-1111-111111111111" ||
		res.Superseded[0].StageType != "acceptance" || res.Superseded[0].FromState != "awaiting_input" ||
		res.Superseded[0].Reason != "merge_superseded" {
		t.Errorf("superseded = %+v, want every mirrored tag decoded", res.Superseded)
	}
	if len(res.Repaired) != 1 || res.Repaired[0].StageID != "22222222-2222-2222-2222-222222222222" ||
		res.Repaired[0].FromState != "superseded" {
		t.Errorf("repaired = %+v, want every mirrored tag decoded", res.Repaired)
	}
}

// TestReconcileMerge_ErrorEnvelope covers the refusal path for the settle verb.
func TestReconcileMerge_ErrorEnvelope(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"reconcile_merge_not_applicable","message":"nothing to supersede"}}`)
	})

	_, err := c.ReconcileMerge(context.Background(), uuid.New(), false)
	if err == nil {
		t.Fatal("want an error on a 409")
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.Code != "reconcile_merge_not_applicable" ||
		ae.StatusCode != http.StatusConflict {
		t.Fatalf("error = %v, want a typed *apiError reconcile_merge_not_applicable/409", err)
	}
}

// TestReconcileMerge_SupersedeStrandedSendsExactBody pins the #4222 opt-in
// wire shape: supersedeStranded=true sends EXACTLY {"supersede_stranded":true}
// with a JSON content type. The backend decodes with DisallowUnknownFields, so
// any extra key would be a 400; the literal is the same one
// server/merge_supersede_stranded_test.go posts (supersedeStrandedBody), the
// cross-boundary seam this package cannot import.
func TestReconcileMerge_SupersedeStrandedSendsExactBody(t *testing.T) {
	runID := uuid.New()
	var gotBody []byte
	var gotContentType string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotContentType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`",`+
			`"superseded":[{"stage_id":"33333333-3333-3333-3333-333333333333","stage_type":"implement",`+
			`"from_state":"running","reason":"operator_reconcile_stranded"}],"repaired":[],"run_state":"succeeded"}`)
	})

	res, err := c.ReconcileMerge(context.Background(), runID, true)
	if err != nil {
		t.Fatalf("ReconcileMerge: %v", err)
	}
	if string(gotBody) != `{"supersede_stranded":true}` {
		t.Errorf("request body = %q, want exactly {\"supersede_stranded\":true}", gotBody)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}
	if len(res.Superseded) != 1 || res.Superseded[0].Reason != "operator_reconcile_stranded" ||
		res.Superseded[0].FromState != "running" {
		t.Errorf("superseded = %+v, want the stranded row decoded", res.Superseded)
	}
}

// TestRecordMergeObservation_DecodesSourceFields pins the two #4222 provenance
// fields on the observation mirror: a transposed or misspelled tag would
// silently decode to "".
func TestRecordMergeObservation_DecodesSourceFields(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"r","already_recorded":false,"observation":{`+
			`"pull_request_url":"https://github.com/x/y/pull/224","pull_request_number":224,`+
			`"merge_commit_sha":"abc","merged_at":"2026-09-20T10:00:00Z","observed_at":"2026-09-23T11:30:00Z",`+
			`"credential_source":"repository_installation","pull_request_url_source":"pull_request_opened_audit"}}`)
	})

	res, err := c.RecordMergeObservation(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("RecordMergeObservation: %v", err)
	}
	if res.Observation.CredentialSource != "repository_installation" {
		t.Errorf("credential_source = %q, want repository_installation", res.Observation.CredentialSource)
	}
	if res.Observation.PullRequestURLSource != "pull_request_opened_audit" {
		t.Errorf("pull_request_url_source = %q, want pull_request_opened_audit", res.Observation.PullRequestURLSource)
	}
}

// reapConditionalGoldenPath is the ONE shared cross-boundary artifact (the
// operator's binding CONDITION 3 on E67.51 / #2699). Two duplicated literals,
// one per package, could drift apart silently while LOOKING like a seam test, so
// a SINGLE golden request body lives in the server package's testdata and BOTH
// sides READ IT — reading across package directories by relative path is fine in
// Go tests. The test below asserts these exact
// bytes are what apiClient.ReportStageFailureFrom writes on the wire, and
// server/reap_failure_test.go's TestReapStageFailure_GoldenConditionalBodyTakes-
// ConditionalPath feeds the SAME bytes through the real handler. Neither side
// inlines a copy, so editing the file reddens whichever side has drifted.
//
// ACCURACY NOTE: backend/internal/server does NOT import this package (the /mcp
// route is an injected seam, mcproute.go, precisely so that edge does not exist
// and cannot cycle in THIS package's test binary). The import that works is the
// one this file already takes — mcpserver's tests importing server — so a full
// in-process end-to-end test IS possible here (TestStageProgress_CrossBoundary-
// EndToEnd above drives a real server.Handler over httptest). The golden body is
// the artifact CONDITION 3 specified, not a substitute for an impossible test.
const reapConditionalGoldenPath = "../server/testdata/reap_conditional_request.json"

// readReapConditionalGolden reads the shared golden body, trimming only the
// file's trailing newline.
func readReapConditionalGolden(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(reapConditionalGoldenPath)
	if err != nil {
		t.Fatalf("read golden body: %v", err)
	}
	return bytes.TrimSpace(raw)
}

// TestReportStageFailureFrom_WritesGoldenConditionalBody is the client half of
// the cross-boundary seam: the bytes ReportStageFailureFrom puts on the wire for
// a conditional reap must equal the shared golden body EXACTLY. A JSON-tag
// rename, a field reorder, or a dropped expected_state on this side reddens it;
// the same file driven through the real handler on the server side reddens there.
func TestReportStageFailureFrom_WritesGoldenConditionalBody(t *testing.T) {
	var got []byte
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})
	})

	if _, err := c.ReportStageFailureFrom(context.Background(), uuid.New(), uuid.New(),
		"dispatched", 0, "C", "operator_reap_stranded_stage", "runner exited 7 without settling", 7); err != nil {
		t.Fatalf("ReportStageFailureFrom: %v", err)
	}
	want := readReapConditionalGolden(t)
	if !bytes.Equal(got, want) {
		t.Errorf("wire body mismatch\n got: %s\nwant: %s\n(the golden body is the SHARED artifact at %s — "+
			"do not inline a copy to make this pass)", got, want, reapConditionalGoldenPath)
	}
}

// TestReportStageFailureFrom_OmitsExpectedStateWhenUnconditional pins the other
// half of the presence contract at the CLIENT: an empty expectedState emits NO
// expected_state key at all, so the detached reaper's and run_children's
// spawn-error compensation's bodies are byte-identical to what they were before
// #2699 — and the server's presence check (which 400s a present-but-empty value)
// is never handed an empty string by this client.
func TestReportStageFailureFrom_OmitsExpectedStateWhenUnconditional(t *testing.T) {
	var got []byte
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})
	})

	// The DELEGATION path — ReportStageFailure, the signature every unconditional
	// caller still uses — so this is a regression control on those callers too.
	if _, err := c.ReportStageFailure(context.Background(), uuid.New(), uuid.New(),
		0, "C", "runner_failed", "exit 2", 2); err != nil {
		t.Fatalf("ReportStageFailure: %v", err)
	}
	if bytes.Contains(got, []byte("expected_state")) {
		t.Errorf("unconditional body carries an expected_state key: %s", got)
	}
	// A decode into map[string]any is the unambiguous absence check: a present
	// key with an empty value would fail here even if the substring check above
	// were loosened.
	var decoded map[string]any
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if _, present := decoded["expected_state"]; present {
		t.Errorf("expected_state present in an unconditional body: %s", got)
	}
}

// TestReportStageFailureFrom_413RetryKeepsPrecondition is the counterfactual
// vehicle for the pin surviving the AGGRESSIVE 413 retry. A first POST that 413s
// re-marshals both text fields with the aggressive cap and re-POSTs once; that
// retry body MUST still carry expected_state. Dropping it there would turn a
// 413-retried conditional reap into an UNPINNED one — a silent downgrade at
// exactly the moment (an oversized diagnostic from a stranded stage) the pin
// matters most.
func TestReportStageFailureFrom_413RetryKeepsPrecondition(t *testing.T) {
	var bodies [][]byte
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, raw)
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "body_too_large"}})
			return
		}
		_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})
	})

	if _, err := c.ReportStageFailureFrom(context.Background(), uuid.New(), uuid.New(),
		"running", 0, "C", "short reason", strings.Repeat("d", 200*1024), 2); err != nil {
		t.Fatalf("ReportStageFailureFrom: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("calls = %d, want exactly 2 (413 then one aggressive retry)", len(bodies))
	}
	for i, raw := range bodies {
		var decoded struct {
			ExpectedState *string `json:"expected_state"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal body %d: %v", i, err)
		}
		if decoded.ExpectedState == nil || *decoded.ExpectedState != "running" {
			t.Errorf("body %d expected_state = %v, want \"running\" (the 413 retry must NOT downgrade to an unpinned reap)",
				i, decoded.ExpectedState)
		}
	}
	if len(bodies[1]) >= len(bodies[0]) {
		t.Errorf("aggressive body %d not smaller than first %d", len(bodies[1]), len(bodies[0]))
	}
}

// TestSubmitApproval_SendsSliceMoveScopeFilesBody pins the apiClient half of the
// #2596 wire contract against a real HTTP server: SubmitApproval must POST
// move_scope_files_to_slice when supplied, and OMIT the key entirely when nil
// (omitempty) so a no-move approve body is byte-identical to today.
func TestSubmitApproval_SendsSliceMoveScopeFilesBody(t *testing.T) {
	stageID := uuid.New()
	move := map[string][]string{"tools slice": {"backend/internal/mcpserver/tools.go"}}

	var gotMethod, gotPath string
	var gotRaw map[string]any
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotRaw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+uuid.NewString()+`","state":"succeeded"}`)
	})

	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "relocate the file",
		"kuhlman-labs", nil, nil, nil, move, nil, nil, false, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v0/stages/"+stageID.String()+"/approvals" {
		t.Errorf("request = %s %s, want POST /v0/stages/%s/approvals", gotMethod, gotPath, stageID)
	}
	raw, err := json.Marshal(gotRaw["move_scope_files_to_slice"])
	if err != nil {
		t.Fatalf("marshal decoded field: %v", err)
	}
	if want := `{"tools slice":["backend/internal/mcpserver/tools.go"]}`; string(raw) != want {
		t.Errorf("move_scope_files_to_slice on the wire = %s, want %s", raw, want)
	}

	// nil → the key must be absent, not present-and-null.
	gotRaw = nil
	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "plain approve",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, false, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval (no move map): %v", err)
	}
	if _, present := gotRaw["move_scope_files_to_slice"]; present {
		t.Errorf("move_scope_files_to_slice present on a no-move approve body: %#v", gotRaw)
	}
}

// TestCreateCampaign_GroomingSourceOnTheWire pins the client's REQUEST
// encoding and its RESPONSE decoding for the #2238 block in one place: the
// typed grooming_source rides the POST body, and the campaign's durable
// grooming_source provenance decodes back off the response.
func TestCreateCampaign_GroomingSourceOnTheWire(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.createCampaignResp = Campaign{
		ID:   "c1",
		Repo: "x/y",
		GroomingSource: map[string]any{
			"source_run_id":       "r1",
			"report_content_hash": "sha256:abc",
			"ordered_refs":        []any{"issue:30", "issue:10"},
		},
	}
	r := newResolver(srv, nil)

	got, err := r.api.CreateCampaign(context.Background(), campaignCreateRequest{
		Repo: "x/y", GroomingSource: &campaignGroomingSource{RunID: "r1", Limit: 3, AllowSuperseded: true}})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	sent := fb.createCampaignBody.GroomingSource
	if sent == nil || sent.RunID != "r1" || sent.Limit != 3 || !sent.AllowSuperseded {
		t.Fatalf("POST body grooming_source = %+v, want run_id=r1 limit=3 allow_superseded=true", sent)
	}
	if got.GroomingSource["report_content_hash"] != "sha256:abc" {
		t.Errorf("decoded Campaign.GroomingSource = %v, want the report content hash carried through", got.GroomingSource)
	}
}

// --- issue-set client timeout (E54.59 / #3113) ---

// TestIssueSetClientTimeoutExceedsPermittedServerBudget is the RELATIONSHIP
// PIN: the MCP client's issue-set timeout must sit ABOVE the server's PERMITTED
// MAXIMUM issue-set resolution budget, not merely above its shipped default. If
// it did not, an operator who raised FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET
// toward the maximum would put the client back in the position of giving up
// first — a bare transport error carrying no counts, which is the #3113 defect.
//
// This pin compares two constants, so it is NECESSARY BUT NOT SUFFICIENT (the
// operator said so explicitly). The two holes it structurally cannot see are
// covered by TestCreateCampaign_EffectiveBudgetIsClampedOnTheWire (a Config
// built above the maximum still yields the ceiling, observed through the wire)
// and TestCreateCampaign_BudgetSpanCoversPreResolutionWork (the server's
// deadline is anchored at handler entry, so the one-minute margin does not have
// to absorb unbounded pre-resolution work).
func TestIssueSetClientTimeoutExceedsPermittedServerBudget(t *testing.T) {
	if issueSetClientTimeout <= server.MaxIssueSetResolutionBudget {
		t.Fatalf("issueSetClientTimeout = %s, want STRICTLY GREATER than server.MaxIssueSetResolutionBudget = %s — otherwise a permitted server budget lets the client abort first and the operator sees a bare transport error instead of the 504's counts",
			issueSetClientTimeout, server.MaxIssueSetResolutionBudget)
	}
	// The client must also actually be WIRED with that constant; a pin on an
	// unused constant proves nothing about the running system.
	c := newAPIClient(config{backendURL: "http://example.invalid", apiToken: "t"})
	if c.httpIssueSet == nil {
		t.Fatal("newAPIClient built no httpIssueSet client")
	}
	if c.httpIssueSet.Timeout != issueSetClientTimeout {
		t.Errorf("httpIssueSet.Timeout = %s, want %s", c.httpIssueSet.Timeout, issueSetClientTimeout)
	}
	// And it must not be the 30s short client — that IS the pre-#3113 routing.
	if c.httpIssueSet == c.http {
		t.Error("httpIssueSet is the 30s short client — CreateCampaign would still abort at 30s")
	}
}

// TestCreateCampaign_RoutesThroughTheIssueSetClient proves the ROUTING, which
// the constant pin above cannot see: CreateCampaign must actually use
// httpIssueSet. The seam is observable without waiting minutes — set httpIssueSet
// to a client that fails every request via a sentinel transport, and assert
// CreateCampaign surfaces the sentinel. A CreateCampaign still routed through
// c.http would reach the stub and return a campaign instead.
func TestCreateCampaign_RoutesThroughTheIssueSetClient(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + uuid.NewString() + `","repo":"kuhlman-labs/fishhawk","state":"pending"}`))
	}))
	t.Cleanup(stub.Close)

	c := newAPIClient(config{backendURL: stub.URL, apiToken: "t"})
	c.httpIssueSet = &http.Client{Transport: sentinelRoundTripper{}}
	_, err := c.CreateCampaign(context.Background(), campaignCreateRequest{
		Repo: "kuhlman-labs/fishhawk", Items: []string{"issue:101"}})
	if err == nil {
		t.Fatal("CreateCampaign succeeded — it did NOT route through httpIssueSet")
	}
	if !errors.Is(err, errSentinelTransport) {
		t.Fatalf("error = %v, want the httpIssueSet sentinel — CreateCampaign is routed through some other client", err)
	}
}

var errSentinelTransport = errors.New("sentinel: issue-set client")

type sentinelRoundTripper struct{}

func (sentinelRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errSentinelTransport
}

// TestCreateCampaignDecodesServerTimeout504 is the ORDERING DISCRIMINATION: a
// backend slower than the OLD 30s short-client wall would have allowed still
// reaches the client, which decodes the server's own 504 with its counts intact.
// Its CONTROL (the second subtest) shortens the client timeout BELOW the
// server's response latency and asserts a transport error and NO 504 — proving
// it is the ORDERING of the two timeouts, and not the response body, that
// produces the numbered refusal.
//
// The stub is a REACHABLE in-test server, not an unreachable address: pointing
// at an unreachable host would produce a transport error whether or not the
// ordering held, which would green the control vacuously.
func TestCreateCampaignDecodesServerTimeout504(t *testing.T) {
	// serverLatency stands in for a SHORT injected server budget: the stub sleeps
	// this long and then emits the real 504 envelope the server writes.
	serverLatency := timescale.D(300 * time.Millisecond)
	envelope := `{"error":{"code":"issue_set_resolution_timeout","message":"resolving the campaign's issue set exceeded the server's budget","details":{"resolved":37,"items_total":60,"suggested_grooming_order_limit":37,"budget_seconds":120}}}`
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(serverLatency)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = w.Write([]byte(envelope))
	}))
	t.Cleanup(stub.Close)

	t.Run("client outlasts the server and decodes the 504", func(t *testing.T) {
		c := newAPIClient(config{backendURL: stub.URL, apiToken: "t"})
		// The shipped issueSetClientTimeout is 11 minutes; the test shortens it to
		// a value still WELL ABOVE the stub's latency to keep the run fast. The
		// ORDERING (client wait > server latency) is what is under test here; the
		// shipped constant's own ordering is pinned by the relationship test.
		c.httpIssueSet = &http.Client{Timeout: timescale.D(10 * time.Second)}
		_, err := c.CreateCampaign(context.Background(), campaignCreateRequest{
			Repo: "kuhlman-labs/fishhawk", Items: []string{"issue:101"}})
		var ae *apiError
		if !errors.As(err, &ae) {
			t.Fatalf("error = %v (%T), want *apiError decoded from the server's 504", err, err)
		}
		if ae.StatusCode != http.StatusGatewayTimeout {
			t.Errorf("StatusCode = %d, want 504", ae.StatusCode)
		}
		if ae.Code != "issue_set_resolution_timeout" {
			t.Errorf("Code = %q, want issue_set_resolution_timeout", ae.Code)
		}
		for key, want := range map[string]float64{
			"resolved": 37, "items_total": 60, "suggested_grooming_order_limit": 37, "budget_seconds": 120,
		} {
			got, ok := ae.Details[key].(float64)
			if !ok {
				t.Errorf("Details[%q] = %#v, want a JSON number", key, ae.Details[key])
				continue
			}
			if got != want {
				t.Errorf("Details[%q] = %v, want %v", key, got, want)
			}
		}
	})

	t.Run("CONTROL: client gives up first and the counts are lost", func(t *testing.T) {
		c := newAPIClient(config{backendURL: stub.URL, apiToken: "t"})
		// Client wall BELOW the server's latency — the pre-#3113 ordering.
		c.httpIssueSet = &http.Client{Timeout: serverLatency / 3}
		_, err := c.CreateCampaign(context.Background(), campaignCreateRequest{
			Repo: "kuhlman-labs/fishhawk", Items: []string{"issue:101"}})
		if err == nil {
			t.Fatal("CreateCampaign succeeded, want a transport error")
		}
		var ae *apiError
		if errors.As(err, &ae) {
			t.Fatalf("error = %v, want a TRANSPORT error and NOT an *apiError — with the client giving up first the server's 504 (and its counts) never arrive", err)
		}
	})
}

// --- E64.62 / #3202: the rebase verb's 202 conflict-resolution arm ---

// TestRebaseRunBranch_Decodes202ConflictResolution is the LEGIBILITY pin.
// apiClient.do's only status branch is >= 400, so a 202 is decoded EXACTLY
// like a 200 — meaning that WITHOUT the conflict_resolution_* fields on
// RebaseBranchResult a triggered pass would surface as a success-shaped result
// with an empty new head and no signal at all, which reads as "advance
// succeeded, head unchanged" and is strictly worse than the loud 422 it
// replaces. Deleting those fields makes this test go red on the empty-signal
// result rather than on a decode error, so the assertion is on the SIGNAL, not
// on the struct shape.
func TestRebaseRunBranch_Decodes202ConflictResolution(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.NewString()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/rebase-branch") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","pr_number":77,`+
			`"branch":"fishhawk/run/cr","base_ref":"main",`+
			`"prior_head_sha":"aaaa1111","new_head_sha":"","merge_commit_sha":"",`+
			`"mechanism_note":"...","conflict_resolution_triggered":true,`+
			`"conflict_resolution_stage_id":"`+stageID+`",`+
			`"conflict_resolution_pass":1,`+
			`"conflict_resolution_note":"NOTHING was written to the run branch by this call"}`)
	}))
	defer ts.Close()

	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	res, err := c.RebaseRunBranch(context.Background(), runID, "conflict", false)
	if err != nil {
		t.Fatalf("RebaseRunBranch on a 202 = %v, want nil (202 is not an error)", err)
	}
	if !res.ConflictResolutionTriggered {
		t.Error("a 202 must decode as a TRIGGERED pass; without the signal this result is indistinguishable from a success that advanced nothing")
	}
	if res.ConflictResolutionStageID != stageID {
		t.Errorf("conflict_resolution_stage_id = %q, want %q", res.ConflictResolutionStageID, stageID)
	}
	if res.ConflictResolutionPass != 1 {
		t.Errorf("conflict_resolution_pass = %d, want 1", res.ConflictResolutionPass)
	}
	if !strings.Contains(res.ConflictResolutionNote, "NOTHING was written") {
		t.Errorf("conflict_resolution_note = %q, want the nothing-was-written statement", res.ConflictResolutionNote)
	}
	// A 202 must never look like an advance.
	if res.NewHeadSHA != "" || res.MergeCommitSHA != "" {
		t.Errorf("202 decoded new_head_sha=%q merge_commit_sha=%q, want both empty",
			res.NewHeadSHA, res.MergeCommitSHA)
	}
}

// TestRebaseRunBranch_Decodes200WithoutConflictResolution is the differential
// control: an ordinary 200 must carry NO conflict-resolution signal, so the
// new fields cannot make every successful advance look like a triggered pass.
func TestRebaseRunBranch_Decodes200WithoutConflictResolution(t *testing.T) {
	runID := uuid.New()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","new_head_sha":"bbbb2222","mechanism_note":"..."}`)
	}))
	defer ts.Close()

	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	res, err := c.RebaseRunBranch(context.Background(), runID, "", false)
	if err != nil {
		t.Fatalf("RebaseRunBranch = %v", err)
	}
	if res.ConflictResolutionTriggered || res.ConflictResolutionStageID != "" ||
		res.ConflictResolutionPass != 0 || res.ConflictResolutionNote != "" {
		t.Errorf("a clean 200 must carry no conflict-resolution signal: %+v", res)
	}
	if res.NewHeadSHA != "bbbb2222" {
		t.Errorf("new_head_sha = %q, want bbbb2222", res.NewHeadSHA)
	}
}

// TestRebaseRunBranch_DecodesPostMergeHeadRead pins the hand mirror of the
// backend's #4199 post-merge read fields, with the tags spelled exactly as
// the backend's rebaseBranchResponse emits them: a tag renamed on either side
// decodes to the zero value and this test goes red.
func TestRebaseRunBranch_DecodesPostMergeHeadRead(t *testing.T) {
	runID := uuid.New()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","new_head_sha":"bbbb2222","merge_commit_sha":"bbbb2222","mechanism_note":"...",`+
			`"post_merge_head_read":"read_after_write_lag",`+
			`"post_merge_head_read_note":"post_merge_head_read=read_after_write_lag: NOT a concurrent push"}`)
	}))
	defer ts.Close()

	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	res, err := c.RebaseRunBranch(context.Background(), runID, "", false)
	if err != nil {
		t.Fatalf("RebaseRunBranch = %v", err)
	}
	if res.PostMergeHeadRead != "read_after_write_lag" {
		t.Errorf("post_merge_head_read = %q, want read_after_write_lag", res.PostMergeHeadRead)
	}
	if !strings.Contains(res.PostMergeHeadReadNote, "NOT a concurrent push") {
		t.Errorf("post_merge_head_read_note = %q, want the lag note", res.PostMergeHeadReadNote)
	}
}

// --- ADR-090 / #4018: the rebase verb's merge-candidate verify fields ---

// TestRebaseRunBranch_DecodesMergeCandidateVerify pins the hand mirror of the
// backend's merge_candidate_verify_* rebase fields. The tags are spelled here
// exactly as the backend's rebaseBranchResponse emits them, so a tag renamed
// on either side decodes to the zero value and this test goes red on the
// missing signal — a triggered pass must never read as a plain advance.
func TestRebaseRunBranch_DecodesMergeCandidateVerify(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.NewString()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","new_head_sha":"cccc3333","mechanism_note":"...",`+
			`"merge_candidate_verify_state":"in_flight","merge_candidate_verify_triggered":true,`+
			`"merge_candidate_verify_stage_id":"`+stageID+`",`+
			`"merge_candidate_verify_note":"dispatch with fishhawk_dispatch_stage",`+
			`"merge_candidate_verify_refusal":"none"}`)
	}))
	defer ts.Close()

	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	res, err := c.RebaseRunBranch(context.Background(), runID, "", false)
	if err != nil {
		t.Fatalf("RebaseRunBranch = %v", err)
	}
	if res.MergeCandidateVerifyState != "in_flight" {
		t.Errorf("merge_candidate_verify_state = %q, want in_flight", res.MergeCandidateVerifyState)
	}
	if !res.MergeCandidateVerifyTriggered {
		t.Error("merge_candidate_verify_triggered = false, want true")
	}
	if res.MergeCandidateVerifyStageID != stageID {
		t.Errorf("merge_candidate_verify_stage_id = %q, want %q", res.MergeCandidateVerifyStageID, stageID)
	}
	if !strings.Contains(res.MergeCandidateVerifyNote, "fishhawk_dispatch_stage") {
		t.Errorf("merge_candidate_verify_note = %q, want the dispatch next step", res.MergeCandidateVerifyNote)
	}
	if res.MergeCandidateVerifyRefusal != "none" {
		t.Errorf("merge_candidate_verify_refusal = %q, want none", res.MergeCandidateVerifyRefusal)
	}
}

// TestRebaseRunBranch_SendsRerunFailedVerify pins the #4391 wire hop: the
// rerun flag reaches the backend under the exact key rerun_failed_verify
// (absent when false, so an older backend sees today's body), and the
// response's merge_candidate_verify_rerun decodes.
func TestRebaseRunBranch_SendsRerunFailedVerify(t *testing.T) {
	for _, rerun := range []bool{true, false} {
		t.Run(fmt.Sprintf("rerun=%v", rerun), func(t *testing.T) {
			runID := uuid.New()
			var got map[string]any
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &got)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","already_up_to_date":true,"mechanism_note":"...",`+
					`"merge_candidate_verify_state":"in_flight","merge_candidate_verify_triggered":true,`+
					`"merge_candidate_verify_rerun":true}`)
			}))
			defer ts.Close()

			c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
			res, err := c.RebaseRunBranch(context.Background(), runID, "infra flake", rerun)
			if err != nil {
				t.Fatalf("RebaseRunBranch = %v", err)
			}
			v, present := got["rerun_failed_verify"]
			if rerun && v != true {
				t.Errorf("request rerun_failed_verify = %v (present=%v), want true; body %v", v, present, got)
			}
			if !rerun && present {
				t.Errorf("request carries rerun_failed_verify=%v with the flag off; want it absent", v)
			}
			if got["reason"] != "infra flake" || got["confirm"] != true {
				t.Errorf("request reason/confirm = %v/%v, want the reason and confirm=true", got["reason"], got["confirm"])
			}
			if !res.MergeCandidateVerifyRerun {
				t.Error("merge_candidate_verify_rerun = false, want true (decoded from the response)")
			}
		})
	}
}

// TestSubmitApproval_SendsClaimsAllOpenPlanConcernsBody pins the apiClient half
// of the #3318 wire contract against a real HTTP server: the shorthand must
// arrive under the exact key claims_all_open_plan_concerns (the backend's
// DisallowUnknownFields decoder rejects any drift in the name, and a silently
// dropped field would simply expand nothing), and must be ABSENT entirely when
// the caller passes false — the omitempty pin that keeps a non-shorthand
// approve body byte-identical to pre-#3318.
func TestSubmitApproval_SendsClaimsAllOpenPlanConcernsBody(t *testing.T) {
	stageID := uuid.New()

	var gotMethod, gotPath string
	var gotRaw map[string]any
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotRaw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+uuid.NewString()+`","state":"succeeded"}`)
	})

	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "conditions answer the whole ledger",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, true, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v0/stages/"+stageID.String()+"/approvals" {
		t.Errorf("request = %s %s, want POST /v0/stages/%s/approvals", gotMethod, gotPath, stageID)
	}
	if gotRaw["claims_all_open_plan_concerns"] != true {
		t.Errorf("claims_all_open_plan_concerns = %v, want true: %#v", gotRaw["claims_all_open_plan_concerns"], gotRaw)
	}

	// false → the key must be absent, not present-and-false.
	gotRaw = nil
	if _, err := c.SubmitApproval(context.Background(), stageID, "approve", "plain approve",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, false, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval (no shorthand): %v", err)
	}
	if _, present := gotRaw["claims_all_open_plan_concerns"]; present {
		t.Errorf("claims_all_open_plan_concerns present on a shorthand-less approve body: %#v", gotRaw)
	}
}

// TestBulkWaiveConcerns_PostsRunScopedPath pins the bulk waive client half: the
// RUN-scoped path (which is what makes the same-run invariant structural), the
// body's ids + single reason, and the decoded per-item result list.
func TestBulkWaiveConcerns_PostsRunScopedPath(t *testing.T) {
	runID := uuid.New()
	ids := []string{uuid.NewString(), uuid.NewString()}

	var gotMethod, gotPath string
	var gotRaw map[string]any
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotRaw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"run_id":"`+runID.String()+`","reason":"r","waived":1,"failed":1,"results":[`+
			`{"concern_id":"`+ids[0]+`","applied":true,"state":"waived","state_reason":"r"},`+
			`{"concern_id":"`+ids[1]+`","applied":false,"error_code":"concern_waive_conflict","error":"raced"}]}`)
	})

	res, err := c.BulkWaiveConcerns(context.Background(), runID, ids, "r", "tradeoff", "one extra round trip per merge", false)
	if err != nil {
		t.Fatalf("BulkWaiveConcerns: %v", err)
	}
	// The judgement and its cost reach the backend body verbatim (ADR-117 D1,
	// #4840): the backend, not the client, is the authority that checks them.
	if gotRaw["judgement"] != "tradeoff" || gotRaw["tradeoff_cost"] != "one extra round trip per merge" {
		t.Errorf("body judgement/tradeoff_cost = %v/%v, want tradeoff + the cost", gotRaw["judgement"], gotRaw["tradeoff_cost"])
	}
	if gotMethod != http.MethodPost || gotPath != "/v0/runs/"+runID.String()+"/concerns/waive" {
		t.Errorf("request = %s %s, want POST /v0/runs/%s/concerns/waive", gotMethod, gotPath, runID)
	}
	rawIDs, _ := gotRaw["concern_ids"].([]any)
	if len(rawIDs) != 2 || rawIDs[0] != ids[0] || rawIDs[1] != ids[1] {
		t.Errorf("body concern_ids = %v, want %v in order", gotRaw["concern_ids"], ids)
	}
	if gotRaw["reason"] != "r" {
		t.Errorf("body reason = %v, want r", gotRaw["reason"])
	}
	if _, present := gotRaw["delegated"]; present {
		t.Errorf("delegated present on a non-delegated bulk waive body: %#v", gotRaw)
	}
	if res.Waived != 1 || res.Failed != 1 || len(res.Results) != 2 {
		t.Fatalf("decoded result = %+v, want waived 1 / failed 1 / 2 results", res)
	}
	if !res.Results[0].Applied || res.Results[0].State != "waived" {
		t.Errorf("results[0] = %+v, want applied waived", res.Results[0])
	}
	if res.Results[1].Applied || res.Results[1].ErrorCode != "concern_waive_conflict" {
		t.Errorf("results[1] = %+v, want applied=false error_code=concern_waive_conflict", res.Results[1])
	}
}

// TestConcernVerbClients_ForwardJudgement pins the client half of ADR-117 D1
// (#4840) on all four human concern verbs: a supplied judgement and
// tradeoff_cost reach the request body under exactly those keys (the server's
// json tags), and an omitted pair is ABSENT from the body (omitempty), never
// an empty string, so the backend's own required-judgement refusal is the one
// that answers. The client never refuses a missing judgement itself.
func TestConcernVerbClients_ForwardJudgement(t *testing.T) {
	id, runID := uuid.New(), uuid.New()
	calls := []struct {
		name string
		path string
		call func(c *apiClient, judgement, cost string) error
	}{
		{"waive", "/v0/concerns/" + id.String() + "/waive", func(c *apiClient, j, tc string) error {
			_, err := c.WaiveConcern(context.Background(), id, "r", j, tc)
			return err
		}},
		{"bulk waive", "/v0/runs/" + runID.String() + "/concerns/waive", func(c *apiClient, j, tc string) error {
			_, err := c.BulkWaiveConcerns(context.Background(), runID, []string{id.String()}, "r", j, tc, false)
			return err
		}},
		{"resolve", "/v0/runs/" + runID.String() + "/concerns/resolve", func(c *apiClient, j, tc string) error {
			_, err := c.ResolveConcerns(context.Background(), runID, []string{id.String()}, "re-ran it", j, tc)
			return err
		}},
		{"defer", "/v0/concerns/" + id.String() + "/defer", func(c *apiClient, j, tc string) error {
			_, err := c.DeferConcern(context.Background(), id, DeferConcernParams{ParentEpic: "#1", Judgement: j, TradeoffCost: tc})
			return err
		}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			var gotRaw map[string]any
			c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotRaw = nil
				_ = json.NewDecoder(r.Body).Decode(&gotRaw)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			})

			if err := tc.call(c, "tradeoff", "slower merge path"); err != nil {
				t.Fatalf("call with a judgement: %v", err)
			}
			if gotPath != tc.path {
				t.Errorf("path = %q, want %q", gotPath, tc.path)
			}
			if gotRaw["judgement"] != "tradeoff" || gotRaw["tradeoff_cost"] != "slower merge path" {
				t.Errorf("body = %#v, want judgement tradeoff + tradeoff_cost forwarded verbatim", gotRaw)
			}

			if err := tc.call(c, "", ""); err != nil {
				t.Fatalf("call without a judgement must reach the backend (no local pre-check): %v", err)
			}
			for _, k := range []string{"judgement", "tradeoff_cost"} {
				if v, present := gotRaw[k]; present {
					t.Errorf("body key %q = %#v on an omitted value, want the key absent", k, v)
				}
			}
		})
	}
}

// TestRunConcernItem_DecodesClaimedByApproval pins the hand-maintained wire
// mirror for the #3318 marker: the backend's claimed_by_approval must decode
// onto RunConcernItem. A json-tag drift here yields a silent false — never an
// error — so the marker would vanish from every MCP consumer with nothing red.
func TestRunConcernItem_DecodesClaimedByApproval(t *testing.T) {
	var item RunConcernItem
	if err := json.Unmarshal([]byte(`{"id":"x","stage_kind":"plan","state":"raised","claimed_by_approval":true}`), &item); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !item.ClaimedByApproval {
		t.Error("claimed_by_approval decoded to false — the json tag does not byte-match the backend's field")
	}
	// Self-paired against the SAME shape with the marker absent, so the
	// assertion above cannot be satisfied by a field that is always true.
	var unmarked RunConcernItem
	if err := json.Unmarshal([]byte(`{"id":"x","stage_kind":"plan","state":"raised"}`), &unmarked); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if unmarked.ClaimedByApproval {
		t.Error("claimed_by_approval decoded to true from a body that omits it")
	}
}

// TestOnboardingReviewer_ModelFieldsDecode pins the #3578 client mirror: the
// three additive model-validity fields decode from a readiness reviewer object,
// and priced is a THREE-state pointer — a non-nil false when present, nil when
// the payload omits it (never coerced to a bare false).
func TestOnboardingReviewer_ModelFieldsDecode(t *testing.T) {
	const body = `[
	  {"provider": "codex", "model": "gpt-mystery", "available": true,
	   "model_status": "verified",
	   "model_hint": "unpriced: usage under this model is recorded at $0 (estimated)",
	   "priced": false},
	  {"provider": "anthropic", "available": false, "model_status": "rejected",
	   "model_hint": "model \"x\" is not a known \"anthropic\" model (did you mean \"y\"?); available: y"}
	]`
	var got []OnboardingReviewer
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].ModelStatus != "verified" || got[0].Priced == nil || *got[0].Priced {
		t.Errorf("codex = %+v, want verified + non-nil false priced", got[0])
	}
	if !strings.Contains(got[0].ModelHint, "$0") {
		t.Errorf("codex ModelHint = %q, want the $0 note", got[0].ModelHint)
	}
	if got[1].ModelStatus != "rejected" || got[1].Priced != nil {
		t.Errorf("anthropic = %+v, want rejected + nil priced (omitted)", got[1])
	}
	if !strings.Contains(got[1].ModelHint, "did you mean") {
		t.Errorf("anthropic ModelHint = %q, want a did-you-mean", got[1].ModelHint)
	}
}

// TestOnboardingReadinessReport_TraceStoreMirrorsBackendTags pins the #3600
// trace_store mirror: EVERY field carries a distinct non-empty value, so a
// json-tag typo on any one decodes to its zero value and fails here rather
// than passing on a zero-valued fixture.
func TestOnboardingReadinessReport_TraceStoreMirrorsBackendTags(t *testing.T) {
	const body = `{"repo": "acme/widgets", "forge": "github",
	  "app": {"installed": false}, "spec": {"source": "unavailable"},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []},
	  "trace_store": {"configured": true, "kind": "memory",
	    "note": "trace-store-note-sentinel", "remediation": "trace-store-remediation-sentinel"}}`
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ts := got.TraceStore
	if ts == nil {
		t.Fatalf("TraceStore = nil, want the decoded object")
	}
	if !ts.Configured {
		t.Errorf("Configured = false, want true")
	}
	for _, f := range []struct{ name, got, want string }{
		{"Kind", ts.Kind, "memory"},
		{"Note", ts.Note, "trace-store-note-sentinel"},
		{"Remediation", ts.Remediation, "trace-store-remediation-sentinel"},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q", f.name, f.got, f.want)
		}
	}
}

// TestOnboardingReadinessReport_TraceStoreAbsentOrNullKeepsNil pins the
// pointer: an absent key (a pre-#3600 fishhawkd) and an explicit JSON null
// both decode to nil — never a zero-valued rung whose kind is "".
func TestOnboardingReadinessReport_TraceStoreAbsentOrNullKeepsNil(t *testing.T) {
	for name, body := range map[string]string{
		"absent": `{"repo": "a/b", "app": {"installed": true}, "spec": {"source": "fetched"}, "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`,
		"null":   `{"repo": "a/b", "app": {"installed": true}, "spec": {"source": "fetched"}, "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}, "trace_store": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			var got OnboardingReadinessReport
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got.TraceStore != nil {
				t.Errorf("TraceStore = %+v, want nil", *got.TraceStore)
			}
		})
	}
}

// TestOnboardingReadinessReport_ReviewGroundingMirrorsBackendTags pins the
// #3625 review_grounding mirror: EVERY field — including every field of the
// nested adapter row — carries a DISTINCT non-empty value, so a json-tag typo
// on any one decodes to its zero value and fails here rather than passing on a
// zero-valued fixture.
func TestOnboardingReadinessReport_ReviewGroundingMirrorsBackendTags(t *testing.T) {
	const body = `{"repo": "acme/widgets", "forge": "github",
	  "app": {"installed": false}, "spec": {"source": "unavailable"},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []},
	  "review_grounding": {"enabled": true,
	    "adapters": [{"adapter": "adapter-sentinel", "bound": "bound-sentinel", "note": "adapter-note-sentinel"}],
	    "note": "grounding-note-sentinel", "remediation": "grounding-remediation-sentinel"}}`
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rg := got.ReviewGrounding
	if rg == nil {
		t.Fatalf("ReviewGrounding = nil, want the decoded object")
	}
	if !rg.Enabled {
		t.Errorf("Enabled = false, want true")
	}
	if len(rg.Adapters) != 1 {
		t.Fatalf("Adapters = %+v, want exactly one decoded row", rg.Adapters)
	}
	for _, f := range []struct{ name, got, want string }{
		{"Note", rg.Note, "grounding-note-sentinel"},
		{"Remediation", rg.Remediation, "grounding-remediation-sentinel"},
		{"Adapters[0].Adapter", rg.Adapters[0].Adapter, "adapter-sentinel"},
		{"Adapters[0].Bound", rg.Adapters[0].Bound, "bound-sentinel"},
		{"Adapters[0].Note", rg.Adapters[0].Note, "adapter-note-sentinel"},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q", f.name, f.got, f.want)
		}
	}
}

// TestOnboardingReadinessReport_ReviewGroundingAbsentOrNullKeepsNil pins the
// pointer: an absent key (a pre-#3625 fishhawkd) and an explicit JSON null
// both decode to nil — never a zero-valued rung whose enabled is false, a
// verdict about the deployment's posture no read established.
func TestOnboardingReadinessReport_ReviewGroundingAbsentOrNullKeepsNil(t *testing.T) {
	for name, body := range map[string]string{
		"absent": `{"repo": "a/b", "app": {"installed": true}, "spec": {"source": "fetched"}, "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`,
		"null":   `{"repo": "a/b", "app": {"installed": true}, "spec": {"source": "fetched"}, "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}, "review_grounding": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			var got OnboardingReadinessReport
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got.ReviewGrounding != nil {
				t.Errorf("ReviewGrounding = %+v, want nil", *got.ReviewGrounding)
			}
		})
	}
}

// TestOnboardingReadinessReport_WorkItemProviderMirrorsBackendTags pins the
// #3646 work_item_provider mirror: EVERY field — including a MULTI-ELEMENT
// registered array — carries a DISTINCT non-empty value, so a json-tag typo on
// any one decodes to its zero value and fails here rather than passing on a
// zero-valued fixture.
func TestOnboardingReadinessReport_WorkItemProviderMirrorsBackendTags(t *testing.T) {
	const body = `{"repo": "acme/widgets", "forge": "github",
	  "app": {"installed": false}, "spec": {"source": "unavailable"},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []},
	  "work_item_provider": {"status": "status-sentinel", "provider": "provider-sentinel",
	    "registered": ["registered-one-sentinel", "registered-two-sentinel"],
	    "campaign_sources": ["source-one-sentinel", "source-two-sentinel"],
	    "reason": "reason-sentinel", "note": "wip-note-sentinel",
	    "missing_hint": "wip-hint-sentinel"}}`
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	wp := got.WorkItemProvider
	if wp == nil {
		t.Fatalf("WorkItemProvider = nil, want the decoded object")
	}
	for _, f := range []struct{ name, got, want string }{
		{"Status", wp.Status, "status-sentinel"},
		{"Provider", wp.Provider, "provider-sentinel"},
		{"Reason", wp.Reason, "reason-sentinel"},
		{"Note", wp.Note, "wip-note-sentinel"},
		{"MissingHint", wp.MissingHint, "wip-hint-sentinel"},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q", f.name, f.got, f.want)
		}
	}
	// A MULTI-element array, so a tag that decoded only the first entry (or
	// coerced the array to a scalar) fails here.
	want := []string{"registered-one-sentinel", "registered-two-sentinel"}
	if len(wp.Registered) != len(want) {
		t.Fatalf("Registered = %v, want %v", wp.Registered, want)
	}
	for i, id := range want {
		if wp.Registered[i] != id {
			t.Errorf("Registered[%d] = %q, want %q", i, wp.Registered[i], id)
		}
	}
	// campaign_sources (#3658), also multi-element for the same reason.
	wantSources := []string{"source-one-sentinel", "source-two-sentinel"}
	if len(wp.CampaignSources) != len(wantSources) {
		t.Fatalf("CampaignSources = %v, want %v", wp.CampaignSources, wantSources)
	}
	for i, src := range wantSources {
		if wp.CampaignSources[i] != src {
			t.Errorf("CampaignSources[%d] = %q, want %q", i, wp.CampaignSources[i], src)
		}
	}
}

// TestOnboardingReadinessReport_WorkItemProviderAbsentOrNullKeepsNil pins the
// pointer: an absent key (a pre-#3646 fishhawkd) and an explicit JSON null both
// decode to nil — never a zero-valued rung whose status is "", a verdict
// outside the registered|unregistered|unknown vocabulary that no read made.
func TestOnboardingReadinessReport_WorkItemProviderAbsentOrNullKeepsNil(t *testing.T) {
	for name, body := range map[string]string{
		"absent": `{"repo": "a/b", "app": {"installed": true}, "spec": {"source": "fetched"}, "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`,
		"null":   `{"repo": "a/b", "app": {"installed": true}, "spec": {"source": "fetched"}, "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}, "work_item_provider": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			var got OnboardingReadinessReport
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got.WorkItemProvider != nil {
				t.Errorf("WorkItemProvider = %+v, want nil", *got.WorkItemProvider)
			}
		})
	}
}

// TestMergeRun_AlreadyMergedWireShape pins the E45.87 / #3622 additive decode:
// the four new merge 200 fields round-trip, and a LEGACY body omitting them all
// decodes to false / false / "" / "" (the additive-compatibility control, so an
// older backend can never make the tool claim the PR was already merged).
func TestMergeRun_AlreadyMergedWireShape(t *testing.T) {
	runID := uuid.New()

	t.Run("already_merged body round-trips every new field", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"merge_queued":false,"verdict_sequence":42,` +
				`"pr_url":"https://github.com/x/y/pull/7","already_recorded":true,` +
				`"already_merged":true,"merge_observation_recorded":true,` +
				`"run_state":"running","message":"already merged; reconcile-merge to settle"}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.MergeRun(context.Background(), runID, "ship it")
		if err != nil {
			t.Fatalf("MergeRun: %v", err)
		}
		if !res.AlreadyMerged || !res.MergeObservationRecorded {
			t.Errorf("already_merged=%v merge_observation_recorded=%v, want true/true",
				res.AlreadyMerged, res.MergeObservationRecorded)
		}
		if res.MergeQueued {
			t.Error("merge_queued = true, want false on the already-merged arm")
		}
		if res.RunState != "running" {
			t.Errorf("run_state = %q, want running", res.RunState)
		}
		if res.Message != "already merged; reconcile-merge to settle" {
			t.Errorf("message = %q", res.Message)
		}
	})

	t.Run("legacy body omitting the new fields decodes to zero values", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"merge_queued":true,"verdict_sequence":42,"already_recorded":false}`))
		}))
		defer ts.Close()
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

		res, err := c.MergeRun(context.Background(), runID, "ship it")
		if err != nil {
			t.Fatalf("MergeRun: %v", err)
		}
		if res.AlreadyMerged || res.MergeObservationRecorded || res.RunState != "" || res.Message != "" {
			t.Errorf("legacy decode = %+v, want already_merged:false observation:false run_state:\"\" message:\"\"", res)
		}
		if !res.MergeQueued {
			t.Error("merge_queued = false; the legacy dispatch path must stay byte-compatible")
		}
	})
}

// TestRunConcerns_SupersededImplement_WireBoundary is the #3618 approval
// condition 1: the SERVER-emitted superseded_implement key must decode through
// the client's REAL unmarshal path into a non-nil SupersededImplement, and that
// decoded Run must then classify as implement_gate_settled_after_supersede.
//
// The key string is not hand-asserted against a copy of itself. It is EXTRACTED
// from the body a REAL server.Server emits over httptest against a REAL
// pgtest-backed concern store (a superseded implement concern seeded through
// concern.ApplyResolution exactly as retryStageAs discards one), so the literal
// this test compares the client tag against is the tag server/runs.go actually
// emits. That closes the #371 hand-maintained-wire-mirror trap the field's own
// doc comment warns about: a client-side tag rename decodes to nil silently and
// the classifier falls back to implement_gate_settled — green without this test.
//
// COUNTERFACTUAL (executed): renaming the client tag to
// `superseded_implement_x` makes the decode assertion fail with
// `SupersededImplement = nil` and the classifier assertion fail with
// `state = implement_gate_settled`.
func TestRunConcerns_SupersededImplement_WireBoundary(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	concernRepo := concern.NewPostgresRepository(pool)

	row, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc",
		TriggerSource: runpkg.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := runRepo.TransitionRun(ctx, row.ID, runpkg.StateRunning); err != nil {
		t.Fatalf("transition run: %v", err)
	}
	stage, err := runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: row.ID, Sequence: 0, Type: runpkg.StageTypeImplement,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning, runpkg.StageStateSucceeded} {
		if _, err := runRepo.TransitionStage(ctx, stage.ID, to, nil); err != nil {
			t.Fatalf("transition stage %s: %v", to, err)
		}
	}

	// Two implement-review concerns, both DISCARDED by a retry. Seeded BY
	// CONSTRUCTION through ApplyResolution, never through the control under
	// test, so a client-tag mutation reddens the assertions below and not setup.
	raised, err := concernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID: row.ID, StageID: stage.ID, StageKind: concern.StageKindImplement,
		ReviewerModel: "claude-opus-4-8", OriginReviewSequence: 11,
		Concerns: []concern.RaisedConcern{
			{Severity: "high", Category: "correctness", Note: "the nil guard is missing"},
			{Severity: "medium", Category: "test-coverage", Note: "no counterfactual for the refusal"},
		},
	})
	if err != nil {
		t.Fatalf("InsertRaised: %v", err)
	}
	for _, c := range raised {
		if _, aerr := concernRepo.ApplyResolution(ctx, c.ID, concern.StateSuperseded, "superseded by retry attempt 2"); aerr != nil {
			t.Fatalf("ApplyResolution -> superseded: %v", aerr)
		}
	}

	s := server.New(server.Config{RunRepo: runRepo, ConcernRepo: concernRepo})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/v0/runs/" + row.ID.String())
	if err != nil {
		t.Fatalf("GET run: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET run status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	// (a) The SERVER-SIDE key, read out of the server's own output — this is the
	// literal the client tag must match.
	var rawTop map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawTop); err != nil {
		t.Fatalf("unmarshal top level: %v", err)
	}
	rawConcerns, ok := rawTop["concerns"]
	if !ok {
		t.Fatalf("server emitted no concerns block:\n%s", body)
	}
	var rawBlock map[string]json.RawMessage
	if err := json.Unmarshal(rawConcerns, &rawBlock); err != nil {
		t.Fatalf("unmarshal concerns block: %v", err)
	}
	const wireKey = "superseded_implement"
	serverValue, present := rawBlock[wireKey]
	if !present {
		keys := make([]string, 0, len(rawBlock))
		for k := range rawBlock {
			keys = append(keys, k)
		}
		t.Fatalf("server-emitted concerns block carries no %q key (keys: %v) — the client tag has nothing to match", wireKey, keys)
	}
	if string(serverValue) != "2" {
		t.Errorf("server %s = %s, want 2 (both discarded implement concerns)", wireKey, serverValue)
	}
	// The client tag is the SAME literal, read off the struct rather than
	// retyped: a rename on either side breaks this equality.
	field, ok := reflect.TypeOf(RunConcerns{}).FieldByName("SupersededImplement")
	if !ok {
		t.Fatal("RunConcerns has no SupersededImplement field")
	}
	clientKey := strings.Split(field.Tag.Get("json"), ",")[0]
	if clientKey != wireKey {
		// Errorf, not Fatalf: the decode and classifier assertions below are the
		// ones that show what a mismatch COSTS (a nil decode, then a gate that
		// reports the discard as a settle), so a tag rename must redden all three
		// rather than short-circuiting at the first.
		t.Errorf("client json tag = %q, want the server-emitted key %q — a mismatch decodes to nil SILENTLY", clientKey, wireKey)
	}

	// (b) The client's REAL unmarshal path over the SERVER's bytes.
	var decoded Run
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("client unmarshal of the server body: %v", err)
	}
	if decoded.Concerns == nil {
		t.Fatalf("client decoded a nil concerns block from:\n%s", body)
	}
	if decoded.Concerns.SupersededImplement == nil {
		t.Fatalf("client decoded SupersededImplement = nil from a body carrying %s:%s — the wire mirror is broken", wireKey, serverValue)
	}
	if got := *decoded.Concerns.SupersededImplement; got != 2 {
		t.Errorf("decoded SupersededImplement = %d, want 2", got)
	}
	// The open side must still read zero: the discard is what makes this gate
	// look settled.
	if decoded.Concerns.OpenImplement == nil || *decoded.Concerns.OpenImplement != 0 {
		t.Errorf("decoded OpenImplement = %v, want 0 (the retry discarded both)", decoded.Concerns.OpenImplement)
	}

	// (c) The decoded run drives the classifier: the gate must NOT report a
	// settle.
	na := nextActionsFor(&decoded,
		[]Stage{{ID: uuid.NewString(), Type: "plan", State: "succeeded"}, {ID: stage.ID.String(), Type: "implement", State: "succeeded"}},
		nil, &ReviewStatus{Stage: "implement", Status: "complete"}, nil, nil,
		false, false, false, "", "", releaseSignals{})
	if na == nil {
		t.Fatal("nextActionsFor returned nil for a settled implement gate")
	}
	if na.State != "implement_gate_settled_after_supersede" {
		t.Fatalf("state = %q, want implement_gate_settled_after_supersede (not implement_gate_settled) — a discard must not be reported as a settle", na.State)
	}
}

// TestRunMirror_DecodesCapabilities pins the client Run mirror's capabilities
// json tags against the backend runResponse/runCapabilities tags (#3628), over
// all THREE wire states the contract defines. A tag drift decodes the block to
// nil — the #371-class trap, here with the consequence that next_actions
// silently reverts to recommending a tool the deployment would refuse.
//
//   - ABSENT: an older backend, or a Run read off the LIST endpoint (which
//     deliberately omits the block) → nil, meaning UNDECIDABLE.
//   - PRESENT with []: this deployment registered NO feedback provider. The
//     block must decode NON-nil with a zero-length list, which is what makes
//     "positively none" distinguishable from "undecidable".
//   - PRESENT and non-empty: a provider is available.
func TestRunMirror_DecodesCapabilities(t *testing.T) {
	const head = `{"id":"11111111-1111-1111-1111-111111111111","repo":"x/y",` +
		`"workflow_id":"feature_change","workflow_sha":"deadbeef","trigger_source":"cli","state":"failed",`
	const tail = `"created_at":"2026-09-23T00:00:00Z","updated_at":"2026-09-23T00:00:00Z"}`

	t.Run("absent decodes to nil (undecidable)", func(t *testing.T) {
		var got Run
		if err := json.Unmarshal([]byte(head+tail), &got); err != nil {
			t.Fatalf("decode Run: %v", err)
		}
		if got.Capabilities != nil {
			t.Errorf("Run.Capabilities = %+v, want nil (the mixed-version / list-read degrade)", got.Capabilities)
		}
	})

	t.Run("empty list decodes non-nil (positively none)", func(t *testing.T) {
		var got Run
		body := head + `"capabilities":{"product_feedback_providers":[]},` + tail
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("decode Run: %v", err)
		}
		if got.Capabilities == nil {
			t.Fatal("Run.Capabilities = nil for a PRESENT block (json tag mismatch?) — " +
				"an empty list must stay distinguishable from an absent block")
		}
		if len(got.Capabilities.ProductFeedbackProviders) != 0 {
			t.Errorf("ProductFeedbackProviders = %v, want empty", got.Capabilities.ProductFeedbackProviders)
		}
	})

	t.Run("non-empty list decodes the ids", func(t *testing.T) {
		var got Run
		body := head + `"capabilities":{"product_feedback_providers":["github_projects"]},` + tail
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("decode Run: %v", err)
		}
		if got.Capabilities == nil {
			t.Fatal("Run.Capabilities = nil (json tag mismatch?)")
		}
		if len(got.Capabilities.ProductFeedbackProviders) != 1 ||
			got.Capabilities.ProductFeedbackProviders[0] != "github_projects" {
			t.Errorf("ProductFeedbackProviders = %v, want [github_projects] (inner json tag mismatch?)",
				got.Capabilities.ProductFeedbackProviders)
		}
	})

	// slice_integration (#4165): the server gate's own slice-integration
	// authority predicate. A block WITHOUT the key is an older backend
	// (undecidable → the C3 inference fallback); a present key decodes the
	// server's answer, including the reason on the unavailable side.
	t.Run("slice_integration absent from a present block decodes to nil (undecidable)", func(t *testing.T) {
		var got Run
		body := head + `"capabilities":{"product_feedback_providers":[]},` + tail
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("decode Run: %v", err)
		}
		if got.Capabilities == nil {
			t.Fatal("Run.Capabilities = nil for a PRESENT block (json tag mismatch?)")
		}
		if got.Capabilities.SliceIntegration != nil {
			t.Errorf("SliceIntegration = %+v, want nil (an older backend's block is undecidable)",
				got.Capabilities.SliceIntegration)
		}
	})

	t.Run("slice_integration available decodes", func(t *testing.T) {
		var got Run
		body := head + `"capabilities":{"product_feedback_providers":[],"slice_integration":{"available":true}},` + tail
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("decode Run: %v", err)
		}
		if got.Capabilities == nil || got.Capabilities.SliceIntegration == nil {
			t.Fatalf("Capabilities.SliceIntegration = nil for a PRESENT key (json tag mismatch?): %+v", got.Capabilities)
		}
		if !got.Capabilities.SliceIntegration.Available {
			t.Error("SliceIntegration.Available = false, want true (inner json tag mismatch?)")
		}
		if got.Capabilities.SliceIntegration.Reason != "" {
			t.Errorf("SliceIntegration.Reason = %q, want empty", got.Capabilities.SliceIntegration.Reason)
		}
	})

	t.Run("slice_integration unavailable decodes the reason", func(t *testing.T) {
		var got Run
		body := head + `"capabilities":{"product_feedback_providers":[],"slice_integration":{"available":false,"reason":"GitHub not configured"}},` + tail
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("decode Run: %v", err)
		}
		if got.Capabilities == nil || got.Capabilities.SliceIntegration == nil {
			t.Fatalf("Capabilities.SliceIntegration = nil for a PRESENT key (json tag mismatch?): %+v", got.Capabilities)
		}
		if got.Capabilities.SliceIntegration.Available {
			t.Error("SliceIntegration.Available = true, want false")
		}
		if got.Capabilities.SliceIntegration.Reason != "GitHub not configured" {
			t.Errorf("SliceIntegration.Reason = %q, want %q (inner json tag mismatch?)",
				got.Capabilities.SliceIntegration.Reason, "GitHub not configured")
		}
	})
}

// TestCampaignStatus_DecodesResolvedBy pins the #3563 client mirror: the
// backend's `resolved_by` on a CampaignItem decodes onto CampaignItem.ResolvedBy
// and so reaches the fishhawk_get_campaign_status tool output (the status
// response's items pass through verbatim).
//
// Without this the field is silently dropped by a json-tag typo and the operator
// cannot tell an issue-closed cancellation — which no verb can restart — from an
// operator cancellation, which start_run reopens.
//
// SELF-PAIRED against the SAME shape with the key ABSENT, so the assertion cannot
// be satisfied by a field that decodes to the marker unconditionally.
func TestCampaignStatus_DecodesResolvedBy(t *testing.T) {
	const body = `{
	  "campaign": {"id":"11111111-1111-1111-1111-111111111111","repo":"kuhlman-labs/fishhawk","state":"running"},
	  "items": [
	    {"id":"22222222-2222-2222-2222-222222222222","issue_ref":"issue:100","depends_on":[],
	     "state":"cancelled","resolved_by":"issue_closed"},
	    {"id":"33333333-3333-3333-3333-333333333333","issue_ref":"issue:101","depends_on":[],
	     "state":"cancelled"}
	  ],
	  "rollup": {"eligible":[],"human_led":[],"blocked":[],"running":[],"done":[],"failed":[],"cancelled":["issue:100","issue:101"],"paused":[]},
	  "next_action": {"action":"wait"}
	}`
	var st CampaignStatus
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(st.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(st.Items))
	}
	if st.Items[0].ResolvedBy != "issue_closed" {
		t.Errorf("items[0].resolved_by = %q, want issue_closed — the json tag does not byte-match the backend's field", st.Items[0].ResolvedBy)
	}
	// Self-paired: the same item shape with the key absent must decode to "".
	if st.Items[1].ResolvedBy != "" {
		t.Errorf("items[1].resolved_by = %q, want empty (the body omits the key)", st.Items[1].ResolvedBy)
	}
}

// TestSubmitApproval_SendsRejectClassBody pins the apiClient half of the
// #3729 wire contract against a real HTTP server, in BOTH directions: the
// class must arrive under the exact key `reject_class` (the backend's
// DisallowUnknownFields decoder rejects any drift in the name, and a silently
// dropped field would record nothing), and the key must be ABSENT entirely
// when the caller passes "" — the omitempty pin that keeps a classless reject
// body byte-identical to pre-#3729.
func TestSubmitApproval_SendsRejectClassBody(t *testing.T) {
	stageID := uuid.New()

	var gotMethod, gotPath string
	var gotRaw map[string]any
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotRaw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+uuid.NewString()+`","state":"failed"}`)
	})

	if _, err := c.SubmitApproval(context.Background(), stageID, "reject", "the file scope is wrong",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, false, nil, "", "scope"); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v0/stages/"+stageID.String()+"/approvals" {
		t.Errorf("request = %s %s, want POST /v0/stages/%s/approvals", gotMethod, gotPath, stageID)
	}
	if gotRaw["reject_class"] != "scope" {
		t.Errorf("reject_class = %v, want %q on the POSTed body: %#v", gotRaw["reject_class"], "scope", gotRaw)
	}

	// "" → the key must be absent, not present-and-empty.
	gotRaw = nil
	if _, err := c.SubmitApproval(context.Background(), stageID, "reject", "plain reject",
		"kuhlman-labs", nil, nil, nil, nil, nil, nil, false, nil, "", ""); err != nil {
		t.Fatalf("SubmitApproval (no class): %v", err)
	}
	if _, present := gotRaw["reject_class"]; present {
		t.Errorf("reject_class present on a classless reject body: %#v", gotRaw)
	}
}

// TestGetPrecedent_EncodesRepeatableParamsAndDecodesBody pins the apiClient half
// of the E75.3 / #3731 wire contract against a real HTTP server: the repeatable
// `paths` / `escalation_keys` parameters must arrive as REPEATED query values
// (a comma-joined single value would be read by the handler as one path whose
// name contains commas), an empty element must be dropped, and the ranked-item
// explanation fields must survive the decode.
func TestGetPrecedent_EncodesRepeatableParamsAndDecodesBody(t *testing.T) {
	var gotMethod, gotPath string
	var gotQuery url.Values
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"resolved_context":{"repo":"acme/widgets","decision_class":"plan_approval",
				"touched_paths":["a.go"],"touched_paths_total":3,"touched_paths_truncated":true,
				"escalation_keys":["k1"],"escalation_keys_total":1},
			"summary":{"count":1,"human":1,"delegated":0,"modal_outcome":"approve",
				"agreement_ratio":1,"doctrine_versions":["sha-1"],"hard_filter_only":0},
			"results":[{"source_sequence":42,"source_entry_hash":"deadbeef",
				"run_id":"11111111-1111-1111-1111-111111111111","repo":"acme/widgets",
				"decision_class":"plan_approval","outcome":"approve","reason_sequence":42,
				"reason_key":"reason","reason_excerpt":"approved before",
				"matched_keys":{"touched_path_prefixes":["backend"],"touched_path_prefixes_total":1,
					"escalation_keys":[],"escalation_keys_total":0},
				"score":{"touched_paths":0.3,"escalation_keys":0,"concern_category":0.25,
					"severity":0,"total":0.55}}],
			"truncated":false,
			"degraded":[{"reason":"audit_repo_unconfigured","detail":"d"}]}`)
	})

	res, err := c.GetPrecedent(context.Background(), PrecedentParams{
		DecisionClass:  "plan_approval",
		Repo:           "acme/widgets",
		Paths:          []string{"a.go", "", "b.go"},
		EscalationKeys: []string{"k1", "k2"},
		Limit:          5,
	})
	if err != nil {
		t.Fatalf("GetPrecedent: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/v0/precedent" {
		t.Errorf("request = %s %s, want GET /v0/precedent", gotMethod, gotPath)
	}
	if got := gotQuery["paths"]; len(got) != 2 || got[0] != "a.go" || got[1] != "b.go" {
		t.Errorf("paths = %v, want two REPEATED values [a.go b.go] with the empty element dropped", got)
	}
	if got := gotQuery["escalation_keys"]; len(got) != 2 {
		t.Errorf("escalation_keys = %v, want two repeated values", got)
	}
	if gotQuery.Get("limit") != "5" || gotQuery.Get("decision_class") != "plan_approval" {
		t.Errorf("scalar params lost: %v", gotQuery)
	}

	if res.Summary.Count != 1 || res.Summary.ModalOutcome != "approve" || res.Summary.AgreementRatio != 1 {
		t.Errorf("summary = %+v, want the decoded count/modal/ratio", res.Summary)
	}
	if !res.ResolvedContext.TouchedPathsTruncated || res.ResolvedContext.TouchedPathsTotal != 3 {
		t.Errorf("resolved context = %+v, want the truncation markers decoded", res.ResolvedContext)
	}
	if len(res.Results) != 1 {
		t.Fatalf("results = %d, want 1", len(res.Results))
	}
	it := res.Results[0]
	if it.SourceSequence != 42 || it.SourceEntryHash != "deadbeef" {
		t.Errorf("citation lost: %+v", it)
	}
	if it.ReasonExcerpt != "approved before" || it.ReasonKey != "reason" {
		t.Errorf("reason fields lost: %+v", it)
	}
	if it.Score.Total != 0.55 || it.Score.TouchedPaths != 0.3 {
		t.Errorf("score lost: %+v", it.Score)
	}
	if len(it.MatchedKeys.TouchedPathPrefixes) != 1 {
		t.Errorf("matched keys lost: %+v", it.MatchedKeys)
	}
	if len(res.Degraded) != 1 || res.Degraded[0].Reason != "audit_repo_unconfigured" {
		t.Errorf("degradations lost: %+v", res.Degraded)
	}
}

// TestGetCaptain_SendsRepoAndDecodes proves GetCaptain GETs /v0/captain?repo=
// and decodes claim_verified separately from identity_verified (E76.2 /
// #3765).
func TestGetCaptain_SendsRepoAndDecodes(t *testing.T) {
	var gotMethod, gotPath, gotQuery string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"repo":"x/y","captain":{"subject":"github:a","identity_verified":true,"claim_verified":false,"basis":"claimed","assigned_sequence":3,"assigned_entry_hash":"h3","assigned_at":"2026-09-01T00:00:00Z"},"pending_offer":null,"last_captain":"github:z","history":[],"history_total":3,"skipped_entries":0}`)
	})
	st, err := c.GetCaptain(context.Background(), "x/y")
	if err != nil {
		t.Fatalf("GetCaptain: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/v0/captain" || gotQuery != "repo=x%2Fy" {
		t.Errorf("request = %s %s?%s, want GET /v0/captain?repo=x%%2Fy", gotMethod, gotPath, gotQuery)
	}
	if st.Captain == nil || !st.Captain.IdentityVerified || st.Captain.ClaimVerified == nil || *st.Captain.ClaimVerified ||
		st.LastCaptain == nil || *st.LastCaptain != "github:z" || st.HistoryTotal != 3 {
		t.Errorf("decoded state = %+v", st)
	}
}

// TestPostCaptainVerb_PostsBodyAndDecodes proves PostCaptainVerb POSTs
// {repo, successor} to /v0/captain/{verb}, omitting an empty successor.
func TestPostCaptainVerb_PostsBodyAndDecodes(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"repo":"x/y","event":{"sequence":4,"entry_hash":"h4","category":"captain_handover_offered","at":"2026-09-01T00:00:00Z","payload":{"repo":"x/y"}},"captain":null,"pending_offer":null}`)
	})
	res, err := c.PostCaptainVerb(context.Background(), "offer", "x/y", "github:b")
	if err != nil {
		t.Fatalf("PostCaptainVerb offer: %v", err)
	}
	if _, err := c.PostCaptainVerb(context.Background(), "claim", "x/y", ""); err != nil {
		t.Fatalf("PostCaptainVerb claim: %v", err)
	}
	if paths[0] != "POST /v0/captain/offer" || bodies[0]["successor"] != "github:b" || bodies[0]["repo"] != "x/y" {
		t.Errorf("offer request = %s %v", paths[0], bodies[0])
	}
	if _, has := bodies[1]["successor"]; paths[1] != "POST /v0/captain/claim" || has {
		t.Errorf("claim request = %s %v, want no successor key", paths[1], bodies[1])
	}
	if res.Event.Sequence != 4 || res.Event.Category != "captain_handover_offered" {
		t.Errorf("decoded result = %+v", res)
	}
}

// TestCaptainClient_SurfacesAPIError proves both captain methods surface a
// non-2xx as the typed *apiError carrying the backend's refusal code.
func TestCaptainClient_SurfacesAPIError(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusForbidden, "captain_agent_identity_refused"},
		{http.StatusConflict, "captain_exists"},
		{http.StatusUnprocessableEntity, "captain_predicate_undeterminable"},
		{http.StatusNotImplemented, "captain_unconfigured"},
	} {
		c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, `{"error":{"code":"`+tc.code+`","message":"refused"}}`)
		})
		_, err := c.PostCaptainVerb(context.Background(), "claim", "x/y", "")
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != tc.status || ae.Code != tc.code {
			t.Errorf("PostCaptainVerb err = %v, want *apiError %d %s", err, tc.status, tc.code)
		}
		_, err = c.GetCaptain(context.Background(), "x/y")
		if !errors.As(err, &ae) || ae.Code != tc.code {
			t.Errorf("GetCaptain err = %v, want *apiError %s", err, tc.code)
		}
	}
}

// TestGetRepoDelegation_EncodesParamsAndDecodesBody pins the apiClient half of
// the E76.1 / #3747 wire contract against a real HTTP server: the repo goes into
// the PATH (never a query parameter), ref / source / workflow onto the query
// string, an empty value sends NO parameter (so the backend applies its own
// default rather than seeing an explicit empty one), and the projection decodes
// with its provenance, page list and escalation ceiling intact.
func TestGetRepoDelegation_EncodesParamsAndDecodesBody(t *testing.T) {
	var gotMethod, gotPath string
	var gotQuery url.Values
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"repo":"acme/widgets","source":"ref","ref":"main","workflow_sha":"blobsha",
			"spec_version":"2","schema_major":2,"content_hash":"viewhash",
			"workflows":[{"id":"feature_change","autonomy":"high",
				"matrix":[{"action":"merge","mode":"auto","condition":"gates_resolved_ci_green","source":"tier"}],
				"must_page_human":["plan_rejection"],
				"model_policy":{"strategy":"explicit_defaults","defaults":{"plan":"m1"},"allowed":["m1"]},
				"escalations":[{"match":{"paths":["backend/**"],"trigger":["diff"]},
					"max_autonomy":"medium","approvals":{"count":2,"member_of":"g","min_permission":"maintain"},
					"ceiling_matrix":[{"action":"merge","mode":"gated","source":"escalation"}]}],
				"content_hash":"wfhash"}]}`)
	})

	res, err := c.GetRepoDelegation(context.Background(), RepoDelegationParams{
		Repo: "acme/widgets", Ref: "main", Source: "ref", Workflow: "",
	})
	if err != nil {
		t.Fatalf("GetRepoDelegation: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/v0/repos/acme/widgets/delegation" {
		t.Errorf("request = %s %s, want GET /v0/repos/acme/widgets/delegation", gotMethod, gotPath)
	}
	if gotQuery.Get("ref") != "main" || gotQuery.Get("source") != "ref" {
		t.Errorf("query = %v, want ref=main source=ref", gotQuery)
	}
	if _, present := gotQuery["workflow"]; present {
		t.Errorf("an empty workflow sent a parameter anyway: %v", gotQuery)
	}
	if _, present := gotQuery["repo"]; present {
		t.Errorf("repo leaked onto the query string: %v", gotQuery)
	}

	if res.Repo != "acme/widgets" || res.Source != "ref" || res.Ref != "main" ||
		res.WorkflowSHA != "blobsha" || res.SpecVersion != "2" || res.SchemaMajor != 2 ||
		res.ContentHash != "viewhash" {
		t.Errorf("envelope lost in the decode: %+v", res)
	}
	if len(res.Workflows) != 1 {
		t.Fatalf("workflows = %d, want 1", len(res.Workflows))
	}
	wf := res.Workflows[0]
	if wf.ID != "feature_change" || wf.Autonomy != "high" || wf.ContentHash != "wfhash" {
		t.Errorf("workflow scalars lost: %+v", wf)
	}
	if len(wf.Matrix) != 1 || wf.Matrix[0].Action != "merge" || wf.Matrix[0].Mode != "auto" ||
		wf.Matrix[0].Condition != "gates_resolved_ci_green" || wf.Matrix[0].Source != "tier" {
		t.Errorf("matrix lost its mode/condition/provenance: %+v", wf.Matrix)
	}
	if len(wf.MustPageHuman) != 1 || wf.MustPageHuman[0] != "plan_rejection" {
		t.Errorf("must_page_human = %v", wf.MustPageHuman)
	}
	if wf.ModelPolicy == nil || wf.ModelPolicy.Strategy != "explicit_defaults" ||
		wf.ModelPolicy.Defaults == nil || wf.ModelPolicy.Defaults.Plan != "m1" {
		t.Errorf("model_policy lost in the decode: %+v", wf.ModelPolicy)
	}
	if len(wf.Escalations) != 1 {
		t.Fatalf("escalations = %d, want 1", len(wf.Escalations))
	}
	e := wf.Escalations[0]
	if len(e.Match.Paths) != 1 || e.Match.Paths[0] != "backend/**" ||
		len(e.Match.Trigger) != 1 || e.Match.Trigger[0] != "diff" {
		t.Errorf("escalation match lost: %+v", e.Match)
	}
	if e.MaxAutonomy != "medium" {
		t.Errorf("max_autonomy = %q", e.MaxAutonomy)
	}
	if e.Approvals == nil || e.Approvals.Count == nil || *e.Approvals.Count != 2 ||
		e.Approvals.MemberOf != "g" || e.Approvals.MinPermission != "maintain" {
		t.Errorf("escalated approvals lost: %+v", e.Approvals)
	}
	if len(e.CeilingMatrix) != 1 || e.CeilingMatrix[0].Mode != "gated" ||
		e.CeilingMatrix[0].Source != "escalation" {
		t.Errorf("ceiling_matrix lost: %+v", e.CeilingMatrix)
	}
}

// TestGetRepoDelegation_MalformedRepoIsRefusedBeforeTheCall: the repo forms the
// PATH, so a value that is not owner/name is refused CLIENT-SIDE rather than
// producing a request against a nonsense path. The handler is wired to a
// reachable in-test server that would answer 200, so a deleted check surfaces as
// a nil error rather than as a connection failure.
func TestGetRepoDelegation_MalformedRepoIsRefusedBeforeTheCall(t *testing.T) {
	calls := 0
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"repo":"x/y","source":"ref","schema_major":2,"content_hash":"h","workflows":[]}`)
	})
	for _, bad := range []string{"", "acme", "/widgets", "acme/"} {
		if _, err := c.GetRepoDelegation(context.Background(), RepoDelegationParams{Repo: bad}); err == nil {
			t.Errorf("repo %q was accepted", bad)
		}
	}
	if calls != 0 {
		t.Errorf("the malformed repos produced %d backend calls, want 0", calls)
	}
}

// TestGateViewCaptain_WireShape (E76.3 / #3766) pins the hand-maintained
// mirror of the backend's gate-view captain block from raw server-shaped
// bytes, so a mistyped json tag fails loudly instead of silently decoding a
// zero value (the #371-class trap). A body omitting the key — an unwired or
// unreadable captain record, or an older backend — decodes nil.
func TestGateViewCaptain_WireShape(t *testing.T) {
	runID := uuid.New()
	serve := func(t *testing.T, extra string) *GateView {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[]` + extra + `}`))
		}))
		t.Cleanup(ts.Close)
		gv, err := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"}).GetGateView(context.Background(), runID, "")
		if err != nil {
			t.Fatalf("GetGateView: %v", err)
		}
		return gv
	}

	t.Run("seated captain with a non-captain approver", func(t *testing.T) {
		gv := serve(t, `,"captain":{"subject":"github:alice","identity_verified":true,"vacant":false,`+
			`"non_captain_approvers":["github:bob"],"note":"approved by github:bob; captain is github:alice"}`)
		want := gateViewCaptain{
			Subject: "github:alice", IdentityVerified: true, NonCaptainApprovers: []string{"github:bob"},
			Note: "approved by github:bob; captain is github:alice",
		}
		if gv.Captain == nil || !reflect.DeepEqual(*gv.Captain, want) {
			t.Fatalf("GateView.Captain = %+v, want %+v (a tag does not byte-match the backend)", gv.Captain, want)
		}
	})
	t.Run("vacant seat", func(t *testing.T) {
		gv := serve(t, `,"captain":{"identity_verified":false,"vacant":true,"non_captain_approvers":[]}`)
		if gv.Captain == nil || !gv.Captain.Vacant || gv.Captain.Subject != "" || gv.Captain.Note != "" {
			t.Fatalf("GateView.Captain = %+v, want a vacant block with no subject or note", gv.Captain)
		}
	})
	t.Run("absent block -> nil", func(t *testing.T) {
		if gv := serve(t, ""); gv.Captain != nil {
			t.Errorf("GateView.Captain = %+v, want nil", gv.Captain)
		}
	})
}

// fakeGatePrecedentIndex is a server.PrecedentIndex serving fixed rows, so the
// wire-boundary test below drives the REAL gate-view and run handlers without
// seeding decision_index.
type fakeGatePrecedentIndex struct {
	rows []decisionindex.Row
}

func (f fakeGatePrecedentIndex) List(context.Context, decisionindex.ListFilter) ([]decisionindex.Row, error) {
	return f.rows, nil
}

func (f fakeGatePrecedentIndex) GateContext(context.Context, decisionindex.GateRef) (decisionindex.GateContext, error) {
	return decisionindex.GateContext{Repo: "x/y", StageKind: "plan"}, nil
}

// jsonFieldNames returns the wire names reflect sees on t (the mirror side of
// the #371 hand-maintained-wire-mirror seam).
func jsonFieldNames(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			out[name] = true
		}
	}
	return out
}

// TestGatePrecedentMirror_WireBoundary (E75.4 / #3732) pins the hand-maintained
// gatePrecedent mirror against the REAL backend: a run parked at its plan gate
// is served by the real server (gate view + single-run read) with a
// PrecedentIndex wired, and (a) every key the SERVER emits inside the
// precedent block and its full_query pointer is a field the mirror declares —
// a renamed backend tag, or a renamed mirror tag, reddens here — and (b) the
// block decodes through the MCP client's GetGateView and GetRun with its
// content intact, so the mirror cannot silently decode to nil.
func TestGatePrecedentMirror_WireBoundary(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	concernRepo := concern.NewPostgresRepository(pool)

	row, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc",
		TriggerSource: runpkg.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := runRepo.TransitionRun(ctx, row.ID, runpkg.StateRunning); err != nil {
		t.Fatalf("transition run: %v", err)
	}
	stage, err := runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: row.ID, Sequence: 0, Type: runpkg.StageTypePlan,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	for _, to := range []runpkg.StageState{runpkg.StageStateDispatched, runpkg.StageStateRunning, runpkg.StageStateAwaitingApproval} {
		if _, err := runRepo.TransitionStage(ctx, stage.ID, to, nil); err != nil {
			t.Fatalf("transition stage %s: %v", to, err)
		}
	}

	decided := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	priorRun := uuid.New()
	idx := fakeGatePrecedentIndex{rows: []decisionindex.Row{
		{SourceSequence: 41, SourceEntryHash: "h41", RunID: priorRun, Repo: "x/y",
			DecisionClass: decisionindex.ClassPlanApproval, StageKind: "plan", Outcome: "approved",
			TouchedPaths: []string{}, EscalationKeys: []string{}, DecidedAt: decided},
		{SourceSequence: 42, SourceEntryHash: "h42", RunID: priorRun, Repo: "x/y",
			DecisionClass: decisionindex.ClassPlanApproval, StageKind: "plan", Outcome: "approved",
			TouchedPaths: []string{}, EscalationKeys: []string{}, DecidedAt: decided.Add(time.Hour)},
	}}
	const bearer = "fhk_precedent_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"read:runs", "read:audit"}, PlainText: bearer,
	}}
	s := server.New(server.Config{RunRepo: runRepo, ConcernRepo: concernRepo, PrecedentIndex: idx, APITokenRepo: tokRepo})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	// (a) SERVER-emitted keys, read out of the server's own gate-view output.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v0/runs/"+row.ID.String()+"/gate-view", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET gate view: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET gate view status = %d: %s", resp.StatusCode, body)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("unmarshal gate view: %v", err)
	}
	rawBlock, ok := top["precedent"]
	if !ok {
		t.Fatalf("server emitted no precedent block for a run parked at its plan gate:\n%s", body)
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(rawBlock, &block); err != nil {
		t.Fatalf("unmarshal precedent block: %v", err)
	}
	mirrorFields := jsonFieldNames(reflect.TypeOf(gatePrecedent{}))
	for k := range block {
		if !mirrorFields[k] {
			t.Errorf("server precedent key %q has no field on the gatePrecedent mirror (tag drift — the #371 trap)", k)
		}
	}
	var fq map[string]json.RawMessage
	if err := json.Unmarshal(block["full_query"], &fq); err != nil {
		t.Fatalf("unmarshal full_query: %v", err)
	}
	queryFields := jsonFieldNames(reflect.TypeOf(gatePrecedentQuery{}))
	for k := range fq {
		if !queryFields[k] {
			t.Errorf("server full_query key %q has no field on the gatePrecedentQuery mirror", k)
		}
	}

	// (b) The block decodes through the MCP client on BOTH surfaces.
	client := newAPIClient(config{backendURL: ts.URL, apiToken: bearer})
	gv, err := client.GetGateView(ctx, row.ID, "")
	if err != nil {
		t.Fatalf("client GetGateView: %v", err)
	}
	runMirror, err := client.GetRun(ctx, row.ID)
	if err != nil {
		t.Fatalf("client GetRun: %v", err)
	}
	for name, p := range map[string]*gatePrecedent{"gate_view": gv.Precedent, "run": runMirror.Precedent} {
		if p == nil {
			t.Fatalf("%s: precedent decoded to nil through the client mirror", name)
		}
		if p.DecisionClass != string(decisionindex.ClassPlanApproval) || p.StageID != stage.ID.String() ||
			p.IndexVersion == "" || p.Fingerprint == "" || len(p.Items) != 2 ||
			p.Summary.Count != 2 || p.Summary.ModalOutcome != "approved" ||
			p.FullQuery.Tool != "fishhawk_precedent" || p.FullQuery.RunID != row.ID.String() {
			t.Errorf("%s: decoded precedent = %+v, want the plan-gate block citing both rows", name, p)
		}
		if p.Items[0].SourceEntryHash == "" || p.Items[0].SourceSequence == 0 {
			t.Errorf("%s: cited item lost its chain coordinate: %+v", name, p.Items[0])
		}
	}
	if gv.Precedent.Fingerprint != runMirror.Precedent.Fingerprint {
		t.Errorf("gate view and run read disagree: fingerprint %q vs %q", gv.Precedent.Fingerprint, runMirror.Precedent.Fingerprint)
	}
}

// TestGateViewConsults_WireShape (E77.8 / #3742) pins the hand-maintained MCP
// wire mirror for the gate view's consults[] block, driven from RAW
// backend-shaped bytes rather than the Go struct: a mistyped json tag would
// otherwise decode to a silently zeroed field (the #371-class trap). Every
// field is asserted NON-ZERO, so no single tag can rot unnoticed.
func TestGateViewConsults_WireShape(t *testing.T) {
	runID := uuid.New()
	const block = `[{"sent_sequence":4210,"stage_id":"11111111-1111-1111-1111-111111111111",` +
		`"stage_kind":"plan","sender_role":"planner","recipient_role":"historian",` +
		`"state":"accepted","answered":true,"question":"has this been decided?",` +
		`"answer_summary":"Prior decisions in x/y: plan_approval 2",` +
		`"cited_entry_refs":["audit_entry:101","audit_entry:102"],"asked_at":"2026-09-30T12:00:00Z"}]`
	serve := func(t *testing.T, body string) *apiClient {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		return newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	}
	gvBody := func(extra string) string {
		return `{"run_id":"` + runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[]` + extra + `}`
	}

	gv, err := serve(t, gvBody(`,"consults":`+block)).GetGateView(context.Background(), runID, "")
	if err != nil {
		t.Fatalf("GetGateView: %v", err)
	}
	if len(gv.Consults) != 1 {
		t.Fatalf("Consults = %+v, want one decoded consult (a `consults` tag typo yields a nil block)", gv.Consults)
	}
	c := gv.Consults[0]
	switch {
	case c.SentSequence != 4210:
		t.Errorf("sent_sequence = %d", c.SentSequence)
	case c.StageID != "11111111-1111-1111-1111-111111111111":
		t.Errorf("stage_id = %q", c.StageID)
	case c.StageKind != "plan":
		t.Errorf("stage_kind = %q", c.StageKind)
	case c.SenderRole != "planner":
		t.Errorf("sender_role = %q", c.SenderRole)
	case c.RecipientRole != "historian":
		t.Errorf("recipient_role = %q", c.RecipientRole)
	case c.State != "accepted":
		t.Errorf("state = %q", c.State)
	case !c.Answered:
		t.Error("answered = false")
	case c.Question == "":
		t.Error("question is empty")
	case c.AnswerSummary == "":
		t.Error("answer_summary is empty")
	case len(c.CitedEntryRefs) != 2 || c.CitedEntryRefs[0] != "audit_entry:101":
		t.Errorf("cited_entry_refs = %v", c.CitedEntryRefs)
	case c.AskedAt != "2026-09-30T12:00:00Z":
		t.Errorf("asked_at = %q", c.AskedAt)
	}

	// An older backend omits the key entirely: the block decodes nil, never an
	// error (the mixed-version degrade).
	old, err := serve(t, gvBody("")).GetGateView(context.Background(), runID, "")
	if err != nil {
		t.Fatalf("GetGateView (old backend): %v", err)
	}
	if old.Consults != nil {
		t.Errorf("Consults = %+v, want nil against a backend that omits the key", old.Consults)
	}
}

// TestGateDivergenceMirror_WireBoundary (E75.5 / #3733) pins the
// hand-maintained gateDivergence mirror and the AnswerDivergence dial against
// the REAL backend: a precedent_divergence entry on the REAL chain, served with
// the feature enabled. (a) Every key the SERVER emits in the divergence block
// and its answer pointer is a mirror field (tag drift — the #371 trap); (b) the
// block decodes through GetGateView and GetRun with its sequence; (c)
// AnswerDivergence posts the real route and, read back, the question is gone.
func TestGateDivergenceMirror_WireBoundary(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)

	row, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	stageID := uuid.New()
	payload := `{"decision_class":"plan_approval","stage_id":"` + stageID.String() + `","stage_kind":"plan",` +
		`"decision_sequence":3,"outcome":"reject","reject_class":"wrong_fork","modal_outcome":"approve",` +
		`"agreement_ratio":1,"human_count":4,"threshold":{"min_decisions":3,"min_agreement":0.8,"window_seconds":60,"doctrine_version":"abc"},` +
		`"index_version":"v1","cited":[{"source_sequence":41,"source_entry_hash":"h41","decision_class":"plan_approval","outcome":"approve",` +
		`"score":{},"matched_keys":{}}],"cited_total":4}`
	entry, err := auditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: row.ID, Timestamp: time.Now().UTC(), Category: "precedent_divergence", Payload: json.RawMessage(payload),
	})
	if err != nil {
		t.Fatalf("seed precedent_divergence: %v", err)
	}

	const bearer = "fhk_divergence_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"read:runs", "read:audit", "write:stages"}, PlainText: bearer,
	}}
	s := server.New(server.Config{RunRepo: runRepo, ConcernRepo: concern.NewPostgresRepository(pool), AuditRepo: auditRepo,
		APITokenRepo: tokRepo, DivergenceConfig: &precedent.DivergenceConfig{Enabled: true, MinDecisions: 3, MinAgreement: 0.8, Window: time.Hour}})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v0/runs/"+row.ID.String(), nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET run: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET run = %d: %s", resp.StatusCode, body)
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(top["divergence"], &block); err != nil {
		t.Fatalf("server emitted no divergence block:\n%s", body)
	}
	fields := jsonFieldNames(reflect.TypeOf(gateDivergence{}))
	for k := range block {
		if !fields[k] {
			t.Errorf("server divergence key %q has no field on the gateDivergence mirror (tag drift)", k)
		}
	}
	var ans map[string]json.RawMessage
	_ = json.Unmarshal(block["answer"], &ans)
	ansFields := jsonFieldNames(reflect.TypeOf(gateDivergenceAnswer{}))
	for k := range ans {
		if !ansFields[k] {
			t.Errorf("server answer key %q has no field on the gateDivergenceAnswer mirror", k)
		}
	}

	client := newAPIClient(config{backendURL: ts.URL, apiToken: bearer})
	gv, err := client.GetGateView(ctx, row.ID, "")
	if err != nil {
		t.Fatalf("GetGateView: %v", err)
	}
	runMirror, err := client.GetRun(ctx, row.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	for name, d := range map[string]*gateDivergence{"gate_view": gv.Divergence, "run": runMirror.Divergence} {
		if d == nil || d.Sequence != entry.Sequence || d.DecisionClass != "plan_approval" || d.RejectClass != "wrong_fork" ||
			d.ModalOutcome != "approve" || d.HumanCount != 4 || d.CitedTotal != 4 || len(d.CitedSequences) != 1 ||
			d.CitedSequences[0] != 41 || d.Question == "" || len(d.Options) != 2 || d.OpenTotal != 1 ||
			d.Answer.Tool != "fishhawk_answer_divergence" || !strings.Contains(d.Answer.Endpoint, "/divergence/") {
			t.Fatalf("%s: decoded divergence = %+v, want the seeded question (seq %d)", name, d, entry.Sequence)
		}
	}

	res, err := client.AnswerDivergence(ctx, row.ID, entry.Sequence, AnswerDivergenceParams{Answer: "one_off", Note: "n"})
	if err != nil {
		t.Fatalf("AnswerDivergence: %v", err)
	}
	if res.Answer != "one_off" || res.Sequence != entry.Sequence || res.RunID != row.ID.String() || res.Issue != nil {
		t.Fatalf("result = %+v", res)
	}
	after, err := client.GetRun(ctx, row.ID)
	if err != nil {
		t.Fatalf("GetRun after: %v", err)
	}
	if after.Divergence != nil {
		t.Fatalf("the answered question still surfaces: %+v", after.Divergence)
	}
	if _, err := client.AnswerDivergence(ctx, row.ID, entry.Sequence, AnswerDivergenceParams{Answer: "one_off"}); err == nil ||
		!strings.Contains(err.Error(), "divergence_already_answered") {
		t.Fatalf("second answer err = %v, want divergence_already_answered", err)
	}
}

// TestPersonaConcernMarkers_DecodeOnEveryMirror pins the hand-maintained wire
// mirrors for the E55.10 / #3755 persona concern ingest markers on all three
// concern surfaces the MCP tools decode: the run-status concern item, the gate
// view's open concern, and its settled-ledger row. Driven from raw
// server-shaped bytes (not the Go struct) because a json-tag drift decodes to
// the zero value silently — never an error — so the attribution would vanish
// from every MCP consumer with nothing red. Each surface is self-paired against
// the SAME shape with the markers absent, so the populated assertion cannot be
// satisfied by a field that is always set.
func TestPersonaConcernMarkers_DecodeOnEveryMirror(t *testing.T) {
	const marked = `{"id":"x","stage_kind":"implement","state":"raised","severity":"low","category":"correctness",` +
		`"reviewer_role":"security-reviewer","quote_unverified":true,"severity_clamped_from":"high"}`
	const unmarked = `{"id":"x","stage_kind":"implement","state":"raised","severity":"low","category":"correctness"}`

	t.Run("run-status concern item", func(t *testing.T) {
		var got, absent RunConcernItem
		if err := json.Unmarshal([]byte(marked), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.ReviewerRole != "security-reviewer" || !got.QuoteUnverified {
			t.Errorf("RunConcernItem = %+v, want reviewer_role security-reviewer + quote_unverified true (a json tag does not byte-match the backend)", got)
		}
		if err := json.Unmarshal([]byte(unmarked), &absent); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if absent.ReviewerRole != "" || absent.QuoteUnverified {
			t.Errorf("RunConcernItem from a body omitting the markers = %+v, want zero values", absent)
		}
	})

	t.Run("gate-view open concern", func(t *testing.T) {
		var got, absent GateViewConcern
		if err := json.Unmarshal([]byte(marked), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.ReviewerRole != "security-reviewer" || !got.QuoteUnverified || got.SeverityClampedFrom != "high" {
			t.Errorf("GateViewConcern = %+v, want every persona marker decoded (a mistyped tag zeroes one silently)", got)
		}
		if err := json.Unmarshal([]byte(unmarked), &absent); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if absent.ReviewerRole != "" || absent.QuoteUnverified || absent.SeverityClampedFrom != "" {
			t.Errorf("GateViewConcern from a body omitting the markers = %+v, want zero values", absent)
		}
	})

	t.Run("gate-view settled concern", func(t *testing.T) {
		var got, absent GateViewSettledConcern
		if err := json.Unmarshal([]byte(marked), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.ReviewerRole != "security-reviewer" || !got.QuoteUnverified || got.SeverityClampedFrom != "high" {
			t.Errorf("GateViewSettledConcern = %+v, want every persona marker decoded (a mistyped tag zeroes one silently)", got)
		}
		if err := json.Unmarshal([]byte(unmarked), &absent); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if absent.ReviewerRole != "" || absent.QuoteUnverified || absent.SeverityClampedFrom != "" {
			t.Errorf("GateViewSettledConcern from a body omitting the markers = %+v, want zero values", absent)
		}
	})
}

// --- local concurrency groups (#3964 / ADR-087) ---

// TestSanitizeHostLabel pins every arm of the host-label mapping onto the
// server's accepted class [A-Za-z0-9._-] (1..253).
func TestSanitizeHostLabel(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Bretts-MacBook-Pro.local", "Bretts-MacBook-Pro.local"},
		{"host_01", "host_01"},
		{"  padded  ", "padded"},
		{"a/b c", "a-b-c"},
		{"héllo", "h-llo"},
		{"", ""},
		{strings.Repeat("x", 300), strings.Repeat("x", hostLabelMax)},
	}
	for _, tc := range cases {
		if got := sanitizeHostLabel(tc.in); got != tc.want {
			t.Errorf("sanitizeHostLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestHostDispatchLabel_Seam: a client whose resolver answers from a persisted
// host id sends THAT id as the marker's host body, not its hostname (#4212).
func TestHostDispatchLabel_Seam(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fishhawk", "host-id")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("stable-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched"}`))
	}))
	defer ts.Close()
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok", hostLabel: func() hostLabelResolution {
		return resolveHostLabel(testHostLabelDeps("dev box", path))
	}})
	if _, err := c.HostDispatchStage(context.Background(), uuid.New(), uuid.New()); err != nil {
		t.Fatalf("HostDispatchStage: %v", err)
	}
	if gotBody != `{"host":"stable-id"}` {
		t.Errorf("host-dispatch body = %q, want the persisted id {\"host\":\"stable-id\"}", gotBody)
	}
}

// TestHostDispatchStage_SendsHostBody: the marker carries {"host": label} and
// a slot waiter's {"admission_nonce": nonce} as JSON; with neither, no body at
// all.
func TestHostDispatchStage_SendsHostBody(t *testing.T) {
	for _, tc := range []struct {
		name, label, nonce, wantBody, wantCT string
	}{
		{"label sends the host body", "h1", "", `{"host":"h1"}`, "application/json"},
		{"empty label sends no body", "", "", "", ""},
		{"a waiter nonce rides with the label", "h1", "n-1", `{"host":"h1","admission_nonce":"n-1"}`, "application/json"},
		{"a waiter nonce without a label", "", "n-1", `{"admission_nonce":"n-1"}`, "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody, gotCT string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				gotBody, gotCT = string(b), r.Header.Get("Content-Type")
				_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched"}`))
			}))
			defer ts.Close()
			c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok"})
			c.hostLabel = fixedHostLabel(tc.label)
			if _, err := c.HostDispatchStageWithNonce(context.Background(), uuid.New(), uuid.New(), tc.nonce); err != nil {
				t.Fatalf("HostDispatchStageWithNonce: %v", err)
			}
			if gotBody != tc.wantBody || gotCT != tc.wantCT {
				t.Errorf("body/content-type = %q/%q, want %q/%q", gotBody, gotCT, tc.wantBody, tc.wantCT)
			}
		})
	}
}

// hostDispatchRecorder is an httptest marker that records every request body
// and answers a 200 admission.
func hostDispatchRecorder(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched"}`))
	}))
	t.Cleanup(ts.Close)
	return ts, &bodies
}

// TestHostDispatchStage_SendsDeclaredCapacity (#4241): a source-env capacity
// rides the marker body as {"capacity": n}, with or without a label and nonce.
func TestHostDispatchStage_SendsDeclaredCapacity(t *testing.T) {
	for _, tc := range []struct {
		name, label, nonce, wantBody string
	}{
		{"with the label", "h1", "", `{"host":"h1","capacity":2}`},
		{"with label and nonce", "h1", "n-1", `{"host":"h1","admission_nonce":"n-1","capacity":2}`},
		{"without a label", "", "", `{"capacity":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, bodies := hostDispatchRecorder(t)
			c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok", hostLabel: fixedHostLabel(tc.label)})
			c.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 2, Source: hostCapacitySourceEnv, Raw: "2"}, nil)
			if _, err := c.HostDispatchStageWithNonce(context.Background(), uuid.New(), uuid.New(), tc.nonce); err != nil {
				t.Fatalf("HostDispatchStageWithNonce: %v", err)
			}
			if len(*bodies) != 1 || (*bodies)[0] != tc.wantBody {
				t.Errorf("bodies = %q, want exactly %q", *bodies, tc.wantBody)
			}
		})
	}
}

// TestHostDispatchStage_OmitsCapacityWhenUnset (#4241): the default source
// sends no capacity key, so the body is byte-identical to a pre-#4241 client.
func TestHostDispatchStage_OmitsCapacityWhenUnset(t *testing.T) {
	for _, tc := range []struct{ label, wantBody string }{
		{"h1", `{"host":"h1"}`},
		{"", ""},
	} {
		ts, bodies := hostDispatchRecorder(t)
		c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok", hostLabel: fixedHostLabel(tc.label)})
		c.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}, nil)
		if _, err := c.HostDispatchStage(context.Background(), uuid.New(), uuid.New()); err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if len(*bodies) != 1 || (*bodies)[0] != tc.wantBody || strings.Contains((*bodies)[0], "capacity") {
			t.Errorf("label %q: bodies = %q, want exactly %q", tc.label, *bodies, tc.wantBody)
		}
	}
}

// TestHostDispatchStage_FailsClosedOnInvalidCapacity (#4241): an invalid
// FISHHAWK_HOST_CAPACITY makes NO request, so no stage is marked and nothing
// spawns, and the error names the variable.
func TestHostDispatchStage_FailsClosedOnInvalidCapacity(t *testing.T) {
	ts, bodies := hostDispatchRecorder(t)
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok", hostLabel: fixedHostLabel("h1")})
	_, resErr := resolveHostCapacity(func(string) (string, bool) { return "0", true })
	c.hostCapacity = fixedHostCapacity(hostCapacityResolution{Source: hostCapacitySourceInvalid, Raw: "0"}, resErr)
	res, err := c.HostDispatchStageWithNonce(context.Background(), uuid.New(), uuid.New(), "n-1")
	if err == nil || res != nil {
		t.Fatalf("HostDispatchStageWithNonce = %+v, %v; want a fail-closed error", res, err)
	}
	if !errors.Is(err, errInvalidHostCapacity) || !strings.Contains(err.Error(), hostCapacityEnv) {
		t.Errorf("err = %v, want errInvalidHostCapacity naming %s", err, hostCapacityEnv)
	}
	if len(*bodies) != 0 {
		t.Errorf("the marker received %d request(s), want 0: %q", len(*bodies), *bodies)
	}
}

// TestHostDispatchStage_QueuedDecodedAndAnnotated: a 409
// concurrency_slot_queued decodes into the typed queued error (position,
// holders, enqueued_at, contended), still errors.As into *apiError so every
// fail-closed caller spawns nothing, and carries the operator guidance. An
// EMPTY holders list is named as such (approval condition 2), and undecodable
// details still yield the typed error.
func TestHostDispatchStage_QueuedDecodedAndAnnotated(t *testing.T) {
	holderRun, holderStage := uuid.New(), uuid.New()
	withHolder := `{"error":{"code":"concurrency_slot_queued","message":"stage queued","details":{` +
		`"stage_id":"x","group":"local-implement:h1","limit":1,"position":1,` +
		`"holders":[{"run_id":"` + holderRun.String() + `","stage_id":"` + holderStage.String() + `","since":"2026-10-05T10:00:00Z"}],` +
		`"enqueued_at":"2026-10-05T10:01:00Z","contended":false,"queue_ttl_seconds":60,"poll_interval_seconds":5}}}`
	noHolders := `{"error":{"code":"concurrency_slot_queued","message":"stage queued","details":{` +
		`"group":"local-implement:h1","limit":1,"position":2,"holders":[],"enqueued_at":"2026-10-05T10:01:00Z","contended":%s}}}`
	undecodable := `{"error":{"code":"concurrency_slot_queued","message":"stage queued","details":{"position":"one"}}}`

	queue := func(t *testing.T, body string) error {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()
		_, err := newAPIClient(config{backendURL: ts.URL, apiToken: "tok"}).HostDispatchStage(context.Background(), uuid.New(), uuid.New())
		if err == nil {
			t.Fatal("expected an error on 409 concurrency_slot_queued")
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusConflict {
			t.Errorf("err = %v, want the 409 *apiError preserved in the chain (fail-closed callers)", err)
		}
		return err
	}

	t.Run("holder named", func(t *testing.T) {
		err := queue(t, withHolder)
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != concurrencySlotQueuedCode {
			t.Errorf("err = %v, want the concurrency_slot_queued *apiError in the chain", err)
		}
		q, ok := asConcurrencySlotQueued(err)
		if !ok {
			t.Fatalf("asConcurrencySlotQueued(%v) = false, want the typed queued error", err)
		}
		if q.Group != "local-implement:h1" || q.Limit != 1 || q.Position != 1 || q.Contended ||
			q.QueueTTLSeconds != 60 || q.PollIntervalSeconds != 5 {
			t.Errorf("queued = %+v, want group/limit/position/ttl/poll decoded", q)
		}
		if len(q.Holders) != 1 || q.Holders[0].RunID != holderRun.String() || q.Holders[0].StageID != holderStage.String() ||
			!q.Holders[0].Since.Equal(time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)) {
			t.Errorf("holders = %+v, want the one decoded holder", q.Holders)
		}
		if q.EnqueuedAt == nil || !q.EnqueuedAt.Equal(time.Date(2026, 10, 5, 10, 1, 0, 0, time.UTC)) {
			t.Errorf("enqueued_at = %v, want 10:01Z", q.EnqueuedAt)
		}
		msg := err.Error()
		for _, want := range []string{
			"run " + holderRun.String() + " stage " + holderStage.String(),
			"Every host-spawn verb (fishhawk_dispatch_stage, fishhawk_run_stage, fishhawk_drive_run, fishhawk_run_children)",
			"spawns it through this session's slot waiter once a slot frees (#3969)",
			"concurrency_slot_queued",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("message missing %q: %s", want, msg)
			}
		}
		// The #3969 interim is gone: no verb fails closed on a queued dispatch.
		for _, gone := range []string{"fail closed", "until #3969"} {
			if strings.Contains(msg, gone) {
				t.Errorf("message still says %q: %s", gone, msg)
			}
		}
		sc := q.stageConcurrency()
		if sc.Status != concurrencyStatusAwaitingSlot || sc.Position != 1 || len(sc.Holders) != 1 || sc.EnqueuedAt == nil {
			t.Errorf("stageConcurrency() = %+v, want the queued projection", sc)
		}
	})

	for _, arm := range []struct{ contended, want string }{
		{"false", "queued behind earlier waiters"},
		{"true", "another admission held the group lock"},
	} {
		t.Run("empty holders contended="+arm.contended, func(t *testing.T) {
			err := queue(t, fmt.Sprintf(noHolders, arm.contended))
			q, ok := asConcurrencySlotQueued(err)
			if !ok || q.Position != 2 || len(q.Holders) != 0 {
				t.Fatalf("queued = %+v ok=%v, want position 2 with no holders", q, ok)
			}
			msg := err.Error()
			if !strings.Contains(msg, "no live holder is recorded") || !strings.Contains(msg, arm.want) {
				t.Errorf("message = %s, want the empty-holders wording %q", msg, arm.want)
			}
			if strings.Contains(msg, "held by") {
				t.Errorf("message renders an empty \"held by\": %s", msg)
			}
		})
	}

	t.Run("undecodable details stay typed", func(t *testing.T) {
		q, ok := asConcurrencySlotQueued(queue(t, undecodable))
		if !ok || q.Position != 0 {
			t.Fatalf("queued = %+v ok=%v, want the typed error with zero details", q, ok)
		}
	})

	t.Run("other 409 is not queued", func(t *testing.T) {
		err := queue(t, `{"error":{"code":"dispatch_not_admissible","message":"x"}}`)
		if _, ok := asConcurrencySlotQueued(err); ok {
			t.Errorf("dispatch_not_admissible decoded as queued: %v", err)
		}
	})
}

// TestHostDispatchStage_AdmittedConcurrencyDecoded: the 200 admission block
// decodes from a literal server-shaped body; an ungrouped 200 leaves it nil.
func TestHostDispatchStage_AdmittedConcurrencyDecoded(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       *StageConcurrency
	}{
		{"grouped admission", `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"local-implement:h1","limit":2,"queued_before":true,"waited_seconds":42}}`,
			&StageConcurrency{Group: "local-implement:h1", Limit: 2, QueuedBefore: true, WaitedSeconds: 42}},
		{"ungrouped admission", `{"transitioned":true,"stage_state":"dispatched"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			res, err := newAPIClient(config{backendURL: ts.URL}).HostDispatchStage(context.Background(), uuid.New(), uuid.New())
			if err != nil {
				t.Fatalf("HostDispatchStage: %v", err)
			}
			if !reflect.DeepEqual(res.Concurrency, tc.want) {
				t.Errorf("Concurrency = %+v, want %+v", res.Concurrency, tc.want)
			}
		})
	}
}

// TestHostDispatchStage_CapacityWarningDecoded (#5615, ADR-094 A5): the
// marker's capacity_warning decodes from a literal server-shaped body on the
// 200 and on the queued 409's details; an answer without one leaves it nil.
func TestHostDispatchStage_CapacityWarningDecoded(t *testing.T) {
	serve := func(t *testing.T, status int, body string) (*HostDispatchResult, error) {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()
		return newAPIClient(config{backendURL: ts.URL}).HostDispatchStage(context.Background(), uuid.New(), uuid.New())
	}
	want := &hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "default"}
	t.Run("200 present", func(t *testing.T) {
		res, err := serve(t, http.StatusOK, `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"host:h1:capacity","limit":3},`+
			`"capacity_warning":{"request_capacity":2,"governing_capacity":3,"source":"default"}}`)
		if err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if !reflect.DeepEqual(res.CapacityWarning, want) {
			t.Errorf("CapacityWarning = %+v, want %+v", res.CapacityWarning, want)
		}
	})
	t.Run("200 absent", func(t *testing.T) {
		res, err := serve(t, http.StatusOK, `{"transitioned":true,"stage_state":"dispatched","concurrency":{"group":"host:h1:capacity","limit":3}}`)
		if err != nil {
			t.Fatalf("HostDispatchStage: %v", err)
		}
		if res.CapacityWarning != nil {
			t.Errorf("CapacityWarning = %+v, want nil", res.CapacityWarning)
		}
	})
	t.Run("queued 409 present", func(t *testing.T) {
		_, err := serve(t, http.StatusConflict, `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"host:h1:capacity","limit":3,"position":1,`+
			`"capacity_warning":{"request_capacity":2,"governing_capacity":3,"source":"default"}}}}`)
		q, ok := asConcurrencySlotQueued(err)
		if !ok {
			t.Fatalf("asConcurrencySlotQueued(%v) = false", err)
		}
		if !reflect.DeepEqual(q.CapacityWarning, want) {
			t.Errorf("queued CapacityWarning = %+v, want %+v", q.CapacityWarning, want)
		}
	})
	t.Run("queued 409 absent", func(t *testing.T) {
		_, err := serve(t, http.StatusConflict, `{"error":{"code":"concurrency_slot_queued","message":"queued","details":{"group":"host:h1:capacity","limit":3,"position":1}}}`)
		q, ok := asConcurrencySlotQueued(err)
		if !ok {
			t.Fatalf("asConcurrencySlotQueued(%v) = false", err)
		}
		if q.CapacityWarning != nil {
			t.Errorf("queued CapacityWarning = %+v, want nil", q.CapacityWarning)
		}
	})
}

// TestAppendCapacityWarning: nil is a no-op; a warning appends one bounded
// line naming both values, the source, the host group and the remedy. The
// server's source passes through hostdispatcher.BoundText (E5).
func TestAppendCapacityWarning(t *testing.T) {
	base := []string{"earlier"}
	if got := appendCapacityWarning(base, nil, "h1"); !reflect.DeepEqual(got, base) {
		t.Errorf("appendCapacityWarning(nil) = %v, want %v unchanged", got, base)
	}
	got := appendCapacityWarning(base, &hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "default"}, "h1")
	if len(got) != 2 || got[0] != "earlier" {
		t.Fatalf("appendCapacityWarning = %v, want one appended line", got)
	}
	for _, want := range []string{
		"capacity_warning", "sent capacity 2 via FISHHAWK_HOST_CAPACITY", "host:h1:capacity against 3",
		"source default", "ADR-094 A5", "unset FISHHAWK_HOST_CAPACITY here or set it to 3",
		"fishhawk_doctor's host_capacity rung",
	} {
		if !strings.Contains(got[1], want) {
			t.Errorf("note missing %q: %s", want, got[1])
		}
	}
	if n := (&hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "x"}).note(""); !strings.Contains(n, "host:"+unknownHostLabel+":capacity") {
		t.Errorf("empty host note = %s, want the unknown host", n)
	}
	hostile := &hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "evil\x1b[2J\n" + strings.Repeat("s", 2*hostdispatcher.MaxTextLen)}
	n := hostile.note("h1")
	if strings.ContainsAny(n, "\x1b\n") || strings.Contains(n, strings.Repeat("s", hostdispatcher.MaxTextLen+1)) ||
		!strings.Contains(n, "(source "+hostdispatcher.BoundText(hostile.Source)+", ADR-094 A5)") {
		t.Errorf("hostile note = %q, want the source in its BoundText form (no control rune, <= %d bytes)", n, hostdispatcher.MaxTextLen)
	}
}

// TestStageMirrors_DecodeConcurrency pins the Stage and RunStageWait
// `concurrency` json tags (and the block's own tags) against server-shaped
// literal bodies: an explicit waiter_live:false survives as a non-nil false,
// and a holding block carries host + held_dispatched_at + admission_nonce.
func TestStageMirrors_DecodeConcurrency(t *testing.T) {
	const queued = `{"status":"awaiting_concurrency_slot","group":"local-implement:h1","limit":1,"position":3,` +
		`"holders":[{"run_id":"r1","stage_id":"s1","since":"2026-10-05T10:00:00Z"}],"enqueued_at":"2026-10-05T10:01:00Z","waiter_live":false}`
	const holding = `{"status":"holding","group":"local-implement:h1","limit":1,"holders":[],"enqueued_at":"2026-10-05T10:01:00Z",` +
		`"acquired_at":"2026-10-05T10:02:00Z","waiter_live":false,"host":"h1","held_dispatched_at":"2026-10-05T10:02:00Z","admission_nonce":"n-1"}`

	var st Stage
	if err := json.Unmarshal([]byte(`{"id":"s","type":"implement","state":"awaiting_host_dispatch","concurrency":`+queued+`}`), &st); err != nil {
		t.Fatalf("decode Stage: %v", err)
	}
	c := st.Concurrency
	if c == nil || c.Status != concurrencyStatusAwaitingSlot || c.Position != 3 || len(c.Holders) != 1 ||
		c.Holders[0].RunID != "r1" || c.EnqueuedAt == nil || c.WaiterLive == nil || *c.WaiterLive {
		t.Fatalf("Stage.Concurrency = %+v, want the queued block with an explicit waiter_live false", c)
	}
	if c.waiterLive() {
		t.Error("waiterLive() = true on waiter_live:false")
	}

	var sw RunStageWait
	if err := json.Unmarshal([]byte(`{"id":"s","state":"dispatched","terminal":false,"concurrency":`+holding+`}`), &sw); err != nil {
		t.Fatalf("decode RunStageWait: %v", err)
	}
	h := sw.Concurrency
	if h == nil || h.Status != concurrencyStatusHolding || h.Host != "h1" || h.HeldDispatchedAt == nil || h.AcquiredAt == nil || h.AdmissionNonce != "n-1" {
		t.Fatalf("RunStageWait.Concurrency = %+v, want the holding block with host + held_dispatched_at + admission_nonce", h)
	}

	var bare Stage
	if err := json.Unmarshal([]byte(`{"id":"s","type":"implement","state":"running"}`), &bare); err != nil {
		t.Fatalf("decode bare Stage: %v", err)
	}
	if bare.Concurrency != nil || bare.Concurrency.waiterLive() {
		t.Errorf("absent block = %+v, want nil (and nil-safe waiterLive false)", bare.Concurrency)
	}

	// ADR-154 D3 (#5745): the server-shaped groups[] carry each group's
	// recorded source and ignored_declaration; per-group holders are not
	// mirrored.
	const grouped = `{"status":"awaiting_concurrency_slot","group":"local-implement:h1","limit":2,"position":1,"holders":[],` +
		`"enqueued_at":"2026-10-05T10:01:00Z","waiter_live":true,"groups":[` +
		`{"group":"host:h1:capacity","scope":"host","limit":3,"position":1,"holders":[],"source":"fishhawkd_default"},` +
		`{"group":"local-implement:h1","scope":"host","limit":2,"position":1,"holders":[],"source":"fishhawkd_default","ignored_declaration":{"reason":"stale","limit":3}},` +
		`{"group":"spec:acme/widgets:x","scope":"repository","limit":1,"holders":[],"source":"unavailable"}]}`
	var gst Stage
	if err := json.Unmarshal([]byte(`{"id":"s","type":"implement","state":"awaiting_host_dispatch","concurrency":`+grouped+`}`), &gst); err != nil {
		t.Fatalf("decode grouped Stage: %v", err)
	}
	assertMirrorGroups(t, gst.Concurrency)

	// The campaign status awaiting block carries the same block.
	var item CampaignItem
	if err := json.Unmarshal([]byte(`{"issue_ref":"issue:1","state":"running","awaiting":{"kind":"host_dispatcher","reason":"host_dispatch",`+
		`"run_id":"r","stage_id":"s","stage_state":"awaiting_host_dispatch","next_step":"n","concurrency":`+grouped+`}}`), &item); err != nil {
		t.Fatalf("decode CampaignItem: %v", err)
	}
	if item.Awaiting == nil {
		t.Fatal("CampaignItem.Awaiting = nil, want the awaiting block")
	}
	assertMirrorGroups(t, item.Awaiting.Concurrency)
	// Re-emitting keeps the provenance verbatim (passthrough).
	raw, _ := json.Marshal(item.Awaiting.Concurrency.Groups[1])
	if want := `{"group":"local-implement:h1","scope":"host","limit":2,"position":1,"source":"fishhawkd_default","ignored_declaration":{"reason":"stale","limit":3}}`; string(raw) != want {
		t.Errorf("re-emitted group = %s, want %s", raw, want)
	}
}

// assertMirrorGroups checks c decoded TestStageMirrors_DecodeConcurrency's
// grouped body: three groups with their recorded provenance.
func assertMirrorGroups(t *testing.T, c *StageConcurrency) {
	t.Helper()
	if c == nil || len(c.Groups) != 3 {
		t.Fatalf("concurrency = %+v, want three groups", c)
	}
	capG, impl, spec := c.Groups[0], c.Groups[1], c.Groups[2]
	if capG.Group != "host:h1:capacity" || capG.Scope != "host" || capG.Limit != 3 || capG.Position != 1 ||
		capG.Source != "fishhawkd_default" || capG.IgnoredDeclaration != nil {
		t.Errorf("capacity group = %+v, want host:h1:capacity {3, fishhawkd_default}", capG)
	}
	if impl.Group != "local-implement:h1" || impl.Limit != 2 || impl.Source != "fishhawkd_default" ||
		impl.IgnoredDeclaration == nil || impl.IgnoredDeclaration.Reason != "stale" || impl.IgnoredDeclaration.Limit != 3 {
		t.Errorf("implement group = %+v (ignored %+v), want {2, fishhawkd_default} beside a stale declaration of 3", impl, impl.IgnoredDeclaration)
	}
	if spec.Group != "spec:acme/widgets:x" || spec.Scope != "repository" || spec.Position != 0 || spec.Source != "unavailable" || spec.IgnoredDeclaration != nil {
		t.Errorf("repository group = %+v, want {1, unavailable} with no position", spec)
	}
}

// TestConcurrencySlot_ClientCrossBoundary ties the MCP client's concurrency
// mirrors to the REAL server bytes: the real host-dispatch handler over a
// pgtest Postgres run repository and the Postgres concurrency store, reached
// through the real apiClient. Marker A (host h1) is admitted with a decoded
// admission block; marker B is queued and comes back as the typed queued error
// naming A; the stage reads decode B's queued block (waiter_live true) and
// A's holding block (host + held_dispatched_at); stageWaitHeldForSlot holds B
// until its queue row goes stale, then releases it.
func TestConcurrencySlot_ClientCrossBoundary(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	park := func() *runpkg.Stage {
		t.Helper()
		row, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
			Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
		})
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		st, err := runRepo.CreateStage(ctx, runpkg.CreateStageParams{
			RunID: row.ID, Sequence: 1, Type: runpkg.StageTypeImplement,
			ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
		})
		if err != nil {
			t.Fatalf("create stage: %v", err)
		}
		if st, err = runRepo.TransitionStage(ctx, st.ID, runpkg.StageStateAwaitingHostDispatch, nil); err != nil {
			t.Fatalf("park stage: %v", err)
		}
		return st
	}
	a, b := park(), park()

	const bearer = "fhk_concurrency_e2e"
	s := server.New(server.Config{
		RunRepo:     runRepo,
		Concurrency: concurrency.NewPostgresStore(pool),
		APITokenRepo: &stubMCPAPITokens{tok: &apitoken.Token{
			ID: uuid.New(), Subject: "github:op", Scopes: []string{"read:runs", "write:runs"}, PlainText: bearer,
		}},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	c := newAPIClient(config{backendURL: ts.URL, apiToken: bearer})
	c.hostLabel = fixedHostLabel("h1")

	resA, err := c.HostDispatchStage(ctx, a.RunID, a.ID)
	if err != nil {
		t.Fatalf("marker A: %v", err)
	}
	if !resA.Transitioned || resA.Concurrency == nil || resA.Concurrency.Group != "local-implement:h1" || resA.Concurrency.Limit != 1 {
		t.Fatalf("marker A = %+v (concurrency %+v), want an admission in local-implement:h1 (the host body reached the server)", resA, resA.Concurrency)
	}

	_, err = c.HostDispatchStage(ctx, b.RunID, b.ID)
	q, ok := asConcurrencySlotQueued(err)
	if !ok {
		t.Fatalf("marker B err = %v, want the typed queued error", err)
	}
	if q.Group != "local-implement:h1" || q.Position != 1 || len(q.Holders) != 1 || q.Holders[0].StageID != a.ID.String() ||
		q.EnqueuedAt == nil || q.QueueTTLSeconds != 60 || q.PollIntervalSeconds != 5 {
		t.Fatalf("queued = %+v, want position 1 behind holder A", q)
	}

	stagesB, err := c.ListRunStages(ctx, b.RunID)
	if err != nil || len(stagesB) != 1 {
		t.Fatalf("ListRunStages(B) = %+v, %v", stagesB, err)
	}
	qb := stagesB[0].Concurrency
	if qb == nil || qb.Status != concurrencyStatusAwaitingSlot || qb.Position != 1 || !qb.waiterLive() ||
		len(qb.Holders) != 1 || qb.Holders[0].StageID != a.ID.String() {
		t.Fatalf("B stage block = %+v, want queued at 1 behind A with a live waiter", qb)
	}
	if st := stageWaitStatusFor(stagesB, "implement", "running", 0, time.Now().UTC()); st == nil || st.Concurrency != qb {
		t.Errorf("get_run_status projection = %+v, want B's block", st)
	}

	stagesA, err := c.ListRunStages(ctx, a.RunID)
	if err != nil || len(stagesA) != 1 {
		t.Fatalf("ListRunStages(A) = %+v, %v", stagesA, err)
	}
	ha := stagesA[0].Concurrency
	if ha == nil || ha.Status != concurrencyStatusHolding || ha.Host != "h1" || ha.HeldDispatchedAt == nil ||
		stagesA[0].DispatchedAt == nil || !ha.HeldDispatchedAt.Equal(*stagesA[0].DispatchedAt) {
		t.Fatalf("A stage block = %+v, want holding for host h1 on A's dispatched_at", ha)
	}

	swB, err := c.GetRunStageWait(ctx, b.RunID, b.ID, 0)
	if err != nil {
		t.Fatalf("GetRunStageWait(B): %v", err)
	}
	if !swB.Terminal || swB.State != "awaiting_host_dispatch" || !stageWaitHeldForSlot(swB) {
		t.Fatalf("B wait envelope = %+v (concurrency %+v), want a settled read HELD for the slot", swB, swB.Concurrency)
	}

	// The waiter goes away: B's queue row ages past QueueTTL (DB clock).
	if _, err := pool.Exec(ctx, `UPDATE stage_concurrency_slots SET last_seen_at = now() - interval '2 minutes' WHERE stage_id = $1`, b.ID); err != nil {
		t.Fatalf("backdate B: %v", err)
	}
	swB, err = c.GetRunStageWait(ctx, b.RunID, b.ID, 0)
	if err != nil {
		t.Fatalf("GetRunStageWait(B) after stale: %v", err)
	}
	if swB.Concurrency == nil || swB.Concurrency.WaiterLive == nil || *swB.Concurrency.WaiterLive || stageWaitHeldForSlot(swB) || !stageWaitSettled(swB) {
		t.Fatalf("stale B envelope concurrency = %+v, want an explicit waiter_live false that releases the wait", swB.Concurrency)
	}
}

// TestRunMergeCandidateQueue_DecodesIntoRunStatus is approval condition 2 of
// #4200: a GET /v0/runs/{id} body carrying merge_candidate_queue {state held,
// position 2, live_run_id, anchored_head_sha} decodes into
// Run.MergeCandidateQueue AND survives into fishhawk_get_run_status's
// GetRunStatusOutput (the bound ladder keeps it: the response is far under
// budget). A body without the key leaves the mirror nil (the older-backend
// degrade). Counterfactual: a drifted json tag on runMergeCandidateQueue (or
// the Run field) decodes the block to nil / a zero field → RED.
func TestRunMergeCandidateQueue_DecodesIntoRunStatus(t *testing.T) {
	fb, srv := newFakeBackend(t)
	held, bare := uuid.New(), uuid.New()
	live := uuid.NewString()
	fb.getRunByID[held] = Run{ID: held.String(), Repo: "x/y", State: "running"}
	fb.getRunExtraByID[held] = map[string]any{"merge_candidate_queue": map[string]any{
		"state": "held", "position": 2, "live_run_id": live, "anchored_head_sha": "c1",
		"repo": "x/y", "base_ref": "main", "enqueued_at": "2026-10-11T01:00:00Z",
		"note": "held at position 2",
	}}
	fb.getRunByID[bare] = Run{ID: bare.String(), Repo: "x/y", State: "running"}
	r := newResolver(srv, nil)

	_, out, err := r.getRunStatus(context.Background(), nil, GetRunStatusInput{RunID: held.String()})
	if err != nil {
		t.Fatalf("getRunStatus: %v", err)
	}
	q := out.Run.MergeCandidateQueue
	if q == nil {
		t.Fatal("GetRunStatusOutput.Run.MergeCandidateQueue = nil; the block did not survive the decode + bound")
	}
	if q.State != "held" || q.Position != 2 || q.LiveRunID != live || q.AnchoredHeadSHA != "c1" ||
		q.BaseRef != "main" || !q.EnqueuedAt.Equal(time.Date(2026, 10, 11, 1, 0, 0, 0, time.UTC)) {
		t.Errorf("merge_candidate_queue = %+v, want held/2/%s/c1 on main", q, live)
	}
	raw, _ := json.Marshal(out)
	if !strings.Contains(string(raw), `"merge_candidate_queue":{"state":"held"`) {
		t.Errorf("marshalled get_run_status output does not carry the block:\n%s", raw)
	}

	_, out, err = r.getRunStatus(context.Background(), nil, GetRunStatusInput{RunID: bare.String()})
	if err != nil {
		t.Fatalf("getRunStatus (no block): %v", err)
	}
	if out.Run.MergeCandidateQueue != nil {
		t.Errorf("merge_candidate_queue = %+v for a body without the key, want nil", out.Run.MergeCandidateQueue)
	}
}

// TestMergeRunResult_DecodesQueuedFromRawBytes (ADR-093 slice 1, E87.4 /
// #4295): the backend's 202 queued answer, served as the RAW bytes the server
// writes (every zero field omitted, merge_queued absent), decodes into the
// queued mirror fields, and a 202 is a success, not an error. The 200 body of
// an older backend leaves every queued field zero (the additive degrade).
// Counterfactual: a drifted json tag on any queued field decodes it to the
// zero value → RED.
func TestMergeRunResult_DecodesQueuedFromRawBytes(t *testing.T) {
	runID := uuid.New()
	serve := func(status int, body string) *MergeRunResult {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()
		res, err := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"}).MergeRun(context.Background(), runID, "ship it")
		if err != nil {
			t.Fatalf("MergeRun (%d): %v", status, err)
		}
		return res
	}
	res := serve(http.StatusAccepted, `{"run_id":"`+runID.String()+`","pr_url":"https://github.com/x/y/pull/7","queued":true,"queue_state":"held","queue_position":3,"live_run_id":"L","entry_id":"E","base_ref":"main","anchored_head_sha":"H","intent_sequence":17,"already_queued":true,"message":"queued"}`)
	if !res.Queued || res.QueueState != "held" || res.QueuePosition != 3 || res.LiveRunID != "L" || res.EntryID != "E" ||
		res.BaseRef != "main" || res.AnchoredHeadSHA != "H" || res.IntentSequence != 17 || !res.AlreadyQueued || res.Message != "queued" {
		t.Errorf("queued decode = %+v, want every queued field from the wire", res)
	}
	if res.MergeQueued || res.VerdictSequence != 0 {
		t.Errorf("queued decode = %+v, want merge_queued false and no verdict sequence", res)
	}
	old := serve(http.StatusOK, `{"merge_queued":true,"verdict_sequence":42,"pr_url":"https://github.com/x/y/pull/7"}`)
	if old.Queued || old.QueueState != "" || old.QueuePosition != 0 || old.EntryID != "" || old.AlreadyQueued || old.IntentSequence != 0 {
		t.Errorf("200 decode = %+v, want every queued field zero", old)
	}
}

// TestRunMergeCandidateQueue_MergeIntentFromRawBytes (E87.4 / #4295): the
// run-status mirror's merge_intent / merge_intent_at decode from the RAW bytes
// the backend's runMergeCandidateQueuePayload writes. Absent and false are
// both "no intent" on decode (an older backend omits the key), but the
// mirror ALWAYS re-emits merge_intent — false is on the tool output, never
// dropped — while merge_intent_at stays omitted without intent.
func TestRunMergeCandidateQueue_MergeIntentFromRawBytes(t *testing.T) {
	for _, tc := range []struct {
		name, raw  string
		wantIntent bool
		wantAt     bool
	}{
		{"intent", `{"state":"held","position":1,"merge_intent":true,"merge_intent_at":"2026-10-21T06:00:00Z","note":"n"}`, true, true},
		{"explicit false", `{"state":"held","position":1,"merge_intent":false,"note":"n"}`, false, false},
		{"absent (older backend)", `{"state":"held","position":1,"note":"n"}`, false, false},
	} {
		var q runMergeCandidateQueue
		if err := json.Unmarshal([]byte(tc.raw), &q); err != nil {
			t.Fatalf("%s: decode: %v", tc.name, err)
		}
		if q.MergeIntent != tc.wantIntent || (q.MergeIntentAt != nil) != tc.wantAt {
			t.Errorf("%s: merge_intent %v at %v, want %v / at present %v", tc.name, q.MergeIntent, q.MergeIntentAt, tc.wantIntent, tc.wantAt)
		}
		if tc.wantAt && !q.MergeIntentAt.Equal(time.Date(2026, 10, 21, 6, 0, 0, 0, time.UTC)) {
			t.Errorf("%s: merge_intent_at = %v, want 2026-10-21T06:00:00Z", tc.name, q.MergeIntentAt)
		}
		out, _ := json.Marshal(q)
		if !strings.Contains(string(out), `"merge_intent":`+strconv.FormatBool(tc.wantIntent)) {
			t.Errorf("%s: re-encoded mirror %s does not carry merge_intent:%v", tc.name, out, tc.wantIntent)
		}
		if strings.Contains(string(out), "merge_intent_at") != tc.wantAt {
			t.Errorf("%s: re-encoded mirror %s, want merge_intent_at present=%v", tc.name, out, tc.wantAt)
		}
	}
}

// TestGetMergeQueue_ClientPathAndRawDecode (E87.4 / #4295): GetMergeQueue
// path-escapes owner/name and query-escapes base_ref, and the per-base read's
// RAW bytes decode field-for-field into the mirror — eta_seconds absent (the
// live entry) is nil, distinct from a present 0.
func TestGetMergeQueue_ClientPathAndRawDecode(t *testing.T) {
	var gotPath, gotQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.EscapedPath(), r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"repo":"x/y","bases":[{"base_ref":"release/1","entries":[` +
			`{"run_id":"R1","entry_id":"E1","state":"live","phase":"verifying","merge_intent":true,"merge_intent_at":"2026-10-21T06:00:00Z","enqueued_at":"2026-10-21T05:00:00Z","admitted_at":"2026-10-21T06:00:01Z","anchored_head_sha":"A","anchored_base_sha":"B"},` +
			`{"run_id":"R2","entry_id":"E2","state":"held","position":1,"merge_intent":false,"enqueued_at":"2026-10-21T05:30:00Z","anchored_head_sha":"C","eta_seconds":0}],` +
			`"head_of_line":{"run_id":"R1","entry_id":"E1","state":"live","phase":"verifying","anchored_head_sha":"A","current_head_unavailable":"forge_read_failed"},` +
			`"eta_basis":{"samples":1,"median_seconds":0,"note":"basis"}}]}`))
	}))
	defer ts.Close()
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})
	res, err := c.GetMergeQueue(context.Background(), "x/y", "release/1")
	if err != nil {
		t.Fatalf("GetMergeQueue: %v", err)
	}
	if gotPath != "/v0/repos/x/y/merge-queue" || gotQuery != "base_ref=release%2F1" {
		t.Errorf("request = %s ? %s, want /v0/repos/x/y/merge-queue ? base_ref=release%%2F1", gotPath, gotQuery)
	}
	if res.Repo != "x/y" || len(res.Bases) != 1 || res.Bases[0].BaseRef != "release/1" || len(res.Bases[0].Entries) != 2 {
		t.Fatalf("decode = %+v, want one release/1 base with two entries", res)
	}
	b := res.Bases[0]
	live, held := b.Entries[0], b.Entries[1]
	if live.RunID != "R1" || live.EntryID != "E1" || live.State != "live" || live.Phase != "verifying" || !live.MergeIntent ||
		live.MergeIntentAt == nil || live.AdmittedAt == nil || live.AnchoredHeadSHA != "A" || live.AnchoredBaseSHA != "B" ||
		live.Position != 0 || live.ETASeconds != nil || live.EnqueuedAt.IsZero() {
		t.Errorf("live entry = %+v, want every field from the wire and no eta", live)
	}
	if held.State != "held" || held.Position != 1 || held.MergeIntent || held.MergeIntentAt != nil || held.ETASeconds == nil || *held.ETASeconds != 0 {
		t.Errorf("held entry = %+v, want position 1, no intent, a PRESENT eta 0", held)
	}
	if b.HeadOfLine == nil || b.HeadOfLine.RunID != "R1" || b.HeadOfLine.CurrentHeadSHA != "" || b.HeadOfLine.CurrentHeadUnavailable != "forge_read_failed" {
		t.Errorf("head_of_line = %+v, want R1 with current_head_unavailable forge_read_failed", b.HeadOfLine)
	}
	if b.ETABasis.Samples != 1 || b.ETABasis.MedianSeconds == nil || *b.ETABasis.MedianSeconds != 0 || b.ETABasis.Note != "basis" {
		t.Errorf("eta_basis = %+v, want samples 1, a PRESENT median 0, note basis", b.ETABasis)
	}
}

// TestMergeRunWith_OverlapOverrideWireShape pins the merge overlap guard
// override on the wire (E83.61 / #4119): mergeRunWith marshals allow_overlap
// and overlap_reason (verbatim, whitespace kept) when set, and MergeRun's
// verdict-only body OMITS both keys — the json tags match the backend's
// mergeRunRequest (allow_overlap / overlap_reason, omitempty). A 409
// overlapping_implement_in_flight surfaces as an *apiError carrying its code
// and details. Counterfactual: dropping either tag's omitempty puts the key on
// the verdict-only body → RED.
func TestMergeRunWith_OverlapOverrideWireShape(t *testing.T) {
	runID := uuid.New()
	var bodies []map[string]any
	status := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("body %q: %v", raw, err)
		}
		bodies = append(bodies, got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusConflict {
			_, _ = w.Write([]byte(`{"error":{"code":"overlapping_implement_in_flight","message":"overlap","details":{"blocking_run_id":"b","stage_id":"s"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"merge_queued":true,"verdict_sequence":7}`))
	}))
	defer ts.Close()
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

	if _, err := c.MergeRun(context.Background(), runID, "ship it"); err != nil {
		t.Fatalf("MergeRun: %v", err)
	}
	reason := "  judged safe  \n"
	if _, err := c.mergeRunWith(context.Background(), runID, mergeRunRequest{Verdict: "ship it", AllowOverlap: true, OverlapReason: reason}); err != nil {
		t.Fatalf("mergeRunWith: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("POSTs = %d, want 2", len(bodies))
	}
	if _, ok := bodies[0]["allow_overlap"]; ok {
		t.Errorf("verdict-only body %v carries allow_overlap; want it omitted", bodies[0])
	}
	if _, ok := bodies[0]["overlap_reason"]; ok {
		t.Errorf("verdict-only body %v carries overlap_reason; want it omitted", bodies[0])
	}
	if bodies[1]["allow_overlap"] != true || bodies[1]["overlap_reason"] != reason || bodies[1]["verdict"] != "ship it" {
		t.Errorf("override body = %v, want allow_overlap true and overlap_reason %q verbatim", bodies[1], reason)
	}

	status = http.StatusConflict
	_, err := c.mergeRunWith(context.Background(), runID, mergeRunRequest{Verdict: "ship it"})
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusConflict || ae.Code != "overlapping_implement_in_flight" || ae.Details["blocking_run_id"] != "b" {
		t.Fatalf("err = %v, want a 409 overlapping_implement_in_flight *apiError with details", err)
	}
}

// TestRunMirror_DecodesDefaultBranch decodes RAW bytes keyed exactly as the
// backend runResponse emits them (#4660) into the client Run mirror (#4758).
// The fake-backend tests marshal the client's OWN Run struct, so a tag typo
// round-trips symmetrically there; this is the tag pin that does not depend on
// a fake.
func TestRunMirror_DecodesDefaultBranch(t *testing.T) {
	var resolved Run
	if err := json.Unmarshal([]byte(`{"id":"r1","default_branch":"trunk"}`), &resolved); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resolved.DefaultBranch != "trunk" {
		t.Errorf("DefaultBranch = %q, want trunk from the backend key default_branch", resolved.DefaultBranch)
	}
	var unresolved Run
	if err := json.Unmarshal([]byte(`{"id":"r1","default_branch_unresolved_reason":"forge_unsupported"}`), &unresolved); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if unresolved.DefaultBranchUnresolvedReason != "forge_unsupported" {
		t.Errorf("DefaultBranchUnresolvedReason = %q, want forge_unsupported from the backend key default_branch_unresolved_reason", unresolved.DefaultBranchUnresolvedReason)
	}
	var absent Run
	if err := json.Unmarshal([]byte(`{"id":"r1"}`), &absent); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if absent.DefaultBranch != "" || absent.DefaultBranchUnresolvedReason != "" {
		t.Errorf("keys omitted (older backend / list read) must decode to empty; got %q / %q", absent.DefaultBranch, absent.DefaultBranchUnresolvedReason)
	}
}

// TestCampaignItemStartClientTimeout_Wired pins the item-start client (#5266):
// its own instance, wired with campaignItemStartClientTimeout, which must
// exceed the handler's worst-case post-claim time (the start budget plus the
// cleanup budget, U3) so the client is not what gives up on a start the
// backend is still bounding.
func TestCampaignItemStartClientTimeout_Wired(t *testing.T) {
	worst := campaign.ItemStartBudget + campaign.ItemStartCleanupBudget
	if campaignItemStartClientTimeout <= worst {
		t.Fatalf("campaignItemStartClientTimeout = %s, want STRICTLY GREATER than campaign.ItemStartBudget + campaign.ItemStartCleanupBudget = %s",
			campaignItemStartClientTimeout, worst)
	}
	c := newAPIClient(config{backendURL: "http://example.invalid", apiToken: "t"})
	if c.httpCampaignItemStart == nil {
		t.Fatal("newAPIClient built no httpCampaignItemStart client")
	}
	if c.httpCampaignItemStart.Timeout != campaignItemStartClientTimeout {
		t.Errorf("httpCampaignItemStart.Timeout = %s, want %s", c.httpCampaignItemStart.Timeout, campaignItemStartClientTimeout)
	}
	if c.httpCampaignItemStart == c.http || c.httpCampaignItemStart == c.httpLong || c.httpCampaignItemStart == c.httpIssueSet {
		t.Error("httpCampaignItemStart shares another client's instance — its timeout would be coupled to a different budget")
	}
}

// TestStartCampaignItemRun_RoutesThroughTheItemStartClient proves the
// ROUTING: the sentinel transport sits on httpCampaignItemStart only, so a
// StartCampaignItemRun still routed through c.http would reach the stub and
// return a run instead of the sentinel.
func TestStartCampaignItemRun_RoutesThroughTheItemStartClient(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"run":{"id":"` + uuid.NewString() + `"},"item":{"issue_ref":"issue:1"}}`))
	}))
	t.Cleanup(stub.Close)

	c := newAPIClient(config{backendURL: stub.URL, apiToken: "t"})
	c.httpCampaignItemStart = &http.Client{Transport: sentinelRoundTripper{}}
	_, err := c.StartCampaignItemRun(context.Background(), uuid.New(), "issue:1", "feature_change", "", "", "", false)
	if err == nil {
		t.Fatal("StartCampaignItemRun succeeded — it did NOT route through httpCampaignItemStart")
	}
	if !errors.Is(err, errSentinelTransport) {
		t.Fatalf("error = %v, want the httpCampaignItemStart sentinel", err)
	}
}

// TestStartCampaignItemRun_SendsAutoDispatchOnlyWhenTrue reads the RAW request
// body: true sends auto_dispatch:true; false omits the key entirely (the
// backend's default), so an older backend's strict decoder never sees it.
func TestStartCampaignItemRun_SendsAutoDispatchOnlyWhenTrue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flag    bool
		present bool
	}{
		{"true sends the opt-in", true, true},
		{"false omits the key", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw []byte
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"run":{"id":"r1"},"item":{"issue_ref":"issue:1"}}`))
			}))
			t.Cleanup(stub.Close)
			c := newAPIClient(config{backendURL: stub.URL, apiToken: "t"})
			if _, err := c.StartCampaignItemRun(context.Background(), uuid.New(), "issue:1", "feature_change", "", "", "", tc.flag); err != nil {
				t.Fatalf("StartCampaignItemRun: %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("decode raw body %q: %v", raw, err)
			}
			v, ok := body["auto_dispatch"]
			if ok != tc.present {
				t.Fatalf("auto_dispatch present = %v in %s, want %v", ok, raw, tc.present)
			}
			if tc.present && v != true {
				t.Fatalf("auto_dispatch = %v, want true", v)
			}
		})
	}
}

// TestGetCampaignStatus_ReplanningDecodesAndRoutes is the R3 JSON-boundary pin
// (#5379): a served campaign-status body carrying a non-empty `replanning`
// array decodes into CampaignRollup.Replanning, and that decoded rollup drives
// the MCP action selector to fishhawk_start_campaign_item_run (not
// fishhawk_start_run). A mistagged or missing json field leaves Replanning nil
// and the selector suggests fishhawk_start_run.
func TestGetCampaignStatus_ReplanningDecodesAndRoutes(t *testing.T) {
	id := uuid.New()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/campaigns/"+id.String()+"/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"campaign":{"id":"` + id.String() + `","state":"running"},` +
			`"items":[{"issue_ref":"issue:100","state":"replanning"}],` +
			`"rollup":{"eligible":[],"human_led":[],"blocked":[],"running":[],"done":[],"failed":[],"cancelled":[],"paused":[],"replanning":["issue:100"]},` +
			`"next_action":{"action":"start_run","issue_ref":"issue:100"}}`))
	}))
	defer ts.Close()
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok-test"})

	st, err := c.GetCampaignStatus(context.Background(), id)
	if err != nil {
		t.Fatalf("GetCampaignStatus: %v", err)
	}
	if !reflect.DeepEqual(st.Rollup.Replanning, []string{"issue:100"}) {
		t.Fatalf("Rollup.Replanning = %v, want [issue:100]", st.Rollup.Replanning)
	}
	na := campaignNextActionsFor(st.Rollup, st.NextAction, st.Items)
	if len(na.Actions) == 0 || na.Actions[0].Action != "fishhawk_start_campaign_item_run" {
		t.Errorf("actions = %+v, want fishhawk_start_campaign_item_run (not fishhawk_start_run)", na.Actions)
	}
}

// dispatchBudgetTestClient serves every request with code and body, recording
// the request URI.
func dispatchBudgetTestClient(t *testing.T, code int, body string) (*apiClient, *string) {
	t.Helper()
	var uri string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uri = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return &apiClient{baseURL: ts.URL, token: "t", http: ts.Client()}, &uri
}

// ADR-030 Amendment A1 / #5473: the mirror decodes every json tag of the
// backend's dispatchBudgetPayload (a mismatched tag would decode to zero).
func TestGetRunDispatchBudget_DecodesEveryField(t *testing.T) {
	id := uuid.New()
	vp, over := uuid.NewString(), uuid.NewString()
	body := fmt.Sprintf(`{"id":%q,"dispatch_budget":{"status":"blocked","budget_source":"live_spec","exempt_reason":"budget_override","override_run_id":%q,
"budget":{"workflow_id":"feature_change","period":"weekly","period_start":"2026-11-16T00:00:00Z","period_end":"2026-11-23T00:00:00Z","limit_usd":10.5,"spent_usd":15.25,"enforcement":"blocking"},
"verify_pass_stage_ids":[%q]}}`, id, over, vp)
	c, uri := dispatchBudgetTestClient(t, http.StatusOK, body)
	got, err := c.GetRunDispatchBudget(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if *uri != "/v0/runs/"+id.String()+"?include=dispatch_budget" {
		t.Errorf("request = %s; want include=dispatch_budget", *uri)
	}
	want := &runDispatchBudget{
		Status: "blocked", BudgetSource: "live_spec", ExemptReason: "budget_override", OverrideRunID: over,
		Budget: &runDispatchBudgetDetail{WorkflowID: "feature_change", Period: "weekly", PeriodStart: "2026-11-16T00:00:00Z",
			PeriodEnd: "2026-11-23T00:00:00Z", LimitUSD: 10.5, SpentUSD: 15.25, Enforcement: "blocking"},
		VerifyPassStageIDs: []string{vp},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded = %+v (budget %+v); want %+v (budget %+v)", got, got.Budget, want, want.Budget)
	}
}

// F1: a 400 (an older fishhawkd that rejects the include value) names the
// include and the deploy remedy.
func TestGetRunDispatchBudget_OlderServer400NamesRemedy(t *testing.T) {
	c, _ := dispatchBudgetTestClient(t, http.StatusBadRequest, `{"error":{"code":"validation_failed","message":"include must be campaign_link"}}`)
	_, err := c.GetRunDispatchBudget(context.Background(), uuid.New())
	if err == nil {
		t.Fatal("400 answered no error")
	}
	for _, want := range []string{"include=dispatch_budget", "deploy a fishhawkd that serves include=dispatch_budget", "validation_failed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
		t.Errorf("error %v does not wrap the 400 apiError", err)
	}
}

// F1: a 200 without the block is errDispatchBudgetAbsent, never a clear.
func TestGetRunDispatchBudget_AbsentBlockIsError(t *testing.T) {
	c, _ := dispatchBudgetTestClient(t, http.StatusOK, `{"id":"x","state":"running"}`)
	got, err := c.GetRunDispatchBudget(context.Background(), uuid.New())
	if !errors.Is(err, errDispatchBudgetAbsent) || got != nil {
		t.Fatalf("absent block = %+v, %v; want nil, errDispatchBudgetAbsent", got, err)
	}
}

// F1 / approval condition D1: a 503 budget_check_failed is a typed undecided
// error carrying the backend's reason and the verify-pass stages; a 503 with
// another code is not.
func TestGetRunDispatchBudget_503CarriesReason(t *testing.T) {
	vp := uuid.NewString()
	c, _ := dispatchBudgetTestClient(t, http.StatusServiceUnavailable,
		fmt.Sprintf(`{"error":{"code":"budget_check_failed","message":"undecided","details":{"run_id":"r","reason":"live_spec_not_found","verify_pass_stage_ids":[%q]},"error_ref":"req-7"}}`, vp))
	_, err := c.GetRunDispatchBudget(context.Background(), uuid.New())
	var ue *dispatchBudgetUndecidedError
	if !errors.As(err, &ue) {
		t.Fatalf("503 budget_check_failed = %v; want *dispatchBudgetUndecidedError", err)
	}
	if ue.Reason != "live_spec_not_found" || !reflect.DeepEqual(ue.VerifyPassStageIDs, []string{vp}) {
		t.Fatalf("undecided = %+v; want reason live_spec_not_found, verify-pass [%s]", ue, vp)
	}
	for _, want := range []string{"budget_check_failed", "reason live_spec_not_found", "error_ref=req-7"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}

	other, _ := dispatchBudgetTestClient(t, http.StatusServiceUnavailable, `{"error":{"code":"run_repo_unconfigured","message":"x"}}`)
	_, err = other.GetRunDispatchBudget(context.Background(), uuid.New())
	if err == nil || errors.As(err, &ue) {
		t.Fatalf("503 run_repo_unconfigured = %v; want a plain error, not undecided", err)
	}
}

// C5a: a create / recover 201's budget_override_binding decodes onto Run, so
// fishhawk_start_run surfaces a recorded:false remedy.
func TestRunDecode_BudgetOverrideBinding(t *testing.T) {
	var r Run
	if err := json.Unmarshal([]byte(`{"id":"x","budget_override_binding":{"recorded":false,"remedy":"dispatch them by hand with fishhawk_dispatch_stage"}}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.BudgetOverrideBinding == nil || r.BudgetOverrideBinding.Recorded || !strings.Contains(r.BudgetOverrideBinding.Remedy, "fishhawk_dispatch_stage") {
		t.Fatalf("budget_override_binding = %+v; want recorded false with the remedy", r.BudgetOverrideBinding)
	}
	out, _ := json.Marshal(r)
	if !strings.Contains(string(out), `"budget_override_binding":{"recorded":false,"remedy":`) {
		t.Errorf("re-encoded run %s drops the binding", out)
	}
	var plain Run
	_ = json.Unmarshal([]byte(`{"id":"x"}`), &plain)
	if plain.BudgetOverrideBinding != nil || plain.DispatchBudget != nil {
		t.Errorf("plain read decoded binding %+v / budget %+v; want both nil", plain.BudgetOverrideBinding, plain.DispatchBudget)
	}
}

// TestAutoDriveOutcome_DecodesMergeNotReady (#4676, C26) pins the
// merge_not_ready wire decode: present → every field; absent → nil.
func TestAutoDriveOutcome_DecodesMergeNotReady(t *testing.T) {
	var out AutoDriveOutcome
	body := `{"acted":false,"paged":false,"decision_required":false,"note":"n","merge_not_ready":{"mergeable_state":"blocked","resumable":false,"conflicting":false,"blocked_by":"review_required","claim_outcome":"pre_claim"}}`
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	nr := out.MergeNotReady
	if nr == nil || nr.MergeableState != "blocked" || nr.Resumable || nr.Conflicting || nr.BlockedBy != "review_required" || nr.ClaimOutcome != "pre_claim" {
		t.Fatalf("merge_not_ready = %+v", nr)
	}
	out = AutoDriveOutcome{}
	if err := json.Unmarshal([]byte(`{"acted":false,"note":"n"}`), &out); err != nil {
		t.Fatal(err)
	}
	if out.MergeNotReady != nil {
		t.Fatalf("merge_not_ready = %+v on a body without it, want nil", out.MergeNotReady)
	}
}

// TestListRuns_HeadOfLineWireIncludeSentOnlyWhenSet (#5683 r7): ListRuns sends
// include= only when listRunsFilter.Include is set, and Run.merge_candidate_pass
// decodes from server-shaped JSON. Counterfactual: drop the Include query
// arm → RED.
func TestListRuns_HeadOfLineWireIncludeSentOnlyWhenSet(t *testing.T) {
	var queries []url.Values
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"id":"r1","state":"running","merge_candidate_pass":{"stage_id":"s1","trigger_sequence":42,"live_head":true}}],"next_cursor":""}`)
	})
	if _, err := c.ListRuns(context.Background(), listRunsFilter{State: "running"}); err != nil {
		t.Fatal(err)
	}
	got, err := c.ListRuns(context.Background(), listRunsFilter{State: "running", Include: "merge_candidate_pass"})
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 || queries[0].Has("include") || queries[1].Get("include") != "merge_candidate_pass" {
		t.Fatalf("queries = %v, want include absent then include=merge_candidate_pass", queries)
	}
	if len(got.Items) != 1 || got.Items[0].MergeCandidatePass == nil ||
		*got.Items[0].MergeCandidatePass != (runMergeCandidatePass{StageID: "s1", TriggerSequence: 42, LiveHead: true}) {
		t.Fatalf("decoded items = %+v, want merge_candidate_pass {s1 42 true}", got.Items)
	}
}

// TestRunMergeCandidateQueue_HeadOfLineWireFieldsDecode (#5683 r7): every new
// mirror field on runMergeCandidateQueue, mergeQueueEntry and
// mergeQueueHeadOfLine decodes from server-shaped JSON (the tags byte-match
// the server's headOfLineWireFields; x1 pins them against a REAL server).
func TestRunMergeCandidateQueue_HeadOfLineWireFieldsDecode(t *testing.T) {
	const blob = `{"state":"live","phase":"verify_queued","verify_stage_id":"s1","verify_queue_group":"g","verify_queue_status":"queued","verify_queue_position":2,"verify_next_step":"fishhawk_dispatch_stage","merge_refusal":{"refused_code":"overlapping_implement_in_flight","refused_at":"2026-11-30T10:00:00Z","blocking":[{"run_id":"r2","issue_ref":"issue:7","stage_id":"s2","stage_type":"implement","stage_state":"running","paths":["a.go"],"path_count":3}],"blocking_count":4,"undetermined_count":1}}`
	check := func(name, stageID, group, status string, pos int, next string, mr *mergeRefusal) {
		t.Helper()
		if stageID != "s1" || group != "g" || status != "queued" || pos != 2 || next != "fishhawk_dispatch_stage" {
			t.Fatalf("%s verify fields = %q %q %q %d %q", name, stageID, group, status, pos, next)
		}
		if mr == nil || mr.RefusedCode != "overlapping_implement_in_flight" || mr.BlockingCount != 4 || mr.UndeterminedCount != 1 ||
			len(mr.Blocking) != 1 || mr.Blocking[0].RunID != "r2" || mr.Blocking[0].IssueRef != "issue:7" || mr.Blocking[0].PathCount != 3 || mr.Blocking[0].Paths[0] != "a.go" {
			t.Fatalf("%s merge_refusal = %+v", name, mr)
		}
	}
	var q runMergeCandidateQueue
	var e mergeQueueEntry
	var h mergeQueueHeadOfLine
	for _, v := range []any{&q, &e, &h} {
		if err := json.Unmarshal([]byte(blob), v); err != nil {
			t.Fatal(err)
		}
	}
	check("run.merge_candidate_queue", q.VerifyStageID, q.VerifyQueueGroup, q.VerifyQueueStatus, q.VerifyQueuePosition, q.VerifyNextStep, q.MergeRefusal)
	check("entries[]", e.VerifyStageID, e.VerifyQueueGroup, e.VerifyQueueStatus, e.VerifyQueuePosition, e.VerifyNextStep, e.MergeRefusal)
	check("head_of_line", h.VerifyStageID, h.VerifyQueueGroup, h.VerifyQueueStatus, h.VerifyQueuePosition, h.VerifyNextStep, h.MergeRefusal)
}

// TestClient_AllStopStatusDecodesReleaseBy (#6185, approval condition 13 of
// the plan's round 1): GetAllStop decodes the GET /v0/all-stop 200 body's
// release_by with the backend's literal wire names (rule, verb,
// owner_subjects), owner_subjects in the order sent, and leaves it nil when
// the body carries none (an unfrozen read, or an older backend). A renamed
// json tag decodes to zero and fails here (the #371-class wire-mirror trap).
func TestClient_AllStopStatusDecodesReleaseBy(t *testing.T) {
	const frozen = `{"repo":"group/sub/project","frozen":true,"stops":[` +
		`{"stop_id":"6f0c2b1a-6c3e-4a51-9d0e-0b5f1f2c7a11","engaged_at":"2026-12-01T10:00:00Z","expired":false,"binds_account":true,"binds_untenanted":true}],` +
		`"release_by":{"rule":"RULE-watch","verb":"VERB-1","owner_subjects":["watch/group/sub/project","github:alice"]},"notices":[]}`
	var gotQuery string
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v0/all-stop" {
			t.Errorf("request = %s %s, want GET /v0/all-stop", r.Method, r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(frozen))
	})
	res, err := c.GetAllStop(context.Background(), "group/sub/project")
	if err != nil {
		t.Fatalf("GetAllStop: %v", err)
	}
	if gotQuery != "repo=group%2Fsub%2Fproject" {
		t.Errorf("query = %q, want the escaped nested coordinate", gotQuery)
	}
	if res.ReleaseBy == nil || res.ReleaseBy.Rule != "RULE-watch" || res.ReleaseBy.Verb != "VERB-1" ||
		!reflect.DeepEqual(res.ReleaseBy.OwnerSubjects, []string{"watch/group/sub/project", "github:alice"}) {
		t.Fatalf("release_by = %+v, want rule, verb and owner_subjects in the order sent", res.ReleaseBy)
	}

	c = releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"repo":"acme/widgets","frozen":false,"stops":[],"notices":[]}`))
	})
	res, err = c.GetAllStop(context.Background(), "acme/widgets")
	if err != nil {
		t.Fatalf("GetAllStop (unfrozen): %v", err)
	}
	if res.ReleaseBy != nil {
		t.Fatalf("release_by = %+v on an unfrozen read, want nil", res.ReleaseBy)
	}
}

// Literal responses keep a matching mistake in the encoder and decoder from
// hiding a lost field. A failed post and a refused advance can occur separately.
func TestAPIClientVouchCommit_HandBaseMerge(t *testing.T) {
	runID := uuid.New()
	const reason = "reviewed base merge"
	for _, tc := range []struct {
		name, fields string
		want         VouchCommitResult
	}{
		{"advanced-post-failed", `"recorded_head_advanced":true,"audit_check_republished":false,"audit_check_republish_warning":"head moved"`,
			VouchCommitResult{RecordedHeadAdvanced: true, AuditCheckRepublishWarning: "head moved"}},
		{"refused-posted", `"recorded_head_advanced":false,"recorded_head_advance_note":"retarget","audit_check_republished":true`,
			VouchCommitResult{RecordedHeadAdvanceNote: "retarget", AuditCheckRepublished: true}},
		{"refused-post-failed", `"recorded_head_advanced":false,"recorded_head_advance_note":"missing evidence","audit_check_republished":false,"audit_check_republish_warning":"refresh expired"`,
			VouchCommitResult{RecordedHeadAdvanceNote: "missing evidence", AuditCheckRepublishWarning: "refresh expired"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.RequestURI() != "/v0/runs/"+runID.String()+"/vouch-commit" {
					t.Errorf("unexpected vouch request %s %s", r.Method, r.URL)
				}
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, map[string]string{"sha": vouchFullSHA, "reason": reason}) {
					t.Errorf("vouch body = %v, err = %v", body, err)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"run_id":%q,"vouched_sha":%q,"reason":%q,%s}`, runID.String(), vouchFullSHA, reason, tc.fields)
			}))
			t.Cleanup(srv.Close)
			c := newAPIClient(config{backendURL: srv.URL, apiToken: "tok-test"})
			got, err := c.VouchCommit(t.Context(), runID, vouchFullSHA, reason)
			want := tc.want
			want.RunID, want.VouchedSHA, want.Reason = runID.String(), vouchFullSHA, reason
			if err != nil || got == nil || *got != want {
				t.Fatalf("VouchCommit = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

func TestFreshHostAdmission(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  *HostDispatchResult
		want bool
	}{
		{"nil", nil, false},
		{"zero", &HostDispatchResult{}, false},
		{"false", &HostDispatchResult{StageState: "dispatched"}, false},
		{"true", &HostDispatchResult{Transitioned: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := freshHostAdmission(tc.res); got != tc.want {
				t.Errorf("freshHostAdmission = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStageMirror_AcceptanceProvisionEntitlement(t *testing.T) {
	c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"items":[
			{"type":"acceptance","acceptance_provision_entitlement":"enabled","acceptance_provision":{"argv":["SECRET"]}},
			{"type":"acceptance","acceptance_provision_entitlement":"not_enabled"},
			{"type":"acceptance"},
			{"type":"acceptance","acceptance_provision_entitlement":null},
			{"type":"acceptance","acceptance_provision_entitlement":""},
			{"type":"acceptance","acceptance_provision_entitlement":"UNKNOWN_CANARY"}
		]}`)
	})
	stages, err := c.ListRunStages(t.Context(), uuid.New())
	want := []string{"enabled", "not_enabled", "", "", "", "not_enabled"}
	if err != nil || len(stages) != len(want) {
		t.Fatalf("ListRunStages = %+v, %v", stages, err)
	}
	for i, st := range stages {
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		got, present := obj["acceptance_provision_entitlement"]
		if st.AcceptanceProvisionEntitlement != want[i] || present != (want[i] != "") || (present && got != want[i]) {
			t.Errorf("stage %d: want verdict %q (omit empty), got %s", i, want[i], raw)
		}
		for _, forbidden := range []string{"argv", "SECRET", "UNKNOWN_CANARY"} {
			if bytes.Contains(raw, []byte(forbidden)) {
				t.Errorf("stage %d leaked %s", i, raw)
			}
		}
	}
}
