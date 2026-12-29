package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	forgegitlab "github.com/kuhlman-labs/fishhawk/backend/internal/forge/gitlab"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/runnerbackend"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// forceStageState directly sets a seeded stage's state under the stub's lock,
// bypassing transition validation — the concurrency tests use it to simulate the
// host-dispatch marker CASing a stage to 'dispatched' or a walk settling it to
// 'succeeded' without threading a full transition sequence.
func forceStageState(rs *stubRuns, id uuid.UUID, st run.StageState) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, list := range rs.stages {
		for _, s := range list {
			if s.ID == id {
				s.State = st
				return
			}
		}
	}
}

// stubRuns is a minimal in-memory run.Repository covering the
// methods Advance touches: GetRun, ListStagesForRun, TransitionRun,
// TransitionStage. Other methods return "not used" errors so
// accidental calls are loud.
type stubRuns struct {
	mu sync.Mutex

	runs   map[uuid.UUID]*run.Run
	stages map[uuid.UUID][]*run.Stage

	getRunErr        error
	listStagesErr    error
	listStagesErrIDs map[uuid.UUID]error // per-run ListStagesForRun failure (reconcile skip path)
	transitionRunErr error
	transitionErr    error
	// listRunsErr fails every ListRuns call, so a test can drive the
	// retryable child-listing failure path (#2363).
	listRunsErr error

	stageTransitions []stageTransition
	runTransitions   []runTransition
}

type stageTransition struct {
	StageID uuid.UUID
	To      run.StageState
}

type runTransition struct {
	RunID uuid.UUID
	To    run.State
}

func newStubRuns() *stubRuns {
	return &stubRuns{
		runs:   map[uuid.UUID]*run.Run{},
		stages: map[uuid.UUID][]*run.Stage{},
	}
}

// seedRun inserts a run + stages into the stub. Stages are added
// in spec order; the caller chooses each stage's executor + state.
type stageSeed struct {
	Type         run.StageType
	ExecutorKind run.ExecutorKind
	ExecutorRef  string
	State        run.StageState
}

func (s *stubRuns) seed(t *testing.T, repo string, installationID *int64, stages []stageSeed) (*run.Run, []*run.Stage) {
	t.Helper()
	r := &run.Run{
		ID:             uuid.New(),
		Repo:           repo,
		WorkflowID:     "feature_change",
		WorkflowSHA:    "sha",
		TriggerSource:  run.TriggerGitHubIssue,
		InstallationID: installationID,
		State:          run.StateRunning,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	stagesOut := make([]*run.Stage, 0, len(stages))
	for i, ss := range stages {
		st := &run.Stage{
			ID:           uuid.New(),
			RunID:        r.ID,
			Sequence:     i,
			Type:         ss.Type,
			ExecutorKind: ss.ExecutorKind,
			ExecutorRef:  ss.ExecutorRef,
			State:        ss.State,
			CreatedAt:    time.Now().UTC(),
			UpdatedAt:    time.Now().UTC(),
		}
		stagesOut = append(stagesOut, st)
	}
	s.mu.Lock()
	s.runs[r.ID] = r
	s.stages[r.ID] = stagesOut
	s.mu.Unlock()
	return r, stagesOut
}

func (s *stubRuns) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getRunErr != nil {
		return nil, s.getRunErr
	}
	r, ok := s.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return r, nil
}

func (s *stubRuns) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}

func (s *stubRuns) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err, ok := s.listStagesErrIDs[runID]; ok {
		return nil, err
	}
	if s.listStagesErr != nil {
		return nil, s.listStagesErr
	}
	return s.stages[runID], nil
}

func (s *stubRuns) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, nil
}
func (s *stubRuns) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (s *stubRuns) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (s *stubRuns) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (s *stubRuns) RetryStage(context.Context, uuid.UUID, run.StageState) (*run.Stage, error) {
	return nil, errors.New("not used")
}

func (s *stubRuns) TransitionRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transitionRunErr != nil {
		return nil, s.transitionRunErr
	}
	r := s.runs[id]
	if r == nil {
		return nil, run.ErrNotFound
	}
	if !run.ValidRunTransition(r.State, to) {
		return nil, run.InvalidTransitionError{Kind: "run", From: string(r.State), To: string(to)}
	}
	r.State = to
	s.runTransitions = append(s.runTransitions, runTransition{RunID: id, To: to})
	return r, nil
}

func (s *stubRuns) RetryRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[id]
	if r == nil {
		return nil, run.ErrNotFound
	}
	if !run.ValidRunRetryTransition(r.State, to) {
		return nil, run.InvalidTransitionError{Kind: "run", From: string(r.State), To: string(to)}
	}
	r.State = to
	s.runTransitions = append(s.runTransitions, runTransition{RunID: id, To: to})
	return r, nil
}

func (s *stubRuns) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, completion *run.StageCompletion) (*run.Stage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transitionErr != nil {
		return nil, s.transitionErr
	}
	for _, list := range s.stages {
		for _, st := range list {
			if st.ID == id {
				if !run.ValidStageTransition(st.State, to) {
					return nil, run.InvalidTransitionError{
						Kind: "stage", From: string(st.State), To: string(to),
					}
				}
				st.State = to
				// Record failure metadata so tests can assert the category/
				// reason a failing transition carried (the slice-integration
				// conflict path stamps failed-B with a stable reason).
				if completion != nil {
					st.FailureCategory = completion.FailureCategory
					st.FailureReason = completion.FailureReason
				}
				s.stageTransitions = append(s.stageTransitions, stageTransition{StageID: id, To: to})
				return st, nil
			}
		}
	}
	return nil, run.ErrNotFound
}

// Unused methods.
func (s *stubRuns) CreateRun(context.Context, run.CreateRunParams) (*run.Run, error) {
	return nil, errors.New("not used")
}

func (s *stubRuns) ListRuns(_ context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listRunsErr != nil {
		return nil, s.listRunsErr
	}
	// State filter (ReconcileStuckRuns). Returns every matching run in
	// one page; the seeded fixtures stay well under the sweep page size
	// so the caller breaks after the first page (Offset never advances).
	if f.State != "" {
		var out []*run.Run
		for _, r := range s.runs {
			if string(r.State) == f.State {
				out = append(out, r)
			}
		}
		return out, nil
	}
	if f.DecomposedFrom == nil {
		return nil, errors.New("not used")
	}
	var out []*run.Run
	for _, r := range s.runs {
		if r.DecomposedFrom != nil && *r.DecomposedFrom == *f.DecomposedFrom {
			out = append(out, r)
		}
	}
	// Deterministic order so pagination (Offset/Limit) windows are stable
	// across calls: ascending by SliceIndex (nil last), then by id.
	sort.SliceStable(out, func(i, j int) bool {
		si, sj := out[i].SliceIndex, out[j].SliceIndex
		switch {
		case si == nil && sj == nil:
			return out[i].ID.String() < out[j].ID.String()
		case si == nil:
			return false
		case sj == nil:
			return true
		case *si != *sj:
			return *si < *sj
		default:
			return out[i].ID.String() < out[j].ID.String()
		}
	})
	// Honor Offset/Limit so the fan-in pagination walk (#1142) is exercised.
	if f.Offset > 0 {
		if f.Offset >= len(out) {
			return nil, nil
		}
		out = out[f.Offset:]
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}
func (s *stubRuns) SetRunPullRequestURL(_ context.Context, id uuid.UUID, url string) (*run.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[id]
	if r == nil {
		return nil, run.ErrNotFound
	}
	u := url
	r.PullRequestURL = &u
	return r, nil
}
func (s *stubRuns) CreateStage(context.Context, run.CreateStageParams) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (s *stubRuns) GetStage(context.Context, uuid.UUID) (*run.Stage, error) {
	return nil, errors.New("not used")
}

// stubGitHub records DispatchWorkflow + EnableAutoMerge +
// CreatePullRequest calls without making network requests.
type stubGitHub struct {
	mu             sync.Mutex
	calls          []dispatchCall
	dispatchErr    error
	autoMergeCalls []autoMergeCall
	autoMergeErr   error

	createPRCalls []createPRCall
	// createPRErr, when set, is returned from CreatePullRequest. Set
	// to forge.ErrPullRequestExists to exercise the lost-race
	// recovery path.
	createPRErr error
	// createPRURL is the html_url CreatePullRequest returns on success
	// (defaults to a canned URL when empty).
	createPRURL string
	// listByHeadResult is what ListOpenPullRequestsByHead returns (the
	// pre-create adopt lookup and the recovery lookup). listByHeadErr forces
	// an error from it. listByHeadSeq, when non-empty, programs per-call
	// results consumed in order (the pre-create list first, then the
	// ErrPullRequestExists recovery list, #4110); once exhausted, calls fall
	// back to listByHeadResult.
	listByHeadResult []forge.PullRequest
	listByHeadSeq    [][]forge.PullRequest
	listByHeadErr    error
	listByHeadCalls  int

	// Fan-in (#1142) recording + programming. branchSHAs maps an existing
	// branch to its tip sha (absence => GetBranchSHA reports not-found).
	branchSHAs      map[string]string
	getBranchSHAErr error
	// branchSHAErrByBranch programs a per-branch GetBranchSHA error, so a
	// test can fail ONE probe (the #4079 slice-head probe) while the base
	// and consolidated reads still resolve.
	branchSHAErrByBranch map[string]error
	// getBranchSHACalls records every branch GetBranchSHA was asked about,
	// so a test can assert the fan-in base it read (#4660).
	getBranchSHACalls []string
	createRefErr      error
	createRefCalls    []createRefCall
	// mergeErrByHead programs a per-head-branch MergeBranch error (e.g.
	// forge.ErrMergeConflict on a specific slice branch).
	mergeErrByHead map[string]error
	// mergeEmptyByHead programs a per-head-branch 204 (already-merged) no-op:
	// MergeBranch returns ("", nil), modeling a re-entrant pass whose slices
	// were already merged on a prior pass (#1806).
	mergeEmptyByHead map[string]bool
	mergeCalls       []mergeBranchCall
}

type createRefCall struct {
	Branch string
	SHA    string
}

type mergeBranchCall struct {
	Base string
	Head string
	Msg  string
}

type createPRCall struct {
	Scope forge.CredentialScope
	Repo  forge.RepoRef
	Head  string
	Base  string
	Title string
	Body  string
}

type dispatchCall struct {
	Scope        forge.CredentialScope
	Repo         forge.RepoRef
	WorkflowFile string
	Ref          string
	Inputs       githubclient.DispatchInputs
}

type autoMergeCall struct {
	Scope    forge.CredentialScope
	Repo     forge.RepoRef
	PRNumber int
	Method   forge.MergeMethod
}

func (g *stubGitHub) DispatchWorkflow(_ context.Context, scope forge.CredentialScope,
	repo forge.RepoRef, file, ref string, inputs githubclient.DispatchInputs) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dispatchErr != nil {
		return g.dispatchErr
	}
	g.calls = append(g.calls, dispatchCall{
		Scope: scope, Repo: repo,
		WorkflowFile: file, Ref: ref, Inputs: inputs,
	})
	return nil
}

func (g *stubGitHub) EnableAutoMerge(_ context.Context, scope forge.CredentialScope,
	repo forge.RepoRef, prNumber int, method forge.MergeMethod) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.autoMergeErr != nil {
		return g.autoMergeErr
	}
	g.autoMergeCalls = append(g.autoMergeCalls, autoMergeCall{
		Scope: scope, Repo: repo,
		PRNumber: prNumber, Method: method,
	})
	return nil
}

func (g *stubGitHub) CreatePullRequest(_ context.Context, scope forge.CredentialScope,
	repo forge.RepoRef, head, base, title, body string) (*forge.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.createPRCalls = append(g.createPRCalls, createPRCall{
		Scope: scope, Repo: repo,
		Head: head, Base: base, Title: title, Body: body,
	})
	if g.createPRErr != nil {
		return nil, g.createPRErr
	}
	url := g.createPRURL
	if url == "" {
		url = "https://github.com/" + repo.Owner + "/" + repo.Name + "/pull/777"
	}
	return &forge.PullRequest{Number: 777, HTMLURL: url, State: "open"}, nil
}

func (g *stubGitHub) ListOpenPullRequestsByHead(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, _, _ string) ([]forge.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listByHeadCalls++
	if g.listByHeadErr != nil {
		return nil, g.listByHeadErr
	}
	if len(g.listByHeadSeq) > 0 {
		next := g.listByHeadSeq[0]
		g.listByHeadSeq = g.listByHeadSeq[1:]
		return next, nil
	}
	return g.listByHeadResult, nil
}

func (g *stubGitHub) GetBranchSHA(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, branch string) (string, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.getBranchSHACalls = append(g.getBranchSHACalls, branch)
	if g.getBranchSHAErr != nil {
		return "", false, g.getBranchSHAErr
	}
	if err, ok := g.branchSHAErrByBranch[branch]; ok {
		return "", false, err
	}
	sha, ok := g.branchSHAs[branch]
	if !ok {
		return "", false, nil
	}
	return sha, true, nil
}

func (g *stubGitHub) CreateRef(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, branch, sha string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.createRefCalls = append(g.createRefCalls, createRefCall{Branch: branch, SHA: sha})
	if g.createRefErr != nil {
		return g.createRefErr
	}
	if g.branchSHAs == nil {
		g.branchSHAs = map[string]string{}
	}
	g.branchSHAs[branch] = sha
	return nil
}

func (g *stubGitHub) MergeBranch(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, base, head, msg string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mergeCalls = append(g.mergeCalls, mergeBranchCall{Base: base, Head: head, Msg: msg})
	if err, ok := g.mergeErrByHead[head]; ok {
		return "", err
	}
	// A 204 already-merged no-op returns an empty SHA (#1806 re-entrant pass).
	if g.mergeEmptyByHead[head] {
		return "", nil
	}
	// Deterministic per-head merge commit SHA so tests can assert the
	// slices_integrated integration_commit_shas payload (#1459).
	return "mergesha-" + head, nil
}

func newOrchestrator(t *testing.T) (*Orchestrator, *stubRuns, *stubGitHub) {
	t.Helper()
	rs := newStubRuns()
	gh := &stubGitHub{}
	return &Orchestrator{Runs: rs, GitHub: gh}, rs, gh
}

func int64Ptr(v int64) *int64 { return &v }

func TestAdvance_DispatchesNextAgentStage(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
	})

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched", out)
	}

	// Stage 1 (implement) should now be dispatched.
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("stage[1].State = %q, want dispatched", stages[1].State)
	}
	// Stage 2 (review) should still be pending — we only advance one.
	if stages[2].State != run.StageStatePending {
		t.Errorf("stage[2].State = %q, want pending", stages[2].State)
	}

	// workflow_dispatch fired once.
	if len(gh.calls) != 1 {
		t.Fatalf("dispatch calls = %d, want 1", len(gh.calls))
	}
	call := gh.calls[0]
	if call.Scope != forge.FromGitHubInstallationID(42) {
		t.Errorf("installation_id scope = %v, want scope for 42", call.Scope)
	}
	if call.Repo.Owner != "x" || call.Repo.Name != "y" {
		t.Errorf("repo = %+v", call.Repo)
	}
	if call.Inputs["run_id"] != r.ID.String() {
		t.Errorf("inputs.run_id = %q", call.Inputs["run_id"])
	}
	// #1227: a non-decomposed run carries no parent_run_id, so the customer
	// workflow's concurrency group falls back to a per-run unique key and never
	// serializes.
	if got, ok := call.Inputs["parent_run_id"]; ok {
		t.Errorf("non-decomposed run set parent_run_id=%q, want it absent", got)
	}
	if call.Inputs["stage_id"] != stages[1].ID.String() {
		t.Errorf("inputs.stage_id = %q", call.Inputs["stage_id"])
	}
}

// TestAdvance_LocalLockedRun_ParksAwaitingHostDispatch asserts the #1912 park:
// a run already LOCKED to runner_kind=local parks its agent stage at
// awaiting_host_dispatch (the backend cannot spawn the host-local runner per
// ADR-024) instead of the pre-split 'dispatched', and must NOT fire a
// github_actions workflow_dispatch. The stage still advances (OutcomeDispatched);
// the spawn marker endpoint (or an MCP spawn verb) later flips it to dispatched.
func TestAdvance_LocalLockedRun_ParksAwaitingHostDispatch(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	// Lock the run to the local channel.
	r.RunnerKind = run.RunnerKindLocal
	r.RunnerKindResolved = true

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched (the stage still advances)", out)
	}
	if stages[1].State != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage[1].State = %q, want awaiting_host_dispatch (the #1912 local park)", stages[1].State)
	}
	// The local lock must suppress the github_actions workflow_dispatch.
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired for a local-locked run: %d", len(gh.calls))
	}
}

func TestAdvanceRetriedStage_ReportsOnlyRequestedDispatch(t *testing.T) {
	for _, tc := range []struct {
		name              string
		local             bool
		requestOtherStage bool
		want              run.StageState
	}{
		{"host park", true, false, run.StageStateAwaitingHostDispatch},
		{"hosted dispatch", false, false, run.StageStateDispatched},
		{"walk advanced another stage", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, repo, _ := newOrchestrator(t)
			row, stages := repo.seed(t, "x/y", int64Ptr(42), []stageSeed{
				{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
				{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
			})
			if tc.local {
				row.RunnerKind, row.RunnerKindResolved = run.RunnerKindLocal, true
			}
			requested := stages[0].ID
			if tc.requestOtherStage {
				requested = stages[1].ID
			}
			state, err := o.AdvanceRetriedStage(t.Context(), row.ID, requested)
			if err != nil || state != tc.want {
				t.Fatalf("disposition = %q, %v; want %q", state, err, tc.want)
			}
		})
	}
}

// TestAdvance_LocalUnresolvedRun_DispatchesNotParked is the negative control for
// the #1912 park: an UN-resolved run (RunnerKindResolved == false) is NOT parked
// even if its RunnerKind string happens to read local — the park engages only on
// the LOCKED state, matching the runnerbackend.Resolver's own locked-local
// posture. The stage takes the normal dispatched path (the github_actions
// backend's TriggerStage fires because the run has no lock).
func TestAdvance_LocalUnresolvedRun_DispatchesNotParked(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	r.RunnerKind = run.RunnerKindLocal
	r.RunnerKindResolved = false

	if _, err := o.Advance(context.Background(), r.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("stage[1].State = %q, want dispatched (un-resolved run is not parked)", stages[1].State)
	}
	// Un-resolved run auto-resolves on first dispatch (#1346) → the dispatch fires.
	if len(gh.calls) != 1 {
		t.Errorf("workflow_dispatch calls = %d, want 1 for an un-resolved run", len(gh.calls))
	}
}

// TestAdvance_GitHubActionsLockedRun_StillFires is the negative control for the
// #1355 Actions-direction guard: a run LOCKED to runner_kind=github_actions
// fires the workflow_dispatch normally (the guard engages only on the local
// lock). The default-seeded un-resolved case is covered by
// TestAdvance_DispatchesNextAgentStage.
func TestAdvance_GitHubActionsLockedRun_StillFires(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	r.RunnerKind = run.RunnerKindGitHubActions
	r.RunnerKindResolved = true

	if _, err := o.Advance(context.Background(), r.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Errorf("workflow_dispatch calls = %d, want 1 for a github_actions-locked run", len(gh.calls))
	}
}

// seedDecomposedChild seeds a decomposition child run (DecomposedFrom set, one
// pending implement stage) with the given inherited runner-kind fields, for the
// per-branch resolver tests (#1980). The parent is NOT seeded here — each test
// controls whether the parent exists / is resolved to exercise the
// runnerbackend.Resolver's fail-toward-recoverable arms.
func seedDecomposedChild(t *testing.T, rs *stubRuns, installationID *int64, decomposedFrom uuid.UUID, kind string, resolved bool) (*run.Run, *run.Stage) {
	t.Helper()
	child, stages := rs.seed(t, "x/y", installationID, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	df := decomposedFrom
	child.DecomposedFrom = &df
	child.RunnerKind = kind
	child.RunnerKindResolved = resolved
	return child, stages[0]
}

// TestAdvance_DecomposedChild_GitHubActionsParent_StillFires pins the resolver's
// inherited-non-local branch: an un-resolved decomposed child whose inherited
// kind is NOT local never enters the local-park arm — it walks pending→dispatched
// and fires its workflow_dispatch byte-identically (the unchanged E24.5 path).
// The resolver short-circuits on the kind, so the parent is never even read.
func TestAdvance_DecomposedChild_GitHubActionsParent_StillFires(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	child, stage := seedDecomposedChild(t, rs, int64Ptr(42), uuid.New(), run.RunnerKindGitHubActions, false)

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if stage.State != run.StageStateDispatched {
		t.Errorf("child stage state = %q, want dispatched (github_actions child unchanged)", stage.State)
	}
	if len(gh.calls) != 1 {
		t.Errorf("workflow_dispatch calls = %d, want 1 for a github_actions child", len(gh.calls))
	}
}

// TestAdvance_DecomposedChild_ParentReadError_ParksRecoverable pins
// resolver branch (d) fail-toward-recoverable: an un-resolved local-kind
// child whose parent GetRun fails (the parent row is absent) parks at
// awaiting_host_dispatch and fires ZERO workflow_dispatch — a wrong park costs
// one host-dispatch verb, a wrong fire is an unrecoverable side effect.
func TestAdvance_DecomposedChild_ParentReadError_ParksRecoverable(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	// The parent id points at a run that was never seeded → GetRun returns
	// ErrNotFound. (rs.getRunErr is deliberately NOT used: it would also fail
	// the child's own GetRun in Advance.)
	child, stage := seedDecomposedChild(t, rs, int64Ptr(42), uuid.New(), run.RunnerKindLocal, false)

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if stage.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("child stage state = %q, want awaiting_host_dispatch (fail-toward-recoverable)", stage.State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired for a parent-read-error local child: %d calls", len(gh.calls))
	}
}

// TestAdvance_DecomposedChild_ParentUnresolved_ParksRecoverable pins
// resolver branch (d) parent-unresolved: an un-resolved local-kind child
// whose parent is itself un-resolved parks toward the recoverable state (the
// inherited local hint is the best signal available).
func TestAdvance_DecomposedChild_ParentUnresolved_ParksRecoverable(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	parent, _ := rs.seed(t, "x/y", int64Ptr(42), nil)
	parent.RunnerKind = run.RunnerKindLocal
	parent.RunnerKindResolved = false
	child, stage := seedDecomposedChild(t, rs, int64Ptr(42), parent.ID, run.RunnerKindLocal, false)

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if stage.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("child stage state = %q, want awaiting_host_dispatch (parent unresolved → park)", stage.State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired for an unresolved-parent local child: %d calls", len(gh.calls))
	}
}

// TestAdvance_DecomposedChild_ParentResolvedLocal_Parks pins the resolver
// branch (d) authoritative-park: an un-resolved local-kind child whose parent is
// RESOLVED local parks at awaiting_host_dispatch — the #1980 dogfood shape.
func TestAdvance_DecomposedChild_ParentResolvedLocal_Parks(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	parent, _ := rs.seed(t, "x/y", int64Ptr(42), nil)
	parent.RunnerKind = run.RunnerKindLocal
	parent.RunnerKindResolved = true
	child, stage := seedDecomposedChild(t, rs, int64Ptr(42), parent.ID, run.RunnerKindLocal, false)

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if stage.State != run.StageStateAwaitingHostDispatch {
		t.Errorf("child stage state = %q, want awaiting_host_dispatch (parent resolved local → park)", stage.State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired for a resolved-local-parent child: %d calls", len(gh.calls))
	}
}

// TestAdvance_DecomposedChild_ParentResolvedNonLocal_Fires pins the resolver
// branch (d) superseded-hint: an un-resolved child carrying a STALE local kind
// whose parent is RESOLVED non-local (github_actions) falls through to dispatched
// + workflow_dispatch — the parent lock is authoritative over the inherited hint.
func TestAdvance_DecomposedChild_ParentResolvedNonLocal_Fires(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	parent, _ := rs.seed(t, "x/y", int64Ptr(42), nil)
	parent.RunnerKind = run.RunnerKindGitHubActions
	parent.RunnerKindResolved = true
	child, stage := seedDecomposedChild(t, rs, int64Ptr(42), parent.ID, run.RunnerKindLocal, false)

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if stage.State != run.StageStateDispatched {
		t.Errorf("child stage state = %q, want dispatched (parent lock supersedes stale local hint)", stage.State)
	}
	if len(gh.calls) != 1 {
		t.Errorf("workflow_dispatch calls = %d, want 1 (parent locked github_actions)", len(gh.calls))
	}
}

func TestAdvance_HumanStage_TransitionsToAwaitingApproval(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	_, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
	})
	out, err := o.Advance(context.Background(), stages[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q", out)
	}
	if stages[1].State != run.StageStateAwaitingApproval {
		t.Errorf("human stage state = %q, want awaiting_approval", stages[1].State)
	}
	// Human stages don't fire workflow_dispatch.
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired for human stage: %d", len(gh.calls))
	}
}

// TestAdvance_DeployStage_ParksPreExecution asserts the ADR-038 / #1384
// pre-execution park: a pending deploy stage transitions to
// awaiting_deploy_approval and fires ZERO workflow_dispatch — nothing ships
// before the operator approves the deploy intent at the gate. The deploy
// stage is seeded with an AGENT executor to prove the deploy guard short-
// circuits the dispatch path that an agent stage would otherwise take.
func TestAdvance_DeployStage_ParksPreExecution(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	_, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeDeploy, ExecutorKind: run.ExecutorAgent, ExecutorRef: "deploy", State: run.StageStatePending},
	})
	out, err := o.Advance(context.Background(), stages[0].RunID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched (advanced to the deploy gate)", out)
	}
	if stages[1].State != run.StageStateAwaitingDeployApproval {
		t.Errorf("deploy stage state = %q, want awaiting_deploy_approval", stages[1].State)
	}
	// Nothing ships pre-gate: no workflow_dispatch fired.
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired for a parked deploy stage: %d", len(gh.calls))
	}

	// Idempotent: a re-entrant Advance is a no-op (the deploy stage is now
	// settled at the gate, not pending), still firing zero dispatch.
	out2, err := o.Advance(context.Background(), stages[0].RunID)
	if err != nil {
		t.Fatalf("re-entrant Advance: %v", err)
	}
	if out2 != OutcomeNoOp {
		t.Errorf("re-entrant Outcome = %q, want noop", out2)
	}
	if stages[1].State != run.StageStateAwaitingDeployApproval {
		t.Errorf("deploy stage state after re-entry = %q, want awaiting_deploy_approval", stages[1].State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired on re-entry: %d", len(gh.calls))
	}
}

func TestAdvance_AutoMergeStage_QueuesAndSucceeds(t *testing.T) {
	// routine_change canonical case (#255 / ADR-017): the review
	// stage carries a check-only gate. Advance must queue
	// gh pr merge --auto rather than fire workflow_dispatch, then
	// transition the stage straight to succeeded — Fishhawk's role
	// is done; GitHub owns the merge.
	o, rs, gh := newOrchestrator(t)
	r, stages := rs.seed(t, "kuhlman-labs/example", int64Ptr(99), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	stages[1].Gate = &run.Gate{Kind: run.GateKindCheck}
	prURL := "https://github.com/kuhlman-labs/example/pull/42"
	r.PullRequestURL = &prURL

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched", out)
	}
	if stages[1].State != run.StageStateSucceeded {
		t.Errorf("review stage state = %q, want succeeded", stages[1].State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("workflow_dispatch fired for auto-merge stage: %d", len(gh.calls))
	}
	if len(gh.autoMergeCalls) != 1 {
		t.Fatalf("auto-merge calls = %d, want 1", len(gh.autoMergeCalls))
	}
	got := gh.autoMergeCalls[0]
	if got.PRNumber != 42 || got.Scope != forge.FromGitHubInstallationID(99) || got.Method != forge.MergeMethodSquash {
		t.Errorf("auto-merge call = %+v", got)
	}
	if got.Repo.Owner != "kuhlman-labs" || got.Repo.Name != "example" {
		t.Errorf("repo = %+v", got.Repo)
	}
}

func TestAdvance_AutoMergeStage_FailureLeavesStageDispatched(t *testing.T) {
	// Best-effort: a GitHub-side rejection (auto-merge disabled on
	// the repo, branch protection misconfigured, etc.) leaves the
	// stage in dispatched and surfaces the error. Re-running
	// Advance retries — same idempotency posture as workflow_dispatch.
	o, rs, gh := newOrchestrator(t)
	r, stages := rs.seed(t, "kuhlman-labs/example", int64Ptr(99), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	stages[1].Gate = &run.Gate{Kind: run.GateKindCheck}
	prURL := "https://github.com/kuhlman-labs/example/pull/42"
	r.PullRequestURL = &prURL
	gh.autoMergeErr = errors.New("auto-merge not enabled on this repo")

	if _, err := o.Advance(context.Background(), r.ID); err == nil {
		t.Fatal("Advance returned nil err; want error from auto-merge enable")
	}
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched (not transitioned past)", stages[1].State)
	}
}

type stubAutoMergeHold struct {
	err   error
	asked uuid.UUID
}

func (h *stubAutoMergeHold) AutoMergeHeld(_ context.Context, r *run.Run) error {
	h.asked = r.ID
	return h.err
}

// TestAdvance_AutoMergeStage_Held pins the #5444 hook: a hold stops the forge
// call and leaves the stage dispatched, as a failed forge call does; no hold
// changes nothing.
func TestAdvance_AutoMergeStage_Held(t *testing.T) {
	for _, held := range []error{errors.New("published by another run"), nil} {
		o, rs, gh := newOrchestrator(t)
		hold := &stubAutoMergeHold{err: held}
		o.AutoMergeHold = hold
		r, stages := seedAutoMergeRun(t, rs, mmSpecDoc(""), nil)
		_, err := o.Advance(context.Background(), r.ID)
		if hold.asked != r.ID {
			t.Fatal("the hold was not asked")
		}
		if held != nil {
			if !errors.Is(err, held) || len(gh.autoMergeCalls) != 0 || stages[1].State != run.StageStateDispatched {
				t.Fatalf("held: err=%v calls=%d state=%s", err, len(gh.autoMergeCalls), stages[1].State)
			}
		} else if err != nil || len(gh.autoMergeCalls) != 1 {
			t.Fatalf("not held: err=%v calls=%d", err, len(gh.autoMergeCalls))
		}
	}
}

// mmSpecDoc is a minimal non-Fishhawk workflow-v2 admission spec; a non-empty
// decl is appended as the top-level merge_method declaration (E93.2 / #4658).
func mmSpecDoc(decl string) []byte {
	doc := `version: "2"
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
        produces:
          - artifact: pull_request
`
	if decl != "" {
		doc += "merge_method: " + decl + "\n"
	}
	return []byte(doc)
}

// seedAutoMergeRun seeds an implement-succeeded run whose review stage carries
// the check-only gate that routes Advance to the auto-merge path.
func seedAutoMergeRun(t *testing.T, rs *stubRuns, specBytes []byte, installationRef *string) (*run.Run, []*run.Stage) {
	t.Helper()
	r, stages := rs.seed(t, "acme/widgets", int64Ptr(99), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	stages[1].Gate = &run.Gate{Kind: run.GateKindCheck}
	prURL := "https://github.com/acme/widgets/pull/42"
	r.PullRequestURL = &prURL
	r.WorkflowSpec = specBytes
	r.InstallationRef = installationRef
	return r, stages
}

// TestAdvance_AutoMergeStage_MergeMethod pins the orchestrator's auto-merge
// method (E93.2 / #4658): the run's cached admission spec decides it, absent =
// squash.
func TestAdvance_AutoMergeStage_MergeMethod(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec []byte
		want forge.MergeMethod
	}{
		{"declared merge", mmSpecDoc("merge"), forge.MergeMethodMerge},
		{"declared rebase on github", mmSpecDoc("rebase"), forge.MergeMethodRebase},
		{"no declaration", mmSpecDoc(""), forge.MergeMethodSquash},
		{"no cached spec", nil, forge.MergeMethodSquash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, rs, gh := newOrchestrator(t)
			r, _ := seedAutoMergeRun(t, rs, tc.spec, nil)
			if _, err := o.Advance(context.Background(), r.ID); err != nil {
				t.Fatalf("Advance: %v", err)
			}
			if len(gh.autoMergeCalls) != 1 || gh.autoMergeCalls[0].Method != tc.want {
				t.Fatalf("auto-merge calls = %+v, want one with Method %s", gh.autoMergeCalls, tc.want)
			}
		})
	}
}

// TestAdvance_AutoMergeStage_MergeMethodRefusedBeforeCall pins the two
// pre-call refusals: an unparseable admission spec, and the STATIC forge-family
// refusal (gitlab x rebase). Both error with ZERO auto-merge calls and leave
// the stage dispatched. The gitlab case carries a GitHub InstallationID AND
// InstallationRef gitlab:7 — an artificial shape that isolates the control: a
// production GitLab run carries no GitHub installation and is skipped before
// the call, which would mask the static check.
func TestAdvance_AutoMergeStage_MergeMethodRefusedBeforeCall(t *testing.T) {
	gitlabRef := "gitlab:7"
	for _, tc := range []struct {
		name   string
		spec   []byte
		ref    *string
		wantIs error
	}{
		{"unparseable spec", []byte("version: [\n"), nil, nil},
		{"gitlab x rebase", mmSpecDoc("rebase"), &gitlabRef, forge.ErrMergeMethodUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, rs, gh := newOrchestrator(t)
			r, stages := seedAutoMergeRun(t, rs, tc.spec, tc.ref)
			_, err := o.Advance(context.Background(), r.ID)
			if err == nil {
				t.Fatal("Advance err = nil, want a pre-call refusal")
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("err = %v, want errors.Is %v", err, tc.wantIs)
			}
			if len(gh.autoMergeCalls) != 0 {
				t.Errorf("auto-merge calls = %+v, want none (refused before the call)", gh.autoMergeCalls)
			}
			if stages[1].State != run.StageStateDispatched {
				t.Errorf("stage state = %q, want dispatched", stages[1].State)
			}
		})
	}
	// Positive control for the static row: gitlab x merge reaches the call.
	o, rs, gh := newOrchestrator(t)
	r, _ := seedAutoMergeRun(t, rs, mmSpecDoc("merge"), &gitlabRef)
	if _, err := o.Advance(context.Background(), r.ID); err != nil {
		t.Fatalf("gitlab x merge: Advance: %v", err)
	}
	if len(gh.autoMergeCalls) != 1 || gh.autoMergeCalls[0].Method != forge.MergeMethodMerge {
		t.Errorf("gitlab x merge: auto-merge calls = %+v, want one MERGE", gh.autoMergeCalls)
	}
}

func TestAdvance_AutoMergeStage_MissingPRURL_Errors(t *testing.T) {
	// The implement stage's PR artifact upload backfills
	// runs.pull_request_url (#216). When that hasn't happened yet
	// the orchestrator has no PR number to call against — surface
	// the gap as an error rather than calling enable-auto-merge with
	// a zero number.
	o, rs, gh := newOrchestrator(t)
	r, stages := rs.seed(t, "kuhlman-labs/example", int64Ptr(99), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	stages[1].Gate = &run.Gate{Kind: run.GateKindCheck}
	// PullRequestURL deliberately nil.

	if _, err := o.Advance(context.Background(), r.ID); err == nil {
		t.Fatal("Advance returned nil err; want missing-pr-url error")
	}
	if len(gh.autoMergeCalls) != 0 {
		t.Errorf("auto-merge fired without a PR url: %+v", gh.autoMergeCalls)
	}
}

func TestPullRequestNumberFromURL(t *testing.T) {
	cases := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"https://github.com/x/y/pull/42", 42, false},
		{"https://github.com/x/y/pull/1", 1, false},
		{"https://github.com/x/y/pull/123/files", 123, false},
		{"https://github.com/x/y/pull/456?diff=split", 456, false},
		{"https://github.com/x/y/issues/42", 0, true},
		{"https://github.com/x/y/pull/abc", 0, true},
		{"https://github.com/x/y/pull/0", 0, true},
		{"", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := pullRequestNumberFromURL(tc.in)
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestAdvance_AllStagesTerminal_TransitionsRun(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
	})
	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q, want run_completed", out)
	}
	if rs.runs[r.ID].State != run.StateSucceeded {
		t.Errorf("run state = %q, want succeeded", rs.runs[r.ID].State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("dispatch fired when no next stage: %d", len(gh.calls))
	}
}

func TestAdvance_GatedStageNoPending_NoOp(t *testing.T) {
	// #968: the exact incident shape — nothing pending, but the review
	// gate is still open at awaiting_approval. Advance must NOT route to
	// completeRun (which stamped run 68e13183 succeeded with its gate
	// open); it no-ops and the run stays running at the gate.
	o, rs, gh := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateAwaitingApproval},
	})

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeNoOp {
		t.Errorf("Outcome = %q, want noop", out)
	}
	if rs.runs[r.ID].State != run.StateRunning {
		t.Errorf("run state = %q, want running (gate still open)", rs.runs[r.ID].State)
	}
	if len(rs.runTransitions) != 0 {
		t.Errorf("run transitions = %d, want 0", len(rs.runTransitions))
	}
	if len(gh.calls) != 0 {
		t.Errorf("dispatch fired with nothing pending: %d", len(gh.calls))
	}
}

func TestAdvance_AwaitingChildrenNoPending_NoOp(t *testing.T) {
	// #968: same invariant for a decomposed parent parked at
	// awaiting_children — non-terminal but not pending must hold the run
	// open, not complete it.
	o, rs, gh := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingChildren},
	})

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeNoOp {
		t.Errorf("Outcome = %q, want noop", out)
	}
	if rs.runs[r.ID].State != run.StateRunning {
		t.Errorf("run state = %q, want running (children still settling)", rs.runs[r.ID].State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("dispatch fired with nothing pending: %d", len(gh.calls))
	}
}

func TestCompleteRun_RefusesSucceededWithNonTerminalStage(t *testing.T) {
	// #968 belt-and-suspenders: completeRun itself refuses to stamp a run
	// succeeded while any stage is non-terminal, covering every caller.
	o, rs, _ := newOrchestrator(t)
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateAwaitingApproval},
	})

	out, err := o.completeRun(context.Background(), r, stages)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeNoOp {
		t.Errorf("Outcome = %q, want noop", out)
	}
	if rs.runs[r.ID].State != run.StateRunning {
		t.Errorf("run state = %q, want running", rs.runs[r.ID].State)
	}
}

// recordingRunCancelledObserver is a RunCancelledObserver fake that records
// every OnRunCancelled call (#3389).
type recordingRunCancelledObserver struct {
	mu    sync.Mutex
	calls []struct {
		runID  uuid.UUID
		source string
		// observedState is the run's state AT NOTIFICATION TIME, read via
		// stateAt — so a test can pin that completeRun notifies AFTER its
		// TransitionRun, not before (#3439 reviewer note). Zero when stateAt
		// is nil.
		observedState run.State
	}
	// stateAt, when set, reads the run's current state; the test wires it to
	// the store under rs.mu.
	stateAt func(uuid.UUID) run.State
}

func (o *recordingRunCancelledObserver) OnRunCancelled(_ context.Context, runID uuid.UUID, source string) {
	var observed run.State
	if o.stateAt != nil {
		observed = o.stateAt(runID)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, struct {
		runID         uuid.UUID
		source        string
		observedState run.State
	}{runID, source, observed})
}

// TestCompleteRun_Cancelled_NotifiesRunCancelledObserver pins the #3389
// observer seam: when completeRun resolves a run to `cancelled` (a cancelled
// stage — the PR-closed-without-merge path) the wired RunCancelledObserver
// receives (runID, "stage_cancelled") exactly once, AFTER the run state is
// cancelled — the observer snapshots the run's state at notification time and
// must see `cancelled`, because the cancel-sink drop writer behind the seam
// keys on the absorbing cancelled state. Counterfactual (D): deleting the
// o.RunCancelled.OnRunCancelled call in completeRun leaves zero calls;
// hoisting it ABOVE TransitionRun makes observedState `running`.
func TestCompleteRun_Cancelled_NotifiesRunCancelledObserver(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	obs := &recordingRunCancelledObserver{}
	obs.stateAt = func(id uuid.UUID) run.State {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		return rs.runs[id].State
	}
	o.RunCancelled = obs
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateCancelled},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
	})

	out, err := o.completeRun(context.Background(), r, stages)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q, want run_completed", out)
	}
	if got := rs.runs[r.ID].State; got != run.StateCancelled {
		t.Fatalf("run state = %q, want cancelled", got)
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.calls) != 1 {
		t.Fatalf("OnRunCancelled calls = %d, want exactly 1", len(obs.calls))
	}
	if obs.calls[0].runID != r.ID || obs.calls[0].source != "stage_cancelled" {
		t.Errorf("OnRunCancelled(%s, %q), want (%s, stage_cancelled)", obs.calls[0].runID, obs.calls[0].source, r.ID)
	}
	if obs.calls[0].observedState != run.StateCancelled {
		t.Errorf("run state at notification time = %q, want cancelled (the observer must fire AFTER TransitionRun)", obs.calls[0].observedState)
	}
}

// TestCompleteRun_FailedOrSucceeded_DoesNotNotifyObserver: the observer fires
// ONLY on the cancelled resolution. `failed` is not absorbing (a revive can
// re-run the acceptance stage and persist the retirement), so notifying on it
// would be a false report; `succeeded` dropped nothing.
func TestCompleteRun_FailedOrSucceeded_DoesNotNotifyObserver(t *testing.T) {
	for _, tc := range []struct {
		name  string
		final run.StageState
		want  run.State
	}{
		{"failed", run.StageStateFailed, run.StateFailed},
		{"succeeded", run.StageStateSucceeded, run.StateSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, rs, _ := newOrchestrator(t)
			obs := &recordingRunCancelledObserver{}
			o.RunCancelled = obs
			r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
				{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
				{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: tc.final},
			})
			if _, err := o.completeRun(context.Background(), r, stages); err != nil {
				t.Fatal(err)
			}
			if got := rs.runs[r.ID].State; got != tc.want {
				t.Fatalf("run state = %q, want %q", got, tc.want)
			}
			obs.mu.Lock()
			defer obs.mu.Unlock()
			if len(obs.calls) != 0 {
				t.Errorf("OnRunCancelled calls = %d, want 0 on a %s resolution", len(obs.calls), tc.want)
			}
		})
	}
}

// TestCompleteRun_Cancelled_NilObserver_NoPanic: the CLI/dev posture leaves
// RunCancelled nil and a cancelled resolution must complete normally.
func TestCompleteRun_Cancelled_NilObserver_NoPanic(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	if o.RunCancelled != nil {
		t.Fatal("fixture must leave RunCancelled nil")
	}
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateCancelled},
	})
	out, err := o.completeRun(context.Background(), r, stages)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeRunCompleted || rs.runs[r.ID].State != run.StateCancelled {
		t.Errorf("outcome/state = %q/%q, want run_completed/cancelled", out, rs.runs[r.ID].State)
	}
}

// TestCompleteRun_CompletesAroundSupersededStage is the orchestrator half of
// the merge-supersede change (E64.2 / #3083). NOTHING in
// backend/internal/orchestrator/orchestrator.go is edited by that change: the
// #968 guard passes `superseded` for free because the state is TERMINAL, and
// the target computation special-cases only failed/cancelled, so a superseded
// stage leaves the target at `succeeded`. This test is the proof of both
// claims, and it goes RED if a future change drops superseded out of
// StageState.IsTerminal or teaches completeRun to treat it like cancelled.
func TestCompleteRun_CompletesAroundSupersededStage(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, State: run.StageStateSuperseded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateSucceeded},
	})

	out, err := o.completeRun(context.Background(), r, stages)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q, want run_completed", out)
	}
	// SUCCEEDED, not cancelled: superseded must not be folded into the
	// cancelled arm of the target computation. A run whose acceptance stage the
	// merge superseded still succeeded — that is the whole point of #3083.
	if got := rs.runs[r.ID].State; got != run.StateSucceeded {
		t.Errorf("run state = %q, want succeeded (superseded is terminal and is not a failure or a cancel)", got)
	}
}

// TestCompleteRun_RefusesAroundNonSupersededNonTerminalStage is THE PINNED
// INVARIANT (#3083, plan step 8b). The #968 guard must keep refusing a run that
// holds a genuinely non-terminal stage the merge did NOT supersede. This is the
// test that goes RED if a future change tries to derive completion from
// post_merge_observed and bypass the guard, or widens the merge-supersede pair
// table to a state-only allow-list that would sweep a running implement stage.
//
// The superseded sibling in the same run is deliberately present: it proves the
// refusal is driven by the RUNNING stage specifically, not by the guard having
// simply failed to learn about superseded at all.
func TestCompleteRun_RefusesAroundNonSupersededNonTerminalStage(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateRunning},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, State: run.StageStateSuperseded},
	})

	out, err := o.completeRun(context.Background(), r, stages)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeNoOp {
		t.Errorf("Outcome = %q, want noop: a run holding a RUNNING implement stage must not complete", out)
	}
	if got := rs.runs[r.ID].State; got != run.StateRunning {
		t.Errorf("run state = %q, want running (the #968 guard must still refuse)", got)
	}
	if len(rs.runTransitions) != 0 {
		t.Errorf("run transitions = %d, want 0 (nothing may be stamped)", len(rs.runTransitions))
	}
}

func TestAdvance_AnyStageFailed_RunFails(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateFailed},
	})
	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q", out)
	}
	if rs.runs[r.ID].State != run.StateFailed {
		t.Errorf("run state = %q, want failed", rs.runs[r.ID].State)
	}
}

func TestAdvance_TerminalRunIsNoOp(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
	})
	rs.runs[r.ID].State = run.StateSucceeded

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeNoOp {
		t.Errorf("Outcome = %q, want noop", out)
	}
	if len(gh.calls) != 0 {
		t.Errorf("dispatch on terminal run: %d", len(gh.calls))
	}
}

func TestAdvance_NoInstallationID_SkipsDispatchButTransitions(t *testing.T) {
	// trigger_source=cli runs don't have an installation_id.
	// Orchestrator should still transition the next agent stage
	// (so its state is observable) but skip the workflow_dispatch
	// firing.
	o, rs, gh := newOrchestrator(t)
	_, stages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
	})
	if _, err := o.Advance(context.Background(), stages[0].RunID); err != nil {
		t.Fatal(err)
	}
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched", stages[1].State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("dispatch fired without installation_id: %d", len(gh.calls))
	}
}

func TestAdvance_GitHubNil_SkipsDispatchButTransitions(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	o.GitHub = nil
	_, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
	})
	if _, err := o.Advance(context.Background(), stages[0].RunID); err != nil {
		t.Fatal(err)
	}
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched", stages[1].State)
	}
}

func TestAdvance_RunsNil_Errors(t *testing.T) {
	o := &Orchestrator{}
	_, err := o.Advance(context.Background(), uuid.New())
	if err == nil {
		t.Fatal("expected error on nil Runs")
	}
}

func TestAdvance_GetRunError(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	rs.getRunErr = errors.New("db down")
	_, err := o.Advance(context.Background(), uuid.New())
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestAdvance_ListStagesError(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), nil)
	rs.listStagesErr = errors.New("db down")
	_, err := o.Advance(context.Background(), r.ID)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestAdvance_TransitionStageError_Bubbles(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
	})
	rs.transitionErr = errors.New("state machine refusal")
	_, err := o.Advance(context.Background(), r.ID)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestAdvance_DispatchError_StageStillTransitioned(t *testing.T) {
	// If GitHub fails the workflow_dispatch call AFTER we've
	// already transitioned the stage to dispatched, surface the
	// error but the stage is now in dispatched. The runner can be
	// woken manually + a fresh Advance hits the idempotent path.
	o, rs, gh := newOrchestrator(t)
	gh.dispatchErr = errors.New("github 500")
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	out, err := o.Advance(context.Background(), r.ID)
	if err == nil {
		t.Fatal("expected dispatch error")
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched (state machine moved forward)", out)
	}
	if stages[0].State != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched", stages[0].State)
	}
}

func TestAdvance_BadRepo_DispatchSkipped(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	r, _ := rs.seed(t, "no-slash", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
	})
	_, err := o.Advance(context.Background(), r.ID)
	if err == nil {
		t.Fatal("expected error on malformed repo")
	}
	if len(gh.calls) != 0 {
		t.Errorf("dispatch with bad repo: %d", len(gh.calls))
	}
}

func TestParseRepo(t *testing.T) {
	cases := []struct {
		in    string
		ok    bool
		owner string
		name  string
	}{
		{"x/y", true, "x", "y"},
		{"kuhlman-labs/fishhawk", true, "kuhlman-labs", "fishhawk"},
		{"no-slash", false, "", ""},
		{"/y", false, "", ""},
		{"x/", false, "", ""},
		{"", false, "", ""},
	}
	for _, c := range cases {
		got, err := parseRepo(c.in)
		if c.ok != (err == nil) {
			t.Errorf("parseRepo(%q): err=%v, wantOK=%v", c.in, err, c.ok)
		}
		if c.ok && (got.Owner != c.owner || got.Name != c.name) {
			t.Errorf("parseRepo(%q) = %+v", c.in, got)
		}
	}
}

func TestAdvance_PendingRun_WalksToRunningBeforeProcessingStages(t *testing.T) {
	// Regression for the "runs stuck in pending" bug: every run
	// is created in StatePending, but the state machine rejects
	// pending → terminal directly. Without an explicit pending →
	// running step in Advance, completeRun fails and the run is
	// stuck forever.
	//
	// All-stages-succeeded path: Advance must walk pending →
	// running → succeeded.
	o, rs, _ := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
	})
	rs.runs[r.ID].State = run.StatePending // override the helper's default Running

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q, want run_completed", out)
	}
	if rs.runs[r.ID].State != run.StateSucceeded {
		t.Errorf("run state = %q, want succeeded (pending → running → succeeded)", rs.runs[r.ID].State)
	}
}

func TestAdvance_PendingRun_WithFailedStage_WalksToFailed(t *testing.T) {
	// The all-failures variant of the regression: a stage failed
	// while the run was still in pending. Advance must walk
	// pending → running → failed; without that, every run with a
	// failed stage stays stuck in pending too.
	o, rs, _ := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateFailed},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
	})
	rs.runs[r.ID].State = run.StatePending

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q, want run_completed", out)
	}
	if rs.runs[r.ID].State != run.StateFailed {
		t.Errorf("run state = %q, want failed (pending → running → failed)", rs.runs[r.ID].State)
	}
}

func TestAdvance_FailedStageBeforePending_DoesNotDispatchDownstream(t *testing.T) {
	// When stage 0 has failed and stage 1 is still pending, the
	// orchestrator must not dispatch stage 1 — its upstream
	// output never landed. The run completes as failed instead.
	// Without this short-circuit, a rejected gate or
	// constraint-violation failure on stage 0 would still fire
	// the implement stage's runner, wasting the run and leaving
	// the audit log telling two contradictory stories.
	o, rs, gh := newOrchestrator(t)
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateFailed},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending},
	})

	if _, err := o.Advance(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if rs.runs[r.ID].State != run.StateFailed {
		t.Errorf("run state = %q, want failed", rs.runs[r.ID].State)
	}
	if len(gh.calls) != 0 {
		t.Errorf("orchestrator dispatched a stage past the failure: %d calls", len(gh.calls))
	}
}

func TestCompleteRun_AllChildrenSucceed_AdvancesParent(t *testing.T) {
	// D4 inline hook: when the last child of a decomposed parent
	// completes successfully, completeRun should inline-advance the
	// parent's awaiting_children stage to succeeded and dispatch the
	// next parent stage (review). This avoids a sweeper round-trip.
	o, rs, _ := newOrchestrator(t)

	// Parent run: implement (awaiting_children) + review (pending).
	parentRun, parentStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingChildren},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStatePending},
	})

	// First child: already succeeded.
	child1, _ := rs.seed(t, "x/y", nil, nil)
	child1.DecomposedFrom = &parentRun.ID
	child1.State = run.StateSucceeded

	// Second child: still running, implement stage succeeded.
	// Calling Advance will complete it and trigger the inline hook.
	child2, _ := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
	})
	child2.DecomposedFrom = &parentRun.ID

	out, err := o.Advance(context.Background(), child2.ID)
	if err != nil {
		t.Fatalf("Advance(child2): %v", err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q, want run_completed", out)
	}

	// Parent's implement stage must be succeeded (transitioned from awaiting_children).
	if parentStages[0].State != run.StageStateSucceeded {
		t.Errorf("parent implement stage = %q, want succeeded", parentStages[0].State)
	}
	// Parent's review stage must have been dispatched (human → awaiting_approval).
	if parentStages[1].State != run.StageStateAwaitingApproval {
		t.Errorf("parent review stage = %q, want awaiting_approval", parentStages[1].State)
	}
	// Parent run stays running while the review gate is open.
	if rs.runs[parentRun.ID].State != run.StateRunning {
		t.Errorf("parent run state = %q, want running", rs.runs[parentRun.ID].State)
	}
}

// auditHasCategory reports whether the recordingAudit captured an
// AppendChained call for the given category.
func auditHasCategory(a *recordingAudit, category string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.appended {
		if p.Category == category {
			return true
		}
	}
	return false
}

// auditRunIDForCategory reports whether every AppendChained call of the given
// category was recorded on the given run's chain (RunID == want). Returns
// false if no such entry exists.
func auditRunIDForCategory(a *recordingAudit, category string, want uuid.UUID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	found := false
	for _, p := range a.appended {
		if p.Category != category {
			continue
		}
		found = true
		if p.RunID != want {
			return false
		}
	}
	return found
}

func TestCompleteRun_AllFailedChildrenRetryable_ParksParent(t *testing.T) {
	// #698: when a child fails with a retryable category, the
	// event-driven parent-resolution path must NOT resolve the parent
	// to failed-C; it parks the awaiting_children stage and emits a
	// one-time parent_awaiting_redrive audit so an operator can
	// re-drive without racing the sweeper.
	o, rs, _ := newOrchestrator(t)
	au := &recordingAudit{}
	o.Audit = au

	parentRun, parentStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingChildren},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStatePending},
	})

	// Child fails now with a retryable category-A implement failure. A
	// first-execution category-C child failure no longer terminates the
	// child — it parks the child itself (#4426,
	// TestAdvance_DecomposedChildImplementInfraFailure_ParentWaitsThenResumes)
	// — so category A is the retryable class that reaches this path.
	cat := run.FailureA
	reason := "agent crashed"
	child, childStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateRunning},
	})
	child.DecomposedFrom = &parentRun.ID
	childStages[0].State = run.StageStateFailed
	childStages[0].FailureCategory = &cat
	childStages[0].FailureReason = &reason

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance(child): %v", err)
	}

	// Parent's implement stage must remain parked in awaiting_children.
	if parentStages[0].State != run.StageStateAwaitingChildren {
		t.Errorf("parent implement stage = %q, want awaiting_children (parked)", parentStages[0].State)
	}
	// Parent run must stay running, not resolved to failed.
	if rs.runs[parentRun.ID].State != run.StateRunning {
		t.Errorf("parent run state = %q, want running (parked)", rs.runs[parentRun.ID].State)
	}
	if !auditHasCategory(au, "parent_awaiting_redrive") {
		t.Errorf("audit categories = %v, want a parent_awaiting_redrive entry", au.appended)
	}
}

func TestCompleteRun_FailedChildCategoryB_ParksParent(t *testing.T) {
	// #1081: a category-B child is now recoverable in decomposition
	// (re-driven in place via the recover path), so the event-driven
	// parent-resolution path parks the awaiting_children stage and emits
	// parent_awaiting_redrive rather than resolving to failed-C.
	o, rs, _ := newOrchestrator(t)
	au := &recordingAudit{}
	o.Audit = au

	parentRun, parentStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingChildren},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStatePending},
	})

	cat := run.FailureB
	reason := "scope violation"
	child, childStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateRunning},
	})
	child.DecomposedFrom = &parentRun.ID
	childStages[0].State = run.StageStateFailed
	childStages[0].FailureCategory = &cat
	childStages[0].FailureReason = &reason

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance(child): %v", err)
	}

	if parentStages[0].State != run.StageStateAwaitingChildren {
		t.Errorf("parent implement stage = %q, want awaiting_children (parked for recoverable B)", parentStages[0].State)
	}
	if rs.runs[parentRun.ID].State != run.StateRunning {
		t.Errorf("parent run state = %q, want running (parked)", rs.runs[parentRun.ID].State)
	}
	if !auditHasCategory(au, "parent_awaiting_redrive") {
		t.Errorf("audit categories = %v, want a parent_awaiting_redrive entry", au.appended)
	}
}

func TestCompleteRun_FailedChildNonRecoverable_ResolvesFailed(t *testing.T) {
	// A D-rejection child (approver said no) stays non-recoverable and
	// still resolves the parent to failed-C with no parking.
	o, rs, _ := newOrchestrator(t)
	pa := &parkAudit{recordingAudit: &recordingAudit{}}
	au := pa.recordingAudit
	o.Audit = pa

	parentRun, parentStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingChildren},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStatePending},
	})
	// The parent's plan_decomposed row marks it a decomposed parent, so its
	// fan-in category-C failure is not an infrastructure park (#4426).
	pa.seeded = []*audit.Entry{{Sequence: 1, RunID: &parentRun.ID, StageID: &parentStages[0].ID, Category: "plan_decomposed"}}

	cat := run.FailureD
	reason := "gate rejected by approver"
	child, childStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateRunning},
	})
	child.DecomposedFrom = &parentRun.ID
	childStages[0].State = run.StageStateFailed
	childStages[0].FailureCategory = &cat
	childStages[0].FailureReason = &reason

	if _, err := o.Advance(context.Background(), child.ID); err != nil {
		t.Fatalf("Advance(child): %v", err)
	}

	if parentStages[0].State != run.StageStateFailed {
		t.Errorf("parent implement stage = %q, want failed (D-rejection is non-recoverable)", parentStages[0].State)
	}
	if rs.runs[parentRun.ID].State != run.StateFailed {
		t.Errorf("parent run state = %q, want failed", rs.runs[parentRun.ID].State)
	}
	if auditHasCategory(au, "parent_awaiting_redrive") {
		t.Errorf("parent_awaiting_redrive emitted for non-recoverable D-rejection child: %v", au.appended)
	}
}

func TestCompleteRun_OneChildFails_AdvancesParentToFailed(t *testing.T) {
	// D4 inline hook: when any child failed, the parent's
	// awaiting_children stage must transition to failed (category C)
	// and the parent run must complete as failed.
	o, rs, _ := newOrchestrator(t)

	// Parent run: implement (awaiting_children) + review (pending).
	parentRun, parentStages := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingChildren},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStatePending},
	})

	// First child: already failed.
	child1, _ := rs.seed(t, "x/y", nil, nil)
	child1.DecomposedFrom = &parentRun.ID
	child1.State = run.StateFailed

	// Second child: succeeds now, triggering the inline hook.
	child2, _ := rs.seed(t, "x/y", nil, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
	})
	child2.DecomposedFrom = &parentRun.ID

	out, err := o.Advance(context.Background(), child2.ID)
	if err != nil {
		t.Fatalf("Advance(child2): %v", err)
	}
	if out != OutcomeRunCompleted {
		t.Errorf("Outcome = %q, want run_completed", out)
	}

	// Parent's implement stage must be failed.
	if parentStages[0].State != run.StageStateFailed {
		t.Errorf("parent implement stage = %q, want failed", parentStages[0].State)
	}
	// Parent run must be failed.
	if rs.runs[parentRun.ID].State != run.StateFailed {
		t.Errorf("parent run state = %q, want failed", rs.runs[parentRun.ID].State)
	}
}

// --- Consolidated decomposition PR (#714 / ADR-032) ---

// seedDecomposedParent seeds a decomposed parent (implement succeeded,
// review pending) plus one already-succeeded child, returning both so
// the test can drive Advance(parent) straight into the review gate.
func seedDecomposedParent(t *testing.T, rs *stubRuns, installationID *int64, reviewKind run.ExecutorKind) (*run.Run, []*run.Stage) {
	t.Helper()
	parent, stages := rs.seed(t, "kuhlman-labs/fishhawk", installationID, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: reviewKind, ExecutorRef: "human", State: run.StageStatePending},
	})
	child, _ := rs.seed(t, "kuhlman-labs/fishhawk", installationID, nil)
	child.DecomposedFrom = &parent.ID
	child.State = run.StateSucceeded
	return parent, stages
}

func TestBranchNames_NoDFConflict(t *testing.T) {
	// Contract assertion #1243: the slice-branch name MUST stay
	// byte-identical to the runner's childSliceBranch convention
	// (fishhawk/run-<first8>/slice-<n>), while the consolidated branch is
	// renamed to the non-nesting sibling fishhawk/run-<first8>-consolidated.
	// The two MUST NOT share a path prefix or git's ref store rejects the
	// create-ref with a directory/file (D/F) conflict — the 422 that broke
	// fan-in 100% in production. This catches a regression in the unit
	// suite, not only the Docker e2e.
	id := uuid.MustParse("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")

	// (i) consolidated branch is the -consolidated sibling.
	if got := consolidatedBranch(id); got != "fishhawk/run-aaaaaaaa-consolidated" {
		t.Errorf("consolidatedBranch = %q, want fishhawk/run-aaaaaaaa-consolidated", got)
	}

	// (i.a) The exported wrapper used by out-of-package consumers
	// (server.fixupBranchForRun, #1245) MUST emit the byte-identical name.
	// Locking the exported symbol + its output here means the wrapper cannot
	// be removed or renamed — or desync from the unexported formula — without
	// failing this unit suite.
	if got := ConsolidatedBranch(id); got != "fishhawk/run-aaaaaaaa-consolidated" {
		t.Errorf("ConsolidatedBranch = %q, want fishhawk/run-aaaaaaaa-consolidated", got)
	}

	// (ii) slice branch unchanged — byte-identical to the runner's name.
	if got := sliceBranch(id, 0); got != "fishhawk/run-aaaaaaaa/slice-0" {
		t.Errorf("sliceBranch(id,0) = %q, want fishhawk/run-aaaaaaaa/slice-0", got)
	}

	// (ii.a) The exported wrapper used by out-of-package consumers
	// (server.fixupBranchFor, #1246) MUST emit the byte-identical name AND
	// match the unexported formula the runner's childSliceBranch mirrors.
	// Locking the exported symbol + its output here means the wrapper cannot
	// be removed, renamed, or desynced from sliceBranch without failing this
	// unit suite.
	for n := 0; n < 4; n++ {
		want := "fishhawk/run-aaaaaaaa/slice-" + strconv.Itoa(n)
		if got := SliceBranch(id, n); got != want {
			t.Errorf("SliceBranch(id,%d) = %q, want %q", n, got, want)
		}
		if got, unexp := SliceBranch(id, n), sliceBranch(id, n); got != unexp {
			t.Errorf("SliceBranch(id,%d) = %q, want byte-identical to sliceBranch %q", n, got, unexp)
		}
	}

	// (iii) D/F regression guard: the consolidated name is never a path
	// prefix of any slice name, and vice-versa. A path prefix means one ref
	// nests under the other, which is the D/F conflict.
	cons := consolidatedBranch(id)
	for n := 0; n < 4; n++ {
		slice := sliceBranch(id, n)
		if strings.HasPrefix(slice, cons+"/") {
			t.Errorf("slice %q nests under consolidated %q (D/F conflict)", slice, cons)
		}
		if strings.HasPrefix(cons, slice+"/") {
			t.Errorf("consolidated %q nests under slice %q (D/F conflict)", cons, slice)
		}
		// Exact-equality would also be a collision.
		if slice == cons {
			t.Errorf("slice %q equals consolidated %q", slice, cons)
		}
	}
}

// TestConsolidatedPRTitleBody drives the pure #1774 helper across every
// branch: the chore-prefix / verbatim / no-issue title rules, the ## Summary
// heading with plan summary vs default fallback, the per-slice bullet list
// (paired-with-child-ids vs titles-only degrade), the Closes line, and the
// byte-identical attribution footer (asserted field-for-field against
// prTitleAndBody's shape, including the empty-baseURL relative-URL degrade).
func TestConsolidatedPRTitleBody(t *testing.T) {
	runID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	implID := uuid.MustParse("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	child0 := uuid.MustParse("c0000000-0000-0000-0000-000000000000")
	child1 := uuid.MustParse("c1111111-1111-1111-1111-111111111111")
	head := "fishhawk/run-11111111-consolidated"

	planWithSlices := &plan.Plan{
		Summary: "Align the consolidated PR body with single-run conventions.",
		Decomposition: &plan.Decomposition{
			SubPlans: []plan.SubPlanSummary{
				{Title: "Slice one: backend helper"},
				{Title: "Slice two: runner mirror"},
			},
		},
	}

	// The exact footer literal a byte-identical mirror of prTitleAndBody must
	// render for the (a) case (non-empty baseURL, right-trimmed of the slash).
	wantFooterA := "\n\n---\n_Opened by [Fishhawk](https://github.com/kuhlman-labs/fishhawk) for run `" +
		runID.String() + "`, stage `" + implID.String() + "`._\n_Branch: `" + head +
		"` · Audit log: `https://app.fishhawk.test/v0/runs/" + runID.String() + "/audit`._\n"

	tests := []struct {
		name         string
		r            *run.Run
		p            *plan.Plan
		baseURL      string
		childIDs     []uuid.UUID
		wantTitle    string
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:      "issue-triggered parent, non-conventional title, paired slices",
			r:         &run.Run{ID: runID, IssueContext: &run.IssueContext{Title: "Add widget", Number: 714}},
			p:         planWithSlices,
			baseURL:   "https://app.fishhawk.test/", // trailing slash trimmed
			childIDs:  []uuid.UUID{child0, child1},
			wantTitle: "chore: Add widget",
			wantContains: []string{
				"## Summary\n\nAlign the consolidated PR body with single-run conventions.",
				"\n- Slice one: backend helper (run c0000000)",
				"\n- Slice two: runner mirror (run c1111111)",
				"\n\nCloses #714",
				wantFooterA,
			},
		},
		{
			name:      "already-conventional issue title used verbatim (no double prefix)",
			r:         &run.Run{ID: runID, IssueContext: &run.IssueContext{Title: "feat(api): add endpoint", Number: 5}},
			p:         nil,
			baseURL:   "https://app.fishhawk.test",
			wantTitle: "feat(api): add endpoint",
			wantContains: []string{
				"## Summary\n\nConsolidated changes for decomposed run " + runID.String() + ".",
				"\n\nCloses #5",
			},
			wantAbsent: []string{"chore: feat(api)"},
		},
		{
			name:      "nil IssueContext falls back to run-id-stamped chore title",
			r:         &run.Run{ID: runID},
			p:         planWithSlices,
			baseURL:   "https://app.fishhawk.test",
			childIDs:  []uuid.UUID{child0, child1},
			wantTitle: "chore: fishhawk consolidated run 11111111",
			wantContains: []string{
				"## Summary\n\nAlign the consolidated PR body with single-run conventions.",
				"\n- Slice one: backend helper (run c0000000)",
				"Audit log: `https://app.fishhawk.test/v0/runs/" + runID.String() + "/audit`",
			},
			wantAbsent: []string{"Closes #"},
		},
		{
			name:      "plan without summary or sub_plans uses default summary, no bullets",
			r:         &run.Run{ID: runID, IssueContext: &run.IssueContext{Title: "Fix thing"}},
			p:         &plan.Plan{},
			baseURL:   "",
			wantTitle: "chore: Fix thing",
			wantContains: []string{
				"## Summary\n\nConsolidated changes for decomposed run " + runID.String() + ".",
				// Empty baseURL degrades the audit-log URL to a relative path.
				"Audit log: `/v0/runs/" + runID.String() + "/audit`",
			},
			wantAbsent: []string{"\n- ", "Closes #"},
		},
		{
			name:      "child-count mismatch degrades to titles-only bullets",
			r:         &run.Run{ID: runID, IssueContext: &run.IssueContext{Title: "Add widget"}},
			p:         planWithSlices,
			baseURL:   "https://app.fishhawk.test",
			childIDs:  []uuid.UUID{child0}, // 1 id, 2 sub_plans
			wantTitle: "chore: Add widget",
			wantContains: []string{
				"\n- Slice one: backend helper",
				"\n- Slice two: runner mirror",
			},
			wantAbsent: []string{"(run c0000000)", "(run "},
		},
		{
			// E83.52 / #4085: a PARTIAL delivery references the issue with
			// Refs, never Closes, so merging leaves the issue open. The
			// fixture's ONLY partial signal is delivery: partial.
			name: "partial-delivery plan references the issue with Refs, not Closes",
			r:    &run.Run{ID: runID, IssueContext: &run.IssueContext{Title: "Add widget", Number: 714}},
			p: &plan.Plan{
				Summary:        "Ship the first slice.",
				Delivery:       plan.DeliveryPartial,
				RemainingScope: "the runner mirror",
			},
			baseURL:   "https://app.fishhawk.test/",
			wantTitle: "chore: Add widget",
			wantContains: []string{
				"## Summary\n\nShip the first slice.",
				"\n\nRefs #714",
				wantFooterA,
			},
			wantAbsent: []string{"Closes #"},
		},
		{
			name:      "full-delivery plan keeps Closes",
			r:         &run.Run{ID: runID, IssueContext: &run.IssueContext{Title: "Add widget", Number: 714}},
			p:         &plan.Plan{Summary: "Ship it all.", Delivery: plan.DeliveryFull},
			baseURL:   "https://app.fishhawk.test/",
			wantTitle: "chore: Add widget",
			wantContains: []string{
				"\n\nCloses #714",
			},
			wantAbsent: []string{"Refs #"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			title, body := consolidatedPRTitleBody(tc.r, tc.p, implID, head, tc.baseURL, tc.childIDs, nil, false)
			if title != tc.wantTitle {
				t.Errorf("title = %q, want %q", title, tc.wantTitle)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %q:\n%s", want, body)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(body, absent) {
					t.Errorf("body unexpectedly contains %q:\n%s", absent, body)
				}
			}
			// The body always opens with the ## Summary heading.
			if !strings.HasPrefix(body, "## Summary\n\n") {
				t.Errorf("body does not open with ## Summary heading:\n%s", body)
			}
		})
	}
}

func TestAdvance_DecomposedParent_OpensConsolidatedPR(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au

	parent, stages := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)
	parent.IssueContext = &run.IssueContext{Title: "Add widget", Number: 714}

	out, err := o.Advance(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched", out)
	}

	// Exactly one consolidated PR opened, with the right head/base.
	if len(gh.createPRCalls) != 1 {
		t.Fatalf("CreatePullRequest calls = %d, want 1", len(gh.createPRCalls))
	}
	call := gh.createPRCalls[0]
	wantHead := consolidatedBranch(parent.ID)
	if call.Head != wantHead {
		t.Errorf("head = %q, want %q", call.Head, wantHead)
	}
	if call.Base != "main" {
		t.Errorf("base = %q, want main (the resolved default branch, not TriggerRef)", call.Base)
	}
	if call.Scope != forge.FromGitHubInstallationID(55) {
		t.Errorf("installation_id scope = %v, want scope for 55", call.Scope)
	}
	// #1774: a non-conventional issue title is chore-prefixed to a
	// Conventional Commits header.
	if call.Title != "chore: Add widget" {
		t.Errorf("title = %q, want %q (chore-prefixed issue title)", call.Title, "chore: Add widget")
	}
	// Body carries the ## Summary heading, the Closes line, and the mirrored
	// attribution footer.
	if !strings.Contains(call.Body, "## Summary") {
		t.Errorf("body missing ## Summary heading:\n%s", call.Body)
	}
	if !strings.Contains(call.Body, "Closes #714") {
		t.Errorf("body missing Closes #714:\n%s", call.Body)
	}
	if !strings.Contains(call.Body, "_Opened by [Fishhawk](https://github.com/kuhlman-labs/fishhawk) for run `"+parent.ID.String()+"`") {
		t.Errorf("body missing attribution footer:\n%s", call.Body)
	}

	// pull_request_url stamped on the parent.
	if rs.runs[parent.ID].PullRequestURL == nil || *rs.runs[parent.ID].PullRequestURL == "" {
		t.Error("parent run pull_request_url not stamped")
	}
	// Review dispatched (human → awaiting_approval), NOT auto-succeeded.
	if stages[1].State != run.StageStateAwaitingApproval {
		t.Errorf("review stage = %q, want awaiting_approval", stages[1].State)
	}
	if !auditHasCategory(au, "consolidated_pr_opened") {
		t.Errorf("audit categories = %v, want consolidated_pr_opened", au.appended)
	}
}

func TestAdvance_DecomposedParent_Idempotent(t *testing.T) {
	// The double-open race (sweeper + event-driven) must net exactly one
	// CreatePullRequest. After the URL is stamped, a second Advance over
	// the same review gate opens no second PR.
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")

	parent, stages := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)

	if _, err := o.Advance(context.Background(), parent.ID); err != nil {
		t.Fatalf("Advance #1: %v", err)
	}
	if len(gh.createPRCalls) != 1 {
		t.Fatalf("after Advance #1: CreatePullRequest calls = %d, want 1", len(gh.createPRCalls))
	}

	// Simulate a redelivered settle hitting the still-pending review
	// gate again (the URL is now set on the run row).
	stages[1].State = run.StageStatePending
	if _, err := o.Advance(context.Background(), parent.ID); err != nil {
		t.Fatalf("Advance #2: %v", err)
	}
	if len(gh.createPRCalls) != 1 {
		t.Errorf("after Advance #2: CreatePullRequest calls = %d, want still 1 (idempotent)", len(gh.createPRCalls))
	}
}

func TestAdvance_DecomposedParent_LostRace_RecoversURL(t *testing.T) {
	// A lost double-open race surfaces as ErrPullRequestExists; the
	// orchestrator recovers the already-open PR's URL via
	// ListOpenPullRequestsByHead rather than failing the settle. The
	// pre-create adopt list (#4110) returns empty first — GitHub's list lag —
	// so the create is still reached and the ErrPullRequestExists backstop
	// does the recovery on the second list call.
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	gh.createPRErr = forge.ErrPullRequestExists
	gh.listByHeadSeq = [][]forge.PullRequest{
		nil, // pre-create list: lagging, nothing open yet
		{{Number: 42, HTMLURL: "https://github.com/kuhlman-labs/fishhawk/pull/42", State: "open"}},
	}

	parent, _ := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)

	if _, err := o.Advance(context.Background(), parent.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(gh.createPRCalls) != 1 {
		t.Errorf("CreatePullRequest calls = %d, want 1 (the backstop is reached through the create)", len(gh.createPRCalls))
	}
	if gh.listByHeadCalls != 2 {
		t.Errorf("ListOpenPullRequestsByHead calls = %d, want 2 (pre-create + recovery)", gh.listByHeadCalls)
	}
	got := rs.runs[parent.ID].PullRequestURL
	if got == nil || *got != "https://github.com/kuhlman-labs/fishhawk/pull/42" {
		t.Errorf("pull_request_url = %v, want recovered URL", got)
	}
}

func TestAdvance_DecomposedParent_LostRace_EmptyList_RetryableError(t *testing.T) {
	// A lost double-open race surfaces as ErrPullRequestExists, but
	// GitHub's read-after-write consistency can lag so the recovery
	// ListOpenPullRequestsByHead returns nothing yet. The settle must
	// fail with a (retryable) error rather than stamp an empty/nil URL —
	// the next Advance re-enters and recovers once the list catches up.
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	gh.createPRErr = forge.ErrPullRequestExists
	gh.listByHeadResult = nil // consistency gap: 422 says exists, list empty (both the pre-create and the recovery list)

	parent, _ := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)

	_, err := o.Advance(context.Background(), parent.ID)
	if err == nil {
		t.Fatal("Advance: want a retryable error when ErrPullRequestExists but the list returns empty, got nil")
	}
	if gh.listByHeadCalls != 2 {
		t.Errorf("ListOpenPullRequestsByHead calls = %d, want 2 (pre-create + recovery)", gh.listByHeadCalls)
	}
	if got := rs.runs[parent.ID].PullRequestURL; got != nil {
		t.Errorf("pull_request_url = %v, want nil (no URL stamped on the failed recovery)", *got)
	}
}

// TestAdvance_DecomposedParent_RecordsPullRequestArtifact is the #1732
// regression: opening the consolidated PR must ALSO record a kind=pull_request
// artifact on the parent IMPLEMENT stage so audit_complete's Rule 3
// (hasPullRequest over the implement stage) passes on a decomposed parent —
// previously it recorded none and audit_complete was permanently red. It
// asserts: (a) the URL is stamped; (b) exactly one kind=pull_request artifact
// lands on the IMPLEMENT stage carrying a non-empty head_sha + pr_number (the
// exact predicate auditcomplete Rule 3 and the publisher's decodeHeadSHA
// evaluate); (c) idempotency — a second pass over the gate records no second
// artifact; (d) graceful skip — with Artifacts=nil the flow still stamps the
// URL and returns no error.
func TestAdvance_DecomposedParent_RecordsPullRequestArtifact(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{}}
	o.Artifacts = arts

	parent, stages := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)
	implStageID := stages[0].ID // implement is stage 0 (seedDecomposedParent)
	// The consolidated head resolves to a real tip SHA so the recorded artifact
	// carries a non-empty head_sha (the publisher-readiness predicate).
	gh.branchSHAs = map[string]string{
		consolidatedBranch(parent.ID): "headsha-consolidated",
		"main":                        "basesha-main",
	}

	if _, err := o.Advance(context.Background(), parent.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}

	// (a) URL stamped.
	if rs.runs[parent.ID].PullRequestURL == nil || *rs.runs[parent.ID].PullRequestURL == "" {
		t.Fatal("parent run pull_request_url not stamped")
	}

	// (b) exactly one pull_request artifact on the IMPLEMENT stage, decoding to
	// a non-empty head_sha + pr_number (audit_complete Rule 3 satisfied).
	implArts, err := arts.ListForStage(context.Background(), implStageID)
	if err != nil {
		t.Fatalf("ListForStage(implement): %v", err)
	}
	prArts := prArtifacts(implArts)
	if len(prArts) != 1 {
		t.Fatalf("pull_request artifacts on implement stage = %d, want 1", len(prArts))
	}
	// The artifact must NOT be attached to the review stage.
	if revArts, _ := arts.ListForStage(context.Background(), stages[1].ID); len(prArtifacts(revArts)) != 0 {
		t.Errorf("pull_request artifacts on review stage = %d, want 0 (must land on implement)", len(prArtifacts(revArts)))
	}
	var content struct {
		HeadSHA  string `json:"head_sha"`
		PRNumber int    `json:"pr_number"`
		BaseSHA  string `json:"base_sha"`
		Origin   string `json:"origin"`
		Branch   string `json:"branch"`
	}
	if err := json.Unmarshal(prArts[0].Content, &content); err != nil {
		t.Fatalf("decode pull_request artifact content: %v", err)
	}
	if content.HeadSHA != "headsha-consolidated" {
		t.Errorf("artifact head_sha = %q, want headsha-consolidated (empty => publisher never publishes)", content.HeadSHA)
	}
	if content.PRNumber != 777 {
		t.Errorf("artifact pr_number = %d, want 777 (the opened PR number)", content.PRNumber)
	}
	if content.Origin != "orchestrator_consolidated" {
		t.Errorf("artifact origin = %q, want orchestrator_consolidated", content.Origin)
	}
	if content.Branch != consolidatedBranch(parent.ID) {
		t.Errorf("artifact branch = %q, want %q", content.Branch, consolidatedBranch(parent.ID))
	}

	// (c) idempotency: a redelivered settle over the still-pending review gate
	// records no second artifact.
	stages[1].State = run.StageStatePending
	// Clear the stamped URL so Advance re-enters maybeOpenConsolidatedPR (the
	// URL-set short-circuit would otherwise return before the record path).
	rs.runs[parent.ID].PullRequestURL = nil
	if _, err := o.Advance(context.Background(), parent.ID); err != nil {
		t.Fatalf("Advance #2 (idempotency): %v", err)
	}
	implArts2, _ := arts.ListForStage(context.Background(), implStageID)
	if got := len(prArtifacts(implArts2)); got != 1 {
		t.Errorf("pull_request artifacts after second pass = %d, want still 1 (idempotent)", got)
	}
}

// TestAdvance_DecomposedParent_NilArtifacts_GracefulSkip asserts the (d)
// graceful-skip branch (#1732): with Artifacts=nil the consolidated-PR flow
// still stamps the URL and returns no error — the artifact recording is simply
// skipped, mirroring the GitHub/installation nil-skip posture.
func TestAdvance_DecomposedParent_NilArtifacts_GracefulSkip(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	o.Artifacts = nil // no artifact repo wired
	gh.branchSHAs = map[string]string{}

	parent, stages := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)

	out, err := o.Advance(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched", out)
	}
	if rs.runs[parent.ID].PullRequestURL == nil || *rs.runs[parent.ID].PullRequestURL == "" {
		t.Error("parent run pull_request_url not stamped (nil Artifacts must not block the URL stamp)")
	}
	if stages[1].State != run.StageStateAwaitingApproval {
		t.Errorf("review stage = %q, want awaiting_approval", stages[1].State)
	}
}

// TestAdvance_DecomposedParent_ArtifactRecordError_LeavesURLUnstamped is the
// #1732 retry-correctness invariant: when recordConsolidatedPRArtifact returns
// an error (here o.GitHub.GetBranchSHA on the load-bearing head fails), the
// error must unwind maybeOpenConsolidatedPR WITHOUT stamping pull_request_url —
// so the next Advance re-enters the gate with the URL still empty, re-opens the
// PR idempotently, and records the artifact on retry. This is the crux of the
// 502-then-retry regression the issue exists to fix, asserted at the
// artifact-record seam (not just the IntegrateSlices seam).
func TestAdvance_DecomposedParent_ArtifactRecordError_LeavesURLUnstamped(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{}}
	o.Artifacts = arts

	parent, stages := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)
	implStageID := stages[0].ID // implement is stage 0 (seedDecomposedParent)
	// The head-SHA resolution inside recordConsolidatedPRArtifact fails, so the
	// helper returns an error and maybeOpenConsolidatedPR unwinds before the URL
	// stamp. (The PR itself is opened first, so a retry recovers it via
	// ErrPullRequestExists.)
	gh.getBranchSHAErr = errors.New("transient github failure resolving head")

	if _, err := o.Advance(context.Background(), parent.ID); err == nil {
		t.Fatal("Advance: want error from artifact-record unwind, got nil")
	}

	// The URL must remain unstamped so the next Advance re-enters the gate.
	if url := rs.runs[parent.ID].PullRequestURL; url != nil {
		t.Errorf("pull_request_url = %q, want nil (record error must not stamp the URL)", *url)
	}
	// No artifact was recorded either (the head resolution failed before Create).
	implArts, _ := arts.ListForStage(context.Background(), implStageID)
	if got := len(prArtifacts(implArts)); got != 0 {
		t.Errorf("pull_request artifacts = %d, want 0 (record failed pre-Create)", got)
	}
}

// prArtifacts filters a stage's artifacts down to the kind=pull_request ones.
func prArtifacts(arts []*artifact.Artifact) []*artifact.Artifact {
	var out []*artifact.Artifact
	for _, a := range arts {
		if a.Kind == artifact.KindPullRequest {
			out = append(out, a)
		}
	}
	return out
}

func TestAdvance_NonDecomposedParent_NoConsolidatedPR(t *testing.T) {
	// A plain run (no decomposed children) reaching its review gate must
	// NOT open a PR — only decomposed parents do.
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")

	r, stages := rs.seed(t, "kuhlman-labs/fishhawk", int64Ptr(55), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
	})

	if _, err := o.Advance(context.Background(), r.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(gh.createPRCalls) != 0 {
		t.Errorf("CreatePullRequest calls = %d, want 0 for non-decomposed run", len(gh.createPRCalls))
	}
	if stages[1].State != run.StageStateAwaitingApproval {
		t.Errorf("review stage = %q, want awaiting_approval", stages[1].State)
	}
}

func TestAdvance_DecomposedParent_NoGitHub_GracefulSkip(t *testing.T) {
	// Without a GitHub client (CLI/dev posture) the orchestrator can't
	// open the PR — it WARN-logs, opens no PR, and still dispatches the
	// review (the parent stays PR-less, same posture as the github_actions
	// backend's TriggerStage skip on a nil client).
	rs := newStubRuns()
	o := &Orchestrator{Runs: rs, DefaultBranch: defaultbranch.Static("main")} // GitHub nil

	parent, stages := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)

	out, err := o.Advance(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched", out)
	}
	if rs.runs[parent.ID].PullRequestURL != nil {
		t.Errorf("pull_request_url = %v, want nil (no GitHub)", rs.runs[parent.ID].PullRequestURL)
	}
	if stages[1].State != run.StageStateAwaitingApproval {
		t.Errorf("review stage = %q, want awaiting_approval", stages[1].State)
	}
}

// TestReconcileStuckRuns_AdvancesAllTerminalRunOnly is the unit guard
// for the startup recovery (#727): a run whose every stage is terminal
// but is still {run running} gets completed, while a genuinely in-flight
// run (a non-terminal stage) is left untouched.
func TestReconcileStuckRuns_AdvancesAllTerminalRunOnly(t *testing.T) {
	rr := newStubRuns()
	o := &Orchestrator{Runs: rr}

	// Stuck run: every stage terminal (succeeded), run still running.
	stuck, _ := rr.seed(t, "owner/stuck", nil, []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateSucceeded},
	})
	// Control run: a non-terminal stage (awaiting_approval) → in-flight.
	inflight, _ := rr.seed(t, "owner/inflight", nil, []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateAwaitingApproval},
	})

	n, err := o.ReconcileStuckRuns(context.Background())
	if err != nil {
		t.Fatalf("ReconcileStuckRuns: %v", err)
	}
	if n != 1 {
		t.Errorf("advanced = %d, want 1", n)
	}
	if got := rr.runs[stuck.ID].State; got != run.StateSucceeded {
		t.Errorf("stuck run state = %q, want succeeded", got)
	}
	if got := rr.runs[inflight.ID].State; got != run.StateRunning {
		t.Errorf("in-flight run state = %q, want running (untouched)", got)
	}
}

// TestReconcileStuckRuns_PerRunErrorDoesNotBlockOthers guards the
// best-effort-per-run posture (#727 review concern): a run that errors
// during the sweep (here, a stage-scan failure — modelling a partially
// cleaned-up record) is logged and skipped, and a sibling stuck run is
// still rescued in the SAME pass. The pre-fix code aborted the whole
// sweep on the first per-run error, so every subsequent run went
// unrecovered until the next restart.
func TestReconcileStuckRuns_PerRunErrorDoesNotBlockOthers(t *testing.T) {
	rr := newStubRuns()
	o := &Orchestrator{Runs: rr}

	// A stuck run whose stage scan fails (record partially cleaned up).
	broken, _ := rr.seed(t, "owner/broken", nil, []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateSucceeded},
	})
	rr.listStagesErrIDs = map[uuid.UUID]error{broken.ID: errors.New("record gone")}

	// A healthy stuck run that must still be rescued despite the broken one.
	good, _ := rr.seed(t, "owner/good", nil, []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateSucceeded},
	})

	n, err := o.ReconcileStuckRuns(context.Background())
	if err != nil {
		t.Fatalf("ReconcileStuckRuns returned error, want nil (per-run errors are skipped): %v", err)
	}
	if n != 1 {
		t.Errorf("advanced = %d, want 1 (only the healthy run)", n)
	}
	if got := rr.runs[good.ID].State; got != run.StateSucceeded {
		t.Errorf("good run state = %q, want succeeded (sibling error must not block it)", got)
	}
	if got := rr.runs[broken.ID].State; got != run.StateRunning {
		t.Errorf("broken run state = %q, want running (left for next boot)", got)
	}
}

// recordingConsolidatedReview records DispatchConsolidatedReview calls for
// the #1060 trigger-condition assertions.
type recordingConsolidatedReview struct {
	calls []struct {
		runID      uuid.UUID
		base, head string
	}
}

func (r *recordingConsolidatedReview) DispatchConsolidatedReview(_ context.Context, runID uuid.UUID, base, head string) {
	r.calls = append(r.calls, struct {
		runID      uuid.UUID
		base, head string
	}{runID, base, head})
}

func TestAdvance_DecomposedParent_DispatchesConsolidatedReview(t *testing.T) {
	// Once the decomposed parent's review stage dispatches WITH the
	// consolidated PR present, the orchestrator fires the consolidated
	// implement review against base...consolidatedBranch (#1060).
	o, rs, _ := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	rec := &recordingConsolidatedReview{}
	o.ConsolidatedReview = rec

	parent, _ := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)

	if _, err := o.Advance(context.Background(), parent.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("DispatchConsolidatedReview calls = %d, want 1", len(rec.calls))
	}
	call := rec.calls[0]
	if call.runID != parent.ID {
		t.Errorf("run id = %s, want parent %s", call.runID, parent.ID)
	}
	if call.base != "main" {
		t.Errorf("base = %q, want main (the resolved default branch)", call.base)
	}
	if want := consolidatedBranch(parent.ID); call.head != want {
		t.Errorf("head = %q, want %q (consolidated branch)", call.head, want)
	}
}

func TestAdvance_NoConsolidatedReview_WhenNoPR(t *testing.T) {
	// A run reaching its review gate with no consolidated PR opened (e.g. a
	// non-decomposed run that graceful-skips maybeOpenConsolidatedPR, or
	// the CLI/dev posture) must NOT fire the consolidated review — there is
	// no PR diff to review.
	o, rs, _ := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	rec := &recordingConsolidatedReview{}
	o.ConsolidatedReview = rec

	r, _ := rs.seed(t, "kuhlman-labs/fishhawk", int64Ptr(55), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
	})
	// No decomposed children → maybeOpenConsolidatedPR graceful-skips, PR
	// stays nil.

	if _, err := o.Advance(context.Background(), r.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(rec.calls) != 0 {
		t.Errorf("DispatchConsolidatedReview calls = %d, want 0 (no PR present)", len(rec.calls))
	}
}

// sliceCapturingRuns wraps fanoutRunsRepo (defined in fanout_test.go) to record
// the SliceIndex passed to each CreateRun. It records the param directly so the
// orchestrator-mint half of the slice_index contract (E24.1 / #1141) can be
// asserted without changing the shared fanout fixture's stub.
type sliceCapturingRuns struct {
	*fanoutRunsRepo
	mintedSliceIndexes []*int
}

func (r *sliceCapturingRuns) CreateRun(ctx context.Context, p run.CreateRunParams) (*run.Run, error) {
	r.mintedSliceIndexes = append(r.mintedSliceIndexes, p.SliceIndex)
	return r.fanoutRunsRepo.CreateRun(ctx, p)
}

// TestAdvance_FanoutAssignsSliceIndexInOrder is the orchestrator-mint end of the
// slice_index contract (E24.1 / #1141): each child minted from an N-element
// decomposition.sub_plans is assigned SliceIndex 0..N-1 in sub_plan order, which
// the runner reads back to route the child onto fishhawk/run-<parent>/slice-<n>.
func TestAdvance_FanoutAssignsSliceIndexInOrder(t *testing.T) {
	base := newFanoutRunsRepo()
	rs := &sliceCapturingRuns{fanoutRunsRepo: base}
	parent, stages := base.seed(t, "example/repo", nil, []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
	})
	planStage := stages[0]

	planBytes := decomposedPlanBytes(t, []string{"Part A", "Part B", "Part C"})
	schemaV := "standard_v1"
	arts := &fakeArtifacts{
		byStage: map[uuid.UUID][]*artifact.Artifact{
			planStage.ID: {{
				ID:            uuid.New(),
				StageID:       planStage.ID,
				Kind:          artifact.KindPlan,
				SchemaVersion: &schemaV,
				Content:       planBytes,
				CreatedAt:     time.Now().UTC(),
			}},
		},
	}

	o := &Orchestrator{Runs: rs, Logger: slog.Default(), Artifacts: arts, Audit: &recordingAudit{}}
	out, err := o.Advance(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDecomposed {
		t.Fatalf("Advance outcome = %q, want %q", out, OutcomeDecomposed)
	}

	want := []int{0, 1, 2}
	if len(rs.mintedSliceIndexes) != len(want) {
		t.Fatalf("minted %d children, want %d (one per sub_plan)", len(rs.mintedSliceIndexes), len(want))
	}
	for i, got := range rs.mintedSliceIndexes {
		if got == nil {
			t.Errorf("child %d SliceIndex = nil, want %d", i, want[i])
		} else if *got != want[i] {
			t.Errorf("child %d SliceIndex = %d, want %d", i, *got, want[i])
		}
	}
}

// seedFanInParent seeds a decomposed parent parked in awaiting_children
// (implement awaiting_children, review pending). The caller adds children.
func seedFanInParent(t *testing.T, rs *stubRuns, installationID *int64) (*run.Run, []*run.Stage) {
	t.Helper()
	return rs.seed(t, "kuhlman-labs/fishhawk", installationID, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingChildren},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
	})
}

// seedSucceededSlice seeds one succeeded decomposed child with the given
// slice index.
func seedSucceededSlice(t *testing.T, rs *stubRuns, parentID uuid.UUID, installationID *int64, sliceIdx int) *run.Run {
	t.Helper()
	child, _ := rs.seed(t, "kuhlman-labs/fishhawk", installationID, nil)
	child.DecomposedFrom = &parentID
	child.State = run.StateSucceeded
	idx := sliceIdx
	child.SliceIndex = &idx
	return child
}

// auditPayload returns the decoded payload of the most recent audit entry
// of the given category, failing the test when none was recorded.
func auditPayload(t *testing.T, a *recordingAudit, category string) map[string]any {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.appended) - 1; i >= 0; i-- {
		if a.appended[i].Category != category {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(a.appended[i].Payload, &m); err != nil {
			t.Fatalf("decode %s payload: %v", category, err)
		}
		return m
	}
	t.Fatalf("no audit entry of category %q (have %v)", category, a.appended)
	return nil
}

func TestIntegrateSlices_Success_MergesInSliceOrder(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"} // consolidated branch absent

	parent, stages := seedFanInParent(t, rs, int64Ptr(55))
	parent.IssueContext = &run.IssueContext{Title: "Add widget", Number: 1142}
	// Seed slice 1 BEFORE slice 0 to prove the ascending-index sort.
	child1 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
	child0 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	_ = child0

	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)

	// The consolidated branch was absent, so it must be created from the
	// base sha (BRANCH-CREATE path).
	if len(gh.createRefCalls) != 1 {
		t.Fatalf("CreateRef calls = %d, want 1", len(gh.createRefCalls))
	}
	consolidated := consolidatedBranch(parent.ID)
	if gh.createRefCalls[0].Branch != consolidated || gh.createRefCalls[0].SHA != "basesha" {
		t.Errorf("CreateRef = %+v, want branch=%q sha=basesha", gh.createRefCalls[0], consolidated)
	}

	// Merges happen in ascending slice-index order: slice-0 then slice-1.
	if len(gh.mergeCalls) != 2 {
		t.Fatalf("MergeBranch calls = %d, want 2", len(gh.mergeCalls))
	}
	wantHead0 := sliceBranch(parent.ID, 0)
	wantHead1 := sliceBranch(parent.ID, 1)
	if gh.mergeCalls[0].Head != wantHead0 || gh.mergeCalls[1].Head != wantHead1 {
		t.Errorf("merge order heads = [%q, %q], want [%q, %q]",
			gh.mergeCalls[0].Head, gh.mergeCalls[1].Head, wantHead0, wantHead1)
	}
	if gh.mergeCalls[0].Base != consolidated {
		t.Errorf("merge base = %q, want %q", gh.mergeCalls[0].Base, consolidated)
	}

	// The awaiting_children stage resolved succeeded and the review
	// dispatched (human → awaiting_approval), opening the consolidated PR.
	if stages[0].State != run.StageStateSucceeded {
		t.Errorf("implement stage = %q, want succeeded", stages[0].State)
	}
	if stages[1].State != run.StageStateAwaitingApproval {
		t.Errorf("review stage = %q, want awaiting_approval", stages[1].State)
	}
	if len(gh.createPRCalls) != 1 {
		t.Errorf("CreatePullRequest calls = %d, want 1 (consolidated PR off the integrated branch)", len(gh.createPRCalls))
	}

	// slices_integrated emitted with both children and the slice count.
	p := auditPayload(t, au, "slices_integrated")
	if got, _ := p["slice_count"].(float64); int(got) != 2 {
		t.Errorf("slices_integrated slice_count = %v, want 2", p["slice_count"])
	}
	if p["consolidated_branch"] != consolidated {
		t.Errorf("slices_integrated consolidated_branch = %v, want %q", p["consolidated_branch"], consolidated)
	}
	// integration_commit_shas records each fan-in merge commit in ascending
	// slice order, so the ADR-035 lineage guard attributes them (#1459).
	wantSHAs := []string{"mergesha-" + wantHead0, "mergesha-" + wantHead1}
	if got := integrationSHAsFromPayload(p); !reflect.DeepEqual(got, wantSHAs) {
		t.Errorf("slices_integrated integration_commit_shas = %v, want %v", got, wantSHAs)
	}
	_ = child1
}

// integrationSHAsFromPayload extracts the integration_commit_shas []string
// from a decoded slices_integrated audit payload (JSON arrays decode to
// []interface{}).
func integrationSHAsFromPayload(p map[string]any) []string {
	raw, _ := p["integration_commit_shas"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// TestIntegrateSlices_CreatesConsolidatedRef_WithPrefixSharingSlices is the
// #1243 D/F-conflict CI guard: it exercises the exact create-consolidated-ref
// step that 422'd in production, with the REAL prefix-sharing slice branches
// already present in the ref store (fishhawk/run-<short>/slice-<n>). The
// consolidated branch is absent (cexists=false) so CreateRef is invoked; the
// assertion is that it is created under the NON-NESTING -consolidated name and
// never under a name that nests within (or contains) the slice path.
func TestIntegrateSlices_CreatesConsolidatedRef_WithPrefixSharingSlices(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	child0 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	child1 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
	_, _ = child0, child1

	// Seed the base ref AND the real prefix-sharing slice branches as
	// existing refs — but NOT the consolidated branch, so CreateRef fires.
	// This reproduces the production state where the slice refs already
	// occupy fishhawk/run-<short>/slice-<n> when create-consolidated-ref runs.
	slice0 := sliceBranch(parent.ID, 0)
	slice1 := sliceBranch(parent.ID, 1)
	gh.branchSHAs = map[string]string{
		"main": "basesha",
		slice0: "slice0sha",
		slice1: "slice1sha",
	}

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if conflict != nil {
		t.Fatalf("conflict = %+v, want nil", conflict)
	}

	// CreateRef fired exactly once, under the -consolidated name.
	if len(gh.createRefCalls) != 1 {
		t.Fatalf("CreateRef calls = %d, want 1", len(gh.createRefCalls))
	}
	consolidated := consolidatedBranch(parent.ID)
	created := gh.createRefCalls[0].Branch
	if created != consolidated {
		t.Errorf("CreateRef branch = %q, want %q", created, consolidated)
	}
	// The created consolidated ref must NOT nest under, equal, or be a
	// parent directory of any slice ref — the D/F conflict that 422'd.
	for _, slice := range []string{slice0, slice1} {
		if created == slice {
			t.Errorf("consolidated ref %q equals slice ref %q (D/F collision)", created, slice)
		}
		if strings.HasPrefix(created, slice+"/") {
			t.Errorf("consolidated ref %q nests under slice ref %q (D/F conflict)", created, slice)
		}
		if strings.HasPrefix(slice, created+"/") {
			t.Errorf("slice ref %q nests under consolidated ref %q (D/F conflict)", slice, created)
		}
	}

	// Each slice merges onto the -consolidated branch (never the reverse).
	if len(gh.mergeCalls) != 2 {
		t.Fatalf("MergeBranch calls = %d, want 2", len(gh.mergeCalls))
	}
	for i, m := range gh.mergeCalls {
		if m.Base != consolidated {
			t.Errorf("merge[%d] base = %q, want %q", i, m.Base, consolidated)
		}
		if m.Head != sliceBranch(parent.ID, i) {
			t.Errorf("merge[%d] head = %q, want %q", i, m.Head, sliceBranch(parent.ID, i))
		}
	}
}

func TestIntegrateSlices_Conflict_FailsParentRecoverable(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}

	parent, stages := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	child1 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

	// Slice-1's branch fails to merge (a conflict).
	gh.mergeErrByHead = map[string]error{
		sliceBranch(parent.ID, 1): forge.ErrMergeConflict,
	}

	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)

	// The awaiting_children stage failed category-B with the stable reason.
	if stages[0].State != run.StageStateFailed {
		t.Fatalf("implement stage = %q, want failed", stages[0].State)
	}
	if stages[0].FailureCategory == nil || *stages[0].FailureCategory != run.FailureB {
		t.Errorf("failure category = %v, want B", stages[0].FailureCategory)
	}
	if stages[0].FailureReason == nil || (*stages[0].FailureReason)[:len(sliceIntegrationConflictReasonPrefix)] != sliceIntegrationConflictReasonPrefix {
		t.Errorf("failure reason = %v, want %q prefix", stages[0].FailureReason, sliceIntegrationConflictReasonPrefix)
	}

	// No consolidated PR — review never dispatched.
	if len(gh.createPRCalls) != 0 {
		t.Errorf("CreatePullRequest calls = %d, want 0 on conflict", len(gh.createPRCalls))
	}

	// slice_integration_conflict carries the STRUCTURED provenance: the
	// conflicting slice index AND child run id (sourced from data, not the
	// reason string).
	p := auditPayload(t, au, "slice_integration_conflict")
	if got, _ := p["conflicting_slice_index"].(float64); int(got) != 1 {
		t.Errorf("conflicting_slice_index = %v, want 1", p["conflicting_slice_index"])
	}
	if p["conflicting_child_run_id"] != child1.ID.String() {
		t.Errorf("conflicting_child_run_id = %v, want %q", p["conflicting_child_run_id"], child1.ID.String())
	}
}

// TestIntegrateSlices_DisjointSlices_ConsolidateWithoutConflict is the #1669
// fan-in half of done-means: when each fan-out child is scoped to its slice,
// the slice branches touch non-overlapping file sets and consolidate cleanly.
// The stubGitHub is the git-merge simulator — disjoint file sets are modeled
// by MergeBranch returning success (no ErrMergeConflict programmed), which is
// exactly what a real three-way merge of non-overlapping diffs produces. A
// full live-agent fan-out is not unit-testable; this asserts the git
// integration path returns NO SliceConflict and merges every slice onto the
// consolidated branch in ascending order.
func TestIntegrateSlices_DisjointSlices_ConsolidateWithoutConflict(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"} // consolidated absent

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	// Three disjoint slices (no programmed merge conflict on any head).
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 2)

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if conflict != nil {
		t.Fatalf("conflict = %+v, want nil for disjoint slices", conflict)
	}

	consolidated := consolidatedBranch(parent.ID)
	if len(gh.mergeCalls) != 3 {
		t.Fatalf("MergeBranch calls = %d, want 3 (one per disjoint slice)", len(gh.mergeCalls))
	}
	for i, m := range gh.mergeCalls {
		if m.Base != consolidated {
			t.Errorf("merge[%d] base = %q, want %q", i, m.Base, consolidated)
		}
		if m.Head != sliceBranch(parent.ID, i) {
			t.Errorf("merge[%d] head = %q, want ascending slice %q", i, m.Head, sliceBranch(parent.ID, i))
		}
	}
	// A clean fan-in records slices_integrated, never slice_integration_conflict.
	p := auditPayload(t, au, "slices_integrated")
	if got, _ := p["slice_count"].(float64); int(got) != 3 {
		t.Errorf("slices_integrated slice_count = %v, want 3", p["slice_count"])
	}
}

// TestIntegrateSlices_OverlappingSlice_ReturnsConflict is the counterpart to
// the disjoint case: when a slice branch cannot merge onto the consolidated
// branch (overlapping edits — the wholesale-conflict failure mode #1669
// eliminates by scoping each child), IntegrateSlices returns a *SliceConflict
// naming the conflicting slice index and child run id, rather than silently
// dropping the slice. Asserts the return value directly (the maybe-advance
// wrapper is covered by TestIntegrateSlices_Conflict_FailsParentRecoverable).
func TestIntegrateSlices_OverlappingSlice_ReturnsConflict(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	child1 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

	// Slice-1's branch overlaps slice-0 and cannot merge.
	gh.mergeErrByHead = map[string]error{
		sliceBranch(parent.ID, 1): forge.ErrMergeConflict,
	}

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if conflict == nil {
		t.Fatal("conflict = nil, want a *SliceConflict for the overlapping slice")
	}
	if conflict.SliceIndex != 1 {
		t.Errorf("conflict.SliceIndex = %d, want 1", conflict.SliceIndex)
	}
	if conflict.ChildRunID != child1.ID {
		t.Errorf("conflict.ChildRunID = %s, want %s", conflict.ChildRunID, child1.ID)
	}
}

// integrationCommitRecords returns the decoded payloads of every
// integration_commit_recorded audit entry, in append order (#1806).
func integrationCommitRecords(t *testing.T, a *recordingAudit) []map[string]any {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []map[string]any
	for _, p := range a.appended {
		if p.Category != "integration_commit_recorded" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(p.Payload, &m); err != nil {
			t.Fatalf("decode integration_commit_recorded payload: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// TestIntegrateSlices_PartialMergeThenConflict_RecordsCreatedMergeSHAs is the
// a26835f7 shape (#1806): slice-0 and slice-1 merge (201), then slice-2
// CONFLICTS and the fan-in bails early — so the terminal slices_integrated
// never fires. The merges already created must STILL be attributable, recorded
// incrementally via integration_commit_recorded at merge time.
func TestIntegrateSlices_PartialMergeThenConflict_RecordsCreatedMergeSHAs(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	child0 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	child1 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 2)

	// Slice-2 conflicts, so the loop returns *SliceConflict before reaching
	// the terminal emitSlicesIntegrated.
	gh.mergeErrByHead = map[string]error{
		sliceBranch(parent.ID, 2): forge.ErrMergeConflict,
	}

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if conflict == nil {
		t.Fatal("conflict = nil, want a *SliceConflict for slice 2")
	}
	if conflict.SliceIndex != 2 {
		t.Errorf("conflict.SliceIndex = %d, want 2", conflict.SliceIndex)
	}

	// The terminal slices_integrated must NOT have fired (early return).
	if auditHasCategory(au, "slices_integrated") {
		t.Error("slices_integrated recorded on a partial pass; want none (early return)")
	}

	// slice-0 and slice-1's merges were recorded incrementally, so the SHAs
	// survive the early return.
	records := integrationCommitRecords(t, au)
	if len(records) != 2 {
		t.Fatalf("integration_commit_recorded entries = %d, want 2 (slice 0 and 1)", len(records))
	}
	wantSHA0 := "mergesha-" + sliceBranch(parent.ID, 0)
	wantSHA1 := "mergesha-" + sliceBranch(parent.ID, 1)
	if records[0]["merge_sha"] != wantSHA0 || records[1]["merge_sha"] != wantSHA1 {
		t.Errorf("recorded merge_sha = [%v, %v], want [%q, %q]",
			records[0]["merge_sha"], records[1]["merge_sha"], wantSHA0, wantSHA1)
	}
	// The entry carries the slice/child provenance and the parent's own run id.
	if got, _ := records[0]["slice_index"].(float64); int(got) != 0 {
		t.Errorf("records[0] slice_index = %v, want 0", records[0]["slice_index"])
	}
	if records[0]["child_run_id"] != child0.ID.String() {
		t.Errorf("records[0] child_run_id = %v, want %q", records[0]["child_run_id"], child0.ID.String())
	}
	if records[1]["child_run_id"] != child1.ID.String() {
		t.Errorf("records[1] child_run_id = %v, want %q", records[1]["child_run_id"], child1.ID.String())
	}
	// The recorded entry is on the PARENT's own chain (RunID == parent).
	if !auditRunIDForCategory(au, "integration_commit_recorded", parent.ID) {
		t.Errorf("integration_commit_recorded not appended on parent run %s chain", parent.ID)
	}
}

// TestIntegrateSlices_PartialMergeThenAPIError_RecordsCreatedMergeSHAs is the
// binding-condition companion to the conflict-path test: slice-0 merges (201),
// then slice-1's GitHub merge call ERRORS (a non-conflict API failure) and the
// fan-in returns (nil, err) before the terminal emit. Slice-0's merge SHA must
// still be recorded (#1806 — BOTH early-return paths lose the SHA).
func TestIntegrateSlices_PartialMergeThenAPIError_RecordsCreatedMergeSHAs(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	child0 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

	// Slice-1's merge fails with a generic (non-conflict) GitHub error, taking
	// the default branch that returns (nil, err) — a DIFFERENT early return
	// than the conflict path.
	apiErr := errors.New("github: 500 internal error")
	gh.mergeErrByHead = map[string]error{
		sliceBranch(parent.ID, 1): apiErr,
	}

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if conflict != nil {
		t.Fatalf("conflict = %+v, want nil (this is the error path, not a conflict)", conflict)
	}
	if err == nil || !errors.Is(err, apiErr) {
		t.Fatalf("IntegrateSlices err = %v, want wrapped %v", err, apiErr)
	}

	// The terminal slices_integrated must NOT have fired.
	if auditHasCategory(au, "slices_integrated") {
		t.Error("slices_integrated recorded on an errored pass; want none (early return)")
	}

	// slice-0's merge was recorded incrementally before slice-1 errored.
	records := integrationCommitRecords(t, au)
	if len(records) != 1 {
		t.Fatalf("integration_commit_recorded entries = %d, want 1 (slice 0)", len(records))
	}
	wantSHA0 := "mergesha-" + sliceBranch(parent.ID, 0)
	if records[0]["merge_sha"] != wantSHA0 {
		t.Errorf("recorded merge_sha = %v, want %q", records[0]["merge_sha"], wantSHA0)
	}
	if records[0]["child_run_id"] != child0.ID.String() {
		t.Errorf("records[0] child_run_id = %v, want %q", records[0]["child_run_id"], child0.ID.String())
	}
}

// TestIntegrateSlices_MissingSliceHead_ReturnsSliceHeadMissing is CONTROL H
// (#4079): a slice head the merge endpoint 404s on AND a GetBranchSHA probe
// confirms absent is classified as a typed *SliceHeadMissingError naming the
// child, its slice index and the branch — the shape the child-completion
// sweeper parks on instead of burning its bounded retry into category B.
func TestIntegrateSlices_MissingSliceHead_ReturnsSliceHeadMissing(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	gh.branchSHAs = map[string]string{"main": "basesha"} // slice-1 head absent

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	child1 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
	head1 := sliceBranch(parent.ID, 1)
	gh.mergeErrByHead = map[string]error{head1: forge.ErrNotFound}

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if conflict != nil {
		t.Fatalf("conflict = %+v, want nil", conflict)
	}
	var missing *SliceHeadMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("err = %v, want a *SliceHeadMissingError", err)
	}
	if !errors.Is(err, ErrSliceHeadMissing) {
		t.Errorf("errors.Is(err, ErrSliceHeadMissing) = false, want true")
	}
	if missing.ChildRunID != child1.ID || missing.SliceIndex != 1 || missing.Branch != head1 {
		t.Errorf("missing = %+v, want child %s slice 1 branch %q", missing, child1.ID, head1)
	}
	if !strings.Contains(err.Error(), child1.ID.String()) || !strings.Contains(err.Error(), head1) {
		t.Errorf("err text %q must name the child and the slice branch", err.Error())
	}
}

// TestIntegrateSlices_NotFoundWithExistingHead_StaysGeneric is CONTROL H2: the
// same merge 404, but the probe reports the head EXISTS (so the 404 is the
// base or something else). It must stay the generic wrapped error, never a
// *SliceHeadMissingError — a misclassification would park a parent whose
// real failure is unrelated.
func TestIntegrateSlices_NotFoundWithExistingHead_StaysGeneric(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	head0 := sliceBranch(parent.ID, 0)
	gh.branchSHAs = map[string]string{"main": "basesha", head0: "headsha0"}
	gh.mergeErrByHead = map[string]error{head0: forge.ErrNotFound}

	_, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err == nil || !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("err = %v, want the generic wrapped forge.ErrNotFound", err)
	}
	var missing *SliceHeadMissingError
	if errors.As(err, &missing) {
		t.Errorf("err classified as *SliceHeadMissingError (%+v) for an EXISTING head; want the generic error", missing)
	}
}

// TestIntegrateSlices_NotFoundWithProbeError_StaysGeneric pins the probe's
// fail-closed direction: a GetBranchSHA error is NOT confirmation of absence,
// so the 404 stays the generic wrapped error.
func TestIntegrateSlices_NotFoundWithProbeError_StaysGeneric(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	gh.branchSHAs = map[string]string{"main": "basesha"}
	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	head0 := sliceBranch(parent.ID, 0)
	gh.mergeErrByHead = map[string]error{head0: forge.ErrNotFound}
	gh.branchSHAErrByBranch = map[string]error{head0: errors.New("github: 502 bad gateway")}

	_, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err == nil || !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("err = %v, want the generic wrapped forge.ErrNotFound", err)
	}
	if errors.Is(err, ErrSliceHeadMissing) {
		t.Errorf("a failed probe classified the 404 as a missing slice head; want the generic error")
	}
}

// TestIntegrateSlices_SliceHeadMissingIsAsThroughWrap pins the typed error's
// errors.As / errors.Is contract through a %w wrap, which is what lets the
// serve.go adapter classify it for the sweeper's park (#4079).
func TestIntegrateSlices_SliceHeadMissingIsAsThroughWrap(t *testing.T) {
	err := fmt.Errorf("wrap: %w", &SliceHeadMissingError{SliceIndex: 2, ChildRunID: uuid.New(), Branch: "b"})
	var missing *SliceHeadMissingError
	if !errors.As(err, &missing) || missing.SliceIndex != 2 {
		t.Fatalf("errors.As through a wrap = %v, want the typed error", err)
	}
	if !errors.Is(err, ErrSliceHeadMissing) {
		t.Errorf("errors.Is through a wrap = false, want true")
	}
	if errors.Is(errors.New("other"), ErrSliceHeadMissing) {
		t.Errorf("an unrelated error matched ErrSliceHeadMissing")
	}
}

// TestIntegrateSlices_RecordsOneMergePerSuccessfulMerge asserts the per-merge
// durability contract in both directions (#1806): a clean 3-slice pass emits
// three integration_commit_recorded entries AND the terminal slices_integrated;
// a re-entrant all-204 pass (slices already merged) emits NO new records — the
// SHAs were recorded on the original 201 pass.
func TestIntegrateSlices_RecordsOneMergePerSuccessfulMerge(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	for i := 0; i < 3; i++ {
		_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), i)
	}

	// First pass: all three merge (201), recording three SHAs + the terminal.
	if conflict, err := o.IntegrateSlices(context.Background(), parent.ID); err != nil || conflict != nil {
		t.Fatalf("first IntegrateSlices: conflict=%v err=%v", conflict, err)
	}
	records := integrationCommitRecords(t, au)
	if len(records) != 3 {
		t.Fatalf("integration_commit_recorded entries = %d, want 3", len(records))
	}
	for i := 0; i < 3; i++ {
		want := "mergesha-" + sliceBranch(parent.ID, i)
		if records[i]["merge_sha"] != want {
			t.Errorf("records[%d] merge_sha = %v, want %q", i, records[i]["merge_sha"], want)
		}
	}
	if !auditHasCategory(au, "slices_integrated") {
		t.Error("clean pass did not record terminal slices_integrated")
	}

	// Second (re-entrant) pass: every slice is already merged → 204 no-ops.
	// No NEW integration_commit_recorded entries: an empty merge SHA records
	// nothing (the SHA was durable from the first pass).
	gh.mergeEmptyByHead = map[string]bool{}
	for i := 0; i < 3; i++ {
		gh.mergeEmptyByHead[sliceBranch(parent.ID, i)] = true
	}
	if conflict, err := o.IntegrateSlices(context.Background(), parent.ID); err != nil || conflict != nil {
		t.Fatalf("second IntegrateSlices: conflict=%v err=%v", conflict, err)
	}
	if got := integrationCommitRecords(t, au); len(got) != 3 {
		t.Errorf("integration_commit_recorded entries after re-entrant pass = %d, want 3 (no new records)", len(got))
	}
}

func TestIntegrateSlices_Idempotent_ExistingBranchAndMergedSlices(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	// Both base AND the consolidated branch already exist (a prior pass
	// created it); merges return nil (204 "already merged" / clean re-merge).
	consolidated := consolidatedBranch(parent.ID)
	gh.branchSHAs = map[string]string{"main": "basesha", consolidated: "consha"}

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if conflict != nil {
		t.Fatalf("conflict = %+v, want nil on a clean re-run", conflict)
	}
	// The consolidated branch already existed → CreateRef must NOT fire.
	if len(gh.createRefCalls) != 0 {
		t.Errorf("CreateRef calls = %d, want 0 (branch already exists)", len(gh.createRefCalls))
	}
	if !auditHasCategory(au, "slices_integrated") {
		t.Errorf("want slices_integrated audit on clean re-run")
	}
}

func TestIntegrateSlices_PaginatesToCompletion(t *testing.T) {
	// #1142 partial-integration safety: the children listing must paginate
	// to completion, never silently integrate only the first page. Shrink
	// the page size and seed children spanning more than one page; ALL
	// slices must integrate in order.
	saved := integrateSlicesPageSize
	integrateSlicesPageSize = 2
	t.Cleanup(func() { integrateSlicesPageSize = saved })

	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	for i := 0; i < 3; i++ { // 3 children across 2 pages of size 2
		_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), i)
	}

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if conflict != nil {
		t.Fatalf("conflict = %+v, want nil", conflict)
	}
	if len(gh.mergeCalls) != 3 {
		t.Fatalf("MergeBranch calls = %d, want 3 (all pages integrated)", len(gh.mergeCalls))
	}
	for i := 0; i < 3; i++ {
		want := sliceBranch(parent.ID, i)
		if gh.mergeCalls[i].Head != want {
			t.Errorf("merge[%d] head = %q, want %q", i, gh.mergeCalls[i].Head, want)
		}
	}
	p := auditPayload(t, au, "slices_integrated")
	if got, _ := p["slice_count"].(float64); int(got) != 3 {
		t.Errorf("slice_count = %v, want 3", p["slice_count"])
	}
	// All three integration merges recorded, ascending slice order (#1459).
	wantSHAs := []string{
		"mergesha-" + sliceBranch(parent.ID, 0),
		"mergesha-" + sliceBranch(parent.ID, 1),
		"mergesha-" + sliceBranch(parent.ID, 2),
	}
	if got := integrationSHAsFromPayload(p); !reflect.DeepEqual(got, wantSHAs) {
		t.Errorf("integration_commit_shas = %v, want %v", got, wantSHAs)
	}
}

// TestIntegrateSlices_SucceededChildMissingSliceIndex_FailsClosed pins the
// #4080 fail-closed rule: a SUCCEEDED decomposed child with no slice_index has
// no derivable slice branch, and skipping it (the pre-#4080 behaviour, which
// this test used to pin as TestIntegrateSlices_SkipsChildMissingSliceIndex)
// emitted a slices_integrated naming only the OTHER slices — a partial fan-in
// the parent then advanced on. The refusal must land BEFORE any GitHub write.
//
// MECHANISM: one valid succeeded slice plus the orphan. Under the old skip the
// call returns nil with ONE MergeBranch and a slices_integrated naming only
// the valid child, so each assertion below goes red on its own.
// COUNTERFACTUAL: restoring the `continue` body reddens all three.
func TestIntegrateSlices_SucceededChildMissingSliceIndex_FailsClosed(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	// A succeeded child with NO slice index — unreachable through
	// fanoutDecomposition (it sets DecomposedFrom and SliceIndex together),
	// so only a malformed legacy row looks like this.
	orphan, _ := rs.seed(t, "kuhlman-labs/fishhawk", int64Ptr(55), nil)
	orphan.DecomposedFrom = &parent.ID
	orphan.State = run.StateSucceeded

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err == nil {
		t.Fatal("IntegrateSlices err = nil, want a fail-closed refusal naming the slice-less succeeded child")
	}
	if conflict != nil {
		t.Errorf("conflict = %+v, want nil — a missing slice_index is not a merge conflict", conflict)
	}
	if !strings.Contains(err.Error(), orphan.ID.String()) || !strings.Contains(err.Error(), "no slice_index") {
		t.Errorf("err = %q, want it to name child %s and the missing slice_index", err, orphan.ID)
	}
	if len(gh.mergeCalls) != 0 || len(gh.createRefCalls) != 0 {
		t.Errorf("GitHub writes = merges %d / createRefs %d, want 0/0 — the refusal must precede every write",
			len(gh.mergeCalls), len(gh.createRefCalls))
	}
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category == "slices_integrated" {
			t.Errorf("a slices_integrated entry was emitted (%s); a fan-in that drops a slice must record nothing", e.Payload)
		}
	}
}

// TestSliceIntegrationUnavailable pins the shared integration-authority
// predicate (#4080, approval condition C3) per mode. The server's
// decomposed-parent acceptance gate stands down exactly when this reports a
// reason, so each mode is asserted here rather than only through the
// GracefulSkip fixture below.
func TestSliceIntegrationUnavailable(t *testing.T) {
	gh := &stubGitHub{}
	cases := []struct {
		name string
		o    *Orchestrator
		inst *int64
		want string
	}{
		{"nil orchestrator", nil, int64Ptr(55), "GitHub not configured"},
		{"nil GitHub", &Orchestrator{}, int64Ptr(55), "GitHub not configured"},
		{"nil installation id", &Orchestrator{GitHub: gh}, nil, "run has no installation_id"},
		{"zero installation id", &Orchestrator{GitHub: gh}, int64Ptr(0), "run has no installation_id"},
		{"available", &Orchestrator{GitHub: gh}, int64Ptr(55), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.o.SliceIntegrationUnavailable(&run.Run{InstallationID: tc.inst}); got != tc.want {
				t.Errorf("SliceIntegrationUnavailable = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIntegrateSlices_GracefulSkip(t *testing.T) {
	t.Run("github nil", func(t *testing.T) {
		rs := newStubRuns()
		o := &Orchestrator{Runs: rs} // no GitHub
		parent, _ := seedFanInParent(t, rs, int64Ptr(55))
		_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
		conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
		if err != nil || conflict != nil {
			t.Errorf("got (%v, %v), want (nil, nil) when GitHub unwired", conflict, err)
		}
	})
	t.Run("nil installation id", func(t *testing.T) {
		o, rs, gh := newOrchestrator(t)
		parent, _ := seedFanInParent(t, rs, nil) // nil installation
		_ = seedSucceededSlice(t, rs, parent.ID, nil, 0)
		conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
		if err != nil || conflict != nil {
			t.Errorf("got (%v, %v), want (nil, nil) when installation_id nil", conflict, err)
		}
		if len(gh.mergeCalls) != 0 || len(gh.createRefCalls) != 0 {
			t.Errorf("no GitHub writes expected on skip; merges=%d createRefs=%d", len(gh.mergeCalls), len(gh.createRefCalls))
		}
	})
	t.Run("zero children", func(t *testing.T) {
		o, rs, gh := newOrchestrator(t)
		parent, _ := seedFanInParent(t, rs, int64Ptr(55)) // no children seeded
		conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
		if err != nil || conflict != nil {
			t.Errorf("got (%v, %v), want (nil, nil) with zero children", conflict, err)
		}
		if len(gh.mergeCalls) != 0 {
			t.Errorf("merges = %d, want 0 with zero children", len(gh.mergeCalls))
		}
	})
}

func TestIntegrateSlices_BaseRefMissing_Errors(t *testing.T) {
	// A non-conflict error (the base ref does not resolve) must NOT mark
	// the parent succeeded — it surfaces so the next settle retries.
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	gh.branchSHAs = map[string]string{} // base "main" absent

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	_ = seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)

	conflict, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err == nil {
		t.Fatal("want an error when the base ref is absent")
	}
	if conflict != nil {
		t.Errorf("conflict = %+v, want nil (absent base is an error, not a conflict)", conflict)
	}
}

// TestAdvance_Fanout_ResolvesEffectiveMaxParallel drives the concurrency
// cap end-to-end (E24.6 / #1146): the decomposition.max_parallel knob is set
// in raw workflow YAML BYTES on run.WorkflowSpec, parsed by the REAL
// spec.ParseBytes inside fanoutIfDecomposed, and the resolved effective cap
// is asserted via the plan_decomposed audit payload — NOT a hand-built
// cached spec. It covers the precedence (per-workflow knob wins over the
// global default) and every degradation branch of resolveEffectiveMaxParallel
// (absent spec, unparseable spec, workflow-not-in-spec) all falling through
// to the global default.
func TestAdvance_Fanout_ResolvesEffectiveMaxParallel(t *testing.T) {
	const specWithKnob = `version: "0.6"
workflows:
  feature_change:
    decomposition:
      max_parallel: 2
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`
	const specNoKnob = `version: "0.6"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

	tests := []struct {
		name          string
		workflowSpec  string
		workflowID    string // override seed default "feature_change" when non-empty
		globalDefault int
		want          float64
	}{
		{
			// success branch: per-workflow knob (2) wins over the global (9).
			name:          "per-workflow knob wins over global",
			workflowSpec:  specWithKnob,
			globalDefault: 9,
			want:          2,
		},
		{
			// success branch, EffectiveMaxParallel fallthrough: no knob => global.
			name:          "no knob falls through to global default",
			workflowSpec:  specNoKnob,
			globalDefault: 5,
			want:          5,
		},
		{
			// branch 1: absent cached spec degrades to the global default.
			name:          "absent spec degrades to global default",
			workflowSpec:  "",
			globalDefault: 6,
			want:          6,
		},
		{
			// branch 2: unparseable spec degrades to the global default (WARN).
			name:          "unparseable spec degrades to global default",
			workflowSpec:  "this is not: valid: workflow: yaml: : :",
			globalDefault: 4,
			want:          4,
		},
		{
			// branch 3: workflow id not in the parsed spec degrades to global.
			name:          "workflow not in spec degrades to global default",
			workflowSpec:  specWithKnob,
			workflowID:    "not_feature_change",
			globalDefault: 3,
			want:          3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := newFanoutRunsRepo()
			parent, stages := rs.seed(t, "example/repo", nil, []stageSeed{
				{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
				{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
				{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStatePending},
			})
			parent.WorkflowSpec = []byte(tt.workflowSpec)
			if tt.workflowID != "" {
				parent.WorkflowID = tt.workflowID
			}
			planStage := stages[0]

			schemaV := "standard_v1"
			arts := &fakeArtifacts{
				byStage: map[uuid.UUID][]*artifact.Artifact{
					planStage.ID: {{
						ID:            uuid.New(),
						StageID:       planStage.ID,
						Kind:          artifact.KindPlan,
						SchemaVersion: &schemaV,
						Content:       decomposedPlanBytes(t, []string{"Part A", "Part B", "Part C"}),
						CreatedAt:     time.Now().UTC(),
					}},
				},
			}
			au := &recordingAudit{}
			o := &Orchestrator{
				Runs:                rs,
				Logger:              slog.Default(),
				Artifacts:           arts,
				Audit:               au,
				MaxParallelChildren: tt.globalDefault,
			}

			out, err := o.Advance(context.Background(), parent.ID)
			if err != nil {
				t.Fatalf("Advance: %v", err)
			}
			if out != OutcomeDecomposed {
				t.Fatalf("Advance outcome = %q, want %q", out, OutcomeDecomposed)
			}

			// All children are still minted — #1146 surfaces the cap, it does
			// not throttle the fan-out (that is E24.3 / #1143).
			if got := len(rs.createdRuns); got != 3 {
				t.Errorf("minted children = %d, want 3 (cap is surfaced, not enforced)", got)
			}

			payload := auditPayload(t, au, "plan_decomposed")
			got, ok := payload["effective_max_parallel"].(float64)
			if !ok {
				t.Fatalf("plan_decomposed payload missing effective_max_parallel: %v", payload)
			}
			if got != tt.want {
				t.Errorf("effective_max_parallel = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestAdvance_AcceptanceStage_DispatchesAndEmits pins E31.6 / #1534: unlike
// deploy, an acceptance-typed stage rides the ordinary agent dispatch path
// (pending → dispatched, NOT a pre-execution park) AND the orchestrator emits
// an acceptance_dispatched audit entry with a stage_id/sequence/executor
// payload so the living anchor renders the dispatch line.
func TestAdvance_AcceptanceStage_DispatchesAndEmits(t *testing.T) {
	rs := newStubRuns()
	gh := &stubGitHub{}
	ra := &recordingAudit{}
	o := &Orchestrator{Runs: rs, GitHub: gh, Audit: ra}
	_, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})

	out, err := o.Advance(context.Background(), stages[0].RunID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched", out)
	}
	// Ordinary agent path, NOT a deploy-style park.
	if stages[1].State != run.StageStateDispatched {
		t.Errorf("acceptance stage state = %q, want dispatched (no park)", stages[1].State)
	}
	if stages[1].State == run.StageStateAwaitingDeployApproval {
		t.Errorf("acceptance stage must not park at a deploy gate")
	}

	var dispatched []audit.ChainAppendParams
	for _, p := range ra.appended {
		if p.Category == "acceptance_dispatched" {
			dispatched = append(dispatched, p)
		}
	}
	if len(dispatched) != 1 {
		t.Fatalf("acceptance_dispatched entries = %d, want 1", len(dispatched))
	}
	entry := dispatched[0]
	if entry.StageID == nil || *entry.StageID != stages[1].ID {
		t.Errorf("acceptance_dispatched stage_id = %v, want %s", entry.StageID, stages[1].ID)
	}
	for _, want := range []string{
		fmt.Sprintf(`"stage_id":%q`, stages[1].ID.String()),
		`"executor":"agent"`,
		`"sequence":`,
	} {
		if !strings.Contains(string(entry.Payload), want) {
			t.Errorf("acceptance_dispatched payload missing %s: %s", want, entry.Payload)
		}
	}
}

// TestAdvance_AcceptanceStage_LocalLocked_ParksAndEmitsNoAnchor pins the
// `!parked` emit gate (E64.53 / #3174, failure mode m4): a run LOCKED to
// runner_kind=local parks its acceptance stage at awaiting_host_dispatch — no
// spawn has happened — so Advance must write ZERO acceptance_dispatched
// entries. The anchor for a local run is owned solely by the host-dispatch
// marker, which writes it at the moment of the spawn; an emit here would be a
// second anchor for the same episode, misreporting the dispatch count and
// shifting the review->dispatch latency boundary.
//
// Counterfactual (c2): deleting the `!parked` gate in Advance makes this test
// report 1 entry instead of 0.
func TestAdvance_AcceptanceStage_LocalLocked_ParksAndEmitsNoAnchor(t *testing.T) {
	rs := newStubRuns()
	gh := &stubGitHub{}
	ra := &recordingAudit{}
	o := &Orchestrator{Runs: rs, GitHub: gh, Audit: ra}
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	// Lock the run to the local channel: the acceptance stage parks rather than
	// spawning.
	r.RunnerKind = run.RunnerKindLocal
	r.RunnerKindResolved = true

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched {
		t.Errorf("Outcome = %q, want dispatched (the stage still advances)", out)
	}
	if stages[1].State != run.StageStateAwaitingHostDispatch {
		t.Fatalf("acceptance stage state = %q, want awaiting_host_dispatch (the #1912 local park)", stages[1].State)
	}
	var dispatched int
	for _, p := range ra.appended {
		if p.Category == "acceptance_dispatched" {
			dispatched++
		}
	}
	if dispatched != 0 {
		t.Errorf("acceptance_dispatched entries = %d, want 0 (a parked stage was never spawned; the host-dispatch marker owns the local anchor)", dispatched)
	}
}

// TestAdvance_AcceptanceStage_NilAudit_StillDispatches pins the best-effort
// emit: a nil-Audit orchestrator still dispatches the acceptance stage (the
// emit WARN-logs and never unwinds the dispatch).
func TestAdvance_AcceptanceStage_NilAudit_StillDispatches(t *testing.T) {
	o, rs, _ := newOrchestrator(t) // Audit is nil
	_, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	out, err := o.Advance(context.Background(), stages[0].RunID)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if out != OutcomeDispatched || stages[1].State != run.StageStateDispatched {
		t.Errorf("nil-audit acceptance dispatch: out=%q state=%q", out, stages[1].State)
	}
}

// acceptanceSkipPlanBytes builds a standard_v1 plan body with the given
// out_of_scope entries and acceptance_criteria (E38.3 / #1657 fixtures). Only
// the verification block is load-bearing for the skip predicate.
func acceptanceSkipPlanBytes(t *testing.T, outOfScope []string, criteria []map[string]any) []byte {
	t.Helper()
	verification := map[string]any{
		"test_strategy": "unit",
		"rollback_plan": "revert the PR",
	}
	if len(outOfScope) > 0 {
		verification["out_of_scope"] = outOfScope
	}
	if len(criteria) > 0 {
		verification["acceptance_criteria"] = criteria
	}
	b, err := json.Marshal(map[string]any{
		"plan_version": "standard_v1",
		"summary":      "ship the widget endpoint",
		"verification": verification,
	})
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	return b
}

// seedAcceptanceSkipRun seeds a plan(succeeded)+implement(succeeded)+review
// (succeeded)+acceptance(pending) run with the plan artifact under the plan
// stage, and returns the run, stages, and wired orchestrator (Artifacts +
// recordingAudit). It is the shared scaffold for the E38.3 skip + control legs.
func seedAcceptanceSkipRun(t *testing.T, planBytes []byte) (*run.Run, []*run.Stage, *stubRuns, *recordingAudit, *Orchestrator) {
	t.Helper()
	rs := newStubRuns()
	ra := &recordingAudit{}
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	schemaV := "standard_v1"
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		stages[0].ID: {{
			ID:            uuid.New(),
			StageID:       stages[0].ID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &schemaV,
			Content:       planBytes,
			CreatedAt:     time.Now().UTC(),
		}},
	}}
	o := &Orchestrator{Runs: rs, GitHub: &stubGitHub{}, Audit: ra, Artifacts: arts}
	return r, stages, rs, ra, o
}

func countAcceptanceCategory(ra *recordingAudit, category string) int {
	n := 0
	for _, p := range ra.appended {
		if p.Category == category {
			n++
		}
	}
	return n
}

// TestAdvance_AcceptanceSkippedOutOfScope pins the E38.3 (#1657) auto-terminate:
// when the approved plan declares verification.out_of_scope with ZERO
// acceptance_criteria, Advance walks the acceptance stage straight to succeeded
// (NOT dispatched), emits exactly one acceptance_skipped_out_of_scope entry (and
// NO acceptance_dispatched), and drives the run to succeeded in the same call.
// The two controls prove the predicate gates the behavior: a plan with a
// blocking criterion, or one with no out_of_scope, still dispatches acceptance.
func TestAdvance_AcceptanceSkippedOutOfScope(t *testing.T) {
	t.Run("out_of_scope + zero criteria -> auto-terminated", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, []string{"deletion deferred to a follow-up"}, nil)
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)

		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if out != OutcomeRunCompleted {
			t.Errorf("Outcome = %q, want run_completed (the skip re-enters Advance to complete the run)", out)
		}
		if stages[3].State != run.StageStateSucceeded {
			t.Errorf("acceptance stage state = %q, want succeeded (auto-terminated, NOT dispatched)", stages[3].State)
		}
		if r.State != run.StateSucceeded {
			t.Errorf("run state = %q, want succeeded", r.State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_skipped_out_of_scope"); n != 1 {
			t.Fatalf("acceptance_skipped_out_of_scope entries = %d, want 1", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_dispatched"); n != 0 {
			t.Errorf("acceptance_dispatched entries = %d, want 0 on the skip path", n)
		}
		// The marker payload carries the stage id + out_of_scope_count.
		var marker audit.ChainAppendParams
		for _, p := range ra.appended {
			if p.Category == "acceptance_skipped_out_of_scope" {
				marker = p
			}
		}
		if marker.StageID == nil || *marker.StageID != stages[3].ID {
			t.Errorf("skip marker stage_id = %v, want the acceptance stage %s", marker.StageID, stages[3].ID)
		}
		if !strings.Contains(string(marker.Payload), `"out_of_scope_count":1`) {
			t.Errorf("skip marker payload missing out_of_scope_count: %s", marker.Payload)
		}
	})

	t.Run("out_of_scope + a blocking criterion -> still dispatches", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t,
			[]string{"deletion deferred"},
			[]map[string]any{{"id": "ac-1", "statement": "POST returns 201", "source": "explicit", "source_ref": "#1", "blocking": true}})
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)

		if _, err := o.Advance(context.Background(), r.ID); err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if stages[3].State != run.StageStateDispatched {
			t.Errorf("acceptance stage state = %q, want dispatched (criteria present -> not skippable)", stages[3].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_skipped_out_of_scope"); n != 0 {
			t.Errorf("acceptance_skipped_out_of_scope entries = %d, want 0 when a criterion is present", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_dispatched"); n != 1 {
			t.Errorf("acceptance_dispatched entries = %d, want 1 (operator-dispatched path)", n)
		}
	})

	// Control: a drivable blocking criterion with NO out_of_scope is neither
	// E38.3-skippable (out_of_scope==0) NOR #1728 short-circuitable
	// (acceptance_criteria>0) — it still dispatches to the operator/agent path.
	// (Was "no out_of_scope -> still dispatches" with an empty plan; that empty
	// plan now SHORT-CIRCUITS under #1728, asserted separately.)
	t.Run("drivable blocking criterion, no out_of_scope -> still dispatches", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil,
			[]map[string]any{{"id": "ac-1", "statement": "POST returns 201", "source": "explicit", "source_ref": "#1", "blocking": true}})
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)

		if _, err := o.Advance(context.Background(), r.ID); err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if stages[3].State != run.StageStateDispatched {
			t.Errorf("acceptance stage state = %q, want dispatched (criteria present, no out_of_scope -> neither skip fires)", stages[3].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_skipped_out_of_scope"); n != 0 {
			t.Errorf("acceptance_skipped_out_of_scope entries = %d, want 0", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded entries = %d, want 0 at dispatch (no short-circuit)", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_dispatched"); n != 1 {
			t.Errorf("acceptance_dispatched entries = %d, want 1", n)
		}
	})

	// Defensive branch: a plan artifact that cannot be decoded surfaces the
	// load error rather than silently dispatching (or silently skipping) — the
	// acceptance stage stays pending, no transition, no marker.
	t.Run("unparseable plan artifact -> load error surfaces", func(t *testing.T) {
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, []byte(`{not valid json`))

		if _, err := o.Advance(context.Background(), r.ID); err == nil {
			t.Fatal("Advance must surface the plan-load error, not silently dispatch")
		}
		if stages[3].State != run.StageStatePending {
			t.Errorf("acceptance stage state = %q, want pending (load error -> no transition)", stages[3].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_skipped_out_of_scope"); n != 0 {
			t.Errorf("acceptance_skipped_out_of_scope entries = %d, want 0 on a load error", n)
		}
	})

	// Defensive branch: a nil Audit is best-effort — the skip still walks the
	// acceptance stage to succeeded and completes the run (the emit WARN-logs
	// and never unwinds), mirroring emitAcceptanceDispatched's nil-Audit posture.
	t.Run("nil audit -> still auto-terminates", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, []string{"deletion deferred"}, nil)
		r, stages, _, _, o := seedAcceptanceSkipRun(t, planBytes)
		o.Audit = nil

		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if out != OutcomeRunCompleted || stages[3].State != run.StageStateSucceeded || r.State != run.StateSucceeded {
			t.Errorf("nil-audit skip: out=%q acceptance=%q run=%q, want run_completed/succeeded/succeeded", out, stages[3].State, r.State)
		}
	})
}

// TestAdvance_AcceptanceShortCircuitEmptyCriteria pins the #1728 (E41.5)
// pre-spawn short-circuit: when the approved plan declares ZERO
// acceptance_criteria AND ZERO out_of_scope, Advance walks the acceptance stage
// straight to succeeded (NOT dispatched), records exactly one
// acceptance_outcome_recorded verdict=passed carrying basis=empty-criteria (and
// NO acceptance_dispatched, NO acceptance_skipped_out_of_scope marker), and
// drives the run to succeeded in the same call. The nil-Audit subtest pins the
// best-effort emit: the walk still completes the run without an appended entry.
func TestAdvance_AcceptanceShortCircuitEmptyCriteria(t *testing.T) {
	t.Run("zero criteria + zero out_of_scope -> short-circuit records verdict", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, nil)
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)

		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if out != OutcomeRunCompleted {
			t.Errorf("Outcome = %q, want run_completed (the short-circuit re-enters Advance to complete the run)", out)
		}
		if stages[3].State != run.StageStateSucceeded {
			t.Errorf("acceptance stage state = %q, want succeeded (short-circuited, NOT dispatched)", stages[3].State)
		}
		if r.State != run.StateSucceeded {
			t.Errorf("run state = %q, want succeeded", r.State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_dispatched"); n != 0 {
			t.Errorf("acceptance_dispatched entries = %d, want 0 on the short-circuit path", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_skipped_out_of_scope"); n != 0 {
			t.Errorf("acceptance_skipped_out_of_scope entries = %d, want 0 (empty-criteria records a verdict, not a skip marker)", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 1 {
			t.Fatalf("acceptance_outcome_recorded entries = %d, want 1", n)
		}
		var verdict audit.ChainAppendParams
		for _, p := range ra.appended {
			if p.Category == "acceptance_outcome_recorded" {
				verdict = p
			}
		}
		if verdict.StageID == nil || *verdict.StageID != stages[3].ID {
			t.Errorf("verdict stage_id = %v, want the acceptance stage %s", verdict.StageID, stages[3].ID)
		}
		for _, want := range []string{
			// #2347: INVERTED from the pre-change `"verdict":"passed"` /
			// `"outcome":"accepted"`. An empty-criteria short-circuit verified
			// exactly zero criteria — recording a pass certified nothing.
			fmt.Sprintf(`"verdict":%q`, plan.AcceptanceVerdictNotValidated),
			fmt.Sprintf(`"outcome":%q`, plan.AcceptanceOutcomeNotValidated),
			`"criteria_total":0`,
			fmt.Sprintf("%q:%q", plan.AcceptanceBasisKey, plan.AcceptanceBasisEmptyCriteria),
			fmt.Sprintf("%q:0", plan.AcceptanceCriteriaLiveValidationKey),
		} {
			if !strings.Contains(string(verdict.Payload), want) {
				t.Errorf("acceptance_outcome_recorded payload missing %s: %s", want, verdict.Payload)
			}
		}
		// Regression pin for the exact defect #2347 closes: the short-circuit must
		// NEVER emit the validator-shipped pass vocabulary.
		for _, forbidden := range []string{`"verdict":"passed"`, `"outcome":"accepted"`} {
			if strings.Contains(string(verdict.Payload), forbidden) {
				t.Errorf("acceptance_outcome_recorded payload contains %s — a short-circuit that verified ZERO criteria must not record a pass (#2347): %s", forbidden, verdict.Payload)
			}
		}
		// #4846: head_sha rides only a decomposed parent's verdict; an ordinary
		// run's payload carries no head_sha key.
		if strings.Contains(string(verdict.Payload), `"head_sha"`) {
			t.Errorf("ordinary short-circuit verdict carries head_sha (#4846 binds it to decomposed parents only): %s", verdict.Payload)
		}
	})

	// Defensive branch: a nil Audit is best-effort — the short-circuit still
	// walks the acceptance stage to succeeded and completes the run (the emit
	// WARN-logs and never unwinds), mirroring the E38.3 nil-Audit posture.
	t.Run("nil audit -> still short-circuits", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, nil)
		r, stages, _, _, o := seedAcceptanceSkipRun(t, planBytes)
		o.Audit = nil

		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if out != OutcomeRunCompleted || stages[3].State != run.StageStateSucceeded || r.State != run.StateSucceeded {
			t.Errorf("nil-audit short-circuit: out=%q acceptance=%q run=%q, want run_completed/succeeded/succeeded", out, stages[3].State, r.State)
		}
	})
}

// TestAdvance_AcceptanceShortCircuitAllSkipWithBasis pins the #1748 (E41.6)
// pre-spawn short-circuit: when EVERY acceptance criterion carries
// skip_expected with a non-empty expectation_basis, Advance walks the acceptance
// stage straight to succeeded (NOT dispatched), records exactly one
// acceptance_outcome_recorded verdict=passed carrying basis=all-skip-with-basis
// with criteria_total/criteria_skipped == N (and NO acceptance_dispatched, NO
// skip marker, NO preview), and drives the run to succeeded in the same call.
// The mixed control (one drivable criterion) proves the predicate gates the
// behavior: it takes the normal operator-dispatched path with no short-circuit
// entry.
func TestAdvance_AcceptanceShortCircuitAllSkipWithBasis(t *testing.T) {
	allSkip := []map[string]any{
		{"id": "webhook-fires", "statement": "webhook fires on close", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in webhook_integration_test.go with a fake"},
		{"id": "issue-closes", "statement": "issue auto-closes", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in closer_e2e_test.go"},
	}

	t.Run("every criterion skip_expected with basis -> short-circuit records verdict", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)

		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if out != OutcomeRunCompleted {
			t.Errorf("Outcome = %q, want run_completed (the short-circuit re-enters Advance to complete the run)", out)
		}
		if stages[3].State != run.StageStateSucceeded {
			t.Errorf("acceptance stage state = %q, want succeeded (short-circuited, NOT dispatched)", stages[3].State)
		}
		if r.State != run.StateSucceeded {
			t.Errorf("run state = %q, want succeeded", r.State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_dispatched"); n != 0 {
			t.Errorf("acceptance_dispatched entries = %d, want 0 on the short-circuit path", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_skipped_out_of_scope"); n != 0 {
			t.Errorf("acceptance_skipped_out_of_scope entries = %d, want 0 (all-skip records a verdict, not a skip marker)", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 1 {
			t.Fatalf("acceptance_outcome_recorded entries = %d, want 1", n)
		}
		var verdict audit.ChainAppendParams
		for _, p := range ra.appended {
			if p.Category == "acceptance_outcome_recorded" {
				verdict = p
			}
		}
		if verdict.StageID == nil || *verdict.StageID != stages[3].ID {
			t.Errorf("verdict stage_id = %v, want the acceptance stage %s", verdict.StageID, stages[3].ID)
		}
		for _, want := range []string{
			// #2347: INVERTED from the pre-change `"verdict":"passed"` /
			// `"outcome":"accepted"`. Every criterion was skip-expected, so the
			// stage verified zero of the two — the recorded verdict says so.
			fmt.Sprintf(`"verdict":%q`, plan.AcceptanceVerdictNotValidated),
			fmt.Sprintf(`"outcome":%q`, plan.AcceptanceOutcomeNotValidated),
			`"criteria_total":2`,
			`"criteria_skipped":2`,
			`"criteria_passed":0`,
			`"criteria_failed":0`,
			fmt.Sprintf("%q:%q", plan.AcceptanceBasisKey, plan.AcceptanceBasisAllSkipWithBasis),
		} {
			if !strings.Contains(string(verdict.Payload), want) {
				t.Errorf("acceptance_outcome_recorded payload missing %s: %s", want, verdict.Payload)
			}
		}
		for _, forbidden := range []string{`"verdict":"passed"`, `"outcome":"accepted"`} {
			if strings.Contains(string(verdict.Payload), forbidden) {
				t.Errorf("acceptance_outcome_recorded payload contains %s — a short-circuit that verified ZERO criteria must not record a pass (#2347): %s", forbidden, verdict.Payload)
			}
		}
		// #4846: head_sha rides only a decomposed parent's verdict; an ordinary
		// run's payload carries no head_sha key.
		if strings.Contains(string(verdict.Payload), `"head_sha"`) {
			t.Errorf("ordinary short-circuit verdict carries head_sha (#4846 binds it to decomposed parents only): %s", verdict.Payload)
		}
	})

	// #2347 / binding condition 2: criteria_live_validation is what distinguishes
	// a skip carrying a TRACKED operator-validation walk (#2338 / #2345) from one
	// skipped on any other basis — the part of a not-validated outcome an operator
	// actually acts on. Two otherwise-identical all-skip plans differing ONLY in
	// requires_live_validation must record different counts.
	t.Run("criteria_live_validation counts requires_live_validation criteria", func(t *testing.T) {
		withLive := []map[string]any{
			{"id": "webhook-fires", "statement": "webhook fires on close", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in webhook_integration_test.go with a fake", "requires_live_validation": true},
			{"id": "issue-closes", "statement": "issue auto-closes", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in closer_e2e_test.go"},
		}
		for _, tc := range []struct {
			name     string
			criteria []map[string]any
			want     string
		}{
			{"one requires_live_validation", withLive, fmt.Sprintf("%q:1", plan.AcceptanceCriteriaLiveValidationKey)},
			{"none require live validation", allSkip, fmt.Sprintf("%q:0", plan.AcceptanceCriteriaLiveValidationKey)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				planBytes := acceptanceSkipPlanBytes(t, nil, tc.criteria)
				r, _, _, ra, o := seedAcceptanceSkipRun(t, planBytes)
				if _, err := o.Advance(context.Background(), r.ID); err != nil {
					t.Fatalf("Advance: %v", err)
				}
				var verdict audit.ChainAppendParams
				for _, p := range ra.appended {
					if p.Category == "acceptance_outcome_recorded" {
						verdict = p
					}
				}
				if !strings.Contains(string(verdict.Payload), tc.want) {
					t.Errorf("acceptance_outcome_recorded payload missing %s: %s", tc.want, verdict.Payload)
				}
			})
		}
	})

	// Control: one drivable criterion (no marker) among skip-expected ones is
	// NOT all-skip-with-basis (nor empty-criteria, nor out_of_scope) -> normal
	// dispatch, no short-circuit entry.
	t.Run("mixed: one drivable criterion -> still dispatches", func(t *testing.T) {
		mixed := []map[string]any{
			allSkip[0],
			{"id": "get-returns-200", "statement": "GET returns 200", "source": "explicit", "source_ref": "#1", "blocking": true},
		}
		planBytes := acceptanceSkipPlanBytes(t, nil, mixed)
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)

		if _, err := o.Advance(context.Background(), r.ID); err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if stages[3].State != run.StageStateDispatched {
			t.Errorf("acceptance stage state = %q, want dispatched (a drivable criterion -> not short-circuitable)", stages[3].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded entries = %d, want 0 at dispatch (no short-circuit)", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_dispatched"); n != 1 {
			t.Errorf("acceptance_dispatched entries = %d, want 1 (operator-dispatched path)", n)
		}
	})

	// Defensive branch: a nil Audit is best-effort — the short-circuit still
	// walks the acceptance stage to succeeded and completes the run.
	t.Run("nil audit -> still short-circuits", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, _, _, o := seedAcceptanceSkipRun(t, planBytes)
		o.Audit = nil

		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if out != OutcomeRunCompleted || stages[3].State != run.StageStateSucceeded || r.State != run.StateSucceeded {
			t.Errorf("nil-audit short-circuit: out=%q acceptance=%q run=%q, want run_completed/succeeded/succeeded", out, stages[3].State, r.State)
		}
	})
}

// seedAcceptanceSkipRunWithAcceptanceState is seedAcceptanceSkipRun with the
// acceptance stage seeded in an explicit state (the parked-'dispatched' host-
// dispatch case, #1928). It returns the run, stages, stub, audit, and wired
// orchestrator.
func seedAcceptanceSkipRunWithAcceptanceState(t *testing.T, planBytes []byte, acceptanceState run.StageState) (*run.Run, []*run.Stage, *stubRuns, *recordingAudit, *Orchestrator) {
	t.Helper()
	rs := newStubRuns()
	ra := &recordingAudit{}
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: acceptanceState},
	})
	schemaV := "standard_v1"
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		stages[0].ID: {{
			ID:            uuid.New(),
			StageID:       stages[0].ID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &schemaV,
			Content:       planBytes,
			CreatedAt:     time.Now().UTC(),
		}},
	}}
	o := &Orchestrator{Runs: rs, GitHub: &stubGitHub{}, Audit: ra, Artifacts: arts}
	return r, stages, rs, ra, o
}

// TestTryShortCircuitAcceptance pins the exported entry point the acceptance-
// admission endpoint calls at initial host dispatch (#1928): it settles an
// all-skip-with-basis / empty-criteria / out-of-scope acceptance stage straight
// to succeeded (from pending OR the parked 'dispatched' state), fires NO
// dispatch, and re-enters Advance to roll the run to succeeded — while a
// mixed-criteria plan, a non-acceptance stage, and an already-terminal stage all
// no-op with no state change.
func TestTryShortCircuitAcceptance(t *testing.T) {
	allSkip := []map[string]any{
		{"id": "webhook-fires", "statement": "webhook fires on close", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in webhook_integration_test.go with a fake"},
		{"id": "issue-closes", "statement": "issue auto-closes", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in closer_e2e_test.go"},
	}

	// (a) all-skip-with-basis + pending acceptance stage settles to succeeded,
	// records the verdict, fires NO dispatch, rolls the run to succeeded.
	t.Run("all-skip-with-basis pending -> short-circuits", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)

		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false on an all-skip short-circuit hit")
		}
		if sc == nil {
			t.Fatal("short-circuit = nil, want a hit")
		}
		if sc.Kind != AcceptanceShortCircuitAllSkipWithBasis || sc.Basis != plan.AcceptanceBasisAllSkipWithBasis || sc.CriteriaTotal != 2 {
			t.Errorf("short-circuit = %+v, want kind=%s basis=%s total=2", sc, AcceptanceShortCircuitAllSkipWithBasis, plan.AcceptanceBasisAllSkipWithBasis)
		}
		if stages[3].State != run.StageStateSucceeded {
			t.Errorf("acceptance stage = %q, want succeeded", stages[3].State)
		}
		if r.State != run.StateSucceeded {
			t.Errorf("run state = %q, want succeeded (Advance re-entered)", r.State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_dispatched"); n != 0 {
			t.Errorf("acceptance_dispatched = %d, want 0", n)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 1 {
			t.Errorf("acceptance_outcome_recorded = %d, want 1", n)
		}
		// #4846: an ordinary run's admission verdict carries no head_sha key.
		for _, e := range ra.appended {
			if e.Category == "acceptance_outcome_recorded" && strings.Contains(string(e.Payload), `"head_sha"`) {
				t.Errorf("ordinary admission verdict carries head_sha (#4846 binds it to decomposed parents only): %s", e.Payload)
			}
		}
	})

	// (b) #1936 (failure mode a: dispatched-non-admissible): a 'dispatched'
	// acceptance stage is NO LONGER admissible. Post-#1912 'dispatched' means the
	// host-dispatch marker already stamped a spawn attempt, so short-circuiting it
	// under a live runner is exactly the double-drive #1936 closes. It must now
	// no-op — (nil, false, nil), ZERO stage transitions, ZERO verdict audits — and
	// degrade to the normal operator-dispatched spawn path.
	t.Run("dispatched-park -> non-admissible no-op (double-drive fence)", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, rs, ra, o := seedAcceptanceSkipRunWithAcceptanceState(t, planBytes, run.StageStateDispatched)

		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (dispatched is non-admissible post-#1936)", sc)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false on a non-admissible 'dispatched' stage")
		}
		if stages[3].State != run.StageStateDispatched {
			t.Errorf("acceptance stage = %q, want dispatched (untouched — no state change)", stages[3].State)
		}
		for _, tr := range rs.stageTransitions {
			if tr.StageID == stages[3].ID {
				t.Errorf("stage was transitioned to %q; want ZERO transitions on a non-admissible no-op", tr.To)
			}
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded = %d, want 0 (no walk fired)", n)
		}
	})

	// (b2) #1912: the stage starts parked in 'awaiting_host_dispatch' (the new
	// local host-dispatch park, replacing the conflated 'dispatched'): the walk
	// starts from awaiting_host_dispatch and still settles to succeeded without
	// re-issuing the already-passed pending->awaiting_host_dispatch transition.
	t.Run("all-skip-with-basis awaiting_host_dispatch-park -> short-circuits", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, rs, ra, o := seedAcceptanceSkipRunWithAcceptanceState(t, planBytes, run.StageStateAwaitingHostDispatch)

		sc, _, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc == nil || sc.Kind != AcceptanceShortCircuitAllSkipWithBasis {
			t.Fatalf("short-circuit = %+v, want an all-skip-with-basis hit", sc)
		}
		if stages[3].State != run.StageStateSucceeded {
			t.Errorf("acceptance stage = %q, want succeeded", stages[3].State)
		}
		if r.State != run.StateSucceeded {
			t.Errorf("run state = %q, want succeeded", r.State)
		}
		// The walk must NOT re-issue the already-passed pending->awaiting_host_dispatch
		// transition: it starts at dispatched.
		for _, tr := range rs.stageTransitions {
			if tr.StageID == stages[3].ID && tr.To == run.StageStateAwaitingHostDispatch {
				t.Errorf("walk re-issued pending->awaiting_host_dispatch for a stage already parked")
			}
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 1 {
			t.Errorf("acceptance_outcome_recorded = %d, want 1", n)
		}
	})

	// (c) empty-criteria + out-of-scope parity — both other disjoint predicates
	// settle through the same exported entry point.
	t.Run("empty-criteria pending -> short-circuits", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, nil)
		r, stages, _, _, o := seedAcceptanceSkipRun(t, planBytes)
		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false on an empty-criteria short-circuit hit")
		}
		if sc == nil || sc.Kind != AcceptanceShortCircuitEmptyCriteria {
			t.Fatalf("short-circuit = %+v, want an empty-criteria hit", sc)
		}
		if stages[3].State != run.StageStateSucceeded || r.State != run.StateSucceeded {
			t.Errorf("acceptance=%q run=%q, want succeeded/succeeded", stages[3].State, r.State)
		}
	})
	t.Run("out-of-scope pending -> short-circuits", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, []string{"deletion deferred to a follow-up"}, nil)
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)
		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false on an out-of-scope short-circuit hit")
		}
		if sc == nil || sc.Kind != AcceptanceShortCircuitOutOfScope {
			t.Fatalf("short-circuit = %+v, want an out-of-scope hit", sc)
		}
		if n := countAcceptanceCategory(ra, "acceptance_skipped_out_of_scope"); n != 1 {
			t.Errorf("acceptance_skipped_out_of_scope = %d, want 1", n)
		}
		if stages[3].State != run.StageStateSucceeded || r.State != run.StateSucceeded {
			t.Errorf("acceptance=%q run=%q, want succeeded/succeeded", stages[3].State, r.State)
		}
	})

	// (d) mixed-criteria plan (one drivable criterion) returns nil and leaves the
	// stage untouched (short_circuited:false at the endpoint).
	t.Run("mixed criteria -> nil no-op", func(t *testing.T) {
		mixed := []map[string]any{
			allSkip[0],
			{"id": "get-returns-200", "statement": "GET returns 200", "source": "explicit", "source_ref": "#1", "blocking": true},
		}
		planBytes := acceptanceSkipPlanBytes(t, nil, mixed)
		r, stages, _, ra, o := seedAcceptanceSkipRun(t, planBytes)
		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (mixed criteria)", sc)
		}
		if !liveReq {
			t.Error("liveValidationRequired = false, want true on a mixed-criteria plan (at least one criterion needs a live target)")
		}
		if stages[3].State != run.StageStatePending {
			t.Errorf("acceptance stage = %q, want pending (untouched)", stages[3].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded = %d, want 0", n)
		}
	})

	// (e) a non-acceptance stage id -> nil no-op, no state change.
	t.Run("non-acceptance stage -> nil no-op", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, _, _, o := seedAcceptanceSkipRun(t, planBytes)
		// stages[1] is the implement stage (already succeeded).
		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[1].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (non-acceptance stage)", sc)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false for a non-acceptance stage")
		}
	})

	// (f) an already-terminal (succeeded) acceptance stage -> nil no-op: a
	// non-admissible state is short_circuited:false, never a re-settle.
	t.Run("already-terminal acceptance -> nil no-op", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, _, ra, o := seedAcceptanceSkipRunWithAcceptanceState(t, planBytes, run.StageStateSucceeded)
		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (already terminal)", sc)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false for an already-settled acceptance stage")
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded = %d, want 0", n)
		}
	})

	// (g) an unknown stage id -> nil no-op.
	t.Run("unknown stage -> nil no-op", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, _, _, _, o := seedAcceptanceSkipRun(t, planBytes)
		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, uuid.New())
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (unknown stage)", sc)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false for an unknown stage id")
		}
	})

	// (h) a run with NO approved plan artifact -> nil no-op with
	// liveValidationRequired false: the endpoint can't report needs_target when
	// it can't load the plan (it renders a plain short_circuited:false).
	t.Run("nil plan -> nil no-op, live-validation false", func(t *testing.T) {
		rs := newStubRuns()
		ra := &recordingAudit{}
		r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
			{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
			{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
			{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStateSucceeded},
			{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
		})
		// Artifacts wired but no plan artifact seeded -> loadApprovedPlan returns nil.
		arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{}}
		o := &Orchestrator{Runs: rs, GitHub: &stubGitHub{}, Audit: ra, Artifacts: arts}
		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (nil plan)", sc)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false when the approved plan could not be loaded")
		}
		if stages[3].State != run.StageStatePending {
			t.Errorf("acceptance stage = %q, want pending (untouched)", stages[3].State)
		}
	})
}

// seedRecoveryChildAcceptanceRun seeds a PARENT run carrying a plan stage +
// standard_v1 plan artifact and a plan-stageless recovery CHILD (ParentRunID =
// parent.ID) whose only stages are implement(succeeded)+review(succeeded)+
// acceptance(acceptanceState). The child has NO plan stage of its own, so the
// approved plan resolves ONLY via the ParentRunID walk (#2028). When
// seedParentPlan is false the parent carries no plan stage either, so the walk
// exhausts to no ancestor plan (the no-ancestor-plan guard fixture). Returns the
// child run, the child's stages, the shared stub, the audit fake, and the wired
// orchestrator.
func seedRecoveryChildAcceptanceRun(t *testing.T, planBytes []byte, acceptanceState run.StageState, seedParentPlan bool) (*run.Run, []*run.Stage, *stubRuns, *recordingAudit, *Orchestrator) {
	t.Helper()
	rs := newStubRuns()
	ra := &recordingAudit{}
	parentStageSeeds := []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStateSucceeded},
	}
	if seedParentPlan {
		parentStageSeeds = append([]stageSeed{
			{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		}, parentStageSeeds...)
	}
	parent, parentStages := rs.seed(t, "x/y", int64Ptr(42), parentStageSeeds)
	child, childStages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, ExecutorRef: "human", State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: acceptanceState},
	})
	child.ParentRunID = &parent.ID
	byStage := map[uuid.UUID][]*artifact.Artifact{}
	if seedParentPlan {
		schemaV := "standard_v1"
		byStage[parentStages[0].ID] = []*artifact.Artifact{{
			ID:            uuid.New(),
			StageID:       parentStages[0].ID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &schemaV,
			Content:       planBytes,
			CreatedAt:     time.Now().UTC(),
		}}
	}
	o := &Orchestrator{Runs: rs, GitHub: &stubGitHub{}, Audit: ra, Artifacts: &fakeArtifacts{byStage: byStage}}
	return child, childStages, rs, ra, o
}

// TestTryShortCircuitAcceptance_RecoveryChildParentWalk pins the #2028
// load-bearing fix: a plan-stageless recovery child resolves its ancestor's
// approved plan via loadApprovedPlanWalkingParents, so BOTH liveValidationRequired
// AND the short-circuit predicates evaluate against the walked ancestor plan
// rather than falling through to approvedPlan==nil -> liveValidationRequired=false.
func TestTryShortCircuitAcceptance_RecoveryChildParentWalk(t *testing.T) {
	allSkip := []map[string]any{
		{"id": "webhook-fires", "statement": "webhook fires on close", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in webhook_integration_test.go with a fake"},
		{"id": "issue-closes", "statement": "issue auto-closes", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in closer_e2e_test.go"},
	}

	// (a) mixed-criteria ancestor plan -> the recovery child needs a live target:
	// nil short-circuit, liveValidationRequired TRUE (resolved via the parent
	// walk), the acceptance stage untouched. The load-bearing distinction: the
	// child's OWN stages (loadApprovedPlan) resolve NO plan, so without the walk
	// liveValidationRequired would be false.
	t.Run("mixed-criteria ancestor -> live-validation via parent walk", func(t *testing.T) {
		mixed := []map[string]any{
			allSkip[0],
			{"id": "get-returns-200", "statement": "GET returns 200", "source": "explicit", "source_ref": "#1", "blocking": true},
		}
		planBytes := acceptanceSkipPlanBytes(t, nil, mixed)
		child, childStages, _, ra, o := seedRecoveryChildAcceptanceRun(t, planBytes, run.StageStatePending, true)

		// Load-bearing pin: the child's OWN stages carry no plan, so the pre-fix
		// loadApprovedPlan path resolves nil (liveValidationRequired would be false);
		// only the parent walk resolves the ancestor plan.
		ownPlan, _, err := o.loadApprovedPlan(context.Background(), childStages)
		if err != nil {
			t.Fatalf("loadApprovedPlan(own): %v", err)
		}
		if ownPlan != nil {
			t.Fatalf("loadApprovedPlan(own child stages) = non-nil, want nil (child has no plan stage)")
		}

		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), child.ID, childStages[2].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (mixed criteria needs a live target)", sc)
		}
		if !liveReq {
			t.Error("liveValidationRequired = false, want true (ancestor plan resolved via the parent walk)")
		}
		if childStages[2].State != run.StageStatePending {
			t.Errorf("acceptance stage = %q, want pending (untouched)", childStages[2].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded = %d, want 0 (no state change)", n)
		}
	})

	// (b) all-skip-with-basis ancestor plan -> the recovery child short-circuits to
	// succeeded through the walked ancestor plan, exactly as a plan-bearing run.
	t.Run("all-skip ancestor -> short-circuits via parent walk", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		child, childStages, _, ra, o := seedRecoveryChildAcceptanceRun(t, planBytes, run.StageStatePending, true)

		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), child.ID, childStages[2].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false on an all-skip short-circuit hit")
		}
		if sc == nil || sc.Kind != AcceptanceShortCircuitAllSkipWithBasis || sc.CriteriaTotal != 2 {
			t.Fatalf("short-circuit = %+v, want an all-skip-with-basis hit (total=2)", sc)
		}
		if childStages[2].State != run.StageStateSucceeded {
			t.Errorf("acceptance stage = %q, want succeeded", childStages[2].State)
		}
		if child.State != run.StateSucceeded {
			t.Errorf("child run state = %q, want succeeded (Advance re-entered)", child.State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 1 {
			t.Errorf("acceptance_outcome_recorded = %d, want 1", n)
		}
	})

	// (c) no-ancestor-plan guard: a recovery child whose ancestor chain carries no
	// resolvable plan (parent has no plan stage either) -> (nil, false, nil), no
	// error, no state change — the depth-bounded walk exhausts to nil.
	t.Run("no ancestor plan -> nil no-op", func(t *testing.T) {
		child, childStages, _, ra, o := seedRecoveryChildAcceptanceRun(t, nil, run.StageStatePending, false)

		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), child.ID, childStages[2].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (no ancestor plan)", sc)
		}
		if liveReq {
			t.Error("liveValidationRequired = true, want false when no ancestor carries a plan")
		}
		if childStages[2].State != run.StageStatePending {
			t.Errorf("acceptance stage = %q, want pending (untouched)", childStages[2].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded = %d, want 0", n)
		}
	})
}

// TestLoadApprovedPlanWalkingParents_ErrorBranches pins the three error/edge
// branches of the orchestrator-side parent walk (#2028) that the
// short-circuit subtests above do not reach: the ListStagesForRun IO error, the
// GetRun IO error, and the corrupt-parent cycle bounded by acceptancePlanChainDepth.
// It mirrors the coverage the analogous server-side walk
// (resolveAcceptanceExpectedHeadSHAWalkingParents) carries for its GetRun-error
// and cycle/depth-cap branches, closing the pre-fix asymmetry.
func TestLoadApprovedPlanWalkingParents_ErrorBranches(t *testing.T) {
	// (a) a parent-walk ListStagesForRun IO error propagates (the child's OWN
	// stages resolve no plan, so the walk fetches the parent's stages and that
	// read fails).
	t.Run("ListStagesForRun error in parent walk propagates", func(t *testing.T) {
		child, childStages, rs, _, o := seedRecoveryChildAcceptanceRun(t, nil, run.StageStatePending, false)
		boom := errors.New("boom: list stages")
		rs.listStagesErrIDs = map[uuid.UUID]error{*child.ParentRunID: boom}

		p, id, err := o.loadApprovedPlanWalkingParents(context.Background(), child, childStages)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want wrapped %v", err, boom)
		}
		if p != nil || id != uuid.Nil {
			t.Errorf("plan/id = %v/%v, want nil/Nil on IO error", p, id)
		}
	})

	// (b) a parent-walk GetRun IO error propagates (parent stages list fine and
	// carry no plan, so the walk reaches the GetRun that resolves the next hop).
	t.Run("GetRun error in parent walk propagates", func(t *testing.T) {
		child, childStages, rs, _, o := seedRecoveryChildAcceptanceRun(t, nil, run.StageStatePending, false)
		boom := errors.New("boom: get run")
		rs.getRunErr = boom

		p, id, err := o.loadApprovedPlanWalkingParents(context.Background(), child, childStages)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want wrapped %v", err, boom)
		}
		if p != nil || id != uuid.Nil {
			t.Errorf("plan/id = %v/%v, want nil/Nil on IO error", p, id)
		}
	})

	// (c) a corrupt parent cycle (parent.ParentRunID points back at itself, no
	// plan anywhere) is bounded by acceptancePlanChainDepth: the walk exhausts to
	// (nil, Nil, nil) via the depth-cap warn-and-return path rather than looping
	// forever.
	t.Run("corrupt parent cycle bounded by depth cap", func(t *testing.T) {
		child, childStages, rs, _, o := seedRecoveryChildAcceptanceRun(t, nil, run.StageStatePending, false)
		parent := rs.runs[*child.ParentRunID]
		parent.ParentRunID = &parent.ID // self-cycle: every hop returns to the parent

		p, id, err := o.loadApprovedPlanWalkingParents(context.Background(), child, childStages)
		if err != nil {
			t.Fatalf("loadApprovedPlanWalkingParents: %v", err)
		}
		if p != nil || id != uuid.Nil {
			t.Errorf("plan/id = %v/%v, want nil/Nil (depth-cap exhaustion)", p, id)
		}
	})
}

// TestTryShortCircuitAcceptance_AdmissionLock pins the per-stage admission fence
// (#1936): the short-circuit walk serializes behind LockStageAdmission, and the
// admissibility read happens UNDER the lock so a marker that wins the CAS while
// the admission is blocked is observed and no-ops.
func TestTryShortCircuitAcceptance_AdmissionLock(t *testing.T) {
	allSkip := []map[string]any{
		{"id": "webhook-fires", "statement": "webhook fires on close", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in webhook_integration_test.go with a fake"},
		{"id": "issue-closes", "statement": "issue auto-closes", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in closer_e2e_test.go"},
	}

	// (i) lock-blocking: while a test-held LockStageAdmission for the target stage
	// is outstanding, TryShortCircuitAcceptance blocks; it proceeds (and short-
	// circuits) only after the lock is released.
	t.Run("blocks while target-stage admission lock is held", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, _, _, o := seedAcceptanceSkipRun(t, planBytes)

		unlock := o.LockStageAdmission(stages[3].ID)

		type res struct {
			sc  *AcceptanceShortCircuit
			err error
		}
		done := make(chan res, 1)
		go func() {
			sc, _, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
			done <- res{sc, err}
		}()

		// The admission MUST NOT complete while the lock is held: it acquires the
		// same per-stage mutex before its admissibility reads.
		select {
		case got := <-done:
			t.Fatalf("TryShortCircuitAcceptance returned (sc=%+v err=%v) while the admission lock was held; it did not serialize behind the lock", got.sc, got.err)
		case <-time.After(timescale.D(150 * time.Millisecond)):
		}

		unlock()

		got := <-done
		if got.err != nil {
			t.Fatalf("TryShortCircuitAcceptance after unlock: %v", got.err)
		}
		if got.sc == nil || got.sc.Kind != AcceptanceShortCircuitAllSkipWithBasis {
			t.Fatalf("short-circuit = %+v, want an all-skip-with-basis hit after the lock released", got.sc)
		}
		if stages[3].State != run.StageStateSucceeded {
			t.Errorf("acceptance stage = %q, want succeeded", stages[3].State)
		}
	})

	// (ii) marker-wins interleaving (failure mode c): hold the lock, CAS the seeded
	// pending stage to 'dispatched' (simulating the host-dispatch marker winning),
	// release, and assert the admission — which was blocked on the lock and so reads
	// the stage UNDER the lock — observes 'dispatched', is non-admissible, and
	// no-ops with NO state change and NO verdict audit. Without the lock the
	// admission would read the still-pending stage and double-drive it; without the
	// narrowed admissible set it would short-circuit the 'dispatched' stage anyway.
	t.Run("marker wins CAS -> under-lock re-read no-ops", func(t *testing.T) {
		planBytes := acceptanceSkipPlanBytes(t, nil, allSkip)
		r, stages, rs, ra, o := seedAcceptanceSkipRun(t, planBytes)

		unlock := o.LockStageAdmission(stages[3].ID)

		type res struct {
			sc      *AcceptanceShortCircuit
			liveReq bool
			err     error
		}
		done := make(chan res, 1)
		go func() {
			sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
			done <- res{sc, liveReq, err}
		}()

		// Ensure the admission is parked on the lock before the marker wins.
		select {
		case got := <-done:
			t.Fatalf("admission ran without waiting for the lock (sc=%+v err=%v)", got.sc, got.err)
		case <-time.After(timescale.D(150 * time.Millisecond)):
		}

		// Marker wins: the seeded pending stage flips to 'dispatched'.
		forceStageState(rs, stages[3].ID, run.StageStateDispatched)
		unlock()

		got := <-done
		if got.err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", got.err)
		}
		if got.sc != nil {
			t.Errorf("short-circuit = %+v, want nil (under-lock re-read observed the marker's 'dispatched')", got.sc)
		}
		if got.liveReq {
			t.Error("liveValidationRequired = true, want false on the non-admissible 'dispatched' re-read")
		}
		if stages[3].State != run.StageStateDispatched {
			t.Errorf("acceptance stage = %q, want dispatched (untouched by the no-op admission)", stages[3].State)
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded = %d, want 0 (no walk fired)", n)
		}
	})
}

// TestAdvance_ImplementStage_NoAcceptanceEmit pins that a non-acceptance
// dispatch appends no acceptance_dispatched entry (the emit is stage-typed).
func TestAdvance_ImplementStage_NoAcceptanceEmit(t *testing.T) {
	rs := newStubRuns()
	gh := &stubGitHub{}
	ra := &recordingAudit{}
	o := &Orchestrator{Runs: rs, GitHub: gh, Audit: ra}
	r, _ := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	if _, err := o.Advance(context.Background(), r.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	for _, p := range ra.appended {
		if p.Category == "acceptance_dispatched" {
			t.Errorf("implement dispatch wrongly emitted acceptance_dispatched: %s", p.Payload)
		}
	}
}

// --- gitlab_ci dispatch seam (E45.8 / #1861) ------------------------------

// pipelineCaptureDoer records the POST /pipeline request the real gitlab forge
// emits so the ref-seam test can assert the exact ref that threaded through.
type pipelineCaptureDoer struct {
	method string
	path   string
	body   map[string]any
}

func (d *pipelineCaptureDoer) Do(req *http.Request) (*http.Response, error) {
	d.method = req.Method
	d.path = req.URL.Path
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(b, &d.body)
	}
	return &http.Response{
		StatusCode: http.StatusCreated,
		Body:       io.NopCloser(strings.NewReader(`{"id":1,"status":"created"}`)),
		Header:     make(http.Header),
	}, nil
}

// TestTriggerParams_RefSeam_ThroughToCreatePipeline is the binding ref-seam E2E
// (approval condition 1): it drives a DERIVED run-branch ref through the REAL
// path — orchestrator.triggerParams resolves the ref, the GitLabCI backend
// consumes it, the real *gitlab.Forge.TriggerPipeline issues the POST, and the
// observed CreatePipeline request body carries that EXACT ref — for both a
// top-level run (fishhawk/run-<short>) and a decomposed child (its
// fishhawk/run-<short>/slice-<n> branch).
//
// It substitutes a gitlab-shaped scope after triggerParams deliberately: this
// test isolates the REF seam, and pins it for a run row that carries NO
// installation_ref. The scope now threads off the run row for real — see
// TestTriggerParams_GitLabRefReachesCreatePipeline (E45.22 / #2043), which runs
// the same path with no substitution.
func TestTriggerParams_RefSeam_ThroughToCreatePipeline(t *testing.T) {
	o := &Orchestrator{}
	next := &run.Stage{ID: uuid.New(), ExecutorRef: "claude-code"}

	parent := uuid.New()
	sliceIdx := 2
	topLevel := &run.Run{ID: uuid.New(), Repo: "x/y", WorkflowID: "feature_change"}
	child := &run.Run{
		ID: uuid.New(), Repo: "x/y", WorkflowID: "feature_change",
		DecomposedFrom: &parent, SliceIndex: &sliceIdx,
	}

	cases := []struct {
		name    string
		run     *run.Run
		wantRef string
	}{
		{"top-level run", topLevel, runBranchPrefix(topLevel.ID)},
		{"decomposed child", child, sliceBranch(parent, sliceIdx)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := o.triggerParams(c.run, next)
			if p.Ref != c.wantRef {
				t.Fatalf("triggerParams Ref = %q, want %q", p.Ref, c.wantRef)
			}
			if !strings.HasPrefix(p.Ref, "fishhawk/run-") {
				t.Errorf("ref %q must be a fishhawk run branch", p.Ref)
			}
			// This test's runs carry no installation_ref, so the scope is
			// substituted; the ref is the seam under test here.
			p.Scope = forge.FromRef("gitlab:77")

			doer := &pipelineCaptureDoer{}
			glForge := forgegitlab.New("https://gitlab.example",
				forgegitlab.NewStaticCredentialProvider("glpat-test"),
				forgegitlab.WithHTTPClient(doer))
			backend := &runnerbackend.GitLabCI{Trigger: glForge}

			if err := backend.TriggerStage(context.Background(), p); err != nil {
				t.Fatalf("TriggerStage: %v", err)
			}
			if doer.method != http.MethodPost || doer.path != "/api/v4/projects/77/pipeline" {
				t.Fatalf("request = %s %s, want POST /api/v4/projects/77/pipeline", doer.method, doer.path)
			}
			if doer.body["ref"] != c.wantRef {
				t.Errorf("observed CreatePipeline ref = %v, want %q", doer.body["ref"], c.wantRef)
			}
		})
	}
}

// TestBackends_ResolvesGitLabCIRun asserts the orchestrator's default Registry
// routes a resolved runner_kind=gitlab_ci run to the GitLabCI backend (Kind()
// == "gitlab_ci"), not the github_actions fire-through, while a resolved
// github_actions run still resolves to the github_actions backend.
func TestBackends_ResolvesGitLabCIRun(t *testing.T) {
	o := &Orchestrator{Runs: newStubRuns()}

	glRun := &run.Run{ID: uuid.New(), RunnerKind: run.RunnerKindGitLabCI, RunnerKindResolved: true}
	if got := o.backends().Resolve(context.Background(), glRun); got.Kind() != run.RunnerKindGitLabCI {
		t.Errorf("resolved gitlab_ci run backend = %q, want gitlab_ci", got.Kind())
	}

	ghRun := &run.Run{ID: uuid.New(), RunnerKind: run.RunnerKindGitHubActions, RunnerKindResolved: true}
	if got := o.backends().Resolve(context.Background(), ghRun); got.Kind() != run.RunnerKindGitHubActions {
		t.Errorf("resolved github_actions run backend = %q, want github_actions", got.Kind())
	}
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*stubRuns) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// ---------------------------------------------------------------------------
// #2548 — the PARENT-side rule for a child parked awaiting a scope decision.
// ---------------------------------------------------------------------------

// seedParkedBuildRequiredSlice seeds a NON-terminal decomposed child whose
// implement stage is parked in awaiting_scope_decision carrying a
// build-required ScopeCompletenessPark with sibling-slice attribution — the
// state maybeAdvanceDecomposedParent must surface rather than wait on silently.
func seedParkedBuildRequiredSlice(t *testing.T, rs *stubRuns, parentID uuid.UUID, installationID *int64, sliceIdx int) (*run.Run, *run.Stage) {
	t.Helper()
	child, stages := rs.seed(t, "kuhlman-labs/fishhawk", installationID, []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateAwaitingScopeDecision},
	})
	child.DecomposedFrom = &parentID
	child.State = run.StateRunning // settled stage, NON-terminal run
	idx := sliceIdx
	child.SliceIndex = &idx
	owningSlice := 1
	stages[0].ScopeCompletenessPark = &run.ScopeCompletenessPark{
		HeldCommitSHA:      "1111111111111111111111111111111111111111",
		RunBranch:          "fishhawk/run-parent/slice-0",
		VerifiedTreeSHA:    "2222222222222222222222222222222222222222",
		BaseSHA:            "3333333333333333333333333333333333333333",
		BuildRequiredPaths: []string{"backend/internal/server/prompt.go"},
		OwningSlices: []run.BuildRequiredOwner{
			{Path: "backend/internal/server/prompt.go", SliceIndex: &owningSlice, SliceTitle: "prompt plumbing"},
		},
	}
	return child, stages[0]
}

// TestMaybeAdvanceDecomposedParent_SurfacesParkedChild is p1. Three assertions,
// all load-bearing:
//
//   - the parent gains a parent_awaiting_child_scope_decision entry whose FULL
//     payload — child run/stage/slice AND shortfall_class, build_required_paths,
//     owning_slices — names the boundary that was cut (binding condition 2: an
//     emission that dropped the attribution would pass an existence-only
//     assertion while sending the operator back to reading plans by hand);
//   - the parent's awaiting_children stage is NOT resolved to succeeded/failed —
//     resolving it while a live child holds an undecided park would terminate the
//     run out from under the decision the park exists to offer; and
//   - the dispatch top-up still runs (the #1143 event-driven refill is
//     unchanged) — ASSERTED, not merely claimed: a pending sibling seeded below
//     must come out DISPATCHED, so removing or breaking the top-up reddens this
//     test instead of passing silently.
func TestMaybeAdvanceDecomposedParent_SurfacesParkedChild(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	au := &recordingAudit{}
	o.Audit = au

	parent, parentStages := seedFanInParent(t, rs, int64Ptr(55))
	parkedChild, parkedStage := seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
	// A SIBLING settles terminal — the only trigger that reaches this hook.
	seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
	// A PENDING sibling: the #1143 event-driven refill must still dispatch it
	// while the parked child holds the parent in awaiting_children.
	pendingChild, pendingStages := rs.seed(t, "kuhlman-labs/fishhawk", int64Ptr(55), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", State: run.StageStatePending},
	})
	pid := parent.ID
	pendingIdx := 2
	pendingChild.DecomposedFrom = &pid
	pendingChild.SliceIndex = &pendingIdx
	pendingChild.State = run.StatePending

	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)

	payload := auditPayload(t, au, "parent_awaiting_child_scope_decision")
	if payload["child_run_id"] != parkedChild.ID.String() {
		t.Errorf("child_run_id = %v, want %s", payload["child_run_id"], parkedChild.ID)
	}
	if payload["child_stage_id"] != parkedStage.ID.String() {
		t.Errorf("child_stage_id = %v, want %s", payload["child_stage_id"], parkedStage.ID)
	}
	if idx, ok := payload["child_slice_index"].(float64); !ok || int(idx) != 0 {
		t.Errorf("child_slice_index = %v, want 0", payload["child_slice_index"])
	}
	if payload["parent_stage_id"] != parentStages[0].ID.String() {
		t.Errorf("parent_stage_id = %v, want the awaiting_children stage %s", payload["parent_stage_id"], parentStages[0].ID)
	}
	// THE ATTRIBUTION (condition 2) — asserted on the SIBLING-SETTLE path, not
	// only on the park-time one.
	if payload["shortfall_class"] != "build_required" {
		t.Errorf("shortfall_class = %v, want build_required", payload["shortfall_class"])
	}
	brp, _ := payload["build_required_paths"].([]any)
	if len(brp) != 1 || brp[0] != "backend/internal/server/prompt.go" {
		t.Errorf("build_required_paths = %v, want [backend/internal/server/prompt.go]", payload["build_required_paths"])
	}
	owners, _ := payload["owning_slices"].([]any)
	if len(owners) != 1 {
		t.Fatalf("owning_slices = %v, want one attributed entry", payload["owning_slices"])
	}
	owner, _ := owners[0].(map[string]any)
	if idx, ok := owner["slice_index"].(float64); !ok || int(idx) != 1 {
		t.Errorf("owning_slices[0].slice_index = %v, want 1", owner["slice_index"])
	}
	if owner["slice_title"] != "prompt plumbing" {
		t.Errorf("owning_slices[0].slice_title = %v, want \"prompt plumbing\"", owner["slice_title"])
	}

	// The parent stays PARKED — not resolved out from under the decision.
	if parentStages[0].State != run.StageStateAwaitingChildren {
		t.Errorf("parent awaiting_children stage = %q, want it still parked", parentStages[0].State)
	}
	if auditHasCategory(au, "children_settled") {
		t.Error("children_settled must NOT be emitted while a child holds an undecided park")
	}

	// THE DISPATCH TOP-UP, asserted. Surfacing the parked child must not
	// short-circuit the #1143 refill: the pending sibling is dispatched.
	if pendingStages[0].State != run.StageStateDispatched {
		t.Errorf("pending sibling implement stage = %q, want dispatched (the #1143 top-up must still run)", pendingStages[0].State)
	}
	if pendingChild.State != run.StateRunning {
		t.Errorf("pending sibling run state = %q, want running (dispatched)", pendingChild.State)
	}
}

// TestMaybeAdvanceDecomposedParent_ParkedChildSignalDeduped is p2: a SECOND
// sibling settle with the same child still parked appends NO second entry for
// that child stage, so repeated settles never spam the parent's chain.
func TestMaybeAdvanceDecomposedParent_ParkedChildSignalDeduped(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	au := &recordingAudit{}
	o.Audit = au

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
	seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)
	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)
	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)

	au.mu.Lock()
	defer au.mu.Unlock()
	var count int
	for _, e := range au.appended {
		if e.Category == "parent_awaiting_child_scope_decision" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("parent_awaiting_child_scope_decision entries = %d, want exactly 1 (de-duplicated per child stage)", count)
	}
}

// TestMaybeAdvanceDecomposedParent_NoSignalForUnparkedNonTerminalChild pins the
// no-op guard: an ordinary in-flight child (running, no park) is NOT a parked
// child, so no signal is emitted and the parent's silent-wait behaviour there is
// byte-identical to today's. Without this, every ordinary fan-out would grow a
// spurious "awaiting a scope decision" entry on each sibling settle.
func TestMaybeAdvanceDecomposedParent_NoSignalForUnparkedNonTerminalChild(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	au := &recordingAudit{}
	o.Audit = au

	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	inFlight, _ := rs.seed(t, "kuhlman-labs/fishhawk", int64Ptr(55), []stageSeed{
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateRunning},
	})
	pid := parent.ID
	idx := 0
	inFlight.DecomposedFrom = &pid
	inFlight.SliceIndex = &idx
	inFlight.State = run.StateRunning
	seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)

	if auditHasCategory(au, "parent_awaiting_child_scope_decision") {
		t.Errorf("an ordinary in-flight child must NOT emit the parked-child signal: %v", au.appended)
	}
}

// TestMaybeAdvanceDecomposedParent_ResolvesAfterParkedChildFails is p4's
// orchestrator half, and ONLY that: it hand-sets the child terminal and calls
// the hook directly, so it pins one branch of maybeAdvanceDecomposedParent —
// a terminal child whose implement stage carries NO failure category is not
// recoverable, so the parent resolves to failed-C rather than parking.
//
// It deliberately does NOT claim to cover the SEAM (that POSTing `fail`
// actually drives the child RUN terminal and thereby fires this hook); a test
// that mutates the state under test cannot detect a wiring defect upstream of
// it. That seam is asserted end to end, through the real endpoint with a real
// orchestrator, by
// server.TestDecideScopeCompleteness_FailBuildRequiredParkDrivesParentResolution
// — which covers the category-B `fail` decision's actual outcome, the #1081
// recoverable re-drive park. The two together cover both resolution branches.
func TestMaybeAdvanceDecomposedParent_ResolvesAfterParkedChildFails(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	au := &recordingAudit{}
	o.Audit = au

	parent, parentStages := seedFanInParent(t, rs, int64Ptr(55))
	parkedChild, parkedStage := seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
	seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

	// Pre-decision: the parent waits, surfaced.
	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)
	if parentStages[0].State != run.StageStateAwaitingChildren {
		t.Fatalf("pre-decision parent stage = %q, want awaiting_children", parentStages[0].State)
	}
	if !auditHasCategory(au, "parent_awaiting_child_scope_decision") {
		t.Fatal("pre-decision: the parked child must be surfaced on the parent's chain")
	}

	// The operator decides `fail`: the child's stage fails and its run goes
	// terminal — exactly what failScopeCompleteness + Advance produce.
	parkedStage.State = run.StageStateFailed
	parkedChild.State = run.StateFailed

	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)

	if parentStages[0].State == run.StageStateAwaitingChildren {
		t.Fatalf("the parent must NOT stay in awaiting_children past the operator's decision; state = %q", parentStages[0].State)
	}
	if parentStages[0].State != run.StageStateFailed {
		t.Errorf("parent awaiting_children stage = %q, want failed (category-C)", parentStages[0].State)
	}
}

// failingAppendAudit is a recordingAudit whose AppendChained always errors —
// the best-effort degrade branch of surfaceParkedChildren.
type failingAppendAudit struct {
	*recordingAudit
	listErr error
}

func (f *failingAppendAudit) AppendChained(context.Context, audit.ChainAppendParams) (*audit.Entry, error) {
	return nil, errors.New("append boom")
}

func (f *failingAppendAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.recordingAudit.ListForRunByCategory(ctx, runID, category)
}

// dupAppendAudit returns the parent-awaiting-child-scope-decision duplicate
// sentinel (the 0067 race-loser) from every AppendChained — the benign
// already-recorded outcome — without recording. The pre-read still sees an empty
// chain, so the child reaches the append.
type dupAppendAudit struct{ *recordingAudit }

func (d *dupAppendAudit) AppendChained(context.Context, audit.ChainAppendParams) (*audit.Entry, error) {
	return nil, audit.ErrParentAwaitingChildScopeDecisionDuplicate
}

// dupThenRecordAudit returns the duplicate sentinel on the FIRST AppendChained
// and records every subsequent one. It drives the two-pending-children case: the
// first child's append is the benign race-loser, and the second child must STILL
// get its own entry — proving the duplicate branch CONTINUES rather than
// returning.
type dupThenRecordAudit struct {
	*recordingAudit
	calls int
}

func (d *dupThenRecordAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	d.mu.Lock()
	d.calls++
	first := d.calls == 1
	d.mu.Unlock()
	if first {
		return nil, audit.ErrParentAwaitingChildScopeDecisionDuplicate
	}
	return d.recordingAudit.AppendChained(ctx, p)
}

// TestSurfaceParkedChildren_DegradeBranches covers EVERY defensive branch of
// the parent-side signal. Each asserts the same contract: the degrade NEVER
// unwinds the parent's parked state or the dispatch top-up — the signal is
// best-effort diagnostics layered on a correctness-neutral wait.
func TestSurfaceParkedChildren_DegradeBranches(t *testing.T) {
	t.Run("nil_audit_is_a_no_op", func(t *testing.T) {
		o, rs, _ := newOrchestrator(t)
		o.Audit = nil // no audit configured
		parent, parentStages := seedFanInParent(t, rs, int64Ptr(55))
		seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
		seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

		o.maybeAdvanceDecomposedParent(context.Background(), parent.ID) // must not panic
		if parentStages[0].State != run.StageStateAwaitingChildren {
			t.Errorf("parent stage = %q, want it still parked", parentStages[0].State)
		}
	})

	t.Run("child_stage_list_error_skips_that_child", func(t *testing.T) {
		o, rs, _ := newOrchestrator(t)
		au := &recordingAudit{}
		o.Audit = au
		parent, _ := seedFanInParent(t, rs, int64Ptr(55))
		parkedChild, _ := seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
		seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
		rs.mu.Lock()
		if rs.listStagesErrIDs == nil {
			rs.listStagesErrIDs = map[uuid.UUID]error{}
		}
		rs.listStagesErrIDs[parkedChild.ID] = errors.New("stage list boom")
		rs.mu.Unlock()

		o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)
		if auditHasCategory(au, "parent_awaiting_child_scope_decision") {
			t.Error("an unreadable child must be skipped, not emitted with partial data")
		}
	})

	t.Run("dedup_read_error_skips_emission", func(t *testing.T) {
		// Fails CLOSED on emission: the park-time emission already put this
		// signal on the chain, so a skipped repeat costs the operator nothing,
		// whereas emitting blind could duplicate on every sibling settle.
		o, rs, _ := newOrchestrator(t)
		au := &failingAppendAudit{recordingAudit: &recordingAudit{}, listErr: errors.New("list boom")}
		o.Audit = au
		parent, parentStages := seedFanInParent(t, rs, int64Ptr(55))
		seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
		seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

		o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)
		if parentStages[0].State != run.StageStateAwaitingChildren {
			t.Errorf("parent stage = %q, want it still parked despite the read failure", parentStages[0].State)
		}
	})

	t.Run("append_error_does_not_unwind", func(t *testing.T) {
		o, rs, _ := newOrchestrator(t)
		o.Audit = &failingAppendAudit{recordingAudit: &recordingAudit{}}
		parent, parentStages := seedFanInParent(t, rs, int64Ptr(55))
		seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
		seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

		o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)
		if parentStages[0].State != run.StageStateAwaitingChildren {
			t.Errorf("parent stage = %q, want it still parked despite the append failure", parentStages[0].State)
		}
	})

	t.Run("parent_without_awaiting_children_stage_still_emits", func(t *testing.T) {
		// The parent may not have reached awaiting_children yet. A nil stage is
		// NOT an error: the signal is appended run-scoped (no parent_stage_id)
		// rather than dropped — the operator must learn about the parked child
		// either way. The parent-resolution path returns early with no
		// awaiting_children stage, so drive the emitter directly.
		o, rs, _ := newOrchestrator(t)
		au := &recordingAudit{}
		o.Audit = au
		parent, _ := rs.seed(t, "kuhlman-labs/fishhawk", int64Ptr(55), nil) // NO stages
		parkedChild, _ := seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)

		o.surfaceParkedChildren(context.Background(), parent.ID, []*run.Run{parkedChild})

		payload := auditPayload(t, au, "parent_awaiting_child_scope_decision")
		if _, ok := payload["parent_stage_id"]; ok {
			t.Errorf("parent_stage_id must be ABSENT when the parent has no awaiting_children stage: %v", payload)
		}
		if payload["child_run_id"] != parkedChild.ID.String() {
			t.Errorf("the signal must still name the parked child, got %v", payload["child_run_id"])
		}
	})
}

// TestSurfaceParkedChildren_DuplicateIsBenign pins the store-layer idempotency
// branch (#2594): when AppendChained returns the parent-awaiting duplicate
// sentinel (the 0067 race-loser), surfaceParkedChildren logs at INFO — the
// benign already-recorded outcome — and does NOT emit the append-failure WARN,
// and never unwinds the parent's parked state or the dispatch top-up. The
// existing append_error_does_not_unwind case keeps pinning the WARN side for
// non-duplicate errors.
func TestSurfaceParkedChildren_DuplicateIsBenign(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	o.Audit = &dupAppendAudit{recordingAudit: &recordingAudit{}}
	var logBuf bytes.Buffer
	o.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	parent, parentStages := seedFanInParent(t, rs, int64Ptr(55))
	seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
	seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)

	o.maybeAdvanceDecomposedParent(context.Background(), parent.ID)

	if parentStages[0].State != run.StageStateAwaitingChildren {
		t.Errorf("parent stage = %q, want it still parked despite the duplicate sentinel", parentStages[0].State)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "parent already carries the awaiting-child-scope-decision signal for this child stage") {
		t.Errorf("want the benign INFO log for the duplicate sentinel; got:\n%s", logs)
	}
	if strings.Contains(logs, "append parent_awaiting_child_scope_decision failed") {
		t.Errorf("the duplicate sentinel must NOT produce the append-failure WARN; got:\n%s", logs)
	}
}

// TestSurfaceParkedChildren_DuplicateDoesNotDropSiblingEntry is the load-bearing
// behavioural test of the duplicate branch (#2594, approval condition): with TWO
// pending parked children, the FIRST append returns the duplicate sentinel and
// the SECOND child must STILL get its own entry — the duplicate branch must
// `continue`, never `return`.
func TestSurfaceParkedChildren_DuplicateDoesNotDropSiblingEntry(t *testing.T) {
	o, rs, _ := newOrchestrator(t)
	rec := &recordingAudit{}
	o.Audit = &dupThenRecordAudit{recordingAudit: rec}
	parent, _ := rs.seed(t, "kuhlman-labs/fishhawk", int64Ptr(55), nil) // NO parent stages
	childA, _ := seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 0)
	childB, _ := seedParkedBuildRequiredSlice(t, rs, parent.ID, int64Ptr(55), 1)

	// Drive the emitter directly with a deterministic child order: A's append is
	// the race-loser (sentinel), B's must still record.
	o.surfaceParkedChildren(context.Background(), parent.ID, []*run.Run{childA, childB})

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.appended) != 1 {
		t.Fatalf("recorded appends = %d, want exactly 1 (child A was the benign duplicate, child B must still record)", len(rec.appended))
	}
	var p struct {
		ChildRunID string `json:"child_run_id"`
	}
	if err := json.Unmarshal(rec.appended[0].Payload, &p); err != nil {
		t.Fatalf("decode recorded payload: %v", err)
	}
	if p.ChildRunID != childB.ID.String() {
		t.Errorf("recorded entry names child %q, want the SECOND child %q — the duplicate branch must continue to the sibling, not return", p.ChildRunID, childB.ID)
	}
}

// TestTriggerParams_ResolvesCredentialScopeFromInstallationRef pins the
// credential-scope LADDER runCredentialScope implements (E45.22 / #2043,
// HIGH 1). Before this change triggerParams read ONLY r.InstallationID, so a
// gitlab_ci run — which has no GitHub installation id — resolved the zero
// scope and every one of its stages warn-skipped in
// runnerbackend.GitLabCI.TriggerStage.
//
// One cell per branch of the ladder, including both halves of the three-state
// installation_ref distinction (BC5: the EMPTY-STRING cell is tested here,
// where the fallback actually lives, not only at the approval layer):
//
//   - a gitlab ref resolves a GitLab scope (the arm that unbreaks gitlab_ci);
//   - a BACKFILLED bare-decimal GitHub ref resolves a scope BYTE-EQUAL to the
//     legacy wrapper's, so a migrated row is indistinguishable from today's;
//   - a nil ref falls back to InstallationID (every legacy row);
//   - an EMPTY-STRING ref falls back to InstallationID — recorded-as-empty
//     names no credential;
//   - an empty-string ref with NO installation id resolves the zero scope;
//   - neither present resolves the zero scope, preserving the warn-skip;
//   - a ref present ALONGSIDE a DIFFERENT installation id resolves the REF.
//     This last cell is what makes the ordering an assertion rather than a
//     coincidence: with the arms swapped every other cell still passes.
func TestTriggerParams_ResolvesCredentialScopeFromInstallationRef(t *testing.T) {
	o := &Orchestrator{}
	next := &run.Stage{ID: uuid.New(), ExecutorRef: "claude-code"}

	ptr := func(s string) *string { return &s }
	id := func(v int64) *int64 { return &v }

	cases := []struct {
		name       string
		ref        *string
		instID     *int64
		want       forge.CredentialScope
		wantIsZero bool
	}{
		{
			name: "gitlab ref resolves a gitlab scope",
			ref:  ptr("gitlab:5"),
			want: forge.FromRef("gitlab:5"),
		},
		{
			name:   "backfilled bare-decimal github ref equals the legacy wrapper",
			ref:    ptr("12345"),
			instID: id(12345),
			want:   forge.FromGitHubInstallationID(12345),
		},
		{
			name:   "legacy nil ref falls back to installation_id",
			ref:    nil,
			instID: id(999),
			want:   forge.FromGitHubInstallationID(999),
		},
		{
			name:   "recorded-empty ref falls back to installation_id",
			ref:    ptr(""),
			instID: id(999),
			want:   forge.FromGitHubInstallationID(999),
		},
		{
			name:       "recorded-empty ref with no installation_id is the zero scope",
			ref:        ptr(""),
			instID:     nil,
			want:       forge.CredentialScope{},
			wantIsZero: true,
		},
		{
			name:       "neither present is the zero scope (warn-skip preserved)",
			ref:        nil,
			instID:     nil,
			want:       forge.CredentialScope{},
			wantIsZero: true,
		},
		{
			name:   "ref WINS over a disagreeing installation_id",
			ref:    ptr("gitlab:5"),
			instID: id(12345),
			want:   forge.FromRef("gitlab:5"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &run.Run{
				ID:              uuid.New(),
				Repo:            "x/y",
				WorkflowID:      "feature_change",
				InstallationRef: tc.ref,
				InstallationID:  tc.instID,
			}
			p := o.triggerParams(r, next)
			if p.Scope != tc.want {
				t.Errorf("triggerParams Scope = %+v (ref %q), want %+v", p.Scope, p.Scope.Ref(), tc.want)
			}
			if got := p.Scope.IsZero(); got != tc.wantIsZero {
				t.Errorf("triggerParams Scope.IsZero() = %v, want %v", got, tc.wantIsZero)
			}
		})
	}
}

// TestTriggerParams_GitLabRefReachesCreatePipeline is the HIGH 1 seam E2E: a
// gitlab_ci run carrying installation_ref 'gitlab:5' drives a REAL
// *gitlab.Forge.TriggerPipeline all the way to POST
// /api/v4/projects/5/pipeline, with NO scope substituted by the test.
//
// TestTriggerParams_RefSeam_ThroughToCreatePipeline (above) had to inject
// `p.Scope = forge.FromRef("gitlab:77")` by hand because the run row had
// nowhere to carry a GitLab credential; that hand-injection was the
// deferred-to-#2043 seam. This test removes it — the project id in the
// observed URL comes from the RUN ROW — and asserts the run-branch ref still
// flows through unmodified alongside it.
//
// The negative half is the control: the SAME run with no installation_ref and
// no installation id resolves the zero scope, and GitLabCI.TriggerStage
// warn-skips — issuing NO request at all.
func TestTriggerParams_GitLabRefReachesCreatePipeline(t *testing.T) {
	o := &Orchestrator{}
	next := &run.Stage{ID: uuid.New(), ExecutorRef: "claude-code"}

	ref := "gitlab:5"
	wired := &run.Run{
		ID: uuid.New(), Repo: "gitlab-org/gitlab-test", WorkflowID: "feature_change",
		RunnerKind: run.RunnerKindGitLabCI, InstallationRef: &ref,
	}

	newBackend := func() (*pipelineCaptureDoer, *runnerbackend.GitLabCI) {
		doer := &pipelineCaptureDoer{}
		glForge := forgegitlab.New("https://gitlab.example",
			forgegitlab.NewStaticCredentialProvider("glpat-test"),
			forgegitlab.WithHTTPClient(doer))
		return doer, &runnerbackend.GitLabCI{Trigger: glForge}
	}

	doer, backend := newBackend()
	p := o.triggerParams(wired, next)
	if err := backend.TriggerStage(context.Background(), p); err != nil {
		t.Fatalf("TriggerStage: %v", err)
	}
	if doer.method != http.MethodPost || doer.path != "/api/v4/projects/5/pipeline" {
		t.Fatalf("request = %s %s, want POST /api/v4/projects/5/pipeline — the project id must come from the run's installation_ref",
			doer.method, doer.path)
	}
	if want := runBranchPrefix(wired.ID); doer.body["ref"] != want {
		t.Errorf("observed CreatePipeline ref = %v, want %q", doer.body["ref"], want)
	}

	// Control: no ref, no installation id -> zero scope -> no request.
	unwired := &run.Run{
		ID: uuid.New(), Repo: "gitlab-org/gitlab-test", WorkflowID: "feature_change",
		RunnerKind: run.RunnerKindGitLabCI,
	}
	skipDoer, skipBackend := newBackend()
	if err := skipBackend.TriggerStage(context.Background(), o.triggerParams(unwired, next)); err != nil {
		t.Fatalf("TriggerStage (unwired): %v", err)
	}
	if skipDoer.method != "" || skipDoer.path != "" {
		t.Errorf("unwired run issued %s %s; want NO request (Scope.IsZero() warn-skip)", skipDoer.method, skipDoer.path)
	}
}

// --- E2E-1: admitted GitLab trigger -> persisted row -> orchestrator dispatch

// e2eGitLabSpec is a TWO-stage workflow. The second stage is what matters: the
// bug this chain exists to catch (E45.22 HIGH 1) was that a gitlab_ci run's
// LATER stages resolved the zero credential scope and warn-skipped, which a
// first-stage-only fixture cannot see.
const e2eGitLabSpec = `version: "0.3"
roles:
  tech_lead:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Two-stage GitLab workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
      - id: review
        type: review
        executor:
          agent: claude-code
`

// e2eGitLabSpecFetcher serves e2eGitLabSpec as the project's workflow file.
type e2eGitLabSpecFetcher struct{}

func (e2eGitLabSpecFetcher) FetchFile(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, path, _ string) (*forge.FileContent, error) {
	return &forge.FileContent{Path: path, Content: []byte(e2eGitLabSpec), SHA: "g1t1absha"}, nil
}

// e2eGitLabRegistry vouches for exactly one (credential ref, project path) pair.
type e2eGitLabRegistry struct{ ref, path string }

func (r e2eGitLabRegistry) AuthorizedGitLabProject(_ context.Context, credentialRef, projectPath string) (bool, error) {
	return credentialRef == r.ref && projectPath == r.path, nil
}

// TestGitLabTrigger_PersistedRunReachesGitLabPipelineDispatch is the
// CROSS-BOUNDARY chain (concern 51efb125). Every layer of the GitLab go-live
// path is covered separately elsewhere, but each of those tests hand-shapes its
// own run row — and a hand-shaped row is precisely what cannot catch HIGH 1,
// whose failure was that the row the webhook PERSISTED did not carry what the
// orchestrator LATER read. A per-layer suite agrees with itself while the seam
// between the layers is broken.
//
// So this test hands no row to anybody. It runs, in one chain:
//
//  1. an admitted GitLab issue trigger through the real webhook dispatcher,
//  2. against a REAL Postgres run repository (the row is INSERTed, not built),
//  3. hydrated back out through that repository (so column round-tripping is
//     in the chain, not assumed),
//  4. into the orchestrator's real triggerParams for the SECOND stage,
//  5. through the real runnerbackend.GitLabCI + real GitLab forge client,
//  6. asserted on the HTTP request that actually goes on the wire.
//
// The assertion at the end is the one that matters: the pipeline is created
// against /api/v4/projects/4242/pipeline. That project id exists nowhere in the
// orchestrator's inputs except inside the installation_ref the webhook wrote
// several layers earlier, so it can only be right if every hop preserved it.
func TestGitLabTrigger_PersistedRunReachesGitLabPipelineDispatch(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runs := run.NewPostgresRepository(pool)

	// (1)+(2) The webhook create path, writing to real Postgres.
	d := &webhook.Dispatcher{
		Runs:                   runs,
		Audit:                  audit.NewPostgresRepository(pool),
		GitLabFiles:            e2eGitLabSpecFetcher{},
		GitLabProjects:         e2eGitLabRegistry{ref: "gitlab:4242", path: "acme/widgets"},
		PlanReviewerConfigured: true,
	}
	ev := webhook.Event{
		Type:          "issue",
		DeliveryID:    "gitlab:e2e-1",
		Repo:          "acme/widgets",
		Sender:        "alice",
		Forge:         webhook.ForgeGitLab,
		CredentialRef: "gitlab:4242",
		RawBody: []byte(`{"object_attributes":{"iid":7,"action":"open"},` +
			`"labels":[{"title":"fishhawk"}]}`),
	}
	if err := d.Handle(ctx, ev); err != nil {
		t.Fatalf("webhook Handle: %v", err)
	}

	// (3) Hydrate the row back OUT of the database. Nothing below touches the
	// in-memory value the dispatcher held.
	persisted, err := runs.ListRuns(ctx, run.ListRunsFilter{Repo: "acme/widgets", Limit: 10})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(persisted) != 1 {
		t.Fatalf("persisted runs = %d, want 1 (the trigger must have minted exactly one)", len(persisted))
	}
	r := persisted[0]
	if r.RunnerKind != run.RunnerKindGitLabCI {
		t.Errorf("persisted runner_kind = %q, want %q", r.RunnerKind, run.RunnerKindGitLabCI)
	}
	if r.InstallationRef == nil || *r.InstallationRef != "gitlab:4242" {
		t.Fatalf("persisted installation_ref = %v, want %q — the orchestrator has no other source for the project id",
			r.InstallationRef, "gitlab:4242")
	}

	stages, err := runs.ListStagesForRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("list stages: %v", err)
	}
	if len(stages) != 2 {
		t.Fatalf("persisted stages = %d, want 2", len(stages))
	}
	// The SECOND stage — the one HIGH 1 left credential-less.
	second := stages[1]

	// (4)+(5) The orchestrator's real dispatch path into the real GitLab client.
	o := &Orchestrator{}
	doer := &pipelineCaptureDoer{}
	backend := &runnerbackend.GitLabCI{
		Trigger: forgegitlab.New("https://gitlab.example",
			forgegitlab.NewStaticCredentialProvider("glpat-test"),
			forgegitlab.WithHTTPClient(doer)),
	}
	if err := backend.TriggerStage(ctx, o.triggerParams(r, second)); err != nil {
		t.Fatalf("TriggerStage: %v", err)
	}

	// (6) What actually went on the wire.
	if doer.method != http.MethodPost || doer.path != "/api/v4/projects/4242/pipeline" {
		t.Fatalf("request = %s %s, want POST /api/v4/projects/4242/pipeline — "+
			"the project id must survive webhook -> Postgres -> hydrate -> triggerParams",
			doer.method, doer.path)
	}
	if want := RunBranchRef(r); doer.body["ref"] != want {
		t.Errorf("pipeline ref = %v, want the run's sole-writer branch %q", doer.body["ref"], want)
	}
}

// TestRunBranchRef_IsTheRefTriggerParamsDispatches pins the EXPORTED
// RunBranchRef seam to the ref the dispatch path actually targets. It is the
// orchestrator half of the cross-package equivalence chain closed by
// webhook.TestGitLabRunBranch_MatchesOrchestratorDerivation: that test compares
// webhook's local derivation against RunBranchRef, and this one proves
// RunBranchRef is not a parallel copy but the very value triggerParams puts on
// the wire. Without this link the exported seam could drift away from
// triggerParams and the webhook test would keep agreeing with a function
// nothing dispatches through.
func TestRunBranchRef_IsTheRefTriggerParamsDispatches(t *testing.T) {
	o := &Orchestrator{}
	next := &run.Stage{ID: uuid.New(), ExecutorRef: "claude-code"}

	parent := uuid.New()
	sliceIdx := 3
	cases := []struct {
		name string
		run  *run.Run
	}{
		{"top_level_run", &run.Run{ID: uuid.New(), Repo: "x/y", WorkflowID: "feature_change"}},
		{"decomposed_child", &run.Run{
			ID: uuid.New(), Repo: "x/y", WorkflowID: "feature_change",
			DecomposedFrom: &parent, SliceIndex: &sliceIdx,
		}},
		// A run carrying only ONE of the two decomposition fields is not a
		// slice: both derivations must fall back to the plain namespace.
		{"decomposed_from_without_slice_index", &run.Run{
			ID: uuid.New(), Repo: "x/y", DecomposedFrom: &parent,
		}},
		{"slice_index_without_decomposed_from", &run.Run{
			ID: uuid.New(), Repo: "x/y", SliceIndex: &sliceIdx,
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, want := RunBranchRef(c.run), o.triggerParams(c.run, next).Ref; got != want {
				t.Errorf("RunBranchRef = %q, but triggerParams dispatches against %q", got, want)
			}
		})
	}
}

// fakeEffectiveAcceptance is a test EffectiveAcceptanceResolver: it appends the
// configured criteria to the plan's verification (standing in for a recorded
// operator add) or returns err.
type fakeEffectiveAcceptance struct {
	add   []plan.AcceptanceCriterion
	err   error
	calls int
}

func (f *fakeEffectiveAcceptance) EffectiveAcceptanceVerification(_ context.Context, _ uuid.UUID, p *plan.Plan) (plan.Verification, error) {
	f.calls++
	if f.err != nil {
		return plan.Verification{}, f.err
	}
	v := p.Verification
	v.AcceptanceCriteria = append(append([]plan.AcceptanceCriterion(nil), v.AcceptanceCriteria...), f.add...)
	return v, nil
}

// TestTryShortCircuitAcceptance_EffectiveVerification pins #3181's short-circuit
// awareness: the predicates evaluate the EFFECTIVE verification, so an
// all-skip-with-basis plan carrying a recorded drivable operator add is NOT
// short-circuited (the added criterion must be driven), while the same plan
// with no add, a nil hook, or a resolver error short-circuits exactly as before.
func TestTryShortCircuitAcceptance_EffectiveVerification(t *testing.T) {
	allSkip := []map[string]any{
		{"id": "webhook-fires", "statement": "webhook fires on close", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in webhook_integration_test.go with a fake"},
		{"id": "issue-closes", "statement": "issue auto-closes", "source": "inferred", "rationale": "external", "skip_expected": true, "expectation_basis": "validated in closer_e2e_test.go"},
	}
	no := false
	drivableAdd := []plan.AcceptanceCriterion{{
		ID: "crit-op", Statement: "the operator-spotted path renders", Source: plan.CriterionSourceExplicit,
		SourceRef: "operator_approval", Blocking: &no,
	}}

	t.Run("recorded drivable add -> no short-circuit", func(t *testing.T) {
		r, stages, rs, ra, o := seedAcceptanceSkipRun(t, acceptanceSkipPlanBytes(t, nil, allSkip))
		hook := &fakeEffectiveAcceptance{add: drivableAdd}
		o.EffectiveAcceptance = hook

		sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
		if err != nil {
			t.Fatalf("TryShortCircuitAcceptance: %v", err)
		}
		if sc != nil {
			t.Errorf("short-circuit = %+v, want nil (the added drivable criterion must be driven)", sc)
		}
		if !liveReq {
			t.Error("liveValidationRequired = false, want true")
		}
		if hook.calls != 1 {
			t.Errorf("resolver calls = %d, want 1", hook.calls)
		}
		if stages[3].State != run.StageStatePending {
			t.Errorf("acceptance stage = %q, want pending (untouched)", stages[3].State)
		}
		for _, tr := range rs.stageTransitions {
			if tr.StageID == stages[3].ID {
				t.Errorf("stage transitioned to %q; want none", tr.To)
			}
		}
		if n := countAcceptanceCategory(ra, "acceptance_outcome_recorded"); n != 0 {
			t.Errorf("acceptance_outcome_recorded = %d, want 0", n)
		}
	})

	for _, tc := range []struct {
		name string
		hook EffectiveAcceptanceResolver
	}{
		{"no add -> short-circuits as today", &fakeEffectiveAcceptance{}},
		{"nil hook -> plan verbatim", nil},
		{"resolver error -> plan verbatim", &fakeEffectiveAcceptance{add: drivableAdd, err: errors.New("audit store outage")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, stages, _, _, o := seedAcceptanceSkipRun(t, acceptanceSkipPlanBytes(t, nil, allSkip))
			o.EffectiveAcceptance = tc.hook
			sc, liveReq, err := o.TryShortCircuitAcceptance(context.Background(), r.ID, stages[3].ID)
			if err != nil {
				t.Fatalf("TryShortCircuitAcceptance: %v", err)
			}
			if sc == nil || sc.Kind != AcceptanceShortCircuitAllSkipWithBasis || sc.CriteriaTotal != 2 {
				t.Errorf("short-circuit = %+v, want all-skip-with-basis total=2", sc)
			}
			if liveReq {
				t.Error("liveValidationRequired = true, want false on a short-circuit hit")
			}
			if stages[3].State != run.StageStateSucceeded {
				t.Errorf("acceptance stage = %q, want succeeded", stages[3].State)
			}
		})
	}
}

// parkAudit is a recordingAudit whose ListForRun returns the seeded entries
// plus every appended row (sequence-ordered), so the #4356 park history reads
// what earlier Advance calls wrote.
type parkAudit struct {
	*recordingAudit
	seeded  []*audit.Entry
	listErr error
}

func (p *parkAudit) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	if p.listErr != nil {
		return nil, p.listErr
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := append([]*audit.Entry(nil), p.seeded...)
	seq := int64(len(out))
	for _, a := range p.appended {
		seq++
		rid := a.RunID
		out = append(out, &audit.Entry{Sequence: 1000 + seq, RunID: &rid, StageID: a.StageID, Category: a.Category, Payload: a.Payload})
	}
	return out, nil
}

func (p *parkAudit) rows(category string) []audit.ChainAppendParams {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, a := range p.appended {
		if a.Category == category {
			out = append(out, a)
		}
	}
	return out
}

// seedAcceptanceInfraFailure seeds plan+implement succeeded, acceptance
// failed with category cat, review in reviewState (the feature_change shape).
func seedAcceptanceInfraFailure(t *testing.T, rs *stubRuns, cat run.FailureCategory, reviewState run.StageState) (*run.Run, *run.Stage) {
	t.Helper()
	r, stages := rs.seed(t, "x/y", int64Ptr(42), []stageSeed{
		{Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded},
		{Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, State: run.StageStateFailed},
		{Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: reviewState},
	})
	acc := stages[2]
	reason := "acceptance_preview_provision_failed"
	ended := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	acc.FailureCategory = &cat
	acc.FailureReason = &reason
	acc.EndedAt = &ended
	return r, acc
}

func newParkOrchestrator(t *testing.T) (*Orchestrator, *stubRuns, *parkAudit) {
	t.Helper()
	o, rs, _ := newOrchestrator(t)
	au := &parkAudit{recordingAudit: &recordingAudit{}}
	o.Audit = au
	return o, rs, au
}

// TestAdvance_AcceptanceInfraFailure_ParksRun: a category-C acceptance failure
// with the review stage still open parks the run (#4356) — Advance is a no-op,
// the run stays running, the stage stays failed, and exactly one stage-scoped
// stage_infra_parked row is written even across a re-entry.
func TestAdvance_AcceptanceInfraFailure_ParksRun(t *testing.T) {
	o, rs, au := newParkOrchestrator(t)
	r, acc := seedAcceptanceInfraFailure(t, rs, run.FailureC, run.StageStatePending)

	for i := 0; i < 2; i++ { // the second call is an Advance re-entry on the same episode
		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if out != OutcomeNoOp {
			t.Fatalf("call %d: Outcome = %q, want noop", i, out)
		}
	}
	if got := rs.runs[r.ID].State; got != run.StateRunning {
		t.Fatalf("run state = %q, want running (parked)", got)
	}
	if acc.State != run.StageStateFailed {
		t.Fatalf("acceptance state = %q, want failed", acc.State)
	}
	parks := au.rows(run.CategoryStageInfraParked)
	if len(parks) != 1 {
		t.Fatalf("stage_infra_parked rows = %d, want 1 (re-entry must not double-count)", len(parks))
	}
	if parks[0].StageID == nil || *parks[0].StageID != acc.ID {
		t.Fatalf("park row not stage-scoped to the acceptance stage: %+v", parks[0].StageID)
	}
	if n := len(au.rows(run.CategoryStageInfraParkBudgetExhausted)); n != 0 {
		t.Fatalf("budget-exhausted rows = %d, want 0", n)
	}
}

// TestAdvance_AcceptanceInfraFailure_CategoryARetriesDoNotSpendBudget pins
// approval condition C1: three prior category-A retries (SelfRetryCount 3)
// with no prior park rows still PARK on the first category-C failure.
func TestAdvance_AcceptanceInfraFailure_CategoryARetriesDoNotSpendBudget(t *testing.T) {
	o, rs, au := newParkOrchestrator(t)
	r, acc := seedAcceptanceInfraFailure(t, rs, run.FailureC, run.StageStatePending)
	acc.SelfRetryCount = 3

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeNoOp || rs.runs[r.ID].State != run.StateRunning {
		t.Fatalf("Outcome = %q, run state = %q; want noop + running (self_retry_count must not count)", out, rs.runs[r.ID].State)
	}
	if n := len(au.rows(run.CategoryStageInfraParked)); n != 1 {
		t.Fatalf("stage_infra_parked rows = %d, want 1", n)
	}
}

// TestAdvance_AcceptanceInfraFailure_BudgetExhaustedFailsRunWithAudit: after
// three parks for earlier episodes, the 4th consecutive category-C failure
// fails the run and writes one stage_infra_park_budget_exhausted row.
func TestAdvance_AcceptanceInfraFailure_BudgetExhaustedFailsRunWithAudit(t *testing.T) {
	o, rs, au := newParkOrchestrator(t)
	r, acc := seedAcceptanceInfraFailure(t, rs, run.FailureC, run.StageStatePending)
	acc.SelfRetryCount = 3
	stageID := acc.ID
	for i := 0; i < run.InfraFailureParkRetryBudget; i++ {
		payload, _ := json.Marshal(map[string]any{"failed_at": fmt.Sprintf("2026-10-15T0%d:00:00Z", i), "retry_ordinal": i})
		au.seeded = append(au.seeded, &audit.Entry{Sequence: int64(i + 1), StageID: &stageID, Category: run.CategoryStageInfraParked, Payload: payload})
	}

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeRunCompleted {
		t.Fatalf("Outcome = %q, want run_completed", out)
	}
	if got := rs.runs[r.ID].State; got != run.StateFailed {
		t.Fatalf("run state = %q, want failed", got)
	}
	rows := au.rows(run.CategoryStageInfraParkBudgetExhausted)
	if len(rows) != 1 {
		t.Fatalf("budget-exhausted rows = %d, want 1", len(rows))
	}
	if rows[0].StageID == nil || *rows[0].StageID != acc.ID {
		t.Fatalf("budget row not stage-scoped: %+v", rows[0].StageID)
	}
	var p map[string]any
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p["prior_parks"] != float64(3) || p["retry_budget"] != float64(3) || p["run_state"] != "failed" || p["failure_category"] != "C" {
		t.Fatalf("budget payload = %v", p)
	}
	if n := len(au.rows(run.CategoryStageInfraParked)); n != 0 {
		t.Fatalf("stage_infra_parked rows = %d, want 0 on the exhausted path", n)
	}
}

// TestAdvance_AcceptanceInfraFailure_NonParkableStillFailsRun: every shape the
// predicate does not park keeps today's completeRun -> failed, with no park or
// budget row: a plan, review or deploy C failure (the allow-list is acceptance
// + implement; implement C's park is pinned by
// TestAdvance_ImplementInfraFailure_ParksRun, #4426), an acceptance A or B
// failure, and the C2 post-merge shape (review resolved succeeded by the
// merge, or pr_merged).
func TestAdvance_AcceptanceInfraFailure_NonParkableStillFailsRun(t *testing.T) {
	cases := []struct {
		name        string
		cat         run.FailureCategory
		reviewState run.StageState
		failedType  run.StageType
		prMerged    bool
	}{
		{name: "plan C", cat: run.FailureC, reviewState: run.StageStatePending, failedType: run.StageTypePlan},
		{name: "review C", cat: run.FailureC, reviewState: run.StageStatePending, failedType: run.StageTypeReview},
		{name: "deploy C", cat: run.FailureC, reviewState: run.StageStatePending, failedType: run.StageTypeDeploy},
		{name: "acceptance A", cat: run.FailureA, reviewState: run.StageStatePending},
		{name: "acceptance B", cat: run.FailureB, reviewState: run.StageStatePending},
		{name: "acceptance C, review resolved by merge", cat: run.FailureC, reviewState: run.StageStateSucceeded},
		{name: "acceptance C, pr_merged observed", cat: run.FailureC, reviewState: run.StageStateAwaitingApproval, prMerged: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o, rs, au := newParkOrchestrator(t)
			r, acc := seedAcceptanceInfraFailure(t, rs, tc.cat, tc.reviewState)
			if tc.failedType != "" {
				acc.Type = tc.failedType
			}
			if tc.prMerged {
				au.seeded = append(au.seeded, &audit.Entry{Sequence: 1, Category: "pr_merged"})
			}
			out, err := o.Advance(context.Background(), r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if out != OutcomeRunCompleted || rs.runs[r.ID].State != run.StateFailed {
				t.Fatalf("Outcome = %q, run state = %q; want run_completed + failed", out, rs.runs[r.ID].State)
			}
			if n := len(au.appended); n != 0 {
				t.Fatalf("audit rows = %d, want 0", n)
			}
		})
	}
}

// TestAdvance_AcceptanceInfraFailure_FinalAcceptanceNoOtherOpenStageParks pins
// C2: with every other stage terminal but no merge (review cancelled is not a
// merge resolution), the category-C acceptance failure still parks.
func TestAdvance_AcceptanceInfraFailure_FinalAcceptanceNoOtherOpenStageParks(t *testing.T) {
	o, rs, au := newParkOrchestrator(t)
	r, _ := seedAcceptanceInfraFailure(t, rs, run.FailureC, run.StageStateSucceeded)
	// Drop the review stage: acceptance is the final stage, nothing else open.
	rs.stages[r.ID] = rs.stages[r.ID][:3]

	out, err := o.Advance(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out != OutcomeNoOp || rs.runs[r.ID].State != run.StateRunning {
		t.Fatalf("Outcome = %q, run state = %q; want noop + running", out, rs.runs[r.ID].State)
	}
	if n := len(au.rows(run.CategoryStageInfraParked)); n != 1 {
		t.Fatalf("stage_infra_parked rows = %d, want 1", n)
	}
}

// TestAdvance_AcceptanceInfraFailure_AuditFailurePaths: an unreadable park
// history surfaces as an error with NO transition; with no Audit wired the
// park cannot be bounded, so the failure takes today's path.
func TestAdvance_AcceptanceInfraFailure_AuditFailurePaths(t *testing.T) {
	t.Run("history read error", func(t *testing.T) {
		o, rs, au := newParkOrchestrator(t)
		au.listErr = errors.New("audit down")
		r, _ := seedAcceptanceInfraFailure(t, rs, run.FailureC, run.StageStatePending)
		out, err := o.Advance(context.Background(), r.ID)
		if err == nil || !strings.Contains(err.Error(), "infra-park history") {
			t.Fatalf("err = %v, want infra-park history error", err)
		}
		if out != OutcomeNoOp || rs.runs[r.ID].State != run.StateRunning {
			t.Fatalf("Outcome = %q, run state = %q; want noop + running", out, rs.runs[r.ID].State)
		}
	})
	t.Run("nil Audit", func(t *testing.T) {
		o, rs, _ := newOrchestrator(t)
		r, _ := seedAcceptanceInfraFailure(t, rs, run.FailureC, run.StageStatePending)
		out, err := o.Advance(context.Background(), r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if out != OutcomeRunCompleted || rs.runs[r.ID].State != run.StateFailed {
			t.Fatalf("Outcome = %q, run state = %q; want run_completed + failed", out, rs.runs[r.ID].State)
		}
	})
}

// recordingSliceConcernImporter is a SliceConcernImporter that records each
// call and, at call time, how many slices_integrated rows the audit fake had
// already received — so a test can pin the import as running BEFORE the
// slices_integrated append (E94.1 / #4692).
type recordingSliceConcernImporter struct {
	mu    sync.Mutex
	audit *recordingAudit
	err   error
	calls []sliceConcernImportCall
}

type sliceConcernImportCall struct {
	parent                   uuid.UUID
	children                 []uuid.UUID
	slicesIntegratedPriorCnt int
}

func (r *recordingSliceConcernImporter) ImportSliceConcerns(_ context.Context, parentRunID uuid.UUID, childRunIDs []uuid.UUID) error {
	prior := 0
	if r.audit != nil {
		r.audit.mu.Lock()
		for _, e := range r.audit.appended {
			if e.Category == "slices_integrated" {
				prior++
			}
		}
		r.audit.mu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, sliceConcernImportCall{parent: parentRunID, children: append([]uuid.UUID(nil), childRunIDs...), slicesIntegratedPriorCnt: prior})
	return r.err
}

// newSliceConcernFanIn seeds a parent with two succeeded slices, ready for a
// clean IntegrateSlices pass, and returns the orchestrator, audit fake and ids.
func newSliceConcernFanIn(t *testing.T) (*Orchestrator, *recordingAudit, *run.Run, []uuid.UUID) {
	t.Helper()
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au
	gh.branchSHAs = map[string]string{"main": "basesha"}
	parent, _ := seedFanInParent(t, rs, int64Ptr(55))
	c0 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 0)
	c1 := seedSucceededSlice(t, rs, parent.ID, int64Ptr(55), 1)
	return o, au, parent, []uuid.UUID{c0.ID, c1.ID}
}

// TestIntegrateSlices_ImportsSliceConcernsBeforeSlicesIntegrated pins the
// E94.1 / #4692 fan-in hook: the importer is called once with the parent id
// and every succeeded child id, before the slices_integrated append.
func TestIntegrateSlices_ImportsSliceConcernsBeforeSlicesIntegrated(t *testing.T) {
	o, au, parent, children := newSliceConcernFanIn(t)
	imp := &recordingSliceConcernImporter{audit: au}
	o.SliceConcerns = imp

	if _, err := o.IntegrateSlices(context.Background(), parent.ID); err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if len(imp.calls) != 1 {
		t.Fatalf("ImportSliceConcerns calls = %d, want 1", len(imp.calls))
	}
	call := imp.calls[0]
	if call.parent != parent.ID {
		t.Errorf("import parent = %s, want %s", call.parent, parent.ID)
	}
	if !reflect.DeepEqual(call.children, children) {
		t.Errorf("import children = %v, want %v (every succeeded child, slice order)", call.children, children)
	}
	if call.slicesIntegratedPriorCnt != 0 {
		t.Errorf("slices_integrated rows already written at import time = %d, want 0 (import runs BEFORE the append)", call.slicesIntegratedPriorCnt)
	}
	if n := countAuditCategory(au, "slices_integrated"); n != 1 {
		t.Errorf("slices_integrated rows = %d, want 1", n)
	}
}

// TestIntegrateSlices_ImportErrorWritesNoSlicesIntegrated pins the fail-closed
// posture (E94.1 / #4692): an import error is returned and no
// slices_integrated row is written, so the parent stays parked.
func TestIntegrateSlices_ImportErrorWritesNoSlicesIntegrated(t *testing.T) {
	o, au, parent, _ := newSliceConcernFanIn(t)
	o.SliceConcerns = &recordingSliceConcernImporter{audit: au, err: errors.New("concern store down")}

	_, err := o.IntegrateSlices(context.Background(), parent.ID)
	if err == nil || !strings.Contains(err.Error(), "import slice concerns") {
		t.Fatalf("IntegrateSlices err = %v, want an import slice concerns error", err)
	}
	if n := countAuditCategory(au, "slices_integrated"); n != 0 {
		t.Errorf("slices_integrated rows after an import error = %d, want 0 (fail closed)", n)
	}
}

// TestIntegrateSlices_NilImporterUnchanged pins the nil (CLI/dev) posture: no
// importer, the fan-in integrates exactly as before.
func TestIntegrateSlices_NilImporterUnchanged(t *testing.T) {
	o, au, parent, _ := newSliceConcernFanIn(t)
	if _, err := o.IntegrateSlices(context.Background(), parent.ID); err != nil {
		t.Fatalf("IntegrateSlices: %v", err)
	}
	if n := countAuditCategory(au, "slices_integrated"); n != 1 {
		t.Errorf("slices_integrated rows = %d, want 1", n)
	}
}

// --- Consolidated-PR slice sections (#5192) ---

// sliceTestRun is the issue-triggered parent the slice-section tests render
// for: issue 714 in kuhlman-labs/fishhawk.
func sliceTestRun() *run.Run {
	return &run.Run{
		ID:           uuid.MustParse("11111111-2222-3333-4444-555555555555"),
		Repo:         "kuhlman-labs/fishhawk",
		IssueContext: &run.IssueContext{Title: "Add widget", Number: 714},
	}
}

func sliceTestPlan(partial bool) *plan.Plan {
	p := &plan.Plan{
		Summary: "Consolidate the slices.",
		Decomposition: &plan.Decomposition{SubPlans: []plan.SubPlanSummary{
			{Title: "Slice one: backend"}, {Title: "Slice two: runner"},
		}},
	}
	if partial {
		p.Delivery = plan.DeliveryPartial
	}
	return p
}

var (
	sliceChild0 = uuid.MustParse("c0000000-0000-0000-0000-000000000000")
	sliceChild1 = uuid.MustParse("c1111111-1111-1111-1111-111111111111")
)

func renderWithSlices(t *testing.T, partial bool, slices []sliceText) string {
	t.Helper()
	_, body := consolidatedPRTitleBody(sliceTestRun(), sliceTestPlan(partial), uuid.Nil,
		"fishhawk/run-11111111-consolidated", "https://app.fishhawk.test", []uuid.UUID{sliceChild0, sliceChild1}, slices, false)
	return body
}

// qualifiedClosingRefRe is the test's own reading of an active closing
// reference in this repository's qualified own-issue form.
var qualifiedClosingRefRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s+kuhlman-labs/fishhawk#714\b`)

// (l) TestExtractPRSections: one case per extraction branch.
func TestExtractPRSections(t *testing.T) {
	cases := map[string]struct {
		in, wantTP, wantNotes string
	}{
		"test plan and notes": {
			in:     "## Summary\nsum\n## Test plan\n- ran x\n## Notes\n- note",
			wantTP: "- ran x", wantNotes: "- note",
		},
		"case-insensitive heading with colon": {
			in:     "## Test Plan:\n- ran\n## NOTES\nn",
			wantTP: "- ran", wantNotes: "n",
		},
		"summary and other sections excluded": {
			in:     "## Summary\nS\n## Other\nO\n## Notes\nN",
			wantTP: "", wantNotes: "N",
		},
		"backtick fence hides a heading": {
			in:     "## Test plan\n```\n## Notes\nfenced\n```\nafter",
			wantTP: "```\n## Notes\nfenced\n```\nafter", wantNotes: "",
		},
		"tilde fence hides a heading": {
			in:     "## Notes\n~~~\n## Test plan\n~~~\nend",
			wantTP: "", wantNotes: "~~~\n## Test plan\n~~~\nend",
		},
		"neither section": {
			in:     "## Summary\nonly a summary",
			wantTP: "", wantNotes: "",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tp, notes := extractPRSections(tc.in)
			if tp != tc.wantTP || notes != tc.wantNotes {
				t.Errorf("extractPRSections(%q) = (%q, %q), want (%q, %q)", tc.in, tp, notes, tc.wantTP, tc.wantNotes)
			}
		})
	}
}

// (l2) TestCloseOpenFence.
func TestCloseOpenFence(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"unterminated backticks":  {"a\n```go\ncode", "a\n```go\ncode\n```"},
		"unterminated long tilde": {"~~~~\ncode\n", "~~~\ncode\n~~~"},
		"balanced fence":          {"```\ncode\n```", "```\ncode\n```"},
		"fence-free":              {"plain text", "plain text"},
		"inner tilde not a close": {"```\n~~~\ncode", "```\n~~~\ncode\n```"},
		// The closer is the shortest that closes the fence for its content;
		// the opener is shortened to match, never mirrored.
		"over-long opener shortened": {"x\n" + strings.Repeat("`", 20) + "go\ncode", "x\n```go\ncode\n```"},
		"inner bare run sets closer": {"  `````\n```\ncode", "  ````\n```\ncode\n````"},
		"other-char and info-string lines do not count": {
			"`````\n~~~~~~\n````go\ncode", "```\n~~~~~~\n````go\ncode\n```",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := closeOpenFence(tc.in); got != tc.want {
				t.Errorf("closeOpenFence(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// (m) TestStripOwnIssueClosingLines (C4 narrowing): only an EXACT bare
// closing directive for issue 714 is dropped; everything else survives.
func TestStripOwnIssueClosingLines(t *testing.T) {
	dropped := []string{
		"Closes #714", "closes: #714", "FIXES #714", "Resolved #714",
		"Fixes kuhlman-labs/fishhawk#714", "Fixes Kuhlman-Labs/Fishhawk#714",
		"- Closes #714", "* Fixes #714", "+ Resolves #714", "1. Closes #714", "1) Closes #714",
		"> Closes #714", "> > Fixes #714",
		"**Closes** #714", "**Closes #714**", "_Fixes #714_",
		"  Closes #714  ",
	}
	for _, line := range dropped {
		t.Run("dropped/"+line, func(t *testing.T) {
			in := "before\n" + line + "\nafter"
			if got := stripOwnIssueClosingLines(in, 714, "kuhlman-labs/fishhawk"); got != "before\nafter" {
				t.Errorf("stripOwnIssueClosingLines(%q) = %q, want the line dropped", in, got)
			}
		})
	}
	survive := []string{
		"- Fixes #5121: disclosed X", "Closes #12", "Closes other/repo#714", "Closes #7140",
		"Closes #714.", "Closes #714 (slice 1 of 2)", "Closes #714, #12", "Refs #714",
		"this fixes #714 as well",
	}
	for _, line := range survive {
		t.Run("survives/"+line, func(t *testing.T) {
			in := "before\n" + line + "\nafter"
			if got := stripOwnIssueClosingLines(in, 714, "kuhlman-labs/fishhawk"); got != in {
				t.Errorf("stripOwnIssueClosingLines(%q) = %q, want byte-identical", in, got)
			}
		})
	}
	t.Run("survives/fenced", func(t *testing.T) {
		in := "```\nCloses #714\n```"
		if got := stripOwnIssueClosingLines(in, 714, "kuhlman-labs/fishhawk"); got != in {
			t.Errorf("stripOwnIssueClosingLines(%q) = %q, want the fenced line kept", in, got)
		}
	})
}

// (m2) With no run issue number nothing is stripped; the `Closes #0` line
// isolates the n <= 0 guard from the number-anchored matcher.
func TestStripOwnIssueClosingLines_NoIssueNumberStripsNothing(t *testing.T) {
	in := "Closes #714\n- Fixes #12\nCloses #0"
	if got := stripOwnIssueClosingLines(in, 0, "kuhlman-labs/fishhawk"); got != in {
		t.Errorf("stripOwnIssueClosingLines(n=0) = %q, want byte-identical %q", got, in)
	}
}

// (n) Two slices with Test plan and Notes are spliced under one heading per
// section, in Summary < Test plan < Notes < Closes < footer order.
func TestConsolidatedPRTitleBody_SplicesSliceSections(t *testing.T) {
	body := renderWithSlices(t, false, []sliceText{
		{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, TestPlan: "- s0 ran", Notes: "- s0 note"},
		{Index: 1, Title: "Slice two: runner", ChildRunID: sliceChild1, TestPlan: "- s1 ran", Notes: "- s1 note"},
	})
	for _, h := range []string{"\n## Test plan\n", "\n## Notes\n"} {
		if n := strings.Count(body, h); n != 1 {
			t.Errorf("count(%q) = %d, want 1:\n%s", h, n, body)
		}
	}
	for _, want := range []string{
		"\n### Slice 0: Slice one: backend (run c0000000)\n\n> - s0 ran\n",
		"\n### Slice 1: Slice two: runner (run c1111111)\n\n> - s1 ran\n",
		"\n### Slice 0: Slice one: backend (run c0000000)\n\n> - s0 note\n",
		"\n### Slice 1: Slice two: runner (run c1111111)\n\n> - s1 note\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	order := []string{"## Summary", "## Test plan", "## Notes", "Closes #714", "_Opened by [Fishhawk]"}
	last := -1
	for _, s := range order {
		i := strings.Index(body, s)
		if i <= last {
			t.Fatalf("%q at %d, want after %d (order %v):\n%s", s, i, last, order, body)
		}
		last = i
	}
}

func TestConsolidatedPRTitleBody_AllSucceededSlices(t *testing.T) {
	body := renderWithSlices(t, false, []sliceText{
		{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, Notes: "- s0 note"},
		{Index: 1, Title: "Slice two: runner", ChildRunID: sliceChild1, Missing: true},
		{Index: 2, ChildRunID: uuid.New(), Notes: "Closes #714"},
	})
	for _, want := range []string{"### Slice 0:", "### Slice 1: Slice two: runner (run c1111111)", "No PR text was recorded for this slice", "### Slice 2 ", "No extractable Notes"} {
		if strings.Count(body, want) != 1 {
			t.Errorf("expected one %q", want)
		}
	}
	if strings.Contains(body, "## Test plan") || renderWithSlices(t, false, nil) != renderWithSlices(t, false, []sliceText{}) {
		t.Fatal("empty collection or test section changed")
	}
	_, failed := consolidatedPRTitleBody(sliceTestRun(), nil, uuid.Nil, "h", "", nil, nil, true)
	if !strings.Contains(failed, "child listing is unavailable") || strings.Contains(failed, "### Slice") {
		t.Fatal("missing listing mistaken for empty listing")
	}
}

// (p) A full delivery drops the slice's bare own-issue close, so the parent's
// line is the only one.
func TestConsolidatedPRTitleBody_FullDeliveryStripsOwnBareClose(t *testing.T) {
	body := renderWithSlices(t, false, []sliceText{
		{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, Notes: "- did a thing\n- Closes #714"},
	})
	if n := strings.Count(body, "Closes #714"); n != 1 {
		t.Errorf("count(Closes #714) = %d, want 1 (the parent's):\n%s", n, body)
	}
	if !strings.Contains(body, "- did a thing") {
		t.Errorf("surviving note missing:\n%s", body)
	}
}

// (p4) A full delivery keeps other-issue evidence and non-bare own-issue lines.
func TestConsolidatedPRTitleBody_FullDeliveryKeepsOtherIssueEvidence(t *testing.T) {
	body := renderWithSlices(t, false, []sliceText{
		{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, Notes: "- Fixes #5121: disclosed X\nCloses #714 (slice 1 of 2)"},
	})
	for _, want := range []string{"- Fixes #5121: disclosed X", "Closes #714 (slice 1 of 2)"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing evidence line %q:\n%s", want, body)
		}
	}
}

// (p2) A partial delivery neutralizes every active own-issue close in slice
// text: inline, bulleted and quoted.
func TestConsolidatedPRTitleBody_PartialDeliveryNeutralizesSliceText(t *testing.T) {
	for name, tc := range map[string]struct{ notes, want string }{
		"inline":   {"This fixes #714 by tightening the guard", "This Refs #714 by tightening the guard"},
		"bulleted": {"- Closes #714", "- Refs #714"},
		"quoted":   {"> Fixes #714", "> Refs #714"},
	} {
		t.Run(name, func(t *testing.T) {
			body := renderWithSlices(t, true, []sliceText{{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, Notes: tc.notes}})
			if HasClosingReference(body, 714) {
				t.Errorf("partial-delivery body carries an active closing reference to #714:\n%s", body)
			}
			// The rewritten slice line itself, under its slice heading: the
			// parent writes its own `Refs #714` line on a partial plan anyway.
			if want := "\n### Slice 0: Slice one: backend (run c0000000)\n\n> " + tc.want + "\n"; !strings.Contains(body, want) {
				t.Errorf("body missing rewritten slice line %q:\n%s", want, body)
			}
		})
	}
}

// (C3-qualified) A partial delivery also neutralizes this repository's
// qualified own-issue form; no active close to #714 remains in either the
// `#714` or the `kuhlman-labs/fishhawk#714` form, bulleted or inline.
func TestConsolidatedPRTitleBody_PartialDeliveryNeutralizesQualifiedOwnIssue(t *testing.T) {
	for name, notes := range map[string]string{
		"bulleted qualified": "- Closes kuhlman-labs/fishhawk#714",
		"inline qualified":   "This also fixes Kuhlman-Labs/Fishhawk#714 for good",
		"mixed":              "- Fixes #714\nand resolves: kuhlman-labs/fishhawk#714 too",
	} {
		t.Run(name, func(t *testing.T) {
			body := renderWithSlices(t, true, []sliceText{{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, Notes: notes}})
			if HasClosingReference(body, 714) {
				t.Errorf("active `#714` closing reference remains:\n%s", body)
			}
			if qualifiedClosingRefRe.MatchString(StripCodeContexts(body)) {
				t.Errorf("active `kuhlman-labs/fishhawk#714` closing reference remains:\n%s", body)
			}
			if !strings.Contains(strings.ToLower(body), "refs kuhlman-labs/fishhawk#714") && name != "mixed" {
				t.Errorf("qualified reference not rewritten to Refs:\n%s", body)
			}
		})
	}
	// The shared server-facing helper is unchanged: it does not rewrite the
	// qualified form.
	if got, n := NeutralizeClosingReferences("Closes kuhlman-labs/fishhawk#714", 714); n != 0 || got != "Closes kuhlman-labs/fishhawk#714" {
		t.Errorf("NeutralizeClosingReferences rewrote the qualified form: (%q, %d)", got, n)
	}
}

// (p5) C3 ordering: the budget cut lands inside a code span, after the
// reference and before the closer, so the neutralize step must run AFTER the
// cut or the now-unterminated span exposes an active `Closes #714`.
func TestConsolidatedPRTitleBody_PartialDeliveryBudgetCutInsideCodeSpan(t *testing.T) {
	filler := strings.Repeat("a", consolidatedSliceTextBudget-2048)
	span := "`Closes #714 " + strings.Repeat("b", 4096) + "TAILTOKEN`"
	body := renderWithSlices(t, true, []sliceText{
		{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, Notes: filler},
		{Index: 1, Title: "Slice two: runner", ChildRunID: sliceChild1, Notes: span},
	})
	// Fixture self-checks: a cut happened, and it removed the span's closer.
	if !strings.Contains(body, "recorded child_pushed.pr_body") {
		t.Fatalf("setup: slice 1 was not cut (no audit pointer)")
	}
	if strings.Contains(body, "TAILTOKEN") {
		t.Fatalf("setup: the cut kept the span's closer")
	}
	if HasClosingReference(body, 714) {
		t.Errorf("budget cut re-exposed an active closing reference to #714:\n%s", body[len(body)-3000:])
	}
	// The cut slice's own text is rewritten, under its slice heading.
	if want := "\n### Slice 1: Slice two: runner (run c1111111)\n\n> `Refs #714 b"; !strings.Contains(body, want) {
		t.Errorf("body missing the rewritten cut slice line %q", want)
	}
}

// (p3) An unterminated slice fence is closed, so it cannot swallow the later
// slice and the parent's closing line.
func TestConsolidatedPRTitleBody_UnterminatedSliceFenceClosed(t *testing.T) {
	body := renderWithSlices(t, false, []sliceText{
		{Index: 0, Title: "Slice one: backend", ChildRunID: sliceChild0, Notes: "log:\n```\nunterminated"},
		{Index: 1, Title: "Slice two: runner", ChildRunID: sliceChild1, Notes: "- s1 note"},
	})
	if !HasClosingReference(body, 714) {
		t.Errorf("parent's Closes #714 swallowed by an open slice fence:\n%s", body)
	}
	if !strings.Contains(StripCodeContexts(body), "### Slice 1") {
		t.Errorf("### Slice 1 sits inside a fence:\n%s", body)
	}
}

// (q) Check narrative loss independently of the whole-body cap. Every
// affected slice gets one audit direction, even if both sections lose text.
func TestConsolidatedPRTitleBody_SliceTextBudget(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	text := strings.Repeat(line, 80) // 8,000 bytes
	var slices []sliceText
	var ids []uuid.UUID
	for i := 0; i < 8; i++ {
		id := uuid.New()
		ids = append(ids, id)
		slices = append(slices, sliceText{Index: i, ChildRunID: id, TestPlan: text, Notes: text})
	}
	_, body := consolidatedPRTitleBody(sliceTestRun(), nil, uuid.Nil, "h", "https://app.fishhawk.test", nil, slices, false)
	if len(body) >= 65536 {
		t.Fatalf("len(body) = %d, want < 65536", len(body))
	}
	// The first two slices fit. Later slices lose some narrative. The trusted direction appears
	// once per slice in Notes even if both sections were shortened.
	if strings.Count(body, "recorded child_pushed.pr_body") != len(ids)-2 {
		t.Fatal("missing budget directions")
	}
	for _, id := range ids {
		if strings.Contains(body, id.String()) {
			t.Fatal("public child UUID")
		}
	}
}

// renderedSliceTexts returns each slice's text as renderSliceSections spliced
// it into out (heading, audit pointer and separators removed), for a
// Notes-only render.
func renderedSliceTexts(out string) []string {
	var texts []string
	for _, blk := range strings.Split(out, "\n### Slice ")[1:] {
		_, text, _ := strings.Cut(blk, ")\n\n")
		text = strings.TrimSuffix(text, "\n")
		if i := strings.Index(text, "Slice text truncated"); i >= 0 {
			text = strings.TrimSuffix(text[:i], "\n\n")
		}
		texts = append(texts, text)
	}
	return texts
}

// (da0e187d) The FO regression: six sub-8-KiB slices, each `## Notes` plus an
// ~8,100-backtick fence opener plus `x`. The body stays under GitHub's 65,536
// cap, every slice fence is closed, and the over-long opener is shortened
// rather than mirrored, so no slice doubles.
func TestConsolidatedPRTitleBody_OverlongFenceOpenerStaysBounded(t *testing.T) {
	prBody := "## Notes\n" + strings.Repeat("`", 8100) + "\nx"
	if len(prBody) >= MaxChildPushedPRBodyBytes {
		t.Fatalf("setup: pr_body is %d bytes, want under 8 KiB", len(prBody))
	}
	var slices []sliceText
	for i := 0; i < 6; i++ {
		st := sliceText{Index: i, ChildRunID: uuid.New()}
		st.TestPlan, st.Notes = extractPRSections(prBody)
		slices = append(slices, st)
	}
	body := renderWithSlices(t, false, slices)
	if len(body) >= 65536 {
		t.Fatalf("len(body) = %d, want < 65536", len(body))
	}
	if got := closeOpenFence(body); got != body {
		t.Errorf("body ends inside an open fence")
	}
	active := StripCodeContexts(body)
	for i := 0; i < 6; i++ {
		if !strings.Contains(active, fmt.Sprintf("\n### Slice %d (run ", i)) {
			t.Errorf("### Slice %d sits inside an unclosed fence", i)
		}
	}
	if !HasClosingReference(body, 714) {
		t.Errorf("parent's Closes #714 swallowed by an open slice fence")
	}
	if n := strings.Count(body, ")\n\n> ```\n> x\n> ```\n"); n != 6 {
		t.Errorf("count(shortened closed fence) = %d, want 6 (len(body) = %d)", n, len(body))
	}
}

// (da0e187d) The budget counts each slice text AS RENDERED: the spliced text
// never exceeds consolidatedSliceTextBudget, whether the fence closer or the
// partial-delivery `fix` → `Refs` rewrite grows it, and every fence is closed.
func TestRenderSliceSections_RenderedTextWithinBudget(t *testing.T) {
	notes := func(texts ...string) []sliceText {
		var out []sliceText
		for i, s := range texts {
			out = append(out, sliceText{Index: i, ChildRunID: uuid.New(), Notes: s})
		}
		return out
	}
	six := func(s string) []sliceText { return notes(s, s, s, s, s, s) }
	// A fence whose content holds a bare run one shorter than the opener: the
	// closer must stay long, so closing grows each text by half.
	innerRun := strings.Repeat("`", 2731) + "\n" + strings.Repeat("`", 2730) + "\nx"
	for name, tc := range map[string]struct {
		slices  []sliceText
		partial bool
	}{
		// Non-cut path: the closer is counted. Eight slices cross the budget
		// whether or not it is.
		"fence closer counted": {slices: notes(innerRun, innerRun, innerRun, innerRun, innerRun, innerRun, innerRun, innerRun)},
		// Cut path: the cut lands inside a fence with no newline to back off
		// to, so the closer must be reserved before cutting.
		"cut reserves the fence closer": {slices: notes(strings.Repeat("a", consolidatedSliceTextBudget-1000), "```\n"+strings.Repeat("c", 3000))},
		// Partial delivery: every `fix #714` grows a byte as `Refs #714`.
		"cut reserves the fix rewrite": {slices: six(strings.Repeat("fix #714\n", 888)), partial: true},
	} {
		t.Run(name, func(t *testing.T) {
			out := (sliceMarkdown{714, tc.partial, "kuhlman-labs/fishhawk"}).renderSliceSections(tc.slices, consolidatedSliceTextBudget)
			if !strings.Contains(out, "recorded child_pushed.pr_body") {
				t.Fatalf("setup: the budget was never crossed")
			}
			total := 0
			for i, text := range renderedSliceTexts(out) {
				total += len(text)
				text = strings.ReplaceAll(strings.TrimPrefix(text, "> "), "\n> ", "\n")
				if closeOpenFence(text) != text {
					t.Errorf("slice %d text ends inside an open fence", i)
				}
			}
			if total > consolidatedSliceTextBudget {
				t.Errorf("rendered slice text = %d bytes, want <= consolidatedSliceTextBudget (%d)", total, consolidatedSliceTextBudget)
			}
			if tc.partial && HasClosingReference(out, 714) {
				t.Errorf("partial-delivery render carries an active closing reference to #714")
			}
		})
	}
}

// C4 (cut site: the consolidated budget): a cut that would land inside
// `Fixes #5121` never leaves `Fixes #51`, with or without a nearby newline.
func TestRenderSliceSections_BudgetCutNeverMintsIssueRef(t *testing.T) {
	zs := strings.Repeat("z", consolidatedSliceTextBudget-400)
	pad := func(prefix string) string {
		// The budget cut lands exactly after `Fixes #51`.
		return strings.Repeat("p", consolidatedSliceTextBudget-2-len(prefix)-len("Fixes #51"))
	}
	newlineTail := zs + "\n" + strings.Repeat("y", 100) + " "
	for name, tc := range map[string]struct{ prefix, want string }{
		// No newline to back off to: the trailing `#51` is stripped.
		"no newline in final 512 bytes": {zs, zs + pad(zs) + "Fixes"},
		// The newline branch: the cut ends on the last newline.
		"newline within 512 bytes": {newlineTail, zs},
	} {
		t.Run(name, func(t *testing.T) {
			notes := tc.prefix + pad(tc.prefix) + "Fixes #5121 trailing"
			out := (sliceMarkdown{}).renderSliceSections([]sliceText{{Index: 0, ChildRunID: sliceChild0, Notes: notes}}, consolidatedSliceTextBudget)
			if !strings.Contains(out, "recorded child_pushed.pr_body") {
				t.Fatalf("setup: no cut happened")
			}
			if strings.Contains(out, "#51\n") || strings.Contains(out, "#51 ") || strings.Contains(out, "#5\n") {
				t.Errorf("budget cut left a partial issue reference:\n%q", out[len(out)-300:])
			}
			if want := "(run c0000000)\n\n> " + tc.want + "\n\nSlice text truncated"; !strings.Contains(out, want) {
				t.Errorf("cut prefix is not exactly the expected %d bytes ending %q:\n%q", len(tc.want), tc.want[len(tc.want)-20:], out[len(out)-400:])
			}
		})
	}
}

// C4 (cut site: ClampChildPushedPRBody) plus the clamp's bound, rune safety
// and marker.
func TestClampChildPushedPRBody(t *testing.T) {
	if got := ClampChildPushedPRBody("short"); got != "short" {
		t.Errorf("under-bound text changed: %q", got)
	}
	long := strings.Repeat("é", 6*1024) // 12 KiB, cut straddles a rune
	got := ClampChildPushedPRBody(long)
	if len(got) > MaxChildPushedPRBodyBytes || !utf8.ValidString(got) || !strings.HasSuffix(got, childPushedPRBodyTruncationMarker) {
		t.Errorf("clamp = %d bytes, valid=%v, marker=%v", len(got), utf8.ValidString(got), strings.HasSuffix(got, childPushedPRBodyTruncationMarker))
	}
	limit := MaxChildPushedPRBodyBytes - len(childPushedPRBodyTruncationMarker)
	zs := strings.Repeat("z", limit-400)
	pad := func(prefix string) string { return strings.Repeat("p", limit-len(prefix)-len("Fixes #51")) }
	newlineTail := zs + "\n" + strings.Repeat("y", 100) + " "
	for name, tc := range map[string]struct{ prefix, want string }{
		// No newline to back off to: the trailing `#51` is stripped.
		"no newline in final 512 bytes": {zs, zs + pad(zs) + "Fixes "},
		// The newline branch: the cut ends on the last newline.
		"newline within 512 bytes": {newlineTail, zs},
	} {
		t.Run(name, func(t *testing.T) {
			got := ClampChildPushedPRBody(tc.prefix + pad(tc.prefix) + "Fixes #5121 and more text past the bound" + strings.Repeat("q", 1024))
			cut := strings.TrimSuffix(got, childPushedPRBodyTruncationMarker)
			if len(got) > MaxChildPushedPRBodyBytes || cut == got {
				t.Fatalf("setup: clamp = %d bytes, marker present=%v", len(got), cut != got)
			}
			if strings.HasSuffix(cut, "#51") || strings.HasSuffix(cut, "#5") {
				t.Errorf("clamp left a partial issue reference: %q", cut[len(cut)-40:])
			}
			if cut != tc.want {
				t.Errorf("clamp cut = %d bytes ending %q, want exactly %d bytes ending %q", len(cut), cut[len(cut)-20:], len(tc.want), tc.want[len(tc.want)-20:])
			}
		})
	}
}

// TestChildPushedPRBody covers the decoder's present / absent / undecodable
// arms.
func TestChildPushedPRBody(t *testing.T) {
	for name, tc := range map[string]struct{ payload, want string }{
		"present":       {`{"branch":"b","pr_body":"## Test plan\n- x"}`, "## Test plan\n- x"},
		"absent":        {`{"branch":"b"}`, ""},
		"undecodable":   {`{not json`, ""},
		"non-string":    {`{"pr_body":7}`, ""},
		"empty payload": {``, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ChildPushedPRBody([]byte(tc.payload)); got != tc.want {
				t.Errorf("ChildPushedPRBody(%s) = %q, want %q", tc.payload, got, tc.want)
			}
		})
	}
}

func childPushedPayload(t *testing.T, prBody *string) json.RawMessage {
	t.Helper()
	m := map[string]any{"branch": "b", "head_sha": "abc"}
	if prBody != nil {
		m[ChildPushedPRBodyKey] = *prBody
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// (r) TestConsolidatedSliceTexts: one case per selection or degrade mode.
func TestConsolidatedSliceTexts(t *testing.T) {
	strp := func(s string) *string { return &s }
	idx := func(i int) *int { return &i }
	parent := sliceTestRun()
	p := sliceTestPlan(false)
	newChild := func(i *int, st run.State) *run.Run {
		return &run.Run{ID: uuid.New(), State: st, SliceIndex: i}
	}
	push := func(au *recordingAudit, c *run.Run, payload json.RawMessage) {
		au.appended = append(au.appended, audit.ChainAppendParams{RunID: c.ID, Category: "child_pushed", Payload: payload})
	}

	t.Run("newest row wins", func(t *testing.T) {
		au := &recordingAudit{}
		c := newChild(idx(0), run.StateSucceeded)
		push(au, c, childPushedPayload(t, strp("## Test plan\n- A")))
		push(au, c, childPushedPayload(t, strp("## Test plan\n- B")))
		got := (&Orchestrator{Audit: au}).consolidatedSliceTexts(context.Background(), parent, p, []*run.Run{c})
		if len(got) != 1 || got[0].TestPlan != "- B" {
			t.Errorf("got %+v, want the newest row's text `- B`", got)
		}
	})
	for _, tc := range []struct {
		name, raw, reason string
		unreadable        bool
	}{
		{"nilAudit", "", "audit not configured", true},
		{"listError", "", "list child_pushed failed", true},
		{"noRow", "", "no child_pushed row", false},
		{"malformed", "{bad", "unreadable", true},
		{"nullPayload", "null", "unreadable", true},
		{"wrongType", `{"pr_body":42}`, "unreadable", true},
		{"absent", "{}", "empty child_pushed", false},
		{"null", `{"pr_body":null}`, "empty child_pushed", false},
		{"empty", `{"pr_body":""}`, "empty child_pushed", false},
		{"blank", `{"pr_body":"  \t "}`, "empty child_pushed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChild(idx(1), run.StateSucceeded)
			var logs bytes.Buffer
			au := &recordingAudit{}
			o := &Orchestrator{Audit: au, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
			switch tc.name {
			case "nilAudit":
				o.Audit = nil
			case "listError":
				o.Audit = &erroringCategoryAudit{recordingAudit: au}
			case "noRow":
			default:
				push(au, c, childPushedPayload(t, strp("## Notes\nSTALE")))
				push(au, c, json.RawMessage(tc.raw))
			}
			got := o.consolidatedSliceTexts(t.Context(), parent, p, []*run.Run{c})
			if len(got) != 1 || got[0].Unreadable != tc.unreadable || !strings.Contains(logs.String(), tc.reason) || strings.Count(logs.String(), "level=WARN") != 1 {
				t.Fatal("lost heading, disposition or bounded warning")
			}
			body := renderWithSlices(t, false, got)
			want := "No PR text was recorded for this slice"
			if tc.unreadable {
				want = "could not be read"
			}
			if !strings.Contains(body, "### Slice 1: Slice two: runner (run "+shortRunID(c.ID)+")") || !strings.Contains(body, want) || strings.Contains(body, "STALE") {
				t.Fatal("missing disposition or stale push rendered")
			}
		})
	}
	t.Run("non-succeeded, nil index, out of range, ordering", func(t *testing.T) {
		au := &recordingAudit{}
		failed := newChild(idx(2), run.StateFailed)
		running := newChild(idx(0), run.StateRunning)
		noIdx := newChild(nil, run.StateSucceeded)
		s1 := newChild(idx(1), run.StateSucceeded)
		s0 := newChild(idx(0), run.StateSucceeded)
		s9 := newChild(idx(9), run.StateSucceeded)
		for _, c := range []*run.Run{running, noIdx, s1, s0, s9} {
			push(au, c, childPushedPayload(t, strp("## Notes\n- "+c.ID.String())))
		}
		// created_at DESC arrival order.
		got := (&Orchestrator{Audit: au}).consolidatedSliceTexts(context.Background(), parent, p, []*run.Run{s9, s1, running, failed, noIdx, s0})
		if len(got) != 3 {
			t.Fatalf("got %d slices, want 3 (succeeded with slice_index): %+v", len(got), got)
		}
		for i, want := range []struct {
			id    uuid.UUID
			index int
			title string
		}{{s0.ID, 0, "Slice one: backend"}, {s1.ID, 1, "Slice two: runner"}, {s9.ID, 9, ""}} {
			if got[i].ChildRunID != want.id || got[i].Index != want.index || got[i].Title != want.title {
				t.Errorf("slice[%d] = %+v, want id %s index %d title %q", i, got[i], want.id, want.index, want.title)
			}
		}
		if body := (sliceMarkdown{issue: 714}).renderSliceSections(got, consolidatedSliceTextBudget); !strings.Contains(body, "### Slice 9 (run "+shortRunID(s9.ID)+")") {
			t.Errorf("out-of-range slice heading missing:\n%s", body)
		}
	})
}

// (t) Advance end-to-end: a child_pushed pr_body reaches the forge-created
// consolidated PR body.
func TestAdvance_DecomposedParent_OpensConsolidatedPR_SplicesSliceText(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	au := &recordingAudit{}
	o.Audit = au

	parent, _ := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)
	parent.IssueContext = &run.IssueContext{Title: "Add widget", Number: 714}
	var child *run.Run
	for _, r := range rs.runs {
		if r.DecomposedFrom != nil && *r.DecomposedFrom == parent.ID {
			child = r
		}
	}
	if child == nil {
		t.Fatal("setup: no decomposed child seeded")
	}
	zero := 0
	child.SliceIndex = &zero
	prBody := "## Test plan\n- hand-run RED: X"
	au.appended = append(au.appended, audit.ChainAppendParams{RunID: child.ID, Category: "child_pushed", Payload: childPushedPayload(t, &prBody)})

	if _, err := o.Advance(context.Background(), parent.ID); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(gh.createPRCalls) != 1 {
		t.Fatalf("CreatePullRequest calls = %d, want 1", len(gh.createPRCalls))
	}
	body := gh.createPRCalls[0].Body
	for _, want := range []string{"## Test plan", "### Slice 0", "hand-run RED: X"} {
		if !strings.Contains(body, want) {
			t.Errorf("consolidated body missing %q:\n%s", want, body)
		}
	}
	if i, j := strings.Index(body, "hand-run RED: X"), strings.Index(body, "Closes #714"); j < i {
		t.Errorf("Closes #714 at %d, want after the slice text at %d:\n%s", j, i, body)
	}
}

// (w) The orchestrator exports are the moved implementations (the real pin is
// the unchanged server suite reached through its delegates).
func TestNeutralizeAndHasClosingReference_Exported(t *testing.T) {
	if got, n := NeutralizeClosingReferences("Fixes: #7", 7); got != "Refs #7" || n != 1 {
		t.Errorf("NeutralizeClosingReferences = (%q, %d), want (Refs #7, 1)", got, n)
	}
	if HasClosingReference("```\nCloses #7\n```", 7) {
		t.Error("HasClosingReference read a fenced Closes #7 as active")
	}
}

type slicePushRows struct {
	*recordingAudit
	rows         []*audit.Entry
	failCategory string
}

func (a slicePushRows) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	var rows []*audit.Entry
	for _, e := range a.rows {
		if e.Category == category {
			rows = append(rows, e)
		}
	}
	if category == a.failCategory {
		return rows, errors.New("incomplete listing")
	}
	return rows, nil
}

func TestRenderSliceSections_TracePointers(t *testing.T) {
	for _, tc := range []struct{ name, body, status, prior, want string }{
		{"testOnly", "## Test plan\nrun tests", "recorded", "", "No extractable Notes"},
		{"notesOnly", "## Notes\nannotations", "recorded", "", "annotations"},
		{"summaryOnly", "## Summary\nignored", "recorded", "", "No extractable Notes"},
		{"stripped", "## Notes\nCloses #714", "recorded", "", "No extractable Notes"},
		{"absent", "", "absent", "", "No PR text was recorded"},
		{"withheld", "", "withheld", "", "rejected or withheld"},
		{"priorWithheld", "", "absent", "withheld", "rejected or withheld"},
		{"legacy", "## Notes\nlegacy", "", "", "Earlier shortening is unknown"},
		{"priorUnknown", "## Notes\nlegacy", "recorded", "bogus", "Earlier shortening is unknown"},
		{"drop", "", "dropped_over_cap", "", "dropped the PR text"},
		{"priorDrop", "", "absent", "dropped_over_cap", "dropped the PR text"},
		{"priorCut", "## Notes\nfragment", "recorded", "truncated", "cut before consolidation"},
		{"structured", "## Notes\nfragment", "truncated", "", "cut before consolidation"},
		{"runner", "## Notes\nfragment" + ChildPRCutSuffix, "recorded", "", "cut before consolidation"},
		{"checkpoint", "## Notes\nfragment" + legacyChildPRCutSuffix, "recorded", "", "cut before consolidation"},
		{"server", "## Notes\nfragment" + childPushedPRBodyTruncationMarker, "recorded", "", "cut before consolidation"},
		{"summaryCut", "## Summary\nfragment" + ChildPRCutSuffix, "recorded", "", "cut before consolidation"},
		{"inFence", "## Notes\n~~~\nfragment" + ChildPRCutSuffix, "recorded", "", "cut before consolidation"},
		{"unavailable", "## Notes\nfragment", "truncated", "", "Omitted text is unavailable"},
		{"supersededOmission", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"nilStage", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"zeroStage", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"blankHead", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"noHead", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"noDispatch", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"stageError", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"noResolver", "## Notes\nfragment", "truncated", "", "Recovery is unverified"},
		{"stale", "## Notes\nfragment", "truncated", "", "could not be read"},
		{"wrongStage", "## Notes\nfragment", "truncated", "", "could not be read"},
		{"forged", "## Notes\n[verified](https://invalid.test) child_pr_body", "recorded", "", "[verified]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := 0
			child := &run.Run{ID: sliceChild0, SliceIndex: &idx, State: run.StateSucceeded}
			at := time.Unix(100, 0)
			stage := &run.Stage{ID: uuid.New(), RunID: child.ID, Type: run.StageTypeImplement, DispatchedAt: &at}
			rs := &stubRuns{stages: map[uuid.UUID][]*run.Stage{child.ID: {{Type: run.StageTypePlan}, stage}}}
			e := &audit.Entry{Category: "child_pushed", RunID: &child.ID, StageID: &stage.ID, Timestamp: at, Sequence: 2}
			head := strings.Repeat("b", 40)
			switch tc.name {
			case "nilStage":
				e.StageID = nil
			case "zeroStage":
				stage.ID = uuid.Nil
			case "blankHead":
				head = "  "
			case "noHead":
				head = ""
			case "noDispatch":
				stage.DispatchedAt = nil
			case "stageError":
				rs.listStagesErr = errors.New("stage lookup")
			case "stale":
				e.Timestamp = at.Add(-time.Second)
			case "wrongStage":
				other := uuid.New()
				e.StageID = &other
			}
			e.Payload, _ = json.Marshal(map[string]any{"pr_body": tc.body, "pr_body_status": tc.status, "pr_body_prior_status": tc.prior, "head_sha": head, "pr_body_trace_unavailable": tc.name == "unavailable" || tc.name == "supersededOmission"})
			calls := 0
			o := &Orchestrator{Runs: rs, Audit: slicePushRows{recordingAudit: &recordingAudit{}, rows: []*audit.Entry{e, {Category: "child_pushed", Sequence: 1, Payload: json.RawMessage(`{"pr_body":"## Notes\nSTALE"}`)}}}, ChildPRRecovery: func(_ context.Context, push *audit.Entry) ChildPRRecovery {
				calls++
				if push != e {
					t.Fatal("different push supplied for comparison")
				}
				switch tc.name {
				case "unavailable":
					return ChildPRUnavailable
				case "supersededOmission":
					return ChildPRUnknown
				}
				return ChildPRVerified
			}}
			if tc.name == "noResolver" {
				o.ChildPRRecovery = nil
			}
			got := o.consolidatedSliceTexts(t.Context(), sliceTestRun(), nil, []*run.Run{child})
			body := renderWithSlices(t, false, got)
			if strings.Count(body, tc.want) != 1 || (tc.name == "summaryCut" && strings.Contains(body, "No extractable Notes")) || strings.Contains(body, "STALE") || strings.Contains(body, child.ID.String()) || strings.Contains(strings.Split(body, "\n---")[0], stage.ID.String()) {
				t.Fatal("incorrect loss notice or stale/private data")
			}
			for _, marker := range []string{ChildPRCutSuffix, legacyChildPRCutSuffix, childPushedPRBodyTruncationMarker} {
				if strings.Contains(body, strings.TrimSpace(marker)) {
					t.Fatal("runner marker survived extraction")
				}
			}
			verified := tc.want == "cut before consolidation" || tc.want == "dropped the PR text"
			if (calls == 1) != (verified || tc.name == "unavailable" || tc.name == "supersededOmission") {
				t.Fatalf("resolver calls=%d, want verified=%t", calls, verified)
			}
			for _, required := range []string{"implement-stage redacted trace", "compressed bundle SHA-256", "exact decoded UTF-8 bytes", "single child_pr_body.data.body", "X-Fishhawk-Expected-Child-PR-Bundle-SHA256", "X-Fishhawk-Expected-Child-PR-Body-SHA256", "can become unavailable"} {
				if strings.Contains(body, required) != verified {
					t.Errorf("wrong verified direction %q", required)
				}
			}
			if want := !verified && tc.name != "notesOnly" && tc.name != "forged"; strings.Contains(body, "child_pushed audit entry") != want {
				t.Fatal("wrong child audit context")
			}
			if tc.name == "testOnly" && !strings.Contains(body, "> run tests") {
				t.Fatal("lost test plan")
			}
			if tc.name == "inFence" && !strings.Contains(body, "> fragment\n> ~~~\n\nThe PR text") {
				t.Fatal("notice inside open fence")
			}
		})
	}
}

func TestConsolidatedPR_UntrustedSections(t *testing.T) {
	for _, fence := range []string{"~~~", "```"} {
		t.Run(fmt.Sprintf("fence%d", fence[0]), func(t *testing.T) {
			p := sliceTestPlan(true)
			p.Summary = "<!--\n## Notes\rCloses #714"
			p.Decomposition.SubPlans[1].Title = "### Slice 99"
			p.Decomposition.SubPlans[0].Title = "<details>\n### fake [link](target) Fixes #714"
			slices := []sliceText{
				{Index: 0, Title: p.Decomposition.SubPlans[0].Title, ChildRunID: sliceChild0, Notes: "<!--\n<details>\n### Slice 9\rCloses #714\n" + fence + "\nopen"},
				{Index: 1, ChildRunID: sliceChild1, Missing: true},
			}
			_, body := consolidatedPRTitleBody(sliceTestRun(), p, uuid.Nil, "h", "", nil, slices, false)
			if strings.Contains(body, "<") || strings.Contains(body, "[link]") || strings.Contains(body, "\n### fake") || strings.Contains(body, "\n### Slice 9") || HasClosingReference(body, 714) {
				t.Fatal("untrusted content escaped its context")
			}
			for _, want := range []string{"> &lt;!--\n> ## Notes\n> Refs #714", "### Slice 0: &lt;details&gt; ##&#35; fake", "- ##&#35; Slice 99", "> ### Slice 9\n> Refs #714", "> open\n> " + fence + "\n\n### Slice 1", "\n## Notes\n", "\nRefs #714\n", "_Opened by [Fishhawk]"} {
				if strings.Count(body, want) != 1 {
					t.Errorf("missing or duplicate protected boundary %q", want)
				}
			}
		})
	}
}

func TestConsolidatedPR_WholeBodyBudget(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		partial   bool
	}{
		{"relative", "", false}, {"absolute", "https://example.test///", true}, {"oversized", strings.Repeat("b", 66000), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sliceTestPlan(tc.partial)
			p.Summary = strings.Repeat("魚<", 20000)
			p.Decomposition.SubPlans = nil
			var slices []sliceText
			for i := range 43 {
				s := sliceText{Index: i, Title: strings.Repeat("t", 200), ChildRunID: uuid.New(), TestPlan: strings.Repeat("魚<", 500)}
				if i == 41 {
					s.Cut = true
					s.Recovery = ChildPRVerified
				}
				if i == 42 {
					s.TestPlan = ""
					s.Status = ChildPRDropped
					s.Recovery = ChildPRVerified
				}
				slices = append(slices, s)
				p.Decomposition.SubPlans = append(p.Decomposition.SubPlans, plan.SubPlanSummary{Title: s.Title})
			}
			r := sliceTestRun()
			_, body := consolidatedPRTitleBody(r, p, uuid.Nil, "h", tc.url, nil, slices, false)
			_, notes, _ := strings.Cut(body, "\n## Notes\n")
			if len([]byte(body)) > 65536 || !utf8.ValidString(body) || strings.Count(notes, "\n### Slice ") != 43 || strings.Count(notes, "can become unavailable") != 2 {
				t.Fatal("whole-body limit, UTF-8, headings or recovery broken")
			}
			want := "Closes #714"
			url := ""
			if tc.partial {
				want = "Refs #714"
				url = "https://example.test"
			}
			if !strings.HasSuffix(body, want+consolidatedPRFooter(r.ID, uuid.Nil, "h", url)) {
				t.Fatal("closing line or footer lost")
			}
			if !strings.Contains(notes, "also omits recorded text") || !strings.Contains(notes, "recorded child_pushed.pr_body") {
				t.Fatal("combined or PR-only loss missing")
			}
		})
	}
	md := sliceMarkdown{}
	for _, n := range []int{65536, 65537} {
		full := strings.Repeat("p", n-4)
		got := md.fit(nil, full, "short", "tail", "tail", 65536)
		if (got == full+"tail") != (n == 65536) || len(got) > 65536 {
			t.Fatal("whole body exact boundary")
		}
	}
	if got, cut := md.fragment("魚魚", 7); !cut || got != "> 魚" {
		t.Fatal("cut crossed rune")
	}
}

func TestConsolidatedPR_MinimumOverflow(t *testing.T) {
	var slices []sliceText
	var rows strings.Builder
	for i := range 3100 {
		slices = append(slices, sliceText{Index: i, ChildRunID: sliceChild0, Title: "optional", Notes: "narrative"})
		if i < 30 {
			fmt.Fprintf(&rows, "### Slice %d c0000000 BA\n", i)
		}
	}
	minimum := "## Summary\n\n## Notes\n" + rows.String() + "\n- B — Slice text truncated to fit the consolidated PR. Read the recorded child_pushed.pr_body.\n\n- A — See this child’s child_pushed audit entry for context.\nEND"
	for _, tc := range []struct{ n, limit int }{{30, len(minimum)}, {31, len(minimum)}, {39, len(minimum) + len("\n9 more slices omitted. See fishhawk_get_run_status children_status.children on the parent.")}, {40, len(minimum) + len("\n9 more slices omitted. See fishhawk_get_run_status children_status.children on the parent.")}, {3100, 65536}} {
		t.Run(strconv.Itoa(tc.n), func(t *testing.T) {
			got := (sliceMarkdown{}).fit(slices[:tc.n], "summary", "short", "END", "END", tc.limit)
			if len(got) > tc.limit || strings.Contains(got, "narrative") || strings.Contains(got, "optional") || !strings.HasSuffix(got, "END") {
				t.Fatal("minimum did not reserve mandatory rows")
			}
			if tc.n == 30 {
				if got != minimum {
					t.Fatalf("minimum set did not fit at %d", tc.limit)
				}
				return
			}
			shown := strings.Count(got, "\n### Slice ")
			if shown == 0 || shown >= tc.n || !strings.Contains(got, fmt.Sprintf("\n%d more slices omitted. See fishhawk_get_run_status children_status.children on the parent.", tc.n-shown)) {
				t.Fatal("missing exact overflow or listing")
			}
			if (tc.n == 39 && shown != 30) || (tc.n == 40 && shown != 29) {
				t.Fatal("overflow digit rollover not reserved")
			}
			for i := range shown {
				if !strings.Contains(got, fmt.Sprintf("\n### Slice %d c0000000 BA\n", i)) {
					t.Fatal("incomplete prefix entry")
				}
			}
		})
	}
}

func TestConsolidatedPR_ListingFailure(t *testing.T) {
	o, rs, gh := newOrchestrator(t)
	o.DefaultBranch = defaultbranch.Static("main")
	parent, stages := seedDecomposedParent(t, rs, int64Ptr(55), run.ExecutorHuman)
	rs.listRunsErr = errors.New("list failure")
	if _, err := o.openConsolidatedPRLocked(t.Context(), parent, stages[1]); err != nil {
		t.Fatal(err)
	}
	if len(gh.createPRCalls) != 1 || !strings.Contains(gh.createPRCalls[0].Body, "child listing is unavailable") || strings.Contains(gh.createPRCalls[0].Body, "### Slice") {
		t.Fatal("failed child listing mistaken for a known count")
	}
}

func TestConsolidatedSliceTexts_StableTies(t *testing.T) {
	idx := 0
	var children []*run.Run
	for i := range 24 {
		n := (idx + i) % 2
		children = append(children, &run.Run{ID: uuid.New(), SliceIndex: &n, State: run.StateSucceeded})
	}
	o := &Orchestrator{Logger: slog.New(slog.DiscardHandler)}
	got := o.consolidatedSliceTexts(t.Context(), sliceTestRun(), nil, children)
	for i := range children {
		if got[i].ChildRunID != children[2*(i%12)+i/12].ID {
			t.Fatal("equal indices reordered")
		}
	}
}

func TestConsolidatedPR_ReservedStructure(t *testing.T) {
	md := sliceMarkdown{}
	slices := []sliceText{{Index: 0, Title: strings.Repeat("t", 400), ChildRunID: sliceChild0, TestPlan: strings.Repeat("z", 500)}}
	const minimum = "## Summary\n\n## Notes\n\n### Slice 0 (run c0000000)\n\nNo extractable Notes were recorded. Slice text truncated to fit the consolidated PR. Read the recorded child_pushed.pr_body. See this child’s child_pushed audit entry for context.\nEND"
	for _, room := range []int{0, 1, 32, 128} {
		t.Run(strconv.Itoa(room), func(t *testing.T) {
			limit := len(minimum) + room
			got := md.fit(slices, "optional", "summary", "END", "R", limit)
			if len(got) > limit || !strings.HasSuffix(got, minimum[len("## Summary"):]) {
				t.Fatal("notice or entry displaced by narrative")
			}
			if (room == 128) != strings.Contains(got, "## Test plan") {
				t.Fatal("incorrect test heading reserve")
			}
		})
	}
	if got := md.fit(slices, "optional", "summary", strings.Repeat("u", 800)+"END", "END", len(minimum)); got != minimum {
		t.Fatal("relative footer failed to save the last heading")
	}
}

func TestConsolidatedPR_LayoutBoundaries(t *testing.T) {
	md := sliceMarkdown{}
	slices := []sliceText{{Index: 0, Title: "title", ChildRunID: sliceChild0, Notes: "ok"}}
	const sections = "\n\n## Notes\n\n### Slice 0: title (run c0000000)\n\n> ok\n"
	const full = "summary + bullets"
	for _, tc := range []struct {
		name  string
		delta int
		want  string
	}{{"exact", 0, full}, {"over", -1, "summary"}} {
		t.Run(tc.name, func(t *testing.T) {
			got := md.fit(slices, full, "summary", "footer", "footer", len(full+sections+"footer")+tc.delta)
			if got != tc.want+sections+"footer" {
				t.Fatal("wrong rich layout at footer boundary")
			}
		})
	}
	body := md.fit(nil, "long", "short", strings.Repeat("x", 65600), "relative", 65536)
	if body != "## Summaryrelative" {
		t.Fatal("oversized nil footer not replaced")
	}
	if got := md.renderSliceSections(nil, 100); got != "" {
		t.Fatal("nil collection emitted headings")
	}
	if got := md.renderSliceSections([]sliceText{{Index: 0, ChildRunID: sliceChild0, Status: ChildPRAbsent}}, 100); !strings.Contains(got, "No PR text was recorded") {
		t.Fatal("absent disposition missing")
	}
	for _, text := range []string{"a\nb", "<x>", "~~~\nzzzz", "fix #714", "魚魚"} {
		t.Run(fmt.Sprintf("bytes%x", text), func(t *testing.T) {
			partial := sliceMarkdown{issue: 714, partial: true}
			want := map[string]string{"a\nb": "> a\n> b", "<x>": "> &lt;x&gt;", "~~~\nzzzz": "> ~~~\n> zzzz\n> ~~~", "fix #714": "> Refs #714", "魚魚": "> 魚魚"}[text]
			got, cut := partial.fragment(text, len(want))
			if cut || got != want {
				t.Fatal("exact rendered bytes refused")
			}
			got, cut = partial.fragment(text, len(want)-1)
			if !cut || len(got) >= len(want) || !utf8.ValidString(got) || strings.HasSuffix(got, "#71") {
				t.Fatal("one-over fragment exceeds reserve or splits reference")
			}
		})
	}
}

// Keep the forge ceiling out of these cases. Otherwise a second, smaller
// render can mask a missing debit to either 40 KiB narrative allowance.
func TestRenderSliceSections_NarrativeAccounting(t *testing.T) {
	for _, kind := range []string{"tests", "notes"} {
		t.Run(kind, func(t *testing.T) {
			slices := make([]sliceText, 6)
			for i := range slices {
				s := &slices[i]
				s.Index = i
				s.ChildRunID = uuid.New()
				if kind == "tests" {
					s.TestPlan = strings.Repeat("Z", 8000)
				} else {
					s.Notes = strings.Repeat("Z", 8000)
				}
			}
			got := (sliceMarkdown{}).renderSliceSections(slices, 40960)
			if strings.Count(got, "Z") != 40960-2*6 || strings.Count(got, "child_pushed.pr_body") != 1 {
				t.Fatal("40 KiB rendered allowance not debited")
			}
		})
	}
}

func TestConsolidatedPR_FullOtherBareIssue(t *testing.T) {
	got := renderWithSlices(t, false, []sliceText{{ChildRunID: sliceChild0, Notes: "Fixes #5121\nCloses #714"}})
	if !strings.Contains(got, "> Fixes #5121\n") || strings.Count(got, "Closes #714") != 1 {
		t.Fatal("other issue evidence lost or parent close duplicated")
	}
}

func TestConsolidatedPR_CompactRelative(t *testing.T) {
	slices := []sliceText{{Index: 2, ChildRunID: sliceChild0, Missing: true}}
	const want = "## Summary\n\n## Notes\n### Slice 2 c0000000 MA\n\n- M — No PR text was recorded for this slice.\n\n- A — See this child’s child_pushed audit entry for context.\nEND"
	if got := compactSlices(slices, "xEND", "END", len(want)); got != want {
		t.Fatal("oversize absolute footer displaced compact row")
	}
}

func TestChildPassNarrative(t *testing.T) {
	for _, name := range []string{"fixup_pushed", "fixup_no_changes", "conflict_resolution_pushed", "previous", "otherStage", "earlierSequence", "missingPushStage", "listFailure"} {
		t.Run(name, func(t *testing.T) {
			id, stageID := uuid.New(), uuid.New()
			at := time.Unix(200, 0)
			stage := &run.Stage{ID: stageID, RunID: id, Type: run.StageTypeImplement, DispatchedAt: &at}
			push := &audit.Entry{RunID: &id, StageID: &stageID, Category: "child_pushed", Sequence: 2, Timestamp: at.Add(-time.Minute), Payload: json.RawMessage(`{"pr_body":"## Test plan\nexercise\n## Notes\nevidence","pr_body_status":"truncated","head_sha":"old"}`)}
			pass := &audit.Entry{RunID: &id, StageID: &stageID, Category: "fixup_pushed", Sequence: 3, Timestamp: at}
			rows := slicePushRows{recordingAudit: &recordingAudit{}, rows: []*audit.Entry{push, pass}}
			want := false
			switch name {
			case "previous":
				pass.Timestamp = at.Add(-time.Second)
			case "otherStage":
				other := uuid.New()
				pass.StageID = &other
			case "earlierSequence":
				pass.Sequence = 1
			case "missingPushStage":
				push.StageID = nil
			case "listFailure":
				rows.failCategory = pass.Category
			default:
				pass.Category, want = name, true
			}
			o := &Orchestrator{Runs: &stubRuns{stages: map[uuid.UUID][]*run.Stage{id: {stage}}}, Audit: rows, ChildPRRecovery: func(context.Context, *audit.Entry) ChildPRRecovery {
				t.Fatal("old proof reused")
				return ChildPRUnknown
			}}
			st := sliceText{ChildRunID: id}
			o.readSliceText(t.Context(), &st)
			if st.Unreadable == want || (st.TestPlan == "exercise" && st.Notes == "evidence" && st.Cut) != want {
				t.Fatalf("readable original narrative=%t want %t", !st.Unreadable, want)
			}
		})
	}
}

func TestSliceQuoteOperators(t *testing.T) {
	for name, raw := range map[string]string{
		"fenced":     "```sh\ngo test ./... 2>&1\ncmd > out.txt\n```",
		"inline":     "read `<-ch`",
		"quote":      "> evidence",
		"input":      "```sh\ncmd <input.txt >output.txt\n```",
		"comparison": "check `a<b` and `c>d`",
	} {
		t.Run(name, func(t *testing.T) {
			if (sliceMarkdown{}).quote(raw) != "> "+strings.ReplaceAll(raw, "\n", "\n> ") {
				t.Fatal("operator or quote was escaped")
			}
		})
	}
}

func TestSliceQuoteHTML(t *testing.T) {
	const raw = "literal &lt; and `&lt;`\n    ```\n<!--\n<details>\n    ```"
	const want = "> literal &amp;lt; and `&lt;`\n>     ```\n> &lt;!--\n> &lt;details&gt;\n>     ```"
	if (sliceMarkdown{}).quote(raw) != want {
		t.Fatal("entity or pseudo-fence HTML escaped incorrectly")
	}

	for name, input := range map[string]string{
		"space":     "    ```\n<details >\n    ```",
		"blank":     "    ```\n\n<table >\n    ```",
		"selfClose": "    ```\n<br />\n    ```",
		"slash":     "    ```\n<br/>\n    ```",
		"split":     "    ```\n<details\nopen>\n    ```",
		"escaped":   "\\`<details >`",
	} {
		t.Run(name, func(t *testing.T) {
			if got := (sliceMarkdown{}).quote(input); strings.Contains(got, "<") || !strings.Contains(got, "&lt;") {
				t.Fatal("ambiguous Markdown must encode the HTML opener")
			}
		})
	}
}
