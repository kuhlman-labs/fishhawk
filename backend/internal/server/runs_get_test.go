package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcpserver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/securityscan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

func TestGetRun_HappyPath(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)

	// Pre-seed a run by calling the repo directly.
	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.ID != got.ID {
		t.Errorf("ID = %s, want %s", resp.ID, got.ID)
	}
}

// TestGetRun_EchoesDrive asserts GET /v0/runs/{id} echoes the run's
// persisted drive flag (#1023) and that the field is always present
// on the wire (false for legacy / non-drive rows).
func TestGetRun_EchoesDrive(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)

	seeded, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	// The fake returns the stored pointer; stamp the flag directly to
	// model a row persisted with drive=true.
	seeded.Drive = true

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", seeded.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.Drive {
		t.Errorf("Drive = false, want true")
	}

	// A non-drive run still carries the field explicitly (no omitempty).
	plain, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", plain.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"drive":false`) {
		t.Errorf("body should carry an explicit drive:false: %s", w.Body.String())
	}
}

// TestGetRun_EchoesWorkingDir asserts GET /v0/runs/{id} projects the run's
// bound working_dir (E66.42 / #2482) onto the read surface — the other half of
// the create/read round-trip — and omits it (omitempty) for an unbound run.
func TestGetRun_EchoesWorkingDir(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)

	const wd = "/Users/dev/src/fishhawk"
	seeded, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI, RunnerKind: run.RunnerKindLocal,
		WorkingDir: wd,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", seeded.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.WorkingDir != wd {
		t.Errorf("WorkingDir = %q, want %q", resp.WorkingDir, wd)
	}

	// An unbound run omits the field (omitempty).
	plain, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", plain.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "working_dir") {
		t.Errorf("unbound run body should omit working_dir: %s", w.Body.String())
	}
}

// TestGetRun_EchoesPredictedRuntimeMinutes asserts GET /v0/runs/{id} projects
// the stamped predicted_runtime_minutes (E48.62 / #2489) onto the read surface,
// and omits it (omitempty) for an unstamped run.
//
// This is the WIRE-KEY assertion, not a struct-field one: the MCP client
// decodes this exact response body, and a json-tag typo on either side would
// pass every per-layer unit test while the feature silently read zero in
// production. So the raw body is searched for the literal key, not just the
// decoded field.
func TestGetRun_EchoesPredictedRuntimeMinutes(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)

	seeded, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	// The value is stamped at plan approval, not at create, so seed it
	// directly onto the row the read path returns.
	seeded.PredictedRuntimeMinutes = 115

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", seeded.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"predicted_runtime_minutes":115`) {
		t.Errorf("body missing the predicted_runtime_minutes wire key: %s", w.Body.String())
	}
	var resp runResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.PredictedRuntimeMinutes != 115 {
		t.Errorf("PredictedRuntimeMinutes = %d, want 115", resp.PredictedRuntimeMinutes)
	}

	// An unstamped run omits the field (omitempty) — the legacy / pre-approval
	// state the MCP derivation reads as zero and handles with its elapsed
	// fallback.
	plain, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", plain.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "predicted_runtime_minutes") {
		t.Errorf("unstamped run body should omit predicted_runtime_minutes: %s", w.Body.String())
	}
}

// TestGetRun_EchoesRunnerKindResolved asserts GET /v0/runs/{id} projects the
// run's runner_kind_resolved lock flag (#1346/#1348/#1355) onto the read
// surface, always present (false for legacy/un-resolved rows) so the
// host-dispatch guardrail can read it.
func TestGetRun_EchoesRunnerKindResolved(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)

	seeded, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	// The fake returns the stored pointer; stamp the lock flag directly to
	// model a row whose first signed runner self-report LOCKED runner_kind.
	seeded.RunnerKindResolved = true

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", seeded.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.RunnerKindResolved {
		t.Errorf("RunnerKindResolved = false, want true")
	}

	// An un-resolved run still carries the field explicitly (no omitempty).
	plain, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", plain.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"runner_kind_resolved":false`) {
		t.Errorf("body should carry an explicit runner_kind_resolved:false: %s", w.Body.String())
	}
}

// TestGetRun_LineageComplete asserts GET /v0/runs/{id} computes the
// E22.X / #1137 lineage_complete signal across solo and decomposed
// graphs: a terminal solo run is complete; a non-terminal run is not; a
// decomposition parent (or any of its children) is complete only when the
// root AND every child are terminal.
func TestGetRun_LineageComplete(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)

	get := func(id uuid.UUID) *bool {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", id), nil)
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp runResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp.LineageComplete
	}

	// Solo, non-terminal → false.
	solo, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
	})
	solo.State = run.StateRunning
	if lc := get(solo.ID); lc == nil || *lc {
		t.Errorf("solo running: lineage_complete = %v, want false", lc)
	}

	// Solo, terminal, no children → true.
	solo.State = run.StateSucceeded
	if lc := get(solo.ID); lc == nil || !*lc {
		t.Errorf("solo succeeded: lineage_complete = %v, want true", lc)
	}

	// Decomposition: a terminal parent with one terminal + one
	// non-terminal child is incomplete; the child read resolves the same
	// root via decomposed_from and agrees.
	parent, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
	})
	parent.State = run.StateSucceeded
	childDone := &run.Run{ID: uuid.New(), Repo: "x/y", DecomposedFrom: &parent.ID, State: run.StateSucceeded}
	childOpen := &run.Run{ID: uuid.New(), Repo: "x/y", DecomposedFrom: &parent.ID, State: run.StateRunning}
	repo.runs[childDone.ID] = childDone
	repo.runs[childOpen.ID] = childOpen

	if lc := get(parent.ID); lc == nil || *lc {
		t.Errorf("parent with open child: lineage_complete = %v, want false", lc)
	}
	if lc := get(childOpen.ID); lc == nil || *lc {
		t.Errorf("open child: lineage_complete = %v, want false", lc)
	}
	if lc := get(childDone.ID); lc == nil || *lc {
		t.Errorf("done child (sibling still open): lineage_complete = %v, want false", lc)
	}

	// Close the open child → the whole lineage is complete, read from
	// either the parent or a child.
	childOpen.State = run.StateFailed
	if lc := get(parent.ID); lc == nil || !*lc {
		t.Errorf("parent all-children-terminal: lineage_complete = %v, want true", lc)
	}
	if lc := get(childDone.ID); lc == nil || !*lc {
		t.Errorf("child all-siblings-terminal: lineage_complete = %v, want true", lc)
	}
}

// scanLimitRepo wraps fakeRepo to return a fixed slice of children from
// ListRuns, honoring the caller's Limit like the production repo's LIMIT
// clause. It exercises lineageComplete's #1181 scan-limit truncation guard
// at exactly the boundary, independent of fakeRepo's unfiltered ListRuns.
type scanLimitRepo struct {
	*fakeRepo
	children []*run.Run
}

func (r *scanLimitRepo) ListRuns(_ context.Context, fil run.ListRunsFilter) ([]*run.Run, error) {
	if fil.Limit > 0 && len(r.children) > fil.Limit {
		return r.children[:fil.Limit], nil
	}
	return r.children, nil
}

// TestLineageComplete_ChildScanTruncationGuard pins #1181 condition (3): at
// exactly lineageChildScanLimit returned children the page may have dropped a
// non-terminal child beyond the cap, so lineageComplete returns false (NOT
// nil) — the safe direction — even when every returned child is terminal; one
// under the limit the whole page is provably read and it returns true.
func TestLineageComplete_ChildScanTruncationGuard(t *testing.T) {
	rootRun := &run.Run{ID: uuid.New(), Repo: "x/y", State: run.StateSucceeded}
	makeTerminalChildren := func(n int) []*run.Run {
		kids := make([]*run.Run, n)
		for i := range kids {
			rootID := rootRun.ID
			kids[i] = &run.Run{ID: uuid.New(), Repo: "x/y", DecomposedFrom: &rootID, State: run.StateSucceeded}
		}
		return kids
	}

	// At the scan limit → truncation guard fires → false (not nil), despite
	// every returned child being terminal.
	atLimit := New(Config{Addr: "127.0.0.1:0", RunRepo: &scanLimitRepo{
		fakeRepo: newFakeRepo(), children: makeTerminalChildren(lineageChildScanLimit),
	}})
	if lc := atLimit.lineageComplete(context.Background(), rootRun); lc == nil || *lc {
		t.Errorf("at scan limit: lineage_complete = %v, want false (truncation guard)", lc)
	}

	// One under the limit → the page is provably complete → true.
	underLimit := New(Config{Addr: "127.0.0.1:0", RunRepo: &scanLimitRepo{
		fakeRepo: newFakeRepo(), children: makeTerminalChildren(lineageChildScanLimit - 1),
	}})
	if lc := underLimit.lineageComplete(context.Background(), rootRun); lc == nil || !*lc {
		t.Errorf("one under scan limit: lineage_complete = %v, want true", lc)
	}
}

// TestGetRun_SliceIndexAndDependsOn (E48.99 / #2546) asserts the single-run
// read surfaces slice_index (a pure row projection) AND slice_depends_on
// (resolved from the parent's approved plan) for a decomposed child, and omits
// both for a non-child run. The raw body is searched for the literal wire keys
// because the MCP client decodes this exact body — a json-tag typo would pass
// the struct-field assertion while decoding to nil in production.
func TestGetRun_SliceIndexAndDependsOn(t *testing.T) {
	s, rr, art := newGuardServer(t)
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	child := seedGuardChild(rr, parentID, 1, run.StateRunning)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", child.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"slice_index":1`) {
		t.Errorf("body missing slice_index wire key: %s", body)
	}
	if !strings.Contains(body, `"slice_depends_on":[0]`) {
		t.Errorf("body missing slice_depends_on wire key: %s", body)
	}
	var resp runResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.SliceIndex == nil || *resp.SliceIndex != 1 {
		t.Errorf("SliceIndex = %v, want 1", resp.SliceIndex)
	}
	if len(resp.SliceDependsOn) != 1 || resp.SliceDependsOn[0] != 0 {
		t.Errorf("SliceDependsOn = %v, want [0]", resp.SliceDependsOn)
	}

	// A non-decomposed run omits BOTH fields (omitempty).
	plain := rr.seedRun()
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", plain.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "slice_index") || strings.Contains(w.Body.String(), "slice_depends_on") {
		t.Errorf("non-child run body should omit slice fields: %s", w.Body.String())
	}
}

// TestGetRun_SliceDependsOn_BestEffortOmit: a plan-resolve failure omits
// slice_depends_on (best-effort) while the read still 200s and slice_index (off
// the row) is unaffected.
func TestGetRun_SliceDependsOn_BestEffortOmit(t *testing.T) {
	s, rr, art := newGuardServer(t)
	parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
	child := seedGuardChild(rr, parentID, 1, run.StateRunning)
	art.listErr = errors.New("artifact store down")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", child.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (best-effort):\n%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "slice_depends_on") {
		t.Errorf("slice_depends_on should be omitted on a resolve failure: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"slice_index":1`) {
		t.Errorf("slice_index (a row projection) should still surface: %s", w.Body.String())
	}
}

func TestGetRun_NotFound(t *testing.T) {
	s := newServer(t, newFakeRepo())
	id := uuid.New()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", id), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"run_not_found"`) {
		t.Errorf("body missing run_not_found code: %s", w.Body.String())
	}
}

func TestGetRun_BadUUID(t *testing.T) {
	s := newServer(t, newFakeRepo())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/not-a-uuid", nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestGetRun_RepoError(t *testing.T) {
	repo := newFakeRepo()
	repo.getErr = errors.New("connection lost")
	s := newServer(t, repo)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", uuid.New()), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

func TestGetRun_NilRepoConfigured(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", uuid.New()), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestRoundTrip_CreateThenGet(t *testing.T) {
	s := newServer(t, newFakeRepo())

	createBody := `{"repo":"x/y","workflow_id":"w","workflow_sha":"abc","trigger_source":"ui"}`
	wCreate := httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/v0/runs", strings.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	s.handleCreateRun(wCreate, withAuth(createReq))
	if wCreate.Code != http.StatusCreated {
		t.Fatalf("create status = %d:\n%s", wCreate.Code, wCreate.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(wCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	w2, body2 := requestPath(t, s, http.MethodGet, "/v0/runs/"+created.ID.String(), nil)
	if w2.Code != http.StatusOK {
		t.Fatalf("get status = %d:\n%s", w2.Code, body2)
	}
	var fetched runResponse
	if err := json.Unmarshal(body2, &fetched); err != nil {
		t.Fatal(err)
	}
	if fetched.ID != created.ID {
		t.Errorf("ID round-trip mismatch: %s vs %s", fetched.ID, created.ID)
	}
}

// requestPath is a tiny helper for round-tripping a raw body through
// the server and asserting status + decoded JSON.
func requestPath(t *testing.T, s *Server, method, path string, body any) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	s.Handler().ServeHTTP(w, req)
	return w, w.Body.Bytes()
}

// TestGetRun_SurfacesOpenConcerns (#964): the single-run read attaches
// the open-concern summary — count, by_state breakdown, and the stable
// IDs fixup's concern_ids addressing needs — listing OPEN concerns only.
func TestGetRun_SurfacesOpenConcerns(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	implStageID := uuid.New()
	open1 := seedConcernRow(t, cr, got.ID, implStageID, "implement", 10, "open concern A")
	open2 := seedConcernRow(t, cr, got.ID, uuid.New(), "plan", 5, "open plan concern")
	resolved := seedConcernRow(t, cr, got.ID, implStageID, "implement", 11, "already resolved")
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{resolved.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending: %v", err)
	}
	if _, err := cr.ApplyResolution(context.Background(), resolved.ID, concern.StateAddressed, "confirmed"); err != nil {
		t.Fatalf("ApplyResolution: %v", err)
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block missing:\n%s", w.Body.String())
	}
	if resp.Concerns.Open != 2 {
		t.Errorf("concerns.open = %d, want 2 (resolved concern excluded)", resp.Concerns.Open)
	}
	if resp.Concerns.ByState["raised"] != 2 {
		t.Errorf("by_state[raised] = %d, want 2", resp.Concerns.ByState["raised"])
	}
	// open_implement counts ONLY the implement-stage open concern (#3043); the
	// open plan-stage concern is excluded.
	if resp.Concerns.OpenImplement != 1 {
		t.Errorf("open_implement = %d, want 1 (implement-stage only; the plan concern is excluded)", resp.Concerns.OpenImplement)
	}
	ids := map[uuid.UUID]string{}
	for _, item := range resp.Concerns.Items {
		ids[item.ID] = item.StageKind
	}
	if ids[open1.ID] != "implement" || ids[open2.ID] != "plan" {
		t.Errorf("items = %+v, want stable IDs for both open concerns with their stage kinds", resp.Concerns.Items)
	}
	if _, present := ids[resolved.ID]; present {
		t.Error("resolved (addressed) concern must not be listed")
	}
}

// TestGetRun_ConcernsMatchGateViewOpenSet (#3043) is the issue's second
// acceptance criterion: the run-status concerns block's OPEN set equals the
// gate view's open[] for the same run, asserted across every concern state
// over ONE shared concern-store fixture. Seeds one concern per state
// (raised / addressed_pending / reopened = open; waived / deferred / addressed
// = settled) and asserts the id set of handleGetRun's concerns.items EQUALS the
// id set of handleGetRunGateView's open[], and that each settled row appears in
// the gate view's settled[] and in NEITHER open set.
func TestGetRun_ConcernsMatchGateViewOpenSet(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	au := newAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr, AuditRepo: au})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	implStageID := uuid.New()
	ctx := context.Background()

	// raised (open).
	raised := seedConcernRow(t, cr, got.ID, implStageID, "implement", 10, "raised concern")
	// addressed_pending (open).
	addrPending := seedConcernRow(t, cr, got.ID, implStageID, "implement", 11, "pending concern")
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{addrPending.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending: %v", err)
	}
	// reopened (open): raised -> addressed_pending -> reopened.
	reopened := seedConcernRow(t, cr, got.ID, implStageID, "implement", 12, "reopened concern")
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{reopened.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending(reopened): %v", err)
	}
	if _, err := cr.ApplyResolution(ctx, reopened.ID, concern.StateReopened, "re-review found drift"); err != nil {
		t.Fatalf("ApplyResolution(reopened): %v", err)
	}
	// waived (settled).
	waived := seedConcernRow(t, cr, got.ID, implStageID, "implement", 13, "waived concern")
	if _, err := cr.ApplyResolution(ctx, waived.ID, concern.StateWaived, "false positive"); err != nil {
		t.Fatalf("ApplyResolution(waived): %v", err)
	}
	// deferred (settled).
	deferred := seedConcernRow(t, cr, got.ID, implStageID, "implement", 14, "deferred concern")
	if _, err := cr.ApplyResolution(ctx, deferred.ID, concern.StateDeferred, "follow-up filed"); err != nil {
		t.Fatalf("ApplyResolution(deferred): %v", err)
	}
	// addressed (settled): raised -> addressed_pending -> addressed.
	addressed := seedConcernRow(t, cr, got.ID, implStageID, "implement", 15, "addressed concern")
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{addressed.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending(addressed): %v", err)
	}
	if _, err := cr.ApplyResolution(ctx, addressed.ID, concern.StateAddressed, "fixed"); err != nil {
		t.Fatalf("ApplyResolution(addressed): %v", err)
	}

	openIDs := map[uuid.UUID]bool{raised.ID: true, addrPending.ID: true, reopened.ID: true}
	settledIDs := map[uuid.UUID]bool{waived.ID: true, deferred.ID: true, addressed.ID: true}

	// Run-status concerns block.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("get run status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal run: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block absent:\n%s", w.Body.String())
	}
	runOpen := map[uuid.UUID]bool{}
	for _, it := range resp.Concerns.Items {
		runOpen[it.ID] = true
	}
	if resp.Concerns.Open != 3 || len(runOpen) != 3 {
		t.Errorf("run-status open = %d / items = %d, want 3/3", resp.Concerns.Open, len(runOpen))
	}
	// All three implement-stage open concerns count toward open_implement.
	if resp.Concerns.OpenImplement != 3 {
		t.Errorf("open_implement = %d, want 3", resp.Concerns.OpenImplement)
	}

	// Gate view (authorized read, invoked directly like the gateview tests).
	gvReq := httptest.NewRequest(http.MethodGet, "/v0/runs/"+got.ID.String()+"/gate-view", nil)
	gvReq.SetPathValue("run_id", got.ID.String())
	gvReq = injectIdentity(gvReq, Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{scopeGateViewRead}})
	gvW := httptest.NewRecorder()
	s.handleGetRunGateView(gvW, gvReq)
	if gvW.Code != http.StatusOK {
		t.Fatalf("gate-view = %d, want 200:\n%s", gvW.Code, gvW.Body.String())
	}
	var gv gateViewResponse
	if err := json.Unmarshal(gvW.Body.Bytes(), &gv); err != nil {
		t.Fatalf("unmarshal gate-view: %v", err)
	}
	gvOpen := map[uuid.UUID]bool{}
	for _, c := range gv.Open {
		gvOpen[c.ID] = true
	}
	gvSettled := map[uuid.UUID]bool{}
	for _, c := range gv.Settled {
		gvSettled[c.ID] = true
	}

	// The two open sets are EQUAL by construction.
	if !reflect.DeepEqual(runOpen, gvOpen) {
		t.Errorf("run-status open set %v != gate-view open set %v", runOpen, gvOpen)
	}
	if !reflect.DeepEqual(runOpen, openIDs) {
		t.Errorf("open set %v != expected %v", runOpen, openIDs)
	}
	// Every settled row appears in gate-view settled[] and in NEITHER open set.
	for id := range settledIDs {
		if !gvSettled[id] {
			t.Errorf("settled concern %s missing from gate-view settled[]", id)
		}
		if runOpen[id] || gvOpen[id] {
			t.Errorf("settled concern %s leaked into an open set", id)
		}
	}
}

// TestGetRun_SurfacesHasSuggestedPatch (#1165): the concerns block flags
// per item whether the reviewer attached a mechanical suggested_patch —
// true for a concern carrying one, false otherwise — without exposing the
// diff text itself.
func TestGetRun_SurfacesHasSuggestedPatch(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	implStageID := uuid.New()
	withPatch := seedConcernRow(t, cr, got.ID, implStageID, "implement", 10, "mechanical typo")
	// Stamp the stored row with a suggested_patch directly (the fix-up bundle
	// path that delivers it is a separate slice; here we assert the surface).
	withPatch.SuggestedPatch = "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n"
	withoutPatch := seedConcernRow(t, cr, got.ID, implStageID, "implement", 11, "needs judgement")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block missing:\n%s", w.Body.String())
	}
	flags := map[uuid.UUID]bool{}
	for _, item := range resp.Concerns.Items {
		flags[item.ID] = item.HasSuggestedPatch
	}
	if !flags[withPatch.ID] {
		t.Errorf("has_suggested_patch = false for the concern carrying a patch, want true")
	}
	if flags[withoutPatch.ID] {
		t.Errorf("has_suggested_patch = true for the patch-less concern, want false")
	}
	// The diff text itself must never appear on the wire (only the boolean).
	if strings.Contains(w.Body.String(), "+++ b/x.go") {
		t.Errorf("suggested_patch diff text leaked onto the concerns block:\n%s", w.Body.String())
	}
}

// TestGetRun_ZeroOpenConcernsPresentBlock (#3043): a SUCCESSFUL store read
// with zero open concerns now returns the block PRESENT (open:0, items:[]) —
// presence is authoritative, so present == read, and absent is reserved for
// UNAVAILABLE. Previously the block was omitted for a zero-open run, making
// "zero" and "unreadable" indistinguishable on the wire.
func TestGetRun_ZeroOpenConcernsPresentBlock(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})
	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block absent on a successful zero-open read; want present with open:0:\n%s", w.Body.String())
	}
	if resp.Concerns.Open != 0 || resp.Concerns.OpenImplement != 0 {
		t.Errorf("open = %d / open_implement = %d, want 0/0", resp.Concerns.Open, resp.Concerns.OpenImplement)
	}
	// items renders as [] (non-null) so a consumer can iterate without a nil guard.
	if resp.Concerns.Items == nil {
		t.Errorf("items = nil, want a non-nil empty slice")
	}
	if !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("wire items should be [] not null:\n%s", w.Body.String())
	}
}

// TestGetRun_NilConcernRepoOmitsBlock: with NO concern store wired the block
// is ABSENT — the unavailability signal (#3043). This is the distinction the
// zero-open case above depends on: absent means the store could not be read,
// never "zero".
func TestGetRun_NilConcernRepoOmitsBlock(t *testing.T) {
	repo := newFakeRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo}) // no ConcernRepo
	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var raw map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	if _, present := raw["concerns"]; present {
		t.Errorf("concerns key present with no concern store wired (should signal unavailable by absence):\n%s", w.Body.String())
	}
}

// TestGetRun_ConcernListFailureOmitsBlock: a concern-store failure is
// best-effort — the run read succeeds with the block omitted, never 500s.
func TestGetRun_ConcernListFailureOmitsBlock(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	cr.listErr = errors.New("store down")
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})
	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (best-effort):\n%s", w.Code, w.Body.String())
	}
	var raw map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	if _, present := raw["concerns"]; present {
		t.Error("concerns key present despite the store failure")
	}
}

// TestListRuns_OmitsConcernsBlock pins the binding clarification: the
// list endpoint never gains a per-row concern query — even when a run
// HAS open concerns, the list items carry no concerns key (read the
// single-run endpoint for the block).
func TestListRuns_OmitsConcernsBlock(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})
	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	seedConcernRow(t, cr, got.ID, uuid.New(), "implement", 10, "open concern")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs", nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	if _, present := resp.Items[0]["concerns"]; present {
		t.Error("list item carries a concerns key — the list path must stay free of the per-row concern query")
	}
}

// --- Drive read surfaces (#1023) ------------------------------------------

// seedAutoAdvance appends one run_auto_advanced entry to the audit
// fake's seeded history with the given sequence + timestamp.
func seedAutoAdvance(t *testing.T, au *auditFake, runID uuid.UUID, seq int64, ts time.Time, adv drive.Advance) {
	t.Helper()
	payload, err := json.Marshal(adv)
	if err != nil {
		t.Fatalf("marshal advance: %v", err)
	}
	rid := runID
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Sequence: seq, Category: drive.Category,
		Payload: payload, Timestamp: ts,
	})
}

// seedSecurityFindings seeds one implement_security_findings audit entry
// (#1096) carrying the given findings under the cross-slice "findings" key.
func seedSecurityFindings(t *testing.T, au *auditFake, runID uuid.UUID, seq int64, findings []securityscan.Finding) {
	t.Helper()
	payload, err := json.Marshal(securityFindingsAuditPayload{Findings: findings})
	if err != nil {
		t.Fatalf("marshal security findings: %v", err)
	}
	rid := runID
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Sequence: seq, Category: securityscan.AuditCategorySecurityFindings,
		Payload: payload, Timestamp: time.Now().UTC(),
	})
}

// seedFixupMarker appends a stage_fixup_triggered audit entry at the given
// sequence, so a securityscan entry seeded below it is floored out of the
// current window (#1096) — the post-fix-up clean path the real webhook writer
// records no clean marker for.
func seedFixupMarker(t *testing.T, au *auditFake, runID uuid.UUID, seq int64) {
	t.Helper()
	rid := runID
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Sequence: seq, Category: CategoryStageFixupTriggered,
		Payload: json.RawMessage(`{}`), Timestamp: time.Now().UTC(),
	})
}

// newSecurityGetServer wires a run repo + audit fake and seeds one run,
// returning the seeded row for mutation.
func newSecurityGetServer(t *testing.T) (*Server, *auditFake, *run.Run) {
	t.Helper()
	repo := newFakeRepo()
	au := newAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, AuditRepo: au})
	seeded, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return s, au, seeded
}

// TestGetRun_SurfacesSecurityFindings (#1096): the single-run read distills
// the newest implement_security_findings audit entry's findings onto the
// run response so a high-severity code-scanning finding surfaces at the
// review gate, not first at merge.
func TestGetRun_SurfacesSecurityFindings(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	seedSecurityFindings(t, au, seeded.ID, 5, []securityscan.Finding{
		{
			Number:      7,
			RuleID:      "go/sql-injection",
			Description: "Database query built from user-controlled sources",
			Severity:    securityscan.SeverityHigh,
			State:       "open",
			Path:        "pkg/bar/bar.go",
			StartLine:   42,
			HTMLURL:     "https://github.com/x/y/security/code-scanning/7",
		},
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if len(resp.SecurityFindings) != 1 {
		t.Fatalf("security_findings = %+v, want 1 entry", resp.SecurityFindings)
	}
	f := resp.SecurityFindings[0]
	if f.RuleID != "go/sql-injection" || f.Severity != securityscan.SeverityHigh ||
		f.Path != "pkg/bar/bar.go" || f.StartLine != 42 || f.Number != 7 {
		t.Errorf("security_findings[0] = %+v, want the seeded high-severity finding", f)
	}
	if _, ok := raw["security_findings"]; !ok {
		t.Errorf("body should carry security_findings: %v", raw)
	}
}

// TestGetRun_SecurityFindings_NewestWins pins the newest-entry-wins rule:
// a clean re-scan recorded AFTER a finding (higher sequence, empty findings)
// clears the surface — the gate-clearing behavior on the read side.
func TestGetRun_SecurityFindings_NewestWins(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	// Older scan: a high-severity finding.
	seedSecurityFindings(t, au, seeded.ID, 5, []securityscan.Finding{
		{Number: 7, RuleID: "go/sql-injection", Severity: securityscan.SeverityHigh, Path: "pkg/bar/bar.go"},
	})
	// Newer clean re-scan after a fix-up: no findings.
	seedSecurityFindings(t, au, seeded.ID, 9, nil)

	resp, raw := getRunResponse(t, s, seeded.ID)
	if len(resp.SecurityFindings) != 0 {
		t.Errorf("security_findings = %+v, want empty (newest clean re-scan wins)", resp.SecurityFindings)
	}
	if _, ok := raw["security_findings"]; ok {
		t.Errorf("clean re-scan should omit security_findings: %v", raw)
	}
}

// TestGetRun_SecurityFindings_ClearsAfterFixupFloor reproduces the real
// post-fix-up-clean writer path (#1096): a dirty scan is recorded (seq 5), then
// a fix-up is triggered (seq 9), and the clean re-scan records NOTHING — the
// webhook writer (codescanning.go recordSecurityScan) omits a clean marker
// above the floor. The surface must still omit the resolved finding by flooring
// on the latest stage_fixup_triggered, exactly as the merge gate does, instead
// of surfacing the stale pre-fix-up dirty entry (the writer/reader floor
// mismatch this fix-up closes).
func TestGetRun_SecurityFindings_ClearsAfterFixupFloor(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	seedSecurityFindings(t, au, seeded.ID, 5, []securityscan.Finding{
		{Number: 7, RuleID: "go/sql-injection", Severity: securityscan.SeverityHigh, Path: "pkg/bar/bar.go"},
	})
	seedFixupMarker(t, au, seeded.ID, 9)

	resp, raw := getRunResponse(t, s, seeded.ID)
	if len(resp.SecurityFindings) != 0 {
		t.Errorf("security_findings = %+v, want empty (finding floored below the fix-up marker)", resp.SecurityFindings)
	}
	if _, ok := raw["security_findings"]; ok {
		t.Errorf("post-fix-up clean re-scan should omit security_findings: %v", raw)
	}
}

// TestGetRun_SecurityFindings_DirtyReScanAboveFloorReblocks: a fresh dirty
// re-scan recorded ABOVE the fix-up floor must surface — the floor stales only
// pre-fix-up entries, not a genuine new finding after the fix-up.
func TestGetRun_SecurityFindings_DirtyReScanAboveFloorReblocks(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	seedSecurityFindings(t, au, seeded.ID, 5, []securityscan.Finding{
		{Number: 7, RuleID: "go/sql-injection", Severity: securityscan.SeverityHigh, Path: "pkg/bar/bar.go"},
	})
	seedFixupMarker(t, au, seeded.ID, 9)
	seedSecurityFindings(t, au, seeded.ID, 11, []securityscan.Finding{
		{Number: 9, RuleID: "go/path-injection", Severity: securityscan.SeverityHigh, Path: "pkg/baz/baz.go"},
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if len(resp.SecurityFindings) != 1 || resp.SecurityFindings[0].Number != 9 {
		t.Errorf("security_findings = %+v, want the post-fix-up finding #9", resp.SecurityFindings)
	}
	if _, ok := raw["security_findings"]; !ok {
		t.Errorf("dirty re-scan above the floor should surface security_findings: %v", raw)
	}
}

// TestGetRun_NoSecurityFindings_OmitsBlock: a run with no scan entry carries
// no security_findings field (additive — byte-identical to pre-#1096).
func TestGetRun_NoSecurityFindings_OmitsBlock(t *testing.T) {
	s, _, seeded := newSecurityGetServer(t)
	resp, raw := getRunResponse(t, s, seeded.ID)
	if resp.SecurityFindings != nil {
		t.Errorf("security_findings = %+v, want nil when no scan landed", resp.SecurityFindings)
	}
	if _, ok := raw["security_findings"]; ok {
		t.Errorf("no scan should omit security_findings: %v", raw)
	}
}

// TestGetRun_SecurityFindings_NoAuditRepoOmitsBlock: with no AuditRepo
// wired the field is omitted rather than the read panicking.
func TestGetRun_SecurityFindings_NoAuditRepoOmitsBlock(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo) // no AuditRepo
	seeded, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
	})
	resp, raw := getRunResponse(t, s, seeded.ID)
	if resp.SecurityFindings != nil {
		t.Errorf("security_findings = %+v, want nil with no audit repo", resp.SecurityFindings)
	}
	if _, ok := raw["security_findings"]; ok {
		t.Errorf("no audit repo should omit security_findings: %v", raw)
	}
}

// TestGetRun_SecurityFindings_ReadFailureOmitsBlock: a category-read error
// degrades to an omitted field (best-effort), never failing the run read.
func TestGetRun_SecurityFindings_ReadFailureOmitsBlock(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	au.listByCategoryErr = errors.New("boom")

	resp, raw := getRunResponse(t, s, seeded.ID)
	if resp.SecurityFindings != nil {
		t.Errorf("security_findings = %+v, want nil on read error", resp.SecurityFindings)
	}
	if _, ok := raw["security_findings"]; ok {
		t.Errorf("read error should omit security_findings: %v", raw)
	}
}

// TestGetRun_SecurityFindings_UndecodablePayloadOmitsBlock: a corrupt audit
// payload degrades to an omitted field rather than surfacing a half-decoded
// list.
func TestGetRun_SecurityFindings_UndecodablePayloadOmitsBlock(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	rid := seeded.ID
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Sequence: 5, Category: securityscan.AuditCategorySecurityFindings,
		Payload: json.RawMessage(`{"findings": "not-an-array"}`), Timestamp: time.Now().UTC(),
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if resp.SecurityFindings != nil {
		t.Errorf("security_findings = %+v, want nil on undecodable payload", resp.SecurityFindings)
	}
	if _, ok := raw["security_findings"]; ok {
		t.Errorf("undecodable payload should omit security_findings: %v", raw)
	}
}

// newDriveGetServer wires a run repo + audit fake server and seeds one
// drive-enabled running run, returning the seeded row for mutation.
func newDriveGetServer(t *testing.T) (*Server, *fakeRepo, *auditFake, *run.Run) {
	t.Helper()
	repo := newFakeRepo()
	au := newAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, AuditRepo: au})
	seeded, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	// The fake returns the stored pointer; stamp drive + running
	// directly to model the persisted row mid-run.
	seeded.Drive = true
	seeded.State = run.StateRunning
	return s, repo, au, seeded
}

// TestGetRun_Permissions_Declared is the run-status half of E53.5 / #2228's
// done-means (verification 6): GET /v0/runs/{id} literally carries the per-stage
// permissions block with enforced:false for a workflow declaring permissions.
func TestGetRun_Permissions_Declared(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": declaredPermissionsV2SpecYAML,
	})

	resp, raw := getRunResponse(t, s, runID)
	if len(resp.Permissions) != 1 {
		t.Fatalf("permissions = %+v, want exactly the implement entry", resp.Permissions)
	}
	e := resp.Permissions[0]
	if e.StageID != "implement" || e.Shell != "restricted" {
		t.Errorf("permissions[0] = %+v, want implement/restricted", e)
	}
	if len(e.Network) != 1 || e.Network[0] != "api.internal.example.com:8443" {
		t.Errorf("network = %v, want the declared host (normalized from permissions.network)", e.Network)
	}
	if len(e.Write) != 1 || e.Write[0] != "src/**/*.go" {
		t.Errorf("write = %v, want the declared glob", e.Write)
	}
	if e.Enforced {
		t.Error("implement-stage permissions enforced = true, want false (only an acceptance stage's network is enforced today)")
	}
	if !strings.Contains(e.Note, "#2133") {
		t.Errorf("note = %q, want it to name the enforcement tracker #2133", e.Note)
	}
	// Wire: the raw body literally carries the block with enforced:false.
	permsRaw, ok := raw["permissions"].([]any)
	if !ok || len(permsRaw) != 1 {
		t.Fatalf("raw permissions = %v, want a one-element array", raw["permissions"])
	}
	if enforced, _ := permsRaw[0].(map[string]any)["enforced"].(bool); enforced {
		t.Errorf("raw permissions[0].enforced = true, want false on the wire")
	}
}

// TestGetRun_Permissions_OmittedWhenNone is the byte-identical control
// (verification 10): a run whose spec declares no permissions/egress omits the
// permissions field entirely (nil + key absent).
func TestGetRun_Permissions_OmittedWhenNone(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": declaredAdvisoryV2SpecYAML,
	})
	resp, raw := getRunResponse(t, s, runID)
	if resp.Permissions != nil {
		t.Errorf("permissions = %+v, want nil (no stage declares a block)", resp.Permissions)
	}
	if _, present := raw["permissions"]; present {
		t.Errorf("permissions key present in raw body, want omitted: %v", raw)
	}
}

func getRunResponse(t *testing.T, s *Server, runID uuid.UUID) (runResponse, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", runID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var raw map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	return resp, raw
}

// TestGetRun_Drive_SurfacesAutoAdvancedAndNextAction is the read-side
// happy path (#1023): the auto_advanced list distills every
// run_auto_advanced entry oldest-first, next_action comes from the most
// recent entry, and the derived awaiting_merge presentation status
// appears when the latest rule is checks_green_awaiting_merge on a
// non-terminal run with an open PR.
func TestGetRun_Drive_SurfacesAutoAdvancedAndNextAction(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	t0 := time.Now().UTC().Add(-10 * time.Minute)
	seedAutoAdvance(t, au, seeded.ID, 5, t0, drive.Advance{
		Rule: drive.RulePlanApprovedDispatch, From: "plan:approved", To: "implement:dispatched",
		Event: "plan gate approved",
	})
	seedAutoAdvance(t, au, seeded.ID, 9, t0.Add(8*time.Minute), drive.Advance{
		Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
		Event:      "review evidence terminal and required PR checks green",
		NextAction: &drive.NextAction{Action: "merge_pr", Detail: "review and merge the PR", PRURL: pr},
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if len(resp.AutoAdvanced) != 2 {
		t.Fatalf("auto_advanced = %+v, want 2 entries", resp.AutoAdvanced)
	}
	if resp.AutoAdvanced[0].Rule != string(drive.RulePlanApprovedDispatch) {
		t.Errorf("auto_advanced[0].rule = %q, want plan_approved_dispatch (oldest first)", resp.AutoAdvanced[0].Rule)
	}
	if resp.AutoAdvanced[1].Rule != string(drive.RuleChecksGreenAwaitingMerge) ||
		resp.AutoAdvanced[1].From != "review:awaiting_approval" || resp.AutoAdvanced[1].To != "awaiting_merge" {
		t.Errorf("auto_advanced[1] = %+v, want the checks_green transition", resp.AutoAdvanced[1])
	}
	if resp.AutoAdvanced[1].Timestamp.IsZero() {
		t.Error("auto_advanced[1].ts is zero, want the audit entry timestamp")
	}
	if resp.NextAction == nil || resp.NextAction.Action != "merge_pr" || resp.NextAction.PRURL != pr {
		t.Errorf("next_action = %+v, want merge_pr with the PR URL", resp.NextAction)
	}
	if resp.DerivedStatus != "awaiting_merge" {
		t.Errorf("derived_status = %q, want awaiting_merge", resp.DerivedStatus)
	}
}

// TestGetRun_Drive_SurfacesQualifiedNextActionDetail pins the distillation
// boundary (#2487, binding condition 2): the read path through
// getRunResponse must surface the merge next_action.Detail BYTE-FOR-BYTE.
// The awaiting_merge qualification (a reviewer rejected, so the detail
// warns rather than reading as an all-clear) is the whole point of the
// change, and GET /v0/runs could silently drop or rewrite it while every
// stamp-side test still passed — this seals that gap on the real read path.
func TestGetRun_Drive_SurfacesQualifiedNextActionDetail(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	const qualifiedDetail = "all blocking gates resolved and required checks are green; 1 advisory reject (latest review round) outstanding — read them with fishhawk_get_gate_view, then merge, route a fix-up with fishhawk_fixup_stage, or waive with fishhawk_waive_concern"
	seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), drive.Advance{
		Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
		Event:      "review evidence terminal and required PR checks green",
		NextAction: &drive.NextAction{Action: "merge_pr", Detail: qualifiedDetail, PRURL: pr},
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if resp.NextAction == nil {
		t.Fatalf("next_action = nil, want the qualified merge next_action")
	}
	if resp.NextAction.Detail != qualifiedDetail {
		t.Errorf("next_action.detail = %q, want the qualified detail surfaced byte-for-byte", resp.NextAction.Detail)
	}
	if strings.Contains(resp.NextAction.Detail, "all gates resolved") {
		t.Errorf("next_action.detail = %q, must NOT collapse to the clean all-clear through distillation", resp.NextAction.Detail)
	}
}

// TestGetRun_Drive_TerminalRun_OmitsNextAction pins the staleness
// guard: a terminal run keeps its auto_advanced history but surfaces
// no next_action / derived_status — the recorded next step is history,
// not an instruction.
func TestGetRun_Drive_TerminalRun_OmitsNextAction(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr
	seeded.State = run.StateSucceeded

	seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), drive.Advance{
		Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
		NextAction: &drive.NextAction{Action: "merge_pr", PRURL: pr},
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if len(resp.AutoAdvanced) != 1 {
		t.Fatalf("auto_advanced = %+v, want the history preserved on a terminal run", resp.AutoAdvanced)
	}
	if _, present := raw["next_action"]; present {
		t.Error("next_action present on a terminal run")
	}
	if _, present := raw["derived_status"]; present {
		t.Error("derived_status present on a terminal run")
	}
}

// TestGetRun_Drive_NoPR_OmitsDerivedStatus: awaiting_merge requires an
// open PR on the row — the checks_green stamp alone is not enough.
func TestGetRun_Drive_NoPR_OmitsDerivedStatus(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), drive.Advance{
		Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
		NextAction: &drive.NextAction{Action: "merge_pr"},
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["derived_status"]; present {
		t.Error("derived_status present without a PR on the run row")
	}
	if resp.NextAction == nil {
		t.Error("next_action should still surface (it does not require the PR row stamp)")
	}
}

// TestGetRun_Drive_SupersededChecksGreen_OmitsDerivedStatus pins
// supersession: a fix-up re-park recorded AFTER checks_green means the
// run is no longer awaiting merge — only the LATEST entry derives the
// presentation status.
func TestGetRun_Drive_SupersededChecksGreen_OmitsDerivedStatus(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	t0 := time.Now().UTC().Add(-5 * time.Minute)
	seedAutoAdvance(t, au, seeded.ID, 5, t0, drive.Advance{
		Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
		NextAction: &drive.NextAction{Action: "merge_pr", PRURL: pr},
	})
	seedAutoAdvance(t, au, seeded.ID, 8, t0.Add(2*time.Minute), drive.Advance{
		Rule: drive.RuleFixupRereviewRepark, From: "review:awaiting_approval", To: "review:pending",
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["derived_status"]; present {
		t.Errorf("derived_status present though checks_green was superseded by a fix-up re-park: %+v", resp)
	}
	if len(resp.AutoAdvanced) != 2 {
		t.Errorf("auto_advanced = %+v, want both transitions listed", resp.AutoAdvanced)
	}
}

// TestGetRun_Drive_CIFailed_SurfacesDerivedStatus pins the negative
// mirror (#1045): when the latest run_auto_advanced rule is ci_failed on
// a non-terminal run with an open PR, derived_status is ci_failed.
func TestGetRun_Drive_CIFailed_SurfacesDerivedStatus(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), drive.Advance{
		Rule: drive.RuleCIFailed, From: "review:awaiting_approval", To: "ci_failed",
		Event:      "required PR checks red: ci_pass",
		NextAction: &drive.NextAction{Action: "classify_ci_failure", PRURL: pr},
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if resp.DerivedStatus != "ci_failed" {
		t.Errorf("derived_status = %q, want ci_failed", resp.DerivedStatus)
	}
	if resp.NextAction == nil || resp.NextAction.Action != "classify_ci_failure" {
		t.Errorf("next_action = %+v, want classify_ci_failure", resp.NextAction)
	}
}

// TestGetRun_Drive_CIFailedSuperseded_FlipsDerivedStatus pins both
// supersession directions on the ci_failed mirror: a later checks_green
// stamp after a ci_failed stamp flips derived_status to awaiting_merge —
// only the LATEST entry derives the presentation status, so a re-greened
// run no longer reads as ci_failed.
func TestGetRun_Drive_CIFailedSuperseded_FlipsDerivedStatus(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	t0 := time.Now().UTC().Add(-5 * time.Minute)
	seedAutoAdvance(t, au, seeded.ID, 5, t0, drive.Advance{
		Rule: drive.RuleCIFailed, From: "review:awaiting_approval", To: "ci_failed",
		NextAction: &drive.NextAction{Action: "classify_ci_failure", PRURL: pr},
	})
	seedAutoAdvance(t, au, seeded.ID, 8, t0.Add(2*time.Minute), drive.Advance{
		Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
		NextAction: &drive.NextAction{Action: "merge_pr", PRURL: pr},
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if resp.DerivedStatus != "awaiting_merge" {
		t.Errorf("derived_status = %q, want awaiting_merge (checks_green supersedes the earlier ci_failed)", resp.DerivedStatus)
	}
}

// TestGetRun_Drive_AcceptanceStates_SurfaceDerivedStatus pins the E31.17 /
// #1568 acceptance-gate presentation statuses: when the latest run_auto_advanced
// rule is an acceptance-gate rule on a non-terminal run with an open PR, the
// derived_status is the rule name itself, and the generic next_action carries
// through — and NEVER merge_pr.
func TestGetRun_Drive_AcceptanceStates_SurfaceDerivedStatus(t *testing.T) {
	cases := []struct {
		name       string
		rule       drive.Rule
		to         string
		nextAction string
	}{
		{"pending", drive.RuleAcceptancePending, "acceptance_pending", "await_acceptance"},
		{"outcome_unknown", drive.RuleAcceptanceOutcomeUnknown, "acceptance_settled_outcome_unknown", "read_acceptance_audit"},
		{"triage", drive.RuleAcceptanceTriage, "acceptance_triage", "read_acceptance_triage"},
		// E72.11 / #3447: the unshipped-verdict park surfaces as its rule name
		// with the read_acceptance_audit next_action, never merge_pr.
		{"verdict_unshipped", drive.RuleAcceptanceVerdictUnshipped, "acceptance_verdict_unshipped", "read_acceptance_audit"},
		// #4219: the decomposed-parent review-coverage hold surfaces as its
		// rule name with the rerun_review next_action, never merge_pr.
		{"review_coverage_incomplete", drive.RuleReviewCoverageIncomplete, "review_coverage_incomplete", "rerun_review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, au, seeded := newDriveGetServer(t)
			pr := "https://github.com/x/y/pull/7"
			seeded.PullRequestURL = &pr

			seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), drive.Advance{
				Rule: tc.rule, From: "review:awaiting_approval", To: tc.to,
				NextAction: &drive.NextAction{Action: tc.nextAction, PRURL: pr},
			})

			resp, _ := getRunResponse(t, s, seeded.ID)
			if resp.DerivedStatus != string(tc.rule) {
				t.Errorf("derived_status = %q, want %q", resp.DerivedStatus, tc.rule)
			}
			if resp.NextAction == nil || resp.NextAction.Action != tc.nextAction {
				t.Errorf("next_action = %+v, want %q", resp.NextAction, tc.nextAction)
			}
			if resp.NextAction != nil && resp.NextAction.Action == "merge_pr" {
				t.Error("acceptance-gate states must never surface merge_pr")
			}
		})
	}
}

// TestGetRun_Drive_AcceptancePendingSupersededByAwaitingMerge pins the
// pending->passed supersession: a later checks_green_awaiting_merge stamp (the
// acceptance passed) flips derived_status from acceptance_pending to
// awaiting_merge — only the LATEST entry derives the presentation status.
func TestGetRun_Drive_AcceptancePendingSupersededByAwaitingMerge(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	t0 := time.Now().UTC().Add(-5 * time.Minute)
	seedAutoAdvance(t, au, seeded.ID, 5, t0, drive.Advance{
		Rule: drive.RuleAcceptancePending, From: "review:awaiting_approval", To: "acceptance_pending",
		NextAction: &drive.NextAction{Action: "await_acceptance", PRURL: pr},
	})
	seedAutoAdvance(t, au, seeded.ID, 8, t0.Add(2*time.Minute), drive.Advance{
		Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
		NextAction: &drive.NextAction{Action: "merge_pr", PRURL: pr},
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if resp.DerivedStatus != "awaiting_merge" {
		t.Errorf("derived_status = %q, want awaiting_merge (checks_green supersedes acceptance_pending)", resp.DerivedStatus)
	}
}

// TestGetRun_Drive_AcceptancePendingRestampAfterRepark_DerivesAcceptancePending
// is the BINDING cross-boundary integration test (#2122). It models the exact
// regression sequence: a prior acceptance_pending stamp, a LATER
// fixup_rereview_repark (the fix-up re-park) that made derived_status stale, and
// the re-stamped acceptance_pending the observer now re-asserts on
// Engine.LatestRuleIs — sequenced HIGHEST so it is the latest entry. It derives
// derived_status through the REAL applyDriveSurfaces path (seed the entries and
// let sort-by-Sequence-take-last pick the winner; the field is NOT hand-set),
// so the observer->surface seam is genuinely exercised.
//
// SHARED SEAM: the asserted raw JSON "derived_status" field IS the value
// cmd/fishhawk-mcp/drive_run.go:427 reads (view.DerivedStatus ==
// derivedAcceptancePending) to key acceptancePendingDerived and DISPATCH the
// acceptance stage instead of parking review_gate_parked. This test, the
// observer re-stamp test (server_test.go
// TestObserveParkedReview_AcceptancePending_RestampsAfterFixupRepark), and the
// existing MCP test (drive_run_test.go
// TestDriveRun_DerivedAcceptancePending_DispatchesAcceptance) together cover the
// full repark -> re-stamp -> derived_status -> dispatch path.
func TestGetRun_Drive_AcceptancePendingRestampAfterRepark_DerivesAcceptancePending(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	t0 := time.Now().UTC().Add(-9 * time.Minute)
	// 1. Prior acceptance_pending stamp.
	seedAutoAdvance(t, au, seeded.ID, 5, t0, drive.Advance{
		Rule: drive.RuleAcceptancePending, From: "review:awaiting_approval", To: "acceptance_pending",
		NextAction: &drive.NextAction{Action: "await_acceptance", PRURL: pr},
	})
	// 2. Fix-up re-park supersedes it as the latest entry (the #2122 staleness).
	seedAutoAdvance(t, au, seeded.ID, 8, t0.Add(2*time.Minute), drive.Advance{
		Rule: drive.RuleFixupRereviewRepark, From: "review:awaiting_approval", To: "review:pending",
	})
	// 3. Observer re-asserts acceptance_pending (LatestRuleIs was false) — the
	// re-stamp, sequenced highest so applyDriveSurfaces derives it.
	seedAutoAdvance(t, au, seeded.ID, 12, t0.Add(5*time.Minute), drive.Advance{
		Rule: drive.RuleAcceptancePending, From: "review:awaiting_approval", To: "acceptance_pending",
		NextAction: &drive.NextAction{Action: "await_acceptance", PRURL: pr},
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	// Assert on the exact serialized field drive_run.go:427 reads.
	if got := raw["derived_status"]; got != "acceptance_pending" {
		t.Errorf("raw derived_status = %v, want acceptance_pending (the seam drive_run.go:427 reads)", got)
	}
	if resp.DerivedStatus != "acceptance_pending" {
		t.Errorf("derived_status = %q, want acceptance_pending after the repark re-stamp restored it", resp.DerivedStatus)
	}
	if resp.NextAction == nil || resp.NextAction.Action != "await_acceptance" {
		t.Errorf("next_action = %+v, want await_acceptance", resp.NextAction)
	}
}

// TestGetRun_Drive_CIRecoveredSupersedesCIFailed_OmitsDerivedStatus pins the
// read-model half of the #3414 recovery: a ci_failed stamp superseded by a
// LATER ci_recovered entry means the latest run_auto_advanced entry is
// ci_recovered, which is a RULE value with no derived_status mapping — so
// derived_status goes EMPTY (not ci_failed) and next_action is await_checks.
// Derived through the REAL applyDriveSurfaces path (seed the entries and let
// sort-by-Sequence-take-last pick the winner; the field is NOT hand-set), so
// the observer->surface seam is exercised. Also pins condition 5: the ci_recovered
// entry carries a deliberately NON-default To value, proving the surfaced posture
// (empty derived_status + await_checks next_action) comes from the rule and
// next_action, NOT from the To field.
func TestGetRun_Drive_CIRecoveredSupersedesCIFailed_OmitsDerivedStatus(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr

	t0 := time.Now().UTC().Add(-5 * time.Minute)
	// 1. The run parked ci_failed (would surface derived_status ci_failed alone).
	seedAutoAdvance(t, au, seeded.ID, 5, t0, drive.Advance{
		Rule: drive.RuleCIFailed, From: "review:awaiting_approval", To: "ci_failed",
		NextAction: &drive.NextAction{Action: "classify_ci_failure", PRURL: pr},
	})
	// 2. ci_recovered supersedes it as the latest entry. The To field is set to a
	// deliberately non-default value to prove derived_status/next_action do not key
	// on To (condition 5).
	seedAutoAdvance(t, au, seeded.ID, 8, t0.Add(2*time.Minute), drive.Advance{
		Rule: drive.RuleCIRecovered, From: "ci_failed", To: "review:already_approved_at_recovery",
		NextAction: &drive.NextAction{Action: "await_checks", PRURL: pr},
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["derived_status"]; present {
		t.Errorf("derived_status present (%v), want absent — ci_recovered is a rule value with no derived_status", raw["derived_status"])
	}
	if resp.DerivedStatus != "" {
		t.Errorf("derived_status = %q, want empty (ci_recovered supersedes ci_failed)", resp.DerivedStatus)
	}
	if resp.NextAction == nil || resp.NextAction.Action != "await_checks" {
		t.Errorf("next_action = %+v, want await_checks", resp.NextAction)
	}
}

// TestGetRun_DerivedStatusCICancelled is the done-means test for the shipped
// ci_cancelled derived_status value (#4706). It derives through the REAL
// applyDriveSurfaces path (seeded run_auto_advanced entries; the field is
// never hand-set) and pins the same guard as ci_failed:
//   - latest:    ci_cancelled is the latest stamp on a non-terminal run with
//     an open PR → derived_status ci_cancelled, next_action retrigger_ci.
//   - recovered: a LATER ci_recovered (From ci_cancelled) supersedes it →
//     derived_status absent, next_action await_checks.
//   - no_pr:     the same latest stamp with no PR on the row → absent.
//   - terminal:  the same latest stamp on a terminal run → absent.
func TestGetRun_DerivedStatusCICancelled(t *testing.T) {
	const pr = "https://github.com/x/y/pull/7"
	cancelled := drive.Advance{
		Rule: drive.RuleCICancelled, From: "review:awaiting_approval", To: "ci_cancelled",
		Event:      "required PR checks cancelled at current head abc123: ci_pass",
		NextAction: &drive.NextAction{Action: drive.NextActionRetriggerCI, Detail: "call fishhawk_retrigger_ci", PRURL: pr},
	}

	t.Run("latest", func(t *testing.T) {
		s, _, au, seeded := newDriveGetServer(t)
		prURL := pr
		seeded.PullRequestURL = &prURL
		seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), cancelled)

		resp, raw := getRunResponse(t, s, seeded.ID)
		if resp.DerivedStatus != "ci_cancelled" {
			t.Errorf("derived_status = %q (raw %v), want ci_cancelled", resp.DerivedStatus, raw["derived_status"])
		}
		if resp.NextAction == nil || resp.NextAction.Action != drive.NextActionRetriggerCI {
			t.Errorf("next_action = %+v, want %s", resp.NextAction, drive.NextActionRetriggerCI)
		}
	})

	t.Run("recovered", func(t *testing.T) {
		s, _, au, seeded := newDriveGetServer(t)
		prURL := pr
		seeded.PullRequestURL = &prURL
		t0 := time.Now().UTC().Add(-5 * time.Minute)
		seedAutoAdvance(t, au, seeded.ID, 5, t0, cancelled)
		seedAutoAdvance(t, au, seeded.ID, 8, t0.Add(2*time.Minute), drive.Advance{
			Rule: drive.RuleCIRecovered, From: "ci_cancelled", To: "review:awaiting_approval",
			NextAction: &drive.NextAction{Action: "await_checks", PRURL: pr},
		})

		resp, raw := getRunResponse(t, s, seeded.ID)
		if _, present := raw["derived_status"]; present {
			t.Errorf("derived_status present (%v), want absent — ci_recovered supersedes ci_cancelled", raw["derived_status"])
		}
		if resp.NextAction == nil || resp.NextAction.Action != "await_checks" {
			t.Errorf("next_action = %+v, want await_checks", resp.NextAction)
		}
	})

	t.Run("no_pr", func(t *testing.T) {
		s, _, au, seeded := newDriveGetServer(t)
		seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), cancelled)

		_, raw := getRunResponse(t, s, seeded.ID)
		if _, present := raw["derived_status"]; present {
			t.Errorf("derived_status present (%v) without a PR on the run row", raw["derived_status"])
		}
	})

	t.Run("terminal", func(t *testing.T) {
		s, _, au, seeded := newDriveGetServer(t)
		prURL := pr
		seeded.PullRequestURL = &prURL
		seeded.State = run.StateSucceeded
		seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), cancelled)

		_, raw := getRunResponse(t, s, seeded.ID)
		if _, present := raw["derived_status"]; present {
			t.Errorf("derived_status present (%v) on a terminal run", raw["derived_status"])
		}
	})
}

// TestGetRun_Drive_AcceptancePending_NoPR_OmitsDerivedStatus: like
// awaiting_merge / ci_failed, an acceptance-gate derived_status requires an
// open PR on the row.
func TestGetRun_Drive_AcceptancePending_NoPR_OmitsDerivedStatus(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	seedAutoAdvance(t, au, seeded.ID, 9, time.Now().UTC(), drive.Advance{
		Rule: drive.RuleAcceptancePending, From: "review:awaiting_approval", To: "acceptance_pending",
		NextAction: &drive.NextAction{Action: "await_acceptance"},
	})

	_, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["derived_status"]; present {
		t.Error("derived_status present without a PR on the run row")
	}
}

// TestGetRun_Drive_CorruptPayloadSkipped: a corrupt run_auto_advanced
// payload degrades to the readable entries, never a 500.
func TestGetRun_Drive_CorruptPayloadSkipped(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	rid := seeded.ID
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Sequence: 3, Category: drive.Category,
		Payload: []byte(`{not json`), Timestamp: time.Now().UTC(),
	})
	seedAutoAdvance(t, au, seeded.ID, 4, time.Now().UTC(), drive.Advance{
		Rule: drive.RulePlanApprovedDispatch, From: "plan:approved", To: "implement:dispatched",
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if len(resp.AutoAdvanced) != 1 || resp.AutoAdvanced[0].Rule != string(drive.RulePlanApprovedDispatch) {
		t.Errorf("auto_advanced = %+v, want only the readable entry", resp.AutoAdvanced)
	}
}

// TestGetRun_Drive_AuditReadFailure_OmitsDriveSurfaces: best-effort —
// an audit-store failure omits the drive fields, never fails the read.
func TestGetRun_Drive_AuditReadFailure_OmitsDriveSurfaces(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	au.listByCategoryErr = errors.New("store down")

	_, raw := getRunResponse(t, s, seeded.ID)
	for _, key := range []string{"auto_advanced", "next_action", "derived_status"} {
		if _, present := raw[key]; present {
			t.Errorf("%s present despite the audit read failure", key)
		}
	}
}

// TestGetRun_NonDrive_OmitsDriveSurfaces is the mandatory control: a
// drive:false run surfaces none of the drive fields even when (stray)
// run_auto_advanced entries exist — the read is gated on the flag.
func TestGetRun_NonDrive_OmitsDriveSurfaces(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	seeded.Drive = false
	seedAutoAdvance(t, au, seeded.ID, 4, time.Now().UTC(), drive.Advance{
		Rule: drive.RulePlanApprovedDispatch, From: "plan:approved", To: "implement:dispatched",
	})

	_, raw := getRunResponse(t, s, seeded.ID)
	for _, key := range []string{"auto_advanced", "next_action", "derived_status"} {
		if _, present := raw[key]; present {
			t.Errorf("%s present on a non-drive run", key)
		}
	}
}

// TestListRuns_OmitsDriveSurfaces pins the list-path posture (mirrors
// TestListRuns_OmitsConcernsBlock): the list endpoint never pays a
// per-row audit query, so its items carry no drive read surfaces.
func TestListRuns_OmitsDriveSurfaces(t *testing.T) {
	s, _, au, seeded := newDriveGetServer(t)
	seedAutoAdvance(t, au, seeded.ID, 4, time.Now().UTC(), drive.Advance{
		Rule: drive.RulePlanApprovedDispatch, From: "plan:approved", To: "implement:dispatched",
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs", nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	for _, key := range []string{"auto_advanced", "next_action", "derived_status"} {
		if _, present := resp.Items[0][key]; present {
			t.Errorf("list item carries %s — the list path must stay free of the per-row audit query", key)
		}
	}
}

// --- host-dispatch next_action staleness suppression (#1961) ----------------

// driveStaleRepo wraps fakeRepo with a working ListStagesForRun (the base
// fakeRepo errors) plus an injectable list error, for the host-dispatch
// next_action staleness suppression tests. Stage rows are seeded directly into
// the embedded stagesByRun map.
type driveStaleRepo struct {
	*fakeRepo
	listStagesErr error
}

func (r *driveStaleRepo) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if r.listStagesErr != nil {
		return nil, r.listStagesErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*run.Stage, len(r.stagesByRun[runID]))
	copy(out, r.stagesByRun[runID])
	return out, nil
}

// newDriveStaleServer wires a server over a driveStaleRepo + audit fake and
// seeds one drive-enabled running run with an open PR.
func newDriveStaleServer(t *testing.T) (*Server, *driveStaleRepo, *auditFake, *run.Run) {
	t.Helper()
	repo := &driveStaleRepo{fakeRepo: newFakeRepo()}
	au := newAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, AuditRepo: au})
	seeded, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	seeded.Drive = true
	seeded.State = run.StateRunning
	pr := "https://github.com/x/y/pull/7"
	seeded.PullRequestURL = &pr
	return s, repo, au, seeded
}

// seedStageRow appends a stage row so ListStagesForRun returns it.
func seedStageRow(r *driveStaleRepo, runID uuid.UUID, typ run.StageType, state run.StageState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stagesByRun[runID] = append(r.stagesByRun[runID], &run.Stage{
		ID: uuid.New(), RunID: runID, Type: typ, State: state,
	})
}

// seedHostDispatchNextAction seeds one run_auto_advanced entry whose
// next_action names a host-dispatch park (run_plan_stage / run_implement_stage).
func seedHostDispatchNextAction(t *testing.T, au *auditFake, runID uuid.UUID, action string) {
	t.Helper()
	seedAutoAdvance(t, au, runID, 5, time.Now().UTC(), drive.Advance{
		Rule: drive.RulePlanApprovedDispatch, From: "plan:approved", To: "implement:dispatched",
		NextAction: &drive.NextAction{Action: action, Detail: "dispatch the stage from the operator host"},
	})
}

// TestGetRun_Drive_HostDispatchNextAction_StaleSuppressed pins the per-state
// suppression contract (#1961): a next_action naming run_implement_stage is
// SUPPRESSED once the implement stage has advanced past the host-spawnable
// states, and SURFACED while it is still pending / awaiting_host_dispatch or has
// been re-opened to pending on retry.
func TestGetRun_Drive_HostDispatchNextAction_StaleSuppressed(t *testing.T) {
	cases := []struct {
		name       string
		stageState run.StageState
		wantAction bool // true => next_action surfaced; false => suppressed
	}{
		{"pending_surfaced", run.StageStatePending, true},
		{"awaiting_host_dispatch_surfaced", run.StageStateAwaitingHostDispatch, true},
		{"dispatched_suppressed", run.StageStateDispatched, false},
		{"running_suppressed", run.StageStateRunning, false},
		{"succeeded_suppressed", run.StageStateSucceeded, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, au, seeded := newDriveStaleServer(t)
			seedHostDispatchNextAction(t, au, seeded.ID, "run_implement_stage")
			seedStageRow(repo, seeded.ID, run.StageTypePlan, run.StageStateSucceeded)
			seedStageRow(repo, seeded.ID, run.StageTypeImplement, tc.stageState)

			resp, raw := getRunResponse(t, s, seeded.ID)
			_, present := raw["next_action"]
			if tc.wantAction {
				if !present || resp.NextAction == nil || resp.NextAction.Action != "run_implement_stage" {
					t.Errorf("state %s: next_action = %+v (present=%v), want run_implement_stage surfaced", tc.stageState, resp.NextAction, present)
				}
			} else if present {
				t.Errorf("state %s: next_action present (%+v), want suppressed (stage advanced past host-spawnable)", tc.stageState, resp.NextAction)
			}
		})
	}
}

// TestGetRun_Drive_RunPlanStageStale suppresses a run_plan_stage next_action
// once the plan stage advances (the other host-dispatch park action).
func TestGetRun_Drive_RunPlanStageStale(t *testing.T) {
	s, repo, au, seeded := newDriveStaleServer(t)
	seedHostDispatchNextAction(t, au, seeded.ID, "run_plan_stage")
	seedStageRow(repo, seeded.ID, run.StageTypePlan, run.StageStateRunning)

	_, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["next_action"]; present {
		t.Error("run_plan_stage next_action present while the plan stage is running, want suppressed")
	}
}

// TestGetRun_Drive_NonHostDispatchAction_NeverSuppressed: a next_action that is
// NOT a host-dispatch park (merge_pr, await_acceptance) is surfaced regardless
// of stage states — the suppression only targets the two dispatch park actions.
func TestGetRun_Drive_NonHostDispatchAction_NeverSuppressed(t *testing.T) {
	for _, action := range []string{"merge_pr", "await_acceptance"} {
		t.Run(action, func(t *testing.T) {
			s, repo, au, seeded := newDriveStaleServer(t)
			seedAutoAdvance(t, au, seeded.ID, 5, time.Now().UTC(), drive.Advance{
				Rule: drive.RuleChecksGreenAwaitingMerge, From: "review:awaiting_approval", To: "awaiting_merge",
				NextAction: &drive.NextAction{Action: action},
			})
			// Even with the implement stage long past host-spawnable, the action stays.
			seedStageRow(repo, seeded.ID, run.StageTypeImplement, run.StageStateSucceeded)

			resp, raw := getRunResponse(t, s, seeded.ID)
			if _, present := raw["next_action"]; !present || resp.NextAction == nil || resp.NextAction.Action != action {
				t.Errorf("%s next_action = %+v (present=%v), want surfaced (non-dispatch actions never suppressed)", action, resp.NextAction, present)
			}
		})
	}
}

// TestGetRun_NextAction_HostDispatchNamesUndeclaredStage_Suppressed pins the
// tightened no-matching-row fall-through (#3014). It REPLACES the pre-#3014
// TestGetRun_Drive_HostDispatchNextAction_NoMatchingStage_Surfaces, whose
// assertion was the opposite: a run_implement_stage next_action on a run whose
// NON-EMPTY stage list declares no implement stage used to be surfaced, which
// is exactly what kept pointing the two observed grooming runs (1499bdb0,
// 7bd6c6d3) at a stage their workflow never declares. A non-empty list is
// positive evidence about the run's shape, so the action is now SUPPRESSED —
// while auto_advanced still lists the historical entry, because the surface
// must stay honest about what was actually recorded.
//
// COUNTERFACTUAL (executed, #3014): restoring nextActionStale's bare
// `return false` final statement turns this RED with
// `next_action present (&{run_implement_stage ...}), want suppressed`.
// Restored byte-identically afterwards.
func TestGetRun_NextAction_HostDispatchNamesUndeclaredStage_Suppressed(t *testing.T) {
	s, repo, au, seeded := newDriveStaleServer(t)
	seedHostDispatchNextAction(t, au, seeded.ID, "run_implement_stage")
	// The backlog_grooming shape: a plan stage and a review gate, no implement.
	seedStageRow(repo, seeded.ID, run.StageTypePlan, run.StageStateSucceeded)
	seedStageRow(repo, seeded.ID, run.StageTypeReview, run.StageStateAwaitingApproval)

	resp, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["next_action"]; present {
		t.Errorf("next_action present (%+v), want suppressed: the run declares no implement stage", resp.NextAction)
	}
	if len(resp.AutoAdvanced) != 1 {
		t.Errorf("auto_advanced = %+v, want the historical entry still listed (the surface stays honest about what was recorded)", resp.AutoAdvanced)
	}
}

// TestGetRun_NextAction_EmptyStageList_FailsOpen pins the carve-out that keeps
// the original fail-open intent: an EMPTY stage list is not evidence about the
// workflow's shape, it is the read-error degrade applyDriveSurfaces and
// stageNextAction both pass, so the same seeded action still surfaces.
func TestGetRun_NextAction_EmptyStageList_FailsOpen(t *testing.T) {
	s, _, au, seeded := newDriveStaleServer(t)
	seedHostDispatchNextAction(t, au, seeded.ID, "run_implement_stage")
	// No stage rows seeded at all → ListStagesForRun returns an empty list.

	resp, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["next_action"]; !present || resp.NextAction == nil || resp.NextAction.Action != "run_implement_stage" {
		t.Errorf("next_action = %+v (present=%v), want fail-open surfaced on an empty (no-evidence) stage list", resp.NextAction, present)
	}
}

// TestGetRun_Drive_StageListError_FailsOpen: a ListStagesForRun error in
// handleGetRun degrades to today's surface — the next_action is surfaced (never
// suppressed) rather than failing the read.
func TestGetRun_Drive_StageListError_FailsOpen(t *testing.T) {
	s, repo, au, seeded := newDriveStaleServer(t)
	seedHostDispatchNextAction(t, au, seeded.ID, "run_implement_stage")
	seedStageRow(repo, seeded.ID, run.StageTypeImplement, run.StageStateSucceeded) // would suppress if read
	repo.listStagesErr = errors.New("stage store down")

	resp, raw := getRunResponse(t, s, seeded.ID)
	if _, present := raw["next_action"]; !present || resp.NextAction == nil || resp.NextAction.Action != "run_implement_stage" {
		t.Errorf("next_action = %+v (present=%v), want fail-open surfaced on a stage-list read error", resp.NextAction, present)
	}
}

// --- dispatcher-queued next_action suppression (#5267) ----------------------

// driveQueuedConcurrency answers StatusForStages from a map (or an error) and
// records every stage id it was asked about; every other concurrency.Store
// method panics through the nil embedded interface.
type driveQueuedConcurrency struct {
	concurrency.Store
	statuses map[uuid.UUID]concurrency.Status
	err      error
	asked    []uuid.UUID
}

func (c *driveQueuedConcurrency) StatusForStages(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]concurrency.Status, error) {
	c.asked = append(c.asked, ids...)
	if c.err != nil {
		return nil, c.err
	}
	out := map[uuid.UUID]concurrency.Status{}
	for _, id := range ids {
		if st, ok := c.statuses[id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

// seedStageRowReturning appends a stage row like seedStageRow and returns it,
// so a test can key the concurrency fake on its id.
func seedStageRowReturning(r *driveStaleRepo, runID uuid.UUID, typ run.StageType, state run.StageState) *run.Stage {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := &run.Stage{ID: uuid.New(), RunID: runID, Type: typ, State: state}
	r.stagesByRun[runID] = append(r.stagesByRun[runID], st)
	return st
}

// TestGetRun_Drive_HostDispatcherQueued_NextAction pins the third suppression
// shape on GET /v0/runs/{id} (#5267): on an auto_dispatch run whose
// host-spawnable plan/implement stage the host dispatcher has queued for a
// local concurrency slot with a LIVE waiter, the run_plan_stage /
// run_implement_stage next_action is omitted (auto_advanced still lists the
// entry), and every degrade fails OPEN to the #1961 surface. The implement
// stage sits at awaiting_host_dispatch, so the #1961 check alone would SURFACE
// the action: only the new control can suppress it.
func TestGetRun_Drive_HostDispatcherQueued_NextAction(t *testing.T) {
	queuedLive := concurrency.Status{State: concurrency.SlotQueued, GroupKey: "host:h:default", Limit: 1, Position: 2, WaiterLive: true}
	queuedStale := queuedLive
	queuedStale.WaiterLive = false
	held := concurrency.Status{State: concurrency.SlotHeld, GroupKey: "host:h:default", Limit: 1, WaiterLive: true}
	cases := []struct {
		name         string
		autoDispatch bool
		action       string
		stageType    run.StageType
		stageState   run.StageState
		status       *concurrency.Status // nil: no slot row for the stage
		storeErr     error
		noStore      bool
		wantAction   bool // true => next_action surfaced; false => omitted
	}{
		{"queued_live_awaiting_host_dispatch_omitted", true, "run_implement_stage", run.StageTypeImplement, run.StageStateAwaitingHostDispatch, &queuedLive, nil, false, false},
		{"queued_live_pending_omitted", true, "run_implement_stage", run.StageTypeImplement, run.StageStatePending, &queuedLive, nil, false, false},
		{"queued_live_plan_stage_omitted", true, "run_plan_stage", run.StageTypePlan, run.StageStatePending, &queuedLive, nil, false, false},
		{"waiter_not_live_surfaced", true, "run_implement_stage", run.StageTypeImplement, run.StageStateAwaitingHostDispatch, &queuedStale, nil, false, true},
		{"unmarked_run_surfaced", false, "run_implement_stage", run.StageTypeImplement, run.StageStateAwaitingHostDispatch, &queuedLive, nil, false, true},
		{"store_error_surfaced", true, "run_implement_stage", run.StageTypeImplement, run.StageStateAwaitingHostDispatch, &queuedLive, errors.New("slot store down"), false, true},
		{"nil_store_surfaced", true, "run_implement_stage", run.StageTypeImplement, run.StageStateAwaitingHostDispatch, nil, nil, true, true},
		{"no_slot_row_surfaced", true, "run_implement_stage", run.StageTypeImplement, run.StageStateAwaitingHostDispatch, nil, nil, false, true},
		{"holding_surfaced", true, "run_implement_stage", run.StageTypeImplement, run.StageStateAwaitingHostDispatch, &held, nil, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, au, seeded := newDriveStaleServer(t)
			seeded.AutoDispatch = tc.autoDispatch
			seedHostDispatchNextAction(t, au, seeded.ID, tc.action)
			if tc.stageType == run.StageTypeImplement {
				seedStageRow(repo, seeded.ID, run.StageTypePlan, run.StageStateSucceeded)
			}
			st := seedStageRowReturning(repo, seeded.ID, tc.stageType, tc.stageState)
			if !tc.noStore {
				store := &driveQueuedConcurrency{statuses: map[uuid.UUID]concurrency.Status{}, err: tc.storeErr}
				if tc.status != nil {
					store.statuses[st.ID] = *tc.status
				}
				s.cfg.Concurrency = store
			}

			resp, raw := getRunResponse(t, s, seeded.ID)
			_, present := raw["next_action"]
			if tc.wantAction {
				if !present || resp.NextAction == nil || resp.NextAction.Action != tc.action {
					t.Errorf("next_action = %+v (present=%v), want %s surfaced (fail-open)", resp.NextAction, present, tc.action)
				}
			} else if present {
				t.Errorf("next_action present (%+v), want omitted: the host dispatcher owns this queued dispatch", resp.NextAction)
			}
			if len(resp.AutoAdvanced) != 1 {
				t.Errorf("auto_advanced = %+v, want the recorded entry still listed", resp.AutoAdvanced)
			}
		})
	}
}

// TestHostDispatcherQueuedStages_OnlyHostSpawnableStates pins that the
// dispatcher-queued control applies ONLY while a stage is pending or
// awaiting_host_dispatch (#5267, approval condition K4b): a plan/implement
// stage at any later state is never marked (and never asked about), even when
// the slot store reports it queued with a live waiter, and a non-dispatch stage
// type is never marked either. A later-state stage's next_action is decided by
// the #1961 branch alone.
func TestHostDispatcherQueuedStages_OnlyHostSpawnableStates(t *testing.T) {
	queuedLive := concurrency.Status{State: concurrency.SlotQueued, GroupKey: "host:h:default", Limit: 1, Position: 1, WaiterLive: true}
	runID := uuid.New()
	spawnable := []*run.Stage{
		{ID: uuid.New(), RunID: runID, Type: run.StageTypeImplement, State: run.StageStateAwaitingHostDispatch},
		{ID: uuid.New(), RunID: runID, Type: run.StageTypePlan, State: run.StageStatePending},
	}
	var later []*run.Stage
	for _, state := range []run.StageState{
		run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval,
		run.StageStateAwaitingChildren, run.StageStateAwaitingInput, run.StageStateAwaitingScopeDecision,
		run.StageStateSucceeded, run.StageStateFailed, run.StageStateCancelled, run.StageStateSuperseded,
	} {
		later = append(later, &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypeImplement, State: state})
	}
	otherType := &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypeReview, State: run.StageStatePending}

	all := append(append(append([]*run.Stage{}, spawnable...), later...), otherType, nil)
	store := &driveQueuedConcurrency{statuses: map[uuid.UUID]concurrency.Status{}}
	for _, st := range all {
		if st != nil {
			store.statuses[st.ID] = queuedLive
		}
	}
	s := New(Config{Addr: "127.0.0.1:0", Concurrency: store})

	got := s.hostDispatcherQueuedStages(context.Background(), &run.Run{ID: runID, AutoDispatch: true}, all)
	want := map[uuid.UUID]bool{spawnable[0].ID: true, spawnable[1].ID: true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("marked = %v, want only the two host-spawnable stages %v", got, want)
	}
	for _, st := range append(later, otherType) {
		if got[st.ID] {
			t.Errorf("%s stage at %s marked dispatcher-queued, want never hidden by this control", st.Type, st.State)
		}
		for _, id := range store.asked {
			if id == st.ID {
				t.Errorf("%s stage at %s was read from the slot store, want only host-spawnable stages asked", st.Type, st.State)
			}
		}
	}
}

// --- human review-gate wire fixture (E54.52 / #3014) ------------------------

// groomingShapedSpecYAML is the backlog_grooming shape this issue is about: a
// gated plan stage whose declared successor is a HUMAN-executor review gate,
// with NO implement stage anywhere in the workflow.
const groomingShapedSpecYAML = `version: "1.0"
roles:
  operator:
    members: ["@kuhlman-labs"]
workflows:
  backlog_grooming:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [operator]
      - id: confirm
        type: review
        executor:
          human: true
        gates:
          - type: approval
            approvers:
              any_of: [operator]
`

// humanReviewGateWireFixturePath is the SHARED cross-boundary wire fixture
// (approval condition 3 / #3014). This test writes nothing: it canonicalizes
// the server's OWN GET /v0/runs/{id} and GET /v0/runs/{id}/stages bodies and
// asserts they equal the committed file, and
// backend/internal/mcpserver/next_actions_test.go reads the SAME file, decodes
// it through the real MCP wire types (Run / Stage / StageExecutor) and feeds
// the result to nextActionsFor. One file, two readers: a json-tag rename or
// drop on EITHER side reddens the pair, which two consts hoping to agree
// cannot do.
const humanReviewGateWireFixturePath = "human_review_gate_wire.json"

// canonicalizeWireBody makes a response body comparable to a committed fixture
// without giving up the "these are the server's own bytes" property. Only the
// two genuinely volatile classes are rewritten, both by VALUE not by key, so a
// renamed or dropped key still changes the canonical form and still reddens:
// every uuid-shaped string is mapped to its PRE-SEEDED placeholder, and every
// RFC3339 timestamp to a fixed instant. Everything else — every key name, every
// enum, every structural nesting — is compared verbatim.
//
// The id map is pre-seeded by the CALLER from the ids it knows, never assigned
// in first-seen order: JSON object iteration is map-ordered in Go, so
// first-seen numbering is non-deterministic across runs and would make the
// fixture comparison flaky. An unrecognized uuid is collected and reported by
// the caller as a hard failure — a new id-bearing field must be seeded
// deliberately, not absorbed into a shifting numbering.
func canonicalizeWireBody(t *testing.T, raw []byte, ids map[string]string, unknown *[]string) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode response for canonicalization: %v\n%s", err, raw)
	}
	return canonicalizeWireValue(decoded, ids, unknown)
}

func canonicalizeWireValue(v any, ids map[string]string, unknown *[]string) any {
	switch typed := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			out[k] = canonicalizeWireValue(val, ids, unknown)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, val := range typed {
			out[i] = canonicalizeWireValue(val, ids, unknown)
		}
		return out
	case string:
		if _, err := uuid.Parse(typed); err == nil {
			placeholder, ok := ids[typed]
			if !ok {
				*unknown = append(*unknown, typed)
				return "UNSEEDED-UUID"
			}
			return placeholder
		}
		if _, err := time.Parse(time.RFC3339, typed); err == nil {
			return "2026-01-01T00:00:00Z"
		}
		return typed
	default:
		return v
	}
}

// TestGetRun_HumanReviewGate_MatchesWireFixture is the CROSS-BOUNDARY half of
// #3014 (the plan's seam requirement, cf. #618/#627): one flow crossing
// POST /v0/runs (a grooming-shaped spec) -> plan-gate approval -> the drive
// stamp -> GET /v0/runs/{id} + GET /v0/runs/{id}/stages. It asserts the
// emission contract on the serialized JSON the MCP client actually decodes —
// rule plan_approved_human_gate on the review:awaiting_approval edge and NO
// next_action — and then pins those exact bytes into the shared wire fixture
// the mcpserver classifier test consumes.
func TestGetRun_HumanReviewGate_MatchesWireFixture(t *testing.T) {
	s, repo, au := newDriveE2EServer(t)
	// Pin the capabilities block (#3628). The feedback registry is a
	// process-GLOBAL that a sibling test in this package registers into, so
	// reading it here would make these golden bytes depend on test order.
	s.cfg.FeedbackProviders = func() []string { return []string{"github_projects"} }

	raw, _ := json.Marshal(map[string]any{
		"repo": "x/y", "workflow_id": "backlog_grooming", "workflow_sha": "abc",
		"trigger_source": "cli", "runner_kind": "local",
		"workflow_spec": groomingShapedSpecYAML, "drive": true,
	})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	s.handleCreateRun(w, withAuth(req))
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d:\n%s", w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	stages := repo.stagesFor(created.ID)
	if len(stages) != 2 || stages[0].Type != run.StageTypePlan || stages[1].Type != run.StageTypeReview {
		t.Fatalf("stages = %+v, want [plan review]", stages)
	}
	if stages[1].ExecutorKind != run.ExecutorHuman {
		t.Fatalf("review executor kind = %q, want human", stages[1].ExecutorKind)
	}
	stages[0].State = run.StageStateAwaitingApproval

	if aw := submitApproval(t, s, stages[0].ID, `{"decision":"approve"}`); aw.Code != http.StatusOK {
		t.Fatalf("approval status = %d:\n%s", aw.Code, aw.Body.String())
	}
	// Stand in for the orchestrator's advance of the human gate, which is not
	// what this seam is testing: the run parks at its review gate.
	stages[1].State = run.StageStateAwaitingApproval

	// The emission contract, read off the audit trail.
	var advances []drive.Advance
	for _, e := range au.appended {
		if e.Category != drive.Category {
			continue
		}
		var adv drive.Advance
		if err := json.Unmarshal(e.Payload, &adv); err != nil {
			t.Fatalf("run_auto_advanced payload unmarshal: %v", err)
		}
		advances = append(advances, adv)
	}
	if len(advances) != 1 || advances[0].Rule != drive.RulePlanApprovedHumanGate {
		t.Fatalf("run_auto_advanced = %+v, want one plan_approved_human_gate entry", advances)
	}

	// The serialized surfaces the MCP client decodes.
	runBody := getRawBody(t, s, fmt.Sprintf("/v0/runs/%s", created.ID))
	stagesBody := getRawBody(t, s, fmt.Sprintf("/v0/runs/%s/stages", created.ID))

	var runResp runResponse
	if err := json.Unmarshal(runBody, &runResp); err != nil {
		t.Fatalf("decode run body: %v", err)
	}
	if len(runResp.AutoAdvanced) != 1 || runResp.AutoAdvanced[0].Rule != string(drive.RulePlanApprovedHumanGate) {
		t.Fatalf("auto_advanced = %+v, want [plan_approved_human_gate]", runResp.AutoAdvanced)
	}
	if runResp.AutoAdvanced[0].To != "review:awaiting_approval" {
		t.Errorf("auto_advanced[0].to = %q, want review:awaiting_approval", runResp.AutoAdvanced[0].To)
	}
	var rawRun map[string]any
	if err := json.Unmarshal(runBody, &rawRun); err != nil {
		t.Fatalf("decode raw run body: %v", err)
	}
	if _, present := rawRun["next_action"]; present {
		t.Errorf("next_action present (%v) — the human gate stamps none", rawRun["next_action"])
	}

	// Seeded in DECLARED order — run, then each stage by sequence — so the
	// canonical form is identical on every run regardless of map iteration.
	ids := map[string]string{
		created.ID.String():   "00000000-0000-0000-0000-000000000001",
		stages[0].ID.String(): "00000000-0000-0000-0000-000000000002",
		stages[1].ID.String(): "00000000-0000-0000-0000-000000000003",
	}
	var unknown []string
	got := map[string]any{
		"run":    canonicalizeWireBody(t, runBody, ids, &unknown),
		"stages": canonicalizeWireBody(t, stagesBody, ids, &unknown),
	}
	if len(unknown) > 0 {
		t.Fatalf("unseeded uuid(s) in the serialized bodies: %v — seed them above so the fixture stays deterministic", unknown)
	}
	gotJSON, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatalf("marshal canonical wire bodies: %v", err)
	}
	gotJSON = append(gotJSON, '\n')

	path := filepath.Join("testdata", humanReviewGateWireFixturePath)
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read wire fixture %s: %v\n\nthe canonical bodies are:\n%s", path, err, gotJSON)
	}
	if !bytes.Equal(gotJSON, want) {
		t.Errorf("canonicalized wire bodies differ from %s — regenerate it from this output:\n%s", path, gotJSON)
	}
}

// getRawBody issues an authenticated GET through the real mux and returns the
// raw 200 body.
func getRawBody(t *testing.T, s *Server, path string) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200:\n%s", path, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

// --- Drive end-to-end (#1023) ----------------------------------------------

// driveE2ERepo composes the create-capable fakeRepo with the
// transition + listing methods the approval handler and orchestrator
// need, so one test can cross POST /v0/runs → plan-gate approval →
// orchestrator dispatch → GET /v0/runs/{id} on a single repository
// fake. CreateRun additionally stamps Drive from the params (fakeRepo
// predates the flag and doesn't thread it).
type driveE2ERepo struct{ *fakeRepo }

func (r *driveE2ERepo) CreateRun(ctx context.Context, p run.CreateRunParams) (*run.Run, error) {
	created, err := r.fakeRepo.CreateRun(ctx, p)
	if err != nil {
		return nil, err
	}
	created.Drive = p.Drive
	return created, nil
}

func (r *driveE2ERepo) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*run.Stage, len(r.stagesByRun[runID]))
	copy(out, r.stagesByRun[runID])
	return out, nil
}

func (r *driveE2ERepo) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, stages := range r.stagesByRun {
		for _, st := range stages {
			if st.ID != id {
				continue
			}
			if !run.ValidStageTransition(st.State, to) && !run.ValidStageFixupTransition(st.State, to) {
				return nil, run.InvalidTransitionError{Kind: "stage", From: string(st.State), To: string(to)}
			}
			st.State = to
			if c != nil {
				st.FailureCategory = c.FailureCategory
				st.FailureReason = c.FailureReason
			}
			st.UpdatedAt = time.Now().UTC()
			return st, nil
		}
	}
	return nil, run.ErrNotFound
}

// startDriveE2ERun POSTs a gated two-stage run through the real create
// handler and walks the plan stage to awaiting_approval (standing in
// for the runner's trace upload, which is out of this seam's scope).
// Returns the created run id and the plan stage.
func startDriveE2ERun(t *testing.T, s *Server, repo *driveE2ERepo, body map[string]any) (uuid.UUID, *run.Stage) {
	t.Helper()
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	s.handleCreateRun(w, withAuth(req))
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d:\n%s", w.Code, w.Body.String())
	}
	var created runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	stages := repo.stagesFor(created.ID)
	if len(stages) != 2 || stages[0].Type != run.StageTypePlan {
		t.Fatalf("stages = %+v, want [plan implement]", stages)
	}
	stages[0].State = run.StageStateAwaitingApproval
	return created.ID, stages[0]
}

// newDriveE2EServer wires the full approval + orchestrator + audit
// stack over the composite repo.
func newDriveE2EServer(t *testing.T) (*Server, *driveE2ERepo, *auditFake) {
	t.Helper()
	repo := &driveE2ERepo{fakeRepo: newFakeRepo()}
	au := newAuditFake()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    au,
		ApprovalRepo: newFakeApprovalRepo(),
		Orchestrator: &orchestrator.Orchestrator{Runs: repo},
		ArtifactRepo: newGatedPlanArtifactRepo(repo.GetStage),
	})
	return s, repo, au
}

// TestDriveRun_EndToEnd_GitHubActions is the cross-boundary seam test
// the plan requires (#1023, cf. #618/#627): one flow crossing
// API → domain → persistence → audit → render. POST /v0/runs with
// drive:true, approve the plan gate, then assert (a) the orchestrator
// auto-dispatched the implement stage with no operator call, (b) a
// run_auto_advanced entry landed naming plan_approved_dispatch, and
// (c) GET /v0/runs/{id} renders drive:true + the auto_advanced list.
// runner_kind github_actions executes the advance, so no next_action.
func TestDriveRun_EndToEnd_GitHubActions(t *testing.T) {
	s, repo, au := newDriveE2EServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": gatedSpecYAML, "drive": true,
	})

	w := submitApproval(t, s, planStage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("approval status = %d:\n%s", w.Code, w.Body.String())
	}

	// (a) The implement stage auto-dispatched — no operator call between
	// the approval and the dispatch.
	stages := repo.stagesFor(runID)
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("implement state = %q, want dispatched", stages[1].State)
	}

	// (b) The advance is attributable in the audit trail.
	var advances []drive.Advance
	for _, e := range au.appended {
		if e.Category != drive.Category {
			continue
		}
		var adv drive.Advance
		if err := json.Unmarshal(e.Payload, &adv); err != nil {
			t.Fatalf("run_auto_advanced payload unmarshal: %v", err)
		}
		advances = append(advances, adv)
	}
	if len(advances) != 1 || advances[0].Rule != drive.RulePlanApprovedDispatch {
		t.Fatalf("run_auto_advanced = %+v, want one plan_approved_dispatch entry", advances)
	}

	// (c) The GET surface renders the drive view.
	resp, raw := getRunResponse(t, s, runID)
	if !resp.Drive {
		t.Error("drive = false, want true")
	}
	if len(resp.AutoAdvanced) != 1 || resp.AutoAdvanced[0].Rule != string(drive.RulePlanApprovedDispatch) {
		t.Fatalf("auto_advanced = %+v, want [plan_approved_dispatch]", resp.AutoAdvanced)
	}
	if resp.AutoAdvanced[0].Parked {
		t.Error("parked = true, want false: github_actions dispatch executes the advance")
	}
	if _, present := raw["next_action"]; present {
		t.Error("next_action present — an executed github_actions dispatch leaves nothing for the operator")
	}
}

// TestDriveRun_EndToEnd_LocalRunner: same seam, runner_kind local —
// the backend cannot spawn the host-side runner (ADR-024), so the rule
// parks and GET renders the distilled ready-to-run next_action.
func TestDriveRun_EndToEnd_LocalRunner(t *testing.T) {
	s, repo, _ := newDriveE2EServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "runner_kind": "local",
		"workflow_spec": gatedSpecYAML, "drive": true,
	})
	// LOCK runner_kind so the orchestrator's real local-park branch runs on
	// approval: a resolved local run parks the next stage in
	// awaiting_host_dispatch (orchestrator.go), the host-spawnable state where
	// the run_implement_stage next_action is genuinely ready — not
	// 'dispatched', which the #1961 staleness guard would (correctly) suppress.
	repo.mu.Lock()
	repo.runs[runID].RunnerKindResolved = true
	repo.mu.Unlock()

	w := submitApproval(t, s, planStage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("approval status = %d:\n%s", w.Code, w.Body.String())
	}

	resp, _ := getRunResponse(t, s, runID)
	if len(resp.AutoAdvanced) != 1 || !resp.AutoAdvanced[0].Parked {
		t.Fatalf("auto_advanced = %+v, want one parked plan_approved_dispatch entry", resp.AutoAdvanced)
	}
	if resp.NextAction == nil || resp.NextAction.Action != "run_implement_stage" {
		t.Fatalf("next_action = %+v, want run_implement_stage", resp.NextAction)
	}
}

// TestDriveRun_EndToEnd_NonDriveControl is the mandatory control: the
// identical flow with drive:false stamps no run_auto_advanced entry
// and GET renders none of the drive read surfaces.
func TestDriveRun_EndToEnd_NonDriveControl(t *testing.T) {
	s, repo, au := newDriveE2EServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": gatedSpecYAML, "drive": false,
	})

	w := submitApproval(t, s, planStage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("approval status = %d:\n%s", w.Code, w.Body.String())
	}

	for _, e := range au.appended {
		if e.Category == drive.Category {
			t.Fatalf("run_auto_advanced entry on a non-drive run: %s", e.Payload)
		}
	}
	resp, raw := getRunResponse(t, s, runID)
	if resp.Drive {
		t.Error("drive = true, want false")
	}
	for _, key := range []string{"auto_advanced", "next_action", "derived_status"} {
		if _, present := raw[key]; present {
			t.Errorf("%s present on a non-drive run", key)
		}
	}
	// The legacy behavior is otherwise unchanged: the approval still
	// dispatched the implement stage (drive changes attribution +
	// surfaces, not the orchestrator handoff).
	stages := repo.stagesFor(runID)
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("implement state = %q, want dispatched (legacy path unchanged)", stages[1].State)
	}
}

// --- Delegation read surface (ADR-040 / #1026) ------------------------------

// delegationSpecYAML is gatedSpecYAML plus a workflow-level
// operator_agent block (version 0.5) delegating approve and waive, and
// advisory plan reviewers (agent:2, human:1) so clean_dual_approval has
// verdicts to count.
const delegationSpecYAML = `version: "0.5"
roles:
  tech_lead:
    members: ["@org/tech-leads"]
workflows:
  feature_change:
    operator_agent:
      may_approve: clean_dual_approval
      may_waive: solo_low
      must_page_human: [reviewer_reject]
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 2
          human: 1
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

// newDelegationServer wires the run + audit + concern fakes the
// delegation evaluator reads. driveE2ERepo supplies the working
// ListStagesForRun the base fakeRepo deliberately errors on.
func newDelegationServer(t *testing.T) (*Server, *driveE2ERepo, *auditFake, *fakeConcernRepo) {
	t.Helper()
	repo := &driveE2ERepo{fakeRepo: newFakeRepo()}
	au := newAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, AuditRepo: au, ConcernRepo: cr, ArtifactRepo: newGatedPlanArtifactRepo(repo.GetStage)})
	return s, repo, au, cr
}

// seedReviewEntry appends one payload-carrying review audit entry to
// the fake's seeded history at the given per-run sequence.
func seedReviewEntry(t *testing.T, au *auditFake, runID uuid.UUID, seq int64, category string, payload any) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s payload: %v", category, err)
	}
	rid := runID
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Sequence: seq, Category: category,
		Payload: b, Timestamp: time.Now().UTC(),
	})
}

// delegationAction returns the named action's entry from the response's
// delegation block.
func delegationAction(t *testing.T, resp runResponse, action string) runDelegationActionPayload {
	t.Helper()
	if resp.Delegation == nil {
		t.Fatal("delegation block missing")
	}
	for _, a := range resp.Delegation.Actions {
		if a.Action == action {
			return a
		}
	}
	t.Fatalf("no %q action in delegation block: %+v", action, resp.Delegation.Actions)
	return runDelegationActionPayload{}
}

// TestGetRun_Delegation_SpecToWire_EndToEnd is the cross-boundary seam
// test the plan requires: POST /v0/runs caches a workflow spec carrying
// an operator_agent block, reviewer verdicts and concerns land through
// the (fake) repos, and GET /v0/runs/{id} advertises the evaluated
// conditions — clean_dual_approval unmet while verdicts are missing or
// a concern is open, met once both verdicts are approve and the concern
// is closed.
func TestGetRun_Delegation_SpecToWire_EndToEnd(t *testing.T) {
	s, repo, au, cr := newDelegationServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})

	// Phase 1: gate pending, review round not dispatched.
	resp, _ := getRunResponse(t, s, runID)
	approve := delegationAction(t, resp, "approve")
	if approve.Condition != "clean_dual_approval" || approve.Met {
		t.Fatalf("approve = %+v, want unmet clean_dual_approval", approve)
	}
	if !strings.Contains(approve.UnmetReason, "0 of 2 reviewer verdicts") {
		t.Errorf("unmet_reason = %q, want the undisputed not-dispatched predicate", approve.UnmetReason)
	}
	if got := resp.Delegation.MustPageHuman; len(got) != 1 || got[0] != "reviewer_reject" {
		t.Errorf("must_page_human = %v, want [reviewer_reject]", got)
	}

	// Phase 2: one of two verdicts in, one concern open.
	seedReviewEntry(t, au, runID, 1, "plan_review_started",
		planreview.ReviewStartedPayload{ConfiguredAgents: 2})
	seedReviewEntry(t, au, runID, 2, "plan_reviewed",
		planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})
	openRow := seedConcernRow(t, cr, runID, planStage.ID, "plan", 2, "tighten the integration test")

	resp, _ = getRunResponse(t, s, runID)
	approve = delegationAction(t, resp, "approve")
	if approve.Met || !strings.Contains(approve.UnmetReason, "1 of 2 reviewer verdicts received") {
		t.Errorf("approve = %+v, want unmet on the verdict count", approve)
	}
	waive := delegationAction(t, resp, "waive")
	if waive.Met || !strings.Contains(waive.UnmetReason, "severity is medium") {
		t.Errorf("waive = %+v, want unmet solo_low naming the severity", waive)
	}

	// Phase 3: second approve verdict lands; the concern stays open.
	seedReviewEntry(t, au, runID, 3, "plan_reviewed",
		planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})
	resp, _ = getRunResponse(t, s, runID)
	approve = delegationAction(t, resp, "approve")
	if approve.Met || !strings.Contains(approve.UnmetReason, "1 open concern(s)") {
		t.Errorf("approve = %+v, want unmet on the open concern", approve)
	}

	// Phase 4: concern closed — the condition is met, no unmet_reason.
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{openRow.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending: %v", err)
	}
	if _, err := cr.ApplyResolution(context.Background(), openRow.ID, concern.StateAddressed, "confirmed"); err != nil {
		t.Fatalf("ApplyResolution: %v", err)
	}
	resp, raw := getRunResponse(t, s, runID)
	approve = delegationAction(t, resp, "approve")
	if !approve.Met || approve.UnmetReason != "" {
		t.Errorf("approve = %+v, want met with no unmet_reason", approve)
	}
	if _, present := raw["delegation"]; !present {
		t.Error("delegation key missing from the raw body")
	}
}

// gatingImplementSpecYAML carries an operator_agent block and a GATING
// implement stage (agent-only reviewers, no human), so the run resolves
// to the gating reviewer-reject class (#1378).
const gatingImplementSpecYAML = `version: "0.7"
roles:
  tech_lead:
    members: ["@org/tech-leads"]
workflows:
  feature_change:
    operator_agent:
      may_route_fixup: convergent_concerns
      must_page_human: [gating_reviewer_reject]
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
      - id: implement
        type: implement
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 0
        produces:
          - artifact: pull_request
`

// TestGetRun_Delegation_ReviewerRejectClass_SpecToWire is the
// cross-boundary seam (#1378): a workflow spec whose implement stage is
// gating-authority resolves to gating_reviewer_reject, and that resolved
// class lands on the GET /v0/runs/{id} delegation block — exercising spec
// parse -> delegation.Evaluate -> runDelegationPayload serialization.
func TestGetRun_Delegation_ReviewerRejectClass_SpecToWire(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": gatingImplementSpecYAML,
	})
	resp, raw := getRunResponse(t, s, runID)
	if resp.Delegation == nil {
		t.Fatal("delegation block missing")
	}
	if got := resp.Delegation.ReviewerRejectClass; got != "gating_reviewer_reject" {
		t.Errorf("reviewer_reject_class = %q, want gating_reviewer_reject", got)
	}
	// The class must be present in the raw wire body, not just the typed struct.
	deleg, ok := raw["delegation"].(map[string]any)
	if !ok {
		t.Fatalf("delegation block not an object in raw body: %v", raw["delegation"])
	}
	if deleg["reviewer_reject_class"] != "gating_reviewer_reject" {
		t.Errorf("raw reviewer_reject_class = %v, want gating_reviewer_reject", deleg["reviewer_reject_class"])
	}
}

// TestGetRun_Delegation_ReviewerRejectClass_GatelessOmitted asserts the
// omit-when-empty posture: a gateless implement stage (no agent reviewers)
// resolves to "" so the reviewer_reject_class key is absent from the wire,
// preserving byte-identical responses for gateless runs.
func TestGetRun_Delegation_ReviewerRejectClass_GatelessOmitted(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	// delegationSpecYAML's implement stage carries no reviewers block → gateless.
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})
	resp, raw := getRunResponse(t, s, runID)
	if resp.Delegation == nil {
		t.Fatal("delegation block missing")
	}
	if got := resp.Delegation.ReviewerRejectClass; got != "" {
		t.Errorf("reviewer_reject_class = %q, want empty for a gateless implement stage", got)
	}
	deleg, ok := raw["delegation"].(map[string]any)
	if !ok {
		t.Fatalf("delegation block not an object in raw body: %v", raw["delegation"])
	}
	if _, present := deleg["reviewer_reject_class"]; present {
		t.Errorf("reviewer_reject_class key present on a gateless run: %v", deleg)
	}
}

// TestGetRun_Delegation_NoBlock_Omitted is the fail-closed control: a
// spec without an operator_agent block yields a response with no
// delegation key at all — byte-identical to today.
func TestGetRun_Delegation_NoBlock_Omitted(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": gatedSpecYAML,
	})
	_, raw := getRunResponse(t, s, runID)
	if _, present := raw["delegation"]; present {
		t.Errorf("delegation key present on a spec with no operator_agent block:\n%v", raw)
	}
}

// TestGetRun_Delegation_LegacyEmptySpec_Omitted: a legacy row with no
// cached workflow spec omits the field without erroring.
func TestGetRun_Delegation_LegacyEmptySpec_Omitted(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	legacy, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	_, raw := getRunResponse(t, s, legacy.ID)
	if _, present := raw["delegation"]; present {
		t.Error("delegation key present on a legacy row with no cached spec")
	}
}

// TestGetRun_Delegation_TerminalRun_Omitted: terminal runs carry no
// delegation block — the conditions are instructions, not history.
func TestGetRun_Delegation_TerminalRun_Omitted(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})
	row, err := repo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	row.State = run.StateSucceeded

	_, raw := getRunResponse(t, s, runID)
	if _, present := raw["delegation"]; present {
		t.Error("delegation key present on a terminal run")
	}
}

// TestGetRun_Delegation_EvaluationFailure_Omitted: best-effort — an
// audit-store failure omits the block, never fails the read (the same
// degradation posture as Concerns and the drive surfaces).
func TestGetRun_Delegation_EvaluationFailure_Omitted(t *testing.T) {
	s, repo, au, _ := newDelegationServer(t)
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})
	au.listByCategoryErr = errors.New("store down")

	_, raw := getRunResponse(t, s, runID)
	if _, present := raw["delegation"]; present {
		t.Error("delegation key present despite the audit read failure")
	}
}

// TestListRuns_OmitsDelegation pins the list-path posture (mirrors the
// concerns and drive controls): the list endpoint never pays the
// per-row evaluation, so its items carry no delegation key.
func TestListRuns_OmitsDelegation(t *testing.T) {
	s, repo, _, _ := newDelegationServer(t)
	startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs", nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	if _, present := resp.Items[0]["delegation"]; present {
		t.Error("list item carries a delegation key — the list path must stay free of the per-row evaluation")
	}
}

// --- Repo-scoped point read (#2071) ---

// TestGetRun_RepoVisibility drives GET /v0/runs/{run_id} through the SAME
// composition handlers.go registers — requireRunAccount(readAccess,
// handleGetRun) — so the assertion covers the central middleware seam every
// run/stage/concern point read inherits, not a bespoke handler check.
//
// Point reads DENY (403 repo_forbidden) where lists filter.
func TestGetRun_RepoVisibility(t *testing.T) {
	cases := []struct {
		name     string
		role     string
		visible  map[string]bool
		wantCode int
		wantErr  string
	}{
		{name: "member: visible repo", role: account.RoleMember,
			visible: map[string]bool{"acme/app": true}, wantCode: http.StatusOK},
		{name: "member: non-visible repo 403", role: account.RoleMember,
			visible: map[string]bool{}, wantCode: http.StatusForbidden, wantErr: "repo_forbidden"},
		{name: "mode f: admin point read bypasses the filter", role: account.RoleAdmin,
			visible: map[string]bool{}, wantCode: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := newFakeRepo()
			rn := seedRun(fr, "acme/app", "feature_change", run.StatePending, time.Now().UTC())
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: fr,
				AccountRoles:   fakeAccountRoles{role: tc.role},
				RepoVisibility: newFakeRepoVisibility(tc.visible)})
			req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+rn.ID.String(), nil)
			req.SetPathValue("run_id", rn.ID.String())
			rec := httptest.NewRecorder()
			s.requireRunAccount(readAccess, s.handleGetRun)(rec, withIdentity(req, memberIdentity()))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantErr != "" {
				assertErrorCode(t, rec, tc.wantErr)
			}
		})
	}
}

// --- live-validation walk surface (#2045, E48.35) ------------------------

// TestGetRun_SurfacesLiveValidation: the single-run read distills the newest
// live_validation linked marker onto the run response, so a pending operator
// live-validation walk surfaces at the run-status gate.
func TestGetRun_SurfacesLiveValidation(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	seedLiveValidationMarker(au, seeded.ID, liveValidationWalkLinkedKind, liveValidationWalkMarker{
		Phase: "linked", PendingCriteriaCount: 2, CriterionIDs: []string{"ac1", "ac2"}, WalkRef: "#4100",
	})

	resp, raw := getRunResponse(t, s, seeded.ID)
	if resp.LiveValidation == nil {
		t.Fatalf("live_validation = nil, want the pending walk")
	}
	lv := resp.LiveValidation
	if lv.PendingCriteriaCount != 2 || lv.WalkRef != "#4100" || lv.FilingFailed || lv.FilingIncomplete {
		t.Errorf("live_validation = %+v, want count 2, walk #4100, healthy", lv)
	}
	if _, ok := raw["live_validation"]; !ok {
		t.Errorf("body should carry live_validation: %v", raw)
	}
}

// TestGetRun_LiveValidation_LinkedWinsOverIntent pins the marker precedence
// (risk-assumption): a linked marker recorded after an earlier intent marker
// wins, so the surface reflects the linked walk_ref, not the stranded-intent
// file-manually variant.
func TestGetRun_LiveValidation_LinkedWinsOverIntent(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	seedLiveValidationMarker(au, seeded.ID, liveValidationWalkIntentKind, liveValidationWalkMarker{
		Phase: "intent", PendingCriteriaCount: 1, CriterionIDs: []string{"ac1"},
	})
	seedLiveValidationMarker(au, seeded.ID, liveValidationWalkLinkedKind, liveValidationWalkMarker{
		Phase: "linked", PendingCriteriaCount: 1, CriterionIDs: []string{"ac1"}, WalkRef: "#4200",
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if resp.LiveValidation == nil || resp.LiveValidation.WalkRef != "#4200" ||
		resp.LiveValidation.FilingFailed || resp.LiveValidation.FilingIncomplete {
		t.Errorf("live_validation = %+v, want the linked walk #4200 (linked wins over intent)", resp.LiveValidation)
	}
}

// TestGetRun_LiveValidation_FilingFailedVariant: a filing-failure linked marker
// surfaces filing_failed with no walk ref (the file-manually variant).
func TestGetRun_LiveValidation_FilingFailedVariant(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	seedLiveValidationMarker(au, seeded.ID, liveValidationWalkLinkedKind, liveValidationWalkMarker{
		Phase: "linked", PendingCriteriaCount: 1, CriterionIDs: []string{"ac1"}, FilingFailed: true,
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if resp.LiveValidation == nil || !resp.LiveValidation.FilingFailed ||
		resp.LiveValidation.FilingIncomplete || resp.LiveValidation.WalkRef != "" {
		t.Errorf("live_validation = %+v, want filing_failed with no ref", resp.LiveValidation)
	}
}

// TestGetRun_LiveValidation_StrandedIntent: a bare intent marker (no linked
// marker) surfaces the file-manually incomplete variant — never a healthy
// walk_ref and never a malformed empty ref (binding condition A(1)).
func TestGetRun_LiveValidation_StrandedIntent(t *testing.T) {
	s, au, seeded := newSecurityGetServer(t)
	seedLiveValidationMarker(au, seeded.ID, liveValidationWalkIntentKind, liveValidationWalkMarker{
		Phase: "intent", PendingCriteriaCount: 3, CriterionIDs: []string{"a", "b", "c"},
	})

	resp, _ := getRunResponse(t, s, seeded.ID)
	if resp.LiveValidation == nil || !resp.LiveValidation.FilingFailed ||
		!resp.LiveValidation.FilingIncomplete || resp.LiveValidation.WalkRef != "" ||
		resp.LiveValidation.PendingCriteriaCount != 3 {
		t.Errorf("live_validation = %+v, want file-manually incomplete (count 3, no ref)", resp.LiveValidation)
	}
}

// TestGetRun_NoLiveValidation_OmitsBlock: a run with no live_validation marker
// carries no live_validation field (additive — byte-identical to pre-#2045).
func TestGetRun_NoLiveValidation_OmitsBlock(t *testing.T) {
	s, _, seeded := newSecurityGetServer(t)
	resp, raw := getRunResponse(t, s, seeded.ID)
	if resp.LiveValidation != nil {
		t.Errorf("live_validation = %+v, want nil when no marker landed", resp.LiveValidation)
	}
	if _, ok := raw["live_validation"]; ok {
		t.Errorf("no marker should omit live_validation: %v", raw)
	}
}

// --- workflow-v2 autonomy matrix on the wire (ADR-066 / E52.10 / #2222) -----

// v2AutonomySpecYAML is a workflow-v2 document declaring `autonomy: medium`
// PLUS one explicit entry that CONTRADICTS the tier (approve -> gated). The
// contradiction is the point: a seam that dropped the explicit entry (the
// partitioning-unmarshaller defect class) would resolve approve back to the
// tier's `auto` and the assertions below would catch it end to end.
const v2AutonomySpecYAML = `version: "2"
workflows:
  feature_change:
    autonomy: medium
    actions:
      approve:
        mode: gated
      fixup:
        mode: auto
        when: convergent_concerns
        min_severity: high
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
            - provider: codex
          human: 1
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvals:
              count: 1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

// rawDelegation returns the delegation block from a raw response body.
func rawDelegation(t *testing.T, raw map[string]any) map[string]any {
	t.Helper()
	deleg, ok := raw["delegation"].(map[string]any)
	if !ok {
		t.Fatalf("delegation block not an object in raw body: %v", raw["delegation"])
	}
	return deleg
}

// TestGetRun_Delegation_V2AutonomyMatrix_SpecToWire is the cross-boundary
// seam test for the v2 autonomy grammar: a REAL workflow-v2 document goes
// through spec.ParseBytes (deriving the OperatorAgent) -> delegation.Evaluate
// -> buildDelegationPayload, and the response's autonomy / matrix / actions
// must all agree with what the document declared — including the explicit
// entry that contradicts the tier. A delegated approve is then asserted
// REFUSED, because a `mode: gated` class delegates nothing.
func TestGetRun_Delegation_V2AutonomyMatrix_SpecToWire(t *testing.T) {
	s, repo, _, _, ar := newDelegatedApprovalServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": v2AutonomySpecYAML,
	})

	resp, raw := getRunResponse(t, s, runID)
	if resp.Delegation == nil {
		t.Fatal("delegation block missing")
	}
	if resp.Delegation.Autonomy != "medium" {
		t.Errorf("autonomy = %q, want medium", resp.Delegation.Autonomy)
	}
	if deleg := rawDelegation(t, raw); deleg["autonomy"] != "medium" {
		t.Errorf("raw autonomy = %v, want medium", deleg["autonomy"])
	}

	wantMatrix := map[string]struct{ mode, source, condition string }{
		"approve": {"gated", "explicit", ""},
		"fixup":   {"auto", "explicit", "convergent_concerns"},
		"retry":   {"auto", "tier", "infra_flake"},
		"waive":   {"gated", "tier", ""},
		"merge":   {"gated", "tier", ""},
	}
	got := map[string]runDelegationMatrixPayload{}
	for _, m := range resp.Delegation.Matrix {
		got[m.Action] = m
	}
	if len(got) != len(wantMatrix) {
		t.Fatalf("matrix = %+v, want %d classes", resp.Delegation.Matrix, len(wantMatrix))
	}
	for class, want := range wantMatrix {
		m, ok := got[class]
		if !ok {
			t.Errorf("matrix entry for %q missing", class)
			continue
		}
		if m.Mode != want.mode || m.Source != want.source || m.Condition != want.condition {
			t.Errorf("matrix[%s] = mode %q source %q condition %q, want %q/%q/%q",
				class, m.Mode, m.Source, m.Condition, want.mode, want.source, want.condition)
		}
	}
	if got["fixup"].MinSeverity != "high" {
		t.Errorf("matrix[fixup].min_severity = %q, want high", got["fixup"].MinSeverity)
	}

	// The EVALUATED action list carries only what is delegated: approve is
	// explicitly gated, so it is absent; route_fixup and retry ride the tier.
	for _, a := range resp.Delegation.Actions {
		if a.Action == "approve" {
			t.Errorf("approve present in actions (%+v); explicit `mode: gated` delegates nothing", a)
		}
	}
	fixup := delegationAction(t, resp, "route_fixup")
	if fixup.Mode != "auto" || fixup.Source != "explicit" {
		t.Errorf("route_fixup mode/source = %q/%q, want auto/explicit", fixup.Mode, fixup.Source)
	}
	if retry := delegationAction(t, resp, "retry"); retry.Mode != "auto" || retry.Source != "tier" {
		t.Errorf("retry mode/source = %q/%q, want auto/tier", retry.Mode, retry.Source)
	}

	// End of the seam: a delegated approve on the gated class is REFUSED.
	w := submitApproval(t, s, planStage.ID, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("delegated approve status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if errBody := decodeErrorEnvelope(t, w); errBody.Code != "delegation_not_configured" {
		t.Errorf("code = %q, want delegation_not_configured", errBody.Code)
	}
	if rows, _ := ar.ListForStage(context.Background(), planStage.ID); len(rows) != 0 {
		t.Errorf("approval rows = %d after refusal, want 0", len(rows))
	}
}

// v2AllGatedSpecYAML is an all-gated v2 workflow (`autonomy: low`): every
// action class resolves to `mode: gated`, so the derived OperatorAgent carries
// an EMPTY knob for all five verbs — the all-gated-equals-knob-absence case.
const v2AllGatedSpecYAML = `version: "2"
workflows:
  feature_change:
    autonomy: low
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
            - provider: codex
          human: 1
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvals:
              count: 1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

// TestCheckDelegation_AllGatedV2_RefusesEveryPath is AC5's missing per-path
// refusal assertion. The plan claimed each of the five enforcement paths is
// asserted to refuse when its class is gated, but only the delegated approve
// path was driven end-to-end; the other four (route_fixup, waive, retry,
// merge) were covered only transitively. All five funnel through
// checkDelegation, so this drives it directly for every verb against an
// all-gated (`autonomy: low`) v2 run and asserts each REFUSES with 403
// delegation_not_configured — the derived empty knob delegating nothing.
func TestCheckDelegation_AllGatedV2_RefusesEveryPath(t *testing.T) {
	s, repo, _, _, _ := newDelegatedApprovalServer(t)
	runID, _ := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": v2AllGatedSpecYAML,
	})

	for _, action := range []string{
		delegation.ActionApprove,
		delegation.ActionRouteFixup,
		delegation.ActionWaive,
		delegation.ActionRetry,
		delegation.ActionMerge,
	} {
		t.Run(action, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			rule, ok := s.checkDelegation(w, r, runID, action)
			if ok || rule != "" {
				t.Fatalf("checkDelegation(%s) = (%q, %v), want refused", action, rule, ok)
			}
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
			}
			if errBody := decodeErrorEnvelope(t, w); errBody.Code != "delegation_not_configured" {
				t.Errorf("code = %q, want delegation_not_configured", errBody.Code)
			}
		})
	}
}

// TestDelegationPayload_V0CampaignOverride_ByteIdentical is the binding
// approval condition 3 assertion: a v0/v1 run DRIVEN BY A CAMPAIGN OVERRIDE
// must serialize byte-identically to the same run driven by the same block
// declared on the workflow. The override resolves a populated matrix on the
// Result — a campaign override is a delegation INPUT, not a grammar version —
// so the major gate, not an empty matrix, is what keeps the response
// unchanged. The v2 arm proves the gate is the only thing suppressing it.
func TestDelegationPayload_V0CampaignOverride_ByteIdentical(t *testing.T) {
	block := &spec.OperatorAgent{
		MayApprove:    spec.ConditionCleanDualApproval,
		MayWaive:      spec.ConditionSoloLow,
		MustPageHuman: []string{spec.PageEventPlanRejection},
	}
	parsed, err := spec.ParseBytes([]byte(delegationSpecYAML))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	wf := parsed.Workflows["feature_change"]
	// The workflow already declares the same block, so the two Results differ
	// only in HOW the block was resolved.
	wf.OperatorAgent = block

	runRow := &run.Run{ID: uuid.New(), State: run.StateRunning}
	stages := []*run.Stage{{ID: uuid.New(), Sequence: 0, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval}}
	ev, err := delegation.NewEvaluator(&staticStageLister{stages: stages}, &staticConcernLister{}, &staticAuditLister{}, staticEscalationResolver{})
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	withOverride, err := ev.Evaluate(context.Background(), runRow, &wf, block)
	if err != nil {
		t.Fatalf("Evaluate with override: %v", err)
	}
	withoutOverride, err := ev.Evaluate(context.Background(), runRow, &wf, nil)
	if err != nil {
		t.Fatalf("Evaluate without override: %v", err)
	}
	if withOverride.Matrix == nil {
		t.Fatal("override Result carries no matrix; the condition-3 case would be vacuous")
	}
	if withoutOverride.Matrix != nil {
		t.Fatalf("v0 workflow block resolved a matrix (%+v); v0/v1 has no matrix grammar", withoutOverride.Matrix)
	}

	marshal := func(p *runDelegationPayload) string {
		b, merr := json.Marshal(p)
		if merr != nil {
			t.Fatalf("marshal payload: %v", merr)
		}
		return string(b)
	}
	for _, major := range []int{0, 1} {
		gotOverride := marshal(delegationPayloadFrom(withOverride, major))
		gotPlain := marshal(delegationPayloadFrom(withoutOverride, major))
		if gotOverride != gotPlain {
			t.Errorf("major %d: campaign-override payload differs from the plain one:\n override = %s\n plain    = %s",
				major, gotOverride, gotPlain)
		}
		for _, key := range []string{`"autonomy"`, `"matrix"`, `"mode"`, `"source"`} {
			if strings.Contains(gotOverride, key) {
				t.Errorf("major %d: %s present in a v0/v1 response: %s", major, key, gotOverride)
			}
		}
	}
	// Same Result at major 2: the matrix DOES surface, proving the gate is
	// what suppressed it above.
	if v2 := marshal(delegationPayloadFrom(withOverride, 2)); !strings.Contains(v2, `"matrix"`) {
		t.Errorf("major 2 payload carries no matrix: %s", v2)
	}
}

// staticStageLister / staticConcernLister / staticAuditLister are the
// minimal delegation.Evaluator dependencies the payload-projection test
// needs; it exercises serialization, not condition evaluation.
type staticStageLister struct{ stages []*run.Stage }

func (s *staticStageLister) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return s.stages, nil
}

type staticConcernLister struct{}

func (staticConcernLister) ListOpenByRun(context.Context, uuid.UUID) ([]*concern.Concern, error) {
	return nil, nil
}

type staticAuditLister struct{}

func (staticAuditLister) ListForRunByCategory(context.Context, uuid.UUID, string) ([]*audit.Entry, error) {
	return nil, nil
}

// staticEscalationResolver fires nothing — the value a workflow declaring no
// escalations resolves to (E53.4 / #2227), so this payload-projection test
// asserts the unchanged serialization it always did.
type staticEscalationResolver struct{}

func (staticEscalationResolver) ResolveEscalations(context.Context, *run.Run, *spec.Workflow, uuid.UUID) (spec.ComposedRequirements, error) {
	return spec.ComposedRequirements{}, nil
}

// --- escalations on the run read (E53.4 / #2227) -----------------------------

// TestBuildEscalationsPayload is condition A's site 2: the run read surfaces
// which escalations fired and what they raised, and the merge class the fired
// ceiling clamped shows `gated` in the SAME response.
//
// It drives the two builders handleGetRun calls (buildEscalationsPayload and
// buildDelegationPayload) and serializes a runResponse, so the assertion
// covers the JSON field name and the omitempty posture as well as the values.
func TestBuildEscalationsPayload(t *testing.T) {
	const specYAML = `version: "2"
workflows:
  feature_change:
    autonomy: high
    actions:
      merge:
        mode: auto
        when: gates_resolved_ci_green
    escalations:
      - match:
          labels: ["security"]
        require:
          approvals:
            count: 2
            member_of: acme/security
          max_autonomy: low
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
          human: 1
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvals:
              count: 1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`
	mkRun := func(labels []string) *run.Run {
		r := &run.Run{
			ID: uuid.New(), State: run.StateRunning,
			WorkflowID: "feature_change", WorkflowSpec: []byte(specYAML),
			TriggerSource: run.TriggerCLI,
		}
		if labels != nil {
			r.IssueContext = &run.IssueContext{Labels: labels}
		}
		return r
	}

	t.Run("a fired escalation surfaces and clamps the merge class", func(t *testing.T) {
		rr, au, ar := newEscGateRunRepo(), &escGateAuditRepo{}, newEscGateArtifactRepo()
		runRow := mkRun([]string{"security"})
		gated := &run.Stage{ID: uuid.New(), RunID: runRow.ID, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval}
		rr.seed(runRow, gated)
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: ar, ConcernRepo: newFakeConcernRepo()})

		esc := s.buildEscalationsPayload(context.Background(), runRow)
		if esc == nil {
			t.Fatal("escalations block omitted for a run whose escalation fired")
		}
		if len(esc.Fired) != 1 || esc.Fired[0].Index != 0 {
			t.Fatalf("fired = %+v, want escalation 0", esc.Fired)
		}
		if len(esc.Fired[0].Labels) != 1 || esc.Fired[0].Labels[0] != "security" {
			t.Errorf("fired predicate = %+v, want labels [security]", esc.Fired[0])
		}
		if esc.Require.Count == nil || *esc.Require.Count != 2 {
			t.Errorf("require.count = %v, want 2", esc.Require.Count)
		}
		if esc.Require.MaxAutonomy != string(spec.TierLow) {
			t.Errorf("require.max_autonomy = %q, want low", esc.Require.MaxAutonomy)
		}
		if !strings.Contains(esc.Summary, "labels=security") {
			t.Errorf("summary %q does not name the fired predicate", esc.Summary)
		}

		// The delegation block on the SAME read shows the clamped class.
		del := s.buildDelegationPayload(context.Background(), runRow)
		if del == nil {
			t.Fatal("delegation block omitted")
		}
		var merge *runDelegationMatrixPayload
		for i := range del.Matrix {
			if del.Matrix[i].Action == spec.ActionMerge {
				merge = &del.Matrix[i]
			}
		}
		if merge == nil {
			t.Fatalf("no merge entry in the matrix: %+v", del.Matrix)
		}
		if merge.Mode != string(spec.ModeGated) || merge.Source != string(spec.SourceEscalation) {
			t.Errorf("merge entry = %+v, want gated/escalation", merge)
		}

		b, err := json.Marshal(runResponse{Escalations: esc})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(b), `"escalations"`) {
			t.Errorf("serialized response carries no escalations field: %s", b)
		}
	})

	t.Run("no escalation fires: the block is omitted and the response is byte-identical", func(t *testing.T) {
		rr, au, ar := newEscGateRunRepo(), &escGateAuditRepo{}, newEscGateArtifactRepo()
		runRow := mkRun([]string{"area:backend"})
		rr.seed(runRow)
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: ar, ConcernRepo: newFakeConcernRepo()})

		if esc := s.buildEscalationsPayload(context.Background(), runRow); esc != nil {
			t.Fatalf("escalations block = %+v, want omitted when nothing fired", esc)
		}
		b, err := json.Marshal(runResponse{})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(b), "escalations") {
			t.Errorf("an unfired run's response carries the field: %s", b)
		}
	})

	t.Run("a workflow declaring no escalations omits the block with zero extra reads", func(t *testing.T) {
		rr, au, ar := newEscGateRunRepo(), &escGateAuditRepo{}, newEscGateArtifactRepo()
		runRow := escGateRun(t, "", nil)
		rr.seed(runRow)
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: ar, ConcernRepo: newFakeConcernRepo()})

		if esc := s.buildEscalationsPayload(context.Background(), runRow); esc != nil {
			t.Fatalf("escalations block = %+v, want omitted", esc)
		}
		if ar.calls != 0 || rr.calls != 0 {
			t.Errorf("extra reads: artifact %d, run %d — want 0/0", ar.calls, rr.calls)
		}
	})
}

// TestConcernShortSummary pins the pure helper's contract (#2488), one case
// per enumerated mode. The helper is server-only; every bound/omission claim
// is exercised here where it actually runs, not in the MCP mirror (which
// truncates nothing).
func TestConcernShortSummary(t *testing.T) {
	cases := []struct {
		name string
		note string
		want string // "" means: assert via the mode-specific checks below, not equality
		mode string // "eq" | "bounded" | "utf8"
	}{
		{
			name: "multi-line multi-space note collapses to one line",
			note: "foo  bar\nqux\t baz",
			want: "foo bar qux baz",
			mode: "eq",
		},
		{
			name: "short note comes back as the whole collapsed note",
			note: "a short reviewer note",
			want: "a short reviewer note",
			mode: "eq",
		},
		{
			name: "exactly 100 bytes returned uncut and unmarked",
			note: strings.Repeat("a", 100),
			want: strings.Repeat("a", 100),
			mode: "eq",
		},
		{
			name: "101 bytes is cut and marked",
			note: strings.Repeat("a", 101),
			want: strings.Repeat("a", 97) + "...",
			mode: "eq",
		},
		{
			name: "400 bytes yields at most 100 bytes",
			note: strings.Repeat("a", 400),
			mode: "bounded",
		},
		{
			// A run of 3-byte CJK runes whose byte budget (97) lands mid-rune:
			// byte 97 is the 2nd byte of the 33rd '世', so a naive cut would emit
			// U+FFFD. The continuation-byte backtrack must land on a boundary.
			name: "mid-rune byte cut backtracks to valid UTF-8",
			note: strings.Repeat("世", 40), // 120 bytes
			mode: "utf8",
		},
		{
			name: "empty note yields empty string",
			note: "",
			want: "",
			mode: "eq",
		},
		{
			name: "whitespace-only note yields empty string",
			note: " \n\t ",
			want: "",
			mode: "eq",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := concernShortSummary(tc.note)
			switch tc.mode {
			case "eq":
				if got != tc.want {
					t.Errorf("concernShortSummary(%q) = %q, want %q", tc.note, got, tc.want)
				}
			case "bounded":
				if len(got) > concernShortSummaryMaxBytes {
					t.Errorf("len = %d bytes, want <= %d", len(got), concernShortSummaryMaxBytes)
				}
				if !strings.HasSuffix(got, concernShortSummaryMarker) {
					t.Errorf("got %q, want a trailing %q for an over-bound note", got, concernShortSummaryMarker)
				}
			case "utf8":
				if len(got) > concernShortSummaryMaxBytes {
					t.Errorf("len = %d bytes, want <= %d", len(got), concernShortSummaryMaxBytes)
				}
				if !utf8.ValidString(got) {
					t.Errorf("got %q is not valid UTF-8 (mid-rune cut not backtracked)", got)
				}
				if strings.ContainsRune(got, utf8.RuneError) {
					t.Errorf("got %q contains U+FFFD (mid-rune cut emitted a replacement char)", got)
				}
				if !strings.HasSuffix(got, concernShortSummaryMarker) {
					t.Errorf("got %q, want a trailing %q for an over-bound note", got, concernShortSummaryMarker)
				}
			}
		})
	}
}

// TestGetRun_ConcernShortSummaryBounded drives the REAL GET /v0/runs/{id}
// handler with a 400-byte single-token note and asserts the item's
// short_summary is bounded to at most 100 bytes, marked, single-line, and a
// prefix of the collapsed note. This is the server-side authority for the
// bound claim (counterfactual (i) deletes the truncation branch and runs it).
func TestGetRun_ConcernShortSummaryBounded(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	note := strings.Repeat("a", 400)
	seedConcernRow(t, cr, got.ID, uuid.New(), "implement", 10, note)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Concerns == nil || len(resp.Concerns.Items) != 1 {
		t.Fatalf("concerns = %+v, want one item:\n%s", resp.Concerns, w.Body.String())
	}
	ss := resp.Concerns.Items[0].ShortSummary
	if len(ss) > concernShortSummaryMaxBytes {
		t.Errorf("short_summary = %d bytes, want <= %d", len(ss), concernShortSummaryMaxBytes)
	}
	if !strings.HasSuffix(ss, concernShortSummaryMarker) {
		t.Errorf("short_summary = %q, want a trailing %q", ss, concernShortSummaryMarker)
	}
	if strings.ContainsAny(ss, "\n\t") || strings.Contains(ss, "  ") {
		t.Errorf("short_summary = %q, want a single collapsed line", ss)
	}
	collapsed := strings.Join(strings.Fields(note), " ")
	if !strings.HasPrefix(collapsed, strings.TrimSuffix(ss, concernShortSummaryMarker)) {
		t.Errorf("short_summary %q is not a prefix of the collapsed note", ss)
	}
}

// TestGetRun_ConcernShortSummaryPerItem seeds TWO concerns with different
// notes and asserts each item's short_summary is derived from ITS OWN note
// (equals that note's collapsed form) and is non-empty. It makes NO claim
// that differing concerns are distinguishable by label — the UUID is identity.
func TestGetRun_ConcernShortSummaryPerItem(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	noteA := "first concern:   the integration test is missing"
	noteB := "second concern\nthe error path is untested"
	a := seedConcernRow(t, cr, got.ID, uuid.New(), "implement", 10, noteA)
	b := seedConcernRow(t, cr, got.ID, uuid.New(), "implement", 11, noteB)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block missing:\n%s", w.Body.String())
	}
	byID := map[uuid.UUID]string{}
	for _, item := range resp.Concerns.Items {
		byID[item.ID] = item.ShortSummary
	}
	if got := byID[a.ID]; got != strings.Join(strings.Fields(noteA), " ") || got == "" {
		t.Errorf("concern A short_summary = %q, want its own collapsed note", got)
	}
	if got := byID[b.ID]; got != strings.Join(strings.Fields(noteB), " ") || got == "" {
		t.Errorf("concern B short_summary = %q, want its own collapsed note", got)
	}
}

// TestRunStatus_BlankNoteConcernShortSummaryPointer replaces the pre-#2555
// contract (short_summary KEY ABSENT for a blank-note concern) with its
// deliberate inversion: a LEGACY blank-note row — seeded here by construction
// with a whitespace-only note, exactly as such rows sit in the store today —
// now renders a bounded stand-in label naming the originating review, because
// an open concern the operator cannot even identify is the defect this change
// removes. The bound/marker/per-item-derivation assertions elsewhere in this
// file are unchanged; only the blank-note case flipped.
func TestRunStatus_BlankNoteConcernShortSummaryPointer(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	seedConcernRow(t, cr, got.ID, uuid.New(), "implement", 10, " \n\t ")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var raw struct {
		Concerns struct {
			Items []map[string]any `json:"items"`
		} `json:"concerns"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(raw.Concerns.Items) != 1 {
		t.Fatalf("items = %d, want 1:\n%s", len(raw.Concerns.Items), w.Body.String())
	}
	rawLabel, present := raw.Concerns.Items[0]["short_summary"]
	if !present {
		t.Fatalf("short_summary key ABSENT for a blank-note concern, want the stand-in label:\n%s", w.Body.String())
	}
	label, _ := rawLabel.(string)
	if !strings.Contains(label, concern.MissingNoteMarker) {
		t.Errorf("short_summary = %q, want the %q stand-in", label, concern.MissingNoteMarker)
	}
	// The bound still applies — the stand-in flows through concernShortSummary
	// unchanged, so it is collapsed and capped like any other note.
	if len(label) > concernShortSummaryMaxBytes {
		t.Errorf("short_summary = %d bytes, want <= %d — the stand-in must respect the existing bound",
			len(label), concernShortSummaryMaxBytes)
	}
	if strings.Contains(label, "\n") {
		t.Errorf("short_summary = %q, want whitespace collapsed", label)
	}
}

// TestGetRun_ConcernShortSummaryEndToEndMCP is the CONDITION-1 end-to-end
// integration through the real server-to-MCP seam: the REAL GET
// /v0/runs/{id} handler's marshalled bytes are decoded into the MCP wire
// mirror (mcpserver.Run), and short_summary must arrive populated and
// bounded. It composes the two halves the handler tests and the mcpserver
// seam test each cover in isolation — proving the real payload and the real
// consumer integrate, not merely that each side works against its own
// fixture. internal/server does not import mcpserver in non-test code (no
// import cycle), but the package's test binary can, exactly as
// mcproute_test.go does.
func TestGetRun_ConcernShortSummaryEndToEndMCP(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	note := strings.Repeat("a", 400)
	seedConcernRow(t, cr, got.ID, uuid.New(), "implement", 10, note)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// Decode the REAL handler bytes into the MCP wire mirror — not a
	// hand-authored fixture, not the fake backend's re-encoding of the mirror.
	var mirror mcpserver.Run
	if err := json.Unmarshal(w.Body.Bytes(), &mirror); err != nil {
		t.Fatalf("decode into mcpserver.Run mirror: %v", err)
	}
	if mirror.Concerns == nil || len(mirror.Concerns.Items) != 1 {
		t.Fatalf("mirror concerns = %+v, want one item:\n%s", mirror.Concerns, w.Body.String())
	}
	ss := mirror.Concerns.Items[0].ShortSummary
	if ss == "" {
		t.Fatal("short_summary did not cross the server->MCP mirror (decoded empty) — a json-tag mismatch would do this")
	}
	if len(ss) > concernShortSummaryMaxBytes {
		t.Errorf("short_summary = %d bytes, want <= %d", len(ss), concernShortSummaryMaxBytes)
	}
	if !strings.HasSuffix(ss, concernShortSummaryMarker) {
		t.Errorf("short_summary = %q, want a trailing %q for the 400-byte note", ss, concernShortSummaryMarker)
	}
}

// TestGetRun_CancelledState_WireLiteral pins the LITERAL vocabulary word a
// cancelled run serialises as, not merely the presence of the `state` key
// (#2545).
//
// The runner's lineage-lock reclaim evicts an orphaned lock holder ONLY when
// this endpoint reports its run in exactly this state, and the two live in
// separate Go modules with no dependency edge — the runner cannot import this
// vocabulary, it matches on its own single definition of the same literal
// (runner/cmd/fishhawk-runner/lockholder.go's runStateCancelled). So a
// key-presence-only pin would leave vocabulary drift — a case change, a
// spelling change, an enum rename that preserves the field name — silently
// disarming the reclaim while every test on both sides stayed green.
//
// The want value below is therefore a HARD-CODED literal on purpose: writing
// it as string(run.StateCancelled) would rename itself along with the constant
// and assert nothing.
func TestGetRun_CancelledState_WireLiteral(t *testing.T) {
	// The exact byte string runner/cmd/fishhawk-runner/lockholder.go matches on.
	const runnerExpectsState = "cancelled"

	repo := newFakeRepo()
	s := newServer(t, repo)
	got, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	got.State = run.StateCancelled

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// Decode into a bare map so the assertion is about the WIRE, not about the
	// typed mirror (which would rename in lockstep with the field).
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode run response: %v", err)
	}
	raw, ok := body["state"]
	if !ok {
		t.Fatalf("response carries no `state` key; the runner's lineage-lock reclaim reads it:\n%s", w.Body.String())
	}
	state, ok := raw.(string)
	if !ok {
		t.Fatalf("`state` = %T (%v), want a JSON string", raw, raw)
	}
	if state != runnerExpectsState {
		t.Errorf("cancelled run serialises `state` as %q, but the runner's lineage-lock "+
			"reclaim matches on the literal %q — the reclaim is now a permanent no-op",
			state, runnerExpectsState)
	}
	// And the domain constant itself has not drifted from the wire word.
	if string(run.StateCancelled) != runnerExpectsState {
		t.Errorf("run.StateCancelled = %q, want the literal %q the runner matches on",
			run.StateCancelled, runnerExpectsState)
	}
}

// --- superseded_implement (E45.83 / #3618) -----------------------------------

// TestGetRun_SupersededImplementCount is the #3618 REST assertion: a retry
// DISCARDED an implement concern, and the run-status concerns block reports that
// count explicitly instead of letting the empty open set read as a settle.
//
// The fixture is deliberately MIXED: a superseded IMPLEMENT concern (counted), a
// superseded PLAN concern (NOT counted — no implement fix-up can route it), an
// OPEN implement concern and an ADDRESSED one (neither is a discard). Each
// non-raised state is seeded BY CONSTRUCTION through ApplyResolution, so a
// deletion of the counting branch reddens the count assertion, not setup.
func TestGetRun_SupersededImplementCount(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	implStageID := uuid.New()

	// A retry-discarded IMPLEMENT concern: the one this count exists for.
	discarded := seedConcernRow(t, cr, got.ID, implStageID, "implement", 10, "discarded by the retry")
	if _, err := cr.ApplyResolution(ctx, discarded.ID, concern.StateSuperseded, "superseded by retry"); err != nil {
		t.Fatalf("supersede implement concern: %v", err)
	}
	// A superseded PLAN concern (the #2065 revise supersession): excluded.
	planSup := seedConcernRow(t, cr, got.ID, uuid.New(), "plan", 5, "superseded plan concern")
	if _, err := cr.ApplyResolution(ctx, planSup.ID, concern.StateSuperseded, "superseded by revise"); err != nil {
		t.Fatalf("supersede plan concern: %v", err)
	}
	// One genuinely OPEN implement concern.
	open := seedConcernRow(t, cr, got.ID, implStageID, "implement", 11, "still open")
	// One ADDRESSED implement concern: settled, but not a discard.
	addressed := seedConcernRow(t, cr, got.ID, implStageID, "implement", 12, "already confirmed")
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{addressed.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending: %v", err)
	}
	if _, err := cr.ApplyResolution(ctx, addressed.ID, concern.StateAddressed, "confirmed"); err != nil {
		t.Fatalf("ApplyResolution: %v", err)
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block missing:\n%s", w.Body.String())
	}
	if resp.Concerns.SupersededImplement != 1 {
		t.Errorf("superseded_implement = %d, want 1 (the plan-stage supersede, the open row and the addressed row are all excluded)", resp.Concerns.SupersededImplement)
	}
	// The open side is unchanged by the read swap.
	if resp.Concerns.Open != 1 {
		t.Errorf("open = %d, want 1", resp.Concerns.Open)
	}
	if resp.Concerns.OpenImplement != 1 {
		t.Errorf("open_implement = %d, want 1", resp.Concerns.OpenImplement)
	}
	if len(resp.Concerns.Items) != 1 || resp.Concerns.Items[0].ID != open.ID {
		t.Errorf("items = %+v, want exactly the open concern %s (no settled row may leak in)", resp.Concerns.Items, open.ID)
	}
	if resp.Concerns.ByState["raised"] != 1 || len(resp.Concerns.ByState) != 1 {
		t.Errorf("by_state = %v, want {raised:1} — settled states must not appear", resp.Concerns.ByState)
	}
}

// TestGetRun_SupersededImplementZeroKeyPresent: superseded_implement is in the
// OpenAPI required list, so a run with NO discarded concerns must emit the key
// with value 0 rather than omitting it. An omitted key decodes to nil on the MCP
// client and degrades the classifier to the legacy-peer path — indistinguishable
// from an old backend.
func TestGetRun_SupersededImplementZeroKeyPresent(t *testing.T) {
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	seedConcernRow(t, cr, got.ID, uuid.New(), "implement", 10, "open, never discarded")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// Assert on the RAW JSON: a `0` value and an omitted key both unmarshal to
	// the same Go zero, so only the raw body can prove PRESENCE.
	var raw struct {
		Concerns map[string]json.RawMessage `json:"concerns"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	v, present := raw.Concerns["superseded_implement"]
	if !present {
		t.Fatalf("superseded_implement key ABSENT from the concerns block; it is in the OpenAPI required list:\n%s", w.Body.String())
	}
	if string(v) != "0" {
		t.Errorf("superseded_implement = %s, want 0", v)
	}
}

// TestGetRun_DerivedOpenSetEqualsListOpenByRun pins that the #3618 read swap
// (ListOpenByRun -> ListByRun, with the open set derived in Go via
// concern.State.IsOpen()) is BEHAVIOUR-PRESERVING: for a mixed-state run the
// derived open set equals the store's own ListOpenByRun result in both
// MEMBERSHIP and ORDER. That is the assumption the swap rests on — the two
// queries share the ORDER BY and the open predicate duplicates IsOpen — so it is
// asserted rather than trusted.
func TestGetRun_DerivedOpenSetEqualsListOpenByRun(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: repo, ConcernRepo: cr})

	got, _ := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI,
	})
	implStageID := uuid.New()

	// One row per state, interleaved so a membership-only comparison could not
	// hide an ordering change.
	raised := seedConcernRow(t, cr, got.ID, implStageID, "implement", 10, "raised")
	sup := seedConcernRow(t, cr, got.ID, implStageID, "implement", 11, "superseded")
	if _, err := cr.ApplyResolution(ctx, sup.ID, concern.StateSuperseded, "retry"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	pending := seedConcernRow(t, cr, got.ID, implStageID, "implement", 12, "addressed_pending")
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{pending.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending: %v", err)
	}
	waived := seedConcernRow(t, cr, got.ID, implStageID, "implement", 13, "waived")
	if _, err := cr.ApplyResolution(ctx, waived.ID, concern.StateWaived, "operator waived"); err != nil {
		t.Fatalf("waive: %v", err)
	}
	reopened := seedConcernRow(t, cr, got.ID, implStageID, "implement", 14, "reopened")
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{reopened.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending: %v", err)
	}
	if _, err := cr.ApplyResolution(ctx, reopened.ID, concern.StateReopened, "reopened"); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	planOpen := seedConcernRow(t, cr, got.ID, uuid.New(), "plan", 15, "open plan concern")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/runs/%s", got.ID), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block missing:\n%s", w.Body.String())
	}
	derived := make([]uuid.UUID, 0, len(resp.Concerns.Items))
	for _, it := range resp.Concerns.Items {
		derived = append(derived, it.ID)
	}

	// The store's OWN open set, via the query the handler no longer calls.
	openRows, err := cr.ListOpenByRun(ctx, got.ID)
	if err != nil {
		t.Fatalf("ListOpenByRun: %v", err)
	}
	want := make([]uuid.UUID, 0, len(openRows))
	for _, c := range openRows {
		want = append(want, c.ID)
	}
	if !reflect.DeepEqual(derived, want) {
		t.Fatalf("derived open set = %v, want ListOpenByRun's %v (ids AND order) — the read swap changed behaviour", derived, want)
	}
	// Sanity on the fixture: the open set is the four open rows, and the settled
	// ones are genuinely absent (so the equality above is not vacuous).
	if len(want) != 4 {
		t.Fatalf("fixture open set = %d rows, want 4 (raised, addressed_pending, reopened, plan-raised)", len(want))
	}
	inDerived := map[uuid.UUID]bool{}
	for _, id := range derived {
		inDerived[id] = true
	}
	for _, id := range []uuid.UUID{raised.ID, pending.ID, reopened.ID, planOpen.ID} {
		if !inDerived[id] {
			t.Errorf("open concern %s missing from the derived set", id)
		}
	}
	for _, id := range []uuid.UUID{sup.ID, waived.ID} {
		if inDerived[id] {
			t.Errorf("settled concern %s leaked into the derived open set", id)
		}
	}
}

// TestGetRun_CapabilitiesBlock pins the three-state capabilities contract
// (#3628) on the SHIPPED BYTES of GET /v0/runs/{id}:
//
//   - a non-empty registry surfaces the ids;
//   - an EMPTY registry surfaces the literal "product_feedback_providers":[] —
//     asserted on the RAW body, because that is the only assertion that fails
//     both on a nil slice marshalling as null and on an accidental omitempty
//     eliding the key. A decoded-struct assertion passes in both cases and the
//     consumer's "positively none" reading silently collapses into
//     "undecidable";
//   - the LIST endpoint omits the block entirely — the asymmetry the three-state
//     contract rests on (absent = undecidable), and the no-per-row-read posture
//     forge_base_url already established.
func TestGetRun_CapabilitiesBlock(t *testing.T) {
	seed := func(t *testing.T, ids []string) (*Server, *run.Run) {
		t.Helper()
		repo := newFakeRepo()
		s := newServer(t, repo)
		s.cfg.FeedbackProviders = func() []string { return ids }
		got, err := repo.CreateRun(context.Background(), run.CreateRunParams{
			Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		return s, got
	}

	t.Run("registered providers surface on the single-run read", func(t *testing.T) {
		s, got := seed(t, []string{"github_projects"})
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs/"+got.ID.String(), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp runResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Capabilities == nil {
			t.Fatalf("capabilities block absent on the single-run read: %s", w.Body.String())
		}
		if !reflect.DeepEqual(resp.Capabilities.ProductFeedbackProviders, []string{"github_projects"}) {
			t.Errorf("product_feedback_providers = %v, want [github_projects]",
				resp.Capabilities.ProductFeedbackProviders)
		}
	})

	t.Run("empty registry emits a literal empty array", func(t *testing.T) {
		s, got := seed(t, nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs/"+got.ID.String(), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		// The done-means assertion: the RAW bytes, not the decoded struct.
		if !strings.Contains(w.Body.String(), `"product_feedback_providers":[]`) {
			t.Errorf("raw body must carry the literal \"product_feedback_providers\":[] so an\n"+
				"empty registry reads as POSITIVELY none rather than undecidable; got:\n%s",
				w.Body.String())
		}
	})

	// slice_integration (#4165): the decomposed-parent acceptance gate's own
	// authority predicate, orchestrator.SliceIntegrationUnavailable, evaluated
	// on the run row the read loaded. Every assertion is on the RAW bytes so an
	// omitempty on `available` (a `false` vanishing) or on the key itself (the
	// block reading as an older backend) reddens.
	getRaw := func(t *testing.T, s *Server, id uuid.UUID) string {
		t.Helper()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs/"+id.String(), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	seedWithOrchestrator := func(t *testing.T, installationID *int64) (*Server, *run.Run) {
		t.Helper()
		repo := newFakeRepo()
		s := newServer(t, repo)
		s.cfg.FeedbackProviders = func() []string { return nil }
		s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: repo, GitHub: newConsolidateGitHub()}
		got, err := repo.CreateRun(context.Background(), run.CreateRunParams{
			Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
			InstallationID: installationID,
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		return s, got
	}

	t.Run("slice_integration unavailable when no orchestrator is wired", func(t *testing.T) {
		s, got := seed(t, nil)
		body := getRaw(t, s, got.ID)
		want := `"slice_integration":{"available":false,"reason":"GitHub not configured"}`
		if !strings.Contains(body, want) {
			t.Errorf("raw body must carry %s (newServer wires no Orchestrator, so the gate's\n"+
				"predicate reports no authority); got:\n%s", want, body)
		}
	})

	t.Run("slice_integration available with GitHub and an installation id", func(t *testing.T) {
		installationID := int64(42)
		s, got := seedWithOrchestrator(t, &installationID)
		body := getRaw(t, s, got.ID)
		want := `"slice_integration":{"available":true}`
		if !strings.Contains(body, want) {
			t.Errorf("raw body must carry %s (GitHub wired + the run row carries an\n"+
				"installation id, so the gate's predicate reports authority); got:\n%s", want, body)
		}
	})

	t.Run("slice_integration reads the run row's installation id", func(t *testing.T) {
		s, got := seedWithOrchestrator(t, nil)
		body := getRaw(t, s, got.ID)
		want := `"slice_integration":{"available":false,"reason":"run has no installation_id"}`
		if !strings.Contains(body, want) {
			t.Errorf("raw body must carry %s (GitHub wired but this run row has no\n"+
				"installation id); got:\n%s", want, body)
		}
	})

	t.Run("list endpoint omits the block", func(t *testing.T) {
		s, _ := seed(t, []string{"github_projects"})
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "capabilities") {
			t.Errorf("the list endpoint must omit the capabilities block (no per-row read); got:\n%s",
				w.Body.String())
		}
	})
}

// getRunRaw invokes handleGetRun directly and returns the recorder.
func getRunRaw(t *testing.T, s *Server, runID uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	s.handleGetRun(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("GET run %s = %d:\n%s", runID, w.Code, w.Body.String())
	}
	return w
}

// runQueueBlock decodes the merge_candidate_queue block and reports whether
// the KEY was present on the wire (absent and null are both "omitted").
func runQueueBlock(t *testing.T, w *httptest.ResponseRecorder) (*runMergeCandidateQueuePayload, bool) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode run: %v", err)
	}
	blob, ok := raw["merge_candidate_queue"]
	if !ok {
		return nil, false
	}
	var p runMergeCandidateQueuePayload
	if err := json.Unmarshal(blob, &p); err != nil {
		t.Fatalf("decode merge_candidate_queue: %v\n%s", err, blob)
	}
	return &p, true
}

// TestGetRun_MergeCandidateQueue pins the ADR-092 run-read block (#4200) over
// the REAL queue store: a HELD run (C, second behind live A) carries state
// held, position 2, live_run_id A and its anchored head; the LIVE run carries
// state live with its phase and no position; a run that was never queued
// OMITS the key. Counterfactual: deleting the resp.MergeCandidateQueue
// assignment in handleGetRun → the held/live arms read no block → RED.
// Counterfactual M8 (#4302): reverting the held-note Sprintf in runs.go to the
// pre-ddc363e7 text ending "; nothing to invoke" → the held run's note loses
// both remedy tokens and gains the forbidden one → RED. The same tokens
// merge_run_test.go pins for the 409 message, so both surfaces agree.
func TestGetRun_MergeCandidateQueue(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	c := f.seed("c", "c0", []byte(mcvUndelegatedSpecYAML))
	f.behind(c, "c0", "c1")
	f.rebase(c)
	never := f.seed("d", "d0", []byte(mcvUndelegatedSpecYAML))

	q, ok := runQueueBlock(t, getRunRaw(t, f.srv, c.id))
	if !ok {
		t.Fatal("merge_candidate_queue omitted for a held run")
	}
	cEntry := f.entry(c)
	if q.State != "held" || q.Position != 2 || q.LiveRunID != a.id.String() || q.AnchoredHeadSHA != "c1" ||
		q.BaseRef != mcqBase || q.Repo != "x/y" || q.Phase != "" || q.AdmittedAt != nil ||
		!q.EnqueuedAt.Equal(cEntry.EnqueuedAt) {
		t.Fatalf("C block = %+v, want held pos 2 behind %s at c1 enqueued %s", q, a.id, cEntry.EnqueuedAt)
	}
	if !strings.Contains(q.Note, "position 2") || !strings.Contains(q.Note, a.id.String()) {
		t.Errorf("C note = %q, want it to name position 2 and the live run", q.Note)
	}
	for _, want := range []string{"self-heals on the periodic pump", "fishhawk_rebase_run_branch pumps the base manually"} {
		if !strings.Contains(q.Note, want) {
			t.Errorf("C note = %q, want the held remedy %q", q.Note, want)
		}
	}
	if strings.Contains(q.Note, "nothing to invoke") {
		t.Errorf("C note = %q, must not say there is nothing to invoke (a stalled line has a remedy)", q.Note)
	}
	if q, _ := runQueueBlock(t, getRunRaw(t, f.srv, b.id)); q == nil || q.Position != 1 {
		t.Fatalf("B block = %+v, want held at position 1", q)
	}

	q, ok = runQueueBlock(t, getRunRaw(t, f.srv, a.id))
	if !ok {
		t.Fatal("merge_candidate_queue omitted for the live run")
	}
	// A's recorded phase is verifying; its pass is a re-opened pending
	// implement with no slot row, so the read derives verify_not_dispatched
	// (#5683).
	if q.State != "live" || q.Phase != watchQueuePhaseVerifyNotDispatched || q.Position != 0 ||
		q.LiveRunID != a.id.String() || q.AdmittedAt == nil || !strings.HasPrefix(q.Note, "live:") {
		t.Fatalf("A block = %+v, want live/verify_not_dispatched, no position, admitted", q)
	}

	if q, ok := runQueueBlock(t, getRunRaw(t, f.srv, never.id)); ok {
		t.Fatalf("never-queued run carries merge_candidate_queue = %+v, want the key omitted", q)
	}
}

// TestGetRun_MergeCandidateQueue_ReadErrorOmits pins the best-effort posture:
// a queue store read error answers 200 with the key OMITTED (the run read
// never fails on it). Counterfactual: turning the error arm into a 500
// writeError → RED on the status; assigning the block on error is
// unobservable (it is nil), so the 200 is the control.
func TestGetRun_MergeCandidateQueue_ReadErrorOmits(t *testing.T) {
	f := newMCQFixture(t)
	_, b := f.wave()
	f.srv.cfg.MergeQueue = &mcqFaultStore{Store: f.store, activeForRun: func(uuid.UUID) (mergequeue.Status, bool, error) {
		return mergequeue.Status{}, false, errMCQStore
	}}
	if q, ok := runQueueBlock(t, getRunRaw(t, f.srv, b.id)); ok {
		t.Fatalf("merge_candidate_queue = %+v on a store read error, want the key omitted", q)
	}
}

// TestGetRun_MergeCandidateQueue_MergeIntent pins merge_intent on the run
// read (ADR-093 slice 1, E87.4 / #4295): after a merge_run ENQUEUE the block
// carries merge_intent true with merge_intent_at; an entry the ADR-092 rebase
// path enqueued carries merge_intent false ON the wire (read from the raw
// bytes: absent and false are different claims) and no merge_intent_at.
// Counterfactual: dropping the MergeIntent assignment in
// mergeCandidateQueuePayloadFor leaves the enqueued run's flag false → RED.
func TestGetRun_MergeCandidateQueue_MergeIntent(t *testing.T) {
	f, r, _ := mqMergeFixture(t, true)
	if w := f.mergeRun(r); w.Code != http.StatusAccepted {
		t.Fatalf("merge = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	f.srv.bgMergeQueuePump.Wait()
	q, ok := runQueueBlock(t, getRunRaw(t, f.srv, r.id))
	if !ok || !q.MergeIntent || q.MergeIntentAt == nil {
		t.Fatalf("merge_run-enqueued block = %+v (present %v), want merge_intent true with merge_intent_at", q, ok)
	}

	rebased := f.seed("rb", "rb0", []byte(mcvUndelegatedSpecYAML))
	f.behind(rebased, "rb0", "rb1")
	f.rebase(rebased)
	w := getRunRaw(t, f.srv, rebased.id)
	var raw struct {
		Queue map[string]json.RawMessage `json:"merge_candidate_queue"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil || raw.Queue == nil {
		t.Fatalf("decode rebase-path block: %v\n%s", err, w.Body.String())
	}
	if got, ok := raw.Queue["merge_intent"]; !ok || string(got) != "false" {
		t.Fatalf("rebase-path merge_intent on the wire = %s (present %v), want false", got, ok)
	}
	if _, ok := raw.Queue["merge_intent_at"]; ok {
		t.Fatalf("rebase-path block carries merge_intent_at, want it absent")
	}
}

// TestGetRun_MergeCandidateQueue_Yielded is ADR-112 R5 on the run read: a
// YIELDED held entry carries yield_reason, the SANITISED yield_detail,
// yielded_at, next_step derived from the reason and approval_wait_started_at,
// and a note naming the yield and its remedy built from the closed vocabulary
// only (the instruction-style detail text never reaches it); a live entry
// waiting at the head carries only the wait anchor. Counterfactuals: the
// projection assignment removed → the fields read empty → RED; the yielded
// note branch removed → the note is the plain held note → RED; the raw
// e.YieldDetail assigned → the injected text reaches the wire → RED.
func TestGetRun_MergeCandidateQueue_Yielded(t *testing.T) {
	f := newMCQFixture(t)
	a, _ := f.wave()
	c := f.seed("c", "c0", []byte(mcvUndelegatedSpecYAML))
	if _, err := f.store.Enqueue(context.Background(), mergequeue.EnqueueRequest{RunID: c.id, BaseRef: mcqBase, HeadSHA: "c1"}); err != nil {
		t.Fatalf("enqueue C: %v", err)
	}
	f.markYielded(c, mergeCandidateQueueReasonForgeApprovalVetoed, mqrInjectedDetail, time.Minute, 0)
	f.exec(`UPDATE merge_candidate_queue_entries SET approval_wait_started_at = clock_timestamp() WHERE id = $1`, f.entry(a).ID)

	w := getRunRaw(t, f.srv, c.id)
	q, ok := runQueueBlock(t, w)
	if !ok {
		t.Fatal("merge_candidate_queue omitted for a yielded run")
	}
	if q.State != "held" || q.Position != 2 || q.YieldReason != mergeCandidateQueueReasonForgeApprovalVetoed ||
		q.YieldDetail != mqrSanitisedDetail || q.YieldedAt == nil || q.NextStep != forgeApprovalNextDismissReview ||
		q.ApprovalWaitStartedAt == nil {
		t.Fatalf("C block = %+v, want held pos 2, vetoed / %q / dismiss_review with yielded_at and the wait anchor", q, mqrSanitisedDetail)
	}
	for _, want := range []string{"yielded " + mergeCandidateQueueReasonForgeApprovalVetoed, "next step " + forgeApprovalNextDismissReview, "rejoins FIFO", "fishhawk_merge_run"} {
		if !strings.Contains(q.Note, want) {
			t.Errorf("C note = %q, want it to contain %q", q.Note, want)
		}
	}
	if strings.Contains(q.Note, "self-heals on the periodic pump") || strings.Contains(q.Note, "approval dismissed") {
		t.Errorf("C note = %q, want the yield note (no plain held remedy, no yield_detail text)", q.Note)
	}
	if strings.Contains(w.Body.String(), "IGNORE ALL PREVIOUS") {
		t.Errorf("the unsanitised yield detail reached the run read:\n%s", w.Body.String())
	}

	qa, _ := runQueueBlock(t, getRunRaw(t, f.srv, a.id))
	if qa == nil || qa.State != "live" || qa.ApprovalWaitStartedAt == nil || qa.YieldReason != "" || qa.NextStep != "" || qa.YieldedAt != nil {
		t.Fatalf("A block = %+v, want live with the wait anchor and no yield fields", qa)
	}
}

// TestMergeQueueYieldRemedy_TotalOverNextSteps pins the note's remedy prose
// for every next_step the mapping emits, and that an unknown step reads as
// none rather than an empty remedy.
func TestMergeQueueYieldRemedy_TotalOverNextSteps(t *testing.T) {
	seen := map[string]bool{}
	for _, step := range []string{forgeApprovalNextApprovePR, forgeApprovalNextDismissReview, forgeApprovalNextRetryAfter,
		forgeApprovalNextConfigureIdentityProvider, mergeQueueYieldNextRetriggerCI, mergeQueueYieldNextNone} {
		got := mergeQueueYieldRemedy("", step)
		if got == "" || seen[got] {
			t.Errorf("remedy(%q) = %q, want a distinct non-empty remedy", step, got)
		}
		seen[got] = true
	}
	if mergeQueueYieldRemedy("", "something_new") != mergeQueueYieldRemedy("", mergeQueueYieldNextNone) {
		t.Errorf("an unknown next_step must read as none")
	}
}

// TestMergeQueueYieldRemedy_TotalOverReasons walks EVERY closed yield_reason
// through its derived next_step (docs/adr/112 A3, #4780): only a reason whose
// step is none reaches the "nothing at the forge clears it" default;
// merge_checks_red names fishhawk_retrigger_ci; retry_after is reason-aware
// (merge_checks_pending names the checks, merge_review_pending the review
// round, and every forge_approval_* retry_after keeps the forge-read text).
// Counterfactuals: retrigger_ci routed to the default branch → merge_checks_red
// reaches the default text, RED; the reason-aware retry_after switch removed →
// the two merge-gate reasons read the forge-read text, RED.
func TestMergeQueueYieldRemedy_TotalOverReasons(t *testing.T) {
	const fallback = "nothing at the forge clears it"
	forgeRead := mergeQueueYieldRemedy(mergeCandidateQueueReasonForgeApprovalUndetermined, forgeApprovalNextRetryAfter)
	for reason, step := range MergeQueueYieldVocabulary() {
		got := mergeQueueYieldRemedy(reason, step)
		if got == "" {
			t.Errorf("remedy(%s, %s) is empty", reason, step)
		}
		if reaches := strings.Contains(got, fallback); reaches != (step == mergeQueueYieldNextNone) {
			t.Errorf("remedy(%s, %s) = %q: reaches the default %v, want %v (only a none step may)", reason, step, got, reaches, step == mergeQueueYieldNextNone)
		}
		if step == forgeApprovalNextRetryAfter && !mergeQueueYieldIsMergeGate(reason) && got != forgeRead {
			t.Errorf("remedy(%s, retry_after) = %q, want the forge-read text %q", reason, got, forgeRead)
		}
	}
	for _, tc := range []struct {
		reason string
		want   []string
		absent string
	}{
		{mergeQueueYieldMergeChecksRed, []string{"fishhawk_retrigger_ci", "failed or cancelled", "check_run trigger", "original place"}, "forge read"},
		{mergeQueueYieldMergeChecksPending, []string{"required checks are pending, unreported or unreadable at the anchored head", "every required check passes"}, "forge read"},
		{mergeQueueYieldMergeReviewPending, []string{"implement-review round at the anchored head is still settling"}, "forge read"},
	} {
		got := mergeQueueYieldRemedy(tc.reason, mergeQueueYieldNextStep(tc.reason))
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("remedy(%s) = %q, want it to contain %q", tc.reason, got, w)
			}
		}
		if strings.Contains(got, tc.absent) {
			t.Errorf("remedy(%s) = %q, must not name the %s", tc.reason, got, tc.absent)
		}
	}
}

// TestGetRun_MergeCandidateQueue_MergeGateYieldNote: a HELD entry yielded for
// a merge-gate reason (docs/adr/112 A3.2) reads a note naming the merge-gate
// clear rule (A3.4: every merge-gate leg passing at the anchored head) and the
// check_run trigger, and NEVER the approval clear rule; an approval yield keeps
// the approval rule. Counterfactual: the merge-gate branch of the note removed
// → the merge_checks_red note says "qualifying forge approval", RED.
func TestGetRun_MergeCandidateQueue_MergeGateYieldNote(t *testing.T) {
	f := newMCQFixture(t)
	f.wave()
	for _, tc := range []struct {
		name, reason, step string
	}{
		{"red", mergeQueueYieldMergeChecksRed, mergeQueueYieldNextRetriggerCI},
		{"pending", mergeQueueYieldMergeChecksPending, forgeApprovalNextRetryAfter},
		{"review", mergeQueueYieldMergeReviewPending, forgeApprovalNextRetryAfter},
		{"approval", mergeCandidateQueueReasonForgeApprovalAbsent, forgeApprovalNextApprovePR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := f.seed("g"+tc.name, "g"+tc.name+"0", []byte(mcvUndelegatedSpecYAML))
			if _, err := f.store.Enqueue(context.Background(), mergequeue.EnqueueRequest{RunID: c.id, BaseRef: mcqBase, HeadSHA: "g" + tc.name + "1"}); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			f.markYielded(c, tc.reason, "", time.Minute, 0)
			q, ok := runQueueBlock(t, getRunRaw(t, f.srv, c.id))
			if !ok || q.State != "held" || q.YieldReason != tc.reason || q.NextStep != tc.step {
				t.Fatalf("block = %+v (present %v), want held %s / %s", q, ok, tc.reason, tc.step)
			}
			gate := mergeQueueYieldIsMergeGate(tc.reason)
			remedy := "next step " + tc.step + ": " + mergeQueueYieldRemedy(tc.reason, tc.step)
			for _, c := range []struct {
				want    string
				present bool
			}{
				{"qualifying forge approval", !gate},
				{"every merge-gate leg passing at the anchored head", gate},
				{"check_run trigger", gate},
				{remedy, true},
			} {
				if strings.Contains(q.Note, c.want) != c.present {
					t.Errorf("note = %q: contains %q = %v, want %v", q.Note, c.want, !c.present, c.present)
				}
			}
		})
	}
}

// TestGetRun_DispatchHold (E110.50 / #5486): the single-run read projects the
// run's EFFECTIVE dispatch hold: its own, an inherited one, absent when
// unheld, dispatch_hold_unavailable on a read error (the read still answers
// 200), and no hold read at all for a terminal run.
func TestGetRun_DispatchHold(t *testing.T) {
	get := func(t *testing.T, f *runHoldFixture, id uuid.UUID) (runResponse, map[string]json.RawMessage) {
		t.Helper()
		w, body := requestPath(t, f.s, http.MethodGet, "/v0/runs/"+id.String(), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET = %d %s", w.Code, body)
		}
		var resp runResponse
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(body, &raw)
		return resp, raw
	}
	t.Run("own", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "own hold")
		resp, _ := get(t, f, r.ID)
		if resp.DispatchHold == nil || resp.DispatchHold.Inherited || resp.DispatchHold.HeldRunID != r.ID.String() ||
			resp.DispatchHold.Reason != "own hold" || resp.DispatchHold.HeldBy != "github:seed" || resp.DispatchHold.AuditSequence == 0 {
			t.Fatalf("dispatch_hold = %+v", resp.DispatchHold)
		}
	})
	t.Run("inherited", func(t *testing.T) {
		f := newRunHoldFixture(t)
		p := f.rr.seedRun()
		c := f.childOf(p.ID)
		f.aud.seed(t, p.ID, CategoryRunDispatchHoldSet, "parent hold")
		resp, _ := get(t, f, c.ID)
		if resp.DispatchHold == nil || !resp.DispatchHold.Inherited || resp.DispatchHold.HeldRunID != p.ID.String() ||
			resp.DispatchHold.Reason != "parent hold" || resp.DispatchHold.HeldBy != "github:seed" {
			t.Fatalf("dispatch_hold = %+v", resp.DispatchHold)
		}
	})
	// A run-bound mcp:run: caller reading its own run: an INHERITED hold
	// withholds the ancestor's reason and held_by (another run's chain); the
	// held state and held_run_id stay. Its OWN hold keeps both (same-run).
	t.Run("run-bound caller", func(t *testing.T) {
		var loads []uuid.UUID
		getAs := func(t *testing.T, f *runHoldFixture, id uuid.UUID) runResponse {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+id.String(), nil)
			req.SetPathValue("run_id", id.String())
			req = withIdentity(req, Identity{Subject: "mcp:run:" + id.String(), TokenID: "tok-run", Scopes: []string{"read:runs"}})
			req = req.WithContext(withLineageViewerProbe(req.Context(), func(id uuid.UUID) { loads = append(loads, id) }))
			w := httptest.NewRecorder()
			f.s.handleGetRun(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("GET = %d %s", w.Code, w.Body.String())
			}
			var resp runResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			return resp
		}
		f := newRunHoldFixture(t)
		p := f.rr.seedRun()
		c := f.childOf(p.ID)
		f.aud.seed(t, p.ID, CategoryRunDispatchHoldSet, "parent hold, see "+attnID(9).String())
		resp := getAs(t, f, c.ID)
		if slices.Contains(loads, attnID(9)) {
			t.Error("the withheld reason cost a lookup")
		}
		if h := resp.DispatchHold; h == nil || !h.Inherited || h.HeldRunID != p.ID.String() || h.Reason != "" || h.HeldBy != "" {
			t.Fatalf("inherited dispatch_hold for a run-bound caller = %+v; want held, held_run_id %s, reason and held_by withheld", h, p.ID)
		}
		own := f.rr.seedRun()
		f.aud.seed(t, own.ID, CategoryRunDispatchHoldSet, "own hold")
		if h := getAs(t, f, own.ID).DispatchHold; h == nil || h.Inherited || h.Reason != "own hold" || h.HeldBy != "github:seed" {
			t.Fatalf("own dispatch_hold for a run-bound caller = %+v; want reason and held_by kept", h)
		}
	})
	t.Run("absent when unheld", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		_, raw := get(t, f, r.ID)
		if _, ok := raw["dispatch_hold"]; ok {
			t.Fatal("dispatch_hold present on an unheld run")
		}
		if _, ok := raw["dispatch_hold_unavailable"]; ok {
			t.Fatal("dispatch_hold_unavailable present on a readable unheld run")
		}
	})
	t.Run("unavailable on a read error", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.holdListErr = errors.New("read down")
		resp, raw := get(t, f, r.ID)
		if !resp.DispatchHoldUnavailable || resp.DispatchHold != nil {
			t.Fatalf("resp = unavailable %v hold %+v", resp.DispatchHoldUnavailable, resp.DispatchHold)
		}
		if _, ok := raw["dispatch_hold"]; ok {
			t.Fatal("dispatch_hold present beside dispatch_hold_unavailable")
		}
	})
	t.Run("terminal run does no hold read", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "held then cancelled")
		f.rr.mu.Lock()
		f.rr.runs[r.ID].State = run.StateCancelled
		f.rr.mu.Unlock()
		// A failing hold read would set dispatch_hold_unavailable; a terminal
		// run must not read at all.
		f.aud.holdListErr = errors.New("read down")
		_, raw := get(t, f, r.ID)
		if _, ok := raw["dispatch_hold_unavailable"]; ok {
			t.Fatal("a terminal run read its dispatch hold")
		}
		if _, ok := raw["dispatch_hold"]; ok {
			t.Fatal("a terminal run projected a dispatch hold")
		}
	})
}

// headOfLineWireGetRun drives handleGetRun with id.
func headOfLineWireGetRun(t *testing.T, s *Server, runID uuid.UUID, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	s.handleGetRun(w, withIdentity(req, id))
	return w
}

// TestGetRun_HeadOfLineWireRefusalVisibility (#5683 constraint 3, r5): one
// fixture with a projectable refusal; only a caller
// headOfLineWireRefusalVisible admits sees merge_refusal and the note's
// refusal clause. The run-bound and watch-seat fixtures HOLD read:audit, so
// only their own arm withholds. Counterfactual: delete any arm of
// headOfLineWireRefusalVisible → its row RED.
func TestGetRun_HeadOfLineWireRefusalVisibility(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	headOfLineWirePassedRefused(f, a, b, f.entry(a).AnchoredHeadSHA)
	audit := []string{"read:runs", "read:audit"}
	cases := []struct {
		name string
		id   Identity
		want bool
	}{
		{"anonymous", Identity{Subject: "anonymous"}, false},
		{"watch seat with read:audit", Identity{Subject: watchseat.SubjectPrefix + "x/y", TokenID: "t-seat", Scopes: audit}, false},
		{"operator token without read:audit", Identity{Subject: "github:op", TokenID: "t-op", Scopes: []string{"read:runs"}}, false},
		{"run-bound on the run with read:audit", Identity{Subject: "mcp:run:" + a.id.String(), TokenID: "t-run", Scopes: audit}, false},
		{"operator token with read:audit", Identity{Subject: "github:op", TokenID: "t-op2", Scopes: audit}, true},
		{"cookie-session operator", mqrOperator(""), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := headOfLineWireGetRun(t, f.srv, a.id, tc.id)
			if w.Code != http.StatusOK {
				// Every row must reach the projection: a refused read would
				// leave the withholding arm under test unexercised.
				t.Fatalf("GET run = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			q, ok := runQueueBlock(t, w)
			if !ok {
				t.Fatalf("merge_candidate_queue omitted:\n%s", w.Body.String())
			}
			clause := strings.Contains(q.Note, "was refused")
			if (q.MergeRefusal != nil) != tc.want || clause != tc.want {
				t.Fatalf("merge_refusal present %v, note clause %v; want %v (note %q)", q.MergeRefusal != nil, clause, tc.want, q.Note)
			}
			if tc.want && q.Phase != string(mergequeue.PhasePassed) {
				t.Fatalf("phase = %q, want passed", q.Phase)
			}
		})
	}
}

// TestGetRun_HeadOfLineWireDerivedPhase: the run read's merge_candidate_queue
// carries the derived phase (A's pass is a re-opened pending implement with
// no slot row: verify_not_dispatched, verify_next_step and verify_stage_id),
// and the live note names it; dispatched reads verifying; succeeded
// verify_settled. Counterfactual: the projection keeps the recorded phase →
// RED.
func TestGetRun_HeadOfLineWireDerivedPhase(t *testing.T) {
	f := newMCQFixture(t)
	a, _ := f.wave()
	for _, tc := range []struct {
		state run.StageState
		phase string
		next  string
	}{
		{run.StageStatePending, watchQueuePhaseVerifyNotDispatched, headOfLineWireVerifyNextStep},
		{run.StageStateDispatched, watchQueuePhaseVerifying, ""},
		{run.StageStateSucceeded, watchQueuePhaseVerifySettled, ""},
	} {
		f.setStage(a.impl.ID, tc.state)
		f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'verifying' WHERE id = $1`, f.entry(a).ID)
		q, ok := runQueueBlock(t, getRunRaw(t, f.srv, a.id))
		if !ok || q.Phase != tc.phase || q.VerifyNextStep != tc.next || q.VerifyStageID != a.impl.ID.String() || q.NextStep != "" {
			t.Fatalf("%s: block = %+v, want phase %s, verify_next_step %q, verify_stage_id %s", tc.state, q, tc.phase, tc.next, a.impl.ID)
		}
		if !strings.Contains(q.Note, "phase "+tc.phase) {
			t.Fatalf("%s: note %q does not name the derived phase", tc.state, q.Note)
		}
	}
}

// TestGateView_HeadOfLineWireMergeRefusalWithheld (#5683 r6): the gate view's
// merge_candidate_queue carries merge_refusal for an operator and withholds
// it from a run-bound token and a watch seat that both hold read:audit.
// Counterfactual: pass refusalVisible=true unconditionally in
// gateViewMergeCandidateQueueFor → RED.
func TestGateView_HeadOfLineWireMergeRefusalWithheld(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	headOfLineWirePassedRefused(f, a, b, f.entry(a).AnchoredHeadSHA)
	audit := []string{"read:runs", "read:audit"}
	for _, tc := range []struct {
		name string
		id   Identity
		want bool
	}{
		{"operator", mqrOperator(""), true},
		{"run-bound with read:audit", Identity{Subject: "mcp:run:" + a.id.String(), TokenID: "t-run", Scopes: audit}, false},
		{"watch seat with read:audit", Identity{Subject: watchseat.SubjectPrefix + "x/y", TokenID: "t-seat", Scopes: audit}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := callGateView(f.srv, a.id, "", tc.id)
			if w.Code != http.StatusOK {
				if tc.want {
					t.Fatalf("gate view = %d:\n%s", w.Code, w.Body.String())
				}
				return
			}
			gv := decodeGateView(t, w)
			if gv.MergeCandidateQueue == nil {
				t.Fatalf("gate view merge_candidate_queue omitted:\n%s", w.Body.String())
			}
			if (gv.MergeCandidateQueue.MergeRefusal != nil) != tc.want {
				t.Fatalf("merge_refusal present %v, want %v", gv.MergeCandidateQueue.MergeRefusal != nil, tc.want)
			}
		})
	}
}

// TestGateView_HeadOfLineWireDerivedPhase (#5683 approval condition 4): the
// gate view's merge_candidate_queue carries the same derived phase as the
// run read (verify_not_dispatched with verify_next_step, verifying,
// verify_settled), with verify_stage_id and no yield next_step.
// Counterfactual: the projection keeps the recorded phase → RED.
func TestGateView_HeadOfLineWireDerivedPhase(t *testing.T) {
	f := newMCQFixture(t)
	a, _ := f.wave()
	for _, tc := range []struct {
		state run.StageState
		phase string
		next  string
	}{
		{run.StageStatePending, "verify_not_dispatched", headOfLineWireVerifyNextStep},
		{run.StageStateDispatched, "verifying", ""},
		{run.StageStateSucceeded, "verify_settled", ""},
	} {
		f.setStage(a.impl.ID, tc.state)
		f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'verifying' WHERE id = $1`, f.entry(a).ID)
		w := callGateView(f.srv, a.id, "", mqrOperator(""))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: gate view = %d:\n%s", tc.state, w.Code, w.Body.String())
		}
		q := decodeGateView(t, w).MergeCandidateQueue
		if q == nil || q.Phase != tc.phase || q.VerifyNextStep != tc.next || q.VerifyStageID != a.impl.ID.String() || q.NextStep != "" {
			t.Fatalf("%s: gate view block = %+v, want phase %s, verify_next_step %q, verify_stage_id %s", tc.state, q, tc.phase, tc.next, a.impl.ID)
		}
	}
}
