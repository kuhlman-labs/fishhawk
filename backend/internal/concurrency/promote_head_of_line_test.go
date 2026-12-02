package concurrency

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// PlaceBehindPromoted proofs (ADR-094 A7, #5683). Every verdict is read back
// from COMMITTED slot rows after the call returns.

// headOfLineAdmitPlace runs a PlaceBehindPromoted promote of id and returns
// the verdict with the recorder it used.
func (f *fixture) headOfLineAdmitPlace(id uuid.UUID) (Promotion, *recorder, error) {
	f.t.Helper()
	rec := &recorder{}
	p, err := f.store.Promote(context.Background(), PromoteRequest{StageID: id, Record: rec.record, Placement: PlaceBehindPromoted})
	return p, rec, err
}

// headOfLineAdmitOrder asserts the committed queue order of one group (every
// id queued there) by reading each id's position.
func (f *fixture) headOfLineAdmitOrder(group string, want ...uuid.UUID) {
	f.t.Helper()
	st := f.positions(want...)
	for i, id := range want {
		pos := 0
		for _, g := range st[id].Groups {
			if g.Key == group {
				pos = g.Position
			}
		}
		if pos != i+1 {
			f.t.Fatalf("%s: stage %d (%s) at position %d, want %d (statuses %+v)", group, i, id, pos, i+1, st)
		}
	}
}

// TestPromote_HeadOfLineAdmitBehindOperatorPromoted (s1): W1 promoted in the
// default mode, W2 an older unpromoted waiter, S the youngest. S lands
// behind W1 and ahead of W2. The default mode would key S at min - 1 ms,
// ahead of W1.
func TestPromote_HeadOfLineAdmitBehindOperatorPromoted(t *testing.T) {
	f := newFixture(t)
	h, w2, w1, s := f.stage(), f.stage(), f.stage(), f.stage()
	f.queueBehindHolder(h, w2, w1, s)
	f.mustPromote(w1.ID, 2)
	p, rec, err := f.headOfLineAdmitPlace(s.ID)
	if err != nil {
		t.Fatalf("PlaceBehindPromoted(S): %v", err)
	}
	if !p.Changed || p.OldPosition != 3 || p.NewPosition != 2 || rec.count() != 1 {
		t.Fatalf("promotion = %+v (records %d), want changed 3 -> 2 recorded once", p, rec.count())
	}
	f.headOfLineAdmitOrder(testGroup, w1.ID, s.ID, w2.ID)
}

// TestPromote_HeadOfLineAdmitFirstWhenNonePromoted (s2): W1 (G1) and W2 (G2)
// unpromoted and older; S, queued in {G1, G2}, moves to position 1 in both.
func TestPromote_HeadOfLineAdmitFirstWhenNonePromoted(t *testing.T) {
	f := newFixture(t)
	h1, h2, w1, w2, s := f.stage(), f.stage(), f.stage(), f.stage(), f.stage()
	f.mustAdmitSet(h1, gr(mg1, 1))
	f.mustAdmitSet(h2, gr(mg2, 1))
	f.mustQueueSet(w1, 1, gr(mg1, 1))
	f.mustQueueSet(w2, 1, gr(mg2, 1))
	f.mustQueueSet(s, 2, gr(mg1, 1), gr(mg2, 1))
	p, rec, err := f.headOfLineAdmitPlace(s.ID)
	if err != nil || !p.Changed || rec.count() != 1 {
		t.Fatalf("PlaceBehindPromoted(S) = %+v, %v (records %d), want changed and recorded once", p, err, rec.count())
	}
	f.headOfLineAdmitOrder(mg1, s.ID, w1.ID)
	f.headOfLineAdmitOrder(mg2, s.ID, w2.ID)
	rows := f.setRows(s.ID)
	if len(rows) != 2 || rows[0].orderKey == nil || rows[1].orderKey == nil || !rows[0].orderKey.Equal(*rows[1].orderKey) {
		t.Fatalf("S rows = %+v, want ONE order key on both rows", rows)
	}
}

// TestPromote_HeadOfLineAdmitAlreadyPromotedNoop (s3): S already carries a
// promotion (S promoted, then W1 promoted ahead of it, both in the default
// mode). A PlaceBehindPromoted promote of S answers ErrAlreadyPromoted with
// S's key unchanged and Record not called. Without the guard, S would be
// re-keyed at W1's key + 1 µs.
func TestPromote_HeadOfLineAdmitAlreadyPromotedNoop(t *testing.T) {
	f := newFixture(t)
	h, w1, s := f.stage(), f.stage(), f.stage()
	f.queueBehindHolder(h, w1, s)
	f.mustPromote(s.ID, 2)
	f.mustPromote(w1.ID, 2)
	before := f.orderKey(s.ID)
	_, rec, err := f.headOfLineAdmitPlace(s.ID)
	if !errors.Is(err, ErrAlreadyPromoted) {
		t.Fatalf("PlaceBehindPromoted(S) err = %v, want ErrAlreadyPromoted", err)
	}
	if after := f.orderKey(s.ID); before == nil || after == nil || !after.Equal(*before) {
		t.Fatalf("S order_key %v -> %v, want unchanged", before, after)
	}
	if rec.count() != 0 {
		t.Fatalf("Record calls = %d, want 0", rec.count())
	}
}

// TestPromote_HeadOfLineAdmitInPlaceKeyed (s4): S is the OLDEST waiter and
// nothing is promoted. The call keys S in place: Changed with 1 -> 1, a
// non-NULL key below every other waiter's, Record called once. The default
// mode's already-first short-circuit would leave order_key NULL.
func TestPromote_HeadOfLineAdmitInPlaceKeyed(t *testing.T) {
	f := newFixture(t)
	h, s, w1, w2 := f.stage(), f.stage(), f.stage(), f.stage()
	f.queueBehindHolder(h, s, w1, w2)
	p, rec, err := f.headOfLineAdmitPlace(s.ID)
	if err != nil {
		t.Fatalf("PlaceBehindPromoted(S): %v", err)
	}
	if !p.Changed || p.OldPosition != 1 || p.NewPosition != 1 || rec.count() != 1 {
		t.Fatalf("promotion = %+v (records %d), want changed 1 -> 1 recorded once", p, rec.count())
	}
	k := f.orderKey(s.ID)
	if k == nil || !k.Before(f.minOtherKey(s.ID, testGroup)) {
		t.Fatalf("S order_key = %v, want non-NULL and below every other waiter's key", k)
	}
	f.headOfLineAdmitOrder(testGroup, s.ID, w1.ID, w2.ID)
}

// TestPromote_HeadOfLineAdmitInPlaceBehindPromoted (s4b): W1 promoted ahead
// of S, the oldest unpromoted waiter, now at position 2. S is keyed at W1's
// key + 1 µs: Changed with 2 -> 2.
func TestPromote_HeadOfLineAdmitInPlaceBehindPromoted(t *testing.T) {
	f := newFixture(t)
	h, s, w1 := f.stage(), f.stage(), f.stage()
	f.queueBehindHolder(h, s, w1)
	f.mustPromote(w1.ID, 2)
	p, rec, err := f.headOfLineAdmitPlace(s.ID)
	if err != nil || !p.Changed || p.OldPosition != 2 || p.NewPosition != 2 || rec.count() != 1 {
		t.Fatalf("PlaceBehindPromoted(S) = %+v, %v (records %d), want changed 2 -> 2 recorded once", p, err, rec.count())
	}
	lo := f.orderKey(w1.ID)
	if k := f.orderKey(s.ID); lo == nil || k == nil || !k.Equal(lo.Add(time.Microsecond)) {
		t.Fatalf("S order_key = %v, want W1's key %v + 1µs", k, lo)
	}
}

// TestPromote_HeadOfLineAdmitNoRepresentableKey (s5): promoted W1's key is
// W2.enqueued_at - 1 µs, so no key lies strictly between them. The call
// answers ErrNoPlacement and writes nothing. Without the guard S would be
// keyed at W2.enqueued_at.
func TestPromote_HeadOfLineAdmitNoRepresentableKey(t *testing.T) {
	f := newFixture(t)
	h, w1, w2, s := f.stage(), f.stage(), f.stage(), f.stage()
	f.queueBehindHolder(h, w1, w2, s)
	f.exec(`UPDATE stage_concurrency_slots SET order_key = (SELECT enqueued_at FROM stage_concurrency_slots WHERE stage_id = $2) - interval '1 microsecond' WHERE stage_id = $1`, w1.ID, w2.ID)
	before := f.rowJSON(s.ID)
	_, rec, err := f.headOfLineAdmitPlace(s.ID)
	if !errors.Is(err, ErrNoPlacement) {
		t.Fatalf("PlaceBehindPromoted(S) err = %v, want ErrNoPlacement", err)
	}
	if after := f.rowJSON(s.ID); after != before || rec.count() != 0 {
		t.Fatalf("S row %s -> %s (records %d), want byte-identical and no record", before, after, rec.count())
	}
}

// TestPromote_HeadOfLineAdmitSecondPassBehindFirst (s6): S1 then S2 placed
// with PlaceBehindPromoted: S2 lands behind S1, both ahead of the unpromoted
// W1 and W2.
func TestPromote_HeadOfLineAdmitSecondPassBehindFirst(t *testing.T) {
	f := newFixture(t)
	h, w1, w2, s1, s2 := f.stage(), f.stage(), f.stage(), f.stage(), f.stage()
	f.queueBehindHolder(h, w1, w2, s1, s2)
	if _, _, err := f.headOfLineAdmitPlace(s1.ID); err != nil {
		t.Fatalf("PlaceBehindPromoted(S1): %v", err)
	}
	p, _, err := f.headOfLineAdmitPlace(s2.ID)
	if err != nil || p.OldPosition != 4 || p.NewPosition != 2 {
		t.Fatalf("PlaceBehindPromoted(S2) = %+v, %v, want changed 4 -> 2", p, err)
	}
	f.headOfLineAdmitOrder(testGroup, s1.ID, s2.ID, w1.ID, w2.ID)
}

// TestPromote_HeadOfLineAdmitLaterOperatorPromoteWins (s6b, A7 item 3 in
// the other order): S1 then S2 are placed with PlaceBehindPromoted, THEN the
// operator promotes W1 in the default mode, so W1 is first. A second
// PlaceBehindPromoted promote of S1 answers ErrAlreadyPromoted with S1's key
// unchanged and Record not called, so the order stays W1, S1, S2. Without
// the episode guard S1 would be re-keyed behind the latest promotion (S2's
// key + 1 µs), and without the placement branch it would be keyed ahead of
// W1 in the default mode.
func TestPromote_HeadOfLineAdmitLaterOperatorPromoteWins(t *testing.T) {
	f := newFixture(t)
	h, w1, s1, s2 := f.stage(), f.stage(), f.stage(), f.stage()
	f.queueBehindHolder(h, w1, s1, s2)
	if _, _, err := f.headOfLineAdmitPlace(s1.ID); err != nil {
		t.Fatalf("PlaceBehindPromoted(S1): %v", err)
	}
	if _, _, err := f.headOfLineAdmitPlace(s2.ID); err != nil {
		t.Fatalf("PlaceBehindPromoted(S2): %v", err)
	}
	f.mustPromote(w1.ID, 3)
	before := f.orderKey(s1.ID)
	_, rec, err := f.headOfLineAdmitPlace(s1.ID)
	if !errors.Is(err, ErrAlreadyPromoted) || rec.count() != 0 {
		t.Fatalf("PlaceBehindPromoted(S1) again err = %v (records %d), want ErrAlreadyPromoted and no record", err, rec.count())
	}
	if after := f.orderKey(s1.ID); before == nil || after == nil || !after.Equal(*before) {
		t.Fatalf("S1 order_key %v -> %v, want unchanged", before, after)
	}
	f.headOfLineAdmitOrder(testGroup, w1.ID, s1.ID, s2.ID)
}

// TestPromote_HeadOfLineAdmitMultiGroupSet (s7): S's set is {G1, G2}. A
// promoted waiter WB sits in G2 only (ahead of WB2) and an unpromoted WA in
// G1 only. S lands behind WB and ahead of WB2 in G2, and ahead of WA in G1.
func TestPromote_HeadOfLineAdmitMultiGroupSet(t *testing.T) {
	f := newFixture(t)
	h1, h2, wb2, wb, wa, s := f.stage(), f.stage(), f.stage(), f.stage(), f.stage(), f.stage()
	f.mustAdmitSet(h1, gr(mg1, 1))
	f.mustAdmitSet(h2, gr(mg2, 1))
	f.mustQueueSet(wb2, 1, gr(mg2, 1))
	f.mustQueueSet(wb, 2, gr(mg2, 1))
	f.mustQueueSet(wa, 1, gr(mg1, 1))
	f.mustQueueSet(s, 3, gr(mg1, 1), gr(mg2, 1))
	f.mustPromote(wb.ID, 2)
	p, rec, err := f.headOfLineAdmitPlace(s.ID)
	if err != nil || !p.Changed || rec.count() != 1 {
		t.Fatalf("PlaceBehindPromoted(S) = %+v, %v (records %d), want changed recorded once", p, err, rec.count())
	}
	f.headOfLineAdmitOrder(mg2, wb.ID, s.ID, wb2.ID)
	f.headOfLineAdmitOrder(mg1, s.ID, wa.ID)
}
