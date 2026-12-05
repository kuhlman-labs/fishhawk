package server

// merge_queue_train_sweep.go runs the speculative train's D4 sweeps (ADR-150
// D4, #5648 slice 3). The queue pump calls sweepTrain once per pump for every
// train-tracked base, at ANY effective depth, BEFORE it builds or starts a
// pass (merge_queue_train.go owns that gate and the build/pass half). In
// order:
//
//	(a) depth (R7): the base's DepthSignal goes through the per-Server
//	    confirmation machine (trainState.observeDepthSignal). A confirmed change
//	    calls Rebuild(depth_changed); an unconfirmed one (only the unreadable
//	    inputs changed, or inputs changed at the same depth, seen once) answers
//	    HoldBuild and invalidates nothing. A failed Rebuild re-arms the machine
//	    so the next pump retries it.
//	(b) base tree: the base tip's TREE differs from a position-1 candidate's C₀
//	    tree -> Rebuild(base_tree_changed).
//	(c) branch: a built candidate whose fishhawk-queue/** branch is missing or
//	    not at Cₖ -> InvalidateCandidate(branch_missing).
//	(d) PR drift, HELD slots only (the live head's head moves go through the
//	    depth-1 cycle's re-anchor): the PR head differs from the candidate's
//	    Hₖ -> head_changed; the PR base differs from the entry's -> base_changed.
//	(e) build_stale (R8): a candidate left building longer than
//	    trainBuildStaleAfter -> InvalidateCandidate(build_stale).
//	(f) the pending-set drain (S8, K2): for each invalidated candidate the
//	    production hook published, the liveness decision is made ONLY through
//	    mergequeue CandidateLiveUnderBaseLock, which waits out (bounded) the
//	    base lock an in-flight invalidating transaction holds until COMMIT. A
//	    candidate still live (its invalidation rolled back, S6) drops the record
//	    and skips BOTH the DeleteRef and the trigger settle; a busy lock keeps
//	    the record for the next pump. Otherwise the invalidated candidate's
//	    UNDISPATCHED live train trigger is settled not_executed (superseded)
//	    under the implement stage's admission fence (a busy fence keeps the
//	    record), and then its branch is deleted.
//
// Each candidate-scoped sweep stops at its first invalidation (rule (b) took
// everything behind) and the next sweep re-reads the live candidates. A forge
// or store read error leaves state unchanged; the next pump retries.
//
// Per-pump forge-call bound of one sweepTrain call: 2 reads for the base tip
// and its tree, 1 branch read per built live candidate and 1 PR read per held
// live candidate (each at most the depth, <= mergequeue.MaxTrainDepth), and
// at most trainDrainMaxPerPump DeleteRef calls.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const (
	// trainBuildStaleAfter bounds how long a candidate may stay building
	// (R8): well beyond one CreateRef + MergeBranch + GetCommit sequence.
	trainBuildStaleAfter = 10 * time.Minute
	// trainDrainLivenessWait bounds the drain's locked liveness read: an
	// invalidating transaction still holding the base lock past it keeps the
	// record for the next pump.
	trainDrainLivenessWait = 5 * time.Second
	// trainDrainMaxPerPump bounds the DeleteRef calls one drain makes (two
	// full trains' worth of branches).
	trainDrainMaxPerPump = 2 * mergequeue.MaxTrainDepth
)

// trainSweepResult reports one sweepTrain call.
type trainSweepResult struct {
	// HoldBuild: a depth change is unconfirmed (R7) or its Rebuild failed; the
	// caller builds nothing and starts no pass this pump.
	HoldBuild bool
	// Rebuilt names the Rebuild cause this sweep committed ("" when none).
	Rebuilt mergequeue.InvalidationCause
	// Invalidated is every candidate-scoped cause this sweep committed, in
	// order.
	Invalidated []mergequeue.InvalidationCause
	// Drain is the pending-set drain's report.
	Drain trainDrainResult
}

// trainDrainResult reports one drain of a base's pending records.
type trainDrainResult struct {
	// Deleted: records whose branch was deleted (and trigger, if undispatched,
	// settled); removed from the set.
	Deleted int
	// DroppedLive: records whose candidate is still live (a rolled-back
	// invalidation); removed with neither a DeleteRef nor a trigger settle.
	DroppedLive int
	// Kept: records left for the next pump (lock or fence busy, read error).
	Kept int
}

// sweepTrain runs base's D4 sweeps and drains its pending set. eff is the
// base's effective depth as the caller resolved it this pump. A store
// without train capability sweeps nothing.
func (s *Server) sweepTrain(ctx context.Context, base mergequeue.Base, eff mergequeue.EffectiveDepth) trainSweepResult {
	var res trainSweepResult
	cs, ok1 := s.cfg.MergeQueue.(mergequeue.CandidateStore)
	ts, ok2 := s.cfg.MergeQueue.(mergequeue.TrainStore)
	if !ok1 || !ok2 {
		return res
	}
	s.sweepTrainDepth(ctx, ts, base, eff, &res)
	if res.Rebuilt == "" {
		s.sweepTrainBaseTree(ctx, cs, ts, base, &res)
	}
	if res.Rebuilt == "" {
		runs := map[uuid.UUID]*run.Run{}
		for _, sweep := range []func(context.Context, mergequeue.CandidateStore, mergequeue.Base, []mergequeue.Candidate, map[uuid.UUID]*run.Run) mergequeue.InvalidationCause{
			s.sweepTrainBranches, s.sweepTrainPRDrift, s.sweepTrainBuildStale,
		} {
			live, err := cs.Candidates(ctx, base)
			if err != nil {
				s.trainSweepWarn(ctx, base, "list candidates", err)
				break
			}
			if len(live) == 0 {
				break
			}
			if cause := sweep(ctx, cs, base, live, runs); cause != "" {
				res.Invalidated = append(res.Invalidated, cause)
			}
		}
	}
	res.Drain = s.drainTrainPending(ctx, base)
	return res
}

func (s *Server) trainSweepWarn(ctx context.Context, base mergequeue.Base, what string, err error, attrs ...slog.Attr) {
	attrs = append(attrs, slog.String("repo", base.Repo), slog.String("base_ref", base.BaseRef), slog.String("err", err.Error()))
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train sweep: "+what+" failed; state unchanged, retried next pump", attrs...)
}

// sweepTrainDepth is sweep (a): the R7-damped depth_changed rebuild.
func (s *Server) sweepTrainDepth(ctx context.Context, ts mergequeue.TrainStore, base mergequeue.Base, eff mergequeue.EffectiveDepth, res *trainSweepResult) {
	snap, had := s.train.depthSignalSnapshot(base)
	d := s.train.observeDepthSignal(base, eff.Signal())
	if d.HoldBuild { // R7: an unconfirmed change builds, starts and invalidates nothing
		res.HoldBuild = true
		return
	}
	if !d.Rebuild {
		return
	}
	if _, err := ts.Rebuild(ctx, base, mergequeue.CauseDepthChanged); err != nil {
		// Re-arm (the machine already took the new signal as confirmed), so
		// the next pump sees the same change and retries the Rebuild.
		s.train.restoreDepthSignal(base, snap, had)
		res.HoldBuild = true
		s.trainSweepWarn(ctx, base, "depth_changed rebuild", err)
		return
	}
	res.Rebuilt = mergequeue.CauseDepthChanged
}

// sweepTrainBaseTree is sweep (b): a base tip whose tree differs from a
// position-1 candidate's C₀ tree rebuilds the train.
func (s *Server) sweepTrainBaseTree(ctx context.Context, cs mergequeue.CandidateStore, ts mergequeue.TrainStore, base mergequeue.Base, res *trainSweepResult) {
	live, err := cs.Candidates(ctx, base)
	if err != nil {
		s.trainSweepWarn(ctx, base, "list candidates", err)
		return
	}
	var first *mergequeue.Candidate
	for i := range live {
		if live[i].PredecessorCandidateID == uuid.Nil {
			first = &live[i]
			break
		}
	}
	if first == nil {
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, first.RunID)
	if err != nil {
		s.trainSweepWarn(ctx, base, "read run", err)
		return
	}
	f, scope, repo, ok := s.trainForgeFor(runRow)
	if !ok {
		return
	}
	tip, found, err := f.GetBranchSHA(ctx, scope, repo, base.BaseRef)
	if err != nil || !found {
		if err == nil {
			err = errors.New("the base branch is not found")
		}
		s.trainSweepWarn(ctx, base, "read base tip", err)
		return
	}
	commit, err := f.GetCommit(ctx, scope, repo, tip)
	if err != nil || commit == nil || commit.TreeSHA == "" {
		if err == nil {
			err = errors.New("the base tip carries no tree")
		}
		s.trainSweepWarn(ctx, base, "read base tip tree", err)
		return
	}
	if commit.TreeSHA == first.PredecessorTreeSHA { // D4: the TREE, not the commit, decides
		return
	}
	if _, err := ts.Rebuild(ctx, base, mergequeue.CauseBaseTreeChanged); err != nil {
		s.trainSweepWarn(ctx, base, "base_tree_changed rebuild", err)
		return
	}
	res.Rebuilt = mergequeue.CauseBaseTreeChanged
}

// trainSweepRun reads (and caches for this sweep) a candidate's run row.
func (s *Server) trainSweepRun(ctx context.Context, runs map[uuid.UUID]*run.Run, id uuid.UUID) (*run.Run, error) {
	if r, ok := runs[id]; ok {
		return r, nil
	}
	r, err := s.cfg.RunRepo.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	runs[id] = r
	return r, nil
}

// invalidateTrainCandidate invalidates c (and, rule (b), everything behind
// it) with cause, answering whether it committed.
func (s *Server) invalidateTrainCandidate(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, c mergequeue.Candidate, cause mergequeue.InvalidationCause) bool {
	if _, err := cs.InvalidateCandidate(ctx, c.Ref(), cause); err != nil {
		s.trainSweepWarn(ctx, base, "invalidate "+string(cause), err, slog.String("candidate_id", c.ID.String()))
		return false
	}
	return true
}

// sweepTrainBranches is sweep (c): the first built candidate whose branch is
// missing or moved is invalidated branch_missing.
func (s *Server) sweepTrainBranches(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, live []mergequeue.Candidate, runs map[uuid.UUID]*run.Run) mergequeue.InvalidationCause {
	for _, c := range live {
		if c.CandidateSHA == "" { // building: sweep (e)'s
			continue
		}
		runRow, err := s.trainSweepRun(ctx, runs, c.RunID)
		if err != nil {
			s.trainSweepWarn(ctx, base, "read run", err, slog.String("candidate_id", c.ID.String()))
			continue
		}
		f, scope, repo, ok := s.trainForgeFor(runRow)
		if !ok {
			continue
		}
		sha, found, err := f.GetBranchSHA(ctx, scope, repo, trainCandidateBranch(base, c.ID))
		if err != nil {
			s.trainSweepWarn(ctx, base, "read candidate branch", err, slog.String("candidate_id", c.ID.String()))
			continue
		}
		if found && sha == c.CandidateSHA { // branch at Cₖ
			continue
		}
		if s.invalidateTrainCandidate(ctx, cs, base, c, mergequeue.CauseBranchMissing) {
			return mergequeue.CauseBranchMissing
		}
		return ""
	}
	return ""
}

// sweepTrainPRDrift is sweep (d): the first HELD slot whose PR head or base
// drifted from its candidate is invalidated head_changed / base_changed.
func (s *Server) sweepTrainPRDrift(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, live []mergequeue.Candidate, runs map[uuid.UUID]*run.Run) mergequeue.InvalidationCause {
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, base)
	if err != nil {
		s.trainSweepWarn(ctx, base, "list queue entries", err)
		return ""
	}
	state := map[uuid.UUID]mergequeue.State{}
	for _, e := range entries {
		state[e.ID] = e.State
	}
	for _, c := range live {
		if state[c.EntryID] != mergequeue.StateHeld { // held slots only: the live head is the depth-1 cycle's
			continue
		}
		runRow, err := s.trainSweepRun(ctx, runs, c.RunID)
		if err != nil {
			s.trainSweepWarn(ctx, base, "read run", err, slog.String("candidate_id", c.ID.String()))
			continue
		}
		f, scope, repo, ok := s.trainForgeFor(runRow)
		n := parsePRNumberFromURL(runRow.PullRequestURL)
		if !ok || n <= 0 {
			continue
		}
		pr, err := f.GetPullRequest(ctx, scope, repo, n)
		if err != nil || pr == nil {
			if err == nil {
				err = errors.New("no pull request returned")
			}
			s.trainSweepWarn(ctx, base, "read pull request", err, slog.String("candidate_id", c.ID.String()))
			continue
		}
		var cause mergequeue.InvalidationCause
		switch {
		case pr.HeadSHA != c.HeadSHA: // PR head drift from the anchored Hₖ
			cause = mergequeue.CauseHeadChanged
		case pr.BaseRef != base.BaseRef: // PR base drift from the entry's base
			cause = mergequeue.CauseBaseChanged
		default:
			continue
		}
		if s.invalidateTrainCandidate(ctx, cs, base, c, cause) {
			return cause
		}
		return ""
	}
	return ""
}

// sweepTrainBuildStale is sweep (e, R8): the first candidate left building
// past trainBuildStaleAfter is invalidated build_stale; the hook queues its
// branch (if CreateRef ran) for the drain.
func (s *Server) sweepTrainBuildStale(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, live []mergequeue.Candidate, _ map[uuid.UUID]*run.Run) mergequeue.InvalidationCause {
	now := s.nowFunc()
	for _, c := range live {
		if c.State != mergequeue.CandidateBuilding || now.Sub(c.CreatedAt) <= trainBuildStaleAfter { // build_stale bound
			continue
		}
		if s.invalidateTrainCandidate(ctx, cs, base, c, mergequeue.CauseBuildStale) {
			return mergequeue.CauseBuildStale
		}
		return ""
	}
	return ""
}

// drainTrainPending is sweep (f) with the production liveness wait.
func (s *Server) drainTrainPending(ctx context.Context, base mergequeue.Base) trainDrainResult {
	return s.drainTrainPendingWithin(ctx, base, trainDrainLivenessWait)
}

// drainTrainPendingInactive drains the pending records of every base NOT in
// active (a base that left the queue's active set still owes its branch
// deletions).
func (s *Server) drainTrainPendingInactive(ctx context.Context, active []mergequeue.Base) {
	for _, b := range s.train.pending.bases() {
		isActive := false
		for _, a := range active {
			if a == b {
				isActive = true
				break
			}
		}
		if !isActive {
			s.drainTrainPending(ctx, b)
		}
	}
}

// trainDrainOutcome is one record's drain answer.
type trainDrainOutcome int

const (
	trainDrainKept trainDrainOutcome = iota
	trainDrainDeleted
	trainDrainDroppedLive
)

// drainTrainPendingWithin drains up to trainDrainMaxPerPump of base's
// records, each liveness read bounded by wait.
func (s *Server) drainTrainPendingWithin(ctx context.Context, base mergequeue.Base, wait time.Duration) trainDrainResult {
	var res trainDrainResult
	cs, ok := s.cfg.MergeQueue.(mergequeue.CandidateStore)
	if !ok {
		return res
	}
	recs := s.train.pending.forBase(base)
	if len(recs) > trainDrainMaxPerPump { // per-pump DeleteRef bound
		recs = recs[:trainDrainMaxPerPump]
	}
	for _, rec := range recs {
		switch s.drainTrainPendingRecord(ctx, cs, rec, wait) {
		case trainDrainDeleted:
			s.train.pending.remove(rec)
			res.Deleted++
		case trainDrainDroppedLive:
			s.train.pending.remove(rec)
			res.DroppedLive++
		default:
			res.Kept++
		}
	}
	return res
}

func (s *Server) drainTrainPendingRecord(ctx context.Context, cs mergequeue.CandidateStore, rec trainPendingRecord, wait time.Duration) trainDrainOutcome {
	attrs := []slog.Attr{slog.String("candidate_id", rec.CandidateID.String()), slog.String("branch", rec.Branch)}
	// K2: the liveness decision is made ONLY under the base lock the
	// invalidating transaction holds until COMMIT, so a pre-commit row is
	// never read. A lock still held past wait keeps the record.
	lctx, cancel := context.WithTimeout(ctx, wait)
	live, err := cs.CandidateLiveUnderBaseLock(lctx, rec.Base, rec.CandidateID)
	cancel()
	if err != nil {
		s.trainSweepWarn(ctx, rec.Base, "drain liveness read", err, attrs...)
		return trainDrainKept
	}
	if live { // S6/S8: the invalidation rolled back; neither DeleteRef nor the trigger settle
		return trainDrainDroppedLive
	}
	if !s.settleDrainedTrainTrigger(ctx, rec) {
		return trainDrainKept
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, rec.RunID)
	if err != nil {
		s.trainSweepWarn(ctx, rec.Base, "read run", err, attrs...)
		return trainDrainKept
	}
	f, scope, repo, ok := s.trainForgeFor(runRow)
	if !ok {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train drain: no forge is wired for the run; the candidate branch is left for manual deletion", attrs...)
		return trainDrainDeleted
	}
	if err := f.DeleteRef(ctx, scope, repo, rec.Branch); err != nil {
		s.trainSweepWarn(ctx, rec.Base, "delete candidate branch", err, attrs...)
		return trainDrainKept
	}
	return trainDrainDeleted
}

// settleDrainedTrainTrigger settles the invalidated candidate's live train
// trigger not_executed (superseded) when its implement stage has NOT
// dispatched it, under the stage's admission fence; it answers false when the
// record must be kept (a read error, a busy fence, or a settle that wrote
// nothing). A dispatched or running pass is its runner's: the deleted branch
// makes it report not_executed, and its verdict is fenced off the invalidated
// candidate.
func (s *Server) settleDrainedTrainTrigger(ctx context.Context, rec trainPendingRecord) bool {
	attrs := []slog.Attr{slog.String("candidate_id", rec.CandidateID.String()), slog.String("run_id", rec.RunID.String())}
	impl, err := s.implementStageStrict(ctx, rec.RunID)
	if err != nil {
		s.trainSweepWarn(ctx, rec.Base, "read implement stage", err, attrs...)
		return false
	}
	if impl == nil || !trainStageUndispatched(impl.State) {
		return true
	}
	fctx, unlock, acquired := s.tryHoldStageAdmission(ctx, impl.ID, stageAdmissionTryWait)
	if !acquired { // busy fence: keep the record for the next pump
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "merge train drain: implement stage admission fence busy; record kept", attrs...)
		return false
	}
	defer unlock()
	// Re-read under the fence: a dispatch may have landed meanwhile.
	impl, err = s.cfg.RunRepo.GetStage(fctx, impl.ID)
	if err != nil {
		s.trainSweepWarn(ctx, rec.Base, "re-read implement stage", err, attrs...)
		return false
	}
	if !trainStageUndispatched(impl.State) {
		return true
	}
	live, err := s.liveMergeCandidateTrigger(fctx, rec.RunID, impl.ID)
	if errors.Is(err, errMergeCandidateTriggerPayload) {
		return true // a malformed newest trigger is no train pass of this candidate
	}
	if err != nil {
		s.trainSweepWarn(ctx, rec.Base, "read live trigger", err, attrs...)
		return false
	}
	if live == nil || !live.payload.isTrain() || live.payload.CandidateID != rec.CandidateID.String() { // only THIS candidate's pass
		return true
	}
	reason := fmt.Sprintf("%s: train candidate %s was invalidated before its pass dispatched, so the pass was withdrawn; no verify ran",
		mergeCandidateReasonSuperseded, rec.CandidateID)
	step, serr := s.settleTrainTriggerSuperseded(fctx, rec.RunID, impl, live, reason)
	if errors.Is(serr, errTrainSupersedeUnfenced) {
		// No Orchestrator: there is no fence, so nothing was written and no
		// pump-started train pass exists here; the branch is still deleted.
		s.trainSweepWarn(ctx, rec.Base, "settle invalidated candidate's trigger", serr, attrs...)
		return true
	}
	switch step {
	case mergeCandidateSettled, mergeCandidateSettleTriggerReplaced, mergeCandidateSettleNoLiveTrigger:
		return true
	case mergeCandidateSettleRecordFailed, mergeCandidateSettleReadFailed:
		if serr == nil {
			serr = errors.New(mergeCandidateSettleStepName(step))
		}
		s.trainSweepWarn(ctx, rec.Base, "settle invalidated candidate's trigger", serr, attrs...)
		return false
	default: // the trigger is consumed; the stage walk stopped (the existing settle surface)
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train drain: trigger settled but the implement stage was not restored",
			append(attrs, slog.String("settle_step", mergeCandidateSettleStepName(step)))...)
		return true
	}
}

// trainStageUndispatched reports whether an implement stage in state st has
// not handed its pass to a runner.
func trainStageUndispatched(st run.StageState) bool {
	return st == run.StageStatePending || st == run.StageStateAwaitingHostDispatch
}

// depthSignalSnapshot copies base's depth-signal confirmation state (ok=false
// when the base holds none), so a failed Rebuild can re-arm it.
func (t *trainState) depthSignalSnapshot(base mergequeue.Base) (depthSignalState, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.signals[base]
	if !ok {
		return depthSignalState{}, false
	}
	cp := depthSignalState{confirmed: st.confirmed}
	if st.pending != nil {
		p := *st.pending
		cp.pending = &p
	}
	return cp, true
}

// restoreDepthSignal puts back a snapshot depthSignalSnapshot took (had=false
// forgets the base).
func (t *trainState) restoreDepthSignal(base mergequeue.Base, snap depthSignalState, had bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !had {
		delete(t.signals, base)
		return
	}
	cp := snap
	t.signals[base] = &cp
}
