package mergequeue

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The train core's tests. The pure functions (deriveSlots, firstChange,
// invalidationSet) are table tests with no database; every DB test seeds
// train rows, candidates, reservations, holds and barriers BY CONSTRUCTION
// with direct SQL and re-reads committed state after the call returns.

// ---- pure: deriveSlots, firstChange, invalidationSet ----

func ids(n int) []uuid.UUID {
	out := make([]uuid.UUID, n)
	for i := range out {
		out[i] = uuid.New()
	}
	return out
}

// slotPairs projects slots to (entry, predecessor) pairs.
func slotPairs(slots []TrainSlot) [][2]uuid.UUID {
	out := [][2]uuid.UUID{}
	for _, s := range slots {
		out = append(out, [2]uuid.UUID{s.EntryID, s.PredecessorEntryID})
	}
	return out
}

func chain(entries ...uuid.UUID) []TrainSlot {
	out := []TrainSlot{}
	for i, e := range entries {
		s := TrainSlot{EntryID: e}
		if i > 0 {
			s.PredecessorEntryID = entries[i-1]
		}
		out = append(out, s)
	}
	return out
}

// TestDeriveSlots_Rules pins the three snapshot rules: deleting the landed
// filter, the conflict skip or the barrier truncation each changes exactly
// one case's slot list.
func TestDeriveSlots_Rules(t *testing.T) {
	e := ids(3)
	a, b, c := e[0], e[1], e[2]
	row := func(id uuid.UUID) queueRow { return queueRow{EntryID: id} }
	cases := []struct {
		name  string
		queue []queueRow
		want  []TrainSlot
	}{
		{"plain", []queueRow{row(a), row(b), row(c)}, chain(a, b, c)},
		{"landed head filtered", []queueRow{{EntryID: a, Landed: true}, row(b), row(c)}, chain(b, c)},
		{"conflict-held skipped, never a predecessor", []queueRow{row(a), {EntryID: b, ConflictHeld: true}, row(c)}, chain(a, c)},
		{"barrier truncates", []queueRow{row(a), {EntryID: b, Barrier: "no_verify_command"}, row(c)}, chain(a)},
		{"barrier at head", []queueRow{{EntryID: a, Barrier: "no_verify_command"}, row(b), row(c)}, chain()},
		{"conflict-held head then landed", []queueRow{{EntryID: a, ConflictHeld: true}, {EntryID: b, Landed: true}, row(c)}, chain(c)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveSlots(tc.queue)
			if !slices.Equal(slotPairs(got), slotPairs(tc.want)) {
				t.Fatalf("deriveSlots = %v, want %v", slotPairs(got), slotPairs(tc.want))
			}
		})
	}
	if got := deriveSlots(nil); got == nil {
		t.Fatal("deriveSlots(nil) = nil, want an empty non-nil list")
	}
}

// TestFirstChange: mutating the body to `return len(prev)` reddens the swap
// and removal cases.
func TestFirstChange(t *testing.T) {
	e := ids(4)
	a, b, c, d := e[0], e[1], e[2], e[3]
	cases := []struct {
		name       string
		prev, next []TrainSlot
		want       int
	}{
		{"identical", chain(a, b, c), chain(a, b, c), 3},
		{"tail addition", chain(a, b, c), chain(a, b, c, d), 3},
		{"tail removal", chain(a, b, c), chain(a, b), 2},
		{"head removal", chain(a, b, c), chain(b, c), 0},
		{"middle swap", chain(a, b, c), chain(a, c, b), 1},
		{"both empty", chain(), chain(), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstChange(tc.prev, tc.next); got != tc.want {
				t.Fatalf("firstChange = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestInvalidationSet: deleting rule (b)'s keep = j reduction leaves the
// rule-(b) candidates live; deleting the reserved exclusion selects the
// reserved one.
func TestInvalidationSet(t *testing.T) {
	e := ids(4)
	a, b, c, y := e[0], e[1], e[2], e[3]
	cand := func(entry uuid.UUID, pos int, reserved bool) poolCandidate {
		return poolCandidate{ID: uuid.New(), EntryID: entry, Position: pos, Reserved: reserved}
	}
	ca, cb, cc := cand(a, 1, false), cand(b, 2, false), cand(c, 3, false)
	pool := []poolCandidate{ca, cb, cc}
	entriesOf := func(set []poolCandidate) []uuid.UUID {
		out := []uuid.UUID{}
		for _, p := range set {
			out = append(out, p.EntryID)
		}
		return out
	}
	cases := []struct {
		name       string
		prev, next []TrainSlot
		pool       []poolCandidate
		mutated    uuid.UUID
		ruleB      bool
		want       []uuid.UUID
	}{
		{"swap invalidates only the suffix", chain(a, b, c), chain(a, c, b), pool, c, true, []uuid.UUID{b, c}},
		{"tail addition invalidates nothing", chain(a, b, c), chain(a, b, c, y), pool, y, false, []uuid.UUID{}},
		{"rule (b): mutated inside the unchanged prefix", chain(a, b, c), chain(a, b, c), pool, b, true, []uuid.UUID{b, c}},
		{"rule (b) off: unchanged order invalidates nothing", chain(a, b, c), chain(a, b, c), pool, a, false, []uuid.UUID{}},
		{"rule (b) needs a live candidate on the mutated entry", chain(a, y, b), chain(a, y, b), []poolCandidate{ca, cb}, y, true, []uuid.UUID{}},
		{"reserved candidate in the suffix is kept", chain(a, b, c), chain(b, c), []poolCandidate{cand(a, 1, true), cb, cc}, a, true, []uuid.UUID{b, c}},
		{"a candidate of a non-slot entry is selected", chain(a, b), chain(a, b), []poolCandidate{ca, cand(y, 3, false)}, uuid.Nil, false, []uuid.UUID{y}},
		{"keep = 0 (invalidate all) still keeps the reserved", nil, nil, []poolCandidate{cand(a, 1, true), cb, cc}, uuid.Nil, false, []uuid.UUID{b, c}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := entriesOf(invalidationSet(tc.prev, tc.next, tc.pool, tc.mutated, tc.ruleB))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("invalidationSet entries = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestInvalidationCause_ClosedSetAndRuleB pins the 20-cause vocabulary and
// approval condition 7: rule (b) applies to D4's per-entry events and never
// to entry_unadmitted.
func TestInvalidationCause_ClosedSetAndRuleB(t *testing.T) {
	want := []string{"entry_joined", "head_changed", "base_changed", "entry_merged", "entry_ejected",
		"entry_dropped", "entry_unadmitted", "entry_yielded", "yield_cleared", "promoted",
		"intent_withdrawn", "merge_conflict", "barrier_changed", "train_stopped",
		"base_tree_changed", "depth_changed", "branch_missing", "operator_window",
		"build_stale", "pass_not_executed"}
	if len(invalidationCauses) != len(want) {
		t.Fatalf("invalidationCauses has %d causes, want %d", len(invalidationCauses), len(want))
	}
	for i, c := range invalidationCauses {
		if string(c) != want[i] || !c.Valid() {
			t.Fatalf("cause %d = %q (valid %v), want valid %q", i, c, c.Valid(), want[i])
		}
	}
	for _, bad := range []InvalidationCause{"", "Entry_Joined", "landed"} {
		if bad.Valid() {
			t.Fatalf("%q.Valid() = true, want false", bad)
		}
	}
	ruleB := map[InvalidationCause]bool{
		CauseHeadChanged: true, CauseBaseChanged: true, CauseEntryMerged: true, CauseEntryEjected: true,
		CauseEntryDropped: true, CauseEntryYielded: true, CausePromoted: true, CauseIntentWithdrawn: true,
		CauseMergeConflict: true, CauseBranchMissing: true, CauseOperatorWindow: true,
		CauseBuildStale: true, CausePassNotExecuted: true,
	}
	for _, c := range invalidationCauses {
		if got := c.invalidatesMutated(); got != ruleB[c] {
			t.Fatalf("%q.invalidatesMutated() = %v, want %v", c, got, ruleB[c])
		}
	}
}

// ---- DB fixtures ----

// seedTrainRow inserts the base's merge_queue_trains row by construction.
func (f *fixture) seedTrainRow(base Base) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO merge_queue_trains (account_id, repo, base_ref)
VALUES ($1, $2, $3) RETURNING id`, acctArg(base.AccountID), base.Repo, base.BaseRef).Scan(&id); err != nil {
		f.t.Fatalf("seed train row: %v", err)
	}
	return id
}

// seedTrainEntry seeds a fresh run's entry on main, enqueued ago.
func (f *fixture) seedTrainEntry(state State, ago time.Duration) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.seed(id, f.run(), state, ago)
	return id
}

// seedCandidate inserts a candidate for entry at position in state by
// construction; every state but building carries a built pair.
func (f *fixture) seedCandidate(trainID, entryID uuid.UUID, position int, state string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO merge_queue_candidates
  (account_id, train_id, entry_id, run_id, position, train_revision, admission_epoch, predecessor_candidate_id,
   predecessor_sha, predecessor_tree_sha, head_sha, candidate_sha, candidate_tree_sha, verify_config, state)
SELECT r.account_id, $1, e.id, e.run_id, $3, 0, e.admission_epoch, CASE WHEN $3::int = 1 THEN NULL ELSE gen_random_uuid() END,
  'pred', 'pred-tree', e.anchored_head_sha,
  CASE WHEN $4::text <> 'building' THEN 'c-' || e.id END, CASE WHEN $4::text <> 'building' THEN 't-' || e.id END,
  'scripts/test verify', $4::text
FROM merge_candidate_queue_entries e JOIN runs r ON r.id = e.run_id WHERE e.id = $2
RETURNING id`, trainID, entryID, position, state).Scan(&id); err != nil {
		f.t.Fatalf("seed candidate for %s: %v", entryID, err)
	}
	return id
}

// seedReservation inserts an unresolved landing reservation naming cand.
func (f *fixture) seedReservation(cand uuid.UUID) {
	f.t.Helper()
	f.exec(`INSERT INTO merge_queue_landing_reservations
  (account_id, train_id, candidate_id, entry_id, run_id, head_sha, candidate_sha, train_revision)
SELECT c.account_id, c.train_id, c.id, c.entry_id, c.run_id, c.head_sha, COALESCE(c.candidate_sha, 'x'), c.train_revision
FROM merge_queue_candidates c WHERE c.id = $1`, cand)
}

func (f *fixture) candidateState(id uuid.UUID) (state, cause string) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT state, COALESCE(invalidation_cause, '')
FROM merge_queue_candidates WHERE id = $1`, id).Scan(&state, &cause); err != nil {
		f.t.Fatalf("read candidate %s: %v", id, err)
	}
	return state, cause
}

func (f *fixture) trainRevision(trainID uuid.UUID) int64 {
	f.t.Helper()
	var rev int64
	if err := f.pool.QueryRow(context.Background(), `SELECT revision FROM merge_queue_trains WHERE id = $1`, trainID).Scan(&rev); err != nil {
		f.t.Fatalf("read train revision: %v", err)
	}
	return rev
}

func (f *fixture) countTrains() int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM merge_queue_trains`).Scan(&n); err != nil {
		f.t.Fatalf("count trains: %v", err)
	}
	return n
}

// inTx runs fn in one transaction on the fixture pool.
func (f *fixture) inTx(fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(context.Background(), f.pool, fn)
}

// abcTrain is a train row plus held entries [A, B, C] (enqueued 30s, 20s,
// 10s ago), each holding a live candidate in candState.
type abcTrain struct {
	trainID             uuid.UUID
	a, b, c             uuid.UUID
	candA, candB, candC uuid.UUID
	entries, candidates []uuid.UUID
}

func (f *fixture) abc(aState State, candState string) abcTrain {
	f.t.Helper()
	tr := abcTrain{trainID: f.seedTrainRow(mainBase())}
	tr.a = f.seedTrainEntry(aState, 30*time.Second)
	tr.b = f.seedTrainEntry(StateHeld, 20*time.Second)
	tr.c = f.seedTrainEntry(StateHeld, 10*time.Second)
	tr.candA = f.seedCandidate(tr.trainID, tr.a, 1, candState)
	tr.candB = f.seedCandidate(tr.trainID, tr.b, 2, candState)
	tr.candC = f.seedCandidate(tr.trainID, tr.c, 3, candState)
	tr.entries = []uuid.UUID{tr.a, tr.b, tr.c}
	tr.candidates = []uuid.UUID{tr.candA, tr.candB, tr.candC}
	return tr
}

// assertStates checks each candidate's committed state and cause.
func (f *fixture) assertStates(want map[uuid.UUID][2]string) {
	f.t.Helper()
	for id, w := range want {
		if st, cause := f.candidateState(id); st != w[0] || cause != w[1] {
			f.t.Fatalf("candidate %s = (%q, %q), want (%q, %q)", id, st, cause, w[0], w[1])
		}
	}
}

func invalidatedIDs(invs []Invalidation) []uuid.UUID {
	out := []uuid.UUID{}
	for _, inv := range invs {
		out = append(out, inv.CandidateID)
	}
	return out
}

// promoteAheadSQL keys $1 just ahead of $2's effective key.
const promoteAheadSQL = `UPDATE merge_candidate_queue_entries
SET order_key = (SELECT COALESCE(order_key, enqueued_at) FROM merge_candidate_queue_entries WHERE id = $2) - interval '1 millisecond'
WHERE id = $1`

// ---- DB: snapshot, step, hook ----

// TestReadSnapshot_OrderAndAccountScope: the live entry first, then unmarked
// held entries by (effective key, id); yielded and terminal entries and
// another account's entries on the same repo and base are absent; the
// candidate, landed and reservation flags are joined.
func TestReadSnapshot_OrderAndAccountScope(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	live := f.seedTrainEntry(StateLive, 5*time.Second)
	h1 := f.seedTrainEntry(StateHeld, 50*time.Second)
	h2 := f.seedTrainEntry(StateHeld, 40*time.Second)
	promoted := f.seedTrainEntry(StateHeld, 10*time.Second)
	f.exec(promoteAheadSQL, promoted, h1)
	yielded := f.seedTrainEntry(StateHeld, 60*time.Second)
	f.markYielded(yielded, "awaiting_approval", time.Second)
	terminal := f.seedTrainEntry(StateHeld, 70*time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'merged', settled_at = clock_timestamp() WHERE id = $1`, terminal)
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "mq-"+acct.String())
	otherRun := f.run()
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, otherRun)
	other := uuid.New()
	f.seed(other, otherRun, StateHeld, 80*time.Second)

	f.seedCandidate(trainID, live, 1, "landed")
	candH2 := f.seedCandidate(trainID, h2, 2, "passed")
	f.seedReservation(candH2)
	candH1 := f.seedCandidate(trainID, h1, 3, "building")
	f.exec(`UPDATE merge_candidate_queue_entries SET train_conflict_at = clock_timestamp(), train_barrier = 'no_verify_command' WHERE id = $1`, h1)

	// Rows of ANOTHER account naming this base's entries are never joined:
	// a live candidate on promoted, a landed candidate on promoted and an
	// unresolved reservation naming h1's candidate (on the other account's
	// train, since h2 holds this train's one unresolved reservation).
	otherTrain := f.seedTrainRow(Base{AccountID: acct.String(), Repo: testRepo, BaseRef: "main"})
	foreignLive := f.seedCandidate(trainID, promoted, 4, "building")
	foreignLanded := f.seedCandidate(trainID, promoted, 4, "landed")
	f.exec(`UPDATE merge_queue_candidates SET account_id = $1 WHERE id = ANY($2)`, acct, []uuid.UUID{foreignLive, foreignLanded})
	f.exec(`INSERT INTO merge_queue_landing_reservations
  (account_id, train_id, candidate_id, entry_id, run_id, head_sha, candidate_sha, train_revision)
SELECT $1, $2, c.id, c.entry_id, c.run_id, c.head_sha, 'x', 0 FROM merge_queue_candidates c WHERE c.id = $3`, acct, otherTrain, candH1)

	var queue []queueRow
	var pool []poolCandidate
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		if queue, err = readSnapshotTx(context.Background(), tx, mainBase()); err != nil {
			return err
		}
		tr, _, err := trainRowTx(context.Background(), tx, mainBase())
		if err != nil {
			return err
		}
		pool, err = readPoolTx(context.Background(), tx, tr)
		return err
	}); err != nil {
		t.Fatalf("readSnapshotTx: %v", err)
	}
	var poolIDs []uuid.UUID
	for _, c := range pool {
		poolIDs = append(poolIDs, c.ID)
		if c.ID == candH1 && c.Reserved {
			t.Fatal("pool: h1's candidate reads reserved through another account's reservation")
		}
	}
	if !slices.Equal(poolIDs, []uuid.UUID{candH2, candH1}) {
		t.Fatalf("pool = %v, want [h2, h1] candidates only (no other account's row)", poolIDs)
	}
	var got []uuid.UUID
	for _, q := range queue {
		got = append(got, q.EntryID)
	}
	want := []uuid.UUID{live, promoted, h1, h2}
	if !slices.Equal(got, want) {
		t.Fatalf("snapshot order = %v, want %v (live, promoted, h1, h2)", got, want)
	}
	byID := map[uuid.UUID]queueRow{}
	for _, q := range queue {
		byID[q.EntryID] = q
	}
	if q := byID[live]; !q.Live || !q.Landed || q.Candidate != nil {
		t.Fatalf("live row = %+v, want live, landed, no live candidate", q)
	}
	if q := byID[h2]; q.Candidate == nil || q.Candidate.ID != candH2 || q.Candidate.State != "passed" || !q.Candidate.Reserved || q.Candidate.Position != 2 {
		t.Fatalf("h2 row = %+v, want its reserved passed candidate at position 2", q)
	}
	if q := byID[h1]; q.Candidate == nil || q.Candidate.ID != candH1 || q.Candidate.Reserved || !q.ConflictHeld || q.Barrier != "no_verify_command" {
		t.Fatalf("h1 row = %+v, want its unreserved candidate, the conflict hold and the barrier", q)
	}
	if q := byID[promoted]; q.Candidate != nil || q.ConflictHeld || q.Barrier != "" || q.Landed || q.HeadSHA != "h-"+promoted.String() {
		t.Fatalf("promoted row = %+v, want a bare row at its own head", q)
	}
	// The other account's base sees only its own entry.
	var otherQueue []queueRow
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		otherQueue, err = readSnapshotTx(context.Background(), tx, Base{AccountID: acct.String(), Repo: testRepo, BaseRef: "main"})
		return err
	}); err != nil || len(otherQueue) != 1 || otherQueue[0].EntryID != other {
		t.Fatalf("other-account snapshot = %+v, %v; want only its own entry", otherQueue, err)
	}
}

// TestReorderStep_NoTrainRowFastPath: a base with no train row runs write
// only, with old.Found=false, and creates no train row. Replacing the fast
// path with ensureTrainTx creates a row, so the count check reddens.
func TestReorderStep_NoTrainRowFastPath(t *testing.T) {
	f := newFixture(t)
	a := f.seedTrainEntry(StateHeld, 20*time.Second)
	b := f.seedTrainEntry(StateHeld, 10*time.Second)
	var sawFound, called bool
	var res stepResult
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = reorderStep(context.Background(), tx, mainBase(), b, CausePromoted, func(old trainSnapshot) (bool, error) {
			called, sawFound = true, old.Found || old.Queue != nil
			_, err := tx.Exec(context.Background(), promoteAheadSQL, b, a)
			return true, err
		})
		return err
	}); err != nil {
		t.Fatalf("reorderStep: %v", err)
	}
	if !called || sawFound {
		t.Fatalf("write called %v with a found/read snapshot %v; want called on the empty fast-path snapshot", called, sawFound)
	}
	if res.Found || len(res.Invalidated) != 0 || res.Revision != 0 || !res.Changed {
		t.Fatalf("fast-path result = %+v, want Changed only", res)
	}
	if n := f.countTrains(); n != 0 {
		t.Fatalf("train rows = %d, want 0 (the fast path writes no train state)", n)
	}
	if f.orderKeyNull(b) {
		t.Fatal("the write did not commit on the fast path")
	}
}

// TestReorderStep_InvalidatesSuffixAndBumpsRevision: [A, B, C] -> [A, C, B]
// invalidates B's and C's candidates with the cause, keeps A's, bumps the
// revision once, and returns the set in (position, id) order with each
// candidate's own creation values.
func TestReorderStep_InvalidatesSuffixAndBumpsRevision(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	var res stepResult
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = reorderStep(context.Background(), tx, mainBase(), tr.c, CausePromoted, func(old trainSnapshot) (bool, error) {
			if !old.Found || len(old.Queue) != 3 || old.Train.ID != tr.trainID {
				t.Errorf("old snapshot = %+v, want the train's three rows", old)
			}
			_, err := tx.Exec(context.Background(), promoteAheadSQL, tr.c, tr.b)
			return true, err
		})
		return err
	}); err != nil {
		t.Fatalf("reorderStep: %v", err)
	}
	if got := invalidatedIDs(res.Invalidated); !slices.Equal(got, []uuid.UUID{tr.candB, tr.candC}) {
		t.Fatalf("invalidated = %v, want [B, C] candidates", got)
	}
	if inv := res.Invalidated[0]; inv.EntryID != tr.b || inv.Position != 2 || inv.TrainRevision != 0 || inv.Cause != CausePromoted || inv.HeadSHA != "h-"+tr.b.String() {
		t.Fatalf("B's invalidation = %+v, want its own entry, position 2, creation revision 0, its own head", inv)
	}
	if !res.SlotsChanged || res.Revision != 1 || f.trainRevision(tr.trainID) != 1 {
		t.Fatalf("result = %+v, committed revision %d; want slots changed and revision 1", res, f.trainRevision(tr.trainID))
	}
	f.assertStates(map[uuid.UUID][2]string{
		tr.candA: {"building", ""}, tr.candB: {"invalidated", "promoted"}, tr.candC: {"invalidated", "promoted"},
	})
}

// TestReorderStep_RuleBAndUnadmit: a head change of A, whose order is
// unchanged, invalidates A, B and C by rule (b); an Unadmit-shaped write of
// a live A (approval condition 7) invalidates nothing and leaves the
// revision as it was. Deleting rule (b) leaves A's candidate building in the
// first arm; applying it to entry_unadmitted invalidates the second.
func TestReorderStep_RuleBAndUnadmit(t *testing.T) {
	t.Run("head_changed", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateHeld, "verifying")
		var res stepResult
		if err := f.inTx(func(tx pgx.Tx) error {
			var err error
			res, err = reorderStep(context.Background(), tx, mainBase(), tr.a, CauseHeadChanged, func(trainSnapshot) (bool, error) {
				cur, err := getEntryTx(context.Background(), tx, tr.a)
				if err != nil {
					return false, err
				}
				_, changed, err := reanchorTx(context.Background(), tx, cur, "moved-head", "base")
				return changed, err
			})
			return err
		}); err != nil {
			t.Fatalf("reorderStep: %v", err)
		}
		if got := invalidatedIDs(res.Invalidated); !slices.Equal(got, tr.candidates) {
			t.Fatalf("invalidated = %v, want A, B and C", got)
		}
		if res.SlotsChanged || res.Revision != 1 {
			t.Fatalf("result = %+v, want unchanged slots and revision 1 (bumped for the invalidation)", res)
		}
		for _, c := range tr.candidates {
			f.assertStates(map[uuid.UUID][2]string{c: {"invalidated", "head_changed"}})
		}
	})
	t.Run("entry_unadmitted", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateLive, "building")
		var res stepResult
		if err := f.inTx(func(tx pgx.Tx) error {
			var err error
			res, err = reorderStep(context.Background(), tx, mainBase(), tr.a, CauseEntryUnadmitted, func(trainSnapshot) (bool, error) {
				_, err := tx.Exec(context.Background(), `UPDATE merge_candidate_queue_entries
SET state = 'held', phase = NULL, admitted_at = NULL WHERE id = $1`, tr.a)
				return true, err
			})
			return err
		}); err != nil {
			t.Fatalf("reorderStep: %v", err)
		}
		if len(res.Invalidated) != 0 || res.SlotsChanged || res.Revision != 0 || f.trainRevision(tr.trainID) != 0 {
			t.Fatalf("result = %+v, want nothing invalidated and revision 0", res)
		}
		for _, c := range tr.candidates {
			f.assertStates(map[uuid.UUID][2]string{c: {"building", ""}})
		}
	})
}

// TestReorderStep_NoChangeWriteSkips: a write reporting no change invalidates
// nothing and leaves the revision, even when the mutated entry holds a
// candidate under a rule-(b) cause.
func TestReorderStep_NoChangeWriteSkips(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "passed")
	var res stepResult
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = reorderStep(context.Background(), tx, mainBase(), tr.a, CauseHeadChanged, func(trainSnapshot) (bool, error) { return false, nil })
		return err
	}); err != nil {
		t.Fatalf("reorderStep: %v", err)
	}
	if res.Changed || len(res.Invalidated) != 0 || res.Revision != 0 || f.trainRevision(tr.trainID) != 0 {
		t.Fatalf("result = %+v, want unchanged", res)
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candA: {"passed", ""}})
}

// TestReorderStep_ReservedCandidateKept: settling A, whose passed candidate
// holds an unresolved landing reservation, invalidates B and C and leaves A's
// candidate passed with its reservation unresolved.
func TestReorderStep_ReservedCandidateKept(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateLive, "passed")
	f.seedReservation(tr.candA)
	var res stepResult
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = reorderStep(context.Background(), tx, mainBase(), tr.a, CauseEntryDropped, func(trainSnapshot) (bool, error) {
			_, err := settleTx(context.Background(), tx, tr.a, StateDropped, ReasonBaseChanged)
			return true, err
		})
		return err
	}); err != nil {
		t.Fatalf("reorderStep: %v", err)
	}
	if got := invalidatedIDs(res.Invalidated); !slices.Equal(got, []uuid.UUID{tr.candB, tr.candC}) {
		t.Fatalf("invalidated = %v, want only B and C", got)
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candA: {"passed", ""}, tr.candB: {"invalidated", "entry_dropped"}})
	var unresolved int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM merge_queue_landing_reservations
WHERE candidate_id = $1 AND resolved_at IS NULL`, tr.candA).Scan(&unresolved); err != nil || unresolved != 1 {
		t.Fatalf("unresolved reservations on A = %d, %v; want 1", unresolved, err)
	}
}

// TestReorderStep_LandedFilterSettleKeepsSuffix: A is live with a LANDED
// candidate; its merged settle keeps B's and C's candidates (the landed
// filter on both snapshots), and a tail join invalidates nothing. Deleting
// the filter makes index 0 differ, invalidating B and C.
func TestReorderStep_LandedFilterSettleKeepsSuffix(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	a := f.seedTrainEntry(StateLive, 30*time.Second)
	b := f.seedTrainEntry(StateHeld, 20*time.Second)
	c := f.seedTrainEntry(StateHeld, 10*time.Second)
	f.seedCandidate(trainID, a, 1, "landed")
	candB := f.seedCandidate(trainID, b, 2, "passed")
	candC := f.seedCandidate(trainID, c, 3, "verifying")
	step := func(mutated uuid.UUID, cause InvalidationCause, write func(tx pgx.Tx) error) stepResult {
		t.Helper()
		var res stepResult
		if err := f.inTx(func(tx pgx.Tx) error {
			var err error
			res, err = reorderStep(context.Background(), tx, mainBase(), mutated, cause, func(trainSnapshot) (bool, error) { return true, write(tx) })
			return err
		}); err != nil {
			t.Fatalf("reorderStep(%s): %v", cause, err)
		}
		return res
	}
	d := f.seedTrainEntry(StateHeld, 5*time.Second)
	if res := step(d, CauseEntryJoined, func(pgx.Tx) error { return nil }); len(res.Invalidated) != 0 {
		t.Fatalf("tail join invalidated %v, want nothing", invalidatedIDs(res.Invalidated))
	}
	res := step(a, CauseEntryMerged, func(tx pgx.Tx) error {
		_, err := settleTx(context.Background(), tx, a, StateMerged, "")
		return err
	})
	if len(res.Invalidated) != 0 || res.SlotsChanged {
		t.Fatalf("landed settle = %+v, want nothing invalidated and unchanged slots", res)
	}
	f.assertStates(map[uuid.UUID][2]string{candB: {"passed", ""}, candC: {"verifying", ""}})
}

// TestInvalidateAllTx_KeepsReserved: every unreserved live candidate goes
// with the cause and the revision bumps; a base with no train row does
// nothing; an unknown cause is refused before SQL.
func TestInvalidateAllTx_KeepsReserved(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateLive, "passed")
	f.seedReservation(tr.candA)
	var res stepResult
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = invalidateAllTx(context.Background(), tx, mainBase(), CauseTrainStopped)
		return err
	}); err != nil {
		t.Fatalf("invalidateAllTx: %v", err)
	}
	if got := invalidatedIDs(res.Invalidated); !slices.Equal(got, []uuid.UUID{tr.candB, tr.candC}) || res.Revision != 1 {
		t.Fatalf("invalidate-all = %v at revision %d, want B and C at revision 1", got, res.Revision)
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candA: {"passed", ""}, tr.candC: {"invalidated", "train_stopped"}})

	other := Base{Repo: testRepo, BaseRef: "release"}
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = invalidateAllTx(context.Background(), tx, other, CauseDepthChanged)
		return err
	}); err != nil || res.Found || res.Changed {
		t.Fatalf("invalidate-all with no train row = %+v, %v; want nothing", res, err)
	}
	if err := f.inTx(func(tx pgx.Tx) error {
		_, err := invalidateAllTx(context.Background(), tx, mainBase(), "landed")
		return err
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalidate-all with an unknown cause = %v, want ErrInvalidRequest", err)
	}
	if f.trainRevision(tr.trainID) != 1 {
		t.Fatalf("revision = %d after refused calls, want 1", f.trainRevision(tr.trainID))
	}
}

// TestReorderStep_RefusesUnknownCause: an unknown cause is ErrInvalidRequest
// and the write never runs.
func TestReorderStep_RefusesUnknownCause(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	called := false
	err := f.inTx(func(tx pgx.Tx) error {
		_, err := reorderStep(context.Background(), tx, mainBase(), tr.a, "rebased", func(trainSnapshot) (bool, error) {
			called = true
			return true, nil
		})
		return err
	})
	if !errors.Is(err, ErrInvalidRequest) || called {
		t.Fatalf("reorderStep(unknown cause) = %v, write called %v; want ErrInvalidRequest and no write", err, called)
	}
}

// TestCommitInvalidationTx_RefusesAMissedRow: a selected candidate that is no
// longer live (a writer outside the base lock) fails the step instead of
// reporting an invalidation that did not happen.
func TestCommitInvalidationTx_RefusesAMissedRow(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	f.exec(`UPDATE merge_queue_candidates SET state = 'invalidated', invalidation_cause = 'branch_missing', invalidated_at = clock_timestamp() WHERE id = $1`, tr.candB)
	err := f.inTx(func(tx pgx.Tx) error {
		t0, _, err := trainRowTx(context.Background(), tx, mainBase())
		if err != nil {
			return err
		}
		_, err = commitInvalidationTx(context.Background(), tx, t0,
			[]poolCandidate{{ID: tr.candB, EntryID: tr.b}, {ID: tr.candC, EntryID: tr.c}}, CausePromoted, true)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "invalidated 1 of 2") {
		t.Fatalf("commitInvalidationTx over a missed row = %v, want the 1-of-2 refusal", err)
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candC: {"building", ""}})
	if f.trainRevision(tr.trainID) != 0 {
		t.Fatal("a refused commit bumped the revision")
	}
}

// TestCommitInvalidationTx_ScopesWritesToTheTrainAccount: both writes carry
// the train's account predicate beside the id. A Train naming another account
// over this untenanted train's ids is a refused miss: the candidate write
// matches 0 of 1, and a bump-only commit finds no train row. Nothing changes.
func TestCommitInvalidationTx_ScopesWritesToTheTrainAccount(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	forged := func(tx pgx.Tx) (Train, error) {
		t0, _, err := trainRowTx(context.Background(), tx, mainBase())
		t0.Base.AccountID = uuid.New().String()
		return t0, err
	}
	err := f.inTx(func(tx pgx.Tx) error {
		t0, err := forged(tx)
		if err != nil {
			return err
		}
		_, err = commitInvalidationTx(context.Background(), tx, t0, []poolCandidate{{ID: tr.candB, EntryID: tr.b}}, CausePromoted, false)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "invalidated 0 of 1") {
		t.Fatalf("commitInvalidationTx(another account's candidate) = %v, want the 0-of-1 refusal", err)
	}
	err = f.inTx(func(tx pgx.Tx) error {
		t0, err := forged(tx)
		if err != nil {
			return err
		}
		_, err = commitInvalidationTx(context.Background(), tx, t0, nil, CausePromoted, true)
		return err
	})
	if !errors.Is(err, pgx.ErrNoRows) || !strings.Contains(err.Error(), "bump train revision") {
		t.Fatalf("commitInvalidationTx(bump another account's train) = %v, want the no-row refusal", err)
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candB: {"building", ""}})
	if f.trainRevision(tr.trainID) != 0 {
		t.Fatal("a cross-account commit bumped the revision")
	}
}

// captureHandler records slog records.
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

// TestRunInvalidationHook_HooklessInvalidatesAndWarns is approval condition
// 6: with no hook installed the SQL-seeded candidates are still invalidated,
// the mutation commits, and ONE warning names the count and the cause.
// Turning the hookless branch into a refusal reddens the commit; deleting the
// warning reddens the record count.
func TestRunInvalidationHook_HooklessInvalidatesAndWarns(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	h := &captureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	err := f.inTx(func(tx pgx.Tx) error {
		res, err := reorderStep(context.Background(), tx, mainBase(), tr.c, CausePromoted, func(trainSnapshot) (bool, error) {
			_, err := tx.Exec(context.Background(), promoteAheadSQL, tr.c, tr.b)
			return true, err
		})
		if err != nil {
			return err
		}
		return runInvalidationHook(context.Background(), tx, nil, mainBase(), res.Revision, res.Invalidated)
	})
	if err != nil {
		t.Fatalf("hookless mutation = %v, want it to commit", err)
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candA: {"building", ""}, tr.candB: {"invalidated", "promoted"}, tr.candC: {"invalidated", "promoted"}})
	h.mu.Lock()
	defer h.mu.Unlock()
	var warns []slog.Record
	for _, r := range h.records {
		if r.Level == slog.LevelWarn && strings.Contains(r.Message, "no invalidation hook") {
			warns = append(warns, r)
		}
	}
	if len(warns) != 1 {
		t.Fatalf("hookless warnings = %d, want exactly 1", len(warns))
	}
	attrs := map[string]string{}
	warns[0].Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.String(); return true })
	if attrs["count"] != "2" || attrs["cause"] != "promoted" {
		t.Fatalf("warning attrs = %v, want count 2 and cause promoted", attrs)
	}
}

// TestRunInvalidationHook_RunsInTxAndErrorRollsBack: the hook sees the
// invalidation through its own transaction; its error wraps
// ErrInvalidationUnrecorded and rolls the order write, the candidate states
// and the revision back; an empty set never calls the hook.
func TestRunInvalidationHook_RunsInTxAndErrorRollsBack(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	hookErr := errors.New("audit append failed")
	var calls int
	var sawState string
	var sawRevision int64
	var sawSet []uuid.UUID
	hook := func(ctx context.Context, tx pgx.Tx, base Base, revision int64, invalidated []Invalidation) error {
		calls++
		sawRevision, sawSet = revision, invalidatedIDs(invalidated)
		if err := tx.QueryRow(ctx, `SELECT state FROM merge_queue_candidates WHERE id = $1`, tr.candB).Scan(&sawState); err != nil {
			return err
		}
		return hookErr
	}
	err := f.inTx(func(tx pgx.Tx) error {
		res, err := reorderStep(context.Background(), tx, mainBase(), tr.c, CausePromoted, func(trainSnapshot) (bool, error) {
			_, err := tx.Exec(context.Background(), promoteAheadSQL, tr.c, tr.b)
			return true, err
		})
		if err != nil {
			return err
		}
		return runInvalidationHook(context.Background(), tx, hook, mainBase(), res.Revision, res.Invalidated)
	})
	if !errors.Is(err, ErrInvalidationUnrecorded) || !errors.Is(err, hookErr) {
		t.Fatalf("hook error = %v, want ErrInvalidationUnrecorded wrapping the hook's error", err)
	}
	if calls != 1 || sawState != "invalidated" || sawRevision != 1 || !slices.Equal(sawSet, []uuid.UUID{tr.candB, tr.candC}) {
		t.Fatalf("hook calls %d saw state %q revision %d set %v; want one in-tx call over B and C at revision 1", calls, sawState, sawRevision, sawSet)
	}
	if !f.orderKeyNull(tr.c) || f.trainRevision(tr.trainID) != 0 {
		t.Fatal("the rolled-back mutation left its order_key or revision")
	}
	for _, c := range tr.candidates {
		f.assertStates(map[uuid.UUID][2]string{c: {"building", ""}})
	}
	if err := f.inTx(func(tx pgx.Tx) error { return runInvalidationHook(context.Background(), tx, hook, mainBase(), 1, nil) }); err != nil || calls != 1 {
		t.Fatalf("empty set = %v with %d hook calls, want nil and no call", err, calls)
	}
}

// TestEnsureTrainAndReads: ensureTrainTx is idempotent and an untenanted
// train is distinct from a tenanted one on the same repo and base; Train and
// TrainOrder read them back, TrainOrder deriving the slots (revision 0 and
// derived slots with no train row).
func TestEnsureTrainAndReads(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.seedTrainEntry(StateLive, 30*time.Second)
	b := f.seedTrainEntry(StateHeld, 20*time.Second)
	if rev, slots, err := f.store.TrainOrder(ctx, mainBase()); err != nil || rev != 0 || !slices.Equal(slotPairs(slots), slotPairs(chain(a, b))) {
		t.Fatalf("TrainOrder with no row = %d, %v, %v; want revision 0 and [A, B]", rev, slotPairs(slots), err)
	}
	if _, found, err := f.store.Train(ctx, mainBase()); found || err != nil {
		t.Fatalf("Train with no row = found %v, %v; want not found", found, err)
	}
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "mq-"+acct.String())
	tenanted := Base{AccountID: acct.String(), Repo: testRepo, BaseRef: "main"}
	var first, again, ten Train
	if err := f.inTx(func(tx pgx.Tx) error {
		var err error
		if first, err = ensureTrainTx(ctx, tx, mainBase()); err != nil {
			return err
		}
		if again, err = ensureTrainTx(ctx, tx, mainBase()); err != nil {
			return err
		}
		ten, err = ensureTrainTx(ctx, tx, tenanted)
		return err
	}); err != nil {
		t.Fatalf("ensureTrainTx: %v", err)
	}
	if first.ID != again.ID || first.ID == ten.ID || f.countTrains() != 2 {
		t.Fatalf("trains = %s, %s, %s (count %d); want one untenanted row reused and a distinct tenanted row", first.ID, again.ID, ten.ID, f.countTrains())
	}
	if ten.Base != tenanted || first.Base != mainBase() || first.Stopped || first.Revision != 0 {
		t.Fatalf("ensured trains = %+v / %+v, want fresh rows keyed on their bases", first, ten)
	}
	candB := f.seedCandidate(first.ID, b, 2, "building")
	f.exec(`UPDATE merge_queue_trains SET revision = 7 WHERE id = $1`, first.ID)
	got, found, err := f.store.Train(ctx, mainBase())
	if err != nil || !found || got.ID != first.ID || got.Revision != 7 {
		t.Fatalf("Train = %+v, %v, %v; want the untenanted row at revision 7", got, found, err)
	}
	rev, slots, err := f.store.TrainOrder(ctx, mainBase())
	if err != nil || rev != 7 || len(slots) != 2 || slots[1].LiveCandidateID != candB || slots[1].PredecessorEntryID != a ||
		slots[0].LiveCandidateID != uuid.Nil || slots[0].HeadSHA != "h-"+a.String() {
		t.Fatalf("TrainOrder = %d, %+v, %v; want revision 7 and B's candidate behind A", rev, slots, err)
	}
	if rev, slots, err := f.store.TrainOrder(ctx, tenanted); err != nil || rev != 0 || len(slots) != 0 {
		t.Fatalf("tenanted TrainOrder = %d, %v, %v; want revision 0 and no slots", rev, slots, err)
	}
	if _, _, err := f.store.Train(ctx, Base{Repo: testRepo}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Train(invalid base) = %v, want ErrInvalidRequest", err)
	}
	if _, _, err := f.store.TrainOrder(ctx, Base{BaseRef: "main"}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("TrainOrder(invalid base) = %v, want ErrInvalidRequest", err)
	}
}
