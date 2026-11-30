package mergequeue

// train_test.go pins train.go: the persisted D6 stop and its restart restore,
// the operator resume CAS, the per-repository capability outcome, the rebuild
// and the D2 train barrier. Bad state is seeded by construction (SQL); every
// refusal re-reads committed state.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func (f *fixture) readTrain(base Base) Train {
	f.t.Helper()
	// A NEW store on the same pool: the restart restore reads the row only.
	tr, found, err := NewPostgresStore(f.pool).Train(context.Background(), base)
	if err != nil || !found {
		f.t.Fatalf("Train(%+v) = found %v, err %v; want the row", base, found, err)
	}
	return tr
}

func okResume(context.Context, pgx.Tx, TrainResumed) error { return nil }

// TestStop_PersistsAndInvalidatesUnreserved: a stop invalidates every
// unreserved live candidate (train_stopped) through the hook, bumps the
// revision, leaves a reservation untouched and survives a restart (a new
// store reads it back); a repeat keeps the FIRST stop and writes nothing.
func TestStop_PersistsAndInvalidatesUnreserved(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "passed")
	f.seedReservation(tr.candA)
	s, h := f.hooked()
	rev := f.trainRevision(tr.trainID)

	res, err := s.Stop(context.Background(), StopRequest{Base: mainBase(), Reason: StopReasonLandedTreeMismatch, Detail: "tree t1 != t2"})
	if err != nil || !res.Changed {
		t.Fatalf("Stop = %+v, %v; want a changed stop", res, err)
	}
	f.expectHook(h, res.Invalidated, CauseTrainStopped, tr.candB, tr.candC)
	f.assertStates(map[uuid.UUID][2]string{tr.candA: {"passed", ""}})
	if n := f.countUnresolvedReservations(); n != 1 {
		t.Fatalf("unresolved reservations = %d, want the reservation untouched", n)
	}
	got := f.readTrain(mainBase())
	if !got.Stopped || got.StoppedAt == nil || got.StopReason != StopReasonLandedTreeMismatch || got.StopDetail != "tree t1 != t2" {
		t.Fatalf("restored train = %+v, want the persisted stop", got)
	}
	if got.Revision != rev+1 || res.Train.Revision != got.Revision {
		t.Fatalf("revision = %d (result %d), want %d", got.Revision, res.Train.Revision, rev+1)
	}

	again, err := s.Stop(context.Background(), StopRequest{Base: mainBase(), Reason: "other", Detail: "later"})
	if err != nil || again.Changed || again.Invalidated != nil {
		t.Fatalf("repeat Stop = %+v, %v; want Changed=false and nothing invalidated", again, err)
	}
	if after := f.readTrain(mainBase()); after.StopReason != StopReasonLandedTreeMismatch || after.StopDetail != "tree t1 != t2" ||
		!after.StoppedAt.Equal(*got.StoppedAt) || after.Revision != got.Revision {
		t.Fatalf("after repeat stop = %+v, want the first stop kept and the revision unchanged", after)
	}
	if n := len(h.all()); n != 1 {
		t.Fatalf("hook calls = %d, want the repeat stop to call nothing", n)
	}
}

// TestStop_Refusals: an empty reason is refused before SQL (no train row is
// created), as is a malformed base.
func TestStop_Refusals(t *testing.T) {
	f := newFixture(t)
	_, err := f.store.Stop(context.Background(), StopRequest{Base: mainBase()})
	wantErr(t, err, ErrInvalidRequest)
	_, err = f.store.Stop(context.Background(), StopRequest{Base: Base{Repo: testRepo}, Reason: "x"})
	wantErr(t, err, ErrInvalidRequest)
	if n := f.countTrains(); n != 0 {
		t.Fatalf("trains = %d, want a refused stop to write nothing", n)
	}
}

// TestStop_HookErrorRollsBack: a failing invalidation hook rolls the whole
// stop back: the train is not stopped, the revision is unchanged and every
// candidate is still live.
func TestStop_HookErrorRollsBack(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	s, h := f.hooked()
	h.err = errors.New("audit down")
	rev := f.trainRevision(tr.trainID)
	_, err := s.Stop(context.Background(), StopRequest{Base: mainBase(), Reason: "r"})
	wantErr(t, err, ErrInvalidationUnrecorded)
	if got := f.readTrain(mainBase()); got.Stopped || got.StoppedAt != nil || got.Revision != rev {
		t.Fatalf("train after a failed hook = %+v, want it unstopped at revision %d", got, rev)
	}
	f.expectLive(tr.candidates...)
}

// TestStop_EnsuresTrainRow: stopping a depth-1 base (no train row) creates
// the row stopped, so the stop persists before any candidate exists.
func TestStop_EnsuresTrainRow(t *testing.T) {
	f := newFixture(t)
	if _, err := f.store.Stop(context.Background(), StopRequest{Base: mainBase(), Reason: "r"}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := f.readTrain(mainBase()); !got.Stopped || got.StopDetail != "" {
		t.Fatalf("train = %+v, want a stopped row with no detail", got)
	}
}

// TestResume_RecordsOperatorResume: a resume clears the stop by CAS on its
// stopped_at, persists the resume record, retains the stop columns, bumps
// the revision and calls Record in-transaction. A Record error rolls it
// back; a stale stopped_at never clears a NEWER stop; a train that is not
// stopped is refused.
func TestResume_RecordsOperatorResume(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "first"}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped := f.readTrain(mainBase())

	// Record error: rolled back, still stopped, no resume record.
	boom := errors.New("audit down")
	_, err := f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: *stopped.StoppedAt, Actor: "op", Reason: "checked",
		Record: func(context.Context, pgx.Tx, TrainResumed) error { return boom }})
	wantErr(t, err, boom)
	if got := f.readTrain(mainBase()); !got.Stopped || got.ResumedAt != nil || got.Revision != stopped.Revision {
		t.Fatalf("after a failed Record = %+v, want the stop intact", got)
	}

	var recorded TrainResumed
	res, err := f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: *stopped.StoppedAt, Actor: "op", Reason: "checked",
		Record: func(ctx context.Context, tx pgx.Tx, r TrainResumed) error {
			var inTx bool
			if err := tx.QueryRow(ctx, `SELECT stopped FROM merge_queue_trains WHERE id = $1`, r.Train.ID).Scan(&inTx); err != nil {
				return err
			}
			if inTx {
				t.Errorf("Record saw the train still stopped in its own tx")
			}
			recorded = r
			return nil
		}})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	got := f.readTrain(mainBase())
	if got.Stopped || got.ResumedAt == nil || got.ResumedBy != "op" || got.ResumeReason != "checked" {
		t.Fatalf("resumed train = %+v, want the resume record", got)
	}
	if got.StopReason != "first" || got.StoppedAt == nil || !got.StoppedAt.Equal(*stopped.StoppedAt) {
		t.Fatalf("resumed train = %+v, want the stop columns retained", got)
	}
	if got.Revision != stopped.Revision+1 || res.Train.Revision != got.Revision || recorded.Train.Revision != got.Revision {
		t.Fatalf("revision = %d (result %d, recorded %d), want %d", got.Revision, res.Train.Revision, recorded.Train.Revision, stopped.Revision+1)
	}

	// Not stopped: a second resume of the same stop is refused, nothing moves.
	_, err = f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: *stopped.StoppedAt, Actor: "op2", Reason: "again", Record: okResume})
	wantErr(t, err, ErrStateConflict)
	if again := f.readTrain(mainBase()); again.ResumedBy != "op" || !again.ResumedAt.Equal(*got.ResumedAt) || again.Revision != got.Revision {
		t.Fatalf("after a resume of a resumed train = %+v, want the first resume record kept", again)
	}

	// Stale: a newer stop is never cleared by a resume naming the older one.
	if _, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "second"}); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	newer := f.readTrain(mainBase())
	_, err = f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: *stopped.StoppedAt, Actor: "op", Reason: "stale", Record: okResume})
	wantErr(t, err, ErrStateConflict)
	if after := f.readTrain(mainBase()); !after.Stopped || after.StopReason != "second" || after.Revision != newer.Revision {
		t.Fatalf("after a stale resume = %+v, want the newer stop intact", after)
	}
}

// TestResume_Refusals: request validation before SQL, and a base with no
// train row (ErrNotFound) or a train row never stopped (ErrStateConflict).
func TestResume_Refusals(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	at := time.Now()
	for name, req := range map[string]ResumeRequest{
		"no record":     {Base: mainBase(), StoppedAt: at, Actor: "op", Reason: "r"},
		"no stopped_at": {Base: mainBase(), Actor: "op", Reason: "r", Record: okResume},
		"no actor":      {Base: mainBase(), StoppedAt: at, Reason: "r", Record: okResume},
		"no reason":     {Base: mainBase(), StoppedAt: at, Actor: "op", Record: okResume},
		"bad base":      {Base: Base{Repo: testRepo}, StoppedAt: at, Actor: "op", Reason: "r", Record: okResume},
	} {
		if _, err := f.store.Resume(ctx, req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	_, err := f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: at, Actor: "op", Reason: "r", Record: okResume})
	wantErr(t, err, ErrNotFound)
	f.seedTrainRow(mainBase())
	_, err = f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: at, Actor: "op", Reason: "r", Record: okResume})
	wantErr(t, err, ErrStateConflict)
	if got := f.readTrain(mainBase()); got.ResumedAt != nil || got.Revision != 0 {
		t.Fatalf("never-stopped train after a resume = %+v, want it untouched", got)
	}
}

// TestCapabilityOutcome_NewestPerRepoAccountScoped: the newest outcome
// across the repository's bases wins; every record restamps; another
// account's row is invisible and the untenanted scope works; an invalid
// outcome is refused before SQL.
func TestCapabilityOutcome_NewestPerRepoAccountScoped(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	release := Base{Repo: testRepo, BaseRef: "release"}
	read := func(acct string) (CapabilityReading, bool) {
		t.Helper()
		r, found, err := f.store.CapabilityOutcome(ctx, acct, testRepo)
		if err != nil {
			t.Fatalf("CapabilityOutcome: %v", err)
		}
		return r, found
	}
	if _, found := read(""); found {
		t.Fatal("CapabilityOutcome with nothing recorded = found, want none")
	}
	if _, err := f.store.RecordCapabilityOutcome(ctx, mainBase(), "maybe"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid outcome err = %v, want ErrInvalidRequest", err)
	}
	if _, err := f.store.RecordCapabilityOutcome(ctx, Base{Repo: testRepo}, CapabilityPresent); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad base err = %v, want ErrInvalidRequest", err)
	}
	if n := f.countTrains(); n != 0 {
		t.Fatalf("trains = %d, want the invalid outcome to write nothing", n)
	}
	if _, _, err := f.store.CapabilityOutcome(ctx, "not-a-uuid", testRepo); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad account err = %v, want ErrInvalidRequest", err)
	}

	record := func(base Base, o TrainCapability, wantChanged bool) {
		t.Helper()
		changed, err := f.store.RecordCapabilityOutcome(ctx, base, o)
		if err != nil || changed != wantChanged {
			t.Fatalf("RecordCapabilityOutcome(%s, %s) = %v, %v; want changed %v", base.BaseRef, o, changed, err, wantChanged)
		}
	}
	record(mainBase(), CapabilityAbsent, true)
	if r, _ := read(""); r.Outcome != CapabilityAbsent || r.BaseRef != "main" {
		t.Fatalf("reading = %+v, want absent on main", r)
	}
	record(release, CapabilityPresent, true)
	if r, _ := read(""); r.Outcome != CapabilityPresent || r.BaseRef != "release" {
		t.Fatalf("reading = %+v, want present on release (the newest)", r)
	}
	// The same outcome again is not a change, but restamps and so is newest.
	record(mainBase(), CapabilityAbsent, false)
	if r, _ := read(""); r.Outcome != CapabilityAbsent || r.BaseRef != "main" {
		t.Fatalf("reading = %+v, want main's restamped absent", r)
	}

	acct := uuid.New().String()
	tenanted := Base{AccountID: acct, Repo: testRepo, BaseRef: "main"}
	record(tenanted, CapabilityPresent, true)
	if r, _ := read(""); r.Outcome != CapabilityAbsent {
		t.Fatalf("untenanted reading = %+v, want the other account's newer present invisible", r)
	}
	if r, found := read(acct); !found || r.Outcome != CapabilityPresent {
		t.Fatalf("tenanted reading = %+v (found %v), want its own present", r, found)
	}
	if _, found := read(uuid.New().String()); found {
		t.Fatal("an account with nothing recorded read another scope's outcome")
	}
}

// TestRebuild_CauseClosedSet: a rebuild invalidates every unreserved live
// candidate with its cause and bumps the revision; a cause outside
// {base_tree_changed, depth_changed} is refused with nothing written; a base
// with no train row is a no-op that creates none.
func TestRebuild_CauseClosedSet(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	f.seedReservation(tr.candA)
	s, h := f.hooked()
	rev := f.trainRevision(tr.trainID)
	for _, bad := range []InvalidationCause{CausePromoted, CauseTrainStopped, "nope"} {
		if _, err := s.Rebuild(ctx, mainBase(), bad); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("Rebuild(%q) err = %v, want ErrInvalidRequest", bad, err)
		}
	}
	if _, err := s.Rebuild(ctx, Base{Repo: testRepo}, CauseDepthChanged); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Rebuild(bad base) err = %v, want ErrInvalidRequest", err)
	}
	f.expectLive(tr.candidates...)
	if got := f.trainRevision(tr.trainID); got != rev {
		t.Fatalf("revision after refused rebuilds = %d, want %d", got, rev)
	}

	invs, err := s.Rebuild(ctx, mainBase(), CauseBaseTreeChanged)
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	f.expectHook(h, invs, CauseBaseTreeChanged, tr.candB, tr.candC)
	f.expectLive(tr.candA)
	if got := f.trainRevision(tr.trainID); got != rev+1 {
		t.Fatalf("revision = %d, want %d", got, rev+1)
	}

	other := Base{Repo: testRepo, BaseRef: "release"}
	if invs, err := s.Rebuild(ctx, other, CauseDepthChanged); err != nil || invs != nil {
		t.Fatalf("Rebuild(no train row) = %v, %v; want a no-op", invs, err)
	}
	if n := f.countTrains(); n != 1 {
		t.Fatalf("trains = %d, want the no-train rebuild to create none", n)
	}
}

// TestSetTrainBarrier_TruncatesAndClears: B's barrier truncates the train at
// B, invalidating B and C (barrier_changed) and keeping A; a following
// CreateCandidate for C is refused; an unchanged barrier writes nothing;
// clearing it invalidates nothing, bumps the revision and restores the slots.
func TestSetTrainBarrier_TruncatesAndClears(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	tr := f.abc(StateHeld, "verifying")
	s, h := f.hooked()
	rev := f.trainRevision(tr.trainID)

	res, err := s.SetTrainBarrier(ctx, tr.b, BarrierNoVerifyCommand)
	if err != nil || !res.Changed || res.Entry.TrainBarrier != string(BarrierNoVerifyCommand) {
		t.Fatalf("SetTrainBarrier = %+v, %v; want B barred", res, err)
	}
	f.expectHook(h, res.Invalidated, CauseBarrierChanged, tr.candB, tr.candC)
	f.expectLive(tr.candA)
	gotRev, slots, err := s.TrainOrder(ctx, mainBase())
	if err != nil || gotRev != rev+1 || len(slots) != 1 || slots[0].EntryID != tr.a {
		t.Fatalf("TrainOrder = %d, %v, %v; want revision %d and slots [A]", gotRev, slots, err, rev+1)
	}

	// No candidate is built for C behind the barrier.
	a := f.readCandidate(tr.candA)
	_, err = s.CreateCandidate(ctx, CreateCandidateRequest{Base: mainBase(), EntryID: tr.c, Position: 2,
		PredecessorCandidateID: a.ID, PredecessorSHA: a.CandidateSHA, PredecessorTreeSHA: a.CandidateTreeSHA,
		HeadSHA: f.entry(tr.c).AnchoredHeadSHA, VerifyConfig: testVerifyConfig, Depth: 3, TrainRevision: gotRev})
	wantErr(t, err, ErrStaleCandidate)

	// Unchanged: nothing written.
	same, err := s.SetTrainBarrier(ctx, tr.b, BarrierNoVerifyCommand)
	if err != nil || same.Changed || same.Invalidated != nil || f.trainRevision(tr.trainID) != rev+1 {
		t.Fatalf("repeat SetTrainBarrier = %+v, %v (revision %d); want a no-op", same, err, f.trainRevision(tr.trainID))
	}

	cleared, err := s.SetTrainBarrier(ctx, tr.b, "")
	if err != nil || !cleared.Changed || cleared.Entry.TrainBarrier != "" || cleared.Invalidated != nil {
		t.Fatalf("clear = %+v, %v; want the barrier cleared, nothing invalidated", cleared, err)
	}
	if n := len(h.all()); n != 1 {
		t.Fatalf("hook calls = %d, want the clear to invalidate nothing", n)
	}
	f.expectLive(tr.candA)
	if gotRev, slots, _ := s.TrainOrder(ctx, mainBase()); gotRev != rev+2 || len(slots) != 3 {
		t.Fatalf("after clear: revision %d, %d slots; want %d and [A, B, C]", gotRev, len(slots), rev+2)
	}
}

// TestSetTrainBarrier_Refusals: an unknown reason is refused before SQL, a
// settled entry is ErrStateConflict with its barrier still NULL, and an
// unknown entry is ErrNotFound.
func TestSetTrainBarrier_Refusals(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	held := f.seedTrainEntry(StateHeld, 20*time.Second)
	if _, err := f.store.SetTrainBarrier(ctx, held, "flaky"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("unknown reason err = %v, want ErrInvalidRequest", err)
	}
	if got := f.entry(held).TrainBarrier; got != "" {
		t.Fatalf("barrier = %q after an unknown reason, want none", got)
	}
	merged := f.seedTrainEntry(StateHeld, 30*time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'merged', settled_at = clock_timestamp() WHERE id = $1`, merged)
	_, err := f.store.SetTrainBarrier(ctx, merged, BarrierNoVerifyCommand)
	wantErr(t, err, ErrStateConflict)
	if got := f.entry(merged).TrainBarrier; got != "" {
		t.Fatalf("settled entry barrier = %q, want none", got)
	}
	_, err = f.store.SetTrainBarrier(ctx, uuid.New(), BarrierNoVerifyCommand)
	wantErr(t, err, ErrNotFound)
}

// TestTrainStore_UntenantedDistinctFromTenanted: the untenanted train and an
// account's train on the same (repo, base) are two rows; stopping and
// resuming one never touches the other.
func TestTrainStore_UntenantedDistinctFromTenanted(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	tenanted := Base{AccountID: uuid.New().String(), Repo: testRepo, BaseRef: "main"}
	if _, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "untenanted"}); err != nil {
		t.Fatalf("Stop(untenanted): %v", err)
	}
	if _, found, err := f.store.Train(ctx, tenanted); found || err != nil {
		t.Fatalf("Train(tenanted) = found %v, %v; want no row", found, err)
	}
	if _, err := f.store.Stop(ctx, StopRequest{Base: tenanted, Reason: "tenanted"}); err != nil {
		t.Fatalf("Stop(tenanted): %v", err)
	}
	if n := f.countTrains(); n != 2 {
		t.Fatalf("trains = %d, want two distinct rows", n)
	}
	u := f.readTrain(mainBase())
	if _, err := f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: *u.StoppedAt, Actor: "op", Reason: "r", Record: okResume}); err != nil {
		t.Fatalf("Resume(untenanted): %v", err)
	}
	if got := f.readTrain(tenanted); !got.Stopped || got.StopReason != "tenanted" || got.Base.AccountID != tenanted.AccountID {
		t.Fatalf("tenanted train = %+v, want it still stopped", got)
	}
	if got := f.readTrain(mainBase()); got.Stopped || got.Base.AccountID != "" {
		t.Fatalf("untenanted train = %+v, want it resumed", got)
	}
}

// ---- injected database faults ----

// injectFault makes every op statement on table raise (SQLSTATE P0001) until
// the returned func drops the trigger. The database is per-test, so a fault
// never leaks into another test.
func (f *fixture) injectFault(table, op string) (unfault func()) {
	f.t.Helper()
	f.exec(`CREATE OR REPLACE FUNCTION mq_test_injected_fault() RETURNS trigger LANGUAGE plpgsql AS
$$BEGIN RAISE EXCEPTION 'injected fault: % on %', TG_OP, TG_TABLE_NAME; END$$`)
	name := pgx.Identifier{"mq_test_fault_" + table + "_" + strings.ToLower(op)}.Sanitize()
	f.exec(`CREATE TRIGGER ` + name + ` BEFORE ` + op + ` ON ` + table +
		` FOR EACH STATEMENT EXECUTE FUNCTION mq_test_injected_fault()`)
	return func() { f.t.Helper(); f.exec(`DROP TRIGGER ` + name + ` ON ` + table) }
}

// wantPgCode asserts err carries a PostgreSQL error with SQLSTATE code, so a
// refusal is proven to come from the injected fault and not another path.
func wantPgCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("err = %v, want SQLSTATE %s", err, code)
	}
}

const sqlstateRaise, sqlstateLockNotAvailable = "P0001", "55P03"

// TestTrainStore_InsertFaultRollsBack: a failing train-row insert surfaces
// from Stop and RecordCapabilityOutcome and leaves no row behind.
func TestTrainStore_InsertFaultRollsBack(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	defer f.injectFault("merge_queue_trains", "INSERT")()
	_, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "r"})
	wantPgCode(t, err, sqlstateRaise)
	_, err = f.store.RecordCapabilityOutcome(ctx, mainBase(), CapabilityPresent)
	wantPgCode(t, err, sqlstateRaise)
	if n := f.countTrains(); n != 0 {
		t.Fatalf("trains = %d, want a failed insert to leave none", n)
	}
}

// TestTrainStore_TrainUpdateFaultRollsBack: a failing train-row update
// surfaces from Stop, Resume, RecordCapabilityOutcome and Rebuild's revision
// bump, and every one leaves the committed train as it was.
func TestTrainStore_TrainUpdateFaultRollsBack(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	release := Base{Repo: testRepo, BaseRef: "release"}
	f.seedTrainRow(release)
	if _, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "first"}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped := f.readTrain(mainBase())
	unfault := f.injectFault("merge_queue_trains", "UPDATE")

	_, err := f.store.Stop(ctx, StopRequest{Base: release, Reason: "r"})
	wantPgCode(t, err, sqlstateRaise)
	_, err = f.store.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: *stopped.StoppedAt, Actor: "op", Reason: "r", Record: okResume})
	wantPgCode(t, err, sqlstateRaise)
	_, err = f.store.RecordCapabilityOutcome(ctx, mainBase(), CapabilityAbsent)
	wantPgCode(t, err, sqlstateRaise)
	_, err = f.store.Rebuild(ctx, mainBase(), CauseDepthChanged)
	wantPgCode(t, err, sqlstateRaise)
	unfault()

	if got := f.readTrain(release); got.Stopped || got.Revision != 0 {
		t.Fatalf("release train = %+v, want it unstopped at revision 0", got)
	}
	if got := f.readTrain(mainBase()); !got.Stopped || got.ResumedAt != nil || got.CapabilityOutcome != "" || got.Revision != stopped.Revision {
		t.Fatalf("main train = %+v, want the stop intact, no capability and revision %d", got, stopped.Revision)
	}
}

// TestTrainStore_CandidateUpdateFaultRollsBack: a failing candidate
// invalidation surfaces from Stop and Rebuild; the train stays unstopped at
// its revision and every candidate stays live.
func TestTrainStore_CandidateUpdateFaultRollsBack(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	rev := f.trainRevision(tr.trainID)
	defer f.injectFault("merge_queue_candidates", "UPDATE")()
	_, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "r"})
	wantPgCode(t, err, sqlstateRaise)
	_, err = f.store.Rebuild(ctx, mainBase(), CauseBaseTreeChanged)
	wantPgCode(t, err, sqlstateRaise)
	if got := f.readTrain(mainBase()); got.Stopped || got.Revision != rev {
		t.Fatalf("train = %+v, want it unstopped at revision %d", got, rev)
	}
	f.expectLive(tr.candidates...)
}

// TestSetTrainBarrier_WriteAndHookFaultsRollBack: a failing barrier write and
// a failing invalidation hook each surface and leave B unbarred, every
// candidate live and the revision unchanged.
func TestSetTrainBarrier_WriteAndHookFaultsRollBack(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	tr := f.abc(StateHeld, "building")
	rev := f.trainRevision(tr.trainID)
	assertUntouched := func() {
		t.Helper()
		if got := f.entry(tr.b).TrainBarrier; got != "" {
			t.Fatalf("barrier = %q, want none", got)
		}
		f.expectLive(tr.candidates...)
		if got := f.trainRevision(tr.trainID); got != rev {
			t.Fatalf("revision = %d, want %d", got, rev)
		}
	}

	unfault := f.injectFault("merge_candidate_queue_entries", "UPDATE")
	_, err := f.store.SetTrainBarrier(ctx, tr.b, BarrierNoVerifyCommand)
	wantPgCode(t, err, sqlstateRaise)
	unfault()
	assertUntouched()

	s, h := f.hooked()
	h.err = errors.New("audit down")
	_, err = s.SetTrainBarrier(ctx, tr.b, BarrierNoVerifyCommand)
	wantErr(t, err, ErrInvalidationUnrecorded)
	assertUntouched()
}

// TestTrainStore_LockWaitsSurface: on a pool whose lock_timeout bounds every
// wait, a base advisory lock held elsewhere fails Stop at the lock, and a
// train row locked elsewhere fails Stop, Resume and RecordCapabilityOutcome
// at the row read; nothing is written.
func TestTrainStore_LockWaitsSurface(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cfg := f.pool.Config()
	params := map[string]string{"lock_timeout": "50ms"}
	for k, v := range cfg.ConnConfig.RuntimeParams {
		if k != "lock_timeout" {
			params[k] = v
		}
	}
	cfg.ConnConfig.RuntimeParams = params
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	s := NewPostgresStore(pool)
	holding := func(sql string, args ...any) (release func()) {
		t.Helper()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin holder: %v", err)
		}
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("holder: %v", err)
		}
		return func() { _ = tx.Rollback(ctx) }
	}

	release := holding(`SELECT pg_advisory_xact_lock($1)`, lockKey("", testRepo, "main"))
	_, err = s.Stop(ctx, StopRequest{Base: mainBase(), Reason: "r"})
	release()
	wantPgCode(t, err, sqlstateLockNotAvailable)
	if n := f.countTrains(); n != 0 {
		t.Fatalf("trains = %d, want a lock-refused stop to write nothing", n)
	}

	if _, err := f.store.Stop(ctx, StopRequest{Base: mainBase(), Reason: "first"}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped := f.readTrain(mainBase())
	release = holding(`SELECT 1 FROM merge_queue_trains WHERE id = $1 FOR UPDATE`, stopped.ID)
	_, err = s.Resume(ctx, ResumeRequest{Base: mainBase(), StoppedAt: *stopped.StoppedAt, Actor: "op", Reason: "r", Record: okResume})
	wantPgCode(t, err, sqlstateLockNotAvailable)
	_, err = s.Stop(ctx, StopRequest{Base: mainBase(), Reason: "second"})
	wantPgCode(t, err, sqlstateLockNotAvailable)
	_, err = s.RecordCapabilityOutcome(ctx, mainBase(), CapabilityPresent)
	wantPgCode(t, err, sqlstateLockNotAvailable)
	release()
	if got := f.readTrain(mainBase()); !got.Stopped || got.ResumedAt != nil || got.CapabilityOutcome != "" || got.Revision != stopped.Revision {
		t.Fatalf("train = %+v, want the first stop intact and nothing else written", got)
	}
}

// TestTrainStore_CanceledContext: the pool reads and transactions surface a
// canceled context.
func TestTrainStore_CanceledContext(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := f.store.CapabilityOutcome(ctx, "", testRepo); !errors.Is(err, context.Canceled) {
		t.Fatalf("CapabilityOutcome(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := f.store.Rebuild(ctx, mainBase(), CauseDepthChanged); !errors.Is(err, context.Canceled) {
		t.Fatalf("Rebuild(canceled) err = %v, want context.Canceled", err)
	}
}
