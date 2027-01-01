package server

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

/*
 * Tests for the plan-as-contract path on the implement-stage prompt
 * (#223). These need a richer run.Repository fake than the prompt
 * tests use today (must return real stages from ListStagesForRun)
 * and an artifact.Repository fake — both kept local to this file so
 * the existing prompt_test.go scaffolding stays untouched.
 */

// planPromptRunRepo extends promptRunRepo's intent with a working
// ListStagesForRun. Two stages per run is the v0 shape (plan +
// implement). The implement-stage prompt resolution walks
// ListStagesForRun → finds the plan stage → reads its artifacts.
type planPromptRunRepo struct {
	stages    map[uuid.UUID][]*run.Stage
	stageByID map[uuid.UUID]*run.Stage
	runs      map[uuid.UUID]*run.Run
	listErr   error
}

func newPlanPromptRunRepo() *planPromptRunRepo {
	return &planPromptRunRepo{
		stages:    map[uuid.UUID][]*run.Stage{},
		stageByID: map[uuid.UUID]*run.Stage{},
		runs:      map[uuid.UUID]*run.Run{},
	}
}

func (r *planPromptRunRepo) seedRun(rn *run.Run) { r.runs[rn.ID] = rn }
func (r *planPromptRunRepo) seedStages(runID uuid.UUID, stages ...*run.Stage) {
	r.stages[runID] = append(r.stages[runID], stages...)
	for _, s := range stages {
		r.stageByID[s.ID] = s
	}
}

func (r *planPromptRunRepo) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	if s, ok := r.stageByID[id]; ok {
		return s, nil
	}
	return nil, run.ErrNotFound
}
func (r *planPromptRunRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if rn, ok := r.runs[id]; ok {
		return rn, nil
	}
	return nil, run.ErrNotFound
}
func (r *planPromptRunRepo) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.stages[runID], nil
}

func (r *planPromptRunRepo) CreateRun(context.Context, run.CreateRunParams) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}
func (r *planPromptRunRepo) ListRuns(context.Context, run.ListRunsFilter) ([]*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) TransitionRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) RetryRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) SetRunPullRequestURL(context.Context, uuid.UUID, string) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) CreateStage(context.Context, run.CreateStageParams) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *planPromptRunRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}
func (r *planPromptRunRepo) RetryStage(context.Context, uuid.UUID, run.StageState) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *planPromptRunRepo) TransitionStage(context.Context, uuid.UUID, run.StageState, *run.StageCompletion) (*run.Stage, error) {
	return nil, errors.New("not used")
}

// planArtifactRepo holds canned artifacts keyed by stage_id.
type planArtifactRepo struct {
	byStage map[uuid.UUID][]*artifact.Artifact
	listErr error
}

func newPlanArtifactRepo() *planArtifactRepo {
	return &planArtifactRepo{byStage: map[uuid.UUID][]*artifact.Artifact{}}
}

func (r *planArtifactRepo) seed(stageID uuid.UUID, arts ...*artifact.Artifact) {
	r.byStage[stageID] = append(r.byStage[stageID], arts...)
}

func (r *planArtifactRepo) ListForStage(_ context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.byStage[stageID], nil
}

func (r *planArtifactRepo) Get(_ context.Context, _ uuid.UUID) (*artifact.Artifact, error) {
	return nil, errors.New("not used")
}

func (r *planArtifactRepo) GetByHash(_ context.Context, _ uuid.UUID, _ string) (*artifact.Artifact, error) {
	return nil, artifact.ErrNotFound
}

func (r *planArtifactRepo) Create(_ context.Context, _ artifact.CreateParams) (*artifact.Artifact, error) {
	return nil, errors.New("not used")
}

// planAuditRepo records appended entries; the implement-prompt
// handler emits `plan_missing_for_implement` when the plan isn't
// found, and the test asserts that. byRunCategory supports seeding
// canned entries for ListForRunByCategory.
type planAuditRepo struct {
	appended      []audit.ChainAppendParams
	byRunCategory map[string][]*audit.Entry
	allEntries    []*audit.Entry
}

// seedAll seeds entries returned by ListAll, which implementCalibrationP95
// scans for runtime_observed implement-stage samples.
func (a *planAuditRepo) seedAll(entries ...*audit.Entry) {
	a.allEntries = append(a.allEntries, entries...)
}

func (a *planAuditRepo) seedByCategory(runID uuid.UUID, category string, entries ...*audit.Entry) {
	if a.byRunCategory == nil {
		a.byRunCategory = map[string][]*audit.Entry{}
	}
	key := runID.String() + ":" + category
	a.byRunCategory[key] = append(a.byRunCategory[key], entries...)
}

func (a *planAuditRepo) Append(context.Context, audit.AppendParams) (*audit.Entry, error) {
	return nil, errors.New("not used")
}

func (a *planAuditRepo) ChainsByParent(_ context.Context, _ uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *planAuditRepo) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	a.appended = append(a.appended, p)
	rid := p.RunID
	return &audit.Entry{ID: uuid.New(), RunID: &rid}, nil
}
func (a *planAuditRepo) AppendGlobalChained(context.Context, audit.GlobalChainAppendParams) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (a *planAuditRepo) ListGlobal(context.Context) ([]*audit.Entry, error) {
	return nil, nil
}

func (a *planAuditRepo) ListGlobalByAccount(context.Context, *uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *planAuditRepo) ListAll(context.Context, audit.ListAllParams) ([]*audit.Entry, error) {
	return a.allEntries, nil
}
func (a *planAuditRepo) Get(context.Context, uuid.UUID) (*audit.Entry, error) {
	return nil, audit.ErrNotFound
}
func (a *planAuditRepo) ListForRun(context.Context, uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *planAuditRepo) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.byRunCategory != nil {
		key := runID.String() + ":" + category
		if entries, ok := a.byRunCategory[key]; ok {
			return entries, nil
		}
	}
	return nil, nil
}
func (a *planAuditRepo) LastForRun(context.Context, uuid.UUID) (*audit.Entry, error) {
	return nil, audit.ErrNotFound
}

// fixturePlanJSON returns a minimal standard_v1 plan as the bytes an
// artifact would carry. Uses planfixture.Valid() so all required schema
// fields (including predicted_runtime_minutes and predicted_runtime_confidence)
// are present.
func fixturePlanJSON(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(planfixture.Valid())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newImplementPromptServer(t *testing.T) (*Server, *planPromptRunRepo, *planArtifactRepo, *planAuditRepo, *signingFake, *stubIssueGetter) {
	t.Helper()
	rr := newPlanPromptRunRepo()
	ar := newPlanArtifactRepo()
	au := &planAuditRepo{}
	sf := newSigningFake()
	gh := &stubIssueGetter{}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ArtifactRepo: ar,
		AuditRepo:    au,
		SigningRepo:  sf,
	})
	s.promptIssueGetterOverride = gh
	return s, rr, ar, au, sf, gh
}

// seedRunWithStages helper: seeds a run with plan + implement stages
// and returns their ids so tests can target either one.
func seedRunWithStages(rr *planPromptRunRepo) (runID, planStageID, implStageID uuid.UUID, _ *run.Run) {
	runID = uuid.New()
	planStageID = uuid.New()
	implStageID = uuid.New()
	triggerRef := "issue:42"
	installation := int64(99)
	rn := &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		InstallationID:  &installation,
	}
	rr.seedRun(rn)
	rr.seedStages(runID,
		&run.Stage{ID: planStageID, RunID: runID, Type: run.StageTypePlan, Sequence: 0},
		&run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement, Sequence: 1},
	)
	return runID, planStageID, implStageID, rn
}

func TestImplementPrompt_LeadsWithApprovedPlan(t *testing.T) {
	s, rr, ar, au, sf, gh := newImplementPromptServer(t)
	runID, planStageID, implStageID, _ := seedRunWithStages(rr)

	// Plan artifact stored under the plan stage.
	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       fixturePlanJSON(t),
		ContentHash:   "deadbeef",
		CreatedAt:     time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC),
	})

	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "We need a foo helper."}

	// Sign the request with the run's stored key (signature path
	// is unchanged from #218; we're just adding plan resolution).
	priv, _ := sf.issue(t, runID)
	w := promptRequestForStage(t, s, runID, implStageID, priv)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Approved plan (binding instruction)",
		"Add a thing.",
		"a.go (create)",
		"1. Do the work.",
		"binding instruction",
		"diverging silently",
		// Implement-stage prompt links the issue (#244): the body
		// is dropped and the agent is told to fetch.
		"Originating issue (link only — fetch if you need detail):",
		"Triggering issue: #42 · Add foo",
		"https://github.com/kuhlman-labs/example/issues/42",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
	if strings.Contains(resp.Prompt, "We need a foo helper.") {
		t.Errorf("implement prompt should not include the issue body verbatim:\n%s", resp.Prompt)
	}
	// No plan_missing_for_implement entry — the plan was found.
	for _, e := range au.appended {
		if e.Category == "plan_missing_for_implement" {
			t.Errorf("audit log emitted plan_missing_for_implement when plan was present: %+v", e)
		}
	}
}

func TestImplementPrompt_PicksMostRecentStandardV1Plan(t *testing.T) {
	// Plan stage retried produces multiple plan artifacts; the
	// handler must pick the most-recent. The plan-stage UI's
	// existing "most-recent wins" rule (frontend/routes/stage-detail
	// .tsx) is mirrored here.
	s, rr, ar, _, sf, gh := newImplementPromptServer(t)
	runID, planStageID, implStageID, _ := seedRunWithStages(rr)
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "ctx"}

	v := "standard_v1"
	older := []byte(`{"plan_version":"standard_v1","summary":"OLDER PLAN","scope":{"files":[]},"approach":[],"verification":{"test_strategy":"x","rollback_plan":"y"},"ticket_reference":{"type":"github_issue","url":"u","id":"i"},"generated_by":{"agent":"a","model":"m","timestamp":"2026-05-07T12:00:00Z"}}`)
	newer := []byte(`{"plan_version":"standard_v1","summary":"NEWER PLAN","scope":{"files":[]},"approach":[],"verification":{"test_strategy":"x","rollback_plan":"y"},"ticket_reference":{"type":"github_issue","url":"u","id":"i"},"generated_by":{"agent":"a","model":"m","timestamp":"2026-05-07T12:00:00Z"}}`)

	ar.seed(planStageID,
		&artifact.Artifact{
			ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &v,
			Content: older, ContentHash: "old", CreatedAt: time.Date(2026, 5, 7, 11, 0, 0, 0, time.UTC),
		},
		&artifact.Artifact{
			ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &v,
			Content: newer, ContentHash: "new", CreatedAt: time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC),
		},
	)

	priv, _ := sf.issue(t, runID)
	w := promptRequestForStage(t, s, runID, implStageID, priv)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !strings.Contains(resp.Prompt, "NEWER PLAN") {
		t.Errorf("expected newer plan summary in prompt:\n%s", resp.Prompt)
	}
	if strings.Contains(resp.Prompt, "OLDER PLAN") {
		t.Errorf("older plan leaked into prompt:\n%s", resp.Prompt)
	}
}

func TestImplementPrompt_NoPlan_FallsBackAndAuditsTheGap(t *testing.T) {
	// Plan stage exists but no standard_v1 artifact has been
	// uploaded yet (race between dispatch and upload, or a
	// non-issue-triggered run). The handler returns the
	// issue-only prompt and emits a plan_missing_for_implement
	// audit entry so reviewers can tell the agent worked off the
	// issue rather than an approved plan.
	s, rr, _, au, sf, gh := newImplementPromptServer(t)
	runID, _, implStageID, _ := seedRunWithStages(rr)
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "context"}

	priv, _ := sf.issue(t, runID)
	w := promptRequestForStage(t, s, runID, implStageID, priv)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if strings.Contains(resp.Prompt, "Approved plan (binding instruction)") {
		t.Errorf("plan section appeared without an artifact:\n%s", resp.Prompt)
	}
	if !strings.Contains(resp.Prompt, "Triggering issue: #42") {
		t.Errorf("issue context missing from fallback prompt:\n%s", resp.Prompt)
	}

	found := false
	for _, e := range au.appended {
		if e.Category == "plan_missing_for_implement" {
			found = true
			if e.StageID == nil || *e.StageID != implStageID {
				t.Errorf("audit StageID = %v, want implement stage %v", e.StageID, implStageID)
			}
		}
	}
	if !found {
		t.Errorf("expected plan_missing_for_implement audit entry; got %+v", au.appended)
	}
}

func TestImplementPrompt_WalksParentRunForRetry(t *testing.T) {
	// A CI-failure retry run (#279 / E16) has no plan stage of its
	// own — variant A skips plan in the retry. The implement-stage
	// prompt builder must walk parent_run_id to find the parent's
	// approved plan; without this the retry would fall back to the
	// issue-only prompt and the audit log would (incorrectly) emit
	// plan_missing_for_implement for every retry.
	s, rr, ar, au, sf, gh := newImplementPromptServer(t)
	parentRunID, parentPlanStageID, _, _ := seedRunWithStages(rr)
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "ctx"}

	v := "standard_v1"
	ar.seed(parentPlanStageID, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       parentPlanStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       fixturePlanJSON(t),
		ContentHash:   "p",
		CreatedAt:     time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC),
	})

	// Seed a retry run pointing at parent, with no plan stage of
	// its own — only implement.
	retryRunID := uuid.New()
	retryImplStageID := uuid.New()
	parentID := parentRunID
	triggerRef := "issue:42"
	installation := int64(99)
	rr.seedRun(&run.Run{
		ID:             retryRunID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
		ParentRunID:    &parentID,
		RetryAttempt:   1,
	})
	rr.seedStages(retryRunID,
		&run.Stage{ID: retryImplStageID, RunID: retryRunID, Type: run.StageTypeImplement, Sequence: 0},
	)

	priv, _ := sf.issue(t, retryRunID)
	w := promptRequestForStage(t, s, retryRunID, retryImplStageID, priv)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !strings.Contains(resp.Prompt, "Approved plan (binding instruction)") {
		t.Errorf("retry prompt missed parent's plan:\n%s", resp.Prompt)
	}
	if !strings.Contains(resp.Prompt, "Add a thing.") {
		t.Errorf("retry prompt missed parent plan summary:\n%s", resp.Prompt)
	}
	for _, e := range au.appended {
		if e.Category == "plan_missing_for_implement" {
			t.Errorf("retry path should not emit plan_missing_for_implement when parent had a plan: %+v", e)
		}
	}
}

func TestImplementPrompt_PlanRender_WorksWithoutSignatureRequirement(t *testing.T) {
	// The SPA-readable /prompt-render endpoint resolves the plan
	// the same way as the signature-authed runner endpoint. This
	// is what the implement-stage session view (#215) shows the
	// user — it must reflect the same approved plan.
	s, rr, ar, _, _, gh := newImplementPromptServer(t)
	runID, planStageID, implStageID, _ := seedRunWithStages(rr)
	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &v,
		Content:   fixturePlanJSON(t),
		CreatedAt: time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC),
	})
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "ctx"}
	_ = runID

	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", implStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !strings.Contains(resp.Prompt, "Approved plan (binding instruction)") {
		t.Errorf("plan-render path missed the plan section:\n%s", resp.Prompt)
	}
}

func TestImplementPrompt_BothEndpointsProduceIdenticalBody(t *testing.T) {
	// Belt-and-suspenders for the audit story: the signature-authed
	// runner path and the SPA-readable render path must produce
	// byte-identical prompts. If they ever diverge, the audit log's
	// "what the agent saw" record stops matching what reviewers
	// inspect.
	s, rr, ar, _, sf, gh := newImplementPromptServer(t)
	runID, planStageID, implStageID, _ := seedRunWithStages(rr)
	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &v,
		Content: fixturePlanJSON(t), CreatedAt: time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC),
	})
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "context"}

	priv, _ := sf.issue(t, runID)
	signed := promptRequestForStage(t, s, runID, implStageID, priv)
	if signed.Code != http.StatusOK {
		t.Fatalf("signed status = %d", signed.Code)
	}
	rendered := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", implStageID), nil)
	rw := httptest.NewRecorder()
	s.Handler().ServeHTTP(rw, rendered)
	if rw.Code != http.StatusOK {
		t.Fatalf("rendered status = %d", rw.Code)
	}

	var sb, rb promptResponse
	_ = json.Unmarshal(signed.Body.Bytes(), &sb)
	_ = json.Unmarshal(rw.Body.Bytes(), &rb)
	if sb.Prompt != rb.Prompt {
		t.Errorf("signed vs rendered diverged:\nsigned:\n%s\n---\nrendered:\n%s", sb.Prompt, rb.Prompt)
	}
	if sb.PromptHash != rb.PromptHash {
		t.Errorf("hash diverged: %q vs %q", sb.PromptHash, rb.PromptHash)
	}
}

// TestPlanPrompt_SurfaceCouplingSiblingMap_NamesLockstepSibling is the
// cross-boundary done-means test for #1797: the plan-stage prompt built via
// handleGetStagePrompt must name status_template.go as notifier.go's required
// lockstep sibling, proving the server accessor → prompt.Trigger →
// buildPlan render seam is wired end-to-end. It asserts SHIPPED behavior (a
// no-op touch that fails to thread the registry fails this test, Done-means
// rule #1169). The plan stage needs no plan artifact — the sibling map renders
// from the static surfacePatterns registry alone.
func TestPlanPrompt_SurfaceCouplingSiblingMap_NamesLockstepSibling(t *testing.T) {
	s, rr, _, _, sf, gh := newImplementPromptServer(t)
	runID, planStageID, _, _ := seedRunWithStages(rr)
	gh.issue = &githubclient.Issue{Number: 42, Title: "Multi-surface change", Body: "ctx"}

	priv, _ := sf.issue(t, runID)
	w := promptRequestForStage(t, s, runID, planStageID, priv)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Surface-coupling sibling map",
		"backend/internal/issuecomment/notifier.go",
		"backend/internal/issuecomment/status_template.go",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("plan-stage prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}

	// Locate the sibling-map section and confirm notifier.go and its lockstep
	// sibling status_template.go co-occur on the same rendered pattern line —
	// not merely elsewhere in the (large) prompt.
	idx := strings.Index(resp.Prompt, "actor @-mention render surfaces")
	if idx < 0 {
		t.Fatalf("actor @-mention render surfaces pattern not rendered:\n%s", resp.Prompt)
	}
	line := resp.Prompt[idx:]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	if !strings.Contains(line, "notifier.go") || !strings.Contains(line, "status_template.go") {
		t.Errorf("actor @-mention pattern line does not name both lockstep siblings:\n%s", line)
	}
}

// TestGetStagePrompt_Plan_LockstepOneSliceRule is the #5499 HTTP-level seam
// for the planner-side cross-slice coupling rule: the signed GET
// /v0/stages/{id}/prompt for a plan stage — whose sibling map renders from the
// static surfacePatterns registry — carries the lockstep-in-one-slice rule.
func TestGetStagePrompt_Plan_LockstepOneSliceRule(t *testing.T) {
	s, rr, _, _, sf, gh := newImplementPromptServer(t)
	runID, planStageID, _, _ := seedRunWithStages(rr)
	gh.issue = &githubclient.Issue{Number: 5499, Title: "Decomposed change", Body: "ctx"}

	priv, _ := sf.issue(t, runID)
	w := promptRequestForStage(t, s, runID, planStageID, priv)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Lockstep-in-one-slice rule (when decomposing): keep every member of one pattern above that your plan scopes",
		"in ONE sub-plan's scope.files",
		"The plan gate's cross-slice coupling check reports a pattern split across slices to the reviewers",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("plan-stage prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
	if i, j := strings.Index(resp.Prompt, "Surface-coupling sibling map"), strings.Index(resp.Prompt, "Lockstep-in-one-slice rule"); i < 0 || j < i {
		t.Errorf("lockstep rule must render inside the sibling map (map at %d, rule at %d)", i, j)
	}
}

// planStageSpecYAMLWithCap builds a feature_change workflow whose implement
// stage declares max_files_changed = cap, for the plan-prompt file-count
// constraint integration test (#2053).
func planStageSpecYAMLWithCap(cap int) []byte {
	return []byte(fmt.Sprintf(`version: "0.3"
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
        constraints:
          - max_files_changed: %d
        produces:
          - artifact: pull_request
`, cap))
}

// TestPlanPrompt_FileCountConstraint_ResolvedFromSpec is the #2053 cross-
// boundary integration test: it drives GET /v0/stages/{id}/prompt-render for a
// feature_change plan stage and asserts the rendered plan prompt (the prompt
// trace) contains the spec-resolved max_files_changed cap. The two sub-cases use
// DIFFERENT cap values so a passing test proves the injected value tracks the
// spec's implement-stage constraint rather than a hardcoded constant
// (done-means #1169).
func TestPlanPrompt_FileCountConstraint_ResolvedFromSpec(t *testing.T) {
	for _, tc := range []struct {
		name string
		cap  int
	}{
		{name: "default-ish cap", cap: 25},
		{name: "non-default cap", cap: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, _, _, sf, gh := newImplementPromptServer(t)
			runID, planStageID, _, rn := seedRunWithStages(rr)
			rn.WorkflowSpec = planStageSpecYAMLWithCap(tc.cap)
			gh.issue = &githubclient.Issue{Number: 42, Title: "Cap test", Body: "ctx"}

			priv, _ := sf.issue(t, runID)
			w := promptRequestForStage(t, s, runID, planStageID, priv)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"File-count constraint",
				fmt.Sprintf("max_files_changed = %d", tc.cap),
				fmt.Sprintf("AT OR UNDER %d", tc.cap),
			} {
				if !strings.Contains(resp.Prompt, want) {
					t.Errorf("plan-stage prompt missing %q\n---\n%s", want, resp.Prompt)
				}
			}
		})
	}
}

func TestHandleGetStagePromptRender_BudgetContext(t *testing.T) {
	// Seed a run with a 30m workflow policy and a plan artifact where
	// predicted_runtime_minutes=9. Assert the implement-stage prompt
	// render includes the Budget context section with the expected
	// values, and that the plan-stage prompt does NOT include it.
	s, rr, ar, _, _, gh := newImplementPromptServer(t)
	_, planStageID, implStageID, rn := seedRunWithStages(rr)

	// WorkflowSpec with a 30m policy gives resolveAgentTimeout → 1800s → 30 minutes.
	rn.WorkflowSpec = []byte(planStageSpecYAML30m)

	planJSON, err := json.Marshal(planfixture.Valid(func(m map[string]any) {
		m["predicted_runtime_minutes"] = 9
		m["predicted_runtime_confidence"] = "medium"
	}))
	if err != nil {
		t.Fatal(err)
	}
	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       planJSON,
		ContentHash:   "budget-ctx-test",
		CreatedAt:     time.Date(2026, 5, 25, 12, 0, 0, 0, time.UTC),
	})
	gh.issue = &githubclient.Issue{Number: 42, Title: "Budget test", Body: "ctx"}

	// Implement stage → expect Budget context section.
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", implStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("implement stage status = %d:\n%s", w.Code, w.Body.String())
	}
	var implResp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &implResp); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"### Budget context", "9 minutes", "30 minutes"} {
		if !strings.Contains(implResp.Prompt, want) {
			t.Errorf("implement prompt missing %q\n---\n%s", want, implResp.Prompt)
		}
	}

	// Plan stage for the same run → Budget context section must be absent.
	req = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", planStageID), nil)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("plan stage status = %d:\n%s", w.Code, w.Body.String())
	}
	var planResp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &planResp); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(planResp.Prompt, "### Budget context") {
		t.Errorf("plan-stage prompt should not contain Budget context section:\n%s", planResp.Prompt)
	}
}

func TestHandleGetStagePromptRender_SpecBearingImplementResolvesPolicyTimeout(t *testing.T) {
	// A decomposed child carries the inherited workflow spec (30m policy).
	// Its implement-stage prompt must resolve agent_timeout_seconds to the
	// policy max_stage_runtime (1800s), not the runner's 15m (900s) default.
	// This is the behavioral guard for issue #593: without spec inheritance
	// the prompt layer falls back to 900 and the decomposition budget breaks.
	//
	// The plan predicts a small runtime (5m → plan term 10m) and no
	// calibration data exists, so both dynamic implement-timeout terms
	// (#523) land below the 30m spec floor — the spec budget governs and
	// the assertion stays exactly 1800. (The widening path is covered by
	// TestResolveImplementTimeout and the local-runner integration test.)
	s, rr, ar, _, _, gh := newImplementPromptServer(t)
	_, planStageID, implStageID, rn := seedRunWithStages(rr)
	rn.WorkflowSpec = []byte(planStageSpecYAML30m)

	smallPlanJSON, err := json.Marshal(planfixture.Valid(func(m map[string]any) {
		m["predicted_runtime_minutes"] = 5
	}))
	if err != nil {
		t.Fatal(err)
	}
	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       smallPlanJSON,
		ContentHash:   "spec-timeout-test",
		CreatedAt:     time.Date(2026, 5, 29, 12, 0, 0, 0, time.UTC),
	})
	gh.issue = &githubclient.Issue{Number: 42, Title: "Timeout test", Body: "ctx"}

	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", implStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("implement stage status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.AgentTimeoutSeconds != 1800 {
		t.Errorf("agent_timeout_seconds = %d, want 1800 (policy max_stage_runtime, not the 900s runner default)", resp.AgentTimeoutSeconds)
	}
}

func TestImplementPrompt_ApprovalConditions_Rendered(t *testing.T) {
	// Seed a run with an approval_submitted entry carrying decision=approve
	// and a non-empty comment. The implement-stage prompt must contain the
	// "Approval conditions" section with the comment verbatim.
	s, rr, ar, au, sf, gh := newImplementPromptServer(t)
	runID, planStageID, implStageID, _ := seedRunWithStages(rr)

	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       fixturePlanJSON(t),
		ContentHash:   "conditions-test",
		CreatedAt:     time.Date(2026, 5, 27, 12, 0, 0, 0, time.UTC),
	})
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "ctx"}

	approveComment := "add the cross-branch rejection test"
	payload, _ := json.Marshal(map[string]any{
		"decision": "approve",
		"comment":  approveComment,
	})
	au.seedByCategory(runID, "approval_submitted", &audit.Entry{
		ID:       uuid.New(),
		Payload:  payload,
		Category: "approval_submitted",
	})

	priv, _ := sf.issue(t, runID)
	w := promptRequestForStage(t, s, runID, implStageID, priv)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Approval conditions", approveComment} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
}

func TestImplementPrompt_ApprovalConditions_AbsentWhenNoComment(t *testing.T) {
	// No approval_submitted entry with a comment → "Approval conditions"
	// section must not appear.
	s, rr, ar, _, sf, gh := newImplementPromptServer(t)
	runID, planStageID, implStageID, _ := seedRunWithStages(rr)

	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       fixturePlanJSON(t),
		ContentHash:   "no-conditions-test",
		CreatedAt:     time.Date(2026, 5, 27, 12, 0, 0, 0, time.UTC),
	})
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "ctx"}

	priv, _ := sf.issue(t, runID)
	w := promptRequestForStage(t, s, runID, implStageID, priv)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resp.Prompt, "Approval conditions") {
		t.Errorf("Approval conditions section should not appear when no approve comment exists:\n%s", resp.Prompt)
	}
}

// runtimeObservedImplementEntry builds a runtime_observed audit entry for
// an implement-stage sample with the given actual runtime, attributed to
// runID so the workflow-id filter in implementCalibrationP95 resolves it.
func runtimeObservedImplementEntry(runID uuid.UUID, actualMinutes float64) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"stage_type":        "implement",
		"predicted_minutes": 10.0,
		"confidence":        "medium",
		"actual_minutes":    actualMinutes,
		"outcome":           "success",
	})
	rid := runID
	return &audit.Entry{
		ID:        uuid.New(),
		RunID:     &rid,
		Category:  "runtime_observed",
		Payload:   payload,
		Timestamp: time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
	}
}

// TestResolveImplementTimeout exercises the dynamic implement-stage kill
// cap (#523): max(spec budget, predicted×2, p95×1.5) clamped to spec×2,
// with best-effort fallbacks that never drop below the spec floor.
func TestResolveImplementTimeout(t *testing.T) {
	cases := []struct {
		name        string
		spec        time.Duration
		predicted   int       // 0 → no plan artifact seeded
		p95Samples  []float64 // implement actual_minutes; nil → no calibration
		wantMinutes float64
	}{
		{
			name:        "no plan, no calibration → spec floor",
			spec:        30 * time.Minute,
			wantMinutes: 30,
		},
		{
			name:        "plan predicts 23m → 46m under ceiling",
			spec:        30 * time.Minute,
			predicted:   23,
			wantMinutes: 46,
		},
		{
			name:        "plan predicts 40m → clamped to 60m ceiling",
			spec:        30 * time.Minute,
			predicted:   40,
			wantMinutes: 60,
		},
		{
			name:        "tiny plan but p95 floors above spec",
			spec:        15 * time.Minute,
			predicted:   2,
			p95Samples:  []float64{12},
			wantMinutes: 18, // p95 12 × 1.5
		},
		{
			name:        "plan and p95 both below spec → spec floor",
			spec:        30 * time.Minute,
			predicted:   5,
			p95Samples:  []float64{4},
			wantMinutes: 30,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, ar, au, _, _ := newImplementPromptServer(t)
			runID, planStageID, _, rn := seedRunWithStages(rr)

			if tc.predicted > 0 {
				planJSON, err := json.Marshal(planfixture.Valid(func(m map[string]any) {
					m["predicted_runtime_minutes"] = tc.predicted
				}))
				if err != nil {
					t.Fatal(err)
				}
				v := "standard_v1"
				ar.seed(planStageID, &artifact.Artifact{
					ID:            uuid.New(),
					StageID:       planStageID,
					Kind:          artifact.KindPlan,
					SchemaVersion: &v,
					Content:       planJSON,
					CreatedAt:     time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
				})
			}
			for _, m := range tc.p95Samples {
				au.seedAll(runtimeObservedImplementEntry(runID, m))
			}

			got := s.resolveImplementTimeout(context.Background(), rn, tc.spec)
			wantSecs := int(tc.wantMinutes * 60)
			if int(got.Seconds()) != wantSecs {
				t.Errorf("resolveImplementTimeout = %v (%ds), want %v minutes (%ds)",
					got, int(got.Seconds()), tc.wantMinutes, wantSecs)
			}
		})
	}
}

// TestResolvePlanGateBudget exercises the shared approval-time budget
// resolver (#994): max(spec budget, p95×1.5) clamped to spec×2, with the
// plan term deliberately excluded (no plan artifact is ever consulted)
// and calibration unavailability failing open to the spec floor.
func TestResolvePlanGateBudget(t *testing.T) {
	cases := []struct {
		name        string
		spec        time.Duration
		p95Samples  []float64 // implement actual_minutes; nil → no calibration
		wantMinutes float64
		wantSource  string
	}{
		{
			name:        "no calibration → spec floor",
			spec:        30 * time.Minute,
			wantMinutes: 30,
			wantSource:  "spec",
		},
		{
			name:        "p95 above spec → p95 wins",
			spec:        30 * time.Minute,
			p95Samples:  []float64{26},
			wantMinutes: 39, // 26 × 1.5
			wantSource:  "p95",
		},
		{
			name:        "p95 below spec → spec floor",
			spec:        30 * time.Minute,
			p95Samples:  []float64{10},
			wantMinutes: 30,
			wantSource:  "spec",
		},
		{
			name:        "p95 over the ceiling → clamped to spec×2",
			spec:        30 * time.Minute,
			p95Samples:  []float64{50},
			wantMinutes: 60, // 50 × 1.5 = 75 clamped to 60
			wantSource:  "ceiling",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, _, au, _, _ := newImplementPromptServer(t)
			runID, _, _, rn := seedRunWithStages(rr)
			for _, m := range tc.p95Samples {
				au.seedAll(runtimeObservedImplementEntry(runID, m))
			}

			got, source := s.resolvePlanGateBudget(context.Background(), rn.WorkflowID, tc.spec)
			wantSecs := int(tc.wantMinutes * 60)
			if int(got.Seconds()) != wantSecs {
				t.Errorf("resolvePlanGateBudget = %v (%ds), want %v minutes (%ds)",
					got, int(got.Seconds()), tc.wantMinutes, wantSecs)
			}
			if source != tc.wantSource {
				t.Errorf("source = %q, want %q", source, tc.wantSource)
			}
		})
	}
}

// TestResolveAgentTimeout_PlanStageNotWidened is the regression guard for
// approval condition (1): the dynamic implement widening must not leak into
// the plan stage's own agent_timeout_seconds. Even with a plan artifact that
// predicts a large runtime, resolveAgentTimeout for the plan stage type must
// return the spec-resolved value (1800s), not an enlarged one.
func TestResolveAgentTimeout_PlanStageNotWidened(t *testing.T) {
	s, rr, ar, _, _, _ := newImplementPromptServer(t)
	_, planStageID, _, rn := seedRunWithStages(rr)
	rn.WorkflowSpec = []byte(planStageSpecYAML30m)

	planJSON, err := json.Marshal(planfixture.Valid(func(m map[string]any) {
		m["predicted_runtime_minutes"] = 40 // would widen an implement stage to the 60m ceiling
	}))
	if err != nil {
		t.Fatal(err)
	}
	v := "standard_v1"
	ar.seed(planStageID, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       planJSON,
		CreatedAt:     time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
	})

	if got := s.resolveAgentTimeout(context.Background(), rn, run.StageTypePlan); got != 1800 {
		t.Errorf("plan-stage agent_timeout_seconds = %d, want 1800 (spec-resolved, not widened)", got)
	}
	// Sanity: the same run's implement stage IS widened (40×2=80m clamped to 60m = 3600s).
	if got := s.resolveAgentTimeout(context.Background(), rn, run.StageTypeImplement); got != 3600 {
		t.Errorf("implement-stage agent_timeout_seconds = %d, want 3600 (40m×2 clamped to 30m×2 ceiling)", got)
	}
}

// promptRequestForStage signs a GET /v0/stages/{id}/prompt request
// with the run's private key (mirroring the runner's behavior).
// Reuses the canonical signing message helper so the signing stays
// in lockstep with the production path.
func promptRequestForStage(t *testing.T, s *Server, _ uuid.UUID, stageID uuid.UUID, priv ed25519.PrivateKey) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt", stageID), nil)
	sig := ed25519.Sign(priv, PromptCanonicalMessage(stageID))
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(sig))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*planPromptRunRepo) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// TestPlanPrompt_BothEndpointsRenderKeyedPlanPath pins the server half of
// #4067: for a plan stage, BOTH the signed runner-facing GET
// /v0/stages/{id}/prompt and the SPA-readable /prompt-render thread the run and
// stage ids into the trigger, so each renders the run/stage-keyed handoff path
// /tmp/fishhawk-plan-<run>-<stage>.json for THAT stage's real ids — and never
// the shared legacy path concurrent plan stages collided on. Deleting the
// PlanRunID/PlanStageID assignment in either handler makes that endpoint render
// the legacy path, which reddens its row here.
func TestPlanPrompt_BothEndpointsRenderKeyedPlanPath(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		InstallationID:  &installation,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
	gh.issue = &githubclient.Issue{Number: 42, Title: "T", Body: "B", State: "open"}

	keyed := fmt.Sprintf("/tmp/fishhawk-plan-%s-%s.json", runID, stageID)
	if got := prompt.PlanArtifactPath(runID.String(), stageID.String()); got != keyed {
		t.Fatalf("prompt.PlanArtifactPath = %q, want %q", got, keyed)
	}

	signed := promptRequest(t, s, runID, stageID, priv, "")
	render := httptest.NewRecorder()
	s.Handler().ServeHTTP(render, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", stageID), nil))

	for name, w := range map[string]*httptest.ResponseRecorder{"/prompt": signed, "/prompt-render": render} {
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200:\n%s", name, w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
		if !strings.Contains(resp.Prompt, "Write the plan as a single JSON object to `"+keyed+"`") {
			t.Errorf("%s: plan prompt does not name the run/stage-keyed path %q", name, keyed)
		}
		if strings.Contains(resp.Prompt, prompt.LegacyPlanArtifactPath) {
			t.Errorf("%s: plan prompt still names the shared legacy path %q", name, prompt.LegacyPlanArtifactPath)
		}
	}
}

func (r *planPromptRunRepo) WorkflowIDsForRuns(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {

	return workflowIDsIn(r.runs, ids), nil
}
