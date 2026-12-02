package mergequeue

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ADR-152 D2 occupancy lifecycle (#4832): the admission gate, the uncertain
// mark, the single ending, the reads and the standing-occupancy transaction.
// Every fixture is seeded BY CONSTRUCTION and every refusal re-reads
// committed state.

func (f *fixture) baseOwnAdmit(s *PostgresStore) Admission {
	f.t.Helper()
	adm, err := s.AdmitNext(context.Background(), mainBase())
	if err != nil {
		f.t.Fatalf("AdmitNext: %v", err)
	}
	return adm
}

func (f *fixture) baseOwnAccount(runID uuid.UUID) {
	f.t.Helper()
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "mq-"+acct.String())
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, runID)
}

func (f *fixture) baseOwnEnd(req EndRequest) (EndedOccupancy, bool) {
	f.t.Helper()
	ended, ok, err := f.store.EndMergeBaseOccupancy(context.Background(), req)
	if err != nil {
		f.t.Fatalf("EndMergeBaseOccupancy(%+v): %v", req, err)
	}
	return ended, ok
}

// TestBaseOwnAdmit_OccupiedBaseAdmitsNothing (T1a, P6 bb): A's live entry
// takes a queue claim (occupying main), then A's entry is settled so
// admission reaches the occupancy predicate: B stays held and Occupied names
// A. An untenanted occupancy blocks an untenanted B; another account's does
// not.
func TestBaseOwnAdmit_OccupiedBaseAdmitsNothing(t *testing.T) {
	ctx := context.Background()
	t.Run("settle then predicate", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.run(), f.run()
		ea := f.enqueue(a, "main", "ha").Entry
		live := f.baseOwnAdmit(f.store).Entry
		if live == nil || live.ID != ea.ID {
			t.Fatalf("A not admitted: %+v", live)
		}
		if _, err := f.store.ClaimMergeDispatchAt(ctx, ClaimRequest{RunID: a, Path: DispatchPathQueue, HeadSHA: "ha", BaseRef: "main",
			QueueEntry: &QueueEntryRef{ID: live.ID, Epoch: live.AdmissionEpoch}}); err != nil {
			t.Fatalf("queue claim: %v", err)
		}
		if _, err := f.store.Settle(ctx, ea.ID, StateDropped, "run_cancelled"); err != nil {
			t.Fatalf("settle A: %v", err)
		}
		eb := f.enqueue(b, "main", "hb").Entry
		adm := f.baseOwnAdmit(f.store)
		if adm.Admitted || !slices.Equal(adm.Occupied, []uuid.UUID{a}) || adm.Entry != nil {
			t.Fatalf("AdmitNext on A's occupied base = %+v, want nothing admitted, Occupied [A]", adm)
		}
		if got := f.entry(eb.ID).State; got != StateHeld {
			t.Fatalf("B = %s, want held", got)
		}
	})
	t.Run("another account's occupancy does not block", func(t *testing.T) {
		f := newFixture(t)
		c, b := f.run(), f.run()
		f.baseOwnAccount(c)
		f.baseOwnSeedOccupancy(c, "main", true)
		eb := f.enqueue(b, "main", "hb").Entry
		adm := f.baseOwnAdmit(f.store)
		if !adm.Admitted || adm.Entry.ID != eb.ID || adm.Occupied != nil || adm.Occupant {
			t.Fatalf("AdmitNext = %+v, want B admitted past the other account's occupancy", adm)
		}
	})
}

// TestBaseOwnAdmit_OccupantEntryAdmittedAhead (T1b, P3 as refined by R4):
// X occupies main (uncertain) and B is held AHEAD of X's held entry. X's
// unmarked entry is admitted ahead of the line; an X entry already first is
// admitted plainly and invalidates nothing; a yielded X entry is NOT
// admitted and keeps its marker (the store never clears one); two occupants
// admit nothing.
func TestBaseOwnAdmit_OccupantEntryAdmittedAhead(t *testing.T) {
	// ADR-152 Amendment A2 item 1: X's entry goes next, ahead of an
	// unprotected held entry. CF: the occupancy gate dropped (admitOccupiedTx
	// returns false) → today's select admits B first, RED.
	t.Run("unmarked occupant entry admitted ahead of an unprotected entry", func(t *testing.T) {
		f := newFixture(t)
		x, b := f.run(), f.run()
		f.seedTrainRow(mainBase())
		eb := f.baseOwnSeedEntry(b, "main", StateHeld, 2*time.Minute)
		ex := f.baseOwnSeedEntry(x, "main", StateHeld, time.Minute)
		f.baseOwnSeedOccupancy(x, "main", true)
		s, _ := f.hooked()
		adm := f.baseOwnAdmit(s)
		if !adm.Admitted || !adm.Occupant || adm.Entry.ID != ex || adm.Occupied != nil {
			t.Fatalf("AdmitNext = %+v, want X's entry admitted as the occupant", adm)
		}
		if got := f.entry(eb).State; got != StateHeld {
			t.Fatalf("B = %s, want still held", got)
		}
	})
	// A2 item 1 limit: a busy position 1 (B holds a candidate) is never
	// displaced; X is already directly behind it, so nothing is admitted and
	// nothing is invalidated. CF: promoteTarget not consulted (always admit)
	// → X admitted past B and B's candidate invalidated, RED.
	t.Run("A2 limit: a busy position 1 is never displaced", func(t *testing.T) {
		f := newFixture(t)
		x, b := f.run(), f.run()
		train := f.seedTrainRow(mainBase())
		eb := f.baseOwnSeedEntry(b, "main", StateHeld, 2*time.Minute)
		ex := f.baseOwnSeedEntry(x, "main", StateHeld, time.Minute)
		candB := f.seedCandidate(train, eb, 1, "building")
		f.baseOwnSeedOccupancy(x, "main", true)
		s, _ := f.hooked()
		adm := f.baseOwnAdmit(s)
		if adm.Admitted || !slices.Equal(adm.Occupied, []uuid.UUID{x}) {
			t.Fatalf("AdmitNext = %+v, want nothing admitted, Occupied [X] (protected position 1)", adm)
		}
		if f.entry(ex).State != StateHeld || f.entry(eb).State != StateHeld {
			t.Fatalf("X = %s, B = %s; want both held", f.entry(ex).State, f.entry(eb).State)
		}
		if st, cause := f.candidateState(candB); st != "building" || cause != "" {
			t.Fatalf("B's candidate = %s/%q, want still building", st, cause)
		}
	})
	// A2 item 1 limit: X is placed directly behind the last protected entry,
	// as a promotion would place it, and is NOT admitted. A (busy position 1)
	// keeps its candidate; B, jumped, has its candidate invalidated (promoted).
	t.Run("A2 limit: occupant placed directly behind the protected entry", func(t *testing.T) {
		f := newFixture(t)
		x, a, b := f.run(), f.run(), f.run()
		train := f.seedTrainRow(mainBase())
		ea := f.baseOwnSeedEntry(a, "main", StateHeld, 3*time.Minute)
		eb := f.baseOwnSeedEntry(b, "main", StateHeld, 2*time.Minute)
		ex := f.baseOwnSeedEntry(x, "main", StateHeld, time.Minute)
		candA := f.seedCandidate(train, ea, 1, "building")
		candB := f.seedCandidate(train, eb, 2, "building")
		f.baseOwnSeedOccupancy(x, "main", true)
		s, _ := f.hooked()
		adm := f.baseOwnAdmit(s)
		if adm.Admitted || !slices.Equal(adm.Occupied, []uuid.UUID{x}) {
			t.Fatalf("AdmitNext = %+v, want nothing admitted, Occupied [X]", adm)
		}
		if st, _ := f.candidateState(candA); st != "building" {
			t.Fatalf("A's candidate = %s, want still building (never displaced)", st)
		}
		if st, cause := f.candidateState(candB); st != "invalidated" || cause != string(CausePromoted) {
			t.Fatalf("B's candidate = %s/%s, want invalidated/promoted (X placed ahead of it)", st, cause)
		}
		kx := f.entry(ex).OrderKey
		if kx == nil {
			t.Fatal("X carries no order key; want it placed behind A")
		}
		if !kx.After(f.entry(ea).EnqueuedAt) || !kx.Before(f.entry(eb).EnqueuedAt) {
			t.Fatalf("X order key %v, want between A (%v) and B (%v)", kx, f.entry(ea).EnqueuedAt, f.entry(eb).EnqueuedAt)
		}
	})
	// The occupant already first: a plain admission. CF: the ahead check
	// dropped (always trainStep promoted) → rule (b) invalidates X's own
	// candidate and B's behind it and bumps the revision, RED.
	t.Run("occupant already first keeps every candidate", func(t *testing.T) {
		f := newFixture(t)
		x, b := f.run(), f.run()
		train := f.seedTrainRow(mainBase())
		ex := f.baseOwnSeedEntry(x, "main", StateHeld, 2*time.Minute)
		eb := f.baseOwnSeedEntry(b, "main", StateHeld, time.Minute)
		candX := f.seedCandidate(train, ex, 1, "building")
		candB := f.seedCandidate(train, eb, 2, "building")
		f.baseOwnSeedOccupancy(x, "main", true)
		rev := f.trainRevision(train)
		s, h := f.hooked()
		adm := f.baseOwnAdmit(s)
		if !adm.Admitted || !adm.Occupant || adm.Entry.ID != ex {
			t.Fatalf("AdmitNext = %+v, want X's entry admitted as the occupant", adm)
		}
		for name, c := range map[string]uuid.UUID{"X": candX, "B": candB} {
			if st, cause := f.candidateState(c); st != "building" || cause != "" {
				t.Fatalf("%s's candidate = %s/%q, want still building (nothing moved)", name, st, cause)
			}
		}
		if got := f.trainRevision(train); got != rev {
			t.Fatalf("train revision = %d, want %d unchanged", got, rev)
		}
		f.expectHook(h, nil, CausePromoted)
	})
	t.Run("yielded occupant entry is not admitted and keeps its marker", func(t *testing.T) {
		f := newFixture(t)
		x, b := f.run(), f.run()
		eb := f.baseOwnSeedEntry(b, "main", StateHeld, 2*time.Minute)
		ex := f.baseOwnSeedEntry(x, "main", StateHeld, time.Minute)
		f.exec(`UPDATE merge_candidate_queue_entries SET yield_reason = 'approval_wait', yielded_at = clock_timestamp() WHERE id = $1`, ex)
		f.baseOwnSeedOccupancy(x, "main", false)
		adm := f.baseOwnAdmit(f.store)
		if adm.Admitted || !slices.Equal(adm.Occupied, []uuid.UUID{x}) {
			t.Fatalf("AdmitNext = %+v, want nothing admitted, Occupied [X]", adm)
		}
		if e := f.entry(ex); e.State != StateHeld || !e.Yielded() {
			t.Fatalf("X = %s yielded=%v, want held and still marked", e.State, e.Yielded())
		}
		if got := f.entry(eb).State; got != StateHeld {
			t.Fatalf("B = %s, want held", got)
		}
	})
	t.Run("two occupants admit nothing", func(t *testing.T) {
		f := newFixture(t)
		x, y := f.run(), f.run()
		f.baseOwnSeedEntry(x, "main", StateHeld, time.Minute)
		f.baseOwnSeedOccupancy(x, "main", false)
		f.baseOwnSeedOccupancy(y, "main", false)
		adm := f.baseOwnAdmit(f.store)
		if adm.Admitted || len(adm.Occupied) != 2 {
			t.Fatalf("AdmitNext = %+v, want nothing admitted, two occupants", adm)
		}
	})
}

// TestBaseOwnMarkFailed_SetsUncertainAt (T1c): MarkMergeDispatchFailed marks
// the run's occupancy uncertain in the same statement; a base-less claim
// with no occupancy still marks.
func TestBaseOwnMarkFailed_SetsUncertainAt(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a, legacy := f.run(), f.run()
	if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main")); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if o := f.baseOwnOccupancy(a); o == nil || o.UncertainAt != nil {
		t.Fatalf("occupancy after claim = %+v, want certain", o)
	}
	if err := f.store.MarkMergeDispatchFailed(ctx, a, "transport"); err != nil {
		t.Fatalf("MarkMergeDispatchFailed: %v", err)
	}
	if o := f.baseOwnOccupancy(a); o == nil || o.UncertainAt == nil {
		t.Fatalf("occupancy after MarkMergeDispatchFailed = %+v, want uncertain_at set", o)
	}
	if c, _, _ := f.store.MergeDispatch(ctx, a); c.State != DispatchFailed {
		t.Fatalf("claim = %s, want dispatch_failed", c.State)
	}
	if _, err := f.store.ClaimMergeDispatch(ctx, legacy, DispatchPathDelegated, "h"); err != nil {
		t.Fatalf("legacy claim: %v", err)
	}
	if err := f.store.MarkMergeDispatchFailed(ctx, legacy, "x"); err != nil || f.baseOwnOccupancy(legacy) != nil {
		t.Fatalf("legacy MarkMergeDispatchFailed = %v, want marked with no occupancy", err)
	}
}

// TestBaseOwnRearm_KeepsOccupancy (T1d): the typed release and the operator
// re-arm DELETE never touch the occupancy, so admission stays gated.
func TestBaseOwnRearm_KeepsOccupancy(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a, b := f.run(), f.run()
	claim, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main"))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.enqueue(b, "main", "hb")
	if err := f.store.ReleaseMergeDispatch(ctx, claim); err != nil {
		t.Fatalf("release: %v", err)
	}
	if f.baseOwnOccupancy(a) == nil {
		t.Fatal("ReleaseMergeDispatch dropped the occupancy")
	}
	if adm := f.baseOwnAdmit(f.store); adm.Admitted {
		t.Fatalf("AdmitNext after release = %+v, want nothing admitted", adm)
	}
	// ADR-152 Amendment A2 item 2: with B held, the occupant does NOT
	// re-claim inline (it would enqueue instead).
	if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main")); !errors.Is(err, ErrBaseOwned) {
		t.Fatalf("re-claim past held B = %v, want ErrBaseOwned (A2 item 2)", err)
	}
	// Re-claim on an otherwise empty base (B's entry gone), fail, re-arm.
	f.exec(`DELETE FROM merge_candidate_queue_entries WHERE run_id = $1`, b)
	if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main")); err != nil {
		t.Fatalf("re-claim on an empty base: %v", err)
	}
	f.enqueue(b, "main", "hb")
	if err := f.store.MarkMergeDispatchFailed(ctx, a, "x"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	f.exec(`DELETE FROM merge_dispatch_claims WHERE run_id = $1`, a)
	if o := f.baseOwnOccupancy(a); o == nil || o.UncertainAt == nil {
		t.Fatalf("occupancy after the re-arm DELETE = %+v, want uncertain and standing", o)
	}
	if adm := f.baseOwnAdmit(f.store); adm.Admitted || !slices.Equal(adm.Occupied, []uuid.UUID{a}) {
		t.Fatalf("AdmitNext after re-arm = %+v, want nothing admitted, Occupied [A]", adm)
	}
}

// TestBaseOwnEnd_Lifecycle (T1e): each reason ends; a second call is a
// no-op; OnlyIfCertain keeps an uncertain occupancy; Record runs in the
// delete's transaction and its error keeps the occupancy standing; an
// occupancy that moves between the peek and the lock is ErrStateConflict.
func TestBaseOwnEnd_Lifecycle(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	for _, reason := range []EndReason{EndReasonPRMerged, EndReasonPRClosed, EndReasonReleased} {
		r := f.run()
		f.baseOwnSeedOccupancy(r, "main", false)
		before := f.baseOwnOccupancy(r)
		var inTx int
		ended, ok := f.baseOwnEnd(EndRequest{RunID: r, Reason: reason, Record: func(ctx context.Context, tx pgx.Tx, e EndedOccupancy) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM merge_base_occupancies WHERE run_id = $1`, e.Occupancy.RunID).Scan(&inTx)
		}})
		if !ok || ended.Reason != reason || ended.Occupancy.RunID != r || !ended.Occupancy.OccupiedSince.Equal(before.OccupiedSince) || ended.EndedAt.IsZero() {
			t.Fatalf("%s: ended = %+v, %v", reason, ended, ok)
		}
		if inTx != 0 || f.baseOwnOccupancy(r) != nil {
			t.Fatalf("%s: occupancy visible in Record = %d, after = %+v; want deleted", reason, inTx, f.baseOwnOccupancy(r))
		}
		if _, ok := f.baseOwnEnd(EndRequest{RunID: r, Reason: reason}); ok {
			t.Fatalf("%s: second end ended again", reason)
		}
	}

	t.Run("OnlyIfCertain keeps an uncertain occupancy", func(t *testing.T) {
		r := f.run()
		f.baseOwnSeedOccupancy(r, "main", true)
		if _, ok := f.baseOwnEnd(EndRequest{RunID: r, Reason: EndReasonReleased, OnlyIfCertain: true}); ok || f.baseOwnOccupancy(r) == nil {
			t.Fatalf("OnlyIfCertain ended an uncertain occupancy (ok=%v)", ok)
		}
		if _, ok := f.baseOwnEnd(EndRequest{RunID: r, Reason: EndReasonPRMerged}); !ok {
			t.Fatal("an observed merge did not end the uncertain occupancy")
		}
	})
	t.Run("Record error rolls the delete back", func(t *testing.T) {
		r := f.run()
		f.baseOwnSeedOccupancy(r, "main", false)
		boom := errors.New("audit down")
		_, ok, err := f.store.EndMergeBaseOccupancy(ctx, EndRequest{RunID: r, Reason: EndReasonPRMerged,
			Record: func(context.Context, pgx.Tx, EndedOccupancy) error { return boom }})
		if !errors.Is(err, boom) || ok {
			t.Fatalf("end with failing Record = %v, %v; want boom", ok, err)
		}
		if f.baseOwnOccupancy(r) == nil {
			t.Fatal("occupancy gone after a failed Record (committed state)")
		}
	})
	t.Run("moved between peek and lock", func(t *testing.T) {
		r := f.run()
		f.baseOwnSeedOccupancy(r, "main", false)
		afterOccupancyPeekHook = func() { f.exec(`UPDATE merge_base_occupancies SET base_ref = 'rel' WHERE run_id = $1`, r) }
		t.Cleanup(func() { afterOccupancyPeekHook = nil })
		if _, _, err := f.store.EndMergeBaseOccupancy(ctx, EndRequest{RunID: r, Reason: EndReasonPRMerged}); !errors.Is(err, ErrStateConflict) {
			t.Fatalf("end of a moved occupancy = %v, want ErrStateConflict", err)
		}
		if o := f.baseOwnOccupancy(r); o == nil || o.BaseRef != "rel" {
			t.Fatalf("moved occupancy = %+v, want standing on rel", o)
		}
	})
	t.Run("validation", func(t *testing.T) {
		for _, req := range []EndRequest{{Reason: EndReasonPRMerged}, {RunID: uuid.New(), Reason: "abandoned"}} {
			if _, _, err := f.store.EndMergeBaseOccupancy(ctx, req); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("EndMergeBaseOccupancy(%+v) = %v, want ErrInvalidRequest", req, err)
			}
		}
	})
}

// TestBaseOwnMarkUncertain (T1f): idempotent (the first instant is kept),
// no occupancy is a no-op, a nil run is ErrInvalidRequest.
func TestBaseOwnMarkUncertain(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r, none := f.run(), f.run()
	f.baseOwnSeedOccupancy(r, "main", false)
	if err := f.store.MarkMergeBaseOccupancyUncertain(ctx, r); err != nil {
		t.Fatalf("mark: %v", err)
	}
	first := f.baseOwnOccupancy(r).UncertainAt
	if first == nil {
		t.Fatal("uncertain_at not set")
	}
	if err := f.store.MarkMergeBaseOccupancyUncertain(ctx, r); err != nil || !f.baseOwnOccupancy(r).UncertainAt.Equal(*first) {
		t.Fatalf("repeat mark = %v, uncertain_at moved from %v", err, first)
	}
	if err := f.store.MarkMergeBaseOccupancyUncertain(ctx, none); err != nil || f.baseOwnOccupancy(none) != nil {
		t.Fatalf("mark with no occupancy = %v, want a no-op", err)
	}
	if err := f.store.MarkMergeBaseOccupancyUncertain(ctx, uuid.Nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("mark nil run = %v, want ErrInvalidRequest", err)
	}
}

// TestBaseOwnOccupancyReads (T1g): the reads, on the database clock.
func TestBaseOwnOccupancyReads(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a, b, c, d := f.run(), f.run(), f.run(), f.run()
	// A: aged, dispatch_failed, on main. B: young, no claim, on rel.
	if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main")); err != nil {
		t.Fatalf("claim A: %v", err)
	}
	if err := f.store.MarkMergeDispatchFailed(ctx, a, "transport"); err != nil {
		t.Fatalf("fail A: %v", err)
	}
	f.exec(`UPDATE merge_base_occupancies SET occupied_since = clock_timestamp() - interval '1 hour' WHERE run_id = $1`, a)
	f.baseOwnSeedOccupancy(b, "rel", false)
	// C: dispatched inline with an occupancy on main2; D: dispatched inline
	// with none.
	if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(c, "main2")); err != nil {
		t.Fatalf("claim C: %v", err)
	}
	if _, err := f.store.ClaimMergeDispatch(ctx, d, DispatchPathInline, "hd"); err != nil {
		t.Fatalf("claim D: %v", err)
	}

	bases, err := f.store.OccupiedBases(ctx)
	want := []Base{{Repo: testRepo, BaseRef: "main"}, {Repo: testRepo, BaseRef: "main2"}, {Repo: testRepo, BaseRef: "rel"}}
	if err != nil || !slices.Equal(bases, want) {
		t.Fatalf("OccupiedBases = %v, %v; want %v", bases, err, want)
	}
	onMain, err := f.store.OccupanciesForBase(ctx, mainBase())
	if err != nil || len(onMain) != 1 || onMain[0].RunID != a || onMain[0].ClaimState != DispatchFailed ||
		onMain[0].FailureCause != "transport" || onMain[0].UncertainAt == nil || onMain[0].Age < 59*time.Minute {
		t.Fatalf("OccupanciesForBase(main) = %+v, %v", onMain, err)
	}
	if onRel, err := f.store.OccupanciesForBase(ctx, Base{Repo: testRepo, BaseRef: "rel"}); err != nil || len(onRel) != 1 || onRel[0].ClaimState != "" {
		t.Fatalf("OccupanciesForBase(rel) = %+v, %v; want B with no claim", onRel, err)
	}
	old, err := f.store.OccupanciesOlderThan(ctx, 30*time.Minute)
	if err != nil || len(old) != 1 || old[0].RunID != a {
		t.Fatalf("OccupanciesOlderThan(30m) = %+v, %v; want only A", old, err)
	}
	for _, bound := range []time.Duration{0, -time.Second} {
		if _, err := f.store.OccupanciesOlderThan(ctx, bound); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("OccupanciesOlderThan(%v) = %v, want ErrInvalidRequest", bound, err)
		}
	}
	if _, err := f.store.OccupanciesForBase(ctx, Base{}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("OccupanciesForBase(empty) = %v, want ErrInvalidRequest", err)
	}

	claims, err := f.store.DispatchedClaims(ctx, DispatchPathInline)
	if err != nil || len(claims) != 2 {
		t.Fatalf("DispatchedClaims(inline) = %+v, %v; want C and D only (A is dispatch_failed)", claims, err)
	}
	byRun := map[uuid.UUID]DispatchedClaim{claims[0].Claim.RunID: claims[0], claims[1].Claim.RunID: claims[1]}
	if got := byRun[c]; got.Claim.State != DispatchDispatched || got.Occupancy == nil || got.Occupancy.BaseRef != "main2" ||
		got.Occupancy.RunID != c || got.Occupancy.HeadSHA != got.Claim.HeadSHA || got.Age < 0 {
		t.Fatalf("C = %+v (occupancy %+v), want dispatched with its main2 occupancy", got, got.Occupancy)
	}
	if got, ok := byRun[d]; !ok || got.Occupancy != nil {
		t.Fatalf("D = %+v, want dispatched with no occupancy", got)
	}
	if q, err := f.store.DispatchedClaims(ctx, DispatchPathQueue); err != nil || len(q) != 0 {
		t.Fatalf("DispatchedClaims(queue) = %+v, %v; want none", q, err)
	}
	if _, err := f.store.DispatchedClaims(ctx, "auto_merge_stage"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("DispatchedClaims(unknown path) = %v, want ErrInvalidRequest", err)
	}
}

// TestBaseOwnWithStandingOccupancy (T1h, P4): fn runs only while the
// occupancy with exactly that occupied_since stands; fn's error rolls back.
func TestBaseOwnWithStandingOccupancy(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	r := f.run()
	f.baseOwnSeedOccupancy(r, "main", false)
	since := f.baseOwnOccupancy(r).OccupiedSince
	ran := 0
	fn := func(context.Context, pgx.Tx) error { ran++; return nil }
	if err := f.store.WithStandingOccupancy(ctx, r, since, fn); err != nil || ran != 1 {
		t.Fatalf("standing: err = %v, ran = %d", err, ran)
	}
	if err := f.store.WithStandingOccupancy(ctx, r, since.Add(time.Microsecond), fn); !errors.Is(err, ErrOccupancyGone) || ran != 1 {
		t.Fatalf("another instant: err = %v, ran = %d; want ErrOccupancyGone and fn not run", err, ran)
	}
	boom := errors.New("boom")
	err := f.store.WithStandingOccupancy(ctx, r, since, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE merge_base_occupancies SET uncertain_at = clock_timestamp() WHERE run_id = $1`, r); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) || f.baseOwnOccupancy(r).UncertainAt != nil {
		t.Fatalf("fn error = %v, uncertain_at = %v; want boom and the write rolled back", err, f.baseOwnOccupancy(r).UncertainAt)
	}
	// A move between the unlocked read and the base lock: ErrStateConflict,
	// fn not run.
	moved := f.run()
	f.baseOwnSeedOccupancy(moved, "main", false)
	movedSince := f.baseOwnOccupancy(moved).OccupiedSince
	afterOccupancyPeekHook = func() { f.exec(`UPDATE merge_base_occupancies SET base_ref = 'rel' WHERE run_id = $1`, moved) }
	t.Cleanup(func() { afterOccupancyPeekHook = nil })
	if err := f.store.WithStandingOccupancy(ctx, moved, movedSince, fn); !errors.Is(err, ErrStateConflict) || ran != 1 {
		t.Fatalf("moved occupancy: err = %v, ran = %d; want ErrStateConflict and fn not run", err, ran)
	}
	afterOccupancyPeekHook = nil
	f.baseOwnEnd(EndRequest{RunID: r, Reason: EndReasonPRMerged})
	if err := f.store.WithStandingOccupancy(ctx, r, since, fn); !errors.Is(err, ErrOccupancyGone) || ran != 1 {
		t.Fatalf("after the end: err = %v, ran = %d; want ErrOccupancyGone", err, ran)
	}
	for _, call := range []func() error{
		func() error { return f.store.WithStandingOccupancy(ctx, uuid.Nil, since, fn) },
		func() error { return f.store.WithStandingOccupancy(ctx, r, time.Time{}, fn) },
		func() error { return f.store.WithStandingOccupancy(ctx, r, since, nil) },
	} {
		if err := call(); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("WithStandingOccupancy validation = %v, want ErrInvalidRequest", err)
		}
	}
}

// baseOwnQueryTx is a real transaction whose Query fails with err, or (err
// nil) runs a one-column query so every multi-column scan fails.
type baseOwnQueryTx struct {
	pgx.Tx
	err error
}

func (tx baseOwnQueryTx) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	if tx.err != nil {
		return nil, tx.err
	}
	return tx.Tx.Query(ctx, `SELECT 'x'`)
}

// TestBaseOwnStoreB_ErrorArms (T1i): every fail-closed return in
// store_occupancy.go and the admit gate, each by its own identity.
func TestBaseOwnStoreB_ErrorArms(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	f := newFixture(t)
	x := f.run()
	f.baseOwnSeedEntry(x, "main", StateHeld, time.Minute)
	f.baseOwnSeedOccupancy(x, "main", false)
	wantWrap := func(name string, err error, prefix string) {
		t.Helper()
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), prefix) {
			t.Errorf("%s: err = %v, want boom wrapped with %q", name, err, prefix)
		}
	}
	ftx := failingTx{err: boom}
	_, err := occupantsTx(ctx, ftx, mainBase())
	wantWrap("occupantsTx", err, "mergequeue: read base occupants:")
	_, err = lockOccupancyTx(ctx, ftx, x)
	wantWrap("lockOccupancyTx", err, "mergequeue: read occupancy:")
	if occ, err := lockOccupancyTx(ctx, failingTx{err: pgx.ErrNoRows}, x); occ != nil || err != nil {
		t.Errorf("lockOccupancyTx no row = %+v, %v; want nil, nil", occ, err)
	}

	// admitOccupiedTx: occupants, occupant select, train row, admit UPDATE,
	// entry read, candidate rebind.
	for n := 1; n <= 6; n++ {
		f.baseOwnInTx(func(tx pgx.Tx) {
			count := 0
			var out Admission
			if _, err := f.store.admitOccupiedTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: n, n: &count, err: boom}, mainBase(), &out); !errors.Is(err, boom) {
				t.Errorf("admitOccupiedTx failing statement %d = %v, want boom", n, err)
			}
		})
	}
	// The invalidation hook's error on an occupant admission rolls back.
	f.baseOwnInTx(func(tx pgx.Tx) {
		// A2 item 1: A is a busy position 1, so X is placed directly behind
		// it, ahead of B, which invalidates B's candidate through the hook.
		train := f.seedTrainRow(mainBase())
		a, b := f.run(), f.run()
		ea := f.baseOwnSeedEntry(a, "main", StateHeld, 3*time.Minute)
		eb := f.baseOwnSeedEntry(b, "main", StateHeld, 2*time.Minute)
		f.seedCandidate(train, ea, 1, "building")
		f.seedCandidate(train, eb, 2, "building")
		s := NewPostgresStore(f.pool, WithInvalidationHook(func(context.Context, pgx.Tx, Base, int64, []Invalidation) error { return boom }))
		if _, err := s.admitOccupiedTx(ctx, tx, mainBase(), &Admission{}); !errors.Is(err, ErrInvalidationUnrecorded) {
			t.Errorf("admitOccupiedTx with a failing hook = %v, want ErrInvalidationUnrecorded", err)
		}
	})
	// endTx: peek, lock, locked read, delete.
	for n := 1; n <= 4; n++ {
		f.baseOwnInTx(func(tx pgx.Tx) {
			count := 0
			if _, _, err := endTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: n, n: &count, err: boom}, EndRequest{RunID: x, Reason: EndReasonPRMerged}); !errors.Is(err, boom) {
				t.Errorf("endTx failing statement %d = %v, want boom", n, err)
			}
		})
	}
	f.baseOwnInTx(func(tx pgx.Tx) {
		count := 0
		_, _, err := endTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: 4, n: &count, err: boom}, EndRequest{RunID: x, Reason: EndReasonPRMerged})
		wantWrap("endTx delete", err, "mergequeue: end occupancy:")
	})
	// The locked re-read finds the occupancy gone: nothing to end.
	f.baseOwnInTx(func(tx pgx.Tx) {
		count := 0
		if _, ok, err := endTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: 3, n: &count, err: pgx.ErrNoRows}, EndRequest{RunID: x, Reason: EndReasonPRMerged}); ok || err != nil {
			t.Errorf("endTx with the occupancy gone at the lock = %v, %v; want nothing ended", ok, err)
		}
	})

	// Query and scan failures of the list reads.
	f.baseOwnInTx(func(tx pgx.Tx) {
		_, err := occupiedBasesTx(ctx, baseOwnQueryTx{Tx: tx, err: boom})
		wantWrap("occupiedBasesTx", err, "mergequeue: list occupied bases:")
		_, err = listOccupanciesTx(ctx, baseOwnQueryTx{Tx: tx, err: boom}, "true")
		wantWrap("listOccupanciesTx", err, "mergequeue: list occupancies:")
		_, err = dispatchedClaimsTx(ctx, baseOwnQueryTx{Tx: tx, err: boom}, DispatchPathInline)
		wantWrap("dispatchedClaimsTx", err, "mergequeue: list dispatched claims:")
	})
	for name, call := range map[string]func(pgx.Tx) error{
		"mergequeue: scan occupied bases:": func(tx pgx.Tx) error { _, err := occupiedBasesTx(ctx, baseOwnQueryTx{Tx: tx}); return err },
		"mergequeue: scan occupancies:": func(tx pgx.Tx) error {
			_, err := listOccupanciesTx(ctx, baseOwnQueryTx{Tx: tx}, "true")
			return err
		},
		"mergequeue: scan dispatched claims:": func(tx pgx.Tx) error {
			_, err := dispatchedClaimsTx(ctx, baseOwnQueryTx{Tx: tx}, DispatchPathInline)
			return err
		},
	} {
		f.baseOwnInTx(func(tx pgx.Tx) {
			if err := call(tx); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("bad rows = %v, want %q", err, name)
			}
		})
	}

	// (e) a cancelled context per public method.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	since := f.baseOwnOccupancy(x).OccupiedSince
	for name, call := range map[string]func() error{
		"EndMergeBaseOccupancy": func() error {
			_, _, err := f.store.EndMergeBaseOccupancy(cctx, EndRequest{RunID: x, Reason: EndReasonPRMerged})
			return err
		},
		"MarkMergeBaseOccupancyUncertain": func() error { return f.store.MarkMergeBaseOccupancyUncertain(cctx, x) },
		"OccupiedBases":                   func() error { _, err := f.store.OccupiedBases(cctx); return err },
		"OccupanciesForBase":              func() error { _, err := f.store.OccupanciesForBase(cctx, mainBase()); return err },
		"OccupanciesOlderThan":            func() error { _, err := f.store.OccupanciesOlderThan(cctx, time.Minute); return err },
		"DispatchedClaims":                func() error { _, err := f.store.DispatchedClaims(cctx, DispatchPathInline); return err },
		"WithStandingOccupancy": func() error {
			return f.store.WithStandingOccupancy(cctx, x, since, func(context.Context, pgx.Tx) error { return nil })
		},
		"MarkMergeDispatchFailed": func() error { return f.store.MarkMergeDispatchFailed(cctx, x, "x") },
	} {
		if err := call(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s canceled = %v, want context.Canceled", name, err)
		}
	}
	if o := f.baseOwnOccupancy(x); o == nil || o.UncertainAt != nil {
		t.Fatalf("occupancy after the error arms = %+v, want standing and certain", o)
	}
}
