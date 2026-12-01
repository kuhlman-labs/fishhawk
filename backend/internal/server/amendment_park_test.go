package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

// Fixed ids in testdata/wire/amendment_park_report.json; the tests substitute
// the real run, stage and amendment ids.
const (
	amendParkFixtureRunID   = "11111111-1111-4111-8111-111111111111"
	amendParkFixtureStageID = "22222222-2222-4222-8222-222222222222"
	amendParkFixtureAmendID = "33333333-3333-4333-8333-333333333333"
	amendParkFixtureSHA     = "4444444444444444444444444444444444444444"
)

// amendParkE2E is a pgtest harness with real run, audit, signing and
// scope-amendment repositories and an implement stage walked to running.
type amendParkE2E struct {
	s         *Server
	runRepo   run.Repository
	auditRepo audit.Repository
	amendRepo scopeamendment.Repository
	runID     uuid.UUID
	stageID   uuid.UUID
	priv      ed25519.PrivateKey
	advances  *int
}

// amendParkE2EOpts shapes the harness: a decomposition child run, or a
// wrapped run / scope-amendment repository.
type amendParkE2EOpts struct {
	child     bool
	wrapRun   func(run.Repository) run.Repository
	wrapAmend func(scopeamendment.Repository) scopeamendment.Repository
	wrapAudit func(audit.Repository) audit.Repository
}

func amendParkE2ENew(t *testing.T, o amendParkE2EOpts) *amendParkE2E {
	t.Helper()
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	runRepo := run.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)
	signingRepo := signing.NewPostgresRepository(pool)
	amendRepo := scopeamendment.NewPostgresRepository(pool)

	params := run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	}
	if o.child {
		parent, err := runRepo.CreateRun(ctx, params)
		if err != nil {
			t.Fatalf("create parent run: %v", err)
		}
		params.DecomposedFrom = &parent.ID
	}
	realRun, err := runRepo.CreateRun(ctx, params)
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	st, err := runRepo.CreateStage(ctx, run.CreateStageParams{
		RunID: realRun.ID, Sequence: 0, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create implement stage: %v", err)
	}
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		if _, err := runRepo.TransitionStage(ctx, st.ID, to, nil); err != nil {
			t.Fatalf("transition implement stage to %s: %v", to, err)
		}
	}
	key, err := signingRepo.Issue(ctx, realRun.ID, signing.DefaultTTL)
	if err != nil {
		t.Fatalf("issue signing key: %v", err)
	}

	rr := runRepo
	if o.wrapRun != nil {
		rr = o.wrapRun(runRepo)
	}
	var ar = amendRepo
	if o.wrapAmend != nil {
		ar = o.wrapAmend(amendRepo)
	}
	var au = auditRepo
	if o.wrapAudit != nil {
		au = o.wrapAudit(auditRepo)
	}
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, SigningRepo: signingRepo,
		ArtifactRepo: newFakeArtifactRepo(), ScopeAmendmentRepo: ar,
	})
	advances := 0
	prev := amendParkAdvance
	amendParkAdvance = func(context.Context, *Server, uuid.UUID) error { advances++; return nil }
	t.Cleanup(func() { amendParkAdvance = prev })
	return &amendParkE2E{
		s: s, runRepo: runRepo, auditRepo: auditRepo, amendRepo: amendRepo,
		runID: realRun.ID, stageID: st.ID, priv: key.PrivateKey, advances: &advances,
	}
}

// amendParkSeedPending files one pending amendment on the harness stage.
func (e *amendParkE2E) amendParkSeedPending(t *testing.T, path string) *scopeamendment.Amendment {
	t.Helper()
	a, err := e.amendRepo.Create(context.Background(), scopeamendment.CreateParams{
		RunID: e.runID, StageID: e.stageID, Reason: "the seam needs it",
		Paths: []scopeamendment.PathEntry{{Path: path, Operation: scopeamendment.OperationModify}},
	})
	if err != nil {
		t.Fatalf("create amendment: %v", err)
	}
	return a
}

// amendParkFixture returns the shared wire fixture with the harness ids
// substituted for the fixture's fixed ids.
func (e *amendParkE2E) amendParkFixture(t *testing.T, amendID uuid.UUID) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "testdata", "wire", "amendment_park_report.json"))
	if err != nil {
		t.Fatalf("read amendment_park_report.json: %v", err)
	}
	s := strings.TrimSuffix(string(b), "\n")
	s = strings.NewReplacer(amendParkFixtureRunID, e.runID.String(), amendParkFixtureStageID, e.stageID.String(),
		amendParkFixtureAmendID, amendID.String()).Replace(s)
	return []byte(s)
}

func (e *amendParkE2E) amendParkPost(t *testing.T, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	return shipPRRequest(t, e.s, e.runID, e.stageID, e.priv, body, "")
}

func (e *amendParkE2E) amendParkStage(t *testing.T) *run.Stage {
	t.Helper()
	st, err := e.runRepo.GetStage(context.Background(), e.stageID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	return st
}

func (e *amendParkE2E) amendParkEntries(t *testing.T, category string) []*audit.Entry {
	t.Helper()
	all, err := e.auditRepo.ListForRunByCategory(context.Background(), e.runID, category)
	if err != nil {
		t.Fatalf("ListForRunByCategory(%s): %v", category, err)
	}
	return all
}

func (e *amendParkE2E) amendParkDecide(t *testing.T, id uuid.UUID, decision string) *httptest.ResponseRecorder {
	t.Helper()
	return postDecision(t, e.s, e.runID, id, `{"decision":"`+decision+`","reason":"ok"}`,
		func(r *http.Request) *http.Request { return withOperatorIdentity(r, "write:stages") })
}

// amendParkErrorCode decodes the error envelope's code.
func amendParkErrorCode(t *testing.T, body []byte) (string, map[string]any) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error envelope: %v; body=%s", err, body)
	}
	return env.Error.Code, env.Error.Details
}

// amendParkParked parks the harness stage through the real handler.
func (e *amendParkE2E) amendParkParked(t *testing.T, ids ...uuid.UUID) {
	t.Helper()
	w := e.amendParkPost(t, e.amendParkFixture(t, ids[0]))
	if w.Code != http.StatusOK {
		t.Fatalf("amendment_park status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if st := e.amendParkStage(t); st.State != run.StageStateAwaitingScopeDecision {
		t.Fatalf("stage = %q after the park, want awaiting_scope_decision", st.State)
	}
}

// TestPullRequest_AmendmentPark_ParksStage (6): the shared wire fixture parks a
// running implement stage with a pending row. Counterfactual: return before the
// park call; the stage reads running.
func TestPullRequest_AmendmentPark_ParksStage(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp pullRequestAmendmentParkResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Outcome != outcomeAmendmentPark || resp.Resumed {
		t.Errorf("response = %+v, want outcome amendment_park, resumed false", resp)
	}
	st := e.amendParkStage(t)
	if st.State != run.StageStateAwaitingScopeDecision {
		t.Fatalf("stage = %q, want awaiting_scope_decision", st.State)
	}
	p := st.ScopeCompletenessPark
	if !p.IsAmendmentPark() || len(p.PendingAmendmentIDs) != 1 || p.PendingAmendmentIDs[0] != a.ID.String() {
		t.Fatalf("park = %+v, want pending_amendment_ids [%s]", p, a.ID)
	}
	wantRef := "refs/fishhawk/checkpoints/" + e.runID.String() + "/" + e.stageID.String() + "-amendment-park-1"
	if p.CheckpointRef != wantRef || p.CheckpointSHA != amendParkFixtureSHA {
		t.Errorf("checkpoint = %q/%q, want %q/%q", p.CheckpointRef, p.CheckpointSHA, wantRef, amendParkFixtureSHA)
	}
	if p.HeldCommitSHA != "" {
		t.Errorf("held_commit_sha = %q, want empty on an amendment park", p.HeldCommitSHA)
	}
	entries := e.amendParkEntries(t, CategoryStageAmendmentParked)
	if len(entries) != 1 {
		t.Fatalf("stage_amendment_parked entries = %d, want 1", len(entries))
	}
	var payload map[string]any
	_ = json.Unmarshal(entries[0].Payload, &payload)
	if payload["reason"] != amendmentParkReason || payload["resume"] != amendmentParkResume {
		t.Errorf("payload reason/resume = %v / %v", payload["reason"], payload["resume"])
	}
	if *e.advances != 0 {
		t.Errorf("Advance calls = %d, want 0 while parked", *e.advances)
	}
}

// TestPullRequest_AmendmentPark_NotPending409 (7): a decided row is not parked
// on. Counterfactual: drop the pending filter; the stage parks.
func TestPullRequest_AmendmentPark_NotPending409(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	if _, err := e.amendRepo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body.String())
	}
	if code, _ := amendParkErrorCode(t, w.Body.Bytes()); code != errCodeAmendmentParkNotPending {
		t.Errorf("code = %q, want %s", code, errCodeAmendmentParkNotPending)
	}
	if st := e.amendParkStage(t); st.State != run.StageStateRunning {
		t.Errorf("stage = %q, want running", st.State)
	}
}

// TestPullRequest_AmendmentPark_Ineligible_DecompositionChild (8).
func TestPullRequest_AmendmentPark_Ineligible_DecompositionChild(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{child: true})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body.String())
	}
	code, details := amendParkErrorCode(t, w.Body.Bytes())
	if code != errCodeAmendmentParkIneligible || details["reason"] != "decomposition_child" {
		t.Errorf("refusal = %s %v, want amendment_park_ineligible decomposition_child", code, details)
	}
	if st := e.amendParkStage(t); st.State != run.StageStateRunning {
		t.Errorf("stage = %q, want running", st.State)
	}
}

// TestPullRequest_AmendmentPark_Ineligible_FixupPass (9).
func TestPullRequest_AmendmentPark_Ineligible_FixupPass(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	stageID := e.stageID
	kind := audit.ActorKind("system")
	if _, err := e.auditRepo.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: e.runID, StageID: &stageID, Category: CategoryStageFixupTriggered, ActorKind: &kind,
		Payload: json.RawMessage(`{"concerns":[{"severity":"high","body":"fix it"}],"concern_ids":["c1"]}`),
	}); err != nil {
		t.Fatalf("seed fix-up trigger: %v", err)
	}
	w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body.String())
	}
	code, details := amendParkErrorCode(t, w.Body.Bytes())
	if code != errCodeAmendmentParkIneligible || details["reason"] != "fixup_pass" {
		t.Errorf("refusal = %s %v, want amendment_park_ineligible fixup_pass", code, details)
	}
	if st := e.amendParkStage(t); st.State != run.StageStateRunning {
		t.Errorf("stage = %q, want running", st.State)
	}
}

// amendParkParker wraps the real repository's park capability.
type amendParkParker struct {
	run.Repository
	park func(ctx context.Context, stageID uuid.UUID, park run.ScopeCompletenessPark, p audit.ChainAppendParams) (*run.Stage, bool, error)
}

func (p *amendParkParker) ParkScopeCompletenessAndAppend(ctx context.Context, stageID uuid.UUID, park run.ScopeCompletenessPark, ap audit.ChainAppendParams) (*run.Stage, bool, error) {
	return p.park(ctx, stageID, park, ap)
}

// TestPullRequest_AmendmentPark_TxError_Non2xx (10): a park transaction error
// answers 500, never 200, and the stage is still running.
func TestPullRequest_AmendmentPark_TxError_Non2xx(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{wrapRun: func(r run.Repository) run.Repository {
		return &amendParkParker{Repository: r, park: func(context.Context, uuid.UUID, run.ScopeCompletenessPark, audit.ChainAppendParams) (*run.Stage, bool, error) {
			return nil, false, errors.New("tx aborted")
		}}
	}})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
	}
	if st := e.amendParkStage(t); st.State != run.StageStateRunning {
		t.Errorf("stage = %q, want running", st.State)
	}
}

// TestPullRequest_AmendmentPark_LostCAS_Non2xx (11): the stage left running
// (failed) before the CAS; the real CAS loses and the report answers 409
// amendment_park_lost naming the state.
func TestPullRequest_AmendmentPark_LostCAS_Non2xx(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{wrapRun: func(r run.Repository) run.Repository {
		real := r.(scopeCompletenessParker)
		return &amendParkParker{Repository: r, park: func(ctx context.Context, id uuid.UUID, park run.ScopeCompletenessPark, p audit.ChainAppendParams) (*run.Stage, bool, error) {
			if _, err := run.FailStage(ctx, r, id, run.FailureC, "raced"); err != nil {
				return nil, false, err
			}
			return real.ParkScopeCompletenessAndAppend(ctx, id, park, p)
		}}
	}})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body.String())
	}
	code, details := amendParkErrorCode(t, w.Body.Bytes())
	if code != errCodeAmendmentParkLost || details["stage_state"] != "failed" {
		t.Errorf("refusal = %s %v, want amendment_park_lost stage_state failed", code, details)
	}
	if got := e.amendParkEntries(t, CategoryStageAmendmentParked); len(got) != 0 {
		t.Errorf("stage_amendment_parked entries = %d, want 0", len(got))
	}
}

// TestPullRequest_AmendmentPark_DuplicateDelivery_Idempotent200 (12) and
// approval condition 2: redelivery after the park, after a partial decision and
// after the resume answers 200 and changes nothing. Counterfactual: remove the
// existing-entry check; the post-resume redelivery draws 409 not_pending.
func TestPullRequest_AmendmentPark_DuplicateDelivery_Idempotent200(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	b := e.amendParkSeedPending(t, "docs/extra.md")
	body := e.amendParkFixture(t, a.ID)
	e.amendParkParked(t, a.ID)

	redeliver := func(stage string, want run.StageState) {
		t.Helper()
		w := e.amendParkPost(t, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: redelivery status = %d, want 200: %s", stage, w.Code, w.Body.String())
		}
		if st := e.amendParkStage(t); st.State != want {
			t.Fatalf("%s: stage = %q after redelivery, want %q", stage, st.State, want)
		}
		if got := e.amendParkEntries(t, CategoryStageAmendmentParked); len(got) != 1 {
			t.Fatalf("%s: stage_amendment_parked entries = %d, want 1", stage, len(got))
		}
	}
	redeliver("parked", run.StageStateAwaitingScopeDecision)

	if w := e.amendParkDecide(t, a.ID, "approve"); w.Code != http.StatusOK {
		t.Fatalf("decide a: %d %s", w.Code, w.Body.String())
	}
	redeliver("partially decided", run.StageStateAwaitingScopeDecision)

	if w := e.amendParkDecide(t, b.ID, "deny"); w.Code != http.StatusOK {
		t.Fatalf("decide b: %d %s", w.Code, w.Body.String())
	}
	if st := e.amendParkStage(t); st.State != run.StageStatePending {
		t.Fatalf("stage = %q after deciding all, want pending", st.State)
	}
	redeliver("resumed", run.StageStatePending)
	if got := e.amendParkEntries(t, CategoryStageAmendmentParkResumed); len(got) != 1 {
		t.Errorf("stage_amendment_park_resumed entries = %d, want 1", len(got))
	}
}

// TestPullRequest_AmendmentPark_RedeliveryAfterRedispatch (approval condition 2
// across a REAL re-dispatch): the resume's Advance moves the stage to
// dispatched, and the migration 0072 trigger re-stamps dispatched_at, so the
// parked attempt's token no longer matches. The original report redelivered
// then still answers 200 duplicate and changes nothing, its category-C
// fallback is refused 409 amendment_parked, and once the new attempt reaches
// running a redelivered report is still a 200 duplicate (it names an amendment
// the resume settled). Counterfactuals: drop arm (b) of amendmentParkEpisode
// (resumed + pre-running); the fallback fails the dispatched stage. Drop arm
// (c) (reported ids a resume settled); the running-stage redelivery draws 409
// amendment_park_not_pending.
func TestPullRequest_AmendmentPark_RedeliveryAfterRedispatch(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	body := e.amendParkFixture(t, a.ID)
	e.amendParkParked(t, a.ID)
	parkedAttempt := run.StageAttemptToken(e.amendParkStage(t).DispatchedAt)

	// The GitHub Actions Advance path: pending -> dispatched, re-stamping
	// dispatched_at through the real trigger.
	advances := 0
	amendParkAdvance = func(ctx context.Context, _ *Server, _ uuid.UUID) error {
		advances++
		_, err := e.runRepo.TransitionStage(ctx, e.stageID, run.StageStateDispatched, nil)
		return err
	}
	if w := e.amendParkDecide(t, a.ID, "approve"); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	st := e.amendParkStage(t)
	if advances != 1 || st.State != run.StageStateDispatched {
		t.Fatalf("after the resume: Advance calls %d, stage %q; want 1 and dispatched", advances, st.State)
	}
	if got := run.StageAttemptToken(st.DispatchedAt); got == parkedAttempt || got == "" {
		t.Fatalf("dispatched_at token %q after the re-dispatch, want a new attempt (parked attempt %q)", got, parkedAttempt)
	}

	redeliver := func(when string, want run.StageState) {
		t.Helper()
		w := e.amendParkPost(t, body)
		var resp pullRequestAmendmentParkResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if w.Code != http.StatusOK || !resp.Duplicate || !resp.Resumed {
			t.Fatalf("%s: redelivery = %d %+v, want 200 duplicate resumed: %s", when, w.Code, resp, w.Body.String())
		}
		if got := e.amendParkStage(t).State; got != want {
			t.Fatalf("%s: stage = %q after the redelivery, want %q", when, got, want)
		}
		if got := e.amendParkEntries(t, CategoryStageAmendmentParked); len(got) != 1 {
			t.Fatalf("%s: stage_amendment_parked entries = %d, want 1", when, len(got))
		}
	}
	redeliver("re-dispatched", run.StageStateDispatched)

	failed := []byte(`{"outcome":"failed","category":"C","reason":"park report failed"}`)
	w := e.amendParkPost(t, failed)
	if code, _ := amendParkErrorCode(t, w.Body.Bytes()); w.Code != http.StatusConflict || code != errCodeAmendmentParked {
		t.Fatalf("fallback on the re-dispatched stage = %d %q, want 409 %s", w.Code, code, errCodeAmendmentParked)
	}
	if got := e.amendParkStage(t).State; got != run.StageStateDispatched {
		t.Fatalf("stage = %q after the refused fallback, want dispatched", got)
	}

	// The new attempt's prompt fetch flips it to running.
	if _, err := e.runRepo.TransitionStage(context.Background(), e.stageID, run.StageStateRunning, nil); err != nil {
		t.Fatalf("new attempt to running: %v", err)
	}
	redeliver("new attempt running", run.StageStateRunning)
	if got := e.amendParkEntries(t, CategoryStageAmendmentParkResumed); len(got) != 1 {
		t.Errorf("stage_amendment_park_resumed entries = %d, want 1", len(got))
	}
}

// TestPullRequest_AmendmentPark_CheckpointValidation (approval condition 6).
// Each malformed pair is refused 400 with the stage still running.
// Counterfactual: make validateAmendmentParkCheckpoint return nil.
func TestPullRequest_AmendmentPark_CheckpointValidation(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	good := "refs/fishhawk/checkpoints/" + e.runID.String() + "/" + e.stageID.String() + "-amendment-park-1"
	other := uuid.New().String()
	cases := map[string][2]string{
		"short sha":         {good, "4444"},
		"uppercase sha":     {good, strings.ToUpper(amendParkFixtureSHA[:39]) + "A"},
		"sha without ref":   {"", amendParkFixtureSHA},
		"ref without sha":   {good, ""},
		"other run":         {"refs/fishhawk/checkpoints/" + other + "/" + e.stageID.String() + "-amendment-park-1", amendParkFixtureSHA},
		"other stage":       {"refs/fishhawk/checkpoints/" + e.runID.String() + "/" + other + "-amendment-park-1", amendParkFixtureSHA},
		"killed kind":       {"refs/fishhawk/checkpoints/" + e.runID.String() + "/" + e.stageID.String() + "-killed-1", amendParkFixtureSHA},
		"no counter":        {strings.TrimSuffix(good, "1"), amendParkFixtureSHA},
		"non-digit counter": {strings.TrimSuffix(good, "1") + "x", amendParkFixtureSHA},
		"trailing path":     {good + "/x", amendParkFixtureSHA},
	}
	for name, c := range cases {
		body, _ := json.Marshal(map[string]any{
			"outcome": "amendment_park", "pending_amendment_ids": []string{a.ID.String()},
			"checkpoint_ref": c[0], "checkpoint_sha": c[1],
		})
		w := e.amendParkPost(t, body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, w.Code, w.Body.String())
		}
	}
	if st := e.amendParkStage(t); st.State != run.StageStateRunning {
		t.Errorf("stage = %q, want running", st.State)
	}
	// No checkpoint at all is the fail-open pin: admitted.
	body, _ := json.Marshal(map[string]any{"outcome": "amendment_park", "pending_amendment_ids": []string{a.ID.String()}})
	if w := e.amendParkPost(t, body); w.Code != http.StatusOK {
		t.Errorf("no checkpoint: status = %d, want 200: %s", w.Code, w.Body.String())
	}
}

// amendParkDecideOnFirstList decides the stage's pending row through the real
// repository (plus the decided audit) inside the handler's FIRST ListByRun,
// after reading it: the decision commits between the pre-CAS read and the CAS.
type amendParkDecideOnFirstList struct {
	scopeamendment.Repository
	once   sync.Once
	decide func()
}

func (r *amendParkDecideOnFirstList) ListByRun(ctx context.Context, runID uuid.UUID) ([]*scopeamendment.Amendment, error) {
	out, err := r.Repository.ListByRun(ctx, runID)
	r.once.Do(r.decide)
	return out, err
}

// TestAmendmentPark_DecisionBetweenReadAndCAS_Resumes (13). Counterfactual:
// delete the post-CAS re-check; the stage reads awaiting_scope_decision.
func TestAmendmentPark_DecisionBetweenReadAndCAS_Resumes(t *testing.T) {
	var wrapped *amendParkDecideOnFirstList
	e := amendParkE2ENew(t, amendParkE2EOpts{wrapAmend: func(r scopeamendment.Repository) scopeamendment.Repository {
		wrapped = &amendParkDecideOnFirstList{Repository: r}
		return wrapped
	}})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	wrapped.decide = func() {
		decided, err := e.amendRepo.Decide(context.Background(), scopeamendment.DecideParams{
			ID: a.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
		})
		if err != nil {
			t.Errorf("decide in the race window: %v", err)
			return
		}
		stageID := decided.StageID
		kind := audit.ActorUser
		if _, err := e.auditRepo.AppendChained(context.Background(), audit.ChainAppendParams{
			RunID: e.runID, StageID: &stageID, Category: "scope_amendment_decided", ActorKind: &kind,
			Payload: json.RawMessage(`{"decision":"approve"}`),
		}); err != nil {
			t.Errorf("decided audit: %v", err)
		}
	}
	w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp pullRequestAmendmentParkResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.Resumed {
		t.Errorf("response resumed = false, want true")
	}
	if st := e.amendParkStage(t); st.State != run.StageStatePending {
		t.Fatalf("stage = %q, want pending (resumed by the post-park re-check)", st.State)
	}
	if got := e.amendParkEntries(t, CategoryStageAmendmentParkResumed); len(got) != 1 {
		t.Errorf("stage_amendment_park_resumed entries = %d, want 1", len(got))
	}
	if *e.advances != 1 {
		t.Errorf("Advance calls = %d, want 1", *e.advances)
	}
}

// TestDecideScopeAmendment_ResumesAmendmentPark (14, 15): approve and deny both
// resume the stage in place. Counterfactual: delete the resume call in
// handleDecideScopeAmendment; the stage stays parked.
func TestDecideScopeAmendment_ResumesAmendmentPark(t *testing.T) {
	for _, decision := range []string{"approve", "deny"} {
		t.Run(decision, func(t *testing.T) {
			e := amendParkE2ENew(t, amendParkE2EOpts{})
			a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
			e.amendParkParked(t, a.ID)
			if w := e.amendParkDecide(t, a.ID, decision); w.Code != http.StatusOK {
				t.Fatalf("decide: %d %s", w.Code, w.Body.String())
			}
			if st := e.amendParkStage(t); st.State != run.StageStatePending {
				t.Fatalf("stage = %q, want pending", st.State)
			}
			entries := e.amendParkEntries(t, CategoryStageAmendmentParkResumed)
			if len(entries) != 1 {
				t.Fatalf("stage_amendment_park_resumed entries = %d, want 1", len(entries))
			}
			var p struct {
				Decisions []struct{ ID, Status string } `json:"decisions"`
			}
			_ = json.Unmarshal(entries[0].Payload, &p)
			want := map[string]string{"approve": "approved", "deny": "denied"}[decision]
			if len(p.Decisions) != 1 || p.Decisions[0].ID != a.ID.String() || p.Decisions[0].Status != want {
				t.Errorf("decisions = %+v, want [{%s %s}]", p.Decisions, a.ID, want)
			}
			if *e.advances != 1 {
				t.Errorf("Advance calls = %d, want 1", *e.advances)
			}
			if got := e.amendParkEntries(t, CategoryScopeCompletenessExempted); len(got) != 0 {
				t.Errorf("scope_completeness_exempted entries = %d, want 0 (no held-commit authorization)", len(got))
			}
		})
	}
}

// TestDecideScopeAmendment_AmendmentPark_PartialDecision_StaysParked (16).
// Counterfactual: drop the any-still-pending check; the first decision resumes.
func TestDecideScopeAmendment_AmendmentPark_PartialDecision_StaysParked(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	e.amendParkSeedPending(t, "docs/extra.md")
	e.amendParkParked(t, a.ID)
	if w := e.amendParkDecide(t, a.ID, "approve"); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	if st := e.amendParkStage(t); st.State != run.StageStateAwaitingScopeDecision {
		t.Fatalf("stage = %q, want awaiting_scope_decision", st.State)
	}
	if *e.advances != 0 {
		t.Errorf("Advance calls = %d, want 0", *e.advances)
	}
}

// TestDecideScopeAmendment_AmendmentPark_AlreadyDecided_RetriesResume (17): a
// decided row and a still-parked stage, by construction (the row is decided
// through the repository, never the handler). The re-POST draws 409
// amendment_already_decided AND resumes. Counterfactual: drop the hook on the
// already-decided branch; the stage stays parked.
func TestDecideScopeAmendment_AmendmentPark_AlreadyDecided_RetriesResume(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	e.amendParkParked(t, a.ID)
	if _, err := e.amendRepo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if st := e.amendParkStage(t); st.State != run.StageStateAwaitingScopeDecision {
		t.Fatalf("precondition: stage = %q, want awaiting_scope_decision", st.State)
	}
	w := e.amendParkDecide(t, a.ID, "approve")
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body.String())
	}
	if code, _ := amendParkErrorCode(t, w.Body.Bytes()); code != "amendment_already_decided" {
		t.Errorf("code = %q, want amendment_already_decided", code)
	}
	if st := e.amendParkStage(t); st.State != run.StageStatePending {
		t.Fatalf("stage = %q, want pending", st.State)
	}
}

// TestDecideScopeAmendment_ScopeCompletenessParkUntouched (18): deciding an
// amendment never resumes a classic held-commit park. Counterfactual: drop the
// IsAmendmentPark check in resumeAmendmentParkIfSettled; the stage resumes.
func TestDecideScopeAmendment_ScopeCompletenessParkUntouched(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	if w := e.amendParkPost(t, scopeParkReport("1111111111111111111111111111111111111111")); w.Code != http.StatusOK {
		t.Fatalf("scope_park: %d %s", w.Code, w.Body.String())
	}
	if w := e.amendParkDecide(t, a.ID, "approve"); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	st := e.amendParkStage(t)
	if st.State != run.StageStateAwaitingScopeDecision || st.ScopeCompletenessPark.IsAmendmentPark() {
		t.Fatalf("stage = %q park=%+v, want a classic park left in awaiting_scope_decision", st.State, st.ScopeCompletenessPark)
	}
	if got := e.amendParkEntries(t, CategoryStageAmendmentParkResumed); len(got) != 0 {
		t.Errorf("stage_amendment_park_resumed entries = %d, want 0", len(got))
	}
}

// TestPullRequest_FailedReport_RefusedOnAmendmentPark (approval condition 2):
// a failed report never fails a stage the park moved out of running, parked or
// resumed. Counterfactual: make refuseFailedReportOnAmendmentPark return false;
// the parked stage reads failed.
func TestPullRequest_FailedReport_RefusedOnAmendmentPark(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	e.amendParkParked(t, a.ID)
	failed := []byte(`{"outcome":"failed","category":"C","reason":"park report failed"}`)
	w := e.amendParkPost(t, failed)
	if w.Code != http.StatusConflict {
		t.Fatalf("parked: status = %d, want 409: %s", w.Code, w.Body.String())
	}
	if code, _ := amendParkErrorCode(t, w.Body.Bytes()); code != errCodeAmendmentParked {
		t.Errorf("code = %q, want %s", code, errCodeAmendmentParked)
	}
	if st := e.amendParkStage(t); st.State != run.StageStateAwaitingScopeDecision {
		t.Fatalf("stage = %q, want awaiting_scope_decision", st.State)
	}
	if w := e.amendParkDecide(t, a.ID, "approve"); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	if w := e.amendParkPost(t, failed); w.Code != http.StatusConflict {
		t.Fatalf("resumed: status = %d, want 409: %s", w.Code, w.Body.String())
	}
	if st := e.amendParkStage(t); st.State != run.StageStatePending {
		t.Fatalf("stage = %q, want pending", st.State)
	}
}

// TestPullRequest_FailedReport_RunningStageUnaffected: the guard never fires on
// a running stage, so the runner's category-C fallback after a refused park
// still fails it.
func TestPullRequest_FailedReport_RunningStageUnaffected(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	w := e.amendParkPost(t, []byte(`{"outcome":"failed","category":"C","reason":"park refused"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	st := e.amendParkStage(t)
	if st.State != run.StageStateFailed || st.FailureCategory == nil || *st.FailureCategory != run.FailureC {
		t.Fatalf("stage = %q / %v, want failed C", st.State, st.FailureCategory)
	}
}

// amendParkCall invokes the park handler directly on s with the harness run,
// bypassing the /pull-request envelope so a wrapped repository's call counts
// start at the park itself.
func (e *amendParkE2E) amendParkCall(t *testing.T, s *Server, stage *run.Stage) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v0/runs/"+e.runID.String()+"/pull-request", nil)
	s.parkAmendmentPendingStage(w, r, e.runID, stage, &pullRequestBody{Outcome: outcomeAmendmentPark},
		"test", audit.ActorKind("system"), nil)
	return w
}

// amendParkServer builds a server over the harness database with the given
// repositories (a nil scope-amendment repository stays an untyped nil).
func amendParkServer(rr run.Repository, au audit.Repository, ar scopeamendment.Repository) *Server {
	return New(Config{
		Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: au, ArtifactRepo: newFakeArtifactRepo(), ScopeAmendmentRepo: ar,
	})
}

// amendParkNoParker hides every optional capability of the run repository,
// including the park CAS and the ScopeParkDecider verbs.
type amendParkNoParker struct{ run.Repository }

// amendParkRunRepo injects GetRun / GetStage errors and, with parkLost, lands
// the real park but reports a lost CAS. It hides the ScopeParkDecider verbs.
type amendParkRunRepo struct {
	run.Repository
	getRunErr   error
	getStageErr error
	parkLost    bool
}

func (r *amendParkRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if r.getRunErr != nil {
		return nil, r.getRunErr
	}
	return r.Repository.GetRun(ctx, id)
}

func (r *amendParkRunRepo) GetStage(ctx context.Context, id uuid.UUID) (*run.Stage, error) {
	if r.getStageErr != nil {
		return nil, r.getStageErr
	}
	return r.Repository.GetStage(ctx, id)
}

func (r *amendParkRunRepo) ParkScopeCompletenessAndAppend(ctx context.Context, stageID uuid.UUID, park run.ScopeCompletenessPark, ap audit.ChainAppendParams) (*run.Stage, bool, error) {
	st, won, err := r.Repository.(scopeCompletenessParker).ParkScopeCompletenessAndAppend(ctx, stageID, park, ap)
	if r.parkLost {
		won = false
	}
	return st, won, err
}

// amendParkListFail fails ListByRun on the calls failOn selects (1-based).
type amendParkListFail struct {
	scopeamendment.Repository
	calls  int
	failOn func(call int) bool
}

func (r *amendParkListFail) ListByRun(ctx context.Context, runID uuid.UUID) ([]*scopeamendment.Amendment, error) {
	r.calls++
	if r.failOn != nil && r.failOn(r.calls) {
		return nil, errors.New("list scope amendments: connection reset")
	}
	return r.Repository.ListByRun(ctx, runID)
}

// amendParkAuditFail fails every read of one category (stage_amendment_parked
// when category is empty).
type amendParkAuditFail struct {
	audit.Repository
	category string
}

func (a *amendParkAuditFail) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	want := a.category
	if want == "" {
		want = CategoryStageAmendmentParked
	}
	if category == want {
		return nil, errors.New("audit read: connection reset")
	}
	return a.Repository.ListForRunByCategory(ctx, runID, category)
}

// amendParkDecideRow decides an amendment through the repository only.
func (e *amendParkE2E) amendParkDecideRow(t *testing.T, id uuid.UUID) {
	t.Helper()
	if _, err := e.amendRepo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: id, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	}); err != nil {
		t.Errorf("decide: %v", err)
	}
}

// TestAmendParkAdvance_NilOrchestrator: the real Advance seam is a no-op when
// no orchestrator is wired.
func TestAmendParkAdvance_NilOrchestrator(t *testing.T) {
	if err := amendParkAdvance(context.Background(), &Server{}, uuid.New()); err != nil {
		t.Fatalf("amendParkAdvance with no orchestrator = %v, want nil", err)
	}
}

// TestSameIDSet pins the order-insensitive comparison the lost-CAS duplicate
// check uses.
func TestSameIDSet(t *testing.T) {
	cases := []struct {
		a, b []string
		want bool
	}{
		{[]string{"x", "y"}, []string{"y", "x"}, true},
		{[]string{"x"}, []string{"x", "y"}, false},
		{[]string{"x", "y"}, []string{"x", "z"}, false},
		{nil, nil, true},
	}
	for _, c := range cases {
		if got := sameIDSet(c.a, c.b); got != c.want {
			t.Errorf("sameIDSet(%v, %v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// TestParkAmendmentPendingStage_EarlyRefusals: a non-implement stage, a server
// without a scope-amendment repository, a run repository without the park CAS
// and a failed run read each refuse with the stage still running and no park
// entry. Counterfactual: drop any guard; that case parks or panics.
func TestParkAmendmentPendingStage_EarlyRefusals(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	stage := e.amendParkStage(t)

	plan := *stage
	plan.Type = run.StageTypePlan
	w := e.amendParkCall(t, e.s, &plan)
	code, details := amendParkErrorCode(t, w.Body.Bytes())
	if w.Code != http.StatusConflict || code != errCodeAmendmentParkIneligible || details["reason"] != "not_implement_stage" {
		t.Errorf("non-implement: %d %s %v, want 409 amendment_park_ineligible not_implement_stage", w.Code, code, details)
	}

	noAmend := amendParkServer(e.runRepo, e.auditRepo, nil)
	w = e.amendParkCall(t, noAmend, stage)
	if code, _ := amendParkErrorCode(t, w.Body.Bytes()); w.Code != http.StatusServiceUnavailable || code != "amendment_park_unconfigured" {
		t.Errorf("no amendment repo: %d %s, want 503 amendment_park_unconfigured", w.Code, code)
	}
	// The decide hook is a no-op on such a server.
	noAmend.resumeAmendmentParkIfSettled(context.Background(), e.runID, e.stageID, "github:operator")

	w = e.amendParkCall(t, amendParkServer(amendParkNoParker{e.runRepo}, e.auditRepo, e.amendRepo), stage)
	if code, _ := amendParkErrorCode(t, w.Body.Bytes()); w.Code != http.StatusServiceUnavailable || code != "amendment_park_unconfigured" {
		t.Errorf("no park CAS: %d %s, want 503 amendment_park_unconfigured", w.Code, code)
	}

	badRun := &amendParkRunRepo{Repository: e.runRepo, getRunErr: errors.New("load run: connection reset")}
	if w = e.amendParkCall(t, amendParkServer(badRun, e.auditRepo, e.amendRepo), stage); w.Code != http.StatusInternalServerError {
		t.Errorf("run read error: status = %d, want 500: %s", w.Code, w.Body.String())
	}

	if st := e.amendParkStage(t); st.State != run.StageStateRunning {
		t.Errorf("stage = %q, want running", st.State)
	}
	if got := e.amendParkEntries(t, CategoryStageAmendmentParked); len(got) != 0 {
		t.Errorf("stage_amendment_parked entries = %d, want 0", len(got))
	}
}

// TestParkAmendmentPendingStage_ReadErrors: a failed park-entry read and a
// failed pending-set read answer 500 and never park; a failed park-entry read on
// a failed report for a stage that is not running FAILS CLOSED: 500, nothing
// failed. Counterfactual: make the guard's read-error arm return false; the
// audit sub-test's refusal assertion goes RED.
func TestParkAmendmentPendingStage_ReadErrors(t *testing.T) {
	t.Run("audit", func(t *testing.T) {
		e := amendParkE2ENew(t, amendParkE2EOpts{wrapAudit: func(a audit.Repository) audit.Repository {
			return &amendParkAuditFail{Repository: a}
		}})
		e.amendParkSeedPending(t, "backend/internal/server/extra.go")
		stage := e.amendParkStage(t)
		if w := e.amendParkCall(t, e.s, stage); w.Code != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500: %s", w.Code, w.Body.String())
		}
		if st := e.amendParkStage(t); st.State != run.StageStateRunning {
			t.Errorf("stage = %q, want running", st.State)
		}
		pending := *stage
		pending.State = run.StageStatePending
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		refused := e.s.refuseFailedReportOnAmendmentPark(w, r, e.runID, &pending)
		if !refused || w.Code != http.StatusInternalServerError {
			t.Errorf("failed report on an unreadable park ledger: refused=%v status=%d, want refused 500 (fail closed)", refused, w.Code)
		}
	})
	t.Run("failed report end to end", func(t *testing.T) {
		// A resumed (pending) stage and, from then on, an unreadable park
		// ledger: the failed report is not applied.
		e := amendParkE2ENew(t, amendParkE2EOpts{})
		a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
		e.amendParkParked(t, a.ID)
		if w := e.amendParkDecide(t, a.ID, "approve"); w.Code != http.StatusOK {
			t.Fatalf("decide: %d %s", w.Code, w.Body.String())
		}
		cfg := e.s.cfg
		cfg.AuditRepo = &amendParkAuditFail{Repository: e.auditRepo}
		failing := New(cfg)
		w := shipPRRequest(t, failing, e.runID, e.stageID, e.priv, []byte(`{"outcome":"failed","category":"C","reason":"park report failed"}`), "")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
		}
		if st := e.amendParkStage(t); st.State != run.StageStatePending {
			t.Errorf("stage = %q, want pending (a failed report on an unreadable ledger fails nothing)", st.State)
		}
	})
	t.Run("fix-up ledger", func(t *testing.T) {
		// An unreadable stage_fixup_triggered ledger answers 500 and parks
		// nothing, even though resolveFixupConcerns would read it as "no
		// fix-up". The seeded trigger makes the stage a fix-up pass, so a
		// fall-through would park a pass the design keeps on today's path.
		// Counterfactual: delete the error-returning ledger read; the report
		// parks (200) and the stage reads awaiting_scope_decision.
		e := amendParkE2ENew(t, amendParkE2EOpts{wrapAudit: func(a audit.Repository) audit.Repository {
			return &amendParkAuditFail{Repository: a, category: CategoryStageFixupTriggered}
		}})
		a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
		stageID := e.stageID
		kind := audit.ActorKind("system")
		if _, err := e.auditRepo.AppendChained(context.Background(), audit.ChainAppendParams{
			RunID: e.runID, StageID: &stageID, Category: CategoryStageFixupTriggered, ActorKind: &kind,
			Payload: json.RawMessage(`{"concerns":[{"severity":"high","body":"fix it"}],"concern_ids":["c1"]}`),
		}); err != nil {
			t.Fatalf("seed fix-up trigger: %v", err)
		}
		w := e.amendParkPost(t, e.amendParkFixture(t, a.ID))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
		}
		if st := e.amendParkStage(t); st.State != run.StageStateRunning {
			t.Errorf("stage = %q, want running", st.State)
		}
		if got := e.amendParkEntries(t, CategoryStageAmendmentParked); len(got) != 0 {
			t.Errorf("stage_amendment_parked entries = %d, want 0", len(got))
		}
	})
	t.Run("pending set", func(t *testing.T) {
		e := amendParkE2ENew(t, amendParkE2EOpts{wrapAmend: func(r scopeamendment.Repository) scopeamendment.Repository {
			return &amendParkListFail{Repository: r, failOn: func(int) bool { return true }}
		}})
		e.amendParkSeedPending(t, "backend/internal/server/extra.go")
		if w := e.amendParkCall(t, e.s, e.amendParkStage(t)); w.Code != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500: %s", w.Code, w.Body.String())
		}
		if st := e.amendParkStage(t); st.State != run.StageStateRunning {
			t.Errorf("stage = %q, want running", st.State)
		}
	})
}

// TestParkAmendmentPendingStage_PostCASOutcomes: a lost CAS onto the same park
// answers a 200 duplicate; a post-park re-check whose list, reload or resume
// fails leaves the park standing and answers 200 resumed=false.
func TestParkAmendmentPendingStage_PostCASOutcomes(t *testing.T) {
	t.Run("lost CAS same park", func(t *testing.T) {
		e := amendParkE2ENew(t, amendParkE2EOpts{wrapRun: func(r run.Repository) run.Repository {
			return &amendParkRunRepo{Repository: r, parkLost: true}
		}})
		e.amendParkSeedPending(t, "backend/internal/server/extra.go")
		w := e.amendParkCall(t, e.s, e.amendParkStage(t))
		var resp pullRequestAmendmentParkResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if w.Code != http.StatusOK || !resp.Duplicate || resp.Resumed {
			t.Errorf("status = %d resp = %+v, want 200 duplicate, not resumed", w.Code, resp)
		}
	})

	cases := map[string]amendParkE2EOpts{
		"re-check list fails": {wrapAmend: func(r scopeamendment.Repository) scopeamendment.Repository {
			return &amendParkListFail{Repository: r, failOn: func(call int) bool { return call >= 2 }}
		}},
		"re-check reload fails": {wrapRun: func(r run.Repository) run.Repository {
			return &amendParkRunRepo{Repository: r, getStageErr: errors.New("reload: connection reset")}
		}},
		"re-check resume fails": {wrapRun: func(r run.Repository) run.Repository {
			return &amendParkRunRepo{Repository: r}
		}},
	}
	for name, o := range cases {
		t.Run(name, func(t *testing.T) {
			var decideOnList *amendParkDecideOnFirstList
			if o.wrapAmend == nil {
				o.wrapAmend = func(r scopeamendment.Repository) scopeamendment.Repository {
					decideOnList = &amendParkDecideOnFirstList{Repository: r, decide: func() {}}
					return decideOnList
				}
			}
			e := amendParkE2ENew(t, o)
			a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
			if decideOnList != nil {
				decideOnList.decide = func() { e.amendParkDecideRow(t, a.ID) }
			}
			w := e.amendParkCall(t, e.s, e.amendParkStage(t))
			var resp pullRequestAmendmentParkResponse
			_ = json.Unmarshal(w.Body.Bytes(), &resp)
			if w.Code != http.StatusOK || resp.Resumed || resp.Duplicate {
				t.Errorf("status = %d resp = %+v, want 200 not resumed", w.Code, resp)
			}
			if st := e.amendParkStage(t); st.State != run.StageStateAwaitingScopeDecision {
				t.Errorf("stage = %q, want awaiting_scope_decision (the park stands)", st.State)
			}
			if *e.advances != 0 {
				t.Errorf("Advance calls = %d, want 0", *e.advances)
			}
		})
	}
}

// TestAmendmentPark_OtherStageEntryIsNotADuplicate: a stage_amendment_parked
// entry bound to no stage, carrying this stage's attempt, never reads as this
// stage's park. Counterfactual: drop the stage filter; the report answers a
// duplicate and the stage stays running.
func TestAmendmentPark_OtherStageEntryIsNotADuplicate(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	kind := audit.ActorKind("system")
	payload, _ := json.Marshal(map[string]any{"attempt": run.StageAttemptToken(e.amendParkStage(t).DispatchedAt)})
	if _, err := e.auditRepo.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: e.runID, Category: CategoryStageAmendmentParked, ActorKind: &kind, Payload: payload,
	}); err != nil {
		t.Fatalf("seed run-bound entry: %v", err)
	}
	e.amendParkParked(t, a.ID)

	// A failed report on a stage that left running with no park on its attempt
	// falls through to today's path.
	failed := *e.amendParkStage(t)
	failed.State = run.StageStateFailed
	failed.ScopeCompletenessPark = nil
	failed.ID = uuid.New()
	w := httptest.NewRecorder()
	if e.s.refuseFailedReportOnAmendmentPark(w, httptest.NewRequest(http.MethodPost, "/", nil), e.runID, &failed) {
		t.Errorf("refused a failed report on an unparked stage, want fall-through")
	}
}

// TestResumeAmendmentPark_AdvanceErrorAndLostCAS: a failing Advance after a
// winning resume is logged and the stage still resumes; a second resume from the
// stale parked snapshot loses its CAS without error, entry or Advance.
func TestResumeAmendmentPark_AdvanceErrorAndLostCAS(t *testing.T) {
	e := amendParkE2ENew(t, amendParkE2EOpts{})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	e.amendParkParked(t, a.ID)
	stale := e.amendParkStage(t)

	calls := 0
	amendParkAdvance = func(context.Context, *Server, uuid.UUID) error { calls++; return errors.New("advance: boom") }
	if w := e.amendParkDecide(t, a.ID, "approve"); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	if st := e.amendParkStage(t); st.State != run.StageStatePending {
		t.Fatalf("stage = %q, want pending despite the Advance error", st.State)
	}
	if calls != 1 {
		t.Errorf("Advance calls = %d, want 1", calls)
	}

	won, err := e.s.resumeAmendmentPark(context.Background(), e.runID, stale, audit.ActorKind("system"), "github:operator")
	if won || err != nil {
		t.Fatalf("resume from a stale parked snapshot = %v / %v, want lost CAS, no error", won, err)
	}
	if calls != 1 {
		t.Errorf("Advance calls = %d after a lost resume, want 1", calls)
	}
	if got := e.amendParkEntries(t, CategoryStageAmendmentParkResumed); len(got) != 1 {
		t.Errorf("stage_amendment_park_resumed entries = %d, want 1", len(got))
	}
}

// TestResumeAmendmentParkIfSettled_ListError: a failed pending-set read in the
// decide hook leaves the park standing.
func TestResumeAmendmentParkIfSettled_ListError(t *testing.T) {
	var list *amendParkListFail
	e := amendParkE2ENew(t, amendParkE2EOpts{wrapAmend: func(r scopeamendment.Repository) scopeamendment.Repository {
		list = &amendParkListFail{Repository: r}
		return list
	}})
	a := e.amendParkSeedPending(t, "backend/internal/server/extra.go")
	e.amendParkParked(t, a.ID)
	e.amendParkDecideRow(t, a.ID)
	list.failOn = func(int) bool { return true }
	e.s.resumeAmendmentParkIfSettled(context.Background(), e.runID, e.stageID, "github:operator")
	if st := e.amendParkStage(t); st.State != run.StageStateAwaitingScopeDecision {
		t.Fatalf("stage = %q, want awaiting_scope_decision (the park stands)", st.State)
	}
	if got := e.amendParkEntries(t, CategoryStageAmendmentParkResumed); len(got) != 0 {
		t.Errorf("stage_amendment_park_resumed entries = %d, want 0", len(got))
	}
}
