package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/opsmonitor"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// forceOrchestratorStageState directly sets a seeded stage's state under the
// fake repo's lock, bypassing transition validation — the #1936 concurrency
// tests use it to simulate an admission walk settling a stage to 'succeeded'
// (an otherwise-invalid direct transition) without threading a full walk.
func forceOrchestratorStageState(rr *orchestratorRepo, id uuid.UUID, st run.StageState) {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	rr.stagesByID[id].State = st
}

// hostDispatchServer wires a server with the shared orchestratorRepo fake (which
// implements the StageCASTransitioner capability, so the endpoint's production
// CAS path is exercised) and seeds a run with a single stage in the given state.
func hostDispatchServer(t *testing.T, stageState run.StageState) (*Server, *orchestratorRepo, uuid.UUID, uuid.UUID) {
	t.Helper()
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, stageState)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr})
	return s, rr, runRow.ID, stage.ID
}

// lockRunRunnerKind locks the seeded run to kind on the fake's LIVE map-held
// row, under its lock, BEFORE the request. It must not go through rr.GetRun:
// GetRun returns a copy (#4033, mirroring the postgres repo's fresh row per
// read), so a mutation through the returned pointer never reaches the row the
// handler reads and the test would silently run un-locked.
func lockRunRunnerKind(rr *orchestratorRepo, runID uuid.UUID, kind string) {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	row := rr.runs[runID]
	row.RunnerKind = kind
	row.RunnerKindResolved = true
}

func (r *orchestratorRepo) ResolveRunnerKind(_ context.Context, id uuid.UUID, observed string) (run.RunnerKindResolution, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return resolveTestRunnerKind(r.runs[id], observed)
}

func (r *mcvRepo) ResolveRunnerKind(_ context.Context, id uuid.UUID, observed string) (run.RunnerKindResolution, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return resolveTestRunnerKind(r.runs[id], observed)
}

func resolveTestRunnerKind(row *run.Run, observed string) (run.RunnerKindResolution, error) {
	if row == nil {
		return run.RunnerKindResolution{}, run.ErrNotFound
	}
	prior := row.RunnerKind
	if row.RunnerKindResolved {
		return run.RunnerKindResolution{Locked: prior, Prior: prior, Observed: observed, Mismatch: prior != observed}, nil
	}
	row.RunnerKind, row.RunnerKindResolved = observed, true
	return run.RunnerKindResolution{Locked: observed, Prior: prior, Observed: observed, Changed: prior != observed}, nil
}

// resolveHostKindRepo can fail once after the grant commits, or simulate a
// hosted trace winning the runner-kind lock after the marker's pre-read.
type resolveHostKindRepo struct {
	*orchestratorRepo
	resolveErr error
	hostedWins bool
}

func (r *resolveHostKindRepo) ResolveRunnerKind(ctx context.Context, id uuid.UUID, observed string) (run.RunnerKindResolution, error) {
	if r.resolveErr != nil {
		return run.RunnerKindResolution{}, r.resolveErr
	}
	if r.hostedWins {
		lockRunRunnerKind(r.orchestratorRepo, id, run.RunnerKindGitHubActions)
	}
	return r.orchestratorRepo.ResolveRunnerKind(ctx, id, observed)
}

// Read the stored attempt even on an HTTP error. Routing confirmation
// follows the stage write, and a later confirmation must keep its stamp.
func checkHostDispatchAttempt(t *testing.T, rr *orchestratorRepo, runID, stageID uuid.UUID, kind string) time.Time {
	t.Helper()
	row, err := rr.GetRun(t.Context(), runID)
	if err != nil || row.RunnerKindResolved != (kind != "") || row.RunnerKind != kind {
		t.Fatalf("want runner kind %q resolved=%t, got %+v, %v", kind, kind != "", row, err)
	}
	st, err := rr.GetStage(t.Context(), stageID)
	if err != nil || st.RunID != runID || st.State != run.StageStateDispatched || st.DispatchedAt == nil || st.DispatchedAt.IsZero() {
		t.Fatalf("want committed dispatch for %s, got %+v, %v", stageID, st, err)
	}
	return *st.DispatchedAt
}

func TestHostDispatch_RunnerKindConfirmation(t *testing.T) {
	t.Run("repository cannot confirm routing", func(t *testing.T) {
		s, rr, runID, stageID := hostDispatchServer(t, run.StageStatePending)
		s.cfg.RunRepo = struct{ run.Repository }{rr}
		w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "host_dispatch_unconfigured") {
			t.Fatalf("unavailable confirmation = %d: %s", w.Code, w.Body)
		}
		checkHostDispatchAttempt(t, rr, runID, stageID, "")
	})
	t.Run("replay after confirmation error", func(t *testing.T) {
		s, rr, runID, stageID := hostDispatchServer(t, run.StageStatePending)
		repo := &resolveHostKindRepo{orchestratorRepo: rr, resolveErr: errors.New("write failed")}
		s.cfg.RunRepo = repo
		first := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
		if first.Code != http.StatusInternalServerError || !strings.Contains(first.Body.String(), "internal_error") {
			t.Fatalf("failed confirmation = %d: %s", first.Code, first.Body)
		}
		stamp := checkHostDispatchAttempt(t, rr, runID, stageID, "")
		repo.resolveErr = nil
		replay := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
		if replay.Code != http.StatusOK || decodeHostDispatch(t, replay).Transitioned {
			t.Fatalf("replay = %d: %s", replay.Code, replay.Body)
		}
		if got := checkHostDispatchAttempt(t, rr, runID, stageID, run.RunnerKindLocal); !got.Equal(stamp) {
			t.Fatalf("confirmation replaced dispatched_at %v with %v", stamp, got)
		}
	})
	t.Run("hosted trace wins before confirmation", func(t *testing.T) {
		s, rr, runID, stageID := hostDispatchServer(t, run.StageStatePending)
		s.cfg.RunRepo = &resolveHostKindRepo{orchestratorRepo: rr, hostedWins: true}
		w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
			t.Fatalf("concurrent hosted confirmation = %d: %s", w.Code, w.Body)
		}
		checkHostDispatchAttempt(t, rr, runID, stageID, run.RunnerKindGitHubActions)
	})
	t.Run("stopped replay skips confirmation", func(t *testing.T) {
		f := newAllStopMarkerFixture(t)
		st := f.implStage(run.StageStateDispatched)
		engageAllStopForTest(t, f.fake, nil, "x/y", allStopTestOwner, allStopTestReason)
		w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
		if resp := decodeHostDispatch(t, w); w.Code != http.StatusOK || resp.Transitioned || resp.AllStop == nil {
			t.Fatalf("stopped replay = %d: %s", w.Code, w.Body)
		}
		checkHostDispatchAttempt(t, f.rr, st.RunID, st.ID, "")
	})
}

// resolvedKindObservingRepo records the RunnerKind / RunnerKindResolved the
// handler's GetRun actually READ, so a test can assert its lock reached the
// handler rather than inferring it from an outcome an un-locked run would share
// (a locked-local run and an un-resolved run both answer 200).
type resolvedKindObservingRepo struct {
	*orchestratorRepo
	mu       sync.Mutex
	resolved []bool
	kinds    []string
}

func (r *resolvedKindObservingRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	row, err := r.orchestratorRepo.GetRun(ctx, id)
	if err == nil {
		r.mu.Lock()
		r.resolved = append(r.resolved, row.RunnerKindResolved)
		r.kinds = append(r.kinds, row.RunnerKind)
		r.mu.Unlock()
	}
	return row, err
}

// withHostDispatchOperator injects an operator token identity carrying
// write:runs — the scope the host-dispatch endpoint requires.
func withHostDispatchOperator(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"write:runs"},
	}))
}

func postHostDispatch(t *testing.T, s *Server, runID, stageID uuid.UUID,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	return postHostDispatchBody(t, s, runID, stageID, "", withID)
}

// postHostDispatchBody is postHostDispatch with a marker body; "" sends none.
func postHostDispatchBody(t *testing.T, s *Server, runID, stageID uuid.UUID, body string,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+runID.String()+"/stages/"+stageID.String()+"/host-dispatch", rd)
	req.SetPathValue("run_id", runID.String())
	req.SetPathValue("stage_id", stageID.String())
	w := httptest.NewRecorder()
	s.handleHostDispatchStage(w, withID(req))
	return w
}

func decodeHostDispatch(t *testing.T, w *httptest.ResponseRecorder) hostDispatchResponse {
	t.Helper()
	var resp hostDispatchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v (body %s)", err, w.Body.String())
	}
	return resp
}

// TestHostDispatchRouteRegistered guards the route table: POST
// /v0/runs/{run_id}/stages/{stage_id}/host-dispatch (#1912) must reach
// handleHostDispatchStage through the mux. The anonymous request reaches the
// handler's auth ladder and returns 401 — an UNregistered route would instead
// 404 with a default not-found body, so a 401 here proves the route is wired in
// handlers.go (the auth ladder runs BEFORE the nil-dependency guard, matching
// the #1915 TestReviveRouteRegistered convention). This is the ONLY test that
// exercises the host-dispatch registration through the ServeMux; every other
// host_dispatch_test.go case calls s.handleHostDispatchStage directly.
func TestHostDispatchRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+"00000000-0000-0000-0000-000000000000"+"/stages/"+"00000000-0000-0000-0000-000000000000"+"/host-dispatch", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (route reaches handler auth ladder)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required (handleHostDispatchStage reached)", rec.Body.String())
	}
}

// Happy path (a): a parked awaiting_host_dispatch stage flips to dispatched and
// returns {transitioned:true}. This is the spawn marker's core job.
func TestHostDispatch_AwaitingHostDispatch_MarksDispatched(t *testing.T) {
	s, rr, runID, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if !resp.Transitioned {
		t.Error("transitioned = false, want true")
	}
	if resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("stage_state = %q, want dispatched", resp.StageState)
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted state = %q, want dispatched", cur.State)
	}
}

// hostDispatchAcceptanceServer wires the shared orchestratorRepo fake PLUS an
// auditFake and seeds an ACCEPTANCE-typed stage in the given state — the
// scaffolding for the E64.53 / #3174 spawn-anchor cases. seedStage mints a
// plan-typed stage, so the type is set here (the fake stores pointers, so the
// handler's GetStage observes it).
func hostDispatchAcceptanceServer(t *testing.T, stageState run.StageState, stageType run.StageType) (*Server, *orchestratorRepo, *auditFake, uuid.UUID, uuid.UUID) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditFake()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, stageState)
	stage.Type = stageType
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})
	return s, rr, au, runRow.ID, stage.ID
}

// acceptanceDispatchEntries returns every acceptance_dispatched entry the fake
// recorded for stageID.
func acceptanceDispatchEntries(au *auditFake, stageID uuid.UUID) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, p := range au.appended {
		if p.Category == CategoryAcceptanceDispatched && p.StageID != nil && *p.StageID == stageID {
			out = append(out, p)
		}
	}
	return out
}

// t1 (E64.53 / #3174): marking a LOCAL acceptance stage
// awaiting_host_dispatch -> dispatched appends EXACTLY ONE acceptance_dispatched
// entry scoped to that stage. This is the spawn anchor the acceptance verdict's
// head binding reads; before #3174 the local marker wrote nothing at all, so a
// fix-up re-dispatch left the anchor pinned at the original dispatch.
//
// The payload assertion names EVERY key including the `source` discriminator —
// the marker's payload is compatible-PLUS-DISCRIMINATOR with the orchestrator's,
// not byte-compatible, so a silent drop of `source` must fail here.
//
// Counterfactual (c1/c3 vehicle): deleting the marker's emit drops this to 0.
func TestHostDispatch_AcceptanceStage_AppendsDispatchAnchor(t *testing.T) {
	s, rr, au, runID, stageID := hostDispatchAcceptanceServer(t, run.StageStateAwaitingHostDispatch, run.StageTypeAcceptance)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned {
		t.Fatalf("transitioned = false, want true (the CAS is what the anchor rides on)")
	}
	entries := acceptanceDispatchEntries(au, stageID)
	if len(entries) != 1 {
		t.Fatalf("acceptance_dispatched entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.ActorKind == nil || *e.ActorKind != audit.ActorSystem {
		t.Errorf("actor_kind = %v, want system", e.ActorKind)
	}
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		t.Fatalf("decode anchor payload: %v (%s)", err, e.Payload)
	}
	stage, _ := rr.GetStage(context.Background(), stageID)
	want := map[string]any{
		"stage_id": stageID.String(),
		"sequence": float64(stage.Sequence),
		"executor": string(run.ExecutorAgent),
		"source":   "host_dispatch",
	}
	if !reflect.DeepEqual(payload, want) {
		t.Errorf("anchor payload = %#v, want %#v (compatible-plus-discriminator with the orchestrator's stage_id/sequence/executor, plus source)", payload, want)
	}
}

// t2 / m1 (E64.53 / #3174): a REPEAT marker call against the now-dispatched
// stage takes the idempotent arm — {transitioned:false} — and appends NO second
// anchor. The first append succeeds here. A fix-up re-opens the stage to
// 'pending', which makes the next mark a new admission with its own anchor.
//
// Counterfactual (c4): emitting on the idempotent arm too makes this report 2.
func TestHostDispatch_AcceptanceStage_RepeatMark_NoSecondAnchor(t *testing.T) {
	s, rr, au, runID, stageID := hostDispatchAcceptanceServer(t, run.StageStateAwaitingHostDispatch, run.StageTypeAcceptance)

	first := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if first.Code != http.StatusOK || !decodeHostDispatch(t, first).Transitioned || len(acceptanceDispatchEntries(au, stageID)) != 1 {
		t.Fatalf("want first admission with one anchor, got %d: %s", first.Code, first.Body)
	}
	stamp := checkHostDispatchAttempt(t, rr, runID, stageID, run.RunnerKindLocal)
	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("repeat mark status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); resp.Transitioned {
		t.Errorf("repeat mark transitioned = true, want false (idempotent arm)")
	}
	if got := checkHostDispatchAttempt(t, rr, runID, stageID, run.RunnerKindLocal); !got.Equal(stamp) {
		t.Fatalf("repeat mark replaced dispatched_at %v with %v", stamp, got)
	}
	if n := len(acceptanceDispatchEntries(au, stageID)); n != 1 {
		t.Errorf("acceptance_dispatched entries after a repeat mark = %d, want 1 (the idempotent arm writes no second anchor)", n)
	}
}

// t3 / m3 (E64.53 / #3174): marking a NON-acceptance stage appends ZERO
// acceptance_dispatched entries — the anchor is acceptance-scoped, and an
// implement/plan spawn must not fabricate one.
//
// Counterfactual (c3): deleting the stage-type filter makes this non-zero.
func TestHostDispatch_NonAcceptanceStage_AppendsNoAnchor(t *testing.T) {
	s, _, au, runID, stageID := hostDispatchAcceptanceServer(t, run.StageStateAwaitingHostDispatch, run.StageTypeImplement)

	if w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if n := len(acceptanceDispatchEntries(au, stageID)); n != 0 {
		t.Errorf("acceptance_dispatched entries for an implement stage = %d, want 0", n)
	}
}

// t4 / m2 (server half) (E64.53 / #3174): an AuditRepo whose AppendChained
// fails still yields 200 {transitioned:true} and leaves the stage dispatched.
// The anchor is best-effort — the stage is genuinely dispatched, and unwinding
// the CAS here would wedge it. The head-binding consequence of the missing
// anchor (a shipped `passed` recorded `undecidable`) is asserted in
// acceptance_test.go's TestHostDispatchAnchorAppendFailure_ShipClampsUndecidable.
func TestHostDispatch_AcceptanceStage_AnchorAppendFails_StillDispatches(t *testing.T) {
	s, rr, au, runID, stageID := hostDispatchAcceptanceServer(t, run.StageStateAwaitingHostDispatch, run.StageTypeAcceptance)
	au.appendErrCategory = CategoryAcceptanceDispatched

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a failed anchor append never unwinds the CAS):\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted state = %q, want dispatched", cur.State)
	}
	if n := len(acceptanceDispatchEntries(au, stageID)); n != 0 {
		t.Errorf("acceptance_dispatched entries = %d, want 0 (the append was injected to fail)", n)
	}
}

// t5 (E64.53 / #3174): a server with NO AuditRepo still marks an acceptance
// stage dispatched — the anchor emit's nil-repo guard WARN-skips and never
// unwinds the CAS, mirroring the orchestrator's nil-Audit posture. Without the
// guard this would nil-panic inside the handler.
func TestHostDispatch_AcceptanceStage_NilAuditRepo_StillDispatches(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingHostDispatch)
	stage.Type = run.StageTypeAcceptance
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr}) // AuditRepo deliberately nil

	w := postHostDispatch(t, s, runRow.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted state = %q, want dispatched", cur.State)
	}
}

// Happy path (b): the first plan-stage spawn marks a still-pending stage
// dispatched (the local first-stage sits at pending until trace time, #1030).
func TestHostDispatch_Pending_MarksDispatched(t *testing.T) {
	s, _, runID, stageID := hostDispatchServer(t, run.StageStatePending)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
}

// A replay returns false and preserves the stage. It grants no fresh launch.
func TestHostDispatch_AlreadyDispatched_IdempotentNoOp(t *testing.T) {
	s, rr, runID, stageID := hostDispatchServer(t, run.StageStateDispatched)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if resp.Transitioned {
		t.Error("transitioned = true, want false (already dispatched)")
	}
	if resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("stage_state = %q, want dispatched", resp.StageState)
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted state = %q, want dispatched (unchanged)", cur.State)
	}
}

// 409 (a): a running stage, every terminal state, and awaiting_approval each
// return 409 dispatch_not_admissible — a live or settled stage can never be
// re-marked as a fresh spawn.
func TestHostDispatch_NonAdmissibleStates_Conflict(t *testing.T) {
	for _, st := range []run.StageState{
		run.StageStateRunning,
		run.StageStateSucceeded,
		run.StageStateFailed,
		run.StageStateCancelled,
		run.StageStateAwaitingApproval,
	} {
		t.Run(string(st), func(t *testing.T) {
			s, rr, runID, stageID := hostDispatchServer(t, st)

			w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
				t.Errorf("body = %s, want dispatch_not_admissible", w.Body.String())
			}
			// The stage must be left untouched.
			cur, _ := rr.GetStage(context.Background(), stageID)
			if cur.State != st {
				t.Errorf("state = %q, want %q (untouched)", cur.State, st)
			}
		})
	}
}

// Auth: an anonymous caller is 401 (before any repo work).
func TestHostDispatch_Anonymous_Unauthorized(t *testing.T) {
	s, _, runID, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)
	w := postHostDispatch(t, s, runID, stageID, func(req *http.Request) *http.Request { return req })
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required", w.Body.String())
	}
}

// Auth: an authenticated token WITHOUT write:runs is 403.
func TestHostDispatch_MissingScope_Forbidden(t *testing.T) {
	s, _, runID, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)
	withID := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:runs"},
		}))
	}
	w := postHostDispatch(t, s, runID, stageID, withID)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "insufficient_scope") {
		t.Errorf("body = %s, want insufficient_scope", w.Body.String())
	}
}

// 503: an authenticated caller reaching the endpoint with no RunRepo configured
// gets host_dispatch_unconfigured (the auth ladder is passed first).
func TestHostDispatch_NoRunRepo_ServiceUnavailable(t *testing.T) {
	s := New(Config{})
	w := postHostDispatch(t, s, uuid.New(), uuid.New(), withHostDispatchOperator)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "host_dispatch_unconfigured") {
		t.Errorf("body = %s, want host_dispatch_unconfigured", w.Body.String())
	}
}

// 400: a malformed run_id / stage_id path value is a validation_failed 400.
func TestHostDispatch_BadUUIDs_BadRequest(t *testing.T) {
	s, _, _, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)

	// Bad run_id.
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/not-a-uuid/stages/"+stageID.String()+"/host-dispatch", nil)
	req.SetPathValue("run_id", "not-a-uuid")
	req.SetPathValue("stage_id", stageID.String())
	w := httptest.NewRecorder()
	s.handleHostDispatchStage(w, withHostDispatchOperator(req))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "validation_failed") {
		t.Fatalf("bad run_id: status = %d body = %s, want 400 validation_failed", w.Code, w.Body.String())
	}

	// Bad stage_id.
	req = httptest.NewRequest(http.MethodPost, "/v0/runs/"+uuid.New().String()+"/stages/nope/host-dispatch", nil)
	req.SetPathValue("run_id", uuid.New().String())
	req.SetPathValue("stage_id", "nope")
	w = httptest.NewRecorder()
	s.handleHostDispatchStage(w, withHostDispatchOperator(req))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "validation_failed") {
		t.Fatalf("bad stage_id: status = %d body = %s, want 400 validation_failed", w.Code, w.Body.String())
	}
}

// 404: an unknown stage id, and a stage whose run_id differs from the path (the
// handle validation), both return stage_not_found.
func TestHostDispatch_UnknownAndMismatchedHandle_NotFound(t *testing.T) {
	s, _, runID, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)

	// Unknown stage.
	w := postHostDispatch(t, s, runID, uuid.New(), withHostDispatchOperator)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "stage_not_found") {
		t.Fatalf("unknown stage: status = %d body = %s, want 404 stage_not_found", w.Code, w.Body.String())
	}

	// Real stage, wrong run in the path → handle mismatch 404.
	w = postHostDispatch(t, s, uuid.New(), stageID, withHostDispatchOperator)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "stage_not_found") {
		t.Fatalf("mismatched handle: status = %d body = %s, want 404 stage_not_found", w.Code, w.Body.String())
	}
}

// Eligibility (#1912 fix-up): a run LOCKED to a non-local runner_kind is never
// host-spawned, so a marker against its parked stage is refused 409 and the
// stage is left untouched — a write:runs caller cannot mark a github_actions
// stage 'dispatched' without a host spawn.
func TestHostDispatch_LockedNonLocalRun_Conflict(t *testing.T) {
	s, rr, runID, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)
	// Lock the seeded run to github_actions on the live map-held row.
	lockRunRunnerKind(rr, runID, run.RunnerKindGitHubActions)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
		t.Errorf("body = %s, want dispatch_not_admissible", w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("state = %q, want awaiting_host_dispatch (untouched)", cur.State)
	}
}

// Non-host kind (E45.8 / #1861): a run LOCKED to gitlab_ci — now a KNOWN
// non-host-dispatched kind (KindHostDispatched reports (false, known=true)) — is
// STILL refused 409. This endpoint rejects any resolved kind that is not
// known-AND-host-dispatched, so both the former unknown gitlab_ci and the now-
// known non-host gitlab_ci resolve to the same `!known || !hostDispatched` block
// (fishhawkd fires gitlab_ci's pipeline, never a LOCAL host spawn). Pins that the
// classification flip did not change this site's 409 posture.
func TestHostDispatch_LockedGitLabCI_Conflict(t *testing.T) {
	s, rr, runID, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)
	lockRunRunnerKind(rr, runID, "gitlab_ci")

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
		t.Errorf("body = %s, want dispatch_not_admissible", w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("state = %q, want awaiting_host_dispatch (untouched)", cur.State)
	}
}

// Eligibility (#1912 fix-up): a locked-LOCAL run is admitted (the normal parked
// path); an UN-resolved run is also admitted (its first host dispatch
// auto-resolves it to local), mirroring the MCP guardHostDispatch posture — the
// default seeded run is un-resolved and every happy-path test above covers it.
func TestHostDispatch_LockedLocalRun_Admitted(t *testing.T) {
	_, rr, runID, stageID := hostDispatchServer(t, run.StageStateAwaitingHostDispatch)
	// A 200 alone cannot tell a locked-local run from an un-resolved one (both
	// are admitted), so observe what the handler's GetRun actually read.
	obs := &resolvedKindObservingRepo{orchestratorRepo: rr}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: obs})
	lockRunRunnerKind(rr, runID, run.RunnerKindLocal)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned {
		t.Errorf("resp = %+v, want transitioned:true", resp)
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.resolved) == 0 {
		t.Fatal("handler never called GetRun; the lock was not exercised")
	}
	for i := range obs.resolved {
		if !obs.resolved[i] || obs.kinds[i] != run.RunnerKindLocal {
			t.Errorf("GetRun #%d saw RunnerKindResolved=%v RunnerKind=%q, want true/%q (the lock must reach the handler)",
				i, obs.resolved[i], obs.kinds[i], run.RunnerKindLocal)
		}
	}
}

// Eligibility (#1912 fix-up): a human-executed stage is never host-spawned (the
// orchestrator walks it to awaiting_approval), so the marker refuses it 409 and
// leaves it untouched rather than silently flipping pending → dispatched. This
// also closes the review-arm behavior the marker's unconditional call exposed:
// the feature_change review stage is human-executed and now cleanly 409s.
func TestHostDispatch_HumanStage_Conflict(t *testing.T) {
	s, rr, runID, stageID := hostDispatchServer(t, run.StageStatePending)
	st, _ := rr.GetStage(context.Background(), stageID)
	st.ExecutorKind = run.ExecutorHuman

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
		t.Errorf("body = %s, want dispatch_not_admissible", w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStatePending {
		t.Errorf("state = %q, want pending (untouched)", cur.State)
	}
}

// Eligibility (#1912 fix-up): an auto-merge review stage (a review-typed stage
// with a check-only gate, walked straight to succeeded by the orchestrator) is
// never host-spawned, so the marker refuses it 409.
func TestHostDispatch_AutoMergeReviewStage_Conflict(t *testing.T) {
	s, rr, runID, stageID := hostDispatchServer(t, run.StageStatePending)
	st, _ := rr.GetStage(context.Background(), stageID)
	st.Type = run.StageTypeReview
	st.Gate = &run.Gate{Kind: run.GateKindCheck}

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
		t.Errorf("body = %s, want dispatch_not_admissible", w.Body.String())
	}
}

// casRaceRepo embeds the CAS-capable orchestratorRepo but forces its
// TransitionStageFrom to lose a compare-and-swap race: it flips the stage to
// raceTo (a concurrent winner) and returns StageStateChangedError, so the
// handler's re-load-and-classify branch is exercised deterministically.
type casRaceRepo struct {
	*orchestratorRepo
	raceStageID uuid.UUID
	raceTo      run.StageState
}

func (r *casRaceRepo) TransitionStageFrom(_ context.Context, id uuid.UUID, from, _ run.StageState, _ *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	actual := from
	if s, ok := r.stagesByID[id]; ok && id == r.raceStageID {
		s.State = r.raceTo
		actual = r.raceTo
	}
	r.mu.Unlock()
	return nil, run.StageStateChangedError{StageID: id, Expected: from, Actual: actual}
}

// (race → idempotent): a CAS refusal whose concurrent winner already marked the
// stage 'dispatched' returns {transitioned:false} without a fresh admission.
func TestHostDispatch_CASRace_ConcurrentDispatched_IdempotentNoOp(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingHostDispatch)
	race := &casRaceRepo{orchestratorRepo: rr, raceStageID: stage.ID, raceTo: run.StageStateDispatched}
	s := New(Config{RunRepo: race})

	w := postHostDispatch(t, s, runRow.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:false dispatched (concurrent winner)", resp)
	}
}

// (race → conflict): a CAS refusal whose concurrent winner moved the stage to a
// non-admissible state (running) is re-classified as 409.
func TestHostDispatch_CASRace_ConcurrentRunning_Conflict(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingHostDispatch)
	race := &casRaceRepo{orchestratorRepo: rr, raceStageID: stage.ID, raceTo: run.StageStateRunning}
	s := New(Config{RunRepo: race})

	w := postHostDispatch(t, s, runRow.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
		t.Errorf("body = %s, want dispatch_not_admissible", w.Body.String())
	}
}

// TestHostDispatch_WithOrchestrator_HappyPathMarks proves the #1936 admission
// fence does not break the normal spawn marker: with an orchestrator wired (so
// the per-stage lock IS taken), a parked awaiting_host_dispatch stage still flips
// to dispatched. The lock is acquired and released within the handler.
func TestHostDispatch_WithOrchestrator_HappyPathMarks(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingHostDispatch)
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{RunRepo: rr, Orchestrator: o})

	w := postHostDispatch(t, s, runRow.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
}

// TestHostDispatch_NilOrchestrator_NoLock is failure mode f: with NO orchestrator
// wired the marker takes NO admission lock and behaves byte-identically to
// pre-#1936. An already-'dispatched' stage returns the idempotent
// {transitioned:false} with no blocking. (Every other host_dispatch_test.go case
// also runs the nil-orchestrator path; this pins the no-lock contract explicitly.)
func TestHostDispatch_NilOrchestrator_NoLock(t *testing.T) {
	s, _, runID, stageID := hostDispatchServer(t, run.StageStateDispatched) // wires no orchestrator
	if s.cfg.Orchestrator != nil {
		t.Fatal("test precondition: orchestrator must be nil")
	}
	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:false dispatched (idempotent no-op, no lock)", resp)
	}
}

// TestHostDispatch_AdmissionWalkInFlight_MarkerBlocksThen409 is failure mode b
// (walk-wins interleaving, #1936): while an acceptance-admission short-circuit
// walk holds the per-stage lock mid-walk (the stage transiently at the
// walk-intermediate 'dispatched'), a concurrent host-dispatch marker must NOT
// return the {transitioned:false} idempotent response. It serializes behind the
// lock and, once the walk settles the stage to succeeded and releases the lock,
// returns 409 dispatch_not_admissible — so the MCP verb's fail-closed marker
// handling spawns nothing.
func TestHostDispatch_AdmissionWalkInFlight_MarkerBlocksThen409(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStateDispatched) // walk-intermediate
	stage.Type = run.StageTypeAcceptance
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{RunRepo: rr, Orchestrator: o})

	// Simulate the admission walk holding the shared per-stage admission lock.
	unlock := o.LockStageAdmission(stage.ID)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- postHostDispatch(t, s, runRow.ID, stage.ID, withHostDispatchOperator) }()

	// The marker MUST block on the lock — it cannot return {transitioned:false}
	// from the walk-intermediate 'dispatched' state while the walk holds the lock.
	select {
	case w := <-done:
		t.Fatalf("marker returned (code=%d body=%s) while the admission walk held the lock; it did not serialize behind it", w.Code, w.Body.String())
	case <-time.After(timescale.D(150 * time.Millisecond)):
	}

	// Walk completes: the stage settles to succeeded, the lock releases.
	forceOrchestratorStageState(rr, stage.ID, run.StageStateSucceeded)
	unlock()

	w := <-done
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 dispatch_not_admissible:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dispatch_not_admissible") {
		t.Errorf("body missing dispatch_not_admissible: %s", w.Body.String())
	}
}

// decomposedHostDispatchServer wires a server whose child (slice 1, depends on
// slice 0) is parked at awaiting_host_dispatch, its dependency sibling (slice 0)
// seeded at depSliceState. Reuses the guard-test helpers (same package); the
// counting repo implements StageCASTransitioner (promoted from orchestratorRepo)
// so the production CAS path is exercised. Returns the child run id + its
// implement stage id + the dependency sibling run id.
func decomposedHostDispatchServer(t *testing.T, depSliceState run.State) (*Server, *guardCountingRepo, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	rr := &guardCountingRepo{orchestratorRepo: newOrchestratorRepo()}
	art := newFakeArtifactRepo()
	au := newAuditCompleteAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, ArtifactRepo: art, AuditRepo: au})
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	sib := seedGuardChild(rr, parentID, 0, depSliceState)
	child := seedGuardChild(rr, parentID, 1, run.StateRunning)
	stage := rr.seedStage(child.ID, 0, run.StageStateAwaitingHostDispatch)
	stage.Type = run.StageTypeImplement
	// When the dependency slice has SUCCEEDED, also record the between-wave
	// integration that MERGED it onto the consolidated branch. The per-wave
	// integration guard (resolveDependentChildBase, #2363) admits a dependent
	// child only when recorded integration COVERS its dependencies — a
	// succeeded-but-unintegrated dependency is refused wave_not_integrated — so
	// the admit-path tests must seed this to reach the transition. The pending
	// case seeds no integration: the wave-ORDER guard refuses it first, before
	// the integration decision is ever reached.
	if depSliceState == run.StateSucceeded {
		seedSlicesIntegrated(t, au, parentID, waveConsolidatedBranch, []string{sib.ID.String()})
	}
	return s, rr, child.ID, stage.ID, sib.ID
}

// (14) the wave-order refusal drives the REAL route and asserts BOTH the 409
// body AND — reading COMMITTED state after the call returns — that the stage is
// STILL awaiting_host_dispatch. Error identity alone is insufficient: a guard
// placed AFTER the CAS would return a byte-identical 409 with the stage already
// flipped, so the committed-state read is the load-bearing assertion. The bad
// state (a pending dependency sibling) is seeded BY CONSTRUCTION.
func TestHostDispatch_DecompositionDependencyPending_RefusesAndParks(t *testing.T) {
	s, rr, childRunID, childStageID, sibID := decomposedHostDispatchServer(t, run.StatePending)

	w := postHostDispatch(t, s, childRunID, childStageID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "dependency_not_satisfied") {
		t.Errorf("body missing dependency_not_satisfied: %s", body)
	}
	if !strings.Contains(body, sibID.String()) {
		t.Errorf("body should name the blocking sibling %s: %s", sibID, body)
	}
	if !strings.Contains(body, `"blocking_slice_index":0`) {
		t.Errorf("body should carry blocking_slice_index 0: %s", body)
	}
	// COMMITTED state: the stage must be untouched (the guard refused BEFORE the CAS).
	cur, _ := rr.GetStage(context.Background(), childStageID)
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("persisted stage state = %q, want awaiting_host_dispatch (no CAS on refusal)", cur.State)
	}
}

// (15) the dependency-satisfied child still transitions to dispatched
// (transitioned:true) — so the guard cannot pass by refusing everything.
func TestHostDispatch_DecompositionDependencySucceeded_Admits(t *testing.T) {
	s, rr, childRunID, childStageID, _ := decomposedHostDispatchServer(t, run.StateSucceeded)

	w := postHostDispatch(t, s, childRunID, childStageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	cur, _ := rr.GetStage(context.Background(), childStageID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted stage state = %q, want dispatched", cur.State)
	}
}

// (16, inert-off-path pin) a decomposed child whose slice declares NO
// dependencies (wave 0) is admitted — the guard does not over-block a
// dispatchable child.
func TestHostDispatch_DecompositionWave0Child_Admits(t *testing.T) {
	s, rr, art := newGuardServer(t)
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	child := seedGuardChild(rr, parentID, 0, run.StateRunning) // slice 0, no deps
	stage := rr.seedStage(child.ID, 0, run.StageStateAwaitingHostDispatch)
	stage.Type = run.StageTypeImplement

	w := postHostDispatch(t, s, child.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if !resp.Transitioned {
		t.Errorf("resp = %+v, want transitioned:true (wave-0 child is dispatchable)", resp)
	}
}

// (17, concern #2546 fix-up) the wave-order guard sits BEFORE the state switch,
// so it precedes the idempotent already-'dispatched' no-op: a decomposed child
// already 'dispatched' whose dependency sibling has REGRESSED out of 'succeeded'
// (revived/re-opened after the original in-order dispatch) is refused 409
// dependency_not_satisfied on re-dispatch, NOT the documented 200
// {transitioned:false} dead-runner no-op. Wave order is re-validated even on the
// re-dispatch path. The regressed dependency (a running sibling) is seeded BY
// CONSTRUCTION; the committed stage state is read after the call to prove the
// refusal transitioned nothing. Deleting the guard (or moving it AFTER the
// switch) makes this call take the idempotent 200 no-op branch → the status
// assertion goes red.
func TestHostDispatch_DecompositionAlreadyDispatched_RegressedDependency_Refuses(t *testing.T) {
	s, rr, art := newGuardServer(t)
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	sib := seedGuardChild(rr, parentID, 0, run.StateRunning) // dependency regressed out of succeeded
	child := seedGuardChild(rr, parentID, 1, run.StateRunning)
	stage := rr.seedStage(child.ID, 0, run.StageStateDispatched)
	stage.Type = run.StageTypeImplement

	w := postHostDispatch(t, s, child.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (guard precedes the idempotent no-op):\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "dependency_not_satisfied") {
		t.Errorf("body missing dependency_not_satisfied: %s", body)
	}
	if !strings.Contains(body, sib.ID.String()) {
		t.Errorf("body should name the blocking sibling %s: %s", sib.ID, body)
	}
	// COMMITTED state: the stage stays 'dispatched' — the guard returned before
	// the switch, so no transition occurred and no 200 no-op body was produced.
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted stage state = %q, want dispatched (unchanged)", cur.State)
	}
}

// The guard's read-errored path surfaces as 500 dependency_check_failed at the
// handler, leaving the stage untouched (retryable, never a silent admit).
func TestHostDispatch_DecompositionDependencyCheckError_500(t *testing.T) {
	s, rr, art := newGuardServer(t)
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	child := seedGuardChild(rr, parentID, 1, run.StateRunning)
	stage := rr.seedStage(child.ID, 0, run.StageStateAwaitingHostDispatch)
	stage.Type = run.StageTypeImplement
	art.listErr = errors.New("artifact store down")

	w := postHostDispatch(t, s, child.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dependency_check_failed") {
		t.Errorf("body missing dependency_check_failed: %s", w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("persisted stage state = %q, want awaiting_host_dispatch (no CAS on 500)", cur.State)
	}
}

// TestHostDispatch_ConcurrentDecomposedDispatch_AdmitsExactlyOne (#2586) is the
// concurrency demonstration the deferred concern asked to see: N dispatchers
// racing the SAME fan-out child stage whose dependency has already succeeded.
// Exactly one call may transition the stage; every other must be either the
// idempotent 200 {transitioned:false} or a 409 dispatch_not_admissible, and the
// stage must settle at 'dispatched'.
//
// WHAT THIS PINS, precisely: that the stage compare-and-swap admits ONE
// dispatcher. It is NOT evidence that the per-stage admission lock is what
// serializes the marker, and that is an OBSERVED result, not a hedge. With the
// LockStageAdmission acquisition in handleHostDispatchStage deleted, this test
// still PASSES without -race — the CAS alone produces exactly one
// transitioned:true. (Under -race the deletion does fail, but on an
// unsynchronized counter in guardCountingRepo, a test fake, not on a second
// transition.) So the README and doc-comment claims are scoped to the CAS; do
// not read an admission-lock guarantee out of this test.
//
// Runs under the suite's standard -race, so an unsound in-process lock or map
// access surfaces as a detected race rather than a flake — a positive signal on
// the interleavings actually executed, not a proof of absence.
func TestHostDispatch_ConcurrentDecomposedDispatch_AdmitsExactlyOne(t *testing.T) {
	s, rr, childRunID, childStageID, _ := decomposedHostDispatchServer(t, run.StateSucceeded)
	o := &orchestrator.Orchestrator{Runs: rr}
	s.cfg.Orchestrator = o

	const dispatchers = 8
	var wg sync.WaitGroup
	codes := make([]int, dispatchers)
	transitioned := make([]bool, dispatchers)
	start := make(chan struct{})
	for i := range dispatchers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // release all goroutines together to widen the overlap
			w := postHostDispatch(t, s, childRunID, childStageID, withHostDispatchOperator)
			codes[i] = w.Code
			if w.Code == http.StatusOK {
				var resp hostDispatchResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err == nil {
					transitioned[i] = resp.Transitioned
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	wins := 0
	for i, c := range codes {
		switch {
		case transitioned[i]:
			wins++
		case c == http.StatusOK, c == http.StatusConflict:
			// idempotent no-op or dispatch_not_admissible — both acceptable losers
		default:
			t.Errorf("dispatcher %d: status = %d, want 200 (win or idempotent no-op) or 409", i, c)
		}
	}
	if wins != 1 {
		t.Errorf("transitioned:true count = %d across %d concurrent dispatchers, want exactly 1", wins, dispatchers)
	}
	cur, err := rr.GetStage(context.Background(), childStageID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted stage state = %q, want dispatched", cur.State)
	}
}

// TestHostDispatch_Decomposition_CrossLayer_PgBacked (#2546 verification
// CROSS-BOUNDARY) exercises the whole span — the postgres run repo's
// slice_index/decomposed_from column round-trip, the artifact-backed plan
// authority, and the handler — end to end against the shared testcontainers
// Postgres. It seeds a real parent run + approved plan artifact + two minted
// children through the postgres repos, drives POST host-dispatch through the
// handler, and asserts (a) the refusal leaves the PERSISTED stage row untouched
// and (b) the same call transitions it to dispatched once the dependency child
// reaches succeeded — proving the plan authority, the column round-trip, and
// the handler agree.
func TestHostDispatch_Decomposition_CrossLayer_PgBacked(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := run.NewPostgresRepository(pool)
	artRepo := artifact.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)
	s := New(Config{RunRepo: runRepo, ArtifactRepo: artRepo, AuditRepo: auditRepo})

	newRun := func(sliceIdx *int, parent *uuid.UUID) *run.Run {
		t.Helper()
		r, err := runRepo.CreateRun(ctx, run.CreateRunParams{
			Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc",
			TriggerSource: run.TriggerCLI, DecomposedFrom: parent, ParentRunID: parent, SliceIndex: sliceIdx,
		})
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		return r
	}

	parent := newRun(nil, nil)
	planStage, err := runRepo.CreateStage(ctx, run.CreateStageParams{
		RunID: parent.ID, Sequence: 0, Type: run.StageTypePlan,
		ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create parent plan stage: %v", err)
	}
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "s",
		Verification: plan.Verification{TestStrategy: "t", RollbackPlan: "r"},
		Decomposition: &plan.Decomposition{Rationale: "split", SubPlans: []plan.SubPlanSummary{
			{Title: "A", ScopeHint: "a"},
			{Title: "B", ScopeHint: "b", DependsOn: []int{0}},
		}},
	}
	pb, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := artRepo.Create(ctx, artifact.CreateParams{
		StageID: planStage.ID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: pb,
	}); err != nil {
		t.Fatalf("create plan artifact: %v", err)
	}

	i0, i1 := 0, 1
	child0 := newRun(&i0, &parent.ID)
	child1 := newRun(&i1, &parent.ID)
	child1Stage, err := runRepo.CreateStage(ctx, run.CreateStageParams{
		RunID: child1.ID, Sequence: 0, Type: run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create child1 implement stage: %v", err)
	}
	if _, err := runRepo.TransitionStage(ctx, child1Stage.ID, run.StageStateAwaitingHostDispatch, nil); err != nil {
		t.Fatalf("park child1 stage: %v", err)
	}

	// (a) child0 (slice 0) has not succeeded → dispatch of child1 refuses, and
	// the PERSISTED stage row is untouched.
	w := postHostDispatch(t, s, child1.ID, child1Stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dependency_not_satisfied") {
		t.Errorf("body missing dependency_not_satisfied: %s", w.Body.String())
	}
	cur, err := runRepo.GetStage(ctx, child1Stage.ID)
	if err != nil {
		t.Fatalf("get child1 stage: %v", err)
	}
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("persisted stage = %q, want awaiting_host_dispatch (refusal committed no state)", cur.State)
	}

	// (b) advance child0's RUN to succeeded AND record the between-wave
	// integration that merged it onto the consolidated branch → the same
	// dispatch admits. Succeeded alone is NOT sufficient under the per-wave
	// integration guard (#2363): a dependent child is admitted only once
	// recorded integration covers its dependency slices, so the slices_integrated
	// entry naming child0 is what makes the admit legitimate rather than a
	// stale-base dispatch.
	if _, err := runRepo.TransitionRun(ctx, child0.ID, run.StateRunning); err != nil {
		t.Fatalf("child0 → running: %v", err)
	}
	if _, err := runRepo.TransitionRun(ctx, child0.ID, run.StateSucceeded); err != nil {
		t.Fatalf("child0 → succeeded: %v", err)
	}
	integratedPayload, err := json.Marshal(map[string]any{
		"consolidated_branch": waveConsolidatedBranch,
		"child_run_ids":       []string{child0.ID.String()},
	})
	if err != nil {
		t.Fatalf("marshal slices_integrated payload: %v", err)
	}
	if _, err := auditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: parent.ID, Timestamp: time.Now(), Category: "slices_integrated", Payload: integratedPayload,
	}); err != nil {
		t.Fatalf("append slices_integrated: %v", err)
	}
	w = postHostDispatch(t, s, child1.ID, child1Stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after dependency succeeded:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	cur, _ = runRepo.GetStage(ctx, child1Stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted stage = %q, want dispatched", cur.State)
	}

	// (c) #2586: the dependency predicate the guard just relied on cannot be
	// falsified after the fact. Attempt to move the satisfied dependency OUT of
	// succeeded through both write paths the repository exposes and assert each
	// refuses AND that the committed row still reads succeeded. This is the
	// end-to-end statement of the absorbing-succeeded property at the layer that
	// actually persists it — the guard's check-then-act window cannot be exploited
	// by regressing a dependency, because no caller can regress one.
	for _, esc := range []struct {
		name string
		call func() (*run.Run, error)
	}{
		{"TransitionRun→running", func() (*run.Run, error) { return runRepo.TransitionRun(ctx, child0.ID, run.StateRunning) }},
		{"RetryRun→running", func() (*run.Run, error) { return runRepo.RetryRun(ctx, child0.ID, run.StateRunning) }},
	} {
		_, err := esc.call()
		var ite run.InvalidTransitionError
		if !errors.As(err, &ite) {
			t.Errorf("%s on the satisfied dependency: err = %v, want InvalidTransitionError", esc.name, err)
		}
		cur0, gerr := runRepo.GetRun(ctx, child0.ID)
		if gerr != nil {
			t.Fatalf("get child0: %v", gerr)
		}
		if cur0.State != run.StateSucceeded {
			t.Errorf("dependency run state = %q after %s, want succeeded (a satisfied dependency must not be falsifiable)",
				cur0.State, esc.name)
		}
	}
}

// --- Per-wave integration guard + base_branch derivation (E50.13 / #2363) ---

// slicesIntegratedPayload renders a slices_integrated audit payload for the
// coverage fixtures below. Its KEY NAMES are not taken on trust:
// TestLatestSlicesIntegrated_DecodesRealEmitterPayload drives the REAL fan-in
// (orchestrator.IntegrateSlices → emitSlicesIntegrated) and asserts this
// helper's key set equals the emitter's, so a hand-seeded fixture can never
// disagree with production bytes (#2660's wire-fixture lesson applied to the
// audit decode). The base_* keys are the ADR-096 D4 (#4294) base-fold fields,
// seeded as a pass that created the consolidated branch at the base tip.
func slicesIntegratedPayload(t *testing.T, consolidatedBranch string, childRunIDs []string) json.RawMessage {
	t.Helper()
	if childRunIDs == nil {
		childRunIDs = []string{}
	}
	b, err := json.Marshal(map[string]any{
		"child_run_ids":           childRunIDs,
		"consolidated_branch":     consolidatedBranch,
		"slice_count":             len(childRunIDs),
		"integration_commit_shas": []string{},
		"base_ref":                "main",
		"base_sha":                "basesha",
		"base_fold_outcome":       "created_at_tip",
	})
	if err != nil {
		t.Fatalf("marshal slices_integrated payload: %v", err)
	}
	return b
}

func seedSlicesIntegrated(t *testing.T, au *auditCompleteAuditFake, parentID uuid.UUID,
	consolidatedBranch string, childRunIDs []string) {
	t.Helper()
	au.appendChained(t, parentID, nil, "slices_integrated", slicesIntegratedPayload(t, consolidatedBranch, childRunIDs))
}

// slicesIntegratedErrAudit fails ONLY the slices_integrated read, leaving every
// other category delegating normally — so the audit-read fail-closed branch is
// reachable in isolation.
type slicesIntegratedErrAudit struct {
	*auditCompleteAuditFake
	err error
}

func (a *slicesIntegratedErrAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == "slices_integrated" {
		return nil, a.err
	}
	return a.auditCompleteAuditFake.ListForRunByCategory(ctx, id, category)
}

// waveConsolidatedBranch is the fixed consolidated-branch name the dependent
// child fixtures integrate onto. Fixed (not a fresh uuid) because
// backend/internal/server/testdata/host_dispatch_dependent_child.json is a
// BYTE-EXACT wire fixture and must be stable.
const waveConsolidatedBranch = "fishhawk/run-11111111-1111-1111-1111-111111111111-consolidated"

// waveDispatchFixture is a decomposed parent with a succeeded slice-0 child and
// a slice-1 child (depends_on [0]) whose implement stage is parked at
// awaiting_host_dispatch — i.e. a child the wave-ORDER guard admits, so every
// test below lands on the per-wave INTEGRATION decision and nothing else.
type waveDispatchFixture struct {
	s        *Server
	rr       *guardCountingRepo
	au       *auditCompleteAuditFake
	parentID uuid.UUID
	dep      *run.Run
	child    *run.Run
	stage    *run.Stage
}

func seedWaveDispatchFixture(t *testing.T) *waveDispatchFixture {
	t.Helper()
	rr := &guardCountingRepo{orchestratorRepo: newOrchestratorRepo()}
	art := newFakeArtifactRepo()
	au := newAuditCompleteAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, ArtifactRepo: art, AuditRepo: au})
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	dep := seedGuardChild(rr, parentID, 0, run.StateSucceeded)
	child := seedGuardChild(rr, parentID, 1, run.StateRunning)
	stage := rr.seedStage(child.ID, 1, run.StageStateAwaitingHostDispatch)
	stage.Type = run.StageTypeImplement
	return &waveDispatchFixture{s: s, rr: rr, au: au, parentID: parentID, dep: dep, child: child, stage: stage}
}

// stageState reads the child's implement stage row back from the repository.
// The controls below have their effect on COMMITTED STATE, and a refusal that
// fired then rolled back returns a byte-identical error — so every refusal test
// asserts this, not just the response code (the counterfactual trap (a)).
func (f *waveDispatchFixture) stageState(t *testing.T) run.StageState {
	t.Helper()
	st, err := f.rr.GetStage(context.Background(), f.stage.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	return st.State
}

// TestHostDispatch_DependentChild_EndToEnd is the cross-boundary happy path: a
// fan-out child whose dependency slice is BOTH succeeded and merged is admitted
// with the parent's consolidated branch as base_branch, and its stage flips to
// dispatched.
func TestHostDispatch_DependentChild_EndToEnd(t *testing.T) {
	f := seedWaveDispatchFixture(t)
	seedSlicesIntegrated(t, f.au, f.parentID, waveConsolidatedBranch, []string{f.dep.ID.String()})

	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if !resp.Transitioned {
		t.Error("transitioned = false, want true")
	}
	if resp.BaseBranch != waveConsolidatedBranch {
		t.Errorf("base_branch = %q, want %q", resp.BaseBranch, waveConsolidatedBranch)
	}
	if got := f.stageState(t); got != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched", got)
	}
}

// TestHostDispatch_DependentChild_ResponseMatchesWireFixture proves the shared
// wire fixture IS the server's own 200 body, byte for byte. The MCP client test
// serves these same bytes to a real apiClient, so the client's decode boundary
// is asserted against production output rather than against a re-marshal of the
// client's own struct (the #2660 lesson: a fake that encodes the struct the
// client decodes round-trips a wrong json tag symmetrically). A renamed or
// dropped tag on hostDispatchResponse reddens HERE.
func TestHostDispatch_DependentChild_ResponseMatchesWireFixture(t *testing.T) {
	f := seedWaveDispatchFixture(t)
	seedSlicesIntegrated(t, f.au, f.parentID, waveConsolidatedBranch, []string{f.dep.ID.String()})

	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	fixture, err := os.ReadFile(filepath.Join("testdata", "host_dispatch_dependent_child.json"))
	if err != nil {
		t.Fatalf("read wire fixture: %v", err)
	}
	if got, want := w.Body.String(), string(fixture); got != want {
		t.Errorf("response body is not byte-identical to the wire fixture:\n got: %q\nwant: %q", got, want)
	}
	var gotMap, wantMap map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &gotMap); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if err := json.Unmarshal(fixture, &wantMap); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Errorf("decoded shapes differ:\n got: %+v\nwant: %+v", gotMap, wantMap)
	}
}

// C1 — the no-integration refusal. Bad state is seeded BY CONSTRUCTION: the
// fixture simply omits the slices_integrated entry, so no setup guard calls the
// control. Asserts error IDENTITY *and* reads the stage row back, because the
// control's effect is committed state and a fired-then-rolled-back refusal
// returns a byte-identical error.
func TestHostDispatch_RefusesDependentChildWhenWaveNotIntegrated(t *testing.T) {
	f := seedWaveDispatchFixture(t) // no slices_integrated entry at all

	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if code := decodeError(t, w); code != "wave_not_integrated" {
		t.Errorf("code = %q, want wave_not_integrated", code)
	}
	if got := f.stageState(t); got != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage state = %q, want awaiting_host_dispatch — the refusal must commit NO state", got)
	}
	body := w.Body.String()
	if !strings.Contains(body, `"consolidated_branch_present":false`) {
		t.Errorf("body = %s, want consolidated_branch_present:false", body)
	}
}

// C2 — the STALE-integration refusal, a control DISTINCT from C1. An
// integration DID happen and names a non-empty consolidated branch (so
// consolidatedBranchFromAudit alone would admit), but its child_run_ids covers
// only an unrelated earlier child — exactly the later-wave situation. Deleting
// the wavecoverage.Covered call (admitting on any non-empty branch) returns 200
// with a stale base_branch and reddens both assertions.
func TestHostDispatch_RefusesDependentChildWhenIntegrationIsStale(t *testing.T) {
	f := seedWaveDispatchFixture(t)
	// An earlier wave's child, merged; THIS child's dependency (slice 0) is not.
	earlier := seedGuardChild(f.rr, f.parentID, 7, run.StateSucceeded)
	seedSlicesIntegrated(t, f.au, f.parentID, waveConsolidatedBranch, []string{earlier.ID.String()})

	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if code := decodeError(t, w); code != "wave_not_integrated" {
		t.Errorf("code = %q, want wave_not_integrated", code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `"missing_dependency_slices":[0]`) {
		t.Errorf("body = %s, want missing_dependency_slices:[0]", body)
	}
	if !strings.Contains(body, `"consolidated_branch_present":true`) {
		t.Errorf("body = %s, want consolidated_branch_present:true (the stale case, not the absent one)", body)
	}
	if got := f.stageState(t); got != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage state = %q, want awaiting_host_dispatch — the refusal must commit NO state", got)
	}
}

// The existing wave-ORDER guard must still fire FIRST when a dependency has not
// succeeded — the new derivation runs after it and must not displace or reorder
// it. Without this pin, a wave-order violation could start reporting as
// wave_not_integrated, telling the operator to wait for an integration that
// cannot happen.
func TestHostDispatch_DependencyNotSucceeded_StillReportsWaveOrder(t *testing.T) {
	f := seedWaveDispatchFixture(t)
	f.dep.State = run.StatePending // dependency not succeeded AND not integrated

	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if code := decodeError(t, w); code != "dependency_not_satisfied" {
		t.Errorf("code = %q, want dependency_not_satisfied (the wave-ORDER guard still decides first)", code)
	}
	if got := f.stageState(t); got != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage state = %q, want awaiting_host_dispatch", got)
	}
}

// A wave-0 child (no declared dependencies) is admitted with NO base_branch even
// with an audit history present: it keeps whatever base it had.
func TestHostDispatch_Wave0Child_AdmitsWithoutBaseBranch(t *testing.T) {
	f := seedWaveDispatchFixture(t)
	seedSlicesIntegrated(t, f.au, f.parentID, waveConsolidatedBranch, nil)
	stage := f.rr.seedStage(f.dep.ID, 1, run.StageStateAwaitingHostDispatch)
	// The fixture's slice-0 run doubles as the wave-0 child here; a child
	// being dispatched is live, and a terminal run is refused (#3964).
	f.dep.State = run.StateRunning

	w := postHostDispatch(t, f.s, f.dep.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := decodeHostDispatch(t, w); got.BaseBranch != "" {
		t.Errorf("base_branch = %q, want empty for a wave-0 child", got.BaseBranch)
	}
}

// A non-decomposed run is admitted with NO base_branch and no extra reads —
// the inert path every ordinary dispatch takes.
func TestHostDispatch_NonDecomposedRun_NoBaseBranch(t *testing.T) {
	f := seedWaveDispatchFixture(t)
	plain := f.rr.seedRun()
	stage := f.rr.seedStage(plain.ID, 0, run.StageStateAwaitingHostDispatch)

	w := postHostDispatch(t, f.s, plain.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := decodeHostDispatch(t, w); got.BaseBranch != "" {
		t.Errorf("base_branch = %q, want empty for a non-decomposed run", got.BaseBranch)
	}
}

// An independently authorized owner (e.g. a waiter recovering its lost
// admission) still needs the derived base even on a false response.
func TestHostDispatch_DependentChild_AlreadyDispatched_CarriesBaseBranch(t *testing.T) {
	f := seedWaveDispatchFixture(t)
	seedSlicesIntegrated(t, f.au, f.parentID, waveConsolidatedBranch, []string{f.dep.ID.String()})
	f.stage.State = run.StageStateDispatched

	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if resp.Transitioned {
		t.Error("transitioned = true, want false (idempotent no-op)")
	}
	if resp.BaseBranch != waveConsolidatedBranch {
		t.Errorf("base_branch = %q, want %q on the idempotent arm", resp.BaseBranch, waveConsolidatedBranch)
	}
}

// An audit-read error is retryable and fails CLOSED: 500 dependency_check_failed
// with the stage untransitioned, never a silent admit.
func TestHostDispatch_DependentChild_AuditReadError_500(t *testing.T) {
	rr := &guardCountingRepo{orchestratorRepo: newOrchestratorRepo()}
	art := newFakeArtifactRepo()
	au := &slicesIntegratedErrAudit{auditCompleteAuditFake: newAuditCompleteAuditFake(), err: errors.New("audit read boom")}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, ArtifactRepo: art, AuditRepo: au})
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	seedGuardChild(rr, parentID, 0, run.StateSucceeded)
	child := seedGuardChild(rr, parentID, 1, run.StateRunning)
	stage := rr.seedStage(child.ID, 1, run.StageStateAwaitingHostDispatch)

	w := postHostDispatch(t, s, child.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if code := decodeError(t, w); code != "dependency_check_failed" {
		t.Errorf("code = %q, want dependency_check_failed", code)
	}
	if got, err := rr.GetStage(context.Background(), stage.ID); err != nil || got.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage state = %v (err %v), want awaiting_host_dispatch — an errored read must never admit", got.State, err)
	}
}

// TestLatestSlicesIntegrated_DecodesRealEmitterPayload ties this package's audit
// DECODER to the orchestrator's real EMITTER, which is what makes the
// hand-seeded fixtures above trustworthy. It drives the REAL fan-in through the
// consolidate endpoint (orchestrator.IntegrateSlices → emitSlicesIntegrated),
// then decodes that genuine entry: a renamed emitter key (child_run_ids →
// childRunIds) makes the decode return nothing and reddens here, where every
// hand-seeded coverage test would stay green. It also pins the seeding helper's
// key set against the emitter's, so the two can never drift apart.
func TestLatestSlicesIntegrated_DecodesRealEmitterPayload(t *testing.T) {
	gh := newConsolidateGitHub()
	f := seedConsolidateFixture(t, gh, true, []childSpec{
		{sliceIndex: 0, state: run.StateSucceeded},
		{sliceIndex: 1, state: run.StateSucceeded},
	})
	if w := postConsolidate(t, f.s, f.parent.ID, withAuth); w.Code != http.StatusOK {
		t.Fatalf("consolidate status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	branch, ids, err := f.s.latestSlicesIntegrated(context.Background(), f.parent.ID)
	if err != nil {
		t.Fatalf("latestSlicesIntegrated: %v", err)
	}
	gh.mu.Lock()
	created := append([]string(nil), gh.createdRefs...)
	gh.mu.Unlock()
	if len(created) != 1 || branch != created[0] {
		t.Errorf("branch = %q, want the branch the real fan-in created (%v)", branch, created)
	}
	if len(ids) != 2 {
		t.Fatalf("child_run_ids = %v, want the 2 child run ids the real emitter recorded", ids)
	}
	for _, id := range ids {
		if _, perr := uuid.Parse(id); perr != nil {
			t.Errorf("child_run_ids entry %q is not a run id", id)
		}
	}

	// The emitter's key set IS the seeding helper's key set, so a hand-seeded
	// coverage fixture cannot decode differently from production bytes.
	real := consolidateAuditPayload(t, f.au, f.parent.ID, "slices_integrated")
	var seeded map[string]any
	if err := json.Unmarshal(slicesIntegratedPayload(t, "b", []string{"r"}), &seeded); err != nil {
		t.Fatalf("decode seeded payload: %v", err)
	}
	realKeys, seededKeys := mapKeys(real), mapKeys(seeded)
	if !reflect.DeepEqual(realKeys, seededKeys) {
		t.Errorf("slices_integrated keys: emitter %v, seeding helper %v — the hand-seeded fixtures must match production bytes", realKeys, seededKeys)
	}
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- Dev mode (E72.13 / #3500) ---

// devModeHostDispatchServer wires the shared orchestratorRepo fake plus an
// auditFake and mounts the given dev surfaces, seeding a run with one stage
// parked at awaiting_host_dispatch — the exact shape the acceptance agent
// drove on the preview daemon.
func devModeHostDispatchServer(t *testing.T, fixtures, stubForge bool) (*Server, *orchestratorRepo, *auditFake, uuid.UUID, uuid.UUID) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditFake()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingHostDispatch)
	cfg := Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au}
	if fixtures {
		cfg.DevFixtures = &fakeDevApplier{}
	}
	if stubForge {
		cfg.DevStubForge = stub.New()
	}
	s := New(cfg)
	return s, rr, au, runRow.ID, stage.ID
}

// hostDispatchRefusedEntries returns the run chain's host_dispatch_refused
// rows for the stage.
func hostDispatchRefusedEntries(au *auditFake, stageID uuid.UUID) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, p := range au.appended {
		if p.Category == CategoryHostDispatchRefused && p.StageID != nil && *p.StageID == stageID {
			out = append(out, p)
		}
	}
	return out
}

// assertDevModeRefused is the shared assertion for the dev-mode refusal: 403
// host_dispatch_refused_dev_mode naming the mounted surfaces, the stage
// re-read STILL awaiting_host_dispatch (committed state, not just the error
// identity — a refusal that fired and rolled back would answer the same
// error), and exactly one host_dispatch_refused row carrying reason dev_mode
// and the given subject.
func assertDevModeRefused(t *testing.T, w *httptest.ResponseRecorder, rr *orchestratorRepo, au *auditFake,
	stageID uuid.UUID, wantSurfaces []string, wantSubject string) {
	t.Helper()
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, w.Body.String())
	}
	if body.Error.Code != "host_dispatch_refused_dev_mode" {
		t.Errorf("error code = %q, want host_dispatch_refused_dev_mode", body.Error.Code)
	}
	if body.Error.Details["reason"] != "dev_mode" {
		t.Errorf("details.reason = %v, want dev_mode", body.Error.Details["reason"])
	}
	var gotSurfaces []string
	if raw, ok := body.Error.Details["dev_surfaces"].([]any); ok {
		for _, v := range raw {
			gotSurfaces = append(gotSurfaces, v.(string))
		}
	}
	if !reflect.DeepEqual(gotSurfaces, wantSurfaces) {
		t.Errorf("details.dev_surfaces = %v, want %v", gotSurfaces, wantSurfaces)
	}
	cur, err := rr.GetStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("persisted state = %q, want awaiting_host_dispatch (a dev-mode daemon never marks a spawn)", cur.State)
	}
	entries := hostDispatchRefusedEntries(au, stageID)
	if len(entries) != 1 {
		t.Fatalf("host_dispatch_refused entries = %d, want exactly 1", len(entries))
	}
	e := entries[0]
	if e.ActorKind == nil || *e.ActorKind != audit.ActorSystem {
		t.Errorf("actor_kind = %v, want system", e.ActorKind)
	}
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		t.Fatalf("decode refusal payload: %v (%s)", err, e.Payload)
	}
	if payload["reason"] != "dev_mode" {
		t.Errorf("payload.reason = %v, want dev_mode", payload["reason"])
	}
	if payload["subject"] != wantSubject {
		t.Errorf("payload.subject = %v, want %q", payload["subject"], wantSubject)
	}
	if payload["stage_id"] != stageID.String() {
		t.Errorf("payload.stage_id = %v, want %s", payload["stage_id"], stageID)
	}
	if payload["source"] != "host_dispatch" {
		t.Errorf("payload.source = %v, want host_dispatch", payload["source"])
	}
	var payloadSurfaces []string
	if raw, ok := payload["dev_surfaces"].([]any); ok {
		for _, v := range raw {
			payloadSurfaces = append(payloadSurfaces, v.(string))
		}
	}
	if !reflect.DeepEqual(payloadSurfaces, wantSurfaces) {
		t.Errorf("payload.dev_surfaces = %v, want %v", payloadSurfaces, wantSurfaces)
	}
}

// (a) An ANONYMOUS caller is refused — the dev-mode branch precedes the auth
// ladder, so the answer is 403 host_dispatch_refused_dev_mode, not 401.
func TestHostDispatch_DevMode_RefusesAnonymous(t *testing.T) {
	s, rr, au, runID, stageID := devModeHostDispatchServer(t, true, true)
	w := postHostDispatch(t, s, runID, stageID, func(req *http.Request) *http.Request { return req })
	assertDevModeRefused(t, w, rr, au, stageID, []string{"dev_fixtures", "dev_stub_forge"}, "anonymous")
}

// (b) The regression test of #3500 done-means 3 on the server side: an
// acceptance-shaped caller holding the STRONGEST identity — a write:runs
// operator bearer, the token the sandbox minted — still cannot mark a spawn.
// Counterfactual (step 10): deleting the devModeActive() branch in
// handleHostDispatchStage makes this 200 with the stage 'dispatched'.
func TestHostDispatch_DevMode_RefusesWriteRunsBearer(t *testing.T) {
	s, rr, au, runID, stageID := devModeHostDispatchServer(t, true, true)
	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	assertDevModeRefused(t, w, rr, au, stageID, []string{"dev_fixtures", "dev_stub_forge"}, "github:ops")
}

// (c) EITHER surface alone puts the daemon in dev mode.
func TestHostDispatch_DevMode_EachSurfaceAlone(t *testing.T) {
	cases := []struct {
		name                string
		fixtures, stubForge bool
		want                []string
	}{
		{"fixtures_only", true, false, []string{"dev_fixtures"}},
		{"stub_forge_only", false, true, []string{"dev_stub_forge"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, au, runID, stageID := devModeHostDispatchServer(t, tc.fixtures, tc.stubForge)
			w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
			assertDevModeRefused(t, w, rr, au, stageID, tc.want, "github:ops")
		})
	}
}

// (d) The 403 never depends on the audit row: a nil AuditRepo WARN-skips the
// row and still refuses, leaving the stage parked.
func TestHostDispatch_DevMode_NilAuditRepo_StillRefuses(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingHostDispatch)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, DevFixtures: &fakeDevApplier{}}) // AuditRepo deliberately nil

	w := postHostDispatch(t, s, runRow.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "host_dispatch_refused_dev_mode") {
		t.Fatalf("status = %d body = %s, want 403 host_dispatch_refused_dev_mode", w.Code, w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("persisted state = %q, want awaiting_host_dispatch", cur.State)
	}
}

// A failing audit append likewise never weakens the refusal.
func TestHostDispatch_DevMode_AuditAppendFails_StillRefuses(t *testing.T) {
	s, rr, au, runID, stageID := devModeHostDispatchServer(t, true, false)
	au.appendErrCategory = CategoryHostDispatchRefused

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "host_dispatch_refused_dev_mode") {
		t.Fatalf("status = %d body = %s, want 403 host_dispatch_refused_dev_mode", w.Code, w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("persisted state = %q, want awaiting_host_dispatch", cur.State)
	}
	if n := len(hostDispatchRefusedEntries(au, stageID)); n != 0 {
		t.Errorf("host_dispatch_refused entries = %d, want 0 (the append was injected to fail)", n)
	}
}

// The run_id/stage_id parse PRECEDES the refusal: a malformed id on a
// dev-mode daemon still answers 400 validation_failed, and no row is written.
func TestHostDispatch_DevMode_BadUUID_Still400(t *testing.T) {
	s, _, au, _, stageID := devModeHostDispatchServer(t, true, true)
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/not-a-uuid/stages/"+stageID.String()+"/host-dispatch", nil)
	req.SetPathValue("run_id", "not-a-uuid")
	req.SetPathValue("stage_id", stageID.String())
	w := httptest.NewRecorder()
	s.handleHostDispatchStage(w, withHostDispatchOperator(req))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "validation_failed") {
		t.Fatalf("status = %d body = %s, want 400 validation_failed", w.Code, w.Body.String())
	}
	if n := len(hostDispatchRefusedEntries(au, stageID)); n != 0 {
		t.Errorf("host_dispatch_refused entries = %d, want 0 (parse failed before the refusal)", n)
	}
}

// (e) Production control: with NO dev surface mounted the marker is
// byte-identical to pre-#3500 — awaiting_host_dispatch → dispatched with no
// refusal row. TestHostDispatch_AwaitingHostDispatch_MarksDispatched,
// TestHostDispatch_Anonymous_Unauthorized and TestHostDispatch_MissingScope_Forbidden
// pin the rest of that ladder.
func TestHostDispatch_ProductionNoDevSurface_Unchanged(t *testing.T) {
	s, rr, au, runID, stageID := devModeHostDispatchServer(t, false, false)
	if s.devModeActive() {
		t.Fatal("devModeActive() = true with no dev surface mounted")
	}
	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stageID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("persisted state = %q, want dispatched", cur.State)
	}
	if n := len(hostDispatchRefusedEntries(au, stageID)); n != 0 {
		t.Errorf("host_dispatch_refused entries = %d, want 0 on a production daemon", n)
	}
}

// liveCASTerminalRepo is a postgres run.Repository exposing ONLY the
// StageLiveRunCASTransitioner capability (not StageCASTransitioner): its
// TransitionStageFromLiveRun moves the stage's run to a terminal state and
// then delegates to the real live-run CAS, so the run goes terminal AFTER the
// handler's run read and BEFORE the bare arm's CAS (#4035).
type liveCASTerminalRepo struct {
	run.Repository
	to run.State
}

func (r liveCASTerminalRepo) TransitionStageFromLiveRun(ctx context.Context, id uuid.UUID, from, to run.StageState) (*run.Stage, error) {
	st, err := r.GetStage(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := r.TransitionRun(ctx, st.RunID, r.to); err != nil {
		return nil, err
	}
	inner, ok := r.Repository.(run.StageLiveRunCASTransitioner)
	if !ok {
		return nil, errors.New("wrapped repository lacks StageLiveRunCASTransitioner")
	}
	return inner.TransitionStageFromLiveRun(ctx, id, from, to)
}

// TestHostDispatch_RunTerminalDuringBareCASRefused: on an ungrouped stage (nil
// concurrency store) a run that goes terminal between the marker's run read
// and the bare CAS is refused with the pre-read's 409 dispatch_not_admissible
// naming run_state, and the stage reads back untouched (#4035).
func TestHostDispatch_RunTerminalDuringBareCASRefused(t *testing.T) {
	for _, terminal := range []run.State{run.StateCancelled, run.StateFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			f := newSCPG(t, nil)
			f.srv = New(Config{Addr: "127.0.0.1:0", RunRepo: liveCASTerminalRepo{Repository: f.repo, to: terminal}, AuditRepo: f.audit})
			a := f.impl()
			w := f.mark(a, hostBody("h1"))
			if w.Code != http.StatusConflict ||
				!strings.Contains(w.Body.String(), `"dispatch_not_admissible"`) ||
				!strings.Contains(w.Body.String(), `"run_state":"`+string(terminal)+`"`) {
				t.Fatalf("marker = %d %s, want 409 dispatch_not_admissible with run_state %s", w.Code, w.Body.String(), terminal)
			}
			got, err := f.repo.GetStage(context.Background(), a.ID)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if got.State != run.StageStateAwaitingHostDispatch || got.DispatchedAt != nil {
				t.Fatalf("stage = {state:%s dispatched_at:%v}, want awaiting_host_dispatch untouched", got.State, got.DispatchedAt)
			}
		})
	}
}

// ---- Post-deploy hold (E35.1 / #1598, ADR-053) ----

// deployHoldListErrRepo fails ListStagesForRun so the post-deploy hold's
// fail-closed read-error arm is isolated. Every other method (including the
// StageCASTransitioner capability) is the embedded fake's, so without the
// refusal the handler would proceed to the CAS and answer 200.
type deployHoldListErrRepo struct {
	*orchestratorRepo
	err error
}

func (r *deployHoldListErrRepo) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return nil, r.err
}

// deployHoldHostDispatchFixture seeds a run LOCKED to the local runner (so the
// runner_kind guard admits and cannot mask the hold) carrying a deploy stage at
// sequence 0 in deployState and an agent acceptance stage at sequence 1 in
// acceptanceState — a state the marker's switch ADMITS, so the hold is the only
// thing between the request and the CAS.
func deployHoldHostDispatchFixture(t *testing.T, deployState, acceptanceState run.StageState) (*orchestratorRepo, *auditFake, *run.Run, *run.Stage, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditFake()
	runRow := rr.seedRun()
	lockRunRunnerKind(rr, runRow.ID, run.RunnerKindLocal)
	deploy := rr.seedStage(runRow.ID, 0, deployState)
	deploy.Type = run.StageTypeDeploy
	acceptance := rr.seedStage(runRow.ID, 1, acceptanceState)
	acceptance.Type = run.StageTypeAcceptance
	return rr, au, runRow, deploy, acceptance
}

// TestHostDispatch_DeployHold_RefusesAndLeavesStageUnchanged pins the
// host-dispatch half of the post-deploy hold: a stage behind a deploy stage
// that has not SUCCEEDED is refused 409 dispatch_not_admissible naming the
// deploy, and the stage reads back in its original state (committed-state
// assertion, not error identity) with no acceptance spawn anchor written.
//
// The failed rows are the reachable window approval condition 1 names: the
// deploy is `failed` while the run is still `running`
// (ResolveDeploymentFromPollState commits the stage failure before the run
// advance), so the terminal-run guard does not refuse and only the hold does.
//
// Counterfactuals: (C5) deleting the hold's call site turns every row into a
// 200 transitioned with the stage read back `dispatched`; (C1) narrowing the
// predicate to a terminal-only check (`!s.State.IsTerminal()`) turns the
// failed and cancelled rows into 200s with the stage read back dispatched.
func TestHostDispatch_DeployHold_RefusesAndLeavesStageUnchanged(t *testing.T) {
	for _, tc := range []struct {
		deploy, acceptance run.StageState
	}{
		{run.StageStateAwaitingDeployApproval, run.StageStatePending},
		{run.StageStateDispatched, run.StageStatePending},
		{run.StageStateRunning, run.StageStatePending},
		{run.StageStateAwaitingDeployment, run.StageStatePending},
		{run.StageStateFailed, run.StageStatePending},
		{run.StageStateCancelled, run.StageStatePending},
	} {
		t.Run(string(tc.deploy)+"/"+string(tc.acceptance), func(t *testing.T) {
			rr, au, runRow, deploy, acceptance := deployHoldHostDispatchFixture(t, tc.deploy, tc.acceptance)
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

			w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			body := w.Body.String()
			for _, want := range []string{
				`"dispatch_not_admissible"`,
				`"reason":"` + hostDispatchReasonDeployNotSucceeded + `"`,
				`"deploy_stage_id":"` + deploy.ID.String() + `"`,
				`"deploy_state":"` + string(tc.deploy) + `"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %s: %s", want, body)
				}
			}
			cur, err := rr.GetStage(context.Background(), acceptance.ID)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if cur.State != tc.acceptance {
				t.Errorf("acceptance stage state = %q, want %q (unchanged by the refusal)", cur.State, tc.acceptance)
			}
			if got := acceptanceDispatchEntries(au, acceptance.ID); len(got) != 0 {
				t.Errorf("acceptance_dispatched entries = %d, want 0 (nothing spawned)", len(got))
			}
			if r, _ := rr.GetRun(context.Background(), runRow.ID); r.State != run.StateRunning {
				t.Errorf("run state = %q, want running (the hold, not the terminal-run guard, refused)", r.State)
			}
		})
	}
}

// TestHostDispatch_DeployHold_DeploySucceeded_Admits is the positive twin: once
// the earlier deploy SUCCEEDED the same acceptance stage is admitted and
// transitions to dispatched.
func TestHostDispatch_DeployHold_DeploySucceeded_Admits(t *testing.T) {
	for _, accState := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
		t.Run(string(accState), func(t *testing.T) {
			rr, au, runRow, _, acceptance := deployHoldHostDispatchFixture(t, run.StageStateSucceeded, accState)
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

			w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
				t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
			}
			cur, _ := rr.GetStage(context.Background(), acceptance.ID)
			if cur.State != run.StageStateDispatched {
				t.Errorf("acceptance stage state = %q, want dispatched", cur.State)
			}
		})
	}
}

// TestHostDispatch_DeployHold_StageListError_500 pins the fail-closed read
// error: when the run's stages cannot be listed the marker answers 500
// dependency_check_failed and the stage stays untouched — never a silent admit.
//
// Counterfactual (C6): letting the error branch fall through to admit makes the
// handler proceed to the CAS and answer 200 with the stage read back dispatched.
func TestHostDispatch_DeployHold_StageListError_500(t *testing.T) {
	rr, au, runRow, _, acceptance := deployHoldHostDispatchFixture(t, run.StageStateSucceeded, run.StageStatePending)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: &deployHoldListErrRepo{orchestratorRepo: rr, err: errors.New("stage store down")}, AuditRepo: au})

	w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"dependency_check_failed"`) {
		t.Errorf("body missing dependency_check_failed: %s", w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), acceptance.ID)
	if cur.State != run.StageStatePending {
		t.Errorf("acceptance stage state = %q, want pending (no CAS on 500)", cur.State)
	}
}

// TestHostDispatch_DeployHold_SequenceZero_SkipsRead pins the sequence-0 skip:
// a first stage has nothing ahead of it, so the marker never lists the run's
// stages — a failing ListStagesForRun does not refuse it.
func TestHostDispatch_DeployHold_SequenceZero_SkipsRead(t *testing.T) {
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, run.StageStatePending)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: &deployHoldListErrRepo{orchestratorRepo: rr, err: errors.New("must not be read")}})

	w := postHostDispatch(t, s, runRow.ID, stage.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (sequence 0 skips the stage list):\n%s", w.Code, w.Body.String())
	}
}

// (C15) TestHostDispatch_DeployHold_AwaitingHostDispatch_RefusesBehindUnsucceededDeploy
// pins the E35.3 / #1600 widening: the post-deploy hold applies to BOTH
// admissible arms, so an acceptance stage parked at awaiting_host_dispatch
// behind a deploy that has not succeeded (failed, cancelled, or still in
// flight) is refused 409 dispatch_not_admissible / deploy_not_succeeded. The
// stage is RE-READ after the call (the control's effect is the absence of a
// committed transition): it is still awaiting_host_dispatch, with no
// acceptance spawn anchor written.
//
// Counterfactual: reverting the guard to the pending arm only lets the switch
// admit awaiting_host_dispatch, the CAS commits dispatched, and every row
// answers 200 with the stage read back dispatched.
func TestHostDispatch_DeployHold_AwaitingHostDispatch_RefusesBehindUnsucceededDeploy(t *testing.T) {
	for _, deployState := range []run.StageState{run.StageStateFailed, run.StageStateCancelled, run.StageStateAwaitingDeployment} {
		t.Run(string(deployState), func(t *testing.T) {
			rr, au, runRow, deploy, acceptance := deployHoldHostDispatchFixture(t, deployState, run.StageStateAwaitingHostDispatch)
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

			w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			body := w.Body.String()
			for _, want := range []string{
				`"dispatch_not_admissible"`,
				`"reason":"` + hostDispatchReasonDeployNotSucceeded + `"`,
				`"deploy_stage_id":"` + deploy.ID.String() + `"`,
				`"deploy_state":"` + string(deployState) + `"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %s: %s", want, body)
				}
			}
			cur, err := rr.GetStage(context.Background(), acceptance.ID)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if cur.State != run.StageStateAwaitingHostDispatch || cur.DispatchedAt != nil {
				t.Errorf("acceptance stage = {state:%s dispatched_at:%v}, want awaiting_host_dispatch untouched", cur.State, cur.DispatchedAt)
			}
			if got := acceptanceDispatchEntries(au, acceptance.ID); len(got) != 0 {
				t.Errorf("acceptance_dispatched entries = %d, want 0 (nothing spawned)", len(got))
			}
		})
	}
}

// TestHostDispatch_DeployHold_DispatchedArmStaysIdempotent pins the SCOPE of
// the E35.3 / #1600 widening: a dispatched stage keeps the idempotent 200
// {transitioned:false} even behind a failed deploy — the hold covers only the
// pending and awaiting_host_dispatch arms.
func TestHostDispatch_DeployHold_DispatchedArmStaysIdempotent(t *testing.T) {
	rr, au, runRow, _, acceptance := deployHoldHostDispatchFixture(t, run.StageStateFailed, run.StageStateDispatched)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

	w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want the idempotent 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:false dispatched", resp)
	}
}

// ---- Failed-stage-ahead refusal (#4426) ----

// failedAheadFixture seeds the parked-implement shape (#4426): a RUNNING run
// (so the terminal-run refusal cannot mask the new guard) locked to the local
// runner (the runner_kind guard admits) carrying plan (seq 1) succeeded,
// implement (seq 2) in implState, acceptance (agent, seq 3) in accState, and a
// human review (seq 4) pending. No deploy stage (the deploy hold is silent), no
// decomposition linkage (wave-order and decomposed-acceptance guards silent),
// and nil Concurrency / HostAdmissionHold — so failedStageAhead is the only
// refusal between the request and the CAS. implCategory is stamped on the
// implement stage only when it is failed.
func failedAheadFixture(t *testing.T, implState run.StageState, implCategory run.FailureCategory, accState run.StageState) (*orchestratorRepo, *auditFake, *run.Run, *run.Stage, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditFake()
	runRow := rr.seedRun()
	lockRunRunnerKind(rr, runRow.ID, run.RunnerKindLocal)
	rr.seedStage(runRow.ID, 1, run.StageStateSucceeded)
	impl := rr.seedStage(runRow.ID, 2, implState)
	impl.Type = run.StageTypeImplement
	if implState == run.StageStateFailed {
		cat := implCategory
		impl.FailureCategory = &cat
	}
	acceptance := rr.seedStage(runRow.ID, 3, accState)
	acceptance.Type = run.StageTypeAcceptance
	review := rr.seedStage(runRow.ID, 4, run.StageStatePending)
	review.Type = run.StageTypeReview
	review.ExecutorKind = run.ExecutorHuman
	return rr, au, runRow, impl, acceptance
}

// assertEarlierStageFailedRefusal asserts the 409 earlier_stage_failed body
// naming failed, and that target reads back in wantState with no acceptance
// spawn anchor and the run still running (committed state, not error
// identity: under a deleted guard the CAS would have committed dispatched).
func assertEarlierStageFailedRefusal(t *testing.T, w *httptest.ResponseRecorder, rr *orchestratorRepo, au *auditFake,
	runID uuid.UUID, target, failed *run.Stage, wantCategory string, wantState run.StageState) {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v (body %s)", err, w.Body.String())
	}
	if body.Error.Code != "dispatch_not_admissible" {
		t.Errorf("error code = %q, want dispatch_not_admissible (body %s)", body.Error.Code, w.Body.String())
	}
	for k, want := range map[string]string{
		"stage_id":          target.ID.String(),
		"reason":            hostDispatchReasonEarlierStageFailed,
		"failed_stage_id":   failed.ID.String(),
		"failed_stage_type": string(failed.Type),
		"failure_category":  wantCategory,
	} {
		if got, _ := body.Error.Details[k].(string); got != want {
			t.Errorf("details[%q] = %q, want %q (body %s)", k, got, want, w.Body.String())
		}
	}
	cur, err := rr.GetStage(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if cur.State != wantState || cur.DispatchedAt != nil {
		t.Errorf("target stage = {state:%s dispatched_at:%v}, want %s untouched", cur.State, cur.DispatchedAt, wantState)
	}
	if got := acceptanceDispatchEntries(au, target.ID); len(got) != 0 {
		t.Errorf("acceptance_dispatched entries = %d, want 0 (nothing spawned)", len(got))
	}
	if r, _ := rr.GetRun(context.Background(), runID); r.State != run.StateRunning {
		t.Errorf("run state = %q, want running (the failed-stage guard, not the terminal-run guard, refused)", r.State)
	}
}

// TestHostDispatch_FailedStageAhead_RefusesAndLeavesStageUnchanged (T-HD-1,
// #4426) pins the host-dispatch half of the implement park: a parked
// category-C implement failure leaves the run RUNNING, so the terminal-run
// refusal no longer protects the stages after it, and the marker must refuse
// a pending or awaiting_host_dispatch stage sequenced after a FAILED stage —
// 409 dispatch_not_admissible / earlier_stage_failed naming the failed stage —
// with the target read back unchanged. The idempotent dispatched arm stays
// unguarded (row 3), a succeeded implement admits (row 4), and a failed stage
// sequenced AFTER the target does not refuse (row 5).
//
// Counterfactual (CF-7): replacing `s.State == run.StageStateFailed` in
// failedStageAhead with a never-matching state turns rows 1 and 2 into 200
// transitioned:true with the target read back dispatched — the fixture
// isolates the guard as the only refusal in the path (see failedAheadFixture).
func TestHostDispatch_FailedStageAhead_RefusesAndLeavesStageUnchanged(t *testing.T) {
	for _, accState := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
		t.Run("refuses/"+string(accState), func(t *testing.T) {
			rr, au, runRow, impl, acceptance := failedAheadFixture(t, run.StageStateFailed, run.FailureC, accState)
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

			w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
			assertEarlierStageFailedRefusal(t, w, rr, au, runRow.ID, acceptance, impl, string(run.FailureC), accState)
		})
	}

	t.Run("dispatched arm stays idempotent", func(t *testing.T) {
		rr, au, runRow, _, acceptance := failedAheadFixture(t, run.StageStateFailed, run.FailureC, run.StageStateDispatched)
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

		w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want the idempotent 200:\n%s", w.Code, w.Body.String())
		}
		if resp := decodeHostDispatch(t, w); resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
			t.Errorf("resp = %+v, want transitioned:false dispatched", resp)
		}
	})

	t.Run("implement succeeded admits", func(t *testing.T) {
		rr, au, runRow, _, acceptance := failedAheadFixture(t, run.StageStateSucceeded, "", run.StageStatePending)
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

		w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
			t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
		}
		cur, _ := rr.GetStage(context.Background(), acceptance.ID)
		if cur.State != run.StageStateDispatched {
			t.Errorf("acceptance stage state = %q, want dispatched", cur.State)
		}
	})

	t.Run("failed stage after the target does not refuse", func(t *testing.T) {
		// The implement (seq 2) is the target, pending; the acceptance (seq 3)
		// AFTER it is failed. Only a stage sequenced BEFORE the target refuses.
		rr, au, runRow, impl, acceptance := failedAheadFixture(t, run.StageStatePending, "", run.StageStateFailed)
		cat := run.FailureC
		acceptance.FailureCategory = &cat
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

		w := postHostDispatch(t, s, runRow.ID, impl.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (a later failed stage is not ahead):\n%s", w.Code, w.Body.String())
		}
		if resp := decodeHostDispatch(t, w); !resp.Transitioned {
			t.Errorf("resp = %+v, want transitioned:true", resp)
		}
	})
}

// TestHostDispatch_FailedStageAhead_CategoryAgnostic pins approval condition
// C4: the refusal does not key on the failure category or the failed stage's
// type. The #4356 shape — a parked category-C ACCEPTANCE failure on a running
// run — refuses an agent stage sequenced after it the same way, and a
// non-C (category A) implement failure on a live run (a transient window
// before the run's advance) refuses too. A later non-terminal failed-stage
// shape must revisit failedStageAhead deliberately (its doc says so).
func TestHostDispatch_FailedStageAhead_CategoryAgnostic(t *testing.T) {
	t.Run("4356 acceptance park", func(t *testing.T) {
		rr, au, runRow, _, acceptance := failedAheadFixture(t, run.StageStateSucceeded, "", run.StageStateFailed)
		cat := run.FailureC
		acceptance.FailureCategory = &cat
		// An agent-executed stage after the parked acceptance (a feature_change
		// review is human and refused earlier by the executor guard, so the row
		// seeds an agent target to reach the failed-stage guard).
		target := rr.seedStage(runRow.ID, 5, run.StageStatePending)
		target.Type = run.StageTypeDeploy
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

		w := postHostDispatch(t, s, runRow.ID, target.ID, withHostDispatchOperator)
		assertEarlierStageFailedRefusal(t, w, rr, au, runRow.ID, target, acceptance, string(run.FailureC), run.StageStatePending)
	})

	t.Run("implement category A", func(t *testing.T) {
		rr, au, runRow, impl, acceptance := failedAheadFixture(t, run.StageStateFailed, run.FailureA, run.StageStatePending)
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

		w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
		assertEarlierStageFailedRefusal(t, w, rr, au, runRow.ID, acceptance, impl, string(run.FailureA), run.StageStatePending)
	})
}

// TestHostDispatch_FailedStageAhead_FailedDeployKeepsDeployReason pins the
// precedence between the two refusals sharing one stage-list read: a FAILED
// deploy ahead answers the post-deploy hold's deploy_not_succeeded, not
// earlier_stage_failed, so the existing deploy-hold contract is unchanged.
func TestHostDispatch_FailedStageAhead_FailedDeployKeepsDeployReason(t *testing.T) {
	rr, au, runRow, _, acceptance := deployHoldHostDispatchFixture(t, run.StageStateFailed, run.StageStatePending)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})

	w := postHostDispatch(t, s, runRow.ID, acceptance.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"reason":"`+hostDispatchReasonDeployNotSucceeded+`"`) {
		t.Errorf("body = %s, want reason %s (the deploy hold answers first)", w.Body.String(), hostDispatchReasonDeployNotSucceeded)
	}
}

// --- Decomposed-parent acceptance integration gate (#4080) ---

// accDispatchFixture is a decomposed PARENT (with a GitHub installation id and
// an orchestrator holding a GitHub client, so the gate is armed) whose plan,
// implement and review stages succeeded, whose acceptance stage sits in the
// given state, and which has two SUCCEEDED children a (slice 0) and b (slice 1).
// Nothing ELSE on the marker path refuses this stage: the wave-order and
// dependent-base guards are inert for a non-child run, the run is non-terminal,
// no deploy stage sits ahead, and an agent-executed acceptance stage is
// admissible — so with the gate absent the marker would CAS it to dispatched
// and append an acceptance_dispatched anchor.
type accDispatchFixture struct {
	s      *Server
	rr     *orchestratorRepo
	au     *auditCompleteAuditFake
	parent *run.Run
	a, b   *run.Run
	acc    *run.Stage
}

func seedAccDispatchFixture(t *testing.T, accState run.StageState) *accDispatchFixture {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditCompleteAuditFake()
	parent := rr.seedRun()
	inst := int64(42)
	parent.InstallationID = &inst
	for i, typ := range []run.StageType{run.StageTypePlan, run.StageTypeImplement, run.StageTypeReview} {
		st := rr.seedStage(parent.ID, i, run.StageStateSucceeded)
		st.Type = typ
	}
	acc := rr.seedStage(parent.ID, 3, accState)
	acc.Type = run.StageTypeAcceptance
	child := func(idx int) *run.Run {
		c := rr.seedRun()
		c.DecomposedFrom = &parent.ID
		i := idx
		c.SliceIndex = &i
		c.State = run.StateSucceeded
		return c
	}
	a, b := child(0), child(1)
	o := &orchestrator.Orchestrator{Runs: rr, GitHub: newConsolidateGitHub(), Audit: au}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, Orchestrator: o})
	o.ConsolidatedReview = nil
	return &accDispatchFixture{s: s, rr: rr, au: au, parent: parent, a: a, b: b, acc: acc}
}

// stageState reads the acceptance stage back from the repository — the gate's
// effect is COMMITTED STATE (a refusal that fired then rolled back would return
// a byte-identical error), so every refusal test asserts this too.
func (f *accDispatchFixture) stageState(t *testing.T) run.StageState {
	t.Helper()
	st, err := f.rr.GetStage(context.Background(), f.acc.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	return st.State
}

func (f *accDispatchFixture) anchors(t *testing.T) int {
	t.Helper()
	entries, err := f.au.ListForRunByCategory(context.Background(), f.parent.ID, CategoryAcceptanceDispatched)
	if err != nil {
		t.Fatalf("list acceptance_dispatched: %v", err)
	}
	return len(entries)
}

// TestHostDispatch_DecomposedParentAcceptance_PartialIntegration_Refuses409 is
// the #4080 done-means at the marker: the newest slices_integrated names only
// child a, so the acceptance stage must NOT be spawned onto a consolidated
// branch missing slice b.
//
// COUNTERFACTUAL: mutating guardDecomposedParentAcceptance's body to
// `return nil, nil`, or deleting only its call in handleHostDispatchStage,
// answers 200 transitioned with the stage dispatched and one anchor — every
// assertion below goes red.
func TestHostDispatch_DecomposedParentAcceptance_PartialIntegration_Refuses409(t *testing.T) {
	f := seedAccDispatchFixture(t, run.StageStateAwaitingHostDispatch)
	seedSlicesIntegrated(t, f.au, f.parent.ID, waveConsolidatedBranch, []string{f.a.ID.String()})

	w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
	if got := f.stageState(t); got != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage state = %q, want awaiting_host_dispatch — the refusal must commit NO state", got)
	}
	if n := f.anchors(t); n != 0 {
		t.Errorf("acceptance_dispatched anchors = %d, want 0 — no spawn was marked", n)
	}
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	code, details := decodeErrorDetails(t, w.Body.Bytes())
	if code != "acceptance_integration_incomplete" {
		t.Errorf("code = %q, want acceptance_integration_incomplete", code)
	}
	if got, _ := details["unintegrated_child_run_ids"].([]any); len(got) != 1 || got[0] != f.b.ID.String() {
		t.Errorf("unintegrated_child_run_ids = %v, want [%s]", details["unintegrated_child_run_ids"], f.b.ID)
	}
	if details["consolidated_branch"] != waveConsolidatedBranch || details["consolidated_branch_present"] != true {
		t.Errorf("details = %+v, want the newest entry's branch reported present", details)
	}
}

// TestHostDispatch_DecomposedParentAcceptance_FullIntegration_Admits is the
// paired admit: the same fixture with a newest entry covering BOTH children is
// transitioned and anchored exactly as a non-decomposed acceptance stage is.
func TestHostDispatch_DecomposedParentAcceptance_FullIntegration_Admits(t *testing.T) {
	f := seedAccDispatchFixture(t, run.StageStateAwaitingHostDispatch)
	seedSlicesIntegrated(t, f.au, f.parent.ID, waveConsolidatedBranch, []string{f.a.ID.String(), f.b.ID.String()})

	w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned {
		t.Error("transitioned = false, want true")
	}
	if got := f.stageState(t); got != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched", got)
	}
	if n := f.anchors(t); n != 1 {
		t.Errorf("acceptance_dispatched anchors = %d, want 1", n)
	}
}

// TestHostDispatch_DecomposedParentAcceptance_AlreadyDispatched_Refuses pins
// that the gate also covers the idempotent arm. Without the gate this
// answers 200 {transitioned:false} on a partial tree.
func TestHostDispatch_DecomposedParentAcceptance_AlreadyDispatched_Refuses(t *testing.T) {
	f := seedAccDispatchFixture(t, run.StageStateDispatched)
	seedSlicesIntegrated(t, f.au, f.parent.ID, waveConsolidatedBranch, []string{f.a.ID.String()})

	w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 on the idempotent arm too:\n%s", w.Code, w.Body.String())
	}
	if code := decodeError(t, w); code != "acceptance_integration_incomplete" {
		t.Errorf("code = %q, want acceptance_integration_incomplete", code)
	}
	if got := f.stageState(t); got != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched (unchanged)", got)
	}
}

// TestHostDispatch_DecomposedParentAcceptance_AuditReadError_500 pins the
// fail-closed read arm: a slices_integrated read error answers 500
// dependency_check_failed and commits nothing — never a silent admit.
func TestHostDispatch_DecomposedParentAcceptance_AuditReadError_500(t *testing.T) {
	f := seedAccDispatchFixture(t, run.StageStateAwaitingHostDispatch)
	f.s.cfg.AuditRepo = &slicesIntegratedErrAudit{auditCompleteAuditFake: f.au, err: errors.New("audit read boom")}

	w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if code := decodeError(t, w); code != "dependency_check_failed" {
		t.Errorf("code = %q, want dependency_check_failed", code)
	}
	if got := f.stageState(t); got != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage state = %q, want awaiting_host_dispatch (unchanged)", got)
	}
}

// TestHostDispatch_DecomposedParentAcceptance_NoIntegrationAuthority_Admits is
// approval condition C3 at the endpoint: a parent with no installation id is
// one integrateSlices graceful-skips, so no slices_integrated is ever written.
// The gate stands down and the acceptance stage dispatches exactly as before
// #4080 — even with NO integration record at all.
func TestHostDispatch_DecomposedParentAcceptance_NoIntegrationAuthority_Admits(t *testing.T) {
	f := seedAccDispatchFixture(t, run.StageStateAwaitingHostDispatch)
	f.parent.InstallationID = nil

	w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 — a deployment that cannot integrate must not be wedged (C3):\n%s", w.Code, w.Body.String())
	}
	if got := f.stageState(t); got != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched", got)
	}
}

// --- interim host memory hold (E85.11 / #4330) -------------------------------

// fakeAdmissionHold is a HostAdmissionHold that answers a fixed verdict for a
// fixed measured host and counts how often the marker consulted it.
type fakeAdmissionHold struct {
	mu     sync.Mutex
	held   bool
	reason string
	host   string
	calls  int
}

func (h *fakeAdmissionHold) Host() string { return h.host }

func (h *fakeAdmissionHold) Held(time.Time) (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	return h.held, h.reason
}

func (h *fakeAdmissionHold) consulted() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// hostDispatchHoldServer is hostDispatchServer with a HostAdmissionHold wired.
func hostDispatchHoldServer(t *testing.T, stageState run.StageState, hold HostAdmissionHold) (*Server, *orchestratorRepo, uuid.UUID, uuid.UUID) {
	t.Helper()
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 0, stageState)
	return New(Config{Addr: "127.0.0.1:0", RunRepo: rr, HostAdmissionHold: hold}), rr, runRow.ID, stage.ID
}

// TestHostDispatch_HostMemoryHold_RefusesBothAdmissibleArms (approval
// condition 4): a held hold refuses a NEW admission from BOTH admissible arms
// — pending AND awaiting_host_dispatch — with 409 host_memory_pressure
// carrying reason + retry, and COMMITS NOTHING: the re-read stage is still in
// its observed state (with the check deleted the CAS moves it to dispatched,
// so the committed state, not the error identity, is the evidence).
func TestHostDispatch_HostMemoryHold_RefusesBothAdmissibleArms(t *testing.T) {
	for _, st := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
		t.Run(string(st), func(t *testing.T) {
			hold := &fakeAdmissionHold{held: true, reason: "host memory pressure is critical: swap 98.0%"}
			s, rr, runID, stageID := hostDispatchHoldServer(t, st, hold)

			w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
			if w.Code != http.StatusConflict {
				t.Errorf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			var body struct {
				Error struct {
					Code    string         `json:"code"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v (%s)", err, w.Body.String())
			}
			if body.Error.Code != "host_memory_pressure" {
				t.Errorf("error code = %q, want host_memory_pressure:\n%s", body.Error.Code, w.Body.String())
			}
			if d := body.Error.Details; d["reason"] != hold.reason || d["retry"] != hostDispatchHoldRetry || d["state"] != string(st) {
				t.Errorf("details = %v, want reason %q, retry %q, state %s", d, hold.reason, hostDispatchHoldRetry, st)
			}
			cur, err := rr.GetStage(context.Background(), stageID)
			if err != nil {
				t.Fatalf("re-read stage: %v", err)
			}
			if cur.State != st {
				t.Errorf("committed state = %q, want %q: a held admission must commit no transition", cur.State, st)
			}
			if hold.consulted() != 1 {
				t.Errorf("hold consulted %d times, want 1", hold.consulted())
			}
		})
	}
}

// TestHostDispatch_HostMemoryHold_NotHeldAdmits: a wired hold that is not
// held admits exactly as before (the control half of the refusal case).
func TestHostDispatch_HostMemoryHold_NotHeldAdmits(t *testing.T) {
	hold := &fakeAdmissionHold{}
	s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	if cur, _ := rr.GetStage(context.Background(), stageID); cur.State != run.StageStateDispatched {
		t.Errorf("committed state = %q, want dispatched", cur.State)
	}
	if hold.consulted() != 1 {
		t.Errorf("hold consulted %d times, want 1", hold.consulted())
	}
}

// TestHostDispatch_HostMemoryHold_NilIsDefault: no hold wired (the default)
// admits; the Config field's zero value changes nothing.
func TestHostDispatch_HostMemoryHold_NilIsDefault(t *testing.T) {
	s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStatePending, nil)
	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if cur, _ := rr.GetStage(context.Background(), stageID); cur.State != run.StageStateDispatched {
		t.Errorf("committed state = %q, want dispatched", cur.State)
	}
}

// TestHostDispatch_HostMemoryHold_AlreadyDispatchedUntouched: a held hold
// is never consulted on an already-dispatched stage. No slot is acquired.
func TestHostDispatch_HostMemoryHold_AlreadyDispatchedUntouched(t *testing.T) {
	hold := &fakeAdmissionHold{held: true, reason: "critical"}
	s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateDispatched, hold)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want the idempotent 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:false dispatched", resp)
	}
	if cur, _ := rr.GetStage(context.Background(), stageID); cur.State != run.StageStateDispatched {
		t.Errorf("committed state = %q, want dispatched", cur.State)
	}
	if hold.consulted() != 0 {
		t.Errorf("hold consulted %d times on the idempotent arm, want 0", hold.consulted())
	}
}

// wantHeldForHost asserts a 409 host_memory_pressure naming measured and
// request, and that nothing was committed.
func wantHeldForHost(t *testing.T, w *httptest.ResponseRecorder, rr *orchestratorRepo, stageID uuid.UUID, measured, request, reason string) {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if body.Error.Code != "host_memory_pressure" {
		t.Errorf("error code = %q, want host_memory_pressure:\n%s", body.Error.Code, w.Body.String())
	}
	d := body.Error.Details
	if d["host"] != measured || d["request_host"] != request || d["reason"] != reason ||
		d["retry"] != hostDispatchHoldRetry || d["state"] != string(run.StageStateAwaitingHostDispatch) {
		t.Errorf("details = %v, want host %q, request_host %q, reason %q, retry and state", d, measured, request, reason)
	}
	if !strings.Contains(body.Error.Message, strconv.Quote(measured)) {
		t.Errorf("message = %q, want it to name the measured host %q", body.Error.Message, measured)
	}
	wantStageState(t, rr, stageID, run.StageStateAwaitingHostDispatch)
}

// wantStageState re-reads the committed stage state.
func wantStageState(t *testing.T, rr *orchestratorRepo, stageID uuid.UUID, want run.StageState) {
	t.Helper()
	cur, err := rr.GetStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("re-read stage: %v", err)
	}
	if cur.State != want {
		t.Errorf("committed state = %q, want %q", cur.State, want)
	}
}

// wantMarkerAdmitted asserts a transitioned 200 and the committed state.
func wantMarkerAdmitted(t *testing.T, w *httptest.ResponseRecorder, rr *orchestratorRepo, stageID uuid.UUID) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	} else if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	wantStageState(t, rr, stageID, run.StageStateDispatched)
}

// The held fixtures below wire NO slot store, so the marker reads the body
// only because the hold is wired (#5619).

func TestHostDispatch_HostMemoryHold_MeasuredHostHeld(t *testing.T) {
	hold := &fakeAdmissionHold{held: true, reason: "critical", host: "host-a"}
	s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)

	w := postHostDispatchBody(t, s, runID, stageID, `{"host":"host-a"}`, withHostDispatchOperator)
	wantHeldForHost(t, w, rr, stageID, "host-a", "host-a", "critical")
}

// TestHostDispatch_HostMemoryHold_OtherHostAdmitted: a marker for a host
// whose memory was not measured is admitted, and the admission under a held
// hold is WARN-logged.
func TestHostDispatch_HostMemoryHold_OtherHostAdmitted(t *testing.T) {
	hold := &fakeAdmissionHold{held: true, reason: "critical", host: "host-a"}
	s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)
	var logBuf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, nil))

	w := postHostDispatchBody(t, s, runID, stageID, `{"host":"host-b"}`, withHostDispatchOperator)
	wantMarkerAdmitted(t, w, rr, stageID)

	var found bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec["level"] != "WARN" || !strings.Contains(fmt.Sprint(rec["msg"]), "memory hold is held for another host") {
			continue
		}
		found = true
		for k, want := range map[string]string{
			"stage_id": stageID.String(), "run_id": runID.String(),
			"measured_host": "host-a", "request_host": "host-b", "reason": "critical",
		} {
			if rec[k] != want {
				t.Errorf("WARN %s = %v, want %q", k, rec[k], want)
			}
		}
	}
	if !found {
		t.Errorf("no WARN for a held hold admitting another host; log:\n%s", logBuf.String())
	}
}

// TestHostDispatch_HostMemoryHold_UnlabelledMarkerHeld: a marker naming no
// host cannot show it spawns elsewhere, so it is held (fail-closed).
func TestHostDispatch_HostMemoryHold_UnlabelledMarkerHeld(t *testing.T) {
	hold := &fakeAdmissionHold{held: true, reason: "critical", host: "host-a"}
	s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)

	w := postHostDispatch(t, s, runID, stageID, withHostDispatchOperator)
	wantHeldForHost(t, w, rr, stageID, "host-a", concurrency.UnknownHost, "critical")
}

// TestHostDispatch_HostMemoryHold_UnresolvedMeasuredHostHoldsEvery: with no
// resolved measured host there is nothing to compare a label with, so a held
// hold refuses every marker (fail-closed).
func TestHostDispatch_HostMemoryHold_UnresolvedMeasuredHostHoldsEvery(t *testing.T) {
	for _, measured := range []string{"", concurrency.UnknownHost} {
		for _, tc := range []struct{ body, request string }{
			{`{"host":"host-b"}`, "host-b"},
			{"", concurrency.UnknownHost},
		} {
			t.Run(fmt.Sprintf("measured=%q request=%s", measured, tc.request), func(t *testing.T) {
				hold := &fakeAdmissionHold{held: true, reason: "critical", host: measured}
				s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)

				w := postHostDispatchBody(t, s, runID, stageID, tc.body, withHostDispatchOperator)
				wantHeldForHost(t, w, rr, stageID, concurrency.UnknownHost, tc.request, "critical")
			})
		}
	}
}

// TestHostDispatch_HostMemoryHold_InvalidBodyRefused: the wired hold alone
// (no slot store) parses the body, so an invalid one answers 400 and leaves
// the stage untouched, held or not.
func TestHostDispatch_HostMemoryHold_InvalidBodyRefused(t *testing.T) {
	for _, body := range []string{`{"host":"a:b"}`, `{"nope":1}`} {
		t.Run(body, func(t *testing.T) {
			hold := &fakeAdmissionHold{host: "host-a"}
			s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)

			w := postHostDispatchBody(t, s, runID, stageID, body, withHostDispatchOperator)
			if w.Code != http.StatusBadRequest || decodeError(t, w) != "validation_failed" {
				t.Errorf("status = %d, want 400 validation_failed:\n%s", w.Code, w.Body.String())
			}
			wantStageState(t, rr, stageID, run.StageStateAwaitingHostDispatch)
		})
	}
}

// pressureProbe is an opsmonitor.Probe reporting one CRITICAL memory result.
type pressureProbe struct{}

func (pressureProbe) Name() string    { return "memory" }
func (pressureProbe) HostLocal() bool { return true }
func (pressureProbe) Check(context.Context) []opsmonitor.Result {
	return []opsmonitor.Result{{Probe: "memory", Status: opsmonitor.StatusFailing,
		Condition: opsmonitor.ConditionHostMemoryPressure, Subject: "host", Observed: "swap 98.0%", Critical: true}}
}

// TestHostDispatch_HostMemoryHold_OpsMonitorTickerEndToEnd crosses the
// boundary: a real opsmonitor hold turned held by a real ticker tick, read by
// the marker.
func TestHostDispatch_HostMemoryHold_OpsMonitorTickerEndToEnd(t *testing.T) {
	hold := opsmonitor.NewAdmissionHold("host-a")
	tk := &opsmonitor.Ticker{Probes: []opsmonitor.Probe{pressureProbe{}},
		Deployment: opsmonitor.DeploymentLocal, Hold: hold, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	tk.Tick(context.Background())
	held, reason := hold.Held(time.Now())
	if !held {
		t.Fatal("the ticker did not turn the hold held")
	}

	s, rr, runID, stageID := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)
	w := postHostDispatchBody(t, s, runID, stageID, `{"host":"host-a"}`, withHostDispatchOperator)
	wantHeldForHost(t, w, rr, stageID, "host-a", "host-a", reason)

	s2, rr2, runID2, stageID2 := hostDispatchHoldServer(t, run.StageStateAwaitingHostDispatch, hold)
	w2 := postHostDispatchBody(t, s2, runID2, stageID2, `{"host":"host-b"}`, withHostDispatchOperator)
	wantMarkerAdmitted(t, w2, rr2, stageID2)
}

// countingAdmitStore is a concurrency.Store that counts Admit calls and
// fails each one (so an admission that is reached answers 500).
type countingAdmitStore struct {
	errStore
	mu     sync.Mutex
	admits int
}

func (c *countingAdmitStore) Admit(ctx context.Context, req concurrency.Request) (concurrency.Admission, error) {
	c.mu.Lock()
	c.admits++
	c.mu.Unlock()
	return c.errStore.Admit(ctx, req)
}

func (c *countingAdmitStore) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.admits
}

// TestHostDispatch_HostMemoryHold_PrecedesSlotAdmission: for a GROUPED stage
// (an implement stage with a slot store wired) a held hold refuses BEFORE the
// slot admission, so no queue row or slot can be committed — Admit is never
// called. The not-held control proves the fixture reaches Admit, and a hold
// held for ANOTHER host reaches it too, from both admissible arms.
func TestHostDispatch_HostMemoryHold_PrecedesSlotAdmission(t *testing.T) {
	const waiting, pending = run.StageStateAwaitingHostDispatch, run.StageStatePending
	for _, tc := range []struct {
		name       string
		state      run.StageState
		held       bool
		measured   string
		body       string
		wantCode   int
		wantAdmits int
	}{
		{"held", waiting, true, "", "", http.StatusConflict, 0},
		{"not held", waiting, false, "", "", http.StatusInternalServerError, 1},
		{"held for another host", waiting, true, "host-a", `{"host":"host-b"}`, http.StatusInternalServerError, 1},
		{"held for another host, pending", pending, true, "host-a", `{"host":"host-b"}`, http.StatusInternalServerError, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := newOrchestratorRepo()
			runRow := rr.seedRun()
			stage := rr.seedStage(runRow.ID, 0, tc.state)
			stage.Type = run.StageTypeImplement
			store := &countingAdmitStore{}
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, Concurrency: store,
				HostAdmissionHold: &fakeAdmissionHold{held: tc.held, reason: "critical", host: tc.measured}})

			w := postHostDispatchBody(t, s, runRow.ID, stage.ID, tc.body, withHostDispatchOperator)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.wantCode, w.Body.String())
			}
			if got := store.count(); got != tc.wantAdmits {
				t.Errorf("slot Admit calls = %d, want %d", got, tc.wantAdmits)
			}
			if cur, _ := rr.GetStage(context.Background(), stage.ID); cur.State != tc.state {
				t.Errorf("committed state = %q, want %q", cur.State, tc.state)
			}
		})
	}
}

// --- #4811: the superseded merge-candidate pass refusal (the marker arm) ---
//
// Fake-backed over slice 0's newSupFixture: the implement stage carries live
// trigger A for supHeadOld (prior state succeeded, re-parking a review stage).

// decodeHostDispatchError returns a refusal's code and details.
func decodeHostDispatchError(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	return body.Error.Code, body.Error.Details
}

// assertSupersededRefusal checks the 409 merge_candidate_pass_superseded body.
func assertSupersededRefusal(t *testing.T, f *supFixture, w *httptest.ResponseRecorder, settled bool) map[string]any {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	code, d := decodeHostDispatchError(t, w)
	if code != "dispatch_not_admissible" || d["reason"] != hostDispatchReasonMergeCandidatePassSuperseded {
		t.Fatalf("code=%q details=%v, want dispatch_not_admissible / %s", code, d, hostDispatchReasonMergeCandidatePassSuperseded)
	}
	if d["stage_id"] != f.impl.ID.String() || d["trigger_sequence"] != float64(f.seqA) ||
		d["expected_head_sha"] != supHeadOld || d["superseding_head_sha"] != supHeadNew || d["settled"] != settled {
		t.Errorf("details = %v, want stage %s, trigger %d, %s -> %s, settled %v",
			d, f.impl.ID, f.seqA, supHeadOld, supHeadNew, settled)
	}
	return d
}

func TestHostDispatch_SupersededMergeCandidatePass_RefusesAndSettles(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow(CategoryOperatorCommitVouched, "vouched_sha", supHeadNew)
	swapSupersedeAdvance(t, f.impl.ID)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	if st := f.state(t, f.impl.ID); st == run.StageStateDispatched {
		t.Errorf("persisted state = %q: a superseded pass must never be marked dispatched", st)
	}
	d := assertSupersededRefusal(t, f, w, true)
	if d["superseding_category"] != CategoryOperatorCommitVouched || d["superseding_sequence"] != float64(chainLen(f.au)-1) {
		t.Errorf("details = %v, want superseded by the %s row", d, CategoryOperatorCommitVouched)
	}
	if _, ok := d["settle_step"]; ok {
		t.Errorf("details = %v, want no settle_step on a settled pass", d)
	}
	// The PERSISTED state: never dispatched, back at the trigger's prior gate.
	f.assertSettled(t, mergeCandidateSupersession{Superseded: true, Settled: true, Step: mergeCandidateSettled})
}

func TestHostDispatch_CurrentMergeCandidatePass_Admits(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	seqB := f.seedTriggerFor(supHeadNew)
	rec := swapSupersedeAdvance(t, f.impl.ID)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	if v := f.verdicts(t); len(v) != 0 {
		t.Errorf("merge_candidate_verified rows = %+v, want none", v)
	}
	if live := f.live(t); live == nil || live.sequence != seqB {
		t.Errorf("live = %+v, want B (%d)", live, seqB)
	}
	if calls, _ := rec.snapshot(); calls != 0 {
		t.Errorf("advance calls = %d, want 0", calls)
	}
}

func TestHostDispatch_SupersededMergeCandidatePass_ReadErrorFailsClosed(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	f.au.listByCategoryErrCategory = "fixup_pushed"
	before := chainLen(f.au)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	f.au.listByCategoryErrCategory = ""
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if code, _ := decodeHostDispatchError(t, w); code != "dependency_check_failed" {
		t.Errorf("code = %q, want dependency_check_failed", code)
	}
	if st := f.state(t, f.impl.ID); st != run.StageStateAwaitingHostDispatch {
		t.Errorf("state = %q, want untouched awaiting_host_dispatch", st)
	}
	if n := len(chainDelta(f.au, before)); n != 0 {
		t.Errorf("rows appended = %d, want 0", n)
	}
}

// TestHostDispatch_SupersededMergeCandidatePass_StageListErrorFailsClosed is
// R2: impl.Sequence = 0 skips the post-deploy hold's own stage-list read, so
// the supersede resolver's read is the only one in the path.
func TestHostDispatch_SupersededMergeCandidatePass_StageListErrorFailsClosed(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	f.repo.mu.Lock()
	f.impl.Sequence = 0
	f.repo.mu.Unlock()
	wrapper := &mcvStageListErrRepo{mcvRepo: f.repo, err: errors.New("injected stage list failure")}
	f.s.cfg.RunRepo = wrapper
	before := chainLen(f.au)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	f.s.cfg.RunRepo = f.repo
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if code, _ := decodeHostDispatchError(t, w); code != "dependency_check_failed" {
		t.Errorf("code = %q, want dependency_check_failed", code)
	}
	if wrapper.calls != 1 {
		t.Errorf("stage-list reads = %d, want exactly the resolver's 1", wrapper.calls)
	}
	if st := f.state(t, f.impl.ID); st != run.StageStateAwaitingHostDispatch {
		t.Errorf("state = %q, want untouched awaiting_host_dispatch", st)
	}
	if n := len(chainDelta(f.au, before)); n != 0 {
		t.Errorf("rows appended = %d, want 0", n)
	}
}

// TestHostDispatch_SupersededMergeCandidatePass_SettleTimeReadErrorFailsClosed
// is approval condition D3: detection reads the trigger chain fine, then the
// settle's own trigger resolve fails. The marker answers 500, never 409 or 200.
func TestHostDispatch_SupersededMergeCandidatePass_SettleTimeReadErrorFailsClosed(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	wrap := &nthListErrAudit{auditFake: f.au, category: CategoryStageMergeCandidateVerifyTriggered, failOn: 2}
	f.s.cfg.AuditRepo = wrap
	rec := swapSupersedeAdvance(t, f.impl.ID)
	before := chainLen(f.au)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	f.s.cfg.AuditRepo = f.au
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if code, _ := decodeHostDispatchError(t, w); code != "dependency_check_failed" {
		t.Errorf("code = %q, want dependency_check_failed", code)
	}
	if wrap.calls < 2 {
		t.Errorf("trigger reads = %d, want detection (1) then the failing settle read (2)", wrap.calls)
	}
	if st := f.state(t, f.impl.ID); st != run.StageStateAwaitingHostDispatch {
		t.Errorf("state = %q, want untouched awaiting_host_dispatch", st)
	}
	if n := len(chainDelta(f.au, before)); n != 0 {
		t.Errorf("rows appended = %d, want 0", n)
	}
	if calls, _ := rec.snapshot(); calls != 0 {
		t.Errorf("advance calls = %d, want 0", calls)
	}
}

func TestHostDispatch_SupersededMergeCandidatePass_SettleRecordFails(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	f.au.appendErr = errors.New("injected append failure")
	rec := swapSupersedeAdvance(t, f.impl.ID)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	f.au.appendErr = nil
	d := assertSupersededRefusal(t, f, w, false)
	if d["settle_step"] != "record_failed" {
		t.Errorf("settle_step = %v, want record_failed", d["settle_step"])
	}
	if st := f.state(t, f.impl.ID); st != run.StageStateAwaitingHostDispatch {
		t.Errorf("state = %q, want untouched awaiting_host_dispatch", st)
	}
	if live := f.live(t); live == nil || live.sequence != f.seqA {
		t.Errorf("live = %+v, want trigger A still live", live)
	}
	if calls, _ := rec.snapshot(); calls != 0 {
		t.Errorf("advance calls = %d, want 0", calls)
	}
}

// TestHostDispatch_SupersededMergeCandidatePass_AdvanceCondition is approval
// condition D4 on the marker arm: restore_failed advances (the failure path
// stays in force), before_restore_failed does not and names left_state.
func TestHostDispatch_SupersededMergeCandidatePass_AdvanceCondition(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refuseTo run.StageState
		step     string
		left     run.StageState
		calls    int
	}{
		{"restore_failed advances", run.StageStateSucceeded, "restore_failed", "", 1},
		{"before_restore_failed does not", run.StageStateFailed, "before_restore_failed", run.StageStateRunning, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
			f.headRow("fixup_pushed", "head_sha", supHeadNew)
			rec := swapSupersedeAdvance(t, f.impl.ID)
			f.repo.refuseTo = tc.refuseTo
			w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
			f.repo.refuseTo = ""
			d := assertSupersededRefusal(t, f, w, false)
			if d["settle_step"] != tc.step {
				t.Errorf("settle_step = %v, want %s", d["settle_step"], tc.step)
			}
			if left, ok := d["left_state"]; (tc.left == "") == ok || (ok && left != string(tc.left)) {
				t.Errorf("left_state = %v (present %v), want %q", left, ok, tc.left)
			}
			if calls, probes := rec.snapshot(); calls != tc.calls || (calls == 1 && !probes[0]) {
				t.Errorf("advance calls = %d (probes %v), want %d outside the fence", calls, probes, tc.calls)
			}
		})
	}
}

func TestHostDispatch_MalformedMergeCandidateTrigger_Admits(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	id := f.impl.ID
	f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, mergeCandidateVerifyTrigger{
		Branch: mcvBranch, BaseRef: mcvBaseRef, ExpectedHeadSHA: supHeadOld,
		Cause: mergeCandidateCauseBaseAdvance, PriorState: string(run.StageStateSucceeded),
	})
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	before := chainLen(f.au)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a malformed trigger reads as no pass, R6):\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	if rows := chainDelta(f.au, before); len(rows) != 1 || rows[0].Category != "runner_kind_resolved" {
		t.Errorf("admission audit = %+v, want only the first host confirmation", rows)
	}
}

// TestHostDispatch_ConcurrentReplacementStaysDispatchable is R1 at the marker:
// a settle pinned to A that lost to replacement B writes nothing, and the
// marker then admits B.
func TestHostDispatch_ConcurrentReplacementStaysDispatchable(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	ctx := context.Background()
	stale, err := f.s.detectStaleMergeCandidatePass(ctx, f.runID, f.impl.ID, "")
	if err != nil || stale == nil || stale.TriggerSequence != f.seqA {
		t.Fatalf("detect = %+v, %v; want stale pinned to A", stale, err)
	}
	start, refusal := f.s.beginMergeCandidateVerifyPass(ctx, f.runID, mergeCandidateVerifyParams{
		Branch: mcvBranch, BaseRef: mcvBaseRef, HeadSHA: supHeadNew, Cause: mergeCandidateCauseFanIn,
	}, mergeCandidateSystemActor())
	if refusal != nil || !start.Triggered {
		t.Fatalf("begin = %+v, %+v; want replacement B", start, refusal)
	}
	seqB := int64(chainLen(f.au))
	if step, err := f.s.settleStaleMergeCandidatePass(ctx, f.runID, stale); err != nil || step != mergeCandidateSettleTriggerReplaced {
		t.Fatalf("settle = %s, %v; want trigger_replaced", mergeCandidateSettleStepName(step), err)
	}
	swapSupersedeAdvance(t, f.impl.ID)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:true dispatched", resp)
	}
	if v := f.verdicts(t); len(v) != 0 {
		t.Errorf("merge_candidate_verified rows = %+v, want zero", v)
	}
	if live := f.live(t); live == nil || live.sequence != seqB || live.payload.ExpectedHeadSHA != supHeadNew {
		t.Errorf("live = %+v, want B (%d) for %s", live, seqB, supHeadNew)
	}
}

func TestHostDispatch_SupersededMergeCandidatePass_AdvancesAfterUnlock(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	rec := swapSupersedeAdvance(t, f.impl.ID)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	assertSupersededRefusal(t, f, w, true)
	calls, probes := rec.snapshot()
	if calls != 1 {
		t.Fatalf("advance calls = %d, want 1", calls)
	}
	if !probes[0] {
		t.Error("the Advance hook could not take the stage's fence: it ran before the marker released it")
	}
}

// TestHostDispatch_SupersededMergeCandidatePass_NoOrchestrator is approval
// condition D2 on the marker: no Orchestrator, so no fence and no Advance; the
// pass still settles, the refusal is returned, and nothing panics.
func TestHostDispatch_SupersededMergeCandidatePass_NoOrchestrator(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	rec := swapSupersedeAdvance(t, f.impl.ID)
	f.s.cfg.Orchestrator = nil

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	assertSupersededRefusal(t, f, w, true)
	f.assertSettled(t, mergeCandidateSupersession{Superseded: true, Settled: true, Step: mergeCandidateSettled})
	if calls, _ := rec.snapshot(); calls != 0 {
		t.Errorf("advance calls = %d, want 0 with no Orchestrator", calls)
	}
}

func TestHostDispatch_SupersededMergeCandidatePass_DispatchedArmUnchanged(t *testing.T) {
	f := newSupFixture(t, run.StageStateDispatched)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	before := chainLen(f.au)

	w := postHostDispatch(t, f.s, f.runID, f.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want the idempotent 200:\n%s", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Errorf("resp = %+v, want transitioned:false dispatched", resp)
	}
	if rows := chainDelta(f.au, before); len(rows) != 1 || rows[0].Category != "runner_kind_resolved" {
		t.Errorf("admission audit = %+v, want only the first host confirmation", rows)
	}
}

// TestHostDispatch_SupersededMergeCandidatePass_NonImplementStageInert: the
// refusal reads nothing for a non-implement stage. The failing stage list is
// the probe (the plan stage is sequence 0, so the deploy hold skips its read).
func TestHostDispatch_SupersededMergeCandidatePass_NonImplementStageInert(t *testing.T) {
	f := newSupFixture(t, run.StageStateAwaitingHostDispatch)
	f.headRow("fixup_pushed", "head_sha", supHeadNew)
	planStage := f.repo.stagesFor(f.runID)[0]
	f.repo.mu.Lock()
	planStage.State = run.StageStatePending
	f.repo.mu.Unlock()
	if planStage.Type == run.StageTypeImplement || planStage.Sequence != 0 {
		t.Fatalf("precondition: stage 0 = %s seq %d, want a non-implement sequence-0 stage", planStage.Type, planStage.Sequence)
	}
	wrapper := &mcvStageListErrRepo{mcvRepo: f.repo, err: errors.New("injected stage list failure")}
	f.s.cfg.RunRepo = wrapper

	w := postHostDispatch(t, f.s, f.runID, planStage.ID, withHostDispatchOperator)
	f.s.cfg.RunRepo = f.repo
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if wrapper.calls != 0 {
		t.Errorf("stage-list reads = %d, want 0 for a non-implement stage", wrapper.calls)
	}
	if live := f.live(t); live == nil || live.sequence != f.seqA {
		t.Errorf("live = %+v, want the implement stage's trigger A untouched", live)
	}
}

// --- Decomposed-parent fan-in verify hold refusal (#4846) --------------------

// fivpHook is a test-local FanInVerifyGate: it answers a scripted answer or
// error and counts its calls. When inHook is set, its FIRST call signals it
// and blocks on release (the (g3) barrier).
type fivpHook struct {
	mu      sync.Mutex
	calls   int
	answer  orchestrator.FanInVerifyAnswer
	err     error
	inHook  chan struct{}
	release chan struct{}
}

func (h *fivpHook) FanInVerifySettled(context.Context, uuid.UUID, string, string) (orchestrator.FanInVerifyAnswer, error) {
	h.mu.Lock()
	h.calls++
	first := h.calls == 1
	h.mu.Unlock()
	if first && h.inHook != nil {
		close(h.inHook)
		<-h.release
	}
	return h.answer, h.err
}

func (h *fivpHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// fivpReview counts DispatchConsolidatedReview calls; the refusal must fire
// none (R7).
type fivpReview struct {
	mu sync.Mutex
	n  int
}

func (c *fivpReview) DispatchConsolidatedReview(context.Context, uuid.UUID, string, string) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

func (c *fivpReview) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// limitOneListRunsErrRepo fails only the Limit-1 children read (the hold's
// decomposedParentForAcceptance and the nil-Orchestrator arm), so the #4080
// guard's paginated children read before it still succeeds and the fixture
// isolates the fan-in hold's read error.
type limitOneListRunsErrRepo struct {
	*orchestratorRepo
	err error
}

func (r *limitOneListRunsErrRepo) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	if f.Limit == 1 {
		return nil, r.err
	}
	return r.orchestratorRepo.ListRuns(ctx, f)
}

// fivpFixture is the (g) fixture: the #4080 accDispatchFixture (a local
// top-level decomposed parent with two succeeded children, a GitHub client
// and an installation id) with a newest slices_integrated covering EVERY
// child so #4080 admits, a stamped consolidated PR, no deploy or failed stage
// ahead, and test-local hook and consolidated-review fakes on a real
// Orchestrator. With the #4846 refusal absent, a pending acceptance stage is
// CAS'd to dispatched.
type fivpFixture struct {
	*accDispatchFixture
	o      *orchestrator.Orchestrator
	hook   *fivpHook
	review *fivpReview
	impl   *run.Stage
}

func seedFanInVerifyPendingFixture(t *testing.T, accState run.StageState, answer orchestrator.FanInVerifyAnswer) *fivpFixture {
	t.Helper()
	f := seedAccDispatchFixture(t, accState)
	seedSlicesIntegrated(t, f.au, f.parent.ID, waveConsolidatedBranch, []string{f.a.ID.String(), f.b.ID.String()})
	prURL := "https://github.com/x/y/pull/7"
	f.rr.mu.Lock()
	f.parent.PullRequestURL = &prURL
	f.parent.RunnerKind = run.RunnerKindLocal
	f.parent.RunnerKindResolved = true
	f.rr.mu.Unlock()
	o := f.s.cfg.Orchestrator
	hook := &fivpHook{answer: answer}
	review := &fivpReview{}
	o.FanInVerify = hook
	o.ConsolidatedReview = review
	o.DefaultBranch = defaultbranch.Static("main")
	var impl *run.Stage
	for _, st := range f.rr.stagesByRunID[f.parent.ID] {
		if st.Type == run.StageTypeImplement {
			impl = st
		}
	}
	if impl == nil {
		t.Fatal("fixture has no implement stage")
	}
	return &fivpFixture{accDispatchFixture: f, o: o, hook: hook, review: review, impl: impl}
}

func (f *fivpFixture) appends() int {
	f.au.mu.Lock()
	defer f.au.mu.Unlock()
	return len(f.au.entries)
}

func (f *fivpFixture) unavailableRows(t *testing.T) int {
	t.Helper()
	rows, err := f.au.ListForRunByCategory(context.Background(), f.parent.ID, orchestrator.CategoryFanInVerifyUnavailable)
	if err != nil {
		t.Fatalf("list fan_in_verify_unavailable: %v", err)
	}
	return len(rows)
}

func (f *fivpFixture) state(t *testing.T, id uuid.UUID) run.StageState {
	t.Helper()
	st, err := f.rr.GetStage(context.Background(), id)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	return st.State
}

func (f *fivpFixture) setImplState(st run.StageState) {
	f.rr.mu.Lock()
	f.impl.State = st
	f.rr.mu.Unlock()
}

// fivpError decodes a 4xx/5xx envelope's code, message and details.
func fivpError(t *testing.T, w *httptest.ResponseRecorder) (code, message string, details map[string]any) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope %s: %v", w.Body.String(), err)
	}
	return env.Error.Code, env.Error.Message, env.Error.Details
}

const fivpHead = "consolhead4846"

// TestHostDispatch_DecomposedParentAcceptance_FanInVerifyPending is (g): the
// marker refuses a held PENDING decomposed-parent acceptance stage with 409
// fan_in_verify_pending, read-only, and admits every release.
//
// MECHANISM: the fixture clears every earlier guard (#4080 coverage, no deploy
// or failed stage ahead, the pending arm), so with the refusal absent the
// unsettled rows answer 200 and dispatch the stage (CF3). Widening the guard to
// awaiting_host_dispatch turns the awaiting row into a 409 (CF7).
func TestHostDispatch_DecomposedParentAcceptance_FanInVerifyPending(t *testing.T) {
	unsettled := orchestrator.FanInVerifyAnswer{HeadSHA: fivpHead}

	t.Run("pending_unsettled_implement_succeeded", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, unsettled)
		before, accBefore := f.appends(), *f.acc
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 fan_in_verify_pending:\n%s", w.Code, w.Body.String())
		}
		code, msg, details := fivpError(t, w)
		if code != "dispatch_not_admissible" || details["reason"] != hostDispatchReasonFanInVerifyPending {
			t.Errorf("code/reason = %q/%v, want dispatch_not_admissible/fan_in_verify_pending", code, details["reason"])
		}
		want := map[string]any{
			"stage_id": f.acc.ID.String(), "hold_cause": orchestrator.FanInHoldCauseUnsettled,
			"consolidated_branch": "fishhawk/run-" + f.parent.ID.String()[:8] + "-consolidated", "head_sha": fivpHead,
			"implement_stage_id": f.impl.ID.String(), "implement_state": string(run.StageStateSucceeded),
		}
		for k, v := range want {
			if details[k] != v {
				t.Errorf("details[%s] = %v, want %v", k, details[k], v)
			}
		}
		for _, verb := range []string{"fishhawk_rebase_run_branch", "fishhawk_rerun_review", "not_queued"} {
			if !strings.Contains(msg, verb) {
				t.Errorf("message must name %q: %q", verb, msg)
			}
		}
		st, _ := f.rr.GetStage(context.Background(), f.acc.ID)
		if !reflect.DeepEqual(*st, accBefore) {
			t.Errorf("acceptance stage changed under a refusal (no CAS allowed):\n got %+v\nwant %+v", *st, accBefore)
		}
		if n := f.appends() - before; n != 0 {
			t.Errorf("audit appends = %d, want 0 (the refusal records nothing)", n)
		}
		if n := f.review.count(); n != 0 {
			t.Errorf("DispatchConsolidatedReview calls = %d, want 0", n)
		}
		if n := f.hook.count(); n != 1 {
			t.Errorf("hook calls = %d, want exactly 1", n)
		}
	})

	t.Run("pending_unsettled_implement_reopened", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, unsettled)
		f.setImplState(run.StageStatePending)
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		_, msg, details := fivpError(t, w)
		if details["implement_state"] != string(run.StageStatePending) || !strings.Contains(msg, "dispatch the IMPLEMENT stage") {
			t.Errorf("implement_state %v / message %q, want pending and the implement-dispatch remedy", details["implement_state"], msg)
		}
		if got := f.state(t, f.impl.ID); got != run.StageStatePending {
			t.Errorf("implement state = %q, want pending (never parked by the refusal)", got)
		}
		if n := f.review.count(); n != 0 {
			t.Errorf("DispatchConsolidatedReview calls = %d, want 0", n)
		}
	})

	t.Run("pending_consolidated_pr_not_opened", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, unsettled)
		f.rr.mu.Lock()
		f.parent.PullRequestURL = nil
		f.rr.mu.Unlock()
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		_, msg, details := fivpError(t, w)
		if details["hold_cause"] != orchestrator.FanInHoldCauseConsolidatedPRNotOpened || !strings.Contains(msg, "fishhawk_cancel_run") {
			t.Errorf("hold_cause %v / message %q, want consolidated_pr_not_opened naming fishhawk_cancel_run", details["hold_cause"], msg)
		}
		if n := f.hook.count(); n != 0 {
			t.Errorf("hook calls = %d, want 0 (the PR-not-opened hold consults no hook)", n)
		}
	})

	t.Run("awaiting_host_dispatch_unsettled_admitted", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStateAwaitingHostDispatch, unsettled)
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (awaiting_host_dispatch is the R1 carve-out):\n%s", w.Code, w.Body.String())
		}
		if resp := decodeHostDispatch(t, w); !resp.Transitioned {
			t.Error("transitioned = false, want true")
		}
		if n := f.hook.count(); n != 0 {
			t.Errorf("hook calls = %d, want 0 on the awaiting_host_dispatch arm", n)
		}
	})

	t.Run("pending_settled_admitted", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, orchestrator.FanInVerifyAnswer{Settled: true, HeadSHA: fivpHead})
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if got := f.state(t, f.acc.ID); got != run.StageStateDispatched {
			t.Errorf("acceptance state = %q, want dispatched", got)
		}
		if n := f.unavailableRows(t); n != 0 {
			t.Errorf("fan_in_verify_unavailable rows = %d, want 0 on a verified release", n)
		}
	})

	forgeNotWired := orchestrator.FanInVerifyAnswer{Settled: true,
		UnavailableReason: orchestrator.FanInVerifyUnavailableForgeNotWired, UnavailableDetail: "github client not wired"}

	t.Run("pending_forge_not_wired_records_on_admit", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, forgeNotWired)
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if n := f.unavailableRows(t); n != 1 {
			t.Errorf("fan_in_verify_unavailable rows = %d, want exactly 1 on the admitted fail-open release", n)
		}
	})

	t.Run("released_then_refused_by_later_hold_records_nothing", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, forgeNotWired)
		f.s.cfg.HostAdmissionHold = &fakeAdmissionHold{held: true, reason: "memory critical"}
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusConflict || decodeError(t, w) != "host_memory_pressure" {
			t.Fatalf("status = %d, want 409 host_memory_pressure:\n%s", w.Code, w.Body.String())
		}
		if n := f.unavailableRows(t); n != 0 {
			t.Errorf("fan_in_verify_unavailable rows = %d, want 0: a request a later hold refuses was never admitted (C3)", n)
		}
		if got := f.state(t, f.acc.ID); got != run.StageStatePending {
			t.Errorf("acceptance state = %q, want pending", got)
		}
	})

	t.Run("hook_error_fails_closed", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, orchestrator.FanInVerifyAnswer{})
		f.hook.err = errors.New("compare boom")
		before := f.appends()
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
		}
		code, msg, _ := fivpError(t, w)
		if code != "dependency_check_failed" || !strings.Contains(msg, "fishhawk_dispatch_stage") {
			t.Errorf("code %q / message %q, want dependency_check_failed naming the dispatch remedy (C2)", code, msg)
		}
		if got := f.state(t, f.acc.ID); got != run.StageStatePending {
			t.Errorf("acceptance state = %q, want pending", got)
		}
		if n := f.appends() - before; n != 0 {
			t.Errorf("audit appends = %d, want 0", n)
		}
	})

	t.Run("children_read_error_fails_closed", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, unsettled)
		f.o.Runs = &limitOneListRunsErrRepo{orchestratorRepo: f.rr, err: errors.New("children read boom")}
		before := f.appends()
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusInternalServerError || decodeError(t, w) != "dependency_check_failed" {
			t.Fatalf("status = %d, want 500 dependency_check_failed (C5):\n%s", w.Code, w.Body.String())
		}
		if got := f.state(t, f.acc.ID); got != run.StageStatePending {
			t.Errorf("acceptance state = %q, want pending", got)
		}
		if n := f.appends() - before; n != 0 || f.hook.count() != 0 {
			t.Errorf("audit appends = %d, hook calls = %d, want 0 and 0", n, f.hook.count())
		}
	})

	t.Run("dispatched_arm_never_consults_hook", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStateDispatched, unsettled)
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK || f.hook.count() != 0 {
			t.Errorf("status = %d, hook calls = %d, want 200 idempotent and 0", w.Code, f.hook.count())
		}
	})

	t.Run("non_parent_never_consults_hook", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, unsettled)
		f.rr.mu.Lock()
		f.a.DecomposedFrom, f.b.DecomposedFrom = nil, nil
		f.rr.mu.Unlock()
		w := postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK || f.hook.count() != 0 {
			t.Errorf("status = %d, hook calls = %d, want 200 and 0", w.Code, f.hook.count())
		}
	})

	t.Run("non_acceptance_stage_never_consults_hook", func(t *testing.T) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, unsettled)
		f.setImplState(run.StageStatePending)
		w := postHostDispatch(t, f.s, f.parent.ID, f.impl.ID, withHostDispatchOperator)
		if w.Code != http.StatusOK || f.hook.count() != 0 {
			t.Errorf("status = %d, hook calls = %d, want 200 and 0:\n%s", w.Code, f.hook.count(), w.Body.String())
		}
	})

	nilOrch := func(t *testing.T, repoErr error) (*fivpFixture, *bytes.Buffer, *httptest.ResponseRecorder) {
		f := seedFanInVerifyPendingFixture(t, run.StageStatePending, unsettled)
		f.s.cfg.Orchestrator = nil
		if repoErr != nil {
			f.s.cfg.RunRepo = &limitOneListRunsErrRepo{orchestratorRepo: f.rr, err: repoErr}
		}
		var buf bytes.Buffer
		f.s.cfg.Logger = slog.New(slog.NewJSONHandler(&lockedWriter{w: &buf, mu: &sync.Mutex{}}, nil))
		return f, &buf, postHostDispatch(t, f.s, f.parent.ID, f.acc.ID, withHostDispatchOperator)
	}

	t.Run("nil_orchestrator_warns_and_admits", func(t *testing.T) {
		f, buf, w := nilOrch(t, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(buf.String(), "decomposed parent acceptance admitted with no fan-in verify hold: no orchestrator wired") ||
			!strings.Contains(buf.String(), f.acc.ID.String()) {
			t.Errorf("log = %s, want the no-orchestrator WARN naming the stage", buf.String())
		}
		if f.hook.count() != 0 {
			t.Errorf("hook calls = %d, want 0", f.hook.count())
		}
	})

	t.Run("nil_orchestrator_children_read_error_warns_and_admits", func(t *testing.T) {
		_, buf, w := nilOrch(t, errors.New("children read boom"))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (the nil-Orchestrator arm is WARN-and-admit):\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(buf.String(), "children read boom") {
			t.Errorf("log = %s, want the read-error WARN", buf.String())
		}
	})
}

// TestHostDispatch_DecomposedParentAcceptance_RefusalReadOnly_EndToEnd is (g2):
// the REAL *Server as both hooks (no fakes) on a stamped-PR parent whose
// consolidated head is unverified. The marker answers 409 fan_in_verify_pending
// and changes nothing: no audit row, no merge-candidate trigger, implement
// still succeeded, acceptance and review still pending, no review round.
func TestHostDispatch_DecomposedParentAcceptance_RefusalReadOnly_EndToEnd(t *testing.T) {
	f, acc := newFanInAcceptanceAheadFixture(t, fanInVerifySpec)
	prURL := "https://github.com/kuhlman-labs/example/pull/9"
	f.rr.mu.Lock()
	f.rr.runs[f.parent.ID].PullRequestURL = &prURL
	f.rr.mu.Unlock()
	f.s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: f.rr, Audit: f.au, Artifacts: f.s.cfg.ArtifactRepo,
		ConsolidatedReview: f.s, FanInVerify: f.s, DefaultBranch: defaultbranch.Static("main")}
	before := len(f.au.appended)

	w := postHostDispatch(t, f.s, f.parent.ID, acc.ID, withHostDispatchOperator)
	f.s.waitBackgroundReviews()
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if _, _, details := fivpError(t, w); details["reason"] != hostDispatchReasonFanInVerifyPending || details["head_sha"] != fanInHead {
		t.Errorf("details = %+v, want reason fan_in_verify_pending for head %s", details, fanInHead)
	}
	f.au.mu.Lock()
	after := len(f.au.appended)
	f.au.mu.Unlock()
	if after != before {
		t.Errorf("audit rows %d -> %d, want no new row (R7 read-only refusal)", before, after)
	}
	if n := len(mcvTriggerRows(f.au)); n != 0 {
		t.Errorf("stage_merge_candidate_verify_triggered rows = %d, want 0", n)
	}
	if got := f.state(f.impl.ID); got != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want succeeded", got)
	}
	if a, r := f.state(acc.ID), f.state(f.review.ID); a != run.StageStatePending || r != run.StageStatePending {
		t.Errorf("acceptance/review = %q/%q, want pending/pending", a, r)
	}
	if n := f.count("implement_review_started"); n != 0 {
		t.Errorf("implement_review_started = %d, want 0", n)
	}
}

// TestHostDispatch_DecomposedParentAcceptance_ConcurrentRefusalsReadOnly is
// (g3, R7): N concurrent refusals through the real handler are N identical
// reads that change nothing. DETERMINISTIC BARRIER: the wrapping handler
// signals each arrival before delegating, the hook's first call parks inside
// the admission lock until release, and the test releases only after all N
// requests are in flight.
//
// MECHANISM: re-adding a queued Advance after the refusal (CF8) makes each
// refusal's post-unlock Advance reach consolidateBeforeAcceptance. In
// acceptance_next that fires the counting ConsolidatedReview fake; in
// implement_reopened Advance parks the pending implement stage at
// awaiting_host_dispatch on the local runner.
func TestHostDispatch_DecomposedParentAcceptance_ConcurrentRefusalsReadOnly(t *testing.T) {
	const n = 3
	for _, tc := range []struct {
		name      string
		implState run.StageState
	}{
		{"acceptance_next", run.StageStateSucceeded},
		{"implement_reopened", run.StageStatePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedFanInVerifyPendingFixture(t, run.StageStatePending, orchestrator.FanInVerifyAnswer{HeadSHA: fivpHead})
			f.setImplState(tc.implState)
			f.hook.inHook = make(chan struct{})
			f.hook.release = make(chan struct{})
			snapshot := map[uuid.UUID]run.Stage{}
			f.rr.mu.Lock()
			for _, st := range f.rr.stagesByRunID[f.parent.ID] {
				snapshot[st.ID] = *st
			}
			f.rr.mu.Unlock()
			before := f.appends()

			arrived := make(chan struct{}, n)
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				arrived <- struct{}{}
				f.s.handleHostDispatchStage(w, withHostDispatchOperator(r))
			})
			start := make(chan struct{})
			codes := make([]int, n)
			bodies := make([]string, n)
			var wg sync.WaitGroup
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					req := httptest.NewRequest(http.MethodPost,
						"/v0/runs/"+f.parent.ID.String()+"/stages/"+f.acc.ID.String()+"/host-dispatch", nil)
					req.SetPathValue("run_id", f.parent.ID.String())
					req.SetPathValue("stage_id", f.acc.ID.String())
					w := httptest.NewRecorder()
					h.ServeHTTP(w, req)
					codes[i], bodies[i] = w.Code, w.Body.String()
				}(i)
			}
			close(start)
			for i := 0; i < n; i++ {
				<-arrived
			}
			<-f.hook.inHook
			close(f.hook.release)
			wg.Wait()
			f.s.waitBackgroundReviews()

			for i := 0; i < n; i++ {
				if codes[i] != http.StatusConflict || !strings.Contains(bodies[i], hostDispatchReasonFanInVerifyPending) {
					t.Errorf("request %d: status %d body %s, want 409 fan_in_verify_pending", i, codes[i], bodies[i])
				}
			}
			f.rr.mu.Lock()
			for _, st := range f.rr.stagesByRunID[f.parent.ID] {
				if !reflect.DeepEqual(*st, snapshot[st.ID]) {
					t.Errorf("stage %s (%s) changed: got state %q, want %q", st.ID, st.Type, st.State, snapshot[st.ID].State)
				}
				if st.State == run.StageStateAwaitingHostDispatch || st.State == run.StageStateDispatched {
					t.Errorf("stage %s (%s) is %q, want no stage parked or dispatched", st.ID, st.Type, st.State)
				}
			}
			f.rr.mu.Unlock()
			if c := f.hook.count(); c != n {
				t.Errorf("hook calls = %d, want exactly %d (one read per refusal)", c, n)
			}
			if c := f.review.count(); c != 0 {
				t.Errorf("DispatchConsolidatedReview calls = %d, want 0", c)
			}
			if c := f.appends() - before; c != 0 {
				t.Errorf("audit appends = %d, want 0", c)
			}
		})
	}
}
