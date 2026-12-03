package server

// #4876: a merge-on-pass outcome decided under the run's merge-intent lock is
// applied by the pump OUTSIDE that lock. These tests interleave two Servers
// over ONE database so that the stale apply lands after another pump stamped
// merging and claimed the dispatch.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// mqfaWaitThenClaim is arm g's store on Server A: ApprovalWaitPassed
// delegates and records its answer; on Expired it runs onExpired (B stamps
// merging, claims and parks) BEFORE A's apply reaches its yield. YieldPassed
// and Yield record each call (and YieldPassed's error), then delegate.
type mqfaWaitThenClaim struct {
	mergequeue.Store
	onExpired       func()
	mu              sync.Mutex
	waits           []mergequeue.ApprovalWaitResult
	waitErrs        []error
	yieldPassedErrs []error
	plainYields     int
}

func (s *mqfaWaitThenClaim) ApprovalWaitPassed(ctx context.Context, id uuid.UUID, epoch int64, window time.Duration) (mergequeue.ApprovalWaitResult, error) {
	res, err := s.Store.ApprovalWaitPassed(ctx, id, epoch, window)
	s.mu.Lock()
	s.waits, s.waitErrs = append(s.waits, res), append(s.waitErrs, err)
	s.mu.Unlock()
	if err == nil && res.Expired && s.onExpired != nil {
		s.onExpired()
	}
	return res, err
}

func (s *mqfaWaitThenClaim) YieldPassed(ctx context.Context, id uuid.UUID, epoch int64, m mergequeue.YieldMarker) (mergequeue.Entry, error) {
	e, err := s.Store.YieldPassed(ctx, id, epoch, m)
	s.mu.Lock()
	s.yieldPassedErrs = append(s.yieldPassedErrs, err)
	s.mu.Unlock()
	return e, err
}

func (s *mqfaWaitThenClaim) Yield(ctx context.Context, id uuid.UUID, epoch int64, m mergequeue.YieldMarker) (mergequeue.Entry, error) {
	s.mu.Lock()
	s.plainYields++
	s.mu.Unlock()
	return s.Store.Yield(ctx, id, epoch, m)
}

// mqfaSnapshot is the committed entry row (state, phase, admission_epoch,
// yield_revision, yielded_at, approval_wait_started_at, approval_wait_open,
// settled_at, updated_at) plus the run's settled, ejected and yielded row
// counts: what A's stale apply must leave unchanged.
type mqfaSnapshot struct {
	row                       string
	settled, ejected, yielded int
}

func (w *mqmWorld) mqfaSnapshot(r *mcqRun, id uuid.UUID) mqfaSnapshot {
	w.t.Helper()
	var row string
	if err := w.pool.QueryRow(context.Background(), `SELECT row_to_json(x)::text FROM (SELECT state, phase, admission_epoch,
		yield_revision, yielded_at, approval_wait_started_at, approval_wait_open, settled_at, updated_at
		FROM merge_candidate_queue_entries WHERE id = $1) x`, id).Scan(&row); err != nil {
		w.t.Fatalf("snapshot the entry: %v", err)
	}
	return mqfaSnapshot{row: row, settled: len(w.rows(r, CategoryMergeCandidateQueueSettled)),
		ejected: len(w.rows(r, CategoryMergeQueueEjected)), yielded: len(w.rows(r, CategoryMergeQueueYielded))}
}

// mqfaWaitColumns reads the entry's approval-wait anchor and open flag.
func (w *mqmWorld) mqfaWaitColumns(id uuid.UUID) (anchored, open bool) {
	w.t.Helper()
	if err := w.pool.QueryRow(context.Background(), `SELECT approval_wait_started_at IS NOT NULL, approval_wait_open
		FROM merge_candidate_queue_entries WHERE id = $1`, id).Scan(&anchored, &open); err != nil {
		w.t.Fatalf("read the approval wait: %v", err)
	}
	return anchored, open
}

// TestMergeOnPassApply_TwoServerStaleApplyAfterClaim crosses the pump's
// out-of-lock apply (applyMergeOnPassOutcome), the store's phase-guarded
// compare-and-swaps (UnadmitPassed / YieldPassed / SettlePassed /
// ApprovalWaitPassed over Postgres, #4876 and #5154) and the real D1
// dispatch ledger. Server A is the world's Server; Server B is New(a copy
// of A's Config) with its OWN mergequeue.PostgresStore over the same pool
// (independent in-process lock bookkeeping), its own in-flight registry and
// its own parked merger. Per arm: A runs its real decision and the test
// checks the outcome; the forge then flips so B can merge; B runs its real
// decision and parks inside MergePullRequestAtHead with the entry merging and
// its queue claim dispatched (launchB); A then applies its stale outcome.
// Once B is parked the test snapshots the committed entry row and the run's
// settled / ejected / yielded row counts (mqfaSnapshot). The apply must
// return false and change none of it: the entry stays live, merging, not
// yielded, and B's claim dispatched. Released, B settles the entry merged
// with its single pinned PUT. Arm (g) launches B from INSIDE A's apply, after
// A's ApprovalWaitPassed landed and reported Expired but before its yield.
//
// MECHANISM: SetPhase(merging) keeps the admission epoch, so without the
// phase guard A's stale write (live + epoch) matches the claimed entry. Per
// arm, the guard each deletion exposes: (a) and (g) YieldPassed (the entry
// reads back held and yielded); (b) the continue write and (f) the fresh
// stamp, ApprovalWaitPassed (b's closed retained wait re-opens, f's nil
// anchor is stamped; both applies still return false, so the RED lands on
// the snapshot); (e) and (h) SettlePassed via the settle arm's
// settlePassedOnly routing (A's not_merge_eligible drop or forge_merge_refused
// ejection lands and the entry reads back terminal); (c) and (d)
// UnadmitPassed (held). Nothing downstream masks it: the apply consults no
// registry. Arms (d) and (h) also need the in-lock return to passed after A's
// released claim: without it the entry stays merging and B's pre-lock check
// holds not_passed, so B never reaches its PUT (a fixture failure, not an
// assertion).
func TestMergeOnPassApply_TwoServerStaleApplyAfterClaim(t *testing.T) {
	arms := []struct {
		name   string
		spec   string
		setup  func(w *mqmWorld, r *mcqRun)
		after  func(t *testing.T, w *mqmWorld, r *mcqRun, e mergequeue.Entry)
		flip   func(w *mqmWorld, r *mcqRun)
		kind   mergeOnPassKind
		reason string
		// postRelease (arms d, h): A claimed, its PUT was refused and its
		// claim released, so A's own in-flight mark stands at apply time.
		postRelease bool
		// claimInApply (arm g): B is launched from inside A's apply, between
		// A's ApprovalWaitPassed (Expired) and its yield.
		claimInApply bool
	}{
		{
			name: "a immediate veto yield", spec: mqeSpecYAML,
			setup: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice", "bob"}, mqmReview(1, "alice", "APPROVED", "h1"), mqmReview(2, "bob", "CHANGES_REQUESTED", "h1"))
			},
			flip: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "APPROVED", "h1"))
			},
			kind:   mergeOnPassYield,
			reason: mergeCandidateQueueReasonForgeApprovalVetoed,
		},
		{
			name: "b await_approval expired", spec: mqeSpecYAML,
			setup: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "DISMISSED", "h1"))
			},
			after: func(t *testing.T, w *mqmWorld, r *mcqRun, e mergequeue.Entry) {
				// The wait anchor is stamped and backdated past the window
				// (checked expired before B's claim), then the wait is closed
				// with its anchor kept, so a stale continue write that lands
				// re-opens it observably.
				mqfaExpiredWait(t, w, r, e)
				w.exec(`UPDATE merge_candidate_queue_entries SET approval_wait_open = false WHERE id = $1`, e.ID)
			},
			flip: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "APPROVED", "h1"))
			},
			kind:   mergeOnPassAwaitApproval,
			reason: mergeCandidateQueueReasonForgeApprovalDismissed,
		},
		{
			name: "c base-moved readvance", spec: mcvUndelegatedSpecYAML,
			setup:  func(w *mqmWorld, r *mcqRun) { w.behind(r, "h1", "h2") },
			flip:   func(w *mqmWorld, r *mcqRun) { w.gh.set(func() { delete(w.gh.behind, "h1") }) },
			kind:   mergeOnPassReadvance,
			reason: mergeOnPassReasonBaseMoved,
		},
		{
			name: "d post-release readvance", spec: mcvUndelegatedSpecYAML,
			setup:       func(w *mqmWorld, _ *mcqRun) { w.merger.err = fmt.Errorf("pinned: %w", forge.ErrMergeConflict) },
			flip:        func(*mqmWorld, *mcqRun) {},
			kind:        mergeOnPassReadvance,
			reason:      mergeOnPassReasonForgeHeadMismatch,
			postRelease: true,
		},
		{
			// A's pre-lock step 4 drops on the open high concern; waiving it
			// lets B's pre-lock step 4 and in-lock step 4b pass.
			name: "e settle blocking-concern drop", spec: mcvUndelegatedSpecYAML,
			setup: func(w *mqmWorld, r *mcqRun) { w.raiseConcern(r, "high", "") },
			flip: func(w *mqmWorld, r *mcqRun) {
				cr := concern.NewPostgresRepository(w.pool)
				for _, id := range w.bcqOpenIDs(r) {
					if _, err := cr.ApplyResolution(context.Background(), uuid.MustParse(id), concern.StateWaived, "waived for B"); err != nil {
						w.t.Fatalf("waive the concern: %v", err)
					}
				}
			},
			kind:   mergeOnPassSettle,
			reason: mergeCandidateQueueReasonNotMergeEligible,
		},
		{
			name: "f await_approval fresh stamp", spec: mqeSpecYAML,
			setup: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "DISMISSED", "h1"))
			},
			after: func(t *testing.T, w *mqmWorld, _ *mcqRun, e mergequeue.Entry) {
				// Masking guard: no wait exists, so a stale stamp that lands
				// is observable.
				if anchored, open := w.mqfaWaitColumns(e.ID); anchored || open {
					t.Fatalf("fixture: approval wait anchored=%v open=%v before the apply, want neither", anchored, open)
				}
			},
			flip: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "APPROVED", "h1"))
			},
			kind:   mergeOnPassAwaitApproval,
			reason: mergeCandidateQueueReasonForgeApprovalDismissed,
		},
		{
			name: "g wait lands then B claims before A's yield", spec: mqeSpecYAML,
			setup: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "DISMISSED", "h1"))
			},
			after: mqfaExpiredWait,
			flip: func(w *mqmWorld, r *mcqRun) {
				w.forgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "APPROVED", "h1"))
			},
			kind:         mergeOnPassAwaitApproval,
			reason:       mergeCandidateQueueReasonForgeApprovalDismissed,
			claimInApply: true,
		},
		{
			// A's 405 (null review decision, row 5) releases its claim and
			// returns the entry to passed; B then claims before A's ejection.
			name: "h post-release ejection", spec: mcvUndelegatedSpecYAML,
			setup: func(w *mqmWorld, r *mcqRun) {
				w.merger.err = fmt.Errorf("pinned: %w", forge.ErrPullRequestNotMergeable)
				w.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{})
			},
			flip:        func(*mqmWorld, *mcqRun) {},
			kind:        mergeOnPassSettle,
			reason:      mergeCandidateQueueReasonForgeMergeRefused,
			postRelease: true,
		},
	}
	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			ctx := context.Background()
			w := newMQMWorld(t)
			r, req := w.ready("fa", "h1", arm.spec)
			req = w.realLedger(req)
			srvA := w.srv
			arm.setup(w, r)

			stale := srvA.mergeQueueMergeOnPass(ctx, req)
			requireOutcome(t, stale, arm.kind, arm.reason)
			if stale.InFlightMarked != arm.postRelease {
				t.Fatalf("A's decision InFlightMarked = %v, want %v", stale.InFlightMarked, arm.postRelease)
			}
			if arm.after != nil {
				arm.after(t, w, r, req.Entry)
			}
			arm.flip(w, r)

			mergerB := &mqmMerger{f: w.mcqFixture, park: make(chan struct{}), entered: make(chan struct{}, 1)}
			cfgB := srvA.cfg
			cfgB.MergeQueue = mergequeue.NewPostgresStore(w.pool)
			cfgB.GateMerger = mergerB
			// ADR-156 C3: New() resolves the merge-window capability on the
			// postgres audit repository; Server A's audit wrapper is
			// reinstalled afterwards, as newMQMWorld does.
			cfgB.AuditRepo = w.mcqFixture.audit
			srvB := New(cfgB)
			srvB.cfg.AuditRepo = srvA.cfg.AuditRepo
			srvB.postMergeHeadReadBackoff = srvA.postMergeHeadReadBackoff
			if srvB.mergeInFlight == srvA.mergeInFlight {
				t.Fatal("fixture: Server B shares Server A's in-flight registry")
			}
			if srvB.mergeInFlight.has(r.id) {
				t.Fatal("fixture: Server B's registry holds a mark for the run before its decision")
			}

			var releaseOnce sync.Once
			releaseB := func() { releaseOnce.Do(func() { close(mergerB.park) }) }
			var outB mergeOnPassOutcome
			bDone := make(chan struct{})
			t.Cleanup(func() {
				releaseB()
				select {
				case <-bDone:
				case <-time.After(timescale.D(30 * time.Second)):
				}
			})
			// launchB runs B's real decision and returns once B is parked
			// inside MergePullRequestAtHead, then snapshots what A's stale
			// apply must leave unchanged.
			var snap mqfaSnapshot
			launchB := func() {
				t.Helper()
				reqB := mergeOnPassRequest{Entry: w.active(r), IntentSequence: req.IntentSequence, Ledger: srvB.mergeDispatchLedger()}
				go func() {
					defer close(bDone)
					outB = srvB.mergeQueueMergeOnPass(ctx, reqB)
				}()
				select {
				case <-mergerB.entered:
				case <-bDone:
					t.Fatalf("fixture: B's decision returned %s/%q (%s) before its pinned merge; want it parked inside MergePullRequestAtHead",
						outB.Kind, outB.Reason, outB.Detail)
				case <-time.After(timescale.D(30 * time.Second)):
					t.Fatal("fixture: B never reached its pinned merge")
				}
				snap = w.mqfaSnapshot(r, req.Entry.ID)
			}
			var wrapA *mqfaWaitThenClaim
			if arm.claimInApply {
				wrapA = &mqfaWaitThenClaim{Store: srvA.cfg.MergeQueue}
				wrapA.onExpired = func() {
					if len(wrapA.waitErrs) != 1 || wrapA.waitErrs[0] != nil || !wrapA.waits[0].Expired {
						t.Fatalf("fixture: A's ApprovalWaitPassed = %+v %v, want one Expired answer with no error", wrapA.waits, wrapA.waitErrs)
					}
					launchB()
				}
				srvA.cfg.MergeQueue = wrapA
			} else {
				launchB()
			}

			// C2: arms a-c, e-g never marked A's registry; arms d and h carry
			// A's own mark (the pump clears it only after the apply), and B's
			// registry is a distinct instance that held no mark before B's
			// decision.
			if arm.postRelease {
				if !srvA.mergeInFlight.has(r.id) {
					t.Fatal("A's own in-flight mark is gone at apply time, want it present until the pump applied the outcome")
				}
			} else if srvA.mergeInFlight.has(r.id) {
				t.Fatal("A's in-flight registry holds a mark for the run at apply time")
			}

			readvances := 0
			if srvA.applyMergeOnPassOutcome(ctx, req.Entry, stale, &readvances) {
				t.Errorf("A's stale %s apply = true, want false (the entry moved past passed)", stale.Kind)
			}
			if readvances != 0 {
				t.Errorf("readvances = %d, want 0", readvances)
			}
			if got := w.mqfaSnapshot(r, req.Entry.ID); got != snap {
				t.Errorf("A's stale %s apply changed the parked entry:\n got %+v\nwant %+v", stale.Kind, got, snap)
			}
			if wrapA != nil {
				if len(wrapA.yieldPassedErrs) != 1 || !errors.Is(wrapA.yieldPassedErrs[0], mergequeue.ErrStateConflict) {
					t.Errorf("A's YieldPassed attempts = %v, want exactly one refused with ErrStateConflict", wrapA.yieldPassedErrs)
				}
				if wrapA.plainYields != 0 {
					t.Errorf("A's plain Yield calls = %d, want 0", wrapA.plainYields)
				}
			}
			e := w.storeEntry(r)
			if e.State != mergequeue.StateLive || e.Phase != mergequeue.PhaseMerging || e.YieldedAt != nil ||
				e.AdmissionEpoch != req.Entry.AdmissionEpoch {
				t.Errorf("entry while B is parked = %s/%s yielded_at=%v epoch %d, want live/merging, not yielded, epoch %d",
					e.State, e.Phase, e.YieldedAt, e.AdmissionEpoch, req.Entry.AdmissionEpoch)
			}
			if n := len(w.rows(r, CategoryMergeQueueYielded)); n != 0 {
				t.Errorf("merge_queue_yielded rows = %d, want 0", n)
			}
			c := w.mqrClaim(r)
			if c.State != mergequeue.DispatchDispatched || c.Path != mergeDispatchPathQueue || c.HeadSHA != "h1" {
				t.Errorf("claim while B is parked = %+v, want B's queue claim dispatched at h1", c)
			}

			releaseB()
			select {
			case <-bDone:
			case <-time.After(timescale.D(30 * time.Second)):
				t.Fatal("B's decision did not return after its park was released")
			}
			requireOutcome(t, outB, mergeOnPassMerged, mergeCandidateQueueReasonMergedByQueue)
			w.requireState(r, mergequeue.StateMerged, mergeCandidateQueueReasonMergedByQueue)
			if got := mergerB.calls(); len(got) != 1 || got[0] != "h1" {
				t.Fatalf("B's pinned merges = %v, want [h1]", got)
			}
			wantA := 0
			if arm.postRelease {
				wantA = 1 // A's refused 409 / 405 PUT
			}
			if got := w.merger.calls(); len(got) != wantA {
				t.Fatalf("A's pinned merges = %v, want %d", got, wantA)
			}
		})
	}
}

// mqfaExpiredWait stamps the entry's approval wait, backdates it past the
// window and checks, before B's claim, that a direct ApprovalWait reports it
// expired (the window arithmetic, independent of backdateApprovalWait).
func mqfaExpiredWait(t *testing.T, w *mqmWorld, r *mcqRun, e mergequeue.Entry) {
	t.Helper()
	if _, err := w.store.ApprovalWait(context.Background(), e.ID, e.AdmissionEpoch, DefaultMergeQueueApprovalWait); err != nil {
		t.Fatalf("stamp the approval wait: %v", err)
	}
	w.backdateApprovalWait(r)
	res, err := w.store.ApprovalWait(context.Background(), e.ID, e.AdmissionEpoch, DefaultMergeQueueApprovalWait)
	if err != nil || !res.Expired {
		t.Fatalf("fixture: the backdated approval wait = %+v %v, want Expired", res, err)
	}
}
