package server

// Memory-store tests for the watch clearance's locked commit (#6036 slice 4:
// S1, U2, V1-V3, V5, V7, L1, Y1, Y5). Every test reads COMMITTED chain state
// after the call and seeds prior state BY CONSTRUCTION.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// clearanceCommitFixture is a server with a memory seat store holding one
// live hold_dispatch seat, a guarded memory audit repository and a run store
// holding the subject and one peer.
type clearanceCommitFixture struct {
	s       *Server
	aud     *holdAudit
	rr      *orchestratorRepo
	seats   *watchseat.MemoryRepository
	seat    watchseat.Seat
	subject *run.Run
	peer    *run.Run
	locks   *clearanceCountingLocker
	posts   *clearancePostCounter
}

// clearanceCountingLocker counts lock calls, runs before ahead of the inner
// lock and, when after is set, returns it once fn has run (an injected
// COMMIT failure).
type clearanceCountingLocker struct {
	inner  watchClearanceLocker
	mu     sync.Mutex
	calls  int
	before func()
	after  error
	fail   error
}

func (l *clearanceCountingLocker) WithLiveSeatClearance(ctx context.Context, accountID, seatID, repository string, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	l.mu.Lock()
	l.calls++
	l.mu.Unlock()
	if l.fail != nil {
		return l.fail
	}
	if l.before != nil {
		l.before()
	}
	err := l.inner.WithLiveSeatClearance(ctx, accountID, seatID, repository, fn)
	if err == nil && l.after != nil {
		return l.after
	}
	return err
}

func (l *clearanceCountingLocker) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// clearancePostCounter counts post-commit calls (notices and delay).
type clearancePostCounter struct {
	mu    sync.Mutex
	calls int
}

func (c *clearancePostCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func newClearanceCommitFixture(t *testing.T) *clearanceCommitFixture {
	t.Helper()
	f := &clearanceCommitFixture{aud: newHoldAudit(), rr: newOrchestratorRepo(), seats: watchseat.NewMemoryRepository()}
	d := 60
	f.seat = f.seats.Put(watchseat.Seat{
		Repository: "x/y", Generation: 1,
		Grants: []string{watchseat.GrantHoldDispatch}, DelayThresholdMinutes: &d,
		TokenID: uuid.NewString(), AttachedAt: time.Now().UTC(),
	})
	f.s = New(Config{Addr: "127.0.0.1:0", AuditRepo: f.aud, WatchSeatRepo: f.seats, RunRepo: f.rr})
	f.subject, f.peer = f.rr.seedRun(), f.rr.seedRun()
	f.locks = &clearanceCountingLocker{inner: f.seats}
	prevLocker := watchClearanceLockerFor
	watchClearanceLockerFor = func(*Server) watchClearanceLocker { return f.locks }
	f.posts = &clearancePostCounter{}
	prevPost := watchClearancePostCommit
	watchClearancePostCommit = func(context.Context, *Server, uuid.UUID, *audit.Entry) {
		f.posts.mu.Lock()
		f.posts.calls++
		f.posts.mu.Unlock()
	}
	t.Cleanup(func() {
		watchClearanceLockerFor = prevLocker
		watchClearancePostCommit = prevPost
	})
	return f
}

// holdDecision is an admitted hold decision on the peer.
func (f *clearanceCommitFixture) holdDecision(targets ...uuid.UUID) watchClearanceDecision {
	if len(targets) == 0 {
		targets = []uuid.UUID{f.peer.ID}
	}
	return watchClearanceDecision{
		Action: watchClearanceActionHold, Outcome: watchClearanceOutcomeHoldRecommended,
		Targets: targets, Reciprocity: targets,
		Setter: &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: f.seat.ID, SeatGeneration: f.seat.Generation,
			DelayThresholdMinutes: 60, DelayKey: "lineage:x"},
		OverlapKey: watchClearanceOverlapKey(targets),
	}
}

func (f *clearanceCommitFixture) commit(seat watchseat.Seat, pairs watchClearancePairs, d watchClearanceDecision) watchClearanceCommitResult {
	return f.s.watchClearanceCommitLocked(context.Background(), seat, f.subject, pairs, d, watchClearanceTriggerPlanSubmitted)
}

func (f *clearanceCommitFixture) sets(runID uuid.UUID) []audit.ChainAppendParams {
	return f.aud.untilMergedRowsOf(runID, CategoryRunDispatchHoldSet)
}

func wantCommit(t *testing.T, got watchClearanceCommitResult, outcome, reason string, evidence ...string) {
	t.Helper()
	if got.Outcome != outcome || got.Reason != reason {
		t.Fatalf("result = %s/%q, want %s/%q (%+v)", got.Outcome, got.Reason, outcome, reason, got)
	}
	if strings.Join(got.Evidence, ",") != strings.Join(evidence, ",") {
		t.Fatalf("evidence = %v, want %v", got.Evidence, evidence)
	}
}

// seedClearanceSet seeds a clearance-initiated (marker) or manual watch set
// episode on runID and returns its sequence and clearance id.
func (f *clearanceCommitFixture) seedClearanceSet(t *testing.T, runID uuid.UUID, marker bool) (int64, string) {
	t.Helper()
	cid := ""
	m := watchClearanceHoldMarker{}
	if marker {
		cid = uuid.NewString()
		m = watchClearanceHoldMarker{InitiatedBy: watchClearanceInitiatedBy, Trigger: watchClearanceTriggerPlanSubmitted, ClearanceID: cid}
	}
	p := clearanceHoldSetPayload(f.seat, f.seat.Generation, m)
	return watchHoldHandlerSeed(t, f.aud, runID, CategoryRunDispatchHoldSet, audit.ActorAgent, f.seat.Subject(), p), cid
}

// L1: a decision that neither holds nor releases returns its own answer and
// never touches the locker.
func TestWatchClearanceCommit_NonActingDecisionTakesNoLock(t *testing.T) {
	f := newClearanceCommitFixture(t)
	for _, d := range []watchClearanceDecision{
		{Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeClearance},
		{Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeUnknown, Evidence: []string{watchClearanceEvidenceScanTruncated}},
		{Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeHoldRecommended, Reason: watchClearanceReasonNoGrant},
		{Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeHoldWithheld, Reason: watchClearanceReasonHotfixLineage},
		{Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeStale},
	} {
		got := f.commit(f.seat, watchClearancePairs{}, d)
		wantCommit(t, got, d.Outcome, d.Reason, d.Evidence...)
	}
	if n := f.locks.count(); n != 0 {
		t.Fatalf("locker calls = %d, want 0", n)
	}
	if n := len(f.aud.holdRows(f.subject.ID)); n != 0 || f.posts.count() != 0 {
		t.Fatalf("rows %d, post-commit %d; want 0, 0", n, f.posts.count())
	}
}

// A hold commits ONE set row carrying the marker, the fixed reason, the
// stamped setter and the until_merged targets; hold_sequence is the row's.
func TestWatchClearanceCommit_HoldCommitsWithMarker(t *testing.T) {
	f := newClearanceCommitFixture(t)
	got := f.commit(f.seat, codePairs(f.peer.ID), f.holdDecision())
	wantCommit(t, got, watchClearanceOutcomeHoldSet, "")
	rows := f.sets(f.subject.ID)
	if len(rows) != 1 {
		t.Fatalf("set rows = %d, want 1", len(rows))
	}
	p := clearanceHoldPayloadOf(t, rows[0])
	if p.InitiatedBy != watchClearanceInitiatedBy || p.Trigger != watchClearanceTriggerPlanSubmitted || p.ClearanceID != got.ClearanceID || got.ClearanceID == "" {
		t.Fatalf("marker = %+v, result clearance_id %q", p.watchClearanceHoldMarker, got.ClearanceID)
	}
	if p.Reason != watchClearanceHoldReason || p.Setter == nil || p.Setter.Kind != dispatchHoldSetterWatch {
		t.Fatalf("reason %q setter %+v", p.Reason, p.Setter)
	}
	if len(p.UntilMerged) != 1 || p.UntilMerged[0].RunID != f.peer.ID.String() {
		t.Fatalf("until_merged = %+v, want the peer", p.UntilMerged)
	}
	ep, err := readRunDispatchEpisode(context.Background(), f.aud, f.subject.ID, time.Now())
	if err != nil || ep == nil || got.HoldSequence != ep.Sequence {
		t.Fatalf("hold_sequence %d, episode %+v (err %v)", got.HoldSequence, ep, err)
	}
	if f.locks.count() != 1 || f.posts.count() != 1 {
		t.Fatalf("locker %d, post-commit %d; want 1, 1", f.locks.count(), f.posts.count())
	}
}

// U2: the trigger path bounds evidence: 25 valid paths and one invalid give
// the 20 lowest sorted valid paths, dropped 1, overflow 5.
func TestWatchClearanceCommit_EvidenceBoundedOnTriggerPath(t *testing.T) {
	f := newClearanceCommitFixture(t)
	var paths []string
	for i := 25; i >= 1; i-- {
		paths = append(paths, fmt.Sprintf("p/f%02d.go", i))
	}
	paths = append(paths, "../x")
	pairs := watchClearancePairs{Pairs: []watchClearancePair{{RunID: f.peer.ID, Class: watchClearancePairCode, Paths: paths}}}.finish()
	wantCommit(t, f.commit(f.seat, pairs, f.holdDecision()), watchClearanceOutcomeHoldSet, "")
	rows := f.sets(f.subject.ID)
	if len(rows) != 1 {
		t.Fatalf("set rows = %d, want 1", len(rows))
	}
	p := clearanceHoldPayloadOf(t, rows[0])
	if len(p.EvidencePaths) != holdEvidenceMaxPaths || p.EvidencePaths[0] != "p/f01.go" || p.EvidencePaths[19] != "p/f20.go" {
		t.Fatalf("evidence = %v, want p/f01.go..p/f20.go", p.EvidencePaths)
	}
	if p.EvidenceDroppedInvalid != 1 || p.EvidenceOverflow != 5 {
		t.Fatalf("dropped %d overflow %d, want 1, 5", p.EvidenceDroppedInvalid, p.EvidenceOverflow)
	}
}

// V5: a reciprocal episode committed on the peer's decomposition CHILD after
// the decision and before the lock is caught by the in-lock recheck: nothing
// commits.
func TestWatchClearanceCommit_ReciprocalOnPeerChild_InLock(t *testing.T) {
	f := newClearanceCommitFixture(t)
	child := f.rr.seedRun()
	parent := f.peer.ID
	child.DecomposedFrom = &parent
	d := f.holdDecision()
	d.Reciprocity = []uuid.UUID{f.peer.ID, child.ID}
	f.locks.before = func() {
		f.aud.untilMergedSeedPayload(t, child.ID, CategoryRunDispatchHoldSet, map[string]any{
			"action": "set", "reason": "peer hold", "actor": "github:op",
			"until_merged": []map[string]any{{"ref": f.subject.ID.String(), "run_id": f.subject.ID.String()}},
		})
	}
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), d), watchClearanceOutcomeHoldRecommended, watchClearanceReasonReciprocalHold)
	if n := len(f.sets(f.subject.ID)); n != 0 || f.posts.count() != 0 {
		t.Fatalf("set rows %d, post-commit %d; want 0, 0", n, f.posts.count())
	}
}

// V3: after a human clear of a clearance episode, the trigger never re-sets:
// the same overlap key and a DIFFERENT one both answer
// hold_recommended/human_cleared_overlap with no new set row.
func TestWatchClearanceCommit_ResetGuardAfterHumanClear(t *testing.T) {
	f := newClearanceCommitFixture(t)
	setSeq, _ := f.seedClearanceSet(t, f.subject.ID, true)
	// The human clear is seeded as a full entry: the fake's appended rows
	// carry no actor kind, and watchHoldHumanClear needs ActorUser.
	raw, err := json.Marshal(runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: "not needed", Actor: "github:human", ClearsSetSequence: setSeq})
	if err != nil {
		t.Fatal(err)
	}
	rid, user, human := f.subject.ID, audit.ActorUser, "github:human"
	f.aud.mu.Lock()
	f.aud.seeded = append(f.aud.seeded, &audit.Entry{ID: uuid.New(), RunID: &rid, Category: CategoryRunDispatchHoldCleared,
		Sequence: setSeq + 1, Timestamp: time.Now().UTC(), ActorKind: &user, ActorSubject: &human, Payload: raw})
	f.aud.mu.Unlock()
	other := f.rr.seedRun()
	for name, d := range map[string]watchClearanceDecision{
		"same key":      f.holdDecision(),
		"different key": f.holdDecision(f.peer.ID, other.ID),
	} {
		t.Run(name, func(t *testing.T) {
			wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), d), watchClearanceOutcomeHoldRecommended, watchClearanceReasonHumanCleared)
			if n := len(f.sets(f.subject.ID)); n != 1 {
				t.Fatalf("set rows = %d, want only the seeded one", n)
			}
		})
	}
	if f.posts.count() != 0 {
		t.Fatalf("post-commit calls = %d, want 0", f.posts.count())
	}
}

// V2: an admission refusal (hotfix lineage) is a non-acting decision and a
// grant-less seat (nil delay threshold) given a forged hold decision is
// refused by the core: neither commits a row.
func TestWatchClearanceCommit_AdmissionHotfixCommitsNothing(t *testing.T) {
	f := newClearanceCommitFixture(t)
	outcome, reason, _ := watchClearanceAdmissionOutcome(&watchHoldRefusal{Code: watchHoldCodeHotfixItem})
	d := watchClearanceDecision{Action: watchClearanceActionNone, Outcome: outcome, Reason: reason}
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), d), watchClearanceOutcomeHoldWithheld, watchClearanceReasonHotfixLineage)
	if n := len(f.aud.holdRows(f.subject.ID)); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
}

func TestWatchClearanceCommit_NilDelayThresholdCommitsNothing(t *testing.T) {
	f := newClearanceCommitFixture(t)
	grantless := f.seats.Put(watchseat.Seat{Repository: "x/y", Generation: 2, Grants: []string{watchseat.GrantAllStop},
		TokenID: uuid.NewString(), AttachedAt: time.Now().UTC()})
	wantCommit(t, f.commit(grantless, codePairs(f.peer.ID), f.holdDecision()), watchClearanceOutcomeHoldRecommended, watchClearanceReasonNoGrant)
	if n := len(f.aud.holdRows(f.subject.ID)); n != 0 || f.posts.count() != 0 {
		t.Fatalf("rows %d, post-commit %d; want 0, 0", n, f.posts.count())
	}
}

// A hold decision without its stamped setter fails closed.
func TestWatchClearanceCommit_HoldWithoutSetterIsUnknown(t *testing.T) {
	f := newClearanceCommitFixture(t)
	d := f.holdDecision()
	d.Setter = nil
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), d), watchClearanceOutcomeUnknown, "", watchClearanceEvidenceAdmissionRefused)
	if f.locks.count() != 0 || len(f.aud.holdRows(f.subject.ID)) != 0 {
		t.Fatalf("locker %d rows %d, want 0, 0", f.locks.count(), len(f.aud.holdRows(f.subject.ID)))
	}
}

// An already-held subject is withheld; nothing new commits.
func TestWatchClearanceCommit_AlreadyHeld(t *testing.T) {
	f := newClearanceCommitFixture(t)
	f.seedClearanceSet(t, f.subject.ID, false)
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), f.holdDecision()), watchClearanceOutcomeHoldWithheld, watchClearanceReasonAlreadyHeld)
	if n := len(f.sets(f.subject.ID)); n != 1 || f.posts.count() != 0 {
		t.Fatalf("set rows %d post-commit %d, want 1, 0", n, f.posts.count())
	}
}

// R5: a release decision ends the subject's clearance episode.
func TestWatchClearanceCommit_ReleaseStaleEpisode(t *testing.T) {
	f := newClearanceCommitFixture(t)
	setSeq, cid := f.seedClearanceSet(t, f.subject.ID, true)
	d := watchClearanceDecision{Action: watchClearanceActionRelease, Outcome: watchClearanceOutcomeClearance,
		EpisodeSetSequence: setSeq, EpisodeClearanceID: cid}
	got := f.commit(f.seat, watchClearancePairs{}.finish(), d)
	wantCommit(t, got, watchClearanceOutcomeHoldReleased, "")
	clears := f.aud.untilMergedRowsOf(f.subject.ID, CategoryRunDispatchHoldCleared)
	if len(clears) != 1 || got.ClearanceID != cid {
		t.Fatalf("clear rows %d, clearance_id %q; want 1, %q", len(clears), got.ClearanceID, cid)
	}
	p := clearanceHoldPayloadOf(t, clears[0])
	if p.ClearsSetSequence != setSeq || p.Reason != watchClearanceReleaseReason || p.ClearanceID != cid {
		t.Fatalf("clear payload %+v", p)
	}
	if ep, _ := readRunDispatchEpisode(context.Background(), f.aud, f.subject.ID, time.Now()); ep != nil || f.posts.count() != 1 {
		t.Fatalf("episode %+v post-commit %d; want released, 1", ep, f.posts.count())
	}
}

// A release of a manual watch episode is refused by the core's guard.
func TestWatchClearanceCommit_ReleaseManualRefused(t *testing.T) {
	f := newClearanceCommitFixture(t)
	setSeq, _ := f.seedClearanceSet(t, f.subject.ID, false)
	d := watchClearanceDecision{Action: watchClearanceActionRelease, EpisodeSetSequence: setSeq, EpisodeClearanceID: uuid.NewString()}
	wantCommit(t, f.commit(f.seat, watchClearancePairs{}, d), watchClearanceOutcomeHoldWithheld, watchClearanceReasonCommitRefused)
	if n := len(f.aud.untilMergedRowsOf(f.subject.ID, CategoryRunDispatchHoldCleared)); n != 0 || f.posts.count() != 0 {
		t.Fatalf("clear rows %d post-commit %d, want 0, 0", n, f.posts.count())
	}
}

// A retired seat commits nothing.
func TestWatchClearanceCommit_RetiredSeat(t *testing.T) {
	f := newClearanceCommitFixture(t)
	if _, err := f.seats.Retire(context.Background(), f.seat.AccountID, f.seat.ID, watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"}); err != nil {
		t.Fatal(err)
	}
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), f.holdDecision()), watchClearanceOutcomeHoldWithheld, watchClearanceReasonSeatRetired)
	if n := len(f.aud.holdRows(f.subject.ID)); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
}

// V7: the outcome comes ONLY from a successful COMMIT: a locker that returns
// a commit error after fn ran answers unknown/commit_failed, hold_sequence 0,
// and no post-commit call.
func TestWatchClearanceCommit_OutcomeOnlyFromCommit(t *testing.T) {
	f := newClearanceCommitFixture(t)
	f.locks.after = errors.New("injected: COMMIT failed")
	got := f.commit(f.seat, codePairs(f.peer.ID), f.holdDecision())
	wantCommit(t, got, watchClearanceOutcomeUnknown, "", watchClearanceEvidenceCommitFailed)
	if got.HoldSequence != 0 || f.posts.count() != 0 {
		t.Fatalf("hold_sequence %d post-commit %d, want 0, 0", got.HoldSequence, f.posts.count())
	}
}

// The lock never held (a pglock budget refusal, the wait bound, a cancelled
// caller, or no locker) is unknown/clearance_lock_unavailable.
func TestWatchClearanceCommit_LockUnavailable(t *testing.T) {
	f := newClearanceCommitFixture(t)
	f.locks.fail = fmt.Errorf("%w: budget full", watchseat.ErrClearanceLockUnavailable)
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), f.holdDecision()), watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLockUnavailable)
	watchClearanceLockerFor = func(*Server) watchClearanceLocker { return nil }
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), f.holdDecision()), watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLockUnavailable)
	if n := len(f.aud.holdRows(f.subject.ID)); n != 0 || f.posts.count() != 0 {
		t.Fatalf("rows %d post-commit %d, want 0, 0", n, f.posts.count())
	}
}

// Y5: a reciprocity run outside the subject's exact account is never read
// under the lock: the commit answers unknown/peer_hold_unreadable and
// records nothing.
func TestWatchClearanceCommit_RecheckSetIsAccountChecked(t *testing.T) {
	f := newClearanceCommitFixture(t)
	foreign := f.rr.seedRun()
	foreign.AccountID = uuid.NewString()
	d := f.holdDecision()
	d.Reciprocity = []uuid.UUID{f.peer.ID, foreign.ID}
	wantCommit(t, f.commit(f.seat, codePairs(f.peer.ID), d), watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
	if n := len(f.aud.holdRows(f.subject.ID)); n != 0 || f.locks.count() != 0 {
		t.Fatalf("rows %d locker %d, want 0, 0", n, f.locks.count())
	}
}

// clearanceStubReader returns n rows for every read.
type clearanceStubReader struct{ n int }

func (r clearanceStubReader) ListForRunByCategory(context.Context, uuid.UUID, string) ([]*audit.Entry, error) {
	return make([]*audit.Entry, r.n), nil
}

// Y5, Y1: the in-lock reader refuses a run outside its account-checked set
// before any read, and a full page is unreadable, never a short chain.
func TestWatchClearanceTxReader(t *testing.T) {
	ctx := context.Background()
	in, out := uuid.New(), uuid.New()
	r := watchClearanceTxReader{fallback: clearanceStubReader{n: 1}, allowed: map[uuid.UUID]struct{}{in: {}}}
	if _, err := r.ListForRunByCategory(ctx, out, CategoryRunDispatchHoldSet); !errors.Is(err, errWatchClearanceTxReadOutOfSet) {
		t.Fatalf("out-of-set read: err = %v, want errWatchClearanceTxReadOutOfSet", err)
	}
	if rows, err := r.ListForRunByCategory(ctx, in, CategoryRunDispatchHoldSet); err != nil || len(rows) != 1 {
		t.Fatalf("in-set read: %d rows, err %v", len(rows), err)
	}
	r.fallback = clearanceStubReader{n: watchClearanceTxReadLimit}
	if _, err := r.ListForRunByCategory(ctx, in, CategoryRunDispatchHoldSet); !errors.Is(err, errWatchClearanceTxReadTruncated) {
		t.Fatalf("full page: err = %v, want errWatchClearanceTxReadTruncated", err)
	}
	r.fallback = nil
	if _, err := r.ListForRunByCategory(ctx, in, CategoryRunDispatchHoldSet); !errors.Is(err, errWatchClearanceReadUnavailable) {
		t.Fatalf("no reader: err = %v, want errWatchClearanceReadUnavailable", err)
	}
}

// The error mapping, one row per branch.
func TestWatchClearanceCommitError(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	for name, tc := range map[string]struct {
		err                       error
		outcome, reason, evidence string
	}{
		"retired":      {watchseat.ErrSeatRetired, watchClearanceOutcomeHoldWithheld, watchClearanceReasonSeatRetired, ""},
		"lock":         {fmt.Errorf("%w: x", watchseat.ErrClearanceLockUnavailable), watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLockUnavailable},
		"no grant":     {errWatchClearanceNoGrant, watchClearanceOutcomeHoldRecommended, watchClearanceReasonNoGrant, ""},
		"held":         {errRunDispatchHoldAlreadyHeld, watchClearanceOutcomeHoldWithheld, watchClearanceReasonAlreadyHeld, ""},
		"reciprocal":   {errWatchClearanceReciprocalInLock, watchClearanceOutcomeHoldRecommended, watchClearanceReasonReciprocalHold, ""},
		"unreadable":   {fmt.Errorf("%w: x", errWatchClearancePeerUnreadable), watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable},
		"moved":        {errRunDispatchHoldEpisodeMoved, watchClearanceOutcomeHoldWithheld, watchClearanceReasonCommitRefused, ""},
		"not release":  {errWatchClearanceNotReleasable, watchClearanceOutcomeHoldWithheld, watchClearanceReasonCommitRefused, ""},
		"repo":         {watchseat.ErrClearanceRepositoryMismatch, watchClearanceOutcomeHoldWithheld, watchClearanceReasonCommitRefused, ""},
		"not fresh":    {&watchHoldRefusal{Code: watchHoldCodeReasonNotFresh}, watchClearanceOutcomeHoldRecommended, watchClearanceReasonHumanCleared, ""},
		"reset limit":  {&watchHoldRefusal{Code: watchHoldCodeResetLimit}, watchClearanceOutcomeHoldRecommended, watchClearanceReasonHumanCleared, ""},
		"other refuse": {&watchHoldRefusal{Code: "watch_hold_other"}, watchClearanceOutcomeHoldWithheld, watchClearanceReasonCommitRefused, ""},
		"other":        {errors.New("store down"), watchClearanceOutcomeUnknown, "", watchClearanceEvidenceCommitFailed},
	} {
		t.Run(name, func(t *testing.T) {
			got := s.watchClearanceCommitError(context.Background(), uuid.New(), tc.err)
			var ev []string
			if tc.evidence != "" {
				ev = []string{tc.evidence}
			}
			wantCommit(t, got, tc.outcome, tc.reason, ev...)
		})
	}
}

// The result never carries a path: it marshals outcome, reason, evidence,
// clearance id and sequence only.
func TestWatchClearanceCommit_ResultCarriesNoPaths(t *testing.T) {
	f := newClearanceCommitFixture(t)
	got := f.commit(f.seat, watchClearancePairs{Pairs: []watchClearancePair{{RunID: f.peer.ID, Class: watchClearancePairCode, Paths: []string{"secret/path.go"}}}}.finish(), f.holdDecision())
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), "secret/path.go") {
		t.Fatalf("result %s (err %v) carries a path", raw, err)
	}
}
