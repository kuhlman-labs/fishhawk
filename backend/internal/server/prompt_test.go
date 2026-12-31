package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"encoding/hex"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/fixupobligation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	forgegitlab "github.com/kuhlman-labs/fishhawk/backend/internal/forge/gitlab"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// promptRunRepo is a run.Repository fake that supports GetStage +
// GetRun. Other methods panic to make accidental calls loud.
type promptRunRepo struct {
	stage    *run.Stage
	stageErr error
	runRow   *run.Run
	runErr   error
	// listRunsErr, when set, makes ListRuns return an error. The
	// decomposition-aware lineage ledger (#1038) enumerates child runs
	// via ListRuns and must treat a lookup error as an incomplete
	// ledger; this lets a test exercise that path.
	listRunsErr          error
	getStages            map[uuid.UUID]*run.Stage
	getRuns              map[uuid.UUID]*run.Run
	setPRURLCalls        []promptSetPRURLCall
	transitionStageCalls []promptTransitionStageCall
	// stagesByRunID backs ListStagesForRun. When non-nil, the map is
	// consulted; when nil the method returns an error so accidental
	// calls in tests that don't seed it stay loud.
	stagesByRunID map[uuid.UUID][]*run.Stage
	// addRunCostDeltas records every AddRunCost delta so the plan-review
	// cost-rollup seam test (#681) can assert the rollup was actually
	// driven with a non-zero delta rather than silently skipped.
	addRunCostDeltas []float64
	// onTransitionStage, when set, is invoked at the start of every
	// TransitionStage call (before the state mutation is recorded). The #1351
	// audit-visible-before-dispatch ordering test uses it to snapshot whether
	// the approval_submitted add_scope_files audit is already durable at the
	// instant the plan stage flips to succeeded — the dispatch-gating
	// transition.
	onTransitionStage func(id uuid.UUID, to run.StageState)
	// transitionStageErr, when set, makes TransitionStage return it (after
	// recording the call). The prompt-fetch liveness flip (#1924) is
	// best-effort: this drives the fail-open path where the transition
	// errors yet the full prompt is still served.
	transitionStageErr error
	// stateMu guards the stage state TransitionStage mutates and GetStage
	// reads (a getStages entry's State, r.stage, transitionStageCalls) when
	// handler goroutines run concurrently (#6225). It covers only
	// TransitionStage and GetStage: run pointers and the stage pointers
	// ListStagesForRun and CreateStage hand out stay shared and unguarded.
	stateMu sync.Mutex
}

type promptTransitionStageCall struct {
	StageID    uuid.UUID
	To         run.StageState
	Completion *run.StageCompletion
}

type promptSetPRURLCall struct {
	RunID uuid.UUID
	URL   string
}

func newPromptRunRepo() *promptRunRepo {
	return &promptRunRepo{
		getStages: map[uuid.UUID]*run.Stage{},
		getRuns:   map[uuid.UUID]*run.Run{},
	}
}

func (r *promptRunRepo) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	if r.stageErr != nil {
		return nil, r.stageErr
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if s, ok := r.getStages[id]; ok {
		return promptStageCopy(s), nil
	}
	if r.stage != nil && r.stage.ID == id {
		return promptStageCopy(r.stage), nil
	}
	return nil, run.ErrNotFound
}

// promptStageCopy returns a shallow copy of st, or nil for nil (#6225). State is a value field, so the copy isolates it from a concurrent TransitionStage.
func promptStageCopy(st *run.Stage) *run.Stage {
	if st == nil {
		return nil
	}
	cp := *st
	return &cp
}

func (r *promptRunRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if r.runErr != nil {
		return nil, r.runErr
	}
	if rn, ok := r.getRuns[id]; ok {
		return rn, nil
	}
	if r.runRow != nil && r.runRow.ID == id {
		return r.runRow, nil
	}
	return nil, run.ErrNotFound
}

// AddRunCost satisfies the trace handler's runCostRecorder optional
// capability (#681) so the plan-review cost-rollup seam test can assert the
// per-run total accumulates via a real AddRunCost call (not a vacuous skip).
func (r *promptRunRepo) AddRunCost(_ context.Context, id uuid.UUID, deltaUSD float64, resolvedModel string) (*run.Run, error) {
	r.addRunCostDeltas = append(r.addRunCostDeltas, deltaUSD)
	rn, ok := r.getRuns[id]
	if !ok {
		if r.runRow != nil && r.runRow.ID == id {
			rn = r.runRow
		} else {
			return nil, run.ErrNotFound
		}
	}
	rn.CostUSDTotal += deltaUSD
	if resolvedModel != "" {
		rn.ResolvedModel = resolvedModel
	}
	return rn, nil
}

// CreateRun mints a run row into getRuns, threading the decomposition-linkage
// fields (DecomposedFrom / ParentRunID / SliceIndex) and IssueContext so the
// campaign-mint → prompt cross-boundary test (#1721) can drive
// StartRunForCampaignIssue against this same fake the prompt handler reads.
func (r *promptRunRepo) CreateRun(_ context.Context, p run.CreateRunParams) (*run.Run, error) {
	runnerKind := p.RunnerKind
	if runnerKind == "" {
		runnerKind = run.RunnerKindGitHubActions
	}
	rn := &run.Run{
		ID:             uuid.New(),
		Repo:           p.Repo,
		WorkflowID:     p.WorkflowID,
		WorkflowSHA:    p.WorkflowSHA,
		TriggerSource:  p.TriggerSource,
		TriggerRef:     p.TriggerRef,
		InstallationID: p.InstallationID,
		IssueContext:   p.IssueContext,
		DecomposedFrom: p.DecomposedFrom,
		ParentRunID:    p.ParentRunID,
		SliceIndex:     p.SliceIndex,
		WorkflowSpec:   p.WorkflowSpec,
		RunnerKind:     runnerKind,
		State:          run.StatePending,
	}
	r.getRuns[rn.ID] = rn
	return rn, nil
}

// CreateStage appends a stage row into stagesByRunID + getStages so a run
// minted through CreateRun is later resolvable by the prompt handler.
func (r *promptRunRepo) CreateStage(_ context.Context, p run.CreateStageParams) (*run.Stage, error) {
	st := &run.Stage{
		ID:           uuid.New(),
		RunID:        p.RunID,
		Sequence:     p.Sequence,
		Type:         p.Type,
		ExecutorKind: p.ExecutorKind,
		ExecutorRef:  p.ExecutorRef,
		State:        run.StageStatePending,
	}
	if r.stagesByRunID == nil {
		r.stagesByRunID = map[uuid.UUID][]*run.Stage{}
	}
	r.stagesByRunID[p.RunID] = append(r.stagesByRunID[p.RunID], st)
	r.getStages[st.ID] = st
	return st, nil
}
func (r *promptRunRepo) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}

// ListRuns honors the DecomposedFrom filter (scanning getRuns) so lineage
// tests can register decomposition children (#1038). It mirrors the repo
// contract that Limit must be > 0 by returning nothing on a zero limit.
// Filters the fake doesn't model return empty, preserving existing call
// sites.
func (r *promptRunRepo) ListRuns(_ context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	if r.listRunsErr != nil {
		return nil, r.listRunsErr
	}
	var out []*run.Run
	if f.DecomposedFrom != nil && f.Limit > 0 {
		for _, rn := range r.getRuns {
			if rn.DecomposedFrom != nil && *rn.DecomposedFrom == *f.DecomposedFrom {
				out = append(out, rn)
				if len(out) >= f.Limit {
					break
				}
			}
		}
	}
	return out, nil
}
func (r *promptRunRepo) TransitionRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *promptRunRepo) RetryRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *promptRunRepo) SetRunPullRequestURL(_ context.Context, id uuid.UUID, url string) (*run.Run, error) {
	r.setPRURLCalls = append(r.setPRURLCalls, promptSetPRURLCall{RunID: id, URL: url})
	if rn, ok := r.getRuns[id]; ok {
		u := url
		rn.PullRequestURL = &u
		return rn, nil
	}
	if r.runRow != nil && r.runRow.ID == id {
		u := url
		r.runRow.PullRequestURL = &u
		return r.runRow, nil
	}
	// Run not seeded — return a synthetic row so the handler's
	// best-effort log path still works.
	return &run.Run{ID: id}, nil
}
func (r *promptRunRepo) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if r.stagesByRunID == nil {
		return nil, errors.New("not used")
	}
	return r.stagesByRunID[runID], nil
}
func (r *promptRunRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *promptRunRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *promptRunRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *promptRunRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (r *promptRunRepo) RetryStage(context.Context, uuid.UUID, run.StageState) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *promptRunRepo) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.onTransitionStage != nil {
		r.onTransitionStage(id, to)
	}
	r.transitionStageCalls = append(r.transitionStageCalls, promptTransitionStageCall{
		StageID:    id,
		To:         to,
		Completion: c,
	})
	if r.transitionStageErr != nil {
		return nil, r.transitionStageErr
	}
	if st, ok := r.getStages[id]; ok {
		st.State = to
		return st, nil
	}
	return &run.Stage{ID: id, State: to}, nil
}

// TestPromptRunRepo_GetStageReturnsCopyRaceFree pins the #6225 fix: GetStage
// hands out a copy so a handler reading stage.State cannot race a concurrent
// TransitionStage writer on the stored pointer.
func TestPromptRunRepo_GetStageReturnsCopyRaceFree(t *testing.T) {
	ctx := context.Background()

	t.Run("copy semantics: returned pointer is not the stored one", func(t *testing.T) {
		r := newPromptRunRepo()
		id := uuid.New()
		stored := &run.Stage{ID: id, State: run.StageStatePending}
		r.getStages[id] = stored
		got, err := r.GetStage(ctx, id)
		if err != nil {
			t.Fatalf("GetStage: %v", err)
		}
		if got == stored {
			t.Fatal("GetStage returned the stored pointer, want a copy")
		}
		got.State = run.StageStateRunning
		if stored.State != run.StageStatePending {
			t.Errorf("stored State = %q after mutating the returned copy, want %q", stored.State, run.StageStatePending)
		}
	})

	t.Run("r.stage fallback returns a copy", func(t *testing.T) {
		r := newPromptRunRepo()
		id := uuid.New()
		r.stage = &run.Stage{ID: id, State: run.StageStatePending}
		got, err := r.GetStage(ctx, id)
		if err != nil {
			t.Fatalf("GetStage: %v", err)
		}
		if got == r.stage {
			t.Fatal("GetStage returned r.stage itself, want a copy")
		}
		if got.ID != r.stage.ID || got.State != r.stage.State {
			t.Errorf("copy = {%v %q}, want {%v %q}", got.ID, got.State, r.stage.ID, r.stage.State)
		}
		got.State = run.StageStateRunning
		if r.stage.State != run.StageStatePending {
			t.Errorf("r.stage.State = %q after mutating the returned copy, want %q", r.stage.State, run.StageStatePending)
		}
	})

	t.Run("present key with a nil value returns (nil, nil)", func(t *testing.T) {
		r := newPromptRunRepo()
		id := uuid.New()
		r.getStages[id] = nil
		got, err := r.GetStage(ctx, id)
		if got != nil || err != nil {
			t.Errorf("GetStage = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("concurrent TransitionStage and GetStage are race-free", func(t *testing.T) {
		const workers, iters = 4, 500
		r := newPromptRunRepo()
		id := uuid.New()
		r.getStages[id] = &run.Stage{ID: id, State: run.StageStatePending}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < iters; i++ {
					to := run.StageStateRunning
					if i%2 == 1 {
						to = run.StageStateSucceeded
					}
					if _, err := r.TransitionStage(ctx, id, to, nil); err != nil {
						t.Errorf("TransitionStage: %v", err)
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < iters; i++ {
					got, err := r.GetStage(ctx, id)
					if err != nil {
						t.Errorf("GetStage: %v", err)
						return
					}
					_ = got.State
				}
			}()
		}
		close(start)
		wg.Wait()
		if n := len(r.transitionStageCalls); n != workers*iters {
			t.Errorf("transitionStageCalls = %d, want %d", n, workers*iters)
		}
		if s := r.getStages[id].State; s != run.StageStateRunning && s != run.StageStateSucceeded {
			t.Errorf("stored State = %q, want running or succeeded", s)
		}
	})
}

// stubIssueGetter records calls and returns canned issues.
type stubIssueGetter struct {
	called  bool
	issue   *githubclient.Issue
	getErr  error
	gotInst int64
	gotRepo githubclient.RepoRef
	gotNum  int

	// Comment-fetch seam (#621): canned thread + optional error, plus
	// a recorded-call flag and args so branch-2 tests can assert the
	// fetch happened with the right installation/repo/number.
	comments        []githubclient.FetchedIssueComment
	commentsErr     error
	commentsCalled  bool
	commentsGotInst int64
	commentsGotRepo githubclient.RepoRef
	commentsGotNum  int
}

func (s *stubIssueGetter) GetIssue(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, number int) (*githubclient.Issue, error) {
	s.called = true
	s.gotInst, _ = scope.GitHubInstallationID()
	s.gotRepo = repo
	s.gotNum = number
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.issue, nil
}

func (s *stubIssueGetter) ListIssueComments(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, number int) ([]githubclient.FetchedIssueComment, error) {
	s.commentsCalled = true
	s.commentsGotInst, _ = scope.GitHubInstallationID()
	s.commentsGotRepo = repo
	s.commentsGotNum = number
	if s.commentsErr != nil {
		return nil, s.commentsErr
	}
	return s.comments, nil
}

func newPromptServer(t *testing.T) (*Server, *promptRunRepo, *signingFake, *stubIssueGetter) {
	t.Helper()
	rr := newPromptRunRepo()
	s, sf, gh := newPromptServerRepo(t, rr)
	return s, rr, sf, gh
}

// newPromptServerRepo builds the prompt-handler server around an arbitrary
// run.Repository so a test can inject a CAS-capable or otherwise-augmented
// fake (the #1924 dispatched→running liveness-flip modes). newPromptServer
// is the plain-fake convenience wrapper.
func newPromptServerRepo(t *testing.T, rr run.Repository) (*Server, *signingFake, *stubIssueGetter) {
	t.Helper()
	sf := newSigningFake()
	gh := &stubIssueGetter{}
	s := New(Config{
		Addr:        "127.0.0.1:0",
		RunRepo:     rr,
		SigningRepo: sf,
	})
	// Inject the stub by overriding the default issueGetter resolver
	// via a dedicated test-only field. promptIssueGetterOverride is
	// nil in production.
	s.promptIssueGetterOverride = gh
	return s, sf, gh
}

func promptRequest(t *testing.T, s *Server, runID, stageID uuid.UUID, priv ed25519.PrivateKey, sigOverride string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt", stageID), nil)
	if sigOverride != "" {
		req.Header.Set("X-Fishhawk-Signature", sigOverride)
	} else if priv != nil {
		sig := ed25519.Sign(priv, PromptCanonicalMessage(stageID))
		req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(sig))
	}
	_ = runID
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// promptRequestForAttempt is promptRequest from a runner that was started for the
// stage's current attempt.
func promptRequestForAttempt(t *testing.T, s *Server, stage *run.Stage, priv ed25519.PrivateKey) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/prompt", stage.ID), nil)
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(priv, PromptCanonicalMessage(stage.ID))))
	req.Header.Set(stageExecutionHeader, strconv.Itoa(stage.Attempt()))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// promptRequestWithCapabilities is promptRequest plus the runner capability
// header (#3621 / #4183) carrying caps verbatim.
func promptRequestWithCapabilities(t *testing.T, s *Server, stageID uuid.UUID, priv ed25519.PrivateKey, caps string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt", stageID), nil)
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(priv, PromptCanonicalMessage(stageID))))
	req.Header.Set(runnerCapabilitiesHeader, caps)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// capableRunnerCapabilities is the header value a runner predating ADR-140
// (#5047) D9 sends: the first four tokens in the runner's append-only order
// (#3621, #4183, E55.16 / #3916, E83.80 / #4190). The fifth token's tests use
// reviewObligationRunnerCapabilities, which TestResumeKindWireValues pins against
// the same literal the runner's upload.TestRunnerCapabilityWireValues pins
// RunnerCapabilitiesValue() against.
const capableRunnerCapabilities = capabilityPushResume + "," + capabilityMergeCandidateVerify + "," + capabilityChildPushResume + "," + capabilityReverifyResume

// reviewObligationRunnerCapabilities is the header value a current runner sends.
const reviewObligationRunnerCapabilities = capableRunnerCapabilities + "," + capabilityReviewObligationResume

// trainRunnerCapabilities is the header value a runner carrying the ADR-150 D3
// train candidate pass (#5647) sends: every token in the runner's append-only
// order, the sixth being capabilityMergeCandidateTrainVerify.
const trainRunnerCapabilities = reviewObligationRunnerCapabilities + "," + capabilityMergeCandidateTrainVerify

// stageEnvRunnerCapabilities is the header value a runner carrying ADR-115's
// per-stage acceptance environment (#4019) sends: every token in the runner's
// append-only order, the seventh being capabilityStageEnvironment.
const stageEnvRunnerCapabilities = trainRunnerCapabilities + "," + capabilityStageEnvironment

// promptRenderRequest exercises the unsigned /prompt-render preview endpoint,
// the sibling surface of promptRequest's signed /prompt dispatch endpoint.
func promptRenderRequest(t *testing.T, s *Server, stageID uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", stageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// TestAcceptancePromptPayload_CarriesEgressHosts_BothSpellings is the
// prompt-seam half of the E53.5 / #2228 end-to-end egress proof (operator
// condition 2a): the acceptance-stage prompt payload must literally carry the
// resolved hosts in `egress_target_hosts` under BOTH the `egress` and
// `permissions.network` spellings. It DRIVES the real /prompt handler
// (handleGetStagePrompt → resolveAcceptanceEgressTargetHosts → the wire) for
// each spelling, so the proof is self-contained: a handler that stopped
// populating EgressTargetHosts would fail this, not just the resolver — the
// module boundary is pinned on this side of the seam; the runner's egressproxy
// allow-list is pinned on the other (runner/internal/egressproxy/proxy_test.go).
func TestAcceptancePromptPayload_CarriesEgressHosts_BothSpellings(t *testing.T) {
	specs := map[string]string{
		"egress": `version: "2"
workflows:
  feature_change:
    stages:
      - id: acceptance
        type: acceptance
        executor: {agent: claude-code}
        egress:
          target_hosts: ["staging.example.com:8443"]
`,
		"permissions_network": `version: "2"
workflows:
  feature_change:
    stages:
      - id: acceptance
        type: acceptance
        executor: {agent: claude-code}
        permissions:
          network:
            target_hosts: ["staging.example.com:8443"]
`,
	}
	for name, specYAML := range specs {
		t.Run(name, func(t *testing.T) {
			s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
			runRow, err := s.cfg.RunRepo.GetRun(context.Background(), runID)
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			runRow.WorkflowSpec = []byte(specYAML)
			w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if want := []string{"staging.example.com:8443"}; !reflect.DeepEqual(resp.EgressTargetHosts, want) {
				t.Errorf("EgressTargetHosts = %v, want %v under the %s spelling", resp.EgressTargetHosts, want, name)
			}
			if !strings.Contains(w.Body.String(), `"egress_target_hosts":["staging.example.com:8443"]`) {
				t.Errorf("prompt payload does not carry the resolved hosts on the wire under the %s spelling:\n%s", name, w.Body.String())
			}
		})
	}
}

func TestGetStagePrompt_HappyPath_ImplementWithIssue(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "Body text", State: "open"}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StageID != stageID.String() {
		t.Errorf("StageID = %q", resp.StageID)
	}
	if resp.StageType != "implement" {
		t.Errorf("StageType = %q", resp.StageType)
	}
	if resp.Prompt == "" || len(resp.PromptHash) != 64 {
		t.Errorf("empty/short Prompt or PromptHash: %+v", resp)
	}
	// Implement-stage prompt links the issue (#244): title + URL
	// appear, but the body is dropped — the agent is told to fetch.
	for _, want := range []string{
		"Add foo",
		"Triggering issue: #42 · Add foo",
		"https://github.com/kuhlman-labs/example/issues/42",
		"Fetch the issue body via your GitHub tooling",
		"kuhlman-labs/example",
	} {
		if !contains(resp.Prompt, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
	if contains(resp.Prompt, "Body text") {
		t.Errorf("implement prompt should not include the issue body verbatim:\n%s", resp.Prompt)
	}

	if !gh.called || gh.gotNum != 42 || gh.gotInst != installation {
		t.Errorf("github stub not called as expected: %+v", gh)
	}
	if gh.gotRepo.Owner != "kuhlman-labs" || gh.gotRepo.Name != "example" {
		t.Errorf("repo parsed wrong: %+v", gh.gotRepo)
	}
}

// makeFixupEntryWithModel builds a stage_fixup_triggered audit entry carrying
// the routed concerns AND (when includeModel) the #1164 pinned fix-up model, so
// the prompt-fetch read-back (fixupResolvedModelFromAudit) is exercisable. With
// includeModel=false the fixup_model key is ABSENT — the pre-#1164 entry shape.
func makeFixupEntryWithModel(runID, stageID uuid.UUID, concerns []planreview.Concern, model, source string, includeModel bool) *audit.Entry {
	fields := map[string]any{
		"stage_id":     stageID.String(),
		"concerns":     concerns,
		"pass_ordinal": 1,
	}
	if includeModel {
		fields["fixup_model"] = model
		fields["fixup_model_source"] = source
	}
	payload, _ := json.Marshal(fields)
	rid := runID
	sid := stageID
	return &audit.Entry{ID: uuid.New(), Category: CategoryStageFixupTriggered, RunID: &rid, StageID: &sid, Payload: payload}
}

// TestGetStagePrompt_Implement_FixupModelPin covers binding conditions 1 & 2
// (#1164): a fix-up dispatch honors the model PINNED on the newest
// stage_fixup_triggered entry at BOTH /prompt and /prompt-render —
//   - a present non-empty pin wins over the run's live spec resolution;
//   - a PRESENT-BUT-EMPTY pin yields an EMPTY implement_model (ok=true), DISTINCT
//     from the no-pin fall-through (which would surface the live spec model);
//   - a no-pin (pre-#1164) fix-up and a non-fix-up dispatch are byte-identical to
//     the live resolveImplementModelForRun result.
func TestGetStagePrompt_Implement_FixupModelPin(t *testing.T) {
	const liveModel = "claude-sonnet-4-6" // the run's live spec executor.model (Y)
	specYAML := []byte("workflows:\n" +
		"  feature_change:\n" +
		"    stages:\n" +
		"      - id: implement\n" +
		"        type: implement\n" +
		"        executor:\n" +
		"          agent: claudecode\n" +
		"          model: " + liveModel + "\n")
	concerns := []planreview.Concern{{Severity: planreview.SeverityLow, Category: "style", Note: "nit"}}

	// run both endpoints, returning the implement_model each carried.
	run2 := func(t *testing.T, entriesFor func(runID, stageID uuid.UUID) []*audit.Entry) (string, string) {
		t.Helper()
		s, rr, sf, _ := newPromptServer(t)
		runID := uuid.New()
		stageID := uuid.New()
		priv, _ := sf.issue(t, runID)
		rr.runRow = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI, WorkflowSpec: specYAML}
		rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
		s.cfg.AuditRepo = &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: entriesFor(runID, stageID)}}

		w := promptRequest(t, s, runID, stageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("/prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var signed promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &signed); err != nil {
			t.Fatalf("decode /prompt: %v", err)
		}
		rreq := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
		rw := httptest.NewRecorder()
		s.Handler().ServeHTTP(rw, rreq)
		if rw.Code != http.StatusOK {
			t.Fatalf("/prompt-render status = %d, want 200:\n%s", rw.Code, rw.Body.String())
		}
		var rendered promptResponse
		if err := json.Unmarshal(rw.Body.Bytes(), &rendered); err != nil {
			t.Fatalf("decode /prompt-render: %v", err)
		}
		return signed.ImplementModel, rendered.ImplementModel
	}

	t.Run("non-empty pin wins over live spec model", func(t *testing.T) {
		signed, rendered := run2(t, func(runID, stageID uuid.UUID) []*audit.Entry {
			return []*audit.Entry{makeFixupEntryWithModel(runID, stageID, concerns, "claude-haiku-4-5-20251001", "operator", true)}
		})
		if signed != "claude-haiku-4-5-20251001" || rendered != "claude-haiku-4-5-20251001" {
			t.Fatalf("implement_model = (/prompt %q, /prompt-render %q), want the pinned claude-haiku-4-5-20251001 on both", signed, rendered)
		}
	})
	t.Run("present-but-empty pin yields empty (distinct from fall-through)", func(t *testing.T) {
		signed, rendered := run2(t, func(runID, stageID uuid.UUID) []*audit.Entry {
			return []*audit.Entry{makeFixupEntryWithModel(runID, stageID, concerns, "", "", true)}
		})
		if signed != "" || rendered != "" {
			t.Fatalf("implement_model = (/prompt %q, /prompt-render %q), want EMPTY on both (present-but-empty pin honored, not the live %q)", signed, rendered, liveModel)
		}
	})
	t.Run("no-pin fix-up falls through to live resolution", func(t *testing.T) {
		signed, rendered := run2(t, func(runID, stageID uuid.UUID) []*audit.Entry {
			return []*audit.Entry{makeFixupEntryWithModel(runID, stageID, concerns, "", "", false)}
		})
		if signed != liveModel || rendered != liveModel {
			t.Fatalf("implement_model = (/prompt %q, /prompt-render %q), want the live %q on both (no-pin fall-through)", signed, rendered, liveModel)
		}
	})
	t.Run("non-fix-up dispatch uses live resolution", func(t *testing.T) {
		signed, rendered := run2(t, func(runID, stageID uuid.UUID) []*audit.Entry {
			return nil // no stage_fixup_triggered entry → not a fix-up
		})
		if signed != liveModel || rendered != liveModel {
			t.Fatalf("implement_model = (/prompt %q, /prompt-render %q), want the live %q on both (non-fix-up)", signed, rendered, liveModel)
		}
	})
}

// TestGetStagePrompt_Implement_CarriesResolvedModel asserts the implement-model
// producer side (#1013): a resolved model (here from the spec executor.model
// rung) is carried on the prompt response under the byte-identical
// `implement_model` json tag the runner decoder reads.
func TestGetStagePrompt_Implement_CarriesResolvedModel(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
		WorkflowSpec: []byte("workflows:\n" +
			"  feature_change:\n" +
			"    stages:\n" +
			"      - id: implement\n" +
			"        type: implement\n" +
			"        executor:\n" +
			"          agent: claudecode\n" +
			"          model: claude-opus-4-8\n"),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "b", State: "open"}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ImplementModel != "claude-opus-4-8" {
		t.Fatalf("ImplementModel = %q, want claude-opus-4-8", resp.ImplementModel)
	}
	// Pin the wire tag byte-identical to the runner decoder.
	if !contains(w.Body.String(), `"implement_model":"claude-opus-4-8"`) {
		t.Fatalf("response missing the implement_model json tag:\n%s", w.Body.String())
	}
}

// TestGetStagePrompt_Implement_EmptyModelOmitted asserts the byte-identical
// today's-spawn path (#1013): with no spec executor.model, no plan
// recommendation, no deployment default and no operator override, the resolved
// model is empty and the implement_model key is OMITTED from the response.
func TestGetStagePrompt_Implement_EmptyModelOmitted(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
		// No WorkflowSpec executor.model, no plan artifact, no default.
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "b", State: "open"}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ImplementModel != "" {
		t.Fatalf("ImplementModel = %q, want empty", resp.ImplementModel)
	}
	if contains(w.Body.String(), "implement_model") {
		t.Fatalf("implement_model key must be omitted when empty (byte-identical spawn):\n%s", w.Body.String())
	}
}

// TestGetStagePrompt_Plan_CarriesResolvedModel asserts the plan-model producer
// side (#1416): a spec-pinned plan executor.model (Scenario B) is carried on the
// plan-stage prompt response under the byte-identical `plan_model` json tag the
// runner decoder reads, and lands on both the signed /prompt and the SPA
// /prompt-render endpoints.
func TestGetStagePrompt_Plan_CarriesResolvedModel(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   "manual",
		WorkflowSpec: []byte("workflows:\n" +
			"  feature_change:\n" +
			"    stages:\n" +
			"      - id: plan\n" +
			"        type: plan\n" +
			"        executor:\n" +
			"          agent: claudecode\n" +
			"          model: claude-opus-4-8\n"),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PlanModel != "claude-opus-4-8" {
		t.Fatalf("PlanModel = %q, want claude-opus-4-8", resp.PlanModel)
	}
	// Pin the wire tag byte-identical to the runner decoder.
	if !contains(w.Body.String(), `"plan_model":"claude-opus-4-8"`) {
		t.Fatalf("response missing the plan_model json tag:\n%s", w.Body.String())
	}
	// The implement_model json field must NOT appear on a plan-stage response
	// (the prompt TEXT may mention implement_model in prose, so match the field).
	if contains(w.Body.String(), `"implement_model":`) {
		t.Fatalf("plan-stage response must not carry the implement_model field:\n%s", w.Body.String())
	}

	// The SPA-readable render path carries the same resolution.
	rreq := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	rw := httptest.NewRecorder()
	s.Handler().ServeHTTP(rw, rreq)
	if rw.Code != http.StatusOK {
		t.Fatalf("render status = %d, want 200:\n%s", rw.Code, rw.Body.String())
	}
	var rendered promptResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &rendered); err != nil {
		t.Fatalf("decode render: %v", err)
	}
	if rendered.PlanModel != "claude-opus-4-8" {
		t.Fatalf("render PlanModel = %q, want claude-opus-4-8", rendered.PlanModel)
	}
}

// TestPromptResponse_DevMode_ForgeWritesDeny pins the E72.13 / #3500 emitter
// half of the forge_writes wire seam: a dev-mode daemon (a dev-only surface
// mounted) stamps forge_writes:"deny" on BOTH the signed /prompt dispatch
// response and the /prompt-render preview, under the byte-identical json tag
// the runner's upload.FetchedPrompt decoder reads. Counterfactual (step 10):
// deleting the forgeWritesPolicy() assignment at either build site reds the
// matching sub-case.
func TestPromptResponse_DevMode_ForgeWritesDeny(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	s.cfg.DevFixtures = &fakeDevApplier{}
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   "manual",
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	for name, w := range map[string]*httptest.ResponseRecorder{
		"prompt":        promptRequest(t, s, runID, stageID, priv, ""),
		"prompt_render": promptRenderRequest(t, s, stageID),
	} {
		t.Run(name, func(t *testing.T) {
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.ForgeWrites != "deny" {
				t.Errorf("ForgeWrites = %q, want deny", resp.ForgeWrites)
			}
			if !contains(w.Body.String(), `"forge_writes":"deny"`) {
				t.Errorf("response missing the forge_writes json tag:\n%s", w.Body.String())
			}
		})
	}
}

// TestPromptResponse_Production_OmitsForgeWrites: with no dev surface the
// forge_writes key is ABSENT on both endpoints — every production prompt
// response stays byte-identical.
func TestPromptResponse_Production_OmitsForgeWrites(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   "manual",
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	for name, w := range map[string]*httptest.ResponseRecorder{
		"prompt":        promptRequest(t, s, runID, stageID, priv, ""),
		"prompt_render": promptRenderRequest(t, s, stageID),
	} {
		t.Run(name, func(t *testing.T) {
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if contains(w.Body.String(), `"forge_writes"`) {
				t.Errorf("forge_writes must be omitted on a production daemon:\n%s", w.Body.String())
			}
		})
	}
}

// TestGetStagePrompt_Plan_EmptyModelOmitted asserts the byte-identical
// today's-spawn path (#1416): with no plan executor.model and no default, the
// resolved plan model is empty and the plan_model key is OMITTED from the
// response.
func TestGetStagePrompt_Plan_EmptyModelOmitted(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   "manual",
		// No WorkflowSpec plan executor.model, no default.
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PlanModel != "" {
		t.Fatalf("PlanModel = %q, want empty", resp.PlanModel)
	}
	if contains(w.Body.String(), "plan_model") {
		t.Fatalf("plan_model key must be omitted when empty (byte-identical spawn):\n%s", w.Body.String())
	}
}

func TestGetStagePrompt_Implement_CarriesScopeJustificationPath(t *testing.T) {
	// #1153: the implement handler populates trigger.ImplementRunID /
	// ImplementStageID, so the rendered prompt carries the run/stage-keyed scope
	// self-exempt sidecar path. Asserting the path proves the ids were threaded.
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "Body text", State: "open"}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	wantPath := "/tmp/fishhawk-scope-justifications-" + runID.String() + "-" + stageID.String() + ".json"
	if !contains(resp.Prompt, wantPath) {
		t.Errorf("implement prompt missing the keyed scope-justification path %q\n---\n%s", wantPath, resp.Prompt)
	}
	if !contains(resp.Prompt, "### Deliberately-unchanged declared scope files") {
		t.Errorf("implement prompt missing the scope self-exempt section:\n%s", resp.Prompt)
	}
}

func TestGetStagePrompt_PlanStage_DoesNotFetchIssue_WhenNotIssueTriggered(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "x/y",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   "manual",
		// TriggerRef nil → no issue fetch
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if gh.called {
		t.Errorf("GetIssue called for non-issue trigger")
	}
}

func TestGetStagePrompt_GitHubFetchFails_StillReturns200(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "x/y",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	gh.getErr = errors.New("github down")

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (best-effort issue fetch):\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	// Number is preserved (parsed from TriggerRef) even when GitHub
	// fetch fails — the agent still knows which issue to look at,
	// it just doesn't have the body inline.
	if !contains(resp.Prompt, "Triggering issue: #42") {
		t.Errorf("prompt missing issue header:\n%s", resp.Prompt)
	}
	if contains(resp.Prompt, "Title:") {
		t.Errorf("Title: header should be omitted when fetch failed:\n%s", resp.Prompt)
	}
}

// TestGetStagePrompt_PrefersCachedIssueContext is the #415
// headline check, now the NO-CREDENTIAL fallback pin: when the run row
// carries a cached IssueContext (operator-side `gh issue view` shipped
// the payload inline at run-create) and no installation_id, the plan
// prompt reads from the cache and never calls GitHub. Local-runner runs
// that have no installation_id depend on this path. A credentialed
// plan stage re-reads the live issue instead (#5219, see
// TestGetStagePrompt_PlanStage_LiveFetchOverridesCachedIssueContext and
// issue_context_refresh_test.go).
func TestGetStagePrompt_PrefersCachedIssueContext(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		// No InstallationID — the local-runner shape. The cache
		// MUST work without one.
		IssueContext: &run.IssueContext{
			Number: 42,
			Title:  "Cached title",
			Body:   "Cached body — operator's gh fetched this.",
			URL:    "https://github.com/kuhlman-labs/example/issues/42",
		},
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if gh.called {
		t.Errorf("GetIssue should NOT be called when IssueContext is cached on the run row")
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	// Plan stage renders the issue body verbatim (unlike implement
	// which links only). Cached body should appear.
	if !contains(resp.Prompt, "Cached body — operator's gh fetched this.") {
		t.Errorf("prompt missing cached body:\n%s", resp.Prompt)
	}
	if !contains(resp.Prompt, "Cached title") {
		t.Errorf("prompt missing cached title:\n%s", resp.Prompt)
	}
}

// TestGetStagePrompt_PlanStage_LiveFetchOverridesCachedIssueContext
// records the #415 pin REVERSAL for plan stages (#5219): it used to
// assert that a cached IssueContext beat the GitHub fetch even when
// InstallationID was set. A credentialed PLAN stage now re-reads the
// live issue so a late steer reaches the planner; the cached snapshot is
// only the fallback. The non-plan cache-wins contract is pinned by
// TestRefreshPlanIssueContext_NonPlanStageSkipsForgeFetch.
func TestGetStagePrompt_PlanStage_LiveFetchOverridesCachedIssueContext(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		TriggerSource:   run.TriggerGitHubIssue,
		RequiresCharter: chFalse(),
		TriggerRef:      &triggerRef,
		InstallationID:  &installation,
		IssueContext: &run.IssueContext{
			Number: 42,
			Title:  "Cached",
			Body:   "Cached body",
		},
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
	gh.issue = &githubclient.Issue{Number: 42, Title: "FROM GITHUB", Body: "FROM GITHUB"}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if !gh.called {
		t.Errorf("GetIssue should be called on a credentialed plan stage (#5219)")
	}
	if gh.gotInst != 99 {
		t.Errorf("GetIssue installation = %d, want 99", gh.gotInst)
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !contains(resp.Prompt, "FROM GITHUB") {
		t.Errorf("live fetch should win on a plan stage; prompt missing GitHub fetch:\n%s", resp.Prompt)
	}
	if contains(resp.Prompt, "Cached body") {
		t.Errorf("live fetch should win on a plan stage; prompt unexpectedly contained the cached body:\n%s", resp.Prompt)
	}
}

// TestGetStagePrompt_CachedIssueComments_MappedIntoTrigger is the
// #618 check: a cached IssueContext carrying comments renders the
// '### Issue comments' section in the plan-stage prompt with the
// commenter's login.
func TestGetStagePrompt_CachedIssueComments_MappedIntoTrigger(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		IssueContext: &run.IssueContext{
			Number: 42,
			Title:  "Cached title",
			Body:   "Cached body.",
			URL:    "https://github.com/kuhlman-labs/example/issues/42",
			Comments: []run.IssueComment{
				{Author: "alice", Body: "Comment-borne refinement.", CreatedAt: "2026-05-01T10:00:00Z"},
			},
		},
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if gh.called {
		t.Errorf("GetIssue should NOT be called when IssueContext is cached")
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !contains(resp.Prompt, "### Issue comments") {
		t.Errorf("prompt missing comments section:\n%s", resp.Prompt)
	}
	if !contains(resp.Prompt, "Comment-borne refinement.") {
		t.Errorf("prompt missing comment body:\n%s", resp.Prompt)
	}
	if !contains(resp.Prompt, "@alice") {
		t.Errorf("prompt missing comment author:\n%s", resp.Prompt)
	}
}

// TestFillIssueContext_OverCapCommentWarn pins the #2946 server-side WARN: on
// BOTH the cached-context branch (branch 1, also the campaign-hydration landing
// spot) and the webhook-fetch branch (branch 2), fillIssueContext emits exactly
// ONE greppable WARN when any resolved comment exceeds the per-comment cap, and
// NONE when every comment is under cap. Bodies are seeded by construction so the
// over/under-cap state is definitional. The WARN is read out of a capturing slog
// handler (filtered to the specific message so the request-logging middleware's
// own lines don't pollute the count).
func TestFillIssueContext_OverCapCommentWarn(t *testing.T) {
	const warnMsg = "issue comment over per-comment cap"
	over := strings.Repeat("z", prompt.MaxIssueCommentBytes+50)
	atCap := strings.Repeat("z", prompt.MaxIssueCommentBytes) // == cap, NOT over

	countWarns := func(buf *bytes.Buffer) int {
		return strings.Count(buf.String(), warnMsg)
	}
	newCapturing := func(t *testing.T) (*Server, *promptRunRepo, *signingFake, *stubIssueGetter, *bytes.Buffer) {
		s, rr, sf, gh := newPromptServer(t)
		var buf bytes.Buffer
		s.cfg.Logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		return s, rr, sf, gh, &buf
	}

	t.Run("branch1_cached_two_over_cap_one_warn", func(t *testing.T) {
		s, rr, sf, gh, buf := newCapturing(t)
		runID, stageID := uuid.New(), uuid.New()
		priv, _ := sf.issue(t, runID)
		triggerRef := "issue:42"
		rr.runRow = &run.Run{
			ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change",
			RequiresCharter: chFalse(),
			TriggerSource:   run.TriggerGitHubIssue, TriggerRef: &triggerRef,
			IssueContext: &run.IssueContext{
				Number: 42, Title: "T", Body: "B", URL: "https://github.com/kuhlman-labs/example/issues/42",
				Comments: []run.IssueComment{
					{Author: "alice", Body: over, CreatedAt: "2026-05-01T00:00:00Z"},
					{Author: "bob", Body: over, CreatedAt: "2026-05-02T00:00:00Z"},
				},
			},
		}
		rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
		if w := promptRequest(t, s, runID, stageID, priv, ""); w.Code != http.StatusOK {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		if gh.called {
			t.Error("branch 1 must not call GitHub")
		}
		if n := countWarns(buf); n != 1 {
			t.Errorf("want exactly ONE over-cap WARN, got %d:\n%s", n, buf.String())
		}
		if !strings.Contains(buf.String(), "\"over_cap_comments\":2") {
			t.Errorf("WARN must report over_cap_comments=2:\n%s", buf.String())
		}
	})

	t.Run("branch1_cached_all_under_cap_no_warn", func(t *testing.T) {
		s, rr, sf, _, buf := newCapturing(t)
		runID, stageID := uuid.New(), uuid.New()
		priv, _ := sf.issue(t, runID)
		triggerRef := "issue:42"
		rr.runRow = &run.Run{
			ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change",
			RequiresCharter: chFalse(),
			TriggerSource:   run.TriggerGitHubIssue, TriggerRef: &triggerRef,
			IssueContext: &run.IssueContext{
				Number: 42, Title: "T", Body: "B", URL: "https://github.com/kuhlman-labs/example/issues/42",
				Comments: []run.IssueComment{
					{Author: "alice", Body: "small", CreatedAt: "2026-05-01T00:00:00Z"},
					{Author: "bob", Body: atCap, CreatedAt: "2026-05-02T00:00:00Z"}, // boundary
				},
			},
		}
		rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
		if w := promptRequest(t, s, runID, stageID, priv, ""); w.Code != http.StatusOK {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		if n := countWarns(buf); n != 0 {
			t.Errorf("all-under-cap (incl exactly-at-cap) must not WARN, got %d:\n%s", n, buf.String())
		}
	})

	t.Run("branch2_webhook_fetch_over_cap_one_warn", func(t *testing.T) {
		s, rr, sf, gh, buf := newCapturing(t)
		runID, stageID := uuid.New(), uuid.New()
		priv, _ := sf.issue(t, runID)
		installation := int64(99)
		triggerRef := "issue:42"
		rr.runRow = &run.Run{
			ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change",
			RequiresCharter: chFalse(),
			TriggerSource:   run.TriggerGitHubIssue, TriggerRef: &triggerRef,
			InstallationID: &installation,
			// No cached IssueContext → branch 2 fetches.
		}
		rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
		gh.issue = &githubclient.Issue{Number: 42, Title: "T", Body: "B", State: "open"}
		gh.comments = []githubclient.FetchedIssueComment{
			{Author: "carol", Body: over, CreatedAt: "2026-05-01T00:00:00Z"},
			{Author: "dave", Body: "small", CreatedAt: "2026-05-02T00:00:00Z"},
		}
		if w := promptRequest(t, s, runID, stageID, priv, ""); w.Code != http.StatusOK {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		if !gh.commentsCalled {
			t.Error("branch 2 must fetch comments")
		}
		if n := countWarns(buf); n != 1 {
			t.Errorf("want exactly ONE over-cap WARN on the webhook path, got %d:\n%s", n, buf.String())
		}
		if !strings.Contains(buf.String(), "\"over_cap_comments\":1") {
			t.Errorf("WARN must report over_cap_comments=1:\n%s", buf.String())
		}
	})
}

// =============================================================================
// Forge-neutral issue context (E45.42 / #3347)
// =============================================================================
//
// fillIssueContext used to fabricate https://github.com/<owner>/<name>/issues/<n>
// unconditionally, had no fetch branch for a non-GitHub run, and left an
// unresolved context silent. The tests below pin the three fixes end to end
// through the REAL signed /prompt endpoint (and once through /prompt-render):
// run row → runForge → issueOpsFor → a real *forgegitlab.Forge → an httptest
// GitLab fake → prompt.Trigger → served prompt bytes.

// issueContextUnresolvedWarn is the ONE WARN emitIssueContextUnresolved logs;
// the counters below filter on it so sibling WARNs (the per-rung "get issue
// failed" line, the request-logging middleware) never pollute the count.
const issueContextUnresolvedWarn = "issue context unresolved"

// issueContextHarness is the prompt-handler server with an audit repo (so
// issue_context_unresolved rows are observable), a WARN-capturing logger, the
// GitHub issueGetter stub and an injectable ForgeResolver.
type issueContextHarness struct {
	s    *Server
	rr   *promptRunRepo
	sf   *signingFake
	gh   *stubIssueGetter
	au   *planAuditRepo
	logs *bytes.Buffer
}

func newIssueContextHarness(t *testing.T, resolver func(string) (forge.Forge, error)) *issueContextHarness {
	t.Helper()
	return newIssueContextHarnessOpts(t, resolver, false)
}

// newIssueContextHarnessNoGitHub builds the harness with NO GitHub client
// configured (cfg.GitHub unset) and, critically, does NOT set
// promptIssueGetterOverride (E45.45 / #3461) — so s.issueGetter() returns a
// genuinely nil issueGetter. Every OTHER prompt test injects the override,
// which is exactly how the pre-fix gap survived: a typed-nil override would
// make issueGetter() return a non-nil interface wrapping a nil pointer (Go
// interface semantics) and silently bypass the control this harness exists
// to prove.
func newIssueContextHarnessNoGitHub(t *testing.T, resolver func(string) (forge.Forge, error)) *issueContextHarness {
	t.Helper()
	return newIssueContextHarnessOpts(t, resolver, true)
}

func newIssueContextHarnessOpts(t *testing.T, resolver func(string) (forge.Forge, error), noGitHub bool) *issueContextHarness {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	au := &planAuditRepo{}
	s := New(Config{
		Addr:          "127.0.0.1:0",
		RunRepo:       rr,
		SigningRepo:   sf,
		AuditRepo:     au,
		ForgeResolver: resolver,
	})
	var gh *stubIssueGetter
	if !noGitHub {
		gh = &stubIssueGetter{}
		s.promptIssueGetterOverride = gh
	}
	var buf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return &issueContextHarness{s: s, rr: rr, sf: sf, gh: gh, au: au, logs: &buf}
}

// unresolvedRows returns the payloads of every issue_context_unresolved row
// appended (an implement-stage fetch ALSO appends plan_missing_for_implement,
// which is not this test's subject).
func (h *issueContextHarness) unresolvedRows(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, p := range h.au.appended {
		if p.Category != issueContextUnresolvedCategory {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(p.Payload, &m); err != nil {
			t.Fatalf("decode issue_context_unresolved payload: %v", err)
		}
		if p.ActorKind == nil || string(*p.ActorKind) != "system" {
			t.Errorf("issue_context_unresolved actor kind = %v, want system", p.ActorKind)
		}
		out = append(out, m)
	}
	return out
}

func (h *issueContextHarness) unresolvedWarns() int {
	return strings.Count(h.logs.String(), issueContextUnresolvedWarn)
}

// seed seeds a run row and a stage of the given type; returns the signing key.
func (h *issueContextHarness) seed(t *testing.T, row *run.Run, stageType run.StageType) (runID, stageID uuid.UUID, priv ed25519.PrivateKey) {
	t.Helper()
	runID, stageID = uuid.New(), uuid.New()
	priv, _ = h.sf.issue(t, runID)
	row.ID = runID
	if row.WorkflowID == "" {
		row.WorkflowID = "feature_change"
	}
	if row.RequiresCharter == nil {
		row.RequiresCharter = chFalse()
	}
	row.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	row.TriggerRef = &triggerRef
	h.rr.runRow = row
	h.rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: stageType}
	return runID, stageID, priv
}

// promptOK serves the signed /prompt for the seeded stage and returns the
// rendered prompt text, failing on a non-200.
func (h *issueContextHarness) promptOK(t *testing.T, runID, stageID uuid.UUID, priv ed25519.PrivateKey) string {
	t.Helper()
	w := promptRequest(t, h.s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.Prompt
}

// gitlabIssueFake is a minimal GitLab v4 fake serving one issue + its notes
// for project 5 / iid 42. issueStatus overrides the issue GET's status (a 500
// drives the fetch_failed rung); issueBody is the JSON served on 200.
// notesStatus overrides the notes GET's status (0 -> 200; non-zero -> that
// status with {"message":"boom"}), driving the comment-fetch-error path
// through the real forgegitlab adapter (#3436).
type gitlabIssueFake struct {
	mu          sync.Mutex
	issueStatus int
	issueBody   string
	notesStatus int
	notesBody   string
	calls       []string
}

func (f *gitlabIssueFake) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/projects/5/issues/42", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		status := f.issueStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(w, f.issueBody)
		} else {
			_, _ = io.WriteString(w, `{"message":"boom"}`)
		}
	})
	mux.HandleFunc("GET /api/v4/projects/5/issues/42/notes", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		status := f.notesStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = io.WriteString(w, `{"message":"boom"}`)
			return
		}
		body := f.notesBody
		if body == "" {
			body = "[]"
		}
		_, _ = io.WriteString(w, body)
	})
	return mux
}

func (f *gitlabIssueFake) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// newGitLabIssueForge stands up the fake and a REAL *forgegitlab.Forge over
// it, returning a ForgeResolver that hands the forge out for the gitlab
// family and fails the test if any other family is asked for.
func newGitLabIssueForge(t *testing.T) (*gitlabIssueFake, func(string) (forge.Forge, error)) {
	t.Helper()
	f := &gitlabIssueFake{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	gl := forgegitlab.New(srv.URL, forgegitlab.NewStaticCredentialProvider("test-gitlab-token"),
		forgegitlab.WithHTTPClient(srv.Client()))
	resolver := func(id string) (forge.Forge, error) {
		if id != webhook.ForgeGitLab {
			t.Errorf("resolver asked for family %q; only gitlab is served", id)
			return nil, fmt.Errorf("no forge for %q", id)
		}
		return gl, nil
	}
	return f, resolver
}

// gitlabRun is the GitLab-family run row: nested project path, a gitlab:5
// installation_ref (the scope the adapter addresses project 5 by) and the
// gitlab_ci runner kind. No cached IssueContext, no InstallationID.
func gitlabRun() *run.Run {
	ref := "gitlab:5"
	return &run.Run{
		Repo:            "grp/sub/proj",
		InstallationRef: &ref,
		RunnerKind:      run.RunnerKindGitLabCI,
	}
}

// TestFillIssueContext_CachedURLWins pins fix (1)'s first rung: a cached
// IssueContext.URL (the operator's `gh issue view --json url` / inline
// issue_context) is rendered verbatim — here a GitLab URL on a run whose
// Repo would otherwise format as a github.com link — and no github.com
// string is fabricated, no forge is called, no unresolved row is written.
func TestFillIssueContext_CachedURLWins(t *testing.T) {
	h := newIssueContextHarness(t, func(id string) (forge.Forge, error) {
		t.Errorf("resolver must not be consulted when the context is cached (asked for %q)", id)
		return nil, errors.New("unreachable")
	})
	const cachedURL = "https://gitlab.example/grp/sub/proj/-/issues/42"
	row := gitlabRun()
	row.IssueContext = &run.IssueContext{Number: 42, Title: "Cached GitLab title", Body: "Cached body", URL: cachedURL}
	runID, stageID, priv := h.seed(t, row, run.StageTypeImplement)

	got := h.promptOK(t, runID, stageID, priv)
	if !strings.Contains(got, "URL: "+cachedURL) {
		t.Errorf("prompt must render the cached URL line:\n%s", got)
	}
	if strings.Contains(got, "https://github.com/") {
		t.Errorf("prompt fabricated a github.com URL despite a cached GitLab URL:\n%s", got)
	}
	if !strings.Contains(got, "Cached GitLab title") {
		t.Errorf("prompt missing cached title:\n%s", got)
	}
	if h.gh.called {
		t.Error("GitHub issueGetter must not be called on the cached branch")
	}
	if rows := h.unresolvedRows(t); len(rows) != 0 {
		t.Errorf("resolved cached context wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
	}
	if n := h.unresolvedWarns(); n != 0 {
		t.Errorf("resolved cached context logged %d unresolved WARNs, want 0:\n%s", n, h.logs.String())
	}
}

// TestFillIssueContext_GitLabFamily_FetchesViaIssueOperations is the
// cross-boundary integration test for fix (2): a gitlab-family run with NO
// cached context resolves forge.IssueOperations through issueOpsFor → the
// real GitLab adapter → the httptest fake, and the served prompt carries the
// fetched title, body, web_url and note author. The GitHub issueGetter is
// never touched, no github.com URL is fabricated, and no unresolved row is
// written. Deleting the non-github branch in fillIssueContext reddens this
// test (the run then lands on the github no_credential rung).
func TestFillIssueContext_GitLabFamily_FetchesViaIssueOperations(t *testing.T) {
	fake, resolver := newGitLabIssueForge(t)
	fake.issueBody = `{"iid":42,"title":"GitLab fetched title","description":"GitLab fetched body","state":"opened","web_url":"https://gitlab.example/grp/sub/proj/-/issues/42"}`
	fake.notesBody = `[{"id":1,"body":"note-borne refinement","system":false,"created_at":"2026-09-01T00:00:00Z","author":{"username":"glalice"}}]`
	h := newIssueContextHarness(t, resolver)

	// Plan stage renders title + body + comments.
	runID, stageID, priv := h.seed(t, gitlabRun(), run.StageTypePlan)
	planPrompt := h.promptOK(t, runID, stageID, priv)
	for _, want := range []string{"GitLab fetched title", "GitLab fetched body", "note-borne refinement", "@glalice"} {
		if !strings.Contains(planPrompt, want) {
			t.Errorf("plan prompt missing %q:\n%s", want, planPrompt)
		}
	}
	if strings.Contains(planPrompt, "https://github.com/") {
		t.Errorf("plan prompt fabricated a github.com URL for a GitLab run:\n%s", planPrompt)
	}
	// Implement stage renders the link-only shape: title + the forge's web_url.
	runID, stageID, priv = h.seed(t, gitlabRun(), run.StageTypeImplement)
	implPrompt := h.promptOK(t, runID, stageID, priv)
	if !strings.Contains(implPrompt, "URL: https://gitlab.example/grp/sub/proj/-/issues/42") {
		t.Errorf("implement prompt must render the fetched web_url:\n%s", implPrompt)
	}
	if strings.Contains(implPrompt, "https://github.com/") {
		t.Errorf("implement prompt fabricated a github.com URL for a GitLab run:\n%s", implPrompt)
	}

	if h.gh.called || h.gh.commentsCalled {
		t.Errorf("GitHub issueGetter must not be touched on the non-github branch: %+v", h.gh)
	}
	calls := fake.callLog()
	if len(calls) != 4 || calls[0] != "GET /api/v4/projects/5/issues/42" || calls[1] != "GET /api/v4/projects/5/issues/42/notes" {
		t.Errorf("gitlab fake calls = %v, want issue GET then notes GET per prompt build (2 builds)", calls)
	}
	if rows := h.unresolvedRows(t); len(rows) != 0 {
		t.Errorf("resolved GitLab fetch wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
	}
	if n := h.unresolvedWarns(); n != 0 {
		t.Errorf("resolved GitLab fetch logged %d unresolved WARNs, want 0:\n%s", n, h.logs.String())
	}
}

// TestGetStagePrompt_GitLabOnly_NoGitHubClient_ServesForgeFetchedContext is
// the cross-boundary integration test for E45.45 / #3461: a GitLab-only
// fishhawkd (no GitHub App configured) must still serve BOTH /prompt and
// /prompt-render for a gitlab-family run instead of 503 prompt_unconfigured.
// The harness leaves s.issueGetter() genuinely nil (newIssueContextHarnessNoGitHub
// — every OTHER prompt test injects promptIssueGetterOverride, which is
// exactly how this gap survived), drives both endpoints end to end through
// router -> handler -> fillIssueContext -> fillIssueContextViaForge -> the
// httptest GitLab fake, and asserts the forge-fetched title/body/note/web_url
// render with no github.com URL, zero issue_context_unresolved rows and zero
// unresolved WARNs. Restoring the deleted `|| github == nil` leg in either
// gate reddens this test with a 503.
func TestGetStagePrompt_GitLabOnly_NoGitHubClient_ServesForgeFetchedContext(t *testing.T) {
	fake, resolver := newGitLabIssueForge(t)
	fake.issueBody = `{"iid":42,"title":"GitLab-only title","description":"GitLab-only body","state":"opened","web_url":"https://gitlab.example/grp/sub/proj/-/issues/42"}`
	fake.notesBody = `[{"id":1,"body":"gitlab-only note","system":false,"created_at":"2026-09-01T00:00:00Z","author":{"username":"glbob"}}]`
	h := newIssueContextHarnessNoGitHub(t, resolver)
	if h.gh != nil {
		t.Fatalf("harness must leave gh nil to prove issueGetter() is genuinely nil, got %+v", h.gh)
	}

	// Plan stage via the signed /prompt endpoint (renders title/body/comments;
	// the URL line is the implement-stage link-only shape, checked below).
	runID, stageID, priv := h.seed(t, gitlabRun(), run.StageTypePlan)
	planPrompt := h.promptOK(t, runID, stageID, priv)
	for _, want := range []string{"GitLab-only title", "GitLab-only body", "gitlab-only note", "@glbob"} {
		if !strings.Contains(planPrompt, want) {
			t.Errorf("plan /prompt missing %q:\n%s", want, planPrompt)
		}
	}
	if strings.Contains(planPrompt, "https://github.com/") {
		t.Errorf("plan /prompt fabricated a github.com URL on a GitHub-less server:\n%s", planPrompt)
	}

	// Implement stage via the unsigned /prompt-render preview endpoint.
	_, stageID2, _ := h.seed(t, gitlabRun(), run.StageTypeImplement)
	w := promptRenderRequest(t, h.s, stageID2)
	if w.Code != http.StatusOK {
		t.Fatalf("/prompt-render status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	implBody := w.Body.String()
	for _, want := range []string{"GitLab-only title", "https://gitlab.example/grp/sub/proj/-/issues/42"} {
		if !strings.Contains(implBody, want) {
			t.Errorf("implement /prompt-render missing %q:\n%s", want, implBody)
		}
	}
	if strings.Contains(implBody, "https://github.com/") {
		t.Errorf("implement /prompt-render fabricated a github.com URL on a GitHub-less server:\n%s", implBody)
	}

	calls := fake.callLog()
	if len(calls) != 4 || calls[0] != "GET /api/v4/projects/5/issues/42" || calls[1] != "GET /api/v4/projects/5/issues/42/notes" {
		t.Errorf("gitlab fake calls = %v, want issue GET then notes GET per prompt build (2 builds)", calls)
	}
	if rows := h.unresolvedRows(t); len(rows) != 0 {
		t.Errorf("resolved GitLab fetch on a GitHub-less server wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
	}
	if n := h.unresolvedWarns(); n != 0 {
		t.Errorf("resolved GitLab fetch on a GitHub-less server logged %d unresolved WARNs, want 0:\n%s", n, h.logs.String())
	}
}

// TestFillIssueContext_GitLabFamily_NoURL_NeverFabricatesGitHub is the
// operator's binding condition (1): the ONLY test that actually REACHES the
// format-string fallback on a non-GitHub family. The run is gitlab-family
// with NO cached IssueContext.URL, and the fetch returns NO web_url (arm one)
// or FAILS outright (arm two). Both arms assert, through the real endpoint
// AND a direct fillIssueContext call, that no https://github.com/ string is
// rendered and the trigger URL is EMPTY. The Repo is deliberately the
// TWO-segment "grp/proj" (not gitlabRun's nested path): parseRepoOwnerName
// accepts it, so the format string is REACHABLE and only the family guard
// stands between the run and a fabricated https://github.com/grp/proj/issues/42.
// Deleting that guard in issueContextURL reddens BOTH arms; a nested path
// would mask the deletion behind the splitter's own refusal.
func TestFillIssueContext_GitLabFamily_NoURL_NeverFabricatesGitHub(t *testing.T) {
	twoSegmentGitLabRun := func() *run.Run {
		r := gitlabRun()
		r.Repo = "grp/proj"
		return r
	}
	t.Run("fetch_succeeds_without_web_url", func(t *testing.T) {
		fake, resolver := newGitLabIssueForge(t)
		fake.issueBody = `{"iid":42,"title":"No-URL title","description":"No-URL body","state":"opened"}`
		h := newIssueContextHarness(t, resolver)
		runID, stageID, priv := h.seed(t, twoSegmentGitLabRun(), run.StageTypeImplement)

		got := h.promptOK(t, runID, stageID, priv)
		if strings.Contains(got, "https://github.com/") {
			t.Errorf("prompt fabricated a github.com URL for a GitLab run with no web_url:\n%s", got)
		}
		if strings.Contains(got, "URL: ") {
			t.Errorf("prompt must render NO URL line when the forge sent none:\n%s", got)
		}
		if !strings.Contains(got, "No-URL title") {
			t.Errorf("fetched title must still render:\n%s", got)
		}
		var trig prompt.Trigger
		if reason := h.s.fillIssueContext(context.Background(), h.gh, h.rr.runRow, 42, &trig); reason != "" {
			t.Errorf("reason = %q, want resolved", reason)
		}
		if trig.IssueURL != "" {
			t.Errorf("trigger.IssueURL = %q, want EMPTY (never fabricated for a non-GitHub run)", trig.IssueURL)
		}
		if rows := h.unresolvedRows(t); len(rows) != 0 {
			t.Errorf("wrote %d issue_context_unresolved rows, want 0 (title resolved)", len(rows))
		}
	})

	t.Run("fetch_fails", func(t *testing.T) {
		fake, resolver := newGitLabIssueForge(t)
		fake.issueStatus = http.StatusInternalServerError
		h := newIssueContextHarness(t, resolver)
		runID, stageID, priv := h.seed(t, twoSegmentGitLabRun(), run.StageTypeImplement)

		got := h.promptOK(t, runID, stageID, priv)
		if strings.Contains(got, "https://github.com/") {
			t.Errorf("prompt fabricated a github.com URL for a GitLab run whose fetch failed:\n%s", got)
		}
		if strings.Contains(got, "URL: ") {
			t.Errorf("prompt must render NO URL line when the fetch failed:\n%s", got)
		}
		var trig prompt.Trigger
		if reason := h.s.fillIssueContext(context.Background(), h.gh, h.rr.runRow, 42, &trig); reason != issueContextReasonFetchFailed {
			t.Errorf("reason = %q, want %q", reason, issueContextReasonFetchFailed)
		}
		if trig.IssueURL != "" {
			t.Errorf("trigger.IssueURL = %q, want EMPTY (never fabricated for a non-GitHub run)", trig.IssueURL)
		}
	})
}

// TestFillIssueContext_GitHubFamily_NeverConsultsResolver pins the GitHub
// half of the family binding: a github-family run resolves ONLY through the
// issueGetter seam (the resolver fails the test if reached), and the
// forge-reported html_url — here a GHE host — wins over the github.com
// format string.
func TestFillIssueContext_GitHubFamily_NeverConsultsResolver(t *testing.T) {
	h := newIssueContextHarness(t, func(id string) (forge.Forge, error) {
		t.Errorf("a github-family run consulted the ForgeResolver (asked for %q)", id)
		return nil, errors.New("unreachable")
	})
	installation := int64(99)
	row := &run.Run{Repo: "o/n", InstallationID: &installation}
	h.gh.issue = &githubclient.Issue{Number: 42, Title: "GHE title", Body: "GHE body", State: "open", HTMLURL: "https://ghe.example/o/n/issues/42"}
	runID, stageID, priv := h.seed(t, row, run.StageTypeImplement)

	got := h.promptOK(t, runID, stageID, priv)
	if !strings.Contains(got, "URL: https://ghe.example/o/n/issues/42") {
		t.Errorf("prompt must render the fetched html_url over the github.com format string:\n%s", got)
	}
	if strings.Contains(got, "https://github.com/o/n/issues/42") {
		t.Errorf("format-string URL must not appear when the fetch returned html_url:\n%s", got)
	}
	if !h.gh.called || h.gh.gotInst != installation || h.gh.gotNum != 42 {
		t.Errorf("issueGetter not called as expected: %+v", h.gh)
	}
	if rows := h.unresolvedRows(t); len(rows) != 0 {
		t.Errorf("resolved GitHub fetch wrote %d issue_context_unresolved rows, want 0", len(rows))
	}
}

// TestFillIssueContext_GitHubFamily_FormatStringFallbackWhenNoHTMLURL keeps
// the pre-#3347 github.com URL for a github-family run whose fetch carries
// no html_url — the ONE case the format string is still legitimate.
func TestFillIssueContext_GitHubFamily_FormatStringFallbackWhenNoHTMLURL(t *testing.T) {
	h := newIssueContextHarness(t, nil)
	installation := int64(99)
	row := &run.Run{Repo: "o/n", InstallationID: &installation}
	h.gh.issue = &githubclient.Issue{Number: 42, Title: "T", Body: "B", State: "open"}
	runID, stageID, priv := h.seed(t, row, run.StageTypeImplement)

	got := h.promptOK(t, runID, stageID, priv)
	if !strings.Contains(got, "URL: https://github.com/o/n/issues/42") {
		t.Errorf("github-family run with no html_url must fall back to the github.com format string:\n%s", got)
	}
}

// TestFillIssueContext_Unresolved_WarnsAndAudits is fix (3): one subtest per
// unresolved reason. Each asserts a 200 (the prompt still renders), exactly
// ONE issue_context_unresolved audit row carrying reason + forge, exactly ONE
// unresolved WARN, and — for a non-github family — no github.com URL. The
// resolved control asserts zero rows. One subtest drives /prompt-render to
// pin the second handler's emit call.
func TestFillIssueContext_Unresolved_WarnsAndAudits(t *testing.T) {
	type tc struct {
		name       string
		resolver   func(*testing.T) func(string) (forge.Forge, error)
		row        func() *run.Run
		gh         func(*stubIssueGetter)
		noGitHub   bool // build via newIssueContextHarnessNoGitHub instead; c.gh is skipped
		wantReason string
		wantForge  string
		wantURL    string // when non-empty, assert the prompt renders "URL: "+wantURL
		render     bool   // drive /prompt-render instead of the signed /prompt
	}
	ghRow := func() *run.Run { return &run.Run{Repo: "o/n"} }
	ghRowWithInstallation := func() *run.Run {
		inst := int64(99)
		return &run.Run{Repo: "o/n", InstallationID: &inst}
	}
	nilResolver := func(*testing.T) func(string) (forge.Forge, error) { return nil }
	cases := []tc{
		{
			name: "github_no_installation_no_credential", resolver: nilResolver, row: ghRow,
			wantReason: issueContextReasonNoCredential, wantForge: "github",
		},
		// github_no_client_forge_unresolved is the counterfactual vehicle for
		// the fillIssueContext nil guard (E45.45 / #3461): a github-family
		// run WITH a credential but no configured GitHub client degrades to
		// forge_unresolved instead of panicking on a nil dereference. Both
		// this case and its _prompt_render sibling below drive the SERVED
		// handler chain (promptOK / promptRenderRequest go through
		// s.Handler(), which installs the recovery middleware), so deleting
		// the guard reddens this case as a recovered 500 response (and a
		// missing issue_context_unresolved audit row) rather than as a raw
		// test-process panic.
		{
			name: "github_no_client_forge_unresolved", resolver: nilResolver, row: ghRowWithInstallation,
			noGitHub:   true,
			wantReason: issueContextReasonForgeUnresolved, wantForge: "github",
			wantURL: "https://github.com/o/n/issues/42",
		},
		{
			name: "github_no_client_forge_unresolved_prompt_render", resolver: nilResolver, row: ghRowWithInstallation,
			noGitHub:   true,
			wantReason: issueContextReasonForgeUnresolved, wantForge: "github",
			wantURL: "https://github.com/o/n/issues/42", render: true,
		},
		// github_no_client_no_installation_still_no_credential pins the
		// ordering inside the github branch: the credential check runs
		// BEFORE the nil-client check, so a credential-less run on a
		// GitHub-less server still reports no_credential, not
		// forge_unresolved.
		{
			name: "github_no_client_no_installation_still_no_credential", resolver: nilResolver, row: ghRow,
			noGitHub:   true,
			wantReason: issueContextReasonNoCredential, wantForge: "github",
		},
		{
			name: "github_no_installation_no_credential_prompt_render", resolver: nilResolver, row: ghRow,
			wantReason: issueContextReasonNoCredential, wantForge: "github", render: true,
		},
		{
			name: "github_stub_error_fetch_failed", resolver: nilResolver, row: ghRowWithInstallation,
			gh:         func(g *stubIssueGetter) { g.getErr = errors.New("api down") },
			wantReason: issueContextReasonFetchFailed, wantForge: "github",
		},
		{
			name: "github_repo_unparseable", resolver: nilResolver,
			row:        func() *run.Run { r := ghRowWithInstallation(); r.Repo = "not-a-repo"; return r },
			wantReason: issueContextReasonRepoUnparseable, wantForge: "github",
		},
		{
			name:     "gitlab_ci_nil_ref_no_credential",
			resolver: nilResolver,
			row: func() *run.Run {
				return &run.Run{Repo: "grp/sub/proj", RunnerKind: run.RunnerKindGitLabCI}
			},
			wantReason: issueContextReasonNoCredential, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "gitlab_resolver_error_forge_unresolved",
			resolver: func(*testing.T) func(string) (forge.Forge, error) {
				return func(string) (forge.Forge, error) { return nil, errors.New("registry unavailable") }
			},
			row: gitlabRun, wantReason: issueContextReasonForgeUnresolved, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "gitlab_nil_forge_forge_unresolved",
			resolver: func(*testing.T) func(string) (forge.Forge, error) {
				return func(string) (forge.Forge, error) { return nil, nil }
			},
			row: gitlabRun, wantReason: issueContextReasonForgeUnresolved, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "gitlab_typed_nil_forge_forge_unresolved",
			resolver: func(*testing.T) func(string) (forge.Forge, error) {
				return func(string) (forge.Forge, error) {
					var f *forgegitlab.Forge
					return f, nil
				}
			},
			row: gitlabRun, wantReason: issueContextReasonForgeUnresolved, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "gitlab_forge_without_issue_operations_forge_unresolved",
			resolver: func(*testing.T) func(string) (forge.Forge, error) {
				return func(string) (forge.Forge, error) { return splitParentNoIssueOpsForge{}, nil }
			},
			row: gitlabRun, wantReason: issueContextReasonForgeUnresolved, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "gitlab_fake_500_fetch_failed",
			resolver: func(t *testing.T) func(string) (forge.Forge, error) {
				fake, r := newGitLabIssueForge(t)
				fake.issueStatus = http.StatusInternalServerError
				return r
			},
			row: gitlabRun, wantReason: issueContextReasonFetchFailed, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "gitlab_repo_unparseable",
			resolver: func(t *testing.T) func(string) (forge.Forge, error) {
				_, r := newGitLabIssueForge(t)
				return r
			},
			row:        func() *run.Run { r := gitlabRun(); r.Repo = "trailing-slash/"; return r },
			wantReason: issueContextReasonRepoUnparseable, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "cached_context_empty", resolver: nilResolver,
			row: func() *run.Run {
				r := gitlabRun()
				r.IssueContext = &run.IssueContext{Number: 42}
				return r
			},
			wantReason: issueContextReasonCachedContextEmpty, wantForge: webhook.ForgeGitLab,
		},
		{
			name: "github_fetch_empty_fetched_context_empty", resolver: nilResolver, row: ghRowWithInstallation,
			gh:         func(g *stubIssueGetter) { g.issue = &githubclient.Issue{Number: 42, State: "open"} },
			wantReason: issueContextReasonFetchedContextEmpty, wantForge: "github",
		},
		{
			name: "github_fetch_empty_comments_error_fetched_context_empty", resolver: nilResolver, row: ghRowWithInstallation,
			gh: func(g *stubIssueGetter) {
				g.issue = &githubclient.Issue{Number: 42, State: "open"}
				g.commentsErr = errors.New("boom")
			},
			wantReason: issueContextReasonFetchedContextEmpty, wantForge: "github",
		},
		{
			name: "gitlab_fetch_empty_fetched_context_empty",
			resolver: func(t *testing.T) func(string) (forge.Forge, error) {
				fake, r := newGitLabIssueForge(t)
				fake.issueBody = `{"iid":42,"title":"","description":"","state":"opened","web_url":"https://gitlab.example/grp/sub/proj/-/issues/42"}`
				return r
			},
			row:        gitlabRun,
			wantReason: issueContextReasonFetchedContextEmpty, wantForge: webhook.ForgeGitLab,
			wantURL: "https://gitlab.example/grp/sub/proj/-/issues/42",
		},
		{
			name: "gitlab_fetch_empty_notes_500_fetched_context_empty",
			resolver: func(t *testing.T) func(string) (forge.Forge, error) {
				fake, r := newGitLabIssueForge(t)
				fake.issueBody = `{"iid":42,"title":"","description":"","state":"opened","web_url":"https://gitlab.example/grp/sub/proj/-/issues/42"}`
				fake.notesStatus = http.StatusInternalServerError
				return r
			},
			row:        gitlabRun,
			wantReason: issueContextReasonFetchedContextEmpty, wantForge: webhook.ForgeGitLab,
			wantURL: "https://gitlab.example/grp/sub/proj/-/issues/42",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var h *issueContextHarness
			if c.noGitHub {
				h = newIssueContextHarnessNoGitHub(t, c.resolver(t))
			} else {
				h = newIssueContextHarness(t, c.resolver(t))
				if c.gh != nil {
					c.gh(h.gh)
				}
			}
			runID, stageID, priv := h.seed(t, c.row(), run.StageTypeImplement)

			var got string
			if c.render {
				w := promptRenderRequest(t, h.s, stageID)
				if w.Code != http.StatusOK {
					t.Fatalf("prompt-render status = %d, want 200:\n%s", w.Code, w.Body.String())
				}
				got = w.Body.String()
			} else {
				got = h.promptOK(t, runID, stageID, priv)
			}
			if c.wantForge != "github" && strings.Contains(got, "https://github.com/") {
				t.Errorf("non-github run fabricated a github.com URL:\n%s", got)
			}
			if c.wantURL != "" && !strings.Contains(got, "URL: "+c.wantURL) {
				t.Errorf("prompt must still render the fetched URL %q:\n%s", c.wantURL, got)
			}
			rows := h.unresolvedRows(t)
			if len(rows) != 1 {
				t.Fatalf("wrote %d issue_context_unresolved rows, want exactly 1: %v", len(rows), rows)
			}
			if rows[0]["reason"] != c.wantReason || rows[0]["forge"] != c.wantForge {
				t.Errorf("row = %v, want reason=%q forge=%q", rows[0], c.wantReason, c.wantForge)
			}
			if rows[0]["run_id"] != runID.String() || rows[0]["stage_id"] != stageID.String() || rows[0]["issue"] != float64(42) {
				t.Errorf("row identity = %v, want run %s / stage %s / issue 42", rows[0], runID, stageID)
			}
			if n := h.unresolvedWarns(); n != 1 {
				t.Errorf("logged %d unresolved WARNs, want exactly 1:\n%s", n, h.logs.String())
			}
			if !strings.Contains(h.logs.String(), `"reason":"`+c.wantReason+`"`) {
				t.Errorf("WARN must carry reason %q:\n%s", c.wantReason, h.logs.String())
			}
		})
	}

	t.Run("resolved_control_zero_rows", func(t *testing.T) {
		h := newIssueContextHarness(t, nil)
		row := gitlabRun()
		row.IssueContext = &run.IssueContext{Number: 42, Title: "T", Body: "B"}
		runID, stageID, priv := h.seed(t, row, run.StageTypeImplement)
		_ = h.promptOK(t, runID, stageID, priv)
		if rows := h.unresolvedRows(t); len(rows) != 0 {
			t.Errorf("resolved context wrote %d issue_context_unresolved rows, want 0", len(rows))
		}
		if n := h.unresolvedWarns(); n != 0 {
			t.Errorf("resolved context logged %d unresolved WARNs, want 0", n)
		}
	})

	// resolved_control_github_comments_error_zero_rows is the operator's
	// binding condition: a POPULATED github fetch whose best-effort comment
	// fetch errors must still render title+body unchanged and write ZERO
	// issue_context_unresolved rows — pinning the tail check's `&&` (not
	// `||`) directly, since a `||` slip would fire fetched_context_empty
	// here despite the title/body being non-empty.
	t.Run("resolved_control_github_comments_error_zero_rows", func(t *testing.T) {
		h := newIssueContextHarness(t, nil)
		installation := int64(99)
		row := &run.Run{Repo: "o/n", InstallationID: &installation}
		h.gh.issue = &githubclient.Issue{Number: 42, Title: "Populated title", Body: "Populated body", State: "open"}
		h.gh.commentsErr = errors.New("boom")
		runID, stageID, priv := h.seed(t, row, run.StageTypePlan)

		got := h.promptOK(t, runID, stageID, priv)
		if !strings.Contains(got, "Populated title") || !strings.Contains(got, "Populated body") {
			t.Errorf("populated title/body must render unchanged on a comment-fetch error:\n%s", got)
		}
		if strings.Contains(got, "### Issue comments") {
			t.Errorf("no comments section expected when the comment fetch failed:\n%s", got)
		}
		if rows := h.unresolvedRows(t); len(rows) != 0 {
			t.Errorf("populated github fetch wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
		}
		if n := h.unresolvedWarns(); n != 0 {
			t.Errorf("populated github fetch logged %d unresolved WARNs, want 0:\n%s", n, h.logs.String())
		}
	})

	// resolved_control_gitlab_notes_error_zero_rows is the GitLab-family
	// twin of the control above, through the real forgegitlab adapter: a
	// POPULATED fetch whose notes GET 500s must still render title+body and
	// the fetched web_url, and write ZERO issue_context_unresolved rows.
	t.Run("resolved_control_gitlab_notes_error_zero_rows", func(t *testing.T) {
		issueBody := `{"iid":42,"title":"Populated GitLab title","description":"Populated GitLab body","state":"opened","web_url":"https://gitlab.example/grp/sub/proj/-/issues/42"}`

		// Plan stage renders title + body via writeIssueContext.
		fake, resolver := newGitLabIssueForge(t)
		fake.issueBody = issueBody
		fake.notesStatus = http.StatusInternalServerError
		h := newIssueContextHarness(t, resolver)
		runID, stageID, priv := h.seed(t, gitlabRun(), run.StageTypePlan)
		planGot := h.promptOK(t, runID, stageID, priv)
		if !strings.Contains(planGot, "Populated GitLab title") || !strings.Contains(planGot, "Populated GitLab body") {
			t.Errorf("populated title/body must render unchanged on a notes-fetch error:\n%s", planGot)
		}
		if rows := h.unresolvedRows(t); len(rows) != 0 {
			t.Errorf("populated gitlab fetch wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
		}
		if n := h.unresolvedWarns(); n != 0 {
			t.Errorf("populated gitlab fetch logged %d unresolved WARNs, want 0:\n%s", n, h.logs.String())
		}

		// Implement stage renders the link-only shape (title + web_url, no
		// body — #244) via writeIssueLink; a fresh fake+harness because the
		// GitLab client's underlying transport is single-use per httptest server.
		fake2, resolver2 := newGitLabIssueForge(t)
		fake2.issueBody = issueBody
		fake2.notesStatus = http.StatusInternalServerError
		h2 := newIssueContextHarness(t, resolver2)
		runID2, stageID2, priv2 := h2.seed(t, gitlabRun(), run.StageTypeImplement)
		implGot := h2.promptOK(t, runID2, stageID2, priv2)
		if !strings.Contains(implGot, "URL: https://gitlab.example/grp/sub/proj/-/issues/42") {
			t.Errorf("fetched web_url must still render:\n%s", implGot)
		}
		if rows := h2.unresolvedRows(t); len(rows) != 0 {
			t.Errorf("populated gitlab fetch wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
		}
		if n := h2.unresolvedWarns(); n != 0 {
			t.Errorf("populated gitlab fetch logged %d unresolved WARNs, want 0:\n%s", n, h2.logs.String())
		}
	})

	// discriminating_control_github_comments_error_title_only_zero_rows closes
	// the evidence-conflict gap in the two "populated title AND body" controls
	// above: with BOTH fields non-empty, `title=="" && body==""` and
	// `title=="" || body==""` evaluate identically (false), so those fixtures
	// cannot tell the tail's real `&&` apart from a `||` slip. Here title is
	// populated and body is EMPTY: under the correct `&&` this is
	// false&&true=false (resolved, zero rows); under a `||` mutant it is
	// false||true=true (wrongly unresolved, one row) — so only this asymmetric
	// fixture actually discriminates the operator, on top of the same
	// comment-fetch-error shape.
	t.Run("discriminating_control_github_comments_error_title_only_zero_rows", func(t *testing.T) {
		h := newIssueContextHarness(t, nil)
		installation := int64(99)
		row := &run.Run{Repo: "o/n", InstallationID: &installation}
		h.gh.issue = &githubclient.Issue{Number: 42, Title: "Populated title", Body: "", State: "open"}
		h.gh.commentsErr = errors.New("boom")
		runID, stageID, priv := h.seed(t, row, run.StageTypePlan)

		got := h.promptOK(t, runID, stageID, priv)
		if !strings.Contains(got, "Populated title") {
			t.Errorf("populated title must render unchanged on a comment-fetch error:\n%s", got)
		}
		if rows := h.unresolvedRows(t); len(rows) != 0 {
			t.Errorf("title-only github fetch wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
		}
		if n := h.unresolvedWarns(); n != 0 {
			t.Errorf("title-only github fetch logged %d unresolved WARNs, want 0:\n%s", n, h.logs.String())
		}
	})

	// discriminating_control_gitlab_notes_error_title_only_zero_rows is the
	// GitLab-family twin of the control above, through the real forgegitlab
	// adapter, pinning the same asymmetric title-only/body-empty shape against
	// fillIssueContextViaForge's tail check.
	t.Run("discriminating_control_gitlab_notes_error_title_only_zero_rows", func(t *testing.T) {
		fake, resolver := newGitLabIssueForge(t)
		fake.issueBody = `{"iid":42,"title":"Populated GitLab title","description":"","state":"opened","web_url":"https://gitlab.example/grp/sub/proj/-/issues/42"}`
		fake.notesStatus = http.StatusInternalServerError
		h := newIssueContextHarness(t, resolver)
		runID, stageID, priv := h.seed(t, gitlabRun(), run.StageTypePlan)

		got := h.promptOK(t, runID, stageID, priv)
		if !strings.Contains(got, "Populated GitLab title") {
			t.Errorf("populated title must render unchanged on a notes-fetch error:\n%s", got)
		}
		if rows := h.unresolvedRows(t); len(rows) != 0 {
			t.Errorf("title-only gitlab fetch wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
		}
		if n := h.unresolvedWarns(); n != 0 {
			t.Errorf("title-only gitlab fetch logged %d unresolved WARNs, want 0:\n%s", n, h.logs.String())
		}
	})
}

// TestFillIssueContext_FetchedContextEmpty_KeepsCommentsAndURL pins the
// fetched_context_empty tail's promise (#3436): even though the fetch is
// classified unresolved, the fetched COMMENTS and browse URL still reach
// the trigger — the tail decides the RETURNED REASON, not what gets
// written onto trig. Direct fillIssueContext calls, one per family.
func TestFillIssueContext_FetchedContextEmpty_KeepsCommentsAndURL(t *testing.T) {
	t.Run("github", func(t *testing.T) {
		h := newIssueContextHarness(t, nil)
		installation := int64(99)
		row := &run.Run{Repo: "o/n", InstallationID: &installation}
		h.gh.issue = &githubclient.Issue{Number: 42, State: "open", HTMLURL: "https://github.example/o/n/issues/42"}
		h.gh.comments = []githubclient.FetchedIssueComment{{Author: "alice", Body: "hello", CreatedAt: "2026-09-01T00:00:00Z"}}
		h.seed(t, row, run.StageTypeImplement)

		var trig prompt.Trigger
		if reason := h.s.fillIssueContext(context.Background(), h.gh, h.rr.runRow, 42, &trig); reason != issueContextReasonFetchedContextEmpty {
			t.Errorf("reason = %q, want %q", reason, issueContextReasonFetchedContextEmpty)
		}
		if len(trig.IssueComments) != 1 || trig.IssueComments[0].Author != "alice" || trig.IssueComments[0].Body != "hello" {
			t.Errorf("comments = %+v, want one alice/hello comment", trig.IssueComments)
		}
		if trig.IssueURL != "https://github.example/o/n/issues/42" {
			t.Errorf("trigger.IssueURL = %q, want the fetched html_url", trig.IssueURL)
		}
	})

	t.Run("gitlab", func(t *testing.T) {
		fake, resolver := newGitLabIssueForge(t)
		fake.issueBody = `{"iid":42,"title":"","description":"","state":"opened","web_url":"https://gitlab.example/grp/sub/proj/-/issues/42"}`
		fake.notesBody = `[{"id":1,"body":"gitlab note","system":false,"created_at":"2026-09-01T00:00:00Z","author":{"username":"glalice"}}]`
		h := newIssueContextHarness(t, resolver)
		h.seed(t, gitlabRun(), run.StageTypeImplement)

		var trig prompt.Trigger
		if reason := h.s.fillIssueContext(context.Background(), h.gh, h.rr.runRow, 42, &trig); reason != issueContextReasonFetchedContextEmpty {
			t.Errorf("reason = %q, want %q", reason, issueContextReasonFetchedContextEmpty)
		}
		if len(trig.IssueComments) != 1 || trig.IssueComments[0].Author != "glalice" || trig.IssueComments[0].Body != "gitlab note" {
			t.Errorf("comments = %+v, want one glalice/gitlab note comment", trig.IssueComments)
		}
		if trig.IssueURL != "https://gitlab.example/grp/sub/proj/-/issues/42" {
			t.Errorf("trigger.IssueURL = %q, want the fetched web_url", trig.IssueURL)
		}
	})
}

// TestIssueContextURL_CachedNoURL_RepoUnparseable_NoURLDerived is the
// sibling low concern: a cached IssueContext with a title/body but NO URL,
// on a github-family run whose Repo cannot be split, must fall through
// issueContextURL's format-string rung to empty — one WARN naming the parse
// failure, no fabricated URL line, and (since the cached branch already
// resolved title/body) zero issue_context_unresolved rows/WARNs. The
// issueGetter must never be consulted: the cached branch short-circuits
// before any fetch.
func TestIssueContextURL_CachedNoURL_RepoUnparseable_NoURLDerived(t *testing.T) {
	h := newIssueContextHarness(t, func(id string) (forge.Forge, error) {
		t.Errorf("resolver must not be consulted on the cached branch (asked for %q)", id)
		return nil, errors.New("unreachable")
	})
	row := &run.Run{Repo: "not-a-repo"}
	row.IssueContext = &run.IssueContext{Number: 42, Title: "Cached title", Body: "Cached body"}
	runID, stageID, priv := h.seed(t, row, run.StageTypeImplement)

	got := h.promptOK(t, runID, stageID, priv)
	if !strings.Contains(got, "Cached title") {
		t.Errorf("prompt must render the cached title:\n%s", got)
	}
	if strings.Contains(got, "URL: ") {
		t.Errorf("prompt must render NO URL line when Repo cannot be parsed:\n%s", got)
	}
	if strings.Contains(got, "https://github.com/") {
		t.Errorf("prompt fabricated a github.com URL despite an unparseable Repo:\n%s", got)
	}
	if rows := h.unresolvedRows(t); len(rows) != 0 {
		t.Errorf("resolved cached context wrote %d issue_context_unresolved rows, want 0: %v", len(rows), rows)
	}
	if n := h.unresolvedWarns(); n != 0 {
		t.Errorf("resolved cached context logged %d issue_context_unresolved WARNs, want 0:\n%s", n, h.logs.String())
	}
	if got := strings.Count(h.logs.String(), "parse repo failed; no issue URL derived"); got != 1 {
		t.Errorf("logged %d 'parse repo failed; no issue URL derived' WARNs, want exactly 1:\n%s", got, h.logs.String())
	}
	if h.gh.called {
		t.Error("issueGetter must not be called on the cached branch")
	}
}

// TestGetStagePrompt_CachedIssueContext_NoComments guards the
// regression case: a cached IssueContext with no comments still
// renders the body-only plan prompt unchanged — no comments section.
func TestGetStagePrompt_CachedIssueContext_NoComments(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		IssueContext: &run.IssueContext{
			Number: 42,
			Title:  "Cached title",
			Body:   "Cached body.",
			URL:    "https://github.com/kuhlman-labs/example/issues/42",
		},
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if contains(resp.Prompt, "### Issue comments") {
		t.Errorf("no comments section expected when IssueContext has no comments:\n%s", resp.Prompt)
	}
	if !contains(resp.Prompt, "Cached body.") {
		t.Errorf("body-only prompt should still render the body:\n%s", resp.Prompt)
	}
}

// TestGetStagePrompt_WebhookFetchedComments_MappedIntoTrigger is the
// #621 headline check: a webhook-triggered run (InstallationID set, no
// cached IssueContext) fetches the issue comment thread via branch 2
// and renders it in the plan-stage prompt. It also proves the shared
// writeIssueComments bot-filter applies on this path — a [bot]-authored
// comment is dropped — exercising fetch -> server mapping -> render end
// to end.
func TestGetStagePrompt_WebhookFetchedComments_MappedIntoTrigger(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	var installation int64 = 555
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		InstallationID:  &installation,
		// No IssueContext — forces branch 2 (webhook fetch).
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "Body text", State: "open"}
	gh.comments = []githubclient.FetchedIssueComment{
		{Author: "alice", Body: "Comment-borne refinement.", CreatedAt: "2026-05-01T10:00:00Z"},
		{Author: "github-actions[bot]", Body: "CI failed on main.", CreatedAt: "2026-05-01T11:00:00Z"},
	}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if !gh.commentsCalled {
		t.Fatalf("ListIssueComments should be called on the webhook branch")
	}
	if gh.commentsGotInst != installation || gh.commentsGotNum != 42 ||
		gh.commentsGotRepo != (githubclient.RepoRef{Owner: "kuhlman-labs", Name: "example"}) {
		t.Errorf("ListIssueComments args = inst %d repo %+v num %d",
			gh.commentsGotInst, gh.commentsGotRepo, gh.commentsGotNum)
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !contains(resp.Prompt, "### Issue comments") {
		t.Errorf("prompt missing comments section:\n%s", resp.Prompt)
	}
	if !contains(resp.Prompt, "Comment-borne refinement.") || !contains(resp.Prompt, "@alice") {
		t.Errorf("prompt missing human comment:\n%s", resp.Prompt)
	}
	if contains(resp.Prompt, "CI failed on main.") || contains(resp.Prompt, "github-actions[bot]") {
		t.Errorf("bot-authored comment should be filtered on the webhook path:\n%s", resp.Prompt)
	}
}

// TestGetStagePrompt_WebhookCommentsFetchError_DegradesToBody confirms a
// ListIssueComments failure on the webhook path is best-effort: the
// prompt still returns 200 with title+body and no comments section.
func TestGetStagePrompt_WebhookCommentsFetchError_DegradesToBody(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	var installation int64 = 555
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		InstallationID:  &installation,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "Body text", State: "open"}
	gh.commentsErr = errors.New("boom")

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !contains(resp.Prompt, "Body text") {
		t.Errorf("title+body should still render on comment-fetch failure:\n%s", resp.Prompt)
	}
	if contains(resp.Prompt, "### Issue comments") {
		t.Errorf("no comments section expected when the fetch failed:\n%s", resp.Prompt)
	}
}

func TestGetStagePrompt_UnsupportedStageType(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{ID: runID, Repo: "x/y"}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageType("review")}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want 501:\n%s", w.Code, w.Body.String())
	}
}

func TestGetStagePrompt_StageNotFound(t *testing.T) {
	s, _, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestGetStagePrompt_SignatureMissing(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	rr.runRow = &run.Run{ID: runID, Repo: "x/y"}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	w := promptRequest(t, s, runID, stageID, nil, "")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestGetStagePrompt_SignatureBadHex(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	rr.runRow = &run.Run{ID: runID, Repo: "x/y"}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	w := promptRequest(t, s, runID, stageID, nil, "not-hex")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestGetStagePrompt_SignatureWrongKey(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	otherRunID := uuid.New()
	stageID := uuid.New()
	// Issue a key for a DIFFERENT run; sign with that.
	otherPriv, _ := sf.issue(t, otherRunID)
	// But also issue one for the real run so the lookup hits a key
	// (otherwise we'd test ErrNotFound, not ErrSignatureInvalid).
	_, _ = sf.issue(t, runID)
	rr.runRow = &run.Run{ID: runID, Repo: "x/y"}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	sig := ed25519.Sign(otherPriv, PromptCanonicalMessage(stageID))
	w := promptRequest(t, s, runID, stageID, nil, hex.EncodeToString(sig))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestGetStagePrompt_BadStageUUID(t *testing.T) {
	s, _, _, _ := newPromptServer(t)
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/not-a-uuid/prompt", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestGetStagePrompt_Unconfigured(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	req := httptest.NewRequest(http.MethodGet,
		"/v0/stages/"+uuid.New().String()+"/prompt", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// TestGetStagePrompt_Unconfigured_RemainingPreconditions pins the gate
// conditions that SURVIVE E45.45 / #3461's removal of the `github == nil`
// leg: /prompt still 503s when SigningRepo or RunRepo is nil (message no
// longer naming GitHub), /prompt-render still 503s when RunRepo is nil, and
// — the control proving the gate itself no longer fires — neither endpoint
// 503s when SigningRepo and RunRepo are BOTH set and only GitHub is nil.
func TestGetStagePrompt_Unconfigured_RemainingPreconditions(t *testing.T) {
	assertPromptUnconfigured := func(t *testing.T, w *httptest.ResponseRecorder, route string) {
		t.Helper()
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s status = %d, want 503:\n%s", route, w.Code, w.Body.String())
		}
		var env errorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s decode: %v", route, err)
		}
		if env.Error.Code != "prompt_unconfigured" {
			t.Errorf("%s code = %q, want prompt_unconfigured", route, env.Error.Code)
		}
		if strings.Contains(env.Error.Message, "GitHub") {
			t.Errorf("%s message must not mention GitHub: %q", route, env.Error.Message)
		}
	}

	t.Run("signing_nil_run_set", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: newPromptRunRepo()})
		req := httptest.NewRequest(http.MethodGet,
			"/v0/stages/"+uuid.New().String()+"/prompt", nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		assertPromptUnconfigured(t, w, "/prompt")
	})

	t.Run("run_nil_signing_set", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", SigningRepo: newSigningFake()})
		stageID := uuid.New()

		req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt", nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		assertPromptUnconfigured(t, w, "/prompt")

		reqR := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
		wR := httptest.NewRecorder()
		s.Handler().ServeHTTP(wR, reqR)
		assertPromptUnconfigured(t, wR, "/prompt-render")
	})

	t.Run("signing_and_run_set_github_nil_gate_does_not_fire", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: newPromptRunRepo(), SigningRepo: newSigningFake()})
		// No stage seeded: the point is only that the gate itself doesn't
		// fire on a nil GitHub client. Any status other than 503
		// prompt_unconfigured is acceptable here.
		stageID := uuid.New()

		req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt", nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code == http.StatusServiceUnavailable {
			t.Errorf("/prompt status = 503 with signing+run configured and GitHub nil; gate must not fire:\n%s", w.Body.String())
		}

		reqR := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
		wR := httptest.NewRecorder()
		s.Handler().ServeHTTP(wR, reqR)
		if wR.Code == http.StatusServiceUnavailable {
			t.Errorf("/prompt-render status = 503 with run configured and GitHub nil; gate must not fire:\n%s", wR.Body.String())
		}
	})
}

func TestParseIssueRef(t *testing.T) {
	cases := []struct {
		in     string
		want   int
		wantOK bool
	}{
		{"issue:42", 42, true},
		{"issue:0", 0, false},
		{"issue:-1", 0, false},
		{"pr:42", 0, false},
		{"42", 0, false},
		{"issue:", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got, ok := parseIssueRef(c.in)
			if got != c.want || ok != c.wantOK {
				t.Errorf("got (%d, %v), want (%d, %v)", got, ok, c.want, c.wantOK)
			}
		})
	}
}

func TestParseRepoOwnerName(t *testing.T) {
	r, err := parseRepoOwnerName("owner/name")
	if err != nil {
		t.Errorf("err = %v", err)
	}
	if r.Owner != "owner" || r.Name != "name" {
		t.Errorf("got %+v", r)
	}
	if _, err := parseRepoOwnerName("nope"); err == nil {
		t.Error("expected error for missing slash")
	}
	if _, err := parseRepoOwnerName("/x"); err == nil {
		t.Error("expected error for empty owner")
	}
	if _, err := parseRepoOwnerName("x/"); err == nil {
		t.Error("expected error for empty name")
	}
	if _, err := parseRepoOwnerName("a/b/c"); err == nil {
		t.Error("expected error for multi-slash")
	}
}

func contains(s, substr string) bool {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// TestGetStagePromptRender_HappyPath_NoSignatureRequired confirms the
// SPA-side endpoint constructs the same prompt as the runner's path
// without requiring X-Fishhawk-Signature (#215). Auth tracks the
// existing stage/audit reads — no header check at the handler level.
func TestGetStagePromptRender_HappyPath_NoSignatureRequired(t *testing.T) {
	s, rr, _, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "Body text", State: "open"}

	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", stageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StageType != "implement" {
		t.Errorf("StageType = %q", resp.StageType)
	}
	// Implement-stage prompt links the issue (#244): title + URL
	// appear, but the body is dropped — the agent is told to fetch.
	for _, want := range []string{
		"Add foo",
		"Triggering issue: #42 · Add foo",
		"https://github.com/kuhlman-labs/example/issues/42",
		"Fetch the issue body via your GitHub tooling",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, resp.Prompt)
		}
	}
	if strings.Contains(resp.Prompt, "Body text") {
		t.Errorf("implement prompt should not include the issue body verbatim:\n%s", resp.Prompt)
	}
}

// TestGetStagePromptRender_MatchesSignatureAuthedPath asserts both
// endpoints produce byte-identical prompts for the same stage —
// they have to, because the audit story depends on the SPA showing
// the same text the runner saw.
func TestGetStagePromptRender_MatchesSignatureAuthedPath(t *testing.T) {
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      &triggerRef,
		InstallationID:  &installation,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
	gh.issue = &githubclient.Issue{Number: 42, Title: "T", Body: "B", State: "open"}

	signed := promptRequest(t, s, runID, stageID, priv, "")
	if signed.Code != http.StatusOK {
		t.Fatalf("signed status = %d", signed.Code)
	}
	rendered := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", stageID), nil)
	rw := httptest.NewRecorder()
	s.Handler().ServeHTTP(rw, rendered)
	if rw.Code != http.StatusOK {
		t.Fatalf("rendered status = %d", rw.Code)
	}

	var signedBody, renderedBody promptResponse
	_ = json.Unmarshal(signed.Body.Bytes(), &signedBody)
	_ = json.Unmarshal(rw.Body.Bytes(), &renderedBody)
	if signedBody.Prompt != renderedBody.Prompt {
		t.Errorf("prompt diverged between signed + rendered paths:\nsigned:\n%s\n---\nrendered:\n%s",
			signedBody.Prompt, renderedBody.Prompt)
	}
	if signedBody.PromptHash != renderedBody.PromptHash {
		t.Errorf("hash diverged: %q vs %q", signedBody.PromptHash, renderedBody.PromptHash)
	}
	// The fix-up wire flag (#784) is set in BOTH handlers; assert they stay
	// consistent so a change to one (runner-facing) handler that misses the
	// other (SPA render) is caught. The fixup=true path itself is covered by
	// TestGetStagePrompt_Implement_FixupConcerns_RenderedAndFolded on the
	// runner-facing handler; here both are false (plan stage, no fix-up entry),
	// which still guards against a structural divergence between the two.
	if signedBody.Fixup != renderedBody.Fixup || signedBody.FixupBranch != renderedBody.FixupBranch {
		t.Errorf("fix-up wire flag diverged: signed={%v,%q} rendered={%v,%q}",
			signedBody.Fixup, signedBody.FixupBranch, renderedBody.Fixup, renderedBody.FixupBranch)
	}
}

// planStageSpecYAML is a valid feature_change workflow spec with a
// workflow-level policy max_stage_runtime of 30m. No per-stage executor
// timeouts so both plan and implement resolve to the policy value.
const planStageSpecYAML30m = `version: "0.3"
workflows:
  feature_change:
    policy:
      max_stage_runtime: "30m"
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

// planStageSpecYAML45mImpl is the same workflow but the implement stage
// declares executor.timeout: "45m", which overrides the 30m workflow policy.
const planStageSpecYAML45mImpl = `version: "0.3"
workflows:
  feature_change:
    policy:
      max_stage_runtime: "30m"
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
          timeout: "45m"
        produces:
          - artifact: pull_request
`

// TestGetStagePrompt_PlanBudget_WorkflowPolicy exercises the three-level
// timeout precedence (stage executor > workflow policy > 15m default)
// through the full server path for a plan-stage prompt. Each case asserts
// on the "implement stage N minutes" text rendered into the prompt body.
func TestGetStagePrompt_PlanBudget_WorkflowPolicy(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "x/y",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
		WorkflowSpec:  []byte(planStageSpecYAML30m),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Prompt, "implement stage 30 minutes") {
		t.Errorf("prompt missing 'implement stage 30 minutes' (workflow policy):\n%s", resp.Prompt)
	}
}

func TestGetStagePrompt_PlanBudget_StageExecutorOverridesPolicy(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "x/y",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
		WorkflowSpec:  []byte(planStageSpecYAML45mImpl),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Prompt, "implement stage 45 minutes") {
		t.Errorf("prompt missing 'implement stage 45 minutes' (stage executor override):\n%s", resp.Prompt)
	}
}

func TestGetStagePrompt_PlanBudget_NilSpecFallsBackTo15m(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()

	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "x/y",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   run.TriggerCLI,
		WorkflowSpec:    nil,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Prompt, "implement stage 15 minutes") {
		t.Errorf("prompt missing 'implement stage 15 minutes' (nil spec default):\n%s", resp.Prompt)
	}
}

func TestGetStagePromptRender_StageNotFound(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	rr.stageErr = run.ErrNotFound
	req := httptest.NewRequest(http.MethodGet,
		"/v0/stages/"+uuid.New().String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestGetStagePromptRender_BadStageUUID(t *testing.T) {
	s, _, _, _ := newPromptServer(t)
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/not-a-uuid/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestGetStagePromptRender_Unconfigured(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	req := httptest.NewRequest(http.MethodGet,
		"/v0/stages/"+uuid.New().String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestGetStagePrompt_DecomposedFromRunID_Present(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	parentRunID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	sliceIdx := 2
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "x/y",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerCLI,
		DecomposedFrom: &parentRunID,
		SliceIndex:     &sliceIdx,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.DecomposedFromRunID != parentRunID.String() {
		t.Errorf("DecomposedFromRunID = %q, want %q", resp.DecomposedFromRunID, parentRunID.String())
	}
	// The persisted slice_index is surfaced so the runner can route the
	// child onto fishhawk/run-<parent>/slice-<n> (E24.1 / #1141).
	if resp.SliceIndex != 2 {
		t.Errorf("SliceIndex = %d, want 2", resp.SliceIndex)
	}
}

// TestGetStagePrompt_SliceIndex_Zero_ForSliceZeroChild covers the
// omitempty-drops-0 case: a decomposed child at slice 0 carries a non-nil
// *0 SliceIndex on the row; the response field is dropped on the wire by
// omitempty but the runner reads it as the zero value — the correct value
// for slice 0 (it only reads slice_index when decomposed_from_run_id is set).
func TestGetStagePrompt_SliceIndex_Zero_ForSliceZeroChild(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	parentRunID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	zero := 0
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "x/y",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerCLI,
		DecomposedFrom: &parentRunID,
		SliceIndex:     &zero,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "slice_index") {
		t.Errorf("response body unexpectedly carries slice_index for slice 0 (omitempty should drop it):\n%s", w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.SliceIndex != 0 {
		t.Errorf("SliceIndex = %d, want 0", resp.SliceIndex)
	}
}

func TestGetStagePrompt_DecomposedFromRunID_Absent_ForStandaloneRun(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "x/y",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
		// DecomposedFrom nil → standalone run
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.DecomposedFromRunID != "" {
		t.Errorf("DecomposedFromRunID = %q, want empty for standalone run", resp.DecomposedFromRunID)
	}
	// A standalone run has nil SliceIndex; the field is omitted on the wire
	// and decodes to 0 (the runner never reads it without decomposed_from).
	if strings.Contains(w.Body.String(), "slice_index") {
		t.Errorf("response body unexpectedly carries slice_index for standalone run:\n%s", w.Body.String())
	}
	if resp.SliceIndex != 0 {
		t.Errorf("SliceIndex = %d, want 0 for standalone run", resp.SliceIndex)
	}
}

// TestGetStagePrompt_StateGuard_* cover the 409 state guard on the
// runner-facing prompt endpoint. One test per non-runnable state, plus
// three no-regression checks for the runnable states.
func TestGetStagePrompt_StateGuard_AwaitingApproval(t *testing.T) {
	testPromptStateGuard(t, run.StageStateAwaitingApproval, http.StatusConflict)
}

func TestGetStagePrompt_StateGuard_AwaitingChildren(t *testing.T) {
	testPromptStateGuard(t, run.StageStateAwaitingChildren, http.StatusConflict)
}

func TestGetStagePrompt_StateGuard_Succeeded(t *testing.T) {
	testPromptStateGuard(t, run.StageStateSucceeded, http.StatusConflict)
}

func TestGetStagePrompt_StateGuard_Failed(t *testing.T) {
	testPromptStateGuard(t, run.StageStateFailed, http.StatusConflict)
}

func TestGetStagePrompt_StateGuard_Cancelled(t *testing.T) {
	testPromptStateGuard(t, run.StageStateCancelled, http.StatusConflict)
}

// A merge-superseded stage is terminal (#3083): the merge made it unreachable,
// so the runner-facing prompt endpoint must refuse it exactly as it refuses a
// succeeded/failed/cancelled stage. Without the guard arm the endpoint would
// hand a prompt to a stage that can never run, and the 409's current_state
// detail is what tells the caller which terminal fact it hit.
func TestGetStagePrompt_StateGuard_Superseded(t *testing.T) {
	testPromptStateGuard(t, run.StageStateSuperseded, http.StatusConflict)
}

func TestGetStagePrompt_StateGuard_Pending_Passes(t *testing.T) {
	testPromptStateGuard(t, run.StageStatePending, http.StatusOK)
}

func TestGetStagePrompt_StateGuard_Dispatched_Passes(t *testing.T) {
	testPromptStateGuard(t, run.StageStateDispatched, http.StatusOK)
}

func TestGetStagePrompt_StateGuard_Running_Passes(t *testing.T) {
	testPromptStateGuard(t, run.StageStateRunning, http.StatusOK)
}

func testPromptStateGuard(t *testing.T, state run.StageState, wantStatus int) {
	t.Helper()
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{ID: runID, Repo: "x/y", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement, State: state}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != wantStatus {
		t.Fatalf("status = %d, want %d:\n%s", w.Code, wantStatus, w.Body.String())
	}
	if wantStatus == http.StatusConflict {
		var env errorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if env.Error.Code != "stage_not_runnable" {
			t.Errorf("error.code = %q, want stage_not_runnable", env.Error.Code)
		}
		if env.Error.Details["current_state"] != string(state) {
			t.Errorf("current_state = %v, want %q", env.Error.Details["current_state"], string(state))
		}
		if env.Error.Details["stage_id"] != stageID.String() {
			t.Errorf("stage_id = %v, want %q", env.Error.Details["stage_id"], stageID.String())
		}
	}
}

// TestGetStagePromptRender_StateGuard_* cover the 409 state guard on
// the SPA-facing prompt-render endpoint.
func TestGetStagePromptRender_StateGuard_AwaitingApproval(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateAwaitingApproval, http.StatusConflict)
}

func TestGetStagePromptRender_StateGuard_AwaitingChildren(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateAwaitingChildren, http.StatusConflict)
}

func TestGetStagePromptRender_StateGuard_Succeeded(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateSucceeded, http.StatusConflict)
}

func TestGetStagePromptRender_StateGuard_Failed(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateFailed, http.StatusConflict)
}

func TestGetStagePromptRender_StateGuard_Cancelled(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateCancelled, http.StatusConflict)
}

// The SPA-facing render endpoint carries its OWN copy of the state guard
// (prompt.go has two switches, not one shared helper), so the superseded arm
// needs its own assertion here — editing only one switch is invisible to the
// compiler (#3083).
func TestGetStagePromptRender_StateGuard_Superseded(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateSuperseded, http.StatusConflict)
}

func TestGetStagePromptRender_StateGuard_Pending_Passes(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStatePending, http.StatusOK)
}

func TestGetStagePromptRender_StateGuard_Dispatched_Passes(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateDispatched, http.StatusOK)
}

func TestGetStagePromptRender_StateGuard_Running_Passes(t *testing.T) {
	testPromptRenderStateGuard(t, run.StageStateRunning, http.StatusOK)
}

func testPromptRenderStateGuard(t *testing.T, state run.StageState, wantStatus int) {
	t.Helper()
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()

	rr.runRow = &run.Run{ID: runID, Repo: "x/y", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement, State: state}

	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)

	if w.Code != wantStatus {
		t.Fatalf("status = %d, want %d:\n%s", w.Code, wantStatus, w.Body.String())
	}
	if wantStatus == http.StatusConflict {
		var env errorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if env.Error.Code != "stage_not_runnable" {
			t.Errorf("error.code = %q, want stage_not_runnable", env.Error.Code)
		}
		if env.Error.Details["current_state"] != string(state) {
			t.Errorf("current_state = %v, want %q", env.Error.Details["current_state"], string(state))
		}
		if env.Error.Details["stage_id"] != stageID.String() {
			t.Errorf("stage_id = %v, want %q", env.Error.Details["stage_id"], stageID.String())
		}
	}
}

func TestGetStagePromptRender_DecomposedFromRunID_Present(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	parentRunID := uuid.New()
	stageID := uuid.New()

	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "x/y",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerCLI,
		DecomposedFrom: &parentRunID,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.DecomposedFromRunID != parentRunID.String() {
		t.Errorf("DecomposedFromRunID = %q, want %q", resp.DecomposedFromRunID, parentRunID.String())
	}
}

// specWithVerifyYAML is a minimal feature_change spec where the implement
// stage declares executor.verify.command, .timeout, and .max_iterations.
const specWithVerifyYAML = `version: "0.3"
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
          verify:
            command: "scripts/test"
            timeout: "5m"
            max_iterations: 3
        produces:
          - artifact: pull_request
`

// TestGetStagePrompt_VerifyConfig_Present confirms that when the workflow
// spec declares executor.verify, the prompt response carries verify_command
// and verify_timeout_seconds.
func TestGetStagePrompt_VerifyConfig_Present(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "x/y",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
		WorkflowSpec:  []byte(specWithVerifyYAML),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.VerifyCommand != "scripts/test" {
		t.Errorf("VerifyCommand = %q, want %q", resp.VerifyCommand, "scripts/test")
	}
	if resp.VerifyTimeoutSeconds != 300 {
		t.Errorf("VerifyTimeoutSeconds = %d, want 300 (5m)", resp.VerifyTimeoutSeconds)
	}
	if resp.VerifyMaxIterations != 3 {
		t.Errorf("VerifyMaxIterations = %d, want 3", resp.VerifyMaxIterations)
	}
}

// TestGetStagePrompt_VerifyMaxIterations_SignedEndpoint confirms the
// signed GET /v0/stages/{id}/prompt endpoint serves verify_max_iterations
// from executor.verify.max_iterations, mirroring the prompt-render path.
func TestGetStagePrompt_VerifyMaxIterations_SignedEndpoint(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "x/y",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
		WorkflowSpec:  []byte(specWithVerifyYAML),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.VerifyMaxIterations != 3 {
		t.Errorf("VerifyMaxIterations = %d, want 3", resp.VerifyMaxIterations)
	}
}

// TestGetStagePrompt_VerifyConfig_Absent confirms that when the workflow
// spec declares no executor.verify block, both verify fields are omitted
// from the JSON response (omitempty).
func TestGetStagePrompt_VerifyConfig_Absent(t *testing.T) {
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "x/y",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
		WorkflowSpec:  []byte(planStageSpecYAML30m),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// Assert on the raw JSON bytes so omitempty behaviour is visible.
	body := w.Body.String()
	if strings.Contains(body, "verify_command") {
		t.Errorf("response JSON should not contain verify_command when spec has none:\n%s", body)
	}
	if strings.Contains(body, "verify_timeout_seconds") {
		t.Errorf("response JSON should not contain verify_timeout_seconds when spec has none:\n%s", body)
	}
}

// --- loadPriorRejectionFeedback unit tests ---

// feedbackRunRepo wraps promptRunRepo to supply canned ListRuns results.
type feedbackRunRepo struct {
	*promptRunRepo
	listResult []*run.Run
	listErr    error
}

func (r *feedbackRunRepo) ListRuns(_ context.Context, _ run.ListRunsFilter) ([]*run.Run, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.listResult, nil
}

// feedbackAuditRepo is a minimal audit.Repository for loadPriorRejectionFeedback tests.
type feedbackAuditRepo struct {
	byRunID map[uuid.UUID][]*audit.Entry
	listErr error
	// mu/appended capture AppendChained calls so a test can assert on entries
	// the handler WRITES (e.g. the #2737 fixup_report_obligations_declared
	// anchor), not only on what it reads.
	mu       sync.Mutex
	appended []audit.ChainAppendParams
}

// appendedByCategory returns the captured appends of one category.
func (f *feedbackAuditRepo) appendedByCategory(category string) []audit.ChainAppendParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, p := range f.appended {
		if p.Category == category {
			out = append(out, p)
		}
	}
	return out
}

func (f *feedbackAuditRepo) Append(_ context.Context, _ audit.AppendParams) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (f *feedbackAuditRepo) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	f.mu.Lock()
	f.appended = append(f.appended, p)
	f.mu.Unlock()
	rid := p.RunID
	return &audit.Entry{ID: uuid.New(), RunID: &rid}, nil
}
func (f *feedbackAuditRepo) AppendGlobalChained(_ context.Context, _ audit.GlobalChainAppendParams) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (f *feedbackAuditRepo) Get(_ context.Context, _ uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (f *feedbackAuditRepo) ListForRun(_ context.Context, _ uuid.UUID) ([]*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (f *feedbackAuditRepo) ListGlobal(_ context.Context) ([]*audit.Entry, error) {
	return nil, nil
}

func (f *feedbackAuditRepo) ListGlobalByAccount(_ context.Context, _ *uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (f *feedbackAuditRepo) LastForRun(_ context.Context, _ uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (f *feedbackAuditRepo) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	// Honour the category filter so callers that query the wrong constant
	// (e.g. a typo in CategoryStageFixupTriggered) see nothing — otherwise
	// the resolver tests would pass without pinning the constant.
	var out []*audit.Entry
	for _, e := range f.byRunID[runID] {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}
func (f *feedbackAuditRepo) ListAll(_ context.Context, _ audit.ListAllParams) ([]*audit.Entry, error) {
	return nil, nil
}
func (f *feedbackAuditRepo) ChainsByParent(_ context.Context, _ uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return nil, nil
}

// storingAuditRepo is an audit.Repository fake whose AppendChained actually
// PERSISTS the entry — preserving Category and Payload, keyed by RunID — into
// the embedded feedbackAuditRepo's byRunID, so a single in-process test can
// round-trip the approval-audit WRITE (handleSubmitApproval -> writeApprovalAudit
// -> AppendChained) through the implement prompt-fetch READ (handleGetStagePrompt
// -> loadApprovalAddScopeFiles -> ListForRunByCategory). feedbackAuditRepo's
// AppendChained is a no-op that discards the write — which is exactly why the
// existing fold test (TestGetStagePrompt_Implement_AddScopeFilesFoldedIntoScope)
// hand-seeds the read side and so cannot reproduce the #1351
// approve->dispatch->first-fetch seam. This fake closes that gap. The
// category-filtering ListForRunByCategory reader and every other interface method
// are inherited from feedbackAuditRepo.
type storingAuditRepo struct {
	*feedbackAuditRepo
	// appendErr fails AppendChained alone, leaving every read intact (listErr
	// fails both), so a fixture can isolate an append failure from the
	// implement prompt's fail-closed remove_scope_files read (#6192).
	appendErr error
}

func newStoringAuditRepo() *storingAuditRepo {
	return &storingAuditRepo{feedbackAuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{}}}
}

// AppendChained persists the entry so a later ListForRunByCategory on the same
// fake returns it. This is the only override; every other audit.Repository
// method is the embedded feedbackAuditRepo's.
func (a *storingAuditRepo) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if a.appendErr != nil {
		return nil, a.appendErr
	}
	if a.listErr != nil {
		return nil, a.listErr
	}
	rid := p.RunID
	e := &audit.Entry{ID: uuid.New(), RunID: &rid, Category: p.Category, Payload: p.Payload}
	a.byRunID[p.RunID] = append(a.byRunID[p.RunID], e)
	return e, nil
}

func newFeedbackServer(t *testing.T, runs []*run.Run, auditByRun map[uuid.UUID][]*audit.Entry) *Server {
	t.Helper()
	rr := &feedbackRunRepo{
		promptRunRepo: newPromptRunRepo(),
		listResult:    runs,
	}
	ar := &feedbackAuditRepo{byRunID: auditByRun}
	return New(Config{
		Addr:      "127.0.0.1:0",
		RunRepo:   rr,
		AuditRepo: ar,
	})
}

func makeRejectionEntry(runID uuid.UUID, comment string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision":          "reject",
		"rejection_comment": comment,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

func makeApproveEntry(runID uuid.UUID) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{"decision": "approve"})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

func TestLoadPriorRejectionFeedback_NoPriorRuns_ReturnsNil(t *testing.T) {
	s := newFeedbackServer(t, nil, nil)
	got, gotID := s.loadPriorRejectionFeedback(context.Background(), "x/y", "issue:42", uuid.New())
	if got != nil {
		t.Errorf("got %q, want nil (no prior runs)", *got)
	}
	if gotID != uuid.Nil {
		t.Errorf("gotID = %s, want uuid.Nil (no prior runs)", gotID)
	}
}

func TestLoadPriorRejectionFeedback_PriorRunNoRejection_ReturnsNil(t *testing.T) {
	priorID := uuid.New()
	currentID := uuid.New()
	s := newFeedbackServer(t,
		[]*run.Run{{ID: priorID}},
		map[uuid.UUID][]*audit.Entry{priorID: {makeApproveEntry(priorID)}},
	)
	got, gotID := s.loadPriorRejectionFeedback(context.Background(), "x/y", "issue:42", currentID)
	if got != nil {
		t.Errorf("got %q, want nil (no rejection in prior run)", *got)
	}
	if gotID != uuid.Nil {
		t.Errorf("gotID = %s, want uuid.Nil (no rejection in prior run)", gotID)
	}
}

func TestLoadPriorRejectionFeedback_PriorRunRejectionEmptyComment_ReturnsNil(t *testing.T) {
	priorID := uuid.New()
	currentID := uuid.New()
	payload, _ := json.Marshal(map[string]any{"decision": "reject", "rejection_comment": ""})
	rid := priorID
	s := newFeedbackServer(t,
		[]*run.Run{{ID: priorID}},
		map[uuid.UUID][]*audit.Entry{priorID: {{ID: uuid.New(), RunID: &rid, Payload: payload}}},
	)
	got, gotID := s.loadPriorRejectionFeedback(context.Background(), "x/y", "issue:42", currentID)
	if got != nil {
		t.Errorf("got %q, want nil (rejection with empty comment)", *got)
	}
	if gotID != uuid.Nil {
		t.Errorf("gotID = %s, want uuid.Nil (empty comment)", gotID)
	}
}

func TestLoadPriorRejectionFeedback_PriorRunRejectionNonEmptyComment_ReturnsComment(t *testing.T) {
	priorID := uuid.New()
	currentID := uuid.New()
	s := newFeedbackServer(t,
		[]*run.Run{{ID: priorID}},
		map[uuid.UUID][]*audit.Entry{priorID: {makeRejectionEntry(priorID, "plan is too vague")}},
	)
	got, gotID := s.loadPriorRejectionFeedback(context.Background(), "x/y", "issue:42", currentID)
	if got == nil {
		t.Fatal("got nil, want comment")
	}
	if *got != "plan is too vague" {
		t.Errorf("got %q, want 'plan is too vague'", *got)
	}
	// #2680: the loader also reports WHICH prior run supplied the comment so
	// the render layer can build a concrete retrieval pointer.
	if gotID != priorID {
		t.Errorf("gotID = %s, want the rejecting run %s", gotID, priorID)
	}
}

func TestLoadPriorRejectionFeedback_CurrentRunIDExcluded(t *testing.T) {
	currentID := uuid.New()
	// The only run in the list is the current one — must be skipped.
	s := newFeedbackServer(t,
		[]*run.Run{{ID: currentID}},
		map[uuid.UUID][]*audit.Entry{currentID: {makeRejectionEntry(currentID, "do not return this")}},
	)
	got, gotID := s.loadPriorRejectionFeedback(context.Background(), "x/y", "issue:42", currentID)
	if got != nil {
		t.Errorf("got %q, want nil (current run should be excluded)", *got)
	}
	if gotID != uuid.Nil {
		t.Errorf("gotID = %s, want uuid.Nil (current run excluded)", gotID)
	}
}

func TestLoadPriorRejectionFeedback_ListRunsError_ReturnsNil(t *testing.T) {
	// The ListRuns error path (best-effort) must yield (nil, uuid.Nil).
	rr := &feedbackRunRepo{
		promptRunRepo: newPromptRunRepo(),
		listErr:       errors.New("boom"),
	}
	ar := &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{}}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: ar})
	got, gotID := s.loadPriorRejectionFeedback(context.Background(), "x/y", "issue:42", uuid.New())
	if got != nil {
		t.Errorf("got %q, want nil (ListRuns error)", *got)
	}
	if gotID != uuid.Nil {
		t.Errorf("gotID = %s, want uuid.Nil (ListRuns error)", gotID)
	}
}

// TestPromptHandler_PriorRejectionFeedback_OverCap_MarkerNamesPriorRun is the
// cross-boundary integration proof (#2680): an over-cap decision=reject
// approval_submitted entry on a PRIOR run sharing the current run's trigger_ref
// must, after crossing loader -> Trigger.PriorRejectionFeedbackRunID ->
// buildPlan, render into the plan prompt as an explicit ADR-077 elision marker
// that NAMES that prior run's id and the rejection_comment retrieval key — and
// the over-cap tail must NOT appear verbatim. Per-layer units cannot catch a
// loader that forgets to set the new Trigger field; deleting the run-id
// threading in loadPriorRejectionFeedback reddens this. The same assertion runs
// against the /prompt-render preview handler so the two prompt paths stay
// byte-identical.
func TestPromptHandler_PriorRejectionFeedback_OverCap_MarkerNamesPriorRun(t *testing.T) {
	priorID := uuid.New()
	currentID := uuid.New()
	stageID := uuid.New()
	triggerRef := "issue:2680"

	// Over-cap reason with a recognizable tail past the cap, seeded BY
	// CONSTRUCTION so a RED lands on the behavioral assertion, not fixture setup.
	const tail = "TAIL_MUST_BE_ELIDED"
	overCap := strings.Repeat("x", prompt.MaxRejectionFeedbackBytes+200) + tail

	rr := &feedbackRunRepo{
		promptRunRepo: newPromptRunRepo(),
		listResult:    []*run.Run{{ID: priorID, Repo: "kuhlman-labs/example", TriggerRef: &triggerRef}},
	}
	tr := triggerRef
	rr.runRow = &run.Run{
		ID:              currentID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   "manual",
		TriggerRef:      &tr,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: currentID, Type: run.StageTypePlan}

	ar := &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
		priorID: {makeRejectionEntry(priorID, overCap)},
	}}
	sf := newSigningFake()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: ar, SigningRepo: sf})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	priv, _ := sf.issue(t, currentID)

	assertMarker := func(t *testing.T, label, body string) {
		t.Helper()
		wants := []string{
			"### Prior plan-stage rejection feedback",
			"ELIDED",         // the elision marker fired
			"INCOMPLETE",     // it declares the text incomplete
			priorID.String(), // the retrieval pointer names the rejecting run
			"rejection_comment",
			"risks_and_assumptions", // planner instructed to declare the drop
		}
		for _, w := range wants {
			if !strings.Contains(body, w) {
				t.Errorf("%s prompt missing %q:\n%s", label, w, body)
			}
		}
		if strings.Contains(body, tail) {
			t.Errorf("%s prompt leaked the over-cap tail %q — it must be elided", label, tail)
		}
	}

	// Signed /prompt dispatch path.
	w := promptRequest(t, s, currentID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var signed promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &signed); err != nil {
		t.Fatalf("decode /prompt: %v", err)
	}
	assertMarker(t, "/prompt", signed.Prompt)

	// /prompt-render preview path — must stay byte-identical to the signed path.
	rw := promptRenderRequest(t, s, stageID)
	if rw.Code != http.StatusOK {
		t.Fatalf("/prompt-render status = %d, want 200:\n%s", rw.Code, rw.Body.String())
	}
	var rendered promptResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &rendered); err != nil {
		t.Fatalf("decode /prompt-render: %v", err)
	}
	assertMarker(t, "/prompt-render", rendered.Prompt)

	if signed.Prompt != rendered.Prompt {
		t.Errorf("signed and render-preview plan prompts diverged; the two paths must stay byte-identical")
	}
}

// --- loadPriorSchemaValidationError unit tests (#646) ---

func makeSchemaRetryEntry(runID uuid.UUID, validationErr string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"validation_error": validationErr,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "plan_schema_retry", RunID: &rid, Payload: payload}
}

func TestLoadPriorSchemaValidationError_NewestWins(t *testing.T) {
	runID := uuid.New()
	// Entries are returned ASC by ts; the newest (last) must win.
	s := newFeedbackServer(t, nil, map[uuid.UUID][]*audit.Entry{
		runID: {
			makeSchemaRetryEntry(runID, "first error"),
			makeSchemaRetryEntry(runID, "second error"),
		},
	})
	got := s.loadPriorSchemaValidationError(context.Background(), runID)
	if got == nil {
		t.Fatal("got nil, want newest validation_error")
	}
	if *got != "second error" {
		t.Errorf("got %q, want %q (newest entry wins)", *got, "second error")
	}
}

func TestLoadPriorSchemaValidationError_NoEntries_ReturnsNil(t *testing.T) {
	s := newFeedbackServer(t, nil, nil)
	if got := s.loadPriorSchemaValidationError(context.Background(), uuid.New()); got != nil {
		t.Errorf("got %q, want nil (no entries)", *got)
	}
}

func TestLoadPriorSchemaValidationError_ListError_ReturnsNil(t *testing.T) {
	rr := &feedbackRunRepo{promptRunRepo: newPromptRunRepo()}
	ar := &feedbackAuditRepo{listErr: errors.New("boom")}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: ar})
	if got := s.loadPriorSchemaValidationError(context.Background(), uuid.New()); got != nil {
		t.Errorf("got %q, want nil (list error degrades to nil)", *got)
	}
}

// --- loadScopeCarryForward unit tests (#2516) ---

// makeScopeRetryEntry builds a plan_scope_retry audit entry carrying the
// server-derived carry-forward set and the refusal's dropped paths.
func makeScopeRetryEntry(runID, stageID uuid.UUID, required, undeclared []string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"run_id":               runID.String(),
		"stage_id":             stageID.String(),
		"attempt":              1,
		"required_scope_files": required,
		"undeclared_removals":  undeclared,
	})
	rid, sid := runID, stageID
	return &audit.Entry{ID: uuid.New(), Category: categoryPlanScopeRetry, RunID: &rid, StageID: &sid, Payload: payload}
}

// newCarryForwardServer wires the three dependencies loadScopeCarryForward
// touches: an audit repo (the retry-entry channel), plus a run repo + artifact
// repo (the newest-plan-artifact fallback). artifactScope, when non-empty,
// seeds a plan artifact on the stage scoping exactly those paths.
func newCarryForwardServer(t *testing.T, runID, stageID uuid.UUID, entries []*audit.Entry, artifactScope []string) *Server {
	t.Helper()
	rr := newPromptRunRepo()
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: stageID, RunID: runID, Type: run.StageTypePlan}},
	}
	art := newFakeArtifactRepo()
	if len(artifactScope) > 0 {
		art = seedNarrowedPlanArtifact(t, stageID, artifactScope)
	}
	ar := &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: entries}}
	return New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: ar, ArtifactRepo: art})
}

// TestLoadScopeCarryForward_PrefersRetryEntryOverNewestArtifact is the
// COUNTERFACTUAL for the load-bearing resolution ORDER. Both channels are
// seeded: a plan_scope_retry entry naming the FULL base set, AND a newer
// (narrowed) plan artifact — which on a corrective re-dispatch is the REFUSED
// plan. Deleting the retry-entry-first branch returns the narrowed set,
// cementing the very drop the retry exists to undo.
func TestLoadScopeCarryForward_PrefersRetryEntryOverNewestArtifact(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	full := []string{"b/a.go", "b/b.go", "b/c.go"}
	s := newCarryForwardServer(t, runID, stageID,
		[]*audit.Entry{makeScopeRetryEntry(runID, stageID, full, []string{"b/c.go"})},
		[]string{"b/a.go", "b/b.go"}) // the REFUSED narrowed artifact

	got, restoration := s.loadScopeCarryForward(context.Background(), runID, stageID)
	if !reflect.DeepEqual(got, full) {
		t.Errorf("carry-forward = %v, want %v (the retry entry's set, not the refused artifact's)", got, full)
	}
	if restoration == nil {
		t.Fatal("restoration = nil, want the refusal notice")
	}
	if !reflect.DeepEqual(restoration.UndeclaredRemovals, []string{"b/c.go"}) {
		t.Errorf("UndeclaredRemovals = %v, want [b/c.go]", restoration.UndeclaredRemovals)
	}
}

// TestLoadScopeCarryForward_NewestRetryEntryWins: entries arrive ASC by ts, so
// the newest refusal's set must win over an older one.
func TestLoadScopeCarryForward_NewestRetryEntryWins(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s := newCarryForwardServer(t, runID, stageID, []*audit.Entry{
		makeScopeRetryEntry(runID, stageID, []string{"old/one.go"}, []string{"old/two.go"}),
		makeScopeRetryEntry(runID, stageID, []string{"new/one.go"}, []string{"new/two.go"}),
	}, nil)

	got, restoration := s.loadScopeCarryForward(context.Background(), runID, stageID)
	if !reflect.DeepEqual(got, []string{"new/one.go"}) {
		t.Errorf("carry-forward = %v, want [new/one.go] (newest entry wins)", got)
	}
	if restoration == nil || !reflect.DeepEqual(restoration.UndeclaredRemovals, []string{"new/two.go"}) {
		t.Errorf("restoration = %+v, want [new/two.go]", restoration)
	}
}

// TestLoadScopeCarryForward_ArtifactFallback: with NO retry entry (an ordinary
// revise that was never refused), the carry-forward set is derived from the
// newest plan artifact and there is no restoration notice.
func TestLoadScopeCarryForward_ArtifactFallback(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s := newCarryForwardServer(t, runID, stageID, nil, []string{"b/a.go", "b/b.go"})

	got, restoration := s.loadScopeCarryForward(context.Background(), runID, stageID)
	if !reflect.DeepEqual(got, []string{"b/a.go", "b/b.go"}) {
		t.Errorf("carry-forward = %v, want the artifact's scope union", got)
	}
	if restoration != nil {
		t.Errorf("restoration = %+v, want nil (no refusal was recorded)", restoration)
	}
}

// TestLoadScopeCarryForward_ForeignStageEntryIgnored: a plan_scope_retry entry
// belonging to a DIFFERENT stage must not be read as this stage's refusal —
// it falls through to the artifact derivation.
func TestLoadScopeCarryForward_ForeignStageEntryIgnored(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s := newCarryForwardServer(t, runID, stageID,
		[]*audit.Entry{makeScopeRetryEntry(runID, uuid.New(), []string{"other/one.go"}, []string{"other/two.go"})},
		[]string{"b/a.go"})

	got, restoration := s.loadScopeCarryForward(context.Background(), runID, stageID)
	if !reflect.DeepEqual(got, []string{"b/a.go"}) {
		t.Errorf("carry-forward = %v, want the artifact fallback [b/a.go]", got)
	}
	if restoration != nil {
		t.Errorf("restoration = %+v, want nil for a foreign stage's entry", restoration)
	}
}

// seedNarrowedPlanArtifact returns an artifact repo holding ONE plan artifact
// on the stage scoping exactly the given paths — on a corrective re-dispatch
// this stands in for the REFUSED narrowed plan, the artifact the carry-forward
// loader must never derive its set from.
func seedNarrowedPlanArtifact(t *testing.T, stageID uuid.UUID, paths []string) *fakeArtifactRepo {
	t.Helper()
	art := newFakeArtifactRepo()
	files := make([]any, 0, len(paths))
	for _, f := range paths {
		files = append(files, map[string]any{"path": f, "operation": "modify"})
	}
	m := planfixture.Valid(func(p map[string]any) {
		p["scope"] = map[string]any{"files": files}
	})
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal artifact plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID: stageID, Kind: artifact.KindPlan, SchemaVersion: &sv,
		Content: body, ContentHash: "h",
	}); err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	return art
}

// TestGetStagePrompt_Plan_NonRevise_NoCarryForwardSection pins where the
// "first-pass plan prompts stay byte-unchanged" guarantee actually lives. The
// artifact fallback in loadScopeCarryForward does NOT test for a revise, so on
// an ordinary plan-stage prompt build with a plan artifact present it DOES
// return that artifact's scoped union — the loader is not the gate. The gate
// is the renderer: buildPlan writes the carry-forward list only inside its
// `RevisionConstraint != nil` block, and a first-pass dispatch records no
// plan_revised entry. Both halves are asserted here so a future refactor that
// moves the render out of that block fails loudly instead of silently starting
// to render the set on non-revise dispatches.
func TestGetStagePrompt_Plan_NonRevise_NoCarryForwardSection(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	rr := newPromptRunRepo()
	rr.runRow = &run.Run{ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change", TriggerSource: "manual", RequiresCharter: chFalse()}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {rr.stage}}
	art := seedNarrowedPlanArtifact(t, stageID, []string{"b/a.go", "b/b.go"})
	// No plan_revised entry and no plan_scope_retry entry: a non-revise build.
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: newSigningFake(),
		ArtifactRepo: art, AuditRepo: &feedbackAuditRepo{}})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	// The loader itself is NOT the gate — it returns the artifact's union.
	paths, restoration := s.loadScopeCarryForward(context.Background(), runID, stageID)
	if !reflect.DeepEqual(paths, []string{"b/a.go", "b/b.go"}) {
		t.Errorf("loader returned %v; this test's premise is that the loader does NOT gate on revise", paths)
	}
	if restoration != nil {
		t.Errorf("restoration = %+v, want nil (no refusal was recorded)", restoration)
	}

	// The RENDERER is: with no revision constraint, neither section appears.
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d:\n%s", w.Code, w.Body.String())
	}
	var pr promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &pr); err != nil {
		t.Fatalf("decode prompt response: %v", err)
	}
	for _, marker := range []string{"Revision base scope", "### Scope restoration"} {
		if strings.Contains(pr.Prompt, marker) {
			t.Errorf("a non-revise plan prompt rendered %q:\n%s", marker, pr.Prompt)
		}
	}
}

// TestLoadScopeCarryForward_Degrades covers each best-effort degrade leg:
// every one yields (nil, nil) so the prompt renders exactly as it does today.
func TestLoadScopeCarryForward_Degrades(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()

	t.Run("nil AuditRepo", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0"})
		if paths, r := s.loadScopeCarryForward(context.Background(), runID, stageID); paths != nil || r != nil {
			t.Errorf("got (%v, %+v), want (nil, nil)", paths, r)
		}
	})

	// Both unreadable-refusal legs below seed the REFUSED narrowed artifact —
	// the harmful combination. An earlier version of each leg fell through to
	// the artifact derivation, which on a corrective re-dispatch renders the
	// REFUSED plan's narrowed scope under the "authoritative scope set"
	// heading, instructing the planner to cement the very drop the refusal
	// rejected. Seeding no artifact (as the first version of these subtests
	// did) asserts (nil, nil) without ever exercising that. Restoring the
	// fall-through returns [b/a.go b/b.go] and both go red.
	t.Run("audit list error yields nil, never the refused artifact", func(t *testing.T) {
		rr := newPromptRunRepo()
		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {{ID: stageID, RunID: runID, Type: run.StageTypePlan}},
		}
		art := seedNarrowedPlanArtifact(t, stageID, []string{"b/a.go", "b/b.go"})
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, ArtifactRepo: art,
			AuditRepo: &feedbackAuditRepo{listErr: errors.New("boom")}})
		if paths, r := s.loadScopeCarryForward(context.Background(), runID, stageID); paths != nil || r != nil {
			t.Errorf("got (%v, %+v), want (nil, nil) — the refused artifact must NOT become the carry-forward set", paths, r)
		}
	})

	t.Run("undecodable payload yields nil, never the refused artifact", func(t *testing.T) {
		rid, sid := runID, stageID
		bad := &audit.Entry{ID: uuid.New(), Category: categoryPlanScopeRetry,
			RunID: &rid, StageID: &sid, Payload: json.RawMessage(`{not json`)}
		s := newCarryForwardServer(t, runID, stageID, []*audit.Entry{bad},
			[]string{"b/a.go", "b/b.go"}) // the REFUSED narrowed artifact
		if paths, r := s.loadScopeCarryForward(context.Background(), runID, stageID); paths != nil || r != nil {
			t.Errorf("got (%v, %+v), want (nil, nil) — the refused artifact must NOT become the carry-forward set", paths, r)
		}
	})

	t.Run("no entry and no artifact", func(t *testing.T) {
		s := newCarryForwardServer(t, runID, stageID, nil, nil)
		if paths, r := s.loadScopeCarryForward(context.Background(), runID, stageID); paths != nil || r != nil {
			t.Errorf("got (%v, %+v), want (nil, nil)", paths, r)
		}
	})
}

// TestGetStagePrompt_Implement_EchoesScopeFiles verifies that the
// implement-stage prompt response echoes the approved plan's
// scope.files into the scope_files field, so the runner can bound the
// commit to exactly those declared paths (#581).
func TestGetStagePrompt_Implement_EchoesScopeFiles(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
				{Path: "docs/api/v0.md", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.ScopeFiles) != 2 {
		t.Fatalf("scope_files len = %d, want 2: %+v", len(resp.ScopeFiles), resp.ScopeFiles)
	}
	if resp.ScopeFiles[0].Path != "backend/internal/server/prompt.go" || resp.ScopeFiles[0].Operation != "modify" {
		t.Errorf("scope_files[0] = %+v", resp.ScopeFiles[0])
	}
	if resp.ScopeFiles[1].Path != "docs/api/v0.md" || resp.ScopeFiles[1].Operation != "modify" {
		t.Errorf("scope_files[1] = %+v", resp.ScopeFiles[1])
	}
}

// makeFixupEntry builds a stage_fixup_triggered audit entry bound to the
// given stage, carrying the resolved selected concerns the prompt renderer
// reads back (matching server/fixup.go's writeFixupAudit payload shape).
func makeFixupEntry(runID, stageID uuid.UUID, concerns []planreview.Concern) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"stage_id":         stageID.String(),
		"selected_indices": []int{0},
		"concerns":         concerns,
		"reason":           "operator routed concerns back",
		"pass_ordinal":     1,
	})
	rid := runID
	sid := stageID
	return &audit.Entry{ID: uuid.New(), Category: CategoryStageFixupTriggered, RunID: &rid, StageID: &sid, Payload: payload}
}

// makeReportedHeadEntry builds a reported-head ledger audit entry
// (pull_request_opened / child_pushed / fixup_pushed) carrying a head_sha
// at the given timestamp, so resolveFixupExpectedHeadSHA's newest-entry
// pick can be exercised (#967).
func makeReportedHeadEntry(runID, stageID uuid.UUID, category, headSHA string, ts time.Time) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{"head_sha": headSHA})
	rid := runID
	sid := stageID
	return &audit.Entry{ID: uuid.New(), Category: category, RunID: &rid, StageID: &sid,
		Timestamp: ts, Payload: payload}
}

// TestGetStagePrompt_Implement_FixupConcerns_RetainsFullPlanScope confirms that
// when an implement stage carries a stage_fixup_triggered audit entry, the
// prompt renders the selected concerns as binding instructions and RETAINS the
// FULL approved plan scope as the effective fix-up scope (#1314), reversing the
// #1162 concern-surface narrowing. Mode 2 of effectiveFixupScope: a non-empty
// plan scope with no amendment/allow_create retains EVERY approved-plan file —
// including a file no routed concern names — so the agent's legitimate in-plan
// edits are committed rather than drift-excluded. The concern's prose no longer
// scrapes paths into scope, so a file referenced only by a concern Note (and not
// in plan scope) stays absent.
func TestGetStagePrompt_Implement_FixupConcerns_RetainsFullPlanScope(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	// Plan scope is {prompt.go, prompt_test.go}: prompt_test.go is prompt.go's
	// own coupled sibling, so the #1214 sibling fold derives nothing new and the
	// effective scope equals the plan scope exactly (clean count assertion).
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
				{Path: "backend/internal/server/prompt_test.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "coverage",
			Note: "add a test in backend/internal/run/fixup_test.go for the bound"},
	}
	// Seed the reported-head ledger: a PR-open head then a NEWER fixup_pushed
	// head, so the expected-head resolver must pick the newest entry across
	// categories rather than the first one it sees (#967).
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {
			makeFixupEntry(runID, implStageID, concerns),
			makeReportedHeadEntry(runID, implStageID, "pull_request_opened",
				"aaaa000000000000000000000000000000000000", time.Now().Add(-2*time.Hour)),
			makeReportedHeadEntry(runID, implStageID, "fixup_pushed",
				"bbbb111111111111111111111111111111111111", time.Now().Add(-1*time.Hour)),
		},
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// The prompt renders the binding fix-up concerns section.
	for _, want := range []string{
		"### Fix-up concerns",
		"[high/coverage]",
		"add a test in backend/internal/run/fixup_test.go for the bound",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}

	// The effective scope RETAINS the FULL plan scope (#1314): BOTH approved-plan
	// files are present even though no concern names them, so the agent's in-plan
	// edits ship rather than being drift-excluded.
	paths := map[string]bool{}
	for _, f := range resp.ScopeFiles {
		paths[f.Path] = true
	}
	if !paths["backend/internal/server/prompt.go"] {
		t.Errorf("approved-plan file missing from scope_files: %+v", resp.ScopeFiles)
	}
	if !paths["backend/internal/server/prompt_test.go"] {
		t.Errorf("approved-plan file missing from scope_files: %+v", resp.ScopeFiles)
	}
	// Concern prose no longer scrapes paths into scope (#1314 removed the
	// concern-surface fold): a file named only by a concern Note, absent from
	// plan scope, stays out of scope.
	if paths["backend/internal/run/fixup_test.go"] {
		t.Errorf("concern-named file (not in plan scope) must NOT be folded into scope_files: %+v", resp.ScopeFiles)
	}
	if len(resp.ScopeFiles) != 2 {
		t.Errorf("effective scope must equal the full plan scope (2 files), got %+v", resp.ScopeFiles)
	}

	// Cross-boundary assertion (#784): the response carries the fix-up wire
	// flag the runner reads, and fixup_branch matches the runner's per-stage
	// branch formula byte-for-byte. A divergence here would re-create the
	// `checkout -b <existing branch>` already-exists failure.
	if !resp.Fixup {
		t.Errorf("fixup = false, want true for a stage with an unconsumed stage_fixup_triggered entry")
	}
	wantBranch := fmt.Sprintf("fishhawk/run-%s/stage-%s", runID.String()[:8], implStageID.String()[:8])
	if resp.FixupBranch != wantBranch {
		t.Errorf("fixup_branch = %q, want %q", resp.FixupBranch, wantBranch)
	}

	// The fix-up dispatch advertises the run's recorded head — the NEWEST
	// reported head across the lineage ledger categories (#967): here the
	// fixup_pushed head, not the older pull_request_opened one.
	if want := "bbbb111111111111111111111111111111111111"; resp.FixupExpectedHeadSHA != want {
		t.Errorf("fixup_expected_head_sha = %q, want %q (the newest reported head)",
			resp.FixupExpectedHeadSHA, want)
	}
}

// TestGetStagePrompt_Implement_FixupConcerns_TargetedPatchPromptServed is the
// #1724 cross-boundary (resolver -> renderer) test: the slim fix-up prompt the
// endpoint returns must carry the routed concerns AND the concern-relevant
// changed-file list AND omit the full-implementation corpus, and report
// fixup:true. It seeds BOTH a stage_fixup_triggered entry (so the fix-up fork
// engages) and a redacted trace bundle with a git_diff event (so
// resolveFixupPriorDiff returns a file list), then asserts the served prompt
// stitches them into the always-present focus block. It fails if the fork
// silently fell back to the full prompt (corpus present, fixup:false) or if the
// resolver's file list never reached the renderer.
func TestGetStagePrompt_Implement_FixupConcerns_TargetedPatchPromptServed(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
				{Path: "backend/internal/prompt/prompt.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "correctness",
			Note: "guard the nil pool in the retry path"},
	}
	// Seed the fix-up trigger AND a redacted trace_uploaded entry pointing at the
	// bundle the store returns, so resolveFixupConcerns and resolveFixupPriorDiff
	// both fire for this stage.
	hash := strings.Repeat("c", 64)
	const patch = "diff --git a/backend/internal/prompt/prompt.go b/backend/internal/prompt/prompt.go\n@@ -1 +1 @@\n+guard\n"
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {
			makeFixupEntry(runID, implStageID, concerns),
			makeTraceUploadedEntry(t, 2, runID, implStageID, "redacted", hash),
		},
	}
	ts := &priorDiffTraceStore{
		body: makeRedactedDiffBundle(t, patch, []map[string]string{
			{"path": "backend/internal/prompt/prompt.go", "status": "modified"},
			{"path": "backend/internal/server/prompt.go", "status": "modified"},
		}),
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
		TraceStore:   ts,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// The response reports the fix-up wire flag — proof the slim fork engaged
	// rather than falling back to the full implement prompt.
	if !resp.Fixup {
		t.Errorf("fixup = false, want true for a stage with an unconsumed stage_fixup_triggered entry")
	}

	// (a) Routed concern present.
	for _, want := range []string{
		"### Fix-up concerns",
		"[high/correctness]",
		"guard the nil pool in the retry path",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("served slim prompt missing concern content %q\n---\n%s", want, resp.Prompt)
		}
	}

	// (b) Concern-relevant changed-file list present (resolver -> renderer seam).
	if !strings.Contains(resp.Prompt, "### Files changed by the change you are amending") {
		t.Errorf("served slim prompt missing the concern-relevant file focus block\n---\n%s", resp.Prompt)
	}
	for _, f := range []string{"backend/internal/prompt/prompt.go", "backend/internal/server/prompt.go"} {
		if !strings.Contains(resp.Prompt, f) {
			t.Errorf("served slim prompt missing concern-relevant file %q\n---\n%s", f, resp.Prompt)
		}
	}

	// (c) Full-implementation corpus ABSENT.
	for _, corpus := range []string{
		"Approved plan (binding instruction)",
		"### Budget context",
		"write a pull-request description",
	} {
		if strings.Contains(resp.Prompt, corpus) {
			t.Errorf("served slim prompt must omit full-corpus marker %q\n---\n%s", corpus, resp.Prompt)
		}
	}
}

// TestGetStagePrompt_Implement_FixupConcerns_FoldsCoupledTestSibling is the
// done-means test for #1214 under the #1314 full-retention base (mode 5): a
// fix-up whose plan scope contains a production .go file must land the agent's
// coupled *_test.go sibling in the same commit instead of having it stripped as
// scope_drift. It drives a real fix-up prompt dispatch and asserts the effective
// scope.files contains BOTH the plan-scope production file AND its <stem>_test.go
// sibling as operation=modify (behavioral, not presence-based). The subtests
// cover the branches the fold touches: (a) a production plan-scope file folds
// the sibling; (b) a plan scope of ONLY a *_test.go file folds nothing extra
// (coupledTestSiblings skips _test.go inputs). The empty-plan-scope path (no
// sibling fold of an empty set) is covered by
// TestGetStagePrompt_Implement_FixupConcerns_EmptyPlanScopeStaysEmpty.
func TestGetStagePrompt_Implement_FixupConcerns_FoldsCoupledTestSibling(t *testing.T) {
	// dispatchFixup builds a fix-up prompt dispatch whose routed concern carries
	// concernNote (prose only — no longer scraped into scope after #1314) and
	// whose plan scope is planScopePath, returning the effective scope.files from
	// the prompt response.
	dispatchFixup := func(t *testing.T, planScopePath, concernNote string) []scopeFile {
		t.Helper()
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		runID := uuid.New()
		planStageID := uuid.New()
		implStageID := uuid.New()

		p := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "scoped plan",
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Scope: plan.Scope{
				Files: []plan.ScopeFile{
					{Path: planScopePath, Operation: plan.FileOpModify},
				},
			},
		}
		planBytes, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       planStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {
				{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
				{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
			},
		}
		rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		concerns := []planreview.Concern{
			{Severity: planreview.SeverityHigh, Category: "coverage", Note: concernNote},
		}
		auditByRun := map[uuid.UUID][]*audit.Entry{
			runID: {makeFixupEntry(runID, implStageID, concerns)},
		}

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.Fixup {
			t.Fatalf("fixup = false, want true (an unconsumed stage_fixup_triggered entry)")
		}
		return resp.ScopeFiles
	}

	t.Run("production plan-scope file folds the coupled test sibling", func(t *testing.T) {
		// The plan scope names only main.go; main_test.go must be auto-folded into
		// the effective scope as operation=modify so the agent's coupled test edit
		// is committed, not stripped as scope_drift (#1214). The concern is prose.
		got := dispatchFixup(t,
			"runner/cmd/fishhawk-runner/main.go",
			"fix the off-by-one in the loop bound")

		op := map[string]string{}
		for _, f := range got {
			op[f.Path] = f.Operation
		}
		if op["runner/cmd/fishhawk-runner/main.go"] != "modify" {
			t.Errorf("plan-scope production file missing or not modify: %+v", got)
		}
		if op["runner/cmd/fishhawk-runner/main_test.go"] != "modify" {
			t.Errorf("coupled <stem>_test.go sibling must be folded as operation=modify: %+v", got)
		}
		if len(got) != 2 {
			t.Errorf("effective scope must be exactly {production, sibling test}, got %+v", got)
		}
	})

	t.Run("test-only plan scope folds no extra sibling", func(t *testing.T) {
		// coupledTestSiblings skips *_test.go inputs, so a plan scope of only a
		// test file does not spuriously derive a second sibling.
		got := dispatchFixup(t,
			"backend/internal/run/fixup_test.go",
			"strengthen the assertion")

		op := map[string]string{}
		for _, f := range got {
			op[f.Path] = f.Operation
		}
		if op["backend/internal/run/fixup_test.go"] != "modify" {
			t.Errorf("plan-scope test file missing from scope: %+v", got)
		}
		if len(got) != 1 {
			t.Errorf("a test-only plan scope must not fold a second sibling, got %+v", got)
		}
	})
}

// TestGetStagePrompt_Implement_FixupConcerns_EmptyPlanScopeStaysEmpty covers the
// empty-plan-scope path of effectiveFixupScope (mode 6): a fix-up whose approved
// plan carries NO scope.files (a plan_missing_for_implement fix-up) must keep an
// empty effective scope so the runner's `git add -A` fallback is preserved — we
// do not synthesize a scope. This is the one branch where effectiveFixupScope
// returns its input unchanged.
func TestGetStagePrompt_Implement_FixupConcerns_EmptyPlanScopeStaysEmpty(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	// Plan with an EMPTY scope.files — the plan_missing_for_implement shape.
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scopeless plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope:        plan.Scope{Files: []plan.ScopeFile{}},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	// A routed concern (so the fix-up path engages) plus an allow_create — neither
	// must synthesize a scope when the plan scope is empty.
	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "correctness",
			Note: "reconsider the overall approach; the current logic is incorrect"},
	}
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {makeFixupEntryWithAllowCreate(runID, implStageID, concerns, []string{"backend/internal/server/new.go"})},
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if !resp.Fixup {
		t.Errorf("fixup = false, want true (an unconsumed stage_fixup_triggered entry)")
	}
	// An empty plan scope stays empty — the runner's git add -A fallback is
	// preserved and no allow_create/amendment fold synthesizes a scope.
	if len(resp.ScopeFiles) != 0 {
		t.Errorf("empty plan scope must stay empty (git add -A fallback), got %+v", resp.ScopeFiles)
	}
}

// TestGetStagePrompt_Implement_FixupConcerns_AmendmentIncluded covers the
// approved-scope-amendment fold of effectiveFixupScope under the #1314
// full-retention base (mode 3): a path approved via the mid-stage scope-amendment
// escape hatch is folded ON TOP of the full plan scope. The full plan scope is
// retained, the amendment widens it, and both the amendment's coupled test
// sibling and the plan file's sibling land in the same commit.
func TestGetStagePrompt_Implement_FixupConcerns_AmendmentIncluded(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()
	sa := newFakeScopeAmendmentRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "coverage",
			Note: "add a case in backend/internal/run/fixup_test.go"},
	}
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {makeFixupEntry(runID, implStageID, concerns)},
	}

	// Approve a scope amendment for a path no concern references.
	a, err := sa.Create(context.Background(), scopeamendment.CreateParams{
		RunID: runID, StageID: implStageID,
		Paths:  []scopeamendment.PathEntry{{Path: "backend/internal/server/amended.go", Operation: scopeamendment.OperationModify}},
		Reason: "coupled seam",
	})
	if err != nil {
		t.Fatalf("create amendment: %v", err)
	}
	if _, err := sa.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	}); err != nil {
		t.Fatalf("approve amendment: %v", err)
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		SigningRepo:        sf,
		ArtifactRepo:       art,
		AuditRepo:          &feedbackAuditRepo{byRunID: auditByRun},
		ScopeAmendmentRepo: sa,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	paths := map[string]bool{}
	for _, f := range resp.ScopeFiles {
		paths[f.Path] = true
	}
	// The full plan scope is RETAINED (#1314): the plan file is present even
	// though no concern or amendment names it.
	if !paths["backend/internal/server/prompt.go"] {
		t.Errorf("approved-plan file missing from scope_files (full scope must be retained): %+v", resp.ScopeFiles)
	}
	// The approved amendment is folded ON TOP of the full plan scope.
	if !paths["backend/internal/server/amended.go"] {
		t.Errorf("approved scope-amendment path missing from scope_files: %+v", resp.ScopeFiles)
	}
	// Both the plan file and the amendment source are production .go files, so the
	// coupled-test-sibling fold (#1214) pulls in BOTH <stem>_test.go siblings —
	// the fold operates on the entire retained set (plan scope + amendment).
	if !paths["backend/internal/server/prompt_test.go"] {
		t.Errorf("coupled <stem>_test.go sibling of the plan file must be folded: %+v", resp.ScopeFiles)
	}
	if !paths["backend/internal/server/amended_test.go"] {
		t.Errorf("coupled <stem>_test.go sibling of the amendment source must be folded: %+v", resp.ScopeFiles)
	}
	// Concern prose no longer scrapes paths into scope (#1314): a file named only
	// by the concern Note, absent from plan scope and the amendment, stays out.
	if paths["backend/internal/run/fixup_test.go"] {
		t.Errorf("concern-named file (not in plan scope or amendment) must NOT be in scope_files: %+v", resp.ScopeFiles)
	}
	if len(resp.ScopeFiles) != 4 {
		t.Errorf("scope_files must be the full plan scope + amendment + both coupled test siblings (4 files), got %+v", resp.ScopeFiles)
	}
}

// TestGetStagePrompt_Implement_RetryShowsApprovedAmendment is the #2095 gap #2
// cross-layer regression, driven through the REAL retry transition
// (run.RetryStage against Postgres) rather than a hand-picked stage.ID. Before
// this fix the SHOWN scope in the agent prompt folded ONLY add_scope_files and
// never amendments, so a re-run agent could not see paths it was already allowed
// to touch and defensively re-filed an identical request, burning its last
// amendment slot. The fix widens the SHOWN scope to the CURRENT stage's approved
// amendments — and that only works because retry re-opens the SAME stage row in
// place, so the stage-scoped fold (mergeApprovedScopeAmendments / the shown-scope
// helper, both filtering a.StageID == stageID) still matches the amendment.
//
// This test seeds an approved mid-stage amendment on the implement stage, walks
// that stage to failed, and RETRIES it through the real repository — the
// transition the earlier fake-only test never invoked (it merely re-rendered
// with a fixed id, so it would have stayed green even if retry minted a NEW
// stage row and silently dropped the amendment). It then asserts: (0) the real
// retry PRESERVED the stage.ID (the load-bearing invariant approval condition 3
// rests on), (a) the SHOWN scope names the amendment path, (b) the ENFORCED
// scope permits it (binding condition 3 — proving the agent will not re-file),
// and (c) the REVIEW-facing amendedScopeFilesForReview output is UNCHANGED
// (still excludes amendments). The prompt is rendered for the RETRIED stage's
// id and the amendment is keyed on the ORIGINAL id, so a future change that made
// retry create a new stage row would drop the amendment from both folds and fail
// (a)/(b) — the exact #2095 re-file behavior, now caught end to end.
func TestGetStagePrompt_Implement_RetryShowsApprovedAmendment(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()

	runRepo := run.NewPostgresRepository(pool)
	art := newFakeArtifactRepo()
	sa := newFakeScopeAmendmentRepo()

	const planFile = "backend/internal/server/prompt.go"
	const amendPath = "backend/internal/server/coupled_seam.go"

	realRun, err := runRepo.CreateRun(ctx, run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	planStage, err := runRepo.CreateStage(ctx, run.CreateStageParams{
		RunID:        realRun.ID,
		Sequence:     0,
		Type:         run.StageTypePlan,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("create plan stage: %v", err)
	}
	finishPlan(t, runRepo, planStage.ID)
	implStage, err := runRepo.CreateStage(ctx, run.CreateStageParams{
		RunID:        realRun.ID,
		Sequence:     1,
		Type:         run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("create implement stage: %v", err)
	}
	origImplStageID := implStage.ID

	// Seed the approved plan artifact on the plan stage.
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: planFile, Operation: plan.FileOpModify}},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(ctx, artifact.CreateParams{
		StageID:       planStage.ID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	// Approve a mid-stage amendment on the implement stage (keyed on its
	// ORIGINAL id) for an out-of-plan path.
	seedApprovedAmendment(t, sa, realRun.ID, origImplStageID, amendPath)

	// Walk the implement stage to failed, then RETRY it through the real
	// repository — the transition the earlier fake-only test never invoked.
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		if _, err := runRepo.TransitionStage(ctx, origImplStageID, to, nil); err != nil {
			t.Fatalf("transition implement stage to %s: %v", to, err)
		}
	}
	catA := run.FailureA
	failReason := "agent exited mid-run"
	if _, err := runRepo.TransitionStage(ctx, origImplStageID, run.StageStateFailed, &run.StageCompletion{
		FailureCategory: &catA,
		FailureReason:   &failReason,
	}); err != nil {
		t.Fatalf("transition implement stage to failed: %v", err)
	}
	retried, err := runRepo.RetryStage(ctx, origImplStageID, run.StageStatePending)
	if err != nil {
		t.Fatalf("retry implement stage: %v", err)
	}

	// (0) The load-bearing invariant (approval condition 3): the real retry
	// re-opened the SAME stage row in place. If a future change made retry mint
	// a new stage row, this fails here — and the amendment (keyed on the original
	// id) would silently drop from both folds asserted below.
	if retried.ID != origImplStageID {
		t.Fatalf("retry must preserve stage.ID (approval condition 3): got %s, want %s", retried.ID, origImplStageID)
	}
	if retried.State != run.StageStatePending {
		t.Fatalf("retried stage state = %q, want pending (runnable)", retried.State)
	}

	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            runRepo,
		ArtifactRepo:       art,
		ScopeAmendmentRepo: sa,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	// Render the prompt for the RETRIED stage id — so the amendment fold depends
	// on retry having preserved the id, not on a test-held constant.
	w := promptRenderRequest(t, s, retried.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// (a) SHOWN scope: the amendment path appears in the agent prompt's
	// "Operator-added scope files" section so the re-run agent sees it.
	if !contains(resp.Prompt, "Operator-added scope files") {
		t.Errorf("implement prompt missing the operator-added scope section:\n%s", resp.Prompt)
	}
	if !contains(resp.Prompt, amendPath) {
		t.Errorf("SHOWN scope must name the approved amendment path %q after a real retry so the agent does not re-file:\n%s", amendPath, resp.Prompt)
	}

	// (b) ENFORCED scope (binding condition 3): the amendment path is folded into
	// the runner-enforced scope_files, proving the agent is actually permitted to
	// touch it on retry (stage.ID preserved → stage-scoped fold re-includes it).
	enforced := map[string]bool{}
	for _, f := range resp.ScopeFiles {
		enforced[f.Path] = true
	}
	if !enforced[planFile] {
		t.Errorf("enforced scope must retain the plan file %q: %+v", planFile, resp.ScopeFiles)
	}
	if !enforced[amendPath] {
		t.Errorf("enforced scope must permit the approved amendment path %q after a real retry: %+v", amendPath, resp.ScopeFiles)
	}

	// (c) REVIEW surface unchanged: amendedScopeFilesForReview still EXCLUDES the
	// amendment (only add_scope_files feeds it), so the reviewer's drift baseline
	// is not widened by this fix.
	review := map[string]bool{}
	for _, path := range s.amendedScopeFilesForReview(ctx, realRun, p) {
		review[path] = true
	}
	if review[amendPath] {
		t.Errorf("REVIEW-facing amendedScopeFilesForReview must NOT surface the amendment path %q (review baseline unchanged); got %v", amendPath, review)
	}
}

// TestGetStagePrompt_Implement_FixupConcerns_ProseConcernPlusAmendment is the
// #1314 regression test (mode 1): the exact silent-collapse the fix reverses. A
// fix-up dispatch whose approved plan scope has MULTIPLE files, whose routed
// concern is PROSE that scrapes to NO repo-relative path, AND with an approved
// mid-stage scope amendment for one out-of-plan file. Under the old #1162
// narrowing the concern scrape was empty, the amendment made the narrowed set
// non-empty (= just the amendment target), the empty-narrow fail-safe never
// fired, and the entire approved plan scope was dropped — collapsing the
// effective scope to ~1 file and drift-excluding the agent's in-plan edits. The
// fix retains the FULL plan scope: the effective scope must equal the full plan
// scope UNION the amendment target (plus coupled siblings), NOT collapse to just
// the amendment.
func TestGetStagePrompt_Implement_FixupConcerns_ProseConcernPlusAmendment(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()
	sa := newFakeScopeAmendmentRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	// A multi-file plan scope of *_test.go files so the #1214 sibling fold derives
	// nothing new — keeps the count assertion focused on retention-vs-collapse.
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "multi-file plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/a_test.go", Operation: plan.FileOpModify},
				{Path: "backend/internal/server/b_test.go", Operation: plan.FileOpModify},
				{Path: "backend/internal/server/c_test.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	// Prose concern that names NO repo-relative path (no slash+extension token).
	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "correctness",
			Note: "the bound is off; reconsider how the loop terminates"},
	}
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {makeFixupEntry(runID, implStageID, concerns)},
	}

	// An approved amendment for a file OUTSIDE the plan scope — the one file the
	// old narrowing would have collapsed the scope down to. It is also a
	// *_test.go file so it derives no extra sibling.
	a, err := sa.Create(context.Background(), scopeamendment.CreateParams{
		RunID: runID, StageID: implStageID,
		Paths:  []scopeamendment.PathEntry{{Path: "backend/internal/server/amended_test.go", Operation: scopeamendment.OperationModify}},
		Reason: "coupled seam discovered mid-pass",
	})
	if err != nil {
		t.Fatalf("create amendment: %v", err)
	}
	if _, err := sa.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	}); err != nil {
		t.Fatalf("approve amendment: %v", err)
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		SigningRepo:        sf,
		ArtifactRepo:       art,
		AuditRepo:          &feedbackAuditRepo{byRunID: auditByRun},
		ScopeAmendmentRepo: sa,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	paths := map[string]bool{}
	for _, f := range resp.ScopeFiles {
		paths[f.Path] = true
	}
	// The #1314 assertion: the effective scope must be the FULL plan scope UNION
	// the amendment target — NOT collapsed to just the amendment. Every approved
	// plan file must be present so the agent's in-plan edits would be staged
	// rather than drift-excluded.
	for _, want := range []string{
		"backend/internal/server/a_test.go",
		"backend/internal/server/b_test.go",
		"backend/internal/server/c_test.go",
	} {
		if !paths[want] {
			t.Errorf("approved-plan file %q dropped from scope_files (the #1314 collapse): %+v", want, resp.ScopeFiles)
		}
	}
	if !paths["backend/internal/server/amended_test.go"] {
		t.Errorf("approved amendment target missing from scope_files: %+v", resp.ScopeFiles)
	}
	if len(resp.ScopeFiles) != 4 {
		t.Errorf("scope_files must be the full plan scope (3) UNION the amendment (1) = 4 files, got %+v", resp.ScopeFiles)
	}
}

// TestGetStagePrompt_Implement_NoFixup_OmitsWireFlag is the negative case for
// #784: a normal implement dispatch with no stage_fixup_triggered audit entry
// must leave fixup=false and fixup_branch empty so the runner's default
// per-stage branch routing (checkout -b) stays unchanged.
func TestGetStagePrompt_Implement_NoFixup_OmitsWireFlag(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{}, // no fix-up entry
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Fixup {
		t.Errorf("fixup = true, want false for a normal (non-fix-up) implement dispatch")
	}
	if resp.FixupBranch != "" {
		t.Errorf("fixup_branch = %q, want empty for a normal implement dispatch", resp.FixupBranch)
	}
	if resp.FixupExpectedHeadSHA != "" {
		t.Errorf("fixup_expected_head_sha = %q, want empty for a normal implement dispatch", resp.FixupExpectedHeadSHA)
	}
	// A normal implement dispatch never reaches effectiveFixupScope (gated on the
	// fix-up branch), so scope_files is the FULL plan scope unchanged.
	if len(resp.ScopeFiles) != 1 || resp.ScopeFiles[0].Path != "backend/internal/server/prompt.go" {
		t.Errorf("non-fix-up dispatch must carry the full plan scope, got %+v", resp.ScopeFiles)
	}
}

// TestResolveFixupExpectedHeadSHA_ReadErrorOmitsField: the expected-head
// resolver is best-effort — a ListForRunByCategory failure on the
// reported-head ledger must WARN and return "" (the runner then skips the
// SHA comparison) rather than failing the dispatch (#967).
func TestResolveFixupExpectedHeadSHA_ReadErrorOmitsField(t *testing.T) {
	s := New(Config{
		Addr:      "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{listErr: errors.New("audit store unavailable")},
	})
	if got := s.resolveFixupExpectedHeadSHA(context.Background(), uuid.New(), uuid.New()); got != "" {
		t.Errorf("resolveFixupExpectedHeadSHA = %q, want empty on a ledger read error", got)
	}
}

// TestResolveAcceptanceExpectedHeadSHA_ReadErrorOmitsField: the E31.18
// merge-candidate resolver shares the best-effort posture — a
// ListForRunByCategory failure must WARN and return "" rather than failing
// the PROMPT BUILD. The consequence downstream changed in #3091: the
// dispatch gates now REFUSE on the omitted expectation
// (acceptance_expected_head_unresolved) instead of degrading to an
// unverifiable warn, so the resolver's degrade parks the stage rather than
// shipping an unfalsifiable verdict.
func TestResolveAcceptanceExpectedHeadSHA_ReadErrorOmitsField(t *testing.T) {
	s := New(Config{
		Addr:      "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{listErr: errors.New("audit store unavailable")},
	})
	if got := s.resolveAcceptanceExpectedHeadSHA(context.Background(), uuid.New(), uuid.New()); got != "" {
		t.Errorf("resolveAcceptanceExpectedHeadSHA = %q, want empty on a ledger read error", got)
	}
}

// TestResolveAcceptanceExpectedHeadSHA_RecoveryChild_ResolvesEmpty is the #2028
// empirical CHARACTERIZATION test (NOT a RED test — it PASSES on the pre-fix
// tree). It pins that the own-run-scoped resolveAcceptanceExpectedHeadSHA reads
// the ledger under the run's OWN runID (resolveNewestReportedHeadSHA ->
// ListForRunByCategory(ctx, runID, cat)), so a plan-stageless recovery child
// whose implement lineage was recorded under the PARENT runID resolves "".
// This documents and JUSTIFIES the gap the walking resolver closes: the
// recovery-child needs_target payload would ship expected_head_sha="" and the
// #1953 dispatch verb would degrade from a hard-block to proceed-with-warning.
func TestResolveAcceptanceExpectedHeadSHA_RecoveryChild_ResolvesEmpty(t *testing.T) {
	parentRunID := uuid.New()
	parentImplStageID := uuid.New()
	childRunID := uuid.New()
	childAcceptanceStageID := uuid.New()
	headSHA := "abc1234def567890abc1234def567890abc12345"

	// The reported-head ledger entry is scoped to the PARENT runID only; the
	// child's own ledger is empty.
	auditByRun := map[uuid.UUID][]*audit.Entry{
		parentRunID: {makeReportedHeadEntry(parentRunID, parentImplStageID, "pull_request_opened", headSHA, time.Now().UTC())},
	}
	s := New(Config{
		Addr:      "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{byRunID: auditByRun},
	})

	// CURRENT (pre-fix) behavior: reading the child's OWN runID resolves empty —
	// the head lives under the parent. This assertion holds on the pre-step-5 tree.
	if got := s.resolveAcceptanceExpectedHeadSHA(context.Background(), childRunID, childAcceptanceStageID); got != "" {
		t.Errorf("resolveAcceptanceExpectedHeadSHA(child) = %q, want empty (child ledger is empty; head is on the parent)", got)
	}
}

// TestResolveAcceptanceExpectedHeadSHAWalkingParents pins the four resolution
// branches of the #2028 ParentRunID head fallback plus its defensive branches:
// own-run-non-empty (no walk, byte-identical), empty-own+ancestor-non-empty (walk
// resolves), empty-own+ancestor-empty (exhausts to ""), nil-ParentRunID (top-level
// no-op), a GetRun error (fail-closed to ""), and a parent cycle (bounded by
// retryPlanChainDepth, no infinite loop).
func TestResolveAcceptanceExpectedHeadSHAWalkingParents(t *testing.T) {
	headSHA := "abc1234def567890abc1234def567890abc12345"
	ancestorSHA := "def4567890abc1234def567890abc1234def56789"
	newServer := func(auditByRun map[uuid.UUID][]*audit.Entry, rr *promptRunRepo) *Server {
		return New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: &feedbackAuditRepo{byRunID: auditByRun}})
	}

	// (1) own-run non-empty -> returned verbatim, NO walk (the parent carries a
	// DIFFERENT head that must never be consulted).
	t.Run("own-run non-empty -> no walk", func(t *testing.T) {
		parent := uuid.New()
		childID := uuid.New()
		stageID := uuid.New()
		rr := newPromptRunRepo()
		rr.getRuns[parent] = &run.Run{ID: parent}
		child := &run.Run{ID: childID, ParentRunID: &parent}
		auditByRun := map[uuid.UUID][]*audit.Entry{
			childID: {makeReportedHeadEntry(childID, stageID, "pull_request_opened", headSHA, time.Now().UTC())},
			parent:  {makeReportedHeadEntry(parent, stageID, "pull_request_opened", ancestorSHA, time.Now().UTC())},
		}
		if got := newServer(auditByRun, rr).resolveAcceptanceExpectedHeadSHAWalkingParents(context.Background(), child, stageID); got != headSHA {
			t.Errorf("= %q, want %q (own-run head, no walk)", got, headSHA)
		}
	})

	// (2) empty own + ancestor non-empty (2-hop) -> the walk advances via GetRun
	// and resolves the grandparent head.
	t.Run("empty own + ancestor non-empty -> walk resolves", func(t *testing.T) {
		grandparent := uuid.New()
		parent := uuid.New()
		childID := uuid.New()
		stageID := uuid.New()
		rr := newPromptRunRepo()
		rr.getRuns[parent] = &run.Run{ID: parent, ParentRunID: &grandparent}
		rr.getRuns[grandparent] = &run.Run{ID: grandparent}
		child := &run.Run{ID: childID, ParentRunID: &parent}
		auditByRun := map[uuid.UUID][]*audit.Entry{
			grandparent: {makeReportedHeadEntry(grandparent, stageID, "pull_request_opened", ancestorSHA, time.Now().UTC())},
		}
		if got := newServer(auditByRun, rr).resolveAcceptanceExpectedHeadSHAWalkingParents(context.Background(), child, stageID); got != ancestorSHA {
			t.Errorf("= %q, want %q (grandparent head via the walk)", got, ancestorSHA)
		}
	})

	// (3) empty own + empty ancestor chain -> exhausts to "".
	t.Run("empty own + empty ancestor -> exhausts to empty", func(t *testing.T) {
		parent := uuid.New()
		childID := uuid.New()
		stageID := uuid.New()
		rr := newPromptRunRepo()
		rr.getRuns[parent] = &run.Run{ID: parent} // ParentRunID nil -> chain ends
		child := &run.Run{ID: childID, ParentRunID: &parent}
		if got := newServer(map[uuid.UUID][]*audit.Entry{}, rr).resolveAcceptanceExpectedHeadSHAWalkingParents(context.Background(), child, stageID); got != "" {
			t.Errorf("= %q, want empty (no head anywhere in the chain)", got)
		}
	})

	// (4) nil ParentRunID (top-level) -> pure own-run resolution, never walks.
	t.Run("nil ParentRunID -> top-level no-op", func(t *testing.T) {
		childID := uuid.New()
		stageID := uuid.New()
		top := &run.Run{ID: childID} // ParentRunID nil
		if got := newServer(map[uuid.UUID][]*audit.Entry{}, newPromptRunRepo()).resolveAcceptanceExpectedHeadSHAWalkingParents(context.Background(), top, stageID); got != "" {
			t.Errorf("= %q, want empty (top-level, no walk)", got)
		}
	})

	// (5) a GetRun error mid-walk -> fail-closed to "" (WARN-and-omit).
	t.Run("GetRun error -> fail-closed empty", func(t *testing.T) {
		parent := uuid.New()
		childID := uuid.New()
		stageID := uuid.New()
		rr := newPromptRunRepo()
		rr.runErr = errors.New("run-repo transport failure")
		child := &run.Run{ID: childID, ParentRunID: &parent}
		if got := newServer(map[uuid.UUID][]*audit.Entry{}, rr).resolveAcceptanceExpectedHeadSHAWalkingParents(context.Background(), child, stageID); got != "" {
			t.Errorf("= %q, want empty (GetRun error drops the field)", got)
		}
	})

	// (6) a parent cycle -> bounded by retryPlanChainDepth; returns "" without
	// looping forever.
	t.Run("parent cycle -> bounded exhaust", func(t *testing.T) {
		parent := uuid.New()
		childID := uuid.New()
		stageID := uuid.New()
		rr := newPromptRunRepo()
		rr.getRuns[parent] = &run.Run{ID: parent, ParentRunID: &parent} // self-cycle
		child := &run.Run{ID: childID, ParentRunID: &parent}
		if got := newServer(map[uuid.UUID][]*audit.Entry{}, rr).resolveAcceptanceExpectedHeadSHAWalkingParents(context.Background(), child, stageID); got != "" {
			t.Errorf("= %q, want empty (cycle bounded by the depth cap)", got)
		}
	})
}

// TestGetStagePrompt_Implement_FixupDecomposedChild_SliceBranch covers the
// decomposed-child fix-up branch form after ADR-041 (#1246): a child's work
// lives on its per-slice sole-writer branch
// fishhawk/run-<shortID(parentRunID)>/slice-<n>, so a fix-up on such a child
// must derive that slice branch — NOT the pre-ADR-041 bare parent prefix
// fishhawk/run-<parent> (orphaned from both the slice work and the #1243
// consolidated head, and path-nesting with the slice refs). It covers BOTH
// derivation branches: a non-nil SliceIndex (here 2) routes onto slice-2, and
// a nil SliceIndex falls back to slice-0 (matching the runner's slice-0
// default).
func TestGetStagePrompt_Implement_FixupDecomposedChild_SliceBranch(t *testing.T) {
	// A decomposed child fix-up lands on its per-slice sole-writer branch
	// fishhawk/run-<parent>/slice-<n>. Post-#1721 the child resolves its slice
	// via the persisted SliceIndex against the parent plan's decomposition, so
	// the fixture carries a matching decomposition (slice 2 scoped). A
	// nil-SliceIndex decomposed child can no longer link to a slice and fails
	// closed at scope resolution before the fix-up branch is derived; the branch
	// helper's nil->0 default is unit-tested directly in
	// TestFixupBranchFor_DecomposedChild.
	sliceIdx := 2
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	parentRunID := uuid.New()
	childRunID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
			},
		},
		Decomposition: &plan.Decomposition{
			Rationale: "scope split",
			SubPlans: []plan.SubPlanSummary{
				{Title: "Part A", ScopeHint: "A", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
				{Title: "Part B", ScopeHint: "B", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
				{Title: "Part C", ScopeHint: "C", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify}}}},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		childRunID: {
			{ID: planStageID, RunID: childRunID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: childRunID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[childRunID] = &run.Run{
		ID:             childRunID,
		Repo:           "o/r",
		WorkflowID:     "feature_change",
		DecomposedFrom: &parentRunID,
		SliceIndex:     &sliceIdx,
	}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: childRunID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "coverage", Note: "tighten the bound"},
	}
	auditByRun := map[uuid.UUID][]*audit.Entry{
		childRunID: {makeFixupEntry(childRunID, implStageID, concerns)},
	}

	priv, _ := sf.issue(t, childRunID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, childRunID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Fixup {
		t.Fatalf("fixup = false, want true")
	}
	wantBranch := "fishhawk/run-" + parentRunID.String()[:8] + "/slice-2"
	if resp.FixupBranch != wantBranch {
		t.Errorf("fixup_branch = %q, want slice branch %q", resp.FixupBranch, wantBranch)
	}
}

// TestFixupBranchFor_DecomposedChild pins the decomposed-child fix-up branch
// helper directly. A SliceIndex-set child lands on slice-<n>; a nil SliceIndex
// defaults to slice-0 (matching the runner's slice-0 default). The nil->0 path
// is exercised here rather than through the prompt handler because a
// nil-SliceIndex decomposed child now fails closed at scope resolution (#1721)
// before the fix-up branch is ever derived.
func TestFixupBranchFor_DecomposedChild(t *testing.T) {
	parentRunID := uuid.New()
	stage := &run.Stage{ID: uuid.New()}
	prefix := "fishhawk/run-" + parentRunID.String()[:8]

	idx := 2
	if got := fixupBranchFor(&run.Run{ID: uuid.New(), DecomposedFrom: &parentRunID, SliceIndex: &idx}, stage); got != prefix+"/slice-2" {
		t.Errorf("SliceIndex=2: fixupBranchFor = %q, want %q", got, prefix+"/slice-2")
	}
	if got := fixupBranchFor(&run.Run{ID: uuid.New(), DecomposedFrom: &parentRunID}, stage); got != prefix+"/slice-0" {
		t.Errorf("SliceIndex=nil: fixupBranchFor = %q, want %q", got, prefix+"/slice-0")
	}
}

// TestGetStagePrompt_Implement_FixupDecomposedParent_SharedBranch covers the
// decomposed-PARENT fix-up branch form (#1063): a parent has DecomposedFrom ==
// nil, so the per-stage form would target fishhawk/run-<parent>/stage-<stage>,
// NOT the consolidated PR head. When the parent has minted children, the fix-up
// must land on the shared consolidated branch fishhawk/run-<shortID(parent)>.
func TestGetStagePrompt_Implement_FixupDecomposedParent_SharedBranch(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	parentRunID := uuid.New()
	childRunID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		parentRunID: {
			{ID: planStageID, RunID: parentRunID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: parentRunID, Type: run.StageTypeImplement},
		},
	}
	// Parent run: DecomposedFrom == nil (it's the parent), and a child row is
	// registered so hasDecomposedChildren probes true.
	rr.getRuns[parentRunID] = &run.Run{
		ID:         parentRunID,
		Repo:       "o/r",
		WorkflowID: "feature_change",
	}
	rr.getRuns[childRunID] = &run.Run{
		ID:             childRunID,
		Repo:           "o/r",
		WorkflowID:     "feature_change",
		DecomposedFrom: &parentRunID,
	}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: parentRunID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "coverage", Note: "tighten the bound"},
	}
	auditByRun := map[uuid.UUID][]*audit.Entry{
		parentRunID: {makeFixupEntry(parentRunID, implStageID, concerns)},
	}

	priv, _ := sf.issue(t, parentRunID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, parentRunID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Fixup {
		t.Fatalf("fixup = false, want true")
	}
	// Cross-package byte-match pin: assert against the SAME exported source of
	// truth production uses (orchestrator.ConsolidatedBranch), not a local
	// literal. A stale literal here is exactly what masked the #1245
	// divergence; this fails if fixupBranchForRun ever desyncs from the
	// orchestrator's consolidated-branch derivation on a future rename.
	wantBranch := orchestrator.ConsolidatedBranch(parentRunID)
	if resp.FixupBranch != wantBranch {
		t.Errorf("fixup_branch = %q, want shared consolidated branch %q", resp.FixupBranch, wantBranch)
	}
}

// TestResolveFixupConcerns covers the audit-payload reader directly: no
// trigger entry, a wrong-stage entry, the happy path, and a malformed payload.
// The reader now returns only the rendered concern lines — the joined-notes
// return that fed the removed #1162 concern-scrape was dropped in #1314.
func TestResolveFixupConcerns(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	concerns := []planreview.Concern{
		{Severity: planreview.SeverityMedium, Category: "security", Note: "check authz"},
		{Severity: planreview.SeverityLow, Category: "scope", Note: "touch pkg/a/file.go"},
	}

	t.Run("no entries returns nil", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if rendered != nil {
			t.Errorf("got %v, want nil", rendered)
		}
	})

	t.Run("entry for a different stage is ignored", func(t *testing.T) {
		other := uuid.New()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntry(runID, other, concerns)}},
		}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if rendered != nil {
			t.Errorf("got %v, want nil (entry bound to a different stage)", rendered)
		}
	})

	t.Run("happy path renders concern lines as trusted FixupConcerns", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntry(runID, stageID, concerns)}},
		}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if len(rendered) != 2 {
			t.Fatalf("rendered len = %d, want 2: %v", len(rendered), rendered)
		}
		if rendered[0].Text != "[medium/security] check authz" {
			t.Errorf("rendered[0].Text = %q", rendered[0].Text)
		}
		if rendered[1].Text != "[low/scope] touch pkg/a/file.go" {
			t.Errorf("rendered[1].Text = %q", rendered[1].Text)
		}
		// Concerns without Provenance (operator/reviewer-authored) stay trusted.
		for i, c := range rendered {
			if c.AcceptanceDerived {
				t.Errorf("rendered[%d].AcceptanceDerived = true, want false (no provenance marker)", i)
			}
		}
	})

	t.Run("acceptance-provenance concern decodes as AcceptanceDerived", func(t *testing.T) {
		// This is the synthesize -> stage_fixup_triggered audit payload ->
		// resolveFixupConcerns seam (ADR-050 / E31.8 / #1613): a persisted concern
		// carrying Provenance=acceptance must decode to AcceptanceDerived=true so
		// the prompt renderer quarantines it, while a sibling without the marker
		// stays trusted. Per-layer units miss this JSON round-trip.
		mixed := []planreview.Concern{
			{Severity: planreview.SeverityHigh, Category: "acceptance", Note: "criterion c1 failed", Provenance: planreview.ConcernProvenanceAcceptance},
			{Severity: planreview.SeverityMedium, Category: "scope", Note: "operator concern"},
		}
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntry(runID, stageID, mixed)}},
		}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if len(rendered) != 2 {
			t.Fatalf("rendered len = %d, want 2: %v", len(rendered), rendered)
		}
		if !rendered[0].AcceptanceDerived {
			t.Errorf("rendered[0].AcceptanceDerived = false, want true (Provenance=acceptance)")
		}
		if rendered[1].AcceptanceDerived {
			t.Errorf("rendered[1].AcceptanceDerived = true, want false (no provenance marker)")
		}
	})

	t.Run("malformed payload is skipped", func(t *testing.T) {
		rid := runID
		sid := stageID
		bad := &audit.Entry{ID: uuid.New(), Category: CategoryStageFixupTriggered, RunID: &rid, StageID: &sid, Payload: []byte("{not json")}
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {bad}},
		}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if rendered != nil {
			t.Errorf("got %v, want nil (malformed payload)", rendered)
		}
	})

	// #4284: concern_ids pair with concerns by position, only when the two
	// lengths match, and an operator-category concern carries Operator.
	withOperator := append(append([]planreview.Concern(nil), concerns...),
		planreview.Concern{Severity: operatorConcernSeverity, Category: operatorConcernCategory, Note: "operator steer"})

	t.Run("length-matched concern_ids are stamped in order", func(t *testing.T) {
		ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithIDs(runID, stageID, withOperator, ids)}},
		}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if len(rendered) != 3 {
			t.Fatalf("rendered len = %d, want 3: %v", len(rendered), rendered)
		}
		for i, c := range rendered {
			if c.ID != ids[i] {
				t.Errorf("rendered[%d].ID = %q, want %q", i, c.ID, ids[i])
			}
		}
		if rendered[0].Operator || rendered[1].Operator {
			t.Errorf("reviewer concerns carry Operator: %+v", rendered[:2])
		}
		if !rendered[2].Operator {
			t.Errorf("rendered[2].Operator = false, want true (category %q)", operatorConcernCategory)
		}
	})

	t.Run("mismatched concern_ids length stamps no ids", func(t *testing.T) {
		ids := []string{uuid.NewString(), uuid.NewString()} // 2 ids, 3 concerns
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithIDs(runID, stageID, withOperator, ids)}},
		}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if len(rendered) != 3 {
			t.Fatalf("rendered len = %d, want 3: %v", len(rendered), rendered)
		}
		for i, c := range rendered {
			if c.ID != "" {
				t.Errorf("rendered[%d].ID = %q, want empty (a misattributed id is worse than none)", i, c.ID)
			}
		}
	})

	t.Run("acceptance provenance is never Operator", func(t *testing.T) {
		acc := []planreview.Concern{{Severity: planreview.SeverityHigh, Category: operatorConcernCategory, Note: "x", Provenance: planreview.ConcernProvenanceAcceptance}}
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithIDs(runID, stageID, acc, nil)}},
		}})
		rendered := s.resolveFixupConcerns(context.Background(), runID, stageID)
		if len(rendered) != 1 || rendered[0].Operator || !rendered[0].AcceptanceDerived {
			t.Errorf("rendered = %+v, want one AcceptanceDerived, non-Operator concern", rendered)
		}
	})
}

// makeFixupEntryWithIDs is makeFixupEntry plus the routed concern_ids
// writeFixupAudit records alongside the concerns (#4284 id pairing).
func makeFixupEntryWithIDs(runID, stageID uuid.UUID, concerns []planreview.Concern, ids []string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"stage_id":     stageID.String(),
		"concern_ids":  ids,
		"concerns":     concerns,
		"reason":       "operator routed concerns back",
		"pass_ordinal": 1,
	})
	rid := runID
	sid := stageID
	return &audit.Entry{ID: uuid.New(), Category: CategoryStageFixupTriggered, RunID: &rid, StageID: &sid, Payload: payload}
}

// makeFixupEntryWithAllowCreate builds a stage_fixup_triggered audit entry
// carrying both the selected concerns and the declared allow_create paths
// (#823), matching server/fixup.go's writeFixupAudit payload shape.
func makeFixupEntryWithAllowCreate(runID, stageID uuid.UUID, concerns []planreview.Concern, allowCreate []string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"stage_id":         stageID.String(),
		"selected_indices": []int{0},
		"concerns":         concerns,
		"allow_create":     allowCreate,
		"reason":           "operator declared a net-new file",
		"pass_ordinal":     1,
	})
	rid := runID
	sid := stageID
	return &audit.Entry{ID: uuid.New(), Category: CategoryStageFixupTriggered, RunID: &rid, StageID: &sid, Payload: payload}
}

func TestResolveFixupAllowCreate(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	concerns := []planreview.Concern{{Severity: planreview.SeverityMedium, Category: "scope", Note: "needs a new file"}}

	t.Run("no entries returns nil", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{}})
		if got := s.resolveFixupAllowCreate(context.Background(), runID, stageID); got != nil {
			t.Errorf("got %v, want nil", got)
		}
	})

	t.Run("entry for a different stage is ignored", func(t *testing.T) {
		other := uuid.New()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithAllowCreate(runID, other, concerns, []string{"a/b.go"})}},
		}})
		if got := s.resolveFixupAllowCreate(context.Background(), runID, stageID); got != nil {
			t.Errorf("got %v, want nil (entry bound to a different stage)", got)
		}
	})

	t.Run("returns the newest entry's declared paths", func(t *testing.T) {
		old := makeFixupEntryWithAllowCreate(runID, stageID, concerns, []string{"old/path.go"})
		newest := makeFixupEntryWithAllowCreate(runID, stageID, concerns, []string{"new/a.go", "new/b.go"})
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {old, newest}},
		}})
		got := s.resolveFixupAllowCreate(context.Background(), runID, stageID)
		if len(got) != 2 || got[0] != "new/a.go" || got[1] != "new/b.go" {
			t.Errorf("got %v, want [new/a.go new/b.go] (newest entry)", got)
		}
	})

	t.Run("entry without allow_create returns nil", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntry(runID, stageID, concerns)}},
		}})
		if got := s.resolveFixupAllowCreate(context.Background(), runID, stageID); got != nil {
			t.Errorf("got %v, want nil (no allow_create on the entry)", got)
		}
	})
}

// priorDiffTraceStore is a configurable tracestore.Storage for the #1163 fix-up
// prior-diff tests: Get returns the configured body (or getErr). Put/Stat/List
// are unused.
type priorDiffTraceStore struct {
	body   []byte
	getErr error
}

func (s *priorDiffTraceStore) Put(context.Context, tracestore.BundleRef, io.Reader) error { return nil }
func (s *priorDiffTraceStore) Get(_ context.Context, _ tracestore.BundleRef) (io.ReadCloser, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return io.NopCloser(bytes.NewReader(s.body)), nil
}
func (s *priorDiffTraceStore) Stat(context.Context, tracestore.BundleRef) (tracestore.Stat, error) {
	return tracestore.Stat{}, errors.New("priorDiffTraceStore: Stat not used")
}
func (s *priorDiffTraceStore) List(context.Context, uuid.UUID) ([]tracestore.BundleRef, error) {
	return nil, errors.New("priorDiffTraceStore: List not used")
}

// makeRedactedDiffBundle builds a gzipped JSONL trace bundle carrying a single
// git_diff event with the given patch + changed files — the shape
// bundle.ExtractDiff parses. The bytes are pre-redacted repo code only (no issue
// text), mirroring the runner's redacted variant.
func makeRedactedDiffBundle(t *testing.T, patch string, files []map[string]string) []byte {
	t.Helper()
	type line struct {
		Seq  int             `json:"seq"`
		TS   time.Time       `json:"ts"`
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data,omitempty"`
	}
	mdata, err := json.Marshal(bundle.Manifest{BundleSchema: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	diffData, err := json.Marshal(map[string]any{
		"kind": "git_diff", "base_ref": "main", "files": files, "num_files": len(files), "patch": patch,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := []line{
		{Seq: 1, Kind: bundle.EventKindManifest, Data: mdata},
		{Seq: 2, Kind: bundle.EventKindGitDiff, Data: diffData},
	}
	var raw bytes.Buffer
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		raw.Write(b)
		raw.WriteByte('\n')
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

// TestGetStagePrompt_Implement_FixupPriorDiff_Rendered is the cross-boundary
// end-to-end test for #1163: it seeds a TraceStore + a trace_uploaded audit
// entry pointing at a real redacted bundle whose git_diff event carries a known
// patch, triggers a fix-up (a stage_fixup_triggered concern), and asserts the
// rendered prompt contains the seeded diff hunks under the change-under-amendment
// section. This crosses the trace-store -> resolver -> Trigger field ->
// prompt-render seam end to end, not just per-layer units.
func TestGetStagePrompt_Implement_FixupPriorDiff_Rendered(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{
		{Severity: planreview.SeverityHigh, Category: "correctness",
			Note: "fix the nil deref in backend/internal/server/prompt.go"},
	}
	hash := strings.Repeat("a", 64)
	const patch = "diff --git a/backend/internal/server/prompt.go b/backend/internal/server/prompt.go\n" +
		"@@ -1,2 +1,3 @@\n+SENTINEL_HUNK_LINE\n"
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {
			makeFixupEntry(runID, implStageID, concerns),
			makeTraceUploadedEntry(t, 1, runID, implStageID, "redacted", hash),
		},
	}

	ts := &priorDiffTraceStore{
		body: makeRedactedDiffBundle(t, patch, []map[string]string{
			{"path": "backend/internal/server/prompt.go", "status": "modified"},
		}),
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
		TraceStore:   ts,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, want := range []string{
		"### The change you are amending",
		"```diff",
		"SENTINEL_HUNK_LINE",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
}

// TestResolveFixupPriorDiff_NoTrace_ReturnsEmpty: no redacted trace for the
// stage → ("", "") and the bundle Get is never reached.
func TestResolveFixupPriorDiff_NoTrace_ReturnsEmpty(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	s := New(Config{
		Addr:       "127.0.0.1:0",
		AuditRepo:  &feedbackAuditRepo{}, // no trace_uploaded entries
		TraceStore: &priorDiffTraceStore{getErr: errors.New("must not be called")},
	})
	patch, fileList := s.resolveFixupPriorDiff(context.Background(), runID, stageID)
	if patch != "" || fileList != "" {
		t.Errorf("got (%q, %q), want (\"\", \"\")", patch, fileList)
	}
}

// TestResolveFixupPriorDiff_TraceStoreError_ReturnsEmpty: a redacted trace
// exists but TraceStore.Get errors → ("", "") (best-effort WARN-and-proceed).
func TestResolveFixupPriorDiff_TraceStoreError_ReturnsEmpty(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	hash := strings.Repeat("a", 64)
	s := New(Config{
		Addr: "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeTraceUploadedEntry(t, 1, runID, stageID, "redacted", hash)},
		}},
		TraceStore: &priorDiffTraceStore{getErr: errors.New("storage down")},
	})
	patch, fileList := s.resolveFixupPriorDiff(context.Background(), runID, stageID)
	if patch != "" || fileList != "" {
		t.Errorf("got (%q, %q), want (\"\", \"\") on Get error", patch, fileList)
	}
}

// TestResolveFixupPriorDiff_Unconfigured_ReturnsEmpty: a nil AuditRepo or nil
// TraceStore short-circuits to ("", "").
func TestResolveFixupPriorDiff_Unconfigured_ReturnsEmpty(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	t.Run("nil AuditRepo", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", TraceStore: &priorDiffTraceStore{}})
		patch, fileList := s.resolveFixupPriorDiff(context.Background(), runID, stageID)
		if patch != "" || fileList != "" {
			t.Errorf("got (%q, %q), want (\"\", \"\")", patch, fileList)
		}
	})

	t.Run("nil TraceStore", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{}})
		patch, fileList := s.resolveFixupPriorDiff(context.Background(), runID, stageID)
		if patch != "" || fileList != "" {
			t.Errorf("got (%q, %q), want (\"\", \"\")", patch, fileList)
		}
	})
}

// TestResolveFixupPriorDiff_AuditListError_ReturnsEmpty: a ListForRunByCategory
// error degrades to ("", "") (best-effort WARN-and-proceed).
func TestResolveFixupPriorDiff_AuditListError_ReturnsEmpty(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	s := New(Config{
		Addr:       "127.0.0.1:0",
		AuditRepo:  &feedbackAuditRepo{listErr: errors.New("audit down")},
		TraceStore: &priorDiffTraceStore{getErr: errors.New("must not be called")},
	})
	patch, fileList := s.resolveFixupPriorDiff(context.Background(), runID, stageID)
	if patch != "" || fileList != "" {
		t.Errorf("got (%q, %q), want (\"\", \"\") on audit list error", patch, fileList)
	}
}

// TestResolveFixupPriorDiff_NoDiffEvent_ReturnsEmpty: a redacted bundle that
// parses but carries no git_diff event (bundle.ExtractDiff → ErrNoDiffEvent)
// degrades to ("", "").
func TestResolveFixupPriorDiff_NoDiffEvent_ReturnsEmpty(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	hash := strings.Repeat("a", 64)
	// A bundle with only a manifest line — no git_diff event.
	ts := &priorDiffTraceStore{body: makeRedactedDiffBundleManifestOnly(t)}
	s := New(Config{
		Addr: "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeTraceUploadedEntry(t, 1, runID, stageID, "redacted", hash)},
		}},
		TraceStore: ts,
	})
	patch, fileList := s.resolveFixupPriorDiff(context.Background(), runID, stageID)
	if patch != "" || fileList != "" {
		t.Errorf("got (%q, %q), want (\"\", \"\") on ErrNoDiffEvent", patch, fileList)
	}
}

// makeRedactedDiffBundleManifestOnly builds a gzipped JSONL bundle with a
// manifest line but no git_diff event, so bundle.ExtractDiff returns
// ErrNoDiffEvent.
func makeRedactedDiffBundleManifestOnly(t *testing.T) []byte {
	t.Helper()
	mdata, err := json.Marshal(bundle.Manifest{BundleSchema: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	line, err := json.Marshal(map[string]any{"seq": 1, "kind": bundle.EventKindManifest, "data": json.RawMessage(mdata)})
	if err != nil {
		t.Fatal(err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

// TestResolveFixupPriorDiff_HappyPath_ReturnsPatchAndFileList: a redacted bundle
// with a git_diff event yields the patch and the rendered changed-file list. The
// patch here is well within maxFixupPriorDiffBytes (the inline-diff path, NOT the
// oversize/absent fallback), so this pins #1724's contract that the changed-file
// list (trigger.FixupPriorDiffFiles) is populated ALONGSIDE the inline patch —
// not only on the fallback — which is what lets writeFixupPriorDiff render the
// concern-relevant focus block on every fix-up dispatch.
func TestResolveFixupPriorDiff_HappyPath_ReturnsPatchAndFileList(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	hash := strings.Repeat("a", 64)
	const patch = "diff --git a/x.go b/x.go\n@@ -1 +1 @@\n+changed\n"
	ts := &priorDiffTraceStore{
		body: makeRedactedDiffBundle(t, patch, []map[string]string{
			{"path": "x.go", "status": "modified"},
		}),
	}
	s := New(Config{
		Addr: "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeTraceUploadedEntry(t, 1, runID, stageID, "redacted", hash)},
		}},
		TraceStore: ts,
	})
	gotPatch, gotFiles := s.resolveFixupPriorDiff(context.Background(), runID, stageID)
	if gotPatch != patch {
		t.Errorf("patch = %q, want %q", gotPatch, patch)
	}
	// The patch is small enough to inline, yet the file list is STILL returned —
	// the always-populated (not fallback-only) contract #1724 depends on.
	if len(patch) > 24*1024 {
		t.Fatalf("fixture patch unexpectedly over the inline cap: %d", len(patch))
	}
	if !strings.Contains(gotFiles, "x.go") {
		t.Errorf("file list = %q, want it to contain %q even on the inline-patch path", gotFiles, "x.go")
	}
}

// TestGetStagePrompt_Implement_FixupAllowCreate_Folded confirms an operator-
// declared net-new file (allow_create, #823) is folded into the effective
// scope.files — the exact set the runner's #818 created-out-of-scope gate diffs
// against — on TOP of the retained full plan scope (#1314, mode 4). The plan
// file is retained, the allow_create file is present, and an undeclared file is
// still absent so the #818 silent-strip hole stays closed.
func TestGetStagePrompt_Implement_FixupAllowCreate_Folded(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{
		{Severity: planreview.SeverityMedium, Category: "scope", Note: "extract the helper into a new file"},
	}
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {makeFixupEntryWithAllowCreate(runID, implStageID, concerns, []string{"backend/internal/server/helper.go"})},
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	paths := map[string]bool{}
	for _, f := range resp.ScopeFiles {
		paths[f.Path] = true
	}
	// The declared net-new file is folded into the effective scope (allow_create
	// surface).
	if !paths["backend/internal/server/helper.go"] {
		t.Errorf("allow_create file missing from scope_files: %+v", resp.ScopeFiles)
	}
	// The full plan scope is RETAINED (#1314): the plan file is present on TOP of
	// the allow_create fold.
	if !paths["backend/internal/server/prompt.go"] {
		t.Errorf("approved-plan file missing from scope_files (full scope must be retained): %+v", resp.ScopeFiles)
	}
	// An undeclared path is NOT in the effective scope — the #818 gate would
	// still trip for it (the silent-strip hole stays closed).
	if paths["backend/internal/server/undeclared.go"] {
		t.Errorf("undeclared path leaked into scope_files: %+v", resp.ScopeFiles)
	}
}

// TestGetStagePrompt_Implement_NoScopeFilesWhenPlanMissing confirms the
// scope_files field is omitted when no approved plan is available, so
// the runner falls back to `git add -A`.
func TestGetStagePrompt_Implement_NoScopeFilesWhenPlanMissing(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)
	rr.runRow = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ScopeFiles != nil {
		t.Errorf("scope_files = %+v, want nil/omitted when plan missing", resp.ScopeFiles)
	}
}

// TestGetStagePrompt_DecomposedChild_ScopeConstraintInjected verifies that
// when a child run has DecomposedFrom set and a matching IssueContext, the
// implement-stage prompt contains a SCOPE CONSTRAINT block with this child's
// scope_hint and the sibling's scope_hint (#541).
func TestGetStagePrompt_DecomposedChild_ScopeConstraintInjected(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	parentRunID := uuid.New()
	childRunID := uuid.New()
	parentPlanStageID := uuid.New()
	childStageID := uuid.New()

	// Build a standard_v1 plan artifact with a two-sub-plan decomposition.
	parentPlan := &plan.Plan{
		PlanVersion: "standard_v1",
		Summary:     "parent plan",
		Verification: plan.Verification{
			TestStrategy: "ts",
			RollbackPlan: "rb",
		},
		Decomposition: &plan.Decomposition{
			Rationale: "scope split",
			SubPlans: []plan.SubPlanSummary{
				{Title: "Part A title", ScopeHint: "Implement Part A in pkg/a.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
				{Title: "Part B title", ScopeHint: "Implement Part B in pkg/b.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
			},
		},
	}
	planBytes, err := json.Marshal(parentPlan)
	if err != nil {
		t.Fatalf("marshal parent plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       parentPlanStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	// Seed parent run with a plan stage.
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		parentRunID: {
			{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan},
		},
	}
	rr.getRuns[parentRunID] = &run.Run{
		ID:   parentRunID,
		Repo: "o/r",
	}

	// Child run: DecomposedFrom=parentRunID, linked to Part A by SliceIndex=0
	// (the durable linkage, #1721) — the IssueContext.Body header is no longer
	// what binds the child to its sub-plan.
	sliceIdx := 0
	childBody := "## Part A title\n\nImplement Part A in pkg/a.\n\n---\n*Decomposed sub-plan.*"
	rr.getRuns[childRunID] = &run.Run{
		ID:             childRunID,
		Repo:           "o/r",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerCLI,
		ParentRunID:    &parentRunID,
		DecomposedFrom: &parentRunID,
		SliceIndex:     &sliceIdx,
		IssueContext: &run.IssueContext{
			Title: "Part A title",
			Body:  childBody,
		},
	}
	rr.getStages[childStageID] = &run.Stage{
		ID:    childStageID,
		RunID: childRunID,
		Type:  run.StageTypeImplement,
	}

	priv, _ := sf.issue(t, childRunID)

	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, childRunID, childStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, want := range []string{
		"SCOPE CONSTRAINT",
		"Implement Part A in pkg/a.",
		"Implement Part B in pkg/b.",
		"do NOT modify code in sibling scope",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
}

// TestGetStagePrompt_DecomposedChild_ScopeFiles is the cross-boundary seam
// test for #676: it threads a per-sub-plan scope.files slice through schema
// validation -> backend plan domain type -> the prompt-response wire payload
// (the field the runner's scope_handoff/scope_drift consumer reads), and
// asserts the child's prompt response carries the MATCHED sub-plan's slice,
// not the parent's full union. The fail-loud subtest asserts a sub-plan
// without scope now returns 409 decomposed_scope_unresolved rather than
// silently inheriting the parent's full scope.files (#1721).
func TestGetStagePrompt_DecomposedChild_ScopeFiles(t *testing.T) {
	// Parent decomposed plan: full scope is the union (a.go, b.go), but each
	// sub-plan carries its own narrower slice. Part B intentionally omits
	// scope to exercise the fail-loud path.
	newParentPlan := func() *plan.Plan {
		return &plan.Plan{
			PlanVersion: "standard_v1",
			Summary:     "parent plan",
			Scope: plan.Scope{
				Files: []plan.ScopeFile{
					{Path: "pkg/a/a.go", Operation: plan.FileOpCreate},
					{Path: "pkg/b/b.go", Operation: plan.FileOpModify},
				},
			},
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Decomposition: &plan.Decomposition{
				Rationale: "scope split",
				SubPlans: []plan.SubPlanSummary{
					{
						Title:     "Part A title",
						ScopeHint: "Implement Part A in pkg/a.",
						Scope: &plan.Scope{
							Files: []plan.ScopeFile{
								{Path: "pkg/a/a.go", Operation: plan.FileOpCreate},
							},
						},
					},
					{
						Title:     "Part B title",
						ScopeHint: "Implement Part B in pkg/b.",
						// No Scope — must fall back to the parent's full scope.
					},
				},
			},
		}
	}

	// seedChildPrompt seeds a parent plan artifact + a decomposed child run
	// linked to sub-plan sliceIdx (the durable SliceIndex linkage, #1721),
	// then fetches the child's implement-stage prompt response recorder.
	seedChildPrompt := func(t *testing.T, sliceIdx int) *httptest.ResponseRecorder {
		t.Helper()
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		parentRunID := uuid.New()
		childRunID := uuid.New()
		parentPlanStageID := uuid.New()
		childStageID := uuid.New()

		planBytes, err := json.Marshal(newParentPlan())
		if err != nil {
			t.Fatalf("marshal parent plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       parentPlanStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			parentRunID: {
				{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan},
			},
		}
		rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}

		idx := sliceIdx
		rr.getRuns[childRunID] = &run.Run{
			ID:             childRunID,
			Repo:           "o/r",
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerCLI,
			ParentRunID:    &parentRunID,
			DecomposedFrom: &parentRunID,
			SliceIndex:     &idx,
		}
		rr.getStages[childStageID] = &run.Stage{
			ID:    childStageID,
			RunID: childRunID,
			Type:  run.StageTypeImplement,
		}

		priv, _ := sf.issue(t, childRunID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		return promptRequest(t, s, childRunID, childStageID, priv, "")
	}

	scopePaths := func(sfs []scopeFile) []string {
		out := make([]string, 0, len(sfs))
		for _, f := range sfs {
			out = append(out, f.Path)
		}
		return out
	}

	t.Run("sub-plan scope auto-includes coupled _test.go", func(t *testing.T) {
		// Part A's slice is {pkg/a/a.go (create)}; the fold (#1083) must add
		// pkg/a/a_test.go so the coupled unit tests are in-scope for the slice
		// that owns the code, while still excluding the parent union's pkg/b.
		w := seedChildPrompt(t, 0)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := scopePaths(resp.ScopeFiles)
		want := []string{"pkg/a/a.go", "pkg/a/a_test.go"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("scope_files = %v, want the sub-plan's slice plus its coupled test sibling %v (NOT the parent union)", got, want)
		}
	})

	t.Run("sub-plan without scope fails closed with 409", func(t *testing.T) {
		// Part B (slice 1) carries no scope. Under #1721 the child no longer
		// inherits the parent's full scope — it fails closed at the dispatch
		// surface rather than fanning out an unscoped child.
		w := seedChildPrompt(t, 1)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertDecomposedScopeUnresolved(t, w, 1)
	})
}

// assertDecomposedScopeUnresolved asserts a prompt-endpoint recorder carries a
// 409 decomposed_scope_unresolved error naming a non-empty run_id, the given
// slice_index, and a parent_run_id detail (#1721).
func assertDecomposedScopeUnresolved(t *testing.T, w *httptest.ResponseRecorder, wantSlice int) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v\n%s", err, w.Body.String())
	}
	if body.Error.Code != "decomposed_scope_unresolved" {
		t.Errorf("error.code = %q, want decomposed_scope_unresolved\n%s", body.Error.Code, w.Body.String())
	}
	if rid, _ := body.Error.Details["run_id"].(string); rid == "" {
		t.Errorf("error.details.run_id empty, want the child run id\n%s", w.Body.String())
	}
	if _, ok := body.Error.Details["parent_run_id"]; !ok {
		t.Errorf("error.details missing parent_run_id\n%s", w.Body.String())
	}
	// JSON numbers decode to float64.
	if got, _ := body.Error.Details["slice_index"].(float64); int(got) != wantSlice {
		t.Errorf("error.details.slice_index = %v, want %d\n%s", body.Error.Details["slice_index"], wantSlice, w.Body.String())
	}
}

// TestGetStagePrompt_DecomposedScope_FailLoud is the #1721 fail-loud guard: a
// decomposed child whose slice scope cannot be resolved returns 409
// decomposed_scope_unresolved at BOTH prompt endpoints rather than silently
// inheriting the parent's full scope. It also pins the campaign-minted shape
// (nil IssueContext, SliceIndex set) narrowing correctly, and a non-decomposed
// control keeping full scope with no 409.
func TestGetStagePrompt_DecomposedScope_FailLoud(t *testing.T) {
	// Parent plan: two scoped sub-plans (union a.go, b.go) plus a top-level
	// scope for the non-decomposed control.
	newParentPlan := func() *plan.Plan {
		return &plan.Plan{
			PlanVersion: "standard_v1",
			Summary:     "parent plan",
			Scope: plan.Scope{
				Files: []plan.ScopeFile{
					{Path: "pkg/a/a.go", Operation: plan.FileOpModify},
					{Path: "pkg/b/b.go", Operation: plan.FileOpModify},
				},
			},
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Decomposition: &plan.Decomposition{
				Rationale: "scope split",
				SubPlans: []plan.SubPlanSummary{
					{Title: "Part A title", ScopeHint: "Implement Part A.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
					{Title: "Part B title", ScopeHint: "Implement Part B.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
				},
			},
		}
	}

	// seed wires a parent plan artifact + a child run whose shape the caller
	// mutates, and returns the server + child stage id for hitting either
	// prompt endpoint. childMut receives the child run row and its parent id.
	seed := func(t *testing.T, childMut func(child *run.Run, parentRunID uuid.UUID)) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey) {
		t.Helper()
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		parentRunID := uuid.New()
		childRunID := uuid.New()
		parentPlanStageID := uuid.New()
		childStageID := uuid.New()

		planBytes, err := json.Marshal(newParentPlan())
		if err != nil {
			t.Fatalf("marshal parent plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       parentPlanStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}
		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			parentRunID: {{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan}},
		}
		rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}

		child := &run.Run{
			ID:            childRunID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
			// ParentRunID lets loadApprovedPlanForRun walk up to the parent's
			// decomposed plan artifact (real fan-out children set both this and
			// DecomposedFrom). childMut supplies DecomposedFrom + SliceIndex.
			ParentRunID: &parentRunID,
		}
		childMut(child, parentRunID)
		rr.getRuns[childRunID] = child
		rr.getStages[childStageID] = &run.Stage{ID: childStageID, RunID: childRunID, Type: run.StageTypeImplement}

		priv, _ := sf.issue(t, childRunID)
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art})
		s.promptIssueGetterOverride = &stubIssueGetter{}
		return s, childRunID, childStageID, priv
	}

	scopePaths := func(sfs []scopeFile) []string {
		out := make([]string, 0, len(sfs))
		for _, f := range sfs {
			out = append(out, f.Path)
		}
		return out
	}

	t.Run("campaign-minted shape (nil IssueContext) narrows to its slice", func(t *testing.T) {
		// This is the exact regression shape (#1721): DecomposedFrom set,
		// SliceIndex set, IssueContext nil — which previously fell through to
		// the parent's full scope.
		s, _, childStageID, priv := seed(t, func(child *run.Run, parentRunID uuid.UUID) {
			idx := 0
			child.DecomposedFrom = &parentRunID
			child.SliceIndex = &idx
			child.IssueContext = nil
		})
		w := promptRequest(t, s, uuid.Nil, childStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := scopePaths(resp.ScopeFiles)
		want := []string{"pkg/a/a.go", "pkg/a/a_test.go"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("scope_files = %v, want the slice-0 narrowing %v (NOT the parent union)", got, want)
		}
	})

	t.Run("out-of-range SliceIndex fails closed on /prompt", func(t *testing.T) {
		s, _, childStageID, priv := seed(t, func(child *run.Run, parentRunID uuid.UUID) {
			idx := 7 // only 2 sub-plans exist
			child.DecomposedFrom = &parentRunID
			child.SliceIndex = &idx
		})
		w := promptRequest(t, s, uuid.Nil, childStageID, priv, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertDecomposedScopeUnresolved(t, w, 7)
	})

	t.Run("out-of-range SliceIndex fails closed on /prompt-render", func(t *testing.T) {
		s, _, childStageID, _ := seed(t, func(child *run.Run, parentRunID uuid.UUID) {
			idx := 7
			child.DecomposedFrom = &parentRunID
			child.SliceIndex = &idx
		})
		w := promptRenderRequest(t, s, childStageID)
		if w.Code != http.StatusConflict {
			t.Fatalf("render status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertDecomposedScopeUnresolved(t, w, 7)
	})

	t.Run("nil-scope slice fails closed on /prompt-render", func(t *testing.T) {
		// Slice 1 (Part B) is scoped in newParentPlan, so build a bespoke
		// parent whose slice-1 carries nil Scope to prove the render surface
		// also fails closed on an empty-scope match.
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()
		parentRunID := uuid.New()
		childRunID := uuid.New()
		parentPlanStageID := uuid.New()
		childStageID := uuid.New()
		p := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "parent plan",
			Scope:        plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}},
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Decomposition: &plan.Decomposition{
				Rationale: "scope split",
				SubPlans: []plan.SubPlanSummary{
					{Title: "Part A title", ScopeHint: "A", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
					{Title: "Part B title", ScopeHint: "B"}, // nil Scope
				},
			},
		}
		planBytes, _ := json.Marshal(p)
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{StageID: parentPlanStageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: planBytes}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}
		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{parentRunID: {{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan}}}
		rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}
		idx := 1
		rr.getRuns[childRunID] = &run.Run{ID: childRunID, Repo: "o/r", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI, ParentRunID: &parentRunID, DecomposedFrom: &parentRunID, SliceIndex: &idx}
		rr.getStages[childStageID] = &run.Stage{ID: childStageID, RunID: childRunID, Type: run.StageTypeImplement}
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRenderRequest(t, s, childStageID)
		if w.Code != http.StatusConflict {
			t.Fatalf("render status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertDecomposedScopeUnresolved(t, w, 1)
	})

	t.Run("decomposed child of a decomposition-less plan fails closed at both endpoints", func(t *testing.T) {
		// A decomposed child (DecomposedFrom + SliceIndex set) whose loadable
		// parent plan carries NO decomposition. matchDecomposedSubPlan returns
		// (nil, -1) for the nil-decomposition plan, so the guard must fail closed
		// rather than fall through to the plan's top-level scope — the silent
		// full-scope fallback the approval condition required gone (#1721).
		seedNoDecomp := func(t *testing.T) (*Server, uuid.UUID, ed25519.PrivateKey) {
			t.Helper()
			rr := newPromptRunRepo()
			sf := newSigningFake()
			art := newFakeArtifactRepo()
			parentRunID := uuid.New()
			childRunID := uuid.New()
			parentPlanStageID := uuid.New()
			childStageID := uuid.New()
			// Parent plan with a top-level scope but NO Decomposition block.
			p := &plan.Plan{
				PlanVersion:  "standard_v1",
				Summary:      "parent plan without decomposition",
				Scope:        plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}, {Path: "pkg/b/b.go", Operation: plan.FileOpModify}}},
				Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			}
			planBytes, _ := json.Marshal(p)
			sv := "standard_v1"
			if _, err := art.Create(context.Background(), artifact.CreateParams{StageID: parentPlanStageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: planBytes}); err != nil {
				t.Fatalf("seed plan artifact: %v", err)
			}
			rr.stagesByRunID = map[uuid.UUID][]*run.Stage{parentRunID: {{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan}}}
			rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}
			idx := 0
			rr.getRuns[childRunID] = &run.Run{ID: childRunID, Repo: "o/r", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI, ParentRunID: &parentRunID, DecomposedFrom: &parentRunID, SliceIndex: &idx}
			rr.getStages[childStageID] = &run.Stage{ID: childStageID, RunID: childRunID, Type: run.StageTypeImplement}
			priv, _ := sf.issue(t, childRunID)
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art})
			s.promptIssueGetterOverride = &stubIssueGetter{}
			return s, childStageID, priv
		}

		s, childStageID, priv := seedNoDecomp(t)
		w := promptRequest(t, s, uuid.Nil, childStageID, priv, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("/prompt status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertDecomposedScopeUnresolved(t, w, 0)

		s2, childStageID2, _ := seedNoDecomp(t)
		wr := promptRenderRequest(t, s2, childStageID2)
		if wr.Code != http.StatusConflict {
			t.Fatalf("/prompt-render status = %d, want 409:\n%s", wr.Code, wr.Body.String())
		}
		assertDecomposedScopeUnresolved(t, wr, 0)
	})

	t.Run("nil-SliceIndex child of a decomposed plan fails closed at both endpoints", func(t *testing.T) {
		// A decomposed child (DecomposedFrom set) with NO persisted SliceIndex
		// that resolves — via the parent walk — to a plan carrying a
		// Decomposition is a fan-out child that lost its slice link:
		// matchDecomposedSubPlan treats a nil index as unlinked, so the guard
		// fails closed (slice_index -1) rather than falling through to the
		// parent's full top-level scope — the silent full-scope fallback the
		// approval condition required gone, not merely bypassed (#1721). The
		// orchestrator stamps SliceIndex on every real fan-out child, so this
		// shape is unreachable in production, but the handler must fail closed if
		// it ever appears rather than reopen the #1669 full-scope binding. (A
		// nil-SliceIndex child whose resolved plan has NO decomposition is a
		// standalone child with its own top-level plan — see seed's ParentRunID
		// walk lands on a decomposed plan here — and keeps that scope instead.)
		s, _, childStageID, priv := seed(t, func(child *run.Run, parentRunID uuid.UUID) {
			child.DecomposedFrom = &parentRunID
			// SliceIndex intentionally left nil.
		})
		w := promptRequest(t, s, uuid.Nil, childStageID, priv, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("/prompt status = %d, want 409:\n%s", w.Code, w.Body.String())
		}
		assertDecomposedScopeUnresolved(t, w, -1)

		s2, _, childStageID2, _ := seed(t, func(child *run.Run, parentRunID uuid.UUID) {
			child.DecomposedFrom = &parentRunID
		})
		wr := promptRenderRequest(t, s2, childStageID2)
		if wr.Code != http.StatusConflict {
			t.Fatalf("/prompt-render status = %d, want 409:\n%s", wr.Code, wr.Body.String())
		}
		assertDecomposedScopeUnresolved(t, wr, -1)
	})

	t.Run("non-decomposed control keeps full scope, no 409", func(t *testing.T) {
		s, _, childStageID, priv := seed(t, func(child *run.Run, _ uuid.UUID) {
			// DecomposedFrom nil → ordinary run; never touches the require path.
		})
		w := promptRequest(t, s, uuid.Nil, childStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := scopePaths(resp.ScopeFiles)
		want := []string{"pkg/a/a.go", "pkg/b/b.go"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("scope_files = %v, want the parent's full scope %v", got, want)
		}
	})
}

// TestResolveDecomposedScope_DisjointSlices is the #1669 server-resolution
// confinement guard: given a decomposed parent plan whose sub-plans declare
// disjoint per-slice scope.files, each child's resolveDecomposedScopeFiles
// narrows to exactly its slice (plus the coupled _test.go sibling), the
// per-child narrowed sets are pairwise DISJOINT, the declared slice files
// union back to the parent scope, and resolveDecomposedScopeConstraint carries
// the same slice files. This is the primary regression that each fan-out child
// is confined to its slice — not the whole plan.
func TestResolveDecomposedScope_DisjointSlices(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := &plan.Plan{
		PlanVersion: "standard_v1",
		Summary:     "parent plan",
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "pkg/a/a.go", Operation: plan.FileOpModify},
				{Path: "pkg/b/b.go", Operation: plan.FileOpModify},
				{Path: "pkg/c/c.go", Operation: plan.FileOpModify},
			},
		},
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Decomposition: &plan.Decomposition{
			Rationale: "scope split",
			SubPlans: []plan.SubPlanSummary{
				{Title: "Part A title", ScopeHint: "Implement Part A.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
				{Title: "Part B title", ScopeHint: "Implement Part B.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
				{Title: "Part C title", ScopeHint: "Implement Part C.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/c/c.go", Operation: plan.FileOpModify}}}},
			},
		},
	}

	childFor := func(title string, idx int) *run.Run {
		sliceIdx := idx
		return &run.Run{
			ID:             uuid.New(),
			Repo:           "o/r",
			ParentRunID:    &parentRunID,
			DecomposedFrom: &parentRunID,
			SliceIndex:     &sliceIdx,
			IssueContext: &run.IssueContext{
				Title: title,
				Body:  "## " + title + "\n\nslice body\n\n---\n*Decomposed sub-plan.*",
			},
		}
	}

	s := New(Config{Addr: "127.0.0.1:0"})
	ctx := context.Background()

	type slice struct {
		title    string
		wantFile string
	}
	slices := []slice{
		{"Part A title", "pkg/a/a.go"},
		{"Part B title", "pkg/b/b.go"},
		{"Part C title", "pkg/c/c.go"},
	}

	narrowedSets := make([][]string, 0, len(slices))
	unionDeclared := map[string]struct{}{}
	for i, sl := range slices {
		child := childFor(sl.title, i)

		// (a) resolveDecomposedScopeFiles narrows to the slice + its coupled test.
		gotFiles := scopePathsList(s.resolveDecomposedScopeFiles(ctx, child, parentPlan, nil))
		wantFiles := []string{sl.wantFile, coupledTestPath(sl.wantFile)}
		if !reflect.DeepEqual(gotFiles, wantFiles) {
			t.Errorf("%s: resolveDecomposedScopeFiles = %v, want its slice + coupled test %v", sl.title, gotFiles, wantFiles)
		}
		narrowedSets = append(narrowedSets, gotFiles)

		// (c) resolveDecomposedScopeConstraint carries the declared slice files.
		sc := s.resolveDecomposedScopeConstraint(ctx, child, parentPlan, nil, nil)
		if sc == nil {
			t.Fatalf("%s: resolveDecomposedScopeConstraint returned nil", sl.title)
		}
		if !reflect.DeepEqual(sc.ScopeFiles, []string{sl.wantFile}) {
			t.Errorf("%s: constraint.ScopeFiles = %v, want %v", sl.title, sc.ScopeFiles, []string{sl.wantFile})
		}
		for _, f := range sc.ScopeFiles {
			unionDeclared[f] = struct{}{}
		}
	}

	// (b) the per-child narrowed sets are pairwise disjoint.
	seen := map[string]string{}
	for i, set := range narrowedSets {
		for _, f := range set {
			if prev, dup := seen[f]; dup {
				t.Errorf("file %q appears in slice %q and slice %d — narrowed sets must be disjoint", f, prev, i)
			}
			seen[f] = slices[i].title
		}
	}

	// (c cont.) the declared slice files union back to the parent scope.
	wantUnion := map[string]struct{}{"pkg/a/a.go": {}, "pkg/b/b.go": {}, "pkg/c/c.go": {}}
	if !reflect.DeepEqual(unionDeclared, wantUnion) {
		t.Errorf("union of declared slice files = %v, want the parent scope %v", unionDeclared, wantUnion)
	}
}

// scopePathsList extracts the ordered paths from a []scopeFile.
func scopePathsList(sfs []scopeFile) []string {
	out := make([]string, 0, len(sfs))
	for _, f := range sfs {
		out = append(out, f.Path)
	}
	return out
}

// coupledTestPath returns the _test.go sibling of a non-test .go path.
func coupledTestPath(p string) string {
	return strings.TrimSuffix(p, ".go") + "_test.go"
}

// TestCoupledTestSiblings exercises the pure stem-sibling derivation behind
// the decomposed-child scope auto-fold (#1083): a non-test .go entry yields
// its _test.go sibling, a _test.go entry yields nothing, non-.go and
// delete-operation entries are skipped, nested dirs produce correct paths,
// and duplicate siblings collapse in first-seen order.
func TestCoupledTestSiblings(t *testing.T) {
	tests := []struct {
		name  string
		files []scopeFile
		want  []string
	}{
		{
			name:  "non-test go yields sibling",
			files: []scopeFile{{Path: "pkg/a/a.go", Operation: "create"}},
			want:  []string{"pkg/a/a_test.go"},
		},
		{
			name:  "test file yields nothing",
			files: []scopeFile{{Path: "pkg/a/a_test.go", Operation: "modify"}},
			want:  nil,
		},
		{
			name:  "non-go ignored",
			files: []scopeFile{{Path: "docs/x.yaml", Operation: "modify"}},
			want:  nil,
		},
		{
			name:  "delete operation skipped",
			files: []scopeFile{{Path: "pkg/a/a.go", Operation: "delete"}},
			want:  nil,
		},
		{
			name: "nested dirs and mixed packages",
			files: []scopeFile{
				{Path: "backend/internal/server/plan.go", Operation: "modify"},
				{Path: "backend/internal/run/run.go", Operation: "create"},
			},
			want: []string{
				"backend/internal/server/plan_test.go",
				"backend/internal/run/run_test.go",
			},
		},
		{
			name: "duplicate source files collapse",
			files: []scopeFile{
				{Path: "pkg/a/a.go", Operation: "create"},
				{Path: "pkg/a/a.go", Operation: "modify"},
			},
			want: []string{"pkg/a/a_test.go"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := coupledTestSiblings(tt.files)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("coupledTestSiblings = %v, want %v", got, tt.want)
			}
		})
	}

	// dedup against an already-scoped sibling is foldScopePaths' job: a
	// _test.go already in scope must not be duplicated by the fold.
	t.Run("already-scoped sibling not duplicated", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0"})
		in := []scopeFile{
			{Path: "pkg/a/a.go", Operation: "create"},
			{Path: "pkg/a/a_test.go", Operation: "modify"},
		}
		got := s.foldScopePaths(context.Background(), in, coupledTestSiblings(in), "coupled-test-sibling")
		if len(got) != 2 {
			t.Fatalf("folded scope = %v, want no duplicate of the already-scoped _test.go", got)
		}
	})
}

// makeApproveWithCommentEntry builds an approval_submitted audit entry with
// decision=approve and a non-empty operator comment (the approve-with-
// conditions text loadApprovalConditions reads).
func makeApproveWithCommentEntry(runID uuid.UUID, comment string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision": "approve",
		"comment":  comment,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

// makePlanReusedFromEntry builds a plan_reused_from audit entry carrying the
// #1229 exempted_paths + resume reason — the durable record the recovery
// prompt builder reads back.
func makePlanReusedFromEntry(runID uuid.UUID, exempted []scopeExemption, reason string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"parent_run_id":           uuid.New().String(),
		"parent_failure_category": "B",
		"source":                  "operator_recovery",
		"exempted_paths":          exempted,
		"reason":                  reason,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: CategoryPlanReusedFrom, RunID: &rid, Payload: payload}
}

func TestResolveRecoveryScopeExemptions(t *testing.T) {
	runID := uuid.New()
	want := []scopeExemption{{Path: "backend/a.go", Reason: "unchanged on this slice"}}

	t.Run("returns the run's exempted_paths", func(t *testing.T) {
		s := newFeedbackServer(t, nil, map[uuid.UUID][]*audit.Entry{
			runID: {makePlanReusedFromEntry(runID, want, "recover")},
		})
		got := s.resolveRecoveryScopeExemptions(context.Background(), runID)
		if len(got) != 1 || got[0] != want[0] {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("absent plan_reused_from returns nil", func(t *testing.T) {
		s := newFeedbackServer(t, nil, nil)
		if got := s.resolveRecoveryScopeExemptions(context.Background(), runID); got != nil {
			t.Errorf("got %+v, want nil (no plan_reused_from)", got)
		}
	})

	t.Run("plan_reused_from with no exemptions returns nil", func(t *testing.T) {
		s := newFeedbackServer(t, nil, map[uuid.UUID][]*audit.Entry{
			runID: {makePlanReusedFromEntry(runID, nil, "recover")},
		})
		if got := s.resolveRecoveryScopeExemptions(context.Background(), runID); got != nil {
			t.Errorf("got %+v, want nil (no exempted_paths)", got)
		}
	})
}

func TestLoadRecoveryResumeReason(t *testing.T) {
	runID := uuid.New()

	t.Run("returns the resume reason", func(t *testing.T) {
		s := newFeedbackServer(t, nil, map[uuid.UUID][]*audit.Entry{
			runID: {makePlanReusedFromEntry(runID, nil, "steer the recovery here")},
		})
		got := s.loadRecoveryResumeReason(context.Background(), runID)
		if got == nil || *got != "steer the recovery here" {
			t.Errorf("got %v, want the resume reason", got)
		}
	})

	t.Run("absent plan_reused_from returns nil", func(t *testing.T) {
		s := newFeedbackServer(t, nil, nil)
		if got := s.loadRecoveryResumeReason(context.Background(), runID); got != nil {
			t.Errorf("got %q, want nil", *got)
		}
	})

	t.Run("empty/whitespace reason returns nil", func(t *testing.T) {
		s := newFeedbackServer(t, nil, map[uuid.UUID][]*audit.Entry{
			runID: {makePlanReusedFromEntry(runID, nil, "   ")},
		})
		if got := s.loadRecoveryResumeReason(context.Background(), runID); got != nil {
			t.Errorf("got %q, want nil (whitespace reason)", *got)
		}
	})
}

func TestAppendRecoveryResumeReason(t *testing.T) {
	conditions := "Inherited approve-with-conditions text."
	reason := "Recover with the declared file unchanged."

	t.Run("nil reason leaves conditions unchanged", func(t *testing.T) {
		got := appendRecoveryResumeReason(&conditions, nil)
		if got != &conditions {
			t.Errorf("got %v, want the original conditions pointer unchanged", got)
		}
	})

	t.Run("nil conditions yields the labeled reason", func(t *testing.T) {
		got := appendRecoveryResumeReason(nil, &reason)
		if got == nil || *got != "Recovery directive (resume_run reason): "+reason {
			t.Errorf("got %v, want the labeled reason", got)
		}
	})

	t.Run("both combine conditions then reason", func(t *testing.T) {
		got := appendRecoveryResumeReason(&conditions, &reason)
		want := conditions + "\n\nRecovery directive (resume_run reason): " + reason
		if got == nil || *got != want {
			t.Errorf("got %v, want %q", got, want)
		}
	})
}

// TestGetStagePrompt_Implement_RecoveryScopeExemptionsAndReason crosses the
// plan_reused_from audit → implement prompt-response path (#1229) on BOTH
// build paths (the signed /prompt and the SPA /prompt-render): the recovery
// run's exempt_scope_files surface in resp.ScopeExemptions and the resume
// reason renders into the binding "Approval conditions" block (Part D). A
// control run with no plan_reused_from leaves both empty/absent.
func TestGetStagePrompt_Implement_RecoveryScopeExemptionsAndReason(t *testing.T) {
	const exemptPath = "backend/internal/server/handlers.go"
	const resumeReason = "Recover leaving the declared file unchanged on this slice."

	buildServer := func(t *testing.T, withReuse bool) (*Server, *promptRunRepo, *signingFake, uuid.UUID, uuid.UUID) {
		t.Helper()
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		runID := uuid.New()
		planStageID := uuid.New()
		implStageID := uuid.New()

		p := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "recoverable plan",
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Scope: plan.Scope{
				Files: []plan.ScopeFile{{Path: exemptPath, Operation: plan.FileOpModify}},
			},
		}
		planBytes, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       planStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {
				{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
				{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
			},
		}
		rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		auditByRun := map[uuid.UUID][]*audit.Entry{}
		if withReuse {
			auditByRun[runID] = []*audit.Entry{
				makePlanReusedFromEntry(runID,
					[]scopeExemption{{Path: exemptPath, Reason: "declared but unchanged"}}, resumeReason),
			}
		}

		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}
		return s, rr, sf, runID, implStageID
	}

	decode := func(t *testing.T, w *httptest.ResponseRecorder) promptResponse {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode prompt: %v", err)
		}
		return resp
	}

	renderRequest := func(t *testing.T, s *Server, stageID uuid.UUID) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/v0/stages/%s/prompt-render", stageID), nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}

	t.Run("recovery run carries exemptions + reason on /prompt", func(t *testing.T) {
		s, _, sf, runID, implStageID := buildServer(t, true)
		priv, _ := sf.issue(t, runID)
		resp := decode(t, promptRequest(t, s, runID, implStageID, priv, ""))
		if len(resp.ScopeExemptions) != 1 || resp.ScopeExemptions[0].Path != exemptPath ||
			resp.ScopeExemptions[0].Reason != "declared but unchanged" {
			t.Errorf("ScopeExemptions = %+v, want the one operator exemption", resp.ScopeExemptions)
		}
		if !strings.Contains(resp.Prompt, resumeReason) {
			t.Errorf("prompt missing the Part D resume reason %q\n---\n%s", resumeReason, resp.Prompt)
		}
	})

	t.Run("recovery run carries exemptions + reason on /prompt-render", func(t *testing.T) {
		s, _, _, _, implStageID := buildServer(t, true)
		resp := decode(t, renderRequest(t, s, implStageID))
		if len(resp.ScopeExemptions) != 1 || resp.ScopeExemptions[0].Path != exemptPath {
			t.Errorf("ScopeExemptions = %+v, want the one operator exemption", resp.ScopeExemptions)
		}
		if !strings.Contains(resp.Prompt, resumeReason) {
			t.Errorf("prompt-render missing the Part D resume reason %q\n---\n%s", resumeReason, resp.Prompt)
		}
	})

	t.Run("non-recovery run has empty ScopeExemptions + no reason", func(t *testing.T) {
		s, _, sf, runID, implStageID := buildServer(t, false)
		priv, _ := sf.issue(t, runID)
		resp := decode(t, promptRequest(t, s, runID, implStageID, priv, ""))
		if len(resp.ScopeExemptions) != 0 {
			t.Errorf("ScopeExemptions = %+v, want empty (no plan_reused_from)", resp.ScopeExemptions)
		}
		if strings.Contains(resp.Prompt, resumeReason) {
			t.Errorf("non-recovery prompt unexpectedly contains the resume reason\n---\n%s", resp.Prompt)
		}
	})
}

// TestGetStagePrompt_ApprovalConditions_DecompositionFallback is the
// integration test for #677: it crosses the audit-load -> handler ->
// rendered-prompt-text path and asserts the parent plan-gate's binding
// approve-with-conditions text propagates into a decomposed child's
// implement prompt (the #558 approval-note delivery, which a child with no
// plan stage of its own would otherwise silently drop). The standalone and
// no-conditions subtests guard the backward-compatible boundaries.
func TestGetStagePrompt_ApprovalConditions_DecompositionFallback(t *testing.T) {
	const parentCondition = "Use the orthogonal-lens reviewer; do NOT touch the legacy adapter."

	// parentPlan carries a two-sub-plan decomposition; the child links to a
	// sub-plan by SliceIndex (matchDecomposedSubPlan, #1721). Each sub-plan
	// declares its own scope so the child resolves rather than failing closed.
	newParentPlan := func() *plan.Plan {
		return &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "parent plan",
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Decomposition: &plan.Decomposition{
				Rationale: "scope split",
				SubPlans: []plan.SubPlanSummary{
					{Title: "Part A title", ScopeHint: "Implement Part A in pkg/a.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
					{Title: "Part B title", ScopeHint: "Implement Part B in pkg/b.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
				},
			},
		}
	}

	// seedDecomposedChild wires a parent plan artifact + a decomposed child run
	// linked to Part A by SliceIndex=0, with the supplied audit entries keyed
	// by run ID, and returns the child's implement-stage prompt response.
	seedDecomposedChild := func(t *testing.T, auditByRun map[uuid.UUID][]*audit.Entry, parentRunID uuid.UUID) promptResponse {
		t.Helper()
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		childRunID := uuid.New()
		parentPlanStageID := uuid.New()
		childStageID := uuid.New()

		planBytes, err := json.Marshal(newParentPlan())
		if err != nil {
			t.Fatalf("marshal parent plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       parentPlanStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			parentRunID: {
				{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan},
			},
		}
		rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}

		sliceIdx := 0
		childBody := "## Part A title\n\nImplement Part A in pkg/a.\n\n---\n*Decomposed sub-plan.*"
		rr.getRuns[childRunID] = &run.Run{
			ID:             childRunID,
			Repo:           "o/r",
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerCLI,
			ParentRunID:    &parentRunID,
			DecomposedFrom: &parentRunID,
			SliceIndex:     &sliceIdx,
			IssueContext: &run.IssueContext{
				Title: "Part A title",
				Body:  childBody,
			},
		}
		rr.getStages[childStageID] = &run.Stage{
			ID:    childStageID,
			RunID: childRunID,
			Type:  run.StageTypeImplement,
		}

		priv, _ := sf.issue(t, childRunID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, childRunID, childStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}

	t.Run("child inherits parent approval conditions", func(t *testing.T) {
		parentRunID := uuid.New()
		resp := seedDecomposedChild(t, map[uuid.UUID][]*audit.Entry{
			parentRunID: {makeApproveWithCommentEntry(parentRunID, parentCondition)},
		}, parentRunID)
		for _, want := range []string{"### Approval conditions", parentCondition} {
			if !strings.Contains(resp.Prompt, want) {
				t.Errorf("child prompt missing %q\n---\n%s", want, resp.Prompt)
			}
		}
	})

	t.Run("child with no parent conditions renders no block", func(t *testing.T) {
		parentRunID := uuid.New()
		// Parent approved with an empty comment → no conditions.
		resp := seedDecomposedChild(t, map[uuid.UUID][]*audit.Entry{
			parentRunID: {makeApproveEntry(parentRunID)},
		}, parentRunID)
		if strings.Contains(resp.Prompt, "### Approval conditions") {
			t.Errorf("child prompt should carry no approval-conditions block:\n%s", resp.Prompt)
		}
	})

	t.Run("standalone run still renders its own conditions", func(t *testing.T) {
		const standaloneCondition = "Cap the retry budget at 2 and keep the timeout drift fix."
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		runID := uuid.New()
		planStageID := uuid.New()
		implStageID := uuid.New()

		standalonePlan := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "standalone plan",
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		}
		planBytes, err := json.Marshal(standalonePlan)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       planStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
		}
		// DecomposedFrom nil → standalone; the helper reads the run's OWN
		// approval_submitted entries with no parent fallback in play.
		rr.getRuns[runID] = &run.Run{
			ID:            runID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
		}
		rr.getStages[implStageID] = &run.Stage{
			ID:    implStageID,
			RunID: runID,
			Type:  run.StageTypeImplement,
		}

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				runID: {makeApproveWithCommentEntry(runID, standaloneCondition)},
			}},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, want := range []string{"### Approval conditions", standaloneCondition} {
			if !strings.Contains(resp.Prompt, want) {
				t.Errorf("standalone prompt missing %q\n---\n%s", want, resp.Prompt)
			}
		}
	})
}

// makeStageRetriedEntry builds a stage_retried audit entry (#1176 fixture)
// recording that the run's implement stage was re-dispatched in place. It does
// not feed the prompt renderer — loadApprovalConditions reads only the
// approval_submitted entry — and exists solely so the fixture faithfully models
// the post-retry_stage state the regression below guards.
func makeStageRetriedEntry(runID uuid.UUID) *audit.Entry {
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: CategoryStageRetried, RunID: &rid}
}

// TestGetStagePrompt_Implement_Retried_ReinjectsApprovalConditions is a
// REGRESSION GUARD, not a test of a retry-specific code branch. It locks the
// invariant that a retried implement stage's prompt is byte-equivalent to first
// dispatch with respect to the operator's #558 approval-condition amendments.
//
// Diagnostic finding (#1176): the issue's premise — that retry_stage DROPS the
// approval conditions and rebuilds the overruled plan — is contradicted by the
// code. The implement prompt-construction path re-injects approval conditions
// purely by runID on EVERY fetch: prompt.go sets
// trigger.ApprovalConditions = s.resolveApprovalConditions(runRow)
// unconditionally in the implement branch, with NO RetryAttempt/SelfRetryCount
// gating and NO first-dispatch prompt snapshot; loadApprovalConditions scans the
// run's approval_submitted audit entries newest-first by runID. Both render
// blocks fire purely on ApprovalConditions != nil. So nothing today consults
// SelfRetryCount when re-injecting — the fixture sets it only to model the
// post-retry state, and this test does not exercise a retry-only path. Evidence
// run 000ae761 predates the #1171/#1185 agent-disregard fix, so #1176 is largely
// a duplicate of #1171 (root cause fixed by #1185) and is converted here into a
// permanent regression guarantee. This test will FAIL if a future prompt-path
// refactor reintroduces retry-conditional gating or a first-dispatch snapshot
// that would let a retry diverge from first dispatch. Cross-reference
// #1171/#1185/#1176.
func TestGetStagePrompt_Implement_Retried_ReinjectsApprovalConditions(t *testing.T) {
	// A distinctive sentinel so its verbatim survival across the retry is
	// unambiguous in the rendered prompt body.
	const condition = "Best-effort POST-create parent linking; record EpicLinkError on failure but still return the created issue."

	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
			},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
	}
	rr.getRuns[runID] = &run.Run{
		ID:            runID,
		Repo:          "o/r",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
	}
	// Model a RETRIED implement stage: SelfRetryCount>0 plus a stage_retried
	// audit entry, i.e. the post-retry_stage state #1176 describes.
	rr.getStages[implStageID] = &run.Stage{
		ID:             implStageID,
		RunID:          runID,
		Type:           run.StageTypeImplement,
		SelfRetryCount: 1,
	}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {
				makeApproveWithCommentEntry(runID, condition),
				makeStageRetriedEntry(runID),
			},
		}},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Both blocks plus the verbatim sentinel must survive the retry.
	for _, want := range []string{
		"### Approval conditions",
		"### Binding conditions — confirm each in your PR Notes",
		condition,
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("retried implement prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}

	// Ordering: the pre-plan "### Approval conditions" block must precede the
	// #1185 tail reinforcement block, mirroring first-dispatch rendering.
	pre := strings.Index(resp.Prompt, "### Approval conditions")
	reinforce := strings.Index(resp.Prompt, "### Binding conditions — confirm each in your PR Notes")
	if pre < 0 || reinforce < 0 || pre >= reinforce {
		t.Errorf("approval-condition blocks out of order: pre-plan idx=%d, reinforcement idx=%d\n---\n%s", pre, reinforce, resp.Prompt)
	}
}

// makeApproveWithScopeFilesEntry builds an approval_submitted audit entry with
// decision=approve carrying the structured add_scope_files slice (#824) that
// loadApprovalAddScopeFiles reads back.
func makeApproveWithScopeFilesEntry(runID uuid.UUID, addScopeFiles []string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision":        "approve",
		"add_scope_files": addScopeFiles,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

// makeApproveWithRemoveScopeFilesEntry builds an approval_submitted audit entry
// with decision=approve carrying the structured remove_scope_files slice (#1726)
// that loadApprovalRemoveScopeFiles reads back.
func makeApproveWithRemoveScopeFilesEntry(runID uuid.UUID, removeScopeFiles []string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision":           "approve",
		"remove_scope_files": removeScopeFiles,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

// TestGetStagePrompt_Implement_AddScopeFilesFoldedIntoScope crosses the full
// #824 seam: persisted approval_submitted.add_scope_files ->
// resolveApprovalAddScopeFiles -> mergeStructuredScopeFiles ->
// promptResponse.ScopeFiles. An approved plan declares one scope file; the
// structured add_scope_files names three the prose fold cannot reach — a
// DIRECTORY (trailing slash), an extensionless ROOT file (go.work), and a
// slash-path with a dotted name — and all four must surface on the rendered
// implement-prompt scope. Subtests pin the empty-scope guard and decomposition-
// parent inheritance.
func TestGetStagePrompt_Implement_AddScopeFilesFoldedIntoScope(t *testing.T) {
	const plannedFile = "backend/internal/server/prompt.go"
	structured := []string{
		"backend/internal/agenteval/testdata/corpus/newcase/", // directory
		"go.work",                  // extensionless repo-root file
		"docs/spec/standard_v1.md", // slash-path with a dotted name
	}

	t.Run("structured paths folded into declared scope", func(t *testing.T) {
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		runID := uuid.New()
		planStageID := uuid.New()
		implStageID := uuid.New()

		p := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "scoped plan",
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
			StageID:       planStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
		}
		rr.getRuns[runID] = &run.Run{
			ID:            runID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
		}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				runID: {makeApproveWithScopeFilesEntry(runID, structured)},
			}},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := make(map[string]bool, len(resp.ScopeFiles))
		for _, f := range resp.ScopeFiles {
			got[f.Path] = true
		}
		for _, want := range append([]string{plannedFile}, structured...) {
			if !got[want] {
				t.Errorf("resp.ScopeFiles missing %q; got %#v", want, resp.ScopeFiles)
			}
		}
	})

	t.Run("plan-missing run is not augmented", func(t *testing.T) {
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		runID := uuid.New()
		implStageID := uuid.New()

		// No plan artifact → empty scope. The structured fold must keep it
		// empty so the runner's git add -A fallback isn't silently narrowed.
		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {}}
		rr.getRuns[runID] = &run.Run{
			ID:            runID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
		}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				runID: {makeApproveWithScopeFilesEntry(runID, structured)},
			}},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ScopeFiles != nil {
			t.Errorf("plan-missing run must keep empty scope, got %#v", resp.ScopeFiles)
		}
	})

	t.Run("decomposed child inherits parent add_scope_files", func(t *testing.T) {
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		parentRunID := uuid.New()
		childRunID := uuid.New()
		parentPlanStageID := uuid.New()
		childStageID := uuid.New()

		// Parent plan declares a decomposition whose slice-0 sub-plan scopes the
		// same file, so the child resolves its slice to a non-empty scope. Post
		// #1721 a decomposed child MUST link to a slice — a decomposition-less
		// parent plan now fails closed rather than inheriting the parent's
		// top-level scope. add_scope_files is keyed to the PARENT run, so the fold
		// must still walk up and land the inherited paths in the child's resolved
		// slice scope.
		parentPlan := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "parent plan",
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Scope: plan.Scope{
				Files: []plan.ScopeFile{{Path: plannedFile, Operation: plan.FileOpModify}},
			},
			Decomposition: &plan.Decomposition{
				Rationale: "scope split",
				SubPlans: []plan.SubPlanSummary{
					{Title: "Part A", ScopeHint: "A", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: plannedFile, Operation: plan.FileOpModify}}}},
				},
			},
		}
		planBytes, err := json.Marshal(parentPlan)
		if err != nil {
			t.Fatalf("marshal parent plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       parentPlanStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			parentRunID: {{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan}},
		}
		rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}
		childSliceIdx := 0
		rr.getRuns[childRunID] = &run.Run{
			ID:             childRunID,
			Repo:           "o/r",
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerCLI,
			ParentRunID:    &parentRunID,
			DecomposedFrom: &parentRunID,
			SliceIndex:     &childSliceIdx,
		}
		rr.getStages[childStageID] = &run.Stage{ID: childStageID, RunID: childRunID, Type: run.StageTypeImplement}

		priv, _ := sf.issue(t, childRunID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			// add_scope_files is keyed to the PARENT run; the child has no
			// gate of its own, so resolveApprovalAddScopeFiles must walk up.
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				parentRunID: {makeApproveWithScopeFilesEntry(parentRunID, structured)},
			}},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, childRunID, childStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := make(map[string]bool, len(resp.ScopeFiles))
		for _, f := range resp.ScopeFiles {
			got[f.Path] = true
		}
		for _, want := range structured {
			if !got[want] {
				t.Errorf("child resp.ScopeFiles missing inherited %q; got %#v", want, resp.ScopeFiles)
			}
		}
	})
}

// TestSubtractScopePaths_RefusesEmptyingNonEmptyScope pins the #1726
// defense-in-depth guard: when a removal would drop every entry of a non-empty
// scope (the plan gate's would-empty check having been skipped in a fail-open
// window), subtractScopePaths retains the FULL scope rather than returning an
// empty set — an empty scope re-enables the runner's `git add -A` fallback and
// disables enforcement.
func TestSubtractScopePaths_RefusesEmptyingNonEmptyScope(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	in := []scopeFile{
		{Path: "backend/a.go", Operation: "modify"},
		{Path: "backend/b.go", Operation: "modify"},
	}
	got := s.subtractScopePaths(context.Background(), in, []string{"backend/a.go", "backend/b.go"}, "test")
	if len(got) != 2 {
		t.Fatalf("subtractScopePaths emptied a non-empty scope: got %#v, want the full scope retained", got)
	}

	// A partial subtraction that leaves at least one entry still applies.
	got = s.subtractScopePaths(context.Background(), in, []string{"backend/a.go"}, "test")
	if len(got) != 1 || got[0].Path != "backend/b.go" {
		t.Fatalf("partial subtraction = %#v, want [backend/b.go]", got)
	}
}

// TestScopeFilesFromApprovedPlanFull pins the #2027 case-1 inclusion helper:
// the top-level scope.files unioned with every decomposition sub_plan slice,
// operations preserved, deduped by path (first-seen op wins), nil for an
// empty/nil plan.
func TestScopeFilesFromApprovedPlanFull(t *testing.T) {
	t.Run("nil plan -> nil", func(t *testing.T) {
		if got := scopeFilesFromApprovedPlanFull(nil); got != nil {
			t.Errorf("nil plan = %#v, want nil", got)
		}
	})

	t.Run("empty scope no decomposition -> nil", func(t *testing.T) {
		if got := scopeFilesFromApprovedPlanFull(&plan.Plan{}); got != nil {
			t.Errorf("empty plan = %#v, want nil", got)
		}
	})

	t.Run("top-level only when no decomposition", func(t *testing.T) {
		p := &plan.Plan{Scope: plan.Scope{Files: []plan.ScopeFile{
			{Path: "a.go", Operation: plan.FileOpModify},
		}}}
		got := scopeFilesFromApprovedPlanFull(p)
		if len(got) != 1 || got[0].Path != "a.go" || got[0].Operation != "modify" {
			t.Fatalf("got %#v, want [{a.go modify}]", got)
		}
	})

	t.Run("union preserves slice operations and dedups first-seen", func(t *testing.T) {
		p := &plan.Plan{
			Scope: plan.Scope{Files: []plan.ScopeFile{
				{Path: "top.go", Operation: plan.FileOpModify},
				{Path: "shared.go", Operation: plan.FileOpModify},
			}},
			Decomposition: &plan.Decomposition{SubPlans: []plan.SubPlanSummary{
				{Scope: &plan.Scope{Files: []plan.ScopeFile{
					{Path: "slice_new.go", Operation: plan.FileOpCreate},
					// Duplicate of a top-level path with a DIFFERENT op — the
					// first-seen (top-level modify) must win.
					{Path: "shared.go", Operation: plan.FileOpCreate},
				}}},
				{Scope: nil}, // nil sub-plan scope is skipped, not a panic.
				{Scope: &plan.Scope{Files: []plan.ScopeFile{
					{Path: "slice_del.go", Operation: plan.FileOpDelete},
				}}},
			}},
		}
		got := scopeFilesFromApprovedPlanFull(p)
		byPath := make(map[string]string, len(got))
		for _, f := range got {
			if _, dup := byPath[f.Path]; dup {
				t.Fatalf("duplicate path %q in %#v", f.Path, got)
			}
			byPath[f.Path] = f.Operation
		}
		want := map[string]string{
			"top.go":       "modify",
			"shared.go":    "modify", // first-seen top-level op wins over slice create
			"slice_new.go": "create",
			"slice_del.go": "delete",
		}
		if len(byPath) != len(want) {
			t.Fatalf("got %#v, want %v", got, want)
		}
		for path, op := range want {
			if byPath[path] != op {
				t.Errorf("%q operation = %q, want %q", path, byPath[path], op)
			}
		}
	})
}

// TestFoldScopeEntries_PreservesOperation pins the #2027 operation-preserving
// fold: a create entry folds as create, an empty operation defaults to modify,
// an already-present path is not duplicated, and #824/#1314's []string
// foldScopePaths stays modify-defaulting for its other callers.
func TestFoldScopeEntries_PreservesOperation(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	in := []scopeFile{{Path: "existing.go", Operation: "modify"}}
	entries := []scopeamendment.PathEntry{
		{Path: "new_create.go", Operation: scopeamendment.OperationCreate},
		{Path: "no_op.go", Operation: ""},          // empty -> modify
		{Path: "existing.go", Operation: "create"}, // already present -> not re-added / not mutated
	}
	got := s.foldScopeEntries(context.Background(), in, entries, "test")
	byPath := make(map[string]string, len(got))
	for _, f := range got {
		byPath[f.Path] = f.Operation
	}
	if len(got) != 3 {
		t.Fatalf("got %d entries %#v, want 3 (no duplicate for existing.go)", len(got), got)
	}
	if byPath["new_create.go"] != "create" {
		t.Errorf("new_create.go op = %q, want create", byPath["new_create.go"])
	}
	if byPath["no_op.go"] != "modify" {
		t.Errorf("no_op.go op = %q, want modify (empty default)", byPath["no_op.go"])
	}
	if byPath["existing.go"] != "modify" {
		t.Errorf("existing.go op = %q, want the original modify (unchanged)", byPath["existing.go"])
	}

	// Empty entries is a no-op; #824/#1314 foldScopePaths still defaults modify.
	if got := s.foldScopeEntries(context.Background(), in, nil, "test"); len(got) != 1 {
		t.Errorf("empty entries mutated scope: %#v", got)
	}
	pathsGot := s.foldScopePaths(context.Background(), in, []string{"str_add.go"}, "test")
	var op string
	for _, f := range pathsGot {
		if f.Path == "str_add.go" {
			op = f.Operation
		}
	}
	if op != "modify" {
		t.Errorf("foldScopePaths op = %q, want modify (byte-identical for #824/#1314 callers)", op)
	}
}

// TestResolveApprovedScopeAmendmentEntries pins the operation-carrying resolver:
// only APPROVED rows for the given stage are returned (operation preserved), a
// ListByRun error degrades to nil, and a nil repo returns nil.
func TestResolveApprovedScopeAmendmentEntries(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	otherStage := uuid.New()

	sa := newFakeScopeAmendmentRepo()
	seed := func(stage uuid.UUID, status scopeamendment.Status, path, op string) {
		id := uuid.New()
		sa.rows[id] = &scopeamendment.Amendment{
			ID: id, RunID: runID, StageID: stage,
			Paths:  []scopeamendment.PathEntry{{Path: path, Operation: op}},
			Status: status,
		}
		sa.order = append(sa.order, id)
	}
	seed(stageID, scopeamendment.StatusApproved, "approved_create.go", scopeamendment.OperationCreate)
	seed(stageID, scopeamendment.StatusPending, "pending.go", scopeamendment.OperationModify)
	seed(stageID, scopeamendment.StatusDenied, "denied.go", scopeamendment.OperationModify)
	seed(otherStage, scopeamendment.StatusApproved, "other_stage.go", scopeamendment.OperationCreate)

	s := New(Config{Addr: "127.0.0.1:0", ScopeAmendmentRepo: sa})
	got := s.resolveApprovedScopeAmendmentEntries(context.Background(), runID, stageID)
	if len(got) != 1 || got[0].Path != "approved_create.go" || got[0].Operation != scopeamendment.OperationCreate {
		t.Fatalf("got %#v, want only [{approved_create.go create}]", got)
	}

	// ListByRun error -> nil (best-effort).
	saErr := newFakeScopeAmendmentRepo()
	saErr.failListOn = 1
	sErr := New(Config{Addr: "127.0.0.1:0", ScopeAmendmentRepo: saErr})
	if got := sErr.resolveApprovedScopeAmendmentEntries(context.Background(), runID, stageID); got != nil {
		t.Errorf("ListByRun error = %#v, want nil", got)
	}

	// Nil repo -> nil.
	sNil := New(Config{Addr: "127.0.0.1:0"})
	if got := sNil.resolveApprovedScopeAmendmentEntries(context.Background(), runID, stageID); got != nil {
		t.Errorf("nil repo = %#v, want nil", got)
	}
}

// TestIsPlanStagelessRecoveryChild pins the #2027 case-1 predicate and each of
// its false branches: no ParentRunID, a decomposition slice (DecomposedFrom
// set), a run with its own plan stage, and a ListStagesForRun error.
func TestIsPlanStagelessRecoveryChild(t *testing.T) {
	newServer := func(rr run.Repository) *Server {
		return New(Config{Addr: "127.0.0.1:0", RunRepo: rr})
	}

	t.Run("plan-stage-less recovery child -> true", func(t *testing.T) {
		rr := newRecoverRepo()
		parent := rr.seedRun()
		child := rr.seedRun()
		pid := parent.ID
		child.ParentRunID = &pid
		impl := rr.seedStage(child.ID, 0, run.StageStateFailed)
		impl.Type = run.StageTypeImplement
		if !newServer(rr).isPlanStagelessRecoveryChild(context.Background(), child) {
			t.Error("plan-stage-less recovery child = false, want true")
		}
	})

	t.Run("no ParentRunID -> false", func(t *testing.T) {
		rr := newRecoverRepo()
		runRow := rr.seedRun()
		if newServer(rr).isPlanStagelessRecoveryChild(context.Background(), runRow) {
			t.Error("run without ParentRunID = true, want false")
		}
	})

	t.Run("decomposition slice (DecomposedFrom set) -> false", func(t *testing.T) {
		rr := newRecoverRepo()
		parent := rr.seedRun()
		child := rr.seedRun()
		pid := parent.ID
		child.ParentRunID = &pid
		child.DecomposedFrom = &pid
		if newServer(rr).isPlanStagelessRecoveryChild(context.Background(), child) {
			t.Error("decomposition slice = true, want false")
		}
	})

	t.Run("has own plan stage -> false", func(t *testing.T) {
		rr := newRecoverRepo()
		parent := rr.seedRun()
		child := rr.seedRun()
		pid := parent.ID
		child.ParentRunID = &pid
		rr.seedStage(child.ID, 0, run.StageStateSucceeded) // default Type is plan
		if newServer(rr).isPlanStagelessRecoveryChild(context.Background(), child) {
			t.Error("run with own plan stage = true, want false")
		}
	})

	t.Run("ListStagesForRun error -> false", func(t *testing.T) {
		rr := newRecoverRepo()
		parent := rr.seedRun()
		child := rr.seedRun()
		pid := parent.ID
		child.ParentRunID = &pid
		rr.listStagesErr = errors.New("boom")
		if newServer(rr).isPlanStagelessRecoveryChild(context.Background(), child) {
			t.Error("ListStagesForRun error = true, want false (best-effort degrade)")
		}
	})
}

// TestGetStagePrompt_Implement_RemoveScopeFilesSubtractedFromScope crosses the
// full #1726 subtraction seam: persisted approval_submitted.remove_scope_files
// -> resolveApprovalRemoveScopeFiles -> subtractScopePaths ->
// promptResponse.ScopeFiles. An approved plan declares two scope files; the
// structured remove_scope_files names one, and the rendered implement-prompt
// scope must EXCLUDE it while retaining the other — for a top-level run and for
// a decomposed child resolving the removal via the parent fan-out fallback.
func TestGetStagePrompt_Implement_RemoveScopeFilesSubtractedFromScope(t *testing.T) {
	const keptFile = "backend/internal/server/prompt.go"
	const removedFile = "backend/internal/server/approvals.go"

	t.Run("removed path subtracted from top-level scope", func(t *testing.T) {
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		runID := uuid.New()
		planStageID := uuid.New()
		implStageID := uuid.New()

		p := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "scoped plan",
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Scope: plan.Scope{
				Files: []plan.ScopeFile{
					{Path: keptFile, Operation: plan.FileOpModify},
					{Path: removedFile, Operation: plan.FileOpModify},
				},
			},
		}
		planBytes, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       planStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
		}
		rr.getRuns[runID] = &run.Run{
			ID:            runID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
		}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				runID: {makeApproveWithRemoveScopeFilesEntry(runID, []string{removedFile})},
			}},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := make(map[string]bool, len(resp.ScopeFiles))
		for _, f := range resp.ScopeFiles {
			got[f.Path] = true
		}
		if !got[keptFile] {
			t.Errorf("resp.ScopeFiles missing kept %q; got %#v", keptFile, resp.ScopeFiles)
		}
		if got[removedFile] {
			t.Errorf("resp.ScopeFiles still contains removed %q; got %#v", removedFile, resp.ScopeFiles)
		}
	})

	t.Run("decomposed child inherits parent remove_scope_files", func(t *testing.T) {
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		parentRunID := uuid.New()
		childRunID := uuid.New()
		parentPlanStageID := uuid.New()
		childStageID := uuid.New()

		// The slice-0 sub-plan scopes both files; remove_scope_files is keyed to
		// the PARENT run, so the subtraction must walk up the fan-out fallback and
		// drop the removed path from the child's resolved slice scope.
		parentPlan := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "parent plan",
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Scope: plan.Scope{
				Files: []plan.ScopeFile{
					{Path: keptFile, Operation: plan.FileOpModify},
					{Path: removedFile, Operation: plan.FileOpModify},
				},
			},
			Decomposition: &plan.Decomposition{
				Rationale: "scope split",
				SubPlans: []plan.SubPlanSummary{
					{Title: "Part A", ScopeHint: "A", Scope: &plan.Scope{Files: []plan.ScopeFile{
						{Path: keptFile, Operation: plan.FileOpModify},
						{Path: removedFile, Operation: plan.FileOpModify},
					}}},
				},
			},
		}
		planBytes, err := json.Marshal(parentPlan)
		if err != nil {
			t.Fatalf("marshal parent plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       parentPlanStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			parentRunID: {{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan}},
		}
		rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}
		childSliceIdx := 0
		rr.getRuns[childRunID] = &run.Run{
			ID:             childRunID,
			Repo:           "o/r",
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerCLI,
			ParentRunID:    &parentRunID,
			DecomposedFrom: &parentRunID,
			SliceIndex:     &childSliceIdx,
		}
		rr.getStages[childStageID] = &run.Stage{ID: childStageID, RunID: childRunID, Type: run.StageTypeImplement}

		priv, _ := sf.issue(t, childRunID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				parentRunID: {makeApproveWithRemoveScopeFilesEntry(parentRunID, []string{removedFile})},
			}},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, childRunID, childStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := make(map[string]bool, len(resp.ScopeFiles))
		for _, f := range resp.ScopeFiles {
			got[f.Path] = true
		}
		if !got[keptFile] {
			t.Errorf("child resp.ScopeFiles missing kept %q; got %#v", keptFile, resp.ScopeFiles)
		}
		if got[removedFile] {
			t.Errorf("child resp.ScopeFiles still contains removed %q; got %#v", removedFile, resp.ScopeFiles)
		}
	})
}

// TestGetStagePrompt_Implement_AddScopeFilesFoldedOnInitialDispatch is the
// #1351 regression test and the issue's done-means. Unlike
// TestGetStagePrompt_Implement_AddScopeFilesFoldedIntoScope — which hand-seeds
// the approval_submitted audit entry through a no-op AppendChained fake and so
// masks any write->persist->read seam — this test drives the REAL
// approve->advance->first-fetch sequence end to end:
//
//	(a) seed an approved plan artifact with one scope.file;
//	(b) call the REAL handleSubmitApproval on the plan stage with
//	    add_scope_files=[two paths] so writeApprovalAudit emits the
//	    approval_submitted entry exactly as production does, persisted through a
//	    STORING audit fake (storingAuditRepo) that genuinely round-trips
//	    AppendChained -> ListForRunByCategory;
//	(c) advance the plan stage (the handler does this);
//	(d) call handleGetStagePrompt for the implement stage exactly ONCE — the
//	    initial dispatch, with NO second render-poll;
//
// then assert resp.ScopeFiles == plan.Scope ∪ add_scope_files on that FIRST
// fetch. This is the exact write->persist->read seam the no-op AppendChained
// fake hid (#1351), and a cross-boundary integration test (#618): it crosses
// the approve-write -> approval_submitted persist -> implement prompt-read
// boundary that breaks in production while the per-helper unit tests each pass.
func TestGetStagePrompt_Implement_AddScopeFilesFoldedOnInitialDispatch(t *testing.T) {
	const plannedFile = "backend/internal/server/prompt.go"
	// The two paths from the originating run 03f6e28a/#1349.
	addScopeFiles := []string{
		"runner/cmd/fishhawk-runner/main_test.go",
		"runner/internal/agent/agent_test.go",
	}

	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()
	au := newStoringAuditRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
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
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	// The plan stage must be awaiting_approval so the approve transition
	// (awaiting_approval -> succeeded) is valid; it is also listed under the run
	// so loadApprovedPlanForRun resolves the artifact post-advance.
	planStage := &run.Stage{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval}
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {planStage}}
	rr.getStages[planStageID] = planStage
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}
	rr.getRuns[runID] = &run.Run{
		ID:            runID,
		Repo:          "o/r",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
	}

	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		ApprovalRepo: newFakeApprovalRepo(),
		AuditRepo:    au,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	// (b)+(c): the REAL approval WRITE path — writeApprovalAudit persists
	// approval_submitted carrying the two paths through the storing fake, and
	// advanceStage flips the plan stage to succeeded.
	body := fmt.Sprintf(`{"decision":"approve","add_scope_files":[%q,%q]}`, addScopeFiles[0], addScopeFiles[1])
	aw := submitApproval(t, s, planStageID, body)
	if aw.Code != http.StatusOK {
		t.Fatalf("approval status = %d, want 200:\n%s", aw.Code, aw.Body.String())
	}

	// (d): ONE implement prompt-fetch — the initial dispatch, no render-poll.
	priv, _ := sf.issue(t, runID)
	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := make(map[string]bool, len(resp.ScopeFiles))
	for _, f := range resp.ScopeFiles {
		got[f.Path] = true
	}
	for _, want := range append([]string{plannedFile}, addScopeFiles...) {
		if !got[want] {
			t.Errorf("FIRST implement prompt-fetch scope_files missing %q; must be plan.Scope ∪ add_scope_files on the initial dispatch (#1351); got %#v", want, resp.ScopeFiles)
		}
	}
}

// TestGetStagePrompt_Implement_AddScopeFilesVisibleInPromptText is the #1406
// done-means and a cross-boundary integration test (#618): operator-added
// scope.files must be visible in the implement prompt TEXT, not only the
// enforced ScopeFiles list. #1351 folded them into the ENFORCED scope; this seam
// proves the complementary AGENT-VISIBILITY half — without it a defensive agent
// reads only the rendered plan scope, concludes the added paths are out of
// scope, and files a redundant mid-stage amendment for paths already folded
// (run 6434aae9). It drives the REAL approve-write -> approval_submitted persist
// -> implement prompt-read path (mirroring AddScopeFilesFoldedOnInitialDispatch)
// and asserts resp.Prompt carries the "Operator-added scope files" section AND
// each added path — a comment-only/no-op touch of prompt.go fails it where a
// presence-only gate would pass (#1169). The render (SPA-readable) handler is
// asserted to carry the identical text so the two prompt paths stay byte-aligned.
func TestGetStagePrompt_Implement_AddScopeFilesVisibleInPromptText(t *testing.T) {
	const plannedFile = "backend/internal/server/prompt.go"
	addScopeFiles := []string{
		"backend/internal/server/trace.go",
		"docs/issue-comment-surfaces.md",
	}

	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()
	au := newStoringAuditRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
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
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	planStage := &run.Stage{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval}
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {planStage}}
	rr.getStages[planStageID] = planStage
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}
	rr.getRuns[runID] = &run.Run{
		ID:            runID,
		Repo:          "o/r",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
	}

	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		ApprovalRepo: newFakeApprovalRepo(),
		AuditRepo:    au,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	// REAL approve-write: writeApprovalAudit persists approval_submitted with the
	// two added paths through the storing fake; advanceStage flips plan->succeeded.
	body := fmt.Sprintf(`{"decision":"approve","add_scope_files":[%q,%q]}`, addScopeFiles[0], addScopeFiles[1])
	aw := submitApproval(t, s, planStageID, body)
	if aw.Code != http.StatusOK {
		t.Fatalf("approval status = %d, want 200:\n%s", aw.Code, aw.Body.String())
	}

	// Runner-facing (signed) implement prompt.
	priv, _ := sf.issue(t, runID)
	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// The shipped behavior: the section header AND each added path appear in the
	// prompt TEXT. (The enforced ScopeFiles fold is covered by #1351's tests.)
	if !contains(resp.Prompt, "Operator-added scope files (approved — in-scope, do NOT request an amendment)") {
		t.Errorf("implement prompt missing the operator-added-scope section:\n%s", resp.Prompt)
	}
	for _, path := range addScopeFiles {
		if !contains(resp.Prompt, path) {
			t.Errorf("implement prompt text missing operator-added path %q:\n%s", path, resp.Prompt)
		}
	}

	// Render (SPA-readable) handler must carry the identical section text so the
	// two prompt paths stay byte-aligned (the audit story depends on the SPA
	// showing what the runner saw).
	rendered := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", implStageID), nil)
	rw := httptest.NewRecorder()
	s.Handler().ServeHTTP(rw, rendered)
	if rw.Code != http.StatusOK {
		t.Fatalf("render status = %d, want 200:\n%s", rw.Code, rw.Body.String())
	}
	var renderResp promptResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &renderResp); err != nil {
		t.Fatalf("decode render: %v", err)
	}
	if renderResp.Prompt != resp.Prompt {
		t.Errorf("render-path prompt diverged from signed path:\nsigned:\n%s\n---\nrendered:\n%s",
			resp.Prompt, renderResp.Prompt)
	}
}

// TestSubmitApproval_AddScopeFiles_AuditVisibleBeforePlanStageAdvance pins the
// #1351 ROOT CAUSE (the contingency the in-process fold test confirmed): the
// approval_submitted audit carrying add_scope_files MUST be durably committed
// BEFORE the plan stage transitions to succeeded. That transition is the signal
// every dispatch path keys on — the synchronous Orchestrator.Advance AND an
// asynchronous reconciler that observes a succeeded plan stage with a still-
// pending implement stage. If the audit lands AFTER the transition (the pre-fix
// ordering: advanceStage then writeApprovalAudit), the initial implement
// prompt-fetch can race the write and lose — loadApprovalAddScopeFiles returns
// empty and the operator-declared paths are dropped from the enforced scope,
// forcing the redundant mid-stage amendment observed in runs 03f6e28a/#1349 and
// e6e379fd/#1352 (the merge logs fired only on the later render-poll, never at
// the initial dispatch fetch).
//
// The assertion is the happens-before: at the instant the plan stage flips to
// succeeded, the add_scope_files audit is already queryable. This FAILS on the
// pre-fix ordering and PASSES once writeApprovalAudit is moved ahead of
// advanceStage. A flat plan artifact is wired only so the #2103 add_scope_files
// fan-in gate confirms the plan non-decomposed and the approve reaches Submit
// (the gate now fails closed on an unconfirmed plan); the prompt is never
// fetched, so the test still isolates the write→transition ordering inside the
// approval handler.
func TestSubmitApproval_AddScopeFiles_AuditVisibleBeforePlanStageAdvance(t *testing.T) {
	addScopeFiles := []string{
		"runner/cmd/fishhawk-runner/main_test.go",
		"runner/internal/agent/agent_test.go",
	}

	rr := newPromptRunRepo()
	au := newStoringAuditRepo()

	runID := uuid.New()
	planStageID := uuid.New()

	planStage := &run.Stage{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval}
	rr.getStages[planStageID] = planStage
	// The #2103 add_scope_files fan-in gate now fails CLOSED unless the plan can
	// be POSITIVELY confirmed non-decomposed, so make the plan stage discoverable
	// (ListStagesForRun) and wire a flat plan artifact so this add_scope_files
	// approve reaches 200 legitimately (not via the removed ArtifactRepo==nil
	// fail-open). This test still isolates the write→transition ordering.
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {planStage}}
	art := newFakeArtifactRepo()
	seedBudgetPlanArtifact(t, art, planStageID, &plan.Plan{PlanVersion: "standard_v1", PredictedRuntimeMinutes: 5})
	rr.getRuns[runID] = &run.Run{
		ID:            runID,
		Repo:          "o/r",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
	}

	var transitionObserved, addScopeFilesVisibleAtTransition bool
	rr.onTransitionStage = func(id uuid.UUID, to run.StageState) {
		if id != planStageID || to != run.StageStateSucceeded {
			return
		}
		transitionObserved = true
		entries, _ := au.ListForRunByCategory(context.Background(), runID, "approval_submitted")
		for _, e := range entries {
			var pl struct {
				Decision      string   `json:"decision"`
				AddScopeFiles []string `json:"add_scope_files"`
			}
			if json.Unmarshal(e.Payload, &pl) == nil && pl.Decision == "approve" && len(pl.AddScopeFiles) > 0 {
				addScopeFilesVisibleAtTransition = true
			}
		}
	}

	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ApprovalRepo: newFakeApprovalRepo(),
		AuditRepo:    au,
		ArtifactRepo: art,
	})

	body := fmt.Sprintf(`{"decision":"approve","add_scope_files":[%q,%q]}`, addScopeFiles[0], addScopeFiles[1])
	w := submitApproval(t, s, planStageID, body)
	if w.Code != http.StatusOK {
		t.Fatalf("approval status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	if !transitionObserved {
		t.Fatal("plan stage never transitioned to succeeded")
	}
	if !addScopeFilesVisibleAtTransition {
		t.Error("approval_submitted add_scope_files audit was NOT visible when the plan stage advanced to succeeded; the initial implement dispatch can race the write and drop the operator-declared scope (#1351)")
	}
}

// makeApproveWithCommentAndScopeFilesEntry builds an approval_submitted audit
// entry carrying BOTH a free-text operator comment (the #558 binding-conditions
// reason) AND the structured add_scope_files slice (#824). It lets the #1225
// regression test prove the two channels diverge: the comment prose is NOT
// folded into scope while the structured slice still is.
func makeApproveWithCommentAndScopeFilesEntry(runID uuid.UUID, comment string, addScopeFiles []string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision":        "approve",
		"comment":         comment,
		"add_scope_files": addScopeFiles,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

// TestGetStagePrompt_Implement_ReasonPathNotFoldedIntoScope is the #1225
// regression guard for the removed #730 approve-reason prose fold. It crosses
// the full audit-load -> handler -> promptResponse.ScopeFiles seam: an approved
// plan declares one scope file, the binding approve-with-conditions COMMENT
// names a repo-relative path (backend/go.mod — the exact E24.4/#1144 token an
// operator wrote into the reason to EXPLAIN no go.mod edit was needed), and the
// structured add_scope_files names a DIFFERENT path. The rendered implement
// prompt's scope_files must carry the plan file and the structured path but
// MUST NOT carry the comment-named path — proving reason prose no longer mutates
// scope (so it can never be folded as an unsatisfiable required-to-touch entry)
// while the structured fold still works. It fails on the pre-#1225 code (which
// scraped backend/go.mod out of the comment and folded it).
func TestGetStagePrompt_Implement_ReasonPathNotFoldedIntoScope(t *testing.T) {
	const plannedFile = "backend/internal/server/prompt.go"
	const reasonPath = "backend/go.mod"
	const structuredPath = "docs/api/v0.md"
	const comment = "Approved. No edit to `backend/go.mod` is needed — it is already correct."

	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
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
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
	}
	rr.getRuns[runID] = &run.Run{
		ID:            runID,
		Repo:          "o/r",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
	}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeApproveWithCommentAndScopeFilesEntry(runID, comment, []string{structuredPath})},
		}},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := make(map[string]bool, len(resp.ScopeFiles))
	for _, f := range resp.ScopeFiles {
		got[f.Path] = true
	}
	// The plan file and the STRUCTURED add_scope_files path are in scope.
	for _, want := range []string{plannedFile, structuredPath} {
		if !got[want] {
			t.Errorf("resp.ScopeFiles missing %q; got %#v", want, resp.ScopeFiles)
		}
	}
	// The path named ONLY in the approval reason/comment must NOT be folded.
	if got[reasonPath] {
		t.Errorf("reason-prose path %q must NOT be folded into scope_files (#1225); got %#v", reasonPath, resp.ScopeFiles)
	}
	// The binding comment must still reach the agent as #558 conditions.
	if !strings.Contains(resp.Prompt, comment) {
		t.Errorf("approval comment must still be injected as binding conditions (#558); prompt missing %q", comment)
	}
}

// TestAddScopeFiles_DoesNotBypassForbiddenPathsGate is the #824 security
// assertion (added at approval): folding a path into the implement scope via
// add_scope_files must NOT let it slip past the forbidden_paths policy gate.
// The two layers are independent by construction — the structured fold only
// shapes promptResponse.ScopeFiles (the runner's staging set), while the
// category-B gate is policy.Evaluate(diff, constraints), which reads the
// PRODUCED diff and the spec's forbidden_paths and has no scope.files input at
// all. This test pins both halves: (1) the fold genuinely stages the forbidden
// path into scope, and (2) the same path in the produced diff is still a
// forbidden_paths violation, so it fails category-B regardless of the fold.
func TestAddScopeFiles_DoesNotBypassForbiddenPathsGate(t *testing.T) {
	const forbidden = ".github/workflows/x.yml"

	// (1) The structured fold stages the forbidden path into scope.
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify}},
		},
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: art,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeApproveWithScopeFilesEntry(runID, []string{forbidden})},
		}},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	folded := false
	for _, f := range resp.ScopeFiles {
		if f.Path == forbidden {
			folded = true
		}
	}
	if !folded {
		t.Fatalf("precondition: add_scope_files did not fold %q into scope; got %#v", forbidden, resp.ScopeFiles)
	}

	// (2) The produced diff touching that same path still violates the
	// forbidden_paths gate — the fold gave it no special pass.
	diff := policy.Diff{ChangedFiles: []policy.ChangedFile{{Path: forbidden, Status: policy.StatusAdded}}}
	constraints := policy.Constraints{ForbiddenPaths: []string{".github/**"}}
	violations := policy.Evaluate(diff, constraints)
	if len(violations) == 0 {
		t.Fatalf("forbidden_paths gate did not fire on folded path %q — fold must NOT bypass the gate", forbidden)
	}
	if violations[0].Constraint != "forbidden_paths" {
		t.Errorf("violation = %q, want forbidden_paths", violations[0].Constraint)
	}
}

// TestGetStagePrompt_Implement_ApprovedScopeAmendmentsFolded crosses the
// prompt-side half of the #961 activation path: persisted scope_amendments
// rows -> resolveApprovedScopeAmendments -> mergeApprovedScopeAmendments ->
// promptResponse.ScopeFiles. Only APPROVED rows fold; pending and denied
// rows confer nothing; paths already in scope dedupe by path; an empty
// (plan-missing) scope stays empty.
func TestGetStagePrompt_Implement_ApprovedScopeAmendmentsFolded(t *testing.T) {
	const plannedFile = "backend/internal/server/prompt.go"

	seedAmendments := func(sa *fakeScopeAmendmentRepo, runID, stageID uuid.UUID) {
		approve := func(id uuid.UUID) {
			if _, err := sa.Decide(context.Background(), scopeamendment.DecideParams{
				ID: id, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
			}); err != nil {
				t.Fatalf("approve: %v", err)
			}
		}
		// Approved: one net-new file, one modify, plus the already-
		// declared plan file (dedupe check).
		a, err := sa.Create(context.Background(), scopeamendment.CreateParams{
			RunID: runID, StageID: stageID,
			Paths: []scopeamendment.PathEntry{
				{Path: "backend/internal/server/newfile.go", Operation: scopeamendment.OperationCreate},
				{Path: "docs/extra.md", Operation: scopeamendment.OperationModify},
				{Path: plannedFile, Operation: scopeamendment.OperationModify},
			},
			Reason: "seam",
		})
		if err != nil {
			t.Fatal(err)
		}
		approve(a.ID)
		// Pending: must NOT fold.
		if _, err := sa.Create(context.Background(), scopeamendment.CreateParams{
			RunID: runID, StageID: stageID,
			Paths:  []scopeamendment.PathEntry{{Path: "pending/never.go", Operation: scopeamendment.OperationModify}},
			Reason: "pending",
		}); err != nil {
			t.Fatal(err)
		}
		// Denied: must NOT fold.
		d, err := sa.Create(context.Background(), scopeamendment.CreateParams{
			RunID: runID, StageID: stageID,
			Paths:  []scopeamendment.PathEntry{{Path: "denied/never.go", Operation: scopeamendment.OperationModify}},
			Reason: "denied",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sa.Decide(context.Background(), scopeamendment.DecideParams{
			ID: d.ID, Status: scopeamendment.StatusDenied, Reason: "no", DecidedBy: "github:operator",
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("approved paths folded, pending and denied excluded, deduped", func(t *testing.T) {
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()
		sa := newFakeScopeAmendmentRepo()

		runID := uuid.New()
		planStageID := uuid.New()
		implStageID := uuid.New()

		p := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "scoped plan",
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
			StageID:       planStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
		}
		rr.getRuns[runID] = &run.Run{
			ID:            runID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
		}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		seedAmendments(sa, runID, implStageID)

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:               "127.0.0.1:0",
			RunRepo:            rr,
			SigningRepo:        sf,
			ArtifactRepo:       art,
			ScopeAmendmentRepo: sa,
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		counts := map[string]int{}
		for _, f := range resp.ScopeFiles {
			counts[f.Path]++
		}
		for _, want := range []string{plannedFile, "backend/internal/server/newfile.go", "docs/extra.md"} {
			if counts[want] != 1 {
				t.Errorf("ScopeFiles[%q] count = %d, want exactly 1; got %#v", want, counts[want], resp.ScopeFiles)
			}
		}
		for _, never := range []string{"pending/never.go", "denied/never.go"} {
			if counts[never] != 0 {
				t.Errorf("ScopeFiles must not contain %q (undecided/denied)", never)
			}
		}
	})

	t.Run("plan-missing run is not augmented", func(t *testing.T) {
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()
		sa := newFakeScopeAmendmentRepo()

		runID := uuid.New()
		implStageID := uuid.New()

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {}}
		rr.getRuns[runID] = &run.Run{
			ID:            runID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
		}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		seedAmendments(sa, runID, implStageID)

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:               "127.0.0.1:0",
			RunRepo:            rr,
			SigningRepo:        sf,
			ArtifactRepo:       art,
			ScopeAmendmentRepo: sa,
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ScopeFiles != nil {
			t.Errorf("plan-missing run must keep empty scope (git add -A fallback), got %#v", resp.ScopeFiles)
		}
	})
}

// TestResolveApprovalConditions_ParentRunIDFallback covers the #978
// single-level ParentRunID fallback: a CI-retry / category-B recovery
// child (ParentRunID set, DecomposedFrom nil) has no plan gate of its
// own, so the parent's binding approve-with-conditions text must reach
// its implement prompt. Own-run entries win; the DecomposedFrom branch
// keeps precedence over ParentRunID; nil when neither yields anything.
func TestResolveApprovalConditions_ParentRunIDFallback(t *testing.T) {
	parentID := uuid.New()
	decompParentID := uuid.New()
	const ownCondition = "own: keep the adapter."
	const parentCondition = "parent: keep the recover endpoint idempotent."
	const decompCondition = "decomp: split per module."

	newSrv := func(byRun map[uuid.UUID][]*audit.Entry) *Server {
		return New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{byRunID: byRun}})
	}

	t.Run("own entries win over parent", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			runID:    {makeApproveWithCommentEntry(runID, ownCondition)},
			parentID: {makeApproveWithCommentEntry(parentID, parentCondition)},
		})
		got := s.resolveApprovalConditions(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID})
		if got == nil || *got != ownCondition {
			t.Errorf("got %v, want own condition", got)
		}
	})

	t.Run("parent inherited when own absent", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			parentID: {makeApproveWithCommentEntry(parentID, parentCondition)},
		})
		got := s.resolveApprovalConditions(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID})
		if got == nil || *got != parentCondition {
			t.Errorf("got %v, want parent condition", got)
		}
	})

	t.Run("DecomposedFrom precedence preserved", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			decompParentID: {makeApproveWithCommentEntry(decompParentID, decompCondition)},
			parentID:       {makeApproveWithCommentEntry(parentID, parentCondition)},
		})
		got := s.resolveApprovalConditions(context.Background(), &run.Run{
			ID: runID, ParentRunID: &parentID, DecomposedFrom: &decompParentID,
		})
		if got == nil || *got != decompCondition {
			t.Errorf("got %v, want decomposition parent's condition", got)
		}
		// A decomposed child whose decomposition parent has no
		// conditions does NOT fall through to ParentRunID — the
		// decomposition branch terminates the lookup.
		s = newSrv(map[uuid.UUID][]*audit.Entry{
			parentID: {makeApproveWithCommentEntry(parentID, parentCondition)},
		})
		got = s.resolveApprovalConditions(context.Background(), &run.Run{
			ID: runID, ParentRunID: &parentID, DecomposedFrom: &decompParentID,
		})
		if got != nil {
			t.Errorf("got %v, want nil (decomposition branch terminates)", got)
		}
	})

	t.Run("nil when neither", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{})
		if got := s.resolveApprovalConditions(context.Background(), &run.Run{ID: runID}); got != nil {
			t.Errorf("standalone run with no entries: got %v, want nil", got)
		}
		if got := s.resolveApprovalConditions(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID}); got != nil {
			t.Errorf("parented run with no entries anywhere: got %v, want nil", got)
		}
	})
}

// TestResolveApprovalAddScopeFiles_ParentRunIDFallback mirrors the
// conditions fallback test for the #824 structured add_scope_files
// slice across the #978 ParentRunID boundary.
func TestResolveApprovalAddScopeFiles_ParentRunIDFallback(t *testing.T) {
	parentID := uuid.New()
	decompParentID := uuid.New()
	ownPaths := []string{"own/a.go"}
	parentPaths := []string{"parent/b.go", "parent/c.md"}
	decompPaths := []string{"decomp/d.go"}

	newSrv := func(byRun map[uuid.UUID][]*audit.Entry) *Server {
		return New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{byRunID: byRun}})
	}

	t.Run("own entries win over parent", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			runID:    {makeApproveWithScopeFilesEntry(runID, ownPaths)},
			parentID: {makeApproveWithScopeFilesEntry(parentID, parentPaths)},
		})
		got := s.resolveApprovalAddScopeFiles(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID})
		if !reflect.DeepEqual(got, ownPaths) {
			t.Errorf("got %v, want own paths %v", got, ownPaths)
		}
	})

	t.Run("parent inherited when own absent", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			parentID: {makeApproveWithScopeFilesEntry(parentID, parentPaths)},
		})
		got := s.resolveApprovalAddScopeFiles(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID})
		if !reflect.DeepEqual(got, parentPaths) {
			t.Errorf("got %v, want parent paths %v", got, parentPaths)
		}
	})

	t.Run("DecomposedFrom precedence preserved", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			decompParentID: {makeApproveWithScopeFilesEntry(decompParentID, decompPaths)},
			parentID:       {makeApproveWithScopeFilesEntry(parentID, parentPaths)},
		})
		got := s.resolveApprovalAddScopeFiles(context.Background(), &run.Run{
			ID: runID, ParentRunID: &parentID, DecomposedFrom: &decompParentID,
		})
		if !reflect.DeepEqual(got, decompPaths) {
			t.Errorf("got %v, want decomposition parent's paths %v", got, decompPaths)
		}
	})

	t.Run("nil when neither", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{})
		if got := s.resolveApprovalAddScopeFiles(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID}); got != nil {
			t.Errorf("got %v, want nil", got)
		}
	})
}

// makeApproveWithBindingAssertionsEntry builds an approval_submitted audit
// entry with decision=approve carrying the binding_assertions slice (#1171)
// that loadApprovalBindingAssertions reads back.
func makeApproveWithBindingAssertionsEntry(runID uuid.UUID, assertions []bindingAssertion) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision":           "approve",
		"binding_assertions": assertions,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

// TestGetStagePrompt_Implement_BindingAssertionsEchoedOnResponse crosses the
// full #1171 read-back seam: persisted approval_submitted.binding_assertions ->
// resolveApprovalBindingAssertions -> promptResponse.BindingAssertions. The
// declared assertions must surface verbatim on the rendered implement-prompt
// response; a run with no declaration omits the field (byte-identical to today).
func TestGetStagePrompt_Implement_BindingAssertionsEchoedOnResponse(t *testing.T) {
	const plannedFile = "backend/internal/server/prompt.go"
	assertions := []bindingAssertion{
		{Type: "file_contains", Path: "backend/internal/yaml/pad.go", Literal: "pad: 3"},
		{Type: "test_asserts", Path: "backend/internal/yaml/pad_test.go", Literal: "TestPad"},
	}

	seed := func(t *testing.T, entries []*audit.Entry) promptResponse {
		t.Helper()
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		runID := uuid.New()
		planStageID := uuid.New()
		implStageID := uuid.New()

		p := &plan.Plan{
			PlanVersion:  "standard_v1",
			Summary:      "scoped plan",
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
			StageID:       planStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}

		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			runID: {{ID: planStageID, RunID: runID, Type: run.StageTypePlan}},
		}
		rr.getRuns[runID] = &run.Run{
			ID:            runID,
			Repo:          "o/r",
			WorkflowID:    "feature_change",
			TriggerSource: run.TriggerCLI,
		}
		rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

		priv, _ := sf.issue(t, runID)
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo:    &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: entries}},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}

		w := promptRequest(t, s, runID, implStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}

	t.Run("declared assertions echoed on response", func(t *testing.T) {
		resp := seed(t, []*audit.Entry{makeApproveWithBindingAssertionsEntry(uuid.New(), assertions)})
		if !reflect.DeepEqual(resp.BindingAssertions, assertions) {
			t.Errorf("resp.BindingAssertions = %#v, want %#v", resp.BindingAssertions, assertions)
		}
	})

	t.Run("no declaration omits the field", func(t *testing.T) {
		// An approval_submitted entry with no binding_assertions key.
		entry := func() *audit.Entry {
			payload, _ := json.Marshal(map[string]any{"decision": "approve"})
			rid := uuid.New()
			return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
		}()
		resp := seed(t, []*audit.Entry{entry})
		if resp.BindingAssertions != nil {
			t.Errorf("resp.BindingAssertions = %#v, want nil when none declared", resp.BindingAssertions)
		}
	})
}

// TestResolveApprovalBindingAssertions_ParentRunIDFallback mirrors the
// add_scope_files fallback test for the #1171 binding_assertions slice across
// the decomposition and #978 ParentRunID boundaries.
func TestResolveApprovalBindingAssertions_ParentRunIDFallback(t *testing.T) {
	parentID := uuid.New()
	decompParentID := uuid.New()
	own := []bindingAssertion{{Type: "file_contains", Path: "own/a.go", Literal: "x"}}
	parent := []bindingAssertion{{Type: "file_contains", Path: "parent/b.go", Literal: "y"}}
	decomp := []bindingAssertion{{Type: "test_asserts", Path: "decomp/d_test.go", Literal: "z"}}

	newSrv := func(byRun map[uuid.UUID][]*audit.Entry) *Server {
		return New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{byRunID: byRun}})
	}

	t.Run("own entries win over parent", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			runID:    {makeApproveWithBindingAssertionsEntry(runID, own)},
			parentID: {makeApproveWithBindingAssertionsEntry(parentID, parent)},
		})
		got := s.resolveApprovalBindingAssertions(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID})
		if !reflect.DeepEqual(got, own) {
			t.Errorf("got %v, want own %v", got, own)
		}
	})

	t.Run("parent inherited when own absent", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			parentID: {makeApproveWithBindingAssertionsEntry(parentID, parent)},
		})
		got := s.resolveApprovalBindingAssertions(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID})
		if !reflect.DeepEqual(got, parent) {
			t.Errorf("got %v, want parent %v", got, parent)
		}
	})

	t.Run("DecomposedFrom precedence preserved", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{
			decompParentID: {makeApproveWithBindingAssertionsEntry(decompParentID, decomp)},
			parentID:       {makeApproveWithBindingAssertionsEntry(parentID, parent)},
		})
		got := s.resolveApprovalBindingAssertions(context.Background(), &run.Run{
			ID: runID, ParentRunID: &parentID, DecomposedFrom: &decompParentID,
		})
		if !reflect.DeepEqual(got, decomp) {
			t.Errorf("got %v, want decomposition parent's %v", got, decomp)
		}
	})

	t.Run("nil when neither", func(t *testing.T) {
		runID := uuid.New()
		s := newSrv(map[uuid.UUID][]*audit.Entry{})
		if got := s.resolveApprovalBindingAssertions(context.Background(), &run.Run{ID: runID, ParentRunID: &parentID}); got != nil {
			t.Errorf("got %v, want nil", got)
		}
	})
}

// seedFixupPromptServer wires a prompt server with one implement stage carrying
// a stage_fixup_triggered entry whose concerns are exactly `concerns`. Returns
// the decoded prompt response for the implement stage. Shared by the #1165
// apply-list serve tests.
func seedFixupPromptServer(t *testing.T, concerns []planreview.Concern) promptResponse {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{Files: []plan.ScopeFile{
			{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
		}},
	}
	planBytes, _ := json.Marshal(p)
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
			{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
		},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}
	auditByRun := map[uuid.UUID][]*audit.Entry{
		runID: {makeFixupEntry(runID, implStageID, concerns)},
	}
	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art,
		AuditRepo: &feedbackAuditRepo{byRunID: auditByRun},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, runID, implStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp
}

// TestGetStagePrompt_FixupApplyPatches_ServedWhenAllPatched is the
// server-serves end of the #1165 seam: when EVERY routed concern carries a
// suggested_patch, the prompt response carries the apply-list in routing order.
func TestGetStagePrompt_FixupApplyPatches_ServedWhenAllPatched(t *testing.T) {
	resp := seedFixupPromptServer(t, []planreview.Concern{
		{Severity: planreview.SeverityMedium, Category: "scope", Note: "fix one", SuggestedPatch: "diff-one"},
		{Severity: planreview.SeverityLow, Category: "style", Note: "fix two", SuggestedPatch: "diff-two"},
	})
	if !resp.Fixup {
		t.Fatal("fixup = false, want true")
	}
	if len(resp.FixupApplyPatches) != 2 {
		t.Fatalf("FixupApplyPatches len = %d, want 2:\n%+v", len(resp.FixupApplyPatches), resp.FixupApplyPatches)
	}
	if resp.FixupApplyPatches[0].Patch != "diff-one" || resp.FixupApplyPatches[1].Patch != "diff-two" {
		t.Errorf("apply-list = %+v, want the two diffs in routing order", resp.FixupApplyPatches)
	}
}

// TestGetStagePrompt_FixupApplyPatches_OmittedWhenAnyMissing covers failure
// mode (d): a single patch-less routed concern makes the whole pass ineligible,
// so the apply-list is omitted and the runner takes the agent path.
func TestGetStagePrompt_FixupApplyPatches_OmittedWhenAnyMissing(t *testing.T) {
	resp := seedFixupPromptServer(t, []planreview.Concern{
		{Severity: planreview.SeverityMedium, Category: "scope", Note: "patched", SuggestedPatch: "diff-one"},
		{Severity: planreview.SeverityHigh, Category: "correctness", Note: "no patch"},
	})
	if !resp.Fixup {
		t.Fatal("fixup = false, want true (the trigger still routes concerns)")
	}
	if len(resp.FixupApplyPatches) != 0 {
		t.Errorf("FixupApplyPatches = %+v, want empty when a concern lacks a patch", resp.FixupApplyPatches)
	}
}

// acceptancePlanArtifactContent returns a standard_v1 plan JSON carrying two
// blocking acceptance criteria + an out_of_scope entry, used to seed the
// approved-plan artifact the acceptance-stage prompt reads.
func acceptancePlanArtifactContent(t *testing.T) json.RawMessage {
	t.Helper()
	blocking := true
	p := plan.Plan{
		PlanVersion: "standard_v1",
		Summary:     "Ship the widget endpoint.",
		Verification: plan.Verification{
			TestStrategy: "unit + integration",
			RollbackPlan: "revert the PR",
			AcceptanceCriteria: []plan.AcceptanceCriterion{
				// E68.28 (#3057): each BLOCKING criterion carries a verify_hint
				// naming the observable surface that DECIDES it. Without one the
				// shared evaluator draws the blocking_criterion_undecided
				// advisory, and TestAcceptanceSeam_ExampleDrivenHappyPath asserts
				// this artifact is checked-and-clean.
				{ID: "ac-create", Statement: "POST /widgets returns 201", Source: plan.CriterionSourceExplicit, SourceRef: "#1534", Blocking: &blocking,
					VerifyHint: "POST /widgets returns 201 and the response body carries the created widget id"},
				{ID: "ac-list", Statement: "GET /widgets lists widgets", Source: plan.CriterionSourceInferred, Rationale: "listing implied", Blocking: &blocking,
					VerifyHint: "GET /widgets returns 200 and the response body lists the created widget"},
			},
			OutOfScope: []string{"deletion not covered"},
		},
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// newAcceptancePromptServer wires a server for acceptance-stage prompt fetches:
// a plan stage + an acceptance stage on the run, an ArtifactRepo holding the
// approved plan artifact under the plan stage, the signing fake, and the issue
// stub. Returns the server, run id, acceptance stage id, the run's signing
// private key, and the issue stub.
func newAcceptancePromptServer(t *testing.T) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey, *stubIssueGetter) {
	t.Helper()
	return newAcceptancePromptServerWithIDs(t, uuid.New(), uuid.New(), uuid.New(), time.Now().UTC())
}

// newAcceptancePromptServerWithIDs is newAcceptancePromptServer with FIXED run
// and stage ids and the plan artifact's creation time, so a rendered prompt is
// deterministic enough to pin in a shared wire golden (#4019's
// testdata/wire/acceptance_stage_environment_prompt.json).
func newAcceptancePromptServerWithIDs(t *testing.T, runID, planStageID, acceptanceStageID uuid.UUID, createdAt time.Time) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey, *stubIssueGetter) {
	t.Helper()

	rr := newPromptRunRepo()
	sf := newSigningFake()
	ar := newFakeArtifactRepo()
	au := newAuditFake()
	gh := &stubIssueGetter{issue: &githubclient.Issue{Number: 1534, Title: "Widget endpoint", Body: "we need a widget endpoint", State: "open"}}

	triggerRef := "issue:1534"
	installation := int64(7)
	runRow := &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/fishhawk",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
	}
	planStage := &run.Stage{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateSucceeded}
	acceptanceStage := &run.Stage{ID: acceptanceStageID, RunID: runID, Type: run.StageTypeAcceptance, State: run.StageStateRunning}
	rr.getRuns[runID] = runRow
	rr.getStages[planStageID] = planStage
	rr.getStages[acceptanceStageID] = acceptanceStage
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {planStage, acceptanceStage}}

	v := "standard_v1"
	ar.all = append(ar.all, &artifact.Artifact{
		ID:            uuid.New(),
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       acceptancePlanArtifactContent(t),
		CreatedAt:     createdAt,
	})

	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		ArtifactRepo: ar,
		AuditRepo:    au,
	})
	s.promptIssueGetterOverride = gh
	priv, _ := sf.issue(t, runID)
	return s, runID, acceptanceStageID, priv, gh
}

// TestGetStagePrompt_Acceptance_PopulatesCriteria pins that the /prompt handler
// loads the approved plan's acceptance criteria for an acceptance stage and
// renders them, while withholding the diff / scope-files sections (ADR-049
// decision #4 independence).
func TestGetStagePrompt_Acceptance_PopulatesCriteria(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StageType != "acceptance" {
		t.Errorf("StageType = %q, want acceptance", resp.StageType)
	}
	for _, want := range []string{"ac-create", "ac-list", "POST /widgets returns 201", "deletion not covered"} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("acceptance prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
	// Independence: no diff / scope-files sections.
	for _, banned := range []string{"Files in scope:", "### Diff under review"} {
		if strings.Contains(resp.Prompt, banned) {
			t.Errorf("acceptance prompt must not contain %q:\n%s", banned, resp.Prompt)
		}
	}
	// The E31.4 seam renders the not-declared line until #1532 lands.
	if !strings.Contains(resp.Prompt, "not declared in the workflow spec") {
		t.Errorf("acceptance prompt missing the target-URL not-declared line:\n%s", resp.Prompt)
	}
}

// TestAcceptancePrompt_RendersDeclaredSkipFromApprovedPlan is the E72.63 /
// #4095 cross-layer test: a skip_expected criterion seeded into the approved
// plan ARTIFACT must reach the acceptance-stage prompt with its declaration, its
// basis and the sandbox-limits section. It crosses artifact store →
// effective-criteria resolution → prompt render → HTTP response, on both
// resolution paths (the unamended approved-plan path, and the approval-gate
// amendment path, where a retirement makes the server hand the renderer
// AcceptanceCriteriaEffective) and on both surfaces: the SIGNED /prompt the
// runner fetches and the unsigned /prompt-render the live
// acceptance-prompt-renders-declared-skip-live criterion drives. The two
// handlers duplicate trigger construction, so each is asserted. Run 82487694's
// declared skips were dropped on this path, so the validator reported them
// undecidable.
func TestAcceptancePrompt_RendersDeclaredSkipFromApprovedPlan(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retired bool
		signed  bool
	}{
		{"approved_plan/signed_prompt", false, true},
		{"approved_plan/prompt_render", false, false},
		{"effective_criteria/signed_prompt", true, true},
		{"effective_criteria/prompt_render", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
			ar := s.cfg.ArtifactRepo.(*fakeArtifactRepo)
			if len(ar.all) != 1 {
				t.Fatalf("fixture carries %d artifacts, want the one approved plan", len(ar.all))
			}
			var p plan.Plan
			if err := json.Unmarshal(ar.all[0].Content, &p); err != nil {
				t.Fatalf("decode fixture plan: %v", err)
			}
			p.Verification.AcceptanceCriteria = append(p.Verification.AcceptanceCriteria, plan.AcceptanceCriterion{
				ID: "ac-dedup", Statement: "alert dedup holds across restarts", Source: plan.CriterionSourceExplicit,
				VerifyHint:       "Repository-local harness: TestAlertTrigger_Dedup",
				SkipExpected:     true,
				ExpectationBasis: "the committed-tree verify gate runs the pgtest-backed TestAlertTrigger_Dedup",
			})
			content, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			ar.all[0].Content = content
			if tc.retired {
				seedAcceptanceRetirement(t, s, runID, "")
			}

			var w *httptest.ResponseRecorder
			if tc.signed {
				w = promptRequest(t, s, runID, acceptanceStageID, priv, "")
			} else {
				w = promptRenderRequest(t, s, acceptanceStageID)
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if tc.retired && !strings.Contains(resp.Prompt, "[ac-list] retired:") {
				t.Fatalf("the retirement did not reach the prompt, so the effective-criteria path is not exercised\n---\n%s", resp.Prompt)
			}
			start := strings.Index(resp.Prompt, "- [ac-dedup] ")
			if start < 0 {
				t.Fatalf("acceptance prompt has no block for ac-dedup\n---\n%s", resp.Prompt)
			}
			block := resp.Prompt[start:]
			if end := strings.Index(block, "\n\n"); end >= 0 {
				block = block[:end]
			}
			for _, want := range []string{
				"  skip_expected: true\n",
				"  expectation_basis: the committed-tree verify gate runs the pgtest-backed TestAlertTrigger_Dedup",
			} {
				if !strings.Contains(block, want) {
					t.Errorf("ac-dedup block missing %q\n---\n%s", want, block)
				}
			}
			if !strings.Contains(resp.Prompt, "### Declared skips and sandbox limits") {
				t.Errorf("acceptance prompt missing the sandbox-limits section\n---\n%s", resp.Prompt)
			}
			// A drivable criterion on the same path carries no declaration.
			if cs := strings.Index(resp.Prompt, "- [ac-create] "); cs >= 0 {
				create := resp.Prompt[cs:]
				if end := strings.Index(create, "\n- ["); end >= 0 {
					create = create[:end]
				}
				if strings.Contains(create, "skip_expected") {
					t.Errorf("drivable ac-create renders skip_expected\n---\n%s", create)
				}
			} else {
				t.Errorf("acceptance prompt has no block for ac-create\n---\n%s", resp.Prompt)
			}
		})
	}
}

// TestGetStagePromptRender_Acceptance_PopulatesCriteria pins the SPA render
// handler carries the SAME acceptance criteria — the two handlers duplicate
// trigger construction, so the acceptance branch must land in both (or the SPA
// view silently diverges from the runner path).
func TestGetStagePromptRender_Acceptance_PopulatesCriteria(t *testing.T) {
	s, _, acceptanceStageID, _, _ := newAcceptancePromptServer(t)
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", acceptanceStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"ac-create", "ac-list", "not declared in the workflow spec"} {
		if !strings.Contains(body, want) {
			t.Errorf("rendered acceptance prompt missing %q\n---\n%s", want, body)
		}
	}
	if strings.Contains(body, "### Diff under review") {
		t.Errorf("rendered acceptance prompt must withhold the diff:\n%s", body)
	}
}

// TestGetStagePrompt_Acceptance_ThreadsKeyedVerdictPath is the #1780 cross-
// boundary guard (binding condition, discipline of #1774/#627): the acceptance-
// stage /prompt handler must thread the REAL runRow.ID/stage.ID into the
// rendered prompt so the output-contract line names the fully-substituted keyed
// /tmp/fishhawk-acceptance-<runID>-<stageID>.json path — the SAME path the
// runner reads first. A unit-level buildAcceptance render with hand-set ids
// cannot catch a handler that drops the threading; this asserts it at the
// server boundary.
func TestGetStagePrompt_Acceptance_ThreadsKeyedVerdictPath(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	wantKeyed := prompt.AcceptanceVerdictPath(runID.String(), acceptanceStageID.String())
	if !strings.Contains(resp.Prompt, "write the verdict as a single JSON object to "+wantKeyed) {
		t.Errorf("acceptance /prompt did not thread run/stage ids into the keyed verdict path %q:\n%s", wantKeyed, resp.Prompt)
	}
	// The legacy fixed path must NOT appear on the fully-keyed happy path.
	if strings.Contains(resp.Prompt, "object to "+prompt.LegacyAcceptanceVerdictPath+" —") {
		t.Errorf("acceptance /prompt named the legacy fixed path despite threaded ids:\n%s", resp.Prompt)
	}
}

// TestGetStagePromptRender_Acceptance_ThreadsKeyedVerdictPath is the SPA-render
// twin: the /prompt-render handler duplicates trigger construction, so the
// acceptance keyed-path threading must land in BOTH branches (#1780 binding
// condition — "for BOTH acceptance dispatch branches") or the SPA view diverges
// from the runner path.
func TestGetStagePromptRender_Acceptance_ThreadsKeyedVerdictPath(t *testing.T) {
	s, runID, acceptanceStageID, _, _ := newAcceptancePromptServer(t)
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", acceptanceStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	wantKeyed := prompt.AcceptanceVerdictPath(runID.String(), acceptanceStageID.String())
	if !strings.Contains(body, "write the verdict as a single JSON object to "+wantKeyed) {
		t.Errorf("rendered acceptance prompt did not thread run/stage ids into the keyed verdict path %q:\n%s", wantKeyed, body)
	}
}

// TestGetStagePrompt_Acceptance_RendersDeclaredTargetHost pins the ACTIVATED
// E31.4/#1532 seam: a run whose workflow spec declares an acceptance-stage
// egress allowance renders the first target host in the prompt's Target
// instance section in full http(s) URL form (a schemeless host:port gains an
// http:// prefix, #1574), and the not-declared interim line is gone.
func TestGetStagePrompt_Acceptance_RendersDeclaredTargetHost(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	runRow, err := s.cfg.RunRepo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	runRow.WorkflowSpec = []byte(`
version: "1.3"
workflows:
  feature_change:
    stages:
      - id: acceptance
        type: acceptance
        executor:
          agent: claude-code
        egress:
          target_hosts:
            - staging.example.com:8443
            - second.example.com
`)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Prompt, "Target instance URL: http://staging.example.com:8443") {
		t.Errorf("acceptance prompt missing the declared target host in http:// URL form:\n%s", resp.Prompt)
	}
	if strings.Contains(resp.Prompt, "not declared in the workflow spec") {
		t.Errorf("acceptance prompt still renders the not-declared line with a declared egress host:\n%s", resp.Prompt)
	}
}

// acceptanceEgressSpec is the workflow spec the E31.7 wire tests declare: an
// acceptance stage with a two-host egress allowance, so the FULL-list contract
// (vs the prompt text's first-host-only render) is distinguishable.
const acceptanceEgressSpec = `
version: "1.3"
workflows:
  feature_change:
    stages:
      - id: acceptance
        type: acceptance
        executor:
          agent: claude-code
        egress:
          target_hosts:
            - staging.example.com:8443
            - second.example.com
`

// TestGetStagePrompt_Acceptance_ServesEgressHostsAndCriteriaIDs pins the E31.7
// (#1535) acceptance-stage wire fields: egress_target_hosts carries ALL
// spec-declared hosts (the runner's ADR-050 proxy allow-list — not just the
// first host the prompt text renders) and acceptance_criteria_ids carries the
// approved plan's criterion ids in plan order (the runner's verdict join-key
// validation set). The raw-body checks pin the json tags byte-identical to the
// runner's upload.FetchedPrompt decoder.
func TestGetStagePrompt_Acceptance_ServesEgressHostsAndCriteriaIDs(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	runRow, err := s.cfg.RunRepo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	runRow.WorkflowSpec = []byte(acceptanceEgressSpec)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := []string{"staging.example.com:8443", "second.example.com"}; !reflect.DeepEqual(resp.EgressTargetHosts, want) {
		t.Errorf("EgressTargetHosts = %v, want %v (ALL declared hosts)", resp.EgressTargetHosts, want)
	}
	if want := []string{"ac-create", "ac-list"}; !reflect.DeepEqual(resp.AcceptanceCriteriaIDs, want) {
		t.Errorf("AcceptanceCriteriaIDs = %v, want %v", resp.AcceptanceCriteriaIDs, want)
	}
	for _, tag := range []string{
		`"egress_target_hosts":["staging.example.com:8443","second.example.com"]`,
		`"acceptance_criteria_ids":["ac-create","ac-list"]`,
	} {
		if !strings.Contains(w.Body.String(), tag) {
			t.Errorf("response missing wire tag %s:\n%s", tag, w.Body.String())
		}
	}
}

// TestGetStagePrompt_Acceptance_NoEgressSpec_HostsOmitted pins the fail-closed
// posture for a spec with no egress block (or no spec at all): the
// egress_target_hosts field is OMITTED — the runner's proxy then admits only
// model + backend hosts — while acceptance_criteria_ids still serves the
// approved plan's ids.
func TestGetStagePrompt_Acceptance_NoEgressSpec_HostsOmitted(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"egress_target_hosts":`) {
		t.Errorf("egress_target_hosts must be omitted for a no-egress spec:\n%s", w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := []string{"ac-create", "ac-list"}; !reflect.DeepEqual(resp.AcceptanceCriteriaIDs, want) {
		t.Errorf("AcceptanceCriteriaIDs = %v, want %v", resp.AcceptanceCriteriaIDs, want)
	}
}

// TestGetStagePrompt_Acceptance_ServesExpectedHeadSHA pins the E31.18 (#1569)
// merge-candidate wire field: an acceptance-stage prompt response carries
// acceptance_expected_head_sha resolved as the NEWEST head_sha across the
// run's reported-head ledger categories (here the fixup_pushed head, not the
// older pull_request_opened one — the same newest-entry pick as
// fixup_expected_head_sha, #967). The raw-body check pins the json tag
// byte-identical to the runner's upload.FetchedPrompt decoder.
func TestGetStagePrompt_Acceptance_ServesExpectedHeadSHA(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	au := s.cfg.AuditRepo.(*auditFake)
	// Explicit sequences in production append order (#4874): the acceptance
	// head seeds by chain sequence, so two sequence-0 rows would tie.
	prOpened := makeReportedHeadEntry(runID, acceptanceStageID, "pull_request_opened",
		"aaaa000000000000000000000000000000000000", time.Now().Add(-2*time.Hour))
	prOpened.Sequence = 1
	fixup := makeReportedHeadEntry(runID, acceptanceStageID, "fixup_pushed",
		"bbbb111111111111111111111111111111111111", time.Now().Add(-1*time.Hour))
	fixup.Sequence = 2
	au.seeded = append(au.seeded, prOpened, fixup)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := "bbbb111111111111111111111111111111111111"; resp.AcceptanceExpectedHeadSHA != want {
		t.Errorf("acceptance_expected_head_sha = %q, want %q (the newest reported head)",
			resp.AcceptanceExpectedHeadSHA, want)
	}
	// Pin the wire tag byte-identical to the runner decoder.
	if want := `"acceptance_expected_head_sha":"bbbb111111111111111111111111111111111111"`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("response missing wire tag %s:\n%s", want, w.Body.String())
	}
}

// TestGetStagePrompt_PostDeployAcceptance_ServesDeployedSHA pins the release
// arm on the wire (E35.2 / #1599): a planless release run whose acceptance
// stage consumes the deploy stage's deployment artifact is served the DEPLOYED
// commit SHA (the artifact's `sha`; its `ref` is the symbolic dispatch ref
// "main") as acceptance_expected_head_sha — never the decoy reported head the
// run's chain also carries (counterfactual C1).
func TestGetStagePrompt_PostDeployAcceptance_ServesDeployedSHA(t *testing.T) {
	f := newDeployedIdentityFixture(t)
	sf := newSigningFake()
	f.s.cfg.SigningRepo = sf
	f.addDeployment(t, f.deploy.ID, deployment("succeeded", "main", deployedSHAX))
	priv, _ := sf.issue(t, f.runRow.ID)

	w := promptRequest(t, f.s, f.runRow.ID, f.acceptance.ID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if want := `"acceptance_expected_head_sha":"` + deployedSHAX + `"`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("response missing %s (decoy reported head is %s):\n%s", want, decoyReportedSHA, w.Body.String())
	}
}

// TestGetStagePrompt_Acceptance_FeatureChangeSpec_KeepsReportedHead is the
// feature_change regression pin for the release arm (counterfactual C11): an
// acceptance stage whose workflow declares NO deployment input is still served
// the newest reported head, byte-identically.
func TestGetStagePrompt_Acceptance_FeatureChangeSpec_KeepsReportedHead(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	rr := s.cfg.RunRepo.(*promptRunRepo)
	rr.getRuns[runID].WorkflowSpec = []byte(featureChangeAcceptanceSpec)
	au := s.cfg.AuditRepo.(*auditFake)
	au.seeded = append(au.seeded,
		makeReportedHeadEntry(runID, acceptanceStageID, "pull_request_opened",
			"bbbb111111111111111111111111111111111111", time.Now().Add(-time.Hour)))
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if want := `"acceptance_expected_head_sha":"bbbb111111111111111111111111111111111111"`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("feature_change acceptance must keep the reported head; response missing %s:\n%s", want, w.Body.String())
	}
}

// TestGetStagePrompt_Acceptance_EmptyLedger_ExpectedHeadSHAOmitted pins the
// WARN-and-omit posture: an acceptance stage on a run with NO reported-head
// ledger entries (and no consolidated fan-in record) omits
// acceptance_expected_head_sha entirely (omitempty) rather than shipping an
// empty string. Since #3091 the runner's identity gate FAILS a declared-target
// stage on that absence (acceptance_expected_head_unresolved) instead of
// degrading to an unverifiable warn — the field's absence is the signal, and
// this test pins the absence, not the downstream reaction.
func TestGetStagePrompt_Acceptance_EmptyLedger_ExpectedHeadSHAOmitted(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"acceptance_expected_head_sha":`) {
		t.Errorf("acceptance_expected_head_sha must be omitted on an empty reported-head ledger:\n%s", w.Body.String())
	}
}

// TestGetStagePromptRender_Acceptance_ServesExpectedHeadSHA pins the SPA
// render handler carries the SAME merge-candidate field — the two handlers
// duplicate response construction, so the E31.18 resolution must land in both
// (or the rendered view silently diverges from the runner path).
func TestGetStagePromptRender_Acceptance_ServesExpectedHeadSHA(t *testing.T) {
	s, runID, acceptanceStageID, _, _ := newAcceptancePromptServer(t)
	au := s.cfg.AuditRepo.(*auditFake)
	au.seeded = append(au.seeded,
		makeReportedHeadEntry(runID, acceptanceStageID, "pull_request_opened",
			"cccc222222222222222222222222222222222222", time.Now().Add(-1*time.Hour)),
	)
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", acceptanceStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if want := `"acceptance_expected_head_sha":"cccc222222222222222222222222222222222222"`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("rendered response missing wire tag %s:\n%s", want, w.Body.String())
	}
}

// TestGetStagePrompt_NonAcceptanceStages_OmitAcceptanceFields pins the
// omitempty contract: plan and implement prompt responses carry NEITHER
// egress_target_hosts NOR acceptance_criteria_ids (nor the E31.18
// acceptance_expected_head_sha), so every pre-E31.7 response
// stays byte-identical.
func TestGetStagePrompt_NonAcceptanceStages_OmitAcceptanceFields(t *testing.T) {
	for _, stageType := range []run.StageType{run.StageTypePlan, run.StageTypeImplement} {
		t.Run(string(stageType), func(t *testing.T) {
			s, rr, sf, gh := newPromptServer(t)
			runID, stageID := uuid.New(), uuid.New()
			priv, _ := sf.issue(t, runID)
			installation := int64(99)
			triggerRef := "issue:42"
			rr.runRow = &run.Run{
				ID:              runID,
				Repo:            "kuhlman-labs/example",
				WorkflowID:      "feature_change",
				RequiresCharter: chFalse(),
				TriggerSource:   run.TriggerGitHubIssue,
				TriggerRef:      &triggerRef,
				InstallationID:  &installation,
			}
			rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: stageType}
			gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "Body text", State: "open"}
			w := promptRequest(t, s, runID, stageID, priv, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			for _, banned := range []string{`"egress_target_hosts":`, `"acceptance_criteria_ids":`, `"acceptance_expected_head_sha":`} {
				if strings.Contains(w.Body.String(), banned) {
					t.Errorf("%s response must not carry %s:\n%s", stageType, banned, w.Body.String())
				}
			}
		})
	}
}

// TestGetStagePromptRender_Acceptance_ServesEgressHostsAndCriteriaIDs pins the
// SPA render handler carries the SAME acceptance wire fields — the two
// handlers duplicate response construction, so the acceptance block must land
// in both (or the rendered view silently diverges from the runner path).
func TestGetStagePromptRender_Acceptance_ServesEgressHostsAndCriteriaIDs(t *testing.T) {
	s, runID, acceptanceStageID, _, _ := newAcceptancePromptServer(t)
	runRow, err := s.cfg.RunRepo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	runRow.WorkflowSpec = []byte(acceptanceEgressSpec)
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", acceptanceStageID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := []string{"staging.example.com:8443", "second.example.com"}; !reflect.DeepEqual(resp.EgressTargetHosts, want) {
		t.Errorf("EgressTargetHosts = %v, want %v", resp.EgressTargetHosts, want)
	}
	if want := []string{"ac-create", "ac-list"}; !reflect.DeepEqual(resp.AcceptanceCriteriaIDs, want) {
		t.Errorf("AcceptanceCriteriaIDs = %v, want %v", resp.AcceptanceCriteriaIDs, want)
	}
}

// TestGetStagePrompt_CarriesAgentVersionRange is the cross-boundary seam test
// (E32.13 / #1743): a spec executor.agent_version range is carried on the
// stage prompt response under the byte-identical `agent_version_range` json
// tag the runner decoder reads, on both the signed /prompt and the SPA
// /prompt-render endpoints. The runner main_test drives the fetch->enforce
// half; this asserts the serialize half so a JSON-tag/threading drift is
// caught (separate Go modules).
func TestGetStagePrompt_CarriesAgentVersionRange(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "kuhlman-labs/example",
		WorkflowID:    "feature_change",
		TriggerSource: "manual",
		WorkflowSpec: []byte("version: \"1.4\"\n" +
			"workflows:\n" +
			"  feature_change:\n" +
			"    stages:\n" +
			"      - id: plan\n" +
			"        type: plan\n" +
			"        executor:\n" +
			"          agent: claude-code\n" +
			"          agent_version: \">=2.1 <2.2\"\n"),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.AgentVersionRange != ">=2.1 <2.2" {
		t.Fatalf("AgentVersionRange = %q, want %q", resp.AgentVersionRange, ">=2.1 <2.2")
	}
	// Pin the wire tag byte-identical to the runner decoder. Go's json.Marshal
	// HTML-escapes > and < to > / <, so match the escaped form.
	if !contains(w.Body.String(), `"agent_version_range":"\u003e=2.1 \u003c2.2"`) {
		t.Fatalf("response missing the agent_version_range json tag:\n%s", w.Body.String())
	}

	// The SPA-readable render path carries the same resolution.
	rreq := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	rw := httptest.NewRecorder()
	s.Handler().ServeHTTP(rw, rreq)
	if rw.Code != http.StatusOK {
		t.Fatalf("render status = %d, want 200:\n%s", rw.Code, rw.Body.String())
	}
	var rendered promptResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &rendered); err != nil {
		t.Fatalf("decode render: %v", err)
	}
	if rendered.AgentVersionRange != ">=2.1 <2.2" {
		t.Fatalf("render AgentVersionRange = %q, want %q", rendered.AgentVersionRange, ">=2.1 <2.2")
	}
}

// TestGetStagePrompt_AgentVersionRangeOmittedWhenAbsent asserts the
// byte-identical back-compat path (#1743): with no spec executor.agent_version,
// the resolved range is empty and the agent_version_range key is OMITTED.
func TestGetStagePrompt_AgentVersionRangeOmittedWhenAbsent(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "kuhlman-labs/example",
		WorkflowID:    "feature_change",
		TriggerSource: "manual",
		WorkflowSpec: []byte("version: \"1.4\"\n" +
			"workflows:\n" +
			"  feature_change:\n" +
			"    stages:\n" +
			"      - id: plan\n" +
			"        type: plan\n" +
			"        executor:\n" +
			"          agent: claude-code\n"),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.AgentVersionRange != "" {
		t.Fatalf("AgentVersionRange = %q, want empty", resp.AgentVersionRange)
	}
	if contains(w.Body.String(), "agent_version_range") {
		t.Fatalf("agent_version_range key must be omitted when absent:\n%s", w.Body.String())
	}
}

// --- #1924: prompt-fetch dispatched→running liveness flip ----------------
//
// A valid signed prompt fetch is the earliest authenticated proof a runner
// for THIS stage is alive, so the handler flips a 'dispatched' stage to
// 'running' (giving runner_kind:local the real-time liveness signal it
// otherwise lacks until trace upload at settle). These tests pin each
// enumerated failure mode of markStageRunningOnPromptFetch.

// seedFlipRun wires a plan-type stage in the given state onto the plain
// promptRunRepo fake with a manual-trigger run row (minimal prompt
// construction, no GitHub issue fetch) and issues the run's signing key, so
// these tests isolate the #1924 flip behavior. The stage TYPE is irrelevant
// to the flip — it keys on the loaded state == dispatched only.
func seedFlipRun(t *testing.T, rr *promptRunRepo, sf *signingFake, state run.StageState) (runID, stageID uuid.UUID, priv ed25519.PrivateKey) {
	t.Helper()
	runID = uuid.New()
	stageID = uuid.New()
	priv, _ = sf.issue(t, runID)
	rr.runRow = &run.Run{
		ID:              runID,
		Repo:            "kuhlman-labs/example",
		WorkflowID:      "feature_change",
		RequiresCharter: chFalse(),
		TriggerSource:   "manual",
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan, State: state}
	return runID, stageID, priv
}

// Mode (i): a dispatched stage + a valid signature serves 200 AND records
// exactly one dispatched→running transition.
func TestGetStagePrompt_LivenessFlip_DispatchedFlipsToRunning(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID, stageID, priv := seedFlipRun(t, rr, sf, run.StageStateDispatched)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(rr.transitionStageCalls) != 1 {
		t.Fatalf("transition calls = %d, want exactly 1 (dispatched→running flip)", len(rr.transitionStageCalls))
	}
	if got := rr.transitionStageCalls[0]; got.To != run.StageStateRunning || got.StageID != stageID {
		t.Fatalf("transition = {stage:%s to:%s}, want {stage:%s to:running}", got.StageID, got.To, stageID)
	}
}

// Mode (ii): a 'pending' stage is left untouched — the #1030 local
// first-stage gap is owned by advanceStageAfterTrace's pending→dispatched
// walk, so the flip must never advance it.
func TestGetStagePrompt_LivenessFlip_PendingUntouched(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID, stageID, priv := seedFlipRun(t, rr, sf, run.StageStatePending)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(rr.transitionStageCalls) != 0 {
		t.Fatalf("transition calls = %d, want 0 (pending is not flipped)", len(rr.transitionStageCalls))
	}
}

// Mode (iii): a 'running' replay re-fetch is a no-op by the state guard.
func TestGetStagePrompt_LivenessFlip_RunningReplayNoOp(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID, stageID, priv := seedFlipRun(t, rr, sf, run.StageStateRunning)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(rr.transitionStageCalls) != 0 {
		t.Fatalf("transition calls = %d, want 0 (running re-fetch is a no-op)", len(rr.transitionStageCalls))
	}
}

// Mode (iv): the flip is best-effort — a transition error is logged, never
// propagated, and the full prompt is still served (fail-open).
func TestGetStagePrompt_LivenessFlip_TransitionErrorFailsOpen(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID, stageID, priv := seedFlipRun(t, rr, sf, run.StageStateDispatched)
	rr.transitionStageErr = errors.New("boom: transition failed")

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (flip failure must not block the prompt):\n%s", w.Code, w.Body.String())
	}
	if len(rr.transitionStageCalls) != 1 {
		t.Fatalf("transition calls = %d, want 1 (the flip was attempted)", len(rr.transitionStageCalls))
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Prompt == "" {
		t.Fatal("prompt body empty after a fail-open flip; the full prompt must still be served")
	}
}

// Mode (v): the flip is strictly post-auth — an unauthenticated request on a
// dispatched stage is rejected and records zero transitions.
func TestGetStagePrompt_LivenessFlip_UnauthenticatedNoFlip(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID, stageID, _ := seedFlipRun(t, rr, sf, run.StageStateDispatched)

	// Bad-hex signature: verifyPromptSignature rejects before the flip.
	w := promptRequest(t, s, runID, stageID, nil, "not-hex")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	if len(rr.transitionStageCalls) != 0 {
		t.Fatalf("transition calls = %d, want 0 (flip must never run on an unauthenticated request)", len(rr.transitionStageCalls))
	}
}

// promptCASRunRepo augments promptRunRepo with the StageCASTransitioner
// capability so the flip's compare-and-swap path (preferred over plain
// TransitionStage) can be exercised. fromErr injects the CAS refusal.
type promptCASRunRepo struct {
	*promptRunRepo
	fromErr   error
	fromCalls []promptTransitionFromCall
}

type promptTransitionFromCall struct {
	StageID  uuid.UUID
	From, To run.StageState
}

func (r *promptCASRunRepo) TransitionStageFrom(_ context.Context, id uuid.UUID, from, to run.StageState, _ *run.StageCompletion) (*run.Stage, error) {
	r.fromCalls = append(r.fromCalls, promptTransitionFromCall{StageID: id, From: from, To: to})
	if r.fromErr != nil {
		return nil, r.fromErr
	}
	if st, ok := r.getStages[id]; ok {
		st.State = to
		return st, nil
	}
	return &run.Stage{ID: id, State: to}, nil
}

// Mode (vi): when the repo provides the CAS capability, the flip anchors on
// 'dispatched' via TransitionStageFrom. A concurrent advance — here a scope
// park (Actual=awaiting_scope_decision) — refuses atomically with
// StageStateChangedError. The prompt is still served (best-effort), the park
// is NOT collapsed, and no fallback plain TransitionStage is attempted.
func TestGetStagePrompt_LivenessFlip_CASRefusesConcurrentPark(t *testing.T) {
	inner := newPromptRunRepo()
	cas := &promptCASRunRepo{
		promptRunRepo: inner,
		fromErr: run.StageStateChangedError{
			Expected: run.StageStateDispatched,
			Actual:   run.StageStateAwaitingScopeDecision,
		},
	}
	s, sf, _ := newPromptServerRepo(t, cas)
	runID, stageID, priv := seedFlipRun(t, inner, sf, run.StageStateDispatched)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (CAS refusal is best-effort; prompt still served):\n%s", w.Code, w.Body.String())
	}
	if len(cas.fromCalls) != 1 {
		t.Fatalf("CAS calls = %d, want exactly 1 (dispatched→running attempted via CAS)", len(cas.fromCalls))
	}
	if got := cas.fromCalls[0]; got.From != run.StageStateDispatched || got.To != run.StageStateRunning {
		t.Fatalf("CAS call = %s→%s, want dispatched→running", got.From, got.To)
	}
	if len(inner.transitionStageCalls) != 0 {
		t.Fatalf("plain TransitionStage calls = %d, want 0 (CAS refusal must NOT fall back and stomp the park)", len(inner.transitionStageCalls))
	}
}

// Mode (viii) #1912: a version-skewed / raced spawn can present the stage still
// parked at 'awaiting_host_dispatch' (the runner spawned but its host-dispatch
// marker call was skipped or lost a race). The authenticated prompt fetch is
// proof a runner is alive, so the flip defensively walks
// awaiting_host_dispatch → dispatched → running. On the plain (non-CAS) repo
// that is two TransitionStage calls.
func TestGetStagePrompt_LivenessFlip_AwaitingHostDispatchWalksToRunning(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID, stageID, priv := seedFlipRun(t, rr, sf, run.StageStateAwaitingHostDispatch)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(rr.transitionStageCalls) != 2 {
		t.Fatalf("transition calls = %d, want 2 (awaiting_host_dispatch→dispatched→running)", len(rr.transitionStageCalls))
	}
	if got := rr.transitionStageCalls[0]; got.To != run.StageStateDispatched || got.StageID != stageID {
		t.Fatalf("step 1 = {stage:%s to:%s}, want {stage:%s to:dispatched}", got.StageID, got.To, stageID)
	}
	if got := rr.transitionStageCalls[1]; got.To != run.StageStateRunning || got.StageID != stageID {
		t.Fatalf("step 2 = {stage:%s to:%s}, want {stage:%s to:running}", got.StageID, got.To, stageID)
	}
}

// Mode (ix) #1912: on a CAS-capable repo the defensive walk anchors BOTH steps
// via TransitionStageFrom — awaiting_host_dispatch→dispatched then
// dispatched→running — so a concurrent cancel/reap refuses atomically at either
// step rather than being stomped.
func TestGetStagePrompt_LivenessFlip_AwaitingHostDispatchWalksViaCAS(t *testing.T) {
	inner := newPromptRunRepo()
	cas := &promptCASRunRepo{promptRunRepo: inner}
	s, sf, _ := newPromptServerRepo(t, cas)
	runID, stageID, priv := seedFlipRun(t, inner, sf, run.StageStateAwaitingHostDispatch)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(cas.fromCalls) != 2 {
		t.Fatalf("CAS calls = %d, want 2 (awaiting_host_dispatch→dispatched→running via CAS)", len(cas.fromCalls))
	}
	if got := cas.fromCalls[0]; got.From != run.StageStateAwaitingHostDispatch || got.To != run.StageStateDispatched {
		t.Fatalf("step 1 = %s→%s, want awaiting_host_dispatch→dispatched", got.From, got.To)
	}
	if got := cas.fromCalls[1]; got.From != run.StageStateDispatched || got.To != run.StageStateRunning {
		t.Fatalf("step 2 = %s→%s, want dispatched→running", got.From, got.To)
	}
	if len(inner.transitionStageCalls) != 0 {
		t.Fatalf("plain TransitionStage calls = %d, want 0 (CAS path preferred)", len(inner.transitionStageCalls))
	}
}

// Mode (x) #1912: a refusal on the FIRST step (awaiting_host_dispatch→dispatched)
// — a concurrent cancel landing the park — fails open: the prompt is still
// served and the second dispatched→running step is NOT attempted (the walk
// returns after the first-step failure, never advancing a park it does not own).
func TestGetStagePrompt_LivenessFlip_AwaitingHostDispatchFirstStepRefusesFailsOpen(t *testing.T) {
	inner := newPromptRunRepo()
	cas := &promptCASRunRepo{
		promptRunRepo: inner,
		fromErr: run.StageStateChangedError{
			Expected: run.StageStateAwaitingHostDispatch,
			Actual:   run.StageStateCancelled,
		},
	}
	s, sf, _ := newPromptServerRepo(t, cas)
	runID, stageID, priv := seedFlipRun(t, inner, sf, run.StageStateAwaitingHostDispatch)

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (first-step refusal is best-effort):\n%s", w.Code, w.Body.String())
	}
	if len(cas.fromCalls) != 1 {
		t.Fatalf("CAS calls = %d, want exactly 1 (only the awaiting_host_dispatch→dispatched step; the walk returns on its failure)", len(cas.fromCalls))
	}
	if got := cas.fromCalls[0]; got.From != run.StageStateAwaitingHostDispatch || got.To != run.StageStateDispatched {
		t.Fatalf("CAS call = %s→%s, want awaiting_host_dispatch→dispatched", got.From, got.To)
	}
}

// Mode (vii): the flip is plan-mandated to fire AFTER signature verification
// but BEFORE prompt construction, so a handler failure that occurs after a
// successful flip still leaves the stage persisted as 'running'. Here a
// 'deploy' stage has no prompt template, so prompt.Build returns
// ErrUnsupportedStage → 501 — but only after markStageRunningOnPromptFetch has
// already flipped dispatched→running. This pins the
// flip-succeeded-then-prompt-construction-failed ordering and documents the
// accepted residual detection gap (#1924): such a 'running' stage never
// executes yet is outside the dispatched_stale detector, which examines only
// 'dispatched'. Mode (iv) covers the inverse (flip failed, prompt served).
func TestGetStagePrompt_LivenessFlip_FlipsThenBuildFails(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID, stageID, priv := seedFlipRun(t, rr, sf, run.StageStateDispatched)
	// A 'deploy' stage has no prompt template, so prompt.Build fails with
	// ErrUnsupportedStage — a construction failure AFTER the flip has fired.
	rr.stage.Type = run.StageTypeDeploy

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (deploy has no prompt template):\n%s", w.Code, w.Body.String())
	}
	// The flip already ran before construction failed: the stage is now
	// persisted as 'running' despite the 501 — the accepted residual gap.
	if len(rr.transitionStageCalls) != 1 {
		t.Fatalf("transition calls = %d, want 1 (flip fires before prompt construction)", len(rr.transitionStageCalls))
	}
	if got := rr.transitionStageCalls[0]; got.To != run.StageStateRunning || got.StageID != stageID {
		t.Fatalf("transition = {stage:%s to:%s}, want {stage:%s to:running}", got.StageID, got.To, stageID)
	}
}

// Cross-boundary seam: a stage flipped to 'running' at prompt-fetch time (as
// the #1924 flip does, before trace upload) still settles normally through
// the trace-upload path — advanceStageAfterTrace's running→running
// idempotent walk drives it to its terminal state, so the earlier flip
// cannot wedge the settle.
func TestAdvanceStageAfterTrace_PreFlippedRunning_SettlesNormally(t *testing.T) {
	sf := newSigningFake()
	rr := newApprovalRunRepo()
	art := newFakeArtifactRepo()
	// Seed the stage already in 'running' — modelling the prompt-fetch flip
	// having landed before the runner uploads its trace.
	stage := rr.seedStage(run.StageStateRunning)
	seedBudgetPlanArtifact(t, art, stage.ID, &plan.Plan{PlanVersion: "standard_v1"})
	s := New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  sf,
		TraceStore:   newTraceStoreFake(),
		AuditRepo:    newAuditFake(),
		RunRepo:      rr,
		ArtifactRepo: art,
	})

	priv, _ := sf.issue(t, stage.RunID)
	w := shipRequest(t, s, stage.RunID, stage.ID, "raw", priv, []byte("b"), "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	if got := rr.stages[stage.ID].State; got != run.StageStateAwaitingApproval {
		t.Fatalf("stage state = %q, want awaiting_approval (a pre-flipped running stage still settles through the gate)", got)
	}
}

// Binding condition (#1924): an integration test against persisted state.
// With the real Postgres-backed run repository and a stage seeded in
// 'dispatched', a properly signed prompt fetch through the real handler
// must persist the dispatched→running flip — the stage row read back from
// the database reads 'running' with started_at set (the postgresRepo sets
// started_at on the first →running transition).
func TestGetStagePrompt_LivenessFlip_PersistsRunningInPostgres(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()

	runRepo := run.NewPostgresRepository(pool)
	realRun, err := runRepo.CreateRun(ctx, run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	stage, err := runRepo.CreateStage(ctx, run.CreateStageParams{
		RunID:        realRun.ID,
		Sequence:     0,
		Type:         run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	// Walk pending → dispatched so the flip's dispatched→running edge is legal.
	if _, err := runRepo.TransitionStage(ctx, stage.ID, run.StageStateDispatched, nil); err != nil {
		t.Fatalf("transition to dispatched: %v", err)
	}

	signingRepo := signing.NewPostgresRepository(pool)
	issued, err := signingRepo.Issue(ctx, realRun.ID, signing.DefaultTTL)
	if err != nil {
		t.Fatalf("issue signing key: %v", err)
	}

	s := New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  signingRepo,
		RunRepo:      runRepo,
		AuditRepo:    newAuditFake(),
		ArtifactRepo: newFakeArtifactRepo(),
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := promptRequest(t, s, realRun.ID, stage.ID, issued.PrivateKey, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// Read the stage row back from the database and assert the flip persisted.
	got, err := runRepo.GetStage(ctx, stage.ID)
	if err != nil {
		t.Fatalf("get stage after flip: %v", err)
	}
	if got.State != run.StageStateRunning {
		t.Fatalf("persisted stage state = %q, want running (the signed prompt fetch must flip dispatched→running)", got.State)
	}
	if got.StartedAt == nil {
		t.Fatal("persisted started_at is nil, want set (postgresRepo sets it on the first →running transition)")
	}
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*promptRunRepo) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// diffCoverageSpecYAML is a workflow-v1.6 spec declaring the
// `diff_coverage` constraint on the given stage id/type (#1888).
func diffCoverageSpecYAML(stageID string) []byte {
	return []byte("version: \"1.6\"\n" +
		"workflows:\n" +
		"  feature_change:\n" +
		"    stages:\n" +
		"      - id: " + stageID + "\n" +
		"        type: " + stageID + "\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		"        constraints:\n" +
		"          - diff_coverage:\n" +
		"              command: make coverage\n" +
		"              report_path: coverage.lcov\n" +
		"              format: lcov\n" +
		"              min_new_line_coverage: 85\n" +
		"              base_ref: release\n")
}

// TestGetStagePrompt_CarriesDiffCoverage asserts the spec-declared
// `diff_coverage` constraint (#1888) is served in the prompt response at
// BOTH construction sites — the signed prompt fetch and the SPA-readable
// prompt-render path — and pins the wire json tags byte-identical to the
// runner's upload.DiffCoverageConfig decoder.
func TestGetStagePrompt_CarriesDiffCoverage(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "kuhlman-labs/example",
		WorkflowID:    "feature_change",
		TriggerSource: "manual",
		WorkflowSpec:  diffCoverageSpecYAML("implement"),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}

	want := diffCoverageConfig{
		Command:            "make coverage",
		ReportPath:         "coverage.lcov",
		Format:             "lcov",
		MinNewLineCoverage: 85,
		BaseRef:            "release",
	}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.DiffCoverage == nil {
		t.Fatalf("DiffCoverage = nil, want the declared constraint:\n%s", w.Body.String())
	}
	if *resp.DiffCoverage != want {
		t.Fatalf("DiffCoverage = %+v, want %+v", *resp.DiffCoverage, want)
	}
	// Pin every wire tag the runner's decoder reads. A drift on any of
	// these silently disables the measurement.
	for _, tag := range []string{
		`"diff_coverage":`, `"command":"make coverage"`, `"report_path":"coverage.lcov"`,
		`"format":"lcov"`, `"min_new_line_coverage":85`, `"base_ref":"release"`,
	} {
		if !contains(w.Body.String(), tag) {
			t.Fatalf("response missing %s:\n%s", tag, w.Body.String())
		}
	}

	// The SPA-readable render path (the SECOND construction site) carries
	// the same resolution.
	rreq := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	rw := httptest.NewRecorder()
	s.Handler().ServeHTTP(rw, rreq)
	if rw.Code != http.StatusOK {
		t.Fatalf("render status = %d, want 200:\n%s", rw.Code, rw.Body.String())
	}
	var rendered promptResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &rendered); err != nil {
		t.Fatalf("decode render: %v", err)
	}
	if rendered.DiffCoverage == nil || *rendered.DiffCoverage != want {
		t.Fatalf("render DiffCoverage = %+v, want %+v", rendered.DiffCoverage, want)
	}
}

// TestGetStagePrompt_DiffCoverageOmittedWhenAbsent asserts the
// byte-identical back-compat path: with no spec constraint the object is
// OMITTED entirely, so a non-declaring workflow's response is unchanged
// and the runner runs no coverage command.
func TestGetStagePrompt_DiffCoverageOmittedWhenAbsent(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)

	rr.runRow = &run.Run{
		ID:            runID,
		Repo:          "kuhlman-labs/example",
		WorkflowID:    "feature_change",
		TriggerSource: "manual",
		WorkflowSpec: []byte("version: \"1.5\"\n" +
			"workflows:\n" +
			"  feature_change:\n" +
			"    stages:\n" +
			"      - id: plan\n" +
			"        type: plan\n" +
			"        executor:\n" +
			"          agent: claude-code\n"),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.DiffCoverage != nil {
		t.Fatalf("DiffCoverage = %+v, want nil", resp.DiffCoverage)
	}
	if contains(w.Body.String(), "diff_coverage") {
		t.Fatalf("diff_coverage key must be omitted when absent:\n%s", w.Body.String())
	}
}

// TestResolveDiffCoverageConfig_Degradations pins each fail-open branch of
// the resolver: a run with no cached spec, an unparseable spec, a workflow
// id absent from the spec, and a stage type absent from the workflow each
// yield nil — no measurement request, and symmetrically no gate, because
// the same spec lookup drives the backend's own constraint load.
func TestResolveDiffCoverageConfig_Degradations(t *testing.T) {
	s, _, _, _ := newPromptServer(t)
	base := diffCoverageSpecYAML("implement")

	cases := []struct {
		name       string
		spec       []byte
		workflowID string
		stageType  run.StageType
	}{
		{"no cached spec", nil, "feature_change", run.StageTypeImplement},
		{"unparseable spec", []byte("{{{not yaml"), "feature_change", run.StageTypeImplement},
		{"workflow not in spec", base, "other_workflow", run.StageTypeImplement},
		{"stage type not in workflow", base, "feature_change", run.StageTypePlan},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := s.resolveDiffCoverageConfig(context.Background(), &run.Run{
				ID:           uuid.New(),
				WorkflowID:   tc.workflowID,
				WorkflowSpec: tc.spec,
			}, tc.stageType)
			if got != nil {
				t.Errorf("resolveDiffCoverageConfig = %+v, want nil", got)
			}
		})
	}
}

// TestResolveDiffCoverageConfig_MostRestrictiveWins pins that a stage
// declaring the constraint twice resolves to the HIGHEST threshold,
// matching mergeConstraints — so the runner measures against the same
// threshold the backend will enforce.
func TestResolveDiffCoverageConfig_MostRestrictiveWins(t *testing.T) {
	s, _, _, _ := newPromptServer(t)
	got := s.resolveDiffCoverageConfig(context.Background(), &run.Run{
		ID:         uuid.New(),
		WorkflowID: "feature_change",
		WorkflowSpec: []byte("version: \"1.6\"\n" +
			"workflows:\n" +
			"  feature_change:\n" +
			"    stages:\n" +
			"      - id: implement\n" +
			"        type: implement\n" +
			"        executor:\n" +
			"          agent: claude-code\n" +
			"        constraints:\n" +
			"          - diff_coverage:\n" +
			"              command: low\n" +
			"              report_path: a.lcov\n" +
			"              min_new_line_coverage: 50\n" +
			"          - diff_coverage:\n" +
			"              command: high\n" +
			"              report_path: b.lcov\n" +
			"              min_new_line_coverage: 95\n"),
	}, run.StageTypeImplement)
	if got == nil {
		t.Fatal("resolveDiffCoverageConfig = nil, want the declared constraint")
	}
	if got.MinNewLineCoverage != 95 || got.Command != "high" {
		t.Errorf("resolved = %+v, want the 95%% entry", got)
	}
}

// goldenExemptPromptJSON reads the CROSS-MODULE GOLDEN FIXTURE for the
// scope-completeness exempt prompt-response fields (#2501) from the SINGLE
// shared file testdata/wire/exempt_prompt_fields.json.
//
// ONE SOURCE OF TRUTH (#2558): the runner's decode test
// (runner/cmd/fishhawk-runner/main_test.go) reads the SAME file. There is no
// backend-local golden left to update in isolation — THIS test asserts the
// four-key projection of the marshalled promptResponse EQUALS these bytes, and
// updating the fixture to match a backend tag change then reddens the runner's
// decode of the same bytes. A single-process end-to-end is impossible (the
// runner and backend are separate Go modules, import direction one-way, no
// shared wire package), so the shared BYTES are the seam. The struct-level TAG
// parity these bytes stand in for is now ALSO pinned by
// backend/internal/wirecontract's TestCrossModuleWireParity.
//
// This helper REQUIRES the full repo tree (it walks to the go.work marker) and
// FAILS CLOSED on a read error — a missing fixture must never degrade to a
// skipped comparison. It trims a single trailing newline (operator condition 2)
// so the fixture is correct whether or not whitespace tooling appends one; the
// comparison is byte-for-byte in every other respect.
func goldenExemptPromptJSON(t *testing.T) string {
	t.Helper()
	path := filepath.Join(repoRoot(t), "testdata", "wire", "exempt_prompt_fields.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared exempt prompt fixture %s: %v", path, err)
	}
	return strings.TrimSuffix(string(b), "\n")
}

// exemptAuditFake serves ListForRunByCategory from an in-memory,
// sequence-ordered entry list so the emission-gate tests can compose any
// ordering of scope_completeness_parked / _exempted / _failed entries. listErr
// drives the fail-closed read-error branch.
type exemptAuditFake struct {
	auditCapture
	entries []*audit.Entry
	listErr error
	// listErrSpares names a category listErr does NOT fail, so a fixture can
	// fail the gate's reads while another fail-closed read on the same handler
	// path still succeeds.
	listErrSpares string
}

func (a *exemptAuditFake) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.listErr != nil && category != a.listErrSpares {
		return nil, a.listErr
	}
	var out []*audit.Entry
	for _, e := range a.entries {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

func scopeDecisionEntry(stageID uuid.UUID, category string, seq int64) *audit.Entry {
	id := stageID
	return &audit.Entry{Sequence: seq, StageID: &id, Category: category, Payload: []byte(`{}`)}
}

// scopeDecisionEntryPayload is scopeDecisionEntry with an explicit payload, used
// to drive the #2563 base-SHA audit-fallback (a scope_completeness_parked entry
// carrying base_sha) and the undecodable-payload fail-closed branch.
func scopeDecisionEntryPayload(stageID uuid.UUID, category string, seq int64, payload string) *audit.Entry {
	id := stageID
	return &audit.Entry{Sequence: seq, StageID: &id, Category: category, Payload: []byte(payload)}
}

// exemptPromptCase drives the REAL /prompt handler for an implement stage in
// the given park/audit state and returns the marshalled body's top-level keys.
// A listErr fails every audit read EXCEPT approval_submitted: the implement
// scope's approval reads refuse the whole prompt on their own failure (503
// scope_approval_unreadable, #6192), which would mask the gate under test.
func exemptPromptKeys(t *testing.T, park *run.ScopeCompletenessPark, entries []*audit.Entry, listErr error) map[string]json.RawMessage {
	t.Helper()
	return exemptPromptKeysWithAudit(t, park, func(stageID uuid.UUID) audit.Repository {
		au := &exemptAuditFake{listErr: listErr, listErrSpares: "approval_submitted"}
		for _, e := range entries {
			id := stageID
			e.StageID = &id
			au.entries = append(au.entries, e)
		}
		return au
	})
}

// exemptPromptKeysWithAudit is exemptPromptKeys' audit-repository seam: auditFor
// builds the repository for the generated stage id, and a NIL auditFor wires the
// server with NO AuditRepo at all — the unconfigured-chain fail-closed branch of
// the emission gate, which a typed-nil fake could not reach (a non-nil interface
// holding a nil pointer passes the handler's `== nil` guard and then derefs).
func exemptPromptKeysWithAudit(t *testing.T, park *run.ScopeCompletenessPark,
	auditFor func(stageID uuid.UUID) audit.Repository) map[string]json.RawMessage {
	t.Helper()
	s, runID, stageID, priv := exemptPromptFixture(t, park, auditFor)
	return exemptBodyKeys(t, promptRequest(t, s, runID, stageID, priv, ""), "/prompt")
}

// exemptPromptFixture builds the implement-stage server both emission-gate
// surfaces drive: the signed runner-facing /prompt endpoint and the unsigned
// SPA-readable /prompt-render endpoint. Shared so the two surfaces are proven
// against the SAME park + audit state rather than two hand-built ones.
func exemptPromptFixture(t *testing.T, park *run.ScopeCompletenessPark,
	auditFor func(stageID uuid.UUID) audit.Repository) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey) {
	t.Helper()
	return exemptPromptFixtureRun(t, park, auditFor, nil)
}

// exemptPromptFixtureChild is exemptPromptFixture for a DECOMPOSITION CHILD
// (E55.16 / #3916): the run row carries DecomposedFrom = parentID and nothing
// else changes. SliceIndex stays nil and there is no plan, so the prompt
// handler's decomposed-scope guard does not engage — the callers assert 200
// (exemptBodyKeys) before reading keys, so an engaged guard surfaces as a
// fixture failure, not a false pass.
func exemptPromptFixtureChild(t *testing.T, parentID uuid.UUID, park *run.ScopeCompletenessPark,
	auditFor func(stageID uuid.UUID) audit.Repository) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey) {
	t.Helper()
	return exemptPromptFixtureRun(t, park, auditFor, func(r *run.Run) { r.DecomposedFrom = &parentID })
}

// exemptPromptFixtureRun is the shared body of the two fixtures above;
// mutateRun (nil = none) edits the run row before the server is built.
func exemptPromptFixtureRun(t *testing.T, park *run.ScopeCompletenessPark,
	auditFor func(stageID uuid.UUID) audit.Repository, mutateRun func(*run.Run)) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey) {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	runID := uuid.New()
	stageID := uuid.New()
	var au audit.Repository
	if auditFor != nil {
		au = auditFor(stageID)
	}
	priv, _ := sf.issue(t, runID)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change",
		TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef,
	}
	if mutateRun != nil {
		mutateRun(rr.runRow)
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement, ScopeCompletenessPark: park}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, AuditRepo: au})
	s.promptIssueGetterOverride = &stubIssueGetter{issue: &githubclient.Issue{Number: 42, Title: "t", Body: "b", State: "open"}}
	return s, runID, stageID, priv
}

func exemptBodyKeys(t *testing.T, w *httptest.ResponseRecorder, surface string) map[string]json.RawMessage {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("%s status = %d, want 200:\n%s", surface, w.Code, w.Body.String())
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &keys); err != nil {
		t.Fatalf("decode %s body: %v", surface, err)
	}
	return keys
}

// exemptRenderKeys is exemptPromptKeys' /prompt-render sibling: same park +
// audit state, driven through the UNSIGNED render handler, whose emission is a
// separate wiring call into the shared gate.
func exemptRenderKeys(t *testing.T, park *run.ScopeCompletenessPark, entries []*audit.Entry) map[string]json.RawMessage {
	t.Helper()
	s, _, stageID, _ := exemptPromptFixture(t, park, func(sid uuid.UUID) audit.Repository {
		au := &exemptAuditFake{}
		for _, e := range entries {
			id := sid
			e.StageID = &id
			au.entries = append(au.entries, e)
		}
		return au
	})
	return exemptBodyKeys(t, promptRenderRequest(t, s, stageID), "/prompt-render")
}

// assertGoldenExemptProjection projects exactly the three golden keys out of an
// emitted body and compares BYTES against the cross-module fixture. A renamed
// or dropped key leaves the projection short and fails here; the runner's peer
// copy then fails to decode.
func assertGoldenExemptProjection(t *testing.T, keys map[string]json.RawMessage, surface string) {
	t.Helper()
	golden := goldenExemptPromptJSON(t)
	var goldenKeys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(golden), &goldenKeys); err != nil {
		t.Fatal(err)
	}
	projection := map[string]json.RawMessage{}
	for k := range goldenKeys {
		if raw, ok := keys[k]; ok {
			projection[k] = raw
		}
	}
	got, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != golden {
		t.Errorf("%s: emitted exempt-field projection drifted from the cross-module golden fixture:\n got: %s\nwant: %s", surface, got, golden)
	}
}

func assertNoExemptKeys(t *testing.T, keys map[string]json.RawMessage, why string) {
	t.Helper()
	for _, k := range []string{"open_pr_from_held_commit", "held_commit_sha", "held_commit_branch", "held_commit_base_sha"} {
		if raw, ok := keys[k]; ok {
			t.Errorf("%s: key %q must be ABSENT from the marshalled body, got %s", why, k, raw)
		}
	}
}

func exemptPark() *run.ScopeCompletenessPark {
	return &run.ScopeCompletenessPark{
		HeldCommitSHA:   "1111111111111111111111111111111111111111",
		RunBranch:       "fishhawk/run-11112222/stage-99990000",
		VerifiedTreeSHA: "2222222222222222222222222222222222222222",
		BaseSHA:         "3333333333333333333333333333333333333333",
		UnsatisfiedAssertions: []run.UnsatisfiedAssertion{
			{Type: "file_contains", Path: "a.go", Literal: "ALPHA"},
		},
	}
}

// TestPromptExemptFields_EmissionGate executes EVERY emission case of the
// #2501 held-commit gate against RAW JSON KEYS of the marshalled body (the tag
// is the contract, not the Go struct). The gate is the only thing standing
// between the widened awaiting_scope_decision → pending edge and a PR opened
// from a commit no operator accepted, so each case is asserted, not reasoned
// about.
func TestPromptExemptFields_EmissionGate(t *testing.T) {
	stageID := uuid.New() // placeholder; exemptPromptKeys rewrites StageID

	t.Run("ordinary_implement_dispatch", func(t *testing.T) {
		assertNoExemptKeys(t, exemptPromptKeys(t, nil, nil, nil), "an ordinary implement dispatch (no park)")
	})

	t.Run("parked_but_undecided", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		}, nil)
		assertNoExemptKeys(t, keys, "a parked-but-UNDECIDED stage")
	})

	t.Run("fail_decided", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessFailed, 2),
		}, nil)
		assertNoExemptKeys(t, keys, "a FAIL-decided park")
	})

	t.Run("exempt_decided_emits_the_golden_projection", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		}, nil)
		assertGoldenExemptProjection(t, keys, "/prompt")
	})

	// #2559: the gate refuses a stage still in awaiting_scope_decision itself. The
	// fixture is a complete park whose newest entry is exempted, so every other arm
	// passes and the prompt handlers serve a parked stage: only the state guard
	// withholds the fields. An entry like this could outlive a failed transition
	// before #2559 made the two commit together.
	exemptInState := func(t *testing.T, state run.StageState) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey) {
		t.Helper()
		s, runID, sid, priv := exemptPromptFixture(t, exemptPark(), func(sid uuid.UUID) audit.Repository {
			return &exemptAuditFake{entries: []*audit.Entry{
				scopeDecisionEntry(sid, CategoryScopeCompletenessParked, 1),
				scopeDecisionEntry(sid, CategoryScopeCompletenessExempted, 2),
			}}
		})
		s.cfg.RunRepo.(*promptRunRepo).stage.State = state
		return s, runID, sid, priv
	}

	t.Run("parked_with_newest_exempted_never_emits_on_prompt", func(t *testing.T) {
		s, runID, sid, priv := exemptInState(t, run.StageStateAwaitingScopeDecision)
		keys := exemptBodyKeys(t, promptRequest(t, s, runID, sid, priv, ""), "/prompt")
		assertNoExemptKeys(t, keys, "/prompt on a stage still parked")
	})

	t.Run("parked_with_newest_exempted_never_emits_on_prompt_render", func(t *testing.T) {
		s, _, sid, _ := exemptInState(t, run.StageStateAwaitingScopeDecision)
		keys := exemptBodyKeys(t, promptRenderRequest(t, s, sid), "/prompt-render")
		assertNoExemptKeys(t, keys, "/prompt-render on a stage still parked")
	})

	// The guard names the parked state alone: every state a resumed stage passes
	// through on its way to opening the held commit's PR must still emit.
	for _, state := range []run.StageState{
		run.StageStatePending, run.StageStateAwaitingHostDispatch,
		run.StageStateDispatched, run.StageStateRunning,
	} {
		t.Run("exempt_decided_emits_in_"+string(state), func(t *testing.T) {
			s, runID, sid, priv := exemptInState(t, state)
			assertGoldenExemptProjection(t,
				exemptBodyKeys(t, promptRequest(t, s, runID, sid, priv, ""), "/prompt"), "/prompt in "+string(state))
			assertGoldenExemptProjection(t,
				exemptBodyKeys(t, promptRenderRequest(t, s, sid), "/prompt-render"), "/prompt-render in "+string(state))
		})
	}

	t.Run("re_parked_after_exempt", func(t *testing.T) {
		// The parked entry is NEWER than the exempted one → newest-wins refuses.
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 3),
		}, nil)
		assertNoExemptKeys(t, keys, "a stage RE-PARKED after an earlier exempt")
	})

	// #2630 SELF-INVALIDATION: an `exempted` decision SUPERSEDED by a newer
	// lineage entry — the PR opened, a fix-up landed, or a child pushed — is no
	// longer the newest, so the widened category walk demotes it and the gate
	// emits nothing. Without the invalidator categories in the walk the exempted
	// entry would stay newest and the runner would re-enter the PR-open
	// short-circuit on the next dispatch (the sticky re-entry #2630 exists to
	// close). COUNTERFACTUAL: removing `pull_request_opened` from the widened list
	// reddens exempt_superseded_by_pull_request_opened.
	t.Run("exempt_superseded_by_pull_request_opened", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
			scopeDecisionEntry(stageID, "pull_request_opened", 3),
		}, nil)
		assertNoExemptKeys(t, keys, "an exempt SUPERSEDED by a newer pull_request_opened")
	})

	t.Run("exempt_superseded_by_fixup_pushed", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
			scopeDecisionEntry(stageID, "fixup_pushed", 3),
		}, nil)
		assertNoExemptKeys(t, keys, "an exempt SUPERSEDED by a newer fixup_pushed")
	})

	t.Run("exempt_superseded_by_child_pushed", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
			scopeDecisionEntry(stageID, "child_pushed", 3),
		}, nil)
		assertNoExemptKeys(t, keys, "an exempt SUPERSEDED by a newer child_pushed")
	})

	t.Run("nil_audit_repo_fails_closed", func(t *testing.T) {
		// The chain is UNREADABLE because it is not configured at all — the
		// second enumerated fail-closed branch. The park itself looks fully
		// exempt-worthy (held commit + branch present), so the ONLY thing
		// withholding the fields is the guard.
		keys := exemptPromptKeysWithAudit(t, exemptPark(), nil)
		assertNoExemptKeys(t, keys, "a server with NO AuditRepo configured (fail-closed)")
	})

	t.Run("audit_repo_list_error_fails_closed", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		}, errors.New("audit read exploded"))
		assertNoExemptKeys(t, keys, "an AuditRepo list error (fail-closed)")
	})

	t.Run("exempted_but_park_carries_no_held_commit", func(t *testing.T) {
		keys := exemptPromptKeys(t, &run.ScopeCompletenessPark{VerifiedTreeSHA: "t"}, []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		}, nil)
		assertNoExemptKeys(t, keys, "an exempt-resolved park with no held commit SHA/branch")
	})

	// ---- #2563 base-SHA source modes. The exempt case above (which uses
	// exemptPark, carrying BaseSHA) already covers the park-field source. ----

	t.Run("base_from_parked_audit_fallback_unblocks_legacy_park", func(t *testing.T) {
		// A pre-#2563 legacy park: held commit + branch present, but BaseSHA
		// EMPTY (the field did not exist when it parked). The base SHA must
		// resolve from the newest scope_completeness_parked audit payload — the
		// mode that makes an already-parked row (e.g. #2169's) resumable. The
		// payload base_sha equals the golden's so the full projection emits.
		legacy := exemptPark()
		legacy.BaseSHA = ""
		keys := exemptPromptKeys(t, legacy, []*audit.Entry{
			scopeDecisionEntryPayload(stageID, CategoryScopeCompletenessParked, 1,
				`{"base_sha":"3333333333333333333333333333333333333333"}`),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		}, nil)
		assertGoldenExemptProjection(t, keys, "/prompt (audit fallback)")
	})

	t.Run("no_base_in_park_or_audit_fails_closed", func(t *testing.T) {
		// Held commit + branch present, but neither the park field NOR the
		// parked audit payload carries base_sha → fail closed, every exempt key
		// (base included) omitted, so the runner takes its ordinary agent path
		// rather than a resume guaranteed to fail category-B.
		legacy := exemptPark()
		legacy.BaseSHA = ""
		keys := exemptPromptKeys(t, legacy, []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1), // payload {}
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		}, nil)
		assertNoExemptKeys(t, keys, "an exempt park with no base SHA in the park field or the parked audit payload")
	})

	t.Run("undecodable_parked_payload_fails_closed", func(t *testing.T) {
		// The park field is empty and the parked audit payload is unparseable →
		// fail closed rather than emit on an unresolvable base SHA.
		legacy := exemptPark()
		legacy.BaseSHA = ""
		keys := exemptPromptKeys(t, legacy, []*audit.Entry{
			scopeDecisionEntryPayload(stageID, CategoryScopeCompletenessParked, 1, `{not-json`),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		}, nil)
		assertNoExemptKeys(t, keys, "an exempt park whose parked audit payload is undecodable")
	})
}

// TestPromptRenderExemptFields_EmissionGate covers the SECOND wiring call into
// the #2501 gate: resolveHeldCommitExemption is invoked from BOTH
// handleGetStagePrompt and handleGetStagePromptRender, and every case above
// drives only the runner-facing /prompt path. The gate's decision logic is
// shared and exhaustively executed there, so what is at risk here is the thin
// wiring call itself — a render handler that never populated the fields (or
// populated them unconditionally) would leave the SPA preview disagreeing with
// what the runner is served. Both directions are asserted: the emitting case
// against the same cross-module golden bytes, and one refusing case.
func TestPromptRenderExemptFields_EmissionGate(t *testing.T) {
	stageID := uuid.New() // placeholder; exemptRenderKeys rewrites StageID

	t.Run("exempt_decided_emits_the_golden_projection", func(t *testing.T) {
		keys := exemptRenderKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		})
		assertGoldenExemptProjection(t, keys, "/prompt-render")
	})

	t.Run("fail_decided", func(t *testing.T) {
		keys := exemptRenderKeys(t, exemptPark(), []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessFailed, 2),
		})
		assertNoExemptKeys(t, keys, "/prompt-render on a FAIL-decided park")
	})
}

// fixupTriggerEntry is a stage_fixup_triggered audit entry carrying one routed
// concern — the shape the fix-up handler writes to re-open an implement stage
// for a bounded fix-up pass. Its presence for THIS stage is what makes
// handleGetStagePrompt / handleGetStagePromptRender derive fixup=true.
func fixupTriggerEntry(stageID uuid.UUID, seq int64) *audit.Entry {
	id := stageID
	return &audit.Entry{
		Sequence: seq, StageID: &id, Category: CategoryStageFixupTriggered,
		Payload: []byte(`{"concerns":[{"severity":"high","category":"correctness","note":"fix the thing"}]}`),
	}
}

// TestPromptExemptFields_FixupDispatchRefusesEmission is the #2630 TRIGGER fix,
// asserted through the REAL prompt handler over httptest (operator condition 4),
// not only the unit resolver: a fix-up dispatch onto an exempt-resolved park
// must NOT emit the held-commit fields. Emitting them would send the runner to
// its pre-agent openHeldCommitPR short-circuit and discard the 15KB fix-up
// prompt it just fetched — the sticky re-entry that stranded a stage in
// `running` forever. Both the runner-facing /prompt (the dispatch path) and the
// SPA-readable /prompt-render are covered, because both handlers derive `fixup`
// identically and the two responses MUST stay byte-consistent (a divergence
// would show the operator a preview the runner never receives).
//
// COUNTERFACTUAL: deleting the `if fixup` refusal in resolveHeldCommitExemption
// makes both subtests emit the held-commit fields and turns them red. The
// control below (identical exempt state WITHOUT the fix-up trigger) DOES emit,
// so each RED lands on the fixup guard rather than a broken fixture.
func TestPromptExemptFields_FixupDispatchRefusesEmission(t *testing.T) {
	stageID := uuid.New() // placeholder; the helpers rewrite StageID

	exemptEntries := func() []*audit.Entry {
		return []*audit.Entry{
			scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
			scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
			fixupTriggerEntry(stageID, 3),
		}
	}

	// CONTROL: the SAME exempt state WITHOUT the fix-up trigger emits the golden
	// projection, proving the refusals below discriminate the fixup guard.
	control := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
	}, nil)
	assertGoldenExemptProjection(t, control, "/prompt control (no fix-up trigger)")

	t.Run("dispatch", func(t *testing.T) {
		keys := exemptPromptKeys(t, exemptPark(), exemptEntries(), nil)
		assertNoExemptKeys(t, keys,
			"a fix-up dispatch on an exempt-resolved park must run the fix-up, never emit held-commit fields")
	})

	t.Run("render", func(t *testing.T) {
		keys := exemptRenderKeys(t, exemptPark(), exemptEntries())
		assertNoExemptKeys(t, keys,
			"the SPA render must stay byte-consistent with the runner-facing fix-up refusal")
	})
}

// ---------------------------------------------------------------------------
// PR-open CHECKPOINT resume (#2169): resolvePushCheckpointResume's emission
// gate. These reuse the #2501 exempt scaffolding above (exemptAuditFake /
// exemptPromptKeys / exemptRenderKeys / assertNoExemptKeys) because the two
// gates emit the SAME held-commit fields and must be proven on the same
// surfaces — with the resume additionally carrying held_commit_resume_kind.
// ---------------------------------------------------------------------------

const (
	checkpointHeadSHA = "4444444444444444444444444444444444444444"
	checkpointBaseSHA = "5555555555555555555555555555555555555555"
	checkpointBranch  = "fishhawk/run-2169/stage-checkpoint"
)

// checkpointFailedEntry is a pull_request_failed audit entry carrying a
// complete push_checkpoint — what the runner's post-push failure report writes.
func checkpointFailedEntry(seq int64) *audit.Entry {
	return scopeDecisionEntryPayload(uuid.Nil, "pull_request_failed", seq, `{
		"category":"C","reason":"open PR: 503",
		"push_checkpoint":{"branch":"`+checkpointBranch+`","head_sha":"`+checkpointHeadSHA+
		`","base_sha":"`+checkpointBaseSHA+`","verified_tree_sha":"6666666666666666666666666666666666666666"}}`)
}

// assertNoResumeKey asserts held_commit_resume_kind is absent, the companion of
// assertNoExemptKeys for the resume discriminator.
func assertNoResumeKey(t *testing.T, keys map[string]json.RawMessage, why string) {
	t.Helper()
	if raw, ok := keys["held_commit_resume_kind"]; ok {
		t.Errorf("%s: key %q must be ABSENT from the marshalled body, got %s", why, "held_commit_resume_kind", raw)
	}
}

// assertNoResumeEmission is the shared fail-closed assertion for the whole
// matrix below: NONE of the held-commit fields and NOT the resume kind.
func assertNoResumeEmission(t *testing.T, keys map[string]json.RawMessage, why string) {
	t.Helper()
	assertNoExemptKeys(t, keys, why)
	assertNoResumeKey(t, keys, why)
}

// assertResumeEmission asserts the full four-field resume emission.
func assertResumeEmission(t *testing.T, keys map[string]json.RawMessage, surface string) {
	t.Helper()
	for key, want := range map[string]string{
		"open_pr_from_held_commit": `true`,
		"held_commit_sha":          `"` + checkpointHeadSHA + `"`,
		"held_commit_branch":       `"` + checkpointBranch + `"`,
		"held_commit_base_sha":     `"` + checkpointBaseSHA + `"`,
		"held_commit_resume_kind":  `"pr_open"`,
	} {
		raw, ok := keys[key]
		if !ok {
			t.Errorf("%s: %s must be emitted on a checkpoint resume", surface, key)
			continue
		}
		if string(raw) != want {
			t.Errorf("%s: %s = %s, want %s", surface, key, raw, want)
		}
	}
}

// TestResolvePushCheckpointResume_EmitsOnNewestCheckpoint is the happy path: an
// implement stage (no park) whose newest audit entry is a checkpoint-bearing
// pull_request_failed emits all four held-commit fields plus the pr_open resume
// kind — on the runner-facing /prompt AND the SPA-readable /prompt-render, so
// the two surfaces stay byte-consistent.
func TestResolvePushCheckpointResume_EmitsOnNewestCheckpoint(t *testing.T) {
	entries := []*audit.Entry{checkpointFailedEntry(7)}
	assertResumeEmission(t, exemptPromptKeys(t, nil, entries, nil), "/prompt")
	assertResumeEmission(t, exemptRenderKeys(t, nil, []*audit.Entry{checkpointFailedEntry(7)}), "/prompt-render")
}

// TestResolvePushCheckpointResume_NewestIsPullRequestOpened is the
// SELF-INVALIDATION property: once a resume succeeds and the PR opens, the
// pull_request_opened entry is newest, so a later retry must take the ordinary
// agent path rather than re-opening a PR that already exists.
func TestResolvePushCheckpointResume_NewestIsPullRequestOpened(t *testing.T) {
	entries := []*audit.Entry{
		checkpointFailedEntry(7),
		scopeDecisionEntry(uuid.Nil, "pull_request_opened", 8),
	}
	assertNoResumeEmission(t, exemptPromptKeys(t, nil, entries, nil),
		"a stage whose newest entry is pull_request_opened has already resumed")
}

// TestResolvePushCheckpointResume_NewestIsScopeParkEntry pins the
// newest-entry-must-be-a-checkpoint rule against the scope-completeness classes:
// a stage that checkpointed and LATER parked is awaiting an operator decision,
// not a resume. COUNTERFACTUAL (2): deleting the newest-wins rule reddens this.
func TestResolvePushCheckpointResume_NewestIsScopeParkEntry(t *testing.T) {
	entries := []*audit.Entry{
		checkpointFailedEntry(7),
		scopeDecisionEntry(uuid.Nil, CategoryScopeCompletenessParked, 9),
	}
	assertNoResumeEmission(t, exemptPromptKeys(t, nil, entries, nil),
		"a stage whose newest entry is a scope park must not resume")
}

// TestResolvePushCheckpointResume_NewestIsFixupPushed and _NewestIsChildPushed
// name the two remaining invalidator categories the gate walks (operator
// binding condition 3): each must supersede an older checkpoint. Without them
// in pushCheckpointCategories the walk would not see them at all and the stale
// checkpoint would still read as newest.
func TestResolvePushCheckpointResume_NewestIsFixupPushed(t *testing.T) {
	entries := []*audit.Entry{
		checkpointFailedEntry(7),
		scopeDecisionEntry(uuid.Nil, "fixup_pushed", 11),
	}
	assertNoResumeEmission(t, exemptPromptKeys(t, nil, entries, nil),
		"a stage whose newest entry is fixup_pushed must not resume")
}

func TestResolvePushCheckpointResume_NewestIsChildPushed(t *testing.T) {
	entries := []*audit.Entry{
		checkpointFailedEntry(7),
		scopeDecisionEntry(uuid.Nil, "child_pushed", 12),
	}
	assertNoResumeEmission(t, exemptPromptKeys(t, nil, entries, nil),
		"a stage whose newest entry is child_pushed must not resume")
}

// TestResolvePushCheckpointResume_NewestFailedCarriesNoCheckpoint is the
// PRE-PUSH failure: the ordinary category-B/C failure whose report carried no
// coordinates. There is nothing on a branch to resume from.
func TestResolvePushCheckpointResume_NewestFailedCarriesNoCheckpoint(t *testing.T) {
	entries := []*audit.Entry{
		scopeDecisionEntryPayload(uuid.Nil, "pull_request_failed", 7,
			`{"category":"B","reason":"commit would not compile"}`),
	}
	assertNoResumeEmission(t, exemptPromptKeys(t, nil, entries, nil),
		"a pre-push failure report carries no checkpoint")
}

// TestResolvePushCheckpointResume_IncompleteCheckpoint covers each individually
// unusable coordinate. head_sha and branch are the resume's own inputs;
// base_sha is required because the backend's success-arm validate() rejects an
// artifact without it, so emitting on a base-less checkpoint would open a PR
// and then always fail category-B, orphaning it (#2562/#2563).
func TestResolvePushCheckpointResume_IncompleteCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"CheckpointMissingHeadSHA", `{"push_checkpoint":{"branch":"b","head_sha":"","base_sha":"c"}}`},
		{"CheckpointMissingBranch", `{"push_checkpoint":{"branch":"","head_sha":"h","base_sha":"c"}}`},
		{"CheckpointMissingBaseSHA", `{"push_checkpoint":{"branch":"b","head_sha":"h","base_sha":""}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := []*audit.Entry{scopeDecisionEntryPayload(uuid.Nil, "pull_request_failed", 7, tc.payload)}
			assertNoResumeEmission(t, exemptPromptKeys(t, nil, entries, nil),
				"an incomplete checkpoint must not be resumed")
		})
	}
}

// TestResolvePushCheckpointResume_UndecodablePayload: a pull_request_failed
// entry whose payload is not JSON fails closed rather than panicking or
// emitting on a half-read struct.
func TestResolvePushCheckpointResume_UndecodablePayload(t *testing.T) {
	entries := []*audit.Entry{scopeDecisionEntryPayload(uuid.Nil, "pull_request_failed", 7, `{not json`)}
	assertNoResumeEmission(t, exemptPromptKeys(t, nil, entries, nil),
		"an undecodable payload must fail closed")
}

// TestResolvePushCheckpointResume_NoEntryForStage: entries exist for the run
// but none for THIS stage (the per-stage filter), so there is no checkpoint.
func TestResolvePushCheckpointResume_NoEntryForStage(t *testing.T) {
	other := uuid.New()
	e := checkpointFailedEntry(7)
	// exemptPromptKeys re-stamps StageID onto every entry, so drive the
	// no-entry-for-this-stage case through the audit seam directly.
	keys := exemptPromptKeysWithAudit(t, nil, func(_ uuid.UUID) audit.Repository {
		e.StageID = &other
		return &exemptAuditFake{entries: []*audit.Entry{e}}
	})
	assertNoResumeEmission(t, keys, "a checkpoint belonging to another stage must not resume this one")
}

// TestResolvePushCheckpointResume_AuditListError: any ListForRunByCategory
// failure fails closed — an unreadable ledger is not evidence of a checkpoint.
func TestResolvePushCheckpointResume_AuditListError(t *testing.T) {
	assertNoResumeEmission(t,
		exemptPromptKeys(t, nil, []*audit.Entry{checkpointFailedEntry(7)}, errors.New("db down")),
		"an audit read error must fail closed")
}

// TestResolvePushCheckpointResume_NilAuditRepo: with no AuditRepo configured
// the gate cannot read anything, so it emits nothing.
func TestResolvePushCheckpointResume_NilAuditRepo(t *testing.T) {
	assertNoResumeEmission(t, exemptPromptKeysWithAudit(t, nil, nil),
		"an unconfigured audit repository must fail closed")
}

// TestResolvePushCheckpointResume_NonImplementStage and _FixupDispatch are
// driven through the gate DIRECTLY: neither state is expressible through the
// exempt fixture (which hard-wires an implement stage, and derives `fixup` from
// routed review concerns).
//
// _FixupDispatch is COUNTERFACTUAL (3). It matters because a fix-up dispatch
// exists precisely to re-invoke the agent with the reviewer's concerns; taking
// the resume short-circuit would open a PR from the UNFIXED commit and report
// the fix-up as done.
func TestResolvePushCheckpointResume_NonImplementStage(t *testing.T) {
	s, runRow, stage := checkpointGateFixture(t, []*audit.Entry{checkpointFailedEntry(7)})
	stage.Type = run.StageTypeReview
	if _, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, true, true, false); ok {
		t.Error("a non-implement stage must never resume")
	}
}

func TestResolvePushCheckpointResume_FixupDispatch(t *testing.T) {
	s, runRow, stage := checkpointGateFixture(t, []*audit.Entry{checkpointFailedEntry(7)})
	// Control: the SAME state without the fixup flag DOES resolve, so the RED
	// below lands on the fixup guard rather than on a broken fixture.
	if _, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, true, true, false); !ok {
		t.Fatal("fixture must resolve a checkpoint on a non-fixup dispatch")
	}
	if _, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, true, true, true, true, false); ok {
		t.Error("a fix-up dispatch must re-invoke the agent, never take the resume short-circuit")
	}
}

// TestResolvePushCheckpointResume_NilStage: the nil guard.
func TestResolvePushCheckpointResume_NilStage(t *testing.T) {
	s, runRow, _ := checkpointGateFixture(t, []*audit.Entry{checkpointFailedEntry(7)})
	if _, ok := s.resolvePushCheckpointResume(context.Background(), runRow, nil, false, true, true, true, false); ok {
		t.Error("a nil stage must never resume")
	}
}

// checkpointGateFixture builds the minimum a direct resolvePushCheckpointResume
// call needs: a Server with an audit repo serving entries stamped onto the
// generated stage id, plus that run/stage pair.
func checkpointGateFixture(t *testing.T, entries []*audit.Entry) (*Server, *run.Run, *run.Stage) {
	t.Helper()
	runID, stageID := uuid.New(), uuid.New()
	au := &exemptAuditFake{}
	for _, e := range entries {
		id := stageID
		e.StageID = &id
		au.entries = append(au.entries, e)
	}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	return s, &run.Run{ID: runID}, &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
}

// TestPromptHeldCommit_ExemptWinsOverPushCheckpoint pins the PRECEDENCE: a
// stage that is BOTH exempt-resolved (#1231/#2501) and checkpoint-bearing
// (#2169) emits the EXEMPT resolution — the park's coordinates, with an EMPTY
// resume kind. The operator's exempt decision is a judgment about the held
// tree; a checkpoint is a mechanical retry hint, so the judgment wins and the
// two can never both set the fields.
func TestPromptHeldCommit_ExemptWinsOverPushCheckpoint(t *testing.T) {
	// ORDERING MATTERS, and it is what makes this a real counterfactual: the
	// checkpoint entry must be NEWER than the exempt decision, or the checkpoint
	// gate's own newest-wins rule already excludes it and the precedence branch
	// is never reached (both gates would return false-then-true and the `else`
	// would be decorative). With the checkpoint newest, BOTH gates resolve and
	// only the exempt-wins ordering decides which coordinates are emitted.
	entries := []*audit.Entry{
		scopeDecisionEntry(uuid.Nil, CategoryScopeCompletenessExempted, 8),
		checkpointFailedEntry(9),
	}
	keys := exemptPromptKeys(t, exemptPark(), entries, nil)
	// The exempt park's coordinates, byte-for-byte — NOT the checkpoint's.
	assertGoldenExemptProjection(t, keys, "/prompt")
	assertNoResumeKey(t, keys, "an exempt resolution must carry no resume kind")
}

// TestResolveHeldCommitExemption_WithholdsForBuildRequiredPark is the #2548
// prompt-gate counterfactual (c2): DEFENCE IN DEPTH behind the endpoint's
// exempt refusal. A build-required park's held commit has a RED committed tree
// by construction, so even when an `exempted` entry is somehow the NEWEST for
// the stage — a hand-written, legacy, or otherwise anomalous entry the endpoint
// refusal would never have produced — the gate must emit NOTHING.
//
// The exempted entry is seeded BY CONSTRUCTION (an audit fixture), never by
// calling the decision endpoint, so the RED lands on the emission assertion
// rather than on a fixture-setup failure. Deleting the withholding branch emits
// all four held-commit fields and turns this red.
func TestResolveHeldCommitExemption_WithholdsForBuildRequiredPark(t *testing.T) {
	stageID := uuid.New() // placeholder; exemptPromptKeys rewrites StageID

	sliceOne := 1
	buildRequiredPark := func() *run.ScopeCompletenessPark {
		return &run.ScopeCompletenessPark{
			HeldCommitSHA:      "1111111111111111111111111111111111111111",
			RunBranch:          "fishhawk/run-parent/slice-0",
			VerifiedTreeSHA:    "2222222222222222222222222222222222222222",
			BaseSHA:            "3333333333333333333333333333333333333333",
			BuildRequiredPaths: []string{"backend/internal/server/prompt.go"},
			OwningSlices: []run.BuildRequiredOwner{
				{Path: "backend/internal/server/prompt.go", SliceIndex: &sliceOne, SliceTitle: "prompt plumbing"},
			},
		}
	}

	// Every other precondition of the gate is SATISFIED — held commit, branch,
	// base SHA, and an `exempted` entry newest for the stage — so the ONLY thing
	// withholding emission is the build-required branch under test.
	keys := exemptPromptKeys(t, buildRequiredPark(), []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
	}, nil)
	assertNoExemptKeys(t, keys, "an exempted entry on a build-required (exempt-INELIGIBLE, red-tree) park")

	// CONTROL: the identical fixture WITHOUT build-required paths DOES emit, so
	// the assertion above is discriminating the new branch rather than some
	// unrelated precondition failure.
	control := buildRequiredPark()
	control.BuildRequiredPaths = nil
	control.OwningSlices = nil
	controlKeys := exemptPromptKeys(t, control, []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
	}, nil)
	if _, ok := controlKeys["held_commit_sha"]; !ok {
		t.Fatalf("control: the SAME park without build-required paths must still emit the held-commit fields; got keys %v", controlKeys)
	}
}

// TestResolveHeldCommitExemption_AmendedDemotesStaleExempt is the #2591
// prompt-gate counterfactual: an `amend` on a stage that was EARLIER exempted
// must DEMOTE that exemption. An amend means "do NOT ship this tree, re-run
// against a wider scope", so leaving `exempted` newest would re-emit
// open_pr_from_held_commit / held_commit_sha / held_commit_branch /
// held_commit_base_sha and send the runner to its pre-agent openHeldCommitPR
// short-circuit, discarding the widened re-run entirely — the #2630 sticky
// re-entry shape.
//
// Both entries are seeded BY CONSTRUCTION (audit fixtures), never by calling
// the decision endpoint, so the RED lands on the emission assertion rather than
// on fixture setup. Deleting CategoryScopeCompletenessAmended from
// scopeCompletenessDecisionInvalidatorCategories makes the amended entry
// invisible to the newest-wins walk, `exempted` wins again, and all four keys
// are emitted.
func TestResolveHeldCommitExemption_AmendedDemotesStaleExempt(t *testing.T) {
	stageID := uuid.New() // placeholder; exemptPromptKeys rewrites StageID

	keys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessAmended, 3), // NEWER
	}, nil)
	assertNoExemptKeys(t, keys, "an amend that supersedes an earlier exempt on the same stage")

	// CONTROL: the identical fixture WITHOUT the amended entry DOES emit, so the
	// assertion above discriminates the new invalidator rather than some
	// unrelated precondition failure.
	controlKeys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
	}, nil)
	if _, ok := controlKeys["held_commit_sha"]; !ok {
		t.Fatalf("control: the SAME fixture without the amended entry must still emit the held-commit fields; got keys %v", controlKeys)
	}
}

// makeApproveWithSliceAddScopeFilesEntry builds an approval_submitted audit
// entry carrying the CANONICAL index-keyed per-slice add map (#2515) — the
// exact shape writeApprovalAudit records.
func makeApproveWithSliceAddScopeFilesEntry(runID uuid.UUID, m map[string][]string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision":                 "approve",
		"add_scope_files_to_slice": m,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

// TestResolveApprovalAddScopeFiles_SliceChannel_TargetsOnlyOwnSlice is the
// #2515 done-means and the LOAD-BEARING single-owner-file assertion: a
// three-slice decomposition with a per-slice add recorded against slice 1 must
// put the added path in the slice-1 child's effective implement scope and in NO
// other slice's. The sibling slices' resolved scopes are asserted BYTE-IDENTICAL
// to a control run with no per-slice map, so a fold that leaked the whole map
// (the exact add/add fan-in #2103's refusal names) turns this red.
func TestResolveApprovalAddScopeFiles_SliceChannel_TargetsOnlyOwnSlice(t *testing.T) {
	const addedPath = "backend/internal/server/restored.go"

	newParentPlan := func() *plan.Plan {
		return &plan.Plan{
			PlanVersion: "standard_v1",
			Summary:     "parent plan",
			Scope: plan.Scope{
				Files: []plan.ScopeFile{
					{Path: "pkg/a/a.go", Operation: plan.FileOpModify},
					{Path: "pkg/b/b.go", Operation: plan.FileOpModify},
					{Path: "pkg/c/c.go", Operation: plan.FileOpModify},
				},
			},
			Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
			Decomposition: &plan.Decomposition{
				Rationale: "scope split",
				SubPlans: []plan.SubPlanSummary{
					{Title: "Part A", ScopeHint: "A.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
					{Title: "Part B", ScopeHint: "B.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
					{Title: "Part C", ScopeHint: "C.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/c/c.go", Operation: plan.FileOpModify}}}},
				},
			},
		}
	}

	// seed wires a parent decomposed plan + three fan-out children (slice 0/1/2)
	// and returns the server plus the children's implement stage ids, indexed by
	// slice. sliceMap is the per-slice add map recorded on the PARENT's approval
	// row; nil records no map at all (the control).
	seed := func(t *testing.T, sliceMap map[string][]string) (*Server, []uuid.UUID) {
		t.Helper()
		rr := newPromptRunRepo()
		sf := newSigningFake()
		art := newFakeArtifactRepo()

		parentRunID := uuid.New()
		parentPlanStageID := uuid.New()

		planBytes, err := json.Marshal(newParentPlan())
		if err != nil {
			t.Fatalf("marshal parent plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID:       parentPlanStageID,
			Kind:          artifact.KindPlan,
			SchemaVersion: &sv,
			Content:       planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}
		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
			parentRunID: {{ID: parentPlanStageID, RunID: parentRunID, Type: run.StageTypePlan}},
		}
		rr.getRuns[parentRunID] = &run.Run{ID: parentRunID, Repo: "o/r"}

		stageIDs := make([]uuid.UUID, 3)
		for i := 0; i < 3; i++ {
			childRunID := uuid.New()
			childStageID := uuid.New()
			idx := i
			rr.getRuns[childRunID] = &run.Run{
				ID:             childRunID,
				Repo:           "o/r",
				WorkflowID:     "feature_change",
				TriggerSource:  run.TriggerCLI,
				ParentRunID:    &parentRunID,
				DecomposedFrom: &parentRunID,
				SliceIndex:     &idx,
			}
			rr.getStages[childStageID] = &run.Stage{ID: childStageID, RunID: childRunID, Type: run.StageTypeImplement}
			stageIDs[i] = childStageID
		}

		auditByRun := map[uuid.UUID][]*audit.Entry{}
		if sliceMap != nil {
			auditByRun[parentRunID] = []*audit.Entry{
				makeApproveWithSliceAddScopeFilesEntry(parentRunID, sliceMap),
			}
		}
		s := New(Config{
			Addr:         "127.0.0.1:0",
			RunRepo:      rr,
			SigningRepo:  sf,
			ArtifactRepo: art,
			AuditRepo:    &feedbackAuditRepo{byRunID: auditByRun},
		})
		s.promptIssueGetterOverride = &stubIssueGetter{}
		return s, stageIDs
	}

	// renderScope returns the child's effective scope.files paths plus the
	// rendered prompt TEXT (where the agent-facing "Operator-added scope files"
	// section lives).
	renderScope := func(t *testing.T, s *Server, stageID uuid.UUID) ([]string, string) {
		t.Helper()
		w := promptRenderRequest(t, s, stageID)
		if w.Code != http.StatusOK {
			t.Fatalf("prompt-render status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp struct {
			Prompt     string `json:"prompt"`
			ScopeFiles []struct {
				Path string `json:"path"`
			} `json:"scope_files"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode prompt-render: %v\n%s", err, w.Body.String())
		}
		paths := make([]string, 0, len(resp.ScopeFiles))
		for _, f := range resp.ScopeFiles {
			paths = append(paths, f.Path)
		}
		return paths, resp.Prompt
	}

	// Control: identical fixture with NO per-slice map recorded.
	control, controlStages := seed(t, nil)
	controlScopes := make([][]string, 3)
	for i := 0; i < 3; i++ {
		controlScopes[i], _ = renderScope(t, control, controlStages[i])
	}
	const operatorAddedHeading = "Operator-added scope files (approved — in-scope, do NOT request an amendment)"

	// Per-slice add targeted at slice 1 ONLY.
	s, stageIDs := seed(t, map[string][]string{"1": {addedPath}})

	for i := 0; i < 3; i++ {
		got, promptText := renderScope(t, s, stageIDs[i])
		has := false
		for _, p := range got {
			if p == addedPath {
				has = true
			}
		}
		if i == 1 {
			if !has {
				t.Errorf("slice-1 child scope_files missing the per-slice add %q; got %v", addedPath, got)
			}
			// The agent must SEE the added path as operator-added so it does not
			// file a redundant mid-stage amendment for an already-folded path.
			// Assert it appears INSIDE that section, not merely anywhere in the
			// prompt (the enforced scope list also names it).
			hdr := strings.Index(promptText, operatorAddedHeading)
			if hdr < 0 {
				t.Fatalf("slice-1 child prompt missing the %q section:\n%s", operatorAddedHeading, promptText)
			}
			if !strings.Contains(promptText[hdr:], addedPath) {
				t.Errorf("slice-1 child prompt's operator-added section missing %q:\n%s", addedPath, promptText[hdr:])
			}
			continue
		}
		if strings.Contains(promptText, operatorAddedHeading) {
			t.Errorf("slice-%d child prompt renders an operator-added section; the per-slice add must not reach a sibling slice", i)
		}
		if has {
			t.Errorf("slice-%d child scope_files contains %q — the per-slice add fanned into a sibling slice (single-owner-file violated); got %v", i, addedPath, got)
		}
		if !reflect.DeepEqual(got, controlScopes[i]) {
			t.Errorf("slice-%d child scope_files = %v, want byte-identical to the no-map control %v", i, got, controlScopes[i])
		}
	}
}

// TestResolveApprovalSliceAddScopeFiles_Guards pins the fold's defensive
// branches one by one, against a parent row carrying a recorded per-slice map:
// a run with a nil SliceIndex folds NOTHING (the recovery-child case — folding
// the union would widen its scope past any single slice's grant); a
// non-decomposed run folds nothing; an out-of-range persisted SliceIndex folds
// nothing rather than falling back to another slice; and a slice with no entry
// in the map folds nothing.
func TestResolveApprovalSliceAddScopeFiles_Guards(t *testing.T) {
	parentRunID := uuid.New()
	// BOTH slice 0 and slice 1 carry entries, deliberately: a guard that
	// degraded a nil or out-of-range SliceIndex to slice 0 (or clamped it to a
	// neighbour) would then fold slice 0's paths, so each "folds nothing" case
	// below actually discriminates instead of passing vacuously.
	recorded := map[string][]string{
		"0": {"backend/slice-0.go"},
		"1": {"backend/only-slice-1.go"},
	}

	newServer := func() *Server {
		rr := newPromptRunRepo()
		return New(Config{
			Addr:    "127.0.0.1:0",
			RunRepo: rr,
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				parentRunID: {makeApproveWithSliceAddScopeFilesEntry(parentRunID, recorded)},
			}},
		})
	}

	idx := func(i int) *int { return &i }

	cases := []struct {
		name string
		row  *run.Run
		want []string
	}{
		{
			name: "decomposed child on the targeted slice folds its own entry",
			row:  &run.Run{ID: uuid.New(), DecomposedFrom: &parentRunID, SliceIndex: idx(1)},
			want: []string{"backend/only-slice-1.go"},
		},
		{
			name: "nil SliceIndex folds nothing",
			row:  &run.Run{ID: uuid.New(), DecomposedFrom: &parentRunID, SliceIndex: nil},
			want: nil,
		},
		{
			name: "non-decomposed run folds nothing",
			row:  &run.Run{ID: uuid.New(), DecomposedFrom: nil, SliceIndex: idx(0)},
			want: nil,
		},
		{
			name: "out-of-range SliceIndex folds nothing (no fallback to another slice)",
			row:  &run.Run{ID: uuid.New(), DecomposedFrom: &parentRunID, SliceIndex: idx(7)},
			want: nil,
		},
		{
			name: "slice with no recorded entry folds nothing",
			row:  &run.Run{ID: uuid.New(), DecomposedFrom: &parentRunID, SliceIndex: idx(2)},
			want: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newServer()
			got := s.resolveApprovalSliceAddScopeFiles(context.Background(), c.row)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("resolveApprovalSliceAddScopeFiles = %v, want %v", got, c.want)
			}
		})
	}
}

// TestResolveApprovalAddScopeFiles_NoSliceMap_ByteIdentical asserts the
// per-slice channel is inert for a run that never used it: the flat
// add_scope_files fold returns exactly what it returned before #2515.
func TestResolveApprovalAddScopeFiles_NoSliceMap_ByteIdentical(t *testing.T) {
	runID := uuid.New()
	flat := []string{"backend/flat-a.go", "backend/flat-b.go"}
	rr := newPromptRunRepo()
	s := New(Config{
		Addr:    "127.0.0.1:0",
		RunRepo: rr,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeApproveWithScopeFilesEntry(runID, flat)},
		}},
	})
	got := s.resolveApprovalAddScopeFiles(context.Background(), &run.Run{ID: runID})
	if !reflect.DeepEqual(got, flat) {
		t.Errorf("resolveApprovalAddScopeFiles = %v, want %v (per-slice channel must be inert)", got, flat)
	}
}

// TestLoadApprovalSliceAddScopeFiles_BestEffortDegrades pins
// loadApprovalSliceAddScopeFiles' two best-effort branches — the
// ListForRunByCategory failure (WARN-and-nil) and the per-entry unmarshal skip
// — which are load-bearing by ABSENCE: this loader runs at implement
// prompt-BUILD time, so a regression that turned either degrade into a hard
// failure or a panic would take down the prompt build for every run whose audit
// read hiccuped, not just one carrying a per-slice map. Neither is reachable
// through the HTTP fold tests (both need an injected repo failure or a
// deliberately corrupt payload), so they are driven directly.
func TestLoadApprovalSliceAddScopeFiles_BestEffortDegrades(t *testing.T) {
	runID := uuid.New()
	good := map[string][]string{"1": {"backend/only-slice-1.go"}}

	// corruptEntry is an approval_submitted row whose payload is not decodable
	// JSON — the shape a truncated/garbled write would leave behind.
	corruptEntry := func() *audit.Entry {
		rid := runID
		return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: []byte(`{"decision":"approve","add_scope_files_to_slice":`)}
	}

	newServer := func(repo *feedbackAuditRepo) *Server {
		return New(Config{Addr: "127.0.0.1:0", RunRepo: newPromptRunRepo(), AuditRepo: repo})
	}

	t.Run("list error degrades to nil", func(t *testing.T) {
		s := newServer(&feedbackAuditRepo{
			listErr: errors.New("audit store unavailable"),
			byRunID: map[uuid.UUID][]*audit.Entry{
				// Seeded deliberately: the entry WOULD fold if the read
				// succeeded, so a nil result here is attributable to the error
				// branch rather than to an empty fixture.
				runID: {makeApproveWithSliceAddScopeFilesEntry(runID, good)},
			},
		})
		if got := s.loadApprovalSliceAddScopeFiles(context.Background(), runID); got != nil {
			t.Errorf("loadApprovalSliceAddScopeFiles on a list error = %v, want nil (best-effort WARN-and-nil, never a hard failure)", got)
		}
	})

	t.Run("undecodable entry is skipped, not fatal", func(t *testing.T) {
		// The corrupt entry is NEWEST (last in the ascending slice), so the
		// newest-first scan visits it BEFORE the good one. A skip that broke out
		// of the loop — or a decode that propagated the error — would return nil
		// here, so this discriminates the `continue` from any other handling.
		s := newServer(&feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeApproveWithSliceAddScopeFilesEntry(runID, good), corruptEntry()},
		}})
		got := s.loadApprovalSliceAddScopeFiles(context.Background(), runID)
		if !reflect.DeepEqual(got, good) {
			t.Errorf("loadApprovalSliceAddScopeFiles = %v, want %v (an undecodable newer entry must be skipped, and the older decodable one still folds)", got, good)
		}
	})

	t.Run("only undecodable entries yields nil", func(t *testing.T) {
		s := newServer(&feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {corruptEntry()},
		}})
		if got := s.loadApprovalSliceAddScopeFiles(context.Background(), runID); got != nil {
			t.Errorf("loadApprovalSliceAddScopeFiles = %v, want nil when every entry is undecodable", got)
		}
	})

	t.Run("unwired AuditRepo yields nil", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: newPromptRunRepo()})
		if got := s.loadApprovalSliceAddScopeFiles(context.Background(), runID); got != nil {
			t.Errorf("loadApprovalSliceAddScopeFiles with a nil AuditRepo = %v, want nil", got)
		}
	})
}

// withApprovalStageID stamps the recording stage_id onto an approval_submitted
// fixture — the key writeApprovalAudit records unconditionally on every real
// row, and the one approvalEntryStageIsPlan resolves (#2598). The plain
// makeApproveWith*Entry helpers deliberately omit it so the existing fold
// fixtures keep exercising the filter's fail-open degrade.
func withApprovalStageID(t *testing.T, e *audit.Entry, stageID uuid.UUID) *audit.Entry {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		t.Fatalf("unmarshal approval fixture payload: %v", err)
	}
	payload["stage_id"] = stageID.String()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal approval fixture payload: %v", err)
	}
	e.Payload = raw
	return e
}

// newStageFilterServer wires a Server whose RunRepo resolves the given stages
// and whose AuditRepo serves entries for runID, so the #2598 loader-side filter
// can be driven directly.
func newStageFilterServer(entries []*audit.Entry, runID uuid.UUID, stages ...*run.Stage) *Server {
	rr := newPromptRunRepo()
	for _, st := range stages {
		rr.getStages[st.ID] = st
	}
	return New(Config{
		Addr:      "127.0.0.1:0",
		RunRepo:   rr,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: entries}},
	})
}

// stageFilterFixture builds the shared two-row fixture the three loader tests
// use: an OLDER row recorded on a PLAN stage and a NEWER row recorded on an
// IMPLEMENT stage. Because the loaders scan newest-first, an unfiltered loader
// returns the implement row's paths; a filtered one skips it and continues to
// the plan row.
func stageFilterFixture(runID uuid.UUID) (planStage, implStage *run.Stage) {
	planStage = &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypePlan}
	implStage = &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypeImplement}
	return planStage, implStage
}

// TestLoadApprovalAddScopeFiles_NonPlanStageEntry_NotFolded pins the #2598
// loader-side second wall for the flat add channel: a row a PRE-fix non-plan
// approve already wrote must NOT fold, and the scan must continue to the older
// legitimate plan-stage row rather than stopping at the dropped one.
func TestLoadApprovalAddScopeFiles_NonPlanStageEntry_NotFolded(t *testing.T) {
	runID := uuid.New()
	planStage, implStage := stageFilterFixture(runID)
	planPaths := []string{"backend/planned.go"}

	s := newStageFilterServer([]*audit.Entry{
		withApprovalStageID(t, makeApproveWithScopeFilesEntry(runID, planPaths), planStage.ID),
		withApprovalStageID(t, makeApproveWithScopeFilesEntry(runID, []string{"/etc/passwd"}), implStage.ID),
	}, runID, planStage, implStage)

	got := s.loadApprovalAddScopeFiles(context.Background(), runID)
	if !reflect.DeepEqual(got, planPaths) {
		t.Errorf("loadApprovalAddScopeFiles = %v, want %v — the newer IMPLEMENT-stage row must be skipped and the older plan-stage row must still fold", got, planPaths)
	}
}

// TestLoadApprovalRemoveScopeFiles_NonPlanStageEntry_NotFolded is the removal
// counterpart. This channel is the sharper one: an unfiltered fold of a
// non-plan removal can empty the effective scope and re-enable the runner's
// `git add -A` fallback.
func TestLoadApprovalRemoveScopeFiles_NonPlanStageEntry_NotFolded(t *testing.T) {
	runID := uuid.New()
	planStage, implStage := stageFilterFixture(runID)
	planPaths := []string{"backend/planned.go"}

	s := newStageFilterServer([]*audit.Entry{
		withApprovalStageID(t, makeApproveWithRemoveScopeFilesEntry(runID, planPaths), planStage.ID),
		withApprovalStageID(t, makeApproveWithRemoveScopeFilesEntry(runID, []string{"backend/everything.go"}), implStage.ID),
	}, runID, planStage, implStage)

	got, err := s.loadApprovalRemoveScopeFiles(context.Background(), runID)
	if err != nil {
		t.Fatalf("loadApprovalRemoveScopeFiles: %v", err)
	}
	if !reflect.DeepEqual(got, planPaths) {
		t.Errorf("loadApprovalRemoveScopeFiles = %v, want %v — the newer IMPLEMENT-stage row must be skipped and the older plan-stage row must still fold", got, planPaths)
	}
}

// TestLoadApprovalSliceAddScopeFiles_NonPlanStageEntry_NotFolded is the
// per-slice counterpart, closing the same loader-side gap #2515's
// recording-side fix left open for already-written rows.
func TestLoadApprovalSliceAddScopeFiles_NonPlanStageEntry_NotFolded(t *testing.T) {
	runID := uuid.New()
	planStage, implStage := stageFilterFixture(runID)
	planMap := map[string][]string{"0": {"backend/planned.go"}}

	s := newStageFilterServer([]*audit.Entry{
		withApprovalStageID(t, makeApproveWithSliceAddScopeFilesEntry(runID, planMap), planStage.ID),
		withApprovalStageID(t, makeApproveWithSliceAddScopeFilesEntry(runID, map[string][]string{"0": {"/etc/passwd"}}), implStage.ID),
	}, runID, planStage, implStage)

	got := s.loadApprovalSliceAddScopeFiles(context.Background(), runID)
	if !reflect.DeepEqual(got, planMap) {
		t.Errorf("loadApprovalSliceAddScopeFiles = %v, want %v — the newer IMPLEMENT-stage row must be skipped and the older plan-stage row must still fold", got, planMap)
	}
}

// TestApprovalEntryStageIsPlan_FailOpenBranches asserts the observable behavior
// of EVERY enumerated degrade branch of the #2598 loader-side filter, plus the
// one positive drop. The filter FAILS OPEN by design: it drops a row only on
// positive confirmation of a non-plan recording stage, because fail-closed
// would drop legitimate folds for every hand-built or legacy audit row that
// omits stage_id. Each case is asserted through loadApprovalAddScopeFiles, so
// the assertion lands on the fold decision the prompt builder actually consumes.
func TestApprovalEntryStageIsPlan_FailOpenBranches(t *testing.T) {
	paths := []string{"backend/folded.go"}

	// entryFor builds the single seeded row for a case; a nil stampStageID
	// leaves the payload without a stage_id key.
	newCaseServer := func(t *testing.T, entry *audit.Entry, runID uuid.UUID, rr *promptRunRepo) *Server {
		t.Helper()
		cfg := Config{
			Addr:      "127.0.0.1:0",
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: {entry}}},
		}
		if rr != nil {
			cfg.RunRepo = rr
		}
		return New(cfg)
	}

	t.Run("nil RunRepo folds", func(t *testing.T) {
		runID := uuid.New()
		e := withApprovalStageID(t, makeApproveWithScopeFilesEntry(runID, paths), uuid.New())
		s := newCaseServer(t, e, runID, nil)
		if got := s.loadApprovalAddScopeFiles(context.Background(), runID); !reflect.DeepEqual(got, paths) {
			t.Errorf("got %v, want %v — with no RunRepo the filter cannot confirm a non-plan stage and must fail OPEN", got, paths)
		}
	})

	t.Run("missing stage_id folds", func(t *testing.T) {
		runID := uuid.New()
		// makeApproveWithScopeFilesEntry omits stage_id — the shape every
		// existing hand-built fold fixture carries.
		s := newCaseServer(t, makeApproveWithScopeFilesEntry(runID, paths), runID, newPromptRunRepo())
		if got := s.loadApprovalAddScopeFiles(context.Background(), runID); !reflect.DeepEqual(got, paths) {
			t.Errorf("got %v, want %v — a payload with no stage_id must fail OPEN", got, paths)
		}
	})

	t.Run("unparseable stage_id folds", func(t *testing.T) {
		runID := uuid.New()
		e := makeApproveWithScopeFilesEntry(runID, paths)
		e.Payload = []byte(`{"decision":"approve","stage_id":"not-a-uuid","add_scope_files":["backend/folded.go"]}`)
		s := newCaseServer(t, e, runID, newPromptRunRepo())
		if got := s.loadApprovalAddScopeFiles(context.Background(), runID); !reflect.DeepEqual(got, paths) {
			t.Errorf("got %v, want %v — an unparseable stage_id must fail OPEN", got, paths)
		}
	})

	t.Run("GetStage error folds", func(t *testing.T) {
		runID := uuid.New()
		rr := newPromptRunRepo()
		rr.stageErr = errors.New("run store unavailable")
		e := withApprovalStageID(t, makeApproveWithScopeFilesEntry(runID, paths), uuid.New())
		s := newCaseServer(t, e, runID, rr)
		if got := s.loadApprovalAddScopeFiles(context.Background(), runID); !reflect.DeepEqual(got, paths) {
			t.Errorf("got %v, want %v — a GetStage error must fail OPEN", got, paths)
		}
	})

	t.Run("empty resolved stage type folds", func(t *testing.T) {
		runID := uuid.New()
		rr := newPromptRunRepo()
		typeless := &run.Stage{ID: uuid.New(), RunID: runID} // Type deliberately ""
		rr.getStages[typeless.ID] = typeless
		e := withApprovalStageID(t, makeApproveWithScopeFilesEntry(runID, paths), typeless.ID)
		s := newCaseServer(t, e, runID, rr)
		if got := s.loadApprovalAddScopeFiles(context.Background(), runID); !reflect.DeepEqual(got, paths) {
			t.Errorf("got %v, want %v — an EMPTY resolved stage type is not positive confirmation of a non-plan stage and must fail OPEN", got, paths)
		}
	})

	t.Run("resolved implement stage drops", func(t *testing.T) {
		runID := uuid.New()
		rr := newPromptRunRepo()
		impl := &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypeImplement}
		rr.getStages[impl.ID] = impl
		e := withApprovalStageID(t, makeApproveWithScopeFilesEntry(runID, paths), impl.ID)
		s := newCaseServer(t, e, runID, rr)
		if got := s.loadApprovalAddScopeFiles(context.Background(), runID); got != nil {
			t.Errorf("got %v, want nil — a row positively confirmed as recorded on an IMPLEMENT stage must be dropped", got)
		}
	})
}

// replayApprovalAuditFake is approvalAuditFake plus a working
// ListForRunByCategory that replays what the handler actually APPENDED. It is
// what lets the #2598 cross-boundary test drive a real approve through
// handleSubmitApproval and then read the committed row back through the
// prompt-side loaders, instead of hand-seeding the row the recording side is
// supposed to produce.
type replayApprovalAuditFake struct {
	*approvalAuditFake
}

func newReplayApprovalAuditFake() *replayApprovalAuditFake {
	return &replayApprovalAuditFake{approvalAuditFake: newApprovalAuditFake()}
}

func (a *replayApprovalAuditFake) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*audit.Entry
	for _, p := range a.appended {
		if p.Category != category || p.RunID != runID {
			continue
		}
		rid := p.RunID
		out = append(out, &audit.Entry{
			ID: uuid.New(), Category: p.Category, RunID: &rid,
			StageID: p.StageID, Payload: p.Payload,
		})
	}
	return out, nil
}

// TestNonPlanStageApprove_ScopeFilesNeverReachImplementPrompt is the #2598
// CROSS-BOUNDARY seam: HTTP approve handler -> approval_submitted audit payload
// -> prompt-side fold -> effective implement scope. A real approve of a
// NON-plan (implement) stage carrying both add_scope_files and
// remove_scope_files must leave the rendered implement scope untouched — the
// added path absent, and the planned path NOT subtracted. Per-layer units each
// pass while the seam leaks, which is exactly what this issue was.
func TestNonPlanStageApprove_ScopeFilesNeverReachImplementPrompt(t *testing.T) {
	const plannedFile = "backend/internal/server/prompt.go"
	const smuggledFile = "/etc/passwd"

	rr := newOrchestratorRepo()
	art := newFakeArtifactRepo()
	au := newReplayApprovalAuditFake()
	sf := newSigningFake()
	o := &orchestrator.Orchestrator{Runs: rr}

	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specImplementPathConstraints

	planStage := rr.seedStage(runRow.ID, 0, run.StageStateSucceeded)
	seedBudgetPlanArtifact(t, art, planStage.ID, &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{
			Files: []plan.ScopeFile{{Path: plannedFile, Operation: plan.FileOpModify}},
		},
	})

	implStage := rr.seedStage(runRow.ID, 1, run.StageStateAwaitingApproval)
	implStage.Type = run.StageTypeImplement

	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: newFakeApprovalRepo(),
		RunRepo:      rr,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: art,
		SigningRepo:  sf,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	w := submitApproval(t, s, implStage.ID, fmt.Sprintf(
		`{"decision":"approve","add_scope_files":[%q],"remove_scope_files":[%q]}`,
		smuggledFile, plannedFile))
	if w.Code != http.StatusOK {
		t.Fatalf("approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// The approve advanced the implement stage off the gate; the prompt
	// endpoint serves only runnable stages, so put it back on the dispatch path
	// exactly as an operator redrive would. The row under test is already
	// committed — this touches no control.
	implStage.State = run.StageStateDispatched

	priv, _ := sf.issue(t, runRow.ID)
	pw := promptRequest(t, s, runRow.ID, implStage.ID, priv, "")
	if pw.Code != http.StatusOK {
		t.Fatalf("prompt status = %d, want 200:\n%s", pw.Code, pw.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(pw.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt response: %v", err)
	}

	got := make(map[string]bool, len(resp.ScopeFiles))
	for _, f := range resp.ScopeFiles {
		got[f.Path] = true
	}
	if got[smuggledFile] {
		t.Errorf("implement ScopeFiles = %v; a path added by a NON-plan-stage approve reached the effective implement scope, bypassing every plan-gate refusal", resp.ScopeFiles)
	}
	if !got[plannedFile] {
		t.Errorf("implement ScopeFiles = %v; the planned path was subtracted by a NON-plan-stage approve's remove_scope_files — an emptied scope re-enables the runner's `git add -A` fallback and disables scope enforcement", resp.ScopeFiles)
	}
}

// --- approval_conditions_truncated audit event (#2583) ---

// appendFailAuditRepo persists nothing on AppendChained — it errors — while
// keeping the ListForRunByCategory read of its seeded entries working. Used to
// prove the truncation-audit append is non-fatal (per-failure-mode test 9).
type appendFailAuditRepo struct {
	*storingAuditRepo
	appendErr error
}

func (a *appendFailAuditRepo) AppendChained(_ context.Context, _ audit.ChainAppendParams) (*audit.Entry, error) {
	return nil, a.appendErr
}

// countStoredCategory returns how many entries of the given category the storing
// fake holds for runID.
func countStoredCategory(t *testing.T, ar *storingAuditRepo, runID uuid.UUID, category string) int {
	t.Helper()
	got, err := ar.ListForRunByCategory(context.Background(), runID, category)
	if err != nil {
		t.Fatalf("ListForRunByCategory(%s): %v", category, err)
	}
	return len(got)
}

// TestLoadApprovalConditions_OverCap_AppendsTruncatedAudit pins per-failure-mode
// test 7: a stored over-cap approve_submitted comment is capped at prompt-build
// time AND appends exactly one approval_conditions_truncated audit entry
// carrying original_bytes/cap_bytes/dropped_bytes.
func TestLoadApprovalConditions_OverCap_AppendsTruncatedAudit(t *testing.T) {
	runID := uuid.New()
	dropped := 500
	original := prompt.MaxApprovalConditionBytes + dropped
	ar := newStoringAuditRepo()
	sourceEntry := makeApproveWithCommentEntry(runID, strings.Repeat("a", original))
	ar.byRunID[runID] = []*audit.Entry{sourceEntry}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	got := s.loadApprovalConditions(context.Background(), runID)
	if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
		t.Fatalf("expected a truncated conditions string; got %v", got)
	}

	entries, err := ar.ListForRunByCategory(context.Background(), runID, CategoryApprovalConditionsTruncated)
	if err != nil {
		t.Fatalf("list truncated audit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("approval_conditions_truncated entries = %d, want exactly 1", len(entries))
	}
	var payload struct {
		OriginalBytes int    `json:"original_bytes"`
		CapBytes      int    `json:"cap_bytes"`
		DroppedBytes  int    `json:"dropped_bytes"`
		Source        string `json:"source"`
		SourceEntryID string `json:"source_entry_id"`
	}
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal truncated payload: %v", err)
	}
	if payload.OriginalBytes != original {
		t.Errorf("original_bytes = %d, want %d", payload.OriginalBytes, original)
	}
	if payload.CapBytes != prompt.MaxApprovalConditionBytes {
		t.Errorf("cap_bytes = %d, want %d", payload.CapBytes, prompt.MaxApprovalConditionBytes)
	}
	if payload.DroppedBytes != dropped {
		t.Errorf("dropped_bytes = %d, want %d", payload.DroppedBytes, dropped)
	}
	if payload.Source != "approval_submitted" {
		t.Errorf("source = %q, want approval_submitted", payload.Source)
	}
	// source_entry_id is the 0068 index key: it must be the id of the
	// approval_submitted entry whose comment was truncated (#2622).
	if payload.SourceEntryID != sourceEntry.ID.String() {
		t.Errorf("source_entry_id = %q, want the seeded approve entry's id %q", payload.SourceEntryID, sourceEntry.ID.String())
	}
}

// TestLoadApprovalConditions_UnderCap_NoTruncatedAudit pins per-failure-mode
// test 8: an under-cap stored comment appends NO approval_conditions_truncated
// entry.
func TestLoadApprovalConditions_UnderCap_NoTruncatedAudit(t *testing.T) {
	runID := uuid.New()
	ar := newStoringAuditRepo()
	ar.byRunID[runID] = []*audit.Entry{makeApproveWithCommentEntry(runID, "a short binding condition")}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	got := s.loadApprovalConditions(context.Background(), runID)
	if got == nil || *got != "a short binding condition" {
		t.Fatalf("under-cap conditions = %v, want verbatim", got)
	}
	if n := countStoredCategory(t, ar, runID, CategoryApprovalConditionsTruncated); n != 0 {
		t.Errorf("approval_conditions_truncated entries = %d, want 0 for an under-cap comment", n)
	}
}

// TestLoadApprovalConditions_TruncatedAuditAppendFailure_NonFatal pins
// per-failure-mode test 9: a failing AppendChained on the truncation-audit path
// is non-fatal — the prompt still gets the capped conditions.
func TestLoadApprovalConditions_TruncatedAuditAppendFailure_NonFatal(t *testing.T) {
	runID := uuid.New()
	original := prompt.MaxApprovalConditionBytes + 100
	store := newStoringAuditRepo()
	store.byRunID[runID] = []*audit.Entry{makeApproveWithCommentEntry(runID, strings.Repeat("a", original))}
	ar := &appendFailAuditRepo{storingAuditRepo: store, appendErr: errors.New("audit append boom")}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	got := s.loadApprovalConditions(context.Background(), runID)
	if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
		t.Fatalf("append failure must not block prompt build; got %v", got)
	}
}

// indexedAuditRepo wraps storingAuditRepo and enforces migration 0068's partial
// unique index in memory: an AppendChained for category
// approval_conditions_truncated whose (run_id, payload source_entry_id) pair is
// already stored returns audit.ErrApprovalConditionsTruncatedDuplicate and stores
// NOTHING; everything else delegates to storingAuditRepo. It is the in-process
// stand-in for the real 0068 index so the emitter's duplicate-tolerant branch can
// be driven without Postgres (the emitter→index seam itself is proven end to end
// against real Postgres in TestLoadApprovalConditions_RealPostgres_RepeatedLoads_Deduplicated).
type indexedAuditRepo struct {
	*storingAuditRepo
}

func newIndexedAuditRepo() *indexedAuditRepo {
	return &indexedAuditRepo{storingAuditRepo: newStoringAuditRepo()}
}

func (a *indexedAuditRepo) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryApprovalConditionsTruncated {
		var incoming struct {
			SourceEntryID string `json:"source_entry_id"`
		}
		_ = json.Unmarshal(p.Payload, &incoming)
		for _, e := range a.byRunID[p.RunID] {
			if e.Category != CategoryApprovalConditionsTruncated {
				continue
			}
			var stored struct {
				SourceEntryID string `json:"source_entry_id"`
			}
			_ = json.Unmarshal(e.Payload, &stored)
			if stored.SourceEntryID == incoming.SourceEntryID {
				return nil, audit.ErrApprovalConditionsTruncatedDuplicate
			}
		}
	}
	return a.storingAuditRepo.AppendChained(ctx, p)
}

// TestLoadApprovalConditions_RepeatedLoads_AppendsOneTruncatedAudit is the
// issue's headline done-means (#2622): loadApprovalConditions called THREE times
// against ONE seeded over-cap comment records exactly ONE
// approval_conditions_truncated entry (not three), and every call still returns
// the capped conditions. Driven through indexedAuditRepo, which enforces the 0068
// key in memory; with the plain storing fake this would be three entries.
func TestLoadApprovalConditions_RepeatedLoads_AppendsOneTruncatedAudit(t *testing.T) {
	runID := uuid.New()
	original := prompt.MaxApprovalConditionBytes + 500
	ar := newIndexedAuditRepo()
	ar.byRunID[runID] = []*audit.Entry{makeApproveWithCommentEntry(runID, strings.Repeat("a", original))}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	for i := 0; i < 3; i++ {
		got := s.loadApprovalConditions(context.Background(), runID)
		if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
			t.Fatalf("call %d: expected capped conditions; got %v", i, got)
		}
	}

	if n := countStoredCategory(t, ar.storingAuditRepo, runID, CategoryApprovalConditionsTruncated); n != 1 {
		t.Fatalf("approval_conditions_truncated entries after 3 loads = %d, want exactly 1 (repeated builds must not multiply the entry)", n)
	}
}

// TestLoadApprovalConditions_DuplicateAppend_LogsInfoNotWarn pins the
// duplicate-tolerant branch (#2622): a 0068 collision is the benign
// already-recorded outcome — logged at INFO, NOT the append-failure WARN — and
// the prompt still gets the capped conditions.
func TestLoadApprovalConditions_DuplicateAppend_LogsInfoNotWarn(t *testing.T) {
	runID := uuid.New()
	original := prompt.MaxApprovalConditionBytes + 100
	store := newStoringAuditRepo()
	store.byRunID[runID] = []*audit.Entry{makeApproveWithCommentEntry(runID, strings.Repeat("a", original))}
	ar := &dupAuditRepo{storingAuditRepo: store}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar, Logger: logger})

	got := s.loadApprovalConditions(context.Background(), runID)
	if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
		t.Fatalf("duplicate append must not block prompt build; got %v", got)
	}

	out := buf.String()
	if !strings.Contains(out, "already recorded for this approval comment") {
		t.Errorf("expected the INFO already-recorded message in the log; got:\n%s", out)
	}
	if strings.Contains(out, "append approval_conditions_truncated audit failed") {
		t.Errorf("the WARN append-failure message must be ABSENT on a benign duplicate; got:\n%s", out)
	}
}

// dupAuditRepo returns the 0068 duplicate sentinel from every truncation append,
// simulating the race-loser / already-recorded outcome. The ListForRunByCategory
// read of its seeded entries keeps working (inherited from storingAuditRepo).
type dupAuditRepo struct {
	*storingAuditRepo
}

func (a *dupAuditRepo) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryApprovalConditionsTruncated {
		return nil, audit.ErrApprovalConditionsTruncatedDuplicate
	}
	return a.storingAuditRepo.AppendChained(context.Background(), p)
}

// TestLoadApprovalConditions_DistinctOverCapComments_AppendOneEach is the
// run_id-only-key counterfactual (#2622): two approval_submitted entries with
// DIFFERENT ids and different over-cap comments, loaded across a re-plan cycle,
// must each record their OWN truncation entry with a distinct source_entry_id. It
// goes RED if the key is narrowed to run_id alone (the second would be suppressed).
func TestLoadApprovalConditions_DistinctOverCapComments_AppendOneEach(t *testing.T) {
	runID := uuid.New()
	ar := newIndexedAuditRepo()

	first := makeApproveWithCommentEntry(runID, strings.Repeat("a", prompt.MaxApprovalConditionBytes+100))
	ar.byRunID[runID] = []*audit.Entry{first}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	if got := s.loadApprovalConditions(context.Background(), runID); got == nil {
		t.Fatal("first load returned nil conditions")
	}

	// A re-plan cycle appends a SECOND, genuinely different over-cap approve
	// comment (newer, so it wins loadApprovalConditions' newest-first scan).
	second := makeApproveWithCommentEntry(runID, strings.Repeat("b", prompt.MaxApprovalConditionBytes+200))
	ar.byRunID[runID] = append(ar.byRunID[runID], second)

	if got := s.loadApprovalConditions(context.Background(), runID); got == nil {
		t.Fatal("second load returned nil conditions")
	}

	entries, err := ar.ListForRunByCategory(context.Background(), runID, CategoryApprovalConditionsTruncated)
	if err != nil {
		t.Fatalf("list truncated: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("approval_conditions_truncated entries for two distinct over-cap comments = %d, want 2 (run_id-only key would suppress the second)", len(entries))
	}
	seen := map[string]bool{}
	for _, e := range entries {
		var p struct {
			SourceEntryID string `json:"source_entry_id"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		seen[p.SourceEntryID] = true
	}
	if !seen[first.ID.String()] || !seen[second.ID.String()] {
		t.Errorf("source_entry_id set = %v, want both %q and %q", seen, first.ID.String(), second.ID.String())
	}
}

// --- clarification_answers_truncated audit event (#3063) ---

// makeClarificationAnsweredEntry builds a clarification_answered audit entry
// carrying the rendered answers blob under the `conditions` payload key — the
// shape handleAnswerClarification persists and loadClarificationAnswers reads.
func makeClarificationAnsweredEntry(runID uuid.UUID, conditions string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{"conditions": conditions})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "clarification_answered", RunID: &rid, Payload: payload}
}

// clarificationIndexedAuditRepo enforces migration 0086's partial unique index
// in memory: an AppendChained for category clarification_answers_truncated
// whose (run_id, payload source_entry_id) pair is already stored returns
// audit.ErrClarificationAnswersTruncatedDuplicate and stores nothing. Mirrors
// indexedAuditRepo (the 0068 analogue).
type clarificationIndexedAuditRepo struct {
	*storingAuditRepo
}

func newClarificationIndexedAuditRepo() *clarificationIndexedAuditRepo {
	return &clarificationIndexedAuditRepo{storingAuditRepo: newStoringAuditRepo()}
}

func (a *clarificationIndexedAuditRepo) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryClarificationAnswersTruncated {
		var incoming struct {
			SourceEntryID string `json:"source_entry_id"`
		}
		_ = json.Unmarshal(p.Payload, &incoming)
		for _, e := range a.byRunID[p.RunID] {
			if e.Category != CategoryClarificationAnswersTruncated {
				continue
			}
			var stored struct {
				SourceEntryID string `json:"source_entry_id"`
			}
			_ = json.Unmarshal(e.Payload, &stored)
			if stored.SourceEntryID == incoming.SourceEntryID {
				return nil, audit.ErrClarificationAnswersTruncatedDuplicate
			}
		}
	}
	return a.storingAuditRepo.AppendChained(ctx, p)
}

// clarificationDupAuditRepo returns the 0086 duplicate sentinel from every
// truncation append, simulating the already-recorded outcome.
type clarificationDupAuditRepo struct {
	*storingAuditRepo
}

func (a *clarificationDupAuditRepo) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == CategoryClarificationAnswersTruncated {
		return nil, audit.ErrClarificationAnswersTruncatedDuplicate
	}
	return a.storingAuditRepo.AppendChained(context.Background(), p)
}

// TestLoadClarificationAnswers_OverCapAppendsTruncatedAudit is CONTROL 3's
// headline: a stored over-cap answers blob is capped at plan-prompt-build time
// AND appends exactly one clarification_answers_truncated entry carrying
// original_bytes / cap_bytes / dropped_bytes / source / source_entry_id.
// Deleting the emitter call in loadClarificationAnswers reddens this.
func TestLoadClarificationAnswers_OverCapAppendsTruncatedAudit(t *testing.T) {
	runID := uuid.New()
	dropped := 500
	original := prompt.MaxClarificationAnswerBytes + dropped
	ar := newStoringAuditRepo()
	sourceEntry := makeClarificationAnsweredEntry(runID, strings.Repeat("a", original))
	ar.byRunID[runID] = []*audit.Entry{sourceEntry}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	got := s.loadClarificationAnswers(context.Background(), runID)
	if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
		t.Fatalf("expected a truncated answers blob; got %v", got)
	}

	entries, err := ar.ListForRunByCategory(context.Background(), runID, CategoryClarificationAnswersTruncated)
	if err != nil {
		t.Fatalf("list truncated audit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("clarification_answers_truncated entries = %d, want exactly 1", len(entries))
	}
	var payload struct {
		OriginalBytes int    `json:"original_bytes"`
		CapBytes      int    `json:"cap_bytes"`
		DroppedBytes  int    `json:"dropped_bytes"`
		Source        string `json:"source"`
		SourceEntryID string `json:"source_entry_id"`
	}
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal truncated payload: %v", err)
	}
	if payload.OriginalBytes != original {
		t.Errorf("original_bytes = %d, want %d", payload.OriginalBytes, original)
	}
	if payload.CapBytes != prompt.MaxClarificationAnswerBytes {
		t.Errorf("cap_bytes = %d, want %d", payload.CapBytes, prompt.MaxClarificationAnswerBytes)
	}
	if payload.DroppedBytes != dropped {
		t.Errorf("dropped_bytes = %d, want %d", payload.DroppedBytes, dropped)
	}
	if payload.Source != "clarification_answered" {
		t.Errorf("source = %q, want clarification_answered", payload.Source)
	}
	// source_entry_id is the 0086 index key: the id of the
	// clarification_answered entry whose blob was truncated.
	if payload.SourceEntryID != sourceEntry.ID.String() {
		t.Errorf("source_entry_id = %q, want the seeded answer entry's id %q", payload.SourceEntryID, sourceEntry.ID.String())
	}
}

// TestLoadClarificationAnswers_UnderCapAppendsNothing is CONTROL 3's control:
// an under-cap blob — including one at the #3063 live payload size, which the
// OLD 4000-byte loader cap would have cut — appends NO entry and renders whole.
func TestLoadClarificationAnswers_UnderCapAppendsNothing(t *testing.T) {
	runID := uuid.New()
	blob := "Qa (first?): " + strings.Repeat("a", 8200) + " TAIL_MARKER"
	ar := newStoringAuditRepo()
	ar.byRunID[runID] = []*audit.Entry{makeClarificationAnsweredEntry(runID, blob)}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	got := s.loadClarificationAnswers(context.Background(), runID)
	if got == nil || *got != blob {
		t.Fatalf("under-cap answers must load verbatim; got %v", got)
	}
	if n := countStoredCategory(t, ar, runID, CategoryClarificationAnswersTruncated); n != 0 {
		t.Errorf("clarification_answers_truncated entries = %d, want 0 for an under-cap blob", n)
	}
}

// TestLoadClarificationAnswers_RepeatedBuildsAppendOnce: three loads of the
// SAME over-cap blob against a fake enforcing the 0086 key leave exactly one
// entry, and every load still returns the capped blob. Deleting the
// IsClarificationAnswersTruncatedDuplicate narrowing in the emitter turns the
// benign collision into a WARN — and narrowing the index key to run_id alone
// would redden the distinct-sources test below.
func TestLoadClarificationAnswers_RepeatedBuildsAppendOnce(t *testing.T) {
	runID := uuid.New()
	ar := newClarificationIndexedAuditRepo()
	ar.byRunID[runID] = []*audit.Entry{
		makeClarificationAnsweredEntry(runID, strings.Repeat("a", prompt.MaxClarificationAnswerBytes+500)),
	}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	for i := 0; i < 3; i++ {
		got := s.loadClarificationAnswers(context.Background(), runID)
		if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
			t.Fatalf("call %d: expected the capped blob; got %v", i, got)
		}
	}
	if n := countStoredCategory(t, ar.storingAuditRepo, runID, CategoryClarificationAnswersTruncated); n != 1 {
		t.Fatalf("clarification_answers_truncated entries after 3 loads = %d, want exactly 1 (repeated builds must not multiply the entry)", n)
	}
}

// TestLoadClarificationAnswers_DuplicateAppendLogsInfoNotWarn pins the
// duplicate-tolerant branch: an 0086 collision is the benign already-recorded
// outcome — logged at INFO, NOT the append-failure WARN — and the prompt still
// gets the capped blob.
func TestLoadClarificationAnswers_DuplicateAppendLogsInfoNotWarn(t *testing.T) {
	runID := uuid.New()
	store := newStoringAuditRepo()
	store.byRunID[runID] = []*audit.Entry{
		makeClarificationAnsweredEntry(runID, strings.Repeat("a", prompt.MaxClarificationAnswerBytes+100)),
	}
	ar := &clarificationDupAuditRepo{storingAuditRepo: store}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar, Logger: logger})

	got := s.loadClarificationAnswers(context.Background(), runID)
	if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
		t.Fatalf("a duplicate append must not block prompt build; got %v", got)
	}
	out := buf.String()
	if !strings.Contains(out, "already recorded for this answer set") {
		t.Errorf("expected the INFO already-recorded message in the log; got:\n%s", out)
	}
	if strings.Contains(out, "append clarification_answers_truncated audit failed") {
		t.Errorf("the WARN append-failure message must be ABSENT on a benign duplicate; got:\n%s", out)
	}
}

// TestLoadClarificationAnswers_DistinctSourceEntriesEachAudited is the
// run_id-only-key counterfactual: two clarification_answered entries with
// DIFFERENT ids and different over-cap blobs — a re-park and re-answer cycle —
// must each record their OWN truncation under a distinct source_entry_id. A
// run_id-only key would suppress the second.
func TestLoadClarificationAnswers_DistinctSourceEntriesEachAudited(t *testing.T) {
	runID := uuid.New()
	ar := newClarificationIndexedAuditRepo()
	first := makeClarificationAnsweredEntry(runID, strings.Repeat("a", prompt.MaxClarificationAnswerBytes+100))
	ar.byRunID[runID] = []*audit.Entry{first}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar})

	if got := s.loadClarificationAnswers(context.Background(), runID); got == nil {
		t.Fatal("first load returned nil answers")
	}
	// The planner parks again with new questions and the operator answers
	// again; the newer entry wins the newest-first scan.
	second := makeClarificationAnsweredEntry(runID, strings.Repeat("b", prompt.MaxClarificationAnswerBytes+200))
	ar.byRunID[runID] = append(ar.byRunID[runID], second)
	if got := s.loadClarificationAnswers(context.Background(), runID); got == nil {
		t.Fatal("second load returned nil answers")
	}

	entries, err := ar.ListForRunByCategory(context.Background(), runID, CategoryClarificationAnswersTruncated)
	if err != nil {
		t.Fatalf("list truncated: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("clarification_answers_truncated entries for two distinct over-cap blobs = %d, want 2 (a run_id-only key would suppress the second)", len(entries))
	}
	seen := map[string]bool{}
	for _, e := range entries {
		var pl struct {
			SourceEntryID string `json:"source_entry_id"`
		}
		if err := json.Unmarshal(e.Payload, &pl); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		seen[pl.SourceEntryID] = true
	}
	if !seen[first.ID.String()] || !seen[second.ID.String()] {
		t.Errorf("source_entry_id set = %v, want both %q and %q", seen, first.ID.String(), second.ID.String())
	}
}

// TestLoadClarificationAnswers_AppendFailureDoesNotBlockPrompt: a failing
// AuditRepo on the truncation-audit path is non-fatal — WARN-logged, and the
// capped blob still reaches the prompt.
func TestLoadClarificationAnswers_AppendFailureDoesNotBlockPrompt(t *testing.T) {
	runID := uuid.New()
	store := newStoringAuditRepo()
	store.byRunID[runID] = []*audit.Entry{
		makeClarificationAnsweredEntry(runID, strings.Repeat("a", prompt.MaxClarificationAnswerBytes+100)),
	}
	ar := &appendFailAuditRepo{storingAuditRepo: store, appendErr: errors.New("audit append boom")}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: ar, Logger: logger})

	got := s.loadClarificationAnswers(context.Background(), runID)
	if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
		t.Fatalf("an append failure must not block prompt build; got %v", got)
	}
	if !strings.Contains(buf.String(), "append clarification_answers_truncated audit failed") {
		t.Errorf("expected the WARN append-failure message; got:\n%s", buf.String())
	}
}

// TestLoadApprovalConditions_RealPostgres_RepeatedLoads_Deduplicated is the
// CONDITION 1 emitter→index seam proof (#2622). Unlike the in-memory-fake tests
// above (whose payload key and dedup rule are asserted separately), this drives a
// loadApprovalConditions-produced payload through the REAL Postgres audit
// repository and the REAL 0068 partial unique index: three repeated prompt builds
// against one over-cap comment must leave exactly ONE persisted
// approval_conditions_truncated row. It exists to catch the NULL-distinct
// degradation the store tests cannot: if a refactor desynchronizes the emitter's
// payload key from the index's key expression, payload->>'source_entry_id'
// evaluates to NULL, NULL-distinct semantics make the unique index match nothing,
// dedup silently becomes a no-op — and every hand-built-payload store test still
// passes. Do NOT delete this as redundant with the store-layer tests; it is what
// makes the seam proof DIRECT rather than transitive.
func TestLoadApprovalConditions_RealPostgres_RepeatedLoads_Deduplicated(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	auditRepo := audit.NewPostgresRepository(pool)
	runRepo := run.NewPostgresRepository(pool)

	r, err := runRepo.CreateRun(ctx, run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}

	// Seed a legacy over-cap approve-with-conditions comment through the real
	// AppendChained path, exactly as the approval gate once did.
	overCap := strings.Repeat("a", prompt.MaxApprovalConditionBytes+500)
	approvePayload, _ := json.Marshal(map[string]any{"decision": "approve", "comment": overCap})
	if _, err := auditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     r.ID,
		Timestamp: time.Now().UTC(),
		Category:  "approval_submitted",
		Payload:   approvePayload,
	}); err != nil {
		t.Fatalf("seed approval_submitted: %v", err)
	}

	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: auditRepo})

	// Three repeated prompt builds (retries / prompt-render fetches).
	for i := 0; i < 3; i++ {
		got := s.loadApprovalConditions(ctx, r.ID)
		if got == nil || !strings.HasSuffix(*got, "...[truncated]") {
			t.Fatalf("call %d: expected capped conditions; got %v", i, got)
		}
	}

	rows, err := auditRepo.ListForRunByCategory(ctx, r.ID, CategoryApprovalConditionsTruncated)
	if err != nil {
		t.Fatalf("list truncated rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("persisted approval_conditions_truncated rows after 3 real-Postgres loads = %d, want exactly 1 — the emitter payload key and the 0068 index key must agree (a NULL-distinct degradation would leave 3)", len(rows))
	}
}

// seedAcceptanceRetirement records an approve-decision approval_submitted row on
// the acceptance-prompt fixture's PLAN stage retiring ac-list, BY CONSTRUCTION
// (never through the approve gate), so the prompt-side assertion is independent
// of the gate.
func seedAcceptanceRetirement(t *testing.T, s *Server, runID uuid.UUID, conditions string) {
	t.Helper()
	rr := s.cfg.RunRepo.(*promptRunRepo)
	var planStageID uuid.UUID
	for _, st := range rr.stagesByRunID[runID] {
		if st.Type == run.StageTypePlan {
			planStageID = st.ID
		}
	}
	if planStageID == uuid.Nil {
		t.Fatal("fixture has no plan stage")
	}
	payload := map[string]any{
		"stage_id": planStageID.String(),
		"decision": "approve",
		"amend_acceptance_criteria": []acceptanceCriteriaAmendment{{
			ID: "ac-list", Action: "retire", Reason: "the listing endpoint was dropped at the approval gate",
		}},
		"remove_scope_files": []string{"backend/internal/server/widgets_list.go"},
	}
	if conditions != "" {
		payload["comment"] = conditions
	}
	raw, _ := json.Marshal(payload)
	rid := runID
	sid := planStageID
	au := s.cfg.AuditRepo.(*auditFake)
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, StageID: &sid, Sequence: 4,
		Category: "approval_submitted", Payload: raw,
	})
}

// TestGetStagePrompt_Acceptance_ContestedContextAndRetiredCriterion pins the
// #2581 wiring on the SIGNED dispatch prompt path: the binding approval
// conditions render with the skip-not-fail instruction, the paths dropped at the
// gate render as contested, the retired criterion is ABSENT from the live
// checklist and PRESENT in the retired block — and acceptance_criteria_ids still
// serves the retired id (the superset invariant, so the runner's join-key
// validation can never fail the stage closed).
func TestGetStagePrompt_Acceptance_ContestedContextAndRetiredCriterion(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	seedAcceptanceRetirement(t, s, runID, "1. Drop the listing endpoint; the widget list is out of scope.")

	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, want := range []string{
		"Binding approval conditions",
		"Drop the listing endpoint",
		"Paths DROPPED from scope at the approval gate",
		"backend/internal/server/widgets_list.go",
		"never `result`=`failed`",
		"Retired at approval",
		"[ac-list] retired: the listing endpoint was dropped at the approval gate",
		"POST /widgets returns 201",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("acceptance prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
	if strings.Contains(resp.Prompt, "GET /widgets lists widgets") {
		t.Errorf("retired criterion still renders in the live checklist\n---\n%s", resp.Prompt)
	}
	if want := []string{"ac-create", "ac-list"}; !reflect.DeepEqual(resp.AcceptanceCriteriaIDs, want) {
		t.Errorf("AcceptanceCriteriaIDs = %v, want %v (a SUPERSET including the retired id)",
			resp.AcceptanceCriteriaIDs, want)
	}
}

// TestRenderStagePrompt_Acceptance_ContestedContextAndRetiredCriterion pins the
// SAME wiring on the unsigned render/preview path: both acceptance prompt
// surfaces must change together or the preview diverges from what the runner
// receives.
func TestRenderStagePrompt_Acceptance_ContestedContextAndRetiredCriterion(t *testing.T) {
	s, runID, acceptanceStageID, _, _ := newAcceptancePromptServer(t)
	seedAcceptanceRetirement(t, s, runID, "1. Drop the listing endpoint; the widget list is out of scope.")

	w := promptRenderRequest(t, s, acceptanceStageID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, want := range []string{
		"Binding approval conditions",
		"Paths DROPPED from scope at the approval gate",
		"Retired at approval",
		"[ac-list] retired: the listing endpoint was dropped at the approval gate",
	} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("rendered acceptance prompt missing %q\n---\n%s", want, resp.Prompt)
		}
	}
	if strings.Contains(resp.Prompt, "GET /widgets lists widgets") {
		t.Errorf("retired criterion still renders in the rendered live checklist\n---\n%s", resp.Prompt)
	}
}

// TestAcceptancePrompt_ApprovalReadFailsOpen is #6192 D92 item 2 (concern
// a28298a3): the acceptance prompt's dropped paths are advisory verdict
// context, not served scope, so they keep the fail-open removal read
// (loadApprovalRemoveScopeFilesFailOpen). With every approval_submitted read
// failing, both acceptance surfaces still answer 200, with no dropped-path
// block (no removal applied). Counterfactual: route the dropped paths through
// the strict read, refusing on its error, and both surfaces answer 503.
func TestAcceptancePrompt_ApprovalReadFailsOpen(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	seedAcceptanceRetirement(t, s, runID, "")
	au := s.cfg.AuditRepo.(*auditFake)

	serve := func() map[string]*httptest.ResponseRecorder {
		return map[string]*httptest.ResponseRecorder{
			"dispatch": promptRequest(t, s, runID, acceptanceStageID, priv, ""),
			"render":   promptRenderRequest(t, s, acceptanceStageID),
		}
	}
	for surface, w := range serve() {
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "backend/internal/server/widgets_list.go") {
			t.Fatalf("fixture: healthy %s acceptance prompt status %d, want 200 naming the dropped path:\n%s", surface, w.Code, w.Body.String())
		}
	}

	au.listByCategoryErrCategory = "approval_submitted"
	for surface, w := range serve() {
		if w.Code != http.StatusOK {
			t.Errorf("%s acceptance prompt on a failed approval read: status %d, want 200 (fail-open):\n%s", surface, w.Code, w.Body.String())
			continue
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s decode: %v", surface, err)
		}
		if strings.Contains(resp.Prompt, "Paths DROPPED from scope") || strings.Contains(resp.Prompt, "widgets_list.go") {
			t.Errorf("%s acceptance prompt on a failed approval read renders a removal, want none:\n%s", surface, resp.Prompt)
		}
	}
}

// seedAcceptanceRestatement records an approve-decision approval_submitted row
// on the acceptance-prompt fixture's PLAN stage RESTATING ac-list and retiring
// nothing, BY CONSTRUCTION (never through the approve gate). It is the
// restate-only history the prompt paths must render: a restatement leaves the
// criterion LIVE, so the only observable is which statement the checklist
// carries.
func seedAcceptanceRestatement(t *testing.T, s *Server, runID uuid.UUID, statement string) {
	t.Helper()
	rr := s.cfg.RunRepo.(*promptRunRepo)
	var planStageID uuid.UUID
	for _, st := range rr.stagesByRunID[runID] {
		if st.Type == run.StageTypePlan {
			planStageID = st.ID
		}
	}
	if planStageID == uuid.Nil {
		t.Fatal("fixture has no plan stage")
	}
	raw, _ := json.Marshal(map[string]any{
		"stage_id": planStageID.String(),
		"decision": "approve",
		"amend_acceptance_criteria": []acceptanceCriteriaAmendment{{
			ID: "ac-list", Action: "restate", Reason: "the listing shape was narrowed at the gate",
			Statement: statement,
		}},
	})
	rid := runID
	sid := planStageID
	au := s.cfg.AuditRepo.(*auditFake)
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, StageID: &sid, Sequence: 4,
		Category: "approval_submitted", Payload: raw,
	})
}

// restatedACListStatement is the replacement statement both restate-only server
// tests assert on. It is deliberately absent from the plan fixture, so a prompt
// that fell back to the plan's criteria cannot contain it.
const restatedACListStatement = "GET /widgets returns only the CURRENT page of created widgets"

// TestGetStagePrompt_Acceptance_RestateOnly_RendersReplacement is the round-four
// regression on the SIGNED dispatch prompt path: a recorded restatement with NO
// retirement must reach the acceptance checklist. The resolver used to key
// "was anything amended?" off the retired set alone, so a restate-only history
// returned (nil, nil) and the prompt fell back to the plan's ORIGINAL statement —
// the validator then judged the change against the very text the operator
// replaced at the gate. The retired block must still not render: nothing was
// retired.
func TestGetStagePrompt_Acceptance_RestateOnly_RendersReplacement(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	seedAcceptanceRestatement(t, s, runID, restatedACListStatement)

	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Prompt, restatedACListStatement) {
		t.Errorf("acceptance prompt missing the restated statement %q\n---\n%s", restatedACListStatement, resp.Prompt)
	}
	if strings.Contains(resp.Prompt, "GET /widgets lists widgets") {
		t.Errorf("acceptance prompt still renders the SUPERSEDED statement\n---\n%s", resp.Prompt)
	}
	if strings.Contains(resp.Prompt, "Retired at approval") {
		t.Errorf("retired block rendered on a restate-only history\n---\n%s", resp.Prompt)
	}
	// The criterion stays LIVE: it is still on the checklist, and the served ids
	// are still the full plan set.
	if !strings.Contains(resp.Prompt, "ac-list") {
		t.Errorf("restated criterion dropped from the live checklist\n---\n%s", resp.Prompt)
	}
	if want := []string{"ac-create", "ac-list"}; !reflect.DeepEqual(resp.AcceptanceCriteriaIDs, want) {
		t.Errorf("AcceptanceCriteriaIDs = %v, want %v", resp.AcceptanceCriteriaIDs, want)
	}
}

// TestRenderStagePrompt_Acceptance_RestateOnly_RendersReplacement pins the SAME
// composition on the unsigned render/preview path — both acceptance prompt
// surfaces must change together or the preview diverges from what the runner
// receives.
func TestRenderStagePrompt_Acceptance_RestateOnly_RendersReplacement(t *testing.T) {
	s, runID, acceptanceStageID, _, _ := newAcceptancePromptServer(t)
	seedAcceptanceRestatement(t, s, runID, restatedACListStatement)

	w := promptRenderRequest(t, s, acceptanceStageID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Prompt, restatedACListStatement) {
		t.Errorf("rendered acceptance prompt missing the restated statement %q\n---\n%s", restatedACListStatement, resp.Prompt)
	}
	if strings.Contains(resp.Prompt, "GET /widgets lists widgets") {
		t.Errorf("rendered acceptance prompt still renders the SUPERSEDED statement\n---\n%s", resp.Prompt)
	}
	if strings.Contains(resp.Prompt, "Retired at approval") {
		t.Errorf("retired block rendered on a restate-only history\n---\n%s", resp.Prompt)
	}
}

// TestGetStagePrompt_Acceptance_NoAmendments_NoNewBlocks is the inert-when-unused
// control on the server path: with no approval row at all, neither #2581 block
// renders and the full plan criteria set is served.
// seedAcceptanceAddition records an approve-decision approval_submitted row on
// the acceptance-prompt fixture's PLAN stage ADDING ac-delete (#3181), BY
// CONSTRUCTION (never through the approve gate).
func seedAcceptanceAddition(t *testing.T, s *Server, runID uuid.UUID) {
	t.Helper()
	rr := s.cfg.RunRepo.(*promptRunRepo)
	var planStageID uuid.UUID
	for _, st := range rr.stagesByRunID[runID] {
		if st.Type == run.StageTypePlan {
			planStageID = st.ID
		}
	}
	if planStageID == uuid.Nil {
		t.Fatal("fixture has no plan stage")
	}
	raw, _ := json.Marshal(map[string]any{
		"stage_id": planStageID.String(),
		"decision": "approve",
		"amend_acceptance_criteria": []acceptanceCriteriaAmendment{{
			ID: "ac-delete", Action: acceptanceAmendActionAdd,
			Reason: "the plan never drives the delete route", Statement: "DELETE /widgets/1 returns 204",
		}},
	})
	rid, sid := runID, planStageID
	au := s.cfg.AuditRepo.(*auditFake)
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, StageID: &sid, Sequence: 4,
		Category: "approval_submitted", Payload: raw,
	})
}

// TestStagePrompt_Acceptance_OperatorAddedCriterion pins the #3181 wiring on
// BOTH acceptance prompt paths (signed dispatch and unsigned render): the added
// criterion renders in the live checklist AND in the operator-authored block,
// is served in acceptance_criteria as drivable, and joins
// acceptance_criteria_ids (the superset the runner's join-key check reads — an
// added id missing from it would fail a verdict row closed).
func TestStagePrompt_Acceptance_OperatorAddedCriterion(t *testing.T) {
	for _, path := range []string{"dispatch", "render"} {
		t.Run(path, func(t *testing.T) {
			s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
			seedAcceptanceAddition(t, s, runID)
			var w *httptest.ResponseRecorder
			if path == "dispatch" {
				w = promptRequest(t, s, runID, acceptanceStageID, priv, "")
			} else {
				w = promptRenderRequest(t, s, acceptanceStageID)
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			for _, want := range []string{
				"DELETE /widgets/1 returns 204",
				"Operator-authored at approval",
				"[ac-delete] added by the operator: the plan never drives the delete route",
				"They did NOT pass plan review",
				"POST /widgets returns 201",
			} {
				if !strings.Contains(resp.Prompt, want) {
					t.Errorf("acceptance prompt missing %q\n---\n%s", want, resp.Prompt)
				}
			}
			if strings.Contains(resp.Prompt, "Retired at approval") {
				t.Errorf("an add-only history must not render the retired block")
			}
			if want := []string{"ac-create", "ac-list", "ac-delete"}; !reflect.DeepEqual(resp.AcceptanceCriteriaIDs, want) {
				t.Errorf("AcceptanceCriteriaIDs = %v, want %v (superset incl. the added id)", resp.AcceptanceCriteriaIDs, want)
			}
			var found bool
			for _, c := range resp.AcceptanceCriteria {
				if c.ID == "ac-delete" {
					found = true
					if !c.Drivable || c.Statement != "DELETE /widgets/1 returns 204" {
						t.Errorf("served added criterion = %+v, want drivable with its statement", c)
					}
				}
			}
			if !found {
				t.Errorf("acceptance_criteria = %+v, want ac-delete served", resp.AcceptanceCriteria)
			}
		})
	}
}

func TestGetStagePrompt_Acceptance_NoAmendments_NoNewBlocks(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, unwanted := range []string{"Binding approval conditions", "Retired at approval", "Paths DROPPED from scope", "Operator-authored at approval"} {
		if strings.Contains(resp.Prompt, unwanted) {
			t.Errorf("acceptance prompt renders %q with the feature unused\n---\n%s", unwanted, resp.Prompt)
		}
	}
	for _, want := range []string{"ac-create", "ac-list"} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("acceptance prompt missing plan criterion %q", want)
		}
	}
}

// ---------------------------------------------------------------------------
// Held-commit PR TEXT on the resume responses (#2570).
//
// CROSS-BOUNDARY, backend serve half. These drive the REAL /prompt and
// /prompt-render handlers over real park / audit state and assert the recovered
// (or synthesized) pull-request text comes back on the wire keys the runner
// decodes — so a resume opens a real PR instead of the
// `chore: fishhawk implement stage <id>` placeholder that leaves #2570 open.
// ---------------------------------------------------------------------------

// prTextFixture is exemptPromptFixture with a triggering-issue context, which
// the issue-context FALLBACK arm needs. Kept separate so the golden-projection
// fixture above keeps its no-issue-context run row unchanged.
func prTextFixture(t *testing.T, park *run.ScopeCompletenessPark, issue *run.IssueContext,
	entries []*audit.Entry) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey) {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	runID, stageID := uuid.New(), uuid.New()
	au := &exemptAuditFake{}
	for _, e := range entries {
		id := stageID
		e.StageID = &id
		au.entries = append(au.entries, e)
	}
	priv, _ := sf.issue(t, runID)
	triggerRef := "issue:2570"
	rr.runRow = &run.Run{
		ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change",
		TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef,
		IssueContext: issue,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement, ScopeCompletenessPark: park}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, AuditRepo: au})
	s.promptIssueGetterOverride = &stubIssueGetter{issue: &githubclient.Issue{Number: 2570, Title: "t", Body: "b", State: "open"}}
	return s, runID, stageID, priv
}

// prTextKeys drives BOTH surfaces over the same state and returns the two
// held-commit PR-text values from each, asserting they agree — the runner-facing
// /prompt and the SPA-readable /prompt-render must never disagree about what the
// resumed PR will say.
func prTextKeys(t *testing.T, park *run.ScopeCompletenessPark, issue *run.IssueContext,
	entries []*audit.Entry) (title, body string) {
	t.Helper()
	s, runID, stageID, priv := prTextFixture(t, park, issue, entries)
	read := func(keys map[string]json.RawMessage, surface string) (string, string) {
		var gotTitle, gotBody string
		if raw, ok := keys["held_commit_pr_title"]; ok {
			if err := json.Unmarshal(raw, &gotTitle); err != nil {
				t.Fatalf("%s: decode held_commit_pr_title: %v", surface, err)
			}
		}
		if raw, ok := keys["held_commit_pr_body"]; ok {
			if err := json.Unmarshal(raw, &gotBody); err != nil {
				t.Fatalf("%s: decode held_commit_pr_body: %v", surface, err)
			}
		}
		return gotTitle, gotBody
	}
	title, body = read(exemptBodyKeys(t, promptRequest(t, s, runID, stageID, priv, ""), "/prompt"), "/prompt")
	rTitle, rBody := read(exemptBodyKeys(t, promptRenderRequest(t, s, stageID), "/prompt-render"), "/prompt-render")
	if rTitle != title || rBody != body {
		t.Errorf("/prompt-render disagrees with /prompt about the resumed PR text:\n"+
			" /prompt:        (%q, %q)\n /prompt-render: (%q, %q)", title, body, rTitle, rBody)
	}
	return title, body
}

func exemptDecided(stageID uuid.UUID) []*audit.Entry {
	return []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
	}
}

// TestPromptHeldCommitPRText_ExemptServesRecoveredText: the park row's captured
// agent text reaches both prompt surfaces.
func TestPromptHeldCommitPRText_ExemptServesRecoveredText(t *testing.T) {
	park := exemptPark()
	park.PRTitle = "feat(server): carry agent PR text across a resume"
	park.PRBody = "## Summary\n\n- capture at park time"

	title, body := prTextKeys(t, park, &run.IssueContext{Title: "[E67.5] placeholder PR", Number: 2570},
		exemptDecided(uuid.New()))
	if title != "feat(server): carry agent PR text across a resume" {
		t.Errorf("held_commit_pr_title = %q, want the recovered title", title)
	}
	if !strings.HasPrefix(body, "## Summary\n\n- capture at park time") {
		t.Errorf("held_commit_pr_body = %q, want the recovered body", body)
	}
	if !strings.HasSuffix(body, "\n\nCloses #2570") {
		t.Errorf("held_commit_pr_body must close the trigger issue, got %q", body)
	}
}

// TestPromptHeldCommitPRText_ExemptLegacyRowAuditFallback pins the legacy-row
// ladder branch (binding condition 6): a park row written BEFORE the struct
// carried the PR text still recovers it from the newest scope_completeness_parked
// audit payload — the same fallback shape #2563 uses for base_sha. Without this,
// every park written between the runner and backend deploys would resume with
// the placeholder despite the text being on disk.
func TestPromptHeldCommitPRText_ExemptLegacyRowAuditFallback(t *testing.T) {
	stageID := uuid.New()
	park := exemptPark()
	park.PRTitle, park.PRBody = "", "" // the pre-#2570 row shape

	entries := []*audit.Entry{
		scopeDecisionEntryPayload(stageID, CategoryScopeCompletenessParked, 1,
			`{"pr_title":"fix(runner): recovered from the audit row","pr_body":"## Summary\n\n- from the parked payload"}`),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
	}
	title, body := prTextKeys(t, park, &run.IssueContext{Title: "[E67.5] placeholder PR", Number: 2570}, entries)
	if title != "fix(runner): recovered from the audit row" {
		t.Errorf("held_commit_pr_title = %q, want the audit-payload fallback", title)
	}
	if !strings.HasPrefix(body, "## Summary\n\n- from the parked payload") {
		t.Errorf("held_commit_pr_body = %q, want the audit-payload fallback", body)
	}

	t.Run("partial: park title, audit body", func(t *testing.T) {
		p := exemptPark()
		p.PRTitle, p.PRBody = "feat: from the park row", ""
		gotTitle, gotBody := prTextKeys(t, p,
			&run.IssueContext{Title: "[E67.5] placeholder PR", Number: 2570},
			[]*audit.Entry{
				scopeDecisionEntryPayload(uuid.New(), CategoryScopeCompletenessParked, 1,
					`{"pr_title":"chore: stale","pr_body":"## Summary\n\n- from the parked payload"}`),
				scopeDecisionEntry(uuid.New(), CategoryScopeCompletenessExempted, 2),
			})
		if gotTitle != "feat: from the park row" {
			t.Errorf("the park ROW must win over the audit fallback for a field it carries, got %q", gotTitle)
		}
		if !strings.HasPrefix(gotBody, "## Summary\n\n- from the parked payload") {
			t.Errorf("the audit fallback must fill only the MISSING field, got %q", gotBody)
		}
	})
}

// TestPromptHeldCommitPRText_ExemptIssueContextFallback is m2 on the wire: a
// pre-#2570 park with no recoverable text anywhere still serves a real,
// issue-closing PR body rather than nothing.
func TestPromptHeldCommitPRText_ExemptIssueContextFallback(t *testing.T) {
	park := exemptPark() // no PRTitle/PRBody — the pre-change row
	title, body := prTextKeys(t, park,
		&run.IssueContext{Title: "[E67.5] a resume opens a placeholder PR", Number: 2570},
		exemptDecided(uuid.New()))
	if title != "chore: [E67.5] a resume opens a placeholder PR" {
		t.Errorf("held_commit_pr_title = %q, want the synthesized conventional title", title)
	}
	if !strings.HasSuffix(body, "\n\nCloses #2570") {
		t.Errorf("the synthesized body must close the trigger issue, got %q", body)
	}
}

// TestPromptHeldCommitPRText_ExemptNoContextOmitsKeys: neither recovered text
// nor issue context leaves BOTH keys absent, so the runner keeps today's
// placeholder — and, critically, the held-commit fields are STILL emitted.
// Unrecoverable PR text is a quality gap, never a reason to withhold a resume.
func TestPromptHeldCommitPRText_ExemptNoContextOmitsKeys(t *testing.T) {
	stageID := uuid.New()
	s, runID, sid, priv := prTextFixture(t, exemptPark(), nil, exemptDecided(stageID))
	keys := exemptBodyKeys(t, promptRequest(t, s, runID, sid, priv, ""), "/prompt")
	for _, k := range []string{"held_commit_pr_title", "held_commit_pr_body"} {
		if raw, ok := keys[k]; ok {
			t.Errorf("with nothing to recover or synthesize, %s must be absent, got %s", k, raw)
		}
	}
	if raw, ok := keys["open_pr_from_held_commit"]; !ok || string(raw) != "true" {
		t.Errorf("unrecoverable PR text must NEVER withhold the resume itself; open_pr_from_held_commit = %s (present=%t)", raw, ok)
	}
}

// TestPromptHeldCommitPRText_CheckpointServesRecoveredText: the #2169 checkpoint
// gate serves the text off the push_checkpoint payload it already decodes.
func TestPromptHeldCommitPRText_CheckpointServesRecoveredText(t *testing.T) {
	entry := scopeDecisionEntryPayload(uuid.New(), "pull_request_failed", 7, `{
		"category":"C","reason":"open PR: 503",
		"push_checkpoint":{"branch":"`+checkpointBranch+`","head_sha":"`+checkpointHeadSHA+
		`","base_sha":"`+checkpointBaseSHA+`","verified_tree_sha":"6666666666666666666666666666666666666666",`+
		`"pr_title":"feat(runner): checkpointed subject","pr_body":"## Summary\n\n- checkpointed narrative"}}`)

	title, body := prTextKeys(t, nil, &run.IssueContext{Title: "[E67.5] placeholder PR", Number: 2570},
		[]*audit.Entry{entry})
	if title != "feat(runner): checkpointed subject" {
		t.Errorf("held_commit_pr_title = %q, want the checkpointed title", title)
	}
	if !strings.HasPrefix(body, "## Summary\n\n- checkpointed narrative") {
		t.Errorf("held_commit_pr_body = %q, want the checkpointed body", body)
	}
	if !strings.HasSuffix(body, "\n\nCloses #2570") {
		t.Errorf("the checkpointed body must close the trigger issue, got %q", body)
	}
}

// TestPromptHeldCommitPRText_CheckpointFallsBackToIssueContext: a pre-#2570
// checkpoint carries no text, so the issue-context fallback fills it.
func TestPromptHeldCommitPRText_CheckpointFallsBackToIssueContext(t *testing.T) {
	title, body := prTextKeys(t, nil,
		&run.IssueContext{Title: "fix(runner): stop dropping the PR text", Number: 2570},
		[]*audit.Entry{checkpointFailedEntry(7)})
	if title != "fix(runner): stop dropping the PR text" {
		t.Errorf("held_commit_pr_title = %q, want the conventional issue title verbatim", title)
	}
	if !strings.HasSuffix(body, "\n\nCloses #2570") {
		t.Errorf("held_commit_pr_body = %q, want a synthesized issue-closing body", body)
	}
}

// TestPromptHeldCommitPRText_NoResumeNoText: an ordinary implement dispatch
// (no park, no checkpoint) never carries the PR-text keys, so no other
// dispatch's response shape changes.
func TestPromptHeldCommitPRText_NoResumeNoText(t *testing.T) {
	s, runID, stageID, priv := prTextFixture(t, nil,
		&run.IssueContext{Title: "[E67.5] placeholder PR", Number: 2570}, nil)
	keys := exemptBodyKeys(t, promptRequest(t, s, runID, stageID, priv, ""), "/prompt")
	for _, k := range []string{"held_commit_pr_title", "held_commit_pr_body"} {
		if raw, ok := keys[k]; ok {
			t.Errorf("an ordinary implement dispatch must not carry %s, got %s", k, raw)
		}
	}
}

// ---------------------------------------------------------------------------
// Per-slice MOVE channel (#2596) — prompt-side two-sided fold + loader.
// ---------------------------------------------------------------------------

// makeApproveWithSliceMoveScopeFilesEntry builds an approval_submitted audit
// entry carrying the CANONICAL index-keyed DESTINATION move map (#2596) — the
// exact shape writeApprovalAudit records. It omits stage_id, so the #2598
// stage-type filter fails OPEN and folds, matching every hand-built fold fixture.
func makeApproveWithSliceMoveScopeFilesEntry(runID uuid.UUID, m map[string][]string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"decision":                  "approve",
		"move_scope_files_to_slice": m,
	})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "approval_submitted", RunID: &rid, Payload: payload}
}

// moveFoldParentPlan is the shared decomposed fixture for the move-fold tests:
// slice 0 ("Part A") owns pkg/a/foo.go + pkg/a/keep.go, slice 1 ("Part B") owns
// pkg/b/b.go, slice 2 ("Part C") owns pkg/c/c.go. The top-level scope.files is
// the UNION of all three (the reviewer's drift baseline).
func moveFoldParentPlan() *plan.Plan {
	return &plan.Plan{
		PlanVersion: "standard_v1",
		Summary:     "parent plan",
		Scope: plan.Scope{Files: []plan.ScopeFile{
			{Path: "pkg/a/foo.go", Operation: plan.FileOpModify},
			{Path: "pkg/a/keep.go", Operation: plan.FileOpModify},
			{Path: "pkg/b/b.go", Operation: plan.FileOpModify},
			{Path: "pkg/c/c.go", Operation: plan.FileOpModify},
		}},
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Decomposition: &plan.Decomposition{
			Rationale: "scope split",
			SubPlans: []plan.SubPlanSummary{
				{Title: "Part A", ScopeHint: "A.", Scope: &plan.Scope{Files: []plan.ScopeFile{
					{Path: "pkg/a/foo.go", Operation: plan.FileOpModify},
					{Path: "pkg/a/keep.go", Operation: plan.FileOpModify},
				}}},
				{Title: "Part B", ScopeHint: "B.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
				{Title: "Part C", ScopeHint: "C.", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/c/c.go", Operation: plan.FileOpModify}}}},
			},
		},
	}
}

// moveFoldServer wires a Server whose AuditRepo carries the given move map on the
// parent run, and returns the server + a child run row for the given slice.
func moveFoldServer(t *testing.T, parentRunID uuid.UUID, sliceIdx int, move map[string][]string) (*Server, *run.Run) {
	t.Helper()
	auditByRun := map[uuid.UUID][]*audit.Entry{}
	if move != nil {
		auditByRun[parentRunID] = []*audit.Entry{makeApproveWithSliceMoveScopeFilesEntry(parentRunID, move)}
	}
	s := New(Config{
		Addr:      "127.0.0.1:0",
		RunRepo:   newPromptRunRepo(),
		AuditRepo: &feedbackAuditRepo{byRunID: auditByRun},
	})
	idx := sliceIdx
	child := &run.Run{ID: uuid.New(), Repo: "o/r", DecomposedFrom: &parentRunID, ParentRunID: &parentRunID, SliceIndex: &idx}
	return s, child
}

// (h) COUNTERFACTUAL: the SOURCE slice loses the moved-away path from its
// enforced scope.files. Deleting the subtraction in resolveDecomposedScopeFiles
// leaves foo.go in the source child's scope → the "must not contain" assertion
// goes RED. Seeded BY CONSTRUCTION (foo.go is declared in slice 0 and named under
// the move's other key). Asserts the RETURNED SCOPE SET, not an error.
func TestRequireDecomposedScope_SourceSliceLosesMovedPath(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := moveFoldParentPlan()
	// Move foo.go from slice 0 (source) to slice 1 (destination).
	s, srcChild := moveFoldServer(t, parentRunID, 0, map[string][]string{"1": {"pkg/a/foo.go"}})

	files, _, err := s.requireDecomposedScope(context.Background(), srcChild, parentPlan)
	if err != nil {
		t.Fatalf("requireDecomposedScope(source child): %v", err)
	}
	got := scopePathsList(files)
	for _, p := range got {
		if p == "pkg/a/foo.go" {
			t.Errorf("source slice scope still contains the moved-away path pkg/a/foo.go: %v", got)
		}
	}
	// The retained path stays.
	if !containsString(got, "pkg/a/keep.go") {
		t.Errorf("source slice scope dropped its retained path pkg/a/keep.go: %v", got)
	}
}

// (i) COUNTERFACTUAL: the SOURCE slice's agent-facing ScopeConstraint.ScopeFiles
// drops the moved-away path. Deleting the subtraction in
// resolveDecomposedScopeConstraint leaves foo.go in the constraint → RED.
func TestRequireDecomposedScope_ConstraintDropsMovedPath(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := moveFoldParentPlan()
	s, srcChild := moveFoldServer(t, parentRunID, 0, map[string][]string{"1": {"pkg/a/foo.go"}})

	_, sc, err := s.requireDecomposedScope(context.Background(), srcChild, parentPlan)
	if err != nil {
		t.Fatalf("requireDecomposedScope(source child): %v", err)
	}
	if sc == nil {
		t.Fatalf("resolveDecomposedScopeConstraint returned nil")
	}
	if containsString(sc.ScopeFiles, "pkg/a/foo.go") {
		t.Errorf("constraint ScopeFiles still contains the moved-away path pkg/a/foo.go: %v", sc.ScopeFiles)
	}
	if !containsString(sc.ScopeFiles, "pkg/a/keep.go") {
		t.Errorf("constraint ScopeFiles dropped its retained path pkg/a/keep.go: %v", sc.ScopeFiles)
	}
}

// (j) COUNTERFACTUAL: the DESTINATION slice's agent-facing ScopeConstraint.ScopeFiles
// GAINS the moved-in path, so it matches the enforced scope (which gains the same
// path via resolveApprovalAddScopeFiles). Deleting the `gained` fold in
// resolveDecomposedScopeConstraint drops foo.go from the destination constraint →
// the "must contain" assertion goes RED. The destination child is slice 1, into
// which foo.go was moved; its own declared file pkg/b/b.go stays.
func TestRequireDecomposedScope_ConstraintGainsMovedInPath(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := moveFoldParentPlan()
	// Move foo.go from slice 0 (source) to slice 1 (destination); resolve the
	// DESTINATION child (slice 1).
	s, dstChild := moveFoldServer(t, parentRunID, 1, map[string][]string{"1": {"pkg/a/foo.go"}})

	_, sc, err := s.requireDecomposedScope(context.Background(), dstChild, parentPlan)
	if err != nil {
		t.Fatalf("requireDecomposedScope(destination child): %v", err)
	}
	if sc == nil {
		t.Fatalf("resolveDecomposedScopeConstraint returned nil")
	}
	if !containsString(sc.ScopeFiles, "pkg/a/foo.go") {
		t.Errorf("destination constraint ScopeFiles missing the moved-in path pkg/a/foo.go: %v", sc.ScopeFiles)
	}
	// The destination slice's own declared file stays.
	if !containsString(sc.ScopeFiles, "pkg/b/b.go") {
		t.Errorf("destination constraint ScopeFiles dropped its own declared file pkg/b/b.go: %v", sc.ScopeFiles)
	}
}

// DONE-MEANS / ordering: the subtraction runs BEFORE coupledTestSiblings folds
// the stem-sibling *_test.go, so moving foo.go out of a slice does NOT drag
// foo_test.go back into it. If the order were reversed, foo_test.go would be
// folded from the still-present foo.go.
func TestRequireDecomposedScope_MovedAwaySourceDoesNotFoldTestSibling(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := moveFoldParentPlan()
	s, srcChild := moveFoldServer(t, parentRunID, 0, map[string][]string{"1": {"pkg/a/foo.go"}})

	files, _, err := s.requireDecomposedScope(context.Background(), srcChild, parentPlan)
	if err != nil {
		t.Fatalf("requireDecomposedScope: %v", err)
	}
	got := scopePathsList(files)
	if containsString(got, "pkg/a/foo_test.go") {
		t.Errorf("moved-away foo.go dragged its test sibling foo_test.go back into the source slice: %v", got)
	}
	// The retained file's coupled sibling IS folded (control: the fold still runs).
	if !containsString(got, "pkg/a/keep_test.go") {
		t.Errorf("retained keep.go's coupled test sibling keep_test.go was not folded: %v", got)
	}
}

// A THIRD slice uninvolved in the move is UNAFFECTED: resolveApprovalSliceMoves
// reports foo.go as `lost` for slice 2 too (every path under a non-own key), but
// slice 2 never declared foo.go, so subtracting it is a no-op.
func TestResolveApprovalSliceMoves_UnownedLostPathIsNoOp(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := moveFoldParentPlan()

	// Control: no move recorded.
	ctrl, ctrlChild := moveFoldServer(t, parentRunID, 2, nil)
	ctrlFiles, _, err := ctrl.requireDecomposedScope(context.Background(), ctrlChild, parentPlan)
	if err != nil {
		t.Fatalf("control requireDecomposedScope: %v", err)
	}

	// With a move between slices 0 and 1, slice 2's resolved scope is unchanged.
	s, child2 := moveFoldServer(t, parentRunID, 2, map[string][]string{"1": {"pkg/a/foo.go"}})
	got, _, err := s.requireDecomposedScope(context.Background(), child2, parentPlan)
	if err != nil {
		t.Fatalf("requireDecomposedScope(slice 2): %v", err)
	}
	if !reflect.DeepEqual(scopePathsList(got), scopePathsList(ctrlFiles)) {
		t.Errorf("slice-2 scope = %v, want byte-identical to the no-move control %v (an unowned lost path is a no-op)",
			scopePathsList(got), scopePathsList(ctrlFiles))
	}
}

// (g) COUNTERFACTUAL: the move loader skips a candidate row recorded off a
// non-plan stage and continues to the older plan-stage row. Deleting the
// approvalEntryStageIsPlan call in loadApprovalSliceMoveScopeFiles returns the
// newer implement-stage map → the assertion on the plan-stage map goes RED.
func TestLoadApprovalSliceMoveScopeFiles_SkipsNonPlanStageRow(t *testing.T) {
	runID := uuid.New()
	planStage, implStage := stageFilterFixture(runID)
	planMap := map[string][]string{"1": {"pkg/a/foo.go"}}

	s := newStageFilterServer([]*audit.Entry{
		withApprovalStageID(t, makeApproveWithSliceMoveScopeFilesEntry(runID, planMap), planStage.ID),
		withApprovalStageID(t, makeApproveWithSliceMoveScopeFilesEntry(runID, map[string][]string{"1": {"pkg/evil.go"}}), implStage.ID),
	}, runID, planStage, implStage)

	got := s.loadApprovalSliceMoveScopeFiles(context.Background(), runID)
	if !reflect.DeepEqual(got, planMap) {
		t.Errorf("loadApprovalSliceMoveScopeFiles = %v, want %v — the newer IMPLEMENT-stage row must be skipped and the older plan-stage row must fold", got, planMap)
	}
}

// Supersession: a second approve carrying a non-empty move map SUPERSEDES an
// earlier one (newest-first, first-wins), matching every sibling channel.
func TestLoadApprovalSliceMoveScopeFiles_NewestApproveWins(t *testing.T) {
	runID := uuid.New()
	older := makeApproveWithSliceMoveScopeFilesEntry(runID, map[string][]string{"1": {"pkg/a/foo.go"}})
	newer := makeApproveWithSliceMoveScopeFilesEntry(runID, map[string][]string{"2": {"pkg/a/keep.go"}})
	s := New(Config{
		Addr:    "127.0.0.1:0",
		RunRepo: newPromptRunRepo(),
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {older, newer}, // ListForRunByCategory serves in append (oldest-first) order
		}},
	})
	got := s.loadApprovalSliceMoveScopeFiles(context.Background(), runID)
	want := map[string][]string{"2": {"pkg/a/keep.go"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("loadApprovalSliceMoveScopeFiles = %v, want the NEWEST approve's map %v", got, want)
	}
}

// CONDITION 1: the reviewer's drift baseline for a fan-out child is the
// WHOLE-plan scope.files (the union of all slices), which a move leaves
// unchanged. amendedScopeFilesForReview keys on approvedPlan.Scope.Files and
// excludes anything already in it, so a moved path — declared in the union both
// before AND after — is a NO-OP on the review/trace surface. Pinned on BOTH the
// source and destination children, not only the prompt response.
func TestAmendedScopeFilesForReview_MoveIsNoOp(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := moveFoldParentPlan()
	move := map[string][]string{"1": {"pkg/a/foo.go"}}

	// Control children (no move recorded), by slice.
	ctrlSrc, ctrlSrcChild := moveFoldServer(t, parentRunID, 0, nil)
	ctrlDst, ctrlDstChild := moveFoldServer(t, parentRunID, 1, nil)
	wantSrc := ctrlSrc.amendedScopeFilesForReview(context.Background(), ctrlSrcChild, parentPlan)
	wantDst := ctrlDst.amendedScopeFilesForReview(context.Background(), ctrlDstChild, parentPlan)

	// With the move recorded, the reviewer baseline is UNCHANGED on both sides.
	sSrc, srcChild := moveFoldServer(t, parentRunID, 0, move)
	gotSrc := sSrc.amendedScopeFilesForReview(context.Background(), srcChild, parentPlan)
	if !reflect.DeepEqual(gotSrc, wantSrc) {
		t.Errorf("source-child amended review scope = %v, want unchanged by the move (%v)", gotSrc, wantSrc)
	}

	sDst, dstChild := moveFoldServer(t, parentRunID, 1, move)
	gotDst := sDst.amendedScopeFilesForReview(context.Background(), dstChild, parentPlan)
	if !reflect.DeepEqual(gotDst, wantDst) {
		t.Errorf("dest-child amended review scope = %v, want unchanged by the move (%v)", gotDst, wantDst)
	}
	// Concretely: the moved-in path is NOT surfaced as an amendment on the dest
	// side — it was already in the whole-plan baseline, so the reviewer already
	// sees it via writePlanForReview.
	if containsString(gotDst, "pkg/a/foo.go") {
		t.Errorf("dest-child amended review scope surfaced the moved-in path pkg/a/foo.go as an amendment; it is already in the whole-plan baseline: %v", gotDst)
	}
}

// CONDITION 1 (trace surface): pin the SOURCE child's reviewer trace-provenance
// baseline after a move on the ACTUAL surface (scopeProvenanceForReview), not
// only the prompt response. The reviewer's drift baseline for a fan-out child is
// the WHOLE-plan scope.files: loadApprovedPlanForRun walks a decomposed child to
// its PARENT and returns the un-narrowed plan, and both buildTriggerForReview and
// scopeProvenanceForReview read approvedPlan.Scope.Files verbatim — neither
// narrows per-slice. So a path moved AWAY from the source slice is STILL in the
// reviewer baseline, and the reviewer keeps measuring drift on it against the
// whole plan rather than silently tolerating drift on a file the slice "no longer
// owns". This is the load-bearing assertion MoveIsNoOp lacks: MoveIsNoOp's source
// comparison is trivially equal because a source child GAINS no paths, whereas
// this observes the provenance surface and asserts the moved-away path is PRESENT
// in the source child's whole-plan baseline — a review-side subtraction or a
// slice-narrowing would drop it and turn this RED.
func TestScopeProvenanceForReview_SourceChildBaselineUnchangedByMove(t *testing.T) {
	parentRunID := uuid.New()
	parentPlan := moveFoldParentPlan()
	move := map[string][]string{"1": {"pkg/a/foo.go"}}

	// Source child (slice 0) with pkg/a/foo.go moved AWAY (→ slice 1) recorded.
	s, srcChild := moveFoldServer(t, parentRunID, 0, move)

	// A diff that touches NONE of the plan files, so every whole-plan path lands
	// in PlanUntouched IF it is still in the reviewer's baseline.
	diff := provenanceDiff("pkg/unrelated.go")
	prov := s.scopeProvenanceForReview(context.Background(), srcChild.ID, uuid.New(),
		parentPlan, prompt.Trigger{}, nil, diff, nil)
	if prov == nil {
		t.Fatal("scopeProvenanceForReview = nil, want non-nil (every whole-plan path untouched)")
	}
	// The whole-plan union (4 files) is the reviewer baseline, unchanged by the move.
	if prov.PlanFiles != 4 {
		t.Errorf("PlanFiles = %d, want 4 (whole-plan union is the reviewer baseline, unchanged by the move)", prov.PlanFiles)
	}
	// LOAD-BEARING: the moved-away path is STILL in the source child's reviewer
	// baseline. A slice-narrowing / lost-subtraction on the review side would drop
	// it — that is exactly the drift the reviewer must keep measuring.
	if !containsString(prov.PlanUntouched, "pkg/a/foo.go") {
		t.Errorf("PlanUntouched = %v, want the moved-away path pkg/a/foo.go present — the review baseline is whole-plan and a move must not subtract it", prov.PlanUntouched)
	}
	// The rest of the whole-plan union is present too (the baseline is not slice-scoped).
	for _, p := range []string{"pkg/a/keep.go", "pkg/b/b.go", "pkg/c/c.go"} {
		if !containsString(prov.PlanUntouched, p) {
			t.Errorf("PlanUntouched = %v, want to contain whole-plan path %q", prov.PlanUntouched, p)
		}
	}
}

// makeFixupEntryWithReporting builds a stage_fixup_triggered entry carrying the
// two channels #2737's classifier reads (routed concern notes and the free-text
// operator_concern) plus the audit-only `reason`, which it never reads (#5561).
func makeFixupEntryWithReporting(runID, stageID uuid.UUID, concerns []planreview.Concern, operatorConcern, reason string) *audit.Entry {
	return makeFixupEntryWithReportingSeq(runID, stageID, 1, concerns, operatorConcern, reason)
}

// makeFixupEntryWithReportingSeq is makeFixupEntryWithReporting with an explicit
// audit Sequence — the identity the #2737 anchor pins a served prompt to.
func makeFixupEntryWithReportingSeq(runID, stageID uuid.UUID, seq int64, concerns []planreview.Concern, operatorConcern, reason string) *audit.Entry {
	return makeFixupEntryWithTargetsSeq(runID, stageID, seq, concerns, operatorConcern, reason, fixupInstructionTargets{})
}

// makeFixupEntryWithTargetsSeq is makeFixupEntryWithReportingSeq plus the
// router-declared instruction targets (E83.37 / #4022), written under the SAME
// keys writeFixupAudit uses (via fixupInstructionTargets.persisted), so an
// all-code targets value writes no key at all.
func makeFixupEntryWithTargetsSeq(runID, stageID uuid.UUID, seq int64, concerns []planreview.Concern, operatorConcern, reason string, targets fixupInstructionTargets) *audit.Entry {
	fields := map[string]any{
		"stage_id":         stageID.String(),
		"selected_indices": []int{0},
		"concerns":         concerns,
		"operator_concern": operatorConcern,
		"reason":           reason,
		"pass_ordinal":     1,
	}
	pt := targets.persisted()
	if pt.Concerns != nil {
		fields["concern_targets"] = pt.Concerns
	}
	if pt.OperatorConcern != "" {
		fields["operator_concern_target"] = pt.OperatorConcern
	}
	payload, _ := json.Marshal(fields)
	rid := runID
	sid := stageID
	return &audit.Entry{ID: uuid.New(), Sequence: seq, Category: CategoryStageFixupTriggered, RunID: &rid, StageID: &sid, Payload: payload}
}

// TestResolveFixupReportObligations_Channels covers the #2737 audit-payload
// reader directly across the two routed channels plus the dedupe, the
// no-obligation default, and the audit-only `reason` it must ignore (#5561).
func TestResolveFixupReportObligations_Channels(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	t.Run("routine concerns declare nothing", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithReporting(runID, stageID,
				[]planreview.Concern{{Severity: planreview.SeverityMedium, Category: "correctness", Note: "guard the nil pool"}},
				"", "route the correctness concern")}},
		}})
		if got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0); got != nil {
			t.Errorf("a routine fix-up must declare nothing, got %+v", got)
		}
	})

	t.Run("concern note carrying a reporting obligation is declared as ob-1", func(t *testing.T) {
		const note = "Record the per-deletion counterfactual results in the PR body's ## Notes."
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithReporting(runID, stageID,
				[]planreview.Concern{{Severity: planreview.SeverityMedium, Category: "process", Note: note}},
				"", "route it")}},
		}})
		got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0)
		if len(got) != 1 {
			t.Fatalf("got %+v, want one obligation", got)
		}
		if got[0].ID != "ob-1" || got[0].Source != fixupobligation.SourceConcern || got[0].Text != note {
			t.Errorf("obligation = %+v, want ob-1/concern carrying the RAW note", got[0])
		}
	})

	t.Run("operator_concern deduped against its minted concern note", func(t *testing.T) {
		// Since #2623 the free-text operator_concern is ALSO minted as a durable
		// concern, so it arrives on both channels; one instruction, one id.
		const text = "Document each dropped branch in the pull request description."
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithReporting(runID, stageID,
				[]planreview.Concern{{Severity: planreview.SeverityMedium, Category: "operator", Note: text}},
				text, "")}},
		}})
		got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0)
		if len(got) != 1 {
			t.Fatalf("got %+v, want exactly one obligation (the duplicate must be deduped)", got)
		}
	})

	t.Run("reason carrying reporting wording is never declared (#5561)", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithReporting(runID, stageID,
				[]planreview.Concern{{Severity: planreview.SeverityMedium, Category: "correctness", Note: "guard the nil pool"}},
				"", "Record the observed RED output in the PR body's ## Notes.")}},
		}})
		if got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0); got != nil {
			t.Errorf("got %+v, want nil: reason is an audit note, never an obligation source", got)
		}
	})

	t.Run("legacy payload with reason_target still re-derives the concern", func(t *testing.T) {
		const note = "Record the per-deletion counterfactual results in the run log."
		payload, err := json.Marshal(map[string]any{
			"concerns":      []planreview.Concern{{Severity: planreview.SeverityMedium, Category: "process", Note: note}},
			"reason":        "Report the observed RED output in the PR body.",
			"reason_target": "pr_body",
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rid, sid := runID, stageID
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {{
				ID: uuid.New(), Sequence: 1, Category: CategoryStageFixupTriggered,
				RunID: &rid, StageID: &sid, Payload: payload,
			}}},
		}})
		got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0)
		if len(got) != 1 || got[0].ID != "ob-1" || got[0].Source != fixupobligation.SourceConcern || got[0].Text != note || got[0].PRBody {
			t.Errorf("got %+v, want only the ob-1 concern obligation, PRBody false", got)
		}
	})
}

// TestResolveFixupReportObligations_PRBodyFlagFlowsToPrompt pins the #2782
// PR-body flag through the server-side resolver and its prompt mapping: a
// concern recorded with the pr_body target (E83.37 / #4022) resolves with
// PRBody true and carries that flag into the prompt mirror, while the SAME
// PR-body prose recorded with no target, and a run-log note, resolve with
// PRBody false — the recorded target, never the prose, decides it.
func TestResolveFixupReportObligations_PRBodyFlagFlowsToPrompt(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()

	resolveOne := func(t *testing.T, note string, target fixupobligation.Target) fixupobligation.Obligation {
		t.Helper()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithTargetsSeq(runID, stageID, 1,
				[]planreview.Concern{{Severity: planreview.SeverityMedium, Category: "process", Note: note}},
				"", "route it", fixupInstructionTargets{Concerns: []fixupobligation.Target{target}})}},
		}})
		got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0)
		if len(got) != 1 {
			t.Fatalf("got %+v, want exactly one obligation", got)
		}
		return got[0]
	}

	const prBodyProse = "Record the per-deletion counterfactual results in the PR body's ## Notes."
	prBody := resolveOne(t, prBodyProse, fixupobligation.TargetPRBody)
	if !prBody.PRBody {
		t.Errorf("pr_body-targeted note resolved with PRBody false: %+v", prBody)
	}
	if prose := resolveOne(t, prBodyProse, ""); prose.PRBody {
		t.Errorf("untargeted PR-body prose resolved with PRBody true: %+v", prose)
	}
	runLog := resolveOne(t, "Report the observed RED output in the run log.", "")
	if runLog.PRBody {
		t.Errorf("run-log note resolved with PRBody true: %+v", runLog)
	}

	// The prompt mirror carries the flag verbatim.
	mapped := fixupReportObligationsForPrompt([]fixupobligation.Obligation{prBody, runLog})
	want := []prompt.FixupReportObligation{
		{ID: prBody.ID, Source: string(prBody.Source), PRBody: true, Text: prBody.Text},
		{ID: runLog.ID, Source: string(runLog.Source), PRBody: false, Text: runLog.Text},
	}
	for i := range want {
		if mapped[i] != want[i] {
			t.Errorf("prompt obligation %d = %+v, want %+v", i, mapped[i], want[i])
		}
	}
}

// TestResolveFixupReportObligations_AcceptanceDerivedConcernIsUntrusted pins the
// #2737 security fix-up at the resolver: the obligation mirror must carry the
// SAME trust provenance resolveFixupConcerns puts on
// prompt.FixupConcern.AcceptanceDerived. An acceptance-synthesized concern's
// note is attacker-influenceable validator free-text (ADR-050 / E31.8 / #1613);
// dropping the marker here would hand both render sites an obligation they
// cannot tell from operator instruction, and the quarantine writeFixupConcerns
// applies to that very note would be bypassed by its own mirror.
//
// The two arms are SELF-PAIRED — byte-identical note text, differing ONLY in
// planreview.Concern.Provenance — so the assertion isolates provenance rather
// than passing on a text comparison.
//
// Counterfactual: drop the Untrusted field from the Source built in
// resolveFixupReportObligations and the acceptance arm goes RED.
func TestResolveFixupReportObligations_AcceptanceDerivedConcernIsUntrusted(t *testing.T) {
	const note = "Record the per-deletion counterfactual results in the PR body's ## Notes."
	runID := uuid.New()
	stageID := uuid.New()

	resolve := func(t *testing.T, provenance string) fixupobligation.Obligation {
		t.Helper()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
			byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithReporting(runID, stageID,
				[]planreview.Concern{{
					Severity: planreview.SeverityMedium, Category: "process",
					Note: note, Provenance: provenance,
				}}, "", "route it")}},
		}})
		got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0)
		if len(got) != 1 {
			t.Fatalf("got %+v, want exactly one obligation", got)
		}
		return got[0]
	}

	acceptance := resolve(t, planreview.ConcernProvenanceAcceptance)
	if !acceptance.Untrusted {
		t.Errorf("obligation = %+v, want Untrusted true for an acceptance-derived concern note", acceptance)
	}
	operator := resolve(t, "")
	if operator.Untrusted {
		t.Errorf("obligation = %+v, want Untrusted false for an operator/reviewer-authored concern note", operator)
	}
	// Discrimination: only the flag differs between the two arms.
	if acceptance.ID != operator.ID || acceptance.Text != operator.Text {
		t.Fatalf("the arms differ in more than the provenance flag (%+v vs %+v)", acceptance, operator)
	}

	// The operator's own channel is trusted by construction: the fix-up
	// trigger records exactly what the operator typed.
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
		byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithReporting(runID, stageID,
			[]planreview.Concern{{Severity: planreview.SeverityMedium, Category: "correctness", Note: "guard the nil pool"}},
			"Record the observed RED output in the PR body's ## Notes.", "")}},
	}})
	got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0)
	if len(got) != 1 || got[0].Source != fixupobligation.SourceOperatorConcern || got[0].Untrusted {
		t.Errorf("got %+v, want one trusted operator_concern-sourced obligation", got)
	}
}

// servedFixupPromptWithConcernNote drives the REAL prompt endpoint for an
// implement stage re-opened for a fix-up whose sole routed concern carries the
// given note, and returns the served prompt text. It exercises the handler
// wiring (resolver -> Trigger -> renderer), not the resolver in isolation.
func servedFixupPromptWithConcernNote(t *testing.T, note string) string {
	t.Helper()
	got, _ := servedFixupPromptAndAudit(t, note, false)
	return got
}

// servedFixupPromptAndAudit is servedFixupPromptWithConcernNote plus the audit
// fake, so a test can assert on what the handler WROTE. When render is true it
// drives the SPA prompt-render preview instead of the runner-facing serve.
func servedFixupPromptAndAudit(t *testing.T, note string, render bool) (string, *feedbackAuditRepo) {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	planStageID := uuid.New()
	implStageID := uuid.New()

	planBytes, err := json.Marshal(&plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "scoped plan",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{Files: []plan.ScopeFile{
			{Path: "backend/internal/server/prompt.go", Operation: plan.FileOpModify},
		}},
	})
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {
		{ID: planStageID, RunID: runID, Type: run.StageTypePlan},
		{ID: implStageID, RunID: runID, Type: run.StageTypeImplement},
	}}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	concerns := []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "process", Note: note}}
	priv, _ := sf.issue(t, runID)
	au := &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
		runID: {makeFixupEntryWithReporting(runID, implStageID, concerns, "", "route it")},
	}}
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art,
		AuditRepo: au,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	var w *httptest.ResponseRecorder
	if render {
		w = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+implStageID.String()+"/prompt-render", nil)
		req.SetPathValue("stage_id", implStageID.String())
		s.handleGetStagePromptRender(w, req)
	} else {
		w = promptRequest(t, s, runID, implStageID, priv, "")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Fixup {
		t.Fatalf("fixup = false; the slim fork did not engage, so this asserts nothing")
	}
	return resp.Prompt, au
}

// TestGetStagePrompt_Implement_FixupReportObligations_ServeAnchorsTheTriggerEntry
// pins the #2737 concurrency fix-up at the SERVE seam: the runner-facing prompt
// fetch records a fixup_report_obligations_declared anchor naming, by audit
// Sequence, the exact stage_fixup_triggered entry the prompt was rendered from.
// Without that anchor the implement review has nothing to join against and emits
// no signal, so this is the write that makes the whole surface work.
//
// The SPA prompt-render preview must NOT write one — it is a read, and a preview
// fetch must never re-pin what a live pass is joined to.
//
// Counterfactual: delete the recordFixupReportObligationsDeclared call in
// handleGetStagePrompt and the first arm goes RED on the append count.
func TestGetStagePrompt_Implement_FixupReportObligations_ServeAnchorsTheTriggerEntry(t *testing.T) {
	const note = "Record the per-deletion counterfactual results in the PR body's ## Notes."

	got, au := servedFixupPromptAndAudit(t, note, false)
	if !strings.Contains(got, "### Reporting obligations routed with this fix-up") {
		t.Fatalf("the obligation block did not render, so the anchor assertion is moot:\n%s", got)
	}
	anchors := au.appendedByCategory(CategoryFixupReportObligationsDeclared)
	if len(anchors) != 1 {
		t.Fatalf("anchor appends = %d, want exactly 1", len(anchors))
	}
	var payload fixupReportObligationsDeclaredPayload
	if err := json.Unmarshal(anchors[0].Payload, &payload); err != nil {
		t.Fatalf("decode anchor payload: %v", err)
	}
	// makeFixupEntryWithReporting stamps Sequence 1.
	if payload.TriggerSequence != 1 {
		t.Errorf("anchor trigger_sequence = %d, want 1 (the served trigger entry)", payload.TriggerSequence)
	}
	if len(payload.ObligationIDs) != 1 || payload.ObligationIDs[0] != "ob-1" {
		t.Errorf("anchor obligation_ids = %v, want [ob-1]", payload.ObligationIDs)
	}
	if anchors[0].StageID == nil {
		t.Error("the anchor must be stage-bound, or the review's stage filter cannot find it")
	}

	// The SPA preview renders the same block but writes nothing.
	preview, previewAudit := servedFixupPromptAndAudit(t, note, true)
	if !strings.Contains(preview, "### Reporting obligations routed with this fix-up") {
		t.Errorf("the preview must render the same block:\n%s", preview)
	}
	if n := len(previewAudit.appendedByCategory(CategoryFixupReportObligationsDeclared)); n != 0 {
		t.Errorf("prompt-render anchor appends = %d, want 0 — a preview must never re-pin a live pass", n)
	}
}

// TestGetStagePrompt_Implement_NoObligation_WritesNoAnchor: an ordinary fix-up
// declares nothing, so the serve stays byte-identical AND writes no anchor.
func TestGetStagePrompt_Implement_NoObligation_WritesNoAnchor(t *testing.T) {
	_, au := servedFixupPromptAndAudit(t, "Guard the nil pool in the retry path.", false)
	if n := len(au.appendedByCategory(CategoryFixupReportObligationsDeclared)); n != 0 {
		t.Errorf("anchor appends = %d, want 0 for a routine fix-up", n)
	}
}

// TestGetStagePrompt_Implement_FixupReportObligations_ThreadedOntoTrigger is the
// prompt-fetch seam pin (#2737): a served fix-up prompt for a stage whose
// trigger entry carries a reporting obligation renders the binding block. This
// exercises the REAL handler wiring, not the resolver in isolation.
func TestGetStagePrompt_Implement_FixupReportObligations_ThreadedOntoTrigger(t *testing.T) {
	const note = "Record the per-deletion counterfactual results in the PR body's ## Notes."
	got := servedFixupPromptWithConcernNote(t, note)
	for _, w := range []string{
		"### Reporting obligations routed with this fix-up",
		"`ob-1` (from the routed concern): " + note,
		"This pass CANNOT write the pull-request description",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("served fix-up prompt missing %q:\n%s", w, got)
		}
	}
}

// BACKWARD COMPAT: resolveApprovalAddScopeFiles for a fan-out child with NO
// recorded move returns the identical result as before #2596 — the move union is
// inert.
func TestResolveApprovalAddScopeFiles_NoMove_ByteIdentical(t *testing.T) {
	parentRunID := uuid.New()
	flat := map[string][]string{"1": {"pkg/b/added.go"}}
	s := New(Config{
		Addr:    "127.0.0.1:0",
		RunRepo: newPromptRunRepo(),
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			parentRunID: {makeApproveWithSliceAddScopeFilesEntry(parentRunID, flat)},
		}},
	})
	idx := 1
	child := &run.Run{ID: uuid.New(), DecomposedFrom: &parentRunID, ParentRunID: &parentRunID, SliceIndex: &idx}
	got := s.resolveApprovalAddScopeFiles(context.Background(), child)
	want := []string{"pkg/b/added.go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("resolveApprovalAddScopeFiles = %v, want %v (move union must be inert with no move recorded)", got, want)
	}
}

// DESTINATION side: a recorded move folds the moved-in path into the destination
// child's enforced scope via the resolveApprovalAddScopeFiles union.
func TestResolveApprovalAddScopeFiles_DestinationInheritsMovedPath(t *testing.T) {
	parentRunID := uuid.New()
	s, dstChild := moveFoldServer(t, parentRunID, 1, map[string][]string{"1": {"pkg/a/foo.go"}})
	got := s.resolveApprovalAddScopeFiles(context.Background(), dstChild)
	if !containsString(got, "pkg/a/foo.go") {
		t.Errorf("destination child resolveApprovalAddScopeFiles = %v, want it to contain the moved-in path pkg/a/foo.go", got)
	}
	// The source child does NOT gain it via this channel.
	sSrc, srcChild := moveFoldServer(t, parentRunID, 0, map[string][]string{"1": {"pkg/a/foo.go"}})
	if gotSrc := sSrc.resolveApprovalAddScopeFiles(context.Background(), srcChild); containsString(gotSrc, "pkg/a/foo.go") {
		t.Errorf("source child resolveApprovalAddScopeFiles gained the moved-away path pkg/a/foo.go: %v", gotSrc)
	}
}

// TestGetStagePrompt_Implement_FixupReportObligations_AbsentForRoutineConcern is
// the served-prompt anti-noise pin: a routine routed concern renders no block.
func TestGetStagePrompt_Implement_FixupReportObligations_AbsentForRoutineConcern(t *testing.T) {
	got := servedFixupPromptWithConcernNote(t, "Guard the nil pool in the retry path.")
	if strings.Contains(got, "### Reporting obligations routed with this fix-up") {
		t.Errorf("a routine fix-up's served prompt must render no obligation block:\n%s", got)
	}
}

// TestResolveFixupApplyPatches_ObligationConcernWithoutPatchIsIneligible pins the
// plan's near-deterministic-apply assumption (#1165 × #2737): a reporting
// obligation carries no suggested_patch, and the apply path is all-or-nothing,
// so an obligation-bearing pass falls to the AGENT path — which is the path that
// writes the self-report sidecar. Were it apply-eligible, no agent would run and
// every declared obligation would be reported unreported.
func TestResolveFixupApplyPatches_ObligationConcernWithoutPatchIsIneligible(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	concerns := []planreview.Concern{
		{Severity: planreview.SeverityMedium, Category: "correctness", Note: "guard the nil pool", SuggestedPatch: "--- a\n+++ b\n"},
		{Severity: planreview.SeverityMedium, Category: "process",
			Note: "Record the per-deletion counterfactual results in the PR body's ## Notes."},
	}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{
		byRunID: map[uuid.UUID][]*audit.Entry{runID: {makeFixupEntryWithReporting(runID, stageID, concerns, "", "route both")}},
	}})
	if got := s.resolveFixupApplyPatches(context.Background(), runID, stageID); got != nil {
		t.Errorf("a patch-less reporting obligation must make the pass apply-INELIGIBLE, got %+v", got)
	}
	// And the same entry does declare the obligation, so the agent pass is the
	// one that will be asked to report it.
	if got, _ := s.resolveFixupReportObligations(context.Background(), runID, stageID, 0); len(got) != 1 {
		t.Errorf("resolveFixupReportObligations = %+v, want the one obligation", got)
	}
}

// --- #3042 resolveStageGateEvidence --------------------------------------

// errReadTraceStore is a tracestore.Storage whose Get succeeds but whose body
// fails on Read — the trace_read_failed branch, which a Get error cannot reach.
type errReadTraceStore struct{}

func (errReadTraceStore) Put(context.Context, tracestore.BundleRef, io.Reader) error { return nil }
func (errReadTraceStore) Get(context.Context, tracestore.BundleRef) (io.ReadCloser, error) {
	return io.NopCloser(iotest.ErrReader(errors.New("read blew up"))), nil
}
func (errReadTraceStore) Stat(context.Context, tracestore.BundleRef) (tracestore.Stat, error) {
	return tracestore.Stat{}, errors.New("errReadTraceStore: Stat not used")
}
func (errReadTraceStore) List(context.Context, uuid.UUID) ([]tracestore.BundleRef, error) {
	return nil, errors.New("errReadTraceStore: List not used")
}

// makeRedactedGateEvidenceBundle builds a gzipped JSONL trace bundle whose
// gate_evidence event carries the given raw JSON payload. gateJSON == "" omits
// the event entirely (the ErrNoGateEvidence case).
func makeRedactedGateEvidenceBundle(t *testing.T, gateJSON string) []byte {
	t.Helper()
	return makeRedactedGateEvidenceBundleWithPolicy(t, gateJSON, "")
}

// makeRedactedGateEvidenceBundleWithPolicy is makeRedactedGateEvidenceBundle
// plus an optional policy_event line carrying policyJSON verbatim. It exists to
// reach resolveStageGateEvidence's ExtractScopeAmendmentsFolded-failure branch,
// which needs a bundle that parses as a bundle and yields gate_evidence while
// its policy_event payload is undecodable. policyJSON == "" omits the line, so
// the delegating caller above stays byte-identical to the pre-change helper.
func makeRedactedGateEvidenceBundleWithPolicy(t *testing.T, gateJSON, policyJSON string) []byte {
	t.Helper()
	type line struct {
		Seq  int             `json:"seq"`
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data,omitempty"`
	}
	mdata, err := json.Marshal(bundle.Manifest{BundleSchema: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	lines := []line{{Seq: 1, Kind: bundle.EventKindManifest, Data: mdata}}
	if gateJSON != "" {
		lines = append(lines, line{Seq: 2, Kind: bundle.EventKindGateEvidence, Data: json.RawMessage(gateJSON)})
	}
	if policyJSON != "" {
		lines = append(lines, line{Seq: len(lines) + 1, Kind: bundle.EventKindPolicyEvent, Data: json.RawMessage(policyJSON)})
	}
	lines = append(lines, line{Seq: len(lines) + 1, Kind: "trailer", Data: json.RawMessage(`{}`)})

	var raw bytes.Buffer
	for _, l := range lines {
		b, merr := json.Marshal(l)
		if merr != nil {
			t.Fatal(merr)
		}
		raw.Write(b)
		raw.WriteByte('\n')
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, werr := w.Write(raw.Bytes()); werr != nil {
		t.Fatal(werr)
	}
	if cerr := w.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	return gz.Bytes()
}

// TestResolveStageGateEvidence_DegradeReasons is the per-failure-mode table:
// ONE case per named degrade literal, each asserting a nil evidence AND the
// exact reason string. A branch that returned the wrong literal — or an empty
// one, which would silently omit the reviewer's named-absence block — fails here.
func TestResolveStageGateEvidence_DegradeReasons(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	hash := strings.Repeat("b", 64)
	trace := func() *feedbackAuditRepo {
		return &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeTraceUploadedEntry(t, 1, runID, stageID, "redacted", hash)},
		}}
	}

	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "trace_store_not_wired (no TraceStore)",
			cfg:  Config{Addr: "127.0.0.1:0", AuditRepo: trace()},
			want: "trace_store_not_wired",
		},
		{
			name: "trace_store_not_wired (no AuditRepo)",
			cfg:  Config{Addr: "127.0.0.1:0", TraceStore: &priorDiffTraceStore{}},
			want: "trace_store_not_wired",
		},
		{
			name: "trace_list_failed",
			cfg: Config{Addr: "127.0.0.1:0",
				AuditRepo:  &feedbackAuditRepo{listErr: errors.New("audit down")},
				TraceStore: &priorDiffTraceStore{getErr: errors.New("must not be called")}},
			want: "trace_list_failed",
		},
		{
			name: "no_redacted_trace_for_stage",
			cfg: Config{Addr: "127.0.0.1:0",
				AuditRepo:  &feedbackAuditRepo{},
				TraceStore: &priorDiffTraceStore{getErr: errors.New("must not be called")}},
			want: "no_redacted_trace_for_stage",
		},
		{
			name: "trace_fetch_failed",
			cfg: Config{Addr: "127.0.0.1:0",
				AuditRepo:  trace(),
				TraceStore: &priorDiffTraceStore{getErr: errors.New("storage down")}},
			want: "trace_fetch_failed",
		},
		{
			name: "trace_read_failed",
			cfg:  Config{Addr: "127.0.0.1:0", AuditRepo: trace(), TraceStore: errReadTraceStore{}},
			want: "trace_read_failed",
		},
		{
			name: "no_gate_evidence_in_trace",
			cfg: Config{Addr: "127.0.0.1:0", AuditRepo: trace(),
				TraceStore: &priorDiffTraceStore{body: makeRedactedGateEvidenceBundle(t, "")}},
			want: "no_gate_evidence_in_trace",
		},
		{
			name: "gate_evidence_parse_failed",
			cfg: Config{Addr: "127.0.0.1:0", AuditRepo: trace(),
				TraceStore: &priorDiffTraceStore{body: []byte("not a gzip bundle at all")}},
			want: "gate_evidence_parse_failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(tc.cfg)
			ev, reason := s.resolveStageGateEvidence(context.Background(), runID, stageID)
			if ev != nil {
				t.Errorf("evidence = %+v, want nil on the %s degrade", ev, tc.want)
			}
			if reason != tc.want {
				t.Errorf("reason = %q, want %q", reason, tc.want)
			}
		})
	}
}

// TestResolveStageGateEvidence_Success: a stored redacted bundle carrying
// gate_evidence resolves to a mapped prompt.GateEvidence with an EMPTY reason,
// so the caller renders the populated section rather than a named absence.
func TestResolveStageGateEvidence_Success(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	hash := strings.Repeat("c", 64)
	s := New(Config{
		Addr: "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeTraceUploadedEntry(t, 1, runID, stageID, "redacted", hash)},
		}},
		TraceStore: &priorDiffTraceStore{body: makeRedactedGateEvidenceBundle(t,
			`{"scope_facts":{"declared_files":2},"verify_runs":[{"command":"scripts/test verify","exit_code":0,`+
				`"outcome":"passed","output_tail":"RESOLVER_TAIL_SENTINEL"}]}`)},
	})
	ev, reason := s.resolveStageGateEvidence(context.Background(), runID, stageID)
	if reason != "" {
		t.Fatalf("reason = %q, want empty on the success path", reason)
	}
	if ev == nil || len(ev.VerifyRuns) != 1 || ev.VerifyRuns[0].OutputTail != "RESOLVER_TAIL_SENTINEL" {
		t.Fatalf("evidence = %+v, want the bundle's verify run", ev)
	}
}

// resolverStageGateEvidenceServer wires a Server whose audit ledger carries one
// redacted trace_uploaded row for (runID, stageID) and whose trace store serves
// body for it — the shared fixture the partial-evidence and folded-failure cases
// below both need.
func resolverStageGateEvidenceServer(t *testing.T, runID, stageID uuid.UUID, body []byte) *Server {
	t.Helper()
	return New(Config{
		Addr: "127.0.0.1:0",
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			runID: {makeTraceUploadedEntry(t, 1, runID, stageID, "redacted", strings.Repeat("d", 64))},
		}},
		TraceStore: &priorDiffTraceStore{body: body},
	})
}

// TestResolveStageGateEvidence_ParsedButNoVerifyRuns is the partial-bundle
// path: a gate_evidence payload that parses CLEANLY but carries no verify RUN
// tail.
//
// Returning ("") there is the defect — writeGateEvidence's named-absence blocks
// are gated on a NON-EMPTY VerifyEvidenceUnavailableReason, so an empty reason
// renders NO verify section whatsoever and the round is back to the silent
// omission this change exists to end.
//
// THREE verify states, asserted as three, because collapsing them is itself a
// defect (#3042 fix-up pass 2):
//
//   - no run AND no summary -> no_verify_runs_in_gate_evidence, and the
//     NOT-ATTACHED block that declares compile/test state UNVERIFIED;
//   - no run but a summary IS present -> no_verify_run_tail_in_gate_evidence,
//     the summary RENDERED, a narrower tail-only note, and specifically NOT the
//     UNVERIFIED wording — asserting UNVERIFIED over a real passing summary
//     would be false and would teach the reviewer to distrust it;
//   - a populated run tail -> the empty reason and neither block (covered by
//     TestResolveStageGateEvidence_FoldedExtractFailureStillReturnsEvidence).
//
// The counterfactual-only case additionally asserts the counterfactual ROW
// still renders. That is the whole point of returning `out` rather than nil on
// this branch: the non-verify evidence is real and must reach the reviewer. A
// future change that returned nil here would keep every other assertion in this
// test green while silently discarding the payload.
func TestResolveStageGateEvidence_ParsedButNoVerifyRuns(t *testing.T) {
	const unverifiedBlock = "Verify runs (committed-tree gate): NOT ATTACHED TO THIS ROUND"
	const tailOnlyNote = "Verify run output tail (committed-tree gate): NOT ATTACHED TO THIS ROUND"
	for _, tc := range []struct {
		name       string
		gateJSON   string
		wantReason string
		wantIn     []string
		wantNotIn  []string
	}{
		{
			name: "counterfactual-only",
			gateJSON: `{"fixup_counterfactuals":[{"control_path":"backend/internal/server/prompt.go",` +
				`"observed":"red","restored":true}]}`,
			wantReason: "no_verify_runs_in_gate_evidence",
			wantIn: []string{
				unverifiedBlock,
				"`no_verify_runs_in_gate_evidence`",
				// The non-verify half of the payload MUST survive the branch.
				"- backend/internal/server/prompt.go — observed: red, restored: yes",
			},
			wantNotIn: []string{tailOnlyNote},
		},
		{
			name:       "scope-facts-only",
			gateJSON:   `{"scope_facts":{"declared_files":2}}`,
			wantReason: "no_verify_runs_in_gate_evidence",
			wantIn: []string{
				unverifiedBlock,
				"`no_verify_runs_in_gate_evidence`",
				"- declared scope.files: 2",
			},
			wantNotIn: []string{tailOnlyNote},
		},
		{
			// The state gpt named: a summary but no per-run tail. It must NOT
			// take the UNVERIFIED block — the summary is real evidence.
			name: "summary-only",
			gateJSON: `{"verify_summary":{"outcome":"passed","iterations":1,"max_iterations":3,` +
				`"detail":"SUMMARY_ONLY_DETAIL_SENTINEL"}}`,
			wantReason: "no_verify_run_tail_in_gate_evidence",
			wantIn: []string{
				tailOnlyNote,
				"`no_verify_run_tail_in_gate_evidence`",
				// The summary line still renders; its detail moved into an
				// UNTRUSTED VERIFY OUTPUT envelope (#3192).
				"Verify summary: outcome=passed (iterations 1/3)\n",
				"<<<BEGIN UNTRUSTED VERIFY OUTPUT>>>\nSUMMARY_ONLY_DETAIL_SENTINEL\n<<<END UNTRUSTED VERIFY OUTPUT>>>",
				"IS committed-tree evidence and STANDS",
			},
			wantNotIn: []string{
				// The UNVERIFIED claim must never be asserted over a summary.
				unverifiedBlock,
				"Compile/test state is UNVERIFIED for this head",
				"`no_verify_runs_in_gate_evidence`",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			s := resolverStageGateEvidenceServer(t, runID, stageID, makeRedactedGateEvidenceBundle(t, tc.gateJSON))
			ev, reason := s.resolveStageGateEvidence(context.Background(), runID, stageID)
			if ev == nil {
				t.Fatal("evidence = nil, want the parsed evidence still returned (its non-verify content is real)")
			}
			if reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", reason, tc.wantReason)
			}
			if ev.VerifyEvidenceUnavailableReason != tc.wantReason {
				t.Errorf("VerifyEvidenceUnavailableReason = %q, want it STAMPED on the returned evidence as %q — "+
					"the caller only allocates a reason-carrying evidence when this one is nil",
					ev.VerifyEvidenceUnavailableReason, tc.wantReason)
			}
			// The point of the reason is what the reviewer SEES: render it.
			out, berr := prompt.Build("implement_review", prompt.Trigger{GateEvidence: ev})
			if berr != nil {
				t.Fatal(berr)
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(out, want) {
					t.Errorf("rendered prompt is missing %q:\n%s", want, out)
				}
			}
			for _, notWant := range tc.wantNotIn {
				if strings.Contains(out, notWant) {
					t.Errorf("rendered prompt carries %q, which this state must NOT claim:\n%s", notWant, out)
				}
			}
		})
	}
}

// TestResolveStageGateEvidence_FoldedExtractFailureStillReturnsEvidence covers
// the ExtractScopeAmendmentsFolded-failure branch: the fold record is a
// review-presentation reconciliation (#1317) and its failure must SUBTRACT
// nothing — the evidence still comes back, with an EMPTY reason, so the verify
// tail renders normally. A branch that propagated the fold error as a degrade
// would strip a perfectly good verify tail off the round.
func TestResolveStageGateEvidence_FoldedExtractFailureStillReturnsEvidence(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s := resolverStageGateEvidenceServer(t, runID, stageID, makeRedactedGateEvidenceBundleWithPolicy(t,
		`{"verify_runs":[{"command":"scripts/test verify","exit_code":0,"outcome":"passed",`+
			`"output_tail":"FOLD_BRANCH_TAIL_SENTINEL"}]}`,
		// `check` is typed as a string in the payload struct, so a number makes
		// ExtractScopeAmendmentsFolded fail to unmarshal while the bundle itself
		// and its gate_evidence event stay perfectly well-formed.
		`{"check":42}`))
	// The branch's ONLY observable besides the (unchanged) return values is its
	// WARN, so capture it: without this the case would pass identically against a
	// bundle whose fold extract SUCCEEDED, and would not pin the branch at all.
	var logBuf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ev, reason := s.resolveStageGateEvidence(context.Background(), runID, stageID)
	if !strings.Contains(logBuf.String(), "extract scope amendments folded for stage gate evidence failed") {
		t.Fatalf("the fold-extract failure branch was not entered — the fixture no longer discriminates; log: %s",
			logBuf.String())
	}
	if reason != "" {
		t.Fatalf("reason = %q, want EMPTY — a fold-extract failure subtracts nothing", reason)
	}
	if ev == nil || len(ev.VerifyRuns) != 1 || ev.VerifyRuns[0].OutputTail != "FOLD_BRANCH_TAIL_SENTINEL" {
		t.Fatalf("evidence = %+v, want the bundle's verify run to survive the fold-extract failure", ev)
	}
	if ev.VerifyEvidenceUnavailableReason != "" {
		t.Errorf("VerifyEvidenceUnavailableReason = %q, want empty on a populated verify tail",
			ev.VerifyEvidenceUnavailableReason)
	}
}

// makeIntegrationCommitEntry renders an integration_commit_recorded audit entry
// at the given SEQUENCE — the incremental fan-in record the orchestrator writes
// on the DECOMPOSED PARENT's own chain as each "Integrate slice N" merge commit
// is created (#1806). Sequence, not timestamp, is the ordering key the #3091
// consolidated fallback reads.
func makeIntegrationCommitEntry(runID uuid.UUID, seq int64, mergeSHA string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{"merge_sha": mergeSHA})
	rid := runID
	return &audit.Entry{ID: uuid.New(), Category: "integration_commit_recorded", RunID: &rid,
		Sequence: seq, Timestamp: time.Now().UTC(), Payload: payload}
}

// TestResolveAcceptanceExpectedHeadSHA_ConsolidatedFanIn is the #3091 done-means
// (a): a DECOMPOSED PARENT's own chain carries NO reported-head entry — each
// child's child_pushed/fixup_pushed lands on the CHILD's chain and the
// consolidated PR is opened with a pull_request_url-only payload — so the head
// must resolve from the parent's OWN incremental fan-in ledger. Two ascending
// integration entries are seeded and the NEWEST merge_sha (the consolidated
// branch tip) must win; that ordering assertion is what makes the fixture
// discriminating rather than incidentally correct.
func TestResolveAcceptanceExpectedHeadSHA_ConsolidatedFanIn(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const olderMerge = "1111111aaaabbbbccccddddeeeeffff000011112"
	const newestMerge = "2222222aaaabbbbccccddddeeeeffff000022223"
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
		runID: {
			makeIntegrationCommitEntry(runID, 7, olderMerge),
			makeIntegrationCommitEntry(runID, 12, newestMerge),
		},
	}}})
	if got := s.resolveAcceptanceExpectedHeadSHA(context.Background(), runID, stageID); got != newestMerge {
		t.Errorf("= %q, want the NEWEST fan-in merge %q (the consolidated branch tip)", got, newestMerge)
	}
}

// TestResolveAcceptanceExpectedHeadSHA_ReportedHeadWins pins that a NEWER
// reported head wins: a run carrying BOTH a reported head at sequence 100 and
// an integration entry at sequence 99 resolves the REPORTED head. Since #4874
// the seed is the newest by chain sequence across both sets, so the inverse —
// a late integration row newer than a reported head wins — is pinned by
// TestGetStagePrompt_Acceptance_LateIntegrationBeatsOlderReportedHead.
func TestResolveAcceptanceExpectedHeadSHA_ReportedHeadWins(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const reported = "abc1234def567890abc1234def567890abc12345"
	const merge = "2222222aaaabbbbccccddddeeeeffff000022223"
	reportedRow := makeReportedHeadEntry(runID, stageID, "pull_request_opened", reported, time.Now().UTC())
	reportedRow.Sequence = 100
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
		runID: {
			reportedRow,
			makeIntegrationCommitEntry(runID, 99, merge),
		},
	}}})
	if got := s.resolveAcceptanceExpectedHeadSHA(context.Background(), runID, stageID); got != reported {
		t.Errorf("= %q, want the NEWER reported head %q", got, reported)
	}
}

// TestResolveConsolidatedFanInHeadSHA_DegradeBranches covers each named
// ("", false) branch of the resolver: an unconfigured AuditRepo, a read error,
// an empty ledger, an entry whose merge_sha is empty, and an entry whose payload
// does not decode. Each must degrade rather than answer a wrong head.
func TestResolveConsolidatedFanInHeadSHA_DegradeBranches(t *testing.T) {
	runID := uuid.New()
	emptyPayload := func(seq int64, raw string) *audit.Entry {
		rid := runID
		return &audit.Entry{ID: uuid.New(), Category: "integration_commit_recorded", RunID: &rid,
			Sequence: seq, Timestamp: time.Now().UTC(), Payload: []byte(raw)}
	}
	cases := []struct {
		name string
		srv  *Server
	}{
		{"nil AuditRepo", New(Config{Addr: "127.0.0.1:0"})},
		{"read error", New(Config{Addr: "127.0.0.1:0",
			AuditRepo: &feedbackAuditRepo{listErr: errors.New("audit store unavailable")}})},
		{"empty ledger", New(Config{Addr: "127.0.0.1:0",
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{}}})},
		{"empty merge_sha", New(Config{Addr: "127.0.0.1:0",
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				runID: {emptyPayload(3, `{"merge_sha":""}`)}}}})},
		{"undecodable payload", New(Config{Addr: "127.0.0.1:0",
			AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
				runID: {emptyPayload(3, `not json`)}}}})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if sha, ok := tc.srv.resolveConsolidatedFanInHeadSHA(context.Background(), runID, 0, false); ok || sha != "" {
				t.Errorf("= (%q, %v), want (\"\", false)", sha, ok)
			}
			// The acceptance resolver inherits the degrade.
			if got := tc.srv.resolveAcceptanceExpectedHeadSHA(context.Background(), runID, uuid.New()); got != "" {
				t.Errorf("resolveAcceptanceExpectedHeadSHA = %q, want empty", got)
			}
		})
	}
}

// TestResolveConsolidatedFanInHeadSHA_Bounded pins the dispatch-anchor
// semantics acceptanceValidatedHeadSHA relies on: with bounded=true only
// entries at-or-before maxSeq are candidates, so a fan-in merge recorded AFTER
// the acceptance dispatch cannot re-bind the verdict to an unvalidated tree.
func TestResolveConsolidatedFanInHeadSHA_Bounded(t *testing.T) {
	runID := uuid.New()
	const atAnchor = "1111111aaaabbbbccccddddeeeeffff000011112"
	const postAnchor = "2222222aaaabbbbccccddddeeeeffff000022223"
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
		runID: {
			makeIntegrationCommitEntry(runID, 5, atAnchor),
			makeIntegrationCommitEntry(runID, 50, postAnchor),
		},
	}}})
	if sha, ok := s.resolveConsolidatedFanInHeadSHA(context.Background(), runID, 10, true); !ok || sha != atAnchor {
		t.Errorf("bounded = (%q, %v), want (%q, true) — a post-anchor merge must be excluded", sha, ok, atAnchor)
	}
	if sha, ok := s.resolveConsolidatedFanInHeadSHA(context.Background(), runID, 10, false); !ok || sha != postAnchor {
		t.Errorf("unbounded = (%q, %v), want (%q, true)", sha, ok, postAnchor)
	}
	// Every entry above the bound -> no candidate at all.
	if sha, ok := s.resolveConsolidatedFanInHeadSHA(context.Background(), runID, 1, true); ok || sha != "" {
		t.Errorf("bound below every entry = (%q, %v), want (\"\", false)", sha, ok)
	}
}

// TestResolveAcceptanceExpectedHeadSHAWalkingParents_AncestorConsolidatedHead is
// (d): the parent walk applies the SAME chain-then-consolidated resolution to
// each ancestor, so a child whose ancestor is a decomposed parent resolves the
// ancestor's consolidated fan-in head instead of shipping "".
func TestResolveAcceptanceExpectedHeadSHAWalkingParents_AncestorConsolidatedHead(t *testing.T) {
	parent, childID, stageID := uuid.New(), uuid.New(), uuid.New()
	const merge = "3333333aaaabbbbccccddddeeeeffff000033334"
	rr := newPromptRunRepo()
	rr.getRuns[parent] = &run.Run{ID: parent}
	child := &run.Run{ID: childID, ParentRunID: &parent}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
			parent: {makeIntegrationCommitEntry(parent, 4, merge)},
		}}})
	if got := s.resolveAcceptanceExpectedHeadSHAWalkingParents(context.Background(), child, stageID); got != merge {
		t.Errorf("= %q, want the ancestor's consolidated fan-in head %q", got, merge)
	}
}

// TestResolveFixupExpectedHeadSHA_UnaffectedByIntegrationEntry is (e): the
// #3091 fallback is wired into the ACCEPTANCE resolvers only. A run carrying
// ONLY an integration_commit_recorded entry still resolves "" for the fix-up
// expectation, so the fix-up dispatch path is byte-identical to before.
func TestResolveFixupExpectedHeadSHA_UnaffectedByIntegrationEntry(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const merge = "4444444aaaabbbbccccddddeeeeffff000044445"
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{
		runID: {makeIntegrationCommitEntry(runID, 8, merge)},
	}}})
	if got := s.resolveFixupExpectedHeadSHA(context.Background(), runID, stageID); got != "" {
		t.Errorf("resolveFixupExpectedHeadSHA = %q, want empty — the fan-in fallback is acceptance-only", got)
	}
	// Same ledger, acceptance resolver -> the fallback DOES fire. Without this
	// discriminator the assertion above would pass on a broken fallback too.
	if got := s.resolveAcceptanceExpectedHeadSHA(context.Background(), runID, stageID); got != merge {
		t.Errorf("resolveAcceptanceExpectedHeadSHA = %q, want %q (fixture sanity)", got, merge)
	}
}

// TestPromptRender_NonGrooming_ByteIdenticalWithInertSeam is E54.12 / #2804's
// criterion 4 (operator condition 4): with NO document seam wired — the
// production default today — a non-grooming preview renders exactly what
// prompt.Build renders with an EMPTY injected set and NO grooming context. The
// convergence added an inert path, not a rendering change.
//
// The golden is CAPTURED FROM prompt.Build, not hand-written: the test
// constructs the trigger the handler builds for this fixture and calls
// prompt.Build itself, so a rendering change on either side is caught rather
// than baked into a literal that the next copy-edit silently invalidates.
// InjectedDocuments and Grooming are left at their zero values on the golden —
// the two fields the preview handler now populates — so any non-inert
// contribution from them fails this test.
func TestPromptRender_NonGrooming_ByteIdenticalWithInertSeam(t *testing.T) {
	for _, stageType := range []run.StageType{run.StageTypePlan, run.StageTypeImplement} {
		t.Run(string(stageType), func(t *testing.T) {
			s, rr, _, _ := newPromptServer(t)
			// No DocumentDeclarations, no DocumentResolver: the inert seam.
			if s.cfg.DocumentDeclarations != nil || s.cfg.DocumentResolver != nil {
				t.Fatal("fixture is not the inert-seam deployment")
			}
			runID, stageID := uuid.New(), uuid.New()
			rr.getRuns[runID] = &run.Run{
				ID: runID, Repo: "o/r", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI,
				RequiresCharter: chFalse(),
			}
			rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID, Type: stageType}
			rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {rr.getStages[stageID]}}

			w := promptRenderRequest(t, s, stageID)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v\n%s", err, w.Body.String())
			}

			golden := prompt.Trigger{
				Source:                string(run.TriggerCLI),
				Repo:                  "o/r",
				PlanStageTimeout:      15 * time.Minute,
				ImplementStageTimeout: 15 * time.Minute,
				// InjectedDocuments and Grooming stay at their zero values:
				// this IS the empty-injected-set golden.
			}
			if stageType == run.StageTypeImplement {
				golden.ImplementRunID = runID.String()
				golden.ImplementStageID = stageID.String()
			} else {
				// #4067: both plan-prompt handlers thread the plan stage's own
				// run/stage ids, so the golden renders the same keyed
				// /tmp/fishhawk-plan-<run>-<stage>.json the preview does.
				golden.PlanRunID = runID.String()
				golden.PlanStageID = stageID.String()
				golden.SurfaceCouplingPatterns = surfaceCouplingPatternsForPrompt()
				// #3437: both plan-prompt handlers thread the generated-surface
				// derivative map identically. Restoration stays nil — no refusal
				// recorded in this inert-seam fixture.
				golden.GeneratedSurfaceRelations = generatedSurfaceRelationsForPrompt()
			}
			want, err := prompt.Build(string(stageType), golden)
			if err != nil {
				t.Fatalf("prompt.Build golden: %v", err)
			}
			if resp.Prompt != want {
				t.Errorf("inert-seam %s preview diverges from the empty-injected-set prompt.Build golden "+
					"(got %d bytes, want %d)\n--- got ---\n%s\n--- want ---\n%s",
					stageType, len(resp.Prompt), len(want), resp.Prompt, want)
			}
		})
	}
}

// TestPromptBuildError_Mapping is the direct unit on writePromptBuildError, the
// ONE prompt.Build error mapping both prompt handlers now share (E54.12 /
// #2804). Extracting it is what makes the ErrCharterNotInjected branch testable
// at all: through either handler it is UNREACHABLE (assertCharterInjected
// refuses on the same condition first), and before the extraction it existed as
// two unreachable copies with only one of them carrying the charter branch.
//
// Counterfactual: delete the ErrCharterNotInjected branch and the middle row
// goes RED — it falls through to 500 internal_error with no reason.
func TestPromptBuildError_Mapping(t *testing.T) {
	rows := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantReason string
	}{
		{"unsupported stage", prompt.ErrUnsupportedStage, http.StatusNotImplemented, "unsupported_stage_type", ""},
		{"charter not injected", prompt.ErrCharterNotInjected, http.StatusInternalServerError,
			"document_injection_failed", reasonCharterNotInjected},
		{"anything else", errors.New("boom"), http.StatusInternalServerError, "internal_error", ""},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Addr: "127.0.0.1:0"})
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/v0/stages/x/prompt", nil)
			s.writePromptBuildError(w, r, "plan", fmt.Errorf("wrapped: %w", tc.err))

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.wantStatus, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v\n%s", err, w.Body.String())
			}
			env, _ := body["error"].(map[string]any)
			if env == nil {
				t.Fatalf("no error envelope: %s", w.Body.String())
			}
			if code, _ := env["code"].(string); code != tc.wantCode {
				t.Errorf("error.code = %q, want %q\n%s", code, tc.wantCode, w.Body.String())
			}
			reason := ""
			if details, ok := env["details"].(map[string]any); ok {
				reason, _ = details["reason"].(string)
			}
			if reason != tc.wantReason {
				t.Errorf("error.details.reason = %q, want %q\n%s", reason, tc.wantReason, w.Body.String())
			}
		})
	}
}

// TestWritePromptBuildError_CommsRubricEmptyIs422 pins the prompt-layer
// backstop's mapping (#4014): prompt.ErrCommsRubricEmpty is the same 422
// comms_charter_refused the comms gather writes, with reason
// charter_rubric_unconforming and no charter_path — never a 500.
//
// Counterfactual: delete the ErrCommsRubricEmpty branch and this goes RED — it
// falls through to 500 internal_error.
func TestWritePromptBuildError_CommsRubricEmptyIs422(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/v0/stages/x/prompt", nil)
	s.writePromptBuildError(w, r, "plan", fmt.Errorf("wrapped: %w", prompt.ErrCommsRubricEmpty))

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v\n%s", err, w.Body.String())
	}
	if body.Error.Code != "comms_charter_refused" || body.Error.Details["reason"] != commsRefusalCharterRubricUnconforms {
		t.Fatalf("error = %s %v, want comms_charter_refused reason %s", body.Error.Code, body.Error.Details, commsRefusalCharterRubricUnconforms)
	}
	if _, ok := body.Error.Details["charter_path"]; ok || len(body.Error.Details) != 1 {
		t.Fatalf("details = %v, want only the reason", body.Error.Details)
	}
}

// --- conflict-resolution instruction (E64.62 / #3202) ---

func conflictTriggerEntry(runID, stageID uuid.UUID, seq int64, branch, baseRef, head string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"branch": branch, "base_ref": baseRef, "expected_head_sha": head, "pass": 1,
		"prior_state": "succeeded",
	})
	sid := stageID
	rid := runID
	return &audit.Entry{
		Sequence: seq, RunID: &rid, StageID: &sid,
		Category: CategoryStageConflictResolutionTriggered, Payload: payload,
	}
}

func conflictFailedEntry(runID, stageID uuid.UUID, seq int64) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{"stage_id": stageID.String(), "reason": "conflict_resolution_residual_marker"})
	sid := stageID
	rid := runID
	return &audit.Entry{
		Sequence: seq, RunID: &rid, StageID: &sid,
		Category: CategoryStageConflictResolutionFailed, Payload: payload,
	}
}

// promptWithConflictEntries drives the real /prompt handler for an implement
// stage whose run carries the given audit entries, and returns the decoded
// response.
func promptWithConflictEntries(t *testing.T, entries func(runID, stageID uuid.UUID) []*audit.Entry) promptResponse {
	t.Helper()
	return promptWithConflictEntriesAt(t, false, entries)
}

// promptWithConflictEntriesAt serves the implement prompt through the signed
// runner path (render false) or the SPA render path (render true), so a test
// can pin a field at BOTH serve sites (#4795 conflict_resolution_summary).
func promptWithConflictEntriesAt(t *testing.T, render bool, entries func(runID, stageID uuid.UUID) []*audit.Entry) promptResponse {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	runID := uuid.New()
	implStageID := uuid.New()
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}

	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: entries(runID, implStageID)}},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	var w *httptest.ResponseRecorder
	if render {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/prompt-render", implStageID), nil)
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
	} else {
		w = promptRequest(t, s, runID, implStageID, priv, "")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp
}

// TestGetStagePrompt_ServesConflictResolutionSummaryCapability pins the #4795
// capability advert at BOTH serve sites (the signed runner path and the SPA
// render path): conflict_resolution_summary is true on a conflict-resolution
// prompt and ABSENT from an ordinary implement prompt, so a runner never runs
// the remerge-diff summary step against a backend that cannot take it.
func TestGetStagePrompt_ServesConflictResolutionSummaryCapability(t *testing.T) {
	for _, tc := range []struct {
		name   string
		render bool
	}{{"signed runner path", false}, {"render path", true}} {
		t.Run(tc.name, func(t *testing.T) {
			resp := promptWithConflictEntriesAt(t, tc.render, func(runID, stageID uuid.UUID) []*audit.Entry {
				return []*audit.Entry{conflictTriggerEntry(runID, stageID, 1, "fishhawk/run-1", "main", "head1")}
			})
			if !resp.ConflictResolution {
				t.Fatal("conflict_resolution = false, want true for a stage with a live trigger")
			}
			if !resp.ConflictResolutionSummary {
				t.Error("conflict_resolution_summary = false on a conflict-resolution prompt, want true")
			}
		})
		t.Run(tc.name+"/ordinary implement prompt omits the key", func(t *testing.T) {
			rr := newPromptRunRepo()
			sf := newSigningFake()
			runID, stageID := uuid.New(), uuid.New()
			rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {{ID: stageID, RunID: runID, Type: run.StageTypeImplement}}}
			rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
			rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
			priv, _ := sf.issue(t, runID)
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: newFakeArtifactRepo(),
				AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{}}})
			s.promptIssueGetterOverride = &stubIssueGetter{}
			var w *httptest.ResponseRecorder
			if tc.render {
				w = httptest.NewRecorder()
				s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/prompt-render", stageID), nil))
			} else {
				w = promptRequest(t, s, runID, stageID, priv, "")
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), `"conflict_resolution_summary"`) {
				t.Errorf("ordinary implement prompt carries conflict_resolution_summary:\n%.400s", w.Body.String())
			}
		})
	}
}

// TestGetStagePrompt_ServesConflictResolutionInstruction is the cross-boundary
// serve assertion: the four conflict_resolution wire fields must be served FROM
// THE TRIGGER PAYLOAD. A tag or resolver drift silently DISABLES the pass — the
// runner decodes false, takes the ordinary implement path, and nothing reports
// that the pass never ran.
func TestGetStagePrompt_ServesConflictResolutionInstruction(t *testing.T) {
	resp := promptWithConflictEntries(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{conflictTriggerEntry(runID, stageID, 1, "fishhawk/run-1", "release/1.2", "head1")}
	})
	if !resp.ConflictResolution {
		t.Fatal("conflict_resolution = false, want true for a stage with a live trigger")
	}
	if resp.ConflictResolutionBranch != "fishhawk/run-1" {
		t.Errorf("branch = %q", resp.ConflictResolutionBranch)
	}
	if resp.ConflictResolutionBaseRef != "release/1.2" {
		t.Errorf("base_ref = %q", resp.ConflictResolutionBaseRef)
	}
	if resp.ConflictResolutionExpectedHeadSHA != "head1" {
		t.Errorf("expected_head_sha = %q", resp.ConflictResolutionExpectedHeadSHA)
	}
}

// TestGetStagePrompt_ConsumedConflictTriggerIsNotServed is the end-to-end
// consumption assertion: after a refused pass, an ordinary later fix-up on the
// same stage must be served conflict_resolution=false. Round 1's omission of
// the failed-entry comparison hijacked that fix-up into a conflict-resolution
// pass against a repository that was not mid-merge.
func TestGetStagePrompt_ConsumedConflictTriggerIsNotServed(t *testing.T) {
	resp := promptWithConflictEntries(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			conflictTriggerEntry(runID, stageID, 1, "fishhawk/run-1", "main", "head1"),
			conflictFailedEntry(runID, stageID, 2),
		}
	})
	if resp.ConflictResolution {
		t.Fatalf("consumed trigger served: branch=%q head=%q",
			resp.ConflictResolutionBranch, resp.ConflictResolutionExpectedHeadSHA)
	}
	if resp.ConflictResolutionBranch != "" || resp.ConflictResolutionBaseRef != "" ||
		resp.ConflictResolutionExpectedHeadSHA != "" {
		t.Errorf("stale anchors served alongside conflict_resolution=false: %+v", resp)
	}
}

// conflictPushedEntry builds the terminal SUCCESS marker
// succeedConflictResolutionPushStage writes, under the SAME exported constant
// that handler uses.
func conflictPushedEntry(runID, stageID uuid.UUID, seq int64, head string) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{
		"run_id": runID.String(), "stage_id": stageID.String(),
		"branch": "fishhawk/run-1", "head_sha": head, "base_sha": "pre", "files_changed_count": 2,
	})
	sid := stageID
	rid := runID
	return &audit.Entry{
		Sequence: seq, RunID: &rid, StageID: &sid,
		Category: CategoryConflictResolutionPushed, Payload: payload,
	}
}

// TestGetStagePrompt_SucceededPassConsumesTriggerForLaterFixup is the ROUND-3
// successful-pass-then-ordinary-fix-up regression, driven through the REAL
// /prompt handler. Round 2 keyed consumption on the failure entry alone, so
// after a pass that SUCCEEDED the next ordinary fix-up dispatch on the same
// implement stage was still served conflict_resolution=true — with anchors
// naming a merge already committed and pushed, against a repository that is not
// mid-merge. It is the same hijack the failure comparison closes, reached
// through the HAPPY path, which is why no failure-side test could catch it.
func TestGetStagePrompt_SucceededPassConsumesTriggerForLaterFixup(t *testing.T) {
	resp := promptWithConflictEntries(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			conflictTriggerEntry(runID, stageID, 1, "fishhawk/run-1", "main", "head1"),
			conflictPushedEntry(runID, stageID, 2, "merge-sha"),
		}
	})
	if resp.ConflictResolution {
		t.Fatalf("trigger served after a SUCCESSFUL pass: branch=%q head=%q",
			resp.ConflictResolutionBranch, resp.ConflictResolutionExpectedHeadSHA)
	}
	if resp.ConflictResolutionBranch != "" || resp.ConflictResolutionBaseRef != "" ||
		resp.ConflictResolutionExpectedHeadSHA != "" {
		t.Errorf("stale anchors served alongside conflict_resolution=false: %+v", resp)
	}
}

// TestGetStagePrompt_TriggerAfterASucceededPassIsStillServed is the other side:
// a trigger NEWER than the push is live, so consumption cannot be implemented
// as "any conflict_resolution_pushed entry kills every trigger".
func TestGetStagePrompt_TriggerAfterASucceededPassIsStillServed(t *testing.T) {
	resp := promptWithConflictEntries(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			conflictTriggerEntry(runID, stageID, 1, "fishhawk/run-1", "main", "old"),
			conflictPushedEntry(runID, stageID, 2, "merge-sha"),
			conflictTriggerEntry(runID, stageID, 3, "fishhawk/run-1", "main", "new"),
		}
	})
	if !resp.ConflictResolution || resp.ConflictResolutionExpectedHeadSHA != "new" {
		t.Fatalf("newer trigger not served: %+v", resp)
	}
}

// TestGetStagePrompt_NoConflictTriggerServesNothing pins the byte-identical
// default for an ordinary implement dispatch.
func TestGetStagePrompt_NoConflictTriggerServesNothing(t *testing.T) {
	resp := promptWithConflictEntries(t, func(uuid.UUID, uuid.UUID) []*audit.Entry { return nil })
	if resp.ConflictResolution || resp.ConflictResolutionBranch != "" {
		t.Fatalf("ordinary dispatch served a pass: %+v", resp)
	}
}

// TestPromptResponse_AcceptanceReplayFieldsServedOnlyOnAcceptanceStage (E72.4 /
// #3328): an acceptance-stage prompt carries the run branch + PR 742 from the
// seeded pull_request_opened ledger entry, the effective criteria with
// drivable flags, and the FULL approved retire_scenario entries (reason
// intact, pr filled from the ledger); the PR number is 0 and the entries are
// absent when nothing is recorded; and none of the four fields is served on a
// plan stage.
func TestPromptResponse_AcceptanceReplayFieldsServedOnlyOnAcceptanceStage(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	au := s.cfg.AuditRepo.(*auditFake)
	seedHeadEntry(au, runID, nil, "pull_request_opened", 1, map[string]any{
		"head_sha": "prhead", "branch": "fishhawk/run-x/stage-y", "pr_number": 742})
	au.seeded[len(au.seeded)-1].Timestamp = time.Now()
	planStageID := s.cfg.RunRepo.(*promptRunRepo).stagesByRunID[runID][0].ID
	seedHeadEntry(au, runID, &planStageID, "approval_submitted", 2, map[string]any{
		"stage_id": planStageID.String(), "decision": "approve",
		"retired_scenarios": []retiredScenarioEntry{{ID: "scenario:issue-101/crit-b", Reason: "behaviour replaced", RunID: runID.String(), PR: 0, RetiredAt: "2026-09-12T00:00:00Z"}},
	})

	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.AcceptanceRunBranch != "fishhawk/run-x/stage-y" || resp.AcceptancePullRequestNumber != 742 {
		t.Errorf("run branch/PR = %q/%d, want fishhawk/run-x/stage-y/742", resp.AcceptanceRunBranch, resp.AcceptancePullRequestNumber)
	}
	// acceptance_issue_number (scope amendment 604519dc) is the TRIGGER issue
	// (1534 here), asserted as a value distinct from the PR number so an
	// implementation reaching for the PR where the issue belongs fails.
	if resp.AcceptanceIssueNumber != 1534 || resp.AcceptanceIssueNumber == resp.AcceptancePullRequestNumber ||
		!strings.Contains(w.Body.String(), `"acceptance_issue_number":1534`) {
		t.Errorf("acceptance_issue_number = %d, want the trigger issue 1534 (distinct from PR 742):\n%s", resp.AcceptanceIssueNumber, w.Body.String())
	}
	if len(resp.AcceptanceCriteria) != 2 || resp.AcceptanceCriteria[0].ID != "ac-create" || !resp.AcceptanceCriteria[0].Drivable {
		t.Errorf("AcceptanceCriteria = %+v, want the two plan criteria, drivable", resp.AcceptanceCriteria)
	}
	if len(resp.AcceptanceRetiredScenarios) != 1 {
		t.Fatalf("AcceptanceRetiredScenarios = %+v, want one entry", resp.AcceptanceRetiredScenarios)
	}
	if e := resp.AcceptanceRetiredScenarios[0]; e.Reason != "behaviour replaced" || e.PR != 742 || e.ID != "scenario:issue-101/crit-b" {
		t.Errorf("retired entry = %+v, want reason intact and pr filled from the ledger (742)", e)
	}
	for _, tag := range []string{`"acceptance_run_branch":"fishhawk/run-x/stage-y"`, `"acceptance_pull_request_number":742`, `"acceptance_retired_scenarios":[{"id":"scenario:issue-101/crit-b","reason":"behaviour replaced"`, `"drivable":true`} {
		if !strings.Contains(w.Body.String(), tag) {
			t.Errorf("response missing wire tag %s:\n%s", tag, w.Body.String())
		}
	}
	// A healthy read never mints the #3396 approval_chain_unreadable row.
	for _, p := range au.appended {
		if p.Category == CategoryAcceptanceScenarioRetirementDropped {
			t.Errorf("healthy fetch appended a drop row: %s", p.Payload)
		}
	}

	t.Run("no ledger entries", func(t *testing.T) {
		s2, runID2, acc2, priv2, _ := newAcceptancePromptServer(t)
		w := promptRequest(t, s2, runID2, acc2, priv2, "")
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.AcceptancePullRequestNumber != 0 || resp.AcceptanceRunBranch != "" || len(resp.AcceptanceRetiredScenarios) != 0 {
			t.Errorf("want pr 0 / empty branch / no retirements, got %d %q %+v", resp.AcceptancePullRequestNumber, resp.AcceptanceRunBranch, resp.AcceptanceRetiredScenarios)
		}
		for _, tag := range []string{`acceptance_pull_request_number`, `acceptance_run_branch`, `acceptance_retired_scenarios`} {
			if strings.Contains(w.Body.String(), tag) {
				t.Errorf("empty field %s must be omitted", tag)
			}
		}
	})
	t.Run("plan stage omits every field", func(t *testing.T) {
		w := promptRequest(t, s, runID, planStageID, priv, "")
		for _, tag := range []string{`acceptance_pull_request_number`, `acceptance_run_branch`, `acceptance_retired_scenarios`, `"acceptance_criteria":`} {
			if strings.Contains(w.Body.String(), tag) {
				t.Errorf("plan stage served %s", tag)
			}
		}
	})
}

// TestPromptResponse_AcceptanceReplay_DegradedChainReadRecordsDrop (#3396):
// ONLY the approval_submitted read fails (the ledger read, the drop-category
// idempotency read and the append still work). The dispatch prompt path keeps
// the #2581 fail-open criteria direction, serves NO retirements, WARN-logs the
// named event acceptance_retirements_unserved, and mints exactly ONE
// acceptance_scenario_retirement_dropped row for the acceptance stage with
// reason approval_chain_unreadable and retired: [] — asserted through the
// run-audit REST response an operator reads (condition 1a), not only the
// fake's appended slice. A second fetch appends nothing (idempotent); the
// preview render never mints the row; an append failure is best-effort.
func TestPromptResponse_AcceptanceReplay_DegradedChainReadRecordsDrop(t *testing.T) {
	seed := func(t *testing.T) (*Server, uuid.UUID, uuid.UUID, ed25519.PrivateKey, *auditFake, *bytes.Buffer) {
		t.Helper()
		s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
		au := s.cfg.AuditRepo.(*auditFake)
		seedHeadEntry(au, runID, nil, "pull_request_opened", 1, map[string]any{
			"head_sha": "prhead", "branch": "fishhawk/run-x/stage-y", "pr_number": 742})
		au.seeded[len(au.seeded)-1].Timestamp = time.Now()
		planStageID := s.cfg.RunRepo.(*promptRunRepo).stagesByRunID[runID][0].ID
		seedHeadEntry(au, runID, &planStageID, "approval_submitted", 2, map[string]any{
			"stage_id": planStageID.String(), "decision": "approve",
			"retired_scenarios": []retiredScenarioEntry{{ID: "scenario:issue-101/crit-b", Reason: "behaviour replaced", RunID: runID.String(), PR: 0, RetiredAt: "2026-09-12T00:00:00Z"}},
		})
		au.listByCategoryErrCategory = "approval_submitted"
		var logBuf bytes.Buffer
		s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		return s, runID, acceptanceStageID, priv, au, &logBuf
	}
	dropRows := func(au *auditFake) []audit.ChainAppendParams {
		var out []audit.ChainAppendParams
		au.mu.Lock()
		defer au.mu.Unlock()
		for _, p := range au.appended {
			if p.Category == CategoryAcceptanceScenarioRetirementDropped {
				out = append(out, p)
			}
		}
		return out
	}

	s, runID, acceptanceStageID, priv, au, logBuf := seed(t)
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fail-open):\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.AcceptanceCriteria) != 2 || resp.AcceptanceCriteria[0].ID != "ac-create" {
		t.Errorf("AcceptanceCriteria = %+v, want the plan's two (fail-open direction unchanged)", resp.AcceptanceCriteria)
	}
	if len(resp.AcceptanceRetiredScenarios) != 0 || strings.Contains(w.Body.String(), "acceptance_retired_scenarios") {
		t.Errorf("no retirement may be served from a failed read:\n%s", w.Body.String())
	}
	rows := dropRows(au)
	if len(rows) != 1 {
		t.Fatalf("acceptance_scenario_retirement_dropped rows = %d, want exactly 1", len(rows))
	}
	if rows[0].StageID == nil || *rows[0].StageID != acceptanceStageID {
		t.Errorf("row stage = %v, want the acceptance stage %s", rows[0].StageID, acceptanceStageID)
	}
	// The observable an operator reads: GET /v0/runs/{id}/audit?category=….
	items := auditFeedItems(t, s, runID, CategoryAcceptanceScenarioRetirementDropped)
	if len(items) != 1 {
		t.Fatalf("run-audit items = %d, want 1", len(items))
	}
	var payload struct {
		Reason  string           `json:"reason"`
		Error   string           `json:"error"`
		Retired []map[string]any `json:"retired"`
		StageID string           `json:"stage_id"`
	}
	if err := json.Unmarshal(items[0].Payload, &payload); err != nil {
		t.Fatalf("decode payload: %v\n%s", err, items[0].Payload)
	}
	if payload.Reason != "approval_chain_unreadable" || payload.Error == "" || payload.StageID != acceptanceStageID.String() {
		t.Errorf("payload = %s, want reason approval_chain_unreadable + error + the acceptance stage", items[0].Payload)
	}
	if payload.Retired == nil || len(payload.Retired) != 0 || !strings.Contains(string(items[0].Payload), `"retired":[]`) {
		t.Errorf("retired must be an EMPTY LIST (not null): %s", items[0].Payload)
	}
	// Named WARN event, exactly once.
	if n := strings.Count(logBuf.String(), `"event":"acceptance_retirements_unserved"`); n != 1 {
		t.Errorf("acceptance_retirements_unserved log lines = %d, want 1:\n%s", n, logBuf.String())
	}
	// Idempotent per (stage, reason): a second fetch appends nothing.
	if w := promptRequest(t, s, runID, acceptanceStageID, priv, ""); w.Code != http.StatusOK {
		t.Fatalf("second fetch status = %d", w.Code)
	}
	if n := len(dropRows(au)); n != 1 {
		t.Errorf("rows after a second fetch = %d, want 1 (idempotent)", n)
	}

	t.Run("preview render mints no row", func(t *testing.T) {
		s, _, acceptanceStageID, _, au, logBuf := seed(t)
		w := promptRenderRequest(t, s, acceptanceStageID)
		if w.Code != http.StatusOK {
			t.Fatalf("render status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.AcceptanceCriteria) != 2 {
			t.Errorf("render must still fail open to the plan criteria, got %+v", resp.AcceptanceCriteria)
		}
		if n := len(dropRows(au)); n != 0 {
			t.Errorf("render appended %d drop rows, want 0", n)
		}
		if !strings.Contains(logBuf.String(), `"event":"acceptance_retirements_unserved"`) {
			t.Error("render must still WARN the named event")
		}
	})
	t.Run("append failure is best-effort", func(t *testing.T) {
		s, runID, acceptanceStageID, priv, au, logBuf := seed(t)
		au.appendErrCategory = CategoryAcceptanceScenarioRetirementDropped
		w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 despite the append failure:\n%s", w.Code, w.Body.String())
		}
		if n := len(dropRows(au)); n != 0 {
			t.Errorf("rows = %d, want 0", n)
		}
		if !strings.Contains(logBuf.String(), "append audit entry failed") {
			t.Errorf("append failure must be WARN-logged:\n%s", logBuf.String())
		}
	})
	t.Run("idempotency read failure still appends", func(t *testing.T) {
		s, runID, acceptanceStageID, priv, au, _ := seed(t)
		au.listByCategoryErr = errors.New("store down")
		if w := promptRequest(t, s, runID, acceptanceStageID, priv, ""); w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if n := len(dropRows(au)); n != 1 {
			t.Errorf("rows = %d, want 1 (list error is WARN + proceed)", n)
		}
	})
}

// reapSelfReportFixture reads the SHARED cross-module golden
// testdata/wire/reap_failure_self_report.json (#3598, operator condition 2):
// the exact body the runner's upload.ReportRunnerFailure emits. The runner's
// upload_test.go reads the SAME file, so the attempt token proven emitted here
// is the one proven sent there — one fixture, both directions. Fails closed on
// a read or decode error.
func reapSelfReportFixture(t *testing.T) (raw []byte, expectedAttempt string) {
	t.Helper()
	path := filepath.Join(repoRoot(t), "testdata", "wire", "reap_failure_self_report.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared reap self-report fixture %s: %v", path, err)
	}
	raw = bytes.TrimSpace(b)
	var body struct {
		ExpectedAttempt string `json:"expected_attempt"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.ExpectedAttempt == "" {
		t.Fatalf("decode shared reap self-report fixture: err=%v expected_attempt=%q", err, body.ExpectedAttempt)
	}
	return raw, body.ExpectedAttempt
}

// TestGetStagePrompt_EchoesStageAttemptToken pins the EMIT half of the #3598
// attempt anchor at BOTH prompt construction sites: a stage whose dispatched_at
// is stamped renders `stage_attempt` byte-identical to the expected_attempt the
// runner's shared golden sends back (operator condition 2), and a stage whose
// dispatched_at is nil OMITS the key entirely.
func TestGetStagePrompt_EchoesStageAttemptToken(t *testing.T) {
	_, fixtureAttempt := reapSelfReportFixture(t)
	dispatchedAt, err := time.Parse(time.RFC3339Nano, fixtureAttempt)
	if err != nil {
		t.Fatalf("fixture expected_attempt %q is not RFC3339Nano: %v", fixtureAttempt, err)
	}
	for _, tc := range []struct {
		name   string
		render bool
	}{{"prompt", false}, {"prompt-render", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, sf, _ := newPromptServer(t)
			runID, stageID := uuid.New(), uuid.New()
			priv, _ := sf.issue(t, runID)
			rr.runRow = &run.Run{ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI}
			at := dispatchedAt
			rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement, DispatchedAt: &at}
			var w *httptest.ResponseRecorder
			if tc.render {
				w = promptRenderRequest(t, s, stageID)
			} else {
				w = promptRequest(t, s, runID, stageID, priv, "")
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if want := `"stage_attempt":"` + fixtureAttempt + `"`; !strings.Contains(w.Body.String(), want) {
				t.Errorf("prompt envelope missing %s (must equal the shared golden's expected_attempt byte-for-byte):\n%s", want, w.Body.String())
			}
		})
	}

	t.Run("nil_dispatched_at_omits_key", func(t *testing.T) {
		s, rr, sf, _ := newPromptServer(t)
		runID, stageID := uuid.New(), uuid.New()
		priv, _ := sf.issue(t, runID)
		rr.runRow = &run.Run{ID: runID, Repo: "kuhlman-labs/example", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI}
		// Constructed ON PURPOSE with DispatchedAt nil: it stands for a legacy
		// pre-migration-0072 row that never carried a dispatched_at stamp.
		rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement, DispatchedAt: nil}
		w := promptRequest(t, s, runID, stageID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), `"stage_attempt"`) {
			t.Errorf("a nil dispatched_at must omit stage_attempt entirely:\n%s", w.Body.String())
		}
	})
}

// ---------------------------------------------------------------------------
// PUSH-FAILURE RESUME (E45.86 / #3621): the capability handshake, the separate
// checkpoint category, and the audited decline.
// ---------------------------------------------------------------------------

const checkpointVerifiedTree = "6666666666666666666666666666666666666666"

// pushCheckpointEntry is a push_resume_checkpoint audit entry — the SEPARATE
// category a push-kind checkpoint is recorded under. Its pull_request_failed
// sibling deliberately carries NO push_checkpoint, which is what makes the
// old resolver blind to it.
func pushCheckpointEntry(seq int64) *audit.Entry {
	return scopeDecisionEntryPayload(uuid.Nil, CategoryPushResumeCheckpoint, seq, `{
		"resume_kind":"push",
		"push_checkpoint":{"branch":"`+checkpointBranch+`","head_sha":"`+checkpointHeadSHA+
		`","base_sha":"`+checkpointBaseSHA+`","verified_tree_sha":"`+checkpointVerifiedTree+`"}}`)
}

// prePushFailedEntry is the pull_request_failed entry that accompanies a
// push-kind checkpoint: a failure record with NO push_checkpoint at all.
func prePushFailedEntry(seq int64) *audit.Entry {
	return scopeDecisionEntryPayload(uuid.Nil, "pull_request_failed", seq,
		`{"category":"C","reason":"commit+push: gitops: push origin: 503"}`)
}

// TestResumeKindWireValues is the backend half of the cross-module constant
// pin: no compiler binds these strings across the module boundary, so both
// sides assert them against the SAME literals (the runner half is
// runner/cmd/fishhawk-runner's TestResumeKindWireValues).
func TestResumeKindWireValues(t *testing.T) {
	for _, tc := range []struct{ got, want, name string }{
		{resumeKindPROpen, "pr_open", "resumeKindPROpen"},
		{resumeKindPush, "push", "resumeKindPush"},
		{resumeKindPushDiscarded, "push_discarded", "resumeKindPushDiscarded"},
		{runnerCapabilitiesHeader, "X-Fishhawk-Runner-Capabilities", "runnerCapabilitiesHeader"},
		{capabilityPushResume, "push-resume", "capabilityPushResume"},
		{capabilityMergeCandidateVerify, "merge-candidate-verify", "capabilityMergeCandidateVerify"},
		{capabilityChildPushResume, "child-push-resume", "capabilityChildPushResume"},
		{resumeKindReverify, "reverify", "resumeKindReverify"},
		{capabilityReverifyResume, "reverify-resume", "capabilityReverifyResume"},
		{capableRunnerCapabilities, "push-resume,merge-candidate-verify,child-push-resume,reverify-resume", "capableRunnerCapabilities"},
		{capabilityReviewObligationResume, "review-obligation-resume", "capabilityReviewObligationResume"},
		{reviewObligationRunnerCapabilities, "push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume", "reviewObligationRunnerCapabilities"},
		{capabilityMergeCandidateTrainVerify, "merge-candidate-train-verify", "capabilityMergeCandidateTrainVerify"},
		{trainRunnerCapabilities, "push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume,merge-candidate-train-verify", "trainRunnerCapabilities"},
		{capabilityStageEnvironment, "stage-environment", "capabilityStageEnvironment"},
		{capabilitySpecProvisioner, "spec-provisioner", "capabilitySpecProvisioner"},
		{stageEnvRunnerCapabilities, "push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume,merge-candidate-train-verify,stage-environment", "stageEnvRunnerCapabilities"},
		{stageEnvironmentReasonCapabilityMissing, "stage_environment_capability_missing", "stageEnvironmentReasonCapabilityMissing"},
		{CategoryPushResumeCheckpoint, "push_resume_checkpoint", "CategoryPushResumeCheckpoint"},
		{CategoryVerifyResumeCheckpoint, "verify_resume_checkpoint", "CategoryVerifyResumeCheckpoint"},
		{CategoryReviewObligationCheckpoint, "review_obligation_checkpoint", "CategoryReviewObligationCheckpoint"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestLegacyPROpenResolver_BlindToPushCheckpoint is operator condition 1's
// ROLLBACK proof. It re-implements the PRE-CHANGE resolver's query EXACTLY —
// walk pull_request_failed, read push_checkpoint off the newest one — and
// asserts it finds NOTHING when only a push-kind checkpoint exists. That is
// what guarantees a reverted backend can never serve a never-pushed commit as
// a pr_open checkpoint and send a retry to open a PR from it.
func TestLegacyPROpenResolver_BlindToPushCheckpoint(t *testing.T) {
	entries := []*audit.Entry{prePushFailedEntry(7), pushCheckpointEntry(8)}
	// The pre-change resolver's query, verbatim in shape.
	var newestFailed *audit.Entry
	for _, e := range entries {
		if e.Category == "pull_request_failed" && (newestFailed == nil || e.Sequence > newestFailed.Sequence) {
			newestFailed = e
		}
	}
	if newestFailed == nil {
		t.Fatal("fixture must carry a pull_request_failed entry, or the assertion below is vacuous")
	}
	var payload struct {
		PushCheckpoint *struct {
			HeadSHA string `json:"head_sha"`
		} `json:"push_checkpoint"`
	}
	if err := json.Unmarshal(newestFailed.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.PushCheckpoint != nil {
		t.Fatalf("the PRE-CHANGE resolver must find NO checkpoint when only a push-kind one exists, got head %q",
			payload.PushCheckpoint.HeadSHA)
	}
	// Control: the NEW resolver DOES find it, so the assertion above is a
	// statement about the old query rather than about an empty fixture.
	s, runRow, stage := checkpointGateFixture(t, entries)
	held, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, true, true, false)
	if !ok || held.resumeKind != resumeKindPush {
		t.Fatalf("the new resolver must serve the push checkpoint, got ok=%t kind=%q", ok, held.resumeKind)
	}
}

// TestPushResume_NotServedToUnadvertisingRunner is operator condition 1's
// forward half AND condition 2's audited-decline half, on the REAL handler: a
// prompt fetch with NO capability header against a complete push-kind
// checkpoint gets NO held-commit fields at all — so a silent degrade to
// pr_open is red too — and the decline writes a verified_tree_discarded row
// naming the tree.
func TestPushResume_NotServedToUnadvertisingRunner(t *testing.T) {
	var au *exemptAuditFake
	s, runID, stageID, priv := exemptPromptFixture(t, nil, func(sid uuid.UUID) audit.Repository {
		au = &exemptAuditFake{}
		for _, e := range []*audit.Entry{prePushFailedEntry(7), pushCheckpointEntry(8)} {
			id := sid
			e.StageID = &id
			au.entries = append(au.entries, e)
		}
		return au
	})
	keys := exemptBodyKeys(t, promptRequest(t, s, runID, stageID, priv, ""), "/prompt")
	assertNoResumeEmission(t, keys, "an unadvertising runner must be served NO held-commit fields")
	if raw, ok := keys["held_commit_verified_tree_sha"]; ok {
		t.Errorf("held_commit_verified_tree_sha must be ABSENT on a decline, got %s", raw)
	}
	// Condition 2: the discard is AUDITED at the decline point.
	var found *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "verified_tree_discarded" {
			found = &au.appended[i]
		}
	}
	if found == nil {
		t.Fatalf("declining a preserved push checkpoint must append verified_tree_discarded, got %+v", au.appended)
	}
	if !strings.Contains(string(found.Payload), checkpointVerifiedTree) {
		t.Errorf("the discard row must name the tree SHA, got %s", found.Payload)
	}
	if !strings.Contains(string(found.Payload), "runner_capability_absent") {
		t.Errorf("the discard row must name the reason, got %s", found.Payload)
	}
}

// TestPushResume_ServedToAdvertisingRunner is the positive control for the gate
// above: the SAME state WITH the capability header serves the push kind and its
// verified tree, and writes NO discard row.
func TestPushResume_ServedToAdvertisingRunner(t *testing.T) {
	var au *exemptAuditFake
	s, _, stageID, priv := exemptPromptFixture(t, nil, func(sid uuid.UUID) audit.Repository {
		au = &exemptAuditFake{}
		for _, e := range []*audit.Entry{prePushFailedEntry(7), pushCheckpointEntry(8)} {
			id := sid
			e.StageID = &id
			au.entries = append(au.entries, e)
		}
		return au
	})
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/prompt", stageID), nil)
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(priv, PromptCanonicalMessage(stageID))))
	req.Header.Set(runnerCapabilitiesHeader, "some-other-token, "+capabilityPushResume)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	keys := exemptBodyKeys(t, w, "/prompt")
	for key, want := range map[string]string{
		"held_commit_resume_kind":       `"push"`,
		"held_commit_sha":               `"` + checkpointHeadSHA + `"`,
		"held_commit_verified_tree_sha": `"` + checkpointVerifiedTree + `"`,
		"supports_push_resume":          `true`,
	} {
		raw, ok := keys[key]
		if !ok {
			t.Errorf("%s must be emitted to an advertising runner", key)
			continue
		}
		if string(raw) != want {
			t.Errorf("%s = %s, want %s", key, raw, want)
		}
	}
	for _, p := range au.appended {
		if p.Category == "verified_tree_discarded" {
			t.Errorf("a SERVED resume must write no discard row, got %s", p.Payload)
		}
	}
}

// TestResolvePushCheckpointResume_PROpenUnaffectedByCapability pins the #2169
// path byte-for-byte: an absent resume_kind is the pr_open kind and is served
// whether or not the runner advertised, because every pre-existing checkpoint
// is a post-push one.
func TestResolvePushCheckpointResume_PROpenUnaffectedByCapability(t *testing.T) {
	for _, advertises := range []bool{true, false} {
		s, runRow, stage := checkpointGateFixture(t, []*audit.Entry{checkpointFailedEntry(7)})
		held, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, advertises, true, true, false)
		if !ok {
			t.Fatalf("advertises=%t: the pr_open resume must be unaffected by the capability flag", advertises)
		}
		if held.resumeKind != resumeKindPROpen {
			t.Errorf("advertises=%t: resumeKind = %q, want %q", advertises, held.resumeKind, resumeKindPROpen)
		}
		if held.verifiedTreeSHA != "" {
			t.Errorf("advertises=%t: a pr_open resume must serve no verified tree, got %q", advertises, held.verifiedTreeSHA)
		}
	}
}

// TestResolvePushCheckpointResume_PushKindRefusals covers the remaining named
// decline branches, each by its observable outcome: no resume at all.
func TestResolvePushCheckpointResume_PushKindRefusals(t *testing.T) {
	cases := []struct {
		name    string
		entries []*audit.Entry
	}{
		{
			name: "push_without_verified_tree",
			entries: []*audit.Entry{
				prePushFailedEntry(7),
				scopeDecisionEntryPayload(uuid.Nil, CategoryPushResumeCheckpoint, 8, `{
					"resume_kind":"push",
					"push_checkpoint":{"branch":"`+checkpointBranch+`","head_sha":"`+checkpointHeadSHA+
					`","base_sha":"`+checkpointBaseSHA+`"}}`),
			},
		},
		{
			name: "push_checkpoint_superseded_by_pr_opened",
			entries: []*audit.Entry{
				prePushFailedEntry(7), pushCheckpointEntry(8),
				scopeDecisionEntry(uuid.Nil, "pull_request_opened", 9),
			},
		},
		{
			name: "push_checkpoint_incomplete",
			entries: []*audit.Entry{
				prePushFailedEntry(7),
				scopeDecisionEntryPayload(uuid.Nil, CategoryPushResumeCheckpoint, 8, `{
					"resume_kind":"push",
					"push_checkpoint":{"branch":"`+checkpointBranch+`","head_sha":"`+checkpointHeadSHA+
					`","verified_tree_sha":"`+checkpointVerifiedTree+`"}}`),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, runRow, stage := checkpointGateFixture(t, tc.entries)
			if _, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, true, true, false); ok {
				t.Error("must refuse")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// DECOMPOSITION-CHILD GATING (E55.16 / #3916): a child never opens a
// standalone PR for its slice branch, so the backend serves it a push kind
// only on the child-push-resume token, and never a pr_open or exempt resume.
// ---------------------------------------------------------------------------

// childCheckpointGateFixture is checkpointGateFixture with the run row made a
// decomposition child (DecomposedFrom set) when child is true.
func childCheckpointGateFixture(t *testing.T, entries []*audit.Entry, child bool) (*Server, *run.Run, *run.Stage) {
	t.Helper()
	s, runRow, stage := checkpointGateFixture(t, entries)
	if child {
		parent := uuid.New()
		runRow.DecomposedFrom = &parent
	}
	return s, runRow, stage
}

// TestResolvePushCheckpointResume_ChildPushKindRequiresChildCapability pins the
// child capability gate on the resolver. Every row's NEWEST carrier is a
// complete push-kind checkpoint WITH a verified tree, so the push-resume and
// verified-tree gates admit it; the child gate is the only thing that can
// withhold the push kind. The both-tokens row proves the child fixture is
// resumable, and the standalone row proves the new token never gates a
// non-child run.
func TestResolvePushCheckpointResume_ChildPushKindRequiresChildCapability(t *testing.T) {
	for _, tc := range []struct {
		name              string
		child, childToken bool
		wantServed        bool
	}{
		{"child_push_resume_only_declined", true, false, false},
		{"child_both_tokens_served", true, true, true},
		{"standalone_push_resume_only_served", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, runRow, stage := childCheckpointGateFixture(t,
				[]*audit.Entry{prePushFailedEntry(7), pushCheckpointEntry(8)}, tc.child)
			held, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, tc.childToken, true, false)
			if ok != tc.wantServed {
				t.Fatalf("served = %t (kind %q), want %t", ok, held.resumeKind, tc.wantServed)
			}
			if !tc.wantServed {
				return
			}
			if held.resumeKind != resumeKindPush || held.verifiedTreeSHA != checkpointVerifiedTree || held.branch != checkpointBranch {
				t.Errorf("held = %+v, want the push kind with the verified tree on %s", held, checkpointBranch)
			}
		})
	}
}

// TestResolvePushCheckpointResume_ChildPROpenDeclined pins the child pr_open
// decline: a child whose newest carrier is a pr_open checkpoint is served
// NOTHING, even with both tokens advertised. The paired standalone row on the
// IDENTICAL entries is served, so the decline — not an unresumable fixture —
// is what withholds it (the capability flags do not apply to pr_open, see
// TestResolvePushCheckpointResume_PROpenUnaffectedByCapability).
func TestResolvePushCheckpointResume_ChildPROpenDeclined(t *testing.T) {
	for _, tc := range []struct {
		name       string
		child      bool
		wantServed bool
	}{
		{"child_pr_open_declined", true, false},
		{"standalone_pr_open_served", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, runRow, stage := childCheckpointGateFixture(t, []*audit.Entry{checkpointFailedEntry(7)}, tc.child)
			held, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, true, true, false)
			if ok != tc.wantServed {
				t.Fatalf("served = %t (kind %q), want %t", ok, held.resumeKind, tc.wantServed)
			}
			if ok && held.resumeKind != resumeKindPROpen {
				t.Errorf("resumeKind = %q, want %q", held.resumeKind, resumeKindPROpen)
			}
		})
	}
}

// childPushCheckpointAudit seeds the push-kind checkpoint state both real-
// handler child tests share and hands back the fake for row inspection.
func childPushCheckpointAudit(au **exemptAuditFake) func(uuid.UUID) audit.Repository {
	return func(sid uuid.UUID) audit.Repository {
		*au = &exemptAuditFake{}
		for _, e := range []*audit.Entry{prePushFailedEntry(7), pushCheckpointEntry(8)} {
			id := sid
			e.StageID = &id
			(*au).entries = append((*au).entries, e)
		}
		return *au
	}
}

// TestPushResume_ChildNotServedWithoutChildCapability is the real-/prompt
// half of the child capability gate: a child fetch advertising ONLY
// push-resume — the header a runner built before #4079's child arm sends —
// gets NO held-commit fields, and the decline writes one verified_tree_discarded
// row naming the tree and runner_child_capability_absent.
func TestPushResume_ChildNotServedWithoutChildCapability(t *testing.T) {
	var au *exemptAuditFake
	s, _, stageID, priv := exemptPromptFixtureChild(t, uuid.New(), nil, childPushCheckpointAudit(&au))
	keys := exemptBodyKeys(t, promptRequestWithCapabilities(t, s, stageID, priv, capabilityPushResume), "/prompt")
	assertNoResumeEmission(t, keys, "a child fetch without child-push-resume must be served NO held-commit fields")
	if raw, ok := keys["held_commit_verified_tree_sha"]; ok {
		t.Errorf("held_commit_verified_tree_sha must be ABSENT on a decline, got %s", raw)
	}
	var rows []audit.ChainAppendParams
	for _, p := range au.appended {
		if p.Category == "verified_tree_discarded" {
			rows = append(rows, p)
		}
	}
	if len(rows) != 1 {
		cats := make([]string, 0, len(au.appended))
		for _, p := range au.appended {
			cats = append(cats, p.Category)
		}
		t.Fatalf("verified_tree_discarded rows = %d, want 1 (appended: %v)", len(rows), cats)
	}
	for _, want := range []string{checkpointVerifiedTree, `"reason":"runner_child_capability_absent"`} {
		if !strings.Contains(string(rows[0].Payload), want) {
			t.Errorf("discard row must carry %s, got %s", want, rows[0].Payload)
		}
	}
}

// TestPushResume_ChildServedWithChildCapability is the positive control: the
// SAME child state with BOTH tokens is served the push kind, its verified
// tree and decomposed_from_run_id, and writes no discard row.
func TestPushResume_ChildServedWithChildCapability(t *testing.T) {
	var au *exemptAuditFake
	parent := uuid.New()
	s, _, stageID, priv := exemptPromptFixtureChild(t, parent, nil, childPushCheckpointAudit(&au))
	keys := exemptBodyKeys(t, promptRequestWithCapabilities(t, s, stageID, priv,
		capabilityPushResume+", "+capabilityChildPushResume), "/prompt")
	for key, want := range map[string]string{
		"held_commit_resume_kind":       `"push"`,
		"held_commit_sha":               `"` + checkpointHeadSHA + `"`,
		"held_commit_branch":            `"` + checkpointBranch + `"`,
		"held_commit_verified_tree_sha": `"` + checkpointVerifiedTree + `"`,
		"decomposed_from_run_id":        `"` + parent.String() + `"`,
	} {
		raw, ok := keys[key]
		if !ok {
			t.Errorf("%s must be emitted to a child runner advertising both tokens", key)
			continue
		}
		if string(raw) != want {
			t.Errorf("%s = %s, want %s", key, raw, want)
		}
	}
	for _, p := range au.appended {
		if p.Category == "verified_tree_discarded" {
			t.Errorf("a SERVED resume must write no discard row, got %s", p.Payload)
		}
	}
}

// TestPromptHeldCommit_ChildExemptRefused pins resolveHeldCommitExemption's
// child refusal: the exempt-resolved park state that emits the four exempt
// fields on a standalone run (the paired row) emits NONE on a child run. The
// decomposed-scope guard cannot mask it (no plan, nil SliceIndex) and
// exemptBodyKeys asserts 200 first.
func TestPromptHeldCommit_ChildExemptRefused(t *testing.T) {
	auditFor := func(sid uuid.UUID) audit.Repository {
		return &exemptAuditFake{entries: []*audit.Entry{
			scopeDecisionEntry(sid, CategoryScopeCompletenessParked, 1),
			scopeDecisionEntry(sid, CategoryScopeCompletenessExempted, 2),
		}}
	}
	t.Run("standalone_emits", func(t *testing.T) {
		s, runID, stageID, priv := exemptPromptFixture(t, exemptPark(), auditFor)
		keys := exemptBodyKeys(t, promptRequest(t, s, runID, stageID, priv, ""), "/prompt")
		for _, k := range []string{"open_pr_from_held_commit", "held_commit_sha", "held_commit_branch", "held_commit_base_sha"} {
			if _, ok := keys[k]; !ok {
				t.Errorf("standalone exempt-resolved park must emit %s (positive control)", k)
			}
		}
	})
	t.Run("child_refused", func(t *testing.T) {
		s, runID, stageID, priv := exemptPromptFixtureChild(t, uuid.New(), exemptPark(), auditFor)
		keys := exemptBodyKeys(t, promptRequest(t, s, runID, stageID, priv, ""), "/prompt")
		assertNoExemptKeys(t, keys, "a decomposition child must never resume through the exempt open-PR path")
	})
}

// TestRunnerAdvertises pins the header parse: comma-separated, space-trimmed,
// case-sensitive, and absent/nil is false so every old runner and non-runner
// caller is treated as not advertising.
func TestRunnerAdvertises(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{"", false},
		{"push-resume", true},
		{" push-resume ", true},
		{"a,push-resume,b", true},
		{"a, push-resume", true},
		{"Push-Resume", false},
		{"push-resume-v2", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if tc.header != "" {
			r.Header.Set(runnerCapabilitiesHeader, tc.header)
		}
		if got := runnerAdvertises(r, capabilityPushResume); got != tc.want {
			t.Errorf("runnerAdvertises(%q) = %t, want %t", tc.header, got, tc.want)
		}
	}
	if runnerAdvertises(nil, capabilityPushResume) {
		t.Error("a nil request must not advertise")
	}
}

// ---------------------------------------------------------------------------
// Crew consult fold-in (E77.5 / #3739): resolveAnsweredCrewConsults folds a
// plan stage's OWN answered consults back into a resumed or retried attempt's
// prompt, inside the crew quarantine envelope.
// ---------------------------------------------------------------------------

// consultFoldAuditRepo wraps a real audit repository for the fold-in's
// degrade branches: listErr fails the crew_message_sent listing, extra is
// PREPENDED to it (a hostile/undecodable stage-stamped entry), and tamper
// rewrites the entry_hash of the listed sequences so crewSentDocument's
// citation check refuses them.
type consultFoldAuditRepo struct {
	audit.Repository
	listErr error
	extra   []*audit.Entry
	tamper  map[int64]bool
}

func (a *consultFoldAuditRepo) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.listErr != nil && category == crewmessage.CategorySent {
		return nil, a.listErr
	}
	entries, err := a.Repository.ListForRunByCategory(ctx, runID, category)
	if err != nil || category != crewmessage.CategorySent {
		return entries, err
	}
	out := append([]*audit.Entry{}, a.extra...)
	for _, e := range entries {
		if a.tamper[e.Sequence] {
			c := *e
			c.EntryHash = "tampered-" + c.EntryHash
			e = &c
		}
		out = append(out, e)
	}
	return out, nil
}

// newConsultFoldServer builds a prompt-capable server over f's pool, mailbox
// and (optionally wrapped) audit repository.
func newConsultFoldServer(t *testing.T, f *crewPG, ar audit.Repository) (*Server, *signingFake) {
	t.Helper()
	sf := newSigningFake()
	s := New(Config{
		Addr:        "127.0.0.1:0",
		RunRepo:     run.NewPostgresRepository(f.pool),
		AuditRepo:   ar,
		CrewMailbox: f.mailbox,
		SigningRepo: sf,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}
	return s, sf
}

// seedStage adds a second stage of stageType to runID and returns its id.
func (f *crewPG) seedStage(t *testing.T, runID uuid.UUID, sequence int, stageType run.StageType) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		VALUES ($1, $2, $3, $4, 'agent', 'claude-code', 'running')`, id, runID, sequence, string(stageType)); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	return id
}

// seedStageConsult records a planner consult stamped with stageID BY
// CONSTRUCTION (straight through the mailbox, never via the HTTP send's
// budget/registry path) and, when answer is non-empty, answers it through
// RespondToCrewMessage (threaded notice + accepted). It returns the consult's
// sent sequence.
func seedStageConsult(t *testing.T, s *Server, f *crewPG, runID, stageID uuid.UUID, question, answer string) int64 {
	t.Helper()
	ctx := context.Background()
	row, err := f.mailbox.Send(ctx, crewmessage.SendParams{
		RawMessage: []byte(`{"schema_version":"crew-message-v1","type":"consult","sender_role":"planner","recipient_role":"historian","anchor":` +
			runAnchor(runID) + `,"payload":{"question":"` + question + `"},"response_required":true}`),
		Actor:   crewmessage.Actor{Kind: audit.ActorSystem, Subject: "test:planner"},
		StageID: &stageID,
	})
	if err != nil {
		t.Fatalf("seed consult: %v", err)
	}
	if answer != "" {
		if _, _, err := s.RespondToCrewMessage(ctx, RespondParams{
			SentSequence: row.SentSequence,
			Reply: []byte(`{"schema_version":"crew-message-v1","type":"notice","recipient_role":"planner","anchor":` +
				runAnchor(runID) + `,"payload":{"summary":"` + answer + `"}}`),
			ResponderRole: crewmessage.RoleHistorian,
			Actor:         crewmessage.Actor{Kind: audit.ActorSystem, Subject: "test:historian"},
		}); err != nil {
			t.Fatalf("answer consult: %v", err)
		}
	}
	return row.SentSequence
}

// crewMessagesText joins every MessageText, for substring assertions.
func crewMessagesText(msgs []prompt.CrewMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.MessageText)
		b.WriteString("\n")
	}
	return b.String()
}

// requireInsideCrewEnvelopes asserts literal occurs in rendered and that every
// occurrence lies strictly inside a column-0 crew BEGIN/END pair.
func requireInsideCrewEnvelopes(t *testing.T, rendered, literal string) {
	t.Helper()
	if !strings.Contains(rendered, literal) {
		t.Fatalf("%q absent from the prompt", literal)
	}
	for off := 0; ; {
		i := strings.Index(rendered[off:], literal)
		if i < 0 {
			return
		}
		at := off + i
		begin := strings.LastIndex(rendered[:at], "\n"+crewBegin+"\n")
		end := strings.LastIndex(rendered[:at], "\n"+crewEnd+"\n")
		if begin < 0 || end > begin || !strings.Contains(rendered[at:], "\n"+crewEnd+"\n") {
			t.Fatalf("%q at offset %d is OUTSIDE every crew envelope (last begin %d, last end %d)", literal, at, begin, end)
		}
		off = at + len(literal)
	}
}

// TestBuildPlanPrompt_FoldsOnlyAnsweredConsults (counterfactual C6): of four
// consults, only the one that is ANSWERED (accepted + threaded reply) AND
// stamped with THIS stage folds in, each consult rendered ahead of its answer.
// The still-open consult on the SAME stage is separated from the answered one
// ONLY by the state filter, the answered consult on ANOTHER plan stage only by
// the stage filter, and the accepted-but-unreplied consult only by the
// reply-presence check.
func TestBuildPlanPrompt_FoldsOnlyAnsweredConsults(t *testing.T) {
	f := newCrewPG(t)
	s, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	stageID := f.stageOf(t, runID)
	otherStage := f.seedStage(t, runID, 2, run.StageTypePlan)

	seedStageConsult(t, s, f, runID, stageID, "FOLD-Q-answered", "FOLD-A-answered")
	// The open consult carries a threaded reply that was recorded but never
	// disposed (the "answered but not disposed" residue runCrewConsult logs),
	// so the reply-presence check cannot mask the state filter: the state
	// filter is the ONLY thing keeping it out.
	openSeq := seedStageConsult(t, s, f, runID, stageID, "FOLD-Q-open", "")
	if _, err := f.mailbox.Send(context.Background(), crewmessage.SendParams{
		RawMessage: []byte(`{"schema_version":"crew-message-v1","type":"notice","sender_role":"historian","recipient_role":"planner","anchor":` +
			runAnchor(runID) + `,"payload":{"summary":"FOLD-A-open-undisposed"}}`),
		Actor:              crewmessage.Actor{Kind: audit.ActorSystem, Subject: "test:historian"},
		ThreadRootSequence: &openSeq,
	}); err != nil {
		t.Fatalf("reply to the open consult: %v", err)
	}
	if row, err := f.mailbox.Store().Get(context.Background(), openSeq); err != nil || row.State != crewmessage.StateOpen {
		t.Fatalf("fixture: the replied consult must still be open (state %q, err %v)", row.State, err)
	}
	seedStageConsult(t, s, f, runID, otherStage, "FOLD-Q-otherstage", "FOLD-A-otherstage")
	// An ACCEPTED consult with NO threaded reply (disposed directly): the
	// reply-presence check is the only thing keeping it out.
	noReply := seedStageConsult(t, s, f, runID, stageID, "FOLD-Q-accepted-noreply", "")
	if _, err := f.mailbox.Dispose(context.Background(), crewmessage.DisposeParams{
		SentSequence: noReply, Disposition: crewmessage.DispositionAccepted,
		Actor: crewmessage.Actor{Kind: audit.ActorSystem, Subject: "test:historian"},
	}); err != nil {
		t.Fatalf("dispose the unreplied consult: %v", err)
	}

	got := s.resolveAnsweredCrewConsults(context.Background(), runID, stageID)
	if len(got) != 2 {
		t.Fatalf("folded %d crew messages, want 2 (one consult + its answer):\n%s", len(got), crewMessagesText(got))
	}
	if got[0].Type != string(crewmessage.TypeConsult) || !strings.Contains(got[0].MessageText, "FOLD-Q-answered") {
		t.Errorf("first folded message = %+v, want the answered consult", got[0])
	}
	if got[1].Type != string(crewmessage.TypeNotice) || got[1].SenderRole != string(crewmessage.RoleHistorian) ||
		!strings.Contains(got[1].MessageText, "FOLD-A-answered") {
		t.Errorf("second folded message = %+v, want the historian's answer", got[1])
	}
	text := crewMessagesText(got)
	for _, leaked := range []string{"FOLD-Q-open", "FOLD-A-open-undisposed", "FOLD-Q-otherstage", "FOLD-A-otherstage", "FOLD-Q-accepted-noreply"} {
		if strings.Contains(text, leaked) {
			t.Errorf("fold-in carried %q, which is not this stage's answered consult", leaked)
		}
	}

	rendered, err := prompt.Build("plan", prompt.Trigger{Repo: "kuhlman-labs/fishhawk", CrewMessages: got})
	if err != nil {
		t.Fatalf("Build(plan): %v", err)
	}
	requireInsideCrewEnvelopes(t, rendered, "FOLD-Q-answered")
	requireInsideCrewEnvelopes(t, rendered, "FOLD-A-answered")
}

// TestGetStagePrompt_RetriedPlanCarriesAnsweredConsult is the end-to-end fold
// (issue acceptance criterion 4): a plan stage answers a consult, FAILS, and is
// RETRIED through the real repository (which re-opens the SAME row); BOTH
// prompt handlers — the signed /prompt dispatch and the /prompt-render preview
// — then carry the prior question and its answer inside the crew quarantine
// envelope, alongside the consult section's do-not-re-ask instruction.
func TestGetStagePrompt_RetriedPlanCarriesAnsweredConsult(t *testing.T) {
	f := newCrewPG(t)
	s, sf := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	stageID := f.stageOf(t, runID)
	priv, _ := sf.issue(t, runID)
	// An ordinary (non-grooming) run records its charter determination at
	// creation; the raw seedRun fixture predates that column.
	if _, err := f.pool.Exec(context.Background(), `UPDATE runs SET requires_charter = false WHERE id = $1`, runID); err != nil {
		t.Fatalf("record charter determination: %v", err)
	}

	seedStageConsult(t, s, f, runID, stageID, "RETRY-Q-prior-question", "RETRY-A-prior-answer")

	ctx := context.Background()
	catA := run.FailureA
	reason := "agent exited mid-plan"
	if _, err := s.cfg.RunRepo.TransitionStage(ctx, stageID, run.StageStateFailed, &run.StageCompletion{
		FailureCategory: &catA, FailureReason: &reason,
	}); err != nil {
		t.Fatalf("fail plan stage: %v", err)
	}
	retried, err := s.cfg.RunRepo.RetryStage(ctx, stageID, run.StageStatePending)
	if err != nil {
		t.Fatalf("retry plan stage: %v", err)
	}
	if retried.ID != stageID {
		t.Fatalf("retry minted a new stage row %s (want %s) — the stage-id fold would drop every prior answer", retried.ID, stageID)
	}

	for name, w := range map[string]*httptest.ResponseRecorder{
		"prompt":        promptRequestForAttempt(t, s, retried, priv),
		"prompt-render": promptRenderRequest(t, s, retried.ID),
	} {
		t.Run(name, func(t *testing.T) {
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			requireInsideCrewEnvelopes(t, resp.Prompt, "RETRY-Q-prior-question")
			requireInsideCrewEnvelopes(t, resp.Prompt, "RETRY-A-prior-answer")
			if !strings.Contains(resp.Prompt, "### Crew consults") || !strings.Contains(resp.Prompt, "do NOT re-ask them") {
				t.Errorf("the retried plan prompt must carry the consult section's do-not-re-ask instruction:\n%s", resp.Prompt)
			}
		})
	}
}

// TestResolveAnsweredCrewConsults_Unconfigured pins the first best-effort
// degrade: with no crew mailbox (or no audit repository) the fold returns nil
// and the prompt build is unaffected.
func TestResolveAnsweredCrewConsults_Unconfigured(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	if got := s.resolveAnsweredCrewConsults(context.Background(), uuid.New(), uuid.New()); got != nil {
		t.Fatalf("unconfigured fold = %+v, want nil", got)
	}
}

// TestResolveAnsweredCrewConsults_ChainListErrorDegrades: a failing chain
// listing logs and folds nothing (it never fails the prompt build). The fixture
// holds a genuinely answered consult, so the nil is the degrade and not an
// empty chain.
func TestResolveAnsweredCrewConsults_ChainListErrorDegrades(t *testing.T) {
	f := newCrewPG(t)
	ok, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	stageID := f.stageOf(t, runID)
	seedStageConsult(t, ok, f, runID, stageID, "LISTERR-Q", "LISTERR-A")
	if got := ok.resolveAnsweredCrewConsults(context.Background(), runID, stageID); len(got) != 2 {
		t.Fatalf("control: folded %d, want 2", len(got))
	}

	failing, _ := newConsultFoldServer(t, f, &consultFoldAuditRepo{Repository: f.audit, listErr: errors.New("chain unavailable")})
	if got := failing.resolveAnsweredCrewConsults(context.Background(), runID, stageID); got != nil {
		t.Fatalf("list-error fold = %+v, want nil", got)
	}
}

// TestResolveAnsweredCrewConsults_RowListErrorDegrades: a failing derived-row
// listing (the crew_messages table is renamed away in this test's OWN cloned
// database) logs and folds nothing.
func TestResolveAnsweredCrewConsults_RowListErrorDegrades(t *testing.T) {
	f := newCrewPG(t)
	s, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	stageID := f.stageOf(t, runID)
	seedStageConsult(t, s, f, runID, stageID, "ROWERR-Q", "ROWERR-A")
	if _, err := f.pool.Exec(context.Background(), `ALTER TABLE crew_messages RENAME TO crew_messages_gone`); err != nil {
		t.Fatalf("rename crew_messages: %v", err)
	}
	if got := s.resolveAnsweredCrewConsults(context.Background(), runID, stageID); got != nil {
		t.Fatalf("row-list-error fold = %+v, want nil", got)
	}
}

// TestResolveAnsweredCrewConsults_SkipsUnresolvableConsults: a stage-stamped
// chain entry whose payload does not decode, a consult whose OWN document fails
// the citation check, and a consult whose ANSWER fails it are each skipped —
// and skipping one never drops a healthy sibling consult.
func TestResolveAnsweredCrewConsults_SkipsUnresolvableConsults(t *testing.T) {
	f := newCrewPG(t)
	plain, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	stageID := f.stageOf(t, runID)

	badQuestion := seedStageConsult(t, plain, f, runID, stageID, "SKIP-Q-badquestion", "SKIP-A-badquestion")
	badAnswer := seedStageConsult(t, plain, f, runID, stageID, "SKIP-Q-badanswer", "SKIP-A-badanswer")
	seedStageConsult(t, plain, f, runID, stageID, "SKIP-Q-healthy", "SKIP-A-healthy")

	// The answer to badAnswer is the first reply after it in its thread.
	var badAnswerReply int64
	if err := f.pool.QueryRow(context.Background(),
		`SELECT sent_sequence FROM crew_messages WHERE thread_root_sequence = $1 AND sent_sequence > $1 ORDER BY sent_sequence LIMIT 1`,
		badAnswer).Scan(&badAnswerReply); err != nil {
		t.Fatalf("find answer of %d: %v", badAnswer, err)
	}

	stage := stageID
	wrapped := &consultFoldAuditRepo{
		Repository: f.audit,
		extra:      []*audit.Entry{{Sequence: 1 << 40, StageID: &stage, Category: crewmessage.CategorySent, Payload: []byte(`{not json`)}},
		tamper:     map[int64]bool{badQuestion: true, badAnswerReply: true},
	}
	s, _ := newConsultFoldServer(t, f, wrapped)
	got := s.resolveAnsweredCrewConsults(context.Background(), runID, stageID)
	text := crewMessagesText(got)
	if len(got) != 2 || !strings.Contains(text, "SKIP-Q-healthy") || !strings.Contains(text, "SKIP-A-healthy") {
		t.Fatalf("folded %d messages, want only the healthy consult + answer:\n%s", len(got), text)
	}
	for _, leaked := range []string{"SKIP-Q-badquestion", "SKIP-Q-badanswer", "SKIP-A-badanswer"} {
		if strings.Contains(text, leaked) {
			t.Errorf("fold-in carried %q from a consult whose documents failed the citation check", leaked)
		}
	}
}

// TestConsultChannelFiguresMatchServerBounds pins the two figures the plan
// prompt's consult section TELLS the agent (prompt.ConsultChannelMaxPerStage,
// prompt.ConsultChannelWindowMinutes) to the bounds this package ENFORCES. The
// prompt package cannot import server, so the copies are held equal here.
func TestConsultChannelFiguresMatchServerBounds(t *testing.T) {
	const sites = "update together: backend/internal/server/crew_consult.go (maxCrewConsultsPerStage / crewConsultWindowSeconds), " +
		"backend/internal/prompt/prompt.go (ConsultChannelMaxPerStage / ConsultChannelWindowMinutes), " +
		"backend/internal/prompt/README.md and backend/internal/server/README.md (the consult cap and window prose)"
	if prompt.ConsultChannelMaxPerStage != maxCrewConsultsPerStage {
		t.Errorf("plan prompt tells the agent %d consults per stage, the server enforces %d — %s",
			prompt.ConsultChannelMaxPerStage, maxCrewConsultsPerStage, sites)
	}
	if prompt.ConsultChannelWindowMinutes*60 != crewConsultWindowSeconds {
		t.Errorf("plan prompt tells the agent a ~%d-minute consult window, the server enforces %ds — %s",
			prompt.ConsultChannelWindowMinutes, crewConsultWindowSeconds, sites)
	}
}

// ---------------------------------------------------------------------------
// E77.6 (#3740): binding ONLY once answered (AC3). resolveDecidedCrewEscalations
// folds a captain's ruling into the plan prompt as TRUSTED binding text, and
// folds NOTHING while the escalation is open.
// ---------------------------------------------------------------------------

const crewRulingHeading = "### Captain's ruling on an escalated disagreement (binding)"

// seedRootEscalation records a root escalation on runID BY CONSTRUCTION
// (straight through the mailbox) whose summary carries sentinel, and returns its
// sent sequence.
func seedRootEscalation(t *testing.T, f *crewPG, runID uuid.UUID, sentinel string) int64 {
	t.Helper()
	row, err := f.mailbox.Send(context.Background(), crewmessage.SendParams{
		RawMessage: []byte(escalationDocFrom("planner", runAnchor(runID), sentinel)),
		Actor:      crewmessage.Actor{Kind: audit.ActorAgent, Subject: "test:planner"},
	})
	if err != nil {
		t.Fatalf("seed escalation: %v", err)
	}
	return row.SentSequence
}

// TestPlanPrompt_OpenEscalationRendersNoBindingText: an OPEN escalation whose
// payload summary carries a sentinel that appears NOWHERE else in the fixture
// renders no ruling heading and no sentinel. This is an absence test only the
// terminal-state filter can satisfy — fold in an open escalation and the
// sentinel appears.
func TestPlanPrompt_OpenEscalationRendersNoBindingText(t *testing.T) {
	f := newCrewPG(t)
	s, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	seedRootEscalation(t, f, runID, "OPEN-ESCALATION-SENTINEL")

	if got := s.resolveDecidedCrewEscalations(context.Background(), runID); len(got) != 0 {
		t.Fatalf("an OPEN escalation folded %d rulings, want 0: %+v", len(got), got)
	}
	tr := prompt.Trigger{
		Source: "issue", IssueNumber: 3740, Repo: "kuhlman-labs/fishhawk",
		CrewEscalationRulings: s.resolveDecidedCrewEscalations(context.Background(), runID),
	}
	rendered, err := prompt.Build("plan", tr)
	if err != nil {
		t.Fatalf("Build(plan): %v", err)
	}
	if strings.Contains(rendered, "OPEN-ESCALATION-SENTINEL") {
		t.Error("an open escalation's agent-authored summary reached the plan prompt as binding text")
	}
	if strings.Contains(rendered, crewRulingHeading) {
		t.Error("an open escalation rendered the captain's-ruling heading")
	}
}

// TestPlanPrompt_DecidedEscalationRendersCaptainRuling: decided `accepted` over
// the REAL decide handler, the re-resolved ruling carries the decision and the
// captain's distinctive reason, and the plan render carries the heading.
func TestPlanPrompt_DecidedEscalationRendersCaptainRuling(t *testing.T) {
	f := newCrewPG(t)
	s, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	seq := seedRootEscalation(t, f, runID, "DECIDED-ESCALATION-SUMMARY")

	if w := f.decide(t, seq, "accepted", "ACCEPTED-RULING-REASON take the narrow scope"); w.Code != http.StatusOK {
		t.Fatalf("decide status = %d; body = %s", w.Code, w.Body.String())
	}
	got := s.resolveDecidedCrewEscalations(context.Background(), runID)
	if len(got) != 1 {
		t.Fatalf("folded %d rulings after a decision, want 1: %+v", len(got), got)
	}
	if got[0].Sequence != seq || got[0].Decision != string(crewmessage.StateAccepted) {
		t.Errorf("ruling = %+v, want sequence %d decision accepted", got[0], seq)
	}
	if got[0].Reason != "ACCEPTED-RULING-REASON take the narrow scope" {
		t.Errorf("ruling reason = %q, want the captain's reason verbatim", got[0].Reason)
	}
	rendered, err := prompt.Build("plan", prompt.Trigger{
		Source: "issue", IssueNumber: 3740, Repo: "kuhlman-labs/fishhawk", CrewEscalationRulings: got,
	})
	if err != nil {
		t.Fatalf("Build(plan): %v", err)
	}
	for _, want := range []string{crewRulingHeading, "accepted", "ACCEPTED-RULING-REASON take the narrow scope"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the plan prompt is missing %q", want)
		}
	}
	// The agent-authored escalation text is NOT promoted to trusted binding text
	// by this channel.
	if strings.Contains(rendered, "DECIDED-ESCALATION-SUMMARY") {
		t.Error("the escalation's agent-authored summary was promoted into the trusted ruling section")
	}
}

// TestPlanPrompt_RejectedEscalationRendersRuling covers the other disposition.
func TestPlanPrompt_RejectedEscalationRendersRuling(t *testing.T) {
	f := newCrewPG(t)
	s, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	seq := seedRootEscalation(t, f, runID, "REJECTED-ESCALATION-SUMMARY")

	if w := f.decide(t, seq, "rejected", "REJECTED-RULING-REASON do it the other way"); w.Code != http.StatusOK {
		t.Fatalf("decide status = %d; body = %s", w.Code, w.Body.String())
	}
	got := s.resolveDecidedCrewEscalations(context.Background(), runID)
	if len(got) != 1 || got[0].Decision != string(crewmessage.StateRejected) {
		t.Fatalf("rulings = %+v, want one rejected ruling", got)
	}
	rendered, err := prompt.Build("plan", prompt.Trigger{
		Source: "issue", IssueNumber: 3740, Repo: "kuhlman-labs/fishhawk", CrewEscalationRulings: got,
	})
	if err != nil {
		t.Fatalf("Build(plan): %v", err)
	}
	if !strings.Contains(rendered, "rejected") || !strings.Contains(rendered, "REJECTED-RULING-REASON do it the other way") {
		t.Errorf("the rejected ruling did not render:\n%s", rendered)
	}
}

// TestPlanPrompt_RouteCarriesCaptainRuling pins the PROMPT-ROUTE WIRING, which
// the resolver-level AC3 tests do not reach: both handleGetStagePrompt and
// handleGetStagePromptRender set trigger.CrewEscalationRulings, and deleting
// either line is invisible to every test that calls the resolver directly and
// hands the result to prompt.Build. This drives the real
// GET /v0/stages/{stage_id}/prompt (the AC's own verify_hint) and its
// prompt-render sibling, so each wiring line has its own assertion — the two
// handlers carry separate copies, and the compiler cannot see a deleted one.
func TestPlanPrompt_RouteCarriesCaptainRuling(t *testing.T) {
	f := newCrewPG(t)
	s, sf := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	stageID := f.stageOf(t, runID)
	// seedRun leaves runs.requires_charter NULL, which makes the charter
	// determination undecidable and refuses BOTH prompt routes before any
	// trigger field is read (#2806). Record the non-grooming determination so
	// the routes serve.
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE runs SET requires_charter = false WHERE id = $1`, runID); err != nil {
		t.Fatalf("seed the charter determination: %v", err)
	}
	priv, _ := sf.issue(t, runID)
	seq := seedRootEscalation(t, f, runID, "ROUTE-ESCALATION-SUMMARY")
	const reason = "ROUTE-RULING-REASON ship the narrow slice"
	if w := f.decide(t, seq, "accepted", reason); w.Code != http.StatusOK {
		t.Fatalf("decide status = %d; body = %s", w.Code, w.Body.String())
	}

	for _, route := range []string{"/prompt", "/prompt-render"} {
		t.Run(route, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+route, nil)
			req.Header.Set("X-Fishhawk-Signature",
				hex.EncodeToString(ed25519.Sign(priv, PromptCanonicalMessage(stageID))))
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			for _, want := range []string{crewRulingHeading, "accepted", reason} {
				if !strings.Contains(resp.Prompt, want) {
					t.Errorf("the prompt served by %s is missing %q", route, want)
				}
			}
			// The agent-authored escalation text is still not promoted.
			if strings.Contains(resp.Prompt, "ROUTE-ESCALATION-SUMMARY") {
				t.Errorf("%s promoted the escalation's agent-authored summary into the trusted ruling section", route)
			}
		})
	}
}

// TestResolveDecidedCrewEscalations_NonEscalationAndReplyNotFolded: a decided
// CONSULT and a decided THREADED escalation reply each fold NOTHING — only a
// root escalation is a ruling. The two rows differ from the folded root only in
// message type and in carrying a thread root, respectively.
func TestResolveDecidedCrewEscalations_NonEscalationAndReplyNotFolded(t *testing.T) {
	f := newCrewPG(t)
	s, _ := newConsultFoldServer(t, f, f.audit)
	runID := f.seedRun(t, run.StageTypePlan)
	ctx := context.Background()

	// A decided root escalation: the control, so an empty result elsewhere is not
	// an inert fixture.
	root := seedRootEscalation(t, f, runID, "CONTROL-ESCALATION")
	if w := f.decide(t, root, "accepted", "control ruling"); w.Code != http.StatusOK {
		t.Fatalf("decide the control: %d %s", w.Code, w.Body.String())
	}
	// A THREADED escalation reply, disposed accepted.
	reply, err := f.mailbox.Send(ctx, crewmessage.SendParams{
		RawMessage:         []byte(escalationDocFrom("planner", runAnchor(runID), "REPLY-ESCALATION")),
		Actor:              crewmessage.Actor{Kind: audit.ActorAgent, Subject: "test:planner"},
		ThreadRootSequence: &root,
	})
	if err != nil {
		t.Fatalf("threaded reply: %v", err)
	}
	if _, err := f.mailbox.Dispose(ctx, crewmessage.DisposeParams{
		SentSequence: reply.SentSequence, Disposition: crewmessage.DispositionAccepted,
		Reason: "REPLY-RULING-REASON", Actor: crewmessage.Actor{Kind: audit.ActorUser, Subject: "captain"},
	}); err != nil {
		t.Fatalf("dispose the reply: %v", err)
	}
	// A decided CONSULT.
	consult, err := f.mailbox.Send(ctx, crewmessage.SendParams{
		RawMessage: []byte(crewDoc("consult", "planner", "historian", runAnchor(runID), crewConsultPayload)),
		Actor:      crewmessage.Actor{Kind: audit.ActorAgent, Subject: "test:planner"},
	})
	if err != nil {
		t.Fatalf("send consult: %v", err)
	}
	if _, err := f.mailbox.Dispose(ctx, crewmessage.DisposeParams{
		SentSequence: consult.SentSequence, Disposition: crewmessage.DispositionAccepted,
		Reason: "CONSULT-RULING-REASON", Actor: crewmessage.Actor{Kind: audit.ActorSystem, Subject: "historian"},
	}); err != nil {
		t.Fatalf("dispose the consult: %v", err)
	}

	got := s.resolveDecidedCrewEscalations(ctx, runID)
	if len(got) != 1 || got[0].Sequence != root {
		t.Fatalf("folded %+v, want exactly the root escalation at sequence %d", got, root)
	}
	for _, r := range got {
		if r.Reason == "REPLY-RULING-REASON" || r.Reason == "CONSULT-RULING-REASON" {
			t.Errorf("a %s folded in as a ruling", r.Reason)
		}
	}
}

// TestResolveDecidedCrewEscalations_OnlyUserActorDispositionBinds pins the
// read-side trust boundary of E77.6 (#3884): a root escalation's terminal
// disposition becomes TRUSTED binding plan text only when the chain entry was
// recorded by the user actor (the captain's decide endpoint). Every arm
// disposes a root escalation STRAIGHT THROUGH Mailbox.Dispose — never via
// RespondToCrewMessage, whose escalation refusal would mask the read-side
// guard, and never via the decide handler, which always stamps a user actor —
// so the derived row IS terminal and the chain HOLDS an accepted/rejected entry
// (both asserted as a precondition): the terminal filter and the bySent lookup
// are satisfied by construction and the arms differ from the control ONLY in
// ActorKind. The absent-actor arm disposes with crewmessage.Actor{Kind: ""},
// which Actor.kindPtr stores as a NULL actor_kind (no direct chain append
// needed), exercising the nil-pointer branch of the guard.
func TestResolveDecidedCrewEscalations_OnlyUserActorDispositionBinds(t *testing.T) {
	const guardMsg = "prompt: crew escalation disposition was not recorded by a user actor; not a binding ruling"
	f := newCrewPG(t)
	s, _ := newConsultFoldServer(t, f, f.audit)
	var logs bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	ctx := context.Background()

	// guardLines decodes the guard's WARN lines naming (runID, sentSeq) written
	// to logs at or after offset from.
	guardLines := func(t *testing.T, from int, runID uuid.UUID, sentSeq int64) []map[string]any {
		t.Helper()
		var out []map[string]any
		for _, line := range strings.Split(logs.String()[from:], "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("undecodable log line %q: %v", line, err)
			}
			if rec["msg"] != guardMsg || rec["level"] != "WARN" || rec["run_id"] != runID.String() {
				continue
			}
			if seq, ok := rec["sent_sequence"].(float64); !ok || int64(seq) != sentSeq {
				continue
			}
			out = append(out, rec)
		}
		return out
	}

	// arm seeds a FRESH run with a root escalation disposed straight through the
	// mailbox by actor, asserts the terminal precondition, resolves the rulings
	// and renders the plan prompt from them.
	type armResult struct {
		runID    uuid.UUID
		seq      int64
		rulings  []prompt.CrewEscalationRuling
		rendered string
		logFrom  int
	}
	arm := func(t *testing.T, sentinel string, disposition crewmessage.Disposition, actor crewmessage.Actor) armResult {
		t.Helper()
		runID := f.seedRun(t, run.StageTypePlan)
		seq := seedRootEscalation(t, f, runID, sentinel+"-SUMMARY")
		if _, err := f.mailbox.Dispose(ctx, crewmessage.DisposeParams{
			SentSequence: seq, Disposition: disposition, Reason: sentinel + "-REASON", Actor: actor,
		}); err != nil {
			t.Fatalf("dispose the root escalation: %v", err)
		}
		// PRECONDITION: the row is terminal, so the terminal filter is satisfied
		// and the actor check is the only thing between the chain entry and a ruling.
		row, err := f.mailbox.Store().Get(ctx, seq)
		if err != nil {
			t.Fatalf("read the derived row: %v", err)
		}
		if want := crewmessage.State(disposition); row.State != want {
			t.Fatalf("precondition: derived row state = %q, want terminal %q", row.State, want)
		}
		res := armResult{runID: runID, seq: seq, logFrom: logs.Len()}
		res.rulings = s.resolveDecidedCrewEscalations(ctx, runID)
		rendered, err := prompt.Build("plan", prompt.Trigger{
			Source: "issue", IssueNumber: 3884, Repo: "kuhlman-labs/fishhawk", CrewEscalationRulings: res.rulings,
		})
		if err != nil {
			t.Fatalf("Build(plan): %v", err)
		}
		res.rendered = rendered
		return res
	}

	nonUser := []struct {
		name        string
		sentinel    string
		disposition crewmessage.Disposition
		actor       crewmessage.Actor
		wantKind    string
	}{
		{"system accepted", "SYSTEM-ACCEPTED", crewmessage.DispositionAccepted, crewmessage.Actor{Kind: audit.ActorSystem, Subject: "system:test"}, "system"},
		{"system rejected", "SYSTEM-REJECTED", crewmessage.DispositionRejected, crewmessage.Actor{Kind: audit.ActorSystem, Subject: "system:test"}, "system"},
		{"agent accepted", "AGENT-ACCEPTED", crewmessage.DispositionAccepted, crewmessage.Actor{Kind: audit.ActorAgent, Subject: "test:agent"}, "agent"},
		{"absent actor accepted", "ABSENT-ACCEPTED", crewmessage.DispositionAccepted, crewmessage.Actor{}, ""},
	}
	for _, tc := range nonUser {
		t.Run(tc.name, func(t *testing.T) {
			res := arm(t, tc.sentinel, tc.disposition, tc.actor)
			if len(res.rulings) != 0 {
				t.Fatalf("a %s disposition folded %d rulings, want 0: %+v", tc.name, len(res.rulings), res.rulings)
			}
			if strings.Contains(res.rendered, crewRulingHeading) {
				t.Error("a non-user disposition rendered the captain's-ruling heading")
			}
			if strings.Contains(res.rendered, tc.sentinel) {
				t.Errorf("a non-user disposition's text %q reached the plan prompt", tc.sentinel)
			}
			lines := guardLines(t, res.logFrom, res.runID, res.seq)
			if len(lines) != 1 {
				t.Fatalf("guard WARN lines for sent_sequence %d = %d, want 1:\n%s", res.seq, len(lines), logs.String()[res.logFrom:])
			}
			if got := lines[0]["actor_kind"]; got != tc.wantKind {
				t.Errorf("guard WARN actor_kind = %v, want %q", got, tc.wantKind)
			}
		})
	}

	// CONTROL: the identical path with the USER actor binds. It runs AFTER the
	// non-user arms and its negative log assertion is only meaningful if the
	// logger is demonstrably connected, so first require that the shared buffer
	// already holds the guard's WARN lines from those arms.
	t.Run("user accepted (control)", func(t *testing.T) {
		if n := strings.Count(logs.String(), guardMsg); n != len(nonUser) {
			t.Fatalf("logger not connected: shared buffer holds %d guard WARN lines from the non-user arms, want %d", n, len(nonUser))
		}
		res := arm(t, "USER-ACCEPTED", crewmessage.DispositionAccepted, crewmessage.Actor{Kind: audit.ActorUser, Subject: "captain"})
		if len(res.rulings) != 1 {
			t.Fatalf("the user-actor disposition folded %d rulings, want 1: %+v", len(res.rulings), res.rulings)
		}
		if got := res.rulings[0]; got.Sequence != res.seq || got.Decision != string(crewmessage.StateAccepted) || got.Reason != "USER-ACCEPTED-REASON" {
			t.Errorf("ruling = %+v, want sequence %d accepted with reason USER-ACCEPTED-REASON", got, res.seq)
		}
		for _, want := range []string{crewRulingHeading, "USER-ACCEPTED-REASON"} {
			if !strings.Contains(res.rendered, want) {
				t.Errorf("the plan prompt is missing %q", want)
			}
		}
		if strings.Contains(res.rendered, "USER-ACCEPTED-SUMMARY") {
			t.Error("the escalation's agent-authored summary was promoted into the trusted ruling section")
		}
		if lines := guardLines(t, res.logFrom, res.runID, res.seq); len(lines) != 0 {
			t.Errorf("the user-actor disposition drew %d guard WARN lines, want 0: %v", len(lines), lines)
		}
	})
}

// TestResolveDecidedCrewEscalations_Degrades covers each best-effort branch: an
// unconfigured server, a failing crew_message_sent listing, and a failing
// crew_message_disposed listing all fold NOTHING rather than failing the prompt
// build. Each error fixture holds a genuinely DECIDED escalation, so the nil is
// the degrade and not an empty chain.
func TestResolveDecidedCrewEscalations_Degrades(t *testing.T) {
	t.Run("unconfigured", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0"})
		if got := s.resolveDecidedCrewEscalations(context.Background(), uuid.New()); got != nil {
			t.Fatalf("unconfigured fold = %+v, want nil", got)
		}
	})
	for _, category := range []string{crewmessage.CategorySent, crewmessage.CategoryDisposed} {
		t.Run("failing "+category+" listing", func(t *testing.T) {
			f := newCrewPG(t)
			ok, _ := newConsultFoldServer(t, f, f.audit)
			runID := f.seedRun(t, run.StageTypePlan)
			seq := seedRootEscalation(t, f, runID, "DEGRADE-ESCALATION")
			if w := f.decide(t, seq, "accepted", "DEGRADE-RULING"); w.Code != http.StatusOK {
				t.Fatalf("decide: %d %s", w.Code, w.Body.String())
			}
			if got := ok.resolveDecidedCrewEscalations(context.Background(), runID); len(got) != 1 {
				t.Fatalf("fixture: expected one ruling before the injected failure; got %+v", got)
			}
			failing, _ := newConsultFoldServer(t, f,
				&crewEscalationFoldAuditRepo{Repository: f.audit, failCategory: category})
			if got := failing.resolveDecidedCrewEscalations(context.Background(), runID); got != nil {
				t.Errorf("a failing %s listing folded %+v, want nil", category, got)
			}
		})
	}
}

// crewEscalationFoldAuditRepo fails ONE category's listing, leaving every other
// read working, so each degrade branch is injected in isolation.
type crewEscalationFoldAuditRepo struct {
	audit.Repository
	failCategory string
}

func (a *crewEscalationFoldAuditRepo) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == a.failCategory {
		return nil, errors.New("injected listing failure for " + category)
	}
	return a.Repository.ListForRunByCategory(ctx, runID, category)
}

// goldenReasoningEffortPromptJSON reads the CROSS-MODULE GOLDEN FIXTURE for
// the stage reasoning-effort prompt-response fields (#3896) from the SINGLE
// shared file testdata/wire/reasoning_effort_prompt.json. The runner's
// cross-boundary test (runner/cmd/fishhawk-runner/main_test.go) decodes the
// SAME bytes into upload.FetchedPrompt and drives them to the agent
// Invocation, so a tag drift on either side reddens one of the two — the
// exempt_prompt_fields.json precedent (#2558). Fails closed on a read error.
func goldenReasoningEffortPromptJSON(t *testing.T) string {
	t.Helper()
	path := filepath.Join(repoRoot(t), "testdata", "wire", "reasoning_effort_prompt.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared reasoning-effort prompt fixture %s: %v", path, err)
	}
	return strings.TrimSuffix(string(b), "\n")
}

// reasoningEffortSpecYAML is a workflow-v2 spec whose implement AND plan
// stage executors declare reasoning_effort; withEffort=false drops both so
// the absent path is exercised against an otherwise identical spec.
func reasoningEffortSpecYAML(withEffort bool) []byte {
	implEffort, planEffort := "", ""
	if withEffort {
		implEffort = "          reasoning_effort: high\n"
		planEffort = "          reasoning_effort: medium\n"
	}
	return []byte("version: \"2\"\n" +
		"workflows:\n" +
		"  feature_change:\n" +
		"    stages:\n" +
		"      - id: plan\n" +
		"        type: plan\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		planEffort +
		"      - id: implement\n" +
		"        type: implement\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		"          model: claude-opus-5-5\n" +
		implEffort)
}

// fetchBothPromptBodies serves the stage's signed /prompt AND the SPA
// /prompt-render endpoint against one run row and returns both raw bodies.
func fetchBothPromptBodies(t *testing.T, specYAML []byte, stageType run.StageType) (string, string) {
	t.Helper()
	s, rr, sf, gh := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)
	installation := int64(99)
	triggerRef := "issue:42"
	rr.runRow = &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installation,
		WorkflowSpec:   specYAML,
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: stageType}
	gh.issue = &githubclient.Issue{Number: 42, Title: "Add foo", Body: "b", State: "open"}

	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	rreq := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	rw := httptest.NewRecorder()
	s.Handler().ServeHTTP(rw, rreq)
	if rw.Code != http.StatusOK {
		t.Fatalf("/prompt-render status = %d, want 200:\n%s", rw.Code, rw.Body.String())
	}
	return w.Body.String(), rw.Body.String()
}

// projectPromptKeys re-marshals ONLY the named keys of a prompt-response
// body (present ones), sorted by encoding/json's map-key order, so the
// projection is byte-comparable to the shared golden fixture.
func projectPromptKeys(t *testing.T, body string, keys ...string) string {
	t.Helper()
	var all map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &all); err != nil {
		t.Fatalf("decode prompt body: %v", err)
	}
	proj := map[string]json.RawMessage{}
	for _, k := range keys {
		if v, ok := all[k]; ok {
			proj[k] = v
		}
	}
	out, err := json.Marshal(proj)
	if err != nil {
		t.Fatalf("marshal projection: %v", err)
	}
	return string(out)
}

// TestGetStagePrompt_ReasoningEffort_MatchesSharedGolden is the EMIT half of
// the #3896 spec -> prompt -> Invocation -> argv chain: a run whose spec
// declares executor {agent: claude-code, model: claude-opus-5-5,
// reasoning_effort: high} on implement serves /prompt AND /prompt-render
// whose {stage_type, implement_model, reasoning_effort,
// reasoning_effort_source} projection EQUALS the shared golden the runner
// decodes.
func TestGetStagePrompt_ReasoningEffort_MatchesSharedGolden(t *testing.T) {
	signed, rendered := fetchBothPromptBodies(t, reasoningEffortSpecYAML(true), run.StageTypeImplement)
	want := goldenReasoningEffortPromptJSON(t)
	keys := []string{"stage_type", "implement_model", "reasoning_effort", "reasoning_effort_source"}
	if got := projectPromptKeys(t, signed, keys...); got != want {
		t.Errorf("/prompt projection = %s\nwant shared golden      %s", got, want)
	}
	if got := projectPromptKeys(t, rendered, keys...); got != want {
		t.Errorf("/prompt-render projection = %s\nwant shared golden             %s", got, want)
	}
}

// TestGetStagePrompt_ReasoningEffort_PlanStage asserts the plan-stage effort
// is observable on BOTH prompt responses (approval condition 1: the plan
// stage's resolved effort is surfaced here, not on a minted model_resolved
// entry nor on the run/stage status payload).
func TestGetStagePrompt_ReasoningEffort_PlanStage(t *testing.T) {
	signed, rendered := fetchBothPromptBodies(t, reasoningEffortSpecYAML(true), run.StageTypePlan)
	want := `{"reasoning_effort":"medium","reasoning_effort_source":"spec"}`
	for name, body := range map[string]string{"/prompt": signed, "/prompt-render": rendered} {
		if got := projectPromptKeys(t, body, "reasoning_effort", "reasoning_effort_source"); got != want {
			t.Errorf("%s plan effort projection = %s, want %s", name, got, want)
		}
	}
}

// TestGetStagePrompt_ReasoningEffort_OmittedWhenAbsent asserts the
// byte-identical back-compat path: a spec declaring no executor effort omits
// BOTH keys on both endpoints, for the implement and the plan stage.
func TestGetStagePrompt_ReasoningEffort_OmittedWhenAbsent(t *testing.T) {
	for _, st := range []run.StageType{run.StageTypeImplement, run.StageTypePlan} {
		signed, rendered := fetchBothPromptBodies(t, reasoningEffortSpecYAML(false), st)
		for name, body := range map[string]string{"/prompt": signed, "/prompt-render": rendered} {
			if contains(body, "reasoning_effort") {
				t.Errorf("%s %s: reasoning_effort keys must be omitted when no effort is declared:\n%s", st, name, body)
			}
		}
	}
}

// --- merge-candidate verify instruction (ADR-090 D3 / #4018) ---

func mergeCandidateTriggerEntry(runID, stageID uuid.UUID, seq int64, head string) *audit.Entry {
	payload, _ := json.Marshal(mergeCandidateVerifyTrigger{
		Branch: "fishhawk/run-1", BaseRef: "main", ExpectedHeadSHA: head,
		Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: "scripts/test verify",
		PriorState: string(run.StageStateSucceeded),
	})
	sid, rid := stageID, runID
	return &audit.Entry{
		Sequence: seq, RunID: &rid, StageID: &sid,
		Category: CategoryStageMergeCandidateVerifyTriggered, Payload: payload,
	}
}

func mergeCandidateVerifiedEntry(runID, stageID uuid.UUID, seq int64, head, result string) *audit.Entry {
	payload, _ := json.Marshal(mergeCandidateVerifiedPayload{
		HeadSHA: head, Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: "scripts/test verify",
		Result: result, TriggerSequence: seq - 1, OutputUntrusted: true,
	})
	sid, rid := stageID, runID
	return &audit.Entry{
		Sequence: seq, RunID: &rid, StageID: &sid,
		Category: CategoryMergeCandidateVerified, Payload: payload,
	}
}

// implementPromptServer is a server whose one run has a single implement
// stage carrying the given audit entries.
type mcvImplementPromptServer struct {
	s       *Server
	rr      *promptRunRepo
	au      *feedbackAuditRepo
	stageID uuid.UUID
	priv    ed25519.PrivateKey
}

func newMCVImplementPromptServer(t *testing.T, entries func(runID, stageID uuid.UUID) []*audit.Entry) *mcvImplementPromptServer {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	runID := uuid.New()
	implStageID := uuid.New()
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}},
	}
	rr.getRuns[runID] = &run.Run{ID: runID, Repo: "o/r", WorkflowID: "feature_change"}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}
	priv, _ := sf.issue(t, runID)
	au := &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: entries(runID, implStageID)}}
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: newFakeArtifactRepo(),
		AuditRepo: au,
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}
	return &mcvImplementPromptServer{s: s, rr: rr, au: au, stageID: implStageID, priv: priv}
}

// promptBothPathsWithEntries drives BOTH implement serve paths — the signed
// runner /prompt (from a CURRENT runner, advertising every capability) and the
// SPA /prompt-render preview — for an implement stage whose run carries the
// given audit entries, returning both decoded responses.
func promptBothPathsWithEntries(t *testing.T, entries func(runID, stageID uuid.UUID) []*audit.Entry) map[string]promptResponse {
	t.Helper()
	ps := newMCVImplementPromptServer(t, entries)

	out := map[string]promptResponse{}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"prompt":        promptRequestWithCapabilities(t, ps.s, ps.stageID, ps.priv, capableRunnerCapabilities),
		"prompt_render": promptRenderRequest(t, ps.s, ps.stageID),
	} {
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200:\n%s", name, w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		out[name] = resp
	}
	return out
}

// TestGetStagePrompt_ServesMergeCandidateVerifyInstruction: a live trigger is
// served as the four merge_candidate_verify_* fields on BOTH serve paths, and
// it SUPPRESSES the fix-up concern block and a conflict-resolution
// instruction on the same stage — the verify-only pass must never be handed
// an instruction to edit, commit or push.
func TestGetStagePrompt_ServesMergeCandidateVerifyInstruction(t *testing.T) {
	got := promptBothPathsWithEntries(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			makeFixupEntry(runID, stageID, []planreview.Concern{{Severity: planreview.SeverityHigh, Note: "fix the thing"}}),
			conflictTriggerEntry(runID, stageID, 1, "fishhawk/run-1", "main", "head0"),
			mergeCandidateTriggerEntry(runID, stageID, 2, "head1"),
		}
	})
	for path, resp := range got {
		t.Run(path, func(t *testing.T) {
			if !resp.MergeCandidateVerify {
				t.Fatal("merge_candidate_verify = false, want true for a stage with a live trigger")
			}
			if resp.MergeCandidateVerifyBranch != "fishhawk/run-1" ||
				resp.MergeCandidateVerifyExpectedHeadSHA != "head1" ||
				resp.MergeCandidateVerifyCause != mergeCandidateCauseBaseAdvance {
				t.Errorf("anchors = %q/%q/%q", resp.MergeCandidateVerifyBranch,
					resp.MergeCandidateVerifyExpectedHeadSHA, resp.MergeCandidateVerifyCause)
			}
			if resp.Fixup || resp.FixupBranch != "" {
				t.Errorf("fix-up instruction served beside the verify-only pass: fixup=%v branch=%q", resp.Fixup, resp.FixupBranch)
			}
			if strings.Contains(resp.Prompt, "fix the thing") {
				t.Error("fix-up concern rendered into the verify-only pass's prompt")
			}
			if resp.ConflictResolution {
				t.Error("conflict_resolution served beside the verify-only pass")
			}
		})
	}
}

// TestGetStagePrompt_ConsumedMergeCandidateTriggerIsNotServed: a
// merge_candidate_verified row at a later sequence consumes the trigger, so
// neither serve path re-serves the pass, and an ordinary fix-up that follows
// it takes the unchanged fix-up path.
func TestGetStagePrompt_ConsumedMergeCandidateTriggerIsNotServed(t *testing.T) {
	got := promptBothPathsWithEntries(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			mergeCandidateTriggerEntry(runID, stageID, 1, "head1"),
			mergeCandidateVerifiedEntry(runID, stageID, 2, "head1", mergeCandidateResultFailed),
			makeFixupEntry(runID, stageID, []planreview.Concern{{Severity: planreview.SeverityHigh, Note: "fix the thing"}}),
		}
	})
	for path, resp := range got {
		t.Run(path, func(t *testing.T) {
			if resp.MergeCandidateVerify || resp.MergeCandidateVerifyBranch != "" ||
				resp.MergeCandidateVerifyExpectedHeadSHA != "" || resp.MergeCandidateVerifyCause != "" {
				t.Fatalf("consumed trigger served: %+v", resp)
			}
			if !resp.Fixup {
				t.Error("fixup = false, want the ordinary fix-up that follows a consumed pass served unchanged")
			}
		})
	}
}

// TestGetStagePrompt_NoMergeCandidateTrigger_UnadvertisingRunnerServed: the
// #4183 capability gate fires ONLY on a live merge-candidate trigger. A stage
// with no trigger is served to a runner sending no capability header at all,
// exactly as before the gate existed.
func TestGetStagePrompt_NoMergeCandidateTrigger_UnadvertisingRunnerServed(t *testing.T) {
	ps := newMCVImplementPromptServer(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{
			makeFixupEntry(runID, stageID, []planreview.Concern{{Severity: planreview.SeverityHigh, Note: "fix the thing"}}),
		}
	})
	w := promptRequest(t, ps.s, uuid.Nil, ps.stageID, ps.priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (no live trigger means no capability is required):\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Prompt == "" || !resp.Fixup || resp.MergeCandidateVerify {
		t.Errorf("served prompt=%d bytes fixup=%v merge_candidate_verify=%v, want the ordinary fix-up prompt",
			len(resp.Prompt), resp.Fixup, resp.MergeCandidateVerify)
	}
}

// TestGetStagePromptRender_MergeCandidateTrigger_NeverSettles: the SPA preview
// is NOT capability-gated (#4183). Previewing a stage with a live trigger and
// no capability header renders the served pass and mutates nothing: no
// merge_candidate_verified row, no stage transition.
func TestGetStagePromptRender_MergeCandidateTrigger_NeverSettles(t *testing.T) {
	ps := newMCVImplementPromptServer(t, func(runID, stageID uuid.UUID) []*audit.Entry {
		return []*audit.Entry{mergeCandidateTriggerEntry(runID, stageID, 1, "head1")}
	})
	ps.rr.getStages[ps.stageID].State = run.StageStateDispatched
	w := promptRenderRequest(t, ps.s, ps.stageID)
	if w.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.MergeCandidateVerify || resp.MergeCandidateVerifyExpectedHeadSHA != "head1" {
		t.Errorf("preview did not render the live pass: %+v", resp)
	}
	if n := len(ps.au.appendedByCategory(CategoryMergeCandidateVerified)); n != 0 {
		t.Errorf("merge_candidate_verified rows = %d, want 0 (a preview must never settle a live trigger)", n)
	}
	if got := ps.rr.getStages[ps.stageID].State; got != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched (a preview must never transition the stage)", got)
	}
}

// TestPromptCapabilityRefusal_Documented pins the #4183 refusal into the API
// contract: both the OpenAPI source of truth and its human companion must name
// the 409 code and the capability token a runner must advertise. Update
// docs/api/v0.openapi.yaml AND docs/api/v0.md if either literal changes.
func TestPromptCapabilityRefusal_Documented(t *testing.T) {
	for _, doc := range []string{"v0.openapi.yaml", "v0.md"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "api", doc))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{mergeCandidateReasonRunnerCapabilityMissing, capabilityMergeCandidateVerify} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("docs/api/%s does not document %q", doc, want)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// REVERIFY resume (E83.80 / #4190): a held commit whose tree FAILED the
// committed verify gate, recorded under verify_resume_checkpoint and served
// only to a runner advertising reverify-resume, never to a child or a fix-up,
// and never with a verified tree.
// ---------------------------------------------------------------------------

// reverifyCheckpointEntry is a verify_resume_checkpoint audit entry. withTree
// plants a verified_tree_sha the recorder never writes for this kind, so a
// served tree is observable rather than vacuously empty.
func reverifyCheckpointEntry(seq int64, withTree bool) *audit.Entry {
	tree := ""
	if withTree {
		tree = `,"verified_tree_sha":"` + checkpointVerifiedTree + `"`
	}
	return scopeDecisionEntryPayload(uuid.Nil, CategoryVerifyResumeCheckpoint, seq, `{
		"resume_kind":"reverify",
		"push_checkpoint":{"branch":"`+checkpointBranch+`","head_sha":"`+checkpointHeadSHA+
		`","base_sha":"`+checkpointBaseSHA+`"`+tree+`}}`)
}

// reverifyPromptAudit seeds a checkpoint-less pull_request_failed followed by a
// NEWER reverify checkpoint, and hands back the fake for row inspection.
func reverifyPromptAudit(au **exemptAuditFake, withTree bool) func(uuid.UUID) audit.Repository {
	return func(sid uuid.UUID) audit.Repository {
		*au = &exemptAuditFake{}
		for _, e := range []*audit.Entry{prePushFailedEntry(7), reverifyCheckpointEntry(8, withTree)} {
			id := sid
			e.StageID = &id
			(*au).entries = append((*au).entries, e)
		}
		return *au
	}
}

func assertNoDiscardRow(t *testing.T, au *exemptAuditFake, why string) {
	t.Helper()
	for _, p := range au.appended {
		if p.Category == "verified_tree_discarded" {
			t.Errorf("%s: no verified_tree_discarded row may be written, got %s", why, p.Payload)
		}
	}
}

// TestPrompt_ReverifyResumeServedWithCapability: the real /prompt handler
// serves a reverify checkpoint to a runner advertising every token, with the
// held coordinates and kind reverify, and WITHOUT the verified tree the payload
// deliberately carries — the held tree is the one that failed verify.
func TestPrompt_ReverifyResumeServedWithCapability(t *testing.T) {
	var au *exemptAuditFake
	s, _, stageID, priv := exemptPromptFixture(t, nil, reverifyPromptAudit(&au, true))
	keys := exemptBodyKeys(t, promptRequestWithCapabilities(t, s, stageID, priv, capableRunnerCapabilities), "/prompt")
	for key, want := range map[string]string{
		"open_pr_from_held_commit": `true`,
		"held_commit_sha":          `"` + checkpointHeadSHA + `"`,
		"held_commit_branch":       `"` + checkpointBranch + `"`,
		"held_commit_base_sha":     `"` + checkpointBaseSHA + `"`,
		"held_commit_resume_kind":  `"reverify"`,
	} {
		raw, ok := keys[key]
		if !ok {
			t.Errorf("%s must be emitted on a served reverify resume", key)
			continue
		}
		if string(raw) != want {
			t.Errorf("%s = %s, want %s", key, raw, want)
		}
	}
	if raw, ok := keys["held_commit_verified_tree_sha"]; ok {
		t.Errorf("a reverify resume must serve NO verified tree (its tree failed verify), got %s", raw)
	}
	assertNoDiscardRow(t, au, "a served resume")
}

// TestPrompt_ReverifyResumeDeclinedWithoutCapability: the header carries EVERY
// token except reverify-resume and the checkpoint is complete and newest, so
// the capability check is the only thing that can withhold it. The decline is
// total — no downgrade to push or pr_open — and, with no tree recorded, writes
// no discard row.
func TestPrompt_ReverifyResumeDeclinedWithoutCapability(t *testing.T) {
	var au *exemptAuditFake
	s, _, stageID, priv := exemptPromptFixture(t, nil, reverifyPromptAudit(&au, false))
	caps := capabilityPushResume + "," + capabilityMergeCandidateVerify + "," + capabilityChildPushResume
	keys := exemptBodyKeys(t, promptRequestWithCapabilities(t, s, stageID, priv, caps), "/prompt")
	assertNoResumeEmission(t, keys, "a runner not advertising reverify-resume must be served NO held-commit fields")
	assertNoDiscardRow(t, au, "a reverify decline with no recorded tree")
}

// TestPrompt_ReverifyResumeDeclinedForChild: a decomposition child advertising
// every token is still declined — the runner never arms reverify for a child,
// and serving one would send it into the standalone PR-open tail.
func TestPrompt_ReverifyResumeDeclinedForChild(t *testing.T) {
	var au *exemptAuditFake
	s, _, stageID, priv := exemptPromptFixtureChild(t, uuid.New(), nil, reverifyPromptAudit(&au, false))
	keys := exemptBodyKeys(t, promptRequestWithCapabilities(t, s, stageID, priv, capableRunnerCapabilities), "/prompt")
	assertNoResumeEmission(t, keys, "a decomposition child must never be served a reverify resume")
}

// TestPrompt_ReverifyResumeDeclinedOnFixup: a fix-up dispatch must re-invoke
// the agent, so the resolver refuses a reverify checkpoint for it. The paired
// non-fix-up call on the IDENTICAL state is served, so the fix-up guard — not
// an unresumable fixture — is what withholds it.
func TestPrompt_ReverifyResumeDeclinedOnFixup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fixup      bool
		wantServed bool
	}{
		{"fixup_declined", true, false},
		{"ordinary_dispatch_served", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, runRow, stage := checkpointGateFixture(t, []*audit.Entry{prePushFailedEntry(7), reverifyCheckpointEntry(8, false)})
			held, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, tc.fixup, true, true, true, false)
			if ok != tc.wantServed {
				t.Fatalf("served = %t (kind %q), want %t", ok, held.resumeKind, tc.wantServed)
			}
			if ok && (held.resumeKind != resumeKindReverify || held.sha != checkpointHeadSHA ||
				held.branch != checkpointBranch || held.baseSHA != checkpointBaseSHA || held.verifiedTreeSHA != "") {
				t.Errorf("held = %+v, want the reverify kind with the recorded coordinates and no tree", held)
			}
		})
	}
}

// TestPrompt_ReverifyCheckpointIncompleteNotServed: a reverify checkpoint with
// no base is never served — the runner's precheck parents the re-verified
// commit on it, and the success ship requires base_sha.
func TestPrompt_ReverifyCheckpointIncompleteNotServed(t *testing.T) {
	s, runRow, stage := checkpointGateFixture(t, []*audit.Entry{
		prePushFailedEntry(7),
		scopeDecisionEntryPayload(uuid.Nil, CategoryVerifyResumeCheckpoint, 8, `{
			"resume_kind":"reverify",
			"push_checkpoint":{"branch":"`+checkpointBranch+`","head_sha":"`+checkpointHeadSHA+`"}}`),
	})
	if held, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, true, true, false); ok {
		t.Fatalf("an incomplete reverify checkpoint must not be served, got %+v", held)
	}
	if _, verdict := s.newestPushCheckpoint(context.Background(), runRow.ID, stage.ID); verdict != checkpointIncomplete {
		t.Errorf("verdict = %q, want %q", verdict, checkpointIncomplete)
	}
}

// TestPrompt_ReverifyCheckpointSupersededByNewerOutcome: a NEWER
// pull_request_opened invalidates the reverify checkpoint (newest-wins), so the
// retry never re-verifies a commit whose PR already opened.
func TestPrompt_ReverifyCheckpointSupersededByNewerOutcome(t *testing.T) {
	s, runRow, stage := checkpointGateFixture(t, []*audit.Entry{
		prePushFailedEntry(7), reverifyCheckpointEntry(8, false),
		scopeDecisionEntry(uuid.Nil, "pull_request_opened", 9),
	})
	if held, ok := s.resolvePushCheckpointResume(context.Background(), runRow, stage, false, true, true, true, false); ok {
		t.Fatalf("a superseded reverify checkpoint must not be served, got %+v", held)
	}
	if _, verdict := s.newestPushCheckpoint(context.Background(), runRow.ID, stage.ID); verdict != checkpointSuperseded {
		t.Errorf("verdict = %q, want %q", verdict, checkpointSuperseded)
	}
}

// TestReverifyResume_Documented pins the reverify contract into the two API
// documents, so the wire values cannot ship undocumented: the capability token,
// the resume kind in both enums, and the audit category.
func TestReverifyResume_Documented(t *testing.T) {
	for _, rel := range []string{"docs/api/v0.openapi.yaml", "docs/api/v0.md"} {
		b, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		doc := string(b)
		for _, want := range []string{
			capabilityReverifyResume,
			CategoryVerifyResumeCheckpoint,
			"push, push_discarded, " + resumeKindReverify,
			"pr_open, push, " + resumeKindReverify,
			capableRunnerCapabilities,
		} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s must document %q (E83.80 / #4190)", rel, want)
			}
		}
	}
}

// --- runner-executed counterfactuals (E85.3 / #4143) ---

// counterfactualFixturePlan is an approved plan declaring the three
// counterfactuals the SHARED golden testdata/wire/counterfactual_spec.json
// pins, in that order: a replace-form entry, a patch-form entry and a
// replace-form DELETION (an empty replacement). withDecomposition adds a
// two-slice decomposition whose slice 0 resolves, so a fan-out child of this
// plan is served 200.
func counterfactualFixturePlan(withDecomposition bool) *plan.Plan {
	replaceTrue, deletion := "return true", ""
	p := &plan.Plan{
		PlanVersion:  "standard_v1",
		Summary:      "plan declaring counterfactuals",
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Scope: plan.Scope{Files: []plan.ScopeFile{
			{Path: "backend/internal/plan/validate.go", Operation: plan.FileOpModify},
		}},
		Counterfactuals: []plan.Counterfactual{
			{
				ControlPath: "backend/internal/plan/validate.go",
				Mutation:    plan.CounterfactualMutation{Find: "return ok", Replace: &replaceTrue},
				Tests:       plan.CounterfactualTests{Run: "^TestValidate_Counterfactuals$", Package: "./backend/internal/plan"},
				Expect:      plan.CounterfactualExpectRed,
			},
			{
				ControlPath: "backend/internal/server/prompt.go",
				Mutation: plan.CounterfactualMutation{Patch: "--- a/backend/internal/server/prompt.go\n" +
					"+++ b/backend/internal/server/prompt.go\n" +
					"@@ -10,1 +10,1 @@\n" +
					"-\tif runRow.DecomposedFrom != nil || mergeCandidate != nil {\n" +
					"+\tif false {\n"},
				Tests:  plan.CounterfactualTests{Run: "^TestPromptResponse_CarriesCounterfactuals$", Package: "./backend/internal/server"},
				Expect: plan.CounterfactualExpectRed,
			},
			{
				ControlPath: "runner/internal/upload/upload.go",
				Mutation:    plan.CounterfactualMutation{Find: "defer cancel()", Replace: &deletion},
				Tests:       plan.CounterfactualTests{Run: "TestFetchPrompt", Package: "./runner/internal/upload/..."},
				Expect:      plan.CounterfactualExpectRed,
			},
		},
	}
	if withDecomposition {
		p.Decomposition = &plan.Decomposition{
			Rationale: "scope split",
			SubPlans: []plan.SubPlanSummary{
				{Title: "Part A", ScopeHint: "A", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "backend/internal/plan/validate.go", Operation: plan.FileOpModify}}}},
				{Title: "Part B", ScopeHint: "B", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "backend/internal/plan/plan.go", Operation: plan.FileOpModify}}}},
			},
		}
	}
	return p
}

// counterfactualPromptFixture shapes one counterfactual prompt-serve case.
type counterfactualPromptFixture struct {
	// stageType is the served stage's type.
	stageType run.StageType
	// approvedPlan is the run's plan artifact; nil seeds no plan at all.
	approvedPlan *plan.Plan
	// child serves a decomposition fan-out child (slice 0) whose PARENT run
	// holds approvedPlan, instead of the run that holds it.
	child bool
	// entries seeds the served run's audit chain.
	entries func(runID, stageID uuid.UUID) []*audit.Entry
}

// counterfactualPromptBodies serves the fixture's stage through BOTH prompt
// endpoints — the signed runner /prompt (advertising every capability) and the
// SPA /prompt-render preview — and returns both raw bodies keyed by endpoint.
func counterfactualPromptBodies(t *testing.T, fx counterfactualPromptFixture) map[string]string {
	t.Helper()
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()

	planRunID := uuid.New()
	planStageID := uuid.New()
	servedRunID := planRunID
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		planRunID: {{ID: planStageID, RunID: planRunID, Type: run.StageTypePlan}},
	}
	// A readable workflow spec: the plan-stage prompt fails closed without one.
	spec := reasoningEffortSpecYAML(false)
	rr.getRuns[planRunID] = &run.Run{ID: planRunID, Repo: "o/r", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI, WorkflowSpec: spec}
	if fx.approvedPlan != nil {
		planBytes, err := json.Marshal(fx.approvedPlan)
		if err != nil {
			t.Fatalf("marshal plan: %v", err)
		}
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: planBytes,
		}); err != nil {
			t.Fatalf("seed plan artifact: %v", err)
		}
	}
	if fx.child {
		servedRunID = uuid.New()
		idx := 0
		rr.getRuns[servedRunID] = &run.Run{
			ID: servedRunID, Repo: "o/r", WorkflowID: "feature_change", TriggerSource: run.TriggerCLI, WorkflowSpec: spec,
			ParentRunID: &planRunID, DecomposedFrom: &planRunID, SliceIndex: &idx,
		}
	}
	servedStageID := planStageID
	if fx.stageType != run.StageTypePlan {
		servedStageID = uuid.New()
		rr.getStages[servedStageID] = &run.Stage{ID: servedStageID, RunID: servedRunID, Type: fx.stageType}
	} else {
		rr.getStages[planStageID] = &run.Stage{ID: planStageID, RunID: planRunID, Type: run.StageTypePlan}
	}
	var entries []*audit.Entry
	if fx.entries != nil {
		entries = fx.entries(servedRunID, servedStageID)
	}
	priv, _ := sf.issue(t, servedRunID)
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{servedRunID: entries}},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	out := map[string]string{}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"/prompt":        promptRequestWithCapabilities(t, s, servedStageID, priv, capableRunnerCapabilities),
		"/prompt-render": promptRenderRequest(t, s, servedStageID),
	} {
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200:\n%s", name, w.Code, w.Body.String())
		}
		out[name] = w.Body.String()
	}
	return out
}

// goldenCounterfactualSpecJSON reads the CROSS-MODULE GOLDEN FIXTURE for the
// implement prompt-response's counterfactuals member (E85.3 / #4143) from the
// SINGLE shared file testdata/wire/counterfactual_spec.json. The runner's
// upload_test decodes the SAME bytes into upload.FetchedPrompt, so a tag drift
// on either side reddens one of the two. Fails closed on a read error.
func goldenCounterfactualSpecJSON(t *testing.T) string {
	t.Helper()
	path := filepath.Join(repoRoot(t), "testdata", "wire", "counterfactual_spec.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared counterfactual spec fixture %s: %v", path, err)
	}
	return strings.TrimSuffix(string(b), "\n")
}

// TestPromptResponse_CarriesCounterfactuals is the EMIT half of the E85.3 /
// #4143 prompt wire seam: an implement stage of a run whose approved plan
// declares counterfactuals serves them, flattened and in plan order, on BOTH
// prompt endpoints, byte-equal to the shared golden. Every non-serving shape
// omits the key — the plan stage, a run with no approved plan, a decomposition
// child whose resolved (parent) plan DOES declare entries, and a
// merge-candidate verify-only pass on a run whose plan declares entries.
func TestPromptResponse_CarriesCounterfactuals(t *testing.T) {
	t.Run("implement stage serves the golden on both endpoints", func(t *testing.T) {
		want := goldenCounterfactualSpecJSON(t)
		bodies := counterfactualPromptBodies(t, counterfactualPromptFixture{
			stageType: run.StageTypeImplement, approvedPlan: counterfactualFixturePlan(false),
		})
		for name, body := range bodies {
			if got := projectPromptKeys(t, body, "counterfactuals"); got != want {
				t.Errorf("%s: counterfactuals drifted from the shared golden:\n got %s\nwant %s", name, got, want)
			}
		}
	})

	omitted := []struct {
		name string
		fx   counterfactualPromptFixture
	}{
		{"plan stage", counterfactualPromptFixture{
			stageType: run.StageTypePlan, approvedPlan: counterfactualFixturePlan(false)}},
		{"no approved plan", counterfactualPromptFixture{stageType: run.StageTypeImplement}},
		{"plan declares none", counterfactualPromptFixture{
			stageType: run.StageTypeImplement,
			approvedPlan: func() *plan.Plan {
				p := counterfactualFixturePlan(false)
				p.Counterfactuals = nil
				return p
			}()}},
		{"decomposition child of a declaring plan", counterfactualPromptFixture{
			stageType: run.StageTypeImplement, approvedPlan: counterfactualFixturePlan(true), child: true}},
		{"merge-candidate verify-only pass", counterfactualPromptFixture{
			stageType: run.StageTypeImplement, approvedPlan: counterfactualFixturePlan(false),
			entries: func(runID, stageID uuid.UUID) []*audit.Entry {
				return []*audit.Entry{mergeCandidateTriggerEntry(runID, stageID, 1, "head1")}
			}}},
	}
	for _, tc := range omitted {
		t.Run(tc.name+" omits the key", func(t *testing.T) {
			for name, body := range counterfactualPromptBodies(t, tc.fx) {
				var all map[string]json.RawMessage
				if err := json.Unmarshal([]byte(body), &all); err != nil {
					t.Fatalf("%s: decode: %v", name, err)
				}
				if v, ok := all["counterfactuals"]; ok {
					t.Errorf("%s: counterfactuals = %s, want the key omitted", name, v)
				}
			}
		})
	}
}

// TestCounterfactualSpecsForPrompt_NilReplaceReadsAsEmpty pins the defensive
// read of a replace-form entry with no replacement: an approved plan cannot
// carry one (plan validation refuses find without replace), but the flattener
// must not dereference a nil pointer if one ever reached it.
func TestCounterfactualSpecsForPrompt_NilReplaceReadsAsEmpty(t *testing.T) {
	p := &plan.Plan{Counterfactuals: []plan.Counterfactual{{
		ControlPath: "a/b.go",
		Mutation:    plan.CounterfactualMutation{Find: "x"},
		Tests:       plan.CounterfactualTests{Run: "TestX", Package: "./a"},
		Expect:      plan.CounterfactualExpectRed,
	}}}
	got := counterfactualSpecsForPrompt(p, &run.Run{ID: uuid.New()}, nil)
	want := []counterfactualSpec{{
		Index: 0, ControlPath: "a/b.go", MutationKind: counterfactualMutationReplace,
		Find: "x", Replace: "", TestRun: "TestX", TestPackage: "./a", Expect: "red",
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("specs = %#v, want %#v", got, want)
	}
}

// --- held-commit review obligation (ADR-140 (#5047) D9) -----------------------

// obligationPrompt is a real signed /prompt over a stage whose attempt token and
// coordinates are the shared golden's, so a served obligation is byte-comparable.
type obligationPrompt struct {
	s      *Server
	au     *auditFake
	rr     *orchestratorRepo
	runRow *run.Run
	stage  *run.Stage
	priv   ed25519.PrivateKey
	report goldenFailureBody
}

func newObligationPrompt(t *testing.T, spec []byte) *obligationPrompt {
	t.Helper()
	s, sf, au, rr, runRow, stage := newImplementReviewServer(t, &fakePlanReviewer{}, spec)
	au.stampSequence = true
	stage.State = run.StageStateRunning
	dispatched := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	stage.DispatchedAt = &dispatched
	s.cfg.RunRepo = obligationParkRepo{newScopeParkDeciderRepo(rr, au)}
	triggerRef := "issue:42"
	runRow.TriggerSource = run.TriggerGitHubIssue
	runRow.TriggerRef = &triggerRef
	s.promptIssueGetterOverride = &stubIssueGetter{issue: &githubclient.Issue{Number: 42, Title: "t", Body: "b", State: "open"}}
	priv, _ := sf.issue(t, runRow.ID)
	var report goldenFailureBody
	if err := json.Unmarshal(loadReviewObligationWire(t).FailureReport, &report); err != nil {
		t.Fatalf("setup: decode golden failure report: %v", err)
	}
	return &obligationPrompt{s: s, au: au, rr: rr, runRow: runRow, stage: stage, priv: priv, report: report}
}

func (f *obligationPrompt) append(t *testing.T, category string, payload []byte) {
	t.Helper()
	stageID := f.stage.ID
	if _, err := f.au.AppendChained(context.Background(), audit.ChainAppendParams{RunID: f.runRow.ID, StageID: &stageID, Category: category, Payload: payload}); err != nil {
		t.Fatalf("setup: append %s: %v", category, err)
	}
}

// coords is the golden report's checkpoint coordinates.
func (f *obligationPrompt) coords() pushCheckpointPayload {
	r := f.report
	return pushCheckpointPayload{Branch: r.Branch, HeadSHA: r.HeadSHA, BaseSHA: r.BaseSHA, VerifiedTreeSHA: r.VerifiedTreeSHA, PRTitle: r.Title, PRBody: r.Body}
}

// requiredCarrier records a known-required report the way the route does: a
// checkpoint-less pull_request_failed, then the separate category strictly newer.
func (f *obligationPrompt) requiredCarrier(t *testing.T, kind string) {
	t.Helper()
	f.append(t, "pull_request_failed", []byte(`{"category":"C","reason":"open pull request failed"}`))
	f.s.recordReviewObligationCheckpoint(context.Background(), f.runRow.ID, f.stage.ID, kind, f.coords(), f.report.ReviewObligation, audit.ActorSystem, nil)
}

// plainCarrier records a checkpoint under its own kind's category, with extra keys
// on the checkpoint: a known-none marker, or none at all for a legacy row.
func (f *obligationPrompt) plainCarrier(t *testing.T, kind string, extra map[string]any) {
	t.Helper()
	r := f.report
	checkpoint := map[string]any{"branch": r.Branch, "head_sha": r.HeadSHA, "base_sha": r.BaseSHA, "verified_tree_sha": r.VerifiedTreeSHA}
	for k, v := range extra {
		checkpoint[k] = v
	}
	payload := recoveryPayload(t, map[string]any{"resume_kind": kind, "push_checkpoint": checkpoint})
	switch kind {
	case resumeKindPROpen:
		f.append(t, "pull_request_failed", payload)
	case resumeKindPush:
		f.append(t, "pull_request_failed", []byte(`{"category":"C","reason":"push failed"}`))
		f.append(t, CategoryPushResumeCheckpoint, payload)
	case resumeKindReverify:
		f.append(t, "pull_request_failed", []byte(`{"category":"C","reason":"verify failed"}`))
		f.append(t, CategoryVerifyResumeCheckpoint, payload)
	default:
		t.Fatalf("setup: unknown carrier kind %q", kind)
	}
}

// knownNone is a known-none marker bound to the golden head.
func (f *obligationPrompt) knownNone() map[string]any {
	return map[string]any{"review_obligation": reviewObligation{HeadSHA: f.report.HeadSHA, StageAttempt: f.report.ReviewObligation.StageAttempt, SupplementalScopeExemptions: []scopeExemption{}}}
}

// exemptPark moves the stage out of a resolved park whose row carries the given
// parked payload, by construction rather than through the route.
func (f *obligationPrompt) exemptPark(t *testing.T, base string, parkedPayload []byte) {
	t.Helper()
	r := f.report
	f.stage.State = run.StageStatePending
	f.stage.ScopeCompletenessPark = &run.ScopeCompletenessPark{HeldCommitSHA: r.HeadSHA, RunBranch: r.Branch, BaseSHA: base, VerifiedTreeSHA: r.VerifiedTreeSHA}
	f.append(t, CategoryScopeCompletenessParked, parkedPayload)
	f.append(t, CategoryScopeCompletenessExempted, []byte(`{"decision":"exempt"}`))
}

// goldenParkedPayload is the golden's withheld park payload, the row a current
// backend writes for a known-required report.
func goldenParkedPayload(t *testing.T) []byte {
	t.Helper()
	var park struct {
		ParkedPayload json.RawMessage `json:"parked_payload"`
	}
	if err := json.Unmarshal(loadReviewObligationWire(t).KnownRequiredPark, &park); err != nil {
		t.Fatalf("setup: decode known_required_park: %v", err)
	}
	return park.ParkedPayload
}

// legacyParkedPayload is a park with a base and no obligation key.
func (f *obligationPrompt) legacyParkedPayload(t *testing.T) []byte {
	t.Helper()
	return recoveryPayload(t, map[string]any{"base_sha": f.report.BaseSHA, "head_sha": f.report.HeadSHA})
}

func (f *obligationPrompt) prompt(t *testing.T, caps string) map[string]json.RawMessage {
	t.Helper()
	return exemptBodyKeys(t, promptRequestWithCapabilities(t, f.s, f.stage.ID, f.priv, caps), "/prompt")
}

func (f *obligationPrompt) render(t *testing.T, caps string) map[string]json.RawMessage {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v0/stages/%s/prompt-render", f.stage.ID), nil)
	req.Header.Set(runnerCapabilitiesHeader, caps)
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	return exemptBodyKeys(t, w, "/prompt-render")
}

// discardReasons reads the verified_tree_discarded rows' reasons.
func (f *obligationPrompt) discardReasons(t *testing.T) []string {
	t.Helper()
	rows, err := f.au.ListForRunByCategory(context.Background(), f.runRow.ID, "verified_tree_discarded")
	if err != nil {
		t.Fatalf("list discard rows: %v", err)
	}
	var reasons []string
	for _, row := range rows {
		var payload struct {
			VerifiedTreeSHA string `json:"verified_tree_sha"`
			Reason          string `json:"reason"`
		}
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			t.Fatalf("decode discard row: %v", err)
		}
		if payload.VerifiedTreeSHA != f.report.VerifiedTreeSHA {
			t.Errorf("discard row names tree %q, want %q", payload.VerifiedTreeSHA, f.report.VerifiedTreeSHA)
		}
		reasons = append(reasons, payload.Reason)
	}
	return reasons
}

func assertDiscardReason(t *testing.T, f *obligationPrompt, want string) {
	t.Helper()
	if got := f.discardReasons(t); !slices.Equal(got, []string{want}) {
		t.Errorf("verified_tree_discarded reasons = %v, want [%s]", got, want)
	}
}

// assertObligationDeclined requires a total decline: no held-commit field at all.
func assertObligationDeclined(t *testing.T, keys map[string]json.RawMessage, why string) {
	t.Helper()
	assertNoResumeEmission(t, keys, why)
	if raw, ok := keys["held_commit_review_obligation"]; ok {
		t.Errorf("%s: held_commit_review_obligation must be absent, got %s", why, raw)
	}
}

// assertProvenNone requires a served resume carrying a known-none obligation.
func assertProvenNone(t *testing.T, keys map[string]json.RawMessage, wantHead string) {
	t.Helper()
	if string(keys["open_pr_from_held_commit"]) != "true" {
		t.Fatalf("resume not served: open_pr_from_held_commit = %s", keys["open_pr_from_held_commit"])
	}
	var obligation reviewObligation
	if err := json.Unmarshal(keys["held_commit_review_obligation"], &obligation); err != nil {
		t.Fatalf("decode served obligation %s: %v", keys["held_commit_review_obligation"], err)
	}
	if reviewObligationKnowledge(&obligation) != obligationKnownNone || obligation.HeadSHA != wantHead {
		t.Errorf("served obligation = %s, want known none at %s", keys["held_commit_review_obligation"], wantHead)
	}
}

// promptFieldsBytes rebuilds the golden's prompt_fields section from a response's
// raw values, for a byte comparison.
func promptFieldsBytes(keys map[string]json.RawMessage) string {
	return `{"held_commit_review_obligation":` + string(keys["held_commit_review_obligation"]) +
		`,"supports_review_obligation_resume":` + string(keys["supports_review_obligation_resume"]) + `}`
}

// armedListArtifactRepo fails artifact lists once its flag is set.
type armedListArtifactRepo struct {
	artifact.Repository
	armed *bool
}

func (r armedListArtifactRepo) ListForStage(ctx context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	if *r.armed {
		return nil, errors.New("artifact list failed")
	}
	return r.Repository.ListForStage(ctx, stageID)
}

// armOnCategoryAudit sets a flag when one category is first listed.
type armOnCategoryAudit struct {
	audit.Repository
	category string
	armed    *bool
}

func (a armOnCategoryAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == a.category {
		*a.armed = true
	}
	return a.Repository.ListForRunByCategory(ctx, runID, category)
}

// obligationParkRepo commits a park the way the Postgres verb does, so the real
// route's row reaches the real decision and prompt.
type obligationParkRepo struct{ *scopeParkDeciderRepo }

func (r obligationParkRepo) ParkScopeCompletenessAndAppend(ctx context.Context, stageID uuid.UUID, park run.ScopeCompletenessPark, p audit.ChainAppendParams) (*run.Stage, bool, error) {
	if _, err := r.au.AppendChained(ctx, p); err != nil {
		return nil, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.stagesByID[stageID]
	if !ok {
		return nil, false, run.ErrNotFound
	}
	st.State = run.StageStateAwaitingScopeDecision
	st.ScopeCompletenessPark = &park
	return st, true, nil
}

// TestNewestPushCheckpoint_ReviewObligationCarrier seeds through the real recorder,
// so the walk reads the payload the route writes.
func TestNewestPushCheckpoint_ReviewObligationCarrier(t *testing.T) {
	gating := specImplementGatingReviewers
	read := func(f *obligationPrompt) (pushCheckpointPayload, string) {
		return f.s.newestPushCheckpoint(context.Background(), f.runRow.ID, f.stage.ID)
	}
	t.Run("obligated_is_newest", func(t *testing.T) {
		for _, kind := range []string{resumeKindPROpen, resumeKindPush} {
			f := newObligationPrompt(t, gating)
			f.requiredCarrier(t, kind)
			cp, verdict := read(f)
			if verdict != checkpointResumable {
				t.Fatalf("%s: verdict = %q, want resumable", kind, verdict)
			}
			if cp.ResumeKind != kind {
				t.Errorf("kind = %q, want %q from the payload", cp.ResumeKind, kind)
			}
			if !reflect.DeepEqual(cp.ReviewObligation, f.report.ReviewObligation) {
				t.Errorf("obligation = %+v, want the recorded set", cp.ReviewObligation)
			}
		}
	})
	t.Run("newer_pull_request_opened_supersedes", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.requiredCarrier(t, resumeKindPROpen)
		f.append(t, "pull_request_opened", []byte(`{}`))
		if _, verdict := read(f); verdict != checkpointSuperseded {
			t.Errorf("verdict = %q, want superseded", verdict)
		}
	})
	t.Run("newer_checkpointless_failure_retires", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.requiredCarrier(t, resumeKindPROpen)
		f.append(t, "pull_request_failed", []byte(`{"category":"C","reason":"later"}`))
		if _, verdict := read(f); verdict != checkpointNone {
			t.Errorf("verdict = %q, want none: an ordinary failure retires the carrier", verdict)
		}
	})
	t.Run("newer_park_supersedes", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.requiredCarrier(t, resumeKindPROpen)
		f.append(t, CategoryScopeCompletenessParked, []byte(`{}`))
		if _, verdict := read(f); verdict != checkpointSuperseded {
			t.Errorf("verdict = %q, want superseded", verdict)
		}
	})
	t.Run("other_stage_ignored", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.s.recordReviewObligationCheckpoint(context.Background(), f.runRow.ID, uuid.New(), resumeKindPROpen, f.coords(), f.report.ReviewObligation, audit.ActorSystem, nil)
		if _, verdict := read(f); verdict != checkpointNone {
			t.Errorf("verdict = %q, want none", verdict)
		}
	})
	t.Run("unknown_resume_kind", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.requiredCarrier(t, "not_a_kind")
		_, resume := f.s.resolvePushCheckpointResume(context.Background(), f.runRow, f.stage, false, true, true, true, true)
		if resume {
			t.Fatal("an unknown kind must not resume")
		}
		assertDiscardReason(t, f, "unknown_resume_kind")
	})
	// reverify is a recognized kind, but never on this carrier: every capability
	// is advertised, so only the carrier's own kind check can refuse it.
	t.Run("recognized_reverify_kind_disallowed", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.requiredCarrier(t, resumeKindReverify)
		held, resume := f.s.resolvePushCheckpointResume(context.Background(), f.runRow, f.stage, false, true, true, true, true)
		if resume || held.resumeKind != "" {
			t.Fatalf("resume = %t kind = %q: a reverify obligation carrier must not resume", resume, held.resumeKind)
		}
		assertDiscardReason(t, f, "unknown_resume_kind")
	})
	t.Run("valid_kinds_resolve", func(t *testing.T) {
		for _, kind := range []string{resumeKindPROpen, resumeKindPush} {
			f := newObligationPrompt(t, gating)
			f.requiredCarrier(t, kind)
			held, resume := f.s.resolvePushCheckpointResume(context.Background(), f.runRow, f.stage, false, true, true, true, true)
			if !resume || held.resumeKind != kind {
				t.Errorf("%s: resume = %t kind = %q, want served as %s", kind, resume, held.resumeKind, kind)
			}
			if got := f.discardReasons(t); len(got) != 0 {
				t.Errorf("%s: discard reasons = %v, want none", kind, got)
			}
		}
	})
	// The legacy reverify carrier keeps its own category, which names the kind.
	t.Run("legacy_reverify_carrier_unchanged", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.plainCarrier(t, resumeKindReverify, nil)
		held, resume := f.s.resolvePushCheckpointResume(context.Background(), f.runRow, f.stage, false, true, true, true, true)
		if !resume || held.resumeKind != resumeKindReverify {
			t.Errorf("resume = %t kind = %q, want the legacy reverify carrier served", resume, held.resumeKind)
		}
	})
}

// TestAdmitHeldCommitObligation_Modes calls the admission directly, so each row's
// outcome is that arm alone.
func TestAdmitHeldCommitObligation_Modes(t *testing.T) {
	const otherHead = "ffffffffffffffffffffffffffffffffffffffff"
	required := func(f *obligationPrompt) *reviewObligation { return f.report.ReviewObligation }
	none := func(f *obligationPrompt) *reviewObligation {
		return &reviewObligation{HeadSHA: f.report.HeadSHA, StageAttempt: "recorded", SupplementalScopeExemptions: []scopeExemption{}}
	}
	cases := []struct {
		name       string
		spec       []byte
		caps       string
		obligation func(f *obligationPrompt) *reviewObligation
		kind       string
		edit       func(t *testing.T, f *obligationPrompt)
		noRecord   bool
		wantServed bool
		wantNone   bool
		wantKept   bool
		wantReason string
	}{
		{name: "known_empty_served", spec: specImplementGatingReviewers, caps: capableRunnerCapabilities, obligation: none, wantServed: true, wantKept: true},
		{name: "known_required_capable_served", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities, obligation: required, wantServed: true, wantKept: true},
		{name: "known_required_no_capability_declined", spec: specImplementGatingReviewers, caps: capableRunnerCapabilities, obligation: required, wantReason: "runner_review_obligation_capability_absent"},
		{
			name: "head_mismatch_declined", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities,
			obligation: func(f *obligationPrompt) *reviewObligation {
				o := *f.report.ReviewObligation
				o.HeadSHA = otherHead
				return &o
			},
			wantReason: "review_obligation_head_mismatch",
		},
		{name: "unknown_gating_declined", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities, wantReason: "review_obligation_unknown"},
		{
			name: "null_list_gating_declined", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities,
			obligation: func(f *obligationPrompt) *reviewObligation {
				return &reviewObligation{HeadSHA: otherHead, StageAttempt: "recorded"}
			},
			wantReason: "review_obligation_unknown",
		},
		{
			name: "unknown_plan_read_error_declined", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities,
			edit: func(_ *testing.T, f *obligationPrompt) {
				f.s.cfg.ArtifactRepo = failingListArtifactRepo{f.s.cfg.ArtifactRepo}
			},
			wantReason: "review_obligation_unknown",
		},
		{name: "unknown_advisory_served_none", spec: specImplementAdvisoryReviewers, caps: reviewObligationRunnerCapabilities, wantServed: true, wantNone: true},
		{
			name: "unknown_no_plan_served_none", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities,
			edit: func(_ *testing.T, f *obligationPrompt) {
				f.s.cfg.ArtifactRepo = newFakeArtifactRepo()
			},
			wantServed: true, wantNone: true,
		},
		{name: "reverify_absent_served_none", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities, kind: resumeKindReverify, wantServed: true, wantNone: true},
		{
			name: "child_push_absent_served_none", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities, kind: resumeKindPush,
			edit: func(_ *testing.T, f *obligationPrompt) {
				parent := uuid.New()
				f.runRow.DecomposedFrom = &parent
			},
			wantServed: true, wantNone: true,
		},
		{name: "preview_records_nothing", spec: specImplementGatingReviewers, caps: reviewObligationRunnerCapabilities, noRecord: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newObligationPrompt(t, tc.spec)
			if tc.edit != nil {
				tc.edit(t, f)
			}
			held := heldCommitResume{sha: f.report.HeadSHA, branch: f.report.Branch, resumeKind: tc.kind, discardTreeSHA: f.report.VerifiedTreeSHA}
			if tc.obligation != nil {
				held.reviewObligation = tc.obligation(f)
			}
			before := held.reviewObligation
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set(runnerCapabilitiesHeader, tc.caps)
			served := f.s.admitHeldCommitObligation(context.Background(), req, f.runRow, f.stage, &held, !tc.noRecord)
			if served != tc.wantServed {
				t.Fatalf("served = %t, want %t", served, tc.wantServed)
			}
			switch {
			case tc.wantReason != "":
				assertDiscardReason(t, f, tc.wantReason)
			default:
				if got := f.discardReasons(t); len(got) != 0 {
					t.Errorf("no row may be written here, got %v", got)
				}
			}
			if tc.wantKept && held.reviewObligation != before {
				t.Errorf("a known obligation is served as recorded, got %+v", held.reviewObligation)
			}
			if tc.wantNone {
				if reviewObligationKnowledge(held.reviewObligation) != obligationKnownNone {
					t.Fatalf("obligation = %+v, want proven none", held.reviewObligation)
				}
				if held.reviewObligation.HeadSHA != f.report.HeadSHA || held.reviewObligation.StageAttempt != run.StageAttemptToken(f.stage.DispatchedAt) {
					t.Errorf("proven none must bind this head and attempt: %+v", held.reviewObligation)
				}
			}
		})
	}
}

// TestStagePrompt_ServesReviewObligation drives each resume arm at each prompt site
// and compares the served fields to the golden byte for byte.
func TestStagePrompt_ServesReviewObligation(t *testing.T) {
	want := string(loadReviewObligationWire(t).PromptFields)
	checkpoint := func(t *testing.T, f *obligationPrompt) { f.requiredCarrier(t, resumeKindPROpen) }
	exempt := func(t *testing.T, f *obligationPrompt) { f.exemptPark(t, "", goldenParkedPayload(t)) }
	dispatch := func(t *testing.T, f *obligationPrompt) map[string]json.RawMessage {
		return f.prompt(t, reviewObligationRunnerCapabilities)
	}
	render := func(t *testing.T, f *obligationPrompt) map[string]json.RawMessage {
		return f.render(t, reviewObligationRunnerCapabilities)
	}
	for _, tc := range []struct {
		name  string
		seed  func(*testing.T, *obligationPrompt)
		fetch func(*testing.T, *obligationPrompt) map[string]json.RawMessage
	}{
		{"dispatch_checkpoint", checkpoint, dispatch},
		{"dispatch_exempt", exempt, dispatch},
		{"render_checkpoint", checkpoint, render},
		{"render_exempt", exempt, render},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newObligationPrompt(t, specImplementGatingReviewers)
			tc.seed(t, f)
			keys := tc.fetch(t, f)
			if string(keys["held_commit_sha"]) != `"`+f.report.HeadSHA+`"` {
				t.Fatalf("held_commit_sha = %s", keys["held_commit_sha"])
			}
			if got := promptFieldsBytes(keys); got != want {
				t.Errorf("prompt fields differ from the golden:\n got  %s\n want %s", got, want)
			}
		})
	}
	t.Run("flag_on_every_implement_response", func(t *testing.T) {
		f := newObligationPrompt(t, specImplementGatingReviewers)
		for name, keys := range map[string]map[string]json.RawMessage{
			"dispatch": f.prompt(t, capableRunnerCapabilities),
			"render":   f.render(t, capableRunnerCapabilities),
		} {
			if string(keys["supports_review_obligation_resume"]) != "true" {
				t.Errorf("%s: flag = %s, want true with nothing to resume", name, keys["supports_review_obligation_resume"])
			}
			if raw, ok := keys["held_commit_review_obligation"]; ok {
				t.Errorf("%s: no resume serves no obligation, got %s", name, raw)
			}
		}
	})
}

// TestStagePrompt_OldRunner_NonemptyObligation_TotalDecline: a runner lacking the
// capability gets no held-commit field at all, never a resume that drops the set.
func TestStagePrompt_OldRunner_NonemptyObligation_TotalDecline(t *testing.T) {
	t.Run("checkpoint", func(t *testing.T) {
		f := newObligationPrompt(t, specImplementGatingReviewers)
		f.requiredCarrier(t, resumeKindPROpen)
		assertObligationDeclined(t, f.prompt(t, capableRunnerCapabilities), "a four-token runner")
		assertDiscardReason(t, f, "runner_review_obligation_capability_absent")
	})
	t.Run("exempt_park", func(t *testing.T) {
		f := newObligationPrompt(t, specImplementGatingReviewers)
		f.exemptPark(t, "", goldenParkedPayload(t))
		assertObligationDeclined(t, f.prompt(t, capableRunnerCapabilities), "a four-token runner")
		assertDiscardReason(t, f, "runner_review_obligation_capability_absent")
	})
	t.Run("render_checkpoint_declines_with_no_row", func(t *testing.T) {
		f := newObligationPrompt(t, specImplementGatingReviewers)
		f.requiredCarrier(t, resumeKindPROpen)
		assertObligationDeclined(t, f.render(t, capableRunnerCapabilities), "a preview without the capability")
		if got := f.discardReasons(t); len(got) != 0 {
			t.Errorf("a preview must not write to the chain, got %v", got)
		}
	})
	t.Run("render_exempt_declines_with_no_row", func(t *testing.T) {
		f := newObligationPrompt(t, specImplementGatingReviewers)
		f.exemptPark(t, "", goldenParkedPayload(t))
		assertObligationDeclined(t, f.render(t, capableRunnerCapabilities), "a preview without the capability")
		if got := f.discardReasons(t); len(got) != 0 {
			t.Errorf("a preview must not write to the chain, got %v", got)
		}
	})
	t.Run("known_none_still_served", func(t *testing.T) {
		f := newObligationPrompt(t, specImplementGatingReviewers)
		f.plainCarrier(t, resumeKindPROpen, f.knownNone())
		assertProvenNone(t, f.prompt(t, capableRunnerCapabilities), f.report.HeadSHA)
		if got := f.discardReasons(t); len(got) != 0 {
			t.Errorf("a served resume discards nothing, got %v", got)
		}
	})
}

// TestStagePrompt_LegacyCarriers_Unchanged keeps today's held-commit fields for
// rows D9 leaves alone, plus only the marker that proves none.
func TestStagePrompt_LegacyCarriers_Unchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec []byte
		kind string
	}{
		{"no_workflow_spec", nil, resumeKindPROpen},
		{"advisory", specImplementAdvisoryReviewers, resumeKindPROpen},
		{"no_reviewers", specNoReviewers, resumeKindPush},
		{"reverify_on_gating", specImplementGatingReviewers, resumeKindReverify},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newObligationPrompt(t, tc.spec)
			f.plainCarrier(t, tc.kind, nil)
			keys := f.prompt(t, capableRunnerCapabilities)
			assertProvenNone(t, keys, f.report.HeadSHA)
			for key, want := range map[string]string{
				"held_commit_sha":      `"` + f.report.HeadSHA + `"`,
				"held_commit_branch":   `"` + f.report.Branch + `"`,
				"held_commit_base_sha": `"` + f.report.BaseSHA + `"`,
			} {
				if string(keys[key]) != want {
					t.Errorf("%s = %s, want %s", key, keys[key], want)
				}
			}
			if got := f.discardReasons(t); len(got) != 0 {
				t.Errorf("a served resume discards nothing, got %v", got)
			}
		})
	}
}

// TestStagePrompt_UnknownCarrier_WholeHandler fixes the rule over the real handler,
// rows and signed header: an unproved carrier on a gating or unreadable review is
// one full agent pass, and everything D9 proves none still resumes.
func TestStagePrompt_UnknownCarrier_WholeHandler(t *testing.T) {
	gating := specImplementGatingReviewers
	for _, tc := range []struct {
		name string
		spec []byte
		seed func(t *testing.T, f *obligationPrompt)
	}{
		{"gating_pr_open", gating, func(t *testing.T, f *obligationPrompt) { f.plainCarrier(t, resumeKindPROpen, nil) }},
		{"gating_push", gating, func(t *testing.T, f *obligationPrompt) { f.plainCarrier(t, resumeKindPush, nil) }},
		{"gating_exempt_park", gating, func(t *testing.T, f *obligationPrompt) { f.exemptPark(t, f.report.BaseSHA, f.legacyParkedPayload(t)) }},
		{"null_list_pr_open", gating, func(t *testing.T, f *obligationPrompt) {
			f.plainCarrier(t, resumeKindPROpen, map[string]any{"review_obligation": reviewObligation{HeadSHA: f.report.HeadSHA, StageAttempt: "a"}})
		}},
		{"spec_unparseable", gating, func(t *testing.T, f *obligationPrompt) {
			f.plainCarrier(t, resumeKindPROpen, nil)
			f.runRow.WorkflowSpec = []byte("version: [unterminated")
		}},
		{"plan_read_error", gating, func(t *testing.T, f *obligationPrompt) {
			// The handler refuses a plan fault of its own earlier, so the fault arms
			// at the resume resolver's first read: admission is what meets it.
			f.plainCarrier(t, resumeKindPROpen, nil)
			armed := false
			f.s.cfg.ArtifactRepo = armedListArtifactRepo{Repository: f.s.cfg.ArtifactRepo, armed: &armed}
			f.s.cfg.AuditRepo = armOnCategoryAudit{Repository: f.s.cfg.AuditRepo, category: "pull_request_failed", armed: &armed}
		}},
	} {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			f := newObligationPrompt(t, tc.spec)
			tc.seed(t, f)
			assertObligationDeclined(t, f.prompt(t, reviewObligationRunnerCapabilities), tc.name)
			assertDiscardReason(t, f, "review_obligation_unknown")
		})
	}
	for _, tc := range []struct {
		name string
		spec []byte
		seed func(t *testing.T, f *obligationPrompt)
		none bool
	}{
		{"advisory", specImplementAdvisoryReviewers, func(t *testing.T, f *obligationPrompt) { f.plainCarrier(t, resumeKindPROpen, nil) }, true},
		{"no_pass", specNoReviewers, func(t *testing.T, f *obligationPrompt) { f.plainCarrier(t, resumeKindPush, nil) }, true},
		{"reverify", gating, func(t *testing.T, f *obligationPrompt) { f.plainCarrier(t, resumeKindReverify, nil) }, true},
		{"known_none", gating, func(t *testing.T, f *obligationPrompt) { f.plainCarrier(t, resumeKindPROpen, f.knownNone()) }, true},
		{"known_required_capable", gating, func(t *testing.T, f *obligationPrompt) { f.requiredCarrier(t, resumeKindPush) }, false},
	} {
		t.Run("positive/"+tc.name, func(t *testing.T) {
			f := newObligationPrompt(t, tc.spec)
			tc.seed(t, f)
			keys := f.prompt(t, reviewObligationRunnerCapabilities)
			if string(keys["held_commit_sha"]) != `"`+f.report.HeadSHA+`"` {
				t.Fatalf("held_commit_sha = %s, want the resume served", keys["held_commit_sha"])
			}
			if tc.none {
				assertProvenNone(t, keys, f.report.HeadSHA)
			} else if got, want := promptFieldsBytes(keys), string(loadReviewObligationWire(t).PromptFields); got != want {
				t.Errorf("prompt fields = %s, want %s", got, want)
			}
			if got := f.discardReasons(t); len(got) != 0 {
				t.Errorf("a served resume discards nothing, got %v", got)
			}
		})
	}
	t.Run("positive/child_push", func(t *testing.T) {
		var au *exemptAuditFake
		s, _, stageID, priv := exemptPromptFixtureRun(t, nil, childPushCheckpointAudit(&au), func(r *run.Run) {
			parent := uuid.New()
			r.DecomposedFrom = &parent
			r.WorkflowSpec = specImplementGatingReviewers
		})
		keys := exemptBodyKeys(t, promptRequestWithCapabilities(t, s, stageID, priv, reviewObligationRunnerCapabilities), "/prompt")
		assertProvenNone(t, keys, checkpointHeadSHA)
		assertNoDiscardRow(t, au, "a served child resume")
	})
}

// TestResolveHeldCommitExemption_ReviewObligation reads the obligation and the third
// base rung off a resolved park.
func TestResolveHeldCommitExemption_ReviewObligation(t *testing.T) {
	gating, advisory := specImplementGatingReviewers, specImplementAdvisoryReviewers
	resolve := func(f *obligationPrompt) (heldCommitResume, bool) {
		return f.s.resolveHeldCommitExemption(context.Background(), f.runRow, f.stage, false)
	}
	t.Run("parked_required", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.exemptPark(t, "", goldenParkedPayload(t))
		held, ok := resolve(f)
		if !ok {
			t.Fatal("a withheld base resolves through the third rung")
		}
		if held.baseSHA != f.report.BaseSHA {
			t.Errorf("base = %q, want %q", held.baseSHA, f.report.BaseSHA)
		}
		if !reflect.DeepEqual(held.reviewObligation, f.report.ReviewObligation) {
			t.Errorf("obligation = %+v, want the parked set", held.reviewObligation)
		}
		if held.discardTreeSHA != f.report.VerifiedTreeSHA {
			t.Errorf("discard tree = %q, want the park's", held.discardTreeSHA)
		}
	})
	t.Run("parked_empty", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		payload := recoveryPayload(t, map[string]any{"base_sha": f.report.BaseSHA, "review_obligation": f.knownNone()["review_obligation"]})
		f.exemptPark(t, f.report.BaseSHA, payload)
		held, ok := resolve(f)
		if !ok || reviewObligationKnowledge(held.reviewObligation) != obligationKnownNone {
			t.Fatalf("resolved %t, obligation %+v; a known-none park stays resumable", ok, held.reviewObligation)
		}
		assertProvenNone(t, f.prompt(t, capableRunnerCapabilities), f.report.HeadSHA)
	})
	t.Run("parked_absent_gating_declined", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		f.exemptPark(t, f.report.BaseSHA, f.legacyParkedPayload(t))
		held, ok := resolve(f)
		if !ok || held.reviewObligation != nil {
			t.Fatalf("resolved %t, obligation %+v; no key is unknown", ok, held.reviewObligation)
		}
		assertObligationDeclined(t, f.prompt(t, reviewObligationRunnerCapabilities), "no key on a gating review")
		assertDiscardReason(t, f, "review_obligation_unknown")
	})
	t.Run("parked_absent_advisory_served", func(t *testing.T) {
		f := newObligationPrompt(t, advisory)
		f.exemptPark(t, f.report.BaseSHA, f.legacyParkedPayload(t))
		assertProvenNone(t, f.prompt(t, reviewObligationRunnerCapabilities), f.report.HeadSHA)
	})
	t.Run("parked_undecodable", func(t *testing.T) {
		t.Run("no_base_withheld", func(t *testing.T) {
			f := newObligationPrompt(t, gating)
			f.exemptPark(t, "", []byte(`{"review_obligation":"not an object","required_review_base_sha":"abc"}`))
			if _, ok := resolve(f); ok {
				t.Fatal("an undecodable obligation supplies no base")
			}
		})
		t.Run("base_present_is_unknown", func(t *testing.T) {
			f := newObligationPrompt(t, gating)
			f.exemptPark(t, f.report.BaseSHA, []byte(`{"review_obligation":"not an object"}`))
			if held, ok := resolve(f); !ok || held.reviewObligation != nil {
				t.Fatalf("resolved %t, obligation %+v; an undecodable key proves nothing", ok, held.reviewObligation)
			}
			assertObligationDeclined(t, f.prompt(t, reviewObligationRunnerCapabilities), "an undecodable key on a gating review")
			assertDiscardReason(t, f, "review_obligation_unknown")
		})
	})
}

// postPark drives the real scope_park route with the golden's coordinates.
func (f *obligationPrompt) postPark(t *testing.T, obligation *reviewObligation) {
	t.Helper()
	r := f.report
	body := recoveryPayload(t, map[string]any{
		"outcome": "scope_park", "branch": r.Branch, "head_sha": r.HeadSHA, "base_sha": r.BaseSHA,
		"verified_tree_sha": r.VerifiedTreeSHA, "missing_paths": []string{"backend/internal/foo/bar.go"},
		"title": r.Title, "body": r.Body, "review_obligation": obligation,
	})
	if w := shipPRRequest(t, f.s, f.runRow.ID, f.stage.ID, f.priv, body, ""); w.Code != http.StatusOK {
		t.Fatalf("setup: park status = %d:\n%s", w.Code, w.Body.String())
	}
}

// TestExemptPark_KnownRequired_ResumesWithObligation drives the real park route,
// the real exempt decision and the signed prompt: the withheld base comes back only
// through the required key.
func TestExemptPark_KnownRequired_ResumesWithObligation(t *testing.T) {
	gating := specImplementGatingReviewers
	parkedAndExempted := func(t *testing.T) *obligationPrompt {
		t.Helper()
		f := newObligationPrompt(t, gating)
		f.postPark(t, f.report.ReviewObligation)
		if f.stage.ScopeCompletenessPark == nil || f.stage.ScopeCompletenessPark.BaseSHA != "" {
			t.Fatalf("setup: park row = %+v, want its base withheld", f.stage.ScopeCompletenessPark)
		}
		if w := postScopeCompletenessDecision(t, f.s, f.runRow.ID, `{"decision":"exempt","reason":"operator accepted"}`, operatorWriteStages); w.Code != http.StatusOK {
			t.Fatalf("setup: exempt status = %d:\n%s", w.Code, w.Body.String())
		}
		return f
	}
	t.Run("served", func(t *testing.T) {
		f := parkedAndExempted(t)
		keys := f.prompt(t, reviewObligationRunnerCapabilities)
		if string(keys["held_commit_base_sha"]) != `"`+f.report.BaseSHA+`"` {
			t.Errorf("held_commit_base_sha = %s, want the value from required_review_base_sha", keys["held_commit_base_sha"])
		}
		if string(keys["open_pr_from_held_commit"]) != "true" || string(keys["held_commit_sha"]) != `"`+f.report.HeadSHA+`"` {
			t.Errorf("held-commit fields not served: %s %s", keys["open_pr_from_held_commit"], keys["held_commit_sha"])
		}
		if got, want := promptFieldsBytes(keys), string(loadReviewObligationWire(t).PromptFields); got != want {
			t.Errorf("prompt fields = %s, want %s", got, want)
		}
	})
	t.Run("old_runner_total_decline", func(t *testing.T) {
		f := parkedAndExempted(t)
		assertObligationDeclined(t, f.prompt(t, capableRunnerCapabilities), "a four-token runner")
		assertDiscardReason(t, f, "runner_review_obligation_capability_absent")
	})
	withPayload := func(t *testing.T, payload []byte) *obligationPrompt {
		t.Helper()
		f := newObligationPrompt(t, gating)
		f.exemptPark(t, "", payload)
		return f
	}
	declinedNoBase := func(t *testing.T, f *obligationPrompt) {
		t.Helper()
		if held, ok := f.s.resolveHeldCommitExemption(context.Background(), f.runRow, f.stage, false); ok {
			t.Fatalf("resolved base %q; this park has no usable base", held.baseSHA)
		}
		assertObligationDeclined(t, f.prompt(t, reviewObligationRunnerCapabilities), "no usable base")
	}
	t.Run("head_mismatch_declined", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		other := *f.report.ReviewObligation
		other.HeadSHA = "ffffffffffffffffffffffffffffffffffffffff"
		declinedNoBase(t, withPayload(t, recoveryPayload(t, map[string]any{"required_review_base_sha": f.report.BaseSHA, "review_obligation": other})))
	})
	t.Run("missing_key_declined", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		declinedNoBase(t, withPayload(t, recoveryPayload(t, map[string]any{"review_obligation": f.report.ReviewObligation})))
	})
	t.Run("known_none_key_ignored", func(t *testing.T) {
		f := newObligationPrompt(t, gating)
		declinedNoBase(t, withPayload(t, recoveryPayload(t, map[string]any{"required_review_base_sha": f.report.BaseSHA, "review_obligation": f.knownNone()["review_obligation"]})))
	})
	t.Run("fixup_refused", func(t *testing.T) {
		f := parkedAndExempted(t)
		if _, ok := f.s.resolveHeldCommitExemption(context.Background(), f.runRow, f.stage, true); ok {
			t.Fatal("a fix-up dispatch re-invokes the agent")
		}
	})
	t.Run("child_refused", func(t *testing.T) {
		f := parkedAndExempted(t)
		parent := uuid.New()
		f.runRow.DecomposedFrom = &parent
		if _, ok := f.s.resolveHeldCommitExemption(context.Background(), f.runRow, f.stage, false); ok {
			t.Fatal("a decomposition child never opens a PR from the held commit")
		}
	})
	t.Run("build_required_refused", func(t *testing.T) {
		f := parkedAndExempted(t)
		f.stage.ScopeCompletenessPark.BuildRequiredPaths = []string{"backend/internal/foo/bar.go"}
		if _, ok := f.s.resolveHeldCommitExemption(context.Background(), f.runRow, f.stage, false); ok {
			t.Fatal("a build-required park's tree is red")
		}
	})
}

// TestReviewObligation_ReportToPromptSeam_Golden crosses the real report route and
// the real prompt with only the golden's bytes between them.
func TestReviewObligation_ReportToPromptSeam_Golden(t *testing.T) {
	f := newObligationPrompt(t, specImplementGatingReviewers)
	sections := loadReviewObligationWire(t)
	if w := shipPRRequest(t, f.s, f.runRow.ID, f.stage.ID, f.priv, sections.FailureReport, ""); w.Code != http.StatusOK {
		t.Fatalf("failure report status = %d:\n%s", w.Code, w.Body.String())
	}
	f.stage.State = run.StageStatePending
	keys := f.prompt(t, reviewObligationRunnerCapabilities)
	if got, want := promptFieldsBytes(keys), string(sections.PromptFields); got != want {
		t.Errorf("prompt fields differ from the golden:\n got  %s\n want %s", got, want)
	}
	if string(keys["held_commit_sha"]) != `"`+f.report.HeadSHA+`"` || string(keys["held_commit_base_sha"]) != `"`+f.report.BaseSHA+`"` {
		t.Errorf("coordinates not served: %s %s", keys["held_commit_sha"], keys["held_commit_base_sha"])
	}
}

// TestReviewObligation_RepeatedResumeFailures_RetainThroughBackend repeats report
// and prompt across three failed resumes, each on its own attempt: the set and head
// never change, and the retained report stays bound to the attempt it reports from.
func TestReviewObligation_RepeatedResumeFailures_RetainThroughBackend(t *testing.T) {
	f := newObligationPrompt(t, specImplementGatingReviewers)
	served := f.report.ReviewObligation
	for i := range 3 {
		token := run.StageAttemptToken(f.stage.DispatchedAt)
		report := f.report
		report.ReviewObligation = &reviewObligation{HeadSHA: served.HeadSHA, StageAttempt: token, SupplementalScopeExemptions: served.SupplementalScopeExemptions}
		f.stage.State = run.StageStateRunning
		if w := shipPRRequest(t, f.s, f.runRow.ID, f.stage.ID, f.priv, recoveryPayload(t, report), ""); w.Code != http.StatusOK {
			t.Fatalf("cycle %d: failure report status = %d:\n%s", i, w.Code, w.Body.String())
		}
		next := f.stage.DispatchedAt.Add(time.Minute)
		f.stage.DispatchedAt = &next
		f.stage.State = run.StageStatePending
		keys := f.prompt(t, reviewObligationRunnerCapabilities)
		var got reviewObligation
		if err := json.Unmarshal(keys["held_commit_review_obligation"], &got); err != nil {
			t.Fatalf("cycle %d: decode served obligation %s: %v", i, keys["held_commit_review_obligation"], err)
		}
		if got.HeadSHA != f.report.HeadSHA || got.StageAttempt != token || !reflect.DeepEqual(got.SupplementalScopeExemptions, f.report.ReviewObligation.SupplementalScopeExemptions) {
			t.Errorf("cycle %d: served %+v, want the set retained at the recorded head and attempt %s", i, got, token)
		}
		served = &got
	}
	if got := f.discardReasons(t); len(got) != 0 {
		t.Errorf("no resume here was declined, got %v", got)
	}
}

// TestGetStagePrompt_Acceptance_LateIntegrationBeatsOlderReportedHead reads the
// REST prompt (#4874): a reported head at sequence 20 and a LATER integration
// row at 30 serve the integration head; a reported head at 40 serves itself.
func TestGetStagePrompt_Acceptance_LateIntegrationBeatsOlderReportedHead(t *testing.T) {
	const reported = "c000000000000000000000000000000000000020"
	const lateMerge = "2f00000000000000000000000000000000000030"
	const newerReported = "c000000000000000000000000000000000000040"
	for _, tc := range []struct {
		name string
		rows func(runID, stageID uuid.UUID) []*audit.Entry
		want string
	}{
		{"a late integration row beats an older reported head", func(runID, stageID uuid.UUID) []*audit.Entry {
			r := makeReportedHeadEntry(runID, stageID, "acceptance_scenarios_pushed", reported, time.Now().Add(time.Hour))
			r.Sequence = 20
			return []*audit.Entry{r, makeIntegrationCommitEntry(runID, 30, lateMerge)}
		}, lateMerge},
		{"a newer reported head beats the integration row", func(runID, stageID uuid.UUID) []*audit.Entry {
			r := makeReportedHeadEntry(runID, stageID, "acceptance_scenarios_pushed", newerReported, time.Now().Add(-time.Hour))
			r.Sequence = 40
			return []*audit.Entry{makeIntegrationCommitEntry(runID, 30, lateMerge), r}
		}, newerReported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
			au := s.cfg.AuditRepo.(*auditFake)
			au.seeded = append(au.seeded, tc.rows(runID, acceptanceStageID)...)
			w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.AcceptanceExpectedHeadSHA != tc.want {
				t.Errorf("acceptance_expected_head_sha = %q, want %q", resp.AcceptanceExpectedHeadSHA, tc.want)
			}
		})
	}
}

// branchPRRunRepo wraps promptRunRepo, counting GetRun calls and optionally
// answering (nil, nil) or a transport error, so the PR-number fallback's
// lookup scope and nil-safety are observable.
type branchPRRunRepo struct {
	*promptRunRepo
	calls     int
	answerNil bool
	err       error
}

func (r *branchPRRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	if r.answerNil {
		return nil, nil
	}
	return r.promptRunRepo.GetRun(ctx, id)
}

// TestResolveAcceptanceRunBranchAndPR_DecomposedParent pins the decomposed
// parent's consolidated branch and PR number (#4874), the lookup scope and
// every failure answer. Each call goes through a recover helper so a nil
// dereference is a reached assertion, not a dead test binary.
func TestResolveAcceptanceRunBranchAndPR_DecomposedParent(t *testing.T) {
	const ledgerBranch = "fishhawk/run-ledger01"
	prURL := func(n int) *string { u := fmt.Sprintf("https://github.com/acme/widgets/pull/%d", n); return &u }
	integration := func(runID uuid.UUID) *audit.Entry {
		return makeIntegrationCommitEntry(runID, 10, "2f00000000000000000000000000000000000010")
	}
	ledgerRow := func(runID uuid.UUID, cat string, seq int64, fields map[string]any) *audit.Entry {
		p, _ := json.Marshal(fields)
		rid := runID
		return &audit.Entry{ID: uuid.New(), RunID: &rid, Category: cat, Sequence: seq, Timestamp: time.Now().UTC(), Payload: p}
	}
	type fixture struct {
		rows      func(runID uuid.UUID) []*audit.Entry
		noRunRepo bool
		runURL    *string
		missing   bool // run absent -> run.ErrNotFound
		answerNil bool
		getErr    error
		intErr    bool
	}
	cases := []struct {
		name       string
		fx         fixture
		wantBranch func(runID uuid.UUID) string
		wantPR     int
		wantCalls  int
		wantWarn   bool
	}{
		{"fan-in rows and a real PR URL", fixture{rows: func(r uuid.UUID) []*audit.Entry { return []*audit.Entry{integration(r)} }, runURL: prURL(4242)},
			orchestrator.ConsolidatedBranch, 4242, 1, false},
		{"an integration read error omits both", fixture{rows: func(r uuid.UUID) []*audit.Entry { return []*audit.Entry{integration(r)} }, runURL: prURL(4242), intErr: true},
			func(uuid.UUID) string { return "" }, 0, 0, true},
		{"no ledger and no fan-in rows never reach RunRepo", fixture{rows: func(uuid.UUID) []*audit.Entry { return nil }, runURL: prURL(4242)},
			func(uuid.UUID) string { return "" }, 0, 0, false},
		{"fan-in rows with no RunRepo", fixture{rows: func(r uuid.UUID) []*audit.Entry { return []*audit.Entry{integration(r)} }, noRunRepo: true},
			func(uuid.UUID) string { return "" }, 0, 0, true},
		{"fan-in rows with a missing run", fixture{rows: func(r uuid.UUID) []*audit.Entry { return []*audit.Entry{integration(r)} }, missing: true},
			func(uuid.UUID) string { return "" }, 0, 1, true},
		{"fan-in rows with GetRun answering (nil, nil)", fixture{rows: func(r uuid.UUID) []*audit.Entry { return []*audit.Entry{integration(r)} }, answerNil: true},
			func(uuid.UUID) string { return "" }, 0, 1, true},
		{"fan-in rows with a GetRun transport error", fixture{rows: func(r uuid.UUID) []*audit.Entry { return []*audit.Entry{integration(r)} }, getErr: errors.New("run store down")},
			func(uuid.UUID) string { return "" }, 0, 1, true},
		{"fan-in rows and a run with no URL (the fixture's shape)", fixture{rows: func(r uuid.UUID) []*audit.Entry { return []*audit.Entry{integration(r)} }},
			orchestrator.ConsolidatedBranch, 0, 1, false},
		{"ledger branch and ledger PR never reach RunRepo", fixture{rows: func(r uuid.UUID) []*audit.Entry {
			return []*audit.Entry{ledgerRow(r, "pull_request_opened", 5, map[string]any{"head_sha": "h", "branch": ledgerBranch, "pr_number": 7})}
		}, runURL: prURL(4242)},
			func(uuid.UUID) string { return ledgerBranch }, 7, 0, false},
		{"ledger branch and ledger PR with no RunRepo", fixture{rows: func(r uuid.UUID) []*audit.Entry {
			return []*audit.Entry{ledgerRow(r, "pull_request_opened", 5, map[string]any{"head_sha": "h", "branch": ledgerBranch, "pr_number": 7})}
		}, noRunRepo: true},
			func(uuid.UUID) string { return ledgerBranch }, 7, 0, false},
		{"ledger branch with no PR row reads the run URL (parent after a fix-up)", fixture{rows: func(r uuid.UUID) []*audit.Entry {
			return []*audit.Entry{ledgerRow(r, "fixup_pushed", 5, map[string]any{"head_sha": "h", "branch": ledgerBranch})}
		}, runURL: prURL(4242)},
			func(uuid.UUID) string { return ledgerBranch }, 4242, 1, false},
		{"ledger branch with no PR row and no RunRepo keeps today's answer", fixture{rows: func(r uuid.UUID) []*audit.Entry {
			return []*audit.Entry{ledgerRow(r, "fixup_pushed", 5, map[string]any{"head_sha": "h", "branch": ledgerBranch})}
		}, noRunRepo: true},
			func(uuid.UUID) string { return ledgerBranch }, 0, 0, true},
		{"ledger branch with no PR row and a read error keeps today's answer", fixture{rows: func(r uuid.UUID) []*audit.Entry {
			return []*audit.Entry{ledgerRow(r, "fixup_pushed", 5, map[string]any{"head_sha": "h", "branch": ledgerBranch})}
		}, getErr: errors.New("run store down")},
			func(uuid.UUID) string { return ledgerBranch }, 0, 1, true},
		{"ledger branch with no PR row and (nil, nil) keeps today's answer", fixture{rows: func(r uuid.UUID) []*audit.Entry {
			return []*audit.Entry{ledgerRow(r, "fixup_pushed", 5, map[string]any{"head_sha": "h", "branch": ledgerBranch})}
		}, answerNil: true},
			func(uuid.UUID) string { return ledgerBranch }, 0, 1, true},
	}
	const warnMsg = "prompt: resolve acceptance pull request number from the run failed"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			au := newAuditFake()
			au.seeded = append(au.seeded, tc.fx.rows(runID)...)
			if tc.fx.intErr {
				au.listByCategoryErrCategory = lineageIntegrationCommitCategory
			}
			inner := newPromptRunRepo()
			if !tc.fx.missing {
				inner.getRuns[runID] = &run.Run{ID: runID, PullRequestURL: tc.fx.runURL}
			}
			rr := &branchPRRunRepo{promptRunRepo: inner, answerNil: tc.fx.answerNil, err: tc.fx.getErr}
			cfg := Config{Addr: "127.0.0.1:0", AuditRepo: au}
			if !tc.fx.noRunRepo {
				cfg.RunRepo = rr
			}
			s := New(cfg)
			buf := captureLogger(s)
			branch, pr, panicked := func() (b string, n int, p any) {
				defer func() { p = recover() }()
				b, n = s.resolveAcceptanceRunBranchAndPR(context.Background(), runID, stageID)
				return b, n, nil
			}()
			if panicked != nil {
				t.Fatalf("resolveAcceptanceRunBranchAndPR panicked (a nil dereference reached): %v", panicked)
			}
			if want := tc.wantBranch(runID); branch != want || pr != tc.wantPR {
				t.Errorf("= (%q, %d), want (%q, %d)", branch, pr, want, tc.wantPR)
			}
			if rr.calls != tc.wantCalls {
				t.Errorf("GetRun calls = %d, want %d", rr.calls, tc.wantCalls)
			}
			logs := buf.String()
			gotWarn := strings.Contains(logs, warnMsg) || strings.Contains(logs, "prompt: list integration audit entries failed; omitting acceptance run branch")
			if gotWarn != tc.wantWarn {
				t.Errorf("WARN logged = %v, want %v:\n%s", gotWarn, tc.wantWarn, logs)
			}
			if tc.wantWarn && strings.Contains(logs, warnMsg) {
				for _, attr := range []string{"run_id=" + runID.String(), "stage_id=" + stageID.String(), "error="} {
					if !strings.Contains(logs, attr) {
						t.Errorf("PR-number WARN missing %q:\n%s", attr, logs)
					}
				}
			}
		})
	}
	// The consolidated branch by literal, not only by helper.
	runID := uuid.New()
	if got, want := orchestrator.ConsolidatedBranch(runID), "fishhawk/run-"+runID.String()[:8]+"-consolidated"; got != want {
		t.Errorf("ConsolidatedBranch = %q, want the literal %q", got, want)
	}
}

// Run-context verify rule sentinels (#5148). The handler tests below pin the
// cross-boundary seam: workflow spec → resolveVerifyConfig → handler →
// Trigger.VerifyGateConfigured → rendered implement prompt.
const (
	runContextGateSentinel   = "do NOT run the project's full verify gate yourself"
	runContextNoGateSentinel = "this stage has no runner verify gate configured"
)

// renderPromptForSpec drives the unsigned /prompt-render handler for an
// implement stage whose run snapshot carries spec, and returns the prompt.
func renderPromptForSpec(t *testing.T, spec string) string {
	t.Helper()
	s, rr, _, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	rr.runRow = &run.Run{
		ID: runID, Repo: "x/y", WorkflowID: "feature_change",
		TriggerSource: run.TriggerCLI, WorkflowSpec: []byte(spec),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+stageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.Prompt
}

// TestGetStagePromptRender_RunContextVerifyRule_GateConfigured: a spec
// declaring executor.verify.command renders the configured-gate arm on the
// unsigned preview.
func TestGetStagePromptRender_RunContextVerifyRule_GateConfigured(t *testing.T) {
	p := renderPromptForSpec(t, specWithVerifyYAML)
	if !strings.Contains(p, runContextGateSentinel) {
		t.Errorf("prompt-render with executor.verify lacks %q", runContextGateSentinel)
	}
	if strings.Contains(p, runContextNoGateSentinel) {
		t.Errorf("prompt-render with executor.verify carries the fail-closed arm %q", runContextNoGateSentinel)
	}
}

// TestGetStagePromptRender_RunContextVerifyRule_NoGate: a spec with no
// executor.verify renders the fail-closed arm.
func TestGetStagePromptRender_RunContextVerifyRule_NoGate(t *testing.T) {
	p := renderPromptForSpec(t, planStageSpecYAML30m)
	if !strings.Contains(p, runContextNoGateSentinel) {
		t.Errorf("prompt-render without executor.verify lacks the fail-closed arm %q", runContextNoGateSentinel)
	}
	if strings.Contains(p, runContextGateSentinel) {
		t.Errorf("prompt-render without executor.verify carries the configured-gate arm %q", runContextGateSentinel)
	}
}

// TestGetStagePrompt_RunContextVerifyRule_SignedGateConfigured: the signed
// /prompt endpoint the runner consumes renders the configured-gate arm.
func TestGetStagePrompt_RunContextVerifyRule_SignedGateConfigured(t *testing.T) {
	s, rr, sf, _ := newPromptServer(t)
	runID := uuid.New()
	stageID := uuid.New()
	priv, _ := sf.issue(t, runID)
	rr.runRow = &run.Run{
		ID: runID, Repo: "x/y", WorkflowID: "feature_change",
		TriggerSource: run.TriggerCLI, WorkflowSpec: []byte(specWithVerifyYAML),
	}
	rr.stage = &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}
	w := promptRequest(t, s, runID, stageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Prompt, runContextGateSentinel) {
		t.Errorf("signed prompt with executor.verify lacks %q", runContextGateSentinel)
	}
}

// TestGetStagePrompt_RunContextVerifyRule_ConflictResolutionFailsClosed (H1):
// the runner routes an implement stage carrying a conflict-resolution
// instruction to runConflictResolutionStage, which returns before every
// verify gate. So even with executor.verify declared, both prompt endpoints
// must render the fail-closed arm for such a pass. The fixture is identical to
// the GateConfigured tests except for the live conflict trigger, so the
// conflict override is the only thing that selects the fail-closed arm.
func TestGetStagePrompt_RunContextVerifyRule_ConflictResolutionFailsClosed(t *testing.T) {
	rr := newPromptRunRepo()
	sf := newSigningFake()
	art := newFakeArtifactRepo()
	runID := uuid.New()
	implStageID := uuid.New()
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}},
	}
	rr.getRuns[runID] = &run.Run{
		ID: runID, Repo: "o/r", WorkflowID: "feature_change",
		WorkflowSpec: []byte(specWithVerifyYAML),
	}
	rr.getStages[implStageID] = &run.Stage{ID: implStageID, RunID: runID, Type: run.StageTypeImplement}
	priv, _ := sf.issue(t, runID)
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: art,
		AuditRepo: &feedbackAuditRepo{byRunID: map[uuid.UUID][]*audit.Entry{runID: {
			conflictTriggerEntry(runID, implStageID, 1, "fishhawk/run-1", "main", "head1"),
		}}},
	})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	check := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200:\n%s", name, w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		if !resp.ConflictResolution {
			t.Fatalf("%s: conflict_resolution = false; fixture must carry a live trigger", name)
		}
		if resp.VerifyCommand == "" {
			t.Fatalf("%s: verify_command empty; fixture must declare executor.verify", name)
		}
		if !strings.Contains(resp.Prompt, runContextNoGateSentinel) {
			t.Errorf("%s: conflict-resolution pass lacks the fail-closed arm %q", name, runContextNoGateSentinel)
		}
		if strings.Contains(resp.Prompt, runContextGateSentinel) {
			t.Errorf("%s: conflict-resolution pass carries the configured-gate arm %q", name, runContextGateSentinel)
		}
	}
	check("signed /prompt", promptRequest(t, s, runID, implStageID, priv, ""))
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+implStageID.String()+"/prompt-render", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	check("unsigned /prompt-render", w)
}

// TestPrompt_SupportsAmendmentPark_AdvertisedOnBothServePaths (#5412): the
// BACKEND half of the amendment-park handshake is a BUILD capability, served as
// supports_amendment_park:true on the signed /prompt dispatch AND the unsigned
// /prompt-render preview of an implement stage. Counterfactual: drop the
// assignment on either path; that path's key is absent.
func TestPrompt_SupportsAmendmentPark_AdvertisedOnBothServePaths(t *testing.T) {
	s, runID, stageID, priv := exemptPromptFixture(t, nil, func(uuid.UUID) audit.Repository { return &exemptAuditFake{} })
	for name, w := range map[string]*httptest.ResponseRecorder{
		"/prompt":        promptRequest(t, s, runID, stageID, priv, ""),
		"/prompt-render": promptRenderRequest(t, s, stageID),
	} {
		keys := exemptBodyKeys(t, w, name)
		if raw, ok := keys["supports_amendment_park"]; !ok || string(raw) != "true" {
			t.Errorf("%s: supports_amendment_park = %s (present %v), want true", name, raw, ok)
		}
	}
}

// TestPrompt_AmendmentParkResumed_InvalidatesStaleExemption (#5412, approval
// condition 8): a park row carrying a held commit, run branch and base SHA, an
// OLDER scope_completeness_exempted entry and then a NEWER
// stage_amendment_park_resumed entry. The resume re-runs the agent from base,
// so the prompt must carry no held-commit fields. The control (the same fixture
// without the resumed entry) emits them, so the assertion discriminates the
// invalidator. Counterfactual: drop CategoryStageAmendmentParkResumed from
// scopeCompletenessDecisionInvalidatorCategories; the held-commit keys appear.
func TestPrompt_AmendmentParkResumed_InvalidatesStaleExemption(t *testing.T) {
	stageID := uuid.New() // placeholder; exemptPromptKeys rewrites StageID
	park := exemptPark()  // HeldCommitSHA, RunBranch and BaseSHA all set
	if park.HeldCommitSHA == "" || park.RunBranch == "" || park.BaseSHA == "" {
		t.Fatal("fixture: the park must carry a held commit, run branch and base SHA")
	}

	keys := exemptPromptKeys(t, park, []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
		scopeDecisionEntry(stageID, CategoryStageAmendmentParkResumed, 3), // NEWER
	}, nil)
	assertNoExemptKeys(t, keys, "an amendment-park resume that supersedes an earlier exempt on the same stage")

	controlKeys := exemptPromptKeys(t, exemptPark(), []*audit.Entry{
		scopeDecisionEntry(stageID, CategoryScopeCompletenessParked, 1),
		scopeDecisionEntry(stageID, CategoryScopeCompletenessExempted, 2),
	}, nil)
	if _, ok := controlKeys["open_pr_from_held_commit"]; !ok {
		t.Fatalf("control: the SAME fixture without the resumed entry must still emit the held-commit fields; got keys %v", controlKeys)
	}
}

// TestResolveDecidedCrewEscalations_WatchSentRulingIsAdvice (E116.4 / #5713,
// ADR-151 D2): a captain's ruling on a WATCH-sent escalation is advice to the
// watch, never binding plan text. Both roots are seeded BY CONSTRUCTION
// through Mailbox.Send (the schema admits a run-anchored watch escalation; the
// route never would) and decided over the real decide handler (user actor).
// The planner ruling is the control arm: the guard discriminates on the
// sender rather than dropping every ruling. Mutating `if
// p.Message.SenderRole == crewmessage.RoleWatch {` to `if false {` folds both.
func TestResolveDecidedCrewEscalations_WatchSentRulingIsAdvice(t *testing.T) {
	f := newCrewPG(t)
	ctx := context.Background()
	runID := f.seedRun(t, run.StageTypePlan)
	watchRow, err := f.mailbox.Send(ctx, crewmessage.SendParams{
		RawMessage: []byte(escalationDocFrom("watch", runAnchor(runID), "WATCH-ESCALATION-SUMMARY")),
		Actor:      crewmessage.Actor{Kind: audit.ActorAgent, Subject: "watch/kuhlman-labs/fishhawk"},
	})
	if err != nil {
		t.Fatalf("seed watch escalation: %v", err)
	}
	plannerSeq := seedRootEscalation(t, f, runID, "PLANNER-ESCALATION-SUMMARY")
	for _, seq := range []int64{watchRow.SentSequence, plannerSeq} {
		if w := f.decide(t, seq, "accepted", "RULING-REASON"); w.Code != http.StatusOK {
			t.Fatalf("decide %d status = %d; body = %s", seq, w.Code, w.Body.String())
		}
	}
	got := f.srv.resolveDecidedCrewEscalations(ctx, runID)
	if len(got) != 1 || got[0].Sequence != plannerSeq {
		t.Fatalf("folded rulings = %+v, want exactly the planner's (%d), never the watch's (%d)", got, plannerSeq, watchRow.SentSequence)
	}
}

// TestPrompt_SupportsPatchCoverageOutcome_AdvertisedOnBothServePaths (#5825):
// the BACKEND half of the patch-coverage outcome handshake is a BUILD
// capability, served as supports_patch_coverage_outcome:true on the signed
// /prompt dispatch AND the unsigned /prompt-render preview of an implement
// stage, and NOT on a non-implement stage. Counterfactual: drop the assignment
// on either path; that path's key is absent.
func TestPrompt_SupportsPatchCoverageOutcome_AdvertisedOnBothServePaths(t *testing.T) {
	s, runID, stageID, priv := exemptPromptFixture(t, nil, func(uuid.UUID) audit.Repository { return &exemptAuditFake{} })
	for name, w := range map[string]*httptest.ResponseRecorder{
		"/prompt":        promptRequest(t, s, runID, stageID, priv, ""),
		"/prompt-render": promptRenderRequest(t, s, stageID),
	} {
		keys := exemptBodyKeys(t, w, name)
		if raw, ok := keys["supports_patch_coverage_outcome"]; !ok || string(raw) != "true" {
			t.Errorf("%s: supports_patch_coverage_outcome = %s (present %v), want true", name, raw, ok)
		}
	}

	t.Run("non-implement stage does not advertise", func(t *testing.T) {
		noCharter := false
		s, runID, stageID, priv := exemptPromptFixtureRun(t, nil,
			func(uuid.UUID) audit.Repository { return &exemptAuditFake{} },
			func(r *run.Run) { r.RequiresCharter = &noCharter })
		rr, ok := s.cfg.RunRepo.(*promptRunRepo)
		if !ok {
			t.Fatalf("fixture: RunRepo is %T, want *promptRunRepo", s.cfg.RunRepo)
		}
		rr.stage.Type = run.StageTypePlan
		for name, w := range map[string]*httptest.ResponseRecorder{
			"/prompt":        promptRequest(t, s, runID, stageID, priv, ""),
			"/prompt-render": promptRenderRequest(t, s, stageID),
		} {
			keys := exemptBodyKeys(t, w, name)
			if _, ok := keys["implement_model"]; ok {
				t.Fatalf("%s: fixture guard: the plan-stage response carries implement_model, so it was served as an implement stage", name)
			}
			if raw, ok := keys["supports_patch_coverage_outcome"]; ok {
				t.Errorf("%s: a plan-stage response advertises supports_patch_coverage_outcome = %s; want absent", name, raw)
			}
		}
	})
}

// TestPlanPrompt_ModelRecommendationScopedToImplementExecutor_BothServePaths
// pins #6132 end-to-end across both the signed /prompt serve and the unsigned
// /prompt-render preview: a workflow whose implement stage inherits
// `defaults.executor.agent: antigravity` and `defaults.executor.model:
// gemini-4-hydrogen-low` serves identical Antigravity-scoped model guidance
// (without Claude model ID examples) on both endpoints.
func TestPlanPrompt_ModelRecommendationScopedToImplementExecutor_BothServePaths(t *testing.T) {
	noCharter := false
	agySpec := []byte(`version: "2"
defaults:
  executor:
    agent: antigravity
    model: gemini-4-hydrogen-low
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
      - id: implement
        type: implement
`)
	s, runID, stageID, priv := exemptPromptFixtureRun(t, nil,
		func(uuid.UUID) audit.Repository { return &exemptAuditFake{} },
		func(r *run.Run) {
			r.RequiresCharter = &noCharter
			r.WorkflowID = "feature_change"
			r.WorkflowSpec = agySpec
		})
	rr, ok := s.cfg.RunRepo.(*promptRunRepo)
	if !ok {
		t.Fatalf("fixture: RunRepo is %T, want *promptRunRepo", s.cfg.RunRepo)
	}
	rr.stage.Type = run.StageTypePlan

	served := map[string]string{}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"/prompt":        promptRequest(t, s, runID, stageID, priv, ""),
		"/prompt-render": promptRenderRequest(t, s, stageID),
	} {
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200; body = %s", name, w.Code, w.Body.String())
		}
		var body struct {
			Prompt string `json:"prompt"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode response: %v", name, err)
		}
		served[name] = body.Prompt
		for _, want := range []string{
			"The implement stage runs on `antigravity` (`agy`)",
			"executor.model: gemini-4-hydrogen-low",
			"do NOT recommend Claude or OpenAI model ids",
		} {
			if !strings.Contains(body.Prompt, want) {
				t.Errorf("%s: plan prompt missing %q", name, want)
			}
		}
		if strings.Contains(body.Prompt, "e.g. claude-opus-4-8") {
			t.Errorf("%s: antigravity plan prompt must not suggest claude-opus-4-8", name)
		}
	}
	if served["/prompt"] != served["/prompt-render"] {
		t.Errorf("/prompt and /prompt-render diverged for antigravity plan prompt")
	}
}

func TestPrompt_SupportsChildPRBodyStatus(t *testing.T) {
	for _, typ := range []run.StageType{run.StageTypeImplement, run.StageTypePlan} {
		t.Run(string(typ), func(t *testing.T) {
			s, id, sid, key := exemptPromptFixtureRun(t, nil, func(uuid.UUID) audit.Repository { return &exemptAuditFake{} }, func(r *run.Run) { off := false; r.RequiresCharter = &off })
			rr := s.cfg.RunRepo.(*promptRunRepo)
			rr.stage.Type = typ
			for name, w := range map[string]*httptest.ResponseRecorder{"preview": promptRenderRequest(t, s, sid), "signed": promptRequest(t, s, id, sid, key, "")} {
				keys := exemptBodyKeys(t, w, name)
				v, ok := keys["supports_child_pr_body_status"]
				if ok != (typ == run.StageTypeImplement) || (ok && string(v) != "true") {
					t.Fatalf("%s support bit wrong", name)
				}
			}
		})
	}
	for _, name := range []string{"live", "dispatched", "pending", "terminal", "standalone", "planProbe", "duplicateRun", "duplicateAttempt", "run", "attempt", "noAttempt", "version", "missing", "duplicate", "denied", "fallthrough", "changedStage", "wrongOwner"} {
		t.Run(name, func(t *testing.T) {
			s, rr, _, _ := newPromptServer(t)
			parent, id, sid := uuid.New(), uuid.New(), uuid.New()
			at := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
			rr.runRow = &run.Run{ID: id, Repo: "example/private", DecomposedFrom: &parent}
			rr.stage = &run.Stage{ID: sid, RunID: id, Type: run.StageTypeImplement, State: run.StageStateRunning, DispatchedAt: &at}
			req := httptest.NewRequest("HEAD", "/v0/stages/"+sid.String()+"/prompt-render", nil)
			h := req.Header
			h.Set("X-Fishhawk-Child-PR-Body", "v1")
			h.Set("X-Fishhawk-Child-Run", id.String())
			h.Set("X-Fishhawk-Stage-Attempt", at.Format(time.RFC3339))
			status := 200
			switch name {
			case "dispatched":
				rr.stage.State = run.StageStateDispatched
			case "pending":
				rr.stage.State = run.StageStatePending
			case "terminal":
				rr.stage.State = run.StageStateSucceeded
				status = 409
			case "standalone":
				rr.runRow.DecomposedFrom = nil
			case "duplicateRun":
				h.Add("X-Fishhawk-Child-Run", parent.String())
			case "duplicateAttempt":
				h.Add("X-Fishhawk-Stage-Attempt", "old")
			case "planProbe":
				rr.stage.Type = run.StageTypePlan
			case "run":
				h.Set("X-Fishhawk-Child-Run", parent.String())
			case "attempt":
				h.Set("X-Fishhawk-Stage-Attempt", "old")
			case "noAttempt":
				rr.stage.DispatchedAt = nil
				h.Del("X-Fishhawk-Stage-Attempt")
			case "version":
				h.Set(childPRHeader, "v2")
			case "missing":
				h.Del(childPRHeader)
			case "duplicate":
				h.Add(childPRHeader, "v2")
			case "denied", "fallthrough":
				rr.runRow.AccountID = "other"
				if name == "fallthrough" {
					s.cfg.RunRepo = &tracePROwner{Repository: rr}
				}
				status = 403
			case "changedStage":
				s.cfg.RunRepo = &tracePROwner{Repository: rr, mode: "changedStage"}
			case "wrongOwner":
				other := uuid.New()
				rr.getRuns[id] = &run.Run{ID: parent, DecomposedFrom: &other}
				h.Set("X-Fishhawk-Child-Run", parent.String())
			}
			before := rr.stage.State
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if w.Code != status || (w.Header().Get(childPRHeader) == "v1") != (name == "live" || name == "dispatched") {
				t.Fatalf("wrong probe status or echo HTTP %d", w.Code)
			}
			if rr.stage.State != before || (status == 200 && (w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "private, no-store")) {
				t.Fatal("probe rendered, cached or advanced")
			}
		})
	}
}

func (f *childWire) dispatch(t *testing.T, preview bool, version string) promptResponse {
	t.Helper()
	path := "/v0/stages/" + f.Stage.String() + "/prompt"
	if preview {
		path += "-render"
	}
	req := httptest.NewRequest("GET", path, nil)
	if !preview {
		req.Header.Set("X-Fishhawk-Signature", f.PromptSig)
	}
	req.Header.Set(runnerCapabilitiesHeader, trainRunnerCapabilities)
	if version != "" {
		req.Header.Set("X-Fishhawk-Child-PR-Body", version)
	}
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("prompt HTTP %d", w.Code)
	}
	for _, secret := range []string{"pr_body_copy", "pr_body_bundle_sha256", "pr_body_trace_attempt", "pr_body_sha256", f.Hash, f.Digest} {
		if bytes.Contains(w.Body.Bytes(), []byte(secret)) {
			t.Fatal("private proof in prompt")
		}
	}
	var got promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *childWire) redispatch(t *testing.T, at *time.Time) {
	t.Helper()
	f.stage.DispatchedAt = at
	// 0072 stamps the transition. Pin the dispatch clock after that trigger.
	f.exec(t, "UPDATE stages SET state='dispatched', failure_category=NULL,failure_reason=NULL WHERE id=$1", f.Stage)
	f.exec(t, "UPDATE stages SET dispatched_at=$1 WHERE id=$2", at, f.Stage)
}

func TestPrompt_ChildPRCheckpointAssociation(t *testing.T) {
	for _, name := range []string{"resume", "retry", "rearm", "omitted", "withheld", "legacy", "wrongVersion", "oldRunner", "changedText", "branch", "head", "base", "tree", "attempt", "intervening", "superseded", "noServe", "forgedPair", "forgedDigest", "forgedCopy", "forgedOrigin", "wrongRun", "wrongStage", "wrongAttempt", "changedCount", "falseDrop", "falseCut", "badStatus", "missingStatus", "bearerResume", "unknownPrior"} {
		t.Run(name, func(t *testing.T) {
			f := newChildWire(t)
			upload := f.upload(t)
			source := "checkpoint"
			switch name {
			case "retry":
				source = "aggressive_retry"
			case "omitted":
				source = "checkpoint_omitted"
			case "legacy", "wrongVersion", "oldRunner":
				source = "legacy_retry"
			}
			switch name {
			case "missingStatus", "unknownPrior":
				f.post(t, "checkpoint", func(m map[string]any) {
					for _, k := range []string{"pr_body_bundle_sha256", "pr_body_sha256", "pr_body_trace_attempt"} {
						delete(m, k)
					}
					m["pr_body_copy"] = "unknown"
					if name == "missingStatus" {
						delete(m, "pr_body_status")
					}
				})
			case "withheld":
				f.post(t, "checkpoint", func(m map[string]any) {
					for _, k := range []string{"body", "pr_body_raw_bytes", "pr_body_copy", "pr_body_trace_attempt", "pr_body_bundle_sha256", "pr_body_sha256"} {
						delete(m, k)
					}
					m["pr_body_status"] = "withheld"
				})
			default:
				f.post(t, source, nil)
			}
			cp, m := f.newest(t, CategoryPushResumeCheckpoint)
			matched := source == "checkpoint" && name != "withheld" && name != "missingStatus" && name != "unknownPrior"
			if matched && (m["pr_body_status"] != "truncated" || m["pr_body"] != f.Body[:8192]) {
				t.Fatal("raw clamp not carried")
			}
			if matched || name == "retry" {
				f.binding(t, cp, "checkpoint")
			}
			if source == "legacy_retry" {
				f.exec(t, `UPDATE runs SET issue_context='{"number":42,"title":"legacy issue","body":"example"}' WHERE id=$1`, f.Run)
			}
			f.redispatch(t, &f.B)
			preview := f.dispatch(t, true, "v1")
			f.assertRows(t, cp, "served", 0)
			if name == "noServe" {
				f.exec(t, "UPDATE stages SET state='running' WHERE id=$1", f.Stage)
			} else {
				version := "v1"
				switch name {
				case "wrongVersion":
					version = "v2"
				case "oldRunner":
					version = ""
				}
				got := f.dispatch(t, false, version)
				if version != "v1" {
					if got.HeldCommitPRBody == "" || got.HeldCommitPRBodyStatus != "" {
						t.Fatal("legacy synthesis changed")
					}
					f.assertRows(t, cp, "served", 0)
					return
				}
				if !got.OpenPRFromHeldCommit || got.HeldCommitPRBody != preview.HeldCommitPRBody || got.HeldCommitPRBodyStatus != preview.HeldCommitPRBodyStatus || !reflect.DeepEqual(got.HeldCommitPRBodyRawBytes, preview.HeldCommitPRBodyRawBytes) {
					t.Fatal("preview differs from signed dispatch")
				}
				if name == "legacy" {
					if got.HeldCommitPRBody != "" || got.HeldCommitPRBodyStatus != "" {
						t.Fatal("legacy checkpoint fabricated a handoff")
					}
				} else {
					f.assertRows(t, cp, "served", 1)
				}
				if name == "resume" || name == "retry" {
					fields := f.Served
					if name == "retry" {
						fields = f.Retry
					}
					var want promptResponse
					if err := json.Unmarshal([]byte(fields), &want); err != nil {
						t.Fatal(err)
					}
					if got.StageAttempt != want.StageAttempt || got.HeldCommitPRBody != want.HeldCommitPRBody || got.HeldCommitPRBodyStatus != want.HeldCommitPRBodyStatus || !reflect.DeepEqual(got.HeldCommitPRBodyRawBytes, want.HeldCommitPRBodyRawBytes) || !got.SupportsChildPRBodyStatus {
						t.Fatal("held projection differs from shared vector")
					}
				}
			}
			if name == "bearerResume" {
				var pr pullRequestBody
				if err := json.Unmarshal([]byte(f.Reports["resumed"].JSON), &pr); err != nil {
					t.Fatal(err)
				}
				if f.server.childHandoff(t.Context(), f.stage, &pr, "bearer").fields != nil {
					t.Fatal("unsigned resume accepted")
				}
				return
			}
			switch name {
			case "retry":
				f.post(t, "resume_after_retry", nil)
			case "unknownPrior":
				f.post(t, "resumed", func(m map[string]any) { m["pr_body_prior_status"] = "recorded"; m["pr_body_prior_bytes"] = 1 })
				e, fields := f.newest(t, "child_pushed")
				if fields["pr_body_prior_status"] != "truncated" || fields["pr_body_prior_bytes"] != float64(len(f.Body)) || f.server.childPRRecovery(t.Context(), e) != "unknown" {
					t.Fatal("runner overrode prior loss or manufactured proof")
				}
				return
			case "resume", "omitted":
				f.post(t, "resumed", nil)
			case "rearm", "tree", "withheld":
				if name == "rearm" {
					f.post(t, "rearm", nil)
				} else {
					f.post(t, "rearm", func(m map[string]any) {
						if name == "tree" {
							m["verified_tree_sha"] = f.Base
							return
						}
						delete(m, "body")
						delete(m, "pr_body_prior_bytes")
						m["pr_body_status"], m["pr_body_prior_status"], m["pr_body_raw_bytes"] = "absent", "withheld", 0
					})
				}
				newer, held := f.newest(t, CategoryPushResumeCheckpoint)
				if newer.ID == cp.ID {
					t.Fatal("missing new carrier")
				}
				if name == "tree" {
					if held["pr_body_status"] != nil {
						t.Fatal("foreign tree retained checkpoint status")
					}
					f.assertRows(t, newer, "checkpoint", 0)
					return
				}
				if name == "withheld" {
					if held["pr_body_status"] != "withheld" || held["pr_body_raw_bytes"] != nil {
						t.Fatal("withheld cause lost")
					}
					return
				}
				f.binding(t, newer, "checkpoint")
				f.redispatch(t, &f.C)
				next := f.dispatch(t, false, "v1")
				if next.HeldCommitPRBodyStatus != "truncated" || next.HeldCommitPRBodyRawBytes == nil || *next.HeldCommitPRBodyRawBytes != len(f.Body) {
					t.Fatal("re-arm lost original loss")
				}
				f.post(t, "resume_after_rearm", nil)
			default:
				if name == "intervening" {
					f.append(t, CategoryPushResumeCheckpoint, map[string]any{"push_checkpoint": m})
				}
				if name == "superseded" {
					f.append(t, "fixup_pushed", map[string]any{})
				}
				if name == "attempt" {
					f.exec(t, "UPDATE stages SET dispatched_at=$1 WHERE id=$2", f.C, f.Stage)
				}
				f.post(t, "resumed", func(m map[string]any) {
					switch name {
					case "changedText":
						m["body"] = f.Body[:8191] + "y"
					case "branch":
						m["branch"] = "changed"
					case "head":
						m["head_sha"] = f.Base
					case "base":
						m["base_sha"] = f.Head
					case "attempt":
						m["pr_body_report_attempt"] = f.C
					case "wrongRun":
						m["pr_body_run_id"] = f.Stage
					case "wrongStage":
						m["pr_body_stage_id"] = f.Run
					case "wrongAttempt":
						m["pr_body_report_attempt"] = f.A
					case "changedCount":
						m["pr_body_raw_bytes"] = 1
					case "forgedDigest":
						m["pr_body_sha256"] = f.Digest
					case "forgedCopy":
						m["pr_body_copy"] = "unavailable"
					case "forgedOrigin":
						m["pr_body_trace_attempt"] = f.A
					case "falseDrop":
						delete(m, "body")
						m["pr_body_status"] = "dropped_over_cap"
					case "falseCut":
						m["body"] = f.Body[:512] + orchestrator.ChildPRCutSuffix
						m["pr_body_status"] = "truncated"
					case "badStatus":
						m["pr_body_status"] = "unknown"
					case "forgedPair":
						m["pr_body_bundle_sha256"] = f.Hash
					case "legacy":
						delete(m, "body")
						m["pr_body_raw_bytes"] = 0
						m["pr_body_status"] = "absent"
					}
				})
			}
			e, fields := f.newest(t, "child_pushed")
			switch name {
			case "resume", "retry", "rearm":
				b := f.binding(t, e, "pushed")
				if b.UploadEntryID == nil || *b.UploadEntryID != upload.ID || b.UploadAttempt == nil || *b.UploadAttempt != f.A.Format(time.RFC3339) || b.Attempt == *b.UploadAttempt {
					t.Fatal("wrong origin")
				}
				want := "truncated"
				if name == "retry" {
					want = "dropped_over_cap"
				}
				if fields["pr_body_prior_status"] != want || fields["pr_body_prior_bytes"] != float64(len(f.Body)) {
					t.Fatal("prior loss lost")
				}
			case "omitted":
				if fields["pr_body_trace_unavailable"] != true {
					t.Fatal("known unavailability lost")
				}
			default:
				f.assertRows(t, e, "pushed", 0)
				if fields["pr_body_status"] != nil {
					t.Fatal("unproven resume promoted")
				}
			}
		})
	}
}

func TestChildPRCheckpointProjection(t *testing.T) {
	for _, name := range []string{"negative", "invalid", "ordinary"} {
		t.Run(name, func(t *testing.T) {
			n := -1
			cp := &pushCheckpointPayload{status: "not_valid", rawBytes: &n}
			resp := promptResponse{}
			if name == "ordinary" {
				cp = nil
				resp.HeldCommitPRBodyStatus = "prior"
			}
			(&Server{}).serveChildCheckpoint(nil, nil, &resp, cp, false)
			if name == "ordinary" {
				if resp.HeldCommitPRBodyStatus != "prior" {
					t.Fatal("ordinary prompt changed")
				}
			} else if resp.HeldCommitPRBodyStatus != "" || resp.HeldCommitPRBodyRawBytes != nil {
				t.Fatal("invalid checkpoint projection")
			}
		})
	}
}
