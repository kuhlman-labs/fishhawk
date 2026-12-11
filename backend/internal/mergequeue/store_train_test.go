package mergequeue

// store_train_test.go pins the store's order-mutation wiring into the
// speculative train (ADR-150 D4, D6, D7; #5646): one test per order-changing
// write, the landed filter through the store, the conflict-hold clear on
// every settle path, admission's candidate-epoch rebind, the hook's
// in-transaction contract and rollback, the base-lock serialization, and the
// promote rule behind a protected head. Bad state is seeded by construction
// (reorder_test.go's fixtures), never through the control under test.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// hookCall is one InvalidationHook call: the set, plus each candidate's
// state read through the HOOK'S OWN transaction (proving it runs in-tx).
type hookCall struct {
	base     Base
	revision int64
	ids      []uuid.UUID
	causes   []InvalidationCause
	inTx     []string
}

// hookCapture is a capturing InvalidationHook: it records every call, parks
// on the first call when park is set, and fails with err when set.
type hookCapture struct {
	mu      sync.Mutex
	calls   []hookCall
	err     error
	park    chan struct{} // closed by the hook when it parks
	release chan struct{}
}

func (h *hookCapture) hook(ctx context.Context, tx pgx.Tx, base Base, rev int64, invs []Invalidation) error {
	c := hookCall{base: base, revision: rev}
	for _, inv := range invs {
		var st string
		if err := tx.QueryRow(ctx, `SELECT state FROM merge_queue_candidates WHERE id = $1`, inv.CandidateID).Scan(&st); err != nil {
			return err
		}
		c.ids, c.causes, c.inTx = append(c.ids, inv.CandidateID), append(c.causes, inv.Cause), append(c.inTx, st)
	}
	h.mu.Lock()
	h.calls = append(h.calls, c)
	park := h.park
	first := len(h.calls) == 1
	h.mu.Unlock()
	if park != nil && first {
		close(park)
		<-h.release
	}
	return h.err
}

func (h *hookCapture) all() []hookCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// hooked returns a store on the fixture pool with a capturing hook.
func (f *fixture) hooked() (*PostgresStore, *hookCapture) {
	h := &hookCapture{}
	return NewPostgresStore(f.pool, WithInvalidationHook(h.hook)), h
}

// sameSet reports whether got and want hold the same ids.
func sameSet(got, want []uuid.UUID) bool {
	g, w := slices.Clone(got), slices.Clone(want)
	slices.SortFunc(g, func(a, b uuid.UUID) int { return compareUUID(a, b) })
	slices.SortFunc(w, func(a, b uuid.UUID) int { return compareUUID(a, b) })
	return slices.Equal(g, w)
}

func compareUUID(a, b uuid.UUID) int {
	for i := range a {
		if a[i] != b[i] {
			return int(a[i]) - int(b[i])
		}
	}
	return 0
}

// expectHook asserts the hook was called once (want non-empty) or never
// (want empty), with exactly want, every cause cause, every candidate already
// invalidated inside the hook's transaction; and that res carries the same
// set.
func (f *fixture) expectHook(h *hookCapture, res []Invalidation, cause InvalidationCause, want ...uuid.UUID) {
	f.t.Helper()
	calls := h.all()
	if len(want) == 0 {
		if len(calls) != 0 || len(res) != 0 {
			f.t.Fatalf("hook calls = %+v, result = %+v; want no invalidation", calls, res)
		}
		return
	}
	if len(calls) != 1 {
		f.t.Fatalf("hook calls = %+v, want exactly one", calls)
	}
	c := calls[0]
	if !sameSet(c.ids, want) {
		f.t.Fatalf("hook invalidated %v, want %v", c.ids, want)
	}
	for i := range c.ids {
		if c.causes[i] != cause || c.inTx[i] != "invalidated" {
			f.t.Fatalf("hook entry %d = (cause %q, in-tx state %q), want (%q, invalidated)", i, c.causes[i], c.inTx[i], cause)
		}
	}
	if res != nil && !sameSet(invalidatedIDs(res), want) {
		f.t.Fatalf("result Invalidated = %v, want %v", invalidatedIDs(res), want)
	}
	for _, id := range want {
		if st, got := f.candidateState(id); st != "invalidated" || got != string(cause) {
			f.t.Fatalf("committed candidate %s = (%q, %q), want (invalidated, %q)", id, st, got, cause)
		}
	}
}

// expectLive asserts each candidate is committed in a live state.
func (f *fixture) expectLive(ids ...uuid.UUID) {
	f.t.Helper()
	for _, id := range ids {
		if st, _ := f.candidateState(id); st == "invalidated" {
			f.t.Fatalf("candidate %s is invalidated, want it kept", id)
		}
	}
}

func (f *fixture) runOf(entryID uuid.UUID) uuid.UUID { f.t.Helper(); return f.entry(entryID).RunID }

func noRecord(t *testing.T) func(context.Context, pgx.Tx, Promotion) error {
	return func(context.Context, pgx.Tx, Promotion) error { t.Fatalf("Record called"); return nil }
}

func okRecord(context.Context, pgx.Tx, Promotion) error { return nil }

func (f *fixture) promote(s *PostgresStore, entryID uuid.UUID) Promotion {
	f.t.Helper()
	p, err := s.Promote(context.Background(), PromoteRequest{RunID: f.runOf(entryID), Record: okRecord})
	if err != nil {
		f.t.Fatalf("Promote(%s): %v", entryID, err)
	}
	return p
}

// heldOrder is the base's unmarked held entries in queue order.
func (f *fixture) heldOrder() []uuid.UUID {
	f.t.Helper()
	list, err := f.store.ListForBase(context.Background(), mainBase())
	if err != nil {
		f.t.Fatalf("ListForBase: %v", err)
	}
	out := []uuid.UUID{}
	for _, e := range list {
		if e.State == StateHeld && !e.Yielded() {
			out = append(out, e.ID)
		}
	}
	return out
}

// ---- Enqueue ----

func TestReorder_EnqueueInsertTailInvalidatesNothing(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	s, h := f.hooked()
	res, err := s.Enqueue(context.Background(), EnqueueRequest{RunID: f.run(), BaseRef: "main", HeadSHA: "d"})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	f.expectHook(h, res.Invalidated, CauseEntryJoined)
	f.expectLive(tr.candidates...)
	if rev := f.trainRevision(tr.trainID); rev != 1 {
		t.Fatalf("revision = %d, want 1 (the slot list grew)", rev)
	}
}

func TestReorder_EnqueueBaseChangeInvalidatesOldBase(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	// The drop must also clear a conflict hold behind B (approval condition 3).
	held := f.seedTrainEntry(StateHeld, 5*time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET train_conflict_at = clock_timestamp() WHERE id = $1`, held)
	s, h := f.hooked()
	res, err := s.Enqueue(context.Background(), EnqueueRequest{RunID: f.runOf(tr.b), BaseRef: "release", HeadSHA: "h"})
	if err != nil || res.Outcome != EnqueueBaseChanged {
		t.Fatalf("Enqueue = %+v, %v; want a base change", res, err)
	}
	f.expectHook(h, res.Invalidated, CauseBaseChanged, tr.candB, tr.candC)
	f.expectLive(tr.candA)
	if got := h.all()[0].base; got != mainBase() {
		t.Fatalf("hook base = %+v, want the OLD base main", got)
	}
	if f.entry(held).TrainConflictAt != nil {
		t.Fatalf("conflict hold behind the base-change drop was not cleared")
	}
}

func TestReorder_EnqueueReanchorArmYieldMark(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	s, h := f.hooked()
	res, err := s.Enqueue(context.Background(), EnqueueRequest{RunID: f.runOf(tr.b), BaseRef: "main", HeadSHA: "h-" + tr.b.String(),
		Yield: &YieldMarker{Reason: "forge_approval_absent"}})
	if err != nil || !res.Marked || res.AnchorChanged {
		t.Fatalf("Enqueue = %+v, %v; want a same-anchor mark", res, err)
	}
	f.expectHook(h, res.Invalidated, CauseEntryYielded, tr.candB, tr.candC)
	f.expectLive(tr.candA)
}

func TestReorder_EnqueueReanchorArmHeadChange(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	s, h := f.hooked()
	res, err := s.Enqueue(context.Background(), EnqueueRequest{RunID: f.runOf(tr.b), BaseRef: "main", HeadSHA: "moved"})
	if err != nil || !res.AnchorChanged {
		t.Fatalf("Enqueue = %+v, %v; want a moved anchor", res, err)
	}
	f.expectHook(h, res.Invalidated, CauseHeadChanged, tr.candB, tr.candC)
	f.expectLive(tr.candA)
}

// ---- Settle, SettleAt ----

func TestReorder_SettleInvalidatesSuffix(t *testing.T) {
	for _, tc := range []struct {
		state State
		cause InvalidationCause
	}{{StateMerged, CauseEntryMerged}, {StateEjected, CauseEntryEjected}, {StateDropped, CauseEntryDropped}} {
		t.Run(string(tc.state), func(t *testing.T) {
			f := newFixture(t)
			tr := f.abc(StateHeld, "building")
			s, h := f.hooked()
			reason := ""
			if tc.state != StateMerged {
				reason = "pr_closed"
			}
			res, err := s.Settle(context.Background(), tr.b, tc.state, reason)
			if err != nil || !res.Settled {
				t.Fatalf("Settle = %+v, %v", res, err)
			}
			f.expectHook(h, res.Invalidated, tc.cause, tr.candB, tr.candC)
			f.expectLive(tr.candA)
		})
	}
}

// TestReorder_SettleAtInvalidatesSuffix: SettleAt requires a LIVE entry, so
// the mutated entry is the live head A (approval condition 4).
func TestReorder_SettleAtInvalidatesSuffix(t *testing.T) {
	for _, tc := range []struct {
		state State
		cause InvalidationCause
	}{{StateMerged, CauseEntryMerged}, {StateEjected, CauseEntryEjected}, {StateDropped, CauseEntryDropped}} {
		t.Run(string(tc.state), func(t *testing.T) {
			f := newFixture(t)
			tr := f.abc(StateLive, "building")
			s, h := f.hooked()
			reason := ""
			if tc.state != StateMerged {
				reason = "verify_failed"
			}
			res, err := s.SettleAt(context.Background(), tr.a, f.entry(tr.a).AdmissionEpoch, tc.state, reason)
			if err != nil || !res.Settled {
				t.Fatalf("SettleAt = %+v, %v", res, err)
			}
			f.expectHook(h, res.Invalidated, tc.cause, tr.candA, tr.candB, tr.candC)
		})
	}
}

// TestReorder_SettleClearsConflictHoldBehindOnly: a settle clears the hold of
// every held entry BEHIND it in (effective key, id) order, yielded entries
// included (approval condition 3), and never one ahead of it.
func TestReorder_SettleClearsConflictHoldBehindOnly(t *testing.T) {
	setup := func(t *testing.T) (*fixture, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
		f := newFixture(t)
		f.seedTrainRow(mainBase())
		a := f.seedTrainEntry(StateHeld, 40*time.Second)
		y := f.seedTrainEntry(StateHeld, 30*time.Second) // yielded, keyed ahead of B
		b := f.seedTrainEntry(StateHeld, 20*time.Second)
		d := f.seedTrainEntry(StateHeld, 10*time.Second)
		f.exec(`UPDATE merge_candidate_queue_entries SET merge_intent_at = clock_timestamp() WHERE id = $1`, y)
		f.markYielded(y, "forge_approval_absent", 0)
		f.exec(`UPDATE merge_candidate_queue_entries SET train_conflict_at = clock_timestamp() WHERE id = $1`, b)
		return f, a, y, b, d
	}
	held := func(f *fixture, id uuid.UUID) bool { return f.entry(id).TrainConflictAt != nil }
	ctx := context.Background()

	t.Run("settle behind keeps the hold", func(t *testing.T) {
		f, _, _, b, d := setup(t)
		if _, err := f.store.Settle(ctx, d, StateDropped, "pr_closed"); err != nil {
			t.Fatalf("Settle(D): %v", err)
		}
		if !held(f, b) {
			t.Fatalf("settling D (behind B) cleared B's hold")
		}
	})
	t.Run("settle ahead clears the hold", func(t *testing.T) {
		f, a, _, b, _ := setup(t)
		if _, err := f.store.Settle(ctx, a, StateDropped, "pr_closed"); err != nil {
			t.Fatalf("Settle(A): %v", err)
		}
		if held(f, b) {
			t.Fatalf("settling A (ahead of B) kept B's hold")
		}
	})
	t.Run("settle of a yielded entry ahead clears the hold", func(t *testing.T) {
		f, _, y, b, _ := setup(t)
		if _, err := f.store.Settle(ctx, y, StateDropped, "pr_closed"); err != nil {
			t.Fatalf("Settle(Y): %v", err)
		}
		if held(f, b) {
			t.Fatalf("settling yielded Y (ahead of B) kept B's hold")
		}
	})
	t.Run("withdraw intent ahead clears the hold", func(t *testing.T) {
		f, _, y, b, _ := setup(t)
		if _, err := f.store.WithdrawIntent(ctx, WithdrawIntentRequest{RunID: f.runOf(y),
			Record: func(context.Context, pgx.Tx, Withdrawal) error { return nil }}); err != nil {
			t.Fatalf("WithdrawIntent(Y): %v", err)
		}
		if held(f, b) {
			t.Fatalf("withdrawing yielded Y (ahead of B) kept B's hold")
		}
	})
	t.Run("settle of the live entry clears the hold", func(t *testing.T) {
		f, a, _, b, _ := setup(t)
		f.exec(`UPDATE merge_candidate_queue_entries SET state = 'live', phase = 'verifying', admitted_at = clock_timestamp(),
  order_key = clock_timestamp() WHERE id = $1`, a) // keyed BEHIND B, but live sorts first
		if _, err := f.store.Settle(ctx, a, StateMerged, ""); err != nil {
			t.Fatalf("Settle(live A): %v", err)
		}
		if held(f, b) {
			t.Fatalf("settling the live entry kept B's hold")
		}
	})
}

// ---- Unadmit, UnadmitPassed ----

// TestReorder_UnadmitAndUnadmitPassed: entry_unadmitted is NOT a rule (b)
// cause (approval condition 7): an unadmit that leaves the order unchanged
// invalidates nothing; one that re-sorts behind a promoted held entry
// invalidates the changed suffix.
func TestReorder_UnadmitAndUnadmitPassed(t *testing.T) {
	ctx := context.Background()
	for _, passed := range []bool{false, true} {
		call := func(s *PostgresStore, id uuid.UUID, epoch int64) (Entry, error) {
			if passed {
				return s.UnadmitPassed(ctx, id, epoch)
			}
			return s.Unadmit(ctx, id, epoch)
		}
		name := "Unadmit"
		if passed {
			name = "UnadmitPassed"
		}
		t.Run(name+"/order unchanged", func(t *testing.T) {
			f := newFixture(t)
			tr := f.abc(StateLive, "building")
			f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'passed' WHERE id = $1`, tr.a)
			s, h := f.hooked()
			if _, err := call(s, tr.a, f.entry(tr.a).AdmissionEpoch); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			f.expectHook(h, nil, CauseEntryUnadmitted)
			f.expectLive(tr.candidates...)
			if rev := f.trainRevision(tr.trainID); rev != 0 {
				t.Fatalf("revision = %d, want 0 (the slot list is unchanged)", rev)
			}
		})
		t.Run(name+"/re-sorted behind a promoted entry", func(t *testing.T) {
			f := newFixture(t)
			tr := f.abc(StateLive, "building")
			f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'passed' WHERE id = $1`, tr.a)
			p := f.seedTrainEntry(StateHeld, 5*time.Second)
			f.exec(promoteAheadSQL, p, tr.a)
			s, h := f.hooked()
			if _, err := call(s, tr.a, f.entry(tr.a).AdmissionEpoch); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			f.expectHook(h, nil, CauseEntryUnadmitted, tr.candidates...)
		})
	}
}

// ---- Yield, YieldPassed, ClearYield ----

func TestReorder_YieldAndYieldPassed(t *testing.T) {
	ctx := context.Background()
	for _, passed := range []bool{false, true} {
		f := newFixture(t)
		tr := f.abc(StateLive, "building")
		f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'passed' WHERE id = $1`, tr.a)
		s, h := f.hooked()
		m := YieldMarker{Reason: "forge_approval_absent"}
		var err error
		if passed {
			_, err = s.YieldPassed(ctx, tr.a, f.entry(tr.a).AdmissionEpoch, m)
		} else {
			_, err = s.Yield(ctx, tr.a, f.entry(tr.a).AdmissionEpoch, m)
		}
		if err != nil {
			t.Fatalf("yield (passed=%v): %v", passed, err)
		}
		f.expectHook(h, nil, CauseEntryYielded, tr.candidates...)
	}
}

func TestReorder_ClearYieldRejoin(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	y := f.seedTrainEntry(StateHeld, 25*time.Second) // keyed between A and B
	f.markYielded(y, "forge_approval_absent", 0)
	ye := f.entry(y)
	s, h := f.hooked()
	if _, err := s.ClearYield(context.Background(), y, ye.AnchoredHeadSHA, ye.YieldRevision, false); err != nil {
		t.Fatalf("ClearYield: %v", err)
	}
	f.expectHook(h, nil, CauseYieldCleared, tr.candB, tr.candC)
	f.expectLive(tr.candA)
}

// ---- WithdrawIntent ----

// TestReorder_WithdrawIntentInvalidatesMutatedEntry: the withdrawn entry is
// yielded (no slot), so the order diff is empty; only the withdraw path's
// reorderStep invalidates its own live candidate.
func TestReorder_WithdrawIntentInvalidatesMutatedEntry(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	y := f.seedTrainEntry(StateHeld, 5*time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET merge_intent_at = clock_timestamp() WHERE id = $1`, y)
	f.markYielded(y, "forge_approval_absent", 0)
	candY := f.seedCandidate(tr.trainID, y, 4, "building")
	s, h := f.hooked()
	w, err := s.WithdrawIntent(context.Background(), WithdrawIntentRequest{RunID: f.runOf(y),
		Record: func(_ context.Context, _ pgx.Tx, w Withdrawal) error {
			if len(w.Invalidated) != 1 || len(h.all()) != 1 {
				t.Errorf("Record saw Invalidated %v and %d hook calls, want the hook to run first", w.Invalidated, len(h.all()))
			}
			return nil
		}})
	if err != nil {
		t.Fatalf("WithdrawIntent: %v", err)
	}
	f.expectHook(h, w.Invalidated, CauseIntentWithdrawn, candY)
	f.expectLive(tr.candidates...)
}

// ---- Reanchor, ReanchorAt, ReanchorYielded ----

func TestReorder_ReanchorReanchorAtReanchorYielded(t *testing.T) {
	ctx := context.Background()
	t.Run("Reanchor moved head", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateHeld, "building")
		s, h := f.hooked()
		if _, err := s.Reanchor(ctx, tr.b, "moved", ""); err != nil {
			t.Fatalf("Reanchor: %v", err)
		}
		f.expectHook(h, nil, CauseHeadChanged, tr.candB, tr.candC)
		f.expectLive(tr.candA)
	})
	t.Run("Reanchor unchanged anchor", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateHeld, "building")
		s, h := f.hooked()
		if _, err := s.Reanchor(ctx, tr.b, "h-"+tr.b.String(), ""); err != nil {
			t.Fatalf("Reanchor: %v", err)
		}
		f.expectHook(h, nil, CauseHeadChanged)
		f.expectLive(tr.candidates...)
		if rev := f.trainRevision(tr.trainID); rev != 0 {
			t.Fatalf("revision = %d, want 0", rev)
		}
	})
	t.Run("Reanchor base-only move", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateHeld, "building")
		s, h := f.hooked()
		e, err := s.Reanchor(ctx, tr.b, "h-"+tr.b.String(), "new-base")
		if err != nil || e.AnchoredBaseSHA != "new-base" {
			t.Fatalf("Reanchor = %+v, %v; want the base sha written", e, err)
		}
		f.expectHook(h, nil, CauseHeadChanged)
		f.expectLive(tr.candidates...)
	})
	t.Run("ReanchorAt live head", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateLive, "building")
		s, h := f.hooked()
		if _, err := s.ReanchorAt(ctx, tr.a, f.entry(tr.a).AdmissionEpoch, "moved", ""); err != nil {
			t.Fatalf("ReanchorAt: %v", err)
		}
		f.expectHook(h, nil, CauseHeadChanged, tr.candidates...)
	})
	t.Run("ReanchorYielded moved head", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateHeld, "building")
		y := f.seedTrainEntry(StateHeld, 5*time.Second)
		f.markYielded(y, "forge_approval_absent", 0)
		candY := f.seedCandidate(tr.trainID, y, 4, "building")
		ye := f.entry(y)
		s, h := f.hooked()
		if _, err := s.ReanchorYielded(ctx, y, ye.AnchoredHeadSHA, ye.YieldRevision, "moved", ""); err != nil {
			t.Fatalf("ReanchorYielded: %v", err)
		}
		f.expectHook(h, nil, CauseHeadChanged, candY)
		f.expectLive(tr.candidates...)
	})
	t.Run("ReanchorYielded unchanged head", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateHeld, "building")
		y := f.seedTrainEntry(StateHeld, 5*time.Second)
		f.markYielded(y, "forge_approval_absent", 0)
		candY := f.seedCandidate(tr.trainID, y, 4, "building")
		ye := f.entry(y)
		s, h := f.hooked()
		if _, err := s.ReanchorYielded(ctx, y, ye.AnchoredHeadSHA, ye.YieldRevision, ye.AnchoredHeadSHA, ""); err != nil {
			t.Fatalf("ReanchorYielded: %v", err)
		}
		f.expectHook(h, nil, CauseHeadChanged)
		f.expectLive(append(tr.candidates, candY)...)
	})
}

// ---- landed filter through the store ----

// landedHead is a train whose live head A holds a LANDED candidate, with B
// and C building behind it.
func (f *fixture) landedHead() abcTrain {
	f.t.Helper()
	tr := abcTrain{trainID: f.seedTrainRow(mainBase())}
	tr.a = f.seedTrainEntry(StateLive, 30*time.Second)
	tr.b = f.seedTrainEntry(StateHeld, 20*time.Second)
	tr.c = f.seedTrainEntry(StateHeld, 10*time.Second)
	tr.candA = f.seedCandidate(tr.trainID, tr.a, 1, "landed")
	tr.candB = f.seedCandidate(tr.trainID, tr.b, 2, "building")
	tr.candC = f.seedCandidate(tr.trainID, tr.c, 3, "building")
	return tr
}

func TestReorder_LandedFilterTailEnqueue(t *testing.T) {
	f := newFixture(t)
	tr := f.landedHead()
	s, h := f.hooked()
	res, err := s.Enqueue(context.Background(), EnqueueRequest{RunID: f.run(), BaseRef: "main", HeadSHA: "d"})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	f.expectHook(h, res.Invalidated, CauseEntryJoined)
	f.expectLive(tr.candB, tr.candC)
}

func TestReorder_LandedFilterSettleViaStoreKeepsSuffix(t *testing.T) {
	f := newFixture(t)
	tr := f.landedHead()
	s, h := f.hooked()
	res, err := s.SettleAt(context.Background(), tr.a, f.entry(tr.a).AdmissionEpoch, StateMerged, "")
	if err != nil || !res.Settled {
		t.Fatalf("SettleAt = %+v, %v", res, err)
	}
	f.expectHook(h, res.Invalidated, CauseEntryMerged)
	f.expectLive(tr.candB, tr.candC)
	if st, _ := f.candidateState(tr.candA); st != "landed" {
		t.Fatalf("landed candidate = %q, want landed untouched", st)
	}
}

// TestReorder_LandedFilterPromote (approval condition 1): in [A live with a
// landed unsettled candidate, B passed and reserved, D, C], promoting C
// leaves B ahead of C, B's candidate passed and reserved, and A's landed row
// untouched.
func TestReorder_LandedFilterPromote(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	a := f.seedTrainEntry(StateLive, 40*time.Second)
	b := f.seedTrainEntry(StateHeld, 30*time.Second)
	d := f.seedTrainEntry(StateHeld, 20*time.Second)
	c := f.seedTrainEntry(StateHeld, 10*time.Second)
	candA := f.seedCandidate(trainID, a, 1, "landed")
	candB := f.seedCandidate(trainID, b, 2, "passed")
	f.seedReservation(candB)
	candD := f.seedCandidate(trainID, d, 3, "building")
	candC := f.seedCandidate(trainID, c, 4, "building")
	s, h := f.hooked()
	p := f.promote(s, c)
	if !p.Changed || p.NewPosition != 2 {
		t.Fatalf("Promote = %+v, want changed to held position 2", p)
	}
	if got, want := f.heldOrder(), []uuid.UUID{b, c, d}; !slices.Equal(got, want) {
		t.Fatalf("held order = %v, want %v (B never displaced)", got, want)
	}
	f.expectHook(h, p.Invalidated, CausePromoted, candC, candD)
	if st, _ := f.candidateState(candB); st != "passed" {
		t.Fatalf("reserved candidate B = %q, want passed", st)
	}
	if n := f.countUnresolvedReservations(); n != 1 {
		t.Fatalf("unresolved reservations = %d, want 1", n)
	}
	if st, _ := f.candidateState(candA); st != "landed" || f.entry(b).Promoted() {
		t.Fatalf("landed A = %q, B promoted %v; want landed untouched and B's key unwritten", st, f.entry(b).Promoted())
	}
}

func (f *fixture) countUnresolvedReservations() int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM merge_queue_landing_reservations WHERE resolved_at IS NULL`).Scan(&n); err != nil {
		f.t.Fatalf("count reservations: %v", err)
	}
	return n
}

// ---- admission ----

// TestAdmitNext_RebindsWithoutInvalidating (approval condition 2): admission
// and its stale re-claim change no order, so a held entry's building
// candidate stays building and the revision is unchanged, and they REBIND the
// candidate's admission_epoch to the entry's new epoch in the same
// transaction.
func TestAdmitNext_RebindsWithoutInvalidating(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	a := f.seedTrainEntry(StateHeld, 30*time.Second)
	cand := f.seedCandidate(trainID, a, 1, "building")
	other := f.seedTrainEntry(StateHeld, 20*time.Second)
	invalidated := f.seedCandidate(trainID, other, 2, "building")
	f.exec(`UPDATE merge_queue_candidates SET state = 'invalidated', invalidation_cause = 'promoted', invalidated_at = clock_timestamp() WHERE id = $1`, invalidated)
	s, h := f.hooked()
	candEpoch := func(id uuid.UUID) int64 {
		var e int64
		if err := f.pool.QueryRow(context.Background(), `SELECT admission_epoch FROM merge_queue_candidates WHERE id = $1`, id).Scan(&e); err != nil {
			t.Fatalf("read candidate epoch: %v", err)
		}
		return e
	}
	adm, err := s.AdmitNext(context.Background(), mainBase())
	if err != nil || !adm.Admitted || adm.Entry.ID != a {
		t.Fatalf("AdmitNext = %+v, %v; want A admitted", adm, err)
	}
	if got := candEpoch(cand); got != adm.Entry.AdmissionEpoch || got == 0 {
		t.Fatalf("candidate epoch = %d, want rebound to %d", got, adm.Entry.AdmissionEpoch)
	}
	f.backdateStale(a)
	re, err := s.AdmitNext(context.Background(), mainBase())
	if err != nil || !re.Readmitted || re.Entry.AdmissionEpoch != adm.Entry.AdmissionEpoch+1 {
		t.Fatalf("re-claim = %+v, %v; want a stale re-claim", re, err)
	}
	if got := candEpoch(cand); got != re.Entry.AdmissionEpoch {
		t.Fatalf("candidate epoch after re-claim = %d, want rebound to %d", got, re.Entry.AdmissionEpoch)
	}
	if got := candEpoch(invalidated); got != 0 {
		t.Fatalf("invalidated candidate epoch = %d, want untouched 0", got)
	}
	f.expectHook(h, nil, CauseEntryJoined)
	f.expectLive(cand)
	if rev := f.trainRevision(trainID); rev != 0 {
		t.Fatalf("revision = %d, want 0", rev)
	}
}

// ---- hook contract ----

func TestReorder_HookErrorRollsBackMutation(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	s, h := f.hooked()
	h.err = errors.New("audit down")
	_, err := s.Promote(context.Background(), PromoteRequest{RunID: f.runOf(tr.c), Record: noRecord(t)})
	if !errors.Is(err, ErrInvalidationUnrecorded) {
		t.Fatalf("Promote err = %v, want ErrInvalidationUnrecorded", err)
	}
	if f.entry(tr.c).Promoted() {
		t.Fatalf("order_key written despite the hook error")
	}
	f.expectLive(tr.candidates...)
	if rev := f.trainRevision(tr.trainID); rev != 0 {
		t.Fatalf("revision = %d, want 0 (rolled back)", rev)
	}
}

// TestReorder_HooklessStoreInvalidates (approval condition 6): with no hook
// installed, an order mutation still invalidates and is never refused.
func TestReorder_HooklessStoreInvalidates(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	res, err := f.store.Settle(context.Background(), tr.b, StateDropped, "pr_closed")
	if err != nil || !res.Settled {
		t.Fatalf("hookless Settle = %+v, %v", res, err)
	}
	if !sameSet(invalidatedIDs(res.Invalidated), []uuid.UUID{tr.candB, tr.candC}) {
		t.Fatalf("Invalidated = %v, want B and C", invalidatedIDs(res.Invalidated))
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candB: {"invalidated", "entry_dropped"}, tr.candC: {"invalidated", "entry_dropped"}})
}

// TestReorder_ConcurrentMutationsSerialize: a Promote parked inside its hook
// holds the base lock, so a concurrent Settle waits on the advisory lock;
// once released, each candidate is invalidated exactly once across both hook
// sets and the revision rose by exactly 2.
func TestReorder_ConcurrentMutationsSerialize(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	s, h := f.hooked()
	h.park, h.release = make(chan struct{}), make(chan struct{})
	ctx := context.Background()
	promoteDone := make(chan error, 1)
	go func() {
		_, err := s.Promote(ctx, PromoteRequest{RunID: f.runOf(tr.c), Record: okRecord})
		promoteDone <- err
	}()
	select {
	case <-h.park:
	case <-time.After(10 * time.Second):
		t.Fatal("Promote never reached its hook")
	}
	settleDone := make(chan error, 1)
	go func() {
		_, err := s.Settle(ctx, tr.a, StateDropped, "pr_closed")
		settleDone <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
WHERE wait_event_type = 'Lock' AND wait_event = 'advisory' AND datname = current_database()`).Scan(&n); err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			close(h.release)
			t.Fatal("the Settle never waited on the advisory base lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(h.release)
	if err := <-promoteDone; err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if err := <-settleDone; err != nil {
		t.Fatalf("Settle: %v", err)
	}
	seen := map[uuid.UUID]int{}
	for _, c := range h.all() {
		for _, id := range c.ids {
			seen[id]++
		}
	}
	for _, id := range tr.candidates {
		if seen[id] != 1 {
			t.Fatalf("candidate %s invalidated %d times across %+v, want exactly once", id, seen[id], h.all())
		}
	}
	if rev := f.trainRevision(tr.trainID); rev != 2 {
		t.Fatalf("revision = %d, want 2", rev)
	}
}

// ---- promote ----

// TestReorder_PromoteInvalidatesFromNewPosition: in [A held with a candidate,
// B, C], promoting C gives [A, C, B]; B's and C's candidates are invalidated
// (C holds a candidate and is still promotable), A's survives with its
// order_key still NULL.
func TestReorder_PromoteInvalidatesFromNewPosition(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	s, h := f.hooked()
	p := f.promote(s, tr.c)
	if !p.Changed || p.OldPosition != 3 || p.NewPosition != 2 {
		t.Fatalf("Promote = %+v, want 3 → 2", p)
	}
	if got, want := f.heldOrder(), []uuid.UUID{tr.a, tr.c, tr.b}; !slices.Equal(got, want) {
		t.Fatalf("held order = %v, want %v", got, want)
	}
	f.expectHook(h, p.Invalidated, CausePromoted, tr.candB, tr.candC)
	f.expectLive(tr.candA)
	if f.entry(tr.a).Promoted() {
		t.Fatalf("position 1's order_key was written")
	}
}

// TestPromote_BehindBusyPositionOne: a held position 1 holding a candidate in
// any state but invalidated (or a reserved one) is never displaced; a live
// position 1 or one holding only an invalidated candidate is today's
// to-the-head promote.
func TestPromote_BehindBusyPositionOne(t *testing.T) {
	for _, tc := range []struct {
		name    string
		aState  State
		cand    string
		reserve bool
		wantPos int
		behind  bool
	}{
		{"building", StateHeld, "building", false, 2, true},
		{"passed", StateHeld, "passed", false, 2, true},
		{"failed", StateHeld, "failed", false, 2, true},
		{"landed", StateHeld, "landed", false, 2, true},
		{"reserved", StateHeld, "passed", true, 2, true},
		{"live", StateLive, "building", false, 1, false},
		{"invalidated only", StateHeld, "invalidated", false, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			trainID := f.seedTrainRow(mainBase())
			a := f.seedTrainEntry(tc.aState, 30*time.Second)
			b := f.seedTrainEntry(StateHeld, 20*time.Second)
			c := f.seedTrainEntry(StateHeld, 10*time.Second)
			if tc.cand == "invalidated" {
				id := f.seedCandidate(trainID, a, 1, "building")
				f.exec(`UPDATE merge_queue_candidates SET state = 'invalidated', invalidation_cause = 'promoted', invalidated_at = clock_timestamp() WHERE id = $1`, id)
			} else {
				id := f.seedCandidate(trainID, a, 1, tc.cand)
				if tc.reserve {
					f.seedReservation(id)
				}
			}
			s, _ := f.hooked()
			p := f.promote(s, c)
			if !p.Changed || p.NewPosition != tc.wantPos {
				t.Fatalf("Promote = %+v, want changed to position %d", p, tc.wantPos)
			}
			want := []uuid.UUID{c, a, b}
			if tc.behind {
				want = []uuid.UUID{a, c, b}
			} else if tc.aState == StateLive {
				want = []uuid.UUID{c, b}
			}
			if got := f.heldOrder(); !slices.Equal(got, want) {
				t.Fatalf("held order = %v, want %v", got, want)
			}
			if f.entry(a).Promoted() {
				t.Fatalf("position 1's order_key was written")
			}
		})
	}
}

// TestPromote_BehindDerivedHeadPastConflictHold (approval condition 1): with
// a conflict-held entry X at the queue head and B the derived train head
// holding a candidate, promoting C keeps C behind B.
func TestPromote_BehindDerivedHeadPastConflictHold(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	x := f.seedTrainEntry(StateHeld, 40*time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET train_conflict_at = clock_timestamp() WHERE id = $1`, x)
	b := f.seedTrainEntry(StateHeld, 30*time.Second)
	d := f.seedTrainEntry(StateHeld, 20*time.Second)
	c := f.seedTrainEntry(StateHeld, 10*time.Second)
	candB := f.seedCandidate(trainID, b, 1, "building")
	s, _ := f.hooked()
	p := f.promote(s, c)
	if !p.Changed || p.NewPosition != 3 {
		t.Fatalf("Promote = %+v, want changed to position 3", p)
	}
	if got, want := f.heldOrder(), []uuid.UUID{x, b, c, d}; !slices.Equal(got, want) {
		t.Fatalf("held order = %v, want %v (B never displaced)", got, want)
	}
	f.expectLive(candB)
}

// TestPromote_BehindReservedEntry: a reserved entry that is neither position
// 1 nor the derived head is protected too, so C goes behind the LAST
// protected entry.
func TestPromote_BehindReservedEntry(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	a := f.seedTrainEntry(StateHeld, 40*time.Second)
	r := f.seedTrainEntry(StateHeld, 30*time.Second)
	d := f.seedTrainEntry(StateHeld, 20*time.Second)
	c := f.seedTrainEntry(StateHeld, 10*time.Second)
	f.seedCandidate(trainID, a, 1, "building")
	candR := f.seedCandidate(trainID, r, 2, "passed")
	f.seedReservation(candR)
	s, _ := f.hooked()
	p := f.promote(s, c)
	if !p.Changed || p.NewPosition != 3 {
		t.Fatalf("Promote = %+v, want changed to position 3", p)
	}
	if got, want := f.heldOrder(), []uuid.UUID{a, r, c, d}; !slices.Equal(got, want) {
		t.Fatalf("held order = %v, want %v (reserved R never displaced)", got, want)
	}
	if st, _ := f.candidateState(candR); st != "passed" {
		t.Fatalf("reserved candidate = %q, want passed", st)
	}
}

func TestPromote_NoBusyHeadMovesToHead(t *testing.T) {
	f := newFixture(t)
	f.seedTrainRow(mainBase())
	a := f.seedTrainEntry(StateHeld, 30*time.Second)
	b := f.seedTrainEntry(StateHeld, 20*time.Second)
	c := f.seedTrainEntry(StateHeld, 10*time.Second)
	s, _ := f.hooked()
	p := f.promote(s, c)
	if !p.Changed || p.NewPosition != 1 {
		t.Fatalf("Promote = %+v, want changed to position 1", p)
	}
	if got, want := f.heldOrder(), []uuid.UUID{c, a, b}; !slices.Equal(got, want) {
		t.Fatalf("held order = %v, want %v", got, want)
	}
}

func TestPromote_NewestWinsBehindBusyHead(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	a := f.seedTrainEntry(StateHeld, 40*time.Second)
	b := f.seedTrainEntry(StateHeld, 30*time.Second)
	c := f.seedTrainEntry(StateHeld, 20*time.Second)
	d := f.seedTrainEntry(StateHeld, 10*time.Second)
	f.seedCandidate(trainID, a, 1, "building")
	s, _ := f.hooked()
	f.promote(s, c)
	f.promote(s, d)
	if got, want := f.heldOrder(), []uuid.UUID{a, d, c, b}; !slices.Equal(got, want) {
		t.Fatalf("held order = %v, want %v", got, want)
	}
}

func TestPromote_AlreadyDirectlyBehindBusyHeadNoop(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	a := f.seedTrainEntry(StateHeld, 30*time.Second)
	b := f.seedTrainEntry(StateHeld, 20*time.Second)
	f.seedTrainEntry(StateHeld, 10*time.Second)
	f.seedCandidate(trainID, a, 1, "building")
	s, h := f.hooked()
	p, err := s.Promote(context.Background(), PromoteRequest{RunID: f.runOf(b), Record: noRecord(t)})
	if err != nil || p.Changed || p.OldPosition != 2 || p.NewPosition != 2 {
		t.Fatalf("Promote = %+v, %v; want a 2/2 no-op", p, err)
	}
	if f.entry(b).Promoted() || f.trainRevision(trainID) != 0 || len(h.all()) != 0 {
		t.Fatalf("a no-op promote wrote state")
	}
}

// TestPromote_NoKeyRoomRefuses: A (busy) and B share one effective key and
// the fixed ids order C before A, so no key fits strictly between (A.key,
// A.id) and (B.key, B.id) for C: ErrPromoteNoRoom with nothing written.
func TestPromote_NoKeyRoomRefuses(t *testing.T) {
	f := newFixture(t)
	trainID := f.seedTrainRow(mainBase())
	a := uuid.MustParse("00000000-0000-0000-0000-00000000000a")
	b := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	c := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	f.seed(a, f.run(), StateHeld, 30*time.Second)
	f.seed(b, f.run(), StateHeld, 20*time.Second)
	f.seed(c, f.run(), StateHeld, 10*time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET enqueued_at = (SELECT enqueued_at FROM merge_candidate_queue_entries WHERE id = $1) WHERE id = $2`, a, b)
	candA := f.seedCandidate(trainID, a, 1, "building")
	s, h := f.hooked()
	_, err := s.Promote(context.Background(), PromoteRequest{RunID: f.runOf(c), Record: noRecord(t)})
	if !errors.Is(err, ErrPromoteNoRoom) {
		t.Fatalf("Promote err = %v, want ErrPromoteNoRoom", err)
	}
	if f.entry(c).Promoted() || f.entry(a).Promoted() || f.trainRevision(trainID) != 0 || len(h.all()) != 0 {
		t.Fatalf("a refused promote wrote state")
	}
	f.expectLive(candA)
	if got, want := f.heldOrder(), []uuid.UUID{a, b, c}; !slices.Equal(got, want) {
		t.Fatalf("held order = %v, want %v unchanged", got, want)
	}
}

// ---- Promote guard (#6019; README.md § "Promote guard") ----

// errGuardRefused is the test Guard's refusal.
var errGuardRefused = errors.New("test guard refused")

// guardCapture is a recording Guard: it counts calls, keeps the last
// PromoteCheck, and refuses when refuse reports true for the check.
type guardCapture struct {
	mu     sync.Mutex
	calls  int
	last   PromoteCheck
	refuse func(PromoteCheck) bool
}

func (g *guardCapture) guard(_ context.Context, _ pgx.Tx, c PromoteCheck) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.last = c
	if g.refuse != nil && g.refuse(c) {
		return errGuardRefused
	}
	return nil
}

func (g *guardCapture) snapshot() (int, PromoteCheck) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls, g.last
}

// TestPromote_GuardRefusalRollsBackInvalidation (A1): promoting C past B's
// VERIFYING candidate is the move TestReorder_PromoteInvalidatesFromNewPosition
// proves invalidates B. A Guard refusing on a non-empty Invalidated rolls the
// whole promotion back: the COMMITTED order is [A, B, C], C carries no order
// key, B's candidate is still verifying, the train revision is unchanged, and
// neither the invalidation hook nor Record ran. The guard's own view is
// asserted too, so moving its call above trainStep (an empty Invalidated, a
// nil verdict and a committed promote) is RED.
func TestPromote_GuardRefusalRollsBackInvalidation(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "verifying")
	rev := f.trainRevision(tr.trainID)
	s, h := f.hooked()
	g := &guardCapture{refuse: func(c PromoteCheck) bool { return len(c.Invalidated) > 0 }}
	_, err := s.Promote(context.Background(), PromoteRequest{RunID: f.runOf(tr.c), Record: noRecord(t), Guard: g.guard})
	if !errors.Is(err, errGuardRefused) {
		t.Fatalf("Promote err = %v, want the guard's refusal (wrapped)", err)
	}
	if got, want := f.heldOrder(), []uuid.UUID{tr.a, tr.b, tr.c}; !slices.Equal(got, want) {
		t.Fatalf("committed held order = %v, want %v (the refused promote rolled back)", got, want)
	}
	if f.entry(tr.c).Promoted() {
		t.Fatalf("C's order_key was committed by a refused promote")
	}
	if st, _ := f.candidateState(tr.candB); st != "verifying" {
		t.Fatalf("B's candidate = %q, want verifying (the in-flight pass stands)", st)
	}
	if got := f.trainRevision(tr.trainID); got != rev {
		t.Fatalf("train revision = %d, want %d unchanged", got, rev)
	}
	if calls := h.all(); len(calls) != 0 {
		t.Fatalf("invalidation hook ran %d times, want 0 (the guard runs before it)", len(calls))
	}
	n, c := g.snapshot()
	if n != 1 || !sameSet(invalidatedIDs(c.Invalidated), []uuid.UUID{tr.candB, tr.candC}) {
		t.Fatalf("guard calls = %d, Invalidated = %v; want one call seeing the D4 set [B C]", n, invalidatedIDs(c.Invalidated))
	}
	if c.OldPosition != 3 || c.NewPosition != 2 || c.Entry.ID != tr.c || c.Base != mainBase() {
		t.Fatalf("guard check = %+v, want C at 3 → 2 on main", c)
	}
	if len(c.Passed) != 1 || c.Passed[0].EntryID != tr.b || c.Passed[0].RunID != f.runOf(tr.b) {
		t.Fatalf("guard Passed = %+v, want [B]", c.Passed)
	}
}

// TestPromote_GuardSeesPassedEntries (A2): held [B (keyed by an earlier
// promote), D (no key), C]; promoting C to the head passes B then D, in the
// old order, with Promoted read from a non-NULL order_key.
func TestPromote_GuardSeesPassedEntries(t *testing.T) {
	f := newFixture(t)
	b := f.seedTrainEntry(StateHeld, 30*time.Second)
	d := f.seedTrainEntry(StateHeld, 20*time.Second)
	c := f.seedTrainEntry(StateHeld, 10*time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET order_key = enqueued_at - interval '1 millisecond' WHERE id = $1`, b)
	g := &guardCapture{}
	p, err := f.store.Promote(context.Background(), PromoteRequest{RunID: f.runOf(c), Record: okRecord, Guard: g.guard})
	if err != nil || !p.Changed || p.NewPosition != 1 {
		t.Fatalf("Promote = %+v, %v; want C to the head", p, err)
	}
	_, check := g.snapshot()
	want := []PassedEntry{{EntryID: b, RunID: f.runOf(b), Promoted: true}, {EntryID: d, RunID: f.runOf(d), Promoted: false}}
	if !slices.Equal(check.Passed, want) {
		t.Fatalf("guard Passed = %+v, want %+v", check.Passed, want)
	}
	if check.Invalidated != nil {
		t.Fatalf("guard Invalidated = %+v, want nil (no train)", check.Invalidated)
	}
}

// TestPromote_GuardPassedIsUncapped (A3, C1): 205 unmarked held entries
// ahead of C are every one passed; the Guard sees all 205.
func TestPromote_GuardPassedIsUncapped(t *testing.T) {
	f := newFixture(t)
	const ahead = 205
	for i := range ahead {
		f.seedTrainEntry(StateHeld, time.Duration(ahead+10-i)*time.Second)
	}
	c := f.seedTrainEntry(StateHeld, time.Second)
	g := &guardCapture{}
	if _, err := f.store.Promote(context.Background(), PromoteRequest{RunID: f.runOf(c), Record: okRecord, Guard: g.guard}); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if _, check := g.snapshot(); len(check.Passed) != ahead {
		t.Fatalf("guard saw %d passed entries, want all %d (never capped)", len(check.Passed), ahead)
	}
}

// TestPromote_NoChangeNeverCallsGuard (A4): an entry already first, or
// already directly behind the protected entries, answers Changed=false
// without calling the Guard.
func TestPromote_NoChangeNeverCallsGuard(t *testing.T) {
	t.Run("already first", func(t *testing.T) {
		f := newFixture(t)
		c := f.seedTrainEntry(StateHeld, 30*time.Second)
		f.seedTrainEntry(StateHeld, 20*time.Second)
		g := &guardCapture{}
		p, err := f.store.Promote(context.Background(), PromoteRequest{RunID: f.runOf(c), Record: noRecord(t), Guard: g.guard})
		if n, _ := g.snapshot(); err != nil || p.Changed || n != 0 {
			t.Fatalf("Promote = %+v, %v with %d guard calls; want promoted:false and 0 calls", p, err, n)
		}
	})
	t.Run("directly behind the protected entry", func(t *testing.T) {
		f := newFixture(t)
		trainID := f.seedTrainRow(mainBase())
		a := f.seedTrainEntry(StateHeld, 30*time.Second)
		b := f.seedTrainEntry(StateHeld, 20*time.Second)
		f.seedCandidate(trainID, a, 1, "building")
		g := &guardCapture{}
		p, err := f.store.Promote(context.Background(), PromoteRequest{RunID: f.runOf(b), Record: noRecord(t), Guard: g.guard})
		if n, _ := g.snapshot(); err != nil || p.Changed || n != 0 {
			t.Fatalf("Promote = %+v, %v with %d guard calls; want promoted:false and 0 calls", p, err, n)
		}
	})
	t.Run("no key room", func(t *testing.T) {
		// TestPromote_NoKeyRoomRefuses's fixture: no key fits behind A.
		f := newFixture(t)
		trainID := f.seedTrainRow(mainBase())
		a := uuid.MustParse("00000000-0000-0000-0000-00000000000a")
		b := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
		c := uuid.MustParse("00000000-0000-0000-0000-000000000001")
		f.seed(a, f.run(), StateHeld, 30*time.Second)
		f.seed(b, f.run(), StateHeld, 20*time.Second)
		f.seed(c, f.run(), StateHeld, 10*time.Second)
		f.exec(`UPDATE merge_candidate_queue_entries SET enqueued_at = (SELECT enqueued_at FROM merge_candidate_queue_entries WHERE id = $1) WHERE id = $2`, a, b)
		f.seedCandidate(trainID, a, 1, "building")
		g := &guardCapture{}
		_, err := f.store.Promote(context.Background(), PromoteRequest{RunID: f.runOf(c), Record: noRecord(t), Guard: g.guard})
		if n, _ := g.snapshot(); !errors.Is(err, ErrPromoteNoRoom) || n != 0 {
			t.Fatalf("Promote err = %v with %d guard calls; want ErrPromoteNoRoom and 0 calls", err, n)
		}
	})
}

// TestPromote_GuardOnSmallPoolCompletes (approval condition T2): the Guard
// reads on the transaction it is handed, so a promote holds ONE connection
// under its base lock. Six concurrent guarded promotes plus a non-watch base
// mutation (an Enqueue) on a 3-connection pool all complete before the
// deadline. A guard that read on another pooled connection while the base
// lock is held would starve: waiters on the lock hold every connection.
func TestPromote_GuardOnSmallPoolCompletes(t *testing.T) {
	f := newFixture(t)
	cfg := f.pool.Config()
	cfg.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	store := NewPostgresStore(pool)
	const promotes = 6
	entries := make([]uuid.UUID, promotes)
	for i := range entries {
		entries[i] = f.seedTrainEntry(StateHeld, time.Duration(promotes+10-i)*time.Second)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timescale.D(20*time.Second))
	defer cancel()
	guard := func(ctx context.Context, tx pgx.Tx, _ PromoteCheck) error {
		var n int
		// The tx-scoped read a watch guard makes (its latest promoted row).
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE category = 'merge_queue_promoted'`).Scan(&n)
	}
	var wg sync.WaitGroup
	errs := make(chan error, promotes+1)
	for _, id := range entries {
		runID := f.runOf(id)
		wg.Go(func() {
			_, err := store.Promote(ctx, PromoteRequest{RunID: runID, Record: okRecord, Guard: guard})
			errs <- err
		})
	}
	other := f.run()
	wg.Go(func() {
		_, err := store.Enqueue(ctx, EnqueueRequest{RunID: other, BaseRef: "main", HeadSHA: "h-other", BaseSHA: "b-other"})
		errs <- err
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a mutation on the 3-connection pool failed: %v (want every one to complete)", err)
		}
	}
}
