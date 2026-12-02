package mergequeue

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// ADR-156 D3 barrier wiring (#5753 slice 1): admission, the atomic pass
// start (W2), the return to place (W1), the candidate barrier and the D5
// in-effect claim refusal. Every assertion reads COMMITTED state after the
// call returns.

// sentinelRecord is a pass-start Record that inserts a sentinel train row on
// base "sentinel-<n>" inside the pass-start transaction and counts its calls.
type sentinelRecord struct {
	calls int
	fail  error
}

func (r *sentinelRecord) record(ctx context.Context, tx pgx.Tx) error {
	r.calls++
	if _, err := tx.Exec(ctx, `INSERT INTO merge_queue_trains (repo, base_ref) VALUES ($1, 'sentinel')`, testRepo); err != nil {
		return err
	}
	return r.fail
}

func (f *fixture) sentinels() int { return f.countWhere("merge_queue_trains", "base_ref = 'sentinel'") }

// triggerRecord appends a non-fan_in merge-candidate trigger for runID on its
// chain INSIDE the pass-start transaction (the server's Record shape).
func triggerRecord(runID uuid.UUID) PassRecordFunc {
	return func(ctx context.Context, tx pgx.Tx) error {
		payload, _ := json.Marshal(map[string]string{"cause": "base_advance"})
		_, err := audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{RunID: runID,
			Category: "stage_merge_candidate_verify_triggered", Payload: payload})
		return err
	}
}

func (f *fixture) appendVerified(runID uuid.UUID) {
	f.t.Helper()
	if _, err := audit.NewPostgresRepository(f.pool).Append(context.Background(), audit.AppendParams{
		RunID: &runID, Category: "merge_candidate_verified", Payload: json.RawMessage(`{"outcome":"passed"}`)}); err != nil {
		f.t.Fatalf("append verdict: %v", err)
	}
}

func (f *fixture) runOfEntry(id uuid.UUID) uuid.UUID { return f.entry(id).RunID }

func (f *fixture) startEntryPass(runID uuid.UUID, rec PassRecordFunc) (StartEntryPassResult, error) {
	return f.store.StartEntryPass(context.Background(), StartEntryPassRequest{RunID: runID, Base: mainBase(), Record: rec})
}

func TestMergeWindowBarrier_AdmissionRefused(t *testing.T) {
	t.Run("held entry", func(t *testing.T) {
		f := newFixture(t)
		held := f.seedTrainEntry(StateHeld, time.Minute)
		w := f.openWindow(mainBase(), 1)
		a := f.admitNext(mainBase())
		if a.Admitted || a.Window == nil || *a.Window != w.ID {
			t.Fatalf("AdmitNext = %+v, want not admitted with Window %s", a, w.ID)
		}
		if got := f.entry(held); got.State != StateHeld {
			t.Fatalf("held entry state = %s after a barred admission, want held", got.State)
		}
		// After release the same entry is admitted.
		if _, _, err := f.store.ReleaseMergeWindow(context.Background(), w.ID, mainBase(), "operator:bob", nil); err != nil {
			t.Fatalf("release: %v", err)
		}
		if a := f.admitNext(mainBase()); !a.Admitted || a.Entry.ID != held {
			t.Fatalf("AdmitNext after release = %+v, want %s admitted", a, held)
		}
	})
	t.Run("A2 occupant admission is barred too", func(t *testing.T) {
		f := newFixture(t)
		other := f.seedTrainEntry(StateHeld, 2*time.Minute)
		occupant := f.run()
		own := f.baseOwnSeedEntry(occupant, "main", StateHeld, time.Minute)
		f.baseOwnSeedOccupancy(occupant, "main", false)
		w := f.openWindow(mainBase(), 1)
		a := f.admitNext(mainBase())
		if a.Admitted || a.Occupant || a.Window == nil || *a.Window != w.ID {
			t.Fatalf("AdmitNext = %+v, want not admitted with Window %s", a, w.ID)
		}
		for _, id := range []uuid.UUID{other, own} {
			if got := f.entry(id); got.State != StateHeld {
				t.Fatalf("entry %s state = %s, want held", id, got.State)
			}
		}
	})
	t.Run("a live entry still answers the line", func(t *testing.T) {
		f := newFixture(t)
		live := f.liveEntry(PhaseVerifying, false)
		f.openWindow(mainBase(), 1)
		if a := f.admitNext(mainBase()); a.Admitted || a.Window != nil || a.Entry == nil || a.Entry.ID != live {
			t.Fatalf("AdmitNext = %+v, want the live entry holding the line", a)
		}
	})
}

func TestStartEntryPass_WindowRefusedWritesNothing(t *testing.T) {
	f := newFixture(t)
	e := f.liveEntry(PhaseAdmitted, false)
	runID := f.runOfEntry(e)
	w := f.openWindow(mainBase(), 1)
	rec := &sentinelRecord{}
	_, err := f.startEntryPass(runID, rec.record)
	var be *MergeWindowBarrierError
	if !errors.Is(err, ErrMergeWindowBarrier) || !errors.As(err, &be) || be.Window.ID != w.ID {
		t.Fatalf("StartEntryPass under a window = %v, want *MergeWindowBarrierError naming %s", err, w.ID)
	}
	if rec.calls != 0 || f.sentinels() != 0 {
		t.Fatalf("Record calls = %d, sentinels = %d under a window; want 0, 0", rec.calls, f.sentinels())
	}
	if got := f.entry(e).Phase; got != PhaseAdmitted {
		t.Fatalf("phase = %q after a refused start, want admitted", got)
	}
	// Without a window the same start records once and stamps verifying.
	if _, _, err := f.store.ReleaseMergeWindow(context.Background(), w.ID, mainBase(), "operator:bob", nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	res, err := f.startEntryPass(runID, rec.record)
	if err != nil || !res.Stamped || res.Entry == nil || res.Entry.Phase != PhaseVerifying {
		t.Fatalf("StartEntryPass = %+v, %v; want stamped verifying", res, err)
	}
	if rec.calls != 1 || f.sentinels() != 1 || f.entry(e).Phase != PhaseVerifying {
		t.Fatalf("calls %d, sentinels %d, phase %q; want 1, 1, verifying", rec.calls, f.sentinels(), f.entry(e).Phase)
	}
}

func TestStartEntryPass_RecordErrorRollsBackPhase(t *testing.T) {
	f := newFixture(t)
	e := f.liveEntry(PhaseAdmitted, false)
	boom := errors.New("trigger append failed")
	rec := &sentinelRecord{fail: boom}
	if _, err := f.startEntryPass(f.runOfEntry(e), rec.record); !errors.Is(err, boom) {
		t.Fatalf("StartEntryPass with a failing Record = %v, want boom", err)
	}
	if got := f.entry(e).Phase; got != PhaseAdmitted || f.sentinels() != 0 {
		t.Fatalf("phase %q, sentinels %d after a failed Record; want admitted, 0", got, f.sentinels())
	}
}

func TestStartEntryPass_PhaseSet(t *testing.T) {
	for _, from := range []Phase{PhaseAdmitted, PhaseAdvancing, PhaseUnverified, PhasePassed, PhaseVerifying} {
		t.Run(string(from), func(t *testing.T) {
			f := newFixture(t)
			e := f.liveEntry(from, false)
			res, err := f.startEntryPass(f.runOfEntry(e), (&sentinelRecord{}).record)
			if err != nil || f.entry(e).Phase != PhaseVerifying || res.Stamped != (from != PhaseVerifying) {
				t.Fatalf("StartEntryPass from %s = %+v, %v; phase %q, want verifying", from, res, err, f.entry(e).Phase)
			}
		})
	}
	for _, from := range []Phase{PhaseMerging, PhaseSettling} {
		t.Run(string(from)+" commits the trigger alone", func(t *testing.T) {
			f := newFixture(t)
			e := f.liveEntry(from, false)
			res, err := f.startEntryPass(f.runOfEntry(e), (&sentinelRecord{}).record)
			if err != nil || res.Stamped || f.entry(e).Phase != from || f.sentinels() != 1 {
				t.Fatalf("StartEntryPass from %s = %+v, %v; phase %q, sentinels %d", from, res, err, f.entry(e).Phase, f.sentinels())
			}
		})
	}
	t.Run("held entry commits the trigger alone", func(t *testing.T) {
		f := newFixture(t)
		e := f.seedTrainEntry(StateHeld, time.Minute)
		res, err := f.startEntryPass(f.runOfEntry(e), (&sentinelRecord{}).record)
		if err != nil || res.Stamped || res.Entry != nil || f.entry(e).State != StateHeld || f.sentinels() != 1 {
			t.Fatalf("StartEntryPass on a held entry = %+v, %v", res, err)
		}
	})
}

// TestStartEntryPass_PassedRebasedThenWindowWaits is approval condition C2:
// (a) a passed, no-intent entry re-anchored onto a new head starts its pass,
// verifying in the trigger's transaction; (b) a window opened after that
// start does not take effect until the verdict settles, even with the phase
// stamp forced off (the trigger leg of blocker (a)).
func TestStartEntryPass_PassedRebasedThenWindowWaits(t *testing.T) {
	f := newFixture(t)
	e := f.liveEntry(PhasePassed, false)
	runID := f.runOfEntry(e)
	moved, err := f.store.Reanchor(context.Background(), e, "h-rebased", "base-new")
	if err != nil || moved.Phase != PhasePassed {
		t.Fatalf("Reanchor = %+v, %v; want phase passed kept", moved, err)
	}
	res, err := f.startEntryPass(runID, triggerRecord(runID))
	if err != nil || !res.Stamped || f.entry(e).Phase != PhaseVerifying {
		t.Fatalf("StartEntryPass on a rebased passed entry = %+v, %v; phase %q", res, err, f.entry(e).Phase)
	}
	w := f.openWindow(mainBase(), 1)
	f.expectBlocked(w, runningPass, "running_pass (verifying)")
	// Force the phase stamp off: the live trigger alone still blocks.
	f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'passed' WHERE id = $1`, e)
	f.expectBlocked(w, runningPass, "running_pass (live trigger)")
	f.appendVerified(runID)
	f.expectEffect(w)
}

func TestReturnEntryToPrePass_KeepsPlace(t *testing.T) {
	f := newFixture(t)
	a := f.liveEntry(PhaseVerifying, false)
	b := f.seedTrainEntry(StateHeld, 30*time.Second)
	before := f.entry(a)
	got, err := f.store.ReturnEntryToPrePass(context.Background(), a, before.AdmissionEpoch)
	if err != nil || got.State != StateHeld || got.Phase != "" || got.AdmittedAt != nil || !got.EnqueuedAt.Equal(before.EnqueuedAt) {
		t.Fatalf("ReturnEntryToPrePass = %+v, %v; want held at its original enqueued_at, phase cleared", got, err)
	}
	if adm := f.admitNext(mainBase()); !adm.Admitted || adm.Entry.ID != a {
		t.Fatalf("next AdmitNext = %+v, want %s (not %s) re-admitted first", adm, a, b)
	}
	// Any phase but verifying is a conflict and writes nothing.
	cur := f.entry(a)
	if _, err := f.store.ReturnEntryToPrePass(context.Background(), a, cur.AdmissionEpoch); !errors.Is(err, ErrStateConflict) {
		t.Fatalf("ReturnEntryToPrePass on phase %q = %v, want ErrStateConflict", cur.Phase, err)
	}
	if after := f.entry(a); after.State != StateLive || after.Phase != cur.Phase {
		t.Fatalf("entry after a refused return = %s/%s, want live/%s", after.State, after.Phase, cur.Phase)
	}
}

// TestReturnEntryToPrePass_NoRevisionChange is approval condition C8: the
// FIFO-first live entry returned to held keeps the slot order, so the train
// revision and the live candidates are unchanged.
func TestReturnEntryToPrePass_NoRevisionChange(t *testing.T) {
	f := newFixture(t)
	s, h := f.hooked()
	tr := f.abc(StateLive, "verifying")
	f.exec(`UPDATE merge_candidate_queue_entries SET phase = 'verifying' WHERE id = $1`, tr.a)
	rev := f.trainRevision(tr.trainID)
	if _, err := s.ReturnEntryToPrePass(context.Background(), tr.a, f.entry(tr.a).AdmissionEpoch); err != nil {
		t.Fatalf("ReturnEntryToPrePass: %v", err)
	}
	if got := f.trainRevision(tr.trainID); got != rev {
		t.Fatalf("train revision = %d after the return, want %d", got, rev)
	}
	for _, c := range tr.candidates {
		if st, cause := f.candidateState(c); st != "verifying" || cause != "" {
			t.Fatalf("candidate %s = %s/%s after the return, want verifying", c, st, cause)
		}
	}
	if len(h.calls) != 0 {
		t.Fatalf("invalidation hook calls = %d, want 0", len(h.calls))
	}
}

func TestMergeWindowBarrier_CreateCandidateRefused(t *testing.T) {
	f := newTrainFix(t)
	w := f.openWindow(mainBase(), 1)
	_, err := f.s.CreateCandidate(context.Background(), f.req(f.a, 1, nil))
	var be *MergeWindowBarrierError
	if !errors.As(err, &be) || be.Window.ID != w.ID {
		t.Fatalf("CreateCandidate under a window = %v, want *MergeWindowBarrierError naming %s", err, w.ID)
	}
	if n := f.countCandidates(); n != 0 {
		t.Fatalf("candidates = %d after a barred creation, want 0", n)
	}
}

func TestMergeWindowBarrier_LateMarkBuiltInvalidated(t *testing.T) {
	f := newTrainFix(t)
	ca := f.built(f.a, 1, nil)
	cb := f.create(f.req(f.b, 2, &ca))
	hookCalls := len(f.h.calls)
	w := f.openWindow(mainBase(), 1)
	_, err := f.s.MarkBuilt(context.Background(), cb.Ref(), "c-"+f.b.String(), "t-"+f.b.String())
	if !errors.Is(err, ErrMergeWindowBarrier) {
		t.Fatalf("late MarkBuilt under window %s = %v, want ErrMergeWindowBarrier", w.ID, err)
	}
	f.assertStates(map[uuid.UUID][2]string{
		cb.ID: {"invalidated", string(CauseOperatorWindow)},
		ca.ID: {"verifying", ""},
	})
	if got := f.readCandidate(cb.ID); got.CandidateSHA != "" {
		t.Fatalf("late result recorded candidate sha %q, want none", got.CandidateSHA)
	}
	if got := len(f.h.calls) - hookCalls; got != 1 {
		t.Fatalf("invalidation hook calls = %d, want 1", got)
	}
}

func TestMergeWindowBarrier_OpenChangesNoRevision(t *testing.T) {
	f := newTrainFix(t)
	ca := f.built(f.a, 1, nil)
	rev := f.trainRevision(f.trainID)
	f.openWindow(mainBase(), 1)
	if got := f.trainRevision(f.trainID); got != rev {
		t.Fatalf("train revision = %d after open, want %d", got, rev)
	}
	f.assertStates(map[uuid.UUID][2]string{ca.ID: {"verifying", ""}})
}

func TestStartCandidatePass_AtomicAndRefused(t *testing.T) {
	f := newTrainFix(t)
	ca := f.built(f.a, 1, nil)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 1)
	rec := &sentinelRecord{}
	if _, err := f.s.StartCandidatePass(ctx, StartCandidatePassRequest{CandidateID: ca.ID, Record: rec.record}); !errors.Is(err, ErrMergeWindowBarrier) {
		t.Fatalf("StartCandidatePass under a window = %v, want ErrMergeWindowBarrier", err)
	}
	if rec.calls != 0 || f.readCandidate(ca.ID).PassStartedAt != nil {
		t.Fatalf("refused start: Record calls %d, pass_started_at %v; want 0, NULL", rec.calls, f.readCandidate(ca.ID).PassStartedAt)
	}
	if _, _, err := f.s.ReleaseMergeWindow(ctx, w.ID, mainBase(), "operator:bob", nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	boom := errors.New("trigger append failed")
	if _, err := f.s.StartCandidatePass(ctx, StartCandidatePassRequest{CandidateID: ca.ID,
		Record: (&sentinelRecord{fail: boom}).record}); !errors.Is(err, boom) {
		t.Fatalf("StartCandidatePass with a failing Record = %v, want boom", err)
	}
	if f.readCandidate(ca.ID).PassStartedAt != nil || f.sentinels() != 0 {
		t.Fatal("a failed Record left pass_started_at or a sentinel")
	}
	got, err := f.s.StartCandidatePass(ctx, StartCandidatePassRequest{CandidateID: ca.ID, Record: rec.record})
	if err != nil || got.PassStartedAt == nil || rec.calls != 1 || f.sentinels() != 1 {
		t.Fatalf("StartCandidatePass = %+v, %v; calls %d", got, err, rec.calls)
	}
	back, err := f.s.ReturnCandidateToPrePass(ctx, ca.ID)
	if err != nil || back.PassStartedAt != nil || back.State != CandidateVerifying || back.InvalidationCause != "" {
		t.Fatalf("ReturnCandidateToPrePass = %+v, %v; want verifying, pass_started_at NULL, not invalidated", back, err)
	}
	// A candidate not in state verifying is refused.
	cb := f.create(f.req(f.b, 2, &ca))
	noop := func(context.Context, pgx.Tx) error { return nil }
	if _, err := f.s.StartCandidatePass(ctx, StartCandidatePassRequest{CandidateID: cb.ID, Record: noop}); !errors.Is(err, ErrStaleCandidate) {
		t.Fatalf("StartCandidatePass on a building candidate = %v, want ErrStaleCandidate", err)
	}
	if f.readCandidate(cb.ID).PassStartedAt != nil {
		t.Fatal("a refused building-candidate start stamped pass_started_at")
	}
}

func TestMergeWindowBarrier_NotGated(t *testing.T) {
	f := newTrainFix(t)
	ctx := context.Background()
	ca := f.built(f.a, 1, nil)
	cb := f.create(f.req(f.b, 2, &ca))
	f.openWindow(mainBase(), 1)
	passed, err := f.s.RecordVerdict(ctx, ca.Ref(), VerdictPassed)
	if err != nil {
		t.Fatalf("RecordVerdict under a window: %v", err)
	}
	if _, err := f.s.ReserveLanding(ctx, passed.Ref(), f.trainRevision(f.trainID)); err != nil {
		t.Fatalf("ReserveLanding under a window: %v", err)
	}
	if _, err := f.s.InvalidateCandidate(ctx, cb.Ref(), CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate under a window: %v", err)
	}
	if _, err := f.s.Rebuild(ctx, mainBase(), CauseDepthChanged); err != nil {
		t.Fatalf("Rebuild under a window: %v", err)
	}
	if _, err := f.s.Stop(ctx, StopRequest{Base: mainBase(), Reason: "operator"}); err != nil {
		t.Fatalf("Stop under a window: %v", err)
	}
}

// TestMergeWindow_Depth2NamedMergeInvalidatesEveryPosition: the named PR's
// merge moves the base tree; Rebuild(base_tree_changed) invalidates every
// unreserved live candidate and the train is NOT stopped (no
// landed_tree_mismatch stop, approval condition C11).
func TestMergeWindow_Depth2NamedMergeInvalidatesEveryPosition(t *testing.T) {
	f := newTrainFix(t)
	ctx := context.Background()
	ca := f.built(f.a, 1, nil)
	cb := f.built(f.b, 2, &ca)
	w := f.openWindow(mainBase(), 1)
	if _, err := f.s.Rebuild(ctx, mainBase(), CauseBaseTreeChanged); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	f.assertStates(map[uuid.UUID][2]string{
		ca.ID: {"invalidated", string(CauseBaseTreeChanged)},
		cb.ID: {"invalidated", string(CauseBaseTreeChanged)},
	})
	if tr := f.readTrain(mainBase()); tr.Stopped || tr.StopReason != "" {
		t.Fatalf("train stopped (%q) by the named merge, want running", tr.StopReason)
	}
	if n := f.countWhere("merge_queue_landing_reservations", "true"); n != 0 {
		t.Fatalf("reservations = %d, want 0", n)
	}
	if _, _, err := f.s.CloseMergeWindow(ctx, w.ID, WindowClosePRMerged, "m1", nil); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestMergeWindow_AfterExpiryStopStillApplies(t *testing.T) {
	f := newTrainFix(t)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 1)
	f.expectEffect(w)
	f.exec(`UPDATE merge_windows SET effective_at = opened_at, opened_at = opened_at - interval '2 hours' WHERE id = $1`, w.ID)
	f.exec(`UPDATE merge_windows SET effective_at = opened_at WHERE id = $1`, w.ID)
	if closed, err := f.s.ExpireOpenBound(ctx, nil); err != nil || len(closed) != 1 {
		t.Fatalf("ExpireOpenBound = %v, %v; want one closed", closed, err)
	}
	if _, err := f.s.Stop(ctx, StopRequest{Base: mainBase(), Reason: "operator"}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := f.s.CreateCandidate(ctx, f.req(f.a, 1, nil)); !errors.Is(err, ErrTrainStopped) {
		t.Fatalf("CreateCandidate on a stopped train after expiry = %v, want ErrTrainStopped", err)
	}
}

func TestMergeWindowInEffect_QueueClaimRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	e := f.liveEntry(PhasePassed, false)
	ent := f.entry(e)
	w := f.openWindow(mainBase(), 1)
	f.exec(`UPDATE merge_windows SET effective_at = clock_timestamp() WHERE id = $1`, w.ID)
	_, err := f.store.ClaimMergeDispatchAt(ctx, ClaimRequest{RunID: ent.RunID, Path: DispatchPathQueue, HeadSHA: ent.AnchoredHeadSHA,
		BaseRef: "main", QueueEntry: &QueueEntryRef{ID: e, Epoch: ent.AdmissionEpoch}})
	if !errors.Is(err, ErrMergeWindowInEffect) {
		t.Fatalf("queue claim under an in-effect window = %v, want ErrMergeWindowInEffect", err)
	}
	if f.countClaims(ent.RunID) != 0 || f.baseOwnCount("merge_base_occupancies", ent.RunID) != 0 {
		t.Fatal("a refused claim wrote a claim or occupancy row")
	}
	inline := f.run()
	_, err = f.store.ClaimMergeDispatchAt(ctx, ClaimRequest{RunID: inline, Path: DispatchPathInline, HeadSHA: "h",
		BaseRef: "main", RequireBaseFree: true})
	var owned *BaseOwnedError
	if !errors.As(err, &owned) || owned.Snapshot.MergeWindowInEffect == nil || *owned.Snapshot.MergeWindowInEffect != w.ID {
		t.Fatalf("inline claim under an in-effect window = %v, want *BaseOwnedError naming %s", err, w.ID)
	}
	if f.countClaims(inline) != 0 {
		t.Fatal("a refused inline claim wrote a claim row")
	}
	// A WAITING window refuses no claim.
	f.exec(`UPDATE merge_windows SET effective_at = NULL WHERE id = $1`, w.ID)
	if _, err := f.store.ClaimMergeDispatchAt(ctx, ClaimRequest{RunID: ent.RunID, Path: DispatchPathQueue, HeadSHA: ent.AnchoredHeadSHA,
		BaseRef: "main", QueueEntry: &QueueEntryRef{ID: e, Epoch: ent.AdmissionEpoch}}); err != nil {
		t.Fatalf("queue claim under a waiting window = %v, want admitted", err)
	}
}

// TestMergeWindow_RacesNeverStartAPassInEffect races open + take-effect
// against admission, the atomic pass start and the queue claim. Invariant:
// no pass start (sentinel), verifying phase or claim ever commits after
// effective_at.
func TestMergeWindow_RacesNeverStartAPassInEffect(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		f.exec(`DELETE FROM merge_windows`)
		f.exec(`DELETE FROM merge_queue_trains WHERE base_ref = 'sentinel'`)
		e := f.seedTrainEntry(StateHeld, time.Minute)
		runID := f.runOfEntry(e)
		var wg sync.WaitGroup
		var winID uuid.UUID
		wg.Add(2)
		go func() {
			defer wg.Done()
			w, err := f.store.OpenMergeWindow(ctx, f.openReq(mainBase(), 1))
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			winID = w.ID
			_, _ = f.store.TryTakeEffect(ctx, w.ID, nil)
		}()
		go func() {
			defer wg.Done()
			adm, err := f.store.AdmitNext(ctx, mainBase())
			if err != nil || !adm.Admitted {
				return
			}
			_, _ = f.store.StartEntryPass(ctx, StartEntryPassRequest{RunID: runID, Base: mainBase(), Record: (&sentinelRecord{}).record})
		}()
		wg.Wait()
		if winID == uuid.Nil {
			t.FailNow()
		}
		w := f.readWindow(winID)
		started := f.sentinels() > 0
		if w.EffectiveAt != nil && started {
			// A pass that started before the window must have blocked take-effect.
			t.Fatalf("iteration %d: window took effect at %v with a started pass (phase %q)", i, w.EffectiveAt, f.entry(e).Phase)
		}
		f.exec(`UPDATE merge_candidate_queue_entries SET state = 'ejected', phase = NULL, settled_at = clock_timestamp(), eject_reason = 'verify_failed' WHERE id = $1`, e)
	}
}
