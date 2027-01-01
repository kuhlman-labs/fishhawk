package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// fakeScopeAmendmentRepo is an in-memory scopeamendment.Repository
// for handler tests. Mirrors the production postgres semantics the
// handlers rely on: status-blind CountByStage, pending-only Decide.
type fakeScopeAmendmentRepo struct {
	mu    sync.Mutex
	rows  map[uuid.UUID]*scopeamendment.Amendment
	order []uuid.UUID
	// listCalls counts ListByRun invocations; when failListOn > 0 the
	// call whose 1-based index equals it returns a transient error, so a
	// test can fail a SPECIFIC poll re-list (e.g. the first ?wait ticker)
	// while the handler's initial list succeeds.
	listCalls  int
	failListOn int
	// createErr, when set, makes Create return it (after path validation), so a
	// test can drive the createApprovedScopeAmendment DB-failure branch in
	// recover.go (E67.15 / #2587). Zero value nil leaves Create unchanged, so
	// every existing test is unaffected.
	createErr error
}

func newFakeScopeAmendmentRepo() *fakeScopeAmendmentRepo {
	return &fakeScopeAmendmentRepo{rows: map[uuid.UUID]*scopeamendment.Amendment{}}
}

func (f *fakeScopeAmendmentRepo) Create(_ context.Context, p scopeamendment.CreateParams) (*scopeamendment.Amendment, error) {
	paths, err := scopeamendment.ValidatePaths(p.Paths)
	if err != nil {
		return nil, err
	}
	if f.createErr != nil {
		// A post-validation failure (a DB error), distinct from the path-validation
		// error above — the branch a recover.go DB-cause test drives.
		return nil, f.createErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a := &scopeamendment.Amendment{
		ID:          uuid.New(),
		RunID:       p.RunID,
		StageID:     p.StageID,
		Paths:       paths,
		Reason:      p.Reason,
		Status:      scopeamendment.StatusPending,
		RequestedAt: time.Now().UTC(),
	}
	f.rows[a.ID] = a
	f.order = append(f.order, a.ID)
	return a, nil
}

func (f *fakeScopeAmendmentRepo) GetByID(_ context.Context, id uuid.UUID) (*scopeamendment.Amendment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.rows[id]
	if !ok {
		return nil, scopeamendment.ErrNotFound
	}
	cp := *a
	return &cp, nil
}

func (f *fakeScopeAmendmentRepo) ListByRun(_ context.Context, runID uuid.UUID) ([]*scopeamendment.Amendment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.failListOn > 0 && f.listCalls == f.failListOn {
		return nil, errors.New("transient list failure")
	}
	var out []*scopeamendment.Amendment
	for _, id := range f.order {
		if a := f.rows[id]; a.RunID == runID {
			cp := *a
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeScopeAmendmentRepo) CountByStage(_ context.Context, stageID uuid.UUID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.rows {
		if a.StageID == stageID {
			n++
		}
	}
	return n, nil
}

func (f *fakeScopeAmendmentRepo) Decide(_ context.Context, p scopeamendment.DecideParams) (*scopeamendment.Amendment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.rows[p.ID]
	if !ok {
		return nil, scopeamendment.ErrNotFound
	}
	if a.Status == scopeamendment.StatusLapsed {
		return nil, scopeamendment.ErrLapsed
	}
	if a.Status != scopeamendment.StatusPending {
		return nil, scopeamendment.ErrAlreadyDecided
	}
	now := time.Now().UTC()
	reason := p.Reason
	decidedBy := p.DecidedBy
	a.Status = p.Status
	a.DecisionReason = &reason
	a.DecidedBy = &decidedBy
	a.DecidedAt = &now
	cp := *a
	return &cp, nil
}

// lapse mirrors the #4127 lapse: a pending row moves to lapsed with
// decided_at set, decided_by nil and decision_reason naming the trigger.
func (f *fakeScopeAmendmentRepo) lapse(t *testing.T, id uuid.UUID, trigger string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.rows[id]
	if !ok || a.Status != scopeamendment.StatusPending {
		t.Fatalf("lapse(%s): row missing or not pending", id)
	}
	now := time.Now().UTC()
	reason := "lapsed undecided: " + trigger + " before an operator decision"
	a.Status = scopeamendment.StatusLapsed
	a.DecisionReason = &reason
	a.DecidedAt = &now
}

var _ scopeamendment.Repository = (*fakeScopeAmendmentRepo)(nil)

// scopeAmendmentServer wires a server with a run + an executing
// implement stage and the fakes the three handlers need.
func scopeAmendmentServer(t *testing.T) (*Server, *orchestratorRepo, *fakeScopeAmendmentRepo, *auditCapture, *run.Run, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 2, run.StageStateRunning)
	stage.Type = run.StageTypeImplement
	sa := newFakeScopeAmendmentRepo()
	au := &auditCapture{}
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
	})
	return s, rr, sa, au, runRow, stage
}

// withRunBoundIdentity injects an MCP run-bound identity with the
// given scopes into req's context.
func withRunBoundIdentity(req *http.Request, runID uuid.UUID, scopes ...string) *http.Request {
	id := Identity{
		Subject: "mcp:run:" + runID.String(),
		TokenID: "tok-mcp-test",
		Scopes:  scopes,
	}
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
}

// withOperatorIdentity injects an operator (non-run-bound) token
// identity with the given scopes.
func withOperatorIdentity(req *http.Request, scopes ...string) *http.Request {
	id := Identity{
		Subject: "github:operator",
		TokenID: "tok-operator-test",
		Scopes:  scopes,
	}
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
}

func postAmendment(t *testing.T, s *Server, pathRunID uuid.UUID, body string, decorate func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+pathRunID.String()+"/scope-amendments", strings.NewReader(body))
	req.SetPathValue("run_id", pathRunID.String())
	if decorate != nil {
		req = decorate(req)
	}
	w := httptest.NewRecorder()
	s.handleRequestScopeAmendment(w, req)
	return w
}

func getAmendments(t *testing.T, s *Server, pathRunID uuid.UUID, decorate func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		"/v0/runs/"+pathRunID.String()+"/scope-amendments", nil)
	req.SetPathValue("run_id", pathRunID.String())
	if decorate != nil {
		req = decorate(req)
	}
	w := httptest.NewRecorder()
	s.handleListScopeAmendments(w, req)
	return w
}

// getAmendmentsWait drives the list handler with a ?wait=<seconds>
// query param so the #1035 long-poll path is exercised.
func getAmendmentsWait(t *testing.T, s *Server, pathRunID uuid.UUID, waitSeconds int, decorate func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		"/v0/runs/"+pathRunID.String()+"/scope-amendments?wait="+strconv.Itoa(waitSeconds), nil)
	req.SetPathValue("run_id", pathRunID.String())
	if decorate != nil {
		req = decorate(req)
	}
	w := httptest.NewRecorder()
	s.handleListScopeAmendments(w, req)
	return w
}

func postDecision(t *testing.T, s *Server, pathRunID, amendmentID uuid.UUID, body string, decorate func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+pathRunID.String()+"/scope-amendments/"+amendmentID.String()+"/decision",
		strings.NewReader(body))
	req.SetPathValue("run_id", pathRunID.String())
	req.SetPathValue("amendment_id", amendmentID.String())
	if decorate != nil {
		req = decorate(req)
	}
	w := httptest.NewRecorder()
	s.handleDecideScopeAmendment(w, req)
	return w
}

const validAmendmentBody = `{"paths":[{"path":"backend/internal/server/extra.go","operation":"modify"},{"path":"docs/new.md","operation":"create"}],"reason":"the seam needs these"}`

// --- POST /scope-amendments ---

func TestRequestScopeAmendment_HappyPath(t *testing.T) {
	s, _, sa, au, runRow, stage := scopeAmendmentServer(t)

	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Status != "pending" || resp.StageID != stage.ID || len(resp.Paths) != 2 {
		t.Errorf("response = %+v", resp)
	}
	if n, _ := sa.CountByStage(context.Background(), stage.ID); n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
	if len(au.appended) != 1 || au.appended[0].Category != CategoryScopeAmendmentRequested {
		t.Fatalf("audit = %+v", au.appended)
	}
	var payload map[string]any
	_ = json.Unmarshal(au.appended[0].Payload, &payload)
	if payload["amendment_id"] != resp.ID.String() {
		t.Errorf("audit amendment_id = %v", payload["amendment_id"])
	}
	if payload["remaining_budget"] != float64(1) {
		t.Errorf("remaining_budget = %v, want 1", payload["remaining_budget"])
	}
	if au.appended[0].StageID == nil || *au.appended[0].StageID != stage.ID {
		t.Errorf("audit stage_id = %v, want %s", au.appended[0].StageID, stage.ID)
	}
}

// implementSpec3600 is a feature_change workflow whose implement stage declares
// an explicit 60m executor timeout, so resolveAgentTimeout(implement) resolves a
// known 3600s budget (no plan artifact / calibration widens it) — the
// deadline-derivation handler tests seed the stage's started_at relative to it.
const implementSpec3600 = `version: "0.3"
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
        produces:
          - artifact: pull_request
`

// scopeAmendmentServerWithBudget is scopeAmendmentServer with the run given a
// spec whose implement stage resolves a positive agent_timeout_seconds, so the
// #2540 deadline derivation runs instead of failing open on an absent spec.
func scopeAmendmentServerWithBudget(t *testing.T) (*Server, *fakeScopeAmendmentRepo, *auditCapture, *run.Run, *run.Stage) {
	t.Helper()
	s, _, sa, au, runRow, stage := scopeAmendmentServer(t)
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = []byte(implementSpec3600)
	return s, sa, au, runRow, stage
}

// requireDeadlineFieldsAbsent asserts the response and audit payload carry NONE
// of the #2540 deadline fields — the fail-open wire shape, byte-identical to
// pre-#2540. It checks BOTH the decoded struct (pointers nil) AND the raw JSON
// bytes for key absence, so a regression that started serializing a zero-valued
// field cannot pass this vacuously (test-vacuity guard).
func requireDeadlineFieldsAbsent(t *testing.T, w *httptest.ResponseRecorder, au *auditCapture) {
	t.Helper()
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StageDeadlineSecondsRemaining != nil {
		t.Errorf("stage_deadline_seconds_remaining = %v, want absent (fail open)", *resp.StageDeadlineSecondsRemaining)
	}
	if resp.AmendmentPollWindowSeconds != nil {
		t.Errorf("amendment_poll_window_seconds = %v, want absent (fail open)", *resp.AmendmentPollWindowSeconds)
	}
	// Raw-body key absence: pin the byte-level wire, not just the decoded struct.
	// The removed undecidable_before_deadline key must never reappear, and the two
	// deadline keys must be absent on a fail open.
	for _, key := range []string{"undecidable_before_deadline", "stage_deadline_seconds_remaining", "amendment_poll_window_seconds"} {
		if strings.Contains(w.Body.String(), key) {
			t.Errorf("response body carries %q key on a fail open, want absent:\n%s", key, w.Body.String())
		}
	}
	if len(au.appended) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(au.appended))
	}
	var payload map[string]any
	if err := json.Unmarshal(au.appended[0].Payload, &payload); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	// The base key set must be byte-identical to pre-#2540: the fishhawk_await_audit
	// anchor and page-class ping depend on it.
	wantKeys := map[string]bool{"amendment_id": true, "paths": true, "reason": true, "remaining_budget": true}
	for k := range payload {
		if !wantKeys[k] {
			t.Errorf("audit payload carries unexpected key %q (fail open must add none): %v", k, payload)
		}
	}
	for k := range wantKeys {
		if _, ok := payload[k]; !ok {
			t.Errorf("audit payload missing base key %q: %v", k, payload)
		}
	}
}

// TestAmendmentDeadlineRemaining is the pure-function table pinning the deadline
// derivation and — decisively (#2540 approval condition 1) — the FAIL-OPEN
// direction of every uncertainty case: an uncertain input must PARK (ok=false)
// so the observability numbers are simply omitted. The derivation NEVER drives a
// refusal, so a misfire costs at most a hidden number, never a killed amendment.
// It is the counterfactual vehicle for the selfRetryCount and
// non-positive-remainder clauses: deleting either fail-open clause makes its row
// return a positive remainder with ok=true and reddens. The dispatchedAt column
// pins the per-attempt anchor (#5226 gap 3): elapsed is measured from the
// current attempt's dispatch clock when set, else from the cumulative
// startedAt, and (d) applies only on that legacy startedAt fallback.
func TestAmendmentDeadlineRemaining(t *testing.T) {
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	ago := func(sec int) *time.Time { tt := now.Add(-time.Duration(sec) * time.Second); return &tt }
	for _, tc := range []struct {
		name          string
		budget        int
		dispatchedAt  *time.Time
		startedAt     *time.Time
		selfRetry     int
		wantOK        bool
		wantRemaining int // only checked when wantOK
	}{
		// Ample / tight remainders both resolve ok=true — whether to display the
		// number is the caller's job; the derivation never refuses.
		{name: "ample remainder", budget: 3600, startedAt: ago(60), wantOK: true, wantRemaining: 3540},
		{name: "tight remainder", budget: 3600, startedAt: ago(3540), wantOK: true, wantRemaining: 60},
		// (a) unresolvable spec budget → fail open.
		{name: "fail-open (a) zero budget", budget: 0, startedAt: ago(60), wantOK: false},
		{name: "fail-open (a) negative budget", budget: -1, startedAt: ago(60), wantOK: false},
		// (b) never-started stage → fail open.
		{name: "fail-open (b) nil startedAt", budget: 3600, startedAt: nil, wantOK: false},
		// (c) non-positive remainder → fail open (a live agent posting proves the
		// deadline has not literally passed, so this is a bad derivation).
		{name: "fail-open (c) elapsed exceeds budget", budget: 3600, startedAt: ago(3700), wantOK: false},
		{name: "fail-open (c) elapsed equals budget", budget: 3600, startedAt: ago(3600), wantOK: false},
		// (d) self-retried stage → fail open EVEN with a tight remainder (a
		// cumulative started_at understates it); proves the clause is load-bearing.
		{name: "fail-open (d) self-retried tight-looking", budget: 3600, startedAt: ago(3540), selfRetry: 1, wantOK: false},
		// Per-attempt anchor (#5226 gap 3): a fix-up pass whose cumulative
		// startedAt predates the whole budget still reports the current
		// attempt's remainder, measured from dispatchedAt.
		{name: "fix-up pass anchors on dispatchedAt", budget: 3600, dispatchedAt: ago(30), startedAt: ago(7200), wantOK: true, wantRemaining: 3570},
		// dispatchedAt alone (no startedAt yet) is a usable clock.
		{name: "dispatched not yet started", budget: 3600, dispatchedAt: ago(30), startedAt: nil, wantOK: true, wantRemaining: 3570},
		// A self-retried stage with a dispatch clock is NOT (d): the retry
		// re-entered dispatched, which re-stamped dispatchedAt.
		{name: "self-retried with dispatchedAt", budget: 3600, dispatchedAt: ago(30), startedAt: ago(3540), selfRetry: 1, wantOK: true, wantRemaining: 3570},
		// (d) is retained on the legacy fallback: no dispatch clock, self-retried.
		{name: "fail-open (d) legacy nil dispatchedAt self-retried", budget: 3600, dispatchedAt: nil, startedAt: ago(60), selfRetry: 1, wantOK: false},
		// (c) also fires on a stale dispatchedAt whose elapsed exceeds the budget.
		{name: "fail-open (c) stale dispatchedAt", budget: 3600, dispatchedAt: ago(3700), startedAt: ago(60), wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotRemaining, gotOK := amendmentDeadlineRemaining(tc.budget, tc.dispatchedAt, tc.startedAt, tc.selfRetry, now)
			if gotOK != tc.wantOK {
				t.Fatalf("ok = %v, want %v (remaining=%d)", gotOK, tc.wantOK, gotRemaining)
			}
			if tc.wantOK && gotRemaining != tc.wantRemaining {
				t.Errorf("remaining = %d, want %d", gotRemaining, tc.wantRemaining)
			}
		})
	}
}

// TestRequestScopeAmendment_TightRemainderNeverRefuses is the decisive #2540
// approval-condition-1 pin: an implement stage whose started_at leaves ~60s of a
// 3600s budget — well inside the 900s poll window — files an amendment, and the
// server must STILL only surface the two observability numbers and NEVER a
// refusal. It is the counterfactual vehicle for the removed control: if a future
// edit reintroduces an undecidable_before_deadline refusal keyed on
// `remaining < AmendmentPollWindowSeconds`, this tight-remainder case is exactly
// where it would fire, so the never-a-refusal assertions (struct field gone AND
// the key absent from the raw body/audit) redden. The bad state is seeded BY
// CONSTRUCTION (a started_at literal computed from the resolved budget), never by
// calling the control in setup.
func TestRequestScopeAmendment_TightRemainderNeverRefuses(t *testing.T) {
	s, _, au, runRow, stage := scopeAmendmentServerWithBudget(t)
	budget := s.resolveAgentTimeout(context.Background(), runRow, run.StageTypeImplement)
	if budget <= AmendmentPollWindowSeconds {
		t.Fatalf("test precondition: resolved budget %d must exceed window %d", budget, AmendmentPollWindowSeconds)
	}
	started := time.Now().UTC().Add(-time.Duration(budget-60) * time.Second)
	stage.StartedAt = &started
	// A post-0072 first attempt: dispatched_at is the attempt clock. Set it
	// explicitly — the fake's seedStage stamps a 2026-01-01 DispatchedAt that
	// would otherwise drive the derivation.
	stage.DispatchedAt = &started

	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// The two observability numbers ARE present even on a tight remainder.
	if resp.AmendmentPollWindowSeconds == nil || *resp.AmendmentPollWindowSeconds != AmendmentPollWindowSeconds {
		t.Errorf("amendment_poll_window_seconds = %v, want %d", resp.AmendmentPollWindowSeconds, AmendmentPollWindowSeconds)
	}
	if resp.StageDeadlineSecondsRemaining == nil {
		t.Fatal("stage_deadline_seconds_remaining absent, want ~60")
	}
	if rem := *resp.StageDeadlineSecondsRemaining; rem < 30 || rem >= AmendmentPollWindowSeconds {
		t.Errorf("stage_deadline_seconds_remaining = %d, want ~60 (in [30,900))", rem)
	}
	// But NO refusal signal, on the wire OR in the audit — a tight race is shown,
	// never acted on (condition 1). Raw-body key absence, not just a struct field.
	if strings.Contains(w.Body.String(), "undecidable_before_deadline") {
		t.Errorf("response carries undecidable_before_deadline on a tight remainder, want none:\n%s", w.Body.String())
	}
	if len(au.appended) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(au.appended))
	}
	var payload map[string]any
	if err := json.Unmarshal(au.appended[0].Payload, &payload); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	if _, ok := payload["undecidable_before_deadline"]; ok {
		t.Errorf("audit carries undecidable_before_deadline, want none: %v", payload)
	}
	// The two observability keys still ride the scope_amendment_requested audit.
	if payload["amendment_poll_window_seconds"] != float64(AmendmentPollWindowSeconds) {
		t.Errorf("audit amendment_poll_window_seconds = %v, want %d", payload["amendment_poll_window_seconds"], AmendmentPollWindowSeconds)
	}
	if _, ok := payload["stage_deadline_seconds_remaining"]; !ok {
		t.Errorf("audit missing stage_deadline_seconds_remaining: %v", payload)
	}
}

// TestRequestScopeAmendment_DeadlineAmpleRemainder pins the ample-remainder path
// (NOT a fail-open): a stage with lots of budget left files an amendment, so the
// two observability numbers are present, letting the agent and operator see the
// headroom on a fresh request.
func TestRequestScopeAmendment_DeadlineAmpleRemainder(t *testing.T) {
	s, _, _, runRow, stage := scopeAmendmentServerWithBudget(t)
	budget := s.resolveAgentTimeout(context.Background(), runRow, run.StageTypeImplement)
	if budget <= AmendmentPollWindowSeconds {
		t.Fatalf("test precondition: resolved budget %d must exceed window %d", budget, AmendmentPollWindowSeconds)
	}
	started := time.Now().UTC().Add(-60 * time.Second) // remaining ~ budget-60 >> window
	stage.StartedAt = &started
	stage.DispatchedAt = &started // post-0072 row; overrides the fake's 2026-01-01 stamp

	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StageDeadlineSecondsRemaining == nil || *resp.StageDeadlineSecondsRemaining < AmendmentPollWindowSeconds {
		t.Errorf("stage_deadline_seconds_remaining = %v, want present and >= window", resp.StageDeadlineSecondsRemaining)
	}
	if resp.AmendmentPollWindowSeconds == nil || *resp.AmendmentPollWindowSeconds != AmendmentPollWindowSeconds {
		t.Errorf("amendment_poll_window_seconds = %v, want %d", resp.AmendmentPollWindowSeconds, AmendmentPollWindowSeconds)
	}
}

// TestRequestScopeAmendment_DeadlineFailOpen drives each of the FOUR fail-open
// modes through the real handler and asserts the response omits both deadline
// numbers AND the audit key set stays exactly today's. Mode (d) is the
// end-to-end counterfactual for the selfRetryCount clause on the legacy
// started_at fallback (DispatchedAt nil): with a tight remainder that a
// cumulative started_at understates, only the clause keeps it fail-open —
// disable the clause and this row reddens by surfacing the two deadline numbers.
// Each subtest sets DispatchedAt explicitly, because the fake's seedStage stamps
// a 2026-01-01 DispatchedAt on a running stage that would otherwise drive it.
func TestRequestScopeAmendment_DeadlineFailOpen(t *testing.T) {
	agent := func(runID uuid.UUID) func(*http.Request) *http.Request {
		return func(r *http.Request) *http.Request {
			return withRunBoundIdentity(r, runID, "mcp:read", "write:scope-amendments")
		}
	}
	t.Run("(a) unresolvable spec budget", func(t *testing.T) {
		s, _, au, runRow, stage := scopeAmendmentServerWithBudget(t)
		runRow.WorkflowSpec = []byte("this: is: not: valid: yaml: {[") // parse error → resolveAgentTimeout 0
		started := time.Now().UTC().Add(-60 * time.Second)
		stage.StartedAt = &started
		stage.DispatchedAt = &started
		requireDeadlineFieldsAbsent(t, postAmendment(t, s, runRow.ID, validAmendmentBody, agent(runRow.ID)), au)
	})
	t.Run("(b) never-dispatched, never-started stage", func(t *testing.T) {
		s, _, au, runRow, stage := scopeAmendmentServerWithBudget(t)
		stage.StartedAt = nil
		stage.DispatchedAt = nil // both clocks absent
		requireDeadlineFieldsAbsent(t, postAmendment(t, s, runRow.ID, validAmendmentBody, agent(runRow.ID)), au)
	})
	t.Run("(c) non-positive remainder", func(t *testing.T) {
		s, _, au, runRow, stage := scopeAmendmentServerWithBudget(t)
		budget := s.resolveAgentTimeout(context.Background(), runRow, run.StageTypeImplement)
		started := time.Now().UTC().Add(-time.Duration(budget+120) * time.Second) // elapsed > budget
		stage.StartedAt = &started
		stage.DispatchedAt = &started // the attempt clock itself exceeds the budget
		requireDeadlineFieldsAbsent(t, postAmendment(t, s, runRow.ID, validAmendmentBody, agent(runRow.ID)), au)
	})
	t.Run("(d) legacy self-retried stage with no dispatch clock", func(t *testing.T) {
		s, _, au, runRow, stage := scopeAmendmentServerWithBudget(t)
		budget := s.resolveAgentTimeout(context.Background(), runRow, run.StageTypeImplement)
		started := time.Now().UTC().Add(-time.Duration(budget-60) * time.Second) // tight, but cumulative
		stage.StartedAt = &started
		stage.DispatchedAt = nil // a pre-0072 row: the started_at fallback is taken
		stage.SelfRetryCount = 1 // and the self-retry clause fails open on it
		requireDeadlineFieldsAbsent(t, postAmendment(t, s, runRow.ID, validAmendmentBody, agent(runRow.ID)), au)
	})
}

// requirePerAttemptDeadline asserts the request surfaced
// stage_deadline_seconds_remaining within [budget-120, budget-30] — a remainder
// measured from a DispatchedAt ~30s ago, not from a cumulative StartedAt — and
// returns the response value for further checks.
func requirePerAttemptDeadline(t *testing.T, w *httptest.ResponseRecorder, budget int) int {
	t.Helper()
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StageDeadlineSecondsRemaining == nil {
		t.Fatalf("stage_deadline_seconds_remaining absent, want ~%d (measured from the current attempt's dispatched_at):\n%s", budget-30, w.Body.String())
	}
	rem := *resp.StageDeadlineSecondsRemaining
	if rem < budget-120 || rem > budget-30 {
		t.Errorf("stage_deadline_seconds_remaining = %d, want in [%d, %d] (per-attempt, from dispatched_at)", rem, budget-120, budget-30)
	}
	if resp.AmendmentPollWindowSeconds == nil || *resp.AmendmentPollWindowSeconds != AmendmentPollWindowSeconds {
		t.Errorf("amendment_poll_window_seconds = %v, want %d", resp.AmendmentPollWindowSeconds, AmendmentPollWindowSeconds)
	}
	return rem
}

// TestRequestScopeAmendment_FixupPassReportsPerAttemptDeadline pins #5226 gap
// 3: a fix-up pass whose cumulative StartedAt predates the whole budget, but
// whose current attempt dispatched 30s ago, reports the per-attempt remainder
// (~budget-30) on BOTH the response and the scope_amendment_requested audit.
// Counterfactual: with the call site passing nil for dispatchedAt (the
// pre-change started_at anchor), remaining = budget - 2*budget < 0, rule (c)
// fails open, and the field is ABSENT from both surfaces — this test reddens.
func TestRequestScopeAmendment_FixupPassReportsPerAttemptDeadline(t *testing.T) {
	s, _, au, runRow, stage := scopeAmendmentServerWithBudget(t)
	budget := s.resolveAgentTimeout(context.Background(), runRow, run.StageTypeImplement)
	if budget <= 120 {
		t.Fatalf("test precondition: resolved budget %d must exceed 120s", budget)
	}
	now := time.Now().UTC()
	started := now.Add(-time.Duration(2*budget) * time.Second) // cumulative: the first pass began two budgets ago
	dispatched := now.Add(-30 * time.Second)                   // the fix-up pass re-dispatched 30s ago
	stage.StartedAt = &started
	stage.DispatchedAt = &dispatched
	stage.SelfRetryCount = 0

	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	rem := requirePerAttemptDeadline(t, w, budget)

	if len(au.appended) != 1 || au.appended[0].Category != CategoryScopeAmendmentRequested {
		t.Fatalf("audit = %+v, want one scope_amendment_requested entry", au.appended)
	}
	var payload map[string]any
	if err := json.Unmarshal(au.appended[0].Payload, &payload); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	got, ok := payload["stage_deadline_seconds_remaining"]
	if !ok {
		t.Fatalf("audit missing stage_deadline_seconds_remaining: %v", payload)
	}
	filed, ok := got.(float64)
	latest := budget - int(time.Since(dispatched)/time.Second)
	if !ok || filed > float64(budget-30) || filed < float64(rem) || rem < latest {
		t.Errorf("fix-up seconds at filing %v and response %d, want %d >= filing >= response >= %d", got, rem, budget-30, latest)
	}
}

// TestRequestScopeAmendment_SelfRetriedStageReportsPerAttemptDeadline pins the
// rule (d) narrowing: a self-retried stage that re-entered dispatched carries a
// fresh DispatchedAt, so its remainder is the current attempt's and is shown.
// Counterfactual: with (d) un-narrowed (`if selfRetryCount > 0`), this stage
// fails open and the field is absent — this test reddens on presence.
func TestRequestScopeAmendment_SelfRetriedStageReportsPerAttemptDeadline(t *testing.T) {
	s, _, _, runRow, stage := scopeAmendmentServerWithBudget(t)
	budget := s.resolveAgentTimeout(context.Background(), runRow, run.StageTypeImplement)
	if budget <= 120 {
		t.Fatalf("test precondition: resolved budget %d must exceed 120s", budget)
	}
	now := time.Now().UTC()
	started := now.Add(-time.Duration(budget-60) * time.Second) // tight, cumulative across the retry
	dispatched := now.Add(-30 * time.Second)                    // the retry re-dispatched 30s ago
	stage.StartedAt = &started
	stage.DispatchedAt = &dispatched
	stage.SelfRetryCount = 1

	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	requirePerAttemptDeadline(t, w, budget)
}

// TestRequestScopeAmendment_FiresPageClassHook is one of the four
// binding-condition-#2 site assertions (#1786): the scope-amendment request
// handler invokes the pings-only immediate hook at its append site so the
// must_page_human request pages the operator within the request window
// rather than at the next transition.
func TestRequestScopeAmendment_FiresPageClassHook(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	rec := &pageClassRecorder{}
	s.issueNotifier = rec

	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	if !rec.pagedRun(runRow.ID) {
		t.Errorf("scope-amendment site did not invoke the page-class hook; paged=%v", rec.pageClass)
	}
}

func TestRequestScopeAmendment_BudgetExhausted422(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	agent := func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	}
	for i := 0; i < maxScopeAmendmentsPerStage; i++ {
		if w := postAmendment(t, s, runRow.ID, validAmendmentBody, agent); w.Code != http.StatusCreated {
			t.Fatalf("request %d status = %d; body = %s", i+1, w.Code, w.Body.String())
		}
	}
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, agent)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "amendment_budget_exhausted") {
		t.Errorf("body missing amendment_budget_exhausted: %s", w.Body.String())
	}
}

func TestRequestScopeAmendment_BudgetCountsDeniedRows(t *testing.T) {
	s, _, sa, _, runRow, _ := scopeAmendmentServer(t)
	agent := func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	}
	for i := 0; i < maxScopeAmendmentsPerStage; i++ {
		if w := postAmendment(t, s, runRow.ID, validAmendmentBody, agent); w.Code != http.StatusCreated {
			t.Fatalf("request %d status = %d", i+1, w.Code)
		}
	}
	// Deny every prior request — the third POST must still be 422:
	// the cap bounds operator interruptions, not approvals.
	items, _ := sa.ListByRun(context.Background(), runRow.ID)
	for _, a := range items {
		if _, err := sa.Decide(context.Background(), scopeamendment.DecideParams{
			ID: a.ID, Status: scopeamendment.StatusDenied, Reason: "no", DecidedBy: "github:operator",
		}); err != nil {
			t.Fatal(err)
		}
	}
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, agent)
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422 regardless of prior decisions", w.Code)
	}
}

func TestRequestScopeAmendment_CrossRun403(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, uuid.New(), "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "cross_run_scope_amendment") {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestRequestScopeAmendment_OperatorToken403(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withOperatorIdentity(r, "write:stages")
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "agent_token_required") {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestRequestScopeAmendment_MissingScope403(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "write:scope-amendments") {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestRequestScopeAmendment_Anonymous401(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, nil)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestRequestScopeAmendment_NoExecutingImplementStage409(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	// Plan stage running; no implement stage executing.
	rr.seedStage(runRow.ID, 1, run.StageStateRunning)
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: newFakeScopeAmendmentRepo(),
		AuditRepo:          &auditCapture{},
	})
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "stage_not_implement") {
		t.Errorf("body: %s", w.Body.String())
	}
}

// TestRequestScopeAmendment_PendingImplementChildRun_EndToEnd is the
// #1030 cross-boundary check: issue a REAL signed MCP token for a
// run whose ONLY stage is a PENDING implement stage (decomposition-
// child shape under a local runner), then POST the amendment through
// the full s.Handler() chain with that bearer. This crosses token
// issuance → bearer-auth middleware → amendment handler → repo — the
// seam the live 403 (run 8b0282a2) broke, where fixing only the
// token grant would still 409.
func TestRequestScopeAmendment_PendingImplementChildRun_EndToEnd(t *testing.T) {
	sf := newSigningFake()
	mt := newFakeMCPTokenRepo()
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 1, run.StageStatePending)
	stage.Type = run.StageTypeImplement
	sa := newFakeScopeAmendmentRepo()
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		SigningRepo:        sf,
		MCPTokenRepo:       mt,
		AuditRepo:          &auditCapture{},
		ScopeAmendmentRepo: sa,
	})
	priv, _ := sf.issue(t, runRow.ID)

	resp := signedMCPTokenRequest(t, s, runRow.ID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("issue status = %d; body = %s", resp.Code, resp.Body.String())
	}
	var issued mcpTokenResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+runRow.ID.String()+"/scope-amendments",
		strings.NewReader(validAmendmentBody))
	req.Header.Set("Authorization", "Bearer "+issued.Token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	var amResp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &amResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if amResp.StageID != stage.ID {
		t.Errorf("amendment stage_id = %s, want the pending implement stage %s", amResp.StageID, stage.ID)
	}
	if n, _ := sa.CountByStage(context.Background(), stage.ID); n != 1 {
		t.Errorf("rows on pending implement stage = %d, want 1", n)
	}
}

func TestRequestScopeAmendment_PlanFirstPendingRun409(t *testing.T) {
	// The #1030 fallback must not loosen the plan-stage gate: when the
	// run's first non-terminal stage is a pending PLAN stage (with the
	// implement stage pending behind it), the POST still 409s.
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	rr.seedStage(runRow.ID, 1, run.StageStatePending) // plan (seedStage default type)
	impl := rr.seedStage(runRow.ID, 2, run.StageStatePending)
	impl.Type = run.StageTypeImplement
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: newFakeScopeAmendmentRepo(),
		AuditRepo:          &auditCapture{},
	})
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "stage_not_implement") {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestRequestScopeAmendment_InvalidPaths400(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	agent := func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	}
	cases := []string{
		`{"paths":[{"path":"../escape.go","operation":"modify"}],"reason":"r"}`,
		`{"paths":[{"path":"/abs.go","operation":"modify"}],"reason":"r"}`,
		`{"paths":[{"path":"ok.go","operation":"delete"}],"reason":"r"}`,
		`{"paths":[],"reason":"r"}`,
		`{"paths":[{"path":"ok.go","operation":"modify"}],"reason":"  "}`,
	}
	for _, body := range cases {
		if w := postAmendment(t, s, runRow.ID, body, agent); w.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, w.Code)
		}
	}
}

func TestRequestScopeAmendment_Unconfigured503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := postAmendment(t, s, uuid.New(), validAmendmentBody, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// --- GET /scope-amendments ---

func TestListScopeAmendments_RunBoundToken200(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	agent := func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	}
	if w := postAmendment(t, s, runRow.ID, validAmendmentBody, agent); w.Code != http.StatusCreated {
		t.Fatalf("seed POST failed: %d", w.Code)
	}
	w := getAmendments(t, s, runRow.ID, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "pending" {
		t.Errorf("items = %+v", resp.Items)
	}
}

func TestListScopeAmendments_CrossRun403(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := getAmendments(t, s, runRow.ID, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, uuid.New(), "mcp:read")
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "cross_run_scope_amendment") {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestListScopeAmendments_RunBoundMissingScope403(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := getAmendments(t, s, runRow.ID, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "write:scope-amendments")
	})
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
}

func TestListScopeAmendments_Operator200(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := getAmendments(t, s, runRow.ID, func(r *http.Request) *http.Request {
		return withOperatorIdentity(r, "read:runs")
	})
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 for operator token; body = %s", w.Code, w.Body.String())
	}
}

func TestListScopeAmendments_Anonymous401(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	w := getAmendments(t, s, runRow.ID, nil)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

// --- GET ?wait long-poll (#1035) ---

// shortenScopeAmendmentPoll lowers the long-poll re-list interval for
// the duration of a test so the ?wait loop reacts in milliseconds, and
// restores it on cleanup.
func shortenScopeAmendmentPoll(t *testing.T) {
	t.Helper()
	prev := scopeAmendmentPollInterval
	scopeAmendmentPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { scopeAmendmentPollInterval = prev })
}

// TestListScopeAmendments_WaitReturnsOnDecision asserts the ?wait
// long-poll returns PROMPTLY (well before the cap) the moment a
// snapshotted-pending amendment is decided from another session.
func TestListScopeAmendments_WaitReturnsOnDecision(t *testing.T) {
	shortenScopeAmendmentPoll(t)
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)

	// A second session decides ~30ms into the agent's wait.
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = postDecision(t, s, runRow.ID, amendmentID,
			`{"decision":"approve","reason":"in-window decision"}`,
			func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") })
	}()

	start := time.Now()
	w := getAmendmentsWait(t, s, runRow.ID, 10, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", w.Code, w.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Errorf("wait returned after %s — expected prompt return on decision, not at cap", elapsed)
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "approved" {
		t.Errorf("items = %+v, want one approved", resp.Items)
	}
}

// TestListScopeAmendments_WaitReturnsAtCap asserts a ?wait elapses and
// returns the still-pending list when no decision lands in the window.
func TestListScopeAmendments_WaitReturnsAtCap(t *testing.T) {
	shortenScopeAmendmentPoll(t)
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	seedPendingAmendment(t, s, runRow.ID)

	start := time.Now()
	w := getAmendmentsWait(t, s, runRow.ID, 1, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", w.Code, w.Body.String())
	}
	if elapsed < 900*time.Millisecond {
		t.Errorf("wait returned after %s — expected to hold ~1s to the cap", elapsed)
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "pending" {
		t.Errorf("items = %+v, want one still-pending at the cap", resp.Items)
	}
}

// TestListScopeAmendments_NoWaitBackCompat asserts the absence of ?wait
// returns the single list immediately (unchanged behavior) even with a
// pending amendment outstanding.
func TestListScopeAmendments_NoWaitBackCompat(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	seedPendingAmendment(t, s, runRow.ID)

	start := time.Now()
	w := getAmendments(t, s, runRow.ID, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", w.Code, w.Body.String())
	}
	if elapsed > 200*time.Millisecond {
		t.Errorf("no-wait GET took %s — must return immediately", elapsed)
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "pending" {
		t.Errorf("items = %+v", resp.Items)
	}
}

// TestListScopeAmendments_WaitNoPendingImmediate asserts ?wait returns
// immediately when nothing is currently pending — there is nothing to
// await.
func TestListScopeAmendments_WaitNoPendingImmediate(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)

	start := time.Now()
	w := getAmendmentsWait(t, s, runRow.ID, 30, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", w.Code, w.Body.String())
	}
	if elapsed > 200*time.Millisecond {
		t.Errorf("wait with no pending took %s — must return immediately", elapsed)
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 0 {
		t.Errorf("items = %+v, want empty", resp.Items)
	}
}

// TestParseScopeAmendmentWaitSeconds covers the additive edge semantics
// of the ?wait parser directly (the handler tests only exercise happy
// values): absent/empty/non-positive/non-integer all read as 0 (no wait,
// back-compat), a value above the cap clamps to maxScopeAmendmentWaitSeconds,
// and surrounding whitespace is trimmed. A regression here would silently
// change the documented back-compat or cap behavior.
func TestParseScopeAmendmentWaitSeconds(t *testing.T) {
	cases := []struct {
		name  string
		query string // raw query string; "" means the param is absent
		want  int
	}{
		{"absent", "", 0},
		{"empty-value", "wait=", 0},
		{"zero", "wait=0", 0},
		{"negative", "wait=-5", 0},
		{"non-integer", "wait=abc", 0},
		{"trimmed", "wait=%2010%20", 10}, // " 10 " → trimmed → 10
		{"happy", "wait=10", 10},
		{"at-cap", "wait=30", maxScopeAmendmentWaitSeconds},
		{"over-cap-clamped", "wait=999", maxScopeAmendmentWaitSeconds},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := "/v0/runs/x/scope-amendments"
			if tc.query != "" {
				target += "?" + tc.query
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if got := parseScopeAmendmentWaitSeconds(req); got != tc.want {
				t.Errorf("parseScopeAmendmentWaitSeconds(%q) = %d, want %d", tc.query, got, tc.want)
			}
		})
	}
}

// TestListScopeAmendments_WaitClientDisconnect asserts the ?wait loop
// honors r.Context().Done() (binding condition 1): a canceled request
// context (client disconnect) releases the poll promptly — well before
// the cap — returning the last-good still-pending list.
func TestListScopeAmendments_WaitClientDisconnect(t *testing.T) {
	shortenScopeAmendmentPoll(t)
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	seedPendingAmendment(t, s, runRow.ID)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet,
		"/v0/runs/"+runRow.ID.String()+"/scope-amendments?wait=30", nil).WithContext(ctx)
	req.SetPathValue("run_id", runRow.ID.String())
	req = withRunBoundIdentity(req, runRow.ID, "mcp:read")
	w := httptest.NewRecorder()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		s.handleListScopeAmendments(w, req)
		close(done)
	}()
	// Simulate the client disconnecting mid-wait.
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after client disconnect")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("returned after %s — expected prompt release on disconnect, not at cap", elapsed)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "pending" {
		t.Errorf("items = %+v, want one still-pending (last-good)", resp.Items)
	}
}

// TestListScopeAmendments_WaitTransientListError asserts the deliberate
// divergence from the non-wait GET: when a re-list inside the ?wait loop
// fails transiently, the loop returns the last-good list (200) rather than
// regressing to the non-wait 500. The handler's initial list succeeds and
// finds the pending amendment; the first ticker re-list errors.
func TestListScopeAmendments_WaitTransientListError(t *testing.T) {
	shortenScopeAmendmentPoll(t)
	s, _, sa, _, runRow, _ := scopeAmendmentServer(t)
	seedPendingAmendment(t, s, runRow.ID)
	sa.failListOn = 2 // call 1 = handler initial list; call 2 = first ticker

	start := time.Now()
	w := getAmendmentsWait(t, s, runRow.ID, 30, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (transient re-list error returns last-good, not 500); body = %s",
			w.Code, w.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Errorf("returned after %s — expected prompt return on transient list error", elapsed)
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "pending" {
		t.Errorf("items = %+v, want one still-pending (last-good)", resp.Items)
	}
}

// --- POST /scope-amendments/{id}/decision ---

// seedPendingAmendment files one amendment via the handler so the
// audit + row plumbing matches production.
func seedPendingAmendment(t *testing.T, s *Server, runID uuid.UUID) uuid.UUID {
	t.Helper()
	w := postAmendment(t, s, runID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("seed POST status = %d; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.ID
}

func TestDecideScopeAmendment_ApproveHappyPath(t *testing.T) {
	s, _, sa, au, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)

	w := postDecision(t, s, runRow.ID, amendmentID,
		`{"decision":"approve","reason":"the seam is real"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") })
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "approved" || resp.DecidedBy == nil || *resp.DecidedBy != "github:operator" {
		t.Errorf("response = %+v", resp)
	}
	got, _ := sa.GetByID(context.Background(), amendmentID)
	if got.Status != scopeamendment.StatusApproved {
		t.Errorf("persisted status = %q", got.Status)
	}
	// Second audit entry is the decision.
	if len(au.appended) != 2 || au.appended[1].Category != CategoryScopeAmendmentDecided {
		t.Fatalf("audit = %+v", au.appended)
	}
	var payload map[string]any
	_ = json.Unmarshal(au.appended[1].Payload, &payload)
	if payload["decision"] != "approve" || payload["decided_by"] != "github:operator" {
		t.Errorf("decided payload = %v", payload)
	}
}

func TestDecideScopeAmendment_RunBoundToken403SelfDecision(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)

	// Even the requesting run's own token — holding every agent
	// scope — may not decide.
	w := postDecision(t, s, runRow.ID, amendmentID, `{"decision":"approve","reason":"r"}`,
		func(r *http.Request) *http.Request {
			return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments", "write:retries")
		})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "self_decision") {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestDecideScopeAmendment_MissingScope403(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)
	w := postDecision(t, s, runRow.ID, amendmentID, `{"decision":"approve","reason":"r"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "read:runs") })
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
}

func TestDecideScopeAmendment_AlreadyDecided409(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)
	operator := func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") }

	if w := postDecision(t, s, runRow.ID, amendmentID, `{"decision":"deny","reason":"r"}`, operator); w.Code != http.StatusOK {
		t.Fatalf("first decision status = %d", w.Code)
	}
	w := postDecision(t, s, runRow.ID, amendmentID, `{"decision":"approve","reason":"flip"}`, operator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "amendment_already_decided") {
		t.Errorf("body: %s", w.Body.String())
	}
}

func TestDecideScopeAmendment_WrongRun404(t *testing.T) {
	s, rr, _, _, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)
	otherRun := rr.seedRun()

	w := postDecision(t, s, otherRun.ID, amendmentID, `{"decision":"approve","reason":"r"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") })
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404; body = %s", w.Code, w.Body.String())
	}
}

func TestDecideScopeAmendment_BadDecision400(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)
	w := postDecision(t, s, runRow.ID, amendmentID, `{"decision":"maybe","reason":"r"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") })
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

// --- Cross-boundary backend half (#961 activation path) ---
//
// Drives operator decision → persistence → GET list response and pins
// the canonical wire JSON the runner's mid-stage refresh decodes. The
// runner half (main_test.go) serves this same shape from an httptest
// backend; together they pin the seam (#618 cross-boundary test rule).
func TestScopeAmendment_EndToEnd_DecisionThenList(t *testing.T) {
	s, _, _, _, runRow, stage := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)

	if w := postDecision(t, s, runRow.ID, amendmentID,
		`{"decision":"approve","reason":"folding the seam file"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") }); w.Code != http.StatusOK {
		t.Fatalf("decision status = %d", w.Code)
	}

	// The agent's poll loop reads the decision back with the same
	// run-bound token it used to request.
	w := getAmendments(t, s, runRow.ID, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	})
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d", w.Code)
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	item := resp.Items[0]
	if item.Status != "approved" || item.StageID != stage.ID || item.DecidedAt == nil {
		t.Errorf("item = %+v", item)
	}
	if item.DecisionReason == nil || *item.DecisionReason != "folding the seam file" {
		t.Errorf("decision_reason = %v", item.DecisionReason)
	}
	if len(item.Paths) != 2 || item.Paths[1].Operation != "create" {
		t.Errorf("paths = %+v", item.Paths)
	}
}

// TestScopeAmendment_ApprovalReasonReachesAgent is the #3322 backend half of
// the agent-seam pin: an APPROVED amendment's operator decision_reason must
// reach the implement agent through the agent's OWN run-bound poll — both the
// plain list read and the ?wait long-poll read — so the prompt's new "read the
// approval reason" contract has a delivered field to read. The empty-reason
// branch pins the prompt's may-be-empty clause: approving with no reason still
// approves the row and carries no non-empty decision_reason.
//
// COUNTERFACTUAL: make amendmentToResponse
// (backend/internal/server/scope_amendment.go) copy DecisionReason only when the
// status is denied and both verbatim-reason assertions below go red.
func TestScopeAmendment_ApprovalReasonReachesAgent(t *testing.T) {
	s, _, _, _, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)

	const reason = "use the helper in pkg/util rather than re-deriving it"
	if w := postDecision(t, s, runRow.ID, amendmentID,
		`{"decision":"approve","reason":"`+reason+`"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") }); w.Code != http.StatusOK {
		t.Fatalf("decision status = %d", w.Code)
	}

	runBound := func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read")
	}

	// Plain list read (the agent's own poll path).
	readApproved := func(t *testing.T, w *httptest.ResponseRecorder, wantReason string) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("list status = %d", w.Code)
		}
		var resp scopeAmendmentListResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Items) != 1 {
			t.Fatalf("items = %d, want 1", len(resp.Items))
		}
		item := resp.Items[0]
		if item.Status != "approved" {
			t.Errorf("status = %q, want approved", item.Status)
		}
		if item.DecisionReason == nil || *item.DecisionReason != wantReason {
			t.Errorf("decision_reason = %v, want %q on the approved row", item.DecisionReason, wantReason)
		}
	}

	readApproved(t, getAmendments(t, s, runRow.ID, runBound), reason)
	// The ?wait long-poll read path returns immediately for an already-decided
	// row and must carry the same reason.
	readApproved(t, getAmendmentsWait(t, s, runRow.ID, 1, runBound), reason)

	// EMPTY-reason branch: approving with no reason still approves, and the
	// response carries no non-empty decision_reason (the prompt's may-be-empty
	// clause is honest).
	s2, _, _, _, runRow2, _ := scopeAmendmentServer(t)
	amendmentID2 := seedPendingAmendment(t, s2, runRow2.ID)
	if w := postDecision(t, s2, runRow2.ID, amendmentID2,
		`{"decision":"approve","reason":""}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") }); w.Code != http.StatusOK {
		t.Fatalf("empty-reason decision status = %d", w.Code)
	}
	w := getAmendments(t, s2, runRow2.ID, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow2.ID, "mcp:read")
	})
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d", w.Code)
	}
	var resp scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	item := resp.Items[0]
	if item.Status != "approved" {
		t.Errorf("status = %q, want approved on an empty-reason approval", item.Status)
	}
	if item.DecisionReason != nil && *item.DecisionReason != "" {
		t.Errorf("decision_reason = %q, want absent/empty on an empty-reason approval", *item.DecisionReason)
	}
}

// --- Scope-cap headroom on amendment surfaces (#983) ---

// scopeAmendmentHeadroomServer mirrors scopeAmendmentServer but wires
// the ArtifactRepo + a cached workflow spec (implement-stage
// max_files_changed: 3 via specImplementPathConstraints) + a plan
// artifact with two scope files, so effectiveScopeHeadroom resolves
// instead of failing open.
func scopeAmendmentHeadroomServer(t *testing.T) (*Server, *fakeScopeAmendmentRepo, *auditCapture, *run.Run, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specImplementPathConstraints
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateSucceeded)
	stage := rr.seedStage(runRow.ID, 2, run.StageStateRunning)
	stage.Type = run.StageTypeImplement
	sa := newFakeScopeAmendmentRepo()
	au := &auditCapture{}
	art := newFakeArtifactRepo()
	seedBudgetPlanArtifact(t, art, planStage.ID, &plan.Plan{
		PlanVersion: "standard_v1",
		Scope: plan.Scope{Files: []plan.ScopeFile{
			{Path: "backend/a.go", Operation: plan.FileOpModify},
			{Path: "backend/b.go", Operation: plan.FileOpModify},
		}},
	})
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		ScopeAmendmentRepo: sa,
		AuditRepo:          au,
		ArtifactRepo:       art,
	})
	return s, sa, au, runRow, stage
}

// TestScopeAmendment_HeadroomFields_RequestDecideFlow is the #983
// cross-boundary seam test: a request→decide flow through both HTTP
// handlers against a real spec snapshot must carry the headroom fields
// in both wire responses AND both audit payloads, with the same count
// the prompt builder's foldScopePaths produces for identical inputs.
func TestScopeAmendment_HeadroomFields_RequestDecideFlow(t *testing.T) {
	s, _, au, runRow, _ := scopeAmendmentHeadroomServer(t)

	// validAmendmentBody adds 2 new paths to the 2-file plan scope:
	// effective-after-approval = 4 against cap 3.
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	var reqResp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &reqResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if reqResp.EffectiveScopeFilesAfterApproval == nil || *reqResp.EffectiveScopeFilesAfterApproval != 4 {
		t.Errorf("request effective_scope_files_after_approval = %v, want 4", reqResp.EffectiveScopeFilesAfterApproval)
	}
	if reqResp.MaxFilesChanged == nil || *reqResp.MaxFilesChanged != 3 {
		t.Errorf("request max_files_changed = %v, want 3", reqResp.MaxFilesChanged)
	}

	// Dedupe-parity seam: the reported count must equal what the prompt
	// builder folds for the same plan scope + amendment paths.
	folded := s.foldScopePaths(context.Background(),
		[]scopeFile{{Path: "backend/a.go", Operation: "modify"}, {Path: "backend/b.go", Operation: "modify"}},
		[]string{"backend/internal/server/extra.go", "docs/new.md"}, "test")
	if len(folded) != *reqResp.EffectiveScopeFilesAfterApproval {
		t.Errorf("foldScopePaths produced %d, response reports %d — dedupe semantics diverged",
			len(folded), *reqResp.EffectiveScopeFilesAfterApproval)
	}

	var reqPayload map[string]any
	_ = json.Unmarshal(au.appended[0].Payload, &reqPayload)
	if reqPayload["effective_scope_files_after_approval"] != float64(4) {
		t.Errorf("requested audit effective_scope_files_after_approval = %v, want 4", reqPayload["effective_scope_files_after_approval"])
	}
	if reqPayload["max_files_changed"] != float64(3) {
		t.Errorf("requested audit max_files_changed = %v, want 3", reqPayload["max_files_changed"])
	}

	// Decide (approve) — over-cap approve still succeeds (warn-only),
	// and the decision response + audit carry the same numbers.
	w = postDecision(t, s, runRow.ID, reqResp.ID, `{"decision":"approve","reason":"forced"}`, func(r *http.Request) *http.Request {
		return withOperatorIdentity(r, "write:stages")
	})
	if w.Code != http.StatusOK {
		t.Fatalf("decision status = %d, want 200 (over-cap approve is warn-only); body = %s", w.Code, w.Body.String())
	}
	var decResp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &decResp); err != nil {
		t.Fatalf("decode decision: %v", err)
	}
	if decResp.EffectiveScopeFilesAfterApproval == nil || *decResp.EffectiveScopeFilesAfterApproval != 4 {
		t.Errorf("decision effective_scope_files_after_approval = %v, want 4", decResp.EffectiveScopeFilesAfterApproval)
	}
	if decResp.MaxFilesChanged == nil || *decResp.MaxFilesChanged != 3 {
		t.Errorf("decision max_files_changed = %v, want 3", decResp.MaxFilesChanged)
	}

	var decPayload map[string]any
	found := false
	for _, e := range au.appended {
		if e.Category != CategoryScopeAmendmentDecided {
			continue
		}
		found = true
		_ = json.Unmarshal(e.Payload, &decPayload)
	}
	if !found {
		t.Fatalf("no scope_amendment_decided audit entry; audit = %+v", au.appended)
	}
	if decPayload["effective_scope_files_after_approval"] != float64(4) {
		t.Errorf("decided audit effective_scope_files_after_approval = %v, want 4", decPayload["effective_scope_files_after_approval"])
	}
	if decPayload["max_files_changed"] != float64(3) {
		t.Errorf("decided audit max_files_changed = %v, want 3", decPayload["max_files_changed"])
	}
}

// TestScopeAmendment_HeadroomFields_AbsentWithoutCap asserts the
// fields stay absent (omitempty, fail-open) when no plan artifact /
// spec resolution is available — the scopeAmendmentServer harness has
// no ArtifactRepo.
func TestScopeAmendment_HeadroomFields_AbsentWithoutCap(t *testing.T) {
	s, _, _, au, runRow, _ := scopeAmendmentServer(t)

	w := postAmendment(t, s, runRow.ID, validAmendmentBody, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "effective_scope_files_after_approval") ||
		strings.Contains(w.Body.String(), "max_files_changed") {
		t.Errorf("headroom fields must be absent on fail-open; body = %s", w.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(au.appended[0].Payload, &payload)
	if _, ok := payload["effective_scope_files_after_approval"]; ok {
		t.Errorf("audit payload must omit headroom fields on fail-open; payload = %v", payload)
	}
}

// TestScopeAmendment_HeadroomFields_ListPendingOnly asserts the list
// handler populates the fields for PENDING items only — decided rows
// carry their decision-time numbers in the audit log.
func TestScopeAmendment_HeadroomFields_ListPendingOnly(t *testing.T) {
	s, _, _, runRow, _ := scopeAmendmentHeadroomServer(t)
	agent := func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	}

	// First amendment: decided (deny). Second: left pending.
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, agent)
	if w.Code != http.StatusCreated {
		t.Fatalf("first request: %d; %s", w.Code, w.Body.String())
	}
	var first scopeAmendmentResponse
	_ = json.Unmarshal(w.Body.Bytes(), &first)
	if w := postDecision(t, s, runRow.ID, first.ID, `{"decision":"deny","reason":"no"}`, func(r *http.Request) *http.Request {
		return withOperatorIdentity(r, "write:stages")
	}); w.Code != http.StatusOK {
		t.Fatalf("decision: %d; %s", w.Code, w.Body.String())
	}
	if w := postAmendment(t, s, runRow.ID,
		`{"paths":[{"path":"backend/second.go","operation":"modify"}],"reason":"second"}`,
		agent); w.Code != http.StatusCreated {
		t.Fatalf("second request: %d", w.Code)
	}

	w = getAmendments(t, s, runRow.ID, agent)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d; %s", w.Code, w.Body.String())
	}
	var list scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(list.Items))
	}
	for _, item := range list.Items {
		switch item.Status {
		case "denied":
			if item.EffectiveScopeFilesAfterApproval != nil || item.MaxFilesChanged != nil {
				t.Errorf("decided item must omit headroom fields; got %+v", item)
			}
		case "pending":
			if item.EffectiveScopeFilesAfterApproval == nil || item.MaxFilesChanged == nil {
				t.Errorf("pending item must carry headroom fields; got %+v", item)
			} else if *item.EffectiveScopeFilesAfterApproval != 3 || *item.MaxFilesChanged != 3 {
				// 2 plan files + backend/second.go (the denied
				// amendment's paths confer nothing).
				t.Errorf("pending headroom = %d/%d, want 3/3",
					*item.EffectiveScopeFilesAfterApproval, *item.MaxFilesChanged)
			}
		default:
			t.Errorf("unexpected status %q", item.Status)
		}
	}
}

// TestDecideScopeAmendment_Lapsed409 (#4127): approve and deny on a lapsed
// row both answer 409 amendment_lapsed with the lapse's status, reason and
// stage, write NO scope_amendment_decided entry, and leave the row unchanged.
func TestDecideScopeAmendment_Lapsed409(t *testing.T) {
	s, _, sa, au, runRow, _ := scopeAmendmentServer(t)
	amendmentID := seedPendingAmendment(t, s, runRow.ID)
	sa.lapse(t, amendmentID, "stage succeeded")
	before, _ := sa.GetByID(context.Background(), amendmentID)
	auditBefore := len(au.appended)
	operator := func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") }

	for _, decision := range []string{"approve", "deny"} {
		w := postDecision(t, s, runRow.ID, amendmentID, `{"decision":"`+decision+`","reason":"late"}`, operator)
		if w.Code != http.StatusConflict {
			t.Fatalf("%s on a lapsed row: status = %d, want 409; body = %s", decision, w.Code, w.Body.String())
		}
		var body struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v; body = %s", err, w.Body.String())
		}
		if body.Error.Code != "amendment_lapsed" {
			t.Errorf("%s: error.code = %q, want amendment_lapsed", decision, body.Error.Code)
		}
		if body.Error.Details["status"] != "lapsed" ||
			body.Error.Details["decision_reason"] != *before.DecisionReason ||
			body.Error.Details["stage_id"] != before.StageID.String() {
			t.Errorf("%s: details = %v, want status lapsed + the lapse reason + stage id", decision, body.Error.Details)
		}
		for _, want := range []string{"fishhawk_resume_run", "add_scope_files", "fishhawk_retry_stage"} {
			if !strings.Contains(body.Error.Message, want) {
				t.Errorf("%s: message %q missing recovery verb %q", decision, body.Error.Message, want)
			}
		}
	}
	if len(au.appended) != auditBefore {
		t.Errorf("audit entries after refused decides = %d, want %d (no scope_amendment_decided)", len(au.appended), auditBefore)
	}
	after, _ := sa.GetByID(context.Background(), amendmentID)
	if after.Status != scopeamendment.StatusLapsed || after.DecidedBy != nil || *after.DecisionReason != *before.DecisionReason {
		t.Errorf("row after refused decides = %+v, want unchanged", after)
	}
}

// TestListScopeAmendments_LapsedNotPresentedAsPending (#4127): a lapsed row
// lists as lapsed with no headroom fields, and a ?wait request whose only row
// is lapsed returns immediately (the pending snapshot excludes it).
func TestListScopeAmendments_LapsedNotPresentedAsPending(t *testing.T) {
	s, sa, _, runRow, _ := scopeAmendmentHeadroomServer(t)
	agent := func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runRow.ID, "mcp:read", "write:scope-amendments")
	}
	w := postAmendment(t, s, runRow.ID, validAmendmentBody, agent)
	if w.Code != http.StatusCreated {
		t.Fatalf("request: %d; %s", w.Code, w.Body.String())
	}
	var created scopeAmendmentResponse
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	sa.lapse(t, created.ID, "run cancelled")

	start := time.Now()
	w = getAmendmentsWait(t, s, runRow.ID, 30, agent)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("wait with only a lapsed row took %s — must return immediately", elapsed)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d; %s", w.Code, w.Body.String())
	}
	var list scopeAmendmentListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].Status != "lapsed" {
		t.Fatalf("items = %+v, want one lapsed item", list.Items)
	}
	if item := list.Items[0]; item.EffectiveScopeFilesAfterApproval != nil || item.MaxFilesChanged != nil || item.DecidedBy != nil {
		t.Errorf("lapsed item = %+v, want no headroom fields and no decided_by", item)
	}
}

// TestDecideScopeAmendment_FailedRunApprove200 (#4127 option-a ruling): on a
// run in state failed — reached through the postgres run repository with the
// lapse hooks fishhawkd installs, the path orchestrator.completeRun takes —
// POST decide approve answers 200, not 409 amendment_lapsed:
// fishhawk_retry_stage reopens a failed run, so its requests stay decidable.
//
// MECHANISM: with failed back in scopeamendment.RunStateLapses the
// run-terminal observer lapses the request on run → failed and the decide
// answers 409 amendment_lapsed (RED).
func TestDecideScopeAmendment_FailedRunApprove200(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	runRepo := run.NewPostgresRepository(pool)
	amendRepo := scopeamendment.NewPostgresRepository(pool)
	if l := scopeamendment.InstallLapseHooks(runRepo, amendRepo, slog.New(slog.NewTextHandler(io.Discard, nil))); l == nil {
		t.Fatal("InstallLapseHooks returned nil for the postgres repositories")
	}
	runRow, err := runRepo.CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	stage, err := runRepo.CreateStage(ctx, run.CreateStageParams{
		RunID: runRow.ID, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	if _, err := runRepo.TransitionRun(ctx, runRow.ID, run.StateRunning); err != nil {
		t.Fatalf("run → running: %v", err)
	}
	a, err := amendRepo.Create(ctx, scopeamendment.CreateParams{
		RunID: runRow.ID, StageID: stage.ID, Reason: "needed",
		Paths: []scopeamendment.PathEntry{{Path: "backend/internal/server/extra.go", Operation: scopeamendment.OperationModify}},
	})
	if err != nil {
		t.Fatalf("create amendment: %v", err)
	}
	cat, reason := run.FailureB, "scope"
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateFailed} {
		var completion *run.StageCompletion
		if to == run.StageStateFailed {
			completion = &run.StageCompletion{FailureCategory: &cat, FailureReason: &reason}
		}
		if _, err := runRepo.TransitionStage(ctx, stage.ID, to, completion); err != nil {
			t.Fatalf("stage → %s: %v", to, err)
		}
	}
	if _, err := runRepo.TransitionRun(ctx, runRow.ID, run.StateFailed); err != nil {
		t.Fatalf("run → failed: %v", err)
	}

	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            runRepo,
		ScopeAmendmentRepo: amendRepo,
		AuditRepo:          audit.NewPostgresRepository(pool),
	})
	w := postDecision(t, s, runRow.ID, a.ID, `{"decision":"approve","reason":"late but valid"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") })
	if w.Code != http.StatusOK {
		t.Fatalf("approve on a failed run's pending request: status = %d, want 200 (a failed run is recoverable); body = %s", w.Code, w.Body.String())
	}
	var resp scopeAmendmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body = %s", err, w.Body.String())
	}
	if resp.Status != string(scopeamendment.StatusApproved) {
		t.Errorf("response status = %q, want approved", resp.Status)
	}
	got, err := amendRepo.GetByID(ctx, a.ID)
	if err != nil || got.Status != scopeamendment.StatusApproved {
		t.Errorf("row after the approve = (%+v, %v), want approved", got, err)
	}
}

// --- #4679 slice-ownership guard ---

// sliceOwnershipFixture is a decomposed parent whose approved plan declares
// sub_plans 0:{docs/a.md}, 1:{docs/b.md}, 2:{pkg/c.go} depends_on [0], with a
// minted child per slice. The requester is child 2, holding a running
// implement stage; slice 0 is its only ancestor and slice 1 a non-ancestor.
type sliceOwnershipFixture struct {
	s        *Server
	rr       *guardCountingRepo
	art      *fakeArtifactRepo
	sa       *fakeScopeAmendmentRepo
	au       *auditFake
	parentID uuid.UUID
	children [3]*run.Run
	stage    *run.Stage
}

func newSliceOwnershipFixture(t *testing.T) *sliceOwnershipFixture {
	t.Helper()
	rr := &guardCountingRepo{orchestratorRepo: newOrchestratorRepo()}
	art := newFakeArtifactRepo()
	sa := newFakeScopeAmendmentRepo()
	au := newAuditFake()
	f := &sliceOwnershipFixture{
		s:  New(Config{Addr: "127.0.0.1:0", RunRepo: rr, ArtifactRepo: art, ScopeAmendmentRepo: sa, AuditRepo: au}),
		rr: rr, art: art, sa: sa, au: au,
	}
	parent := rr.seedRun()
	planStage := rr.seedStage(parent.ID, 0, run.StageStateSucceeded) // Type=plan
	slice := func(title, file string, deps ...int) plan.SubPlanSummary {
		return plan.SubPlanSummary{Title: title, ScopeHint: "x", DependsOn: deps,
			Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: file, Operation: plan.FileOpModify}}}}
	}
	seedPlanArtifactContent(t, art, planStage.ID, &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "s",
		Verification: plan.Verification{TestStrategy: "t", RollbackPlan: "r"},
		Decomposition: &plan.Decomposition{Rationale: "split", SubPlans: []plan.SubPlanSummary{
			slice("docs a", "docs/a.md"),
			slice("docs b", "docs/b.md"),
			slice("pkg c", "pkg/c.go", 0),
		}},
	})
	f.parentID = parent.ID
	for i := range f.children {
		f.children[i] = seedGuardChild(rr, parent.ID, i, run.StateRunning)
	}
	f.stage = rr.seedStage(f.children[2].ID, 0, run.StageStateRunning)
	f.stage.Type = run.StageTypeImplement
	return f
}

func (f *sliceOwnershipFixture) request(t *testing.T, runID uuid.UUID, path string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"paths":[{"path":"` + path + `","operation":"modify"}],"reason":"coupled edit"}`
	return postAmendment(t, f.s, runID, body, func(r *http.Request) *http.Request {
		return withRunBoundIdentity(r, runID, "write:scope-amendments")
	})
}

func (f *sliceOwnershipFixture) decide(t *testing.T, runID, amendmentID uuid.UUID, decision string) *httptest.ResponseRecorder {
	t.Helper()
	return postDecision(t, f.s, runID, amendmentID, `{"decision":"`+decision+`","reason":"r"}`, func(r *http.Request) *http.Request {
		return withOperatorIdentity(r, "write:stages")
	})
}

// seedPending creates a PENDING row on child 2's stage directly through the
// repo, bypassing the request-time check, so the decide-time check is the only
// control in the path.
func (f *sliceOwnershipFixture) seedPending(t *testing.T, path string) uuid.UUID {
	t.Helper()
	a, err := f.sa.Create(context.Background(), scopeamendment.CreateParams{
		RunID: f.children[2].ID, StageID: f.stage.ID, Reason: "seeded",
		Paths: []scopeamendment.PathEntry{{Path: path, Operation: scopeamendment.OperationModify}},
	})
	if err != nil {
		t.Fatalf("seed pending amendment: %v", err)
	}
	return a.ID
}

// payloads returns the decoded payloads of every appended entry in category.
func (f *sliceOwnershipFixture) payloads(t *testing.T, category string) []map[string]any {
	t.Helper()
	f.au.mu.Lock()
	defer f.au.mu.Unlock()
	var out []map[string]any
	for _, p := range f.au.appended {
		if p.Category != category {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(p.Payload, &m); err != nil {
			t.Fatalf("decode %s payload: %v", category, err)
		}
		out = append(out, m)
	}
	return out
}

func (f *sliceOwnershipFixture) countRows(t *testing.T) int {
	t.Helper()
	n, err := f.sa.CountByStage(context.Background(), f.stage.ID)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func conflictOwners(t *testing.T, details map[string]any) []map[string]any {
	t.Helper()
	raw, _ := details["conflicts"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, c := range raw {
		m, _ := c.(map[string]any)
		out = append(out, m)
	}
	return out
}

func TestRequestScopeAmendment_SliceOwnership(t *testing.T) {
	t.Run("non-ancestor path refused before a row is created", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		w := f.request(t, f.children[2].ID, "docs/b.md")
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		code, details := decodeErrorDetails(t, w.Body.Bytes())
		if code != errCodeAmendmentPathOwnedBySibling {
			t.Fatalf("code = %q, want %q", code, errCodeAmendmentPathOwnedBySibling)
		}
		cs := conflictOwners(t, details)
		if len(cs) != 1 || cs[0]["owning_slice"] != float64(1) || cs[0]["owning_child_run_id"] != f.children[1].ID.String() {
			t.Errorf("conflicts = %v, want slice 1 owned by child %s", cs, f.children[1].ID)
		}
		if details["reason"] != sliceOwnershipRefusalReason || details["remedy"] != sliceOwnershipRemedy || details["requested_slice"] != float64(2) {
			t.Errorf("details = %v", details)
		}
		if !strings.Contains(w.Body.String(), "docs/b.md is owned by slice 1") {
			t.Errorf("message does not name the path and owner:\n%s", w.Body.String())
		}
		if n := f.countRows(t); n != 0 {
			t.Errorf("rows on the stage = %d, want 0 (no row, no budget spent)", n)
		}
		refused := f.payloads(t, CategoryScopeAmendmentRefused)
		if len(refused) != 1 || refused[0]["phase"] != "request" {
			t.Fatalf("scope_amendment_refused entries = %v, want one phase=request", refused)
		}
		if len(f.payloads(t, CategoryScopeAmendmentRequested)) != 0 {
			t.Error("a refused request must not write scope_amendment_requested")
		}
	})

	t.Run("ancestor path allowed and recorded", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		if w := f.request(t, f.children[2].ID, "docs/a.md"); w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		req := f.payloads(t, CategoryScopeAmendmentRequested)
		if len(req) != 1 {
			t.Fatalf("requested entries = %d, want 1", len(req))
		}
		so, _ := req[0]["slice_ownership"].(map[string]any)
		owned, _ := so["ancestor_owned"].([]any)
		if so["checked"] != true || len(owned) != 1 || owned[0].(map[string]any)["owning_slice"] != float64(0) {
			t.Errorf("slice_ownership = %v, want checked with ancestor_owned naming slice 0", so)
		}
	})

	t.Run("own-slice path allowed", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		if w := f.request(t, f.children[2].ID, "pkg/c.go"); w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
	})

	t.Run("non-child run payload is byte-identical", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		plain := f.rr.seedRun()
		st := f.rr.seedStage(plain.ID, 0, run.StageStateRunning)
		st.Type = run.StageTypeImplement
		if w := f.request(t, plain.ID, "docs/b.md"); w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		req := f.payloads(t, CategoryScopeAmendmentRequested)
		if len(req) != 1 {
			t.Fatalf("requested entries = %d, want 1", len(req))
		}
		if _, ok := req[0]["slice_ownership"]; ok {
			t.Errorf("a non-child payload carries slice_ownership: %v", req[0])
		}
	})

	t.Run("plan-load error fails open", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		f.art.listErr = errors.New("artifact store outage")
		if w := f.request(t, f.children[2].ID, "docs/b.md"); w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (fail-open):\n%s", w.Code, w.Body.String())
		}
		req := f.payloads(t, CategoryScopeAmendmentRequested)
		so, _ := req[0]["slice_ownership"].(map[string]any)
		if so["checked"] != false || !strings.Contains(so["error"].(string), "artifact store outage") {
			t.Errorf("slice_ownership = %v, want checked=false naming the error", so)
		}
	})

	t.Run("absent parent plan admits", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		bare := f.rr.seedRun() // no plan stage
		child := seedGuardChild(f.rr, bare.ID, 0, run.StateRunning)
		st := f.rr.seedStage(child.ID, 0, run.StageStateRunning)
		st.Type = run.StageTypeImplement
		if w := f.request(t, child.ID, "docs/b.md"); w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		if _, ok := f.payloads(t, CategoryScopeAmendmentRequested)[0]["slice_ownership"]; ok {
			t.Error("an absent plan must leave slice_ownership absent")
		}
	})

	t.Run("sibling list error still refuses, child run id omitted", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		f.rr.listRunsErr = errors.New("list runs down")
		w := f.request(t, f.children[2].ID, "docs/b.md")
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		_, details := decodeErrorDetails(t, w.Body.Bytes())
		cs := conflictOwners(t, details)
		if len(cs) != 1 || cs[0]["owning_slice"] != float64(1) {
			t.Fatalf("conflicts = %v", cs)
		}
		if _, ok := cs[0]["owning_child_run_id"]; ok {
			t.Errorf("owning_child_run_id present despite the list error: %v", cs[0])
		}
	})

	// C3(a): a failed refusal append never turns the refusal into a success.
	t.Run("refusal audit append failure still refuses", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		f.au.appendErrCategory = CategoryScopeAmendmentRefused
		if w := f.request(t, f.children[2].ID, "docs/b.md"); w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 despite the append failure:\n%s", w.Code, w.Body.String())
		}
		if n := f.countRows(t); n != 0 {
			t.Errorf("rows on the stage = %d, want 0", n)
		}
	})
}

func TestDecideScopeAmendment_SliceOwnership(t *testing.T) {
	status := func(t *testing.T, f *sliceOwnershipFixture, id uuid.UUID) scopeamendment.Status {
		t.Helper()
		a, err := f.sa.GetByID(context.Background(), id)
		if err != nil {
			t.Fatalf("read back: %v", err)
		}
		return a.Status
	}

	t.Run("approve of a conflicting pending row refused, row stays pending", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		id := f.seedPending(t, "docs/b.md")
		w := f.decide(t, f.children[2].ID, id, "approve")
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		if code, _ := decodeErrorDetails(t, w.Body.Bytes()); code != errCodeAmendmentPathOwnedBySibling {
			t.Errorf("code = %q", code)
		}
		if !strings.Contains(w.Body.String(), "There is no override: DENY this amendment") {
			t.Errorf("message does not tell the operator to deny:\n%s", w.Body.String())
		}
		if got := status(t, f, id); got != scopeamendment.StatusPending {
			t.Errorf("row status = %q, want pending", got)
		}
		refused := f.payloads(t, CategoryScopeAmendmentRefused)
		if len(refused) != 1 || refused[0]["phase"] != "decide" || refused[0]["amendment_id"] != id.String() {
			t.Fatalf("scope_amendment_refused entries = %v, want one phase=decide naming the amendment", refused)
		}
		if len(f.payloads(t, CategoryScopeAmendmentDecided)) != 0 {
			t.Error("a refused approve must not write scope_amendment_decided")
		}
	})

	t.Run("deny always works", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		id := f.seedPending(t, "docs/b.md")
		if w := f.decide(t, f.children[2].ID, id, "deny"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if got := status(t, f, id); got != scopeamendment.StatusDenied {
			t.Errorf("row status = %q, want denied", got)
		}
	})

	t.Run("approve of an ancestor-path row lands with slice_ownership", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		id := f.seedPending(t, "docs/a.md")
		if w := f.decide(t, f.children[2].ID, id, "approve"); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if got := status(t, f, id); got != scopeamendment.StatusApproved {
			t.Errorf("row status = %q, want approved", got)
		}
		dec := f.payloads(t, CategoryScopeAmendmentDecided)
		so, _ := dec[0]["slice_ownership"].(map[string]any)
		if owned, _ := so["ancestor_owned"].([]any); so["checked"] != true || len(owned) != 1 {
			t.Errorf("decided slice_ownership = %v, want checked with one ancestor_owned", so)
		}
	})

	t.Run("plan-load error fails closed", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		id := f.seedPending(t, "docs/b.md")
		f.art.listErr = errors.New("artifact store outage")
		w := f.decide(t, f.children[2].ID, id, "approve")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		if code, _ := decodeErrorDetails(t, w.Body.Bytes()); code != errCodeSliceOwnershipCheckFailed {
			t.Errorf("code = %q, want %q", code, errCodeSliceOwnershipCheckFailed)
		}
		if got := status(t, f, id); got != scopeamendment.StatusPending {
			t.Errorf("row status = %q, want pending", got)
		}
	})

	t.Run("already-decided conflicting row keeps amendment_already_decided", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		id := f.seedPending(t, "docs/b.md")
		if _, err := f.sa.Decide(context.Background(), scopeamendment.DecideParams{ID: id, Status: scopeamendment.StatusDenied, Reason: "no", DecidedBy: "op"}); err != nil {
			t.Fatalf("pre-decide: %v", err)
		}
		w := f.decide(t, f.children[2].ID, id, "approve")
		if code, _ := decodeErrorDetails(t, w.Body.Bytes()); w.Code != http.StatusConflict || code != "amendment_already_decided" {
			t.Fatalf("status = %d code = %q, want 409 amendment_already_decided", w.Code, code)
		}
	})

	// C3(a): a failed refusal append never turns the refusal into a success.
	t.Run("refusal audit append failure keeps the row pending", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		id := f.seedPending(t, "docs/b.md")
		f.au.appendErrCategory = CategoryScopeAmendmentRefused
		if w := f.decide(t, f.children[2].ID, id, "approve"); w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 despite the append failure:\n%s", w.Code, w.Body.String())
		}
		if got := status(t, f, id); got != scopeamendment.StatusPending {
			t.Errorf("row status = %q, want pending", got)
		}
	})

	// A nil ArtifactRepo is not a second skip: with RunRepo wired, a
	// decomposition child's approve fails CLOSED rather than reading the
	// unreadable parent plan as ABSENT and admitting the path.
	t.Run("nil ArtifactRepo fails closed", func(t *testing.T) {
		f := newSliceOwnershipFixture(t)
		id := f.seedPending(t, "docs/b.md")
		f.s.cfg.ArtifactRepo = nil
		w := f.decide(t, f.children[2].ID, id, "approve")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		if code, _ := decodeErrorDetails(t, w.Body.Bytes()); code != errCodeSliceOwnershipCheckFailed {
			t.Errorf("code = %q, want %q", code, errCodeSliceOwnershipCheckFailed)
		}
		if got := status(t, f, id); got != scopeamendment.StatusPending {
			t.Errorf("row status = %q, want pending", got)
		}
	})

	// C3(c): the nil-RunRepo skip is reachable only in an unconfigured
	// deployment. Such a server cannot FILE a pending amendment (the request
	// route answers 503 without a RunRepo), so the skip can only ever see a
	// row seeded by construction; production fishhawkd wires RunRepo and
	// ScopeAmendmentRepo together (cmd/fishhawkd/serve.go).
	t.Run("nil RunRepo: request route 503s, decide skips the check", func(t *testing.T) {
		sa := newFakeScopeAmendmentRepo()
		s := New(Config{Addr: "127.0.0.1:0", ScopeAmendmentRepo: sa, AuditRepo: newAuditFake()})
		runID := uuid.New()
		w := postAmendment(t, s, runID, validAmendmentBody, func(r *http.Request) *http.Request {
			return withRunBoundIdentity(r, runID, "write:scope-amendments")
		})
		if code, _ := decodeErrorDetails(t, w.Body.Bytes()); w.Code != http.StatusServiceUnavailable || code != "scope_amendment_unconfigured" {
			t.Fatalf("request without RunRepo: status = %d code = %q, want 503 scope_amendment_unconfigured", w.Code, code)
		}
		id := seedAmendment(sa, runID, scopeamendment.StatusPending, "docs/b.md")
		w = postDecision(t, s, runID, id, `{"decision":"approve","reason":"r"}`, func(r *http.Request) *http.Request {
			return withOperatorIdentity(r, "write:stages")
		})
		if w.Code != http.StatusOK {
			t.Fatalf("decide without RunRepo: status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
	})
}

// TestDecideScopeAmendment_ResumeFailure_DecisionResponseUnchanged (#5412
// (19)): a resume that fails (a repository without the decider capability)
// leaves the stage parked and the 200 decision body BYTE-IDENTICAL to the
// no-park case once the run, stage and amendment ids and the timestamps are
// normalised (they differ between the two harnesses by construction).
func TestDecideScopeAmendment_ResumeFailure_DecisionResponseUnchanged(t *testing.T) {
	stamp := regexp.MustCompile(`"\d{4}-\d{2}-\d{2}T[0-9:.]+(Z|[+-]\d{2}:\d{2})"`)
	norm := func(e *amendParkE2E, amendID uuid.UUID, w *httptest.ResponseRecorder) string {
		return stamp.ReplaceAllString(strings.NewReplacer(
			e.runID.String(), "<run>", e.stageID.String(), "<stage>", amendID.String(), "<amendment>",
		).Replace(w.Body.String()), `"<ts>"`)
	}

	plain := amendParkE2ENew(t, amendParkE2EOpts{})
	pa := plain.amendParkSeedPending(t, "backend/internal/server/extra.go")
	wPlain := plain.amendParkDecide(t, pa.ID, "approve")

	e := amendParkE2ENew(t, amendParkE2EOpts{wrapRun: func(r run.Repository) run.Repository {
		real := r.(scopeCompletenessParker)
		return &amendParkParker{Repository: r, park: real.ParkScopeCompletenessAndAppend}
	}})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	e.amendParkParked(t, a.ID)
	w := e.amendParkDecide(t, a.ID, "approve")

	if w.Code != http.StatusOK || wPlain.Code != http.StatusOK {
		t.Fatalf("status = %d (plain %d), want 200: %s", w.Code, wPlain.Code, w.Body.String())
	}
	if got, want := norm(e, a.ID, w), norm(plain, pa.ID, wPlain); got != want {
		t.Errorf("decision body differs from the no-park case:\n got  %s\n want %s", got, want)
	}
	if st := e.amendParkStage(t); st.State != run.StageStateAwaitingScopeDecision {
		t.Errorf("stage = %q, want awaiting_scope_decision (resume failed)", st.State)
	}
}
