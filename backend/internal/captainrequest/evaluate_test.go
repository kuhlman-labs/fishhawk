package captainrequest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// testClock is a settable clock shared by the Desk and the Evaluator.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// evalFixture is a deskFixture with an Evaluator installed on its Desk and a
// counting seam around the evaluator's Retire calls.
type evalFixture struct {
	*deskFixture
	eval  *Evaluator
	clock *testClock

	mu      sync.Mutex
	retires []RetireParams
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newEvalFixture(t *testing.T, limits Limits) *evalFixture {
	t.Helper()
	clock := &testClock{t: testBase}
	f := newDeskFixture(t, Options{Limits: limits, Now: clock.Now})
	e := NewEvaluator(f.desk, EvaluatorOptions{Logger: discardLogger()})
	ef := &evalFixture{deskFixture: f, eval: e, clock: clock}
	inner := e.retire
	e.retire = func(ctx context.Context, p RetireParams) (*Request, bool, error) {
		ef.mu.Lock()
		ef.retires = append(ef.retires, p)
		ef.mu.Unlock()
		return inner(ctx, p)
	}
	return ef
}

// retiresOf counts the evaluator's Retire calls for (account, id).
func (f *evalFixture) retiresOf(account *uuid.UUID, id ID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.retires {
		if p.ID == id && tenantOf(p.Account) == tenantOf(account) {
			n++
		}
	}
	return n
}

func retireBody(repo, question string, w ...RetirePredicate) *RaiseInput {
	b := qBody(repo, question)
	b.RetireWhen = w
	return b
}

type retiredEntry struct {
	seq       int64
	actorKind string
	subject   string
	payload   RetiredPayload
}

// retiredEntries reads id's committed captain_request_retired entries on the
// CHAIN, in order.
func (f *evalFixture) retiredEntries(t *testing.T, account *uuid.UUID, id ID) []retiredEntry {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT sequence, actor_kind, actor_subject, payload FROM audit_entries
		WHERE run_id IS NULL AND account_id IS NOT DISTINCT FROM $1 AND category = 'captain_request_retired'
		  AND payload->>'kind' = $2 AND payload->>'number' = $3 ORDER BY sequence`,
		account, string(id.Kind), strconv.FormatInt(id.Number, 10))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []retiredEntry
	for rows.Next() {
		var (
			e   retiredEntry
			raw []byte
		)
		if err := rows.Scan(&e.seq, &e.actorKind, &e.subject, &raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &e.payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// state reads id's state from the chain fold.
func (f *evalFixture) state(t *testing.T, id ID) State {
	t.Helper()
	r, err := f.desk.Get(context.Background(), f.acct, "o/r", id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return r.State
}

func (f *evalFixture) setRunState(t *testing.T, runID, state string) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE runs SET state = $2 WHERE id = $1`, runID, state); err != nil {
		t.Fatal(err)
	}
}

func (f *evalFixture) answer(t *testing.T, id ID) {
	t.Helper()
	if _, err := f.desk.Answer(context.Background(), AnswerParams{
		Account: f.acct, Repository: "o/r", ID: id, Actor: captain, Input: AnswerInput{Choice: "A"},
	}); err != nil {
		t.Fatalf("answer %s: %v", id, err)
	}
}

// assertRetiredOnce asserts exactly one retired entry for id, by the system
// actor, with predicate, and returns it.
func (f *evalFixture) assertRetiredOnce(t *testing.T, id ID, predicate Predicate) retiredEntry {
	t.Helper()
	if s := f.state(t, id); s != StateRetired {
		t.Fatalf("%s state = %s, want retired", id, s)
	}
	got := f.retiredEntries(t, f.acct, id)
	if len(got) != 1 {
		t.Fatalf("%s: %d retired entries, want 1", id, len(got))
	}
	e := got[0]
	if e.actorKind != string(audit.ActorSystem) || e.subject != SystemSubject || e.payload.Predicate != predicate {
		t.Errorf("%s retired by %s %s with %s, want system %s with %s", id, e.actorKind, e.subject, e.payload.Predicate, SystemSubject, predicate)
	}
	return e
}

// TestEvaluator_OnRunTerminal_RetiresRunTerminal (ADR-159 D4 run_terminal):
// the request names its run in UPPER case; the run is flipped to failed by
// SQL; OnRunTerminal retires it with exactly one system-actor entry whose
// evidence is the observed state and the injected clock. The raise stored the
// canonical lower-case ref, which the SQL containment matches.
// COUNTERFACTUAL: make the hook select the wrong predicate -> open -> red.
func TestEvaluator_OnRunTerminal_RetiresRunTerminal(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: strings.ToUpper(runID)}))
	if got := r.Raised.RetireWhen[0].Ref; got != runID {
		t.Fatalf("stored ref %q, want the canonical %q", got, runID)
	}
	f.setRunState(t, runID, "failed")
	observedAt := testBase.Add(time.Minute)
	f.clock.Set(observedAt)
	f.eval.OnRunTerminal(context.Background(), uuid.MustParse(runID))
	e := f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
	assertObserved(t, e.payload.Evidence, "failed", observedAt)
}

// TestEvaluator_OnMergeEvidence_RetiresRunMerged: the evidence is the
// seeded pr_merged entry's sequence.
func TestEvaluator_OnMergeEvidence_RetiresRunMerged(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunMerged, Ref: runID}))
	merged := seedRunEntry(t, f.pool, runID, "pr_merged", "system:webhook", testBase, `{"merged":true}`)
	f.eval.OnMergeEvidence(context.Background(), uuid.MustParse(runID))
	e := f.assertRetiredOnce(t, r.ID(), PredicateRunMerged)
	if e.payload.Evidence.Sequence != merged.Sequence {
		t.Errorf("evidence sequence %d, want the pr_merged entry %d", e.payload.Evidence.Sequence, merged.Sequence)
	}
}

// TestEvaluator_OnCampaignTerminal_Retires (campaign_terminal).
func TestEvaluator_OnCampaignTerminal_Retires(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	cid := seedCampaign(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateCampaignTerminal, Ref: cid}))
	if _, err := f.pool.Exec(context.Background(), `UPDATE campaigns SET state = 'cancelled' WHERE id = $1`, cid); err != nil {
		t.Fatal(err)
	}
	f.eval.OnCampaignTerminal(context.Background(), uuid.MustParse(cid))
	e := f.assertRetiredOnce(t, r.ID(), PredicateCampaignTerminal)
	assertObserved(t, e.payload.Evidence, "cancelled", testBase)
}

// TestEvaluator_HookSelectsByRefInSQL (approval condition C4): the hook
// selector matches the predicate AND the ref by JSONB containment, so a
// request on another run is not even read.
// COUNTERFACTUAL: build the containment key without the ref -> 2 rows -> red.
func TestEvaluator_HookSelectsByRefInSQL(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	x, y := seedRun(t, f.pool, f.acct, "o/r"), seedRun(t, f.pool, f.acct, "o/r")
	rx := f.mustRaise(t, raiser, retireBody("o/r", "x", RetirePredicate{Predicate: PredicateRunTerminal, Ref: x}))
	f.mustRaise(t, raiser, retireBody("o/r", "y", RetirePredicate{Predicate: PredicateRunTerminal, Ref: y}))
	key, err := containsKey(PredicateRunTerminal, uuid.MustParse(x).String())
	if err != nil {
		t.Fatal(err)
	}
	cands, err := f.eval.candidates(context.Background(), hookCandidatesSQL, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].id != rx.ID() {
		t.Fatalf("candidates = %+v, want only %s", cands, rx.ID())
	}
}

// TestEvaluator_HookSkipsClosedRequests (approval condition C4): the
// no-terminal-entry anti-join keeps a closed request out of the candidates,
// so the hook never calls Retire on it. Asserted through the counting seam:
// the chain check inside Retire would refuse it anyway.
// COUNTERFACTUAL: drop the NOT EXISTS -> Retire is called for the answered
// request -> red.
func TestEvaluator_HookSkipsClosedRequests(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	f.answer(t, r.ID())
	f.setRunState(t, runID, "failed")
	f.eval.OnRunTerminal(context.Background(), uuid.MustParse(runID))
	if _, err := f.eval.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.retiresOf(f.acct, r.ID()); n != 0 {
		t.Fatalf("Retire called %d times for a closed request, want 0", n)
	}
}

// TestEvaluator_HookDetachedBoundedAndRecovers (approval condition C4): a
// hook called with an already-cancelled context still retires (detached);
// its Retire context carries a deadline no later than HookTimeout; a panic
// in Retire is recovered and never reaches the caller.
// COUNTERFACTUAL: drop WithoutCancel -> the cancelled caller retires
// nothing -> red; drop the timeout -> no deadline -> red; drop the recover
// -> the test panics -> red.
func TestEvaluator_HookDetachedBoundedAndRecovers(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	f.setRunState(t, runID, "cancelled")

	var deadline time.Time
	var hasDeadline bool
	inner := f.eval.retire
	f.eval.retire = func(ctx context.Context, p RetireParams) (*Request, bool, error) {
		deadline, hasDeadline = ctx.Deadline()
		return inner(ctx, p)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	f.eval.OnRunTerminal(cancelled, uuid.MustParse(runID))
	end := time.Now()
	f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
	if !hasDeadline || deadline.After(end.Add(f.desk.limits.HookTimeout)) {
		t.Errorf("Retire deadline %v (set %v), want one within HookTimeout %v of the call", deadline, hasDeadline, f.desk.limits.HookTimeout)
	}

	run2 := seedRun(t, f.pool, f.acct, "o/r")
	f.mustRaise(t, raiser, retireBody("o/r", "q2", RetirePredicate{Predicate: PredicateRunTerminal, Ref: run2}))
	f.setRunState(t, run2, "failed")
	panicked := 0
	f.eval.retire = func(context.Context, RetireParams) (*Request, bool, error) {
		panicked++
		panic("boom")
	}
	f.eval.OnRunTerminal(context.Background(), uuid.MustParse(run2))
	if panicked != 1 {
		t.Fatalf("panicking Retire called %d times, want 1", panicked)
	}
}

// TestEvaluator_RunMergedIgnoresSucceededWithoutEvidence (ADR-159 D4): a
// succeeded run with no merge entry never retires a run_merged request.
// COUNTERFACTUAL: make sourceRunMerged hold on a succeeded run -> retired ->
// red.
func TestEvaluator_RunMergedIgnoresSucceededWithoutEvidence(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunMerged, Ref: runID}))
	f.setRunState(t, runID, "succeeded")
	ctx := context.Background()
	f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
	f.eval.OnMergeEvidence(ctx, uuid.MustParse(runID))
	if _, err := f.eval.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if s := f.state(t, r.ID()); s != StateOpen {
		t.Fatalf("state %s, want open", s)
	}
	if n := len(f.retiredEntries(t, f.acct, r.ID())); n != 0 {
		t.Fatalf("%d retired entries, want 0", n)
	}
}

// TestEvaluator_Sweep_RetiresExpired (expires_at): before at, the sweep
// retires nothing; with the clock past at, it retires with observed state
// "expired" at the clock.
func TestEvaluator_Sweep_RetiresExpired(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	at := testBase.Add(time.Hour)
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateExpiresAt, At: at.Format(time.RFC3339)}))
	ctx := context.Background()
	if res, err := f.eval.Sweep(ctx); err != nil || res.Retired != 0 || res.Examined != 1 {
		t.Fatalf("early sweep = %+v, %v; want 1 examined, 0 retired", res, err)
	}
	past := at.Add(time.Second)
	f.clock.Set(past)
	if res, err := f.eval.Sweep(ctx); err != nil || res.Retired != 1 {
		t.Fatalf("sweep = %+v, %v; want 1 retired", res, err)
	}
	e := f.assertRetiredOnce(t, r.ID(), PredicateExpiresAt)
	assertObserved(t, e.payload.Evidence, "expired", past)
}

// TestEvaluator_SweepCatchesTransitionWhenHookDisabled: with no hook fired,
// a run cancelled by SQL leaves the request open until the sweep retires it.
// COUNTERFACTUAL: the sweep skips run predicates -> open -> red.
func TestEvaluator_SweepCatchesTransitionWhenHookDisabled(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	f.setRunState(t, runID, "cancelled")
	if s := f.state(t, r.ID()); s != StateOpen {
		t.Fatalf("state before the sweep %s, want open", s)
	}
	if _, err := f.eval.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
	assertObserved(t, e.payload.Evidence, "cancelled", testBase)
}

// TestEvaluator_SweepIsBoundedAndCycles: with SweepBatch 2, (A) five
// retirable requests: the first sweep examines and retires exactly 2; (B)
// the two lowest-sequence requests are not retirable and three later ones
// are: within three sweeps all three retire.
// COUNTERFACTUAL: drop the LIMIT -> (A) retires 5 -> red; drop the cursor
// advance -> (B) re-reads the same 2 -> the 3 stay open -> red.
func TestEvaluator_SweepIsBoundedAndCycles(t *testing.T) {
	limits := DefaultLimits()
	limits.SweepBatch = 2
	ctx := context.Background()

	t.Run("bounded", func(t *testing.T) {
		f := newEvalFixture(t, limits)
		for i := 0; i < 5; i++ {
			runID := seedRun(t, f.pool, f.acct, "o/r")
			f.mustRaise(t, raiser, retireBody("o/r", "q"+strconv.Itoa(i), RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
			f.setRunState(t, runID, "failed")
		}
		res, err := f.eval.Sweep(ctx)
		if err != nil || res.Examined != 2 || res.Retired != 2 {
			t.Fatalf("first sweep = %+v, %v; want 2 examined, 2 retired", res, err)
		}
	})

	t.Run("cycles", func(t *testing.T) {
		f := newEvalFixture(t, limits)
		var later []ID
		for i := 0; i < 5; i++ {
			runID := seedRun(t, f.pool, f.acct, "o/r")
			r := f.mustRaise(t, raiser, retireBody("o/r", "q"+strconv.Itoa(i), RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
			if i >= 2 {
				f.setRunState(t, runID, "failed")
				later = append(later, r.ID())
			}
		}
		for i := 0; i < 3; i++ {
			if _, err := f.eval.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range later {
			if s := f.state(t, id); s != StateRetired {
				t.Errorf("%s state %s after 3 sweeps, want retired", id, s)
			}
		}
	})
}

// TestEvaluator_UnreadableEvidenceRetiresNothing: the request's run is
// deleted; the hook and the sweep retire nothing and the sweep counts one
// error.
// COUNTERFACTUAL: make a missing run row hold -> retired -> red.
func TestEvaluator_UnreadableEvidenceRetiresNothing(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	if _, err := f.pool.Exec(context.Background(), `DELETE FROM runs WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	f.eval.OnRunTerminal(context.Background(), uuid.MustParse(runID))
	res, err := f.eval.Sweep(context.Background())
	if err != nil || res.Errors != 1 || res.Retired != 0 {
		t.Fatalf("sweep = %+v, %v; want 1 error, 0 retired", res, err)
	}
	if s := f.state(t, r.ID()); s != StateOpen {
		t.Fatalf("state %s, want open", s)
	}
	if n := len(f.retiredEntries(t, f.acct, r.ID())); n != 0 {
		t.Fatalf("%d retired entries, want 0", n)
	}
}

// TestEvaluator_BlocksOnlyStaysOpenAndBecomesStale (ADR-159 D4): blocks
// never retire. A request whose blocks name a merged, succeeded run and a
// cancelled campaign, with no retire_when, stays open through every hook and
// the sweep; Stale is display only, strictly after StaleAge.
// COUNTERFACTUAL: '>' to '>=' in Stale -> the boundary is stale -> red.
func TestEvaluator_BlocksOnlyStaysOpenAndBecomesStale(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	ctx := context.Background()
	runID := seedRun(t, f.pool, f.acct, "o/r")
	cid := seedCampaign(t, f.pool, f.acct, "o/r")
	b := qBody("o/r", "q")
	b.Blocks = []Block{{Kind: BlockRun, Ref: runID}, {Kind: BlockCampaign, Ref: cid}}
	r := f.mustRaise(t, raiser, b)
	f.setRunState(t, runID, "succeeded")
	seedRunEntry(t, f.pool, runID, "pr_merged", "system:webhook", testBase, `{"merged":true}`)
	if _, err := f.pool.Exec(ctx, `UPDATE campaigns SET state = 'cancelled' WHERE id = $1`, cid); err != nil {
		t.Fatal(err)
	}
	f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
	f.eval.OnMergeEvidence(ctx, uuid.MustParse(runID))
	f.eval.OnCampaignTerminal(ctx, uuid.MustParse(cid))
	if _, err := f.eval.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := f.desk.Get(ctx, f.acct, "o/r", r.ID())
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateOpen || len(f.retiredEntries(t, f.acct, r.ID())) != 0 {
		t.Fatalf("state %s, want open with no retired entry", got.State)
	}
	row, ok := f.row(t, r.ID())
	if !ok || row.State != StateOpen {
		t.Fatalf("projection %+v (present %v), want open", row, ok)
	}
	age := f.desk.limits.StaleAge
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{{got.RaisedAt.Add(age), false}, {got.RaisedAt.Add(age + time.Second), true}} {
		if s := got.Stale(tc.now, age); s != tc.want {
			t.Errorf("Request.Stale(raised+%v) = %v, want %v", tc.now.Sub(got.RaisedAt), s, tc.want)
		}
		if s := row.Stale(tc.now, age); s != tc.want {
			t.Errorf("Row.Stale(raised+%v) = %v, want %v", tc.now.Sub(row.RaisedAt), s, tc.want)
		}
	}
	f.answer(t, r.ID())
	closed, _ := f.row(t, r.ID())
	if closed.Stale(got.RaisedAt.Add(2*age), age) {
		t.Error("a closed row is stale, want not")
	}
}

// TestEvaluator_RevivedRunLeavesRequestRetired: retire via run_terminal, then
// revive the run to running and fail it again: the request stays retired
// with exactly one retired entry, and nothing else is appended for it.
// COUNTERFACTUAL: drop the !r.Open() refusal in closeLocked -> 2 retired
// entries -> red.
func TestEvaluator_RevivedRunLeavesRequestRetired(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	ctx := context.Background()
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	f.setRunState(t, runID, "failed")
	f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
	f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
	f.setRunState(t, runID, "running")
	f.setRunState(t, runID, "failed")
	f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
	if _, err := f.eval.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	// Isolate the chain check from the candidate anti-join: call Retire
	// directly with the predicate's own Recheck, which now holds again.
	w := r.Raised.RetireWhen[0]
	if _, retired, err := f.desk.Retire(ctx, RetireParams{
		Account: f.acct, Repository: "o/r", ID: r.ID(), Predicate: w.Predicate, Recheck: recheckFor(f.acct, "o/r", w, f.clock.Now),
	}); !errors.Is(err, ErrClosed) || retired {
		t.Fatalf("direct Retire after revival = %v, %v; want ErrClosed", retired, err)
	}
	f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
	if n := f.terminalCount(t, r.ID()); n != 1 {
		t.Fatalf("%d terminal entries, want 1", n)
	}
}

// TestEvaluator_CascadeOnAnswer (ADR-159 D4 Cascade): R2 declares
// request_closed on R1; once Answer(R1) returns, R2 is retired with R1's
// answered entry as evidence, in a LATER entry than R1's.
// COUNTERFACTUAL: delete the post-commit fire in closeLocked -> R2 open ->
// red.
func TestEvaluator_CascadeOnAnswer(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	r1 := f.mustRaise(t, raiser, qBody("o/r", "r1"))
	r2 := f.mustRaise(t, otherRaiser, retireBody("o/r", "r2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: r1.ID().String()}))
	f.answer(t, r1.ID())
	closed, err := f.desk.Get(context.Background(), f.acct, "o/r", r1.ID())
	if err != nil {
		t.Fatal(err)
	}
	e := f.assertRetiredOnce(t, r2.ID(), PredicateRequestClosed)
	if e.payload.Evidence.Sequence != closed.Terminal.Sequence || e.seq <= closed.Terminal.Sequence {
		t.Errorf("R2 retired at %d with evidence %d, want evidence %d and a later entry", e.seq, e.payload.Evidence.Sequence, closed.Terminal.Sequence)
	}
}

// TestEvaluator_CascadeOnSupersession: a superseding raise retires R1, and
// R2 (request_closed on R1) is retired after the raise committed.
// COUNTERFACTUAL: delete the post-commit fire in Raise -> R2 open -> red.
func TestEvaluator_CascadeOnSupersession(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	r1 := f.mustRaise(t, raiser, qBody("o/r", "r1"))
	r2 := f.mustRaise(t, otherRaiser, retireBody("o/r", "r2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: r1.ID().String()}))
	sup := qBody("o/r", "r1 again")
	sup.Supersedes = r1.ID().String()
	f.mustRaise(t, raiser, sup)
	if s := f.state(t, r1.ID()); s != StateRetired {
		t.Fatalf("R1 %s, want retired (superseded)", s)
	}
	f.assertRetiredOnce(t, r2.ID(), PredicateRequestClosed)
}

// TestEvaluator_CascadeChains: R3 on R2 on R1; answering R1 retires R2, and
// R2's retirement (Retire's own post-commit fire) retires R3.
// COUNTERFACTUAL: delete the post-commit fire in closeLocked -> R2 and R3
// open -> red.
func TestEvaluator_CascadeChains(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	r1 := f.mustRaise(t, raiser, qBody("o/r", "r1"))
	r2 := f.mustRaise(t, raiser, retireBody("o/r", "r2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: r1.ID().String()}))
	r3 := f.mustRaise(t, raiser, retireBody("o/r", "r3", RetirePredicate{Predicate: PredicateRequestClosed, Ref: r2.ID().String()}))
	f.answer(t, r1.ID())
	f.assertRetiredOnce(t, r2.ID(), PredicateRequestClosed)
	f.assertRetiredOnce(t, r3.ID(), PredicateRequestClosed)
}

// TestEvaluator_CascadeDepthCap: a hook context already at the depth cap
// cascades nothing.
// COUNTERFACTUAL: drop the cap check -> R2 retired -> red.
func TestEvaluator_CascadeDepthCap(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	r1 := f.mustRaise(t, raiser, qBody("o/r", "r1"))
	r2 := f.mustRaise(t, raiser, retireBody("o/r", "r2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: r1.ID().String()}))
	f.desk.setTerminalObserver(nil)
	f.answer(t, r1.ID())
	ctx := context.WithValue(context.Background(), hookDepthKey{}, maxCascadeDepth)
	f.eval.onRequestTerminal(ctx, f.acct, "o/r", r1.ID())
	if n := f.retiresOf(f.acct, r2.ID()); n != 0 {
		t.Fatalf("Retire called %d times past the depth cap, want 0", n)
	}
	f.eval.onRequestTerminal(context.Background(), f.acct, "o/r", r1.ID())
	f.assertRetiredOnce(t, r2.ID(), PredicateRequestClosed)
}

// TestEvaluator_CascadeIgnoresOtherAccountSameID (approval condition C5):
// account B's D2 declares request_closed on B's OWN D1; closing account A's
// D1 never passes B's request to Retire (the counting seam), and B's D2
// stays open.
// COUNTERFACTUAL: drop the account/repository predicate from
// cascadeCandidatesSQL -> Retire is called for B's D2 -> count 1 -> red.
func TestEvaluator_CascadeIgnoresOtherAccountSameID(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	ctx := context.Background()
	b := newAccounts(t, f.pool, 1)[0]
	a1 := f.mustRaise(t, raiser, qBody("o/r", "a1"))
	raiseIn := func(in *RaiseInput) *Request {
		res, err := f.desk.Raise(ctx, RaiseParams{AccountID: &b, Actor: raiser, Input: in})
		if err != nil {
			t.Fatal(err)
		}
		return res.Request
	}
	b1 := raiseIn(qBody("o/r", "b1"))
	b2 := raiseIn(retireBody("o/r", "b2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: b1.ID().String()}))
	if a1.ID() != b1.ID() {
		t.Fatalf("fixture: A's %s and B's %s must share an ID", a1.ID(), b1.ID())
	}
	f.answer(t, a1.ID())
	if n := f.retiresOf(&b, b2.ID()); n != 0 {
		t.Fatalf("closing A's %s passed B's %s to Retire %d times, want 0", a1.ID(), b2.ID(), n)
	}
	got, err := f.desk.Get(ctx, &b, "o/r", b2.ID())
	if err != nil || got.State != StateOpen {
		t.Fatalf("B's %s = %v, %v; want open", b2.ID(), got, err)
	}
}

// TestEvaluator_RacingAnswerAndRetire: an answer and an OnRunTerminal
// retirement race on one request: exactly one terminal entry.
func TestEvaluator_RacingAnswerAndRetire(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		runID := seedRun(t, f.pool, f.acct, "o/r")
		r := f.mustRaise(t, raiser, retireBody("o/r", "q"+strconv.Itoa(i), RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
		f.setRunState(t, runID, "failed")
		var wg sync.WaitGroup
		start := make(chan struct{})
		var answerErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, answerErr = f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: r.ID(), Actor: captain, Input: AnswerInput{Choice: "A"}})
		}()
		go func() {
			defer wg.Done()
			<-start
			f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
		}()
		close(start)
		wg.Wait()
		if answerErr != nil && !errors.Is(answerErr, ErrClosed) {
			t.Fatalf("answer: %v", answerErr)
		}
		if n := f.terminalCount(t, r.ID()); n != 1 {
			t.Fatalf("iteration %d: %d terminal entries, want 1", i, n)
		}
	}
}

// noPanic runs fn and fails the test, instead of crashing the binary, when fn
// panics.
func noPanic(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s panicked: %v", name, r)
		}
	}()
	fn()
}

// TestEvaluator_PartialLimitsFallBackToDefaults: a Limits with every field
// set except HookTimeout, SweepBatch and SweepInterval (NewDesk keeps a
// non-zero Limits as is) still retires through a hook and a sweep, and
// RunSweeper returns on a cancelled context without panicking.
// COUNTERFACTUAL: drop one fallback in evaluatorLimits -> HookTimeout 0: the
// hook's context is already expired and it retires nothing -> red;
// SweepBatch 0: LIMIT 0 then cands[-1] panics -> red; SweepInterval 0:
// time.NewTicker panics -> red.
func TestEvaluator_PartialLimitsFallBackToDefaults(t *testing.T) {
	limits := DefaultLimits()
	limits.HookTimeout, limits.SweepBatch, limits.SweepInterval = 0, 0, 0
	f := newEvalFixture(t, limits)
	if f.desk.limits != limits {
		t.Fatal("fixture: NewDesk replaced the partial Limits")
	}
	ctx := context.Background()

	t.Run("hook", func(t *testing.T) {
		runID := seedRun(t, f.pool, f.acct, "o/r")
		r := f.mustRaise(t, raiser, retireBody("o/r", "hook", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
		f.setRunState(t, runID, "failed")
		f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
		f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
	})

	t.Run("sweep", func(t *testing.T) {
		at := testBase.Add(time.Hour)
		r := f.mustRaise(t, raiser, retireBody("o/r", "sweep", RetirePredicate{Predicate: PredicateExpiresAt, At: at.Format(time.RFC3339)}))
		f.clock.Set(at.Add(time.Second))
		var (
			res SweepResult
			err error
		)
		noPanic(t, "Sweep", func() { res, err = f.eval.Sweep(ctx) })
		if err != nil || res.Retired != 1 {
			t.Fatalf("sweep = %+v, %v; want 1 retired", res, err)
		}
		f.assertRetiredOnce(t, r.ID(), PredicateExpiresAt)
	})

	t.Run("sweeper", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		noPanic(t, "RunSweeper", func() { f.eval.RunSweeper(cancelled) })
	})
}

// TestEvaluator_HeldRequestLockIsBounded (approval condition C4; ADR-159 D4
// bounded sweep): another transaction holds the request's lock. A hook
// returns within HookTimeout plus slack and appends nothing; a sweep returns
// within HookTimeout plus slack and counts the blocked Retire in Errors; once
// the lock is released, the next sweep retires.
// COUNTERFACTUAL: drop the hook timeout in guard -> the hook waits on the
// lock -> completion deadline -> red; drop the per-call deadline in
// retireFirst -> the sweep waits on the lock -> completion deadline -> red.
func TestEvaluator_HeldRequestLockIsBounded(t *testing.T) {
	limits := DefaultLimits()
	limits.HookTimeout = 300 * time.Millisecond
	completion := limits.HookTimeout + 3*time.Second
	f := newEvalFixture(t, limits)
	ctx := context.Background()
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	f.setRunState(t, runID, "failed")

	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { _ = holder.Rollback(ctx) })
	t.Cleanup(release)
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, requestLockKey(f.acct, r.ID())); err != nil {
		t.Fatal(err)
	}

	within := func(name string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(completion):
			release()
			<-done
			t.Fatalf("%s did not return within %v while the request lock was held (HookTimeout %v)", name, completion, limits.HookTimeout)
		}
	}

	within("OnRunTerminal", func() { f.eval.OnRunTerminal(ctx, uuid.MustParse(runID)) })
	if n := f.retiresOf(f.acct, r.ID()); n != 1 {
		t.Fatalf("hook called Retire %d times, want 1 (blocked on the lock)", n)
	}
	var (
		res      SweepResult
		sweepErr error
	)
	within("Sweep", func() { res, sweepErr = f.eval.Sweep(ctx) })
	if sweepErr != nil || res.Examined != 1 || res.Errors != 1 || res.Retired != 0 {
		t.Fatalf("sweep under a held lock = %+v, %v; want 1 examined, 1 error, 0 retired", res, sweepErr)
	}
	if n := len(f.retiredEntries(t, f.acct, r.ID())); n != 0 {
		t.Fatalf("%d retired entries under a held lock, want 0", n)
	}

	release()
	if res, err := f.eval.Sweep(ctx); err != nil || res.Retired != 1 {
		t.Fatalf("sweep after release = %+v, %v; want 1 retired", res, err)
	}
	f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
}

// TestEvaluator_HookCandidateReadFailureWarns: when a hook's candidate read
// fails (here the evaluator's pool is closed), evaluateUUID and
// onRequestTerminal each log one WARN naming the hook and return without
// calling Retire.
// COUNTERFACTUAL: drop the warn in either read-failure arm -> that hook's
// WARN is missing -> red.
func TestEvaluator_HookCandidateReadFailureWarns(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	closed, err := pgxpool.New(ctx, f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	var buf bytes.Buffer
	e := NewEvaluator(NewDesk(closed, Options{}), EvaluatorOptions{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	calls := 0
	e.retire = func(context.Context, RetireParams) (*Request, bool, error) {
		calls++
		return nil, false, nil
	}
	for _, tc := range []struct {
		hook string
		fire func()
	}{
		{"campaign_terminal", func() { e.OnCampaignTerminal(ctx, uuid.New()) }},
		{"request_closed", func() { e.onRequestTerminal(ctx, f.acct, "o/r", ID{Kind: KindDecision, Number: 1}) }},
	} {
		buf.Reset()
		tc.fire()
		out := buf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "hook="+tc.hook) || !strings.Contains(out, "read retirement candidates") {
			t.Errorf("%s: log = %q, want a WARN naming the hook and the failed candidate read", tc.hook, out)
		}
	}
	if calls != 0 {
		t.Fatalf("Retire called %d times after a failed read, want 0", calls)
	}
}

// TestEvaluator_CascadeIgnoresOtherRepositorySameAccount (approval condition
// C5, the repository arm alone): a request in the SAME account but another
// repository, written to the chain directly (a raise would refuse its
// cross-repository ref), declares request_closed on o/r's D1. Closing D1
// never passes it to Retire (the counting seam).
// COUNTERFACTUAL: drop only `r.payload->>'repository' = $3` from
// cascadeCandidatesSQL -> Retire is called for it -> count 1 -> red.
func TestEvaluator_CascadeIgnoresOtherRepositorySameAccount(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	ctx := context.Background()
	d1 := f.mustRaise(t, raiser, qBody("o/r", "d1"))
	other := ID{Kind: KindDecision, Number: d1.ID().Number + 1}
	payload := strings.TrimSuffix(raisedJSON("o/other", KindDecision, other.Number), "}") +
		fmt.Sprintf(`,"retire_when":[{"predicate":"request_closed","ref":%q}]}`, d1.ID().String())
	seedEntry(t, f.pool, f.acct, CategoryRaised, raiserSubject, testBase, payload)
	key, err := containsKey(PredicateRequestClosed, d1.ID().String())
	if err != nil {
		t.Fatal(err)
	}
	cands, err := f.eval.candidates(ctx, cascadeCandidatesSQL, key, f.acct, "o/other")
	if err != nil || len(cands) != 1 || cands[0].id != other || len(cands[0].retireWhen) != 1 {
		t.Fatalf("fixture: o/other candidates = %+v, %v; want only %s with its request_closed", cands, err, other)
	}
	f.answer(t, d1.ID())
	if n := f.retiresOf(f.acct, other); n != 0 {
		t.Fatalf("closing o/r's %s passed o/other's %s to Retire %d times, want 0", d1.ID(), other, n)
	}
}

// predicatesRetired lists the predicates the evaluator passed to Retire for
// (account, id), in call order.
func (f *evalFixture) predicatesRetired(account *uuid.UUID, id ID) []Predicate {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Predicate
	for _, p := range f.retires {
		if p.ID == id && tenantOf(p.Account) == tenantOf(account) {
			out = append(out, p.Predicate)
		}
	}
	return out
}

// TestEvaluator_SweepTriesEachPredicateInOrder (ADR-159 D4 sweep): a request
// declaring [run_terminal, expires_at] whose first predicate does not hold
// (the run is running) or cannot be read (the run is deleted) is still
// retired by the later expires_at, after one Retire per predicate in
// declaration order; the deleted run's failed Retire counts in Errors.
// COUNTERFACTUAL: return from retireFirst after the first non-holding or
// failing predicate -> open -> red.
func TestEvaluator_SweepTriesEachPredicateInOrder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		deleteRun  bool
		wantErrors int
	}{{"first_does_not_hold", false, 0}, {"first_fails", true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t, Limits{})
			ctx := context.Background()
			runID := seedRun(t, f.pool, f.acct, "o/r")
			at := testBase.Add(time.Hour)
			r := f.mustRaise(t, raiser, retireBody("o/r", "q",
				RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID},
				RetirePredicate{Predicate: PredicateExpiresAt, At: at.Format(time.RFC3339)}))
			if tc.deleteRun {
				if _, err := f.pool.Exec(ctx, `DELETE FROM runs WHERE id = $1`, runID); err != nil {
					t.Fatal(err)
				}
			}
			past := at.Add(time.Second)
			f.clock.Set(past)
			res, err := f.eval.Sweep(ctx)
			if err != nil || res.Examined != 1 || res.Retired != 1 || res.Errors != tc.wantErrors {
				t.Fatalf("sweep = %+v, %v; want 1 examined, 1 retired, %d errors", res, err, tc.wantErrors)
			}
			e := f.assertRetiredOnce(t, r.ID(), PredicateExpiresAt)
			assertObserved(t, e.payload.Evidence, "expired", past)
			if got := f.predicatesRetired(f.acct, r.ID()); len(got) != 2 || got[0] != PredicateRunTerminal || got[1] != PredicateExpiresAt {
				t.Fatalf("Retire predicates = %v, want [run_terminal expires_at]", got)
			}
		})
	}
}

// TestEvaluator_HookMatchesALaterPredicate: a request declaring [expires_at
// (in the future), run_terminal] is retired by OnRunTerminal on its SECOND
// predicate; the hook never passes expires_at to Retire.
// COUNTERFACTUAL: stop at the first declared predicate the hook does not
// match -> open -> red.
func TestEvaluator_HookMatchesALaterPredicate(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q",
		RetirePredicate{Predicate: PredicateExpiresAt, At: testBase.Add(time.Hour).Format(time.RFC3339)},
		RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	f.setRunState(t, runID, "failed")
	f.eval.OnRunTerminal(context.Background(), uuid.MustParse(runID))
	f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
	if got := f.predicatesRetired(f.acct, r.ID()); len(got) != 1 || got[0] != PredicateRunTerminal {
		t.Fatalf("Retire predicates = %v, want [run_terminal]", got)
	}
}

// TestEvaluator_UntenantedHookAndCascade: the untenanted partition (a nil
// account) retires through a hook and through a request_closed cascade, and
// a retired untenanted request is never a candidate again.
// COUNTERFACTUAL: `= $2` for `IS NOT DISTINCT FROM $2` in runStateSQL -> the
// untenanted run is never found -> red; the same in cascadeCandidatesSQL ->
// U2 stays open -> red; `=` in the anti-join's account match -> the retired
// request is a candidate again -> 2 Retire calls -> red.
func TestEvaluator_UntenantedHookAndCascade(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	ctx := context.Background()
	raiseNil := func(t *testing.T, a Actor, in *RaiseInput) *Request {
		t.Helper()
		res, err := f.desk.Raise(ctx, RaiseParams{AccountID: nil, Actor: a, Input: in})
		if err != nil {
			t.Fatalf("untenanted raise: %v", err)
		}
		return res.Request
	}
	retiredBy := func(t *testing.T, id ID, predicate Predicate) {
		t.Helper()
		got := f.retiredEntries(t, nil, id)
		if len(got) != 1 || got[0].payload.Predicate != predicate {
			t.Fatalf("untenanted %s retired entries %+v, want one with %s", id, got, predicate)
		}
		r, err := f.desk.Get(ctx, nil, "o/r", id)
		if err != nil || r.State != StateRetired {
			t.Fatalf("untenanted %s = %v, %v; want retired", id, r, err)
		}
	}

	t.Run("hook", func(t *testing.T) {
		runID := seedRun(t, f.pool, nil, "o/r")
		r := raiseNil(t, raiser, retireBody("o/r", "hook", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
		f.setRunState(t, runID, "failed")
		f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
		retiredBy(t, r.ID(), PredicateRunTerminal)
		f.eval.OnRunTerminal(ctx, uuid.MustParse(runID))
		if n := f.retiresOf(nil, r.ID()); n != 1 {
			t.Fatalf("Retire called %d times for the untenanted request, want 1 (a retired request is no candidate)", n)
		}
	})

	t.Run("cascade", func(t *testing.T) {
		u1 := raiseNil(t, raiser, qBody("o/r", "u1"))
		u2 := raiseNil(t, otherRaiser, retireBody("o/r", "u2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: u1.ID().String()}))
		if _, err := f.desk.Answer(ctx, AnswerParams{Repository: "o/r", ID: u1.ID(), Actor: captain, Input: AnswerInput{Choice: "A"}}); err != nil {
			t.Fatalf("answer untenanted %s: %v", u1.ID(), err)
		}
		retiredBy(t, u2.ID(), PredicateRequestClosed)
	})
}
