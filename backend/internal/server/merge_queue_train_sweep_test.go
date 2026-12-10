package server

// merge_queue_train_sweep_test.go pins the speculative train's D4 sweeps
// (ADR-150 D4, #5648 slice 3) on the hooked-store train fixture (K6,
// newTrainBuildFixture): the R7-damped depth_changed rebuild, base_tree_changed,
// branch missing or moved, PR head/base drift for held slots, build_stale (R8)
// and the pending-set drain whose liveness decision is made under the base
// lock (K2) and whose live-candidate skip covers both DeleteRef and the
// undispatched-trigger settle (S8). Each asserts the candidate states READ
// after the sweep, the merge_queue_candidate_invalidated rows with the cause,
// and the branch deletions at the fake forge.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

var (
	sweepD3 = mergequeue.EffectiveDepth{Declared: 3, Depth: 3, Inputs: mergequeue.DepthInputs{Declared: 3}}
	// sweepUnreadable is a transient protection-unreadable clamp.
	sweepUnreadable = mergequeue.EffectiveDepth{Declared: 3, Depth: 1, Inputs: mergequeue.DepthInputs{Declared: 3, ProtectionUnreadable: true}}
	// sweepAbsent is a readable capability_absent clamp.
	sweepAbsent = mergequeue.EffectiveDepth{Declared: 3, Depth: 1, Inputs: mergequeue.DepthInputs{Declared: 3, CapabilityAbsent: true}}
)

// trainSweepFixture is the train build fixture with an Orchestrator wired (the
// admission fence the drain's trigger settle takes) and three built
// candidates C1..C3 on members t1..t3.
type trainSweepFixture struct {
	*trainBuildFixture
	runs  []*mcqRun
	cands []mergequeue.Candidate
}

func newTrainSweepFixture(t *testing.T, depth int) *trainSweepFixture {
	t.Helper()
	f := newTrainBuildFixture(t)
	f.srv.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: f.repo}
	runs, _ := f.three()
	res := f.build(depth)
	if len(res.Built) != depth {
		t.Fatalf("fixture: built %d candidates (stopped %q), want %d", len(res.Built), res.Stopped, depth)
	}
	return &trainSweepFixture{trainBuildFixture: f, runs: runs, cands: res.Built}
}

func (f *trainSweepFixture) sweep(eff mergequeue.EffectiveDepth) trainSweepResult {
	f.t.Helper()
	return f.srv.sweepTrain(context.Background(), mqtBase, eff)
}

// state reads candidate id's state and cause.
func (f *trainSweepFixture) state(id uuid.UUID) (mergequeue.CandidateState, mergequeue.InvalidationCause) {
	f.t.Helper()
	var st, cause string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT state, COALESCE(invalidation_cause, '') FROM merge_queue_candidates WHERE id = $1`, id).Scan(&st, &cause); err != nil {
		f.t.Fatalf("read candidate %s: %v", id, err)
	}
	return mergequeue.CandidateState(st), mergequeue.InvalidationCause(cause)
}

// requireInvalidated asserts candidates [from:] are invalidated with cause,
// each recorded on its run's chain, and their branches deleted at the fake;
// candidates [:from] stay live with their branches.
func (f *trainSweepFixture) requireInvalidated(from int, cause mergequeue.InvalidationCause) {
	f.t.Helper()
	for i, c := range f.cands {
		st, got := f.state(c.ID)
		branch := trainCandidateBranch(mqtBase, c.ID)
		_, present := f.fg.refs[branch]
		var rows int
		for _, p := range f.payloads(f.runs[i], mergeQueueCandidateInvalidatedCategory) {
			if p["candidate_id"] == c.ID.String() && p["cause"] == string(cause) {
				rows++
			}
		}
		if i < from {
			if st == mergequeue.CandidateInvalidated || !present || rows != 0 {
				f.t.Fatalf("C%d = %s (%s), branch present %v, %d rows; want live with its branch", i+1, st, got, present, rows)
			}
			continue
		}
		if st != mergequeue.CandidateInvalidated || got != cause {
			f.t.Fatalf("C%d = %s (%s), want invalidated %s", i+1, st, got, cause)
		}
		if rows != 1 {
			f.t.Fatalf("C%d has %d merge_queue_candidate_invalidated rows with cause %s, want 1", i+1, rows, cause)
		}
		if present || !slices.Contains(f.fg.deleted, branch) {
			f.t.Fatalf("C%d branch present %v, deleted %v; want it deleted by the drain", i+1, present, f.fg.deleted)
		}
	}
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 0 {
		f.t.Fatalf("pending records %+v after the drain, want none", recs)
	}
}

func (f *trainSweepFixture) requireNothingInvalidated() {
	f.t.Helper()
	if n := f.countCandidatesWhere(`state = 'invalidated'`); n != 0 {
		f.t.Fatalf("%d candidates invalidated, want none", n)
	}
	if len(f.fg.deleted) != 0 {
		f.t.Fatalf("branches deleted %v, want none", f.fg.deleted)
	}
}

// TestMergeTrainSweep_BaseTreeChanged: a base tip whose TREE moved rebuilds
// every candidate base_tree_changed; a new tip with C₀'s tree rebuilds nothing.
func TestMergeTrainSweep_BaseTreeChanged(t *testing.T) {
	t.Run("same tree, new commit", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		f.fg.refs[mcqBase], f.fg.commits["B1"] = "B1", &forge.GitCommit{SHA: "B1", TreeSHA: "tree-B"}
		if res := f.sweep(sweepD3); res.Rebuilt != "" {
			t.Fatalf("sweep = %+v, want no rebuild", res)
		}
		f.requireNothingInvalidated()
	})
	t.Run("tree moved", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		f.fg.refs[mcqBase], f.fg.commits["B2"] = "B2", &forge.GitCommit{SHA: "B2", TreeSHA: "tree-B2"}
		if res := f.sweep(sweepD3); res.Rebuilt != mergequeue.CauseBaseTreeChanged {
			t.Fatalf("sweep = %+v, want base_tree_changed", res)
		}
		f.requireInvalidated(0, mergequeue.CauseBaseTreeChanged)
	})
}

// TestMergeTrainSweep_BranchMissing: C2's branch gone invalidates C2 and C3.
func TestMergeTrainSweep_BranchMissing(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	delete(f.fg.refs, trainCandidateBranch(mqtBase, f.cands[1].ID))
	if res := f.sweep(sweepD3); !slices.Equal(res.Invalidated, []mergequeue.InvalidationCause{mergequeue.CauseBranchMissing}) {
		t.Fatalf("sweep = %+v, want one branch_missing", res)
	}
	f.requireInvalidated(1, mergequeue.CauseBranchMissing)
}

// TestMergeTrainSweep_BranchMoved: C2's branch not at C2 invalidates C2, C3.
func TestMergeTrainSweep_BranchMoved(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.fg.refs[trainCandidateBranch(mqtBase, f.cands[1].ID)] = "elsewhere"
	f.sweep(sweepD3)
	f.requireInvalidated(1, mergequeue.CauseBranchMissing)
}

// TestMergeTrainSweep_HeadChanged: held entry 2's PR head moved.
func TestMergeTrainSweep_HeadChanged(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.fg.prs[f.runs[1].pr].HeadSHA = "H2-moved"
	f.sweep(sweepD3)
	f.requireInvalidated(1, mergequeue.CauseHeadChanged)
}

// TestMergeTrainSweep_BaseChanged: held entry 2's PR was retargeted.
func TestMergeTrainSweep_BaseChanged(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.fg.prs[f.runs[1].pr].BaseRef = "release"
	f.sweep(sweepD3)
	f.requireInvalidated(1, mergequeue.CauseBaseChanged)
}

// TestMergeTrainSweep_LiveHeadDriftIgnored: the PR drift sweep covers HELD
// slots only; the live head's head moves are the depth-1 cycle's.
func TestMergeTrainSweep_LiveHeadDriftIgnored(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'live', phase = 'verifying', admitted_at = clock_timestamp() WHERE id = $1`, f.cands[0].EntryID)
	f.fg.prs[f.runs[0].pr].HeadSHA = "H1-moved"
	if res := f.sweep(sweepD3); len(res.Invalidated) != 0 {
		t.Fatalf("sweep = %+v, want no invalidation for the live head", res)
	}
	f.requireNothingInvalidated()
}

// TestMergeTrainSweep_DepthChanged: a readable clamp rebuilds at once.
func TestMergeTrainSweep_DepthChanged(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.sweep(sweepD3)
	if res := f.sweep(sweepAbsent); res.Rebuilt != mergequeue.CauseDepthChanged || res.HoldBuild {
		t.Fatalf("sweep = %+v, want an immediate depth_changed rebuild", res)
	}
	f.requireInvalidated(0, mergequeue.CauseDepthChanged)
}

// TestMergeTrainSweep_BuildStale: a candidate left building past the bound
// is invalidated build_stale and its branch deleted; a younger one is not.
func TestMergeTrainSweep_BuildStale(t *testing.T) {
	setup := func(t *testing.T, age time.Duration) *trainSweepFixture {
		f := newTrainSweepFixture(t, 2)
		e3 := f.readEntryByRun(f.runs[2])
		var id uuid.UUID
		if err := f.pool.QueryRow(context.Background(), `INSERT INTO merge_queue_candidates
  (account_id, train_id, entry_id, run_id, position, train_revision, admission_epoch, predecessor_candidate_id,
   predecessor_sha, predecessor_tree_sha, head_sha, verify_config, state, created_at)
SELECT r.account_id, $1, e.id, e.run_id, 3, t.revision, e.admission_epoch, $3, $4, $5, e.anchored_head_sha,
  'scripts/test verify', 'building', clock_timestamp() - make_interval(secs => $6::float8)
FROM merge_candidate_queue_entries e JOIN runs r ON r.id = e.run_id JOIN merge_queue_trains t ON t.id = $1
WHERE e.id = $2 RETURNING id`, f.trainID, e3, f.cands[1].ID, f.cands[1].CandidateSHA, f.cands[1].CandidateTreeSHA, age.Seconds()).Scan(&id); err != nil {
			t.Fatalf("seed building candidate: %v", err)
		}
		// CreateRef ran before the build stalled.
		f.fg.refs[trainCandidateBranch(mqtBase, id)] = f.cands[1].CandidateSHA
		cs, err := f.store.Candidates(context.Background(), mqtBase)
		if err != nil || len(cs) != 3 {
			t.Fatalf("fixture candidates = %d (%v), want 3", len(cs), err)
		}
		f.cands = cs
		return f
	}
	t.Run("past the bound", func(t *testing.T) {
		f := setup(t, trainBuildStaleAfter+time.Minute)
		if res := f.sweep(sweepD3); !slices.Equal(res.Invalidated, []mergequeue.InvalidationCause{mergequeue.CauseBuildStale}) {
			t.Fatalf("sweep = %+v, want one build_stale", res)
		}
		f.requireInvalidated(2, mergequeue.CauseBuildStale)
	})
	t.Run("younger than the bound", func(t *testing.T) {
		f := setup(t, time.Minute)
		if res := f.sweep(sweepD3); len(res.Invalidated) != 0 {
			t.Fatalf("sweep = %+v, want nothing", res)
		}
		if st, _ := f.state(f.cands[2].ID); st != mergequeue.CandidateBuilding {
			t.Fatalf("young candidate = %s, want still building", st)
		}
		f.requireNothingInvalidated()
	})
}

func (f *trainBuildFixture) readEntryByRun(r *mcqRun) uuid.UUID {
	f.t.Helper()
	for _, e := range f.listAll() {
		if e.RunID == r.id {
			return e.ID
		}
	}
	f.t.Fatalf("run %s has no entry", r.id)
	return uuid.Nil
}

// TestMergeTrainSweep_DampingTransientUnreadable: one protection_unreadable
// read rebuilds nothing and holds the build.
func TestMergeTrainSweep_DampingTransientUnreadable(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.sweep(sweepD3)
	if res := f.sweep(sweepUnreadable); !res.HoldBuild || res.Rebuilt != "" {
		t.Fatalf("sweep = %+v, want HoldBuild and no rebuild", res)
	}
	f.requireNothingInvalidated()
}

// TestMergeTrainSweep_DampingTwoUnreadableReadsRebuild: the second
// consecutive unreadable read confirms the change.
func TestMergeTrainSweep_DampingTwoUnreadableReadsRebuild(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.sweep(sweepD3)
	f.sweep(sweepUnreadable)
	if res := f.sweep(sweepUnreadable); res.Rebuilt != mergequeue.CauseDepthChanged {
		t.Fatalf("sweep = %+v, want depth_changed on the second unreadable read", res)
	}
	f.requireInvalidated(0, mergequeue.CauseDepthChanged)
}

// TestMergeTrainSweep_DampingRecoveryRebuildsNothing: an unreadable read
// followed by recovery rebuilds nothing.
func TestMergeTrainSweep_DampingRecoveryRebuildsNothing(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	f.sweep(sweepD3)
	f.sweep(sweepUnreadable)
	if res := f.sweep(sweepD3); res.HoldBuild || res.Rebuilt != "" {
		t.Fatalf("sweep = %+v, want nothing after recovery", res)
	}
	f.requireNothingInvalidated()
}

// rebuildFailStore fails Rebuild while fail is set.
type rebuildFailStore struct {
	*mergequeue.PostgresStore
	fail bool
}

func (s *rebuildFailStore) Rebuild(ctx context.Context, base mergequeue.Base, cause mergequeue.InvalidationCause) ([]mergequeue.Invalidation, error) {
	if s.fail {
		return nil, errors.New("rebuild fault")
	}
	return s.PostgresStore.Rebuild(ctx, base, cause)
}

// TestMergeTrainSweep_RebuildFailureRearms: a failed depth_changed Rebuild
// holds the build and re-arms the signal, so the next pump rebuilds.
func TestMergeTrainSweep_RebuildFailureRearms(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	fs := &rebuildFailStore{PostgresStore: f.store, fail: true}
	f.srv.cfg.MergeQueue = fs
	f.sweep(sweepD3)
	if res := f.sweep(sweepAbsent); !res.HoldBuild || res.Rebuilt != "" {
		t.Fatalf("failed rebuild sweep = %+v, want HoldBuild", res)
	}
	f.requireNothingInvalidated()
	fs.fail = false
	if res := f.sweep(sweepAbsent); res.Rebuilt != mergequeue.CauseDepthChanged {
		t.Fatalf("retry sweep = %+v, want depth_changed", res)
	}
	f.requireInvalidated(0, mergequeue.CauseDepthChanged)
}

// errReadForge fails the sweep's forge reads.
type errReadForge struct{ *trainFakeForge }

func (errReadForge) GetBranchSHA(context.Context, forge.CredentialScope, forge.RepoRef, string) (string, bool, error) {
	return "", false, errors.New("forge read fault")
}

func (errReadForge) GetPullRequest(context.Context, forge.CredentialScope, forge.RepoRef, int) (*forge.PullRequest, error) {
	return nil, errors.New("forge read fault")
}

// TestMergeTrainSweep_ForgeReadErrorLeavesState: with every forge read
// failing (and every signal present to fire), nothing is invalidated.
func TestMergeTrainSweep_ForgeReadErrorLeavesState(t *testing.T) {
	f := newTrainSweepFixture(t, 3)
	delete(f.fg.refs, trainCandidateBranch(mqtBase, f.cands[1].ID))
	f.fg.prs[f.runs[1].pr].HeadSHA = "H2-moved"
	f.srv.train.forge = errReadForge{f.fg}
	if res := f.sweep(sweepD3); res.Rebuilt != "" || len(res.Invalidated) != 0 {
		t.Fatalf("sweep = %+v, want nothing", res)
	}
	f.requireNothingInvalidated()
}

// startTrainPass starts the real train pass for candidate i through begin, so
// run i's implement stage is pending with an undispatched train trigger.
func (f *trainSweepFixture) startTrainPass(i int) {
	f.t.Helper()
	c := f.cands[i]
	start, refusal := f.srv.beginMergeCandidateVerifyPass(context.Background(), f.runs[i].id, mergeCandidateVerifyParams{
		Branch: trainCandidateBranch(mqtBase, c.ID), BaseRef: mcqBase, HeadSHA: c.CandidateSHA,
		Cause: mergeCandidateCauseTrainCandidate, CandidateID: c.ID.String(), DiffBaseSHA: strings.Repeat("d", 40),
	}, mergeCandidateSystemActor())
	if refusal != nil || start == nil {
		f.t.Fatalf("start train pass for C%d: %+v", i+1, refusal)
	}
	if st := f.stageState(f.runs[i].impl.ID); st != run.StageStatePending {
		f.t.Fatalf("fixture: implement stage = %s, want pending", st)
	}
	if n := len(f.rows(f.runs[i], CategoryMergeCandidateVerified)); n != 0 {
		f.t.Fatalf("fixture: %d verified rows before the drain", n)
	}
}

// requireTriggerSettled asserts run i's train trigger was settled
// not_executed superseded and the stage restored (settled=true), or is still
// live on the pending stage (settled=false).
func (f *trainSweepFixture) requireTriggerSettled(i int, settled bool) {
	f.t.Helper()
	rows := f.payloads(f.runs[i], CategoryMergeCandidateVerified)
	st := f.stageState(f.runs[i].impl.ID)
	if !settled {
		if len(rows) != 0 || st != run.StageStatePending {
			f.t.Fatalf("run %d: %d verified rows, stage %s; want the trigger live on the pending stage", i+1, len(rows), st)
		}
		return
	}
	if len(rows) != 1 || rows[0]["result"] != mergeCandidateResultNotExecuted ||
		!strings.HasPrefix(fmt.Sprint(rows[0]["reason"]), mergeCandidateReasonSuperseded+":") {
		f.t.Fatalf("run %d verified rows = %v, want one not_executed superseded", i+1, rows)
	}
	if st == run.StageStatePending || st == run.StageStateRunning {
		f.t.Fatalf("run %d implement stage = %s, want restored to its gate", i+1, st)
	}
}

// parkedHookStore swaps the fixture's store for one whose hook runs the
// production hook and then calls after INSIDE the invalidating transaction
// (after the record is published, before COMMIT); a non-nil answer rolls
// the transaction back.
func (f *trainSweepFixture) parkedHookStore(after func() error) {
	store := mergequeue.NewPostgresStore(f.pool, mergequeue.WithInvalidationHook(
		func(ctx context.Context, tx pgx.Tx, base mergequeue.Base, rev int64, invs []mergequeue.Invalidation) error {
			if err := f.hook.hook(ctx, tx, base, rev, invs); err != nil {
				return err
			}
			return after()
		}))
	f.store = store
	f.srv.cfg.MergeQueue = store
}

// TestMergeTrainSweep_DrainSkipsLiveCandidate (S6/S8): a record published by
// an invalidation that then rolled back names a still-live candidate; the
// drain drops it with no DeleteRef and no trigger settle.
func TestMergeTrainSweep_DrainSkipsLiveCandidate(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	f.startTrainPass(1)
	f.parkedHookStore(func() error { return errors.New("commit fault after the hook") })
	if _, err := f.store.InvalidateCandidate(context.Background(), f.cands[1].Ref(), mergequeue.CauseBranchMissing); err == nil {
		t.Fatal("InvalidateCandidate committed, want the rollback")
	}
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 1 {
		t.Fatalf("fixture: pending = %+v, want the rolled-back record published", recs)
	}
	res := f.srv.drainTrainPending(context.Background(), mqtBase)
	if res.DroppedLive != 1 || res.Deleted != 0 {
		t.Fatalf("drain = %+v, want the record dropped as live", res)
	}
	if st, _ := f.state(f.cands[1].ID); st != mergequeue.CandidateVerifying {
		t.Fatalf("C2 = %s, want still verifying", st)
	}
	if len(f.fg.deleted) != 0 {
		t.Fatalf("branches deleted %v, want none for a live candidate", f.fg.deleted)
	}
	f.requireTriggerSettled(1, false)
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 0 {
		t.Fatalf("pending = %+v, want the record dropped", recs)
	}
}

// TestMergeTrainSweep_DrainWaitsForInvalidationCommit (K2): the invalidating
// transaction has run the hook (record published) but not committed; a
// concurrent drain must keep the record (its liveness read waits on the base
// lock), and the drain after COMMIT deletes the branch and settles the
// undispatched trigger. Read through the unlocked Candidates(), the drain
// sees the pre-commit live row, drops the record, and the branch leaks.
func TestMergeTrainSweep_DrainWaitsForInvalidationCommit(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	f.startTrainPass(1)
	published, release := make(chan struct{}), make(chan struct{})
	f.parkedHookStore(func() error {
		close(published)
		<-release
		return nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := f.store.InvalidateCandidate(context.Background(), f.cands[1].Ref(), mergequeue.CauseBranchMissing)
		done <- err
	}()
	select {
	case <-published:
	case <-time.After(10 * time.Second):
		t.Fatal("the hook never ran")
	}
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 1 {
		close(release)
		t.Fatalf("pending = %+v, want the published record", recs)
	}
	res := f.srv.drainTrainPendingWithin(context.Background(), mqtBase, 500*time.Millisecond)
	branch := trainCandidateBranch(mqtBase, f.cands[1].ID)
	if res.Kept != 1 || len(f.srv.train.pending.forBase(mqtBase)) != 1 || len(f.fg.deleted) != 0 {
		close(release)
		t.Fatalf("concurrent drain = %+v, pending %+v, deleted %v; want the record kept and nothing deleted",
			res, f.srv.train.pending.forBase(mqtBase), f.fg.deleted)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != 1 {
		t.Fatalf("drain after COMMIT = %+v, want the branch deleted", res)
	}
	if _, present := f.fg.refs[branch]; present || !slices.Contains(f.fg.deleted, branch) {
		t.Fatalf("C2 branch present %v (deleted %v), want deleted", present, f.fg.deleted)
	}
	f.requireTriggerSettled(1, true)
}

// TestMergeTrainSweep_DrainFenceBusyKeepsRecord: while the implement stage's
// admission fence is held elsewhere the drain neither settles nor deletes,
// and keeps the record; the next drain does both.
func TestMergeTrainSweep_DrainFenceBusyKeepsRecord(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	f.startTrainPass(1)
	if _, err := f.store.InvalidateCandidate(context.Background(), f.cands[1].Ref(), mergequeue.CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	_, unlock, ok := f.srv.tryHoldStageAdmission(context.Background(), f.runs[1].impl.ID, time.Second)
	if !ok {
		t.Fatal("fence not acquired")
	}
	res := f.srv.drainTrainPending(context.Background(), mqtBase)
	unlock()
	if res.Kept != 1 || len(f.fg.deleted) != 0 {
		t.Fatalf("drain under a busy fence = %+v, deleted %v; want kept, nothing deleted", res, f.fg.deleted)
	}
	f.requireTriggerSettled(1, false)
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != 1 {
		t.Fatalf("next drain = %+v, want deleted", res)
	}
	f.requireTriggerSettled(1, true)
}

// TestMergeTrainSweep_DrainSettlesOnlyOwnCandidateTrigger: a record for
// another (invalidated) candidate of the same run deletes its own branch
// but never settles the live trigger of the run's current candidate.
func TestMergeTrainSweep_DrainSettlesOnlyOwnCandidateTrigger(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	f.startTrainPass(1)
	other := uuid.New()
	rec := trainPendingRecord{Base: mqtBase, CandidateID: other, RunID: f.runs[1].id, Branch: trainCandidateBranch(mqtBase, other)}
	f.fg.refs[rec.Branch] = "old"
	f.srv.train.pending.add(rec)
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != 1 {
		t.Fatalf("drain = %+v, want the stale record's branch deleted", res)
	}
	if !slices.Contains(f.fg.deleted, rec.Branch) {
		t.Fatalf("deleted %v, want %s", f.fg.deleted, rec.Branch)
	}
	f.requireTriggerSettled(1, false)
}

// TestMergeTrainSweep_DrainDispatchedPassDeletesOnly: a dispatched train
// pass is its runner's: the drain deletes the branch and settles nothing.
func TestMergeTrainSweep_DrainDispatchedPassDeletesOnly(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	f.startTrainPass(1)
	f.setStage(f.runs[1].impl.ID, run.StageStateRunning)
	if _, err := f.store.InvalidateCandidate(context.Background(), f.cands[1].Ref(), mergequeue.CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != 1 {
		t.Fatalf("drain = %+v, want deleted", res)
	}
	if n := len(f.rows(f.runs[1], CategoryMergeCandidateVerified)); n != 0 || f.stageState(f.runs[1].impl.ID) != run.StageStateRunning {
		t.Fatalf("verified rows %d, stage %s; want the running pass untouched", n, f.stageState(f.runs[1].impl.ID))
	}
}

// TestMergeTrainSweep_DrainInactiveBase: records of a base that left the
// active set are drained; an active base's are left to its own pump.
func TestMergeTrainSweep_DrainInactiveBase(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	if _, err := f.store.InvalidateCandidate(context.Background(), f.cands[1].Ref(), mergequeue.CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	f.srv.drainTrainPendingInactive(context.Background(), []mergequeue.Base{mqtBase})
	if len(f.fg.deleted) != 0 {
		t.Fatalf("an active base's records were drained: %v", f.fg.deleted)
	}
	f.srv.drainTrainPendingInactive(context.Background(), nil)
	if !slices.Contains(f.fg.deleted, trainCandidateBranch(mqtBase, f.cands[1].ID)) {
		t.Fatalf("deleted %v, want C2's branch", f.fg.deleted)
	}
}

// addBogusRecords publishes n records for absent (so not live) candidates of
// run i, each with a branch at the fake.
func (f *trainSweepFixture) addBogusRecords(i, n int) []trainPendingRecord {
	var recs []trainPendingRecord
	for range n {
		id := uuid.New()
		rec := trainPendingRecord{Base: mqtBase, CandidateID: id, RunID: f.runs[i].id, Branch: trainCandidateBranch(mqtBase, id)}
		f.fg.refs[rec.Branch] = "old"
		f.srv.train.pending.add(rec)
		recs = append(recs, rec)
	}
	return recs
}

// TestMergeTrainSweep_DrainBoundedPerPump: one drain deletes at most
// trainDrainMaxPerPump branches; the rest wait for the next pump.
func TestMergeTrainSweep_DrainBoundedPerPump(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	f.addBogusRecords(0, trainDrainMaxPerPump+1)
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != trainDrainMaxPerPump || len(f.fg.deleted) != trainDrainMaxPerPump {
		t.Fatalf("drain = %+v (%d DeleteRef), want exactly %d", res, len(f.fg.deleted), trainDrainMaxPerPump)
	}
	if n := len(f.srv.train.pending.forBase(mqtBase)); n != 1 {
		t.Fatalf("pending after one drain = %d, want 1", n)
	}
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != 1 {
		t.Fatalf("next drain = %+v, want the last one", res)
	}
}

// errDeleteForge fails DeleteRef.
type errDeleteForge struct{ *trainFakeForge }

func (errDeleteForge) DeleteRef(context.Context, forge.CredentialScope, forge.RepoRef, string) error {
	return errors.New("delete fault")
}

// TestMergeTrainSweep_DrainDeleteErrorKeepsRecord: a failed DeleteRef keeps
// the record; the next drain retries it.
func TestMergeTrainSweep_DrainDeleteErrorKeepsRecord(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	recs := f.addBogusRecords(0, 1)
	f.srv.train.forge = errDeleteForge{f.fg}
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Kept != 1 || res.Deleted != 0 {
		t.Fatalf("drain = %+v, want kept", res)
	}
	f.srv.train.forge = f.fg
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != 1 || !slices.Contains(f.fg.deleted, recs[0].Branch) {
		t.Fatalf("retry drain = %+v (deleted %v), want the branch deleted", res, f.fg.deleted)
	}
}

// TestMergeTrainSweep_DrainNoForgeDropsRecord: with no forge wired the
// record is dropped (logged for manual deletion) rather than kept forever.
func TestMergeTrainSweep_DrainNoForgeDropsRecord(t *testing.T) {
	f := newTrainSweepFixture(t, 2)
	f.addBogusRecords(0, 1)
	f.srv.train.forge, f.srv.cfg.GitHub = nil, nil
	if res := f.srv.drainTrainPending(context.Background(), mqtBase); res.Deleted != 1 || len(f.fg.deleted) != 0 {
		t.Fatalf("drain = %+v (deleted %v), want the record dropped with no DeleteRef", res, f.fg.deleted)
	}
	if n := len(f.srv.train.pending.forBase(mqtBase)); n != 0 {
		t.Fatalf("pending = %d, want 0", n)
	}
}

// plainQueueStore exposes only mergequeue.Store: no candidate or train
// capability.
type plainQueueStore struct{ mergequeue.Store }

// nilPRForge answers a nil pull request with no error.
type nilPRForge struct{ *trainFakeForge }

func (nilPRForge) GetPullRequest(context.Context, forge.CredentialScope, forge.RepoRef, int) (*forge.PullRequest, error) {
	return nil, nil
}

// requireSweepNothing asserts a sweep neither rebuilt nor invalidated and no
// candidate is invalidated.
func (f *trainSweepFixture) requireSweepNothing(res trainSweepResult) {
	f.t.Helper()
	if res.Rebuilt != "" || len(res.Invalidated) != 0 {
		f.t.Fatalf("sweep = %+v, want nothing", res)
	}
	f.requireNothingInvalidated()
}

// TestMergeTrainSweep_FaultsLeaveStateUnchanged: a store without train
// capability, a store, run or forge read failing, or a refused write leaves
// every candidate as it is; the next pump retries.
func TestMergeTrainSweep_FaultsLeaveStateUnchanged(t *testing.T) {
	// arm makes every sweep signal fire: the base tip's tree moved, C2's
	// branch is missing, C3's PR head drifted and C1 is building past the
	// stale bound is not seeded (it is built).
	arm := func(f *trainSweepFixture) {
		f.fg.refs[mcqBase] = "B2"
		f.fg.commits["B2"] = &forge.GitCommit{SHA: "B2", TreeSHA: "tree-B2"}
		delete(f.fg.refs, trainCandidateBranch(mqtBase, f.cands[1].ID))
		f.fg.prs[f.runs[2].pr].HeadSHA = "H3-moved"
	}
	t.Run("no train capability", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		arm(f)
		f.srv.cfg.MergeQueue = plainQueueStore{f.store}
		f.requireSweepNothing(f.sweep(sweepD3))
		f.srv.train.pending.add(trainPendingRecord{Base: mqtBase, CandidateID: uuid.New(), RunID: f.runs[0].id, Branch: "b"})
		if res := f.srv.drainTrainPending(context.Background(), mqtBase); res != (trainDrainResult{}) {
			t.Fatalf("drain without a candidate store = %+v, want nothing", res)
		}
	})
	t.Run("candidates unreadable", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		arm(f)
		fs := newFaultTrainStore(f.trainBuildFixture, true, map[string]faultSpec{"Candidates": {n: -1}})
		f.requireSweepNothing(f.sweep(sweepD3))
		if fs.hit("Candidates") < 2 {
			t.Fatalf("%d Candidates faults, want the base-tree and candidate sweeps to read", fs.hit("Candidates"))
		}
	})
	t.Run("runs unreadable", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		arm(f)
		rr := &faultRunRepo{Repository: f.srv.cfg.RunRepo, getRun: map[uuid.UUID]bool{}}
		for _, r := range f.runs {
			rr.getRun[r.id] = true
		}
		rr.armed.Store(true)
		f.srv.cfg.RunRepo = rr
		f.requireSweepNothing(f.sweep(sweepD3))
	})
	t.Run("no forge", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		arm(f)
		f.srv.train.forge, f.srv.cfg.GitHub = nil, nil
		f.requireSweepNothing(f.sweep(sweepD3))
	})
	t.Run("base branch missing", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		delete(f.fg.refs, mcqBase)
		f.requireSweepNothing(f.sweep(sweepD3))
	})
	t.Run("base tip tree unreadable", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		f.fg.refs[mcqBase] = "B-unknown"
		f.requireSweepNothing(f.sweep(sweepD3))
	})
	t.Run("base_tree_changed rebuild refused", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		f.fg.refs[mcqBase] = "B2"
		f.fg.commits["B2"] = &forge.GitCommit{SHA: "B2", TreeSHA: "tree-B2"}
		fs := newFaultTrainStore(f.trainBuildFixture, true, map[string]faultSpec{"Rebuild": {n: -1}})
		f.requireSweepNothing(f.sweep(sweepD3))
		if fs.hit("Rebuild") != 1 {
			t.Fatalf("%d Rebuild faults, want 1", fs.hit("Rebuild"))
		}
	})
	t.Run("invalidations refused", func(t *testing.T) {
		for name, setup := range map[string]func(f *trainSweepFixture){
			"branch missing": func(f *trainSweepFixture) { delete(f.fg.refs, trainCandidateBranch(mqtBase, f.cands[1].ID)) },
			"head changed":   func(f *trainSweepFixture) { f.fg.prs[f.runs[2].pr].HeadSHA = "H3-moved" },
			"build stale": func(f *trainSweepFixture) {
				f.srv.nowFunc = func() time.Time { return time.Now().Add(time.Hour) }
				f.exec(`UPDATE merge_queue_candidates SET state = 'building', candidate_sha = NULL, candidate_tree_sha = NULL WHERE id = $1`, f.cands[2].ID)
			},
		} {
			t.Run(name, func(t *testing.T) {
				f := newTrainSweepFixture(t, 3)
				setup(f)
				fs := newFaultTrainStore(f.trainBuildFixture, true, map[string]faultSpec{"InvalidateCandidate": {n: -1}})
				f.requireSweepNothing(f.sweep(sweepD3))
				if fs.hit("InvalidateCandidate") != 1 {
					t.Fatalf("%d InvalidateCandidate faults, want 1", fs.hit("InvalidateCandidate"))
				}
			})
		}
	})
	t.Run("queue unreadable at the PR drift sweep", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		f.fg.prs[f.runs[2].pr].HeadSHA = "H3-moved"
		newFaultTrainStore(f.trainBuildFixture, true, map[string]faultSpec{"ListForBase": {n: -1}})
		f.requireSweepNothing(f.sweep(sweepD3))
	})
	t.Run("pull request absent", func(t *testing.T) {
		f := newTrainSweepFixture(t, 3)
		f.srv.train.forge = nilPRForge{f.fg}
		f.requireSweepNothing(f.sweep(sweepD3))
	})
}

// TestTrainState_RestoreDepthSignalForgets: restoring a snapshot taken when
// the base held no signal forgets the base.
func TestTrainState_RestoreDepthSignalForgets(t *testing.T) {
	f := newTrainBuildFixture(t)
	f.srv.train.observeDepthSignal(mqtBase, sweepD3.Signal())
	if !f.srv.train.tracked(mqtBase) {
		t.Fatal("fixture: the base is not tracked")
	}
	f.srv.train.restoreDepthSignal(mqtBase, depthSignalState{}, false)
	if f.srv.train.tracked(mqtBase) {
		t.Fatal("restore(had=false) kept the base's signal")
	}
}

// faultStageRewrite answers GetStage for one stage at a rewritten state.
type faultStageRewrite struct {
	run.Repository
	stage uuid.UUID
	state run.StageState
}

func (r faultStageRewrite) GetStage(ctx context.Context, id uuid.UUID) (*run.Stage, error) {
	st, err := r.Repository.GetStage(ctx, id)
	if err == nil && id == r.stage {
		cp := *st
		cp.State = r.state
		return &cp, nil
	}
	return st, err
}

// TestMergeTrainSweep_DrainFaultsKeepRecord: every read or write the drain's
// trigger settle cannot complete keeps the record (nothing deleted, the
// trigger live); an unfenced settle, a malformed newest trigger and a
// dispatch landing under the fence delete the branch without settling.
func TestMergeTrainSweep_DrainFaultsKeepRecord(t *testing.T) {
	prep := func(t *testing.T) *trainSweepFixture {
		f := newTrainSweepFixture(t, 2)
		f.startTrainPass(1)
		if _, err := f.store.InvalidateCandidate(context.Background(), f.cands[1].Ref(), mergequeue.CauseBranchMissing); err != nil {
			t.Fatalf("InvalidateCandidate: %v", err)
		}
		return f
	}
	requireKept := func(f *trainSweepFixture, res trainDrainResult) {
		f.t.Helper()
		if res.Kept != 1 || res.Deleted != 0 || len(f.fg.deleted) != 0 || len(f.srv.train.pending.forBase(mqtBase)) != 1 {
			f.t.Fatalf("drain = %+v, deleted %v; want the record kept", res, f.fg.deleted)
		}
		f.requireTriggerSettled(1, false)
	}
	requireDeletedUnsettled := func(f *trainSweepFixture, res trainDrainResult) {
		f.t.Helper()
		if res.Deleted != 1 || !slices.Contains(f.fg.deleted, trainCandidateBranch(mqtBase, f.cands[1].ID)) {
			f.t.Fatalf("drain = %+v, deleted %v; want C2's branch deleted", res, f.fg.deleted)
		}
		if n := len(f.rows(f.runs[1], CategoryMergeCandidateVerified)); n != 0 {
			f.t.Fatalf("%d verified rows, want the trigger left unsettled", n)
		}
	}
	t.Run("liveness read fails", func(t *testing.T) {
		f := prep(t)
		newFaultTrainStore(f.trainBuildFixture, true, map[string]faultSpec{"CandidateLiveUnderBaseLock": {n: -1}})
		requireKept(f, f.srv.drainTrainPending(context.Background(), mqtBase))
	})
	t.Run("implement stage list unreadable", func(t *testing.T) {
		f := prep(t)
		rr := &faultStageRepo{Repository: f.srv.cfg.RunRepo, runs: map[uuid.UUID]bool{f.runs[1].id: true}}
		rr.armed.Store(true)
		f.srv.cfg.RunRepo = rr
		requireKept(f, f.srv.drainTrainPending(context.Background(), mqtBase))
	})
	t.Run("stage re-read under the fence fails", func(t *testing.T) {
		f := prep(t)
		rr := &faultStageRepo{Repository: f.srv.cfg.RunRepo, stages: map[uuid.UUID]bool{f.runs[1].impl.ID: true}}
		rr.armed.Store(true)
		f.srv.cfg.RunRepo = rr
		requireKept(f, f.srv.drainTrainPending(context.Background(), mqtBase))
	})
	t.Run("live trigger unreadable", func(t *testing.T) {
		f := prep(t)
		ar := &faultAuditRepo{Repository: f.srv.cfg.AuditRepo, list: map[string]bool{CategoryStageMergeCandidateVerifyTriggered: true}}
		ar.armed.Store(true)
		f.srv.cfg.AuditRepo = ar
		res := f.srv.drainTrainPending(context.Background(), mqtBase)
		f.srv.cfg.AuditRepo = ar.Repository
		requireKept(f, res)
	})
	t.Run("settle record fails", func(t *testing.T) {
		f := prep(t)
		ar := &faultAuditRepo{Repository: f.srv.cfg.AuditRepo, append: map[string]bool{CategoryMergeCandidateVerified: true}}
		ar.armed.Store(true)
		f.srv.cfg.AuditRepo = ar
		res := f.srv.drainTrainPending(context.Background(), mqtBase)
		f.srv.cfg.AuditRepo = ar.Repository
		requireKept(f, res)
	})
	t.Run("run unreadable after the settle", func(t *testing.T) {
		f := prep(t)
		rr := &faultRunRepo{Repository: f.srv.cfg.RunRepo, getRun: map[uuid.UUID]bool{f.runs[1].id: true}}
		rr.armed.Store(true)
		f.srv.cfg.RunRepo = rr
		res := f.srv.drainTrainPending(context.Background(), mqtBase)
		if res.Kept != 1 || len(f.fg.deleted) != 0 {
			t.Fatalf("drain = %+v, deleted %v; want the record kept", res, f.fg.deleted)
		}
	})
	t.Run("unfenced settle deletes only", func(t *testing.T) {
		f := prep(t)
		f.srv.cfg.Orchestrator = nil
		requireDeletedUnsettled(f, f.srv.drainTrainPending(context.Background(), mqtBase))
	})
	t.Run("dispatch landed under the fence deletes only", func(t *testing.T) {
		f := prep(t)
		f.srv.cfg.RunRepo = faultStageRewrite{Repository: f.srv.cfg.RunRepo, stage: f.runs[1].impl.ID, state: run.StageStateDispatched}
		requireDeletedUnsettled(f, f.srv.drainTrainPending(context.Background(), mqtBase))
	})
	t.Run("malformed newest trigger deletes only", func(t *testing.T) {
		f := prep(t)
		kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
		stageID := f.runs[1].impl.ID
		if _, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{RunID: f.runs[1].id, StageID: &stageID,
			Timestamp: time.Now().UTC(), Category: CategoryStageMergeCandidateVerifyTriggered, ActorKind: &kind, ActorSubject: &subject,
			Payload: []byte(`{"branch":""}`)}); err != nil {
			t.Fatalf("append malformed trigger: %v", err)
		}
		requireDeletedUnsettled(f, f.srv.drainTrainPending(context.Background(), mqtBase))
	})
}
