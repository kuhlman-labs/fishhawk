package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/specialistjob"
)

// The repository all stop's admission points (ADR-151 D5, E116.1 / #5710,
// slice 2): the host-dispatch marker and specialist-job create and admission.
// Every refusal is read back from committed state (the stage row, the slot
// row, the job row), never from the response alone.

// --- the host-dispatch marker ---------------------------------------------

type allStopMarkerFixture struct {
	s    *Server
	rr   *orchestratorRepo
	fake *fakeAllStopStore
}

func newAllStopMarkerFixture(t *testing.T) *allStopMarkerFixture {
	t.Helper()
	f := &allStopMarkerFixture{rr: newOrchestratorRepo(), fake: newFakeAllStopStore()}
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: newHoldAudit(), AllStopStore: f.fake})
	return f
}

// implStage seeds a fully admissible implement stage (no hold, no group, no
// memory hold) of an untenanted run on repo "x/y", in state.
func (f *allStopMarkerFixture) implStage(state run.StageState) *run.Stage {
	r := f.rr.seedRun()
	st := f.rr.seedStage(r.ID, 0, state)
	f.rr.mu.Lock()
	st.Type = run.StageTypeImplement
	f.rr.mu.Unlock()
	return st
}

func (f *allStopMarkerFixture) stageState(t *testing.T, id uuid.UUID) run.StageState {
	t.Helper()
	st, err := f.rr.GetStage(context.Background(), id)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	return st.State
}

func releaseAllStopForTest(t *testing.T, store AllStopStore, partition *uuid.UUID, repo, subject, stopID string) {
	t.Helper()
	_, err := store.Apply(context.Background(), allstop.ApplyParams{
		Partition: partition, Repo: repo, Actor: subject, ActorKind: audit.ActorUser, Timestamp: time.Now().UTC(),
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Release(st, allstop.ReleaseInput{
			Repo: repo, StopID: stopID, Actor: subject, ActorKind: string(audit.ActorUser),
			Partition: partition, Acknowledgment: "released for the test",
		})
	})
	if err != nil {
		t.Fatalf("release all stop %s: %v", stopID, err)
	}
}

// TestHostDispatch_RepositoryAllStopRefusesMarker is the issue's marker
// counterfactual: without the guard the otherwise admissible stage answers
// 200 transitioned:true and reads dispatched.
func TestHostDispatch_RepositoryAllStopRefusesMarker(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateAwaitingHostDispatch)
	stop := engageAllStopForTest(t, f.fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	code, details := decodeAllStopError(t, w)
	if w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("marker = %d %s, want 409 repository_all_stop", w.Code, w.Body.String())
	}
	if got := allStopStopIDs(t, details); len(got) != 1 || got[0] != stop.StopID {
		t.Fatalf("refusal stops = %v, want [%s]", got, stop.StopID)
	}
	if details["repo"] != "x/y" || details["next_step"] != allStopNextStep || details["release_by"] == nil {
		t.Fatalf("refusal details = %v", details)
	}
	if got := f.stageState(t, st.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("refused stage reads %s, want awaiting_host_dispatch (untouched)", got)
	}
}

// TestHostDispatch_AllStopPendingStageRefused: the pending arm (the first
// plan-stage spawn) is refused the same way.
func TestHostDispatch_AllStopPendingStageRefused(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStatePending)
	engageAllStopForTest(t, f.fake, nil, "x/y", allStopTestOwner, allStopTestReason)
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("pending marker = %d %s, want 409 repository_all_stop", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStatePending {
		t.Fatalf("refused stage reads %s, want pending", got)
	}
}

// TestHostDispatch_AllStopDispatchedArmCarriesBlock: re-POSTing a dispatched
// stage keeps the 200 transitioned:false contract and carries the block.
func TestHostDispatch_AllStopDispatchedArmCarriesBlock(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateDispatched)
	stop := engageAllStopForTest(t, f.fake, nil, "x/y", allStopTestOwner, allStopTestReason)

	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("dispatched marker = %d %s, want 200", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Fatalf("dispatched marker = %+v, want transitioned:false dispatched", resp)
	}
	if resp.AllStop == nil || len(resp.AllStop.Stops) != 1 || resp.AllStop.Stops[0].StopID != stop.StopID {
		t.Fatalf("dispatched arm all_stop = %+v, want stop %s", resp.AllStop, stop.StopID)
	}
	if resp.AllStopUnavailable {
		t.Fatal("all_stop_unavailable set on a readable stop")
	}
	if !strings.Contains(w.Body.String(), `"all_stop":{`) || !strings.Contains(w.Body.String(), `"stop_id":"`+stop.StopID+`"`) {
		t.Fatalf("wire body lacks all_stop.stops[0].stop_id: %s", w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStateDispatched {
		t.Fatalf("stage reads %s, want dispatched (no transition)", got)
	}
}

// TestHostDispatch_AllStopDispatchedArmAbsentWithoutStop: no stop, no block,
// so the dead-runner re-dispatch proceeds exactly as before.
func TestHostDispatch_AllStopDispatchedArmAbsentWithoutStop(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateDispatched)
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "all_stop") {
		t.Fatalf("dispatched marker without a stop = %d %s, want 200 with no all_stop field", w.Code, w.Body.String())
	}
}

func TestHostDispatch_AllStopDispatchedArmUnavailable(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateDispatched)
	f.fake.readErr = errors.New("chain read failed")
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("dispatched marker = %d %s, want 200", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if resp.Transitioned || !resp.AllStopUnavailable || resp.AllStop != nil {
		t.Fatalf("dispatched arm on a read error = %+v, want all_stop_unavailable:true", resp)
	}
	if !strings.Contains(w.Body.String(), `"all_stop_unavailable":true`) {
		t.Fatalf("wire body lacks all_stop_unavailable: %s", w.Body.String())
	}
}

func TestHostDispatch_RunningStageUnchangedUnderAllStop(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateRunning)
	engageAllStopForTest(t, f.fake, nil, "x/y", allStopTestOwner, allStopTestReason)
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != "dispatch_not_admissible" {
		t.Fatalf("running marker = %d %s, want 409 dispatch_not_admissible", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStateRunning {
		t.Fatalf("stage reads %s, want running", got)
	}
}

func TestHostDispatch_AllStopReadErrorFailsClosed(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateAwaitingHostDispatch)
	f.fake.readErr = errors.New("chain read failed")
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusServiceUnavailable || code != allStopUnavailableCode {
		t.Fatalf("marker on a read error = %d %s, want 503 repository_all_stop_unavailable", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("stage reads %s, want awaiting_host_dispatch", got)
	}
}

// TestHostDispatch_AllStopOtherRepoAdmits: a stop on another repository
// does not bind this run.
func TestHostDispatch_AllStopOtherRepoAdmits(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateAwaitingHostDispatch)
	engageAllStopForTest(t, f.fake, nil, "other/repo", allStopTestOwner, allStopTestReason)
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK || !decodeHostDispatch(t, w).Transitioned {
		t.Fatalf("marker = %d %s, want 200 transitioned:true", w.Code, w.Body.String())
	}
}

func TestHostDispatch_AllStopReleasedAdmits(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateAwaitingHostDispatch)
	stop := engageAllStopForTest(t, f.fake, nil, "x/y", allStopTestOwner, allStopTestReason)
	if w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator); w.Code != http.StatusConflict {
		t.Fatalf("marker under the stop = %d, want 409", w.Code)
	}
	releaseAllStopForTest(t, f.fake, nil, "x/y", allStopTestOwner, stop.StopID)
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK || !decodeHostDispatch(t, w).Transitioned {
		t.Fatalf("marker after release = %d %s, want 200 transitioned:true", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStateDispatched {
		t.Fatalf("stage reads %s after release, want dispatched", got)
	}
}

// allStopRaceRepo makes the marker's CAS lose to a concurrent winner that
// already marked the stage dispatched, while a stop engages between the
// guard's read and the CAS (onCAS), so the post-CAS StageStateChangedError
// re-load arm is the only place the block can come from.
type allStopRaceRepo struct {
	*orchestratorRepo
	onCAS func(id uuid.UUID)
}

func (r *allStopRaceRepo) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if r.onCAS != nil {
		r.onCAS(id)
	}
	return r.orchestratorRepo.TransitionStageFrom(ctx, id, from, to, c)
}

// TestHostDispatch_AllStopStateChangedArmCarriesBlock (V6b): the post-CAS
// StageStateChangedError arm's 200 transitioned:false carries the block.
func TestHostDispatch_AllStopStateChangedArmCarriesBlock(t *testing.T) {
	rr := newOrchestratorRepo()
	fake := newFakeAllStopStore()
	var stopID string
	race := &allStopRaceRepo{orchestratorRepo: rr}
	race.onCAS = func(id uuid.UUID) {
		stopID = engageAllStopForTest(t, fake, nil, "x/y", allStopTestOwner, allStopTestReason).StopID
		rr.mu.Lock()
		rr.stagesByID[id].State = run.StageStateDispatched
		rr.stampDispatchedLocked(rr.stagesByID[id])
		rr.mu.Unlock()
	}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: race, AuditRepo: newHoldAudit(), AllStopStore: fake})
	r := rr.seedRun()
	st := rr.seedStage(r.ID, 0, run.StageStateAwaitingHostDispatch)
	rr.mu.Lock()
	st.Type = run.StageTypeImplement
	rr.mu.Unlock()

	w := postHostDispatch(t, s, r.ID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("marker = %d %s, want 200 (the re-load arm)", w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(t, w)
	if resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		t.Fatalf("marker = %+v, want transitioned:false dispatched", resp)
	}
	if resp.AllStop == nil || len(resp.AllStop.Stops) != 1 || resp.AllStop.Stops[0].StopID != stopID {
		t.Fatalf("re-load arm all_stop = %+v, want stop %s", resp.AllStop, stopID)
	}
}

// --- the marker over postgres -----------------------------------------------

func allStopSCPG(t *testing.T, store func(*pgxpool.Pool) AllStopStore, mut func(*Config, *pgxpool.Pool)) *scPG {
	t.Helper()
	return newSCPGWith(t, pgStore, func(cfg *Config, pool *pgxpool.Pool) {
		cfg.AllStopStore = store(pool)
		if mut != nil {
			mut(cfg, pool)
		}
	})
}

// TestHostDispatch_AllStopPrecedesSlotQueue: with the host's capacity full,
// a stopped stage would otherwise QUEUE (a stage_concurrency_slots row); the
// guard precedes admission, so no slot row exists.
func TestHostDispatch_AllStopPrecedesSlotQueue(t *testing.T) {
	fake := newFakeAllStopStore()
	f := allStopSCPG(t, func(*pgxpool.Pool) AllStopStore { return fake }, withDefaultHostCapacity(1))
	holder := f.stage("o/free", run.StageTypeImplement)
	f.admitted(holder, hostBody("h1"))
	stopped := f.stage("o/stopped", run.StageTypeImplement)
	engageAllStopForTest(t, fake, nil, "o/stopped", allStopTestOwner, allStopTestReason)

	w := f.mark(stopped, hostBody("h1"))
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("marker = %d %s, want 409 repository_all_stop", w.Code, w.Body.String())
	}
	if row, ok := f.slot(stopped.ID); ok {
		t.Fatalf("a stopped stage took a slot row: %+v", row)
	}
	if got := f.state(stopped.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("stopped stage reads %s, want awaiting_host_dispatch", got)
	}
}

// TestAllStop_AccountBoundEngagerBindsUntenantedRun_Postgres: a stop engaged
// in account A's partition through the real allstop.Store binds an
// UNTENANTED run on the same repository (allstop.Binds), so its marker is
// refused.
func TestAllStop_AccountBoundEngagerBindsUntenantedRun_Postgres(t *testing.T) {
	var store *allstop.Store
	f := allStopSCPG(t, func(pool *pgxpool.Pool) AllStopStore {
		store = allstop.NewStore(pool)
		return store
	}, nil)
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "allstop-admission-"+acct.String())
	st := f.stage("o/frozen", run.StageTypeImplement)
	stop := engageAllStopForTest(t, store, &acct, "o/frozen", allStopTestOwner, allStopTestReason)

	w := f.mark(st, hostBody("h1"))
	code, details := decodeAllStopError(t, w)
	if w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("marker = %d %s, want 409 repository_all_stop", w.Code, w.Body.String())
	}
	if got := allStopStopIDs(t, details); len(got) != 1 || got[0] != stop.StopID {
		t.Fatalf("refusal stops = %v, want [%s]", got, stop.StopID)
	}
	if got := f.state(st.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("stage reads %s, want awaiting_host_dispatch", got)
	}
}

// --- specialist jobs --------------------------------------------------------

// sjAllStopCampaignRepo answers the campaign account and repository reads
// from fixed maps; getErr fails GetCampaign only.
type sjAllStopCampaignRepo struct {
	campaign.BaseFake
	accounts map[uuid.UUID]string
	repos    map[uuid.UUID]string
	getErr   error
}

func (r sjAllStopCampaignRepo) GetCampaignAccountID(_ context.Context, id uuid.UUID) (string, error) {
	acct, ok := r.accounts[id]
	if !ok {
		return "", campaign.ErrNotFound
	}
	return acct, nil
}

func (r sjAllStopCampaignRepo) GetCampaign(_ context.Context, id uuid.UUID) (*campaign.Campaign, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	repo, ok := r.repos[id]
	if !ok {
		return nil, campaign.ErrNotFound
	}
	return &campaign.Campaign{ID: id, Repo: repo}, nil
}

func newSJAllStop(t *testing.T) (*sjPG, *fakeAllStopStore) {
	t.Helper()
	f := newSJPG(t)
	fake := newFakeAllStopStore()
	f.srv.cfg.AllStopStore = fake
	return f, fake
}

// sjRequestRaw POSTs a request and returns the recorder.
func (f *sjPG) requestRaw(k specialistjob.Kind, subject map[string]any) *httptest.ResponseRecorder {
	f.t.Helper()
	return sjCall(f.t, f.srv.handleRequestSpecialistJob, http.MethodPost, "/v0/specialist-jobs", "",
		sjRequestBody(f.t, k, subject), sjOperator)
}

const sjStoppedRepo = "kuhlman-labs/fishhawk" // the repository seedRun uses

func TestSpecialistJob_AnyNamedRepositoryStoppedRefused(t *testing.T) {
	cid := uuid.New()
	cases := []struct {
		name     string
		subject  func(f *sjPG) map[string]any
		stopped  string
		wantRepo string
	}{
		{name: "run_id names a stopped repository, subject.repo clean", stopped: sjStoppedRepo, wantRepo: sjStoppedRepo,
			subject: func(f *sjPG) map[string]any {
				return map[string]any{"repo": "o/clean", "run_id": f.seedRun(nil).String(), "head_sha": sjSHA1}
			}},
		{name: "campaign_id names a stopped repository", stopped: "o/campaigned", wantRepo: "o/campaigned",
			subject: func(*sjPG) map[string]any {
				return map[string]any{"repo": "o/clean", "campaign_id": cid.String(), "head_sha": sjSHA1}
			}},
		{name: "subject.repo stopped", stopped: "o/direct", wantRepo: "o/direct",
			subject: func(*sjPG) map[string]any { return map[string]any{"repo": "o/direct", "head_sha": sjSHA1} }},
		{name: "nothing stopped", stopped: "",
			subject: func(f *sjPG) map[string]any {
				return map[string]any{"repo": "o/clean", "run_id": f.seedRun(nil).String(), "head_sha": sjSHA1}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, fake := newSJAllStop(t)
			f.srv.cfg.CampaignRepo = sjAllStopCampaignRepo{
				accounts: map[uuid.UUID]string{cid: ""}, repos: map[uuid.UUID]string{cid: "o/campaigned"},
			}
			if tc.stopped != "" {
				engageAllStopForTest(t, fake, nil, tc.stopped, allStopTestOwner, allStopTestReason)
			}
			w := f.requestRaw(specialistjob.KindInventory, tc.subject(f))
			if tc.wantRepo == "" {
				if w.Code != http.StatusCreated || f.jobCount() != 1 {
					t.Fatalf("unstopped request = %d %s (jobs %d), want 201", w.Code, w.Body.String(), f.jobCount())
				}
				return
			}
			code, details := decodeAllStopError(t, w)
			if w.Code != http.StatusConflict || code != allStopCode || details["repo"] != tc.wantRepo {
				t.Fatalf("request = %d %s, want 409 repository_all_stop naming %s", w.Code, w.Body.String(), tc.wantRepo)
			}
			if n := f.jobCount(); n != 0 {
				t.Fatalf("a refused request created %d jobs", n)
			}
		})
	}
}

// TestSpecialistJob_DraftRefusedUnderStop: a draft (CreateCompleted) is a
// request of every kind too.
func TestSpecialistJob_DraftRefusedUnderStop(t *testing.T) {
	f, fake := newSJAllStop(t)
	engageAllStopForTest(t, fake, nil, "o/direct", allStopTestOwner, allStopTestReason)
	w := f.requestRaw(specialistjob.KindDraft, map[string]any{"repo": "o/direct"})
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("draft = %d %s, want 409 repository_all_stop", w.Code, w.Body.String())
	}
	if n := f.jobCount(); n != 0 {
		t.Fatalf("a refused draft created %d jobs", n)
	}
}

// TestSpecialistJob_ForeignAccountRunIDGets404: a subject run in another
// account contributes nothing; the store's existing 404 answers and no stop
// is named.
func TestSpecialistJob_ForeignAccountRunIDGets404(t *testing.T) {
	f, fake := newSJAllStop(t)
	acct := f.account()
	runID := f.seedRun(&acct)
	engageAllStopForTest(t, fake, &acct, sjStoppedRepo, allStopTestOwner, allStopTestReason)
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"run_id": runID.String(), "head_sha": sjSHA1})
	requireCrewRefusal(t, w, http.StatusNotFound, "run_not_found")
	if strings.Contains(w.Body.String(), "stop_id") {
		t.Fatalf("404 discloses a stop: %s", w.Body.String())
	}
}

// TestSpecialistJob_DirectRepoRefusalCarriesIDsOnly (R7): a same-partition
// human caller whose render alone WOULD show prose gets stop ids and
// release_by only for a directly named repository.
func TestSpecialistJob_DirectRepoRefusalCarriesIDsOnly(t *testing.T) {
	f, fake := newSJAllStop(t)
	stop := engageAllStopForTest(t, fake, nil, "o/direct", allStopTestOwner, allStopTestReason)
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"repo": "o/direct", "head_sha": sjSHA1})
	code, details := decodeAllStopError(t, w)
	if w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("request = %d %s, want 409", w.Code, w.Body.String())
	}
	if got := allStopStopIDs(t, details); len(got) != 1 || got[0] != stop.StopID || details["release_by"] == nil {
		t.Fatalf("details = %v, want stop %s and release_by", details, stop.StopID)
	}
	assertNoProse(t, "direct subject.repo refusal", w.Body.String())
}

// TestSpecialistJob_CampaignDerivedRefusalCarriesReason is the positive pin:
// a visible campaign's repository renders the caller-aware prose.
func TestSpecialistJob_CampaignDerivedRefusalCarriesReason(t *testing.T) {
	f, fake := newSJAllStop(t)
	cid := uuid.New()
	f.srv.cfg.CampaignRepo = sjAllStopCampaignRepo{
		accounts: map[uuid.UUID]string{cid: ""}, repos: map[uuid.UUID]string{cid: "o/campaigned"},
	}
	engageAllStopForTest(t, fake, nil, "o/campaigned", allStopTestOwner, allStopTestReason)
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"campaign_id": cid.String(), "head_sha": sjSHA1})
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("request = %d %s, want 409", w.Code, w.Body.String())
	}
	assertProse(t, "campaign-derived refusal", w.Body.String())
}

// TestSpecialistJob_RunDerivedRefusalCarriesReason: a same-partition run's
// repository is proven visible too.
func TestSpecialistJob_RunDerivedRefusalCarriesReason(t *testing.T) {
	f, fake := newSJAllStop(t)
	engageAllStopForTest(t, fake, nil, sjStoppedRepo, allStopTestOwner, allStopTestReason)
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"run_id": f.seedRun(nil).String(), "head_sha": sjSHA1})
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("request = %d %s, want 409", w.Code, w.Body.String())
	}
	assertProse(t, "run-derived refusal", w.Body.String())
}

func TestSpecialistJob_AllStopReadErrorFailsClosed(t *testing.T) {
	f, fake := newSJAllStop(t)
	fake.readErr = errors.New("chain read failed")
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"repo": "o/direct", "head_sha": sjSHA1})
	requireCrewRefusal(t, w, http.StatusServiceUnavailable, allStopUnavailableCode)
	if n := f.jobCount(); n != 0 {
		t.Fatalf("a refused request created %d jobs", n)
	}
}

// allStopErrRunRepo fails GetRun with a non-not-found error.
type allStopErrRunRepo struct{ run.Repository }

func (allStopErrRunRepo) GetRun(context.Context, uuid.UUID) (*run.Run, error) {
	return nil, errors.New("runs read failed")
}

func TestSpecialistJob_SubjectRunReadErrorFailsClosed(t *testing.T) {
	f, _ := newSJAllStop(t)
	runID := f.seedRun(nil)
	f.srv.cfg.RunRepo = allStopErrRunRepo{f.srv.cfg.RunRepo}
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"run_id": runID.String(), "head_sha": sjSHA1})
	requireCrewRefusal(t, w, http.StatusServiceUnavailable, allStopUnavailableCode)
	if n := f.jobCount(); n != 0 {
		t.Fatalf("a refused request created %d jobs", n)
	}
}

func TestSpecialistJob_SubjectCampaignReadErrorFailsClosed(t *testing.T) {
	f, _ := newSJAllStop(t)
	cid := uuid.New()
	f.srv.cfg.CampaignRepo = sjAllStopCampaignRepo{accounts: map[uuid.UUID]string{cid: ""}, getErr: errors.New("campaigns read failed")}
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"campaign_id": cid.String(), "head_sha": sjSHA1})
	requireCrewRefusal(t, w, http.StatusServiceUnavailable, allStopUnavailableCode)
	if n := f.jobCount(); n != 0 {
		t.Fatalf("a refused request created %d jobs", n)
	}
}

// TestSpecialistJob_NoRepoAdmitted: a stop on another repository leaves a
// request naming none of its repositories admitted.
func TestSpecialistJob_NoRepoAdmitted(t *testing.T) {
	f, fake := newSJAllStop(t)
	engageAllStopForTest(t, fake, nil, "o/elsewhere", allStopTestOwner, allStopTestReason)
	w := f.requestRaw(specialistjob.KindInventory, map[string]any{"repo": "o/clean", "head_sha": sjSHA1})
	if w.Code != http.StatusCreated || f.jobCount() != 1 {
		t.Fatalf("request = %d %s, want 201", w.Code, w.Body.String())
	}
}

// --- specialist-job admission -------------------------------------------------

// sjJobNonce reads the stored state and execution nonce of a job.
func (f *sjPG) jobStateNonce(jobID string) (string, string) {
	f.t.Helper()
	var state, nonce string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT state, COALESCE(execution_nonce, '') FROM specialist_jobs WHERE id = $1`, jobID).Scan(&state, &nonce); err != nil {
		f.t.Fatalf("read job: %v", err)
	}
	return state, nonce
}

func TestSpecialistJobAdmission_QueuedStaysQueuedUnderStop(t *testing.T) {
	f, fake := newSJAllStop(t)
	job, _ := f.queuedJob(specialistjob.KindInventory)
	engageAllStopForTest(t, fake, nil, sjStoppedRepo, allStopTestOwner, allStopTestReason)
	w := f.admit(job.JobID, "nonce-a", sjOperator)
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("admission = %d %s, want 409 repository_all_stop", w.Code, w.Body.String())
	}
	if state, nonce := f.jobStateNonce(job.JobID); state != "queued" || nonce != "" {
		t.Fatalf("refused job reads state=%s nonce=%q, want queued with no nonce", state, nonce)
	}
}

func TestSpecialistJobAdmission_StaleTakeoverRefusedUnderStop(t *testing.T) {
	f, fake := newSJAllStop(t)
	job, _ := f.queuedJob(specialistjob.KindInventory)
	decodeSJ[specialistJobAdmissionResponse](t, f.admit(job.JobID, "nonce-old", sjOperator), http.StatusOK)
	f.exec(`UPDATE specialist_jobs SET last_seen_at = clock_timestamp() - make_interval(secs => $2) WHERE id = $1`,
		job.JobID, concurrency.JobHeartbeatTTL.Seconds()+30)
	engageAllStopForTest(t, fake, nil, sjStoppedRepo, allStopTestOwner, allStopTestReason)
	w := f.admit(job.JobID, "nonce-new", sjOperator)
	if code, _ := decodeAllStopError(t, w); w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("takeover = %d %s, want 409 repository_all_stop", w.Code, w.Body.String())
	}
	if state, nonce := f.jobStateNonce(job.JobID); state != "running" || nonce != "nonce-old" {
		t.Fatalf("job reads state=%s nonce=%q, want running under nonce-old", state, nonce)
	}
}

func TestSpecialistJobAdmission_SameNonceHeartbeatExempt(t *testing.T) {
	f, fake := newSJAllStop(t)
	job, _ := f.queuedJob(specialistjob.KindInventory)
	decodeSJ[specialistJobAdmissionResponse](t, f.admit(job.JobID, "nonce-a", sjOperator), http.StatusOK)
	f.exec(`UPDATE specialist_jobs SET last_seen_at = clock_timestamp() - interval '10 seconds' WHERE id = $1`, job.JobID)
	before := decodeSJ[specialistJobResponse](t, f.get(job.JobID, sjOperator), http.StatusOK).LastSeenAt
	engageAllStopForTest(t, fake, nil, sjStoppedRepo, allStopTestOwner, allStopTestReason)
	hb := decodeSJ[specialistJobAdmissionResponse](t, f.admit(job.JobID, "nonce-a", sjOperator), http.StatusOK)
	if !hb.Admitted || !hb.Job.LastSeenAt.After(before) {
		t.Fatalf("heartbeat under a stop = %+v (last_seen before %s), want admitted and advanced", hb, before)
	}
}

func TestSpecialistJobAdmission_RefusalCarriesIDsOnly(t *testing.T) {
	f, fake := newSJAllStop(t)
	// The job's subject names a same-partition run, so the CREATE render
	// would show prose; the admission caller is not shown to have passed the
	// creator's checks, so the admission refusal must not.
	job, _ := f.queuedJob(specialistjob.KindInventory)
	stop := engageAllStopForTest(t, fake, nil, sjStoppedRepo, allStopTestOwner, allStopTestReason)
	w := f.admit(job.JobID, "nonce-a", sjOperator)
	code, details := decodeAllStopError(t, w)
	if w.Code != http.StatusConflict || code != allStopCode {
		t.Fatalf("admission = %d %s, want 409", w.Code, w.Body.String())
	}
	if got := allStopStopIDs(t, details); len(got) != 1 || got[0] != stop.StopID || details["release_by"] == nil {
		t.Fatalf("details = %v, want stop %s and release_by", details, stop.StopID)
	}
	assertNoProse(t, "admission refusal", w.Body.String())
}

func TestSpecialistJobAdmission_ReadErrorFailsClosed(t *testing.T) {
	f, fake := newSJAllStop(t)
	job, _ := f.queuedJob(specialistjob.KindInventory)
	fake.readErr = errors.New("chain read failed")
	w := f.admit(job.JobID, "nonce-a", sjOperator)
	requireCrewRefusal(t, w, http.StatusServiceUnavailable, allStopUnavailableCode)
	if state, nonce := f.jobStateNonce(job.JobID); state != "queued" || nonce != "" {
		t.Fatalf("refused job reads state=%s nonce=%q, want queued", state, nonce)
	}
}

// TestSpecialistJobAdmission_ForeignJob404: the pre-admission read is
// account-scoped, so a foreign job answers the existing 404 and no stop.
func TestSpecialistJobAdmission_ForeignJob404(t *testing.T) {
	f, fake := newSJAllStop(t)
	acct := f.account()
	tenant := sjIdentity(Identity{Subject: "github:tenant", TokenID: "t", Scopes: []string{"write:stages", "read:runs"}, AccountID: acct.String()})
	job := f.request(specialistjob.KindInventory, map[string]any{"repo": "o/tenant", "head_sha": sjSHA1}, tenant)
	engageAllStopForTest(t, fake, &acct, "o/tenant", allStopTestOwner, allStopTestReason)
	w := f.admit(job.JobID, "n", sjOperator)
	requireCrewRefusal(t, w, http.StatusNotFound, "specialist_job_not_found")
}

// TestSpecialistJobAdmission_ForeignCampaignContributesNothing: admission
// re-checks the STORED subject's campaign account against the job's, so a
// campaign that no longer reads as the job's account contributes no
// repository (and discloses no stop).
func TestSpecialistJobAdmission_ForeignCampaignContributesNothing(t *testing.T) {
	f, fake := newSJAllStop(t)
	cid := uuid.New()
	f.srv.cfg.CampaignRepo = sjAllStopCampaignRepo{
		accounts: map[uuid.UUID]string{cid: ""}, repos: map[uuid.UUID]string{cid: "o/campaigned"},
	}
	job := f.request(specialistjob.KindInventory, map[string]any{"campaign_id": cid.String(), "head_sha": sjSHA1}, sjOperator)
	f.srv.cfg.CampaignRepo = sjAllStopCampaignRepo{
		accounts: map[uuid.UUID]string{cid: uuid.NewString()}, repos: map[uuid.UUID]string{cid: "o/campaigned"},
	}
	engageAllStopForTest(t, fake, nil, "o/campaigned", allStopTestOwner, allStopTestReason)
	adm := decodeSJ[specialistJobAdmissionResponse](t, f.admit(job.JobID, "nonce-a", sjOperator), http.StatusOK)
	if !adm.Admitted {
		t.Fatalf("admission = %+v, want admitted (the foreign campaign names no repository)", adm)
	}
}
