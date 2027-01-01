package server

// merge_queue_train_test.go pins the train cycle the queue pump drives
// (ADR-150 D2, D3, D4, D6; #5648 slice 4) end to end over the real
// PostgresStore, the production InvalidationHook (the K6 fixture in
// merge_queue_train_build_test.go), the fenced train start, the audit chain
// and an in-process forge: the K8 detached-only gate, the R1 tracking gate,
// position-ordered passes, K1's not_executed classes and park, K5's skip on a
// refused start, and D6's held red while the stage runs (S3) and its settle
// (S10).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// mtSpec declares a verify command, delegated fix-up routing and depth 3.
const mtSpec = mcvDelegatedV2SpecYAML + "merge_queue:\n  depth: 3\n"

var mtBaseTip = strings.Repeat("b", 40)

// hexTrainForge is the K6 fake forge with full-hex merge commits (a train
// diff base must be an object id) and a call counter.
type hexTrainForge struct {
	*trainFakeForge
	calls atomic.Int64
}

func (g *hexTrainForge) CreateRef(ctx context.Context, sc forge.CredentialScope, r forge.RepoRef, branch, sha string) error {
	g.calls.Add(1)
	return g.trainFakeForge.CreateRef(ctx, sc, r, branch, sha)
}

func (g *hexTrainForge) GetBranchSHA(ctx context.Context, sc forge.CredentialScope, r forge.RepoRef, branch string) (string, bool, error) {
	g.calls.Add(1)
	return g.trainFakeForge.GetBranchSHA(ctx, sc, r, branch)
}

func (g *hexTrainForge) MergeBranch(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, base, head, _ string) (string, error) {
	g.calls.Add(1)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.merges++
	if g.conflict[head] {
		return "", forge.ErrMergeConflict
	}
	pred := g.refs[base]
	sha := fmt.Sprintf("%040x", 0xc0ffee0000+g.merges)
	// The tree is content-addressed on (C(k-1) tree, H(k)), so a rebuild on
	// an identical key reproduces the tree (D3 verdict reuse).
	predTree := pred
	if pc, ok := g.commits[pred]; ok {
		predTree = pc.TreeSHA
	}
	g.commits[sha] = &forge.GitCommit{SHA: sha, TreeSHA: "tree(" + predTree + "+" + head + ")", Parents: []string{pred, head}}
	g.refs[base] = sha
	return sha, nil
}

func (g *hexTrainForge) GetCommit(ctx context.Context, sc forge.CredentialScope, r forge.RepoRef, sha string) (*forge.GitCommit, error) {
	g.calls.Add(1)
	return g.trainFakeForge.GetCommit(ctx, sc, r, sha)
}

func (g *hexTrainForge) DeleteRef(ctx context.Context, sc forge.CredentialScope, r forge.RepoRef, branch string) error {
	g.calls.Add(1)
	return g.trainFakeForge.DeleteRef(ctx, sc, r, branch)
}

func (g *hexTrainForge) GetPullRequest(ctx context.Context, sc forge.CredentialScope, r forge.RepoRef, n int) (*forge.PullRequest, error) {
	g.calls.Add(1)
	return g.trainFakeForge.GetPullRequest(ctx, sc, r, n)
}

// mtFixture is the K6 fixture wired for the pump: the Orchestrator (the
// stage admission fence), the window store, an unprotected-base depth
// resolver, the hex forge and n held members t1..tn declaring spec.
type mtFixture struct {
	*trainBuildFixture
	hf      *hexTrainForge
	runs    []*mcqRun
	entries []uuid.UUID
	// pendingRestore is the trigger the last report consumed.
	pendingRestore mergeCandidateVerifyTrigger
}

func newMTFixture(t *testing.T, n int, spec string) *mtFixture {
	t.Helper()
	f := newTrainBuildFixture(t)
	if f.srv.mergeWindows == nil {
		t.Fatal("fixture: the window store is not wired")
	}
	f.srv.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: f.repo}
	f.srv.trainDepth = newTrainDepthResolver(&mqtProtection{}, trainDepthStateReaderFor(f.store), nil, nil)
	f.fg.refs[mcqBase] = mtBaseTip
	f.fg.commits[mtBaseTip] = &forge.GitCommit{SHA: mtBaseTip, TreeSHA: "tree-B"}
	hf := &hexTrainForge{trainFakeForge: f.fg}
	f.srv.train.forge = hf
	mf := &mtFixture{trainBuildFixture: f, hf: hf}
	for i := range n {
		r, e := f.member(fmt.Sprintf("t%d", i+1), fmt.Sprintf("H%d", i+1), time.Duration(30-5*i)*time.Second, []byte(spec))
		mf.runs, mf.entries = append(mf.runs, r), append(mf.entries, e)
	}
	return mf
}

func (f *mtFixture) cycle() trainCycleResult {
	f.t.Helper()
	return f.srv.runTrainCycle(context.Background(), mqtBase)
}

// candidateFor is entry i's live candidate (zero when none).
func (f *mtFixture) candidateFor(i int) mergequeue.Candidate {
	f.t.Helper()
	for _, c := range f.liveCandidates() {
		if c.EntryID == f.entries[i] {
			return c
		}
	}
	return mergequeue.Candidate{}
}

// trainTriggers lists run i's train triggers for candidate id.
func (f *mtFixture) trainTriggers(i int, id uuid.UUID) []mergeCandidateVerifyTrigger {
	f.t.Helper()
	var out []mergeCandidateVerifyTrigger
	for _, row := range f.rows(f.runs[i], CategoryStageMergeCandidateVerifyTriggered) {
		var tr mergeCandidateVerifyTrigger
		if json.Unmarshal(row.Payload, &tr) == nil && tr.CandidateID == id.String() {
			out = append(out, tr)
		}
	}
	return out
}

// report records run i's pass result as the report handler does and, unless
// keepRunning, restores the implement stage to its gate.
func (f *mtFixture) report(i int, result, reason string, keepRunning bool) {
	f.t.Helper()
	f.setStage(f.runs[i].impl.ID, run.StageStateRunning)
	rec, err := f.srv.recordMergeCandidateVerified(context.Background(), f.runs[i].id, f.runs[i].impl.ID, result, reason, "",
		audit.ActorSystem, mergeCandidateSystemSubject)
	if err != nil {
		f.t.Fatalf("report run %d %s: %v", i+1, result, err)
	}
	f.pendingRestore = rec.Trigger
	if !keepRunning {
		f.restore(i)
	}
}

// restore returns run i's implement stage to its prior gate state and its
// re-parked review to awaiting_approval, the state the report handler's
// settle leaves (BY CONSTRUCTION, so no orchestrator advance dispatches it).
func (f *mtFixture) restore(i int) {
	f.t.Helper()
	f.setStage(f.runs[i].impl.ID, run.StageState(f.pendingRestore.PriorState))
	f.exec(`UPDATE stages SET state = 'awaiting_approval' WHERE run_id = $1 AND stage_type = 'review'`, f.runs[i].id)
}

// entryState reads entry id's state (terminal rows included).
func (f *mtFixture) entryState(id uuid.UUID) mergequeue.State {
	f.t.Helper()
	var st string
	if err := f.pool.QueryRow(context.Background(), `SELECT state FROM merge_candidate_queue_entries WHERE id = $1`, id).Scan(&st); err != nil {
		f.t.Fatalf("read entry %s: %v", id, err)
	}
	return mergequeue.State(st)
}

// TestMergeTrain_PassesStartInPositionOrder: one cycle builds every candidate
// and starts their passes in position order; the LIVE entry's run gets none.
func TestMergeTrain_PassesStartInPositionOrder(t *testing.T) {
	t.Run("all held", func(t *testing.T) {
		f := newMTFixture(t, 3, mtSpec)
		res := f.cycle()
		if res.Gated != "" {
			t.Fatalf("cycle gated: %q", res.Gated)
		}
		want := []uuid.UUID{f.candidateFor(0).ID, f.candidateFor(1).ID, f.candidateFor(2).ID}
		if fmt.Sprint(res.Started) != fmt.Sprint(want) {
			t.Fatalf("started %v, want %v (position order)", res.Started, want)
		}
		c2 := f.candidateFor(1)
		tr := f.trainTriggers(1, c2.ID)
		if len(tr) != 1 || tr[0].ExpectedHeadSHA != c2.CandidateSHA || tr[0].DiffBaseSHA != c2.PredecessorSHA {
			t.Fatalf("C2 triggers %+v, want one at C(k)=%s on C(k-1)=%s", tr, c2.CandidateSHA, c2.PredecessorSHA)
		}
	})
	t.Run("live head gets no train pass", func(t *testing.T) {
		f := newMTFixture(t, 3, mtSpec)
		f.exec(`UPDATE merge_candidate_queue_entries SET state = 'live', phase = 'verifying', admitted_at = clock_timestamp() WHERE id = $1`, f.entries[0])
		res := f.cycle()
		c1 := f.candidateFor(0)
		if c1.ID == uuid.Nil {
			t.Fatal("C1 not built as the stacking base")
		}
		if n := len(f.trainTriggers(0, c1.ID)); n != 0 {
			t.Fatalf("live head's run got %d train triggers", n)
		}
		if len(res.Started) != 2 || res.Started[0] != f.candidateFor(1).ID {
			t.Fatalf("started %v, want C2 then C3", res.Started)
		}
	})
}

// TestMergeTrain_InlinePumpMakesNoForgeCall (K8): the inline pump never runs
// the train cycle; the detached cycle does.
func TestMergeTrain_InlinePumpMakesNoForgeCall(t *testing.T) {
	f := newMTFixture(t, 3, mtSpec)
	f.srv.pumpMergeCandidateQueue(context.Background(), mqtBase)
	if n := f.hf.calls.Load(); n != 0 {
		t.Fatalf("inline pump made %d train forge calls, want 0", n)
	}
	if n := f.countCandidatesWhere(`true`); n != 0 {
		t.Fatalf("inline pump created %d candidates, want 0", n)
	}
	f.srv.pumpMergeCandidateQueueCycle(context.Background(), mqtBase, true)
	if f.hf.calls.Load() == 0 {
		t.Fatal("the detached cycle made no train forge call")
	}
}

// spyTrainStore counts every train read or write the cycle makes.
type spyTrainStore struct {
	*mergequeue.PostgresStore
	n atomic.Int64
}

func (s *spyTrainStore) Train(ctx context.Context, b mergequeue.Base) (mergequeue.Train, bool, error) {
	s.n.Add(1)
	return s.PostgresStore.Train(ctx, b)
}

func (s *spyTrainStore) TrainOrder(ctx context.Context, b mergequeue.Base) (int64, []mergequeue.TrainSlot, error) {
	s.n.Add(1)
	return s.PostgresStore.TrainOrder(ctx, b)
}

func (s *spyTrainStore) Candidates(ctx context.Context, b mergequeue.Base) ([]mergequeue.Candidate, error) {
	s.n.Add(1)
	return s.PostgresStore.Candidates(ctx, b)
}

func (s *spyTrainStore) CapabilityOutcome(ctx context.Context, a, r string) (mergequeue.CapabilityReading, bool, error) {
	s.n.Add(1)
	return s.PostgresStore.CapabilityOutcome(ctx, a, r)
}

// TestMergeTrain_DepthOneNeverTouchesTrainState (R1): a base whose head run
// declares no depth above 1, holding no depth signal and no pending record,
// makes no train store call and no forge call.
func TestMergeTrain_DepthOneNeverTouchesTrainState(t *testing.T) {
	f := newMTFixture(t, 3, mcvDelegatedV2SpecYAML)
	spy := &spyTrainStore{PostgresStore: f.store}
	f.srv.cfg.MergeQueue = spy
	f.srv.trainDepth = newTrainDepthResolver(&mqtProtection{}, trainDepthStateReaderFor(spy), nil, nil)
	res := f.cycle()
	if res.Tracked || spy.n.Load() != 0 || f.hf.calls.Load() != 0 {
		t.Fatalf("tracked %v, %d train store calls, %d forge calls; want an untouched base", res.Tracked, spy.n.Load(), f.hf.calls.Load())
	}
}

// TestMergeTrain_NotExecutedRetriggersOnceAtSameCandidate (K1): a
// runner_failed and an unclassified not_executed re-trigger the SAME
// candidate at the same C(k) once.
func TestMergeTrain_NotExecutedRetriggersOnceAtSameCandidate(t *testing.T) {
	for _, reason := range []string{mergeCandidateRunnerFailedReasonPrefix + " the runner crashed", "mystery_reason: never seen",
		mergeCandidateReasonLaterStageAtWork + ": written by a runner"} {
		t.Run(strings.SplitN(reason, ":", 2)[0], func(t *testing.T) {
			f := newMTFixture(t, 2, mtSpec)
			f.cycle()
			c2 := f.candidateFor(1)
			f.report(1, mergeCandidateResultNotExecuted, reason, false)
			f.cycle()
			tr := f.trainTriggers(1, c2.ID)
			if len(tr) != 2 {
				t.Fatalf("C2 has %d triggers, want 2 (one re-trigger)", len(tr))
			}
			if tr[1].ExpectedHeadSHA != c2.CandidateSHA || tr[1].DiffBaseSHA != c2.PredecessorSHA {
				t.Fatalf("re-trigger %+v, want C(k)=%s on %s", tr[1], c2.CandidateSHA, c2.PredecessorSHA)
			}
			if got := f.candidateFor(1); got.ID != c2.ID || got.State != mergequeue.CandidateVerifying {
				t.Fatalf("entry 2's candidate = %s (%s), want the same C2 verifying", got.ID, got.State)
			}
		})
	}
}

// TestMergeTrain_NotExecutedTwiceParksNoRebuild (K1): a second retry-class
// not_executed parks the pass: no invalidation, no new candidate, no further
// trigger, and the park reason names the cause.
func TestMergeTrain_NotExecutedTwiceParksNoRebuild(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" first crash", false)
	f.cycle()
	f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" second crash", false)
	res := f.cycle()
	f.cycle()
	if n := len(f.trainTriggers(1, c2.ID)); n != 2 {
		t.Fatalf("C2 has %d triggers, want 2 (parked, no further re-trigger)", n)
	}
	if st, cause := f.candidateState(c2.ID); st != mergequeue.CandidateVerifying {
		t.Fatalf("C2 = %s (%s), want still verifying (no invalidation)", st, cause)
	}
	if n := f.countCandidatesWhere(`true`); n != 2 {
		t.Fatalf("%d candidates exist, want 2 (no rebuild)", n)
	}
	if len(res.Parked) != 1 || res.Parked[0] != c2.ID {
		t.Fatalf("parked %v, want C2", res.Parked)
	}
	var parks []string
	for _, p := range f.payloads(f.runs[1], CategoryMergeCandidateQueueHeld) {
		if p["candidate_id"] == c2.ID.String() {
			parks = append(parks, fmt.Sprint(p[trainPassParkedKey]))
		}
	}
	if len(parks) != 1 || !strings.Contains(parks[0], "runner_failed") {
		t.Fatalf("park rows %v, want one naming runner_failed", parks)
	}
}

// TestMergeTrain_ConcurrentPumpsRespectRetryBound (K1, concern aed44841):
// pump A reads C2's chain with one retry-class not_executed and pauses at
// the trainPumpBeforeBegin seam; pump B spends the one retry, its pass is
// settled not_executed again and the stage restored; A then resumes. Begin's
// fenced re-read refuses A's start: no third trigger, C2 parked, A skipped.
func TestMergeTrain_ConcurrentPumpsRespectRetryBound(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" first crash", false)
	var armed atomic.Bool
	armed.Store(true)
	reached, release := make(chan struct{}), make(chan struct{})
	trainPumpBeforeBegin = func(c mergequeue.Candidate) {
		if c.ID == c2.ID && armed.CompareAndSwap(true, false) { // pump A only
			close(reached)
			<-release
		}
	}
	t.Cleanup(func() { trainPumpBeforeBegin = nil })
	resA := make(chan trainCycleResult, 1)
	go func() { resA <- f.srv.runTrainCycle(context.Background(), mqtBase) }()
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("pump A never reached the seam")
	}
	if b := f.cycle(); len(b.Started) != 1 || b.Started[0] != c2.ID { // pump B spends the one retry
		close(release)
		t.Fatalf("pump B started %v, want C2's one re-trigger", b.Started)
	}
	f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" second crash", false)
	close(release)
	var a trainCycleResult
	select {
	case a = <-resA:
	case <-time.After(30 * time.Second):
		t.Fatal("pump A never finished")
	}
	if n := len(f.trainTriggers(1, c2.ID)); n != 2 {
		t.Fatalf("C2 has %d triggers, want 2 (pump A's stale read must not start a third pass)", n)
	}
	if len(a.Started) != 0 || len(a.Skipped) != 1 || a.Skipped[0] != c2.ID {
		t.Fatalf("pump A started %v skipped %v, want C2's start refused (skipped)", a.Started, a.Skipped)
	}
	rows, err := f.srv.trainRowsFor(context.Background(), f.runs[1].id, c2.ID)
	if err != nil || !rows.parked() {
		t.Fatalf("C2 rows parked = %v (err %v), want parked", rows.parked(), err)
	}
	if res := f.cycle(); len(res.Parked) != 1 || res.Parked[0] != c2.ID || len(f.trainTriggers(1, c2.ID)) != 2 {
		t.Fatalf("next pump parked %v with %d triggers, want C2 parked at 2", res.Parked, len(f.trainTriggers(1, c2.ID)))
	}
}

// TestMergeTrain_NotExecutedCountsOwnCandidateOnly (K1): the park counts
// not_executed verdicts for THAT candidate_id only. An invalidated C2's
// runner_failed row on run 2's chain does not count toward the rebuilt
// candidate's park: its own first runner_failed re-triggers it once.
func TestMergeTrain_NotExecutedCountsOwnCandidateOnly(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" old candidate crash", false)
	if _, err := f.store.InvalidateCandidate(context.Background(), c2.Ref(), mergequeue.CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	f.cycle()
	nc := f.candidateFor(1)
	if nc.ID == uuid.Nil || nc.ID == c2.ID || len(f.trainTriggers(1, nc.ID)) != 1 {
		t.Fatalf("fixture: entry 2's candidate = %s (old %s), triggers %d; want a rebuilt one started once", nc.ID, c2.ID, len(f.trainTriggers(1, nc.ID)))
	}
	f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" new candidate crash", false)
	res := f.cycle()
	if len(res.Parked) != 0 {
		t.Fatalf("parked %v on the rebuilt candidate's first not_executed, want none (the old candidate's row is not its evidence)", res.Parked)
	}
	if tr := f.trainTriggers(1, nc.ID); len(tr) != 2 || tr[1].ExpectedHeadSHA != nc.CandidateSHA {
		t.Fatalf("rebuilt C2 triggers %+v, want one re-trigger at C(k)=%s", tr, nc.CandidateSHA)
	}
}

// TestMergeTrain_AnchorMissingRebuildsAsFetchFailure (K1): a train anchor
// refusal is D3's fetch-failure class: the candidate is invalidated
// pass_not_executed and rebuilt under a new id, never re-triggered.
func TestMergeTrain_AnchorMissingRebuildsAsFetchFailure(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.report(1, mergeCandidateResultNotExecuted, mergeCandidateReasonTrainAnchorMissing+": the candidate ref is gone", false)
	f.cycle()
	if st, cause := f.candidateState(c2.ID); st != mergequeue.CandidateInvalidated || cause != mergequeue.CausePassNotExecuted {
		t.Fatalf("C2 = %s (%s), want invalidated pass_not_executed", st, cause)
	}
	if n := len(f.trainTriggers(1, c2.ID)); n != 1 {
		t.Fatalf("old C2 has %d triggers, want 1 (never re-triggered)", n)
	}
	if nc := f.candidateFor(1); nc.ID == uuid.Nil || nc.ID == c2.ID {
		t.Fatalf("entry 2's live candidate = %s, want a rebuilt one", nc.ID)
	}
}

// TestMergeTrain_StartRefusalSkipsCandidate (K5): StartCandidatePass's
// ErrBaseOccupied and ErrStaleCandidate skip the candidate this pump: no
// trigger, no eject, no invalidation.
func TestMergeTrain_StartRefusalSkipsCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(f *mtFixture)
	}{
		{"base occupied", func(f *mtFixture) {
			other := f.seed("occ", "O1", nil)
			f.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
SELECT id, account_id, 'x/y', $2, 'inline', 'O1', clock_timestamp() FROM runs WHERE id = $1`, other.id, mcqBase)
		}},
		{"stale candidate", func(f *mtFixture) {
			f.exec(`UPDATE merge_candidate_queue_entries SET admission_epoch = admission_epoch + 1 WHERE id = $1`, f.entries[0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMTFixture(t, 2, mtSpec)
			once := false
			trainPumpBeforeBegin = func(mergequeue.Candidate) {
				if !once {
					once = true
					tc.inject(f)
				}
			}
			t.Cleanup(func() { trainPumpBeforeBegin = nil })
			res := f.cycle()
			c1 := f.candidateFor(0)
			if len(res.Skipped) != 1 || res.Skipped[0] != c1.ID || len(res.Started) != 0 {
				t.Fatalf("skipped %v started %v, want C1 skipped and nothing behind started", res.Skipped, res.Started)
			}
			if n := len(f.trainTriggers(0, c1.ID)); n != 0 {
				t.Fatalf("C1 has %d triggers, want none", n)
			}
			if c1.State != mergequeue.CandidateVerifying || f.countCandidatesWhere(`state = 'invalidated'`) != 0 {
				t.Fatalf("C1 = %s; invalidated %d; want verifying and none", c1.State, f.countCandidatesWhere(`state = 'invalidated'`))
			}
			if e := f.readEntry(f.entries[0]); e.State != mergequeue.StateHeld || len(f.rows(f.runs[0], CategoryMergeQueueEjected)) != 0 {
				t.Fatalf("entry 1 = %s with ejections; want held", e.State)
			}
		})
	}
}

// TestMergeTrain_RedHeldWhileStageRunning (S3, S10): a failed verdict for C2
// while run 2's implement stage still runs is held; once the stage is
// restored the next pump ejects entry 2, writes the settled row carrying
// C2's candidate_id, and a merge_queue_ejected row with no candidate_id.
func TestMergeTrain_RedHeldWhileStageRunning(t *testing.T) {
	f := newMTFixture(t, 3, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.report(0, mergeCandidateResultPassed, "", false)
	f.report(1, mergeCandidateResultFailed, "", true)
	res := f.cycle()
	if len(res.Ejected) != 0 || len(f.rows(f.runs[1], CategoryMergeQueueEjected)) != 0 ||
		len(f.rows(f.runs[1], CategoryMergeCandidateQueueSettled)) != 0 {
		t.Fatalf("ejected %v while the stage runs, want the red held", res.Ejected)
	}
	f.restore(1)
	res = f.cycle()
	if len(res.Ejected) != 1 || res.Ejected[0] != c2.ID {
		t.Fatalf("ejected %v, want C2", res.Ejected)
	}
	if st := f.entryState(f.entries[1]); st != mergequeue.StateEjected {
		t.Fatalf("entry 2 = %s, want ejected", st)
	}
	settled := f.payloads(f.runs[1], CategoryMergeCandidateQueueSettled)
	if len(settled) != 1 || settled[0][mergeCandidateQueueSettledCandidateIDKey] != c2.ID.String() {
		t.Fatalf("settled rows %v, want one carrying C2's candidate_id", settled)
	}
	f.requireRoutedEjection(1, c2)
	if e := f.readEntry(f.entries[2]); e.State != mergequeue.StateHeld {
		t.Fatalf("entry 3 = %s, want held", e.State)
	}
}

// requireRoutedEjection asserts run i's D6 ejection of candidate c routed the
// train fix-up: one merge_queue_ejected row with fixup_routed == true, the
// delegated next_step and no candidate_id key (S10), one settled row carrying
// c's candidate_id (R4), and exactly one stage_fixup_triggered row.
func (f *mtFixture) requireRoutedEjection(i int, c mergequeue.Candidate) {
	f.t.Helper()
	ej := f.payloads(f.runs[i], CategoryMergeQueueEjected)
	if len(ej) != 1 || ej[0]["fixup_routed"] != true || ej[0]["next_step"] != mergeQueueEjectNextAwaitDelegatedFixup {
		f.t.Fatalf("run %d merge_queue_ejected rows %v, want one with fixup_routed=true and next_step %s",
			i+1, ej, mergeQueueEjectNextAwaitDelegatedFixup)
	}
	if _, has := ej[0]["candidate_id"]; has {
		f.t.Fatalf("merge_queue_ejected carries candidate_id: %v", ej[0])
	}
	settled := f.payloads(f.runs[i], CategoryMergeCandidateQueueSettled)
	if len(settled) != 1 || settled[0][mergeCandidateQueueSettledCandidateIDKey] != c.ID.String() {
		f.t.Fatalf("run %d settled rows %v, want one carrying candidate %s", i+1, settled, c.ID)
	}
	if n := len(f.rows(f.runs[i], CategoryStageFixupTriggered)); n != 1 {
		f.t.Fatalf("run %d has %d stage_fixup_triggered rows, want exactly 1", i+1, n)
	}
}

// requireNoEjection asserts run i carries no settled, ejected or fix-up row
// and its entry is still held.
func (f *mtFixture) requireNoEjection(i int) {
	f.t.Helper()
	for _, cat := range []string{CategoryMergeCandidateQueueSettled, CategoryMergeQueueEjected, CategoryStageFixupTriggered} {
		if n := len(f.rows(f.runs[i], cat)); n != 0 {
			f.t.Fatalf("run %d has %d %s rows, want none", i+1, n, cat)
		}
	}
	if st := f.entryState(f.entries[i]); st != mergequeue.StateHeld {
		f.t.Fatalf("entry %d = %s, want held", i+1, st)
	}
}

// mtUndelegatedSpec is mtSpec with fix-up routing gated (no delegation).
var mtUndelegatedSpec = strings.Replace(mtSpec, "mode: auto\n        when: convergent_concerns", "mode: gated", 1)

// faultRunRepo fails GetRun for the listed runs once armed.
type faultRunRepo struct {
	run.Repository
	getRun map[uuid.UUID]bool
	armed  atomic.Bool
}

func (r *faultRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if r.armed.Load() && r.getRun[id] {
		return nil, fmt.Errorf("get run %s fault", id)
	}
	return r.Repository.GetRun(ctx, id)
}

// TestMergeTrain_RouteFailureAfterSettleRecordsManualNextStep (D6): a route
// refused AFTER EjectOnTrainRed settled still records the ejection, with
// fixup_routed=false, a refusal naming the candidate and
// fishhawk_fixup_stage, and the ADR-090 D6 manual next_step; no fix-up row.
func TestMergeTrain_RouteFailureAfterSettleRecordsManualNextStep(t *testing.T) {
	requireManual := func(f *mtFixture, c2 mergequeue.Candidate, wantInRefusal ...string) {
		t.Helper()
		ej := f.payloads(f.runs[1], CategoryMergeQueueEjected)
		if len(ej) != 1 || ej[0]["fixup_routed"] != false || ej[0]["next_step"] != mergeQueueEjectNextFixupStage {
			t.Fatalf("merge_queue_ejected rows %v, want one with fixup_routed=false and next_step %s", ej, mergeQueueEjectNextFixupStage)
		}
		refusal := fmt.Sprint(ej[0]["refusal"])
		for _, w := range append(wantInRefusal, "fishhawk_fixup_stage") {
			if !strings.Contains(refusal, w) {
				t.Fatalf("refusal %q does not name %q", refusal, w)
			}
		}
		settled := f.payloads(f.runs[1], CategoryMergeCandidateQueueSettled)
		if len(settled) != 1 || settled[0][mergeCandidateQueueSettledCandidateIDKey] != c2.ID.String() {
			t.Fatalf("settled rows %v, want one carrying C2's candidate_id", settled)
		}
		if n := len(f.rows(f.runs[1], CategoryStageFixupTriggered)); n != 0 {
			t.Fatalf("%d stage_fixup_triggered rows, want none for a refused route", n)
		}
		if st := f.entryState(f.entries[1]); st != mergequeue.StateEjected {
			t.Fatalf("entry 2 = %s, want ejected", st)
		}
	}
	t.Run("delegation off", func(t *testing.T) {
		f := newMTFixture(t, 2, mtUndelegatedSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(0, mergeCandidateResultPassed, "", false)
		f.report(1, mergeCandidateResultFailed, "", false)
		if res := f.cycle(); len(res.Ejected) != 1 || res.Ejected[0] != c2.ID {
			t.Fatalf("ejected %v, want C2", res.Ejected)
		}
		requireManual(f, c2, c2.ID.String(), "does not delegate fix-up routing")
	})
	t.Run("run unreadable after the settle", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(0, mergeCandidateResultPassed, "", false)
		f.report(1, mergeCandidateResultFailed, "", false)
		rr := &faultRunRepo{Repository: f.srv.cfg.RunRepo, getRun: map[uuid.UUID]bool{f.runs[1].id: true}}
		f.srv.cfg.RunRepo = rr
		trainPumpBeforeEject = func(mergequeue.Candidate) { rr.armed.Store(true) }
		t.Cleanup(func() { trainPumpBeforeEject = nil })
		if res := f.cycle(); len(res.Ejected) != 1 || res.Ejected[0] != c2.ID {
			t.Fatalf("ejected %v, want C2", res.Ejected)
		}
		requireManual(f, c2)
	})
}

// TestMergeTrain_RedEjectRacesRebuild (R3b): a Rebuild landing between the
// pump's red observation and EjectOnTrainRed (the trainPumpBeforeEject seam)
// fails the store's candidate currency check: no ejection, no route, no
// settled or merge_queue_ejected row, and entry 2 stays held.
func TestMergeTrain_RedEjectRacesRebuild(t *testing.T) {
	f := newMTFixture(t, 3, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.report(0, mergeCandidateResultPassed, "", false)
	f.report(1, mergeCandidateResultFailed, "", false)
	var seen []uuid.UUID
	trainPumpBeforeEject = func(c mergequeue.Candidate) {
		seen = append(seen, c.ID)
		if _, err := f.store.Rebuild(context.Background(), mqtBase, mergequeue.CauseBaseTreeChanged); err != nil {
			t.Errorf("Rebuild: %v", err)
		}
	}
	t.Cleanup(func() { trainPumpBeforeEject = nil })
	res := f.cycle()
	if len(seen) != 1 || seen[0] != c2.ID {
		t.Fatalf("the D6 seam saw %v, want C2 once", seen)
	}
	if len(res.Ejected) != 0 {
		t.Fatalf("ejected %v after a racing rebuild, want none", res.Ejected)
	}
	f.requireNoEjection(1)
	if st, cause := f.candidateState(c2.ID); st != mergequeue.CandidateInvalidated || cause != mergequeue.CauseBaseTreeChanged {
		t.Fatalf("C2 = %s (%s), want invalidated base_tree_changed", st, cause)
	}
}

// TestMergeTrain_HeldRedDiscarded (D6): the LIVE head's depth-1 verdict
// passed at a tree equal to C1's; with C2 verifying and no verdict, C3's red
// is held and entry 3 stays held. A red at C2 then ejects entry 2 (routed),
// discards C3's red (its candidate is invalidated entry_ejected) and leaves
// entry 3 held, on this pump and the next.
func TestMergeTrain_HeldRedDiscarded(t *testing.T) {
	f := newMTFixture(t, 3, mtSpec)
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'live', phase = 'verifying', admitted_at = clock_timestamp() WHERE id = $1`, f.entries[0])
	f.cycle()
	c1, c2, c3 := f.candidateFor(0), f.candidateFor(1), f.candidateFor(2)
	if c1.CandidateTreeSHA == "" || c3.ID == uuid.Nil {
		t.Fatalf("fixture: C1 %+v C3 %s", c1, c3.ID)
	}
	f.hf.mu.Lock()
	f.hf.commits["H1"] = &forge.GitCommit{SHA: "H1", TreeSHA: c1.CandidateTreeSHA}
	f.hf.mu.Unlock()
	f.seedTrigger(f.runs[0], "H1")
	f.setStage(f.runs[0].impl.ID, run.StageStateRunning)
	f.verdict(f.runs[0], mergeCandidateResultPassed)
	f.setStage(f.runs[0].impl.ID, run.StageStateSucceeded)
	if got := f.srv.trainLiveHeadVerifiedTree(context.Background(), ptrEntry(f.readEntry(f.entries[0]))); got != c1.CandidateTreeSHA {
		t.Fatalf("fixture: live head verified tree = %q, want C1's %q", got, c1.CandidateTreeSHA)
	}

	f.report(2, mergeCandidateResultFailed, "", false)
	if res := f.cycle(); len(res.Ejected) != 0 {
		t.Fatalf("ejected %v with C2 unverified, want C3's red held", res.Ejected)
	}
	f.requireNoEjection(2)

	f.report(1, mergeCandidateResultFailed, "", false)
	if res := f.cycle(); len(res.Ejected) != 1 || res.Ejected[0] != c2.ID {
		t.Fatalf("ejected %v, want C2", res.Ejected)
	}
	if st := f.entryState(f.entries[1]); st != mergequeue.StateEjected {
		t.Fatalf("entry 2 = %s, want ejected", st)
	}
	f.requireRoutedEjection(1, c2)
	if st, cause := f.candidateState(c3.ID); st != mergequeue.CandidateInvalidated || cause != mergequeue.CauseEntryEjected {
		t.Fatalf("C3 = %s (%s), want its red discarded (invalidated entry_ejected)", st, cause)
	}
	f.requireNoEjection(2)
	if res := f.cycle(); len(res.Ejected) != 0 {
		t.Fatalf("next pump ejected %v, want C3's discarded red to stay discarded", res.Ejected)
	}
	f.requireNoEjection(2)
}

func ptrEntry(e mergequeue.Entry) *mergequeue.Entry { return &e }

// TestMergeTrain_LateResultForInvalidatedCandidateChangesNothing: a failed
// result reported for a candidate invalidated while its pass ran changes
// nothing: the old candidate stays invalidated, entry 2 is never ejected, and
// the rebuilt candidate takes no verdict from the old candidate's row.
func TestMergeTrain_LateResultForInvalidatedCandidateChangesNothing(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.setStage(f.runs[1].impl.ID, run.StageStateRunning) // the pass is its runner's
	if _, err := f.store.InvalidateCandidate(context.Background(), c2.Ref(), mergequeue.CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	f.report(1, mergeCandidateResultFailed, "", false)
	// A window opened before the rebuilt candidate's pass start keeps it
	// unstarted (no trigger of its own in flight), so only the pump's
	// candidate_id and anchor fences stand between the late row and it.
	opened := false
	trainPumpBeforeBegin = func(c mergequeue.Candidate) {
		if !opened && c.EntryID == f.entries[1] {
			opened = true
			f.openWindow(mqtBase, 999)
		}
	}
	t.Cleanup(func() { trainPumpBeforeBegin = nil })
	res := f.cycle()
	if len(res.Ejected) != 0 {
		t.Fatalf("ejected %v on a late result, want none", res.Ejected)
	}
	if st, cause := f.candidateState(c2.ID); st != mergequeue.CandidateInvalidated || cause != mergequeue.CauseBranchMissing {
		t.Fatalf("old C2 = %s (%s), want still invalidated branch_missing", st, cause)
	}
	nc := f.candidateFor(1)
	if nc.ID == uuid.Nil || nc.ID == c2.ID || nc.State != mergequeue.CandidateVerifying {
		t.Fatalf("entry 2's candidate = %s (%s), want a rebuilt one verifying", nc.ID, nc.State)
	}
	if !opened || len(f.trainTriggers(1, nc.ID)) != 0 {
		t.Fatalf("fixture: window opened %v, rebuilt C2 triggers %d; want it unstarted", opened, len(f.trainTriggers(1, nc.ID)))
	}
	if res := f.cycle(); len(res.Ejected) != 0 {
		t.Fatalf("ejected %v on a late result, want none", res.Ejected)
	}
	if st, _ := f.candidateState(nc.ID); st != mergequeue.CandidateVerifying {
		t.Fatalf("rebuilt C2 = %s, want verifying (no verdict taken from the old row)", st)
	}
	f.requireNoEjection(1)
}

// TestMergeTrain_AdmissionOrInvalidationBeforeAppendLeavesNoTrigger (S2):
// between the pump's candidate snapshot and the pass start, (a) AdmitNext
// makes the candidate's entry LIVE or (b) InvalidateCandidate(branch_missing)
// retires the candidate; either way no trigger carrying that candidate_id is
// appended and the start is skipped.
func TestMergeTrain_AdmissionOrInvalidationBeforeAppendLeavesNoTrigger(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(f *mtFixture, c mergequeue.Candidate)
	}{
		{"admit next to live", func(f *mtFixture, c mergequeue.Candidate) {
			adm, err := f.store.AdmitNext(context.Background(), mqtBase)
			if err != nil || adm.Entry == nil || adm.Entry.ID != c.EntryID {
				f.t.Errorf("AdmitNext = %+v, %v; want the candidate's entry admitted", adm, err)
			}
		}},
		{"invalidate candidate", func(f *mtFixture, c mergequeue.Candidate) {
			if _, err := f.store.InvalidateCandidate(context.Background(), c.Ref(), mergequeue.CauseBranchMissing); err != nil {
				f.t.Errorf("InvalidateCandidate: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMTFixture(t, 2, mtSpec)
			var hit *mergequeue.Candidate
			trainPumpBeforeBegin = func(c mergequeue.Candidate) {
				if hit == nil {
					hit = &c
					tc.inject(f, c)
				}
			}
			t.Cleanup(func() { trainPumpBeforeBegin = nil })
			res := f.cycle()
			if hit == nil {
				t.Fatal("the pump started no pass")
			}
			if n := len(f.trainTriggers(0, hit.ID)); n != 0 {
				t.Fatalf("%d triggers carry the raced candidate's id, want none", n)
			}
			if len(res.Skipped) != 1 || res.Skipped[0] != hit.ID || len(res.Started) != 0 {
				t.Fatalf("skipped %v started %v, want the raced candidate skipped and nothing behind it started", res.Skipped, res.Started)
			}
		})
	}
}

// TestMergeTrain_WindowStandingRefusesPassStart (ADR-156): a window opened
// between the build and the pass start refuses the start: no train trigger,
// the candidate is skipped this pump.
func TestMergeTrain_WindowStandingRefusesPassStart(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	opened := false
	trainPumpBeforeBegin = func(mergequeue.Candidate) {
		if !opened {
			opened = true
			f.openWindow(mqtBase, 999)
		}
	}
	t.Cleanup(func() { trainPumpBeforeBegin = nil })
	res := f.cycle()
	c1 := f.candidateFor(0)
	if !opened || len(res.Started) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("opened %v started %v skipped %v, want the first start skipped under the window", opened, res.Started, res.Skipped)
	}
	for i := range f.runs {
		if n := len(f.rows(f.runs[i], CategoryStageMergeCandidateVerifyTriggered)); n != 0 {
			t.Fatalf("run %d has %d triggers under a standing window, want none", i+1, n)
		}
	}
	if c1.ID != uuid.Nil && c1.State != mergequeue.CandidateVerifying {
		t.Fatalf("C1 = %s, want still verifying", c1.State)
	}
}

// TestMergeTrain_ClampToOneInvalidatesAndDeletes (R1): a train-tracked base
// whose effective depth a stored capability_absent outcome clamps to 1 still
// sweeps: the next pump invalidates every candidate depth_changed, records
// each on its run's chain, settles their undispatched triggers and deletes
// their branches, then builds nothing at depth 1.
func TestMergeTrain_ClampToOneInvalidatesAndDeletes(t *testing.T) {
	f := newMTFixture(t, 3, mtSpec)
	if res := f.cycle(); len(res.Started) != 3 {
		t.Fatalf("fixture: started %v, want 3", res.Started)
	}
	cands := []mergequeue.Candidate{f.candidateFor(0), f.candidateFor(1), f.candidateFor(2)}
	if _, err := f.store.RecordCapabilityOutcome(context.Background(), mqtBase, mergequeue.CapabilityAbsent); err != nil {
		t.Fatalf("RecordCapabilityOutcome: %v", err)
	}
	res := f.cycle()
	if res.Sweep.Rebuilt != mergequeue.CauseDepthChanged || res.Gated != "effective depth 1" {
		t.Fatalf("cycle = rebuilt %q gated %q, want depth_changed and effective depth 1", res.Sweep.Rebuilt, res.Gated)
	}
	for i, c := range cands {
		if st, cause := f.candidateState(c.ID); st != mergequeue.CandidateInvalidated || cause != mergequeue.CauseDepthChanged {
			t.Fatalf("C%d = %s (%s), want invalidated depth_changed", i+1, st, cause)
		}
		if n := len(f.payloads(f.runs[i], mergeQueueCandidateInvalidatedCategory)); n != 1 {
			t.Fatalf("run %d has %d invalidated rows, want 1", i+1, n)
		}
		if _, present := f.fg.refs[trainCandidateBranch(mqtBase, c.ID)]; present {
			t.Fatalf("C%d's branch is still present", i+1)
		}
		rows := f.payloads(f.runs[i], CategoryMergeCandidateVerified)
		if len(rows) != 1 || rows[0]["result"] != mergeCandidateResultNotExecuted {
			t.Fatalf("run %d verified rows %v, want its undispatched trigger settled not_executed", i+1, rows)
		}
	}
	if n := f.countCandidatesWhere(`state <> 'invalidated'`); n != 0 {
		t.Fatalf("%d live candidates at effective depth 1, want none", n)
	}
}

// TestMergeTrain_PendingDrainAfterBaseLeavesActive (S8): a base whose last
// entry left the queue still owes its branch deletions; the periodic pump
// drains them through drainTrainPendingInactive.
func TestMergeTrain_PendingDrainAfterBaseLeavesActive(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c1, c2 := f.candidateFor(0), f.candidateFor(1)
	for _, id := range f.entries {
		if _, err := f.store.Settle(context.Background(), id, mergequeue.StateDropped, "run_cancelled"); err != nil {
			t.Fatalf("Settle: %v", err)
		}
	}
	if n := len(f.srv.train.pending.forBase(mqtBase)); n != 2 {
		t.Fatalf("fixture: pending = %d, want 2 published records", n)
	}
	if bases, err := f.store.ActiveBases(context.Background()); err != nil || len(bases) != 0 {
		t.Fatalf("fixture: active bases %v (%v), want none", bases, err)
	}
	f.srv.PumpMergeCandidateQueues(context.Background())
	for i, c := range []mergequeue.Candidate{c1, c2} {
		if _, present := f.fg.refs[trainCandidateBranch(mqtBase, c.ID)]; present {
			t.Fatalf("C%d's branch is still present after the periodic pump", i+1)
		}
	}
	if n := len(f.srv.train.pending.forBase(mqtBase)); n != 0 {
		t.Fatalf("pending = %d after the periodic pump, want 0", n)
	}
}

// TestMergeTrain_EmptyLineDrainsAndForgets: a tracked base whose line is
// empty only drains its pending records and forgets its depth signal.
func TestMergeTrain_EmptyLineDrainsAndForgets(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	if !f.srv.train.tracked(mqtBase) {
		t.Fatal("fixture: the base is not tracked after a depth-3 cycle")
	}
	for _, id := range f.entries {
		if _, err := f.store.Settle(context.Background(), id, mergequeue.StateDropped, "run_cancelled"); err != nil {
			t.Fatalf("Settle: %v", err)
		}
	}
	res := f.cycle()
	if res.Tracked || res.Sweep.Drain.Deleted != 2 || len(f.fg.queueRefs()) != 0 {
		t.Fatalf("empty-line cycle = %+v, refs %v; want an untracked drain of 2", res, f.fg.queueRefs())
	}
	if f.srv.train.tracked(mqtBase) {
		t.Fatal("the base's depth signal survived an empty line")
	}
}

// TestMergeTrain_DepthOneUntracksAfterRebuild (R1): a tracked base whose head
// run now declares depth 1 rebuilds depth_changed, and once nothing is live
// or owed it forgets the depth signal, so the next pump is untracked.
func TestMergeTrain_DepthOneUntracksAfterRebuild(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	for _, r := range f.runs {
		f.exec(`UPDATE runs SET workflow_spec = $1 WHERE id = $2`, []byte(mcvDelegatedV2SpecYAML), r.id)
	}
	if res := f.cycle(); res.Sweep.Rebuilt != mergequeue.CauseDepthChanged || !f.srv.train.tracked(mqtBase) {
		t.Fatalf("cycle = %+v tracked %v, want a depth_changed rebuild while still tracked", res, f.srv.train.tracked(mqtBase))
	}
	if res := f.cycle(); !res.Tracked || f.srv.train.tracked(mqtBase) {
		t.Fatalf("cycle = %+v, tracked after %v; want the last tracked pump to forget the signal", res, f.srv.train.tracked(mqtBase))
	}
	if res := f.cycle(); res.Tracked {
		t.Fatalf("cycle = %+v, want an untracked base", res)
	}
}

// TestMergeTrain_NotExecutedClampAndNothingArms (K1): a capability-clamp
// not_executed (runner_capability_missing) is never re-triggered; our own
// supersede (trainNENothing) leaves the candidate restartable, so the next
// pump re-triggers it at the same C(k), never parking or invalidating it.
func TestMergeTrain_NotExecutedClampAndNothingArms(t *testing.T) {
	t.Run("clamp recorded: D1 clamps the base", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(1, mergeCandidateResultNotExecuted, mergeCandidateReasonRunnerCapabilityMissing+": no train capability", false)
		if res := f.cycle(); res.Gated != "effective depth 1" {
			t.Fatalf("gated %q, want effective depth 1 (the stored capability_absent clamp)", res.Gated)
		}
		if n := len(f.trainTriggers(1, c2.ID)); n != 1 {
			t.Fatalf("C2 has %d triggers, want 1 (a clamp is never re-triggered)", n)
		}
	})
	// With the capability write lost the base is not clamped, so only the
	// pump's own trainNEClamp class stands between the row and a re-trigger.
	for _, reason := range []string{mergeCandidateReasonRunnerCapabilityMissing + ": no train capability", mergeCandidateReasonCapabilityAbsent + ": refused"} {
		t.Run("clamp unrecorded "+strings.SplitN(reason, ":", 2)[0], func(t *testing.T) {
			f := newMTFixture(t, 2, mtSpec)
			f.cycle()
			c2 := f.candidateFor(1)
			fs := newFaultTrainStore(f.trainBuildFixture, true, map[string]faultSpec{"RecordCapabilityOutcome": {n: -1}})
			f.report(1, mergeCandidateResultNotExecuted, reason, false)
			f.srv.cfg.MergeQueue = f.store
			if res := f.cycle(); res.Gated != "" {
				t.Fatalf("gated %q, want the build/pass half to run", res.Gated)
			}
			f.cycle()
			if n := len(f.trainTriggers(1, c2.ID)); n != 1 {
				t.Fatalf("C2 has %d triggers (%d capability faults), want 1 (a clamp is never re-triggered)", n, fs.hit("RecordCapabilityOutcome"))
			}
			if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateVerifying {
				t.Fatalf("C2 = %s, want verifying (a clamp neither re-triggers nor invalidates)", st)
			}
		})
	}
	t.Run("nothing", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(1, mergeCandidateResultNotExecuted, mergeCandidateReasonSuperseded+": withdrawn", false)
		res := f.cycle()
		tr := f.trainTriggers(1, c2.ID)
		if len(tr) != 2 || tr[1].ExpectedHeadSHA != c2.CandidateSHA || tr[1].DiffBaseSHA != c2.PredecessorSHA {
			t.Fatalf("C2 triggers %+v, want a restart at C(k)=%s", tr, c2.CandidateSHA)
		}
		if len(res.Parked) != 0 {
			t.Fatalf("parked %v, want none", res.Parked)
		}
		if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateVerifying {
			t.Fatalf("C2 = %s, want verifying", st)
		}
	})
}

// TestMergeTrain_AdoptsIdenticalKeyVerdict (D3): a rebuilt candidate on the
// identical (verify config, C(k-1) tree, C(k) tree) key adopts the recorded
// passed verdict with no new pass.
func TestMergeTrain_AdoptsIdenticalKeyVerdict(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c1 := f.candidateFor(0)
	f.report(0, mergeCandidateResultPassed, "", false)
	f.cycle()
	if st, _ := f.candidateState(c1.ID); st != mergequeue.CandidatePassed {
		t.Fatalf("fixture: C1 = %s, want passed", st)
	}
	if _, err := f.store.Rebuild(context.Background(), mqtBase, mergequeue.CauseDepthChanged); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	f.cycle()
	nc := f.candidateFor(0)
	if nc.ID == uuid.Nil || nc.ID == c1.ID || nc.CandidateTreeSHA != c1.CandidateTreeSHA {
		t.Fatalf("rebuilt C1 = %+v, want a new candidate on C1's tree %s", nc, c1.CandidateTreeSHA)
	}
	if nc.State != mergequeue.CandidatePassed {
		t.Fatalf("rebuilt C1 = %s, want the identical-key verdict adopted (passed)", nc.State)
	}
	if n := len(f.trainTriggers(0, nc.ID)); n != 0 {
		t.Fatalf("rebuilt C1 has %d triggers, want none (adopted)", n)
	}
}

// TestMergeTrain_DoesNotAdoptFailedIdenticalKeyVerdict (D3, D6): a rebuilt
// candidate whose identical three-part key carries a recorded FAILED verdict
// is not adopted: it starts its own pass (one trigger under its own
// candidate_id at C(k)), and when that pass fails with every slot ahead
// passed, D6 ejects the entry and routes the fix-up.
func TestMergeTrain_DoesNotAdoptFailedIdenticalKeyVerdict(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.build(3) // built, no pass started
	c2 := f.candidateFor(1)
	if c2.State != mergequeue.CandidateVerifying || c2.CandidateTreeSHA == "" {
		t.Fatalf("fixture: C2 = %+v, want a built verifying candidate", c2)
	}
	if _, err := f.store.RecordVerdict(context.Background(), c2.Ref(), mergequeue.VerdictFailed); err != nil {
		t.Fatalf("RecordVerdict(C2 failed): %v", err)
	}
	if _, err := f.store.Rebuild(context.Background(), mqtBase, mergequeue.CauseDepthChanged); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	f.cycle()
	nc := f.candidateFor(1)
	if nc.ID == uuid.Nil || nc.ID == c2.ID || nc.PredecessorTreeSHA != c2.PredecessorTreeSHA || nc.CandidateTreeSHA != c2.CandidateTreeSHA {
		t.Fatalf("rebuilt C2 = %+v, want a new candidate on C2's key (%s, %s)", nc, c2.PredecessorTreeSHA, c2.CandidateTreeSHA)
	}
	if nc.State != mergequeue.CandidateVerifying || nc.VerdictReused {
		t.Fatalf("rebuilt C2 = %s (reused %v), want the failed verdict NOT adopted (verifying, own pass)", nc.State, nc.VerdictReused)
	}
	tr := f.trainTriggers(1, nc.ID)
	if len(tr) != 1 || tr[0].ExpectedHeadSHA != nc.CandidateSHA {
		t.Fatalf("rebuilt C2 triggers %+v, want its own pass at C(k)=%s", tr, nc.CandidateSHA)
	}
	f.report(0, mergeCandidateResultPassed, "", false)
	f.report(1, mergeCandidateResultFailed, "", false)
	res := f.cycle()
	if len(res.Ejected) != 1 || res.Ejected[0] != nc.ID {
		t.Fatalf("ejected %v, want rebuilt C2 %s", res.Ejected, nc.ID)
	}
	if st := f.entryState(f.entries[1]); st != mergequeue.StateEjected {
		t.Fatalf("entry 2 = %s, want ejected", st)
	}
	f.requireRoutedEjection(1, nc)
}

// TestMergeTrain_HeldRedBehindUnpassedSlot (D6): a red at C3 while C2 has no
// verdict is held; entry 3 stays held.
func TestMergeTrain_HeldRedBehindUnpassedSlot(t *testing.T) {
	f := newMTFixture(t, 3, mtSpec)
	f.cycle()
	f.report(0, mergeCandidateResultPassed, "", false)
	f.report(2, mergeCandidateResultFailed, "", false)
	res := f.cycle()
	if len(res.Ejected) != 0 {
		t.Fatalf("ejected %v with C2 unverified, want the red held", res.Ejected)
	}
	if e := f.readEntry(f.entries[2]); e.State != mergequeue.StateHeld {
		t.Fatalf("entry 3 = %s, want held", e.State)
	}
}

// TestMergeTrain_OccupiedBaseBuildsAndStartsNothing (R0): an occupied base
// builds and starts nothing; the sweeps still run.
func TestMergeTrain_OccupiedBaseBuildsAndStartsNothing(t *testing.T) {
	f := newMTFixture(t, 3, mtSpec)
	other := f.seed("occ", "O1", nil)
	f.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
SELECT id, account_id, 'x/y', $2, 'inline', 'O1', clock_timestamp() FROM runs WHERE id = $1`, other.id, mcqBase)
	res := f.cycle()
	if res.Gated != "the base is occupied" || len(f.fg.created) != 0 || len(res.Started) != 0 {
		t.Fatalf("gated %q, refs %v, started %v; want nothing built or started", res.Gated, f.fg.created, res.Started)
	}
	if !res.Tracked {
		t.Fatal("the sweeps did not run on the tracked base")
	}
}

// TestMergeTrain_PassStartRequiresWindowStore (S2): with no window store the
// pump starts no train pass.
func TestMergeTrain_PassStartRequiresWindowStore(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.srv.mergeWindows = nil
	res := f.cycle()
	if res.Gated == "" || len(res.Started) != 0 || f.countCandidatesWhere(`true`) != 0 {
		t.Fatalf("gated %q started %v; want nothing without the window store", res.Gated, res.Started)
	}
}

// candidateState reads candidate id's state and cause.
func (f *mtFixture) candidateState(id uuid.UUID) (mergequeue.CandidateState, mergequeue.InvalidationCause) {
	f.t.Helper()
	var st, cause string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT state, COALESCE(invalidation_cause, '') FROM merge_queue_candidates WHERE id = $1`, id).Scan(&st, &cause); err != nil {
		f.t.Fatalf("read candidate %s: %v", id, err)
	}
	return mergequeue.CandidateState(st), mergequeue.InvalidationCause(cause)
}

// faultSpec injects a fault into a store method: the first skip armed calls
// pass through, then n calls fail (n < 0: every call).
type faultSpec struct{ skip, n int }

// faultTrainStore is the K6 hooked store with per-method fault injection.
// Unless armed at construction it arms itself at the cycle's trainBuildGate
// occupancy read, the boundary between the sweeps and the verdict, build and
// pass half (onGate, if set, runs there too).
type faultTrainStore struct {
	*mergequeue.PostgresStore
	mu     sync.Mutex
	fail   map[string]*faultSpec
	armed  bool
	onGate func()
	hits   map[string]int
}

func newFaultTrainStore(f *trainBuildFixture, armed bool, fail map[string]faultSpec) *faultTrainStore {
	s := &faultTrainStore{PostgresStore: f.store, fail: map[string]*faultSpec{}, armed: armed, hits: map[string]int{}}
	for m, sp := range fail {
		s.fail[m] = &sp
	}
	f.srv.cfg.MergeQueue = s
	return s
}

func (s *faultTrainStore) fault(m string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, ok := s.fail[m]
	if !s.armed || !ok || sp.n == 0 {
		return nil
	}
	if sp.skip > 0 {
		sp.skip--
		return nil
	}
	if sp.n > 0 {
		sp.n--
	}
	s.hits[m]++
	return fmt.Errorf("injected %s fault", m)
}

func (s *faultTrainStore) hit(m string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[m]
}

func (s *faultTrainStore) OccupanciesForBase(ctx context.Context, b mergequeue.Base) ([]mergequeue.OccupancyStatus, error) {
	s.mu.Lock()
	first := !s.armed
	s.armed = true
	s.mu.Unlock()
	if first && s.onGate != nil {
		s.onGate()
	}
	if err := s.fault("OccupanciesForBase"); err != nil {
		return nil, err
	}
	return s.PostgresStore.OccupanciesForBase(ctx, b)
}

func (s *faultTrainStore) Candidates(ctx context.Context, b mergequeue.Base) ([]mergequeue.Candidate, error) {
	if err := s.fault("Candidates"); err != nil {
		return nil, err
	}
	return s.PostgresStore.Candidates(ctx, b)
}

func (s *faultTrainStore) ListForBase(ctx context.Context, b mergequeue.Base) ([]mergequeue.Entry, error) {
	if err := s.fault("ListForBase"); err != nil {
		return nil, err
	}
	return s.PostgresStore.ListForBase(ctx, b)
}

func (s *faultTrainStore) TrainOrder(ctx context.Context, b mergequeue.Base) (int64, []mergequeue.TrainSlot, error) {
	if err := s.fault("TrainOrder"); err != nil {
		return 0, nil, err
	}
	return s.PostgresStore.TrainOrder(ctx, b)
}

func (s *faultTrainStore) RecordVerdict(ctx context.Context, ref mergequeue.CandidateRef, o mergequeue.VerdictOutcome) (mergequeue.Candidate, error) {
	if err := s.fault("RecordVerdict"); err != nil {
		return mergequeue.Candidate{}, err
	}
	return s.PostgresStore.RecordVerdict(ctx, ref, o)
}

func (s *faultTrainStore) InvalidateCandidate(ctx context.Context, ref mergequeue.CandidateRef, c mergequeue.InvalidationCause) ([]mergequeue.Invalidation, error) {
	if err := s.fault("InvalidateCandidate"); err != nil {
		return nil, err
	}
	return s.PostgresStore.InvalidateCandidate(ctx, ref, c)
}

func (s *faultTrainStore) EjectOnTrainRed(ctx context.Context, req mergequeue.EjectOnTrainRedRequest) (mergequeue.TrainRedEjection, error) {
	if err := s.fault("EjectOnTrainRed"); err != nil {
		return mergequeue.TrainRedEjection{}, err
	}
	return s.PostgresStore.EjectOnTrainRed(ctx, req)
}

func (s *faultTrainStore) MarkBuilt(ctx context.Context, ref mergequeue.CandidateRef, sha, tree string) (mergequeue.Candidate, error) {
	if err := s.fault("MarkBuilt"); err != nil {
		return mergequeue.Candidate{}, err
	}
	return s.PostgresStore.MarkBuilt(ctx, ref, sha, tree)
}

func (s *faultTrainStore) HoldForConflict(ctx context.Context, ref mergequeue.CandidateRef) ([]mergequeue.Invalidation, error) {
	if err := s.fault("HoldForConflict"); err != nil {
		return nil, err
	}
	return s.PostgresStore.HoldForConflict(ctx, ref)
}

func (s *faultTrainStore) SetTrainBarrier(ctx context.Context, id uuid.UUID, r mergequeue.TrainBarrier) (mergequeue.BarrierResult, error) {
	if err := s.fault("SetTrainBarrier"); err != nil {
		return mergequeue.BarrierResult{}, err
	}
	return s.PostgresStore.SetTrainBarrier(ctx, id, r)
}

func (s *faultTrainStore) Rebuild(ctx context.Context, b mergequeue.Base, c mergequeue.InvalidationCause) ([]mergequeue.Invalidation, error) {
	if err := s.fault("Rebuild"); err != nil {
		return nil, err
	}
	return s.PostgresStore.Rebuild(ctx, b, c)
}

func (s *faultTrainStore) RecordCapabilityOutcome(ctx context.Context, b mergequeue.Base, o mergequeue.TrainCapability) (bool, error) {
	if err := s.fault("RecordCapabilityOutcome"); err != nil {
		return false, err
	}
	return s.PostgresStore.RecordCapabilityOutcome(ctx, b, o)
}

func (s *faultTrainStore) CandidateLiveUnderBaseLock(ctx context.Context, b mergequeue.Base, id uuid.UUID) (bool, error) {
	if err := s.fault("CandidateLiveUnderBaseLock"); err != nil {
		return false, err
	}
	return s.PostgresStore.CandidateLiveUnderBaseLock(ctx, b, id)
}

// faultAuditRepo fails ListForRunByCategory for the listed categories, and
// AppendChained for the listed categories, while armed.
type faultAuditRepo struct {
	audit.Repository
	list   map[string]bool
	append map[string]bool
	armed  atomic.Bool
}

func (r *faultAuditRepo) ListForRunByCategory(ctx context.Context, id uuid.UUID, cat string) ([]*audit.Entry, error) {
	if r.armed.Load() && r.list[cat] {
		return nil, fmt.Errorf("list %s fault", cat)
	}
	return r.Repository.ListForRunByCategory(ctx, id, cat)
}

func (r *faultAuditRepo) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if r.armed.Load() && r.append[p.Category] {
		return nil, fmt.Errorf("append %s fault", p.Category)
	}
	return r.Repository.AppendChained(ctx, p)
}

// faultStageRepo fails ListStagesForRun and GetStage for the listed runs and
// stages while armed.
type faultStageRepo struct {
	run.Repository
	runs   map[uuid.UUID]bool
	stages map[uuid.UUID]bool
	armed  atomic.Bool
}

func (r *faultStageRepo) ListStagesForRun(ctx context.Context, id uuid.UUID) ([]*run.Stage, error) {
	if r.armed.Load() && r.runs[id] {
		return nil, fmt.Errorf("list stages %s fault", id)
	}
	return r.Repository.ListStagesForRun(ctx, id)
}

func (r *faultStageRepo) GetStage(ctx context.Context, id uuid.UUID) (*run.Stage, error) {
	if r.armed.Load() && r.stages[id] {
		return nil, fmt.Errorf("get stage %s fault", id)
	}
	return r.Repository.GetStage(ctx, id)
}

// mtRedHeld leaves C2 failed in the store (recorded while run 2's stage ran,
// so D6 held it) with C1 passed and run 2's stage restored: the next pump's
// D6 path would eject entry 2.
func (f *mtFixture) mtRedHeld() mergequeue.Candidate {
	f.t.Helper()
	f.cycle()
	c2 := f.candidateFor(1)
	f.report(0, mergeCandidateResultPassed, "", false)
	f.report(1, mergeCandidateResultFailed, "", true)
	if res := f.cycle(); len(res.Ejected) != 0 {
		f.t.Fatalf("fixture: ejected %v while the stage ran", res.Ejected)
	}
	if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateFailed {
		f.t.Fatalf("fixture: C2 = %s, want failed", st)
	}
	f.restore(1)
	return c2
}

// TestMergeTrain_ReadFaultsLeaveStateUnchanged: a store, chain or stage read
// (or a store write) failing anywhere in the verdict, D6, build or pass half
// changes nothing that pump: no ejection, no settle, no route, no verdict
// recorded off a failed read and no pass started past it; the next clean
// pump proceeds.
func TestMergeTrain_ReadFaultsLeaveStateUnchanged(t *testing.T) {
	t.Run("occupancy unreadable gates the build", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		newFaultTrainStore(f.trainBuildFixture, true, map[string]faultSpec{"OccupanciesForBase": {n: -1}})
		if res := f.cycle(); res.Gated != "occupancy unreadable" || f.countCandidatesWhere(`true`) != 0 {
			t.Fatalf("gated %q with %d candidates, want occupancy unreadable and none", res.Gated, f.countCandidatesWhere(`true`))
		}
	})
	t.Run("candidates unreadable at the verdict pull", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(1, mergeCandidateResultFailed, "", false)
		fs := newFaultTrainStore(f.trainBuildFixture, false, map[string]faultSpec{"Candidates": {n: -1}})
		res := f.cycle()
		if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateVerifying || len(res.Started) != 0 || fs.hit("Candidates") < 3 {
			t.Fatalf("C2 = %s, started %v, %d faults; want nothing recorded or started", st, res.Started, fs.hit("Candidates"))
		}
		f.requireNoEjection(1)
	})
	t.Run("candidates unreadable at the D6 read", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(0, mergeCandidateResultPassed, "", false)
		f.report(1, mergeCandidateResultFailed, "", false)
		newFaultTrainStore(f.trainBuildFixture, false, map[string]faultSpec{"Candidates": {skip: 1, n: -1}})
		if res := f.cycle(); len(res.Ejected) != 0 {
			t.Fatalf("ejected %v, want none", res.Ejected)
		}
		if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateFailed {
			t.Fatalf("C2 = %s, want the red recorded and held", st)
		}
		f.requireNoEjection(1)
	})
	for _, m := range []string{"ListForBase", "TrainOrder", "EjectOnTrainRed"} {
		t.Run(m+" fault holds the red", func(t *testing.T) {
			f := newMTFixture(t, 2, mtSpec)
			c2 := f.mtRedHeld()
			fs := newFaultTrainStore(f.trainBuildFixture, false, map[string]faultSpec{m: {n: -1}})
			if res := f.cycle(); len(res.Ejected) != 0 || fs.hit(m) == 0 {
				t.Fatalf("ejected %v with %d %s faults, want none and the fault hit", res.Ejected, fs.hit(m), m)
			}
			f.requireNoEjection(1)
			if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateFailed {
				t.Fatalf("C2 = %s, want failed (held)", st)
			}
			f.srv.cfg.MergeQueue = f.store
			if res := f.cycle(); len(res.Ejected) != 1 {
				t.Fatalf("clean pump ejected %v, want C2", res.Ejected)
			}
		})
	}
	t.Run("implement stage unreadable holds the red", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.mtRedHeld()
		rr := &faultStageRepo{Repository: f.srv.cfg.RunRepo, runs: map[uuid.UUID]bool{f.runs[1].id: true}}
		rr.armed.Store(true)
		f.srv.cfg.RunRepo = rr
		if res := f.cycle(); len(res.Ejected) != 0 {
			t.Fatalf("ejected %v, want none", res.Ejected)
		}
		f.requireNoEjection(1)
	})
	t.Run("record verdict refused records nothing and starts nothing", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(1, mergeCandidateResultPassed, "", false)
		fs := newFaultTrainStore(f.trainBuildFixture, false, map[string]faultSpec{"RecordVerdict": {n: -1}})
		f.cycle()
		if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateVerifying || fs.hit("RecordVerdict") == 0 {
			t.Fatalf("C2 = %s (%d faults), want verifying", st, fs.hit("RecordVerdict"))
		}
		if n := len(f.trainTriggers(1, c2.ID)); n != 1 {
			t.Fatalf("C2 has %d triggers, want 1 (its verdict awaits the next pull, no new pass)", n)
		}
	})
	t.Run("rebuild-class invalidation refused leaves the candidate", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(1, mergeCandidateResultNotExecuted, mergeCandidateReasonTrainAnchorMismatch+": moved", false)
		fs := newFaultTrainStore(f.trainBuildFixture, false, map[string]faultSpec{"InvalidateCandidate": {n: -1}})
		f.cycle()
		if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateVerifying || fs.hit("InvalidateCandidate") == 0 {
			t.Fatalf("C2 = %s (%d faults), want verifying", st, fs.hit("InvalidateCandidate"))
		}
		if n := len(f.trainTriggers(1, c2.ID)); n != 1 {
			t.Fatalf("C2 has %d triggers, want 1 (a rebuild-class not_executed is never re-triggered)", n)
		}
	})
	t.Run("unbuilt candidate stops the passes behind it", func(t *testing.T) {
		f := newMTFixture(t, 3, mtSpec)
		newFaultTrainStore(f.trainBuildFixture, false, map[string]faultSpec{"MarkBuilt": {skip: 1, n: 1}})
		res := f.cycle()
		c1, c2 := f.candidateFor(0), f.candidateFor(1)
		if c2.State != mergequeue.CandidateBuilding || len(res.Started) != 1 || res.Started[0] != c1.ID {
			t.Fatalf("C2 = %s, started %v; want C2 building and only C1 started", c2.State, res.Started)
		}
		if b := f.build(3); !strings.Contains(b.Stopped, "position 2 is not built") {
			t.Fatalf("next build = %+v, want it stopped at the unbuilt position 2", b)
		}
	})
	for _, cat := range []string{CategoryMergeCandidateVerified, CategoryStageMergeCandidateVerifyTriggered} {
		t.Run(cat+" unreadable", func(t *testing.T) {
			f := newMTFixture(t, 2, mtSpec)
			c2 := f.mtRedHeld()
			ar := &faultAuditRepo{Repository: f.srv.cfg.AuditRepo, list: map[string]bool{cat: true}}
			f.srv.cfg.AuditRepo = ar
			fs := newFaultTrainStore(f.trainBuildFixture, false, nil)
			fs.onGate = func() { ar.armed.Store(true) }
			if res := f.cycle(); len(res.Ejected) != 0 || len(res.Started) != 0 {
				t.Fatalf("ejected %v started %v, want nothing", res.Ejected, res.Started)
			}
			f.requireNoEjection(1)
			if st, _ := f.candidateState(c2.ID); st != mergequeue.CandidateFailed {
				t.Fatalf("C2 = %s, want failed (held)", st)
			}
		})
	}
	t.Run("park rows unreadable", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" one", false)
		ar := &faultAuditRepo{Repository: f.srv.cfg.AuditRepo, list: map[string]bool{CategoryMergeCandidateQueueHeld: true}}
		f.srv.cfg.AuditRepo = ar
		fs := newFaultTrainStore(f.trainBuildFixture, false, nil)
		fs.onGate = func() { ar.armed.Store(true) }
		f.cycle()
		if n := len(f.trainTriggers(1, c2.ID)); n != 1 {
			t.Fatalf("C2 has %d triggers, want 1 (no re-trigger off an unreadable chain)", n)
		}
	})
	t.Run("park surface queue unreadable", func(t *testing.T) {
		f := newMTFixture(t, 2, mtSpec)
		f.cycle()
		c2 := f.candidateFor(1)
		f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" one", false)
		f.cycle()
		f.report(1, mergeCandidateResultNotExecuted, mergeCandidateRunnerFailedReasonPrefix+" two", false)
		newFaultTrainStore(f.trainBuildFixture, false, map[string]faultSpec{"ListForBase": {n: 1}})
		res := f.cycle()
		if len(res.Parked) != 1 || res.Parked[0] != c2.ID {
			t.Fatalf("parked %v, want C2", res.Parked)
		}
		if n := len(f.rows(f.runs[1], CategoryMergeCandidateQueueHeld)); n != 0 {
			t.Fatalf("%d park rows with the queue unreadable, want none", n)
		}
		f.srv.cfg.MergeQueue = f.store
		f.cycle()
		if n := len(f.rows(f.runs[1], CategoryMergeCandidateQueueHeld)); n != 1 {
			t.Fatalf("%d park rows after a clean pump, want 1", n)
		}
	})
}

// TestMergeTrain_LiveHeadVerifiedTreeFailsClosed: the LIVE head counts for
// D6 only through a passed depth-1 verdict at its anchored head and a
// readable commit tree; every missing piece answers "".
func TestMergeTrain_LiveHeadVerifiedTreeFailsClosed(t *testing.T) {
	f := newMTFixture(t, 1, mtSpec)
	f.hf.mu.Lock()
	f.hf.commits["H1"] = &forge.GitCommit{SHA: "H1", TreeSHA: "tree-H1"}
	f.hf.mu.Unlock()
	e := f.readEntry(f.entries[0])
	ctx := context.Background()
	if got := f.srv.trainLiveHeadVerifiedTree(ctx, &e); got != "" {
		t.Fatalf("no verdict: tree %q, want empty", got)
	}
	f.seedTrigger(f.runs[0], "H1")
	f.setStage(f.runs[0].impl.ID, run.StageStateRunning)
	f.verdict(f.runs[0], mergeCandidateResultPassed)
	if got := f.srv.trainLiveHeadVerifiedTree(ctx, &e); got != "tree-H1" {
		t.Fatalf("passed verdict: tree %q, want tree-H1", got)
	}
	rr := &faultRunRepo{Repository: f.srv.cfg.RunRepo, getRun: map[uuid.UUID]bool{f.runs[0].id: true}}
	rr.armed.Store(true)
	prev := f.srv.cfg.RunRepo
	f.srv.cfg.RunRepo = rr
	if got := f.srv.trainLiveHeadVerifiedTree(ctx, &e); got != "" {
		t.Fatalf("run unreadable: tree %q, want empty", got)
	}
	f.srv.cfg.RunRepo = prev
	f.srv.train.forge, f.srv.cfg.GitHub = nil, nil
	if got := f.srv.trainLiveHeadVerifiedTree(ctx, &e); got != "" {
		t.Fatalf("no forge: tree %q, want empty", got)
	}
	f.srv.train.forge = f.hf
	f.hf.mu.Lock()
	delete(f.hf.commits, "H1")
	f.hf.mu.Unlock()
	if got := f.srv.trainLiveHeadVerifiedTree(ctx, &e); got != "" {
		t.Fatalf("commit unreadable: tree %q, want empty", got)
	}
}

// mtHeadMerges seeds entry 1 LIVE, builds the train (C2's pass started, run
// 2's implement stage pending with an undispatched train trigger), puts run
// 2's stage in passState, settles entry 1 merged through the store and pumps
// the depth-1 line, which admits entry 2.
func (f *mtFixture) mtHeadMerges(passState run.StageState) mergequeue.Candidate {
	f.t.Helper()
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'live', phase = 'verifying', admitted_at = clock_timestamp() WHERE id = $1`, f.entries[0])
	res := f.cycle()
	c2 := f.candidateFor(1)
	if len(res.Started) != 1 || res.Started[0] != c2.ID || f.stageState(f.runs[1].impl.ID) != run.StageStatePending {
		f.t.Fatalf("fixture: started %v, run 2 stage %s; want C2's pass pending", res.Started, f.stageState(f.runs[1].impl.ID))
	}
	f.setStage(f.runs[1].impl.ID, passState)
	if _, err := f.store.Settle(context.Background(), f.entries[0], mergequeue.StateMerged, "pr_merged"); err != nil {
		f.t.Fatalf("settle entry 1 merged: %v", err)
	}
	f.behind(f.runs[1], "H2", "H2a") // the admission's advance merges the base: H2 -> H2a
	f.srv.pumpMergeCandidateQueue(context.Background(), mqtBase)
	if n := len(f.rows(f.runs[1], CategoryMergeCandidateQueueReanchored)); n != 1 {
		f.t.Fatalf("run 2 has %d re-anchor rows, want the admission's advance and re-anchor exactly once before begin", n)
	}
	return c2
}

// requireNoDropOrYield asserts run i was never ejected, dropped or yielded.
func (f *mtFixture) requireNoDropOrYield(i int) {
	f.t.Helper()
	for _, p := range f.payloads(f.runs[i], CategoryMergeCandidateQueueSettled) {
		if p["state"] == string(mergequeue.StateDropped) || p["state"] == string(mergequeue.StateEjected) {
			f.t.Fatalf("run %d settled %v, want no drop or ejection", i+1, p)
		}
	}
	for _, cat := range []string{CategoryMergeQueueEjected, CategoryMergeQueueYielded} {
		if n := len(f.rows(f.runs[i], cat)); n != 0 {
			f.t.Fatalf("run %d has %d %s rows, want none", i+1, n, cat)
		}
	}
}

// TestMergeTrain_HeadMergesWhileTrainPassPending (R5/S8): the head merges
// while entry 2's train pass is still undispatched; the admission's advance
// and re-anchor run, then its depth-1 start supersedes the train trigger
// (superseded_by_head_of_line) and appends the depth-1 trigger at the
// advanced head. Entry 2 is admitted, never ejected, dropped or yielded.
func TestMergeTrain_HeadMergesWhileTrainPassPending(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	c2 := f.mtHeadMerges(run.StageStatePending)
	if st := f.entryState(f.entries[1]); st != mergequeue.StateLive {
		t.Fatalf("entry 2 = %s, want admitted (live)", st)
	}
	f.requireNoDropOrYield(1)
	var superseded int
	for _, p := range f.payloads(f.runs[1], CategoryMergeCandidateVerified) {
		if p["result"] == mergeCandidateResultNotExecuted && p["candidate_id"] == c2.ID.String() &&
			strings.HasPrefix(fmt.Sprint(p["reason"]), mergeCandidateReasonSupersededByHeadOfLine+":") {
			superseded++
		}
	}
	if superseded != 1 {
		t.Fatalf("run 2 verified rows %v, want C2's train trigger settled %s once",
			f.payloads(f.runs[1], CategoryMergeCandidateVerified), mergeCandidateReasonSupersededByHeadOfLine)
	}
	tr := f.triggers(f.runs[1])
	if last := tr[len(tr)-1]; last.isTrain() || last.ExpectedHeadSHA != "H2a" {
		t.Fatalf("run 2's newest trigger %+v, want the depth-1 pass at the advanced head H2a", last)
	}
	if n := len(f.rows(f.runs[1], CategoryMergeCandidateQueueAdmitted)); n != 1 {
		t.Fatalf("run 2 has %d admitted rows, want 1", n)
	}
}

// TestMergeTrain_HeadMergesWhileTrainPassRunning (R5/S8): the head merges
// while entry 2's train pass runs; the depth-1 start refuses transiently, so
// the admission un-admits entry 2 to held at its place: never ejected,
// dropped or yielded, and the running train pass is left to its runner.
func TestMergeTrain_HeadMergesWhileTrainPassRunning(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	c2 := f.mtHeadMerges(run.StageStateRunning)
	if st := f.entryState(f.entries[1]); st != mergequeue.StateHeld {
		t.Fatalf("entry 2 = %s, want held", st)
	}
	f.requireNoDropOrYield(1)
	if n := len(f.rows(f.runs[1], CategoryMergeCandidateVerified)); n != 0 {
		t.Fatalf("run 2 has %d verified rows, want the running train pass untouched", n)
	}
	tr := f.triggers(f.runs[1])
	if last := tr[len(tr)-1]; !last.isTrain() || last.CandidateID != c2.ID.String() {
		t.Fatalf("run 2's newest trigger %+v, want C2's train trigger still live", last)
	}
	if st := f.stageState(f.runs[1].impl.ID); st != run.StageStateRunning {
		t.Fatalf("run 2 implement stage = %s, want running", st)
	}
}

// TestMergeTrain_RunningTrainPassDoesNotBlockMergeOnPass (#5841, ADR-115
// A2): a running train pass is a verify-only pass, so the merge overlap
// guard merge-on-pass, inline merge_run and the delegated may_merge arm share
// does not block the head's merge on it.
func TestMergeTrain_RunningTrainPassDoesNotBlockMergeOnPass(t *testing.T) {
	f := newMTFixture(t, 2, mtSpec)
	f.cycle()
	c2 := f.candidateFor(1)
	f.setStage(f.runs[1].impl.ID, run.StageStateRunning)
	if tr := f.trainTriggers(1, c2.ID); len(tr) != 1 {
		t.Fatalf("fixture: C2 triggers %+v, want one live train pass", tr)
	}
	head, err := f.repo.GetRun(context.Background(), f.runs[0].id)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if o := f.srv.mergeOverlapGuard(context.Background(), head); o.refused() {
		t.Fatalf("overlap guard = %+v, want no refusal for a running train pass", o)
	}
}
