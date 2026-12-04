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
	g.commits[sha] = &forge.GitCommit{SHA: sha, TreeSHA: "tree-" + sha, Parents: []string{pred, head}}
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
	for _, reason := range []string{mergeCandidateRunnerFailedReasonPrefix + " the runner crashed", "mystery_reason: never seen"} {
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
	ej := f.payloads(f.runs[1], CategoryMergeQueueEjected)
	if len(ej) != 1 || ej[0]["next_step"] == nil || ej[0]["fixup_routed"] == nil {
		t.Fatalf("merge_queue_ejected rows %v, want one with next_step and fixup_routed", ej)
	}
	if _, has := ej[0]["candidate_id"]; has {
		t.Fatalf("merge_queue_ejected carries candidate_id: %v", ej[0])
	}
	if e := f.readEntry(f.entries[2]); e.State != mergequeue.StateHeld {
		t.Fatalf("entry 3 = %s, want held", e.State)
	}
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
