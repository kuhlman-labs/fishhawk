package server

// merge_queue_train.go drives the speculative merge train from the queue
// pump (ADR-150 D2, D3, D4, D6; #5648 slice 4). runTrainCycle is the train
// half of a DETACHED or PERIODIC pump only (K8): pumpMergeCandidateQueueCycle
// runs it after the depth-1 pump when its detached flag is set, and no
// request-path caller (the synchronous pumps in merge_candidate_queue.go and
// merge_queue_eject.go's settle helpers) sets it, so a request never waits on
// a forge call the train makes.
//
// One cycle for a base, in order:
//
//  1. Tracking gate (R1). The base's effective depth is resolved from the
//     head entry's run. The base is train-tracked when that run declares a
//     depth above 1, the per-Server state holds a depth signal for it, or the
//     pending set holds records for it; an untracked base reads and writes
//     nothing more.
//  2. Sweeps at ANY depth (merge_queue_train_sweep.go): damped depth_changed,
//     base_tree_changed, branch, PR drift, build_stale and the pending drain.
//  3. Build-and-pass gate: depth above 1, no unconfirmed depth change, no
//     occupancy on the base (R0; the store re-checks), and the window store
//     and the Orchestrator wired (S2: a train append only ever runs inside
//     StartCandidatePass under the implement stage's admission fence).
//  4. Verdicts: passed/failed rows pulled by candidate_id (RecordVerdict,
//     fenced), not_executed by class (K1, trainNotExecutedClassOf), and D6
//     for the first failed candidate (trainEjectOnRed).
//  5. Build the missing candidates (merge_queue_train_build.go).
//  6. Passes in position order (trainStartPasses).
//
// Per-pump forge-call bound of one cycle: the sweep's bound (see
// merge_queue_train_sweep.go), plus per built slot one PR read and three
// writes/reads (CreateRef, MergeBranch, GetCommit), plus two base-tip reads
// at position 1, plus one GetCommit for the live head's verified tree per D6
// attempt (at most one per cycle). Every count is bounded by the depth
// (<= mergequeue.MaxTrainDepth).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// trainPassParkedKey is the merge_candidate_queue_held payload key naming a
// parked train pass's reason (K1 park surface; no API field).
const trainPassParkedKey = "train_pass_parked"

// trainNotExecutedClass is K1's A' mapping of a train not_executed reason.
type trainNotExecutedClass int

const (
	// trainNERetry: runner_failed, reopen_failed and any unclassified
	// reason — re-trigger ONCE at the same C(k); a further one parks.
	trainNERetry trainNotExecutedClass = iota
	// trainNERebuild: the candidate ref cannot be fetched or does not anchor
	// at C(k) (D3's fetch-failure class) — invalidate pass_not_executed and
	// rebuild, never re-trigger.
	trainNERebuild
	// trainNEClamp: the runner lacks the train capability — no re-trigger;
	// D1 clamps the base to depth 1 and the sweep rebuilds.
	trainNEClamp
	// trainNENothing: our own supersede, a merge window's return to place or a
	// pass that never started because a later stage was at work — nothing.
	trainNENothing
)

// trainNotExecutedClass classifies a not_executed row. A pass that never started
// is known by the server's own field, never by the reason text.
func (p mergeCandidateVerifiedPayload) trainNotExecutedClass() trainNotExecutedClass {
	if p.NotStarted {
		return trainNENothing
	}
	return trainNotExecutedClassOf(p.Reason)
}

// trainNotExecutedClassOf classifies a not_executed reason by its leading
// token (the text before the first ':').
func trainNotExecutedClassOf(reason string) trainNotExecutedClass {
	token, _, _ := strings.Cut(reason, ":")
	switch strings.TrimSpace(token) {
	case mergeCandidateReasonTrainAnchorMissing, mergeCandidateReasonTrainAnchorMismatch,
		"head_moved", "branch_fetch_failed", "diff_base_fetch_failed", "diff_base_not_ancestor":
		return trainNERebuild
	case mergeCandidateReasonRunnerCapabilityMissing, mergeCandidateReasonCapabilityAbsent:
		return trainNEClamp
	case mergeCandidateReasonSuperseded, mergeCandidateReasonSupersededByHeadOfLine,
		mergeWindowReasonBarrier, mergeWindowReasonUnreadable:
		return trainNENothing
	}
	return trainNERetry
}

// trainCycleResult reports one runTrainCycle call (tests read it).
type trainCycleResult struct {
	Tracked bool
	Gated   string // why build/passes were skipped ("" when they ran)
	Sweep   trainSweepResult
	Parked  []uuid.UUID
	Ejected []uuid.UUID
	Started []uuid.UUID
	Skipped []uuid.UUID // a pass start refused this pump (K5)
}

// trainPumpBeforeBegin is a TEST-ONLY seam: called with each candidate right
// before the pump's pass start for it. Nil in production.
var trainPumpBeforeBegin func(c mergequeue.Candidate)

// trainPumpBeforeEject is a TEST-ONLY seam: called right before the D6
// EjectOnTrainRed call. Nil in production.
var trainPumpBeforeEject func(c mergequeue.Candidate)

// pumpMergeCandidateQueueCycle is the pump the DETACHED and periodic callers
// run: the depth-1 pump, then — only when detached — the train cycle (K8).
func (s *Server) pumpMergeCandidateQueueCycle(ctx context.Context, base mergequeue.Base, detached bool) {
	s.pumpMergeCandidateQueue(ctx, base)
	if detached { // K8: the train cycle never runs inline in a request path
		s.runTrainCycle(ctx, base)
	}
}

// runTrainCycle runs base's train cycle once (see the file comment).
func (s *Server) runTrainCycle(ctx context.Context, base mergequeue.Base) trainCycleResult {
	var res trainCycleResult
	cs, ok1 := s.cfg.MergeQueue.(mergequeue.CandidateStore)
	_, ok2 := s.cfg.MergeQueue.(mergequeue.TrainStore)
	if !ok1 || !ok2 || s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil || s.train == nil {
		return res
	}
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, base)
	if err != nil {
		s.trainSweepWarn(ctx, base, "list queue entries", err)
		return res
	}
	var head *mergequeue.Entry
	for i := range entries {
		if entries[i].State.Active() {
			head = &entries[i]
			break
		}
	}
	pending := len(s.train.pending.forBase(base)) > 0
	if head == nil { // an empty line: only the drain is owed
		if pending {
			res.Sweep.Drain = s.drainTrainPending(ctx, base)
		}
		s.train.forgetDepthSignal(base)
		return res
	}
	headRun, err := s.cfg.RunRepo.GetRun(ctx, head.RunID)
	if err != nil {
		s.trainSweepWarn(ctx, base, "read head run", err)
		return res
	}
	eff := s.resolveTrainDepth(ctx, base, headRun)
	if eff.Declared <= 1 && !s.train.tracked(base) && !pending { // R1: an untracked base is untouched
		return res
	}
	res.Tracked = true
	res.Sweep = s.sweepTrain(ctx, base, eff)
	if eff.Declared <= 1 && res.Sweep.Rebuilt == "" { // left train tracking once nothing is live or owed
		if live, err := cs.Candidates(ctx, base); err == nil && len(live) == 0 && len(s.train.pending.forBase(base)) == 0 {
			s.train.forgetDepthSignal(base)
		}
	}
	if res.Gated = s.trainBuildGate(ctx, base, eff, res.Sweep); res.Gated != "" {
		return res
	}
	s.trainPullVerdicts(ctx, cs, base, &res)
	_ = s.buildTrainCandidates(ctx, base, eff.Depth)
	s.trainStartPasses(ctx, cs, base, &res)
	return res
}

// trainBuildGate answers why base builds and starts nothing this pump ("":
// it may).
func (s *Server) trainBuildGate(ctx context.Context, base mergequeue.Base, eff mergequeue.EffectiveDepth, sw trainSweepResult) string {
	switch {
	case eff.Depth <= 1:
		return "effective depth 1"
	case sw.HoldBuild:
		return "depth change unconfirmed"
	case s.mergeWindows == nil || s.cfg.Orchestrator == nil: // S2: no fenced, store-gated append
		return "the window store or the orchestrator is not wired"
	}
	if occ, ok := s.cfg.MergeQueue.(mergequeue.OccupancyStore); ok {
		rows, err := occ.OccupanciesForBase(ctx, base)
		if err != nil {
			s.trainSweepWarn(ctx, base, "read base occupancy", err)
			return "occupancy unreadable"
		}
		if len(rows) > 0 { // R0: an occupied base builds and starts nothing
			return "the base is occupied"
		}
	}
	return ""
}

// trainCandidateRows is one candidate's view of its run chain.
type trainCandidateRows struct {
	verdicts      []mergeCandidateVerifiedPayload // in chain order, Sequence set
	lastTrigger   int64                           // newest trigger sequence for the candidate (0: none)
	triggers      map[int64]mergeCandidateVerifyTrigger
	retryNE       []mergeCandidateVerifiedPayload // retry-class not_executed rows
	parkedLogged  bool                            // a park row already follows the newest retry row
	lastVerdictSq int64
}

// trainRowsFor reads run's verdict and trigger rows for candidate id.
func (s *Server) trainRowsFor(ctx context.Context, runID, id uuid.UUID) (trainCandidateRows, error) {
	return s.trainRowsForCandidate(ctx, runID, id.String())
}

// trainRowsForCandidate is trainRowsFor keyed by the candidate_id string the
// rows carry (begin's fenced K1 re-read holds only that string).
func (s *Server) trainRowsForCandidate(ctx context.Context, runID uuid.UUID, cid string) (trainCandidateRows, error) {
	out := trainCandidateRows{triggers: map[int64]mergeCandidateVerifyTrigger{}}
	vs, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeCandidateVerified)
	if err != nil {
		return out, err
	}
	for _, e := range vs {
		var p mergeCandidateVerifiedPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.CandidateID != cid {
			continue
		}
		p.Sequence = e.Sequence
		out.verdicts = append(out.verdicts, p)
		out.lastVerdictSq = e.Sequence
		if p.Result == mergeCandidateResultNotExecuted && p.trainNotExecutedClass() == trainNERetry {
			out.retryNE = append(out.retryNE, p)
		}
	}
	ts, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageMergeCandidateVerifyTriggered)
	if err != nil {
		return out, err
	}
	for _, e := range ts {
		var t mergeCandidateVerifyTrigger
		if json.Unmarshal(e.Payload, &t) != nil || t.CandidateID != cid {
			continue
		}
		out.triggers[e.Sequence] = t
		out.lastTrigger = e.Sequence
	}
	if n := len(out.retryNE); n > 0 {
		held, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeCandidateQueueHeld)
		if err != nil {
			return out, err
		}
		for _, e := range held {
			var m map[string]any
			if json.Unmarshal(e.Payload, &m) == nil && m["candidate_id"] == cid && m[trainPassParkedKey] != nil &&
				e.Sequence > out.retryNE[n-1].Sequence {
				out.parkedLogged = true
			}
		}
	}
	return out, nil
}

// inFlight reports a trigger newer than every verdict for the candidate.
func (r trainCandidateRows) inFlight() bool { return r.lastTrigger > r.lastVerdictSq }

// newest is the newest verdict row (nil: none).
func (r trainCandidateRows) newest() *mergeCandidateVerifiedPayload {
	if len(r.verdicts) == 0 {
		return nil
	}
	return &r.verdicts[len(r.verdicts)-1]
}

// retryBoundReached reports K1's one-retry bound spent: two or more
// retry-class not_executed verdicts, the newest verdict itself one of them.
// beginMergeCandidateVerifyPass re-reads it under the stage admission fence,
// so two pumps racing one candidate cannot start a third pass.
func (r trainCandidateRows) retryBoundReached() bool {
	n := r.newest()
	return len(r.retryNE) >= 2 && n != nil && n.Result == mergeCandidateResultNotExecuted &&
		n.trainNotExecutedClass() == trainNERetry
}

// parked reports K1's park: the retry bound is reached and no trigger
// follows the newest verdict.
func (r trainCandidateRows) parked() bool { return r.retryBoundReached() && !r.inFlight() }

// trainPullVerdicts records each verifying candidate's reported verdict,
// applies the not_executed classes and then D6 to the first failed
// candidate.
func (s *Server) trainPullVerdicts(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, res *trainCycleResult) {
	live, err := cs.Candidates(ctx, base)
	if err != nil {
		s.trainSweepWarn(ctx, base, "list candidates", err)
		return
	}
	for _, c := range live {
		if c.State != mergequeue.CandidateVerifying {
			continue
		}
		rows, err := s.trainRowsFor(ctx, c.RunID, c.ID)
		if err != nil {
			s.trainSweepWarn(ctx, base, "read candidate chain", err, slog.String("candidate_id", c.ID.String()))
			continue
		}
		v := rows.newest()
		if v == nil || rows.inFlight() || v.HeadSHA != c.CandidateSHA || v.DiffBaseSHA != c.PredecessorSHA {
			continue
		}
		switch v.Result {
		case mergeCandidateResultPassed, mergeCandidateResultFailed:
			if _, err := cs.RecordVerdict(ctx, c.Ref(), mergequeue.VerdictOutcome(v.Result)); err != nil { // fenced: a late result changes nothing
				s.trainSweepWarn(ctx, base, "record verdict", err, slog.String("candidate_id", c.ID.String()))
			}
		case mergeCandidateResultNotExecuted:
			switch v.trainNotExecutedClass() {
			case trainNERebuild: // D3 fetch-failure class: invalidate and rebuild, no re-trigger
				s.invalidateTrainCandidate(ctx, cs, base, c, mergequeue.CausePassNotExecuted)
			case trainNERetry:
				if rows.parked() {
					s.surfaceTrainPark(ctx, base, c, rows, res)
				}
			case trainNENothing:
				if v.NotStarted && c.PassStartedAt != nil {
					s.returnUnstartedTrainPass(ctx, base, c)
				}
			}
		}
	}
	s.trainEjectOnRed(ctx, cs, base, res)
}

// returnUnstartedTrainPass clears the start stamp of a candidate whose newest pass
// never started, when the settlement could not do it itself. The stamp would make
// an operator merge window wait for a pass that does not exist. It re-reads the
// chain under the stage admission fence, so it never clears the stamp of a pass
// another pump has started meanwhile.
func (s *Server) returnUnstartedTrainPass(ctx context.Context, base mergequeue.Base, c mergequeue.Candidate) {
	impl, err := s.implementStageStrict(ctx, c.RunID)
	if err != nil || impl == nil {
		return
	}
	ctx, unlock, ok := s.tryHoldStageAdmission(ctx, impl.ID, stageAdmissionTryWait)
	if !ok {
		return
	}
	defer unlock()
	rows, err := s.trainRowsFor(ctx, c.RunID, c.ID)
	if err != nil || rows.inFlight() || rows.newest() == nil || !rows.newest().NotStarted {
		return
	}
	if _, err := s.mergeWindows.starter.ReturnCandidateToPrePass(ctx, c.ID); err != nil {
		s.trainSweepWarn(ctx, base, "clear the start of a pass that never started", err, slog.String("candidate_id", c.ID.String()))
	}
}

// surfaceTrainPark records K1's park: a WARN log every pump and, once per
// park, a merge_candidate_queue_held row on the run's chain naming the
// not_executed cause. The pump starts no pass for a parked candidate; an
// operator re-trigger (a newer trigger) un-parks it.
func (s *Server) surfaceTrainPark(ctx context.Context, base mergequeue.Base, c mergequeue.Candidate, rows trainCandidateRows, res *trainCycleResult) {
	res.Parked = append(res.Parked, c.ID)
	reason := fmt.Sprintf("train candidate %s at position %d was not executed twice (last: %s); its pass is parked for an operator re-trigger and is neither re-triggered nor rebuilt",
		c.ID, c.Position, rows.newest().Reason)
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train: candidate pass parked",
		slog.String("repo", base.Repo), slog.String("base_ref", base.BaseRef),
		slog.String("candidate_id", c.ID.String()), slog.String("run_id", c.RunID.String()), slog.String("reason", reason))
	if rows.parkedLogged {
		return
	}
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, base)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.ID == c.EntryID {
			s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueHeld, e,
				map[string]any{"candidate_id": c.ID.String(), trainPassParkedKey: reason})
			return
		}
	}
}

// trainEjectOnRed applies D6 (R3, S3, S10) to the first failed candidate.
// While the run's implement stage still runs (the report handler has not
// restored it) the red is held. Otherwise EjectOnTrainRed decides under the
// base lock; only a Settled answer writes the settled row carrying the
// candidate_id (the R4 binding, BEFORE the route), routes the train fix-up
// and writes merge_queue_ejected (no candidate_id).
func (s *Server) trainEjectOnRed(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, res *trainCycleResult) {
	live, err := cs.Candidates(ctx, base)
	if err != nil {
		return
	}
	var red *mergequeue.Candidate
	for i := range live {
		if live[i].State == mergequeue.CandidateFailed {
			red = &live[i]
			break
		}
	}
	if red == nil {
		return
	}
	c := *red
	attrs := []slog.Attr{slog.String("candidate_id", c.ID.String()), slog.String("run_id", c.RunID.String())}
	impl, err := s.implementStageStrict(ctx, c.RunID)
	if err != nil || impl == nil {
		return
	}
	switch impl.State { // S3: never settle while the stage has not been restored
	case run.StageStateRunning, run.StageStateDispatched, run.StageStatePending, run.StageStateAwaitingHostDispatch:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "merge train: red held while the implement stage is "+string(impl.State), attrs...)
		return
	}
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, base)
	if err != nil {
		return
	}
	var entry *mergequeue.Entry
	var liveEntry *mergequeue.Entry
	for i := range entries {
		if entries[i].ID == c.EntryID {
			entry = &entries[i]
		}
		if entries[i].State == mergequeue.StateLive {
			liveEntry = &entries[i]
		}
	}
	if entry == nil {
		return
	}
	rows, err := s.trainRowsFor(ctx, c.RunID, c.ID)
	if err != nil {
		return
	}
	v := rows.newest()
	if v == nil || v.Result != mergeCandidateResultFailed {
		return
	}
	trigger, ok := rows.triggers[v.TriggerSequence]
	if !ok {
		return
	}
	liveTree := s.trainLiveHeadVerifiedTree(ctx, liveEntry)
	ts, ok := s.cfg.MergeQueue.(mergequeue.TrainStore)
	if !ok {
		return
	}
	_, slots, err := ts.TrainOrder(ctx, base)
	if err != nil {
		return
	}
	red2 := trainRedContext{HeadSHA: c.HeadSHA, Position: c.Position}
	for _, sl := range slots {
		if sl.EntryID == c.EntryID {
			break
		}
		red2.Ahead = append(red2.Ahead, trainAheadEntry{RunID: sl.RunID, HeadSHA: sl.HeadSHA})
	}
	if trainPumpBeforeEject != nil {
		trainPumpBeforeEject(c)
	}
	ej, err := cs.EjectOnTrainRed(ctx, mergequeue.EjectOnTrainRedRequest{Ref: c.Ref(), EntryEpoch: entry.AdmissionEpoch,
		LiveHeadVerifiedTreeSHA: liveTree, Reason: mergeCandidateQueueReasonVerifyFailed})
	if err != nil {
		s.trainSweepWarn(ctx, base, "eject on train red", err, attrs...)
		return
	}
	if !ej.Settled { // the red stays held (or a rebuild discarded it)
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "merge train: red held", append(attrs, slog.String("refusal", ej.Refusal))...)
		return
	}
	res.Ejected = append(res.Ejected, c.ID)
	settled := ej.Settle.Entry
	s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueSettled, settled, map[string]any{
		"from_state": string(entry.State), mergeCandidateQueueSettledCandidateIDKey: c.ID.String(), // R4 binding, BEFORE the route
	})
	runRow, err := s.cfg.RunRepo.GetRun(ctx, c.RunID)
	if err != nil {
		runRow = nil
	}
	routed, refusal := s.routeTrainCandidateFailure(ctx, runRow, impl.ID, &trigger, red2)
	s.writeMergeQueueEjected(ctx, settled, mergeQueueEjection{FixupRouted: &routed, Refusal: refusal}) // S10: no candidate_id
}

// trainLiveHeadVerifiedTree is the tree of the LIVE entry's anchored head
// when its depth-1 verdict there passed ("" otherwise, or on a read error).
func (s *Server) trainLiveHeadVerifiedTree(ctx context.Context, e *mergequeue.Entry) string {
	if e == nil || e.AnchoredHeadSHA == "" {
		return ""
	}
	v, err := s.newestMergeCandidateVerdict(ctx, e.RunID, e.AnchoredHeadSHA)
	if err != nil || v == nil || v.Result != mergeCandidateResultPassed {
		return ""
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, e.RunID)
	if err != nil {
		return ""
	}
	f, scope, repo, ok := s.trainForgeFor(runRow)
	if !ok {
		return ""
	}
	commit, err := f.GetCommit(ctx, scope, repo, e.AnchoredHeadSHA)
	if err != nil || commit == nil {
		return ""
	}
	return commit.TreeSHA
}

// trainStartPasses starts passes in position order: never for the LIVE
// entry's run; an identical-key PASSED verdict is adopted (a failed one is
// not: the candidate runs its own pass so D6 has its own verdict and trigger
// rows to settle, eject and route); a parked, clamped or
// in-flight candidate is left; and no candidate starts while one ahead of it
// has neither started nor a verdict. A refused start (ErrBaseOccupied,
// ErrStaleCandidate, a busy fence, a standing window, ...) skips the
// candidate this pump with no eject and no invalidation (K5).
func (s *Server) trainStartPasses(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, res *trainCycleResult) {
	live, err := cs.Candidates(ctx, base)
	if err != nil {
		return
	}
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, base)
	if err != nil {
		return
	}
	state := map[uuid.UUID]mergequeue.State{}
	for _, e := range entries {
		state[e.ID] = e.State
	}
	for _, c := range live {
		if state[c.EntryID] == mergequeue.StateLive { // no train pass for the live head's run
			continue
		}
		if c.State != mergequeue.CandidateVerifying { // building (unstarted) stops; a verdict continues
			if c.State == mergequeue.CandidateBuilding {
				return
			}
			continue
		}
		if v, found, err := cs.ReusableVerdict(ctx, mergequeue.VerdictKey{AccountID: c.Base.AccountID, Repo: c.Base.Repo,
			VerifyConfig: c.VerifyConfig, PredecessorTreeSHA: c.PredecessorTreeSHA, CandidateTreeSHA: c.CandidateTreeSHA}); err == nil && found {
			if v.Outcome != mergequeue.VerdictPassed { // D3 permits reuse; D6 needs a red's own chain rows
				s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "merge train: non-passed reusable verdict not adopted; starting the candidate's own pass",
					slog.String("candidate_id", c.ID.String()), slog.String("outcome", string(v.Outcome)))
			} else if _, err := cs.AdoptVerdict(ctx, c.Ref()); err == nil {
				continue
			}
		}
		rows, err := s.trainRowsFor(ctx, c.RunID, c.ID)
		if err != nil {
			return
		}
		if rows.inFlight() || rows.parked() { // a cheap early exit; begin's fenced re-read is the authority
			continue // started (a parked pass counts as started; positions behind stay held under D6)
		}
		if n := rows.newest(); n != nil && n.Result == mergeCandidateResultNotExecuted {
			switch n.trainNotExecutedClass() {
			case trainNEClamp, trainNERebuild: // never re-triggered
				continue
			}
		}
		if n := rows.newest(); n != nil && (n.Result == mergeCandidateResultPassed || n.Result == mergeCandidateResultFailed) &&
			n.HeadSHA == c.CandidateSHA {
			continue // a verdict the next pull records
		}
		if trainPumpBeforeBegin != nil {
			trainPumpBeforeBegin(c)
		}
		start, refusal := s.beginMergeCandidateVerifyPass(ctx, c.RunID, mergeCandidateVerifyParams{
			Branch: trainCandidateBranch(base, c.ID), BaseRef: base.BaseRef, HeadSHA: c.CandidateSHA,
			Cause: mergeCandidateCauseTrainCandidate, CandidateID: c.ID.String(), DiffBaseSHA: c.PredecessorSHA,
		}, mergeCandidateSystemActor())
		if refusal != nil || start == nil { // K5: skip this candidate this pump; nothing behind starts
			res.Skipped = append(res.Skipped, c.ID)
			reason := "no start answer"
			if refusal != nil {
				reason = refusal.Reason
			}
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "merge train: pass start skipped this pump",
				slog.String("candidate_id", c.ID.String()), slog.String("reason", reason))
			return
		}
		if start.Triggered {
			res.Started = append(res.Started, c.ID)
		}
	}
}
