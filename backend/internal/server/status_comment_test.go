package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// statusCommentRunRepo provides GetRun + ListStagesForRun for status-comment tests.
// All other methods are stubs that return errors or no-ops.
type statusCommentRunRepo struct {
	stored *run.Run
	stages []*run.Stage
	getErr error
}

func (r *statusCommentRunRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	if r.stored == nil || r.stored.ID != id {
		return nil, run.ErrNotFound
	}
	return r.stored, nil
}

func (r *statusCommentRunRepo) ListStagesForRun(_ context.Context, _ uuid.UUID) ([]*run.Stage, error) {
	return r.stages, nil
}

func (r *statusCommentRunRepo) CreateRun(context.Context, run.CreateRunParams) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}
func (r *statusCommentRunRepo) ListRuns(context.Context, run.ListRunsFilter) ([]*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) TransitionRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) RetryRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) SetRunPullRequestURL(context.Context, uuid.UUID, string) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) CreateStage(context.Context, run.CreateStageParams) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) GetStage(context.Context, uuid.UUID) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *statusCommentRunRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}
func (r *statusCommentRunRepo) TransitionStage(context.Context, uuid.UUID, run.StageState, *run.StageCompletion) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *statusCommentRunRepo) RetryStage(context.Context, uuid.UUID, run.StageState) (*run.Stage, error) {
	return nil, errors.New("not used")
}

// scAuditFake is a minimal audit.Repository fake for status-comment tests.
// Embeds BaseFake and overrides only the methods the handlers exercise.
type scAuditFake struct {
	audit.BaseFake
	allEntries     []*audit.Entry
	statusEntries  []*audit.Entry
	appendedParams []audit.ChainAppendParams
	appendErr      error
}

func (a *scAuditFake) ListForRun(_ context.Context, _ uuid.UUID) ([]*audit.Entry, error) {
	return a.allEntries, nil
}

func (a *scAuditFake) ListForRunByCategory(_ context.Context, _ uuid.UUID, _ string) ([]*audit.Entry, error) {
	return a.statusEntries, nil
}

func (a *scAuditFake) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if a.appendErr != nil {
		return nil, a.appendErr
	}
	a.appendedParams = append(a.appendedParams, p)
	return &audit.Entry{
		ID:       uuid.New(),
		Sequence: int64(len(a.appendedParams)),
		RunID:    &p.RunID,
		Category: p.Category,
		Payload:  p.Payload,
	}, nil
}

// writeRunsBearer / readRunsBearer are the plaintexts the status-comment and
// stage-progress tests present through the real bearerAuth middleware
// (#4483). The write bearer is the operator-default shape (write:runs); the
// read bearer carries read:runs only, disjoint from write:runs BY
// CONSTRUCTION, with a github: subject so no run-bound arm can intervene.
// bearerAuth sets TokenID from the token row, so requireWriteScope's
// cookie-session bypass cannot admit either.
const (
	writeRunsBearer = "fhk_write_scope_write_runs"
	readRunsBearer  = "fhk_write_scope_read_runs"
)

// writeScopeTokenRepo authenticates the two bearers above.
type writeScopeTokenRepo struct {
	apitoken.Repository
}

func (writeScopeTokenRepo) Authenticate(_ context.Context, plaintext string) (*apitoken.Token, error) {
	switch plaintext {
	case writeRunsBearer:
		return &apitoken.Token{ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:runs"}, PlainText: plaintext}, nil
	case readRunsBearer:
		return &apitoken.Token{ID: uuid.New(), Subject: "github:reader", Scopes: []string{"read:runs"}, PlainText: plaintext}, nil
	}
	return nil, apitoken.ErrNotFound
}

func newSCServer(t *testing.T, stored *run.Run, stages []*run.Stage, af *scAuditFake) *Server {
	t.Helper()
	repo := &statusCommentRunRepo{stored: stored, stages: stages}
	return New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    af,
		APITokenRepo: writeScopeTokenRepo{},
		ExternalURL:  "http://localhost:8080",
	})
}

// postSC drives POST /v0/runs/{id}/status-comment through the registered mux
// (bearerAuth, requireRunAccount, then the handler). An empty bearer sends no
// Authorization header — the anonymous shape.
func postSC(s *Server, runID uuid.UUID, body, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/v0/runs/%s/status-comment", runID), strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// --- GET tests ---

func TestGetStatusComment_HappyPath_NoExistingComment(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{
		ID:           runID,
		Repo:         "x/y",
		WorkflowID:   "feature",
		State:        run.StatePending,
		IssueContext: &run.IssueContext{Number: 42, Title: "t", Body: "b", URL: "https://github.com/x/y/issues/42"},
	}
	s := newSCServer(t, runRow, nil, &scAuditFake{})

	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/runs/%s/status-comment", runID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp statusCommentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.GithubCommentID != 0 {
		t.Errorf("github_comment_id = %d, want 0 (no prior entry)", resp.GithubCommentID)
	}
	if resp.IssueNumber != 42 {
		t.Errorf("issue_number = %d, want 42", resp.IssueNumber)
	}
	if resp.Repo != "x/y" {
		t.Errorf("repo = %q, want x/y", resp.Repo)
	}
	if !strings.Contains(resp.Body, "Fishhawk run") {
		t.Errorf("body should contain rendered status header; got: %s", resp.Body)
	}
}

// Read the same run through all three surfaces. Keep UUIDs out of prose
// and use valid JSON so the audit feed's lineage projection preserves it.
func TestGetStatusComment_ConcernPrivacy(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	row := &run.Run{ID: runID, Repo: "x/y", WorkflowID: "feature", State: run.StateRunning, IssueContext: &run.IssueContext{Number: 42}}
	stages := []*run.Stage{{ID: stageID, RunID: runID, Type: run.StageTypeImplement, State: run.StageStateRunning}}
	const note = "PRIVATE_long_note\n" + gateViewLongNote + " PRIVATE_tail"
	cr := newFakeConcernRepo()
	open := seedGateConcern(t, cr, runID, stageID, concern.StageKindImplement, "m0", 2, "high", "PRIVATE_category", note, "")
	rows := []struct {
		category string
		payload  map[string]any
	}{
		{"plan_reviewed", map[string]any{"reviewer_model": "m-plan", "verdict": "approve", "free_form": "PRIVATE_plan"}},
		{"implement_reviewed", map[string]any{"reviewer_model": "m0", "persona": "security", "verdict": "reject", "free_form": "PRIVATE_implement",
			"concerns": []any{map[string]any{"severity": "high", "category": "PRIVATE_category", "note": note, "new_evidence": "PRIVATE_evidence"}}}},
		{"concern_waived", map[string]any{"severity": "high", "category": "PRIVATE_waiver_category", "reason": "PRIVATE_waiver"}},
		{"concern_deferred", map[string]any{"severity": "medium", "issue_number": float64(42), "reason": "PRIVATE_deferral", "issue_title": "PRIVATE_title"}},
		{"concern_resolved_with_evidence", map[string]any{"severity": "low", "concern_id": "1a2b3c4d-0000-4000-8000-000000000001", "evidence": "PRIVATE_operator_evidence"}},
	}
	af := &scAuditFake{}
	for i, r := range rows {
		payload, err := json.Marshal(r.payload)
		if err != nil {
			t.Fatal(err)
		}
		af.allEntries = append(af.allEntries, &audit.Entry{ID: uuid.New(), RunID: &runID, Sequence: int64(i + 1), Category: r.category, Payload: payload})
	}
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: &statusCommentRunRepo{stored: row, stages: stages}, AuditRepo: af,
		APITokenRepo: writeScopeTokenRepo{}, ConcernRepo: cr, ExternalURL: "https://app.example",
	})
	get := func(endpoint string, dst any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String()+"/"+endpoint, nil)
		req.Header.Set("Authorization", "Bearer "+readRunsBearer)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		t.Logf("GET %s %d\n%s", req.URL.Path, w.Code, w.Body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned %d", endpoint, w.Code)
		}
		if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
			t.Fatal(err)
		}
	}
	var status statusCommentResponse
	get("status-comment", &status)
	for _, line := range []string{"Concern waived (high)", "Concern deferred to #42 (medium)", "Concern 1a2b3c4d resolved with operator evidence (low)"} {
		if strings.Count(status.Body, "- "+line+" · ") != 1 {
			t.Errorf("missing activity %q:\n%s", line, status.Body)
		}
	}
	if strings.Contains(status.Body, "PRIVATE") {
		t.Errorf("public status leaked private text:\n%s", status.Body)
	}

	var feed struct{ Items []auditEntryResponse }
	get("audit", &feed)
	if len(feed.Items) != len(rows) {
		t.Fatalf("got %d audit rows, want %d", len(feed.Items), len(rows))
	}
	for i, item := range feed.Items {
		var got map[string]any
		if err := json.Unmarshal(item.Payload, &got); err != nil {
			t.Fatal(err)
		}
		if item.Category != rows[i].category || !reflect.DeepEqual(got, rows[i].payload) {
			t.Errorf("audit row %d changed: %s %s", i, item.Category, item.Payload)
		}
	}
	w := getGateView(t, s, runID, "")
	t.Logf("GET /v0/runs/%s/gate-view %d\n%s", runID, w.Code, w.Body)
	gate := decodeGateView(t, w)
	if len(gate.Open) != 1 || gate.Open[0].ID != open.ID || gate.Open[0].Note != note {
		t.Errorf("gate-view lost the full original note: %+v", gate.Open)
	}
}

func TestGetStatusComment_ReturnsStoredCommentID(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{
		ID:           runID,
		Repo:         "x/y",
		WorkflowID:   "feature",
		State:        run.StateRunning,
		IssueContext: &run.IssueContext{Number: 7},
	}
	payload, _ := json.Marshal(map[string]any{
		"kind": "status_update", "issue_number": 7, "repo": "x/y", "github_comment_id": int64(99),
	})
	af := &scAuditFake{
		statusEntries: []*audit.Entry{
			{ID: uuid.New(), Sequence: 1, Payload: payload, Category: issuecomment.CategoryStatusCommentPosted},
		},
	}
	s := newSCServer(t, runRow, nil, af)

	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/runs/%s/status-comment", runID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp statusCommentResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.GithubCommentID != 99 {
		t.Errorf("github_comment_id = %d, want 99", resp.GithubCommentID)
	}
}

func TestGetStatusComment_NotFound(t *testing.T) {
	s := newSCServer(t, nil, nil, &scAuditFake{})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/runs/%s/status-comment", uuid.New()), nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestGetStatusComment_NilRunRepo(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &scAuditFake{}})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/runs/%s/status-comment", uuid.New()), nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestGetStatusComment_NilAuditRepo(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{ID: runID, Repo: "x/y", WorkflowID: "f", State: run.StatePending}
	repo := &statusCommentRunRepo{stored: runRow}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/runs/%s/status-comment", runID), nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// --- POST tests ---

func TestPostStatusComment_HappyPath(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{
		ID:           runID,
		Repo:         "x/y",
		WorkflowID:   "feature",
		State:        run.StatePending,
		IssueContext: &run.IssueContext{Number: 42},
	}
	af := &scAuditFake{}
	s := newSCServer(t, runRow, nil, af)

	w := postSC(s, runID, `{"github_comment_id": 12345}`, writeRunsBearer)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	if len(af.appendedParams) != 1 {
		t.Fatalf("expected 1 audit append; got %d", len(af.appendedParams))
	}
	p := af.appendedParams[0]
	if p.Category != issuecomment.CategoryStatusCommentPosted {
		t.Errorf("category = %q, want %q", p.Category, issuecomment.CategoryStatusCommentPosted)
	}
	var pl map[string]any
	if err := json.Unmarshal(p.Payload, &pl); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	// json.Unmarshal decodes integers as float64
	if pl["github_comment_id"].(float64) != 12345 {
		t.Errorf("payload github_comment_id = %v, want 12345", pl["github_comment_id"])
	}
	if pl["repo"].(string) != "x/y" {
		t.Errorf("payload repo = %v, want x/y", pl["repo"])
	}
}

func TestPostStatusComment_SubsequentGETReadsBackPostedID(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{
		ID:           runID,
		Repo:         "x/y",
		WorkflowID:   "feature",
		State:        run.StatePending,
		IssueContext: &run.IssueContext{Number: 5},
	}
	af := &scAuditFake{}
	s := newSCServer(t, runRow, nil, af)

	// POST the comment id.
	w1 := postSC(s, runID, `{"github_comment_id": 777}`, writeRunsBearer)
	if w1.Code != http.StatusCreated {
		t.Fatalf("POST status = %d", w1.Code)
	}

	// Simulate subsequent GET by seeding the appended entry into statusEntries.
	payload, _ := json.Marshal(map[string]any{
		"kind": "status_update", "issue_number": 5, "repo": "x/y", "github_comment_id": int64(777),
	})
	af.statusEntries = []*audit.Entry{
		{ID: uuid.New(), Sequence: 1, Payload: payload, Category: issuecomment.CategoryStatusCommentPosted},
	}

	w2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(w2, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/runs/%s/status-comment", runID), nil))
	if w2.Code != http.StatusOK {
		t.Fatalf("GET status = %d:\n%s", w2.Code, w2.Body.String())
	}
	var resp statusCommentResponse
	_ = json.Unmarshal(w2.Body.Bytes(), &resp)
	if resp.GithubCommentID != 777 {
		t.Errorf("github_comment_id = %d, want 777", resp.GithubCommentID)
	}
}

func TestPostStatusComment_NotFound(t *testing.T) {
	s := newSCServer(t, nil, nil, &scAuditFake{})
	w := postSC(s, uuid.New(), `{"github_comment_id": 1}`, writeRunsBearer)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestPostStatusComment_InvalidCommentID(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{ID: runID, Repo: "x/y", WorkflowID: "f", State: run.StatePending}
	s := newSCServer(t, runRow, nil, &scAuditFake{})

	w := postSC(s, runID, `{"github_comment_id": 0}`, writeRunsBearer)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if !strings.Contains(w.Body.String(), "github_comment_id") {
		t.Errorf("body should mention github_comment_id: %s", w.Body.String())
	}
}

func TestPostStatusComment_BadJSON(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{ID: runID, Repo: "x/y", WorkflowID: "f", State: run.StatePending}
	s := newSCServer(t, runRow, nil, &scAuditFake{})

	w := postSC(s, runID, "not json", writeRunsBearer)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestPostStatusComment_AuditAppendFails(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{ID: runID, Repo: "x/y", WorkflowID: "f", State: run.StatePending}
	af := &scAuditFake{appendErr: errors.New("db down")}
	s := newSCServer(t, runRow, nil, af)

	w := postSC(s, runID, `{"github_comment_id": 1}`, writeRunsBearer)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

func TestPostStatusComment_NilRunRepo(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &scAuditFake{}, APITokenRepo: writeScopeTokenRepo{}})
	w := postSC(s, uuid.New(), `{"github_comment_id": 1}`, writeRunsBearer)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestPostStatusComment_NilAuditRepo(t *testing.T) {
	runID := uuid.New()
	runRow := &run.Run{ID: runID, Repo: "x/y", WorkflowID: "f", State: run.StatePending}
	repo := &statusCommentRunRepo{stored: runRow}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, APITokenRepo: writeScopeTokenRepo{}})
	w := postSC(s, runID, `{"github_comment_id": 1}`, writeRunsBearer)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// TestPostStatusComment_ReadOnlyToken_Refused pins the write:runs rung on the
// status-comment POST (#4483). The control's effect is a COMMITTED hash-chain
// row (status_comment_posted), so every arm reads the audit fake's append
// count, not just the status code: with the rung deleted, the read-only and
// anonymous arms reach AppendChained and return 201 with one append.
func TestPostStatusComment_ReadOnlyToken_Refused(t *testing.T) {
	cases := []struct {
		name        string
		bearer      string
		wantStatus  int
		wantCode    string
		wantAppends int
	}{
		{name: "read_only_token", bearer: readRunsBearer, wantStatus: http.StatusForbidden, wantCode: "insufficient_scope", wantAppends: 0},
		{name: "anonymous", bearer: "", wantStatus: http.StatusUnauthorized, wantCode: "authentication_required", wantAppends: 0},
		{name: "write_runs_token", bearer: writeRunsBearer, wantStatus: http.StatusCreated, wantAppends: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			runRow := &run.Run{
				ID: runID, Repo: "x/y", WorkflowID: "feature", State: run.StatePending,
				IssueContext: &run.IssueContext{Number: 42},
			}
			af := &scAuditFake{}
			s := newSCServer(t, runRow, nil, af)

			w := postSC(s, runID, `{"github_comment_id": 12345}`, tc.bearer)
			// Committed state first, so a missing rung reports BOTH the
			// unwanted row and the wrong status.
			if got := len(af.appendedParams); got != tc.wantAppends {
				t.Errorf("status_comment_posted appends = %d, want %d", got, tc.wantAppends)
			}
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantCode != "" {
				var env struct {
					Error struct {
						Code    string         `json:"code"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
					t.Fatalf("decode error envelope: %v (%s)", err, w.Body.String())
				}
				if env.Error.Code != tc.wantCode {
					t.Errorf("error code = %q, want %q", env.Error.Code, tc.wantCode)
				}
				if tc.wantCode == "insufficient_scope" && env.Error.Details["required_scope"] != "write:runs" {
					t.Errorf("required_scope = %v, want write:runs", env.Error.Details["required_scope"])
				}
			}
		})
	}
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*statusCommentRunRepo) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}
