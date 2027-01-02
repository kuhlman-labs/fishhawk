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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// overlapRunRepo wraps orchestratorRepo so a test can fail ListStagesForRun
// for one run on a chosen 1-based call (the scope resolve is call 1, the
// current-stage read is call 2).
type overlapRunRepo struct {
	*orchestratorRepo
	failStagesRun  uuid.UUID
	failStagesCall int
	stagesCalls    int
	// failGetRun, when set, fails GetRun for that run only: a CI-retry
	// child's parent read in classifyOverlapEntry (#5584).
	failGetRun uuid.UUID
	// failListRuns fails ListRuns; listRunsCalls counts the calls (#6192
	// fan-out parent children read).
	failListRuns  bool
	listRunsCalls int
}

func (r *overlapRunRepo) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	r.listRunsCalls++
	if r.failListRuns {
		return nil, errors.New("injected list runs failure")
	}
	return r.orchestratorRepo.ListRuns(ctx, f)
}

func (r *overlapRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if r.failGetRun != uuid.Nil && id == r.failGetRun {
		return nil, errors.New("injected get run failure")
	}
	return r.orchestratorRepo.GetRun(ctx, id)
}

func (r *overlapRunRepo) ListStagesForRun(ctx context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if runID == r.failStagesRun {
		r.stagesCalls++
		if r.stagesCalls == r.failStagesCall {
			return nil, errors.New("injected stage list failure")
		}
	}
	return r.orchestratorRepo.ListStagesForRun(ctx, runID)
}

// failRunAmendmentRepo fails ListByRun for one run only.
type failRunAmendmentRepo struct {
	*fakeScopeAmendmentRepo
	failRun uuid.UUID
}

func (f *failRunAmendmentRepo) ListByRun(ctx context.Context, runID uuid.UUID) ([]*scopeamendment.Amendment, error) {
	if runID == f.failRun {
		return nil, errors.New("injected amendment list failure")
	}
	return f.fakeScopeAmendmentRepo.ListByRun(ctx, runID)
}

// overlapClassAuditFake is the overlap fixture's audit repo (#5584): the
// shared auditFake plus a real LastForRun (the newest seeded or appended
// entry for the run, else audit.ErrNotFound) and failure hooks. failLast
// fails LastForRun for one run; nilLast returns (nil, nil) for one run;
// failCategory fails ListForRunByCategory for one (run, category) pair.
type overlapClassAuditFake struct {
	*auditFake
	failLast     uuid.UUID
	nilLast      uuid.UUID
	failCategory map[uuid.UUID]map[string]bool
}

func (a *overlapClassAuditFake) LastForRun(_ context.Context, runID uuid.UUID) (*audit.Entry, error) {
	if a.failLast != uuid.Nil && runID == a.failLast {
		return nil, errors.New("injected LastForRun failure")
	}
	if a.nilLast != uuid.Nil && runID == a.nilLast {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var newest *audit.Entry
	for _, e := range a.seeded {
		if e.RunID != nil && *e.RunID == runID && (newest == nil || !e.Timestamp.Before(newest.Timestamp)) {
			newest = e
		}
	}
	for _, ap := range a.appended {
		if ap.RunID == runID && (newest == nil || !ap.Timestamp.Before(newest.Timestamp)) {
			rid := ap.RunID
			newest = &audit.Entry{RunID: &rid, Category: ap.Category, Timestamp: ap.Timestamp}
		}
	}
	if newest == nil {
		return nil, audit.ErrNotFound
	}
	return newest, nil
}

func (a *overlapClassAuditFake) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.failCategory[runID][category] {
		return nil, errors.New("injected " + category + " read failure")
	}
	return a.auditFake.ListForRunByCategory(ctx, runID, category)
}

type overlapFixture struct {
	s   *Server
	rr  *overlapRunRepo
	art *fakeArtifactRepo
	au  *auditFake
	oa  *overlapClassAuditFake
	sa  *failRunAmendmentRepo
	log *bytes.Buffer
}

func newOverlapFixture(t *testing.T) *overlapFixture {
	t.Helper()
	oa := &overlapClassAuditFake{auditFake: newAuditFake(), failCategory: map[uuid.UUID]map[string]bool{}}
	f := &overlapFixture{
		rr:  &overlapRunRepo{orchestratorRepo: newOrchestratorRepo()},
		art: newFakeArtifactRepo(),
		au:  oa.auditFake,
		oa:  oa,
		sa:  &failRunAmendmentRepo{fakeScopeAmendmentRepo: newFakeScopeAmendmentRepo()},
		log: &bytes.Buffer{},
	}
	f.s = New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            f.rr,
		ArtifactRepo:       f.art,
		AuditRepo:          oa,
		ScopeAmendmentRepo: f.sa,
		ConcernRepo:        newFakeConcernRepo(),
		Logger:             slog.New(slog.NewTextHandler(f.log, nil)),
	})
	return f
}

func overlapPlan(paths ...string) *plan.Plan {
	p := &plan.Plan{}
	for _, path := range paths {
		p.Scope.Files = append(p.Scope.Files, plan.ScopeFile{Path: path, Operation: "modify"})
	}
	return p
}

// seedPlannedRun seeds a run in state with an issue ref; a non-nil p gets a
// plan stage carrying it.
func (f *overlapFixture) seedPlannedRun(t *testing.T, state run.State, p *plan.Plan) *run.Run {
	t.Helper()
	r := f.rr.seedRun()
	r.State = state
	// Non-numeric on purpose: an all-digit id prefix would parse as an
	// issue number in guardPlanTicketReference and fail the plan upload.
	ref := "issue:run-" + r.ID.String()[:8]
	r.TriggerRef = &ref
	if p != nil {
		st := f.rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
		seedBudgetPlanArtifact(t, f.art, st.ID, p)
	}
	return r
}

// planStageID returns the run's seeded plan stage id.
func (f *overlapFixture) planStageID(t *testing.T, runID uuid.UUID) uuid.UUID {
	t.Helper()
	stages, _ := f.rr.orchestratorRepo.ListStagesForRun(context.Background(), runID)
	if len(stages) == 0 {
		t.Fatalf("run %s has no plan stage", runID)
	}
	return stages[0].ID
}

func (f *overlapFixture) seedAmendment(t *testing.T, runID uuid.UUID, status scopeamendment.Status, paths ...string) {
	t.Helper()
	var entries []scopeamendment.PathEntry
	for _, p := range paths {
		entries = append(entries, scopeamendment.PathEntry{Path: p, Operation: "modify"})
	}
	a, err := f.sa.Create(context.Background(), scopeamendment.CreateParams{RunID: runID, StageID: uuid.New(), Paths: entries, Reason: "r"})
	if err != nil {
		t.Fatalf("seed amendment: %v", err)
	}
	f.sa.mu.Lock()
	f.sa.rows[a.ID].Status = status
	f.sa.mu.Unlock()
}

func (f *overlapFixture) compute(t *testing.T, self *run.Run) *scopeOverlapPayload {
	t.Helper()
	got, err := f.s.computeScopeOverlap(context.Background(), self)
	if err != nil {
		t.Fatalf("computeScopeOverlap: %v", err)
	}
	if got.Overlaps == nil {
		t.Fatal("Overlaps must be a non-nil array")
	}
	return got
}

func overlapFor(p *scopeOverlapPayload, runID uuid.UUID) *scopeOverlapRun {
	for i := range p.Overlaps {
		if p.Overlaps[i].RunID == runID.String() {
			return &p.Overlaps[i]
		}
	}
	return nil
}

func assertOverlapPaths(t *testing.T, p *scopeOverlapPayload, runID uuid.UUID, want ...string) {
	t.Helper()
	got := overlapFor(p, runID)
	if got == nil {
		t.Fatalf("run %s not reported; overlaps = %+v", runID, p.Overlaps)
	}
	if strings.Join(got.Paths, ",") != strings.Join(want, ",") {
		t.Fatalf("run %s paths = %v, want %v", runID, got.Paths, want)
	}
}

func assertNotReported(t *testing.T, p *scopeOverlapPayload, runID uuid.UUID, why string) {
	t.Helper()
	if got := overlapFor(p, runID); got != nil {
		t.Fatalf("%s: run %s reported with %v; overlaps = %+v", why, runID, got.Paths, p.Overlaps)
	}
}

func TestScopeOverlap_SharedPathReportedBothWays(t *testing.T) {
	f := newOverlapFixture(t)
	a := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go", "a.go"))
	b := f.seedPlannedRun(t, run.StatePending, overlapPlan("shared.go", "b.go"))
	c := f.seedPlannedRun(t, run.StateRunning, overlapPlan("c.go"))

	ga := f.compute(t, a)
	if !ga.SelfScopeResolved || ga.ScannedRuns != 2 || ga.UnscopedRuns != 0 || ga.Truncated {
		t.Fatalf("A payload = %+v, want resolved, scanned 2, unscoped 0, not truncated", ga)
	}
	assertOverlapPaths(t, ga, b.ID, "shared.go")
	assertNotReported(t, ga, c.ID, "disjoint scope")
	entry := overlapFor(ga, b.ID)
	if entry.IssueRef != *b.TriggerRef || entry.Stage != string(run.StageTypePlan) || entry.StageState != string(run.StageStateAwaitingApproval) {
		t.Errorf("B entry = %+v, want issue_ref %q, stage plan/awaiting_approval", entry, *b.TriggerRef)
	}
	assertOverlapPaths(t, f.compute(t, b), a.ID, "shared.go")
	if gc := f.compute(t, c); len(gc.Overlaps) != 0 {
		t.Fatalf("C overlaps = %+v, want empty", gc.Overlaps)
	}
	raw, _ := json.Marshal(f.compute(t, c))
	if !bytes.Contains(raw, []byte(`"overlaps":[]`)) {
		t.Errorf("empty overlaps must marshal as [], got %s", raw)
	}
}

func TestScopeOverlap_TerminalRunsNeverReported(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	var terminal []*run.Run
	for _, st := range []run.State{run.StateSucceeded, run.StateFailed, run.StateCancelled} {
		terminal = append(terminal, f.seedPlannedRun(t, st, overlapPlan("shared.go")))
	}
	control := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))

	got := f.compute(t, self)
	assertOverlapPaths(t, got, control.ID, "shared.go")
	for _, r := range terminal {
		assertNotReported(t, got, r.ID, "terminal "+string(r.State))
	}
}

func TestScopeOverlap_ApprovedAmendmentOnlyOverlap(t *testing.T) {
	f := newOverlapFixture(t)
	a := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	b := f.seedPlannedRun(t, run.StateRunning, overlapPlan("b.go"))
	f.seedAmendment(t, b.ID, scopeamendment.StatusApproved, "a.go")

	assertOverlapPaths(t, f.compute(t, a), b.ID, "a.go")
}

func TestScopeOverlap_PendingAndDeniedAmendmentsIgnored(t *testing.T) {
	f := newOverlapFixture(t)
	a := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go", "a2.go"))
	b := f.seedPlannedRun(t, run.StateRunning, overlapPlan("b.go"))
	f.seedAmendment(t, b.ID, scopeamendment.StatusPending, "a.go")
	f.seedAmendment(t, b.ID, scopeamendment.StatusDenied, "a2.go")

	got := f.compute(t, a)
	assertNotReported(t, got, b.ID, "pending/denied amendments")
	if got.ScannedRuns != 1 {
		t.Fatalf("scanned = %d, want 1 (B scanned, not reported)", got.ScannedRuns)
	}
}

// decomposedFixture seeds parent P (sub_plans slice0[a.go], slice1[b.go]) and
// its two slice children, each carrying ParentRunID = DecomposedFrom = P and
// P's issue ref, with no plan stage of their own (they resolve P's plan by
// the parent walk).
func decomposedFixture(t *testing.T, f *overlapFixture) (p, c0, c1 *run.Run) {
	t.Helper()
	pp := overlapPlan("a.go", "b.go")
	pp.Decomposition = &plan.Decomposition{SubPlans: []plan.SubPlanSummary{
		{Title: "s0", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "a.go", Operation: "modify"}}}},
		{Title: "s1", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "b.go", Operation: "modify"}}}},
	}}
	p = f.seedPlannedRun(t, run.StateRunning, pp)
	child := func(idx int) *run.Run {
		c := f.seedPlannedRun(t, run.StateRunning, nil)
		c.DecomposedFrom, c.ParentRunID, c.SliceIndex, c.TriggerRef = &p.ID, &p.ID, &idx, p.TriggerRef
		f.rr.seedStage(c.ID, 0, run.StageStateRunning).Type = run.StageTypeImplement
		return c
	}
	return p, child(0), child(1)
}

func TestScopeOverlap_DecomposedChildSliceAttributed(t *testing.T) {
	f := newOverlapFixture(t)
	p, c0, c1 := decomposedFixture(t, f)
	r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))

	got := f.compute(t, r)
	assertOverlapPaths(t, got, c0.ID, "a.go")
	assertOverlapPaths(t, got, p.ID, "a.go")
	assertNotReported(t, got, c1.ID, "C1's slice is b.go only")
	e := overlapFor(got, c0.ID)
	if e.IssueRef != *p.TriggerRef || e.DecomposedFrom != p.ID.String() {
		t.Errorf("C0 entry = %+v, want issue_ref %q decomposed_from %s", e, *p.TriggerRef, p.ID)
	}
	if e.Stage != string(run.StageTypeImplement) || e.StageState != string(run.StageStateRunning) {
		t.Errorf("C0 stage = %s/%s, want implement/running", e.Stage, e.StageState)
	}
}

func TestScopeOverlap_DecompositionLineageExcluded(t *testing.T) {
	f := newOverlapFixture(t)
	p, c0, c1 := decomposedFixture(t, f)
	// A ParentRunID recovery pair re-executing one plan.
	orig := f.seedPlannedRun(t, run.StateRunning, overlapPlan("r.go"))
	rec := f.seedPlannedRun(t, run.StateRunning, overlapPlan("r.go"))
	rec.ParentRunID = &orig.ID

	for _, tc := range []struct {
		name string
		self *run.Run
		kin  []*run.Run
	}{
		{"parent", p, []*run.Run{c0, c1}},
		{"child0", c0, []*run.Run{p, c1}},
		{"child1", c1, []*run.Run{p, c0}},
		{"recovery original", orig, []*run.Run{rec}},
		{"recovery child", rec, []*run.Run{orig}},
	} {
		got := f.compute(t, tc.self)
		for _, k := range tc.kin {
			assertNotReported(t, got, k.ID, tc.name+": lineage")
		}
	}
}

// TestScopeOverlap_SliceRecoveryChildLineageExcluded pins approval condition 4:
// a recovery child of a decomposition slice (ParentRunID = slice, no
// DecomposedFrom) resolves the parent's FULL union scope, so without the one
// ParentRunID hop it would report its own decomposed parent and the sibling
// slice. An unrelated run sharing a path stays reported.
func TestScopeOverlap_SliceRecoveryChildLineageExcluded(t *testing.T) {
	f := newOverlapFixture(t)
	p, c0, c1 := decomposedFixture(t, f)
	rec := f.seedPlannedRun(t, run.StateRunning, nil)
	rec.ParentRunID = &c0.ID
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("b.go"))
	// A run whose ParentRunID names a missing row: the hop read fails, so no
	// lineage is inferred and the shared path is still reported.
	ghost := uuid.New()
	orphan := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	orphan.ParentRunID = &ghost

	got := f.compute(t, rec)
	assertNotReported(t, got, p.ID, "slice recovery vs decomposed parent")
	assertNotReported(t, got, c1.ID, "slice recovery vs sibling slice")
	assertNotReported(t, got, c0.ID, "slice recovery vs its slice")
	assertOverlapPaths(t, got, other.ID, "b.go")
	assertOverlapPaths(t, got, orphan.ID, "a.go")

	// Symmetric: the parent and the sibling never report the recovery child.
	assertNotReported(t, f.compute(t, p), rec.ID, "decomposed parent vs slice recovery")
	assertNotReported(t, f.compute(t, c1), rec.ID, "sibling slice vs slice recovery")
	assertOverlapPaths(t, f.compute(t, other), rec.ID, "b.go")
}

func TestScopeOverlap_OtherTenantNeverReported(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	self.AccountID = "acct-a"
	foreign := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	foreign.AccountID = "acct-b"
	untenanted := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))

	got := f.compute(t, self)
	assertNotReported(t, got, foreign.ID, "other tenant")
	assertOverlapPaths(t, got, untenanted.ID, "shared.go")

	// An untenanted subject sees only untenanted runs.
	gotU := f.compute(t, untenanted)
	assertNotReported(t, gotU, foreign.ID, "untenanted self vs tenanted run")
	assertNotReported(t, gotU, self.ID, "untenanted self vs tenanted run")
}

func (f *overlapFixture) seedApproval(t *testing.T, runID uuid.UUID, field string, paths ...string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"decision": "approve", field: paths})
	if _, err := f.au.AppendChained(context.Background(), audit.ChainAppendParams{RunID: runID, Category: "approval_submitted", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func TestScopeOverlap_ApprovalAddAndRemoveScopeFiles(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("x.go", "y.go"))
	added := f.seedPlannedRun(t, run.StateRunning, overlapPlan("other.go"))
	f.seedApproval(t, added.ID, "add_scope_files", "x.go")
	removed := f.seedPlannedRun(t, run.StateRunning, overlapPlan("y.go"))
	f.seedApproval(t, removed.ID, "remove_scope_files", "y.go")

	got := f.compute(t, self)
	assertOverlapPaths(t, got, added.ID, "x.go")
	assertNotReported(t, got, removed.ID, "removed scope file")
}

func TestScopeOverlap_SelfUnresolvedNoListing(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, nil)
	f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	// A ListRuns call would fail; a nil error proves no listing happened.
	f.rr.listRunsErr = errors.New("ListRuns must not be called")

	got := f.compute(t, self)
	if got.SelfScopeResolved || len(got.Overlaps) != 0 || got.ScannedRuns != 0 {
		t.Fatalf("payload = %+v, want unresolved, empty, nothing scanned", got)
	}
}

func TestScopeOverlap_UnscopedCandidateCounted(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	noPlan := f.seedPlannedRun(t, run.StateRunning, nil)
	amendErr := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.sa.failRun = amendErr.ID

	got := f.compute(t, self)
	if got.UnscopedRuns != 2 || got.ScannedRuns != 2 {
		t.Fatalf("scanned/unscoped = %d/%d, want 2/2", got.ScannedRuns, got.UnscopedRuns)
	}
	assertNotReported(t, got, noPlan.ID, "no plan")
	assertNotReported(t, got, amendErr.ID, "amendment list error")
}

func TestScopeOverlap_StageReadFailureKeepsEntry(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.rr.failStagesRun, f.rr.failStagesCall = other.ID, 2

	got := f.compute(t, self)
	assertOverlapPaths(t, got, other.ID, "a.go")
	if e := overlapFor(got, other.ID); e.Stage != "" || e.StageState != "" {
		t.Errorf("stage = %q/%q, want empty on a stage read failure", e.Stage, e.StageState)
	}
}

// TestScopeOverlap_TruncatedAtListLimit seeds exactly scopeOverlapListLimit
// PENDING runs while self is RUNNING, so self never inflates the pending page.
func TestScopeOverlap_TruncatedAtListLimit(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	for i := 0; i < scopeOverlapListLimit; i++ {
		f.seedPlannedRun(t, run.StatePending, nil)
	}
	if got := f.compute(t, self); !got.Truncated {
		t.Fatalf("truncated = false with a full pending page (scanned %d)", got.ScannedRuns)
	}

	g := newOverlapFixture(t)
	self2 := g.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	for i := 0; i < scopeOverlapListLimit-1; i++ {
		g.seedPlannedRun(t, run.StatePending, nil)
	}
	if got := g.compute(t, self2); got.Truncated {
		t.Fatal("truncated = true below the list limit")
	}
}

func TestScopeOverlap_ListRunsErrorReturned(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.rr.listRunsErr = errors.New("db down")
	if _, err := f.s.computeScopeOverlap(context.Background(), self); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("err = %v, want the ListRuns failure", err)
	}
}

func TestCurrentOverlapStage(t *testing.T) {
	if currentOverlapStage(nil) != nil {
		t.Fatal("empty list must yield nil")
	}
	done := &run.Stage{Sequence: 0, State: run.StageStateSucceeded}
	live1 := &run.Stage{Sequence: 1, State: run.StageStateRunning}
	live2 := &run.Stage{Sequence: 2, State: run.StageStatePending}
	if got := currentOverlapStage([]*run.Stage{live2, done, nil, live1}); got != live1 {
		t.Fatalf("got %+v, want the lowest-sequence live stage", got)
	}
	last := &run.Stage{Sequence: 3, State: run.StageStateSucceeded}
	if got := currentOverlapStage([]*run.Stage{done, last}); got != last {
		t.Fatalf("got %+v, want the last stage when all are terminal", got)
	}
}

func planScopeOverlapRows(au *auditFake, runID uuid.UUID) []planScopeOverlapAuditPayload {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []planScopeOverlapAuditPayload
	for _, ap := range au.appended {
		if ap.Category != planScopeOverlapCategory || ap.RunID != runID {
			continue
		}
		var p planScopeOverlapAuditPayload
		_ = json.Unmarshal(ap.Payload, &p)
		out = append(out, p)
	}
	return out
}

// TestShipPlan_RecordsScopeOverlap drives the real signed ship-plan handler:
// a ship whose plan shares a path with a non-terminal run records exactly one
// plan_scope_overlap row naming it; a disjoint ship records none.
func TestShipPlan_RecordsScopeOverlap(t *testing.T) {
	for _, tc := range []struct {
		name     string
		other    string
		wantRows int
	}{
		{"overlap recorded", "a.go", 1},
		{"no overlap no row", "z.go", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			sf := newSigningFake()
			f.s.cfg.SigningRepo = sf
			a := f.seedPlannedRun(t, run.StateRunning, overlapPlan(tc.other))
			b := f.seedPlannedRun(t, run.StateRunning, nil)
			st := f.rr.seedStage(b.ID, 0, run.StageStateRunning)
			priv, _ := sf.issue(t, b.ID)
			body, err := json.Marshal(planfixture.Valid()) // scope: a.go
			if err != nil {
				t.Fatal(err)
			}
			if w := shipPlanRequest(t, f.s, b.ID, st.ID, priv, body, ""); w.Code != http.StatusCreated {
				t.Fatalf("ship status = %d:\n%s", w.Code, w.Body.String())
			}
			rows := planScopeOverlapRows(f.au, b.ID)
			if len(rows) != tc.wantRows {
				t.Fatalf("plan_scope_overlap rows = %d, want %d", len(rows), tc.wantRows)
			}
			if tc.wantRows == 1 {
				if rows[0].StageID != st.ID.String() || len(rows[0].Overlaps) != 1 ||
					rows[0].Overlaps[0].RunID != a.ID.String() || strings.Join(rows[0].Overlaps[0].Paths, ",") != "a.go" {
					t.Fatalf("row = %+v, want stage %s naming %s [a.go]", rows[0], st.ID, a.ID)
				}
				if got := rows[0].Overlaps[0]; got.Class != overlapClassCode || got.PRState != overlapPRStateNone || got.UpdatedAt.IsZero() {
					t.Fatalf("recorded entry class/pr_state/updated_at = %q/%q/%v, want code/none/non-zero", got.Class, got.PRState, got.UpdatedAt)
				}
			}
		})
	}
}

func TestRecordPlanScopeOverlap_FailOpen(t *testing.T) {
	ctx := context.Background()
	t.Run("nil audit repo", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: newOrchestratorRepo()})
		if got := s.recordPlanScopeOverlap(ctx, uuid.New(), uuid.New()); got != nil {
			t.Fatalf("got %+v, want nil", got)
		}
	})
	t.Run("get run error", func(t *testing.T) {
		f := newOverlapFixture(t)
		if got := f.s.recordPlanScopeOverlap(ctx, uuid.New(), uuid.New()); got != nil {
			t.Fatalf("got %+v, want nil", got)
		}
		if !strings.Contains(f.log.String(), "plan scope overlap: get run failed") {
			t.Errorf("missing WARN: %s", f.log.String())
		}
	})
	t.Run("stage plan unreadable", func(t *testing.T) {
		f := newOverlapFixture(t)
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		stageID := f.planStageID(t, self.ID)
		f.art.listErr = errors.New("artifact store down")
		got := f.s.recordPlanScopeOverlap(ctx, self.ID, stageID)
		if got == nil || got.SelfScopeResolved || len(planScopeOverlapRows(f.au, self.ID)) != 0 {
			t.Fatalf("got %+v, want unresolved and no row", got)
		}
	})
	t.Run("list runs error", func(t *testing.T) {
		f := newOverlapFixture(t)
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.rr.listRunsErr = errors.New("db down")
		if got := f.s.recordPlanScopeOverlap(ctx, self.ID, f.planStageID(t, self.ID)); got != nil {
			t.Fatalf("got %+v, want nil", got)
		}
		if len(planScopeOverlapRows(f.au, self.ID)) != 0 || !strings.Contains(f.log.String(), "plan scope overlap: compute failed") {
			t.Errorf("want no row and a compute WARN; log: %s", f.log.String())
		}
	})
	t.Run("append error", func(t *testing.T) {
		f := newOverlapFixture(t)
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.au.appendErrCategory = planScopeOverlapCategory
		got := f.s.recordPlanScopeOverlap(ctx, self.ID, f.planStageID(t, self.ID))
		if got == nil || len(got.Overlaps) != 1 {
			t.Fatalf("got %+v, want the computed overlap returned", got)
		}
		if !strings.Contains(f.log.String(), "plan scope overlap: append audit entry failed") {
			t.Errorf("missing WARN: %s", f.log.String())
		}
	})
}

func callScopeOverlap(s *Server, runIDText string, id Identity) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runIDText+"/scope-overlap", nil)
	req.SetPathValue("run_id", runIDText)
	req = injectIdentity(req, id)
	s.handleGetRunScopeOverlap(w, req)
	return w
}

// assertNoOtherRunLeak fails when body names any other run's id, issue ref or
// path (approval condition 1).
func assertNoOtherRunLeak(t *testing.T, body string, other *run.Run, paths ...string) {
	t.Helper()
	for _, needle := range append([]string{other.ID.String(), *other.TriggerRef}, paths...) {
		if strings.Contains(body, needle) {
			t.Fatalf("run-bound caller saw %q:\n%s", needle, body)
		}
	}
}

// TestRecordPlanScopeOverlap_UnreadableStagePlan covers stagePlanForOverlap's
// schema filter and unmarshal fail-open legs: the shipped plan stage carries
// ONLY a plan artifact that is not a readable standard_v1 plan, so the self
// scope stays unresolved and no row is written, even though a live candidate
// shares the path. In (a) the Content is a VALID overlapping plan, so only the
// schema_version filter keeps it out; in (b) the Content is not JSON, so only
// the unmarshal error check keeps a zero plan (whose empty scope would still
// resolve) out. The control arm proves the fixture: the same content tagged
// standard_v1 does resolve and write the row.
func TestRecordPlanScopeOverlap_UnreadableStagePlan(t *testing.T) {
	ctx := context.Background()
	validPlan, err := json.Marshal(overlapPlan("a.go"))
	if err != nil {
		t.Fatal(err)
	}
	strp := func(s string) *string { return &s }
	cases := []struct {
		name          string
		schemaVersion *string
		content       []byte
		wantResolved  bool
		wantRows      int
	}{
		{"(a) non-standard_v1 schema", strp("standard_v0"), validPlan, false, 0},
		{"(a) nil schema", nil, validPlan, false, 0},
		{"(b) malformed standard_v1 content", strp("standard_v1"), []byte("{not json"), false, 0},
		{"control standard_v1 valid content", strp("standard_v1"), validPlan, true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
			self := f.seedPlannedRun(t, run.StateRunning, nil)
			st := f.rr.seedStage(self.ID, 0, run.StageStateAwaitingApproval)
			if _, err := f.art.Create(ctx, artifact.CreateParams{
				StageID:       st.ID,
				Kind:          artifact.KindPlan,
				SchemaVersion: tc.schemaVersion,
				Content:       tc.content,
				ContentHash:   "hash",
			}); err != nil {
				t.Fatalf("seed artifact: %v", err)
			}
			got := f.s.recordPlanScopeOverlap(ctx, self.ID, st.ID)
			if got == nil {
				t.Fatal("recordPlanScopeOverlap = nil, want a payload")
			}
			if got.SelfScopeResolved != tc.wantResolved {
				t.Fatalf("self_scope_resolved = %v, want %v (payload %+v)", got.SelfScopeResolved, tc.wantResolved, got)
			}
			if !tc.wantResolved && len(got.Overlaps) != 0 {
				t.Fatalf("overlaps = %+v, want none", got.Overlaps)
			}
			if rows := planScopeOverlapRows(f.au, self.ID); len(rows) != tc.wantRows {
				t.Fatalf("plan_scope_overlap rows = %d, want %d", len(rows), tc.wantRows)
			}
		})
	}
}

func TestHandleGetRunScopeOverlap(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	op := gateViewReadIdentity()

	t.Run("200 payload", func(t *testing.T) {
		w := callScopeOverlap(f.s, self.ID.String(), op)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		var got scopeOverlapPayload
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.RunID != self.ID.String() || !got.SelfScopeResolved {
			t.Fatalf("payload = %+v", got)
		}
		assertOverlapPaths(t, &got, other.ID, "shared.go")
	})
	t.Run("400 bad uuid", func(t *testing.T) {
		if w := callScopeOverlap(f.s, "nope", op); w.Code != http.StatusBadRequest || !bodyHasCode(w, "validation_failed") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
		}
	})
	t.Run("404 unknown run", func(t *testing.T) {
		if w := callScopeOverlap(f.s, uuid.NewString(), op); w.Code != http.StatusNotFound || !bodyHasCode(w, "run_not_found") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
		}
	})
	t.Run("503 nil run repo", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0"})
		if w := callScopeOverlap(s, self.ID.String(), op); w.Code != http.StatusServiceUnavailable || !bodyHasCode(w, "run_repo_unconfigured") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
		}
	})
	t.Run("403 run-bound token, own and other run", func(t *testing.T) {
		for _, subject := range []string{"mcp:run:" + self.ID.String(), "mcp:run:" + uuid.NewString(), "mcp:run:malformed"} {
			// The token carries read:audit so the scope check cannot mask a
			// missing run-bound refusal: only that refusal keeps the leak out.
			w := callScopeOverlap(f.s, self.ID.String(), Identity{Subject: subject, TokenID: "tok-run", Scopes: []string{scopeGateViewRead}})
			if w.Code != http.StatusForbidden || !bodyHasCode(w, "run_token_forbidden") {
				t.Fatalf("%s: status = %d body = %s, want 403 run_token_forbidden", subject, w.Code, w.Body.String())
			}
			assertNoOtherRunLeak(t, w.Body.String(), other, "shared.go")
		}
	})
	t.Run("401 anonymous", func(t *testing.T) {
		if w := callScopeOverlap(f.s, self.ID.String(), anonIdentity()); w.Code != http.StatusUnauthorized || !bodyHasCode(w, "authentication_required") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
		}
	})
	t.Run("403 missing read scope", func(t *testing.T) {
		id := Identity{Subject: "github:op", TokenID: "tok-x", Scopes: []string{"write:runs"}}
		if w := callScopeOverlap(f.s, self.ID.String(), id); w.Code != http.StatusForbidden || !bodyHasCode(w, "insufficient_scope") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
		}
	})
	t.Run("500 get run failure", func(t *testing.T) {
		g := newOverlapFixture(t)
		g.s.cfg.RunRepo = &promptRunRepo{runErr: errors.New("db down")}
		if w := callScopeOverlap(g.s, self.ID.String(), op); w.Code != http.StatusInternalServerError || !bodyHasCode(w, "internal_error") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
		}
	})
	t.Run("500 listing failure", func(t *testing.T) {
		g := newOverlapFixture(t)
		s2 := g.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		g.rr.listRunsErr = errors.New("db down")
		w := callScopeOverlap(g.s, s2.ID.String(), op)
		if w.Code != http.StatusInternalServerError || !bodyHasCode(w, "internal_error") || !strings.Contains(w.Body.String(), "list live runs for scope overlap failed") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
		}
	})
}

func TestGateView_CarriesScopeOverlap(t *testing.T) {
	decode := func(t *testing.T, w *httptest.ResponseRecorder) gateViewResponse {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		var resp gateViewResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))

	t.Run("operator sees the overlap", func(t *testing.T) {
		resp := decode(t, callGateView(f.s, self.ID, "", gateViewReadIdentity()))
		if resp.ScopeOverlap == nil {
			t.Fatal("scope_overlap missing")
		}
		assertOverlapPaths(t, resp.ScopeOverlap, other.ID, "shared.go")
		if e := overlapFor(resp.ScopeOverlap, other.ID); e.Class != overlapClassCode || e.PRState != overlapPRStateNone {
			t.Fatalf("gate view entry class/pr_state = %q/%q, want code/none", e.Class, e.PRState)
		}
	})
	t.Run("run-bound caller gets no scope_overlap", func(t *testing.T) {
		w := callGateView(f.s, self.ID, "", Identity{Subject: "mcp:run:" + self.ID.String(), TokenID: "tok-run"})
		if resp := decode(t, w); resp.ScopeOverlap != nil {
			t.Fatalf("scope_overlap = %+v, want omitted for a run-bound caller", resp.ScopeOverlap)
		}
		if strings.Contains(w.Body.String(), `"scope_overlap"`) {
			t.Fatalf("scope_overlap key present:\n%s", w.Body.String())
		}
		assertNoOtherRunLeak(t, w.Body.String(), other, "shared.go")
	})
	t.Run("listing failure omits the field", func(t *testing.T) {
		g := newOverlapFixture(t)
		s2 := g.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		g.rr.listRunsErr = errors.New("db down")
		if resp := decode(t, callGateView(g.s, s2.ID, "", gateViewReadIdentity())); resp.ScopeOverlap != nil {
			t.Fatalf("scope_overlap = %+v, want nil on a listing failure", resp.ScopeOverlap)
		}
		if !strings.Contains(g.log.String(), "scope overlap compute failed") {
			t.Errorf("missing WARN: %s", g.log.String())
		}
	})
}

func TestOpenAPI_ScopeOverlapRouteDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "docs", "api", "v0.openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	doc := string(raw)
	for _, want := range []string{
		"/v0/runs/{run_id}/scope-overlap:",
		"operationId: getRunScopeOverlap",
		"    ScopeOverlap:",
		"    ScopeOverlapRun:",
		"run_token_forbidden",
		"scope_overlap:",
		"pr_state:",
		"stale_reason:",
		"docs_only",
		"parent_pr_merged",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/api/v0.openapi.yaml missing %q", want)
		}
	}
}

// --- Overlap classification (#5584) ---------------------------------------

// overlapClassSeedAudit seeds one pre-existing audit entry for runID.
func (f *overlapFixture) overlapClassSeedAudit(runID uuid.UUID, category string, seq int64, ts time.Time) {
	rid := runID
	f.oa.mu.Lock()
	f.oa.seeded = append(f.oa.seeded, &audit.Entry{ID: uuid.New(), RunID: &rid, Category: category, Sequence: seq, Timestamp: ts})
	f.oa.mu.Unlock()
}

// overlapClassFailCategory fails ListForRunByCategory for one (run, category).
func (f *overlapFixture) overlapClassFailCategory(runID uuid.UUID, category string) {
	if f.oa.failCategory[runID] == nil {
		f.oa.failCategory[runID] = map[string]bool{}
	}
	f.oa.failCategory[runID][category] = true
}

// overlapClassAge sets the run's and every seeded stage's CreatedAt and
// UpdatedAt to at (the run pointer is seedRun's live handle).
func (f *overlapFixture) overlapClassAge(r *run.Run, at time.Time) {
	r.CreatedAt, r.UpdatedAt = at, at
	f.rr.mu.Lock()
	defer f.rr.mu.Unlock()
	for _, st := range f.rr.stagesByRunID[r.ID] {
		st.CreatedAt, st.UpdatedAt = at, at
	}
}

// overlapClassStages returns the run's live seeded stages.
func (f *overlapFixture) overlapClassStages(runID uuid.UUID) []*run.Stage {
	f.rr.mu.Lock()
	defer f.rr.mu.Unlock()
	return append([]*run.Stage(nil), f.rr.stagesByRunID[runID]...)
}

// overlapClassPin pins the server clock and returns it.
func (f *overlapFixture) overlapClassPin() time.Time {
	now := time.Now().UTC()
	f.s.nowFunc = func() time.Time { return now }
	return now
}

// overlapClassWithPR records a PR URL on the run.
func overlapClassWithPR(r *run.Run) {
	u := "https://github.com/x/y/pull/" + r.ID.String()[:6]
	r.PullRequestURL = &u
}

// overlapClassEntry fetches the entry for runID and asserts its class,
// pr_state and stale_reason.
func overlapClassEntry(t *testing.T, p *scopeOverlapPayload, runID uuid.UUID, class, prState, reason string) *scopeOverlapRun {
	t.Helper()
	e := overlapFor(p, runID)
	if e == nil {
		t.Fatalf("run %s not reported; overlaps = %+v", runID, p.Overlaps)
	}
	if e.Class != class || e.PRState != prState || e.StaleReason != reason {
		t.Fatalf("run %s class/pr_state/stale_reason = %q/%q/%q, want %q/%q/%q",
			runID, e.Class, e.PRState, e.StaleReason, class, prState, reason)
	}
	return e
}

// overlapClassOld is the 30-day-old activity used by the failure-contract
// fixtures: far past the 7-day default, so only the guarded read keeps code.
const overlapClassOld = 30 * 24 * time.Hour

func TestScopeOverlap_ClassDocsOnly(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/guide.md", "AGENTS.md", "x.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/guide.md", "AGENTS.md"))
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassDocsOnly, overlapPRStateNone, "")
}

func TestScopeOverlap_ClassDocsOnly_PredicateReuse(t *testing.T) {
	for _, tc := range []struct {
		shared []string
		want   string
	}{
		{[]string{"docs/a.md", "x.go"}, overlapClassCode},
		{[]string{"AGENTS.md"}, overlapClassDocsOnly},
		{[]string{"docs/spec/workflow.json"}, overlapClassDocsOnly},
		{[]string{"Docs/x.go"}, overlapClassCode},
		{[]string{"notes.mdx"}, overlapClassCode},
	} {
		t.Run(strings.Join(tc.shared, ","), func(t *testing.T) {
			f := newOverlapFixture(t)
			self := f.seedPlannedRun(t, run.StateRunning, overlapPlan(append([]string{"self-only.go"}, tc.shared...)...))
			other := f.seedPlannedRun(t, run.StateRunning, overlapPlan(tc.shared...))
			overlapClassEntry(t, f.compute(t, self), other.ID, tc.want, overlapPRStateNone, "")
		})
	}
}

func TestScopeOverlap_StalePRMerged(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	overlapClassWithPR(other)
	f.overlapClassSeedAudit(other.ID, CategoryPRMerged, 3, time.Now().UTC())
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassStale, overlapPRStateMerged, overlapStaleReasonPRMerged)
}

func TestScopeOverlap_StalePRClosed(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	overlapClassWithPR(other)
	f.overlapClassAge(other, now.Add(-2*time.Hour))
	f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassStale, overlapPRStateClosed, overlapStaleReasonPRClosed)
}

func TestScopeOverlap_ClosedThenRevivedIsOpen(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	overlapClassWithPR(other)
	f.overlapClassAge(other, now.Add(-2*time.Hour))
	f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
	f.overlapClassSeedAudit(other.ID, CategoryRunRevivedOnReopen, 9, now.Add(-30*time.Minute))
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateOpen, "")
}

// TestScopeOverlap_ReopenRefusedIsNotClosed pins approval condition 4: a
// run_revive_on_reopen_refused row newer than the newest close is reopen
// evidence, so the run is not closed; a failed read of that list degrades
// a 30-day-old run to code.
func TestScopeOverlap_ReopenRefusedIsNotClosed(t *testing.T) {
	t.Run("refused row newer than the close", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		overlapClassWithPR(other)
		f.overlapClassAge(other, now.Add(-2*time.Hour))
		f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
		f.overlapClassSeedAudit(other.ID, CategoryRunReviveOnReopenRefused, 9, now.Add(-30*time.Minute))
		overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateOpen, "")
	})
	t.Run("refused row older than the close", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		overlapClassWithPR(other)
		f.overlapClassAge(other, now.Add(-2*time.Hour))
		f.overlapClassSeedAudit(other.ID, CategoryRunReviveOnReopenRefused, 3, now.Add(-90*time.Minute))
		f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
		overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassStale, overlapPRStateClosed, overlapStaleReasonPRClosed)
	})
	t.Run("refused list read fails", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.overlapClassAge(other, now.Add(-overlapClassOld))
		f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-overlapClassOld+time.Hour))
		f.overlapClassFailCategory(other.ID, CategoryRunReviveOnReopenRefused)
		overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateUnknown, "")
	})
}

func TestScopeOverlap_ClosedWithNewerStageActivityIsCode(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	closeAt := now.Add(-2 * time.Hour)
	f.overlapClassAge(other, closeAt.Add(-time.Hour))
	f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, closeAt)
	f.overlapClassStages(other.ID)[0].UpdatedAt = closeAt.Add(30 * time.Minute)
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateClosed, "")
}

// TestScopeOverlap_OwnPRMergedAndClosedStale pins approval condition 2: a
// run whose own PR merged is stale/pr_merged, one whose own PR closed with no
// newer stage activity is stale/pr_closed; neither is class code.
func TestScopeOverlap_OwnPRMergedAndClosedStale(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	merged := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	closed := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	overlapClassWithPR(merged)
	overlapClassWithPR(closed)
	f.overlapClassSeedAudit(merged.ID, CategoryPRMerged, 4, now)
	f.overlapClassAge(closed, now.Add(-2*time.Hour))
	f.overlapClassSeedAudit(closed.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
	got := f.compute(t, self)
	overlapClassEntry(t, got, merged.ID, overlapClassStale, overlapPRStateMerged, overlapStaleReasonPRMerged)
	overlapClassEntry(t, got, closed.ID, overlapClassStale, overlapPRStateClosed, overlapStaleReasonPRClosed)
}

// TestScopeOverlap_MergedEvidenceStaleDespiteStageReadFailure pins approval
// condition 1: positive merged evidence is authoritative and does not depend
// on the stage or LastForRun read.
func TestScopeOverlap_MergedEvidenceStaleDespiteStageReadFailure(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	overlapClassWithPR(other)
	f.overlapClassSeedAudit(other.ID, CategoryPRMerged, 3, time.Now().UTC())
	f.rr.failStagesRun, f.rr.failStagesCall = other.ID, 2
	f.oa.failLast = other.ID
	e := overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassStale, overlapPRStateMerged, overlapStaleReasonPRMerged)
	if e.Stage != "" {
		t.Fatalf("stage = %q, want empty: the stage read failed", e.Stage)
	}
}

// overlapClassRetryPair seeds a terminal parent P (PR URL, RetryAttempt
// parentAttempt) and a pending child K (ParentRunID P, RetryAttempt
// childAttempt, own plan [x.go]) overlapping self on x.go.
func (f *overlapFixture) overlapClassRetryPair(t *testing.T, parentAttempt, childAttempt int) (self, parent, child *run.Run) {
	t.Helper()
	self = f.seedPlannedRun(t, run.StateRunning, overlapPlan("x.go"))
	parent = f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("x.go"))
	parent.RetryAttempt = parentAttempt
	overlapClassWithPR(parent)
	child = f.seedPlannedRun(t, run.StatePending, overlapPlan("x.go"))
	child.ParentRunID = &parent.ID
	child.RetryAttempt = childAttempt
	return self, parent, child
}

func TestScopeOverlap_CIRetryChildParentMerged(t *testing.T) {
	f := newOverlapFixture(t)
	self, parent, child := f.overlapClassRetryPair(t, 0, 1)
	f.overlapClassSeedAudit(parent.ID, CategoryPRMerged, 7, time.Now().UTC())
	got := f.compute(t, self)
	assertNotReported(t, got, parent.ID, "terminal parent")
	overlapClassEntry(t, got, child.ID, overlapClassStale, overlapPRStateMerged, overlapStaleReasonParentPRMerged)
}

func TestScopeOverlap_CIRetryChildOpenPRParentMerged(t *testing.T) {
	f := newOverlapFixture(t)
	self, parent, child := f.overlapClassRetryPair(t, 0, 1)
	overlapClassWithPR(child)
	f.overlapClassSeedAudit(parent.ID, CategoryPRMerged, 7, time.Now().UTC())
	overlapClassEntry(t, f.compute(t, self), child.ID, overlapClassStale, overlapPRStateMerged, overlapStaleReasonParentPRMerged)
}

func TestScopeOverlap_CIRetryChildParentClosed(t *testing.T) {
	t.Run("close newer than every child stage", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self, parent, child := f.overlapClassRetryPair(t, 0, 1)
		f.overlapClassAge(child, now.Add(-2*time.Hour))
		f.overlapClassSeedAudit(parent.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
		overlapClassEntry(t, f.compute(t, self), child.ID, overlapClassStale, overlapPRStateClosed, overlapStaleReasonParentPRClosed)
	})
	t.Run("child stage newer than the parent close", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self, parent, child := f.overlapClassRetryPair(t, 0, 1)
		f.overlapClassAge(child, now.Add(-2*time.Hour))
		f.overlapClassSeedAudit(parent.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
		f.overlapClassStages(child.ID)[0].UpdatedAt = now.Add(-30 * time.Minute)
		overlapClassEntry(t, f.compute(t, self), child.ID, overlapClassCode, overlapPRStateClosed, "")
	})
}

func TestScopeOverlap_CIRetryChildParentReadFailure(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self, parent, child := f.overlapClassRetryPair(t, 0, 1)
	f.overlapClassAge(child, now.Add(-overlapClassOld))
	f.rr.failGetRun = parent.ID
	overlapClassEntry(t, f.compute(t, self), child.ID, overlapClassCode, overlapPRStateNone, "")
}

func TestScopeOverlap_RecoveryChildNotParentStale(t *testing.T) {
	f := newOverlapFixture(t)
	self, parent, child := f.overlapClassRetryPair(t, 1, 1)
	f.overlapClassSeedAudit(parent.ID, CategoryPRMerged, 7, time.Now().UTC())
	overlapClassEntry(t, f.compute(t, self), child.ID, overlapClassCode, overlapPRStateNone, "")
}

// TestScopeOverlap_ParentAndCloseReadFailuresKeepCode pins approval
// condition 3: with 30-day-old activity, a failed parent PR-category read, a
// failed close-list read and a failed revive-list read each keep class code.
func TestScopeOverlap_ParentAndCloseReadFailuresKeepCode(t *testing.T) {
	t.Run("parent PR-category read fails", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self, parent, child := f.overlapClassRetryPair(t, 0, 1)
		f.overlapClassAge(child, now.Add(-overlapClassOld))
		f.overlapClassFailCategory(parent.ID, CategoryPRMerged)
		overlapClassEntry(t, f.compute(t, self), child.ID, overlapClassCode, overlapPRStateNone, "")
	})
	t.Run("close-list read fails", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.overlapClassAge(other, now.Add(-overlapClassOld))
		f.overlapClassFailCategory(other.ID, CategoryPRClosedWithoutMerge)
		overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateUnknown, "")
	})
	t.Run("revive-list read fails", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.overlapClassAge(other, now.Add(-overlapClassOld))
		f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-overlapClassOld+time.Hour))
		f.overlapClassFailCategory(other.ID, CategoryRunRevivedOnReopen)
		overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateUnknown, "")
	})
}

func TestScopeOverlap_StaleIdle(t *testing.T) {
	t.Run("everything 30 days old", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.overlapClassAge(other, now.Add(-overlapClassOld))
		lastAt := now.Add(-overlapClassOld + time.Hour)
		f.overlapClassSeedAudit(other.ID, "stage_transition", 2, lastAt)
		e := overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassStale, overlapPRStateNone, overlapStaleReasonIdle)
		if !e.UpdatedAt.Equal(lastAt) {
			t.Fatalf("updated_at = %v, want the newest audit entry %v", e.UpdatedAt, lastAt)
		}
	})
	t.Run("audit entry 1 day old", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.overlapClassAge(other, now.Add(-overlapClassOld))
		f.overlapClassSeedAudit(other.ID, "stage_transition", 2, now.Add(-24*time.Hour))
		overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
	})
}

func TestScopeOverlap_IdleCountsStageTimestamps(t *testing.T) {
	t.Run("stage UpdatedAt 1 day old", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.overlapClassAge(other, now.Add(-overlapClassOld))
		recent := now.Add(-24 * time.Hour)
		f.overlapClassStages(other.ID)[0].UpdatedAt = recent
		e := overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
		if !e.UpdatedAt.Equal(recent) {
			t.Fatalf("updated_at = %v, want the stage UpdatedAt %v", e.UpdatedAt, recent)
		}
	})
	t.Run("stage CreatedAt 1 day old", func(t *testing.T) {
		f := newOverlapFixture(t)
		now := f.overlapClassPin()
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.overlapClassAge(other, now.Add(-overlapClassOld))
		f.overlapClassStages(other.ID)[0].CreatedAt = now.Add(-24 * time.Hour)
		overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
	})
}

func TestScopeOverlap_IdleUndecidedOnStageReadFailure(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.overlapClassAge(other, now.Add(-overlapClassOld))
	f.rr.failStagesRun, f.rr.failStagesCall = other.ID, 2
	e := overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
	if e.Stage != "" {
		t.Fatalf("stage = %q, want empty on a stage read failure", e.Stage)
	}
}

func TestScopeOverlap_IdleUndecidedOnPRReadFailure(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.overlapClassAge(other, now.Add(-overlapClassOld))
	f.au.listByCategoryErrCategory = CategoryPRMerged
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateUnknown, "")
}

func TestScopeOverlap_IdleUndecidedOnAuditReadFailure(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	old := now.Add(-overlapClassOld)
	f.overlapClassAge(other, old)
	f.oa.failLast = other.ID
	e := overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
	if !e.UpdatedAt.Equal(old) {
		t.Fatalf("updated_at = %v, want %v from the run and stages", e.UpdatedAt, old)
	}
}

func TestScopeOverlap_LastForRunNilEntry(t *testing.T) {
	t.Run("fresh run", func(t *testing.T) {
		f := newOverlapFixture(t)
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.oa.nilLast = other.ID
		stamp := time.Now().UTC().Add(-time.Minute)
		f.overlapClassAge(other, stamp)
		e := overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
		if !e.UpdatedAt.Equal(stamp) {
			t.Fatalf("updated_at = %v, want %v", e.UpdatedAt, stamp)
		}
	})
	t.Run("every timestamp zero", func(t *testing.T) {
		f := newOverlapFixture(t)
		self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.oa.nilLast = other.ID
		f.overlapClassAge(other, time.Time{})
		got := f.compute(t, self)
		e := overlapClassEntry(t, got, other.ID, overlapClassCode, overlapPRStateNone, "")
		if !e.UpdatedAt.IsZero() {
			t.Fatalf("updated_at = %v, want zero", e.UpdatedAt)
		}
		raw, _ := json.Marshal(got)
		if bytes.Contains(raw, []byte(`"updated_at"`)) {
			t.Fatalf("a zero updated_at must be absent on the wire: %s", raw)
		}
	})
}

func TestScopeOverlap_AwaitingChildrenNeverIdle(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.rr.seedStage(other.ID, 1, run.StageStateAwaitingChildren)
	f.overlapClassAge(other, now.Add(-overlapClassOld))
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
}

func TestScopeOverlap_DispatchedOrRunningNeverIdle(t *testing.T) {
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		t.Run(string(state), func(t *testing.T) {
			f := newOverlapFixture(t)
			now := f.overlapClassPin()
			self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
			other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
			f.rr.seedStage(other.ID, 1, state)
			f.overlapClassAge(other, now.Add(-overlapClassOld))
			overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateNone, "")
		})
	}
}

func TestScopeOverlap_StaleAfterConfigOverride(t *testing.T) {
	for _, tc := range []struct {
		name       string
		staleAfter time.Duration
		class      string
		reason     string
	}{
		{"1h threshold", time.Hour, overlapClassStale, overlapStaleReasonIdle},
		{"default threshold", 0, overlapClassCode, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			f.s.cfg.ScopeOverlapStaleAfter = tc.staleAfter
			now := f.overlapClassPin()
			self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
			other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
			f.overlapClassAge(other, now.Add(-2*time.Hour))
			overlapClassEntry(t, f.compute(t, self), other.ID, tc.class, overlapPRStateNone, tc.reason)
		})
	}
}

// TestScopeOverlap_DocsOnlyCarriesStaleReason pins approval condition 6:
// docs_only outranks stale but the entry keeps its stale_reason.
func TestScopeOverlap_DocsOnlyCarriesStaleReason(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/guide.md", "x.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/guide.md"))
	overlapClassWithPR(other)
	f.overlapClassSeedAudit(other.ID, CategoryPRMerged, 3, time.Now().UTC())
	got := f.compute(t, self)
	overlapClassEntry(t, got, other.ID, overlapClassDocsOnly, overlapPRStateMerged, overlapStaleReasonPRMerged)
	raw, _ := json.Marshal(got)
	if !bytes.Contains(raw, []byte(`"class":"docs_only"`)) || !bytes.Contains(raw, []byte(`"stale_reason":"pr_merged"`)) {
		t.Fatalf("wire payload lacks docs_only + stale_reason: %s", raw)
	}
}

func TestScopeOverlap_OrderCodeFirst(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("code.go", "docs/x.md"))
	docs := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/x.md"))
	stale := f.seedPlannedRun(t, run.StateRunning, overlapPlan("code.go"))
	code := f.seedPlannedRun(t, run.StateRunning, overlapPlan("code.go"))
	for r, ref := range map[*run.Run]string{docs: "issue:a-docs", stale: "issue:b-stale", code: "issue:c-code"} {
		r.TriggerRef = &ref
	}
	overlapClassWithPR(stale)
	f.overlapClassSeedAudit(stale.ID, CategoryPRMerged, 3, time.Now().UTC())
	got := f.compute(t, self)
	var order []string
	for _, e := range got.Overlaps {
		order = append(order, e.Class)
	}
	if want := "code,stale,docs_only"; strings.Join(order, ",") != want {
		t.Fatalf("class order = %v, want %s", order, want)
	}
	if got.Overlaps[0].RunID != code.ID.String() {
		t.Fatalf("first entry = %s, want the code run %s", got.Overlaps[0].RunID, code.ID)
	}
}

func TestScopeOverlap_ClassFieldsOnEveryEntry(t *testing.T) {
	f := newOverlapFixture(t)
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go", "docs/x.md"))
	f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.seedPlannedRun(t, run.StatePending, overlapPlan("docs/x.md"))
	got := f.compute(t, self)
	if len(got.Overlaps) != 2 {
		t.Fatalf("overlaps = %+v, want 2", got.Overlaps)
	}
	for _, e := range got.Overlaps {
		if e.Class == "" || e.PRState == "" || e.UpdatedAt.IsZero() {
			t.Fatalf("entry %s class/pr_state/updated_at = %q/%q/%v, want all set", e.RunID, e.Class, e.PRState, e.UpdatedAt)
		}
	}
}

// TestScopeOverlap_ClosedUndecidedOnStageReadFailure: a pr_closed verdict
// depends on the stage read (approval condition 1), so a fresh closed run
// whose stage read fails stays code.
func TestScopeOverlap_ClosedUndecidedOnStageReadFailure(t *testing.T) {
	f := newOverlapFixture(t)
	now := f.overlapClassPin()
	self := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	other := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.overlapClassAge(other, now.Add(-2*time.Hour))
	f.overlapClassSeedAudit(other.ID, CategoryPRClosedWithoutMerge, 5, now.Add(-time.Hour))
	f.rr.failStagesRun, f.rr.failStagesCall = other.ID, 2
	overlapClassEntry(t, f.compute(t, self), other.ID, overlapClassCode, overlapPRStateClosed, "")
}

// --- Strict clearance scope (E5717.1 / #6036 R1, S2, V11, Y4) ---

// clearanceApprovalCallAudit fails the failCall-th (1-based)
// approval_submitted read for one run. clearanceResolveScope reads every
// approval channel in ONE read (clearanceLoadApprovalScope, #6192), so call 1
// fails both the add and the remove shape; each test keeps its own shape (the
// peer's only shared path rides the add, or the remove would drop it).
type clearanceApprovalCallAudit struct {
	*overlapClassAuditFake
	failRun  uuid.UUID
	failCall int
	calls    int
}

func (a *clearanceApprovalCallAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if runID == a.failRun && category == "approval_submitted" {
		a.calls++
		if a.calls == a.failCall {
			return nil, errors.New("injected approval_submitted read failure")
		}
	}
	return a.overlapClassAuditFake.ListForRunByCategory(ctx, runID, category)
}

// seedClearanceApproval appends an approve entry whose payload carries
// stageID (raw, so a malformed or absent value can be seeded) and field.
func (f *overlapFixture) seedClearanceApproval(t *testing.T, runID uuid.UUID, stageID any, field string, paths ...string) {
	t.Helper()
	body := map[string]any{"decision": "approve", field: paths}
	if stageID != nil {
		body["stage_id"] = stageID
	}
	payload, _ := json.Marshal(body)
	if _, err := f.au.AppendChained(context.Background(), audit.ChainAppendParams{RunID: runID, Category: "approval_submitted", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func assertClearanceScope(t *testing.T, set map[string]struct{}, ev, wantEv string, wantPaths ...string) {
	t.Helper()
	if ev != wantEv {
		t.Fatalf("evidence = %q, want %q (set %v)", ev, wantEv, set)
	}
	if wantEv != "" {
		if set != nil {
			t.Fatalf("evidence %q came with a set %v; want nil", ev, set)
		}
		return
	}
	got := make([]string, 0, len(set))
	for p := range set {
		got = append(got, p)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("set = %v, want %v", got, wantPaths)
	}
}

func TestClearanceResolveScope_Resolves(t *testing.T) {
	f := newOverlapFixture(t)
	r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go", "gone.go"))
	ps := f.planStageID(t, r.ID).String()
	f.seedClearanceApproval(t, r.ID, ps, "add_scope_files", "added.go")
	f.seedClearanceApproval(t, r.ID, ps, "remove_scope_files", "gone.go")
	f.seedAmendment(t, r.ID, scopeamendment.StatusApproved, "amended.go")
	f.seedAmendment(t, r.ID, scopeamendment.StatusPending, "pending.go")
	set, ev := f.s.clearanceResolveScope(context.Background(), r)
	assertClearanceScope(t, set, ev, "", "a.go", "a_test.go", "added.go", "added_test.go", "amended.go", "amended_test.go")
}

// The peer's ONLY path matching the subject comes from the approval add
// channel, and that read fails: unknown (scope_read_failed), never a smaller
// set.
func TestClearanceResolveScope_ApprovalAddReadFails_Unknown(t *testing.T) {
	f := newOverlapFixture(t)
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("other.go"))
	f.seedClearanceApproval(t, peer.ID, f.planStageID(t, peer.ID).String(), "add_scope_files", "shared.go")
	f.s.cfg.AuditRepo = &clearanceApprovalCallAudit{overlapClassAuditFake: f.oa, failRun: peer.ID, failCall: 1}
	set, ev := f.s.clearanceResolveScope(context.Background(), peer)
	assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
}

func TestClearanceResolveScope_ApprovalRemoveReadFails_Unknown(t *testing.T) {
	f := newOverlapFixture(t)
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	f.seedClearanceApproval(t, peer.ID, f.planStageID(t, peer.ID).String(), "remove_scope_files", "shared.go")
	f.s.cfg.AuditRepo = &clearanceApprovalCallAudit{overlapClassAuditFake: f.oa, failRun: peer.ID, failCall: 1}
	set, ev := f.s.clearanceResolveScope(context.Background(), peer)
	assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
}

// clearanceDegradedStageRows seeds, per row, a peer whose only shared path a
// remove entry would drop, with the entry's stage lookup degraded.
func clearanceDegradedStageRows(t *testing.T) []struct {
	name string
	seed func(f *overlapFixture, peer *run.Run)
} {
	t.Helper()
	return []struct {
		name string
		seed func(f *overlapFixture, peer *run.Run)
	}{
		{"no stage_id", func(f *overlapFixture, peer *run.Run) {
			f.seedClearanceApproval(t, peer.ID, nil, "remove_scope_files", "shared.go")
		}},
		{"unparseable stage_id", func(f *overlapFixture, peer *run.Run) {
			f.seedClearanceApproval(t, peer.ID, "not-a-uuid", "remove_scope_files", "shared.go")
		}},
		{"GetStage error", func(f *overlapFixture, peer *run.Run) {
			f.seedClearanceApproval(t, peer.ID, uuid.NewString(), "remove_scope_files", "shared.go")
		}},
		{"empty stage type", func(f *overlapFixture, peer *run.Run) {
			st := f.rr.seedStage(peer.ID, 1, run.StageStateSucceeded)
			f.rr.mu.Lock()
			st.Type = ""
			f.rr.mu.Unlock()
			f.seedClearanceApproval(t, peer.ID, st.ID.String(), "remove_scope_files", "shared.go")
		}},
	}
}

func TestClearanceResolveScope_StageLookupDegraded_Unknown(t *testing.T) {
	for _, tc := range clearanceDegradedStageRows(t) {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
			tc.seed(f, peer)
			set, ev := f.s.clearanceResolveScope(context.Background(), peer)
			assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
		})
	}
	// nil RunRepo: the plan load would fail first, so drive the strict
	// remove loader directly to isolate the stage check.
	t.Run("nil RunRepo", func(t *testing.T) {
		f := newOverlapFixture(t)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
		f.seedClearanceApproval(t, peer.ID, f.planStageID(t, peer.ID).String(), "remove_scope_files", "shared.go")
		f.s.cfg.RunRepo = nil
		got, err := f.s.clearanceLoadApprovalScope(context.Background(), peer.ID)
		if !errors.Is(err, errClearanceStageUnverifiable) || got.remove != nil {
			t.Fatalf("remove, err = %v, %v; want nil, errClearanceStageUnverifiable", got.remove, err)
		}
		if got := clearanceScopeEvidence(err); got != watchClearanceEvidenceScopeUnresolved {
			t.Fatalf("evidence = %q, want scope_unresolved", got)
		}
	})
	// Controls: a plan stage folds; a positively resolved non-plan stage is
	// skipped (the path stays) with no evidence.
	t.Run("plan stage folds", func(t *testing.T) {
		f := newOverlapFixture(t)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go", "keep.go"))
		f.seedClearanceApproval(t, peer.ID, f.planStageID(t, peer.ID).String(), "remove_scope_files", "shared.go")
		set, ev := f.s.clearanceResolveScope(context.Background(), peer)
		assertClearanceScope(t, set, ev, "", "keep.go", "keep_test.go")
	})
	t.Run("non-plan stage skipped", func(t *testing.T) {
		f := newOverlapFixture(t)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
		st := f.rr.seedStage(peer.ID, 1, run.StageStateSucceeded)
		f.rr.mu.Lock()
		st.Type = run.StageTypeImplement
		f.rr.mu.Unlock()
		f.seedClearanceApproval(t, peer.ID, st.ID.String(), "remove_scope_files", "shared.go")
		set, ev := f.s.clearanceResolveScope(context.Background(), peer)
		assertClearanceScope(t, set, ev, "", "shared.go", "shared_test.go")
	})
}

// The legacy prompt-path loaders still fold on every degraded row.
func TestApprovalEntryStageIsPlan_LegacyStillFolds(t *testing.T) {
	for _, tc := range clearanceDegradedStageRows(t) {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
			tc.seed(f, peer)
			if got, err := f.s.loadApprovalRemoveScopeFiles(context.Background(), peer.ID); err != nil || strings.Join(got, ",") != "shared.go" {
				t.Fatalf("legacy remove = %v (err %v), want [shared.go] (folded)", got, err)
			}
		})
	}
	t.Run("nil RunRepo", func(t *testing.T) {
		f := newOverlapFixture(t)
		f.s.cfg.RunRepo = nil
		if !f.s.approvalEntryStageIsPlan(context.Background(), &audit.Entry{ID: uuid.New(), Payload: []byte(`{}`)}) {
			t.Fatal("legacy filter must fold with no run repository")
		}
	})
}

// seedMalformedPlan seeds a plan stage whose standard_v1 plan artifact does
// not unmarshal.
func (f *overlapFixture) seedMalformedPlan(t *testing.T, runID uuid.UUID) {
	t.Helper()
	st := f.rr.seedStage(runID, 0, run.StageStateAwaitingApproval)
	sv := "standard_v1"
	if _, err := f.art.Create(context.Background(), artifact.CreateParams{
		StageID: st.ID, Kind: artifact.KindPlan, SchemaVersion: &sv,
		Content: []byte(`{"scope": "not an object"}`), ContentHash: "hash",
	}); err != nil {
		t.Fatal(err)
	}
}

// malformedChildOfParent seeds a valid-plan parent and a ParentRunID child
// whose own plan artifact is malformed.
func malformedChildOfParent(t *testing.T, f *overlapFixture) *run.Run {
	t.Helper()
	parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("parent.go"))
	child := f.seedPlannedRun(t, run.StateRunning, nil)
	f.rr.mu.Lock()
	child.ParentRunID = &parent.ID
	f.rr.mu.Unlock()
	f.seedMalformedPlan(t, child.ID)
	return child
}

func TestClearanceResolveScope_MalformedPlanNotParent(t *testing.T) {
	f := newOverlapFixture(t)
	child := malformedChildOfParent(t, f)
	set, ev := f.s.clearanceResolveScope(context.Background(), child)
	assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)

	t.Run("no plan anywhere is plan_absent", func(t *testing.T) {
		g := newOverlapFixture(t)
		parent := g.seedPlannedRun(t, run.StateSucceeded, nil)
		orphan := g.seedPlannedRun(t, run.StateRunning, nil)
		g.rr.mu.Lock()
		orphan.ParentRunID = &parent.ID
		g.rr.mu.Unlock()
		set, ev := g.s.clearanceResolveScope(context.Background(), orphan)
		assertClearanceScope(t, set, ev, watchClearanceEvidencePlanAbsent)
	})
	t.Run("valid own plan before a parent", func(t *testing.T) {
		g := newOverlapFixture(t)
		parent := g.seedPlannedRun(t, run.StateSucceeded, overlapPlan("parent.go"))
		retry := g.seedPlannedRun(t, run.StateRunning, nil)
		g.rr.mu.Lock()
		retry.ParentRunID = &parent.ID
		g.rr.mu.Unlock()
		set, ev := g.s.clearanceResolveScope(context.Background(), retry)
		assertClearanceScope(t, set, ev, "", "parent.go", "parent_test.go")
	})
}

// The legacy loader still walks past a malformed plan to the parent's.
func TestTryLoadPlanForRun_LegacyMalformedStillWalks(t *testing.T) {
	f := newOverlapFixture(t)
	child := malformedChildOfParent(t, f)
	p, err := f.s.loadApprovedPlanForRun(context.Background(), child.ID)
	if err != nil || p == nil || len(p.Scope.Files) != 1 || p.Scope.Files[0].Path != "parent.go" {
		t.Fatalf("legacy plan, err = %+v, %v; want the parent's plan", p, err)
	}
}

func TestClearanceResolveScope_AmendmentListFails(t *testing.T) {
	f := newOverlapFixture(t)
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.sa.failRun = peer.ID
	set, ev := f.s.clearanceResolveScope(context.Background(), peer)
	assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
}

// Y4: an unwired store is scope_unresolved, never "nothing to fold".
func TestClearanceResolveScope_UnwiredRepositories(t *testing.T) {
	cases := []struct {
		name  string
		unset func(s *Server)
	}{
		{"nil AuditRepo", func(s *Server) { s.cfg.AuditRepo = nil }},
		{"nil ScopeAmendmentRepo", func(s *Server) { s.cfg.ScopeAmendmentRepo = nil }},
		{"nil ArtifactRepo", func(s *Server) { s.cfg.ArtifactRepo = nil }},
		{"nil RunRepo", func(s *Server) { s.cfg.RunRepo = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
			tc.unset(f.s)
			set, ev := f.s.clearanceResolveScope(context.Background(), peer)
			assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
		})
	}
}

func TestClearanceResolveScope_UndecodableApprovalPayload(t *testing.T) {
	f := newOverlapFixture(t)
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	if _, err := f.au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: peer.ID, Category: "approval_submitted", Payload: []byte(`{"decision": 7}`),
	}); err != nil {
		t.Fatal(err)
	}
	set, ev := f.s.clearanceResolveScope(context.Background(), peer)
	assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
}

func TestClearanceResolveScope_ParentWalkDepthCap(t *testing.T) {
	f := newOverlapFixture(t)
	cur := f.seedPlannedRun(t, run.StateRunning, nil)
	start := cur
	for i := 0; i < retryPlanChainDepth; i++ {
		next := f.seedPlannedRun(t, run.StateSucceeded, nil)
		f.rr.mu.Lock()
		cur.ParentRunID = &next.ID
		f.rr.mu.Unlock()
		cur = next
	}
	set, ev := f.s.clearanceResolveScope(context.Background(), start)
	assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
}

// --- #6192: the resolver matches implement's effective scope ---

// seedClearanceApprovalBody appends an approve entry on the run's plan stage
// carrying body's channels.
func (f *overlapFixture) seedClearanceApprovalBody(t *testing.T, runID uuid.UUID, body map[string]any) {
	t.Helper()
	body["decision"] = "approve"
	body["stage_id"] = f.planStageID(t, runID).String()
	payload, _ := json.Marshal(body)
	if _, err := f.au.AppendChained(context.Background(), audit.ChainAppendParams{RunID: runID, Category: "approval_submitted", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

// clearanceScopePlan builds a plan whose top-level scope is top and whose
// sub_plans are subs (nil subs: no decomposition). Each path is modify unless
// it carries a "delete:" prefix.
func clearanceScopePlan(top []string, subs ...[]string) *plan.Plan {
	files := func(paths []string) []plan.ScopeFile {
		var out []plan.ScopeFile
		for _, p := range paths {
			op := plan.FileOperation("modify")
			if strings.HasPrefix(p, "delete:") {
				p, op = strings.TrimPrefix(p, "delete:"), "delete"
			}
			out = append(out, plan.ScopeFile{Path: p, Operation: op})
		}
		return out
	}
	p := &plan.Plan{Scope: plan.Scope{Files: files(top)}}
	if len(subs) > 0 {
		p.Decomposition = &plan.Decomposition{}
		for i, sub := range subs {
			sp := plan.SubPlanSummary{Title: fmt.Sprintf("s%d", i)}
			if sub != nil {
				sp.Scope = &plan.Scope{Files: files(sub)}
			}
			p.Decomposition.SubPlans = append(p.Decomposition.SubPlans, sp)
		}
	}
	return p
}

// clearanceSliceChild seeds a slice child of parent (DecomposedFrom,
// ParentRunID and SliceIndex set, no plan stage).
func (f *overlapFixture) clearanceSliceChild(t *testing.T, parent *run.Run, idx int) *run.Run {
	t.Helper()
	c := f.seedPlannedRun(t, run.StateRunning, nil)
	f.rr.mu.Lock()
	c.DecomposedFrom, c.ParentRunID, c.SliceIndex, c.AccountID = &parent.ID, &parent.ID, &idx, parent.AccountID
	f.rr.mu.Unlock()
	return c
}

// clearanceRetryChild seeds a ParentRunID-only child of parent (no plan
// stage).
func (f *overlapFixture) clearanceRetryChild(t *testing.T, parent *run.Run) *run.Run {
	t.Helper()
	c := f.seedPlannedRun(t, run.StateRunning, nil)
	f.rr.mu.Lock()
	c.ParentRunID, c.AccountID = &parent.ID, parent.AccountID
	f.rr.mu.Unlock()
	return c
}

func (f *overlapFixture) resolve(t *testing.T, r *run.Run) (map[string]struct{}, string) {
	t.Helper()
	return f.s.clearanceResolveScope(context.Background(), r)
}

// A1: the child's only path shared with a peer (non-Go, so no sibling is
// shared) is removed only on the PARENT's approval row.
func TestClearanceResolveScope_ParentRemoveFallback(t *testing.T) {
	t.Run("retry child inherits the parent's removal", func(t *testing.T) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("pkg/shared/config.yaml", "pkg/k/keep.yaml"))
		f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"remove_scope_files": []string{"pkg/shared/config.yaml"}})
		set, ev := f.resolve(t, f.clearanceRetryChild(t, parent))
		assertClearanceScope(t, set, ev, "", "pkg/k/keep.yaml")
	})
	t.Run("slice child inherits the parent's removal", func(t *testing.T) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"},
			[]string{"pkg/shared/config.yaml", "pkg/k/keep.yaml"}, []string{"pkg/b/b.yaml"}))
		f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"remove_scope_files": []string{"pkg/shared/config.yaml"}})
		set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 0))
		assertClearanceScope(t, set, ev, "", "pkg/k/keep.yaml")
	})
	t.Run("add falls back too", func(t *testing.T) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("pkg/k/keep.yaml"))
		f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"add_scope_files": []string{"pkg/add/add.yaml"}})
		set, ev := f.resolve(t, f.clearanceRetryChild(t, parent))
		assertClearanceScope(t, set, ev, "", "pkg/add/add.yaml", "pkg/k/keep.yaml")
	})
	t.Run("own channel wins over the parent's", func(t *testing.T) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("pkg/a.yaml", "pkg/b.yaml", "pkg/c.yaml"))
		f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"remove_scope_files": []string{"pkg/a.yaml"}})
		child := f.clearanceRetryChild(t, parent)
		child.State = run.StateRunning
		st := f.rr.seedStage(child.ID, 0, run.StageStateSucceeded)
		f.seedClearanceApproval(t, child.ID, st.ID.String(), "remove_scope_files", "pkg/b.yaml")
		set, ev := f.resolve(t, child)
		assertClearanceScope(t, set, ev, "", "pkg/a.yaml", "pkg/c.yaml")
	})
	t.Run("parent approval read failure is unknown", func(t *testing.T) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("pkg/k/keep.yaml"))
		child := f.clearanceRetryChild(t, parent)
		f.s.cfg.AuditRepo = &clearanceApprovalCallAudit{overlapClassAuditFake: f.oa, failRun: parent.ID, failCall: 1}
		set, ev := f.resolve(t, child)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
}

// A3: a FLAT run has no slice fold, so f_test.go comes only from the final
// sibling fold.
func TestClearanceResolveScope_FinalSiblingFold(t *testing.T) {
	f := newOverlapFixture(t)
	r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/f/f.go"))
	set, ev := f.resolve(t, r)
	assertClearanceScope(t, set, ev, "", "pkg/f/f.go", "pkg/f/f_test.go")
}

// Condition 1: a path declared delete on one channel and modify on another
// derives its sibling (a create or modify wins).
func TestClearanceResolveScope_OperationInsensitiveSiblings(t *testing.T) {
	t.Run("sub-plan delete plus flat add", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"}, []string{"delete:pkg/x/x.go"}))
		f.seedClearanceApprovalBody(t, r.ID, map[string]any{"add_scope_files": []string{"pkg/x/x.go"}})
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, "", "pkg/top/top.yaml", "pkg/x/x.go", "pkg/x/x_test.go")
	})
	t.Run("delete-only path derives no sibling", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml", "delete:pkg/x/x.go"}))
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, "", "pkg/top/top.yaml", "pkg/x/x.go")
	})
	t.Run("cross-stage delete then modify amendment", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/y/keep.yaml"))
		f.seedClearanceAmendmentOp(t, r.ID, "pkg/y/y.go", "delete")
		f.seedClearanceAmendmentOp(t, r.ID, "pkg/y/y.go", "modify")
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, "", "pkg/y/keep.yaml", "pkg/y/y.go", "pkg/y/y_test.go")
	})
	t.Run("delete amendment on a gate-removed path", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/r/keep.yaml", "pkg/r/r.go"))
		f.seedClearanceApprovalBody(t, r.ID, map[string]any{"remove_scope_files": []string{"pkg/r/r.go"}})
		f.seedClearanceAmendmentOp(t, r.ID, "pkg/r/r.go", "delete")
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, "", "pkg/r/keep.yaml", "pkg/r/r.go", "pkg/r/r_test.go")
	})
}

// seedClearanceAmendmentOp seeds an APPROVED amendment on its own stage
// declaring path with op (the fake's Create validates the operation, so the
// entry is set directly).
func (f *overlapFixture) seedClearanceAmendmentOp(t *testing.T, runID uuid.UUID, path, op string) {
	t.Helper()
	a, err := f.sa.Create(context.Background(), scopeamendment.CreateParams{RunID: runID, StageID: uuid.New(),
		Paths: []scopeamendment.PathEntry{{Path: path, Operation: "modify"}}, Reason: "r"})
	if err != nil {
		t.Fatal(err)
	}
	f.sa.mu.Lock()
	f.sa.rows[a.ID].Paths = []scopeamendment.PathEntry{{Path: path, Operation: op}}
	f.sa.rows[a.ID].Status = scopeamendment.StatusApproved
	f.sa.mu.Unlock()
}

// A4: a decomposed child whose slice does not resolve is scope_unresolved,
// never the parent's full union.
func TestClearanceResolveScope_UnresolvedSlice(t *testing.T) {
	seed := func(t *testing.T) (*overlapFixture, *run.Run) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"},
			[]string{"pkg/a/a.yaml"}, nil))
		return f, parent
	}
	t.Run("index out of range", func(t *testing.T) {
		f, parent := seed(t)
		set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 5))
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
	t.Run("nil-scope sub-plan", func(t *testing.T) {
		f, parent := seed(t)
		set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 1))
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
	t.Run("slice emptied by moves", func(t *testing.T) {
		f, parent := seed(t)
		f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"move_scope_files_to_slice": map[string][]string{"1": {"pkg/a/a.yaml"}}})
		set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 0))
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
	t.Run("control: in-range slice resolves", func(t *testing.T) {
		f, parent := seed(t)
		set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 0))
		assertClearanceScope(t, set, ev, "", "pkg/a/a.yaml")
	})
}

// A5: pkg/g/grant.yaml is in no plan scope or amendment, only in the parent's
// add_scope_files_to_slice {0}; A7: m.go moved from slice 0 to 1.
func TestClearanceResolveScope_SliceGrantFold(t *testing.T) {
	f := newOverlapFixture(t)
	parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"},
		[]string{"pkg/a/a.yaml", "pkg/m/m.go"}, []string{"pkg/b/b.yaml"}))
	f.seedClearanceApprovalBody(t, parent.ID, map[string]any{
		"add_scope_files_to_slice":  map[string][]string{"0": {"pkg/g/grant.yaml"}},
		"move_scope_files_to_slice": map[string][]string{"1": {"pkg/m/m.go"}},
	})
	set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 0))
	assertClearanceScope(t, set, ev, "", "pkg/a/a.yaml", "pkg/g/grant.yaml")
	set, ev = f.resolve(t, f.clearanceSliceChild(t, parent, 1))
	assertClearanceScope(t, set, ev, "", "pkg/b/b.yaml", "pkg/m/m.go", "pkg/m/m_test.go")
	// The fan-out parent folds every slice's grant (#4338).
	set, ev = f.resolve(t, parent)
	assertClearanceScope(t, set, ev, "", "pkg/a/a.yaml", "pkg/b/b.yaml", "pkg/g/grant.yaml", "pkg/m/m.go", "pkg/m/m_test.go", "pkg/top/top.yaml")
}

// Condition 2: the would-empty guard is judged on the set implement judges it
// on. For a non-slice run that is the top-level scope plus the flat add (every
// non-slice pass, including merge-candidate verify, conflict resolution and
// the split_proposal backstop, which skip decomposedParentFixupScope), not
// the full-plan union: a parent whose top-level is a.yaml and whose sub-plan
// is b.yaml, removing a.yaml, keeps a.yaml.
func TestClearanceResolveScope_WouldEmptyGuard(t *testing.T) {
	t.Run("non-slice: top-level emptied, sub-plan not", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/w/a.yaml"}, []string{"pkg/w/b.yaml"}))
		f.seedClearanceApprovalBody(t, r.ID, map[string]any{"remove_scope_files": []string{"pkg/w/a.yaml"}})
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, "", "pkg/w/a.yaml", "pkg/w/b.yaml")
	})
	t.Run("control: a partial removal applies", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/w/a.yaml", "pkg/w/c.yaml"))
		f.seedClearanceApprovalBody(t, r.ID, map[string]any{"remove_scope_files": []string{"pkg/w/a.yaml"}})
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, "", "pkg/w/c.yaml")
	})
}

// A8 (D75 item 3): the child's slice is only a.yaml, the parent removes it,
// and ANOTHER implement stage's approved amendment adds b.yaml. Implement's
// per-stage guard judges the amendment-free set, so the stage without the
// amendment serves a.yaml; subtracting after the amendment fold would leave
// {b.yaml}, skip the guard and lose a.yaml.
func TestClearanceResolveScope_WouldEmptyOrdering(t *testing.T) {
	f := newOverlapFixture(t)
	parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/q/q.yaml"},
		[]string{"pkg/w/a.yaml"}, []string{"pkg/w/z.yaml"}))
	f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"remove_scope_files": []string{"pkg/w/a.yaml"}})
	child := f.clearanceSliceChild(t, parent, 0)
	f.seedAmendment(t, child.ID, scopeamendment.StatusApproved, "pkg/w/b.yaml")
	set, ev := f.resolve(t, child)
	assertClearanceScope(t, set, ev, "", "pkg/w/a.yaml", "pkg/w/b.yaml")
}

// A2 (isolation): the parent removes the slice's pkg/s/s.go, so s_test.go
// exists only through the slice's own pre-removal sibling fold
// (resolveDecomposedScopeFiles); the final fold cannot re-add it.
func TestClearanceResolveScope_CoupledSiblingPair(t *testing.T) {
	f := newOverlapFixture(t)
	parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"},
		[]string{"pkg/s/s.go", "pkg/x/x.yaml"}, []string{"pkg/b/b.yaml"}))
	f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"remove_scope_files": []string{"pkg/s/s.go"}})
	set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 0))
	assertClearanceScope(t, set, ev, "", "pkg/s/s_test.go", "pkg/x/x.yaml")
}

// A7: m.go moved from slice 0 to slice 1 is subtracted from slice 0 BEFORE
// its sibling fold, so slice 0 holds neither m.go nor m_test.go.
func TestClearanceResolveScope_MoveLostBeforeSiblings(t *testing.T) {
	f := newOverlapFixture(t)
	parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"},
		[]string{"pkg/a/a.yaml", "pkg/m/m.go"}, []string{"pkg/b/b.yaml"}))
	f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"move_scope_files_to_slice": map[string][]string{"1": {"pkg/m/m.go"}}})
	set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 0))
	assertClearanceScope(t, set, ev, "", "pkg/a/a.yaml")
}

// A9: an approved amendment re-adds a gate-removed path.
func TestClearanceResolveScope_RemovedThenAmended(t *testing.T) {
	f := newOverlapFixture(t)
	r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/r/keep.yaml", "pkg/r/r.yaml"))
	f.seedClearanceApprovalBody(t, r.ID, map[string]any{"remove_scope_files": []string{"pkg/r/r.yaml"}})
	f.seedAmendment(t, r.ID, scopeamendment.StatusApproved, "pkg/r/r.yaml")
	set, ev := f.resolve(t, r)
	assertClearanceScope(t, set, ev, "", "pkg/r/keep.yaml", "pkg/r/r.yaml")
}

func (f *overlapFixture) seedFixupTriggered(t *testing.T, runID uuid.UUID, payload []byte) {
	t.Helper()
	sid := uuid.New()
	if _, err := f.au.AppendChained(context.Background(), audit.ChainAppendParams{RunID: runID, StageID: &sid, Category: CategoryStageFixupTriggered, Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

// A10: pkg/n/new.go appears only in a stage_fixup_triggered allow_create.
func TestClearanceResolveScope_FixupAllowCreate(t *testing.T) {
	t.Run("allow_create folds with its sibling", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/n/keep.yaml"))
		f.seedFixupTriggered(t, r.ID, []byte(`{"allow_create":["pkg/n/new.go"]}`))
		f.seedFixupTriggered(t, r.ID, []byte(`{"allow_create":[]}`))
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, "", "pkg/n/keep.yaml", "pkg/n/new.go", "pkg/n/new_test.go")
	})
	t.Run("list error", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/n/keep.yaml"))
		f.oa.failCategory[r.ID] = map[string]bool{CategoryStageFixupTriggered: true}
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
	t.Run("undecodable payload", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/n/keep.yaml"))
		f.seedFixupTriggered(t, r.ID, []byte(`{"allow_create":"pkg/n/new.go"}`))
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
}

// A11: pkg/c/child.yaml appears only in a fan-out child's approved amendment.
func TestClearanceResolveScope_ParentChildAmendments(t *testing.T) {
	seed := func(t *testing.T) (*overlapFixture, *run.Run, *run.Run) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"}, []string{"pkg/a/a.yaml"}))
		child := f.clearanceSliceChild(t, parent, 0)
		f.seedAmendment(t, child.ID, scopeamendment.StatusApproved, "pkg/c/child.yaml")
		f.seedAmendment(t, child.ID, scopeamendment.StatusPending, "pkg/c/pending.yaml")
		return f, parent, child
	}
	t.Run("child amendment folds", func(t *testing.T) {
		f, parent, _ := seed(t)
		set, ev := f.resolve(t, parent)
		assertClearanceScope(t, set, ev, "", "pkg/a/a.yaml", "pkg/c/child.yaml", "pkg/top/top.yaml")
	})
	t.Run("children list error", func(t *testing.T) {
		f, parent, _ := seed(t)
		f.rr.failListRuns = true
		set, ev := f.resolve(t, parent)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
	t.Run("child amendment list error", func(t *testing.T) {
		f, parent, child := seed(t)
		f.sa.failRun = child.ID
		set, ev := f.resolve(t, parent)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
	t.Run("nil repositories", func(t *testing.T) {
		f, parent, _ := seed(t)
		f.s.cfg.RunRepo = nil
		if _, err := f.s.clearanceChildAmendments(context.Background(), parent); !errors.Is(err, errClearanceScopeUnresolved) {
			t.Fatalf("err = %v, want errClearanceScopeUnresolved", err)
		}
	})
	t.Run("an ordinary plan issues no ListRuns", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/o/o.yaml"))
		if _, ev := f.resolve(t, r); ev != "" || f.rr.listRunsCalls != 0 {
			t.Fatalf("evidence %q, ListRuns calls %d; want resolved with none", ev, f.rr.listRunsCalls)
		}
	})
}

// A6: an inherited plan, approval or child amendment is read only from a run
// in the same tenant (overlapSameTenant) and repository.
func TestClearanceResolveScope_InheritedVisibility(t *testing.T) {
	cases := []struct {
		name      string
		acct, rep string
		wantEv    string
	}{
		{"foreign tenant", "acct-b", "x/y", watchClearanceEvidenceScopeUnresolved},
		{"foreign repository", "acct-a", "other/repo", watchClearanceEvidenceScopeUnresolved},
		{"control: same tenant", "acct-a", "x/y", ""},
		{"control: untenanted parent (overlapSameTenant)", "", "x/y", ""},
	}
	for _, tc := range cases {
		t.Run("plan walk/"+tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("pkg/p/p.yaml"))
			child := f.clearanceRetryChild(t, parent)
			f.rr.mu.Lock()
			parent.AccountID, parent.Repo, child.AccountID = tc.acct, tc.rep, "acct-a"
			f.rr.mu.Unlock()
			set, ev := f.resolve(t, child)
			assertClearanceScope(t, set, ev, tc.wantEv, "pkg/p/p.yaml")
		})
		t.Run("approval fallback/"+tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("pkg/p/p.yaml"))
			f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"add_scope_files": []string{"pkg/p/add.yaml"}})
			child := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/c/c.yaml"))
			f.rr.mu.Lock()
			child.ParentRunID = &parent.ID
			parent.AccountID, parent.Repo, child.AccountID = tc.acct, tc.rep, "acct-a"
			f.rr.mu.Unlock()
			set, ev := f.resolve(t, child)
			assertClearanceScope(t, set, ev, tc.wantEv, "pkg/c/c.yaml", "pkg/p/add.yaml")
		})
		t.Run("fan-out child/"+tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			parent := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/top/top.yaml"}, []string{"pkg/a/a.yaml"}))
			child := f.clearanceSliceChild(t, parent, 0)
			f.seedAmendment(t, child.ID, scopeamendment.StatusApproved, "pkg/c/child.yaml")
			f.rr.mu.Lock()
			parent.AccountID, child.AccountID, child.Repo = "acct-a", tc.acct, tc.rep
			f.rr.mu.Unlock()
			set, ev := f.resolve(t, parent)
			assertClearanceScope(t, set, ev, tc.wantEv, "pkg/a/a.yaml", "pkg/c/child.yaml", "pkg/top/top.yaml")
		})
	}
	t.Run("parent GetRun error", func(t *testing.T) {
		f := newOverlapFixture(t)
		parent := f.seedPlannedRun(t, run.StateSucceeded, overlapPlan("pkg/p/p.yaml"))
		child := f.clearanceRetryChild(t, parent)
		f.rr.failGetRun = parent.ID
		set, ev := f.resolve(t, child)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
}

// A12: implement's base for a non-slice run is the top-level scope; an empty
// one is served unbounded, so the resolver cannot bound it.
func TestClearanceResolveScope_EmptyTopLevelScope(t *testing.T) {
	f := newOverlapFixture(t)
	r := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan(nil, []string{"pkg/e/e.yaml"}))
	set, ev := f.resolve(t, r)
	assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	ok := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"pkg/e/top.yaml"}, []string{"pkg/e/e.yaml"}))
	set, ev = f.resolve(t, ok)
	assertClearanceScope(t, set, ev, "", "pkg/e/e.yaml", "pkg/e/top.yaml")
}

func TestWatchClearanceSubmittedScope(t *testing.T) {
	for _, tc := range []struct {
		name, other, peerPath string
		submitted             *plan.Plan
		want                  []string
		collision             bool
	}{
		{"second stage only", "old.go", "shared.go", overlapPlan("shared.go"), []string{"shared.go", "shared_test.go"}, true},
		{"other stages only", "shared.go", "shared.go", overlapPlan("new.go"), []string{"new.go", "new_test.go"}, false},
		{"sub-plan only", "old.go", "shared.go", clearanceScopePlan([]string{"new.go"}, []string{"shared.go"}), []string{"new.go", "new_test.go", "shared.go", "shared_test.go"}, true},
		{"sibling only", "old.go", "shared_test.go", overlapPlan("shared.go"), []string{"shared.go", "shared_test.go"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			r := f.seedPlannedRun(t, run.StateRunning, overlapPlan(tc.other))
			f.seedClearanceApprovalBody(t, r.ID, map[string]any{"add_scope_files": []string{"overlay.go"}})
			stage := f.rr.seedStage(r.ID, 1, run.StageStateRunning)
			body, err := json.Marshal(tc.submitted)
			if err != nil {
				t.Fatal(err)
			}
			version := "standard_v1"
			created, err := f.art.Create(t.Context(), artifact.CreateParams{StageID: stage.ID, Kind: artifact.KindPlan, SchemaVersion: &version, Content: body})
			if err != nil {
				t.Fatal(err)
			}
			// A later upload supersedes this one before the check runs.
			seedBudgetPlanArtifact(t, f.art, stage.ID, overlapPlan(tc.other))
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(tc.peerPath))
			// Only the Create input is authoritative, even if the returned
			// metadata carries a different copy of the plan.
			binding := *created
			binding.Content, _ = json.Marshal(overlapPlan(tc.other))
			set, ev := clearanceSubmittedScope(r.ID, stage, &binding, body)
			assertClearanceScope(t, set, ev, "", tc.want...)
			pairs := f.s.watchClearancePairs(t.Context(), r, set)
			p := pairFor(pairs, peer.ID)
			if pairs.Unknown() || (p != nil && p.Class == watchClearancePairCode) != tc.collision {
				t.Fatalf("pairs = %+v, want collision %t", pairs, tc.collision)
			}
		})
	}

	id, sid := uuid.New(), uuid.New()
	stage := &run.Stage{RunID: id, ID: sid, Type: run.StageTypePlan}
	created := &artifact.Artifact{StageID: sid, Kind: artifact.KindPlan}
	valid, _ := json.Marshal(overlapPlan("valid.go"))
	for _, tc := range []struct {
		name     string
		runID    uuid.UUID
		stage    *run.Stage
		artifact *artifact.Artifact
		body     []byte
	}{
		{"missing stage", id, nil, created, valid},
		{"missing artifact", id, stage, nil, valid},
		{"non-plan stage", id, &run.Stage{RunID: id, ID: sid, Type: run.StageTypeImplement}, created, valid},
		{"wrong run", uuid.New(), stage, created, valid},
		{"empty run ids", uuid.Nil, &run.Stage{ID: sid, Type: run.StageTypePlan}, created, valid},
		{"wrong kind", id, stage, &artifact.Artifact{StageID: sid, Kind: artifact.KindPullRequest}, valid},
		{"wrong stage", id, stage, &artifact.Artifact{StageID: uuid.New(), Kind: artifact.KindPlan}, valid},
		{"empty stage ids", id, &run.Stage{RunID: id, Type: run.StageTypePlan}, &artifact.Artifact{Kind: artifact.KindPlan}, valid},
		{"absent scope", id, stage, created, []byte(`{}`)},
		{"null scope", id, stage, created, []byte(`{"scope":null}`)},
		{"empty scope", id, stage, created, []byte(`{"scope":{"files":[]}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, ev := clearanceSubmittedScope(tc.runID, tc.stage, tc.artifact, tc.body)
			assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
		})
	}
}

// clearanceSnapshotRepo returns independent snapshots for one run. A decision
// made just after ListByRun must not move a path between two separate reads.
type clearanceSnapshotRepo struct {
	scopeamendment.Repository
	mu      sync.Mutex
	runID   uuid.UUID
	items   []*scopeamendment.Amendment
	approve uuid.UUID
	reads   int
}

func (r *clearanceSnapshotRepo) ListByRun(ctx context.Context, id uuid.UUID) ([]*scopeamendment.Amendment, error) {
	if id != r.runID {
		return r.Repository.ListByRun(ctx, id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	out := make([]*scopeamendment.Amendment, len(r.items))
	for i, a := range r.items {
		if a != nil {
			row := *a
			row.Paths = append([]scopeamendment.PathEntry(nil), a.Paths...)
			out[i] = &row
			if r.approve != uuid.Nil && a.ID == r.approve {
				a.Status = scopeamendment.StatusApproved
			}
		}
	}
	return out, nil
}

func clearanceRequest(id uuid.UUID, path string) *scopeamendment.Amendment {
	return &scopeamendment.Amendment{
		ID: uuid.New(), RunID: id, StageID: uuid.New(), Status: scopeamendment.StatusPending,
		Paths: []scopeamendment.PathEntry{{Path: path, Operation: "modify"}},
	}
}

func TestWatchClearanceAmendmentSnapshot(t *testing.T) {
	t.Run("approval between reads", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.yaml"))
		first := clearanceRequest(r.ID, "shared.yaml")
		second := clearanceRequest(r.ID, "second.yaml")
		repo := &clearanceSnapshotRepo{Repository: f.sa, runID: r.ID, items: []*scopeamendment.Amendment{first, second}, approve: first.ID}
		f.s.cfg.ScopeAmendmentRepo = repo
		set, ev := f.s.clearanceEffectiveScope(t.Context(), r, second)
		pairs := f.s.watchClearancePairs(t.Context(), r, set)
		p := pairFor(pairs, peer.ID)
		if repo.reads != 1 || p == nil || p.Class != watchClearancePairCode {
			t.Fatalf("subject reads = %d, pairs = %+v, want one read and a code collision", repo.reads, pairs)
		}
		assertClearanceScope(t, set, ev, "", "base.yaml", "second.yaml", "shared.yaml")
	})
	for _, status := range []scopeamendment.Status{scopeamendment.StatusApproved, scopeamendment.StatusPending, scopeamendment.StatusDenied, scopeamendment.StatusLapsed} {
		t.Run(string(status), func(t *testing.T) {
			f := newOverlapFixture(t)
			r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
			trigger := clearanceRequest(r.ID, "trigger.yaml")
			other := clearanceRequest(r.ID, "other.go")
			other.Status = status
			other.Paths[0].Operation = "create"
			f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{runID: r.ID, items: []*scopeamendment.Amendment{trigger, other}}
			set, ev := f.s.clearanceEffectiveScope(t.Context(), r, trigger)
			if status == scopeamendment.StatusApproved || status == scopeamendment.StatusPending {
				assertClearanceScope(t, set, ev, "", "base.yaml", "other.go", "other_test.go", "trigger.yaml")
			} else {
				assertClearanceScope(t, set, ev, "", "base.yaml", "trigger.yaml")
			}
		})
	}
	t.Run("approved trigger uses stored paths", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
		trigger := clearanceRequest(r.ID, "stale.yaml")
		stored := *trigger
		stored.Status = scopeamendment.StatusApproved
		stored.Paths = []scopeamendment.PathEntry{{Path: "removed.go", Operation: "delete"}}
		f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{runID: r.ID, items: []*scopeamendment.Amendment{&stored}}
		set, ev := f.s.clearanceEffectiveScope(t.Context(), r, trigger)
		assertClearanceScope(t, set, ev, "", "base.yaml", "removed.go", "removed_test.go")
	})
	t.Run("pending peer only", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.yaml"))
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("peer.yaml"))
		f.seedAmendment(t, peer.ID, scopeamendment.StatusPending, "shared.yaml")
		if got := f.pairs(t, r); len(got.Pairs) != 0 || got.Unknown() {
			t.Fatalf("pending peer produced pairs %+v", got)
		}
	})
	t.Run("watch status approved only", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		a, _ := f.wstPlanRun("", run.StateRunning, wsNow, "shared.yaml")
		b, stage := f.wstPlanRun("", run.StateRunning, wsNow, "other.yaml")
		f.amendment(b.ID, stage.ID, "shared.yaml", "pending")
		sec, _ := watchClearanceStatusOverlapTRead(f)
		if sec.ScannedRuns != 2 || len(sec.Pairs) != 0 || len(sec.Unknown) != 0 {
			t.Fatalf("pending request changed watch status overlap: %+v", sec)
		}
		f.sar.mu.Lock()
		f.sar.rows[f.sar.order[0]].Status = scopeamendment.StatusApproved
		f.sar.mu.Unlock()
		sec, _ = watchClearanceStatusOverlapTRead(f)
		if len(sec.Pairs) != 1 || sec.Pairs[0].PathCount != 1 {
			t.Fatalf("approved overlap between %s and %s missing: %+v", a.ID, b.ID, sec)
		}
	})
	t.Run("malformed earlier pending request", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
		trigger := clearanceRequest(r.ID, "trigger.yaml")
		bad := clearanceRequest(r.ID, "../bad.yaml")
		f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{runID: r.ID, items: []*scopeamendment.Amendment{bad, trigger}}
		set, ev := f.s.clearanceEffectiveScope(t.Context(), r, trigger)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
	t.Run("failed read", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
		f.sa.failRun = r.ID
		set, ev := f.s.clearanceEffectiveScope(t.Context(), r, clearanceRequest(r.ID, "trigger.yaml"))
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
	t.Run("missing trigger", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
		trigger := clearanceRequest(r.ID, "same.yaml")
		other := *trigger
		other.ID = uuid.New()
		f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{runID: r.ID, items: []*scopeamendment.Amendment{&other}}
		set, ev := f.s.clearanceEffectiveScope(t.Context(), r, trigger)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
}

func TestWatchClearanceMalformedScope(t *testing.T) {
	for _, tc := range []struct {
		name, path, op string
	}{
		{"empty path", "", "modify"},
		{"blank path", "  ", "modify"},
		{"absolute path", "/outside", "create"},
		{"double dot", "pkg/a..b", "delete"},
		{"invalid operation", "other.go", "rename"},
		{"missing operation", "other.go", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
			trigger := clearanceRequest(r.ID, "disjoint.yaml")
			trigger.Paths = append(trigger.Paths, scopeamendment.PathEntry{Path: tc.path, Operation: tc.op})
			f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{Repository: f.sa, runID: r.ID, items: []*scopeamendment.Amendment{trigger}}
			set, ev := f.s.clearanceEffectiveScope(t.Context(), r, trigger)
			assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)

			p := overlapPlan("disjoint.yaml")
			p.Scope.Files = append(p.Scope.Files, plan.ScopeFile{Path: tc.path, Operation: plan.FileOperation(tc.op)})
			peer := f.seedPlannedRun(t, run.StateRunning, p)
			set, ev = f.resolve(t, peer)
			assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
		})
	}
	for _, tc := range []struct {
		name   string
		change func(trigger, row *scopeamendment.Amendment)
	}{
		{"wrong owner", func(_, a *scopeamendment.Amendment) { a.RunID = uuid.New() }},
		{"wrong trigger run", func(tr, _ *scopeamendment.Amendment) { tr.RunID = uuid.New() }},
		{"bad trigger stage", func(_, a *scopeamendment.Amendment) { a.StageID = uuid.New() }},
		{"empty trigger stage", func(tr, a *scopeamendment.Amendment) { tr.StageID, a.StageID = uuid.Nil, uuid.Nil }},
		{"empty trigger id", func(tr, a *scopeamendment.Amendment) { tr.ID, a.ID = uuid.Nil, uuid.Nil }},
		{"missing paths", func(_, a *scopeamendment.Amendment) { a.Paths = nil }},
		{"unknown status", func(_, a *scopeamendment.Amendment) { a.Status = "invalid" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
			trigger := clearanceRequest(r.ID, "disjoint.yaml")
			row := *trigger
			tc.change(trigger, &row)
			f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{runID: r.ID, items: []*scopeamendment.Amendment{&row}}
			set, ev := f.s.clearanceEffectiveScope(t.Context(), r, trigger)
			assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
		})
	}
	t.Run("nil row beside trigger", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
		trigger := clearanceRequest(r.ID, "trigger.yaml")
		f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{runID: r.ID, items: []*scopeamendment.Amendment{nil, trigger}}
		set, ev := f.s.clearanceEffectiveScope(t.Context(), r, trigger)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
	t.Run("approved child", func(t *testing.T) {
		f := newOverlapFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"base.yaml"}, []string{"slice.yaml"}))
		child := f.clearanceSliceChild(t, r, 0)
		bad := clearanceRequest(child.ID, "../bad.go")
		bad.Status = scopeamendment.StatusApproved
		f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{Repository: f.sa, runID: child.ID, items: []*scopeamendment.Amendment{bad}}
		set, ev := f.resolve(t, r)
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
	t.Run("approved peer", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		r := f.seedPlannedRun(t, run.StateRunning, overlapPlan("base.yaml"))
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("peer.yaml"))
		bad := clearanceRequest(peer.ID, "/bad.go")
		bad.Status = scopeamendment.StatusApproved
		f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{Repository: f.sa, runID: peer.ID, items: []*scopeamendment.Amendment{bad}}
		got := f.pairs(t, r)
		if !got.Unknown() || !hasEvidence(got.Evidence, watchClearanceEvidenceScopeUnresolved) {
			t.Fatalf("bad approved path produced %+v, want unknown", got)
		}
	})
	t.Run("invalid slice entry moved away", func(t *testing.T) {
		f := newOverlapFixture(t)
		p := clearanceScopePlan([]string{"base.yaml"}, []string{"keep.yaml", "moved.yaml"})
		p.Decomposition.SubPlans[0].Scope.Files[1].Operation = "invalid"
		parent := f.seedPlannedRun(t, run.StateRunning, p)
		f.seedClearanceApprovalBody(t, parent.ID, map[string]any{"move_scope_files_to_slice": map[string][]string{"1": {"moved.yaml"}}})
		set, ev := f.resolve(t, f.clearanceSliceChild(t, parent, 0))
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
	})
	stage := &run.Stage{RunID: uuid.New(), ID: uuid.New(), Type: run.StageTypePlan}
	created := &artifact.Artifact{StageID: stage.ID, Kind: artifact.KindPlan}
	t.Run("corrupt bytes", func(t *testing.T) {
		set, ev := clearanceSubmittedScope(stage.RunID, stage, created, []byte("{"))
		assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeReadFailed)
	})
	t.Run("absent sub-plan scope", func(t *testing.T) {
		body, _ := json.Marshal(clearanceScopePlan([]string{"base.yaml"}, nil))
		set, ev := clearanceSubmittedScope(stage.RunID, stage, created, body)
		assertClearanceScope(t, set, ev, "", "base.yaml")
	})
	t.Run("absent and present sub-plan scopes", func(t *testing.T) {
		p := clearanceScopePlan([]string{"base.yaml"}, nil, []string{"sub.yaml"})
		body, _ := json.Marshal(p)
		set, ev := clearanceSubmittedScope(stage.RunID, stage, created, body)
		assertClearanceScope(t, set, ev, "", "base.yaml", "sub.yaml")
	})
	t.Run("peer with absent sub-plan scope", func(t *testing.T) {
		f := newOverlapFixture(t)
		peer := f.seedPlannedRun(t, run.StateRunning, clearanceScopePlan([]string{"base.yaml"}, nil))
		set, ev := f.s.clearanceResolveScope(t.Context(), peer)
		assertClearanceScope(t, set, ev, "", "base.yaml")
	})
	duplicate := clearanceScopePlan([]string{"base.yaml"}, []string{"base.yaml"})
	duplicate.Decomposition.SubPlans[0].Scope.Files[0].Operation = "invalid"
	for name, p := range map[string]*plan.Plan{
		"blank beside valid":            overlapPlan("keep.yaml", ""),
		"empty sub-plan scope":          clearanceScopePlan([]string{"base.yaml"}, []string{}),
		"empty top with valid sub-plan": clearanceScopePlan(nil, []string{"sub.yaml"}),
		"duplicate with bad operation":  duplicate,
	} {
		t.Run(name, func(t *testing.T) {
			body, _ := json.Marshal(p)
			set, ev := clearanceSubmittedScope(stage.RunID, stage, created, body)
			assertClearanceScope(t, set, ev, watchClearanceEvidenceScopeUnresolved)
		})
	}
}
