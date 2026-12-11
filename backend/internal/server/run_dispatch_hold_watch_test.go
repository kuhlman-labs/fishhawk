package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watchHoldVocabEntry builds one set-category entry BY CONSTRUCTION.
func watchHoldVocabEntry(t *testing.T, seq int64, runID uuid.UUID, ts time.Time, payload any) *audit.Entry {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	rid := runID
	return &audit.Entry{Sequence: seq, RunID: &rid, Timestamp: ts, Category: CategoryRunDispatchHoldSet, Payload: raw}
}

// watchHoldVocabWatchSet is a watch-setter set payload carrying delayKey.
func watchHoldVocabWatchSet(delayKey string) map[string]any {
	return map[string]any{
		"action": "set", "reason": "r", "actor": "watch/o/r",
		"setter": dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: uuid.NewString(), SeatGeneration: 1, DelayThresholdMinutes: 60, DelayKey: delayKey},
	}
}

// V1: a set row with no setter key (every pre-#5714 row) reads as an operator
// episode with the row's actor as subject, never as a watch episode, and so is
// not watch-protected. A stamped watch setter, and an operator set that
// superseded a watch set, are protected.
func TestHoldVocab_SetterLegacyReadsOperator(t *testing.T) {
	now := time.Now().UTC()
	legacy := watchHoldVocabEntry(t, 1, uuid.New(), now, map[string]any{"action": "set", "reason": "r", "actor": "github:alice"})
	if got := setterOf(legacy); got.Kind != dispatchHoldSetterOperator || got.Subject != "github:alice" {
		t.Errorf("setterOf(legacy) = %+v, want kind operator, subject github:alice", got)
	}
	if watchSetEpisode(legacy) || watchProtectedEpisode(legacy) {
		t.Errorf("legacy row: watchSetEpisode=%v watchProtectedEpisode=%v, want both false", watchSetEpisode(legacy), watchProtectedEpisode(legacy))
	}

	malformed := &audit.Entry{Sequence: 2, Category: CategoryRunDispatchHoldSet, Payload: json.RawMessage(`{not json`)}
	unknown := watchHoldVocabEntry(t, 3, uuid.New(), now, map[string]any{"setter": map[string]any{"kind": "robot", "seat_id": "x"}})
	for name, e := range map[string]*audit.Entry{"malformed": malformed, "unknown kind": unknown, "nil": nil} {
		if setterOf(e).Kind != dispatchHoldSetterOperator || watchProtectedEpisode(e) {
			t.Errorf("%s: setterOf = %+v, protected = %v; want an unprotected operator episode", name, setterOf(e), watchProtectedEpisode(e))
		}
	}

	watch := watchHoldVocabEntry(t, 4, uuid.New(), now, watchHoldVocabWatchSet("campaign:c"))
	if !watchSetEpisode(watch) || !watchProtectedEpisode(watch) {
		t.Errorf("watch row: watchSetEpisode=%v watchProtectedEpisode=%v, want both true", watchSetEpisode(watch), watchProtectedEpisode(watch))
	}
	superseding := watchHoldVocabEntry(t, 5, uuid.New(), now, map[string]any{
		"action": "set", "actor": "github:op",
		"setter":                        dispatchHoldSetter{Kind: dispatchHoldSetterOperator, Subject: "github:op"},
		"supersedes_watch_set_sequence": 4,
	})
	if watchSetEpisode(superseding) || !watchProtectedEpisode(superseding) {
		t.Errorf("superseding row: watchSetEpisode=%v watchProtectedEpisode=%v, want false, true", watchSetEpisode(superseding), watchProtectedEpisode(superseding))
	}
}

// V2: the effective expiry is the newest renewal STAMPED for this set's
// sequence; a newer renewal stamped for another set never moves it, and a set
// with no renewal uses its own expires_at.
func TestHoldVocab_EffectiveExpiryUsesNewestStampedRenewal(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	own := base.Add(30 * time.Minute)
	set := watchHoldVocabEntry(t, 10, uuid.New(), base, map[string]any{"action": "set", "expires_at": own})
	renew := func(seq, renews int64, at time.Time) *audit.Entry {
		raw, _ := json.Marshal(dispatchHoldRenewedPayload{RenewsSetSequence: renews, Reason: "fresh", ExpiresAt: at, Actor: "watch/o/r"})
		return &audit.Entry{Sequence: seq, Category: CategoryRunDispatchHoldRenewed, Payload: raw}
	}
	if got, ok := effectiveExpiry(set, nil); !ok || !got.Equal(own) {
		t.Fatalf("effectiveExpiry(no renewals) = %v, %v; want the set's own %v", got, ok, own)
	}
	mine := base.Add(90 * time.Minute)
	other := base.Add(10 * time.Hour)
	renewals := []*audit.Entry{renew(11, 10, base.Add(60*time.Minute)), renew(12, 10, mine), renew(13, 99, other)}
	if got, ok := effectiveExpiry(set, renewals); !ok || !got.Equal(mine) {
		t.Errorf("effectiveExpiry = %v, %v; want this set's newest renewal %v (not another set's %v)", got, ok, mine, other)
	}
	noExpiry := watchHoldVocabEntry(t, 20, uuid.New(), base, map[string]any{"action": "set"})
	if got, ok := effectiveExpiry(noExpiry, []*audit.Entry{renew(21, 10, other)}); ok {
		t.Errorf("effectiveExpiry(no expiry, foreign renewal) = %v, want none", got)
	}
}

// V3: an episode is lapsed when its effective expiry is AT or before now; an
// episode with no expiry never lapses.
func TestHoldVocab_EpisodeLapsedAtBoundary(t *testing.T) {
	exp := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	set := watchHoldVocabEntry(t, 1, uuid.New(), exp.Add(-time.Hour), map[string]any{"action": "set", "expires_at": exp})
	for _, c := range []struct {
		now  time.Time
		want bool
	}{{exp.Add(-time.Nanosecond), false}, {exp, true}, {exp.Add(time.Second), true}} {
		if got := episodeLapsed(set, nil, c.now); got != c.want {
			t.Errorf("episodeLapsed(now = expiry%+v) = %v, want %v", c.now.Sub(exp), got, c.want)
		}
	}
	open := watchHoldVocabEntry(t, 2, uuid.New(), exp, map[string]any{"action": "set"})
	if episodeLapsed(open, nil, exp.Add(1000*time.Hour)) {
		t.Error("an episode with no expiry lapsed")
	}
}

// V4: the delay-key reader keeps EVERY watch-setter set row carrying the key,
// on any run (run A here is in no campaign item at all: a replaced item run),
// in sequence order. It drops another key's rows, an operator-setter row that
// carries the key text, and another account's row.
func TestHoldVocab_DelayRowsIncludeReplacedRuns(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	acct, otherAcct := uuid.New(), uuid.New()
	runA, runB, runC, runD, runE := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	const key, key2 = "campaign:k1", "campaign:k2"
	mk := func(seq int64, runID uuid.UUID, account uuid.UUID, payload any) *audit.Entry {
		e := watchHoldVocabEntry(t, seq, runID, now, payload)
		a := account
		e.AccountID = &a
		return e
	}
	operatorWithKey := map[string]any{"action": "set", "setter": dispatchHoldSetter{Kind: dispatchHoldSetterOperator, DelayKey: key}}
	aud := &auditFake{seeded: []*audit.Entry{
		mk(7, runB, acct, watchHoldVocabWatchSet(key)),
		mk(3, runA, acct, watchHoldVocabWatchSet(key)),
		mk(5, runC, acct, watchHoldVocabWatchSet(key2)),
		mk(6, runD, acct, operatorWithKey),
		mk(8, runE, otherAcct, watchHoldVocabWatchSet(key)),
	}}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: aud})
	rows, err := s.watchHoldDelayRows(ctx, acct.String(), key)
	if err != nil {
		t.Fatal(err)
	}
	var got []uuid.UUID
	for _, e := range rows {
		got = append(got, *e.RunID)
	}
	if want := []uuid.UUID{runA, runB}; !reflect.DeepEqual(got, want) {
		t.Errorf("watchHoldDelayRows = %v, want [A B] = %v", got, want)
	}

	if _, err := New(Config{Addr: "127.0.0.1:0"}).watchHoldDelayRows(ctx, acct.String(), key); !errors.Is(err, errHoldAuditUnavailable) {
		t.Errorf("no audit repo: err = %v, want errHoldAuditUnavailable", err)
	}
	failing := &auditFake{listAllErr: errors.New("boom")}
	if _, err := New(Config{Addr: "127.0.0.1:0", AuditRepo: failing}).watchHoldDelayRows(ctx, acct.String(), key); err == nil {
		t.Error("a ListAll error was swallowed")
	}
}

// V5: the anchor is the run of the LOWEST-sequence row that has SETTLED (is at
// least holdDelayAnchorSettle old). An unsettled lower row is skipped until it
// settles, and a later row on a third run never moves the anchor.
func TestHoldVocab_DelayAnchorIsLowestSettledSequence(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	run10, run12, run15 := uuid.New(), uuid.New(), uuid.New()
	row10 := watchHoldVocabEntry(t, 10, run10, now.Add(-1*time.Minute), watchHoldVocabWatchSet("k"))
	row12 := watchHoldVocabEntry(t, 12, run12, now.Add(-10*time.Minute), watchHoldVocabWatchSet("k"))
	rows := []*audit.Entry{row12, row10}
	if got, ok := watchHoldDelayAnchor(rows, now); !ok || got != run12 {
		t.Fatalf("anchor while 10 is unsettled = %v, %v; want 12's run %v", got, ok, run12)
	}
	later := now.Add(2 * time.Minute) // row 10 is now 3 minutes old
	if got, ok := watchHoldDelayAnchor(rows, later); !ok || got != run10 {
		t.Fatalf("anchor once 10 settled = %v, %v; want 10's run %v", got, ok, run10)
	}
	row15 := watchHoldVocabEntry(t, 15, run15, later.Add(-30*time.Minute), watchHoldVocabWatchSet("k"))
	if got, ok := watchHoldDelayAnchor(append(rows, row15), later); !ok || got != run10 {
		t.Errorf("anchor after a later row on a third run = %v, %v; want it unmoved at %v", got, ok, run10)
	}
	if _, ok := watchHoldDelayAnchor([]*audit.Entry{row10}, now); ok {
		t.Error("an anchor was derived with no settled row")
	}
}

// Q2 (operator ruling on concern 07913868): the anchor moves only DOWN.
// Sequences are allocated at INSERT and commit in any order, so rows A < B < C
// committing C, then B, then A (each long after its own timestamp) move the
// anchor C -> B -> A, one step per late lower-sequence commit and never back
// up, while a late higher-sequence row never moves it. The distinct anchors
// are therefore at most 1 + the number of downward moves, the bound the file
// header states.
func TestHoldVocab_DelayAnchorLateLowerCommitsMoveOnlyDownward(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	runA, runB, runC, runHigher := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	rowA := watchHoldVocabEntry(t, 17, runA, now.Add(-5*time.Minute), watchHoldVocabWatchSet("k"))
	rowB := watchHoldVocabEntry(t, 18, runB, now.Add(-6*time.Minute), watchHoldVocabWatchSet("k"))
	rowC := watchHoldVocabEntry(t, 19, runC, now.Add(-20*time.Minute), watchHoldVocabWatchSet("k"))
	rowHigher := watchHoldVocabEntry(t, 21, runHigher, now.Add(-30*time.Minute), watchHoldVocabWatchSet("k"))
	var committed []*audit.Entry
	anchors := map[uuid.UUID]bool{}
	var prev int64
	moves := 0
	for _, row := range []*audit.Entry{rowC, rowHigher, rowB, rowA} {
		committed = append(committed, row)
		got := watchHoldDelayAnchorRow(committed, now)
		id, ok := watchHoldDelayAnchor(committed, now)
		if got == nil || !ok || id != *got.RunID {
			t.Fatalf("anchor after committing %d = %v / %v, %v; want one settled anchor", row.Sequence, got, id, ok)
		}
		switch {
		case prev != 0 && got.Sequence > prev:
			t.Errorf("committing %d moved the anchor UP from %d to %d", row.Sequence, prev, got.Sequence)
		case prev != 0 && got.Sequence < prev:
			moves++
		}
		if row == rowHigher && got.Sequence != rowC.Sequence {
			t.Errorf("a late higher-sequence row moved the anchor to %d", got.Sequence)
		}
		anchors[id] = true
		prev = got.Sequence
	}
	if prev != rowA.Sequence || moves != 2 {
		t.Fatalf("final anchor %d after %d moves; want %d after two downward moves", prev, moves, rowA.Sequence)
	}
	if len(anchors) > 1+moves {
		t.Errorf("distinct anchors = %d, want at most 1 + %d moves", len(anchors), moves)
	}
	if again, _ := watchHoldDelayAnchor(committed, now.Add(time.Hour)); again != runA {
		t.Errorf("anchor drifted after settling: %v, want %v", again, runA)
	}
	if watchHoldDelayAnchorRow(nil, now) != nil {
		t.Error("an anchor row was derived from no rows")
	}
}

// watchHoldCommitFixture is a server with a memory seat store holding one live
// seat and a guarded memory audit repository.
type watchHoldCommitFixture struct {
	s     *Server
	aud   *holdAudit
	seats *watchseat.MemoryRepository
	seat  watchseat.Seat
	runID uuid.UUID
}

func newWatchHoldCommitFixture(t *testing.T) *watchHoldCommitFixture {
	t.Helper()
	f := &watchHoldCommitFixture{aud: newHoldAudit(), seats: watchseat.NewMemoryRepository(), runID: uuid.New()}
	d := 60
	f.seat = f.seats.Put(watchseat.Seat{
		AccountID: uuid.NewString(), Repository: "o/r", Generation: 1,
		Grants: []string{watchseat.GrantHoldDispatch}, DelayThresholdMinutes: &d,
		TokenID: uuid.NewString(), AttachedAt: time.Now().UTC(),
	})
	f.s = New(Config{Addr: "127.0.0.1:0", AuditRepo: f.aud, WatchSeatRepo: f.seats})
	return f
}

func (f *watchHoldCommitFixture) params() audit.ChainAppendParams {
	subject := f.seat.Subject()
	return audit.ChainAppendParams{
		RunID: f.runID, Timestamp: time.Now().UTC(), Category: CategoryRunDispatchHoldSet,
		ActorSubject: &subject, Payload: json.RawMessage(`{"action":"set"}`),
	}
}

func watchHoldSetHook(t *testing.T, hook func(context.Context, watchseat.Seat)) {
	t.Helper()
	prev := watchHoldBeforeCommit
	watchHoldBeforeCommit = hook
	t.Cleanup(func() { watchHoldBeforeCommit = prev })
}

// V6: a seat retired after authentication (the seat is already on ctx) and
// before the commit records NOTHING and maps to 401 watch_seat_retired.
func TestWatchHoldCommit_RetiredSeatRecordsNothing(t *testing.T) {
	f := newWatchHoldCommitFixture(t)
	watchHoldSetHook(t, func(ctx context.Context, seat watchseat.Seat) {
		if _, err := f.seats.Retire(ctx, seat.AccountID, seat.ID, watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"}); err != nil {
			t.Errorf("retire in hook: %v", err)
		}
	})
	_, err := f.s.commitWatchHoldAct(context.Background(), f.seat, f.params(), func(context.Context, audit.ChainReader) error { return nil })
	if !errors.Is(err, errWatchHoldSeatRetired) {
		t.Fatalf("commit after retire: err = %v, want errWatchHoldSeatRetired", err)
	}
	if status, code, _, ok := watchHoldCommitRefusal(err); !ok || status != http.StatusUnauthorized || code != "watch_seat_retired" {
		t.Errorf("refusal = %d %q (ok %v), want 401 watch_seat_retired", status, code, ok)
	}
	if rows := f.aud.holdRows(f.runID); len(rows) != 0 {
		t.Errorf("a retired seat committed %d rows, want 0", len(rows))
	}
}

// errWatchHoldGuardRefused is a guard's own typed refusal.
var errWatchHoldGuardRefused = errors.New("watch hold test: guard refused")

// V7: on the memory store (nil tx) the act goes through the repository's
// GuardedChainAppender: the guard runs, its refusal comes back UNWRAPPED and
// writes nothing, an admitting guard commits exactly the params, a nil guard
// is refused, and an audit repository without the guarded append (or no seat
// store) answers 503 with nothing recorded.
func TestWatchHoldCommit_NilTxUsesGuardedAppender(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldCommitFixture(t)

	guardRan := 0
	_, err := f.s.commitWatchHoldAct(ctx, f.seat, f.params(), func(context.Context, audit.ChainReader) error {
		guardRan++
		return errWatchHoldGuardRefused
	})
	if err != errWatchHoldGuardRefused { //nolint:errorlint // the guard refusal must come back unwrapped
		t.Fatalf("guard refusal: err = %v, want the guard's own error unwrapped", err)
	}
	if guardRan != 1 || len(f.aud.holdRows(f.runID)) != 0 {
		t.Fatalf("guard ran %d times, rows %d; want 1 and 0", guardRan, len(f.aud.holdRows(f.runID)))
	}

	entry, err := f.s.commitWatchHoldAct(ctx, f.seat, f.params(), func(context.Context, audit.ChainReader) error { return nil })
	if err != nil || entry == nil {
		t.Fatalf("admitted commit: entry %v, err %v", entry, err)
	}
	rows := f.aud.holdRows(f.runID)
	if len(rows) != 1 || rows[0].Category != CategoryRunDispatchHoldSet || *rows[0].ActorSubject != f.seat.Subject() {
		t.Fatalf("committed rows = %+v, want one set row by %s", rows, f.seat.Subject())
	}

	if _, err := f.s.commitWatchHoldAct(ctx, f.seat, f.params(), nil); !errors.Is(err, audit.ErrNilAppendGuard) {
		t.Errorf("nil guard: err = %v, want audit.ErrNilAppendGuard", err)
	}

	unguarded := newAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: unguarded, WatchSeatRepo: f.seats})
	_, err = s.commitWatchHoldAct(ctx, f.seat, f.params(), func(context.Context, audit.ChainReader) error { return nil })
	if status, code, _, ok := watchHoldCommitRefusal(err); !ok || status != http.StatusServiceUnavailable || code != runDispatchHoldCodeUnavailable {
		t.Errorf("unguarded audit repo: err %v -> %d %q, want 503 %s", err, status, code, runDispatchHoldCodeUnavailable)
	}
	if len(unguarded.appended) != 0 {
		t.Errorf("unguarded audit repo recorded %d rows, want 0", len(unguarded.appended))
	}
	noSeats := New(Config{Addr: "127.0.0.1:0", AuditRepo: f.aud})
	// Isolates the nil-guard refusal: with no seat store no downstream
	// appender is reached, so only commitWatchHoldAct's own check can answer
	// ErrNilAppendGuard here.
	if _, err := noSeats.commitWatchHoldAct(ctx, f.seat, f.params(), nil); !errors.Is(err, audit.ErrNilAppendGuard) {
		t.Errorf("nil guard, no seat store: err = %v, want audit.ErrNilAppendGuard before any store check", err)
	}
	if _, err := noSeats.commitWatchHoldAct(ctx, f.seat, f.params(), func(context.Context, audit.ChainReader) error { return nil }); !errors.Is(err, errWatchHoldCommitUnavailable) {
		t.Errorf("no seat store: err = %v, want errWatchHoldCommitUnavailable", err)
	}
	if _, _, _, ok := watchHoldCommitRefusal(errWatchHoldGuardRefused); ok {
		t.Error("a guard refusal was mapped as an infrastructure refusal")
	}
}

// TestHoldVocab_PayloadKeysPinned pins the wire keys every later slice, the
// containment inventory and docs/issue-comment-surfaces.md name.
func TestHoldVocab_PayloadKeysPinned(t *testing.T) {
	at := time.Now().UTC()
	keysOf := func(v any) []string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	for _, c := range []struct {
		name string
		v    any
		want []string
	}{
		{"setter", dispatchHoldSetter{Kind: "watch", Subject: "s", SeatID: "i", SeatGeneration: 1, DelayThresholdMinutes: 15, CampaignID: "c", DelayKey: "k"},
			[]string{"campaign_id", "delay_key", "delay_threshold_minutes", "kind", "seat_generation", "seat_id", "subject"}},
		{"set fields", dispatchHoldSetFields{Setter: &dispatchHoldSetter{Kind: "watch"}, ExpiresAt: &at, EvidencePaths: []string{"p"}, SupersedesWatchSetSequence: 1},
			[]string{"evidence_paths", "expires_at", "setter", "supersedes_watch_set_sequence"}},
		{"clear fields", dispatchHoldClearFields{Release: "manual", ClearedSetterKind: "watch", SupersededBySetSequence: 1, Authority: &dispatchHoldAuthority{Kind: "k", Basis: "b", Unverified: true}},
			[]string{"authority", "cleared_setter_kind", "release", "superseded_by_set_sequence"}},
		{"renewed", dispatchHoldRenewedPayload{}, []string{"actor", "expires_at", "reason", "renews_set_sequence"}},
		{"clear refused", dispatchHoldClearRefusedPayload{}, []string{"action", "actor", "code", "set_sequence", "setter_kind"}},
		{"notice", dispatchHoldNoticePayload{Phase: "p", ActSequence: 1, Act: "a", Recipient: "r", Attempt: 1, ClaimSequence: 1, CrewSequence: 1, ErrorClass: "e", DedupeKey: "k", RetryAt: &at},
			[]string{"act", "act_sequence", "attempt", "claim_sequence", "crew_sequence", "dedupe_key", "error_class", "phase", "recipient", "retry_at"}},
		{"delay", dispatchHoldDelayPayload{Phase: "p", DelayKey: "k", Multiple: 1, ThresholdMinutes: 1, TotalMinutes: 1, SeatID: "s", SeatGeneration: 1, HeldRuns: []string{"r"}, SetSequences: []int64{1}, Attempt: 1, ClaimSequence: 1, CrewSequence: 1, ErrorClass: "e"},
			[]string{"attempt", "claim_sequence", "crew_sequence", "delay_key", "error_class", "held_runs", "multiple", "phase", "seat_generation", "seat_id", "set_sequences", "threshold_minutes", "total_minutes"}},
	} {
		if got := keysOf(c.v); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s keys = %v, want %v", c.name, got, c.want)
		}
	}
	// The legacy-tolerant decoders: a renewal naming no set is no renewal,
	// and a malformed row decodes to nothing.
	if _, ok := decodeHoldRenewed(&audit.Entry{Payload: json.RawMessage(`{"reason":"r"}`)}); ok {
		t.Error("a renewal with no renews_set_sequence decoded")
	}
	if _, ok := decodeHoldClearFields(&audit.Entry{Payload: json.RawMessage(`{bad`)}); ok {
		t.Error("a malformed cleared row decoded")
	}
	if f, ok := decodeHoldClearFields(&audit.Entry{Payload: json.RawMessage(`{"release":"expired","clears_set_sequence":4}`)}); !ok || f.Release != dispatchHoldReleaseExpired {
		t.Errorf("decodeHoldClearFields = %+v, %v; want release expired", f, ok)
	}
	if got, want := holdDelayKeyForCampaign(uuid.Nil), "campaign:"+uuid.Nil.String(); got != want {
		t.Errorf("campaign key = %q, want %q", got, want)
	}
	if got, want := holdDelayKeyForLineage(uuid.Nil), "lineage:"+uuid.Nil.String(); got != want {
		t.Errorf("lineage key = %q, want %q", got, want)
	}
}

// TestHoldVocab_CategoriesInternal pins the four #5714 kinds as registered and
// INTERNAL: none is an issue-comment activity category, so no anchor or status
// timeline renders a hold renewal, refusal, notice or escalation.
func TestHoldVocab_CategoriesInternal(t *testing.T) {
	for _, c := range []string{
		CategoryRunDispatchHoldRenewed, CategoryRunDispatchHoldClearRefused,
		CategoryRunDispatchHoldNotice, CategoryRunDispatchHoldDelayEscalated,
	} {
		if !audit.IsKnownCategory(c) {
			t.Errorf("%s is not registered in audit.KnownCategories", c)
		}
		if issuecomment.RendersActivity(c) {
			t.Errorf("%s is an issue-comment activity category; it must stay INTERNAL", c)
		}
	}
}
