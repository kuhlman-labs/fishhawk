package mergequeue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// candidateIDs lists cands' ids in order.
func candidateIDs(cands []Candidate) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.ID)
	}
	return out
}

// TestTrainView_ConsistentSnapshot runs against the real store: the read is
// ONE read-only repeatable-read transaction, so a locking read inside it
// (SELECT ... FOR UPDATE, SQLSTATE 25006) fails this test. The base is
// stopped through Store.Stop BEFORE any candidate is seeded (Stop
// invalidates unreserved candidates), then the train row is set to revision
// 7. Entries A (live), B and C (held) each hold a live candidate; B also has
// an earlier invalidated candidate, which is excluded; A's candidate holds
// the unresolved reservation.
func TestTrainView_ConsistentSnapshot(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	trainID := f.seedTrainRow(mainBase())
	stop, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "landed_tree_mismatch", Detail: "tree t1 != t2"})
	if err != nil || !stop.Changed {
		t.Fatalf("Stop = %+v, %v; want a fresh stop", stop, err)
	}
	f.exec(`UPDATE merge_queue_trains SET revision = 7 WHERE id = $1`, trainID)
	a := f.seedTrainEntry(StateLive, 30*time.Second)
	b := f.seedTrainEntry(StateHeld, 20*time.Second)
	c := f.seedTrainEntry(StateHeld, 10*time.Second)
	gone := f.seedCandidate(trainID, b, 2, "building")
	f.exec(`UPDATE merge_queue_candidates SET state = 'invalidated', invalidated_at = clock_timestamp(),
  invalidation_cause = 'entry_joined' WHERE id = $1`, gone)
	candA := f.seedCandidate(trainID, a, 1, "passed")
	candB := f.seedCandidate(trainID, b, 2, "verifying")
	candC := f.seedCandidate(trainID, c, 3, "building")
	f.seedReservation(candA)

	v, err := f.store.TrainView(ctx, mainBase())
	if err != nil {
		t.Fatalf("TrainView: %v", err)
	}
	if !v.Found || v.Revision != 7 || v.Train.ID != trainID || v.Train.Revision != 7 {
		t.Fatalf("TrainView train = found %v, revision %d, %+v; want train %s at revision 7", v.Found, v.Revision, v.Train, trainID)
	}
	if !v.Train.Stopped || v.Train.StopReason != "landed_tree_mismatch" || v.Train.StopDetail != "tree t1 != t2" || v.Train.StoppedAt == nil {
		t.Fatalf("TrainView stop = %+v; want the landed_tree_mismatch stop with its detail and stopped_at", v.Train)
	}
	if !slices.Equal(slotPairs(v.Slots), slotPairs(chain(a, b, c))) {
		t.Fatalf("TrainView slots = %v, want [A, B, C]", slotPairs(v.Slots))
	}
	for i, want := range []uuid.UUID{candA, candB, candC} {
		if v.Slots[i].LiveCandidateID != want {
			t.Fatalf("slot %d live candidate = %s, want %s", i+1, v.Slots[i].LiveCandidateID, want)
		}
	}
	if v.Slots[0].HeadSHA != "h-"+a.String() || v.Slots[0].RunID != f.runOf(a) {
		t.Fatalf("slot 1 = %+v, want A's run and head", v.Slots[0])
	}
	if got := candidateIDs(v.Candidates); !slices.Equal(got, []uuid.UUID{candA, candB, candC}) {
		t.Fatalf("TrainView candidates = %v, want [candA, candB, candC] (the invalidated %s excluded)", got, gone)
	}
	if v.Candidates[0].State != CandidatePassed || v.Candidates[1].State != CandidateVerifying || v.Candidates[2].State != CandidateBuilding ||
		v.Candidates[0].CandidateSHA != "c-"+a.String() || v.Candidates[2].CandidateSHA != "" {
		t.Fatalf("TrainView candidate states/shas = %+v", v.Candidates)
	}
	if v.Reservation == nil || v.Reservation.CandidateID != candA || v.Reservation.EntryID != a ||
		v.Reservation.TrainID != trainID || v.Reservation.ResolvedAt != nil {
		t.Fatalf("TrainView reservation = %+v, want the unresolved reservation on candA", v.Reservation)
	}

	// A resolved reservation is not the unresolved one.
	f.exec(`UPDATE merge_queue_landing_reservations SET resolved_at = clock_timestamp(), resolution = 'landed'
WHERE candidate_id = $1`, candA)
	if v, err := f.store.TrainView(ctx, mainBase()); err != nil || v.Reservation != nil {
		t.Fatalf("TrainView after resolve = %+v, %v; want no reservation", v.Reservation, err)
	}
	if _, err := f.store.TrainView(ctx, Base{Repo: testRepo}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("TrainView(invalid base) = %v, want ErrInvalidRequest", err)
	}
}

// TestTrainView_NoTrainRowDerivesSlots: with no train row the view is not
// found at revision 0, yet the slots are still derived from the queue;
// candidates are empty and non-nil and there is no reservation.
func TestTrainView_NoTrainRowDerivesSlots(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	empty, err := f.store.TrainView(ctx, mainBase())
	if err != nil || empty.Found || empty.Revision != 0 || empty.Slots == nil || len(empty.Slots) != 0 ||
		empty.Candidates == nil || len(empty.Candidates) != 0 || empty.Reservation != nil {
		t.Fatalf("TrainView(empty base) = %+v, %v; want not found, revision 0, empty non-nil slots and candidates", empty, err)
	}
	a := f.seedTrainEntry(StateLive, 30*time.Second)
	b := f.seedTrainEntry(StateHeld, 20*time.Second)
	v, err := f.store.TrainView(ctx, mainBase())
	if err != nil || v.Found || v.Revision != 0 || v.Train != (Train{}) {
		t.Fatalf("TrainView(no row) = found %v, revision %d, %+v, %v; want not found at revision 0", v.Found, v.Revision, v.Train, err)
	}
	if !slices.Equal(slotPairs(v.Slots), slotPairs(chain(a, b))) {
		t.Fatalf("TrainView(no row) slots = %v, want [A, B]", slotPairs(v.Slots))
	}
	if v.Candidates == nil || len(v.Candidates) != 0 || v.Reservation != nil {
		t.Fatalf("TrainView(no row) = candidates %v, reservation %+v; want empty non-nil and none", v.Candidates, v.Reservation)
	}
}

// TestTrainView_AccountScoped: an untenanted and a tenanted train share the
// repository and base, each with an entry, a live candidate and a
// reservation. Each read sees only its own account's train, and a third
// account sees none.
func TestTrainView_AccountScoped(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	acct, stranger := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{acct, stranger} {
		f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "mq-"+id.String())
	}
	tenanted := Base{AccountID: acct.String(), Repo: testRepo, BaseRef: "main"}

	untenantedTrain := f.seedTrainRow(mainBase())
	f.exec(`UPDATE merge_queue_trains SET revision = 3 WHERE id = $1`, untenantedTrain)
	u := f.seedTrainEntry(StateLive, 30*time.Second)
	candU := f.seedCandidate(untenantedTrain, u, 1, "passed")
	f.seedReservation(candU)

	tenantedTrain := f.seedTrainRow(tenanted)
	f.exec(`UPDATE merge_queue_trains SET revision = 5 WHERE id = $1`, tenantedTrain)
	tr := f.run()
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, tr)
	te := uuid.New()
	f.seed(te, tr, StateHeld, 20*time.Second)
	candT := f.seedCandidate(tenantedTrain, te, 1, "passed")
	f.seedReservation(candT)

	for _, tc := range []struct {
		name  string
		base  Base
		train uuid.UUID
		rev   int64
		entry uuid.UUID
		cand  uuid.UUID
	}{
		{"untenanted", mainBase(), untenantedTrain, 3, u, candU},
		{"tenanted", tenanted, tenantedTrain, 5, te, candT},
	} {
		v, err := f.store.TrainView(ctx, tc.base)
		if err != nil || !v.Found || v.Train.ID != tc.train || v.Revision != tc.rev {
			t.Fatalf("%s TrainView = found %v, train %s, revision %d, %v; want %s at %d", tc.name, v.Found, v.Train.ID, v.Revision, err, tc.train, tc.rev)
		}
		if !slices.Equal(slotPairs(v.Slots), slotPairs(chain(tc.entry))) || !slices.Equal(candidateIDs(v.Candidates), []uuid.UUID{tc.cand}) {
			t.Fatalf("%s TrainView = slots %v, candidates %v; want only its own entry and candidate", tc.name, slotPairs(v.Slots), candidateIDs(v.Candidates))
		}
		if v.Reservation == nil || v.Reservation.CandidateID != tc.cand {
			t.Fatalf("%s TrainView reservation = %+v, want its own on %s", tc.name, v.Reservation, tc.cand)
		}
	}
	v, err := f.store.TrainView(ctx, Base{AccountID: stranger.String(), Repo: testRepo, BaseRef: "main"})
	if err != nil || v.Found || len(v.Slots) != 0 || len(v.Candidates) != 0 || v.Reservation != nil {
		t.Fatalf("stranger TrainView = %+v, %v; want nothing visible", v, err)
	}
}
