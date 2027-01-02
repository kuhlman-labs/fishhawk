package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
)

// recordingOrchestratorRepo wraps orchestratorRepo to record every
// successful TransitionStage and TransitionStageFrom target, so a sequence test can assert that a
// plan stage never passed through awaiting_approval. The embedded repo
// validates the stage/run transition tables and mutates state, and a real
// orchestrator.Orchestrator can drive it, so the run advances exactly as
// in production. (#603)
type recordingOrchestratorRepo struct {
	*orchestratorRepo
	stageTransitions []run.StageState
}

func (r *recordingOrchestratorRepo) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	st, err := r.orchestratorRepo.TransitionStage(ctx, id, to, c)
	if err == nil {
		r.stageTransitions = append(r.stageTransitions, to)
	}
	return st, err
}

func (r *recordingOrchestratorRepo) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	st, err := r.orchestratorRepo.TransitionStageFrom(ctx, id, from, to, c)
	if err == nil {
		r.stageTransitions = append(r.stageTransitions, to)
	}
	return st, err
}

func (r *recordingOrchestratorRepo) sawTransitionTo(to run.StageState) bool {
	for _, s := range r.stageTransitions {
		if s == to {
			return true
		}
	}
	return false
}

// storingAuditFake extends auditFake so ListForRunByCategory reads back
// the entries AppendChained stored. The plain auditFake errors on
// ListForRunByCategory; the #646 schema-retry budget counter
// (countSchemaRetries) and the cross-boundary seam test
// (writer→audit→reader→render) both need a fake that actually persists
// and returns entries by category.
type storingAuditFake struct {
	*auditFake
	// budgetMu serializes the whole check-and-consume in AppendChainedUnderBudget
	// so concurrent callers cannot both pass the count — the in-memory analogue
	// of the production row lock + post-lock count. It is a DIFFERENT mutex from
	// auditFake.mu (which guards the slice), so the check-and-consume can call
	// ListForRunByCategory / AppendChained without self-deadlocking.
	budgetMu sync.Mutex
}

func newStoringAuditFake() *storingAuditFake {
	return &storingAuditFake{auditFake: newAuditFake()}
}

// AppendChainedUnderBudget gives storingAuditFake the audit.RetryBudgetAppender
// capability so the handler-level tests exercise consumeRetryBudget's ATOMIC
// path rather than its non-atomic fallback (#2518). The check-and-consume is
// serialized by budgetMu and counts via the fake's own ListForRunByCategory —
// so a fake that faults that read (e.g. via a category-scoped list error)
// surfaces the fault through the primitive, exactly as the real repo would.
func (a *storingAuditFake) AppendChainedUnderBudget(ctx context.Context, p audit.ChainAppendParams, maxEntries int, stamp func(attempt int) (json.RawMessage, error)) (*audit.Entry, error) {
	a.budgetMu.Lock()
	defer a.budgetMu.Unlock()
	existing, err := a.ListForRunByCategory(ctx, p.RunID, p.Category)
	if err != nil {
		return nil, err
	}
	count := len(existing)
	if count >= maxEntries {
		return nil, audit.ErrRetryBudgetExhausted
	}
	payload, err := stamp(count + 1)
	if err != nil {
		return nil, err
	}
	p.Payload = payload
	return a.AppendChained(ctx, p)
}

// ListForRunByCategory returns the stored AppendChained entries for the
// run+category in insertion order (≈ ts ASC), matching the production
// ordering loadPriorSchemaValidationError's newest-first scan assumes.
func (a *storingAuditFake) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*audit.Entry
	for i, p := range a.appended {
		if p.RunID == runID && p.Category == category {
			rid := p.RunID
			out = append(out, &audit.Entry{
				Sequence: int64(i + 1),
				RunID:    &rid,
				StageID:  p.StageID,
				Category: p.Category,
				Payload:  p.Payload,
			})
		}
	}
	return out, nil
}

// newPlanSequenceServer wires the full plan-stage path — signing, trace
// store, audit, artifacts, a transition-recording run repo, and a real
// orchestrator — so a test can drive the runner's true trace-then-plan
// upload order and observe the resulting stage + run states. (#603)
//
// The audit fake is the storing variant so the #646 schema-retry budget
// counter (which reads plan_schema_retry entries back) behaves as in
// production rather than always seeing a zero count.
func newPlanSequenceServer(t *testing.T) (*Server, *recordingOrchestratorRepo, *fakeArtifactRepo, *signingFake, *storingAuditFake) {
	t.Helper()
	rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
	art := newFakeArtifactRepo()
	sf := newSigningFake()
	au := newStoringAuditFake()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  sf,
		TraceStore:   newTraceStoreFake(),
		AuditRepo:    au,
		RunRepo:      rr,
		ArtifactRepo: art,
		Orchestrator: &orchestrator.Orchestrator{Runs: rr},
	})
	return s, rr, art, sf, au
}

// seedSchemaRetryEntry appends a plan_schema_retry audit entry directly,
// pre-loading the #646 budget so a test can exercise the
// budget-exhausted (fail-B) branch deterministically.
func seedSchemaRetryEntry(t *testing.T, au *storingAuditFake, runID, stageID uuid.UUID, validationErr string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"run_id":           runID.String(),
		"stage_id":         stageID.String(),
		"attempt":          1,
		"validation_error": validationErr,
	})
	kind := audit.ActorKind("system")
	if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Category:  "plan_schema_retry",
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("seed plan_schema_retry: %v", err)
	}
}

// TestPlanStage_TraceThenInvalidPlan_EndsFailed reproduces the #603
// sequence: the runner ships the trace (which no longer advances a plan
// stage past running) and then an invalid plan. The stage must end in
// failed — never awaiting_approval — and the run must be advanced to
// terminal failed rather than stranded.
func TestPlanStage_TraceThenInvalidPlan_EndsFailed(t *testing.T) {
	s, rr, _, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateDispatched)
	planStage.RequiresApproval = true // gated plan stage — the #603 shape
	priv, _ := sf.issue(t, runRow.ID)

	// Exhaust the #646 in-run schema-retry budget up front so this upload
	// takes the terminal fail-B path the #603 invariant guards (an invalid
	// plan never reaches the gate and never strands the run). The
	// first-failure re-dispatch behavior is covered by
	// TestShipPlan_SchemaRetry_FirstFailure_ReopensStage.
	seedSchemaRetryEntry(t, au, runRow.ID, planStage.ID, "prior validation error")

	// 1. Trace upload (raw). With no plan artifact yet, the trace handler
	//    must leave the plan stage in running.
	wt := shipRequest(t, s, runRow.ID, planStage.ID, "raw", priv, []byte("b"), "")
	if wt.Code != http.StatusAccepted {
		t.Fatalf("trace status = %d, want 202:\n%s", wt.Code, wt.Body.String())
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateRunning {
		t.Fatalf("after trace: stage state = %q, want running (plan stage must not advance without a plan artifact)", got)
	}

	// 2. Plan upload with an invalid body.
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv,
		[]byte(`{"plan_version":"standard_v1"}`), "")
	if wp.Code != http.StatusBadRequest {
		t.Fatalf("plan status = %d, want 400:\n%s", wp.Code, wp.Body.String())
	}

	// The plan stage never reached a human gate with no plan to review.
	if rr.sawTransitionTo(run.StageStateAwaitingApproval) {
		t.Errorf("stage transitioned to awaiting_approval; #603 requires it stay out of the gate with no valid plan\ntransitions: %+v", rr.stageTransitions)
	}
	// The stage ends failed.
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateFailed {
		t.Errorf("final stage state = %q, want failed", got)
	}
	// The run is advanced to terminal failed (the stranded-run half).
	if got := rr.runs[runRow.ID].State; got != run.StateFailed {
		t.Errorf("final run state = %q, want failed (run must not strand once the stage fails)", got)
	}
}

// TestPlanStage_TraceThenValidPlan_AdvancesToAwaitingApproval is the happy
// path of the #603 reordering: the trace leaves the gated plan stage in
// running, and the plan-upload handler drives it to awaiting_approval once
// the valid plan lands.
func TestPlanStage_TraceThenValidPlan_AdvancesToAwaitingApproval(t *testing.T) {
	s, rr, _, sf, _ := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateDispatched)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	wt := shipRequest(t, s, runRow.ID, planStage.ID, "raw", priv, []byte("b"), "")
	if wt.Code != http.StatusAccepted {
		t.Fatalf("trace status = %d, want 202:\n%s", wt.Code, wt.Body.String())
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateRunning {
		t.Fatalf("after trace: stage state = %q, want running", got)
	}

	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, validPlanBytes(t), "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}

	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("final stage state = %q, want awaiting_approval (plan handler must drive the terminal advance)", got)
	}
}

// invalidPlanBytes is a standard_v1 plan that fails validation and is
// NOT coercible (missing required fields, not a string-elision slip), so
// it reaches the #646 schema-retry backstop rather than being auto-fixed
// by plan.TryCoerce.
func invalidPlanBytes() []byte { return []byte(`{"plan_version":"standard_v1"}`) }

// TestShipPlan_SchemaRetry_FirstFailure_ReopensStage covers the #646
// happy path: with the orchestrator + audit wired and budget available,
// the first post-coercion invalid plan re-opens the plan stage (does NOT
// fail-B), records a plan_schema_retry audit entry, and signals
// retry_scheduled in the 400 response. The transient FailureA must not
// leak — the stage lands re-driveable (pending/dispatched, no failure
// metadata) and the run stays non-terminal.
func TestShipPlan_SchemaRetry_FirstFailure_ReopensStage(t *testing.T) {
	s, rr, _, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateDispatched)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, invalidPlanBytes(), "")
	if wp.Code != http.StatusBadRequest {
		t.Fatalf("plan status = %d, want 400:\n%s", wp.Code, wp.Body.String())
	}

	// retry_scheduled must be set so the local operator/driver knows a
	// re-attempt was set up rather than a terminal fail.
	var resp struct {
		Error struct {
			Details struct {
				RetryScheduled bool `json:"retry_scheduled"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(wp.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v\n%s", err, wp.Body.String())
	}
	if !resp.Error.Details.RetryScheduled {
		t.Errorf("response missing retry_scheduled=true:\n%s", wp.Body.String())
	}

	// The stage must NOT be terminally failed — it was re-opened and the
	// orchestrator (local path, no GitHub) walked it pending → dispatched.
	got := rr.stagesByID[planStage.ID]
	if got.State == run.StageStateFailed {
		t.Errorf("stage state = failed; #646 requires re-open on first failure")
	}
	if got.State != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched (orchestrator re-dispatch on local path)", got.State)
	}
	// The transient FailureA must have been cleared by RetryStage.
	if got.FailureCategory != nil {
		t.Errorf("stage still carries failure category %q; RetryStage must clear it", *got.FailureCategory)
	}
	// Never reached the gate; run not stranded/terminal.
	if rr.sawTransitionTo(run.StageStateAwaitingApproval) {
		t.Errorf("stage transitioned to awaiting_approval on an invalid plan")
	}
	if st := rr.runs[runRow.ID].State; st == run.StateFailed {
		t.Errorf("run state = failed; a scheduled retry must not fail the run")
	}

	// Exactly one plan_schema_retry audit entry was chained.
	entries, _ := au.ListForRunByCategory(context.Background(), runRow.ID, "plan_schema_retry")
	if len(entries) != 1 {
		t.Fatalf("plan_schema_retry entries = %d, want 1", len(entries))
	}
}

// TestShipPlan_SchemaRetry_BudgetExhausted_FailsB confirms that a second
// invalid upload (one plan_schema_retry already recorded) exhausts the
// budget and falls through to the unchanged fail-B + advance path (#646).
func TestShipPlan_SchemaRetry_BudgetExhausted_FailsB(t *testing.T) {
	s, rr, _, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateDispatched)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	// Budget already spent by a prior attempt.
	seedSchemaRetryEntry(t, au, runRow.ID, planStage.ID, "prior validation error")

	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, invalidPlanBytes(), "")
	if wp.Code != http.StatusBadRequest {
		t.Fatalf("plan status = %d, want 400:\n%s", wp.Code, wp.Body.String())
	}

	// No new retry scheduled — fail-B path.
	var resp struct {
		Error struct {
			Details struct {
				RetryScheduled bool `json:"retry_scheduled"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(wp.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Error.Details.RetryScheduled {
		t.Errorf("retry_scheduled set on a budget-exhausted upload; want fail-B")
	}

	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed (budget exhausted → fail-B)", got)
	}
	if got := rr.runs[runRow.ID].State; got != run.StateFailed {
		t.Errorf("run state = %q, want failed (fail-B advances the run)", got)
	}
	// No second plan_schema_retry entry was written.
	entries, _ := au.ListForRunByCategory(context.Background(), runRow.ID, "plan_schema_retry")
	if len(entries) != 1 {
		t.Errorf("plan_schema_retry entries = %d, want 1 (no new entry on exhausted budget)", len(entries))
	}
}

// TestShipPlan_SchemaRetry_NilOrchestrator_FailsB confirms the
// no-regression fallback: without an orchestrator to re-dispatch, an
// invalid plan fails-B exactly as before #646.
func TestShipPlan_SchemaRetry_NilOrchestrator_FailsB(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	// newPlanServer wires signing+artifact+audit+run but NO orchestrator.
	s, sf, _, _, rr := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	wp := shipPlanRequest(t, s, runID, stageID, priv, invalidPlanBytes(), "")
	if wp.Code != http.StatusBadRequest {
		t.Fatalf("plan status = %d, want 400:\n%s", wp.Code, wp.Body.String())
	}
	var resp struct {
		Error struct {
			Details struct {
				RetryScheduled bool `json:"retry_scheduled"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(wp.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Error.Details.RetryScheduled {
		t.Errorf("retry_scheduled set with nil orchestrator; want fail-B fallback")
	}
	if got := rr.getStages[stageID].State; got != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed (nil orchestrator → fail-B)", got)
	}
}

// TestShipPlan_SchemaRetry_SeamToPromptRender is the cross-boundary seam
// test (#646, cf. #618): it drives handleShipPlan with an invalid plan
// (the writer records validation_error to a plan_schema_retry entry),
// then calls handleGetStagePromptRender on the re-opened plan stage (the
// reader pulls it back) and asserts the rendered prompt carries the
// recorded validation error. This guards the validation_error payload-key
// contract between plan.go and prompt.go end-to-end — per-layer units pass
// while the seam could silently break.
func TestShipPlan_SchemaRetry_SeamToPromptRender(t *testing.T) {
	s, rr, _, sf, au := newPlanSequenceServer(t)
	s.promptIssueGetterOverride = &stubIssueGetter{}
	runRow := rr.seedRun()
	runRow.RequiresCharter = chFalse() // the persisted non-grooming determination a row minted after migration 0082 carries
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateDispatched)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	// Writer: invalid plan → schedules a retry, recording validation_error.
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, invalidPlanBytes(), "")
	if wp.Code != http.StatusBadRequest {
		t.Fatalf("plan status = %d, want 400:\n%s", wp.Code, wp.Body.String())
	}

	// Pull the exact validation_error that was persisted, so the assertion
	// pins the writer↔reader payload-key contract rather than a fixed string.
	entries, _ := au.ListForRunByCategory(context.Background(), runRow.ID, "plan_schema_retry")
	if len(entries) != 1 {
		t.Fatalf("plan_schema_retry entries = %d, want 1", len(entries))
	}
	var stored struct {
		ValidationError string `json:"validation_error"`
	}
	if err := json.Unmarshal(entries[0].Payload, &stored); err != nil {
		t.Fatalf("unmarshal stored payload: %v", err)
	}
	if stored.ValidationError == "" {
		t.Fatal("stored validation_error is empty")
	}

	// Reader + render: fetch the re-opened plan stage's prompt.
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", planStage.ID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d:\n%s", w.Code, w.Body.String())
	}
	var pr promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &pr); err != nil {
		t.Fatalf("decode prompt response: %v", err)
	}
	if !strings.Contains(pr.Prompt, "### Prior plan-stage schema validation failure") {
		t.Errorf("rendered prompt missing schema-validation section:\n%s", pr.Prompt)
	}
	if !strings.Contains(pr.Prompt, stored.ValidationError) {
		t.Errorf("rendered prompt missing the recorded validation_error %q:\n%s", stored.ValidationError, pr.Prompt)
	}
}

// --- plan-gate undeclared-narrowing REFUSAL (#2516) ---

// scopeRetryFaultRepo injects a failure into exactly ONE of tryScopeRetry's
// two stage transitions so each fail-open leg can be asserted on its own
// committed state. FailStage drives through TransitionStageFrom (the repo has
// the StageCASTransitioner capability), so the failStageErr hook lives there.
type scopeRetryFaultRepo struct {
	*recordingOrchestratorRepo
	failStageErr  error
	retryStageErr error
}

func (r *scopeRetryFaultRepo) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if r.failStageErr != nil && to == run.StageStateFailed {
		return nil, r.failStageErr
	}
	return r.recordingOrchestratorRepo.TransitionStageFrom(ctx, id, from, to, c)
}

func (r *scopeRetryFaultRepo) RetryStage(ctx context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	if r.retryStageErr != nil {
		return nil, r.retryStageErr
	}
	return r.recordingOrchestratorRepo.RetryStage(ctx, id, to)
}

// advanceFailRepo is the Orchestrator's OWN run repository, wired separately
// from the server's RunRepo so Orchestrator.Advance fails while every other
// repo read/write in the handler succeeds — isolating the Advance leg.
type advanceFailRepo struct {
	*recordingOrchestratorRepo
	err error
}

func (r *advanceFailRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.recordingOrchestratorRepo.GetRun(ctx, id)
}

// budgetErrAuditFake faults the ATOMIC retry-budget primitive with a
// NON-exhaustion error, leaving every other repo method (plan_generated /
// plan_scope_regression appends, plan_revised reads) working via the embedded
// storingAuditFake. It exercises consumeRetryBudget's decline-on-error leg
// (#2518) — the atomic check-and-consume could not commit, so the budget entry
// is never written and the caller falls through. calls counts invocations so a
// test can prove the primitive fired (not a fixture-setup skip).
type budgetErrAuditFake struct {
	*storingAuditFake
	mu    sync.Mutex
	calls int
}

func (a *budgetErrAuditFake) AppendChainedUnderBudget(_ context.Context, _ audit.ChainAppendParams, _ int, _ func(int) (json.RawMessage, error)) (*audit.Entry, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	return nil, fmt.Errorf("retry-budget primitive unavailable")
}

func (a *budgetErrAuditFake) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// legacyAuditFake is a full audit.Repository that does NOT implement
// audit.RetryBudgetAppender (it embeds the base *auditFake, not
// storingAuditFake), so a server wired with it takes consumeRetryBudget's
// non-atomic count-then-append FALLBACK (#2518). failListCategory faults
// ListForRunByCategory for ONE category, exercising the fallback's fail-closed
// read-error leg — the leg that reddens when the legacy zero-on-read-error
// swallow is restored (approval condition 2). The base auditFake already
// stores AppendChained entries and reads them back by category, so the
// fallback's count-then-append works against it.
type legacyAuditFake struct {
	*auditFake
	failListCategory string
}

func (a *legacyAuditFake) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.failListCategory != "" && category == a.failListCategory {
		return nil, fmt.Errorf("list %s unavailable", category)
	}
	return a.auditFake.ListForRunByCategory(ctx, runID, category)
}

// seedReviseBase makes the NEXT plan ship read as a REVISE pass against
// baseBody: it records the plan_revised audit entry handleShipPlan's
// countRevisePasses guard requires, and stores baseBody as the stage's plan
// artifact so loadApprovedPlanForRun resolves it as the revision base.
func seedReviseBase(t *testing.T, art *fakeArtifactRepo, au *storingAuditFake, runID, stageID uuid.UUID, baseBody []byte) {
	t.Helper()
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       baseBody,
		ContentHash:   fmt.Sprintf("base-%s", stageID),
	}); err != nil {
		t.Fatalf("seed base plan artifact: %v", err)
	}
	payload, _ := json.Marshal(map[string]any{"conditions": "keep everything else"})
	kind := audit.ActorKind("human")
	if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Category:  CategoryPlanRevised,
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("seed plan_revised: %v", err)
	}
}

// seedScopeRetryEntry appends a plan_scope_retry entry directly, pre-loading
// the #2516 budget so the exhausted branch is reached deterministically.
func seedScopeRetryEntry(t *testing.T, au *storingAuditFake, runID, stageID uuid.UUID, required []string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"run_id":               runID.String(),
		"stage_id":             stageID.String(),
		"attempt":              1,
		"undeclared_removals":  []string{"b/c.go"},
		"required_scope_files": required,
	})
	kind := audit.ActorKind("system")
	if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Category:  categoryPlanScopeRetry,
		ActorKind: &kind,
		Payload:   payload,
	}); err != nil {
		t.Fatalf("seed plan_scope_retry: %v", err)
	}
}

// countScopeRetryEntries reads the run's plan_scope_retry entries back
// through the repo — the COMMITTED state, not the HTTP response. The ship
// responds 201 either way, so a response-only assertion would pass under a
// deletion of the control.
func countScopeRetryEntries(t *testing.T, au *storingAuditFake, runID uuid.UUID) int {
	t.Helper()
	entries, err := au.ListForRunByCategory(context.Background(), runID, categoryPlanScopeRetry)
	if err != nil {
		t.Fatalf("list plan_scope_retry: %v", err)
	}
	return len(entries)
}

// narrowingBase is the revision base every refusal test diffs against:
// {b/a.go, b/b.go, b/c.go}.
func narrowingBase(t *testing.T) []byte {
	t.Helper()
	return removalPlanBody(t, []string{"b/a.go", "b/b.go", "b/c.go"}, nil)
}

// TestShipPlan_UndeclaredNarrowing_RefusesAndReopens is the #2516 done-means
// COUNTERFACTUAL: a revise pass shipping a plan that drops b/c.go without
// declaring it is REFUSED — a plan_scope_retry entry lands carrying the full
// carry-forward set, the stage is re-opened (never awaiting_approval), and
// the run is not failed. Deleting the tryScopeRetry call site in
// handleShipPlan makes the stage advance to awaiting_approval with no entry.
// Every assertion reads COMMITTED state back through the repo: the ship
// responds 201 either way, so a response-only assertion would pass under the
// deletion.
func TestShipPlan_UndeclaredNarrowing_RefusesAndReopens(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, narrowingBase(t))

	narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil) // drops b/c.go
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}

	// COMMITTED stage state first, so a deleted control lands its RED on the
	// behavioural assertion rather than only on the audit-row count (which
	// t.Fatal would short-circuit).
	if rr.sawTransitionTo(run.StageStateAwaitingApproval) {
		t.Errorf("stage transitioned to awaiting_approval; the refusal must spend ZERO reviewer passes\ntransitions: %+v", rr.stageTransitions)
	}
	got := rr.stagesByID[planStage.ID]
	if got.State != run.StageStateDispatched {
		t.Errorf("stage state = %q, want dispatched (re-opened then orchestrator-advanced on the local path)", got.State)
	}
	if got.FailureCategory != nil {
		t.Errorf("stage still carries failure category %q; RetryStage must clear the transient A", *got.FailureCategory)
	}
	if st := rr.runs[runRow.ID].State; st == run.StateFailed {
		t.Errorf("run state = failed; a refusal must never become a new way to lose a plan")
	}

	if n := countScopeRetryEntries(t, au, runRow.ID); n != 1 {
		t.Fatalf("plan_scope_retry entries = %d, want 1 (the refusal must be recorded)", n)
	}
	entries, _ := au.ListForRunByCategory(context.Background(), runRow.ID, categoryPlanScopeRetry)
	var stored struct {
		UndeclaredRemovals []string `json:"undeclared_removals"`
		RequiredScopeFiles []string `json:"required_scope_files"`
		Attempt            int      `json:"attempt"`
	}
	if err := json.Unmarshal(entries[0].Payload, &stored); err != nil {
		t.Fatalf("unmarshal plan_scope_retry payload: %v", err)
	}
	if len(stored.UndeclaredRemovals) != 1 || stored.UndeclaredRemovals[0] != "b/c.go" {
		t.Errorf("undeclared_removals = %v, want [b/c.go]", stored.UndeclaredRemovals)
	}
	// required_scope_files is the base union: EVERY base-scoped path, including
	// the ones the narrowing kept — the enumerated carry-forward set.
	for _, want := range []string{"b/a.go", "b/b.go", "b/c.go"} {
		if !containsString(stored.RequiredScopeFiles, want) {
			t.Errorf("required_scope_files = %v, missing %q", stored.RequiredScopeFiles, want)
		}
	}
	if stored.Attempt != 1 {
		t.Errorf("attempt = %d, want 1", stored.Attempt)
	}
}

// TestShipPlan_DeclaredRemoval_NotRefused is the COUNTERFACTUAL for the
// declared-removal subtraction: the SAME drop, declared in scope_removals,
// must park at the gate as it does today with NO plan_scope_retry entry.
// Deleting the declared-removal subtraction in scope_regression.go makes the
// declared drop refuse. The declaring plan is built BY CONSTRUCTION (base
// minus b/c.go, plus an entry naming exactly b/c.go), not by round-tripping
// the gate's own matcher, so the RED lands on the behavioural assertion.
func TestShipPlan_DeclaredRemoval_NotRefused(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, narrowingBase(t))

	declared := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, []map[string]any{
		{"path": "b/c.go", "reason": "the constraint replaces this seam entirely"},
	})
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, declared, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}

	if n := countScopeRetryEntries(t, au, runRow.ID); n != 0 {
		t.Errorf("plan_scope_retry entries = %d, want 0 (a DECLARED drop must not refuse)", n)
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (a declared narrowing parks normally)", got)
	}
	// The declaration is recorded, reviewer-visible, and not counted as a regression.
	entry := lastScopeRegressionEntry(t, au.auditFake)
	if entry.Regressed {
		t.Errorf("Regressed = true for a fully-declared narrowing; the budget refund must not fire")
	}
	if !containsString(entry.DeclaredRemovals, "b/c.go") {
		t.Errorf("declared_removals = %v, want to name b/c.go", entry.DeclaredRemovals)
	}
}

// TestShipPlan_ScopeRetryBudgetExhausted_Parks is the COUNTERFACTUAL for the
// retry BOUND: with one plan_scope_retry already recorded, a SECOND
// undeclared narrowing parks at the gate (today's behaviour + the regression
// evidence + the refunded revise budget) and writes NO second entry. Deleting
// the `attempt >= maxPlanScopeRetries` guard produces two entries and a second
// re-open. Exhaustion must degrade, never fail the run terminally.
func TestShipPlan_ScopeRetryBudgetExhausted_Parks(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, narrowingBase(t))
	seedScopeRetryEntry(t, au, runRow.ID, planStage.ID, []string{"b/a.go", "b/b.go", "b/c.go"})

	narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil)
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}

	if n := countScopeRetryEntries(t, au, runRow.ID); n != 1 {
		t.Errorf("plan_scope_retry entries = %d, want 1 (no new entry once the budget is spent)", n)
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (exhaustion degrades to park-with-evidence)", got)
	}
	if st := rr.runs[runRow.ID].State; st == run.StateFailed {
		t.Errorf("run state = failed; exhaustion must degrade, not fail terminally like the over-cap reject")
	}
	// The regression evidence is still recorded for the reviewers/operator, and
	// still flags the pass as regressing so revise.go refunds the budget.
	entry := lastScopeRegressionEntry(t, au.auditFake)
	if !entry.Regressed {
		t.Errorf("Regressed = false; the exhausted path must still record the regression for the refund")
	}
}

// TestShipPlan_ScopeRetry_AdvanceFailure_StillRefuses covers the Advance leg
// (binding approval condition 2). Advance is best-effort: the stage is
// ALREADY re-opened to pending when it runs, so returning false here would
// fall through to normal advancement holding a pending stage — the stranded
// state. The refusal must stand: the entry exists, the stage is pending (NOT
// awaiting_approval, NOT failed), and tryScopeRetry returned true so the
// caller suppressed advancement.
func TestShipPlan_ScopeRetry_AdvanceFailure_StillRefuses(t *testing.T) {
	rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
	art := newFakeArtifactRepo()
	sf := newSigningFake()
	au := newStoringAuditFake()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  sf,
		TraceStore:   newTraceStoreFake(),
		AuditRepo:    au,
		RunRepo:      rr,
		ArtifactRepo: art,
		// The orchestrator gets its OWN failing repo so ONLY Advance breaks.
		Orchestrator: &orchestrator.Orchestrator{Runs: &advanceFailRepo{
			recordingOrchestratorRepo: rr,
			err:                       fmt.Errorf("advance unavailable"),
		}},
	})
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, narrowingBase(t))

	narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil)
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}

	if n := countScopeRetryEntries(t, au, runRow.ID); n != 1 {
		t.Errorf("plan_scope_retry entries = %d, want 1 (the refusal stands through an Advance failure)", n)
	}
	got := rr.stagesByID[planStage.ID].State
	if got != run.StageStatePending {
		t.Errorf("stage state = %q, want pending (re-opened; Advance never ran)", got)
	}
	if got == run.StageStateAwaitingApproval {
		t.Errorf("stage reached awaiting_approval; returning false on an Advance failure would strand a pending stage")
	}
	if got == run.StageStateFailed {
		t.Errorf("stage state = failed; RetryStage must have cleared the transient A")
	}
	// tryScopeRetry returned true → the caller suppressed advancement, so the
	// stage never walked to the gate.
	if rr.sawTransitionTo(run.StageStateAwaitingApproval) {
		t.Errorf("stage transitioned to awaiting_approval\ntransitions: %+v", rr.stageTransitions)
	}
}

// TestShipPlan_ScopeRetry_FailOpenLegs asserts the LEG-SPECIFIC committed
// outcome of every fail-open branch tryScopeRetry enumerates (binding
// approval condition 1). Each leg leaves a DIFFERENT state, so a single
// uniform "awaiting_approval with no entry" expectation would be wrong:
//
//   - nil Orchestrator / nil AuditRepo / AppendChained failure: nothing
//     mutated → the fall-through parks the stage at awaiting_approval, no
//     entry.
//   - FailStage failure: the entry IS committed and the budget IS consumed,
//     but the stage never left its state → fall-through parks it at
//     awaiting_approval.
//   - RetryStage failure: the entry is committed AND the stage is left at
//     failed (transient category A, operator-recoverable via retry_stage) —
//     it does NOT reach awaiting_approval.
//
// Every assertion reads committed state back through the repo, not the HTTP
// response (which is 201 on every leg).
func TestShipPlan_ScopeRetry_FailOpenLegs(t *testing.T) {
	type legResult struct {
		wantEntries int
		wantState   run.StageState
	}
	cases := []struct {
		name string
		// build wires a server for the leg and returns it plus the shared
		// repos, having already seeded the run/stage/revision base.
		build func(t *testing.T) (*Server, *recordingOrchestratorRepo, *storingAuditFake, *run.Run, *run.Stage, ed25519.PrivateKey)
		want  legResult
	}{
		{
			name: "nil orchestrator parks at the gate",
			build: func(t *testing.T) (*Server, *recordingOrchestratorRepo, *storingAuditFake, *run.Run, *run.Stage, ed25519.PrivateKey) {
				rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
				art, sf, au := newFakeArtifactRepo(), newSigningFake(), newStoringAuditFake()
				s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
					AuditRepo: au, RunRepo: rr, ArtifactRepo: art}) // no Orchestrator
				runRow, st, priv := seedRefusalStage(t, rr, art, au, sf)
				return s, rr, au, runRow, st, priv
			},
			want: legResult{wantEntries: 0, wantState: run.StageStateAwaitingApproval},
		},
		{
			name: "atomic budget-consume failure parks at the gate",
			build: func(t *testing.T) (*Server, *recordingOrchestratorRepo, *storingAuditFake, *run.Run, *run.Stage, ed25519.PrivateKey) {
				rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
				art, sf := newFakeArtifactRepo(), newSigningFake()
				inner := newStoringAuditFake()
				au := &budgetErrAuditFake{storingAuditFake: inner}
				s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
					AuditRepo: au, RunRepo: rr, ArtifactRepo: art,
					Orchestrator: &orchestrator.Orchestrator{Runs: rr}})
				runRow, st, priv := seedRefusalStage(t, rr, art, inner, sf)
				return s, rr, inner, runRow, st, priv
			},
			want: legResult{wantEntries: 0, wantState: run.StageStateAwaitingApproval},
		},
		{
			name: "FailStage failure commits the entry but parks at the gate",
			build: func(t *testing.T) (*Server, *recordingOrchestratorRepo, *storingAuditFake, *run.Run, *run.Stage, ed25519.PrivateKey) {
				rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
				fault := &scopeRetryFaultRepo{recordingOrchestratorRepo: rr, failStageErr: fmt.Errorf("fail-stage unavailable")}
				art, sf, au := newFakeArtifactRepo(), newSigningFake(), newStoringAuditFake()
				s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
					AuditRepo: au, RunRepo: fault, ArtifactRepo: art,
					Orchestrator: &orchestrator.Orchestrator{Runs: fault}})
				runRow, st, priv := seedRefusalStage(t, rr, art, au, sf)
				return s, rr, au, runRow, st, priv
			},
			// The entry IS committed and the budget IS consumed; the stage
			// never left its state, so the fall-through parks it.
			want: legResult{wantEntries: 1, wantState: run.StageStateAwaitingApproval},
		},
		{
			name: "RetryStage failure leaves the stage failed-A, not at the gate",
			build: func(t *testing.T) (*Server, *recordingOrchestratorRepo, *storingAuditFake, *run.Run, *run.Stage, ed25519.PrivateKey) {
				rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
				fault := &scopeRetryFaultRepo{recordingOrchestratorRepo: rr, retryStageErr: fmt.Errorf("retry-stage unavailable")}
				art, sf, au := newFakeArtifactRepo(), newSigningFake(), newStoringAuditFake()
				s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
					AuditRepo: au, RunRepo: fault, ArtifactRepo: art,
					Orchestrator: &orchestrator.Orchestrator{Runs: fault}})
				runRow, st, priv := seedRefusalStage(t, rr, art, au, sf)
				return s, rr, au, runRow, st, priv
			},
			// Entry committed AND the stage is left at failed (transient A,
			// operator-recoverable via retry_stage). It does NOT park.
			want: legResult{wantEntries: 1, wantState: run.StageStateFailed},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, au, runRow, planStage, priv := tc.build(t)
			narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil)
			wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
			wantCode := http.StatusCreated
			if tc.want.wantState == run.StageStateFailed {
				wantCode = http.StatusConflict
			}
			if wp.Code != wantCode {
				t.Fatalf("plan status = %d, want %d:\n%s", wp.Code, wantCode, wp.Body.String())
			}
			if n := countScopeRetryEntries(t, au, runRow.ID); n != tc.want.wantEntries {
				t.Errorf("plan_scope_retry entries = %d, want %d", n, tc.want.wantEntries)
			}
			if got := rr.stagesByID[planStage.ID].State; got != tc.want.wantState {
				t.Errorf("stage state = %q, want %q", got, tc.want.wantState)
			}
			if rr.runs[runRow.ID].State == run.StateFailed {
				t.Errorf("run state = failed; no fail-open leg may fail the run terminally")
			}
		})
	}
}

// TestShipPlan_ScopeRetry_NilAuditRepo_Parks covers the remaining precondition
// leg: without an AuditRepo the gate cannot record or count the budget. It is
// its own test because handleShipPlan 500s on a nil AuditRepo BEFORE reaching
// the refusal (the plan_generated append is mandatory) — so the leg is
// asserted on tryScopeRetry directly, which is where the precondition lives.
func TestShipPlan_ScopeRetry_NilAuditRepo_Parks(t *testing.T) {
	rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr,
		Orchestrator: &orchestrator.Orchestrator{Runs: rr}}) // no AuditRepo
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)

	req := httptest.NewRequest(http.MethodPost, "/", nil)
	regression := &ScopeRegressionPayload{UndeclaredRemovals: []string{"b/c.go"}, Regressed: true}
	if s.tryScopeRetry(req, runRow.ID, planStage.ID, regression, basePlan([]string{"b/a.go", "b/c.go"}, nil)) {
		t.Error("tryScopeRetry = true with no AuditRepo; want false (cannot record or bound the refusal)")
	}
	// Nothing was mutated: the stage is untouched, so the caller's
	// fall-through parks it normally.
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateRunning {
		t.Errorf("stage state = %q, want running (unmutated)", got)
	}
}

// TestShipPlan_NonReviseShip_NoRefusal is the first SKIP leg: a plain
// (non-revise) plan ship has no revision base, so runScopeRegression returns
// nil and the refusal never fires — a first-pass plan parks at the gate
// exactly as before.
func TestShipPlan_NonReviseShip_NoRefusal(t *testing.T) {
	s, rr, _, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv,
		removalPlanBody(t, []string{"b/a.go"}, nil), "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}
	if n := countScopeRetryEntries(t, au, runRow.ID); n != 0 {
		t.Errorf("plan_scope_retry entries = %d, want 0 on a non-revise ship", n)
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", got)
	}
}

// TestShipPlan_SupersetRevise_NoRefusal is the second SKIP leg: a revise whose
// new scope is a strict SUPERSET of the base drops nothing, so Regressed is
// false and the plan parks at the gate.
func TestShipPlan_SupersetRevise_NoRefusal(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, narrowingBase(t))

	widened := removalPlanBody(t, []string{"b/a.go", "b/b.go", "b/c.go", "b/d.go"}, nil)
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, widened, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}
	if n := countScopeRetryEntries(t, au, runRow.ID); n != 0 {
		t.Errorf("plan_scope_retry entries = %d, want 0 on a widening revise", n)
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", got)
	}
}

// seedRefusalStage seeds a run + gated plan stage + revision base and issues a
// signing key — the shared setup every fail-open leg needs.
func seedRefusalStage(t *testing.T, rr *recordingOrchestratorRepo, art *fakeArtifactRepo, au *storingAuditFake, sf *signingFake) (*run.Run, *run.Stage, ed25519.PrivateKey) {
	t.Helper()
	runRow := rr.seedRun()
	st := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	st.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, st.ID, narrowingBase(t))
	return runRow, st, priv
}

// TestShipPlan_ScopeRetry_SuppressesOverCapReject is the COUNTERFACTUAL for
// the `!gatingRejected` guard this pass added to the over-cap gate. A stage is
// failed once: layering the over-cap reject's TERMINAL category-B failure onto
// a stage the refusal already re-opened to pending would convert a
// recoverable refusal into a lost plan — exactly what the refusal exists to
// prevent. The shipped plan is BOTH an undeclared narrowing (drops e.go) AND
// over the resolved cap of 3 by count (4 files, no split_proposal), so both
// gates would fire. Deleting the `&& !gatingRejected` clause fails the stage
// category-B and advances the run to terminal failed.
func TestShipPlan_ScopeRetry_SuppressesOverCapReject(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specGatingReviewersWithConstraints // max_files_changed: 3
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	base := removalPlanBody(t, []string{"b/a.go", "b/b.go", "b/c.go", "b/d.go", "b/e.go"}, nil)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, base)

	// 4 files (> cap 3, no split_proposal) AND drops b/e.go undeclared.
	overCapNarrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go", "b/c.go", "b/d.go"}, nil)
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, overCapNarrowed, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}

	if n := countScopeRetryEntries(t, au, runRow.ID); n != 1 {
		t.Fatalf("plan_scope_retry entries = %d, want 1 (the refusal must fire first)", n)
	}
	// The over-cap reject must NOT have run on top of the refusal.
	if n := countAuditCategory(au.auditFake, "plan_review_failed"); n != 0 {
		t.Errorf("plan_review_failed entries = %d, want 0 (the terminal over-cap reject must be suppressed)", n)
	}
	if got := rr.stagesByID[planStage.ID]; got.State == run.StageStateFailed {
		t.Errorf("stage state = failed; the over-cap reject destroyed the recoverable refusal")
	}
	if st := rr.runs[runRow.ID].State; st == run.StateFailed {
		t.Errorf("run state = failed; a refusal must stay recoverable, never terminal")
	}
}

// TestShipPlan_ScopeRetry_SeamToPromptRender is the cross-boundary seam test
// (binding approval condition 3). Testing the audit persistence and the prompt
// rendering separately does not establish that a REAL refusal's persisted
// required_scope_files reaches the re-dispatched plan prompt — so this drives a
// real undeclared-narrowing refusal through the real ship path, then builds the
// plan prompt through the REAL server-side path (handleGetStagePromptRender →
// loadScopeCarryForward → prompt.Build), and asserts the rendered text names
// EVERY carry-forward path the refusal recorded. No Trigger field is
// hand-constructed: the wiring IS the subject.
func TestShipPlan_ScopeRetry_SeamToPromptRender(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	s.promptIssueGetterOverride = &stubIssueGetter{}
	runRow := rr.seedRun()
	runRow.RequiresCharter = chFalse() // the persisted non-grooming determination a row minted after migration 0082 carries
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, narrowingBase(t))

	// Writer: a real revise ship that drops b/c.go → the gate refuses.
	narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil)
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}

	// Pull the EXACT set that was persisted, so the assertion pins the
	// writer↔reader payload-key contract rather than a fixed string.
	entries, _ := au.ListForRunByCategory(context.Background(), runRow.ID, categoryPlanScopeRetry)
	if len(entries) != 1 {
		t.Fatalf("plan_scope_retry entries = %d, want 1", len(entries))
	}
	var stored struct {
		RequiredScopeFiles []string `json:"required_scope_files"`
		UndeclaredRemovals []string `json:"undeclared_removals"`
	}
	if err := json.Unmarshal(entries[0].Payload, &stored); err != nil {
		t.Fatalf("unmarshal stored payload: %v", err)
	}
	if len(stored.RequiredScopeFiles) == 0 {
		t.Fatal("stored required_scope_files is empty")
	}

	// Reader + render: fetch the re-opened plan stage's prompt through the
	// real HTTP handler.
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/stages/%s/prompt-render", planStage.ID), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d:\n%s", w.Code, w.Body.String())
	}
	var pr promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &pr); err != nil {
		t.Fatalf("decode prompt response: %v", err)
	}
	if !strings.Contains(pr.Prompt, "Revision base scope (BINDING") {
		t.Errorf("rendered prompt missing the enumerated carry-forward heading:\n%s", pr.Prompt)
	}
	// EVERY carry-forward path the refusal recorded must appear — including
	// the DROPPED one, which is the whole point of the channel.
	for _, want := range stored.RequiredScopeFiles {
		if !strings.Contains(pr.Prompt, want) {
			t.Errorf("rendered prompt missing carry-forward path %q:\n%s", want, pr.Prompt)
		}
	}
	if !strings.Contains(pr.Prompt, "### Scope restoration (binding — this revision was REFUSED)") {
		t.Errorf("rendered prompt missing the Scope restoration section:\n%s", pr.Prompt)
	}
	for _, want := range stored.UndeclaredRemovals {
		if !strings.Contains(pr.Prompt, want) {
			t.Errorf("rendered prompt missing dropped path %q:\n%s", want, pr.Prompt)
		}
	}
}

// TestShipPlan_ScopeRetry_BudgetReadError_Parks is the COUNTERFACTUAL for
// consumeRetryBudget's decline-on-non-exhaustion-error leg (#2518). The atomic
// check-and-consume primitive faults (a read/write failure, NOT exhaustion);
// consumeRetryBudget must DECLINE — an unreadable/unwritable budget is an
// unbounded one, and granting on it would refuse every corrective ship so the
// one-shot would never exhaust. Deleting the non-exhaustion decline in
// consumeRetryBudget lets a faulting primitive grant the refusal (re-opening
// the stage with no entry), so this test goes red on the stage state.
//
// The failure is seeded BY CONSTRUCTION (a repo whose atomic primitive errors),
// not by driving the gate into its own guard, so the RED lands on the
// behavioural assertion.
func TestShipPlan_ScopeRetry_BudgetReadError_Parks(t *testing.T) {
	rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
	art, sf := newFakeArtifactRepo(), newSigningFake()
	inner := newStoringAuditFake()
	au := &budgetErrAuditFake{storingAuditFake: inner}
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
		AuditRepo: au, RunRepo: rr, ArtifactRepo: art,
		Orchestrator: &orchestrator.Orchestrator{Runs: rr}})
	runRow, planStage, priv := seedRefusalStage(t, rr, art, inner, sf)

	narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil)
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}
	if au.callCount() == 0 {
		t.Fatal("the atomic retry-budget primitive was never invoked; the fault never fired")
	}
	if n := countScopeRetryEntries(t, inner, runRow.ID); n != 0 {
		t.Errorf("plan_scope_retry entries = %d, want 0 (an unreadable budget is an unbounded one — refuse to refuse)", n)
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (degrade to park-with-evidence)", got)
	}
	if st := rr.runs[runRow.ID].State; st == run.StateFailed {
		t.Errorf("run state = failed; the degrade must never fail the run terminally")
	}
	// The regression evidence is still recorded, so the reviewers see the drop
	// and revise.go still refunds the operator's pass.
	if entry := lastScopeRegressionEntry(t, inner.auditFake); !entry.Regressed {
		t.Errorf("Regressed = false; the degraded path must still record the regression for the refund")
	}
}

// TestConsumeRetryBudget_Concurrent_GrantsExactlyOne drives the server helper
// DIRECTLY (approval condition 6: no stage-transition assertion that could
// contradict the wiring). N goroutines behind a start barrier consume the same
// (run, category) budget against the atomic in-memory fake; exactly one is
// granted (attempt 1) and exactly one entry is committed.
func TestConsumeRetryBudget_Concurrent_GrantsExactlyOne(t *testing.T) {
	rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
	au := newStoringAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, RunRepo: rr})
	runRow := rr.seedRun()
	stageID := uuid.New() // consumeRetryBudget records it in the payload only.

	stamp := func(attempt int) (json.RawMessage, error) {
		return json.Marshal(map[string]any{"attempt": attempt})
	}
	const n = 16
	var start sync.WaitGroup
	start.Add(1)
	var done sync.WaitGroup
	grants := make([]bool, n)
	attempts := make([]int, n)
	for i := 0; i < n; i++ {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait()
			grants[i], attempts[i] = s.consumeRetryBudget(context.Background(), runRow.ID, stageID, categoryPlanScopeRetry, 1, stamp)
		}(i)
	}
	start.Done()
	done.Wait()

	granted := 0
	for i := range grants {
		if grants[i] {
			granted++
			if attempts[i] != 1 {
				t.Errorf("granted goroutine %d attempt = %d, want 1", i, attempts[i])
			}
		}
	}
	if granted != 1 {
		t.Errorf("granted = %d, want exactly 1", granted)
	}
	if got := countScopeRetryEntries(t, au, runRow.ID); got != 1 {
		t.Errorf("committed plan_scope_retry entries = %d, want exactly 1", got)
	}
}

// TestShipPlan_SchemaRetry_BudgetError_FailsB is the named test for the #2518
// SCHEMA-path semantic change (approval condition 7). Previously
// countSchemaRetries swallowed a read error and reported 0, so a persistent
// audit failure granted a retry on every ship and the one-shot never
// exhausted. Under the atomic primitive an unreadable/unwritable budget
// DECLINES the retry, and the upload takes the pre-existing fail-B path: 400
// WITHOUT retry_scheduled, no plan_schema_retry entry, stage failed-B, run
// advanced to terminal failed. It is ALSO the COUNTERFACTUAL for
// consumeRetryBudget's decline-on-non-exhaustion-error leg on the schema path:
// deleting that decline schedules a retry here instead of failing-B.
func TestShipPlan_SchemaRetry_BudgetError_FailsB(t *testing.T) {
	rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
	art, sf := newFakeArtifactRepo(), newSigningFake()
	inner := newStoringAuditFake()
	au := &budgetErrAuditFake{storingAuditFake: inner}
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
		AuditRepo: au, RunRepo: rr, ArtifactRepo: art,
		Orchestrator: &orchestrator.Orchestrator{Runs: rr}})
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateDispatched)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, invalidPlanBytes(), "")
	if wp.Code != http.StatusBadRequest {
		t.Fatalf("plan status = %d, want 400:\n%s", wp.Code, wp.Body.String())
	}
	if au.callCount() == 0 {
		t.Fatal("the atomic retry-budget primitive was never invoked; the fault never fired")
	}
	var resp struct {
		Error struct {
			Details struct {
				RetryScheduled bool `json:"retry_scheduled"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(wp.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Error.Details.RetryScheduled {
		t.Errorf("retry_scheduled set on a budget-error upload; want fail-B")
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed (budget error → fail-B)", got)
	}
	if got := rr.runs[runRow.ID].State; got != run.StateFailed {
		t.Errorf("run state = %q, want failed (fail-B advances the run)", got)
	}
	entries, _ := inner.ListForRunByCategory(context.Background(), runRow.ID, "plan_schema_retry")
	if len(entries) != 0 {
		t.Errorf("plan_schema_retry entries = %d, want 0 (a declined budget writes nothing)", len(entries))
	}
}

// TestShipPlan_ScopeRetry_LegacyFallback_StillBounds covers the m4 leg: an
// AuditRepo that does NOT implement audit.RetryBudgetAppender takes
// consumeRetryBudget's non-atomic count-then-append fallback, which must still
// (a) grant exactly one refusal, (b) exhaust the one-shot, and (c) FAIL CLOSED
// on a budget read error. Leg (c) is the counterfactual for the fallback's
// fail-closed read guard (approval condition 2): restoring the legacy
// zero-on-read-error swallow makes the read-error ship refuse instead of
// declining, reddening the entry-count and stage-state assertions.
func TestShipPlan_ScopeRetry_LegacyFallback_StillBounds(t *testing.T) {
	// buildLegacy wires a server whose AuditRepo is the non-capability
	// legacyAuditFake and seeds a revise base so a narrowing ship reaches the
	// refusal. failList, when set, faults the plan_scope_retry budget read.
	buildLegacy := func(t *testing.T, failList string) (*Server, *recordingOrchestratorRepo, *legacyAuditFake, *run.Run, *run.Stage, ed25519.PrivateKey) {
		t.Helper()
		rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
		art, sf := newFakeArtifactRepo(), newSigningFake()
		au := &legacyAuditFake{auditFake: newAuditFake(), failListCategory: failList}
		s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
			AuditRepo: au, RunRepo: rr, ArtifactRepo: art,
			Orchestrator: &orchestrator.Orchestrator{Runs: rr}})
		runRow := rr.seedRun()
		st := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
		st.RequiresApproval = true
		priv, _ := sf.issue(t, runRow.ID)
		// Seed the revise base directly (seedReviseBase wants a *storingAuditFake;
		// this path uses the base auditFake, so inline the two records).
		sv := "standard_v1"
		if _, err := art.Create(context.Background(), artifact.CreateParams{
			StageID: st.ID, Kind: artifact.KindPlan, SchemaVersion: &sv,
			Content: narrowingBase(t), ContentHash: fmt.Sprintf("legacy-base-%s", st.ID),
		}); err != nil {
			t.Fatalf("seed base plan artifact: %v", err)
		}
		revPayload, _ := json.Marshal(map[string]any{"conditions": "keep everything else"})
		human := audit.ActorKind("human")
		if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
			RunID: runRow.ID, StageID: &st.ID, Category: CategoryPlanRevised,
			ActorKind: &human, Payload: revPayload,
		}); err != nil {
			t.Fatalf("seed plan_revised: %v", err)
		}
		return s, rr, au, runRow, st, priv
	}
	narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil)
	// countLegacy reads through the BASE auditFake, bypassing the
	// legacyAuditFake fault so it can count committed rows even on the
	// read-error leg (the fault is what the server hits, not the assertion).
	countLegacy := func(t *testing.T, au *legacyAuditFake, runID uuid.UUID) int {
		t.Helper()
		entries, err := au.auditFake.ListForRunByCategory(context.Background(), runID, categoryPlanScopeRetry)
		if err != nil {
			t.Fatalf("list plan_scope_retry: %v", err)
		}
		return len(entries)
	}

	t.Run("grants exactly one refusal via the fallback", func(t *testing.T) {
		s, rr, au, runRow, planStage, priv := buildLegacy(t, "")
		wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
		if wp.Code != http.StatusCreated {
			t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
		}
		if n := countLegacy(t, au, runRow.ID); n != 1 {
			t.Errorf("plan_scope_retry entries = %d, want 1 (the fallback grants one refusal)", n)
		}
		if rr.sawTransitionTo(run.StageStateAwaitingApproval) {
			t.Errorf("stage reached awaiting_approval; the fallback refusal must spend zero passes")
		}
	})

	t.Run("exhausts the one-shot via the fallback", func(t *testing.T) {
		s, rr, au, runRow, planStage, priv := buildLegacy(t, "")
		// Pre-seed one plan_scope_retry entry so the fallback count is at the cap.
		seedPayload, _ := json.Marshal(map[string]any{"attempt": 1})
		system := audit.ActorKind("system")
		if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
			RunID: runRow.ID, StageID: &planStage.ID, Category: categoryPlanScopeRetry,
			ActorKind: &system, Payload: seedPayload,
		}); err != nil {
			t.Fatalf("seed plan_scope_retry: %v", err)
		}
		wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
		if wp.Code != http.StatusCreated {
			t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
		}
		if n := countLegacy(t, au, runRow.ID); n != 1 {
			t.Errorf("plan_scope_retry entries = %d, want 1 (no new entry once the fallback budget is spent)", n)
		}
		if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
			t.Errorf("stage state = %q, want awaiting_approval (fallback exhaustion parks)", got)
		}
	})

	t.Run("fails closed on a fallback budget read error", func(t *testing.T) {
		s, rr, au, runRow, planStage, priv := buildLegacy(t, categoryPlanScopeRetry)
		wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
		if wp.Code != http.StatusCreated {
			t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
		}
		if n := countLegacy(t, au, runRow.ID); n != 0 {
			t.Errorf("plan_scope_retry entries = %d, want 0 (an unreadable fallback budget declines)", n)
		}
		if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
			t.Errorf("stage state = %q, want awaiting_approval (fail-closed degrade parks)", got)
		}
		if st := rr.runs[runRow.ID].State; st == run.StateFailed {
			t.Errorf("run state = failed; the fallback degrade must never fail the run terminally")
		}
	})
}

// TestShipPlan_ScopeRetry_OverConsumedBudget_StillExhausts pins the direction
// the count→append race can move the budget. The window is not atomic, so two
// concurrent ships can both read 0 and both record a refusal — audit-first
// ordering means the budget is OVER-consumed, never under-consumed. This
// asserts the property that makes that safe: with the budget over-consumed
// (two entries, as a race would leave it), the next undeclared narrowing still
// parks and writes no third entry. A `==` budget comparison instead of `>=`
// would make an over-consumed budget refuse forever; that mutation goes red
// here.
func TestShipPlan_ScopeRetry_OverConsumedBudget_StillExhausts(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, narrowingBase(t))
	// Two entries: the state a lost count→append race leaves behind.
	seedScopeRetryEntry(t, au, runRow.ID, planStage.ID, []string{"b/a.go", "b/b.go", "b/c.go"})
	seedScopeRetryEntry(t, au, runRow.ID, planStage.ID, []string{"b/a.go", "b/b.go", "b/c.go"})

	narrowed := removalPlanBody(t, []string{"b/a.go", "b/b.go"}, nil)
	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, narrowed, "")
	if wp.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", wp.Code, wp.Body.String())
	}
	if n := countScopeRetryEntries(t, au, runRow.ID); n != 2 {
		t.Errorf("plan_scope_retry entries = %d, want 2 (an over-consumed budget must stay exhausted)", n)
	}
	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", got)
	}
}

// TestShipPlan_ScopeRetry_FailureReasonCapped is the COUNTERFACTUAL for the
// FailStage reason cap. Nothing bounds how many paths a revise can drop, and
// the reason is persisted onto the stage and surfaced back to agents and
// operators, so it is capped at maxSchemaValidationErrorBytes exactly as the
// sibling schema-retry path caps its validation_error. Deleting the cap makes
// the recorded reason grow past the bound and this test goes red.
//
// The reason is observable only while the stage is still failed, so the
// RetryStage leg is faulted BY CONSTRUCTION to hold it there — the cap runs
// before RetryStage either way.
func TestShipPlan_ScopeRetry_FailureReasonCapped(t *testing.T) {
	rr := &recordingOrchestratorRepo{orchestratorRepo: newOrchestratorRepo()}
	fault := &scopeRetryFaultRepo{recordingOrchestratorRepo: rr, retryStageErr: fmt.Errorf("retry-stage unavailable")}
	art, sf, au := newFakeArtifactRepo(), newSigningFake(), newStoringAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
		AuditRepo: au, RunRepo: fault, ArtifactRepo: art,
		Orchestrator: &orchestrator.Orchestrator{Runs: fault}})
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	// A base scoping 600 long paths, revised down to one — 599 undeclared
	// removals, far past the 4000-byte cap.
	many := make([]string, 600)
	for i := range many {
		many[i] = fmt.Sprintf("backend/internal/verylongpackagename/subpackage/file_%04d_with_a_long_name.go", i)
	}
	seedReviseBase(t, art, au, runRow.ID, planStage.ID, removalPlanBody(t, many, nil))

	wp := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, removalPlanBody(t, many[:1], nil), "")
	if wp.Code != http.StatusConflict { // the fault leaves the stage failed
		t.Fatalf("plan status = %d, want 409:\n%s", wp.Code, wp.Body.String())
	}
	got := rr.stagesByID[planStage.ID]
	if got.State != run.StageStateFailed {
		t.Fatalf("stage state = %q, want failed (the RetryStage fault holds the reason)", got.State)
	}
	if got.FailureReason == nil {
		t.Fatal("stage carries no failure reason")
	}
	reason := *got.FailureReason
	if len(reason) > maxSchemaValidationErrorBytes+len("...[truncated]") {
		t.Errorf("failure reason = %d bytes, want <= %d (the cap is missing)",
			len(reason), maxSchemaValidationErrorBytes+len("...[truncated]"))
	}
	if !strings.HasSuffix(reason, "...[truncated]") {
		t.Errorf("an over-cap reason is not marked truncated: %q", reason[max(0, len(reason)-64):])
	}
	if !strings.HasPrefix(reason, "plan_scope_regression_retry: undeclared scope narrowing dropped ") {
		t.Errorf("the capped reason lost its identifying prefix: %q", reason[:min(80, len(reason))])
	}
}

// fakePlanReviewer records each Review invocation and returns a canned verdict.
type fakePlanReviewer struct {
	mu      sync.Mutex
	calls   []string
	verdict *planreview.ReviewVerdict
	model   string
	err     error
}

func (f *fakePlanReviewer) Review(_ context.Context, promptText string) (*planreview.ReviewVerdict, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, promptText)
	if f.err != nil {
		return nil, "", f.err
	}
	return f.verdict, f.model, nil
}

// probingReviewer is a fake PlanReviewer that ALSO implements versionProber AND
// binaryReporter — the codex-reviewer analog for the agent_version
// compatibility guard (#1743) and the reviewer-provenance stamping (#1768). It
// reports a canned CLI version + binary path and records whether Review was
// invoked, so a test can assert an out-of-range reviewer is never dispatched and
// that the probed version/binary reach the emitted audit payload end-to-end.
type probingReviewer struct {
	version  string
	binary   string
	verdict  *planreview.ReviewVerdict
	model    string
	reviewed bool
}

func (p *probingReviewer) Review(_ context.Context, _ string) (*planreview.ReviewVerdict, string, error) {
	p.reviewed = true
	if p.verdict == nil {
		return &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, p.model, nil
	}
	return p.verdict, p.model, nil
}

func (p *probingReviewer) ProbeVersion(_ context.Context) string { return p.version }

func (p *probingReviewer) ReviewerBinaryPath() string { return p.binary }

// singleReviewerSet wraps one PlanReviewer as a ReviewerSet for tests:
// Default() returns the wrapped reviewer (possibly nil) and For resolves
// every provider to it — the count-form equivalent of the pre-#955
// Config.PlanReviewer field.
type singleReviewerSet struct{ reviewer PlanReviewer }

func (s singleReviewerSet) Default() PlanReviewer { return s.reviewer }

func (s singleReviewerSet) For(provider, _ string, _ ...string) (PlanReviewer, error) {
	if s.reviewer == nil {
		return nil, fmt.Errorf("reviewer provider %q is not configured", provider)
	}
	return s.reviewer, nil
}

// fakeReviewerSet maps provider names to fake adapters for heterogeneous
// reviewers.agents tests (#955). def is the Default() adapter (may be
// nil); For errors for providers absent from the map.
type fakeReviewerSet struct {
	def       PlanReviewer
	providers map[string]PlanReviewer
}

func (s fakeReviewerSet) Default() PlanReviewer { return s.def }

func (s fakeReviewerSet) For(provider, _ string, _ ...string) (PlanReviewer, error) {
	r, ok := s.providers[provider]
	if !ok {
		return nil, fmt.Errorf("reviewer provider %q is not configured", provider)
	}
	return r, nil
}

// capturingReviewerSet records every (provider, model, reasoningEffort) tuple
// passed to For so a test can assert which model the review-model override
// (#1416) and which reasoning effort the per-reviewer spec value (#1493)
// threaded into the adapter lookup.
type capturingReviewerSet struct {
	reviewer PlanReviewer
	calls    []struct{ provider, model, reasoningEffort string }
}

func (s *capturingReviewerSet) Default() PlanReviewer { return s.reviewer }

func (s *capturingReviewerSet) For(provider, model string, reasoningEffort ...string) (PlanReviewer, error) {
	effort := ""
	if len(reasoningEffort) > 0 {
		effort = reasoningEffort[0]
	}
	s.calls = append(s.calls, struct{ provider, model, reasoningEffort string }{provider, model, effort})
	return s.reviewer, nil
}

// TestResolveReviewerInvocations_ReviewModelOverride covers the #1416 review-model
// override applied at the reviewer invocation: a non-empty override replaces each
// heterogeneous reviewer's spec model in the For lookup (while specModel records
// the spec-declared value), and an empty override (the plan-review caller, and
// the no-override default) leaves the spec model byte-identical to today.
func TestResolveReviewerInvocations_ReviewModelOverride(t *testing.T) {
	cfg := &spec.ReviewersConfig{Agents: []spec.AgentReviewer{
		{Provider: "anthropic", Model: "spec-opus"},
		{Provider: "codex", Model: "spec-gpt"},
	}}

	t.Run("override replaces each reviewer's model in the For lookup", func(t *testing.T) {
		set := &capturingReviewerSet{reviewer: &fakePlanReviewer{}}
		s := New(Config{PlanReviewers: set})
		invs := s.resolveReviewerInvocationsWithReviewModel(cfg, "operator-model")
		if len(invs) != 2 {
			t.Fatalf("got %d invocations, want 2", len(invs))
		}
		for i, c := range set.calls {
			if c.model != "operator-model" {
				t.Fatalf("For call %d used model %q, want operator-model", i, c.model)
			}
		}
		// specModel preserves the spec-declared value for the self-review guard.
		if invs[0].specModel != "spec-opus" || invs[1].specModel != "spec-gpt" {
			t.Fatalf("specModel = {%q,%q}, want {spec-opus,spec-gpt}", invs[0].specModel, invs[1].specModel)
		}
	})

	t.Run("empty override leaves the spec model byte-identical", func(t *testing.T) {
		set := &capturingReviewerSet{reviewer: &fakePlanReviewer{}}
		s := New(Config{PlanReviewers: set})
		s.resolveReviewerInvocationsWithReviewModel(cfg, "")
		if set.calls[0].model != "spec-opus" || set.calls[1].model != "spec-gpt" {
			t.Fatalf("For models = {%q,%q}, want the spec models {spec-opus,spec-gpt}", set.calls[0].model, set.calls[1].model)
		}
	})

	t.Run("count form ignores the override (no provider to pair)", func(t *testing.T) {
		set := &capturingReviewerSet{reviewer: &fakePlanReviewer{}}
		s := New(Config{PlanReviewers: set})
		invs := s.resolveReviewerInvocationsWithReviewModel(&spec.ReviewersConfig{Agent: 2}, "operator-model")
		if len(invs) != 2 {
			t.Fatalf("got %d invocations, want 2", len(invs))
		}
		// The count form resolves via Default(), never For — so the override
		// cannot reach it and the spawn stays byte-identical to today.
		if len(set.calls) != 0 {
			t.Fatalf("count form called For %d times, want 0 (Default-only)", len(set.calls))
		}
	})
}

// TestResolveReviewerInvocations_ReasoningEffort is the cross-boundary e2e
// (#1493): a reviewers.agents entry's spec-declared reasoning_effort flows
// through resolveReviewerInvocations into the ReviewerSet.For lookup (third
// arg) and is recorded on the invocation, proving the spec value crosses the
// spec/server/seam boundary. An absent reasoning_effort threads empty — the
// seam then falls back to the deployment default (asserted deployment-side in
// serve_test.go).
func TestResolveReviewerInvocations_ReasoningEffort(t *testing.T) {
	cfg := &spec.ReviewersConfig{Agents: []spec.AgentReviewer{
		{Provider: "codex", Model: "spec-gpt", ReasoningEffort: "high"},
		{Provider: "anthropic", Model: "spec-opus"},
	}}
	set := &capturingReviewerSet{reviewer: &fakePlanReviewer{}}
	s := New(Config{PlanReviewers: set})

	invs := s.resolveReviewerInvocations(cfg)
	if len(invs) != 2 {
		t.Fatalf("got %d invocations, want 2", len(invs))
	}
	// The codex reviewer's spec reasoning_effort reaches For verbatim...
	if set.calls[0].reasoningEffort != "high" {
		t.Errorf("For call 0 reasoningEffort = %q, want high", set.calls[0].reasoningEffort)
	}
	// ...and is recorded on the invocation (symmetry with specModel).
	if invs[0].reasoningEffort != "high" {
		t.Errorf("invs[0].reasoningEffort = %q, want high", invs[0].reasoningEffort)
	}
	// The reviewer with no declared effort threads empty (env-default fallback
	// happens at the seam, not here).
	if set.calls[1].reasoningEffort != "" {
		t.Errorf("For call 1 reasoningEffort = %q, want empty (absent → seam fallback)", set.calls[1].reasoningEffort)
	}
	if invs[1].reasoningEffort != "" {
		t.Errorf("invs[1].reasoningEffort = %q, want empty", invs[1].reasoningEffort)
	}
}

// TestResolveReviewerInvocations_AgentVersionThreaded pins the #1743 spec→server
// threading: a reviewers.agents entry's declared agent_version range is recorded
// on the resolved invocation (symmetry with specModel/reasoningEffort), and a
// reviewer that declares none threads empty.
func TestResolveReviewerInvocations_AgentVersionThreaded(t *testing.T) {
	cfg := &spec.ReviewersConfig{Agents: []spec.AgentReviewer{
		{Provider: "codex", Model: "spec-gpt", AgentVersion: ">=0.30 <0.31"},
		{Provider: "anthropic", Model: "spec-opus"},
	}}
	set := &capturingReviewerSet{reviewer: &fakePlanReviewer{}}
	s := New(Config{PlanReviewers: set})

	invs := s.resolveReviewerInvocations(cfg)
	if len(invs) != 2 {
		t.Fatalf("got %d invocations, want 2", len(invs))
	}
	if invs[0].agentVersion != ">=0.30 <0.31" {
		t.Errorf("invs[0].agentVersion = %q, want %q", invs[0].agentVersion, ">=0.30 <0.31")
	}
	if invs[1].agentVersion != "" {
		t.Errorf("invs[1].agentVersion = %q, want empty (no declared range)", invs[1].agentVersion)
	}
}

// TestReviewerAgentVersionMismatch enumerates the #1743 guard's branches
// against a pre-probed version (#1768 refactor: the guard no longer probes; the
// version is resolved once by resolveReviewerProvenance and passed in). An
// out-of-range codex reviewer is the only fail-loud (mismatch) case; an
// unprobeable CLI ("unknown") proceeds but is degraded=true so the caller can
// WARN; in-range, no-declared-range, and a non-probing reviewer (empty probed
// version) proceed quietly (neither mismatch nor degraded).
func TestReviewerAgentVersionMismatch(t *testing.T) {
	const rng = ">=0.30 <0.31"
	cases := []struct {
		name         string
		inv          reviewerInvocation
		probed       string
		wantMismatch bool
		wantDegraded bool
	}{
		{
			name:         "in range proceeds quietly",
			inv:          reviewerInvocation{provider: "codex", agentVersion: rng},
			probed:       "0.30.5 (codex-cli)",
			wantMismatch: false,
			wantDegraded: false,
		},
		{
			name:         "out of range fails loudly",
			inv:          reviewerInvocation{provider: "codex", agentVersion: rng},
			probed:       "0.140.0 (codex-cli)",
			wantMismatch: true,
			wantDegraded: false,
		},
		{
			name:         "unprobeable degrades with warning",
			inv:          reviewerInvocation{provider: "codex", agentVersion: rng},
			probed:       "unknown",
			wantMismatch: false,
			wantDegraded: true,
		},
		{
			name:         "no declared range",
			inv:          reviewerInvocation{provider: "codex", agentVersion: ""},
			probed:       "0.140.0 (codex-cli)",
			wantMismatch: false,
			wantDegraded: false,
		},
		{
			name:         "non-probing reviewer ignored (empty probed version)",
			inv:          reviewerInvocation{provider: "anthropic", agentVersion: rng},
			probed:       "",
			wantMismatch: false,
			wantDegraded: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mismatch, degraded, reason := reviewerAgentVersionMismatch(tc.inv, tc.probed)
			if mismatch != tc.wantMismatch {
				t.Fatalf("mismatch = %v, want %v (reason=%q)", mismatch, tc.wantMismatch, reason)
			}
			if degraded != tc.wantDegraded {
				t.Fatalf("degraded = %v, want %v (reason=%q)", degraded, tc.wantDegraded, reason)
			}
			switch {
			case mismatch:
				if !strings.Contains(reason, rng) || !strings.Contains(reason, "0.140.0") {
					t.Errorf("reason %q must name both the declared range and the probed version", reason)
				}
			case degraded:
				// The degrade diagnosis must name the range and the unprobeable
				// version so the WARN is actionable, not a bare "proceeding".
				if !strings.Contains(reason, rng) || !strings.Contains(reason, "unknown") {
					t.Errorf("degraded reason %q must name the declared range and the unprobeable version", reason)
				}
			default:
				if reason != "" {
					t.Errorf("reason = %q, want empty when the guard proceeds quietly", reason)
				}
			}
		})
	}
}

// TestPlanReviewLoop_AgentVersionMismatchBlocksDispatch asserts the fail-loud
// path (#1743): an out-of-range codex reviewer is NEVER dispatched, a terminal
// plan_review_failed entry naming the range+version is emitted, and the loop
// returns hasRejection=true so the gating caller blocks stage advancement.
func TestPlanReviewLoop_AgentVersionMismatchBlocksDispatch(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &probingReviewer{version: "0.140.0 (codex-cli)", model: "gpt-5-codex"}
	inv := reviewerInvocation{reviewer: rev, provider: "codex", specModel: "gpt-5-codex", agentVersion: ">=0.30 <0.31"}

	hasRejection := s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{inv}, planreview.AuthorityGating, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	if !hasRejection {
		t.Error("hasRejection = false, want true (an out-of-range codex reviewer blocks under gating)")
	}
	if rev.reviewed {
		t.Error("the out-of-range reviewer must NOT be dispatched")
	}
	failed := au.entriesByCategory("plan_review_failed")
	if len(failed) != 1 {
		t.Fatalf("plan_review_failed entries = %d, want 1", len(failed))
	}
	var payload planreview.ReviewFailedPayload
	if err := json.Unmarshal(failed[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal plan_review_failed payload: %v", err)
	}
	if !strings.Contains(payload.Reason, ">=0.30 <0.31") || !strings.Contains(payload.Reason, "0.140.0") {
		t.Errorf("plan_review_failed reason = %q, want it to name the range and probed version", payload.Reason)
	}
	if n := len(au.entriesByCategory("plan_reviewed")); n != 0 {
		t.Fatalf("plan_reviewed entries = %d, want 0 (the reviewer was skipped)", n)
	}
}

// TestPlanReviewLoop_AgentVersionInRangeDispatches asserts an in-range codex
// reviewer proceeds normally: Review runs, a plan_reviewed entry lands, and no
// plan_review_failed / rejection is produced by the guard.
func TestPlanReviewLoop_AgentVersionInRangeDispatches(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &probingReviewer{version: "0.30.5 (codex-cli)", verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "gpt-5-codex"}
	inv := reviewerInvocation{reviewer: rev, provider: "codex", specModel: "gpt-5-codex", agentVersion: ">=0.30 <0.31"}

	hasRejection := s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{inv}, planreview.AuthorityGating, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	if hasRejection {
		t.Error("hasRejection = true, want false (an in-range approve must not block)")
	}
	if !rev.reviewed {
		t.Error("the in-range reviewer must be dispatched")
	}
	if n := len(au.entriesByCategory("plan_reviewed")); n != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", n)
	}
	if n := len(au.entriesByCategory("plan_review_failed")); n != 0 {
		t.Fatalf("plan_review_failed entries = %d, want 0", n)
	}
}

// TestPlanReviewLoop_FiresPageClassHook is one of the four
// binding-condition-#2 site assertions (#1786): the plan-review loop invokes
// the pings-only immediate hook at its append site so a plan-review reject
// pages the operator within the review flow rather than at the next transition.
func TestPlanReviewLoop_FiresPageClassHook(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	rec := &pageClassRecorder{}
	s.issueNotifier = rec
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "gpt-5.5",
	}
	s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	if !rec.pagedRun(runID) {
		t.Errorf("plan-review site did not invoke the page-class hook; paged=%v", rec.pageClass)
	}
}

// TestPlanReviewLoop_ApproveSkipsPageClassHook proves the #1786 gating
// condition, not merely call-site invocation: an all-approve loop appends no
// plan_reviewed reject (no page-class event), so it must NOT invoke the
// immediate hook — which, evaluating the full audit history, would otherwise
// flush an older unpinged page-class event at this unrelated moment.
func TestPlanReviewLoop_ApproveSkipsPageClassHook(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	rec := &pageClassRecorder{}
	s.issueNotifier = rec
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5.5",
	}
	s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	if rec.pagedRun(runID) {
		t.Errorf("plan-review site fired the page-class hook on an all-approve loop; paged=%v", rec.pageClass)
	}
}

// TestPlanReviewLoop_AgentVersionUnprobeableDegrades asserts the degrade path:
// a codex reviewer whose CLI version is unprobeable ("unknown") is dispatched
// anyway — the guard never blocks a review on an uncomparable version — but the
// degrade is OBSERVABLE: a WARN naming the provider, range, and reason is
// emitted so an operator can see the compatibility guard was disabled (#1743).
func TestPlanReviewLoop_AgentVersionUnprobeableDegrades(t *testing.T) {
	au := newSeqAuditFake()
	var logBuf bytes.Buffer
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	runID, stageID := uuid.New(), uuid.New()

	rev := &probingReviewer{version: "unknown", verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "gpt-5-codex"}
	inv := reviewerInvocation{reviewer: rev, provider: "codex", specModel: "gpt-5-codex", agentVersion: ">=0.30 <0.31"}

	hasRejection := s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{inv}, planreview.AuthorityGating, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	if hasRejection {
		t.Error("hasRejection = true, want false (an unprobeable CLI must degrade to proceed, never block)")
	}
	if !rev.reviewed {
		t.Error("the reviewer must be dispatched when its version is unprobeable")
	}
	if n := len(au.entriesByCategory("plan_review_failed")); n != 0 {
		t.Fatalf("plan_review_failed entries = %d, want 0 (unprobeable degrades, no loud failure)", n)
	}
	if n := len(au.entriesByCategory("plan_reviewed")); n != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", n)
	}
	// The degrade must not be silent: a WARN naming the guard, provider, and
	// declared range is emitted so the disabled compatibility check is visible.
	logs := logBuf.String()
	if !strings.Contains(logs, "compatibility guard not enforced") {
		t.Errorf("expected a WARN that the compatibility guard was not enforced; logs:\n%s", logs)
	}
	if !strings.Contains(logs, `"level":"WARN"`) {
		t.Errorf("expected the degrade log at WARN level; logs:\n%s", logs)
	}
	if !strings.Contains(logs, "codex") || !strings.Contains(logs, ">=0.30 <0.31") {
		t.Errorf("expected the WARN to name the provider and declared range; logs:\n%s", logs)
	}
}

// TestPlanReviewLoop_StampsReviewerProvenance asserts the #1768 happy path: a
// codex-capable reviewer's probed CLI version AND binary path are resolved once
// via resolveReviewerProvenance and stamped end-to-end onto the emitted
// plan_reviewed audit payload (binding approval condition: BOTH fields, not just
// reviewer_version).
func TestPlanReviewLoop_StampsReviewerProvenance(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &probingReviewer{
		version: "0.30.5 (codex-cli)",
		binary:  "/opt/codex-override",
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5-codex",
	}
	// No agent_version range declared, so the compatibility guard does not
	// apply — provenance is still probed and stamped regardless.
	inv := reviewerInvocation{reviewer: rev, provider: "codex", specModel: "gpt-5-codex"}

	s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{inv}, planreview.AuthorityAdvisory, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	reviewed := au.entriesByCategory("plan_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", len(reviewed))
	}
	var p planreview.PlanReviewedPayload
	if err := json.Unmarshal(reviewed[0].Payload, &p); err != nil {
		t.Fatalf("unmarshal plan_reviewed payload: %v", err)
	}
	if p.ReviewerVersion != "0.30.5 (codex-cli)" {
		t.Errorf("ReviewerVersion = %q, want %q", p.ReviewerVersion, "0.30.5 (codex-cli)")
	}
	if p.ReviewerBinary != "/opt/codex-override" {
		t.Errorf("ReviewerBinary = %q, want %q", p.ReviewerBinary, "/opt/codex-override")
	}
}

// TestPlanReviewLoop_ProvenanceUnknownVersionDegrades asserts a codex reviewer
// whose CLI version is "unknown" still records a terminal plan_reviewed entry
// (NOT plan_review_failed) carrying reviewer_version=="unknown" — the
// provenance probe degrades without failing the review (#1768).
func TestPlanReviewLoop_ProvenanceUnknownVersionDegrades(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &probingReviewer{
		version: "unknown",
		binary:  "codex",
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5-codex",
	}
	inv := reviewerInvocation{reviewer: rev, provider: "codex", specModel: "gpt-5-codex"}

	s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{inv}, planreview.AuthorityAdvisory, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	if n := len(au.entriesByCategory("plan_review_failed")); n != 0 {
		t.Fatalf("plan_review_failed entries = %d, want 0 (an unknown version degrades, never fails)", n)
	}
	reviewed := au.entriesByCategory("plan_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", len(reviewed))
	}
	var p planreview.PlanReviewedPayload
	if err := json.Unmarshal(reviewed[0].Payload, &p); err != nil {
		t.Fatalf("unmarshal plan_reviewed payload: %v", err)
	}
	if p.ReviewerVersion != "unknown" {
		t.Errorf("ReviewerVersion = %q, want %q", p.ReviewerVersion, "unknown")
	}
	if p.ReviewerBinary != "codex" {
		t.Errorf("ReviewerBinary = %q, want %q", p.ReviewerBinary, "codex")
	}
}

// TestPlanReviewLoop_NonProbingReviewerOmitsProvenance asserts the both-fields
// omit path (binding approval condition): a reviewer that implements neither the
// versionProber nor the binaryReporter capability (the anthropic/claudecode
// analog) leaves BOTH reviewer_version and reviewer_binary empty, and the
// emitted plan_reviewed payload omits both keys (omitempty byte-compat).
func TestPlanReviewLoop_NonProbingReviewerOmitsProvenance(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev, provider: "anthropic"}},
		planreview.AuthorityAdvisory, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	reviewed := au.entriesByCategory("plan_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", len(reviewed))
	}
	if strings.Contains(string(reviewed[0].Payload), "reviewer_version") {
		t.Errorf("non-probing reviewer payload must omit reviewer_version: %s", reviewed[0].Payload)
	}
	if strings.Contains(string(reviewed[0].Payload), "reviewer_binary") {
		t.Errorf("non-probing reviewer payload must omit reviewer_binary: %s", reviewed[0].Payload)
	}
	var p planreview.PlanReviewedPayload
	if err := json.Unmarshal(reviewed[0].Payload, &p); err != nil {
		t.Fatalf("unmarshal plan_reviewed payload: %v", err)
	}
	if p.ReviewerVersion != "" || p.ReviewerBinary != "" {
		t.Errorf("ReviewerVersion=%q ReviewerBinary=%q, want both empty for a non-probing reviewer", p.ReviewerVersion, p.ReviewerBinary)
	}
}

// blockingPlanReviewer blocks each Review call until release is closed,
// so async-dispatch tests can assert ordering deterministically without
// sleeps. started carries a value the first time Review is entered, so a
// test can wait until the reviewer goroutine is actually in-flight before
// cancelling a context or asserting on the upload response.
//
// Review returns ctx.Err() when the context is cancelled — modelling a
// real reviewer adapter whose exec.CommandContext kills `claude` on
// cancellation. That makes it a load-bearing probe for the #584
// context-detach guarantee: if the detached goroutine were handed the
// request context instead of context.WithoutCancel'd one, a parent cancel
// would surface here as an error and no audit entry would land.
type blockingPlanReviewer struct {
	release chan struct{}
	started chan struct{}
	mu      sync.Mutex
	calls   int
	verdict *planreview.ReviewVerdict
	model   string
}

func newBlockingPlanReviewer(v *planreview.ReviewVerdict, model string) *blockingPlanReviewer {
	return &blockingPlanReviewer{
		release: make(chan struct{}),
		started: make(chan struct{}, 1),
		verdict: v,
		model:   model,
	}
}

func (b *blockingPlanReviewer) Review(ctx context.Context, _ string) (*planreview.ReviewVerdict, string, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	return b.verdict, b.model, nil
}

// reviewers YAML fragments for plan stage specs. These are complete
// minimal workflow specs accepted by spec.ParseBytes.
var (
	specGatingReviewers = []byte(`version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 0
        produces:
          - artifact: plan
            schema: standard_v1
`)

	specAdvisoryReviewers = []byte(`version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 1
        produces:
          - artifact: plan
            schema: standard_v1
`)

	specNoReviewers = []byte(`version: "0.3"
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
`)

	// specGatingReviewersWithConstraints adds an implement stage with path
	// constraints to the gating-reviewers shape, so the plan-gate scope
	// pre-check produces a result the #963 gate-evidence threading test can
	// observe in the review prompt.
	specGatingReviewersWithConstraints = []byte(`version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 0
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - max_files_changed: 3
          - forbidden_paths:
              - ".github/workflows/**"
`)

	// specGatingReviewersWithAcceptance adds an acceptance stage to the
	// gating-reviewers shape (v1.1, the acceptance surface), so the plan-gate
	// acceptance pre-check produces a result the #1533 gate-evidence threading
	// test can observe in the review prompt.
	specGatingReviewersWithAcceptance = []byte(`version: "1.1"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 0
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
      - id: acceptance
        type: acceptance
        executor:
          agent: claude-code
`)
)

// newPlanServerWithReviewer builds a plan server that also wires a
// PlanReviewer, run data (for GetRun), and a workflow spec on the run.
func newPlanServerWithReviewer(t *testing.T, runID, stageID uuid.UUID, reviewer PlanReviewer, workflowSpec []byte) (*Server, *signingFake, *fakeArtifactRepo, *auditFake, *promptRunRepo) {
	t.Helper()
	sf := newSigningFake()
	ar := newFakeArtifactRepo()
	au := newAuditFake()
	rr := newPromptRunRepo()
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID}
	rr.getRuns[runID] = &run.Run{
		ID:           runID,
		Repo:         "kuhlman-labs/example",
		WorkflowID:   "feature_change",
		WorkflowSpec: workflowSpec,
	}
	s := New(Config{
		Addr:          "127.0.0.1:0",
		SigningRepo:   sf,
		ArtifactRepo:  ar,
		AuditRepo:     au,
		RunRepo:       rr,
		PlanReviewers: singleReviewerSet{reviewer},
	})
	return s, sf, ar, au, rr
}

// validPlanBytes returns a minimal standard_v1 plan that satisfies
// the schema. The same fixture is used across happy / idempotency
// tests so the content_hash matches.
func validPlanBytes(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(planfixture.Valid())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// newPlanServer wires SigningRepo + ArtifactRepo + AuditRepo + RunRepo
// for the plan handler. Stages are seeded into the repo so GetStage
// returns the right RunID.
func newPlanServer(t *testing.T, runID, stageID uuid.UUID) (*Server, *signingFake, *fakeArtifactRepo, *auditFake, *promptRunRepo) {
	t.Helper()
	sf := newSigningFake()
	ar := newFakeArtifactRepo()
	au := newAuditFake()
	rr := newPromptRunRepo()
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  sf,
		ArtifactRepo: ar,
		AuditRepo:    au,
		RunRepo:      rr,
	})
	return s, sf, ar, au, rr
}

// shipPlanRequest builds a POST /v0/runs/{run_id}/plan request signed
// by `priv`. Returns the recorded response.
func shipPlanRequest(t *testing.T, s *Server, runID, stageID uuid.UUID, priv ed25519.PrivateKey, body []byte, sigOverride string) *httptest.ResponseRecorder {
	t.Helper()
	url := fmt.Sprintf("/v0/runs/%s/plan?stage_id=%s", runID, stageID)
	req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if sigOverride != "" {
		req.Header.Set("X-Fishhawk-Signature", sigOverride)
	} else if priv != nil {
		sig := ed25519.Sign(priv, signing.ComputeMessage(body))
		req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(sig))
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// shipPlanRequestWithReach is shipPlanRequest with the advisory
// X-Fishhawk-Plan-Reachability header attached (#2056). The header rides
// alongside the signed body (it is not covered by the signature).
func shipPlanRequestWithReach(t *testing.T, s *Server, runID, stageID uuid.UUID, priv ed25519.PrivateKey, body []byte, reachHeader string) *httptest.ResponseRecorder {
	t.Helper()
	url := fmt.Sprintf("/v0/runs/%s/plan?stage_id=%s", runID, stageID)
	req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	sig := ed25519.Sign(priv, signing.ComputeMessage(body))
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(sig))
	if reachHeader != "" {
		req.Header.Set(reachabilityHeader, reachHeader)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// countPlanAudit counts appended audit entries of the given category.
func countPlanAudit(appended []audit.ChainAppendParams, category string) int {
	n := 0
	for _, e := range appended {
		if e.Category == category {
			n++
		}
	}
	return n
}

// TestShipPlan_Reachability_HeaderRecorded is the handleShipPlan decode-path
// test: a valid plan carrying the reachability header records a
// plan_reachability_sweep advisory entry alongside plan_generated, and the
// upload succeeds (201).
func TestShipPlan_Reachability_HeaderRecorded(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)
	reach := `{"available":true,"phases":[{"index":0,"title":"expand","declared_count":2,"derived_count":3}],` +
		`"violations":[{"kind":"construction_site","symbol":"Widget","def_file":"a.go","def_phase":0,"use_file":"b.go","use_phase":1}]}`

	w := shipPlanRequestWithReach(t, s, runID, stageID, priv, body, reach)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := countPlanAudit(au.appended, reachabilitySweepAuditKind); got != 1 {
		t.Errorf("plan_reachability_sweep entries = %d, want 1", got)
	}
	if got := countPlanAudit(au.appended, "plan_generated"); got != 1 {
		t.Errorf("plan_generated entries = %d, want 1", got)
	}
}

// TestShipPlan_Reachability_AbsentHeader_NoEntry asserts a plan upload with no
// reachability header records no plan_reachability_sweep entry — the non-split
// happy path is unaffected.
func TestShipPlan_Reachability_AbsentHeader_NoEntry(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := countPlanAudit(au.appended, reachabilitySweepAuditKind); got != 0 {
		t.Errorf("plan_reachability_sweep entries = %d, want 0", got)
	}
}

// TestShipPlan_Reachability_MalformedHeader_Skipped asserts a malformed
// reachability header is logged and skipped — the plan upload still succeeds and
// records no sweep entry (fail-open, never blocks the stage).
func TestShipPlan_Reachability_MalformedHeader_Skipped(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequestWithReach(t, s, runID, stageID, priv, validPlanBytes(t), "not json")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (malformed advisory must not fail the upload):\n%s", w.Code, w.Body.String())
	}
	if got := countPlanAudit(au.appended, reachabilitySweepAuditKind); got != 0 {
		t.Errorf("plan_reachability_sweep entries = %d, want 0 on malformed header", got)
	}
}

func TestShipPlan_HappyPath(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, au, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var resp planResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.SchemaVersion != "standard_v1" {
		t.Errorf("schema_version = %q", resp.SchemaVersion)
	}
	if resp.StageID != stageID {
		t.Errorf("stage_id = %s, want %s", resp.StageID, stageID)
	}
	if resp.Idempotent {
		t.Error("first upload should not be marked idempotent")
	}

	// One artifact row.
	if len(ar.all) != 1 {
		t.Errorf("artifacts = %d, want 1", len(ar.all))
	}

	// One audit entry, category plan_generated.
	if len(au.appended) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(au.appended))
	}
	if got := au.appended[0].Category; got != "plan_generated" {
		t.Errorf("audit category = %q, want plan_generated", got)
	}
}

func TestShipPlan_Idempotent_SecondUploadReturnsExisting(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, au, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	// First upload.
	w1 := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w1.Code != http.StatusCreated {
		t.Fatalf("first upload status = %d", w1.Code)
	}

	// Second upload of identical bytes.
	w2 := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w2.Code != http.StatusOK {
		t.Fatalf("second upload status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var resp planResponse
	_ = json.NewDecoder(w2.Body).Decode(&resp)
	if !resp.Idempotent {
		t.Error("second upload should be marked idempotent=true")
	}
	if len(ar.all) != 1 {
		t.Errorf("artifacts = %d, want 1 (no duplicate row)", len(ar.all))
	}
	// No second audit entry — plan_generated fires once per artifact.
	if len(au.appended) != 1 {
		t.Errorf("audit entries = %d, want 1 (no second plan_generated)", len(au.appended))
	}
}

func TestShipPlan_CoercibleSchemaError_Returns201(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, au, rr := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	// Build a plan where generated_by is a bare string (coercible schema error).
	m := planfixture.Valid()
	m["generated_by"] = "my-agent"
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (coercion should succeed):\n%s", w.Code, w.Body.String())
	}

	// Coerced plan should still produce an artifact row.
	if len(ar.all) != 1 {
		t.Errorf("artifacts = %d, want 1", len(ar.all))
	}

	// Two audit entries: plan_coerced then plan_generated.
	if len(au.appended) != 2 {
		t.Fatalf("audit entries = %d, want 2 (plan_coerced + plan_generated)", len(au.appended))
	}
	if got := au.appended[0].Category; got != "plan_coerced" {
		t.Errorf("audit[0].category = %q, want plan_coerced", got)
	}
	if got := au.appended[1].Category; got != "plan_generated" {
		t.Errorf("audit[1].category = %q, want plan_generated", got)
	}

	// Coerced plans must NOT transition to failed-B. (#603: the success
	// path now drives the plan stage's terminal advance, so a transition
	// to a terminal *success* state is expected — only failed is wrong.)
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("coerced plan should not transition the stage to failed; got %+v", call)
		}
	}
}

func TestShipPlan_NonCoercibleSchemaError_400(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, _, rr := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	// Build a plan where scope.files[0] is an integer — not coercible.
	m := planfixture.Valid()
	scope := m["scope"].(map[string]any)
	scope["files"] = []any{42}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 0 {
		t.Errorf("artifacts = %d, want 0 on non-coercible schema fail", len(ar.all))
	}

	// Non-coercible failures must still transition to failed-B.
	if len(rr.transitionStageCalls) != 1 {
		t.Fatalf("transitionStage calls = %d, want 1", len(rr.transitionStageCalls))
	}
	call := rr.transitionStageCalls[0]
	if call.Completion == nil || call.Completion.FailureCategory == nil ||
		*call.Completion.FailureCategory != run.FailureB {
		t.Errorf("FailureCategory = %v, want B", call.Completion.FailureCategory)
	}
}

func TestShipPlan_SchemaInvalid_400(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, _, rr := newPlanServer(t, runID, stageID)
	// #603: the trace handler no longer advances a plan stage past
	// running until a plan artifact exists, so at plan-ship time the
	// stage is in running. FailStage walks running → failed.
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID, State: run.StageStateRunning}
	priv, _ := sf.issue(t, runID)
	body := []byte(`{"plan_version":"standard_v1"}`) // missing required fields

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "plan_invalid") {
		t.Errorf("body missing plan_invalid code:\n%s", w.Body.String())
	}
	if len(ar.all) != 0 {
		t.Errorf("artifacts = %d, want 0 on schema fail", len(ar.all))
	}

	// #527 / #603: when the plan body fails standard_v1 validation, the
	// plan handler fails the stage as category-B (running → failed via
	// run.FailStage) so the run reflects the bad output rather than
	// stranding at awaiting_approval with no valid plan. The orchestrator
	// advance that walks the run to terminal failed is asserted in
	// TestPlanStage_TraceThenInvalidPlan_EndsFailed (this server wires no
	// orchestrator, so advanceAfterFailure is a no-op here).
	if len(rr.transitionStageCalls) != 1 {
		t.Fatalf("transitionStage calls = %d, want 1:\n%+v",
			len(rr.transitionStageCalls), rr.transitionStageCalls)
	}
	call := rr.transitionStageCalls[0]
	if call.StageID != stageID {
		t.Errorf("transitioned stage = %s, want %s", call.StageID, stageID)
	}
	if call.To != run.StageStateFailed {
		t.Errorf("transition.To = %q, want failed", call.To)
	}
	if call.Completion == nil {
		t.Fatal("transition.Completion is nil; failed transitions require StageCompletion")
	}
	if call.Completion.FailureCategory == nil || *call.Completion.FailureCategory != run.FailureB {
		t.Errorf("FailureCategory = %v, want B", call.Completion.FailureCategory)
	}
	if call.Completion.FailureReason == nil || !strings.HasPrefix(*call.Completion.FailureReason, "plan_invalid:") {
		t.Errorf("FailureReason = %v, want prefix 'plan_invalid:'", call.Completion.FailureReason)
	}
}

func TestShipPlan_SignatureMissing_401(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, _, _, _, _ := newPlanServer(t, runID, stageID)
	body := validPlanBytes(t)

	url := fmt.Sprintf("/v0/runs/%s/plan?stage_id=%s", runID, stageID)
	req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestShipPlan_SignatureInvalid_401(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, _, _ := newPlanServer(t, runID, stageID)
	sf.issue(t, runID) // server has the key, we sign with a different one
	body := validPlanBytes(t)

	// Sign with a wrong key.
	_, otherPriv, _ := ed25519.GenerateKey(nil)
	w := shipPlanRequest(t, s, runID, stageID, otherPriv, body, "")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401:\n%s", w.Code, w.Body.String())
	}
}

func TestShipPlan_StageMismatch_400(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, _, rr := newPlanServer(t, runID, stageID)

	// Re-seed the stage so it points at a *different* run.
	otherRun := uuid.New()
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: otherRun}
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 (stage doesn't belong to run)", w.Code)
	}
}

func TestShipPlan_StageNotFound_404(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, _, rr := newPlanServer(t, runID, stageID)
	delete(rr.getStages, stageID)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404:\n%s", w.Code, w.Body.String())
	}
}

func TestShipPlan_BodyTooLarge_413(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, _, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	// 257KB body — exceeds the 256KB cap, can't be valid JSON of
	// course but we expect the size check to fail before the
	// signature is verified anyway.
	body := bytes.Repeat([]byte("x"), maxPlanBundleBytes+1)
	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
}

func TestShipPlan_Unconfigured_503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	url := fmt.Sprintf("/v0/runs/%s/plan?stage_id=%s", uuid.New(), uuid.New())
	req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader([]byte(`{}`)))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// --- Plan-review integration tests (ADR-027 Sub-plan D) ---

// TestShipPlan_ReviewAgents_Gating_NilReviewer_SkippedAudit confirms
// that when the spec requests agent-gated review (agent>0, human==0)
// but PlanReviewer is nil, the plan-upload path writes a
// plan_review_skipped audit entry (rather than silently skipping) and
// the upload still returns 201. The hard create-time block for gating
// mode lives at handleCreateRun (covered separately); the upload path
// only audits the degradation (#574).
func TestShipPlan_ReviewAgents_Gating_NilReviewer_SkippedAudit(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	// PlanReviewer is nil but spec requests gating agent review.
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, nil, specGatingReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// No plan_reviewed entry (no reviewer ran) but a plan_review_skipped
	// entry recording the gating degradation.
	var skipped []planreview.ReviewSkippedPayload
	for _, e := range au.appended {
		if e.Category == "plan_reviewed" {
			t.Errorf("unexpected plan_reviewed audit entry when PlanReviewer is nil")
		}
		if e.Category == "plan_review_started" {
			t.Errorf("unexpected plan_review_started audit entry when PlanReviewer is nil (#600: skipped branch must not emit the started proxy)")
		}
		if e.Category != "plan_review_skipped" {
			continue
		}
		var p planreview.ReviewSkippedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode plan_review_skipped payload: %v", err)
		}
		skipped = append(skipped, p)
	}
	if len(skipped) != 1 {
		t.Fatalf("plan_review_skipped entries = %d, want 1", len(skipped))
	}
	got := skipped[0]
	if got.Reason != "reviewer_not_configured" {
		t.Errorf("reason = %q, want reviewer_not_configured", got.Reason)
	}
	if got.ConfiguredAgents != 1 {
		t.Errorf("configured_agents = %d, want 1", got.ConfiguredAgents)
	}
	if got.Authority != planreview.AuthorityGating {
		t.Errorf("authority = %q, want gating", got.Authority)
	}

	// Skip does not fail the stage — no failed-B transition.
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("nil-reviewer skip should not transition the stage to failed-B")
		}
	}
}

// TestShipPlan_ReviewAgents_Advisory_NilReviewer_SkippedAudit confirms
// that in advisory mode (agent>0, human>0) with PlanReviewer nil, a
// plan_review_skipped entry is written and the stage is not failed —
// the human gate remains authoritative (#574).
func TestShipPlan_ReviewAgents_Advisory_NilReviewer_SkippedAudit(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, nil, specAdvisoryReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var skipped []planreview.ReviewSkippedPayload
	for _, e := range au.appended {
		if e.Category != "plan_review_skipped" {
			continue
		}
		var p planreview.ReviewSkippedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode plan_review_skipped payload: %v", err)
		}
		skipped = append(skipped, p)
	}
	if len(skipped) != 1 {
		t.Fatalf("plan_review_skipped entries = %d, want 1", len(skipped))
	}
	if skipped[0].Authority != planreview.AuthorityAdvisory {
		t.Errorf("authority = %q, want advisory", skipped[0].Authority)
	}
	if skipped[0].Reason != "reviewer_not_configured" {
		t.Errorf("reason = %q, want reviewer_not_configured", skipped[0].Reason)
	}

	// Advisory skip: stage must NOT be failed; the human gate decides.
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("advisory nil-reviewer skip should not transition the stage to failed-B")
		}
	}
}

// TestShipPlan_ReviewAgents_Gateless_NoReviewersInSpec confirms that
// when the spec has no reviewers (agent==0), no plan_reviewed entries
// are written even when PlanReviewer is configured.
func TestShipPlan_ReviewAgents_Gateless_NoReviewersInSpec(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specNoReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// Reviewer must not have been called.
	reviewer.mu.Lock()
	callCount := len(reviewer.calls)
	reviewer.mu.Unlock()
	if callCount != 0 {
		t.Errorf("reviewer called %d times, want 0 (no reviewers in spec)", callCount)
	}
	for _, e := range au.appended {
		if e.Category == "plan_reviewed" {
			t.Errorf("unexpected plan_reviewed audit entry when spec has agent=0")
		}
		if e.Category == "plan_review_started" {
			t.Errorf("unexpected plan_review_started audit entry when spec has agent=0 (#600: none branch must not emit the started proxy)")
		}
	}
}

// TestShipPlan_ReviewAgents_Advisory_RecordsVerdictDoesNotBlock verifies
// that in advisory mode (agent>0 && human>0) a reject verdict is recorded
// in the audit log but does NOT transition the stage to failed-B.
func TestShipPlan_ReviewAgents_Advisory_RecordsVerdictDoesNotBlock(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict: planreview.VerdictReject,
			Concerns: []planreview.Concern{
				{Severity: planreview.SeverityHigh, Category: "scope", Note: "missing files"},
			},
		},
		// Different model from planfixture.Valid() "claude-opus-4-7" so
		// self-review WARN doesn't fire in this advisory-mode test.
		model: "claude-sonnet-4-6",
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specAdvisoryReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	// Advisory review runs detached (#584); drain it before asserting on
	// the audit entry it writes.
	s.waitBackgroundReviews()

	// plan_reviewed audit entry must exist.
	var reviewedEntries []planreview.PlanReviewedPayload
	for _, e := range au.appended {
		if e.Category != "plan_reviewed" {
			continue
		}
		var p planreview.PlanReviewedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode plan_reviewed payload: %v", err)
		}
		reviewedEntries = append(reviewedEntries, p)
	}
	if len(reviewedEntries) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", len(reviewedEntries))
	}
	got := reviewedEntries[0]
	if got.Verdict != planreview.VerdictReject {
		t.Errorf("verdict = %q, want reject", got.Verdict)
	}
	if got.ReviewerKind != "agent" {
		t.Errorf("reviewer_kind = %q, want agent", got.ReviewerKind)
	}
	if got.Authority != planreview.AuthorityAdvisory {
		t.Errorf("authority = %q, want advisory", got.Authority)
	}

	// Advisory mode: stage must NOT be transitioned to failed-B.
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("advisory: stage should not be transitioned to failed-B on reject")
		}
	}
}

// TestShipPlan_ReviewAgents_IssueCommentsReachReviewPrompt is the #622
// cross-boundary check: a comment cached on the run's IssueContext must
// flow through the server's plan-review trigger mapping into the rendered
// plan-review prompt. This crosses the persistence(IssueContext) -> server
// trigger mapping -> prompt render seam that the per-layer prompt-package
// tests cannot exercise (the bug fixed here was precisely a missing mapping
// at that seam, cf. #618).
func TestShipPlan_ReviewAgents_IssueCommentsReachReviewPrompt(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, _, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specAdvisoryReviewers)
	// Seed the cached issue context with a comment that refines the body.
	rr.getRuns[runID].IssueContext = &run.IssueContext{
		Title:  "Add a foo flag",
		Body:   "We need a --foo flag that defaults to off.",
		Number: 622,
		Comments: []run.IssueComment{
			{Author: "carol", Body: "Correction: --foo must default to ON.", CreatedAt: "2026-05-02T00:00:00Z"},
		},
	}
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	// Advisory review runs detached (#584); drain it before inspecting the
	// captured prompt.
	s.waitBackgroundReviews()

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	if !strings.Contains(got, "Correction: --foo must default to ON.") {
		t.Errorf("plan-review prompt missing the cached issue comment body — mapping seam broken:\n%s", got)
	}
	if !strings.Contains(got, "### Issue comments") {
		t.Errorf("plan-review prompt missing the issue-comments section:\n%s", got)
	}
}

// TestShipPlan_ReviewAgents_GateEvidenceReachesReviewPrompt is the #963
// seam check for the plan loop: the scope-precheck and surface-sweep
// results handleShipPlan computes synchronously must flow through
// runPlanReviews' trigger mapping into the rendered plan-review prompt.
// This crosses the gate-evaluation → server trigger mapping → prompt
// render seam the per-layer prompt-package tests cannot exercise.
func TestShipPlan_ReviewAgents_GateEvidenceReachesReviewPrompt(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, _, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	priv, _ := sf.issue(t, runID)
	// A scope that hits the implement stage's forbidden_paths constraint
	// AND a surface-sweep pattern (notifier.go without the surfaces doc).
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: ".github/workflows/ci.yml", Operation: plan.FileOpModify},
		{Path: "backend/internal/issuecomment/notifier.go", Operation: plan.FileOpModify},
	})

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	// Gating review (human: 0) runs synchronously, so the captured prompt
	// is available as soon as the upload returns.

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	wants := []string{
		"### Gate evidence (machine-verified — outranks text-level findings)",
		// Scope pre-check result: the forbidden_paths hit and the cap.
		"VIOLATION forbidden_paths",
		".github/workflows/ci.yml",
		"- max_files_changed cap: 3",
		// Surface-sweep result: notifier.go without the surfaces doc.
		"MISSING SIBLINGS",
		"docs/issue-comment-surfaces.md",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("plan-review prompt missing gate-evidence element %q — threading seam broken:\n%s", want, got)
		}
	}
}

// TestShipPlan_ReviewAgents_AcceptancePrecheckReachesReviewPrompt is the
// #1533 cross-boundary seam check: a plan shipped to an acceptance-stage
// workflow with a criteria defect (no blocking criterion, no out_of_scope)
// must (a) persist the plan_acceptance_precheck audit entry with the
// finding AND (b) render the SAME finding in the captured plan-review
// prompt's acceptance gate-evidence block — crossing the audit-persist ->
// planGateEvidence -> prompt-render consumer boundary the per-layer tests
// cannot exercise.
//
// Since E72.1 / #3325 it ALSO threads the two observable-surface facts across
// the same seam: a test-only verify_hint ships as a criterion_restates_test
// finding + restates_test_count in the persisted entry AND as an `ADVISORY
// criterion_restates_test` line with its HANDLING clause (never a `- FINDING`
// line) in the rendered prompt; and an acceptance_surface: none plan ships as
// acceptance_surface_none in the entry AND the `acceptance_surface: none`
// headline in the prompt.
func TestShipPlan_ReviewAgents_AcceptancePrecheckReachesReviewPrompt(t *testing.T) {
	shipAndCapture := func(t *testing.T, body []byte) (AcceptancePrecheckPayload, string) {
		t.Helper()
		runID, stageID := uuid.New(), uuid.New()
		reviewer := &fakePlanReviewer{
			verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
			model:   "claude-sonnet-4-6",
		}
		s, sf, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithAcceptance)
		priv, _ := sf.issue(t, runID)
		w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		// Gating review (human: 0) runs synchronously; the captured prompt is
		// ready as soon as the upload returns.
		entry := lastAcceptancePrecheckEntry(t, au)
		if entry.AcceptanceStageID != "acceptance" {
			t.Errorf("AcceptanceStageID = %q, want acceptance", entry.AcceptanceStageID)
		}
		reviewer.mu.Lock()
		defer reviewer.mu.Unlock()
		if len(reviewer.calls) != 1 {
			t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
		}
		return entry, reviewer.calls[0]
	}
	assertRendered := func(t *testing.T, got string, wants []string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("plan-review prompt missing acceptance gate-evidence element %q — threading seam broken:\n%s", want, got)
			}
		}
	}

	t.Run("no_blocking_criterion", func(t *testing.T) {
		// A schema-valid plan with NO acceptance_criteria and NO out_of_scope:
		// the pre-check flags no_blocking_criterion.
		entry, got := shipAndCapture(t, validPlanBytes(t))
		// (a) The audit entry persists the finding.
		if hasAcceptanceFinding(entry, acceptanceRuleNoBlockingCriterion) == nil {
			t.Fatalf("want a persisted no_blocking_criterion finding; got %+v", entry.Findings)
		}
		// (b) The SAME finding renders in the plan-review prompt.
		assertRendered(t, got, []string{
			"### Gate evidence (machine-verified — outranks text-level findings)",
			"Acceptance pre-check (verification.acceptance_criteria evaluated against the configured acceptance stage)",
			"FINDING no_blocking_criterion",
		})
	})

	t.Run("criterion_restates_test", func(t *testing.T) {
		// E72.1: one criterion whose verify_hint names ONLY a Go test.
		body := acceptancePlanBody(t, []map[string]any{
			testOnlyCriterion("c1", "the hook deletes the pending acceptance stage",
				"TestApprovePlan_AcceptanceSurfaceNone_OmitsAcceptanceStage passes"),
		}, nil)
		entry, got := shipAndCapture(t, body)
		// (a) Persisted: the finding and the headline count.
		if hasAcceptanceFinding(entry, acceptanceRuleCriterionRestatesTest) == nil {
			t.Fatalf("want a persisted criterion_restates_test finding; got %+v", entry.Findings)
		}
		if entry.RestatesTestCount != 1 {
			t.Errorf("persisted restates_test_count = %d, want 1", entry.RestatesTestCount)
		}
		// (b) Rendered: the ADVISORY line with its HANDLING clause, keyed on the
		// rule constant — and NOT a plain FINDING line for the same rule.
		assertRendered(t, got, []string{
			"- criteria whose verify_hint names only a Go test (criterion_restates_test): 1",
			"- ADVISORY criterion_restates_test (criterion: c1):",
			"HANDLING: acknowledge this in `free_form`. Do NOT record it as a concern",
		})
		if strings.Contains(got, "- FINDING criterion_restates_test") {
			t.Errorf("plan-review prompt renders criterion_restates_test as a plain FINDING line; want the ADVISORY line only:\n%s", got)
		}
	})

	t.Run("acceptance_surface_none", func(t *testing.T) {
		// E72.1: a zero-criteria plan declaring acceptance_surface: none.
		body := acceptancePlanBodyWithSurface(t, nil, []string{"a comment-only change has no observable surface"}, plan.AcceptanceSurfaceValueNone)
		entry, got := shipAndCapture(t, body)
		if !entry.AcceptanceSurfaceNone {
			t.Error("persisted acceptance_surface_none = false, want true")
		}
		assertRendered(t, got, []string{
			"- acceptance_surface: none — the plan declares no operator-observable surface, so the acceptance stage will be OMITTED at plan approval",
			"`acceptance_stage_omitted`",
		})
	})
}

// TestShipPlan_ReviewAgents_ScopeRegressionReachesReviewPrompt is the #1257
// handler-level seam check: when a REVISE pass (a prior plan_revised entry
// exists) ships a plan that DROPS a file the revision-base plan scoped,
// handleShipPlan captures the base BEFORE ArtifactRepo.Create, runs the
// scope-regression gate, and threads the dropped file into the plan-review
// prompt's gate-evidence section — proving base-capture-before-Create +
// planGateEvidence wiring end to end without a DB.
func TestShipPlan_ReviewAgents_ScopeRegressionReachesReviewPrompt(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, ar, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	priv, _ := sf.issue(t, runID)

	// The plan stage must be discoverable by loadApprovedPlanForRun's stage
	// walk (tryLoadPlanForRun → ListStagesForRun), typed plan.
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: stageID, RunID: runID, Type: run.StageTypePlan}},
	}

	// Seed the revision-base plan artifact (scope {a,b}) on the plan stage,
	// and a prior plan_revised entry so handleShipPlan treats this ship as a
	// revise pass and captures the base.
	baseBody := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/server/a.go", Operation: plan.FileOpModify},
		{Path: "backend/internal/server/b.go", Operation: plan.FileOpModify},
	})
	schema := "standard_v1"
	if _, err := ar.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &schema,
		Content:       baseBody,
		ContentHash:   "basehash",
	}); err != nil {
		t.Fatalf("seed base plan artifact: %v", err)
	}
	seedPlanRevised(au, runID, stageID)

	// Ship a NEW plan dropping b.go (scope {a}).
	newBody := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/server/a.go", Operation: plan.FileOpModify},
	})
	w := shipPlanRequest(t, s, runID, stageID, priv, newBody, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	wants := []string{
		"Scope regression (files dropped vs the revision base — HIGH severity):",
		"backend/internal/server/b.go",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("plan-review prompt missing scope-regression element %q — base-capture/wiring seam broken:\n%s", want, got)
		}
	}
}

// TestShipPlan_ReviewAgents_DeclaredRemovalAcknowledgedInReviewPrompt is the
// #5499 cross-layer seam: a REVISE pass that drops b.go AND declares it in
// scope_removals with a reason reaches the reviewer prompt as an ACKNOWLEDGED
// REMOVAL line carrying that reason — handler → audit payload →
// planGateEvidence → prompt.Build → reviewer call — and NOT as a HIGH-severity
// DROPPED FILES line. The fixture's ONLY drop is declared, so handing the
// reviewer every removed file (the pre-#5499 mapping) turns this RED.
func TestShipPlan_ReviewAgents_DeclaredRemovalAcknowledgedInReviewPrompt(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, ar, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	priv, _ := sf.issue(t, runID)
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{
		runID: {{ID: stageID, RunID: runID, Type: run.StageTypePlan}},
	}

	baseBody := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/server/a.go", Operation: plan.FileOpModify},
		{Path: "backend/internal/server/b.go", Operation: plan.FileOpModify},
	})
	schema := "standard_v1"
	if _, err := ar.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &schema,
		Content:       baseBody,
		ContentHash:   "basehash",
	}); err != nil {
		t.Fatalf("seed base plan artifact: %v", err)
	}
	seedPlanRevised(au, runID, stageID)

	// Ship a NEW plan dropping b.go and DECLARING the drop.
	const reason = "the R1 replacement obsoletes b.go"
	var m map[string]any
	if err := json.Unmarshal(scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/server/a.go", Operation: plan.FileOpModify},
	}), &m); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	m["scope_removals"] = []any{map[string]any{"path": "backend/internal/server/b.go", "reason": reason}}
	newBody, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if err := plan.Validate(newBody); err != nil {
		t.Fatalf("fixture plan does not validate: %v", err)
	}
	w := shipPlanRequest(t, s, runID, stageID, priv, newBody, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		"ACKNOWLEDGED REMOVAL: backend/internal/server/b.go",
		fmt.Sprintf("%q", reason),
		"plan-authored, unverified",
		"the scope-regression refusal and the revise-budget refund did not fire",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("plan-review prompt missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "DROPPED FILES") {
		t.Errorf("a declared drop must not reach the HIGH-severity block:\n%s", got)
	}
}

// TestShipPlan_ReviewAgents_BudgetEvidenceReachesReviewPrompt is the #994
// seam check: the resolved implement budget runPlanReviews computes via
// planBudgetEvidence must flow through the trigger mapping into the
// rendered plan-review prompt's Budget check block, citing the same
// number the approval gate enforces. The spec's implement stage declares
// no timeout and the workflow no policy, so the budget resolves to the
// 15m default with source "spec"; planfixture.Valid() predicts 20 → over.
func TestShipPlan_ReviewAgents_BudgetEvidenceReachesReviewPrompt(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, _, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	// Gating review (human: 0) runs synchronously, so the captured prompt
	// is available as soon as the upload returns.

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	wants := []string{
		"Budget check (plan prediction vs the resolved implement-stage budget the approval gate enforces):",
		"- resolved implement budget: 15 minutes (source: spec)",
		"- plan predicted_runtime_minutes: 20",
		"- verdict: over budget",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("plan-review prompt missing budget-evidence element %q — threading seam broken:\n%s", want, got)
		}
	}
}

// TestShipPlan_ReviewAgents_BudgetEvidenceDecomposedReachesReviewPrompt
// is the #1029 seam check: a decomposed over-budget plan must reach the
// dispatched reviewer prompt with the gate-accurate "gate satisfied
// without override" verdict — including the sub-plan count and per-slice
// minutes, so the reviewer sees the decomposition in the authoritative
// evidence line rather than rejecting on a phantom refusal.
// planfixture.Decomposed() predicts 20 over the 15m spec-default budget
// with two 10-minute sub-plans.
func TestShipPlan_ReviewAgents_BudgetEvidenceDecomposedReachesReviewPrompt(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, _, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	priv, _ := sf.issue(t, runID)
	body, err := json.Marshal(planfixture.Decomposed())
	if err != nil {
		t.Fatal(err)
	}

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	wants := []string{
		"Budget check (plan prediction vs the resolved implement-stage budget the approval gate enforces):",
		"- resolved implement budget: 15 minutes (source: spec)",
		"- plan predicted_runtime_minutes: 20",
		"- verdict: over budget, decomposed into 2 sub-plans (10/10 min, max 10 <= budget 15) — gate satisfied without override",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("plan-review prompt missing decomposed budget-evidence element %q — threading seam broken:\n%s", want, got)
		}
	}
	if strings.Contains(got, "will be refused") {
		t.Errorf("dispatched prompt claims refusal for a decomposed plan — phantom refusal (#1029):\n%s", got)
	}
}

// TestShipPlan_ReviewAgents_BudgetEvidenceSplitReachesReviewPrompt is the
// #5392 QQ5 seam check: planBudgetEvidence sets CarriesSplitProposal from the
// orchestrator's fan-out predicate (len(SplitProposal.Phases) > 0), so an
// over-budget split-only plan's dispatched reviewer prompt names
// --override-budget as the only remedy and never suggests a decomposition (the
// pairing the upload refuses). The control leg ships the within-cap
// planfixture.Valid() plan (same 20-minute prediction, no split_proposal; the
// four-file split fixture without its split would be over the 3-file cap and
// never reach review) and expects the pre-#5392 line, so the split line is
// keyed on the field and not on the budget arithmetic.
func TestShipPlan_ReviewAgents_BudgetEvidenceSplitReachesReviewPrompt(t *testing.T) {
	const splitLine = "- verdict: over budget (approval will be refused without --override-budget; this plan carries a split_proposal, so only --override-budget applies — a decomposition must NOT be added"
	const legacyLine = "- verdict: over budget (approval will be refused without decomposition or --override-budget)"
	for _, tc := range []struct {
		name            string
		split           bool
		want, wantNotIn string
	}{
		{"split-only plan", true, splitLine, legacyLine},
		{"no split_proposal (control)", false, legacyLine, splitLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			reviewer := &fakePlanReviewer{
				verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
				model:   "claude-sonnet-4-6",
			}
			s, sf, _, _, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
			priv, _ := sf.issue(t, runID)

			body := validPlanBytes(t)
			if tc.split {
				body = uploadExclusivityBody(t, false, true)
			}
			w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
			}
			reviewer.mu.Lock()
			defer reviewer.mu.Unlock()
			if len(reviewer.calls) != 1 {
				t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
			}
			got := reviewer.calls[0]
			if !strings.Contains(got, "- plan predicted_runtime_minutes: 20") || !strings.Contains(got, "- resolved implement budget: 15 minutes") {
				t.Fatalf("fixture is not over budget (20 > 15), so the verdict branch is not under test:\n%s", got)
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("plan-review prompt missing verdict %q — planBudgetEvidence does not carry the split_proposal (#5392 QQ5):\n%s", tc.want, got)
			}
			if strings.Contains(got, tc.wantNotIn) {
				t.Errorf("plan-review prompt carries the wrong verdict %q:\n%s", tc.wantNotIn, got)
			}
		})
	}
}

// TestPlanBudgetEvidence_CarriesSplitProposal pins the field's predicate on
// planBudgetEvidence directly: true only for a split_proposal with at least
// one phase (the orchestrator's fan-out predicate), false for a
// decomposition-only plan, a plan carrying neither, and an empty phases array.
func TestPlanBudgetEvidence_CarriesSplitProposal(t *testing.T) {
	phases := []plan.SplitPhase{{Title: "A"}, {Title: "B"}}
	for _, tc := range []struct {
		name string
		p    *plan.Plan
		want bool
	}{
		{"split-only", &plan.Plan{PredictedRuntimeMinutes: 20, SplitProposal: &plan.SplitProposal{Phases: phases}}, true},
		{"decomposition-only", &plan.Plan{PredictedRuntimeMinutes: 20, Decomposition: &plan.Decomposition{SubPlans: []plan.SubPlanSummary{{Title: "A"}}}}, false},
		{"neither", &plan.Plan{PredictedRuntimeMinutes: 20}, false},
		{"empty phases", &plan.Plan{PredictedRuntimeMinutes: 20, SplitProposal: &plan.SplitProposal{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, _, _ := newBudgetCheckServer(t, newFakeArtifactRepo())
			ev := s.planBudgetEvidence(context.Background(), rr.seedRun(), tc.p)
			if ev == nil {
				t.Fatal("planBudgetEvidence = nil, want evidence")
			}
			if ev.CarriesSplitProposal != tc.want {
				t.Errorf("CarriesSplitProposal = %v, want %v", ev.CarriesSplitProposal, tc.want)
			}
		})
	}
}

// TestShipPlan_ReviewAgents_GatingReject_StageFailedB verifies that in
// gating mode (agent>0 && human==0) a reject verdict transitions the
// stage to failed-B so trace-driven awaiting_approval is blocked.
func TestShipPlan_ReviewAgents_GatingReject_StageFailedB(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict:  planreview.VerdictReject,
			FreeForm: "plan is incomplete",
		},
		// Different model from planfixture.Valid() "claude-opus-4-7".
		model: "claude-sonnet-4-6",
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	// Upload still returns 201 — the plan artifact is stored.
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// plan_reviewed audit entry with gating authority.
	var sawReviewed bool
	for _, e := range au.appended {
		if e.Category != "plan_reviewed" {
			continue
		}
		sawReviewed = true
		var p planreview.PlanReviewedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode plan_reviewed payload: %v", err)
		}
		if p.Authority != planreview.AuthorityGating {
			t.Errorf("authority = %q, want gating", p.Authority)
		}
		if p.Verdict != planreview.VerdictReject {
			t.Errorf("verdict = %q, want reject", p.Verdict)
		}
	}
	if !sawReviewed {
		t.Error("no plan_reviewed audit entry found")
	}

	// Gating reject: stage must be transitioned to failed-B.
	var found bool
	for _, call := range rr.transitionStageCalls {
		if call.StageID != stageID || call.To != run.StageStateFailed {
			continue
		}
		found = true
		if call.Completion == nil || call.Completion.FailureCategory == nil ||
			*call.Completion.FailureCategory != run.FailureB {
			t.Errorf("FailureCategory = %v, want B", call.Completion.FailureCategory)
		}
		if call.Completion.FailureReason == nil ||
			!strings.Contains(*call.Completion.FailureReason, "plan_review_rejected") {
			t.Errorf("FailureReason = %v, want plan_review_rejected prefix", call.Completion.FailureReason)
		}
	}
	if !found {
		t.Error("gating reject: stage was not transitioned to failed-B")
	}
}

// TestShipPlan_ReviewAgents_GatingApprove_StageNotFailed verifies that
// in gating mode an approve verdict does NOT fail the stage.
func TestShipPlan_ReviewAgents_GatingApprove_StageNotFailed(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		// Different model from planfixture.Valid() "claude-opus-4-7".
		model: "claude-sonnet-4-6",
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// plan_reviewed audit entry exists.
	var sawReviewed bool
	for _, e := range au.appended {
		if e.Category == "plan_reviewed" {
			sawReviewed = true
		}
	}
	if !sawReviewed {
		t.Error("no plan_reviewed audit entry found on approve")
	}

	// No failed-B transition.
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("gating approve: stage should NOT be transitioned to failed-B")
		}
	}
}

// TestShipPlan_ReviewAgents_ReviewerError_EmitsPlanReviewFailed is the #664
// producer-contract test: a reviewer that errors (modelling a timeout — the
// adapter's context.WithTimeout cancellation surfaces as a Review error)
// must write exactly one terminal plan_review_failed audit entry carrying
// the error string as its reason, and zero plan_reviewed entries. It also
// pins that gating advance semantics are untouched (#574): an erroring
// gating reviewer does NOT transition the stage to failed-B (hasRejection
// stays false). The MCP review_test.go consumer test asserts the matching
// 'failed' status against this same category + payload.
func TestShipPlan_ReviewAgents_ReviewerError_EmitsPlanReviewFailed(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		// Model is irrelevant on the error path; the reviewer fails before
		// reporting a verdict. err models a timeout.
		err: fmt.Errorf("review timed out: context deadline exceeded"),
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	// Upload still returns 201 — the plan artifact is stored regardless of
	// reviewer health.
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// Exactly one plan_review_failed entry, carrying the error string.
	var failedEntries []planreview.ReviewFailedPayload
	for _, e := range au.appended {
		switch e.Category {
		case "plan_review_failed":
			var p planreview.ReviewFailedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("decode plan_review_failed payload: %v", err)
			}
			failedEntries = append(failedEntries, p)
		case "plan_reviewed":
			t.Errorf("unexpected plan_reviewed entry on the reviewer-error path")
		}
	}
	if len(failedEntries) != 1 {
		t.Fatalf("plan_review_failed entries = %d, want 1", len(failedEntries))
	}
	got := failedEntries[0]
	if got.Reason != "review timed out: context deadline exceeded" {
		t.Errorf("reason = %q, want the reviewer error string", got.Reason)
	}
	if got.Authority != planreview.AuthorityGating {
		t.Errorf("authority = %q, want gating", got.Authority)
	}
	// #747: a fast, non-deadline error is NOT a timeout-kill. The discriminator
	// must read false so a transport/decode failure is distinguishable from a
	// budget-deadline kill.
	if got.Timeout {
		t.Errorf("timeout = true, want false for a non-deadline reviewer error")
	}

	// #574: an erroring gating reviewer must NOT fail the stage — gating
	// advance/degrade semantics are unchanged by this observability-only PR.
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("reviewer error must not transition the gating stage to failed-B")
		}
	}
}

// TestShipPlan_ReviewParseFailure_EmitsPlanReviewFailed covers #1472 defect 2:
// a schema-valid plan whose decomposition scopes one file into two slices ships
// (handleShipPlan validates schema only, not semanticCheck), parks at
// awaiting_approval, and only fails at plan.Parse inside runPlanReviews. Before
// this fix that parse failure WARN-logged and returned with no audit entry, so
// reviewStatusFor resolved to 'none' and fishhawk_await_review returned a
// silently-hung review. Assert exactly one terminal plan_review_failed entry
// whose Reason carries the validator's re-slice message, and zero plan_reviewed
// entries. The end-to-end 'failed' surfacing is pinned by the MCP-side
// reviewStatusFallback test (review_test.go) over an audit log holding only this
// entry.
func TestShipPlan_ReviewParseFailure_EmitsPlanReviewFailed(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	// A wired reviewer that WOULD approve — proving the failed entry comes from
	// the parse guard, not the reviewer. It must never be reached.
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	priv, _ := sf.issue(t, runID)

	// Schema-valid plan whose two sub-plans both scope shared.go — rejected by
	// checkCrossSliceSharedFiles inside plan.Parse but NOT by plan.Validate.
	const shared = "backend/internal/server/server.go"
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				map[string]any{
					"title":      "slice 1",
					"scope_hint": "first",
					"scope": map[string]any{"files": []any{
						map[string]any{"path": shared, "operation": "modify"},
						map[string]any{"path": "backend/internal/server/a.go", "operation": "modify"},
					}},
					"predicted_runtime_minutes":    10,
					"predicted_runtime_confidence": "medium",
				},
				map[string]any{
					"title":      "slice 2",
					"scope_hint": "second",
					"scope": map[string]any{"files": []any{
						map[string]any{"path": shared, "operation": "modify"},
						map[string]any{"path": "backend/internal/server/b.go", "operation": "modify"},
					}},
					"predicted_runtime_minutes":    10,
					"predicted_runtime_confidence": "medium",
				},
			},
		}
	})
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	// Upload still returns 201 — the plan artifact is stored; schema validation
	// passed. The semantic failure surfaces only via the review status.
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// Exactly one plan_review_failed entry whose Reason carries the validator
	// message; zero plan_reviewed entries (the reviewer never ran).
	var failedEntries []planreview.ReviewFailedPayload
	for _, e := range au.appended {
		switch e.Category {
		case "plan_review_failed":
			var p planreview.ReviewFailedPayload
			if uerr := json.Unmarshal(e.Payload, &p); uerr != nil {
				t.Fatalf("decode plan_review_failed payload: %v", uerr)
			}
			failedEntries = append(failedEntries, p)
		case "plan_reviewed":
			t.Errorf("unexpected plan_reviewed entry on the parse-failure path")
		case "plan_review_started":
			t.Errorf("unexpected plan_review_started entry: parse fails before the started proxy is emitted")
		}
	}
	if len(failedEntries) != 1 {
		t.Fatalf("plan_review_failed entries = %d, want 1", len(failedEntries))
	}
	got := failedEntries[0]
	if !strings.Contains(got.Reason, "scoped by multiple slices") {
		t.Errorf("reason = %q, want it to contain 'scoped by multiple slices'", got.Reason)
	}
	if !strings.Contains(got.Reason, "re-slice along file boundaries") {
		t.Errorf("reason = %q, want it to contain 're-slice along file boundaries'", got.Reason)
	}
	if got.Authority != planreview.AuthorityGating {
		t.Errorf("authority = %q, want gating", got.Authority)
	}
}

// deadlineWaitingReviewer blocks each Review call until the invocation context
// deadline (the size-aware #747 budget applied at the server call site) fires,
// then returns ctx.Err(). It models a reviewer killed mid-inference by the
// budget — the exact #747 failure mode — so the server-level seam test can
// assert the resulting *_review_failed entry carries Timeout=true.
type deadlineWaitingReviewer struct{}

func (deadlineWaitingReviewer) Review(ctx context.Context, _ string) (*planreview.ReviewVerdict, string, error) {
	<-ctx.Done()
	return nil, "", ctx.Err()
}

// TestShipPlan_ReviewAgents_BudgetTimeout_EmitsTimeoutTrue is the #747
// server-level seam test: it injects a reviewer that blocks until its
// invocation deadline fires, sets a tiny review budget so the deadline fires
// quickly, and asserts exactly one plan_review_failed entry carrying
// Timeout=true. This exercises budget computation, deadline application at the
// call site, and the audit emit together (cf. #618), not per-layer in isolation.
func TestShipPlan_ReviewAgents_BudgetTimeout_EmitsTimeoutTrue(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, deadlineWaitingReviewer{}, specGatingReviewers)
	// Collapse the budget to a tiny flat floor so the deadline fires fast.
	s.cfg.ReviewBudget = planreview.ReviewBudget{Floor: 20 * time.Millisecond}
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var failedEntries []planreview.ReviewFailedPayload
	for _, e := range au.appended {
		switch e.Category {
		case "plan_review_failed":
			var p planreview.ReviewFailedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("decode plan_review_failed payload: %v", err)
			}
			failedEntries = append(failedEntries, p)
		case "plan_reviewed":
			t.Errorf("unexpected plan_reviewed entry on the budget-timeout path")
		}
	}
	if len(failedEntries) != 1 {
		t.Fatalf("plan_review_failed entries = %d, want 1", len(failedEntries))
	}
	if !failedEntries[0].Timeout {
		t.Errorf("timeout = false, want true for a budget-deadline kill")
	}
}

// budgetCapturingReviewer records the remaining review budget (time.Until the
// invocation context deadline) observed at the start of its Review call, then
// returns an approve verdict immediately. It lets a server-level seam test
// observe the per-invocation budget the dispatch site computed (#1494) without
// the timing-sensitive blocking of deadlineWaitingReviewer.
type budgetCapturingReviewer struct {
	mu          sync.Mutex
	budget      time.Duration
	hadDeadline bool
	model       string
}

func (b *budgetCapturingReviewer) Review(ctx context.Context, _ string) (*planreview.ReviewVerdict, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		b.hadDeadline = true
		b.budget = time.Until(dl)
	}
	model := b.model
	if model == "" {
		model = "claude-sonnet-4-6"
	}
	return &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model, nil
}

// specGatingReviewersV1ReviewTimeout is a workflow-v1 plan spec whose gating
// reviewers block declares a per-stage review_timeout (47s) — observably
// distinct from the deployment-default floor the e2e test pins.
var specGatingReviewersV1ReviewTimeout = []byte(`version: "1.0"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 0
          review_timeout: 47s
        produces:
          - artifact: plan
            schema: standard_v1
`)

// specGatingReviewersV1NoReviewTimeout is the same workflow-v1 plan spec with
// NO review_timeout — the converse case that must fall back to the deployment
// default floor.
var specGatingReviewersV1NoReviewTimeout = []byte(`version: "1.0"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 0
        produces:
          - artifact: plan
            schema: standard_v1
`)

// TestShipPlan_ReviewBudget_StageReviewTimeoutOverridesDefault is the #1494
// cross-boundary seam test for the plan stage: a spec carrying
// reviewers.review_timeout must drive the review-wait budget FLOOR off that
// spec value (47s) rather than the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment
// default (11s). It crosses schema-decode -> ResolveReviewTimeout ->
// planreview.Budget at the real gating dispatch site: PerKB/Cap are zeroed so
// the applied per-invocation budget equals the resolved Floor exactly, which a
// budget-capturing reviewer reads off its invocation context deadline.
func TestShipPlan_ReviewBudget_StageReviewTimeoutOverridesDefault(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	rev := &budgetCapturingReviewer{}
	s, sf, _, _, _ := newPlanServerWithReviewer(t, runID, stageID, rev, specGatingReviewersV1ReviewTimeout)
	// Collapse PerKB/Cap so the applied budget == Floor exactly; pin the
	// deployment-default floor well away from the spec's 47s so the two are
	// unambiguously distinguishable.
	s.cfg.ReviewBudget = planreview.ReviewBudget{Floor: 11 * time.Second}
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	rev.mu.Lock()
	budget, hadDeadline := rev.budget, rev.hadDeadline
	rev.mu.Unlock()
	if !hadDeadline {
		t.Fatal("reviewer invocation carried no deadline; budget was not applied")
	}
	// budget == 47s (spec) minus negligible elapsed; window excludes the 11s
	// default so a regression to the default fails the test.
	if budget <= 45*time.Second || budget > 47*time.Second {
		t.Errorf("review budget = %v, want ~47s (spec review_timeout wins over the 11s deployment default)", budget)
	}
}

// TestShipPlan_ReviewBudget_NoReviewTimeoutUsesDefault is the converse #1494
// seam test: absent reviewers.review_timeout, the budget FLOOR falls back to
// the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default.
func TestShipPlan_ReviewBudget_NoReviewTimeoutUsesDefault(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	rev := &budgetCapturingReviewer{}
	s, sf, _, _, _ := newPlanServerWithReviewer(t, runID, stageID, rev, specGatingReviewersV1NoReviewTimeout)
	s.cfg.ReviewBudget = planreview.ReviewBudget{Floor: 11 * time.Second}
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	rev.mu.Lock()
	budget, hadDeadline := rev.budget, rev.hadDeadline
	rev.mu.Unlock()
	if !hadDeadline {
		t.Fatal("reviewer invocation carried no deadline; budget was not applied")
	}
	if budget <= 9*time.Second || budget > 11*time.Second {
		t.Errorf("review budget = %v, want ~11s (deployment default floor when review_timeout is absent)", budget)
	}
}

// TestShipPlan_ReviewAgents_SelfReviewLogsWarn verifies that when the
// reviewer model matches the plan author model, the server logs a WARN
// but still records the verdict (no block).
func TestShipPlan_ReviewAgents_SelfReviewLogsWarn(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	// Model matches planfixture.Valid() generated_by.model ("claude-opus-4-7").
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7", // same as planfixture.Valid generated_by.model
	}
	s, sf, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (self-review is warn-only):\n%s", w.Code, w.Body.String())
	}

	// Verdict is still recorded despite self-review.
	var sawReviewed bool
	for _, e := range au.appended {
		if e.Category == "plan_reviewed" {
			sawReviewed = true
		}
	}
	if !sawReviewed {
		t.Error("plan_reviewed entry missing — self-review guard should warn but not skip")
	}
}

// TestShipPlan_ReviewStarted_PrecedesReviewed asserts the #600 ordering
// invariant: the plan_review_started audit entry is appended BEFORE the
// terminal plan_reviewed entry under both gating (synchronous) and advisory
// (detached goroutine) authority. The MCP review_status proxy depends on
// this — started is the 'pending' signal and reviewed is the terminal one;
// a started that landed after reviewed would let a consumer read 'pending'
// on an already-complete review. The test fails if the emit is misordered
// or skipped on either path.
func TestShipPlan_ReviewStarted_PrecedesReviewed(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec []byte
	}{
		{"gating", specGatingReviewers},
		{"advisory", specAdvisoryReviewers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			reviewer := &fakePlanReviewer{
				verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
				model:   "claude-sonnet-4-6",
			}
			s, sf, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, tc.spec)
			priv, _ := sf.issue(t, runID)
			body := validPlanBytes(t)

			w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
			}
			// Advisory dispatches the reviewer detached (#584); drain it so
			// the plan_reviewed entry it writes has landed before asserting.
			s.waitBackgroundReviews()

			au.mu.Lock()
			defer au.mu.Unlock()
			startedIdx, reviewedIdx := -1, -1
			for i, e := range au.appended {
				switch e.Category {
				case "plan_review_started":
					if startedIdx == -1 {
						startedIdx = i
					}
				case "plan_reviewed":
					if reviewedIdx == -1 {
						reviewedIdx = i
					}
				}
			}
			if startedIdx == -1 {
				t.Fatal("no plan_review_started audit entry emitted")
			}
			if reviewedIdx == -1 {
				t.Fatal("no plan_reviewed audit entry emitted")
			}
			if startedIdx >= reviewedIdx {
				t.Errorf("plan_review_started index %d must precede plan_reviewed index %d", startedIdx, reviewedIdx)
			}
			var p planreview.ReviewStartedPayload
			if err := json.Unmarshal(au.appended[startedIdx].Payload, &p); err != nil {
				t.Fatalf("decode plan_review_started payload: %v", err)
			}
			if p.ConfiguredAgents != 1 {
				t.Errorf("configured_agents = %d, want 1", p.ConfiguredAgents)
			}
		})
	}
}

// countAuditCategory returns how many appended audit entries match cat.
// Holds the auditFake mutex so it is safe to call while a detached
// review goroutine may still be appending.
func countAuditCategory(au *auditFake, cat string) int {
	au.mu.Lock()
	defer au.mu.Unlock()
	n := 0
	for _, e := range au.appended {
		if e.Category == cat {
			n++
		}
	}
	return n
}

// TestShipPlan_ReviewAgents_Advisory_RunsAsync asserts the #584 decoupling
// for the plan path: under advisory authority the upload handler returns
// 201 BEFORE the (blocked) reviewer finishes, then once the reviewer is
// released and the background goroutine drained, the plan_reviewed audit
// entry lands. The ordering is asserted deterministically via the
// blocking-reviewer channel + waitBackgroundReviews(), with no sleeps.
func TestShipPlan_ReviewAgents_Advisory_RunsAsync(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := newBlockingPlanReviewer(
		&planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		"claude-sonnet-4-6",
	)
	s, sf, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specAdvisoryReviewers)
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	// Handler returns while the reviewer is still blocked on release.
	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// The async review cannot have completed yet: release is not closed,
	// so no plan_reviewed entry can exist. (plan_generated is synchronous.)
	if n := countAuditCategory(au, "plan_reviewed"); n != 0 {
		t.Fatalf("plan_reviewed entries = %d before release, want 0 (review was not async)", n)
	}

	// Release the reviewer and drain the detached goroutine.
	close(reviewer.release)
	s.waitBackgroundReviews()

	if n := countAuditCategory(au, "plan_reviewed"); n != 1 {
		t.Errorf("plan_reviewed entries = %d after release, want 1", n)
	}
}

// TestShipPlan_ReviewAgents_Advisory_ContextDetached asserts the detached
// review survives cancellation of the context passed into runPlanReviews
// (simulating the runner's upload client disconnecting and cancelling
// r.Context() mid-review). context.WithoutCancel is the load-bearing
// mechanism: the parent cancel must NOT propagate to the reviewer, so the
// verdict still records. The blocking reviewer returns ctx.Err() on a
// cancelled context, so this test fails if the goroutine were handed the
// raw request context.
func TestShipPlan_ReviewAgents_Advisory_ContextDetached(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := newBlockingPlanReviewer(
		&planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		"claude-sonnet-4-6",
	)
	s, _, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, reviewer, specAdvisoryReviewers)
	body := validPlanBytes(t)

	ctx, cancel := context.WithCancel(context.Background())
	// Advisory → dispatches a detached goroutine and returns false.
	if s.runPlanReviews(ctx, runID, stageID, body, nil, nil, nil, nil, nil) {
		t.Fatal("advisory runPlanReviews returned true (advisory must never gate)")
	}

	// Wait until the reviewer goroutine is in-flight, then cancel the
	// parent context mid-review and let the reviewer proceed.
	<-reviewer.started
	cancel()
	close(reviewer.release)

	s.waitBackgroundReviews()

	if n := countAuditCategory(au, "plan_reviewed"); n != 1 {
		t.Errorf("plan_reviewed entries = %d, want 1 — detached review must survive parent-context cancel (context.WithoutCancel)", n)
	}
}

// TestRunPlanReviews_RecordsOnTerminalFailedRun_Unguarded pins the #1915
// server-side invariant that the MCP in-flight-aware backstops rely on: plan-
// review dispatch AND verdict recording carry NO run-state guard. A run that
// has already flipped terminal-failed (because a sibling stage failed) still
// dispatches runPlanReviews and lands both the plan_review_started proxy and a
// terminal plan_reviewed verdict. The run flip is derived bookkeeping, not a
// review gate — so a future guard added to the dispatch/recording path (which
// would silently re-introduce the operator-visible freeze this PR fixes) fails
// here.
func TestRunPlanReviews_RecordsOnTerminalFailedRun_Unguarded(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	// Gating authority runs the review loop synchronously, so the terminal
	// entries land without draining a detached goroutine.
	s, _, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	// The run is already terminal-failed at dispatch time.
	rr.getRuns[runID].State = run.StateFailed

	body := validPlanBytes(t)
	if s.runPlanReviews(context.Background(), runID, stageID, body, nil, nil, nil, nil, nil) {
		t.Fatal("runPlanReviews returned true on an approve verdict (must not gate)")
	}

	if n := countAuditCategory(au, "plan_review_started"); n != 1 {
		t.Errorf("plan_review_started entries = %d, want 1 (dispatch is unguarded by terminal run state)", n)
	}
	if n := countAuditCategory(au, "plan_reviewed"); n != 1 {
		t.Errorf("plan_reviewed entries = %d, want 1 (verdict recording is unguarded by terminal run state)", n)
	}
}

// TestShipPlan_ReviewAgents_GatingReject_FromAwaitingApproval asserts the
// state-machine edge the synchronous-gating guarantee relies on: when the
// trace handler has already advanced the plan stage to awaiting_approval
// (trace ships before plan), a later gating reject on the plan upload
// still transitions the stage to failed-B. The edge legality is asserted
// explicitly via run.ValidStageTransition rather than assumed.
func TestShipPlan_ReviewAgents_GatingReject_FromAwaitingApproval(t *testing.T) {
	// Explicit edge-legality guard: if awaiting_approval → failed is ever
	// removed from the transition table, the synchronous-gating design
	// breaks and this assertion catches it before the handler test below.
	if !run.ValidStageTransition(run.StageStateAwaitingApproval, run.StageStateFailed) {
		t.Fatal("awaiting_approval → failed is not a legal transition; synchronous gating reject can no longer fail the stage")
	}

	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, _, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	// Seed the stage already in awaiting_approval — the state the trace
	// handler leaves it in before the plan upload arrives.
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID, State: run.StageStateAwaitingApproval}
	priv, _ := sf.issue(t, runID)
	body := validPlanBytes(t)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var found bool
	for _, call := range rr.transitionStageCalls {
		if call.StageID != stageID || call.To != run.StageStateFailed {
			continue
		}
		found = true
		if call.Completion == nil || call.Completion.FailureCategory == nil ||
			*call.Completion.FailureCategory != run.FailureB {
			t.Errorf("FailureCategory = %v, want B", call.Completion.FailureCategory)
		}
	}
	if !found {
		t.Error("gating reject from awaiting_approval did not transition the stage to failed-B")
	}
}

// --- heterogeneous review agents (#955) ---

// specHeterogeneousPlanReviewers builds a plan-stage spec declaring the
// #955 heterogeneous agents list (anthropic + codex with explicit models)
// and the given human count (0 → gating, >0 → advisory).
func specHeterogeneousPlanReviewers(human int) []byte {
	return fmt.Appendf(nil, `version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
              model: claude-opus-4-8
            - provider: codex
              model: gpt-5.5
          human: %d
        produces:
          - artifact: plan
            schema: standard_v1
`, human)
}

// specHeterogeneousPlanReviewersV1Optional builds a workflow-v1 plan-stage
// spec (version 1.0) declaring anthropic + codex reviewers where codex carries
// the given optional flag (#1495 — the optional field is workflow-v1-only).
func specHeterogeneousPlanReviewersV1Optional(human int, codexOptional bool) []byte {
	return fmt.Appendf(nil, `version: "1.0"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
              model: claude-opus-4-8
            - provider: codex
              model: gpt-5.5
              optional: %t
          human: %d
        produces:
          - artifact: plan
            schema: standard_v1
`, codexOptional, human)
}

// collectPlanReviewSkipped decodes every plan_review_skipped entry.
func collectPlanReviewSkipped(t *testing.T, au *auditFake) []planreview.ReviewSkippedPayload {
	t.Helper()
	var out []planreview.ReviewSkippedPayload
	for _, e := range au.appended {
		if e.Category != "plan_review_skipped" {
			continue
		}
		var p planreview.ReviewSkippedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode plan_review_skipped payload: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// newPlanServerWithReviewerSet mirrors newPlanServerWithReviewer for tests
// that need full ReviewerSet control (heterogeneous providers, unresolvable
// providers). logger may be nil (Config defaults it).
func newPlanServerWithReviewerSet(t *testing.T, runID, stageID uuid.UUID, set ReviewerSet, workflowSpec []byte, logger *slog.Logger) (*Server, *signingFake, *fakeArtifactRepo, *auditFake, *promptRunRepo) {
	t.Helper()
	sf := newSigningFake()
	ar := newFakeArtifactRepo()
	au := newAuditFake()
	rr := newPromptRunRepo()
	rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID}
	rr.getRuns[runID] = &run.Run{
		ID:           runID,
		Repo:         "kuhlman-labs/example",
		WorkflowID:   "feature_change",
		WorkflowSpec: workflowSpec,
	}
	s := New(Config{
		Addr:          "127.0.0.1:0",
		SigningRepo:   sf,
		ArtifactRepo:  ar,
		AuditRepo:     au,
		RunRepo:       rr,
		PlanReviewers: set,
		Logger:        logger,
	})
	return s, sf, ar, au, rr
}

// collectPlanReviewed decodes every plan_reviewed entry in the audit fake.
func collectPlanReviewed(t *testing.T, au *auditFake) []planreview.PlanReviewedPayload {
	t.Helper()
	var out []planreview.PlanReviewedPayload
	for _, e := range au.appended {
		if e.Category != "plan_reviewed" {
			continue
		}
		var p planreview.PlanReviewedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode plan_reviewed payload: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// TestShipPlan_ReviewAgents_Heterogeneous_CrossBoundary is the #955
// cross-boundary integration test for the plan loop: a real workflow-spec
// YAML declaring two heterogeneous agent reviewers ships through
// spec.ParseBytes → resolveStageReviewers → resolveReviewerInvocations →
// runPlanReviewLoop → audit repo, and produces exactly two plan_reviewed
// entries with the two distinct ReviewerModel values plus two reviewer-cost
// recordings. It fails if any seam (schema property name, struct tag,
// AgentCount supersession, For() mapping, audit payload) breaks while
// per-layer units pass.
func TestShipPlan_ReviewAgents_Heterogeneous_CrossBoundary(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	anthropicFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	codexFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5.5",
	}
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": anthropicFake,
		"codex":     codexFake,
	}, def: anthropicFake}
	s, sf, _, au, rr := newPlanServerWithReviewerSet(t, runID, stageID, set, specHeterogeneousPlanReviewers(0), nil)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// Each declared provider's adapter was invoked exactly once.
	anthropicFake.mu.Lock()
	codexFake.mu.Lock()
	if len(anthropicFake.calls) != 1 || len(codexFake.calls) != 1 {
		t.Errorf("adapter calls = anthropic:%d codex:%d, want 1 each",
			len(anthropicFake.calls), len(codexFake.calls))
	}
	codexFake.mu.Unlock()
	anthropicFake.mu.Unlock()

	reviewed := collectPlanReviewed(t, au)
	if len(reviewed) != 2 {
		t.Fatalf("plan_reviewed entries = %d, want 2", len(reviewed))
	}
	models := map[string]bool{}
	for _, p := range reviewed {
		models[p.ReviewerModel] = true
		if p.Authority != planreview.AuthorityGating {
			t.Errorf("authority = %q, want gating (agents list, human 0)", p.Authority)
		}
	}
	if !models["claude-opus-4-8"] || !models["gpt-5.5"] {
		t.Errorf("reviewer models = %v, want both claude-opus-4-8 and gpt-5.5", models)
	}

	// Two reviewer-cost recordings (#681), one per invocation.
	costs := 0
	for _, e := range au.appended {
		if e.Category == "cost_recorded" && strings.Contains(string(e.Payload), `"source":"plan_review"`) {
			costs++
		}
	}
	if costs != 2 {
		t.Errorf("plan_review cost_recorded entries = %d, want 2", costs)
	}

	// The started proxy reports the effective count, len(agents) == 2.
	for _, e := range au.appended {
		if e.Category != "plan_review_started" {
			continue
		}
		var p planreview.ReviewStartedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode plan_review_started payload: %v", err)
		}
		if p.ConfiguredAgents != 2 {
			t.Errorf("started configured_agents = %d, want 2 (len(agents))", p.ConfiguredAgents)
		}
	}

	// Both approved — gating must not fail the stage.
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("stage failed despite both heterogeneous reviewers approving")
		}
	}
}

// TestShipPlan_ReviewAgents_Heterogeneous_GatingRejectBlocks pins that a
// single heterogeneous reviewer's reject under gating authority still
// fails the stage category-B (#955 preserves ADR-027 semantics).
func TestShipPlan_ReviewAgents_Heterogeneous_GatingRejectBlocks(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	approve := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	reject := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "gpt-5.5",
	}
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": approve,
		"codex":     reject,
	}, def: approve}
	s, sf, _, _, rr := newPlanServerWithReviewerSet(t, runID, stageID, set, specHeterogeneousPlanReviewers(0), nil)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var failed bool
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			failed = true
		}
	}
	if !failed {
		t.Error("gating reject from a heterogeneous reviewer must transition the stage to failed-B")
	}
}

// TestShipPlan_ReviewAgents_CountForm_InvokesDefaultTwice pins #955
// back-compat: a bare `agent: 2` count with no agents list invokes the
// set's Default() adapter twice and never resolves through For() — the
// fakeReviewerSet's empty provider map errors on any For() call, so a
// regression that routes the count form through For() fails loudly here.
func TestShipPlan_ReviewAgents_CountForm_InvokesDefaultTwice(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	def := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	set := fakeReviewerSet{def: def}
	spec := []byte(`version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: 2
          human: 0
        produces:
          - artifact: plan
            schema: standard_v1
`)
	s, sf, _, au, _ := newPlanServerWithReviewerSet(t, runID, stageID, set, spec, nil)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	def.mu.Lock()
	calls := len(def.calls)
	def.mu.Unlock()
	if calls != 2 {
		t.Errorf("default adapter calls = %d, want 2", calls)
	}
	if reviewed := collectPlanReviewed(t, au); len(reviewed) != 2 {
		t.Errorf("plan_reviewed entries = %d, want 2", len(reviewed))
	}
	for _, e := range au.appended {
		if e.Category == "plan_review_failed" {
			t.Errorf("unexpected plan_review_failed entry — count form must not resolve via For(): %s", e.Payload)
		}
	}
}

// TestShipPlan_ReviewAgents_Heterogeneous_SelfReviewPerReviewer pins that
// the ADR-027 self-review guard applies per-invocation: with two
// heterogeneous reviewers where only reviewer #1's model matches the plan
// author's model (planfixture.Valid() → claude-opus-4-7), exactly one WARN
// fires and BOTH verdicts are still recorded.
func TestShipPlan_ReviewAgents_Heterogeneous_SelfReviewPerReviewer(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	selfReviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7", // matches the fixture's generated_by.model
	}
	other := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5.5",
	}
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": selfReviewer,
		"codex":     other,
	}, def: selfReviewer}
	var logBuf bytes.Buffer
	logMu := &syncWriter{w: &logBuf}
	logger := slog.New(slog.NewTextHandler(logMu, nil))
	s, sf, _, au, _ := newPlanServerWithReviewerSet(t, runID, stageID, set, specHeterogeneousPlanReviewers(0), logger)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (self-review is warn-only):\n%s", w.Code, w.Body.String())
	}

	if reviewed := collectPlanReviewed(t, au); len(reviewed) != 2 {
		t.Errorf("plan_reviewed entries = %d, want 2 (self-review must not drop a verdict)", len(reviewed))
	}
	if got := strings.Count(logMu.String(), "self-review detected"); got != 1 {
		t.Errorf("self-review WARN count = %d, want exactly 1 (only reviewer #1 matches the author model)", got)
	}
}

// syncWriter serializes writes for a logger shared across goroutines.
type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (s *syncWriter) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.String()
}

// TestShipPlan_ReviewAgents_Heterogeneous_UnavailableProvider_Advisory_SkippedLoud
// pins the #1495 capability-gate reframe of the runtime degradation path
// (was #955's *_review_failed): in advisory mode, an agents-list entry whose
// provider is unavailable on this deployment emits a capability-framed
// plan_review_skipped entry (reason reviewer_unavailable, provider codex,
// optional=false → loud) — NOT a plan_review_failed — the loop continues to the
// resolvable reviewer, and the stage is never failed.
func TestShipPlan_ReviewAgents_Heterogeneous_UnavailableProvider_Advisory_SkippedLoud(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	anthropicFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	// codex deliberately absent from the set → For("codex") errors.
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": anthropicFake,
	}, def: anthropicFake}
	s, sf, _, au, rr := newPlanServerWithReviewerSet(t, runID, stageID, set, specHeterogeneousPlanReviewers(1), nil)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	// Advisory review runs detached (#584); drain before asserting.
	s.waitBackgroundReviews()

	if reviewed := collectPlanReviewed(t, au); len(reviewed) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1 (the resolvable anthropic reviewer)", len(reviewed))
	}
	for _, e := range au.appended {
		if e.Category == "plan_review_failed" {
			t.Errorf("capability gap must emit plan_review_skipped, NOT plan_review_failed")
		}
	}
	skipped := collectPlanReviewSkipped(t, au)
	if len(skipped) != 1 {
		t.Fatalf("plan_review_skipped entries = %d, want 1 (the unavailable codex reviewer)", len(skipped))
	}
	if skipped[0].Reason != planreview.ReasonReviewerUnavailable {
		t.Errorf("skip reason = %q, want %q", skipped[0].Reason, planreview.ReasonReviewerUnavailable)
	}
	if skipped[0].Provider != "codex" || skipped[0].Optional {
		t.Errorf("skip entry = provider %q optional %v, want codex / false (loud)", skipped[0].Provider, skipped[0].Optional)
	}
	if skipped[0].Authority != planreview.AuthorityAdvisory {
		t.Errorf("skip authority = %q, want advisory", skipped[0].Authority)
	}

	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("advisory capability skip must not fail the stage")
		}
	}
}

// TestShipPlan_ReviewAgents_Heterogeneous_UnavailableProvider_Gating_SkippedLoud
// is the gating analog: an unavailable declared gating reviewer (config drift on
// an in-flight run — the runs.go pre-check blocks fresh gating runs) emits
// exactly one capability-framed plan_review_skipped entry (optional=false, loud),
// leaves hasRejection untouched, and the resolvable reviewer's approve verdict
// still governs: the stage advances rather than failing.
func TestShipPlan_ReviewAgents_Heterogeneous_UnavailableProvider_Gating_SkippedLoud(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	anthropicFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	// codex deliberately absent from the set → For("codex") errors.
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": anthropicFake,
	}, def: anthropicFake}
	s, sf, _, au, rr := newPlanServerWithReviewerSet(t, runID, stageID, set, specHeterogeneousPlanReviewers(0), nil)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	reviewed := collectPlanReviewed(t, au)
	if len(reviewed) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1 (the resolvable anthropic reviewer)", len(reviewed))
	}
	if reviewed[0].ReviewerModel != "claude-opus-4-8" || reviewed[0].Authority != planreview.AuthorityGating {
		t.Errorf("reviewed entry = model %q authority %q, want claude-opus-4-8 / gating",
			reviewed[0].ReviewerModel, reviewed[0].Authority)
	}

	for _, e := range au.appended {
		if e.Category == "plan_review_failed" {
			t.Errorf("capability gap must emit plan_review_skipped, NOT plan_review_failed")
		}
	}
	skipped := collectPlanReviewSkipped(t, au)
	if len(skipped) != 1 {
		t.Fatalf("plan_review_skipped entries = %d, want 1 (the unavailable codex reviewer)", len(skipped))
	}
	if skipped[0].Reason != planreview.ReasonReviewerUnavailable || skipped[0].Provider != "codex" {
		t.Errorf("skip entry = %+v, want reason reviewer_unavailable provider codex", skipped[0])
	}
	if skipped[0].Optional {
		t.Errorf("skip optional = true, want false (loud, default)")
	}
	if skipped[0].Authority != planreview.AuthorityGating {
		t.Errorf("skip authority = %q, want gating", skipped[0].Authority)
	}

	// A capability skip must not count as a rejection: with the resolvable
	// reviewer approving, the gating stage must never transition to failed.
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("gating capability skip must not fail the stage when the resolvable reviewer approves")
		}
	}
}

// TestShipPlan_ReviewAgents_Heterogeneous_UnavailableProvider_Gating_OptionalTrue_SkippedQuiet
// is the optional:true half of the #1495 runtime degradation: an unavailable
// codex marked optional:true emits a plan_review_skipped entry carrying
// optional=true (the quiet graceful-skip branch), still terminal, still no
// stage failure. Uses a workflow-v1 spec (the optional field is v1-only).
func TestShipPlan_ReviewAgents_Heterogeneous_UnavailableProvider_Gating_OptionalTrue_SkippedQuiet(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	anthropicFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": anthropicFake,
	}, def: anthropicFake}
	s, sf, _, au, rr := newPlanServerWithReviewerSet(t, runID, stageID, set, specHeterogeneousPlanReviewersV1Optional(0, true), nil)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	skipped := collectPlanReviewSkipped(t, au)
	if len(skipped) != 1 {
		t.Fatalf("plan_review_skipped entries = %d, want 1", len(skipped))
	}
	if !skipped[0].Optional {
		t.Errorf("skip optional = false, want true (quiet graceful skip)")
	}
	if skipped[0].Reason != planreview.ReasonReviewerUnavailable || skipped[0].Provider != "codex" {
		t.Errorf("skip entry = %+v, want reason reviewer_unavailable provider codex", skipped[0])
	}
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("optional:true capability skip must not fail the stage")
		}
	}
}

// TestPlanReviewLoop_PersistsConcernsWithOriginSequence is the plan-side
// #964 persistence test: a plan_reviewed verdict's concerns land in the
// durable store with stage_kind plan and origin_review_sequence equal to
// the appended entry's returned sequence.
func TestPlanReviewLoop_PersistsConcernsWithOriginSequence(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict:  planreview.VerdictApproveWithConcerns,
			Concerns: []planreview.Concern{{Severity: planreview.SeverityMedium, Category: "verification", Note: "missing integration test"}},
		},
		model: "gpt-5.5",
	}
	s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author-model", planreview.DefaultReviewBudget, "")

	reviewed := au.entriesByCategory("plan_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", len(reviewed))
	}
	rows, err := cr.ListByRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("persisted concerns = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.StageKind != concern.StageKindPlan {
		t.Errorf("StageKind = %q, want plan", row.StageKind)
	}
	if row.OriginReviewSequence != reviewed[0].Sequence {
		t.Errorf("OriginReviewSequence = %d, want %d", row.OriginReviewSequence, reviewed[0].Sequence)
	}
	if row.State != concern.StateRaised {
		t.Errorf("State = %q, want raised", row.State)
	}
	if row.ReviewerModel == nil || *row.ReviewerModel != "gpt-5.5" {
		t.Errorf("ReviewerModel = %v, want gpt-5.5", row.ReviewerModel)
	}
}

// TestShipPlan_SubPlanCoupling_EndToEnd is the #1077 cross-boundary check:
// a decomposed plan whose sub-plans under-scope a migration (one slice) and
// a canonical schema's cli mirror (another slice) is POSTed through
// handleShipPlan, and the FULL path is asserted end to end — the persisted
// plan_surface_sweep / plan_test_sweep audit payloads carry the
// sub-plan-attributed findings, AND the SAME findings are consumed by
// planGateEvidence and rendered into the captured plan-review prompt with
// the "(sub-plan: <title>)" prefix. This covers the audit-persist →
// planGateEvidence → prompt-render consumer boundary so the SubPlanTitle
// threading cannot silently drop between persistence and render.
func TestShipPlan_SubPlanCoupling_EndToEnd(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	// The parent scope's only directory; listed clean so no parent finding
	// competes with the sub-plan-attributed ones.
	cf := &contentsFake{dirs: map[string][]string{
		"backend/internal/server": {"upload.go"},
	}}
	instID := int64(42)
	rr.getRuns[runID].InstallationID = &instID
	s.cfg.GitHub = newTestSweepGitHub(t, cf)
	priv, _ := sf.issue(t, runID)

	body := decomposedScopePlanBody(t,
		[]plan.ScopeFile{{Path: "backend/internal/server/upload.go", Operation: plan.FileOpModify}},
		[]subPlanScope{
			{
				title: "migration slice",
				files: []plan.ScopeFile{{Path: "backend/internal/postgres/migrations/0032_x.up.sql", Operation: plan.FileOpCreate}},
			},
			{
				title: "schema slice",
				files: []plan.ScopeFile{
					{Path: "docs/spec/workflow-v0.schema.json", Operation: plan.FileOpModify},
					{Path: "backend/internal/spec/schemas/workflow-v0.schema.json", Operation: plan.FileOpModify},
				},
			},
		},
	)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// (a) the surface-sweep audit entry carries the schema-slice finding.
	surface := lastSurfaceSweepEntry(t, au)
	var surfaceFinding *SurfaceSweepFinding
	for i := range surface.Findings {
		if surface.Findings[i].SubPlanTitle == "schema slice" {
			surfaceFinding = &surface.Findings[i]
		}
	}
	if surfaceFinding == nil {
		t.Fatalf("surface sweep payload missing the schema-slice finding: %+v", surface.Findings)
	}
	if surfaceFinding.Pattern != "workflow schema requires every mirror" ||
		len(surfaceFinding.MissingSiblings) != 1 ||
		surfaceFinding.MissingSiblings[0] != "cli/internal/spec/schemas/workflow-v0.schema.json" {
		t.Errorf("surface finding = %+v", surfaceFinding)
	}

	// (b) the test-sweep audit entry carries the migration-slice finding.
	test := lastTestSweepEntry(t, au)
	var testFinding *TestSweepFinding
	for i := range test.Findings {
		if test.Findings[i].SubPlanTitle == "migration slice" {
			testFinding = &test.Findings[i]
		}
	}
	if testFinding == nil {
		t.Fatalf("test sweep payload missing the migration-slice finding: %+v", test.Findings)
	}
	if testFinding.Rule != testSweepRuleMigrationWalk ||
		len(testFinding.MissingTests) != 1 ||
		testFinding.MissingTests[0] != "backend/internal/postgres/postgres_test.go" {
		t.Errorf("test finding = %+v", testFinding)
	}

	// (c) the SAME findings are consumed by planGateEvidence and rendered
	// into the captured plan-review prompt with the sub-plan prefix — the
	// audit-persist → planGateEvidence → prompt-render consumer boundary.
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	wants := []string{
		"(sub-plan: schema slice) MISSING SIBLINGS (workflow schema requires every mirror)",
		"cli/internal/spec/schemas/workflow-v0.schema.json",
		"(sub-plan: migration slice) EXISTING TESTS NOT IN SCOPE (migration_walk)",
		"backend/internal/postgres/postgres_test.go",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("plan-review prompt missing sub-plan-attributed element %q — persist→evidence→render seam broken:\n%s", want, got)
		}
	}
}

// TestShipPlan_CrossSliceCoupling_EndToEnd is the #1102 cross-boundary
// check: a decomposed plan that SPLITS a lockstep pattern's members across
// two slices (the work-management schema's canonical in one slice, its
// mirror in another) is POSTed through handleShipPlan, and the full path is
// asserted end to end — the persisted plan_surface_sweep payload carries the
// cross_slice_findings, AND the SAME finding is consumed by planGateEvidence
// (result.CrossSliceFindings -> prompt.SurfaceSweepEvidence.CrossSliceFindings)
// and rendered into the captured plan-review prompt's CROSS-SLICE COUPLING
// line. This covers the audit-persist -> planGateEvidence -> prompt-render
// consumer boundary so the mapping cannot silently drop.
func TestShipPlan_CrossSliceCoupling_EndToEnd(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	cf := &contentsFake{dirs: map[string][]string{
		"backend/internal/server": {"upload.go"},
	}}
	instID := int64(42)
	rr.getRuns[runID].InstallationID = &instID
	s.cfg.GitHub = newTestSweepGitHub(t, cf)
	priv, _ := sf.issue(t, runID)

	body := decomposedScopePlanBody(t,
		[]plan.ScopeFile{{Path: "backend/internal/server/upload.go", Operation: plan.FileOpModify}},
		[]subPlanScope{
			{
				title: "schema slice",
				files: []plan.ScopeFile{{Path: "docs/spec/work-management-v0.schema.json", Operation: plan.FileOpModify}},
			},
			{
				title: "wiring slice",
				files: []plan.ScopeFile{{Path: "backend/internal/workmgmt/schemas/work-management-v0.schema.json", Operation: plan.FileOpModify}},
			},
		},
	)

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// (a) the surface-sweep audit entry carries the cross-slice finding.
	surface := lastSurfaceSweepEntry(t, au)
	if len(surface.CrossSliceFindings) != 1 {
		t.Fatalf("surface sweep payload missing cross-slice finding: %+v", surface.CrossSliceFindings)
	}
	f := surface.CrossSliceFindings[0]
	if f.Pattern != "work-management schema requires every mirror" || len(f.Slices) != 2 {
		t.Errorf("cross-slice finding = %+v", f)
	}

	// (b) the SAME finding is consumed by planGateEvidence and rendered into
	// the captured plan-review prompt — the persist -> evidence -> render seam.
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	wants := []string{
		"CROSS-SLICE COUPLING (work-management schema requires every mirror)",
		"\"schema slice\" owns [docs/spec/work-management-v0.schema.json]",
		"\"wiring slice\" owns [backend/internal/workmgmt/schemas/work-management-v0.schema.json]",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("plan-review prompt missing cross-slice element %q — persist→evidence→render seam broken:\n%s", want, got)
		}
	}
}

// validClarificationBytes returns a minimal clarification_request artifact
// (#1057) that validates against clarification-request-v1: the top-level kind
// discriminator plus ticket_reference / generated_by / summary / questions.
func validClarificationBytes(t *testing.T) []byte {
	t.Helper()
	return []byte(`{
  "kind": "clarification_request",
  "ticket_reference": {"type": "github_issue", "url": "https://github.com/kuhlman-labs/fishhawk/issues/1057", "id": "kuhlman-labs/fishhawk#1057"},
  "generated_by": {"agent": "claude-code", "model": "claude-opus-4-8", "timestamp": "2026-06-14T00:00:00Z"},
  "summary": "Issue needs an operator policy decision before a concrete plan can be written.",
  "questions": [
    {"id": "auth-backend", "question": "Which auth backend should the token store use?", "what_i_can_infer": "Both an in-memory and a Postgres store exist.", "recommended_default": "Postgres", "tradeoffs": "Postgres survives restarts but adds a migration; in-memory is simpler but loses tokens."}
  ]
}`)
}

// TestShipPlan_ClarificationRequest_ParksAwaitingInput is the slice-3 backend
// seam (#1057): when the runner ships a clarification_request sibling to
// POST /plan instead of a standard_v1 plan, handleShipPlan discriminates it by
// the top-level kind, validates it, persists the full document in a
// clarification_requested audit entry (NOT the artifacts table), and parks the
// plan stage at awaiting_input — a D-category judgment, not an approval and not
// a failure.
func TestShipPlan_ClarificationRequest_ParksAwaitingInput(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, au, rr := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validClarificationBytes(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var resp planResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.SchemaVersion != "clarification-request-v1" {
		t.Errorf("schema_version = %q, want clarification-request-v1", resp.SchemaVersion)
	}
	if resp.Idempotent {
		t.Error("first clarification upload should not be marked idempotent")
	}

	// Persisted in the audit log, not the artifacts table.
	if len(ar.all) != 0 {
		t.Errorf("artifacts = %d, want 0 (clarification rides the audit log)", len(ar.all))
	}
	if len(au.appended) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(au.appended))
	}
	if got := au.appended[0].Category; got != "clarification_requested" {
		t.Errorf("audit category = %q, want clarification_requested", got)
	}
	// The full document must ride in the entry payload (the ping renderer and
	// resume prompt read it back).
	if !bytes.Contains(au.appended[0].Payload, []byte("auth-backend")) {
		t.Errorf("audit payload missing the clarification document: %s", au.appended[0].Payload)
	}

	// Parked at awaiting_input — never awaiting_approval, never failed.
	var sawPark bool
	for _, c := range rr.transitionStageCalls {
		if c.To == run.StageStateAwaitingInput {
			sawPark = true
		}
		if c.To == run.StageStateAwaitingApproval {
			t.Errorf("clarification stage wrongly transitioned to awaiting_approval")
		}
	}
	if !sawPark {
		t.Errorf("stage was not parked at awaiting_input; transitions=%v", rr.transitionStageCalls)
	}
}

// TestShipPlan_EverySiblingSettlesItsStage is the CROSS-BOUNDARY cross-sibling
// guard (#2837): this defect lived entirely in the seam between a correct
// ingest layer and a correct state machine that never spoke to each other, so
// the test crosses request → discriminator → sibling handler → stage state in
// one pass. It drives a SIGNED POST through the real router for EVERY kind in
// plan.AllArtifactKinds() and asserts each one leaves `running` at its declared
// settle.
//
// It iterates the ENUMERATION, not the table's own keys, and t.Fatalf's on a
// kind with no row — so a fourth sibling reaching AllArtifactKinds() without a
// declared settle fails HERE. Together with
// TestAllArtifactKinds_EnumeratesEveryDeclaredConst (which forces a new const
// into the enumeration), the two layers make a future sibling declare the
// state its ingest settles to rather than reproduce this bug by omission.
func TestShipPlan_EverySiblingSettlesItsStage(t *testing.T) {
	withConventions(t, workmgmt.Default(), nil)

	type settleRow struct {
		fixture func(*testing.T) []byte
		want    run.StageState
		// server, when set, builds the row's server instead of newPlanServer.
		// The upkeep row installs the multi-run wrapper as RunRepo so the
		// stage's produces: upkeep_report declaration and the cited runs
		// resolve (#3921).
		server func(t *testing.T, runID, stageID uuid.UUID) (*Server, *signingFake, *promptRunRepo)
	}
	rows := map[plan.ArtifactKind]settleRow{
		plan.ArtifactKindPlan:                 {validPlanBytes, run.StageStateAwaitingApproval, nil},
		plan.ArtifactKindClarificationRequest: {validClarificationBytes, run.StageStateAwaitingInput, nil},
		plan.ArtifactKindGroomingReport:       {validGroomingReportBytes, run.StageStateAwaitingApproval, nil},
		plan.ArtifactKindUpkeepReport:         {upkeepExampleBody, run.StageStateAwaitingApproval, newUpkeepSettleServer},
		plan.ArtifactKindCommsReport:          {commsExampleBody, run.StageStateAwaitingApproval, newCommsSettleServer},
	}

	for _, kind := range plan.AllArtifactKinds() {
		row, ok := rows[kind]
		if !ok {
			t.Fatalf("ArtifactKind %q has no settle row — a new plan-stage sibling must declare the state its ingest settles to (#2837)", kind)
		}
		t.Run(string(kind), func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			var (
				s  *Server
				sf *signingFake
				rr *promptRunRepo
			)
			if row.server != nil {
				s, sf, rr = row.server(t, runID, stageID)
			} else {
				s, sf, _, _, rr = newPlanServer(t, runID, stageID)
			}
			rr.getStages[stageID] = &run.Stage{
				ID: stageID, RunID: runID, Type: run.StageTypePlan,
				State: run.StageStateRunning, RequiresApproval: true,
			}
			priv, _ := sf.issue(t, runID)

			w := shipPlanRequest(t, s, runID, stageID, priv, row.fixture(t), "")
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
			}
			got := rr.getStages[stageID].State
			if got == run.StageStateRunning {
				t.Fatalf("stage still running after %s ingest — the sibling never settled its stage", kind)
			}
			if got != row.want {
				t.Errorf("stage settled to %q, want %q", got, row.want)
			}
		})
	}
}

// newCommsSettleServer is the comms_report settle-row hook for
// TestShipPlan_EverySiblingSettlesItsStage (#4015): a user-report-scan run
// whose plan stage is stageID (its cached spec declares produces:
// comms_report), a comms_scan_gathered row for that stage matching the
// example's shown and charter ids, the preview conventions and a fake
// provider. It returns the multi-run wrapper's embedded promptRunRepo, whose
// getStages the settle table reads.
func newCommsSettleServer(t *testing.T, runID, stageID uuid.UUID) (*Server, *signingFake, *promptRunRepo) {
	t.Helper()
	registerFakeProvider(t, &fakeWorkProvider{})
	installConventions(t, commsPreviewConventions(), nil)
	rr := newUpkeepRunRepo()
	inst := int64(4242)
	rr.seedRun(&run.Run{ID: runID, Repo: upkeepTestRepo, InstallationID: &inst,
		WorkflowID: "user_report_scan", WorkflowSpec: userReportScanSpec(t), State: run.StateRunning})
	planStage := &run.Stage{ID: stageID, RunID: runID, Sequence: 0, Type: run.StageTypePlan,
		State: run.StageStateRunning, RequiresApproval: true}
	rr.getStages[stageID] = planStage
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {planStage}}
	au := newAuditFake()
	g := commsExampleGather().normalized()
	g.StageID = stageID
	g.GatherDigest = commsGatherDigest(g)
	e := commsSeed(t, CategoryCommsScanGathered, runID, nil, g)
	e.StageID, e.Sequence = &stageID, 1
	au.seeded = append(au.seeded, e)
	sf := newSigningFake()
	s := New(Config{
		Addr: "127.0.0.1:0", SigningRepo: sf, ArtifactRepo: newFakeArtifactRepo(),
		AuditRepo: au, RunRepo: rr,
	})
	return s, sf, rr.promptRunRepo
}

// TestShipPlan_UnknownKindDiscriminator_FallsThroughToPlanPath pins the
// discriminator's FALL-THROUGH after #2235 turned the single
// clarification_request branch into a switch over three artifact kinds. A
// document carrying an UNRECOGNIZED top-level "kind" must NOT be routed to a
// sibling handler: DetectArtifactKind defaults it to the plan kind, so it takes
// the plan path and is rejected as an invalid plan (plan_invalid), never as
// grooming_report_invalid or clarification_request_invalid. Without the default
// leg an unknown kind would silently reach whichever branch matched last.
func TestShipPlan_UnknownKindDiscriminator_FallsThroughToPlanPath(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, _, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	body := []byte(`{"kind": "not_a_known_artifact", "summary": "nope"}`)
	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	raw := w.Body.String()
	if strings.Contains(raw, "grooming_report_invalid") || strings.Contains(raw, "clarification_request_invalid") ||
		strings.Contains(raw, "upkeep_report_invalid") || strings.Contains(raw, "upkeep_report_stage_invalid") ||
		strings.Contains(raw, "comms_report_invalid") || strings.Contains(raw, "comms_report_stage_invalid") {
		t.Errorf("an unknown kind must take the PLAN path, not a sibling handler: %s", raw)
	}
	if !strings.Contains(raw, "plan_invalid") {
		t.Errorf("expected the plan-path rejection (plan_invalid): %s", raw)
	}
}

// TestShipPlan_ClarificationRequest_DuplicateID_400 confirms the unique-question-id
// semantic (#1057): operator answers are keyed by question id on resume, so a
// clarification_request whose questions share an id is rejected at ingest
// (400 clarification_request_invalid) rather than parked with an ambiguous
// artifact.
func TestShipPlan_ClarificationRequest_DuplicateID_400(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, rr := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)

	dup := []byte(`{
  "kind": "clarification_request",
  "ticket_reference": {"type": "github_issue", "url": "https://github.com/kuhlman-labs/fishhawk/issues/1057", "id": "kuhlman-labs/fishhawk#1057"},
  "generated_by": {"agent": "claude-code", "model": "claude-opus-4-8", "timestamp": "2026-06-14T00:00:00Z"},
  "summary": "Two questions reuse the same id.",
  "questions": [
    {"id": "dupe", "question": "First?", "recommended_default": "a", "tradeoffs": "x"},
    {"id": "dupe", "question": "Second?", "recommended_default": "b", "tradeoffs": "y"}
  ]
}`)

	w := shipPlanRequest(t, s, runID, stageID, priv, dup, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("clarification_request_invalid")) {
		t.Errorf("error code missing clarification_request_invalid: %s", w.Body.String())
	}
	// An invalid park is the agent's bad output: the stage fails (category-B),
	// it is never parked at awaiting_input.
	for _, c := range rr.transitionStageCalls {
		if c.To == run.StageStateAwaitingInput {
			t.Errorf("invalid clarification was wrongly parked at awaiting_input")
		}
	}
	// No clarification_requested entry for a rejected artifact.
	for _, p := range au.appended {
		if p.Category == "clarification_requested" {
			t.Errorf("rejected clarification should not append a clarification_requested entry")
		}
	}
}

// TestShipPlan_ClarificationRequest_Idempotent confirms a runner retry after a
// successful park is idempotent (#1057): the stage is already awaiting_input, so
// a re-POST of the same sibling returns 200 idempotent with no second audit
// entry and no second transition.
func TestShipPlan_ClarificationRequest_Idempotent(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, _ := newPlanServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)
	body := validClarificationBytes(t)

	w1 := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w1.Code != http.StatusCreated {
		t.Fatalf("first upload status = %d, want 201:\n%s", w1.Code, w1.Body.String())
	}

	w2 := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w2.Code != http.StatusOK {
		t.Fatalf("second upload status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var resp planResponse
	_ = json.NewDecoder(w2.Body).Decode(&resp)
	if !resp.Idempotent {
		t.Error("second clarification upload should be marked idempotent=true")
	}
	if len(au.appended) != 1 {
		t.Errorf("audit entries = %d, want 1 (no second clarification_requested)", len(au.appended))
	}
}

// TestPlanGateEvidence_SurfaceSweepExemptionSeam is the operator-mandated
// binding-condition test (#1544): a serialized plan declaring a
// surface_sweep_exemption is fed through the plan-gate sweep path
// (runSurfaceSweep) and its computed payload is mapped into the plan-review
// evidence via planGateEvidence. It asserts the constructed
// SurfaceSweepEvidence.AppliedExemptions carries the pattern, sibling, and
// reason end-to-end — so a drop or mis-map in server/plan.go's
// planGateEvidence (or in runSurfaceSweep) fails this test rather than
// silently dropping a reviewer-visible exemption.
func TestPlanGateEvidence_SurfaceSweepExemptionSeam(t *testing.T) {
	s, _, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	const (
		statusTemplate = "backend/internal/issuecomment/status_template.go"
		notifier       = "backend/internal/issuecomment/notifier.go"
		reason         = "system-actor render adds no @-mention"
	)
	body := exemptionPlanBody(t,
		[]plan.ScopeFile{{Path: statusTemplate, Operation: plan.FileOpModify}},
		[]plan.SurfaceSweepExemption{
			{Pattern: "actor @-mention render surfaces", Sibling: notifier, Reason: reason},
		},
	)

	// Plan-gate sweep path: compute the payload the handler threads into the
	// plan-review prompt.
	sweep := s.runSurfaceSweep(context.Background(), runRow.ID, runRow.ID, body)
	if sweep == nil {
		t.Fatal("runSurfaceSweep returned nil (fail-open) — expected a computed payload")
	}
	if len(sweep.AppliedExemptions) != 1 {
		t.Fatalf("sweep payload AppliedExemptions = %+v, want 1", sweep.AppliedExemptions)
	}

	// Payload → evidence mapping (the server/plan.go seam under test).
	ev := planGateEvidence(nil, sweep, nil, nil, nil)
	if ev == nil || ev.SurfaceSweep == nil {
		t.Fatalf("planGateEvidence produced no SurfaceSweep evidence: %+v", ev)
	}
	if len(ev.SurfaceSweep.AppliedExemptions) != 1 {
		t.Fatalf("SurfaceSweepEvidence.AppliedExemptions = %+v, want 1 (a drop/mis-map in planGateEvidence)", ev.SurfaceSweep.AppliedExemptions)
	}
	got := ev.SurfaceSweep.AppliedExemptions[0]
	want := prompt.SurfaceSweepExemptionEvidence{
		Pattern: "actor @-mention render surfaces",
		Sibling: notifier,
		Reason:  reason,
	}
	if got != want {
		t.Errorf("applied exemption evidence = %+v, want %+v", got, want)
	}
}

// TestPlanGateEvidence_GeneratedSurfaceSeam is the second half of binding
// approval condition 1 (#3203): it drives the REAL planGateEvidence path
// — a serialized plan through runTestSweep, its computed payload mapped by
// planGateEvidence, that evidence rendered by prompt.Build — and asserts
// the rendered plan-review line names BOTH the derived file and the
// generator. A dropped Generator copy in planGateEvidence fails here at
// the rendered string, not merely at a struct field.
func TestPlanGateEvidence_GeneratedSurfaceSeam(t *testing.T) {
	cf := &contentsFake{dirs: map[string][]string{}}
	s, _, runID := newTestSweepServer(t, cf)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "docs/api/v0.openapi.yaml", Operation: plan.FileOpModify},
	})

	sweep := s.runTestSweep(context.Background(), runID, runID, body)
	if sweep == nil {
		t.Fatal("runTestSweep returned nil (fail-open) — expected a computed payload")
	}
	if len(sweep.Findings) != 1 || sweep.Findings[0].Generator != testSweepGeneratorSiteReference {
		t.Fatalf("sweep payload Findings = %+v, want one finding carrying the site-reference generator", sweep.Findings)
	}

	// Payload -> evidence mapping (the server/plan.go seam under test).
	ev := planGateEvidence(nil, nil, sweep, nil, nil)
	if ev == nil || ev.TestSweep == nil || len(ev.TestSweep.Findings) != 1 {
		t.Fatalf("planGateEvidence produced no TestSweep evidence: %+v", ev)
	}
	if got := ev.TestSweep.Findings[0].Generator; got != testSweepGeneratorSiteReference {
		t.Fatalf("TestSweepFindingEvidence.Generator = %q, want %q (a drop in planGateEvidence)", got, testSweepGeneratorSiteReference)
	}

	// Evidence -> rendered prompt: the line must name the derived file AND
	// the generator, which is what makes the advisory actionable.
	parsedPlan, err := plan.Parse(body)
	if err != nil {
		t.Fatalf("parse plan: %v", err)
	}
	rendered, err := prompt.Build("plan_review", prompt.Trigger{
		Repo:             "x/y",
		ApprovedPlan:     parsedPlan,
		PlanGateEvidence: ev,
	})
	if err != nil {
		t.Fatalf("prompt.Build: %v", err)
	}
	const wantLine = "GENERATED SURFACE NOT IN SCOPE (generated_surface): docs/api/v0.openapi.yaml is a canonical source in scope but these DERIVED files it generates are absent from scope.files: site/src/content/docs/reference/api.md (regenerate with `scripts/gen-site-reference`)"
	if !strings.Contains(rendered, wantLine) {
		t.Errorf("plan-review prompt missing the generated_surface line:\nwant substring: %s\n\ngot:\n%s", wantLine, rendered)
	}
}

// TestPlanGateEvidence_AuditCategorySeam mirrors the generated-surface seam
// test for the #3410 audit-category rule: body → runSurfaceSweep →
// planGateEvidence → prompt.Build(plan_review), asserting the rendered line
// names the pattern, the token, the registry file and the verify-gate test.
// A dropped Category copy in planGateEvidence fails at the rendered string
// (the MISSING SIBLINGS line would render instead).
func TestPlanGateEvidence_AuditCategorySeam(t *testing.T) {
	s, _, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := auditCategoryPlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/server/foo.go", Operation: plan.FileOpModify},
	}, nil)

	sweep := s.runSurfaceSweep(context.Background(), runRow.ID, runRow.ID, body)
	if sweep == nil || len(sweep.Findings) != 1 || sweep.Findings[0].Category != "zz_never_registered_cat" {
		t.Fatalf("runSurfaceSweep = %+v, want one audit-category finding", sweep)
	}

	ev := planGateEvidence(nil, sweep, nil, nil, nil)
	if ev == nil || ev.SurfaceSweep == nil || len(ev.SurfaceSweep.Findings) != 1 {
		t.Fatalf("planGateEvidence produced no SurfaceSweep evidence: %+v", ev)
	}
	if got := ev.SurfaceSweep.Findings[0].Category; got != "zz_never_registered_cat" {
		t.Fatalf("SurfaceSweepFindingEvidence.Category = %q (a drop in planGateEvidence)", got)
	}

	parsedPlan, err := plan.Parse(body)
	if err != nil {
		t.Fatalf("parse plan: %v", err)
	}
	rendered, err := prompt.Build("plan_review", prompt.Trigger{
		Repo:             "x/y",
		ApprovedPlan:     parsedPlan,
		PlanGateEvidence: ev,
	})
	if err != nil {
		t.Fatalf("prompt.Build: %v", err)
	}
	for _, want := range []string{
		"NEW AUDIT CATEGORY (new audit category requires registry)",
		`"zz_never_registered_cat" (audit category "zz_never_registered_cat" named at approach step 1)`,
		"backend/internal/audit/categories.go",
		"TestKnownCategoriesCoversEmittedCategories",
		`{pattern: "new audit category requires registry", sibling: "backend/internal/audit/categories.go"}`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("plan-review prompt missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "MISSING SIBLINGS (new audit category requires registry)") {
		t.Errorf("audit-category finding must not render as a MISSING SIBLINGS line:\n%s", rendered)
	}
}

// TestPlanGateEvidence_ForbiddenCriterionSeam is the #3620 cross-boundary seam
// test: a real plan body → runSurfaceSweep → planGateEvidence → the rendered
// plan-review prompt, asserting the UNENFORCEABLE CRITERION line survives all
// four layers. A dropped ForbiddenPath/ForbiddenPattern copy in
// planGateEvidence fails here (the MISSING SIBLINGS line would render instead)
// while every per-layer unit still passes — this is counterfactual (c)'s
// vehicle.
func TestPlanGateEvidence_ForbiddenCriterionSeam(t *testing.T) {
	s, _, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := forbiddenCriterionPlanBody(t,
		[]plan.ScopeFile{{Path: "backend/internal/server/foo.go", Operation: plan.FileOpModify}},
		[]string{"the workflow gate is wired in `.github/workflows/ci.yml`"}, nil)

	sweep := s.runSurfaceSweep(context.Background(), runRow.ID, runRow.ID, body)
	if sweep == nil || len(sweep.Findings) != 1 || sweep.Findings[0].ForbiddenPattern != ".github/workflows/**" {
		t.Fatalf("runSurfaceSweep = %+v, want one forbidden-criterion finding", sweep)
	}

	ev := planGateEvidence(nil, sweep, nil, nil, nil)
	if ev == nil || ev.SurfaceSweep == nil || len(ev.SurfaceSweep.Findings) != 1 {
		t.Fatalf("planGateEvidence produced no SurfaceSweep evidence: %+v", ev)
	}
	got := ev.SurfaceSweep.Findings[0]
	if got.ForbiddenPattern != ".github/workflows/**" {
		t.Fatalf("SurfaceSweepFindingEvidence.ForbiddenPattern = %q (a drop in planGateEvidence)", got.ForbiddenPattern)
	}
	if got.ForbiddenPath != ".github/workflows/ci.yml" {
		t.Fatalf("SurfaceSweepFindingEvidence.ForbiddenPath = %q (a drop in planGateEvidence)", got.ForbiddenPath)
	}
	// #5499: the fixture's criterion names ci.yml as a change ("is wired
	// in"), so the sweep asserts and the mapping must carry the bit.
	if !sweep.Findings[0].ForbiddenInScope || !got.ForbiddenInScope {
		t.Fatalf("ForbiddenInScope sweep=%v evidence=%v, want true on both (a drop in planGateEvidence)",
			sweep.Findings[0].ForbiddenInScope, got.ForbiddenInScope)
	}

	parsedPlan, err := plan.Parse(body)
	if err != nil {
		t.Fatalf("parse plan: %v", err)
	}
	rendered, err := prompt.Build("plan_review", prompt.Trigger{
		Repo:             "x/y",
		ApprovedPlan:     parsedPlan,
		PlanGateEvidence: ev,
	})
	if err != nil {
		t.Fatalf("prompt.Build: %v", err)
	}
	for _, want := range []string{
		"UNENFORCEABLE CRITERION (acceptance criterion requires a forbidden path)",
		`path ".github/workflows/ci.yml" named at acceptance_criteria[ac-1].statement`,
		`the glob ".github/workflows/**"`,
		`{pattern: "acceptance criterion requires a forbidden path", sibling: ".github/workflows/ci.yml"}`,
		"edit the forbidden governance file by hand in a second one",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("plan-review prompt missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "FORBIDDEN PATH NAMED:") {
		t.Errorf("the asserted seam fixture must not render the advisory:\n%s", rendered)
	}
	if strings.Contains(rendered, "MISSING SIBLINGS (acceptance criterion requires a forbidden path)") {
		t.Errorf("forbidden-criterion finding must not render as a MISSING SIBLINGS line:\n%s", rendered)
	}
}

// stageTransitionSummary reports whether rr recorded a transition of stageID to
// failed carrying FailureCategory B, and whether any advancement transition
// (awaiting_approval or succeeded) was recorded for it.
func stageTransitionSummary(rr *promptRunRepo, stageID uuid.UUID) (failedB, advanced bool) {
	for _, call := range rr.transitionStageCalls {
		if call.StageID != stageID {
			continue
		}
		switch call.To {
		case run.StageStateFailed:
			if call.Completion != nil && call.Completion.FailureCategory != nil &&
				*call.Completion.FailureCategory == run.FailureB {
				failedB = true
			}
		case run.StageStateAwaitingApproval, run.StageStateSucceeded:
			advanced = true
		}
	}
	return failedB, advanced
}

// TestShipPlan_OverCapSplitReject_EndToEnd is the E50 keystone end-to-end matrix
// (#2055 constraint #1): a POST of an over-cap-BY-COUNT monolith (4 scope files
// vs the implement-stage cap of 3) that carries NO split_proposal settles the
// plan stage failed category-B with a plan_review_failed audit entry and NO
// advancement — in ALL THREE over_cap states (omitted, false, true). An
// over-cap plan carrying a valid split_proposal advances; an under-cap plan is
// unaffected. specGatingReviewersWithConstraints declares max_files_changed: 3
// and a gating reviewer that APPROVES, so any advancement in a reject cell would
// prove the count reject failed to fire.
func TestShipPlan_OverCapSplitReject_EndToEnd(t *testing.T) {
	approve := func() *fakePlanReviewer {
		return &fakePlanReviewer{
			verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
			model:   "claude-sonnet-4-6",
		}
	}

	t.Run("over-cap-by-count monolith rejects flag-independently", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			overCap *bool
		}{
			{name: "over_cap omitted", overCap: nil},
			{name: "over_cap false", overCap: boolPtr(false)},
			{name: "over_cap true", overCap: boolPtr(true)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runID, stageID := uuid.New(), uuid.New()
				s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, approve(), specGatingReviewersWithConstraints)
				priv, _ := sf.issue(t, runID)
				body := overCapPlanBodyWithSplit(t, 4, tc.overCap, false) // 4 > cap 3, no split.

				w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
				if w.Code != http.StatusCreated {
					t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
				}

				if n := countAuditCategory(au, "plan_review_failed"); n != 1 {
					t.Errorf("plan_review_failed entries = %d, want 1", n)
				}
				if n := countAuditCategory(au, "plan_reviewed"); n != 0 {
					t.Errorf("plan_reviewed entries = %d, want 0 (the reviewer must be skipped on a server reject)", n)
				}
				failedB, advanced := stageTransitionSummary(rr, stageID)
				if !failedB {
					t.Error("stage was not transitioned to failed category-B")
				}
				if advanced {
					t.Error("stage advanced despite the over-cap reject (must be suppressed)")
				}
			})
		}
	})

	t.Run("over-cap with valid split_proposal advances", func(t *testing.T) {
		runID, stageID := uuid.New(), uuid.New()
		s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, approve(), specGatingReviewersWithConstraints)
		priv, _ := sf.issue(t, runID)
		body := overCapPlanBodyWithSplit(t, 4, nil, true) // 4 > cap 3, WITH split.

		w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}

		if n := countAuditCategory(au, "plan_review_failed"); n != 0 {
			t.Errorf("plan_review_failed entries = %d, want 0 (a valid split must not be rejected)", n)
		}
		if n := countAuditCategory(au, "plan_reviewed"); n != 1 {
			t.Errorf("plan_reviewed entries = %d, want 1 (the reviewer runs on an accepted plan)", n)
		}
		failedB, advanced := stageTransitionSummary(rr, stageID)
		if failedB {
			t.Error("stage was failed-B despite carrying a valid split_proposal")
		}
		if !advanced {
			t.Error("stage did not advance to awaiting_approval despite carrying a valid split_proposal")
		}
	})

	t.Run("under-cap plan unaffected in every over_cap state", func(t *testing.T) {
		// The over_cap:true cell is the #2055-fixup regression guard: an under-cap
		// plan that merely sets the over_cap hint must NOT be rejected by the
		// plan.Parse semanticCheck inside runPlanReviews. Before the fixup, the
		// count-blind over_cap ⇒ split_proposal coupling fired here, emitting a
		// plan_review_failed and skipping the reviewer entirely for a plan the
		// authoritative count gate had already accepted. Asserting the reviewer
		// RAN (plan_reviewed == 1) alongside the no-reject/advance checks pins the
		// regression: with the coupling present the over_cap:true cell would show
		// plan_reviewed == 0 and plan_review_failed == 1.
		for _, tc := range []struct {
			name    string
			overCap *bool
		}{
			{name: "over_cap omitted", overCap: nil},
			{name: "over_cap false", overCap: boolPtr(false)},
			{name: "over_cap true", overCap: boolPtr(true)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runID, stageID := uuid.New(), uuid.New()
				s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, approve(), specGatingReviewersWithConstraints)
				priv, _ := sf.issue(t, runID)
				body := overCapPlanBodyWithSplit(t, 1, tc.overCap, false) // 1 <= cap 3, no split.

				w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
				if w.Code != http.StatusCreated {
					t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
				}

				if n := countAuditCategory(au, "plan_review_failed"); n != 0 {
					t.Errorf("plan_review_failed entries = %d, want 0 for an under-cap plan", n)
				}
				if n := countAuditCategory(au, "plan_reviewed"); n != 1 {
					t.Errorf("plan_reviewed entries = %d, want 1 (the reviewer must run on an accepted under-cap plan)", n)
				}
				failedB, advanced := stageTransitionSummary(rr, stageID)
				if failedB {
					t.Error("under-cap plan must not be failed-B")
				}
				if !advanced {
					t.Error("under-cap plan must advance to awaiting_approval")
				}
			})
		}
	})
}

// TestShipPlan_OverCapIrreducibleReachesApproval is the #2412 CROSS-BOUNDARY
// test: an over-cap-by-count plan (4 scope files vs the implement cap of 3) that
// carries a well-formed irreducible and NO split_proposal is NOT failed
// category-B — it settles at awaiting_approval with a plan_warnings entry that
// carries BOTH the count-derived over-cap advisory AND the irreducible advisory.
// This proves schema acceptance, plan.Parse semantics (irreducible round-trips),
// the reject relaxation (overCapSplitRejection widens on Declared()), and the
// advisory path all agree on ONE artifact — the whole write-side chain the
// separate unit tests exercise in isolation, driven end to end through the real
// handleShipPlan. The unchanged over-cap monolith without either field failing
// category-B is pinned by TestShipPlan_OverCapSplitReject_EndToEnd above.
func TestShipPlan_OverCapIrreducibleReachesApproval(t *testing.T) {
	approve := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, approve, specGatingReviewersWithConstraints)
	priv, _ := sf.issue(t, runID)
	// 4 files > cap 3, carrying a well-formed irreducible and no split_proposal.
	body := overCapIrreducibleBody(t, 4, "the method's receiver base type must live in its own package", "Go receiver rule")

	w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// NOT rejected: the reject relaxation widened the over-cap hard reject into an
	// advisory because irreducible is declared.
	if n := countAuditCategory(au, "plan_review_failed"); n != 0 {
		t.Errorf("plan_review_failed entries = %d, want 0 (irreducible widens the reject)", n)
	}
	if n := countAuditCategory(au, "plan_reviewed"); n != 1 {
		t.Errorf("plan_reviewed entries = %d, want 1 (the reviewer runs on an accepted irreducible plan)", n)
	}
	failedB, advanced := stageTransitionSummary(rr, stageID)
	if failedB {
		t.Error("over-cap irreducible plan must not be failed-B")
	}
	if !advanced {
		t.Error("over-cap irreducible plan must advance to awaiting_approval")
	}

	// The plan_warnings entry carries BOTH advisories.
	entries := planWarningsEntries(t, au)
	if len(entries) != 1 {
		t.Fatalf("plan_warnings entries = %d, want 1", len(entries))
	}
	warns := entries[0].Warnings
	if !hasOverCapWarning(warns, 4, 3) {
		t.Errorf("plan_warnings must carry the count-derived over-cap advisory; got %v", warns)
	}
	foundIrr := false
	for _, wl := range warns {
		if strings.Contains(wl, "IRREDUCIBLE") && strings.Contains(wl, "does NOT make the change landable") {
			foundIrr = true
		}
	}
	if !foundIrr {
		t.Errorf("plan_warnings must carry the irreducible advisory; got %v", warns)
	}
}

// --- applies_to `paths` plan gate, wired end to end (E53.3 / #2226) -------
//
// The unit-level branch matrix lives in applies_to_plan_gate_test.go. These
// two drive the REAL handler so the wiring itself is pinned: a gate that is
// correct but unreachable from handleShipPlan enforces nothing, and every
// unit test would still pass.

// appliesToPlanGateRun seeds a run whose workflow-spec snapshot declares a
// docs-only applies_to and whose gated plan stage is already `running` — the
// post-trace state of the #603 sequence, which is what lets a cleared plan
// advance to the approval gate.
func appliesToPlanGateRun(t *testing.T, rr *recordingOrchestratorRepo, sf *signingFake) (*run.Run, *run.Stage, ed25519.PrivateKey) {
	t.Helper()
	runRow := rr.seedRun()
	runRow.WorkflowID = "guarded"
	runRow.WorkflowSpec = []byte(pathsAppliesToSpec(`"docs/**"`))
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)
	return runRow, planStage, priv
}

// TestShipPlan_AppliesToPathsViolation_FailsB is E2E-2: a plan whose
// scope.files violates the workflow's applies_to `paths` criterion is refused
// at the plan gate through the SAME terminal path the over-cap reject uses —
// a plan_review_failed entry, the stage in failed (category-B) and the run
// advanced to terminal failed rather than stranded, with the stage never
// reaching the approval gate.
//
// The plan ARTIFACT must still be stored: the gate runs after the artifact is
// persisted and audited precisely so the operator can inspect the rejected
// plan via fishhawk_get_plan rather than being told "no" with nothing to read.
func TestShipPlan_AppliesToPathsViolation_FailsB(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow, planStage, priv := appliesToPlanGateRun(t, rr, sf)

	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/server/runs.go", Operation: plan.FileOpModify},
	})
	w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201 (the artifact is stored; the gate rejects after):\n%s", w.Code, w.Body.String())
	}

	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed", got)
	}
	if got := rr.runs[runRow.ID].State; got != run.StateFailed {
		t.Errorf("run state = %q, want failed (the run must not strand)", got)
	}
	if rr.sawTransitionTo(run.StageStateAwaitingApproval) {
		t.Errorf("a plan refused by applies_to must never reach the approval gate\ntransitions: %+v", rr.stageTransitions)
	}
	if len(art.all) != 1 {
		t.Errorf("artifacts = %d, want the rejected plan still stored and readable", len(art.all))
	}

	var failed *audit.ChainAppendParams
	au.mu.Lock()
	for i, e := range au.appended {
		if e.Category == "plan_review_failed" {
			failed = &au.appended[i]
		}
	}
	au.mu.Unlock()
	if failed == nil {
		t.Fatal("want a plan_review_failed audit entry (the reused category — this control adds none)")
	}
	for _, want := range []string{"guarded", "paths", "docs/**", "backend/internal/server/runs.go"} {
		if !strings.Contains(string(failed.Payload), want) {
			t.Errorf("plan_review_failed payload missing %q\ngot: %s", want, failed.Payload)
		}
	}
}

// TestShipPlan_AppliesToPathsSatisfied_AdvancesToGate is the positive control
// for the wiring, and it is the assertion that would catch a gate which
// refuses everything: a docs-only plan under the same docs-only declaration
// clears the gate and the stage advances to the approval gate exactly as it
// would with no applies_to declared at all.
func TestShipPlan_AppliesToPathsSatisfied_AdvancesToGate(t *testing.T) {
	s, rr, _, sf, au := newPlanSequenceServer(t)
	runRow, planStage, priv := appliesToPlanGateRun(t, rr, sf)

	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "docs/ARCHITECTURE.md", Operation: plan.FileOpModify},
		{Path: "docs/METHODOLOGY.md", Operation: plan.FileOpModify},
	})
	w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	if got := rr.stagesByID[planStage.ID].State; got != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (a satisfying plan must clear the gate)", got)
	}
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category == "plan_review_failed" {
			t.Fatalf("a satisfying plan must not produce a plan_review_failed entry: %s", e.Payload)
		}
	}
}

// TestPlanReviewLoop_BlankNoteBackfilled is the plan-stage twin of the
// implement-loop backfill tests (#2555), driving the REAL runPlanReviewLoop:
// both review loops must pass the verdict's free_form into
// persistReviewConcerns, so a plan reviewer that emits a blank-note concern can
// no longer wedge the plan gate with an unactionable item. A plan.go call site
// left on the old signature (or passing "") reddens this on the persisted note.
func TestPlanReviewLoop_BlankNoteBackfilled(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	const freeForm = "The approach step 4 never states how the migration is rolled back."
	rev := &probingReviewer{
		model: "claude-opus-4-8",
		verdict: &planreview.ReviewVerdict{
			Verdict:  planreview.VerdictApproveWithConcerns,
			FreeForm: freeForm,
			// Blank BY CONSTRUCTION — the fixture never calls the control.
			Concerns: []planreview.Concern{{Severity: "medium", Category: "verification", Note: ""}},
		},
	}
	inv := reviewerInvocation{reviewer: rev, provider: "anthropic", specModel: "claude-opus-4-8"}

	s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{inv}, planreview.AuthorityAdvisory, "prompt", "author-model",
		planreview.DefaultReviewBudget, "")

	rows, err := cr.ListByRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("persisted %d plan concerns, want 1", len(rows))
	}
	if strings.TrimSpace(rows[0].Note) == "" {
		t.Fatal("the plan loop persisted a BLANK note — it holds the plan gate open carrying nothing")
	}
	if !strings.Contains(rows[0].Note, concern.MissingNoteMarker) {
		t.Errorf("persisted note = %q, want the synthesized-note marker", rows[0].Note)
	}
	if !strings.Contains(rows[0].Note, freeForm) {
		t.Errorf("persisted note = %q, want the plan review's free_form substance recovered into it", rows[0].Note)
	}
	if rows[0].StageKind != concern.StageKindPlan {
		t.Errorf("stage kind = %q, want %q", rows[0].StageKind, concern.StageKindPlan)
	}
}

// A round that is refused because the stage was reopened delivered nothing, so
// the message stays available to the next reviewer.
func TestRunPlanReviews_RefusedRoundDeliversNothing(t *testing.T) {
	f := newCrewPG(t)
	runID, stageID := uuid.New(), uuid.New()
	s, _, _, au, _ := newPlanServerWithReviewer(t, runID, stageID, &fakePlanReviewer{model: "m"}, specPlanReviewers(1, 0))
	wireCrewIntoReviewServer(t, s, f, au, runID, stageID)
	seedCrewMail(t, f, runID, crewmessage.TypeFinding, crewmessage.RoleReviewer, "x")
	s.cfg.AuditRepo = overtakenAt(s.cfg.AuditRepo, "plan_review_started", stageID)
	s.runPlanReviews(stagepin.With(t.Context(), stageID, 1), runID, stageID, validPlanBytes(t), nil, nil, nil, nil, nil)
	s.waitBackgroundReviews()
	if got := deliveredEntries(t, f, runID); len(got) != 0 {
		t.Errorf("deliveries = %+v, want none", got)
	}
}

// A delivery is appended for the attempt it was rendered for; the audit
// repository compares it under the stage lock.
func TestRecordCrewMessagesDelivered_ComparesTheAttempt(t *testing.T) {
	au := &capturedAppends{}
	s, runID, stageID := New(Config{Addr: "127.0.0.1:0", AuditRepo: au}), uuid.New(), uuid.New()
	for _, pinned := range []bool{true, false} {
		ctx := t.Context()
		if pinned {
			ctx = stagepin.With(ctx, stageID, 1)
		}
		s.recordCrewMessagesDelivered(ctx, runID, stageID, run.StageTypePlan, "plan", []int64{1})
		if n := len(au.got); n == 0 || au.got[n-1].Category != CategoryCrewMessageDelivered || au.got[n-1].CurrentAttemptOnly != pinned {
			t.Errorf("pinned %v: appends = %+v", pinned, au.got)
		}
	}
}

type capturedAppends struct {
	audit.BaseFake
	got []audit.ChainAppendParams
}

func (c *capturedAppends) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	c.got = append(c.got, p)
	return &audit.Entry{}, nil
}

// TestRunPlanReviews_DeliversCrewFindingOncePerRound (E77.7 / #3741): an OPEN
// finding addressed to the reviewer reaches EVERY plan reviewer of the round
// inside the crew quarantine envelope, a finding addressed to the planner
// reaches none, and the round records exactly ONE crew_message_delivered entry
// (resolved per round, not per reviewer) under the plan stage's id.
func TestRunPlanReviews_DeliversCrewFindingOncePerRound(t *testing.T) {
	f := newCrewPG(t)
	runID, stageID := uuid.New(), uuid.New()
	anthropicFake := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	codexFake := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "gpt-5.5"}
	set := fakeReviewerSet{providers: map[string]PlanReviewer{"anthropic": anthropicFake, "codex": codexFake}, def: anthropicFake}
	s, _, _, au, _ := newPlanServerWithReviewerSet(t, runID, stageID, set, specHeterogeneousPlanReviewers(0), nil)
	wireCrewIntoReviewServer(t, s, f, au, runID, stageID)
	seq := seedCrewMail(t, f, runID, crewmessage.TypeFinding, crewmessage.RoleReviewer, "PLANREV-SENTINEL-reviewer")
	seedCrewMail(t, f, runID, crewmessage.TypeFinding, crewmessage.RolePlanner, "PLANREV-SENTINEL-planner")

	s.runPlanReviews(context.Background(), runID, stageID, validPlanBytes(t), nil, nil, nil, nil, nil)
	s.waitBackgroundReviews()

	for name, r := range map[string]*fakePlanReviewer{"anthropic": anthropicFake, "codex": codexFake} {
		r.mu.Lock()
		calls := append([]string(nil), r.calls...)
		r.mu.Unlock()
		if len(calls) != 1 {
			t.Fatalf("%s reviewer invoked %d times, want 1", name, len(calls))
		}
		requireInsideCrewEnvelopes(t, calls[0], "PLANREV-SENTINEL-reviewer")
		if strings.Contains(calls[0], "PLANREV-SENTINEL-planner") {
			t.Errorf("%s plan_review prompt carries the planner's finding", name)
		}
	}
	got := deliveredEntries(t, f, runID)
	if len(got) != 1 {
		t.Fatalf("crew_message_delivered entries = %d, want 1 per round", len(got))
	}
	if !slices.Equal(got[0].SentSequences, []int64{seq}) || got[0].Render != "plan_review" ||
		got[0].StageType != string(run.StageTypeReview) || got[0].RecipientRole != string(crewmessage.RoleReviewer) {
		t.Errorf("delivery = %+v, want [%d] plan_review/review/reviewer", got[0], seq)
	}
}

// (P1, #2797) TestShipPlan_PlanReview_CarriesInjectedDocument drives the REAL
// plan-review build site end to end — POST /v0/runs/{id}/plan →
// runPlanReviews → resolveReviewInjectedDocuments → repodoc resolve against a
// fake forge → audit persistence → prompt render → the reviewer adapter — and
// asserts on the prompt the reviewer actually RECEIVED. The fetcher serves the
// pinned commit's sentinel and a different sentinel at every mutable ref, so
// the only way injBaseContent reaches the reviewer is the injection path.
//
// Counterfactual: delete `trig.InjectedDocuments = injected` at the plan.go
// site — the reviewer prompt loses injBaseContent and this goes RED.
func TestShipPlan_PlanReview_CarriesInjectedDocument(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	rr.getStages[stageID].Type = run.StageTypePlan
	ri := wireReviewInjection(s, seamDecl())
	priv, _ := sf.issue(t, runID)

	if w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), ""); w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	calls := reviewerCalls(reviewer)
	if len(calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(calls))
	}
	assertReviewPromptCarriesInjectedDocument(t, calls[0], prompt.PlanReviewSplitMarker, "PlanReviewSplitMarker")
	assertInjectionAttributedTo(t, au, stageID)
	assertSeamSawReviewedStage(t, ri.seam, stageID, run.StageTypePlan)
	if len(ri.fetcher.refs) == 0 {
		t.Fatal("no document was fetched")
	}
	for _, ref := range ri.fetcher.refs {
		if ref != injPinnedCommit {
			t.Errorf("fetched at ref %q, want the pinned commit %q", ref, injPinnedCommit)
		}
	}
}

// (F1, #2797) TestShipPlan_PlanReview_DocumentResolutionFailure_AdvisorySkipsReviewers:
// a declared document the forge answers not-found for fails CLOSED on the
// advisory plan review — the upload still succeeds (201: the plan artifact is
// stored), but NO reviewer runs on a document-less prompt, no
// plan_review_started is emitted, and plan_review_failed names the path and
// the declaration site. Advisory authority leaves the human gate authoritative,
// so the stage is not failed.
//
// Counterfactual: make the plan.go error branch fall through to the build
// with nil documents — the reviewer is invoked once and this goes RED.
func TestShipPlan_PlanReview_DocumentResolutionFailure_AdvisorySkipsReviewers(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specAdvisoryReviewers)
	rr.getStages[stageID].Type = run.StageTypePlan
	wireReviewInjection(s, missingDecl())
	priv, _ := sf.issue(t, runID)

	if w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), ""); w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	s.waitBackgroundReviews()
	assertReviewFailedClosed(t, reviewer, au, stageID, "plan_review_failed", "plan_review_started", reviewMissingPath, injDeclSite)
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			t.Errorf("advisory document-injection failure failed the stage — the human gate must stay authoritative")
		}
	}
}

// (F2, #2797) TestRunPlanReviews_DocumentResolutionFailure_GatingFailsStage:
// under GATING authority no human gate stands behind the agent verdict, so a
// review that cannot carry its declared document fails the plan stage
// category-B with the truthful plan_review_document_injection_failed reason.
// The assertion reads the COMMITTED stage state back from the run repo after
// the call returns, not the return value alone.
//
// Counterfactual: replace the gating branch's transition + `return true` with
// `return false` — the stage is not failed and this goes RED.
func TestRunPlanReviews_DocumentResolutionFailure_GatingFailsStage(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, _, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	rr.getStages[stageID].Type = run.StageTypePlan
	rr.getStages[stageID].State = run.StageStateDispatched
	wireReviewInjection(s, missingDecl())

	if !s.runPlanReviews(t.Context(), runID, stageID, validPlanBytes(t), nil, nil, nil, nil, nil) {
		t.Error("gating document-injection failure must return true")
	}
	if got := rr.getStages[stageID].State; got != run.StageStateFailed {
		t.Fatalf("plan stage state = %q, want failed", got)
	}
	var found bool
	for _, call := range rr.transitionStageCalls {
		if call.StageID != stageID || call.To != run.StageStateFailed {
			continue
		}
		found = true
		if call.Completion == nil || call.Completion.FailureCategory == nil || *call.Completion.FailureCategory != run.FailureB {
			t.Errorf("failure category = %v, want B", call.Completion)
		}
		if call.Completion == nil || call.Completion.FailureReason == nil ||
			!strings.HasPrefix(*call.Completion.FailureReason, "plan_review_document_injection_failed:") {
			t.Errorf("failure reason = %v, want the plan_review_document_injection_failed prefix", call.Completion)
		}
	}
	if !found {
		t.Error("no failed transition recorded for the plan stage")
	}
	assertReviewFailedClosed(t, reviewer, au, stageID, "plan_review_failed", "plan_review_started", reviewMissingPath)
}

// (F2b, #2797) TestRunPlanReviews_DocumentResolutionFailure_GatingTransitionFailureLogged:
// when the gating fail-closed path's failed-B transition itself errors, the
// failure is still reported as a gating block (true) and the transition error
// is WARN-logged naming the run and stage — never swallowed silently — while no
// reviewer runs and plan_review_failed still records the injection cause.
//
// Counterfactual: drop the `terr != nil` WARN — the log line is absent and this
// goes RED.
func TestRunPlanReviews_DocumentResolutionFailure_GatingTransitionFailureLogged(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, _, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewers)
	var logBuf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	rr.getStages[stageID].Type = run.StageTypePlan
	rr.getStages[stageID].State = run.StageStateDispatched
	rr.transitionStageErr = fmt.Errorf("stage store down")
	wireReviewInjection(s, missingDecl())

	if !s.runPlanReviews(t.Context(), runID, stageID, validPlanBytes(t), nil, nil, nil, nil, nil) {
		t.Error("gating document-injection failure must return true even when the failed-B transition errors")
	}
	var attempted bool
	for _, call := range rr.transitionStageCalls {
		if call.StageID == stageID && call.To == run.StageStateFailed {
			attempted = true
		}
	}
	if !attempted {
		t.Error("no failed-B transition was attempted for the plan stage")
	}
	logs := logBuf.String()
	for _, want := range []string{
		"plan review: transition to failed-B after document injection failure failed",
		"stage store down",
		runID.String(),
		stageID.String(),
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("WARN log missing %q:\n%s", want, logs)
		}
	}
	assertReviewFailedClosed(t, reviewer, au, stageID, "plan_review_failed", "plan_review_started", reviewMissingPath)
}

// ---------------------------------------------------------------------------
// Reviewer personas on the PLAN-review path (ADR-084 / E55.8 / #3753). Shared
// fixtures (personaSpec, newPersonaPlanRun, personaLessPlanPrompt, …) live in
// reviewer_persona_test.go.
// ---------------------------------------------------------------------------

// (R1) GOLDEN byte-identity on the plan path: attaching a persona leaves the
// standard reviewer's prompt byte-identical to a persona-less run, while the
// persona runs on its OWN prompt carrying the remit block (heading + body) and
// the plan. The remit is attributed at the run's admission commit with the
// persona declaration site; plan_review_started counts the persona and names
// it; only the persona's verdict carries `persona`.
//
// Counterfactuals: (a) make the loop hand the persona the SHARED prompt
// (promptFor returning sharedPrompt) — the persona prompt lacks the remit and
// this goes RED; (b) append the remit to trig.InjectedDocuments before the
// standard prompt.Build — the standard prompt differs from the golden and this
// goes RED.
func TestPlanReview_Persona_GoldenStandardPromptAndOwnPersonaPrompt(t *testing.T) {
	golden := personaLessPlanPrompt(t)
	std, persona := approvingFake(), approvingFake()
	p := newPersonaPlanRun(t, personaSpec(personaSpecOpts{attachOn: "plan"}), std, persona)
	if p.review(t) {
		t.Fatal("approving reviewers must not gate")
	}

	stdCalls, perCalls := reviewerCalls(std), reviewerCalls(persona)
	if len(stdCalls) != 1 || len(perCalls) != 1 {
		t.Fatalf("calls: standard %d persona %d, want 1 and 1", len(stdCalls), len(perCalls))
	}
	if stdCalls[0] != golden {
		t.Error("standard reviewer prompt is not byte-identical to the persona-less golden prompt")
	}
	pp := perCalls[0]
	for _, want := range []string{personaRemitHeading, personaRemitBody, planfixture.Valid()["summary"].(string)} {
		if !strings.Contains(pp, want) {
			t.Errorf("persona prompt missing %q", want)
		}
	}
	if strings.Contains(stdCalls[0], personaRemitBody) || strings.Contains(stdCalls[0], personaRemitHeading) {
		t.Error("the remit leaked into the standard reviewer prompt")
	}

	inj := remitInjections(t, p.au)
	if len(inj) != 1 {
		t.Fatalf("remit document_injected entries = %d, want 1", len(inj))
	}
	if inj[0]["declaration_site"] != personaDeclSite || inj[0]["commit"] != personaBaseCommit || inj[0]["base_source"] != "run_admission" {
		t.Errorf("remit attribution = %v, want site %q commit %q base_source run_admission", inj[0], personaDeclSite, personaBaseCommit)
	}
	started := decodeStarted(t, p.au, "plan_review_started")
	if started.ConfiguredAgents != 2 || !slices.Equal(started.Personas, []string{personaTestName}) {
		t.Errorf("plan_review_started = {configured %d personas %v}, want {2 [%s]}", started.ConfiguredAgents, started.Personas, personaTestName)
	}
	var personaVerdicts, standardVerdicts int
	for _, v := range collectPlanReviewed(t, p.au) {
		switch v.Persona {
		case personaTestName:
			personaVerdicts++
		case "":
			standardVerdicts++
		default:
			t.Errorf("unexpected persona %q on a verdict", v.Persona)
		}
	}
	if personaVerdicts != 1 || standardVerdicts != 1 {
		t.Errorf("verdicts: persona %d standard %d, want 1 and 1", personaVerdicts, standardVerdicts)
	}
	if !planreview.Settled(started.ConfiguredAgents, terminalCount(p.au, "plan")) {
		t.Errorf("round not settled: %d terminal entries for configured_agents %d", terminalCount(p.au, "plan"), started.ConfiguredAgents)
	}
}

// (R8) configured_agents counts the persona even when it degrades: the
// started entry says 2 and two terminal entries land.
//
// Counterfactual: emit reviewersCfg.AgentCount() alone — the started entry
// says 1 and this goes RED.
func TestPlanReview_Persona_ConfiguredAgentsCountsPersona(t *testing.T) {
	p := newPersonaPlanRun(t, personaSpec(personaSpecOpts{attachOn: "plan", human: 1}), approvingFake(), approvingFake())
	delete(p.fetcher.files, personaRemitPath)
	p.review(t)
	started := decodeStarted(t, p.au, "plan_review_started")
	if started.ConfiguredAgents != 2 {
		t.Errorf("configured_agents = %d, want 2 (standard + persona)", started.ConfiguredAgents)
	}
	if got := terminalCount(p.au, "plan"); got != 2 {
		t.Errorf("terminal entries = %d, want 2", got)
	}
}

// (Condition 3) the persona's provider EQUALS the standard reviewer's: both
// resolve to the SAME adapter. Terminal entries are matched by COUNT
// (planreview.Settled), not by provider, so the round settles at
// configured_agents == 2 with exactly two verdicts — no dedupe, no
// double-count — and the one adapter sees two distinct prompts.
//
// (C7, E55.10 / #3755) The shared adapter REJECTS on both prompts, keyed by
// whether the prompt carries the remit, each with a DISTINCT concern under the
// SAME model string: both concern sets persist, attributed reviewer_role
// standard vs the persona name, and neither retires the other.
//
// Counterfactual: pass concern.ReviewerRoleStandard at the plan loop's
// persistReviewConcernsAs call — the persona's row is attributed standard:
// RED.
func TestPlanReview_Persona_SharedProviderSettlesAtTwo(t *testing.T) {
	const stdNote, personaNote = "standard finding", "persona finding"
	shared := &keyedReviewer{
		model: "shared-model",
		std: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject, Concerns: []planreview.Concern{
			{Severity: planreview.SeverityHigh, Category: "scope", Note: stdNote},
		}},
		persona: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject, Concerns: []planreview.Concern{
			{Severity: planreview.SeverityHigh, Category: "security", Note: personaNote},
		}},
	}
	p := newPersonaPlanRun(t, personaSpec(personaSpecOpts{attachOn: "plan", personaProvider: "anthropic"}), shared, nil)
	p.s.cfg.PlanReviewers = personaReviewerSet{def: shared, byKey: map[string]PlanReviewer{
		"anthropic/" + personaStdModel:   shared,
		"anthropic/" + personaAgentModel: shared,
	}}
	cr := newFakeConcernRepo()
	p.s.cfg.ConcernRepo = cr
	p.review(t)
	calls := shared.calls
	if len(calls) != 2 {
		t.Fatalf("shared adapter calls = %d, want 2 (standard + persona, no dedupe)", len(calls))
	}
	rows := rowsByNote(t, cr, p.runID)
	if len(rows) != 2 {
		t.Fatalf("persisted concerns = %d, want 2 (one per reviewer)", len(rows))
	}
	for note, role := range map[string]string{stdNote: concern.ReviewerRoleStandard, personaNote: personaTestName} {
		r := rows[note]
		if r == nil || r.ReviewerRole != role || derefStr(r.ReviewerModel) != "shared-model" || r.State != concern.StateRaised {
			t.Errorf("row %q = %+v, want reviewer_role %q, model shared-model, still raised", note, r, role)
		}
	}
	if strings.Contains(calls[0], personaRemitBody) == strings.Contains(calls[1], personaRemitBody) {
		t.Error("want exactly one of the two prompts to carry the remit")
	}
	started := decodeStarted(t, p.au, "plan_review_started")
	verdicts := collectPlanReviewed(t, p.au)
	if started.ConfiguredAgents != 2 || len(verdicts) != 2 || terminalCount(p.au, "plan") != 2 {
		t.Errorf("configured %d verdicts %d terminal %d, want 2/2/2", started.ConfiguredAgents, len(verdicts), terminalCount(p.au, "plan"))
	}
	if !planreview.Settled(started.ConfiguredAgents, terminalCount(p.au, "plan")) {
		t.Error("round not settled")
	}
}

// (R7) Grounding isolation: a grounding-capable standard reviewer and a
// NON-grounded persona. The standard prompt names the exported tree exactly as
// in a persona-less grounded run (grounding is decided over the STANDARD
// invocations only), while the persona's prompt carries the diff-only clause
// and the persona is invoked with no tree.
//
// Counterfactual: drop the ReviewTree* clearing for a non-grounded persona —
// its prompt then claims a tree it cannot read (no DIFF-ONLY clause) and this
// goes RED.
func TestPlanReview_Persona_GroundingIsolation(t *testing.T) {
	repo, headSHA := gitFixtureRepo(t)
	newStd := func() *groundingFakeReviewer {
		return &groundingFakeReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}
	}
	baseStd := newStd()
	base := newPersonaPlanRun(t, personaSpec(personaSpecOpts{}), baseStd, nil)
	base.rr.getRuns[base.runID].WorkingDir = repo
	// Both rounds ground on the recorded plan seed (#4436).
	seedPlanGeneratedSeed(t, base.au, base.runID, base.stageID, headSHA)
	base.review(t)

	std, persona := newStd(), approvingFake()
	p := newPersonaPlanRun(t, personaSpec(personaSpecOpts{attachOn: "plan"}), std, persona)
	p.rr.getRuns[p.runID].WorkingDir = repo
	seedPlanGeneratedSeed(t, p.au, p.runID, p.stageID, headSHA)
	p.review(t)

	if !std.reviewGroundedHit || std.treeDir == "" {
		t.Fatalf("standard reviewer not grounded: hit=%v tree=%q", std.reviewGroundedHit, std.treeDir)
	}
	if std.prompt != baseStd.prompt {
		t.Error("grounded standard prompt differs from the persona-less grounded run")
	}
	const diffOnly = "it is DIFF-ONLY"
	if strings.Contains(std.prompt, diffOnly) {
		t.Error("grounded standard prompt carries the diff-only clause")
	}
	calls := reviewerCalls(persona)
	if len(calls) != 1 || !strings.Contains(calls[0], diffOnly) {
		t.Errorf("non-grounded persona prompt must carry the diff-only clause (calls %d)", len(calls))
	}
}

// (R10) A persona inherits the stage's authority: a persona REJECT under
// gating authority fails the plan stage category-B, while under advisory it
// does not block.
func TestPlanReview_Persona_InheritsGatingAuthority(t *testing.T) {
	for _, tc := range []struct {
		name     string
		human    int
		wantGate bool
	}{
		{"gating", 0, true},
		{"advisory", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			persona := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject}, model: "persona"}
			p := newPersonaPlanRun(t, personaSpec(personaSpecOpts{attachOn: "plan", human: tc.human}), approvingFake(), persona)
			if got := p.review(t); got != tc.wantGate {
				t.Errorf("runPlanReviews = %v, want %v", got, tc.wantGate)
			}
			failed := false
			for _, c := range p.rr.transitionStageCalls {
				if c.StageID == p.stageID && c.To == run.StageStateFailed && c.Completion != nil &&
					c.Completion.FailureCategory != nil && *c.Completion.FailureCategory == run.FailureB {
					failed = true
				}
			}
			if failed != tc.wantGate {
				t.Errorf("stage failed-B = %v, want %v", failed, tc.wantGate)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Review conventions on the PLAN-review path (E55.3 / #2244): selection from
// the run's admission change + the plan's scope paths, resolution at the run's
// admission commit, the supplemental prompt section, and the ingest-time
// severity clamp. Fetcher/resolver fixtures (rcFetcher, admCommits,
// admCommitA) live in document_injection_test.go.
// ---------------------------------------------------------------------------

const (
	pcName    = "pc"
	pcPath    = "docs/conventions/pc.md"
	pcContent = "PC-CONVENTION-SENTINEL: every new exported func carries a doc comment."
)

// pcConventionSpec renders a v2 workflow spec declaring ONE review convention
// `pc` at pcPath (capLine is a "    severity_cap: <cap>\n" line or "" for
// uncapped; appliesTo is an indented applies_to block or "" for
// unconditional; optional adds required: false), selected on the plan stage,
// whose reviewers carry `human` human approvers.
func pcConventionSpec(capLine, appliesTo string, optional bool, human int) []byte {
	conv := "  " + pcName + ":\n    path: " + pcPath + "\n" + capLine + appliesTo
	if optional {
		conv += "    required: false\n"
	}
	return []byte("version: \"2\"\nreview_conventions:\n" + conv +
		"workflows:\n  feature_change:\n    stages:\n" +
		"      - id: plan\n        type: plan\n        executor:\n          agent: claude-code\n" +
		"        produces:\n          - artifact: plan\n            schema: standard_v1\n" +
		fmt.Sprintf("        reviewers:\n          human: %d\n          agents:\n            - provider: anthropic\n          conventions: [%s]\n", human, pcName))
}

// pcPlanRun is a plan-review server whose run row carries a convention spec
// and a recorded admission commit, with the resolver wired to a fetcher that
// serves pcPath ONLY at that commit, a concern store, and a WARN log buffer.
type pcPlanRun struct {
	s        *Server
	au       *auditFake
	rr       *promptRunRepo
	cr       *fakeConcernRepo
	ff       *rcFetcher
	logs     *bytes.Buffer
	reviewer *fakePlanReviewer
	runID    uuid.UUID
	stageID  uuid.UUID
}

func newPCPlanRun(t *testing.T, specBytes []byte, reviewer *fakePlanReviewer) *pcPlanRun {
	t.Helper()
	runID, stageID := uuid.New(), uuid.New()
	s, _, _, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specBytes)
	logs := &bytes.Buffer{}
	s.cfg.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	rr.getStages[stageID].Type = run.StageTypePlan
	rr.getStages[stageID].State = run.StageStateDispatched
	rr.getRuns[runID].DocumentBaseCommit = strPtr(admCommitA)
	ff := &rcFetcher{files: map[string]string{pcPath + "@" + admCommitA: pcContent}}
	s.cfg.DocumentResolver = &repodoc.Resolver{Fetcher: ff, Commits: &admCommits{}}
	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr
	return &pcPlanRun{s: s, au: au, rr: rr, cr: cr, ff: ff, logs: logs, reviewer: reviewer, runID: runID, stageID: stageID}
}

// review runs the REAL runPlanReviews and waits for a detached loop.
func (p *pcPlanRun) review(t *testing.T) bool {
	t.Helper()
	got := p.s.runPlanReviews(t.Context(), p.runID, p.stageID, validPlanBytes(t), nil, nil, nil, nil, nil)
	p.s.waitBackgroundReviews()
	return got
}

// stageFailed reports whether a failed transition was recorded for the stage.
func (p *pcPlanRun) stageFailed() bool {
	for _, c := range p.rr.transitionStageCalls {
		if c.StageID == p.stageID && c.To == run.StageStateFailed {
			return true
		}
	}
	return false
}

// highRepoConventionReject is a reviewer verdict resting entirely on ONE high
// repo_convention concern naming pcName.
func highRepoConventionReject() *planreview.ReviewVerdict {
	return &planreview.ReviewVerdict{
		Verdict: planreview.VerdictReject,
		Concerns: []planreview.Concern{{
			Severity:   planreview.SeverityHigh,
			Category:   planreview.RepoConventionConcernCategory,
			Convention: pcName,
			Note:       "a.go adds an exported func with no doc comment, against the pc convention",
		}},
	}
}

// pcAppliesToScopedPath matches a.go — a path planfixture.Valid() scopes — and
// nothing else, so the convention is selected ONLY through the plan's scope
// paths (planGateScopePaths), never unconditionally.
const pcAppliesToScopedPath = "    applies_to:\n      paths: [\"a.go\"]\n"

// TestRunPlanReviews_ReviewConventions_EndToEnd drives the cross-boundary path
// spec -> selection (admission change + plan scope paths) -> resolution at the
// admission commit -> prompt -> reviewer -> ingest clamp -> plan_reviewed audit
// payload -> concern store -> gating decision, through the REAL runPlanReviews.
// A GATING reviewer returns reject resting on one HIGH repo_convention concern.
//
// Rows: a low-capped convention (the plan's row) clamps it to low; a
// medium-capped one clamps it to MEDIUM — which isolates the round wiring,
// because the zero (no-conventions) round would clamp to low; both downgrade
// the reject to approve_with_concerns (verdict_clamped_from=reject) so the
// gating stage is NOT failed.
//
// Mechanism: the fetcher serves the convention only at the admission commit,
// and applies_to matches only the plan's scoped path a.go.
// Counterfactuals: delete the ClampConventionSeverities call -> the reject
// stands and the stage fails (RED); pass reviewConventionRound{} instead of
// round -> the medium row clamps to low (RED); delete trig.ReviewConventions
// -> the prompt lacks the section (RED); pass nil paths instead of
// planGateScopePaths -> nothing is selected (RED); delete the
// VerdictClampedFrom stamp -> RED on the payload.
func TestRunPlanReviews_ReviewConventions_EndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name    string
		capLine string
		wantSev planreview.ConcernSeverity
		capWord string
	}{
		{"low cap", "    severity_cap: low\n", planreview.SeverityLow, "low"},
		{"medium cap isolates the round wiring", "    severity_cap: medium\n", planreview.SeverityMedium, "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviewer := &fakePlanReviewer{verdict: highRepoConventionReject(), model: "claude-sonnet-4-6"}
			p := newPCPlanRun(t, pcConventionSpec(tc.capLine, pcAppliesToScopedPath, false, 0), reviewer)

			if p.review(t) {
				t.Fatal("a reject resting only on a clamped high must not gate the plan stage")
			}
			if p.stageFailed() {
				t.Fatal("the gating plan stage was failed — the ingest clamp did not run before the gating decision")
			}

			// The captured prompt carries the section AFTER the criteria,
			// outside the cached prefix, with its provenance line.
			calls := reviewerCalls(reviewer)
			if len(calls) != 1 {
				t.Fatalf("reviewer calls = %d, want 1", len(calls))
			}
			pr := calls[0]
			heading := "### " + prompt.ReviewConventionsHeading
			split := strings.Index(pr, prompt.PlanReviewSplitMarker)
			crit := strings.Index(pr, "### Review criteria")
			sec := strings.Index(pr, heading)
			body := strings.Index(pr, pcContent)
			if split < 0 || crit < 0 || sec < 0 || body < 0 {
				t.Fatalf("prompt indices: split=%d criteria=%d section=%d body=%d — want all present", split, crit, sec, body)
			}
			if split >= crit || crit >= sec || sec >= body {
				t.Errorf("ordering: split=%d < criteria=%d < section=%d < body=%d violated", split, crit, sec, body)
			}
			for _, want := range []string{
				"#### Convention " + pcName + " (severity cap: " + tc.capWord + ")",
				"Supplied by the repository at " + pcPath + "@" + admCommitA,
			} {
				if !strings.Contains(pr, want) {
					t.Errorf("prompt missing %q", want)
				}
			}

			// plan_reviewed carries the clamped verdict and severity.
			got := collectPlanReviewed(t, p.au)
			if len(got) != 1 {
				t.Fatalf("plan_reviewed entries = %d, want 1", len(got))
			}
			pl := got[0]
			if pl.Verdict != planreview.VerdictApproveWithConcerns || pl.VerdictClampedFrom != planreview.VerdictReject {
				t.Errorf("payload verdict = %q clamped_from %q, want approve_with_concerns / reject", pl.Verdict, pl.VerdictClampedFrom)
			}
			if len(pl.Concerns) != 1 || pl.Concerns[0].Severity != tc.wantSev || pl.Concerns[0].SeverityClampedFrom != planreview.SeverityHigh {
				t.Errorf("payload concerns = %+v, want one %s concern clamped from high", pl.Concerns, tc.wantSev)
			}
			if reviewer.verdict.Verdict != planreview.VerdictReject {
				t.Errorf("the clamp wrote the reviewer's own verdict value (now %q)", reviewer.verdict.Verdict)
			}

			// The concern store holds the CLAMPED severity.
			rows, err := p.cr.ListByRun(t.Context(), p.runID)
			if err != nil {
				t.Fatalf("ListByRun: %v", err)
			}
			if len(rows) != 1 || rows[0].Severity != string(tc.wantSev) {
				t.Errorf("persisted concerns = %d (first severity %q), want one %s row", len(rows), firstSeverity(rows), tc.wantSev)
			}

			// Attributed as review_conventions.pc at the admission commit.
			inj := auditFakeEntries(p.au, "document_injected")
			if len(inj) != 1 {
				t.Fatalf("document_injected entries = %d, want 1", len(inj))
			}
			var ip map[string]any
			if err := json.Unmarshal(inj[0].Payload, &ip); err != nil {
				t.Fatalf("decode document_injected: %v", err)
			}
			if site, _ := ip["declaration_site"].(string); !strings.Contains(site, "review_conventions."+pcName) {
				t.Errorf("declaration_site = %q, want review_conventions.%s", site, pcName)
			}
			if !slices.Equal(p.ff.calls, []string{pcPath + "@" + admCommitA}) {
				t.Errorf("fetches = %v, want exactly the convention at the admission commit", p.ff.calls)
			}

			// Each clamp is WARN-logged with the run id and category.
			logs := p.logs.String()
			for _, want := range []string{"review-convention concern severity clamped at ingest", p.runID.String(), planreview.RepoConventionConcernCategory} {
				if !strings.Contains(logs, want) {
					t.Errorf("WARN log missing %q:\n%s", want, logs)
				}
			}
		})
	}
}

func firstSeverity(rows []*concern.Concern) string {
	if len(rows) == 0 {
		return ""
	}
	return rows[0].Severity
}

// TestRunPlanReviews_ReviewConventions_AdvisoryCarriesRound: the DETACHED
// advisory loop receives the same round as the gating one — a medium-capped
// convention clamps a high to medium (the zero round would give low) and the
// payload records verdict_clamped_from.
//
// Counterfactual: pass reviewConventionRound{} at the advisory call site -> the
// concern clamps to low and this goes RED.
func TestRunPlanReviews_ReviewConventions_AdvisoryCarriesRound(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: highRepoConventionReject(), model: "claude-sonnet-4-6"}
	p := newPCPlanRun(t, pcConventionSpec("    severity_cap: medium\n", "", false, 1), reviewer)
	if p.review(t) {
		t.Fatal("advisory review must never gate")
	}
	got := collectPlanReviewed(t, p.au)
	if len(got) != 1 {
		t.Fatalf("plan_reviewed entries = %d, want 1", len(got))
	}
	if len(got[0].Concerns) != 1 || got[0].Concerns[0].Severity != planreview.SeverityMedium {
		t.Errorf("advisory concerns = %+v, want one medium (the rendered cap)", got[0].Concerns)
	}
	if got[0].VerdictClampedFrom != planreview.VerdictReject {
		t.Errorf("verdict_clamped_from = %q, want reject", got[0].VerdictClampedFrom)
	}
}

// TestRunPlanReviews_ReviewConventions_UncappedRejectStillGates: an UNCAPPED
// convention leaves the reviewer's high standing, so the gating reject stands
// and fails the stage — the clamp lowers only what a cap bounds.
//
// Counterfactual: pass reviewConventionRound{} instead of round -> the zero
// round clamps the high to low, the reject is downgraded and the stage is not
// failed (RED).
func TestRunPlanReviews_ReviewConventions_UncappedRejectStillGates(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: highRepoConventionReject(), model: "claude-sonnet-4-6"}
	p := newPCPlanRun(t, pcConventionSpec("", "", false, 0), reviewer)
	if !p.review(t) {
		t.Error("an uncapped convention's high reject must still gate")
	}
	if !p.stageFailed() {
		t.Error("the gating plan stage was not failed on an unclamped reject")
	}
	got := collectPlanReviewed(t, p.au)
	if len(got) != 1 || got[0].Verdict != planreview.VerdictReject || got[0].VerdictClampedFrom != "" {
		t.Errorf("payload = %+v, want an unclamped reject", got)
	}
}

// TestRunPlanReviews_ReviewConventions_NoMatchRendersNothing: a convention whose
// applies_to matches none of the plan's scoped paths renders no section,
// triggers ZERO fetches and writes no document_injected entry.
func TestRunPlanReviews_ReviewConventions_NoMatchRendersNothing(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}
	p := newPCPlanRun(t, pcConventionSpec("    severity_cap: low\n", "    applies_to:\n      paths: [\"nomatch/**\"]\n", false, 0), reviewer)
	if p.review(t) {
		t.Fatal("an approving review must not gate")
	}
	calls := reviewerCalls(reviewer)
	if len(calls) != 1 {
		t.Fatalf("reviewer calls = %d, want 1", len(calls))
	}
	if strings.Contains(calls[0], prompt.ReviewConventionsHeading) || strings.Contains(calls[0], pcContent) {
		t.Error("a convention matching nothing rendered into the plan-review prompt")
	}
	if len(p.ff.calls) != 0 {
		t.Errorf("fetches = %v, want none", p.ff.calls)
	}
	if n := len(auditFakeEntries(p.au, "document_injected")); n != 0 {
		t.Errorf("document_injected entries = %d, want 0", n)
	}
}

// TestRunPlanReviews_RequiredConventionMissing_GatingFailsStage: a REQUIRED
// convention absent at the admission commit fails the gating plan review
// LOUDLY — zero reviewer invocations, no plan_review_started, a
// plan_review_failed reason naming review_convention_missing with the path and
// the declaration site, and the stage failed category-B. An OPTIONAL one
// absent at the commit is skipped (the reviewer runs on a prompt with no
// section) with a document_injection_degraded optional_document_missing entry.
//
// Mechanism: the fetcher serves nothing at all, so the only difference
// between the rows is the convention's required flag.
// Counterfactual: treat a required convention as optional (the shared core's
// conv.Required branch) -> the reviewer runs once and the stage is not failed
// (RED on the reviewer count).
func TestRunPlanReviews_RequiredConventionMissing_GatingFailsStage(t *testing.T) {
	t.Run("required", func(t *testing.T) {
		reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}
		p := newPCPlanRun(t, pcConventionSpec("    severity_cap: low\n", "", false, 0), reviewer)
		delete(p.ff.files, pcPath+"@"+admCommitA)

		if !p.review(t) {
			t.Error("a required convention missing at the admission commit must gate")
		}
		if n := len(reviewerCalls(reviewer)); n != 0 {
			t.Fatalf("reviewer invocations = %d, want 0", n)
		}
		var failedB bool
		for _, c := range p.rr.transitionStageCalls {
			if c.StageID == p.stageID && c.To == run.StageStateFailed && c.Completion != nil &&
				c.Completion.FailureCategory != nil && *c.Completion.FailureCategory == run.FailureB &&
				c.Completion.FailureReason != nil && strings.HasPrefix(*c.Completion.FailureReason, "plan_review_document_injection_failed:") {
				failedB = true
			}
		}
		if !failedB {
			t.Error("no failed-B transition with the plan_review_document_injection_failed reason")
		}
		if n := len(auditFakeEntries(p.au, "plan_review_started")); n != 0 {
			t.Errorf("plan_review_started entries = %d, want 0", n)
		}
		failed := auditFakeEntries(p.au, "plan_review_failed")
		if len(failed) != 1 {
			t.Fatalf("plan_review_failed entries = %d, want 1", len(failed))
		}
		var fp planreview.ReviewFailedPayload
		if err := json.Unmarshal(failed[0].Payload, &fp); err != nil {
			t.Fatalf("decode plan_review_failed: %v", err)
		}
		for _, want := range []string{reviewDocumentInjectionFailedPrefix + ": " + reviewConventionMissingPrefix, pcPath, "review_conventions." + pcName, admCommitA} {
			if !strings.Contains(fp.Reason, want) {
				t.Errorf("plan_review_failed reason %q missing %q", fp.Reason, want)
			}
		}
		if n := len(auditFakeEntries(p.au, "document_injected")); n != 0 {
			t.Errorf("document_injected entries = %d, want 0", n)
		}
	})
	t.Run("optional", func(t *testing.T) {
		reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}
		p := newPCPlanRun(t, pcConventionSpec("    severity_cap: low\n", "", true, 0), reviewer)
		delete(p.ff.files, pcPath+"@"+admCommitA)

		if p.review(t) {
			t.Error("an optional convention missing at the admission commit must not gate")
		}
		calls := reviewerCalls(reviewer)
		if len(calls) != 1 {
			t.Fatalf("reviewer invocations = %d, want 1", len(calls))
		}
		if strings.Contains(calls[0], prompt.ReviewConventionsHeading) {
			t.Error("a missing optional convention rendered a conventions section")
		}
		deg := rcDegradedReasons(t, p.au)
		if len(deg) != 1 || deg[0]["reason"] != repodoc.WithheldReasonOptionalDocumentMissing {
			t.Errorf("document_injection_degraded = %v, want one optional_document_missing entry", deg)
		}
	})
}

// TestRunPlanReviews_NoConventions_NoConventionAuditTrace (approval condition 3
// of #2244): a plan review on a spec declaring NO review_conventions, with a
// resolver wired, writes no document_injected entry naming review_conventions.*
// and no optional_document_missing degradation — the audit rows GET
// /v0/runs/{id}/audit serves for such a run carry no convention trace — and the
// reviewer's prompt has no conventions section.
func TestRunPlanReviews_NoConventions_NoConventionAuditTrace(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "m"}
	p := newPCPlanRun(t, specGatingReviewers, reviewer)
	if p.review(t) {
		t.Fatal("an approving review must not gate")
	}
	calls := reviewerCalls(reviewer)
	if len(calls) != 1 || strings.Contains(calls[0], prompt.ReviewConventionsHeading) {
		t.Fatalf("reviewer calls = %d / conventions heading present — want 1 call with no section", len(calls))
	}
	if len(p.ff.calls) != 0 {
		t.Errorf("fetches = %v, want none", p.ff.calls)
	}
	p.au.mu.Lock()
	defer p.au.mu.Unlock()
	for _, e := range p.au.appended {
		if e.Category == "document_injected" && strings.Contains(string(e.Payload), "review_conventions.") {
			t.Errorf("document_injected names a review convention: %s", e.Payload)
		}
		if e.Category == "document_injection_degraded" && strings.Contains(string(e.Payload), repodoc.WithheldReasonOptionalDocumentMissing) {
			t.Errorf("unexpected optional_document_missing degradation: %s", e.Payload)
		}
	}
}

// TestPlanReviewLoop_NoConventionsRendered_ClampsConventionCategoriesToLow
// (approval condition 2 of #2244): with ZERO conventions rendered (the
// no-conventions runPlanReviewLoop round), a reviewer that nonetheless emits a
// high conventions_override_attempt, repo_convention or conventions_file_modified
// concern has each clamped to low, never left unclamped, and each clamp is
// WARN-logged with the run id and category; a standard-category high is
// untouched, so the reject it rests on stands.
//
// Counterfactual: delete the ClampConventionSeverities call -> the three stay
// high in the payload and the store (RED).
func TestPlanReviewLoop_NoConventionsRendered_ClampsConventionCategoriesToLow(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	logs := &bytes.Buffer{}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr,
		Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	runID, stageID := uuid.New(), uuid.New()
	convCats := []string{
		planreview.ConventionsOverrideAttemptConcernCategory,
		planreview.RepoConventionConcernCategory,
		planreview.ConventionsFileModifiedConcernCategory,
	}
	v := &planreview.ReviewVerdict{Verdict: planreview.VerdictReject}
	for _, c := range convCats {
		v.Concerns = append(v.Concerns, planreview.Concern{Severity: planreview.SeverityHigh, Category: c, Note: "n " + c})
	}
	v.Concerns = append(v.Concerns, planreview.Concern{Severity: planreview.SeverityHigh, Category: "verification", Note: "standard high"})
	rev := &fakePlanReviewer{verdict: v, model: "gpt-5.5"}

	if !s.runPlanReviewLoop(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityGating, "prompt", "", s.cfg.ReviewBudget, "") {
		t.Error("the standard-category high must keep the reject standing")
	}

	var payload planreview.PlanReviewedPayload
	var found bool
	for _, e := range au.appended {
		if e.Category == "plan_reviewed" {
			if err := json.Unmarshal(e.Payload, &payload); err != nil {
				t.Fatalf("decode plan_reviewed: %v", err)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("no plan_reviewed entry")
	}
	if payload.Verdict != planreview.VerdictReject || payload.VerdictClampedFrom != "" {
		t.Errorf("verdict = %q clamped_from %q, want an unclamped reject", payload.Verdict, payload.VerdictClampedFrom)
	}
	want := map[string]planreview.ConcernSeverity{
		convCats[0]: planreview.SeverityLow, convCats[1]: planreview.SeverityLow, convCats[2]: planreview.SeverityLow,
		"verification": planreview.SeverityHigh,
	}
	for _, c := range payload.Concerns {
		if c.Severity != want[c.Category] {
			t.Errorf("payload concern %s severity = %q, want %q", c.Category, c.Severity, want[c.Category])
		}
	}
	rows, err := cr.ListByRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("persisted concerns = %d, want 4", len(rows))
	}
	for _, r := range rows {
		if r.Severity != string(want[r.Category]) {
			t.Errorf("persisted %s severity = %q, want %q", r.Category, r.Severity, want[r.Category])
		}
	}
	if v.Concerns[0].Severity != planreview.SeverityHigh || v.Verdict != planreview.VerdictReject {
		t.Error("the clamp wrote the reviewer's own verdict value")
	}
	lg := logs.String()
	for _, w := range append([]string{runID.String(), `"no_conventions_rendered":true`}, convCats...) {
		if !strings.Contains(lg, w) {
			t.Errorf("WARN log missing %q:\n%s", w, lg)
		}
	}
}

// TestShipPlan_NewArchitecturalDecision_OnePlanWarning is the CROSS-BOUNDARY
// test for E78.4 / #3748: POST /v0/runs/{run_id}/plan with a plan carrying
// new_architectural_decision exercises schema validation in the backend's
// embedded mirror, the ship path, and runPlanWarnings into the audit chain. It
// asserts 201 and exactly one plan_warnings row whose single warning names the
// summary, rationale and ADR ids. A second POST whose declaration omits
// rationale is refused 400 plan_invalid naming new_architectural_decision and
// rationale.
func TestShipPlan_NewArchitecturalDecision_OnePlanWarning(t *testing.T) {
	decl := func() map[string]any {
		return map[string]any{
			"rationale":        "introduces a durable crew message bus",
			"related_adrs":     []any{"ADR-082", "#3728"},
			"decision_summary": "crew messages move to a durable queue",
		}
	}

	t.Run("accepted with one advisory", func(t *testing.T) {
		runID, stageID := uuid.New(), uuid.New()
		s, sf, _, au, _ := newPlanServer(t, runID, stageID)
		priv, _ := sf.issue(t, runID)
		m := planfixture.Valid(func(m map[string]any) {
			m["new_architectural_decision"] = decl()
		})
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}

		w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		entries := planWarningsEntries(t, au)
		if len(entries) != 1 || len(entries[0].Warnings) != 1 {
			t.Fatalf("plan_warnings entries = %+v, want exactly one row with one warning", entries)
		}
		for _, want := range []string{"NEW ARCHITECTURAL DECISION", "crew messages move to a durable queue", "introduces a durable crew message bus", "ADR-082", "#3728"} {
			if !strings.Contains(entries[0].Warnings[0], want) {
				t.Errorf("warning missing %q: %q", want, entries[0].Warnings[0])
			}
		}
	})

	t.Run("missing rationale refused", func(t *testing.T) {
		runID, stageID := uuid.New(), uuid.New()
		s, sf, ar, au, rr := newPlanServer(t, runID, stageID)
		rr.getStages[stageID] = &run.Stage{ID: stageID, RunID: runID, State: run.StageStateRunning}
		priv, _ := sf.issue(t, runID)
		d := decl()
		delete(d, "rationale")
		m := planfixture.Valid(func(m map[string]any) {
			m["new_architectural_decision"] = d
		})
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}

		w := shipPlanRequest(t, s, runID, stageID, priv, body, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
		}
		got := w.Body.String()
		for _, want := range []string{"plan_invalid", "new_architectural_decision", "rationale"} {
			if !strings.Contains(got, want) {
				t.Errorf("400 body missing %q:\n%s", want, got)
			}
		}
		if len(ar.all) != 0 {
			t.Errorf("artifacts = %d, want 0 on a refused plan", len(ar.all))
		}
		if entries := planWarningsEntries(t, au); len(entries) != 0 {
			t.Errorf("plan_warnings entries = %d, want 0 on a refused plan", len(entries))
		}
	})
}

// --- Plan-upload decomposition / split_proposal exclusivity (#5392 PP1(a)) ---

// uploadExclusivityPaths returns n distinct scope paths for the upload
// exclusivity fixtures.
func uploadExclusivityPaths(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{"path": fmt.Sprintf("backend/internal/pkg%02d/file.go", i), "operation": "modify"}
	}
	return out
}

// uploadExclusivityBody returns a SCHEMA-valid plan body over four paths
// carrying an identical two-entry decomposition and/or split_proposal (the
// #5392 shape when both are set). plan.Validate admits it either way, so on the
// upload path only plan.CheckDecompositionSplitExclusive decides.
func uploadExclusivityBody(t *testing.T, decomposition, split bool) []byte {
	t.Helper()
	files := uploadExclusivityPaths(4)
	m := planfixture.Valid(func(m map[string]any) {
		m["scope"] = map[string]any{"files": files}
		if decomposition {
			m["decomposition"] = map[string]any{
				"rationale": "over the implement budget",
				"sub_plans": []any{
					map[string]any{
						"title": "Slice A", "scope_hint": "first half",
						"scope":                        map[string]any{"files": files[:2]},
						"predicted_runtime_minutes":    10,
						"predicted_runtime_confidence": "medium",
					},
					map[string]any{
						"title": "Slice B", "scope_hint": "second half",
						"scope":                        map[string]any{"files": files[2:]},
						"depends_on":                   []any{0},
						"predicted_runtime_minutes":    10,
						"predicted_runtime_confidence": "medium",
					},
				},
			}
		}
		if split {
			m["split_proposal"] = map[string]any{
				"rationale": "over the file cap by count",
				"phases": []any{
					map[string]any{"title": "Slice A", "scope_hint": "first half", "scope": map[string]any{"files": files[:2]}},
					map[string]any{"title": "Slice B", "scope_hint": "second half", "scope": map[string]any{"files": files[2:]}, "depends_on": []any{0}},
				},
			}
		}
	})
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Validate(body); err != nil {
		t.Fatalf("fixture must be schema-valid so only the exclusivity guard decides: %v", err)
	}
	return body
}

// exclusivityUploadRows returns the decoded plan_decomposition_with_split_proposal
// payloads the audit fake captured.
func exclusivityUploadRows(t *testing.T, au *auditFake) []map[string]any {
	t.Helper()
	return auditPayloadsByCategory(t, au, planDecompositionWithSplitProposalCode)
}

// decodeUploadRefusal decodes the error envelope of an upload refusal.
func decodeUploadRefusal(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var resp struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v\n%s", err, w.Body.String())
	}
	return resp.Error.Code, resp.Error.Details
}

// seedGatelessPlanSequence seeds a run with a gateless plan stage (seq 0,
// running, RequiresApproval=false) and a pending implement stage (seq 1)
// behind it on the sequence server. With no upload guard, a stored plan on
// this shape settles the plan stage succeeded and Orchestrator.Advance
// dispatches the implement stage — the #5392 gateless hole.
func seedGatelessPlanSequence(t *testing.T, rr *recordingOrchestratorRepo) (*run.Run, *run.Stage, *run.Stage) {
	t.Helper()
	runRow := rr.seedRun()
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateRunning)
	planStage.RequiresApproval = false
	implStage := rr.seedStage(runRow.ID, 1, run.StageStatePending)
	implStage.Type = run.StageTypeImplement
	return runRow, planStage, implStage
}

// assertUploadExclusivityRefused asserts the committed state every
// carries-both upload refusal leaves: the 422 code and counts, NO plan
// artifact, NO plan_generated row, NO sweep rows, exactly one
// plan_decomposition_with_split_proposal row with channel plan_upload whose
// retry_scheduled is wantRetry, the plan stage NOT succeeded, and the
// implement stage never dispatched.
func assertUploadExclusivityRefused(t *testing.T, w *httptest.ResponseRecorder, rr *recordingOrchestratorRepo, art *fakeArtifactRepo, au *storingAuditFake, planStage, implStage *run.Stage, wantRetry bool) {
	t.Helper()
	// Committed state first, so a missing guard reddens on what it let
	// through (a stored artifact, a settled stage, a dispatched implement),
	// not only on the status code.
	arts, _ := art.ListForStage(context.Background(), planStage.ID)
	if len(arts) != 0 {
		t.Errorf("plan artifacts stored = %d, want 0: a refused plan is never stored", len(arts))
	}
	if got := rr.stagesByID[planStage.ID].State; got == run.StageStateSucceeded {
		t.Errorf("plan stage state = succeeded; a refused plan must never settle the gateless stage")
	}
	if rr.sawTransitionTo(run.StageStateSucceeded) {
		t.Errorf("a stage transitioned to succeeded on a refused upload")
	}
	if got := rr.stagesByID[implStage.ID].State; got == run.StageStateDispatched || got == run.StageStateRunning || got == run.StageStateSucceeded {
		t.Errorf("implement stage state = %q; the implement stage must not be dispatched behind a refused plan", got)
	}
	for _, cat := range []string{"plan_generated", categoryPlanScopePrecheck, categoryPlanSurfaceSweep,
		categoryPlanTestSweep, categoryPlanScopeRegression, categoryPlanAdvisorySweepSkipped, "plan_reviewed", "plan_review_failed"} {
		if n := countPlanAudit(au.appended, cat); n != 0 {
			t.Errorf("%s rows = %d, want 0 on a refused upload", cat, n)
		}
	}

	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	code, details := decodeUploadRefusal(t, w)
	if code != planDecompositionWithSplitProposalCode {
		t.Errorf("code = %q, want %s", code, planDecompositionWithSplitProposalCode)
	}
	if details["sub_plan_count"] != float64(2) || details["split_phase_count"] != float64(2) {
		t.Errorf("details counts = %v/%v, want 2/2", details["sub_plan_count"], details["split_phase_count"])
	}
	if details["stage_id"] != planStage.ID.String() {
		t.Errorf("details.stage_id = %v, want %s", details["stage_id"], planStage.ID)
	}
	if e, _ := details["error"].(string); !strings.Contains(e, "mutually exclusive") {
		t.Errorf("details.error = %q, want the exclusivity message", e)
	}
	if got, present := details["retry_scheduled"]; wantRetry && got != true {
		t.Errorf("details.retry_scheduled = %v, want true", got)
	} else if !wantRetry && present {
		t.Errorf("details.retry_scheduled = %v, want absent on the fail-B path", got)
	}

	rows := exclusivityUploadRows(t, au.auditFake)
	if len(rows) != 1 {
		t.Fatalf("plan_decomposition_with_split_proposal rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if row["channel"] != "plan_upload" {
		t.Errorf("row channel = %v, want plan_upload", row["channel"])
	}
	if row["stage_id"] != planStage.ID.String() || row["sub_plan_count"] != float64(2) || row["split_phase_count"] != float64(2) {
		t.Errorf("row = %v, want stage_id %s and counts 2/2", row, planStage.ID)
	}
	if row["retry_scheduled"] != wantRetry {
		t.Errorf("row retry_scheduled = %v, want %v (the ACTUAL retry outcome, QQ2)", row["retry_scheduled"], wantRetry)
	}
}

// TestShipPlan_DecompositionWithSplitProposal_Gateless_Refused pins the #5392
// PP1(a) upload refusal on a GATELESS plan stage (RequiresApproval=false, no
// reviewers): the hole a parse-only rule left open. Subtest (a) is the granted
// #646 retry (422 retry_scheduled, a plan_schema_retry row carrying the
// exclusivity message, the stage re-opened); (b) is the exhausted budget (422,
// the stage failed-B). Both assert the plan_decomposition_with_split_proposal
// row's retry_scheduled equals the actual outcome (QQ2). With the guard
// neutralized the plan is stored (201), the stage settles succeeded and the
// implement stage dispatches.
func TestShipPlan_DecompositionWithSplitProposal_Gateless_Refused(t *testing.T) {
	t.Run("retry granted", func(t *testing.T) {
		s, rr, art, sf, au := newPlanSequenceServer(t)
		runRow, planStage, implStage := seedGatelessPlanSequence(t, rr)
		priv, _ := sf.issue(t, runRow.ID)

		w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, uploadExclusivityBody(t, true, true), "")
		assertUploadExclusivityRefused(t, w, rr, art, au, planStage, implStage, true)

		retries, _ := au.ListForRunByCategory(context.Background(), runRow.ID, "plan_schema_retry")
		if len(retries) != 1 {
			t.Fatalf("plan_schema_retry rows = %d, want 1 (the shared #646 budget)", len(retries))
		}
		var rp map[string]any
		_ = json.Unmarshal(retries[0].Payload, &rp)
		if ve, _ := rp["validation_error"].(string); !strings.Contains(ve, "mutually exclusive") {
			t.Errorf("plan_schema_retry validation_error = %q, want the exclusivity message fed back", ve)
		}
		if got := rr.stagesByID[planStage.ID].State; got == run.StageStateFailed {
			t.Errorf("plan stage state = failed; a granted retry re-opens it")
		}
	})

	t.Run("retry refused, budget exhausted", func(t *testing.T) {
		s, rr, art, sf, au := newPlanSequenceServer(t)
		runRow, planStage, implStage := seedGatelessPlanSequence(t, rr)
		priv, _ := sf.issue(t, runRow.ID)
		seedSchemaRetryEntry(t, au, runRow.ID, planStage.ID, "prior validation error")

		w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, uploadExclusivityBody(t, true, true), "")
		assertUploadExclusivityRefused(t, w, rr, art, au, planStage, implStage, false)

		st := rr.stagesByID[planStage.ID]
		if st.State != run.StageStateFailed {
			t.Errorf("plan stage state = %q, want failed (budget exhausted → fail-B)", st.State)
		}
		if st.FailureCategory == nil || *st.FailureCategory != run.FailureB {
			t.Errorf("plan stage failure category = %v, want B", st.FailureCategory)
		}
		if st.FailureReason == nil || !strings.HasPrefix(*st.FailureReason, planDecompositionWithSplitProposalCode+": ") {
			t.Errorf("plan stage failure reason = %v, want the %s: prefix", st.FailureReason, planDecompositionWithSplitProposalCode)
		}
	})

	t.Run("row append failure does not lift the refusal", func(t *testing.T) {
		s, rr, art, sf, au := newPlanSequenceServer(t)
		runRow, planStage, implStage := seedGatelessPlanSequence(t, rr)
		priv, _ := sf.issue(t, runRow.ID)
		au.appendErrCategory = planDecompositionWithSplitProposalCode

		w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, uploadExclusivityBody(t, true, true), "")
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("status = %d, want 422 even when the audit row fails to append:\n%s", w.Code, w.Body.String())
		}
		if code, _ := decodeUploadRefusal(t, w); code != planDecompositionWithSplitProposalCode {
			t.Errorf("code = %q, want %s", code, planDecompositionWithSplitProposalCode)
		}
		if arts, _ := art.ListForStage(context.Background(), planStage.ID); len(arts) != 0 {
			t.Errorf("plan artifacts stored = %d, want 0", len(arts))
		}
		if got := rr.stagesByID[implStage.ID].State; got != run.StageStatePending {
			t.Errorf("implement stage state = %q, want pending", got)
		}
	})

	t.Run("one field alone is stored", func(t *testing.T) {
		for _, tc := range []struct {
			name                 string
			decomposition, split bool
		}{{"decomposition only", true, false}, {"split_proposal only", false, true}} {
			t.Run(tc.name, func(t *testing.T) {
				s, rr, art, sf, au := newPlanSequenceServer(t)
				runRow, planStage, _ := seedGatelessPlanSequence(t, rr)
				priv, _ := sf.issue(t, runRow.ID)
				w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, uploadExclusivityBody(t, tc.decomposition, tc.split), "")
				if w.Code != http.StatusCreated {
					t.Fatalf("status = %d, want 201 (one field alone is valid):\n%s", w.Code, w.Body.String())
				}
				if arts, _ := art.ListForStage(context.Background(), planStage.ID); len(arts) != 1 {
					t.Errorf("plan artifacts stored = %d, want 1", len(arts))
				}
				if n := len(exclusivityUploadRows(t, au.auditFake)); n != 0 {
					t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0", n)
				}
			})
		}
	})
}

// TestShipPlan_DecompositionWithSplitProposal_GatingReviewerOnly_Refused pins
// the upload refusal on a plan stage gated by agent reviewers only (agent>0,
// human=0, RequiresApproval=false) with an APPROVING reviewer wired. Without
// the guard the plan is stored, runPlanReviews' plan.Parse rejects it and
// records plan_review_failed, which settles the review gate unblocked, so the
// stage settles succeeded and the implement stage dispatches. With the guard
// the reviewers are never reached.
func TestShipPlan_DecompositionWithSplitProposal_GatingReviewerOnly_Refused(t *testing.T) {
	s, rr, art, sf, au := newPlanSequenceServer(t)
	runRow, planStage, implStage := seedGatelessPlanSequence(t, rr)
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specGatingReviewers
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s.cfg.PlanReviewers = singleReviewerSet{reviewer}
	priv, _ := sf.issue(t, runRow.ID)

	w := shipPlanRequest(t, s, runRow.ID, planStage.ID, priv, uploadExclusivityBody(t, true, true), "")
	assertUploadExclusivityRefused(t, w, rr, art, au, planStage, implStage, true)

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 0 {
		t.Errorf("reviewer calls = %d, want 0: a refused plan never reaches review", len(reviewer.calls))
	}
}

// TestRefusePlanDecompositionSplit_DecodeFailure_FailsClosedAsPlanInvalid pins
// the guard's fail-closed decode leg: a non-*plan.SemanticError from
// plan.CheckDecompositionSplitExclusive (unreachable on schema-valid bytes)
// routes through refusePlanInvalid as 400 plan_invalid, never a pass, and
// writes no plan_decomposition_with_split_proposal row.
func TestRefusePlanDecompositionSplit_DecodeFailure_FailsClosedAsPlanInvalid(t *testing.T) {
	s, rr, _, _, au := newPlanSequenceServer(t)
	runRow, planStage, _ := seedGatelessPlanSequence(t, rr)
	decodeErr := plan.CheckDecompositionSplitExclusive([]byte(`{"decomposition":"not-an-object"}`))
	if decodeErr == nil {
		t.Fatal("CheckDecompositionSplitExclusive accepted a non-object decomposition")
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	w := httptest.NewRecorder()
	s.refusePlanDecompositionSplit(w, req, runRow.ID, planStage.ID, []byte(`{}`), decodeErr)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if code, _ := decodeUploadRefusal(t, w); code != "plan_invalid" {
		t.Errorf("code = %q, want plan_invalid", code)
	}
	if n := len(exclusivityUploadRows(t, au.auditFake)); n != 0 {
		t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0 on the decode leg", n)
	}
}

// soleKindPlanWriterAllowList names the non-test files allowed to build an
// artifact.CreateParams whose Kind is NOT a constant artifact.Kind* selector
// (#5392 QQ7). devfixtures/apply.go is the dev-only fixture seeder: it writes
// whatever kind a fixture file names, and it is not a serving path.
var soleKindPlanWriterAllowList = map[string]bool{
	"devfixtures/apply.go": true,
}

// TestPlanArtifactCreate_SoleWriterIsGuarded is the #5392 sole-writer pin. It
// sweeps every non-test .go file under backend/internal and asserts:
//   - exactly ONE artifact.CreateParams composite literal sets
//     Kind: artifact.KindPlan, and it lies in handleShipPlan;
//   - every artifact.CreateParams literal outside the allow-list sets Kind,
//     through a constant artifact.Kind* selector (a computed Kind could be
//     KindPlan at run time), and none is positional (QQ7);
//   - no code outside the allow-list assigns .Kind on an identifier bound to
//     an artifact.CreateParams (a literal, &literal, new(), a var of that type
//     or a parameter) after construction (QQ7);
//   - handleShipPlan calls plan.CheckDecompositionSplitExclusive from an if
//     statement directly in its body (so unconditionally) at a source position
//     BEFORE its ArtifactRepo.Create call.
//
// This is what makes the orchestrator's #5222 fan-out guard a backstop for
// plans stored before the rule only: handleShipPlan is the sole serving-path
// KindPlan writer and it refuses the shape. A new plan writer, or the guard
// moved after Create, turns this RED.
func TestPlanArtifactCreate_SoleWriterIsGuarded(t *testing.T) {
	const artifactImport = "github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	const planImport = "github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	root := ".."
	fset := token.NewFileSet()

	type planWriter struct {
		file, fn string
		pos      token.Pos
	}
	var kindPlanWriters []planWriter
	var violations []string
	var shipPlanFn *ast.FuncDecl
	var shipPlanFile *ast.File

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		inArtifactPkg := f.Name.Name == "artifact" && strings.HasPrefix(rel, "artifact/")
		artName := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == artifactImport {
				artName = "artifact"
				if imp.Name != nil {
					artName = imp.Name.Name
				}
			}
		}
		if artName == "" && !inArtifactPkg {
			return nil
		}
		isArtifactSel := func(e ast.Expr, prefix string) (string, bool) {
			switch x := e.(type) {
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && artName != "" && id.Name == artName && strings.HasPrefix(x.Sel.Name, prefix) {
					return x.Sel.Name, true
				}
			case *ast.Ident:
				if inArtifactPkg && strings.HasPrefix(x.Name, prefix) {
					return x.Name, true
				}
			}
			return "", false
		}
		for _, decl := range f.Decls {
			fd, _ := decl.(*ast.FuncDecl)
			fnName := ""
			if fd != nil {
				fnName = fd.Name.Name
				if rel == "server/plan.go" && fnName == "handleShipPlan" {
					shipPlanFn, shipPlanFile = fd, f
				}
			}
			// A CreateParams VARIABLE whose Kind is assigned after
			// construction bypasses the literal check, so collect every
			// identifier this declaration binds to a CreateParams (a literal,
			// &literal, new(), a var of that type or a parameter) and flag any
			// assignment to its .Kind (#5392 QQ7). Per-declaration names, so
			// shadowing over-approximates, which only errs toward RED.
			isCPType := func(e ast.Expr) bool {
				if st, ok := e.(*ast.StarExpr); ok {
					e = st.X
				}
				name, ok := isArtifactSel(e, "CreateParams")
				return ok && name == "CreateParams"
			}
			isCPValue := func(e ast.Expr) bool {
				switch x := e.(type) {
				case *ast.CompositeLit:
					return x.Type != nil && isCPType(x.Type)
				case *ast.UnaryExpr:
					if cl, ok := x.X.(*ast.CompositeLit); ok && x.Op == token.AND {
						return cl.Type != nil && isCPType(cl.Type)
					}
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && len(x.Args) == 1 {
						return isCPType(x.Args[0])
					}
				}
				return false
			}
			cpVars := map[string]bool{}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					if len(x.Lhs) != len(x.Rhs) {
						return true
					}
					for i, rhs := range x.Rhs {
						if id, ok := x.Lhs[i].(*ast.Ident); ok && isCPValue(rhs) {
							cpVars[id.Name] = true
						}
					}
				case *ast.ValueSpec:
					for i, nm := range x.Names {
						if (x.Type != nil && isCPType(x.Type)) || (i < len(x.Values) && isCPValue(x.Values[i])) {
							cpVars[nm.Name] = true
						}
					}
				case *ast.Field:
					if isCPType(x.Type) {
						for _, nm := range x.Names {
							cpVars[nm.Name] = true
						}
					}
				}
				return true
			})
			ast.Inspect(decl, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok || soleKindPlanWriterAllowList[rel] {
					return true
				}
				for _, lhs := range as.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Kind" {
						continue
					}
					if id, ok := sel.X.(*ast.Ident); ok && cpVars[id.Name] {
						violations = append(violations, fmt.Sprintf("%s (%s): assignment to %s.Kind on an artifact.CreateParams; set Kind in the literal through a constant artifact.Kind* selector", fset.Position(as.Pos()), fnName, id.Name))
					}
				}
				return true
			})
			ast.Inspect(decl, func(n ast.Node) bool {
				cl, ok := n.(*ast.CompositeLit)
				if !ok || cl.Type == nil {
					return true
				}
				if name, ok := isArtifactSel(cl.Type, "CreateParams"); !ok || name != "CreateParams" {
					return true
				}
				where := fmt.Sprintf("%s (%s)", fset.Position(cl.Pos()), fnName)
				var kindExpr ast.Expr
				for _, el := range cl.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						violations = append(violations, where+": positional artifact.CreateParams literal; key every field so Kind is checkable")
						return true
					}
					if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Kind" {
						kindExpr = kv.Value
					}
				}
				if kindExpr == nil {
					// A literal without a Kind key could have its Kind set
					// later (p.Kind = artifact.KindPlan), so it is a
					// violation outside the allow-list (#5392 QQ7).
					if !soleKindPlanWriterAllowList[rel] {
						violations = append(violations, where+": artifact.CreateParams literal without a Kind key; set Kind in the literal through a constant artifact.Kind* selector")
					}
					return true
				}
				kindName, constant := isArtifactSel(kindExpr, "Kind")
				if !constant {
					if !soleKindPlanWriterAllowList[rel] {
						violations = append(violations, where+": artifact.CreateParams Kind is not a constant artifact.Kind* selector; a computed Kind could write a KindPlan artifact unguarded")
					}
					return true
				}
				if kindName == "KindPlan" {
					kindPlanWriters = append(kindPlanWriters, planWriter{file: rel, fn: fnName, pos: cl.Pos()})
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk backend/internal: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
	if len(kindPlanWriters) != 1 {
		t.Fatalf("artifact.CreateParams literals with Kind: artifact.KindPlan = %d (%v), want exactly 1 (handleShipPlan): "+
			"a new KindPlan writer must call plan.CheckDecompositionSplitExclusive before Create (#5392)", len(kindPlanWriters), kindPlanWriters)
	}
	w := kindPlanWriters[0]
	if w.file != "server/plan.go" || w.fn != "handleShipPlan" {
		t.Fatalf("the KindPlan writer is %s in %s, want handleShipPlan in server/plan.go", w.fn, w.file)
	}
	if shipPlanFn == nil {
		t.Fatal("handleShipPlan not found in server/plan.go")
	}

	planName := "plan"
	for _, imp := range shipPlanFile.Imports {
		if strings.Trim(imp.Path.Value, `"`) == planImport && imp.Name != nil {
			planName = imp.Name.Name
		}
	}
	isGuardCall := func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "CheckDecompositionSplitExclusive" {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == planName
	}
	guardPos := token.NoPos
	for _, stmt := range shipPlanFn.Body.List {
		ifs, ok := stmt.(*ast.IfStmt)
		if !ok || ifs.Init == nil {
			continue
		}
		ast.Inspect(ifs.Init, func(n ast.Node) bool {
			if isGuardCall(n) && guardPos == token.NoPos {
				guardPos = n.Pos()
			}
			return true
		})
	}
	if guardPos == token.NoPos {
		t.Fatal("handleShipPlan does not call plan.CheckDecompositionSplitExclusive from an if statement directly in its body; the upload guard must be unconditional (#5392 PP1)")
	}
	if guardPos >= w.pos {
		t.Errorf("plan.CheckDecompositionSplitExclusive (%s) is not before the KindPlan ArtifactRepo.Create (%s): a refused plan would be stored",
			fset.Position(guardPos), fset.Position(w.pos))
	}
}

// TestShipPlan_ParseInvalidPlan_RecordsEverySweepSkip is the ship-level #5392
// HH6/PP2 pin: a SCHEMA-valid but Parse-invalid plan (one file scoped into two
// slices, which checkCrossSliceSharedFiles rejects) shipped as a REVISE pass
// with every sweep's preconditions met records a plan_advisory_sweep_skipped
// note for EVERY advisory sweep that runs on the path, and no row of any
// sweep's own category. The token set must EQUAL all four, so deleting any one
// sweep's recordAdvisorySweepSkipped call turns this RED. The existing
// plan_review_failed row (the reviewer's Parse failure) is still recorded.
func TestShipPlan_ParseInvalidPlan_RecordsEverySweepSkip(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-sonnet-4-6",
	}
	s, sf, ar, au, rr := newPlanServerWithReviewer(t, runID, stageID, reviewer, specGatingReviewersWithConstraints)
	// test_sweep reaches Parse only with a GitHub client and an installation.
	instID := int64(42)
	rr.getRuns[runID].InstallationID = &instID
	s.cfg.GitHub = newTestSweepGitHub(t, &contentsFake{dirs: map[string][]string{}})
	// scope_regression reaches Parse only on a REVISE pass with a base: seed a
	// prior plan artifact and a plan_revised row, and expose the plan stage so
	// loadApprovedPlanForRun resolves the base.
	planStage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateRunning}
	rr.getStages[stageID] = planStage
	if rr.stagesByRunID == nil {
		rr.stagesByRunID = map[uuid.UUID][]*run.Stage{}
	}
	rr.stagesByRunID[runID] = []*run.Stage{planStage}
	sv := "standard_v1"
	if _, err := ar.Create(context.Background(), artifact.CreateParams{
		StageID: stageID, Kind: artifact.KindPlan, SchemaVersion: &sv,
		Content: validPlanBytes(t), ContentHash: "revise-base",
	}); err != nil {
		t.Fatalf("seed base plan artifact: %v", err)
	}
	humanKind := audit.ActorKind("human")
	if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, StageID: &stageID, Category: CategoryPlanRevised, ActorKind: &humanKind,
		Payload: json.RawMessage(`{"conditions":"keep everything else"}`),
	}); err != nil {
		t.Fatalf("seed plan_revised: %v", err)
	}
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, sharedFileDecompositionBody(t), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (schema-valid; only plan.Parse rejects it):\n%s", w.Code, w.Body.String())
	}

	got := map[string]int{}
	for _, p := range auditPayloadsByCategory(t, au, categoryPlanAdvisorySweepSkipped) {
		sweep, _ := p["sweep"].(string)
		got[sweep]++
		if p["skipped"] != "parse_error" {
			t.Errorf("%s note skipped = %v, want parse_error", sweep, p["skipped"])
		}
		if e, _ := p["error"].(string); !strings.Contains(e, "scoped by multiple slices") {
			t.Errorf("%s note error = %q, want the Parse failure", sweep, e)
		}
	}
	want := map[string]int{
		advisorySweepScopePrecheck:   1,
		advisorySweepSurfaceSweep:    1,
		advisorySweepTestSweep:       1,
		advisorySweepScopeRegression: 1,
	}
	if !maps.Equal(got, want) {
		t.Errorf("plan_advisory_sweep_skipped sweep tokens = %v, want exactly %v (every advisory sweep on the ship path)", got, want)
	}
	for _, cat := range []string{categoryPlanScopePrecheck, categoryPlanSurfaceSweep, categoryPlanTestSweep, categoryPlanScopeRegression} {
		if n := countPlanAudit(au.appended, cat); n != 0 {
			t.Errorf("%s rows = %d, want 0: a skipped sweep writes no row of its own category", cat, n)
		}
	}
	failed := auditPayloadsByCategory(t, au, "plan_review_failed")
	if len(failed) != 1 {
		t.Fatalf("plan_review_failed rows = %d, want 1", len(failed))
	}
	if r, _ := failed[0]["reason"].(string); !strings.Contains(r, "scoped by multiple slices") {
		t.Errorf("plan_review_failed reason = %q, want the shared-file Parse failure", r)
	}
}

// TestShipPlan_TerminalStageRefused_409NoSideEffects pins #5601: once a plan
// stage is terminal (succeeded, failed, cancelled, or superseded), uploading a
// new plan is refused with 409 stage_terminal before any artifact or audit row
// is created, while a byte-identical retry of the already-stored artifact still
// returns 200 idempotent:true.
//
// COUNTERFACTUAL: delete the stage.State.IsTerminal() guard in handleShipPlan —
// uploading a distinct plan onto a succeeded plan stage returns 201 and creates
// a second unreviewed plan artifact → RED.
func TestShipPlan_TerminalStageRefused_409NoSideEffects(t *testing.T) {
	// Build two distinct valid plans so the second upload has a different hash.
	planA := validPlanBytes(t)
	mB := planfixture.Valid()
	mB["summary"] = "Replacement plan smuggled after approval"
	planB, err := json.Marshal(mB)
	if err != nil {
		t.Fatal(err)
	}

	for _, terminalState := range []run.StageState{
		run.StageStateSucceeded,
		run.StageStateFailed,
		run.StageStateCancelled,
		run.StageStateSuperseded,
	} {
		t.Run(string(terminalState), func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			s, sf, ar, au, rr := newPlanServer(t, runID, stageID)
			priv, _ := sf.issue(t, runID)

			// Upload planA while the stage is running (normal path unchanged).
			rr.getStages[stageID].State = run.StageStateRunning
			w1 := shipPlanRequest(t, s, runID, stageID, priv, planA, "")
			if w1.Code != http.StatusCreated {
				t.Fatalf("initial upload status = %d, want 201:\n%s", w1.Code, w1.Body.String())
			}
			artifactsBefore := len(ar.all)
			auditsBefore := len(au.appended)
			transitionsBefore := len(rr.transitionStageCalls)

			// Move the stage to the terminal state under test.
			rr.getStages[stageID].State = terminalState

			// New plan upload (planB) → 409 stage_terminal, zero side effects.
			wNew := shipPlanRequest(t, s, runID, stageID, priv, planB, "")
			if wNew.Code != http.StatusConflict {
				t.Fatalf("new upload on %s stage: status = %d, want 409:\n%s", terminalState, wNew.Code, wNew.Body.String())
			}
			var env errorEnvelope
			if err := json.Unmarshal(wNew.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode error envelope: %v", err)
			}
			if env.Error.Code != "stage_terminal" {
				t.Errorf("error code = %q, want stage_terminal", env.Error.Code)
			}
			if got := env.Error.Details["stage_id"]; got != stageID.String() {
				t.Errorf("details.stage_id = %v, want %s", got, stageID)
			}
			if got := env.Error.Details["state"]; got != string(terminalState) {
				t.Errorf("details.state = %v, want %s", got, terminalState)
			}
			if len(ar.all) != artifactsBefore {
				t.Errorf("artifacts = %d, want %d (no new artifact on refusal)", len(ar.all), artifactsBefore)
			}
			if len(au.appended) != auditsBefore {
				t.Errorf("audit entries = %d, want %d (no audit row on refusal)", len(au.appended), auditsBefore)
			}
			if len(rr.transitionStageCalls) != transitionsBefore {
				t.Errorf("transitions = %d, want %d (no stage transition on refusal)", len(rr.transitionStageCalls), transitionsBefore)
			}

			// Byte-identical retry (planA) → 200 idempotent:true unchanged.
			wRetry := shipPlanRequest(t, s, runID, stageID, priv, planA, "")
			if wRetry.Code != http.StatusOK {
				t.Fatalf("idempotent retry on %s stage: status = %d, want 200:\n%s", terminalState, wRetry.Code, wRetry.Body.String())
			}
			var resp planResponse
			if err := json.Unmarshal(wRetry.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode retry response: %v", err)
			}
			if !resp.Idempotent {
				t.Errorf("idempotent retry response Idempotent = false, want true")
			}
			if len(ar.all) != artifactsBefore {
				t.Errorf("artifacts after retry = %d, want %d", len(ar.all), artifactsBefore)
			}
		})
	}
}

type failingArtifactHashRepo struct {
	*fakeArtifactRepo
	getByHashErr error
}

func (f *failingArtifactHashRepo) GetByHash(_ context.Context, _ uuid.UUID, _ string) (*artifact.Artifact, error) {
	return nil, f.getByHashErr
}

// TestShipPlan_TerminalStageHashLookupError_500 pins fail-closed behavior when
// GetByHash returns an unexpected error on a terminal plan stage.
func TestShipPlan_TerminalStageHashLookupError_500(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, au, rr := newPlanServer(t, runID, stageID)
	s.cfg.ArtifactRepo = &failingArtifactHashRepo{fakeArtifactRepo: ar, getByHashErr: errors.New("db unavailable")}
	rr.getStages[stageID].State = run.StageStateSucceeded
	priv, _ := sf.issue(t, runID)

	w := shipPlanRequest(t, s, runID, stageID, priv, validPlanBytes(t), "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 0 || len(au.appended) != 0 {
		t.Errorf("expected zero side effects; artifacts=%d audits=%d", len(ar.all), len(au.appended))
	}
}

func (f *watchClearanceRouteFixture) clearanceUpload(t *testing.T, stage *run.Stage, body []byte) func() *httptest.ResponseRecorder {
	t.Helper()
	priv, _ := f.signing.issue(t, f.subject.ID)
	sig := hex.EncodeToString(ed25519.Sign(priv, signing.ComputeMessage(body)))
	path := fmt.Sprintf("/v0/runs/%s/plan?stage_id=%s", f.subject.ID, stage.ID)
	return func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+f.token)
		req.Header.Set("X-Fishhawk-Signature", sig)
		w := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(w, req)
		return w
	}
}

func (f *watchClearanceRouteFixture) clearanceResponse(t *testing.T, w *httptest.ResponseRecorder, stageID uuid.UUID) planResponse {
	t.Helper()
	var response planResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &response) != nil ||
		response.Idempotent || response.StageID != stageID || response.SchemaVersion != "standard_v1" ||
		strings.Contains(w.Body.String(), "clearance") {
		t.Fatalf("stored plan response %d %s", w.Code, w.Body)
	}
	stored, err := f.art.Get(t.Context(), response.ID)
	if err != nil || stored.StageID != stageID || response.ContentHash != sha256Hex(stored.Content) {
		t.Fatalf("response %+v does not name stored plan: %v", response, err)
	}
	return response
}

// The notification runs after settlement and before clearance. Return a
// different plan on a later lookup, and change the stage object the notifier
// received, to distinguish the original event from either later view.
type clearanceReplacedPlan struct {
	pageClassRecorder
	replace func(context.Context, *run.Stage)
}

func (n *clearanceReplacedPlan) NotifyPlanReady(ctx context.Context, _ uuid.UUID, stage *run.Stage, _ *plan.Plan) error {
	n.replace(ctx, stage)
	return nil
}

func TestWatchClearanceRoutes_Plan(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		targets      int
	}{
		{"ten targets", "automatic_holds_unavailable", 10},
		{"eleven targets", "target_overflow", 11},
		{"reciprocal hold", "reciprocal_hold_present", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", true)
			stage := f.rr.seedStage(f.subject.ID, 0, run.StageStateRunning)
			stage.RequiresApproval = true
			for range tc.targets {
				peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("p/shared.go"))
				if tc.targets == 1 {
					f.seedUntilMergedHold(t, peer.ID, 1, f.subject.ID)
				}
			}
			post := f.clearanceUpload(t, stage, scopePlanBody(t, mkScope("p/shared.go").Files))
			f.clearanceResponse(t, post(), stage.ID)
			// answer also rejects any appended hold or delay.
			a := f.answer(t, stage.ID, "", "hold_recommended", tc.reason)
			if len(a.LiveTargets) != min(10, tc.targets) || a.Overflow != max(0, tc.targets-10) || len(a.CodeOverlaps) != tc.targets {
				t.Fatalf("wrong plan targets %+v", a)
			}
		})
	}
	t.Run("refused write", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		stage := f.rr.seedStage(f.subject.ID, 0, run.StageStateRunning)
		stage.RequiresApproval = true
		f.s.issueNotifier = &clearanceReplacedPlan{replace: func(ctx context.Context, settled *run.Stage) {
			// Simulate a refused write without changing the fake's subsequent read.
			_ = stagepin.Check(ctx, settled.ID, 2)
		}}
		w := f.clearanceUpload(t, stage, validPlanBytes(t))()
		if w.Code != http.StatusConflict || countAuditCategory(f.au, CategoryWatchClearanceAnswered)+len(f.au.globalAppended) != 0 {
			t.Fatalf("overtaken upload: status %d, notices %d", w.Code, len(f.au.globalAppended))
		}
	})
	for _, name := range []string{"reopened after last write", "missing after last write"} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", true)
			f.clearanceListings(func(context.Context, string) (string, error) { return "[]", nil })
			var logs bytes.Buffer
			f.s.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
			stage := f.rr.seedStage(f.subject.ID, 0, run.StageStateRunning)
			stage.RequiresApproval = true
			f.s.issueNotifier = &clearanceReplacedPlan{replace: func(_ context.Context, settled *run.Stage) {
				if name == "missing after last write" {
					delete(f.rr.stagesByID, settled.ID)
					return
				}
				settled.State, settled.Execution = run.StageStatePending, 2
			}}
			f.clearanceResponse(t, f.clearanceUpload(t, stage, validPlanBytes(t))(), stage.ID)
			if name == "missing after last write" {
				if got := countAuditCategory(f.au, CategoryWatchClearanceAnswered); got != 1 {
					t.Errorf("answers = %d, want 1 (see docs/review.md)", got)
				}
				var warning map[string]string
				if json.Unmarshal(logs.Bytes(), &warning) != nil || len(warning) != 5 || warning["level"] != "WARN" ||
					warning["msg"] != "watch clearance: could not read plan stage" ||
					warning["run_id"] != f.subject.ID.String() || warning["stage_id"] != stage.ID.String() {
					t.Errorf("want one warning with run and stage only, got %s", logs.String())
				}
				return
			}
			if countAuditCategory(f.au, CategoryWatchClearanceAnswered)+len(f.au.globalAppended) != 0 {
				t.Fatal("expected no answer or notice after the stage changed")
			}
		})
	}
	t.Run("replacement after storage", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", false)
		stage := f.rr.seedStage(f.subject.ID, 0, run.StageStateRunning)
		stage.RequiresApproval = true
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("p/submitted.go"))
		f.s.issueNotifier = &clearanceReplacedPlan{replace: func(_ context.Context, settled *run.Stage) {
			seedBudgetPlanArtifact(t, f.art, settled.ID, overlapPlan("p/later.go"))
			settled.Type = run.StageTypeImplement
		}}
		post := f.clearanceUpload(t, stage, scopePlanBody(t, mkScope("p/submitted.go").Files))
		f.clearanceResponse(t, post(), stage.ID)
		a := f.answer(t, stage.ID, "", "hold_recommended", "no_grant")
		if stage.Type != run.StageTypeImplement || !slices.Equal(a.LiveTargets, []uuid.UUID{peer.ID}) {
			t.Fatalf("replacement did not distinguish the stored event: stage %s, targets %v", stage.Type, a.LiveTargets)
		}
	})
	for _, name := range []string{"no seat", "no grant", "grant", "count only", "answer failed", "notice failed", "lost after sweep"} {
		t.Run(name, func(t *testing.T) {
			account := ""
			if name == "count only" {
				account = uuid.NewString()
			}
			f := newWatchClearanceRoute(t, account, name == "grant")
			f.subject.WorkflowID, f.subject.WorkflowSpec = "feature_change", specGatingReviewersWithConstraints
			f.reviewer.verdict = &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}
			ready := &planReadyRecorder{}
			f.s.issueNotifier = ready
			first := f.rr.seedStage(f.subject.ID, 0, run.StageStateSucceeded)
			seedBudgetPlanArtifact(t, f.art, first.ID, overlapPlan("other.go"))
			stage := f.rr.seedStage(f.subject.ID, 1, run.StageStateRunning)
			stage.RequiresApproval = true
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("p/shared.go"))
			// A bare string becomes an object at Create. Reading the signed
			// bytes instead, or selecting the earlier stage, loses the match.
			body, err := json.Marshal(planfixture.Valid(func(p map[string]any) {
				p["scope"] = map[string]any{"files": []string{"p/shared.go"}}
			}))
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "no seat":
				f.s.cfg.WatchSeatRepo = watchseat.NewMemoryRepository()
			case "answer failed":
				f.au.appendErrCategory = CategoryWatchClearanceAnswered
			case "notice failed":
				f.sender.fail = true
			case "lost after sweep":
				f.clearanceListings(func(context.Context, string) (string, error) {
					f.captain.AssignedSequence++
					return "[]", nil
				})
			}
			post := f.clearanceUpload(t, stage, body)
			resp := f.clearanceResponse(t, post(), stage.ID)
			if resp.ContentHash == sha256Hex(body) || stage.State != run.StageStateAwaitingApproval ||
				ready.planReady != 1 || len(f.reviewer.calls) != 1 || f.work.jobs.Load() != 0 || f.work.slots.Load() != 0 ||
				countAuditCategory(f.au, "plan_reviewed") != 1 || countAuditCategory(f.au, planScopeOverlapCategory) != 1 {
				t.Fatalf("hash %s state %s ready %d reviews %d jobs %d slots %d overlap %d", resp.ContentHash,
					stage.State, ready.planReady, len(f.reviewer.calls), f.work.jobs.Load(), f.work.slots.Load(), countAuditCategory(f.au, planScopeOverlapCategory))
			}
			switch name {
			case "no seat", "lost after sweep":
				if name == "lost after sweep" {
					lastTestSweepEntry(t, f.au)
				}
				if countAuditCategory(f.au, CategoryWatchClearanceAnswered)+len(f.au.globalAppended) != 0 {
					t.Fatal("clearance without a current seat")
				}
			case "answer failed":
				if countAuditCategory(f.au, CategoryWatchClearanceAnswered) != 0 {
					t.Fatal("unexpected audit reference")
				}
				f.notice(t, "hold_recommended", 0)
			case "count only":
				a := f.answer(t, stage.ID, "", "hold_withheld", "untenanted_peer_only")
				if a.UntenantedPeers != 1 || len(a.LiveTargets)+len(a.CodeOverlaps) != 0 ||
					strings.Contains(string(f.au.globalAppended[0].Payload), peer.ID.String()) {
					t.Fatalf("count-only peer disclosed: %+v", a)
				}
			default:
				reason := "no_grant"
				if name == "grant" {
					reason = "automatic_holds_unavailable"
				}
				a := f.answer(t, stage.ID, "", "hold_recommended", reason)
				if !slices.Equal(a.LiveTargets, []uuid.UUID{peer.ID}) ||
					!slices.Equal(a.CodeOverlaps, []watchClearanceOverlapCount{{RunID: peer.ID, PathCount: 2}}) {
					t.Fatalf("second-stage overlap %+v", a)
				}
				if name == "notice failed" && len(f.au.globalAppended) != 0 {
					t.Fatal("failed notice persisted")
				}
			}
		})
	}
	for _, name := range []string{"sibling", "wrong stage", "refused", "storage error"} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", false)
			stage := f.rr.seedStage(f.subject.ID, 0, run.StageStateRunning)
			stage.RequiresApproval = true
			body, status := validPlanBytes(t), http.StatusCreated
			switch name {
			case "sibling":
				body = validClarificationBytes(t)
			case "wrong stage":
				stage.Type = run.StageTypeImplement
			case "refused":
				body, status = invalidPlanBytes(), http.StatusBadRequest
			case "storage error":
				f.art.createErr, status = errors.New("failed create"), http.StatusInternalServerError
			}
			w := f.clearanceUpload(t, stage, body)()
			if w.Code != status || countAuditCategory(f.au, CategoryWatchClearanceAnswered)+len(f.au.globalAppended) != 0 {
				t.Fatalf("unexpected status or clearance on %s: %d %s", name, w.Code, w.Body)
			}
		})
	}
}

// The ordinary overlap check also lists runs. Block only the clearance scan
// under its own deadline, so moving the hook before review fails at the scan.
type clearancePlanRuns struct {
	*clearanceRouteRuns
	scan func(context.Context)
}

// Model the production attempt bump missing from the in-memory retry.
func (r *clearancePlanRuns) RetryStage(ctx context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	stage, err := r.clearanceRouteRuns.RetryStage(ctx, id, to)
	if err == nil {
		stage.Execution = stage.Attempt() + 1
	}
	return stage, err
}

func (r *clearancePlanRuns) ListRuns(ctx context.Context, filter run.ListRunsFilter) ([]*run.Run, error) {
	if _, bounded := ctx.Deadline(); bounded && r.scan != nil {
		scan := r.scan
		r.scan = nil
		scan(ctx)
		return nil, ctx.Err()
	}
	return r.clearanceRouteRuns.ListRuns(ctx, filter)
}

func (f *watchClearanceRouteFixture) clearancePlanViews(t *testing.T, peer *run.Run) {
	t.Helper()
	w := f.request(t.Context(), http.MethodGet, "/audit", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "plan_generated") ||
		strings.Contains(w.Body.String(), CategoryWatchClearanceAnswered) || strings.Contains(w.Body.String(), peer.ID.String()) {
		t.Fatalf("run-bound audit %d %s", w.Code, w.Body)
	}
	c := watchComposer{s: f.s, ctx: t.Context(), repo: f.subject.Repo, seat: true,
		runs: map[uuid.UUID]*run.Run{}, stages: map[uuid.UUID][]*run.Stage{}}
	sec := c.watchClearanceStatusOverlap([]*run.Run{f.subject, peer}, false, nil)
	if len(sec.Unknown) != 0 || len(sec.Pairs) != 1 || sec.Pairs[0].Class != watchClearanceStatusClassCode {
		t.Fatalf("watch status lost ordinary overlap: %+v", sec)
	}
}

func TestWatchClearancePlanOrder(t *testing.T) {
	for _, name := range []string{"approval", "gateless", "rejected", "stored retry", "interrupted"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWatchClearanceRoute(t, "", false)
				f.subject.WorkflowID, f.subject.WorkflowSpec = "feature_change", specGatingReviewersWithConstraints
				stage := f.rr.seedStage(f.subject.ID, 0, run.StageStateRunning)
				stage.RequiresApproval = name != "gateless"
				ready := &planReadyRecorder{}
				f.s.issueNotifier = ready
				f.reviewer.verdict = &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}
				files := mkScope("p/shared.go").Files
				peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("p/shared.go"))
				wantStage, wantReady, wantReviews := run.StageStateAwaitingApproval, 1, 1
				var next *run.Stage
				switch name {
				case "approval":
					// Use part of the handler budget before the clearance hook.
					f.clearanceListings(func(context.Context, string) (string, error) {
						time.Sleep(3 * time.Second)
						return "[]", nil
					})
				case "gateless":
					wantStage = run.StageStateSucceeded
					next = f.rr.seedStage(f.subject.ID, 1, run.StageStatePending)
					next.Type = run.StageTypeImplement
					f.s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: f.rr}
				case "rejected":
					wantStage, wantReady = run.StageStateFailed, 0
					f.reviewer.verdict = &planreview.ReviewVerdict{Verdict: planreview.VerdictReject, FreeForm: "no"}
				case "stored retry":
					wantStage, wantReady, wantReviews = run.StageStateDispatched, 0, 0
					files = mkScope("p/shared.go", gsOpenAPI).Files
					f.s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: f.rr}
				case "interrupted":
					wantStage, wantReady, wantReviews = run.StageStateRunning, 0, 0
					f.s.cfg.PlanReviewers = singleReviewerSet{&scriptedReviewer{steps: []reviewStep{
						func(ctx context.Context) (*planreview.ReviewVerdict, string, error) {
							f.s.reviewers.closeAndCancel()
							<-ctx.Done()
							return nil, "", ctx.Err()
						},
					}}}
				}
				post := f.clearanceUpload(t, stage, scopePlanBody(t, files))
				start := time.Now()
				runs := &clearancePlanRuns{clearanceRouteRuns: &clearanceRouteRuns{overlapRunRepo: f.rr}}
				f.s.cfg.RunRepo = runs
				runs.scan = func(ctx context.Context) {
					if stage.State != wantStage || ready.planReady != wantReady || countAuditCategory(f.au, "plan_reviewed") != wantReviews ||
						countAuditCategory(f.au, CategoryWatchClearanceAnswered)+len(f.au.globalAppended) != 0 {
						t.Fatalf("at scan: stage %s, ready %d, reviews %d", stage.State, ready.planReady, countAuditCategory(f.au, "plan_reviewed"))
					}
					if next != nil && next.State != run.StageStateDispatched {
						t.Fatalf("next stage %s, want dispatched before scan", next.State)
					}
					if name == "stored retry" && (stage.Attempt() != 2 || countAuditCategory(f.au, categoryPlanGeneratedSurfaceRetry) != 1) {
						t.Fatalf("retry not recorded before scan, attempt %d", stage.Attempt())
					}
					if name == "interrupted" && countAuditCategory(f.au, "plan_review_started") != 1 {
						t.Fatal("missing interrupted round")
					}
					if name == "approval" {
						f.clearancePlanViews(t, peer)
					}
					select {
					case <-ctx.Done():
					case <-time.After(timescale.D(25 * time.Second)):
						t.Fatal("clearance scan did not time out")
					}
				}
				w := post()
				if runs.scan != nil || time.Since(start) != 20600*time.Millisecond {
					t.Fatalf("scan missing or wrong deadline: elapsed %s, upload %d %s", time.Since(start), w.Code, w.Body)
				}
				f.answer(t, stage.ID, "", "unknown", "check_timeout")
				if stage.State != wantStage || ready.planReady != wantReady {
					t.Fatalf("after scan: stage %s ready %d", stage.State, ready.planReady)
				}
				if name == "interrupted" {
					assertInterrupted(t, w, http.StatusServiceUnavailable)
					assertInterrupted(t, post(), http.StatusServiceUnavailable)
					// The next process sees the same interrupted upload as a
					// conflict. Neither replay can start another check.
					cfg := f.s.cfg
					cfg.ProcessStart = time.Now().Add(time.Second)
					captainRead := f.s.watchCaptainRead
					f.s = New(cfg)
					f.s.watchCaptainRead = captainRead
					assertInterrupted(t, post(), http.StatusConflict)
					f.answer(t, stage.ID, "", "unknown", "check_timeout")
					return
				}
				response := f.clearanceResponse(t, w, stage.ID)
				if name == "approval" {
					f.clearancePlanViews(t, peer)
					var replay planResponse
					w = post()
					response.Idempotent = true
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &replay) != nil || replay != response || len(f.reviewer.calls) != 1 {
						t.Fatalf("unexpected replay %d %s", w.Code, w.Body)
					}
					f.answer(t, stage.ID, "", "unknown", "check_timeout")
				}
			})
		})
	}
}
