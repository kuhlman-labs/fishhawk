package run_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// fixupRepo wraps memRepo with a run-state-aware GetRun: FixupStage
// checks the run state on every eligible call (#968), and the shared
// memRepo's GetRun is not armed for that. Run ids without an explicit
// override serve a running run.
type fixupRepo struct {
	*memRepo
	runStates map[uuid.UUID]run.State
	// transitions counts every TransitionStage call, so a test asserts
	// FixupApplicable's side-effect freedom by COUNTING writes rather than
	// inferring it from read-back state (#4304).
	transitions int
	// retries counts every RetryStage call and retryErr injects a RetryStage
	// failure (#5249): the acceptance re-park and the preview's side-effect
	// freedom are asserted by COUNTING, and a re-park failure is modelled by
	// error injection.
	retries  int
	retryErr error
}

// RetryStage counts the call, then applies the stageRetryTransitions edge the
// way postgresRepo does (RetryStageState): failure_category, failure_reason
// and ended_at clear, and self_retry_count increments — the #4356 park
// episode identity the #5249 restore cannot recover.
func (r *fixupRepo) RetryStage(_ context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	r.retries++
	if r.retryErr != nil {
		return nil, r.retryErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.stages[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	if !run.ValidStageRetryTransition(s.State, to) {
		return nil, run.InvalidTransitionError{Kind: "stage", From: string(s.State), To: string(to)}
	}
	s.State = to
	s.FailureCategory = nil
	s.FailureReason = nil
	s.EndedAt = nil
	s.SelfRetryCount++
	cp := *s
	return &cp, nil
}

// TransitionStage counts the call, then delegates to memRepo.
func (r *fixupRepo) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.transitions++
	return r.memRepo.TransitionStage(ctx, id, to, c)
}

// stageStates snapshots every stage's state in the repo, keyed by id.
func (r *fixupRepo) stageStates() map[uuid.UUID]run.StageState {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[uuid.UUID]run.StageState, len(r.stages))
	for id, st := range r.stages {
		out[id] = st.State
	}
	return out
}

func newFixupRepo(s ...*run.Stage) *fixupRepo {
	return &fixupRepo{memRepo: newMemRepo(s...), runStates: map[uuid.UUID]run.State{}}
}

// setRunState arms GetRun to serve the given state for a run id —
// used to assert FixupStage refuses to re-open stages inside a
// terminal run (#968).
func (r *fixupRepo) setRunState(id uuid.UUID, state run.State) {
	r.runStates[id] = state
}

func (r *fixupRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	state := run.StateRunning
	if s, ok := r.runStates[id]; ok {
		state = s
	}
	return &run.Run{ID: id, State: state}, nil
}

// implementStage builds an implement stage in the given state — what
// FixupStage walks at the start of every call. Reuses newStage's
// fixture and overrides the type, since the default fixture is a plan
// stage.
func implementStage(t *testing.T, state run.StageState) (*fixupRepo, *run.Stage) {
	t.Helper()
	stage := newStage(state)
	stage.Type = run.StageTypeImplement
	repo := newFixupRepo(stage)
	return repo, stage
}

// implementWithReview builds an implement stage and a review stage
// sharing one RunID — the push_and_open_pr shape (#780): the implement
// stage has succeeded (PR opened) while the review stage holds the gate.
func implementWithReview(t *testing.T, implState, reviewState run.StageState) (*fixupRepo, *run.Stage, *run.Stage) {
	t.Helper()
	runID := uuid.New()
	impl := newStage(implState)
	impl.Type = run.StageTypeImplement
	impl.RunID = runID
	impl.Sequence = 1
	review := newStage(reviewState)
	review.Type = run.StageTypeReview
	review.RunID = runID
	review.Sequence = 2
	repo := newFixupRepo(impl, review)
	return repo, impl, review
}

func TestFixupStage_ReopensAwaitingApprovalToPending(t *testing.T) {
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)

	dec, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount: 0,
		MaxPasses:      1,
		HardCeiling:    3,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.PriorState != run.StageStateAwaitingApproval {
		t.Errorf("PriorState = %q, want awaiting_approval", dec.PriorState)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("post-fixup state = %q, want pending", dec.Stage.State)
	}
	if dec.RemainingBudget != 0 {
		t.Errorf("RemainingBudget = %d, want 0 (1 of 1 used)", dec.RemainingBudget)
	}
}

func TestFixupStage_RefusesNonImplementStage(t *testing.T) {
	// Default fixture is a plan stage parked at the gate.
	stage := newStage(run.StageStateAwaitingApproval)
	repo := newMemRepo(stage)

	_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
}

func TestFixupStage_RefusesWrongState(t *testing.T) {
	// An implement stage that is running (not parked at the gate) is
	// not a fix-up candidate.
	repo, stage := implementStage(t, run.StageStateRunning)

	_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
	// State must be untouched.
	cur, _ := repo.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateRunning {
		t.Errorf("state = %q, want unchanged (running)", cur.State)
	}
}

// TestFixupStage_PendingImplementRefusalIsConditional pins the #5212 (R10)
// refusal for an implement stage that is pending or awaiting host dispatch.
// The admission cannot tell a queued pass (a decomposed parent's fan-in /
// merge-candidate verify pass, an earlier fix-up, a retry) from a stage that
// has not run, so EVERY such row — never-run, a stage that has run before,
// awaiting_host_dispatch — carries the SAME conditional text naming both
// cases. Any other refused state keeps today's generic wording.
func TestFixupStage_PendingImplementRefusalIsConditional(t *testing.T) {
	started := time.Now().Add(-time.Hour)
	const conditional = "If a pass is queued on this stage (a decomposed parent's fan-in or merge-candidate verify pass, an earlier fix-up, or a retry), " +
		"dispatch it with fishhawk_dispatch_stage (stage implement), let it settle at the review gate, then route the fix-up; " +
		"waiting consumes no fix-up budget. Otherwise the stage has not run yet, and a fix-up applies only after implement has run and its review gate is open"
	rows := []struct {
		name      string
		state     run.StageState
		startedAt *time.Time
	}{
		{"never-run pending implement", run.StageStatePending, nil},
		{"pending implement that has run before", run.StageStatePending, &started},
		{"awaiting_host_dispatch implement", run.StageStateAwaitingHostDispatch, nil},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			stage := newStage(tc.state)
			stage.Type = run.StageTypeImplement
			stage.StartedAt = tc.startedAt
			repo := newFixupRepo(stage)

			_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
			if !errors.Is(err, run.ErrFixupNotApplicable) {
				t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
			}
			if !strings.Contains(err.Error(), conditional) {
				t.Errorf("refusal = %q, want the conditional remedy %q", err.Error(), conditional)
			}
			if !strings.Contains(err.Error(), string(tc.state)) {
				t.Errorf("refusal = %q, want it to name the state %q", err.Error(), tc.state)
			}
			cur, _ := repo.GetStage(context.Background(), stage.ID)
			if cur.State != tc.state {
				t.Errorf("state = %q, want unchanged (%s)", cur.State, tc.state)
			}
		})
	}

	t.Run("other states keep the generic wording", func(t *testing.T) {
		repo, stage := implementStage(t, run.StageStateRunning)
		_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
		if !errors.Is(err, run.ErrFixupNotApplicable) {
			t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
		}
		const generic = `stage is in state "running" (only an implement stage awaiting approval, or one that succeeded with its review gate still open, can be fixed up)`
		if !strings.Contains(err.Error(), generic) {
			t.Errorf("refusal = %q, want the generic wording %q", err.Error(), generic)
		}
		if strings.Contains(err.Error(), "fishhawk_dispatch_stage") {
			t.Errorf("refusal = %q names fishhawk_dispatch_stage for a running stage", err.Error())
		}
	})
}

func TestFixupStage_RefusesWhenBudgetExhausted(t *testing.T) {
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)

	// One pass already consumed against a default bound of 1.
	_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount: 1,
		MaxPasses:      1,
		HardCeiling:    3,
	})
	if !errors.Is(err, run.ErrFixupBudgetExhausted) {
		t.Fatalf("err = %v, want ErrFixupBudgetExhausted", err)
	}
	// The stage must NOT have been re-opened — the bound is checked
	// before any transition.
	cur, _ := repo.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateAwaitingApproval {
		t.Errorf("state = %q, want unchanged (awaiting_approval)", cur.State)
	}
}

func TestFixupStage_ReopensSucceededWithOpenReviewGate(t *testing.T) {
	// push_and_open_pr flow: implement succeeded, review still at the gate.
	repo, impl, review := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.PriorState != run.StageStateSucceeded {
		t.Errorf("PriorState = %q, want succeeded", dec.PriorState)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("implement state = %q, want pending", dec.Stage.State)
	}
	if dec.ReparkedReview == nil {
		t.Fatal("ReparkedReview = nil, want the re-parked review stage")
	}
	if dec.ReparkedReview.ID != review.ID {
		t.Errorf("ReparkedReview.ID = %s, want %s", dec.ReparkedReview.ID, review.ID)
	}
	if dec.ReparkedReview.State != run.StageStatePending {
		t.Errorf("re-parked review state = %q, want pending", dec.ReparkedReview.State)
	}
	// The re-open cleared the implement stage's terminal ended_at.
	cur, _ := repo.GetStage(ctx, impl.ID)
	if cur.EndedAt != nil {
		t.Errorf("implement EndedAt = %v, want nil after re-open", cur.EndedAt)
	}
}

func TestFixupStage_RefusesSucceededWhenReviewAlreadyResolved(t *testing.T) {
	// Review gate already closed (merged/succeeded) — not a fix-up
	// candidate; neither stage may be touched.
	repo, impl, review := implementWithReview(t, run.StageStateSucceeded, run.StageStateSucceeded)
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
	if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want unchanged (succeeded)", cur.State)
	}
	if cur, _ := repo.GetStage(ctx, review.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("review state = %q, want unchanged (succeeded)", cur.State)
	}
}

func TestFixupStage_RefusesSucceededWhenNoReviewStage(t *testing.T) {
	// Succeeded implement with no review stage in the run.
	repo, stage := implementStage(t, run.StageStateSucceeded)
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, stage.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
	if cur, _ := repo.GetStage(ctx, stage.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want unchanged (succeeded)", cur.State)
	}
}

func TestFixupStage_ReparkFailureLeavesImplementSucceeded(t *testing.T) {
	// Partial-failure safety (#780): if the review re-park fails, the
	// implement stage must stay succeeded — never orphaned in pending.
	repo, impl, review := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
	repo.failTransition(review.ID, errors.New("re-park boom"))
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if err == nil {
		t.Fatal("FixupStage returned nil error on re-park failure")
	}
	if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want unchanged (succeeded) on re-park failure", cur.State)
	}
	if cur, _ := repo.GetStage(ctx, review.ID); cur.State != run.StageStateAwaitingApproval {
		t.Errorf("review state = %q, want unchanged (awaiting_approval)", cur.State)
	}
}

func TestFixupStage_ImplementReopenFailureLeavesReviewReparked(t *testing.T) {
	// Partial-failure direction #2 (#780): re-park succeeds but the implement
	// re-open fails. Because re-park runs FIRST and the implement re-open
	// LAST, the run is left review=pending, implement=succeeded — a benign,
	// recoverable state: the review simply re-dispatches and re-parks, the PR
	// merges normally, and the fix-up silently no-ops (the operator can
	// re-fire). The implement is never orphaned in pending without its
	// review re-parked, which is the dangerous direction this ordering avoids.
	repo, impl, review := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
	repo.failTransition(impl.ID, errors.New("re-open boom"))
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if err == nil {
		t.Fatal("FixupStage returned nil error on implement re-open failure")
	}
	if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want unchanged (succeeded) on re-open failure", cur.State)
	}
	if cur, _ := repo.GetStage(ctx, review.ID); cur.State != run.StageStatePending {
		t.Errorf("review state = %q, want pending (re-parked before the failed implement re-open)", cur.State)
	}
}

// --- RestoreFixupStage (fix-up recovery, #788) ---

func TestRestoreFixupStage_PushFlowRestoresSucceededAndRepark(t *testing.T) {
	// push_and_open_pr flow: the fix-up re-dispatch failed, so the
	// implement stage is `failed` and the re-parked review stage is
	// `pending`. Recovery restores implement → succeeded and review →
	// awaiting_approval.
	repo, impl, review := implementWithReview(t, run.StageStateFailed, run.StageStatePending)
	cat := run.FailureA
	reason := "agent crashed mid fix-up"
	impl.FailureCategory = &cat
	impl.FailureReason = &reason
	repo.mu.Lock()
	repo.stages[impl.ID].FailureCategory = &cat
	repo.stages[impl.ID].FailureReason = &reason
	repo.mu.Unlock()
	ctx := context.Background()

	rec, err := run.RestoreFixupStage(ctx, repo, impl.ID, run.StageStateSucceeded, &review.ID)
	if err != nil {
		t.Fatalf("RestoreFixupStage: %v", err)
	}
	if rec.Stage.State != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want succeeded", rec.Stage.State)
	}
	// The captured prior failure metadata is surfaced for the audit entry.
	if rec.PriorFailureCategory == nil || *rec.PriorFailureCategory != run.FailureA {
		t.Errorf("PriorFailureCategory = %v, want A", rec.PriorFailureCategory)
	}
	if rec.PriorFailureReason == nil || *rec.PriorFailureReason != reason {
		t.Errorf("PriorFailureReason = %v, want %q", rec.PriorFailureReason, reason)
	}
	// The restored implement stage has its stale failure metadata cleared.
	cur, _ := repo.GetStage(ctx, impl.ID)
	if cur.FailureCategory != nil {
		t.Errorf("restored FailureCategory = %v, want nil", cur.FailureCategory)
	}
	if cur.FailureReason != nil {
		t.Errorf("restored FailureReason = %v, want nil", cur.FailureReason)
	}
	// The review stage was re-parked back to its gate.
	if rec.RestoredReview == nil || rec.RestoredReview.ID != review.ID {
		t.Fatalf("RestoredReview = %+v, want the re-parked review stage", rec.RestoredReview)
	}
	curReview, _ := repo.GetStage(ctx, review.ID)
	if curReview.State != run.StageStateAwaitingApproval {
		t.Errorf("review state = %q, want awaiting_approval (restored)", curReview.State)
	}
}

func TestRestoreFixupStage_CommitYourselfRestoresAwaitingApproval(t *testing.T) {
	// commit-yourself flow: the implement stage is its own gate, so there
	// is no separate review stage. Recovery restores implement → awaiting_approval.
	repo, impl := implementStage(t, run.StageStateFailed)
	cat := run.FailureB
	reason := "implement review rejected"
	repo.mu.Lock()
	repo.stages[impl.ID].FailureCategory = &cat
	repo.stages[impl.ID].FailureReason = &reason
	repo.mu.Unlock()
	ctx := context.Background()

	rec, err := run.RestoreFixupStage(ctx, repo, impl.ID, run.StageStateAwaitingApproval, nil)
	if err != nil {
		t.Fatalf("RestoreFixupStage: %v", err)
	}
	if rec.Stage.State != run.StageStateAwaitingApproval {
		t.Errorf("implement state = %q, want awaiting_approval", rec.Stage.State)
	}
	if rec.RestoredReview != nil {
		t.Errorf("RestoredReview = %+v, want nil (no separate review stage)", rec.RestoredReview)
	}
	cur, _ := repo.GetStage(ctx, impl.ID)
	if cur.FailureCategory != nil || cur.FailureReason != nil {
		t.Errorf("restored failure metadata = (%v, %v), want both nil", cur.FailureCategory, cur.FailureReason)
	}
}

func TestRestoreFixupStage_NotFailedIsNoOp(t *testing.T) {
	// The implement stage is not currently failed — nothing to recover.
	// RestoreFixupStage signals ErrFixupRecoveryNotApplicable and touches
	// nothing.
	repo, impl := implementStage(t, run.StageStateSucceeded)
	ctx := context.Background()

	_, err := run.RestoreFixupStage(ctx, repo, impl.ID, run.StageStateSucceeded, nil)
	if !errors.Is(err, run.ErrFixupRecoveryNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupRecoveryNotApplicable", err)
	}
	if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want unchanged (succeeded)", cur.State)
	}
}

func TestRestoreFixupStage_RejectsInvalidPriorState(t *testing.T) {
	// Only succeeded / awaiting_approval are restorable gate states.
	repo, impl := implementStage(t, run.StageStateFailed)
	ctx := context.Background()

	_, err := run.RestoreFixupStage(ctx, repo, impl.ID, run.StageStatePending, nil)
	if err == nil {
		t.Fatal("RestoreFixupStage accepted prior_state=pending; want an error")
	}
	if errors.Is(err, run.ErrFixupRecoveryNotApplicable) {
		t.Errorf("err = %v, want a validation error (not the not-applicable no-op)", err)
	}
}

func TestRestoreFixupStage_ReparkFailureLeavesImplementFailed(t *testing.T) {
	// Partial-failure ordering (#788): if the review re-park fails, the
	// implement stage must stay `failed` — never restored to a healthy
	// state while the review gate is still gone.
	repo, impl, review := implementWithReview(t, run.StageStateFailed, run.StageStatePending)
	repo.failTransition(review.ID, errors.New("re-park boom"))
	ctx := context.Background()

	_, err := run.RestoreFixupStage(ctx, repo, impl.ID, run.StageStateSucceeded, &review.ID)
	if err == nil {
		t.Fatal("RestoreFixupStage returned nil error on re-park failure")
	}
	if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateFailed {
		t.Errorf("implement state = %q, want unchanged (failed) on re-park failure", cur.State)
	}
}

func TestFixupStage_RemainingBudgetWithHigherBound(t *testing.T) {
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)

	dec, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount: 1,
		MaxPasses:      3,
		HardCeiling:    3,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.RemainingBudget != 1 {
		t.Errorf("RemainingBudget = %d, want 1 (3 - 2 used)", dec.RemainingBudget)
	}
}

func TestFixupStage_ForceAdditionalPassGrantsPassPastBudget(t *testing.T) {
	// The normal budget (1) is spent, but the operator override grants one
	// pass beyond it, still under the hard ceiling of 3.
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)

	dec, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount:      1,
		MaxPasses:           1,
		HardCeiling:         3,
		ForceAdditionalPass: true,
	})
	if err != nil {
		t.Fatalf("FixupStage with override: %v", err)
	}
	if !dec.Forced {
		t.Errorf("Forced = false, want true (override carried it past the normal budget)")
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("post-fixup state = %q, want pending", dec.Stage.State)
	}
	// RemainingBudget reflects the NORMAL budget only, so a forced pass
	// reports 0.
	if dec.RemainingBudget != 0 {
		t.Errorf("RemainingBudget = %d, want 0 (forced pass past the normal budget)", dec.RemainingBudget)
	}
}

func TestFixupStage_HardCeilingWinsEvenWhenForced(t *testing.T) {
	// At the hard ceiling the override can NOT push past — the ceiling is
	// the absolute stop, surfaced as the distinct ErrFixupCeilingReached.
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)

	_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount:      3,
		MaxPasses:           1,
		HardCeiling:         3,
		ForceAdditionalPass: true,
	})
	if !errors.Is(err, run.ErrFixupCeilingReached) {
		t.Fatalf("err = %v, want ErrFixupCeilingReached", err)
	}
	if errors.Is(err, run.ErrFixupBudgetExhausted) {
		t.Errorf("err = %v, want the distinct ceiling error, not budget_exhausted", err)
	}
	// The stage must NOT have been re-opened — the ceiling is checked
	// before any transition.
	cur, _ := repo.GetStage(context.Background(), stage.ID)
	if cur.State != run.StageStateAwaitingApproval {
		t.Errorf("state = %q, want unchanged (awaiting_approval)", cur.State)
	}
}

func TestFixupStage_CeilingRefundCreditsAndSlots(t *testing.T) {
	// #3335: a delivered-nothing refund credits the HARD CEILING (via
	// CeilingRefundedPasses), so a state that WOULD refuse without the credit
	// is admitted with it, and RemainingCeilingSlots reflects the credited
	// effective count. Table-driven over the admit/refuse boundary.
	cases := []struct {
		name        string
		prior       int
		credit      int
		hardCeiling int
		wantErr     bool
		wantSlots   int // only checked on admit
	}{
		{
			name:  "no credit at ceiling refuses (byte-identical to today)",
			prior: 3, credit: 0, hardCeiling: 3, wantErr: true,
		},
		{
			name:  "one credit at ceiling admits with zero slots surviving",
			prior: 3, credit: 1, hardCeiling: 3, wantErr: false, wantSlots: 0,
		},
		{
			name:  "two credits below ceiling admits with one slot surviving",
			prior: 3, credit: 2, hardCeiling: 3, wantErr: false, wantSlots: 1,
		},
		{
			name:  "zero prior zero credit admits with full slots",
			prior: 0, credit: 0, hardCeiling: 3, wantErr: false, wantSlots: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, stage := implementStage(t, run.StageStateAwaitingApproval)
			dec, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
				PriorPassCount:        tc.prior,
				MaxPasses:             defaultTestMaxPasses(tc.prior),
				HardCeiling:           tc.hardCeiling,
				CeilingRefundedPasses: tc.credit,
			})
			if tc.wantErr {
				if !errors.Is(err, run.ErrFixupCeilingReached) {
					t.Fatalf("err = %v, want ErrFixupCeilingReached", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("FixupStage: %v", err)
			}
			if dec.RemainingCeilingSlots != tc.wantSlots {
				t.Errorf("RemainingCeilingSlots = %d, want %d", dec.RemainingCeilingSlots, tc.wantSlots)
			}
		})
	}
}

func TestFixupStage_ZeroCeilingRefundByteIdenticalToToday(t *testing.T) {
	// The default zero CeilingRefundedPasses must reproduce the pre-#3335
	// ceiling comparison exactly: prior==ceiling refuses.
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)
	_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount: 3,
		MaxPasses:      1,
		HardCeiling:    3,
		// CeilingRefundedPasses left at its zero default.
	})
	if !errors.Is(err, run.ErrFixupCeilingReached) {
		t.Fatalf("err = %v, want ErrFixupCeilingReached (zero credit is byte-identical to today)", err)
	}
}

func TestFixupStage_CeilingRefundClampedToPriorPasses(t *testing.T) {
	// Control 2a — the UPPER clamp of [0, PriorPassCount] on
	// CeilingRefundedPasses. Observable ONLY through RemainingCeilingSlots: an
	// over-large credit drives the effective count <= 0 and the pass is admitted
	// with OR without the clamp, so a refusal assertion cannot discriminate here.
	// With PriorPassCount=1, HardCeiling=3, credit clamped to 1 -> effective 0 ->
	// RemainingCeilingSlots = 3 - (0 + 1) = 2. Without the clamp the effective
	// count is 1-100 = -99 and slots would be 101.
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)
	dec, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount:        1,
		MaxPasses:             3,
		HardCeiling:           3,
		CeilingRefundedPasses: 100,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.RemainingCeilingSlots != 2 {
		t.Errorf("RemainingCeilingSlots = %d, want 2 (credit clamped to PriorPassCount=1)", dec.RemainingCeilingSlots)
	}
}

func TestFixupStage_NegativeCeilingRefundCannotManufactureRefusal(t *testing.T) {
	// Control 2b — the LOWER clamp (a negative credit raised to 0). With
	// PriorPassCount=0, HardCeiling=3, a negative credit must NOT drive the
	// effective count UP into a refusal: 0-(-10) = 10 >= 3 would wrongly refuse.
	// The clamp keeps credit at 0, so the pass is ADMITTED.
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)
	dec, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount:        0,
		MaxPasses:             1,
		HardCeiling:           3,
		CeilingRefundedPasses: -10,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v (a negative credit must not manufacture a refusal)", err)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("post-fixup state = %q, want pending (admitted)", dec.Stage.State)
	}
}

// defaultTestMaxPasses widens MaxPasses enough that the ceiling arm — not the
// budget arm — is the one under test for a given prior-pass count.
func defaultTestMaxPasses(prior int) int {
	if prior < 1 {
		return 1
	}
	return prior + 1
}

func TestFixupStage_RefusesTerminalRun(t *testing.T) {
	// #968 defense-in-depth: a terminal run's stages must never be
	// re-opened — there is no live gate for the fix-up to flow back into,
	// so the re-opened stages would strand at pending forever. Refused for
	// both the normal and the operator-forced pass, for every terminal
	// run state.
	for _, runState := range []run.State{run.StateSucceeded, run.StateFailed, run.StateCancelled} {
		for _, forced := range []bool{false, true} {
			repo, impl, review := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
			repo.setRunState(impl.RunID, runState)
			priorPasses := 0
			if forced {
				// The forced pass models the incident shape: normal budget
				// spent, override requested.
				priorPasses = 1
			}

			_, err := run.FixupStage(context.Background(), repo, impl.ID, run.FixupOptions{
				PriorPassCount:      priorPasses,
				MaxPasses:           1,
				HardCeiling:         3,
				ForceAdditionalPass: forced,
			})
			if !errors.Is(err, run.ErrFixupNotApplicable) {
				t.Fatalf("run %s forced=%v: err = %v, want ErrFixupNotApplicable", runState, forced, err)
			}
			// Neither stage may be touched.
			if cur, _ := repo.GetStage(context.Background(), impl.ID); cur.State != run.StageStateSucceeded {
				t.Errorf("run %s forced=%v: implement state = %q, want unchanged (succeeded)", runState, forced, cur.State)
			}
			if cur, _ := repo.GetStage(context.Background(), review.ID); cur.State != run.StageStateAwaitingApproval {
				t.Errorf("run %s forced=%v: review state = %q, want unchanged (awaiting_approval)", runState, forced, cur.State)
			}
		}
	}
}

func TestFixupStage_ForcedPassReparksReviewOnRunningRun(t *testing.T) {
	// #968 regression: a FORCED pass on a healthy running run must re-park
	// the review stage identically to the normal-budget branch — the
	// incident's first hypothesis was that the forced branch skipped the
	// re-park; this pins that it does not.
	repo, impl, review := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)

	dec, err := run.FixupStage(context.Background(), repo, impl.ID, run.FixupOptions{
		PriorPassCount:      1,
		MaxPasses:           1,
		HardCeiling:         3,
		ForceAdditionalPass: true,
	})
	if err != nil {
		t.Fatalf("FixupStage forced on running run: %v", err)
	}
	if !dec.Forced {
		t.Errorf("Forced = false, want true")
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("implement state = %q, want pending", dec.Stage.State)
	}
	if dec.ReparkedReview == nil {
		t.Fatal("ReparkedReview = nil, want the re-parked review stage (forced branch must re-park identically to the normal branch)")
	}
	if dec.ReparkedReview.ID != review.ID {
		t.Errorf("ReparkedReview.ID = %s, want %s", dec.ReparkedReview.ID, review.ID)
	}
	if dec.ReparkedReview.State != run.StageStatePending {
		t.Errorf("re-parked review state = %q, want pending", dec.ReparkedReview.State)
	}
}

func TestFixupStage_NotForcedAtBudgetStillBudgetExhausted(t *testing.T) {
	// Default (no override) at the normal budget still refuses with
	// budget_exhausted, not the ceiling error — the ceiling has headroom.
	repo, stage := implementStage(t, run.StageStateAwaitingApproval)

	_, err := run.FixupStage(context.Background(), repo, stage.ID, run.FixupOptions{
		PriorPassCount: 1,
		MaxPasses:      1,
		HardCeiling:    3,
	})
	if !errors.Is(err, run.ErrFixupBudgetExhausted) {
		t.Fatalf("err = %v, want ErrFixupBudgetExhausted", err)
	}
	if errors.Is(err, run.ErrFixupCeilingReached) {
		t.Errorf("err = %v, want budget_exhausted, not the ceiling error", err)
	}
}

// implementReviewAcceptance builds the acceptance-time shape (E31.8 / #1536):
// an implement stage, a review stage, and an acceptance stage sharing one
// RunID. It is what an acceptance-driven fix-up walks.
func implementReviewAcceptance(t *testing.T, implState, reviewState, acceptanceState run.StageState) (*fixupRepo, *run.Stage, *run.Stage, *run.Stage) {
	t.Helper()
	runID := uuid.New()
	impl := newStage(implState)
	impl.Type = run.StageTypeImplement
	impl.RunID = runID
	impl.Sequence = 1
	review := newStage(reviewState)
	review.Type = run.StageTypeReview
	review.RunID = runID
	review.Sequence = 2
	acc := newStage(acceptanceState)
	acc.Type = run.StageTypeAcceptance
	acc.RunID = runID
	acc.Sequence = 3
	repo := newFixupRepo(impl, review, acc)
	return repo, impl, review, acc
}

func TestFixupStage_AcceptanceMode_ReparksSucceededReviewAndReopensAcceptance(t *testing.T) {
	// Canonical acceptance-time shape: implement + review + acceptance all
	// succeeded. The fix-up re-parks the succeeded review, re-opens the
	// succeeded acceptance stage, and re-opens the implement stage.
	repo, impl, review, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStateSucceeded, run.StageStateSucceeded)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{
		MaxPasses:         1,
		HardCeiling:       3,
		AcceptanceStageID: &acc.ID,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("implement state = %q, want pending", dec.Stage.State)
	}
	if dec.ReparkedReview == nil || dec.ReparkedReview.ID != review.ID || dec.ReparkedReview.State != run.StageStatePending {
		t.Errorf("ReparkedReview = %+v, want review %s at pending", dec.ReparkedReview, review.ID)
	}
	if dec.ReopenedAcceptance == nil || dec.ReopenedAcceptance.ID != acc.ID || dec.ReopenedAcceptance.State != run.StageStatePending {
		t.Errorf("ReopenedAcceptance = %+v, want acceptance %s at pending", dec.ReopenedAcceptance, acc.ID)
	}
	if cur, _ := repo.GetStage(ctx, acc.ID); cur.State != run.StageStatePending {
		t.Errorf("acceptance stage in repo = %q, want pending", cur.State)
	}
}

func TestFixupStage_AcceptanceMode_ReparksAwaitingApprovalReview(t *testing.T) {
	repo, impl, review, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStateAwaitingApproval, run.StageStateSucceeded)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{
		MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &acc.ID,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.ReparkedReview == nil || dec.ReparkedReview.ID != review.ID || dec.ReparkedReview.State != run.StageStatePending {
		t.Errorf("ReparkedReview = %+v, want review re-parked to pending", dec.ReparkedReview)
	}
}

func TestFixupStage_AcceptanceMode_ReviewAlreadyPendingUntouched(t *testing.T) {
	repo, impl, review, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, run.StageStateSucceeded)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{
		MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &acc.ID,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	// An already-pending review is not re-parked.
	if dec.ReparkedReview != nil {
		t.Errorf("ReparkedReview = %+v, want nil (review already pending)", dec.ReparkedReview)
	}
	if cur, _ := repo.GetStage(ctx, review.ID); cur.State != run.StageStatePending {
		t.Errorf("review state = %q, want unchanged (pending)", cur.State)
	}
	if dec.ReopenedAcceptance == nil || dec.ReopenedAcceptance.State != run.StageStatePending {
		t.Errorf("ReopenedAcceptance = %+v, want acceptance re-opened to pending", dec.ReopenedAcceptance)
	}
}

func TestFixupStage_AcceptanceMode_NoReviewStageProceeds(t *testing.T) {
	// Implement + acceptance only, no review stage: the fix-up proceeds with
	// no re-park (the acceptance re-open still forces re-validation).
	runID := uuid.New()
	impl := newStage(run.StageStateSucceeded)
	impl.Type = run.StageTypeImplement
	impl.RunID = runID
	acc := newStage(run.StageStateSucceeded)
	acc.Type = run.StageTypeAcceptance
	acc.RunID = runID
	repo := newFixupRepo(impl, acc)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{
		MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &acc.ID,
	})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.ReparkedReview != nil {
		t.Errorf("ReparkedReview = %+v, want nil (no review stage)", dec.ReparkedReview)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("implement state = %q, want pending", dec.Stage.State)
	}
	if dec.ReopenedAcceptance == nil || dec.ReopenedAcceptance.State != run.StageStatePending {
		t.Errorf("ReopenedAcceptance = %+v, want acceptance re-opened to pending", dec.ReopenedAcceptance)
	}
}

func TestFixupStage_AcceptanceMode_AcceptanceReopenFailureLeavesImplementSucceeded(t *testing.T) {
	// Partial-failure ordering (E31.8): the acceptance re-open runs BEFORE the
	// implement re-open, so an acceptance-reopen failure returns before the
	// implement stage is touched — it stays succeeded.
	repo, impl, _, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, run.StageStateSucceeded)
	repo.failTransition(acc.ID, errors.New("acceptance re-open boom"))
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{
		MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &acc.ID,
	})
	if err == nil {
		t.Fatal("FixupStage returned nil error on acceptance re-open failure")
	}
	if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want unchanged (succeeded) on acceptance re-open failure", cur.State)
	}
}

func TestFixupStage_NilAcceptanceStageID_ClassicBehavior(t *testing.T) {
	// A nil AcceptanceStageID preserves the classic implement-review fix-up:
	// no acceptance re-open, and ReopenedAcceptance stays nil.
	repo, impl, review := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.ReopenedAcceptance != nil {
		t.Errorf("ReopenedAcceptance = %+v, want nil on the classic path", dec.ReopenedAcceptance)
	}
	if dec.ReparkedReview == nil || dec.ReparkedReview.ID != review.ID {
		t.Errorf("ReparkedReview = %+v, want the classic re-park", dec.ReparkedReview)
	}
}

// --- #3116: the fixup_not_applicable refusal must name the REMEDY ---
//
// One behavioral test per named branch of findOpenReviewStage's classified
// refusal, each asserting BOTH the ErrFixupNotApplicable sentinel (the 422 code
// is unchanged) AND that branch's distinguishing SHIPPED phrase. The acceptance
// branch is split by state per the binding approval condition: a dispatchable
// acceptance stage is told to dispatch, an in-flight one is told to wait —
// naming a remedy the operator cannot take is the defect #3116 exists to stop.

func TestFixupStage_RefusalNamesDispatchAcceptance(t *testing.T) {
	// Branch (a), dispatchable: acceptance ordered BEFORE review (feature_change),
	// review still pending, acceptance parked with no spawn attempt.
	for _, accState := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
		t.Run(string(accState), func(t *testing.T) {
			repo, impl, _, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, accState)
			ctx := context.Background()

			_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
			if !errors.Is(err, run.ErrFixupNotApplicable) {
				t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "the acceptance stage") {
				t.Errorf("refusal does not name the acceptance stage: %q", msg)
			}
			if !strings.Contains(msg, "Dispatch the acceptance stage") {
				t.Errorf("refusal does not name the dispatch remedy: %q", msg)
			}
			if !strings.Contains(msg, string(accState)) {
				t.Errorf("refusal does not name the acceptance state %q: %q", accState, msg)
			}
			if strings.Contains(msg, "already in flight") {
				t.Errorf("dispatchable acceptance drew the in-flight wording: %q", msg)
			}
			// E64.63 / #3222: the refusal now routes through the shared
			// run.AcceptanceBlockerAdvisory renderer, which names the VERB, not
			// just the noun — the same sentence the audit-complete check, the
			// merge checkpoints and next_actions emit.
			if !strings.Contains(msg, "fishhawk_dispatch_stage, stage acceptance") {
				t.Errorf("refusal does not name the fishhawk_dispatch_stage verb: %q", msg)
			}
			if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateSucceeded {
				t.Errorf("implement state = %q, want unchanged (succeeded)", cur.State)
			}
		})
	}
}

func TestFixupStage_RefusalNamesWaitForInFlightAcceptance(t *testing.T) {
	// Branch (a), in-flight: a spawn attempt already exists, so "dispatch
	// acceptance" is advice the operator cannot act on (binding condition 1).
	for _, accState := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		t.Run(string(accState), func(t *testing.T) {
			repo, impl, _, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, accState)
			ctx := context.Background()

			_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
			if !errors.Is(err, run.ErrFixupNotApplicable) {
				t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "already in flight") {
				t.Errorf("refusal does not say acceptance is already in flight: %q", msg)
			}
			if !strings.Contains(msg, "Wait for acceptance to settle") {
				t.Errorf("refusal does not name the wait remedy: %q", msg)
			}
			if !strings.Contains(msg, string(accState)) {
				t.Errorf("refusal does not name the acceptance state %q: %q", accState, msg)
			}
			if strings.Contains(msg, "Dispatch the acceptance stage") {
				t.Errorf("in-flight acceptance drew the inapplicable dispatch remedy: %q", msg)
			}
			// #3222 binding condition 2: the in-flight variant must never carry
			// a dispatch INSTRUCTION, in any spelling — not the prose remedy
			// above and not the tool name the shared renderer now emits on the
			// dispatchable branch.
			if strings.Contains(msg, "fishhawk_dispatch_stage") {
				t.Errorf("in-flight acceptance named the fishhawk_dispatch_stage verb: %q", msg)
			}
		})
	}
}

// #4785: the merge-candidate verify pass sets TolerateUndispatchedAcceptance
// so it can re-open a decomposed parent's implement stage while the parent's
// never-dispatched acceptance stage is held `pending` ahead of a pending review.
// The option tolerates ONLY `pending`; every other non-terminal acceptance
// state keeps the #3116 refusal even with it set. The option-absent behaviour
// is pinned by the unedited #3116 tests above.
func TestFixupStage_TolerateUndispatchedAcceptance_ReopensWithoutRepark(t *testing.T) {
	repo, impl, review, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, run.StageStatePending)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{
		PriorPassCount:                 0,
		MaxPasses:                      1,
		HardCeiling:                    1,
		TolerateUndispatchedAcceptance: true,
	})
	if err != nil {
		t.Fatalf("FixupStage with TolerateUndispatchedAcceptance on a pending acceptance: %v, want admit", err)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("implement state = %q, want pending (re-opened)", dec.Stage.State)
	}
	if dec.ReparkedReview != nil {
		t.Errorf("ReparkedReview = %+v, want nil (the review is still pending; nothing to re-park)", dec.ReparkedReview)
	}
	if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStatePending {
		t.Errorf("implement state in repo = %q, want pending", cur.State)
	}
	if cur, _ := repo.GetStage(ctx, review.ID); cur.State != run.StageStatePending {
		t.Errorf("review state = %q, want unchanged (pending)", cur.State)
	}
	if cur, _ := repo.GetStage(ctx, acc.ID); cur.State != run.StageStatePending {
		t.Errorf("acceptance state = %q, want unchanged (pending)", cur.State)
	}

	// FixupApplicable shares admitFixup, so the dry-run agrees.
	repo2, impl2, _, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, run.StageStatePending)
	if err := run.FixupApplicable(ctx, repo2, impl2.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 1, TolerateUndispatchedAcceptance: true}); err != nil {
		t.Errorf("FixupApplicable with the option on a pending acceptance = %v, want nil", err)
	}

	for _, accState := range []run.StageState{run.StageStateAwaitingHostDispatch, run.StageStateDispatched, run.StageStateRunning} {
		t.Run("still_refused_"+string(accState), func(t *testing.T) {
			repo, impl, _, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, accState)
			ctx := context.Background()

			_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{
				MaxPasses:                      1,
				HardCeiling:                    1,
				TolerateUndispatchedAcceptance: true,
			})
			if !errors.Is(err, run.ErrFixupNotApplicable) {
				t.Fatalf("err = %v, want ErrFixupNotApplicable (the option tolerates only a pending acceptance)", err)
			}
			if cur, _ := repo.GetStage(ctx, impl.ID); cur.State != run.StageStateSucceeded {
				t.Errorf("implement state = %q, want unchanged (succeeded)", cur.State)
			}
		})
	}
}

func TestFixupStage_RefusalGateNotOpenWithoutAcceptance(t *testing.T) {
	// Branch (b): review not yet open and NO acceptance stage is holding it —
	// re-poll, do not point at a stage that does not exist.
	repo, impl, _ := implementWithReview(t, run.StageStateSucceeded, run.StageStatePending)
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "acceptance") {
		t.Errorf("refusal names acceptance when no acceptance stage exists: %q", msg)
	}
	if !strings.Contains(msg, "it opens when the preceding stages settle") {
		t.Errorf("refusal does not say the gate opens when preceding stages settle: %q", msg)
	}
	if !strings.Contains(msg, "awaiting_approval") {
		t.Errorf("refusal does not name the state to wait for: %q", msg)
	}
}

func TestFixupStage_RefusalReviewAlreadyResolvedWording(t *testing.T) {
	// Branch (c): the review stage already resolved — the gate is closed for
	// good, so the remedy is a fresh run, not waiting.
	repo, impl, _ := implementWithReview(t, run.StageStateSucceeded, run.StageStateSucceeded)
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "already resolved") {
		t.Errorf("refusal does not use the already-resolved wording: %q", msg)
	}
	if !strings.Contains(msg, "fresh run") {
		t.Errorf("refusal does not name the fresh-run remedy: %q", msg)
	}
	if strings.Contains(msg, "has not opened yet") {
		t.Errorf("resolved review drew the not-yet-open wording: %q", msg)
	}
}

func TestFixupStage_RefusalNoReviewStageWording(t *testing.T) {
	// Branch (d): the run has no review stage at all.
	repo, stage := implementStage(t, run.StageStateSucceeded)
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, stage.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "no review stage at all") {
		t.Errorf("refusal does not name the missing review stage: %q", msg)
	}
	if strings.Contains(msg, "has not opened yet") {
		t.Errorf("missing review stage drew the not-yet-open wording: %q", msg)
	}
}

func TestFixupStage_OpenReviewGateStillAdmitsWithUnsettledAcceptance(t *testing.T) {
	// Control: the classified refusal must not narrow the HAPPY path. A review
	// stage at awaiting_approval still admits the fix-up even with an unsettled
	// acceptance stage present.
	repo, impl, review, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStateAwaitingApproval, run.StageStatePending)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	if dec.ReparkedReview == nil || dec.ReparkedReview.ID != review.ID {
		t.Fatalf("ReparkedReview = %v, want the review stage %s", dec.ReparkedReview, review.ID)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("implement state = %q, want pending", dec.Stage.State)
	}
	// Outside acceptance mode the acceptance stage is untouched.
	if cur, _ := repo.GetStage(ctx, acc.ID); cur.State != run.StageStatePending {
		t.Errorf("acceptance state = %q, want unchanged (pending)", cur.State)
	}
}

// --- #4304: FixupApplicable, the side-effect-free admission pre-flight ---

// fixupMirrorCase builds one FRESH fixture per call, so the FixupApplicable
// answer and the FixupStage answer are each taken against an identical,
// untouched repository.
type fixupMirrorCase struct {
	name  string
	build func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions)
	// wantErr is the sentinel a refusal row must carry; nil marks an admit row.
	wantErr error
}

func fixupMirrorCases() []fixupMirrorCase {
	classic := run.FixupOptions{MaxPasses: 1, HardCeiling: 3}
	withAcceptance := func(implState, reviewState, accState run.StageState) func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
		return func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
			repo, impl, _, _ := implementReviewAcceptance(t, implState, reviewState, accState)
			return repo, impl.ID, classic
		}
	}
	return []fixupMirrorCase{
		{name: "non-implement stage", wantErr: run.ErrFixupNotApplicable,
			build: func(*testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				stage := newStage(run.StageStateAwaitingApproval) // a plan stage
				return newFixupRepo(stage), stage.ID, classic
			}},
		{name: "terminal run", wantErr: run.ErrFixupNotApplicable,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl, _ := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
				repo.setRunState(impl.RunID, run.StateSucceeded)
				return repo, impl.ID, classic
			}},
		{name: "implement in a wrong state", wantErr: run.ErrFixupNotApplicable,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl := implementStage(t, run.StageStateRunning)
				return repo, impl.ID, classic
			}},
		{name: "review already resolved", wantErr: run.ErrFixupNotApplicable,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl, _ := implementWithReview(t, run.StageStateSucceeded, run.StageStateSucceeded)
				return repo, impl.ID, classic
			}},
		{name: "no review stage", wantErr: run.ErrFixupNotApplicable,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl := implementStage(t, run.StageStateSucceeded)
				return repo, impl.ID, classic
			}},
		{name: "review pending without acceptance", wantErr: run.ErrFixupNotApplicable,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl, _ := implementWithReview(t, run.StageStateSucceeded, run.StageStatePending)
				return repo, impl.ID, classic
			}},
		{name: "acceptance pending (dispatchable)", wantErr: run.ErrFixupNotApplicable,
			build: withAcceptance(run.StageStateSucceeded, run.StageStatePending, run.StageStatePending)},
		{name: "acceptance awaiting_host_dispatch (dispatchable)", wantErr: run.ErrFixupNotApplicable,
			build: withAcceptance(run.StageStateSucceeded, run.StageStatePending, run.StageStateAwaitingHostDispatch)},
		{name: "acceptance dispatched (in flight)", wantErr: run.ErrFixupNotApplicable,
			build: withAcceptance(run.StageStateSucceeded, run.StageStatePending, run.StageStateDispatched)},
		{name: "ceiling reached", wantErr: run.ErrFixupCeilingReached,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl := implementStage(t, run.StageStateAwaitingApproval)
				return repo, impl.ID, run.FixupOptions{PriorPassCount: 3, MaxPasses: 1, HardCeiling: 3, ForceAdditionalPass: true}
			}},
		{name: "budget exhausted", wantErr: run.ErrFixupBudgetExhausted,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl := implementStage(t, run.StageStateAwaitingApproval)
				return repo, impl.ID, run.FixupOptions{PriorPassCount: 1, MaxPasses: 1, HardCeiling: 3}
			}},
		{name: "acceptance mode, acceptance id names a non-acceptance stage", wantErr: run.ErrFixupNotApplicable,
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl, review, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStateSucceeded, run.StageStateSucceeded)
				return repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &review.ID}
			}},
		// Admit rows.
		{name: "admit: implement awaiting_approval",
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl := implementStage(t, run.StageStateAwaitingApproval)
				return repo, impl.ID, classic
			}},
		{name: "admit: succeeded with an open review gate",
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl, _ := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
				return repo, impl.ID, classic
			}},
		{name: "admit: acceptance mode with succeeded review and acceptance",
			build: func(t *testing.T) (*fixupRepo, uuid.UUID, run.FixupOptions) {
				repo, impl, _, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStateSucceeded, run.StageStateSucceeded)
				return repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &acc.ID}
			}},
	}
}

// TestFixupApplicable_MirrorsFixupStage pins the pre-flight contract (#4304):
// on every refusal mode FixupApplicable returns the SAME sentinel and the
// byte-identical message FixupStage returns on an identical fixture, and on
// every row — refusal or admit — it performs ZERO TransitionStage calls and
// leaves every stage state as seeded. On an admit row a following FixupStage
// must still admit (a pre-flight that moved a stage would make it refuse).
func TestFixupApplicable_MirrorsFixupStage(t *testing.T) {
	ctx := context.Background()
	for _, tc := range fixupMirrorCases() {
		t.Run(tc.name, func(t *testing.T) {
			repo, stageID, opts := tc.build(t)
			before := repo.stageStates()

			gotErr := run.FixupApplicable(ctx, repo, stageID, opts)

			if repo.transitions != 0 {
				t.Errorf("FixupApplicable made %d TransitionStage calls, want 0 (it must be side-effect-free)", repo.transitions)
			}
			after := repo.stageStates()
			for id, st := range before {
				if after[id] != st {
					t.Errorf("stage %s state = %q after FixupApplicable, want %q (unchanged)", id, after[id], st)
				}
			}

			if tc.wantErr == nil {
				if gotErr != nil {
					t.Fatalf("FixupApplicable = %v, want nil on an admit row", gotErr)
				}
				if _, err := run.FixupStage(ctx, repo, stageID, opts); err != nil {
					t.Errorf("FixupStage after an admitting FixupApplicable = %v, want admit", err)
				}
				return
			}

			if !errors.Is(gotErr, tc.wantErr) {
				t.Fatalf("FixupApplicable = %v, want sentinel %v", gotErr, tc.wantErr)
			}
			freshRepo, freshID, freshOpts := tc.build(t)
			if _, freshErr := run.FixupStage(ctx, freshRepo, freshID, freshOpts); !errors.Is(freshErr, tc.wantErr) {
				t.Fatalf("FixupStage on a fresh fixture = %v, want sentinel %v", freshErr, tc.wantErr)
			}
			// Byte parity is compared on the SAME repository (proven untouched
			// above): some refusals name a run or stage id, and a fresh
			// fixture mints new ones.
			_, stageErr := run.FixupStage(ctx, repo, stageID, opts)
			if gotErr.Error() != stageErr.Error() {
				t.Errorf("message drift:\nFixupApplicable: %s\nFixupStage:      %s", gotErr, stageErr)
			}
		})
	}
}

// TestFixupApplicable_ReadFailureIsNotASentinel: a repository read failure is
// UNKNOWN applicability, never a refusal — the caller must be able to tell
// the two apart.
func TestFixupApplicable_ReadFailureIsNotASentinel(t *testing.T) {
	repo := newFixupRepo()
	err := run.FixupApplicable(context.Background(), repo, uuid.New(), run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
	if err == nil {
		t.Fatal("FixupApplicable on an unknown stage = nil, want a read error")
	}
	if !errors.Is(err, run.ErrNotFound) {
		t.Errorf("err = %v, want the wrapped read failure (ErrNotFound)", err)
	}
	for _, sentinel := range []error{run.ErrFixupNotApplicable, run.ErrFixupCeilingReached, run.ErrFixupBudgetExhausted} {
		if errors.Is(err, sentinel) {
			t.Errorf("a read failure carries refusal sentinel %v: %v", sentinel, err)
		}
	}
}

// TestFixupStage_AcceptanceBlockerTailOverride: a supplied
// AcceptanceBlockerTail REPLACES the route-the-fix-up remedy on the
// acceptance-blocker refusal (both the dispatchable and in-flight shapes),
// and an empty one keeps today's byte-identical default.
func TestFixupStage_AcceptanceBlockerTailOverride(t *testing.T) {
	const tail = ", then do the caller-specific thing — tail-override-marker"
	ctx := context.Background()
	for _, accState := range []run.StageState{run.StageStateAwaitingHostDispatch, run.StageStateDispatched} {
		t.Run(string(accState), func(t *testing.T) {
			repo, impl, _, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, accState)
			_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3, AcceptanceBlockerTail: tail})
			if !errors.Is(err, run.ErrFixupNotApplicable) {
				t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
			}
			if !strings.HasSuffix(err.Error(), tail) {
				t.Errorf("refusal does not end with the supplied tail:\n%s", err)
			}
			if strings.Contains(err.Error(), "route the fix-up") {
				t.Errorf("the supplied tail must REPLACE the fix-up remedy:\n%s", err)
			}

			repo2, impl2, _, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, accState)
			_, def := run.FixupStage(ctx, repo2, impl2.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
			if !strings.HasSuffix(def.Error(), ", then route the fix-up — the fix-up budget is not consumed by waiting") {
				t.Errorf("an empty tail must keep the byte-identical default:\n%s", def)
			}
		})
	}
}

// TestFixupStage_AcceptanceModeWrongTypeRefusesBeforeRepark pins the moved
// acceptance-stage type check (#4304): it now runs in the admission, BEFORE
// the review re-park, so a wrong-type acceptance id refuses with no stage
// moved. Before the split the review was re-parked to pending first.
func TestFixupStage_AcceptanceModeWrongTypeRefusesBeforeRepark(t *testing.T) {
	repo, impl, review, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStateSucceeded, run.StageStateSucceeded)
	ctx := context.Background()

	_, err := run.FixupStage(ctx, repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &review.ID})
	if !errors.Is(err, run.ErrFixupNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupNotApplicable", err)
	}
	if cur, _ := repo.GetStage(ctx, review.ID); cur.State != run.StageStateSucceeded {
		t.Errorf("review state = %q, want succeeded (no re-park on a refused call)", cur.State)
	}
	if repo.transitions != 0 {
		t.Errorf("TransitionStage calls = %d, want 0 on a refused call", repo.transitions)
	}
}

// TestPreviewFixupStage_MatchesFixupStageAndMovesNothing (#4815): a preview
// moves no stage, and its receipt fields and stage ids equal the following
// FixupStage's; a refusal carries the same sentinel and byte-identical message.
func TestPreviewFixupStage_MatchesFixupStageAndMovesNothing(t *testing.T) {
	type fixture struct {
		repo *fixupRepo
		impl *run.Stage
		opts run.FixupOptions
	}
	withAcceptance := func(t *testing.T) fixture {
		repo, impl, _, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStateSucceeded, run.StageStateSucceeded)
		return fixture{repo, impl, run.FixupOptions{MaxPasses: 1, HardCeiling: 3, AcceptanceStageID: &acc.ID}}
	}
	admit := map[string]func(t *testing.T) fixture{
		"commit-yourself": func(t *testing.T) fixture {
			repo, impl := implementStage(t, run.StageStateAwaitingApproval)
			return fixture{repo, impl, run.FixupOptions{MaxPasses: 1, HardCeiling: 3}}
		},
		"push_and_open_pr": func(t *testing.T) fixture {
			repo, impl, _ := implementWithReview(t, run.StageStateSucceeded, run.StageStateAwaitingApproval)
			return fixture{repo, impl, run.FixupOptions{MaxPasses: 1, HardCeiling: 3}}
		},
		"acceptance mode": withAcceptance,
		"forced": func(t *testing.T) fixture {
			repo, impl := implementStage(t, run.StageStateAwaitingApproval)
			return fixture{repo, impl, run.FixupOptions{PriorPassCount: 1, MaxPasses: 1, ForceAdditionalPass: true, HardCeiling: 3}}
		},
		"ceiling credit": func(t *testing.T) fixture {
			repo, impl := implementStage(t, run.StageStateAwaitingApproval)
			return fixture{repo, impl, run.FixupOptions{PriorPassCount: 3, MaxPasses: 4, HardCeiling: 3, CeilingRefundedPasses: 2}}
		},
	}
	idOf := func(s *run.Stage) uuid.UUID {
		if s == nil {
			return uuid.Nil
		}
		return s.ID
	}
	for name, build := range admit {
		t.Run(name, func(t *testing.T) {
			f := build(t)
			before := f.repo.stageStates()
			preview, err := run.PreviewFixupStage(context.Background(), f.repo, f.impl.ID, f.opts)
			if err != nil {
				t.Fatalf("PreviewFixupStage: %v", err)
			}
			if f.repo.transitions != 0 {
				t.Errorf("preview made %d transitions, want 0", f.repo.transitions)
			}
			after := f.repo.stageStates()
			for id, st := range before {
				if after[id] != st {
					t.Errorf("preview moved stage %s %q -> %q", id, st, after[id])
				}
			}
			dec, err := run.FixupStage(context.Background(), f.repo, f.impl.ID, f.opts)
			if err != nil {
				t.Fatalf("FixupStage: %v", err)
			}
			if preview.PriorState != dec.PriorState || preview.RemainingBudget != dec.RemainingBudget ||
				preview.RemainingCeilingSlots != dec.RemainingCeilingSlots || preview.Forced != dec.Forced {
				t.Errorf("preview receipt %+v != FixupStage receipt %+v", preview, dec)
			}
			if idOf(preview.Stage) != idOf(dec.Stage) || idOf(preview.ReparkedReview) != idOf(dec.ReparkedReview) ||
				idOf(preview.ReopenedAcceptance) != idOf(dec.ReopenedAcceptance) {
				t.Errorf("preview ids (%s,%s,%s) != FixupStage ids (%s,%s,%s)",
					idOf(preview.Stage), idOf(preview.ReparkedReview), idOf(preview.ReopenedAcceptance),
					idOf(dec.Stage), idOf(dec.ReparkedReview), idOf(dec.ReopenedAcceptance))
			}
		})
	}

	refuse := map[string]struct {
		state    run.StageState
		opts     run.FixupOptions
		sentinel error
	}{
		"not applicable": {run.StageStateRunning, run.FixupOptions{MaxPasses: 1, HardCeiling: 3}, run.ErrFixupNotApplicable},
		"budget":         {run.StageStateAwaitingApproval, run.FixupOptions{PriorPassCount: 1, MaxPasses: 1, HardCeiling: 3}, run.ErrFixupBudgetExhausted},
		"ceiling":        {run.StageStateAwaitingApproval, run.FixupOptions{PriorPassCount: 3, MaxPasses: 1, ForceAdditionalPass: true, HardCeiling: 3}, run.ErrFixupCeilingReached},
	}
	for name, c := range refuse {
		t.Run("refuse "+name, func(t *testing.T) {
			repo, impl := implementStage(t, c.state)
			_, perr := run.PreviewFixupStage(context.Background(), repo, impl.ID, c.opts)
			_, ferr := run.FixupStage(context.Background(), repo, impl.ID, c.opts)
			if !errors.Is(perr, c.sentinel) || !errors.Is(ferr, c.sentinel) {
				t.Fatalf("preview err %v / FixupStage err %v, want both %v", perr, ferr, c.sentinel)
			}
			if perr.Error() != ferr.Error() {
				t.Errorf("messages differ:\npreview: %s\nfixup:   %s", perr, ferr)
			}
			if repo.transitions != 0 {
				t.Errorf("transitions = %d, want 0", repo.transitions)
			}
		})
	}
}

// implementWithParkedAcceptance builds the #5249 shape: implement succeeded,
// an acceptance stage FAILED with the given category (a #4356 park when C),
// and a review stage in reviewState, ordered acceptance-before-review.
func implementWithParkedAcceptance(t *testing.T, category run.FailureCategory, reviewState run.StageState) (*fixupRepo, *run.Stage, *run.Stage, *run.Stage) {
	t.Helper()
	runID := uuid.New()
	impl := newStage(run.StageStateSucceeded)
	impl.Type = run.StageTypeImplement
	impl.RunID = runID
	impl.Sequence = 1
	acc := newStage(run.StageStateFailed)
	acc.Type = run.StageTypeAcceptance
	acc.RunID = runID
	acc.Sequence = 2
	cat := category
	reason := "preview did not boot"
	acc.FailureCategory = &cat
	acc.FailureReason = &reason
	review := newStage(reviewState)
	review.Type = run.StageTypeReview
	review.RunID = runID
	review.Sequence = 3
	return newFixupRepo(impl, acc, review), impl, acc, review
}

func parkedOpts() run.FixupOptions {
	return run.FixupOptions{MaxPasses: 1, HardCeiling: 3, AdmitInfraParkedAcceptance: true}
}

// TestFixupStage_InfraParkedAcceptance_AdmitsAndReparks is the #5249
// done-means: a fix-up over a category-C acceptance park with review pending
// is ADMITTED, re-parks acceptance failed → pending (failure metadata
// cleared), re-opens implement, and leaves review pending — read back from
// the repository after the call.
func TestFixupStage_InfraParkedAcceptance_AdmitsAndReparks(t *testing.T) {
	repo, impl, acc, review := implementWithParkedAcceptance(t, run.FailureC, run.StageStatePending)
	ctx := context.Background()

	dec, err := run.FixupStage(ctx, repo, impl.ID, parkedOpts())
	if err != nil {
		t.Fatalf("FixupStage over a category-C acceptance park: %v (want admitted)", err)
	}
	gotImpl, _ := repo.GetStage(ctx, impl.ID)
	gotAcc, _ := repo.GetStage(ctx, acc.ID)
	gotReview, _ := repo.GetStage(ctx, review.ID)
	if gotImpl.State != run.StageStatePending {
		t.Errorf("implement = %q, want pending", gotImpl.State)
	}
	if gotAcc.State != run.StageStatePending || gotAcc.FailureCategory != nil || gotAcc.FailureReason != nil {
		t.Errorf("acceptance = %q cat=%v reason=%v, want pending with failure metadata cleared", gotAcc.State, gotAcc.FailureCategory, gotAcc.FailureReason)
	}
	if gotReview.State != run.StageStatePending {
		t.Errorf("review = %q, want pending (untouched)", gotReview.State)
	}
	if dec.ReparkedAcceptance == nil || dec.ReparkedAcceptance.ID != acc.ID || dec.ReparkedAcceptance.State != run.StageStatePending {
		t.Errorf("decision.ReparkedAcceptance = %+v, want acceptance %s in pending", dec.ReparkedAcceptance, acc.ID)
	}
	if dec.ReparkedAcceptanceFailureReason == nil || *dec.ReparkedAcceptanceFailureReason != "preview did not boot" {
		t.Errorf("decision.ReparkedAcceptanceFailureReason = %v, want the pre-re-park reason", dec.ReparkedAcceptanceFailureReason)
	}
	if dec.ReparkedReview != nil {
		t.Errorf("decision.ReparkedReview = %+v, want nil (review left pending)", dec.ReparkedReview)
	}
	if repo.retries != 1 {
		t.Errorf("RetryStage calls = %d, want 1", repo.retries)
	}
}

// TestFixupStage_InfraParkedAcceptance_NonCCategoryRefused pins that only a
// category-C park admits: A/B/D keep today's (b) refusal and move nothing.
func TestFixupStage_InfraParkedAcceptance_NonCCategoryRefused(t *testing.T) {
	for _, cat := range []run.FailureCategory{run.FailureA, run.FailureB, run.FailureD} {
		t.Run(string(cat), func(t *testing.T) {
			repo, impl, _, _ := implementWithParkedAcceptance(t, cat, run.StageStatePending)
			before := repo.stageStates()
			_, err := run.FixupStage(context.Background(), repo, impl.ID, parkedOpts())
			if !errors.Is(err, run.ErrFixupNotApplicable) || !strings.Contains(err.Error(), "review gate has not opened yet (review stage state") {
				t.Fatalf("err = %v, want the (b) ErrFixupNotApplicable refusal", err)
			}
			assertStatesUnchanged(t, repo, before)
		})
	}
}

// TestFixupStage_InfraParkedAcceptance_RequiresOptIn pins that the arm is
// opt-in: the same C park WITHOUT AdmitInfraParkedAcceptance refuses (b).
func TestFixupStage_InfraParkedAcceptance_RequiresOptIn(t *testing.T) {
	repo, impl, _, _ := implementWithParkedAcceptance(t, run.FailureC, run.StageStatePending)
	before := repo.stageStates()
	opts := parkedOpts()
	opts.AdmitInfraParkedAcceptance = false
	_, err := run.FixupStage(context.Background(), repo, impl.ID, opts)
	if !errors.Is(err, run.ErrFixupNotApplicable) || !strings.Contains(err.Error(), "review gate has not opened yet (review stage state") {
		t.Fatalf("err = %v, want the (b) refusal without the opt-in", err)
	}
	assertStatesUnchanged(t, repo, before)
	if repo.retries != 0 {
		t.Errorf("RetryStage calls = %d, want 0", repo.retries)
	}
}

// TestFixupStage_InfraParkedAcceptance_ReviewNotPendingRefused pins the
// review-pending conjunct: a RUNNING review refuses (b) (only that conjunct
// refuses there), a succeeded review refuses (c).
func TestFixupStage_InfraParkedAcceptance_ReviewNotPendingRefused(t *testing.T) {
	cases := []struct {
		review run.StageState
		want   string
	}{
		{run.StageStateRunning, "review gate has not opened yet (review stage state \"running\")"},
		{run.StageStateSucceeded, "review stage is already resolved"},
	}
	for _, tc := range cases {
		t.Run(string(tc.review), func(t *testing.T) {
			repo, impl, _, _ := implementWithParkedAcceptance(t, run.FailureC, tc.review)
			before := repo.stageStates()
			_, err := run.FixupStage(context.Background(), repo, impl.ID, parkedOpts())
			if !errors.Is(err, run.ErrFixupNotApplicable) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want refusal containing %q", err, tc.want)
			}
			assertStatesUnchanged(t, repo, before)
		})
	}
}

// TestFixupStage_InfraParkedAcceptance_UnsettledAcceptanceKeepsRefusal pins
// that an unsettled acceptance keeps the (a) acceptance-blocker refusal even
// with the opt-in set.
func TestFixupStage_InfraParkedAcceptance_UnsettledAcceptanceKeepsRefusal(t *testing.T) {
	for _, st := range []run.StageState{run.StageStatePending, run.StageStateDispatched} {
		t.Run(string(st), func(t *testing.T) {
			repo, impl, _, _ := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, st)
			before := repo.stageStates()
			_, err := run.FixupStage(context.Background(), repo, impl.ID, parkedOpts())
			if !errors.Is(err, run.ErrFixupNotApplicable) || !strings.Contains(err.Error(), "acceptance") {
				t.Fatalf("err = %v, want the (a) acceptance-blocker refusal", err)
			}
			assertStatesUnchanged(t, repo, before)
		})
	}
}

// TestFixupStage_InfraParkedAcceptance_ReparkFailureLeavesImplementSucceeded
// pins the partial-failure ordering: a failed acceptance re-park returns
// before implement is touched.
func TestFixupStage_InfraParkedAcceptance_ReparkFailureLeavesImplementSucceeded(t *testing.T) {
	repo, impl, acc, _ := implementWithParkedAcceptance(t, run.FailureC, run.StageStatePending)
	repo.retryErr = errors.New("db down")
	before := repo.stageStates()
	_, err := run.FixupStage(context.Background(), repo, impl.ID, parkedOpts())
	if err == nil || !strings.Contains(err.Error(), "re-park acceptance") {
		t.Fatalf("err = %v, want the re-park failure", err)
	}
	assertStatesUnchanged(t, repo, before)
	if repo.transitions != 0 {
		t.Errorf("TransitionStage calls = %d, want 0 (implement untouched)", repo.transitions)
	}
	_ = acc
}

// TestFixupStage_InfraParkedAcceptance_ImplementReopenFailureRestoresPark
// pins the never-opened recovery (#5249 K3/K4): when the implement re-open
// fails AFTER the acceptance re-park, the acceptance stage is put back to
// failed/category C with its original failure_reason.
func TestFixupStage_InfraParkedAcceptance_ImplementReopenFailureRestoresPark(t *testing.T) {
	repo, impl, acc, review := implementWithParkedAcceptance(t, run.FailureC, run.StageStatePending)
	repo.failTransition(impl.ID, errors.New("implement write failed"))
	ctx := context.Background()
	_, err := run.FixupStage(ctx, repo, impl.ID, parkedOpts())
	if err == nil {
		t.Fatal("FixupStage succeeded, want the implement re-open failure")
	}
	gotAcc, _ := repo.GetStage(ctx, acc.ID)
	if gotAcc.State != run.StageStateFailed || gotAcc.FailureCategory == nil || *gotAcc.FailureCategory != run.FailureC ||
		gotAcc.FailureReason == nil || *gotAcc.FailureReason != "preview did not boot" {
		t.Errorf("acceptance after failed re-open = %q cat=%v reason=%v, want failed/C with the original reason",
			gotAcc.State, gotAcc.FailureCategory, gotAcc.FailureReason)
	}
	gotImpl, _ := repo.GetStage(ctx, impl.ID)
	gotReview, _ := repo.GetStage(ctx, review.ID)
	if gotImpl.State != run.StageStateSucceeded || gotReview.State != run.StageStatePending {
		t.Errorf("implement=%q review=%q, want succeeded / pending", gotImpl.State, gotReview.State)
	}
}

// TestRestoreReparkedAcceptance pins the delivered-nothing recovery the
// server runs after RestoreFixupStage (#5249 K3): a pending acceptance goes
// back to failed/C with the given reason; a non-pending one is left alone.
func TestRestoreReparkedAcceptance(t *testing.T) {
	ctx := context.Background()
	reason := "preview did not boot"

	repo, impl, acc, review := implementWithParkedAcceptance(t, run.FailureC, run.StageStatePending)
	if _, err := run.FixupStage(ctx, repo, impl.ID, parkedOpts()); err != nil {
		t.Fatalf("FixupStage: %v", err)
	}
	// The pass delivered nothing: implement failed, then recovered.
	if _, err := repo.TransitionStage(ctx, impl.ID, run.StageStateFailed, nil); err != nil {
		t.Fatalf("fail implement: %v", err)
	}
	if _, err := run.RestoreFixupStage(ctx, repo, impl.ID, run.StageStateSucceeded, nil); err != nil {
		t.Fatalf("RestoreFixupStage: %v", err)
	}
	got, err := run.RestoreReparkedAcceptance(ctx, repo, acc.ID, &reason)
	if err != nil {
		t.Fatalf("RestoreReparkedAcceptance: %v", err)
	}
	if got.State != run.StageStateFailed || got.FailureCategory == nil || *got.FailureCategory != run.FailureC || got.FailureReason == nil || *got.FailureReason != reason {
		t.Errorf("acceptance = %q cat=%v reason=%v, want failed/C %q", got.State, got.FailureCategory, got.FailureReason, reason)
	}
	gotImpl, _ := repo.GetStage(ctx, impl.ID)
	gotReview, _ := repo.GetStage(ctx, review.ID)
	if gotImpl.State != run.StageStateSucceeded || gotReview.State != run.StageStatePending {
		t.Errorf("post-recovery implement=%q review=%q, want succeeded / pending (the C park again)", gotImpl.State, gotReview.State)
	}

	// A dispatched acceptance has moved on: not applicable, nothing moves.
	repo2, _, _, acc2 := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, run.StageStateDispatched)
	before := repo2.stageStates()
	if _, err := run.RestoreReparkedAcceptance(ctx, repo2, acc2.ID, &reason); !errors.Is(err, run.ErrFixupRecoveryNotApplicable) {
		t.Fatalf("err = %v, want ErrFixupRecoveryNotApplicable", err)
	}
	assertStatesUnchanged(t, repo2, before)
}

// TestRestoreReparkedAcceptance_RestoredParkIsFreshEpisode pins the #4356
// park-budget arithmetic of the #5249 restore: the re-park's RetryStage bumps
// self_retry_count and the restore stamps a fresh ended_at, so the original
// stage_infra_parked row no longer matches the restored stage's episode and
// counts as a PRIOR park. Below the boundary the restored failure parks again
// (one more park spent); when the original park was the last one in budget
// the restored failure is InfraParkBudgetExhausted — the run fails terminally
// on the next Advance. run/README.md states both outcomes.
func TestRestoreReparkedAcceptance_RestoredParkIsFreshEpisode(t *testing.T) {
	cases := []struct {
		name            string
		earlierParks    int // park rows of episodes BEFORE the one the fix-up was admitted over
		wantPriorParks  int
		wantRestoredCls run.InfraParkDecision
	}{
		{"first park: restored failure parks again", 0, 1, run.InfraParkRetryable},
		{"last park in budget: restored failure exhausts the budget", run.InfraFailureParkRetryBudget - 1, run.InfraFailureParkRetryBudget, run.InfraParkBudgetExhausted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo, impl, acc, _ := implementWithParkedAcceptance(t, run.FailureC, run.StageStatePending)
			// The parked episode: ended_at stamped, retry ordinal = earlier parks.
			endedAt := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
			repo.mu.Lock()
			repo.stages[acc.ID].EndedAt = &endedAt
			repo.stages[acc.ID].SelfRetryCount = tc.earlierParks
			repo.mu.Unlock()

			var entries []*audit.Entry
			for i := 0; i < tc.earlierParks; i++ {
				entries = append(entries, parkEntry(t, int64(i+1), acc.ID, time.Date(2026, 10, 1+i, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano), i))
			}
			parked, _ := repo.GetStage(ctx, acc.ID)
			origAt, origOrdinal := run.InfraParkEpisode(parked)
			entries = append(entries, parkEntry(t, int64(tc.earlierParks+1), acc.ID, origAt, origOrdinal))

			// Control: before the fix-up the original row IS the current episode.
			if h := run.ReadInfraParkHistory(entries, parked); !h.CurrentEpisodeParked || h.PriorParks != tc.earlierParks {
				t.Fatalf("pre-fix-up history = %+v, want CurrentEpisodeParked with PriorParks %d", h, tc.earlierParks)
			}

			// Fix-up admitted over the park, re-dispatch delivers nothing,
			// recovery restores implement, then the acceptance park.
			if _, err := run.FixupStage(ctx, repo, impl.ID, parkedOpts()); err != nil {
				t.Fatalf("FixupStage: %v", err)
			}
			if _, err := repo.TransitionStage(ctx, impl.ID, run.StageStateFailed, nil); err != nil {
				t.Fatalf("fail implement: %v", err)
			}
			if _, err := run.RestoreFixupStage(ctx, repo, impl.ID, run.StageStateSucceeded, nil); err != nil {
				t.Fatalf("RestoreFixupStage: %v", err)
			}
			restored, err := run.RestoreReparkedAcceptance(ctx, repo, acc.ID, parked.FailureReason)
			if err != nil {
				t.Fatalf("RestoreReparkedAcceptance: %v", err)
			}

			h := run.ReadInfraParkHistory(entries, restored)
			if h.CurrentEpisodeParked {
				t.Errorf("restored stage matched the original park row's episode; want a fresh episode")
			}
			if h.PriorParks != tc.wantPriorParks {
				t.Errorf("PriorParks = %d, want %d (the original park row counts as prior)", h.PriorParks, tc.wantPriorParks)
			}
			if got := run.ClassifyInfraFailurePark(mustListStages(t, repo, restored.RunID), restored, h); got != tc.wantRestoredCls {
				t.Errorf("ClassifyInfraFailurePark(restored) = %v, want %v", got, tc.wantRestoredCls)
			}
		})
	}
}

func mustListStages(t *testing.T, repo *fixupRepo, runID uuid.UUID) []*run.Stage {
	t.Helper()
	stages, err := repo.ListStagesForRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListStagesForRun: %v", err)
	}
	return stages
}

// casFixupRepo gives fixupRepo the StageCASTransitioner capability, as the
// production postgresRepo has. afterGetStage runs once GetStage has returned
// its snapshot, letting a test land a dispatch between
// RestoreReparkedAcceptance's read and its write — the window is modelled
// OUTSIDE the CAS, so the plain TransitionStage fallback sees it too.
type casFixupRepo struct {
	*fixupRepo
	afterGetStage func(id uuid.UUID)
}

func (m *casFixupRepo) GetStage(ctx context.Context, id uuid.UUID) (*run.Stage, error) {
	st, err := m.fixupRepo.GetStage(ctx, id)
	if err == nil && m.afterGetStage != nil {
		m.afterGetStage(id)
	}
	return st, err
}

func (m *casFixupRepo) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	m.mu.Lock()
	s, ok := m.stages[id]
	if !ok {
		m.mu.Unlock()
		return nil, run.ErrNotFound
	}
	if s.State != from {
		cur := s.State
		m.mu.Unlock()
		return nil, run.StageStateChangedError{StageID: id, Expected: from, Actual: cur}
	}
	m.mu.Unlock()
	return m.TransitionStage(ctx, id, to, c)
}

// TestRestoreReparkedAcceptance_CASRefusesMidFlightDispatch pins that the
// "still pending" precondition is atomic on a CAS-capable repo: a dispatch
// landing between the read and the write is refused with
// StageStateChangedError and the dispatched acceptance stage is left alone,
// not failed. Without the CAS the plain dispatched → failed edge would apply.
func TestRestoreReparkedAcceptance_CASRefusesMidFlightDispatch(t *testing.T) {
	ctx := context.Background()
	reason := "preview did not boot"
	base, _, _, acc := implementReviewAcceptance(t, run.StageStateSucceeded, run.StageStatePending, run.StageStatePending)
	var landed bool
	repo := &casFixupRepo{fixupRepo: base, afterGetStage: func(id uuid.UUID) {
		if landed || id != acc.ID {
			return
		}
		landed = true
		base.mu.Lock()
		base.stages[id].State = run.StageStateDispatched
		base.mu.Unlock()
	}}
	_, err := run.RestoreReparkedAcceptance(ctx, repo, acc.ID, &reason)
	if !landed {
		t.Fatal("fixture: the mid-flight dispatch never landed")
	}
	// Committed state first: the dispatched stage must not have been failed.
	base.mu.Lock()
	got := *base.stages[acc.ID]
	base.mu.Unlock()
	if got.State != run.StageStateDispatched || got.FailureCategory != nil || got.FailureReason != nil {
		t.Errorf("acceptance = %q cat=%v reason=%v, want dispatched with no failure metadata (left alone)", got.State, got.FailureCategory, got.FailureReason)
	}
	var sce run.StageStateChangedError
	if !errors.As(err, &sce) || sce.Expected != run.StageStatePending || sce.Actual != run.StageStateDispatched {
		t.Errorf("err = %v, want StageStateChangedError{pending → dispatched}", err)
	}
}

// TestPreviewFixupStage_InfraParkedAcceptance_MovesNothing pins that the
// preview admits the C park with the same receipt and moves no stage.
func TestPreviewFixupStage_InfraParkedAcceptance_MovesNothing(t *testing.T) {
	repo, impl, acc, _ := implementWithParkedAcceptance(t, run.FailureC, run.StageStatePending)
	ctx := context.Background()
	before := repo.stageStates()
	dec, err := run.PreviewFixupStage(ctx, repo, impl.ID, parkedOpts())
	if err != nil {
		t.Fatalf("PreviewFixupStage: %v", err)
	}
	if dec.ReparkedAcceptance == nil || dec.ReparkedAcceptance.ID != acc.ID {
		t.Errorf("preview ReparkedAcceptance = %+v, want acceptance %s", dec.ReparkedAcceptance, acc.ID)
	}
	if err := run.FixupApplicable(ctx, repo, impl.ID, parkedOpts()); err != nil {
		t.Errorf("FixupApplicable = %v, want nil", err)
	}
	if repo.transitions != 0 || repo.retries != 0 {
		t.Errorf("TransitionStage=%d RetryStage=%d, want 0/0", repo.transitions, repo.retries)
	}
	assertStatesUnchanged(t, repo, before)
}

func assertStatesUnchanged(t *testing.T, repo *fixupRepo, before map[uuid.UUID]run.StageState) {
	t.Helper()
	after := repo.stageStates()
	for id, st := range before {
		if after[id] != st {
			t.Errorf("stage %s moved %q → %q on a refused/preview call", id, st, after[id])
		}
	}
}

func TestFixupStage_FirstFanInAdmission(t *testing.T) {
	for _, tc := range []struct {
		name  string
		admit bool
	}{
		{"pending", true}, {"awaiting_host_dispatch", true}, {"option_off", false},
		{"wrong_order", false}, {"wrong_implement", false}, {"wrong_executor", false},
		{"review_dispatched", false}, {"review_terminal", false}, {"missing_review", false},
		{"acceptance_dispatched", false}, {"acceptance_running", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			impl, acc, review := firstFanInLayout()
			opts := run.FixupOptions{MaxPasses: 1, HardCeiling: 1, AdmitFirstFanIn: true}
			switch tc.name {
			case "awaiting_host_dispatch":
				acc.State = run.StageStateAwaitingHostDispatch
			case "option_off":
				opts.AdmitFirstFanIn = false
			case "wrong_order":
				review.Sequence, acc.Sequence = acc.Sequence, review.Sequence
			case "wrong_implement":
				impl.State = run.StageStateAwaitingApproval
			case "wrong_executor":
				review.ExecutorKind = run.ExecutorAgent
			case "review_dispatched":
				review.State = run.StageStateDispatched
			case "review_terminal":
				review.State = run.StageStateSucceeded
			case "missing_review":
				review.RunID = uuid.New()
			case "acceptance_dispatched":
				acc.State = run.StageStateDispatched
			case "acceptance_running":
				acc.State = run.StageStateRunning
			}
			repo := newFixupRepo(impl, acc, review)
			before := repo.stageStates()
			err := run.FixupApplicable(t.Context(), repo, impl.ID, opts)
			preview, perr := run.PreviewFixupStage(t.Context(), repo, impl.ID, opts)
			if repo.transitions+repo.retries != 0 {
				t.Fatal("preflight moved a stage")
			}
			got, gerr := run.FixupStage(t.Context(), repo, impl.ID, opts)
			if !tc.admit {
				if !errors.Is(err, run.ErrFixupNotApplicable) || perr == nil || gerr == nil || err.Error() != perr.Error() || err.Error() != gerr.Error() || repo.transitions+repo.retries != 0 {
					t.Fatalf("want identical refusals without writes, got %v / %v / %v, writes=%d", err, perr, gerr, repo.transitions+repo.retries)
				}
				return
			}
			if err != nil || perr != nil || gerr != nil {
				t.Fatalf("first fan-in should admit (run/README.md): %v / %v / %v", err, perr, gerr)
			}
			for _, d := range []*run.FixupDecision{preview, got} {
				if d.PriorState != run.StageStateSucceeded || d.Stage.ID != impl.ID || d.ReparkedReview != nil || d.ReopenedAcceptance != nil || d.ReparkedAcceptance != nil || d.RemainingBudget != 0 || d.RemainingCeilingSlots != 0 {
					t.Fatalf("wrong first fan-in anchors: %+v", d)
				}
			}
			after := repo.stageStates()
			if repo.transitions != 1 || repo.retries != 0 || after[impl.ID] != run.StageStatePending || after[acc.ID] != before[acc.ID] || after[review.ID] != before[review.ID] {
				t.Fatalf("only implement may move: before=%v after=%v", before, after)
			}
		})
	}
}

func firstFanInLayout() (*run.Stage, *run.Stage, *run.Stage) {
	id := uuid.New()
	impl := &run.Stage{ID: uuid.New(), RunID: id, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded}
	acc := &run.Stage{ID: uuid.New(), RunID: id, Sequence: 1, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending}
	review := &run.Stage{ID: uuid.New(), RunID: id, Sequence: 2, Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStatePending}

	return impl, acc, review
}

type firstFanInRows struct {
	*fixupRepo
	rows []*run.Stage
	err  error
}

func (r firstFanInRows) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return r.rows, r.err
}

func TestFirstFanInLayoutRecheck(t *testing.T) {
	for _, name := range []string{"list_error", "changed_implement", "changed_state", "before_implement", "absent_acceptance", "foreign_acceptance", "human_implement", "human_acceptance", "duplicate_implement", "duplicate_acceptance", "duplicate_review"} {
		t.Run(name, func(t *testing.T) {
			impl, acc, review := firstFanInLayout()
			repo := firstFanInRows{fixupRepo: newFixupRepo(impl, acc, review)}
			fresh := *impl
			repo.rows = []*run.Stage{&fresh, acc, review}
			want := run.ErrFixupNotApplicable
			switch name {
			case "list_error":
				repo.err = errors.New("stage read failed")
				want = repo.err
			case "changed_implement":
				fresh.ID = uuid.New()
			case "changed_state":
				fresh.State = run.StageStateRunning
			case "before_implement":
				fresh.Sequence = acc.Sequence
			case "absent_acceptance":
				repo.rows = []*run.Stage{&fresh, review}
			case "foreign_acceptance":
				acc.RunID = uuid.New()
			case "human_implement":
				fresh.ExecutorKind = run.ExecutorHuman
			case "human_acceptance":
				acc.ExecutorKind = run.ExecutorHuman
			case "duplicate_implement":
				repo.rows = append(repo.rows, &fresh)
			case "duplicate_acceptance":
				repo.rows = append(repo.rows, acc)
			case "duplicate_review":
				repo.rows = append(repo.rows, review)
			}
			_, err := run.FixupStage(t.Context(), repo, impl.ID, run.FixupOptions{MaxPasses: 1, HardCeiling: 1, AdmitFirstFanIn: true, TolerateUndispatchedAcceptance: true})
			if !errors.Is(err, want) || repo.transitions != 0 {
				t.Fatalf("first-round proof changed: got %v, want %v with no writes, transitions=%d", err, want, repo.transitions)
			}
		})
	}
}
