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
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/modeloracle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
)

// fakeApprovalRepo is the in-memory approval.Repository for handler
// tests. It enforces the same idempotency contract as the postgres
// adapter: a re-submission for the same (stage_id, approver_subject)
// returns the existing row with Inserted=false.
type fakeApprovalRepo struct {
	mu        sync.Mutex
	all       []*approval.Approval
	submitErr error
}

func newFakeApprovalRepo() *fakeApprovalRepo {
	return &fakeApprovalRepo{}
}

func (f *fakeApprovalRepo) Submit(_ context.Context, p approval.SubmitParams) (*approval.SubmitResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	for _, a := range f.all {
		if a.StageID == p.StageID && a.ApproverSubject == p.ApproverSubject {
			return &approval.SubmitResult{Approval: a, Inserted: false}, nil
		}
	}
	a := &approval.Approval{
		ID:              uuid.New(),
		StageID:         p.StageID,
		ApproverSubject: p.ApproverSubject,
		Decision:        p.Decision,
		Comment:         p.Comment,
		Surface:         p.Surface,
		SubmittedAt:     time.Now().UTC(),
	}
	if p.Observed != nil {
		a.PlanArtifactID = p.Observed.PlanArtifactID
	}
	f.all = append(f.all, a)
	return &approval.SubmitResult{Approval: a, Inserted: true}, nil
}

func (f *fakeApprovalRepo) ListForStage(_ context.Context, stageID uuid.UUID) ([]*approval.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*approval.Approval
	for _, a := range f.all {
		if a.StageID == stageID {
			out = append(out, a)
		}
	}
	return out, nil
}

// approvalRunRepo is a focused run.Repository for the approval
// tests: GetStage returns the seeded stage, TransitionStage records
// the transition.
type approvalRunRepo struct {
	mu            sync.Mutex
	stages        map[uuid.UUID]*run.Stage
	runs          map[uuid.UUID]*run.Run
	getErr        error
	listStagesErr error
	// listStagesEmpty makes ListStagesForRun return a successfully-read but
	// EMPTY list (#3014): the other leg of recordDrivePlanApproved's
	// `listErr != nil || len(stages) == 0` fail-open, which no fixture can
	// reach naturally because every seeded run carries at least its plan row.
	listStagesEmpty bool
	transitionErr   error
	transitions     []approvalTransition
	rejectionFails  bool

	// transitionRunEnabled makes TransitionRun functional (E48.55 / #2328).
	// It defaults false so TransitionRun returns the same errors.New("not
	// used") every existing caller (notably the checkRunBudget tests in
	// budget_alert_test.go, which cannot be edited) sees today. When true,
	// TransitionRun returns transitionRunErr if set, else mutates the seeded
	// run row's State and records the transition in runTransitions.
	transitionRunEnabled bool
	transitionRunErr     error
	runTransitions       []run.State
}

type approvalTransition struct {
	StageID    uuid.UUID
	To         run.StageState
	Completion *run.StageCompletion
}

func newApprovalRunRepo() *approvalRunRepo {
	return &approvalRunRepo{
		stages: map[uuid.UUID]*run.Stage{},
		runs:   map[uuid.UUID]*run.Run{},
	}
}

// callerScopedGetRunFailRepo wraps an *approvalRunRepo and fails GetRun ONLY
// when its DIRECT caller (runtime.Caller(1) — the immediate frame that
// invoked GetRun, not a transitive one) is the fully-qualified function named
// by fn (e.g.
// "github.com/kuhlman-labs/fishhawk/backend/internal/server.(*Server).checkApprovalPredicates").
// Every other caller's read (fetchApprovalsForStage, resolveStageEscalations,
// checkApproverAuthorization) delegates to the embedded repo and succeeds, so
// a fixture using this type can land a transient failure on EXACTLY the
// predicate-site read within a single request that reads the same run row
// multiple times (#3502). fired counts matches; every test using this fixture
// asserts fired >= 1 so a future rename of fn silently stops matching — and
// the assertion goes red — rather than the test passing vacuously against the
// happy path. A control sub-test with a non-existent fn proves the same
// fixture is otherwise inert.
type callerScopedGetRunFailRepo struct {
	*approvalRunRepo
	fn  string
	err error

	mu    sync.Mutex
	fired int
}

func (r *callerScopedGetRunFailRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if pc, _, _, ok := runtime.Caller(1); ok {
		if name := runtime.FuncForPC(pc).Name(); name == r.fn {
			r.mu.Lock()
			r.fired++
			r.mu.Unlock()
			return nil, r.err
		}
	}
	return r.approvalRunRepo.GetRun(ctx, id)
}

func (r *callerScopedGetRunFailRepo) Fired() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fired
}

// seedRun lets tests stand up a *run.Run keyed by id so GetRun can
// surface it. Used by the ADR-018 prune tests to confirm the 409
// body includes the PR URL when one is stamped on the row.
func (r *approvalRunRepo) seedRun(runRow *run.Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[runRow.ID] = runRow
}

func (r *approvalRunRepo) seedStage(state run.StageState) *run.Stage {
	st := &run.Stage{
		ID:           uuid.New(),
		RunID:        uuid.New(),
		Sequence:     0,
		Type:         run.StageTypePlan,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
		State:        state,
		// Default to gated (RequiresApproval=true) — matches the
		// historical post-trace-upload semantics of every existing
		// test that calls this helper. Use seedGatelessStage when
		// the test specifically wants implement-stage behavior.
		RequiresApproval: true,
		CreatedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
	}
	r.mu.Lock()
	r.stages[st.ID] = st
	r.mu.Unlock()
	return st
}

// seedGatelessStage seeds a stage whose workflow-spec definition
// has no approval gate — implement-stage semantics. Trace upload
// transitions these straight to succeeded. (#207)
func (r *approvalRunRepo) seedGatelessStage(state run.StageState) *run.Stage {
	st := r.seedStage(state)
	r.mu.Lock()
	st.RequiresApproval = false
	st.Type = run.StageTypeImplement
	r.mu.Unlock()
	return st
}

// seedSiblingStage appends another stage row to an EXISTING run so
// ListStagesForRun reports the run's declared shape (#3014): the plan-approved
// successor resolution reads the run's stage rows, so a test that wants
// feature_change semantics must seed the implement row the workflow declares.
func (r *approvalRunRepo) seedSiblingStage(runID uuid.UUID, typ run.StageType, kind run.ExecutorKind, state run.StageState) *run.Stage {
	st := &run.Stage{
		ID:           uuid.New(),
		RunID:        runID,
		Sequence:     1,
		Type:         typ,
		ExecutorKind: kind,
		ExecutorRef:  "claude-code",
		State:        state,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	r.mu.Lock()
	r.stages[st.ID] = st
	r.mu.Unlock()
	return st
}

// seedReviewStage seeds a review-type stage in awaiting_approval.
// ADR-018 / #313: review-stage approval moved to GitHub, so the
// in-Fishhawk approval API refuses these stages. Tests use this
// helper to exercise the new 409 path.
func (r *approvalRunRepo) seedReviewStage() *run.Stage {
	st := r.seedStage(run.StageStateAwaitingApproval)
	r.mu.Lock()
	st.Type = run.StageTypeReview
	r.mu.Unlock()
	return st
}

func (r *approvalRunRepo) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getErr != nil {
		return nil, r.getErr
	}
	st, ok := r.stages[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return st, nil
}

func (r *approvalRunRepo) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.transitionErr != nil {
		return nil, r.transitionErr
	}
	st, ok := r.stages[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	// Mirror postgresRepo: admit the fix-up override edge
	// (awaiting_approval → pending, #762) alongside the normal
	// transitions so the fix-up handler can reuse TransitionStage.
	if !run.ValidStageTransition(st.State, to) && !run.ValidStageFixupTransition(st.State, to) {
		return nil, run.InvalidTransitionError{
			Kind: "stage", From: string(st.State), To: string(to),
		}
	}
	st.State = to
	if c != nil {
		st.FailureCategory = c.FailureCategory
		st.FailureReason = c.FailureReason
	}
	st.UpdatedAt = time.Now().UTC()
	r.transitions = append(r.transitions, approvalTransition{
		StageID: id, To: to, Completion: c,
	})
	return st, nil
}

// Stub the rest of run.Repository — the approval handler doesn't
// touch them.
func (r *approvalRunRepo) CreateRun(context.Context, run.CreateRunParams) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *approvalRunRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rn, ok := r.runs[id]; ok {
		return rn, nil
	}
	return nil, run.ErrNotFound
}
func (r *approvalRunRepo) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}
func (r *approvalRunRepo) ListRuns(context.Context, run.ListRunsFilter) ([]*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *approvalRunRepo) TransitionRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Default OFF: byte-for-byte the pre-#2328 behaviour so every existing
	// caller (budget_alert_test.go's checkRunBudget tests) is unchanged.
	if !r.transitionRunEnabled {
		return nil, errors.New("not used")
	}
	if r.transitionRunErr != nil {
		return nil, r.transitionRunErr
	}
	rn, ok := r.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	rn.State = to
	r.runTransitions = append(r.runTransitions, to)
	return rn, nil
}
func (r *approvalRunRepo) RetryRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *approvalRunRepo) SetRunPullRequestURL(context.Context, uuid.UUID, string) (*run.Run, error) {
	return nil, errors.New("not used")
}

// AddRunCost satisfies the trace handler's runCostRecorder optional
// capability (#649) so the cost-rollup seam test can assert the per-run
// total accumulates on the seeded run row.
func (r *approvalRunRepo) AddRunCost(_ context.Context, id uuid.UUID, deltaUSD float64, resolvedModel string) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rn, ok := r.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	rn.CostUSDTotal += deltaUSD
	if resolvedModel != "" {
		rn.ResolvedModel = resolvedModel
	}
	return rn, nil
}

// SumWorkflowCostInRange satisfies the trace handler's runCostSummer
// optional capability (#688): it sums CostUSDTotal across seeded runs
// matching (repo, workflowID) whose CreatedAt falls in [from, to). Lets
// the advisory-budget seam test seed runs straddling a period boundary
// and assert only the in-period spend is summed.
func (r *approvalRunRepo) SumWorkflowCostInRange(_ context.Context, repo, workflowID string, from, to time.Time) (float64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var total float64
	for _, rn := range r.runs {
		if rn.Repo != repo || rn.WorkflowID != workflowID {
			continue
		}
		if rn.CreatedAt.Before(from) || !rn.CreatedAt.Before(to) {
			continue
		}
		total += rn.CostUSDTotal
	}
	return total, nil
}
func (r *approvalRunRepo) CreateStage(context.Context, run.CreateStageParams) (*run.Stage, error) {
	return nil, errors.New("not used")
}

// ListStagesForRun returns every seeded stage sharing the queried
// RunID, so the fix-up handler's push_and_open_pr applicability check
// (run.FixupStage) can locate the run's review stage (#780).
func (r *approvalRunRepo) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listStagesErr != nil {
		return nil, r.listStagesErr
	}
	if r.listStagesEmpty {
		return []*run.Stage{}, nil
	}
	var out []*run.Stage
	for _, st := range r.stages {
		if st.RunID == runID {
			out = append(out, st)
		}
	}
	return out, nil
}
func (r *approvalRunRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *approvalRunRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *approvalRunRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (r *approvalRunRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

// RetryStage mirrors postgresRepo: validates the retry-only
// transition table and clears the stage's failure metadata so the
// retry handler tests can drive the full happy-path flow.
func (r *approvalRunRepo) RetryStage(_ context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.transitionErr != nil {
		return nil, r.transitionErr
	}
	st, ok := r.stages[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	if !run.ValidStageRetryTransition(st.State, to) {
		return nil, run.InvalidTransitionError{Kind: "stage", From: string(st.State), To: string(to)}
	}
	st.State = to
	st.FailureCategory = nil
	st.FailureReason = nil
	st.EndedAt = nil
	r.transitions = append(r.transitions, approvalTransition{
		StageID: id,
		To:      to,
	})
	return st, nil
}

// approvalAuditFake records AppendChained calls so tests assert
// audit-entry shape and category. allEntries seeds ListAll, which
// implementCalibrationP95 scans for runtime_observed samples when the
// budget gate resolves the p95 term (#994).
type approvalAuditFake struct {
	mu         sync.Mutex
	appended   []audit.ChainAppendParams
	appendErr  error
	allEntries []*audit.Entry
	// listAllErr makes ListAll fail, driving resolveCalibrationHint's error
	// path (#2862) so the crossing emit's best-effort fleet-ratio leg is
	// testable without a real audit store.
	listAllErr   error
	listAllCalls int
	// appendErrCategory, when set, makes AppendChained fail for THAT category
	// only (#2862), so a test can drive the crossing emit's append-failure
	// branch without also breaking the approval flow's own appends.
	appendErrCategory string
	// runEntries seeds ListForRun, which resolveChangeAuthor (#1709)
	// scans for the run's earliest user-kind actor. Keyed by run id.
	runEntries map[uuid.UUID][]*audit.Entry
}

func (a *approvalAuditFake) seedAll(entries ...*audit.Entry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.allEntries = append(a.allEntries, entries...)
}

// seedRunEntries records the ordered (sequence-ascending) audit entries a
// run's ListForRun returns, so the quorum author-resolution path (#1709) can
// find the originating user-kind actor.
func (a *approvalAuditFake) seedRunEntries(runID uuid.UUID, entries ...*audit.Entry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runEntries[runID] = append(a.runEntries[runID], entries...)
}

func newApprovalAuditFake() *approvalAuditFake {
	return &approvalAuditFake{runEntries: map[uuid.UUID][]*audit.Entry{}}
}

func (a *approvalAuditFake) Append(context.Context, audit.AppendParams) (*audit.Entry, error) {
	return nil, errors.New("not used")
}

func (a *approvalAuditFake) ChainsByParent(_ context.Context, _ uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *approvalAuditFake) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.appendErr != nil {
		return nil, a.appendErr
	}
	if a.appendErrCategory != "" && p.Category == a.appendErrCategory {
		return nil, errors.New("approvalAuditFake: injected append error for " + p.Category)
	}
	a.appended = append(a.appended, p)
	rid := p.RunID
	return &audit.Entry{ID: uuid.New(), RunID: &rid}, nil
}

func (a *approvalAuditFake) AppendGlobalChained(context.Context, audit.GlobalChainAppendParams) (*audit.Entry, error) {
	return nil, errors.New("not used")
}

func (a *approvalAuditFake) ListGlobal(context.Context) ([]*audit.Entry, error) {
	return nil, nil
}

func (a *approvalAuditFake) ListGlobalByAccount(context.Context, *uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *approvalAuditFake) ListAll(context.Context, audit.ListAllParams) ([]*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.listAllCalls++
	if a.listAllErr != nil {
		return nil, a.listAllErr
	}
	return a.allEntries, nil
}
func (a *approvalAuditFake) Get(context.Context, uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (a *approvalAuditFake) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runEntries[runID], nil
}
func (a *approvalAuditFake) LastForRun(context.Context, uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (a *approvalAuditFake) ListForRunByCategory(context.Context, uuid.UUID, string) ([]*audit.Entry, error) {
	return nil, errors.New("not used")
}

// newApprovalServer builds a Server wired to all three fakes,
// returning each so tests can assert on captured state.
func newApprovalServer(t *testing.T) (*Server, *fakeApprovalRepo, *approvalRunRepo, *approvalAuditFake) {
	t.Helper()
	// Default to a SATISFYING identity provider (admin + member) so quorum
	// gates that declare min_permission/member_of resolve as satisfied and
	// the quorum-counting behavior stays under test. The predicate
	// rejection / unavailability paths (E39.5 / #1710) wire their own fake
	// via newApprovalServerWithIdentity.
	s, ar, rr, au, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
	return s, ar, rr, au
}

// newApprovalServerWithIdentity is newApprovalServer parameterized by the
// identity provider, returning it too so predicate tests can set
// perm/member/errors and assert call counts.
func newApprovalServerWithIdentity(t *testing.T, idp *fakeIdentityProvider) (*Server, *fakeApprovalRepo, *approvalRunRepo, *approvalAuditFake, *fakeIdentityProvider) {
	t.Helper()
	ar := newFakeApprovalRepo()
	rr := newApprovalRunRepo()
	au := newApprovalAuditFake()
	// The escalation tests seed their runs through this builder, so the
	// synthesized plan is withheld from a run whose spec declares a paths
	// escalation: there the plan is the escalation's input, not an inert
	// fixture, and a paths-bearing test seeds the plan it means (or none).
	art := newGatedPlanArtifactRepo(rr.GetStage)
	art.withholdFor = rr.runDeclaresPathsEscalation
	s := New(Config{
		Addr:             "127.0.0.1:0",
		ApprovalRepo:     ar,
		RunRepo:          rr,
		AuditRepo:        au,
		IdentityProvider: idp,
		ArtifactRepo:     art,
	})
	return s, ar, rr, au, idp
}

// newApprovalServerWithIdentityMap is newApprovalServerWithIdentity plus the
// forge-keyed cfg.IdentityProviders map (#3466): `single` seeds the github
// entry via the singular field (nil leaves github unconfigured — New's NoOp
// default is never seeded into the map), and `providers` wires the other
// forges directly.
func newApprovalServerWithIdentityMap(t *testing.T, single identity.IdentityProvider, providers map[string]identity.IdentityProvider) (*Server, *fakeApprovalRepo, *approvalRunRepo, *approvalAuditFake) {
	t.Helper()
	ar := newFakeApprovalRepo()
	rr := newApprovalRunRepo()
	au := newApprovalAuditFake()
	s := New(Config{
		Addr:              "127.0.0.1:0",
		ApprovalRepo:      ar,
		RunRepo:           rr,
		AuditRepo:         au,
		IdentityProvider:  single,
		IdentityProviders: providers,
		ArtifactRepo:      newGatedPlanArtifactRepo(rr.GetStage),
	})
	return s, ar, rr, au
}

// gatedPlanArtifactRepo is the fixture artifact store the approval-path
// builders wire (#5392). The decomposition / split_proposal exclusivity gate
// (checkPlanDecompositionSplitExclusive) FAILS CLOSED when a plan stage has no
// readable standard_v1 plan, so a builder that left ArtifactRepo nil, or a
// test that seeds no plan, would now be refused before reaching the gate it
// actually pins. ListForStage returns the seeded artifacts unchanged and,
// only when a PLAN stage has none, one synthesized minimal valid standard_v1
// plan: predicted_runtime_minutes 1, one README.md scope path, and no
// decomposition, split_proposal or new_architectural_decision. That plan
// clears every plan gate (budget, scope cap, required tests, architectural
// decision), so each existing test keeps exercising the gate it was written
// for. A test that seeds its own plan sees only that plan.
type gatedPlanArtifactRepo struct {
	*fakeArtifactRepo
	// stageOf resolves a stage so the synthesis is limited to plan stages.
	// nil synthesizes for every artifact-less stage.
	stageOf func(context.Context, uuid.UUID) (*run.Stage, error)
	// withholdFor, when set, suppresses the synthesized plan for a resolved
	// plan stage it reports true for, so ListForStage returns only what was
	// seeded. It is consulted only when stageOf is set. Use it where the plan
	// is an INPUT to the gate under test (a paths-bearing escalation matches
	// on the plan's scope), so synthesizing one would change the premise.
	withholdFor func(context.Context, *run.Stage) bool
}

// runDeclaresPathsEscalation reports whether the stage's run caches a
// workflow spec whose escalations carry a `paths` criterion: the condition
// under which the escalation resolver reads the approved plan
// (escalationsDeclarePaths). A gatedPlanArtifactRepo withholds its synthesized
// plan for such a run, so a paths-bearing escalation that seeds no plan still
// reaches its unreadable-plan fail-closed leg.
func (r *approvalRunRepo) runDeclaresPathsEscalation(ctx context.Context, st *run.Stage) bool {
	rn, err := r.GetRun(ctx, st.RunID)
	if err != nil || len(rn.WorkflowSpec) == 0 {
		return false
	}
	parsed, err := spec.ParseBytes(rn.WorkflowSpec)
	if err != nil {
		return false
	}
	wf, ok := parsed.Workflows[rn.WorkflowID]
	return ok && escalationsDeclarePaths(wf.Escalations)
}

// gatedPlanArtifactContent is the synthesized minimal plan's JSON content.
const gatedPlanArtifactContent = `{"plan_version":"standard_v1","summary":"synthesized fixture plan (#5392)","scope":{"files":[{"path":"README.md","operation":"modify"}]},"approach":[{"step":1,"description":"edit README.md"}],"verification":{"test_strategy":"none","rollback_plan":"revert"},"predicted_runtime_minutes":1,"predicted_runtime_confidence":"high"}`

// newGatedPlanArtifactRepo builds a gatedPlanArtifactRepo over a fresh
// fakeArtifactRepo. stageOf is the builder's run repo GetStage (nil
// synthesizes for every artifact-less stage).
func newGatedPlanArtifactRepo(stageOf func(context.Context, uuid.UUID) (*run.Stage, error)) *gatedPlanArtifactRepo {
	return &gatedPlanArtifactRepo{fakeArtifactRepo: newFakeArtifactRepo(), stageOf: stageOf}
}

func (g *gatedPlanArtifactRepo) ListForStage(ctx context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	arts, err := g.fakeArtifactRepo.ListForStage(ctx, stageID)
	if err != nil || len(arts) > 0 {
		return arts, err
	}
	if g.stageOf != nil {
		st, serr := g.stageOf(ctx, stageID)
		if serr != nil || st == nil || st.Type != run.StageTypePlan {
			return arts, nil
		}
		if g.withholdFor != nil && g.withholdFor(ctx, st) {
			return arts, nil
		}
	}
	v := "standard_v1"
	return []*artifact.Artifact{{
		ID:            uuid.New(),
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       json.RawMessage(gatedPlanArtifactContent),
		ContentHash:   "synthesized-gated-plan",
		CreatedAt:     time.Unix(0, 0).UTC(),
	}}, nil
}

// planGateRecorder returns a recorder and an authenticated approval request
// for calling a plan-gate function DIRECTLY (#5392). A gate whose fail-open or
// fail-closed leg needs a nil ArtifactRepo, a missing plan or an artifact read
// error can no longer be reached through handleSubmitApproval, because the
// exclusivity gate fails closed on those fixtures first; such a test calls the
// gate itself so the gate's own contract stays pinned.
func planGateRecorder(stageID uuid.UUID) (*httptest.ResponseRecorder, *http.Request) {
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v0/stages/%s/approvals", stageID), nil)
	req.SetPathValue("stage_id", stageID.String())
	return httptest.NewRecorder(), withAuth(req)
}

// assertExclusivityUnverifiable asserts w is the #5392 fail-closed refusal:
// the named status, code plan_exclusivity_unverifiable and details.reason.
func assertExclusivityUnverifiable(t *testing.T, w *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d plan_exclusivity_unverifiable:\n%s", w.Code, status, w.Body.String())
	}
	env := decodeErrorEnvelope(t, w)
	if env.Code != "plan_exclusivity_unverifiable" {
		t.Errorf("code = %q, want plan_exclusivity_unverifiable", env.Code)
	}
	if got, _ := env.Details["reason"].(string); got != reason {
		t.Errorf("details.reason = %q, want %q", got, reason)
	}
}

func submitApproval(t *testing.T, s *Server, stageID uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	url := fmt.Sprintf("/v0/stages/%s/approvals", stageID)
	req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("stage_id", stageID.String())
	w := httptest.NewRecorder()
	s.handleSubmitApproval(w, withAuth(req))
	return w
}

func TestSubmitApproval_Approve_AdvancesStage(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var got stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != string(run.StageStateSucceeded) {
		t.Errorf("State = %q, want succeeded", got.State)
	}
	if len(ar.all) != 1 {
		t.Errorf("approvals = %d, want 1", len(ar.all))
	}
	if ar.all[0].Decision != approval.DecisionApprove {
		t.Errorf("Decision = %q", ar.all[0].Decision)
	}
	if len(rr.transitions) != 1 || rr.transitions[0].To != run.StageStateSucceeded {
		t.Errorf("transitions = %+v", rr.transitions)
	}
	assertDecisionThenOneStamp(t, au.appended, "approval_submitted")
}

func TestSubmitApproval_Reject_FailsCategoryD(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"reject","comment":"plan looks risky"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var got stageResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.State != string(run.StageStateFailed) {
		t.Errorf("State = %q, want failed", got.State)
	}
	if got.FailureCategory == nil || *got.FailureCategory != "D" {
		t.Errorf("FailureCategory = %v, want D", got.FailureCategory)
	}
	if len(rr.transitions) != 1 {
		t.Fatalf("transitions = %d, want 1", len(rr.transitions))
	}
	tr := rr.transitions[0]
	if tr.Completion == nil || tr.Completion.FailureCategory == nil ||
		*tr.Completion.FailureCategory != run.FailureD {
		t.Errorf("transition completion = %+v", tr.Completion)
	}
	// Producer/consumer seam (#5379): the reject writes exactly the reason
	// run.PlanRejected keys on, so a campaign item whose plan was rejected
	// settles `replanning` rather than failed.
	if tr.Completion == nil || tr.Completion.FailureReason == nil ||
		*tr.Completion.FailureReason != run.FailureReasonGateRejected {
		t.Errorf("transition FailureReason = %v, want %q", tr.Completion, run.FailureReasonGateRejected)
	}
	assertDecisionThenOneStamp(t, au.appended, "approval_submitted")
}

func TestSubmitApproval_BadDecision(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"maybe"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"validation_failed"`) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
}

func TestSubmitApproval_BadJSON(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	w := submitApproval(t, s, stage.ID, `{not json`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestSubmitApproval_BadUUID(t *testing.T) {
	s, _, _, _ := newApprovalServer(t)
	req := httptest.NewRequest(http.MethodPost,
		"/v0/stages/not-a-uuid/approvals",
		strings.NewReader(`{"decision":"approve"}`))
	req.SetPathValue("stage_id", "not-a-uuid")
	w := httptest.NewRecorder()
	s.handleSubmitApproval(w, withAuth(req))
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestSubmitApproval_StageNotFound(t *testing.T) {
	s, _, _, _ := newApprovalServer(t)
	w := submitApproval(t, s, uuid.New(), `{"decision":"approve"}`)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestSubmitApproval_Idempotent_SameApprover(t *testing.T) {
	// Second submission from the same approver returns 200 with
	// the prior decision; no second transition, no second audit
	// entry. First decision wins.
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusOK {
		t.Fatalf("first status = %d", w.Code)
	}
	w := submitApproval(t, s, stage.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200 (idempotent)", w.Code)
	}
	if len(rr.transitions) != 1 {
		t.Errorf("transitions = %d, want 1 (no second transition on idempotent submit)", len(rr.transitions))
	}
	// The first submit wrote its decision row and one shadow stamp; the
	// idempotent re-submit adds neither a second audit row nor a second stamp.
	assertDecisionThenOneStamp(t, au.appended, "approval_submitted")
}

func TestSubmitApproval_ReviewStage_Refused(t *testing.T) {
	// ADR-018 / #313: the in-Fishhawk approval API rejects review-
	// stage submissions and points the caller at the PR. Plan-stage
	// approvals are unaffected (covered by TestSubmitApproval_Approve_AdvancesStage).
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedReviewStage()
	prURL := "https://github.com/x/y/pull/42"
	rr.seedRun(&run.Run{ID: stage.RunID, PullRequestURL: &prURL})

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"review_stage_managed_by_github"`) {
		t.Errorf("error code missing: %s", body)
	}
	if !strings.Contains(body, prURL) {
		t.Errorf("body should include the PR URL: %s", body)
	}
	// No stage transition + no audit row — the prune is purely a
	// guard that runs before submit.
	if len(rr.transitions) != 0 {
		t.Errorf("transitions = %d, want 0 (refused before submit)", len(rr.transitions))
	}
	if len(au.appended) != 0 {
		t.Errorf("audit rows = %d, want 0 (refused before submit)", len(au.appended))
	}
}

func TestSubmitApproval_ReviewStage_RefusesRejectToo(t *testing.T) {
	// Reject submissions against review stages are refused the same
	// way as approves — the surface is gone, not the verb.
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedReviewStage()

	w := submitApproval(t, s, stage.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"review_stage_managed_by_github"`) {
		t.Errorf("error code missing: %s", w.Body.String())
	}
}

func TestSubmitApproval_ReviewStage_RefusesEvenWithoutPRURL(t *testing.T) {
	// When the run row has no PullRequestURL stamped (legacy or
	// pre-PR-open state), the 409 still fires — the body just
	// omits the PR URL detail.
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedReviewStage()
	// Intentionally not seeding the run row; GetRun returns ErrNotFound.

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"review_stage_managed_by_github"`) {
		t.Errorf("error code missing: %s", w.Body.String())
	}
}

func TestSubmitApproval_TerminalStage_Conflict(t *testing.T) {
	// A stage already in a terminal state can't transition to a
	// different terminal state. Reject-after-succeeded is the
	// canonical case: the gate already passed, but a late
	// approver tries to flip it.
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateSucceeded)

	w := submitApproval(t, s, stage.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"invalid_state_transition"`) {
		t.Errorf("body missing invalid_state_transition: %s", w.Body.String())
	}
}

func TestSubmitApproval_TerminalStage_SameDecisionIdempotent(t *testing.T) {
	// approve-after-succeeded is a same-state transition the
	// state machine treats as idempotent; the handler returns
	// 200 with the unchanged stage.
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateSucceeded)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (same-state idempotent): %s", w.Code, w.Body.String())
	}
}

func TestSubmitApproval_RepoSubmitError(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	ar.submitErr = errors.New("db down")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

func TestSubmitApproval_TransitionError_Internal(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.transitionErr = errors.New("db locked")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

func TestSubmitApproval_NilDeps_503(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"missing approval", Config{Addr: "127.0.0.1:0", RunRepo: newApprovalRunRepo(), AuditRepo: newApprovalAuditFake()}},
		{"missing run", Config{Addr: "127.0.0.1:0", ApprovalRepo: newFakeApprovalRepo(), AuditRepo: newApprovalAuditFake()}},
		{"missing audit", Config{Addr: "127.0.0.1:0", ApprovalRepo: newFakeApprovalRepo(), RunRepo: newApprovalRunRepo()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(tc.cfg)
			w := submitApproval(t, s, uuid.New(), `{"decision":"approve"}`)
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("status = %d, want 503", w.Code)
			}
		})
	}
}

// orchestratorRepo is a run.Repository that supports both the
// approval handler (GetStage, TransitionStage) AND the orchestrator
// (GetRun, ListStagesForRun, TransitionRun, TransitionStage). Built
// inline so the orchestrator-on-approval tests can run end-to-end
// without interface gymnastics.
type orchestratorRepo struct {
	mu            sync.Mutex
	runs          map[uuid.UUID]*run.Run
	stagesByID    map[uuid.UUID]*run.Stage
	stagesByRunID map[uuid.UUID][]*run.Stage
	// addRunCostDeltas records every AddRunCost delta so the reviewer
	// cost-rollup seam test (#681) can assert the rollup was actually
	// driven with a non-zero delta — not silently skipped because the
	// RunRepo failed to satisfy runCostRecorder (the #647-fixture trap).
	addRunCostDeltas []float64
	// predictedRuntimeCalls records every SetRunPredictedRuntimeMinutes call so
	// the E48.62 / #2489 stamp test can assert the approval path GENUINELY
	// drove the recorder — not that it silently skipped because the RunRepo
	// failed to satisfy runPredictionRecorder (the same #647-fixture trap
	// addRunCostDeltas guards).
	predictedRuntimeCalls []int
	// listRunsErr, when non-nil, makes ListRuns fail — driving the #2596 move
	// gate's fail-closed dispatch_state_indeterminate leg.
	listRunsErr error
	// dispatchStamps is the fake's MONOTONIC dispatched_at counter (#3598).
	// It mirrors migration 0072's fishhawk_stamp_stage_dispatched_at trigger —
	// which re-stamps stages.dispatched_at on every transition INTO dispatched
	// (TestPostgres_StageDispatchedAtResetsOnRedispatch) — from a counter
	// rather than time.Now(), so two dispatches in one test are guaranteed
	// distinct attempt tokens regardless of clock resolution. Guarded by mu.
	dispatchStamps int64
}

// fakeDispatchEpoch anchors the fake's monotonic dispatched_at stamps.
var fakeDispatchEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// stampDispatchedLocked mirrors the migration 0072 trigger for the fake: a
// stage entering dispatched gets a fresh, strictly-later DispatchedAt (a new
// attempt identity). Caller holds r.mu.
func (r *orchestratorRepo) stampDispatchedLocked(st *run.Stage) {
	r.dispatchStamps++
	at := fakeDispatchEpoch.Add(time.Duration(r.dispatchStamps) * time.Microsecond)
	st.DispatchedAt = &at
}

// cloneRunLocked returns a shallow copy of a map-held run. Every run-returning
// method hands out a copy taken under r.mu, mirroring the postgres repo's fresh
// row per read: map-held state must never leak by pointer, or a caller reading
// a returned field (e.g. handleHostDispatchStage's #3964 terminal-run guard
// reading runRow.State) races a concurrent TransitionRun writing the same field
// under the lock (#4033, the #2586 / #3226 fake-race class). Shallow is enough,
// as with ListStagesForRun: no fake method mutates a pointee in place
// (SetRunPullRequestURL reassigns the pointer). Live identity stays available
// through seedRun / seedDecomposedChild and rr.runs[id]. Caller holds r.mu.
func cloneRunLocked(rr *run.Run) *run.Run {
	cp := *rr
	return &cp
}

// seedDecomposedChild inserts a fan-out child run of parentID carrying the given
// 0-based slice_index and run state, so the #2596 dispatched-sibling guard can be
// exercised BY CONSTRUCTION (a child row built directly in a non-pending state is
// definitionally past 'pending'). Like seedRun it returns the LIVE map-held
// pointer on purpose: a pre-concurrency setup handle, unlike the copies the
// run-returning methods hand out (cloneRunLocked).
func (r *orchestratorRepo) seedDecomposedChild(parentID uuid.UUID, sliceIdx int, state run.State) *run.Run {
	id := uuid.New()
	parent := parentID
	idx := sliceIdx
	rr := &run.Run{
		ID: id, Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource:  run.TriggerCLI,
		State:          state,
		DecomposedFrom: &parent,
		ParentRunID:    &parent,
		SliceIndex:     &idx,
		CreatedAt:      time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	r.mu.Lock()
	r.runs[id] = rr
	r.mu.Unlock()
	return rr
}

func newOrchestratorRepo() *orchestratorRepo {
	return &orchestratorRepo{
		runs:          map[uuid.UUID]*run.Run{},
		stagesByID:    map[uuid.UUID]*run.Stage{},
		stagesByRunID: map[uuid.UUID][]*run.Stage{},
	}
}

// seedRun returns the LIVE map-held pointer on purpose: it is a setup handle
// tests mutate before any concurrency, unlike the copies the run-returning
// methods hand out (cloneRunLocked).
func (r *orchestratorRepo) seedRun() *run.Run {
	id := uuid.New()
	rr := &run.Run{
		ID: id, Repo: "x/y", WorkflowID: "w", WorkflowSHA: "s",
		TriggerSource: run.TriggerCLI, State: run.StateRunning,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	r.mu.Lock()
	r.runs[id] = rr
	r.mu.Unlock()
	return rr
}

// SetRunPredictedRuntimeMinutes satisfies the approval handler's
// runPredictionRecorder optional capability (E48.62 / #2489). It records every
// call so the stamp test can distinguish a real write from a vacuous pass.
func (r *orchestratorRepo) SetRunPredictedRuntimeMinutes(_ context.Context, id uuid.UUID, minutes int) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.predictedRuntimeCalls = append(r.predictedRuntimeCalls, minutes)
	rr, ok := r.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	rr.PredictedRuntimeMinutes = minutes
	return cloneRunLocked(rr), nil
}

// predictedRuntimeCallsSnapshot returns a copy of the recorded calls under the
// lock, so an assertion never races the handler's own goroutines.
func (r *orchestratorRepo) predictedRuntimeCallsSnapshot() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.predictedRuntimeCalls...)
}

func (r *orchestratorRepo) seedStage(runID uuid.UUID, seq int, state run.StageState) *run.Stage {
	st := &run.Stage{
		ID: uuid.New(), RunID: runID, Sequence: seq,
		Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
		State: state, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	r.mu.Lock()
	// A stage seeded directly into dispatched/running stands for one that
	// passed through dispatched, so it carries an attempt stamp (#3598).
	if state == run.StageStateDispatched || state == run.StageStateRunning {
		r.stampDispatchedLocked(st)
	}
	r.stagesByID[st.ID] = st
	r.stagesByRunID[runID] = append(r.stagesByRunID[runID], st)
	r.mu.Unlock()
	return st
}

func (r *orchestratorRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rr, ok := r.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return cloneRunLocked(rr), nil
}

// AddRunCost satisfies the trace handler's runCostRecorder optional
// capability (#649/#681) so the reviewer cost-rollup seam test can assert
// the per-run total accumulates AND that AddRunCost was genuinely called
// with a non-zero delta (the binding #647-fixture trap: a RunRepo that
// doesn't implement this would let recordReviewerCost silently skip the
// rollup, passing the assertion vacuously).
func (r *orchestratorRepo) AddRunCost(_ context.Context, id uuid.UUID, deltaUSD float64, resolvedModel string) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addRunCostDeltas = append(r.addRunCostDeltas, deltaUSD)
	rr, ok := r.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	rr.CostUSDTotal += deltaUSD
	if resolvedModel != "" {
		rr.ResolvedModel = resolvedModel
	}
	return cloneRunLocked(rr), nil
}

func (r *orchestratorRepo) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}

func (r *orchestratorRepo) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Return shallow copies under the lock, mirroring the postgres repo's
	// per-query struct isolation: a caller that reads a returned stage's
	// fields (e.g. auditcomplete.Compute's mid-flight State check, now
	// reachable from the detached advisory implement-review goroutine via
	// recomputeAndPublishAuditComplete) must not share the live pointer a
	// concurrent TransitionStage mutates. Live identity stays available via
	// GetStage for the seedStage-pointer reads the tests assert on.
	src := r.stagesByRunID[runID]
	out := make([]*run.Stage, len(src))
	for i, st := range src {
		cp := *st
		out[i] = &cp
	}
	return out, nil
}

func (r *orchestratorRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (r *orchestratorRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (r *orchestratorRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (r *orchestratorRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

// RetryStage validates against the retry-only transition table
// and clears failure metadata + ended_at. Mirrors postgresRepo so
// the retry handler tests in retry_test.go can drive the full
// orchestrator handoff.
func (r *orchestratorRepo) RetryStage(_ context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.stagesByID[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	if !run.ValidStageRetryTransition(st.State, to) {
		return nil, run.InvalidTransitionError{Kind: "stage", From: string(st.State), To: string(to)}
	}
	st.State = to
	if to == run.StageStateDispatched {
		r.stampDispatchedLocked(st)
	}
	st.FailureCategory = nil
	st.FailureReason = nil
	st.EndedAt = nil
	return st, nil
}

func (r *orchestratorRepo) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.stagesByID[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return s, nil
}

func (r *orchestratorRepo) TransitionRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rr := r.runs[id]
	if rr == nil {
		return nil, run.ErrNotFound
	}
	if !run.ValidRunTransition(rr.State, to) {
		return nil, run.InvalidTransitionError{Kind: "run", From: string(rr.State), To: string(to)}
	}
	rr.State = to
	return cloneRunLocked(rr), nil
}

// RetryRun mirrors postgresRepo's run-level reopen override (#698):
// only failed → running is permitted. The redrive integration test
// drives the full handler → RedriveChild → RetryRun → orchestrator
// seam through this fake.
func (r *orchestratorRepo) RetryRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rr := r.runs[id]
	if rr == nil {
		return nil, run.ErrNotFound
	}
	if !run.ValidRunRetryTransition(rr.State, to) {
		return nil, run.InvalidTransitionError{Kind: "run", From: string(rr.State), To: string(to)}
	}
	rr.State = to
	return cloneRunLocked(rr), nil
}

func (r *orchestratorRepo) SetRunPullRequestURL(_ context.Context, id uuid.UUID, url string) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rr, ok := r.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	u := url
	rr.PullRequestURL = &u
	return cloneRunLocked(rr), nil
}

func (r *orchestratorRepo) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.stagesByID[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	if !run.ValidStageTransition(s.State, to) {
		return nil, run.InvalidTransitionError{Kind: "stage", From: string(s.State), To: string(to)}
	}
	s.State = to
	if to == run.StageStateDispatched {
		r.stampDispatchedLocked(s)
	}
	if c != nil {
		s.FailureCategory = c.FailureCategory
		s.FailureReason = c.FailureReason
	}
	return s, nil
}

// TransitionStageFrom gives the fake the StageCASTransitioner capability so
// FailStage exercises its compare-and-swap path end-to-end in handler tests
// (#1903). Mirrors postgresRepo.TransitionStageFrom: refuse atomically with
// StageStateChangedError when the current state has drifted from the caller's
// expected from-state, otherwise apply the same validated transition as
// TransitionStage.
func (r *orchestratorRepo) TransitionStageFrom(_ context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.stagesByID[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	if s.State != from {
		return nil, run.StageStateChangedError{StageID: id, Expected: from, Actual: s.State}
	}
	if !run.ValidStageTransition(s.State, to) {
		return nil, run.InvalidTransitionError{Kind: "stage", From: string(s.State), To: string(to)}
	}
	s.State = to
	if to == run.StageStateDispatched {
		r.stampDispatchedLocked(s)
	}
	if c != nil {
		s.FailureCategory = c.FailureCategory
		s.FailureReason = c.FailureReason
	}
	return s, nil
}

// TransitionStageFromAttempt gives the fake the run.StageAttemptCASTransitioner
// capability (#3598), mirroring postgresRepo: the state comparison, the attempt
// comparison and the write all happen in ONE critical section under r.mu — the
// fake's stand-in for the row lock — so no re-dispatch can interleave between
// the predicate and the mutation. State is compared first, then the attempt
// (before any same-state short-circuit), exactly as the real transitionStage.
func (r *orchestratorRepo) TransitionStageFromAttempt(_ context.Context, id uuid.UUID, from, to run.StageState, expectedAttempt string, c *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.stagesByID[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	if s.State != from {
		return nil, run.StageStateChangedError{StageID: id, Expected: from, Actual: s.State}
	}
	if expectedAttempt != "" {
		if actual := run.StageAttemptToken(s.DispatchedAt); actual != expectedAttempt {
			return nil, run.StageAttemptChangedError{StageID: id, Expected: expectedAttempt, Actual: actual}
		}
	}
	if s.State == to {
		return s, nil
	}
	if !run.ValidStageTransition(s.State, to) {
		return nil, run.InvalidTransitionError{Kind: "stage", From: string(s.State), To: string(to)}
	}
	s.State = to
	if to == run.StageStateDispatched {
		r.stampDispatchedLocked(s)
	}
	if c != nil {
		s.FailureCategory = c.FailureCategory
		s.FailureReason = c.FailureReason
	}
	return s, nil
}

// Unused.
func (r *orchestratorRepo) CreateRun(context.Context, run.CreateRunParams) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *orchestratorRepo) ListRuns(_ context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listRunsErr != nil {
		return nil, r.listRunsErr
	}
	out := make([]*run.Run, 0, len(r.runs))
	for _, rr := range r.runs {
		if f.Repo != "" && rr.Repo != f.Repo {
			continue
		}
		if f.WorkflowID != "" && rr.WorkflowID != f.WorkflowID {
			continue
		}
		if f.State != "" && string(rr.State) != f.State {
			continue
		}
		if f.DecomposedFrom != nil && (rr.DecomposedFrom == nil || *rr.DecomposedFrom != *f.DecomposedFrom) {
			continue
		}
		out = append(out, cloneRunLocked(rr))
	}
	return out, nil
}
func (r *orchestratorRepo) CreateStage(context.Context, run.CreateStageParams) (*run.Stage, error) {
	return nil, errors.New("not used")
}

func TestSubmitApproval_OrchestratorAdvancesNextStage(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	first := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	second := rr.seedStage(r.ID, 1, run.StageStatePending)

	ar := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr} // no GitHub: dispatch skipped, transition still happens

	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: ar,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})

	w := submitApproval(t, s, first.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	// First stage transitioned by approval handler.
	if first.State != run.StageStateSucceeded {
		t.Errorf("first.State = %q, want succeeded", first.State)
	}
	// Second stage transitioned by orchestrator.
	if second.State != run.StageStateDispatched {
		t.Errorf("second.State = %q, want dispatched (orchestrator should have advanced)",
			second.State)
	}
}

func TestSubmitApproval_NoOrchestrator_LeavesNextStagePending(t *testing.T) {
	// Without an orchestrator wired, the approval handler still
	// completes the gate but the next stage stays in pending.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	first := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	second := rr.seedStage(r.ID, 1, run.StageStatePending)

	ar := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	s := New(Config{
		Addr: "127.0.0.1:0", ApprovalRepo: ar, RunRepo: rr, AuditRepo: au,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})

	w := submitApproval(t, s, first.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if first.State != run.StageStateSucceeded {
		t.Errorf("first.State = %q", first.State)
	}
	if second.State != run.StageStatePending {
		t.Errorf("second.State = %q, want pending (no orchestrator)", second.State)
	}
}

func TestSubmitApproval_Reject_AdvancesRunToFailed(t *testing.T) {
	// Reject must hand off to the orchestrator so the run walks
	// pending → running → failed. Without that the run stays
	// stuck in pending forever once an approver rejects (the bug
	// that drove this fix). Downstream stages stay pending — the
	// orchestrator short-circuits on the failed first stage rather
	// than dispatching anything past it.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	first := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	second := rr.seedStage(r.ID, 1, run.StageStatePending)

	ar := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		Addr: "127.0.0.1:0", ApprovalRepo: ar, RunRepo: rr,
		AuditRepo: au, Orchestrator: o,
	})

	w := submitApproval(t, s, first.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if first.State != run.StageStateFailed {
		t.Errorf("first.State = %q, want failed", first.State)
	}
	if second.State != run.StageStatePending {
		t.Errorf("second.State = %q, want pending (orchestrator shouldn't dispatch past a failed stage)", second.State)
	}
	got, err := rr.GetRun(t.Context(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != run.StateFailed {
		t.Errorf("run.State = %q, want failed (reject should walk pending → running → failed)", got.State)
	}
}

func TestSubmitApproval_CommentOptional(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if ar.all[0].Comment != nil {
		t.Errorf("Comment = %v, want nil", ar.all[0].Comment)
	}
}

func TestSubmitApproval_CommentForwarded(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"lgtm"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if ar.all[0].Comment == nil || *ar.all[0].Comment != "lgtm" {
		t.Errorf("Comment = %v", ar.all[0].Comment)
	}
}

func TestSubmitApproval_UnknownField(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","extra":true}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 on unknown field", w.Code)
	}
}

// TestSubmitApproval_AddScopeFiles_RecordedInAuditPayload pins the #824
// persistence seam: an approve carrying the structured add_scope_files slice
// (including a directory and an extensionless root file) records those exact
// paths under the `add_scope_files` key of the approval_submitted audit
// payload, where the prompt builder reads them back. The DisallowUnknownFields
// decoder accepting the field is implicitly proven by the 200; an adjacent
// unknown field still 400s (TestSubmitApproval_UnknownField).
func TestSubmitApproval_AddScopeFiles_RecordedInAuditPayload(t *testing.T) {
	// A non-empty add_scope_files approve now passes the #2103 fan-in gate only
	// on a POSITIVELY-loadable non-decomposed plan (the gate fails closed on an
	// unconfirmed plan). Wire an ArtifactRepo + a flat plan so this audit-payload
	// path exercises a legitimate flat-plan approve.
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	p := &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 5}
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/internal/agenteval/testdata/corpus/newcase/","go.work","backend/cmd/fishhawk-mcp/README.md"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	raw, ok := payload["add_scope_files"].([]any)
	if !ok {
		t.Fatalf("add_scope_files missing or not an array: %v", payload["add_scope_files"])
	}
	got := make([]string, len(raw))
	for i, v := range raw {
		got[i] = v.(string)
	}
	want := []string{"backend/internal/agenteval/testdata/corpus/newcase/", "go.work", "backend/cmd/fishhawk-mcp/README.md"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("add_scope_files = %v, want %v", got, want)
	}
}

// TestSubmitApproval_AddScopeFiles_OmittedWhenEmpty confirms the key is absent
// when no paths are supplied (omitempty on the wire, and the handler only
// records on a non-empty slice) so the old loader is undisturbed.
func TestSubmitApproval_AddScopeFiles_OmittedWhenEmpty(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"lgtm"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["add_scope_files"]; ok {
		t.Errorf("add_scope_files should be absent when not supplied: %v", payload)
	}
}

// TestSubmitApproval_BindingAssertions_RecordedInAuditPayload pins the #1171
// persistence seam: an approve carrying binding_assertions records those exact
// typed checks under the `binding_assertions` key of the approval_submitted
// audit payload, where the prompt builder reads them back. The
// DisallowUnknownFields decoder accepting the field is implicitly proven by
// the 200.
func TestSubmitApproval_BindingAssertions_RecordedInAuditPayload(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","binding_assertions":[{"type":"file_contains","path":"backend/internal/yaml/pad.go","literal":"pad: 3"},{"type":"test_asserts","path":"backend/internal/yaml/pad_test.go","literal":"TestPad"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	raw, ok := payload["binding_assertions"].([]any)
	if !ok {
		t.Fatalf("binding_assertions missing or not an array: %v", payload["binding_assertions"])
	}
	if len(raw) != 2 {
		t.Fatalf("binding_assertions len = %d, want 2: %v", len(raw), raw)
	}
	first, ok := raw[0].(map[string]any)
	if !ok {
		t.Fatalf("binding_assertions[0] not an object: %v", raw[0])
	}
	if first["type"] != "file_contains" || first["path"] != "backend/internal/yaml/pad.go" || first["literal"] != "pad: 3" {
		t.Errorf("binding_assertions[0] = %v, want {file_contains, pad.go, pad: 3}", first)
	}
}

// TestSubmitApproval_BindingAssertions_MalformedRejected confirms a malformed
// declaration (here, an unknown type) is rejected 400 validation_failed BEFORE
// any approval row is recorded, so a retry with a corrected declaration flows
// normally.
func TestSubmitApproval_BindingAssertions_MalformedRejected(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","binding_assertions":[{"type":"file_matches","path":"a/b.go","literal":"x"}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on malformed binding_assertions:\n%s", w.Code, w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "approval_submitted" {
			t.Errorf("approval_submitted recorded despite malformed declaration: %v", e)
		}
	}
}

// TestSubmitApproval_BindingAssertions_OmittedWhenEmpty confirms the key is
// absent when no assertions are supplied — the byte-identical no-declaration
// path.
func TestSubmitApproval_BindingAssertions_OmittedWhenEmpty(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"lgtm"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["binding_assertions"]; ok {
		t.Errorf("binding_assertions should be absent when not supplied: %v", payload)
	}
}

// newApprovalServerWithConcerns is newApprovalServer plus a wired concern
// store, for the #1956 condition-claim declaration gate.
func newApprovalServerWithConcerns(t *testing.T) (*Server, *fakeApprovalRepo, *approvalRunRepo, *approvalAuditFake, *fakeConcernRepo) {
	t.Helper()
	ar := newFakeApprovalRepo()
	rr := newApprovalRunRepo()
	au := newApprovalAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{
		Addr:             "127.0.0.1:0",
		ApprovalRepo:     ar,
		RunRepo:          rr,
		AuditRepo:        au,
		ConcernRepo:      cr,
		IdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin, member: true},
		ArtifactRepo:     newGatedPlanArtifactRepo(rr.GetStage),
	})
	return s, ar, rr, au, cr
}

// assertNoApprovalRecorded fails when an approval row or approval_submitted
// audit entry was recorded — the pre-Submit-refusal invariant the #1956
// claim-validation modes share with the binding_assertions gate.
func assertNoApprovalRecorded(t *testing.T, ar *fakeApprovalRepo, au *approvalAuditFake) {
	t.Helper()
	if len(ar.all) != 0 {
		t.Errorf("approval row recorded despite a refused claim: %d rows", len(ar.all))
	}
	for _, e := range au.appended {
		if e.Category == "approval_submitted" {
			t.Errorf("approval_submitted recorded despite a refused claim: %v", e)
		}
	}
}

// TestSubmitApproval_ClaimsConcernIDs_RecordedInAuditPayload pins the #1956
// persistence seam: an approve claiming an OPEN plan-stage concern records the
// claimed ids under the claims_concern_ids key of the approval_submitted audit
// payload, where the confirming-review hook reads them back.
func TestSubmitApproval_ClaimsConcernIDs_RecordedInAuditPayload(t *testing.T) {
	s, _, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	row := seedConcernRow(t, cr, stage.RunID, uuid.New(), concern.StageKindPlan, 5, "the retry cap is not enforced")

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, row.ID.String()))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	raw, ok := payload["claims_concern_ids"].([]any)
	if !ok || len(raw) != 1 || raw[0] != row.ID.String() {
		t.Fatalf("claims_concern_ids = %v, want [%s]", payload["claims_concern_ids"], row.ID)
	}
}

// TestSubmitApproval_NoClaimsConcernIDs_OmittedWhenEmpty confirms the key is
// absent when no claims are supplied — the byte-identical no-claim path.
func TestSubmitApproval_NoClaimsConcernIDs_OmittedWhenEmpty(t *testing.T) {
	s, _, rr, au, _ := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"lgtm"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["claims_concern_ids"]; ok {
		t.Errorf("claims_concern_ids should be absent when not supplied: %v", payload)
	}
}

// TestSubmitApproval_ClaimsConcernIDs_OnRejectRejected pins mode (a): a claim
// on a reject is refused 400 before any approval row is inserted.
func TestSubmitApproval_ClaimsConcernIDs_OnRejectRejected(t *testing.T) {
	s, ar, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	row := seedConcernRow(t, cr, stage.RunID, uuid.New(), concern.StageKindPlan, 5, "note")

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"reject","claims_concern_ids":[%q]}`, row.ID.String()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on a claim with reject:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_OnDeployStageRejected pins mode (b): a
// claim on a non-plan (deploy) stage approve is refused 400.
func TestSubmitApproval_ClaimsConcernIDs_OnDeployStageRejected(t *testing.T) {
	s, ar, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	stage.Type = run.StageTypeDeploy
	rr.mu.Unlock()
	row := seedConcernRow(t, cr, stage.RunID, uuid.New(), concern.StageKindPlan, 5, "note")

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, row.ID.String()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on a claim against a deploy stage:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_NilConcernRepoReturns503 pins mode (c):
// a claim with no concern store configured fails closed 503.
func TestSubmitApproval_ClaimsConcernIDs_NilConcernRepoReturns503(t *testing.T) {
	// newApprovalServer wires NO ConcernRepo.
	s, ar, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, uuid.New().String()))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 with no concern store:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_NonUUIDRejected pins the malformed-id
// mode: a claim id that is not a UUID is refused 400.
func TestSubmitApproval_ClaimsConcernIDs_NonUUIDRejected(t *testing.T) {
	s, ar, rr, au, _ := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","claims_concern_ids":["not-a-uuid"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on a non-UUID claim id:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_UnknownIDRejected pins the unknown-id
// mode: a well-formed id with no matching row is refused 400.
func TestSubmitApproval_ClaimsConcernIDs_UnknownIDRejected(t *testing.T) {
	s, ar, rr, au, _ := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, uuid.New().String()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on an unknown claim id:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_CrossRunRejected pins the cross-run
// mode: a claim id belonging to a different run is refused 400.
func TestSubmitApproval_ClaimsConcernIDs_CrossRunRejected(t *testing.T) {
	s, ar, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	// A plan concern on a DIFFERENT run.
	row := seedConcernRow(t, cr, uuid.New(), uuid.New(), concern.StageKindPlan, 5, "other run")

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, row.ID.String()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on a cross-run claim:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_ImplementStageRejected pins the
// implement-stage mode: only plan-stage concerns can be claimed.
func TestSubmitApproval_ClaimsConcernIDs_ImplementStageRejected(t *testing.T) {
	s, ar, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	row := seedConcernRow(t, cr, stage.RunID, uuid.New(), concern.StageKindImplement, 5, "impl concern")

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, row.ID.String()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on an implement-stage claim:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_NonOpenRejected pins the non-open mode:
// a claim against a concern already in a terminal (waived) state is refused.
func TestSubmitApproval_ClaimsConcernIDs_NonOpenRejected(t *testing.T) {
	s, ar, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	row := seedConcernRow(t, cr, stage.RunID, uuid.New(), concern.StageKindPlan, 5, "already waived")
	if _, err := cr.ApplyResolution(context.Background(), row.ID, concern.StateWaived, "no"); err != nil {
		t.Fatalf("pre-waive: %v", err)
	}

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, row.ID.String()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on a non-open claim:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_DuplicateRejected pins the duplicate
// mode: the same id twice in the list is refused 400.
func TestSubmitApproval_ClaimsConcernIDs_DuplicateRejected(t *testing.T) {
	s, ar, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	row := seedConcernRow(t, cr, stage.RunID, uuid.New(), concern.StageKindPlan, 5, "note")

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q,%q]}`, row.ID.String(), row.ID.String()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on a duplicate claim id:\n%s", w.Code, w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_ClaimsConcernIDs_GetByIDsInfraError500 pins the
// retryable-500 branch at condition_claims.go:102-109: a non-ErrNotFound
// GetByIDs failure (a store outage, not a missing row) must surface as 500
// internal_error and insert NO approval row — distinct from the
// operator-corrected 400 an ErrNotFound produces (TestSubmitApproval_
// ClaimsConcernIDs_UnknownIDRejected). Collapsing this into the 400 path would
// misreport a transient infra failure as a bad concern id.
func TestSubmitApproval_ClaimsConcernIDs_GetByIDsInfraError500(t *testing.T) {
	s, ar, rr, au, cr := newApprovalServerWithConcerns(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	row := seedConcernRow(t, cr, stage.RunID, uuid.New(), concern.StageKindPlan, 5, "would otherwise validate")
	cr.getByIDsErr = errors.New("store outage")

	w := submitApproval(t, s, stage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, row.ID.String()))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 on a GetByIDs infra error:\n%s", w.Code, w.Body.String())
	}
	if !bodyHasCode(w, "internal_error") {
		t.Errorf("want internal_error code, got %s", w.Body.String())
	}
	assertNoApprovalRecorded(t, ar, au)
}

// TestSubmitApproval_RemoveScopeFiles_NonRepoRelativeRejected pins the #1726
// SHAPE fail-closed mode: a remove_scope_files path that is not repo-relative
// (here a ".." traversal) is refused 400 validation_failed field=
// remove_scope_files BEFORE any approval row is inserted, so a corrected retry
// flows normally. The shape check runs before the effective-scope resolution,
// so it fires even on a server with no plan artifact wired.
func TestSubmitApproval_RemoveScopeFiles_NonRepoRelativeRejected(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","remove_scope_files":["../etc/passwd"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on non-repo-relative removal:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"field":"remove_scope_files"`) {
		t.Errorf("response missing field=remove_scope_files: %s", w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "approval_submitted" {
			t.Errorf("approval_submitted recorded despite invalid removal: %v", e)
		}
	}
}

// removeScopeGateReq builds a POST request + recorder for a direct
// checkRemoveScopeFiles call (the presence/empty semantic modes need a plan
// artifact wired, which newHeadroomServer provides but the handler-level
// approval fixture does not).
func removeScopeGateReq() (*httptest.ResponseRecorder, *http.Request) {
	return httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil)
}

// TestCheckRemoveScopeFiles_PathNotInScopeRejected pins the #1726 PRESENCE
// fail-closed mode: a removal path absent from the current effective scope
// (an operator typo) is refused 400 validation_failed field=remove_scope_files.
func TestCheckRemoveScopeFiles_PathNotInScopeRejected(t *testing.T) {
	s, _, _, runRow, planStage := newHeadroomServer(t, specImplementPathConstraints, []plan.ScopeFile{
		{Path: "backend/a.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
	})
	planStage.RunID = runRow.ID
	w, r := removeScopeGateReq()
	if _, ok := s.checkRemoveScopeFiles(w, r, planStage, nil, []string{"backend/zzz.go"}); ok {
		t.Fatal("checkRemoveScopeFiles = true for a path not in scope, want false")
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a removal not in scope:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"field":"remove_scope_files"`) {
		t.Errorf("response missing field=remove_scope_files: %s", w.Body.String())
	}
}

// TestCheckRemoveScopeFiles_WouldEmptyScopeRejected pins the #1726 EMPTY
// fail-closed mode: a removal that would empty a non-empty effective scope is
// refused 400 — an empty scope re-enables the runner's `git add -A` fallback,
// disabling scope enforcement.
func TestCheckRemoveScopeFiles_WouldEmptyScopeRejected(t *testing.T) {
	s, _, _, runRow, planStage := newHeadroomServer(t, specImplementPathConstraints, []plan.ScopeFile{
		{Path: "backend/a.go", Operation: plan.FileOpModify},
	})
	planStage.RunID = runRow.ID
	w, r := removeScopeGateReq()
	if _, ok := s.checkRemoveScopeFiles(w, r, planStage, nil, []string{"backend/a.go"}); ok {
		t.Fatal("checkRemoveScopeFiles = true for a scope-emptying removal, want false")
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a scope-emptying removal:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "would empty the effective scope") {
		t.Errorf("response missing empty-scope reason: %s", w.Body.String())
	}
}

// TestCheckRemoveScopeFiles_ValidRemovalProceeds is the positive case: removing
// one of several in-scope paths (leaving a non-empty scope) proceeds.
func TestCheckRemoveScopeFiles_ValidRemovalProceeds(t *testing.T) {
	s, _, _, runRow, planStage := newHeadroomServer(t, specImplementPathConstraints, []plan.ScopeFile{
		{Path: "backend/a.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
	})
	planStage.RunID = runRow.ID
	w, r := removeScopeGateReq()
	trimmed, ok := s.checkRemoveScopeFiles(w, r, planStage, nil, []string{"backend/b.go"})
	if !ok {
		t.Fatalf("checkRemoveScopeFiles = false for a valid removal, want true:\n%s", w.Body.String())
	}
	if len(trimmed) != 1 || trimmed[0] != "backend/b.go" {
		t.Fatalf("checkRemoveScopeFiles returned %v, want [backend/b.go]", trimmed)
	}
}

// TestCheckRemoveScopeFiles_TrimmedPathThreadedBack pins the #1726 accepted
// trimmed-input edge: a whitespace-padded removal path passes the presence /
// would-empty checks against its trimmed form AND the returned slice carries
// the trimmed path, so every downstream consumer (checkPlanScopeCap,
// writeApprovalAudit, the prompt-builder subtraction) subtracts the real scope
// path rather than the padded input.
func TestCheckRemoveScopeFiles_TrimmedPathThreadedBack(t *testing.T) {
	s, _, _, runRow, planStage := newHeadroomServer(t, specImplementPathConstraints, []plan.ScopeFile{
		{Path: "backend/a.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
	})
	planStage.RunID = runRow.ID
	w, r := removeScopeGateReq()
	trimmed, ok := s.checkRemoveScopeFiles(w, r, planStage, nil, []string{"  backend/b.go  "})
	if !ok {
		t.Fatalf("checkRemoveScopeFiles = false for a padded valid removal, want true:\n%s", w.Body.String())
	}
	if len(trimmed) != 1 || trimmed[0] != "backend/b.go" {
		t.Fatalf("checkRemoveScopeFiles returned %v, want [backend/b.go] (trimmed)", trimmed)
	}
}

// TestWriteApprovalAudit_RemoveScopeFiles_RecordsBeforeAfter pins the #1726
// persistence seam: an approve carrying remove_scope_files records the removal
// plus the before/after effective-scope file lists on the approval_submitted
// payload, computed from the single-source effectiveScopePathSet helper.
func TestWriteApprovalAudit_RemoveScopeFiles_RecordsBeforeAfter(t *testing.T) {
	s, _, _, runRow, planStage := newHeadroomServer(t, specImplementPathConstraints, []plan.ScopeFile{
		{Path: "backend/a.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
	})
	planStage.RunID = runRow.ID
	app := &approval.Approval{
		StageID:         planStage.ID,
		ApproverSubject: "op",
		Decision:        approval.DecisionApprove,
		Surface:         approval.SurfaceAPI,
	}
	s.writeApprovalAudit(context.Background(), planStage, app, "", "", nil, []string{"backend/b.go"}, nil, nil, nil, nil, nil, false, nil, "", "", "", "", "", nil)

	au := s.cfg.AuditRepo.(*auditFake)
	payload := findApprovalSubmittedPayload(t, au.appended)
	if got := toStringSlice(payload["remove_scope_files"]); !reflect.DeepEqual(got, []string{"backend/b.go"}) {
		t.Errorf("remove_scope_files = %v, want [backend/b.go]", got)
	}
	if got := toStringSlice(payload["scope_files_before"]); !reflect.DeepEqual(got, []string{"backend/a.go", "backend/b.go"}) {
		t.Errorf("scope_files_before = %v, want [backend/a.go backend/b.go]", got)
	}
	if got := toStringSlice(payload["scope_files_after"]); !reflect.DeepEqual(got, []string{"backend/a.go"}) {
		t.Errorf("scope_files_after = %v, want [backend/a.go]", got)
	}
}

// toStringSlice coerces a JSON-decoded []any of strings to []string for
// payload assertions.
func toStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, len(raw))
	for i, e := range raw {
		out[i], _ = e.(string)
	}
	return out
}

// fakeStageCheckRepo lets the approval-handler tests exercise the
// blocking-check enforcement without touching Postgres. Returns
// canned states keyed by (stage_id, check_name).
type fakeStageCheckRepo struct {
	byKey map[string]*stagecheck.Check
	// latestErr, when set, is returned by LatestForStage so the deploy
	// gate's stage_check_read_failed branch (#3465) is reachable.
	latestErr error
}

func newFakeStageCheckRepo() *fakeStageCheckRepo {
	return &fakeStageCheckRepo{byKey: map[string]*stagecheck.Check{}}
}
func (f *fakeStageCheckRepo) keyFor(stageID uuid.UUID, name string) string {
	return stageID.String() + ":" + name
}
func (f *fakeStageCheckRepo) seed(stageID uuid.UUID, name string, state stagecheck.State) {
	f.byKey[f.keyFor(stageID, name)] = &stagecheck.Check{
		StageID: stageID, Name: name, State: state,
	}
}

// seedWithConclusion is seed plus the verbatim GitHub conclusion, so the
// drive ci_failed park's RedVerdict predicate (#3414) — StateFail minus a
// superseded cancelled/stale conclusion — can be exercised. The plain seed
// leaves Conclusion nil.
func (f *fakeStageCheckRepo) seedWithConclusion(stageID uuid.UUID, name string, state stagecheck.State, conclusion string) {
	c := conclusion
	f.byKey[f.keyFor(stageID, name)] = &stagecheck.Check{
		StageID: stageID, Name: name, State: state, Conclusion: &c,
	}
}
func (f *fakeStageCheckRepo) Append(context.Context, stagecheck.AppendParams) (*stagecheck.Check, error) {
	return nil, errors.New("not used")
}
func (f *fakeStageCheckRepo) LatestForStage(_ context.Context, stageID uuid.UUID) ([]*stagecheck.Check, error) {
	if f.latestErr != nil {
		return nil, f.latestErr
	}
	var out []*stagecheck.Check
	for _, c := range f.byKey {
		if c.StageID == stageID {
			out = append(out, c)
		}
	}
	return out, nil
}
func (f *fakeStageCheckRepo) LatestForStageAndName(_ context.Context, stageID uuid.UUID, name string) (*stagecheck.Check, error) {
	if c, ok := f.byKey[f.keyFor(stageID, name)]; ok {
		return c, nil
	}
	return nil, stagecheck.ErrNotFound
}
func (f *fakeStageCheckRepo) FindMatchingStages(context.Context, stagecheck.GitHubCheckRunMatch) ([]uuid.UUID, error) {
	return nil, errors.New("not used")
}
func (f *fakeStageCheckRepo) FindMatchingStagesForGitLabPipeline(context.Context, stagecheck.GitLabPipelineMatch) ([]stagecheck.StageRef, error) {
	return nil, nil
}

// TestSubmitApproval_Approve_SucceedsRegardlessOfCheckState pins
// the post-#253 (ADR-017) contract: the approval handler does NOT
// gate on stage_check state. Reviewers approve based on plan + diff;
// GitHub branch protection blocks the merge until the repo's
// required checks report green. fishhawk_audit_complete is
// PUBLISHED as a Check Run (#231), but whether it is among those
// required checks is the repository's own branch-protection
// configuration — the merge_gate readiness rung reports it
// (E64.44 / #3161). Both pre-#253 failure modes — a failing observed
// check and a never-observed-yet check — now succeed at the
// approval API; protection is the merge gate.
func TestSubmitApproval_Approve_SucceedsRegardlessOfCheckState(t *testing.T) {
	cases := []struct {
		name string
		seed func(scs *fakeStageCheckRepo, stageID uuid.UUID)
	}{
		{
			name: "failing check no longer blocks approval",
			seed: func(scs *fakeStageCheckRepo, stageID uuid.UUID) {
				scs.seed(stageID, "ci_pass", stagecheck.StateFail)
			},
		},
		{
			name: "never-observed check no longer blocks approval",
			seed: func(_ *fakeStageCheckRepo, _ uuid.UUID) {
				// nothing seeded — ci_pass never observed
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := newOrchestratorRepo()
			r := rr.seedRun()
			stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
			stage.Gate = &run.Gate{
				Kind: run.GateKindApproval,
			}
			ar := newFakeApprovalRepo()
			au := newApprovalAuditFake()
			scs := newFakeStageCheckRepo()
			tc.seed(scs, stage.ID)
			o := &orchestrator.Orchestrator{Runs: rr}

			s := New(Config{
				Addr: "127.0.0.1:0", ApprovalRepo: ar, RunRepo: rr,
				AuditRepo: au, Orchestrator: o, StageCheckRepo: scs,
				ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
			})

			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if stage.State != run.StageStateSucceeded {
				t.Errorf("stage state = %q, want succeeded", stage.State)
			}
			if len(ar.all) != 1 {
				t.Errorf("approval not recorded: %+v", ar.all)
			}
			if strings.Contains(w.Body.String(), "blocking_checks_not_passed") {
				t.Errorf("response should not reference the dropped error code:\n%s", w.Body.String())
			}
		})
	}
}

func TestSubmitApproval_Approve_PassesWhenAllChecksPass(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Gate = &run.Gate{
		Kind: run.GateKindApproval,
	}
	ar := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	scs := newFakeStageCheckRepo()
	scs.seed(stage.ID, "ci_pass", stagecheck.StatePass)
	scs.seed(stage.ID, "fishhawk_audit_complete", stagecheck.StatePass)
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		Addr: "127.0.0.1:0", ApprovalRepo: ar, RunRepo: rr,
		AuditRepo: au, Orchestrator: o, StageCheckRepo: scs,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded", stage.State)
	}
}

func TestSubmitApproval_Reject_NotBlockedByFailingChecks(t *testing.T) {
	// Reject is the path failing checks were intended to surface.
	// Refusing rejection on a failing check would defeat the
	// purpose — let the reviewer reject the stage and the run
	// walks to failed.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Gate = &run.Gate{
		Kind: run.GateKindApproval,
	}
	ar := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	scs := newFakeStageCheckRepo()
	scs.seed(stage.ID, "ci_pass", stagecheck.StateFail)
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		Addr: "127.0.0.1:0", ApprovalRepo: ar, RunRepo: rr,
		AuditRepo: au, Orchestrator: o, StageCheckRepo: scs,
	})
	w := submitApproval(t, s, stage.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (reject ignores blocking checks)", w.Code)
	}
	if stage.State != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed", stage.State)
	}
}

func TestSubmitApproval_Approve_FallsOpenWhenStageCheckRepoNil(t *testing.T) {
	// Legacy v0 deployments without check ingestion shouldn't
	// refuse every approve. The handler falls open when
	// StageCheckRepo is nil.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Gate = &run.Gate{
		Kind: run.GateKindApproval,
	}
	ar := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		Addr: "127.0.0.1:0", ApprovalRepo: ar, RunRepo: rr,
		AuditRepo: au, Orchestrator: o,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (no StageCheckRepo wired)", w.Code)
	}
}

// seedBudgetPlanArtifact inserts a standard_v1 plan artifact with real content
// into art for stageID. Uses fakeArtifactRepo.Create so the ListForStage path
// in loadApprovedPlanForRun finds the decoded plan fields. The plan is of the
// stage's first attempt.
func seedBudgetPlanArtifact(t *testing.T, art *fakeArtifactRepo, stageID uuid.UUID, p *plan.Plan) {
	t.Helper()
	b, _ := json.Marshal(p)
	sv, first := "standard_v1", 1
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       b,
		ContentHash:   "hash",
		Execution:     &first,
	}); err != nil {
		t.Fatalf("seedBudgetPlanArtifact: %v", err)
	}
}

// newBudgetCheckServer wires a Server with an orchestratorRepo and a
// fakeArtifactRepo so budget-check tests can drive the full approval path.
func newBudgetCheckServer(t *testing.T, ar artifact.Repository) (*Server, *orchestratorRepo, *approvalAuditFake, *fakeApprovalRepo) {
	t.Helper()
	rr := newOrchestratorRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: app,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: ar,
	})
	return s, rr, au, app
}

// seedBudgetRun creates a run and a plan stage in awaiting_approval, seeds the
// given plan artifact onto the plan stage, and returns them.
func seedBudgetRun(t *testing.T, rr *orchestratorRepo, art *fakeArtifactRepo, p *plan.Plan) (*run.Run, *run.Stage) {
	t.Helper()
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	// stage.Type is StageTypePlan by default (see orchestratorRepo.seedStage)
	seedBudgetPlanArtifact(t, art, stage.ID, p)
	return r, stage
}

func TestSubmitApproval_BudgetCheck_OverBudgetNoDecompNoOverride_Returns422(t *testing.T) {
	// Plan predicts 20 minutes; default budget is 15. No decomposition,
	// no --override-budget → 422 + plan_violates_budget in audit + orchestrator NOT called.
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 20, // exceeds 15m default
	}
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_violates_budget"`) {
		t.Errorf("body missing plan_violates_budget: %s", w.Body.String())
	}

	// #986: the 422 fires PRE-Submit, so no approval row may exist —
	// the submission slot stays free for the --override-budget retry.
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0 (refused before insert)", len(rows), err)
	}

	// Stage must NOT have advanced (orchestrator not called).
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage.State = %q, want awaiting_approval (orchestrator must not be called)", stage.State)
	}

	// Audit must contain plan_violates_budget but NOT approval_submitted.
	var foundViolation bool
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			foundViolation = true
		}
		if e.Category == "approval_submitted" {
			t.Errorf("unexpected approval_submitted audit entry (advance was blocked)")
		}
	}
	if !foundViolation {
		t.Errorf("expected plan_violates_budget audit entry, got %+v", au.appended)
	}
}

// --- Model gate (#1013) -------------------------------------------------

// specImplementAgentModel builds a workflow "w" spec whose implement stage
// declares the given executor.agent and (optionally) executor.model. Mirrors
// the orchestratorRepo.seedRun WorkflowID "w".
func specImplementAgentModel(agent, model string) []byte {
	var modelLine string
	if model != "" {
		modelLine = "\n          model: " + model
	}
	return []byte(`version: "0.3"
workflows:
  w:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
        executor:
          agent: ` + agent + modelLine + `
`)
}

// newModelGateServer mirrors newBudgetCheckServer but wires an allow-list and
// deployment default so the model gate (#1013) is exercisable end to end.
func newModelGateServer(t *testing.T, art artifact.Repository, allow AllowedModels, deflt string) (*Server, *orchestratorRepo, *approvalAuditFake, *fakeApprovalRepo) {
	t.Helper()
	rr := newOrchestratorRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{
		Addr:                   "127.0.0.1:0",
		ApprovalRepo:           app,
		RunRepo:                rr,
		AuditRepo:              au,
		Orchestrator:           o,
		ArtifactRepo:           art,
		ImplementAllowedModels: allow,
		ImplementModelDefault:  deflt,
	})
	return s, rr, au, app
}

// planWithRecommendation returns a small (under-budget) standard_v1 plan whose
// model_recommendation.implement_model is the given model (omitted when empty).
func planWithRecommendation(implementModel string) *plan.Plan {
	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 5, // under the 15m default budget
	}
	if implementModel != "" {
		p.ModelRecommendation = &plan.ModelRecommendation{
			ImplementModel:     implementModel,
			Rationale:          "complexity-informed",
			ComplexityAssessed: plan.ComplexityHigh,
		}
	}
	return p
}

// findModelResolvedPayload returns the decoded ResolvedModel from the IMPLEMENT
// stage's model_resolved audit entry, failing when zero or more than one exists.
// Since #1416 the plan gate stamps a model_resolved entry per stage (implement,
// plan, and — when present — review), so this filters to the implement entry by
// the payload stage_type discriminator (treating a legacy untyped entry as
// implement) — the resolution the existing model-gate assertions target.
func findModelResolvedPayload(t *testing.T, appended []audit.ChainAppendParams) ResolvedModel {
	t.Helper()
	return findModelResolvedPayloadForStage(t, appended, string(run.StageTypeImplement))
}

// findModelResolvedPayloadForStage returns the decoded ResolvedModel from the
// model_resolved audit entry stamped for the given stage type (#1416). A legacy
// untyped entry counts as the implement stage. Fails when zero or more than one
// matching entry exists.
func findModelResolvedPayloadForStage(t *testing.T, appended []audit.ChainAppendParams, stageType string) ResolvedModel {
	t.Helper()
	var found *ResolvedModel
	for _, e := range appended {
		if e.Category != CategoryModelResolved {
			continue
		}
		var p modelResolvedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("unmarshal model_resolved payload: %v", err)
		}
		if !modelResolvedStageMatches(p.StageType, stageType) {
			continue
		}
		if found != nil {
			t.Fatalf("expected exactly one %s model_resolved entry, got more than one", stageType)
		}
		rm := p.ResolvedModel
		found = &rm
	}
	if found == nil {
		t.Fatalf("expected a %s model_resolved audit entry, got %+v", stageType, appended)
	}
	return *found
}

// TestSubmitApproval_ModelGate_RejectedSources covers binding condition 1: an
// unknown RESOLVED model is rejected 422 plan_invalid_model at the gate, with
// the message naming the resolved source — for EACH of the four rungs
// (default, spec, plan, operator), not just the operator field. A 422 must
// insert no approval row and emit no model_resolved audit.
func TestSubmitApproval_ModelGate_RejectedSources(t *testing.T) {
	allow := AllowedModels{"claudecode": {"good-model": true}}
	tests := []struct {
		name       string
		deflt      string
		specModel  string
		planModel  string
		operator   string
		wantSource string
	}{
		{name: "operator source rejected", operator: "bad-op", wantSource: "operator"},
		{name: "plan source rejected", planModel: "bad-plan", wantSource: "plan"},
		{name: "spec source rejected", specModel: "bad-spec", wantSource: "spec"},
		{name: "default source rejected", deflt: "bad-default", wantSource: "default"},
		{
			// Operator override wins even over a plan recommendation, so an
			// invalid operator value is the rejected source despite a (valid)
			// plan rung below it.
			name:      "operator override rejected over a valid plan rung",
			planModel: "good-model", operator: "bad-op", wantSource: "operator",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, au, app := newModelGateServer(t, art, allow, tt.deflt)
			r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(tt.planModel))
			r.WorkflowSpec = specImplementAgentModel("claude-code", tt.specModel)

			body := `{"decision":"approve"}`
			if tt.operator != "" {
				body = fmt.Sprintf(`{"decision":"approve","implement_model":%q}`, tt.operator)
			}
			w := submitApproval(t, s, stage.ID, body)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"plan_invalid_model"`) {
				t.Errorf("body missing plan_invalid_model: %s", w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"model_source":"`+tt.wantSource+`"`) {
				t.Errorf("body missing model_source=%s: %s", tt.wantSource, w.Body.String())
			}
			// PRE-Submit: no approval row, stage unchanged.
			if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
				t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
			}
			if stage.State != run.StageStateAwaitingApproval {
				t.Errorf("stage.State = %q, want awaiting_approval", stage.State)
			}
			for _, e := range au.appended {
				if e.Category == CategoryModelResolved || e.Category == "approval_submitted" {
					t.Errorf("unexpected %s audit entry after a 422", e.Category)
				}
			}
		})
	}
}

// TestSubmitApproval_ModelGate_AcceptedSources covers the audit-payload
// assertion for ALL FOUR sources: an allowed RESOLVED model approves (200) and
// the emitted model_resolved entry carries the correct {value, source}.
func TestSubmitApproval_ModelGate_AcceptedSources(t *testing.T) {
	allow := AllowedModels{"claudecode": {
		"m-default": true, "m-spec": true, "m-plan": true, "m-operator": true,
	}}
	tests := []struct {
		name       string
		deflt      string
		specModel  string
		planModel  string
		operator   string
		wantValue  string
		wantSource ModelSource
	}{
		{name: "default source", deflt: "m-default", wantValue: "m-default", wantSource: ModelSourceDefault},
		{name: "spec source", specModel: "m-spec", wantValue: "m-spec", wantSource: ModelSourceSpec},
		{name: "plan source", planModel: "m-plan", wantValue: "m-plan", wantSource: ModelSourcePlan},
		{name: "operator source", operator: "m-operator", wantValue: "m-operator", wantSource: ModelSourceOperator},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, au, _ := newModelGateServer(t, art, allow, tt.deflt)
			r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(tt.planModel))
			r.WorkflowSpec = specImplementAgentModel("claude-code", tt.specModel)

			body := `{"decision":"approve"}`
			if tt.operator != "" {
				body = fmt.Sprintf(`{"decision":"approve","implement_model":%q}`, tt.operator)
			}
			w := submitApproval(t, s, stage.ID, body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if stage.State != run.StageStateSucceeded {
				t.Errorf("stage.State = %q, want succeeded", stage.State)
			}
			rm := findModelResolvedPayload(t, au.appended)
			if rm.Value != tt.wantValue || rm.Source != tt.wantSource {
				t.Errorf("model_resolved = {%q,%q}, want {%q,%q}", rm.Value, rm.Source, tt.wantValue, tt.wantSource)
			}
		})
	}
}

// TestSubmitApproval_ModelGate_FailOpenEmptyAllowlist covers binding condition
// 2: an empty/unconfigured allow-list accepts ANY model (byte-identical to
// today). The override still resolves + records as model_resolved.
func TestSubmitApproval_ModelGate_FailOpenEmptyAllowlist(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newModelGateServer(t, art, nil, "") // nil allow-list
	_, st := seedBudgetRun(t, rr, art, planWithRecommendation(""))

	w := submitApproval(t, s, st.ID, `{"decision":"approve","implement_model":"any-unlisted-model"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fail-open empty allow-list):\n%s", w.Code, w.Body.String())
	}
	rm := findModelResolvedPayload(t, au.appended)
	if rm.Value != "any-unlisted-model" || rm.Source != ModelSourceOperator {
		t.Errorf("model_resolved = {%q,%q}, want {any-unlisted-model,operator}", rm.Value, rm.Source)
	}
}

// TestSubmitApproval_ModelGate_EmptyResolutionStillEmits covers binding
// condition 4: with no default, spec model, plan recommendation, or operator
// override, the resolution is empty (ModelSourceNone) and STILL emits a
// model_resolved entry recording the deliberate default spawn — byte-identical
// to today's no-`--model` spawn (the slice-1 reader returns it as none/ok).
func TestSubmitApproval_ModelGate_EmptyResolutionStillEmits(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newModelGateServer(t, art, nil, "")
	_, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	rm := findModelResolvedPayload(t, au.appended)
	if rm.Value != "" || rm.Source != ModelSourceNone {
		t.Errorf("model_resolved = {%q,%q}, want {\"\",none}", rm.Value, rm.Source)
	}
}

// TestSubmitApproval_ModelGate_GetRunError_FailsOpen pins checkPlanModelAllowed's
// fail-OPEN branch on a RunRepo.GetRun read failure (approvals.go:763-770, the
// PR #1261 review gap tracked by #1262). GetRun is the function's FIRST statement,
// so when the run row is gone the gate returns (nil, true) BEFORE any resolution
// or allow-list logic: the approve proceeds (200, stage succeeded) and — because
// the branch returns a nil ResolvedModel rather than an empty one — NO
// model_resolved audit is emitted, leaving the prompt path to fall through to
// live resolution instead of a shadowing empty audit. Mirrors the sibling
// TestSubmitApproval_PlanReviewGate_GetRunError_FailsOpen. The non-empty
// allow-list + default is deliberate: it proves the branch short-circuits before
// the resolve+validate path, not because the allow-list is empty.
func TestSubmitApproval_ModelGate_GetRunError_FailsOpen(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newModelGateServer(t, art, AllowedModels{"claudecode": {"m-default": true}}, "m-default")
	_, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))

	rr.mu.Lock()
	delete(rr.runs, stage.RunID) // GetRun now returns run.ErrNotFound
	rr.mu.Unlock()

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","implement_model":"m-default"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (GetRun failure fails open):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
	// 'Emit nothing on read-failure': the fail-open branch returns a nil
	// ResolvedModel, so NO model_resolved audit may appear.
	for _, e := range au.appended {
		if e.Category == CategoryModelResolved {
			t.Errorf("unexpected model_resolved audit entry on the GetRun fail-open path: %+v", e)
		}
	}
}

// specPlanImplementReviewNoReviewers is specPlanImplementReview's twin with NO
// agent reviewers on the implement stage (#1427): a review stage and a review
// ladder that can resolve non-empty, but reviewProvidersForRun yields empty.
// This is the branch the review model_resolved emit must SUPPRESS — the gate
// would never have allow-list-validated the review model (the validate side
// loops over reviewProvidersForRun, which is empty here).
func specPlanImplementReviewNoReviewers(reviewModel string) []byte {
	pin := ""
	if reviewModel != "" {
		pin = "\n          model: " + reviewModel
	}
	return []byte(`version: "0.3"
workflows:
  w:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
        executor:
          agent: claude-code
      - id: review
        type: review
        executor:
          agent: claude-code` + pin + `
`)
}

// countModelResolvedForStage returns how many model_resolved audit entries were
// appended for the given stage type. Explicit Go counting (never grep -c on the
// single-line JSON payloads, which collapses to 1) so a test can assert "exactly
// one" vs "zero" review entries across the emit/suppress gating branches (#1427).
func countModelResolvedForStage(t *testing.T, appended []audit.ChainAppendParams, stageType string) int {
	t.Helper()
	n := 0
	for _, e := range appended {
		if e.Category != CategoryModelResolved {
			continue
		}
		var p modelResolvedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("unmarshal model_resolved payload: %v", err)
		}
		if p.StageType == stageType {
			n++
		}
	}
	return n
}

// TestSubmitApproval_ReviewModelResolvedGatedOnReviewers asserts the #1427
// emit/validate alignment: writeStageModelResolutions records a review
// model_resolved entry ONLY when the implement stage declares at least one agent
// reviewer provider (reviewProvidersForRun > 0) — the same condition
// checkStageModelsAllowed validates the review model against. Both branches:
//   - with agent reviewers: the review entry IS recorded;
//   - with a review stage + non-empty review ladder but NO agent reviewers: NO
//     review entry is recorded, while the implement entry still is.
func TestSubmitApproval_ReviewModelResolvedGatedOnReviewers(t *testing.T) {
	t.Run("with agent reviewers: review entry recorded", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, _ := newModelGateServer(t, art, nil, "")
		r, planStage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		implStage := rr.seedStage(r.ID, 1, run.StageStatePending)
		implStage.Type = run.StageTypeImplement
		reviewStage := rr.seedStage(r.ID, 2, run.StageStatePending)
		reviewStage.Type = run.StageTypeReview
		// specPlanImplementReview declares one agent reviewer on implement.
		r.WorkflowSpec = specPlanImplementReview("", "", "")

		w := submitApproval(t, s, planStage.ID, `{"decision":"approve","review_model":"op-review"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if got := countModelResolvedForStage(t, au.appended, "review"); got != 1 {
			t.Errorf("review model_resolved entries = %d, want 1 (agent reviewer present)", got)
		}
		if got := countModelResolvedForStage(t, au.appended, "implement"); got != 1 {
			t.Errorf("implement model_resolved entries = %d, want 1", got)
		}
	})

	t.Run("no agent reviewers: review entry suppressed, implement still recorded", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, _ := newModelGateServer(t, art, nil, "")
		r, planStage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		implStage := rr.seedStage(r.ID, 1, run.StageStatePending)
		implStage.Type = run.StageTypeImplement
		reviewStage := rr.seedStage(r.ID, 2, run.StageStatePending)
		reviewStage.Type = run.StageTypeReview
		// Review stage exists and the operator override makes the review ladder
		// resolve non-empty, but the implement stage declares NO agent reviewers.
		r.WorkflowSpec = specPlanImplementReviewNoReviewers("")

		w := submitApproval(t, s, planStage.ID, `{"decision":"approve","review_model":"op-review"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if got := countModelResolvedForStage(t, au.appended, "review"); got != 0 {
			t.Errorf("review model_resolved entries = %d, want 0 (no agent reviewers to validate against)", got)
		}
		// The implement entry is unaffected by the review gating.
		if got := countModelResolvedForStage(t, au.appended, "implement"); got != 1 {
			t.Errorf("implement model_resolved entries = %d, want 1", got)
		}
	})
}

// specPlanImplementReview builds a workflow "w" spec with plan + implement +
// review stages, with optional plan/implement/review executor.model pins. Mirrors
// specImplementAgentModel but adds the review stage so the per-stage
// model_resolved emission (#1416) routes a review entry. The implement stage
// declares one agent reviewer so reviewProvidersForRun is non-empty — the
// condition the review model_resolved emit is gated on (#1427), aligning it with
// checkStageModelsAllowed's review-allow-list validate side.
func specPlanImplementReview(planModel, implModel, reviewModel string) []byte {
	pin := func(m string) string {
		if m == "" {
			return ""
		}
		return "\n          model: " + m
	}
	return []byte(`version: "0.3"
workflows:
  w:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code` + pin(planModel) + `
      - id: implement
        type: implement
        executor:
          agent: claude-code` + pin(implModel) + `
        reviewers:
          agents:
            - provider: claudecode
              model: placeholder
          human: 1
      - id: review
        type: review
        executor:
          agent: claude-code` + pin(reviewModel) + `
`)
}

// findModelResolvedEntryForStage returns the single model_resolved ChainAppendParams
// stamped for the given stage type (#1416), so a test can assert BOTH the resolved
// value AND the audit's target StageID (the per-stage keying observability reads).
func findModelResolvedEntryForStage(t *testing.T, appended []audit.ChainAppendParams, stageType string) (audit.ChainAppendParams, modelResolvedPayload) {
	t.Helper()
	var found *audit.ChainAppendParams
	var foundPayload modelResolvedPayload
	for i := range appended {
		e := appended[i]
		if e.Category != CategoryModelResolved {
			continue
		}
		var p modelResolvedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("unmarshal model_resolved payload: %v", err)
		}
		if p.StageType != stageType {
			continue
		}
		if found != nil {
			t.Fatalf("expected exactly one %s model_resolved entry, got more than one", stageType)
		}
		ec := e
		found = &ec
		foundPayload = p
	}
	if found == nil {
		t.Fatalf("expected a %s model_resolved audit entry, got %+v", stageType, appended)
	}
	return *found, foundPayload
}

// TestSubmitApproval_PerStageModelResolutions covers the #1416 plan- and
// review-model operator overrides at the gate (scope-b done-means): a plan-stage
// approve resolves and emits a per-stage model_resolved audit for the implement,
// plan, and review stages — each keyed to its TARGET stage's id and tagged with
// its stage_type — with the operator plan_model/review_model winning their
// ladders. It also covers verification mode 6 (combination): the review model is
// pinned in the spec while the operator overrides plan + implement, and each
// stage resolves independently.
func TestSubmitApproval_PerStageModelResolutions(t *testing.T) {
	t.Run("operator plan_model and review_model win and are keyed per stage", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, _ := newModelGateServer(t, art, nil, "") // fail-open allow-list
		r, planStage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		implStage := rr.seedStage(r.ID, 1, run.StageStatePending)
		implStage.Type = run.StageTypeImplement
		reviewStage := rr.seedStage(r.ID, 2, run.StageStatePending)
		reviewStage.Type = run.StageTypeReview
		r.WorkflowSpec = specPlanImplementReview("", "", "")

		body := `{"decision":"approve","implement_model":"op-impl","plan_model":"op-plan","review_model":"op-review"}`
		w := submitApproval(t, s, planStage.ID, body)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}

		implEntry, implPayload := findModelResolvedEntryForStage(t, au.appended, "implement")
		if implPayload.Value != "op-impl" || implPayload.Source != ModelSourceOperator {
			t.Errorf("implement model_resolved = {%q,%q}, want {op-impl,operator}", implPayload.Value, implPayload.Source)
		}
		if implEntry.StageID == nil || *implEntry.StageID != implStage.ID {
			t.Errorf("implement entry StageID = %v, want the implement stage %v", implEntry.StageID, implStage.ID)
		}

		planEntry, planPayload := findModelResolvedEntryForStage(t, au.appended, "plan")
		if planPayload.Value != "op-plan" || planPayload.Source != ModelSourceOperator {
			t.Errorf("plan model_resolved = {%q,%q}, want {op-plan,operator}", planPayload.Value, planPayload.Source)
		}
		if planEntry.StageID == nil || *planEntry.StageID != planStage.ID {
			t.Errorf("plan entry StageID = %v, want the plan stage %v", planEntry.StageID, planStage.ID)
		}

		reviewEntry, reviewPayload := findModelResolvedEntryForStage(t, au.appended, "review")
		if reviewPayload.Value != "op-review" || reviewPayload.Source != ModelSourceOperator {
			t.Errorf("review model_resolved = {%q,%q}, want {op-review,operator}", reviewPayload.Value, reviewPayload.Source)
		}
		if reviewEntry.StageID == nil || *reviewEntry.StageID != reviewStage.ID {
			t.Errorf("review entry StageID = %v, want the review stage %v", reviewEntry.StageID, reviewStage.ID)
		}
	})

	t.Run("combination: spec-pinned review while operator overrides plan and implement", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, _ := newModelGateServer(t, art, nil, "")
		r, planStage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		implStage := rr.seedStage(r.ID, 1, run.StageStatePending)
		implStage.Type = run.StageTypeImplement
		reviewStage := rr.seedStage(r.ID, 2, run.StageStatePending)
		reviewStage.Type = run.StageTypeReview
		// Review model pinned in the spec; operator overrides only plan + implement.
		r.WorkflowSpec = specPlanImplementReview("", "", "spec-review")

		body := `{"decision":"approve","implement_model":"op-impl","plan_model":"op-plan"}`
		w := submitApproval(t, s, planStage.ID, body)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		_, implPayload := findModelResolvedEntryForStage(t, au.appended, "implement")
		if implPayload.Value != "op-impl" {
			t.Errorf("implement = %q, want op-impl", implPayload.Value)
		}
		_, planPayload := findModelResolvedEntryForStage(t, au.appended, "plan")
		if planPayload.Value != "op-plan" {
			t.Errorf("plan = %q, want op-plan", planPayload.Value)
		}
		// Review resolves to the spec pin, unaffected by the plan/implement overrides.
		_, reviewPayload := findModelResolvedEntryForStage(t, au.appended, "review")
		if reviewPayload.Value != "spec-review" || reviewPayload.Source != ModelSourceSpec {
			t.Errorf("review = {%q,%q}, want {spec-review,spec}", reviewPayload.Value, reviewPayload.Source)
		}
	})

	t.Run("no review stage emits no review entry (byte-identical default)", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, _ := newModelGateServer(t, art, nil, "")
		r, planStage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		implStage := rr.seedStage(r.ID, 1, run.StageStatePending)
		implStage.Type = run.StageTypeImplement
		r.WorkflowSpec = specImplementAgentModel("claude-code", "")

		w := submitApproval(t, s, planStage.ID, `{"decision":"approve","review_model":"op-review"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		for _, e := range au.appended {
			if e.Category != CategoryModelResolved {
				continue
			}
			var p modelResolvedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if p.StageType == "review" {
				t.Errorf("unexpected review model_resolved entry on a workflow with no review stage: %+v", p)
			}
		}
	})
}

// --- Plan/review allow-list parity gate (#1416, slice c) ----------------

// newStageModelGateServer mirrors newModelGateServer but wires the plan and
// review allow-list policies (#1416) so checkStageModelsAllowed is exercisable
// end to end. The implement allow-list is left unset (fail-open) so an approve
// reaches the plan/review check without first tripping the implement gate.
func newStageModelGateServer(t *testing.T, art artifact.Repository, planAllow, reviewAllow AllowedModels) (*Server, *orchestratorRepo, *approvalAuditFake, *fakeApprovalRepo) {
	t.Helper()
	rr := newOrchestratorRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{
		Addr:                "127.0.0.1:0",
		ApprovalRepo:        app,
		RunRepo:             rr,
		AuditRepo:           au,
		Orchestrator:        o,
		ArtifactRepo:        art,
		PlanAllowedModels:   planAllow,
		ReviewAllowedModels: reviewAllow,
	})
	return s, rr, au, app
}

// specPlanImplementReviewers builds a workflow "w" spec whose implement stage
// carries the given reviewer providers (each with a placeholder spec model), so
// reviewProvidersForRun resolves the providers the review_model override is
// validated against (#1416). planModel pins the plan stage executor.model (the
// plan-model spec rung). Empty reviewProviders omits the reviewers block.
func specPlanImplementReviewers(planModel string, reviewProviders ...string) []byte {
	planLine := ""
	if planModel != "" {
		planLine = "\n          model: " + planModel
	}
	reviewers := ""
	if len(reviewProviders) > 0 {
		reviewers = "\n        reviewers:\n          agents:"
		for _, p := range reviewProviders {
			reviewers += "\n            - provider: " + p + "\n              model: placeholder"
		}
		reviewers += "\n          human: 1"
	}
	return []byte(`version: "0.3"
workflows:
  w:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code` + planLine + `
      - id: implement
        type: implement
        executor:
          agent: claude-code` + reviewers + `
`)
}

// TestSubmitApproval_PlanModelGate_Rejected covers verification mode 3 for the
// PLAN model: a resolved plan model absent from PlanAllowedModels is rejected
// 422 plan_model_not_allowed naming the resolved source — for BOTH the spec
// rung (executor.model) and the operator rung (plan_model override). A 422 must
// insert no approval row and leave the stage on the gate.
func TestSubmitApproval_PlanModelGate_Rejected(t *testing.T) {
	planAllow := AllowedModels{"claudecode": {"good-plan": true}}
	tests := []struct {
		name       string
		specPlan   string
		operator   string
		wantSource string
	}{
		{name: "spec source rejected", specPlan: "bad-plan", wantSource: "spec"},
		{name: "operator source rejected", operator: "bad-plan", wantSource: "operator"},
		{
			// Operator override wins the ladder even over a valid spec rung, so an
			// invalid operator value is the rejected source.
			name:     "operator override rejected over a valid spec rung",
			specPlan: "good-plan", operator: "bad-plan", wantSource: "operator",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, au, app := newStageModelGateServer(t, art, planAllow, nil)
			r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
			r.WorkflowSpec = specPlanImplementReviewers(tt.specPlan)

			body := `{"decision":"approve"}`
			if tt.operator != "" {
				body = fmt.Sprintf(`{"decision":"approve","plan_model":%q}`, tt.operator)
			}
			w := submitApproval(t, s, stage.ID, body)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"plan_model_not_allowed"`) {
				t.Errorf("body missing plan_model_not_allowed: %s", w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"model_source":"`+tt.wantSource+`"`) {
				t.Errorf("body missing model_source=%s: %s", tt.wantSource, w.Body.String())
			}
			// PRE-Submit: no approval row, stage unchanged, no model_resolved audit.
			if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
				t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
			}
			if stage.State != run.StageStateAwaitingApproval {
				t.Errorf("stage.State = %q, want awaiting_approval", stage.State)
			}
			for _, e := range au.appended {
				if e.Category == CategoryModelResolved || e.Category == "approval_submitted" {
					t.Errorf("unexpected %s audit entry after a 422", e.Category)
				}
			}
		})
	}
}

// TestSubmitApproval_ReviewModelGate_Rejected covers verification mode 3 for the
// REVIEW model: a resolved review model absent from a reviewer provider's
// allow-set is rejected 422 review_model_not_allowed naming the provider and the
// resolved source. The override is validated against the IMPLEMENT stage's
// reviewer providers (where the post-plan-gate review runs).
func TestSubmitApproval_ReviewModelGate_Rejected(t *testing.T) {
	t.Run("operator review_model rejected for a configured provider", func(t *testing.T) {
		art := newFakeArtifactRepo()
		reviewAllow := AllowedModels{"codex": {"gpt-5.5": true}}
		s, rr, au, app := newStageModelGateServer(t, art, nil, reviewAllow)
		r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		r.WorkflowSpec = specPlanImplementReviewers("", "codex")

		w := submitApproval(t, s, stage.ID, `{"decision":"approve","review_model":"bad-review"}`)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"review_model_not_allowed"`) {
			t.Errorf("body missing review_model_not_allowed: %s", w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"model_source":"operator"`) {
			t.Errorf("body missing model_source=operator: %s", w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"provider":"codex"`) {
			t.Errorf("body missing provider=codex: %s", w.Body.String())
		}
		if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
			t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
		}
		for _, e := range au.appended {
			if e.Category == CategoryModelResolved || e.Category == "approval_submitted" {
				t.Errorf("unexpected %s audit entry after a 422", e.Category)
			}
		}
	})

	t.Run("rejected when ANY of multiple providers omits the model", func(t *testing.T) {
		art := newFakeArtifactRepo()
		// claudecode permits the model; codex does not → the heterogeneous pair
		// rejects because the single override is applied to BOTH reviewers.
		reviewAllow := AllowedModels{
			"claudecode": {"shared-review": true},
			"codex":      {"gpt-5.5": true},
		}
		s, rr, _, _ := newStageModelGateServer(t, art, nil, reviewAllow)
		r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		r.WorkflowSpec = specPlanImplementReviewers("", "claudecode", "codex")

		w := submitApproval(t, s, stage.ID, `{"decision":"approve","review_model":"shared-review"}`)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"provider":"codex"`) {
			t.Errorf("expected rejection naming the codex provider: %s", w.Body.String())
		}
	})
}

// TestSubmitApproval_StageModelsGate_FailOpenUnset covers verification modes 4
// and 5: an UNSET plan/review allow-list accepts any resolved model (fail-open,
// byte-identical to today), and an EMPTY resolution (no pin, no override) skips
// the check entirely even with a configured allow-list — the approve proceeds
// 200 in both cases.
func TestSubmitApproval_StageModelsGate_FailOpenUnset(t *testing.T) {
	t.Run("unset policies accept arbitrary overrides", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, _, app := newStageModelGateServer(t, art, nil, nil) // both unset
		r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		r.WorkflowSpec = specPlanImplementReviewers("", "codex")

		w := submitApproval(t, s, stage.ID, `{"decision":"approve","plan_model":"any-plan","review_model":"any-review"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (fail-open unset policy):\n%s", w.Code, w.Body.String())
		}
		if stage.State != run.StageStateSucceeded {
			t.Errorf("stage.State = %q, want succeeded", stage.State)
		}
		if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 1 {
			t.Errorf("approval rows = %d (err=%v), want 1", len(rows), err)
		}
	})

	t.Run("empty resolution skips the check under a configured allow-list", func(t *testing.T) {
		art := newFakeArtifactRepo()
		// Configured but restrictive policies; with NO plan pin/override and NO
		// review override, both ladders resolve empty so neither check fires.
		planAllow := AllowedModels{"claudecode": {"nothing-matches": true}}
		reviewAllow := AllowedModels{"codex": {"nothing-matches": true}}
		s, rr, _, _ := newStageModelGateServer(t, art, planAllow, reviewAllow)
		r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		r.WorkflowSpec = specPlanImplementReviewers("", "codex") // no plan/review pin

		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (empty resolution skips check):\n%s", w.Code, w.Body.String())
		}
	})

	t.Run("review override with no agent reviewers fails open", func(t *testing.T) {
		art := newFakeArtifactRepo()
		// Restrictive review policy, but the workflow declares NO agent reviewers,
		// so reviewProvidersForRun yields nothing to validate against → fail open.
		reviewAllow := AllowedModels{"codex": {"nothing-matches": true}}
		s, rr, _, _ := newStageModelGateServer(t, art, nil, reviewAllow)
		r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		r.WorkflowSpec = specPlanImplementReviewers("") // implement stage carries no reviewers

		w := submitApproval(t, s, stage.ID, `{"decision":"approve","review_model":"unlisted-review"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (no providers to validate):\n%s", w.Code, w.Body.String())
		}
	})

	t.Run("allowed models proceed", func(t *testing.T) {
		art := newFakeArtifactRepo()
		planAllow := AllowedModels{"claudecode": {"good-plan": true}}
		reviewAllow := AllowedModels{"codex": {"good-review": true}}
		s, rr, _, _ := newStageModelGateServer(t, art, planAllow, reviewAllow)
		r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		r.WorkflowSpec = specPlanImplementReviewers("good-plan", "codex")

		w := submitApproval(t, s, stage.ID, `{"decision":"approve","review_model":"good-review"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (allowed models):\n%s", w.Code, w.Body.String())
		}
	})
}

// TestSubmitApproval_StageModelsGate_GetRunError_FailsOpen pins
// checkStageModelsAllowed's fail-OPEN branch on a RunRepo.GetRun read failure:
// the plan/review check returns true BEFORE any resolution, so the approve
// proceeds rather than 422-ing on a transient read error.
func TestSubmitApproval_StageModelsGate_GetRunError_FailsOpen(t *testing.T) {
	art := newFakeArtifactRepo()
	// Restrictive policies make the test meaningful: it proves the branch
	// short-circuits before the resolve+validate path, not that the allow-list
	// happened to be empty.
	planAllow := AllowedModels{"claudecode": {"nothing": true}}
	reviewAllow := AllowedModels{"codex": {"nothing": true}}
	s, rr, _, _ := newStageModelGateServer(t, art, planAllow, reviewAllow)
	r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
	r.WorkflowSpec = specPlanImplementReviewers("", "codex")

	rr.mu.Lock()
	delete(rr.runs, stage.RunID) // both GetRun calls now return run.ErrNotFound
	rr.mu.Unlock()

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","plan_model":"bad-plan","review_model":"bad-review"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (GetRun failure fails open):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

func TestSubmitApproval_BudgetCheck_OverBudgetWithDecomp_Proceeds(t *testing.T) {
	// Plan is over-budget but includes a decomposition block → proceed (200).
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 20,
		Decomposition: &plan.Decomposition{
			Rationale: "too big",
			SubPlans:  []plan.SubPlanSummary{{Title: "part1", PredictedRuntimeMinutes: 10}},
		},
	}
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (decomposition satisfies budget):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
	// Must not emit plan_violates_budget.
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			t.Errorf("unexpected plan_violates_budget audit entry when decomposition present")
		}
	}
}

func TestSubmitApproval_BudgetCheck_OverBudgetWithOverrideComment_Proceeds(t *testing.T) {
	// Over-budget, no decomposition, but --override-budget in comment → 200 +
	// plan_budget_override_acknowledged audit + orchestrator called.
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 20,
	}
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"lgtm --override-budget"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (override comment):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}

	var foundOverride bool
	for _, e := range au.appended {
		if e.Category == "plan_budget_override_acknowledged" {
			foundOverride = true
		}
		if e.Category == "plan_violates_budget" {
			t.Errorf("unexpected plan_violates_budget when --override-budget present")
		}
	}
	if !foundOverride {
		t.Errorf("expected plan_budget_override_acknowledged audit entry, got %+v", au.appended)
	}
}

func TestSubmitApproval_BudgetCheck_WithinBudget_Proceeds(t *testing.T) {
	// Plan predicts 10 minutes, within 15m default budget → 200, no budget audit.
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 10,
	}
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (within budget):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" || e.Category == "plan_budget_override_acknowledged" {
			t.Errorf("unexpected budget audit entry when within budget: %s", e.Category)
		}
	}
}

// TestSubmitApproval_BudgetCheck_EvidenceVerdictMatchesGate is the #1029
// contract test: across every budget scenario, the plan-review prompt's
// rendered Budget-check verdict must agree with checkPlanBudget's outcome
// at the approval gate. Each case drives the real approval endpoint (the
// gate leg) AND the real evidence-build + prompt-render path (the
// evidence leg) on the same plan artifact, so the two surfaces cannot
// drift apart silently (#618 cross-boundary rule; same drift class as
// #994). In particular: a decomposition with an oversized slice still
// satisfies the gate — the gate checks only presence — so the evidence
// must claim "gate satisfied", never refusal.
func TestSubmitApproval_BudgetCheck_EvidenceVerdictMatchesGate(t *testing.T) {
	// Budget resolves to the 15m backend default (seedRun carries no
	// workflow spec), matching the other budget-check tests.
	cases := []struct {
		name string
		plan *plan.Plan
		// wantRefused: the gate 422s plan_violates_budget AND the rendered
		// verdict says "will be refused".
		wantRefused bool
		// wantDecompSatisfied: the gate proceeds on the decomposition
		// branch AND the rendered verdict says "gate satisfied".
		wantDecompSatisfied bool
	}{
		{
			name: "under",
			plan: &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 10},
		},
		{
			name: "over_decomposed",
			plan: &plan.Plan{
				PlanVersion:             "standard_v1",
				PredictedRuntimeMinutes: 20,
				Decomposition: &plan.Decomposition{
					Rationale: "too big",
					SubPlans: []plan.SubPlanSummary{
						{Title: "part1", PredictedRuntimeMinutes: 10},
						{Title: "part2", PredictedRuntimeMinutes: 10},
					},
				},
			},
			wantDecompSatisfied: true,
		},
		{
			name:        "over_undecomposed",
			plan:        &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 20},
			wantRefused: true,
		},
		{
			name: "over_oversized_slice",
			plan: &plan.Plan{
				PlanVersion:             "standard_v1",
				PredictedRuntimeMinutes: 20,
				Decomposition: &plan.Decomposition{
					Rationale: "too big",
					SubPlans: []plan.SubPlanSummary{
						{Title: "big slice", PredictedRuntimeMinutes: 18},
						{Title: "small slice", PredictedRuntimeMinutes: 4},
					},
				},
			},
			wantDecompSatisfied: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, _, _ := newBudgetCheckServer(t, art)
			r, stage := seedBudgetRun(t, rr, art, tc.plan)

			// Gate leg: drive the real approval endpoint.
			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			gateRefused := w.Code == http.StatusUnprocessableEntity &&
				strings.Contains(w.Body.String(), `"plan_violates_budget"`)
			if gateRefused != tc.wantRefused {
				t.Fatalf("gate refused = %v (status %d), want refused = %v:\n%s",
					gateRefused, w.Code, tc.wantRefused, w.Body.String())
			}
			if !tc.wantRefused && w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (gate proceeds):\n%s", w.Code, w.Body.String())
			}

			// Evidence leg: the same server builds the budget evidence and
			// the prompt package renders it — the path runPlanReviews
			// dispatches to the reviewer.
			ev := s.planBudgetEvidence(context.Background(), r, tc.plan)
			if ev == nil {
				t.Fatal("planBudgetEvidence = nil, want evidence (no spec resolves to the backend default)")
			}
			rendered, err := prompt.Build("plan_review", prompt.Trigger{
				Repo:             r.Repo,
				PlanGateEvidence: &prompt.PlanGateEvidence{BudgetCheck: ev},
			})
			if err != nil {
				t.Fatalf("prompt.Build: %v", err)
			}
			if got := strings.Contains(rendered, "will be refused"); got != tc.wantRefused {
				t.Errorf("rendered verdict claims refusal = %v, gate refused = %v — evidence and gate disagree (#1029):\n%s",
					got, tc.wantRefused, rendered)
			}
			if got := strings.Contains(rendered, "gate satisfied"); got != tc.wantDecompSatisfied {
				t.Errorf("rendered verdict claims gate-satisfied-by-decomposition = %v, want %v:\n%s",
					got, tc.wantDecompSatisfied, rendered)
			}
		})
	}
}

// specBudgetDistinctTimeouts declares DIFFERENT executor timeouts for the
// plan (10m) and implement (30m) stages of workflow "w" (the id
// orchestratorRepo.seedRun uses). Every test built on it also proves the
// #994 stage-type fix: the gate must resolve the IMPLEMENT stage's 30m,
// not the plan stage under approval's 10m.
var specBudgetDistinctTimeouts = []byte(`version: "0.3"
workflows:
  w:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
          timeout: "10m"
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
          timeout: "30m"
        produces:
          - artifact: pull_request
`)

// TestSubmitApproval_BudgetCheck_P95WidensBudget_Approves is the #994
// repro: spec implement budget 30m, one calibration sample of 26 actual
// minutes → resolved budget 26×1.5 = 39m. A plan predicting 35 minutes —
// over the spec floor but under the resolved budget — must be approved
// with no override and no budget audit entries.
func TestSubmitApproval_BudgetCheck_P95WidensBudget_Approves(t *testing.T) {
	t.Run("first use", func(t *testing.T) { checkP95Approval(t, false) })
	t.Run("expired with refresh error", func(t *testing.T) { checkP95Approval(t, true) })
}

func checkP95Approval(t *testing.T, expired bool) {
	t.Helper()
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 35,
	}
	r, stage := seedBudgetRun(t, rr, art, p)
	r.WorkflowSpec = specBudgetDistinctTimeouts
	au.seedAll(runtimeObservedImplementEntry(r.ID, 26))

	if expired {
		now := time.Now()
		s.nowFunc = func() time.Time { return now }
		if got, ok := s.implementCalibrationP95(t.Context(), r.WorkflowID); !ok || got != 26 {
			t.Fatalf("prime = %v, %v", got, ok)
		}
		now = now.Add(implementP95CacheTTL + time.Second)
		au.listAllErr = errors.New("refresh unavailable")
	}

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (35 ≤ resolved 39m budget):\n%s", w.Code, w.Body.String())
	}
	au.mu.Lock()
	scans := au.listAllCalls
	au.mu.Unlock()
	if expired && scans < 2 {
		t.Fatalf("expired approval skipped failed refresh, scans=%d", scans)
	}
	if got := cachedP95(s, r.WorkflowID); !got.ok || got.value != 26 {
		t.Fatalf("approval did not keep complete p95: %+v", got)
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" || e.Category == "plan_budget_override_acknowledged" {
			t.Errorf("unexpected budget audit entry within the resolved budget: %s", e.Category)
		}
	}
}

// TestSubmitApproval_BudgetCheck_OverResolvedBudget_422CarriesResolvedPayload
// asserts the 422 and audit payloads carry the RESOLVED budget (#994):
// budget_minutes is the p95-widened value, budget_source names the winning
// term, and spec_budget_minutes records the raw spec floor. Also asserts
// the plan-review prompt's budget evidence (planBudgetEvidence) cites the
// identical number for the same seeded data — gate, payload, and reviewer
// prompt agree by construction.
func TestSubmitApproval_BudgetCheck_OverResolvedBudget_422CarriesResolvedPayload(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 45, // over the resolved 39m budget
	}
	r, stage := seedBudgetRun(t, rr, art, p)
	r.WorkflowSpec = specBudgetDistinctTimeouts
	au.seedAll(runtimeObservedImplementEntry(r.ID, 26))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}

	var violation *audit.ChainAppendParams
	for i, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			violation = &au.appended[i]
		}
	}
	if violation == nil {
		t.Fatalf("expected plan_violates_budget audit entry, got %+v", au.appended)
	}
	var payload struct {
		PredictedMinutes  int    `json:"predicted_minutes"`
		BudgetMinutes     int    `json:"budget_minutes"`
		BudgetSource      string `json:"budget_source"`
		SpecBudgetMinutes int    `json:"spec_budget_minutes"`
		TimeoutSource     string `json:"timeout_source"`
	}
	if err := json.Unmarshal(violation.Payload, &payload); err != nil {
		t.Fatalf("decode plan_violates_budget payload: %v", err)
	}
	if payload.BudgetMinutes != 39 {
		t.Errorf("budget_minutes = %d, want 39 (p95 26 × 1.5)", payload.BudgetMinutes)
	}
	if payload.BudgetSource != "p95" {
		t.Errorf("budget_source = %q, want p95", payload.BudgetSource)
	}
	if payload.SpecBudgetMinutes != 30 {
		t.Errorf("spec_budget_minutes = %d, want 30", payload.SpecBudgetMinutes)
	}
	if payload.TimeoutSource != "stage_executor_timeout" {
		t.Errorf("timeout_source = %q, want stage_executor_timeout", payload.TimeoutSource)
	}
	// The 422 details mirror the audit payload.
	for _, want := range []string{`"budget_minutes":39`, `"budget_source":"p95"`, `"spec_budget_minutes":30`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("422 body missing %s:\n%s", want, w.Body.String())
		}
	}

	// Cross-surface agreement (#994): the budget evidence runPlanReviews
	// renders into the plan-review prompt must cite the same resolved
	// number the gate just enforced.
	ev := s.planBudgetEvidence(context.Background(), r, p)
	if ev == nil {
		t.Fatal("planBudgetEvidence = nil, want budget evidence")
	}
	if ev.ResolvedBudgetMinutes != payload.BudgetMinutes {
		t.Errorf("prompt evidence budget = %d, gate budget = %d — surfaces disagree",
			ev.ResolvedBudgetMinutes, payload.BudgetMinutes)
	}
	if ev.BudgetSource != payload.BudgetSource {
		t.Errorf("prompt evidence source = %q, gate source = %q", ev.BudgetSource, payload.BudgetSource)
	}
}

// TestSubmitApproval_BudgetCheck_AntiCircularity_PlanTermExcluded proves
// the gate budget ignores the plan's own predicted_runtime_minutes: with
// no calibration data the budget must stay at the 30m spec floor, so a
// prediction of 40 (which the kill cap's predicted×2 term would widen to
// 60m and self-justify) and a pathological 100 both 422 against 30.
func TestSubmitApproval_BudgetCheck_AntiCircularity_PlanTermExcluded(t *testing.T) {
	for _, predicted := range []int{40, 100} {
		t.Run(fmt.Sprintf("predicted_%d", predicted), func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, au, _ := newBudgetCheckServer(t, art)

			p := &plan.Plan{
				PlanVersion:             "standard_v1",
				PredictedRuntimeMinutes: predicted,
			}
			r, stage := seedBudgetRun(t, rr, art, p)
			r.WorkflowSpec = specBudgetDistinctTimeouts
			// No calibration samples seeded: the budget must stay at the
			// spec floor, not predicted×2.

			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (gate must not self-satisfy from the plan term):\n%s",
					w.Code, w.Body.String())
			}
			var found bool
			for _, e := range au.appended {
				if e.Category != "plan_violates_budget" {
					continue
				}
				found = true
				var payload struct {
					BudgetMinutes int    `json:"budget_minutes"`
					BudgetSource  string `json:"budget_source"`
				}
				if err := json.Unmarshal(e.Payload, &payload); err != nil {
					t.Fatalf("decode payload: %v", err)
				}
				if payload.BudgetMinutes != 30 {
					t.Errorf("budget_minutes = %d, want 30 (spec floor)", payload.BudgetMinutes)
				}
				if payload.BudgetSource != "spec" {
					t.Errorf("budget_source = %q, want spec", payload.BudgetSource)
				}
			}
			if !found {
				t.Error("expected plan_violates_budget audit entry")
			}
		})
	}
}

// TestSubmitApproval_BudgetCheck_UsesImplementStageTimeout pins the #994
// stage-type fix in isolation: with distinct plan (10m) and implement
// (30m) executor timeouts and no calibration data, a plan predicting 20
// minutes must be approved — the gate compares against the implement
// stage's 30m, not the 10m of the plan stage under approval (which the
// pre-#994 code resolved via stage.Type).
func TestSubmitApproval_BudgetCheck_UsesImplementStageTimeout(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 20, // over plan-stage 10m, under implement 30m
	}
	r, stage := seedBudgetRun(t, rr, art, p)
	r.WorkflowSpec = specBudgetDistinctTimeouts

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (implement-stage 30m budget governs):\n%s", w.Code, w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			t.Errorf("unexpected plan_violates_budget — gate compared against the wrong stage's timeout")
		}
	}
}

func TestSubmitApproval_BudgetCheck_OverrideRetryAfter422_Succeeds(t *testing.T) {
	// THE #986 regression: over-budget approve → 422 with NO approval row
	// recorded → the documented retry by the SAME subject with
	// --override-budget flows normally through Submit → advanceStage.
	// On pre-#986 code the Submit preceded checkPlanBudget, so the 422
	// left a row behind and this retry dead-ended as a silent duplicate
	// 200 with the stage still parked in awaiting_approval.
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 20, // exceeds 15m default
	}
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if rows, _ := app.ListForStage(context.Background(), stage.ID); len(rows) != 0 {
		t.Fatalf("approval rows after 422 = %d, want 0", len(rows))
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Fatalf("stage.State after 422 = %q, want awaiting_approval", stage.State)
	}

	w = submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"lgtm --override-budget"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("override retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State after override retry = %q, want succeeded", stage.State)
	}
	// The retry is a genuine first insert, not a duplicate.
	if strings.Contains(w.Body.String(), `"duplicate_submission"`) {
		t.Errorf("override retry body labeled duplicate: %s", w.Body.String())
	}
	var foundOverride, foundSubmitted bool
	for _, e := range au.appended {
		switch e.Category {
		case "plan_budget_override_acknowledged":
			foundOverride = true
		case "approval_submitted":
			foundSubmitted = true
		}
	}
	if !foundOverride || !foundSubmitted {
		t.Errorf("audit missing override ack (%v) or approval_submitted (%v): %+v",
			foundOverride, foundSubmitted, au.appended)
	}
}

func TestSubmitApproval_BudgetCheck_DuplicateAfterOverride_LabeledNoGates(t *testing.T) {
	// codex's failing case from the plan review: an over-budget plan
	// approved with --override-budget, then re-submitted by the same
	// subject WITHOUT the override. The duplicate pre-check answers
	// before any gate runs: labeled duplicate 200, no
	// plan_violates_budget, no new audit entries of any kind.
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 20,
	}
	_, stage := seedBudgetRun(t, rr, art, p)

	if w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"lgtm --override-budget"}`); w.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	auditAfterFirst := len(au.appended)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("re-submission status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var got approvalSubmitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.DuplicateSubmission || got.PriorDecision != "approve" || got.PriorSubmittedAt == "" {
		t.Errorf("duplicate labeling = %+v, want duplicate_submission=true prior_decision=approve prior_submitted_at set", got)
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded (unchanged)", stage.State)
	}
	if len(au.appended) != auditAfterFirst {
		t.Errorf("audit entries after duplicate = %d, want %d (no new entries)", len(au.appended), auditAfterFirst)
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			t.Errorf("unexpected plan_violates_budget — the duplicate must run no gates")
		}
	}
}

func TestSubmitApproval_Duplicate_LabeledResponse(t *testing.T) {
	// #986: the duplicate 200 carries duplicate_submission/prior_decision/
	// prior_submitted_at from the EXISTING row (approve-then-reject pins
	// provenance: prior_decision is the first submission's), while the
	// first-submission 200 body omits the keys entirely (additive-only
	// contract for existing clients).
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("first status = %d:\n%s", w.Code, w.Body.String())
	}
	var first map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"duplicate_submission", "prior_decision", "prior_submitted_at"} {
		if _, ok := first[k]; ok {
			t.Errorf("first-submission body must omit %q: %s", k, w.Body.String())
		}
	}

	w = submitApproval(t, s, stage.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("duplicate status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var got approvalSubmitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.DuplicateSubmission {
		t.Errorf("duplicate_submission = false, want true")
	}
	if got.PriorDecision != "approve" {
		t.Errorf("prior_decision = %q, want approve (the existing row's, not the new request's)", got.PriorDecision)
	}
	if got.PriorSubmittedAt == "" {
		t.Errorf("prior_submitted_at empty, want the existing row's timestamp")
	}
	if got.State != string(run.StageStateSucceeded) {
		t.Errorf("State = %q, want succeeded (unchanged by the duplicate)", got.State)
	}
	// The first submit wrote its decision row and one shadow stamp; the
	// duplicate adds no entry and no second stamp.
	assertDecisionThenOneStamp(t, au.appended, "approval_submitted")
}

func TestSubmitApproval_Reject_RejectionCommentInAuditPayload(t *testing.T) {
	// Reject with non-empty comment → approval_submitted payload carries rejection_comment.
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"reject","comment":"plan needs more detail"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var foundSubmitted bool
	for _, e := range au.appended {
		if e.Category != "approval_submitted" {
			continue
		}
		foundSubmitted = true
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("unmarshal audit payload: %v", err)
		}
		got, ok := payload["rejection_comment"]
		if !ok {
			t.Errorf("rejection_comment missing from payload: %v", payload)
		} else if got != "plan needs more detail" {
			t.Errorf("rejection_comment = %v, want 'plan needs more detail'", got)
		}
	}
	if !foundSubmitted {
		t.Errorf("expected approval_submitted audit entry, got %+v", au.appended)
	}
}

// submitApprovalAs posts an approval with an explicit token subject,
// bypassing the muxer (which would run bearerAuth and overwrite the
// injected identity). Mirrors approveRequest in approvals_role_test.go
// but takes the raw JSON body so the #751 test can thread
// approver_github_login.
func submitApprovalAs(t *testing.T, s *Server, stageID uuid.UUID, subject, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/v0/stages/%s/approvals", stageID), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("stage_id", stageID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{Subject: subject}))
	w := httptest.NewRecorder()
	s.handleSubmitApproval(w, req)
	return w
}

// TestSubmitApproval_ApproverGithubLogin_CrossBoundary is the #751
// cross-boundary seam: an MCP-loop approval whose token subject is the
// non-login "brett@local-mcp" but which threads a resolved
// approver_github_login must (a) record the token subject as the audit
// `approver` (provenance) and the resolved login as a SUPPLEMENTARY
// `approver_github_login`, and (b) render the issue-thread status
// footer with the resolved login's `@`-mention — not the token
// subject. It also pins the stop-the-ping guarantee: an approval with
// only the bare token subject (no resolved login) renders the subject
// verbatim inside a code span (#1053) — never an `@`-mention. The seam
// crossed is HTTP body → handler → approval_submitted audit payload →
// notifier footer render.
func TestSubmitApproval_ApproverGithubLogin_CrossBoundary(t *testing.T) {
	const tokenSubject = "brett@local-mcp"

	// (1) Resolved-login path.
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApprovalAs(t, s, stage.ID, tokenSubject,
		`{"decision":"approve","approver_github_login":"kuhlman-labs"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if got := payload["approver"]; got != tokenSubject {
		t.Errorf("audit approver = %v, want %q (provenance must stay the token subject)", got, tokenSubject)
	}
	if got := payload["approver_github_login"]; got != "kuhlman-labs" {
		t.Errorf("audit approver_github_login = %v, want kuhlman-labs", got)
	}

	// Render the footer from the exact audit payload the handler wrote.
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("re-marshal payload: %v", err)
	}
	footer := issuecomment.PlanStatusFooterForAuditPayload(raw)
	if footer != "_Status: approved by @kuhlman-labs · implementing now_" {
		t.Errorf("footer = %q, want @kuhlman-labs mention", footer)
	}

	// (2) Stop-the-ping path: bare token subject, no resolved login.
	s2, _, rr2, au2 := newApprovalServer(t)
	stage2 := rr2.seedStage(run.StageStateAwaitingApproval)

	w2 := submitApprovalAs(t, s2, stage2.ID, tokenSubject, `{"decision":"approve"}`)
	if w2.Code != http.StatusOK {
		t.Fatalf("bare-subject status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	bare := findApprovalSubmittedPayload(t, au2.appended)
	if got := bare["approver"]; got != tokenSubject {
		t.Errorf("bare audit approver = %v, want %q", got, tokenSubject)
	}
	if _, ok := bare["approver_github_login"]; ok {
		t.Errorf("approver_github_login must be omitted when none was sent; payload: %v", bare)
	}
	rawBare, err := json.Marshal(bare)
	if err != nil {
		t.Fatalf("re-marshal bare payload: %v", err)
	}
	if got := issuecomment.PlanStatusFooterForAuditPayload(rawBare); got != "_Status: approved by `brett@local-mcp` · implementing now_" {
		t.Errorf("bare-subject footer = %q, want the verbatim code-span form (no ping, #1053)", got)
	}
}

// TestSubmitApproval_Delegated_FooterNamesRoleAndRule extends the
// wire→handler→audit-payload→render seam (#751 shape) to the ADR-040
// delegated path (#1053): a delegated approval submitted under the
// operator-agent token subject must render the plan-status footer
// naming the role instance AND the delegation rule from the exact
// `approval_submitted` payload the handler wrote — not the anonymous
// "an approver" reduction that motivated the issue.
func TestSubmitApproval_Delegated_FooterNamesRoleAndRule(t *testing.T) {
	s, repo, au, _, _ := newDelegatedApprovalServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})

	// Satisfy clean_dual_approval: every configured verdict is an
	// approve and no concern is open.
	seedReviewEntry(t, au, runID, 1, "plan_review_started",
		planreview.ReviewStartedPayload{ConfiguredAgents: 2})
	seedReviewEntry(t, au, runID, 2, "plan_reviewed",
		planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})
	seedReviewEntry(t, au, runID, 3, "plan_reviewed",
		planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})

	const subject = "operator-agent/operator-role-v0"
	w := submitApprovalAs(t, s, planStage.ID, subject, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if got := payload["approver"]; got != subject {
		t.Errorf("audit approver = %v, want %q", got, subject)
	}
	if got := payload["delegated"]; got != "clean_dual_approval" {
		t.Errorf("audit delegated = %v, want clean_dual_approval", got)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("re-marshal payload: %v", err)
	}
	footer := issuecomment.PlanStatusFooterForAuditPayload(raw)
	want := "_Status: approved by the operator agent (`operator-agent/operator-role-v0`, delegated: `clean_dual_approval`) · implementing now_"
	if footer != want {
		t.Errorf("delegated footer = %q, want %q", footer, want)
	}
}

// findApprovalSubmittedPayload returns the decoded payload of the
// single approval_submitted audit entry, failing the test when absent.
func findApprovalSubmittedPayload(t *testing.T, appended []audit.ChainAppendParams) map[string]any {
	t.Helper()
	for _, e := range appended {
		if e.Category != "approval_submitted" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("unmarshal audit payload: %v", err)
		}
		return payload
	}
	t.Fatalf("expected an approval_submitted audit entry, got %+v", appended)
	return nil
}

// TestSubmitApproval_RecordsAuthMethod pins #1708: the approval_submitted
// audit payload records the acting bearer token's auth_method, so a static
// token's approval records auth_method='static' and an oauth token's
// records 'oauth'.
func TestSubmitApproval_RecordsAuthMethod(t *testing.T) {
	for _, method := range []string{"static", "oauth"} {
		t.Run(method, func(t *testing.T) {
			s, _, rr, au := newApprovalServer(t)
			stage := rr.seedStage(run.StageStateAwaitingApproval)

			req := httptest.NewRequest(http.MethodPost,
				fmt.Sprintf("/v0/stages/%s/approvals", stage.ID),
				strings.NewReader(`{"decision":"approve"}`))
			req.Header.Set("Content-Type", "application/json")
			req.SetPathValue("stage_id", stage.ID.String())
			// A bearer token identity (TokenID set) carrying the auth_method.
			id := Identity{Subject: "github:op", TokenID: "tok-1",
				Scopes: []string{"write:approvals"}, AuthMethod: method}
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
			w := httptest.NewRecorder()
			s.handleSubmitApproval(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}

			payload := findApprovalSubmittedPayload(t, au.appended)
			if payload["auth_method"] != method {
				t.Errorf("auth_method = %v, want %q", payload["auth_method"], method)
			}
		})
	}
}

// TestSubmitApproval_AuthMethodOmittedForSession pins the omitempty
// behavior: a cookie-session identity carries no auth_method, so the
// approval_submitted payload must not include the key (byte-identical to
// pre-#1708 session approvals).
func TestSubmitApproval_AuthMethodOmittedForSession(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	// withAuth injects a cookie-session identity (no AuthMethod).
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["auth_method"]; ok {
		t.Errorf("auth_method must be omitted for a session identity; payload: %v", payload)
	}
}

func TestSubmitApproval_Reject_EmptyComment_NoRejectionCommentInPayload(t *testing.T) {
	// Reject with no comment → approval_submitted payload must not have rejection_comment.
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	for _, e := range au.appended {
		if e.Category != "approval_submitted" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("unmarshal audit payload: %v", err)
		}
		if _, ok := payload["rejection_comment"]; ok {
			t.Errorf("rejection_comment must not appear when comment is empty; payload: %v", payload)
		}
	}
}

func TestSubmitApproval_Reject_DecomposeComment_SetsRejectReason(t *testing.T) {
	// Reject with "--decompose" in comment → approval_submitted payload
	// contains reject_reason=decompose_required.
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	// stage.Type is StageTypePlan (default from seedStage)

	w := submitApproval(t, s, stage.ID, `{"decision":"reject","comment":"please decompose --decompose"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var foundSubmitted bool
	for _, e := range au.appended {
		if e.Category != "approval_submitted" {
			continue
		}
		foundSubmitted = true
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("unmarshal audit payload: %v", err)
		}
		if got, ok := payload["reject_reason"]; !ok || got != "decompose_required" {
			t.Errorf("reject_reason = %v, want decompose_required; payload: %v", got, payload)
		}
	}
	if !foundSubmitted {
		t.Errorf("expected approval_submitted audit entry, got %+v", au.appended)
	}
}

// --- ADR-036 (#875): plan-approval completion gate -------------------------

// specPlanReviewers builds a feature_change workflow whose plan stage declares
// the given reviewers.agent / reviewers.human counts. agent>0 is what arms the
// completion gate; human distinguishes advisory (human>0) from gating (==0).
func specPlanReviewers(agent, human int) []byte {
	return []byte(fmt.Sprintf(`version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: %d
          human: %d
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
`, agent, human))
}

// newPlanReviewGateServer wires the REAL approval handler against an
// orchestratorRepo whose seeded run carries workflowSpec, plus an auditFake
// that replays seeded + appended entries by category (the count read the gate
// performs). Returns the plan stage parked at awaiting_approval.
func newPlanReviewGateServer(t *testing.T, workflowSpec []byte) (*Server, *orchestratorRepo, *auditFake, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	ar := newFakeApprovalRepo()
	au := newAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = workflowSpec
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingApproval)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: ar,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})
	return s, rr, au, planStage
}

// seedReviewAudit appends a review-lifecycle audit entry directly to the fake's
// seeded history so the gate's ListForRunByCategory count reads it back.
func seedReviewAudit(au *auditFake, runID uuid.UUID, category string, ts time.Time) {
	au.mu.Lock()
	defer au.mu.Unlock()
	rid := runID
	au.seeded = append(au.seeded, &audit.Entry{
		Sequence:  int64(len(au.seeded) + 1),
		RunID:     &rid,
		Category:  category,
		Timestamp: ts,
	})
}

func TestSubmitApproval_PlanReviewGate_InFlight_Refused(t *testing.T) {
	// Advisory reviewers (agent:1, human:1): a plan_review_started entry is
	// present but no terminal verdict has landed → refuse with 409
	// agent_review_pending, no approval row, no stage transition.
	s, rr, au, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 1))
	seedReviewAudit(au, stage.RunID, "plan_review_started", time.Now().UTC())

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"agent_review_pending"`) {
		t.Errorf("error code missing: %s", body)
	}
	if !strings.Contains(body, `"landed_terminal":0`) || !strings.Contains(body, `"configured_agents":1`) {
		t.Errorf("body missing landed/configured detail: %s", body)
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage.State = %q, want awaiting_approval (refused before submit)", stage.State)
	}
	// Refused before ApprovalRepo.Submit: no approval_submitted audit row.
	for _, e := range au.appended {
		if e.Category == "approval_submitted" {
			t.Errorf("unexpected approval_submitted audit on a refused approval")
		}
	}
	if len(rr.runs) == 0 { // sanity: run still present
		t.Fatal("run vanished")
	}
}

func TestSubmitApproval_PlanReviewGate_TerminalUnblocks(t *testing.T) {
	// Each terminal review kind independently satisfies the gate (agent:1):
	// once one terminal entry of any kind lands, the approve proceeds.
	for _, terminal := range []string{"plan_reviewed", "plan_review_failed", "plan_review_skipped"} {
		t.Run(terminal, func(t *testing.T) {
			s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 1))
			now := time.Now().UTC()
			seedReviewAudit(au, stage.RunID, "plan_review_started", now)
			seedReviewAudit(au, stage.RunID, terminal, now)

			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if stage.State != run.StageStateSucceeded {
				t.Errorf("stage.State = %q, want succeeded", stage.State)
			}
		})
	}
}

func TestSubmitApproval_PlanReviewGate_MixedTerminalKinds_Unblock(t *testing.T) {
	// Two configured agents (agent:2): a plan_reviewed + a plan_review_failed
	// sum to the configured count and unblock the approval.
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(2, 1))
	now := time.Now().UTC()
	seedReviewAudit(au, stage.RunID, "plan_review_started", now)
	seedReviewAudit(au, stage.RunID, "plan_reviewed", now)
	seedReviewAudit(au, stage.RunID, "plan_review_failed", now)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

func TestSubmitApproval_PlanReviewGate_TwoAgents_OneLanded_StillRefused(t *testing.T) {
	// agent:2 with only ONE terminal entry landed → still in-flight, refuse.
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(2, 1))
	now := time.Now().UTC()
	seedReviewAudit(au, stage.RunID, "plan_review_started", now)
	seedReviewAudit(au, stage.RunID, "plan_reviewed", now)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"landed_terminal":1`) {
		t.Errorf("body should report landed_terminal=1: %s", w.Body.String())
	}
}

func TestSubmitApproval_PlanReviewGate_Backstop_AllowsAndLogs(t *testing.T) {
	// A reviewer that died emitting NO terminal entry: only a plan_review_started
	// entry exists, aged past the backstop bound (Cap × agentCount). The gate
	// allows the approval AND records a plan_review_backstop_elapsed degrade.
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 1))
	// Small Cap so the bound is tiny; the started entry is aged well past it.
	s.cfg.ReviewBudget = planreview.ReviewBudget{Floor: 10 * time.Millisecond, Cap: 50 * time.Millisecond}
	seedReviewAudit(au, stage.RunID, "plan_review_started", time.Now().UTC().Add(-time.Second))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (backstop elapsed):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
	var foundBackstop bool
	for _, e := range au.appended {
		if e.Category == "plan_review_backstop_elapsed" {
			foundBackstop = true
			var payload map[string]any
			if err := json.Unmarshal(e.Payload, &payload); err != nil {
				t.Fatalf("unmarshal backstop payload: %v", err)
			}
			if payload["configured_agents"] != float64(1) || payload["landed_terminal"] != float64(0) {
				t.Errorf("backstop payload counts = %v", payload)
			}
		}
	}
	if !foundBackstop {
		t.Errorf("expected plan_review_backstop_elapsed audit entry, got %+v", au.appended)
	}
}

func TestSubmitApproval_PlanReviewGate_NoAgentReviewer_PassThrough(t *testing.T) {
	// agent:0 → the completion gate never arms; a stray plan_review_started
	// entry does not block. Byte-for-byte the pre-ADR-036 approve path.
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(0, 1))
	seedReviewAudit(au, stage.RunID, "plan_review_started", time.Now().UTC())

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (no agent reviewer):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

func TestSubmitApproval_PlanReviewGate_NotDispatched_PassThrough(t *testing.T) {
	// agent:1 but NO plan_review_started entry → the review was configured but
	// never dispatched; nothing to wait for, the approve proceeds.
	s, _, _, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 1))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (not dispatched):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

func TestSubmitApproval_PlanReviewGate_GatingReviewers_Unaffected(t *testing.T) {
	// Gating reviewers (agent:1, human:0): the gate treats gating identically
	// to advisory — a landed terminal verdict unblocks the approve. The
	// completion gate adds no human>0 special-case, so a properly-sequenced
	// gating run (review lands, then approve) flows through unchanged.
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 0))
	now := time.Now().UTC()
	seedReviewAudit(au, stage.RunID, "plan_review_started", now)
	seedReviewAudit(au, stage.RunID, "plan_reviewed", now)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (gating, review landed):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

// TestSubmitApproval_PlanReviewGate_IdempotentRetryAfterLanding pins the
// load-bearing pre-Submit placement (plan risk #1): an approve refused while
// in-flight inserts NO approval row, so the SAME subject's retry once a
// terminal verdict lands flows normally through Submit → advanceStage and the
// stage reaches succeeded. A post-Submit gate would have inserted a row on the
// first refused attempt, stranding the retry on Inserted=false.
func TestSubmitApproval_PlanReviewGate_IdempotentRetryAfterLanding(t *testing.T) {
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 1))
	now := time.Now().UTC()
	seedReviewAudit(au, stage.RunID, "plan_review_started", now)

	// First attempt: in-flight → refused.
	if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusConflict {
		t.Fatalf("first attempt status = %d, want 409:\n%s", w.Code, w.Body.String())
	}

	// Terminal verdict lands; the same subject retries.
	seedReviewAudit(au, stage.RunID, "plan_reviewed", now)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded after retry", stage.State)
	}
}

// The three tests below pin the fail-OPEN posture of checkPlanReviewSettled's
// error branches (the #875 implement-review gap): every read failure WARN-logs
// and returns true so a transient backend hiccup can never brick the approval
// gate. Each asserts the approve proceeds (200, stage succeeded) despite the
// injected read error, mirroring checkPlanBudget / checkApproverAuthorization.

func TestSubmitApproval_PlanReviewGate_GetRunError_FailsOpen(t *testing.T) {
	// GetRun fails (run row gone) → the gate cannot resolve reviewers, so it
	// fails open and the approve proceeds rather than stranding on a transient
	// read error.
	s, rr, _, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 1))
	rr.mu.Lock()
	delete(rr.runs, stage.RunID) // GetRun now returns run.ErrNotFound
	rr.mu.Unlock()

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (GetRun failure fails open):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

func TestSubmitApproval_PlanReviewGate_StartedListError_FailsOpen(t *testing.T) {
	// The plan_review_started count read fails → fail open, approve proceeds.
	s, _, au, stage := newPlanReviewGateServer(t, specPlanReviewers(1, 1))
	au.listByCategoryErr = errors.New("audit read boom")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (started-list failure fails open):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

func TestSubmitApproval_PlanReviewGate_TerminalListError_FailsOpen(t *testing.T) {
	// plan_review_started reads fine (review dispatched), but the terminal-
	// category count read fails → fail open, approve proceeds. A categoryErrAudit
	// fails ONLY the terminal categories so the started read still returns the
	// seeded dispatch entry, isolating the terminal-list branch.
	rr := newOrchestratorRepo()
	ar := newFakeApprovalRepo()
	au := &categoryErrAudit{
		auditFake: newAuditFake(),
		errFor: map[string]error{
			"plan_reviewed":       errors.New("terminal read boom"),
			"plan_review_failed":  errors.New("terminal read boom"),
			"plan_review_skipped": errors.New("terminal read boom"),
		},
	}
	o := &orchestrator.Orchestrator{Runs: rr}
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specPlanReviewers(1, 1)
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingApproval)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: ar,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})
	seedReviewAudit(au.auditFake, stage.RunID, "plan_review_started", time.Now().UTC())

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (terminal-list failure fails open):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded", stage.State)
	}
}

// --- Scope-cap gate (#983) ---

// newScopeCapServer wires the full approval path against a run whose
// cached workflow spec sets implement-stage max_files_changed (3 via
// specImplementPathConstraints) and whose plan stage carries a plan
// artifact with the given scope.files. Returns every fake so tests can
// assert refused approvals insert NO row (the gate is PRE-Submit).
func newScopeCapServer(t *testing.T, workflowSpec []byte, scopeFiles []plan.ScopeFile) (*Server, *fakeApprovalRepo, *orchestratorRepo, *approvalAuditFake, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	art := newFakeArtifactRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}

	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = workflowSpec
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingApproval)
	if scopeFiles != nil {
		seedBudgetPlanArtifact(t, art, stage.ID, &plan.Plan{
			PlanVersion: "standard_v1",
			Scope:       plan.Scope{Files: scopeFiles},
		})
	}

	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: app,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: art,
	})
	return s, app, rr, au, stage
}

// scopeCapFiles builds an n-entry modify-only scope for the cap fixtures.
// Entry 0 is TEST-shaped (#2660): the shared fixture spec declares
// required_outcomes: tests_added_or_updated, so a scope of nothing but
// non-test .go files is now refused by checkPlanRequiredTests before the
// cap tests can observe the cap gate. The count — the only thing the cap
// arithmetic reads — is unchanged, and a declared test file is what a real
// feature_change plan carries anyway.
func scopeCapFiles(n int) []plan.ScopeFile {
	out := make([]plan.ScopeFile, 0, n)
	for i := 0; i < n; i++ {
		path := fmt.Sprintf("backend/file%d.go", i)
		if i == 0 {
			path = "backend/file0_test.go"
		}
		out = append(out, plan.ScopeFile{
			Path:      path,
			Operation: plan.FileOpModify,
		})
	}
	return out
}

// renameShapedScope is a scope whose DECLARED entry count is over cap but whose
// minimum PHYSICAL count fits it: 2 creates + 2 deletes = 4 declared entries but
// max(2,2)=2 physical files, since git can collapse each declared delete+create
// pair into one rename row. It is the fixture for the case where
// --override-scope-cap legitimately still works (#2415). One create is
// test-shaped so the fixture also clears the required-tests gate (#2660),
// which the shared spec's required_outcomes would otherwise refuse; the
// create/delete counts the physical estimate reads are unchanged.
func renameShapedScope() []plan.ScopeFile {
	return []plan.ScopeFile{
		{Path: "backend/new0.go", Operation: plan.FileOpCreate},
		{Path: "backend/new1_test.go", Operation: plan.FileOpCreate},
		{Path: "backend/old0.go", Operation: plan.FileOpDelete},
		{Path: "backend/old1.go", Operation: plan.FileOpDelete},
	}
}

// TestSubmitApproval_ScopeCap_OverCapPlanAlone_Returns422AndRetryWithOverrideSucceeds
// is the #983 end-to-end gate test, reworked to a RENAME-shaped scope (#2415) so
// the override branch that legitimately succeeds keeps a pin: 4 declared entries
// (2 create + 2 delete) vs cap 3 is over cap BY DECLARED COUNT, so a plain
// approve is refused 422 plan_violates_scope_cap (with min_changed_files in
// details), the refusal appends the audit entry and inserts NO approval row
// (PRE-Submit — the ADR-036 stranded-retry hazard). But the scope's minimum
// PHYSICAL count is 2 (<= cap 3), so an immediate retry with
// --override-scope-cap succeeds, advances the stage, and lands
// plan_scope_cap_override_acknowledged carrying min_changed_files.
func TestSubmitApproval_ScopeCap_OverCapPlanAlone_Returns422AndRetryWithOverrideSucceeds(t *testing.T) {
	s, app, _, au, stage := newScopeCapServer(t, specImplementPathConstraints, renameShapedScope())

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_violates_scope_cap"`) {
		t.Errorf("body missing plan_violates_scope_cap: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"scoped_files":4`) ||
		!strings.Contains(w.Body.String(), `"max_files_changed":3`) {
		t.Errorf("details missing scoped_files/max_files_changed: %s", w.Body.String())
	}
	// The minimum physical count (2) is reported in details unconditionally.
	if !strings.Contains(w.Body.String(), `"min_changed_files":2`) {
		t.Errorf("details missing min_changed_files:2: %s", w.Body.String())
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage.State = %q, want awaiting_approval (refusal must not advance)", stage.State)
	}
	app.mu.Lock()
	rows := len(app.all)
	app.mu.Unlock()
	if rows != 0 {
		t.Fatalf("approval rows = %d, want 0 (PRE-Submit refusal must insert nothing)", rows)
	}
	var foundViolation bool
	for _, e := range au.appended {
		if e.Category == "plan_violates_scope_cap" {
			foundViolation = true
		}
		if e.Category == "approval_submitted" {
			t.Errorf("unexpected approval_submitted audit entry on refusal")
		}
	}
	if !foundViolation {
		t.Errorf("expected plan_violates_scope_cap audit entry, got %+v", au.appended)
	}

	// Immediate retry with the override must flow through Submit normally,
	// because the minimum physical count (2) fits the cap (3).
	w = submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"cap is about to change --override-scope-cap"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("override retry status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage.State = %q, want succeeded after override", stage.State)
	}
	app.mu.Lock()
	rows = len(app.all)
	app.mu.Unlock()
	if rows != 1 {
		t.Errorf("approval rows = %d, want 1 after override retry", rows)
	}
	var ackPayload []byte
	for _, e := range au.appended {
		if e.Category == "plan_scope_cap_override_acknowledged" {
			ackPayload = e.Payload
		}
	}
	if ackPayload == nil {
		t.Fatalf("expected plan_scope_cap_override_acknowledged audit entry, got %+v", au.appended)
	}
	// The acknowledged payload carries min_changed_files and the
	// declared-scope-pre-check-only note (#2415).
	if !strings.Contains(string(ackPayload), `"min_changed_files":2`) {
		t.Errorf("ack payload missing min_changed_files:2: %s", ackPayload)
	}
	if !strings.Contains(string(ackPayload), "declared-scope pre-check only") {
		t.Errorf("ack payload missing the pre-check-only note: %s", ackPayload)
	}
}

// TestSubmitApproval_ScopeCap_OverrideRefusedWhenMinPhysicalOverCap is the
// #2415 refusal test AND the counterfactual vehicle for the new control (the
// `minPhysical > maxFiles` branch in checkPlanScopeCap). The bad state is seeded
// BY CONSTRUCTION — 4 all-modify files against cap 3 is definitionally over BOTH
// the declared and the physical count — so deleting the refusal branch reddens
// on the behavioral assertions (the 422 code, the zero approval rows, the
// unchanged stage state, and the refused-audit entry), not on fixture setup.
// Because the control's effect is COMMITTED STATE (a granted override inserts an
// approval row and advances the stage to succeeded), the test reads that state
// after the call returns rather than stopping at the error code.
func TestSubmitApproval_ScopeCap_OverrideRefusedWhenMinPhysicalOverCap(t *testing.T) {
	s, app, _, au, stage := newScopeCapServer(t, specImplementPathConstraints, scopeCapFiles(4))

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","comment":"force it through --override-scope-cap"}`)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_scope_cap_override_unavailable"`) {
		t.Errorf("body missing plan_scope_cap_override_unavailable: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"min_changed_files":4`) ||
		!strings.Contains(w.Body.String(), `"max_files_changed":3`) {
		t.Errorf("details missing both counts: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "constraints.max_files_changed") {
		t.Errorf("message must name constraints.max_files_changed: %s", w.Body.String())
	}
	// COMMITTED-STATE assertions: the refusal is PRE-insert, so nothing advanced.
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage.State = %q, want awaiting_approval (override refusal must not advance)", stage.State)
	}
	app.mu.Lock()
	rows := len(app.all)
	app.mu.Unlock()
	if rows != 0 {
		t.Fatalf("approval rows = %d, want 0 (override refusal must insert nothing)", rows)
	}
	var foundRefused, foundAck, foundSubmitted bool
	for _, e := range au.appended {
		switch e.Category {
		case "plan_scope_cap_override_refused":
			foundRefused = true
		case "plan_scope_cap_override_acknowledged":
			foundAck = true
		case "approval_submitted":
			foundSubmitted = true
		}
	}
	if !foundRefused {
		t.Errorf("expected plan_scope_cap_override_refused audit entry, got %+v", au.appended)
	}
	if foundAck {
		t.Errorf("must NOT acknowledge the override when the landing is unavailable")
	}
	if foundSubmitted {
		t.Errorf("must NOT record approval_submitted on an override refusal")
	}
}

// TestSubmitApproval_ScopeCap_NoOverrideMinOverCap_MessageWarnsOverrideWontHelp
// covers the no-override, min-physical-over-cap path (#2415): a plain over-cap
// approve still returns plan_violates_scope_cap with min_changed_files in
// details, and — because the minimum physical count already exceeds the cap —
// the message tells the operator up front that --override-scope-cap will be
// refused.
func TestSubmitApproval_ScopeCap_NoOverrideMinOverCap_MessageWarnsOverrideWontHelp(t *testing.T) {
	s, _, _, au, stage := newScopeCapServer(t, specImplementPathConstraints, scopeCapFiles(4))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_violates_scope_cap"`) {
		t.Errorf("body missing plan_violates_scope_cap: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"min_changed_files":4`) {
		t.Errorf("details missing min_changed_files:4: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "override-scope-cap will be refused") {
		t.Errorf("message must warn the override will not help: %s", w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "plan_scope_cap_override_refused" || e.Category == "plan_scope_cap_override_acknowledged" {
			t.Errorf("unexpected override audit entry on a no-override refusal: %s", e.Category)
		}
	}
}

// TestSubmitApproval_ScopeCap_AddScopeFilesPushOverCap_Returns422 covers
// the run-575e6a74 shape: the plan is AT the cap (3/3, precheck clean)
// and the approval-time add_scope_files fold pushes the effective scope
// past it.
func TestSubmitApproval_ScopeCap_AddScopeFilesPushOverCap_Returns422(t *testing.T) {
	s, app, _, _, stage := newScopeCapServer(t, specImplementPathConstraints, scopeCapFiles(3))

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/extra.go"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_violates_scope_cap"`) {
		t.Errorf("body missing plan_violates_scope_cap: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"add_scope_files_count":1`) {
		t.Errorf("details missing add_scope_files_count: %s", w.Body.String())
	}
	app.mu.Lock()
	rows := len(app.all)
	app.mu.Unlock()
	if rows != 0 {
		t.Errorf("approval rows = %d, want 0", rows)
	}
}

// TestSubmitApproval_ScopeCap_AddScopeFilesDedupedAgainstPlan asserts
// the gate counts by exact path the way foldScopePaths dedupes: an
// add_scope_files entry already in the plan scope does not consume
// headroom.
func TestSubmitApproval_ScopeCap_AddScopeFilesDedupedAgainstPlan(t *testing.T) {
	s, _, _, _, stage := newScopeCapServer(t, specImplementPathConstraints, scopeCapFiles(3))

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/file0_test.go"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (duplicate path must not push over cap):\n%s", w.Code, w.Body.String())
	}
}

// TestSubmitApproval_ScopeCap_UnderCap_Proceeds asserts the happy path
// is untouched: under-cap approves flow with no scope-cap audit noise.
func TestSubmitApproval_ScopeCap_UnderCap_Proceeds(t *testing.T) {
	s, _, _, au, stage := newScopeCapServer(t, specImplementPathConstraints, scopeCapFiles(2))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_scope_cap" || e.Category == "plan_scope_cap_override_acknowledged" {
			t.Errorf("unexpected %s audit entry on an under-cap approve", e.Category)
		}
	}
}

// TestSubmitApproval_ScopeCap_NoCapConfigured_Proceeds asserts a
// workflow without max_files_changed never trips the gate regardless
// of scope size.
func TestSubmitApproval_ScopeCap_NoCapConfigured_Proceeds(t *testing.T) {
	specNoCap := []byte(`version: "0.3"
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
          - forbidden_paths:
              - ".github/workflows/**"
`)
	s, _, _, _, stage := newScopeCapServer(t, specNoCap, scopeCapFiles(50))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (no cap configured):\n%s", w.Code, w.Body.String())
	}
}

// TestSubmitApproval_ScopeCap_NoPlanArtifact_FailsOpen asserts the
// fail-open contract: a run with a cap but no readable plan artifact
// skips the check rather than bricking the gate.
func TestSubmitApproval_ScopeCap_NoPlanArtifact_FailsOpen(t *testing.T) {
	s, app, _, au, stage := newScopeCapServer(t, specImplementPathConstraints, nil)

	// #5392: through the handler, the exclusivity gate now fails closed on a
	// plan stage with no plan artifact BEFORE the cap gate is reached (the
	// handler leg below pins that), so the cap gate's own fail-open leg is
	// pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if !s.checkPlanScopeCap(w, req, stage, "", nil, nil) {
		t.Fatalf("checkPlanScopeCap refused with no plan; want fail open:\n%s", w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Errorf("checkPlanScopeCap wrote a response on the fail-open leg: %s", w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_scope_cap" {
			t.Errorf("unexpected plan_violates_scope_cap on fail-open")
		}
	}

	hw := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertExclusivityUnverifiable(t, hw, http.StatusConflict, "no_plan_artifact")
	if rows, _ := app.ListForStage(context.Background(), stage.ID); len(rows) != 0 {
		t.Errorf("approval rows = %d, want 0", len(rows))
	}
}

// --- Add-scope-files single-owner-file gate (#2103) --------------------

// decomposedPlanWithSlices returns an under-budget standard_v1 plan carrying a
// decomposition with one sub-plan per given title, so the add-scope-files gate
// (#2103) sees a positively decomposed plan.
func decomposedPlanWithSlices(titles ...string) *plan.Plan {
	subs := make([]plan.SubPlanSummary, 0, len(titles))
	for _, ti := range titles {
		subs = append(subs, plan.SubPlanSummary{Title: ti, PredictedRuntimeMinutes: 5})
	}
	return &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 5, // under the 15m default budget
		Decomposition: &plan.Decomposition{
			Rationale: "split for size",
			SubPlans:  subs,
		},
	}
}

// TestCheckDecomposedAddScopeFiles_Decomposed_Returns422 asserts the reject
// branch (#2103): add_scope_files on a decomposed plan → 422
// plan_add_scope_files_fans_into_slices, details.slices names every sub-plan,
// NO approval row recorded (the ADR-036 no-row-on-reject invariant), and the
// gate's own audit entry exists while approval_submitted does not.
func TestCheckDecomposedAddScopeFiles_Decomposed_Returns422(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)

	p := decomposedPlanWithSlices("slice-a", "slice-b")
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/internal/pkg/handoff.go"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}

	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "plan_add_scope_files_fans_into_slices" {
		t.Fatalf("code = %q, want plan_add_scope_files_fans_into_slices", env.Error.Code)
	}
	if got, _ := env.Error.Details["slice_count"].(float64); int(got) != 2 {
		t.Errorf("details.slice_count = %v, want 2", env.Error.Details["slice_count"])
	}
	slices, ok := env.Error.Details["slices"].([]any)
	if !ok || len(slices) != 2 {
		t.Fatalf("details.slices = %v, want 2 entries", env.Error.Details["slices"])
	}
	wantTitles := map[string]bool{"slice-a": false, "slice-b": false}
	for _, raw := range slices {
		m, _ := raw.(map[string]any)
		if ti, _ := m["title"].(string); ti != "" {
			if _, want := wantTitles[ti]; want {
				wantTitles[ti] = true
			}
		}
	}
	for ti, seen := range wantTitles {
		if !seen {
			t.Errorf("details.slices missing sub-plan %q", ti)
		}
	}

	// ADR-036 no-row invariant: refused pre-Submit → no approval row.
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0 (refused before insert)", len(rows), err)
	}

	var foundGate bool
	for _, e := range au.appended {
		if e.Category == "plan_add_scope_files_fans_into_slices" {
			foundGate = true
		}
		if e.Category == "approval_submitted" {
			t.Errorf("unexpected approval_submitted audit entry (advance was blocked)")
		}
	}
	if !foundGate {
		t.Errorf("expected plan_add_scope_files_fans_into_slices audit entry, got %+v", au.appended)
	}
}

// TestCheckDecomposedAddScopeFiles_FlatPlan_Proceeds asserts the pass branch:
// add_scope_files on a positively-flat (non-decomposition) plan succeeds
// unchanged, records the approval, and emits no fan-in audit noise.
func TestCheckDecomposedAddScopeFiles_FlatPlan_Proceeds(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)

	p := &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 5}
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/internal/pkg/handoff.go"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (flat-plan add is safe):\n%s", w.Code, w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "plan_add_scope_files_fans_into_slices" {
			t.Errorf("unexpected plan_add_scope_files_fans_into_slices audit on a flat plan")
		}
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 1 {
		t.Errorf("approval rows = %d (err=%v), want 1 (approve recorded)", len(rows), err)
	}
}

// TestCheckDecomposedAddScopeFiles_DecomposedNoAdd_Proceeds asserts the gate
// does not over-fire: a decomposed plan approved WITHOUT add_scope_files flows
// normally (the empty-add short-circuit).
func TestCheckDecomposedAddScopeFiles_DecomposedNoAdd_Proceeds(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := decomposedPlanWithSlices("slice-a", "slice-b")
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (decomposed but no add):\n%s", w.Code, w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "plan_add_scope_files_fans_into_slices" {
			t.Errorf("unexpected plan_add_scope_files_fans_into_slices audit on a no-add approve")
		}
	}
}

// TestCheckDecomposedAddScopeFiles_IndeterminatePlan_FailsClosed asserts the
// fail-CLOSED branch (binding condition 2): when add_scope_files is non-empty
// but the plan cannot be positively confirmed non-decomposed —
// loadApprovedPlanForRun returns (nil, nil) for a run with no plan artifact —
// the approve is REJECTED with 422 (not allowed through), and no approval row
// is recorded.
func TestCheckDecomposedAddScopeFiles_IndeterminatePlan_FailsClosed(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, _, app := newBudgetCheckServer(t, art)

	// Seed a plan-stage run WITHOUT a plan artifact → loadApprovedPlanForRun
	// returns (nil, nil): the decomposition status cannot be positively
	// determined, so a non-empty add_scope_files must fail closed.
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)

	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if s.checkDecomposedAddScopeFiles(w, req, stage, []string{"backend/internal/pkg/handoff.go"}) {
		t.Fatal("checkDecomposedAddScopeFiles admitted the add; want a fail-closed refusal")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (fail closed on indeterminate plan):\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "plan_add_scope_files_fans_into_slices" {
		t.Errorf("code = %q, want plan_add_scope_files_fans_into_slices", env.Error.Code)
	}
	if reason, _ := env.Error.Details["reason"].(string); reason != "plan_indeterminate" {
		t.Errorf("details.reason = %q, want plan_indeterminate", reason)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
	}
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, no_plan_artifact) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/internal/pkg/handoff.go"]}`)
	assertExclusivityUnverifiable(t, hw, http.StatusConflict, "no_plan_artifact")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// TestCheckDecomposedAddScopeFiles_NoArtifactRepo_FailsClosed asserts the
// universal fail-CLOSED guarantee under partial configuration (binding
// condition 2; claude-fable-5's authz-bypass HIGH): when the plan-artifact
// subsystem is unconfigured (ArtifactRepo unset), loadApprovedPlanForRun returns
// (nil, nil) — the plan's decomposition status cannot be POSITIVELY confirmed
// non-decomposed — so a non-empty add_scope_files approve is REFUSED (422) with
// no approval row recorded, rather than passing an unconfirmed add through. This
// closes the fail-open carve-out the earlier revision left. Unreachable in
// production (the artifact repo is always wired); the tightening only affects a
// test/misconfiguration path.
func TestCheckDecomposedAddScopeFiles_NoArtifactRepo_FailsClosed(t *testing.T) {
	rr := newOrchestratorRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	// No ArtifactRepo wired → plan-gating subsystem absent.
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: app,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
	})
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)

	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if s.checkDecomposedAddScopeFiles(w, req, stage, []string{"backend/internal/pkg/handoff.go"}) {
		t.Fatal("checkDecomposedAddScopeFiles admitted the add; want a fail-closed refusal")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (fail closed with no artifact subsystem):\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "plan_add_scope_files_fans_into_slices" {
		t.Errorf("code = %q, want plan_add_scope_files_fans_into_slices", env.Error.Code)
	}
	if reason, _ := env.Error.Details["reason"].(string); reason != "plan_indeterminate" {
		t.Errorf("details.reason = %q, want plan_indeterminate", reason)
	}
	// ADR-036 no-row invariant: refused pre-Submit → no approval row.
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0 (refused before insert)", len(rows), err)
	}
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, artifact_store_unconfigured) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/internal/pkg/handoff.go"]}`)
	assertExclusivityUnverifiable(t, hw, http.StatusServiceUnavailable, "artifact_store_unconfigured")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// TestCheckDecomposedAddScopeFiles_LoadError_FailsClosed exercises the OTHER
// fail-closed sub-branch (the medium/verification + low/untested-path concerns):
// loadApprovedPlanForRun returning err != nil — a genuine repo IO failure, here
// ArtifactRepo.ListForStage erroring — distinct from the (nil, nil) indeterminate
// case. It differs only by a WARN log before the same 422. Asserts the 422
// response, the plan_indeterminate reason, and the no-approval-row invariant.
func TestCheckDecomposedAddScopeFiles_LoadError_FailsClosed(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, _, app := newBudgetCheckServer(t, art)

	// A positively-flat plan is seeded, but the artifact read is then forced to
	// fail so loadApprovedPlanForRun returns err != nil (not (nil, nil)).
	p := &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 5}
	_, stage := seedBudgetRun(t, rr, art, p)
	art.listErr = errors.New("simulated artifact repo IO failure")

	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if s.checkDecomposedAddScopeFiles(w, req, stage, []string{"backend/internal/pkg/handoff.go"}) {
		t.Fatal("checkDecomposedAddScopeFiles admitted the add; want a fail-closed refusal")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (fail closed on plan-load error):\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "plan_add_scope_files_fans_into_slices" {
		t.Errorf("code = %q, want plan_add_scope_files_fans_into_slices", env.Error.Code)
	}
	if reason, _ := env.Error.Details["reason"].(string); reason != "plan_indeterminate" {
		t.Errorf("details.reason = %q, want plan_indeterminate", reason)
	}
	// ADR-036 no-row invariant: refused pre-Submit → no approval row.
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0 (refused before insert)", len(rows), err)
	}
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, artifact_read_failed) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/internal/pkg/handoff.go"]}`)
	assertExclusivityUnverifiable(t, hw, http.StatusInternalServerError, "artifact_read_failed")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// driveAdvanceFor decodes the run_auto_advanced entries from the audit
// fake's appended params, asserting the drive payload shape (#1023).
func driveAdvanceFor(t *testing.T, au *approvalAuditFake) []drive.Advance {
	t.Helper()
	var out []drive.Advance
	for _, e := range au.appended {
		if e.Category != drive.Category {
			continue
		}
		var adv drive.Advance
		if err := json.Unmarshal(e.Payload, &adv); err != nil {
			t.Fatalf("run_auto_advanced payload unmarshal: %v", err)
		}
		out = append(out, adv)
	}
	return out
}

// TestSubmitApproval_Drive_GitHubActions_StampsAutoAdvance pins the
// plan_approved_dispatch stamp (#1023): a plan-gate approval on a
// drive-enabled github_actions run records the auto-advance the
// orchestrator handoff performs.
func TestSubmitApproval_Drive_GitHubActions_StampsAutoAdvance(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.seedRun(&run.Run{ID: stage.RunID, Drive: true, RunnerKind: run.RunnerKindGitHubActions})
	// #3014: the rule now fires only for a run that DECLARES an implement
	// stage, so the implement row is part of the fixture rather than implied.
	rr.seedSiblingStage(stage.RunID, run.StageTypeImplement, run.ExecutorAgent, run.StageStatePending)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	advances := driveAdvanceFor(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %d, want 1 (%+v)", len(advances), advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RulePlanApprovedDispatch {
		t.Errorf("Rule = %q, want plan_approved_dispatch", adv.Rule)
	}
	if adv.Parked {
		t.Error("Parked = true, want false: github_actions dispatch is the auto-advance")
	}
	if adv.To != "implement:dispatched" {
		t.Errorf("To = %q, want implement:dispatched", adv.To)
	}
	if adv.NextAction != nil {
		t.Errorf("NextAction = %+v, want nil", adv.NextAction)
	}
}

// TestSubmitApproval_Drive_Local_ParksWithNextAction pins the
// runner_kind local branch: the backend cannot spawn the host-side
// runner (ADR-024), so the stamp records a park with a ready-to-run
// next action instead of an executed dispatch.
func TestSubmitApproval_Drive_Local_ParksWithNextAction(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.seedRun(&run.Run{ID: stage.RunID, Drive: true, RunnerKind: run.RunnerKindLocal})
	// #3014: see the sibling github_actions test — the implement row is what
	// makes this the feature_change shape the plan_approved_dispatch rule owns.
	rr.seedSiblingStage(stage.RunID, run.StageTypeImplement, run.ExecutorAgent, run.StageStatePending)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	advances := driveAdvanceFor(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %d, want 1 (%+v)", len(advances), advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RulePlanApprovedDispatch {
		t.Errorf("Rule = %q, want plan_approved_dispatch", adv.Rule)
	}
	if !adv.Parked {
		t.Error("Parked = false, want true for runner_kind local")
	}
	// #1912: the parked To string now names the explicit awaiting_host_dispatch
	// state the orchestrator wrote, not the pre-split 'implement:ready'.
	if adv.To != "implement:awaiting_host_dispatch" {
		t.Errorf("To = %q, want implement:awaiting_host_dispatch", adv.To)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "run_implement_stage" {
		t.Fatalf("NextAction = %+v, want action run_implement_stage", adv.NextAction)
	}
}

// --- plan-approved successor resolution (E54.52 / #3014) --------------------

// seedPlanApprovedSuccessorRun wires a drive-enabled run of the given runner
// kind whose plan stage is parked at its gate, and returns the server, the
// audit fake and the plan stage. Callers seed the successor rows themselves so
// each shape is built BY CONSTRUCTION — the RED lands on the payload assertion,
// never on fixture setup.
func seedPlanApprovedSuccessorRun(t *testing.T, runnerKind string) (*Server, *approvalRunRepo, *approvalAuditFake, *run.Stage) {
	t.Helper()
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.seedRun(&run.Run{ID: stage.RunID, Drive: true, RunnerKind: runnerKind})
	return s, rr, au, stage
}

// TestRecordDrivePlanApproved_NoImplementStage_StampsHumanGate is the #3014
// defect itself: a backlog_grooming-shaped run — a plan stage plus a
// HUMAN-executor review gate, no implement stage — approved at its plan gate
// stamps plan_approved_human_gate naming the real review:awaiting_approval
// edge, parked, with NO next action. The second assertion is the issue's own
// acceptance criterion: the string "implement" appears in NEITHER the to edge
// NOR any next_action, because the workflow declares no implement stage.
//
// COUNTERFACTUAL (executed, #3014): deleting the successor switch in
// recordDrivePlanApproved and calling recordDrivePlanApprovedDispatch
// unconditionally turns this RED with
// `Rule = "plan_approved_dispatch", want plan_approved_human_gate` plus
// `To = "implement:awaiting_host_dispatch" names an implement stage the
// workflow does not declare`. Restored byte-identically afterwards.
func TestRecordDrivePlanApproved_NoImplementStage_StampsHumanGate(t *testing.T) {
	s, rr, au, stage := seedPlanApprovedSuccessorRun(t, run.RunnerKindLocal)
	rr.seedSiblingStage(stage.RunID, run.StageTypeReview, run.ExecutorHuman, run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	advances := driveAdvanceFor(t, au)
	if len(advances) != 1 {
		t.Fatalf("run_auto_advanced entries = %d, want 1 (%+v)", len(advances), advances)
	}
	adv := advances[0]
	if adv.Rule != drive.RulePlanApprovedHumanGate {
		t.Errorf("Rule = %q, want plan_approved_human_gate", adv.Rule)
	}
	if adv.From != "plan:approved" || adv.To != "review:awaiting_approval" {
		t.Errorf("edge = %q -> %q, want plan:approved -> review:awaiting_approval", adv.From, adv.To)
	}
	if !adv.Parked {
		t.Error("Parked = false, want true: the run parks at a gate the backend cannot advance")
	}
	if adv.NextAction != nil {
		t.Errorf("NextAction = %+v, want nil: the gate is approved by a human-held credential via the CLI verb, not a host dispatch", adv.NextAction)
	}
	// The issue's acceptance criterion: nothing in the stamp names an
	// implement stage the workflow never declared.
	if strings.Contains(adv.To, "implement") {
		t.Errorf("To = %q names an implement stage the workflow does not declare", adv.To)
	}
	if adv.NextAction != nil && strings.Contains(adv.NextAction.Action, "implement") {
		t.Errorf("NextAction.Action = %q names an implement stage the workflow does not declare", adv.NextAction.Action)
	}
}

// TestRecordDrivePlanApproved_FeatureChangeShape_Unchanged is the founder's
// binding regression guard (approval condition 1): a run that DOES declare an
// implement stage still stamps plan_approved_dispatch exactly as before #3014,
// on BOTH runner kinds — local parks at implement:awaiting_host_dispatch with
// the run_implement_stage next action, github_actions records the executed
// implement:dispatched advance unparked. The fixture carries the human review
// stage TOO, so it proves the implement row WINS over a human review gate
// rather than merely testing a run that has no review stage.
func TestRecordDrivePlanApproved_FeatureChangeShape_Unchanged(t *testing.T) {
	cases := []struct {
		name           string
		runnerKind     string
		wantTo         string
		wantParked     bool
		wantNextAction string
	}{
		{"local", run.RunnerKindLocal, "implement:awaiting_host_dispatch", true, "run_implement_stage"},
		{"github_actions", run.RunnerKindGitHubActions, "implement:dispatched", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, au, stage := seedPlanApprovedSuccessorRun(t, tc.runnerKind)
			rr.seedSiblingStage(stage.RunID, run.StageTypeImplement, run.ExecutorAgent, run.StageStatePending)
			rr.seedSiblingStage(stage.RunID, run.StageTypeReview, run.ExecutorHuman, run.StageStatePending)

			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}

			advances := driveAdvanceFor(t, au)
			if len(advances) != 1 {
				t.Fatalf("run_auto_advanced entries = %d, want 1 (%+v)", len(advances), advances)
			}
			adv := advances[0]
			if adv.Rule != drive.RulePlanApprovedDispatch {
				t.Errorf("Rule = %q, want plan_approved_dispatch (the implement row must win)", adv.Rule)
			}
			if adv.To != tc.wantTo {
				t.Errorf("To = %q, want %q", adv.To, tc.wantTo)
			}
			if adv.Parked != tc.wantParked {
				t.Errorf("Parked = %v, want %v", adv.Parked, tc.wantParked)
			}
			if tc.wantNextAction == "" {
				if adv.NextAction != nil {
					t.Errorf("NextAction = %+v, want nil", adv.NextAction)
				}
			} else if adv.NextAction == nil || adv.NextAction.Action != tc.wantNextAction {
				t.Errorf("NextAction = %+v, want action %q", adv.NextAction, tc.wantNextAction)
			}
		})
	}
}

// TestRecordDrivePlanApproved_NoSuccessor_RecordsNothing pins the third
// resolver outcome: a run whose only stage row is the plan stage declares
// neither an implement stage nor a human review gate, so NOTHING is recorded —
// a rule that cannot name a real edge stays inert rather than synthesizing a
// transition to a stage that does not exist.
//
// COUNTERFACTUAL (executed, #3014): with the successor switch deleted this goes
// RED with `run_auto_advanced entries = [{plan_approved_dispatch plan:approved
// implement:awaiting_host_dispatch ...}], want none`. Restored afterwards.
func TestRecordDrivePlanApproved_NoSuccessor_RecordsNothing(t *testing.T) {
	s, _, au, stage := seedPlanApprovedSuccessorRun(t, run.RunnerKindLocal)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if advances := driveAdvanceFor(t, au); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none on a run declaring no successor stage", advances)
	}
}

// TestRecordDrivePlanApproved_StageListError_FailsOpen pins the degrade
// direction: run.Repository.ListStagesForRun returns (nil, error) on a read
// failure, and the stamp must not go silent because a display-only read broke —
// it keeps today's plan_approved_dispatch behaviour. The fixture seeds a
// HUMAN-review successor that WOULD resolve to plan_approved_human_gate if the
// list were readable, so a passing test cannot be explained by the fixture.
func TestRecordDrivePlanApproved_StageListError_FailsOpen(t *testing.T) {
	s, rr, au, stage := seedPlanApprovedSuccessorRun(t, run.RunnerKindLocal)
	rr.seedSiblingStage(stage.RunID, run.StageTypeReview, run.ExecutorHuman, run.StageStateAwaitingApproval)
	rr.listStagesErr = errors.New("stage store down")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	advances := driveAdvanceFor(t, au)
	if len(advances) != 1 || advances[0].Rule != drive.RulePlanApprovedDispatch {
		t.Fatalf("run_auto_advanced = %+v, want one plan_approved_dispatch entry (fail-open on a stage-list read error)", advances)
	}
}

// TestRecordDrivePlanApproved_EmptyStageList_FailsOpen is the SECOND leg of the
// same fail-open: `listErr != nil || len(stages) == 0` also treats a
// successfully-read but EMPTY list as no-evidence and keeps today's
// plan_approved_dispatch stamp. The error leg above pins the error half; this
// pins the DIRECTION of the length half, which no other fixture reaches because
// every seeded run carries at least its plan row (the branch is defensive — a
// created run never has zero rows — so the fake is given an explicit knob
// rather than the test contorting the fixture).
//
// Like the error leg, the fixture seeds a HUMAN-review successor that WOULD
// resolve to plan_approved_human_gate if the list were visible, so a pass
// cannot be explained by the fixture's own shape.
//
// COUNTERFACTUAL (executed, #3014 fix-up): narrowing the guard to
// `if listErr != nil` turns this RED with `run_auto_advanced = [], want one
// plan_approved_dispatch entry (fail-open on an empty stage list)`. Restored
// byte-identically afterwards.
func TestRecordDrivePlanApproved_EmptyStageList_FailsOpen(t *testing.T) {
	s, rr, au, stage := seedPlanApprovedSuccessorRun(t, run.RunnerKindLocal)
	rr.seedSiblingStage(stage.RunID, run.StageTypeReview, run.ExecutorHuman, run.StageStateAwaitingApproval)
	rr.listStagesEmpty = true

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	advances := driveAdvanceFor(t, au)
	if len(advances) != 1 || advances[0].Rule != drive.RulePlanApprovedDispatch {
		t.Fatalf("run_auto_advanced = %+v, want one plan_approved_dispatch entry (fail-open on an empty stage list)", advances)
	}
}

// TestPlanApprovedSuccessor_Table is the direct unit on the pure resolver, one
// case per outcome including the two orderings that would break a
// first-row-wins implementation.
func TestPlanApprovedSuccessor_Table(t *testing.T) {
	runID := uuid.New()
	stageOf := func(typ run.StageType, kind run.ExecutorKind) *run.Stage {
		return &run.Stage{ID: uuid.New(), RunID: runID, Type: typ, ExecutorKind: kind}
	}
	cases := []struct {
		name   string
		stages []*run.Stage
		want   planSuccessor
	}{
		{"implement_only", []*run.Stage{stageOf(run.StageTypeImplement, run.ExecutorAgent)}, planSuccessorImplement},
		{"implement_after_human_review", []*run.Stage{
			stageOf(run.StageTypeReview, run.ExecutorHuman),
			stageOf(run.StageTypeImplement, run.ExecutorAgent),
		}, planSuccessorImplement},
		{"human_review_only", []*run.Stage{stageOf(run.StageTypeReview, run.ExecutorHuman)}, planSuccessorHumanReviewGate},
		{"agent_review_only", []*run.Stage{stageOf(run.StageTypeReview, run.ExecutorAgent)}, planSuccessorUnknown},
		{"plan_only", []*run.Stage{stageOf(run.StageTypePlan, run.ExecutorAgent)}, planSuccessorUnknown},
		{"nil_entry_skipped", []*run.Stage{nil, stageOf(run.StageTypeReview, run.ExecutorHuman)}, planSuccessorHumanReviewGate},
		{"empty", nil, planSuccessorUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := planApprovedSuccessor(tc.stages); got != tc.want {
				t.Errorf("planApprovedSuccessor = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSubmitApproval_NonDrive_NoAutoAdvanceStamp is the control: the
// same approval on a drive:false run leaves the audit trail exactly
// as before #1023 — no run_auto_advanced entry.
func TestSubmitApproval_NonDrive_NoAutoAdvanceStamp(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.seedRun(&run.Run{ID: stage.RunID, Drive: false, RunnerKind: run.RunnerKindGitHubActions})

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if advances := driveAdvanceFor(t, au); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none on a non-drive run", advances)
	}
}

// TestSubmitApproval_Drive_Reject_NoStamp asserts a rejection never
// stamps plan_approved_dispatch — only an approve is the transition.
func TestSubmitApproval_Drive_Reject_NoStamp(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.seedRun(&run.Run{ID: stage.RunID, Drive: true, RunnerKind: run.RunnerKindGitHubActions})

	w := submitApproval(t, s, stage.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if advances := driveAdvanceFor(t, au); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none on reject", advances)
	}
}

// --- Delegated approval (ADR-040 / #1026) -----------------------------------

// newDelegatedApprovalServer wires the full stack the delegated
// approval path reads: the drive-capable repo (working
// ListStagesForRun), audit + concern fakes for the delegation
// evaluator, the approval repo, and the orchestrator for the
// post-approve dispatch.
func newDelegatedApprovalServer(t *testing.T) (*Server, *driveE2ERepo, *auditFake, *fakeConcernRepo, *fakeApprovalRepo) {
	t.Helper()
	repo := &driveE2ERepo{fakeRepo: newFakeRepo()}
	au := newAuditFake()
	cr := newFakeConcernRepo()
	ar := newFakeApprovalRepo()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    au,
		ConcernRepo:  cr,
		ApprovalRepo: ar,
		Orchestrator: &orchestrator.Orchestrator{Runs: repo},
		ArtifactRepo: newGatedPlanArtifactRepo(repo.GetStage),
	})
	return s, repo, au, cr, ar
}

// decodeErrorEnvelope unmarshals a non-2xx response body.
func decodeErrorEnvelope(t *testing.T, w *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error envelope: %v\n%s", err, w.Body.String())
	}
	return env.Error
}

// delegatedAuditRule extracts the `delegated` payload field from the
// single appended entry of the given category, or "" when absent.
func delegatedAuditRule(t *testing.T, au *auditFake, category string) string {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var match *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == category {
			if match != nil {
				t.Fatalf("more than one %s entry appended", category)
			}
			match = &au.appended[i]
		}
	}
	if match == nil {
		t.Fatalf("no %s entry appended", category)
	}
	var payload struct {
		Delegated string `json:"delegated"`
	}
	if err := json.Unmarshal(match.Payload, &payload); err != nil {
		t.Fatalf("unmarshal %s payload: %v", category, err)
	}
	return payload.Delegated
}

// TestSubmitApproval_Delegated_EndToEnd is the slice's required
// cross-boundary test: a run whose cached workflow spec carries an
// operator_agent block (may_approve: clean_dual_approval) refuses a
// delegated approval while the condition is unmet — naming the exact
// failed predicate, inserting no approval row — and accepts it once
// every reviewer verdict is an approve and no concern is open, stamping
// `delegated: "clean_dual_approval"` into the approval_submitted audit
// payload.
func TestSubmitApproval_Delegated_EndToEnd(t *testing.T) {
	s, repo, au, cr, ar := newDelegatedApprovalServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})

	// Phase 1: no reviewer verdicts yet — refused, predicate named.
	w := submitApproval(t, s, planStage.ID, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	errBody := decodeErrorEnvelope(t, w)
	if errBody.Code != "delegation_condition_unmet" {
		t.Fatalf("code = %q, want delegation_condition_unmet", errBody.Code)
	}
	reason, _ := errBody.Details["unmet_reason"].(string)
	if !strings.Contains(reason, "clean_dual_approval") || !strings.Contains(reason, "0 of 2 reviewer verdicts") {
		t.Errorf("unmet_reason = %q, want the named verdict-count predicate", reason)
	}
	if rows, _ := ar.ListForStage(context.Background(), planStage.ID); len(rows) != 0 {
		t.Fatalf("approval rows = %d after refusal, want 0 (a refused delegation must insert no row)", len(rows))
	}

	// Phase 2: both verdicts in, but a concern is open — still refused.
	seedReviewEntry(t, au, runID, 1, "plan_review_started",
		planreview.ReviewStartedPayload{ConfiguredAgents: 2})
	seedReviewEntry(t, au, runID, 2, "plan_reviewed",
		planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})
	seedReviewEntry(t, au, runID, 3, "plan_reviewed",
		planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})
	openRow := seedConcernRow(t, cr, runID, planStage.ID, "plan", 2, "tighten the integration test")

	w = submitApproval(t, s, planStage.ID, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	errBody = decodeErrorEnvelope(t, w)
	reason, _ = errBody.Details["unmet_reason"].(string)
	if errBody.Code != "delegation_condition_unmet" || !strings.Contains(reason, "1 open concern(s)") {
		t.Errorf("error = %+v, want delegation_condition_unmet on the open concern", errBody)
	}

	// Phase 3: concern resolved — the delegated approval proceeds and
	// the audit payload carries the rule.
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{openRow.ID}, "routed"); err != nil {
		t.Fatalf("MarkAddressedPending: %v", err)
	}
	if _, err := cr.ApplyResolution(context.Background(), openRow.ID, concern.StateAddressed, "confirmed"); err != nil {
		t.Fatalf("ApplyResolution: %v", err)
	}
	w = submitApproval(t, s, planStage.ID, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var got stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != string(run.StageStateSucceeded) {
		t.Errorf("stage state = %q, want succeeded", got.State)
	}
	if rule := delegatedAuditRule(t, au, "approval_submitted"); rule != "clean_dual_approval" {
		t.Errorf("audit delegated = %q, want clean_dual_approval", rule)
	}
}

func assertDelegationPageRefusal(t *testing.T, w *httptest.ResponseRecorder, action, condition, event string) {
	t.Helper()
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	body := decodeErrorEnvelope(t, w)
	reason, _ := body.Details["unmet_reason"].(string)
	if body.Code != "delegation_condition_unmet" || body.Details["action"] != action ||
		body.Details["condition"] != condition || body.Details["page_event"] != event ||
		!strings.Contains(reason, event) || !strings.Contains(reason, "a human must decide") {
		t.Fatalf("error = %+v, want %s (%s) refused for %s", body, action, condition, event)
	}
	actions, _ := body.Details["next_actions"].([]any)
	if len(actions) == 0 || !strings.Contains(fmt.Sprint(actions[0]), "Ask a person to decide") {
		t.Fatalf("next_actions = %v, want the page-event steps", actions)
	}
}

func TestSubmitApproval_Delegated_CrewEscalation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		escalated bool
		human     bool
	}{
		{"open", true, false},
		{"none", false, false},
		{"human", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, au, _, ar := newDelegatedApprovalServer(t)
			runID, stage := startDriveE2ERun(t, s, repo, map[string]any{
				"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
				"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
			})
			// Both reviewers approved, so without the page check the vote would be recorded.
			seedTwoApproveVerdicts(t, au, runID)
			if tc.escalated {
				seedCrewChainEntry(t, au, runID, 4, crewmessage.CategorySent, map[string]any{
					"message": map[string]any{"type": "escalation"},
				})
			}
			if tc.human {
				w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
				if w.Code != http.StatusOK || delegatedAuditRule(t, au, "approval_submitted") != "" {
					t.Fatalf("want human approval, got %d: %s", w.Code, w.Body.String())
				}
				return
			}
			w := submitApproval(t, s, stage.ID, `{"decision":"approve","delegated":true}`)
			if !tc.escalated {
				assertDelegatedApprovalAdmitted(t, w, repo, au, stage)
				return
			}
			assertDelegationPageRefusal(t, w, "approve", "clean_dual_approval", "crew_escalation")
			if rows, err := ar.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
				t.Fatalf("approval rows = %d, err = %v, want no vote", len(rows), err)
			}
			if stage.State != run.StageStateAwaitingApproval || countAudit(au, "approval_submitted") != 0 {
				t.Fatal("refused approval changed the gate or recorded a vote")
			}
		})
	}
}

// delegatedQuorumSpecYAML carries BOTH a delegation contract (v2 autonomy +
// `approve: {mode: auto, when: clean_dual_approval}`, so a delegated:true
// submission passes checkDelegation) AND a forge-neutral approvals block
// requiring 1 distinct human approver on the plan gate (so the #2381
// recorded-but-never-counted / distinct-identity path is exercised). The
// count-only block avoids any forge-predicate resolution on the non-delegated
// approve. The approvals-only gate form is a v1+ feature (v0 requires
// `approvers`), which is why the delegation is the v2 grammar here.
const delegatedQuorumSpecYAML = `version: "2"
workflows:
  feature_change:
    autonomy: high
    actions:
      approve:
        mode: auto
        when: clean_dual_approval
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

// approvalAuditBySubject returns the approval_submitted audit entry + decoded
// payload appended under the given actor subject (the wedge-breaker records TWO
// approval rows under DIFFERENT subjects, so a category-only lookup is
// ambiguous).
func approvalAuditBySubject(t *testing.T, au *auditFake, subject string) (audit.ChainAppendParams, map[string]any) {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	for i := range au.appended {
		e := au.appended[i]
		if e.Category != "approval_submitted" || e.ActorSubject == nil || *e.ActorSubject != subject {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("unmarshal approval payload: %v", err)
		}
		return e, p
	}
	t.Fatalf("no approval_submitted entry for subject %q in %+v", subject, au.appended)
	return audit.ChainAppendParams{}, nil
}

// TestSubmitApproval_DelegatedThenHumanApprove_ReachesQuorum is the #2381
// CROSS-BOUNDARY wedge-breaker: it drives the REAL POST /v0/stages/{id}/approvals
// handler twice against a count-1 quorum gate on the SAME stage — first a
// delegated:true submission under an operator subject, then a plain
// non-delegated approve under that SAME subject — and asserts end to end that
// the delegated vote is recorded under the DISTINCT operator-agent delegated
// identity (so it never occupies the operator's own slot) while the operator's
// later real approve is a FIRST vote that reaches quorum, not a #986 duplicate.
//
// The second assertion is the regression pin: on the pre-fix code the second
// submission returned duplicate_submission with prior_decision approve and the
// gate stayed wedged one short.
func TestSubmitApproval_DelegatedThenHumanApprove_ReachesQuorum(t *testing.T) {
	s, repo, au, _, ar := newDelegatedApprovalServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegatedQuorumSpecYAML,
	})
	// clean_dual_approval MET: two agent approve verdicts, no open concerns.
	seedReviewEntry(t, au, runID, 1, "plan_review_started", planreview.ReviewStartedPayload{ConfiguredAgents: 2})
	seedReviewEntry(t, au, runID, 2, "plan_reviewed", planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})
	seedReviewEntry(t, au, runID, 3, "plan_reviewed", planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})

	const operator = "brett@local-mcp"

	// 1) Delegated approve.
	w := submitApprovalAs(t, s, planStage.ID, operator, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("delegated approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var first approvalSubmitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.DuplicateSubmission {
		t.Fatalf("delegated approve returned duplicate_submission, want a fresh recording")
	}
	if first.State != string(run.StageStateAwaitingApproval) {
		t.Errorf("stage after delegated approve = %q, want still awaiting_approval (a delegated vote never counts)", first.State)
	}
	// The recorded row is under the DISTINCT operator-agent delegated identity,
	// NOT the operator's own subject.
	rows, _ := ar.ListForStage(context.Background(), planStage.ID)
	if len(rows) != 1 || rows[0].ApproverSubject != operatorrole.DelegatedApprovalActorSubject {
		t.Fatalf("after delegated approve, rows = %+v, want exactly one under %q", rows, operatorrole.DelegatedApprovalActorSubject)
	}
	// Its audit row: actor_kind agent, delegated=<rule>, on_behalf_of=<operator>.
	e, payload := approvalAuditBySubject(t, au, operatorrole.DelegatedApprovalActorSubject)
	if e.ActorKind == nil || *e.ActorKind != audit.ActorAgent {
		t.Errorf("delegated approval actor_kind = %v, want agent", e.ActorKind)
	}
	if payload["delegated"] != "clean_dual_approval" {
		t.Errorf("delegated payload = %v, want clean_dual_approval", payload["delegated"])
	}
	if payload["on_behalf_of"] != operator {
		t.Errorf("on_behalf_of = %v, want %q", payload["on_behalf_of"], operator)
	}

	// 2) The SAME operator now casts a plain, non-delegated approve. On the
	// pre-fix code this returned duplicate_submission (the wedge); now it is a
	// first, COUNTING vote that reaches the count-1 quorum and advances the stage.
	w = submitApprovalAs(t, s, planStage.ID, operator, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("human approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var second approvalSubmitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.DuplicateSubmission {
		t.Fatalf("REGRESSION: human approve after a delegated vote returned duplicate_submission (prior_decision %q) — the wedge #2381 fixes", second.PriorDecision)
	}
	if second.State != string(run.StageStateSucceeded) {
		t.Fatalf("stage after human approve = %q, want succeeded (count-1 quorum reached)", second.State)
	}
	// The human's row counts once; the delegated row is excluded. quorum_reached
	// is recorded true on the human's predicate_snapshot.
	_, humanPayload := approvalAuditBySubject(t, au, operator)
	snap, ok := humanPayload["predicate_snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("human approval payload missing predicate_snapshot: %v", humanPayload)
	}
	if ce, _ := snap["count_eligible"].(float64); ce != 1 {
		t.Errorf("count_eligible = %v, want 1 (human counted once, delegated row excluded)", snap["count_eligible"])
	}
	if qr, _ := snap["quorum_reached"].(bool); !qr {
		t.Errorf("quorum_reached = %v, want true", snap["quorum_reached"])
	}
}

// TestSubmitApproval_Delegated_NotConfigured pins fail-closed: a spec
// with NO operator_agent block refuses a delegated approval outright
// with delegation_not_configured, even though a plain human approval of
// the same stage would proceed.
func TestSubmitApproval_Delegated_NotConfigured(t *testing.T) {
	s, repo, _, _, ar := newDelegatedApprovalServer(t)
	_, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": gatedSpecYAML,
	})

	w := submitApproval(t, s, planStage.ID, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if errBody := decodeErrorEnvelope(t, w); errBody.Code != "delegation_not_configured" {
		t.Errorf("code = %q, want delegation_not_configured", errBody.Code)
	}
	if rows, _ := ar.ListForStage(context.Background(), planStage.ID); len(rows) != 0 {
		t.Errorf("approval rows = %d after refusal, want 0", len(rows))
	}
}

// TestSubmitApproval_Delegated_RejectRefused: delegation covers the
// approve verb only — a delegated reject is a contradiction
// (reviewer_reject pages the human) and is a 400 before any
// evaluation.
func TestSubmitApproval_Delegated_RejectRefused(t *testing.T) {
	s, repo, _, _, _ := newDelegatedApprovalServer(t)
	_, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})

	w := submitApproval(t, s, planStage.ID, `{"decision":"reject","delegated":true,"comment":"no"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if errBody := decodeErrorEnvelope(t, w); errBody.Code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", errBody.Code)
	}
}

// TestSubmitApproval_NoDelegatedField_Unchanged pins the opt-in
// contract: without `delegated`, a human approval on a
// delegation-configured spec proceeds exactly as today — no delegation
// evaluation gates it (the condition is UNMET here: no verdicts) and
// the audit payload carries no `delegated` key.
func TestSubmitApproval_NoDelegatedField_Unchanged(t *testing.T) {
	s, repo, au, _, _ := newDelegatedApprovalServer(t)
	_, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
	})

	w := submitApproval(t, s, planStage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category != "approval_submitted" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(e.Payload, &raw); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if _, present := raw["delegated"]; present {
			t.Errorf("delegated key present on a non-delegated approval payload: %s", e.Payload)
		}
		return
	}
	t.Fatal("no approval_submitted entry appended")
}

// TestSubmitApproval_OperatorAgentActorAttribution is the ADR-040 D4
// done-means clause (#1027): a decision taken under an operator-agent
// token and one taken by a human on the SAME run must be
// distinguishable on the audit chain — actor_kind=agent vs user, with
// actor_subject carrying the full token subject in both cases.
// Exercised across the wire → handler → audit-repo seam.
func TestSubmitApproval_OperatorAgentActorAttribution(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	agentStage := rr.seedStage(run.StageStateAwaitingApproval)
	humanStage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	humanStage.RunID = agentStage.RunID
	humanStage.Sequence = 1
	rr.mu.Unlock()

	// Decision by the role instance, via its bearer token.
	url := fmt.Sprintf("/v0/stages/%s/approvals", agentStage.ID)
	req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(`{"decision":"approve"}`))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("stage_id", agentStage.ID.String())
	w := httptest.NewRecorder()
	s.handleSubmitApproval(w, withOperatorAgentAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("agent-token approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// Decision by a human on the same run.
	w = submitApproval(t, s, humanStage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("human approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// The agent-token decision is never shadow-stamped (agent subject); the
	// human decision is followed by exactly one stamp (E82.1 / #3778).
	if len(au.appended) != 3 {
		t.Fatalf("audit entries = %d, want 3 (agent decision, human decision, one shadow stamp)", len(au.appended))
	}
	if au.appended[2].Category != CategoryDelegationShadowEvaluated {
		t.Errorf("third entry category = %q, want the human decision's shadow stamp", au.appended[2].Category)
	}
	agentEntry, humanEntry := au.appended[0], au.appended[1]
	if agentEntry.RunID != humanEntry.RunID {
		t.Fatalf("entries landed on different runs: %s vs %s", agentEntry.RunID, humanEntry.RunID)
	}
	if agentEntry.ActorKind == nil || *agentEntry.ActorKind != audit.ActorAgent {
		t.Errorf("agent-token entry ActorKind = %v, want agent", agentEntry.ActorKind)
	}
	if agentEntry.ActorSubject == nil || *agentEntry.ActorSubject != operatorAgentSubject {
		t.Errorf("agent-token entry ActorSubject = %v, want %q", agentEntry.ActorSubject, operatorAgentSubject)
	}
	if humanEntry.ActorKind == nil || *humanEntry.ActorKind != audit.ActorUser {
		t.Errorf("human entry ActorKind = %v, want user", humanEntry.ActorKind)
	}
	if humanEntry.ActorSubject == nil || *humanEntry.ActorSubject != testOperatorIdentity().Subject {
		t.Errorf("human entry ActorSubject = %v, want %q", humanEntry.ActorSubject, testOperatorIdentity().Subject)
	}
}

// --- Model validity gate (#1339) ---------------------------------------------

// newModelValidityServer mirrors newModelGateServer but injects a snapshot
// oracle and leaves the allow-list empty, so the VALIDITY layer (not the
// allow-list) is what gates. A fresh+ok oracle keyed by "claudecode" exercises
// the layered validity -> policy ordering end to end via the approval path.
func newModelValidityServer(t *testing.T, art artifact.Repository, oracle modeloracle.ModelOracle) (*Server, *orchestratorRepo, *approvalAuditFake, *fakeApprovalRepo) {
	t.Helper()
	rr := newOrchestratorRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: app,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: art,
		ModelOracle:  oracle,
	})
	return s, rr, au, app
}

// reject: a spec executor.model absent from a fresh+ok snapshot is refused 422
// model_invalid at the approval gate with NO approval row and NO model_resolved
// audit (PRE-Submit), proving the validity layer runs before the allow-list.
func TestSubmitApproval_ModelValidity_RejectOnFreshAbsence(t *testing.T) {
	oracle := modeloracle.Static{
		Models: map[string][]string{"claudecode": {"claude-opus-4-8"}},
		Fresh:  true,
	}
	art := newFakeArtifactRepo()
	s, rr, au, app := newModelValidityServer(t, art, oracle)
	r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
	r.WorkflowSpec = specImplementAgentModel("claude-code", "claude-typo-9")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"model_invalid"`) {
		t.Errorf("body missing model_invalid: %s", w.Body.String())
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
	}
	for _, e := range au.appended {
		if e.Category == CategoryModelResolved || e.Category == "approval_submitted" {
			t.Errorf("unexpected %s audit entry after a 422", e.Category)
		}
	}
}

// accept: a spec model present in a fresh+ok snapshot passes the validity layer
// and the (empty) allow-list, approving 200.
func TestSubmitApproval_ModelValidity_AcceptOnFreshPresent(t *testing.T) {
	oracle := modeloracle.Static{
		Models: map[string][]string{"claudecode": {"claude-opus-4-8"}},
		Fresh:  true,
	}
	art := newFakeArtifactRepo()
	s, rr, au, _ := newModelValidityServer(t, art, oracle)
	r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
	r.WorkflowSpec = specImplementAgentModel("claude-code", "claude-opus-4-8")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	_ = au
}

// fail-open-stale: a stale snapshot (Fresh=false) cannot reject the unknown
// model — the approval proceeds to 200.
func TestSubmitApproval_ModelValidity_FailOpenStale(t *testing.T) {
	oracle := modeloracle.Static{
		Models: map[string][]string{"claudecode": {"claude-opus-4-8"}},
		Fresh:  false,
	}
	art := newFakeArtifactRepo()
	s, rr, _, _ := newModelValidityServer(t, art, oracle)
	r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
	r.WorkflowSpec = specImplementAgentModel("claude-code", "claude-typo-9")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (stale → fail open):\n%s", w.Code, w.Body.String())
	}
}

// fail-open-no-snapshot: with no oracle wired (the existing allow-list tests'
// posture) the validity layer is inert — an unknown model is NOT rejected by it.
func TestSubmitApproval_ModelValidity_FailOpenNoOracle(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, _, _ := newModelValidityServer(t, art, nil)
	r, stage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
	r.WorkflowSpec = specImplementAgentModel("claude-code", "anything-goes")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (nil oracle → fail open):\n%s", w.Code, w.Body.String())
	}
}

// --- Deploy stage pre-execution gate (ADR-038 / E23.4 / #1384) ---

// Deploy gate spec fixtures: each isolates one pre-flight constraint kind so a
// behavioral test can assert exactly one branch of checkDeployPreflight. The
// workflow id is "release" throughout.

const deploySpecEnvOnly = `
version: "1.0"
workflows:
  release:
    stages:
      - id: deploy
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
        constraints:
          - allowed_environments: [production, staging]
        produces:
          - artifact: deployment
`

const deploySpecFreezeOnly = `
version: "1.0"
workflows:
  release:
    stages:
      - id: deploy
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
        constraints:
          - change_freeze: true
`

const deploySpecUpstreamReviewMerged = `
version: "1.0"
workflows:
  release:
    stages:
      - id: deploy
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
        constraints:
          - required_upstream: [review_merged]
`

const deploySpecUpstreamCIGreen = `
version: "1.0"
workflows:
  release:
    stages:
      - id: deploy
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
        constraints:
          - required_upstream: [ci_green]
`

const deploySpecNoConstraints = `
version: "1.0"
workflows:
  release:
    stages:
      - id: deploy
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
`

const deploySpecAllConstraints = `
version: "1.0"
workflows:
  release:
    stages:
      - id: deploy
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
        constraints:
          - allowed_environments: [production]
          - change_freeze: true
          - required_upstream: [review_merged]
        produces:
          - artifact: deployment
`

// a non-deploy workflow: used for the fail-closed "deploy stage absent" branch.
const deploySpecNoDeployStage = `
version: "1.0"
workflows:
  release:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
`

// seedDeployRun stands up a deploy stage parked at awaiting_deploy_approval and
// its run (carrying specYAML as the cached workflow spec) on a shared run id.
func seedDeployRun(rr *approvalRunRepo, workflowID, specYAML string) (*run.Stage, *run.Run) {
	return seedDeployRunAtSequence(rr, workflowID, specYAML, 0)
}

// seedDeployRunAtSequence is seedDeployRun generalized over the deploy row's
// Sequence, so a fixture can place the deploy row at a non-zero position (e.g. a
// plan-filtered child whose deploy stage is not first). seedDeployRun delegates
// with seq=0 so its ~30 existing call sites are untouched.
func seedDeployRunAtSequence(rr *approvalRunRepo, workflowID, specYAML string, seq int) (*run.Stage, *run.Run) {
	runID := uuid.New()
	st := &run.Stage{
		ID:               uuid.New(),
		RunID:            runID,
		Sequence:         seq,
		Type:             run.StageTypeDeploy,
		ExecutorKind:     run.ExecutorAgent,
		ExecutorRef:      "deploy",
		State:            run.StageStateAwaitingDeployApproval,
		RequiresApproval: true,
		CreatedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
	}
	rr.mu.Lock()
	rr.stages[st.ID] = st
	rr.mu.Unlock()
	runRow := &run.Run{
		ID:           runID,
		Repo:         "kuhlman-labs/example",
		WorkflowID:   workflowID,
		WorkflowSHA:  "sha",
		WorkflowSpec: []byte(specYAML),
	}
	rr.seedRun(runRow)
	return st, runRow
}

// seedSecondDeployStage seeds a SECOND deploy-stage ROW (at first.Sequence+1) on
// the run that `first` belongs to, so a two-deploy-stage fixture carries BOTH
// rows and the deploy ordinal is well-defined (E23.19 / #2642). `state` lets the
// caller park it at awaiting_deploy_approval (gate tests), awaiting_deployment
// (record-boundary tests), or dispatched (trigger tests). The row is seeded BY
// CONSTRUCTION so a counterfactual RED lands on the behavioral assertion, not on
// a fixture-setup guard.
func seedSecondDeployStage(rr *approvalRunRepo, first *run.Stage, state run.StageState) *run.Stage {
	st := &run.Stage{
		ID:               uuid.New(),
		RunID:            first.RunID,
		Sequence:         first.Sequence + 1,
		Type:             run.StageTypeDeploy,
		ExecutorKind:     run.ExecutorAgent,
		ExecutorRef:      "deploy",
		State:            state,
		RequiresApproval: true,
		CreatedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
	}
	rr.mu.Lock()
	rr.stages[st.ID] = st
	rr.mu.Unlock()
	return st
}

// TestDeployStageForRunStage pins the pure stage-scoped selection helper
// (E23.19 / #2642): a persisted stage ROW resolves to the SPEC deploy stage at
// its DEPLOY ORDINAL, independent of repo row ordering, and every bad state
// (seeded by construction) returns ok=false.
func TestDeployStageForRunStage(t *testing.T) {
	rid := uuid.New()
	twoDeploy := spec.Workflow{Stages: []spec.Stage{
		{ID: "deploy_staging", Type: spec.StageTypeDeploy},
		{ID: "deploy_prod", Type: spec.StageTypeDeploy},
	}}
	depRow := func(seq int) *run.Stage {
		return &run.Stage{ID: uuid.New(), RunID: rid, Sequence: seq, Type: run.StageTypeDeploy}
	}
	row0 := depRow(0)
	row1 := depRow(1)

	// ordinal 0 → first deploy spec stage; ordinal 1 → second.
	if got, ok := deployStageForRunStage(twoDeploy, []*run.Stage{row0, row1}, row0); !ok || got.ID != "deploy_staging" {
		t.Errorf("ordinal 0 → (%q, %v), want (deploy_staging, true)", got.ID, ok)
	}
	if got, ok := deployStageForRunStage(twoDeploy, []*run.Stage{row0, row1}, row1); !ok || got.ID != "deploy_prod" {
		t.Errorf("ordinal 1 → (%q, %v), want (deploy_prod, true)", got.ID, ok)
	}

	// SHUFFLED row order still resolves correctly — proves the helper's own
	// sort-by-Sequence, not the caller's row ordering, is load-bearing.
	if got, ok := deployStageForRunStage(twoDeploy, []*run.Stage{row1, row0}, row1); !ok || got.ID != "deploy_prod" {
		t.Errorf("shuffled rows, ordinal 1 → (%q, %v), want (deploy_prod, true)", got.ID, ok)
	}
	if got, ok := deployStageForRunStage(twoDeploy, []*run.Stage{row1, row0}, row0); !ok || got.ID != "deploy_staging" {
		t.Errorf("shuffled rows, ordinal 0 → (%q, %v), want (deploy_staging, true)", got.ID, ok)
	}

	// PLAN-FILTERED child: the spec's deploy stage is at INDEX 2 (behind a plan
	// and an implement stage), but FilterOutPlanStages drops the plan stage and
	// renumbers densely, so the run carries an implement row (Seq 0) and a deploy
	// row (Seq 1). The deploy ordinal is 0, so the deploy row resolves to the
	// spec's (only) deploy stage — the case an index-keyed lookup gets wrong
	// (Seq 1 would land on the implement spec stage).
	planFiltered := spec.Workflow{Stages: []spec.Stage{
		{ID: "plan", Type: spec.StageTypePlan},
		{ID: "implement", Type: spec.StageTypeImplement},
		{ID: "deploy", Type: spec.StageTypeDeploy},
	}}
	implRow := &run.Stage{ID: uuid.New(), RunID: rid, Sequence: 0, Type: run.StageTypeImplement}
	filteredDeployRow := &run.Stage{ID: uuid.New(), RunID: rid, Sequence: 1, Type: run.StageTypeDeploy}
	if got, ok := deployStageForRunStage(planFiltered, []*run.Stage{implRow, filteredDeployRow}, filteredDeployRow); !ok || got.ID != "deploy" {
		t.Errorf("plan-filtered child → (%q, %v), want (deploy, true)", got.ID, ok)
	}

	// A non-deploy row → ok=false (the guard rejects a non-deploy stage).
	if _, ok := deployStageForRunStage(planFiltered, []*run.Stage{implRow, filteredDeployRow}, implRow); ok {
		t.Error("non-deploy row resolved ok=true, want false")
	}
	// A nil stage → ok=false.
	if _, ok := deployStageForRunStage(twoDeploy, []*run.Stage{row0, row1}, nil); ok {
		t.Error("nil stage resolved ok=true, want false")
	}
	// A row absent from rows → ok=false (row1 is not in the passed slice).
	if _, ok := deployStageForRunStage(twoDeploy, []*run.Stage{row0}, row1); ok {
		t.Error("row absent from rows resolved ok=true, want false")
	}
	// An ordinal beyond the spec's deploy-stage count → ok=false. A
	// single-deploy spec with a second deploy ROW: row1's ordinal (1) has no
	// counterpart, so the caller must fail closed.
	oneDeploy := spec.Workflow{Stages: []spec.Stage{{ID: "deploy", Type: spec.StageTypeDeploy}}}
	if _, ok := deployStageForRunStage(oneDeploy, []*run.Stage{row0, row1}, row1); ok {
		t.Error("ordinal beyond spec deploy count resolved ok=true, want false")
	}
}

// seedStageOnRun adds an extra stage (e.g. a succeeded review stage) to an
// existing run so the review_merged proxy can find it.
func (r *approvalRunRepo) seedStageOnRun(runID uuid.UUID, typ run.StageType, state run.StageState) *run.Stage {
	st := &run.Stage{
		ID:        uuid.New(),
		RunID:     runID,
		Type:      typ,
		State:     state,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	r.mu.Lock()
	r.stages[st.ID] = st
	r.mu.Unlock()
	return st
}

// seedStageOnRunSeq is seedStageOnRun with an explicit Sequence (E48.55 /
// #2328). seedStageOnRun leaves every row at Sequence 0, but the type-ordinal
// resolver sorts by Sequence, so the stage-budget tests seed distinct,
// deliberate sequences to fix the sort order.
func (r *approvalRunRepo) seedStageOnRunSeq(runID uuid.UUID, seq int, typ run.StageType, state run.StageState) *run.Stage {
	st := r.seedStageOnRun(runID, typ, state)
	r.mu.Lock()
	st.Sequence = seq
	r.mu.Unlock()
	return st
}

// countAppendedCategory returns how many entries of the given category the
// approvalAuditFake recorded.
func countAppendedCategory(au *approvalAuditFake, category string) int {
	au.mu.Lock()
	defer au.mu.Unlock()
	n := 0
	for _, p := range au.appended {
		if p.Category == category {
			n++
		}
	}
	return n
}

// assertDeployRefused asserts a 422 with the expected code, a
// deploy_preflight_refused audit, and that the deploy stage did NOT advance
// (still parked at awaiting_deploy_approval — a pre-Submit refusal records no
// approval row).
func assertDeployRefused(t *testing.T, w *httptest.ResponseRecorder, rr *approvalRunRepo, au *approvalAuditFake, stage *run.Stage, wantCode string) {
	t.Helper()
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	body := decodeErrorEnvelope(t, w)
	if body.Code != wantCode {
		t.Errorf("error code = %q, want %q", body.Code, wantCode)
	}
	if got := countAppendedCategory(au, "deploy_preflight_refused"); got != 1 {
		t.Errorf("deploy_preflight_refused audit entries = %d, want 1", got)
	}
	if cur, _ := rr.GetStage(context.Background(), stage.ID); cur.State != run.StageStateAwaitingDeployApproval {
		t.Errorf("deploy stage advanced to %q on a refused approval; want it parked at awaiting_deploy_approval", cur.State)
	}
}

// (a) allowed_environments — a requested env not in the allow-list refuses.
func TestDeployGate_DisallowedEnvironment(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecEnvOnly)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"--environment=qa"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_environment_not_allowed")
}

// (b) allowed_environments — no --environment flag when the constraint is set
// refuses (empty env is not a member).
func TestDeployGate_MissingEnvironment(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecEnvOnly)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"ship it"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_environment_not_allowed")
}

// (c) change_freeze active without --override-freeze refuses.
func TestDeployGate_ChangeFreezeActive(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecFreezeOnly)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"deploy now"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_change_freeze_active")
}

// (d) change_freeze WITH --override-freeze proceeds (no other constraints).
func TestDeployGate_ChangeFreezeOverride_Proceeds(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecFreezeOnly)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"--override-freeze emergency hotfix"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (override-freeze proceeds):\n%s", w.Code, w.Body.String())
	}
	// A deploy approve advances the stage to dispatched, NOT succeeded.
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("deploy stage state = %q, want dispatched", cur.State)
	}
}

// (e) required_upstream review_merged unmet (no PR url) refuses.
func TestDeployGate_RequiredUpstreamReviewMergedUnmet(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecUpstreamReviewMerged)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// (f) required_upstream ci_green unmet (no StageCheckRepo / snapshot) refuses.
func TestDeployGate_RequiredUpstreamCIGreenUnmet(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// (c') change_freeze with --override-freeze as an EMBEDDED substring (not a
// standalone whitespace-delimited token) does NOT override (#1384 safety):
// overriding a freeze is an explicit operator sub-action, so an incidental
// substring inside a larger token must never bypass the gate the way the old
// strings.Contains check did.
func TestDeployGate_ChangeFreezeOverride_EmbeddedSubstringRefuses(t *testing.T) {
	for _, comment := range []string{
		"see runbook --override-freeze-policy for details",
		"absolutely no--override-freeze here",
	} {
		s, _, rr, au := newApprovalServer(t)
		stage, _ := seedDeployRun(rr, "release", deploySpecFreezeOnly)
		body := fmt.Sprintf(`{"decision":"approve","comment":%q}`, comment)
		w := submitApproval(t, s, stage.ID, body)
		assertDeployRefused(t, w, rr, au, stage, "deploy_change_freeze_active")
	}
}

// (f') required_upstream ci_green MET: an aggregate-green REVIEW stage (the
// stage GitHub check_run rows are recorded against, #3489;
// RequiredChecksSnapshot ∩ LatestForStage all passing) proceeds to dispatch.
// This pins the SUCCESS branch of the ci_green pre-flight constraint, the
// counterpart to TestDeployGate_RequiredUpstreamCIGreenUnmet.
func TestDeployGate_RequiredUpstreamCIGreenMet(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs

	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	// The run carries a required-checks snapshot; the review stage's
	// checks all report green, so aggregateCIGreen folds to true.
	runRow.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	reviewStage := rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)
	success := "success"
	scs.byKey[scs.keyFor(reviewStage.ID, "ci/build")] = &stagecheck.Check{
		StageID: reviewStage.ID, Name: "ci/build", Status: "completed", Conclusion: &success,
	}

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (ci_green satisfied):\n%s", w.Code, w.Body.String())
	}
	if got := countAppendedCategory(au, "deploy_preflight_refused"); got != 0 {
		t.Errorf("deploy_preflight_refused entries = %d, want 0 (ci_green met)", got)
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("deploy stage state = %q, want dispatched", cur.State)
	}
}

// TestDeployCIGreen_NilSnapshot_NotSatisfied pins the call-site guard
// narrowing (#2497): deployCIGreen dropped its own `RequiredChecksSnapshot
// == nil` guard and now resolves the nil-snapshot verdict through
// aggregateCIGreen (which returns nil → unsatisfied). A deploy run whose
// evaluated upstream carries a NIL snapshot but has a passing review-stage
// check must still report the ci_green pre-flight signal as NOT satisfied —
// the guard narrowing must not silently flip a fail-closed deploy gate to
// fail-open. The passing check is seeded by construction so the RED (if the
// nil arm were removed) lands on the refusal assertion, not on setup.
func TestDeployCIGreen_NilSnapshot_NotSatisfied(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs

	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	// Deliberately NO RequiredChecksSnapshot on the run (nil — the common
	// local path), yet a green review-stage check is recorded.
	runRow.RequiredChecksSnapshot = nil
	reviewStage := rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)
	success := "success"
	scs.byKey[scs.keyFor(reviewStage.ID, "ci/build")] = &stagecheck.Check{
		StageID: reviewStage.ID, Name: "ci/build", Status: "completed", Conclusion: &success,
	}

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// decodeDeployRefusal reads the 422 body's message and details map so the
// per-branch deploy verdict tests (#3465) can assert on WHICH branch refused.
func decodeDeployRefusal(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	body := decodeErrorEnvelope(t, w)
	return body.Message, body.Details
}

// seedGreenCheck records a completed/success check for name on stageID.
func seedGreenCheck(scs *fakeStageCheckRepo, stageID uuid.UUID, name string) {
	success := "success"
	scs.byKey[scs.keyFor(stageID, name)] = &stagecheck.Check{
		StageID: stageID, Name: name, Status: "completed", Conclusion: &success,
	}
}

// seedFailedCheck records a completed/failure check for name on stageID.
func seedFailedCheck(scs *fakeStageCheckRepo, stageID uuid.UUID, name string) {
	failure := "failure"
	scs.byKey[scs.keyFor(stageID, name)] = &stagecheck.Check{
		StageID: stageID, Name: name, Status: "completed", Conclusion: &failure,
	}
}

// stringsOf converts a decoded JSON []any of strings into []string.
func stringsOf(t *testing.T, v any) []string {
	t.Helper()
	raw, ok := v.([]any)
	if !ok {
		t.Fatalf("details list = %T (%v), want []any", v, v)
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		out = append(out, fmt.Sprint(e))
	}
	return out
}

// Branch (1): upstream_run_id SET but unresolvable → the verdict names
// upstream_unresolvable and keeps required_upstream (#3465).
func TestDeployCIGreen_UpstreamUnresolvable_Verdict(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	s.cfg.StageCheckRepo = newFakeStageCheckRepo()
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	missing := uuid.New()
	deployRun.UpstreamRunID = &missing

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "could not be resolved") {
		t.Errorf("message = %q, want it to name the unresolvable upstream", msg)
	}
	if details["branch"] != "upstream_unresolvable" {
		t.Errorf("details.branch = %v, want upstream_unresolvable", details["branch"])
	}
	if details["required_upstream"] != "ci_green" {
		t.Errorf("details.required_upstream = %v, want ci_green", details["required_upstream"])
	}
}

// Branch (2): a NIL snapshot with a GREEN review-stage check seeded by
// construction → the message names the missing snapshot and #3490, and the
// details discriminate snapshot_absent. This is the counterfactual vehicle
// for the nil-snapshot branch: with it deleted the verdict falls through to
// contexts_pending (aggregateCIGreen nil), which this test rejects.
func TestDeployCIGreen_NilSnapshot_MessageNamesMissingSnapshot(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	runRow.RequiredChecksSnapshot = nil
	reviewStage := rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)
	seedGreenCheck(scs, reviewStage.ID, "ci/build")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "no required-checks snapshot") {
		t.Errorf("message = %q, want it to name the missing snapshot", msg)
	}
	if !strings.Contains(msg, "#3490") {
		t.Errorf("message = %q, want it to point at #3490", msg)
	}
	if details["branch"] != "snapshot_absent" {
		t.Errorf("details.branch = %v, want snapshot_absent", details["branch"])
	}
	if details["snapshot_present"] != false {
		t.Errorf("details.snapshot_present = %v, want false", details["snapshot_present"])
	}
	if details["evaluated_run_id"] != runRow.ID.String() {
		t.Errorf("details.evaluated_run_id = %v, want %s", details["evaluated_run_id"], runRow.ID)
	}
	if details["required_upstream"] != "ci_green" {
		t.Errorf("details.required_upstream = %v, want ci_green", details["required_upstream"])
	}
}

// Branch (3): snapshot PRESENT (so the nil-snapshot branch cannot mask it)
// but StageCheckRepo unwired → stage_checks_unavailable.
func TestDeployCIGreen_StageCheckRepoUnwired_Verdict(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	s.cfg.StageCheckRepo = nil
	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	runRow.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "stage-check store is not wired") {
		t.Errorf("message = %q, want it to name the unwired stage-check store", msg)
	}
	if details["branch"] != "stage_checks_unavailable" {
		t.Errorf("details.branch = %v, want stage_checks_unavailable", details["branch"])
	}
}

// Branch (4): snapshot present, repo wired, an IMPLEMENT stage present but NO
// review stage → no_ci_signal_stage naming the evaluated run (#3489). The
// implement stage is seeded by construction so the RED (if the read reverted
// to findImplementStage) lands on the branch assertion, not on setup.
func TestDeployCIGreen_NoCISignalStage_Verdict(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	s.cfg.StageCheckRepo = newFakeStageCheckRepo()
	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	runRow.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	rr.seedStageOnRun(runRow.ID, run.StageTypeImplement, run.StageStateSucceeded)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "has no review stage") {
		t.Errorf("message = %q, want it to name the missing review stage", msg)
	}
	if details["branch"] != "no_ci_signal_stage" {
		t.Errorf("details.branch = %v, want no_ci_signal_stage", details["branch"])
	}
	if details["evaluated_run_id"] != runRow.ID.String() {
		t.Errorf("details.evaluated_run_id = %v, want %s", details["evaluated_run_id"], runRow.ID)
	}
}

// Branch (5): LatestForStage errors → stage_check_read_failed, and the
// error text stays in the server log, NOT in the 422 body.
func TestDeployCIGreen_CheckReadError_Verdict(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	scs.latestErr = errors.New("pgconn: connection reset by SECRET-HOST")
	s.cfg.StageCheckRepo = scs
	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	runRow.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "checks failed") {
		t.Errorf("message = %q, want it to name the failed check read", msg)
	}
	if details["branch"] != "stage_check_read_failed" {
		t.Errorf("details.branch = %v, want stage_check_read_failed", details["branch"])
	}
	if strings.Contains(w.Body.String(), "SECRET-HOST") {
		t.Errorf("422 body echoes the repository error text:\n%s", w.Body.String())
	}
}

// Branch (7): two required contexts, only one green → contexts_pending
// naming exactly the unreported one.
func TestDeployCIGreen_Pending_MessageNamesContexts(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	runRow.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build", "ci/lint"}}
	reviewStage := rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)
	seedGreenCheck(scs, reviewStage.ID, "ci/build")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "ci/lint") || strings.Contains(msg, "ci/build") {
		t.Errorf("message = %q, want it to name ci/lint and not ci/build", msg)
	}
	if details["branch"] != "contexts_pending" {
		t.Errorf("details.branch = %v, want contexts_pending", details["branch"])
	}
	if details["snapshot_present"] != true {
		t.Errorf("details.snapshot_present = %v, want true", details["snapshot_present"])
	}
	if got := stringsOf(t, details["pending_contexts"]); !reflect.DeepEqual(got, []string{"ci/lint"}) {
		t.Errorf("pending_contexts = %v, want [ci/lint]", got)
	}
	if _, has := details["failed_contexts"]; has {
		t.Errorf("failed_contexts present on a pending verdict: %v", details["failed_contexts"])
	}
}

// Branch (6): a failed required context → contexts_failed naming it.
func TestDeployCIGreen_Failed_MessageNamesContexts(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	runRow.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build", "ci/lint"}}
	reviewStage := rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)
	seedFailedCheck(scs, reviewStage.ID, "ci/build")
	seedGreenCheck(scs, reviewStage.ID, "ci/lint")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "ci/build") || !strings.Contains(msg, "reported failure") {
		t.Errorf("message = %q, want it to name ci/build as failed", msg)
	}
	if details["branch"] != "contexts_failed" {
		t.Errorf("details.branch = %v, want contexts_failed", details["branch"])
	}
	if got := stringsOf(t, details["failed_contexts"]); !reflect.DeepEqual(got, []string{"ci/build"}) {
		t.Errorf("failed_contexts = %v, want [ci/build]", got)
	}
}

// The IMPLEMENT stage is no longer consulted (#3489): a green check recorded
// ONLY on the implement stage, with a review stage present and empty, leaves
// the required context pending. This is the deploy-side counterfactual
// vehicle — with the read reverted to findImplementStage the verdict is
// Satisfied and the 200 fails this test.
func TestDeployCIGreen_CheckOnImplementStageOnly_StaysPending(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, runRow := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	runRow.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	implStage := rr.seedStageOnRunSeq(runRow.ID, 0, run.StageTypeImplement, run.StageStateSucceeded)
	rr.seedStageOnRunSeq(runRow.ID, 1, run.StageTypeReview, run.StageStateSucceeded)
	seedGreenCheck(scs, implStage.ID, "ci/build")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
	msg, details := decodeDeployRefusal(t, w)
	if !strings.Contains(msg, "ci/build") || !strings.Contains(msg, "review stage") {
		t.Errorf("message = %q, want it to name ci/build as pending on the review stage", msg)
	}
	if details["branch"] != "contexts_pending" {
		t.Errorf("details.branch = %v, want contexts_pending (implement-stage rows are not the CI signal)", details["branch"])
	}
	if got := stringsOf(t, details["pending_contexts"]); !reflect.DeepEqual(got, []string{"ci/build"}) {
		t.Errorf("pending_contexts = %v, want [ci/build]", got)
	}
}

// fishhawk_audit_complete is excluded from BOTH buckets, exactly as
// aggregateCIGreen excludes it (#229 / #231): a snapshot listing only it plus
// one green context is satisfied, and one listing it plus an unreported
// context names only the unreported one.
func TestDeployCIGreen_AuditCompleteExcludedFromBuckets(t *testing.T) {
	implID := uuid.New()
	green := &stagecheck.Check{StageID: implID, Name: "ci/build", Status: "completed", Conclusion: ptrString("success")}

	snap := &run.RequiredChecksSnapshot{Contexts: []string{auditCompleteCheckName, "ci/build"}}
	pending, failed := requiredCheckBuckets(snap, []*stagecheck.Check{green})
	if len(pending) != 0 || len(failed) != 0 {
		t.Errorf("buckets = pending %v failed %v, want both empty (audit-complete excluded)", pending, failed)
	}

	snap = &run.RequiredChecksSnapshot{Contexts: []string{auditCompleteCheckName, "ci/lint"}}
	pending, failed = requiredCheckBuckets(snap, nil)
	if !reflect.DeepEqual(pending, []string{"ci/lint"}) || len(failed) != 0 {
		t.Errorf("buckets = pending %v failed %v, want pending [ci/lint] only", pending, failed)
	}
}

// TestRequiredCheckBuckets_AgreesWithAggregate pins that the naming helper
// mirrors aggregateCIGreen's walk: aggregate true ⇔ both buckets empty; nil
// ⇔ pending non-empty and failed empty; false ⇔ failed non-empty. A drift in
// either walk reddens a row here.
func TestRequiredCheckBuckets_AgreesWithAggregate(t *testing.T) {
	implID := uuid.New()
	mk := func(name, status string, conclusion *string) *stagecheck.Check {
		return &stagecheck.Check{StageID: implID, Name: name, Status: status, Conclusion: conclusion}
	}
	success, failure := "success", "failure"
	cases := []struct {
		name        string
		snap        *run.RequiredChecksSnapshot
		checks      []*stagecheck.Check
		wantPending []string
		wantFailed  []string
	}{
		{"nil snapshot", nil, []*stagecheck.Check{mk("ci/build", "completed", &success)}, nil, nil},
		{"all green", &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}},
			[]*stagecheck.Check{mk("ci/build", "completed", &success)}, nil, nil},
		{"unreported", &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}, nil, []string{"ci/build"}, nil},
		{"in progress", &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}},
			[]*stagecheck.Check{mk("ci/build", "in_progress", nil)}, []string{"ci/build"}, nil},
		{"one failed one pending", &run.RequiredChecksSnapshot{Contexts: []string{"ci/build", "ci/lint"}},
			[]*stagecheck.Check{mk("ci/build", "completed", &failure)}, []string{"ci/lint"}, []string{"ci/build"}},
		{"audit-complete only", &run.RequiredChecksSnapshot{Contexts: []string{auditCompleteCheckName}}, nil, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pending, failed := requiredCheckBuckets(tc.snap, tc.checks)
			if !reflect.DeepEqual(pending, tc.wantPending) || !reflect.DeepEqual(failed, tc.wantFailed) {
				t.Fatalf("buckets = pending %v failed %v, want pending %v failed %v", pending, failed, tc.wantPending, tc.wantFailed)
			}
			g := aggregateCIGreen(tc.snap, tc.checks)
			switch {
			case tc.snap == nil:
				if g != nil {
					t.Errorf("aggregate = %v on a nil snapshot, want nil", *g)
				}
			case len(failed) > 0:
				if g == nil || *g {
					t.Errorf("aggregate = %v with failed %v, want false", g, failed)
				}
			case len(pending) > 0:
				if g != nil {
					t.Errorf("aggregate = %v with pending %v, want nil", *g, pending)
				}
			default:
				if g == nil || !*g {
					t.Errorf("aggregate = %v with empty buckets, want true", g)
				}
			}
		})
	}
}

// seedUpstreamRun points a deploy run's UpstreamRunID at a freshly-seeded
// upstream feature_change run (E23.11 / #1417) and returns the upstream run so
// the caller can furnish its ci_green / review_merged state. The deploy run
// itself carries no implement/review stage — the gate must evaluate the
// upstream instead.
func seedUpstreamRun(rr *approvalRunRepo, deployRun *run.Run) *run.Run {
	upstreamID := uuid.New()
	deployRun.UpstreamRunID = &upstreamID
	up := &run.Run{
		ID:          upstreamID,
		Repo:        deployRun.Repo,
		WorkflowID:  "feature_change",
		WorkflowSHA: "upstream-sha",
	}
	rr.seedRun(up)
	return up
}

// CROSS-RUN (E23.11 / #1417): a standalone deploy-only release run with
// upstream_run_id SET evaluates the referenced upstream run's ci_green. The
// deploy run has no review stage of its own; the upstream's review stage
// (the CI-signal stage, #3489) reports green, so the gate proceeds to
// dispatch.
func TestDeployGate_UpstreamCIGreen_CrossRun_Met(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs

	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	up := seedUpstreamRun(rr, deployRun)
	up.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	reviewStage := rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateSucceeded)
	success := "success"
	scs.byKey[scs.keyFor(reviewStage.ID, "ci/build")] = &stagecheck.Check{
		StageID: reviewStage.ID, Name: "ci/build", Status: "completed", Conclusion: &success,
	}

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (upstream ci_green satisfied):\n%s", w.Code, w.Body.String())
	}
	if got := countAppendedCategory(au, "deploy_preflight_refused"); got != 0 {
		t.Errorf("deploy_preflight_refused entries = %d, want 0 (upstream ci_green met)", got)
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("deploy stage state = %q, want dispatched", cur.State)
	}
}

// CROSS-RUN (E23.11 / #1417): an upstream_run_id-SET deploy run evaluates the
// referenced upstream run's review_merged proxy (PR url + succeeded review
// stage), not its own. Both present on the upstream → proceeds to dispatch.
func TestDeployGate_UpstreamReviewMerged_CrossRun_Met(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamReviewMerged)
	up := seedUpstreamRun(rr, deployRun)
	prURL := "https://github.com/kuhlman-labs/example/pull/9"
	up.PullRequestURL = &prURL
	rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateSucceeded)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (upstream review_merged satisfied):\n%s", w.Code, w.Body.String())
	}
	if got := countAppendedCategory(au, "deploy_preflight_refused"); got != 0 {
		t.Errorf("deploy_preflight_refused entries = %d, want 0 (upstream review_merged met)", got)
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("deploy stage state = %q, want dispatched", cur.State)
	}
}

// FAIL-CLOSED mode (a) — upstream_run_id SET but UNRESOLVABLE (GetRun
// not-found): deployEvalRun returns nil → the gate refuses (#1417). The
// reference points at a run that was never seeded.
func TestDeployGate_UpstreamUnresolvable_Refuses(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	missing := uuid.New() // never seeded → GetRun returns ErrNotFound
	deployRun.UpstreamRunID = &missing
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// FAIL-CLOSED mode (b) — upstream resolves but its checks are NOT green: the
// upstream's review-stage check reports failure, so aggregateCIGreen folds
// to false and the gate refuses (#1417).
func TestDeployGate_UpstreamCIGreen_NotGreen_Refuses(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	up := seedUpstreamRun(rr, deployRun)
	up.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	reviewStage := rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateSucceeded)
	failure := "failure"
	scs.byKey[scs.keyFor(reviewStage.ID, "ci/build")] = &stagecheck.Check{
		StageID: reviewStage.ID, Name: "ci/build", Status: "completed", Conclusion: &failure,
	}
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// FAIL-CLOSED mode (c) — upstream resolves but has NO pull_request_url: the
// review_merged proxy's first guard fails and the gate refuses (#1417).
func TestDeployGate_UpstreamReviewMerged_NoPRURL_Refuses(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamReviewMerged)
	up := seedUpstreamRun(rr, deployRun)
	// A succeeded review stage but NO PR url on the upstream.
	rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateSucceeded)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// FAIL-CLOSED mode (d) — upstream resolves and has a PR url but NO succeeded
// review stage: the review_merged proxy's second guard fails and the gate
// refuses (#1417).
func TestDeployGate_UpstreamReviewMerged_NoSucceededReview_Refuses(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamReviewMerged)
	up := seedUpstreamRun(rr, deployRun)
	prURL := "https://github.com/kuhlman-labs/example/pull/11"
	up.PullRequestURL = &prURL
	// A review stage that has NOT succeeded (still awaiting approval).
	rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateAwaitingApproval)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// FAIL-CLOSED mode (e) — WRONG REPO (#1417 review): the upstream resolves and
// is otherwise fully green, but it belongs to a DIFFERENT repo than the deploy
// run. deployEvalRun's provenance guard treats it as unresolved so the gate
// refuses — a release run in repo A must not gate on repo B's CI state.
func TestDeployGate_UpstreamWrongRepo_Refuses(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	up := seedUpstreamRun(rr, deployRun)
	// Make the upstream otherwise-satisfiable so ONLY the repo mismatch refuses.
	up.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	reviewStage := rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateSucceeded)
	success := "success"
	scs.byKey[scs.keyFor(reviewStage.ID, "ci/build")] = &stagecheck.Check{
		StageID: reviewStage.ID, Name: "ci/build", Status: "completed", Conclusion: &success,
	}
	up.Repo = "other-org/other-repo" // cross-repo reference → unresolved → fail closed
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// The upstream is fully green and has the same repository path, but is on the
// other forge or is another GitLab project: unresolved, so the gate refuses.
func TestDeployGate_UpstreamOtherForge_Refuses(t *testing.T) {
	for name, c := range map[string]struct {
		deploy, upstream string
		refused          bool
	}{
		"GitLab deploy, GitHub upstream": {"gitlab:5", "77", true},
		"GitHub deploy, GitLab upstream": {"77", "gitlab:5", true},
		"another GitLab project":         {"gitlab:5", "gitlab:6", true},
		"same GitLab project":            {"gitlab:5", "gitlab:5", false},
		"another App installation":       {"77", "78", false},
		"no reference on either side":    {"", "", false},
		"GitLab upstream by runner kind": {"gitlab:5", "gitlab_ci", true},
		"GitLab deploy by runner kind":   {"gitlab_ci", "gitlab:5", true},
		"both GitLab by runner kind":     {"gitlab_ci", "gitlab_ci", true},
		"GitHub deploy, GitLab runner":   {"", "gitlab_ci", true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, rr, au := newApprovalServer(t)
			scs := newFakeStageCheckRepo()
			s.cfg.StageCheckRepo = scs
			stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
			up := seedUpstreamRun(rr, deployRun)
			for r, ref := range map[*run.Run]string{deployRun: c.deploy, up: c.upstream} {
				switch ref {
				case "": // no reference recorded
				case run.RunnerKindGitLabCI:
					r.RunnerKind = ref
				default:
					r.InstallationRef = &ref
				}
			}
			up.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
			reviewStage := rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateSucceeded)
			success := "success"
			scs.byKey[scs.keyFor(reviewStage.ID, "ci/build")] = &stagecheck.Check{
				StageID: reviewStage.ID, Name: "ci/build", Status: "completed", Conclusion: &success,
			}
			if !c.refused {
				if v := s.deployCIGreenVerdict(context.Background(), deployRun); !v.Satisfied {
					t.Errorf("not satisfied: %s", v.Reason)
				}
				return
			}
			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
		})
	}
}

// FAIL-CLOSED mode (f) — WRONG WORKFLOW (#1417 review): the upstream resolves,
// is same-repo, and is otherwise fully green, but its workflow is NOT
// feature_change. deployEvalRun's provenance guard treats it as unresolved so
// the gate refuses — ci_green on a non-feature_change run is not the signal the
// plan/docs describe.
func TestDeployGate_UpstreamWrongWorkflow_Refuses(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	scs := newFakeStageCheckRepo()
	s.cfg.StageCheckRepo = scs
	stage, deployRun := seedDeployRun(rr, "release", deploySpecUpstreamCIGreen)
	up := seedUpstreamRun(rr, deployRun)
	up.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"ci/build"}}
	reviewStage := rr.seedStageOnRun(up.ID, run.StageTypeReview, run.StageStateSucceeded)
	success := "success"
	scs.byKey[scs.keyFor(reviewStage.ID, "ci/build")] = &stagecheck.Check{
		StageID: reviewStage.ID, Name: "ci/build", Status: "completed", Conclusion: &success,
	}
	up.WorkflowID = "release" // not a feature_change run → unresolved → fail closed
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_upstream_not_satisfied")
}

// (g) all constraints satisfied → happy path proceeds to dispatch.
func TestDeployGate_AllConstraintsSatisfied(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage, runRow := seedDeployRun(rr, "release", deploySpecAllConstraints)
	// Satisfy review_merged: a PR url plus a succeeded review stage.
	prURL := "https://github.com/kuhlman-labs/example/pull/7"
	runRow.PullRequestURL = &prURL
	rr.seedStageOnRun(runRow.ID, run.StageTypeReview, run.StageStateSucceeded)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","comment":"--environment=production --override-freeze"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (all pre-flight satisfied):\n%s", w.Code, w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("deploy stage state = %q, want dispatched", cur.State)
	}
}

// A deploy stage with NO pre-flight constraints passes (nothing to enforce) —
// the fail-closed NUANCE (#1384 condition 1): fail-closed targets the
// can't-evaluate path, not the nothing-declared case.
func TestDeployGate_NoConstraints_Proceeds(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecNoConstraints)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (no constraints to enforce):\n%s", w.Code, w.Body.String())
	}
	if got := countAppendedCategory(au, "deploy_preflight_refused"); got != 0 {
		t.Errorf("deploy_preflight_refused entries = %d, want 0 (nothing refused)", got)
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateDispatched {
		t.Errorf("deploy stage state = %q, want dispatched", cur.State)
	}
}

// FAIL CLOSED (#1384 condition 1): a run whose cached spec does not parse is a
// can't-evaluate branch → 422 deploy_preflight_unevaluable, never a pass.
func TestDeployGate_FailClosed_UnparseableSpec(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", "this: is: not: valid: yaml: ::::")
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_preflight_unevaluable")
}

// FAIL CLOSED: an absent cached spec (legacy run) is a can't-evaluate branch.
func TestDeployGate_FailClosed_AbsentSpec(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, runRow := seedDeployRun(rr, "release", deploySpecEnvOnly)
	runRow.WorkflowSpec = nil // strip the cached spec
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"--environment=production"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_preflight_unevaluable")
}

// FAIL CLOSED: a spec that parses but contains NO deploy stage is a
// can't-evaluate branch.
func TestDeployGate_FailClosed_DeployStageAbsent(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecNoDeployStage)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_preflight_unevaluable")
}

// FAIL CLOSED: the run's workflow id is not present in the cached spec.
func TestDeployGate_FailClosed_WorkflowNotInSpec(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "nonexistent_workflow", deploySpecEnvOnly)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"--environment=production"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_preflight_unevaluable")
}

// FAIL CLOSED: a run-read failure (GetStage succeeds, GetRun returns
// ErrNotFound for an unseeded run) is a can't-evaluate branch.
func TestDeployGate_FailClosed_RunReadFailure(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	// Seed only the stage, NOT the run, so GetStage succeeds but GetRun fails.
	st := &run.Stage{
		ID:               uuid.New(),
		RunID:            uuid.New(),
		Type:             run.StageTypeDeploy,
		ExecutorKind:     run.ExecutorAgent,
		State:            run.StageStateAwaitingDeployApproval,
		RequiresApproval: true,
		CreatedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
	}
	rr.mu.Lock()
	rr.stages[st.ID] = st
	rr.mu.Unlock()
	w := submitApproval(t, s, st.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, st, "deploy_preflight_unevaluable")
}

// FAIL CLOSED: an unrecognized required_upstream token denies. The
// workflow-v1 schema enum-validates required_upstream, so such a token is
// rejected at the spec-parse layer (deploy_preflight_unevaluable) — still a
// fail-closed refusal, never a pass. The default arm of checkDeployPreflight's
// required_upstream switch is the belt-and-suspenders backstop for the same
// case should the schema ever loosen.
func TestDeployGate_FailClosed_UnknownUpstreamToken(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	const spec = `
version: "1.0"
workflows:
  release:
    stages:
      - id: deploy
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
        constraints:
          - required_upstream: [some_unknown_signal]
`
	stage, _ := seedDeployRun(rr, "release", spec)
	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertDeployRefused(t, w, rr, au, stage, "deploy_preflight_unevaluable")
}

// FAIL CLOSED: nil RunRepo is a defensive can't-evaluate branch. It is
// unreachable via handleSubmitApproval (an earlier guard returns 503), so it
// is exercised by calling checkDeployPreflight directly.
func TestDeployGate_FailClosed_NilRunRepo(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: newApprovalAuditFake()})
	stage := &run.Stage{ID: uuid.New(), RunID: uuid.New(), Type: run.StageTypeDeploy}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	w := httptest.NewRecorder()
	if s.checkDeployPreflight(w, withAuth(req), stage, "") {
		t.Fatal("checkDeployPreflight passed with a nil RunRepo; it must fail closed")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", w.Code)
	}
	if body := decodeErrorEnvelope(t, w); body.Code != "deploy_preflight_unevaluable" {
		t.Errorf("error code = %q, want deploy_preflight_unevaluable", body.Code)
	}
}

// FAIL CLOSED: the reason-dispatch helper's default arm. resolveDeploySpecStage
// returns only the six enumerated reasons today, so this branch is unreachable
// through the real resolver — it is defensive hardening for a future reason
// constant added without a matching case (#2642 fix-up). Because the branch
// cannot be reached via checkDeployPreflight without a resolver seam, the helper
// is exercised directly with an out-of-range reason value: it must WRITE a 422
// deploy_preflight_unevaluable refusal and return true (refuse), never fall
// through to constraint collection. Deleting the default arm stops the helper
// compiling (missing return), so this test — and the whole package — go red.
func TestDeployGate_FailClosed_UnknownResolveReason(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: newApprovalAuditFake()})
	stage := &run.Stage{ID: uuid.New(), RunID: uuid.New(), Type: run.StageTypeDeploy}
	runRow := &run.Run{ID: stage.RunID}
	// A reason value past the last enumerated constant — the case a default arm
	// exists to catch. deployStageResolveOrdinalUnmatched is the highest defined
	// reason; +1 is guaranteed unenumerated.
	unknown := deployStageResolveOrdinalUnmatched + 1
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	w := httptest.NewRecorder()
	if !s.refuseDeployForResolveReason(w, withAuth(req), stage, runRow, unknown, nil) {
		t.Fatal("refuseDeployForResolveReason returned false (proceed) for an unrecognized reason; it must fail closed")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", w.Code)
	}
	if body := decodeErrorEnvelope(t, w); body.Code != "deploy_preflight_unevaluable" {
		t.Errorf("error code = %q, want deploy_preflight_unevaluable", body.Code)
	}

	// Control: the OK reason proceeds (returns false) and writes nothing, so the
	// helper's refuse path is what produced the 422 above, not an unconditional
	// write.
	okW := httptest.NewRecorder()
	if s.refuseDeployForResolveReason(okW, withAuth(req), stage, runRow, deployStageResolveOK, nil) {
		t.Fatal("refuseDeployForResolveReason returned true for deployStageResolveOK; OK must proceed")
	}
	if okW.Code != http.StatusOK || okW.Body.Len() != 0 {
		t.Errorf("OK reason wrote a response (code=%d, body=%q); it must write nothing", okW.Code, okW.Body.String())
	}
}

// A deploy-gate REJECT fails the stage category-D and never runs the
// pre-flight gate (deploy delegation covers approve only).
func TestDeployGate_Reject_FailsCategoryD(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecAllConstraints)
	w := submitApproval(t, s, stage.ID, `{"decision":"reject","comment":"not now"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateFailed {
		t.Errorf("deploy stage state = %q, want failed", cur.State)
	}
	if cur.FailureCategory == nil || *cur.FailureCategory != run.FailureD {
		t.Errorf("failure category = %v, want D", cur.FailureCategory)
	}
	// The pre-flight gate never ran on a reject.
	if got := countAppendedCategory(au, "deploy_preflight_refused"); got != 0 {
		t.Errorf("deploy_preflight_refused entries = %d on a reject, want 0", got)
	}
}

// --- write:deploy scope on the deploy approval path (ADR-038 / #1390) ---

// submitApprovalWithIdentity drives handleSubmitApproval directly with an
// explicit Identity, so a test can exercise the bearer scope branches the
// cookie-session withAuth helper bypasses (requireWriteScope exempts cookie
// sessions). A nil identity means anonymous (no identity in context).
func submitApprovalWithIdentity(t *testing.T, s *Server, stageID uuid.UUID, id *Identity, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/v0/stages/%s/approvals", stageID), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("stage_id", stageID.String())
	if id != nil {
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, *id))
	}
	w := httptest.NewRecorder()
	s.handleSubmitApproval(w, req)
	return w
}

// (b) anonymous deploy approve → 401. The handler's entry-point
// requireWriteScope("write:approvals") rejects an anonymous caller before the
// deploy-specific scope check is reached; the observable contract is a 401 and
// an unadvanced stage either way.
func TestDeployGate_Scope_Anonymous_Unauthorized(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecNoConstraints)
	w := submitApprovalWithIdentity(t, s, stage.ID, nil, `{"decision":"approve"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401:\n%s", w.Code, w.Body.String())
	}
	if cur, _ := rr.GetStage(context.Background(), stage.ID); cur.State != run.StageStateAwaitingDeployApproval {
		t.Errorf("stage advanced to %q on an anonymous approve; want it parked", cur.State)
	}
}

// (b) a bearer token that HAS write:approvals (so it clears the entry gate) but
// LACKS write:deploy → 403 insufficient_scope naming write:deploy, with NO
// stage transition and NO pre-flight evaluation (the scope check precedes
// checkDeployPreflight and Submit).
func TestDeployGate_Scope_TokenMissingWriteDeploy_Forbidden(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecNoConstraints)
	id := &Identity{Subject: "github:op", TokenID: "tok_no_deploy", Scopes: []string{"write:approvals"}}
	w := submitApprovalWithIdentity(t, s, stage.ID, id, `{"decision":"approve"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	body := decodeErrorEnvelope(t, w)
	if body.Code != "insufficient_scope" {
		t.Errorf("error code = %q, want insufficient_scope", body.Code)
	}
	if got, _ := body.Details["required_scope"].(string); got != "write:deploy" {
		t.Errorf("required_scope = %v, want write:deploy", body.Details["required_scope"])
	}
	if cur, _ := rr.GetStage(context.Background(), stage.ID); cur.State != run.StageStateAwaitingDeployApproval {
		t.Errorf("stage advanced to %q on a scope-denied approve; want it parked", cur.State)
	}
	// Pre-flight never ran and no approval row was inserted (pre-Submit refusal).
	if got := countAppendedCategory(au, "deploy_preflight_refused"); got != 0 {
		t.Errorf("deploy_preflight_refused entries = %d, want 0 (scope check precedes pre-flight)", got)
	}
	if rows, _ := ar.ListForStage(context.Background(), stage.ID); len(rows) != 0 {
		t.Errorf("approval rows inserted = %d, want 0 on a scope-denied approve", len(rows))
	}
}

// (b) cross-boundary happy path: a bearer token holding BOTH write:approvals
// and write:deploy clears middleware scope-check → handler → checkDeployPreflight
// → the run-repo transition to dispatched in one request.
func TestDeployGate_Scope_TokenWithWriteDeploy_Proceeds(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecNoConstraints)
	id := &Identity{Subject: "github:op", TokenID: "tok_deploy", Scopes: []string{"write:approvals", "write:deploy"}}
	w := submitApprovalWithIdentity(t, s, stage.ID, id, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if cur, _ := rr.GetStage(context.Background(), stage.ID); cur.State != run.StageStateDispatched {
		t.Errorf("deploy stage state = %q, want dispatched", cur.State)
	}
}

// (b) the reject path is NOT gated by write:deploy — a deploy reject is the
// reviewer judgment that always pages the human. A token lacking write:deploy
// (but holding write:approvals) still rejects and fails the stage category D.
func TestDeployGate_Scope_RejectWithoutWriteDeploy_Proceeds(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	stage, _ := seedDeployRun(rr, "release", deploySpecNoConstraints)
	id := &Identity{Subject: "github:op", TokenID: "tok_no_deploy", Scopes: []string{"write:approvals"}}
	w := submitApprovalWithIdentity(t, s, stage.ID, id, `{"decision":"reject","comment":"not now"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (reject is not deploy-scope gated):\n%s", w.Code, w.Body.String())
	}
	cur, _ := rr.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateFailed {
		t.Errorf("deploy stage state = %q, want failed", cur.State)
	}
	if cur.FailureCategory == nil || *cur.FailureCategory != run.FailureD {
		t.Errorf("failure category = %v, want D", cur.FailureCategory)
	}
}

// TestAdvanceForDecision_AcceptanceStage_GenericGate pins the acceptance gate
// semantics (E31.6 / #1534, ADR-049): an operator-gated acceptance stage rides
// the GENERIC advanceStage path — approve → succeeded (NOT the deploy-specific
// triggerDeploy dispatch), reject → failed category D. This is the regression
// test the plan calls for INSTEAD of adding an approvals.go special-case: the
// generic semantics are already correct for a runner-hosted stage whose work is
// done at gate time (unlike deploy, whose approve means "now fire the external
// pipeline").
func TestAdvanceForDecision_AcceptanceStage_GenericGate(t *testing.T) {
	rr := newApprovalRunRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr})

	// Approve → succeeded via the generic path (NOT triggerDeploy, which would
	// leave the stage at dispatched / awaiting_deployment).
	approveStage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	approveStage.Type = run.StageTypeAcceptance
	rr.mu.Unlock()
	got, err := s.advanceForDecision(context.Background(), approveStage, approval.DecisionApprove, nil)
	if err != nil {
		t.Fatalf("advanceForDecision(approve): %v", err)
	}
	if got.State != run.StageStateSucceeded {
		t.Errorf("acceptance approve state = %q, want succeeded (generic gate, not triggerDeploy)", got.State)
	}

	// Reject → failed category D.
	rejectStage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	rejectStage.Type = run.StageTypeAcceptance
	rr.mu.Unlock()
	rejected, err := s.advanceForDecision(context.Background(), rejectStage, approval.DecisionReject, nil)
	if err != nil {
		t.Fatalf("advanceForDecision(reject): %v", err)
	}
	if rejected.State != run.StageStateFailed {
		t.Errorf("acceptance reject state = %q, want failed", rejected.State)
	}
	if rejected.FailureCategory == nil || *rejected.FailureCategory != run.FailureD {
		t.Errorf("acceptance reject failure category = %v, want D", rejected.FailureCategory)
	}
}

// casApprovalRunRepo gives approvalRunRepo the run.StageCASTransitioner
// capability with an HONEST compare, mirroring postgresRepo.TransitionStageFrom.
// It is the vehicle for the no-narrowing guard below: without the capability the
// approve advance takes the plain-TransitionStage fallback and the anchor is
// never evaluated at all.
type casApprovalRunRepo struct {
	*approvalRunRepo
	fromCalls []casTransitionCall
}

func (r *casApprovalRunRepo) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	r.fromCalls = append(r.fromCalls, casTransitionCall{StageID: id, From: from, To: to})
	st, ok := r.stages[id]
	if !ok {
		r.mu.Unlock()
		return nil, run.ErrNotFound
	}
	cur := st.State
	r.mu.Unlock()
	if cur != from {
		return nil, run.StageStateChangedError{StageID: id, Expected: from, Actual: cur}
	}
	return r.TransitionStage(ctx, id, to, c)
}

// TestSubmitApproval_NonParkedStage_StillAdvances is the NO-NARROWING guard for
// E50.15 / #2656 (operator binding condition 2). The approve advance is a
// compare-and-swap, but it is anchored on the state the handler ALREADY
// OBSERVED — not on the literal awaiting_approval. handleSubmitApproval has no
// stage-state admission gate, so approving a stage in another state the
// transition table admits (running → succeeded) succeeds today; it must keep
// succeeding, because turning a live-surface 200 into a 409 is exactly the
// behavioral narrowing the observed-state anchor exists to avoid.
//
// Counterfactual: re-anchoring the CAS on the literal
// run.StageStateAwaitingApproval turns this 200 into a 409.
func TestSubmitApproval_NonParkedStage_StillAdvances(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	cas := &casApprovalRunRepo{approvalRunRepo: rr}
	s.cfg.RunRepo = cas
	stage := rr.seedStage(run.StageStateRunning)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a non-parked approve the endpoint admits today must not become a 409):\n%s",
			w.Code, w.Body.String())
	}
	cur, err := rr.GetStage(context.Background(), stage.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if cur.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded", cur.State)
	}
	if len(cas.fromCalls) != 1 {
		t.Fatalf("TransitionStageFrom calls = %d, want 1: %+v", len(cas.fromCalls), cas.fromCalls)
	}
	if got := cas.fromCalls[0].From; got != run.StageStateRunning {
		t.Errorf("CAS anchored on %q, want the OBSERVED state running", got)
	}
}

// --- E39.4 (#1709): quorum evaluation + additive approval enrichment -------

// quorumApprovalsSpec builds a version 1.0 workflow whose acceptance stage
// carries a forge-neutral approvals block with the given distinct-approver
// count. The acceptance stage type routes through the generic approve/advance
// path (not the plan/review/deploy special cases), isolating the quorum
// behavior under test.
func quorumApprovalsSpec(count int) []byte {
	return quorumApprovalsSpecNot(count, "[author, agent]")
}

// quorumApprovalsSpecNot is quorumApprovalsSpec with a parameterizable `not`
// list, so #2358's tests can drive gates that OMIT "author" (a resolved author
// is then permitted and counted) or OMIT "agent" (the agent floor must hold
// anyway — it is unconditional).
func quorumApprovalsSpecNot(count int, not string) []byte {
	return []byte(fmt.Sprintf(`version: "1.0"
workflows:
  feature_change:
    stages:
      - id: gate
        type: acceptance
        executor:
          human: true
        gates:
          - type: approval
            approvals:
              count: %d
              not: %s
              min_permission: write
              member_of: acme/reviewers
`, count, not))
}

// seedQuorumStageSpec seeds an acceptance stage awaiting approval on a run
// carrying the given workflow spec bytes plus the given run audit entries.
func seedQuorumStageSpec(rr *approvalRunRepo, au *approvalAuditFake, workflowSpec []byte, entries ...*audit.Entry) *run.Stage {
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	stage.Type = run.StageTypeAcceptance
	rr.mu.Unlock()
	rr.seedRun(&run.Run{
		ID:           stage.RunID,
		Repo:         "acme/repo",
		WorkflowID:   "feature_change",
		WorkflowSpec: workflowSpec,
	})
	if len(entries) > 0 {
		au.seedRunEntries(stage.RunID, entries...)
	}
	return stage
}

// seedQuorumStage seeds an acceptance stage awaiting approval, a run carrying
// the quorum spec (count) + WorkflowID feature_change, and (when author != "")
// an operator_commit_vouched audit entry naming the change author so
// resolveChangeAuthor finds it. The seed MUST carry an AUTHORSHIP category
// (#2358): under the allow-list an arbitrary user-kind entry resolves no
// author, so an author-refusal assertion seeded with one would pass vacuously.
func seedQuorumStage(rr *approvalRunRepo, au *approvalAuditFake, count int, author string) *run.Stage {
	var entries []*audit.Entry
	if author != "" {
		entries = append(entries, vouchEntry(author))
	}
	return seedQuorumStageSpec(rr, au, quorumApprovalsSpec(count), entries...)
}

// approvalPayloadFor returns the approval_submitted audit payload whose
// approver is subject, failing if none was appended.
func approvalPayloadFor(t *testing.T, au *approvalAuditFake, subject string) map[string]any {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category != "approval_submitted" {
			continue
		}
		if e.ActorSubject == nil || *e.ActorSubject != subject {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("unmarshal audit payload: %v", err)
		}
		return payload
	}
	t.Fatalf("no approval_submitted entry for %q in %+v", subject, au.appended)
	return nil
}

// TestSubmitApproval_Quorum_AuthorRejected pins step 7a: the change author's
// approve on a quorum gate is refused 403 approver_is_change_author PRE-Submit
// (no row inserted, so the count is not incremented).
func TestSubmitApproval_Quorum_AuthorRejected(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	const author = "github:author"
	stage := seedQuorumStage(rr, au, 2, author)

	w := submitApprovalAs(t, s, stage.ID, author, `{"decision":"approve"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "approver_is_change_author") {
		t.Errorf("body missing approver_is_change_author: %s", w.Body.String())
	}
	rows, _ := ar.ListForStage(context.Background(), stage.ID)
	if len(rows) != 0 {
		t.Errorf("author-approve inserted %d approval rows, want 0", len(rows))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (no advance)", got)
	}
}

// Restrict the outage to the author lookup. Other ListForRun callers
// (including delegatedApproverSubjects) must still see the seeded history.
// The first readable author lookups succeed.
type unreadableAuthorAudit struct {
	audit.Repository
	readable int
}

func (a *unreadableAuthorAudit) ListForRun(ctx context.Context, id uuid.UUID) ([]*audit.Entry, error) {
	if pc, _, _, ok := runtime.Caller(1); ok && strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".resolveChangeAuthor") {
		if a.readable == 0 {
			return nil, context.DeadlineExceeded
		}
		a.readable--
	}
	return a.Repository.ListForRun(ctx, id)
}

// firstGateReadFailRepo fails the first run read for the gate's approvals block.
type firstGateReadFailRepo struct {
	*approvalRunRepo
	failed bool
}

func (r *firstGateReadFailRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if pc, _, _, ok := runtime.Caller(1); ok && !r.failed && strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".fetchApprovalsForStage") {
		r.failed = true
		return nil, context.DeadlineExceeded
	}
	return r.approvalRunRepo.GetRun(ctx, id)
}

// vouchOnSubmitRepo records a change author just before the vote is stored.
type vouchOnSubmitRepo struct {
	approval.Repository
	vouch func()
}

func (r vouchOnSubmitRepo) Submit(ctx context.Context, p approval.SubmitParams) (*approval.SubmitResult, error) {
	r.vouch()
	return r.Repository.Submit(ctx, p)
}

func TestSubmitApproval_Quorum_AuthorRecordedBeforeVote(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := seedQuorumStage(rr, au, 1, "")
	s.cfg.ApprovalRepo = vouchOnSubmitRepo{ar, func() {
		au.seedRunEntries(stage.RunID, vouchEntry("github:alice"))
	}}
	w := submitApprovalAs(t, s, stage.ID, "github:alice", `{"decision":"approve"}`)
	if snap := lastPredicateSnapshot(t, au); snap.CountEligible != 0 || snap.QuorumReached || stage.State != run.StageStateAwaitingApproval {
		t.Fatalf("author's own vote counted: status %d, stage %s, %+v", w.Code, stage.State, snap)
	}
}

func TestSubmitApproval_Quorum_AuthorReadError(t *testing.T) {
	const reviewer = "github:reviewer"
	const approve = `{"decision":"approve"}`

	// Each control starts with the same failed approval. Without the author
	// check it would advance the gate and consume the reviewer's vote.
	refused := func(t *testing.T) (*Server, *approvalRunRepo, *approvalAuditFake, *run.Stage) {
		t.Helper()
		s, ar, rr, au, idp := newApprovalServerWithIdentity(t,
			&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
		stage := seedQuorumStage(rr, au, 1, "github:author")
		s.cfg.AuditRepo = &unreadableAuthorAudit{Repository: au}
		w := submitApprovalAs(t, s, stage.ID, reviewer, approve)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %s", w.Code, w.Body.String())
		}
		body := decodeErrorEnvelope(t, w)
		actions, _ := body.Details["next_actions"].([]any)
		if body.Code != "change_author_unreadable" || body.Details["retryable"] != true ||
			body.Details["stage_id"] != stage.ID.String() || len(actions) == 0 ||
			strings.Contains(w.Body.String(), context.DeadlineExceeded.Error()) {
			t.Fatalf("want retryable change_author_unreadable with redacted cause, got %s", w.Body.String())
		}
		assertNoApprovalRecorded(t, ar, au)
		if idp.permCalls != 0 || idp.memberCalls != 0 {
			t.Fatal("author check must refuse before forge predicates run")
		}
		if stage.State != run.StageStateAwaitingApproval || len(rr.transitions) != 0 {
			t.Fatalf("refusal changed stage: %s, transitions %+v", stage.State, rr.transitions)
		}
		return s, rr, au, stage
	}

	t.Run("same reviewer retries after recovery", func(t *testing.T) {
		s, _, au, stage := refused(t)
		s.cfg.AuditRepo = au
		w := submitApprovalAs(t, s, stage.ID, reviewer, approve)
		if w.Code != http.StatusOK || stage.State != run.StageStateSucceeded {
			t.Fatalf("retry: status %d, stage %s: %s", w.Code, stage.State, w.Body.String())
		}
		if snap := lastPredicateSnapshot(t, au); snap.CountEligible != 1 || !snap.QuorumReached {
			t.Fatalf("retry did not count: %+v", snap)
		}
	})

	t.Run("only the count's read fails", func(t *testing.T) {
		s, _, rr, au := newApprovalServer(t)
		stage := seedQuorumStage(rr, au, 1, "github:author")
		s.cfg.AuditRepo = &unreadableAuthorAudit{Repository: au, readable: 1}
		w := submitApprovalAs(t, s, stage.ID, reviewer, approve)
		if w.Code != http.StatusOK || stage.State != run.StageStateSucceeded {
			t.Fatalf("approve: status %d, stage %s: %s", w.Code, stage.State, w.Body.String())
		}
	})

	t.Run("the first answer stands when the count's read fails", func(t *testing.T) {
		s, _, rr, au := newApprovalServer(t)
		stage := seedQuorumStage(rr, au, 2, "")
		if w := submitApprovalAs(t, s, stage.ID, "github:alice", approve); w.Code != http.StatusOK {
			t.Fatalf("first approve: %d: %s", w.Code, w.Body.String())
		}
		au.seedRunEntries(stage.RunID, vouchEntry("github:alice"))
		s.cfg.AuditRepo = &unreadableAuthorAudit{Repository: au, readable: 1}
		if w := submitApprovalAs(t, s, stage.ID, reviewer, approve); w.Code != http.StatusOK {
			t.Fatalf("second approve: %d: %s", w.Code, w.Body.String())
		}
		if snap := lastPredicateSnapshot(t, au); snap.CountEligible != 1 || snap.QuorumReached || stage.State != run.StageStateAwaitingApproval {
			t.Fatalf("author's vote counted: stage %s, %+v", stage.State, snap)
		}
	})

	t.Run("handler could not read the gate", func(t *testing.T) {
		s, ar, rr, au := newApprovalServer(t)
		stage := seedQuorumStage(rr, au, 1, "github:author")
		gate := &firstGateReadFailRepo{approvalRunRepo: rr}
		s.cfg.RunRepo = gate
		s.cfg.AuditRepo = &unreadableAuthorAudit{Repository: au}
		w := submitApprovalAs(t, s, stage.ID, reviewer, approve)
		if w.Code != http.StatusServiceUnavailable || decodeErrorEnvelope(t, w).Code != "change_author_unreadable" {
			t.Fatalf("status = %d, want 503 change_author_unreadable: %s", w.Code, w.Body.String())
		}
		if !gate.failed {
			t.Fatal("the handler's gate read never failed; the test would not reach the service check")
		}
		assertNoApprovalRecorded(t, ar, au)
	})

	t.Run("gate allows author", func(t *testing.T) {
		s, rr, au, _ := refused(t)
		stage := seedQuorumStageSpec(rr, au, quorumApprovalsSpecNot(1, "[agent]"), vouchEntry(reviewer))
		w := submitApprovalAs(t, s, stage.ID, reviewer, approve)
		if w.Code != http.StatusOK || stage.State != run.StageStateSucceeded {
			t.Fatalf("approve: status %d, stage %s: %s", w.Code, stage.State, w.Body.String())
		}
		if snap := lastPredicateSnapshot(t, au); snap.SubmitterClass != "eligible" || !snap.QuorumReached {
			t.Fatalf("want counted vote with unknown authorship: %+v", snap)
		}
	})

	t.Run("reject during outage", func(t *testing.T) {
		s, _, au, stage := refused(t)
		w := submitApprovalAs(t, s, stage.ID, reviewer, `{"decision":"reject"}`)
		if w.Code != http.StatusOK || stage.State != run.StageStateFailed {
			t.Fatalf("reject: status %d, stage %s: %s", w.Code, stage.State, w.Body.String())
		}
		if got := approvalPayloadFor(t, au, reviewer)["decision"]; got != "reject" {
			t.Errorf("audited decision = %v, want reject", got)
		}
	})
}

// TestSubmitApproval_Quorum_AutoDrivenActorIsNotAuthor is the LIVE regression
// from #2358 (run e288e92b, audit sequence 48558): the run's only user-kind
// audit row is fishhawk_drive_run's mechanical record-before-dispatch
// attribution row, which under the pre-#2358 earliest-user-kind-actor rule
// named the operator the change author and 403'd their own approve. Driving a
// run with fishhawk_drive_run — the documented post-E48 operator playbook and
// therefore the default path — wedged every plan gate. Now that row resolves
// NO author, so the approve is permitted AND counts: the count=1 gate ADVANCES.
func TestSubmitApproval_Quorum_AutoDrivenActorIsNotAuthor(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	const operator = "github:operator"
	stage := seedQuorumStageSpec(rr, au, quorumApprovalsSpec(1),
		categoryUserEntry("run_auto_driven", operator))

	w := submitApprovalAs(t, s, stage.ID, operator, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (run_auto_driven is not authorship):\n%s", w.Code, w.Body.String())
	}
	rows, _ := ar.ListForStage(context.Background(), stage.ID)
	if len(rows) != 1 {
		t.Errorf("approval rows = %d, want 1", len(rows))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Fatalf("stage state = %q, want succeeded (count=1 quorum reached)", got)
	}
	snap, _ := approvalPayloadFor(t, au, operator)["predicate_snapshot"].(map[string]any)
	if snap["quorum_reached"] != true {
		t.Errorf("quorum_reached = %v, want true", snap["quorum_reached"])
	}
	if snap["count_eligible"].(float64) != 1 {
		t.Errorf("count_eligible = %v, want 1", snap["count_eligible"])
	}
}

// TestSubmitApproval_Quorum_ClarificationAnswererIsNotAuthor is the case in
// #2358's issue body: answering a clarification is operator GATE
// PARTICIPATION, not authorship, so it must not lock the answerer out of the
// gate they are steering.
func TestSubmitApproval_Quorum_ClarificationAnswererIsNotAuthor(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	const operator = "github:operator"
	stage := seedQuorumStageSpec(rr, au, quorumApprovalsSpec(1),
		categoryUserEntry("clarification_answered", operator))

	w := submitApprovalAs(t, s, stage.ID, operator, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (clarification_answered is not authorship):\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Fatalf("stage state = %q, want succeeded", got)
	}
}

// TestSubmitApproval_Quorum_NotOmitsAuthor_AuthorAdvancesStage pins the second
// half of #2358: `spec.Approvals.Not` was parsed, schema-closed and documented
// but read by NO backend code, so the author-SoD 403 fired on "the gate has an
// approvals block" and a declared `not:` was grammar rather than enforcement.
// On a gate whose `not` is [agent] only, the RESOLVED author is now permitted
// AND COUNTED. Asserting the ADVANCE — not merely a 200 — is what proves the
// quorum-count threading: gating only the 403 would record the approval and
// then refuse to count it, leaving quorum permanently one short.
func TestSubmitApproval_Quorum_NotOmitsAuthor_AuthorAdvancesStage(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	const author = "github:author"
	stage := seedQuorumStageSpec(rr, au, quorumApprovalsSpecNot(1, "[agent]"),
		vouchEntry(author))

	// Sanity: the author IS resolved here, so the permit below is a real
	// permit rather than an unresolved-author fall-through.
	if got, ok, err := s.resolveChangeAuthor(t.Context(), stage.RunID); err != nil || !ok || got != author {
		t.Fatalf("resolveChangeAuthor = (%q, %v, %v), want (%s, true, nil)", got, ok, err, author)
	}

	w := submitApprovalAs(t, s, stage.ID, author, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (not: omits author):\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Fatalf("stage state = %q, want succeeded (author counted toward quorum)", got)
	}
	snap, _ := approvalPayloadFor(t, au, author)["predicate_snapshot"].(map[string]any)
	if snap["quorum_reached"] != true {
		t.Errorf("quorum_reached = %v, want true", snap["quorum_reached"])
	}
	if snap["count_eligible"].(float64) != 1 {
		t.Errorf("count_eligible = %v, want 1 (the author counts)", snap["count_eligible"])
	}
	// Provenance is preserved: a permitted author is still LABELED author
	// (#2358 condition 3), a combination impossible before this change.
	if snap["submitter_class"] != "author" {
		t.Errorf("submitter_class = %v, want author (provenance preserved)", snap["submitter_class"])
	}
}

// TestSubmitApproval_Quorum_AgentFloorIsUnconditional pins #1709's binding
// acceptance criterion under #2358's `not:` reading. The gate's `not` is
// [author] only — it OMITS "agent" — so a test run against a gate that DID
// declare agent could not fail for the reason this test exists. An agent-kind
// subject's approve is still recorded (200, channel delegated) but must NOT
// count toward the human quorum and must NOT advance the count=1 gate.
func TestSubmitApproval_Quorum_AgentFloorIsUnconditional(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	agent := operatorrole.CampaignActorSubject
	stage := seedQuorumStageSpec(rr, au, quorumApprovalsSpecNot(1, "[author]"))

	w := submitApprovalAs(t, s, stage.ID, agent, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (agent approval is RECORDED):\n%s", w.Code, w.Body.String())
	}
	rows, _ := ar.ListForStage(context.Background(), stage.ID)
	if len(rows) != 1 {
		t.Errorf("approval rows = %d, want 1 (recorded)", len(rows))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Fatalf("stage state = %q, want awaiting_approval (agent never advances a human quorum)", got)
	}
	payload := approvalPayloadFor(t, au, agent)
	if payload["channel"] != "delegated" {
		t.Errorf("channel = %v, want delegated", payload["channel"])
	}
	snap, _ := payload["predicate_snapshot"].(map[string]any)
	if snap["quorum_reached"] != false {
		t.Errorf("quorum_reached = %v, want false", snap["quorum_reached"])
	}
	if snap["count_eligible"].(float64) != 0 {
		t.Errorf("count_eligible = %v, want 0 (the agent does not count)", snap["count_eligible"])
	}
}

// TestSubmitApproval_LegacyGate_VouchedAuthorAdvancesFirstVote pins that a
// gate carrying NO approvals block keeps first-vote-advances byte-for-byte:
// the author-exclusion leg does not ENGAGE, so even a subject the run vouched
// as its change author advances the stage on the first vote.
//
// Named for what it asserts. An earlier name claimed it pinned "no author
// resolution", which it does not: the body observes behaviour, so it would
// stay green if the legacy path resolved the author and then discarded the
// result. That residue has no behavioural consequence — at worst one
// redundant ListForRun on legacy gates — but a test must not promise an
// internal-call property it never observes (#2358).
func TestSubmitApproval_LegacyGate_VouchedAuthorAdvancesFirstVote(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	const author = "github:author"
	legacySpec := []byte(`version: "1.0"
workflows:
  feature_change:
    stages:
      - id: gate
        type: acceptance
        executor:
          human: true
        gates:
          - type: approval
            sla: 4_hours
`)
	stage := seedQuorumStageSpec(rr, au, legacySpec, vouchEntry(author))

	w := submitApprovalAs(t, s, stage.ID, author, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (legacy gate):\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Fatalf("stage state = %q, want succeeded (first vote advances)", got)
	}
	// No approvals block → no predicate_snapshot (operator binding condition 2).
	if _, ok := approvalPayloadFor(t, au, author)["predicate_snapshot"]; ok {
		t.Errorf("legacy-gate payload carries a predicate_snapshot, want none")
	}
}

// TestSubmitApproval_Quorum_TransitionsAtDistinctCount pins step 7b: a count=2
// gate stays awaiting_approval after one eligible approve and after a
// delegated/agent approve (recorded channel=delegated, never counted), then
// transitions to succeeded on a second DISTINCT eligible approve.
func TestSubmitApproval_Quorum_TransitionsAtDistinctCount(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := seedQuorumStage(rr, au, 2, "github:author")

	// First eligible approve → recorded, still awaiting_approval.
	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("r1 status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Fatalf("after r1 state = %q, want awaiting_approval (below quorum)", got)
	}

	// Agent-kind approve → recorded channel=delegated, never counted.
	agent := operatorrole.CampaignActorSubject
	w = submitApprovalAs(t, s, stage.ID, agent, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("agent status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Fatalf("after agent state = %q, want awaiting_approval (agent not counted)", got)
	}
	agentPayload := approvalPayloadFor(t, au, agent)
	if agentPayload["channel"] != "delegated" {
		t.Errorf("agent channel = %v, want delegated", agentPayload["channel"])
	}
	if snap, _ := agentPayload["predicate_snapshot"].(map[string]any); snap["submitter_class"] != "agent" {
		t.Errorf("agent submitter_class = %v, want agent", snap["submitter_class"])
	}

	// Second DISTINCT eligible approve → quorum reached, transitions.
	w = submitApprovalAs(t, s, stage.ID, "github:r2", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("r2 status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Errorf("after r2 state = %q, want succeeded (quorum reached)", got)
	}
	r2Payload := approvalPayloadFor(t, au, "github:r2")
	snap, _ := r2Payload["predicate_snapshot"].(map[string]any)
	if snap["quorum_reached"] != true {
		t.Errorf("r2 quorum_reached = %v, want true; snap=%v", snap["quorum_reached"], snap)
	}
	if snap["count_eligible"].(float64) != 2 {
		t.Errorf("r2 count_eligible = %v, want 2", snap["count_eligible"])
	}
}

// TestSubmitApproval_Quorum_DelegatedHumanNotCounted pins the fix-up for the
// delegated-but-non-agent path: a prior DELEGATED human approval (github:r1,
// recorded in the audit log with a `delegated` rule but with an approval row
// indistinguishable from a normal human approve) must NOT count toward the
// human quorum. On a count=2 gate a following normal approve (github:r2) is
// then the only eligible vote, so the stage stays awaiting_approval rather than
// advancing. Without the fix, r1 would be counted and the gate would advance
// with a single eligible human approval.
func TestSubmitApproval_Quorum_DelegatedHumanNotCounted(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := seedQuorumStage(rr, au, 2, "github:author")

	// Reproduce the state left by a prior delegated human approval: an
	// approval row for github:r1 plus its approval_submitted audit entry
	// carrying a non-empty `delegated` rule.
	ar.all = append(ar.all, &approval.Approval{
		StageID: stage.ID, ApproverSubject: "github:r1", Decision: approval.DecisionApprove,
	})
	uk := audit.ActorUser
	r1 := "github:r1"
	au.seedRunEntries(stage.RunID, &audit.Entry{
		Category:     "approval_submitted",
		ActorKind:    &uk,
		ActorSubject: &r1,
		Payload:      json.RawMessage(`{"decision":"approve","delegated":"clean_dual_approval"}`),
	})

	// A second DISTINCT eligible approve by a NON-delegated human: only this
	// vote counts, so the gate stays below the count=2 quorum.
	w := submitApprovalAs(t, s, stage.ID, "github:r2", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("r2 status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Fatalf("after r2 state = %q, want awaiting_approval (delegated r1 not counted)", got)
	}
	r2Payload := approvalPayloadFor(t, au, "github:r2")
	snap, _ := r2Payload["predicate_snapshot"].(map[string]any)
	if snap["quorum_reached"] != false {
		t.Errorf("r2 quorum_reached = %v, want false (delegated r1 excluded)", snap["quorum_reached"])
	}
	if snap["count_eligible"].(float64) != 1 {
		t.Errorf("r2 count_eligible = %v, want 1 (only r2 counts)", snap["count_eligible"])
	}
}

// TestSubmitApproval_Quorum_EnrichedAuditFields pins step 7c: a quorum-gate
// approval_submitted payload carries identity{provider,subject}, auth_method,
// channel, and predicate_snapshot, and the audit row carries a timestamp.
func TestSubmitApproval_Quorum_EnrichedAuditFields(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := seedQuorumStage(rr, au, 2, "github:author")

	id := Identity{Subject: "github:r1", TokenID: "tok-1",
		Scopes: []string{"write:approvals"}, AuthMethod: "static"}
	w := submitApprovalWithIdentity(t, s, stage.ID, &id, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := approvalPayloadFor(t, au, "github:r1")
	identity, _ := payload["identity"].(map[string]any)
	if identity["provider"] != "github" || identity["subject"] != "github:r1" {
		t.Errorf("identity = %v, want {github, github:r1}", identity)
	}
	if payload["auth_method"] != "static" {
		t.Errorf("auth_method = %v, want static", payload["auth_method"])
	}
	if payload["channel"] != "api" {
		t.Errorf("channel = %v, want api", payload["channel"])
	}
	snap, ok := payload["predicate_snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("predicate_snapshot missing/not an object: %v", payload)
	}
	if snap["quorum_reached"] != false {
		t.Errorf("quorum_reached = %v, want false (below count=2)", snap["quorum_reached"])
	}
	if snap["min_permission"] != "write" || snap["member_of"] != "acme/reviewers" {
		t.Errorf("snapshot declared predicates = %v", snap)
	}
	// The audit row carries a timestamp.
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category == "approval_submitted" && e.ActorSubject != nil && *e.ActorSubject == "github:r1" {
			if e.Timestamp.IsZero() {
				t.Errorf("approval_submitted row has zero timestamp")
			}
		}
	}
}

// TestSubmitApproval_BackCompat_NoApprovalsBlock pins step 7d + operator
// binding conditions 1 & 2: a gate with NO approvals block advances to
// succeeded on the first approve (semantics unchanged), its enriched payload
// carries identity + channel (and auth_method), omits predicate_snapshot, and
// preserves every pre-existing field name.
func TestSubmitApproval_BackCompat_NoApprovalsBlock(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	// A legacy Approvers-form gate on an implement stage: fetchApprovalsForStage
	// returns nil (no approvals block) → first-vote-advances path.
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	stage.Type = run.StageTypeImplement
	rr.mu.Unlock()
	rr.seedRun(&run.Run{
		ID:           stage.RunID,
		WorkflowID:   "feature_change",
		WorkflowSpec: []byte(approvalGateSpec),
	})

	id := Identity{Subject: "github:r1", TokenID: "tok-1",
		Scopes: []string{"write:approvals"}, AuthMethod: "static"}
	w := submitApprovalWithIdentity(t, s, stage.ID, &id, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// Decision flow unchanged: first vote advances to succeeded.
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Errorf("legacy-gate state = %q, want succeeded (first vote advances)", got)
	}

	payload := approvalPayloadFor(t, au, "github:r1")
	if _, ok := payload["predicate_snapshot"]; ok {
		t.Errorf("legacy-gate payload must omit predicate_snapshot: %v", payload)
	}
	identity, _ := payload["identity"].(map[string]any)
	if identity["provider"] != "github" || identity["subject"] != "github:r1" {
		t.Errorf("legacy identity = %v, want {github, github:r1}", identity)
	}
	if payload["channel"] != "api" {
		t.Errorf("legacy channel = %v, want api", payload["channel"])
	}
	if payload["auth_method"] != "static" {
		t.Errorf("legacy auth_method = %v, want static", payload["auth_method"])
	}
	// Pre-existing field names preserved.
	for _, k := range []string{"stage_id", "decision", "surface", "approver"} {
		if _, ok := payload[k]; !ok {
			t.Errorf("legacy payload dropped pre-existing field %q: %v", k, payload)
		}
	}
}

// -------- E39.5 (#1710) approval-gate predicate tests --------

// quorumPredicateSpec builds a version 1.0 acceptance-stage approvals block
// with the given distinct-approver count and OPTIONAL min_permission /
// member_of predicates (each emitted only when non-empty), isolating one
// forge predicate per test.
func quorumPredicateSpec(count int, minPerm, memberOf string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `version: "1.0"
workflows:
  feature_change:
    stages:
      - id: gate
        type: acceptance
        executor:
          human: true
        gates:
          - type: approval
            approvals:
              count: %d
              not: [author, agent]
`, count)
	if minPerm != "" {
		fmt.Fprintf(&b, "              min_permission: %s\n", minPerm)
	}
	if memberOf != "" {
		fmt.Fprintf(&b, "              member_of: %s\n", memberOf)
	}
	return []byte(b.String())
}

// seedPredicateStage seeds an acceptance stage awaiting approval on a run
// carrying quorumPredicateSpec(count, minPerm, memberOf), a non-empty Repo,
// and (when author != "") an operator_commit_vouched change-author audit
// entry — an arbitrary user-kind entry no longer resolves an author (#2358).
func seedPredicateStage(rr *approvalRunRepo, au *approvalAuditFake, count int, minPerm, memberOf, author string) *run.Stage {
	var entries []*audit.Entry
	if author != "" {
		entries = append(entries, vouchEntry(author))
	}
	return seedQuorumStageSpec(rr, au, quorumPredicateSpec(count, minPerm, memberOf), entries...)
}

// seedPredicateStageForForge is seedPredicateStage with the run row's
// InstallationRef set to "<forge>:<ref>", the shape observationForgeID splits
// on its first colon to derive the run's forge family (#3466).
func seedPredicateStageForForge(rr *approvalRunRepo, au *approvalAuditFake, count int, minPerm, memberOf, author, installationRef string) *run.Stage {
	stage := seedPredicateStage(rr, au, count, minPerm, memberOf, author)
	rr.mu.Lock()
	rr.runs[stage.RunID].InstallationRef = &installationRef
	rr.mu.Unlock()
	return stage
}

// decodeApprovalError decodes the {"error":{code,details}} envelope of a
// refused approval response.
func decodeApprovalError(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal error body: %v\n%s", err, w.Body.String())
	}
	return body.Error.Code, body.Error.Details
}

// assertNoPredicateRejectionAudit fails if any approval_predicate_rejected
// audit entry was appended: on the unconfigured branch the predicate was
// never EVALUATED, so no rejection may be recorded (#3466).
func assertNoPredicateRejectionAudit(t *testing.T, au *approvalAuditFake) {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category == "approval_predicate_rejected" {
			t.Fatalf("an approval_predicate_rejected entry was written, want none (the predicate was never evaluated): %+v", e)
		}
	}
}

// predicateRejectionSnapshot returns the predicate_snapshot object of the
// approval_predicate_rejected audit entry for subject, failing if none exists.
func predicateRejectionSnapshot(t *testing.T, au *approvalAuditFake, subject string) map[string]any {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category != "approval_predicate_rejected" || e.ActorSubject == nil || *e.ActorSubject != subject {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("unmarshal rejection payload: %v", err)
		}
		snap, _ := payload["predicate_snapshot"].(map[string]any)
		return snap
	}
	t.Fatalf("no approval_predicate_rejected entry for %q in %+v", subject, au.appended)
	return nil
}

// TestSubmitApproval_Predicate_MinPermissionRejected pins mode (1): a
// min_permission:maintain gate + a submitter resolving to write is refused
// 403 approver_predicate_unmet, the gate is NOT advanced, and a rejection
// predicate_snapshot records resolved=write / required=maintain /
// result=rejected. No approval row is inserted.
func TestSubmitApproval_Predicate_MinPermissionRejected(t *testing.T) {
	s, ar, rr, au, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionWrite})
	stage := seedPredicateStage(rr, au, 1, "maintain", "", "github:author")

	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "approver_predicate_unmet") {
		t.Errorf("body missing approver_predicate_unmet: %s", w.Body.String())
	}
	rows, _ := ar.ListForStage(context.Background(), stage.ID)
	if len(rows) != 0 {
		t.Errorf("rejected approve inserted %d rows, want 0", len(rows))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (no advance)", got)
	}
	snap := predicateRejectionSnapshot(t, au, "github:r1")
	if snap["result"] != "rejected" || snap["min_permission"] != "maintain" || snap["resolved_permission"] != "write" {
		t.Errorf("rejection snapshot = %v, want result=rejected min=maintain resolved=write", snap)
	}
}

// TestSubmitApproval_Predicate_MemberOfRejected pins mode (2): a
// member_of:acme/reviewers gate + a non-member submitter is refused 403, and
// the rejection snapshot records the ref + result.
func TestSubmitApproval_Predicate_MemberOfRejected(t *testing.T) {
	s, ar, rr, au, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{member: false})
	stage := seedPredicateStage(rr, au, 1, "", "acme/reviewers", "github:author")

	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "approver_predicate_unmet") {
		t.Errorf("body missing approver_predicate_unmet: %s", w.Body.String())
	}
	if len(ar.all) != 0 {
		t.Errorf("rejected approve inserted %d rows, want 0", len(ar.all))
	}
	snap := predicateRejectionSnapshot(t, au, "github:r1")
	if snap["result"] != "rejected" || snap["member_of"] != "acme/reviewers" || snap["member_resolved"] != false {
		t.Errorf("rejection snapshot = %v, want result=rejected member_of=acme/reviewers member_resolved=false", snap)
	}
}

// TestSubmitApproval_Predicate_PermissionUnavailable pins mode (3): a
// PermissionLevel forge error fails the gate closed with a retryable 503
// forge_unavailable (next_actions non-empty), inserts no approval row, and
// does not transition the gate.
func TestSubmitApproval_Predicate_PermissionUnavailable(t *testing.T) {
	s, ar, rr, au, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{permErr: identity.ErrRateLimited})
	stage := seedPredicateStage(rr, au, 1, "write", "", "github:author")

	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal error body: %v\n%s", err, w.Body.String())
	}
	if body.Error.Code != "forge_unavailable" {
		t.Errorf("code = %q, want forge_unavailable", body.Error.Code)
	}
	if body.Error.Details["retryable"] != true {
		t.Errorf("details.retryable = %v, want true", body.Error.Details["retryable"])
	}
	if na, _ := body.Error.Details["next_actions"].([]any); len(na) == 0 {
		t.Errorf("details.next_actions is empty: %v", body.Error.Details)
	}
	if len(ar.all) != 0 {
		t.Errorf("unavailable approve inserted %d rows, want 0", len(ar.all))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (no advance)", got)
	}
}

// TestSubmitApproval_Predicate_MembershipUnavailable pins mode (4): a
// ResolveMembership forge error drives the same 503 unavailability path.
func TestSubmitApproval_Predicate_MembershipUnavailable(t *testing.T) {
	s, ar, rr, au, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, memberErr: errors.New("timeout")})
	stage := seedPredicateStage(rr, au, 1, "write", "acme/reviewers", "github:author")

	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal error body: %v\n%s", err, w.Body.String())
	}
	if body.Error.Code != "forge_unavailable" {
		t.Errorf("code = %q, want forge_unavailable", body.Error.Code)
	}
	// The membership predicate is the one that failed (permission satisfied).
	if body.Error.Details["predicate"] != "member_of" {
		t.Errorf("details.predicate = %v, want member_of", body.Error.Details["predicate"])
	}
	if len(ar.all) != 0 {
		t.Errorf("unavailable approve inserted %d rows, want 0", len(ar.all))
	}
}

// TestSubmitApproval_Predicate_SatisfiedRecordsSnapshot pins mode (5): a
// satisfied predicate (perm=admin + member=true) lets the approve proceed;
// the approval_submitted predicate_snapshot records resolved_permission=admin,
// member_resolved=true, predicate_result=satisfied, and the gate advances at
// the distinct count.
func TestSubmitApproval_Predicate_SatisfiedRecordsSnapshot(t *testing.T) {
	s, _, rr, au, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
	stage := seedPredicateStage(rr, au, 1, "write", "acme/reviewers", "github:author")

	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded (count=1 quorum reached)", got)
	}
	payload := approvalPayloadFor(t, au, "github:r1")
	snap, _ := payload["predicate_snapshot"].(map[string]any)
	if snap["resolved_permission"] != "admin" {
		t.Errorf("resolved_permission = %v, want admin", snap["resolved_permission"])
	}
	if snap["member_resolved"] != true {
		t.Errorf("member_resolved = %v, want true", snap["member_resolved"])
	}
	if snap["predicate_result"] != "satisfied" {
		t.Errorf("predicate_result = %v, want satisfied", snap["predicate_result"])
	}
}

// TestSubmitApproval_Predicate_NoCacheAcrossEvents pins mode (6): two
// approval events each make their own forge calls — the fake's per-method
// counters increment exactly once per event (proving no result is cached or
// reused between requests).
func TestSubmitApproval_Predicate_NoCacheAcrossEvents(t *testing.T) {
	s, _, rr, au, idp := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
	stage := seedPredicateStage(rr, au, 2, "write", "acme/reviewers", "github:author")

	for i, subject := range []string{"github:r1", "github:r2"} {
		w := submitApprovalAs(t, s, stage.ID, subject, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200:\n%s", subject, w.Code, w.Body.String())
		}
		wantCalls := i + 1
		if idp.permCalls != wantCalls || idp.memberCalls != wantCalls {
			t.Errorf("after %s: perm %d / member %d, want %d/%d",
				subject, idp.permCalls, idp.memberCalls, wantCalls, wantCalls)
		}
	}
}

// TestSubmitApproval_Predicate_AgentSubmitterSkipped pins mode (7): an
// agent-kind submitter against a predicate gate SKIPS forge resolution
// (permCalls==0) — recorded-but-never-counted as today, no 403.
func TestSubmitApproval_Predicate_AgentSubmitterSkipped(t *testing.T) {
	s, _, rr, au, idp := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionNone, member: false})
	stage := seedPredicateStage(rr, au, 2, "write", "acme/reviewers", "github:author")

	agent := operatorrole.CampaignActorSubject
	w := submitApprovalAs(t, s, stage.ID, agent, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("agent status = %d, want 200 (recorded, not forge-gated):\n%s", w.Code, w.Body.String())
	}
	if idp.permCalls != 0 || idp.memberCalls != 0 {
		t.Errorf("agent submission called forge (perm %d / member %d), want 0/0", idp.permCalls, idp.memberCalls)
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (agent not counted)", got)
	}
}

// TestSubmitApproval_Predicate_BackCompatNoBlock pins mode (8): a gate with
// no approvals block (legacy) makes ZERO IdentityProvider calls and keeps
// first-vote-advances.
func TestSubmitApproval_Predicate_BackCompatNoBlock(t *testing.T) {
	s, _, rr, au, idp := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionNone, member: false})
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	stage.Type = run.StageTypeImplement
	rr.mu.Unlock()
	rr.seedRun(&run.Run{
		ID:           stage.RunID,
		Repo:         "acme/repo",
		WorkflowID:   "feature_change",
		WorkflowSpec: []byte(approvalGateSpec),
	})
	_ = au

	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if idp.permCalls != 0 || idp.memberCalls != 0 {
		t.Errorf("legacy gate called forge (perm %d / member %d), want 0/0", idp.permCalls, idp.memberCalls)
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded (first vote advances)", got)
	}
}

// TestSubmitApproval_Predicate_RealGitHubProvider_EndToEnd is the binding
// approval condition: it wires the REAL identity.GitHubIdentityProvider —
// pointed at an httptest mock GitHub — through the POST .../approvals
// handler, exercising the full HTTP-to-gate path over actual HTTP once. A
// min_permission:maintain gate whose collaborator-permission endpoint
// resolves to "write" must reject the approver 403 approver_predicate_unmet
// and record the resolved tier (write) in the predicate_snapshot.
func TestSubmitApproval_Predicate_RealGitHubProvider_EndToEnd(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/repo/collaborators/octocat/permission",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"role_name":"write"}`))
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	idp := identity.NewGitHubIdentityProvider("test-client", nil,
		identity.WithBaseURLs(srv.URL, srv.URL))

	ar := newFakeApprovalRepo()
	rr := newApprovalRunRepo()
	au := newApprovalAuditFake()
	s := New(Config{
		Addr:             "127.0.0.1:0",
		ApprovalRepo:     ar,
		RunRepo:          rr,
		AuditRepo:        au,
		IdentityProvider: idp,
	})

	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.mu.Lock()
	stage.Type = run.StageTypeAcceptance
	rr.mu.Unlock()
	rr.seedRun(&run.Run{
		ID:           stage.RunID,
		Repo:         "acme/repo",
		WorkflowID:   "feature_change",
		WorkflowSpec: quorumPredicateSpec(1, "maintain", ""),
	})
	// An arbitrary user-kind entry no longer resolves an author (#2358), so
	// the change-author seed must carry the authorship category.
	au.seedRunEntries(stage.RunID, vouchEntry("github:author"))

	w := submitApprovalAs(t, s, stage.ID, "github:octocat", `{"decision":"approve"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "approver_predicate_unmet") {
		t.Errorf("body missing approver_predicate_unmet: %s", w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (rejected, no advance)", got)
	}
	// The resolved tier came over real HTTP from the mock GitHub.
	snap := predicateRejectionSnapshot(t, au, "github:octocat")
	if snap["resolved_permission"] != "write" {
		t.Errorf("resolved_permission = %v, want write (mapped over real HTTP)", snap["resolved_permission"])
	}
	if snap["min_permission"] != "maintain" {
		t.Errorf("min_permission = %v, want maintain", snap["min_permission"])
	}
}

// --- per-forge predicate routing (E45.49 / #3466) --------------------------

// TestSubmitApproval_Predicate_GitLabForge_RoutesToGitLabProvider pins the
// #3466 routing end to end through the HTTP handler: a run whose
// InstallationRef names the gitlab forge resolves min_permission against the
// gitlab entry of cfg.IdentityProviders, never the GitHub singleton — which
// here denies everyone, so a mis-route would 403.
func TestSubmitApproval_Predicate_GitLabForge_RoutesToGitLabProvider(t *testing.T) {
	gh := &fakeIdentityProvider{perm: identity.PermissionNone}
	gl := &fakeIdentityProvider{perm: identity.PermissionMaintain}
	s, _, rr, au := newApprovalServerWithIdentityMap(t, gh,
		map[string]identity.IdentityProvider{identity.ProviderGitLab: gl})
	stage := seedPredicateStageForForge(rr, au, 1, "write", "", "gitlab:author", "gitlab:42")

	w := submitApprovalAs(t, s, stage.ID, "gitlab:alice", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded (count=1 quorum reached)", got)
	}
	if gl.permCalls != 1 || gh.permCalls != 0 {
		t.Errorf("permCalls = gitlab %d / github %d, want 1 / 0", gl.permCalls, gh.permCalls)
	}
	payload := approvalPayloadFor(t, au, "gitlab:alice")
	snap, _ := payload["predicate_snapshot"].(map[string]any)
	if snap["resolved_permission"] != "maintain" {
		t.Errorf("resolved_permission = %v, want maintain (from the gitlab provider)", snap["resolved_permission"])
	}
}

// TestSubmitApproval_Predicate_GitLabForge_MemberOf is the member_of twin of
// the routing pin above.
func TestSubmitApproval_Predicate_GitLabForge_MemberOf(t *testing.T) {
	gh := &fakeIdentityProvider{member: false}
	gl := &fakeIdentityProvider{member: true}
	s, _, rr, au := newApprovalServerWithIdentityMap(t, gh,
		map[string]identity.IdentityProvider{identity.ProviderGitLab: gl})
	stage := seedPredicateStageForForge(rr, au, 1, "", "acme/reviewers", "gitlab:author", "gitlab:42")

	w := submitApprovalAs(t, s, stage.ID, "gitlab:alice", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if gl.memberCalls != 1 || gh.memberCalls != 0 {
		t.Errorf("memberCalls = gitlab %d / github %d, want 1 / 0", gl.memberCalls, gh.memberCalls)
	}
	payload := approvalPayloadFor(t, au, "gitlab:alice")
	snap, _ := payload["predicate_snapshot"].(map[string]any)
	if snap["member_resolved"] != true {
		t.Errorf("member_resolved = %v, want true (from the gitlab provider)", snap["member_resolved"])
	}
}

// TestSubmitApproval_Predicate_Unconfigured_503NotRejected pins the #3466
// failure shape: with NO identity provider (New's NoOp default, which is
// never seeded into the map) a min_permission gate must answer 503
// forge_unavailable / reason identity_provider_unconfigured / retryable
// false — NOT the misleading 403 approver_predicate_unmet a NoOp's clean
// deny produced — insert no row, leave the stage untouched, and write no
// approval_predicate_rejected audit entry.
func TestSubmitApproval_Predicate_Unconfigured_503NotRejected(t *testing.T) {
	s, ar, rr, au := newApprovalServerWithIdentityMap(t, nil, nil)
	stage := seedPredicateStage(rr, au, 1, "write", "", "github:author")

	w := submitApprovalAs(t, s, stage.ID, "github:r1", `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	code, details := decodeApprovalError(t, w)
	if code != "forge_unavailable" {
		t.Errorf("code = %q, want forge_unavailable", code)
	}
	if details["reason"] != "identity_provider_unconfigured" {
		t.Errorf("details.reason = %v, want identity_provider_unconfigured", details["reason"])
	}
	if details["retryable"] != false {
		t.Errorf("details.retryable = %v, want false", details["retryable"])
	}
	if details["forge"] != identity.ProviderGitHub {
		t.Errorf("details.forge = %v, want github", details["forge"])
	}
	if details["predicate"] != "min_permission" {
		t.Errorf("details.predicate = %v, want min_permission", details["predicate"])
	}
	na, _ := details["next_actions"].([]any)
	if len(na) != 1 || !strings.Contains(na[0].(string), "FISHHAWKD_OAUTH_CLIENT_ID") {
		t.Errorf("details.next_actions = %v, want the github env-var hint", details["next_actions"])
	}
	if len(ar.all) != 0 {
		t.Errorf("unconfigured approve inserted %d rows, want 0", len(ar.all))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (no advance)", got)
	}
	assertNoPredicateRejectionAudit(t, au)
}

// TestSubmitApproval_Predicate_GitLabRun_GitHubOnlyProvider_503 pins the
// issue's exact deployment: a GitHub provider IS configured, the run is on
// gitlab, and the gate must name the gitlab misconfiguration rather than
// answer with the GitHub provider's (irrelevant) verdict.
func TestSubmitApproval_Predicate_GitLabRun_GitHubOnlyProvider_503(t *testing.T) {
	gh := &fakeIdentityProvider{perm: identity.PermissionAdmin, member: true}
	s, ar, rr, au := newApprovalServerWithIdentityMap(t, gh, nil)
	stage := seedPredicateStageForForge(rr, au, 1, "write", "", "gitlab:author", "gitlab:42")

	w := submitApprovalAs(t, s, stage.ID, "gitlab:alice", `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	code, details := decodeApprovalError(t, w)
	if code != "forge_unavailable" {
		t.Errorf("code = %q, want forge_unavailable", code)
	}
	if details["reason"] != "identity_provider_unconfigured" {
		t.Errorf("details.reason = %v, want identity_provider_unconfigured", details["reason"])
	}
	if details["retryable"] != false {
		t.Errorf("details.retryable = %v, want false", details["retryable"])
	}
	if details["forge"] != identity.ProviderGitLab {
		t.Errorf("details.forge = %v, want gitlab", details["forge"])
	}
	na, _ := details["next_actions"].([]any)
	if len(na) != 1 || !strings.Contains(na[0].(string), "FISHHAWKD_GITLAB_BASE_URL") {
		t.Errorf("details.next_actions = %v, want the gitlab env-var hint", details["next_actions"])
	}
	if gh.permCalls != 0 {
		t.Errorf("github permCalls = %d, want 0 (the github provider must not answer for a gitlab run)", gh.permCalls)
	}
	if len(ar.all) != 0 {
		t.Errorf("unconfigured approve inserted %d rows, want 0", len(ar.all))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (no advance)", got)
	}
	assertNoPredicateRejectionAudit(t, au)
}

// checkApprovalPredicatesFn is the fully-qualified direct-caller name
// callerScopedGetRunFailRepo matches to land a GetRun failure on exactly the
// checkApprovalPredicates predicate-site read (#3502). Verified empirically
// via runtime.FuncForPC against a live call.
const checkApprovalPredicatesFn = "github.com/kuhlman-labs/fishhawk/backend/internal/server.(*Server).checkApprovalPredicates"

// TestCheckApprovalPredicates_RunReadError_FailsClosed503 pins the #3502 fix
// at the direct-call layer: a member_of-only GitLab gate whose run-row read
// fails transiently must refuse with a retryable 503 forge_unavailable
// (reason run_row_unreadable) BEFORE the forge is derived — never fall
// through to the github default (which would consult the wrong provider, the
// #3466 misdiagnosis class). gh is the singleton that would WRONGLY credit
// the approver if consulted; gl is the correct (but never-reached) provider.
func TestCheckApprovalPredicates_RunReadError_FailsClosed503(t *testing.T) {
	gh := &fakeIdentityProvider{member: false}
	gl := &fakeIdentityProvider{member: true}
	s, _, rr, au := newApprovalServerWithIdentityMap(t, gh,
		map[string]identity.IdentityProvider{identity.ProviderGitLab: gl})
	stage := seedPredicateStageForForge(rr, au, 1, "", "acme/reviewers", "gitlab:author", "gitlab:42")

	fake := &callerScopedGetRunFailRepo{approvalRunRepo: rr, fn: checkApprovalPredicatesFn,
		err: errors.New("dial tcp: connection reset by peer")}
	s.cfg.RunRepo = fake

	req := httptest.NewRequest(http.MethodPost, "/v0/stages/x/approvals", nil)
	w := httptest.NewRecorder()
	res, ok := s.checkApprovalPredicates(w, req, stage, "gitlab:alice", false)
	if ok {
		t.Fatalf("ok = true, want false — a run-row read failure must refuse before the forge is derived")
	}
	if res != nil {
		t.Errorf("resolution = %v, want nil on a refusal", res)
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	code, details := decodeApprovalError(t, w)
	if code != "forge_unavailable" {
		t.Errorf("code = %q, want forge_unavailable", code)
	}
	if details["retryable"] != true {
		t.Errorf("details.retryable = %v, want true", details["retryable"])
	}
	if details["reason"] != "run_row_unreadable" {
		t.Errorf("details.reason = %v, want run_row_unreadable", details["reason"])
	}
	if details["predicate"] != "member_of" {
		t.Errorf("details.predicate = %v, want member_of", details["predicate"])
	}
	if fake.Fired() != 1 {
		t.Fatalf("fake.Fired() = %d, want 1 — the fixture never landed on the predicate-site read (a rename of checkApprovalPredicates?)", fake.Fired())
	}
	if gh.memberCalls != 0 || gl.memberCalls != 0 {
		t.Errorf("memberCalls = github %d / gitlab %d, want 0/0 (no provider consulted on an unreadable run row)", gh.memberCalls, gl.memberCalls)
	}
	assertNoPredicateRejectionAudit(t, au)

	t.Run("control: a non-matching caller name leaves the fixture inert (happy path 200)", func(t *testing.T) {
		gh2 := &fakeIdentityProvider{member: false}
		gl2 := &fakeIdentityProvider{member: true}
		s2, _, rr2, au2 := newApprovalServerWithIdentityMap(t, gh2,
			map[string]identity.IdentityProvider{identity.ProviderGitLab: gl2})
		stage2 := seedPredicateStageForForge(rr2, au2, 1, "", "acme/reviewers", "gitlab:author", "gitlab:42")
		control := &callerScopedGetRunFailRepo{approvalRunRepo: rr2, fn: "no.such.function",
			err: errors.New("unreachable")}
		s2.cfg.RunRepo = control

		req2 := httptest.NewRequest(http.MethodPost, "/v0/stages/x/approvals", nil)
		w2 := httptest.NewRecorder()
		res2, ok2 := s2.checkApprovalPredicates(w2, req2, stage2, "gitlab:alice", false)
		if !ok2 {
			t.Fatalf("ok = false, want true — a non-matching fn must leave the fixture inert:\n%s", w2.Body.String())
		}
		if res2 == nil || res2.MemberResolved == nil || !*res2.MemberResolved {
			t.Errorf("resolution = %v, want a satisfied member_of resolution against the gitlab provider", res2)
		}
		if control.Fired() != 0 {
			t.Errorf("control.Fired() = %d, want 0", control.Fired())
		}
	})
}

// TestSubmitApproval_RunReadError_MemberOf_GitLabRun_503NotMisrouted is the
// cross-boundary twin of the direct-call test above, driven through the real
// POST /v0/stages/{id}/approvals handler. Pre-fix, this exact fixture answers
// 403 approver_predicate_unmet via the github singleton — the misdiagnosis
// #3502 closes: a transient run-row read failure must never be silently
// treated as "forge is github".
func TestSubmitApproval_RunReadError_MemberOf_GitLabRun_503NotMisrouted(t *testing.T) {
	gh := &fakeIdentityProvider{member: false}
	gl := &fakeIdentityProvider{member: true}
	s, ar, rr, au := newApprovalServerWithIdentityMap(t, gh,
		map[string]identity.IdentityProvider{identity.ProviderGitLab: gl})
	stage := seedPredicateStageForForge(rr, au, 1, "", "acme/reviewers", "gitlab:author", "gitlab:42")

	fake := &callerScopedGetRunFailRepo{approvalRunRepo: rr, fn: checkApprovalPredicatesFn,
		err: errors.New("dial tcp: connection reset by peer")}
	s.cfg.RunRepo = fake

	w := submitApprovalAs(t, s, stage.ID, "gitlab:alice", `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (pre-fix: 403 approver_predicate_unmet via the github singleton):\n%s", w.Code, w.Body.String())
	}
	code, details := decodeApprovalError(t, w)
	if code != "forge_unavailable" {
		t.Errorf("code = %q, want forge_unavailable", code)
	}
	if details["retryable"] != true {
		t.Errorf("details.retryable = %v, want true", details["retryable"])
	}
	if details["reason"] != "run_row_unreadable" {
		t.Errorf("details.reason = %v, want run_row_unreadable", details["reason"])
	}
	if len(ar.all) != 0 {
		t.Errorf("approvals inserted = %d, want 0", len(ar.all))
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (no advance)", got)
	}
	if gh.memberCalls != 0 || gl.memberCalls != 0 {
		t.Errorf("memberCalls = github %d / gitlab %d, want 0/0", gh.memberCalls, gl.memberCalls)
	}
	if fake.Fired() < 1 {
		t.Fatalf("fake.Fired() = %d, want >= 1", fake.Fired())
	}
	assertNoPredicateRejectionAudit(t, au)
}

// TestSubmitApproval_RunReadError_MinPermission_GitLabRun_503 is the
// min_permission-only sibling of the member_of test above, proving the
// run-row-unreadable branch precedes the empty-repo unavailable shadow: with
// no forge derivable at all, details.predicate must report min_permission
// (mirroring resolvePredicates' own evaluation order) and details.reason must
// be run_row_unreadable, not the pre-existing empty-repo "unavailable" shape.
func TestSubmitApproval_RunReadError_MinPermission_GitLabRun_503(t *testing.T) {
	gh := &fakeIdentityProvider{perm: identity.PermissionAdmin}
	gl := &fakeIdentityProvider{perm: identity.PermissionWrite}
	s, ar, rr, au := newApprovalServerWithIdentityMap(t, gh,
		map[string]identity.IdentityProvider{identity.ProviderGitLab: gl})
	stage := seedPredicateStageForForge(rr, au, 1, "write", "", "gitlab:author", "gitlab:42")

	fake := &callerScopedGetRunFailRepo{approvalRunRepo: rr, fn: checkApprovalPredicatesFn,
		err: errors.New("dial tcp: connection reset by peer")}
	s.cfg.RunRepo = fake

	w := submitApprovalAs(t, s, stage.ID, "gitlab:alice", `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	code, details := decodeApprovalError(t, w)
	if code != "forge_unavailable" {
		t.Errorf("code = %q, want forge_unavailable", code)
	}
	if details["reason"] != "run_row_unreadable" {
		t.Errorf("details.reason = %v, want run_row_unreadable", details["reason"])
	}
	if details["predicate"] != "min_permission" {
		t.Errorf("details.predicate = %v, want min_permission", details["predicate"])
	}
	if gh.permCalls != 0 || gl.permCalls != 0 {
		t.Errorf("permCalls = github %d / gitlab %d, want 0/0", gh.permCalls, gl.permCalls)
	}
	if len(ar.all) != 0 {
		t.Errorf("approvals inserted = %d, want 0", len(ar.all))
	}
	if fake.Fired() < 1 {
		t.Fatalf("fake.Fired() = %d, want >= 1", fake.Fired())
	}
}

// TestSubmitApproval_Predicate_RealGitLabProvider_EndToEnd is the #3466
// cross-layer test, mirroring TestSubmitApproval_Predicate_RealGitHubProvider_EndToEnd:
// HTTP handler → run-row forge derivation → cfg.IdentityProviders → the REAL
// identity.GitLabIdentityProvider → an httptest GitLab whose
// /api/v4/projects/{id}/members/all (id path-escaped, "acme%2Frepo") reports
// alice at access_level 40 (Maintainer). A min_permission:maintain gate must
// accept her, with the GitHub singleton (denying everyone) never consulted.
func TestSubmitApproval_Predicate_RealGitLabProvider_EndToEnd(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/v4/projects/acme%2Frepo/members/all" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "glpat-test" {
			t.Errorf("PRIVATE-TOKEN = %q, want the deployment token", got)
		}
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"username":"alice","access_level":40}]`))
	}))
	t.Cleanup(srv.Close)

	gl := identity.NewGitLabIdentityProvider(srv.URL, "client",
		func(context.Context) (string, error) { return "glpat-test", nil })
	gh := &fakeIdentityProvider{perm: identity.PermissionNone}
	s, _, rr, au := newApprovalServerWithIdentityMap(t, gh,
		map[string]identity.IdentityProvider{identity.ProviderGitLab: gl})
	stage := seedPredicateStageForForge(rr, au, 1, "maintain", "", "gitlab:author", "gitlab:42")

	w := submitApprovalAs(t, s, stage.ID, "gitlab:alice", `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if hits != 1 {
		t.Errorf("gitlab members/all hits = %d, want 1", hits)
	}
	if gh.permCalls != 0 {
		t.Errorf("github permCalls = %d, want 0", gh.permCalls)
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded", got)
	}
	payload := approvalPayloadFor(t, au, "gitlab:alice")
	snap, _ := payload["predicate_snapshot"].(map[string]any)
	if snap["resolved_permission"] != "maintain" {
		t.Errorf("resolved_permission = %v, want maintain (mapped from access_level 40 over real HTTP)", snap["resolved_permission"])
	}
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*orchestratorRepo) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*approvalRunRepo) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// --- escalation enforcement at the approval gate (E53.4 / #2227) ------------

// escalationApprovalSpecYAML declares a plan approval gate at a BASELINE of
// count 1 with no forge predicate, plus one escalation raising the count to 2
// and adding a `member_of` group. The predicate matches on `trigger: [diff]`,
// which every v0 trigger source maps to, so the escalation fires without a
// plan artifact — the approval harness wires no artifact repository, and the
// paths half of the predicate is covered end to end in escalation_gate_test.go.
const escalationApprovalSpecYAML = `version: "2"
workflows:
  feature_change:
    escalations:
      - match:
          trigger: [diff]
        require:
          approvals:
            count: 2
            member_of: acme/security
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

// seedEscalationApprovalRun wires a gated plan stage whose run row carries the
// given cached spec, so fetchApprovalsForStage and the escalation resolver both
// read the same immutable bytes.
func seedEscalationApprovalRun(t *testing.T, rr *approvalRunRepo, specYAML string) *run.Stage {
	t.Helper()
	if _, err := spec.ParseBytes([]byte(specYAML)); err != nil {
		t.Fatalf("fixture spec does not parse: %v", err)
	}
	stage := rr.seedStage(run.StageStateAwaitingApproval)
	rr.seedRun(&run.Run{
		ID: stage.RunID, State: run.StateRunning, Repo: "acme/repo",
		WorkflowID: "feature_change", WorkflowSpec: []byte(specYAML),
		TriggerSource: run.TriggerCLI,
	})
	return stage
}

// TestSubmitApproval_Escalation_RaisesCountAndMembership is the CROSS-BOUNDARY
// test the plan calls for: a real approval driven through the HTTP approve
// path on a run whose cached spec declares a firing escalation, asserting end
// to end that (a) the first approval does NOT advance the stage because the
// escalated count is 2 where the gate baseline is 1, (b) a submitter outside
// the escalated group is refused at the pre-Submit 403, and (c) the second
// eligible in-group approval advances it.
func TestSubmitApproval_Escalation_RaisesCountAndMembership(t *testing.T) {
	t.Run("escalated count: the first approval does not advance", func(t *testing.T) {
		s, _, rr, _, _ := newApprovalServerWithIdentity(t,
			&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
		stage := seedEscalationApprovalRun(t, rr, escalationApprovalSpecYAML)

		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if stage.State != run.StageStateAwaitingApproval {
			t.Fatalf("stage = %q, want still awaiting_approval — the escalated count of 2 was not enforced", stage.State)
		}
	})

	t.Run("control: the SAME gate without the escalation advances on the first approval", func(t *testing.T) {
		s, _, rr, _, _ := newApprovalServerWithIdentity(t,
			&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
		unescalated := strings.Replace(escalationApprovalSpecYAML, `    escalations:
      - match:
          trigger: [diff]
        require:
          approvals:
            count: 2
            member_of: acme/security
`, "", 1)
		stage := seedEscalationApprovalRun(t, rr, unescalated)

		if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if stage.State != run.StageStateSucceeded {
			t.Fatalf("stage = %q, want succeeded — without this control the escalated-count assertion proves nothing", stage.State)
		}
	})

	t.Run("escalated member_of: a non-member is refused at the pre-Submit 403", func(t *testing.T) {
		// The gate itself declares NO member_of; the escalation added one, so
		// this refusal exists only because the raise is applied BEFORE the
		// "is this gate predicate-guarded" test.
		s, ar, rr, _, idp := newApprovalServerWithIdentity(t,
			&fakeIdentityProvider{perm: identity.PermissionAdmin, member: false})
		stage := seedEscalationApprovalRun(t, rr, escalationApprovalSpecYAML)

		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "acme/security") {
			t.Errorf("403 body does not name the escalated group: %s", w.Body.String())
		}
		if idp.memberCalls != 1 {
			t.Errorf("memberCalls = %d, want 1", idp.memberCalls)
		}
		if n := len(ar.all); n != 0 {
			t.Errorf("approval rows inserted = %d, want 0 (the refusal is pre-Submit)", n)
		}
	})

	t.Run("two eligible in-group approvals advance the gate", func(t *testing.T) {
		s, _, rr, _, _ := newApprovalServerWithIdentity(t,
			&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
		stage := seedEscalationApprovalRun(t, rr, escalationApprovalSpecYAML)

		if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusOK {
			t.Fatalf("first approval status = %d:\n%s", w.Code, w.Body.String())
		}
		if stage.State != run.StageStateAwaitingApproval {
			t.Fatalf("stage advanced on the first approval")
		}
		req := httptest.NewRequest(http.MethodPost,
			fmt.Sprintf("/v0/stages/%s/approvals", stage.ID), strings.NewReader(`{"decision":"approve"}`))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("stage_id", stage.ID.String())
		w := httptest.NewRecorder()
		s.handleSubmitApproval(w, withEscalationApprover(req, "github:second-approver"))
		if w.Code != http.StatusOK {
			t.Fatalf("second approval status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if stage.State != run.StageStateSucceeded {
			t.Errorf("stage = %q, want succeeded once the escalated quorum of 2 is reached", stage.State)
		}
	})
}

// TestSubmitApproval_Escalation_NonMatchingClearsAtBaseline is the missing
// end-to-end control (#2227 fixup): a change the escalation predicate does NOT
// match clears the gate at its BASELINE and resolves NO forge membership. The
// escalation matches on `labels: [security]`, which the seeded run's (absent)
// issue labels never satisfy, so nothing fires: the gate's baseline is count 1
// with no forge predicate, the first vote advances, and the IdentityProvider is
// never called. The submitter resolves member:false, so a spurious escalation
// (or an unintended membership resolution) would 403 rather than pass — which
// is what makes the "advances with zero forge calls" assertion meaningful.
func TestSubmitApproval_Escalation_NonMatchingClearsAtBaseline(t *testing.T) {
	s, ar, rr, _, idp := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: false})
	nonMatching := strings.Replace(escalationApprovalSpecYAML,
		"          trigger: [diff]", "          labels: [security]", 1)
	stage := seedEscalationApprovalRun(t, rr, nonMatching)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (non-matching change clears at baseline):\n%s", w.Code, w.Body.String())
	}
	if stage.State != run.StageStateSucceeded {
		t.Fatalf("stage = %q, want succeeded — the escalation did not match, so the baseline count of 1 advances on the first vote", stage.State)
	}
	if idp.permCalls != 0 || idp.memberCalls != 0 {
		t.Errorf("non-matching change resolved forge predicates: perm %d / member %d, want 0/0 (no membership resolution)", idp.permCalls, idp.memberCalls)
	}
	if n := len(ar.all); n != 1 {
		t.Errorf("approval rows inserted = %d, want 1 (the baseline vote advanced)", n)
	}
}

// TestSubmitApproval_Escalation_PlanUnreadable_FailsClosed drives the
// reachable fail-closed mode through the real HTTP approve path: a
// paths-bearing escalation is declared but the run's approved plan cannot be
// read (the harness's fixture artifact store seeds no plan and withholds its
// synthesized one from a run declaring a paths escalation), so the gate
// returns a retryable 503 rather than advancing UNESCALATED.
//
// The sibling Match-error mode is asserted at resolveEscalations
// (TestResolveEscalations_MatchError_FailsClosed) rather than here on purpose:
// spec validation rejects a malformed glob at ParseBytes, so a malformed
// declaration cannot survive a cached-spec parse to reach this handler. That
// branch is defence-in-depth for a spec that bypassed validation, and the unit
// test is where it is reachable.
func TestSubmitApproval_Escalation_PlanUnreadable_FailsClosed(t *testing.T) {
	s, ar, rr, _, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
	pathsSpec := strings.Replace(escalationApprovalSpecYAML,
		"          trigger: [diff]", `          paths: ["backend/**"]`, 1)
	stage := seedEscalationApprovalRun(t, rr, pathsSpec)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "escalation_unevaluable") {
		t.Errorf("503 body does not name the escalation failure: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"retryable":true`) {
		t.Errorf("503 body is not marked retryable: %s", w.Body.String())
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage = %q, want still awaiting_approval", stage.State)
	}
	if n := len(ar.all); n != 0 {
		t.Errorf("approval rows inserted = %d, want 0", n)
	}
}

// countOnlyEscalationSpecYAML is the #2374 bypass shape: the gate's BASELINE
// carries the membership requirement (`member_of: acme/platform`) and the
// escalation raises the COUNT ONLY. Composing that escalation against a nil
// baseline yields "count 2, no membership at all" — the requirement the gate
// must never enforce, and the one a count-only escalation gives
// countEscalatedForgeApprovers no escalated forge predicate to re-resolve at
// count time.
func countOnlyEscalationSpecYAML(t *testing.T) string {
	t.Helper()
	s := strings.Replace(escalationApprovalSpecYAML,
		"            count: 2\n            member_of: acme/security\n",
		"            count: 2\n", 1)
	s = strings.Replace(s,
		"            approvals:\n              count: 1\n",
		"            approvals:\n              count: 1\n              member_of: acme/platform\n", 1)
	if strings.Contains(s, "acme/security") || !strings.Contains(s, "acme/platform") {
		t.Fatalf("count-only fixture did not substitute; the test would assert the wrong shape:\n%s", s)
	}
	return s
}

// TestCheckApprovalPredicates_FetchError_CountOnlyEscalation_FailsClosed is the
// #2374 defect pin. The gate's baseline declares `member_of: acme/platform`
// and a COUNT-ONLY escalation fires. With the baseline unreadable, the
// effective requirement is UNKNOWABLE — an escalation raises RELATIVE to the
// baseline — so the gate must refuse with the retryable 503 rather than
// enforce a baseline-less approximation.
//
// BEFORE this fix, effectiveApprovals(nil, escReq) composed to "count 2, no
// membership", which took the not-predicate-guarded early return and returned
// ok=true — admitting an out-of-group approver on the escalated count alone.
// The load-bearing assertions are therefore ok=false and the 503 body: both
// fail on the pre-fix code. The zero-forge-calls check is kept because it is
// cheap, but it discriminates nothing on its own — the pre-fix code also made
// zero forge calls, via that same early return (operator condition 2).
func TestCheckApprovalPredicates_FetchError_CountOnlyEscalation_FailsClosed(t *testing.T) {
	s, _, rr, _, idp := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: false})
	stage := seedEscalationApprovalRun(t, rr, countOnlyEscalationSpecYAML(t))
	// A stage type the workflow does not declare → fetchApprovalsForStage errors,
	// but the workflow-level escalation still fires.
	stage.Type = run.StageTypeAcceptance

	// Sanity: the fetch genuinely errors on this stage.
	if _, ferr := s.fetchApprovalsForStage(context.Background(), stage); ferr == nil {
		t.Fatal("fetchApprovalsForStage did not error; the test would not exercise the fetch-error branch")
	}

	req := httptest.NewRequest(http.MethodPost, "/v0/stages/x/approvals", nil)
	w := httptest.NewRecorder()
	res, ok := s.checkApprovalPredicates(w, req, stage, "github:outsider", false)
	if ok {
		t.Fatalf("checkApprovalPredicates ok = true, want false — an unreadable baseline under a count-only escalation drops the baseline's member_of and admits an out-of-group approver")
	}
	if res != nil {
		t.Errorf("resolution = %v, want nil on a refusal", res)
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "escalation_unevaluable") {
		t.Errorf("503 body does not name the failure code: %s", body)
	}
	if !strings.Contains(body, `"retryable":true`) {
		t.Errorf("503 body is not marked retryable: %s", body)
	}
	if !strings.Contains(body, `"reason":"baseline_unreadable"`) {
		t.Errorf("503 body does not distinguish the baseline-unreadable cause from the resolver-error one: %s", body)
	}
	if idp.permCalls != 0 || idp.memberCalls != 0 {
		t.Errorf("forge calls perm %d / member %d, want 0/0 (the requirement was never composed)", idp.permCalls, idp.memberCalls)
	}
}

// TestCheckApprovalPredicates_FetchError_PredicateEscalation_FailsClosed
// supersedes TestCheckApprovalPredicates_FetchError_EscalatedPredicateStillEnforced
// (#2227 fixup) under #2374. That test asserted a 403 — the escalated
// member_of ENFORCED against a nil baseline. That posture is the defect: an
// escalation raises RELATIVE to the baseline, so enforcing a nil-baseline
// composition silently drops whatever the baseline itself required. The gate
// now REFUSES instead of enforcing a partially-known requirement, so the
// vanished 403 assertion is intentional. A regression restoring nil-baseline
// enforcement re-opens the membership-bypass window this file closes.
//
// The fixture is unchanged from the superseded test: a stage whose Type is
// absent from the workflow (fetchApprovalsForStage returns "stage_type … not
// in workflow"), while escalationsForRun still reads the workflow's firing
// escalation off the same cached spec bytes — the exact ferr != nil ∧ escReq
// non-zero divergence.
func TestCheckApprovalPredicates_FetchError_PredicateEscalation_FailsClosed(t *testing.T) {
	s, ar, rr, _, idp := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: false})
	stage := seedEscalationApprovalRun(t, rr, escalationApprovalSpecYAML)
	stage.Type = run.StageTypeAcceptance

	// Sanity: the fetch genuinely errors on this stage.
	if _, ferr := s.fetchApprovalsForStage(context.Background(), stage); ferr == nil {
		t.Fatal("fetchApprovalsForStage did not error; the test would not exercise the fetch-error branch")
	}

	req := httptest.NewRequest(http.MethodPost, "/v0/stages/x/approvals", nil)
	w := httptest.NewRecorder()
	res, ok := s.checkApprovalPredicates(w, req, stage, "github:outsider", false)
	if ok {
		t.Fatalf("checkApprovalPredicates ok = true, want false — an unreadable baseline under a firing escalation must refuse")
	}
	if res != nil {
		t.Errorf("resolution = %v, want nil on a refusal", res)
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (was 403 before #2374):\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "escalation_unevaluable") {
		t.Errorf("503 body does not name the failure code: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"retryable":true`) {
		t.Errorf("503 body is not marked retryable: %s", w.Body.String())
	}
	if idp.memberCalls != 0 {
		t.Errorf("memberCalls = %d, want 0 — the gate must not resolve a requirement it cannot compute", idp.memberCalls)
	}
	if n := len(ar.all); n != 0 {
		t.Errorf("approval rows inserted = %d, want 0 (the refusal is pre-Submit)", n)
	}
}

// TestCheckApprovalPredicates_FetchError_NoEscalation_FailsOpen is the
// fail-OPEN control proving the escReq.IsZero() branch is byte-identical to
// today (#2374): the SAME forced fetch error on a run whose escalation does
// NOT fire returns (nil, true) with NOTHING written to the recorder. Without
// it, the new refusal could have swallowed the pre-existing baseline fail-open
// posture — which the operator ratified as out of scope — and no test would
// notice.
func TestCheckApprovalPredicates_FetchError_NoEscalation_FailsOpen(t *testing.T) {
	s, _, rr, _, idp := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: false})
	nonMatching := strings.Replace(escalationApprovalSpecYAML,
		"          trigger: [diff]", "          labels: [security]", 1)
	stage := seedEscalationApprovalRun(t, rr, nonMatching)
	stage.Type = run.StageTypeAcceptance

	if _, ferr := s.fetchApprovalsForStage(context.Background(), stage); ferr == nil {
		t.Fatal("fetchApprovalsForStage did not error; the test would not exercise the fetch-error branch")
	}

	req := httptest.NewRequest(http.MethodPost, "/v0/stages/x/approvals", nil)
	w := httptest.NewRecorder()
	res, ok := s.checkApprovalPredicates(w, req, stage, "github:outsider", false)
	if !ok {
		t.Fatalf("checkApprovalPredicates ok = false, want true — a fetch error with NO escalation firing keeps the pre-existing fail-open read:\n%s", w.Body.String())
	}
	if res != nil {
		t.Errorf("resolution = %v, want nil on the fail-open pass-through", res)
	}
	if w.Body.Len() != 0 {
		t.Errorf("wrote a response body on the fail-open path: %s", w.Body.String())
	}
	if idp.permCalls != 0 || idp.memberCalls != 0 {
		t.Errorf("forge calls perm %d / member %d, want 0/0", idp.permCalls, idp.memberCalls)
	}
}

// TestSubmitApproval_FetchError_EscalationFiring_FailsClosed is the
// CROSS-BOUNDARY assertion for #2374, spanning the HTTP handler → run-row /
// cached-spec read → escalation resolver → approval repository. A unit test on
// checkApprovalPredicates alone cannot prove the concern, which is precisely
// that an approval is "inserted and counted" during the error window: only the
// real POST path shows the row count and the stage state.
func TestSubmitApproval_FetchError_EscalationFiring_FailsClosed(t *testing.T) {
	s, ar, rr, _, _ := newApprovalServerWithIdentity(t,
		&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
	stage := seedEscalationApprovalRun(t, rr, countOnlyEscalationSpecYAML(t))
	stage.Type = run.StageTypeAcceptance

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "escalation_unevaluable") {
		t.Errorf("503 body does not name the failure code: %s", w.Body.String())
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage = %q, want still awaiting_approval", stage.State)
	}
	if n := len(ar.all); n != 0 {
		t.Errorf("approval rows inserted = %d, want 0 — no approval may be inserted (and counted) during the error window", n)
	}
}

// TestApproveStageAs_FetchError_EscalationFiring_DoesNotAdvance closes the
// SIBLING gap the operator folded into #2374 (binding condition 1).
// approveStageAs discarded the fetch error, so a nil approvals block
// conflated "this gate declares no approvals" with "we could not read the
// spec" and took the legacy first-vote-advances path — clearing an ESCALATED
// gate on ONE vote, skipping both the escalated count and the baseline
// predicates. It is reachable WITHOUT the pre-Submit gate the rest of this
// change hardens: the campaign auto-driver (autodrive.go) calls approveStageAs
// directly.
func TestApproveStageAs_FetchError_EscalationFiring_DoesNotAdvance(t *testing.T) {
	newSrv := func(t *testing.T) (*Server, *fakeApprovalRepo, *approvalRunRepo) {
		t.Helper()
		s, ar, rr, _, _ := newApprovalServerWithIdentity(t,
			&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
		return s, ar, rr
	}

	t.Run("a firing escalation holds the gate on an unreadable baseline", func(t *testing.T) {
		s, ar, rr := newSrv(t)
		stage := seedEscalationApprovalRun(t, rr, countOnlyEscalationSpecYAML(t))
		stage.Type = run.StageTypeAcceptance

		res, err := s.approveStageAs(context.Background(), eligibleApproverIdentity("github:r1"),
			approveActionParams{Stage: stage, Decision: approval.DecisionApprove})
		if err != nil {
			t.Fatalf("approve returned error; the unreadable baseline must fail closed, not surface: %v", err)
		}
		if res.Stage.State != run.StageStateAwaitingApproval {
			t.Fatalf("state = %q, want awaiting_approval — the legacy first-vote path must not clear an escalated gate on an unreadable baseline", res.Stage.State)
		}
		if len(rr.transitions) != 0 {
			t.Errorf("recorded %d stage transitions, want 0 (the gate was held closed)", len(rr.transitions))
		}
		// The vote is RECORDED (a corrected retry is a duplicate, not a
		// second vote) — the refusal is post-Submit on this path.
		if n := len(ar.all); n != 1 {
			t.Errorf("approval rows = %d, want 1 (recorded but not counted)", n)
		}
	})

	t.Run("the campaign auto-drive call site does not clear an escalated gate", func(t *testing.T) {
		// autodrive.go's exact shape: the campaign actor subject (agent kind)
		// with a DelegatedRule, calling approveStageAs directly.
		s, _, rr := newSrv(t)
		stage := seedEscalationApprovalRun(t, rr, countOnlyEscalationSpecYAML(t))
		stage.Type = run.StageTypeAcceptance

		id := eligibleApproverIdentity(operatorrole.CampaignActorSubject)
		res, err := s.approveStageAs(context.Background(), id, approveActionParams{
			Stage:         stage,
			Decision:      approval.DecisionApprove,
			DelegatedRule: "clean_dual_approval",
		})
		if err != nil {
			t.Fatalf("auto-drive approve: %v", err)
		}
		if res.Stage.State != run.StageStateAwaitingApproval {
			t.Fatalf("state = %q, want awaiting_approval — the auto-driver reached the legacy path with an agent-kind vote and cleared an escalated gate", res.Stage.State)
		}
		if len(rr.transitions) != 0 {
			t.Errorf("recorded %d stage transitions, want 0", len(rr.transitions))
		}
	})

	t.Run("an unevaluable escalation resolver also holds the gate", func(t *testing.T) {
		// Both inputs unreadable: the stage type is absent from the workflow
		// (fetch error) AND a paths-bearing escalation cannot resolve its plan
		// (resolver error). We cannot even tell whether an escalation fires, so
		// the same not-advancing posture applies.
		s, _, rr := newSrv(t)
		pathsSpec := strings.Replace(escalationApprovalSpecYAML,
			"          trigger: [diff]", `          paths: ["backend/**"]`, 1)
		stage := seedEscalationApprovalRun(t, rr, pathsSpec)
		stage.Type = run.StageTypeAcceptance

		res, err := s.approveStageAs(context.Background(), eligibleApproverIdentity("github:r1"),
			approveActionParams{Stage: stage, Decision: approval.DecisionApprove})
		if err != nil {
			t.Fatalf("approve returned error; the resolver failure must fail closed, not surface: %v", err)
		}
		if res.Stage.State != run.StageStateAwaitingApproval {
			t.Fatalf("state = %q, want awaiting_approval — an unevaluable escalation must not advance an unreadable-baseline gate", res.Stage.State)
		}
	})

	t.Run("control: a fetch error with NO escalation firing still advances", func(t *testing.T) {
		// The legacy first-vote path is untouched when nothing is escalated —
		// the refusal is gated strictly on a firing (or unevaluable)
		// escalation, not on the fetch error alone.
		s, _, rr := newSrv(t)
		nonMatching := strings.Replace(escalationApprovalSpecYAML,
			"          trigger: [diff]", "          labels: [security]", 1)
		stage := seedEscalationApprovalRun(t, rr, nonMatching)
		stage.Type = run.StageTypeAcceptance

		res, err := s.approveStageAs(context.Background(), eligibleApproverIdentity("github:r1"),
			approveActionParams{Stage: stage, Decision: approval.DecisionApprove})
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if res.Stage.State != run.StageStateSucceeded {
			t.Fatalf("state = %q, want succeeded — without this control the fail-closed assertions prove nothing", res.Stage.State)
		}
	})
}

// autoDriveEscalatedSpecYAML renders the workflow-v2 document the campaign
// cross-boundary test drives: `approve: {mode: auto}` so the auto-driver
// reaches its may_approve arm, plus the #2374 bypass shape — a baseline
// carrying `member_of` under a firing COUNT-ONLY escalation.
//
// withPlanStage is the whole trick. The document WITH the plan stage seeds the
// run's two stage rows at create time; swapping the run's cached spec to the
// document WITHOUT it leaves the plan stage ROW in place (so gatedReviewStage
// still finds it awaiting approval) while fetchApprovalsForStage now errors
// with "stage_type \"plan\" not in workflow" — the unreadable baseline. The
// workflow-level escalation is declared in both, so it still fires off the
// swapped bytes.
func autoDriveEscalatedSpecYAML(withPlanStage bool) string {
	planStage := `      - id: plan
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
              member_of: acme/platform
`
	if !withPlanStage {
		planStage = ""
	}
	return `version: "2"
workflows:
  feature_change:
    actions:
      approve:
        mode: auto
        when: clean_dual_approval
    escalations:
      - match:
          trigger: [diff]
        require:
          approvals:
            count: 2
    stages:
` + planStage + `      - id: implement
        type: implement
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
        produces:
          - artifact: pull_request
        gates:
          - type: approval
            approvals:
              count: 1
              member_of: acme/platform
`
}

// TestAutoDriveRunGate_Approve_FetchError_EscalationFiring_HoldsGate is the
// CROSS-BOUNDARY assertion for binding condition 1 (#2374). The sibling
// subtest above calls approveStageAs directly with campaign-shaped parameters,
// which proves the control but not the ROUTE: it would still pass if
// AutoDriveRunGate stopped dispatching through that arm, or performed a
// further transition after the call returned. This drives the real
// campaign auto-driver — delegation evaluation -> gate derivation ->
// may_approve dispatch -> approveStageAs -> state transition — over a run
// whose baseline approvals block is unreadable while an escalation fires, and
// asserts BOTH halves: the driver DID reach its approve arm (out.Acted /
// ActionApprove), and the gate is nonetheless still closed afterwards with no
// stage or run state moved.
func TestAutoDriveRunGate_Approve_FetchError_EscalationFiring_HoldsGate(t *testing.T) {
	s, repo, au, _ := newAutoDriveServer(t)
	runID, stages := startAutoDriveRunWithSpec(t, s, repo, autoDriveEscalatedSpecYAML(true))
	plan, impl := stages[0], stages[1]
	seedCleanPlanApproval(t, au, runID)

	// Swap the cached spec for the plan-stage-less document: the stage ROW
	// stays, its declaration does not.
	runRow := getRun(t, repo, runID)
	runRow.WorkflowSpec = []byte(autoDriveEscalatedSpecYAML(false))
	runStateBefore, implStateBefore := runRow.State, impl.State

	// Sanity: this fixture really is the ferr != nil ∧ escReq non-zero
	// divergence, not an accidentally-readable gate that would make the
	// assertions below vacuous.
	if _, ferr := s.fetchApprovalsForStage(context.Background(), plan); ferr == nil {
		t.Fatal("fetchApprovalsForStage did not error; the fixture does not exercise the unreadable-baseline branch")
	}
	escReq, escErr := s.resolveStageEscalations(context.Background(), plan)
	if escErr != nil || escReq.IsZero() {
		t.Fatalf("escalation did not fire (err %v, req %+v); the fixture would prove the wrong branch", escErr, escReq)
	}

	out, err := s.AutoDriveRunGate(context.Background(), runRow, campaignOperatorIdentity(), nil, nil)
	if err != nil {
		t.Fatalf("AutoDriveRunGate: %v", err)
	}
	// Half one: the driver genuinely routed through the may_approve arm. A
	// regression that stopped dispatching approve here would leave the gate
	// closed too, and every assertion below would pass for the wrong reason.
	//
	// #2381 changed HOW this arm holds the gate: FIX 1's delegatedApproveWouldAdvance
	// mode (b) fails CLOSED on the unreadable baseline BEFORE submitting, so the arm
	// now DECLINES with decision_required:human_quorum_required (the same
	// not-advancing posture the earlier post-Submit nil-block branch took, one step
	// earlier). The #2374 safety property — the auto-driver must not clear an
	// escalated gate on an unreadable baseline — is preserved and strengthened: no
	// vote is recorded at all, and the gate is handed to the operator.
	if !out.DecisionRequired || out.DecisionState != operatorrole.DecisionStateHumanQuorumRequired || out.Action != delegation.ActionApprove {
		t.Fatalf("outcome = %+v, want decision_required human_quorum_required approve — the test must reach the approve arm to prove anything about it", out)
	}
	// Half two: the gate is still closed, and nothing else moved either.
	if plan.State != run.StageStateAwaitingApproval {
		t.Fatalf("plan stage = %q, want still awaiting_approval — the campaign auto-driver cleared an escalated gate on an unreadable baseline", plan.State)
	}
	if impl.State != implStateBefore {
		t.Errorf("implement stage = %q, want unchanged %q (no transition beyond the held gate)", impl.State, implStateBefore)
	}
	if got := getRun(t, repo, runID); got.State != runStateBefore {
		t.Errorf("run state = %q, want unchanged %q", got.State, runStateBefore)
	}
	// The decline records NO approval row (fail-closed before Submit): the held
	// gate's auditable trail is now the driver's decision_required stop + operator
	// handoff, not an uncounted vote.
	if n := countAudit(au, "approval_submitted"); n != 0 {
		t.Errorf("approval_submitted entries = %d, want 0 — the #2381 fail-closed decline must record no vote", n)
	}
}

// withEscalationApprover injects a DISTINCT operator identity so the second
// approval counts as a second distinct eligible approver toward the escalated
// quorum. (withAuth's identity is fixed, and runs_fake_test.go is another
// slice's file.)
func withEscalationApprover(req *http.Request, subject string) *http.Request {
	id := testOperatorIdentity()
	id.Subject = subject
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
}

// TestCheckDelegation_EscalationCeiling_Refuses is condition A's site 3: a
// delegated approve on a run whose fired ceiling clamps the `approve` class is
// REFUSED with the fail-closed delegation error rather than acted on.
func TestCheckDelegation_EscalationCeiling_Refuses(t *testing.T) {
	delegationSpec := func(escalations string) string {
		return `version: "2"
workflows:
  feature_change:
    autonomy: high
    actions:
      approve:
        mode: auto
        when: clean_dual_approval
` + escalations + `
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
	}
	const lowCeiling = `    escalations:
      - match:
          trigger: [diff]
        require:
          max_autonomy: low
`
	call := func(t *testing.T, specYAML string) (*httptest.ResponseRecorder, *bytes.Buffer) {
		t.Helper()
		s, _, rr, _, _ := newApprovalServerWithIdentity(t,
			&fakeIdentityProvider{perm: identity.PermissionAdmin, member: true})
		s.cfg.ConcernRepo = newFakeConcernRepo()
		// Capture the operator log and inject a request id so the redacted-cause
		// contract can be proven from both sides (E67.15 / #2587).
		var logBuf bytes.Buffer
		s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		stage := seedEscalationApprovalRun(t, rr, specYAML)
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyRequestID, "deleg-ref-1"))
		w := httptest.NewRecorder()
		_, ok := s.checkDelegation(w, withAuth(req), stage.RunID, delegation.ActionApprove)
		if ok && w.Code == 0 {
			w.WriteHeader(http.StatusOK)
		}
		return w, &logBuf
	}

	t.Run("control: no escalation, the approve class IS delegated and its condition is evaluated", func(t *testing.T) {
		w, logBuf := call(t, delegationSpec(""))
		// The evaluated approve condition (clean_dual_approval) reaching the
		// decision set is what this VACUITY CONTROL proves — without it the
		// ceiling assertion below would pass even if the class had never been
		// delegated at all. Post-#2587 (E67.15) that condition name rides the 5xx
		// evaluation cause, which is now REDACTED from the client body and
		// retained only in the operator log keyed by error_ref. So the control's
		// discriminating power is preserved through the LOG, not the body: the
		// body must NOT name the condition, and the operator log MUST — proving
		// the class was evaluated while proving the disclosure is closed.
		if strings.Contains(w.Body.String(), "clean_dual_approval") {
			t.Fatalf("evaluation cause must be redacted from the 5xx body: %s", w.Body.String())
		}
		var env errorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode body: %v (%s)", err, w.Body.String())
		}
		if env.Error.ErrorRef != "deleg-ref-1" {
			t.Fatalf("body error_ref = %q, want deleg-ref-1", env.Error.ErrorRef)
		}
		rec := soleLogRecord(t, logBuf, "http error response")
		raw, _ := json.Marshal(rec)
		if rec["error_ref"] != "deleg-ref-1" || !strings.Contains(string(raw), "clean_dual_approval") {
			t.Fatalf("operator log must retain the evaluated approve condition keyed by error_ref: %s", raw)
		}
	})

	t.Run("a fired low ceiling removes the class from the decision set entirely", func(t *testing.T) {
		w, _ := call(t, delegationSpec(lowCeiling))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "delegation_not_configured") {
			t.Errorf("body = %s, want delegation_not_configured — the clamped class must not be delegated at all", w.Body.String())
		}
	})
}

// --- Predicted-runtime stamp (E48.62 / #2489) ---------------------------

// noPredictionRunRepo hides SetRunPredictedRuntimeMinutes from the wrapped
// repo. Embedding the run.Repository INTERFACE (not the concrete type) promotes
// only the interface's own methods, so the optional capability genuinely does
// not resolve — the degrade branch is exercised by construction rather than by
// a flag the handler could ignore.
type noPredictionRunRepo struct{ run.Repository }

// TestApprovePlan_StampsPredictedRuntimeOnRun drives the REAL approval path
// (POST /v0/stages/{id}/approvals → the shared post-advance tail) and asserts
// the approved plan artifact's predicted_runtime_minutes lands on the run row.
// The setter is NEVER called directly: the done-means is that the value arrives
// through approval, so a test that stamped it itself would prove nothing.
func TestApprovePlan_StampsPredictedRuntimeOnRun(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, _, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 12} // under the 15m default budget
	r, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	calls := rr.predictedRuntimeCallsSnapshot()
	if len(calls) != 1 || calls[0] != 12 {
		t.Fatalf("SetRunPredictedRuntimeMinutes calls = %v, want [12] (the stamp must be driven by the approval path)", calls)
	}
	stamped, err := rr.GetRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if stamped.PredictedRuntimeMinutes != 12 {
		t.Errorf("run.PredictedRuntimeMinutes = %d, want 12", stamped.PredictedRuntimeMinutes)
	}
}

// TestApprovePlan_PredictedRuntimeStampSkipped covers the stamp's four
// no-op branches, each asserting ZERO setter calls: a REJECT decision, an
// approve on a NON-plan stage, and a plan carrying no prediction. (The
// unsatisfied-capability degrade has its own test below, since it needs a
// different RunRepo.)
func TestApprovePlan_PredictedRuntimeStampSkipped(t *testing.T) {
	t.Run("reject decision", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, _, _ := newBudgetCheckServer(t, art)
		_, stage := seedBudgetRun(t, rr, art, &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 12})

		w := submitApproval(t, s, stage.ID, `{"decision":"reject","comment":"wrong fork"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if calls := rr.predictedRuntimeCallsSnapshot(); len(calls) != 0 {
			t.Errorf("SetRunPredictedRuntimeMinutes calls = %v, want none on a reject", calls)
		}
	})

	t.Run("non-plan stage approve", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, _, _ := newBudgetCheckServer(t, art)
		r := rr.seedRun()
		stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
		stage.Type = run.StageTypeImplement
		seedBudgetPlanArtifact(t, art, stage.ID, &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 12})

		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if calls := rr.predictedRuntimeCallsSnapshot(); len(calls) != 0 {
			t.Errorf("SetRunPredictedRuntimeMinutes calls = %v, want none on a non-plan stage", calls)
		}
	})

	t.Run("plan carrying no prediction", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, _, _ := newBudgetCheckServer(t, art)
		// PredictedRuntimeMinutes omitted → 0. A non-positive prediction is
		// nothing to cache; the derivation's elapsed branch already handles it.
		_, stage := seedBudgetRun(t, rr, art, &plan.Plan{PlanVersion: "standard_v1"})

		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if calls := rr.predictedRuntimeCallsSnapshot(); len(calls) != 0 {
			t.Errorf("SetRunPredictedRuntimeMinutes calls = %v, want none for a prediction-less plan", calls)
		}
	})
}

// TestApprovePlan_PredictedRuntimeStamp_UnsatisfiedCapabilityStillApproves
// pins the narrow-optional-interface degrade: a Config whose RunRepo does NOT
// implement runPredictionRecorder records nothing AND the approval still
// succeeds. That degrade is what keeps the two dozen out-of-scope test doubles
// compiling untouched, but it can also hide a mis-wiring, so it is asserted as
// a real branch rather than left implicit.
func TestApprovePlan_PredictedRuntimeStamp_UnsatisfiedCapabilityStillApproves(t *testing.T) {
	art := newFakeArtifactRepo()
	inner := newOrchestratorRepo()
	hidden := noPredictionRunRepo{Repository: inner}
	// Prove the wrapper genuinely hides the capability — otherwise this test
	// would assert the degrade while exercising the happy path.
	if _, ok := run.Repository(hidden).(runPredictionRecorder); ok {
		t.Fatal("noPredictionRunRepo unexpectedly satisfies runPredictionRecorder")
	}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: newFakeApprovalRepo(),
		RunRepo:      hidden,
		AuditRepo:    newApprovalAuditFake(),
		Orchestrator: &orchestrator.Orchestrator{Runs: hidden},
		ArtifactRepo: art,
	})
	r, stage := seedBudgetRun(t, inner, art, &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 12})

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the stamp is best-effort and must never unwind an approval):\n%s",
			w.Code, w.Body.String())
	}
	if calls := inner.predictedRuntimeCallsSnapshot(); len(calls) != 0 {
		t.Errorf("SetRunPredictedRuntimeMinutes calls = %v, want none (capability not satisfied)", calls)
	}
	unstamped, err := inner.GetRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if unstamped.PredictedRuntimeMinutes != 0 {
		t.Errorf("run.PredictedRuntimeMinutes = %d, want 0 (nothing recorded)", unstamped.PredictedRuntimeMinutes)
	}
}

// --- Per-slice add-scope-files channel (#2515) -------------------------

// sliceScope renders a per-sub-plan scope from the given paths (all modify), so
// a decomposition fixture can declare which slice OWNS which file — the set the
// per-slice add channel's single-owner-file check compares against.
func sliceScope(paths ...string) *plan.Scope {
	files := make([]plan.ScopeFile, 0, len(paths))
	for _, p := range paths {
		files = append(files, plan.ScopeFile{Path: p, Operation: plan.FileOpModify})
	}
	return &plan.Scope{Files: files}
}

// decomposedPlanWithScopedSlices returns an under-budget standard_v1 plan whose
// decomposition carries one sub-plan per (title, scope) pair, in the order
// given — so a test can pin the DECLARED index order the error details echo.
func decomposedPlanWithScopedSlices(titles []string, scopes []*plan.Scope) *plan.Plan {
	subs := make([]plan.SubPlanSummary, 0, len(titles))
	for i, ti := range titles {
		sp := plan.SubPlanSummary{Title: ti, PredictedRuntimeMinutes: 5}
		if i < len(scopes) {
			sp.Scope = scopes[i]
		}
		subs = append(subs, sp)
	}
	return &plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: 5,
		Decomposition: &plan.Decomposition{
			Rationale: "split for size",
			SubPlans:  subs,
		},
	}
}

// sliceAddRefusal drives one add_scope_files_to_slice approve against a
// decomposed plan and returns the recorder, asserting nothing itself.
func sliceAddRefusal(t *testing.T, p *plan.Plan, body string) (*httptest.ResponseRecorder, *fakeApprovalRepo, *approvalAuditFake, *run.Stage) {
	t.Helper()
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	_, stage := seedBudgetRun(t, rr, art, p)
	return submitApproval(t, s, stage.ID, body), app, au, stage
}

// assertNoApprovalSubmittedAudit asserts the second half of the pre-Submit
// invariant every refusal on this channel promises: no approval_submitted audit
// entry was appended. The no-approval-row assertion alone does NOT pin it — an
// implementation that appended the approval audit while still returning the
// refusal status would satisfy a row-count-only check, so the recorded state is
// read directly.
func assertNoApprovalSubmittedAudit(t *testing.T, au *approvalAuditFake) {
	t.Helper()
	for _, e := range au.appended {
		if e.Category == "approval_submitted" {
			t.Errorf("unexpected approval_submitted audit entry after a refusal: the refusal is PRE-Submit, so it must record neither an approval row NOR an approval audit entry (payload: %s)", e.Payload)
		}
	}
}

// assertSliceAddValidationFailed asserts a 400 validation_failed carrying the
// add_scope_files_to_slice field and the given details.reason, plus the two
// pre-Submit invariants shared by every refusal on this channel: NO approval
// row was inserted and NO approval_submitted audit entry was appended.
func assertSliceAddValidationFailed(t *testing.T, w *httptest.ResponseRecorder, app *fakeApprovalRepo, au *approvalAuditFake, stage *run.Stage, wantReason string) map[string]any {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", env.Error.Code)
	}
	if got, _ := env.Error.Details["field"].(string); got != "add_scope_files_to_slice" {
		t.Errorf("details.field = %q, want add_scope_files_to_slice", got)
	}
	if got, _ := env.Error.Details["reason"].(string); got != wantReason {
		t.Errorf("details.reason = %q, want %q\nmessage: %s", got, wantReason, env.Error.Message)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 400 = %d (err=%v), want 0 (refused before insert)", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
	return env.Error.Details
}

// TestSliceAddScopeFiles_FlatPlan_Returns422 pins refusal (1): a positively
// FLAT plan cannot host a slice-targeted add, so the approve is refused 422
// plan_slice_add_scope_files_requires_decomposed_plan with reason
// plan_not_decomposed and a message pointing at plain add_scope_files.
func TestSliceAddScopeFiles_FlatPlan_Returns422(t *testing.T) {
	p := &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 5}
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/a.go"]}}`)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "plan_slice_add_scope_files_requires_decomposed_plan" {
		t.Fatalf("code = %q, want plan_slice_add_scope_files_requires_decomposed_plan", env.Error.Code)
	}
	if got, _ := env.Error.Details["reason"].(string); got != "plan_not_decomposed" {
		t.Errorf("details.reason = %q, want plan_not_decomposed", got)
	}
	if !strings.Contains(env.Error.Message, "add_scope_files") {
		t.Errorf("message must point at the plain add_scope_files channel: %q", env.Error.Message)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
}

// TestSliceAddScopeFiles_NoPlanArtifact_FailsClosed pins refusal (2): a run
// whose plan cannot be positively confirmed DECOMPOSED —
// loadApprovedPlanForRun returns (nil, nil) for a run with no plan artifact —
// is refused 422 with reason plan_indeterminate, never let through. Seeded BY
// CONSTRUCTION (a plan-stage run with no artifact), so the RED under a deleted
// guard lands on the status assertion, not on fixture setup.
//
// The refusal is pinned to the promised PRE-Submit behavior on BOTH surfaces —
// no approval row AND no approval_submitted audit entry — so an implementation
// that appended the approval audit while still returning 422 fails here rather
// than passing on the status code alone.
func TestSliceAddScopeFiles_NoPlanArtifact_FailsClosed(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)

	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if _, ok := s.checkSliceAddScopeFiles(w, req, stage, map[string][]string{"0": {"backend/a.go"}}); ok {
		t.Fatal("checkSliceAddScopeFiles admitted the add; want a fail-closed refusal")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (fail closed on indeterminate plan):\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "plan_slice_add_scope_files_requires_decomposed_plan" {
		t.Errorf("code = %q, want plan_slice_add_scope_files_requires_decomposed_plan", env.Error.Code)
	}
	if got, _ := env.Error.Details["reason"].(string); got != "plan_indeterminate" {
		t.Errorf("details.reason = %q, want plan_indeterminate", got)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, no_plan_artifact) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/a.go"]}}`)
	assertExclusivityUnverifiable(t, hw, http.StatusConflict, "no_plan_artifact")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// TestSliceAddScopeFiles_PlanLoadError_FailsClosed pins refusal (3): a plan
// READ FAILURE (distinct from an absent plan) is likewise indeterminate and
// fails closed, diverging deliberately from the fail-OPEN sibling gates. Pinned
// to the same two pre-Submit surfaces as its sibling above: no approval row and
// no approval_submitted audit entry.
func TestSliceAddScopeFiles_PlanLoadError_FailsClosed(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
	_, stage := seedBudgetRun(t, rr, art, p)
	art.listErr = errors.New("artifact store unavailable")

	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if _, ok := s.checkSliceAddScopeFiles(w, req, stage, map[string][]string{"0": {"backend/a.go"}}); ok {
		t.Fatal("checkSliceAddScopeFiles admitted the add; want a fail-closed refusal")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (fail closed on a plan read failure):\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "plan_slice_add_scope_files_requires_decomposed_plan" {
		t.Errorf("code = %q, want plan_slice_add_scope_files_requires_decomposed_plan", env.Error.Code)
	}
	if got, _ := env.Error.Details["reason"].(string); got != "plan_indeterminate" {
		t.Errorf("details.reason = %q, want plan_indeterminate", got)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, artifact_read_failed) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/a.go"]}}`)
	assertExclusivityUnverifiable(t, hw, http.StatusInternalServerError, "artifact_read_failed")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// TestSliceAddScopeFiles_UnresolvableKey_Returns400 pins refusal (4): a key
// that names neither a sub-plan title nor an in-range 0-based index is refused,
// and the error lists the valid slices in DECLARED index order (not Go map
// order) so the operator can retry with a resolvable key in one shot.
func TestSliceAddScopeFiles_UnresolvableKey_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices([]string{"zulu", "alpha", "mike"}, nil)
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"no-such-slice":["backend/a.go"]}}`)

	details := assertSliceAddValidationFailed(t, w, app, au, stage, "slice_key_unresolvable")
	if got, _ := details["key"].(string); got != "no-such-slice" {
		t.Errorf("details.key = %q, want no-such-slice", got)
	}
	slices, ok := details["slices"].([]any)
	if !ok || len(slices) != 3 {
		t.Fatalf("details.slices = %v, want 3 entries", details["slices"])
	}
	wantOrder := []string{"zulu", "alpha", "mike"}
	for i, raw := range slices {
		m, _ := raw.(map[string]any)
		if got, _ := m["title"].(string); got != wantOrder[i] {
			t.Errorf("details.slices[%d].title = %q, want %q (declared index order, not map order)", i, got, wantOrder[i])
		}
		if got, _ := m["index"].(float64); int(got) != i {
			t.Errorf("details.slices[%d].index = %v, want %d", i, m["index"], i)
		}
	}
}

// TestSliceAddScopeFiles_OutOfRangeIndexKey_Returns400 pins the numeric half of
// refusal (4): a well-formed decimal key outside [0, len(sub_plans)) resolves
// to no slice and is refused rather than silently clamped.
func TestSliceAddScopeFiles_OutOfRangeIndexKey_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"7":["backend/a.go"]}}`)
	assertSliceAddValidationFailed(t, w, app, au, stage, "slice_key_unresolvable")
}

// TestSliceAddScopeFiles_AmbiguousTitleKey_Returns400 pins the ambiguity half
// of refusal (4): a title shared by two sub-plans cannot resolve to ONE slice,
// so the key is refused rather than silently first-wins. The schema declares
// titles unique, so this is the defensive backstop for a plan that violates it.
func TestSliceAddScopeFiles_AmbiguousTitleKey_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices([]string{"dup", "dup"}, nil)
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"dup":["backend/a.go"]}}`)
	details := assertSliceAddValidationFailed(t, w, app, au, stage, "slice_key_ambiguous")
	if got, _ := details["key"].(string); got != "dup" {
		t.Errorf("details.key = %q, want dup", got)
	}
}

// TestSliceAddScopeFiles_TwoKeysOneSlice_Returns400 pins refusal (5): an index
// key and that same slice's TITLE both resolve to slice 0, which would silently
// merge two path lists into one slice. Refused, naming both keys.
func TestSliceAddScopeFiles_TwoKeysOneSlice_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/a.go"],"slice-a":["backend/b.go"]}}`)
	details := assertSliceAddValidationFailed(t, w, app, au, stage, "duplicate_slice_key")
	if got, _ := details["slice_index"].(float64); int(got) != 0 {
		t.Errorf("details.slice_index = %v, want 0", details["slice_index"])
	}
}

// TestSliceAddScopeFiles_SamePathTwoSlices_Returns400 pins refusal (6): one
// path named under two DIFFERENT slices is the add/add fan-in single-owner-file
// exists to prevent, refused naming the path and both slices.
func TestSliceAddScopeFiles_SamePathTwoSlices_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/shared.go"],"1":["backend/shared.go"]}}`)
	details := assertSliceAddValidationFailed(t, w, app, au, stage, "path_under_two_slices")
	if got, _ := details["path"].(string); got != "backend/shared.go" {
		t.Errorf("details.path = %q, want backend/shared.go", got)
	}
	if got, _ := details["overlap_kind"].(string); got != "identical" {
		t.Errorf("details.overlap_kind = %q, want identical", got)
	}
}

// TestSliceAddScopeFiles_ContainmentWithinRequest_Returns400 is binding
// condition 1's within-request direction: slice 0 is handed a DIRECTORY and
// slice 1 a file INSIDE it. String equality sees two distinct paths; ownership
// containment sees the same file staged by two slices, so the add is refused.
func TestSliceAddScopeFiles_ContainmentWithinRequest_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/pkg/foo/"],"1":["backend/pkg/foo/inner.go"]}}`)
	details := assertSliceAddValidationFailed(t, w, app, au, stage, "path_under_two_slices")
	if got, _ := details["overlap_kind"].(string); got != "ancestor_directory" {
		t.Errorf("details.overlap_kind = %q, want ancestor_directory", got)
	}
}

// TestSliceAddScopeFiles_PathOwnedByAnotherSlice_Returns400 pins refusal (7)
// AND binding condition 2: the MOTIVATING incident (#2515) — a file already
// declared in slice 0's scope that the operator wants alongside slice 1's files
// — is still REFUSED, and the refusal is actionable: it names the owning slice,
// states this channel ADDS and does not MOVE, and names the remedy.
func TestSliceAddScopeFiles_PathOwnedByAnotherSlice_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"docs slice", "tools slice"},
		[]*plan.Scope{sliceScope("README.md"), sliceScope("backend/tools.go")},
	)
	w, app, au, stage := sliceAddRefusal(t, p,
		`{"decision":"approve","add_scope_files_to_slice":{"tools slice":["README.md"]}}`)

	details := assertSliceAddValidationFailed(t, w, app, au, stage, "path_owned_by_another_slice")
	if got, _ := details["owning_slice"].(float64); int(got) != 0 {
		t.Errorf("details.owning_slice = %v, want 0", details["owning_slice"])
	}
	if got, _ := details["owning_title"].(string); got != "docs slice" {
		t.Errorf("details.owning_title = %q, want 'docs slice'", got)
	}
	if got, _ := details["channel_semantic"].(string); got != "add_not_move" {
		t.Errorf("details.channel_semantic = %q, want add_not_move", got)
	}
	if got, _ := details["remedy"].(string); got == "" {
		t.Errorf("details.remedy must name the remedy, got empty")
	}
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	for _, want := range []string{"docs slice", "does NOT MOVE", "re-plan"} {
		if !strings.Contains(env.Error.Message, want) {
			t.Errorf("message missing %q (must name the owner, the add-not-move semantic, and the remedy):\n%s", want, env.Error.Message)
		}
	}
}

// TestSliceAddScopeFiles_ContainmentAgainstPlanScope_Returns400 is binding
// condition 1's plan-scope direction, both ways round: a request path INSIDE
// another slice's declared directory, and a request DIRECTORY containing
// another slice's declared file. Equality misses both.
func TestSliceAddScopeFiles_ContainmentAgainstPlanScope_Returns400(t *testing.T) {
	t.Run("request path inside another slice's declared directory", func(t *testing.T) {
		p := decomposedPlanWithScopedSlices(
			[]string{"dir owner", "other"},
			[]*plan.Scope{sliceScope("backend/pkg/foo/"), sliceScope("backend/other.go")},
		)
		w, app, au, stage := sliceAddRefusal(t, p,
			`{"decision":"approve","add_scope_files_to_slice":{"1":["backend/pkg/foo/inner.go"]}}`)
		details := assertSliceAddValidationFailed(t, w, app, au, stage, "path_owned_by_another_slice")
		if got, _ := details["owning_slice"].(float64); int(got) != 0 {
			t.Errorf("details.owning_slice = %v, want 0", details["owning_slice"])
		}
	})

	t.Run("request directory containing another slice's declared file", func(t *testing.T) {
		p := decomposedPlanWithScopedSlices(
			[]string{"file owner", "other"},
			[]*plan.Scope{sliceScope("backend/pkg/foo/inner.go"), sliceScope("backend/other.go")},
		)
		w, app, au, stage := sliceAddRefusal(t, p,
			`{"decision":"approve","add_scope_files_to_slice":{"1":["backend/pkg/foo/"]}}`)
		details := assertSliceAddValidationFailed(t, w, app, au, stage, "path_owned_by_another_slice")
		if got, _ := details["owning_slice"].(float64); int(got) != 0 {
			t.Errorf("details.owning_slice = %v, want 0", details["owning_slice"])
		}
	})
}

// TestSliceAddScopeFiles_SiblingPrefix_Accepted is the containment check's
// non-conflict control: "backend/pkg/foo" must NOT conflict with the sibling
// "backend/pkg/foobar" — containment is compared on path SEGMENT boundaries,
// not raw string prefixes. Without that boundary the approve would be refused.
func TestSliceAddScopeFiles_SiblingPrefix_Accepted(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"foobar owner", "other"},
		[]*plan.Scope{sliceScope("backend/pkg/foobar/x.go"), sliceScope("backend/other.go")},
	)
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files_to_slice":{"1":["backend/pkg/foo/new.go"]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (sibling prefix is not containment):\n%s", w.Code, w.Body.String())
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 1 {
		t.Errorf("approval rows = %d (err=%v), want 1", len(rows), err)
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["add_scope_files_to_slice"]; !ok {
		t.Errorf("approval_submitted payload missing add_scope_files_to_slice: %#v", payload)
	}
}

// TestSliceAddScopeFiles_InvalidPath_Returns400 pins refusal (8): a path that
// is not repo-relative — a leading '/' and a '..' traversal segment, one case
// each — is refused.
func TestSliceAddScopeFiles_InvalidPath_Returns400(t *testing.T) {
	for name, body := range map[string]string{
		"leading slash": `{"decision":"approve","add_scope_files_to_slice":{"0":["/etc/passwd"]}}`,
		"dot dot":       `{"decision":"approve","add_scope_files_to_slice":{"0":["../outside.go"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
			w, app, au, stage := sliceAddRefusal(t, p, body)
			assertSliceAddValidationFailed(t, w, app, au, stage, "path_not_repo_relative")
		})
	}
}

// TestSliceAddScopeFiles_EmptyPathList_Returns400 pins refusal (9): a key whose
// list is empty (or empties after trimming) carries no instruction, so it is
// refused rather than silently recorded as a no-op entry.
func TestSliceAddScopeFiles_EmptyPathList_Returns400(t *testing.T) {
	t.Run("literally empty", func(t *testing.T) {
		p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
		w, app, au, stage := sliceAddRefusal(t, p,
			`{"decision":"approve","add_scope_files_to_slice":{"0":[]}}`)
		assertSliceAddValidationFailed(t, w, app, au, stage, "empty_path_list")
	})
	t.Run("whitespace-only entry", func(t *testing.T) {
		p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
		w, app, au, stage := sliceAddRefusal(t, p,
			`{"decision":"approve","add_scope_files_to_slice":{"0":["   "]}}`)
		assertSliceAddValidationFailed(t, w, app, au, stage, "empty_path")
	})
}

// TestSliceAddScopeFiles_CanonicalRecording pins the ONE canonical form the
// channel records (binding condition 3's second inconsistency): keys become the
// 0-based INDEX even when the operator keyed by TITLE, and each path list is
// trimmed, deduped and SORTED — so a title-keyed request and the equivalent
// index-keyed request record BYTE-IDENTICAL payloads regardless of the order
// the operator listed the paths in. Prompt-hash replay stability depends on it.
func TestSliceAddScopeFiles_CanonicalRecording(t *testing.T) {
	newPlan := func() *plan.Plan {
		return decomposedPlanWithScopedSlices([]string{"first slice", "second slice"}, nil)
	}

	record := func(t *testing.T, body string) string {
		t.Helper()
		art := newFakeArtifactRepo()
		s, rr, au, _ := newBudgetCheckServer(t, art)
		_, stage := seedBudgetRun(t, rr, art, newPlan())
		w := submitApproval(t, s, stage.ID, body)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		payload := findApprovalSubmittedPayload(t, au.appended)
		raw, ok := payload["add_scope_files_to_slice"]
		if !ok {
			t.Fatalf("approval_submitted payload missing add_scope_files_to_slice: %#v", payload)
		}
		encoded, err := json.Marshal(raw)
		if err != nil {
			t.Fatalf("marshal recorded map: %v", err)
		}
		return string(encoded)
	}

	// Title-keyed, paths listed OUT of lexical order and with a duplicate +
	// surrounding whitespace.
	byTitle := record(t, `{"decision":"approve","add_scope_files_to_slice":{"second slice":[" backend/z.go ","backend/a.go","backend/z.go"]}}`)
	// Index-keyed, already sorted.
	byIndex := record(t, `{"decision":"approve","add_scope_files_to_slice":{"1":["backend/a.go","backend/z.go"]}}`)

	if byTitle != byIndex {
		t.Errorf("title-keyed recording %s != index-keyed recording %s (one canonical form required)", byTitle, byIndex)
	}
	if want := `{"1":["backend/a.go","backend/z.go"]}`; byIndex != want {
		t.Errorf("recorded map = %s, want %s (index-keyed, trimmed, deduped, SORTED)", byIndex, want)
	}
}

// TestSliceAddScopeFiles_TitleWinsOverIndex pins the documented key-resolution
// precedence: an exact sub-plan TITLE match wins over the positional index, so
// a plan whose sub-plan title is literally "1" resolves the key "1" by TITLE
// (slice 0 here), not by position. Explicit intent beats coincidence.
func TestSliceAddScopeFiles_TitleWinsOverIndex(t *testing.T) {
	p := decomposedPlanWithScopedSlices([]string{"1", "other"}, nil)
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	raw, _ := json.Marshal(payload["add_scope_files_to_slice"])
	if want := `{"0":["backend/a.go"]}`; string(raw) != want {
		t.Errorf("recorded map = %s, want %s (title match wins over index)", raw, want)
	}
}

// TestSliceAddScopeFiles_NoMap_ByteIdenticalApprove asserts the gate does not
// over-fire: a decomposed plan approved with NO add_scope_files_to_slice flows
// normally and records no add_scope_files_to_slice key at all (the omission
// that keeps prompt-hash replay byte-identical to pre-#2515).
func TestSliceAddScopeFiles_NoMap_ByteIdenticalApprove(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
	_, stage := seedBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["add_scope_files_to_slice"]; ok {
		t.Errorf("no-add approve must omit add_scope_files_to_slice, got %#v", payload["add_scope_files_to_slice"])
	}
}

// TestSliceAddScopeFiles_NonPlanStageApprove_RecordsNothing pins the
// plan-stage-only recording invariant (#2515 fixup, implement-review concern).
// checkSliceAddScopeFiles — which canonicalises the map and enumerates every
// ownership/shape refusal — runs ONLY inside the `approve && plan` block, so
// the field must reach the approval_submitted payload from the plan stage
// alone. Threading it unconditionally would let a direct HTTP approve of a
// NON-plan stage on the same run record a RAW, un-canonicalised map: the
// numeric key here is in the canonical shape loadApprovalSliceAddScopeFiles
// reads back, and the paths are exactly the non-repo-relative ones
// isRepoRelativePath refuses at the plan gate — so such a row would fold
// "/etc/passwd" into a decomposed child's implement scope, bypassing every
// enumerated refusal.
//
// The approve itself still succeeds (200): the field is IGNORED off the plan
// stage, not an error — this is a recording-surface narrowing, not a new
// refusal. The assertion therefore reads the COMMITTED audit payload rather
// than a status code, since a status-only assertion would stay green with the
// guard deleted.
func TestSliceAddScopeFiles_NonPlanStageApprove_RecordsNothing(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	// A NON-plan stage on the same run. Implement (rather than deploy) keeps the
	// fixture free of the deploy gate's write:deploy scope + pre-flight, which
	// would refuse before the params construction under test is even reached.
	stage.Type = run.StageTypeImplement

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files_to_slice":{"0":["/etc/passwd","../x"]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the field is ignored off the plan stage, not refused):\n%s",
			w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if got, ok := payload["add_scope_files_to_slice"]; ok {
		t.Errorf("a NON-plan-stage approve recorded add_scope_files_to_slice = %#v; the gate that validates this channel runs on the plan stage alone, so an ungated map must never reach the approval_submitted payload", got)
	}
}

// newScopeChannelPlanServer builds a PLAN-stage approval fixture wired for the
// full handler path (approval repo + orchestrator + a plan artifact declaring
// scopeFiles under the cap-3 specImplementPathConstraints spec), so the #2598
// control tests can drive a real plan-stage approve carrying add_scope_files
// and remove_scope_files through every in-block gate and then read the
// COMMITTED approval_submitted payload.
func newScopeChannelPlanServer(t *testing.T, scopeFiles []plan.ScopeFile) (*Server, *approvalAuditFake, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	art := newFakeArtifactRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specImplementPathConstraints
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingApproval)
	seedBudgetPlanArtifact(t, art, stage.ID, &plan.Plan{
		PlanVersion: "standard_v1",
		Scope:       plan.Scope{Files: scopeFiles},
	})
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: app,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: art,
	})
	return s, au, stage
}

// TestAddScopeFiles_NonPlanStageApprove_RecordsNothing is the flat-channel
// sibling of TestSliceAddScopeFiles_NonPlanStageApprove_RecordsNothing (#2598):
// the ONLY gate that validates add_scope_files (checkDecomposedAddScopeFiles,
// and — for the paths themselves — nothing at all before this fix) runs inside
// the decision==approve && stage.Type==plan block, so an approve of a NON-plan
// stage on the same run must record NO add_scope_files key. The assertion reads
// the COMMITTED audit payload, never the status code: the field is IGNORED off
// the plan stage rather than refused, so a status-only assertion stays green
// with the guard deleted.
func TestAddScopeFiles_NonPlanStageApprove_RecordsNothing(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	// A NON-plan stage on the same run. Implement (rather than deploy) keeps the
	// fixture free of the deploy gate's write:deploy scope + pre-flight, which
	// would refuse before the params construction under test is even reached.
	stage.Type = run.StageTypeImplement

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["/etc/passwd","../x"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the field is ignored off the plan stage, not refused):\n%s",
			w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if got, ok := payload["add_scope_files"]; ok {
		t.Errorf("a NON-plan-stage approve recorded add_scope_files = %#v; no gate validates this channel off the plan stage, so an ungated list must never reach the approval_submitted payload the prompt builder folds into implement scope", got)
	}
}

// TestRemoveScopeFiles_NonPlanStageApprove_RecordsNothing is the removal
// counterpart, and the sharper of the two exposures (#2598):
// validateRemoveScopeFiles' would-empty-a-non-empty-scope refusal is
// plan-block-only, so a non-plan-stage approve naming every scope path would
// empty the effective scope and re-enable the runner's `git add -A` fallback.
// The payload must carry none of remove_scope_files / scope_files_before /
// scope_files_after.
func TestRemoveScopeFiles_NonPlanStageApprove_RecordsNothing(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypeImplement

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","remove_scope_files":["/etc/passwd","../x"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the field is ignored off the plan stage, not refused):\n%s",
			w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	for _, key := range []string{"remove_scope_files", "scope_files_before", "scope_files_after"} {
		if got, ok := payload[key]; ok {
			t.Errorf("a NON-plan-stage approve recorded %s = %#v; the shape/presence/would-empty gates for this channel run on the plan stage alone, so an ungated removal must never reach the approval_submitted payload", key, got)
		}
	}
}

// TestScopeFileChannels_PlanStageApprove_StillRecords is the CONTROL for the
// two narrowing tests above: a PLAN-stage approve carrying both fields still
// records both, so re-homing them onto plan-block locals did not break the
// supported path. Scope declares two files, the add brings the effective set to
// three (the cap) and the removal takes it back to two, so every in-block gate
// passes on the merits rather than by being skipped.
func TestScopeFileChannels_PlanStageApprove_StillRecords(t *testing.T) {
	s, au, stage := newScopeChannelPlanServer(t, []plan.ScopeFile{
		// a_test.go, not a.go: the fixture spec requires
		// tests_added_or_updated, and a scope with no declared test path is
		// refused by checkPlanRequiredTests (#2660). b.go stays the removal
		// target, so the surviving scope keeps its test path.
		{Path: "backend/a_test.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
	})

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","add_scope_files":["backend/c.go"],"remove_scope_files":["backend/b.go"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if got := toStringSlice(payload["add_scope_files"]); !reflect.DeepEqual(got, []string{"backend/c.go"}) {
		t.Errorf("add_scope_files = %v, want [backend/c.go] — the plan-stage path must still record the flat add", got)
	}
	if got := toStringSlice(payload["remove_scope_files"]); !reflect.DeepEqual(got, []string{"backend/b.go"}) {
		t.Errorf("remove_scope_files = %v, want [backend/b.go] — the plan-stage path must still record the removal", got)
	}
}

// TestRemoveScopeFiles_PlanStageApprove_RecordsTrimmedPath pins the #1726
// normalization the removed `req.RemoveScopeFiles = trimmedRemove` write-back
// used to provide: a whitespace-padded removal path must be recorded TRIMMED,
// so the prompt-builder subtraction matches the real scope entry. Moving the
// value onto a plan-block local must carry the trimming with it.
func TestRemoveScopeFiles_PlanStageApprove_RecordsTrimmedPath(t *testing.T) {
	s, au, stage := newScopeChannelPlanServer(t, []plan.ScopeFile{
		// a_test.go, not a.go: the fixture spec requires
		// tests_added_or_updated, and a scope with no declared test path is
		// refused by checkPlanRequiredTests (#2660). b.go stays the removal
		// target, so the surviving scope keeps its test path.
		{Path: "backend/a_test.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
	})

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","remove_scope_files":["  backend/b.go  "]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if got := toStringSlice(payload["remove_scope_files"]); !reflect.DeepEqual(got, []string{"backend/b.go"}) {
		t.Errorf("remove_scope_files = %v, want [backend/b.go] (TRIMMED); the padded input would fail to subtract the real scope entry downstream", got)
	}
}

// TestSliceAddScopeFiles_CountsTowardScopeCap pins the cap-headroom
// interaction (binding condition 4): a slice-targeted add consumes
// max_files_changed headroom exactly like a flat add, so an add that pushes the
// effective scope over the cap is refused 422 plan_violates_scope_cap. A
// control approve WITHOUT the per-slice add on the identical fixture passes,
// so the 422 is attributable to the per-slice paths and not to the plan alone.
func TestSliceAddScopeFiles_CountsTowardScopeCap(t *testing.T) {
	// Cap is 3 (specImplementPathConstraints); the decomposed plan's top-level
	// scope declares exactly 3, leaving zero headroom.
	newCapServer := func(t *testing.T) (*Server, *run.Stage) {
		t.Helper()
		rr := newOrchestratorRepo()
		art := newFakeArtifactRepo()
		app := newFakeApprovalRepo()
		au := newApprovalAuditFake()
		o := &orchestrator.Orchestrator{Runs: rr}
		runRow := rr.seedRun()
		runRow.WorkflowID = "feature_change"
		runRow.WorkflowSpec = specImplementPathConstraints
		stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingApproval)
		p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
		p.Scope = plan.Scope{Files: scopeCapFiles(3)}
		seedBudgetPlanArtifact(t, art, stage.ID, p)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			ApprovalRepo: app,
			RunRepo:      rr,
			AuditRepo:    au,
			Orchestrator: o,
			ArtifactRepo: art,
		})
		return s, stage
	}

	t.Run("control: no per-slice add stays under cap", func(t *testing.T) {
		s, stage := newCapServer(t)
		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (3 files vs cap 3):\n%s", w.Code, w.Body.String())
		}
	})

	t.Run("per-slice add consumes headroom", func(t *testing.T) {
		s, stage := newCapServer(t)
		w := submitApproval(t, s, stage.ID,
			`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/extra.go"]}}`)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (4 effective files vs cap 3):\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"plan_violates_scope_cap"`) {
			t.Errorf("body missing plan_violates_scope_cap: %s", w.Body.String())
		}
	})
}

// TestSliceAddScopeFiles_FlatAddRefusalUnchanged is the #2103 regression pin:
// adding the per-slice channel must NOT loosen the flat add_scope_files refusal
// on a decomposed plan, nor its fail-closed indeterminate branch.
func TestSliceAddScopeFiles_FlatAddRefusalUnchanged(t *testing.T) {
	t.Run("decomposed plan still refuses flat add", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, app := newBudgetCheckServer(t, art)
		p := decomposedPlanWithScopedSlices([]string{"slice-a", "slice-b"}, nil)
		_, stage := seedBudgetRun(t, rr, art, p)

		w := submitApproval(t, s, stage.ID,
			`{"decision":"approve","add_scope_files":["backend/a.go"]}`)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"plan_add_scope_files_fans_into_slices"`) {
			t.Errorf("body missing plan_add_scope_files_fans_into_slices: %s", w.Body.String())
		}
		var foundGate bool
		for _, e := range au.appended {
			if e.Category == "plan_add_scope_files_fans_into_slices" {
				foundGate = true
			}
		}
		if !foundGate {
			t.Errorf("expected the #2103 gate audit entry, got %+v", au.appended)
		}
		if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
			t.Errorf("approval rows = %d (err=%v), want 0", len(rows), err)
		}
	})

	t.Run("indeterminate plan still fails closed on flat add", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, _, app := newBudgetCheckServer(t, art)
		r := rr.seedRun()
		stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)

		// #5392: through the handler the exclusivity gate fails closed on a
		// plan stage with no plan artifact first (handler leg below), so the
		// #2103 gate's indeterminate leg is pinned by calling it directly.
		w, req := planGateRecorder(stage.ID)
		if s.checkDecomposedAddScopeFiles(w, req, stage, []string{"backend/a.go"}) {
			t.Fatal("checkDecomposedAddScopeFiles admitted the add; want a fail-closed refusal")
		}
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"plan_indeterminate"`) {
			t.Errorf("body missing the fail-closed indeterminate reason: %s", w.Body.String())
		}

		hw := submitApproval(t, s, stage.ID,
			`{"decision":"approve","add_scope_files":["backend/a.go"]}`)
		assertExclusivityUnverifiable(t, hw, http.StatusConflict, "no_plan_artifact")
		if rows, _ := app.ListForStage(context.Background(), stage.ID); len(rows) != 0 {
			t.Errorf("approval rows = %d, want 0", len(rows))
		}
	})
}

// TestScopePathsOverlap is the ownership-containment unit table (binding
// condition 1). It pins that equality is NOT the comparison: a directory
// contains its files in BOTH directions, trailing slashes normalise, and
// sibling prefixes never conflict.
func TestScopePathsOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"pkg/foo.go", "pkg/foo.go", true},
		{"pkg/foo/", "pkg/foo", true},
		{"pkg/foo/", "pkg/foo/inner.go", true},
		{"pkg/foo/inner.go", "pkg/foo/", true},
		{"pkg/foo", "pkg/foo/inner.go", true},
		{"pkg/foo/a/b.go", "pkg/foo", true},
		{"pkg/foo", "pkg/foobar", false},
		{"pkg/foo/", "pkg/foobar/x.go", false},
		{"pkg/foobar", "pkg/foo/x.go", false},
		{"pkg/a.go", "pkg/b.go", false},
		{"", "pkg/a.go", false},
		{"", "", true},
	}
	for _, c := range cases {
		if got := scopePathsOverlap(c.a, c.b); got != c.want {
			t.Errorf("scopePathsOverlap(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// --- Approve-comment byte-cap refusal (#2583) ---

// approveBodyWithComment renders a POST-approvals body carrying a comment of
// exactly n bytes, JSON-escaped.
func approveBodyWithComment(t *testing.T, decision string, n int) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"decision": decision,
		"comment":  strings.Repeat("a", n),
	})
	if err != nil {
		t.Fatalf("marshal approve body: %v", err)
	}
	return string(body)
}

// TestSubmitApproval_OverCapApprove_Refused pins per-failure-mode test 1: an
// approve comment past prompt.MaxApprovalConditionBytes is refused 400
// validation_failed, the details name field=comment and carry the byte
// arithmetic, AND — because the control's effect is COMMITTED STATE — no
// approval row is inserted. The over-cap comment is built BY CONSTRUCTION
// (strings.Repeat to cap+1) rather than by calling the validator in setup, so
// the RED under a deleted control lands on the status/no-row assertions.
func TestSubmitApproval_OverCapApprove_Refused(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	// overBy is a DISTINCTIVE, non-trivial overflow (not 1) so the overflow
	// assertion below cannot be satisfied vacuously: `strings.Contains(body,
	// "1")` was trivially true against the actual byte count (which contains a
	// "1") and nearly any digit-bearing body (#2583 fix-up). The overflow is now
	// pinned to the STRUCTURED details key, so the arithmetic
	// bytes-minus-cap==overflow is genuinely asserted.
	overBy := 137
	n := prompt.MaxApprovalConditionBytes + overBy
	w := submitApproval(t, s, stage.ID, approveBodyWithComment(t, "approve", n))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"validation_failed"`) {
		t.Errorf("body missing validation_failed: %s", body)
	}
	if !strings.Contains(body, `"comment"`) {
		t.Errorf("body missing field=comment: %s", body)
	}
	// The details name the actual byte count, the cap, and the overflow — each
	// pinned to its STRUCTURED JSON key so the assertion is non-vacuous. The
	// envelope is emitted by a plain json.Encoder (no indent), so keys serialize
	// as `"<key>":<int>` with no space after the colon. The `"bytes":<n>` match
	// cannot alias `"max_bytes":<cap>` because the quote immediately precedes
	// `bytes` only in the former.
	for _, want := range []string{
		fmt.Sprintf(`"bytes":%d`, n),
		fmt.Sprintf(`"max_bytes":%d`, prompt.MaxApprovalConditionBytes),
		fmt.Sprintf(`"overflow_bytes":%d`, overBy),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("refusal body missing %q (actual/cap/overflow details); got:\n%s", want, body)
		}
	}
	// COMMITTED-STATE assertion: no approval row inserted, no advance, no audit.
	if len(ar.all) != 0 {
		t.Errorf("approval rows = %d, want 0 (over-cap approve must insert no row)", len(ar.all))
	}
	if len(rr.transitions) != 0 {
		t.Errorf("transitions = %d, want 0 (refused approve must not advance)", len(rr.transitions))
	}
	if len(au.appended) != 0 {
		t.Errorf("audit entries = %d, want 0 (refused approve emits no audit)", len(au.appended))
	}
}

// TestSubmitApproval_AtCapApprove_Recorded pins per-failure-mode test 2: an
// approve comment of exactly prompt.MaxApprovalConditionBytes bytes is admitted
// (200), advances the stage, and stores the comment verbatim. This is the >
// (not >=) boundary — a no-op cap constant would still pass 200 but the
// paired over-cap test above fails, and the at-cap tail-delivery prompt test
// pins the render.
func TestSubmitApproval_AtCapApprove_Recorded(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	n := prompt.MaxApprovalConditionBytes
	w := submitApproval(t, s, stage.ID, approveBodyWithComment(t, "approve", n))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 1 {
		t.Fatalf("approval rows = %d, want 1", len(ar.all))
	}
	if ar.all[0].Comment == nil || *ar.all[0].Comment != strings.Repeat("a", n) {
		t.Errorf("stored comment not verbatim at cap")
	}
	if len(rr.transitions) != 1 || rr.transitions[0].To != run.StageStateSucceeded {
		t.Errorf("transitions = %+v, want one succeed", rr.transitions)
	}
}

// TestSubmitApproval_UnderCapApprove_Unchanged pins per-failure-mode test 3:
// an ordinary under-cap approve comment is byte-identical to today.
func TestSubmitApproval_UnderCapApprove_Unchanged(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"looks good"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 1 || ar.all[0].Comment == nil || *ar.all[0].Comment != "looks good" {
		t.Errorf("under-cap approve not recorded verbatim: %+v", ar.all)
	}
	if len(rr.transitions) != 1 {
		t.Errorf("transitions = %d, want 1", len(rr.transitions))
	}
}

// TestSubmitApproval_OverCapReject_NotRefused pins per-failure-mode test 4: the
// documented carve-out. A REJECT comment past the cap is NOT refused — it feeds
// the advisory PriorRejectionFeedback channel, not binding conditions — so an
// over-cap reject still records (200, category-D fail). Pinning it stops a later
// change silently widening the refusal to rejects.
func TestSubmitApproval_OverCapReject_NotRefused(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	n := prompt.MaxApprovalConditionBytes + 1000
	w := submitApproval(t, s, stage.ID, approveBodyWithComment(t, "reject", n))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (over-cap reject is exempt):\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 1 {
		t.Errorf("reject row = %d, want 1 (over-cap reject must record)", len(ar.all))
	}
	var got stageResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.State != string(run.StageStateFailed) {
		t.Errorf("State = %q, want failed (reject)", got.State)
	}
}

// TestApprovalAudit_AmendAcceptanceCriteria_RecordedOnSameRow pins the #2581
// persistence seam: the amendment lands on the SAME approval_submitted entry as
// the reason that motivated it, and each retirement's id, reason and SOURCE are
// reconstructable from the chain alone — read back through the seam that every
// consumer uses.
func TestApprovalAudit_AmendAcceptanceCriteria_RecordedOnSameRow(t *testing.T) {
	s, _, au, _, runRow, stage := newAmendServer(t, amendCriteria())

	w := submitApproval(t, s, stage.ID, `{"decision":"approve",`+
		`"comment":"narrow the design to the resolver seam",`+
		`"amend_acceptance_criteria":[{"id":"crit-2","action":"retire","reason":"condition 1 dropped its surface"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if payload["comment"] != "narrow the design to the resolver seam" {
		t.Errorf("comment = %v, want the approval reason on the SAME row", payload["comment"])
	}
	entries, _ := payload["amend_acceptance_criteria"].([]any)
	if len(entries) != 1 {
		t.Fatalf("amend_acceptance_criteria = %v, want one entry", payload["amend_acceptance_criteria"])
	}
	first, _ := entries[0].(map[string]any)
	if first["id"] != "crit-2" || first["action"] != "retire" ||
		first["reason"] != "condition 1 dropped its surface" {
		t.Errorf("recorded amendment = %v, want the id/action/reason verbatim", first)
	}

	// Reconstructable from the chain alone: feed the recorded row back through
	// the seam and assert the retirement's provenance.
	au.seedApprovalEntry(runRow.ID, stage.ID, 1, "approve", []acceptanceCriteriaAmendment{
		{ID: "crit-2", Action: "retire", Reason: "condition 1 dropped its surface"},
	})
	p := &plan.Plan{Verification: plan.Verification{AcceptanceCriteria: amendCriteria()}}
	eff, err := s.resolveEffectiveAcceptanceCriteria(context.Background(), runRow.ID, p, nil)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(eff.Retired) != 1 || eff.Retired[0].Source != acceptanceRetirementSourceOperator {
		t.Errorf("retired provenance = %+v, want one operator_approval retirement", eff.Retired)
	}
}

// TestApprovalAudit_AmendAcceptanceCriteria_AddRecordedOnSameRow extends the
// #2581 persistence seam to the #3181 add action: the add lands on the SAME
// approval_submitted entry as the reason that motivated it, with its id, reason
// AND statement, and feeding that recorded row back through the seam
// materializes the operator-authored criterion (Live + AllIDs + Added, with
// operator_approval provenance) — reconstructable from the chain alone.
func TestApprovalAudit_AmendAcceptanceCriteria_AddRecordedOnSameRow(t *testing.T) {
	s, _, au, _, runRow, stage := newAmendServer(t, amendCriteria())

	w := submitApproval(t, s, stage.ID, `{"decision":"approve",`+
		`"comment":"the plan never drives the delete route",`+
		`"amend_acceptance_criteria":[{"id":"crit-delete","action":"add","reason":"missing drivable criterion","statement":"DELETE /widgets/1 returns 204"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	payload := findApprovalSubmittedPayload(t, au.appended)
	if payload["comment"] != "the plan never drives the delete route" {
		t.Errorf("comment = %v, want the approval reason on the SAME row", payload["comment"])
	}
	entries, _ := payload["amend_acceptance_criteria"].([]any)
	if len(entries) != 1 {
		t.Fatalf("amend_acceptance_criteria = %v, want one entry", payload["amend_acceptance_criteria"])
	}
	first, _ := entries[0].(map[string]any)
	if first["id"] != "crit-delete" || first["action"] != "add" ||
		first["reason"] != "missing drivable criterion" || first["statement"] != "DELETE /widgets/1 returns 204" {
		t.Errorf("recorded amendment = %v, want the id/action/reason/statement verbatim", first)
	}

	// Reconstructable from the chain alone: feed the RECORDED entry (decoded
	// from the captured payload, not re-typed) back through the seam.
	raw, _ := json.Marshal(first)
	var recorded acceptanceCriteriaAmendment
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatalf("decode recorded amendment: %v", err)
	}
	au.seedApprovalEntry(runRow.ID, stage.ID, 1, "approve", []acceptanceCriteriaAmendment{recorded})
	p := &plan.Plan{Verification: plan.Verification{AcceptanceCriteria: amendCriteria()}}
	eff, err := s.resolveEffectiveAcceptanceCriteria(context.Background(), runRow.ID, p, nil)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(eff.Added) != 1 || eff.Added[0] != "crit-delete" {
		t.Fatalf("Added = %v, want [crit-delete]", eff.Added)
	}
	last := eff.Live[len(eff.Live)-1]
	if last.ID != "crit-delete" || last.Statement != "DELETE /widgets/1 returns 204" ||
		last.SourceRef != acceptanceAdditionSourceOperator || last.Rationale != "missing drivable criterion" {
		t.Errorf("added criterion provenance = %+v, want operator_approval with the recorded reason", last)
	}
	if eff.AllIDs[len(eff.AllIDs)-1] != "crit-delete" {
		t.Errorf("AllIDs = %v, want crit-delete in the served superset", eff.AllIDs)
	}
}

// wantPreChangeAmendlessApprovalPayload is the FROZEN pre-#2581 approval_
// submitted payload for the newAmendServer fixture's plain `approve` with a
// comment, with the stage id substituted at assert time.
//
// PROVENANCE: the payload map writeApprovalAudit builds is marshalled with
// json.Marshal, so its keys are emitted in sorted order and the whole payload is
// byte-comparable. This literal enumerates every key an amendment-less approve
// recorded BEFORE the channel existed — it is written out here rather than
// derived from the recorded entry, which is what makes the byte claim checkable:
// a same-keys-different-bytes regression (an added key, a changed value, a
// reordering) fails this comparison, while an absence check would pass it. When
// an unrelated change deliberately adds a key to every approval payload,
// regenerate this constant and say so.
const wantPreChangeAmendlessApprovalPayload = `{"approver":"github:test-operator",` +
	`"channel":"interactive","comment":"looks good","decision":"approve",` +
	`"identity":{"provider":"github","subject":"github:test-operator"},` +
	`"stage_id":%q,"surface":"api"}`

// TestApprovalAudit_NoAmendments_PayloadByteIdentical is the inert-when-unused
// control (#2581): an approve that does not use the channel records an
// approval_submitted payload BYTE-IDENTICAL to the frozen pre-change shape above
// — not merely one missing the amend_acceptance_criteria key.
func TestApprovalAudit_NoAmendments_PayloadByteIdentical(t *testing.T) {
	s, _, au, _, _, stage := newAmendServer(t, amendCriteria())

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"looks good"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, present := payload["amend_acceptance_criteria"]; present {
		t.Errorf("amend_acceptance_criteria present on an amendment-less approve: %v", payload)
	}
	var got []byte
	for _, e := range au.appended {
		if e.Category == "approval_submitted" {
			got = e.Payload
			break
		}
	}
	if got == nil {
		t.Fatalf("expected an approval_submitted audit entry, got %+v", au.appended)
	}
	want := fmt.Sprintf(wantPreChangeAmendlessApprovalPayload, stage.ID.String())
	// The bound plan's id joined the payload later; take it out of the frozen
	// comparison.
	planID, _ := payload["plan_artifact_id"].(string)
	if planID == "" {
		t.Error("approval_submitted does not name the plan")
	}
	got = []byte(strings.Replace(string(got), `"plan_artifact_id":"`+planID+`",`, "", 1))
	if string(got) != want {
		t.Errorf("amendment-less approve payload is not byte-identical to the pre-#2581 shape:\n got %s\nwant %s", got, want)
	}
	// The frozen golden itself must not carry the new key — a golden
	// regenerated from post-change output would otherwise pass silently.
	if strings.Contains(wantPreChangeAmendlessApprovalPayload, "amend_acceptance_criteria") {
		t.Error("the frozen pre-change golden carries amend_acceptance_criteria; it was regenerated from post-change code")
	}
}

// ---------------------------------------------------------------------------
// Per-slice MOVE channel (#2596) — validation, gate, audit, and counterfactuals.
// ---------------------------------------------------------------------------

// moveRefusal drives one move_scope_files_to_slice approve against a decomposed
// plan and returns the recorder + fakes, asserting nothing itself. Mirrors
// sliceAddRefusal.
func moveRefusal(t *testing.T, p *plan.Plan, body string) (*httptest.ResponseRecorder, *fakeApprovalRepo, *approvalAuditFake, *run.Stage) {
	t.Helper()
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	_, stage := seedBudgetRun(t, rr, art, p)
	return submitApproval(t, s, stage.ID, body), app, au, stage
}

// assertSliceMoveValidationFailed asserts a 400 validation_failed carrying the
// move_scope_files_to_slice field and the given details.reason, plus the two
// pre-Submit invariants: NO approval row inserted and NO approval_submitted
// audit entry. Mirrors assertSliceAddValidationFailed.
func assertSliceMoveValidationFailed(t *testing.T, w *httptest.ResponseRecorder, app *fakeApprovalRepo, au *approvalAuditFake, stage *run.Stage, wantReason string) map[string]any {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	if env.Error.Code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", env.Error.Code)
	}
	if got, _ := env.Error.Details["field"].(string); got != "move_scope_files_to_slice" {
		t.Errorf("details.field = %q, want move_scope_files_to_slice", got)
	}
	if got, _ := env.Error.Details["reason"].(string); got != wantReason {
		t.Errorf("details.reason = %q, want %q\nmessage: %s", got, wantReason, env.Error.Message)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 400 = %d (err=%v), want 0 (refused before insert)", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
	return env.Error.Details
}

// twoScopedSlices is the canonical two-slice fixture the move tests reuse: slice
// 0 ("slice-a") owns backend/a.go + backend/a2.go, slice 1 ("slice-b") owns
// backend/b.go. Moving a.go from a to b leaves a still non-empty (a2.go).
func twoScopedSlices() *plan.Plan {
	return decomposedPlanWithScopedSlices(
		[]string{"slice-a", "slice-b"},
		[]*plan.Scope{sliceScope("backend/a.go", "backend/a2.go"), sliceScope("backend/b.go")},
	)
}

// (1) slice_key_ambiguous
func TestSliceMoveScopeFiles_AmbiguousKey_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"dup", "dup"},
		[]*plan.Scope{sliceScope("backend/a.go"), sliceScope("backend/b.go")},
	)
	w, app, au, stage := moveRefusal(t, p,
		`{"decision":"approve","move_scope_files_to_slice":{"dup":["backend/a.go"]}}`)
	assertSliceMoveValidationFailed(t, w, app, au, stage, "slice_key_ambiguous")
}

// (2) slice_key_unresolvable
func TestSliceMoveScopeFiles_UnresolvableKey_Returns400(t *testing.T) {
	w, app, au, stage := moveRefusal(t, twoScopedSlices(),
		`{"decision":"approve","move_scope_files_to_slice":{"no-such":["backend/a.go"]}}`)
	assertSliceMoveValidationFailed(t, w, app, au, stage, "slice_key_unresolvable")
}

// (3) duplicate_slice_key
func TestSliceMoveScopeFiles_DuplicateKey_Returns400(t *testing.T) {
	w, app, au, stage := moveRefusal(t, twoScopedSlices(),
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"],"slice-b":["backend/a2.go"]}}`)
	assertSliceMoveValidationFailed(t, w, app, au, stage, "duplicate_slice_key")
}

// (4) empty_path
func TestSliceMoveScopeFiles_EmptyPath_Returns400(t *testing.T) {
	w, app, au, stage := moveRefusal(t, twoScopedSlices(),
		`{"decision":"approve","move_scope_files_to_slice":{"1":["   "]}}`)
	assertSliceMoveValidationFailed(t, w, app, au, stage, "empty_path")
}

// (5) path_not_repo_relative
func TestSliceMoveScopeFiles_InvalidPath_Returns400(t *testing.T) {
	for name, body := range map[string]string{
		"leading slash": `{"decision":"approve","move_scope_files_to_slice":{"1":["/etc/passwd"]}}`,
		"dot dot":       `{"decision":"approve","move_scope_files_to_slice":{"1":["../outside.go"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			w, app, au, stage := moveRefusal(t, twoScopedSlices(), body)
			assertSliceMoveValidationFailed(t, w, app, au, stage, "path_not_repo_relative")
		})
	}
}

// (6) empty_path_list
func TestSliceMoveScopeFiles_EmptyPathList_Returns400(t *testing.T) {
	w, app, au, stage := moveRefusal(t, twoScopedSlices(),
		`{"decision":"approve","move_scope_files_to_slice":{"1":[]}}`)
	assertSliceMoveValidationFailed(t, w, app, au, stage, "empty_path_list")
}

// (7) path_under_two_slices — the same path listed under two destination keys.
func TestSliceMoveScopeFiles_PathUnderTwoSlices_Returns400(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"slice-a", "slice-b", "slice-c"},
		[]*plan.Scope{sliceScope("backend/a.go", "backend/a2.go"), sliceScope("backend/b.go"), sliceScope("backend/c.go")},
	)
	w, app, au, stage := moveRefusal(t, p,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"],"2":["backend/a.go"]}}`)
	details := assertSliceMoveValidationFailed(t, w, app, au, stage, "path_under_two_slices")
	if got, _ := details["path"].(string); got != "backend/a.go" {
		t.Errorf("details.path = %q, want backend/a.go", got)
	}
}

// (8)/(d) path_in_both_scope_channels — COUNTERFACTUAL for the cross-channel
// disjointness branch. add is a VALID net-new add to slice-a; the move names the
// SAME path targeting slice-b. Deleting the disjointness branch would let the
// move fall through to ownership resolution — a.go IS owned by slice-a, so the
// move would SUCCEED (200) — so the assertion on 400/path_in_both_scope_channels
// goes RED. Bad state seeded BY CONSTRUCTION (one map naming the path in each).
func TestSliceMoveScopeFiles_RefusesPathInBothChannels(t *testing.T) {
	w, app, au, stage := moveRefusal(t, twoScopedSlices(),
		`{"decision":"approve","add_scope_files_to_slice":{"0":["backend/a.go"]},"move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	details := assertSliceMoveValidationFailed(t, w, app, au, stage, "path_in_both_scope_channels")
	if got, _ := details["path"].(string); got != "backend/a.go" {
		t.Errorf("details.path = %q, want backend/a.go", got)
	}
}

// (9)/(a) path_not_in_declared_scope — COUNTERFACTUAL. A path declared in NO
// slice has nothing to move; the refusal must NAME add_scope_files_to_slice as
// the channel that adds a net-new path. Deleting the branch lets the move return
// a nil resolved list and record an empty move → the 400 assertion goes RED.
func TestSliceMoveScopeFiles_RefusesPathNotInDeclaredScope(t *testing.T) {
	w, app, au, stage := moveRefusal(t, twoScopedSlices(),
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/nowhere.go"]}}`)
	details := assertSliceMoveValidationFailed(t, w, app, au, stage, "path_not_in_declared_scope")
	if got, _ := details["add_channel"].(string); got != "add_scope_files_to_slice" {
		t.Errorf("details.add_channel = %q, want add_scope_files_to_slice", got)
	}
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if !strings.Contains(env.Error.Message, "add_scope_files_to_slice") {
		t.Errorf("message must name the add channel as the remedy: %q", env.Error.Message)
	}
}

// (10)/(b) move_requires_exact_owned_path — COUNTERFACTUAL for the exact-identity
// requirement. Slice 0 owns a DIRECTORY backend/pkg/foo/; the move names a FILE
// inside it, which is only a containment overlap, not an exact owned path.
// Widening the owner scan to scopePathsOverlap would MATCH the directory and turn
// this into a valid move (200), so the 400/move_requires_exact_owned_path
// assertion goes RED. overlap_kind must be reported.
func TestSliceMoveScopeFiles_RefusesContainmentOnlyOverlap(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"dir owner", "other"},
		[]*plan.Scope{sliceScope("backend/pkg/foo/", "backend/keep.go"), sliceScope("backend/other.go")},
	)
	w, app, au, stage := moveRefusal(t, p,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/pkg/foo/inner.go"]}}`)
	details := assertSliceMoveValidationFailed(t, w, app, au, stage, "move_requires_exact_owned_path")
	if got, _ := details["overlap_kind"].(string); got == "" {
		t.Errorf("details.overlap_kind must be reported, got empty")
	}
	if got, _ := details["overlap_path"].(string); got != "backend/pkg/foo/" {
		t.Errorf("details.overlap_path = %q, want backend/pkg/foo/", got)
	}
}

// (10b)/(c') move_requires_exact_owned_path on a TRAILING-SLASH ALIAS —
// COUNTERFACTUAL for the byte-exact ownership requirement. Slice 0 owns a
// DIRECTORY backend/pkg/foo/; the move names the SAME directory WITHOUT the
// trailing slash (backend/pkg/foo). normalizeOwnershipPath makes the two equal,
// so the owner scan MATCHES — but the accepted spelling folds VERBATIM into the
// destination, so admitting the alias would drop the trailing slash and narrow
// the destination to a file path while the source directory is removed. Deleting
// the `owner >= 0 && ownerPath != p` refusal turns this into a valid move (200,
// destination gains the narrowed "backend/pkg/foo"), so the
// 400/move_requires_exact_owned_path assertion goes RED. Seeded BY CONSTRUCTION
// (the source keeps backend/keep.go so this is not the empty-source refusal).
func TestSliceMoveScopeFiles_RefusesTrailingSlashAlias(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"dir owner", "other"},
		[]*plan.Scope{sliceScope("backend/pkg/foo/", "backend/keep.go"), sliceScope("backend/other.go")},
	)
	w, app, au, stage := moveRefusal(t, p,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/pkg/foo"]}}`)
	details := assertSliceMoveValidationFailed(t, w, app, au, stage, "move_requires_exact_owned_path")
	if got, _ := details["declared_path"].(string); got != "backend/pkg/foo/" {
		t.Errorf("details.declared_path = %q, want backend/pkg/foo/ (the exact spelling to retry with)", got)
	}
	if got, _ := details["owner_slice"].(float64); int(got) != 0 {
		t.Errorf("details.owner_slice = %v, want 0", details["owner_slice"])
	}
}

// (10c) LOAD-BEARING directory move: the EXACT declared spelling (trailing slash
// intact) is accepted and the destination fold PRESERVES the trailing slash — the
// recorded canonical map and resolved list both carry "backend/pkg/foo/", not the
// narrowed "backend/pkg/foo". This is the positive control that the byte-exact
// refusal above does not simply forbid directory moves outright.
func TestSliceMoveScopeFiles_DirectoryMovePreservesTrailingSlash(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	p := decomposedPlanWithScopedSlices(
		[]string{"dir owner", "other"},
		[]*plan.Scope{sliceScope("backend/pkg/foo/", "backend/keep.go"), sliceScope("backend/other.go")},
	)
	_, stage := seedBudgetRun(t, rr, art, p)
	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/pkg/foo/"]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (an EXACT directory spelling is a valid move):\n%s", w.Code, w.Body.String())
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 1 {
		t.Errorf("approval rows = %d (err=%v), want 1", len(rows), err)
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	rawMap, _ := json.Marshal(payload["move_scope_files_to_slice"])
	if want := `{"1":["backend/pkg/foo/"]}`; string(rawMap) != want {
		t.Errorf("move_scope_files_to_slice = %s, want %s (trailing slash PRESERVED)", rawMap, want)
	}
	var gotResolved []movedPath
	rawResolved, _ := json.Marshal(payload["move_scope_files_resolved"])
	if err := json.Unmarshal(rawResolved, &gotResolved); err != nil {
		t.Fatalf("unmarshal resolved: %v", err)
	}
	wantResolved := []movedPath{{Path: "backend/pkg/foo/", FromSlice: 0, ToSlice: 1}}
	if !reflect.DeepEqual(gotResolved, wantResolved) {
		t.Errorf("move_scope_files_resolved = %+v, want %+v (trailing slash PRESERVED on the destination)", gotResolved, wantResolved)
	}
}

// (11) path_already_owned_by_destination — a no-op move to the owning slice.
func TestSliceMoveScopeFiles_AlreadyOwnedByDestination_Returns400(t *testing.T) {
	w, app, au, stage := moveRefusal(t, twoScopedSlices(),
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/b.go"]}}`)
	assertSliceMoveValidationFailed(t, w, app, au, stage, "path_already_owned_by_destination")
}

// (12)/(c) move_would_empty_source_slice — COUNTERFACTUAL. Slice 0 owns ONLY
// a.go; moving it away empties the source. Deleting the branch lets the move
// succeed (200), stranding the source child at dispatch, so the 400 assertion
// goes RED. Seeded BY CONSTRUCTION (a single-path source slice).
func TestSliceMoveScopeFiles_RefusesEmptyingSourceSlice(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"slice-a", "slice-b"},
		[]*plan.Scope{sliceScope("backend/a.go"), sliceScope("backend/b.go")},
	)
	w, app, au, stage := moveRefusal(t, p,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	details := assertSliceMoveValidationFailed(t, w, app, au, stage, "move_would_empty_source_slice")
	if got, _ := details["source_slice"].(float64); int(got) != 0 {
		t.Errorf("details.source_slice = %v, want 0", details["source_slice"])
	}
}

// (13) 422 plan_not_decomposed on a positively FLAT plan.
func TestSliceMoveScopeFiles_FlatPlan_Returns422(t *testing.T) {
	p := &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 5}
	w, app, au, stage := moveRefusal(t, p,
		`{"decision":"approve","move_scope_files_to_slice":{"0":["backend/a.go"]}}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Error.Code != "plan_slice_move_scope_files_requires_decomposed_plan" {
		t.Fatalf("code = %q, want plan_slice_move_scope_files_requires_decomposed_plan", env.Error.Code)
	}
	if got, _ := env.Error.Details["reason"].(string); got != "plan_not_decomposed" {
		t.Errorf("details.reason = %q, want plan_not_decomposed", got)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows = %d (err=%v), want 0", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
}

// assertMoveRequiresDecomposed422 asserts a 422
// plan_slice_move_scope_files_requires_decomposed_plan with plan_indeterminate,
// plus the two pre-Submit invariants.
func assertMoveRequiresDecomposed422Indeterminate(t *testing.T, w *httptest.ResponseRecorder, app *fakeApprovalRepo, au *approvalAuditFake, stage *run.Stage) {
	t.Helper()
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (fail closed):\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Error.Code != "plan_slice_move_scope_files_requires_decomposed_plan" {
		t.Errorf("code = %q, want plan_slice_move_scope_files_requires_decomposed_plan", env.Error.Code)
	}
	if got, _ := env.Error.Details["reason"].(string); got != "plan_indeterminate" {
		t.Errorf("details.reason = %q, want plan_indeterminate", got)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows = %d (err=%v), want 0", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
}

// (14a) 422 plan_indeterminate on a run with no plan artifact.
func TestSliceMoveScopeFiles_NoPlanArtifact_FailsClosed(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if _, _, ok := s.checkSliceMoveScopeFiles(w, req, stage, map[string][]string{"0": {"backend/a.go"}}, nil); ok {
		t.Fatal("checkSliceMoveScopeFiles admitted the move; want a fail-closed refusal")
	}
	assertMoveRequiresDecomposed422Indeterminate(t, w, app, au, stage)
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, no_plan_artifact) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"0":["backend/a.go"]}}`)
	assertExclusivityUnverifiable(t, hw, http.StatusConflict, "no_plan_artifact")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// (14b) 422 plan_indeterminate on a plan READ failure.
func TestSliceMoveScopeFiles_PlanLoadError_FailsClosed(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	_, stage := seedBudgetRun(t, rr, art, twoScopedSlices())
	art.listErr = errors.New("artifact store unavailable")
	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if _, _, ok := s.checkSliceMoveScopeFiles(w, req, stage, map[string][]string{"1": {"backend/a.go"}}, nil); ok {
		t.Fatal("checkSliceMoveScopeFiles admitted the move; want a fail-closed refusal")
	}
	assertMoveRequiresDecomposed422Indeterminate(t, w, app, au, stage)
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, artifact_read_failed) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	assertExclusivityUnverifiable(t, hw, http.StatusInternalServerError, "artifact_read_failed")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// (14c) 422 plan_indeterminate on an UNWIRED ArtifactRepo — proving the
// fail-closed posture has NO config-absence carve-out. loadApprovedPlanForRun
// returns (nil, nil) with no ArtifactRepo, treated as indeterminate.
func TestSliceMoveScopeFiles_UnwiredArtifactRepo_FailsClosed(t *testing.T) {
	rr := newOrchestratorRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: app,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		// ArtifactRepo deliberately UNWIRED.
	})
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	// #5392: through the handler, the decomposition / split_proposal
	// exclusivity gate now fails closed on this fixture BEFORE this gate is
	// reached (the handler leg below pins that), so this gate's own contract
	// is pinned by calling it directly.
	w, req := planGateRecorder(stage.ID)
	if _, _, ok := s.checkSliceMoveScopeFiles(w, req, stage, map[string][]string{"0": {"backend/a.go"}}, nil); ok {
		t.Fatal("checkSliceMoveScopeFiles admitted the move; want a fail-closed refusal")
	}
	assertMoveRequiresDecomposed422Indeterminate(t, w, app, au, stage)
	// Handler leg: the same approve is refused by the exclusivity gate
	// (fail-closed, artifact_store_unconfigured) and records no approval row.
	hw := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"0":["backend/a.go"]}}`)
	assertExclusivityUnverifiable(t, hw, http.StatusServiceUnavailable, "artifact_store_unconfigured")
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after the handler refusal = %d (err=%v), want 0", len(rows), err)
	}
}

// moveDispatchGuardFixture seeds a decomposed plan run and returns the server +
// fakes so a test can seed sibling children before approving a move.
func moveDispatchGuardFixture(t *testing.T, p *plan.Plan) (*Server, *orchestratorRepo, *approvalAuditFake, *fakeApprovalRepo, *run.Run, *run.Stage) {
	t.Helper()
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	parent, stage := seedBudgetRun(t, rr, art, p)
	return s, rr, au, app, parent, stage
}

// assertMoveAfterDispatch409 asserts a 409 plan_slice_move_after_dispatch with
// the given reason + the two pre-Submit invariants.
func assertMoveAfterDispatch409(t *testing.T, w *httptest.ResponseRecorder, app *fakeApprovalRepo, au *approvalAuditFake, stage *run.Stage, wantReason string) map[string]any {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Error.Code != "plan_slice_move_after_dispatch" {
		t.Errorf("code = %q, want plan_slice_move_after_dispatch", env.Error.Code)
	}
	if got, _ := env.Error.Details["reason"].(string); got != wantReason {
		t.Errorf("details.reason = %q, want %q", got, wantReason)
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows = %d (err=%v), want 0", len(rows), err)
	}
	assertNoApprovalSubmittedAudit(t, au)
	return env.Error.Details
}

// (15)/(e) 409 slice_already_started with a SOURCE-slice child in running —
// COUNTERFACTUAL for the dispatched-sibling guard. The child is built directly in
// StateRunning (definitionally past pending). Deleting the guard lets the move
// succeed (200), so the 409 assertion goes RED.
func TestCheckSliceMoveScopeFiles_RefusesAfterSourceSliceDispatched(t *testing.T) {
	s, rr, au, app, parent, stage := moveDispatchGuardFixture(t, twoScopedSlices())
	rr.seedDecomposedChild(parent.ID, 0, run.StateRunning) // source slice a
	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	details := assertMoveAfterDispatch409(t, w, app, au, stage, "slice_already_started")
	if got, _ := details["child_state"].(string); got != "running" {
		t.Errorf("details.child_state = %q, want running", got)
	}
	if got, _ := details["slice_index"].(float64); int(got) != 0 {
		t.Errorf("details.slice_index = %v, want 0 (the source slice)", details["slice_index"])
	}
}

// (16) 409 slice_already_started with a DESTINATION-slice child in running.
func TestCheckSliceMoveScopeFiles_RefusesAfterDestSliceDispatched(t *testing.T) {
	s, rr, au, app, parent, stage := moveDispatchGuardFixture(t, twoScopedSlices())
	rr.seedDecomposedChild(parent.ID, 1, run.StateRunning) // destination slice b
	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	details := assertMoveAfterDispatch409(t, w, app, au, stage, "slice_already_started")
	if got, _ := details["slice_index"].(float64); int(got) != 1 {
		t.Errorf("details.slice_index = %v, want 1 (the destination slice)", details["slice_index"])
	}
}

// (17)/(f) 409 dispatch_state_indeterminate on a ListRuns error — COUNTERFACTUAL
// for the guard's fail-closed leg. Deleting the error->refuse leg (degrade to
// admit) lets the move succeed (200), so the 409 assertion goes RED.
func TestCheckSliceMoveScopeFiles_FailsClosedOnListRunsError(t *testing.T) {
	s, rr, au, app, _, stage := moveDispatchGuardFixture(t, twoScopedSlices())
	rr.listRunsErr = errors.New("db unavailable")
	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	assertMoveAfterDispatch409(t, w, app, au, stage, "dispatch_state_indeterminate")
}

// A pending source/dest child does NOT block the move — the guard only refuses a
// child past 'pending'. This is the non-conflict control for the guard.
func TestCheckSliceMoveScopeFiles_PendingSiblingDoesNotBlock(t *testing.T) {
	s, rr, _, app, parent, stage := moveDispatchGuardFixture(t, twoScopedSlices())
	rr.seedDecomposedChild(parent.ID, 0, run.StatePending)
	rr.seedDecomposedChild(parent.ID, 1, run.StatePending)
	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]} }`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (pending siblings do not block a move):\n%s", w.Code, w.Body.String())
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 1 {
		t.Errorf("approval rows = %d (err=%v), want 1", len(rows), err)
	}
}

// (CONDITION 3) Walk the repeat-approve sequence the guard exists for: a REAL
// first approve carrying a move, then — after the destination child has left
// pending — a SECOND approve carrying a DIFFERENT move map must 409. Only the
// FIRST approve is real; the running destination child is still seeded DIRECTLY
// (seedDecomposedChild in StateRunning), not reached through an actual dispatch,
// so this pins the second-approve-after-a-real-first-approved-move path and the
// ADR-036 no-second-row property, not the pending->running transition itself.
func TestCheckSliceMoveScopeFiles_RefusesRepeatApproveWithDifferentMoveAfterDispatch(t *testing.T) {
	p := decomposedPlanWithScopedSlices(
		[]string{"slice-a", "slice-b"},
		[]*plan.Scope{sliceScope("backend/a.go", "backend/a2.go"), sliceScope("backend/b.go")},
	)
	art := newFakeArtifactRepo()
	s, rr, _, app := newBudgetCheckServer(t, art)
	parent, stage := seedBudgetRun(t, rr, art, p)

	// First approve carrying a move: a.go -> slice b. Succeeds (no children yet).
	w1 := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	if w1.Code != http.StatusOK {
		t.Fatalf("first move approve status = %d, want 200:\n%s", w1.Code, w1.Body.String())
	}

	// The plan stage advances off the gate on approve; re-open it so a second
	// approve reaches the gate (the operator-hit repeat-approve path), and mint
	// the destination slice's fan-out child in a NON-pending state — the state a
	// real dispatch would drive it to.
	stage.State = run.StageStateAwaitingApproval
	rr.seedDecomposedChild(parent.ID, 1, run.StateRunning)

	// Second approve carrying a DIFFERENT move map (a2.go -> slice b). The
	// destination slice 1 now has a started child, so the guard 409s.
	w2 := submitApprovalAs(t, s, stage.ID, "op2",
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a2.go"]}}`)
	if w2.Code != http.StatusConflict {
		t.Fatalf("second move approve status = %d, want 409 (dest child started):\n%s", w2.Code, w2.Body.String())
	}
	var env errorEnvelope
	_ = json.Unmarshal(w2.Body.Bytes(), &env)
	if env.Error.Code != "plan_slice_move_after_dispatch" {
		t.Errorf("code = %q, want plan_slice_move_after_dispatch", env.Error.Code)
	}
	// The second (refused) approve records no new row beyond the first approve's.
	rows, err := app.ListForStage(context.Background(), stage.ID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("approval rows = %d, want 1 (the refused repeat approve inserts none)", len(rows))
	}
}

// DONE-MEANS: a title-keyed request and the equivalent index-keyed request record
// BYTE-IDENTICAL move_scope_files_to_slice audit payloads (index-keyed, sorted,
// deduped) — the prompt-hash replay-stability property.
func TestSliceMoveScopeFiles_CanonicalFormIsIndexKeyedSortedDeduped(t *testing.T) {
	newPlan := func() *plan.Plan {
		return decomposedPlanWithScopedSlices(
			[]string{"first slice", "second slice"},
			[]*plan.Scope{sliceScope("backend/a.go", "backend/a2.go", "backend/a3.go"), sliceScope("backend/b.go")},
		)
	}
	record := func(t *testing.T, body string) string {
		t.Helper()
		art := newFakeArtifactRepo()
		s, rr, au, _ := newBudgetCheckServer(t, art)
		_, stage := seedBudgetRun(t, rr, art, newPlan())
		w := submitApproval(t, s, stage.ID, body)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		payload := findApprovalSubmittedPayload(t, au.appended)
		raw, err := json.Marshal(payload["move_scope_files_to_slice"])
		if err != nil {
			t.Fatalf("marshal move_scope_files_to_slice: %v", err)
		}
		return string(raw)
	}
	// Title-keyed, paths in reverse order; and index-keyed, paths in order.
	byTitle := record(t, `{"decision":"approve","move_scope_files_to_slice":{"second slice":["backend/a2.go","backend/a.go","backend/a.go"]}}`)
	byIndex := record(t, `{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go","backend/a2.go"]}}`)
	if byTitle != byIndex {
		t.Errorf("canonical recording differs by keying:\n title = %s\n index = %s", byTitle, byIndex)
	}
	if want := `{"1":["backend/a.go","backend/a2.go"]}`; byIndex != want {
		t.Errorf("canonical move payload = %s, want %s (index-keyed, sorted, deduped)", byIndex, want)
	}
}

// DONE-MEANS: move_scope_files_resolved is recorded as an ordered
// [{path,from_slice,to_slice}] list, and BOTH move keys are ABSENT on a no-move
// approve. Drives writeApprovalAudit directly.
func TestWriteApprovalAudit_RecordsMoveResolved(t *testing.T) {
	rr := newOrchestratorRepo()
	au := newApprovalAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au})
	r := rr.seedRun()
	planStage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	app := &approval.Approval{
		StageID:         planStage.ID,
		ApproverSubject: "op",
		Decision:        approval.DecisionApprove,
		Surface:         approval.SurfaceAPI,
	}
	moveMap := map[string][]string{"1": {"backend/a.go"}}
	resolved := []movedPath{
		{Path: "backend/a.go", FromSlice: 0, ToSlice: 1},
		{Path: "backend/b.go", FromSlice: 2, ToSlice: 1},
	}
	s.writeApprovalAudit(context.Background(), planStage, app, "", "", nil, nil, nil, moveMap, resolved, nil, nil, false, nil, "", "", "", "", "", nil)

	payload := findApprovalSubmittedPayload(t, au.appended)
	rawMap, err := json.Marshal(payload["move_scope_files_to_slice"])
	if err != nil {
		t.Fatalf("marshal move map: %v", err)
	}
	if want := `{"1":["backend/a.go"]}`; string(rawMap) != want {
		t.Errorf("move_scope_files_to_slice = %s, want %s", rawMap, want)
	}
	var gotResolved []movedPath
	rawResolved, err := json.Marshal(payload["move_scope_files_resolved"])
	if err != nil {
		t.Fatalf("marshal resolved: %v", err)
	}
	if err := json.Unmarshal(rawResolved, &gotResolved); err != nil {
		t.Fatalf("unmarshal resolved into []movedPath: %v", err)
	}
	wantResolved := []movedPath{
		{Path: "backend/a.go", FromSlice: 0, ToSlice: 1},
		{Path: "backend/b.go", FromSlice: 2, ToSlice: 1},
	}
	if !reflect.DeepEqual(gotResolved, wantResolved) {
		t.Errorf("move_scope_files_resolved = %+v, want %+v (sorted by to_slice then path)", gotResolved, wantResolved)
	}

	// No-move approve: both keys ABSENT.
	au2 := newApprovalAuditFake()
	s2 := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au2})
	s2.writeApprovalAudit(context.Background(), planStage, app, "", "", nil, nil, nil, nil, nil, nil, nil, false, nil, "", "", "", "", "", nil)
	payload2 := findApprovalSubmittedPayload(t, au2.appended)
	if _, ok := payload2["move_scope_files_to_slice"]; ok {
		t.Errorf("move_scope_files_to_slice present on a no-move approve payload: %#v", payload2)
	}
	if _, ok := payload2["move_scope_files_resolved"]; ok {
		t.Errorf("move_scope_files_resolved present on a no-move approve payload: %#v", payload2)
	}
}

// (j) COUNTERFACTUAL for the plan-block-local discipline: a NON-plan-stage approve
// carrying move_scope_files_to_slice records NOTHING. Threading the move off req
// instead of the plan-block local would let this ungated map reach the payload,
// so the assertion goes RED. Reads the COMMITTED payload, not the status code
// (the field is ignored off the plan stage, not refused).
func TestSubmitApproval_NonPlanStageDoesNotRecordSliceMove(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypeImplement // a NON-plan stage on the same run

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"1":["backend/a.go"]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (ignored off the plan stage, not refused):\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if got, ok := payload["move_scope_files_to_slice"]; ok {
		t.Errorf("a NON-plan-stage approve recorded move_scope_files_to_slice = %#v; the gate runs on the plan stage alone, so an ungated map must never reach the payload", got)
	}
	if _, ok := payload["move_scope_files_resolved"]; ok {
		t.Errorf("a NON-plan-stage approve recorded move_scope_files_resolved; the gate runs on the plan stage alone")
	}
}

// Happy path: a valid move on a plan with no started children records the
// canonical map and the resolved list, and advances (200).
func TestSliceMoveScopeFiles_Success_RecordsMoveAndResolved(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	_, stage := seedBudgetRun(t, rr, art, twoScopedSlices())
	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"slice-b":["backend/a.go"]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 1 {
		t.Errorf("approval rows = %d (err=%v), want 1", len(rows), err)
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	rawMap, _ := json.Marshal(payload["move_scope_files_to_slice"])
	if want := `{"1":["backend/a.go"]}`; string(rawMap) != want {
		t.Errorf("move_scope_files_to_slice = %s, want %s", rawMap, want)
	}
	var gotResolved []movedPath
	rawResolved, _ := json.Marshal(payload["move_scope_files_resolved"])
	if err := json.Unmarshal(rawResolved, &gotResolved); err != nil {
		t.Fatalf("unmarshal resolved: %v", err)
	}
	wantResolved := []movedPath{{Path: "backend/a.go", FromSlice: 0, ToSlice: 1}}
	if !reflect.DeepEqual(gotResolved, wantResolved) {
		t.Errorf("move_scope_files_resolved = %+v, want %+v", gotResolved, wantResolved)
	}
}

// test_vacuity fix: submit a move whose DESTINATION keys AND the paths within one
// destination are given in NON-canonical order, and assert the RECORDED
// move_scope_files_resolved is ordered by (to_slice, path). The sibling
// TestWriteApprovalAudit_RecordsMoveResolved supplies an ALREADY-sorted resolved
// slice straight to writeApprovalAudit, so it never exercises the ordering at all;
// this drives the real submit + validation path from a scrambled input. NOTE: the
// canonical ordering is REDUNDANTLY defended — validateSliceMoveScopeFiles's
// trailing sort.Slice(resolved) AND the upstream resolveSliceKeys target-sort +
// canonicalizeSlicePaths within-destination path-sort each independently produce
// it — so deleting any ONE keeps this GREEN; it pins the OBSERVABLE end-to-end
// contract the audit consumer depends on (see PR Notes for the counterfactual).
func TestSliceMoveScopeFiles_ResolvedSortedByToSliceThenPath(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	p := decomposedPlanWithScopedSlices(
		[]string{"s0", "s1", "s2"},
		[]*plan.Scope{
			sliceScope("backend/s0keep.go", "backend/alpha.go"),
			sliceScope("backend/s1keep.go", "backend/zeta.go", "backend/mid.go"),
			sliceScope("backend/s2keep.go", "backend/s2extra.go"),
		},
	)
	_, stage := seedBudgetRun(t, rr, art, p)

	// Scrambled input: destination 2 listed before 0, and within destination 0
	// zeta before mid. Canonical output must be (to_slice, path)-ordered.
	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","move_scope_files_to_slice":{"2":["backend/alpha.go"],"0":["backend/zeta.go","backend/mid.go"]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	var gotResolved []movedPath
	rawResolved, _ := json.Marshal(payload["move_scope_files_resolved"])
	if err := json.Unmarshal(rawResolved, &gotResolved); err != nil {
		t.Fatalf("unmarshal resolved: %v", err)
	}
	wantResolved := []movedPath{
		{Path: "backend/mid.go", FromSlice: 1, ToSlice: 0},
		{Path: "backend/zeta.go", FromSlice: 1, ToSlice: 0},
		{Path: "backend/alpha.go", FromSlice: 0, ToSlice: 2},
	}
	if !reflect.DeepEqual(gotResolved, wantResolved) {
		t.Errorf("move_scope_files_resolved = %+v,\nwant %+v (ordered by (to_slice, path) despite scrambled input)", gotResolved, wantResolved)
	}
}

// --- E54.53 / #3041: the human-executor review gate at the HTTP surface ---
//
// Every case below drives the real handleSubmitApproval and asserts the
// SHIPPED status + error code + message, not an internal predicate.

// approvalErrorBody decodes the handler's error envelope so a test can assert
// on the code, message and details it actually ships.
func approvalErrorBody(t *testing.T, w *httptest.ResponseRecorder) (code, message string, details map[string]any) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (raw: %s)", err, w.Body.String())
	}
	return body.Error.Code, body.Error.Message, body.Error.Details
}

// runBoundIdentity mints a run-bound `mcp:run:<uuid>` agent identity. scopes
// is explicit so a test can mint one WITH write:approvals (proving the
// executor refusal is an independent control, not an accident of the runner's
// scope configuration) and one WITHOUT it (the realistic production shape).
func runBoundIdentity(runID uuid.UUID, scopes ...string) Identity {
	return Identity{
		Subject: "mcp:run:" + runID.String(),
		TokenID: "tok-run-bound",
		Scopes:  scopes,
	}
}

// assertReviewGateUntouched pins the COMMITTED STATE after a refusal: the
// stage is still parked at awaiting_approval and no approval row was
// inserted. A control that fires and then rolls back would return a
// byte-identical error, so error identity alone cannot discriminate.
func assertReviewGateUntouched(t *testing.T, ar *fakeApprovalRepo, rr *approvalRunRepo, stageID uuid.UUID) {
	t.Helper()
	cur, err := rr.GetStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if cur.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %s, want awaiting_approval (a refusal must not advance the gate)", cur.State)
	}
	rows, err := ar.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("approval rows = %d, want 0 (a pre-Submit refusal records nothing)", len(rows))
	}
}

// The gate this whole change exists for: an operator approving
// backlog_grooming's human-executor `confirm` stage now succeeds, where it
// used to draw an unconditional 409.
func TestSubmitApproval_HumanReviewGate_OperatorApprove_Succeeds(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	st := seedReviewStage(rr, "backlog_grooming", groomingReviewSpec, run.ExecutorHuman, true)

	const attestation = "checked the forge: all 8 label mutations landed on the tracker"
	w := submitApproval(t, s, st.ID, `{"decision":"approve","comment":"`+attestation+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	cur, err := rr.GetStage(context.Background(), st.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if cur.State != run.StageStateSucceeded {
		t.Errorf("stage state = %s, want succeeded", cur.State)
	}
	if got := countAppendedCategory(au, "approval_submitted"); got != 1 {
		t.Fatalf("approval_submitted entries = %d, want 1", got)
	}
	rows, err := ar.ListForStage(context.Background(), st.ID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("approval rows = %d, want 1", len(rows))
	}
	if rows[0].Comment == nil || *rows[0].Comment != attestation {
		t.Errorf("recorded comment = %v, want the attestation %q", rows[0].Comment, attestation)
	}
}

// The ADR-018 regression pin: a PR-merge-managed review stage keeps today's
// 409, byte-identical code and message. This is the single outcome the change
// must never produce a 200 for.
func TestSubmitApproval_PullRequestManagedReviewGate_StillRefused(t *testing.T) {
	cases := []struct {
		name       string
		workflowID string
		specYAML   string
	}{
		{"artifact: pull_request", "feature_change", featureChangeReviewSpec},
		{"source: pull_request", "routine_change", routineChangeReviewSpec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ar, rr, _ := newApprovalServer(t)
			// No pull_request_url is stamped on the run row: leg 3 keys on the
			// SPEC's declared input, not on mutable run state.
			st := seedReviewStage(rr, tc.workflowID, tc.specYAML, run.ExecutorHuman, true)

			w := submitApproval(t, s, st.ID, `{"decision":"approve","comment":"looks good"}`)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			code, _, details := approvalErrorBody(t, w)
			if code != "review_stage_managed_by_github" {
				t.Errorf("code = %q, want review_stage_managed_by_github", code)
			}
			if got := details["admission_reason"]; got != "pull_request_managed" {
				t.Errorf("details.admission_reason = %v, want pull_request_managed", got)
			}
			assertReviewGateUntouched(t, ar, rr, st.ID)
		})
	}
}

// A run-bound agent token is refused with the NAMED executor refusal whether
// or not it carries write:approvals. The scope-less variant is the realistic
// production shape (a real fhm_ token does not carry write:approvals), which
// is why the refusal is placed AHEAD of requireWriteScope.
func TestSubmitApproval_HumanReviewGate_RunBoundToken_SelfDecision(t *testing.T) {
	cases := []struct {
		name   string
		scopes []string
	}{
		{"without write:approvals (the realistic token)", []string{"write:scope-amendments", "write:stages"}},
		{"with write:approvals (minted deliberately)", []string{"write:approvals", "write:stages"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ar, rr, _ := newApprovalServer(t)
			st := seedReviewStage(rr, "backlog_grooming", groomingReviewSpec, run.ExecutorHuman, true)
			id := runBoundIdentity(st.RunID, tc.scopes...)

			w := submitApprovalWithIdentity(t, s, st.ID, &id,
				`{"decision":"approve","comment":"checked the forge"}`)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
			}
			code, message, _ := approvalErrorBody(t, w)
			if code != "self_decision" {
				t.Fatalf("code = %q, want self_decision", code)
			}
			if !strings.Contains(message, "executor: human") || !strings.Contains(message, "not: [agent]") {
				t.Errorf("message does not name the executor constraint: %q", message)
			}
			assertReviewGateUntouched(t, ar, rr, st.ID)
		})
	}
}

// A DELEGATED operator-agent token is refused too: an MCP tool runs under
// exactly this identity, so the gate's `not: [agent]` makes the grooming
// confirm gate human-only by design.
func TestSubmitApproval_HumanReviewGate_OperatorAgentToken_Forbidden(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	st := seedReviewStage(rr, "backlog_grooming", groomingReviewSpec, run.ExecutorHuman, true)
	id := operatorAgentIdentity()

	w := submitApprovalWithIdentity(t, s, st.ID, &id,
		`{"decision":"approve","comment":"checked the forge"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	code, message, _ := approvalErrorBody(t, w)
	if code != "operator_agent_forbidden" {
		t.Fatalf("code = %q, want operator_agent_forbidden", code)
	}
	if !strings.Contains(message, "executor: human") || !strings.Contains(message, "not: [agent]") {
		t.Errorf("message does not name the executor constraint: %q", message)
	}
	assertReviewGateUntouched(t, ar, rr, st.ID)
}

// Neither agent refusal leaks onto a PR-merge-managed review stage: that gate
// is not admitted, so the ordinary ADR-018 409 still wins — and it must do so
// for BOTH agent identities. Pinning only the run-bound one would let a future
// reordering start answering 403 for the delegated operator-agent and 409 for
// the run-bound token on the SAME gate with nothing noticing.
func TestSubmitApproval_AgentToken_PullRequestManagedGate_Still409(t *testing.T) {
	cases := []struct {
		name string
		mint func(runID uuid.UUID) Identity
	}{
		{"run-bound token", func(runID uuid.UUID) Identity { return runBoundIdentity(runID, "write:approvals") }},
		{"delegated operator-agent token", func(uuid.UUID) Identity { return operatorAgentIdentity() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ar, rr, _ := newApprovalServer(t)
			st := seedReviewStage(rr, "feature_change", featureChangeReviewSpec, run.ExecutorHuman, true)
			id := tc.mint(st.RunID)

			w := submitApprovalWithIdentity(t, s, st.ID, &id, `{"decision":"approve","comment":"x"}`)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			code, _, details := approvalErrorBody(t, w)
			if code != "review_stage_managed_by_github" {
				t.Errorf("code = %q, want review_stage_managed_by_github (the guard must defer to admission, not answer 403)", code)
			}
			if got := details["admission_reason"]; got != "pull_request_managed" {
				t.Errorf("details.admission_reason = %v, want pull_request_managed", got)
			}
			assertReviewGateUntouched(t, ar, rr, st.ID)
		})
	}
}

// submitApprovalRawStageIDWithIdentity is submitApprovalWithIdentity for a
// stage_id that is NOT a UUID, so a test can drive the handler's own parse
// rung. It cannot reuse the typed helper, whose parameter is a uuid.UUID.
func submitApprovalRawStageIDWithIdentity(t *testing.T, s *Server, rawStageID string, id Identity, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		"/v0/stages/"+rawStageID+"/approvals", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("stage_id", rawStageID)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleSubmitApproval(w, req)
	return w
}

// The pre-scope guard must not SWALLOW the malformed-path ladder. On a
// non-UUID {stage_id} lookupStageForPath returns nil, so the guard falls
// through and the handler's own uuid.Parse writes the ordinary 400 — for
// either agent identity. Both tokens carry write:approvals so the assertion
// lands on the parse rung rather than on the scope check the guard sits ahead
// of.
func TestSubmitApproval_AgentToken_MalformedStageID_FallsThroughToLadder(t *testing.T) {
	cases := []struct {
		name string
		id   Identity
	}{
		{"run-bound token", runBoundIdentity(uuid.New(), "write:approvals")},
		{"delegated operator-agent token", operatorAgentIdentity()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _ := newApprovalServer(t)

			w := submitApprovalRawStageIDWithIdentity(t, s, "not-a-uuid", tc.id,
				`{"decision":"approve","comment":"x"}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
			}
			code, _, details := approvalErrorBody(t, w)
			if code != "validation_failed" {
				t.Errorf("code = %q, want validation_failed (the guard must not shadow the malformed-path ladder)", code)
			}
			if got := details["field"]; got != "stage_id" {
				t.Errorf("details.field = %v, want stage_id", got)
			}
		})
	}
}

// The attestation IS what this gate records, so an approve must carry one.
// The paired REJECT case proves the guard is decision-scoped rather than a
// blanket comment requirement.
func TestSubmitApproval_HumanReviewGate_AttestationRequired(t *testing.T) {
	for _, body := range []string{
		`{"decision":"approve"}`,
		`{"decision":"approve","comment":"   "}`,
	} {
		t.Run(body, func(t *testing.T) {
			s, ar, rr, _ := newApprovalServer(t)
			st := seedReviewStage(rr, "backlog_grooming", groomingReviewSpec, run.ExecutorHuman, true)

			w := submitApproval(t, s, st.ID, body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
			}
			code, _, _ := approvalErrorBody(t, w)
			if code != "attestation_required" {
				t.Fatalf("code = %q, want attestation_required", code)
			}
			assertReviewGateUntouched(t, ar, rr, st.ID)
		})
	}
}

func TestSubmitApproval_HumanReviewGate_RejectNeedsNoAttestation(t *testing.T) {
	s, _, rr, _ := newApprovalServer(t)
	st := seedReviewStage(rr, "backlog_grooming", groomingReviewSpec, run.ExecutorHuman, true)

	w := submitApproval(t, s, st.ID, `{"decision":"reject"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	cur, err := rr.GetStage(context.Background(), st.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if cur.State != run.StageStateFailed {
		t.Errorf("stage state = %s, want failed", cur.State)
	}
	if cur.FailureCategory == nil || *cur.FailureCategory != run.FailureD {
		t.Errorf("failure category = %v, want D", cur.FailureCategory)
	}
}

// Every remaining fail-closed resolve arm keeps the 409 and names itself under
// details.admission_reason.
func TestSubmitApproval_ReviewGateAdmission_FailClosedReasons(t *testing.T) {
	cases := []struct {
		name       string
		workflowID string
		specYAML   string
		executor   run.ExecutorKind
		seedRun    bool
		wantReason string
	}{
		{"agent-executor row", "backlog_grooming", groomingReviewSpec, run.ExecutorAgent, true, "not_human_executor_row"},
		{"unreadable run row", "backlog_grooming", groomingReviewSpec, run.ExecutorHuman, false, "run_unavailable"},
		{"empty cached spec", "backlog_grooming", "", run.ExecutorHuman, true, "no_workflow_spec"},
		{"unparseable cached spec", "backlog_grooming", "version: \"1.0\"\nworkflows: [nope", run.ExecutorHuman, true, "workflow_spec_unparseable"},
		{"workflow absent from spec", "not_declared", groomingReviewSpec, run.ExecutorHuman, true, "workflow_missing"},
		{"no review spec stage", "backlog_grooming", noReviewSpec, run.ExecutorHuman, true, "no_review_spec_stage"},
		{"two review spec stages", "backlog_grooming", twoReviewSpec, run.ExecutorHuman, true, "multiple_review_spec_stages"},
		{"spec stage is agent-executor", "backlog_grooming", agentReviewSpec, run.ExecutorHuman, true, "spec_stage_not_human_executor"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ar, rr, _ := newApprovalServer(t)
			st := seedReviewStage(rr, tc.workflowID, tc.specYAML, tc.executor, tc.seedRun)

			w := submitApproval(t, s, st.ID, `{"decision":"approve","comment":"checked the forge"}`)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
			}
			code, _, details := approvalErrorBody(t, w)
			if code != "review_stage_managed_by_github" {
				t.Errorf("code = %q, want review_stage_managed_by_github", code)
			}
			if got := details["admission_reason"]; got != tc.wantReason {
				t.Errorf("details.admission_reason = %v, want %s", got, tc.wantReason)
			}
			assertReviewGateUntouched(t, ar, rr, st.ID)
		})
	}
}

// --- #2862: the gate reads max(predicted, raw) ---------------------------

// specBudgetImplement60 declares a 60-minute IMPLEMENT budget for workflow "w"
// (the id orchestratorRepo.seedRun uses) and a deliberately different 10-minute
// plan budget, so every #2862 case below also re-proves the #994 stage-type
// fix: the gate must resolve the implement stage's 60m, not the plan stage
// under approval. With no runtime_observed history seeded, resolvePlanGateBudget
// leaves the budget at that 60m spec floor.
var specBudgetImplement60 = []byte(`version: "0.3"
workflows:
  w:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
          timeout: "10m"
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
          timeout: "60m"
        produces:
          - artifact: pull_request
`)

// seedCalibrationBudgetRun seeds a run whose implement budget resolves to the
// 60m spec floor and whose plan stage carries the given plan artifact.
func seedCalibrationBudgetRun(t *testing.T, rr *orchestratorRepo, art *fakeArtifactRepo, p *plan.Plan) (*run.Run, *run.Stage) {
	t.Helper()
	r, stage := seedBudgetRun(t, rr, art, p)
	r.WorkflowSpec = specBudgetImplement60
	return r, stage
}

// crossingEntries returns every plan_budget_calibration_crossing entry the
// approval appended. Read back from the audit fake AFTER the call returns
// rather than inferred from the response, because the entry is COMMITTED STATE
// and the 422's body is byte-identical whether or not the emit fired.
func crossingEntries(au *approvalAuditFake) []audit.ChainAppendParams {
	var out []audit.ChainAppendParams
	for _, e := range au.appended {
		if e.Category == "plan_budget_calibration_crossing" {
			out = append(out, e)
		}
	}
	return out
}

// budgetCrossingPayload mirrors the plan_budget_calibration_crossing payload.
// ImpliedFactor / FleetRatio are pointers so an OMITTED key is distinguishable
// from a present zero.
type budgetCrossingPayload struct {
	StageID              string   `json:"stage_id"`
	RawPredictedMinutes  int      `json:"raw_predicted_minutes"`
	PredictedMinutes     int      `json:"predicted_minutes"`
	GatePredictedMinutes int      `json:"gate_predicted_minutes"`
	BudgetMinutes        int      `json:"budget_minutes"`
	BudgetSource         string   `json:"budget_source"`
	SpecBudgetMinutes    int      `json:"spec_budget_minutes"`
	GateOutcome          string   `json:"gate_outcome"`
	ImpliedFactor        *float64 `json:"implied_factor"`
	FleetRatio           *float64 `json:"fleet_calibration_ratio"`
}

func decodeCrossing(t *testing.T, e audit.ChainAppendParams) budgetCrossingPayload {
	t.Helper()
	var p budgetCrossingPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatalf("decode plan_budget_calibration_crossing payload: %v", err)
	}
	return p
}

// M1 — THE #2862 DEFECT. A raw estimate of 90 minutes calibrated down to 50
// against a 60-minute implement budget. Before this change the gate read the
// calibrated 50, saw 50 <= 60, and let a plan whose real estimate was 90
// through with no decomposition and nothing in the record — the required
// decomposition dissolved silently. The gate now reads max(50, 90) = 90 and
// refuses. The bad state is seeded BY CONSTRUCTION (the artifact literally
// carries both numbers; no control runs in this test's setup), so reverting the
// comparison to PredictedRuntimeMinutes reddens the STATUS assertion.
func TestSubmitApproval_BudgetCheck_RawExceedsBudget_Refused(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    50, // calibrated: under the 60m budget
		RawPredictedRuntimeMinutes: 90, // raw: over it
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 — the gate read the CALIBRATED 50 instead of max(50, 90):\n%s",
			w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"plan_violates_budget"`) {
		t.Errorf("body missing plan_violates_budget: %s", w.Body.String())
	}
	// The 422 details say which number the gate read.
	for _, want := range []string{`"raw_predicted_minutes":90`, `"gate_predicted_minutes":90`, `"predicted_minutes":50`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("422 body missing %s:\n%s", want, w.Body.String())
		}
	}
	// PRE-Submit refusal: no approval row, stage did not advance.
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows after 422 = %d (err=%v), want 0", len(rows), err)
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage.State = %q, want awaiting_approval", stage.State)
	}
	// Committed state: the violation entry AND the crossing entry, the latter
	// recording that calibration is what moved the estimate across.
	var violation *audit.ChainAppendParams
	for i, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			violation = &au.appended[i]
		}
	}
	if violation == nil {
		t.Fatalf("expected plan_violates_budget audit entry, got %+v", au.appended)
	}
	var vp struct {
		PredictedMinutes     int `json:"predicted_minutes"`
		RawPredictedMinutes  int `json:"raw_predicted_minutes"`
		GatePredictedMinutes int `json:"gate_predicted_minutes"`
	}
	if err := json.Unmarshal(violation.Payload, &vp); err != nil {
		t.Fatalf("decode plan_violates_budget payload: %v", err)
	}
	if vp.RawPredictedMinutes != 90 || vp.GatePredictedMinutes != 90 || vp.PredictedMinutes != 50 {
		t.Errorf("plan_violates_budget payload = raw %d / gate %d / predicted %d, want 90 / 90 / 50",
			vp.RawPredictedMinutes, vp.GatePredictedMinutes, vp.PredictedMinutes)
	}
	cx := crossingEntries(au)
	if len(cx) != 1 {
		t.Fatalf("plan_budget_calibration_crossing entries = %d, want 1; got %+v", len(cx), au.appended)
	}
	if got := decodeCrossing(t, cx[0]).GateOutcome; got != "refused" {
		t.Errorf("gate_outcome = %q, want refused", got)
	}
}

// M2 — the same crossing, but the plan carries decomposition.sub_plans: the
// approval PROCEEDS (decomposition is what the gate wanted) and the crossing is
// still recorded, with gate_outcome naming the branch that let it through.
func TestSubmitApproval_BudgetCheck_RawExceedsBudgetWithDecomp_ProceedsAndRecordsCrossing(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    50,
		RawPredictedRuntimeMinutes: 90,
		Decomposition: &plan.Decomposition{
			Rationale: "raw estimate is over the implement budget",
			SubPlans:  []plan.SubPlanSummary{{Title: "part1", PredictedRuntimeMinutes: 45}},
		},
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (decomposition satisfies the gate):\n%s", w.Code, w.Body.String())
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			t.Errorf("unexpected plan_violates_budget when decomposition is present")
		}
	}
	cx := crossingEntries(au)
	if len(cx) != 1 {
		t.Fatalf("plan_budget_calibration_crossing entries = %d, want 1 (the crossing must be recorded even on the branch that PROCEEDS)", len(cx))
	}
	if got := decodeCrossing(t, cx[0]).GateOutcome; got != "decomposition_satisfied" {
		t.Errorf("gate_outcome = %q, want decomposition_satisfied", got)
	}
}

// M3 — the same crossing with --override-budget: the approval proceeds, BOTH
// the pre-existing plan_budget_override_acknowledged entry (now carrying the
// two new keys) and the crossing entry are present.
func TestSubmitApproval_BudgetCheck_RawExceedsBudgetWithOverride_ProceedsAndRecordsBoth(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    50,
		RawPredictedRuntimeMinutes: 90,
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"accepted deliberately --override-budget"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (--override-budget):\n%s", w.Code, w.Body.String())
	}
	var override *audit.ChainAppendParams
	for i, e := range au.appended {
		if e.Category == "plan_budget_override_acknowledged" {
			override = &au.appended[i]
		}
		if e.Category == "plan_violates_budget" {
			t.Errorf("unexpected plan_violates_budget when --override-budget present")
		}
	}
	if override == nil {
		t.Fatalf("expected plan_budget_override_acknowledged audit entry, got %+v", au.appended)
	}
	var op struct {
		RawPredictedMinutes  int `json:"raw_predicted_minutes"`
		GatePredictedMinutes int `json:"gate_predicted_minutes"`
	}
	if err := json.Unmarshal(override.Payload, &op); err != nil {
		t.Fatalf("decode plan_budget_override_acknowledged payload: %v", err)
	}
	if op.RawPredictedMinutes != 90 || op.GatePredictedMinutes != 90 {
		t.Errorf("override payload = raw %d / gate %d, want 90 / 90 — the operator must see which number was overridden",
			op.RawPredictedMinutes, op.GatePredictedMinutes)
	}
	cx := crossingEntries(au)
	if len(cx) != 1 {
		t.Fatalf("plan_budget_calibration_crossing entries = %d, want 1", len(cx))
	}
	if got := decodeCrossing(t, cx[0]).GateOutcome; got != "override_acknowledged" {
		t.Errorf("gate_outcome = %q, want override_acknowledged", got)
	}
}

// M4 — the structure-ADDING direction is preserved. A fleet factor ABOVE 1.0
// pushed a raw 40 up to a calibrated 70 against the 60m budget: the gate reads
// max(70, 40) = 70 and still refuses. This is what makes the change "apply
// calibration only where it adds structure" rather than "ignore calibration".
func TestSubmitApproval_BudgetCheck_CalibrationPushesOverBudget_StillRefused(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    70, // calibrated UP, over the 60m budget
		RawPredictedRuntimeMinutes: 40, // raw: under it
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 — a factor above 1.0 must still push a plan over:\n%s",
			w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"gate_predicted_minutes":70`) {
		t.Errorf("422 body missing gate_predicted_minutes 70:\n%s", w.Body.String())
	}
	// It is still a crossing (the two values straddle 60), recorded as refused.
	cx := crossingEntries(au)
	if len(cx) != 1 {
		t.Fatalf("plan_budget_calibration_crossing entries = %d, want 1", len(cx))
	}
	got := decodeCrossing(t, cx[0])
	if got.GateOutcome != "refused" {
		t.Errorf("gate_outcome = %q, want refused", got.GateOutcome)
	}
	if got.GatePredictedMinutes != 70 {
		t.Errorf("gate_predicted_minutes = %d, want 70", got.GatePredictedMinutes)
	}
}

// M5 — a LEGACY plan that reports no raw estimate is gated byte-for-byte as it
// is today: the calibrated value alone decides, and NO crossing entry is
// written (there is no second number to straddle with). Both sides of the
// threshold are asserted so the case covers the whole legacy behavior, not just
// the refusal.
func TestSubmitApproval_BudgetCheck_RawAbsent_LegacyBehaviorNoCrossing(t *testing.T) {
	cases := []struct {
		name      string
		predicted int
		wantCode  int
	}{
		{"over budget refuses", 70, http.StatusUnprocessableEntity},
		{"within budget proceeds", 50, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, au, _ := newBudgetCheckServer(t, art)

			p := &plan.Plan{
				PlanVersion:             "standard_v1",
				PredictedRuntimeMinutes: tc.predicted,
				// RawPredictedRuntimeMinutes deliberately absent (zero).
			}
			_, stage := seedCalibrationBudgetRun(t, rr, art, p)

			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (legacy plan, predicted %d vs 60m budget):\n%s",
					w.Code, tc.wantCode, tc.predicted, w.Body.String())
			}
			if cx := crossingEntries(au); len(cx) != 0 {
				t.Errorf("plan_budget_calibration_crossing entries = %d, want 0 — a plan with no raw estimate cannot cross", len(cx))
			}
		})
	}
}

// M6 — both estimates under the budget: the approval proceeds and nothing
// crossed, so no crossing entry. This is the case that proves the entry keys on
// a STRADDLE and not merely on the raw estimate being present.
func TestSubmitApproval_BudgetCheck_BothUnderBudget_NoCrossing(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    40,
		RawPredictedRuntimeMinutes: 50,
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (max(40, 50) = 50 <= 60):\n%s", w.Code, w.Body.String())
	}
	if cx := crossingEntries(au); len(cx) != 0 {
		t.Errorf("plan_budget_calibration_crossing entries = %d, want 0 — neither value crossed 60", len(cx))
	}
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" || e.Category == "plan_budget_override_acknowledged" {
			t.Errorf("unexpected budget audit entry within budget: %s", e.Category)
		}
	}
}

// M7 — both estimates OVER the budget: the gate refuses (as it would have
// before this change) and NO crossing entry is written, because calibration did
// not move the estimate across the threshold — it was over on both sides.
func TestSubmitApproval_BudgetCheck_BothOverBudget_RefusedNoCrossing(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    80,
		RawPredictedRuntimeMinutes: 90,
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if cx := crossingEntries(au); len(cx) != 0 {
		t.Errorf("plan_budget_calibration_crossing entries = %d, want 0 — both values are over 60, nothing crossed", len(cx))
	}
}

// M10 — the crossing payload makes the decision RECONSTRUCTABLE. Every field an
// operator needs to re-derive why calibration mattered is asserted by name and
// value: both estimates, the number the gate read, the factor the planner
// implied, the resolved budget and its provenance, and the outcome. The fleet
// ratio is asserted ABSENT here (this run has no runtime_observed history, so
// resolveCalibrationHint returns a nil hint) — the best-effort omission, not a
// zero.
func TestSubmitApproval_BudgetCheck_CrossingPayloadIsReconstructable(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    50,
		RawPredictedRuntimeMinutes: 90,
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	cx := crossingEntries(au)
	if len(cx) != 1 {
		t.Fatalf("plan_budget_calibration_crossing entries = %d, want 1", len(cx))
	}
	if cx[0].StageID == nil || *cx[0].StageID != stage.ID {
		t.Errorf("crossing entry stage_id column = %v, want %s", cx[0].StageID, stage.ID)
	}
	if cx[0].ActorKind == nil || string(*cx[0].ActorKind) != "system" {
		t.Errorf("crossing actor_kind = %v, want system", cx[0].ActorKind)
	}
	got := decodeCrossing(t, cx[0])
	if got.StageID != stage.ID.String() {
		t.Errorf("payload stage_id = %q, want %s", got.StageID, stage.ID)
	}
	if got.RawPredictedMinutes != 90 {
		t.Errorf("raw_predicted_minutes = %d, want 90", got.RawPredictedMinutes)
	}
	if got.PredictedMinutes != 50 {
		t.Errorf("predicted_minutes = %d, want 50", got.PredictedMinutes)
	}
	if got.GatePredictedMinutes != 90 {
		t.Errorf("gate_predicted_minutes = %d, want 90", got.GatePredictedMinutes)
	}
	if got.BudgetMinutes != 60 {
		t.Errorf("budget_minutes = %d, want 60", got.BudgetMinutes)
	}
	if got.SpecBudgetMinutes != 60 {
		t.Errorf("spec_budget_minutes = %d, want 60", got.SpecBudgetMinutes)
	}
	if got.BudgetSource == "" {
		t.Error("budget_source is empty; the resolved budget's provenance must be recorded")
	}
	if got.GateOutcome != "refused" {
		t.Errorf("gate_outcome = %q, want refused", got.GateOutcome)
	}
	if got.ImpliedFactor == nil {
		t.Fatal("implied_factor absent; the operator cannot re-derive the factor the planner applied")
	}
	if wantFactor := 50.0 / 90.0; *got.ImpliedFactor < wantFactor-1e-9 || *got.ImpliedFactor > wantFactor+1e-9 {
		t.Errorf("implied_factor = %v, want %v (predicted/raw)", *got.ImpliedFactor, wantFactor)
	}
	if got.FleetRatio != nil {
		t.Errorf("fleet_calibration_ratio = %v, want ABSENT — no runtime_observed history, so the hint is nil and the key is omitted", *got.FleetRatio)
	}
	// gate_outcome can never be within_budget: a crossing requires one estimate
	// over the budget and the gate takes the maximum. Pinned so a future refactor
	// that made the emit unconditional would fail here rather than write an
	// unreachable outcome into the trail.
	if got.GateOutcome == "within_budget" {
		t.Error("gate_outcome = within_budget on a crossing entry; unreachable by construction")
	}
}

// The crossing emit is BEST-EFFORT on the fleet-ratio leg and on the append
// itself: a calibration-hint resolution failure must not block the approval or
// suppress the entry. Seeding an audit fake whose ListAll fails drives
// resolveCalibrationHint's error path; the entry must still be written (minus
// the ratio key) and the gate must still refuse.
func TestSubmitApproval_BudgetCheck_CrossingFleetRatioResolveFails_StillRecorded(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)
	au.listAllErr = errors.New("audit store unavailable")

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    50,
		RawPredictedRuntimeMinutes: 90,
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 — a hint-resolution failure must not change the gate verdict:\n%s",
			w.Code, w.Body.String())
	}
	cx := crossingEntries(au)
	if len(cx) != 1 {
		t.Fatalf("plan_budget_calibration_crossing entries = %d, want 1 (best-effort ratio must not suppress the entry)", len(cx))
	}
	got := decodeCrossing(t, cx[0])
	if got.FleetRatio != nil {
		t.Errorf("fleet_calibration_ratio = %v, want ABSENT on a resolution error", *got.FleetRatio)
	}
	if got.GateOutcome != "refused" {
		t.Errorf("gate_outcome = %q, want refused", got.GateOutcome)
	}
}

// The crossing payload carries the FLEET calibration ratio when the workflow
// has enough runtime_observed history for resolveCalibrationHint to return a
// hint — the branch M10's nil-hint case leaves unexercised. Five 6-minute
// implement samples against the fixture's 10-minute predictions give a ratio of
// 0.6; the p95 term (6 × 1.5 = 9m) stays below the 60m spec floor, so the
// resolved budget is unchanged and the gate verdict is the same as M1's.
func TestSubmitApproval_BudgetCheck_CrossingCarriesFleetRatio(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, _ := newBudgetCheckServer(t, art)

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    50,
		RawPredictedRuntimeMinutes: 90,
	}
	r, stage := seedCalibrationBudgetRun(t, rr, art, p)
	for i := 0; i < calibrationHintMinSamples; i++ {
		au.seedAll(runtimeObservedImplementEntry(r.ID, 6))
	}

	if w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	cx := crossingEntries(au)
	if len(cx) != 1 {
		t.Fatalf("plan_budget_calibration_crossing entries = %d, want 1", len(cx))
	}
	got := decodeCrossing(t, cx[0])
	if got.FleetRatio == nil {
		t.Fatal("fleet_calibration_ratio absent; a resolvable hint must reach the payload")
	}
	if *got.FleetRatio < 0.6-1e-9 || *got.FleetRatio > 0.6+1e-9 {
		t.Errorf("fleet_calibration_ratio = %v, want 0.6 (6 actual / 10 predicted)", *got.FleetRatio)
	}
	if got.BudgetMinutes != 60 {
		t.Errorf("budget_minutes = %d, want 60 (p95 6 × 1.5 = 9m stays below the spec floor)", got.BudgetMinutes)
	}
}

// The crossing emit is BEST-EFFORT on the APPEND itself: an audit-store failure
// writing the crossing entry must log and leave the gate verdict untouched,
// exactly as the sibling plan_violates_budget / plan_budget_override_acknowledged
// appends do. The injected failure is scoped to the crossing category so the
// violation entry still lands and the assertion distinguishes "the crossing
// append failed" from "the whole audit repo is down".
func TestSubmitApproval_BudgetCheck_CrossingAppendFails_GateUnaffected(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	au.appendErrCategory = "plan_budget_calibration_crossing"

	p := &plan.Plan{
		PlanVersion:                "standard_v1",
		PredictedRuntimeMinutes:    50,
		RawPredictedRuntimeMinutes: 90,
	}
	_, stage := seedCalibrationBudgetRun(t, rr, art, p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 — a failed crossing append must not change the verdict:\n%s",
			w.Code, w.Body.String())
	}
	if cx := crossingEntries(au); len(cx) != 0 {
		t.Fatalf("crossing entries = %d, want 0 (the append was injected to fail)", len(cx))
	}
	var foundViolation bool
	for _, e := range au.appended {
		if e.Category == "plan_violates_budget" {
			foundViolation = true
		}
	}
	if !foundViolation {
		t.Errorf("plan_violates_budget entry missing; the crossing failure must not suppress the sibling append")
	}
	if rows, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(rows) != 0 {
		t.Errorf("approval rows = %d (err=%v), want 0", len(rows), err)
	}
}

// TestRetiredScenarioEntriesFor (E72.4 / #3328): the approval audit row's
// retired_scenarios record is built ONLY from retire_scenario amendments —
// criterion retire/restate entries never produce one — and each entry carries
// the reason, the run id, pr 0 (filled later from the ledger) and an RFC3339
// retired_at. nil when the approve retired no scenario, so the payload key is
// omitted and the row is byte-identical to today.
func TestRetiredScenarioEntriesFor(t *testing.T) {
	runID := uuid.New()
	now := time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC)
	got := retiredScenarioEntriesFor(runID, []acceptanceCriteriaAmendment{
		{ID: "crit-1", Action: acceptanceAmendActionRetire, Reason: "not this"},
		{ID: "crit-2", Action: acceptanceAmendActionRestate, Reason: "nor this", Statement: "s"},
		{ID: "scenario:issue-101/crit-b", Action: acceptanceAmendActionRetireScenario, Reason: "behaviour replaced"},
	}, now)
	want := []retiredScenarioEntry{{ID: "scenario:issue-101/crit-b", Reason: "behaviour replaced", RunID: runID.String(), PR: 0, RetiredAt: "2026-09-12T10:00:00Z"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("retiredScenarioEntriesFor = %+v, want %+v", got, want)
	}
	if got := retiredScenarioEntriesFor(runID, []acceptanceCriteriaAmendment{{ID: "crit-1", Action: acceptanceAmendActionRetire, Reason: "r"}}, now); got != nil {
		t.Errorf("criterion-only amendments must yield nil, got %+v", got)
	}
}

// --- reject_class: the structured plan-rejection class (E75.1 / #3729) -----

// rejectClassBody builds a submit body carrying a decision and a reject_class.
// The class is passed through BY CONSTRUCTION (never derived from
// rejectClasses), so an unknown-value fixture cannot become self-satisfying if
// the shipped set changes.
func rejectClassBody(t *testing.T, decision, class string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"decision":     decision,
		"reject_class": class,
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(body)
}

// TestSubmitApproval_RejectClass_UnknownValueRefused is failure mode (1): an
// unknown reject_class on a reject is refused 400 validation_failed, the
// message names EVERY allowed value, the details carry field/got/allowed, and
// — because the control's effect is COMMITTED STATE — no approval row, no
// transition and no approval_submitted entry exist.
//
// The value "not-a-real-class" is chosen BY CONSTRUCTION to sit outside the
// shipped set. The stage is seeded genuinely awaiting approval rather than
// left absent: an absent stage would 404 either way and the arm would prove
// nothing (the masking-guard trap). Deleting validateRejectClass's
// unknown-value branch (returning ok=true) reddens this on the 400 assertion
// AND on the zero-rows / zero-audit assertions.
func TestSubmitApproval_RejectClass_UnknownValueRefused(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, rejectClassBody(t, "reject", "not-a-real-class"))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"validation_failed"`) {
		t.Errorf("body missing validation_failed: %s", body)
	}
	if !strings.Contains(body, `"field":"reject_class"`) {
		t.Errorf("details missing field=reject_class: %s", body)
	}
	if !strings.Contains(body, `"got":"not-a-real-class"`) {
		t.Errorf("details missing the offending value under got: %s", body)
	}
	// The refusal must NAME every allowed value — both in the operator-facing
	// message and in the structured details — so the operator can correct it
	// without reading the source.
	for _, allowed := range rejectClasses {
		if !strings.Contains(body, allowed) {
			t.Errorf("refusal must name every allowed value; %q missing from:\n%s", allowed, body)
		}
	}
	if !strings.Contains(body, `"allowed":[`) {
		t.Errorf("details missing the structured allowed list: %s", body)
	}
	// COMMITTED STATE: nothing was recorded.
	if len(ar.all) != 0 {
		t.Errorf("approval rows = %d, want 0 (a refused reject_class must insert no row)", len(ar.all))
	}
	if len(rr.transitions) != 0 {
		t.Errorf("transitions = %d, want 0", len(rr.transitions))
	}
	if len(au.appended) != 0 {
		t.Errorf("audit entries = %d, want 0 (a refused submit emits no approval_submitted)", len(au.appended))
	}
}

// TestSubmitApproval_RejectClass_DecomposeRequiredRefused pins operator binding
// condition 2 as SHIPPED BEHAVIOUR: `decompose_required` is NOT a member of the
// closed set, so it is refused exactly like any other unknown value, and the
// refusal points the operator at the --decompose marker instead. If a later
// change re-adds it to the set, this test fails.
func TestSubmitApproval_RejectClass_DecomposeRequiredRefused(t *testing.T) {
	s, ar, rr, _ := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, rejectClassBody(t, "reject", "decompose_required"))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (decompose_required is not in the closed set):\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "--decompose") {
		t.Errorf("the refusal must point at the --decompose marker; got:\n%s", w.Body.String())
	}
	if len(ar.all) != 0 || len(rr.transitions) != 0 {
		t.Errorf("refused decompose_required must record nothing: rows=%d transitions=%d", len(ar.all), len(rr.transitions))
	}
}

// TestSubmitApproval_RejectClass_OnApproveRefused is failure mode (2): a
// non-empty reject_class paired with decision=approve is refused 400 with
// details.rule=reject_class_requires_reject, and the stage does NOT advance.
// Deleting that branch (returning ok=true) makes the approve SUCCEED, so both
// the 400 assertion and the committed-state (no transition, no row) assertions
// go red.
func TestSubmitApproval_RejectClass_OnApproveRefused(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, rejectClassBody(t, "approve", "scope"))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"rule":"reject_class_requires_reject"`) {
		t.Errorf("details missing rule=reject_class_requires_reject: %s", body)
	}
	// COMMITTED STATE, not merely error identity: the approve must not have
	// advanced the gate.
	if len(rr.transitions) != 0 {
		t.Errorf("transitions = %d, want 0 — a refused approve must not advance the stage", len(rr.transitions))
	}
	if len(ar.all) != 0 {
		t.Errorf("approval rows = %d, want 0", len(ar.all))
	}
	if len(au.appended) != 0 {
		t.Errorf("audit entries = %d, want 0", len(au.appended))
	}
}

// TestSubmitApproval_RejectClass_EachAllowedValueRecordedVerbatim is the
// POSITIVE recording path (operator binding condition 1) and the SHIPPED-SET
// done-means: every member of the closed set is accepted on a reject and lands
// verbatim on the approval_submitted payload under `reject_class`. It fails if
// the enum ships with a different member set, and it fails on a no-op touch
// that never wires the key into the payload.
func TestSubmitApproval_RejectClass_EachAllowedValueRecordedVerbatim(t *testing.T) {
	// The expected set is stated LITERALLY here rather than read off
	// rejectClasses, so a change to the shipped set is caught rather than
	// silently followed.
	want := []string{"scope", "approach", "verification", "other"}
	if !reflect.DeepEqual(rejectClasses, want) {
		t.Fatalf("shipped reject_class set = %v, want %v (operator binding condition 2 drops decompose_required)", rejectClasses, want)
	}

	for _, class := range want {
		t.Run(class, func(t *testing.T) {
			s, ar, rr, au := newApprovalServer(t)
			stage := rr.seedStage(run.StageStateAwaitingApproval)

			w := submitApproval(t, s, stage.ID, rejectClassBody(t, "reject", class))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if len(ar.all) != 1 {
				t.Fatalf("approval rows = %d, want 1", len(ar.all))
			}
			payload := findApprovalSubmittedPayload(t, au.appended)
			if payload["reject_class"] != class {
				t.Errorf("reject_class = %v, want %q recorded verbatim; payload: %v", payload["reject_class"], class, payload)
			}
			// Orthogonality: recording a class must NOT set the
			// --decompose replan trigger.
			if _, ok := payload["reject_reason"]; ok {
				t.Errorf("reject_class must not set reject_reason (the --decompose replan trigger); payload: %v", payload)
			}
		})
	}
}

// TestSubmitApproval_RejectClass_AbsentRecordsNoKey is failure mode (4): a
// reject carrying NO reject_class records the payload byte-identically to
// today — the key is ABSENT, not present-and-empty. Dropping the emptiness
// half of the `decision == reject && rejectClass != ""` guard reddens this.
func TestSubmitApproval_RejectClass_AbsentRecordsNoKey(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"reject","comment":"wrong fork"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["reject_class"]; ok {
		t.Errorf("reject_class key must be ABSENT on a classless reject; payload: %v", payload)
	}
}

// TestSubmitApproval_RejectClass_ExplicitEmptyTreatedAsAbsent is failure mode
// (5): an explicitly-empty reject_class is admitted (not refused) and records
// NO key, so `"reject_class":""` and omitting the field are the same row.
func TestSubmitApproval_RejectClass_ExplicitEmptyTreatedAsAbsent(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"reject","reject_class":""}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (an explicit empty class is admissible):\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 1 {
		t.Fatalf("approval rows = %d, want 1", len(ar.all))
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["reject_class"]; ok {
		t.Errorf("reject_class key must be ABSENT for an explicitly-empty value; payload: %v", payload)
	}
}

// TestSubmitApproval_RejectClass_ApproveWithEmptyClassUnaffected pins the
// carve-out at the other corner: an APPROVE carrying an explicitly-empty
// reject_class is NOT refused (the emptiness short-circuit precedes the
// decision check), so an SPA/CLI caller that always serializes the field
// stays unaffected.
func TestSubmitApproval_RejectClass_ApproveWithEmptyClassUnaffected(t *testing.T) {
	s, ar, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve","reject_class":""}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 1 || len(rr.transitions) != 1 {
		t.Fatalf("rows=%d transitions=%d, want 1/1", len(ar.all), len(rr.transitions))
	}
	payload := findApprovalSubmittedPayload(t, au.appended)
	if _, ok := payload["reject_class"]; ok {
		t.Errorf("reject_class must never appear on an approve payload; payload: %v", payload)
	}
}

// TestValidateRejectClass_PureTable pins the validator's three branches
// directly, including that an empty value short-circuits ahead of the decision
// check for BOTH decisions.
func TestValidateRejectClass_PureTable(t *testing.T) {
	cases := []struct {
		name     string
		decision approval.Decision
		class    string
		wantOK   bool
		wantRule string
	}{
		{"empty on reject", approval.DecisionReject, "", true, ""},
		{"empty on approve", approval.DecisionApprove, "", true, ""},
		{"allowed on reject", approval.DecisionReject, "verification", true, ""},
		{"allowed on approve", approval.DecisionApprove, "verification", false, "reject_class_requires_reject"},
		{"unknown on reject", approval.DecisionReject, "nope", false, ""},
		{"decompose_required on reject", approval.DecisionReject, "decompose_required", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, msg, details := validateRejectClass(tc.decision, tc.class)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (msg %q)", ok, tc.wantOK, msg)
			}
			if ok {
				if msg != "" || details != nil {
					t.Errorf("an admissible value must carry no message/details; got %q / %v", msg, details)
				}
				return
			}
			if msg == "" {
				t.Error("a refusal must carry an actionable message")
			}
			if details["field"] != "reject_class" {
				t.Errorf("details field = %v, want reject_class", details["field"])
			}
			if tc.wantRule != "" && details["rule"] != tc.wantRule {
				t.Errorf("details rule = %v, want %s", details["rule"], tc.wantRule)
			}
			if tc.wantRule == "" {
				if _, ok := details["allowed"]; !ok {
					t.Errorf("an unknown-value refusal must carry the allowed list; got %v", details)
				}
			}
		})
	}
}

// specEffortPlanImplement is a workflow-v2 spec (workflow id "w", matching
// seedRun) whose plan and implement executors carry the given model and
// reasoning_effort; an empty value omits the line.
func specEffortPlanImplement(planModel, planEffort, implEffort string) []byte {
	line := func(k, v string) string {
		if v == "" {
			return ""
		}
		return "          " + k + ": " + v + "\n"
	}
	return []byte("version: \"2\"\n" +
		"workflows:\n" +
		"  w:\n" +
		"    stages:\n" +
		"      - id: plan\n" +
		"        type: plan\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		line("model", planModel) +
		line("reasoning_effort", planEffort) +
		"      - id: implement\n" +
		"        type: implement\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		"          model: claude-opus-5-5\n" +
		line("reasoning_effort", implEffort))
}

// TestSubmitApproval_ModelResolvedCarriesReasoningEffort pins the #3896
// audit half (approval condition 1): the implement model_resolved entry the
// gate ALWAYS writes carries reasoning_effort/reasoning_effort_source when
// the implement executor declares one and omits BOTH keys otherwise; a plan
// effort rides on the plan entry only when that entry is already written (a
// non-empty plan model), and a plan effort with NO plan model mints no plan
// entry.
func TestSubmitApproval_ModelResolvedCarriesReasoningEffort(t *testing.T) {
	approve := func(t *testing.T, specYAML []byte) []audit.ChainAppendParams {
		t.Helper()
		art := newFakeArtifactRepo()
		s, rr, au, _ := newModelGateServer(t, art, nil, "")
		r, planStage := seedBudgetRun(t, rr, art, planWithRecommendation(""))
		implStage := rr.seedStage(r.ID, 1, run.StageStatePending)
		implStage.Type = run.StageTypeImplement
		r.WorkflowSpec = specYAML
		w := submitApproval(t, s, planStage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		return au.appended
	}

	t.Run("implement effort declared is stamped with source spec", func(t *testing.T) {
		appended := approve(t, specEffortPlanImplement("", "", "high"))
		_, p := findModelResolvedEntryForStage(t, appended, "implement")
		if p.Value != "claude-opus-5-5" || p.ReasoningEffort != "high" || p.ReasoningEffortSource != string(ModelSourceSpec) {
			t.Errorf("implement model_resolved = %+v, want model claude-opus-5-5, reasoning_effort high, source spec", p)
		}
	})

	t.Run("implement effort absent omits both keys", func(t *testing.T) {
		appended := approve(t, specEffortPlanImplement("", "", ""))
		e, p := findModelResolvedEntryForStage(t, appended, "implement")
		if p.ReasoningEffort != "" || p.ReasoningEffortSource != "" {
			t.Errorf("implement model_resolved = %+v, want no effort", p)
		}
		if strings.Contains(string(e.Payload), "reasoning_effort") {
			t.Errorf("payload %s must omit reasoning_effort keys (byte-identical pre-#3896 shape)", e.Payload)
		}
	})

	t.Run("plan effort rides on the plan entry the gate already writes", func(t *testing.T) {
		appended := approve(t, specEffortPlanImplement("claude-opus-5-5", "medium", ""))
		_, p := findModelResolvedEntryForStage(t, appended, "plan")
		if p.ReasoningEffort != "medium" || p.ReasoningEffortSource != string(ModelSourceSpec) {
			t.Errorf("plan model_resolved = %+v, want reasoning_effort medium, source spec", p)
		}
	})

	t.Run("plan effort with no plan model mints no plan entry", func(t *testing.T) {
		appended := approve(t, specEffortPlanImplement("", "medium", ""))
		for _, e := range appended {
			if e.Category != CategoryModelResolved {
				continue
			}
			var p modelResolvedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if p.StageType == "plan" {
				t.Errorf("unexpected plan model_resolved entry minted for an effort-only plan executor: %s", e.Payload)
			}
		}
	})
}

// --- Acting-identity echo and delegation refusal guidance (#5227) ---

// decodeApprovalBodyMap decodes a 200 approval body into a raw map so absent
// keys are distinguishable from empty values.
func decodeApprovalBodyMap(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode approval body: %v\n%s", err, w.Body.String())
	}
	return m
}

// approvalSubmittedActorSubjects returns the actor_subject of every
// approval_submitted entry the fake recorded, in append order.
func approvalSubmittedActorSubjects(au *approvalAuditFake) []string {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []string
	for _, e := range au.appended {
		if e.Category == "approval_submitted" && e.ActorSubject != nil {
			out = append(out, *e.ActorSubject)
		}
	}
	return out
}

// TestSubmitApproval_ResponseEchoesApproverSubject pins #5227 gap 2 on the
// first-submission and duplicate arms of a non-delegated approve.
//
// First submission: approver_subject equals the request subject AND the
// actor_subject the approval_submitted audit row recorded (committed state,
// read after the call), and credential_kind names the request credential.
//
// Duplicate (approval condition S6(b)): the SAME subject re-submits under a
// DIFFERENT credential kind (a cookie session). approver_subject is the prior
// row's subject; credential_kind and on_behalf_of are ABSENT, because the
// prior row records neither and the current request's "session" would
// describe the wrong submission.
func TestSubmitApproval_ResponseEchoesApproverSubject(t *testing.T) {
	s, _, rr, au := newApprovalServer(t)
	stage := rr.seedStage(run.StageStateAwaitingApproval)

	const subject = "github:alice-fixture"
	static := Identity{Subject: subject, TokenID: "tok-alice", AuthMethod: "static", Scopes: []string{"write:approvals"}}
	w := submitApprovalWithIdentity(t, s, stage.ID, &static, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	first := decodeApprovalBodyMap(t, w)
	if first["approver_subject"] != subject {
		t.Errorf("approver_subject = %v, want %q", first["approver_subject"], subject)
	}
	actors := approvalSubmittedActorSubjects(au)
	if len(actors) != 1 || first["approver_subject"] != actors[0] {
		t.Errorf("approver_subject = %v, audit actor_subjects = %v; want the echo to equal the recorded actor_subject", first["approver_subject"], actors)
	}
	if first["credential_kind"] != "static" {
		t.Errorf("credential_kind = %v, want static", first["credential_kind"])
	}
	if _, ok := first["on_behalf_of"]; ok {
		t.Errorf("on_behalf_of present on a non-delegated approve: %v", first["on_behalf_of"])
	}
	if first["state"] != string(run.StageStateSucceeded) {
		t.Errorf("state = %v, want succeeded (the stage shape is unchanged)", first["state"])
	}
	if strings.Contains(w.Body.String(), "tok-alice") {
		t.Errorf("approval body carries the token id:\n%s", w.Body.String())
	}

	session := Identity{Subject: subject, UserID: "u-1", SessionID: "sess-1"}
	w = submitApprovalWithIdentity(t, s, stage.ID, &session, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("duplicate status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	dup := decodeApprovalBodyMap(t, w)
	if dup["duplicate_submission"] != true {
		t.Fatalf("duplicate_submission = %v, want true", dup["duplicate_submission"])
	}
	if dup["approver_subject"] != subject {
		t.Errorf("duplicate approver_subject = %v, want the prior row's %q", dup["approver_subject"], subject)
	}
	for _, k := range []string{"credential_kind", "on_behalf_of"} {
		if v, ok := dup[k]; ok {
			t.Errorf("duplicate %s = %v, want absent (the prior row does not record it)", k, v)
		}
	}
}

// TestSubmitApproval_DelegatedResponseEchoesRecordedIdentity pins the
// delegated arm: a delegated approve is RECORDED under the distinct
// operatorrole.DelegatedApprovalActorSubject (#2381), so approver_subject
// echoes THAT subject (equal to the audit actor_subject), on_behalf_of names
// the caller's real subject, and credential_kind names the request
// credential. The re-submitted delegated approve is a duplicate whose
// approver_subject is the shared delegated row's subject (NOT the caller's)
// and which omits on_behalf_of and credential_kind.
func TestSubmitApproval_DelegatedResponseEchoesRecordedIdentity(t *testing.T) {
	s, repo, au, _, _ := newDelegatedApprovalServer(t)
	runID, planStage := startDriveE2ERun(t, s, repo, map[string]any{
		"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
		"trigger_source": "cli", "workflow_spec": delegatedQuorumSpecYAML,
	})
	seedReviewEntry(t, au, runID, 1, "plan_review_started", planreview.ReviewStartedPayload{ConfiguredAgents: 2})
	seedReviewEntry(t, au, runID, 2, "plan_reviewed", planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})
	seedReviewEntry(t, au, runID, 3, "plan_reviewed", planreview.PlanReviewedPayload{ReviewerKind: "agent", Verdict: planreview.VerdictApprove})

	const real = "github:op-real"
	id := Identity{Subject: real, TokenID: "tok-op", AuthMethod: "static", Scopes: []string{"write:approvals"}}
	w := submitApprovalWithIdentity(t, s, planStage.ID, &id, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	got := decodeApprovalBodyMap(t, w)
	if got["approver_subject"] != operatorrole.DelegatedApprovalActorSubject {
		t.Errorf("approver_subject = %v, want %q (the recorded delegated identity)", got["approver_subject"], operatorrole.DelegatedApprovalActorSubject)
	}
	e, _ := approvalAuditBySubject(t, au, operatorrole.DelegatedApprovalActorSubject)
	if e.ActorSubject == nil || got["approver_subject"] != *e.ActorSubject {
		t.Errorf("approver_subject = %v, want the audit actor_subject %v", got["approver_subject"], e.ActorSubject)
	}
	if got["on_behalf_of"] != real {
		t.Errorf("on_behalf_of = %v, want %q", got["on_behalf_of"], real)
	}
	if got["credential_kind"] != "static" {
		t.Errorf("credential_kind = %v, want static", got["credential_kind"])
	}

	w = submitApprovalWithIdentity(t, s, planStage.ID, &id, `{"decision":"approve","delegated":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("duplicate status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	dup := decodeApprovalBodyMap(t, w)
	if dup["duplicate_submission"] != true {
		t.Fatalf("duplicate_submission = %v, want true", dup["duplicate_submission"])
	}
	if dup["approver_subject"] != operatorrole.DelegatedApprovalActorSubject {
		t.Errorf("duplicate approver_subject = %v, want the prior delegated row's %q", dup["approver_subject"], operatorrole.DelegatedApprovalActorSubject)
	}
	for _, k := range []string{"credential_kind", "on_behalf_of"} {
		if v, ok := dup[k]; ok {
			t.Errorf("duplicate %s = %v, want absent (the shared delegated row does not record it)", k, v)
		}
	}
}

// assertDelegationRefusalGuidance checks the #5227 guidance keys on a
// delegation_* 403: delegated_identity names the operator-agent token
// subject, and next_actions names the human-issued token command, says an
// agent never requests or mints it, and says delegation lives in the spec.
func assertDelegationRefusalGuidance(t *testing.T, errBody errorBody) {
	t.Helper()
	if got := errBody.Details["delegated_identity"]; got != "operator-agent/operator-role-v0" {
		t.Errorf("details.delegated_identity = %v, want operator-agent/operator-role-v0", got)
	}
	raw, ok := errBody.Details["next_actions"].([]any)
	if !ok || len(raw) == 0 {
		t.Fatalf("details.next_actions = %#v, want a non-empty list", errBody.Details["next_actions"])
	}
	var joined strings.Builder
	for _, a := range raw {
		s, _ := a.(string)
		joined.WriteString(s)
		joined.WriteString("\n")
	}
	text := joined.String()
	for _, want := range []string{
		"fishhawkd token issue --subject operator-agent/operator-role-v0",
		"A human operator issues it",
		"an agent never requests or mints it",
		"workflow spec",
		".fishhawk/workflows.yaml",
		"without delegated:true under a human credential",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("next_actions missing %q:\n%s", want, text)
		}
	}
}

// TestCheckDelegation_RefusalNamesDelegatedIdentity pins #5227 gap 3 on both
// delegation codes of the APPROVE path, plus the waive path (approval
// condition S6(c)). Each arm also pins that the pre-existing message and keys
// are unchanged.
func TestCheckDelegation_RefusalNamesDelegatedIdentity(t *testing.T) {
	t.Run("approve not configured", func(t *testing.T) {
		s, repo, _, _, _ := newDelegatedApprovalServer(t)
		_, planStage := startDriveE2ERun(t, s, repo, map[string]any{
			"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
			"trigger_source": "cli", "workflow_spec": gatedSpecYAML,
		})
		w := submitApproval(t, s, planStage.ID, `{"decision":"approve","delegated":true}`)
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
		}
		errBody := decodeErrorEnvelope(t, w)
		if errBody.Code != "delegation_not_configured" {
			t.Fatalf("code = %q, want delegation_not_configured", errBody.Code)
		}
		if errBody.Details["action"] != "approve" {
			t.Errorf("details.action = %v, want approve (existing key unchanged)", errBody.Details["action"])
		}
		assertDelegationRefusalGuidance(t, errBody)
		if got := errBody.Details["recorded_as"]; got != operatorrole.DelegatedApprovalActorSubject {
			t.Errorf("details.recorded_as = %v, want %q", got, operatorrole.DelegatedApprovalActorSubject)
		}
	})

	t.Run("approve condition unmet", func(t *testing.T) {
		s, repo, _, _, _ := newDelegatedApprovalServer(t)
		_, planStage := startDriveE2ERun(t, s, repo, map[string]any{
			"repo": "x/y", "workflow_id": "feature_change", "workflow_sha": "abc",
			"trigger_source": "cli", "workflow_spec": delegationSpecYAML,
		})
		w := submitApproval(t, s, planStage.ID, `{"decision":"approve","delegated":true}`)
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
		}
		errBody := decodeErrorEnvelope(t, w)
		if errBody.Code != "delegation_condition_unmet" {
			t.Fatalf("code = %q, want delegation_condition_unmet", errBody.Code)
		}
		if errBody.Message != "the delegated action's condition is not satisfied by current run state" {
			t.Errorf("message = %q, want the existing message byte-identical", errBody.Message)
		}
		if errBody.Details["condition"] != "clean_dual_approval" {
			t.Errorf("details.condition = %v, want clean_dual_approval (existing key unchanged)", errBody.Details["condition"])
		}
		if reason, _ := errBody.Details["unmet_reason"].(string); reason == "" {
			t.Errorf("details.unmet_reason empty, want the existing named predicate")
		}
		assertDelegationRefusalGuidance(t, errBody)
		if got := errBody.Details["recorded_as"]; got != operatorrole.DelegatedApprovalActorSubject {
			t.Errorf("details.recorded_as = %v, want %q", got, operatorrole.DelegatedApprovalActorSubject)
		}
	})

	t.Run("waive path carries guidance, no recorded_as", func(t *testing.T) {
		s, _, cr := waiveServer(t)
		row := seedLowConcernRow(t, cr, uuid.New(), uuid.New())
		w := postWaive(t, s, row.ID.String(), waiveConcernRequest{Reason: "nit", Delegated: true})
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
		}
		errBody := decodeErrorEnvelope(t, w)
		if errBody.Code != "delegation_not_configured" {
			t.Fatalf("code = %q, want delegation_not_configured", errBody.Code)
		}
		assertDelegationRefusalGuidance(t, errBody)
		if v, ok := errBody.Details["recorded_as"]; ok {
			t.Errorf("details.recorded_as = %v on the waive path, want absent (only a delegated approve is recorded under a distinct identity)", v)
		}
	})
}

// --- Decomposition / split_proposal exclusivity gate (#5392) ---

// exclusivityBothPlan returns a plan over scope carrying an IDENTICAL
// two-entry decomposition and split_proposal: the #5392 shape. A plan stored
// before the upload refusal and the parse rule is the only way such a plan
// exists, so these tests seed the artifact directly.
func exclusivityBothPlan(predictedMinutes int, scope []plan.ScopeFile) plan.Plan {
	p := exclusivitySplitOnlyPlan(predictedMinutes, scope)
	p.Decomposition = &plan.Decomposition{
		Rationale: "two slices",
		SubPlans: []plan.SubPlanSummary{
			{Title: "phase one", ScopeHint: "first half", PredictedRuntimeMinutes: 10},
			{Title: "phase two", ScopeHint: "second half", PredictedRuntimeMinutes: 10},
		},
	}
	return p
}

// exclusivitySplitOnlyPlan returns a plan over scope carrying a two-phase
// split_proposal and NO decomposition.
func exclusivitySplitOnlyPlan(predictedMinutes int, scope []plan.ScopeFile) plan.Plan {
	return plan.Plan{
		PlanVersion:             "standard_v1",
		PredictedRuntimeMinutes: predictedMinutes,
		Scope:                   plan.Scope{Files: scope},
		SplitProposal: &plan.SplitProposal{
			Rationale: "two phases",
			Phases: []plan.SplitPhase{
				{Title: "phase one", ScopeHint: "first half"},
				{Title: "phase two", ScopeHint: "second half", DependsOn: []int{0}},
			},
		},
	}
}

// newScopeCapServerForPlan is newScopeCapServer seeded with a FULL plan
// rather than a scope-only one (#5392 HH7), so a fixture can carry a
// decomposition and/or a split_proposal alongside an over-cap scope.
func newScopeCapServerForPlan(t *testing.T, workflowSpec []byte, p plan.Plan) (*Server, *fakeApprovalRepo, *orchestratorRepo, *approvalAuditFake, *run.Stage) {
	t.Helper()
	rr := newOrchestratorRepo()
	art := newFakeArtifactRepo()
	app := newFakeApprovalRepo()
	au := newApprovalAuditFake()
	o := &orchestrator.Orchestrator{Runs: rr}

	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = workflowSpec
	stage := rr.seedStage(runRow.ID, 0, run.StageStateAwaitingApproval)
	seedBudgetPlanArtifact(t, art, stage.ID, &p)

	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: app,
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: art,
	})
	return s, app, rr, au, stage
}

// exclusivityRows returns the plan_decomposition_with_split_proposal rows the
// approval appended, decoded.
func exclusivityRows(t *testing.T, au *approvalAuditFake) []map[string]any {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []map[string]any
	for _, e := range au.appended {
		if e.Category != "plan_decomposition_with_split_proposal" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			t.Fatalf("decode plan_decomposition_with_split_proposal payload: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// assertExclusivityRefusedCommitted asserts the carries-both refusal and
// reads the COMMITTED state after the call: the 422 code and counts, exactly
// one channel=api audit row, no approval_submitted / plan_violates_budget /
// plan_budget_override_acknowledged row, zero approval rows, and the stored
// stage still awaiting approval.
func assertExclusivityRefusedCommitted(t *testing.T, w *httptest.ResponseRecorder, app *fakeApprovalRepo, rr *orchestratorRepo, au *approvalAuditFake, stage *run.Stage) {
	t.Helper()
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 plan_decomposition_with_split_proposal:\n%s", w.Code, w.Body.String())
	}
	env := decodeErrorEnvelope(t, w)
	if env.Code != "plan_decomposition_with_split_proposal" {
		t.Fatalf("code = %q, want plan_decomposition_with_split_proposal", env.Code)
	}
	if got, _ := env.Details["sub_plan_count"].(float64); got != 2 {
		t.Errorf("details.sub_plan_count = %v, want 2", env.Details["sub_plan_count"])
	}
	if got, _ := env.Details["split_phase_count"].(float64); got != 2 {
		t.Errorf("details.split_phase_count = %v, want 2", env.Details["split_phase_count"])
	}
	if got, _ := env.Details["stage_id"].(string); got != stage.ID.String() {
		t.Errorf("details.stage_id = %q, want %s", got, stage.ID)
	}
	if !strings.Contains(env.Message, "mutually exclusive") || !strings.Contains(env.Message, "no override") {
		t.Errorf("message must name the exclusivity and the absent override: %q", env.Message)
	}
	rows := exclusivityRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("plan_decomposition_with_split_proposal rows = %d, want 1", len(rows))
	}
	if rows[0]["channel"] != "api" || rows[0]["stage_id"] != stage.ID.String() ||
		rows[0]["sub_plan_count"] != float64(2) || rows[0]["split_phase_count"] != float64(2) {
		t.Errorf("audit row payload = %v, want channel=api, the stage id and counts 2/2", rows[0])
	}
	au.mu.Lock()
	for _, e := range au.appended {
		switch e.Category {
		case "approval_submitted", "plan_violates_budget", "plan_budget_override_acknowledged",
			"plan_violates_scope_cap", "plan_scope_cap_override_acknowledged":
			t.Errorf("unexpected %s row on the exclusivity refusal", e.Category)
		}
	}
	au.mu.Unlock()
	if got, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(got) != 0 {
		t.Errorf("approval rows = %d (err=%v), want 0 (refused pre-Submit)", len(got), err)
	}
	stored, err := rr.GetStage(context.Background(), stage.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if stored.State != run.StageStateAwaitingApproval {
		t.Errorf("stored stage state = %q, want awaiting_approval", stored.State)
	}
}

// TestSubmitApproval_DecompositionWithSplitProposal_Returns422 is the #5392
// done-means on the HTTP approve route. The plan is OVER budget (20 > the 15m
// default) and carries a decomposition, so without the exclusivity gate the
// budget gate's decomposition credit would admit it (200, one approval row),
// and the parent implement would run whole, since fan-out is skipped for a
// plan carrying a split_proposal.
func TestSubmitApproval_DecompositionWithSplitProposal_Returns422(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	p := exclusivityBothPlan(20, nil)
	_, stage := seedBudgetRun(t, rr, art, &p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertExclusivityRefusedCommitted(t, w, app, rr, au, stage)
}

// TestSubmitApproval_DecompositionWithSplitProposal_OverrideBudgetDoesNotClear
// pins that the exclusivity refusal has no override: --override-budget in the
// comment still yields the same 422.
func TestSubmitApproval_DecompositionWithSplitProposal_OverrideBudgetDoesNotClear(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	p := exclusivityBothPlan(20, nil)
	_, stage := seedBudgetRun(t, rr, art, &p)

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","comment":"ship it --override-budget --override-scope-cap"}`)
	assertExclusivityRefusedCommitted(t, w, app, rr, au, stage)
}

// TestSubmitApproval_DecompositionWithSplitProposal_RemoveScopeTrimDoesNotLaunder
// (HH7): an over-cap plan (4 files, cap 3) carrying both, approved with a
// remove_scope_files trim that brings the effective scope under the cap. The
// plan is within budget, so without the exclusivity gate the trim clears the
// cap gate and the approve returns 200: the shape is laundered past the cap.
func TestSubmitApproval_DecompositionWithSplitProposal_RemoveScopeTrimDoesNotLaunder(t *testing.T) {
	s, app, rr, au, stage := newScopeCapServerForPlan(t, specImplementPathConstraints,
		exclusivityBothPlan(5, scopeCapFiles(4)))

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","remove_scope_files":["backend/file3.go"]}`)
	assertExclusivityRefusedCommitted(t, w, app, rr, au, stage)
}

// TestSubmitApproval_SplitProposalOnly_OverCap_RefusedByCapGate: a split-only
// over-cap plan with no trim is refused by the CAP gate, not the exclusivity
// gate, which writes no row for it.
func TestSubmitApproval_SplitProposalOnly_OverCap_RefusedByCapGate(t *testing.T) {
	s, app, _, au, stage := newScopeCapServerForPlan(t, specImplementPathConstraints,
		exclusivitySplitOnlyPlan(5, scopeCapFiles(4)))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 plan_violates_scope_cap:\n%s", w.Code, w.Body.String())
	}
	if env := decodeErrorEnvelope(t, w); env.Code != "plan_violates_scope_cap" {
		t.Errorf("code = %q, want plan_violates_scope_cap", env.Code)
	}
	if rows := exclusivityRows(t, au); len(rows) != 0 {
		t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0 for a split-only plan", len(rows))
	}
	if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 0 {
		t.Errorf("approval rows = %d, want 0", len(got))
	}
}

// TestSubmitApproval_SplitProposalOnly_OverCap_OverrideScopeCapApproves (HH3)
// pins that the documented --override-scope-cap still applies to a split-only
// plan whose minimum physical file count fits the cap (4 declared entries, 2
// physical, cap 3), so no artifact may claim a split-only over-cap plan "can
// never" be approved on this route.
func TestSubmitApproval_SplitProposalOnly_OverCap_OverrideScopeCapApproves(t *testing.T) {
	s, app, rr, au, stage := newScopeCapServerForPlan(t, specImplementPathConstraints,
		exclusivitySplitOnlyPlan(5, renameShapedScope()))

	w := submitApproval(t, s, stage.ID,
		`{"decision":"approve","comment":"phases ship separately --override-scope-cap"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (override honored):\n%s", w.Code, w.Body.String())
	}
	if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 1 {
		t.Errorf("approval rows = %d, want 1", len(got))
	}
	if rows := exclusivityRows(t, au); len(rows) != 0 {
		t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0", len(rows))
	}
	stored, _ := rr.GetStage(context.Background(), stage.ID)
	if stored.State != run.StageStateSucceeded {
		t.Errorf("stored stage state = %q, want succeeded", stored.State)
	}
}

// TestSubmitApproval_SplitProposalOnly_UnderCap_NotRefusedByExclusivityGate:
// a split-only plan within the cap and the budget is approved.
func TestSubmitApproval_SplitProposalOnly_UnderCap_NotRefusedByExclusivityGate(t *testing.T) {
	s, app, _, au, stage := newScopeCapServerForPlan(t, specImplementPathConstraints,
		exclusivitySplitOnlyPlan(5, scopeCapFiles(2)))

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 1 {
		t.Errorf("approval rows = %d, want 1", len(got))
	}
	if rows := exclusivityRows(t, au); len(rows) != 0 {
		t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0", len(rows))
	}
}

// assertExclusivityUnverifiableCommitted asserts a fail-closed (HH2) refusal:
// the named status, code plan_exclusivity_unverifiable and details.reason,
// zero approval rows, NO audit row appended by the approval, and the stored
// stage still awaiting approval. leak, when non-empty, must not appear in the
// response body (the underlying error reaches only the log).
func assertExclusivityUnverifiableCommitted(t *testing.T, w *httptest.ResponseRecorder, status int, reason string, app *fakeApprovalRepo, rr *orchestratorRepo, au *approvalAuditFake, stage *run.Stage, leak string) {
	t.Helper()
	assertExclusivityUnverifiable(t, w, status, reason)
	if leak != "" && strings.Contains(w.Body.String(), leak) {
		t.Errorf("response body leaks the underlying error %q: %s", leak, w.Body.String())
	}
	au.mu.Lock()
	if len(au.appended) != 0 {
		t.Errorf("audit rows appended = %d (%v), want 0: a fail-closed refusal records nothing", len(au.appended), au.appended)
	}
	au.mu.Unlock()
	if got, err := app.ListForStage(context.Background(), stage.ID); err != nil || len(got) != 0 {
		t.Errorf("approval rows = %d (err=%v), want 0", len(got), err)
	}
	stored, err := rr.GetStage(context.Background(), stage.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if stored.State != run.StageStateAwaitingApproval {
		t.Errorf("stored stage state = %q, want awaiting_approval", stored.State)
	}
}

// TestSubmitApproval_DecompositionSplitExclusivity_NilArtifactRepo_503 (HH2):
// an unwired artifact store cannot show the plan carries at most one of the
// two, so the approve fails closed.
func TestSubmitApproval_DecompositionSplitExclusivity_NilArtifactRepo_503(t *testing.T) {
	s, rr, au, app := newBudgetCheckServer(t, nil)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertExclusivityUnverifiableCommitted(t, w, http.StatusServiceUnavailable, "artifact_store_unconfigured", app, rr, au, stage, "")
}

// TestSubmitApproval_DecompositionSplitExclusivity_ListError_500 (HH2): an
// artifact read failure fails closed, and the raw error stays out of the body.
func TestSubmitApproval_DecompositionSplitExclusivity_ListError_500(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	p := exclusivitySplitOnlyPlan(5, nil)
	_, stage := seedBudgetRun(t, rr, art, &p)
	art.listErr = errors.New("artifact store exploded 5392")

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertExclusivityUnverifiableCommitted(t, w, http.StatusInternalServerError, "artifact_read_failed", app, rr, au, stage, "exploded 5392")
}

// TestSubmitApproval_DecompositionSplitExclusivity_Undecodable_500 (HH2): the
// newest standard_v1 plan artifact does not decode into a plan (a
// decomposition that is a JSON string), so the approve fails closed.
func TestSubmitApproval_DecompositionSplitExclusivity_Undecodable_500(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	sv := "standard_v1"
	art.all = append(art.all, &artifact.Artifact{
		ID: uuid.New(), StageID: stage.ID, Kind: artifact.KindPlan, SchemaVersion: &sv,
		Content:   json.RawMessage(`{"plan_version":"standard_v1","decomposition":"not-an-object"}`),
		CreatedAt: time.Now().UTC(),
	})

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertExclusivityUnverifiableCommitted(t, w, http.StatusInternalServerError, "plan_artifact_undecodable", app, rr, au, stage, "not-an-object")
}

// TestSubmitApproval_DecompositionSplitExclusivity_NoPlanArtifact_409 (HH2): a
// plan stage with no plan or report artifact cannot be verified. A
// non-standard_v1 plan artifact is ignored by the pick rule, so it does not
// count as a plan.
func TestSubmitApproval_DecompositionSplitExclusivity_NoPlanArtifact_409(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	r := rr.seedRun()
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	legacy := "legacy_v0"
	both, _ := json.Marshal(exclusivityBothPlan(5, nil))
	art.all = append(art.all, &artifact.Artifact{
		ID: uuid.New(), StageID: stage.ID, Kind: artifact.KindPlan, SchemaVersion: &legacy,
		Content: both, CreatedAt: time.Now().UTC(),
	})

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	assertExclusivityUnverifiableCommitted(t, w, http.StatusConflict, "no_plan_artifact", app, rr, au, stage, "")
}

// TestSubmitApproval_DecompositionSplitExclusivity_ReportStage_NotRefused pins
// the report-kind exemption: a plan stage whose only artifact is a grooming,
// upkeep or comms report carries neither field, so the exclusivity gate
// passes and the approve is admitted.
func TestSubmitApproval_DecompositionSplitExclusivity_ReportStage_NotRefused(t *testing.T) {
	for _, kind := range []artifact.Kind{artifact.KindGroomingReport, artifact.KindUpkeepReport, artifact.KindCommsReport} {
		t.Run(string(kind), func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, au, app := newBudgetCheckServer(t, art)
			r := rr.seedRun()
			stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
			art.all = append(art.all, &artifact.Artifact{
				ID: uuid.New(), StageID: stage.ID, Kind: kind,
				Content: json.RawMessage(`{}`), CreatedAt: time.Now().UTC(),
			})

			if v := s.planDecompositionSplitExclusivity(context.Background(), stage); v.refused {
				t.Fatalf("classifier refused a %s stage: %+v", kind, v)
			}
			w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 1 {
				t.Errorf("approval rows = %d, want 1", len(got))
			}
			if rows := exclusivityRows(t, au); len(rows) != 0 {
				t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0", len(rows))
			}
		})
	}
}

// TestSubmitApproval_DecompositionSplitExclusivity_HumanPlanStage pins the
// human-executor exemption: a `type: plan` stage with `executor: {human: true}`
// is walked to awaiting_approval with no runner, so it has no channel to ship
// a plan artifact. With no standard_v1 plan it passes and the approve is
// admitted; the same stage executed by an agent is refused no_plan_artifact;
// and a carries-both plan stored on a human stage is still classified first
// and refused.
func TestSubmitApproval_DecompositionSplitExclusivity_HumanPlanStage(t *testing.T) {
	t.Run("human, no plan artifact: admitted", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, app := newBudgetCheckServer(t, art)
		r := rr.seedRun()
		stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
		stage.ExecutorKind = run.ExecutorHuman

		if v := s.planDecompositionSplitExclusivity(context.Background(), stage); v.refused {
			t.Fatalf("classifier refused a human plan stage with no plan artifact: %+v", v)
		}
		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (a human plan stage cannot ship a plan):\n%s", w.Code, w.Body.String())
		}
		if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 1 {
			t.Errorf("approval rows = %d, want 1", len(got))
		}
		if rows := exclusivityRows(t, au); len(rows) != 0 {
			t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0", len(rows))
		}
	})
	t.Run("agent, no plan artifact: refused (control)", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, app := newBudgetCheckServer(t, art)
		r := rr.seedRun()
		stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
		stage.ExecutorKind = run.ExecutorAgent

		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		assertExclusivityUnverifiableCommitted(t, w, http.StatusConflict, "no_plan_artifact", app, rr, au, stage, "")
	})
	t.Run("human, stored carries-both plan: refused", func(t *testing.T) {
		art := newFakeArtifactRepo()
		s, rr, au, app := newBudgetCheckServer(t, art)
		r := rr.seedRun()
		stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
		stage.ExecutorKind = run.ExecutorHuman
		sv := "standard_v1"
		both, _ := json.Marshal(exclusivityBothPlan(5, nil))
		art.all = append(art.all, &artifact.Artifact{
			ID: uuid.New(), StageID: stage.ID, Kind: artifact.KindPlan, SchemaVersion: &sv,
			Content: both, CreatedAt: time.Now().UTC(),
		})

		w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
		assertExclusivityRefusedCommitted(t, w, app, rr, au, stage)
	})
}

// TestSubmitApproval_DecompositionSplitExclusivity_NewestPlanArtifactDecides
// pins the gatedPlanArtifact pick rule: the NEWEST standard_v1 plan artifact
// is the plan under approval, whatever its position in the list.
func TestSubmitApproval_DecompositionSplitExclusivity_NewestPlanArtifactDecides(t *testing.T) {
	both, _ := json.Marshal(exclusivityBothPlan(5, nil))
	splitOnly, _ := json.Marshal(exclusivitySplitOnlyPlan(5, nil))
	older := time.Now().UTC().Add(-time.Hour)
	newer := time.Now().UTC()
	sv := "standard_v1"
	seed := func(t *testing.T, art *fakeArtifactRepo, stageID uuid.UUID, first, second json.RawMessage, firstAt, secondAt time.Time) {
		t.Helper()
		art.all = append(art.all,
			&artifact.Artifact{ID: uuid.New(), StageID: stageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: first, CreatedAt: firstAt},
			&artifact.Artifact{ID: uuid.New(), StageID: stageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: second, CreatedAt: secondAt},
		)
	}

	// Each outcome is pinned with the newest artifact listed both FIRST and
	// SECOND, so neither a first-wins nor a last-wins pick can pass.
	for _, tc := range []struct {
		name              string
		first, second     json.RawMessage
		firstAt, secondAt time.Time
	}{
		{"newest carries both, listed first", both, splitOnly, newer, older},
		{"newest carries both, listed second", splitOnly, both, older, newer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, au, app := newBudgetCheckServer(t, art)
			r := rr.seedRun()
			stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
			seed(t, art, stage.ID, tc.first, tc.second, tc.firstAt, tc.secondAt)

			w := submitApproval(t, s, stage.ID, approveNewestPlan(t, s, stage.ID))
			assertExclusivityRefusedCommitted(t, w, app, rr, au, stage)
		})
	}

	for _, tc := range []struct {
		name              string
		first, second     json.RawMessage
		firstAt, secondAt time.Time
	}{
		{"newest carries one, listed first", splitOnly, both, newer, older},
		{"newest carries one, listed second", both, splitOnly, older, newer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			art := newFakeArtifactRepo()
			s, rr, _, app := newBudgetCheckServer(t, art)
			r := rr.seedRun()
			stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
			seed(t, art, stage.ID, tc.first, tc.second, tc.firstAt, tc.secondAt)

			if v := s.planDecompositionSplitExclusivity(context.Background(), stage); v.refused {
				t.Fatalf("classifier refused on an older carries-both artifact: %+v", v)
			}
			w := submitApproval(t, s, stage.ID, approveNewestPlan(t, s, stage.ID))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (the newest plan carries one field):\n%s", w.Code, w.Body.String())
			}
			if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 1 {
				t.Errorf("approval rows = %d, want 1", len(got))
			}
		})
	}
}

// TestPlanDecompositionSplitExclusivity_NonPlanStagePasses pins the
// classifier's first rule: a nil or non-plan stage passes even with no
// artifact store, because the rule is plan-only.
func TestPlanDecompositionSplitExclusivity_NonPlanStagePasses(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	if v := s.planDecompositionSplitExclusivity(context.Background(), nil); v.refused {
		t.Errorf("nil stage refused: %+v", v)
	}
	impl := &run.Stage{ID: uuid.New(), RunID: uuid.New(), Type: run.StageTypeImplement}
	if v := s.planDecompositionSplitExclusivity(context.Background(), impl); v.refused {
		t.Errorf("implement stage refused: %+v", v)
	}
	planStage := &run.Stage{ID: uuid.New(), RunID: uuid.New(), Type: run.StageTypePlan}
	if v := s.planDecompositionSplitExclusivity(context.Background(), planStage); !v.refused || v.reason != "artifact_store_unconfigured" {
		t.Errorf("plan stage with no store = %+v, want refused artifact_store_unconfigured (control)", v)
	}
}

// TestSubmitApproval_DecompositionWithSplitProposal_AuditAppendFailure_StillRefused
// pins that a failed plan_decomposition_with_split_proposal append is logged
// and never turns the refusal into an admission.
func TestSubmitApproval_DecompositionWithSplitProposal_AuditAppendFailure_StillRefused(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, au, app := newBudgetCheckServer(t, art)
	p := exclusivityBothPlan(20, nil)
	_, stage := seedBudgetRun(t, rr, art, &p)
	au.appendErrCategory = "plan_decomposition_with_split_proposal"

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	if env := decodeErrorEnvelope(t, w); env.Code != "plan_decomposition_with_split_proposal" {
		t.Errorf("code = %q, want plan_decomposition_with_split_proposal", env.Code)
	}
	if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 0 {
		t.Errorf("approval rows = %d, want 0", len(got))
	}
	stored, _ := rr.GetStage(context.Background(), stage.ID)
	if stored.State != run.StageStateAwaitingApproval {
		t.Errorf("stored stage state = %q, want awaiting_approval", stored.State)
	}
}

// TestSubmitApproval_BudgetCheck_SplitProposalOverBudget_OverrideOnly pins
// contract (b) at the budget gate (#5392): a split-only plan over budget is
// refused plan_violates_budget with a message telling the approver to use
// --override-budget and never to add a decomposition, and --override-budget
// then clears it.
func TestSubmitApproval_BudgetCheck_SplitProposalOverBudget_OverrideOnly(t *testing.T) {
	art := newFakeArtifactRepo()
	s, rr, _, app := newBudgetCheckServer(t, art)
	p := exclusivitySplitOnlyPlan(20, nil)
	_, stage := seedBudgetRun(t, rr, art, &p)

	w := submitApproval(t, s, stage.ID, `{"decision":"approve"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 plan_violates_budget:\n%s", w.Code, w.Body.String())
	}
	env := decodeErrorEnvelope(t, w)
	if env.Code != "plan_violates_budget" {
		t.Fatalf("code = %q, want plan_violates_budget", env.Code)
	}
	for _, want := range []string{"split_proposal must use --override-budget", "never add a decomposition", "mutually exclusive"} {
		if !strings.Contains(env.Message, want) {
			t.Errorf("plan_violates_budget message missing %q: %s", want, env.Message)
		}
	}

	w = submitApproval(t, s, stage.ID, `{"decision":"approve","comment":"phases ship separately --override-budget"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("override status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got, _ := app.ListForStage(context.Background(), stage.ID); len(got) != 1 {
		t.Errorf("approval rows = %d, want 1", len(got))
	}
}

func (r *orchestratorRepo) WorkflowIDsForRuns(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return workflowIDsIn(r.runs, ids), nil
}
