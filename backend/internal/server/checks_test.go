package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcheckpublisher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
)

// stageCheckRepoFake implements the slice of stagecheck.Repository
// that the GET-checks handler exercises. Tests seed canned states.
type stageCheckRepoFake struct {
	byKey         map[string]*stagecheck.Check
	byStage       map[uuid.UUID][]*stagecheck.Check
	listErr       error
	matchingErr   error
	matchedStages []uuid.UUID
	appendCalls   []stagecheck.AppendParams
	// gitlabMatches is what FindMatchingStagesForGitLabPipeline returns;
	// gitlabMatchCalls records every match it was asked to resolve so a
	// test can assert the project-scoped key the ingester passed.
	matchCalls       []stagecheck.GitHubCheckRunMatch
	gitlabMatches    []stagecheck.StageRef
	gitlabMatchCalls []stagecheck.GitLabPipelineMatch
}

func newStageCheckRepoFake() *stageCheckRepoFake {
	return &stageCheckRepoFake{
		byKey:   map[string]*stagecheck.Check{},
		byStage: map[uuid.UUID][]*stagecheck.Check{},
	}
}

func (f *stageCheckRepoFake) seed(stageID uuid.UUID, c *stagecheck.Check) {
	f.byKey[stageID.String()+":"+c.Name] = c
	f.byStage[stageID] = append(f.byStage[stageID], c)
}

func (f *stageCheckRepoFake) Append(_ context.Context, p stagecheck.AppendParams) (*stagecheck.Check, error) {
	f.appendCalls = append(f.appendCalls, p)
	return &stagecheck.Check{StageID: p.StageID, Name: p.Name, State: stagecheck.DeriveState(p.Status, p.Conclusion)}, nil
}
func (f *stageCheckRepoFake) LatestForStage(_ context.Context, stageID uuid.UUID) ([]*stagecheck.Check, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.byStage[stageID], nil
}
func (f *stageCheckRepoFake) LatestForStageAndName(_ context.Context, stageID uuid.UUID, name string) (*stagecheck.Check, error) {
	if c, ok := f.byKey[stageID.String()+":"+name]; ok {
		return c, nil
	}
	return nil, stagecheck.ErrNotFound
}
func (f *stageCheckRepoFake) FindMatchingStages(_ context.Context, m stagecheck.GitHubCheckRunMatch) ([]uuid.UUID, error) {
	f.matchCalls = append(f.matchCalls, m)
	if f.matchingErr != nil {
		return nil, f.matchingErr
	}
	return f.matchedStages, nil
}
func (f *stageCheckRepoFake) FindMatchingStagesForGitLabPipeline(_ context.Context, m stagecheck.GitLabPipelineMatch) ([]stagecheck.StageRef, error) {
	f.gitlabMatchCalls = append(f.gitlabMatchCalls, m)
	if f.matchingErr != nil {
		return nil, f.matchingErr
	}
	return f.gitlabMatches, nil
}

// stageGetterRepo is a minimal run.Repository fake for the
// checks-read handler. GetStage and GetRun are exercised — the
// latter feeds the run's required-checks snapshot into the
// `declared` list (#251 / #254).
type stageGetterRepo struct {
	stages map[uuid.UUID]*run.Stage
	runs   map[uuid.UUID]*run.Run
	getErr error
}

func newStageGetterRepo() *stageGetterRepo {
	return &stageGetterRepo{
		stages: map[uuid.UUID]*run.Stage{},
		runs:   map[uuid.UUID]*run.Run{},
	}
}
func (r *stageGetterRepo) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	if s, ok := r.stages[id]; ok {
		return s, nil
	}
	return nil, run.ErrNotFound
}
func (r *stageGetterRepo) CreateRun(context.Context, run.CreateRunParams) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if rn, ok := r.runs[id]; ok {
		return rn, nil
	}
	return nil, run.ErrNotFound
}
func (r *stageGetterRepo) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}
func (r *stageGetterRepo) ListRuns(context.Context, run.ListRunsFilter) ([]*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) TransitionRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) RetryRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) SetRunPullRequestURL(context.Context, uuid.UUID, string) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) CreateStage(context.Context, run.CreateStageParams) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *stageGetterRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}
func (r *stageGetterRepo) TransitionStage(context.Context, uuid.UUID, run.StageState, *run.StageCompletion) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *stageGetterRepo) RetryStage(context.Context, uuid.UUID, run.StageState) (*run.Stage, error) {
	return nil, errors.New("not used")
}

func newChecksServer(t *testing.T) (*Server, *stageGetterRepo, *stageCheckRepoFake) {
	t.Helper()
	rr := newStageGetterRepo()
	scs := newStageCheckRepoFake()
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, StageCheckRepo: scs,
	})
	return s, rr, scs
}

func ptrStr(s string) *string { return &s }

func TestListStageChecks_HappyPath(t *testing.T) {
	s, rr, scs := newChecksServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	rr.runs[runID] = &run.Run{
		ID: runID,
		// #251 / #254: the response's `declared` list now sources
		// from the run's branch-protection snapshot rather than the
		// dropped spec-level gate.blocking_checks field.
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{
			Contexts: []string{"ci_pass", "fishhawk_audit_complete"},
			Sources:  []string{"branch_protection"},
		},
	}
	rr.stages[stageID] = &run.Stage{
		ID:    stageID,
		RunID: runID,
		Type:  run.StageTypeReview,
		Gate: &run.Gate{
			Kind: run.GateKindApproval,
		},
	}
	scs.seed(stageID, &stagecheck.Check{
		StageID: stageID, Name: "ci_pass", State: stagecheck.StatePass,
		Status: "completed", Conclusion: ptrStr("success"),
		HeadSHA: "abc", Timestamp: time.Now().UTC(),
	})

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/checks", stageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var got stageChecksListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Declared) != 2 {
		t.Errorf("Declared len = %d, want 2", len(got.Declared))
	}
	if len(got.Items) != 1 {
		t.Errorf("Items len = %d, want 1 (only ci_pass observed)", len(got.Items))
	}
	if got.Items[0].Name != "ci_pass" || got.Items[0].State != string(stagecheck.StatePass) {
		t.Errorf("first item = %+v, want ci_pass/pass", got.Items[0])
	}
}

// TestListStageChecks_RendersGitLabPipelineID pins the HTTP render boundary
// for the `gitlab_pipeline_id` detail field (E45.55 / #3490, approval
// condition 3): a row whose GitLabPipelineID is set renders the key with
// its value, and a NULL-id (GitHub-sourced) row OMITS the key entirely —
// asserted on the raw JSON, not a decoded struct, so a `,omitempty` drift
// cannot hide behind a zero-valued pointer.
func TestListStageChecks_RendersGitLabPipelineID(t *testing.T) {
	s, rr, scs := newChecksServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	rr.runs[runID] = &run.Run{ID: runID}
	// A non-review stage keeps the self-derived fishhawk_audit_complete row
	// out of items, so the two seeded rows are the whole payload.
	rr.stages[stageID] = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	pipelineID := int64(100)
	scs.seed(stageID, &stagecheck.Check{
		StageID: stageID, Name: "gitlab/pipeline", State: stagecheck.StatePass,
		Status: "completed", Conclusion: ptrStr("success"), HeadSHA: "abc",
		GitLabPipelineID: &pipelineID, Timestamp: time.Now().UTC(),
	})
	checkRunID := int64(999)
	scs.seed(stageID, &stagecheck.Check{
		StageID: stageID, Name: "ci/build", State: stagecheck.StatePass,
		Status: "completed", Conclusion: ptrStr("success"), HeadSHA: "abc",
		GitHubCheckRunID: &checkRunID, Timestamp: time.Now().UTC(),
	})

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/checks", stageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var got struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 2 {
		t.Fatalf("Items len = %d, want 2:\n%s", len(got.Items), w.Body.String())
	}
	byName := map[string]map[string]json.RawMessage{}
	for _, it := range got.Items {
		var name string
		_ = json.Unmarshal(it["name"], &name)
		byName[name] = it
	}
	if raw, ok := byName["gitlab/pipeline"]["gitlab_pipeline_id"]; !ok || string(raw) != "100" {
		t.Errorf("gitlab/pipeline row: gitlab_pipeline_id = %s (present=%v), want 100", raw, ok)
	}
	if raw, ok := byName["ci/build"]["gitlab_pipeline_id"]; ok {
		t.Errorf("ci/build row: gitlab_pipeline_id = %s, want the key OMITTED for a NULL-id row", raw)
	}
	if raw, ok := byName["ci/build"]["github_check_run_id"]; !ok || string(raw) != "999" {
		t.Errorf("ci/build row: github_check_run_id = %s (present=%v), want 999 (GitHub rows unchanged)", raw, ok)
	}
}

func TestListStageChecks_DeclaredButNotObserved(t *testing.T) {
	// Empty Items + non-empty Declared → SPA renders all as
	// not_tracked. The handler doesn't fill in placeholder rows;
	// the SPA does that derivation. `Declared` sources from the
	// run's required-checks snapshot post-#254.
	s, rr, _ := newChecksServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	rr.runs[runID] = &run.Run{
		ID: runID,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{
			Contexts: []string{"ci_pass"},
			Sources:  []string{"branch_protection"},
		},
	}
	rr.stages[stageID] = &run.Stage{
		ID:    stageID,
		RunID: runID,
		Type:  run.StageTypeReview,
		Gate: &run.Gate{
			Kind: run.GateKindApproval,
		},
	}
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/checks", stageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got stageChecksListResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Items) != 0 {
		t.Errorf("Items should be empty when nothing observed, got %+v", got.Items)
	}
	if len(got.Declared) != 1 || got.Declared[0] != "ci_pass" {
		t.Errorf("Declared = %v, want [ci_pass]", got.Declared)
	}
}

func TestListStageChecks_StageMissing_404(t *testing.T) {
	s, _, _ := newChecksServer(t)
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/checks", uuid.New()), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestListStageChecks_BadStageID_400(t *testing.T) {
	s, _, _ := newChecksServer(t)
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/not-a-uuid/checks", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestListStageChecks_Unconfigured_503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/checks", uuid.New()), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// TestFixupHeadResolution_ServerAndPublisherAgree is the #1682 binding
// condition 1 cross-boundary assertion: the server-side resolver
// (s.latestRunHeadSHA) and the publisher-side resolver (findHeadSHA, exercised
// through Publish's posted head) resolve the IDENTICAL head for the SAME audit
// history — a newest fixup_pushed head that supersedes the stale PR-open
// artifact head. Both delegate to auditcomplete.LatestReportedHeadSHA, so they
// cannot diverge; this proves it end-to-end across the two packages.
func TestFixupHeadResolution_ServerAndPublisherAgree(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	impl := rr.seedStage(r.ID, 1, run.StageStateSucceeded)
	impl.Type = run.StageTypeImplement

	arts := newFakeArtifactRepo()
	// The PR-open artifact carries the STALE head; a fix-up pushed a newer one.
	arts.all = append(arts.all, &artifact.Artifact{
		ID: uuid.New(), StageID: impl.ID,
		Kind:    artifact.KindPullRequest,
		Content: pullRequestArtifactBody("stalehead"),
	})

	au := newAuditFake()
	rid := r.ID
	fixPayload, _ := json.Marshal(map[string]any{"head_sha": "freshfixhead"})
	prPayload, _ := json.Marshal(map[string]any{"head_sha": "stalehead"})
	au.seeded = []*audit.Entry{
		{RunID: &rid, Category: "pull_request_opened", Sequence: 1, Payload: prPayload},
		{RunID: &rid, Category: "fixup_pushed", Sequence: 9, Payload: fixPayload},
	}

	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: arts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	// Server-side resolution.
	serverHead, ok, err := s.latestRunHeadSHA(context.Background(), r.ID)
	if err != nil || !ok {
		t.Fatalf("latestRunHeadSHA = (%q, %v, %v)", serverHead, ok, err)
	}

	// Publisher-side resolution (through Publish's posted head).
	gh := newPublisherFakeGitHub()
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: rr, Artifacts: arts, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	if _, err := pub.Publish(context.Background(), r.ID, stagecheck.StatePass, nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(gh.calls()) != 1 {
		t.Fatalf("expected 1 publish, got %d", len(gh.calls()))
	}
	publisherHead := gh.calls()[0].params.HeadSHA

	if serverHead != "freshfixhead" {
		t.Errorf("server head = %q, want freshfixhead", serverHead)
	}
	if serverHead != publisherHead {
		t.Errorf("head divergence: server = %q, publisher = %q (must be identical)", serverHead, publisherHead)
	}
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*stageGetterRepo) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// --- #3092: the `resolved` array on the audit-complete row ---

// chainedEntry builds an audit entry whose EntryHash is genuinely computed
// from its inputs and linked to `prev`, so auditcomplete's chain-verify rule
// agrees with the fixture instead of reporting chain_invalid.
func chainedEntry(t *testing.T, runID uuid.UUID, stageID *uuid.UUID, seq int64, category string, payload json.RawMessage, prev *string) *audit.Entry {
	t.Helper()
	if payload == nil {
		payload = json.RawMessage(`{}`)
	}
	rid := runID
	ts := time.Date(2026, 5, 7, 12, 0, int(seq), 0, time.UTC)
	hash, err := audit.ComputeEntryHash(audit.HashInputs{
		RunID: &rid, StageID: stageID, Timestamp: ts, Category: category, Payload: payload, PrevHash: prev,
	})
	if err != nil {
		t.Fatalf("ComputeEntryHash: %v", err)
	}
	return &audit.Entry{
		ID: uuid.New(), Sequence: seq, RunID: &rid, StageID: stageID,
		Timestamp: ts, Category: category, Payload: payload, PrevHash: prev, EntryHash: hash,
	}
}

func traceVariant(t *testing.T, variant string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]string{"variant": variant})
	if err != nil {
		t.Fatalf("marshal variant: %v", err)
	}
	return b
}

// checksDecompositionFixture wires the checks handler over the orchestrator
// fake with a decomposed parent whose implement stage carries NO trace of its
// own. `withChildren` mints two trace-complete decomposition children.
func checksDecompositionFixture(t *testing.T, withChildren bool) (*Server, uuid.UUID) {
	t.Helper()
	rr := newOrchestratorRepo()
	parent := rr.seedRun()

	planStage := rr.seedStage(parent.ID, 1, run.StageStateSucceeded)
	planStage.Type = run.StageTypePlan
	impl := rr.seedStage(parent.ID, 2, run.StageStateSucceeded)
	impl.Type = run.StageTypeImplement
	rev := rr.seedStage(parent.ID, 3, run.StageStateAwaitingApproval)
	rev.Type = run.StageTypeReview

	arts := newFakeArtifactRepo()
	planSchema := "standard_v1"
	arts.all = append(arts.all,
		&artifact.Artifact{ID: uuid.New(), StageID: planStage.ID, Kind: artifact.KindPlan, SchemaVersion: &planSchema, Content: json.RawMessage(`{}`)},
		&artifact.Artifact{ID: uuid.New(), StageID: impl.ID, Kind: artifact.KindPullRequest, Content: json.RawMessage(`{}`)},
	)

	au := newAuditFake()
	// Parent chain: the PLAN stage is trace-complete; the IMPLEMENT stage
	// ships nothing (the fan-out stage runs no agent).
	e1 := chainedEntry(t, parent.ID, &planStage.ID, 1, "trace_uploaded", traceVariant(t, "raw"), nil)
	e2 := chainedEntry(t, parent.ID, &planStage.ID, 2, "trace_uploaded", traceVariant(t, "redacted"), &e1.EntryHash)
	au.seeded = append(au.seeded, e1, e2)

	if withChildren {
		for i := 0; i < 2; i++ {
			child := rr.seedDecomposedChild(parent.ID, i, run.StateSucceeded)
			childImpl := rr.seedStage(child.ID, 1, run.StageStateSucceeded)
			childImpl.Type = run.StageTypeImplement
			c1 := chainedEntry(t, child.ID, &childImpl.ID, 1, "trace_uploaded", traceVariant(t, "raw"), nil)
			c2 := chainedEntry(t, child.ID, &childImpl.ID, 2, "trace_uploaded", traceVariant(t, "redacted"), &c1.EntryHash)
			au.seeded = append(au.seeded, c1, c2)
		}
	}

	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, StageCheckRepo: newStageCheckRepoFake(),
		ArtifactRepo: arts, AuditRepo: au,
	})
	return s, rev.ID
}

func auditCompleteRow(t *testing.T, s *Server, reviewStageID uuid.UUID) stageCheckResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/checks", reviewStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var got stageChecksListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, it := range got.Items {
		if it.Name == AuditCompleteCheckName {
			return it
		}
	}
	t.Fatalf("no %s row in %+v", AuditCompleteCheckName, got.Items)
	return stageCheckResponse{}
}

// TestListStageChecks_ResolvedArray pins the wire contract both ways: the
// `resolved` array is emitted on the audit-complete row for a resolved
// decomposition, naming both child run ids, and the KEY IS ABSENT ENTIRELY
// (omitempty) for a run with no resolution.
func TestListStageChecks_ResolvedArray(t *testing.T) {
	t.Run("resolved decomposition emits resolved", func(t *testing.T) {
		s, revID := checksDecompositionFixture(t, true)
		row := auditCompleteRow(t, s, revID)
		if row.State != string(stagecheck.StatePass) {
			t.Fatalf("state = %s, want pass; missing=%+v", row.State, row.Missing)
		}
		if len(row.Resolved) != 1 {
			t.Fatalf("want 1 resolution on the audit-complete row; got %+v", row.Resolved)
		}
		if len(row.Resolved[0].ChildRunIDs) != 2 {
			t.Fatalf("resolution must name both child runs; got %+v", row.Resolved[0].ChildRunIDs)
		}
	})

	t.Run("no resolution omits the key", func(t *testing.T) {
		s, revID := checksDecompositionFixture(t, false)
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/checks", revID), nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		var raw struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, it := range raw.Items {
			if string(it["name"]) != `"`+AuditCompleteCheckName+`"` {
				continue
			}
			if _, present := it["resolved"]; present {
				t.Fatalf("`resolved` must be omitted entirely when empty; got %v", it)
			}
			return
		}
		t.Fatalf("no %s row in %s", AuditCompleteCheckName, w.Body.String())
	})
}

// --- E64.42 / #3159: the two republish helpers ------------------------------

// mergeOrderLog is the SHARED, ordered call log the pre-merge tests assert on.
// Both the Check Run publisher fake and the merge seam fake append to ONE log,
// so a test can assert the publish was recorded strictly BEFORE the merge
// dispatch rather than merely that both happened. Presence-only assertions are
// satisfied by a publish that lands AFTER the dispatch — which heals nothing,
// because the stranded in_progress check is precisely what makes the dispatch
// fail 409 merge_checks_pending.
type mergeOrderLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *mergeOrderLog) record(what string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, what)
}

func (l *mergeOrderLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}

// indexOf returns the position of the first `what` entry, or -1.
func (l *mergeOrderLog) indexOf(what string) int {
	for i, e := range l.snapshot() {
		if e == what {
			return i
		}
	}
	return -1
}

const (
	mergeOrderPublish = "publish"
	mergeOrderMerge   = "merge"
)

// orderedPublishGitHub is a CheckRunCreator that appends to the shared ordered
// log. err, when non-nil, makes every publish fail (the best-effort tests).
type orderedPublishGitHub struct {
	log *mergeOrderLog
	err error
}

func (g *orderedPublishGitHub) CreateCheckRun(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, p githubclient.CreateCheckRunParams) (*githubclient.CreateCheckRunResult, error) {
	g.log.record(mergeOrderPublish)
	if g.err != nil {
		return nil, g.err
	}
	return &githubclient.CreateCheckRunResult{ID: 1, HTMLURL: "https://github.com/x/y/runs/1"}, nil
}

// orderedLogMerger is a GitHubMerger that appends to the same shared log.
type orderedLogMerger struct {
	log    *mergeOrderLog
	called int
	err    error
}

func (m *orderedLogMerger) MergePullRequest(_ context.Context, _ *run.Run, _ string) error {
	m.log.record(mergeOrderMerge)
	m.called++
	return m.err
}

// assertPublishPrecedesMerge is the shared ordering assertion.
func assertPublishPrecedesMerge(t *testing.T, log *mergeOrderLog) {
	t.Helper()
	pub, mrg := log.indexOf(mergeOrderPublish), log.indexOf(mergeOrderMerge)
	if pub < 0 {
		t.Fatalf("no audit-complete publish recorded before the merge; log = %v", log.snapshot())
	}
	if mrg < 0 {
		t.Fatalf("no merge dispatch recorded; log = %v", log.snapshot())
	}
	if pub > mrg {
		t.Fatalf("publish recorded AFTER the merge dispatch; log = %v (healing after the dispatch is useless: "+
			"the stranded in_progress check is what makes the dispatch fail)", log.snapshot())
	}
}

// TestRepublishAuditCheckBeforeMerge_NilPublisher_NoPanic pins the dev /
// legacy posture: with no ExternalURL (and so no publisher) the helper is a
// clean no-op rather than a nil-pointer panic on the merge path.
func TestRepublishAuditCheckBeforeMerge_NilPublisher_NoPanic(t *testing.T) {
	rr := newOrchestratorRepo()
	au := newAuditCompleteAuditFake()
	arts := newFakeArtifactRepo()
	r := seedPublishableRun(t, rr, au, arts, "abc12345")
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: arts,
		StageCheckRepo: newFakeStageCheckRepo(),
		// No ExternalURL → no publisher.
	})
	if s.auditCheckPublisher != nil {
		t.Fatal("publisher should be nil without ExternalURL/GitHub; test cannot discriminate")
	}
	s.republishAuditCheckBeforeMerge(context.Background(), r.ID)
}

// TestRepublishAuditCheckOnRunTerminal_NilPublisher_NoPanic is the sibling for
// the run-termination helper. Two separately-named functions means two
// separately-deletable controls, so each needs its own nil-publisher pin.
func TestRepublishAuditCheckOnRunTerminal_NilPublisher_NoPanic(t *testing.T) {
	rr := newOrchestratorRepo()
	au := newAuditCompleteAuditFake()
	arts := newFakeArtifactRepo()
	r := seedPublishableRun(t, rr, au, arts, "abc12345")
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: arts,
		StageCheckRepo: newFakeStageCheckRepo(),
	})
	if s.auditCheckPublisher != nil {
		t.Fatal("publisher should be nil without ExternalURL/GitHub; test cannot discriminate")
	}
	s.republishAuditCheckOnRunTerminal(context.Background(), r.ID)
}

// --- E64.59 / #3190: force is scoped to the strand-clearing republishes ------

// TestRepublishAuditCheck_ReconcilerPathIsNotForced is the ANTI-NOISE pin. The
// merge reconciler's heal sweep runs RepublishAuditCheck on every parked review
// stage every 60 seconds; forcing it would post a new check run per minute per
// parked run, which is noise replacing legibility. An identical state must
// still dedup to nothing on that path.
//
// The DISCRIMINATOR is the sibling assertion in the same test: the
// strand-clearing republishAuditCheckBeforeMerge, driven against the SAME
// server and the SAME already-published state, DOES post. Without it a silently
// broken publish would satisfy the zero-second-call assertion while testing
// nothing.
func TestRepublishAuditCheck_ReconcilerPathIsNotForced(t *testing.T) {
	rr := newOrchestratorRepo()
	au := newAuditCompleteAuditFake()
	arts := newFakeArtifactRepo()
	r := seedPublishableRun(t, rr, au, arts, "abc12345")
	gh := newPublisherFakeGitHub()
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: arts,
		StageCheckRepo: newFakeStageCheckRepo(),
		ExternalURL:    "https://app.fishhawk.example.com",
	})
	wireEpisodePublisher(s, gh, rr, arts)
	ctx := context.Background()

	// Tick one: publishes and warms the dedup cache.
	s.RepublishAuditCheck(ctx, r.ID)
	if got := len(gh.calls()); got != 1 {
		t.Fatalf("first reconciler tick published %d check runs, want 1", got)
	}
	// Ticks two and three: identical state, nothing posted.
	s.RepublishAuditCheck(ctx, r.ID)
	s.RepublishAuditCheck(ctx, r.ID)
	if got := len(gh.calls()); got != 1 {
		t.Fatalf("the 60s reconciler sweep published %d check runs across 3 ticks, want 1 — "+
			"a forced publish on a timer posts a check run per minute per parked run", got)
	}

	// The discriminator: the strand-clearing path DOES force past the same
	// dedup entry, on the same server and the same state.
	if _, ok := s.republishAuditCheckBeforeMerge(ctx, r.ID); !ok {
		t.Fatal("the before-merge republish did not compute a result; the zero-call assertion above cannot discriminate")
	}
	if got := len(gh.calls()); got != 2 {
		t.Fatalf("the before-merge republish published %d check runs total, want 2 (it must force past the dedup)", got)
	}
}

// TestRecomputeAndForcePublishAuditComplete_NilRepos_ReportsNotComputed pins the
// dev-posture degrade of the forcing sibling: with no repos wired it must report
// "we never got to look" (ok=false) rather than a zero Result the merge handler
// would read as a decided not-pending state.
func TestRecomputeAndForcePublishAuditComplete_NilRepos_ReportsNotComputed(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", StageCheckRepo: newFakeStageCheckRepo()})
	if _, ok := s.recomputeAndForcePublishAuditComplete(context.Background(), uuid.New()); ok {
		t.Fatal("with no RunRepo/ArtifactRepo/AuditRepo the forcing republish must report not-computed")
	}
}

// TestRecomputeAndForcePublishAuditComplete_ComputeError_ReportsNotComputed is
// the other not-computed branch: a failing audit read makes ComputeResult error,
// which must degrade to ok=false (and no publish), never to a decided state.
func TestRecomputeAndForcePublishAuditComplete_ComputeError_ReportsNotComputed(t *testing.T) {
	rr := newOrchestratorRepo()
	au := newAuditCompleteAuditFake()
	arts := newFakeArtifactRepo()
	r := seedPublishableRun(t, rr, au, arts, "abc12345")
	gh := newPublisherFakeGitHub()
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: arts,
		StageCheckRepo: newFakeStageCheckRepo(),
		ExternalURL:    "https://app.fishhawk.example.com",
	})
	wireEpisodePublisher(s, gh, rr, arts)
	// CategoryAcceptanceSkippedOutOfScope is the FIRST audit read
	// auditcomplete.ComputeResult performs, so the recompute cannot reach the
	// publish without hitting it.
	failing := newAuditReadFailingFake(au, CategoryAcceptanceSkippedOutOfScope)
	s.cfg.AuditRepo = failing
	failing.arm()

	res, ok := s.recomputeAndForcePublishAuditComplete(context.Background(), r.ID)
	if failing.failedReads() == 0 {
		t.Fatal("the injected audit read never failed; this test cannot discriminate")
	}
	if ok {
		t.Fatalf("a compute error must report not-computed; got ok=true res=%+v", res)
	}
	if got := len(gh.calls()); got != 0 {
		t.Errorf("a failed recompute published %d check runs, want 0", got)
	}
}

// All reports through the second verdict represent already admitted rows on
// the branch in pullRequestArtifactBody. The artifact itself stays at H.
const (
	reportH  = "1a00000000000000000000000000000000000001"
	reportS1 = "5100000000000000000000000000000000000051"
	reportF  = "f100000000000000000000000000000000000f01"
	reportS2 = "5200000000000000000000000000000000000052"
)

func seedReportedFixup(t *testing.T, au *auditCompleteAuditFake, runID, impl, acc uuid.UUID) {
	t.Helper()
	add := func(stage *uuid.UUID, category, fields string) {
		au.appendChained(t, runID, stage, category, json.RawMessage(`{"stage_id":"`+stage.String()+`",`+fields+`}`))
	}
	episode := func(head string) {
		add(&acc, CategoryAcceptanceDispatched, `"head_sha":"`+head+`"`)
		add(&acc, CategoryAcceptanceOutcomeRecorded, `"verdict":"passed","head_sha":"`+head+`"`)
	}
	add(&impl, "pull_request_opened", `"branch":"feat","pr_number":1,"head_sha":"`+reportH+`"`)
	episode(reportH)
	add(&acc, CategoryAcceptanceScenariosPushed, `"branch":"feat","base_sha":"`+reportH+`","head_sha":"`+reportS1+`"`)
	add(&impl, "fixup_pushed", `"branch":"feat","base_sha":"`+reportS1+`","head_sha":"`+reportF+`"`)
	add(&acc, CategoryAcceptanceReopened, `"head_sha":"`+reportF+`"`)
	episode(reportF)
}

func TestListStageChecks_UnchangedCorpusTargetsFixupHead(t *testing.T) {
	ctx := context.Background()
	rr, au, arts := newOrchestratorRepo(), newAuditCompleteAuditFake(), newFakeArtifactRepo()
	r := seedPublishableRun(t, rr, au, arts, reportH)
	url := "https://github.com/x/y/pull/1"
	r.PullRequestURL = &url
	impl, review := rr.stagesByRunID[r.ID][1], rr.stagesByRunID[r.ID][2]
	acc := rr.seedStage(r.ID, 3, run.StageStateSucceeded)
	acc.Type = run.StageTypeAcceptance
	au.appendTrace(t, r.ID, acc.ID, "raw")
	au.appendTrace(t, r.ID, acc.ID, "redacted")
	seedReportedFixup(t, au, r.ID, impl.ID, acc.ID)
	sf := newSigningFake()
	priv, _ := sf.issue(t, r.ID)
	g := newRHForge()
	g.prRef, g.prHead = "feat", reportF
	const external = "https://app.fishhawk.example.com"
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: arts,
		SigningRepo: sf, StageCheckRepo: newStageCheckRepoFake(), GitHub: g.client(t), ExternalURL: external,
	})
	var gh *publisherFakeGitHub
	var resolved []string
	wire := func() {
		gh, resolved = newPublisherFakeGitHub(), nil
		s.auditCheckPublisher = auditcheckpublisher.New(auditcheckpublisher.Deps{
			GitHub: gh, Runs: rr, Artifacts: arts, Audit: au, ExternalURL: external,
			OnRecovered: func(_ context.Context, _ uuid.UUID, sha string, _ int) { resolved = append(resolved, sha) },
		})
	}
	checkPost := func(t *testing.T, phase string, index int, want string) {
		t.Helper()
		calls := gh.calls()
		if len(calls) != index+1 {
			t.Errorf("%s: %d posts, want %d", phase, len(calls), index+1)
			return
		}
		p := calls[index].params
		if p.HeadSHA != want || p.Name != AuditCompleteCheckName || p.DetailsURL != external+"/runs/"+r.ID.String() || p.Conclusion != githubclient.CheckRunConclusionSuccess {
			t.Errorf("%s: posted %s at %s (%s, %s), want success at %s with run URL", phase, p.Name, p.HeadSHA, p.Conclusion, p.DetailsURL, want)
		}
	}
	get := func(t *testing.T, phase, want string, posts int) {
		t.Helper()
		n := len(resolved)
		row := auditCompleteRow(t, s, review.ID)
		if row.State != string(stagecheck.StatePass) {
			t.Errorf("%s: state = %s, missing %+v", phase, row.State, row.Missing)
		}
		if len(resolved) != n+1 || resolved[n] != want || len(gh.calls()) != posts {
			t.Errorf("%s: GET resolved %v, total posts %d, want %s and %d", phase, resolved[n:], len(gh.calls()), want, posts)
		}
	}
	serverHead := func(t *testing.T, want string) {
		t.Helper()
		if head, ok, err := s.latestRunHeadSHA(ctx, r.ID); err != nil || !ok || head != want {
			t.Errorf("latestRunHeadSHA = (%s, %v, %v), want (%s, true, nil)", head, ok, err, want)
		}
	}
	ship := func(body string) {
		t.Helper()
		if w := shipPRRequest(t, s, r.ID, acc.ID, priv, []byte(body), ""); w.Code != http.StatusOK {
			t.Fatalf("signed report status %d: %s", w.Code, w.Body.String())
		}
	}
	rows := func(cat string, count int) []*audit.Entry {
		t.Helper()
		es := listEpisodeEntries(t, au, r.ID, cat)
		if len(es) != count {
			t.Fatalf("%s rows = %d, want %d", cat, len(es), count)
		}
		return es
	}
	payload := func(e *audit.Entry) map[string]any {
		t.Helper()
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	wire()
	s.republishAuditCheckOnAcceptanceVerdict(ctx, r.ID)
	checkPost(t, "forced verdict", 0, reportF)
	ship(`{"outcome":"acceptance_scenarios_not_pushed","persist_outcome":"persist_skipped","reason":"unchanged","push_attempted":false,"branch":"feat"}`)
	scenario := rows(CategoryAcceptanceScenariosPushed, 1)[0]
	fix := rows("fixup_pushed", 1)[0]
	dispatch := rows(CategoryAcceptanceDispatched, 2)[1]
	verdict := rows(CategoryAcceptanceOutcomeRecorded, 2)[1]
	skip := rows(CategoryAcceptanceScenariosNotPushed, 1)[0]
	if scenario.StageID == nil || *scenario.StageID != acc.ID || fix.StageID == nil || *fix.StageID != impl.ID ||
		dispatch.StageID == nil || *dispatch.StageID != acc.ID || verdict.StageID == nil || *verdict.StageID != acc.ID ||
		scenario.Sequence >= fix.Sequence || fix.Sequence >= dispatch.Sequence ||
		dispatch.Sequence >= verdict.Sequence || verdict.Sequence >= skip.Sequence ||
		payload(scenario)["head_sha"] != reportS1 || payload(fix)["head_sha"] != reportF || payload(verdict)["head_sha"] != reportF {
		t.Fatal("want S1 < F < dispatch #2 < verdict F < skip")
	}
	p := payload(skip)
	if _, hasHead := p["head_sha"]; hasHead || skip.StageID == nil || *skip.StageID != acc.ID || p["attempt_sequence"] != float64(verdict.Sequence) ||
		p["persist_outcome"] != "persist_skipped" || p["reason"] != "unchanged" || p["push_attempted"] != false || p["branch"] != "feat" {
		t.Fatalf("unexpected skip: %s", skip.Payload)
	}
	get(t, "warm", reportF, 1)
	// A new run ID alone would still share the successful post at F.
	wire()
	if len(gh.calls()) != 0 || len(resolved) != 0 {
		t.Fatal("publisher already used")
	}
	get(t, "cold", reportF, 1)
	checkPost(t, "cold ordinary", 0, reportF)
	get(t, "cold repeat", reportF, 1)
	serverHead(t, reportF)

	// A later admitted report exercises supersession. A normal attempt
	// does not both skip and push.
	g.set(func(g *rhForge) { g.prHead = reportS2; g.parents[reportS2] = []string{reportF} })
	pulls, commits := g.count("pull"), g.count("commit")
	push := `{"outcome":"acceptance_scenarios_pushed","branch":"feat","base_sha":"` + reportF + `","head_sha":"` + reportS2 + `","scenario_ids":["scenario:issue-101/crit-a"]}`
	ship(push)
	if g.count("pull") <= pulls || g.count("commit") <= commits {
		t.Fatalf("missing PR or commit verification: %v", g.allCalls())
	}
	s2 := rows(CategoryAcceptanceScenariosPushed, 2)[1]
	if s2.StageID == nil || *s2.StageID != acc.ID || s2.Sequence <= skip.Sequence || payload(s2)["head_sha"] != reportS2 || payload(s2)["base_sha"] != reportF {
		t.Fatalf("unexpected S2: %+v", s2)
	}
	ship(push)
	if replay := rows(CategoryAcceptanceScenariosPushed, 2)[1]; replay.Sequence != s2.Sequence {
		t.Error("replay replaced S2")
	}
	if len(gh.calls()) != 1 || len(resolved) != 2 {
		t.Errorf("unexpected publish before S2 GET")
	}
	get(t, "S2", reportS2, 2)
	checkPost(t, "S2 ordinary", 1, reportS2)
	get(t, "S2 repeat", reportS2, 2)
	serverHead(t, reportS2)
	if payload(rows(CategoryAcceptanceOutcomeRecorded, 2)[1])["head_sha"] != reportF {
		t.Error("verdict moved off F")
	}
	rows(CategoryAcceptanceReopened, 1)

	t.Run("late PR report with forge still at S2", func(t *testing.T) {
		const late = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		au.appendChained(t, r.ID, &impl.ID, "pull_request_opened", json.RawMessage(`{"branch":"feat","head_sha":"`+late+`"}`))
		serverHead(t, late)
		get(t, "late PR", late, 3)
		checkPost(t, "late PR ordinary", 2, late)
		ledger, complete := s.buildReportedHeadLedger(ctx, r, "")
		if _, ok := ledger[reportS2]; !complete || !ok {
			t.Errorf("S2 lost from ledger: %v", ledger)
		}
	})
}
