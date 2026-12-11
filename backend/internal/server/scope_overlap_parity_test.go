package server

// #6192 slice 1: the watch clearance's strict scope resolver
// (clearanceResolveScope) against the scope the REAL implement prompt
// endpoint serves on the same server state, and the watch-status HTTP arms
// for the inherited-scope shapes. Contract (D77): the resolver may report a
// lifetime superset of served scope; it is never narrower, and where it cannot
// mirror implement it returns unknown evidence.

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

const scopeParityRepo = "acme/widgets"

// scopeParityWorld is ONE server state shared by every parity row: the real
// prompt endpoint and the resolver read the same run, stage, plan artifact,
// audit and amendment fakes.
type scopeParityWorld struct {
	s     *Server
	rr    *promptRunRepo
	art   *fakeArtifactRepo
	sar   *fakeScopeAmendmentRepo
	sf    *signingFake
	audit *feedbackAuditRepo
	privs map[uuid.UUID]ed25519.PrivateKey
}

func newScopeParityWorld(t *testing.T) *scopeParityWorld {
	t.Helper()
	w := &scopeParityWorld{
		rr:    newPromptRunRepo(),
		art:   newFakeArtifactRepo(),
		sar:   newFakeScopeAmendmentRepo(),
		sf:    newSigningFake(),
		audit: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{}},
		privs: map[uuid.UUID]ed25519.PrivateKey{},
	}
	w.rr.stagesByRunID = map[uuid.UUID][]*run.Stage{}
	w.s = New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            w.rr,
		SigningRepo:        w.sf,
		ArtifactRepo:       w.art,
		ScopeAmendmentRepo: w.sar,
		AuditRepo:          w.audit,
	})
	w.s.promptIssueGetterOverride = &stubIssueGetter{}
	return w
}

// addRun registers r (repository scopeParityRepo unless set) and issues its
// signing key.
func (w *scopeParityWorld) addRun(t *testing.T, r *run.Run) *run.Run {
	t.Helper()
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	if r.Repo == "" {
		r.Repo = scopeParityRepo
	}
	r.WorkflowID = "feature_change"
	w.rr.getRuns[r.ID] = r
	priv, _ := w.sf.issue(t, r.ID)
	w.privs[r.ID] = priv
	return r
}

// addStage appends a stage of typ to r.
func (w *scopeParityWorld) addStage(r *run.Run, typ run.StageType) *run.Stage {
	st := &run.Stage{ID: uuid.New(), RunID: r.ID, Type: typ, Sequence: len(w.rr.stagesByRunID[r.ID]) + 1}
	w.rr.stagesByRunID[r.ID] = append(w.rr.stagesByRunID[r.ID], st)
	w.rr.getStages[st.ID] = st
	return st
}

// planRun seeds a run carrying plan p on its own plan stage and, when
// approval is non-nil, an approve decision on that stage carrying approval's
// channels.
func (w *scopeParityWorld) planRun(t *testing.T, r *run.Run, p *plan.Plan, approval map[string]any) *run.Run {
	t.Helper()
	w.addRun(t, r)
	planStage := w.addStage(r, run.StageTypePlan)
	p.PlanVersion, p.Summary = "standard_v1", "parity plan"
	p.Verification = plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"}
	if p.Decomposition != nil {
		p.Decomposition.Rationale = "scope split"
		for i := range p.Decomposition.SubPlans {
			p.Decomposition.SubPlans[i].ScopeHint = "h"
		}
	}
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	sv := "standard_v1"
	if _, err := w.art.Create(context.Background(), artifact.CreateParams{
		StageID: planStage.ID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: body,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}
	if approval != nil {
		approval["decision"] = "approve"
		approval["stage_id"] = planStage.ID.String()
		payload, _ := json.Marshal(approval)
		rid := r.ID
		w.audit.byRunID[r.ID] = append(w.audit.byRunID[r.ID], &audit.Entry{ID: uuid.New(),
			Category: "approval_submitted", RunID: &rid, Payload: payload, Sequence: 1})
	}
	return r
}

// child seeds a plan-stage-less child of parent: a slice child when idx is
// non-nil (DecomposedFrom, ParentRunID and SliceIndex), else a ParentRunID-only
// recovery child.
func (w *scopeParityWorld) child(t *testing.T, parent *run.Run, idx *int, r *run.Run) *run.Run {
	t.Helper()
	if r == nil {
		r = &run.Run{}
	}
	pid := parent.ID
	r.ParentRunID = &pid
	if idx != nil {
		i := *idx
		r.DecomposedFrom, r.SliceIndex = &pid, &i
	}
	if r.AccountID == "" {
		r.AccountID = parent.AccountID
	}
	return w.addRun(t, r)
}

// amend seeds an APPROVED amendment filed by stage st, by construction.
func (w *scopeParityWorld) amend(r *run.Run, st *run.Stage, entries ...scopeamendment.PathEntry) {
	a := &scopeamendment.Amendment{ID: uuid.New(), RunID: r.ID, StageID: st.ID, Paths: entries,
		Reason: "parity", Status: scopeamendment.StatusApproved}
	w.sar.mu.Lock()
	defer w.sar.mu.Unlock()
	w.sar.rows[a.ID] = a
	w.sar.order = append(w.sar.order, a.ID)
}

// fixup routes a fix-up onto stage st (allow_create when non-nil).
func (w *scopeParityWorld) fixup(r *run.Run, st *run.Stage, allowCreate []string) {
	concerns := []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "coverage", Note: "tighten"}}
	e := makeFixupEntry(r.ID, st.ID, concerns)
	if allowCreate != nil {
		e = makeFixupEntryWithAllowCreate(r.ID, st.ID, concerns, allowCreate)
	}
	w.audit.byRunID[r.ID] = append(w.audit.byRunID[r.ID], e)
}

// mergeCandidate seeds a live merge-candidate verify trigger on stage st, so
// its serve is the verify-only pass (no fix-up block).
func (w *scopeParityWorld) mergeCandidate(r *run.Run, st *run.Stage) {
	payload, _ := json.Marshal(mergeCandidateVerifyTrigger{
		Branch: orchestrator.ConsolidatedBranch(r.ID), BaseRef: "main",
		ExpectedHeadSHA: strings.Repeat("a", 40), Cause: mergeCandidateCauseFanIn,
		VerifyCommand: "scripts/test verify", PriorState: string(run.StageStateAwaitingApproval),
	})
	rid, sid := r.ID, st.ID
	w.audit.byRunID[r.ID] = append(w.audit.byRunID[r.ID], &audit.Entry{ID: uuid.New(),
		Category: CategoryStageMergeCandidateVerifyTriggered, RunID: &rid, StageID: &sid, Payload: payload, Sequence: 3})
}

func scopeParityModify(paths ...string) []scopeamendment.PathEntry {
	out := make([]scopeamendment.PathEntry, 0, len(paths))
	for _, p := range paths {
		out = append(out, scopeamendment.PathEntry{Path: p, Operation: scopeamendment.OperationModify})
	}
	return out
}

func scopeParityIdx(i int) *int { return &i }

// scopeParityServed is one surface's serve of a stage.
type scopeParityServed struct {
	code  int
	body  string
	fixup bool
	paths []string
}

// serve fetches stage st's prompt through BOTH surfaces: the signed runner
// dispatch (every capability advertised) and the unsigned render preview.
func (w *scopeParityWorld) serve(t *testing.T, r *run.Run, st *run.Stage) map[string]scopeParityServed {
	t.Helper()
	raw := map[string]*httptest.ResponseRecorder{
		"dispatch": promptRequestWithCapabilities(t, w.s, st.ID, w.privs[r.ID], capableRunnerCapabilities),
		"render":   promptRenderRequest(t, w.s, st.ID),
	}
	out := map[string]scopeParityServed{}
	for surface, rec := range raw {
		sv := scopeParityServed{code: rec.Code, body: rec.Body.String()}
		if rec.Code == http.StatusOK {
			var resp promptResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("%s decode: %v", surface, err)
			}
			sv.fixup = resp.Fixup
			for _, f := range resp.ScopeFiles {
				sv.paths = append(sv.paths, f.Path)
			}
			sort.Strings(sv.paths)
		}
		out[surface] = sv
	}
	return out
}

func scopeParitySet(paths ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		out[p] = struct{}{}
	}
	return out
}

func scopeParitySorted(set map[string]struct{}) []string {
	out := slices.Collect(maps.Keys(set))
	sort.Strings(out)
	return out
}

// scopeParityRow is one served-vs-resolved row: the server state named in
// its comment, the stage served, and the resolver's explicit expectation.
type scopeParityRow struct {
	name string
	run  *run.Run
	st   *run.Stage
	// fixup is whether the serve must carry the fix-up block.
	fixup bool
	// served lists paths the real prompt MUST serve (the row's mechanism).
	served []string
	// notServed lists paths the real prompt must NOT serve on this dispatch
	// (a lifetime-superset path).
	notServed []string
	// wantCode is the serve status (0: 200).
	wantCode int
	// foreign: the run's parent is outside its tenant or repository; the
	// serve is not asserted (the resolver is unknown either way, and the
	// unsigned render refuses a foreign-account run).
	foreign bool
	// wantEmpty: the serve's scope_files is empty (served unbounded).
	wantEmpty bool
	// want is the resolver's exact set; wantEv its unknown evidence instead.
	want   []string
	wantEv string
}

// TestClearanceResolveScope_ImplementParity is #6192's done-means: for every
// row, the scope the REAL implement prompt endpoint serves (dispatch and
// render surfaces, dispatch and fix-up passes) is inside the set
// clearanceResolveScope resolves on the SAME server state, and the resolved
// set equals the row's explicit want (or is unknown for the empty-top-level,
// out-of-range-slice and foreign-parent rows). The resolver may report a
// lifetime superset of served scope; it is never narrower.
//
// SERVER STATE (repository acme/widgets):
//   - P fan-out parent, plan {top pkg/top/top.go; sub0 pkg/a/a.go, pkg/a/a.yaml,
//     pkg/m/m.go; sub1 pkg/b/b.go}; approval add [pkg/add/add.yaml], remove
//     [pkg/a/a.yaml], add_scope_files_to_slice {0: [pkg/g/grant.yaml]},
//     move_scope_files_to_slice {1: [pkg/m/m.go]}; implement stage with a
//     routed fix-up. Children C0, C1, C5 (slices 0, 1, 5). C0 s1 holds an
//     approved amendment [pkg/c0/amend.yaml]; C0 s2 a fix-up with allow_create
//     [pkg/c0/new.go].
//   - F flat, plan {pkg/f/f.go, pkg/f/f.yaml}, approval add [pkg/f/extra.yaml];
//     s1 plain, s2 a fix-up with allow_create [pkg/f/created.go].
//   - G flat, plan {pkg/r/keep.yaml, pkg/r/r.yaml}, approval remove
//     [pkg/r/r.yaml]; s1 holds an approved amendment [pkg/r/r.yaml] and a fix-up.
//   - GD flat, plan {pkg/gd/keep.yaml, pkg/gd/r.go}, approval remove
//     [pkg/gd/r.go]; s1 holds an approved amendment {pkg/gd/r.go, delete} and a
//     fix-up (condition 1).
//   - Y flat, plan {pkg/y/keep.yaml}; s1 approved amendment {pkg/y/y.go,
//     delete}, s2 approved amendment {pkg/y/y.go, modify} (condition 1).
//   - PX fan-out parent, plan {top pkg/px/top.yaml; sub0 delete pkg/x/x.go},
//     approval add [pkg/x/x.go], child CX0; implement stage with a fix-up
//     (condition 1).
//   - RP plan {top pkg/rp/top.yaml; sub0 pkg/rp/sub.yaml}; R its
//     plan-stage-less ParentRunID recovery child (condition 3).
//   - Q fan-out parent, plan {top pkg/q/q.yaml; sub0 pkg/w/a.yaml; sub1
//     pkg/w/z.yaml}, approval remove [pkg/w/a.yaml]; child W0 (slice 0) s1
//     plain, s2 an approved amendment [pkg/w/b.yaml].
//   - PW fan-out parent, plan {top pkg/pw/a.yaml; sub0 pkg/pw/b.yaml}, approval
//     remove [pkg/pw/a.yaml], child CW0; s1 dispatch, s2 merge-candidate verify
//     (condition 2: the non-slice passes that skip decomposedParentFixupScope).
//   - E plan with an EMPTY top-level scope and sub0 [pkg/e/e.go].
//   - X0 slice child of XP in ANOTHER repository; XA0 slice child (account A)
//     of XAP in another account (B).
func TestClearanceResolveScope_ImplementParity(t *testing.T) {
	w := newScopeParityWorld(t)

	p := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/top/top.go"},
		[]string{"pkg/a/a.go", "pkg/a/a.yaml", "pkg/m/m.go"}, []string{"pkg/b/b.go"}),
		map[string]any{
			"add_scope_files":           []string{"pkg/add/add.yaml"},
			"remove_scope_files":        []string{"pkg/a/a.yaml"},
			"add_scope_files_to_slice":  map[string][]string{"0": {"pkg/g/grant.yaml"}},
			"move_scope_files_to_slice": map[string][]string{"1": {"pkg/m/m.go"}},
		})
	pImpl := w.addStage(p, run.StageTypeImplement)
	w.fixup(p, pImpl, nil)
	c0 := w.child(t, p, scopeParityIdx(0), nil)
	c0s1 := w.addStage(c0, run.StageTypeImplement)
	w.amend(c0, c0s1, scopeParityModify("pkg/c0/amend.yaml")...)
	c0s2 := w.addStage(c0, run.StageTypeImplement)
	w.fixup(c0, c0s2, []string{"pkg/c0/new.go"})
	c1 := w.child(t, p, scopeParityIdx(1), nil)
	c1s1 := w.addStage(c1, run.StageTypeImplement)
	c5 := w.child(t, p, scopeParityIdx(5), nil)
	c5s1 := w.addStage(c5, run.StageTypeImplement)

	f := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/f/f.go", "pkg/f/f.yaml"}),
		map[string]any{"add_scope_files": []string{"pkg/f/extra.yaml"}})
	fs1 := w.addStage(f, run.StageTypeImplement)
	fs2 := w.addStage(f, run.StageTypeImplement)
	w.fixup(f, fs2, []string{"pkg/f/created.go"})

	g := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/r/keep.yaml", "pkg/r/r.yaml"}),
		map[string]any{"remove_scope_files": []string{"pkg/r/r.yaml"}})
	gs1 := w.addStage(g, run.StageTypeImplement)
	w.amend(g, gs1, scopeParityModify("pkg/r/r.yaml")...)
	w.fixup(g, gs1, nil)

	gd := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/gd/keep.yaml", "pkg/gd/r.go"}),
		map[string]any{"remove_scope_files": []string{"pkg/gd/r.go"}})
	gds1 := w.addStage(gd, run.StageTypeImplement)
	w.amend(gd, gds1, scopeamendment.PathEntry{Path: "pkg/gd/r.go", Operation: "delete"})
	w.fixup(gd, gds1, nil)

	y := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/y/keep.yaml"}), nil)
	ys1 := w.addStage(y, run.StageTypeImplement)
	w.amend(y, ys1, scopeamendment.PathEntry{Path: "pkg/y/y.go", Operation: "delete"})
	ys2 := w.addStage(y, run.StageTypeImplement)
	w.amend(y, ys2, scopeParityModify("pkg/y/y.go")...)

	px := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/px/top.yaml"}, []string{"delete:pkg/x/x.go"}),
		map[string]any{"add_scope_files": []string{"pkg/x/x.go"}})
	pxImpl := w.addStage(px, run.StageTypeImplement)
	w.fixup(px, pxImpl, nil)
	w.addStage(w.child(t, px, scopeParityIdx(0), nil), run.StageTypeImplement)

	rp := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/rp/top.yaml"}, []string{"pkg/rp/sub.yaml"}), nil)
	r := w.child(t, rp, nil, nil)
	rs1 := w.addStage(r, run.StageTypeImplement)

	q := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/q/q.yaml"}, []string{"pkg/w/a.yaml"}, []string{"pkg/w/z.yaml"}),
		map[string]any{"remove_scope_files": []string{"pkg/w/a.yaml"}})
	w0 := w.child(t, q, scopeParityIdx(0), nil)
	w0s1 := w.addStage(w0, run.StageTypeImplement)
	w0s2 := w.addStage(w0, run.StageTypeImplement)
	w.amend(w0, w0s2, scopeParityModify("pkg/w/b.yaml")...)

	pw := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/pw/a.yaml"}, []string{"pkg/pw/b.yaml"}),
		map[string]any{"remove_scope_files": []string{"pkg/pw/a.yaml"}})
	pws1 := w.addStage(pw, run.StageTypeImplement)
	pws2 := w.addStage(pw, run.StageTypeImplement)
	w.mergeCandidate(pw, pws2)
	w.addStage(w.child(t, pw, scopeParityIdx(0), nil), run.StageTypeImplement)

	e := w.planRun(t, &run.Run{}, clearanceScopePlan(nil, []string{"pkg/e/e.go"}), nil)
	es1 := w.addStage(e, run.StageTypeImplement)

	xp := w.planRun(t, &run.Run{Repo: "other/repo"}, clearanceScopePlan([]string{"pkg/xp/top.yaml"}, []string{"pkg/xp/a.yaml"}), nil)
	x0 := w.child(t, xp, scopeParityIdx(0), &run.Run{Repo: scopeParityRepo})
	x0s1 := w.addStage(x0, run.StageTypeImplement)
	xap := w.planRun(t, &run.Run{AccountID: wstAcctB}, clearanceScopePlan([]string{"pkg/xa/top.yaml"}, []string{"pkg/xa/a.yaml"}), nil)
	xa0 := w.child(t, xap, scopeParityIdx(0), &run.Run{AccountID: wstAcctA})
	xa0s1 := w.addStage(xa0, run.StageTypeImplement)

	rows := []scopeParityRow{
		{name: "F s1 dispatch", run: f, st: fs1,
			served:    []string{"pkg/f/f.go", "pkg/f/extra.yaml"},
			notServed: []string{"pkg/f/created.go"},
			want:      []string{"pkg/f/created.go", "pkg/f/created_test.go", "pkg/f/extra.yaml", "pkg/f/f.go", "pkg/f/f.yaml", "pkg/f/f_test.go"}},
		{name: "F s2 fix-up with allow_create", run: f, st: fs2, fixup: true,
			served: []string{"pkg/f/created.go"},
			want:   []string{"pkg/f/created.go", "pkg/f/created_test.go", "pkg/f/extra.yaml", "pkg/f/f.go", "pkg/f/f.yaml", "pkg/f/f_test.go"}},
		{name: "G fix-up removed-then-amended", run: g, st: gs1, fixup: true,
			served: []string{"pkg/r/r.yaml"},
			want:   []string{"pkg/r/keep.yaml", "pkg/r/r.yaml"}},
		{name: "GD fix-up delete amendment on a gate-removed r.go", run: gd, st: gds1, fixup: true,
			served: []string{"pkg/gd/r.go", "pkg/gd/r_test.go"},
			want:   []string{"pkg/gd/keep.yaml", "pkg/gd/r.go", "pkg/gd/r_test.go"}},
		{name: "Y s1 delete amendment", run: y, st: ys1,
			served: []string{"pkg/y/y.go"},
			want:   []string{"pkg/y/keep.yaml", "pkg/y/y.go", "pkg/y/y_test.go"}},
		{name: "Y s2 modify amendment", run: y, st: ys2,
			served: []string{"pkg/y/y.go"},
			want:   []string{"pkg/y/keep.yaml", "pkg/y/y.go", "pkg/y/y_test.go"}},
		{name: "PX fix-up sub-plan delete plus flat add", run: px, st: pxImpl, fixup: true,
			served: []string{"pkg/x/x.go"},
			want:   []string{"pkg/px/top.yaml", "pkg/x/x.go", "pkg/x/x_test.go"}},
		{name: "R recovery-child dispatch, sub-plan-only path", run: r, st: rs1,
			served: []string{"pkg/rp/sub.yaml"},
			want:   []string{"pkg/rp/sub.yaml", "pkg/rp/top.yaml"}},
		{name: "C0 s1 dispatch", run: c0, st: c0s1,
			served:    []string{"pkg/a/a.go", "pkg/a/a_test.go", "pkg/c0/amend.yaml", "pkg/g/grant.yaml"},
			notServed: []string{"pkg/a/a.yaml", "pkg/m/m.go"},
			want: []string{"pkg/a/a.go", "pkg/a/a_test.go", "pkg/add/add.yaml", "pkg/c0/amend.yaml", "pkg/c0/new.go",
				"pkg/c0/new_test.go", "pkg/g/grant.yaml"}},
		{name: "C0 s2 fix-up with allow_create", run: c0, st: c0s2, fixup: true,
			served: []string{"pkg/c0/new.go"},
			want: []string{"pkg/a/a.go", "pkg/a/a_test.go", "pkg/add/add.yaml", "pkg/c0/amend.yaml", "pkg/c0/new.go",
				"pkg/c0/new_test.go", "pkg/g/grant.yaml"}},
		{name: "C1 dispatch gained move", run: c1, st: c1s1,
			served: []string{"pkg/b/b.go", "pkg/m/m.go"},
			want:   []string{"pkg/add/add.yaml", "pkg/b/b.go", "pkg/b/b_test.go", "pkg/m/m.go", "pkg/m/m_test.go"}},
		{name: "P fix-up with a child amendment", run: p, st: pImpl, fixup: true,
			served: []string{"pkg/c0/amend.yaml", "pkg/g/grant.yaml"},
			want: []string{"pkg/a/a.go", "pkg/a/a_test.go", "pkg/add/add.yaml", "pkg/b/b.go", "pkg/b/b_test.go",
				"pkg/c0/amend.yaml", "pkg/g/grant.yaml", "pkg/m/m.go", "pkg/m/m_test.go", "pkg/top/top.go", "pkg/top/top_test.go"}},
		{name: "W0 s1 would-empty keeps a.yaml", run: w0, st: w0s1,
			served: []string{"pkg/w/a.yaml"},
			want:   []string{"pkg/w/a.yaml", "pkg/w/b.yaml"}},
		{name: "W0 s2 amended", run: w0, st: w0s2,
			served: []string{"pkg/w/b.yaml"},
			want:   []string{"pkg/w/a.yaml", "pkg/w/b.yaml"}},
		{name: "PW s1 dispatch, top-level emptied by removal", run: pw, st: pws1,
			served: []string{"pkg/pw/a.yaml"},
			want:   []string{"pkg/pw/a.yaml", "pkg/pw/b.yaml"}},
		{name: "PW s2 merge-candidate verify", run: pw, st: pws2,
			served: []string{"pkg/pw/a.yaml"},
			want:   []string{"pkg/pw/a.yaml", "pkg/pw/b.yaml"}},
		{name: "E dispatch, empty top-level scope", run: e, st: es1, wantEmpty: true,
			wantEv: watchClearanceEvidenceScopeUnresolved},
		{name: "C5 out-of-range slice", run: c5, st: c5s1, wantCode: http.StatusConflict,
			wantEv: watchClearanceEvidenceScopeUnresolved},
		{name: "X0 parent in another repository", run: x0, st: x0s1, foreign: true,
			wantEv: watchClearanceEvidenceScopeUnresolved},
		{name: "XA0 parent in another account", run: xa0, st: xa0s1, foreign: true,
			wantEv: watchClearanceEvidenceScopeUnresolved},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			resolved, ev := w.s.clearanceResolveScope(context.Background(), row.run)
			served := w.serve(t, row.run, row.st)
			wantCode := row.wantCode
			if wantCode == 0 {
				wantCode = http.StatusOK
			}
			for surface, sv := range served {
				if row.foreign {
					continue
				}
				if sv.code != wantCode {
					t.Fatalf("%s: status %d, want %d: %s", surface, sv.code, wantCode, sv.body)
				}
				if wantCode != http.StatusOK {
					if !strings.Contains(sv.body, "decomposed_scope_unresolved") {
						t.Errorf("%s: body %s, want decomposed_scope_unresolved", surface, sv.body)
					}
					continue
				}
				if sv.fixup != row.fixup {
					t.Errorf("%s: fixup = %v, want %v", surface, sv.fixup, row.fixup)
				}
				if row.wantEmpty && len(sv.paths) != 0 {
					t.Errorf("%s: served %v, want empty (unbounded)", surface, sv.paths)
				}
				for _, path := range row.served {
					if !slices.Contains(sv.paths, path) {
						t.Errorf("%s: real prompt does not serve %s (fixture invalid): %v", surface, path, sv.paths)
					}
				}
				for _, path := range row.notServed {
					if slices.Contains(sv.paths, path) {
						t.Errorf("%s: real prompt serves %s on this dispatch (superset row invalid): %v", surface, path, sv.paths)
					}
				}
				if ev != "" {
					continue
				}
				for _, path := range sv.paths {
					if _, ok := resolved[path]; !ok {
						t.Errorf("%s: served %s is MISSING from the resolved set (narrower than implement): served %v resolved %v",
							surface, path, sv.paths, scopeParitySorted(resolved))
					}
				}
			}
			if ev != row.wantEv {
				t.Fatalf("resolver evidence %q, want %q (resolved %v)", ev, row.wantEv, scopeParitySorted(resolved))
			}
			if row.wantEv != "" {
				if resolved != nil {
					t.Errorf("unknown evidence with a non-nil set %v", scopeParitySorted(resolved))
				}
				return
			}
			got := scopeParitySorted(resolved)
			want := append([]string(nil), row.want...)
			sort.Strings(want)
			if !slices.Equal(got, want) {
				var missing, extra []string
				for _, p := range want {
					if _, ok := resolved[p]; !ok {
						missing = append(missing, p)
					}
				}
				for _, p := range got {
					if !slices.Contains(want, p) {
						extra = append(extra, p)
					}
				}
				t.Errorf("resolved %v, want %v (missing %v, unexpected %v)", got, want, missing, extra)
			}
		})
	}
}

// scopeParityApprove records an approve decision on r carrying body's
// channels, attributed to its plan stage.
func scopeParityApprove(f *wstFixture, r *run.Run, planStage *run.Stage, body map[string]any) {
	f.t.Helper()
	body["decision"], body["stage_id"] = "approve", planStage.ID.String()
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	if f.aud.rows == nil {
		f.aud.rows = map[uuid.UUID]map[string][]*audit.Entry{}
	}
	if f.aud.rows[r.ID] == nil {
		f.aud.rows[r.ID] = map[string][]*audit.Entry{}
	}
	f.aud.rows[r.ID]["approval_submitted"] = append(f.aud.rows[r.ID]["approval_submitted"],
		&audit.Entry{ID: uuid.New(), Category: "approval_submitted", Timestamp: wsNow, Payload: raw})
}

// TestWatchStatus_OverlapInheritedScope crosses resolver -> confined reader ->
// GET /v0/repos/{owner}/{name}/watch-status. Fan-out parent H (campaign A item)
// plans top [pkg/h/top.yaml], sub0 [pkg/h/h0.yaml, pkg/h/s.go], sub1
// [pkg/h/h1.yaml, pkg/h/shared.yaml]; its approval grants
// add_scope_files_to_slice {0: [pkg/g/grant.yaml]} and removes
// [pkg/h/shared.yaml, pkg/h/s.go]. Live children K0, K1, K5 (slices 0, 1, 5)
// inherit campaign A through H. Peer Z (campaign B) plans [pkg/g/grant.yaml,
// pkg/h/shared.yaml]; peer Z2 (campaign C) plans [pkg/h/s_test.go].
//
//   - slice grant: K0 pairs with Z on [pkg/g/grant.yaml], a path only the
//     parent's slice grant serves (H pairs on it too: a fan-out parent folds
//     every slice's grant).
//   - coupled sibling (condition 5): K0 pairs with Z2 on [pkg/h/s_test.go]
//     alone, a sibling of the removed s.go that only the slice's pre-removal
//     sibling fold serves.
//   - parent removal (condition 5): K1 is scanned and RESOLVED and in no
//     pair; its only path shared with Z is removed on the PARENT's approval.
//   - out-of-range slice (condition 5): K5 is unknown scope_unresolved.
//   - foreign parent (D75 item 5): Y0 and Y1 are slice children of a parent in
//     another repository; Y0 has no campaign item of its own (the key read
//     runs first: lineage_unresolved), Y1 has one (scope_unresolved). Neither
//     is in a pair.
func TestWatchStatus_OverlapInheritedScope(t *testing.T) {
	f := newWatchStatusFixture(t)
	h := watchClearanceStatusOverlapTFanOut(f, "", run.StateRunning, 20, []string{"pkg/h/top.yaml"},
		[]string{"pkg/h/h0.yaml", "pkg/h/s.go"}, []string{"pkg/h/h1.yaml", "pkg/h/shared.yaml"})
	scopeParityApprove(f, h, f.runs.stagesByRun[h.ID][0], map[string]any{
		"add_scope_files_to_slice": map[string][]string{"0": {"pkg/g/grant.yaml"}},
		"remove_scope_files":       []string{"pkg/h/shared.yaml", "pkg/h/s.go"},
	})
	f.wstLinkRun(f.campaign("", campaign.StateRunning), h)
	k0 := watchClearanceStatusOverlapTSliceChild(f, h, "", run.StateRunning, 19, 0)
	k1 := watchClearanceStatusOverlapTSliceChild(f, h, "", run.StateRunning, 18, 1)
	k5 := watchClearanceStatusOverlapTSliceChild(f, h, "", run.StateRunning, 17, 5)
	z, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(16), "pkg/g/grant.yaml", "pkg/h/shared.yaml")
	f.wstLinkRun(f.campaign("", campaign.StateRunning), z)
	z2, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(15), "pkg/h/s_test.go")
	f.wstLinkRun(f.campaign("", campaign.StateRunning), z2)

	yp := seedRun(f.runs.fakeRepo, "other/repo", "feature_change", run.StateRunning, watchClearanceStatusOverlapTAt(14))
	body, err := json.Marshal(clearanceScopePlan([]string{"pkg/y/top.yaml"}, []string{"pkg/g/grant.yaml"}, []string{"pkg/h/shared.yaml"}))
	if err != nil {
		t.Fatal(err)
	}
	watchClearanceStatusOverlapTSeedRaw(f, yp, string(body))
	f.wstLinkRun(watchClearanceStatusOverlapTCampaign(f, "other/repo", "", campaign.StateRunning), yp)
	y0 := watchClearanceStatusOverlapTSliceChild(f, yp, "", run.StateRunning, 13, 0)
	y1 := watchClearanceStatusOverlapTSliceChild(f, yp, "", run.StateRunning, 12, 1)
	f.wstLinkRun(f.campaign("", campaign.StateRunning), y1)

	sec, _ := watchClearanceStatusOverlapTRead(f)
	type pairPaths struct {
		pair  wstS0Pair
		paths []string
	}
	var got []pairPaths
	for _, p := range sec.Pairs {
		got = append(got, pairPaths{wstS0Pair{p.RunA, p.RunB, p.Class}, p.Paths})
	}
	want := []pairPaths{
		{wstS0PairOf(k0, z, watchClearanceStatusClassCode), []string{watchEnvelope("pkg/g/grant.yaml")}},
		{wstS0PairOf(k0, z2, watchClearanceStatusClassCode), []string{watchEnvelope("pkg/h/s_test.go")}},
		{wstS0PairOf(h, z, watchClearanceStatusClassCode), []string{watchEnvelope("pkg/g/grant.yaml")}},
	}
	for _, wp := range want {
		found := false
		for _, gp := range got {
			if gp.pair == wp.pair {
				found = true
				if !slices.Equal(gp.paths, wp.paths) {
					t.Errorf("pair %+v paths %q, want %q", wp.pair, gp.paths, wp.paths)
				}
			}
		}
		if !found {
			t.Errorf("pair %+v (paths %q) missing from pairs %+v; unknown %+v", wp.pair, wp.paths, got, sec.Unknown)
		}
	}
	if len(got) != len(want) {
		t.Errorf("pairs = %+v, want exactly %d", got, len(want))
	}

	for _, r := range []*run.Run{h, k0, k1, z, z2} {
		if ev, n := watchClearanceStatusOverlapTEvidence(sec, r.ID); n != 0 {
			t.Errorf("run %s is unknown %q, want scanned and resolved", r.ID, ev)
		}
	}
	if watchClearanceStatusOverlapTInPair(sec, k1.ID) {
		t.Errorf("K1 %s is in a pair; the parent's removal of pkg/h/shared.yaml must clear it: %+v", k1.ID, sec.Pairs)
	}
	for _, tc := range []struct {
		name string
		r    *run.Run
		ev   string
	}{
		{"K5 out-of-range slice", k5, watchClearanceEvidenceScopeUnresolved},
		{"Y0 foreign-repository parent, no own item", y0, watchClearanceEvidenceLineageUnresolved},
		{"Y1 foreign-repository parent, own item", y1, watchClearanceEvidenceScopeUnresolved},
	} {
		if ev, n := watchClearanceStatusOverlapTEvidence(sec, tc.r.ID); n != 1 || ev != tc.ev {
			t.Errorf("%s: evidence %q (%d entries), want %q", tc.name, ev, n, tc.ev)
		}
		if watchClearanceStatusOverlapTInPair(sec, tc.r.ID) {
			t.Errorf("%s: in a pair", tc.name)
		}
	}
	if sec.ScannedRuns < 8 {
		t.Errorf("scanned_runs = %d, want every live run scanned (>= 8)", sec.ScannedRuns)
	}
}

// scopeParityFlakyAudit fails every approval_submitted read of run failRun
// while armed, so a test can fail the removal read at dispatch time only.
type scopeParityFlakyAudit struct {
	*feedbackAuditRepo
	failRun uuid.UUID
	armed   bool
}

func (f *scopeParityFlakyAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if f.armed && runID == f.failRun && category == "approval_submitted" {
		return nil, errScopeParityAuditDown
	}
	return f.feedbackAuditRepo.ListForRunByCategory(ctx, runID, category)
}

var errScopeParityAuditDown = errors.New("audit store unavailable")

// TestClearanceResolveScope_DispatchRemovalReadFailsClosed is #6192 H1
// (concern 1bf00fd3, D75): the remove_scope_files read failing ONLY at
// dispatch time. Each row's plan serves keep.yaml and shared.yaml, and the
// approval removes shared.yaml; the failing read is the run's own (flat F),
// the DecomposedFrom parent's (slice child K0) or the ParentRunID parent's
// (recovery child R).
//
//	(a) While the read fails, both prompt surfaces answer 503
//	    scope_removal_unreadable (retryable) and serve no scope set, so the
//	    runner never holds shared.yaml unsubtracted.
//	(b) Once the transient error clears, the retry serves the subtracted scope
//	    (shared.yaml absent), and that serve is inside the set the clearance
//	    resolves on the same state, which also drops shared.yaml.
//
// Fail-open counterfactual: with loadApprovalRemoveScopeFiles returning nil on
// a list error, (a) serves shared.yaml (200) and goes RED naming it.
func TestClearanceResolveScope_DispatchRemovalReadFailsClosed(t *testing.T) {
	type row struct {
		name      string
		build     func(w *scopeParityWorld) (failRun, served *run.Run)
		keep, rem string
	}
	rows := []row{
		{name: "flat run, own read", keep: "pkg/fk/keep.yaml", rem: "pkg/fk/shared.yaml",
			build: func(w *scopeParityWorld) (*run.Run, *run.Run) {
				r := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/fk/keep.yaml", "pkg/fk/shared.yaml"}),
					map[string]any{"remove_scope_files": []string{"pkg/fk/shared.yaml"}})
				return r, r
			}},
		{name: "slice child, DecomposedFrom parent read", keep: "pkg/k/keep.yaml", rem: "pkg/k/shared.yaml",
			build: func(w *scopeParityWorld) (*run.Run, *run.Run) {
				p := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/k/top.yaml"},
					[]string{"pkg/k/keep.yaml", "pkg/k/shared.yaml"}),
					map[string]any{"remove_scope_files": []string{"pkg/k/shared.yaml"}})
				return p, w.child(t, p, scopeParityIdx(0), nil)
			}},
		{name: "recovery child, ParentRunID parent read", keep: "pkg/rk/keep.yaml", rem: "pkg/rk/shared.yaml",
			build: func(w *scopeParityWorld) (*run.Run, *run.Run) {
				p := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/rk/keep.yaml", "pkg/rk/shared.yaml"}),
					map[string]any{"remove_scope_files": []string{"pkg/rk/shared.yaml"}})
				return p, w.child(t, p, nil, nil)
			}},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			w := newScopeParityWorld(t)
			flaky := &scopeParityFlakyAudit{feedbackAuditRepo: w.audit}
			w.s.cfg.AuditRepo = flaky
			failRun, r := tc.build(w)
			st := w.addStage(r, run.StageTypeImplement)
			flaky.failRun = failRun.ID

			// (a) the removal read fails at dispatch time only.
			flaky.armed = true
			for surface, sv := range w.serve(t, r, st) {
				if slices.Contains(sv.paths, tc.rem) {
					t.Errorf("(a) %s: served removed path %s unsubtracted on a failed removal read (status %d): %v",
						surface, tc.rem, sv.code, sv.paths)
				}
				if sv.code != http.StatusServiceUnavailable {
					t.Errorf("(a) %s: status %d, want 503: %s", surface, sv.code, sv.body)
					continue
				}
				var env struct {
					Error struct {
						Code    string         `json:"code"`
						Details map[string]any `json:"details"`
					} `json:"error"`
					ScopeFiles json.RawMessage `json:"scope_files"`
				}
				if err := json.Unmarshal([]byte(sv.body), &env); err != nil {
					t.Fatalf("(a) %s: decode: %v: %s", surface, err, sv.body)
				}
				if env.Error.Code != "scope_removal_unreadable" {
					t.Errorf("(a) %s: code %q, want scope_removal_unreadable: %s", surface, env.Error.Code, sv.body)
				}
				if env.Error.Details["retryable"] != true {
					t.Errorf("(a) %s: details.retryable = %v, want true: %s", surface, env.Error.Details["retryable"], sv.body)
				}
				if env.ScopeFiles != nil {
					t.Errorf("(a) %s: refusal carries scope_files %s, want none", surface, env.ScopeFiles)
				}
				if strings.Contains(sv.body, tc.keep) || strings.Contains(sv.body, errScopeParityAuditDown.Error()) {
					t.Errorf("(a) %s: refusal leaks scope or the read cause: %s", surface, sv.body)
				}
			}

			// (b) the transient error clears: the retry serves the subtracted
			// scope, inside the clearance's resolved set.
			flaky.armed = false
			resolved, ev := w.s.clearanceResolveScope(context.Background(), r)
			if ev != "" {
				t.Fatalf("(b) resolver evidence %q, want a resolved set", ev)
			}
			if _, ok := resolved[tc.rem]; ok {
				t.Errorf("(b) resolved %v keeps the removed %s", scopeParitySorted(resolved), tc.rem)
			}
			for surface, sv := range w.serve(t, r, st) {
				if sv.code != http.StatusOK {
					t.Fatalf("(b) %s: retry status %d, want 200: %s", surface, sv.code, sv.body)
				}
				if !slices.Contains(sv.paths, tc.keep) || slices.Contains(sv.paths, tc.rem) {
					t.Errorf("(b) %s: retry served %v, want %s and not the removed %s", surface, sv.paths, tc.keep, tc.rem)
				}
				for _, path := range sv.paths {
					if _, ok := resolved[path]; !ok {
						t.Errorf("(b) %s: served %s is MISSING from the resolved set %v", surface, path, scopeParitySorted(resolved))
					}
				}
			}
		})
	}
}

// scopeParityWork installs the clearanceWorkObserved seam for the test and
// returns its tally. The caller must not be parallel: no other composition
// runs while a sequential test does.
func scopeParityWork(t *testing.T) map[string]int {
	t.Helper()
	tally := map[string]int{}
	clearanceWorkObserved = func(kind string, n int) { tally[kind] += n }
	t.Cleanup(func() { clearanceWorkObserved = nil })
	return tally
}

// TestClearanceResolveScope_BoundedCompositionWork is #6192 H2 (concern
// ef739d3d): composition work on a wide plan is linear in the declared
// entries, counted through the clearanceWorkObserved seam (entries indexed
// plus entries folded), never by wall clock. Fan-out parent P declares
// top-level [pkg/top/top.go] and N sub_plans of M distinct .go paths each, and
// its approval grants every slice one path (add_scope_files_to_slice), so both
// the full-plan fold and the per-slice grant loop scale with N.
//
//   - P's composition costs at most 6 work units per declared entry (a
//     per-sub_plan or per-slice-key copy of the union costs ~N times that).
//   - P runs the full-plan fold exactly once (the seam is live); its slice
//     child C0 runs it zero times (its base is its slice alone).
//   - Operation precedence and first-seen order are those of folding each
//     sub_plan into the previous result: a top-level delete upgraded by a
//     sub_plan modify, a sub_plan delete upgraded by a later create.
func TestClearanceResolveScope_BoundedCompositionWork(t *testing.T) {
	const n, m = 200, 5
	subs := make([][]string, n)
	grants := map[string][]string{}
	for i := range subs {
		for j := 0; j < m; j++ {
			subs[i] = append(subs[i], fmt.Sprintf("pkg/s%d/f%d.go", i, j))
		}
		grants[strconv.Itoa(i)] = []string{fmt.Sprintf("pkg/g/g%d.yaml", i)}
	}
	w := newScopeParityWorld(t)
	p := w.planRun(t, &run.Run{}, clearanceScopePlan([]string{"pkg/top/top.go"}, subs...),
		map[string]any{"add_scope_files_to_slice": grants})
	c0 := w.child(t, p, scopeParityIdx(0), nil)
	declared := 1 + n*m + n

	tally := scopeParityWork(t)
	resolved, ev := w.s.clearanceResolveScope(context.Background(), p)
	if ev != "" {
		t.Fatalf("P evidence %q, want a resolved set", ev)
	}
	// Every declared path, grant and .go sibling: the work is not vacuous.
	if want := declared + 1 + n*m; len(resolved) != want {
		t.Fatalf("P resolved %d paths, want %d", len(resolved), want)
	}
	if work := tally[clearanceWorkIndex] + tally[clearanceWorkFold]; work > 6*declared {
		t.Errorf("P composition work = %d (index %d, fold %d) for %d declared entries, want <= %d (linear): a fold chain copies the union per sub_plan or slice key",
			work, tally[clearanceWorkIndex], tally[clearanceWorkFold], declared, 6*declared)
	}
	if tally[clearanceWorkPlan] != 1 {
		t.Errorf("P full-plan folds = %d, want 1", tally[clearanceWorkPlan])
	}

	clear(tally)
	childSet, ev := w.s.clearanceResolveScope(context.Background(), c0)
	if ev != "" {
		t.Fatalf("C0 evidence %q, want a resolved set", ev)
	}
	if _, ok := childSet["pkg/s0/f0_test.go"]; !ok {
		t.Errorf("C0 resolved %v, want its slice and siblings", scopeParitySorted(childSet))
	}
	if tally[clearanceWorkPlan] != 0 {
		t.Errorf("C0 (slice child) full-plan folds = %d, want 0: its result is discarded", tally[clearanceWorkPlan])
	}
	if work := tally[clearanceWorkIndex] + tally[clearanceWorkFold]; work > 8*(m+1) {
		t.Errorf("C0 composition work = %d, want <= %d (its slice and grant only, independent of N)", work, 8*(m+1))
	}

	prec := &plan.Plan{
		Scope: plan.Scope{Files: []plan.ScopeFile{{Path: "a.go", Operation: "delete"}}},
		Decomposition: &plan.Decomposition{SubPlans: []plan.SubPlanSummary{
			{Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "b.go", Operation: "delete"}, {Path: "a.go", Operation: "modify"}}}},
			{Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "b.go", Operation: "create"}, {Path: "c.go", Operation: "modify"}}}},
		}},
	}
	want := []scopeFile{{Path: "a.go", Operation: "modify"}, {Path: "b.go", Operation: "create"}, {Path: "c.go", Operation: "modify"}}
	if got := clearancePlanFiles(prec); !slices.Equal(got, want) {
		t.Errorf("clearancePlanFiles = %v, want %v (first-seen order; a create or modify wins over delete)", got, want)
	}
}
