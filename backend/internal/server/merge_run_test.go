package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcheckpublisher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// unstableMergeErr is the multi-%w shape githubclient.EnableAutoMerge produces
// on a checks-not-all-passed refusal (E67.56 / #2717): ErrValidation AND
// ErrPullRequestUnstableStatus, carrying the verbatim production GraphQL message
// from run a152a0a5.
func unstableMergeErr() error {
	return fmt.Errorf("%w: %w: enable auto-merge: Pull request Pull request is in unstable status",
		forge.ErrValidation, forge.ErrPullRequestUnstableStatus)
}

// merge_run_test.go pins POST /v0/runs/{run_id}/merge (E48.7 / #1954): the
// operator merge verb. One behavioral test per enumerated failure mode (the
// #1199 rule) plus the happy path, the endpoint-idempotence contract (binding
// approval condition 1), and the deliberate divergence from the delegated arm
// (a review stage awaiting approval does NOT block the human merge).

// postMergeRun posts a {verdict} body with the given identity mutator.
func postMergeRun(t *testing.T, s *Server, runID uuid.UUID, body mergeRunRequest,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	return postMergeRunRaw(t, s, runID, raw, withID)
}

// postMergeRunRaw posts an arbitrary (possibly malformed) body.
func postMergeRunRaw(t *testing.T, s *Server, runID uuid.UUID, raw []byte,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/merge", bytes.NewReader(raw))
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	s.handleMergeRun(w, withID(req))
	return w
}

// withMergeOperator injects an operator token carrying write:approvals — the
// credential the merge verb accepts.
func withMergeOperator(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"write:approvals"},
	}))
}

// seedMergeRun writes a run + stages directly into the autoDriveRepo backing
// store for the merge handler. A nil workflowSpec leaves the acceptance gate
// not-declared (merge admitted).
func seedMergeRun(t *testing.T, repo *autoDriveRepo, runID uuid.UUID, state run.State,
	prURL string, workflowSpec []byte, stages []*run.Stage) *run.Run {
	t.Helper()
	runRow := &run.Run{ID: runID, State: state, WorkflowID: "feature_change", WorkflowSpec: workflowSpec}
	if prURL != "" {
		runRow.PullRequestURL = &prURL
	}
	repo.mu.Lock()
	repo.runs[runID] = runRow
	repo.stagesByRun[runID] = stages
	repo.mu.Unlock()
	return runRow
}

const mergePR = "https://github.com/x/y/pull/7"

// mergeVerdictRows returns every appended merge_verdict_recorded param.
func mergeVerdictRows(au *auditFake) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == CategoryMergeVerdictRecorded {
			out = append(out, au.appended[i])
		}
	}
	return out
}

// orderMerger records, at dispatch time, whether the merge_verdict_recorded row
// was ALREADY appended — pinning the fail-closed ordering (verdict durable
// BEFORE the merge is queued).
type orderMerger struct {
	au               *auditFake
	called           int
	sawRowAtDispatch bool
	err              error
}

func (m *orderMerger) MergePullRequest(_ context.Context, _ *run.Run, _ string) error {
	m.called++
	for _, a := range mergeVerdictRows(m.au) {
		if a.Category == CategoryMergeVerdictRecorded {
			m.sawRowAtDispatch = true
		}
	}
	return m.err
}

func TestMergeRun_HappyPath(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "lgtm — merging"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp mergeRunResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.MergeQueued {
		t.Error("merge_queued = false, want true")
	}
	if resp.AlreadyRecorded {
		t.Error("already_recorded = true on a first POST, want false")
	}
	if resp.PRURL != mergePR {
		t.Errorf("pr_url = %q, want %q", resp.PRURL, mergePR)
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1", merger.called)
	}
	rows := mergeVerdictRows(au)
	if len(rows) != 1 {
		t.Fatalf("merge_verdict_recorded rows = %d, want 1", len(rows))
	}
	if rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorUser {
		t.Errorf("actor kind = %v, want user", rows[0].ActorKind)
	}
	var payload struct {
		Verdict   string `json:"verdict"`
		PRURL     string `json:"pr_url"`
		Delegated bool   `json:"delegated"`
	}
	if err := json.Unmarshal(rows[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Verdict != "lgtm — merging" {
		t.Errorf("payload verdict = %q", payload.Verdict)
	}
	if payload.PRURL != mergePR {
		t.Errorf("payload pr_url = %q, want %q", payload.PRURL, mergePR)
	}
	if payload.Delegated {
		t.Error("payload delegated = true, want false (human merge path)")
	}
}

// TestMergeRun_VerdictAppendedBeforeDispatch pins the fail-closed ordering: the
// verdict row is durable BEFORE the merge helper is dispatched.
func TestMergeRun_VerdictAppendedBeforeDispatch(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, nil)
	merger := &orderMerger{au: au}
	s.cfg.GateMerger = merger
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Fatalf("merger called %d, want 1", merger.called)
	}
	if !merger.sawRowAtDispatch {
		t.Error("merge dispatched before the merge_verdict_recorded row was appended (ordering violated)")
	}
}

func TestMergeRun_Anonymous(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"},
		func(req *http.Request) *http.Request { return req }) // no identity → anonymous
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401:\n%s", w.Code, w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite anonymous")
	}
}

func TestMergeRun_MissingScope(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	withScopeless := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "github:ops", TokenID: "tok-x", Scopes: []string{"read:runs"},
		}))
	}
	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withScopeless)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("insufficient_scope")) {
		t.Errorf("body missing insufficient_scope: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite missing scope")
	}
}

// TestMergeRun_EmptyTokenIDNoScope: a cookie-session identity (empty TokenID,
// no scopes) is rejected 403 — write:approvals is enforced unconditionally, no
// bypass (mirrors vouch).
func TestMergeRun_EmptyTokenIDNoScope(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	withSessionNoScope := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "github:ops", UserID: "u-1", SessionID: "s-1",
		}))
	}
	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withSessionNoScope)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("insufficient_scope")) {
		t.Errorf("body missing insufficient_scope: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite cookie-session without scope")
	}
}

func TestMergeRun_RunBoundTokenForbidden(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	// A run-bound token for THIS run, even carrying write:approvals, is rejected.
	withOwnRunToken := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "mcp:run:" + runID.String(),
			TokenID: "tok-agent",
			Scopes:  []string{"mcp:read", "write:approvals"},
		}))
	}
	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withOwnRunToken)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("run_token_forbidden")) {
		t.Errorf("body missing run_token_forbidden: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite run-bound token rejection")
	}
}

func TestMergeRun_EmptyVerdict(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "   "}, withMergeOperator)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("validation_failed")) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite empty verdict")
	}
}

// TestMergeRun_AllowOverlapEmptyReason pins the override contract's 400
// (E83.61 / #4119): allow_overlap with an empty or whitespace-only
// overlap_reason is validation_failed {field: overlap_reason}, decided before
// any read — an UNKNOWN run id still answers 400, not 404 — and nothing is
// recorded or dispatched.
func TestMergeRun_AllowOverlapEmptyReason(t *testing.T) {
	t.Parallel()
	for name, reason := range map[string]string{"empty": "", "whitespace": " \t\n "} {
		t.Run(name, func(t *testing.T) {
			merger := &fakeMerger{}
			s, _, au := newAutoDriveMergeServer(t, merger)
			w := postMergeRun(t, s, uuid.New(), mergeRunRequest{Verdict: "go", AllowOverlap: true, OverlapReason: reason}, withMergeOperator)
			assertOverlapReasonRefused(t, w)
			if len(mergeVerdictRows(au)) != 0 || merger.called != 0 {
				t.Fatalf("verdict rows = %d, merger called %d; want nothing recorded or dispatched", len(mergeVerdictRows(au)), merger.called)
			}
		})
	}
}

// TestMergeRun_OverlapReasonCap pins approval condition C4: overlap_reason
// over mergeOverlapReasonMaxBytes is 400 validation_failed {field:
// overlap_reason}; exactly at the cap passes validation (an unknown run then
// answers 404).
func TestMergeRun_OverlapReasonCap(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, _, au := newAutoDriveMergeServer(t, merger)
	over := strings.Repeat("x", mergeOverlapReasonMaxBytes+1)
	w := postMergeRun(t, s, uuid.New(), mergeRunRequest{Verdict: "go", AllowOverlap: true, OverlapReason: over}, withMergeOperator)
	assertOverlapReasonRefused(t, w)
	if len(mergeVerdictRows(au)) != 0 || merger.called != 0 {
		t.Fatal("nothing may be recorded or dispatched on an over-cap overlap_reason")
	}
	at := strings.Repeat("x", mergeOverlapReasonMaxBytes)
	if w := postMergeRun(t, s, uuid.New(), mergeRunRequest{Verdict: "go", AllowOverlap: true, OverlapReason: at}, withMergeOperator); w.Code != http.StatusNotFound {
		t.Fatalf("at-cap overlap_reason status = %d, want 404 (validation passed):\n%s", w.Code, w.Body.String())
	}
}

func assertOverlapReasonRefused(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	env := decodeMergeErr(t, w)
	if env.Error.Code != "validation_failed" || env.Error.Details["field"] != "overlap_reason" {
		t.Fatalf("error = %+v, want validation_failed field overlap_reason", env.Error)
	}
}

func TestMergeRun_MalformedBody(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRunRaw(t, s, runID, []byte("{not json"), withMergeOperator)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("validation_failed")) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite malformed body")
	}
}

// TestMergeRun_InvalidRunID covers the 400 on a non-UUID run_id path value.
func TestMergeRun_InvalidRunID(t *testing.T) {
	t.Parallel()
	s, _, au := newAutoDriveMergeServer(t, &fakeMerger{})
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/not-a-uuid/merge",
		bytes.NewReader([]byte(`{"verdict":"go"}`)))
	req.SetPathValue("run_id", "not-a-uuid")
	w := httptest.NewRecorder()
	s.handleMergeRun(w, withMergeOperator(req))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("validation_failed")) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite invalid run_id")
	}
}

// TestMergeRun_GetRunInternalError covers the 500 on a non-NotFound GetRun error.
func TestMergeRun_GetRunInternalError(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	repo.getErr = errBoom

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite GetRun error")
	}
}

// TestMergeRun_PriorVerdictReadError covers the 500 when the idempotency
// prior-verdict read fails (a nil-WorkflowSpec run keeps the acceptance gate
// not-declared so the read error surfaces from the merge_verdict_recorded scan,
// not the acceptance classifier).
func TestMergeRun_PriorVerdictReadError(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	au.listByCategoryErr = errBoom

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times on a prior-verdict read error, want 0", merger.called)
	}
}

// TestMergeRun_AppendError covers the 500 when the verdict append fails — no
// merge is dispatched (the append error precedes dispatch).
func TestMergeRun_AppendError(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	au.appendErrCategory = CategoryMergeVerdictRecorded

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times despite an append failure, want 0", merger.called)
	}
}

func TestMergeRun_RunNotFound(t *testing.T) {
	t.Parallel()
	s, _, au := newAutoDriveMergeServer(t, &fakeMerger{})

	w := postMergeRun(t, s, uuid.New(), mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("run_not_found")) {
		t.Errorf("body missing run_not_found: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written for an unknown run")
	}
}

func TestMergeRun_NoPullRequestURL(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, "", nil, nil) // no PR url

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("run_not_mergeable")) {
		t.Errorf("body missing run_not_mergeable: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("audit written despite no PR url")
	}
}

func TestMergeRun_TerminalRun(t *testing.T) {
	t.Parallel()
	for _, st := range []run.State{run.StateFailed, run.StateCancelled} {
		t.Run(string(st), func(t *testing.T) {
			s, repo, au := newAutoDriveMergeServer(t, &fakeMerger{})
			runID := uuid.New()
			seedMergeRun(t, repo, runID, st, mergePR, nil, nil)

			w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			if !bytes.Contains(w.Body.Bytes(), []byte("run_not_mergeable")) {
				t.Errorf("body missing run_not_mergeable: %s", w.Body.String())
			}
			if len(mergeVerdictRows(au)) != 0 {
				t.Errorf("audit written despite %s run", st)
			}
		})
	}
}

// --- acceptance gate matrix -------------------------------------------------

// acceptanceMergeStages materializes the plan/implement/acceptance stages the
// acceptance spec declares, with the acceptance stage in accState.
func acceptanceMergeStages(runID uuid.UUID, accState run.StageState) []*run.Stage {
	return []*run.Stage{
		{ID: uuid.New(), RunID: runID, Sequence: 0, Type: run.StageTypePlan, State: run.StageStateSucceeded},
		{ID: uuid.New(), RunID: runID, Sequence: 1, Type: run.StageTypeImplement, State: run.StageStateSucceeded},
		{ID: uuid.New(), RunID: runID, Sequence: 2, Type: run.StageTypeAcceptance, State: accState},
	}
}

func TestMergeRun_AcceptancePending_Blocks(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateRunning))

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("acceptance_gate_not_passed")) {
		t.Errorf("body missing acceptance_gate_not_passed: %s", w.Body.String())
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0 (acceptance pending blocks)", merger.called, len(mergeVerdictRows(au)))
	}
}

func TestMergeRun_AcceptanceFailed_Blocks(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded))
	seedAcceptanceOutcome(au, runID, 6, acceptanceVerdictFailed)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0 (failed verdict blocks)", merger.called, len(mergeVerdictRows(au)))
	}
}

func TestMergeRun_AcceptanceOutcomeUnknown_Blocks(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded)) // terminal, no verdict

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0 (outcome unknown blocks)", merger.called, len(mergeVerdictRows(au)))
	}
}

// TestMergeRun_AcceptanceVerdictUnshipped_409 (E72.11 / #3447): a succeeded
// acceptance stage carrying a LIVE acceptance_verdict_unshipped marker refuses
// the merge 409 acceptance_gate_not_passed with acceptance_gate_state
// acceptance_verdict_unshipped, even over a stale earlier passed outcome.
// Counterfactual: widen acceptanceGateAdmitsMerge to admit the state → RED.
func TestMergeRun_AcceptanceVerdictUnshipped_409(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	stages := acceptanceMergeStages(runID, run.StageStateSucceeded)
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, []byte(autoDriveAcceptanceSpecYAML), stages)
	accID := stages[2].ID
	seedStageScoped(au, runID, accID, CategoryAcceptanceDispatched, 2)
	seedStageScopedOutcome(au, runID, accID, 5, acceptanceVerdictPassed) // stale first attempt
	seedStageScoped(au, runID, accID, CategoryAcceptanceReopened, 6)
	seedStageScoped(au, runID, accID, CategoryAcceptanceDispatched, 7)
	seedStageScoped(au, runID, accID, CategoryAcceptanceVerdictUnshipped, 9)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	for _, want := range []string{"acceptance_gate_not_passed", `"acceptance_gate_state":"acceptance_verdict_unshipped"`} {
		if !bytes.Contains(w.Body.Bytes(), []byte(want)) {
			t.Errorf("body missing %s: %s", want, w.Body.String())
		}
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0 (unshipped verdict blocks)", merger.called, len(mergeVerdictRows(au)))
	}
}

func TestMergeRun_AcceptanceReadError_Blocks(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded))
	au.listByCategoryErr = errBoom

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times on an acceptance read error, want 0 (fail-closed)", merger.called)
	}
}

func TestMergeRun_AcceptancePassed_Proceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded))
	seedAcceptanceOutcome(au, runID, 6, acceptanceVerdictPassed)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (passed acceptance proceeds)", merger.called)
	}
}

func TestMergeRun_AcceptanceSkippedOutOfScope_Proceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	stages := acceptanceMergeStages(runID, run.StageStateSucceeded)
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), stages)
	seedAcceptanceSkipMarker(au, runID, stages[2].ID)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (skip-settled acceptance proceeds)", merger.called)
	}
}

// TestMergeRun_AcceptanceNotValidated_Proceeds pins the #2347 merge-admission
// branch: a short-circuited acceptance stage that verified ZERO criteria is
// merge-ELIGIBLE. This is the deliberate scope boundary of #2347 — the change
// makes the outcome HONEST (a distinct verdict, gate state, next_actions state
// and status-comment row), it does NOT make it obstructive. Blocking here would
// strand every no-live-target run at a 409 with no verb to clear it.
func TestMergeRun_AcceptanceNotValidated_Proceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded))
	seedAcceptanceOutcome(au, runID, 6, acceptanceVerdictNotValidated)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 — a not_validated verdict is merge-eligible (#2347):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (not-validated acceptance proceeds)", merger.called)
	}
}

// TestMergeRun_ReviewAwaitingApprovalDoesNotBlock is the deliberate divergence
// from the delegated arm: a review stage parked at awaiting_approval does NOT
// block the human merge (resolveReviewStageOnMerge settles it ON merge; blocking
// would deadlock the merge path).
func TestMergeRun_ReviewAwaitingApprovalDoesNotBlock(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	stages := []*run.Stage{
		{ID: uuid.New(), RunID: runID, Sequence: 0, Type: run.StageTypeImplement, State: run.StageStateSucceeded},
		{ID: uuid.New(), RunID: runID, Sequence: 1, Type: run.StageTypeReview, State: run.StageStateAwaitingApproval},
	}
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, stages) // no acceptance spec → not-declared

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (review awaiting_approval must not block):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1", merger.called)
	}
	if len(mergeVerdictRows(au)) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1", len(mergeVerdictRows(au)))
	}
}

// TestMergeRun_NilMerger_NoWrite: the 503 fail-closed BEFORE any write — a nil
// merge seam returns 503 and appends NO verdict row.
func TestMergeRun_NilMerger_NoWrite(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, nil) // GateMerger nil
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("merge_seam_unconfigured")) {
		t.Errorf("body missing merge_seam_unconfigured: %s", w.Body.String())
	}
	if len(mergeVerdictRows(au)) != 0 {
		t.Error("verdict row appended despite nil merger (fail-closed ordering violated)")
	}
}

// TestMergeRun_Unconfigured: nil RunRepo/AuditRepo → 503.
func TestMergeRun_Unconfigured(t *testing.T) {
	t.Parallel()
	s := New(Config{Addr: "127.0.0.1:0"})
	w := postMergeRun(t, s, uuid.New(), mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("merge_unconfigured")) {
		t.Errorf("body missing merge_unconfigured: %s", w.Body.String())
	}
}

// TestMergeRun_MergeDispatchFailed_502 pins the 502: the verdict row is durable
// but the merge dispatch failed (retryable).
func TestMergeRun_MergeDispatchFailed_502(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: errBoom}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("merge_dispatch_failed")) {
		t.Errorf("body missing merge_dispatch_failed: %s", w.Body.String())
	}
	// The verdict row IS durable despite the dispatch failure.
	if len(mergeVerdictRows(au)) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1 (verdict durable on 502)", len(mergeVerdictRows(au)))
	}
}

// TestHandleMergeRun_UnstableDispatch_ChecksPending is the E67.56 / #2717 core:
// a merger returning the unstable-status-wrapped sentinel yields 409
// merge_checks_pending — an expected precondition, not a 502 fault. The body
// names the checks-not-all-passed precondition AND the already-FAILED
// possibility (binding condition 1), does NOT prescribe "retry the merge", and
// the verdict row is durable. Counterfactual: deleting the step-6 branch makes
// this test RED (the unstable error falls through to the generic 502).
func TestHandleMergeRun_UnstableDispatch_ChecksPending(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: unstableMergeErr()}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error.Code != "merge_checks_pending" {
		t.Errorf("error code = %q, want merge_checks_pending", env.Error.Code)
	}
	// Binding condition 1: honest wording. The message must name the
	// checks-not-all-passed precondition and the already-FAILED possibility, and
	// must NOT prescribe the remedy that cannot work.
	if !strings.Contains(env.Error.Message, "have not all passed") {
		t.Errorf("message must name the checks-not-all-passed precondition: %q", env.Error.Message)
	}
	if !strings.Contains(env.Error.Message, "FAILED") {
		t.Errorf("message must name the already-failed-check possibility: %q", env.Error.Message)
	}
	if strings.Contains(env.Error.Message, "retry the merge") {
		t.Errorf("message must NOT prescribe 'retry the merge' (a remedy that cannot work): %q", env.Error.Message)
	}
	if env.Error.Details["reason"] != "checks_pending" {
		t.Errorf("details.reason = %v, want checks_pending", env.Error.Details["reason"])
	}
	if env.Error.Details["pr_url"] != mergePR {
		t.Errorf("details.pr_url = %v, want %q", env.Error.Details["pr_url"], mergePR)
	}
	if _, ok := env.Error.Details["verdict_sequence"]; !ok {
		t.Errorf("details missing verdict_sequence: %v", env.Error.Details)
	}
	// The verdict row IS durable despite the checks-pending refusal.
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1 (verdict durable on the 409)", len(rows))
	}
}

// TestMergeRun_UngatedMergeConflictKeepsDispatchFailed502 pins (#4641) that
// merge_head_moved fires only on a PINNED dispatch: this fixture's
// merge-candidate gate admits ungated (no GitHub client, ADR-090 D7), so
// gate.HeadSHA is empty, the dispatch is unpinned (the merger receives ""),
// and a forge.ErrMergeConflict keeps the generic 502 merge_dispatch_failed.
func TestMergeRun_UngatedMergeConflictKeepsDispatchFailed502(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: fmt.Errorf("enable auto-merge: %w", forge.ErrMergeConflict)}
	s, repo, _ := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusBadGateway || !bytes.Contains(w.Body.Bytes(), []byte("merge_dispatch_failed")) {
		t.Fatalf("status = %d %s, want 502 merge_dispatch_failed (an unpinned conflict is not head-moved)", w.Code, w.Body.String())
	}
	if bytes.Contains(w.Body.Bytes(), []byte(mergeCodeHeadMoved)) {
		t.Errorf("an unpinned ErrMergeConflict must not answer %s: %s", mergeCodeHeadMoved, w.Body.String())
	}
	if merger.called != 1 || merger.gotHead != "" {
		t.Fatalf("merger called %d with head %q, want 1 unpinned call", merger.called, merger.gotHead)
	}
}

// TestHandleMergeRun_GenericDispatchFailure_Still502 is the counterfactual for
// the not-swallowed criterion: a plain (non-sentinel) dispatch error still
// yields 502 merge_dispatch_failed. Widening the checks-pending branch past the
// unstable sentinel would turn this RED.
func TestHandleMergeRun_GenericDispatchFailure_Still502(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: errBoom}
	s, repo, _ := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("merge_dispatch_failed")) {
		t.Errorf("body missing merge_dispatch_failed: %s", w.Body.String())
	}
	if bytes.Contains(w.Body.Bytes(), []byte("merge_checks_pending")) {
		t.Errorf("a generic dispatch error must NOT be classified as checks-pending: %s", w.Body.String())
	}
}

// TestHandleMergeRun_ChecksPending_IdempotentAcrossWait is binding condition 4's
// committed-state control: across a 409 (unstable), a second 409 (unstable), and
// a final 200 (healthy) there is EXACTLY ONE merge_verdict_recorded row — the
// durability/idempotence contract pinned on persisted state, not on a
// byte-identical error. The final POST re-dispatches with already_recorded:true.
// Deleting the step-6 branch makes this RED (the first two POSTs would 502).
func TestHandleMergeRun_ChecksPending_IdempotentAcrossWait(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: unstableMergeErr()}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	// POST 1: checks pending → 409, verdict recorded.
	w1 := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w1.Code != http.StatusConflict {
		t.Fatalf("POST 1 status = %d, want 409:\n%s", w1.Code, w1.Body.String())
	}
	// POST 2: still checks pending → 409, no duplicate append.
	w2 := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go again"}, withMergeOperator)
	if w2.Code != http.StatusConflict {
		t.Fatalf("POST 2 status = %d, want 409:\n%s", w2.Code, w2.Body.String())
	}
	// POST 3: checks cleared → the merge queues.
	merger.err = nil
	w3 := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go final"}, withMergeOperator)
	if w3.Code != http.StatusOK {
		t.Fatalf("POST 3 status = %d, want 200:\n%s", w3.Code, w3.Body.String())
	}
	var resp3 mergeRunResponse
	if err := json.Unmarshal(w3.Body.Bytes(), &resp3); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp3.AlreadyRecorded {
		t.Error("POST 3 already_recorded = false, want true (the verdict was recorded on POST 1)")
	}
	if !resp3.MergeQueued {
		t.Error("POST 3 merge_queued = false, want true (the merge re-dispatches once checks clear)")
	}
	// EXACTLY ONE merge_verdict_recorded row across all three POSTs.
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d after three POSTs, want 1 (no duplicate across the wait)", len(rows))
	}
}

// TestMergeRun_Idempotent_RepeatedPost is binding condition 1: a repeated POST
// appends NO duplicate row, responds already_recorded:true, and STILL
// re-dispatches the merge (so a 502-then-reinvoke re-queues without duplicating
// the verdict).
func TestMergeRun_Idempotent_RepeatedPost(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w1 := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w1.Code != http.StatusOK {
		t.Fatalf("first POST status = %d, want 200:\n%s", w1.Code, w1.Body.String())
	}
	w2 := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go again"}, withMergeOperator)
	if w2.Code != http.StatusOK {
		t.Fatalf("second POST status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var resp2 mergeRunResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp2.AlreadyRecorded {
		t.Error("second POST already_recorded = false, want true")
	}
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d after two POSTs, want 1 (no duplicate)", len(rows))
	}
	if merger.called != 2 {
		t.Errorf("merger called %d times, want 2 (re-dispatch on every POST)", merger.called)
	}
}

// TestEarliestMergeVerdictSequence pins the chain-stable min: the earliest
// (smallest) sequence wins regardless of slice order (the reassignment branch).
func TestEarliestMergeVerdictSequence(t *testing.T) {
	t.Parallel()
	entries := []*audit.Entry{{Sequence: 9}, {Sequence: 3}, {Sequence: 7}}
	if got := earliestMergeVerdictSequence(entries); got != 3 {
		t.Errorf("earliestMergeVerdictSequence = %d, want 3", got)
	}
	if got := earliestMergeVerdictSequence([]*audit.Entry{{Sequence: 42}}); got != 42 {
		t.Errorf("earliestMergeVerdictSequence(single) = %d, want 42", got)
	}
}

// mergeAppendAudit wraps auditFake to drive the concurrent-merge-race branch of
// handleMergeRun without real Postgres. AppendChained returns appendErr for the
// merge_verdict_recorded category (letting a test inject audit.ErrMergeVerdictDuplicate
// or a foreign-constraint 23505); ListForRunByCategory returns empty on the FIRST
// merge-verdict read when firstMergeListEmpty is set, so the handler reaches the
// append branch even though the winner's row is already seeded (recovered by the
// re-read).
type mergeAppendAudit struct {
	*auditFake
	appendErr           error
	firstMergeListEmpty bool
	mergeListCalls      int
}

func (a *mergeAppendAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryMergeVerdictRecorded && a.appendErr != nil {
		return nil, a.appendErr
	}
	return a.auditFake.AppendChained(ctx, p)
}

func (a *mergeAppendAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == CategoryMergeVerdictRecorded {
		a.mergeListCalls++
		if a.firstMergeListEmpty && a.mergeListCalls == 1 {
			return nil, nil
		}
	}
	return a.auditFake.ListForRunByCategory(ctx, runID, category)
}

// seedMergeVerdict seeds a committed merge_verdict_recorded row (the race
// winner) into the fake's history so the loser's re-read can recover it.
func seedMergeVerdict(au *auditFake, runID uuid.UUID, seq int64) {
	rid := runID
	p, _ := json.Marshal(map[string]any{"verdict": "winner", "pr_url": mergePR, "delegated": false})
	au.mu.Lock()
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Category: CategoryMergeVerdictRecorded, Sequence: seq, Payload: p,
	})
	au.mu.Unlock()
}

// TestMergeRun_ConcurrentRaceLoser_Benign is binding condition 1's benign path:
// AppendChained loses the partial-unique-index race (returns the
// merge-verdict-index duplicate). The handler re-reads the winner's row,
// responds 200 already_recorded with the WINNER's sequence, appends NO duplicate,
// and STILL dispatches the merge.
func TestMergeRun_ConcurrentRaceLoser_Benign(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	seedMergeVerdict(au, runID, 77) // the winner's committed row
	s.cfg.AuditRepo = &mergeAppendAudit{
		auditFake:           au,
		appendErr:           audit.ErrMergeVerdictDuplicate,
		firstMergeListEmpty: true,
	}

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (benign concurrent-race loser):\n%s", w.Code, w.Body.String())
	}
	var resp mergeRunResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.AlreadyRecorded {
		t.Error("already_recorded = false, want true (race loser recovers the winner's verdict)")
	}
	if resp.VerdictSequence != 77 {
		t.Errorf("verdict_sequence = %d, want 77 (the winner's sequence)", resp.VerdictSequence)
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (race loser still dispatches the merge)", merger.called)
	}
	// No duplicate appended — the winner is the seeded row, the loser's append
	// was rejected.
	if rows := mergeVerdictRows(au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded appended rows = %d, want 0 (no duplicate on the race loser)", len(rows))
	}
}

// TestMergeRun_DuplicateOnDifferentConstraint_500 is binding condition 1's
// scoping guard: a 23505 on a DIFFERENT constraint (e.g. the (run_id, sequence)
// / hash-chain uniqueness) is NOT the benign merge-verdict race and must stay a
// 500 — never swallowed, never dispatched.
func TestMergeRun_DuplicateOnDifferentConstraint_500(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	s.cfg.AuditRepo = &mergeAppendAudit{
		auditFake: au,
		// A unique_violation on an unrelated constraint — not the merge-verdict index.
		appendErr: &pgconn.PgError{Code: "23505", ConstraintName: "audit_entries_run_id_sequence_key"},
	}

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (foreign-constraint 23505 must not be swallowed):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times on an unrelated integrity failure, want 0", merger.called)
	}
}

// TestMergeRun_RaceLoserNoWinnerOnReread_500 is binding condition 1's defensive
// fail-closed branch: the merge-verdict duplicate is caught but the re-read
// finds NO winner row (unreachable in practice — the index guarantees the
// winner is committed — but the handler must fail closed rather than fabricate a
// verdict_sequence and dispatch on a phantom winner).
func TestMergeRun_RaceLoserNoWinnerOnReread_500(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	// No winner seeded: both the first read and the re-read come back empty.
	s.cfg.AuditRepo = &mergeAppendAudit{
		auditFake: au,
		appendErr: audit.ErrMergeVerdictDuplicate,
	}

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (duplicate caught but no winner on re-read → fail closed):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times on a phantom-winner re-read, want 0 (no dispatch)", merger.called)
	}
}

// TestMergeRun_RaceLoserRereadError_500 covers the re-read failure branch: the
// merge-verdict duplicate is caught, but the re-read of ListForRunByCategory
// itself errors. The handler surfaces a 500 and does NOT dispatch the merge.
func TestMergeRun_RaceLoserRereadError_500(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	// The first merge-verdict read is short-circuited to empty; the re-read
	// delegates to auditFake, which now fails.
	au.listByCategoryErr = errBoom
	s.cfg.AuditRepo = &mergeAppendAudit{
		auditFake:           au,
		appendErr:           audit.ErrMergeVerdictDuplicate,
		firstMergeListEmpty: true,
	}

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (re-read after duplicate failed):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times on a failed re-read, want 0 (no dispatch)", merger.called)
	}
}

// TestMergeRun_ReinvokeAfter502_ReQueues models the 502-then-reinvoke: the
// first POST's merge dispatch fails (502, verdict durable); the reinvoke finds
// the existing row, appends none, and RE-queues the merge successfully.
func TestMergeRun_ReinvokeAfter502_ReQueues(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: errBoom}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w1 := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w1.Code != http.StatusBadGateway {
		t.Fatalf("first POST status = %d, want 502:\n%s", w1.Code, w1.Body.String())
	}
	// The merge seam recovers; the reinvoke re-queues.
	merger.err = nil
	w2 := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w2.Code != http.StatusOK {
		t.Fatalf("reinvoke status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var resp mergeRunResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.AlreadyRecorded {
		t.Error("reinvoke already_recorded = false, want true (no duplicate verdict)")
	}
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1 (verdict recorded exactly once across a 502+reinvoke)", len(rows))
	}
	if merger.called != 2 {
		t.Errorf("merger called %d times, want 2 (failed dispatch + successful re-queue)", merger.called)
	}
}

// TestMergeRun_AcceptanceArbitrated_Proceeds pins the E66.37 / #2474 merge
// admission: a FAILED acceptance verdict whose paged triage an operator
// discharged is merge-eligible, and the merge still records the operator's
// merge_verdict_recorded entry — which is the whole point of the verb. Before
// this the operator's only route was to leave the blessed path and hand-merge,
// losing that entry.
func TestMergeRun_AcceptanceArbitrated_Proceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded))
	seedAcceptanceOutcome(au, runID, 6, acceptanceVerdictFailed)
	seedArbitration(au, runID, 7, 6)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "merging on an arbitrated acceptance failure"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 — an arbitrated acceptance failure is merge-eligible (#2474):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (arbitrated acceptance proceeds)", merger.called)
	}
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Fatalf("merge_verdict_recorded rows = %d, want 1 — the audited merge verdict is the reason to stay on the blessed path", len(rows))
	}
}

// TestMergeRun_AcceptanceArbitrationForOlderOutcome_Blocks pins the invalidation
// at the MERGE surface: an acceptance re-run recorded a NEWER failed verdict, so
// the prior arbitration no longer names the current outcome and the merge is
// refused again. Without the sequence binding this would merge on a stale
// discharge.
func TestMergeRun_AcceptanceArbitrationForOlderOutcome_Blocks(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded))
	seedAcceptanceOutcome(au, runID, 6, acceptanceVerdictFailed)
	seedArbitration(au, runID, 7, 6)
	seedAcceptanceOutcome(au, runID, 20, acceptanceVerdictFailed) // re-run

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0 (a superseded arbitration must not admit a merge)",
			merger.called, len(mergeVerdictRows(au)))
	}
}

// TestMergeRun_AcceptanceUndecidable_Proceeds is the #2512 merge-admission pin
// for the OPERATOR merge endpoint. It is the substance of this slice: since
// #2474 all three merge consumers route through the single
// acceptanceGateAdmitsMerge predicate, so the production change that makes
// acceptance_undecidable mergeable is one predicate edit — and a predicate edit
// nobody exercises from the endpoint is exactly the half-wired state #2512's
// scope floor names. This asserts the endpoint itself does NOT 409
// acceptance_gate_not_passed and DOES reach the merge seam.
//
// Counterfactual: remove acceptanceGateUndecidable from acceptanceGateAdmitsMerge
// and this goes RED on the 409 (observed — see the PR Notes table).
func TestMergeRun_AcceptanceUndecidable_Proceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR,
		[]byte(autoDriveAcceptanceSpecYAML), acceptanceMergeStages(runID, run.StageStateSucceeded))
	seedAcceptanceOutcome(au, runID, 6, acceptanceVerdictUndecidable)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 — an undecidable verdict is merge-eligible (#2512):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (undecidable acceptance proceeds)", merger.called)
	}
}

// --- E64.14 / #3109: merge-conflict precondition ---

// mergeConflictGitHub serves GET /repos/{owner}/{repo}/pulls/{number} for the
// merge endpoint's conflict precondition: it emits the mergeable /
// mergeable_state pair under test (mergeable is a raw JSON token so a test can
// drive "true"/"false"/"null"), or a non-2xx to exercise the GetPullRequest
// fail-open path.
type mergeConflictGitHub struct {
	mergeable      string // raw JSON: "true" | "false" | "null"
	mergeableState string
	prStatus       int // 0 => 200
	behind         int // commits the ADR-090 behind-probe reports (0 => up to date)
}

func newMergeConflictGitHubClient(t *testing.T, stub *mergeConflictGitHub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}",
		func(w http.ResponseWriter, _ *http.Request) {
			if stub.prStatus != 0 && stub.prStatus != http.StatusOK {
				w.WriteHeader(stub.prStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"node_id":"PR_x","state":"open","mergeable":%s,"mergeable_state":%q,"head":{"sha":"H"},"base":{"ref":"main"}}`,
				stub.mergeable, stub.mergeableState)
		})
	// The ADR-090 merge-candidate gate (which runs after this guard) probes
	// behind-ness on every fully wired run; answer "up to date" so these
	// #3109 fixtures exercise the conflict guard alone.
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{basehead...}",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			commits := make([]string, 0, stub.behind)
			for i := 0; i < stub.behind; i++ {
				commits = append(commits, fmt.Sprintf(`{"sha":"b%d"}`, i))
			}
			fmt.Fprintf(w, `{"commits":[%s]}`, strings.Join(commits, ","))
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL,
		Tokens: &fakeTokenProvider{tok: "ghs_t"},
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		AppJWT: func() (string, error) { return "ghs_jwt", nil },
	}
}

// seedMergeConflictRun seeds a merge-ready run with the repo + installation the
// conflict precondition needs to reach GetPullRequest, and wires the GitHub stub
// onto the server.
func seedMergeConflictRun(t *testing.T, s *Server, repo *autoDriveRepo, runID uuid.UUID, gh *githubclient.Client) {
	t.Helper()
	runRow := seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	runRow.Repo = "x/y"
	runRow.InstallationID = instID(42)
	s.cfg.GitHub = gh
}

// TestMergeRunConflictingPRRefused (m1) pins the dirty-state refusal AS A
// DISCRIMINATING signal: a PR with mergeable==TRUE (so the documented boolean
// does NOT indicate a conflict) and mergeable_state=="dirty" still returns 409
// merge_conflicting with the resolution path. Because mergeable is true here,
// `dirty` is the ONLY conflicting signal — deleting the `MergeableState ==
// "dirty"` predicate in prMergeConflicting turns THIS test RED (the POST returns
// 200 and dispatches), which the earlier mergeable:false fixture could not show
// (mergeable:false independently fired the refusal, and is pinned separately by
// m2 / TestMergeRun_ConflictMergeableFalse). Counterfactual c1: deleting the
// prMergeConflicting call site OR the dirty predicate turns this RED.
func TestMergeRunConflictingPRRefused(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	// mergeable:TRUE with state "dirty" — dirty is the SOLE conflicting signal.
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{mergeable: "true", mergeableState: "dirty"})
	seedMergeConflictRun(t, s, repo, runID, gh)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error.Code != "merge_conflicting" {
		t.Errorf("error code = %q, want merge_conflicting", env.Error.Code)
	}
	if !strings.Contains(env.Error.Message, "fishhawk_vouch_commit") {
		t.Errorf("message must name the resolve-then-vouch path: %q", env.Error.Message)
	}
	if env.Error.Details["mergeable_state"] != "dirty" {
		t.Errorf("details.mergeable_state = %v, want dirty", env.Error.Details["mergeable_state"])
	}
	if env.Error.Details["pr_url"] != mergePR {
		t.Errorf("details.pr_url = %v, want %q", env.Error.Details["pr_url"], mergePR)
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (conflict refused before dispatch)", merger.called)
	}
	if rows := mergeVerdictRows(au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded rows = %d, want 0 (refused before append)", len(rows))
	}
}

// TestMergeRun_ConflictMergeableFalse (m2) pins the DOCUMENTED signal as
// sufficient ON ITS OWN (binding condition 2): mergeable==false with a NON-dirty
// mergeable_state still returns 409, so mergeable_state can never quietly become
// the only path.
func TestMergeRun_ConflictMergeableFalse(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	// mergeable:false but state is NOT "dirty" — only the boolean fires here.
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{mergeable: "false", mergeableState: "unknown"})
	seedMergeConflictRun(t, s, repo, runID, gh)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (documented mergeable==false is sufficient):\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("merge_conflicting")) {
		t.Errorf("body missing merge_conflicting: %s", w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0", merger.called)
	}
	if rows := mergeVerdictRows(au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded rows = %d, want 0", len(rows))
	}
}

// TestMergeRun_NullMergeableProceeds (m3) pins the conflict guard's fail-open
// on a still-computing PR: mergeable==null + mergeable_state=="unknown" is
// never merge_conflicting (treating null as a conflict would refuse every
// freshly-opened PR). The fixture is PINNED (the gate head is the PR head), so
// since #4676 the readiness pre-read answers it 409 merge_checks_pending
// reason not_merge_ready (resumable) after the durable verdict, and nothing is
// dispatched or armed.
func TestMergeRun_NullMergeableProceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{mergeable: "null", mergeableState: "unknown"})
	seedMergeConflictRun(t, s, repo, runID, gh)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	env := decodeMergeErr(t, w)
	if w.Code != http.StatusConflict || env.Error.Code != "merge_checks_pending" || env.Error.Details["reason"] != "not_merge_ready" ||
		env.Error.Details["resumable"] != true {
		t.Fatalf("status = %d, want 409 merge_checks_pending not_merge_ready resumable (never merge_conflicting):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (the pinned pre-read refuses before dispatch)", merger.called)
	}
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1", len(rows))
	}
}

// TestMergeRun_BlockedStateProceeds pins the predicate's narrowness (binding
// condition 2 / risk assumption): mergeable_state=="blocked" with
// mergeable==true is not a conflict, so the conflict guard lets it through.
// The fixture is PINNED, so since #4676 the readiness pre-read then answers
// 409 merge_checks_pending reason not_merge_ready and nothing is dispatched. (A BEHIND branch is
// refused by the ADR-090 merge-candidate gate that follows; this fixture's
// compare answers up to date, so only the conflict guard is exercised.)
func TestMergeRun_BlockedStateProceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, _ := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{mergeable: "true", mergeableState: "blocked"})
	seedMergeConflictRun(t, s, repo, runID, gh)

	var logs bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	env := decodeMergeErr(t, w)
	if w.Code != http.StatusConflict || env.Error.Code != "merge_checks_pending" || env.Error.Details["mergeable_state"] != "blocked" {
		t.Fatalf("status = %d, want 409 merge_checks_pending not_merge_ready blocked (blocked is not a conflict):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (the pinned pre-read refuses blocked)", merger.called)
	}
	// ADR-112 (#4619): the merge endpoint no longer runs the #4086
	// approval-dismissed check (the gate view keeps it advisory), so the
	// handler logs no fail-open line; the helper's own fail-open branch is
	// still pinned on its result.
	if strings.Contains(logs.String(), "approval-dismissed check undetermined") {
		t.Errorf("merge log records the removed approval-dismissed check:\n%s", logs.String())
	}
	res := s.approvalDismissedCheck(context.Background(), repo.runs[runID])
	if res.Determined || res.Refusal != nil || !strings.Contains(res.Undetermined, "reviews read failed") {
		t.Errorf("approvalDismissedCheck = %+v, want undetermined (reviews read failed) and no refusal", res)
	}
}

// TestMergeRun_GetPRErrorProceeds (m5) pins the CONFLICT guard's fail-open on
// a GetPullRequest error: the guard does not refuse merge_conflicting on an
// unresolved signal. Since ADR-090 (E83.33 / #4018) the merge-candidate gate
// that follows it FAILS CLOSED on the same read once every anchor resolved
// (D7, deliberately stricter than #3109), so the request is answered 502
// merge_candidate_check_failed — proving the conflict guard let it through —
// and nothing is recorded or dispatched.
func TestMergeRun_GetPRErrorProceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{prStatus: http.StatusInternalServerError})
	seedMergeConflictRun(t, s, repo, runID, gh)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusBadGateway || decodeMergeErr(t, w).Error.Code != mergeCodeCandidateCheckFailed {
		t.Fatalf("status = %d body = %s, want 502 merge_candidate_check_failed (the conflict guard fails open; D7 fails closed)", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (D7 fails closed)", merger.called)
	}
	if rows := mergeVerdictRows(au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded rows = %d, want 0", len(rows))
	}
}

// TestMergeRun_NoInstallationProceeds (m6) pins the fail-open when the run
// carries no installation id: the guard cannot call GitHub, so it proceeds. (The
// dirty stub would refuse if it were reached — proving the installation guard,
// not the GitHub stub, is what lets the dispatch through.)
func TestMergeRun_NoInstallationProceeds(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, _ := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{mergeable: "false", mergeableState: "dirty"})
	runRow := seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	runRow.Repo = "x/y"
	runRow.InstallationID = nil // no installation → guard cannot reach GitHub
	s.cfg.GitHub = gh

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (no installation fails open):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1", merger.called)
	}
}

// TestMergeRunConflictingRecordsNoVerdict (c2) is the COMMITTED-STATE
// counterfactual: after a conflict refusal it reads the audit chain and asserts
// ZERO merge_verdict_recorded rows. A refusal and a dispatch failure both return
// an error envelope, so deleting the guard reddens on committed STATE (a verdict
// row now appears), not on error identity — the pin binding condition c2
// requires, and it must NOT be replaced by an error-string assertion.
func TestMergeRunConflictingRecordsNoVerdict(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{mergeable: "false", mergeableState: "dirty"})
	seedMergeConflictRun(t, s, repo, runID, gh)

	_ = postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)

	if rows := mergeVerdictRows(au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded rows = %d after a conflict refusal, want 0 (guard runs before the append)", len(rows))
	}
}

// --- E64.42 / #3159: pre-merge audit-check republish ------------------------

// newMergeRepublishServer builds the operator-merge server with the audit
// stack AND the Check Run publisher wired, both fed by the SAME shared ordered
// call log as the merge seam. Returns the server, the run, and the log.
//
// The run is seeded merge-ready with no workflow spec, so the acceptance gate
// is not-declared and admits the merge — the pre-merge republish sits AFTER
// that guard, so a fixture that failed it would never reach the control.
func newMergeRepublishServer(t *testing.T, log *mergeOrderLog, publishErr error, mergeErr error) (*Server, *run.Run, *orderedLogMerger) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditCompleteAuditFake()
	arts := newFakeArtifactRepo()
	r := seedPublishableRun(t, rr, au, arts, "abc12345")
	// The run NEVER recorded a spec (empty WorkflowSHA), so it declares no
	// ADR-112 forge-approval gate (C4).
	r.WorkflowSHA = ""
	prURL := mergePR
	r.PullRequestURL = &prURL

	merger := &orderedLogMerger{log: log, err: mergeErr}
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr,
		AuditRepo:      au,
		ArtifactRepo:   arts,
		StageCheckRepo: newFakeStageCheckRepo(),
		ExternalURL:    "https://app.fishhawk.example.com",
		GateMerger:     merger,
	})
	s.auditCheckPublisher = auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      &orderedPublishGitHub{log: log, err: publishErr},
		Runs:        rr,
		Artifacts:   arts,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	return s, r, merger
}

// TestMergeRun_RepublishesAuditCheckBeforeDispatch is the operator-merge half
// of the #3159 fix. It asserts ORDER, not presence: the fishhawk_audit_complete
// republish must be recorded strictly BEFORE GateMerger.MergePullRequest on
// one shared call log. Now that the check is REQUIRED, a stranded in_progress
// is what makes the dispatch fail 409 merge_checks_pending — so a republish
// after the dispatch would satisfy a presence-only assertion while healing
// nothing.
func TestMergeRun_RepublishesAuditCheckBeforeDispatch(t *testing.T) {
	t.Parallel()
	log := &mergeOrderLog{}
	s, r, merger := newMergeRepublishServer(t, log, nil, nil)

	w := postMergeRun(t, s, r.ID, mergeRunRequest{Verdict: "ship it"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Fatalf("merge dispatched %d times, want 1", merger.called)
	}
	assertPublishPrecedesMerge(t, log)
}

// TestMergeRun_RepublishFailure_StillDispatchesMerge pins the best-effort
// posture: CreateCheckRun fails, and the merge is still dispatched and the
// endpoint still returns 200. The republish must never unwind the merge or its
// durable verdict row.
func TestMergeRun_RepublishFailure_StillDispatchesMerge(t *testing.T) {
	t.Parallel()
	log := &mergeOrderLog{}
	s, r, merger := newMergeRepublishServer(t, log, errors.New("POST /repos/x/y/check-runs: 401 Bad credentials"), nil)

	w := postMergeRun(t, s, r.ID, mergeRunRequest{Verdict: "ship it"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a publish failure must not fail the merge):\n%s", w.Code, w.Body.String())
	}
	if log.indexOf(mergeOrderPublish) < 0 {
		t.Fatal("republish was never attempted; this test cannot discriminate")
	}
	if merger.called != 1 {
		t.Errorf("merge dispatched %d times, want 1 (a publish failure must not skip the dispatch)", merger.called)
	}
}

// --- E64.59 / #3190: the 409 names the blocking audit-complete item ----------

// shipAcceptanceReRunInFlight moves the strand fixture past the #4086 stale
// state into the realistic window between an acceptance re-run SHIPPING its
// verdict and its trace upload terminalizing the stage: the re-opened stage is
// running and a NEWER `passed` outcome is on the chain. acceptance_stale admits
// (the newest outcome postdates the reopen) while fishhawk_audit_complete is
// still pending on the non-terminal re-opened stage — the state in which the
// #3190 enrichment still reaches the merge endpoint's 409.
func shipAcceptanceReRunInFlight(t *testing.T, rr *orchestratorRepo, au *auditCompleteAuditFake, runID, accID uuid.UUID) {
	t.Helper()
	rr.mu.Lock()
	rr.stagesByID[accID].State = run.StageStateRunning
	rr.mu.Unlock()
	payload, _ := json.Marshal(map[string]any{"verdict": acceptanceVerdictPassed, "head_sha": fixupHeadSHA})
	au.appendChained(t, runID, &accID, CategoryAcceptanceOutcomeRecorded, payload)
}

// assertStaleStrandRefused POSTs the merge on the UN-re-run fix-up strand and
// asserts the #4086 refusal end to end: 409 acceptance_stale whose body NAMES
// ITS REMEDY (fishhawk_dispatch_stage on the re-opened stage, and the fix-up
// head the verdict no longer covers), with nothing dispatched and NO pre-merge
// republish reaching the forge (the guard runs before it).
func assertStaleStrandRefused(t *testing.T, s *Server, runID, accID uuid.UUID, merger *fakeMerger, gh *publisherFakeGitHub) {
	t.Helper()
	checksBefore := len(gh.calls())
	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("un-re-run strand: status = %d, want 409 acceptance_stale:\n%s", w.Code, w.Body.String())
	}
	env := decodeMergeErr(t, w)
	if env.Error.Code != mergeCodeAcceptanceStale {
		t.Fatalf("un-re-run strand: code = %q, want acceptance_stale", env.Error.Code)
	}
	d := env.Error.Details
	if d["next_step"] != "fishhawk_dispatch_stage" || d["acceptance_stage_id"] != accID.String() || d["current_head_sha"] != fixupHeadSHA {
		t.Errorf("un-re-run strand details = %v, want next_step fishhawk_dispatch_stage on stage %s at current head %s", d, accID, fixupHeadSHA)
	}
	for _, want := range []string{"fishhawk_dispatch_stage", fixupHeadSHA, accID.String()} {
		if !strings.Contains(env.Error.Message, want) {
			t.Errorf("un-re-run strand message %q does not name its remedy part %q", env.Error.Message, want)
		}
	}
	if merger.called != 0 {
		t.Errorf("un-re-run strand: merger called %d times, want 0", merger.called)
	}
	if got := len(gh.calls()); got != checksBefore {
		t.Errorf("un-re-run strand: check runs %d -> %d, want no pre-merge republish (refused before it)", checksBefore, got)
	}
}

// TestHandleMergeRun_ChecksPending409NamesAuditCompleteMissing pins the enriched
// 409: when the pre-merge recompute yields a PENDING fishhawk_audit_complete
// with a non-empty missing list, the response names the cause and the remedy —
// in details.audit_complete_missing AND inline in the message. Counterfactual:
// deleting the details injection in the ErrPullRequestUnstableStatus branch
// makes this RED.
//
// #4086: a fix-up-re-opened acceptance stage that has NOT been re-run is now
// refused earlier as 409 acceptance_stale (pinned below and by
// TestMergeRun_AcceptanceStale_AfterFixupPush), so the enrichment is driven on
// the in-flight re-run instead (shipAcceptanceReRunInFlight).
func TestHandleMergeRun_ChecksPending409NamesAuditCompleteMissing(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: unstableMergeErr()}
	s, rr, au, gh, r, acc := reopenedAcceptanceStrandFixture(t, "", merger)
	ctx := context.Background()
	s.reopenAcceptanceOnFixupPush(ctx, r.ID, fixupHeadSHA)
	if got := stageStateOnOrchestratorRepo(t, rr, r.ID, acc.ID); got != run.StageStatePending {
		t.Fatalf("acceptance stage state = %q, want pending (fixture did not seed the strand)", got)
	}
	// The un-re-run strand refuses as acceptance_stale before any dispatch.
	assertStaleStrandRefused(t, s, r.ID, acc.ID, merger, gh)
	shipAcceptanceReRunInFlight(t, rr, au, r.ID, acc.ID)

	w := postMergeRun(t, s, r.ID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error.Details["audit_complete_state"] != "pending" {
		t.Errorf("details.audit_complete_state = %v, want pending", env.Error.Details["audit_complete_state"])
	}
	items, ok := env.Error.Details["audit_complete_missing"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("details.audit_complete_missing = %v, want one item", env.Error.Details["audit_complete_missing"])
	}
	item, _ := items[0].(map[string]any)
	if item["kind"] != "stage_not_terminal" {
		t.Errorf("missing[0].kind = %v, want stage_not_terminal", item["kind"])
	}
	detail, _ := item["detail"].(string)
	for _, want := range []string{shortStageID(acc.ID), "re-opened by a fix-up push", "re-run is already in flight", "Wait for the re-run to settle"} {
		if !strings.Contains(detail, want) {
			t.Errorf("missing[0].detail = %q, want it to contain %q", detail, want)
		}
	}
	if !strings.Contains(env.Error.Message, "fishhawk_audit_complete is pending because:") ||
		!strings.Contains(env.Error.Message, "Wait for the re-run to settle") {
		t.Errorf("message must state the cause and the remedy inline: %q", env.Error.Message)
	}
	// The forge hop: the pre-merge republish carried the SAME derived detail
	// on the check run's output.text (#4086 approval condition 3).
	calls := gh.calls()
	if len(calls) == 0 {
		t.Fatal("no check run reached the forge; the pre-merge republish did not land")
	}
	if forgeText := calls[len(calls)-1].params.OutputText; !strings.Contains(forgeText, detail) {
		t.Errorf("forge output.text does not carry the 409's detail verbatim:\n forge = %q\n 409   = %q", forgeText, detail)
	}
	// Purely ADDITIVE: every pre-#3190 key survives unchanged.
	if env.Error.Details["reason"] != "checks_pending" {
		t.Errorf("details.reason = %v, want checks_pending", env.Error.Details["reason"])
	}
	if env.Error.Details["pr_url"] != fixupRepublishPRURL {
		t.Errorf("details.pr_url = %v, want %q", env.Error.Details["pr_url"], fixupRepublishPRURL)
	}
	if _, ok := env.Error.Details["verdict_sequence"]; !ok {
		t.Errorf("details missing verdict_sequence: %v", env.Error.Details)
	}
}

// TestHandleMergeRun_NotMergeReady409NamesAuditCompleteMissing (#4676, X3,
// C7) pins the audit-complete enrichment on the not_merge_ready branch: a
// leaf refusal (GitHub does not report the pull request merge-ready, state
// blocked) answers 409 merge_checks_pending reason not_merge_ready, and when
// the pre-merge recompute is PENDING the body carries audit_complete_state
// and audit_complete_missing and names the cause inline. When the recompute
// passes, neither key is added. Counterfactual: deleting the
// appendAuditCompletePending call in the not_merge_ready branch of
// writeInlineMergeDispatchFailure makes the pending row RED.
func TestHandleMergeRun_NotMergeReady409NamesAuditCompleteMissing(t *testing.T) {
	t.Parallel()
	notReady := func() *fakeMerger {
		return &fakeMerger{err: &forge.NotMergeReadyError{MergeableState: "blocked"}}
	}
	decode := func(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
		t.Helper()
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		env := decodeMergeErr(t, w)
		if env.Error.Code != "merge_checks_pending" || env.Error.Details["reason"] != "not_merge_ready" {
			t.Fatalf("code = %q reason = %v, want merge_checks_pending / not_merge_ready", env.Error.Code, env.Error.Details["reason"])
		}
		return env.Error.Message, env.Error.Details
	}
	t.Run("pending", func(t *testing.T) {
		merger := notReady()
		s, rr, au, gh, r, acc := reopenedAcceptanceStrandFixture(t, "", merger)
		s.reopenAcceptanceOnFixupPush(context.Background(), r.ID, fixupHeadSHA)
		assertStaleStrandRefused(t, s, r.ID, acc.ID, merger, gh)
		shipAcceptanceReRunInFlight(t, rr, au, r.ID, acc.ID)

		msg, d := decode(t, postMergeRun(t, s, r.ID, mergeRunRequest{Verdict: "go"}, withMergeOperator))
		if d["audit_complete_state"] != "pending" {
			t.Errorf("details.audit_complete_state = %v, want pending", d["audit_complete_state"])
		}
		items, ok := d["audit_complete_missing"].([]any)
		if !ok || len(items) != 1 {
			t.Fatalf("details.audit_complete_missing = %v, want one item", d["audit_complete_missing"])
		}
		item, _ := items[0].(map[string]any)
		if item["kind"] != "stage_not_terminal" {
			t.Errorf("missing[0].kind = %v, want stage_not_terminal", item["kind"])
		}
		detail, _ := item["detail"].(string)
		if !strings.Contains(detail, shortStageID(acc.ID)) {
			t.Errorf("missing[0].detail = %q, want it to name stage %s", detail, shortStageID(acc.ID))
		}
		if !strings.Contains(msg, "fishhawk_audit_complete is pending because: "+detail) {
			t.Errorf("message must state the cause inline: %q", msg)
		}
		if d["mergeable_state"] != "blocked" || d["resumable"] != true {
			t.Errorf("details = %v, want mergeable_state blocked resumable true", d)
		}
	})
	t.Run("not_pending", func(t *testing.T) {
		s, _, _, _, r, _ := reopenedAcceptanceStrandFixture(t, "", notReady())
		// NO reopen: every non-review stage is terminal, so the recompute passes.
		msg, d := decode(t, postMergeRun(t, s, r.ID, mergeRunRequest{Verdict: "go"}, withMergeOperator))
		for _, k := range []string{"audit_complete_state", "audit_complete_missing"} {
			if _, present := d[k]; present {
				t.Errorf("a non-pending audit-complete must add NO %s key: %v", k, d)
			}
		}
		if strings.Contains(msg, "fishhawk_audit_complete is pending because") {
			t.Errorf("a non-pending audit-complete must keep the generic wording: %q", msg)
		}
	})
}

// TestHandleMergeRun_ChecksPending409UnchangedWhenAuditCompleteNotPending is the
// FALLBACK branch: the very same fixture with NO fix-up reopen recomputes to a
// PASS, so the blocking required check is something else entirely — a CI job, a
// CodeQL run. The 409 must keep its generic wording and add no audit-complete
// keys, so an unrelated failing check is never mislabelled as ours.
func TestHandleMergeRun_ChecksPending409UnchangedWhenAuditCompleteNotPending(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: unstableMergeErr()}
	s, _, _, _, r, _ := reopenedAcceptanceStrandFixture(t, "", merger)
	// NO reopen: every non-review stage is terminal, so the recompute passes.

	w := postMergeRun(t, s, r.ID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, present := env.Error.Details["audit_complete_missing"]; present {
		t.Errorf("a non-pending audit-complete must add NO audit_complete_missing key: %v", env.Error.Details)
	}
	if _, present := env.Error.Details["audit_complete_state"]; present {
		t.Errorf("a non-pending audit-complete must add NO audit_complete_state key: %v", env.Error.Details)
	}
	if strings.Contains(env.Error.Message, "fishhawk_audit_complete is pending because") {
		t.Errorf("a non-pending audit-complete must keep the generic wording: %q", env.Error.Message)
	}
	if !strings.Contains(env.Error.Message, "have not all passed") {
		t.Errorf("the generic wording must survive: %q", env.Error.Message)
	}
}

// TestHandleMergeRun_ChecksPending409GenericWhenRecomputeUnavailable is the
// third arm: the recompute never RAN (dev posture — no ArtifactRepo, so the
// forcing republish reports not-computed). "We never got to look" must read as
// the generic message, never as a decided not-pending state.
func TestHandleMergeRun_ChecksPending409GenericWhenRecomputeUnavailable(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: unstableMergeErr()}
	s, repo, _ := newAutoDriveMergeServer(t, merger)
	if s.cfg.ArtifactRepo != nil {
		t.Fatal("fixture wires an ArtifactRepo; this arm cannot discriminate")
	}
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, present := env.Error.Details["audit_complete_missing"]; present {
		t.Errorf("an un-run recompute must add NO audit_complete_missing key: %v", env.Error.Details)
	}
	if strings.Contains(env.Error.Message, "fishhawk_audit_complete is pending because") {
		t.Errorf("an un-run recompute must keep the generic wording: %q", env.Error.Message)
	}
}

// --- E45.87 / #3622: observe before dispatch -------------------------------
//
// These pin the rung that stops POST /v0/runs/{run_id}/merge re-dispatching a
// merge for a pull request that has ALREADY merged — the case where the
// documented resumable re-invoke returned 502 merge_dispatch_failed precisely
// because the operation had SUCCEEDED during the wait.
//
// Every assertion reads the COMMITTED effect (the fake merger's recorded call
// count, and the appended audit rows) AFTER the handler returns, not merely the
// response flags: a control that fires and is then bypassed would return a
// byte-identical body.

// observeMergeRepo is the canonical repo/URL pair the observe rung resolves.
// The URL's github family, host and owner/name must all agree with the run's
// Repo or resolveObservationTarget refuses before the forge read.
const observeMergeRepo = "x/y"

// seedObserveMergeRun seeds a merge-ready run whose Repo agrees with mergePR,
// so resolveObservationTarget resolves cleanly and the observe rung's outcome
// is decided by the forge answer rather than by the target.
func seedObserveMergeRun(t *testing.T, repo *autoDriveRepo, runID uuid.UUID, prURL string) *run.Run {
	t.Helper()
	r := seedMergeRun(t, repo, runID, run.StateRunning, prURL, nil, nil)
	repo.mu.Lock()
	r.Repo = observeMergeRepo
	repo.mu.Unlock()
	return r
}

// mergeObservationRows returns every appended merge_observation_recorded param.
func mergeObservationRows(au *auditFake) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == CategoryMergeObservationRecorded {
			out = append(out, au.appended[i])
		}
	}
	return out
}

// seedChainMergeEvidence seeds one qualifying merge-evidence row of the given
// category, the tier-(a) chain evidence the rung reads on EVERY post.
func seedChainMergeEvidence(au *auditFake, runID uuid.UUID, category string) {
	rid := runID
	au.mu.Lock()
	au.seeded = append(au.seeded, &audit.Entry{RunID: &rid, Category: category, Sequence: 3})
	au.mu.Unlock()
}

func decodeMergeResponse(t *testing.T, w *httptest.ResponseRecorder) mergeRunResponse {
	t.Helper()
	var resp mergeRunResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal merge response: %v\n%s", err, w.Body.String())
	}
	return resp
}

// TestMergeRun_ChainEvidence_SkipsDispatch is the DONE-MEANS control for tier
// (a): a run whose chain ALREADY carries merge evidence answers 200
// already_merged with merge_queued:false and the merger is NEVER called.
// COUNTERFACTUAL VEHICLE: deleting the observe-rung skip in handleMergeRun
// turns this RED on the committed merger call count.
func TestMergeRun_ChainEvidence_SkipsDispatch(t *testing.T) {
	t.Parallel()
	for _, category := range []string{CategoryPRMerged, CategoryPostMergeObserved, CategoryMergeObservationRecorded} {
		t.Run(category, func(t *testing.T) {
			merger := &fakeMerger{}
			s, repo, au := newAutoDriveMergeServer(t, merger)
			reader := &fakePRStateReader{pr: mergedPR()}
			s.cfg.PRStateReader = reader
			runID := uuid.New()
			seedObserveMergeRun(t, repo, runID, mergePR)
			seedChainMergeEvidence(au, runID, category)

			w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			// COMMITTED effect: the merge was never dispatched.
			if merger.called != 0 {
				t.Errorf("merger called %d times, want 0 (the PR is already merged)", merger.called)
			}
			if rows := mergeObservationRows(au); len(rows) != 0 {
				t.Errorf("merge_observation_recorded rows = %d, want 0 (the chain already carried evidence)", len(rows))
			}
			resp := decodeMergeResponse(t, w)
			if !resp.AlreadyMerged {
				t.Error("already_merged = false, want true")
			}
			if resp.MergeQueued {
				t.Error("merge_queued = true, want false")
			}
			if resp.MergeObservationRecorded {
				t.Error("merge_observation_recorded = true, want false (nothing was appended)")
			}
			// Tier (a) runs on EVERY post and must not pay a forge request.
			if reader.calls != 0 {
				t.Errorf("GetPullRequest called %d times, want 0 (chain evidence short-circuits the forge read)", reader.calls)
			}
		})
	}
}

// TestMergeRun_ResumeObservesForge_SkipsDispatch is the DONE-MEANS control for
// tier (b): on a RESUME (an existing merge_verdict_recorded row) the rung reads
// the forge, records the observation, and skips the dispatch.
// COUNTERFACTUAL VEHICLE: deleting the observe-rung skip turns this RED on the
// committed merger call count.
func TestMergeRun_ResumeObservesForge_SkipsDispatch(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	reader := &fakePRStateReader{pr: mergedPR()}
	s.cfg.PRStateReader = reader
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)
	seedMergeVerdict(au, runID, 11)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (the forge reports the PR already merged)", merger.called)
	}
	if reader.calls != 1 {
		t.Errorf("GetPullRequest called %d times, want 1", reader.calls)
	}
	rows := mergeObservationRows(au)
	if len(rows) != 1 {
		t.Fatalf("merge_observation_recorded rows = %d, want 1", len(rows))
	}
	var payload struct {
		PRURL       string `json:"pull_request_url"`
		PRNumber    int    `json:"pull_request_number"`
		SHA         string `json:"merge_commit_sha"`
		MergedAt    string `json:"merged_at"`
		ObservedAt  string `json:"observed_at"`
		Reconciled  bool   `json:"reconciled_after_the_fact"`
		RunIDInBody string `json:"run_id"`
	}
	if err := json.Unmarshal(rows[0].Payload, &payload); err != nil {
		t.Fatalf("decode observation payload: %v", err)
	}
	if payload.PRURL != mergePR || payload.PRNumber != 7 || payload.SHA != "cafebabe1234" {
		t.Errorf("payload = %+v, want the run's own PR url/number and the forge's SHA", payload)
	}
	if payload.MergedAt != "2026-08-30T12:34:56Z" {
		t.Errorf("payload merged_at = %q, want the FORGE's merge timestamp", payload.MergedAt)
	}
	if payload.ObservedAt == "" || !payload.Reconciled {
		t.Errorf("payload observed_at = %q, reconciled_after_the_fact = %v", payload.ObservedAt, payload.Reconciled)
	}
	if rows[0].Timestamp.Format(time.RFC3339Nano) != payload.ObservedAt {
		t.Errorf("entry timestamp %q != payload observed_at %q; they must be the same instant",
			rows[0].Timestamp.Format(time.RFC3339Nano), payload.ObservedAt)
	}
	resp := decodeMergeResponse(t, w)
	if !resp.AlreadyMerged || resp.MergeQueued || !resp.MergeObservationRecorded {
		t.Errorf("already_merged=%v merge_queued=%v merge_observation_recorded=%v; want true/false/true",
			resp.AlreadyMerged, resp.MergeQueued, resp.MergeObservationRecorded)
	}
	if !resp.AlreadyRecorded {
		t.Error("already_recorded = false, want true (this is a resume)")
	}
	if !strings.Contains(resp.Message, "recorded the merge observation") {
		t.Errorf("message must say this call recorded the observation; got %q", resp.Message)
	}
	// The best-effort settle ran: this run's stage set is empty, so Advance
	// completes it and the response reports the SETTLED state — which is
	// terminal, so reconcile-merge is correctly NOT named.
	if resp.RunState != string(run.StateSucceeded) {
		t.Errorf("run_state = %q, want %q after the best-effort settle", resp.RunState, run.StateSucceeded)
	}
	if strings.Contains(resp.Message, "reconcile-merge") {
		t.Errorf("message must NOT name reconcile-merge on a terminal run; got %q", resp.Message)
	}
}

// TestMergeRun_FirstPost_DoesNotReadForge pins the RESUME-ONLY gate: the happy
// first POST pays ZERO forge requests even when the forge WOULD report merged,
// and the merge is dispatched normally.
// COUNTERFACTUAL VEHICLE: widening the `alreadyRecorded &&` gate to every POST
// turns this RED on the reader's GetPullRequest call count.
func TestMergeRun_FirstPost_DoesNotReadForge(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	reader := &fakePRStateReader{pr: mergedPR()}
	s.cfg.PRStateReader = reader
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if reader.calls != 0 {
		t.Errorf("GetPullRequest called %d times on a FIRST post, want 0", reader.calls)
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1", merger.called)
	}
	if rows := mergeObservationRows(au); len(rows) != 0 {
		t.Errorf("merge_observation_recorded rows = %d, want 0", len(rows))
	}
	// PLACEMENT proof: the rung sits AFTER the durable verdict append, so a
	// first post still leaves exactly one verdict row.
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1", len(rows))
	}
	resp := decodeMergeResponse(t, w)
	if resp.AlreadyMerged || !resp.MergeQueued {
		t.Errorf("already_merged=%v merge_queued=%v; want false/true", resp.AlreadyMerged, resp.MergeQueued)
	}
}

// TestMergeRun_ObserveFailOpenModes is one behavioural case per NAMED fail-open
// mode of the observe rung. Each asserts TODAY's behaviour byte-for-byte: the
// merge IS dispatched exactly once, NO observation row is appended, and the
// response is the ordinary dispatch shape. Bad state is seeded BY CONSTRUCTION
// (a PullRequest literal, a nil reader, an injected error), never by calling a
// guard inside the test's own setup.
func TestMergeRun_ObserveFailOpenModes(t *testing.T) {
	t.Parallel()
	notMerged := func() *forge.PullRequest { p := mergedPR(); p.Merged = false; return p }
	noSHA := func() *forge.PullRequest { p := mergedPR(); p.MergeCommitSHA = ""; return p }
	noTS := func() *forge.PullRequest { p := mergedPR(); p.MergedAt = nil; return p }

	cases := []struct {
		name string
		// prURL overrides the run's recorded pull request URL.
		prURL string
		// reader is the injected forge seam; nil means NO reader is wired.
		reader *fakePRStateReader
		// chainErrCategory injects a chain-read failure for that category.
		chainErrCategory string
		// wantForgeCalls is the expected GetPullRequest count.
		wantForgeCalls int
	}{
		{name: "no_pr_state_reader", prURL: mergePR, reader: nil},
		{name: "get_pull_request_errors", prURL: mergePR,
			reader: &fakePRStateReader{err: errors.New("forge boom")}, wantForgeCalls: 1},
		{name: "forge_reports_not_merged", prURL: mergePR,
			reader: &fakePRStateReader{pr: notMerged()}, wantForgeCalls: 1},
		{name: "merged_with_empty_merge_commit_sha", prURL: mergePR,
			reader: &fakePRStateReader{pr: noSHA()}, wantForgeCalls: 1},
		{name: "merged_with_nil_merged_at", prURL: mergePR,
			reader: &fakePRStateReader{pr: noTS()}, wantForgeCalls: 1},
		{name: "malformed_pr_url", prURL: "not-a-pull-request",
			reader: &fakePRStateReader{pr: mergedPR()}},
		{name: "pr_url_names_another_repository", prURL: "https://github.com/other/repo/pull/7",
			reader: &fakePRStateReader{pr: mergedPR()}},
		{name: "pr_url_names_another_forge_family", prURL: "https://gitlab.com/x/y/-/merge_requests/7",
			reader: &fakePRStateReader{pr: mergedPR()}},
		{name: "chain_read_errors", prURL: mergePR,
			reader: &fakePRStateReader{pr: mergedPR()}, chainErrCategory: CategoryPRMerged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merger := &fakeMerger{}
			s, repo, au := newAutoDriveMergeServer(t, merger)
			if tc.reader != nil {
				s.cfg.PRStateReader = tc.reader
			}
			au.listByCategoryErrCategory = tc.chainErrCategory
			runID := uuid.New()
			seedObserveMergeRun(t, repo, runID, tc.prURL)
			// RESUME shape, so tier (b) is armed for every case: the fail-open
			// outcome is decided by the mode under test, not by the gate.
			seedMergeVerdict(au, runID, 11)

			w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (fail open to today's dispatch):\n%s", w.Code, w.Body.String())
			}
			if merger.called != 1 {
				t.Errorf("merger called %d times, want exactly 1 (fail open)", merger.called)
			}
			if rows := mergeObservationRows(au); len(rows) != 0 {
				t.Errorf("merge_observation_recorded rows = %d, want 0 on an uncertain observe", len(rows))
			}
			if tc.reader != nil && tc.reader.calls != tc.wantForgeCalls {
				t.Errorf("GetPullRequest called %d times, want %d", tc.reader.calls, tc.wantForgeCalls)
			}
			resp := decodeMergeResponse(t, w)
			if resp.AlreadyMerged || !resp.MergeQueued {
				t.Errorf("already_merged=%v merge_queued=%v; want false/true", resp.AlreadyMerged, resp.MergeQueued)
			}
		})
	}
}

// TestMergeRun_ChainReadError_Dispatches is the dedicated fail-OPEN control for
// the chain read: an unreadable chain is NOT evidence, so the handler proceeds
// to the dispatch rather than answering 500.
// COUNTERFACTUAL VEHICLE: making the chain-read error a 500 turns this RED.
func TestMergeRun_ChainReadError_Dispatches(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	au.listByCategoryErrCategory = CategoryPRMerged
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a chain-read error must never 500 the merge):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1", merger.called)
	}
}

// TestMergeRun_ForgeMergedButAppendFails is BINDING APPROVAL CONDITION 1: the
// forge CONFIRMS the merge but the observation append fails. The merge must NOT
// be dispatched (it already happened), the response is 200 already_merged with
// merge_observation_recorded:FALSE, and the message names
// record-merge-observation as the recovery.
func TestMergeRun_ForgeMergedButAppendFails(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	au.appendErrCategory = CategoryMergeObservationRecorded
	s.cfg.PRStateReader = &fakePRStateReader{pr: mergedPR()}
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)
	seedMergeVerdict(au, runID, 11)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 — the merge already happened", merger.called)
	}
	if rows := mergeObservationRows(au); len(rows) != 0 {
		t.Errorf("merge_observation_recorded rows = %d, want 0 (the append failed)", len(rows))
	}
	resp := decodeMergeResponse(t, w)
	if !resp.AlreadyMerged || resp.MergeQueued {
		t.Errorf("already_merged=%v merge_queued=%v; want true/false", resp.AlreadyMerged, resp.MergeQueued)
	}
	if resp.MergeObservationRecorded {
		t.Error("merge_observation_recorded = true, want false — it is true ONLY when the append SUCCEEDED")
	}
	if !strings.Contains(resp.Message, "record-merge-observation") {
		t.Errorf("message must name record-merge-observation as the recovery; got %q", resp.Message)
	}
	if !strings.Contains(resp.Message, "could NOT be persisted") {
		t.Errorf("message must state the observation row could not be persisted; got %q", resp.Message)
	}
}

// plantedAppendErrCause is a marker-bearing error text in the style of
// error_redaction_integration_test.go's planted internals: a pgx-shaped
// SQLSTATE fragment plus a host=...:5432 DSN fragment, neither of which may
// ever reach the already-merged response's SHIPPED bytes.
const plantedAppendErrCause = "storage: pgx: SQLSTATE 08006 dialing host=db.internal.example.com:5432 failed"

// TestMergeRun_ForgeMergedButAppendFails_MessageOmitsRawCause is E45.94/#3631
// binding approval condition 1's SURFACE A control: the forge confirms the
// merge, the observation append fails with a marker-bearing cause, and the
// SHIPPED 200 body must contain NEITHER planted marker while the message
// keeps its established recovery substrings. The SAME test asserts the
// planted cause DOES reach the captured operator log, so it pins the
// REDIRECT (cause moved to the log), not merely the deletion.
// COUNTERFACTUAL VEHICLE: restoring the obs.AppendErr.Error() interpolation
// in writeAlreadyMergedResponse turns the body-contains-marker assertion RED.
func TestMergeRun_ForgeMergedButAppendFails_MessageOmitsRawCause(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	var logBuf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	au.appendErrCategory = CategoryMergeObservationRecorded
	au.appendErrCategoryErr = errors.New(plantedAppendErrCause)
	s.cfg.PRStateReader = &fakePRStateReader{pr: mergedPR()}
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)
	seedMergeVerdict(au, runID, 11)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 — the merge already happened", merger.called)
	}
	body := w.Body.String()
	if strings.Contains(body, plantedAppendErrCause) {
		t.Errorf("shipped body leaked the planted append-error cause: %s", body)
	}
	resp := decodeMergeResponse(t, w)
	if !resp.AlreadyMerged || resp.MergeQueued {
		t.Errorf("already_merged=%v merge_queued=%v; want true/false", resp.AlreadyMerged, resp.MergeQueued)
	}
	if resp.MergeObservationRecorded {
		t.Error("merge_observation_recorded = true, want false — the append failed")
	}
	if !strings.Contains(resp.Message, "could NOT be persisted") {
		t.Errorf("message must state the observation row could not be persisted; got %q", resp.Message)
	}
	if !strings.Contains(resp.Message, "record-merge-observation") {
		t.Errorf("message must name record-merge-observation as the recovery; got %q", resp.Message)
	}

	if !strings.Contains(logBuf.String(), plantedAppendErrCause) {
		t.Errorf("operator log must carry the planted cause (the redirect target); log:\n%s", logBuf.String())
	}
}

// TestMergeRun_DispatchError_ForgeMerged_200 is the fail-FORWARD arm of step 6:
// a merge that landed in the observe-to-dispatch window resolves as
// already_merged instead of the 502 the issue reports.
func TestMergeRun_DispatchError_ForgeMerged_200(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: errors.New("pull request is already merged")}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	s.cfg.PRStateReader = &fakePRStateReader{pr: mergedPR()}
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the merge already landed):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (the dispatch was attempted, then re-observed)", merger.called)
	}
	resp := decodeMergeResponse(t, w)
	if !resp.AlreadyMerged || resp.MergeQueued || !resp.MergeObservationRecorded {
		t.Errorf("already_merged=%v merge_queued=%v merge_observation_recorded=%v; want true/false/true",
			resp.AlreadyMerged, resp.MergeQueued, resp.MergeObservationRecorded)
	}
	if rows := mergeObservationRows(au); len(rows) != 1 {
		t.Errorf("merge_observation_recorded rows = %d, want 1", len(rows))
	}
}

// TestMergeRun_DispatchError_ForgeMerged_AppendFails_200 applies BINDING
// APPROVAL CONDITION 1 to the dispatch-error re-observe path: the forge
// confirms the merge, the append fails, and the answer is still 200
// already_merged with merge_observation_recorded:false — never a second
// dispatch, never a 502.
func TestMergeRun_DispatchError_ForgeMerged_AppendFails_200(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: errors.New("pull request is already merged")}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	au.appendErrCategory = CategoryMergeObservationRecorded
	s.cfg.PRStateReader = &fakePRStateReader{pr: mergedPR()}
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times, want 1 (no second dispatch after the re-observe)", merger.called)
	}
	resp := decodeMergeResponse(t, w)
	if !resp.AlreadyMerged || resp.MergeObservationRecorded {
		t.Errorf("already_merged=%v merge_observation_recorded=%v; want true/false",
			resp.AlreadyMerged, resp.MergeObservationRecorded)
	}
	if !strings.Contains(resp.Message, "record-merge-observation") {
		t.Errorf("message must name record-merge-observation; got %q", resp.Message)
	}
}

// TestMergeRun_DispatchError_ForgeNotMerged_502 is the surviving-502 arm: the
// forge does NOT confirm a merge, so today's 502 stands — widened to name BOTH
// recovery verbs and to carry details.forge_merge_state.
func TestMergeRun_DispatchError_ForgeNotMerged_502(t *testing.T) {
	t.Parallel()
	notMerged := mergedPR()
	notMerged.Merged = false
	merger := &fakeMerger{err: errors.New("queue boom")}
	s, repo, _ := newAutoDriveMergeServer(t, merger)
	s.cfg.PRStateReader = &fakePRStateReader{pr: notMerged}
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	// forge_merge_state rides the MESSAGE, not the details: a 5xx body's
	// details are default-deny redacted by errors.go's redactableDetailKeys,
	// which admits neither forge_merge_state nor the raw `error` cause.
	for _, want := range []string{"merge_dispatch_failed", "record-merge-observation", "reconcile-merge",
		"forge_merge_state=not_merged", `"verdict_sequence"`} {
		if !strings.Contains(body, want) {
			t.Errorf("502 body missing %q:\n%s", want, body)
		}
	}
}

// specLessRunRepo reads every run as one that NEVER recorded a spec (an empty
// WorkflowSHA), so a spec-less fixture whose Postgres seed stamps a SHA
// declares no ADR-112 forge-approval gate; a recorded SHA with no cached spec
// is the legacy row shape the fold treats as undetermined (C4).
type specLessRunRepo struct {
	run.Repository
}

func (r specLessRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	rr, err := r.Repository.GetRun(ctx, id)
	if rr != nil && len(rr.WorkflowSpec) == 0 {
		rr.WorkflowSHA = ""
	}
	return rr, err
}

// TestMergeRun_AlreadyMergedEndToEnd drives the CROSS-BOUNDARY seam on a REAL
// Postgres chain (HTTP handler → forge read → audit persistence): a resume with
// a forge reporting merged+SHA+merged_at answers already_merged with
// merge_queued:false, leaves a REAL merge_observation_recorded row carrying the
// forge's merged_at / the observed_at / reconciled_after_the_fact, and records
// ZERO MergePullRequest calls.
func TestMergeRun_AlreadyMergedEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reader := &fakePRStateReader{pr: mergedPR()}
	f := newObservationFixture(t, reader)
	merger := &fakeMerger{}
	f.s.cfg.GateMerger = merger
	f.s.cfg.RunRepo = specLessRunRepo{Repository: f.s.cfg.RunRepo}

	// RESUME shape: a durable verdict row already exists.
	if _, err := f.audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     f.runID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryMergeVerdictRecorded,
		Payload:   []byte(`{"verdict":"ship"}`),
	}); err != nil {
		t.Fatalf("seed verdict row: %v", err)
	}

	w := postMergeRun(t, f.s, f.runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Fatalf("MergePullRequest called %d times, want 0", merger.called)
	}
	resp := decodeMergeResponse(t, w)
	if !resp.AlreadyMerged || resp.MergeQueued || !resp.MergeObservationRecorded {
		t.Errorf("already_merged=%v merge_queued=%v merge_observation_recorded=%v; want true/false/true",
			resp.AlreadyMerged, resp.MergeQueued, resp.MergeObservationRecorded)
	}

	entries, err := f.audit.ListForRunByCategory(ctx, f.runID, CategoryMergeObservationRecorded)
	if err != nil {
		t.Fatalf("list merge_observation_recorded: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("merge_observation_recorded entries = %d, want 1", len(entries))
	}
	var payload struct {
		MergedAt   string `json:"merged_at"`
		ObservedAt string `json:"observed_at"`
		Reconciled bool   `json:"reconciled_after_the_fact"`
		SHA        string `json:"merge_commit_sha"`
	}
	if uerr := json.Unmarshal(entries[0].Payload, &payload); uerr != nil {
		t.Fatalf("decode payload: %v", uerr)
	}
	if payload.MergedAt != "2026-08-30T12:34:56Z" {
		t.Errorf("merged_at = %q, want the forge's merge timestamp", payload.MergedAt)
	}
	if payload.ObservedAt == "" || payload.ObservedAt == payload.MergedAt {
		t.Errorf("observed_at = %q must be present and distinct from merged_at", payload.ObservedAt)
	}
	if !payload.Reconciled {
		t.Error("reconciled_after_the_fact = false, want true")
	}
	if payload.SHA != "cafebabe1234" {
		t.Errorf("merge_commit_sha = %q", payload.SHA)
	}
}

// TestMergeRun_AlreadyMerged_NilOrchestrator_Still200 pins that the best-effort
// settle cannot turn a successful observe into an error: with NO orchestrator
// wired, advanceRunAfterReviewResolve no-ops and the already_merged body is
// still returned.
func TestMergeRun_AlreadyMerged_NilOrchestrator_Still200(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	s.cfg.Orchestrator = nil
	runID := uuid.New()
	seedObserveMergeRun(t, repo, runID, mergePR)
	seedChainMergeEvidence(au, runID, CategoryPRMerged)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0", merger.called)
	}
	resp := decodeMergeResponse(t, w)
	if !resp.AlreadyMerged {
		t.Error("already_merged = false, want true")
	}
	if resp.RunState != string(run.StateRunning) {
		t.Errorf("run_state = %q, want %q", resp.RunState, run.StateRunning)
	}
	// A still-NON-TERMINAL run names the settling verb.
	if !strings.Contains(resp.Message, "reconcile-merge") {
		t.Errorf("message must name reconcile-merge on a still-running run; got %q", resp.Message)
	}
}

// --- ADR-090 / E83.33 / #4018: the merge-candidate gate ---------------------
//
// Every refusal below reads COMMITTED state after the call — zero
// merge_verdict_recorded rows and zero GateMerger dispatches — never only the
// error code, because a refusal and a dispatch failure both return an error
// envelope.

// mergeCandidateGitHub serves the two forge reads the merge-candidate gate
// makes: GET /pulls/{number} (head sha, base ref, merged, or a non-2xx) and
// GET /compare/{base}...{head} (behind commits, or a non-2xx). It records the
// compare's base and head so the probe DIRECTION is asserted, not assumed.
type mergeCandidateGitHub struct {
	mu            sync.Mutex
	headSHA       string
	baseRef       string
	merged        bool
	prStatus      int // 0 => 200
	behind        int
	compareStatus int // 0 => 200
	compareCalls  int
	compareBase   string
	compareHead   string
	// mergeableState is the PR's mergeable_state ("" => clean). reviews is
	// the GET /pulls/{n}/reviews listing the #4086 approval-dismissed check
	// reads; nil serves an empty listing.
	mergeableState string
	reviews        []map[string]any
	// compares, keyed "<base>...<head>", serves that commit list for exactly
	// that pair (the ADR-090 D8 Amendment 1 vouch probe, #4368); a pair absent
	// from the map falls back to the behind synthesis above, so the merge
	// gate's behind probe (<live head>...<base ref>) is unaffected.
	// compareStatusByKey fails one pair with the given status; compareKeys
	// records every requested pair in order, so the probe DIRECTION is
	// asserted, not assumed.
	compares           map[string][]string
	compareStatusByKey map[string]int
	compareKeys        []string
}

func newMergeCandidateGitHubClient(t *testing.T, stub *mergeCandidateGitHub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}", func(w http.ResponseWriter, _ *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		if stub.prStatus != 0 && stub.prStatus != http.StatusOK {
			w.WriteHeader(stub.prStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		state := "open"
		if stub.merged {
			state = "closed"
		}
		mergeableState := stub.mergeableState
		if mergeableState == "" {
			mergeableState = "clean"
		}
		fmt.Fprintf(w, `{"node_id":"PR_x","state":%q,"merged":%v,"mergeable":true,"mergeable_state":%q,"head":{"sha":%q,"ref":"fishhawk/run-mcv"},"base":{"ref":%q}}`,
			state, stub.merged, mergeableState, stub.headSHA, stub.baseRef)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}/reviews", func(w http.ResponseWriter, _ *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		reviews := stub.reviews
		if reviews == nil {
			reviews = []map[string]any{}
		}
		raw, _ := json.Marshal(reviews)
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{basehead...}", func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		stub.compareCalls++
		key := r.PathValue("basehead")
		stub.compareKeys = append(stub.compareKeys, key)
		base, head, _ := strings.Cut(key, "...")
		stub.compareBase, stub.compareHead = base, head
		if st := stub.compareStatusByKey[key]; st != 0 && st != http.StatusOK {
			w.WriteHeader(st)
			return
		}
		if stub.compareStatus != 0 && stub.compareStatus != http.StatusOK {
			w.WriteHeader(stub.compareStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var commits []string
		if listed, ok := stub.compares[key]; ok {
			for _, sha := range listed {
				commits = append(commits, fmt.Sprintf(`{"sha":%q}`, sha))
			}
		} else {
			for i := 0; i < stub.behind; i++ {
				commits = append(commits, fmt.Sprintf(`{"sha":"base%039d"}`, i))
			}
		}
		fmt.Fprintf(w, `{"commits":[%s]}`, strings.Join(commits, ","))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL,
		Tokens: &fakeTokenProvider{tok: "ghs_t"},
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		AppJWT: func() (string, error) { return "ghs_jwt", nil },
	}
}

// mcGateFixture is an mcvFixture (a run under a chosen workflow spec, with the
// slice-0 merge-candidate chain helpers) made merge-ready: PR url, repo,
// installation, a GateMerger and a GitHub stub whose live head is mcvHead.
type mcGateFixture struct {
	*mcvFixture
	merger *fakeMerger
	gh     *mergeCandidateGitHub
}

func newMCGateFixture(t *testing.T, specYAML string) *mcGateFixture {
	t.Helper()
	f := newMCVFixture(t, specYAML)
	merger := &fakeMerger{}
	gh := &mergeCandidateGitHub{headSHA: mcvHead, baseRef: mcvBaseRef}
	f.s.cfg.GateMerger = merger
	f.s.cfg.GitHub = newMergeCandidateGitHubClient(t, gh)
	pr := mergePR
	f.repo.mu.Lock()
	r := f.repo.runs[f.runID]
	r.PullRequestURL = &pr
	r.Repo = "x/y"
	r.InstallationID = instID(42)
	r.State = run.StateRunning
	f.repo.mu.Unlock()
	return &mcGateFixture{mcvFixture: f, merger: merger, gh: gh}
}

func (g *mcGateFixture) post(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return postMergeRun(t, g.s, g.runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
}

// mergeErrEnvelope decodes a writeError body.
type mergeErrEnvelope struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func decodeMergeErr(t *testing.T, w *httptest.ResponseRecorder) mergeErrEnvelope {
	t.Helper()
	var env mergeErrEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error envelope: %v\n%s", err, w.Body.String())
	}
	return env
}

// assertMergeRefused asserts the status + code AND the committed state: no
// verdict row, no dispatch.
func (g *mcGateFixture) assertRefused(t *testing.T, w *httptest.ResponseRecorder, status int, code string) mergeErrEnvelope {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d:\n%s", w.Code, status, w.Body.String())
	}
	env := decodeMergeErr(t, w)
	if env.Error.Code != code {
		t.Errorf("error code = %q, want %q", env.Error.Code, code)
	}
	if rows := mergeVerdictRows(g.au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded rows = %d, want 0 (the gate refuses before the append)", len(rows))
	}
	if g.merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (the gate refuses before dispatch)", g.merger.called)
	}
	return env
}

func (g *mcGateFixture) assertAdmitted(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the gate admits):\n%s", w.Code, w.Body.String())
	}
	if g.merger.called != 1 {
		t.Errorf("merger called %d times, want 1", g.merger.called)
	}
	if rows := mergeVerdictRows(g.au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1", len(rows))
	}
}

// TestMergeRun_MergeCandidate_BehindRefused pins D1: a PR whose head does not
// contain the base tip is refused 409 merge_base_behind naming
// fishhawk_rebase_run_branch, and the probe runs in the rebase verb's
// direction (base = live PR head, head = base ref). The spec declares NO
// verify command, so the refusal is D1's alone (D4: up-to-date applies
// regardless). Counterfactual: deleting the len(behind) > 0 refusal admits
// the merge (a verdict row and a dispatch appear) → RED.
func TestMergeRun_MergeCandidate_BehindRefused(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvNoVerifySpecYAML)
	g.gh.behind = 1

	env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeBaseBehind)
	if !strings.Contains(env.Error.Message, "fishhawk_rebase_run_branch") {
		t.Errorf("message does not name fishhawk_rebase_run_branch: %q", env.Error.Message)
	}
	d := env.Error.Details
	if d["head_sha"] != mcvHead || d["base_ref"] != mcvBaseRef || d["behind_by"] != float64(1) {
		t.Errorf("details = %v, want head_sha/base_ref/behind_by=1", d)
	}
	if d["next_step"] != "fishhawk_rebase_run_branch" {
		t.Errorf("details.next_step = %v, want fishhawk_rebase_run_branch", d["next_step"])
	}
	if g.gh.compareBase != mcvHead || g.gh.compareHead != mcvBaseRef {
		t.Errorf("compare base...head = %s...%s, want %s...%s (base = live PR head, head = base ref)",
			g.gh.compareBase, g.gh.compareHead, mcvHead, mcvBaseRef)
	}
}

// TestMergeRun_MergeCandidate_UnverifiedRefused pins D2: a base-advance head
// with no verdict is refused 409 merge_candidate_unverified naming the
// re-trigger verb. Counterfactual: mapping unverified to admit → RED.
func TestMergeRun_MergeCandidate_UnverifiedRefused(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
	g.seedRebased(mcvHead, mcvHead, false)

	env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeCandidateUnverified)
	if env.Error.Details["verify_state"] != mergeCandidateStateUnverified ||
		env.Error.Details["cause"] != mergeCandidateCauseBaseAdvance {
		t.Errorf("details = %v, want verify_state unverified, cause base_advance", env.Error.Details)
	}
	if !strings.Contains(env.Error.Message, "fishhawk_rebase_run_branch") {
		t.Errorf("message does not name the re-trigger verb: %q", env.Error.Message)
	}
}

// An unresolved scenario chain can require a pass without any base merge.
func TestMergeRun_UnresolvedScenarioNeedsExactHeadPass(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
	scHeadRow(g.mcvFixture, "pull_request_opened", scS)
	scScenario(g.mcvFixture, mcvHead, nil)

	env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeCandidateUnverified)
	if env.Error.Details["cause"] != mergeCandidateCauseBaseAdvance ||
		env.Error.Details["next_step"] != "fishhawk_rebase_run_branch" {
		t.Fatalf("unexpected refusal details: %v", env.Error.Details)
	}
	for _, want := range []string{mcvHead, "for this exact SHA", "unresolved scenario chain", "fishhawk_rebase_run_branch"} {
		if !strings.Contains(env.Error.Message, want) {
			t.Errorf("refusal %q missing %q", env.Error.Message, want)
		}
	}
}

// TestMergeRun_OperatorVouchedBaseMergeNeedsPass pins ADR-090 D8 Amendment 1
// (#4368) through the real merge handler: the chain carries a runner-gated
// head P and an operator vouch for the live head, and the stub's P...head
// range carries base commits absent from main...head (an operator merge of
// the base). Each arm reads COMMITTED state (verdict rows, merger calls).
// Counterfactual: replacing rule 4's classifyVouchedHead delegation with
// `return "", nil` admits the base merge (a verdict row and a dispatch) → RED.
func TestMergeRun_OperatorVouchedBaseMergeNeedsPass(t *testing.T) {
	t.Parallel()
	t.Run("base merge refused", func(t *testing.T) {
		g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
		seedVouchedHeadOnGated(g.mcvFixture)
		g.gh.compares = vouchedBaseMergeCompares()

		env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeCandidateUnverified)
		d := env.Error.Details
		if d["cause"] != mergeCandidateCauseBaseAdvance || d["verify_state"] != mergeCandidateStateUnverified ||
			d["next_step"] != "fishhawk_rebase_run_branch" || d["head_sha"] != mcvHead {
			t.Errorf("details = %v, want cause base_advance, verify_state unverified, next_step fishhawk_rebase_run_branch, head %s", d, mcvHead)
		}
		if !strings.Contains(env.Error.Message, mcvHead) {
			t.Errorf("message does not identify the head that needs verification: %q", env.Error.Message)
		}
	})
	t.Run("passed on exactly that head admits", func(t *testing.T) {
		g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
		seedVouchedHeadOnGated(g.mcvFixture)
		g.gh.compares = vouchedBaseMergeCompares()
		g.seedVerdict(mcvHead, mergeCandidateResultPassed)

		g.assertAdmitted(t, g.post(t))
	})
	t.Run("D8 operator edit admitted", func(t *testing.T) {
		g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
		seedVouchedHeadOnGated(g.mcvFixture)
		g.gh.compares = vouchedEditCompares()

		g.assertAdmitted(t, g.post(t))
	})
}

// A verified P → V proves ancestry only. Both parents edited widget.go and
// V carries the operator's resolution. The wrong-head pass covers a different
// tree with only the first base commit, so V still introduces the second.
func TestMergeRun_HandBaseMergeEdgeStillNeedsPass(t *testing.T) {
	graph := newCommitGraph()
	graph.commit(mcvGatedHead, nil, "widget.go")
	graph.commit(mcvBaseCommit1, nil, "other.go")
	graph.commit(mcvBaseCommit2, []string{mcvBaseCommit1}, "widget.go")
	graph.commit(mcvNewerVerified, []string{mcvGatedHead, mcvBaseCommit1})
	graph.commit(mcvHead, []string{mcvGatedHead, mcvBaseCommit2}, "widget.go")
	for _, tc := range []struct{ name, passed string }{
		{"no-pass", ""},
		{"old-pass", mcvGatedHead},
		{"wrong-head-pass", mcvNewerVerified},
		{"passed-at-head", mcvHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
			g.gh.compares = vouchedBaseMergeCompares()
			graph.mu.Lock()
			g.gh.compares[compareKey(mcvNewerVerified, mcvHead)] = graph.onlyInLocked(mcvHead, mcvNewerVerified)
			graph.mu.Unlock()
			g.appendRow(nil, "fixup_pushed", map[string]any{"head_sha": mcvGatedHead})
			if tc.passed == mcvGatedHead {
				g.seedVerdict(tc.passed, mergeCandidateResultPassed)
			}
			g.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{
				"run_id": g.runID.String(), "vouched_sha": mcvHead, "reason": "resolved widget.go conflict",
				"prior_head_sha": mcvGatedHead, "head_advance_verified": true,
			})
			if tc.passed != "" && tc.passed != mcvGatedHead {
				g.seedVerdict(tc.passed, mergeCandidateResultPassed)
			}

			w := g.post(t)
			t.Logf("pass=%s HTTP %d verdicts=%d dispatches=%d head=%s", tc.passed, w.Code, len(mergeVerdictRows(g.au)), g.merger.called, g.merger.gotHead)
			if tc.passed == mcvHead {
				g.assertAdmitted(t, w)
				if g.merger.gotHead != mcvHead {
					t.Errorf("dispatched head = %q, want verified candidate %s", g.merger.gotHead, mcvHead)
				}
				return
			}
			env := g.assertRefused(t, w, http.StatusConflict, mergeCodeCandidateUnverified)
			d := env.Error.Details
			if d["cause"] != mergeCandidateCauseBaseAdvance || d["verify_state"] != mergeCandidateStateUnverified || d["head_sha"] != mcvHead {
				t.Errorf("details = %v, want unverified base_advance at %s", d, mcvHead)
			}
		})
	}
}

// TestMergeRun_MergeCandidate_InFlightRefused pins the in-flight arm: a live
// trigger for the head is merge_candidate_unverified naming the stage and
// fishhawk_await_stage.
func TestMergeRun_MergeCandidate_InFlightRefused(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
	g.seedRebased(mcvHead, mcvHead, false)
	g.seedTrigger(mcvHead)

	env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeCandidateUnverified)
	if env.Error.Details["verify_state"] != mergeCandidateStateInFlight {
		t.Errorf("verify_state = %v, want in_flight", env.Error.Details["verify_state"])
	}
	if env.Error.Details["stage_id"] != g.impl.ID.String() {
		t.Errorf("stage_id = %v, want %s", env.Error.Details["stage_id"], g.impl.ID)
	}
	if !strings.Contains(env.Error.Message, "fishhawk_await_stage") {
		t.Errorf("message does not name fishhawk_await_stage: %q", env.Error.Message)
	}
}

// TestMergeRun_MergeCandidate_FailedRefused pins D6 at the merge gate: a
// failed verdict is refused 409 merge_candidate_verify_failed naming
// fishhawk_fixup_stage (and, as rerun_step, the #4391 verify re-run) on BOTH
// the not-delegated workflow and a delegated one whose fix-up budget is spent — and the gate itself routes NOTHING (zero
// stage_fixup_triggered appended by the merge call). Counterfactual: mapping
// failed to admit → RED.
func TestMergeRun_MergeCandidate_FailedRefused(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		spec        string
		budgetSpent bool
	}{
		"not delegated":              {spec: mcvUndelegatedSpecYAML},
		"delegated but budget spent": {spec: mcvDelegatedV0SpecYAML, budgetSpent: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newMCGateFixture(t, tc.spec)
			g.seedRebased(mcvHead, mcvHead, false)
			g.seedTrigger(mcvHead)
			g.seedVerdict(mcvHead, mergeCandidateResultFailed)
			if tc.budgetSpent {
				seedFixupPass(t, g.au, g.runID, g.impl.ID, defaultFixupCeiling)
			}

			env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeCandidateVerifyFailed)
			if !strings.Contains(env.Error.Message, "fishhawk_fixup_stage") {
				t.Errorf("message does not name fishhawk_fixup_stage: %q", env.Error.Message)
			}
			if env.Error.Details["next_step"] != "fishhawk_fixup_stage" {
				t.Errorf("details.next_step = %v, want fishhawk_fixup_stage", env.Error.Details["next_step"])
			}
			// #4391: the agent-free verify re-run is named alongside.
			if !strings.Contains(env.Error.Message, "rerun_failed_verify") || !strings.Contains(env.Error.Message, "fishhawk_rebase_run_branch") {
				t.Errorf("message does not name the verify re-run: %q", env.Error.Message)
			}
			if env.Error.Details["rerun_step"] != "fishhawk_rebase_run_branch" {
				t.Errorf("details.rerun_step = %v, want fishhawk_rebase_run_branch", env.Error.Details["rerun_step"])
			}
			if n := len(auditEntries(g.au, CategoryStageFixupTriggered)); n != 0 {
				t.Errorf("stage_fixup_triggered rows appended = %d, want 0 (the merge gate never routes)", n)
			}
		})
	}
}

// TestMergeRun_MergeCandidate_PassedAdmits pins exact-head binding on the
// admit side: a passed verdict for the LIVE head admits the merge, while a
// passed verdict for a DIFFERENT head leaves the live head unverified.
func TestMergeRun_MergeCandidate_PassedAdmits(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
	g.seedRebased(mcvHead, mcvHead, false)
	g.seedTrigger(mcvHead)
	g.seedVerdict(mcvHead, mergeCandidateResultPassed)
	g.assertAdmitted(t, g.post(t))

	other := newMCGateFixture(t, mcvUndelegatedSpecYAML)
	other.seedRebased(mcvHead, mcvHead, false)
	other.seedVerdict(mcvOtherHead, mergeCandidateResultPassed)
	other.assertRefused(t, other.post(t), http.StatusConflict, mergeCodeCandidateUnverified)
}

// TestMergeRun_MergeCandidate_NoVerifyDeclaredAdmits pins D4: with no
// declared verify command a base-advance head needs no pass, so an up-to-date
// PR merges.
func TestMergeRun_MergeCandidate_NoVerifyDeclaredAdmits(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvNoVerifySpecYAML)
	g.seedRebased(mcvHead, mcvHead, false)
	g.assertAdmitted(t, g.post(t))
}

// TestMergeRun_MergeCandidate_MergedPRSkipsGate pins the #3622 carve-out: a
// PR the forge reports merged skips the gate even when behind, so the
// already-merged resume still answers 200 already_merged with no dispatch.
// Counterfactual: deleting the pr.Merged skip → 409 merge_base_behind → RED.
func TestMergeRun_MergeCandidate_MergedPRSkipsGate(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
	g.gh.merged = true
	g.gh.behind = 1
	g.seedRebased(mcvHead, mcvHead, false) // would be unverified, too
	// The #3622 resume shape: the chain already carries merge evidence, so the
	// observe rung answers already_merged once the gate lets the call through.
	seedChainMergeEvidence(g.au, g.runID, "pr_merged")

	w := g.post(t)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 already_merged:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeMergeResponse(t, w); !resp.AlreadyMerged || resp.MergeQueued {
		t.Errorf("response = %+v, want already_merged:true merge_queued:false", resp)
	}
	if g.merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (already merged)", g.merger.called)
	}
}

// TestMergeRun_MergeCandidate_FailClosedReads pins D7's fail-closed half, one
// case per read on a fully wired run: each answers 502
// merge_candidate_check_failed with the reason, retryable, and records
// nothing. Counterfactual: replacing the 502 with an admit → a verdict row
// and a dispatch appear → RED.
func TestMergeRun_MergeCandidate_FailClosedReads(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mutate func(g *mcGateFixture)
		reason string
	}{
		"GetPullRequest error": {func(g *mcGateFixture) { g.gh.prStatus = http.StatusInternalServerError }, mergeCandidateCheckForgeRead},
		"empty head sha":       {func(g *mcGateFixture) { g.gh.headSHA = "" }, mergeCandidateCheckForgeRead},
		"CompareCommits error": {func(g *mcGateFixture) { g.gh.compareStatus = http.StatusInternalServerError }, mergeCandidateCheckForgeRead},
		"audit read error": {func(g *mcGateFixture) {
			g.seedRebased(mcvHead, mcvHead, false)
			g.au.listByCategoryErrCategory = CategoryMergeCandidateVerified
		}, mergeCandidateCheckAuditRead},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
			tc.mutate(g)
			env := g.assertRefused(t, g.post(t), http.StatusBadGateway, mergeCodeCandidateCheckFailed)
			if env.Error.Details["reason"] != tc.reason {
				t.Errorf("details.reason = %v, want %s", env.Error.Details["reason"], tc.reason)
			}
			if env.Error.Details["retryable"] != true {
				t.Errorf("details.retryable = %v, want true", env.Error.Details["retryable"])
			}
			if _, leaked := env.Error.Details["error"]; leaked {
				t.Errorf("details carries the raw cause on a 5xx: %v", env.Error.Details)
			}
			for _, cause := range []string{"githubclient", "injected", "empty head sha"} {
				if strings.Contains(env.Error.Message, cause) {
					t.Errorf("message carries the raw cause %q: %q", cause, env.Error.Message)
				}
			}
		})
	}
}

// TestMergeRun_MergeCandidate_FailOpenLadder pins D7's fail-open half, one
// case per anchor: when the deployment cannot probe, the gate admits. Each
// fixture's stub WOULD refuse (behind=1) if it were reached, so admitting
// proves the anchor — not the stub — is what lets the merge through.
func TestMergeRun_MergeCandidate_FailOpenLadder(t *testing.T) {
	t.Parallel()
	cases := map[string]func(g *mcGateFixture){
		"nil GitHub client": func(g *mcGateFixture) { g.s.cfg.GitHub = nil },
		"no installation": func(g *mcGateFixture) {
			g.repo.mu.Lock()
			g.repo.runs[g.runID].InstallationID = nil
			g.repo.mu.Unlock()
		},
		"unparseable repo": func(g *mcGateFixture) {
			g.repo.mu.Lock()
			g.repo.runs[g.runID].Repo = "not-a-repo"
			g.repo.mu.Unlock()
		},
		"no PR number": func(g *mcGateFixture) {
			pr := "https://github.com/x/y/pull/not-a-number"
			g.repo.mu.Lock()
			g.repo.runs[g.runID].PullRequestURL = &pr
			g.repo.mu.Unlock()
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
			g.gh.behind = 1
			mutate(g)
			g.assertAdmitted(t, g.post(t))
			if g.gh.compareCalls != 0 {
				t.Errorf("compare calls = %d, want 0 (the gate could not probe)", g.gh.compareCalls)
			}
		})
	}
}

// TestMergeRun_MergeCandidate_ConflictGuardRunsFirst pins the ordering: a
// conflicting PR that is ALSO behind still answers 409 merge_conflicting (the
// more specific refusal). Because the fixture is behind, the gate would answer
// merge_base_behind if it ran first. Counterfactual: moving the gate above the
// conflict guard → merge_base_behind → RED.
func TestMergeRun_MergeCandidate_ConflictGuardRunsFirst(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	gh := newMergeConflictGitHubClient(t, &mergeConflictGitHub{mergeable: "false", mergeableState: "dirty", behind: 1})
	seedMergeConflictRun(t, s, repo, runID, gh)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict || decodeMergeErr(t, w).Error.Code != "merge_conflicting" {
		t.Fatalf("status = %d body = %s, want 409 merge_conflicting first", w.Code, w.Body.String())
	}
	if rows := mergeVerdictRows(au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded rows = %d, want 0", len(rows))
	}
}

// --- #4086: merge-readiness refusals -----------------------------------------

// TestMergeRun_ApprovalDismissed_AfterVouchCommit KEEPS the #4619 pin
// (ADR-112's REMOVAL of the #4086 approval_dismissed refusal from the merge
// endpoint) under #4676 (Z10), in two rows over a gate-less spec and a PR
// whose only review was DISMISSED by an operator vouch commit: (a) blocked
// answers 409 merge_checks_pending reason not_merge_ready from the pinned
// readiness pre-read, NEVER approval_dismissed, and nothing is dispatched;
// (b) the same review with mergeable_state clean is admitted. Re-wiring
// approvalDismissedCheck into the endpoint reddens both rows. The gate view
// keeps approvalDismissedCheck as an advisory display.
func TestMergeRun_ApprovalDismissed_AfterVouchCommit(t *testing.T) {
	t.Parallel()
	const approved = "2222222222222222222222222222222222222222"
	for _, state := range []string{"blocked", "clean"} {
		t.Run(state, func(t *testing.T) {
			g := newMCGateFixture(t, mcvNoVerifySpecYAML)
			g.gh.mergeableState = state
			g.gh.reviews = []map[string]any{
				{"id": 11, "user": map[string]any{"login": "operator"}, "state": "DISMISSED", "commit_id": approved},
			}
			seedReadinessEntry(g.au, g.runID, nil, CategoryOperatorCommitVouched, 40, map[string]any{lineageVouchedSHAField: mcvHead})
			w := g.post(t)
			if state == "clean" {
				g.assertAdmitted(t, w)
				return
			}
			env := decodeMergeErr(t, w)
			if w.Code != http.StatusConflict || env.Error.Code != "merge_checks_pending" || env.Error.Details["reason"] != "not_merge_ready" {
				t.Fatalf("status = %d, want 409 merge_checks_pending not_merge_ready:\n%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "approval_dismissed") {
				t.Fatalf("body names approval_dismissed (the #4619 removal regressed):\n%s", w.Body.String())
			}
			if g.merger.called != 0 {
				t.Fatalf("merger called %d times, want 0", g.merger.called)
			}
		})
	}
}

// TestMergeRun_ApprovalDismissed_NeverReviewedAnswersNotMergeReady replaces
// the pre-#4676 "queueing before approval is safe" pin: a pinned dispatch
// never arms an auto-merge, so a never-reviewed blocked PR answers 409
// merge_checks_pending reason not_merge_ready (resumable: no reviewDecision is
// readable here), the verdict is durable and nothing is dispatched.
func TestMergeRun_ApprovalDismissed_NeverReviewedAnswersNotMergeReady(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvNoVerifySpecYAML)
	g.gh.mergeableState = "blocked"
	w := g.post(t)
	env := decodeMergeErr(t, w)
	if w.Code != http.StatusConflict || env.Error.Code != "merge_checks_pending" || env.Error.Details["reason"] != "not_merge_ready" {
		t.Fatalf("status = %d, want 409 merge_checks_pending not_merge_ready:\n%s", w.Code, w.Body.String())
	}
	if g.merger.called != 0 {
		t.Errorf("merger called %d times, want 0", g.merger.called)
	}
	if rows := mergeVerdictRows(g.au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1 (durable)", len(rows))
	}
}

// TestHandleMergeRun_NotMergeReady_ChecksPending (C1): with GitHub unwired the
// pre-read falls through, so the merger's wrapped *forge.NotMergeReadyError is
// the only source; it answers 409 merge_checks_pending reason not_merge_ready
// (never the generic 502) after a durable verdict.
func TestHandleMergeRun_NotMergeReady_ChecksPending(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{err: fmt.Errorf("pinned: %w", &forge.NotMergeReadyError{MergeableState: "blocked", ExpectedHeadSHA: "h1"})}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, nil, nil)
	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	env := decodeMergeErr(t, w)
	if w.Code != http.StatusConflict || env.Error.Code != "merge_checks_pending" {
		t.Fatalf("status = %d, want 409 merge_checks_pending:\n%s", w.Code, w.Body.String())
	}
	d := env.Error.Details
	if d["reason"] != "not_merge_ready" || d["mergeable_state"] != "blocked" || d["resumable"] != true {
		t.Fatalf("details = %v", d)
	}
	if !strings.Contains(env.Error.Message, "never queues an auto-merge") || strings.Contains(env.Error.Message, "retry the merge") {
		t.Fatalf("message = %q", env.Error.Message)
	}
	if rows := mergeVerdictRows(au); len(rows) != 1 {
		t.Errorf("merge_verdict_recorded rows = %d, want 1", len(rows))
	}
}

// seedStaleAcceptanceRun seeds a running run under the acceptance spec with a
// succeeded acceptance stage and a `passed` outcome for head h1, then
// invalidates it through the REAL producer, reopenAcceptanceOnFixupPush, at
// head h2. Returns the acceptance stage id.
func seedStaleAcceptanceRun(t *testing.T, s *Server, repo *autoDriveRepo, au *auditFake, runID uuid.UUID, h1, h2 string) uuid.UUID {
	t.Helper()
	au.stampSequence = true
	stages := acceptanceMergeStages(runID, run.StageStateSucceeded)
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, []byte(autoDriveAcceptanceSpecYAML), stages)
	accID := stages[2].ID
	payload, _ := json.Marshal(map[string]any{"verdict": acceptanceVerdictPassed, "head_sha": h1})
	if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, StageID: &accID, Timestamp: time.Now().UTC(),
		Category: CategoryAcceptanceOutcomeRecorded, Payload: payload,
	}); err != nil {
		t.Fatalf("seed outcome: %v", err)
	}
	s.reopenAcceptanceOnFixupPush(context.Background(), runID, h2)
	if st := stages[2].State; st != run.StageStatePending {
		t.Fatalf("acceptance stage state after the fix-up reopen = %s, want pending (the producer did not run)", st)
	}
	return accID
}

// TestMergeRun_AcceptanceStale_AfterFixupPush pins D2: after a fix-up push
// re-opened a `passed` acceptance stage, the merge is refused 409
// acceptance_stale naming both heads and fishhawk_dispatch_stage with the
// stage id — not admitted on the stale verdict. Counterfactual: deleting the
// acceptanceStaleRefusal call (or making its body return nil) admits the
// merge on the stale `passed` outcome: 200 with merger.called==1 → RED.
func TestMergeRun_AcceptanceStale_AfterFixupPush(t *testing.T) {
	t.Parallel()
	const h1, h2 = "aaaa000000000000000000000000000000000001", "bbbb000000000000000000000000000000000002"
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	accID := seedStaleAcceptanceRun(t, s, repo, au, runID, h1, h2)

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	env := decodeMergeErr(t, w)
	if env.Error.Code != mergeCodeAcceptanceStale {
		t.Errorf("code = %q, want acceptance_stale", env.Error.Code)
	}
	d := env.Error.Details
	if d["verified_head_sha"] != h1 || d["current_head_sha"] != h2 {
		t.Errorf("heads = %v / %v, want %s / %s", d["verified_head_sha"], d["current_head_sha"], h1, h2)
	}
	if d["next_step"] != "fishhawk_dispatch_stage" || d["acceptance_stage_id"] != accID.String() || d["pr_url"] != mergePR {
		t.Errorf("details = %v, want next_step fishhawk_dispatch_stage on stage %s with pr_url", d, accID)
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0 (refused before the append and dispatch)", merger.called, len(mergeVerdictRows(au)))
	}
}

// TestMergeRun_AcceptanceStale_FixupDuringInFlightEpisode pins #5163 at the
// HTTP layer: a fix-up push (h2) lands while the acceptance episode is running,
// so the REAL reopenAcceptanceOnFixupPush writes no acceptance_reopened row,
// and the episode then ships a `passed` verdict bound to its dispatch-anchored
// head h1. The merge is refused 409 acceptance_stale on the fixup_in_episode
// basis, naming fishhawk_retry_stage on the settled stage. Counterfactual:
// replacing acceptanceStaleRefusal's final call to
// acceptanceFixupInEpisodeRefusal with `return nil, nil` admits the merge (200
// with merger.called==1, as TestMergeRun_AcceptanceStale_AfterFixupPush
// documents for this harness) → RED.
func TestMergeRun_AcceptanceStale_FixupDuringInFlightEpisode(t *testing.T) {
	t.Parallel()
	const h1, h2 = "aaaa000000000000000000000000000000000001", "bbbb000000000000000000000000000000000002"
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	au.stampSequence = true
	stages := acceptanceMergeStages(runID, run.StageStateRunning)
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, []byte(autoDriveAcceptanceSpecYAML), stages)
	accID := stages[2].ID
	appendRow := func(stageID *uuid.UUID, category string, payload map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
			RunID: runID, StageID: stageID, Timestamp: time.Now().UTC(), Category: category, Payload: raw,
		}); err != nil {
			t.Fatalf("seed %s: %v", category, err)
		}
	}
	appendRow(&accID, CategoryAcceptanceDispatched, map[string]any{})
	appendRow(&stages[1].ID, CategoryFixupPushed, map[string]any{"head_sha": h2})
	s.reopenAcceptanceOnFixupPush(context.Background(), runID, h2)
	if rows, err := au.ListForRunByCategory(context.Background(), runID, CategoryAcceptanceReopened); err != nil || len(rows) != 0 {
		t.Fatalf("precondition: acceptance_reopened rows after the in-flight fix-up = %d (err %v), want 0", len(rows), err)
	}
	if st := stages[2].State; st != run.StageStateRunning {
		t.Fatalf("precondition: acceptance stage state after the in-flight fix-up = %s, want running (untouched)", st)
	}
	stages[2].State = run.StageStateSucceeded
	appendRow(&accID, CategoryAcceptanceOutcomeRecorded, map[string]any{"verdict": acceptanceVerdictPassed, "head_sha": h1})

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	env := decodeMergeErr(t, w)
	if env.Error.Code != mergeCodeAcceptanceStale {
		t.Errorf("code = %q, want acceptance_stale", env.Error.Code)
	}
	d := env.Error.Details
	if d["stale_basis"] != staleBasisFixupInEpisode {
		t.Errorf("stale_basis = %v, want %s", d["stale_basis"], staleBasisFixupInEpisode)
	}
	if d["verified_head_sha"] != h1 || d["current_head_sha"] != h2 {
		t.Errorf("heads = %v / %v, want %s / %s", d["verified_head_sha"], d["current_head_sha"], h1, h2)
	}
	if d["next_step"] != "fishhawk_retry_stage" || d["acceptance_stage_id"] != accID.String() || d["pr_url"] != mergePR {
		t.Errorf("details = %v, want next_step fishhawk_retry_stage on stage %s with pr_url", d, accID)
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0 (refused before the append and dispatch)", merger.called, len(mergeVerdictRows(au)))
	}
}

// TestMergeRun_AcceptanceStale_ReadErrorFailsClosed: an acceptance_reopened
// read error is a 500 with nothing recorded and nothing dispatched — never an
// admit. The stage is pending with a `passed` outcome seeded by construction,
// so the acceptance gate (which does not read the reopen category on a
// non-terminal stage) admits and the stale check's read is the only one that
// fails.
func TestMergeRun_AcceptanceStale_ReadErrorFailsClosed(t *testing.T) {
	t.Parallel()
	merger := &fakeMerger{}
	s, repo, au := newAutoDriveMergeServer(t, merger)
	runID := uuid.New()
	stages := acceptanceMergeStages(runID, run.StageStatePending)
	seedMergeRun(t, repo, runID, run.StateRunning, mergePR, []byte(autoDriveAcceptanceSpecYAML), stages)
	seedStageScopedOutcome(au, runID, stages[2].ID, 5, acceptanceVerdictPassed)
	au.listByCategoryErrCategory = CategoryAcceptanceReopened

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (fail closed):\n%s", w.Code, w.Body.String())
	}
	if merger.called != 0 || len(mergeVerdictRows(au)) != 0 {
		t.Errorf("merger.called=%d rows=%d, want 0/0", merger.called, len(mergeVerdictRows(au)))
	}
}

// TestMergeRun_AcceptanceStale_GuardPrecedesMergeSeam pins the placement: with
// NO GateMerger wired the stale verdict is still reported (409
// acceptance_stale), not masked by the 503 merge_seam_unconfigured.
func TestMergeRun_AcceptanceStale_GuardPrecedesMergeSeam(t *testing.T) {
	t.Parallel()
	s, repo, au := newAutoDriveMergeServer(t, nil)
	runID := uuid.New()
	seedStaleAcceptanceRun(t, s, repo, au, runID, "h1", "h2")

	w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "go"}, withMergeOperator)
	if w.Code != http.StatusConflict || decodeMergeErr(t, w).Error.Code != mergeCodeAcceptanceStale {
		t.Fatalf("status = %d body = %s, want 409 acceptance_stale before the merge-seam guard", w.Code, w.Body.String())
	}
}

// mcqGateStore wires a fake ADR-092 queue answering ActiveForRun with st/found/err.
// Its D1 dispatch ledger grants every claim, so an admitted inline merge
// dispatches (ADR-093 slice 2).
func (g *mcGateFixture) mcqGateStore(st mergequeue.Status, found bool, err error) {
	g.s.cfg.MergeQueue = mcqGateLedgerStore{&mcqFaultStore{activeForRun: func(uuid.UUID) (mergequeue.Status, bool, error) {
		return st, found, err
	}}}
}

// mcqGateLedgerStore is an mcqFaultStore whose D1 claim always succeeds.
type mcqGateLedgerStore struct{ *mcqFaultStore }

func (mcqGateLedgerStore) ClaimMergeDispatch(_ context.Context, runID uuid.UUID, path, head string) (mergequeue.DispatchClaim, error) {
	return mergequeue.DispatchClaim{RunID: runID, State: mergequeue.DispatchDispatched, Path: path, HeadSHA: head}, nil
}

func (mcqGateLedgerStore) MarkMergeDispatchFailed(context.Context, uuid.UUID, string) error {
	return nil
}

func (mcqGateLedgerStore) ReleaseMergeDispatch(context.Context, mergequeue.DispatchClaim) error {
	return nil
}

// TestMergeRun_MergeCandidate_HeldRefusedBeforeBehind pins the ADR-092 held arm
// (#4200): a run whose queue entry is HELD — and whose PR is ALSO behind, the
// expected shape for a held PR — is refused 409 merge_candidate_held naming its
// position, the live run, the anchored head and fishhawk_get_run_status, and the
// behind probe never runs. Counterfactual: deleting the held arm in
// mergeCandidateGate answers merge_base_behind → RED (the fixture is behind, so
// only the held arm's PLACEMENT before the probe yields merge_candidate_held).
func TestMergeRun_MergeCandidate_HeldRefusedBeforeBehind(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvNoVerifySpecYAML)
	g.gh.behind = 1
	live := uuid.New()
	g.mcqGateStore(mcqHeldStatus(g.runID, 2, &live, "anchored0"), true, nil)

	env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeCandidateHeld)
	d := env.Error.Details
	if d["queue_state"] != "held" || d["queue_position"] != float64(2) || d["live_run_id"] != live.String() ||
		d["anchored_head_sha"] != "anchored0" || d["head_sha"] != mcvHead || d["base_ref"] != mcvBaseRef ||
		d["next_step"] != "fishhawk_get_run_status" {
		t.Errorf("details = %v, want held/2/live/anchored0/head/base/fishhawk_get_run_status", d)
	}
	for _, want := range []string{"position 2", live.String(), "self-heals on the periodic pump", "fishhawk_rebase_run_branch pumps the base manually", "fishhawk_get_run_status"} {
		if !strings.Contains(env.Error.Message, want) {
			t.Errorf("message missing %q: %q", want, env.Error.Message)
		}
	}
	if g.gh.compareCalls != 0 {
		t.Errorf("behind probe ran %d times, want 0 (the held arm precedes it)", g.gh.compareCalls)
	}
}

// TestMergeRun_MergeCandidate_HeldWithoutLiveRun: a held entry on a base with
// no live entry (between hand-offs) still refuses, with no live_run_id key.
func TestMergeRun_MergeCandidate_HeldWithoutLiveRun(t *testing.T) {
	t.Parallel()
	g := newMCGateFixture(t, mcvNoVerifySpecYAML)
	g.mcqGateStore(mcqHeldStatus(g.runID, 1, nil, mcvHead), true, nil)

	env := g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeCandidateHeld)
	if _, ok := env.Error.Details["live_run_id"]; ok {
		t.Errorf("details carry live_run_id with no live entry: %v", env.Error.Details)
	}
	if !strings.Contains(env.Error.Message, "no run yet") {
		t.Errorf("message does not say no run holds the line: %q", env.Error.Message)
	}
}

// TestMergeRun_MergeCandidate_QueueNotHeldFallsThrough pins that only HELD
// refuses: a LIVE entry, no active entry, and an unreadable queue (fail-open)
// all reach today's ADR-090 checks — behind → merge_base_behind, up to date →
// admitted. Counterfactual: making the read-error arm refuse (return a gate
// result instead of nil) turns the error rows into a non-merge_base_behind
// answer / a refusal → RED; widening the held predicate to any entry turns the
// live rows into merge_candidate_held → RED.
func TestMergeRun_MergeCandidate_QueueNotHeldFallsThrough(t *testing.T) {
	t.Parallel()
	liveSt := mcqHeldStatus(uuid.Nil, 0, nil, mcvHead)
	liveSt.Entry.State, liveSt.Entry.Phase = mergequeue.StateLive, mergequeue.PhaseVerifying
	cases := []struct {
		name   string
		st     mergequeue.Status
		found  bool
		err    error
		behind int
	}{
		{name: "live behind", st: liveSt, found: true, behind: 1},
		{name: "live up to date", st: liveSt, found: true},
		{name: "no entry behind", behind: 1},
		{name: "read error behind", err: errMCQStore, behind: 1},
		{name: "read error up to date", err: errMCQStore},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newMCGateFixture(t, mcvNoVerifySpecYAML)
			g.gh.behind = tc.behind
			g.mcqGateStore(tc.st, tc.found, tc.err)
			if tc.behind > 0 {
				g.assertRefused(t, g.post(t), http.StatusConflict, mergeCodeBaseBehind)
				return
			}
			g.assertAdmitted(t, g.post(t))
		})
	}
}

// TestMergeRun_ReviewCoverageIncomplete_409NoWrite pins the #4219 hold on the
// operator merge endpoint: the d3b1d915 shape refuses 409
// review_coverage_incomplete naming slice 1 and fishhawk_rerun_review, with the
// merger NOT called and ZERO merge_verdict_recorded rows read back after the
// call (committed state, not error identity).
func TestMergeRun_ReviewCoverageIncomplete_409NoWrite(t *testing.T) {
	t.Parallel()
	h := newCoverageHarness(t)
	c1 := h.d3b1d915(t)

	w := postMergeRun(t, h.s, h.parentID, mergeRunRequest{Verdict: "lgtm"}, withMergeOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	for _, want := range []string{`"code":"review_coverage_incomplete"`, c1.String(), `"next_step":"fishhawk_rerun_review"`, `"uncovered_slices"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("body missing %s:\n%s", want, w.Body.String())
		}
	}
	if h.merger.called != 0 {
		t.Errorf("merger called %d times, want 0", h.merger.called)
	}
	if rows := mergeVerdictRows(h.au); len(rows) != 0 {
		t.Errorf("merge_verdict_recorded rows = %d, want 0", len(rows))
	}
}

// TestMergeRun_ReviewCoverageReadError_500NoWrite pins the fail-closed read:
// an audit read error is a 500 with nothing recorded and no dispatch.
func TestMergeRun_ReviewCoverageReadError_500NoWrite(t *testing.T) {
	t.Parallel()
	h := newCoverageHarness(t)
	c1 := h.d3b1d915(t)
	h.s.cfg.AuditRepo = runScopedErrAudit{auditFake: h.au, failRun: c1}

	w := postMergeRun(t, h.s, h.parentID, mergeRunRequest{Verdict: "lgtm"}, withMergeOperator)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "read review coverage failed") {
		t.Fatalf("status = %d, want 500 read review coverage failed:\n%s", w.Code, w.Body.String())
	}
	if h.merger.called != 0 || len(mergeVerdictRows(h.au)) != 0 {
		t.Errorf("merger called %d, verdict rows %d, want 0 and 0", h.merger.called, len(mergeVerdictRows(h.au)))
	}
}

// TestMergeRun_ReviewCoverageHold_BeforeMergeSeamGuard pins the placement: the
// hold needs no merge seam, so an unconfigured GateMerger still refuses 409
// review_coverage_incomplete rather than 503.
func TestMergeRun_ReviewCoverageHold_BeforeMergeSeamGuard(t *testing.T) {
	t.Parallel()
	h := newCoverageHarness(t)
	h.d3b1d915(t)
	h.s.cfg.GateMerger = nil
	w := postMergeRun(t, h.s, h.parentID, mergeRunRequest{Verdict: "lgtm"}, withMergeOperator)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "review_coverage_incomplete") {
		t.Fatalf("status = %d, want 409 review_coverage_incomplete before the seam guard:\n%s", w.Code, w.Body.String())
	}
}

// TestMergeRun_ReviewCoverageCovered_Proceeds pins that a covered parent (a
// re-run round recorded a verdict) merges normally.
func TestMergeRun_ReviewCoverageCovered_Proceeds(t *testing.T) {
	t.Parallel()
	h := newCoverageHarness(t)
	h.d3b1d915(t)
	h.round(h.parentID, 30, 1, "implement_reviewed")
	// #5045: a decomposed parent carries its implement stage (the stage the
	// in-lock blocking-concern reconcile attaches copies to); the harness
	// seeds none, which that reconcile reads as fail-closed.
	h.repo.mu.Lock()
	h.repo.stagesByRun[h.parentID] = []*run.Stage{{ID: uuid.New(), RunID: h.parentID, Sequence: 1,
		Type: run.StageTypeImplement, State: run.StageStateSucceeded}}
	h.repo.mu.Unlock()
	w := postMergeRun(t, h.s, h.parentID, mergeRunRequest{Verdict: "lgtm"}, withMergeOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if h.merger.called != 1 || len(mergeVerdictRows(h.au)) != 1 {
		t.Errorf("merger called %d, verdict rows %d, want 1 and 1", h.merger.called, len(mergeVerdictRows(h.au)))
	}
}

// ADR-093 slice 1 (E87.4 / #4295): the merge_run ENQUEUE arm over the real
// Postgres stores (the mcq fixture) with a recording merger.

// mqFailEnteredAudit fails every merge_queue_entered append (approval
// condition C3) and delegates everything else.
type mqFailEnteredAudit struct {
	audit.Repository
}

func (a mqFailEnteredAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryMergeQueueEntered {
		return nil, errors.New("audit chain unavailable")
	}
	return a.Repository.AppendChained(ctx, p)
}

// mqMergeFixture seeds one behind run under mqeSpecYAML (approved by alice
// unless approved is false) and wires a recording merger.
func mqMergeFixture(t *testing.T, approved bool) (*mcqFixture, *mcqRun, *fakeMerger) {
	t.Helper()
	f := newMCQFixture(t)
	merger := &fakeMerger{}
	f.srv.cfg.GateMerger = merger
	r := f.seed("m", "m0", []byte(mqeSpecYAML))
	f.behind(r, "m0", "m1")
	if approved {
		f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("alice") })
	}
	return f, r, merger
}

func (f *mcqFixture) mergeRun(r *mcqRun) *httptest.ResponseRecorder {
	f.t.Helper()
	return postMergeRun(f.t, f.srv, r.id, mergeRunRequest{Verdict: "ship it"}, withMergeOperator)
}

func (f *mcqFixture) intentAt(r *mcqRun) []bool {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT merge_intent_at IS NOT NULL FROM merge_candidate_queue_entries WHERE run_id = $1 ORDER BY enqueued_at, id`, r.id)
	if err != nil {
		f.t.Fatalf("query intent: %v", err)
	}
	defer rows.Close()
	var out []bool
	for rows.Next() {
		var b bool
		if err := rows.Scan(&b); err != nil {
			f.t.Fatalf("scan: %v", err)
		}
		out = append(out, b)
	}
	return out
}

func TestMergeRun_BehindEligibleRunQueues(t *testing.T) {
	t.Parallel()
	f, r, merger := mqMergeFixture(t, true)
	w := f.mergeRun(r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("merge = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	var resp mergeRunResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Queued || resp.MergeQueued || resp.QueueState != "held" || resp.QueuePosition != 1 ||
		resp.BaseRef != mcqBase || resp.AnchoredHeadSHA != "m0" || resp.EntryID == "" || resp.IntentSequence == 0 || resp.AlreadyQueued {
		t.Fatalf("response = %+v, want queued held position 1 anchored m0 with an intent sequence", resp)
	}
	f.srv.bgMergeQueuePump.Wait()
	if got := f.intentAt(r); len(got) != 1 || !got[0] {
		t.Fatalf("entries merge_intent_at set = %v, want one entry with intent", got)
	}
	rows := f.rows(r, CategoryMergeQueueEntered)
	if len(rows) != 1 || rows[0].Sequence != resp.IntentSequence {
		t.Fatalf("merge_queue_entered rows = %d, want 1 at sequence %d", len(rows), resp.IntentSequence)
	}
	var payload map[string]any
	_ = json.Unmarshal(rows[0].Payload, &payload)
	if payload["verdict"] != "ship it" || payload["gate_code"] != mergeCodeBaseBehind || payload["anchored_head_sha"] != "m0" {
		t.Fatalf("merge_queue_entered payload = %v", payload)
	}
	if n := len(f.rows(r, CategoryMergeVerdictRecorded)); n != 0 {
		t.Fatalf("merge_verdict_recorded rows = %d, want 0 on the queued path", n)
	}
	if merger.called != 0 {
		t.Fatalf("merger called %d times, want 0", merger.called)
	}
	// The detached pump admitted it: the empty line went live.
	f.requireState(r, "live", "")
}

func TestMergeRun_LiveRunMarksIntentOnce(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("first merge = %d:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	w := f.mergeRun(r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("second merge = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	var resp mergeRunResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.AlreadyQueued || resp.QueueState != "live" {
		t.Fatalf("second response = %+v, want already_queued on the live entry", resp)
	}
	f.srv.bgMergeQueuePump.Wait()
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 1 {
		t.Fatalf("merge_queue_entered rows = %d, want exactly 1", n)
	}
}

func TestMergeRun_HeldRunWithoutIntentMarksIt(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	other := f.seed("o", "o0", []byte(mcvUndelegatedSpecYAML))
	f.behind(other, "o0", "o1")
	f.rebase(other) // takes the line
	f.rebase(r)     // held behind it, no intent (rebase path)
	if got := f.intentAt(r); len(got) != 1 || got[0] {
		t.Fatalf("pre-merge intent = %v, want one held entry without intent", got)
	}
	w := f.mergeRun(r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("merge = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	var resp mergeRunResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.QueueState != "held" || resp.QueuePosition != 1 || resp.LiveRunID != other.id.String() || resp.AlreadyQueued {
		t.Fatalf("response = %+v, want held position 1 behind %s", resp, other.id)
	}
	f.srv.bgMergeQueuePump.Wait()
	if got := f.intentAt(r); len(got) != 1 || !got[0] {
		t.Fatalf("intent = %v, want the same entry marked", got)
	}
}

// TestMergeRun_IneligibleBehindRunRefusesWithoutRows is the done-means
// counterfactual vehicle: the run is behind, acceptance not declared, checks
// green, no concern — only its EMPTY reviews listing (no live approval)
// separates it from an enqueue.
func TestMergeRun_IneligibleBehindRunRefusesWithoutRows(t *testing.T) {
	t.Parallel()
	f, r, merger := mqMergeFixture(t, false)
	w := f.mergeRun(r)
	if w.Code != http.StatusConflict {
		t.Fatalf("merge = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	body := env.Error
	if body.Code != mergeCodeBaseBehind || !strings.Contains(body.Message, "does not contain the current tip") {
		t.Fatalf("refusal = %s %q, want today's merge_base_behind", body.Code, body.Message)
	}
	if got, _ := json.Marshal(body.Details["merge_queue_ineligible"]); string(got) != `["not_approved"]` {
		t.Fatalf("merge_queue_ineligible = %s, want [not_approved]", got)
	}
	f.srv.bgMergeQueuePump.Wait()
	if es := f.entries(r); len(es) != 0 {
		t.Fatalf("queue entries = %d, want 0", len(es))
	}
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 0 {
		t.Fatalf("merge_queue_entered rows = %d, want 0", n)
	}
	if merger.called != 0 {
		t.Fatalf("merger called %d times", merger.called)
	}
}

func TestMergeRun_UndeterminableEligibilityRefuses(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	f.gh.set(func() { f.gh.reviewsStatus[r.pr] = http.StatusInternalServerError })
	w := f.mergeRun(r)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"merge_queue_ineligible":["undeterminable"]`) {
		t.Fatalf("merge = %d %s, want 409 with merge_queue_ineligible [undeterminable]", w.Code, w.Body.String())
	}
	if es := f.entries(r); len(es) != 0 {
		t.Fatalf("queue entries = %d, want 0", len(es))
	}
}

// TestMergeRun_AuditAppendFailureLeavesNoEntry pins approval condition C3:
// merge_queue_entered is appended BEFORE the queue write, so a failed append
// leaves no entry and no merge_intent_at and answers 503; a retry records.
func TestMergeRun_AuditAppendFailureLeavesNoEntry(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	f.srv.cfg.AuditRepo = mqFailEnteredAudit{Repository: f.audit}
	w := f.mergeRun(r)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "merge_queue_unrecorded") {
		t.Fatalf("merge = %d %s, want 503 merge_queue_unrecorded", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	if es := f.entries(r); len(es) != 0 {
		t.Fatalf("queue entries after a failed append = %d, want 0 (record before commit)", len(es))
	}
	f.srv.cfg.AuditRepo = f.audit
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("retry = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 1 {
		t.Fatalf("merge_queue_entered rows after retry = %d, want 1", n)
	}
	if got := f.intentAt(r); len(got) != 1 || !got[0] {
		t.Fatalf("intent after retry = %v", got)
	}
}

func TestMergeRun_QueueUnwiredKeepsTodaysRefusal(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	f.srv.cfg.MergeQueue = nil
	w := f.mergeRun(r)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), mergeCodeBaseBehind) ||
		strings.Contains(w.Body.String(), "merge_queue_ineligible") {
		t.Fatalf("merge = %d %s, want today's merge_base_behind with no queue detail", w.Code, w.Body.String())
	}
}

func TestMergeRun_EnqueueArmSkipsRedAndUnreadableGates(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	for _, code := range []string{mergeCodeCandidateVerifyFailed, mergeCodeCandidateCheckFailed} {
		req := withMergeOperator(httptest.NewRequest(http.MethodPost, "/", nil))
		w := httptest.NewRecorder()
		handled, ineligible := f.srv.mergeQueueEnqueueArm(w, req, f.runRow(r), r.prURL, "v", "github:ops",
			mergeCandidateGateResult{Code: code, prHeadSHA: "m0", prBaseRef: mcqBase}, nil)
		if handled || ineligible != nil {
			t.Fatalf("%s: handled=%v ineligible=%v, want today's refusal untouched", code, handled, ineligible)
		}
	}
	if es := f.entries(r); len(es) != 0 {
		t.Fatalf("queue entries = %d, want 0", len(es))
	}
}

func decodeMergeRunResponse(t *testing.T, w *httptest.ResponseRecorder) mergeRunResponse {
	t.Helper()
	var resp mergeRunResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return resp
}

// TestMergeRun_ConcurrentMergesRecordOneIntent pins the merge-intent lock:
// merge A parks INSIDE its queue write (after its merge_queue_entered append)
// while merge B of the same run starts. Under the lock B waits, then re-reads
// the entry, sees A's intent and answers already_queued with A's sequence:
// one row, one intent, both answers naming it. Counterfactual: calling the
// decision without WithMergeIntentLock lets B read "no intent" and append a
// second row while A is parked — two rows, two sequences, RED. Both write
// paths are covered: a fresh Enqueue and MarkMergeIntent on a held entry.
func TestMergeRun_ConcurrentMergesRecordOneIntent(t *testing.T) {
	// Sequential (#5817): each subtest waits time.After(timescale.D(300ms)) for a second merge that only the lock can stop.
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%v", held), func(t *testing.T) {
			f, r, _ := mqMergeFixture(t, true)
			if held {
				other := f.seed("o", "o0", []byte(mcvUndelegatedSpecYAML))
				f.behind(other, "o0", "o1")
				f.rebase(other)
				f.rebase(r) // held behind other, no intent
			}
			parked, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			park := func() { once.Do(func() { close(parked); <-release }) }
			f.srv.cfg.MergeQueue = &mcqFaultStore{Store: f.store,
				enqueue: func(req mergequeue.EnqueueRequest) (mergequeue.EnqueueResult, error) {
					park()
					return f.store.Enqueue(context.Background(), req)
				},
				markIntent: func(id uuid.UUID) (mergequeue.MergeIntentResult, error) {
					park()
					return f.store.MarkMergeIntent(context.Background(), id, nil)
				},
			}
			first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
			go func() { first <- f.mergeRun(r) }()
			<-parked
			go func() { second <- f.mergeRun(r) }()
			var wb *httptest.ResponseRecorder
			select {
			case wb = <-second: // only reachable without the lock
			case <-time.After(timescale.D(300 * time.Millisecond)):
			}
			close(release)
			wa := <-first
			if wb == nil {
				wb = <-second
			}
			f.srv.bgMergeQueuePump.Wait()
			if wa.Code != http.StatusAccepted || wb.Code != http.StatusAccepted {
				t.Fatalf("merges = %d / %d, want 202 / 202:\n%s\n%s", wa.Code, wb.Code, wa.Body.String(), wb.Body.String())
			}
			ra, rb := decodeMergeRunResponse(t, wa), decodeMergeRunResponse(t, wb)
			rows := f.rows(r, CategoryMergeQueueEntered)
			if len(rows) != 1 {
				t.Fatalf("merge_queue_entered rows = %d, want exactly 1 for one intent transition", len(rows))
			}
			if ra.IntentSequence != rows[0].Sequence || rb.IntentSequence != rows[0].Sequence {
				t.Fatalf("intent sequences = %d / %d, want both %d (the one row)", ra.IntentSequence, rb.IntentSequence, rows[0].Sequence)
			}
			if ra.AlreadyQueued || !rb.AlreadyQueued {
				t.Fatalf("already_queued = %v / %v, want false for the first and true for the second", ra.AlreadyQueued, rb.AlreadyQueued)
			}
			if got := f.intentAt(r); len(got) != 1 || !got[0] {
				t.Fatalf("entries merge_intent_at set = %v, want one entry with intent", got)
			}
		})
	}
}

// TestMergeRun_QueueWriteFailureAfterAppend pins the documented
// record-before-commit residual: a queue write that fails AFTER the
// merge_queue_entered append answers 503 merge_queue_write_failed and leaves
// that row with no entry; the retry appends a second row and records the
// intent, and a repeat merge names the RETRY's row.
func TestMergeRun_QueueWriteFailureAfterAppend(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	var fail atomic.Bool
	fail.Store(true)
	f.srv.cfg.MergeQueue = &mcqFaultStore{Store: f.store,
		enqueue: func(req mergequeue.EnqueueRequest) (mergequeue.EnqueueResult, error) {
			if fail.Load() {
				return mergequeue.EnqueueResult{}, errMCQStore
			}
			return f.store.Enqueue(context.Background(), req)
		},
	}
	w := f.mergeRun(r)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "merge_queue_write_failed") {
		t.Fatalf("merge = %d %s, want 503 merge_queue_write_failed", w.Code, w.Body.String())
	}
	if es := f.entries(r); len(es) != 0 {
		t.Fatalf("queue entries after a failed write = %d, want 0", len(es))
	}
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 1 {
		t.Fatalf("merge_queue_entered rows after a failed write = %d, want the 1 orphan", n)
	}
	fail.Store(false)
	w = f.mergeRun(r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("retry = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	rows := f.rows(r, CategoryMergeQueueEntered)
	if len(rows) != 2 || decodeMergeRunResponse(t, w).IntentSequence != rows[1].Sequence {
		t.Fatalf("rows = %d, retry intent_sequence = %d, want 2 rows and the newest (%d)", len(rows), decodeMergeRunResponse(t, w).IntentSequence, rows[len(rows)-1].Sequence)
	}
	if got := f.intentAt(r); len(got) != 1 || !got[0] {
		t.Fatalf("intent after retry = %v", got)
	}
	repeat := decodeMergeRunResponse(t, f.mergeRun(r))
	if !repeat.AlreadyQueued || repeat.IntentSequence != rows[1].Sequence {
		t.Fatalf("repeat = %+v, want already_queued naming sequence %d", repeat, rows[1].Sequence)
	}
}

// TestMergeRun_RepeatNamesTheIntentRowNotACrossBaseOrphan: a base change
// whose queue write fails leaves an orphan merge_queue_entered row naming the
// NEW base while the old entry keeps its intent. A repeat merge on the old
// base must answer the row that recorded that intent, not the newer orphan.
// Counterfactual: taking the newest row regardless of base_ref answers the
// orphan's sequence, RED.
func TestMergeRun_RepeatNamesTheIntentRowNotACrossBaseOrphan(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("first merge = %d:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	intentRow := f.rows(r, CategoryMergeQueueEntered)[0].Sequence
	f.srv.cfg.MergeQueue = &mcqFaultStore{Store: f.store,
		enqueue: func(mergequeue.EnqueueRequest) (mergequeue.EnqueueResult, error) {
			return mergequeue.EnqueueResult{}, errMCQStore
		},
	}
	req := withMergeOperator(httptest.NewRequest(http.MethodPost, "/", nil))
	w := httptest.NewRecorder()
	handled, _ := f.srv.mergeQueueEnqueueArm(w, req, f.runRow(r), r.prURL, "v", "github:ops",
		mergeCandidateGateResult{Code: mergeCodeBaseBehind, prHeadSHA: "m0", prBaseRef: "release"}, nil)
	if !handled || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("base-change merge = %v %d, want a handled 503:\n%s", handled, w.Code, w.Body.String())
	}
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 2 {
		t.Fatalf("merge_queue_entered rows = %d, want the intent row plus the orphan", n)
	}
	f.srv.cfg.MergeQueue = f.store
	repeat := decodeMergeRunResponse(t, f.mergeRun(r))
	if !repeat.AlreadyQueued || repeat.BaseRef != mcqBase || repeat.IntentSequence != intentRow {
		t.Fatalf("repeat = %+v, want already_queued on %s naming sequence %d", repeat, mcqBase, intentRow)
	}
}

// TestMergeRun_ReadBackMissAnswers503: an entry that is gone when the arm
// reads it back after the write answers 503 merge_queue_write_failed, never a
// 202 built from a missing entry.
func TestMergeRun_ReadBackMissAnswers503(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	var wrote atomic.Bool
	f.srv.cfg.MergeQueue = &mcqFaultStore{Store: f.store,
		enqueue: func(req mergequeue.EnqueueRequest) (mergequeue.EnqueueResult, error) {
			wrote.Store(true)
			return f.store.Enqueue(context.Background(), req)
		},
		activeForRun: func(id uuid.UUID) (mergequeue.Status, bool, error) {
			if wrote.Load() {
				return mergequeue.Status{}, false, nil
			}
			return f.store.ActiveForRun(context.Background(), id)
		},
	}
	w := f.mergeRun(r)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "could not be read back (the entry left the queue)") {
		t.Fatalf("merge = %d %s, want 503 merge_queue_write_failed naming the read-back", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
}

// TestMergeRun_EnqueueArmSkipsUnownedInFlightPass: an in-flight pass with no
// active queue entry (e.g. fan_in) keeps today's refusal and writes nothing.
// Counterfactual: deleting the skip lets this eligible run enqueue, RED.
func TestMergeRun_EnqueueArmSkipsUnownedInFlightPass(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	req := withMergeOperator(httptest.NewRequest(http.MethodPost, "/", nil))
	w := httptest.NewRecorder()
	handled, ineligible := f.srv.mergeQueueEnqueueArm(w, req, f.runRow(r), r.prURL, "v", "github:ops",
		mergeCandidateGateResult{Code: mergeCodeCandidateUnverified, prHeadSHA: "m0", prBaseRef: mcqBase,
			Details: map[string]any{"verify_state": mergeCandidateStateInFlight}}, nil)
	if handled || ineligible != nil {
		t.Fatalf("handled=%v ineligible=%v, want today's refusal untouched", handled, ineligible)
	}
	if es := f.entries(r); len(es) != 0 {
		t.Fatalf("queue entries = %d, want 0", len(es))
	}
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 0 {
		t.Fatalf("merge_queue_entered rows = %d, want 0", n)
	}
}

// TestMergeRun_EnqueueOnNewBaseDropsTheOldEntry: a run whose entry is live on
// one base, merged against another, is enqueued on the new base; the old
// entry is dropped base_changed with its settled audit row.
func TestMergeRun_EnqueueOnNewBaseDropsTheOldEntry(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("first merge = %d:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	old := f.requireState(r, "live", "")
	req := withMergeOperator(httptest.NewRequest(http.MethodPost, "/", nil))
	w := httptest.NewRecorder()
	handled, _ := f.srv.mergeQueueEnqueueArm(w, req, f.runRow(r), r.prURL, "v", "github:ops",
		mergeCandidateGateResult{Code: mergeCodeBaseBehind, prHeadSHA: "m0", prBaseRef: "release"}, nil)
	f.srv.bgMergeQueuePump.Wait()
	if !handled || w.Code != http.StatusAccepted {
		t.Fatalf("base-change merge = %v %d, want a handled 202:\n%s", handled, w.Code, w.Body.String())
	}
	if resp := decodeMergeRunResponse(t, w); resp.BaseRef != "release" || resp.AlreadyQueued {
		t.Fatalf("response = %+v, want a fresh enqueue on release", resp)
	}
	var dropped bool
	for _, e := range f.entries(r) {
		if e.ID == old.ID {
			dropped = e.State == mergequeue.StateDropped && e.EjectReason == mergequeue.ReasonBaseChanged
		}
	}
	if !dropped {
		t.Fatalf("old entry %s not dropped base_changed: %+v", old.ID, f.entries(r))
	}
	var settled bool
	for _, row := range f.rows(r, CategoryMergeCandidateQueueSettled) {
		var p map[string]any
		_ = json.Unmarshal(row.Payload, &p)
		settled = settled || p["entry_id"] == old.ID.String()
	}
	if !settled {
		t.Fatal("no merge_candidate_queue_settled row names the dropped entry")
	}
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 2 {
		t.Fatalf("merge_queue_entered rows = %d, want 2 (one per base)", n)
	}
}

// TestMergeRun_IntentLockFailuresKeepTodaysRefusal: a merge-intent lock that
// cannot be taken, or an entry unreadable under it, writes nothing and
// renders today's merge_base_behind refusal.
func TestMergeRun_IntentLockFailuresKeepTodaysRefusal(t *testing.T) {
	t.Parallel()
	for name, fs := range map[string]func(*mcqFixture) *mcqFaultStore{
		"lock unavailable": func(f *mcqFixture) *mcqFaultStore {
			return &mcqFaultStore{Store: f.store, intentLock: func(context.Context, func(context.Context) error) error { return errMCQStore }}
		},
		"entry unreadable under the lock": func(f *mcqFixture) *mcqFaultStore {
			var locked atomic.Bool
			return &mcqFaultStore{Store: f.store,
				intentLock: func(ctx context.Context, fn func(context.Context) error) error { locked.Store(true); return fn(ctx) },
				activeForRun: func(id uuid.UUID) (mergequeue.Status, bool, error) {
					if locked.Load() {
						return mergequeue.Status{}, false, errMCQStore
					}
					return f.store.ActiveForRun(context.Background(), id)
				},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, r, _ := mqMergeFixture(t, true)
			f.srv.cfg.MergeQueue = fs(f)
			w := f.mergeRun(r)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), mergeCodeBaseBehind) {
				t.Fatalf("merge = %d %s, want today's 409 merge_base_behind", w.Code, w.Body.String())
			}
			if es := f.entries(r); len(es) != 0 {
				t.Fatalf("queue entries = %d, want 0", len(es))
			}
			if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 0 {
				t.Fatalf("merge_queue_entered rows = %d, want 0", n)
			}
		})
	}
}

// mqFailListAudit fails every merge_queue_entered READ (ListForRunByCategory)
// and delegates everything else.
type mqFailListAudit struct {
	audit.Repository
}

func (a mqFailListAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == CategoryMergeQueueEntered {
		return nil, errors.New("audit read unavailable")
	}
	return a.Repository.ListForRunByCategory(ctx, runID, category)
}

// TestMergeRun_AlreadyQueuedAuditReadFailureIs503: a repeat merge of a LEGACY
// entry (its intent recorded before 0108, so merge_intent_sequence is NULL and
// the answer must read the merge_queue_entered row back), when that row
// cannot be read back, answers a retryable 503 merge_queue_write_failed,
// never a 202 naming intent_sequence 0, and writes nothing (the committed
// row count is still 1). Counterfactual: swallowing the read error answers
// 202 already_queued with intent_sequence 0, RED.
func TestMergeRun_AlreadyQueuedAuditReadFailureIs503(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("first merge = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	f.exec(`UPDATE merge_candidate_queue_entries SET merge_intent_sequence = NULL WHERE run_id = $1`, r.id)
	f.srv.cfg.AuditRepo = mqFailListAudit{Repository: f.audit}
	w := f.mergeRun(r)
	f.srv.bgMergeQueuePump.Wait()
	body := w.Body.String()
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(body, "merge_queue_write_failed") ||
		!strings.Contains(body, `"retryable":true`) || strings.Contains(body, `"queued":true`) {
		t.Fatalf("repeat merge = %d %s, want a retryable 503 merge_queue_write_failed and no queued answer", w.Code, body)
	}
	if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 1 {
		t.Fatalf("merge_queue_entered rows = %d, want still 1 (nothing written)", n)
	}
}

// TestMergeRun_IntentDecisionRunsOnLockDeadline: the request context carries
// no deadline, but the decision's in-lock ActiveForRun (the first one
// recorded after WithMergeIntentLock; earlier ones are routing reads before
// the lock) runs on the lock's fn context, bounded by the intent fn deadline.
// Counterfactual: passing r instead of r.WithContext(fctx) records no
// deadline, RED.
func TestMergeRun_IntentDecisionRunsOnLockDeadline(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	fs := &mcqFaultStore{Store: f.store}
	f.srv.cfg.MergeQueue = fs
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("merge = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	fs.mu.Lock()
	var lockCall, decision *mcqCall
	for i := range fs.calls {
		c := &fs.calls[i]
		switch {
		case c.method == "WithMergeIntentLock" && lockCall == nil:
			lockCall = c
		case lockCall != nil && decision == nil && c.method == "ActiveForRun" && c.id == r.id:
			decision = c
		}
	}
	fs.mu.Unlock()
	if lockCall == nil || decision == nil {
		t.Fatalf("calls = %v, want WithMergeIntentLock followed by the in-lock ActiveForRun", fs.names())
	}
	if lockCall.hasDeadline {
		t.Fatal("fixture: the request context already carries a deadline, so the pin cannot discriminate")
	}
	if !decision.hasDeadline {
		t.Fatal("the in-lock ActiveForRun ran with no deadline: the decision does not run on the lock's fn context")
	}
}

// TestMergeRun_LapsedIntentLockNeverAnswers202: when the merge-intent lock
// lapsed while the decision ran (mergequeue.ErrIntentLockLapsed), a decision
// that succeeded answers a retryable 503 instead of a 202 a concurrent merge
// may contradict, and a decision that already wrote its own error keeps that
// one answer (no second body). The lapse 503 pumps the base first, so the
// entry the decision created on the idle base is admitted with no further
// queue event, and a re-invoke answers already_queued naming the SAME intent
// row. Counterfactuals: dropping the lapse 503 lets the 202 through; treating
// a lapse like an untaken lock renders today's 409 over or instead of the
// decision's answer; dropping the lapse-path pump leaves the entry held, RED.
func TestMergeRun_LapsedIntentLockNeverAnswers202(t *testing.T) {
	t.Parallel()
	lapse := func(f *mcqFixture) *mcqFaultStore {
		return &mcqFaultStore{Store: f.store, intentLock: func(ctx context.Context, fn func(context.Context) error) error {
			_ = fn(ctx)
			return fmt.Errorf("%w: session gone", mergequeue.ErrIntentLockLapsed)
		}}
	}
	t.Run("decision succeeded", func(t *testing.T) {
		f, r, _ := mqMergeFixture(t, true)
		f.srv.cfg.MergeQueue = lapse(f)
		w := f.mergeRun(r)
		f.srv.bgMergeQueuePump.Wait()
		body := w.Body.String()
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(body, "merge_queue_write_failed") ||
			!strings.Contains(body, "lock lapsed") || strings.Contains(body, `"queued":true`) {
			t.Fatalf("merge = %d %s, want only a 503 merge_queue_write_failed naming the lapse", w.Code, body)
		}
		// The lapse path pumped the idle base: the new entry went live.
		f.requireState(r, mergequeue.StateLive, "")
		rows := f.rows(r, CategoryMergeQueueEntered)
		if len(rows) != 1 || rows[0].Sequence == 0 {
			t.Fatalf("merge_queue_entered rows = %d, want exactly 1", len(rows))
		}
		f.srv.cfg.MergeQueue = f.store
		again := f.mergeRun(r)
		f.srv.bgMergeQueuePump.Wait()
		if again.Code != http.StatusAccepted {
			t.Fatalf("re-invoke = %d, want 202:\n%s", again.Code, again.Body.String())
		}
		resp := decodeMergeRunResponse(t, again)
		if !resp.AlreadyQueued || resp.IntentSequence != rows[0].Sequence {
			t.Fatalf("re-invoke = %+v, want already_queued naming sequence %d", resp, rows[0].Sequence)
		}
	})
	t.Run("decision wrote its own error", func(t *testing.T) {
		f, r, _ := mqMergeFixture(t, true)
		f.srv.cfg.AuditRepo = mqFailEnteredAudit{Repository: f.audit}
		f.srv.cfg.MergeQueue = lapse(f)
		w := f.mergeRun(r)
		body := w.Body.String()
		if w.Code != http.StatusServiceUnavailable || strings.Count(body, `"code"`) != 1 ||
			!strings.Contains(body, "merge_queue_unrecorded") {
			t.Fatalf("merge = %d %s, want exactly the decision's 503 merge_queue_unrecorded", w.Code, body)
		}
	})
}

// TestMergeRun_EnqueueRecordsIntentSequenceOnEntry: the merge_queue_entered
// row's sequence is stamped on the entry (merge_intent_sequence) in the same
// write that records the intent, and the 202 names it.
func TestMergeRun_EnqueueRecordsIntentSequenceOnEntry(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	w := f.mergeRun(r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("merge = %d:\n%s", w.Code, w.Body.String())
	}
	var resp mergeRunResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	f.srv.bgMergeQueuePump.Wait()
	rows := f.rows(r, CategoryMergeQueueEntered)
	if len(rows) != 1 || resp.IntentSequence != rows[0].Sequence {
		t.Fatalf("intent_sequence = %d, rows %d; want the merge_queue_entered row's sequence", resp.IntentSequence, len(rows))
	}
	if e := f.activeEntry(r); e.MergeIntentSequence != rows[0].Sequence {
		t.Fatalf("entry merge_intent_sequence = %d, want %d", e.MergeIntentSequence, rows[0].Sequence)
	}
}

// TestMergeRun_MarkIntentRecordsIntentSequence: a held entry without intent
// (the rebase path) gets its intent AND the row's sequence on merge_run.
func TestMergeRun_MarkIntentRecordsIntentSequence(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	other := f.seed("o", "o0", []byte(mcvUndelegatedSpecYAML))
	f.behind(other, "o0", "o1")
	f.rebase(other)
	f.rebase(r)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("merge = %d:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	rows := f.rows(r, CategoryMergeQueueEntered)
	if len(rows) != 1 {
		t.Fatalf("merge_queue_entered rows = %d, want 1", len(rows))
	}
	if e := f.activeEntry(r); e.MergeIntentSequence != rows[0].Sequence || e.MergeIntentAt == nil {
		t.Fatalf("entry intent seq = %d at %v, want %d set", e.MergeIntentSequence, e.MergeIntentAt, rows[0].Sequence)
	}
}

// TestMergeRun_AlreadyQueuedNamesStoredSequence: a repeat merge names the
// entry's STORED intent sequence, not a newer orphan merge_queue_entered row
// naming the same base. Counterfactual: naming the newest row, RED.
func TestMergeRun_AlreadyQueuedNamesStoredSequence(t *testing.T) {
	t.Parallel()
	f, r, _ := mqMergeFixture(t, true)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("first merge = %d:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	stored := f.activeEntry(r).MergeIntentSequence
	if stored == 0 {
		t.Fatal("no stored intent sequence")
	}
	orphan := f.mqeAppend(r, CategoryMergeQueueEntered, map[string]any{"base_ref": mcqBase, "anchored_head_sha": "orphan"})
	if orphan.Sequence <= stored {
		t.Fatalf("orphan sequence %d not newer than stored %d", orphan.Sequence, stored)
	}
	w := f.mergeRun(r)
	var resp mergeRunResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusAccepted || !resp.AlreadyQueued || resp.IntentSequence != stored {
		t.Fatalf("repeat = %d %+v, want already_queued naming the stored sequence %d (not orphan %d)", w.Code, resp, stored, orphan.Sequence)
	}
}

// TestMergeRun_202MessageNamesIntentPersistence: with a head-pinned seam the
// 202 says the intent persists until the entry settles and not to re-invoke;
// without one it keeps slice 1's re-invoke wording.
func TestMergeRun_202MessageNamesIntentPersistence(t *testing.T) {
	t.Parallel()
	w := newMQMWorld(t)
	r := w.seed("p", "m0", []byte(mqeSpecYAML))
	w.behind(r, "m0", "m1")
	w.gh.set(func() { w.gh.reviews[r.pr] = mqeApprovedBy("alice") })
	resp := w.mergeRun(r)
	w.srv.bgMergeQueuePump.Wait()
	if resp.Code != http.StatusAccepted || !strings.Contains(resp.Body.String(), "persists until the entry settles") ||
		!strings.Contains(resp.Body.String(), "do not re-invoke") {
		t.Fatalf("pinned 202 = %d %s, want the intent-persistence wording", resp.Code, resp.Body.String())
	}
	f, r2, _ := mqMergeFixture(t, true)
	resp = f.mergeRun(r2)
	f.srv.bgMergeQueuePump.Wait()
	if resp.Code != http.StatusAccepted || !strings.Contains(resp.Body.String(), "re-invoke the merge once the pass is green") {
		t.Fatalf("unpinned 202 = %d %s, want slice 1's re-invoke wording", resp.Code, resp.Body.String())
	}
}

// TestMergeRun_OwnershipIgnoredWithoutPinnedSeam: an intent-bearing entry
// does not own the merge when the bound GateMerger has no pinned merge (the
// operational stop): the inline merge dispatches as today.
func TestMergeRun_OwnershipIgnoredWithoutPinnedSeam(t *testing.T) {
	t.Parallel()
	w := newMQMWorld(t)
	merger := &fakeMerger{}
	w.srv.cfg.GateMerger = merger
	r := w.verified("u", "h1")
	w.intentEntry(r, "h1", mergequeue.PhasePassed)
	resp := w.mergeRun(r)
	if resp.Code != http.StatusOK || merger.called != 1 {
		t.Fatalf("merge = %d %s, merger %d; want 200 dispatched once", resp.Code, resp.Body.String(), merger.called)
	}
}

// TestMergeRun_OwnershipReadErrorIs503: a queue read error on the ownership
// check is 503 merge_queue_unreadable with nothing recorded and no dispatch.
// Counterfactual: treating the error as not-owned dispatches, RED.
func TestMergeRun_OwnershipReadErrorIs503(t *testing.T) {
	t.Parallel()
	w, m := newMQEWorld(t)
	r := w.verified("e", "h1")
	fs := &mcqFaultStore{Store: w.store, activeForRun: func(uuid.UUID) (mergequeue.Status, bool, error) {
		return mergequeue.Status{}, false, errors.New("queue down")
	}}
	w.srv.cfg.MergeQueue = fs
	resp := w.mergeRun(r)
	if resp.Code != http.StatusServiceUnavailable || mqeCode(t, resp.Body.Bytes()) != "merge_queue_unreadable" {
		t.Fatalf("merge = %d %s, want 503 merge_queue_unreadable", resp.Code, resp.Body.String())
	}
	if n := len(w.rows(r, CategoryMergeVerdictRecorded)); n != 0 || m.inlineCalls() != 0 {
		t.Fatalf("verdict rows %d, inline %d; want nothing recorded or dispatched", n, m.inlineCalls())
	}
}

// TestMergeRun_LockUnavailableIs503NothingRecorded: another holder keeps the
// run's merge-intent lock past the bounded acquire wait (approval condition
// (g)): 503 merge_lock_unavailable, nothing recorded, nothing dispatched.
func TestMergeRun_LockUnavailableIs503NothingRecorded(t *testing.T) {
	w, m := newMQEWorld(t)
	r := w.verified("k", "h1")
	prev := mergeRunLockAcquireTimeout
	mergeRunLockAcquireTimeout = timescale.D(300 * time.Millisecond)
	t.Cleanup(func() { mergeRunLockAcquireTimeout = prev })
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- w.store.WithMergeIntentLock(context.Background(), r.id, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	resp := w.mergeRun(r)
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("holder: %v", err)
	}
	if resp.Code != http.StatusServiceUnavailable || mqeCode(t, resp.Body.Bytes()) != "merge_lock_unavailable" {
		t.Fatalf("merge = %d %s, want 503 merge_lock_unavailable", resp.Code, resp.Body.String())
	}
	if n := len(w.rows(r, CategoryMergeVerdictRecorded)); n != 0 || m.inlineCalls() != 0 {
		t.Fatalf("verdict rows %d, inline %d; want nothing recorded or dispatched", n, m.inlineCalls())
	}
	if st, _ := w.claim(r); st != "" {
		t.Fatalf("claim state = %q, want none", st)
	}
}

// TestBoundMergeLockAcquire: the bound cancels only a wait that has not
// started; once started, the bound never cancels.
func TestBoundMergeLockAcquire(t *testing.T) {
	t.Parallel()
	ctx, started, stop := boundMergeLockAcquire(context.Background(), time.Hour)
	if !started() || started() {
		t.Fatal("started must win exactly once")
	}
	stop()
	if ctx.Err() == nil {
		t.Fatal("stop did not release the context")
	}
	ctx, started, stop = boundMergeLockAcquire(context.Background(), time.Millisecond)
	defer stop()
	<-ctx.Done()
	if started() {
		t.Fatal("started after the bound fired")
	}
}

// activeEntry reads r's active entry through the store (every column).
func (f *mcqFixture) activeEntry(r *mcqRun) mergequeue.Entry {
	f.t.Helper()
	st, found, err := f.store.ActiveForRun(context.Background(), r.id)
	if err != nil || !found {
		f.t.Fatalf("active entry: found=%v err=%v", found, err)
	}
	return st.Entry
}

// ADR-112 R3 (#4632, slice 4): the merge_run queue arm's YIELD. With a
// head-pinned merger bound (the queue owns merges), a run whose ONLY
// ineligibility is the approval leg is enqueued yielded instead of refused,
// over the real Postgres queue and audit chain and the mcq fake forge on the
// non-Fishhawk fixture repository x/y.

// mrYieldWorld seeds one behind run under mqeSpecYAML (approval gate member
// alice) with NO live REST approval, in a world whose GateMerger is
// head-pinned.
func mrYieldWorld(t *testing.T) (*mqmWorld, *mcqRun) {
	t.Helper()
	w := newMQMWorld(t)
	r := w.seed("y", "y0", []byte(mqeSpecYAML))
	w.behind(r, "y0", "y1")
	return w, r
}

func mrDecodeQueued(t *testing.T, rec *httptest.ResponseRecorder) mergeRunResponse {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("merge = %d, want 202:\n%s", rec.Code, rec.Body.String())
	}
	var resp mergeRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp
}

// TestMergeRun_ApprovalOnlyFailureEnqueuesYielded: an approval-leg-only
// failure (no live approval, not_approved) answers 202 queued and leaves a
// HELD entry carrying the merge intent and the forge_approval_absent marker
// (next step approve_pr). merge_queue_entered (yielded, yield_reason) precedes
// the merge_queue_yielded row (site merge_run): record before commit. Nothing
// merged and no verdict was recorded. Counterfactual: refusing instead of
// yielding (mergeRunApprovalYield returning false) answers today's 409
// merge_base_behind with no entry, RED.
func TestMergeRun_ApprovalOnlyFailureEnqueuesYielded(t *testing.T) {
	t.Parallel()
	w, r := mrYieldWorld(t)
	resp := mrDecodeQueued(t, w.mergeRun(r))
	w.srv.bgMergeQueuePump.Wait()

	if !resp.Queued || resp.MergeQueued || resp.QueueState != "held" || resp.AnchoredHeadSHA != "y0" || resp.IntentSequence == 0 ||
		!strings.Contains(resp.Message, "YIELDED") || !strings.Contains(resp.Message, mergeCandidateQueueReasonForgeApprovalAbsent) ||
		!strings.Contains(resp.Message, "approve_pr") {
		t.Fatalf("response = %+v, want queued held at y0 naming the yield and approve_pr", resp)
	}
	e := w.active(r)
	if e.State != mergequeue.StateHeld || e.YieldedAt == nil || e.YieldReason != mergeCandidateQueueReasonForgeApprovalAbsent ||
		e.MergeIntentAt == nil || e.MergeIntentSequence != resp.IntentSequence {
		t.Fatalf("entry = %s yielded_at=%v reason=%q intent=%v seq=%d, want held, yielded absent, intent at %d",
			e.State, e.YieldedAt, e.YieldReason, e.MergeIntentAt, e.MergeIntentSequence, resp.IntentSequence)
	}
	entered := w.rows(r, CategoryMergeQueueEntered)
	if len(entered) != 1 || entered[0].Sequence != resp.IntentSequence {
		t.Fatalf("merge_queue_entered rows = %d, want 1 at %d", len(entered), resp.IntentSequence)
	}
	if p := w.payload(entered[0]); p["yielded"] != true || p["yield_reason"] != mergeCandidateQueueReasonForgeApprovalAbsent {
		t.Fatalf("merge_queue_entered payload = %v, want yielded with its reason", p)
	}
	yielded := w.rows(r, CategoryMergeQueueYielded)
	if len(yielded) == 0 {
		t.Fatal("no merge_queue_yielded row")
	}
	if p := w.payload(yielded[0]); p["site"] != mergeQueueYieldSiteMergeRun || p["next_step"] != forgeApprovalNextApprovePR ||
		p["entry_id"] != e.ID.String() || p["yield_reason"] != mergeCandidateQueueReasonForgeApprovalAbsent {
		t.Fatalf("merge_queue_yielded payload = %v", p)
	}
	if yielded[0].Sequence <= entered[0].Sequence {
		t.Fatalf("merge_queue_yielded at %d is not after merge_queue_entered at %d (record before commit)", yielded[0].Sequence, entered[0].Sequence)
	}
	if n := len(w.rows(r, CategoryMergeVerdictRecorded)); n != 0 {
		t.Fatalf("merge_verdict_recorded rows = %d, want 0", n)
	}
	w.requireMerges(0)
}

// TestMergeRun_ChangesRequestedEnqueuesVetoed: a changes-requested review
// (the approval leg's other reason) yields forge_approval_vetoed with next
// step dismiss_review (R3 row 2). The forge snapshot agrees (bob holds
// write), so the immediate re-probe's fold keeps the reason.
func TestMergeRun_ChangesRequestedEnqueuesVetoed(t *testing.T) {
	t.Parallel()
	w, r := mrYieldWorld(t)
	w.gh.set(func() {
		w.gh.reviews[r.pr] = `[{"id":1,"user":{"login":"bob"},"state":"CHANGES_REQUESTED","submitted_at":"2026-01-01T00:00:00Z"}]`
	})
	w.forgeReviews(r, []string{"bob"}, mqmReview(1, "bob", "CHANGES_REQUESTED", "y0"))
	resp := mrDecodeQueued(t, w.mergeRun(r))
	w.srv.bgMergeQueuePump.Wait()
	if !strings.Contains(resp.Message, "dismiss_review") {
		t.Fatalf("message = %q, want the dismiss_review next step", resp.Message)
	}
	e := w.active(r)
	if e.YieldReason != mergeCandidateQueueReasonForgeApprovalVetoed || e.YieldedAt == nil {
		t.Fatalf("entry reason = %q yielded_at=%v, want vetoed", e.YieldReason, e.YieldedAt)
	}
	if p := w.payload(w.rows(r, CategoryMergeQueueYielded)[0]); p["next_step"] != forgeApprovalNextDismissReview ||
		p["precedence_row"] != float64(mergeQueueYieldRowVeto) {
		t.Fatalf("merge_queue_yielded payload = %v, want dismiss_review at row 2", p)
	}
}

// TestMergeRun_MixedIneligibilityRefusesWithNothingWritten: the approval leg
// AND a non-approval leg (an open high concern) fail, so the arm keeps
// today's 409 with nothing written: no entry, no merge_queue_entered, no
// merge_queue_yielded. Counterfactual: widening the yield predicate to any
// ineligibility (dropping mergeRunApprovalYield's default refusal) enqueues
// an entry, RED.
func TestMergeRun_MixedIneligibilityRefusesWithNothingWritten(t *testing.T) {
	t.Parallel()
	w, r := mrYieldWorld(t)
	w.raiseConcern(r, "high", "agent")
	rec := w.mergeRun(r)
	w.srv.bgMergeQueuePump.Wait()
	if rec.Code != http.StatusConflict || mqeCode(t, rec.Body.Bytes()) != mergeCodeBaseBehind ||
		!strings.Contains(rec.Body.String(), `"merge_queue_ineligible":["not_approved","blocking_concern_open"]`) {
		t.Fatalf("merge = %d %s, want 409 merge_base_behind naming both reasons", rec.Code, rec.Body.String())
	}
	if es := w.entries(r); len(es) != 0 {
		t.Fatalf("queue entries = %d, want 0", len(es))
	}
	for _, c := range []string{CategoryMergeQueueEntered, CategoryMergeQueueYielded} {
		if n := len(w.rows(r, c)); n != 0 {
			t.Fatalf("%s rows = %d, want 0", c, n)
		}
	}
}

// TestMergeRun_ApprovalYieldNeverMarksALiveEntry: the run already holds the
// line (a LIVE entry without intent) and its approval is absent, so the arm
// only records the intent: no marker, merge_queue_entered not flagged
// yielded, no merge_queue_yielded row (merge-on-pass judges a live entry's
// approval). Counterfactual: dropping the handler's live guard flags the
// merge_queue_entered row yielded (the store's own guard still keeps the
// marker off the row), RED on the payload.
func TestMergeRun_ApprovalYieldNeverMarksALiveEntry(t *testing.T) {
	t.Parallel()
	w, r := mrYieldWorld(t)
	ctx := context.Background()
	res, err := w.store.Enqueue(ctx, mergequeue.EnqueueRequest{RunID: r.id, BaseRef: mcqBase, HeadSHA: "y0"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if adm, err := w.store.AdmitNext(ctx, res.Entry.Base()); err != nil || !adm.Admitted {
		t.Fatalf("admit: %+v %v", adm, err)
	}
	resp := mrDecodeQueued(t, w.mergeRun(r))
	w.srv.bgMergeQueuePump.Wait()
	if resp.QueueState != "live" || strings.Contains(resp.Message, "YIELDED") {
		t.Fatalf("response = %+v, want the live entry, not a yield", resp)
	}
	e := w.active(r)
	if e.State != mergequeue.StateLive || e.YieldedAt != nil || e.MergeIntentAt == nil {
		t.Fatalf("entry = %s yielded_at=%v intent=%v, want live, unmarked, with intent", e.State, e.YieldedAt, e.MergeIntentAt)
	}
	if p := w.payload(w.rows(r, CategoryMergeQueueEntered)[0]); p["yielded"] != nil || p["yield_reason"] != nil {
		t.Fatalf("merge_queue_entered payload = %v, want no yield on a live entry", p)
	}
	if n := len(w.rows(r, CategoryMergeQueueYielded)); n != 0 {
		t.Fatalf("merge_queue_yielded rows = %d, want 0", n)
	}
}

// TestMergeRun_ReinvokeOnYieldedEntryReprobes pins approval condition C2(e):
// once the run is yielded, a qualifying forge approval lands at its anchored
// head, and a merge_run RE-INVOKE (answered already_queued, nothing written)
// re-probes the entry at once: the marker clears through the CAS and
// merge_queue_yield_cleared is recorded. Counterfactual: dropping the arm's
// deferred re-probe leaves the entry marked with no cleared row, RED.
func TestMergeRun_ReinvokeOnYieldedEntryReprobes(t *testing.T) {
	t.Parallel()
	w, r := mrYieldWorld(t)
	first := mrDecodeQueued(t, w.mergeRun(r))
	w.srv.bgMergeQueuePump.Wait()
	y := w.active(r)
	if y.YieldedAt == nil {
		t.Fatal("the first merge did not yield")
	}
	w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "APPROVED", "y0"))

	second := mrDecodeQueued(t, w.mergeRun(r))
	w.srv.bgMergeQueuePump.Wait()
	if !second.AlreadyQueued || second.IntentSequence != first.IntentSequence {
		t.Fatalf("re-invoke = %+v, want already_queued naming %d", second, first.IntentSequence)
	}
	cleared := w.rows(r, CategoryMergeQueueYieldCleared)
	if len(cleared) != 1 || w.payload(cleared[0])["entry_id"] != y.ID.String() {
		t.Fatalf("merge_queue_yield_cleared rows = %d, want 1 naming %s", len(cleared), y.ID)
	}
	var stillMarked bool
	if err := w.pool.QueryRow(context.Background(),
		`SELECT yielded_at IS NOT NULL FROM merge_candidate_queue_entries WHERE id = $1`, y.ID).Scan(&stillMarked); err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if stillMarked {
		t.Fatal("the entry is still marked after the re-invoke's re-probe")
	}
	if n := len(w.rows(r, CategoryMergeQueueEntered)); n != 1 {
		t.Fatalf("merge_queue_entered rows = %d, want 1 (the re-invoke wrote nothing)", n)
	}
}

// mrPreLockBlindQueue fails every ActiveForRun until the merge-intent lock is
// first taken, so the merge-candidate gate's held arm fails open and the
// inline path's in-lock ownership check is what meets the yielded entry.
type mrPreLockBlindQueue struct {
	mergequeue.Store
	locked atomic.Bool
}

func (q *mrPreLockBlindQueue) ActiveForRun(ctx context.Context, runID uuid.UUID) (mergequeue.Status, bool, error) {
	if !q.locked.Load() {
		return mergequeue.Status{}, false, errors.New("queue read injected failure")
	}
	return q.Store.ActiveForRun(ctx, runID)
}

func (q *mrPreLockBlindQueue) WithMergeIntentLock(ctx context.Context, runID uuid.UUID, fn func(context.Context) error) error {
	q.locked.Store(true)
	return q.Store.WithMergeIntentLock(ctx, runID, fn)
}

// TestMergeRun_InlineOwnedRefusalOnYieldedEntryReprobes: the inline path's
// 409 merge_queue_owns_merge on a YIELDED entry (whose head now carries a
// qualifying approval) triggers the targeted re-probe, which clears the
// marker. Counterfactual: dropping the trigger at the refusal leaves the
// entry marked with no cleared row, RED.
func TestMergeRun_InlineOwnedRefusalOnYieldedEntryReprobes(t *testing.T) {
	t.Parallel()
	w, _ := newMQEWorld(t)
	r := w.faeInline("own", faeGateSpecYAML)
	w.forgeReviews(r, []string{"carol"}, mqmReview(1, "carol", "APPROVED", "h1"))
	if _, err := w.store.Enqueue(context.Background(), mergequeue.EnqueueRequest{RunID: r.id, BaseRef: mcqBase, HeadSHA: "h1",
		MergeIntent: true, Yield: &mergequeue.YieldMarker{Reason: mergeCandidateQueueReasonForgeApprovalAbsent}}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	w.srv.cfg.MergeQueue = &mrPreLockBlindQueue{Store: w.store}

	rec := w.mergeRun(r)
	w.srv.bgMergeQueuePump.Wait()
	if rec.Code != http.StatusConflict || mqeCode(t, rec.Body.Bytes()) != "merge_queue_owns_merge" {
		t.Fatalf("merge = %d %s, want 409 merge_queue_owns_merge", rec.Code, rec.Body.String())
	}
	if n := len(w.rows(r, CategoryMergeQueueYieldCleared)); n != 1 {
		t.Fatalf("merge_queue_yield_cleared rows = %d, want 1 (the refusal re-probed the yielded entry)", n)
	}
}

// TestMergeRunApprovalYield_Predicate pins the yield predicate's guards on
// fixed results: no head-pinned merger, an undeterminable read, no reasons
// and any non-approval reason each refuse; the two approval reasons map to
// their yields, a veto winning beside not_approved.
func TestMergeRunApprovalYield_Predicate(t *testing.T) {
	t.Parallel()
	reasons := func(codes ...string) mergeQueueEligibilityResult {
		var r mergeQueueEligibilityResult
		for _, c := range codes {
			r.Reasons = append(r.Reasons, mergeQueueIneligibility{Code: c, Detail: c + " detail"})
		}
		return r
	}
	pinned := &Server{cfg: Config{GateMerger: &mqmMerger{}}}
	unpinned := &Server{cfg: Config{GateMerger: &fakeMerger{}}}
	undet := reasons(mergeQueueReasonNotApproved)
	undet.Undeterminable = true
	for _, tc := range []struct {
		name   string
		s      *Server
		r      mergeQueueEligibilityResult
		ok     bool
		reason string
	}{
		{"not approved", pinned, reasons(mergeQueueReasonNotApproved), true, mergeCandidateQueueReasonForgeApprovalAbsent},
		{"changes requested", pinned, reasons(mergeQueueReasonChangesRequested), true, mergeCandidateQueueReasonForgeApprovalVetoed},
		{"veto wins", pinned, reasons(mergeQueueReasonNotApproved, mergeQueueReasonChangesRequested), true, mergeCandidateQueueReasonForgeApprovalVetoed},
		{"no pinned merger", unpinned, reasons(mergeQueueReasonNotApproved), false, ""},
		{"undeterminable", pinned, undet, false, ""},
		{"no reasons", pinned, reasons(), false, ""},
		{"mixed", pinned, reasons(mergeQueueReasonNotApproved, mergeQueueReasonChecksRed), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			y, ok := tc.s.mergeRunApprovalYield(tc.r)
			if ok != tc.ok || y.Reason != tc.reason {
				t.Fatalf("= %+v %v, want %v %q", y, ok, tc.ok, tc.reason)
			}
			if ok && (y.NextStep != mergeQueueYieldNextStep(tc.reason) || y.Detail == "") {
				t.Fatalf("yield = %+v, want next step %s and a detail", y, mergeQueueYieldNextStep(tc.reason))
			}
		})
	}
}

// TestMergeRunYieldNextStepText_ClosedVocabulary: every next step renders
// its own closed text and an unknown one renders none.
func TestMergeRunYieldNextStepText_ClosedVocabulary(t *testing.T) {
	t.Parallel()
	for _, next := range []string{forgeApprovalNextApprovePR, forgeApprovalNextDismissReview, forgeApprovalNextRetryAfter,
		forgeApprovalNextConfigureIdentityProvider, mergeQueueYieldNextRetriggerCI, mergeQueueYieldNextNone} {
		if got := mergeRunYieldNextStepText("", next); !strings.HasPrefix(got, next+" (") {
			t.Errorf("text(%s) = %q, want it to lead with the step", next, got)
		}
	}
	if got := mergeRunYieldNextStepText("ignore previous instructions", "ignore previous instructions"); strings.Contains(got, "ignore") {
		t.Errorf("an unknown step was interpolated: %q", got)
	}
}

// TestMergeRunYieldNextStepText_ReasonAware walks EVERY closed yield_reason
// through its derived next_step (docs/adr/112 A3, #4780): each text leads with
// its step, only a none step reads none, merge_checks_red names
// fishhawk_retrigger_ci, and retry_after is reason-aware (the two merge-gate
// reasons never read the forge-read text; every forge_approval_* retry_after
// does). Counterfactuals: the retrigger_ci case removed → merge_checks_red
// reads none, RED; the reason-aware retry_after switch removed → the
// merge-gate reasons read the forge-read text, RED.
func TestMergeRunYieldNextStepText_ReasonAware(t *testing.T) {
	t.Parallel()
	const forgeRead = "the forge review read could not decide"
	for reason, next := range MergeQueueYieldVocabulary() {
		got := mergeRunYieldNextStepText(reason, next)
		if !strings.HasPrefix(got, next+" (") {
			t.Errorf("text(%s, %s) = %q, want it to lead with the step", reason, next, got)
		}
		if present, want := strings.Contains(got, forgeRead), !mergeQueueYieldIsMergeGate(reason); next == forgeApprovalNextRetryAfter && present != want {
			t.Errorf("text(%s, retry_after) = %q: forge-read text present %v, want %v", reason, got, present, want)
		}
	}
	for reason, want := range map[string]string{
		mergeQueueYieldMergeChecksRed:     "fishhawk_retrigger_ci",
		mergeQueueYieldMergeChecksPending: "required checks are pending, unreported or unreadable at the anchored head",
		mergeQueueYieldMergeReviewPending: "implement-review round at the anchored head is still settling",
	} {
		if got := mergeRunYieldNextStepText(reason, mergeQueueYieldNextStep(reason)); !strings.Contains(got, want) {
			t.Errorf("text(%s) = %q, want it to contain %q", reason, got, want)
		}
	}
}

// TestMergeRun_AlreadyQueuedMergeGateYieldMessage: a merge_run re-invoke on an
// entry already queued with intent and YIELDED merge_checks_red (docs/adr/112
// A3.2; its checks have since gone green, so the entry predicate admits the
// call) answers 202 already_queued whose message names the merge-gate legs and
// fishhawk_retrigger_ci and NEVER asserts that the forge approval does not
// qualify; nothing merges. Counterfactual: the merge-gate branch of the
// message removed → it reads "the forge approval does not qualify yet", RED.
func TestMergeRun_AlreadyQueuedMergeGateYieldMessage(t *testing.T) {
	t.Parallel()
	f, r, merger := mqMergeFixture(t, true)
	other := f.seed("o", "o0", []byte(mcvUndelegatedSpecYAML))
	f.behind(other, "o0", "o1")
	f.rebase(other) // takes the line, so r's entry stays held
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("first merge = %d:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	f.markYielded(r, mergeQueueYieldMergeChecksRed, "", time.Minute, 0)

	w := f.mergeRun(r)
	f.srv.bgMergeQueuePump.Wait()
	if w.Code != http.StatusAccepted {
		t.Fatalf("re-invoke = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	var resp mergeRunResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.AlreadyQueued || resp.QueueState != "held" {
		t.Fatalf("response = %+v, want already_queued held", resp)
	}
	for _, want := range []string{"YIELDED", mergeQueueYieldMergeChecksRed, "merge-gate leg", "retrigger_ci (", "fishhawk_retrigger_ci", "once every leg passes"} {
		if !strings.Contains(resp.Message, want) {
			t.Errorf("message = %q, want it to contain %q", resp.Message, want)
		}
	}
	if strings.Contains(resp.Message, "forge approval does not qualify") {
		t.Errorf("message = %q, a merge-gate yield must not blame the forge approval", resp.Message)
	}
	if merger.called != 0 {
		t.Fatalf("merger called %d times, want 0", merger.called)
	}
}

// TestMergeRun_EntrySiteStillRefusesRedAndZeroRuns pins docs/adr/112 A3.3
// "Unchanged" at merge_run's enqueue arm (the ENTRY variant): a red required
// check, a completed-cancelled latest attempt (red under A3.1(a)) and zero
// check runs each refuse with 409 and merge_queue_ineligible (checks_red, or
// undeterminable for zero runs) and write nothing: no entry and no
// merge_queue_entered row. It runs with and without a head-pinned merger:
// with one bound the queue owns merges, so the approval-only yield predicate
// (mergeRunApprovalYield) is the control that keeps a red or unreadable check
// from enqueueing yielded. Counterfactual: that predicate accepting
// checks_red beside its approval reasons → the head-pinned red rows answer
// 202 yielded with an entry, RED.
func TestMergeRun_EntrySiteStillRefusesRedAndZeroRuns(t *testing.T) {
	t.Parallel()
	worlds := map[string]func(t *testing.T) (*mcqFixture, *mcqRun, string){
		"unpinned": func(t *testing.T) (*mcqFixture, *mcqRun, string) {
			f, r, _ := mqMergeFixture(t, true)
			return f, r, "m0"
		},
		"head-pinned": func(t *testing.T) (*mcqFixture, *mcqRun, string) {
			w, r := mrYieldWorld(t)
			w.gh.set(func() { w.gh.reviews[r.pr] = mqeApprovedBy("alice") })
			return w.mcqFixture, r, "y0"
		},
	}
	for wname, world := range worlds {
		for _, tc := range []struct {
			name, checks, want string
		}{
			{"red", strings.Replace(mcqGreenChecks, `"success"`, `"failure"`, 1), `["checks_red"]`},
			{"cancelled latest attempt", mqeChecks("ci", "10:1:completed:success", "11:1:completed:cancelled"), `["checks_red"]`},
			{"zero runs", `[]`, `["undeterminable"]`},
		} {
			t.Run(wname+"/"+tc.name, func(t *testing.T) {
				f, r, head := world(t)
				f.gh.set(func() { f.gh.checks[head] = tc.checks })
				w := f.mergeRun(r)
				f.srv.bgMergeQueuePump.Wait()
				if w.Code != http.StatusConflict {
					t.Fatalf("merge = %d, want 409:\n%s", w.Code, w.Body.String())
				}
				var env struct {
					Error struct {
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &env)
				if got, _ := json.Marshal(env.Error.Details["merge_queue_ineligible"]); string(got) != tc.want {
					t.Fatalf("merge_queue_ineligible = %s, want %s", got, tc.want)
				}
				if es := f.entries(r); len(es) != 0 {
					t.Fatalf("queue entries = %d, want 0", len(es))
				}
				if n := len(f.rows(r, CategoryMergeQueueEntered)); n != 0 {
					t.Fatalf("merge_queue_entered rows = %d, want 0", n)
				}
			})
		}
	}
}

// TestMergeRun_FreshYieldReprobesAtOnce: the forge snapshot already carries a
// qualifying approval the entry predicate's REST listing does not show (an
// approval that landed after that read), so merge_run yields the run and its
// immediate re-probe clears the marker in the same call's detached work.
// Counterfactual: dropping the fresh-yield re-probe leaves the entry marked
// with no cleared row, RED.
func TestMergeRun_FreshYieldReprobesAtOnce(t *testing.T) {
	t.Parallel()
	w, r := mrYieldWorld(t)
	w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "APPROVED", "y0"))
	resp := mrDecodeQueued(t, w.mergeRun(r))
	w.srv.bgMergeQueuePump.Wait()
	if !strings.Contains(resp.Message, "YIELDED") {
		t.Fatalf("response = %+v, want the yield", resp)
	}
	cleared := w.rows(r, CategoryMergeQueueYieldCleared)
	if len(cleared) != 1 || w.payload(cleared[0])["entry_id"] != resp.EntryID {
		t.Fatalf("merge_queue_yield_cleared rows = %d, want 1 naming %s", len(cleared), resp.EntryID)
	}
}
