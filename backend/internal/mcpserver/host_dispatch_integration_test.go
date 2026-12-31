package mcpserver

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
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Fail only the post-admission confirmation, leaving the slot store and
// subsequent resolution on the same Postgres pool as the original fixture.
type failFirstConfirmation struct {
	runpkg.Repository
	calls atomic.Int32
}

func (r *failFirstConfirmation) ResolveRunnerKind(ctx context.Context, id uuid.UUID, kind string) (runpkg.RunnerKindResolution, error) {
	if r.calls.Add(1) == 1 {
		return runpkg.RunnerKindResolution{}, errors.New("injected confirmation failure")
	}
	return r.Repository.(interface {
		ResolveRunnerKind(context.Context, uuid.UUID, string) (runpkg.RunnerKindResolution, error)
	}).ResolveRunnerKind(ctx, id, kind)
}

func markerServer(t *testing.T, f *e2eSlotFixture, repo runpkg.Repository, store concurrency.Store) {
	t.Helper()
	s := server.New(server.Config{
		RunRepo: repo, AuditRepo: audit.NewPostgresRepository(f.pool), Concurrency: store,
		DefaultBranch: defaultbranch.Static("main"),
		APITokenRepo: &stubMCPAPITokens{tok: &apitoken.Token{
			ID: uuid.New(), Subject: "github:op", Scopes: []string{"read:runs", "write:runs", "write:approvals"}, PlainText: f.bearer,
		}},
	})
	handler := s.Handler()
	var prompts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/prompt") {
			prompts.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		if n := prompts.Load(); n != 0 {
			t.Errorf("expected no prompt requests, got %d", n)
		}
	})
	t.Cleanup(ts.Close)
	f.baseURL = ts.URL
	f.r.api = f.session()
}

// Operator observations use the repository or a separate session. Only
// requests from the caller under test pass through this transport.
type markerTransport struct {
	hostToolTrace
	beforeMarker           func() error
	loseReply, failReports bool
	replies                []string
}

func (tr *markerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	path := req.URL.Path
	tr.requests = append(tr.requests, req.Method+" "+path)
	marker := strings.HasSuffix(path, "/host-dispatch")
	if marker && tr.beforeMarker != nil {
		if err := tr.beforeMarker(); err != nil {
			return nil, err
		}
	}
	if tr.failReports && strings.HasSuffix(path, "/reap-failure") {
		return nil, errors.New("report unavailable")
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || !marker {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var wire struct {
		Transitioned *bool
		State        string `json:"stage_state"`
		Error        struct{ Code string }
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	result := wire.Error.Code
	if wire.Transitioned != nil {
		result = fmt.Sprintf("%t/%s", *wire.Transitioned, wire.State)
	}
	tr.replies = append(tr.replies, fmt.Sprintf("%d/%s", resp.StatusCode, result))
	if tr.loseReply {
		return nil, errors.New("lost completed marker response")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func (tr *markerTransport) expect(t *testing.T, replies ...string) {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	t.Logf("requests=%v marker replies=%v", tr.requests, tr.replies)
	if !reflect.DeepEqual(tr.replies, replies) {
		t.Errorf("want marker replies %v, got %v. Check server/docs/{dispatch,endpoints}.md, run/README.md, docs/ARCHITECTURE.md, docs/api/v0.{md,openapi.yaml}, site first-run and generated API reference", replies, tr.replies)
	}
	for _, req := range tr.requests {
		if strings.HasSuffix(req, "/prompt") {
			t.Errorf("unexpected prompt fetch %s", req)
		}
	}
}

type dispatchAttempt struct {
	stamp time.Time
	slot  concurrency.Status
}

func readDispatch(t *testing.T, f *e2eSlotFixture, st *runpkg.Stage, resolved, grouped bool, nonce string) dispatchAttempt {
	t.Helper()
	row, err := f.runRepo.GetRun(f.ctx, st.RunID)
	kind := runpkg.RunnerKindLocal
	if !resolved {
		kind = runpkg.RunnerKindGitHubActions // parkType's unresolved default hint
	}
	if err != nil || row.RunnerKindResolved != resolved || row.RunnerKind != kind {
		t.Fatalf("want resolved=%v, got run %+v, %v", resolved, row, err)
	}
	stage, err := f.runRepo.GetStage(f.ctx, st.ID)
	if err != nil || stage.RunID != st.RunID || stage.State != runpkg.StageStateDispatched || stage.DispatchedAt == nil || stage.DispatchedAt.IsZero() {
		t.Fatalf("expected dispatched attempt, got %+v, %v", stage, err)
	}
	slots, err := concurrency.NewPostgresStore(f.pool).StatusForStages(f.ctx, []uuid.UUID{st.ID})
	if err != nil {
		t.Fatal(err)
	}
	slot, held := slots[st.ID]
	if held != grouped || held && (slot.State != concurrency.SlotHeld || slot.Host != "e2e-host" ||
		slot.GroupKey != "local-implement:e2e-host" || slot.AdmissionNonce != nonce ||
		slot.AcquiredAt == nil || slot.HeldDispatchedAt == nil || !slot.HeldDispatchedAt.Equal(*stage.DispatchedAt)) {
		t.Fatalf("want holding=%v for stage %s at %v nonce %q, got %+v", grouped, st.ID, stage.DispatchedAt, nonce, slot)
	}
	t.Logf("stage=%s dispatched_at=%v routing=%s resolved=%t slot=%s group=%s", st.ID, stage.DispatchedAt, row.RunnerKind, resolved, slot.State, slot.GroupKey)
	return dispatchAttempt{*stage.DispatchedAt, slot}
}

func manualArgs(t *testing.T, st *runpkg.Stage) map[string]any {
	t.Helper()
	return map[string]any{"run_id": st.RunID.String(), "stage": string(st.Type), "workflow": "feature_change",
		"github_repo": "x/y", "working_dir": t.TempDir(), "push_and_open_pr": false}
}

func manualRefusal(t *testing.T, f *e2eSlotFixture, st *runpkg.Stage, verb, cause string) {
	t.Helper()
	res := callHostTool(t, f.r, verb, manualArgs(t, st), nil)
	if !res.IsError {
		t.Errorf("%s unexpectedly succeeded, want %s", verb, cause)
		return
	}
	checkDispatchText(t, toolResultText(t, res), cause, st.RunID.String(), st.ID.String(), "fishhawk_get_run_status")
}

func earlyManualRefusal(t *testing.T, f *e2eSlotFixture, st *runpkg.Stage, verb string) {
	t.Helper()
	replay := new(markerTransport)
	f.r.api.http.Transport = replay
	manualRefusal(t, f, st, verb, "already dispatched")
	replay.check(t, 2)
}

func TestConcurrencySlot_E2E_ReplayPreservesAdmission(t *testing.T) {
	for _, mode := range []string{"replay", "lost-response"} {
		t.Run(mode, func(t *testing.T) {
			lost := mode == "lost-response"
			f := newE2ESlotFixture(t)
			forbidNewSlotWaiter(t)
			st := f.park(t, nil)
			tr := &markerTransport{loseReply: lost}
			f.r.api.http.Transport = tr
			const verb = "fishhawk_dispatch_stage"
			want := 1
			if lost {
				manualRefusal(t, f, st, verb, "lost completed marker response")
				want = 0
			} else {
				var out DispatchStageOutput
				res := callHostTool(t, f.r, verb, manualArgs(t, st), &out)
				if res.IsError || out.StageID != st.ID.String() || out.ConcurrencySlot == nil || f.spawnCount(st) != 1 {
					t.Fatalf("first dispatch: %+v, starts %d", out, f.spawnCount(st))
				}
			}
			first := readDispatch(t, f, st, true, true, "")
			if !lost {
				other := f.session()
				observed := new(markerTransport)
				other.http.Transport = observed
				res, err := other.HostDispatchStage(f.ctx, st.RunID, st.ID)
				if err != nil || res == nil || res.Transitioned || res.Concurrency != nil || res.StageState != "dispatched" {
					t.Fatalf("second session: %+v, %v", res, err)
				}
				observed.expect(t, "200/false/dispatched")
			}
			earlyManualRefusal(t, f, st, verb)
			tr.check(t, -1, manualPosts(st, verb)...)
			tr.expect(t, "200/true/dispatched")
			if got := readDispatch(t, f, st, true, true, ""); !reflect.DeepEqual(first, got) || f.spawnCount(st) != want {
				t.Fatalf("before=%+v after=%+v starts=%d want %d", first, got, f.spawnCount(st), want)
			}
		})
	}
}

type confirmationMarker struct {
	slotMarker
	afterPoll        func()
	lookups, reports int
}

func (m *confirmationMarker) HostDispatchStageWithNonce(ctx context.Context, r, s uuid.UUID, nonce string) (*HostDispatchResult, error) {
	result, err := m.slotMarker.HostDispatchStageWithNonce(ctx, r, s, nonce)
	m.afterPoll()
	return result, err
}

func (m *confirmationMarker) GetRunStageWait(ctx context.Context, r, s uuid.UUID, wait int) (*RunStageWait, error) {
	m.lookups++
	return m.slotMarker.GetRunStageWait(ctx, r, s, wait)
}

func (m *confirmationMarker) ReportStageFailureFrom(ctx context.Context, r, s uuid.UUID, state string, execution int, category, reason, detail string, exit int) (*ReapFailureResult, error) {
	m.reports++
	return m.slotMarker.ReportStageFailureFrom(ctx, r, s, state, execution, category, reason, detail, exit)
}

// A received 500 gives a clean waiter no transport-loss evidence, even
// though the stage and its own nonce committed before confirmation failed.
func TestConcurrencySlot_E2E_Confirmation500ThenNoop(t *testing.T) {
	f := newE2ESlotFixture(t)
	st := f.park(t, nil)
	repo := &failFirstConfirmation{Repository: f.runRepo}
	markerServer(t, f, repo, concurrency.NewPostgresStore(f.pool))
	tr := new(markerTransport)
	f.r.api.http.Transport = tr
	nonce := newAdmissionNonce()
	var attempts []dispatchAttempt
	m := &confirmationMarker{slotMarker: f.r.api, afterPoll: func() {
		attempts = append(attempts, readDispatch(t, f, st, len(attempts) > 0, true, nonce))
	}}
	spec := f.waiterSpec(st, m, nonce)
	var log strings.Builder
	spec.logf = func(format string, args ...any) { fmt.Fprintf(&log, format, args...) }
	prepared := 0
	prepare := spec.prepare
	spec.prepare = func(res *HostDispatchResult) (slotSpawnInputs, error) {
		prepared++
		return prepare(res)
	}
	f.runWaiter(spec)
	tr.expect(t, "500/internal_error", "200/false/dispatched")
	path := "/v0/runs/" + st.RunID.String() + "/stages/" + st.ID.String() + "/host-dispatch"
	tr.check(t, 0, path, path)
	if repo.calls.Load() != 2 || len(attempts) != 2 || !reflect.DeepEqual(attempts[0], attempts[1]) || !reflect.DeepEqual(attempts[0], readDispatch(t, f, st, true, true, nonce)) {
		t.Fatalf("resolver calls=%d attempts=%+v", repo.calls.Load(), attempts)
	}
	if m.lookups != 0 || prepared != 0 || f.spawnCount(st) != 0 || m.reports != 0 {
		t.Fatalf("lookups=%d preparations=%d starts=%d reports=%d", m.lookups, prepared, f.spawnCount(st), m.reports)
	}
	checkDispatchText(t, log.String(), "ownership unconfirmed", "slot may still be held", "fishhawk_get_run_status")
}

// Only record submission. No trace or completion will resolve routing on
// behalf of the hosted job before the losing marker reaches the server.
type outstandingHostedJob struct {
	orchestrator.GitHubAPI
	submissions []githubclient.DispatchInputs
}

func (j *outstandingHostedJob) DispatchWorkflow(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, _, _ string, inputs githubclient.DispatchInputs) error {
	if scope.IsZero() || repo.Owner != "x" || repo.Name != "y" {
		return errors.New("missing installation or wrong repository")
	}
	j.submissions = append(j.submissions, inputs)
	return nil
}

// Model the gap between committing the human approval and calling Advance.
func approvedFirstReview(t *testing.T, f *e2eSlotFixture, o *orchestrator.Orchestrator) *runpkg.Stage {
	t.Helper()
	workflow := []byte(`version: "2"
workflows:
  feature_change:
    stages:
      - id: review
        type: review
        executor:
          human: true
        gates:
          - type: approval
            approvals:
              count: 1
              members: ["github:captain"]
              not: [author, agent]
      - id: implement
        type: implement
        executor:
          agent: claude-code
`)
	if _, err := spec.ParseBytes(workflow); err != nil {
		t.Fatal(err)
	}
	installation := int64(42)
	row, err := f.runRepo.CreateRun(f.ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
		RunnerKind: runpkg.RunnerKindLocal, InstallationID: &installation, WorkflowSpec: workflow,
	})
	if err != nil {
		t.Fatal(err)
	}
	review, err := f.runRepo.CreateStage(f.ctx, runpkg.CreateStageParams{RunID: row.ID, Sequence: 0, Type: runpkg.StageTypeReview, ExecutorKind: runpkg.ExecutorHuman, ExecutorRef: "human"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := f.runRepo.CreateStage(f.ctx, runpkg.CreateStageParams{RunID: row.ID, Sequence: 1, Type: runpkg.StageTypeImplement, ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.InitializeHumanReviewFirst(f.ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	vote, err := approval.NewPostgresRepository(f.pool).Submit(f.ctx, approval.SubmitParams{
		StageID: review.ID, ApproverSubject: "github:captain", Decision: approval.DecisionApprove, Surface: approval.SurfaceAPI,
	})
	if err != nil || !vote.Inserted {
		t.Fatalf("human approval: %+v, %v", vote, err)
	}
	if _, err := f.runRepo.(runpkg.StageCASTransitioner).TransitionStageFrom(f.ctx, review.ID, runpkg.StageStateAwaitingApproval, runpkg.StageStateSucceeded, nil); err != nil {
		t.Fatal(err)
	}
	return st
}

func manualPosts(st *runpkg.Stage, verb string) []string {
	base := "/v0/runs/" + st.RunID.String()
	var posts []string
	if verb == "fishhawk_dispatch_stage" {
		posts = append(posts, base+"/auto-drive/acts")
	}
	return append(posts, base+"/stages/"+st.ID.String()+"/host-dispatch")
}

func TestHostDispatch_HostedWinnerAfterGuard(t *testing.T) {
	for _, verb := range []string{"fishhawk_dispatch_stage", "fishhawk_run_stage"} {
		t.Run(verb, func(t *testing.T) {
			f := newE2ESlotFixture(t)
			forbidNewSlotWaiter(t)
			blocking := captureAllArgv(t)
			job := new(outstandingHostedJob)
			o := &orchestrator.Orchestrator{Runs: f.runRepo, Audit: audit.NewPostgresRepository(f.pool), GitHub: job}
			st := approvedFirstReview(t, f, o)
			var hosted *runpkg.Stage
			var hint *runpkg.Run
			tr := new(markerTransport)
			tr.beforeMarker = func() error {
				reads := 0
				for _, req := range tr.requests {
					if req == "GET /v0/runs/"+st.RunID.String()+"/stages" {
						reads++
					}
				}
				if reads < 2 {
					return fmt.Errorf("only %d reads before marker", reads)
				}
				if _, err := o.Advance(f.ctx, st.RunID); err != nil {
					return err
				}
				var err error
				hosted, err = f.runRepo.GetStage(f.ctx, st.ID)
				if err != nil {
					return err
				}
				hint, err = f.runRepo.GetRun(f.ctx, st.RunID)
				return err
			}
			f.r.api.http.Transport = tr
			manualRefusal(t, f, st, verb, "did not confirm transitioned=true")
			tr.expect(t, "200/false/dispatched")
			tr.check(t, -1, manualPosts(st, verb)...)
			if len(job.submissions) != 1 || job.submissions[0]["run_id"] != st.RunID.String() || job.submissions[0]["stage_id"] != st.ID.String() {
				t.Fatalf("outstanding hosted submissions: %v", job.submissions)
			}
			if hint == nil || hint.RunnerKind != runpkg.RunnerKindLocal || hint.RunnerKindResolved || hosted == nil || hosted.State != runpkg.StageStateDispatched || hosted.DispatchedAt == nil {
				t.Fatalf("before losing POST: hint=%+v stage=%+v", hint, hosted)
			}
			got := readDispatch(t, f, st, true, false, "")
			if !got.stamp.Equal(*hosted.DispatchedAt) || len(*blocking) != 0 || f.spawnCount(st) != 0 {
				t.Fatalf("hosted stamp=%v after=%v blocking=%d detached=%d", hosted.DispatchedAt, got.stamp, len(*blocking), f.spawnCount(st))
			}
		})
	}
}

func TestHostDispatch_NoHostedTriggerAfterApproval(t *testing.T) {
	f := newE2ESlotFixture(t)
	forbidNewSlotWaiter(t)
	blocking := captureAllArgv(t)
	// With no GitHub client, Advance records dispatch but submits no job.
	o := &orchestrator.Orchestrator{Runs: f.runRepo, Audit: audit.NewPostgresRepository(f.pool)}
	st := approvedFirstReview(t, f, o)
	if _, err := o.Advance(f.ctx, st.RunID); err != nil {
		t.Fatal(err)
	}
	earlyManualRefusal(t, f, st, "fishhawk_dispatch_stage")
	earlyManualRefusal(t, f, st, "fishhawk_run_stage")
	row, err := f.runRepo.GetRun(f.ctx, st.RunID)
	state := f.stageState(t, st)
	if err != nil || row.RunnerKind != runpkg.RunnerKindLocal || row.RunnerKindResolved ||
		state != "dispatched" || len(*blocking) != 0 || f.spawnCount(st) != 0 {
		t.Fatalf("want unresolved local dispatch without a launch: run=%+v err=%v state=%s blocking=%d detached=%d", row, err, state, len(*blocking), f.spawnCount(st))
	}

	// Exercise #1955 on that same attempt. Stop the loop at the recorded spawn.
	tr := new(markerTransport)
	f.r.api.http.Transport = tr
	ctx, cancel := context.WithTimeout(f.ctx, timescale.D(10*time.Second))
	defer cancel()
	f.r.driveDispatchedStaleAfter = timescale.D(time.Millisecond)
	f.r.drivePollInterval = 20 * time.Millisecond
	var probed string
	f.r.driveProbeRunnerLiveness = func(_ context.Context, id string) runnerLivenessVerdict {
		probed = id
		return runnerDead
	}
	f.r.driveSpawn = func(bin string, args, env []string, run, stage string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		defer cancel()
		return f.rec.spawn(bin, args, env, run, stage, report, probe)
	}
	_, out, err := f.r.driveRun(ctx, nil, DriveRunInput{RunID: st.RunID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
	if err != nil || probed != st.ID.String() || f.spawnCount(st) != 1 {
		t.Fatalf("want one stale recovery after a dead probe (see runbook.md): probe=%q starts=%v drive=%+v err=%v", probed, f.rec.spawned(), out, err)
	}
	tr.expect(t, "200/false/dispatched")
}

// The entry file separates a failed Start from a process that ran but
// exited before fetching its prompt. Reap the detached child synchronously
// with the reporter supplied by dispatchStage, after inspecting its handle.
type manualRunner struct {
	entry, missing     string
	failStart          bool
	blocking, detached atomic.Int32
	reap               func()
}

func installManualRunner(t *testing.T, failStart bool) *manualRunner {
	t.Helper()
	dir := t.TempDir()
	r := &manualRunner{entry: filepath.Join(dir, "runner.log"), missing: filepath.Join(dir, "missing-runner"), failStart: failStart}
	savedCmd, savedSpawn := runStageCommand, dispatchSpawnDetached
	t.Cleanup(func() { runStageCommand, dispatchSpawnDetached = savedCmd, savedSpawn })
	runStageCommand = func(string, ...string) *exec.Cmd {
		r.blocking.Add(1)
		return r.command()
	}
	dispatchSpawnDetached = func(_ string, _, _ []string, run, stage string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		r.detached.Add(1)
		cmd := r.command()
		if err := cmd.Start(); err != nil {
			return "", err
		}
		logPath := r.entry
		r.reap = func() { reapDetachedRunner(cmd, logPath, run, stage, report, probe) }
		return logPath, nil
	}
	t.Cleanup(func() {
		if r.reap != nil {
			r.reap()
		}
	})
	return r
}

func (r *manualRunner) command() *exec.Cmd {
	if r.failStart {
		return exec.Command(r.missing)
	}
	return exec.Command("sh", "-c", `echo entered >> "$1"; exit 17`, "--", r.entry)
}

func (r *manualRunner) check(t *testing.T, verb string, attempts, starts int32) {
	t.Helper()
	blocking, detached := int32(0), attempts
	if verb == "fishhawk_run_stage" {
		blocking, detached = attempts, 0
	}
	data, err := os.ReadFile(r.entry)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if r.blocking.Load() != blocking || r.detached.Load() != detached || string(data) != strings.Repeat("entered\n", int(starts)) {
		t.Fatalf("blocking=%d detached=%d entry=%q, want %d %s attempts and %d starts", r.blocking.Load(), r.detached.Load(), data, attempts, verb, starts)
	}
}

func TestHostDispatch_ManualFailureOutcomes(t *testing.T) {
	for _, verb := range []string{"fishhawk_dispatch_stage", "fishhawk_run_stage"} {
		for _, mode := range []string{"confirmation-error", "lost-response", "start-failure", "pre-prompt-exit"} {
			t.Run(mode+"/"+verb, func(t *testing.T) { manualFailure(t, verb, mode, false) })
		}
	}
	t.Run("pre-prompt-exit/exhausted", func(t *testing.T) { manualFailure(t, "fishhawk_dispatch_stage", "pre-prompt-exit", true) })
}

func manualFailure(t *testing.T, verb, mode string, exhaust bool) {
	t.Helper()
	f := newE2ESlotFixture(t)
	forbidNewSlotWaiter(t)
	zeroReapBackoff(t)
	st := f.park(t, nil)
	blocking := verb == "fishhawk_run_stage"
	grouped := blocking || mode != "start-failure"
	var store concurrency.Store
	if grouped {
		store = concurrency.NewPostgresStore(f.pool)
	}
	repo := f.runRepo
	if mode == "confirmation-error" {
		repo = &failFirstConfirmation{Repository: repo}
	}
	markerServer(t, f, repo, store)
	tr := &markerTransport{loseReply: mode == "lost-response", failReports: exhaust}
	f.r.api.http.Transport = tr
	runner := installManualRunner(t, mode == "start-failure")
	posts := manualPosts(st, verb)
	reply := "200/true/dispatched"
	var attempts, starts int32
	switch mode {
	case "confirmation-error":
		reply = "500/internal_error"
		manualRefusal(t, f, st, verb, "internal_error")
	case "lost-response":
		manualRefusal(t, f, st, verb, "lost completed marker response")
	case "start-failure":
		attempts = 1
		manualRefusal(t, f, st, verb, "missing-runner")
	case "pre-prompt-exit":
		attempts, starts = 1, 1
		if blocking {
			var out RunStageOutput
			res := callHostTool(t, f.r, verb, manualArgs(t, st), &out)
			if res.IsError || out.ExitCode != 17 || out.StageState != "dispatched" {
				t.Fatalf("blocking exit: %+v", out)
			}
			checkDispatchText(t, strings.Join(out.Warnings, " "), "still dispatched", "fishhawk_get_run_status", st.ID.String())
		} else {
			var out DispatchStageOutput
			res := callHostTool(t, f.r, verb, manualArgs(t, st), &out)
			if res.IsError || out.RunID != st.RunID.String() || out.StageID != st.ID.String() || out.LogPath != runner.entry || runner.reap == nil {
				t.Fatalf("detached handle: %+v", out)
			}
			readDispatch(t, f, st, true, true, "")
			runner.reap()
			runner.reap = nil
			reports := 1
			if exhaust {
				reports += len(reapReportBackoff)
			}
			for range reports {
				posts = append(posts, "/v0/runs/"+st.RunID.String()+"/stages/"+st.ID.String()+"/reap-failure")
			}
		}
	}
	tr.expect(t, reply)
	tr.check(t, -1, posts...)
	runner.check(t, verb, attempts, starts)
	if mode == "pre-prompt-exit" && !blocking && !exhaust {
		got, err := f.session().GetRunStageWait(f.ctx, st.RunID, st.ID, 0)
		if err != nil || got == nil || got.State != "failed" || got.FailureCategory == nil || *got.FailureCategory != "C" || got.Concurrency != nil {
			t.Fatalf("after successful report: %+v, %v", got, err)
		}
		return
	}
	resolved := mode != "confirmation-error"
	first := readDispatch(t, f, st, resolved, grouped, "")
	earlyManualRefusal(t, f, st, verb)
	runner.check(t, verb, attempts, starts)
	if got := readDispatch(t, f, st, resolved, grouped, ""); !reflect.DeepEqual(first, got) {
		t.Fatalf("manual refusal changed attempt: %+v -> %+v", first, got)
	}
}
