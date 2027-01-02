package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// recoverRepo extends orchestratorRepo with working CreateRun /
// CreateStage / GetRunByIdempotencyKey so the recovery handler can
// mint its child run against the in-memory store the rest of the
// test (stage reads, prompt render) then consults.
type recoverRepo struct {
	*orchestratorRepo
	createRunErr   error
	createStageErr error
	keyLookups     int
	repeatKeyHit   *run.Run // optional different result on a second lookup
	// Error-injection hooks for the in-place decomposition-child recover
	// branch's post-eligibility failure mappings (#1081 fix-up):
	listStagesErr error // ListStagesForRun fails → handler 500 "list stages failed"
	retryRunErr   error // RedriveChild's RetryRun fails → handler default 500 "re-drive child failed"
	// failGetRunRunning, when set, makes GetRun fail for that id once the
	// run is in StateRunning — i.e. only the FINAL post-redrive re-fetch,
	// since the child is failed on every earlier GetRun. Exercises the
	// "get re-opened child failed" 500 mapping.
	failGetRunRunning uuid.UUID
}

func newRecoverRepo() *recoverRepo {
	return &recoverRepo{orchestratorRepo: newOrchestratorRepo()}
}

func (r *recoverRepo) beginMint(_ context.Context, runs run.Repository, amendments scopeamendment.Repository) (mintTx, error) {
	return &fakeMintTx{Repository: runs, scopeWriter: amendments, undo: func(id uuid.UUID) {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.runs, id)
		for _, st := range r.stagesByRunID[id] {
			delete(r.stagesByID, st.ID)
		}
		delete(r.stagesByRunID, id)
	}}, nil
}

func (r *recoverRepo) ListStagesForRun(ctx context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if r.listStagesErr != nil {
		return nil, r.listStagesErr
	}
	return r.orchestratorRepo.ListStagesForRun(ctx, runID)
}

func (r *recoverRepo) RetryRun(ctx context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	if r.retryRunErr != nil {
		return nil, r.retryRunErr
	}
	return r.orchestratorRepo.RetryRun(ctx, id, to)
}

func (r *recoverRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	rr, err := r.orchestratorRepo.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.failGetRunRunning != uuid.Nil && id == r.failGetRunRunning && rr.State == run.StateRunning {
		return nil, errors.New("get run boom")
	}
	return rr, nil
}

func (r *recoverRepo) CreateRun(_ context.Context, p run.CreateRunParams) (*run.Run, error) {
	if r.createRunErr != nil {
		return nil, r.createRunErr
	}
	now := time.Now().UTC()
	runnerKind := p.RunnerKind
	if runnerKind == "" {
		runnerKind = run.RunnerKindGitHubActions
	}
	rr := &run.Run{
		ID:                     uuid.New(),
		Repo:                   p.Repo,
		WorkflowID:             p.WorkflowID,
		WorkflowSHA:            p.WorkflowSHA,
		TriggerSource:          p.TriggerSource,
		TriggerRef:             p.TriggerRef,
		InstallationID:         p.InstallationID,
		IdempotencyKey:         p.IdempotencyKey,
		ParentRunID:            p.ParentRunID,
		RequiredChecksSnapshot: p.RequiredChecksSnapshot,
		WorkflowSpec:           p.WorkflowSpec,
		RetryAttempt:           p.RetryAttempt,
		MaxRetriesSnapshot:     p.MaxRetriesSnapshot,
		RunnerKind:             runnerKind,
		IssueContext:           p.IssueContext,
		// Carry the minted working_dir through (E48.100 / #2547) so the
		// recovery-inheritance assertion can witness it.
		WorkingDir: p.WorkingDir,
		State:      run.StatePending,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	r.mu.Lock()
	r.runs[rr.ID] = rr
	r.mu.Unlock()
	return rr, nil
}

func (r *recoverRepo) CreateStage(_ context.Context, p run.CreateStageParams) (*run.Stage, error) {
	if r.createStageErr != nil {
		return nil, r.createStageErr
	}
	now := time.Now().UTC()
	st := &run.Stage{
		ID:               uuid.New(),
		RunID:            p.RunID,
		Sequence:         p.Sequence,
		Type:             p.Type,
		ExecutorKind:     p.ExecutorKind,
		ExecutorRef:      p.ExecutorRef,
		State:            run.StageStatePending,
		GateSLA:          p.GateSLA,
		RequiresApproval: p.RequiresApproval,
		Gate:             p.Gate,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	r.mu.Lock()
	r.stagesByID[st.ID] = st
	r.stagesByRunID[p.RunID] = append(r.stagesByRunID[p.RunID], st)
	r.mu.Unlock()
	return st, nil
}

func (r *recoverRepo) GetRunByIdempotencyKey(_ context.Context, repo, key string) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keyLookups++
	if r.keyLookups > 1 && r.repeatKeyHit != nil {
		return r.repeatKeyHit, nil
	}
	for _, rr := range r.runs {
		if rr.Repo == repo && rr.IdempotencyKey != nil && *rr.IdempotencyKey == key {
			return rr, nil
		}
	}
	return nil, run.ErrNotFound
}

// recoverAuditRepo serves pre-seeded entries via feedbackAuditRepo's
// ListForRunByCategory and additionally records AppendChained and
// AppendGlobalChained calls so tests can assert the plan_reused_from
// provenance entry and the budget-gate audit entries.
type recoverAuditRepo struct {
	feedbackAuditRepo
	appended       []audit.ChainAppendParams
	globalAppended []audit.GlobalChainAppendParams
}

func (a *recoverAuditRepo) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	a.appended = append(a.appended, p)
	rid := p.RunID
	return &audit.Entry{ID: uuid.New(), RunID: &rid, Category: p.Category, Payload: p.Payload}, nil
}

func (a *recoverAuditRepo) AppendGlobalChained(_ context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	a.globalAppended = append(a.globalAppended, p)
	return &audit.Entry{ID: uuid.New(), Category: p.Category, Payload: p.Payload}, nil
}

func (a *recoverAuditRepo) countGlobal(category string) int {
	n := 0
	for _, p := range a.globalAppended {
		if p.Category == category {
			n++
		}
	}
	return n
}

// budgetRecoverRepo adds the SumWorkflowCostInRange capability
// (webhook.CostSummer) to recoverRepo so the recovery handler's
// blocking-budget admission gate has a cost source to evaluate.
type budgetRecoverRepo struct {
	*recoverRepo
	spent float64
}

func (r *budgetRecoverRepo) SumWorkflowCostInRange(_ context.Context, _, _ string, _, _ time.Time) (float64, error) {
	return r.spent, nil
}

// recoverBudgetSpecYAML mirrors gatedSpecYAML's plan+implement shape
// with one weekly blocking budget (limit $50) so recovery tests can
// drive the admission gate.
const recoverBudgetSpecYAML = `version: "0.4"
workflows:
  feature_change:
    budgets:
      - period: weekly
        limit_usd: 50
        enforcement: blocking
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
        produces:
          - artifact: pull_request
`

// planOnlySpecYAML defines a workflow with no non-plan stages, so a
// recovery against it has nothing to re-create.
const planOnlySpecYAML = `version: "0.3"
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
`

// seedRecoverableParent seeds a parent run with a cached workflow
// spec, a succeeded plan stage, and an implement stage failed with
// the given category. Returns the parent run plus its two stages.
func seedRecoverableParent(rr *recoverRepo, implementState run.StageState, cat *run.FailureCategory) (*run.Run, *run.Stage, *run.Stage) {
	parent := rr.seedRun()
	parent.WorkflowID = "feature_change"
	parent.WorkflowSpec = []byte(gatedSpecYAML)
	planStage := rr.seedStage(parent.ID, 0, run.StageStateSucceeded)
	implStage := rr.seedStage(parent.ID, 1, implementState)
	implStage.Type = run.StageTypeImplement
	implStage.FailureCategory = cat
	return parent, planStage, implStage
}

func failureCat(c run.FailureCategory) *run.FailureCategory { return &c }

func postRecover(t *testing.T, s *Server, pathRunID string, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+pathRunID+"/recover", strings.NewReader(body))
	req.SetPathValue("run_id", pathRunID)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req = withAuth(req)
	w := httptest.NewRecorder()
	s.handleRecoverRun(w, req)
	return w
}

func newRecoverServer(t *testing.T) (*Server, *recoverRepo, *fakeScopeAmendmentRepo, *recoverAuditRepo) {
	t.Helper()
	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	au := &recoverAuditRepo{}
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
	})
	return s, rr, sa, au
}

func assertFlatRollback(t *testing.T, rr *recoverRepo, parent *run.Run, sa *fakeScopeAmendmentRepo, au *recoverAuditRepo, parentRows int) {
	t.Helper()
	assertNoRunMinted(t, rr)
	if rr.runs[parent.ID] != parent || len(rr.stagesByRunID) != 1 || len(rr.stagesByRunID[parent.ID]) != 2 || len(rr.stagesByID) != 2 || len(sa.rows) != parentRows || len(sa.order) != parentRows || len(au.appended) != 0 {
		t.Fatalf("rollback changed parent storage: runs=%v stages=%v scope=%v audits=%v", rr.runs, rr.stagesByRunID, sa.rows, au.appended)
	}
}

func TestRecoverRun_FlatWriteErrors(t *testing.T) {
	for _, name := range []string{"insert", "missing-implement"} {
		t.Run(name, func(t *testing.T) {
			s, rr, sa, au := newRecoverServer(t)
			parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
			want := "create recovery run failed"
			if name == "insert" {
				rr.createRunErr = errMintProbe
			} else {
				parent.WorkflowSpec = []byte(strings.Replace(outsideReviewSpec, "outside_review", "feature_change", 1))
				want = "recovery run has no implement stage to attach the scope amendment to"
			}
			req := httptest.NewRequest("POST", "/v0/runs/"+parent.ID.String()+"/recover", strings.NewReader(`{"add_scope_files":[{"path":"extra.go"}]}`))
			req.SetPathValue("run_id", parent.ID.String())
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyRequestID, "flat-error"))
			w := httptest.NewRecorder()
			s.handleRecoverRun(w, withAuth(req))
			e := decodeEnvelope(t, w)
			if w.Code != 500 || e.Code != "internal_error" || e.Message != want || e.ErrorRef != "flat-error" || strings.Contains(w.Body.String(), errMintProbe.Error()) {
				t.Fatalf("status=%d: %s", w.Code, w.Body)
			}
			assertFlatRollback(t, rr, parent, sa, au, 0)
		})
	}
}

func TestRecoverRun_HappyPath(t *testing.T) {
	s, rr, sa, au := newRecoverServer(t)
	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	parent.RetryAttempt = 1

	w := postRecover(t, s, parent.ID.String(),
		`{"add_scope_files":[{"path":"docs/extra.md"},{"path":"backend/new_file.go","operation":"create"}],"reason":"runner dropped the doc companion"}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ParentRunID == nil || *resp.ParentRunID != parent.ID {
		t.Errorf("ParentRunID = %v, want %s", resp.ParentRunID, parent.ID)
	}
	if resp.RetryAttempt != parent.RetryAttempt {
		t.Errorf("RetryAttempt = %d, want %d (carried UNCHANGED — recovery must not consume the on_ci_failure cap)",
			resp.RetryAttempt, parent.RetryAttempt)
	}

	// Exactly the non-plan stages were created on the child.
	childStages, err := rr.ListStagesForRun(context.Background(), resp.ID)
	if err != nil {
		t.Fatalf("list child stages: %v", err)
	}
	if len(childStages) != 1 || childStages[0].Type != run.StageTypeImplement {
		t.Fatalf("child stages = %+v, want exactly one implement stage", childStages)
	}
	childImplement := childStages[0]

	// The operator's paths landed as an APPROVED amendment row on the
	// child implement stage, operation defaulted to modify.
	amendments, err := sa.ListByRun(context.Background(), resp.ID)
	if err != nil {
		t.Fatalf("list amendments: %v", err)
	}
	if len(amendments) != 1 {
		t.Fatalf("amendments = %d, want 1", len(amendments))
	}
	a := amendments[0]
	if a.StageID != childImplement.ID {
		t.Errorf("amendment StageID = %s, want child implement %s", a.StageID, childImplement.ID)
	}
	if a.Status != scopeamendment.StatusApproved {
		t.Errorf("amendment Status = %q, want approved", a.Status)
	}
	wantPaths := []scopeamendment.PathEntry{
		{Path: "docs/extra.md", Operation: scopeamendment.OperationModify},
		{Path: "backend/new_file.go", Operation: scopeamendment.OperationCreate},
	}
	if len(a.Paths) != len(wantPaths) {
		t.Fatalf("amendment Paths = %+v, want %+v", a.Paths, wantPaths)
	}
	for i, want := range wantPaths {
		if a.Paths[i] != want {
			t.Errorf("amendment Paths[%d] = %+v, want %+v", i, a.Paths[i], want)
		}
	}

	// Exactly one plan_reused_from provenance entry on the child, and
	// no scope_amendment_* entries from the recovery path (the audit
	// emission stays with the HTTP amendment handlers).
	var reused []audit.ChainAppendParams
	for _, p := range au.appended {
		if strings.HasPrefix(p.Category, "scope_amendment") {
			t.Errorf("unexpected %s audit entry from the recovery path", p.Category)
		}
		if p.Category == CategoryPlanReusedFrom {
			reused = append(reused, p)
		}
	}
	if len(reused) != 1 {
		t.Fatalf("plan_reused_from entries = %d, want 1", len(reused))
	}
	if reused[0].RunID != resp.ID {
		t.Errorf("plan_reused_from RunID = %s, want child %s", reused[0].RunID, resp.ID)
	}
	var payload struct {
		ParentRunID           string                     `json:"parent_run_id"`
		ParentFailureCategory string                     `json:"parent_failure_category"`
		AddedPaths            []scopeamendment.PathEntry `json:"added_paths"`
		InheritedAmendments   []scopeamendment.PathEntry `json:"inherited_amendments"`
		Source                string                     `json:"source"`
	}
	if err := json.Unmarshal(reused[0].Payload, &payload); err != nil {
		t.Fatalf("decode plan_reused_from payload: %v", err)
	}
	if payload.ParentRunID != parent.ID.String() {
		t.Errorf("payload parent_run_id = %q, want %q", payload.ParentRunID, parent.ID)
	}
	if payload.ParentFailureCategory != "B" || payload.Source != "operator_recovery" {
		t.Errorf("payload category/source = %q/%q, want B/operator_recovery",
			payload.ParentFailureCategory, payload.Source)
	}
	if len(payload.AddedPaths) != 2 || payload.AddedPaths[0].Path != "docs/extra.md" {
		t.Errorf("payload added_paths = %+v, want the two operator paths", payload.AddedPaths)
	}
	// No parent amendments were seeded, so inherited_amendments is empty
	// (#1770 no-parent-amendments regression).
	if len(payload.InheritedAmendments) != 0 {
		t.Errorf("payload inherited_amendments = %+v, want empty (no parent amendments seeded)", payload.InheritedAmendments)
	}
}

// TestRecoverRun_ScopeAmendmentCreateFails_RedactsCauseJoinsInLog is the
// CONDITION-1 producer proof at the REAL recover.go call site (E67.15 / #2587,
// scope amendment 2b00f2ab). It drives handleRecoverRun with add_scope_files
// so createApprovedScopeAmendment runs, injects a DB failure into the scope-
// amendment Create (a distinctive sentinel that ONLY the post-validation branch
// can produce — ValidatePaths passes on these valid paths), and asserts the
// join in ONE record: the 500 client body carries error_ref and NOT the cause,
// and a SINGLE operator log record carries that SAME ref together with the full
// cause. This exercises recover.go:365-372 — the operator-named-amendment
// branch that routes its DB cause through internalCauseKey with a static
// message — the exact site whose leak the change closes.
func TestRecoverRun_ScopeAmendmentCreateFails_RedactsCauseJoinsInLog(t *testing.T) {
	const causeSentinel = "pgx: SQLSTATE 42P01 recover-create-branch-sentinel relation does not exist"
	const reqID = "recover-cond1-ref"

	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	sa.createErr = errors.New(causeSentinel)
	au := &recoverAuditRepo{}
	var logBuf bytes.Buffer
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		Logger:             slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})

	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	_ = parent

	// Drive the real handler with a request id in context so error_ref is minted
	// on this path (postRecover calls the handler directly, no middleware).
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+parent.ID.String()+"/recover",
		strings.NewReader(`{"add_scope_files":[{"path":"docs/extra.md"}],"reason":"drive the amendment-create branch"}`))
	req.SetPathValue("run_id", parent.ID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyRequestID, reqID))
	req = withAuth(req)
	w := httptest.NewRecorder()
	s.handleRecoverRun(w, req)
	assertFlatRollback(t, rr, parent, sa, au, 0)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	// The client body carries the ref and NOT the cause / internal channel key.
	if strings.Contains(w.Body.String(), causeSentinel) {
		t.Errorf("raw DB cause leaked into the recover 500 body: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), internalCauseKey) {
		t.Errorf("internal cause key leaked into the recover 500 body: %s", w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode body: %v (%s)", err, w.Body.String())
	}
	if env.Error.Code != "internal_error" {
		t.Errorf("code = %q, want internal_error", env.Error.Code)
	}
	if env.Error.ErrorRef != reqID {
		t.Fatalf("body error_ref = %q, want %q", env.Error.ErrorRef, reqID)
	}

	// ONE operator log record joins the SAME ref with the full cause.
	rec := soleLogRecord(t, &logBuf, "http error response")
	if rec["error_ref"] != reqID {
		t.Errorf("log error_ref = %v, want %q (must equal the body ref)", rec["error_ref"], reqID)
	}
	// The cause is the createApprovedScopeAmendment-wrapped error; the operator
	// gets the full chain including the distinctive DB sentinel.
	if cause, _ := rec["cause"].(string); !strings.Contains(cause, causeSentinel) {
		t.Errorf("log cause = %v, want it to carry the full DB cause %q joined to the ref", rec["cause"], causeSentinel)
	}
}

// assertRedactedCauseJoinsInLog is the shared three-part assertion for a
// recover.go internalCauseKey call site (RESIDUAL 3, E67.29 / #2631): the 500
// body carries error_ref but NEITHER the cause NOR the literal "__cause"
// channel key, and ONE operator log record joins that SAME ref with the full
// cause. Each caller passes its OWN sentinel, so a copy-pasted wrong key
// literal at one call site cannot be masked by another branch passing.
func assertRedactedCauseJoinsInLog(t *testing.T, w *httptest.ResponseRecorder, logBuf *bytes.Buffer, reqID, causeSentinel, wantMsg string) {
	t.Helper()
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, causeSentinel) {
		t.Errorf("raw cause leaked into the 500 body: %s", body)
	}
	if strings.Contains(body, internalCauseKey) {
		t.Errorf("internal cause key leaked into the 500 body: %s", body)
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode body: %v (%s)", err, body)
	}
	if env.Error.Code != "internal_error" {
		t.Errorf("code = %q, want internal_error", env.Error.Code)
	}
	if env.Error.ErrorRef != reqID {
		t.Fatalf("body error_ref = %q, want %q", env.Error.ErrorRef, reqID)
	}
	// Pin the branch-specific static message: the inherited fold and the
	// operator-named fold share a handler, so without this a test could pass
	// having driven the WRONG branch.
	if env.Error.Message != wantMsg {
		t.Errorf("message = %q, want %q (wrong branch produced this 500)", env.Error.Message, wantMsg)
	}
	rec := soleLogRecord(t, logBuf, "http error response")
	if rec["error_ref"] != reqID {
		t.Errorf("log error_ref = %v, want %q (must equal the body ref)", rec["error_ref"], reqID)
	}
	if cause, _ := rec["cause"].(string); !strings.Contains(cause, causeSentinel) {
		t.Errorf("log cause = %v, want it to carry the full cause %q joined to the ref", rec["cause"], causeSentinel)
	}
}

// TestRecoverRun_InheritedAmendmentCreateFails_RedactsCauseJoinsInLog covers the
// SECOND recover.go internalCauseKey branch (recover.go ~383): the INHERITED
// amendment fold, reached by seeding an APPROVED amendment on the parent's
// implement stage and sending NO add_scope_files — so amendPaths is empty and
// only inheritedPaths drives createApprovedScopeAmendment. Its own sentinel
// distinguishes it from the operator-named branch above (RESIDUAL 3, #2631).
func TestRecoverRun_InheritedAmendmentCreateFails_RedactsCauseJoinsInLog(t *testing.T) {
	const causeSentinel = "pgx: SQLSTATE 42P01 recover-INHERITED-branch-sentinel relation does not exist"
	const reqID = "recover-inherited-ref"

	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	au := &recoverAuditRepo{}
	var logBuf bytes.Buffer
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		Logger:             slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})

	parent, _, parentImpl := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	// Seed an APPROVED amendment on the PARENT's implement stage so
	// resolveInheritedApprovedAmendments returns a non-empty inherited set.
	// Seeded directly (not via Create) so the createErr hook below fires only on
	// the handler's own inherited-fold Create, not on this fixture setup.
	inherited := &scopeamendment.Amendment{
		ID:          uuid.New(),
		RunID:       parent.ID,
		StageID:     parentImpl.ID,
		Paths:       []scopeamendment.PathEntry{{Path: "docs/inherited.md", Operation: scopeamendment.OperationModify}},
		Status:      scopeamendment.StatusApproved,
		RequestedAt: time.Now().UTC(),
	}
	sa.mu.Lock()
	sa.rows[inherited.ID] = inherited
	sa.order = append(sa.order, inherited.ID)
	sa.mu.Unlock()

	// Arm the failure only AFTER the fixture is in place.
	sa.createErr = errors.New(causeSentinel)

	// NO add_scope_files: amendPaths is empty, so the operator-named branch is
	// skipped and the inherited branch is the one that fails.
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+parent.ID.String()+"/recover",
		strings.NewReader(`{"reason":"drive the inherited-amendment create branch"}`))
	req.SetPathValue("run_id", parent.ID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyRequestID, reqID))
	req = withAuth(req)
	w := httptest.NewRecorder()
	s.handleRecoverRun(w, req)
	assertFlatRollback(t, rr, parent, sa, au, 1)

	assertRedactedCauseJoinsInLog(t, w, &logBuf, reqID, causeSentinel, "could not record the inherited scope amendment")
}

// TestRecoverDecompositionChild_AmendmentCreateFails_RedactsCauseJoinsInLog
// covers the THIRD recover.go internalCauseKey branch (recover.go ~601), in
// handleRecoverDecompositionChild's in-place operator-amendment fold. Its own
// sentinel keeps it independent of the two handleRecoverRun branches
// (RESIDUAL 3, E67.29 / #2631).
func TestRecoverDecompositionChild_AmendmentCreateFails_RedactsCauseJoinsInLog(t *testing.T) {
	const causeSentinel = "pgx: SQLSTATE 42P01 recover-DECOMP-CHILD-branch-sentinel relation does not exist"
	const reqID = "recover-decomp-child-ref"

	s, rr, sa, _, art := newDecompositionRecoverServer(t)
	child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))

	// Re-point the server's logger at a buffer so the log join is readable.
	var logBuf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Arm the DB failure only after the fixture is seeded.
	sa.createErr = errors.New(causeSentinel)

	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+child.ID.String()+"/recover",
		strings.NewReader(`{"add_scope_files":[{"path":"docs/extra.md"}],"reason":"drive the decomposition-child amendment-create branch"}`))
	req.SetPathValue("run_id", child.ID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyRequestID, reqID))
	req = withAuth(req)
	w := httptest.NewRecorder()
	s.handleRecoverRun(w, req)

	assertRedactedCauseJoinsInLog(t, w, &logBuf, reqID, causeSentinel, "could not record the operator-named scope amendment")
}

// TestRecoverRun_InheritsParentWorkingDir pins the sibling mint site of
// E48.100 / #2547: an operator-recovery child executes against the same
// checkout the run it recovers is anchored to, so it inherits the parent's
// #2483 working_dir binding at mint — mirroring the runner_kind inheritance
// already in handleRecoverRun's CreateRunParams. The unbound case is the
// paired control, so the bound assertion cannot be satisfied by a constant.
// Deleting `WorkingDir: parent.WorkingDir` turns the bound case red and
// leaves the unbound case green.
func TestRecoverRun_InheritsParentWorkingDir(t *testing.T) {
	bound := t.TempDir()
	cases := []struct {
		name    string
		binding string
	}{
		{"bound_parent_child_inherits", bound},
		{"unbound_parent_child_empty", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, _, _ := newRecoverServer(t)
			parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
			// Seeded by construction, before the handler runs.
			parent.WorkingDir = tc.binding

			w := postRecover(t, s, parent.ID.String(), `{"reason":"recover after a category-B failure"}`, nil)
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
			}
			var resp runResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			child, err := rr.GetRun(context.Background(), resp.ID)
			if err != nil {
				t.Fatalf("GetRun child: %v", err)
			}
			if child.WorkingDir != tc.binding {
				t.Errorf("recovery child working_dir = %q, want %q (inherited from parent)", child.WorkingDir, tc.binding)
			}
		})
	}
}

// TestRecoverRun_InheritanceSurvivesChildParamsFrom is the no-regression pin
// for the mint site whose hand-copied inheritance list was already the most
// complete (E67.17 / #2589). Routing it through run.ChildParamsFrom must
// leave every field it carried carrying the same value, and must NOT sweep
// RetryAttempt into the helper's inherited set: operator recovery carries the
// parent's attempt UNCHANGED (not parent+1) so it never consumes the
// on_ci_failure cap. RetryAttempt is seeded to 2 by construction, so a helper
// that derived parent+1 — or that zeroed it — is distinguishable from one
// that leaves the site to set it.
func TestRecoverRun_InheritanceSurvivesChildParamsFrom(t *testing.T) {
	s, rr, _, _ := newRecoverServer(t)
	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	// Seeded by construction, before the handler runs.
	parent.RetryAttempt = 2
	parent.MaxRetriesSnapshot = 4
	parent.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{
		Contexts: []string{"ci/recover-pin"},
		Sources:  []string{"branch_protection"},
	}
	parent.IssueContext = &run.IssueContext{
		Number: 2589,
		Title:  "Inherit run-from-run fields by construction",
	}

	w := postRecover(t, s, parent.ID.String(), `{"reason":"recover after a category-B failure"}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	child, err := rr.GetRun(context.Background(), resp.ID)
	if err != nil {
		t.Fatalf("GetRun child: %v", err)
	}

	if child.RetryAttempt != parent.RetryAttempt {
		t.Errorf("recovery child retry_attempt = %d, want %d (carried UNCHANGED so recovery"+
			" never consumes the on_ci_failure cap)", child.RetryAttempt, parent.RetryAttempt)
	}
	if child.MaxRetriesSnapshot != parent.MaxRetriesSnapshot {
		t.Errorf("recovery child max_retries_snapshot = %d, want %d",
			child.MaxRetriesSnapshot, parent.MaxRetriesSnapshot)
	}
	if !reflect.DeepEqual(child.RequiredChecksSnapshot, parent.RequiredChecksSnapshot) {
		t.Errorf("recovery child required_checks_snapshot = %#v, want %#v",
			child.RequiredChecksSnapshot, parent.RequiredChecksSnapshot)
	}
	if child.IssueContext == nil || child.IssueContext.Number != parent.IssueContext.Number {
		t.Errorf("recovery child issue_context = %#v, want the parent's %#v",
			child.IssueContext, parent.IssueContext)
	}
	if !bytes.Equal(child.WorkflowSpec, parent.WorkflowSpec) {
		t.Errorf("recovery child workflow_spec = %d bytes, want the parent's %d",
			len(child.WorkflowSpec), len(parent.WorkflowSpec))
	}
	if child.ParentRunID == nil || *child.ParentRunID != parent.ID {
		t.Errorf("recovery child parent_run_id = %v, want %s", child.ParentRunID, parent.ID)
	}
}

// TestRecoverRun_PromptRenderCrossesAllSeams is the required
// cross-boundary integration test (#618 discipline): HTTP recover
// handler → run/stage persistence → scope-amendment store → prompt
// construction. After the recovery POST, the child implement stage's
// prompt-render must carry (a) the parent plan's scope.files —
// loadApprovedPlanForRun's parent walk served the reused plan — (b)
// the operator's add_scope_files paths — the pre-approved amendment
// folded via mergeApprovedScopeAmendments — and (c) the parent's
// approval-conditions text — the step-6 ParentRunID fallback.
// Per-layer units would pass while any of these seams broke.
func TestRecoverRun_PromptRenderCrossesAllSeams(t *testing.T) {
	const plannedFile = "backend/internal/server/handlers.go"
	const operatorFile = "docs/recovered-extra.md"
	const parentCondition = "Keep the recover endpoint idempotent; do NOT touch the dispatcher."

	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	art := newFakeArtifactRepo()

	parent, planStage, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	// The parent's approved plan artifact on its plan stage.
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "recoverable plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: plannedFile, Operation: plan.FileOpModify}},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	// The parent's binding approve-with-conditions entry.
	au := &recoverAuditRepo{feedbackAuditRepo: feedbackAuditRepo{
		byRunID: map[uuid.UUID][]*audit.Entry{
			parent.ID: {makeApproveWithCommentEntry(parent.ID, parentCondition)},
		},
	}}

	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		ArtifactRepo:       art,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := postRecover(t, s, parent.ID.String(),
		`{"add_scope_files":[{"path":"`+operatorFile+`"}],"reason":"fold the dropped doc"}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode recover response: %v", err)
	}
	childStages, err := rr.ListStagesForRun(context.Background(), created.ID)
	if err != nil || len(childStages) != 1 {
		t.Fatalf("child stages = %v (err %v), want exactly one", childStages, err)
	}
	childImplement := childStages[0]

	req := httptest.NewRequest(http.MethodGet,
		"/v0/stages/"+childImplement.ID.String()+"/prompt-render", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt-render: %v", err)
	}

	got := make(map[string]bool, len(resp.ScopeFiles))
	for _, f := range resp.ScopeFiles {
		got[f.Path] = true
	}
	if !got[plannedFile] {
		t.Errorf("ScopeFiles missing the parent plan's %q (parent-walk plan reuse broke); got %#v",
			plannedFile, resp.ScopeFiles)
	}
	if !got[operatorFile] {
		t.Errorf("ScopeFiles missing the operator's %q (pre-approved amendment fold broke); got %#v",
			operatorFile, resp.ScopeFiles)
	}
	if !strings.Contains(resp.Prompt, parentCondition) {
		t.Errorf("prompt missing the parent's approval-conditions text %q (ParentRunID fallback broke)\n---\n%s",
			parentCondition, resp.Prompt)
	}
}

// TestRecoverRun_ParentPlanCreateEntryReachesRecoveryChild is the binding
// fail-on-HEAD reproduction for #2027 case 1: a plan-stage-less recovery child
// re-executing a parent's APPROVED plan must receive EVERY declared scope.files
// path in its effective implement scope — INCLUDING a create declared only in a
// decomposition sub_plan's slice. On the pre-fix tree scopeFilesFromPlan
// enumerates only the top-level scope.files and the requireDecomposedScope
// per-slice narrowing never runs for a child with no DecomposedFrom, so the
// slice-only create is dropped: this test must be observed RED on HEAD and
// GREEN after the scopeFilesFromApprovedPlanFull fix.
//
// Since E72.62 / #4081 POST /v0/runs/{id}/recover REFUSES a decomposed parent
// (resume_unsupported_decomposed), so the plan-stage-less child is seeded
// BY CONSTRUCTION here rather than minted through the endpoint. The shape is
// still live: a CI-failure retry child (webhook.handleCIFailureRetry) of a
// decomposed parent is exactly this plan-stage-less ParentRunID child, and the
// prompt render's inclusion of slice-declared creates is what this pins.
func TestRecoverRun_ParentPlanCreateEntryReachesRecoveryChild(t *testing.T) {
	const topLevelFile = "backend/internal/server/handlers.go"
	const sliceCreateFile = "backend/internal/server/credential_scope_gate_test.go"

	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	art := newFakeArtifactRepo()

	parent, planStage, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	// The parent's approved plan is a DECOMPOSED plan whose top-level scope
	// declares only topLevelFile, with sliceCreateFile declared ONLY inside a
	// decomposition sub_plan's scope as operation:create.
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "decomposed recoverable plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: topLevelFile, Operation: plan.FileOpModify}},
		},
		Decomposition: &plan.Decomposition{
			Rationale: "split contract and implementation phases",
			SubPlans: []plan.SubPlanSummary{{
				Title:     "contract phase",
				ScopeHint: "credential scope gate contract",
				Scope: &plan.Scope{
					Files: []plan.ScopeFile{{Path: sliceCreateFile, Operation: plan.FileOpCreate}},
				},
			}},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          &recoverAuditRepo{},
		ArtifactRepo:       art,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	// The plan-stage-less child, seeded the way run.ChildParamsFrom +
	// webhook.FilterOutPlanStages mint it: ParentRunID = the decomposed
	// parent, one implement stage, no plan stage of its own.
	child, err := rr.CreateRun(context.Background(), run.ChildParamsFrom(parent))
	if err != nil {
		t.Fatalf("seed plan-stage-less child: %v", err)
	}
	if child.ParentRunID == nil || *child.ParentRunID != parent.ID {
		t.Fatalf("seeded child ParentRunID = %v, want %s", child.ParentRunID, parent.ID)
	}
	childImplement, err := rr.CreateStage(context.Background(), run.CreateStageParams{
		RunID:        child.ID,
		Sequence:     0,
		Type:         run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("seed child implement stage: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet,
		"/v0/stages/"+childImplement.ID.String()+"/prompt-render", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt-render: %v", err)
	}

	var gotOp string
	found := false
	for _, f := range resp.ScopeFiles {
		if f.Path == sliceCreateFile {
			found = true
			gotOp = f.Operation
		}
	}
	if !found {
		t.Fatalf("recovery child ScopeFiles missing slice-declared create %q (inclusion gap); got %#v",
			sliceCreateFile, resp.ScopeFiles)
	}
	if gotOp != "create" {
		t.Errorf("slice-declared %q operation = %q, want create", sliceCreateFile, gotOp)
	}
}

// seedPlanBearingParent seeds an original parent run carrying a succeeded plan
// stage with an approved standard_v1 plan artifact (top-level scope only) plus a
// category-B-failed implement stage. Returns the parent run.
func seedPlanBearingParent(t *testing.T, rr *recoverRepo, art *fakeArtifactRepo) *run.Run {
	t.Helper()
	parent, planStage, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "original recoverable plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: "backend/internal/server/handlers.go", Operation: plan.FileOpModify}},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}
	return parent
}

// TestRecoverRun_RecoveryOfRecoveryEligible covers #2027 case 2: a
// plan-stage-less recovery child (its own implement failed category-B, no plan
// stage of its own) is itself recoverable when its approved plan resolves via
// the loadApprovedPlanForRun ParentRunID parent-walk — minting a fresh child
// with an implement stage two hops from the plan-bearing original.
func TestRecoverRun_RecoveryOfRecoveryEligible(t *testing.T) {
	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	art := newFakeArtifactRepo()
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          &recoverAuditRepo{},
		ArtifactRepo:       art,
	})

	original := seedPlanBearingParent(t, rr, art)

	// The first recovery child: chains to the original via ParentRunID, carries
	// NO plan stage of its own, and its own implement stage failed category-B.
	child := rr.seedRun()
	child.WorkflowID = "feature_change"
	child.WorkflowSpec = []byte(gatedSpecYAML)
	child.State = run.StateFailed
	oid := original.ID
	child.ParentRunID = &oid
	childImpl := rr.seedStage(child.ID, 0, run.StageStateFailed)
	childImpl.Type = run.StageTypeImplement
	childImpl.FailureCategory = failureCat(run.FailureB)

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover-of-recovery status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode recover response: %v", err)
	}
	if created.ID == child.ID {
		t.Fatalf("recovery-of-recovery re-used the child id %s instead of minting a new run", child.ID)
	}
	grandchild, err := rr.GetRun(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("get minted grandchild: %v", err)
	}
	if grandchild.ParentRunID == nil || *grandchild.ParentRunID != child.ID {
		t.Errorf("grandchild ParentRunID = %v, want %s", grandchild.ParentRunID, child.ID)
	}
	stages, err := rr.ListStagesForRun(context.Background(), created.ID)
	if err != nil || len(stages) != 1 || stages[0].Type != run.StageTypeImplement {
		t.Fatalf("grandchild stages = %v (err %v), want exactly one implement stage", stages, err)
	}
}

// TestRecoverRun_PlanStagelessIneligibleSurfacesPlanResolved covers the case-2
// ineligibility branch: a plan-stage-less target whose approved plan does NOT
// resolve via the parent walk (no ParentRunID) is refused with
// recovery_not_eligible and plan_resolved:false in the details.
func TestRecoverRun_PlanStagelessIneligibleSurfacesPlanResolved(t *testing.T) {
	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	art := newFakeArtifactRepo()
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          &recoverAuditRepo{},
		ArtifactRepo:       art,
	})

	// A target with a cached spec, an implement stage failed category-B, NO plan
	// stage, and NO ParentRunID — so the parent walk resolves no plan.
	target := rr.seedRun()
	target.WorkflowID = "feature_change"
	target.WorkflowSpec = []byte(gatedSpecYAML)
	target.State = run.StateFailed
	impl := rr.seedStage(target.ID, 0, run.StageStateFailed)
	impl.Type = run.StageTypeImplement
	impl.FailureCategory = failureCat(run.FailureB)

	w := postRecover(t, s, target.ID.String(), `{}`, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	assertErrorCode(t, w, "recovery_not_eligible")
	// Decode plan_resolved as a *bool, not a bool: unmarshaling an ABSENT JSON
	// field into a plain bool yields false, so a plain-bool assertion would pass
	// even if the handler omitted plan_resolved from the error details entirely —
	// leaving the case-2 error-detail behavior unpinned. A *bool distinguishes
	// "field absent" (nil) from "surfaced as false", so this test now establishes
	// that plan_resolved IS surfaced AND is false.
	var body struct {
		Error struct {
			Details struct {
				PlanResolved *bool `json:"plan_resolved"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Error.Details.PlanResolved == nil {
		t.Fatalf("plan_resolved absent from error details; want it surfaced as false:\n%s", w.Body.String())
	}
	if *body.Error.Details.PlanResolved {
		t.Errorf("plan_resolved = true, want false for an unresolvable plan")
	}
}

// TestRecoverRun_NewChildPlanResolveError covers the new-child mint branch's
// loadApprovedPlanForRun IO-error leg (recover.go's 500 "resolve approved plan
// failed"): when the parent-walk plan resolve fails with a repo error, the
// handler fails loud with 500 internal_error and mints no run rather than
// silently refusing recovery. A recoverable non-decomposition parent (its own
// plan stage succeeded) reaches the resolve, and an ArtifactRepo whose
// ListForStage errors drives the failure. The decomposition-child branch's
// analogous leg is pinned by TestRecoverRun_DecompositionChildErrorMappings'
// "plan resolve error" case; this pins the new-child branch's own leg.
func TestRecoverRun_NewChildPlanResolveError(t *testing.T) {
	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	art := newFakeArtifactRepo()
	// ArtifactRepo present (so loadApprovedPlanForRun does not short-circuit to
	// nil,nil) but ListForStage errors → tryLoadPlanForRun → loadApprovedPlanForRun
	// returns an error on the parent's own plan stage.
	art.listErr = errors.New("artifact list boom")
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          &recoverAuditRepo{},
		ArtifactRepo:       art,
	})

	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	w := postRecover(t, s, parent.ID.String(), `{}`, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	assertErrorCode(t, w, "internal_error")
	// The resolve fails before CreateRun, so no half-formed child was minted.
	assertNoRunMinted(t, rr)
}

// seedRecoverableDecompositionChild seeds a parent run carrying an
// approved plan artifact on its plan stage, plus a decomposition child
// (DecomposedFrom + ParentRunID = parent) whose own implement stage
// failed with the given category. The child is left in run.StateFailed.
// Returns the child run and its failed implement stage.
func seedRecoverableDecompositionChild(t *testing.T, rr *recoverRepo, art *fakeArtifactRepo, cat *run.FailureCategory) (*run.Run, *run.Stage) {
	t.Helper()
	parent := rr.seedRun()
	parent.WorkflowID = "feature_change"
	parent.WorkflowSpec = []byte(gatedSpecYAML)
	planStage := rr.seedStage(parent.ID, 0, run.StageStateSucceeded)

	// A minimal REAL approved decomposition: docs/extra.md and backend/new.go
	// stay undeclared, so the fold tests keep their meaning under the #4798 guard.
	handlers := []plan.ScopeFile{{Path: "backend/internal/server/handlers.go", Operation: plan.FileOpModify}}
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "decomposition child plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope:        plan.Scope{Files: handlers},
		Decomposition: &plan.Decomposition{Rationale: "split", SubPlans: []plan.SubPlanSummary{
			{Title: "handlers", ScopeHint: "server", Scope: &plan.Scope{Files: handlers}},
		}},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	child := rr.seedRun()
	child.WorkflowID = "feature_change"
	child.WorkflowSpec = []byte(gatedSpecYAML)
	child.State = run.StateFailed
	pid := parent.ID
	child.ParentRunID = &pid
	child.DecomposedFrom = &pid
	sliceIdx := 0
	child.SliceIndex = &sliceIdx
	implStage := rr.seedStage(child.ID, 0, run.StageStateFailed)
	implStage.Type = run.StageTypeImplement
	implStage.FailureCategory = cat
	reason := "scope violation: edited an out-of-scope file"
	implStage.FailureReason = &reason
	return child, implStage
}

func newDecompositionRecoverServer(t *testing.T) (*Server, *recoverRepo, *fakeScopeAmendmentRepo, *recoverAuditRepo, *fakeArtifactRepo) {
	t.Helper()
	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	au := &recoverAuditRepo{}
	art := newFakeArtifactRepo()
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		ArtifactRepo:       art,
	})
	return s, rr, sa, au, art
}

// TestRecoverRun_DecompositionChildInPlace covers the slice-2 branch:
// pointing recover at a failed decomposition CHILD re-opens that child
// in place (same id, no new run minted) against the parent-walked plan,
// folding add_scope_files onto the EXISTING implement stage and emitting
// a decomposition_child_recovery provenance entry.
func TestRecoverRun_DecompositionChildInPlace(t *testing.T) {
	s, rr, sa, au, art := newDecompositionRecoverServer(t)
	child, implStage := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))

	// A decomposition child is re-opened in place even with a key held by its parent.
	key := "parent-start"
	rr.runs[*child.DecomposedFrom].IdempotencyKey = &key
	w := postRecover(t, s, child.ID.String(),
		`{"add_scope_files":[{"path":"docs/extra.md"},{"path":"backend/new.go","operation":"create"}],"reason":"fold the dropped companion"}`, map[string]string{"Idempotency-Key": key})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// In place: same run id, and only the parent + the re-opened child
	// exist — no second DecomposedFrom row was minted.
	if resp.ID != child.ID {
		t.Errorf("re-drive minted a new run %s, want in-place %s", resp.ID, child.ID)
	}
	if resp.State != string(run.StateRunning) {
		t.Errorf("child state = %q, want running (re-opened)", resp.State)
	}
	rows, _ := rr.ListRuns(context.Background(), run.ListRunsFilter{})
	if len(rows) != 2 {
		t.Errorf("runs = %d, want 2 (parent + the re-opened child, no new run)", len(rows))
	}

	if rr.keyLookups != 0 {
		t.Errorf("in-place re-drive checked the key %d times", rr.keyLookups)
	}
	holder, err := rr.GetRunByIdempotencyKey(t.Context(), child.Repo, key)
	if err != nil || holder.ID != *child.DecomposedFrom || rr.runs[child.ID].IdempotencyKey != nil {
		t.Errorf("in-place re-drive changed the key binding: %v, %v", holder, err)
	}

	// The existing implement stage was re-opened failed → pending.
	reopened, err := rr.GetStage(context.Background(), implStage.ID)
	if err != nil {
		t.Fatalf("get implement stage: %v", err)
	}
	if reopened.State != run.StageStatePending {
		t.Errorf("implement stage state = %q, want pending", reopened.State)
	}

	// The operator's paths landed APPROVED on the EXISTING implement
	// stage id (so mergeApprovedScopeAmendments, keyed by run+stage id,
	// folds them on the re-driven prompt).
	amendments, err := sa.ListByRun(context.Background(), child.ID)
	if err != nil {
		t.Fatalf("list amendments: %v", err)
	}
	if len(amendments) != 1 {
		t.Fatalf("amendments = %d, want 1", len(amendments))
	}
	if amendments[0].StageID != implStage.ID {
		t.Errorf("amendment StageID = %s, want existing implement %s", amendments[0].StageID, implStage.ID)
	}
	if amendments[0].Status != scopeamendment.StatusApproved {
		t.Errorf("amendment status = %q, want approved", amendments[0].Status)
	}

	// Exactly one plan_reused_from with the decomposition source.
	var reused *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == CategoryPlanReusedFrom {
			reused = &au.appended[i]
		}
	}
	if reused == nil {
		t.Fatalf("no plan_reused_from audit entry")
	}
	if reused.RunID != child.ID {
		t.Errorf("plan_reused_from RunID = %s, want re-opened child %s", reused.RunID, child.ID)
	}
	var payload struct {
		ParentRunID string                     `json:"parent_run_id"`
		Source      string                     `json:"source"`
		AddedPaths  []scopeamendment.PathEntry `json:"added_paths"`
	}
	if err := json.Unmarshal(reused.Payload, &payload); err != nil {
		t.Fatalf("decode plan_reused_from payload: %v", err)
	}
	if payload.Source != "decomposition_child_recovery" {
		t.Errorf("source = %q, want decomposition_child_recovery", payload.Source)
	}
	if payload.ParentRunID != child.DecomposedFrom.String() {
		t.Errorf("parent_run_id = %q, want parent %q", payload.ParentRunID, child.DecomposedFrom)
	}
	if len(payload.AddedPaths) != 2 {
		t.Errorf("added_paths = %+v, want the two operator paths", payload.AddedPaths)
	}
}

// decodeExemptedPaths reads the run's plan_reused_from exempted_paths from the
// recorded audit appends.
func decodeExemptedPaths(t *testing.T, au *recoverAuditRepo, runID uuid.UUID) []scopeExemption {
	t.Helper()
	for i := range au.appended {
		if au.appended[i].Category != CategoryPlanReusedFrom || au.appended[i].RunID != runID {
			continue
		}
		var payload struct {
			ExemptedPaths []scopeExemption `json:"exempted_paths"`
		}
		if err := json.Unmarshal(au.appended[i].Payload, &payload); err != nil {
			t.Fatalf("decode plan_reused_from payload: %v", err)
		}
		return payload.ExemptedPaths
	}
	t.Fatalf("no plan_reused_from audit entry for run %s", runID)
	return nil
}

// TestRecoverRun_ExemptScopeFiles_NewChild pins the #1229 lever on the
// new-child mint branch: exempt_scope_files is validated, persisted as
// exempted_paths on the child's plan_reused_from provenance, and (critically)
// does NOT mint a scope-amendment row (it subtracts from the runner gate, it
// does not widen scope).
func TestRecoverRun_ExemptScopeFiles_NewChild(t *testing.T) {
	s, rr, sa, au := newRecoverServer(t)
	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	w := postRecover(t, s, parent.ID.String(),
		`{"exempt_scope_files":[{"path":"backend/internal/server/handlers.go","reason":"no change needed on this slice"}],"reason":"recover, leaving the declared file unchanged"}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Exemptions never mint a scope-amendment row.
	amendments, err := sa.ListByRun(context.Background(), resp.ID)
	if err != nil {
		t.Fatalf("list amendments: %v", err)
	}
	if len(amendments) != 0 {
		t.Errorf("amendments = %d, want 0 (an exemption subtracts from the gate, it does not widen scope)", len(amendments))
	}

	exempted := decodeExemptedPaths(t, au, resp.ID)
	if len(exempted) != 1 || exempted[0].Path != "backend/internal/server/handlers.go" ||
		exempted[0].Reason != "no change needed on this slice" {
		t.Errorf("exempted_paths = %+v, want the one operator exemption", exempted)
	}
}

// TestRecoverRun_ExemptScopeFiles_DecompositionChild pins the #1229 lever on
// the in-place decomposition-child re-drive branch: exempted_paths are
// persisted on the re-opened child's plan_reused_from, again with no amendment
// row.
func TestRecoverRun_ExemptScopeFiles_DecompositionChild(t *testing.T) {
	s, rr, sa, au, art := newDecompositionRecoverServer(t)
	child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))

	w := postRecover(t, s, child.ID.String(),
		`{"exempt_scope_files":[{"path":"backend/internal/server/handlers.go","reason":"declared but unchanged on this slice"}],"reason":"re-drive in place, file unchanged"}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	amendments, err := sa.ListByRun(context.Background(), child.ID)
	if err != nil {
		t.Fatalf("list amendments: %v", err)
	}
	if len(amendments) != 0 {
		t.Errorf("amendments = %d, want 0 (exemptions subtract, they do not widen scope)", len(amendments))
	}

	exempted := decodeExemptedPaths(t, au, child.ID)
	if len(exempted) != 1 || exempted[0].Path != "backend/internal/server/handlers.go" ||
		exempted[0].Reason != "declared but unchanged on this slice" {
		t.Errorf("exempted_paths = %+v, want the one operator exemption", exempted)
	}
}

// TestRecoverRun_ExemptScopeFiles_FailModes asserts BOTH validation fail-modes
// (bad repo-relative path; empty/whitespace reason) return 400
// validation_failed field=exempt_scope_files on BOTH recover branches (the
// new-child mint AND the in-place decomposition re-drive), and that the failure
// mints/re-drives nothing — validation runs before the run is touched.
func TestRecoverRun_ExemptScopeFiles_FailModes(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"absolute path", `{"exempt_scope_files":[{"path":"/etc/passwd","reason":"r"}]}`},
		{"dotdot path", `{"exempt_scope_files":[{"path":"../escape.go","reason":"r"}]}`},
		{"empty path", `{"exempt_scope_files":[{"path":"  ","reason":"r"}]}`},
		{"empty reason", `{"exempt_scope_files":[{"path":"backend/a.go","reason":""}]}`},
		{"whitespace reason", `{"exempt_scope_files":[{"path":"backend/a.go","reason":"   "}]}`},
	}

	t.Run("new-child branch", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s, rr, _, _ := newRecoverServer(t)
				parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
				w := postRecover(t, s, parent.ID.String(), tc.body, nil)
				if w.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
				}
				assertErrorCode(t, w, "validation_failed")
				assertErrorField(t, w, "exempt_scope_files")
				assertNoRunMinted(t, rr)
			})
		}
	})

	t.Run("decomposition-child branch", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s, rr, _, _, art := newDecompositionRecoverServer(t)
				child, implStage := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
				w := postRecover(t, s, child.ID.String(), tc.body, nil)
				if w.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
				}
				assertErrorCode(t, w, "validation_failed")
				assertErrorField(t, w, "exempt_scope_files")
				// The child was NOT re-driven — validation precedes RedriveChild.
				reopened, err := rr.GetRun(context.Background(), child.ID)
				if err != nil {
					t.Fatalf("get child: %v", err)
				}
				if reopened.State != run.StateFailed {
					t.Errorf("child state = %q, want failed (validation must precede the re-drive)", reopened.State)
				}
				stage, err := rr.GetStage(context.Background(), implStage.ID)
				if err != nil {
					t.Fatalf("get implement stage: %v", err)
				}
				if stage.State != run.StageStateFailed {
					t.Errorf("implement stage state = %q, want failed (no re-drive on validation failure)", stage.State)
				}
			})
		}
	})
}

// TestRecoverRun_DecompositionChildNoAmendment confirms the branch
// recovers with an empty body (no add_scope_files) — the amendment is
// optional; the re-drive against the parent-walked plan is the point.
func TestRecoverRun_DecompositionChildNoAmendment(t *testing.T) {
	s, rr, sa, _, art := newDecompositionRecoverServer(t)
	child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	amendments, _ := sa.ListByRun(context.Background(), child.ID)
	if len(amendments) != 0 {
		t.Errorf("amendments = %d, want 0 (none requested)", len(amendments))
	}
}

// TestRecoverRun_DecompositionChildGateMatrix exercises the two
// eligibility legs of the in-place branch: the child's own implement
// must be failed category-B, and its plan must resolve via the parent
// walk. Anything else is recovery_not_eligible with no re-drive.
func TestRecoverRun_DecompositionChildGateMatrix(t *testing.T) {
	t.Run("category A child not eligible", func(t *testing.T) {
		s, rr, _, _, art := newDecompositionRecoverServer(t)
		child, implStage := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureA))

		w := postRecover(t, s, child.ID.String(), `{}`, nil)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_not_eligible")
		// No re-drive: the child stays failed.
		got, _ := rr.GetStage(context.Background(), implStage.ID)
		if got.State != run.StageStateFailed {
			t.Errorf("implement stage = %q, want still failed (no re-drive)", got.State)
		}
	})

	t.Run("plan unresolvable not eligible", func(t *testing.T) {
		// No ArtifactRepo → loadApprovedPlanForRun returns nil, so leg 2
		// of eligibility fails even though the child failed category-B.
		rr := newRecoverRepo()
		au := &recoverAuditRepo{}
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})
		parent := rr.seedRun()
		child := rr.seedRun()
		child.State = run.StateFailed
		pid := parent.ID
		child.ParentRunID = &pid
		child.DecomposedFrom = &pid
		impl := rr.seedStage(child.ID, 0, run.StageStateFailed)
		impl.Type = run.StageTypeImplement
		impl.FailureCategory = failureCat(run.FailureB)

		w := postRecover(t, s, child.ID.String(), `{}`, nil)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_not_eligible")
	})
}

// postRecoverAs posts to the recover endpoint under the given identity
// (instead of the default session-operator from withAuth), so the
// agent-token rejection on the in-place re-drive path can be exercised.
func postRecoverAs(t *testing.T, s *Server, pathRunID string, body string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+pathRunID+"/recover", strings.NewReader(body))
	req.SetPathValue("run_id", pathRunID)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleRecoverRun(w, req)
	return w
}

// TestRecoverRun_DecompositionChildAgentTokenRejected is the binding
// security guard for the #1081 fix-up: the in-place re-drive branch
// reaches run.RedriveChild — the same operator-only action POST
// /v0/runs/{id}/redrive performs — so an MCP/agent subject-bound token
// (subject mcp:run:<uuid>) must be rejected 403 agent_token_forbidden
// even when it clears the enclosing write:runs gate. The two paths to
// RedriveChild must enforce the identical contract.
func TestRecoverRun_DecompositionChildAgentTokenRejected(t *testing.T) {
	s, rr, sa, _, art := newDecompositionRecoverServer(t)
	child, implStage := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))

	// An agent token carrying write:runs (the enclosing gate) is still
	// rejected: re-opening a terminal run is operator-only.
	agent := Identity{
		Subject: "mcp:run:" + child.ID.String(),
		TokenID: "tok-agent",
		Scopes:  []string{"mcp:read", "write:runs"},
	}
	w := postRecoverAs(t, s, child.ID.String(), `{}`, agent)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	assertErrorCode(t, w, "agent_token_forbidden")

	// No re-drive happened: the child's implement stage is still failed,
	// and no amendment row was minted.
	got, _ := rr.GetStage(context.Background(), implStage.ID)
	if got.State != run.StageStateFailed {
		t.Errorf("implement stage = %q, want still failed (no re-drive)", got.State)
	}
	if amendments, _ := sa.ListByRun(context.Background(), child.ID); len(amendments) != 0 {
		t.Errorf("amendments = %d, want 0 (rejected before any fold)", len(amendments))
	}
}

// TestRecoverRun_DecompositionChildErrorMappings covers the in-place
// branch's post-eligibility error legs (#1081 fix-up): the
// ListStagesForRun read, the parent-plan resolve, the RedriveChild
// default error, and the final re-fetch GetRun all map to 500
// internal_error. The eligibility gate makes a RedriveChild failure
// unlikely in practice, but the mappings should not be untested.
func TestRecoverRun_DecompositionChildErrorMappings(t *testing.T) {
	t.Run("list stages error", func(t *testing.T) {
		s, rr, _, _, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
		rr.listStagesErr = errors.New("stage list boom")

		w := postRecover(t, s, child.ID.String(), `{}`, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "internal_error")
	})

	t.Run("plan resolve error", func(t *testing.T) {
		s, rr, _, _, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
		// ArtifactRepo present (so it's not the "plan nil → 409" gate leg)
		// but ListForStage errors → loadApprovedPlanForRun returns an error.
		art.listErr = errors.New("artifact list boom")

		w := postRecover(t, s, child.ID.String(), `{}`, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "internal_error")
	})

	t.Run("redrive default error leaves no orphaned amendment", func(t *testing.T) {
		s, rr, sa, _, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
		// A plain RetryRun error inside RedriveChild is neither
		// ErrRedriveNotApplicable, ErrNotFound, nor InvalidTransitionError,
		// so it hits the switch default → 500 "re-drive child failed".
		rr.retryRunErr = errors.New("reopen boom")

		// add_scope_files is requested: because the amendment is folded only
		// AFTER a successful re-drive, a failed re-drive must NOT leave an
		// approved amendment that would silently widen the prompt's scope.
		w := postRecover(t, s, child.ID.String(),
			`{"add_scope_files":[{"path":"docs/extra.md"}],"reason":"fold the companion"}`, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "internal_error")
		if amendments, _ := sa.ListByRun(context.Background(), child.ID); len(amendments) != 0 {
			t.Errorf("amendments = %d, want 0 (re-drive failed — no orphaned scope grant)", len(amendments))
		}
	})

	t.Run("redrive invalid transition maps to 409", func(t *testing.T) {
		s, rr, sa, _, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
		// An InvalidTransitionError surfaced from RetryRun inside
		// RedriveChild unwraps via errors.As → 409 invalid_state_transition.
		rr.retryRunErr = run.InvalidTransitionError{Kind: "run", From: "failed", To: "running"}

		w := postRecover(t, s, child.ID.String(),
			`{"add_scope_files":[{"path":"docs/extra.md"}]}`, nil)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "invalid_state_transition")
		if amendments, _ := sa.ListByRun(context.Background(), child.ID); len(amendments) != 0 {
			t.Errorf("amendments = %d, want 0 (re-drive rejected — no orphaned scope grant)", len(amendments))
		}
	})

	// A concurrent duplicate recover (or any replay after the child has
	// already re-opened) is modeled by a child whose implement stage is
	// still failed category-B — so it clears the eligibility gate — but
	// whose run is no longer failed. RedriveChild then rejects with
	// ErrRedriveNotApplicable → 409 recovery_not_eligible, and because the
	// amendment is folded only after a successful re-drive, no orphaned
	// approved amendment is left behind.
	t.Run("redrive not applicable on already-reopened run leaves no orphan", func(t *testing.T) {
		s, rr, sa, _, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
		child.State = run.StateRunning // a peer recover already un-terminaled the run

		w := postRecover(t, s, child.ID.String(),
			`{"add_scope_files":[{"path":"docs/extra.md"}],"reason":"fold the companion"}`, nil)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_not_eligible")
		if amendments, _ := sa.ListByRun(context.Background(), child.ID); len(amendments) != 0 {
			t.Errorf("amendments = %d, want 0 (duplicate recover — no orphaned scope grant)", len(amendments))
		}
	})

	t.Run("redrive not-found maps to 404", func(t *testing.T) {
		s, rr, sa, _, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
		// RedriveChild wraps RetryRun's error with %w, so a RetryRun
		// run.ErrNotFound surfaces through errors.Is → 404 run_not_found.
		rr.retryRunErr = run.ErrNotFound

		w := postRecover(t, s, child.ID.String(),
			`{"add_scope_files":[{"path":"docs/extra.md"}],"reason":"fold the companion"}`, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "run_not_found")
		// The amendment is folded only after a successful re-drive, so a
		// failed re-drive must not leave an orphaned approved amendment.
		if amendments, _ := sa.ListByRun(context.Background(), child.ID); len(amendments) != 0 {
			t.Errorf("amendments = %d, want 0 (re-drive not-found — no orphaned scope grant)", len(amendments))
		}
	})

	t.Run("final get run error", func(t *testing.T) {
		s, rr, _, _, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
		// The re-drive succeeds (child → running); only the final re-fetch
		// of the re-opened child fails → 500 "get re-opened child failed".
		rr.failGetRunRunning = child.ID

		w := postRecover(t, s, child.ID.String(), `{}`, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "internal_error")
	})

	// The Orchestrator.Advance hand-off is best-effort: a failure is
	// logged at LevelError and the handler STILL returns the re-opened
	// child with 201 — the Advance error must never surface as a 500.
	t.Run("advance failure is logged and still returns the re-opened child", func(t *testing.T) {
		s, rr, _, au, art := newDecompositionRecoverServer(t)
		child, _ := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))

		// Capture the handler's error log so we can pin the best-effort
		// log-and-continue semantics.
		var logBuf bytes.Buffer
		s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, nil))

		// Wire an Orchestrator whose Runs repo is a fresh EMPTY store that
		// does NOT contain the child. RedriveChild and the final re-fetch
		// both go through the handler's real RunRepo (rr), so they succeed;
		// only Advance fails, because its separate empty Runs repo returns
		// run.ErrNotFound on its internal GetRun.
		s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: newOrchestratorRepo(), Audit: au}

		w := postRecover(t, s, child.ID.String(), `{}`, nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (Advance failure must not surface as a 500):\n%s", w.Code, w.Body.String())
		}
		var resp runResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		// The re-opened child is returned: same id, re-opened in place.
		if resp.ID != child.ID {
			t.Errorf("response id = %s, want re-opened child %s", resp.ID, child.ID)
		}
		if resp.State != string(run.StateRunning) {
			t.Errorf("child state = %q, want running (re-opened despite the Advance failure)", resp.State)
		}
		// And the failure was logged, pinning the log-and-continue branch.
		if !strings.Contains(logBuf.String(), "orchestrator advance failed for decomposition-child recovery") {
			t.Errorf("expected an Advance-failure error log, got:\n%s", logBuf.String())
		}
	})
}

func TestRecoverRun_GateMatrix(t *testing.T) {
	tests := []struct {
		name           string
		implementState run.StageState
		category       *run.FailureCategory
		planState      run.StageState
		wantStatus     int
		wantCode       string
	}{
		{"implement failed A", run.StageStateFailed, failureCat(run.FailureA), run.StageStateSucceeded, http.StatusConflict, "recovery_not_eligible"},
		{"implement failed C", run.StageStateFailed, failureCat(run.FailureC), run.StageStateSucceeded, http.StatusConflict, "recovery_not_eligible"},
		{"implement failed D", run.StageStateFailed, failureCat(run.FailureD), run.StageStateSucceeded, http.StatusConflict, "recovery_not_eligible"},
		{"implement succeeded", run.StageStateSucceeded, nil, run.StageStateSucceeded, http.StatusConflict, "recovery_not_eligible"},
		{"implement still running", run.StageStateRunning, nil, run.StageStateSucceeded, http.StatusConflict, "recovery_not_eligible"},
		{"plan not succeeded", run.StageStateFailed, failureCat(run.FailureB), run.StageStateFailed, http.StatusConflict, "recovery_not_eligible"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, _, _ := newRecoverServer(t)
			parent, planStage, _ := seedRecoverableParent(rr, tc.implementState, tc.category)
			planStage.State = tc.planState

			w := postRecover(t, s, parent.ID.String(), `{}`, nil)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.wantStatus, w.Body.String())
			}
			assertErrorCode(t, w, tc.wantCode)
		})
	}

	t.Run("run not found", func(t *testing.T) {
		s, _, _, _ := newRecoverServer(t)
		w := postRecover(t, s, uuid.NewString(), `{}`, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "run_not_found")
	})

	t.Run("nil workflow spec", func(t *testing.T) {
		s, rr, _, _ := newRecoverServer(t)
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		parent.WorkflowSpec = nil
		w := postRecover(t, s, parent.ID.String(), `{}`, nil)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_unsupported")
	})

	t.Run("unparseable workflow spec", func(t *testing.T) {
		s, rr, _, _ := newRecoverServer(t)
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		parent.WorkflowSpec = []byte("workflows: [unclosed")
		w := postRecover(t, s, parent.ID.String(), `{}`, nil)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_unsupported")
		assertNoRunMinted(t, rr)
	})

	t.Run("workflow_id not in spec", func(t *testing.T) {
		s, rr, _, _ := newRecoverServer(t)
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		parent.WorkflowID = "not_in_spec"
		w := postRecover(t, s, parent.ID.String(), `{}`, nil)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_unsupported")
		assertNoRunMinted(t, rr)
	})

	t.Run("no non-plan stages", func(t *testing.T) {
		s, rr, _, _ := newRecoverServer(t)
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		parent.WorkflowSpec = []byte(planOnlySpecYAML)
		w := postRecover(t, s, parent.ID.String(), `{}`, nil)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_unsupported")
		assertNoRunMinted(t, rr)
	})

	t.Run("bad paths", func(t *testing.T) {
		s, rr, _, _ := newRecoverServer(t)
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		for _, body := range []string{
			`{"add_scope_files":[{"path":"/etc/passwd"}]}`,
			`{"add_scope_files":[{"path":"../escape.go"}]}`,
			`{"add_scope_files":[{"path":"  "}]}`,
		} {
			w := postRecover(t, s, parent.ID.String(), body, nil)
			if w.Code != http.StatusBadRequest {
				t.Errorf("body %s: status = %d, want 400:\n%s", body, w.Code, w.Body.String())
			}
		}
	})

	t.Run("unknown body field", func(t *testing.T) {
		s, rr, _, _ := newRecoverServer(t)
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		w := postRecover(t, s, parent.ID.String(), `{"nope":true}`, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
		}
	})

	t.Run("amendment requested with no ScopeAmendmentRepo", func(t *testing.T) {
		rr := newRecoverRepo()
		au := &recoverAuditRepo{}
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		w := postRecover(t, s, parent.ID.String(),
			`{"add_scope_files":[{"path":"docs/extra.md"}]}`, nil)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "scope_amendment_unconfigured")
		// No half-formed run was minted.
		if rows, _ := rr.ListRuns(context.Background(), run.ListRunsFilter{}); len(rows) != 1 {
			t.Errorf("runs = %d, want 1 (the parent only)", len(rows))
		}
	})

	t.Run("no amendment requested works without ScopeAmendmentRepo", func(t *testing.T) {
		rr := newRecoverRepo()
		au := &recoverAuditRepo{}
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		w := postRecover(t, s, parent.ID.String(), `{}`, nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
	})
}

func TestRecoverRun_IdempotencyKeyRejectsStart(t *testing.T) {
	s, rr, sa, au := newRecoverServer(t)
	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	const key = "held-by-start"
	checkRunKeyConflict(t, s, rr, sa, au, key, func() *httptest.ResponseRecorder {
		return postCreateRunWithKey(t, s, gatedSpecYAML, false, key)
	}, func() *httptest.ResponseRecorder {
		return postRecover(t, s, parent.ID.String(), `{"add_scope_files":[{"path":"docs/extra.md"}]}`, map[string]string{"Idempotency-Key": key})
	})
}

func TestRecoverRun_IdempotencyKeyRejectsDifferentParent(t *testing.T) {
	s, rr, sa, au := newRecoverServer(t)
	a, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	b, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	const key = "held-by-first-parent"
	headers := map[string]string{"Idempotency-Key": key}
	checkRunKeyConflict(t, s, rr, sa, au, key, func() *httptest.ResponseRecorder {
		return postRecover(t, s, a.ID.String(), `{}`, headers)
	}, func() *httptest.ResponseRecorder {
		return postRecover(t, s, b.ID.String(), `{"add_scope_files":[{"path":"docs/extra.md"}]}`, headers)
	})
}

func TestRecoverRun_IdempotencyKeyDifferentRepo(t *testing.T) {
	s, rr, _, _ := newRecoverServer(t)
	const key = "independent-repos"
	start := keyedRunResponse(t, postCreateRunWithKey(t, s, gatedSpecYAML, false, key), http.StatusCreated)
	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	parent.Repo = "other/repo"
	child := keyedRunResponse(t, postRecover(t, s, parent.ID.String(), `{}`, map[string]string{"Idempotency-Key": key}), http.StatusCreated)
	if child.ID == start.ID || child.Repo != parent.Repo || child.ParentRunID == nil || *child.ParentRunID != parent.ID {
		t.Fatalf("want a fresh recovery in %s, got %+v", parent.Repo, child)
	}
}

func TestRecoverRun_IdempotencyKeyReplay(t *testing.T) {
	s, rr, _, au := newRecoverServer(t)
	parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	headers := map[string]string{"Idempotency-Key": "recover-once"}
	w1 := postRecover(t, s, parent.ID.String(), `{}`, headers)
	if w1.Code != http.StatusCreated {
		t.Fatalf("first call status = %d, want 201:\n%s", w1.Code, w1.Body.String())
	}
	var first runResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode: %v", err)
	}

	w2 := postRecover(t, s, parent.ID.String(), `{"reason":"retry after timeout"}`, headers)
	if w2.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var second runResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if first.ID != second.ID {
		t.Errorf("replay minted a second run: %s vs %s", first.ID, second.ID)
	}
	if len(rr.runs) != 2 || len(au.appended) != 1 || au.appended[0].Category != CategoryPlanReusedFrom || au.appended[0].RunID != first.ID {
		t.Errorf("want one child and one plan_reused_from, got %d runs and %+v", len(rr.runs), au.appended)
	}
	t.Run("acceptance replay", func(t *testing.T) {
		s, rr, sa, au := newRecoverServer(t)
		parent, _, _ := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
		parent.WorkflowSpec = []byte(runMintAcceptanceWorkflow())
		body := `{"add_scope_files":[{"path":"first.go"}]}`
		post := func() *httptest.ResponseRecorder { return postRecover(t, s, parent.ID.String(), body, headers) }
		first := post()
		body = `{"add_scope_files":[{"path":"changed.go"}]}`
		id := checkMintReplay(t, rr, first, 1, post, func(id, stageID uuid.UUID) {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			delete(rr.stagesByID, stageID)
			rows := rr.stagesByRunID[id]
			rr.stagesByRunID[id] = append(rows[:1], rows[2:]...)
		})
		if len(rr.runs) != 2 || len(au.appended) != 1 || au.appended[0].RunID != id || len(sa.order) != 1 || sa.rows[sa.order[0]].Paths[0].Path != "first.go" || sa.listCalls != 1 {
			t.Fatalf("repeated recovery effects: runs=%v audits=%v scope=%v lists=%d", rr.runs, au.appended, sa.rows, sa.listCalls)
		}
	})
}

func newRecoverBudgetServer(t *testing.T, spent float64) (*Server, *budgetRecoverRepo, *recoverAuditRepo) {
	t.Helper()
	rr := &budgetRecoverRepo{recoverRepo: newRecoverRepo(), spent: spent}
	au := &recoverAuditRepo{}
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: newFakeScopeAmendmentRepo(),
		AuditRepo:          au,
	})
	return s, rr, au
}

// TestRecoverRun_BlockingBudget covers the recovery-specific wiring of
// the #688 admission gate: recovery is new spend, so an exhausted
// blocking budget refuses with 402 (no run minted), and
// budget_override forces past it exactly like POST /v0/runs.
func TestRecoverRun_BlockingBudget(t *testing.T) {
	t.Run("exhausted refused", func(t *testing.T) {
		s, rr, au := newRecoverBudgetServer(t, 100) // over the 50 limit
		parent, _, _ := seedRecoverableParent(rr.recoverRepo, run.StageStateFailed, failureCat(run.FailureB))
		parent.WorkflowSpec = []byte(recoverBudgetSpecYAML)

		w := postRecover(t, s, parent.ID.String(), `{}`, nil)
		if w.Code != http.StatusPaymentRequired {
			t.Fatalf("status = %d, want 402:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "budget_exhausted")
		if n := au.countGlobal("run_rejected_budget"); n != 1 {
			t.Errorf("run_rejected_budget audits = %d, want 1", n)
		}
		assertNoRunMinted(t, rr.recoverRepo)
	})

	t.Run("override admitted", func(t *testing.T) {
		s, rr, au := newRecoverBudgetServer(t, 100)
		parent, _, _ := seedRecoverableParent(rr.recoverRepo, run.StageStateFailed, failureCat(run.FailureB))
		parent.WorkflowSpec = []byte(recoverBudgetSpecYAML)

		w := postRecover(t, s, parent.ID.String(), `{"budget_override":true}`, nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		var resp runResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ParentRunID == nil || *resp.ParentRunID != parent.ID {
			t.Errorf("ParentRunID = %v, want %s", resp.ParentRunID, parent.ID)
		}
		if n := au.countGlobal("run_admitted_budget_override"); n != 1 {
			t.Errorf("run_admitted_budget_override audits = %d, want 1", n)
		}
		if n := au.countGlobal("run_rejected_budget"); n != 0 {
			t.Errorf("run_rejected_budget audits = %d, want 0 on override", n)
		}
	})
}

// TestRecoverRun_IdempotencyKeyReplay_BudgetExhaustedBetweenCalls pins
// the replay contract under changed budget state: a successful
// recovery followed by a network retry must return the existing run
// with 200 even when the blocking budget tripped between the two
// calls — replay is honored BEFORE the budget gate because it is not
// new spend.
func TestRecoverRun_IdempotencyKeyReplay_BudgetExhaustedBetweenCalls(t *testing.T) {
	s, rr, au := newRecoverBudgetServer(t, 10) // under the 50 limit
	parent, _, _ := seedRecoverableParent(rr.recoverRepo, run.StageStateFailed, failureCat(run.FailureB))
	parent.WorkflowSpec = []byte(recoverBudgetSpecYAML)

	headers := map[string]string{"Idempotency-Key": "recover-then-exhaust"}
	w1 := postRecover(t, s, parent.ID.String(), `{}`, headers)
	if w1.Code != http.StatusCreated {
		t.Fatalf("first call status = %d, want 201:\n%s", w1.Code, w1.Body.String())
	}
	var first runResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode: %v", err)
	}

	rr.spent = 100 // budget now blocking

	w2 := postRecover(t, s, parent.ID.String(), `{}`, headers)
	if w2.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200 (replay wins over the budget gate):\n%s",
			w2.Code, w2.Body.String())
	}
	var second runResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if first.ID != second.ID {
		t.Errorf("replay returned a different run: %s vs %s", first.ID, second.ID)
	}
	if n := au.countGlobal("run_rejected_budget"); n != 0 {
		t.Errorf("run_rejected_budget audits = %d, want 0 (replay never reaches the gate)", n)
	}
}

// assertNoRunMinted asserts the store holds only the seeded parent —
// a refusing guard must fire before CreateRun.
func assertNoRunMinted(t *testing.T, rr *recoverRepo) {
	t.Helper()
	rows, err := rr.ListRuns(context.Background(), run.ListRunsFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("runs = %d, want 1 (the parent only)", len(rows))
	}
}

// assertErrorCode decodes the OpenAPI error envelope and asserts the
// machine code.
func assertErrorCode(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != want {
		t.Errorf("error code = %q, want %q\n%s", env.Error.Code, want, w.Body.String())
	}
}

// assertErrorField decodes the error envelope and asserts the details.field
// value — the precise field name a validation_failed names.
func assertErrorField(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	var env struct {
		Error struct {
			Details struct {
				Field string `json:"field"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Details.Field != want {
		t.Errorf("error details.field = %q, want %q\n%s", env.Error.Details.Field, want, w.Body.String())
	}
}

// --- Drive next_action recording on the in-place recover path (#1271) -------

// newDriveDecompositionRecoverServer wires recoverRepo + the richer
// auditFake (which serves ListForRunByCategory over appended entries, so GET
// /v0/runs/{id} surfaces the drive next_action) + a real orchestrator + an
// artifact repo (loadApprovedPlanForRun's plan source), then seeds a failed
// category-B decomposition child with the given drive flag + runner kind.
func newDriveDecompositionRecoverServer(t *testing.T, driveEnabled bool, runnerKind string) (*Server, *recoverRepo, *auditFake, *run.Run, *run.Stage) {
	t.Helper()
	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	au := newAuditFake()
	art := newFakeArtifactRepo()
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		ArtifactRepo:       art,
		Orchestrator:       &orchestrator.Orchestrator{Runs: rr},
	})
	child, implStage := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))
	child.Drive = driveEnabled
	child.RunnerKind = runnerKind
	// LOCK runner_kind so the orchestrator's real local-park branch runs on the
	// recover re-drive: a resolved local run parks the reopened implement stage
	// in awaiting_host_dispatch (orchestrator.go), the host-spawnable state where
	// the run_implement_stage next_action is genuinely ready — not 'dispatched',
	// which the #1961 staleness guard would (correctly) suppress. Without this the
	// fake dispatched the stage while the recorded advance claimed a park.
	child.RunnerKindResolved = true
	return s, rr, au, child, implStage
}

// TestRecoverRun_Drive_LocalChild_ParksWithNextAction is the #1271 done-means
// cross-layer test for the in-place decomposition-child recover path: a
// recover of a drive-mode LOCAL child records a run_auto_advanced entry with
// rule recover_redispatch, parked=true, next_action.action=run_implement_stage,
// AND GET /v0/runs/{id} surfaces that same next_action on the authoritative
// REST run resource.
func TestRecoverRun_Drive_LocalChild_ParksWithNextAction(t *testing.T) {
	s, _, au, child, _ := newDriveDecompositionRecoverServer(t, true, run.RunnerKindLocal)

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	advances := reviseDriveAdvances(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %+v, want exactly 1", advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RuleRecoverRedispatch {
		t.Errorf("rule = %q, want recover_redispatch", adv.Rule)
	}
	if !adv.Parked {
		t.Error("parked = false, want true (local runner cannot be backend-dispatched, ADR-024)")
	}
	if adv.To != "implement:pending" {
		t.Errorf("to = %q, want implement:pending", adv.To)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "run_implement_stage" {
		t.Fatalf("next_action = %+v, want action run_implement_stage", adv.NextAction)
	}

	if resp := getRunNextAction(t, s, child.ID); resp.NextAction == nil || resp.NextAction.Action != "run_implement_stage" {
		t.Fatalf("GET /v0/runs/{id} next_action = %+v, want action run_implement_stage", resp.NextAction)
	}
}

// TestRecoverRun_Drive_GitHubActionsChild_Advances asserts the advancing arm:
// a recover of a drive-mode github_actions child records an advanced (not
// parked) run_auto_advanced entry to implement:dispatched — the
// orchestrator's workflow_dispatch edge IS the re-run, so no operator next
// action.
func TestRecoverRun_Drive_GitHubActionsChild_Advances(t *testing.T) {
	s, _, au, child, _ := newDriveDecompositionRecoverServer(t, true, run.RunnerKindGitHubActions)

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	advances := reviseDriveAdvances(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %+v, want exactly 1", advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RuleRecoverRedispatch {
		t.Errorf("rule = %q, want recover_redispatch", adv.Rule)
	}
	if adv.Parked {
		t.Error("parked = true, want false (github_actions auto-advances via workflow_dispatch)")
	}
	if adv.To != "implement:dispatched" {
		t.Errorf("to = %q, want implement:dispatched", adv.To)
	}
	if adv.NextAction != nil {
		t.Errorf("next_action = %+v, want nil (nothing for the operator to do)", adv.NextAction)
	}
}

// TestRecoverRun_NonDriveChild_RecordsNoDriveEntry exercises the guard
// branch: a recover of a NON-drive decomposition child records no
// run_auto_advanced entry (recordDriveDecompositionChildRecovery no-ops on
// !child.Drive).
func TestRecoverRun_NonDriveChild_RecordsNoDriveEntry(t *testing.T) {
	s, _, au, child, _ := newDriveDecompositionRecoverServer(t, false, run.RunnerKindLocal)

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if advances := reviseDriveAdvances(t, au); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none on a non-drive child", advances)
	}
}

// --- Inheriting the parent's APPROVED scope amendments (#1770) --------------

// seedDeniedAmendment seeds a DENIED amendment on (runID, stageID) so the
// inherit path's status filter (approved-only) can be exercised — a denied
// row must NOT be inherited.
func seedDeniedAmendment(t *testing.T, sa *fakeScopeAmendmentRepo, runID, stageID uuid.UUID, path string) {
	t.Helper()
	a, err := sa.Create(context.Background(), scopeamendment.CreateParams{
		RunID:   runID,
		StageID: stageID,
		Paths:   []scopeamendment.PathEntry{{Path: path, Operation: scopeamendment.OperationModify}},
		Reason:  "denied seam",
	})
	if err != nil {
		t.Fatalf("create denied amendment: %v", err)
	}
	if _, err := sa.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusDenied, Reason: "not needed", DecidedBy: "github:operator",
	}); err != nil {
		t.Fatalf("deny amendment: %v", err)
	}
}

// decodeInheritedAmendments reads the run's plan_reused_from
// inherited_amendments from the recorded audit appends.
func decodeInheritedAmendments(t *testing.T, au *recoverAuditRepo, runID uuid.UUID) []scopeamendment.PathEntry {
	t.Helper()
	for i := range au.appended {
		if au.appended[i].Category != CategoryPlanReusedFrom || au.appended[i].RunID != runID {
			continue
		}
		var payload struct {
			InheritedAmendments []scopeamendment.PathEntry `json:"inherited_amendments"`
		}
		if err := json.Unmarshal(au.appended[i].Payload, &payload); err != nil {
			t.Fatalf("decode plan_reused_from payload: %v", err)
		}
		return payload.InheritedAmendments
	}
	t.Fatalf("no plan_reused_from audit entry for run %s", runID)
	return nil
}

// TestRecoverRun_InheritsParentApprovedAmendments is the #1770 cross-boundary
// end-to-end test reproducing the #1741 shape. A recoverable parent's implement
// stage carries one APPROVED amendment (a coupled test) and one DENIED
// amendment. After POST /recover the recovery child must inherit ONLY the
// approved path — as a pre-approved amendment row on its OWN implement stage,
// on the plan_reused_from provenance, AND folded into the rendered child
// implement prompt's effective scope.files (crossing HTTP → persistence →
// prompt). The denied path must be absent everywhere.
func TestRecoverRun_InheritsParentApprovedAmendments(t *testing.T) {
	const plannedFile = "backend/internal/server/handlers.go"
	const approvedInherited = "backend/internal/server/cancel_test.go"
	const deniedPath = "backend/internal/server/never_inherited.go"

	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	art := newFakeArtifactRepo()

	parent, planStage, parentImplement := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	// The parent's approved plan artifact on its plan stage — the source the
	// child implement prompt walks to via ParentRunID.
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "recoverable plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: plannedFile, Operation: plan.FileOpModify}},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	// Parent implement stage: one APPROVED amendment (inherited) + one DENIED
	// (excluded).
	seedApprovedAmendment(t, sa, parent.ID, parentImplement.ID, approvedInherited)
	seedDeniedAmendment(t, sa, parent.ID, parentImplement.ID, deniedPath)

	au := &recoverAuditRepo{}
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		ArtifactRepo:       art,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := postRecover(t, s, parent.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode recover response: %v", err)
	}
	childStages, err := rr.ListStagesForRun(context.Background(), created.ID)
	if err != nil || len(childStages) != 1 {
		t.Fatalf("child stages = %v (err %v), want exactly one", childStages, err)
	}
	childImplement := childStages[0]

	// (a) exactly one inherited pre-approved amendment on the child implement
	// stage, carrying ONLY the approved path.
	childAmendments, err := sa.ListByRun(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list child amendments: %v", err)
	}
	if len(childAmendments) != 1 {
		t.Fatalf("child amendments = %d, want 1 (the inherited approved amendment)", len(childAmendments))
	}
	ia := childAmendments[0]
	if ia.StageID != childImplement.ID {
		t.Errorf("inherited amendment StageID = %s, want child implement %s", ia.StageID, childImplement.ID)
	}
	if ia.Status != scopeamendment.StatusApproved {
		t.Errorf("inherited amendment Status = %q, want approved", ia.Status)
	}
	if len(ia.Paths) != 1 || ia.Paths[0].Path != approvedInherited ||
		ia.Paths[0].Operation != scopeamendment.OperationModify {
		t.Errorf("inherited amendment Paths = %+v, want only %q (modify)", ia.Paths, approvedInherited)
	}
	// (b) the denied path is nowhere on the child.
	for _, pe := range ia.Paths {
		if pe.Path == deniedPath {
			t.Errorf("denied path %q was inherited; it must be excluded", deniedPath)
		}
	}

	// (c) plan_reused_from inherited_amendments carries exactly the approved path.
	inherited := decodeInheritedAmendments(t, au, created.ID)
	if len(inherited) != 1 || inherited[0].Path != approvedInherited {
		t.Errorf("provenance inherited_amendments = %+v, want only %q", inherited, approvedInherited)
	}

	// (d) the inherited path crosses HTTP → persistence → prompt: the child
	// implement prompt-render places it in scope.files alongside the parent
	// plan's file.
	req := httptest.NewRequest(http.MethodGet,
		"/v0/stages/"+childImplement.ID.String()+"/prompt-render", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt-render: %v", err)
	}
	got := make(map[string]bool, len(resp.ScopeFiles))
	for _, f := range resp.ScopeFiles {
		got[f.Path] = true
	}
	if !got[plannedFile] {
		t.Errorf("ScopeFiles missing the parent plan's %q; got %#v", plannedFile, resp.ScopeFiles)
	}
	if !got[approvedInherited] {
		t.Errorf("ScopeFiles missing the inherited approved amendment %q (inheritance fold broke); got %#v",
			approvedInherited, resp.ScopeFiles)
	}
	if got[deniedPath] {
		t.Errorf("ScopeFiles contains the denied path %q; a denied amendment must not be inherited", deniedPath)
	}
}

// seedPendingAmendmentRow files a PENDING amendment (never decided) on
// (runID, stageID) carrying path, and returns its id.
func seedPendingAmendmentRow(t *testing.T, sa *fakeScopeAmendmentRepo, runID, stageID uuid.UUID, path string) uuid.UUID {
	t.Helper()
	a, err := sa.Create(context.Background(), scopeamendment.CreateParams{
		RunID:   runID,
		StageID: stageID,
		Paths:   []scopeamendment.PathEntry{{Path: path, Operation: scopeamendment.OperationModify}},
		Reason:  "pending seam",
	})
	if err != nil {
		t.Fatalf("create pending amendment: %v", err)
	}
	return a.ID
}

// promptRenderScopePaths GETs the stage's prompt-render and returns the set of
// effective scope.files paths the rendered implement prompt carries.
func promptRenderScopePaths(t *testing.T, s *Server, stageID uuid.UUID) map[string]bool {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt-render: %v", err)
	}
	got := make(map[string]bool, len(resp.ScopeFiles))
	for _, f := range resp.ScopeFiles {
		got[f.Path] = true
	}
	return got
}

// TestRecoverRun_UndecidedThenApprovedParentAmendmentInheritedOnResume pins the
// server half of the category-B recovery text the runner emits (#5403). A
// category-B-failed parent keeps its undecided amendments decidable; the
// operator approves ONE through the real decide route
// (fishhawk_decide_scope_amendment's handler) and leaves the other pending,
// then resumes with an EMPTY body (no add_scope_files). The recovery child must
// carry exactly the approved path on its OWN implement stage — folded into its
// prompt scope — and must NOT inherit the still-pending sibling, which is why the
// runner text says to decide BEFORE resuming and need not tell the operator to
// re-name an approved path in add_scope_files.
//
// The decide-returns-200 assertion is a HANDLER check against the fake
// repository (the route accepts a decision on a failed run's pending row); it
// is not the #4127 lapse pin — the lapse rule (failed does not lapse) lives in
// scopeamendment.StageStateLapses / RunStateLapses and is pinned in that
// package.
func TestRecoverRun_UndecidedThenApprovedParentAmendmentInheritedOnResume(t *testing.T) {
	const plannedFile = "backend/internal/server/handlers.go"
	const approvedPath = "backend/internal/server/cancel_test.go"
	const pendingPath = "backend/internal/server/still_pending.go"

	rr := newRecoverRepo()
	sa := newFakeScopeAmendmentRepo()
	art := newFakeArtifactRepo()

	parent, planStage, parentImplement := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "recoverable plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: plannedFile, Operation: plan.FileOpModify}},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	// Two amendments the failed implement stage left UNDECIDED.
	approveID := seedPendingAmendmentRow(t, sa, parent.ID, parentImplement.ID, approvedPath)
	pendingID := seedPendingAmendmentRow(t, sa, parent.ID, parentImplement.ID, pendingPath)

	au := &recoverAuditRepo{}
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		ArtifactRepo:       art,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	// (a) the operator approves ONE through the real decide route; the other
	// stays pending.
	dw := postDecision(t, s, parent.ID, approveID, `{"decision":"approve","reason":"coupled seam"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") })
	if dw.Code != http.StatusOK {
		t.Fatalf("decide status = %d, want 200 (a failed parent keeps its undecided row decidable):\n%s", dw.Code, dw.Body.String())
	}
	if pend, _ := sa.GetByID(context.Background(), pendingID); pend.Status != scopeamendment.StatusPending {
		t.Fatalf("sibling status = %q after approving the other, want pending", pend.Status)
	}

	// Resume with an EMPTY body: no add_scope_files.
	w := postRecover(t, s, parent.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode recover response: %v", err)
	}
	childStages, err := rr.ListStagesForRun(context.Background(), created.ID)
	if err != nil || len(childStages) != 1 {
		t.Fatalf("child stages = %v (err %v), want exactly one", childStages, err)
	}
	childImplement := childStages[0]

	// (b) exactly one approved amendment on the child's OWN implement stage,
	// holding only the approved path — the pending sibling was not inherited.
	childAmendments, err := sa.ListByRun(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list child amendments: %v", err)
	}
	if len(childAmendments) != 1 {
		t.Fatalf("child amendments = %d, want 1 (the inherited approved amendment only)", len(childAmendments))
	}
	ca := childAmendments[0]
	if ca.StageID != childImplement.ID || ca.StageID == parentImplement.ID {
		t.Errorf("inherited amendment StageID = %s, want the child's own implement %s", ca.StageID, childImplement.ID)
	}
	if ca.Status != scopeamendment.StatusApproved {
		t.Errorf("inherited amendment Status = %q, want approved", ca.Status)
	}
	if len(ca.Paths) != 1 || ca.Paths[0].Path != approvedPath {
		t.Errorf("inherited amendment Paths = %+v, want only %q", ca.Paths, approvedPath)
	}

	// (c) provenance lists only the approved path.
	inherited := decodeInheritedAmendments(t, au, created.ID)
	if len(inherited) != 1 || inherited[0].Path != approvedPath {
		t.Errorf("provenance inherited_amendments = %+v, want only %q", inherited, approvedPath)
	}

	// (d) the approved path is folded into the child implement prompt's
	// effective scope.files with no add_scope_files; the pending sibling is not.
	got := promptRenderScopePaths(t, s, childImplement.ID)
	if !got[plannedFile] {
		t.Errorf("ScopeFiles missing the parent plan's %q; got %#v", plannedFile, got)
	}
	if !got[approvedPath] {
		t.Errorf("ScopeFiles missing the approved path %q (inheritance fold broke); got %#v", approvedPath, got)
	}
	if got[pendingPath] {
		t.Errorf("ScopeFiles contains the still-pending path %q; a pending amendment must not be folded or inherited", pendingPath)
	}

	// The still-pending sibling stays pending on the PARENT's stage: a
	// recovery run does not inherit it, so it must be decided before resuming.
	pend, _ := sa.GetByID(context.Background(), pendingID)
	if pend.Status != scopeamendment.StatusPending || pend.StageID != parentImplement.ID {
		t.Errorf("sibling = %q on stage %s, want still pending on the parent's implement %s",
			pend.Status, pend.StageID, parentImplement.ID)
	}
}

// TestRecoverRun_DecompositionChildInPlace_ApprovedAmendmentStillFolds pins the
// in-place half of the category-B recovery text (#5403). A decomposition child
// is re-driven on the SAME run and the SAME implement stage id, so an APPROVED
// amendment already on that stage still applies — no add_scope_files is needed
// and no second row is minted — and the re-rendered implement prompt's
// scope.files carries it (mergeApprovedScopeAmendments). A row left PENDING on
// the same stage stays pending on that same stage id after /recover: it is not
// folded, so the runner's undecided-amendment check would match it again on the
// re-drive and withhold the verify-fix reinvoke again, which is why the text
// says to decide BEFORE resuming.
func TestRecoverRun_DecompositionChildInPlace_ApprovedAmendmentStillFolds(t *testing.T) {
	const approvedPath = "docs/extra.md"
	const pendingPath = "backend/new.go"
	const plannedFile = "backend/internal/server/handlers.go"

	s, rr, sa, _, art := newDecompositionRecoverServer(t)
	s.promptIssueGetterOverride = &stubIssueGetter{}
	child, implStage := seedRecoverableDecompositionChild(t, rr, art, failureCat(run.FailureB))

	seedApprovedAmendment(t, sa, child.ID, implStage.ID, approvedPath)
	pendingID := seedPendingAmendmentRow(t, sa, child.ID, implStage.ID, pendingPath)

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Same run, same implement stage id, re-opened pending.
	if resp.ID != child.ID {
		t.Errorf("re-drive minted a new run %s, want in-place %s", resp.ID, child.ID)
	}
	stages, err := rr.ListStagesForRun(context.Background(), child.ID)
	if err != nil || len(stages) != 1 {
		t.Fatalf("child stages = %v (err %v), want the one implement stage", stages, err)
	}
	if stages[0].ID != implStage.ID {
		t.Errorf("implement stage id = %s, want unchanged %s", stages[0].ID, implStage.ID)
	}
	reopened, err := rr.GetStage(context.Background(), implStage.ID)
	if err != nil {
		t.Fatalf("get implement stage: %v", err)
	}
	if reopened.State != run.StageStatePending {
		t.Errorf("implement stage state = %q, want pending (re-opened)", reopened.State)
	}

	// The approved row is still approved on the SAME stage id and no second row
	// was minted for it; the seeded pending row is the only other row.
	rows, err := sa.ListByRun(context.Background(), child.ID)
	if err != nil {
		t.Fatalf("list amendments: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("amendments = %d, want 2 (the seeded approved + pending rows, nothing minted)", len(rows))
	}
	var approved, pending int
	for _, a := range rows {
		if a.StageID != implStage.ID {
			t.Errorf("amendment %s StageID = %s, want the unchanged implement stage %s", a.ID, a.StageID, implStage.ID)
		}
		switch a.Status {
		case scopeamendment.StatusApproved:
			approved++
			if len(a.Paths) != 1 || a.Paths[0].Path != approvedPath {
				t.Errorf("approved row Paths = %+v, want only %q", a.Paths, approvedPath)
			}
		case scopeamendment.StatusPending:
			pending++
		}
	}
	if approved != 1 || pending != 1 {
		t.Errorf("approved/pending rows = %d/%d, want 1/1", approved, pending)
	}

	// The seeded pending row is still pending on the same stage id.
	pend, err := sa.GetByID(context.Background(), pendingID)
	if err != nil {
		t.Fatalf("get pending amendment: %v", err)
	}
	if pend.Status != scopeamendment.StatusPending || pend.StageID != implStage.ID {
		t.Errorf("pending row = %q on stage %s, want still pending on %s", pend.Status, pend.StageID, implStage.ID)
	}

	// The approved path folds into the re-opened stage's prompt scope.files with
	// no add_scope_files; the pending path does not.
	got := promptRenderScopePaths(t, s, implStage.ID)
	if !got[plannedFile] {
		t.Errorf("ScopeFiles missing the parent plan's %q; got %#v", plannedFile, got)
	}
	if !got[approvedPath] {
		t.Errorf("ScopeFiles missing the approved path %q (mergeApprovedScopeAmendments fold broke); got %#v", approvedPath, got)
	}
	if got[pendingPath] {
		t.Errorf("ScopeFiles contains the still-pending path %q; a pending amendment must not be folded", pendingPath)
	}
}

// TestRecoverRun_InheritDedupsAgainstOperatorAddScopeFiles pins the dedup
// branch (#1770): when the operator's add_scope_files names the SAME path as an
// inherited approved amendment, exactly one amendment row is minted for that
// path (the operator row), and the provenance records it under added_paths, not
// twice.
func TestRecoverRun_InheritDedupsAgainstOperatorAddScopeFiles(t *testing.T) {
	const shared = "backend/internal/server/cancel_test.go"

	s, rr, sa, au := newRecoverServer(t)
	parent, _, parentImplement := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	seedApprovedAmendment(t, sa, parent.ID, parentImplement.ID, shared)

	w := postRecover(t, s, parent.ID.String(),
		`{"add_scope_files":[{"path":"`+shared+`"}],"reason":"operator also names the inherited path"}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Exactly one amendment row for the shared path — the operator row; the
	// inherit path deduped it out.
	childAmendments, err := sa.ListByRun(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list child amendments: %v", err)
	}
	rowsForShared := 0
	for _, a := range childAmendments {
		for _, pe := range a.Paths {
			if pe.Path == shared {
				rowsForShared++
			}
		}
	}
	if rowsForShared != 1 {
		t.Errorf("rows naming %q = %d, want exactly 1 (operator row; inherited deduped)", shared, rowsForShared)
	}

	// The provenance records it under added_paths (operator), NOT
	// inherited_amendments (deduped out).
	if inherited := decodeInheritedAmendments(t, au, created.ID); len(inherited) != 0 {
		t.Errorf("inherited_amendments = %+v, want empty (the shared path was deduped against add_scope_files)", inherited)
	}
}

// TestRecoverRun_InheritBestEffortOnParentListError pins the binding approval
// condition: a parent ListByRun error must NOT fail the recovery mint. Recovery
// proceeds with no inherited amendments and a warning is logged — a regression
// that hard-failed recovery on the amendment lookup would surface here.
func TestRecoverRun_InheritBestEffortOnParentListError(t *testing.T) {
	s, rr, sa, au := newRecoverServer(t)
	parent, _, parentImplement := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	// Seed an approved amendment that WOULD be inherited absent the error, so
	// the assertion that nothing was inherited is meaningful.
	seedApprovedAmendment(t, sa, parent.ID, parentImplement.ID, "backend/internal/server/cancel_test.go")
	// The inheritance step is the first (and only) ScopeAmendmentRepo.ListByRun
	// call in the new-child recover path, so failing call #1 fails exactly it.
	sa.failListOn = 1

	var logBuf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, nil))

	w := postRecover(t, s, parent.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("recover status = %d, want 201 (a parent ListByRun error must not fail the recover):\n%s",
			w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Recovery proceeded with NO inherited amendments.
	childAmendments, err := sa.ListByRun(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list child amendments: %v", err)
	}
	if len(childAmendments) != 0 {
		t.Errorf("child amendments = %d, want 0 (inheritance degraded on the list error)", len(childAmendments))
	}
	if inherited := decodeInheritedAmendments(t, au, created.ID); len(inherited) != 0 {
		t.Errorf("inherited_amendments = %+v, want empty (list error → no inheritance)", inherited)
	}
	// The best-effort branch logged a warning rather than failing.
	if !strings.Contains(logBuf.String(), "recover: list parent scope amendments for inheritance failed") {
		t.Errorf("expected a best-effort warning log, got:\n%s", logBuf.String())
	}
}

// --- E72.62 / #4081: decomposed-parent refusal -----------------------------

// seedDecomposedPlanParent mirrors seedPlanBearingParent but writes a
// standard_v1 plan artifact whose decomposition carries subPlans sub_plans —
// the shape orchestrator.fanoutIfDecomposed fans out from. The parent is
// otherwise fully eligible (cached spec declaring an implement stage, plan
// succeeded, implement failed category-B) and seeds NO decomposition children.
func seedDecomposedPlanParent(t *testing.T, rr *recoverRepo, art *fakeArtifactRepo, subPlans int) *run.Run {
	t.Helper()
	parent, planStage, implStage := seedRecoverableParent(rr, run.StageStateFailed, failureCat(run.FailureB))
	reason := "slice integration failed after 5 attempts: seeded"
	implStage.FailureReason = &reason
	d := &plan.Decomposition{Rationale: "too big for one implement timeout"}
	for i := 0; i < subPlans; i++ {
		d.SubPlans = append(d.SubPlans, plan.SubPlanSummary{
			Title:                      "slice " + string(rune('A'+i)),
			ScopeHint:                  "backend/internal/server",
			PredictedRuntimeMinutes:    30,
			PredictedRuntimeConfidence: plan.RuntimeConfidenceMedium,
		})
	}
	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		Summary:                    "decomposed plan",
		Verification:               plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		PredictedRuntimeMinutes:    90,
		RawPredictedRuntimeMinutes: 120,
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: "backend/internal/server/handlers.go", Operation: plan.FileOpModify}},
		},
		Decomposition: d,
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}
	return parent
}

// decomposedRefusalDetails decodes the resume_unsupported_decomposed details.
type decomposedRefusalDetails struct {
	RunID                string   `json:"run_id"`
	SubPlanCount         *int     `json:"sub_plan_count"`
	DecomposedChildCount *int     `json:"decomposed_child_count"`
	FailedChildRunIDs    []string `json:"failed_child_run_ids"`
	GateRuntimeMinutes   *int     `json:"gate_runtime_minutes"`
	NextActions          []string `json:"next_actions"`
}

func decodeDecomposedRefusal(t *testing.T, w *httptest.ResponseRecorder) decomposedRefusalDetails {
	t.Helper()
	var env struct {
		Error struct {
			Code    string                   `json:"code"`
			Details decomposedRefusalDetails `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != codeResumeUnsupportedDecomposed {
		t.Fatalf("error code = %q, want %q\n%s", env.Error.Code, codeResumeUnsupportedDecomposed, w.Body.String())
	}
	return env.Error.Details
}

// assertRestartNextActions pins that the refusal's next_actions name both
// restart verbs and the in-place child alternative.
func assertRestartNextActions(t *testing.T, got []string) {
	t.Helper()
	joined := strings.Join(got, "\n")
	for _, want := range []string{"fishhawk_start_campaign_item_run", "fishhawk_start_run", "fishhawk_resume_run"} {
		if !strings.Contains(joined, want) {
			t.Errorf("next_actions do not name %s:\n%s", want, joined)
		}
	}
}

func countPlanReusedFrom(au *recoverAuditRepo) int {
	n := 0
	for _, p := range au.appended {
		if p.Category == CategoryPlanReusedFrom {
			n++
		}
	}
	return n
}

// TestRecoverRun_DecomposedPlanRefused: an otherwise fully eligible top-level
// run whose approved plan carries two sub_plans (and NO children, so only the
// plan arm stands between the request and the mint) is refused 422
// resume_unsupported_decomposed, minting no run, folding no amendment and
// appending no plan_reused_from row.
func TestRecoverRun_DecomposedPlanRefused(t *testing.T) {
	s, rr, sa, au, art := newDecompositionRecoverServer(t)
	parent := seedDecomposedPlanParent(t, rr, art, 2)

	w := postRecover(t, s, parent.ID.String(),
		`{"add_scope_files":[{"path":"docs/extra.md"}],"reason":"try flat"}`, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	d := decodeDecomposedRefusal(t, w)
	if d.RunID != parent.ID.String() {
		t.Errorf("run_id = %q, want %s", d.RunID, parent.ID)
	}
	if d.SubPlanCount == nil || *d.SubPlanCount != 2 {
		t.Errorf("sub_plan_count = %v, want 2", d.SubPlanCount)
	}
	if d.DecomposedChildCount == nil || *d.DecomposedChildCount != 0 {
		t.Errorf("decomposed_child_count = %v, want 0", d.DecomposedChildCount)
	}
	if len(d.FailedChildRunIDs) != 0 {
		t.Errorf("failed_child_run_ids = %v, want absent (no children)", d.FailedChildRunIDs)
	}
	if d.GateRuntimeMinutes == nil || *d.GateRuntimeMinutes != 120 {
		t.Errorf("gate_runtime_minutes = %v, want 120 (the raw prediction)", d.GateRuntimeMinutes)
	}
	assertRestartNextActions(t, d.NextActions)
	if !reflect.DeepEqual(d.NextActions, decomposedRecoveryNextActions) {
		t.Errorf("next_actions = %v, want the fixed list %v", d.NextActions, decomposedRecoveryNextActions)
	}
	assertNoRunMinted(t, rr)
	if n := len(sa.rows); n != 0 {
		t.Errorf("scope-amendment rows = %d, want 0 (refusal precedes the fold)", n)
	}
	if n := countPlanReusedFrom(au); n != 0 {
		t.Errorf("plan_reused_from appends = %d, want 0", n)
	}
}

// TestRecoverRun_RecoveryOfDecomposedRecoveryRefused: the 3c0e224b shape — a
// flat recovery child of a decomposed parent (no plan stage, no children of
// its own, implement failed category-B). Only the PARENT-WALKED plan's
// decomposition can trip the refusal; without it the recovery-of-recovery path
// would mint a grandchild.
func TestRecoverRun_RecoveryOfDecomposedRecoveryRefused(t *testing.T) {
	s, rr, _, au, art := newDecompositionRecoverServer(t)
	original := seedDecomposedPlanParent(t, rr, art, 3)

	child := rr.seedRun()
	child.WorkflowID = "feature_change"
	child.WorkflowSpec = []byte(gatedSpecYAML)
	child.State = run.StateFailed
	oid := original.ID
	child.ParentRunID = &oid
	childImpl := rr.seedStage(child.ID, 0, run.StageStateFailed)
	childImpl.Type = run.StageTypeImplement
	childImpl.FailureCategory = failureCat(run.FailureB)

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	d := decodeDecomposedRefusal(t, w)
	if d.SubPlanCount == nil || *d.SubPlanCount != 3 {
		t.Errorf("sub_plan_count = %v, want 3 (from the parent-walked plan)", d.SubPlanCount)
	}
	if d.DecomposedChildCount == nil || *d.DecomposedChildCount != 0 {
		t.Errorf("decomposed_child_count = %v, want 0", d.DecomposedChildCount)
	}
	rows, err := rr.ListRuns(context.Background(), run.ListRunsFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("runs = %d, want 2 (original + the flat child; no grandchild minted)", len(rows))
	}
	if n := countPlanReusedFrom(au); n != 0 {
		t.Errorf("plan_reused_from appends = %d, want 0", n)
	}
}

// TestRecoverRun_DecomposedChildrenRefusedWithoutPlanDecomposition: the plan
// carries NO decomposition, so the children arm is the only guard — one failed
// decomposition child of the target is enough to refuse.
func TestRecoverRun_DecomposedChildrenRefusedWithoutPlanDecomposition(t *testing.T) {
	s, rr, _, _, art := newDecompositionRecoverServer(t)
	parent := seedPlanBearingParent(t, rr, art)

	slice := rr.seedRun()
	slice.State = run.StateFailed
	pid := parent.ID
	slice.ParentRunID = &pid
	slice.DecomposedFrom = &pid

	w := postRecover(t, s, parent.ID.String(), `{}`, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	d := decodeDecomposedRefusal(t, w)
	if d.SubPlanCount == nil || *d.SubPlanCount != 0 {
		t.Errorf("sub_plan_count = %v, want 0", d.SubPlanCount)
	}
	if d.DecomposedChildCount == nil || *d.DecomposedChildCount != 1 {
		t.Errorf("decomposed_child_count = %v, want 1", d.DecomposedChildCount)
	}
	if !reflect.DeepEqual(d.FailedChildRunIDs, []string{slice.ID.String()}) {
		t.Errorf("failed_child_run_ids = %v, want [%s]", d.FailedChildRunIDs, slice.ID)
	}
	rows, err := rr.ListRuns(context.Background(), run.ListRunsFilter{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("runs = %d, want 2 (parent + its slice; nothing minted)", len(rows))
	}
}

// TestRecoverRun_DecomposedChildLookupErrorFailsClosed: on an eligible
// NON-decomposed parent, a failed children lookup refuses 500 and mints
// nothing — the plan arm cannot refuse it, so a swallowed error would mint.
// ListRuns is reached on this path only by the children lookup.
func TestRecoverRun_DecomposedChildLookupErrorFailsClosed(t *testing.T) {
	s, rr, _, au, art := newDecompositionRecoverServer(t)
	parent := seedPlanBearingParent(t, rr, art)
	const causeSentinel = "children-list-boom-4081"
	rr.listRunsErr = errors.New(causeSentinel)

	w := postRecover(t, s, parent.ID.String(), `{}`, nil)
	rr.listRunsErr = nil
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	assertErrorCode(t, w, "internal_error")
	if strings.Contains(w.Body.String(), causeSentinel) {
		t.Errorf("raw cause leaked to the caller:\n%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "refusing rather than minting a flat recovery run") {
		t.Errorf("body does not carry the fail-closed message:\n%s", w.Body.String())
	}
	assertNoRunMinted(t, rr)
	if n := countPlanReusedFrom(au); n != 0 {
		t.Errorf("plan_reused_from appends = %d, want 0", n)
	}
}

// TestRecoverRun_DecompositionChildInPlace_DecomposedParentPlanStillRedrives:
// a decomposition child whose parent-walked plan IS decomposed still
// re-drives IN PLACE — the refusal lives on the top-level branch only.
func TestRecoverRun_DecompositionChildInPlace_DecomposedParentPlanStillRedrives(t *testing.T) {
	s, rr, _, _, art := newDecompositionRecoverServer(t)
	parent := seedDecomposedPlanParent(t, rr, art, 2)

	child := rr.seedRun()
	child.WorkflowID = "feature_change"
	child.WorkflowSpec = []byte(gatedSpecYAML)
	child.State = run.StateFailed
	pid := parent.ID
	child.ParentRunID = &pid
	child.DecomposedFrom = &pid
	impl := rr.seedStage(child.ID, 0, run.StageStateFailed)
	impl.Type = run.StageTypeImplement
	impl.FailureCategory = failureCat(run.FailureB)

	w := postRecover(t, s, child.ID.String(), `{}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (in-place re-drive):\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ID != child.ID {
		t.Errorf("recovered run id = %s, want the SAME child id %s", resp.ID, child.ID)
	}
}

// TestRecoverRun_IneligibleDecomposedRunStaysNotEligible pins the ordering:
// the refusal sits AFTER the eligibility gate, so a decomposed run whose
// implement failed category-C keeps the recovery_not_eligible answer.
func TestRecoverRun_IneligibleDecomposedRunStaysNotEligible(t *testing.T) {
	s, rr, _, _, art := newDecompositionRecoverServer(t)
	parent := seedDecomposedPlanParent(t, rr, art, 2)
	// Flip the LIVE seeded implement stage to category-C (ListStagesForRun
	// hands out copies, so mutate the stored pointer).
	rr.mu.Lock()
	for _, st := range rr.stagesByRunID[parent.ID] {
		if st.Type == run.StageTypeImplement {
			st.FailureCategory = failureCat(run.FailureC)
		}
	}
	rr.mu.Unlock()

	w := postRecover(t, s, parent.ID.String(), `{}`, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	assertErrorCode(t, w, "recovery_not_eligible")
	assertNoRunMinted(t, rr)
}

// --- #4798: slice ownership on the in-place decomposition-child recovery ------

// failNthListArtifactRepo fails only the Nth ListForStage call. The eligibility
// block's plan read comes first, so a global listErr would be masked by its 500.
type failNthListArtifactRepo struct {
	*fakeArtifactRepo
	n     int
	calls int
	err   error
}

func (f *failNthListArtifactRepo) ListForStage(ctx context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	f.calls++
	if f.calls == f.n {
		return nil, f.err
	}
	return f.fakeArtifactRepo.ListForStage(ctx, stageID)
}

// failRefusedAuditRepo fails only scope_amendment_refused appends.
type failRefusedAuditRepo struct {
	*recoverAuditRepo
}

func (a *failRefusedAuditRepo) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryScopeAmendmentRefused {
		return nil, errors.New("refused append offline")
	}
	return a.recoverAuditRepo.AppendChained(ctx, p)
}

// resumeOwnershipFixture is the resume contract's fixture: slice 0 {docs/a.md},
// slice 1 {docs/b.md}, slice 2 {pkg/c.go} depends_on [0], one minted child per
// slice, requester child 2 failed category-B, child 0 succeeded.
type resumeOwnershipFixture struct {
	s         *Server
	rr        *recoverRepo
	sa        *fakeScopeAmendmentRepo
	au        *recoverAuditRepo
	art       *fakeArtifactRepo
	planStage *run.Stage
	child     *run.Run
	impl      *run.Stage
	siblings  map[int]*run.Run
}

func newResumeOwnershipFixture(t *testing.T) *resumeOwnershipFixture {
	t.Helper()
	s, rr, sa, au, art := newDecompositionRecoverServer(t)
	parent := rr.seedRun()
	parent.WorkflowID = "feature_change"
	parent.WorkflowSpec = []byte(gatedSpecYAML)
	f := &resumeOwnershipFixture{s: s, rr: rr, sa: sa, au: au, art: art, siblings: map[int]*run.Run{}}
	f.planStage = rr.seedStage(parent.ID, 0, run.StageStateSucceeded)
	f.seedPlan(t, &plan.Decomposition{Rationale: "split", SubPlans: ownershipSlices(
		ownSpec{files: []string{"docs/a.md"}},
		ownSpec{files: []string{"docs/b.md"}},
		ownSpec{files: []string{"pkg/c.go"}, deps: []int{0}},
	)})
	pid := parent.ID
	for i := 0; i < 3; i++ {
		idx := i
		c := rr.seedRun()
		c.WorkflowID = "feature_change"
		c.WorkflowSpec = []byte(gatedSpecYAML)
		c.ParentRunID = &pid
		c.DecomposedFrom = &pid
		c.SliceIndex = &idx
		f.siblings[i] = c
	}
	f.siblings[0].State = run.StateSucceeded
	f.child = f.siblings[2]
	f.child.State = run.StateFailed
	f.impl = rr.seedStage(f.child.ID, 0, run.StageStateFailed)
	f.impl.Type = run.StageTypeImplement
	f.impl.FailureCategory = failureCat(run.FailureB)
	return f
}

// seedPlan replaces the parent's approved plan; a nil decomposition is a flat plan.
func (f *resumeOwnershipFixture) seedPlan(t *testing.T, d *plan.Decomposition) {
	t.Helper()
	f.art.all = nil
	body, err := json.Marshal(&plan.Plan{
		PlanVersion: "standard_v1", Summary: "s",
		Verification:  plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Decomposition: d,
	})
	if err != nil {
		t.Fatal(err)
	}
	sv := "standard_v1"
	if _, err := f.art.Create(context.Background(), artifact.CreateParams{
		StageID: f.planStage.ID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: body,
	}); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
}

func (f *resumeOwnershipFixture) post(t *testing.T, paths ...string) *httptest.ResponseRecorder {
	t.Helper()
	entries := make([]string, 0, len(paths))
	for _, p := range paths {
		entries = append(entries, `{"path":"`+p+`"}`)
	}
	body := `{"reason":"resume the failed slice"}`
	if len(paths) > 0 {
		body = `{"reason":"resume the failed slice","add_scope_files":[` + strings.Join(entries, ",") + `]}`
	}
	return postRecover(t, f.s, f.child.ID.String(), body, nil)
}

// assertNothingWritten reads COMMITTED state: the child run and implement stage
// are STILL failed, so RedriveChild did not take effect even if a status matched;
// no amendment row of any status; no plan_reused_from.
func (f *resumeOwnershipFixture) assertNothingWritten(t *testing.T) {
	t.Helper()
	gotRun, err := f.rr.GetRun(context.Background(), f.child.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if gotRun.State != run.StateFailed {
		t.Errorf("child run state = %q, want still failed", gotRun.State)
	}
	gotStage, err := f.rr.GetStage(context.Background(), f.impl.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if gotStage.State != run.StageStateFailed {
		t.Errorf("implement stage state = %q, want still failed", gotStage.State)
	}
	rows, err := f.sa.ListByRun(context.Background(), f.child.ID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("%d amendment row(s) of any status, want 0", len(rows))
	}
	if n := countPlanReusedFrom(f.au); n != 0 {
		t.Errorf("%d plan_reused_from entries, want 0", n)
	}
}

// assertReopened is the admit contract: 201, the child re-opened and, with paths,
// one approved row on the existing stage.
func (f *resumeOwnershipFixture) assertReopened(t *testing.T, w *httptest.ResponseRecorder, wantRows int) {
	t.Helper()
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	got, err := f.rr.GetStage(context.Background(), f.impl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != run.StageStatePending {
		t.Errorf("implement stage state = %q, want pending", got.State)
	}
	rows, err := f.sa.ListByRun(context.Background(), f.child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != wantRows {
		t.Fatalf("%d amendment rows, want %d", len(rows), wantRows)
	}
	for _, a := range rows {
		if a.Status != scopeamendment.StatusApproved {
			t.Errorf("amendment status = %q, want approved", a.Status)
		}
	}
	for _, e := range f.au.appended {
		if e.Category == CategoryScopeAmendmentRefused {
			t.Errorf("a scope_amendment_refused row on an admitted resume: %s", e.Payload)
		}
	}
}

// assertResumeRefused pins the 409: owner, child run id, remedy, retryable false
// and exactly one refused row with phase resume, actor user and the request
// phase's payload keys.
func (f *resumeOwnershipFixture) assertResumeRefused(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	assertErrorCode(t, w, errCodeAmendmentPathOwnedBySibling)
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	d := env.Error.Details
	conflicts, _ := d["conflicts"].([]any)
	if len(conflicts) == 0 {
		t.Fatalf("details.conflicts empty: %v", d)
	}
	first, _ := conflicts[0].(map[string]any)
	if first["owning_slice"] != float64(1) || first["owning_child_run_id"] != f.siblings[1].ID.String() {
		t.Errorf("conflicts[0] = %v, want slice 1 and child %s", first, f.siblings[1].ID)
	}
	if remedy, _ := d["remedy"].(string); !strings.Contains(remedy, "still failed") {
		t.Errorf("details.remedy = %q, want the resume remedy", remedy)
	}
	if d["retryable"] != false {
		t.Errorf("details.retryable = %v, want false", d["retryable"])
	}
	var refused []audit.ChainAppendParams
	for _, e := range f.au.appended {
		if e.Category == CategoryScopeAmendmentRefused {
			refused = append(refused, e)
		}
	}
	if len(refused) != 1 {
		t.Fatalf("%d scope_amendment_refused rows, want exactly 1", len(refused))
	}
	var payload map[string]any
	if err := json.Unmarshal(refused[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["phase"] != sliceOwnershipPhaseResume {
		t.Errorf("phase = %v, want %s", payload["phase"], sliceOwnershipPhaseResume)
	}
	if refused[0].ActorKind == nil || *refused[0].ActorKind != audit.ActorUser {
		t.Errorf("actor = %v, want user", refused[0].ActorKind)
	}
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"paths", "phase", "reason", "slice_ownership"}) {
		t.Errorf("payload keys = %v", keys)
	}
	f.assertNothingWritten(t)
}

// assertCheckFailed pins the fail-closed 500 with its retryability and reason.
func (f *resumeOwnershipFixture) assertCheckFailed(t *testing.T, w *httptest.ResponseRecorder, reason string, retryable bool) {
	t.Helper()
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	assertErrorCode(t, w, errCodeSliceOwnershipCheckFailed)
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Error.Details["reason"] != reason || env.Error.Details["retryable"] != retryable {
		t.Errorf("details = %v, want reason %s retryable %v", env.Error.Details, reason, retryable)
	}
	if remedy, _ := env.Error.Details["remedy"].(string); remedy == "" {
		t.Errorf("details.remedy is empty: %v", env.Error.Details)
	}
	f.assertNothingWritten(t)
}

// TestRecoverRun_DecompositionChild_SliceOwnership is the resume half of the #4798
// contract. Resume applies the STRUCTURAL #4679 rule and does not check delivery:
// ancestor_state_not_read_on_resume pins that so the residual stays visible.
func TestRecoverRun_DecompositionChild_SliceOwnership(t *testing.T) {
	t.Run("non_ancestor_path_refused", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.assertResumeRefused(t, f.post(t, "docs/b.md"))
	})
	t.Run("mixed_set_refused_whole", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.assertResumeRefused(t, f.post(t, "docs/a.md", "docs/b.md"))
	})
	t.Run("ancestor_path_allowed", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.assertReopened(t, f.post(t, "docs/a.md"), 1)
	})
	t.Run("ancestor_state_not_read_on_resume", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.siblings[0].State = run.StateRunning
		f.assertReopened(t, f.post(t, "docs/a.md"), 1)
	})
	t.Run("own_slice_path_allowed", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.assertReopened(t, f.post(t, "pkg/c.go"), 1)
	})
	t.Run("undeclared_path_allowed", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.assertReopened(t, f.post(t, "docs/nobody.md"), 1)
	})
	t.Run("initial_plan_read_is_internal_error", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		const cause = "first plan read offline sentinel"
		f.art.listErr = errors.New(cause)
		w := f.post(t, "docs/a.md")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "internal_error")
		if strings.Contains(w.Body.String(), cause) {
			t.Errorf("raw cause in the body: %s", w.Body.String())
		}
		f.assertNothingWritten(t)
	})
	t.Run("later_plan_read_error_fails_closed", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		const cause = "second plan read offline sentinel"
		var logBuf bytes.Buffer
		f.s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		f.s.cfg.ArtifactRepo = &failNthListArtifactRepo{fakeArtifactRepo: f.art, n: 2, err: errors.New(cause)}
		w := f.post(t, "docs/a.md")
		f.assertCheckFailed(t, w, "parent_plan_unreadable", true)
		if strings.Contains(w.Body.String(), cause) {
			t.Errorf("raw cause in the body: %s", w.Body.String())
		}
		if !strings.Contains(soleLogRecord(t, &logBuf, "http error response")["cause"].(string), cause) {
			t.Errorf("the log record must carry the cause: %s", logBuf.String())
		}
	})
	t.Run("later_read_error_without_add_scope_files", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.s.cfg.ArtifactRepo = &failNthListArtifactRepo{fakeArtifactRepo: f.art, n: 2, err: errors.New("never reached")}
		f.assertReopened(t, f.post(t), 0)
	})
	t.Run("plan_missing_not_eligible", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.art.all = nil
		w := f.post(t, "docs/a.md")
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_not_eligible")
		f.assertNothingWritten(t)
	})
	t.Run("nil_artifact_repo_not_eligible", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.s.cfg.ArtifactRepo = nil
		w := f.post(t, "docs/a.md")
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, "recovery_not_eligible")
		f.assertNothingWritten(t)
	})
	t.Run("plan_absent_fails_closed_no_decomposition", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.seedPlan(t, nil)
		f.assertCheckFailed(t, f.post(t, "docs/a.md"), "decomposition_absent", false)
	})
	t.Run("plan_absent_fails_closed_nil_slice_index", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.child.SliceIndex = nil
		f.assertCheckFailed(t, f.post(t, "docs/a.md"), "decomposition_absent", false)
	})
	t.Run("plan_absent_fails_closed_slice_out_of_range", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		idx := 99
		f.child.SliceIndex = &idx
		f.assertCheckFailed(t, f.post(t, "docs/a.md"), "decomposition_absent", false)
	})
	t.Run("refusal_audit_append_failure_still_refused", func(t *testing.T) {
		f := newResumeOwnershipFixture(t)
		f.s.cfg.AuditRepo = &failRefusedAuditRepo{recoverAuditRepo: f.au}
		w := f.post(t, "docs/b.md")
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertErrorCode(t, w, errCodeAmendmentPathOwnedBySibling)
		f.assertNothingWritten(t)
	})
}

// bindFailRecoverAudit fails only the run_budget_override_bound append.
type bindFailRecoverAudit struct{ *recoverAuditRepo }

func (a bindFailRecoverAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryRunBudgetOverrideBound {
		return nil, errors.New("injected bind append failure")
	}
	return a.recoverAuditRepo.AppendChained(ctx, p)
}

// TestRecoverRun_BlockingBudget_Override_BindsRecoveryRun (D3): an
// override-admitted recovery binds the grant to the RECOVERY run's own chain
// (it never inherits its parent's exemption, ruling C2).
func TestRecoverRun_BlockingBudget_Override_BindsRecoveryRun(t *testing.T) {
	s, rr, au := newRecoverBudgetServer(t, 100)
	parent, _, _ := seedRecoverableParent(rr.recoverRepo, run.StageStateFailed, failureCat(run.FailureB))
	parent.WorkflowSpec = []byte(recoverBudgetSpecYAML)

	w := postRecover(t, s, parent.ID.String(), `{"budget_override":true}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range au.appended {
		if p.Category == CategoryRunBudgetOverrideBound {
			if p.RunID != resp.ID {
				t.Errorf("binding appended to run %s, want the recovery run %s", p.RunID, resp.ID)
			}
			var pl budgetOverrideBoundPayload
			_ = json.Unmarshal(p.Payload, &pl)
			if pl.AdmittedVia != "recover" {
				t.Errorf("admitted_via = %q, want recover", pl.AdmittedVia)
			}
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%s appends = %d, want 1", CategoryRunBudgetOverrideBound, n)
	}
	if resp.BudgetOverrideBinding == nil || !resp.BudgetOverrideBinding.Recorded {
		t.Errorf("budget_override_binding = %+v, want recorded:true", resp.BudgetOverrideBinding)
	}
}

// TestRecoverRun_BindingAppendFails_Surfaced (D3, C5a).
func TestRecoverRun_BindingAppendFails_Surfaced(t *testing.T) {
	rr := &budgetRecoverRepo{recoverRepo: newRecoverRepo(), spent: 100}
	au := &recoverAuditRepo{}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, ScopeAmendmentRepo: newFakeScopeAmendmentRepo(), AuditRepo: bindFailRecoverAudit{au}})
	parent, _, _ := seedRecoverableParent(rr.recoverRepo, run.StageStateFailed, failureCat(run.FailureB))
	parent.WorkflowSpec = []byte(recoverBudgetSpecYAML)

	w := postRecover(t, s, parent.ID.String(), `{"budget_override":true}`, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if b := resp.BudgetOverrideBinding; b == nil || b.Recorded || !strings.Contains(b.Remedy, "fishhawk_dispatch_stage") {
		t.Fatalf("budget_override_binding = %+v, want recorded:false with the remedy", b)
	}
}
