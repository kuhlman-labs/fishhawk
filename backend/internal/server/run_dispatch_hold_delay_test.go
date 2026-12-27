package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// holdDelayEscalations counts escalation sends and the delay rows by
// phase/multiple across every given run.
func holdDelayEscalations(f *holdNoticeFixture) []holdNoticeSent {
	var out []holdNoticeSent
	for _, sd := range f.sender.all() {
		if sd.msg.Type == crewmessage.TypeEscalation {
			out = append(out, sd)
		}
	}
	return out
}

func holdDelayRowsByPhase(f *holdNoticeFixture, runIDs ...uuid.UUID) map[string]int {
	out := map[string]int{}
	for _, id := range runIDs {
		for _, e := range f.aud.rows(id, CategoryRunDispatchHoldDelayEscalated) {
			var p dispatchHoldDelayPayload
			_ = json.Unmarshal(e.Payload, &p)
			out[p.Phase+"/"+string(rune('0'+p.Multiple))]++
		}
	}
	return out
}

// holdDelaySeedEpisode seeds a watch set on runID at start (key, threshold)
// and, when length > 0, its stamped clear at start+length.
func holdDelaySeedEpisode(t *testing.T, f *holdNoticeFixture, runID uuid.UUID, key string, threshold int, start time.Time, length time.Duration) *audit.Entry {
	t.Helper()
	set := f.aud.seed(t, runID, CategoryRunDispatchHoldSet, start, "watch/o/r", holdNoticeWatchSet("r", key, threshold, nil))
	if length > 0 {
		f.aud.seed(t, runID, CategoryRunDispatchHoldCleared, start.Add(length), "watch/o/r", holdNoticeClear(set.Sequence, "done", "watch/o/r", dispatchHoldReleaseManual))
	}
	return set
}

// D1: two runs' episodes summing to 1.5x the threshold give one claim and one
// sent row on the anchor (the lowest settled sequence) and one captain
// escalation on the repository anchor.
func TestHoldDelay_PastThresholdSendsOneEscalation(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a, b := f.newRun(), f.newRun()
	start := f.clock().Add(-3 * time.Hour)
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, start, 50*time.Minute)
	holdDelaySeedEpisode(t, f, b.ID, "campaign:c", 60, start, 40*time.Minute)
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Multiple != 1 || rep.Anchor != a.ID || rep.Phase != holdNoticePhaseSent {
		t.Fatalf("report = %+v, want multiple 1 sent on anchor %s", rep, a.ID)
	}
	esc := holdDelayEscalations(f)
	if len(esc) != 1 || esc[0].msg.RecipientRole != crewmessage.RoleCaptain || esc[0].msg.SenderRole != crewmessage.RoleWatch ||
		esc[0].msg.Anchor.Repository != "o/r" {
		t.Fatalf("escalations = %+v, want one watch→captain on repository o/r", esc)
	}
	if p := holdDelayRowsByPhase(f, a.ID); p["claimed/1"] != 1 || p["sent/1"] != 1 {
		t.Errorf("anchor delay rows = %v, want one claim and one sent at multiple 1", p)
	}
	if p := holdDelayRowsByPhase(f, b.ID); len(p) != 0 {
		t.Errorf("non-anchor run carries delay rows %v", p)
	}
}

// D2: a 3.4x sum claims once, at the highest multiple 3.
func TestHoldDelay_SkippedMultiplesEscalateOnceAtHighest(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-5*time.Hour), 204*time.Minute)
	if _, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); err != nil {
		t.Fatal(err)
	}
	if p := holdDelayRowsByPhase(f, a.ID); p["claimed/3"] != 1 || p["sent/3"] != 1 || len(p) != 2 {
		t.Errorf("delay rows = %v, want exactly one claim and one sent at multiple 3", p)
	}
}

// D3 (R10c): an episode on a REPLACED item run (no longer any item's run; the
// reader never consults items) still counts: 30 + 20 minutes over 45.
func TestHoldDelay_ReplacedItemRunCounted(t *testing.T) {
	f := newHoldNoticeFixture(t)
	replaced, current := f.newRun(), f.newRun()
	start := f.clock().Add(-2 * time.Hour)
	holdDelaySeedEpisode(t, f, replaced.ID, "campaign:c", 45, start, 30*time.Minute)
	holdDelaySeedEpisode(t, f, current.ID, "campaign:c", 45, start.Add(40*time.Minute), 20*time.Minute)
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	if err != nil {
		t.Fatal(err)
	}
	if rep.TotalMinutes != 50 || rep.Multiple != 1 || len(holdDelayEscalations(f)) != 1 {
		t.Errorf("report = %+v escalations = %d; want 50 minutes, multiple 1, one escalation", rep, len(holdDelayEscalations(f)))
	}
}

// D4: an episode with no clear is capped at its effective expiry (30 min),
// not counted to now (+5 h).
func TestHoldDelay_EpisodeCappedAtEffectiveExpiry(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	start := f.clock().Add(-5 * time.Hour)
	f.aud.seed(t, a.ID, CategoryRunDispatchHoldSet, start, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, map[string]any{"expires_at": start.Add(30 * time.Minute)}))
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	if err != nil {
		t.Fatal(err)
	}
	if rep.TotalMinutes != 30 || rep.Multiple != 0 || len(holdDelayEscalations(f)) != 0 {
		t.Errorf("report = %+v, want 30 minutes and no escalation", rep)
	}
}

// Terminal runs are counted up to their UpdatedAt.
func TestHoldDelay_TerminalRunCappedAtUpdatedAt(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	start := f.clock().Add(-5 * time.Hour)
	f.rr.mu.Lock()
	a.State, a.UpdatedAt = "succeeded", start.Add(20*time.Minute)
	f.rr.mu.Unlock()
	f.aud.seed(t, a.ID, CategoryRunDispatchHoldSet, start, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	if err != nil {
		t.Fatal(err)
	}
	if rep.TotalMinutes != 20 || rep.Multiple != 0 {
		t.Errorf("report = %+v, want 20 minutes (terminal cap)", rep)
	}
}

// D5: the dedupe key is (key, multiple): a sent row at (K, 2) stops a second
// claim at multiple 2 even after the threshold changed.
func TestHoldDelay_DedupeKeyIsKeyAndMultiple(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	start := f.clock().Add(-5 * time.Hour)
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, start, 130*time.Minute)
	f.aud.seed(t, a.ID, CategoryRunDispatchHoldDelayEscalated, start, runDispatchHoldSystemActor,
		dispatchHoldDelayPayload{Phase: holdNoticePhaseSent, DelayKey: "campaign:c", Multiple: 2, ThresholdMinutes: 50})
	if _, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); err != nil {
		t.Fatal(err)
	}
	if n := len(holdDelayEscalations(f)); n != 0 {
		t.Errorf("escalations = %d, want 0 (already sent at multiple 2)", n)
	}
}

// D6 + Q6: a lineage key escalates with its root (the lowest settled row) as
// anchor; a run stamped with its NEAREST campaign's key counts toward that key
// only, never toward the other campaign its lineage reaches.
func TestHoldDelay_LineageKeyAndNearestCampaignKey(t *testing.T) {
	f := newHoldNoticeFixture(t)
	root, child := f.newRun(), f.newRun()
	key := holdDelayKeyForLineage(root.ID)
	start := f.clock().Add(-3 * time.Hour)
	holdDelaySeedEpisode(t, f, root.ID, key, 30, start, 20*time.Minute)
	holdDelaySeedEpisode(t, f, child.ID, key, 30, start.Add(time.Minute), 20*time.Minute)
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", key)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Anchor != root.ID || rep.Multiple != 1 || rep.Phase != holdNoticePhaseSent {
		t.Errorf("lineage report = %+v, want multiple 1 anchored on root %s", rep, root.ID)
	}
	// Nearest-campaign rule: the item run of nearer campaign A stamped A.
	nearer, farther := "campaign:"+uuid.NewString(), "campaign:"+uuid.NewString()
	item := f.newRun()
	holdDelaySeedEpisode(t, f, item.ID, nearer, 30, start, 40*time.Minute)
	if rep, _ := f.s.evaluateWatchHoldDelay(context.Background(), "", nearer); rep.Multiple != 1 || rep.Phase != holdNoticePhaseSent {
		t.Errorf("nearer campaign report = %+v, want an escalation", rep)
	}
	if rep, _ := f.s.evaluateWatchHoldDelay(context.Background(), "", farther); rep.TotalMinutes != 0 {
		t.Errorf("farther campaign counted %d minutes, want 0", rep.TotalMinutes)
	}
}

// D7: a failed send writes phase failed; the evaluation at the end of its
// retry backoff (#5714 concern 0a59b183) retries it, and one inside the
// backoff spends no attempt.
func TestHoldDelay_SendFailureWritesFailedAndRetries(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.fail = 1
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	due := f.clock().Add(holdNoticeRetryBackoff(1))
	if err != nil || rep.Phase != holdNoticePhaseFailed || !rep.NextDeadline.Equal(due) {
		t.Fatalf("first evaluation = %+v, %v; want failed, due at the first backoff's end %v", rep, err, due)
	}
	if rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); err != nil || rep.Phase != holdNoticePhaseFailed || !rep.NextDeadline.Equal(due) {
		t.Fatalf("evaluation inside the backoff = %+v, %v; want failed, due %v", rep, err, due)
	}
	if p := holdDelayRowsByPhase(f, a.ID); p["claimed/1"] != 1 {
		t.Fatalf("delay rows inside the backoff = %v, want one claim", p)
	}
	f.advance(holdNoticeRetryBackoff(1))
	if _, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); err != nil {
		t.Fatal(err)
	}
	if p := holdDelayRowsByPhase(f, a.ID); p["claimed/1"] != 2 || p["failed/1"] != 1 || p["sent/1"] != 1 {
		t.Errorf("delay rows = %v, want two claims, one failed, one sent", p)
	}
}

// #5714 concern 0a59b183: escalation attempts are spaced like the notices'.
// Five immediate evaluations at one frozen instant spend exactly ONE attempt;
// one second before each failed attempt's backoff ends spends none; at its
// end exactly the next. After holdNoticeMaxAttempts failures the next
// evaluation records the multiple exhausted.
func TestHoldDelay_FailedSendRetriesAreSpaced(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.fail = 100
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
	eval := func() holdDelayReport {
		t.Helper()
		rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	claims := func() int { return holdDelayRowsByPhase(f, a.ID)["claimed/1"] }
	var rep holdDelayReport
	for i := 0; i < 5; i++ {
		rep = eval()
	}
	if n := claims(); n != 1 {
		t.Fatalf("five immediate evaluations at one instant spent %d attempts, want exactly 1", n)
	}
	for attempt := 1; attempt < holdNoticeMaxAttempts; attempt++ {
		backoff := holdNoticeRetryBackoff(attempt)
		if want := f.clock().Add(backoff); rep.Phase != holdNoticePhaseFailed || !rep.NextDeadline.Equal(want) {
			t.Fatalf("after attempt %d: report = %+v, want failed, due %v (+%v)", attempt, rep, want, backoff)
		}
		f.advance(backoff - time.Second)
		rep = eval()
		if n := claims(); n != attempt {
			t.Fatalf("1 s before attempt %d's backoff ends: claims = %d, want %d", attempt, n, attempt)
		}
		f.advance(time.Second)
		eval()
		rep = eval()
		if n := claims(); n != attempt+1 {
			t.Fatalf("at attempt %d's backoff end, two evaluations: claims = %d, want exactly %d", attempt, n, attempt+1)
		}
	}
	// The last attempt has no backoff: the next evaluation at its instant
	// records the multiple exhausted, and later ones add nothing.
	if rep.Phase != holdNoticePhaseExhausted {
		t.Fatalf("after %d failed attempts: phase = %q, want exhausted", holdNoticeMaxAttempts, rep.Phase)
	}
	f.advance(time.Hour)
	eval()
	if p := holdDelayRowsByPhase(f, a.ID); p["claimed/1"] != holdNoticeMaxAttempts || p["failed/1"] != holdNoticeMaxAttempts || p["exhausted/1"] != 1 || p["sent/1"] != 0 {
		t.Errorf("delay rows = %v, want %d claims, %d failed, one exhausted", p, holdNoticeMaxAttempts, holdNoticeMaxAttempts)
	}
}

// D8: a second evaluation adds nothing.
func TestHoldDelay_SecondEvaluationAddsNothing(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
	for i := 0; i < 3; i++ {
		f.advance(5 * time.Minute)
		if _, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(holdDelayEscalations(f)); n != 1 {
		t.Errorf("escalations = %d, want 1", n)
	}
	if n := len(f.aud.rows(a.ID, CategoryRunDispatchHoldDelayEscalated)); n != 2 {
		t.Errorf("delay rows = %d, want 2 (one claim, one sent)", n)
	}
}

// An unsettled anchor defers the claim to the settle instant (#5714 concern
// 60d3332a): the key's ONLY row is over its threshold while still younger
// than holdDelayAnchorSettle, so an evaluation BEFORE the settle instant
// claims and escalates nothing and is due at the settle instant; the
// evaluation after it sends.
func TestHoldDelay_UnsettledAnchorDefers(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	setAt := f.clock().Add(-90 * time.Second)
	// A 1-minute threshold: 1.5 min held is over it, 30 s before the row
	// settles.
	f.aud.seed(t, a.ID, CategoryRunDispatchHoldSet, setAt, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 1, nil))
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	settleAt := setAt.Add(holdDelayAnchorSettle)
	if err != nil || rep.Multiple != 1 || rep.Phase != "" || rep.Anchor != uuid.Nil || !rep.NextDeadline.Equal(settleAt) {
		t.Fatalf("report before the settle instant = %+v, %v; want multiple 1 crossed, no anchor, no phase, due at %v", rep, err, settleAt)
	}
	if rows := f.aud.rows(a.ID, CategoryRunDispatchHoldDelayEscalated); len(rows) != 0 {
		t.Fatalf("delay rows before the settle instant = %d, want no claim", len(rows))
	}
	if n := len(f.sender.all()); n != 0 {
		t.Fatalf("escalations sent before the settle instant = %d, want 0", n)
	}
	f.advance(settleAt.Sub(f.clock()))
	if rep, _ := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); rep.Phase != holdNoticePhaseSent || rep.Anchor != a.ID {
		t.Fatalf("settled report = %+v, want sent on %s", rep, a.ID)
	}
}

// holdDelayDecision is one evaluator reaching the claim (holdDelayBeforeClaim):
// its anchor's set sequence and the lowest set sequence visible at that
// instant.
type holdDelayDecision struct{ anchorSeq, lowestVisible int64 }

// Q2 (operator ruling on concern 07913868): three watch-set rows A < B < C
// commit out of order (C, then B, then A), each evaluated right after its
// commit while the previous anchor's evaluator is still past its checks, with
// an overlapping evaluator on the newest anchor and a STALE evaluator on the
// first one. The escalations at multiple 1 stay within 1 + the two downward
// anchor moves (3), each anchor run sends at most once (half i), and no
// evaluator decides on an anchor while a lower row is visible (half ii).
func TestHoldDelay_ThreeLateLowerCommitsBoundedByAnchorMoves(t *testing.T) {
	f := newHoldNoticeFixture(t)
	ctx := context.Background()
	const key = "campaign:c"
	a, b, c := f.newRun(), f.newRun(), f.newRun()
	f.aud.mu.Lock()
	f.aud.hidden[a.ID], f.aud.hidden[b.ID], f.aud.hidden[c.ID] = true, true, true
	f.aud.mu.Unlock()
	start := f.clock().Add(-3 * time.Hour)
	// Sequences A < B < C; C alone crosses 60, all three sum to 110 (k stays 1).
	seqOf := map[uuid.UUID]int64{
		a.ID: holdDelaySeedEpisode(t, f, a.ID, key, 60, start, 20*time.Minute).Sequence,
		b.ID: holdDelaySeedEpisode(t, f, b.ID, key, 60, start, 20*time.Minute).Sequence,
		c.ID: holdDelaySeedEpisode(t, f, c.ID, key, 60, start, 70*time.Minute).Sequence,
	}
	commit := func(id uuid.UUID) {
		f.aud.mu.Lock()
		delete(f.aud.hidden, id)
		f.aud.mu.Unlock()
	}
	lowestVisible := func() int64 {
		cat := CategoryRunDispatchHoldSet
		rows, _ := f.aud.ListAll(ctx, audit.ListAllParams{Category: &cat})
		low := int64(-1)
		for _, e := range rows {
			if low < 0 || e.Sequence < low {
				low = e.Sequence
			}
		}
		return low
	}
	evaluate := func(ctx context.Context) {
		if _, err := f.s.evaluateWatchHoldDelay(ctx, "", key); err != nil {
			t.Errorf("evaluate: %v", err)
		}
	}
	stale := func(ctx context.Context, r *run.Run) string {
		rr, _ := f.rr.GetRun(ctx, r.ID)
		ev := holdDelayEvaluation{total: 70 * time.Minute, threshold: time.Hour, thresholdM: 60, anchorSeq: seqOf[r.ID]}
		phase, _, err := f.s.escalateHoldDelayOnAnchor(ctx, rr, key, 1, ev, f.clock())
		if err != nil {
			t.Errorf("stale evaluator on %s: %v", r.ID, err)
		}
		return phase
	}
	var decisions []holdDelayDecision
	script := map[uuid.UUID]func(context.Context){
		// E_C is past its checks: B commits and E_B evaluates.
		c.ID: func(ctx context.Context) { commit(b.ID); evaluate(ctx) },
		// E_B is past its checks: A commits and E_A evaluates; then an
		// evaluator whose listing predates both commits tries C again.
		b.ID: func(ctx context.Context) {
			commit(a.ID)
			evaluate(ctx)
			if phase := stale(ctx, c); phase != "" {
				t.Errorf("stale evaluator on C after A and B committed = %q, want nothing claimed", phase)
			}
		},
		// E_A is past its checks: an overlapping evaluator on the same anchor.
		a.ID: func(ctx context.Context) { evaluate(ctx) },
	}
	holdDelayBeforeClaim = func(ctx context.Context, anchor uuid.UUID, _ string, _ int) {
		decisions = append(decisions, holdDelayDecision{anchorSeq: seqOf[anchor], lowestVisible: lowestVisible()})
		if fn := script[anchor]; fn != nil {
			delete(script, anchor)
			fn(ctx)
		}
	}
	t.Cleanup(func() { holdDelayBeforeClaim = nil })
	commit(c.ID)
	evaluate(ctx) // E_C
	holdDelayBeforeClaim = nil
	// Later evaluations, sequential and overlapping, add nothing.
	for i := 0; i < 3; i++ {
		evaluate(ctx)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); evaluate(ctx) }()
	}
	wg.Wait()
	if phase := stale(ctx, b); phase != holdNoticePhaseSent {
		t.Errorf("stale evaluator on B after it escalated = %q, want the settled sent read", phase)
	}

	if n := len(holdDelayEscalations(f)); n > 3 {
		t.Errorf("escalations at multiple 1 = %d, want at most 3 (1 + two downward anchor moves)", n)
	}
	for _, r := range []*run.Run{a, b, c} {
		if p := holdDelayRowsByPhase(f, r.ID); p["sent/1"] > 1 {
			t.Errorf("anchor %s sent %d times at multiple 1, want at most once (half i): %v", r.ID, p["sent/1"], p)
		}
	}
	reached := map[int64]bool{}
	prev := int64(-1)
	for i, d := range decisions {
		reached[d.anchorSeq] = true
		if d.anchorSeq != d.lowestVisible {
			t.Errorf("decision %d claimed on anchor sequence %d while %d was visible (half ii)", i, d.anchorSeq, d.lowestVisible)
		}
		if prev >= 0 && d.anchorSeq > prev {
			t.Errorf("decision %d moved the anchor UP from %d to %d (half ii)", i, prev, d.anchorSeq)
		}
		prev = d.anchorSeq
	}
	if len(reached) != 3 {
		t.Fatalf("anchors decided = %v, want all three (C, B, A) exercised", reached)
	}

	// Sequential evaluation after the moves: one escalation at multiple 2,
	// on the lowest anchor.
	before := len(holdDelayEscalations(f))
	f.aud.seed(t, a.ID, CategoryRunDispatchHoldSet, f.clock().Add(-45*time.Minute), "watch/o/r", holdNoticeWatchSet("r", key, 60, nil))
	for i := 0; i < 3; i++ {
		evaluate(ctx)
	}
	if n := len(holdDelayEscalations(f)); n != before+1 {
		t.Errorf("escalations after multiple 2 = %d, want %d (one at multiple 2)", n, before+1)
	}
	if p := holdDelayRowsByPhase(f, a.ID); p["sent/2"] != 1 {
		t.Errorf("lowest anchor rows = %v, want multiple 2 sent on it", p)
	}
}

// Q2 (sequential): after the old anchor escalated, a late lower-sequence
// commit moves the anchor, and the cross-run stand-down keeps the count at
// one: no duplicate without a race.
func TestHoldDelay_LateLowerSequenceCommitSequentialNoDuplicate(t *testing.T) {
	f := newHoldNoticeFixture(t)
	early, late := f.newRun(), f.newRun()
	start := f.clock().Add(-3 * time.Hour)
	f.aud.mu.Lock()
	f.aud.hidden[late.ID] = true
	f.aud.mu.Unlock()
	holdDelaySeedEpisode(t, f, late.ID, "campaign:c", 60, start, 10*time.Minute)
	holdDelaySeedEpisode(t, f, early.ID, "campaign:c", 60, start, 70*time.Minute)
	if rep, _ := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); rep.Anchor != early.ID || rep.Phase != holdNoticePhaseSent {
		t.Fatalf("pre-commit report = %+v, want multiple 1 sent on %s", rep, early.ID)
	}
	f.aud.mu.Lock()
	delete(f.aud.hidden, late.ID)
	f.aud.mu.Unlock()
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	if err != nil || rep.Anchor != late.ID {
		t.Fatalf("post-commit report = %+v, %v; want the anchor moved to %s", rep, err, late.ID)
	}
	if n := len(holdDelayEscalations(f)); n != 1 {
		t.Errorf("escalations = %d, want 1 (the cross-run stand-down)", n)
	}
}

// Pure fold edges: nil rows are skipped, a legacy clear newer than the set
// ends it, and holdDelayStateOf folds only the key's rows (exhausted counts as
// escalated; a claim at a higher multiple with no outcome is pending).
func TestHoldDelay_PureFoldEdges(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	runID := uuid.New()
	set := watchHoldVocabEntry(t, 5, runID, t0, watchHoldVocabWatchSet("campaign:c"))
	legacy := watchHoldVocabEntry(t, 7, runID, t0.Add(10*time.Minute), map[string]any{"action": "clear", "reason": "legacy", "actor": "github:op"})
	later := watchHoldVocabEntry(t, 6, runID, t0.Add(20*time.Minute), watchHoldVocabWatchSet("campaign:c"))
	end, open := holdDelayEpisodeEnd(set, holdDelayRun{sets: []*audit.Entry{nil, set, later}, clears: []*audit.Entry{nil, legacy}}, t0.Add(time.Hour))
	if open || !end.Equal(t0.Add(10*time.Minute)) {
		t.Errorf("episode end = %v open %v, want the legacy clear at +10m", end, open)
	}
	ev := holdDelayEvaluate([]*audit.Entry{nil, {Sequence: 9}, set}, map[uuid.UUID]holdDelayRun{runID: {clears: []*audit.Entry{legacy}}}, t0.Add(time.Hour))
	if ev.total != 10*time.Minute || len(ev.setSeqs) != 1 {
		t.Errorf("evaluation = %+v, want only the one well-formed row counted", ev)
	}

	row := func(seq int64, at time.Time, p dispatchHoldDelayPayload) *audit.Entry {
		e := watchHoldVocabEntry(t, seq, runID, at, p)
		e.Category = CategoryRunDispatchHoldDelayEscalated
		return e
	}
	rows := []*audit.Entry{
		row(1, t0, dispatchHoldDelayPayload{Phase: holdNoticePhaseSent, DelayKey: "campaign:other", Multiple: 2}),
		row(2, t0, dispatchHoldDelayPayload{Phase: holdNoticePhaseClaimed, DelayKey: "campaign:c", Multiple: 2}),
		row(3, t0, dispatchHoldDelayPayload{Phase: holdNoticePhaseFailed, DelayKey: "campaign:c", Multiple: 2, ClaimSequence: 2}),
		row(4, t0.Add(time.Minute), dispatchHoldDelayPayload{Phase: holdNoticePhaseClaimed, DelayKey: "campaign:c", Multiple: 3}),
		row(5, t0, dispatchHoldDelayPayload{Phase: holdNoticePhaseExhausted, DelayKey: "campaign:c", Multiple: 2}),
	}
	st := holdDelayStateOf(rows, "campaign:c", 2)
	if !st.escalated || !st.exhaustedAtK || !st.failedAtK || st.sentAtK || st.claimsAtK != 1 || !st.pendingClaimAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("state = %+v, want escalated by the exhausted row, one claim at k, failed at k and the k+1 claim pending", st)
	}

	a, b := t0, t0.Add(time.Minute)
	if holdDelayEarlier(a, b) != a || holdDelayEarlier(b, a) != a || holdDelayEarlier(time.Time{}, b) != b || holdDelayEarlier(a, time.Time{}) != a {
		t.Error("holdDelayEarlier did not return the earlier non-zero instant")
	}
}

// A newest watch set with no delay threshold is not evaluated.
func TestHoldDelay_ZeroThresholdNotEvaluated(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 0, f.clock().Add(-3*time.Hour), 70*time.Minute)
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	if err != nil || rep.TotalMinutes != 70 || rep.ThresholdMinutes != 0 || rep.Multiple != 0 || !rep.NextDeadline.IsZero() {
		t.Errorf("report = %+v, %v; want 70 minutes counted and nothing evaluated", rep, err)
	}
	if n := len(holdDelayEscalations(f)); n != 0 {
		t.Errorf("escalations = %d, want 0", n)
	}
}

// A crossed multiple with no settled row claims nothing and is due at the
// earliest row's settle instant (not the lowest sequence's).
func TestHoldDelay_UnsettledAnchorDueAtEarliestSettle(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a, b := f.newRun(), f.newRun()
	now := f.clock()
	f.aud.seed(t, a.ID, CategoryRunDispatchHoldSet, now.Add(-30*time.Second), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 1, nil))
	f.aud.seed(t, b.ID, CategoryRunDispatchHoldSet, now.Add(-100*time.Second), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 1, nil))
	rep, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c")
	if err != nil || rep.Multiple != 2 || rep.Anchor != uuid.Nil || rep.Phase != "" {
		t.Fatalf("report = %+v, %v; want multiple 2 with no anchor", rep, err)
	}
	if want := now.Add(-100 * time.Second).Add(holdDelayAnchorSettle); !rep.NextDeadline.Equal(want) {
		t.Errorf("next deadline = %v, want the earliest settle %v", rep.NextDeadline, want)
	}
	if n := len(holdDelayEscalations(f)); n != 0 {
		t.Errorf("escalations = %d, want 0 before any row settles", n)
	}
}

// holdFaultRunRepo fails GetRun.
type holdFaultRunRepo struct{ *orchestratorRepo }

func (holdFaultRunRepo) GetRun(context.Context, uuid.UUID) (*run.Run, error) {
	return nil, errHoldFault
}

// A failed chain or run read fails the evaluation; a run missing from the
// store (or no run store) leaves the anchor unreadable.
func TestHoldDelay_ReadFailures(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *holdNoticeFixture) uuid.UUID
	}{
		{"set read", func(f *holdNoticeFixture) uuid.UUID {
			f.fault(holdFaultOn(CategoryRunDispatchHoldSet), nil)
			return f.newRun().ID
		}},
		{"cleared read", func(f *holdNoticeFixture) uuid.UUID {
			f.fault(holdFaultOn(CategoryRunDispatchHoldCleared), nil)
			return f.newRun().ID
		}},
		{"renewed read", func(f *holdNoticeFixture) uuid.UUID {
			f.fault(holdFaultOn(CategoryRunDispatchHoldRenewed), nil)
			return f.newRun().ID
		}},
		{"cross-run delay read", func(f *holdNoticeFixture) uuid.UUID {
			f.fault(holdFaultOn(CategoryRunDispatchHoldDelayEscalated), nil)
			return f.newRun().ID
		}},
		{"run read", func(f *holdNoticeFixture) uuid.UUID {
			f.s.cfg.RunRepo = holdFaultRunRepo{f.rr}
			return f.newRun().ID
		}},
		{"run missing from the store", func(*holdNoticeFixture) uuid.UUID { return uuid.New() }},
		{"no run store", func(f *holdNoticeFixture) uuid.UUID {
			id := f.newRun().ID
			f.s.cfg.RunRepo = nil
			return id
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			runID := c.setup(f)
			holdDelaySeedEpisode(t, f, runID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
			if _, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); err == nil {
				t.Error("evaluation succeeded, want the read failure")
			}
			if n := len(holdDelayEscalations(f)); n != 0 {
				t.Errorf("escalations = %d, want 0", n)
			}
		})
	}
}

// holdDelayAnchorFixture is a fixture, an anchor run and a 70-minute
// evaluation over a 60-minute threshold (multiple 1).
func holdDelayAnchorFixture(t *testing.T) (*holdNoticeFixture, *run.Run, holdDelayEvaluation) {
	t.Helper()
	f := newHoldNoticeFixture(t)
	anchor := f.newRun()
	rr, err := f.rr.GetRun(context.Background(), anchor.ID)
	if err != nil {
		t.Fatal(err)
	}
	return f, rr, holdDelayEvaluation{total: 70 * time.Minute, threshold: time.Hour, thresholdM: 60,
		heldRuns: []string{anchor.ID.String()}, setSeqs: []int64{1}}
}

// The anchor protocol's refusals and guards: an unreadable anchor, no
// mailbox, a failed delay read, an escalated or in-flight multiple, and
// claims lost in the pre-claim window, none of which sends.
func TestHoldDelay_AnchorProtocolRefusals(t *testing.T) {
	ctx := context.Background()
	seedDelay := func(t *testing.T, f *holdNoticeFixture, runID uuid.UUID, p dispatchHoldDelayPayload) {
		f.aud.seed(t, runID, CategoryRunDispatchHoldDelayEscalated, f.clock(), runDispatchHoldSystemActor, p)
	}
	t.Run("anchor unreadable", func(t *testing.T) {
		f, _, ev := holdDelayAnchorFixture(t)
		if _, _, err := f.s.escalateHoldDelayOnAnchor(ctx, nil, "campaign:c", 1, ev, f.clock()); err == nil {
			t.Error("a nil anchor did not fail")
		}
	})
	t.Run("no mailbox", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		holdNoticeMailbox = func(*Server) holdNoticeSender { return nil }
		if _, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock()); !errors.Is(err, errHoldNoticeUnavailable) {
			t.Errorf("err = %v, want errHoldNoticeUnavailable", err)
		}
	})
	t.Run("delay read", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		f.fault(holdFaultOn(CategoryRunDispatchHoldDelayEscalated), nil)
		if _, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock()); !errors.Is(err, errHoldFault) {
			t.Errorf("err = %v, want the injected read failure", err)
		}
	})
	t.Run("already escalated", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		seedDelay(t, f, anchor.ID, dispatchHoldDelayPayload{Phase: holdNoticePhaseSent, DelayKey: "campaign:c", Multiple: 2})
		phase, due, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
		if err != nil || phase != holdNoticePhaseSent || !due.IsZero() {
			t.Errorf("= %q, %v, %v; want sent and settled", phase, due, err)
		}
	})
	t.Run("claim in flight", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		seedDelay(t, f, anchor.ID, dispatchHoldDelayPayload{Phase: holdNoticePhaseClaimed, DelayKey: "campaign:c", Multiple: 1, Attempt: 1})
		phase, due, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
		if err != nil || phase != holdNoticePhaseClaimed || !due.Equal(f.clock().Add(holdNoticeClaimLease)) {
			t.Errorf("= %q, %v, %v; want claimed, due at the lease end", phase, due, err)
		}
	})
	// Half (ii): a visible lower-sequence row stands the claim down, due at
	// that row's settle (now once it has settled); nothing is claimed or sent.
	for _, c := range []struct {
		name string
		age  time.Duration
		due  time.Duration
	}{{"lower row unsettled", time.Minute, time.Minute}, {"lower row settled", time.Hour, 0}} {
		t.Run(c.name, func(t *testing.T) {
			f, anchor, ev := holdDelayAnchorFixture(t)
			lower := f.aud.seed(t, anchor.ID, CategoryRunDispatchHoldSet, f.clock().Add(-c.age), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			ev.anchorSeq = lower.Sequence + 1
			phase, due, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
			if err != nil || phase != "" || !due.Equal(f.clock().Add(c.due)) {
				t.Errorf("= %q, %v, %v; want nothing claimed, due %v from now", phase, due, err, c.due)
			}
			if p := holdDelayRowsByPhase(f, anchor.ID); len(p) != 0 || len(holdDelayEscalations(f)) != 0 {
				t.Errorf("a stale anchor wrote %v / sent %d, want nothing", p, len(holdDelayEscalations(f)))
			}
		})
	}
	t.Run("lower row read", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		f.s.cfg.AuditRepo = &holdSweepFailingList{f.aud}
		if _, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock()); err == nil {
			t.Error("a failed lower-row read did not fail the escalation")
		}
		if n := len(holdDelayEscalations(f)); n != 0 {
			t.Errorf("escalations = %d, want 0", n)
		}
	})
	for _, c := range []struct {
		name string
		p    dispatchHoldDelayPayload
	}{
		{"claim lost to a send", dispatchHoldDelayPayload{Phase: holdNoticePhaseSent, DelayKey: "campaign:c", Multiple: 1}},
		{"claim lost to a higher multiple's claim", dispatchHoldDelayPayload{Phase: holdNoticePhaseClaimed, DelayKey: "campaign:c", Multiple: 2, Attempt: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, anchor, ev := holdDelayAnchorFixture(t)
			holdDelayBeforeClaim = func(context.Context, uuid.UUID, string, int) { seedDelay(t, f, anchor.ID, c.p) }
			t.Cleanup(func() { holdDelayBeforeClaim = nil })
			phase, due, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
			if err != nil || phase != holdNoticePhaseClaimed || !due.Equal(f.clock().Add(holdNoticeClaimLease)) {
				t.Errorf("= %q, %v, %v; want the lost claim reported claimed", phase, due, err)
			}
			if n := len(holdDelayEscalations(f)); n != 0 {
				t.Errorf("a lost claim sent %d, want 0", n)
			}
		})
	}
}

// Spent claims record exhausted once (then read escalated); a failed
// exhausted append is returned.
func TestHoldDelay_AttemptsExhausted(t *testing.T) {
	ctx := context.Background()
	spend := func(t *testing.T, f *holdNoticeFixture, runID uuid.UUID) {
		for i := 1; i <= holdNoticeMaxAttempts; i++ {
			c := f.aud.seed(t, runID, CategoryRunDispatchHoldDelayEscalated, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
				dispatchHoldDelayPayload{Phase: holdNoticePhaseClaimed, DelayKey: "campaign:c", Multiple: 1, Attempt: i})
			f.aud.seed(t, runID, CategoryRunDispatchHoldDelayEscalated, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
				dispatchHoldDelayPayload{Phase: holdNoticePhaseFailed, DelayKey: "campaign:c", Multiple: 1, ClaimSequence: c.Sequence})
		}
	}
	f, anchor, ev := holdDelayAnchorFixture(t)
	spend(t, f, anchor.ID)
	phase, due, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
	if err != nil || phase != holdNoticePhaseExhausted || !due.IsZero() {
		t.Fatalf("= %q, %v, %v; want exhausted and settled", phase, due, err)
	}
	if phase, _, _ := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock()); phase != holdNoticePhaseSent {
		t.Errorf("after exhaustion phase = %q, want the escalated (settled) read", phase)
	}
	if p := holdDelayRowsByPhase(f, anchor.ID); p["exhausted/1"] != 1 || p["claimed/1"] != holdNoticeMaxAttempts {
		t.Errorf("delay rows = %v, want one exhausted row and no further claim", p)
	}
	if n := len(holdDelayEscalations(f)); n != 0 {
		t.Errorf("escalations = %d, want 0", n)
	}

	f2, anchor2, ev2 := holdDelayAnchorFixture(t)
	spend(t, f2, anchor2.ID)
	f2.fault(nil, func(int) bool { return true })
	if _, _, err := f2.s.escalateHoldDelayOnAnchor(ctx, anchor2, "campaign:c", 1, ev2, f2.clock()); !errors.Is(err, errHoldFault) {
		t.Errorf("err = %v, want the failed exhausted append", err)
	}
}

// A failed claim append sends nothing; a projection error counts as sent; a
// failed outcome append leaves the send standing and the lease deciding.
func TestHoldDelay_ClaimSendOutcomePaths(t *testing.T) {
	ctx := context.Background()
	t.Run("claim append", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		f.fault(nil, func(int) bool { return true })
		if _, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock()); !errors.Is(err, errHoldFault) {
			t.Errorf("err = %v, want the failed claim append", err)
		}
		if n := len(holdDelayEscalations(f)); n != 0 {
			t.Errorf("escalations = %d, want 0", n)
		}
	})
	t.Run("projection error", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		f.sender.projection = true
		phase, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
		if err != nil || phase != holdNoticePhaseSent {
			t.Fatalf("= %q, %v; want sent", phase, err)
		}
		var crewSeq int64
		for _, e := range f.aud.rows(anchor.ID, CategoryRunDispatchHoldDelayEscalated) {
			var p dispatchHoldDelayPayload
			_ = json.Unmarshal(e.Payload, &p)
			if p.Phase == holdNoticePhaseSent {
				crewSeq = p.CrewSequence
			}
		}
		if crewSeq != 1001 {
			t.Errorf("sent row crew sequence = %d, want the projection error's 1001", crewSeq)
		}
	})
	t.Run("outcome append", func(t *testing.T) {
		f, anchor, ev := holdDelayAnchorFixture(t)
		f.fault(nil, func(n int) bool { return n == 2 })
		phase, due, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
		if err != nil || phase != holdNoticePhaseClaimed || !due.Equal(f.clock().Add(holdNoticeClaimLease)) {
			t.Errorf("= %q, %v, %v; want claimed, due at the lease end", phase, due, err)
		}
		if n := len(holdDelayEscalations(f)); n != 1 {
			t.Errorf("escalations = %d, want the one send standing", n)
		}
	})
}

// The detached evaluation ignores an empty key, escalates on its own
// goroutine and logs a failure.
func TestHoldDelay_DetachedEvaluation(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
	f.s.evaluateWatchHoldDelayDetached(context.Background(), "", "")
	f.s.waitHoldNotices()
	if n := len(holdDelayEscalations(f)); n != 0 {
		t.Fatalf("an empty key escalated %d", n)
	}
	f.s.evaluateWatchHoldDelayDetached(context.Background(), "", "campaign:c")
	f.s.waitHoldNotices()
	if n := len(holdDelayEscalations(f)); n != 1 {
		t.Fatalf("detached escalations = %d, want 1", n)
	}
	f.s.cfg.AuditRepo = &holdSweepFailingList{f.aud}
	f.s.evaluateWatchHoldDelayDetached(context.Background(), "", "campaign:other")
	f.s.waitHoldNotices()
	if n := len(holdDelayEscalations(f)); n != 1 {
		t.Errorf("a failed detached evaluation sent: %d, want still 1", n)
	}
}

// #5714 concern 0a59b183, the escalation claim guard's own backoff case,
// ISOLATED: claim 4 at multiple 1 is in flight past its lease (the pre-claim
// read sees no outcome), and its FAILED outcome lands in the pre-claim
// window, 3 minutes into its 4-minute backoff. The guard must refuse claim 5:
// no escalation is sent and no fifth claim commits.
func TestHoldDelay_GuardHonoursBackoffOfLateFailedOutcome(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := f.newRun()
	holdDelaySeedEpisode(t, f, a.ID, "campaign:c", 60, f.clock().Add(-3*time.Hour), 70*time.Minute)
	seed := func(p dispatchHoldDelayPayload) *audit.Entry {
		p.DelayKey, p.Multiple = "campaign:c", 1
		return f.aud.seed(t, a.ID, CategoryRunDispatchHoldDelayEscalated, f.clock(), runDispatchHoldSystemActor, p)
	}
	var claim4 *audit.Entry
	for attempt := 1; attempt <= 4; attempt++ {
		c := seed(dispatchHoldDelayPayload{Phase: holdNoticePhaseClaimed, Attempt: attempt})
		if attempt < 4 {
			seed(dispatchHoldDelayPayload{Phase: holdNoticePhaseFailed, Attempt: attempt, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
			f.advance(holdNoticeRetryBackoff(attempt))
		}
		claim4 = c
	}
	f.advance(3 * time.Minute) // past the 2-minute lease, inside the 4-minute backoff
	holdDelayBeforeClaim = func(context.Context, uuid.UUID, string, int) {
		seed(dispatchHoldDelayPayload{Phase: holdNoticePhaseFailed, Attempt: 4, ClaimSequence: claim4.Sequence, ErrorClass: holdNoticeErrorClassSend})
	}
	t.Cleanup(func() { holdDelayBeforeClaim = nil })
	if _, err := f.s.evaluateWatchHoldDelay(context.Background(), "", "campaign:c"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Fatalf("escalations sent inside claim 4's backoff = %d, want 0", n)
	}
	if p := holdDelayRowsByPhase(f, a.ID); p["claimed/1"] != 4 || p["sent/1"] != 0 {
		t.Fatalf("delay rows = %v, want claim 5 refused (4 claims, none sent)", p)
	}
}

// --- ADR-151 D10 / #5769: the hold-delay escalation pages the captain ----------

// holdDelayFillingSender wraps the fake sender and fills the returned Row
// from the parsed document and params, as the real crewmessage.Mailbox does
// — including alongside a *ProjectionError (the real Send returns the filled
// row with it), so a page call moved ahead of the send-outcome switch would
// see a usable row on that arm.
type holdDelayFillingSender struct {
	inner *holdNoticeFakeSender
	now   func() time.Time
}

func (w *holdDelayFillingSender) Send(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
	row, err := w.inner.Send(ctx, p)
	var pe *crewmessage.ProjectionError
	switch {
	case errors.As(err, &pe):
		row = &crewmessage.Row{SentSequence: pe.Sequence}
	case err != nil:
		return nil, err
	}
	msg, perr := crewmessage.Parse(p.RawMessage)
	if perr != nil {
		return nil, perr
	}
	row.AccountID, row.Repository = p.AccountID, msg.Anchor.Repository
	row.MessageType, row.SenderRole, row.RecipientRole = msg.Type, msg.SenderRole, msg.RecipientRole
	row.ThreadRootSequence, row.State, row.SentAt = row.SentSequence, crewmessage.StateOpen, w.now()
	return row, err
}

// holdDelayGlobalRows returns the global-chain appends of category.
func holdDelayGlobalRows(f *holdNoticeFixture, category string) []audit.GlobalChainAppendParams {
	f.aud.auditFake.mu.Lock()
	defer f.aud.auditFake.mu.Unlock()
	var out []audit.GlobalChainAppendParams
	for _, p := range f.aud.globalAppended {
		if p.Category == category {
			out = append(out, p)
		}
	}
	return out
}

// TestHoldDelay_SentEscalationPagesCaptain: a committed hold-delay escalation
// goes through the same page hook as the HTTP send. With a sitting captain
// for (the anchor run's account, o/r) and a real Router -> PushChannel ->
// Dispatcher -> sink, it records ONE crew_escalation_page row (paged, citing
// the escalation's crew sequence) and delivers ONE run-less page to the
// captain. A failed send (no row: the success arm's nil-row guard) and a
// ProjectionError send (a filled row beside the error) page nothing.
func TestHoldDelay_SentEscalationPagesCaptain(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*holdNoticeFixture, *run.Run, holdDelayEvaluation, *gatedPushSink, *pushnotify.Dispatcher) {
		t.Helper()
		f, anchor, ev := holdDelayAnchorFixture(t)
		w := &holdDelayFillingSender{inner: f.sender, now: f.clock}
		holdNoticeMailbox = func(*Server) holdNoticeSender { return w }
		acct := uuid.MustParse(anchor.AccountID)
		f.s.watchCaptainRead = func(_ context.Context, a *uuid.UUID, repo string) (*captain.Record, error) {
			if a != nil && *a == acct && repo == "o/r" {
				return &captain.Record{Subject: "github:captain", IdentityVerified: true}, nil
			}
			return nil, nil
		}
		sink := &gatedPushSink{name: "webhook"}
		d := realPushRouter(t, f.s, f.aud, sink, pushnotify.Options{})
		return f, anchor, ev, sink, d
	}

	t.Run("sent", func(t *testing.T) {
		f, anchor, ev, sink, d := setup(t)
		phase, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock())
		if err != nil || phase != holdNoticePhaseSent {
			t.Fatalf("= %q, %v; want sent", phase, err)
		}
		waitDetachedPages(t, f.s)
		if err := d.Close(ctx); err != nil {
			t.Fatalf("drain: %v", err)
		}
		var crewSeq int64
		for _, e := range f.aud.rows(anchor.ID, CategoryRunDispatchHoldDelayEscalated) {
			var p dispatchHoldDelayPayload
			_ = json.Unmarshal(e.Payload, &p)
			if p.Phase == holdNoticePhaseSent {
				crewSeq = p.CrewSequence
			}
		}
		if crewSeq == 0 {
			t.Fatal("no sent outcome row carrying the crew sequence")
		}
		rows := holdDelayGlobalRows(f, CategoryCrewEscalationPage)
		if len(rows) != 1 {
			t.Fatalf("crew_escalation_page rows = %d; want 1", len(rows))
		}
		var p crewEscalationPagePayload
		if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.Outcome != "paged" || p.SourceSequence != crewSeq || p.CaptainSubject != "github:captain" || p.Repository != "o/r" {
			t.Fatalf("row = %+v; want paged at crew sequence %d", p, crewSeq)
		}
		if rows[0].AccountID == nil || rows[0].AccountID.String() != anchor.AccountID {
			t.Errorf("row account = %v; want the anchor run's account %s", rows[0].AccountID, anchor.AccountID)
		}
		evs := sink.delivered()
		if len(evs) != 1 || evs[0].RunID != "" || evs[0].Repo != "o/r" || evs[0].Captain != "github:captain" {
			t.Fatalf("deliveries = %+v; want exactly one run-less page to github:captain", evs)
		}
	})

	for _, c := range []struct {
		name string
		arm  func(*holdNoticeFixture)
	}{
		{"failed send", func(f *holdNoticeFixture) { f.sender.fail = 1 }},
		{"projection error send", func(f *holdNoticeFixture) { f.sender.projection = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, anchor, ev, sink, d := setup(t)
			c.arm(f)
			if _, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:c", 1, ev, f.clock()); err != nil {
				t.Fatalf("escalate: %v", err)
			}
			waitDetachedPages(t, f.s)
			if err := d.Close(ctx); err != nil {
				t.Fatalf("drain: %v", err)
			}
			if c.name == "projection error send" && len(holdDelayEscalations(f)) != 1 {
				t.Fatalf("the projection-error escalation was not committed (%d sends)", len(holdDelayEscalations(f)))
			}
			if rows := holdDelayGlobalRows(f, CategoryCrewEscalationPage); len(rows) != 0 {
				t.Errorf("crew_escalation_page rows = %d; want 0", len(rows))
			}
			if rows := holdDelayGlobalRows(f, issuecomment.CategoryPushNotificationSent); len(rows) != 0 {
				t.Errorf("push claim rows = %d; want 0", len(rows))
			}
			if evs := sink.delivered(); len(evs) != 0 {
				t.Errorf("deliveries = %+v; want none", evs)
			}
		})
	}
}

// holdDelayStallingAudit wraps the fixture's audit for the REAL PushChannel:
// its run-less push_notification_sent claim append blocks, as one waiting on
// the account's global-chain advisory lock does, until release is closed or
// the append's context is done (recorded in released).
type holdDelayStallingAudit struct {
	audit.Repository
	release  chan struct{}
	once     sync.Once
	entered  chan struct{}
	mu       sync.Mutex
	released []error
}

// releaseAll unblocks every stalled append; idempotent.
func (a *holdDelayStallingAudit) releaseAll() { a.once.Do(func() { close(a.release) }) }

func (a *holdDelayStallingAudit) AppendGlobalChained(ctx context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	if p.Category == issuecomment.CategoryPushNotificationSent {
		a.entered <- struct{}{}
		select {
		case <-ctx.Done():
			a.mu.Lock()
			a.released = append(a.released, ctx.Err())
			a.mu.Unlock()
			return nil, ctx.Err()
		case <-a.release:
		}
	}
	return a.Repository.AppendGlobalChained(ctx, p)
}

func (a *holdDelayStallingAudit) releasedBy() []error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]error(nil), a.released...)
}

// TestHoldDelay_StalledPageAppendDoesNotPinTheEvaluator (#5769 review): a
// committed hold-delay escalation whose page claim append is stalled on the
// real Router -> PushChannel never pins the evaluator, so the serial sweep's
// next delay key is evaluated and sent at once; and the stalled append is
// released within the page budget, its outcome still recorded.
//
// Counterfactuals: call the page inline instead of detached (the first
// subtest times out on delay key campaign:a: RED); drop the page budget, or
// detach PageRepository's appends from the deadline again (the second
// subtest's stalled append is never released: RED).
func TestHoldDelay_StalledPageAppendDoesNotPinTheEvaluator(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, budget time.Duration) (*holdNoticeFixture, *run.Run, holdDelayEvaluation, *holdDelayStallingAudit, *gatedPushSink, *pushnotify.Dispatcher) {
		t.Helper()
		shortenPageBudget(t, budget)
		f, anchor, ev := holdDelayAnchorFixture(t)
		w := &holdDelayFillingSender{inner: f.sender, now: f.clock}
		holdNoticeMailbox = func(*Server) holdNoticeSender { return w }
		f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
			return &captain.Record{Subject: "github:captain", IdentityVerified: true}, nil
		}
		stall := &holdDelayStallingAudit{Repository: f.aud, release: make(chan struct{}), entered: make(chan struct{}, 8)}
		// Registered after the fixture, so it runs BEFORE the fixture drains
		// its detached pages: a failing run never hangs on a stalled append.
		t.Cleanup(stall.releaseAll)
		sink := &gatedPushSink{name: "webhook"}
		d := realPushRouter(t, f.s, stall, sink, pushnotify.Options{})
		return f, anchor, ev, stall, sink, d
	}
	awaitEnteredN := func(t *testing.T, stall *holdDelayStallingAudit, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			select {
			case <-stall.entered:
			case <-time.After(pageWaitLimit):
				t.Fatalf("page claim append %d of %d never started", i+1, n)
			}
		}
	}

	t.Run("the evaluator and the next delay key proceed", func(t *testing.T) {
		f, anchor, ev, stall, sink, d := setup(t, time.Hour)
		for _, key := range []string{"campaign:a", "campaign:b"} {
			done := make(chan string, 1)
			go func() {
				phase, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, key, 1, ev, f.clock())
				done <- fmt.Sprintf("%s/%v", phase, err)
			}()
			select {
			case got := <-done:
				if got != holdNoticePhaseSent+"/<nil>" {
					t.Fatalf("delay key %s = %s; want sent", key, got)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("the stalled page claim append pinned the evaluator on delay key %s", key)
			}
		}
		awaitEnteredN(t, stall, 2)
		if n := len(holdDelayEscalations(f)); n != 2 {
			t.Fatalf("escalations sent = %d; want one per delay key", n)
		}
		if got := stall.releasedBy(); len(got) != 0 {
			t.Fatalf("stalled appends released by %v before the test released them", got)
		}
		stall.releaseAll()
		waitDetachedPages(t, f.s)
		if err := d.Close(ctx); err != nil {
			t.Fatalf("drain: %v", err)
		}
		rows := holdDelayGlobalRows(f, CategoryCrewEscalationPage)
		if len(rows) != 2 {
			t.Fatalf("crew_escalation_page rows = %d; want 2", len(rows))
		}
		for _, r := range rows {
			var p crewEscalationPagePayload
			if err := json.Unmarshal(r.Payload, &p); err != nil || p.Outcome != "paged" {
				t.Fatalf("row = %s (%v); want paged once released", r.Payload, err)
			}
		}
		if n := len(sink.delivered()); n != 2 {
			t.Fatalf("deliveries = %d; want 2", n)
		}
	})

	t.Run("the stalled append is released within the budget", func(t *testing.T) {
		f, anchor, ev, stall, sink, d := setup(t, 200*time.Millisecond)
		phase, _, err := f.s.escalateHoldDelayOnAnchor(ctx, anchor, "campaign:a", 1, ev, f.clock())
		if err != nil || phase != holdNoticePhaseSent {
			t.Fatalf("= %q, %v; want sent", phase, err)
		}
		awaitEnteredN(t, stall, 1)
		waitDetachedPages(t, f.s)
		if got := stall.releasedBy(); len(got) != 1 || !errors.Is(got[0], context.DeadlineExceeded) {
			t.Fatalf("stalled append released by %v; want exactly one context.DeadlineExceeded", got)
		}
		if err := d.Close(ctx); err != nil {
			t.Fatalf("drain: %v", err)
		}
		rows := holdDelayGlobalRows(f, CategoryCrewEscalationPage)
		if len(rows) != 1 {
			t.Fatalf("crew_escalation_page rows = %d; want 1", len(rows))
		}
		var p crewEscalationPagePayload
		if err := json.Unmarshal(rows[0].Payload, &p); err != nil || p.Outcome != "claim_failed" || p.Reason != "claim_append_failed" {
			t.Fatalf("row = %s (%v); want claim_failed / claim_append_failed", rows[0].Payload, err)
		}
		if n := len(sink.delivered()); n != 0 {
			t.Fatalf("deliveries = %d; want none (the claim never committed)", n)
		}
	})
}
