package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
)

// notice_obligation_test.go covers the shared notice-obligation model (#6184,
// slice A). Claim-path coverage (approval condition C6):
//
//   - STAMPED path (audit.GuardedStampAppender + audit.ObligationReader):
//     noticeStampAudit below, installed with useNoticeStampAudit. Used here by
//     TestNoticeClaim_Stamped*; the engine slices install it for their
//     AttemptsMonotonicUnderInterleaving cases.
//   - FALLBACK path (AppendChainedGuarded only): the plain holdNoticeAudit.
//     Used here by TestNoticeClaim_Fallback*, which shows the lost claim.

// noticeStampAudit is the stamp-capable, ObligationReader-capable fake: a
// holdNoticeAudit whose appendMu stands in for the run-row lock, plus a
// stamped guarded append and a bounded obligation read that records every
// query it answers.
type noticeStampAudit struct {
	*holdNoticeAudit
	rmu     sync.Mutex
	reads   []audit.ObligationQuery
	stamped int
}

// useNoticeStampAudit installs a noticeStampAudit over f's chain.
func useNoticeStampAudit(f *holdNoticeFixture) *noticeStampAudit {
	a := &noticeStampAudit{holdNoticeAudit: f.aud}
	f.s.cfg.AuditRepo = a
	return a
}

func (a *noticeStampAudit) AppendChainedGuardedStamped(ctx context.Context, p audit.ChainAppendParams, stamp audit.AppendStamp) (*audit.Entry, error) {
	if stamp == nil {
		return nil, audit.ErrNilAppendStamp
	}
	a.appendMu.Lock()
	defer a.appendMu.Unlock()
	raw, err := stamp(ctx, noticeStampReader{a: a, runID: p.RunID})
	if err != nil {
		return nil, err
	}
	p.Payload = raw
	a.rmu.Lock()
	a.stamped++
	a.rmu.Unlock()
	return a.add(p, nil), nil
}

// ReadObligationRows mirrors the store's SQL: run, category, the act floor,
// payload act_sequence (and recipient when set), newest Limit, ascending.
func (a *noticeStampAudit) ReadObligationRows(ctx context.Context, q audit.ObligationQuery) ([]*audit.Entry, error) {
	if err := audit.ValidateObligationQuery(q); err != nil {
		return nil, err
	}
	a.rmu.Lock()
	a.reads = append(a.reads, q)
	a.rmu.Unlock()
	all, _ := a.ListForRunByCategory(ctx, q.RunID, q.Category)
	var out []*audit.Entry
	for _, e := range all {
		var p map[string]any
		if e.Sequence <= q.ActSequence || json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if fmt.Sprint(p["act_sequence"]) != fmt.Sprint(q.ActSequence) {
			continue
		}
		if q.Recipient != "" && p["recipient"] != q.Recipient {
			continue
		}
		out = append(out, e)
	}
	if len(out) > q.Limit {
		// The window plus the newest row of each pinned phase, ascending.
		cut := len(out) - q.Limit
		pin := map[int]bool{}
		for _, phase := range q.PinPhases {
			for i := len(out) - 1; i >= 0; i-- {
				var p map[string]any
				if json.Unmarshal(out[i].Payload, &p) == nil && p["phase"] == phase {
					pin[i] = i < cut
					break
				}
			}
		}
		var kept []*audit.Entry
		for i, e := range out {
			if i >= cut || pin[i] {
				kept = append(kept, e)
			}
		}
		out = kept
	}
	return out, nil
}

// obligationReads returns the recorded obligation queries.
func (a *noticeStampAudit) obligationReads() []audit.ObligationQuery {
	a.rmu.Lock()
	defer a.rmu.Unlock()
	return append([]audit.ObligationQuery(nil), a.reads...)
}

// noticeStampReader is the stamp's locked reader, scoped to the locked run.
type noticeStampReader struct {
	a     *noticeStampAudit
	runID uuid.UUID
}

func (r noticeStampReader) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if runID != r.runID {
		return nil, audit.ErrGuardReaderRunScope
	}
	return r.a.ListForRunByCategory(ctx, runID, category)
}

func (r noticeStampReader) ReadObligationRows(ctx context.Context, q audit.ObligationQuery) ([]*audit.Entry, error) {
	if q.RunID != r.runID {
		return nil, audit.ErrGuardReaderRunScope
	}
	return r.a.ReadObligationRows(ctx, q)
}

// nrow builds a normalized row.
func nrow(seq int64, at time.Time, phase string, attempt int, claimSeq int64, class string) noticeRow {
	return noticeRow{Sequence: seq, At: at, Phase: phase, Attempt: attempt, ClaimSequence: claimSeq, ErrorClass: class}
}

var noticeT0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func TestNoticeRetryBackoff_Ladder(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute,
		30 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, w := range want {
		if got := noticeRetryBackoff(i + 1); got != w {
			t.Errorf("noticeRetryBackoff(%d) = %v, want %v", i+1, got, w)
		}
	}
	for _, n := range []int{-3, 0, 1, 64, 1 << 20} {
		if got := noticeRetryBackoff(n); got <= 0 || got > noticeRetryBackoffCap {
			t.Errorf("noticeRetryBackoff(%d) = %v, want in (0, cap]", n, got)
		}
	}
	// Attempts 1-4 are unchanged from #5714's ladder.
	for n := 1; n <= 4; n++ {
		if noticeRetryBackoff(n) != holdNoticeRetryBackoff(n) {
			t.Errorf("attempt %d: %v differs from the shipped %v", n, noticeRetryBackoff(n), holdNoticeRetryBackoff(n))
		}
	}
}

func TestFoldNotice_Table(t *testing.T) {
	t0 := noticeT0
	lease := holdNoticeClaimLease
	cases := []struct {
		name  string
		rows  []noticeRow
		check func(t *testing.T, st noticeState)
	}{
		{"empty", nil, func(t *testing.T, st noticeState) {
			if !st.owed() || st.claims != 0 || !st.retryAt.IsZero() {
				t.Errorf("st = %+v, want owed, unclaimed", st)
			}
		}},
		{"sent", []noticeRow{nrow(10, t0, "claimed", 1, 0, ""), {Sequence: 11, At: t0, Phase: "sent", Attempt: 1, ClaimSequence: 10, CrewSequence: 77}},
			func(t *testing.T, st noticeState) {
				if !st.sent || st.crewSequence != 77 || st.owed() || !st.pendingClaimAt.IsZero() {
					t.Errorf("st = %+v, want sent crew 77", st)
				}
			}},
		{"refused", []noticeRow{nrow(10, t0, "claimed", 1, 0, ""), nrow(11, t0, noticePhaseRefused, 1, 10, holdNoticeErrorClassInvalid)},
			func(t *testing.T, st noticeState) {
				if !st.refused || st.refusedClass != holdNoticeErrorClassInvalid || st.owed() {
					t.Errorf("st = %+v, want refused message_invalid", st)
				}
			}},
		{"failed->retryAt", []noticeRow{nrow(10, t0, "claimed", 3, 0, ""), nrow(11, t0.Add(5*time.Second), "failed", 3, 10, "send_failed")},
			func(t *testing.T, st noticeState) {
				if !st.owed() || !st.failed || st.claims != 3 || !st.retryAt.Equal(t0.Add(2*time.Minute)) || st.lastErrorClass != "send_failed" {
					t.Errorf("st = %+v, want owed, retryAt t0+2m", st)
				}
			}},
		{"failed row retry_at wins when its claim is outside the window", []noticeRow{{Sequence: 11, At: t0, Phase: "failed", Attempt: 5, ClaimSequence: 3, ErrorClass: "send_failed", RetryAt: t0.Add(8 * time.Minute)}},
			func(t *testing.T, st noticeState) {
				if st.claims != 5 || !st.retryAt.Equal(t0.Add(8*time.Minute)) {
					t.Errorf("st = %+v, want claims 5, retryAt t0+8m", st)
				}
			}},
		{"outcome-less early attempt -> lease", []noticeRow{nrow(10, t0, "claimed", 1, 0, "")},
			func(t *testing.T, st noticeState) {
				if !st.pendingClaimAt.Equal(t0) || !st.retryAt.Equal(t0.Add(lease)) {
					t.Errorf("st = %+v, want pending t0, retryAt t0+lease", st)
				}
			}},
		{"outcome-less late attempt -> backoff", []noticeRow{nrow(10, t0, "claimed", 7, 0, "")},
			func(t *testing.T, st noticeState) {
				if !st.retryAt.Equal(t0.Add(30 * time.Minute)) {
					t.Errorf("st = %+v, want retryAt t0+30m (max(lease, backoff(7)))", st)
				}
			}},
		{"legacy send_failed -> owed+legacy", legacyRows(t0, "send_failed"),
			func(t *testing.T, st noticeState) {
				if !st.legacy || !st.owed() || st.claims != 5 {
					t.Errorf("st = %+v, want legacy owed with 5 claims", st)
				}
			}},
		{"legacy message_invalid -> refused", legacyRows(t0, holdNoticeErrorClassInvalid),
			func(t *testing.T, st noticeState) {
				if !st.legacy || !st.refused || st.refusedClass != holdNoticeErrorClassInvalid {
					t.Errorf("st = %+v, want legacy refused", st)
				}
			}},
		{"9 claims read newest-K -> claims 9", func() []noticeRow {
			var rs []noticeRow
			for a := 6; a <= 9; a++ {
				c := int64(100 + 2*a)
				rs = append(rs, nrow(c, t0, "claimed", a, 0, ""), nrow(c+1, t0, "failed", a, c, "send_failed"))
			}
			return rs
		}(), func(t *testing.T, st noticeState) {
			if st.claims != 9 {
				t.Errorf("claims = %d, want 9", st.claims)
			}
		}},
		{"attempt-less claims count ordinally", []noticeRow{nrow(10, t0, "claimed", 0, 0, ""), nrow(11, t0, "failed", 0, 10, "send_failed"), nrow(12, t0, "claimed", 0, 0, "")},
			func(t *testing.T, st noticeState) {
				if st.claims != 2 {
					t.Errorf("claims = %d, want 2", st.claims)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.check(t, foldNotice(tc.rows)) })
	}
}

// legacyRows is a pre-#6184 exhausted obligation: 5 claims, 5 failed of
// class, then exhausted.
func legacyRows(t0 time.Time, class string) []noticeRow {
	var rs []noticeRow
	seq := int64(10)
	for a := 1; a <= 5; a++ {
		rs = append(rs, nrow(seq, t0, "claimed", a, 0, ""), nrow(seq+1, t0, "failed", a, seq, class))
		seq += 2
	}
	return append(rs, nrow(seq, t0, holdNoticePhaseExhausted, 5, 0, ""))
}

// TestFoldNotice_LegacyIndependentOfReadWindow decides approval condition C2
// at the model: a reopened legacy obligation with 17 later claim/failure
// pairs folds the SAME (owed, claims 22) whether the 32-row window still
// holds its exhausted row or not, and a legacy message_invalid obligation is
// refused in both reads.
func TestFoldNotice_LegacyIndependentOfReadWindow(t *testing.T) {
	act := int64(5)
	for _, tc := range []struct {
		class     string
		reopened  int
		wantOwed  bool
		wantClaim int
	}{
		{"send_failed", 17, true, 22},
		{holdNoticeErrorClassInvalid, 0, false, 5},
	} {
		t.Run(tc.class, func(t *testing.T) {
			var entries []*audit.Entry
			seq := act
			add := func(p map[string]any) int64 {
				seq++
				p["act_sequence"] = act
				raw, _ := json.Marshal(p)
				entries = append(entries, &audit.Entry{Sequence: seq, Timestamp: noticeT0, Category: CategoryWatchActNotice, Payload: raw})
				return seq
			}
			for a := 1; a <= 5; a++ {
				c := add(map[string]any{"phase": "claimed", "attempt": a})
				add(map[string]any{"phase": "failed", "attempt": a, "claim_sequence": c, "error_class": tc.class})
			}
			add(map[string]any{"phase": "exhausted", "attempt": 5})
			for a := 6; a < 6+tc.reopened; a++ {
				c := add(map[string]any{"phase": "claimed", "attempt": a})
				add(map[string]any{"phase": "failed", "attempt": a, "claim_sequence": c, "error_class": "send_failed"})
			}
			full := foldNotice(noticeRowsOf(entries, CategoryWatchActNotice, act, ""))
			windowed, err := noticeObligationRows(context.Background(), staticChainReader(entries),
				audit.ObligationQuery{RunID: uuid.New(), Category: CategoryWatchActNotice, ActSequence: act, Limit: noticeObligationReadLimit})
			if err != nil {
				t.Fatal(err)
			}
			win := foldNotice(noticeRowsOf(windowed, CategoryWatchActNotice, act, ""))
			if tc.reopened > 0 && win.legacy {
				t.Fatalf("fixture: the 32-row window still holds the exhausted row (%d rows of %d)", len(windowed), len(entries))
			}
			for name, st := range map[string]noticeState{"full": full, "window": win} {
				if st.owed() != tc.wantOwed || st.claims != tc.wantClaim {
					t.Errorf("%s read: owed=%v claims=%d, want owed=%v claims=%d (%+v)", name, st.owed(), st.claims, tc.wantOwed, tc.wantClaim, st)
				}
			}
		})
	}
}

// c2Row is one row of a C2 window-independence history: phase, its error
// class, and whether it answers the previous claim.
type c2Row struct {
	phase, class string
	answers      bool
}

// c2Histories are the #6184 D74 item i histories (approval condition C2):
//
//	(a) a message_invalid failure, then exhausted (an older replica's marker),
//	    then 33 outcome-less claims: refused.
//	(b) exhausted older than the newest 32 rows, the newest failed outcome
//	    message_invalid: refused.
//	(c) the same as (b) with send_failed: owed.
//
// Each is longer than the 32-row window, so only the pinned rows carry the
// exhausted marker and (in (a)) the newest failed row into a bounded read.
var c2Histories = []struct {
	name     string
	rows     []c2Row
	refused  bool
	hideBoth bool // the window holds neither the exhausted nor the failed row
}{
	{"(a) message_invalid, exhausted, 33 outcome-less claims", func() []c2Row {
		rs := []c2Row{{phase: holdNoticePhaseClaimed}, {phase: holdNoticePhaseFailed, class: holdNoticeErrorClassInvalid, answers: true},
			{phase: holdNoticePhaseExhausted}}
		for range 33 {
			rs = append(rs, c2Row{phase: holdNoticePhaseClaimed})
		}
		return rs
	}(), true, true},
	{"(b) exhausted outside the window, newest failed message_invalid", c2Tail(holdNoticeErrorClassInvalid), true, false},
	{"(c) exhausted outside the window, newest failed send_failed", c2Tail(holdNoticeErrorClassSend), false, false},
}

// c2Tail: 5 send_failed pairs, exhausted, 16 send_failed pairs, then one pair
// failed with class (34 rows after the marker).
func c2Tail(class string) []c2Row {
	pair := func(c string) []c2Row {
		return []c2Row{{phase: holdNoticePhaseClaimed}, {phase: holdNoticePhaseFailed, class: c, answers: true}}
	}
	var rs []c2Row
	for range 5 {
		rs = append(rs, pair(holdNoticeErrorClassSend)...)
	}
	rs = append(rs, c2Row{phase: holdNoticePhaseExhausted})
	for range 16 {
		rs = append(rs, pair(holdNoticeErrorClassSend)...)
	}
	return append(rs, pair(class)...)
}

// c2Payloads renders a history as payload maps (attempts numbered in claim
// order, each outcome naming the claim it answers) and calls add for each.
func c2Payloads(rows []c2Row, add func(p map[string]any) int64) {
	attempt, lastClaim := 0, int64(0)
	for _, r := range rows {
		p := map[string]any{"phase": r.phase}
		switch r.phase {
		case holdNoticePhaseClaimed:
			attempt++
			p["attempt"] = attempt
		case holdNoticePhaseExhausted:
			p["attempt"] = attempt
		default:
			p["attempt"], p["claim_sequence"], p["error_class"] = attempt, lastClaim, r.class
		}
		seq := add(p)
		if r.phase == holdNoticePhaseClaimed {
			lastClaim = seq
		}
	}
}

// TestFoldNotice_PinnedReadFoldsLikeFull decides D74 item i at the model: each
// C2 history folds the SAME on the full read and on the bounded read (the Go
// fallback filter here; the store SQL in audit's
// TestReadObligationRows_PinsNewestPhaseRows), and the bounded window alone
// holds no exhausted row. Counterfactual: drop the pin (PinPhases nil, or the
// fallback's pinned rows) -> (a) and (b) fold owed on the bounded read: RED.
func TestFoldNotice_PinnedReadFoldsLikeFull(t *testing.T) {
	act := int64(5)
	for _, h := range c2Histories {
		t.Run(h.name, func(t *testing.T) {
			var entries []*audit.Entry
			seq := act
			c2Payloads(h.rows, func(p map[string]any) int64 {
				seq++
				p["act_sequence"] = act
				raw, _ := json.Marshal(p)
				entries = append(entries, &audit.Entry{Sequence: seq, Timestamp: noticeT0.Add(-3 * time.Hour), Category: CategoryWatchActNotice, Payload: raw})
				return seq
			})
			q := watchActNoticeQuery(uuid.New(), act)
			full := foldNotice(noticeRowsOf(entries, CategoryWatchActNotice, act, ""))
			bare := q
			bare.PinPhases = nil
			window, err := noticeObligationRows(context.Background(), staticChainReader(entries), bare)
			if err != nil {
				t.Fatal(err)
			}
			if w := foldNotice(noticeRowsOf(window, CategoryWatchActNotice, act, "")); w.legacy || (h.hideBoth && w.failed) {
				t.Fatalf("fixture: the bare 32-row window still holds the pinned rows (%+v)", w)
			}
			pinned, err := noticeObligationRows(context.Background(), staticChainReader(entries), q)
			if err != nil {
				t.Fatal(err)
			}
			if len(pinned) > noticeObligationReadLimit+len(noticePinPhases) {
				t.Fatalf("bounded read returned %d rows, want at most %d", len(pinned), noticeObligationReadLimit+len(noticePinPhases))
			}
			bounded := foldNotice(noticeRowsOf(pinned, CategoryWatchActNotice, act, ""))
			for name, st := range map[string]noticeState{"full": full, "bounded": bounded} {
				if st.refused != h.refused || st.owed() == h.refused {
					t.Errorf("%s read: refused=%v, want %v (%+v)", name, st.refused, h.refused, st)
				}
			}
			if full.claims != bounded.claims || full.legacy != bounded.legacy || full.lastErrorClass != bounded.lastErrorClass {
				t.Errorf("full %+v and bounded %+v folds differ", full, bounded)
			}
		})
	}
}

// staticChainReader serves fixed rows (no ObligationReader: the Go filter).
type staticChainReader []*audit.Entry

func (r staticChainReader) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	var out []*audit.Entry
	for _, e := range r {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

func TestNoticeClaimAdmits(t *testing.T) {
	now := noticeT0
	cases := []struct {
		name string
		st   noticeState
		lost bool
	}{
		{"fresh", noticeState{}, false},
		{"sent", noticeState{sent: true}, true},
		{"refused", noticeState{refused: true}, true},
		{"inside backoff", noticeState{claims: 2, retryAt: now.Add(time.Second)}, true},
		{"backoff over", noticeState{claims: 2, retryAt: now}, false},
		// No count clause: a long-retried obligation is still admitted.
		{"many claims", noticeState{claims: 400, retryAt: now.Add(-time.Second)}, false},
	}
	for _, tc := range cases {
		err := noticeClaimAdmits(tc.st, now)
		if lost := errors.Is(err, errNoticeClaimLost); lost != tc.lost {
			t.Errorf("%s: err = %v, want lost=%v", tc.name, err, tc.lost)
		}
	}
	if !noticeErrorTerminal(holdNoticeErrorClassInvalid) || noticeErrorTerminal(holdNoticeErrorClassSend) || noticeErrorTerminal(noticeErrorClassLeaseShort) {
		t.Error("noticeErrorTerminal must be true for message_invalid only")
	}
}

// deadlineSender records each send's context deadline, mapped back onto the
// fixture's clock: clock-at-send + time remaining on the wall clock.
type deadlineSender struct {
	inner holdNoticeSender
	clock func() time.Time
	ends  []time.Time
}

func (d *deadlineSender) Send(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
	dl, ok := ctx.Deadline()
	if !ok {
		return nil, errors.New("send context carries no deadline")
	}
	d.ends = append(d.ends, d.clock().Add(time.Until(dl)))
	return d.inner.Send(ctx, p)
}

// TestNoticeSendDeadline_AbsoluteAcrossPause decides D74 item ii on both
// engines: noticeAfterSendDeadline pauses 60 s (on the fixture clock) after
// the send deadline is fixed and before the send's context exists, and the
// send context still ends no later than stamp + lease - noticeSendMargin.
// Counterfactual: context.WithTimeout(ctx, budget) from the duration computed
// before the pause -> the send ends at stamp + 150 s: RED.
func TestNoticeSendDeadline_AbsoluteAcrossPause(t *testing.T) {
	const pause = 60 * time.Second
	const slack = time.Second // wall time the test itself takes
	t.Run("hold", func(t *testing.T) {
		f := newHoldNoticeFixture(t)
		r := f.newRun()
		set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
		stamp := f.clock()
		prev := noticeAfterSendDeadline
		noticeAfterSendDeadline = func(context.Context, string) { f.advance(pause) }
		t.Cleanup(func() { noticeAfterSendDeadline = prev })
		ds := &deadlineSender{inner: f.sender, clock: f.clock}
		d := f.s.deliverHoldNotice(context.Background(), ds, r, holdNoticeObligations([]*audit.Entry{set}, nil, nil)[0])
		if d.Phase != holdNoticePhaseSent || len(ds.ends) != 1 {
			t.Fatalf("delivery %+v, sends %d: want one send", d, len(ds.ends))
		}
		if limit := noticeSendDeadline(stamp); ds.ends[0].After(limit.Add(slack)) {
			t.Fatalf("send context ends at stamp+%v, past stamp+lease-margin (%v)", ds.ends[0].Sub(stamp), limit.Sub(stamp))
		}
	})
	t.Run("watch", func(t *testing.T) {
		w := newWatchActFixture(t)
		r := w.newRun()
		act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r.ID, w.clock(), "r", []uuid.UUID{r.ID})
		stamp := w.clock()
		prev := noticeAfterSendDeadline
		noticeAfterSendDeadline = func(context.Context, string) { w.advance(pause) }
		t.Cleanup(func() { noticeAfterSendDeadline = prev })
		var ends []time.Time
		w.setSend(func(ctx context.Context, p crewmessage.SendParams) (int64, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				return 0, errors.New("send context carries no deadline")
			}
			ends = append(ends, w.clock().Add(time.Until(dl)))
			return w.fakeSend(ctx, p)
		})
		rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if err != nil || len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != holdNoticePhaseSent || len(ends) != 1 {
			t.Fatalf("rep %+v err %v sends %d: want one send", rep, err, len(ends))
		}
		if limit := noticeSendDeadline(stamp); ends[0].After(limit.Add(slack)) {
			t.Fatalf("send context ends at stamp+%v, past stamp+lease-margin (%v)", ends[0].Sub(stamp), limit.Sub(stamp))
		}
	})
}

// noticeLeaseShortRows counts entries' failed rows of error class lease_short.
func noticeLeaseShortRows(entries []*audit.Entry) int {
	n := 0
	for _, e := range entries {
		var p noticeRowPayload
		if json.Unmarshal(e.Payload, &p) == nil && p.Phase == holdNoticePhaseFailed && p.ErrorClass == noticeErrorClassLeaseShort {
			n++
		}
	}
	return n
}

// TestNoticeSendWindow_RecheckedAtSend decides D74 pass 2 item 3 (concern
// f6320c02) on both engines: the claim leaves 90 s of send window (its stamp
// is now), so the first check passes; noticeAfterSendDeadline then pauses
// 85 s, leaving 5 s, under noticeMinSendWindow. The window is checked again
// immediately before the mailbox call: zero mailbox calls, and the outcome is
// a failed lease_short row with its retry_at. Without the control the mailbox
// is called with about 5 s left. Counterfactual: drop the second check in
// sendHoldNotice / sendWatchActNotice -> one mailbox call: RED.
func TestNoticeSendWindow_RecheckedAtSend(t *testing.T) {
	const pause = 85 * time.Second
	t.Run("hold", func(t *testing.T) {
		f := newHoldNoticeFixture(t)
		r := f.newRun()
		set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
		stamp := f.clock()
		if budget, ok := noticeSendBudget(stamp, stamp); !ok || budget != 90*time.Second {
			t.Fatalf("initial budget %v ok=%v, want 90 s", budget, ok)
		}
		prev := noticeAfterSendDeadline
		noticeAfterSendDeadline = func(context.Context, string) { f.advance(pause) }
		t.Cleanup(func() { noticeAfterSendDeadline = prev })
		ds := &deadlineSender{inner: f.sender, clock: f.clock}
		d := f.s.deliverHoldNotice(context.Background(), ds, r, holdNoticeObligations([]*audit.Entry{set}, nil, nil)[0])
		if len(ds.ends) != 0 {
			t.Fatalf("mailbox called %d times with %v of window left, want 0", len(ds.ends), noticeSendDeadline(stamp).Sub(f.clock()))
		}
		if !d.Won || !d.LeaseShort || d.Phase != holdNoticePhaseFailed || !d.Due.Equal(stamp.Add(noticeRetryBackoff(1))) {
			t.Fatalf("delivery %+v, want a won claim recorded lease_short, due stamp + backoff(1)", d)
		}
		if n := noticeLeaseShortRows(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); n != 1 {
			t.Fatalf("lease_short rows = %d, want 1", n)
		}
	})
	t.Run("watch", func(t *testing.T) {
		w := newWatchActFixture(t)
		r := w.newRun()
		act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r.ID, w.clock(), "r", []uuid.UUID{r.ID})
		prev := noticeAfterSendDeadline
		noticeAfterSendDeadline = func(context.Context, string) { w.advance(pause) }
		t.Cleanup(func() { noticeAfterSendDeadline = prev })
		calls := 0
		w.setSend(func(ctx context.Context, p crewmessage.SendParams) (int64, error) {
			calls++
			return w.fakeSend(ctx, p)
		})
		rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if err != nil || len(rep.Deliveries) != 1 {
			t.Fatalf("rep %+v err %v, want one delivery", rep, err)
		}
		if calls != 0 {
			t.Fatalf("mailbox called %d times, want 0", calls)
		}
		if d := rep.Deliveries[0]; !d.Won || !d.LeaseShort || d.Phase != holdNoticePhaseFailed {
			t.Fatalf("delivery %+v, want a won claim recorded lease_short", d)
		}
		if n := noticeLeaseShortRows(w.aud.rows(r.ID, CategoryWatchActNotice)); n != 1 {
			t.Fatalf("lease_short rows = %d, want 1", n)
		}
	})
}

func TestNoticeSendBudgetAndOutcomeDeadline(t *testing.T) {
	stamp := noticeT0
	for _, tc := range []struct {
		wait time.Duration
		want time.Duration
		ok   bool
	}{
		{0, 90 * time.Second, true},
		{70 * time.Second, 20 * time.Second, true},
		{80 * time.Second, 10 * time.Second, true},
		{81 * time.Second, 9 * time.Second, false},
		{100 * time.Second, -10 * time.Second, false},
	} {
		got, ok := noticeSendBudget(stamp, stamp.Add(tc.wait))
		if got != tc.want || ok != tc.ok {
			t.Errorf("wait %v: budget %v ok=%v, want %v ok=%v", tc.wait, got, ok, tc.want, tc.ok)
		}
	}
	if d := noticeOutcomeDeadline(stamp, stamp); !d.Equal(stamp.Add(noticeOutcomeTimeout)) {
		t.Errorf("early outcome deadline %v, want now+30s", d)
	}
	if d := noticeOutcomeDeadline(stamp, stamp.Add(100*time.Second)); !d.Equal(stamp.Add(holdNoticeClaimLease)) {
		t.Errorf("late outcome deadline %v, want stamp+lease", d)
	}
	// The outcome context is detached from the caller's cancel and carries
	// the derived deadline.
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	octx, ocancel := noticeOutcomeContext(parent, stamp, stamp.Add(100*time.Second))
	defer ocancel()
	dl, ok := octx.Deadline()
	if !ok || time.Until(dl) > 21*time.Second || time.Until(dl) < 15*time.Second {
		t.Errorf("outcome deadline ok=%v in %v, want ~20s", ok, time.Until(dl))
	}
	if octx.Err() != nil {
		t.Errorf("outcome context inherited the parent's cancel: %v", octx.Err())
	}
	if noticeClaimTimeout != 30*time.Second || noticeMinSendWindow != 10*time.Second || noticeObligationReadLimit != 32 {
		t.Error("model constants drifted from the approved plan")
	}
}

func TestNoticeKeysStableAndInDetail(t *testing.T) {
	run := uuid.MustParse("00000000-0000-0000-0000-0000000000aa")
	if got := watchActNoticeKey(42, run); got != "watch_act_notice:42:"+run.String() {
		t.Errorf("watch key %q", got)
	}
	if got := holdNoticeKey(run, 42, "operator"); got != "run_dispatch_hold_notice:"+run.String()+":42:operator" {
		t.Errorf("hold key %q", got)
	}
	if got := noticeDetailWithKey("actor: a\nreason: r", "k:1"); got != "actor: a\nreason: r\ndedupe_key: k:1" {
		t.Errorf("detail %q", got)
	}
}

func cands(class noticeClass, n int, order0 int64, due time.Time) []noticeCandidate[int] {
	out := make([]noticeCandidate[int], n)
	for i := range out {
		out[i] = noticeCandidate[int]{Class: class, Order: order0 + int64(i), Due: due, Item: int(order0) + i}
	}
	return out
}

func countClass(s []noticeCandidate[int], c noticeClass) int {
	n := 0
	for _, x := range s {
		if x.Class == c {
			n++
		}
	}
	return n
}

func TestScheduleNotices_SharesSpillOrderCap(t *testing.T) {
	now := noticeT0
	for _, tc := range []struct {
		name         string
		f, r         int
		wantF, wantR int
	}{
		{"both full", 300, 300, 100, 100},
		{"fresh spill", 30, 300, 30, 170},
		{"retry spill", 300, 20, 180, 20},
		{"both small", 5, 7, 5, 7},
		{"hold tick 1: 251 fresh", 251, 0, 200, 0},
		{"hold tick 2: 51 fresh, 200 retry", 51, 200, 51, 149},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := append(cands(noticeClassRetry, tc.r, 1, now), cands(noticeClassFresh, tc.f, 10000, now)...)
			out := scheduleNotices(in)
			if len(out) > noticeTickBudget {
				t.Fatalf("%d scheduled, cap %d", len(out), noticeTickBudget)
			}
			if gf, gr := countClass(out, noticeClassFresh), countClass(out, noticeClassRetry); gf != tc.wantF || gr != tc.wantR {
				t.Errorf("fresh %d retry %d, want %d %d", gf, gr, tc.wantF, tc.wantR)
			}
		})
	}
	// Order: fresh by Order, retries by Due then Order, interleaved fresh
	// first. 250 low-Order retries cannot crowd out a fresh candidate.
	in := []noticeCandidate[int]{
		{Class: noticeClassRetry, Order: 1, Due: now.Add(2 * time.Second), Item: 1},
		{Class: noticeClassRetry, Order: 9, Due: now, Item: 2},
		{Class: noticeClassFresh, Order: 50, Item: 3},
		{Class: noticeClassFresh, Order: 40, Item: 4},
		{Class: noticeClassRetry, Order: 3, Due: now.Add(2 * time.Second), Item: 5},
	}
	var got []int
	for _, c := range scheduleNotices(in) {
		got = append(got, c.Item)
	}
	if fmt.Sprint(got) != "[4 2 3 1 5]" {
		t.Errorf("schedule order %v, want [4 2 3 1 5]", got)
	}
	starve := append(cands(noticeClassRetry, 250, 1, now), noticeCandidate[int]{Class: noticeClassFresh, Order: 999999, Item: -1})
	found := false
	for _, c := range scheduleNotices(starve) {
		found = found || c.Item == -1
	}
	if !found {
		t.Error("250 lower-Order retries crowded the fresh candidate out of the tick")
	}
	// Retries are not starved by fresh traffic: >=200 fresh plus one retry.
	flood := append(cands(noticeClassFresh, 400, 1, now), noticeCandidate[int]{Class: noticeClassRetry, Order: 999999, Due: now, Item: -2})
	found = false
	for _, c := range scheduleNotices(flood) {
		found = found || c.Item == -2
	}
	if !found {
		t.Error("400 fresh candidates crowded the due retry out of the tick")
	}
}

func TestNoticeTick_FirstAttemptPerClassAndWallBudget(t *testing.T) {
	now := noticeT0
	clock := func() time.Time { return now }
	// Discovery time before the tick is created does not count.
	now = now.Add(100 * time.Second)
	tick := newNoticeTick(clock)
	sched := append(cands(noticeClassFresh, 3, 1, now), cands(noticeClassRetry, 3, 100, now)...)
	attempted, deferred := runNoticeSchedule(tick, scheduleNotices(sched), func(noticeCandidate[int]) {})
	if attempted != 6 || deferred != 0 || tick.Attempts() != 6 {
		t.Errorf("open tick: attempted %d deferred %d (tick %d), want 6/0", attempted, deferred, tick.Attempts())
	}
	// 46 s into execute: exactly one fresh and one retry attempt start.
	tick = newNoticeTick(clock)
	now = now.Add(46 * time.Second)
	var classes []noticeClass
	attempted, deferred = runNoticeSchedule(tick, scheduleNotices(sched), func(c noticeCandidate[int]) { classes = append(classes, c.Class) })
	if attempted != 2 || deferred != 4 || fmt.Sprint(classes) != fmt.Sprint([]noticeClass{noticeClassFresh, noticeClassRetry}) {
		t.Errorf("closed tick: attempted %d deferred %d classes %v, want one of each", attempted, deferred, classes)
	}
	if !(*noticeTick)(nil).open(noticeClassFresh) || (*noticeTick)(nil).Attempts() != 0 {
		t.Error("a nil tick (inline path) must be open and count nothing")
	}
}

func TestNoticeParkCache_LadderPruneEvictAndOneLinePerPark(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := context.Background()
	c := newNoticeParkCache()
	now := noticeT0
	cause := errors.New("append outage")
	var dues []time.Duration
	for i := 0; i < 8; i++ {
		dues = append(dues, c.parkFailure(ctx, logger, "k1", noticeParkClaimAppendFailed, now, cause).Sub(now))
	}
	if fmt.Sprint(dues) != fmt.Sprint([]time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute}) {
		t.Errorf("park ladder %v", dues)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 8 {
		t.Fatalf("%d log lines for 8 parks, want 8:\n%s", len(lines), buf.String())
	}
	for _, l := range lines {
		if !strings.Contains(l, "level=WARN") || !strings.Contains(l, "dedupe_key=k1") {
			t.Errorf("park line not at WARN for its key: %s", l)
		}
	}
	buf.Reset()
	c.parkFailure(ctx, logger, "k2", noticeParkRecipientMissing, now, nil)
	c.parkUntil(ctx, logger, "k3", noticeParkLeaseShort, now.Add(3*time.Minute), nil)
	c.deferUntil("k4", now.Add(time.Minute))
	lines = strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[1], "level=WARN") {
		t.Errorf("missing recipient must log one ERROR, lease_short one WARN, a deferral nothing:\n%s", buf.String())
	}
	if !c.waiting("k3", now.Add(2*time.Minute)) || c.waiting("k3", now.Add(3*time.Minute)) || !c.waiting("k4", now) {
		t.Error("waiting must hold until due, inclusive of a durable deferral")
	}
	if e, _ := c.lookup("k4"); e.failures != 0 {
		t.Errorf("a deferral counted %d failures", e.failures)
	}
	c.evict("k1")
	if _, ok := c.lookup("k1"); ok || c.size() != 3 {
		t.Errorf("evict left k1 or size %d", c.size())
	}
	if n := c.prune(func(k string) bool { return k == "k2" }); n != 2 || c.size() != 1 {
		t.Errorf("prune dropped %d, size %d; want 2 dropped, 1 left", n, c.size())
	}
}

func TestNoticeCandidateClass(t *testing.T) {
	now := noticeT0
	c := newNoticeParkCache()
	if cl, _, ready := noticeCandidateClass(noticeState{}, c, "k", now); cl != noticeClassFresh || !ready {
		t.Error("never claimed, unparked: fresh")
	}
	if cl, due, ready := noticeCandidateClass(noticeState{claims: 1, retryAt: now.Add(time.Minute)}, c, "k", now); cl != noticeClassRetry || ready || !due.Equal(now.Add(time.Minute)) {
		t.Error("claimed inside backoff: a retry, not ready")
	}
	c.parkFailure(context.Background(), nil, "k", noticeParkClaimAppendFailed, now, nil)
	if cl, _, ready := noticeCandidateClass(noticeState{}, c, "k", now); cl != noticeClassRetry || ready {
		t.Error("a parked never-claimed key is a retry, never fresh, and waits for its due")
	}
	if _, _, ready := noticeCandidateClass(noticeState{}, c, "k", now.Add(30*time.Second)); !ready {
		t.Error("a parked key is ready once due")
	}
}

func TestNoticeObligationRows_FallbackFilterAndValidation(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	ctx := context.Background()
	act := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, noticeT0, "watch/o/r", map[string]any{"action": "set"})
	// A row below the floor naming the act (impossible in production) and
	// another act's and another recipient's rows must all be filtered out.
	for i := 0; i < 40; i++ {
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, noticeT0, runDispatchHoldSystemActor,
			map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "operator", "attempt": i + 1})
	}
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, noticeT0, runDispatchHoldSystemActor,
		map[string]any{"phase": "claimed", "act_sequence": act.Sequence + 1, "recipient": "operator", "attempt": 1})
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, noticeT0, runDispatchHoldSystemActor,
		map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "watch", "attempt": 1})
	q := audit.ObligationQuery{RunID: r.ID, Category: CategoryRunDispatchHoldNotice, ActSequence: act.Sequence, Recipient: "operator", Limit: noticeObligationReadLimit}
	rows, err := f.s.noticeRows(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 32 {
		t.Fatalf("%d rows, want the newest 32", len(rows))
	}
	st := foldNotice(noticeRowsOf(rows, q.Category, q.ActSequence, q.Recipient))
	if st.claims != 40 {
		t.Errorf("newest-K fold claims %d, want 40", st.claims)
	}
	for i := 1; i < len(rows); i++ {
		if rows[i].Sequence <= rows[i-1].Sequence {
			t.Fatal("rows not ascending")
		}
	}
	for _, bad := range []audit.ObligationQuery{
		{Category: q.Category, ActSequence: 1, Limit: 1},
		{RunID: r.ID, ActSequence: 1, Limit: 1},
		{RunID: r.ID, Category: q.Category, Limit: 1},
		{RunID: r.ID, Category: q.Category, ActSequence: 1, Limit: 0},
		{RunID: r.ID, Category: q.Category, ActSequence: 1, Limit: audit.SequenceReadMaxLimit + 1},
	} {
		if _, err := f.s.noticeRows(ctx, bad); !errors.Is(err, audit.ErrInvalidObligationQuery) {
			t.Errorf("%+v: err = %v, want ErrInvalidObligationQuery", bad, err)
		}
	}
}

// claimFixture seeds a hold notice obligation whose attempt 1 failed with a
// retry_at in the past, and returns the claim spec with a STALE hint 0.
func claimFixture(t *testing.T, f *holdNoticeFixture) (noticeClaimSpec, uuid.UUID) {
	t.Helper()
	r := f.newRun()
	act := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r", map[string]any{"action": "set"})
	c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-10*time.Minute), runDispatchHoldSystemActor,
		map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "operator", "attempt": 1})
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-10*time.Minute), runDispatchHoldSystemActor,
		map[string]any{"phase": "failed", "act_sequence": act.Sequence, "recipient": "operator", "attempt": 1,
			"claim_sequence": c.Sequence, "error_class": "send_failed"})
	key := holdNoticeKey(r.ID, act.Sequence, "operator")
	return noticeClaimSpec{
		Query: audit.ObligationQuery{RunID: r.ID, Category: CategoryRunDispatchHoldNotice, ActSequence: act.Sequence, Recipient: "operator"},
		Key:   key, Hint: 0,
		Payload: func(attempt int) any {
			return map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "operator", "attempt": attempt, "dedupe_key": key}
		},
	}, r.ID
}

func claimRows(f *holdNoticeFixture, runID uuid.UUID) []*audit.Entry {
	return f.aud.rows(runID, CategoryRunDispatchHoldNotice)
}

func claimAttempts(t *testing.T, f *holdNoticeFixture, runID uuid.UUID) []int {
	t.Helper()
	var out []int
	for _, e := range f.aud.rows(runID, CategoryRunDispatchHoldNotice) {
		var p noticeRowPayload
		_ = json.Unmarshal(e.Payload, &p)
		if p.Phase == holdNoticePhaseClaimed {
			out = append(out, p.Attempt)
		}
	}
	return out
}

func setNoticeLockedHook(t *testing.T, fn func(ctx context.Context, key string)) {
	t.Helper()
	prev := noticeClaimLockedHook
	noticeClaimLockedHook = fn
	t.Cleanup(func() { noticeClaimLockedHook = prev })
}

// STAMPED path: the attempt is derived from the LOCKED read, so a stale
// pre-read hint still persists the locked claims+1, the read is the bounded
// obligation read, and the hook runs under the lock.
func TestNoticeClaim_StampedAttemptFromLockedRead(t *testing.T) {
	f := newHoldNoticeFixture(t)
	a := useNoticeStampAudit(f)
	spec, runID := claimFixture(t, f)
	hooked := 0
	setNoticeLockedHook(t, func(_ context.Context, key string) {
		if key != spec.Key {
			t.Errorf("hook key %q, want %q", key, spec.Key)
		}
		if a.appendMu.TryLock() {
			a.appendMu.Unlock()
			t.Error("the locked hook ran outside the run-row lock")
		}
		hooked++
	})
	e, attempt, err := f.s.noticeClaim(context.Background(), spec)
	if err != nil {
		t.Fatalf("noticeClaim: %v", err)
	}
	if attempt != 2 || fmt.Sprint(claimAttempts(t, f, runID)) != "[1 2]" || a.stamped != 1 || hooked != 1 {
		t.Errorf("attempt %d, persisted %v, stamped %d, hooked %d; want attempt 2 persisted once under the lock",
			attempt, claimAttempts(t, f, runID), a.stamped, hooked)
	}
	if !e.Timestamp.Equal(f.clock()) {
		t.Errorf("claim stamp %v, want the claim's clock %v", e.Timestamp, f.clock())
	}
	reads := a.obligationReads()
	if len(reads) != 1 || reads[0].Limit != noticeObligationReadLimit || reads[0].ActSequence != spec.Query.ActSequence || reads[0].Recipient != "operator" {
		t.Errorf("locked reads %+v, want one floored, limit-32 obligation read", reads)
	}
}

// FALLBACK path (no stamp capability): the pre-read attempt is persisted, so
// the shipped compare loses the claim when the locked claims+1 differs, and
// nothing is written. With a current hint the claim lands.
func TestNoticeClaim_FallbackStaleHintLosesClaim(t *testing.T) {
	f := newHoldNoticeFixture(t)
	spec, runID := claimFixture(t, f)
	before := len(claimRows(f, runID))
	_, _, err := f.s.noticeClaim(context.Background(), spec)
	if !errors.Is(err, errNoticeClaimLost) {
		t.Fatalf("stale hint: err = %v, want errNoticeClaimLost", err)
	}
	if after := len(claimRows(f, runID)); after != before {
		t.Fatalf("a lost fallback claim wrote %d rows", after-before)
	}
	spec.Hint = 1
	if _, attempt, err := f.s.noticeClaim(context.Background(), spec); err != nil || attempt != 2 {
		t.Fatalf("current hint: attempt %d err %v, want attempt 2", attempt, err)
	}
	if got := fmt.Sprint(claimAttempts(t, f, runID)); got != "[1 2]" {
		t.Errorf("persisted attempts %s, want [1 2]", got)
	}
}

// Both paths refuse a sent, a refused, and an in-backoff obligation under
// the lock, and write nothing.
func TestNoticeClaim_RefusalsBothPaths(t *testing.T) {
	for _, stamped := range []bool{true, false} {
		for _, tc := range []struct {
			name string
			row  func(claimSeq int64) map[string]any
		}{
			{"sent", func(c int64) map[string]any {
				return map[string]any{"phase": "sent", "claim_sequence": c, "crew_sequence": 9}
			}},
			{"refused", func(c int64) map[string]any {
				return map[string]any{"phase": noticePhaseRefused, "claim_sequence": c, "error_class": holdNoticeErrorClassInvalid}
			}},
			{"in backoff", func(c int64) map[string]any {
				return map[string]any{"phase": "failed", "claim_sequence": c, "error_class": "send_failed", "retry_at": noticeT0.Add(time.Hour)}
			}},
		} {
			t.Run(fmt.Sprintf("stamped=%v/%s", stamped, tc.name), func(t *testing.T) {
				f := newHoldNoticeFixture(t)
				if stamped {
					useNoticeStampAudit(f)
				}
				r := f.newRun()
				act := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r", map[string]any{"action": "set"})
				c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
					map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "operator", "attempt": 1})
				row := tc.row(c.Sequence)
				row["act_sequence"], row["recipient"], row["attempt"] = act.Sequence, "operator", 1
				f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor, row)
				_, _, err := f.s.noticeClaim(context.Background(), noticeClaimSpec{
					Query: audit.ObligationQuery{RunID: r.ID, Category: CategoryRunDispatchHoldNotice, ActSequence: act.Sequence, Recipient: "operator"},
					Hint:  1, Payload: func(a int) any {
						return map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "operator", "attempt": a}
					},
				})
				if !errors.Is(err, errNoticeClaimLost) {
					t.Fatalf("err = %v, want errNoticeClaimLost", err)
				}
				if n := len(claimAttempts(t, f, r.ID)); n != 1 {
					t.Errorf("%d claims persisted, want only the seeded one", n)
				}
			})
		}
	}
}

// No audit repository, or one without any guarded append: unavailable.
func TestNoticeClaim_Unavailable(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	if _, _, err := s.noticeClaim(context.Background(), noticeClaimSpec{}); !errors.Is(err, errNoticeClaimUnavailable) {
		t.Errorf("nil repo: %v", err)
	}
	if _, err := s.noticeRows(context.Background(), audit.ObligationQuery{}); !errors.Is(err, errNoticeClaimUnavailable) {
		t.Errorf("nil repo read: %v", err)
	}
	s = New(Config{Addr: "127.0.0.1:0", AuditRepo: audit.BaseFake{}})
	if _, _, err := s.noticeClaim(context.Background(), noticeClaimSpec{Payload: func(int) any { return nil }}); !errors.Is(err, errNoticeClaimUnavailable) {
		t.Errorf("unguarded repo: %v", err)
	}
}
