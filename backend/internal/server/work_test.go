package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// workT0 is the fixed request clock.
var workT0 = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func workAgo(d time.Duration) time.Time { return workT0.Add(-d) }

func workPtr(t time.Time) *time.Time { return &t }

// workRunFake is the run repository with canned batch reads. The SQL rules are
// tested on Postgres (run/work_test.go and TestWork_Postgres_*).
type workRunFake struct {
	*fakeRepo
	runs, children []run.WorkRun
	stages         map[uuid.UUID][]run.WorkStage
	shipped        []run.ShippedWork
	shippedCut     bool

	runsErr, childErr, stageErr, shippedErr error
	filter                                  run.WorkRunsFilter
	shippedFilter                           run.ShippedWorkFilter
}

func (f *workRunFake) ListWorkRuns(_ context.Context, fl run.WorkRunsFilter) ([]run.WorkRun, error) {
	f.filter = fl
	rows := f.runs
	if len(rows) > fl.Limit {
		rows = rows[:fl.Limit]
	}
	return rows, f.runsErr
}
func (f *workRunFake) ListWorkChildren(context.Context, string, []uuid.UUID) ([]run.WorkRun, error) {
	return f.children, f.childErr
}
func (f *workRunFake) ListWorkStages(context.Context, []uuid.UUID) (map[uuid.UUID][]run.WorkStage, error) {
	return f.stages, f.stageErr
}
func (f *workRunFake) ListShippedWork(_ context.Context, fl run.ShippedWorkFilter) ([]run.ShippedWork, bool, error) {
	f.shippedFilter = fl
	return f.shipped, f.shippedCut, f.shippedErr
}

type workAuditFake struct {
	*auditFake
	newest []*audit.Entry
	err    error
}

func (f *workAuditFake) NewestForRuns(context.Context, []uuid.UUID, []string) ([]*audit.Entry, error) {
	return f.newest, f.err
}

type workCampaignFake struct {
	*fakeCampaignRepo
	links map[uuid.UUID]campaign.RunCampaign
	err   error
}

func (f *workCampaignFake) CampaignsForRuns(context.Context, []uuid.UUID) (map[uuid.UUID]campaign.RunCampaign, error) {
	return f.links, f.err
}

type workAmendmentFake struct {
	*fakeScopeAmendmentRepo
	pending []scopeamendment.PendingForRun
	err     error
}

func (f *workAmendmentFake) PendingForRuns(context.Context, []uuid.UUID) ([]scopeamendment.PendingForRun, error) {
	return f.pending, f.err
}

type workFakes struct {
	runs   *workRunFake
	audit  *workAuditFake
	camps  *workCampaignFake
	amends *workAmendmentFake
}

func newWorkFakes() *workFakes {
	return &workFakes{
		runs:   &workRunFake{fakeRepo: newFakeRepo(), stages: map[uuid.UUID][]run.WorkStage{}},
		audit:  &workAuditFake{auditFake: newAuditFake()},
		camps:  &workCampaignFake{fakeCampaignRepo: newFakeCampaignRepo(), links: map[uuid.UUID]campaign.RunCampaign{}},
		amends: &workAmendmentFake{fakeScopeAmendmentRepo: newFakeScopeAmendmentRepo()},
	}
}

func (f *workFakes) config() Config {
	return Config{Addr: "127.0.0.1:0", RunRepo: f.runs, AuditRepo: f.audit, CampaignRepo: f.camps,
		ScopeAmendmentRepo: f.amends}
}

func (f *workFakes) server(mut func(*Config)) *Server {
	cfg := f.config()
	if mut != nil {
		mut(&cfg)
	}
	s := New(cfg)
	s.nowFunc = func() time.Time { return workT0 }
	return s
}

// workStageSpec is one seeded stage: its state clocks in ages before workT0.
func workStage(typ run.StageType, state run.StageState, updatedAgo time.Duration) run.WorkStage {
	st := run.WorkStage{Stage: run.Stage{ID: uuid.New(), Type: typ, State: state,
		UpdatedAt: workAgo(updatedAgo), StateEnteredAt: workPtr(workAgo(updatedAgo))}}
	if state.IsTerminal() {
		st.EndedAt = workPtr(workAgo(updatedAgo))
	}
	return st
}

// add seeds one running run with its stages in order.
func (f *workFakes) add(id uuid.UUID, repo string, age time.Duration, title string, stages ...run.WorkStage) *run.WorkRun {
	f.runs.runs = append(f.runs.runs, run.WorkRun{ID: id, Repo: repo, IssueTitle: title, State: run.StateRunning, CreatedAt: workAgo(age)})
	f.setStages(id, stages...)
	return &f.runs.runs[len(f.runs.runs)-1]
}

func (f *workFakes) setStages(id uuid.UUID, stages ...run.WorkStage) {
	for i := range stages {
		stages[i].RunID, stages[i].Sequence = id, i+1
	}
	f.runs.stages[id] = stages
}

func getWork(t *testing.T, s *Server, id Identity, query string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleListWork(rec, withIdentity(httptest.NewRequest(http.MethodGet, "/v0/work"+query, nil), id))
	return rec
}

func decodeWork(t *testing.T, rec *httptest.ResponseRecorder) workListResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	var got workListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v; body %s", err, rec.Body.String())
	}
	return got
}

const (
	stPending  = run.StageStatePending
	stHost     = run.StageStateAwaitingHostDispatch
	stDone     = run.StageStateSucceeded
	stRunning  = run.StageStateRunning
	stApproval = run.StageStateAwaitingApproval
	tPlan      = run.StageTypePlan
	tImpl      = run.StageTypeImplement
	tAccept    = run.StageTypeAcceptance
	tReview    = run.StageTypeReview
	tDeploy    = run.StageTypeDeploy
)

// TestDeriveWork pins step, state, the step counts and state_since for one
// run's stages.
func TestDeriveWork(t *testing.T) {
	const h = time.Hour
	stages := func(ss ...run.WorkStage) []run.WorkStage {
		for i := range ss {
			ss[i].Sequence = i + 1
		}
		return ss
	}
	dispatched := func(st run.WorkStage, dispatchedAgo time.Duration) run.WorkStage {
		st.DispatchedAt = workPtr(workAgo(dispatchedAgo))
		return st
	}
	started := func(st run.WorkStage, startedAgo time.Duration) run.WorkStage {
		st.StartedAt = workPtr(workAgo(startedAgo))
		return st
	}
	reported := func(st run.WorkStage, ago time.Duration) run.WorkStage {
		st.LastReportAt = workPtr(workAgo(ago))
		return st
	}
	heartbeat := func(st run.WorkStage, ago time.Duration) run.WorkStage {
		st.UpdatedAt = workAgo(ago)
		return reported(st, ago)
	}
	noEntry := func(st run.WorkStage) run.WorkStage {
		st.StateEnteredAt = nil
		return st
	}
	since := func(d time.Duration) *time.Time { return workPtr(workAgo(d)) }
	marker := &awaitingMarker{Gate: campaigndriver.GateRunLevel, State: "x", RecordedAt: workAgo(5 * h)}

	for _, tc := range []struct {
		name        string
		in          workInput
		step, state string
		done, total int
		since       *time.Time
		report      *time.Time
	}{
		{name: "nothing dispatched yet",
			in:   workInput{Stages: stages(workStage(tPlan, stPending, 3*h), workStage(tImpl, stPending, 3*h), workStage(tReview, stPending, 3*h))},
			step: "plan", state: "not_started", total: 4, since: since(3 * h)},
		{name: "first stage parked for a dispatcher has not started",
			in:   workInput{Stages: stages(workStage(tPlan, stHost, 2*h), workStage(tImpl, stPending, 3*h))},
			step: "plan", state: "not_started", total: 3, since: since(2 * h)},
		{name: "plan parked on a person",
			in:   workInput{Stages: stages(workStage(tPlan, stApproval, h), workStage(tImpl, stPending, 3*h), workStage(tReview, stPending, 3*h))},
			step: "plan", state: "needs_person", total: 4, since: since(h)},
		{name: "a heartbeat after the park does not move its time",
			in:   workInput{Stages: stages(heartbeat(workStage(tPlan, stApproval, 2*h), h), workStage(tImpl, stPending, 3*h))},
			step: "plan", state: "needs_person", total: 3, since: since(2 * h), report: since(h)},
		{name: "a park with no recorded entry time has none",
			in:   workInput{Stages: stages(noEntry(workStage(tPlan, stApproval, h)), workStage(tImpl, stPending, 3*h))},
			step: "plan", state: "needs_person", total: 3},
		{name: "build waits for a dispatch since the plan ended",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 2*h), workStage(tImpl, stPending, 5*h), workStage(tReview, stPending, 5*h))},
			step: "build", state: "waiting", done: 1, total: 4, since: since(2 * h)},
		{name: "dispatched is starting",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 2*h), dispatched(workStage(tImpl, run.StageStateDispatched, h), h))},
			step: "build", state: "starting", done: 1, total: 3, since: since(h)},
		{name: "running with a heartbeat",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 5*h), started(dispatched(reported(workStage(tImpl, stRunning, time.Minute), time.Minute), 3*h), 2*h))},
			step: "build", state: "moving", done: 1, total: 3, since: since(2 * h), report: since(time.Minute)},
		{name: "a re-dispatched stage has no recorded start, and an older attempt's heartbeat is not its report",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 9*h), started(dispatched(reported(workStage(tImpl, stRunning, h), 6*h), 2*h), 8*h))},
			step: "build", state: "moving", done: 1, total: 3},
		{name: "silent for less than the idle threshold is still moving",
			in:   workInput{Stages: stages(started(dispatched(workStage(tImpl, stRunning, strandedStageIdleThreshold-time.Minute), 30*h), 29*h))},
			step: "build", state: "moving", total: 2, since: since(29 * h)},
		{name: "silent for the server's idle threshold is quiet",
			in:   workInput{Stages: stages(reported(started(dispatched(workStage(tImpl, stRunning, strandedStageIdleThreshold), 30*h), 29*h), 24*h))},
			step: "build", state: "quiet", total: 2, since: since(24 * h), report: since(24 * h)},
		{name: "a dispatched stage nobody picked up is quiet too",
			in:   workInput{Stages: stages(dispatched(workStage(tImpl, run.StageStateDispatched, 26*h), 26*h))},
			step: "build", state: "quiet", total: 2, since: since(26 * h)},
		{name: "parked on a person for days is not quiet",
			in:   workInput{Stages: stages(workStage(tPlan, stApproval, 90*h))},
			step: "plan", state: "needs_person", total: 1, since: since(90 * h)},
		{name: "review and acceptance are one step",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 5*h), workStage(tImpl, stDone, 4*h), workStage(tAccept, stDone, 3*h), workStage(tReview, stApproval, 2*h))},
			step: "check", state: "waiting", done: 2, total: 4, since: since(2 * h)},
		{name: "a parked implement gate may still wait for its reviewers",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 5*h), workStage(tImpl, stApproval, 2*h), workStage(tReview, stPending, 6*h))},
			step: "build", state: "waiting", done: 1, total: 4, since: since(2 * h)},
		{name: "every stage finished but not merged",
			in:   workInput{Run: run.WorkRun{State: run.StateSucceeded, PullRequestURL: "https://x/1"}, Stages: stages(workStage(tImpl, stDone, 4*h), workStage(tReview, stDone, 3*h))},
			step: "merge", state: "waiting", done: 2, total: 3, since: since(3 * h)},
		{name: "merged with a deploy waiting for approval",
			in:   workInput{Run: run.WorkRun{Merged: true}, Stages: stages(workStage(tImpl, stDone, 4*h), workStage(tReview, stDone, 3*h), workStage(tDeploy, run.StageStateAwaitingDeployApproval, 2*h))},
			step: "deploy", state: "needs_person", done: 3, total: 4, since: since(2 * h)},
		{name: "a deployment in progress is moving",
			in:   workInput{Run: run.WorkRun{Merged: true}, Stages: stages(workStage(tDeploy, run.StageStateAwaitingDeployment, 2*h))},
			step: "deploy", state: "moving", total: 1, since: since(2 * h)},
		{name: "a failed stage parks a live run",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 5*h), workStage(tImpl, run.StageStateFailed, 3*h), workStage(tReview, stPending, 6*h))},
			step: "build", state: "failed", done: 1, total: 4, since: since(3 * h)},
		{name: "a failed run",
			in:   workInput{Run: run.WorkRun{State: run.StateFailed}, Stages: stages(workStage(tPlan, run.StageStateFailed, 3*h), workStage(tImpl, run.StageStateCancelled, 3*h))},
			step: "plan", state: "failed", total: 3, since: since(3 * h)},
		{name: "a failed run with no failed stage has no known time",
			in:   workInput{Run: run.WorkRun{State: run.StateFailed}, Stages: stages(workStage(tPlan, stPending, 3*h))},
			step: "plan", state: "failed", total: 1},
		{name: "an unknown stage state is unknown",
			in:   workInput{Stages: stages(workStage(tPlan, stDone, 3*h), workStage(tImpl, "teleporting", h))},
			step: "build", state: "unknown", done: 1, total: 3},
		{name: "an unknown run state is unknown",
			in:   workInput{Run: run.WorkRun{State: "limbo"}, Stages: stages(started(workStage(tPlan, stRunning, h), h))},
			step: "plan", state: "unknown", total: 1},
		{name: "an unknown stage type has an unknown step",
			in:   workInput{Stages: stages(started(workStage("dance", stRunning, h), h))},
			step: "unknown", state: "moving", since: since(h)},
		{name: "no stages at all", in: workInput{}, step: "unknown", state: "unknown"},
		{name: "a cancelled stage is not a finished one",
			in:   workInput{Stages: stages(workStage(tImpl, stDone, 3*h), workStage(tReview, run.StageStateCancelled, h))},
			step: "check", state: "unknown", done: 1, total: 3},
		{name: "input, scope and deploy parks need a person",
			in:   workInput{Stages: stages(workStage(tImpl, run.StageStateAwaitingScopeDecision, h))},
			step: "build", state: "needs_person", total: 2, since: since(h)},
		{name: "a clarification needs a person",
			in:   workInput{Stages: stages(workStage(tPlan, run.StageStateAwaitingInput, h))},
			step: "plan", state: "needs_person", total: 1, since: since(h)},
		{name: "a current run-level decision marker needs a person",
			in:   workInput{Stages: stages(workStage(tImpl, stDone, 6*h), workStage(tReview, stPending, 9*h)), Marker: marker},
			step: "check", state: "needs_person", done: 1, total: 3, since: since(5 * h)},
		{name: "a marker does not outlive a stage that runs again",
			in:   workInput{Stages: stages(started(workStage(tImpl, stRunning, 6*h), 6*h)), Marker: marker},
			step: "build", state: "moving", total: 2, since: since(6 * h)},
		{name: "a marker does not outlive a dispatch",
			in:   workInput{Stages: stages(dispatched(workStage(tImpl, run.StageStateDispatched, 6*h), 6*h)), Marker: marker},
			step: "build", state: "starting", total: 2, since: since(6 * h)},
		{name: "a marker does not outlive a later stage that runs",
			in:   workInput{Stages: stages(workStage(tImpl, stApproval, 7*h), started(workStage(tAccept, stRunning, 6*h), 6*h)), Marker: marker},
			step: "build", state: "waiting", total: 3, since: since(7 * h)},
		{name: "a marker older than the newest state change is stale",
			in:   workInput{Stages: stages(workStage(tImpl, stDone, h), workStage(tReview, stPending, 9*h)), Marker: marker},
			step: "check", state: "waiting", done: 1, total: 3, since: since(h)},
		{name: "a stage that ended after the marker makes it stale even with no entry time",
			in:   workInput{Stages: stages(noEntry(workStage(tImpl, stDone, h)), workStage(tReview, stPending, 9*h)), Marker: marker},
			step: "check", state: "waiting", done: 1, total: 3, since: since(h)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.in.Run.State == "" {
				tc.in.Run.State = run.StateRunning
			}
			got := deriveWork(tc.in, workT0)
			if got.Step != tc.step || got.State != tc.state || got.StepsDone != tc.done || got.StepsTotal != tc.total {
				t.Errorf("got step=%s state=%s %d/%d, want step=%s state=%s %d/%d",
					got.Step, got.State, got.StepsDone, got.StepsTotal, tc.step, tc.state, tc.done, tc.total)
			}
			if !eqTime(got.Since, tc.since) {
				t.Errorf("since = %v, want %v", got.Since, tc.since)
			}
			if !eqTime(got.LastReport, tc.report) {
				t.Errorf("last report = %v, want %v", got.LastReport, tc.report)
			}
		})
	}
}

func eqTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// TestDeriveWork_PendingAmendment: a live amendment turns a running stage into
// needs_person; one on a settled stage does not.
func TestDeriveWork_PendingAmendment(t *testing.T) {
	st := workStage(tImpl, stRunning, time.Minute)
	in := workInput{Run: run.WorkRun{ID: uuid.New(), State: run.StateRunning}, Stages: []run.WorkStage{st},
		Amendments: map[uuid.UUID]time.Time{st.ID: workAgo(time.Hour)}}
	if got := deriveWork(in, workT0); got.State != "needs_person" || !eqTime(got.Since, workPtr(workAgo(time.Hour))) {
		t.Errorf("got %+v, want needs_person since the request", got)
	}
	in.Amendments = map[uuid.UUID]time.Time{uuid.New(): workAgo(time.Hour)}
	if got := deriveWork(in, workT0); got.State != "moving" {
		t.Errorf("state = %s, want moving: the amendment is another stage's", got.State)
	}
}

// TestDeriveWork_FoldsChildren pins what a parent waiting on children shows.
func TestDeriveWork_FoldsChildren(t *testing.T) {
	idx := func(i int) *int { return &i }
	child := func(slice int, state run.State, age time.Duration, st run.WorkStage) workInput {
		return workInput{Run: run.WorkRun{ID: uuid.New(), State: state, SliceIndex: idx(slice), CreatedAt: workAgo(age)}, Stages: []run.WorkStage{st}}
	}
	moving := workStage(tImpl, stRunning, time.Minute)
	moving.LastReportAt = workPtr(workAgo(time.Minute))
	parked := workStage(tImpl, run.StageStateAwaitingScopeDecision, 2*time.Hour)
	failed := workStage(tImpl, run.StageStateFailed, 3*time.Hour)
	quiet := workStage(tImpl, stRunning, 40*time.Hour)

	for _, tc := range []struct {
		name  string
		kids  []workInput
		state string
		since time.Duration
	}{
		{"all moving", []workInput{child(0, run.StateRunning, time.Hour, moving)}, "waiting", 6 * time.Hour},
		{"one needs a person", []workInput{child(0, run.StateRunning, time.Hour, moving), child(1, run.StateRunning, time.Hour, parked), child(2, run.StateFailed, time.Hour, failed)}, "needs_person", 2 * time.Hour},
		{"one failed", []workInput{child(0, run.StateRunning, time.Hour, moving), child(1, run.StateFailed, time.Hour, failed), child(2, run.StateRunning, time.Hour, quiet)}, "failed", 3 * time.Hour},
		{"one quiet", []workInput{child(0, run.StateRunning, time.Hour, moving), child(2, run.StateRunning, time.Hour, quiet)}, "quiet", 40 * time.Hour},
		{"one in a state nobody knows", []workInput{child(0, run.StateRunning, time.Hour, moving), child(1, run.StateRunning, time.Hour, workStage(tImpl, "teleporting", time.Hour))}, "unknown", 0},
		{"a cancelled part presses for nothing", []workInput{child(0, run.StateRunning, time.Hour, moving), child(1, run.StateCancelled, time.Hour, failed)}, "waiting", 6 * time.Hour},
		{"a retried slice counts once, by its newest run", []workInput{child(1, run.StateFailed, 5*time.Hour, failed), child(1, run.StateRunning, time.Hour, moving)}, "waiting", 6 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveWork(workInput{Run: run.WorkRun{State: run.StateRunning}, Children: tc.kids,
				Stages: []run.WorkStage{workStage(tImpl, run.StageStateAwaitingChildren, 6*time.Hour)}}, workT0)
			want := workPtr(workAgo(tc.since))
			if tc.since == 0 {
				want = nil
			}
			if got.Step != "build" || got.State != tc.state || !eqTime(got.Since, want) {
				t.Errorf("got %+v, want build/%s since %s ago", got, tc.state, tc.since)
			}
			if !eqTime(got.LastReport, workPtr(workAgo(time.Minute))) {
				t.Errorf("last report = %v, want the newest child's", got.LastReport)
			}
		})
	}
}

// A marker on a parent is stale once one of its children runs again.
func TestDeriveWork_MarkerAndRunningChild(t *testing.T) {
	in := workInput{Run: run.WorkRun{ID: uuid.New(), State: run.StateRunning},
		Stages: []run.WorkStage{workStage(tImpl, run.StageStateAwaitingChildren, 6*time.Hour)},
		Marker: &awaitingMarker{Gate: campaigndriver.GateRunLevel, State: "x", RecordedAt: workAgo(5 * time.Hour)}}
	if got := deriveWork(in, workT0); got.State != "needs_person" {
		t.Errorf("state = %s, want needs_person: nothing runs", got.State)
	}
	in.Children = []workInput{{Run: run.WorkRun{ID: uuid.New(), State: run.StateRunning}, Stages: []run.WorkStage{workStage(tImpl, stRunning, 5*time.Hour)}}}
	if got := deriveWork(in, workT0); got.State != "waiting" {
		t.Errorf("state = %s, want waiting: a child runs again", got.State)
	}
}

func workGoldenPath() string {
	return filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "work_list.json")
}

// TestWork_WireGolden drives the real mux, bearer auth included, and compares
// the body with the shared golden testdata/wire/work_list.json. Regenerate
// with FISHHAWK_UPDATE_WIRE_GOLDEN=1.
func TestWork_WireGolden(t *testing.T) {
	f := newWorkFakes()
	running := workStage(tImpl, stRunning, 20*time.Second)
	running.DispatchedAt, running.StartedAt = workPtr(workAgo(41*time.Minute)), workPtr(workAgo(40*time.Minute))
	running.LastReportAt = workPtr(workAgo(20 * time.Second))
	quiet := workStage(tAccept, stRunning, 27*time.Hour)
	quiet.DispatchedAt = workPtr(workAgo(28 * time.Hour))
	quiet.LastReportAt = workPtr(workAgo(27 * time.Hour))
	starting := workStage(tPlan, run.StageStateDispatched, 30*time.Second)
	starting.DispatchedAt = workPtr(workAgo(30 * time.Second))
	h := time.Hour

	f.add(attnID(1), "acme/app", 72*h, "Move sessions to the new store",
		workStage(tPlan, stDone, 70*h), workStage(tImpl, stDone, 50*h), quiet, workStage(tReview, stPending, 72*h))
	f.add(attnID(2), "acme/app", 48*h, "Retry webhook deliveries",
		workStage(tPlan, stDone, 47*h), workStage(tImpl, run.StageStateFailed, 30*h), workStage(tReview, stPending, 48*h)).State = run.StateFailed
	r := f.add(attnID(3), "acme/app", 30*h, "", workStage(tPlan, stDone, 29*h), workStage(tImpl, run.StageStateAwaitingChildren, 26*h), workStage(tReview, stPending, 30*h))
	r.TriggerRef = "issue:42"
	f.camps.links[attnID(3)] = campaign.RunCampaign{CampaignID: attnID(90), Repo: "acme/app"}
	r = f.add(attnID(4), "acme/app", 9*h, "Add an export button",
		workStage(tPlan, stApproval, 5*h), workStage(tImpl, stPending, 9*h), workStage(tReview, stPending, 9*h))
	r.TriggerRef = "issue:57"
	f.add(attnID(5), "acme/site", 3*h, "Fix the pricing table", workStage(tPlan, stDone, h), running, workStage(tReview, stPending, 3*h))
	f.add(attnID(6), "acme/site", 2*h, "Update the changelog", workStage(tImpl, stDone, h)).State = run.StateSucceeded
	f.add(attnID(7), "acme/app", h, "Release 4.2", workStage(tImpl, stDone, 50*time.Minute), workStage(tDeploy, run.StageStateAwaitingDeployment, 10*time.Minute)).Merged = true
	f.add(attnID(8), "acme/app", 20*time.Minute, "Rename the settings page", starting, workStage(tImpl, stPending, 20*time.Minute), workStage(tReview, stPending, 20*time.Minute))
	f.add(attnID(9), "acme/app", 10*time.Minute, "Speed up search", workStage(tPlan, stPending, 10*time.Minute), workStage(tImpl, stPending, 10*time.Minute), workStage(tReview, stPending, 10*time.Minute)).State = run.StatePending
	f.add(attnID(10), "acme/app", 5*time.Minute, "Tidy the docs", workStage(tPlan, "teleporting", 4*time.Minute))
	f.runs.shipped = []run.ShippedWork{
		{ID: attnID(20), Repo: "acme/app", IssueTitle: "Show who approved a change", MergedAt: workAgo(2 * h), PullRequestURL: "https://github.com/acme/app/pull/118"},
		{ID: attnID(21), Repo: "acme/site", TriggerRef: "issue:31", MergedAt: workAgo(20 * h)},
	}
	s := f.server(func(c *Config) { c.APITokenRepo = stubToken(scopeGateViewRead) })
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/work", nil)
	req.Header.Set("Authorization", "Bearer fhk_test_export_matrix")
	s.Handler().ServeHTTP(rec, req)
	got := decodeWork(t, rec)

	seen := map[string]bool{}
	for _, it := range got.Items {
		seen[it.State] = true
	}
	for _, st := range []string{"not_started", "starting", "moving", "waiting", "needs_person", "quiet", "failed", "unknown"} {
		if !seen[st] {
			t.Errorf("the golden has no item in state %s", st)
		}
	}
	if got.Total == nil || *got.Total != 12 || got.Truncated || len(got.Degraded) != 0 {
		t.Errorf("total = %v truncated = %v degraded = %v, want a complete read of 12", got.Total, got.Truncated, got.Degraded)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, bytes.TrimSpace(rec.Body.Bytes()), "", "  "); err != nil {
		t.Fatal(err)
	}
	pretty.WriteByte('\n')
	if os.Getenv("FISHHAWK_UPDATE_WIRE_GOLDEN") == "1" {
		if err := os.WriteFile(workGoldenPath(), pretty.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	golden, err := os.ReadFile(workGoldenPath())
	if err != nil {
		t.Fatalf("read wire golden: %v", err)
	}
	if !bytes.Equal(pretty.Bytes(), golden) {
		t.Fatalf("GET /v0/work drifted from %s:\n--- got ---\n%s\n--- golden ---\n%s", workGoldenPath(), pretty.String(), golden)
	}
}

func TestWork_EmptyIsComplete(t *testing.T) {
	rec := getWork(t, newWorkFakes().server(nil), attnReader(""), "")
	decodeWork(t, rec)
	want := `{"items":[],"shipped":[],"total":0,"truncated":false,"degraded":[],"checked_at":"2026-12-26T12:00:00Z"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestWork_AuthAndValidation(t *testing.T) {
	f := newWorkFakes()
	s := f.server(func(c *Config) { c.APITokenRepo = stubToken(scopeGateViewRead) })
	for _, tc := range []struct {
		name  string
		id    Identity
		query string
		code  int
		err   string
	}{
		{"anonymous", Identity{}, "", 401, "authentication_required"},
		{"token without the read scope", Identity{Subject: "github:op", TokenID: "t", Scopes: []string{"write:runs"}}, "", 403, "insufficient_scope"},
		{"limit 0", attnReader(""), "?limit=0", 400, "validation_failed"},
		{"limit 201", attnReader(""), "?limit=201", 400, "validation_failed"},
	} {
		rec := getWork(t, s, tc.id, tc.query)
		if rec.Code != tc.code {
			t.Errorf("%s: status = %d, want %d", tc.name, rec.Code, tc.code)
			continue
		}
		assertErrorCode(t, rec, tc.err)
	}
	for _, m := range []string{http.MethodPost, http.MethodDelete} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(m, "/v0/work", nil)
		req.Header.Set("Authorization", "Bearer fhk_test_export_matrix")
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want 405", m, rec.Code)
		}
	}
	rec := getWork(t, New(Config{Addr: "127.0.0.1:0"}), attnReader(""), "")
	if rec.Code != 503 {
		t.Fatalf("no run repository: status = %d, want 503", rec.Code)
	}
	assertErrorCode(t, rec, "run_repo_unconfigured")
	rec = getWork(t, New(Config{Addr: "127.0.0.1:0", RunRepo: newFakeRepo()}), attnReader(""), "")
	if rec.Code != 503 {
		t.Fatalf("no batch reads: status = %d, want 503", rec.Code)
	}
	assertErrorCode(t, rec, "work_list_unsupported")
}

func workMember(f *workFakes, vis RepoVisibility) *Server {
	return f.server(func(c *Config) {
		c.AccountRoles = fakeAccountRoles{role: account.RoleMember}
		c.RepoVisibility = vis
	})
}

func TestWork_RepoFilterNarrowsRunsShippedAndCampaigns(t *testing.T) {
	f := newWorkFakes()
	f.add(attnID(1), "alpha/one", 2*time.Hour, "seen", workStage(tPlan, stApproval, time.Hour))
	f.add(attnID(2), "beta/two", time.Hour, "hidden", workStage(tPlan, stApproval, time.Hour))
	f.runs.shipped = []run.ShippedWork{{ID: attnID(3), Repo: "alpha/one", MergedAt: workAgo(time.Hour)}, {ID: attnID(4), Repo: "beta/two", MergedAt: workAgo(time.Hour)}}
	f.camps.links[attnID(1)] = campaign.RunCampaign{CampaignID: attnID(5), Repo: "beta/two"}
	got := decodeWork(t, getWork(t, workMember(f, newFakeRepoVisibility(map[string]bool{"alpha/one": true})), memberIdentity(), ""))
	if len(got.Items) != 1 || got.Items[0].RunID != attnID(1).String() {
		t.Errorf("items = %+v, want alpha/one only", got.Items)
	}
	if len(got.Shipped) != 1 || got.Shipped[0].RunID != attnID(3).String() {
		t.Errorf("shipped = %+v, want alpha/one only", got.Shipped)
	}
	if got.Items[0].CampaignID != "" {
		t.Errorf("campaign_id = %s names a campaign in a repository the caller cannot read", got.Items[0].CampaignID)
	}
	if got.Total == nil || *got.Total != 2 {
		t.Errorf("total = %v, want 2: hidden work is not counted", got.Total)
	}
}

// A child recorded under another repository than its parent's is not folded:
// the filter admitted the parent's repository only.
func TestWork_ForeignChildIsNotFolded(t *testing.T) {
	for repo, want := range map[string]string{"alpha/one": "needs_person", "beta/two": "waiting"} {
		f := newWorkFakes()
		parent, child := attnID(1), attnID(2)
		f.add(parent, "alpha/one", 2*time.Hour, "split", workStage(tImpl, run.StageStateAwaitingChildren, time.Hour))
		f.runs.children = []run.WorkRun{{ID: child, Repo: repo, State: run.StateRunning, DecomposedFrom: &parent}}
		f.setStages(child, workStage(tImpl, run.StageStateAwaitingScopeDecision, time.Hour))
		got := decodeWork(t, getWork(t, workMember(f, newFakeRepoVisibility(map[string]bool{"alpha/one": true})), memberIdentity(), ""))
		if len(got.Items) != 1 || got.Items[0].State != want {
			t.Errorf("child in %s: items = %+v, want the parent %s", repo, got.Items, want)
		}
	}
}

func TestWork_RepoFilterErrorFailsClosed(t *testing.T) {
	vis := fakeErrOnRepoVisibility{allowed: "alpha/one", failing: "beta/two"}
	for name, seed := range map[string]func(*workFakes){
		"run": func(f *workFakes) {
			f.add(attnID(2), "beta/two", time.Hour, "b", workStage(tPlan, stApproval, time.Hour))
		},
		"shipped": func(f *workFakes) { f.runs.shipped = []run.ShippedWork{{ID: attnID(4), Repo: "beta/two"}} },
		"campaign": func(f *workFakes) {
			f.camps.links[attnID(1)] = campaign.RunCampaign{CampaignID: attnID(5), Repo: "beta/two"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkFakes()
			f.add(attnID(1), "alpha/one", 2*time.Hour, "a", workStage(tPlan, stApproval, time.Hour))
			seed(f)
			rec := getWork(t, workMember(f, vis), memberIdentity(), "")
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503; body %s", rec.Code, rec.Body.String())
			}
			assertErrorCode(t, rec, "service_unavailable")
			if strings.Contains(rec.Body.String(), attnID(1).String()) || strings.Contains(rec.Body.String(), `"items"`) {
				t.Errorf("the refusal leaks a partial page: %s", rec.Body.String())
			}
		})
	}
}

func TestWork_AccountBoundsEveryScan(t *testing.T) {
	acct, other := uuid.NewString(), uuid.NewString()
	f := newWorkFakes()
	f.add(attnID(1), "acme/app", time.Hour, "a", workStage(tPlan, stApproval, time.Hour))
	f.camps.links[attnID(1)] = campaign.RunCampaign{CampaignID: attnID(5), Repo: "acme/app", AccountID: other}
	got := decodeWork(t, getWork(t, f.server(nil), attnReader(acct), ""))
	if f.runs.filter.AccountID != acct || f.runs.shippedFilter.AccountID != acct {
		t.Errorf("scan accounts = %q, %q, want %q", f.runs.filter.AccountID, f.runs.shippedFilter.AccountID, acct)
	}
	if got.Items[0].CampaignID != "" {
		t.Error("another account's campaign is named")
	}
	if want := workT0.Add(-workSettledLookback); !f.runs.filter.SettledAfter.Equal(want) {
		t.Errorf("settled after = %s, want %s", f.runs.filter.SettledAfter, want)
	}
	if want := workT0.Add(-24 * time.Hour); !f.runs.shippedFilter.Since.Equal(want) {
		t.Errorf("shipped since = %s, want %s", f.runs.shippedFilter.Since, want)
	}
}

func TestWork_TruncationKeepsOldestAndDropsTotal(t *testing.T) {
	seed := func(n int) *workFakes {
		f := newWorkFakes()
		for i := 0; i < n; i++ {
			f.add(attnID(1000+i), "acme/app", time.Duration(n-i)*time.Hour, "w", workStage(tPlan, stApproval, time.Hour))
		}
		return f
	}
	got := decodeWork(t, getWork(t, seed(3).server(nil), attnReader(""), "?limit=2"))
	if len(got.Items) != 2 || got.Items[0].RunID != attnID(1000).String() || !got.Truncated || got.Total != nil {
		t.Errorf("limit cut: items = %d truncated = %v total = %v, want the 2 oldest, truncated, no total", len(got.Items), got.Truncated, got.Total)
	}
	got = decodeWork(t, getWork(t, seed(workRunScanLimit+1).server(nil), attnReader(""), "?limit=200"))
	if len(got.Items) != 200 || !got.Truncated || got.Total != nil {
		t.Errorf("scan bite: items = %d truncated = %v total = %v", len(got.Items), got.Truncated, got.Total)
	}
	// A bite is reported even when the visibility filter leaves few rows.
	f := seed(workRunScanLimit + 1)
	for i := range f.runs.runs[1:] {
		f.runs.runs[i+1].Repo = "beta/two"
	}
	got = decodeWork(t, getWork(t, workMember(f, newFakeRepoVisibility(map[string]bool{"acme/app": true})), memberIdentity(), ""))
	if len(got.Items) != 1 || !got.Truncated || got.Total != nil {
		t.Errorf("filtered bite: items = %d truncated = %v total = %v", len(got.Items), got.Truncated, got.Total)
	}
	f = seed(0)
	f.runs.shippedCut = true
	if got = decodeWork(t, getWork(t, f.server(nil), attnReader(""), "")); !got.Truncated || got.Total != nil {
		t.Errorf("shipped bite: truncated = %v total = %v", got.Truncated, got.Total)
	}
	f = seed(0)
	for i := 0; i < 3; i++ {
		f.runs.shipped = append(f.runs.shipped, run.ShippedWork{ID: attnID(i + 1), Repo: "a/b", MergedAt: workAgo(time.Duration(i) * time.Hour)})
	}
	if got = decodeWork(t, getWork(t, f.server(nil), attnReader(""), "?limit=2")); len(got.Shipped) != 2 || !got.Truncated || got.Total != nil {
		t.Errorf("shipped limit: %d rows truncated = %v total = %v", len(got.Shipped), got.Truncated, got.Total)
	}
}

func TestWork_ShippedRules(t *testing.T) {
	f := newWorkFakes()
	f.add(attnID(1), "acme/app", 5*time.Hour, "deploying", workStage(tDeploy, run.StageStateAwaitingDeployApproval, time.Hour)).Merged = true
	pr := "https://github.com/acme/app/pull/9"
	f.runs.shipped = []run.ShippedWork{
		{ID: attnID(1), Repo: "acme/app", MergedAt: workAgo(time.Hour)},                                                            // still deploying: listed once
		{ID: attnID(2), Repo: "acme/app", MergedAt: workAgo(3 * time.Hour), PullRequestURL: pr, CreatedAt: workAgo(9 * time.Hour)}, // same change, older run
		{ID: attnID(3), Repo: "acme/app", MergedAt: workAgo(3 * time.Hour), PullRequestURL: pr, CreatedAt: workAgo(8 * time.Hour)},
		{ID: attnID(4), Repo: "acme/app", MergedAt: workAgo(2 * time.Hour)},
	}
	got := decodeWork(t, getWork(t, f.server(nil), attnReader(""), ""))
	if len(got.Shipped) != 2 || got.Shipped[0].RunID != attnID(4).String() || got.Shipped[1].RunID != attnID(3).String() {
		t.Errorf("shipped = %+v, want run 4 then run 3", got.Shipped)
	}
	if len(got.Items) != 1 || *got.Total != 3 {
		t.Errorf("items = %d total = %v, want 1 and 3", len(got.Items), got.Total)
	}
}

// TestWork_Degrades: every optional read degrades by name, keeps the rows and
// drops total.
func TestWork_Degrades(t *testing.T) {
	boom := errors.New("boom")
	for reason, mut := range map[string]func(*workFakes, *Config){
		workDegradedShippedReadFailed:          func(f *workFakes, _ *Config) { f.runs.shippedErr = boom },
		workDegradedChildReadFailed:            func(f *workFakes, _ *Config) { f.runs.childErr = boom },
		workDegradedAmendmentReadFailed:        func(f *workFakes, _ *Config) { f.amends.err = boom },
		workDegradedAmendmentStoreUnconfigured: func(_ *workFakes, c *Config) { c.ScopeAmendmentRepo = nil },
		workDegradedDecisionReadFailed:         func(f *workFakes, _ *Config) { f.audit.err = boom },
		workDegradedDecisionStoreUnconfigured:  func(_ *workFakes, c *Config) { c.AuditRepo = nil },
		workDegradedCampaignReadFailed:         func(f *workFakes, _ *Config) { f.camps.err = boom },
		workDegradedCampaignStoreUnconfigured:  func(_ *workFakes, c *Config) { c.CampaignRepo = nil },
	} {
		t.Run(reason, func(t *testing.T) {
			f := newWorkFakes()
			f.add(attnID(1), "acme/app", time.Hour, "a", workStage(tPlan, stApproval, time.Hour))
			got := decodeWork(t, getWork(t, f.server(func(c *Config) { mut(f, c) }), attnReader(""), ""))
			if len(got.Degraded) != 1 || got.Degraded[0].Reason != reason {
				t.Fatalf("degraded = %+v, want exactly %s", got.Degraded, reason)
			}
			if strings.Contains(got.Degraded[0].Detail, "boom") {
				t.Error("the detail carries a raw store error")
			}
			if len(got.Items) != 1 || got.Total != nil {
				t.Errorf("items = %d total = %v, want the row and no total", len(got.Items), got.Total)
			}
		})
	}
	// Without its runs or stages the list means nothing.
	for name, mut := range map[string]func(*workFakes){
		"runs":   func(f *workFakes) { f.runs.runsErr = boom },
		"stages": func(f *workFakes) { f.runs.stageErr = boom },
	} {
		f := newWorkFakes()
		f.add(attnID(1), "acme/app", time.Hour, "a", workStage(tPlan, stApproval, time.Hour))
		mut(f)
		if rec := getWork(t, f.server(nil), attnReader(""), ""); rec.Code != 500 {
			t.Errorf("%s read failed: status = %d, want 500", name, rec.Code)
		}
	}
}
