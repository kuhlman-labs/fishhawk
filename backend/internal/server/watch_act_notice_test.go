package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// watchActSeqReader is an in-memory audit.SequenceReader over a
// holdNoticeAudit chain: ascending, category set, actor prefix, After and
// Limit, like the Postgres reader. fail (may be nil) injects a read error.
type watchActSeqReader struct {
	aud   *holdNoticeAudit
	mu    sync.Mutex
	calls int
	fail  func(call int, p audit.SequenceReadParams) error
}

func (r *watchActSeqReader) ReadAfterSequence(_ context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
	r.mu.Lock()
	r.calls++
	call, fail := r.calls, r.fail
	r.mu.Unlock()
	if fail != nil {
		if err := fail(call, p); err != nil {
			return nil, err
		}
	}
	if len(p.Categories) == 0 || p.Limit <= 0 || p.After < 0 {
		return nil, audit.ErrInvalidSequenceParams
	}
	cats := map[string]bool{}
	for _, c := range p.Categories {
		cats[c] = true
	}
	r.aud.mu.Lock()
	defer r.aud.mu.Unlock()
	var out []*audit.Entry
	for _, e := range r.aud.entries {
		if e.Sequence <= p.After || !cats[e.Category] || r.aud.hidden[*e.RunID] {
			continue
		}
		if p.ActorSubjectPrefix != "" && (e.ActorSubject == nil || !strings.HasPrefix(*e.ActorSubject, p.ActorSubjectPrefix)) {
			continue
		}
		out = append(out, runlessView(e))
		if len(out) == p.Limit {
			break
		}
	}
	return out, nil
}

// runlessView returns e as the Postgres reader returns a GLOBAL-chain row:
// a row seeded on the uuid.Nil chain (seedAllStopAct) reads back with a nil
// RunID. Every other row is returned as is.
func runlessView(e *audit.Entry) *audit.Entry {
	if e.RunID == nil || *e.RunID != uuid.Nil {
		return e
	}
	c := *e
	c.RunID = nil
	return &c
}

// watchActLog captures the server's log records.
type watchActLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *watchActLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *watchActLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// watchActFixture is a holdNoticeFixture with the in-memory sequence reader,
// a captured log, and watchCrewSend routed to send (default: the fixture's
// validating fake sender).
type watchActFixture struct {
	*holdNoticeFixture
	seq  *watchActSeqReader
	log  *watchActLog
	smu  sync.Mutex
	send func(ctx context.Context, p crewmessage.SendParams) (int64, error)
}

func newWatchActFixture(t *testing.T) *watchActFixture {
	t.Helper()
	f := newHoldNoticeFixture(t)
	w := &watchActFixture{holdNoticeFixture: f, seq: &watchActSeqReader{aud: f.aud}, log: &watchActLog{}}
	f.s.cfg.AuditSequence = w.seq
	f.s.cfg.Logger = slog.New(slog.NewTextHandler(w.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w.send = w.fakeSend
	prevSend, prevReady := watchCrewSend, watchCrewSendReady
	watchCrewSend = func(_ *Server, ctx context.Context, p crewmessage.SendParams) (int64, error) {
		w.smu.Lock()
		fn := w.send
		w.smu.Unlock()
		return fn(ctx, p)
	}
	watchCrewSendReady = func(*Server) bool { return true }
	t.Cleanup(func() { watchCrewSend, watchCrewSendReady = prevSend, prevReady })
	return w
}

// fakeSend sends through the validating fake sender.
func (w *watchActFixture) fakeSend(ctx context.Context, p crewmessage.SendParams) (int64, error) {
	row, err := w.sender.Send(ctx, p)
	if err != nil {
		var pe *crewmessage.ProjectionError
		if errors.As(err, &pe) {
			return 0, err
		}
		return 0, err
	}
	return row.SentSequence, nil
}

func (w *watchActFixture) setSend(fn func(ctx context.Context, p crewmessage.SendParams) (int64, error)) {
	w.smu.Lock()
	defer w.smu.Unlock()
	w.send = fn
}

// setHook installs watchActNoticeBeforeClaim for the test.
func setWatchActHook(t *testing.T, fn func(ctx context.Context, rcpt uuid.UUID, actSeq int64)) {
	t.Helper()
	prev := watchActNoticeBeforeClaim
	watchActNoticeBeforeClaim = fn
	t.Cleanup(func() { watchActNoticeBeforeClaim = prev })
}

// seedAct appends a promotion act BY CONSTRUCTION on promoted's chain.
func (w *watchActFixture) seedAct(t *testing.T, category, actor string, promoted uuid.UUID, ts time.Time, reason string, noticeRuns []uuid.UUID) *audit.Entry {
	t.Helper()
	runs := make([]string, 0, len(noticeRuns))
	for _, id := range noticeRuns {
		runs = append(runs, id.String())
	}
	return w.aud.seed(t, promoted, category, ts, actor, map[string]any{
		"run_id": promoted.String(), "reason": reason, "actor": actor, "seat_id": "seat-1", "seat_generation": 1,
		"passed": runs, "notice_runs": runs,
	})
}

// seedNotice appends a watch_act_notice row BY CONSTRUCTION on rcpt's chain.
func (w *watchActFixture) seedNotice(t *testing.T, rcpt uuid.UUID, ts time.Time, p watchActNoticePayload) *audit.Entry {
	t.Helper()
	if p.ActCategory == "" {
		p.ActCategory = CategoryMergeQueuePromoted
	}
	return w.aud.seed(t, rcpt, CategoryWatchActNotice, ts, runDispatchHoldSystemActor, p)
}

// phases counts rcpt's watch_act_notice phases for act.
func (w *watchActFixture) phases(rcpt uuid.UUID, actSeq int64) map[string]int {
	out := map[string]int{}
	for _, e := range w.aud.rows(rcpt, CategoryWatchActNotice) {
		var p watchActNoticePayload
		if json.Unmarshal(e.Payload, &p) == nil && p.ActSequence == actSeq {
			out[p.Phase]++
		}
	}
	return out
}

func newRunIDs(n int) []uuid.UUID {
	out := make([]uuid.UUID, n)
	for i := range out {
		out[i] = uuid.New()
	}
	return out
}

// sentTo groups the fake sender's notices by anchor run.
func (w *watchActFixture) sentTo() map[string][]holdNoticeSent {
	out := map[string][]holdNoticeSent{}
	for _, s := range w.sender.all() {
		out[s.msg.Anchor.RunID] = append(out[s.msg.Anchor.RunID], s)
	}
	return out
}

// B1 (C1): every run in notice_runs, more than 200 of them, gets exactly one
// run-anchored operator notice with the closed-vocabulary summary and the
// two-item evidence, no other run id, and claimed + sent rows on its own
// chain. Counterfactual: cap the recipients at 200 -> 11 runs get nothing.
func TestWatchActNotice_OnePerAffectedRun(t *testing.T) {
	w := newWatchActFixture(t)
	promoted := uuid.New()
	passed := newRunIDs(210)
	all := append([]uuid.UUID{promoted}, passed...)
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", promoted, w.clock(), "unblock the release train", all)
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	got := w.sentTo()
	if len(got) != len(all) {
		t.Fatalf("notices reached %d runs, want %d", len(got), len(all))
	}
	for _, rcpt := range all {
		sends := got[rcpt.String()]
		if len(sends) != 1 {
			t.Fatalf("run %s got %d notices, want exactly 1", rcpt, len(sends))
		}
		m := sends[0].msg
		if m.RecipientRole != crewmessage.RoleOperator || m.SenderRole != crewmessage.RoleWatch || m.Type != crewmessage.TypeNotice {
			t.Fatalf("notice roles/type = %s/%s/%s", m.RecipientRole, m.SenderRole, m.Type)
		}
		wantRole := watchActRolePassed
		if rcpt == promoted {
			wantRole = watchActRolePromoted
		}
		if !strings.Contains(m.Payload.Summary, "watch_promote_merge_queue") || !strings.Contains(m.Payload.Summary, wantRole) {
			t.Fatalf("summary %q lacks the act token or role %s", m.Payload.Summary, wantRole)
		}
		if len(m.Evidence) != 2 || m.Evidence[0].Kind != crewmessage.EvidenceAuditEntry || m.Evidence[0].Ref != holdNoticeItoa(act.Sequence) ||
			m.Evidence[1].Kind != crewmessage.EvidenceRun || m.Evidence[1].Ref != rcpt.String() {
			t.Fatalf("evidence = %+v, want [audit_entry %d, run %s]", m.Evidence, act.Sequence, rcpt)
		}
		if sends[0].params.Actor.Subject != "watch/o/r" {
			t.Fatalf("mailbox actor = %+v, want the seat subject", sends[0].params.Actor)
		}
		for _, other := range []uuid.UUID{promoted, passed[0], passed[209]} {
			if other != rcpt && strings.Contains(sends[0].raw, other.String()) {
				t.Fatalf("notice to %s names another run %s: %s", rcpt, other, sends[0].raw)
			}
		}
		if ph := w.phases(rcpt, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || ph[holdNoticePhaseSent] != 1 {
			t.Fatalf("run %s notice rows = %v, want one claimed and one sent", rcpt, ph)
		}
	}
	if m := got[promoted.String()][0].msg; !strings.Contains(m.Payload.Detail, "unblock the release train") {
		t.Fatalf("promoted run's notice detail %q lacks the reason inline", m.Payload.Detail)
	}
}

// T4: a PASSED run's notice carries the act reason BY REFERENCE only; the
// promoted run's own notice carries it inline. The reason names another run:
// that id is absent from every passed run's lane. Counterfactual: render the
// reason inline for every role -> RED.
func TestWatchActNotice_PassedRunReasonByReference(t *testing.T) {
	w := newWatchActFixture(t)
	promoted, other := uuid.New(), uuid.New()
	passed := newRunIDs(3)
	reason := "jump ahead of run " + other.String() + " for the hotfix"
	act := w.seedAct(t, CategoryStageConcurrencyPromoted, "watch/o/r", promoted, w.clock(), reason, append([]uuid.UUID{promoted}, passed...))
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	got := w.sentTo()
	for _, p := range passed {
		if len(got[p.String()]) != 1 {
			t.Fatalf("passed run %s got %d notices", p, len(got[p.String()]))
		}
		raw := got[p.String()][0].raw
		if strings.Contains(raw, other.String()) || strings.Contains(raw, "hotfix") {
			t.Fatalf("passed run %s's notice carries the reason inline: %s", p, raw)
		}
		if d := got[p.String()][0].msg.Payload.Detail; !strings.Contains(d, "by reference") || !strings.Contains(d, holdNoticeItoa(act.Sequence)) {
			t.Fatalf("passed run's detail %q does not point at the act by reference", d)
		}
	}
	if d := got[promoted.String()][0].msg.Payload.Detail; !strings.Contains(d, reason) {
		t.Fatalf("promoted run's detail %q lacks the reason inline", d)
	}
}

// B2 (pre-check): an obligation with a sent row claims and sends nothing.
func TestWatchActNotice_SkipsAlreadySent(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	claim := w.seedNotice(t, p, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: 1})
	w.seedNotice(t, p, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseSent, ActSequence: act.Sequence, ClaimSequence: claim.Sequence, CrewSequence: 7})
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(w.sender.all()); n != 0 {
		t.Fatalf("sends = %d, want 0", n)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 1 {
		t.Fatalf("phases = %v, want the seeded claim only", ph)
	}
}

// B2 (guard): a sent row landing between the pre-read and the guarded append
// is refused by the in-guard sent check, the only clause that can fire (the
// landed claim has an outcome, no failure, and is attempt 1 of 5).
// Counterfactual: drop the sent check from watchActNoticeClaimAdmits -> a
// second send.
func TestWatchActNotice_GuardRefusesSentInWindow(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	var once sync.Once
	setWatchActHook(t, func(context.Context, uuid.UUID, int64) {
		once.Do(func() {
			claim := w.seedNotice(t, p, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: 1})
			w.seedNotice(t, p, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseSent, ActSequence: act.Sequence, ClaimSequence: claim.Sequence, CrewSequence: 9})
		})
	})
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(w.sender.all()); n != 0 {
		t.Fatalf("sends = %d, want 0 (the competitor's send stands)", n)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want only the competitor's claim and sent", ph)
	}
}

// B3 (C4): two deliverers on one act. The competitor's claim lands between
// the first caller's pre-read and its guarded append and is still in flight
// (no outcome), so only the in-guard lease check can refuse the first caller.
// Exactly one send; the loser appends and sends nothing. Counterfactual: make
// the guard ignore an in-lease claim with no outcome -> two sends.
func TestWatchActNotice_ConcurrentSendersOneSend(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	entered, release := make(chan struct{}), make(chan struct{})
	var sendsMu sync.Mutex
	sends := 0
	w.setSend(func(ctx context.Context, sp crewmessage.SendParams) (int64, error) {
		sendsMu.Lock()
		sends++
		first := sends == 1
		sendsMu.Unlock()
		if first {
			close(entered)
			<-release
		}
		return w.fakeSend(ctx, sp)
	})
	var fired atomic.Bool
	competitorDone := make(chan struct{})
	setWatchActHook(t, func(context.Context, uuid.UUID, int64) {
		if !fired.CompareAndSwap(false, true) {
			return // the competitor's own pass
		}
		go func() {
			defer close(competitorDone)
			_, _ = w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		}()
		<-entered // the competitor's claim committed; its send is in flight
	})
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-competitorDone
	if n := len(w.sender.all()); n != 1 {
		t.Fatalf("sends = %d, want exactly 1", n)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want one claim and one sent", ph)
	}
}

// (6) AttemptsMonotonicUnderInterleaving (D67 3), on the STAMPED path
// (noticeStampAudit, approval condition C6): two failed attempts are seeded;
// caller X pre-reads 2 claims and is held by the hook while caller Y claims
// attempt 3 and fails, and the clock passes Y's retry_at; then X claims. The
// attempt is derived from the LOCKED read, so the persisted attempts are 3
// and 4, with retry_at = stamp + backoff(3) and then stamp' + backoff(4).
// Counterfactual (CF10): the stamp uses the pre-read attempt -> attempt 3
// persists twice and the second retry_at uses backoff(3).
func TestWatchActNotice_AttemptsMonotonicUnderInterleaving(t *testing.T) {
	w := newWatchActFixture(t)
	stamped := useNoticeStampAudit(w.holdNoticeFixture)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	for i := 1; i <= 2; i++ {
		at := w.clock().Add(-time.Hour + time.Duration(i)*time.Minute)
		c := w.seedNotice(t, p, at, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: i})
		w.seedNotice(t, p, at, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act.Sequence, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	}
	w.setSend(func(context.Context, crewmessage.SendParams) (int64, error) { return 0, errors.New("mailbox down") })
	var fired atomic.Bool
	setWatchActHook(t, func(context.Context, uuid.UUID, int64) {
		if fired.CompareAndSwap(false, true) {
			_, _ = w.s.deliverWatchActNotices(context.Background(), act, nil, nil) // caller Y: attempt 3
			w.advance(noticeRetryBackoff(3) + time.Second)
		}
	})
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if stamped.stamped != 2 {
		t.Fatalf("stamped appends = %d, want 2 (both claims on the stamped path)", stamped.stamped)
	}
	type row struct {
		attempt int
		at      time.Time
		retry   time.Time
	}
	claims := map[int64]row{}
	var got []row
	for _, e := range w.aud.rows(p, CategoryWatchActNotice) {
		var pl watchActNoticePayload
		_ = json.Unmarshal(e.Payload, &pl)
		switch {
		case pl.Phase == holdNoticePhaseClaimed && pl.Attempt > 2:
			claims[e.Sequence] = row{attempt: pl.Attempt, at: e.Timestamp}
		case pl.Phase == holdNoticePhaseFailed && pl.RetryAt != nil:
			c := claims[pl.ClaimSequence]
			c.retry = *pl.RetryAt
			got = append(got, c)
		}
	}
	if len(got) != 2 || got[0].attempt != 3 || got[1].attempt != 4 {
		t.Fatalf("persisted attempts = %+v, want 3 then 4", got)
	}
	for _, r := range got {
		if want := r.at.Add(noticeRetryBackoff(r.attempt)); !r.retry.Equal(want) {
			t.Fatalf("attempt %d retry_at = %v, want stamp + backoff(%d) = %v", r.attempt, r.retry, r.attempt, want)
		}
	}
}

// sweepOnce runs one sweep tick on st.
func (w *watchActFixture) sweepOnce(st *watchActSweepState) watchActSweepTick {
	return w.s.sweepWatchActNotices(context.Background(), st)
}

// B5: a failed send is retried only after its backoff. Counterfactual: delete
// the backoff check (pre-check and guard) -> a send at +20 s.
func TestWatchActNotice_FailedSendRetriedAfterBackoff(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-2*time.Minute), "r", []uuid.UUID{p})
	w.sender.fail = 1
	st := newWatchActSweepState()
	w.sweepOnce(st)
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseFailed] != 1 || ph[holdNoticePhaseClaimed] != 1 {
		t.Fatalf("after tick 1 phases = %v, want one failed attempt", ph)
	}
	w.advance(20 * time.Second)
	w.sweepOnce(st)
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || len(w.sender.all()) != 0 {
		t.Fatalf("at +20s phases = %v sends = %d; want no retry inside the backoff", ph, len(w.sender.all()))
	}
	w.advance(11 * time.Second)
	w.sweepOnce(st)
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseSent] != 1 || len(w.sender.all()) != 1 {
		t.Fatalf("at +31s phases = %v sends = %d; want the retry sent", ph, len(w.sender.all()))
	}
}

// B6: the sweep leaves an act younger than the grace to its inline delivery.
// Counterfactual: delete the grace -> a send at 30 s.
func TestWatchActNotice_SweepGraceDefers(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	st := newWatchActSweepState()
	w.advance(30 * time.Second)
	w.sweepOnce(st)
	if n := len(w.sender.all()); n != 0 {
		t.Fatalf("sends at 30 s = %d, want 0", n)
	}
	w.advance(31 * time.Second)
	w.sweepOnce(st)
	if n := len(w.sender.all()); n != 1 {
		t.Fatalf("sends at 61 s = %d, want 1", n)
	}
}

// (1) RecoversAfterMaxAttempts: the send fails 7 times with the clock at
// each retry_at, then heals. Every failed row is readable (attempt,
// error_class, retry_at), no exhausted row is written, and attempt 8 sends
// without a restart. Counterfactual (CF1): add `|| st.claims >=
// holdNoticeMaxAttempts` to noticeClaimAdmits -> claim 6 is refused.
func TestWatchActNotice_RecoversAfterMaxAttempts(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	calls := 0
	w.setSend(func(ctx context.Context, sp crewmessage.SendParams) (int64, error) {
		calls++
		if calls <= 7 {
			return 0, errors.New("mailbox down")
		}
		return w.fakeSend(ctx, sp)
	})
	for i := 1; i <= 8; i++ {
		rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if i < 8 {
			d := rep.Deliveries[0]
			if d.Phase != holdNoticePhaseFailed || d.Due.IsZero() {
				t.Fatalf("attempt %d: delivery = %+v, want failed with a due", i, d)
			}
			w.mu.Lock()
			w.now = d.Due
			w.mu.Unlock()
		}
	}
	if calls != 8 || len(w.sender.all()) != 1 {
		t.Fatalf("send calls = %d sends = %d, want 8 and 1", calls, len(w.sender.all()))
	}
	failed := 0
	for _, e := range w.aud.rows(p, CategoryWatchActNotice) {
		var pl watchActNoticePayload
		_ = json.Unmarshal(e.Payload, &pl)
		switch pl.Phase {
		case holdNoticePhaseExhausted:
			t.Fatalf("an exhausted row was written: %s", e.Payload)
		case holdNoticePhaseFailed:
			failed++
			if pl.Attempt != failed || pl.ErrorClass != holdNoticeErrorClassSend || pl.RetryAt == nil {
				t.Fatalf("failed row %d = %+v, want attempt %d, send_failed and a retry_at", failed, pl, failed)
			}
		case holdNoticePhaseSent:
			if pl.Attempt != 8 {
				t.Fatalf("sent on attempt %d, want 8", pl.Attempt)
			}
		}
	}
	if failed != 7 {
		t.Fatalf("failed rows = %d, want 7", failed)
	}
}

// B8: a registered-category row by a non-watch actor owes nothing, whatever
// notice_runs it carries. Counterfactual: delete the watchseat.IsSubject check
// -> a notice is sent.
func TestWatchActNotice_IgnoresNonWatchActs(t *testing.T) {
	w := newWatchActFixture(t)
	p, q := uuid.New(), uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "user:alice", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p, q})
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(w.sender.all()); n != 0 || len(w.aud.rows(p, CategoryWatchActNotice))+len(w.aud.rows(q, CategoryWatchActNotice)) != 0 {
		t.Fatalf("a human promotion owed notices: sends = %d", n)
	}
	// An unregistered category by a watch actor owes nothing either.
	other := w.aud.seed(t, p, CategoryRunDispatchHoldCleared, w.clock(), "watch/o/r", map[string]any{"notice_runs": []string{q.String()}})
	if _, err := w.s.deliverWatchActNotices(context.Background(), other, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(w.sender.all()); n != 0 {
		t.Fatalf("an unregistered category owed notices: sends = %d", n)
	}
}

// B9: at most noticeTickBudget claims per tick; the remainder stays
// owed and the next tick sends it. Counterfactual: delete the budget -> tick
// 1 sends 250.
func TestWatchActNotice_TickBudgetCarriesRemainder(t *testing.T) {
	w := newWatchActFixture(t)
	promoted := uuid.New()
	all := append([]uuid.UUID{promoted}, newRunIDs(249)...)
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", promoted, w.clock().Add(-time.Hour), "r", all)
	st := newWatchActSweepState()
	tick := w.sweepOnce(st)
	if n := len(w.sender.all()); n != noticeTickBudget || tick.Deferred != 50 {
		t.Fatalf("tick 1 sends = %d deferred = %d, want %d and 50", n, tick.Deferred, noticeTickBudget)
	}
	w.sweepOnce(st)
	if got := w.sentTo(); len(got) != 250 || len(w.sender.all()) != 250 {
		t.Fatalf("after tick 2: %d runs, %d sends; want all 250 exactly once", len(got), len(w.sender.all()))
	}
	w.sweepOnce(st)
	if n := len(w.sender.all()); n != 250 || len(st.settled) != 1 {
		t.Fatalf("tick 3 sent %d (want 250 total) settled = %d (want 1)", n, len(st.settled))
	}
}

// B10 (C4/C7): the inline delivery is DETACHED: startWatchActNoticeDelivery
// returns before the send, the send's context carries a deadline within the
// detached budget, and Server.Shutdown waits for it. Counterfactual: move the
// Add(1) inside the goroutine after the send -> Shutdown returns while the
// send is blocked.
func TestWatchActNotice_InlineDeliveryDetached(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	entered, release := make(chan time.Time, 1), make(chan struct{})
	w.setSend(func(ctx context.Context, sp crewmessage.SendParams) (int64, error) {
		dl, _ := ctx.Deadline()
		entered <- dl
		<-release
		return w.fakeSend(ctx, sp)
	})
	reqCtx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	w.s.startWatchActNoticeDelivery(reqCtx, act)
	cancel() // the request ends: the detached delivery must not inherit it
	dl := <-entered
	if dl.IsZero() || dl.Sub(start) > watchActNoticeDetachedBudget+time.Second {
		t.Fatalf("send deadline %v is not within the %v detached budget", dl.Sub(start), watchActNoticeDetachedBudget)
	}
	done := make(chan struct{})
	go func() { _ = w.s.Shutdown(context.Background()); close(done) }()
	select {
	case <-done:
		t.Fatal("Shutdown returned while the detached send was blocked")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	<-done
	if n := len(w.sender.all()); n != 1 {
		t.Fatalf("detached sends = %d, want 1", n)
	}
}

// B11 (C7): StartWatchActNoticeSweep registers with the drain on the
// caller's goroutine. Counterfactual: move the Add(1) inside the goroutine
// after the hook -> Shutdown returns while the hook blocks.
func TestStartWatchActNoticeSweep_StartThenImmediateDrain(t *testing.T) {
	w := newWatchActFixture(t)
	hookIn, release := make(chan struct{}), make(chan struct{})
	prev := watchActNoticeSweepBeforeFirstTick
	watchActNoticeSweepBeforeFirstTick = func(context.Context) { close(hookIn); <-release }
	t.Cleanup(func() { watchActNoticeSweepBeforeFirstTick = prev })
	ctx, cancel := context.WithCancel(context.Background())
	w.s.StartWatchActNoticeSweep(ctx, time.Hour)
	cancel()
	done := make(chan struct{})
	go func() { _ = w.s.Shutdown(context.Background()); close(done) }()
	select {
	case <-done:
		t.Fatal("Shutdown returned while the sweep goroutine was still running")
	case <-time.After(150 * time.Millisecond):
	}
	<-hookIn
	close(release)
	<-done
}

// B12 (C3): a read error is logged at ERROR naming the cause, nothing is sent
// on partial data, and the next tick retries from sequence 0. Both reads (the
// act read and the notice read) are covered. Counterfactual: treat the error
// as an empty page without logging -> the log assertion is RED.
func TestWatchActNoticeSweep_ReadErrorLoggedAndRetried(t *testing.T) {
	for name, failOn := range map[string]string{"act read": CategoryMergeQueuePromoted, "notice read": CategoryWatchActNotice} {
		t.Run(name, func(t *testing.T) {
			w := newWatchActFixture(t)
			p := uuid.New()
			w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
			failed := false
			w.seq.fail = func(_ int, sp audit.SequenceReadParams) error {
				if !failed && sp.Categories[0] == failOn {
					failed = true
					return errors.New("pg: connection reset by peer")
				}
				return nil
			}
			st := newWatchActSweepState()
			tick := w.sweepOnce(st)
			logs := w.log.String()
			if !tick.ReadError || !strings.Contains(logs, "level=ERROR") || !strings.Contains(logs, "connection reset by peer") {
				t.Fatalf("tick 1 read error not logged at ERROR with its cause: %+v\n%s", tick, logs)
			}
			if n := len(w.sender.all()); n != 0 {
				t.Fatalf("tick 1 sent %d on partial data", n)
			}
			w.sweepOnce(st)
			if n := len(w.sender.all()); n != 1 {
				t.Fatalf("tick 2 sends = %d, want 1", n)
			}
		})
	}
}

// B13: missing dependencies log a WARN and start nothing: Shutdown returns at
// once and nothing panics. Counterfactual: drop the nil check -> a nil
// dereference panic on the first tick.
func TestStartWatchActNoticeSweep_MissingDependencies(t *testing.T) {
	cases := map[string]func(w *watchActFixture){
		"no sequence reader": func(w *watchActFixture) { w.s.cfg.AuditSequence = nil },
		"no mailbox":         func(*watchActFixture) { watchCrewSendReady = func(*Server) bool { return false } },
		"no guarded append":  func(w *watchActFixture) { w.s.cfg.AuditRepo = newAuditFake() },
		"no audit repo":      func(w *watchActFixture) { w.s.cfg.AuditRepo = nil },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWatchActFixture(t)
			p := uuid.New()
			w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
			breakIt(w)
			w.s.StartWatchActNoticeSweep(context.Background(), time.Millisecond)
			done := make(chan struct{})
			go func() { w.s.waitWatchActNotices(); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("a sweep started without its dependencies")
			}
			if !strings.Contains(w.log.String(), "watch act notice sweep not started") {
				t.Fatalf("no WARN logged: %s", w.log.String())
			}
		})
	}
}

// With no mailbox or no guarded append, a delivery claims and sends nothing
// and the obligation stays owed.
func TestWatchActNotice_UnavailableClaimsNothing(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	watchCrewSendReady = func(*Server) bool { return false }
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); !errors.Is(err, errWatchActNoticeUnavailable) {
		t.Fatalf("err = %v, want errWatchActNoticeUnavailable", err)
	}
	if len(w.aud.rows(p, CategoryWatchActNotice)) != 0 || len(w.sender.all()) != 0 {
		t.Fatal("an unavailable delivery claimed or sent")
	}
	watchCrewSendReady = func(*Server) bool { return true }
	w.s.cfg.AuditRepo = newAuditFake()
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); !errors.Is(err, errWatchActNoticeUnavailable) {
		t.Fatalf("no guarded append: err = %v, want errWatchActNoticeUnavailable", err)
	}
}

// The production seam: no mailbox answers errWatchActNoticeUnavailable and
// reports not ready.
func TestWatchCrewSend_NilMailbox(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	if _, err := watchCrewSend(s, context.Background(), crewmessage.SendParams{}); !errors.Is(err, errWatchActNoticeUnavailable) {
		t.Fatalf("err = %v, want errWatchActNoticeUnavailable", err)
	}
	if watchCrewSendReady(s) {
		t.Fatal("watchCrewSendReady with no mailbox = true")
	}
}

// A committed send whose projection failed counts as sent; a read failure
// claims nothing. (2) InvalidRefusedTerminal: a schema-invalid document writes
// one refused message_invalid row and one ERROR naming the run, the act and
// the key, then nothing: a later pass neither claims nor sends, and the sweep
// settles the act. Counterfactual (CF6): noticeErrorTerminal returns false ->
// no refused row.
func TestWatchActNotice_SendOutcomeClasses(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	w.setSend(func(context.Context, crewmessage.SendParams) (int64, error) {
		return 0, &crewmessage.ProjectionError{Sequence: 77, Err: errors.New("projection")}
	})
	rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
	if err != nil || len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != holdNoticePhaseSent || rep.Deliveries[0].CrewSequence != 77 {
		t.Fatalf("projection error: rep = %+v err = %v, want sent at 77", rep, err)
	}
	q := uuid.New()
	act2 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", q, w.clock(), "r", []uuid.UUID{q})
	w.setSend(func(context.Context, crewmessage.SendParams) (int64, error) {
		return 0, &crewmessage.SchemaError{}
	})
	if _, err := w.s.deliverWatchActNotices(context.Background(), act2, nil, nil); err != nil {
		t.Fatal(err)
	}
	var classes []string
	for _, e := range w.aud.rows(q, CategoryWatchActNotice) {
		var pl watchActNoticePayload
		_ = json.Unmarshal(e.Payload, &pl)
		if pl.Phase == noticePhaseRefused {
			classes = append(classes, pl.ErrorClass)
		}
	}
	if len(classes) != 1 || classes[0] != holdNoticeErrorClassInvalid {
		t.Fatalf("schema error refused classes = %v, want [%s]", classes, holdNoticeErrorClassInvalid)
	}
	key := watchActNoticeKey(act2.Sequence, q)
	if logs := w.log.String(); strings.Count(logs, "level=ERROR") != 1 || !strings.Contains(logs, "dedupe_key="+key) || !strings.Contains(logs, "act_sequence=") {
		t.Fatalf("want exactly one ERROR naming the key %s:\n%s", key, logs)
	}
	w.advance(24 * time.Hour)
	before := len(w.aud.rows(q, CategoryWatchActNotice))
	if rep, err := w.s.deliverWatchActNotices(context.Background(), act2, nil, nil); err != nil || rep.Deliveries[0].Phase != noticePhaseRefused || rep.Claims != 0 {
		t.Fatalf("a refused obligation: rep = %+v err = %v, want refused and no claim", rep, err)
	}
	if after := len(w.aud.rows(q, CategoryWatchActNotice)); after != before {
		t.Fatalf("a refused obligation wrote %d more rows", after-before)
	}
	st := newWatchActSweepState()
	w.sweepOnce(st)
	if !st.settled[act2.Sequence] {
		t.Fatalf("the refused act did not settle: %v", st.settled)
	}
	r := uuid.New()
	act3 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r, w.clock(), "r", []uuid.UUID{r})
	f := w.fault(holdFaultOn(CategoryWatchActNotice), nil)
	if rep, _ := w.s.deliverWatchActNotices(context.Background(), act3, nil, nil); len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != "" {
		t.Fatalf("read failure: rep = %+v, want an unattempted delivery", rep)
	}
	if len(f.rows(r, CategoryWatchActNotice)) != 0 {
		t.Fatal("a read failure claimed")
	}
}

// lockWaitFixture installs noticeClaimLockedHook to advance the fake clock
// by wait inside the guard on the FIRST claim only.
func lockWaitFixture(t *testing.T, w *watchActFixture, wait time.Duration) {
	t.Helper()
	var once sync.Once
	setNoticeLockedHook(t, func(context.Context, string) { once.Do(func() { w.advance(wait) }) })
}

// (3) LeaseCoversSendAfterLockWait (D67 5): caller A waits 100 s for the lock
// inside the guard, so its claim's send window (stamp + lease - margin - now)
// is below noticeMinSendWindow. Caller B runs at stamp + lease + 1 s. Every
// send blocks on a barrier, so a sender that starts stays in flight: max
// in-flight senders = 1, and A wrote lease_short and sent nothing.
// Counterfactual (CF3): take the send budget from s.nowFunc() at commit ->
// A gets 90 s, is in flight when B claims, and 2 are in flight.
func TestWatchActNotice_LeaseCoversSendAfterLockWait(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	stamp := w.clock()
	lockWaitFixture(t, w, 100*time.Second)
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	entered, release := make(chan struct{}, 2), make(chan struct{})
	w.setSend(func(ctx context.Context, sp crewmessage.SendParams) (int64, error) {
		mu.Lock()
		inFlight++
		maxInFlight = max(maxInFlight, inFlight)
		mu.Unlock()
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		mu.Lock()
		inFlight--
		mu.Unlock()
		return w.fakeSend(ctx, sp)
	})
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		_, _ = w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
	}()
	select { // A either finished (lease_short) or is in flight
	case <-doneA:
	case <-entered:
	}
	w.mu.Lock()
	w.now = stamp.Add(holdNoticeClaimLease + time.Second)
	w.mu.Unlock()
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		_, _ = w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
	}()
	select {
	case <-doneB:
	case <-entered:
	}
	close(release)
	<-doneA
	<-doneB
	if maxInFlight != 1 {
		t.Fatalf("max in-flight senders = %d, want 1", maxInFlight)
	}
	var leaseShort int
	for _, e := range w.aud.rows(p, CategoryWatchActNotice) {
		var pl watchActNoticePayload
		_ = json.Unmarshal(e.Payload, &pl)
		if pl.Phase == holdNoticePhaseFailed && pl.ErrorClass == noticeErrorClassLeaseShort && pl.Attempt == 1 && pl.RetryAt != nil {
			leaseShort++
		}
	}
	if leaseShort != 1 || len(w.sender.all()) != 1 {
		t.Fatalf("lease_short rows = %d sends = %d, want A's lease_short and B's one send", leaseShort, len(w.sender.all()))
	}
}

// (5) LeaseDeadlineEvidence (D67 5): the lock wait is 70 s, so the send's
// deadline is real now + (stamp + lease - margin - fake now) = 20 s (+-1 s).
// The sender records ctx.Deadline(), signals, and blocks on ctx.Done(); the
// test then cancels the parent. Counterfactual (CF3): a budget from commit
// time -> a 90 s deadline; no deadline at all -> ok = false.
func TestWatchActNotice_LeaseDeadlineEvidence(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	lockWaitFixture(t, w, 70*time.Second)
	type evidence struct {
		deadline time.Time
		ok       bool
		at       time.Time
	}
	got := make(chan evidence, 1)
	w.setSend(func(ctx context.Context, _ crewmessage.SendParams) (int64, error) {
		dl, ok := ctx.Deadline()
		got <- evidence{deadline: dl, ok: ok, at: time.Now()}
		<-ctx.Done()
		return 0, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = w.s.deliverWatchActNotices(ctx, act, nil, nil)
	}()
	ev := <-got
	cancel()
	<-done
	if !ev.ok {
		t.Fatal("the send carries no deadline")
	}
	if d := ev.deadline.Sub(ev.at); d < 19*time.Second || d > 21*time.Second {
		t.Fatalf("send deadline = now + %v, want 20 s (+-1 s): stamp + lease - margin - now", d)
	}
}

// watchActReadFixture seeds run A's OWN chain with a watch merge_queue_promoted
// row and a watch stage_concurrency_promoted row whose passed and
// notice_runs name run B, a watch_act_notice row, and a human
// merge_queue_promoted row.
func watchActReadFixture(t *testing.T) (*runHoldFixture, uuid.UUID, uuid.UUID) {
	t.Helper()
	f := newRunHoldFixture(t)
	a := f.rr.seedRun().ID
	b := uuid.New()
	seed := func(category, actor string, payload any) {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		kind := actorKindForSubject(actor)
		if _, err := f.aud.auditFake.AppendChained(context.Background(), audit.ChainAppendParams{
			RunID: a, Timestamp: time.Now().UTC(), Category: category, ActorKind: &kind, ActorSubject: &actor, Payload: raw,
		}); err != nil {
			t.Fatal(err)
		}
	}
	act := map[string]any{"run_id": a.String(), "reason": "r", "passed": []string{b.String()}, "notice_runs": []string{a.String(), b.String()}}
	seed(CategoryMergeQueuePromoted, "watch/o/r", act)
	seed(CategoryStageConcurrencyPromoted, "watch/o/r", act)
	seed(CategoryWatchActNotice, runDispatchHoldSystemActor, watchActNoticePayload{Phase: holdNoticePhaseSent, ActCategory: CategoryMergeQueuePromoted, ActSequence: 1, Role: watchActRolePromoted})
	seed(watchActUnrelatedCategory, "github:ops", map[string]any{})
	return f, a, b
}

// watchActRead reads path as id and returns the categories and the body.
func watchActRead(t *testing.T, f *runHoldFixture, a uuid.UUID, id Identity, global bool, category string) (map[string]int, string) {
	t.Helper()
	path := "/v0/runs/" + a.String() + "/audit"
	if global {
		path = "/v0/audit"
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	q := req.URL.Query()
	if category != "" {
		q.Set("category", category)
	}
	if global {
		q.Set("run_id", a.String())
	}
	req.URL.RawQuery = q.Encode()
	req.SetPathValue("run_id", a.String())
	req = withIdentity(req, id)
	w := httptest.NewRecorder()
	if global {
		f.s.handleListGlobalAudit(w, req)
	} else {
		f.s.handleListRunAudit(w, req)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("%s = %d %s", path, w.Code, w.Body.String())
	}
	var body struct {
		Items []struct {
			Category string `json:"category"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, it := range body.Items {
		out[it.Category]++
	}
	return out, w.Body.String()
}

var watchActWithheld = []string{CategoryMergeQueuePromoted, CategoryStageConcurrencyPromoted, CategoryWatchActNotice}

// B14 (C5): a run-bound token for A reads neither the three categories nor
// B's id on A's own chain, through the per-run and the global read, category
// named or not; an operator sees all three. Counterfactual: delete any one
// category from the run-bound withholding -> that row and B's id return.
func TestWatchActReadPolicy_RunBoundWithheld(t *testing.T) {
	f, a, b := watchActReadFixture(t)
	runBound := Identity{Subject: "mcp:run:" + a.String(), TokenID: "tok-run", Scopes: []string{"read:audit"}}
	op := Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:audit"}}
	for _, global := range []bool{false, true} {
		for _, category := range append([]string{""}, watchActWithheld...) {
			got, body := watchActRead(t, f, a, runBound, global, category)
			for _, c := range watchActWithheld {
				if got[c] != 0 {
					t.Fatalf("global=%v category=%q: run-bound read returned %s", global, category, c)
				}
			}
			if strings.Contains(body, b.String()) {
				t.Fatalf("global=%v category=%q: run-bound body names run B", global, category)
			}
			if category == "" && got[watchActUnrelatedCategory] != 1 {
				t.Fatalf("global=%v: run-bound read lost an unrelated row: %v", global, got)
			}
			opGot, _ := watchActRead(t, f, a, op, global, category)
			for _, c := range watchActWithheld {
				if (category == "" || category == c) && opGot[c] == 0 {
					t.Fatalf("global=%v category=%q: operator read lacks %s: %v", global, category, c, opGot)
				}
			}
		}
	}
}

// #6019 review e3bb46bc / b60d96f2: the watch-act categories are withheld
// from every caller lacking read:audit, not only from run-bound tokens: an
// anonymous caller (a run-bound agent that omits its bearer on an
// untenanted run) and a same-account bearer without read:audit read neither
// the three categories nor B's id, through the per-run and the global read,
// category named or not, and keep the unrelated row. Counterfactual: drop
// isWatchActDetailCategory from withholdRestrictedAuditWithoutScope -> the
// rows and B's id return.
func TestWatchActReadPolicy_ScopelessAndAnonymousWithheld(t *testing.T) {
	for name, id := range map[string]Identity{
		"anonymous":            {},
		"bearer no read:audit": {Subject: "github:dev", TokenID: "tok-dev", Scopes: []string{"read:runs"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, b := watchActReadFixture(t)
			if hasAuditReadScope(id) {
				t.Fatalf("fixture holds read:audit")
			}
			for _, global := range []bool{false, true} {
				for _, category := range append([]string{""}, watchActWithheld...) {
					got, body := watchActRead(t, f, a, id, global, category)
					for _, c := range watchActWithheld {
						if got[c] != 0 {
							t.Errorf("global=%v category=%q: read returned %s", global, category, c)
						}
					}
					if strings.Contains(body, b.String()) {
						t.Errorf("global=%v category=%q: body names run B", global, category)
					}
					if category == "" && got[watchActUnrelatedCategory] != 1 {
						t.Errorf("global=%v: read lost an unrelated row: %v", global, got)
					}
				}
			}
		})
	}
}

// B15 (C5): the withholding is wholesale: a human promotion row on A's own
// chain is withheld from A's run-bound token and readable by the operator.
func TestWatchActReadPolicy_HumanPromotionRowsWithheldFromRunBound(t *testing.T) {
	f := newRunHoldFixture(t)
	a := f.rr.seedRun().ID
	actor := "user:alice"
	kind := actorKindForSubject(actor)
	raw, _ := json.Marshal(map[string]any{"run_id": a.String(), "reason": "r", "actor": actor})
	if _, err := f.aud.auditFake.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: a, Timestamp: time.Now().UTC(), Category: CategoryMergeQueuePromoted, ActorKind: &kind, ActorSubject: &actor, Payload: raw,
	}); err != nil {
		t.Fatal(err)
	}
	runBound := Identity{Subject: "mcp:run:" + a.String(), TokenID: "tok-run", Scopes: []string{"read:audit"}}
	op := Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:audit"}}
	for _, global := range []bool{false, true} {
		if got, _ := watchActRead(t, f, a, runBound, global, ""); got[CategoryMergeQueuePromoted] != 0 {
			t.Fatalf("global=%v: run-bound read returned a human promotion row", global)
		}
		if got, _ := watchActRead(t, f, a, op, global, ""); got[CategoryMergeQueuePromoted] != 1 {
			t.Fatalf("global=%v: operator read lacks the human promotion row: %v", global, got)
		}
	}
}

// B16 (C5): the watch seat keeps its own acts. The run-bound filters keep all
// three categories for watch/<repo> and drop them for mcp:run:; the real
// per-run route returns them to a watch token. Counterfactual: add
// merge_queue_promoted to withholdScopeOverlapFromRunBound -> the watch call
// drops it.
func TestWatchActReadPolicy_WatchSeatKeepsOwnActs(t *testing.T) {
	var entries []*audit.Entry
	for _, c := range watchActWithheld {
		entries = append(entries, &audit.Entry{Category: c})
	}
	count := func(es []*audit.Entry) int { return len(es) }
	for _, filter := range map[string]func([]*audit.Entry, string) []*audit.Entry{
		"dispatch hold detail": withholdDispatchHoldDetailFromRunBound,
		"scope overlap":        withholdScopeOverlapFromRunBound,
	} {
		if n := count(filter(entries, "watch/o/r")); n != 3 {
			t.Fatalf("watch seat kept %d of 3", n)
		}
	}
	if n := count(withholdDispatchHoldDetailFromRunBound(entries, "mcp:run:"+uuid.NewString())); n != 0 {
		t.Fatalf("run-bound kept %d of 3", n)
	}
	f, a, _ := watchActReadFixture(t)
	seat := Identity{Subject: "watch/o/r", TokenID: "tok-seat", Scopes: []string{"read:audit"}}
	got, _ := watchActRead(t, f, a, seat, false, "")
	for _, c := range watchActWithheld {
		if got[c] == 0 {
			t.Fatalf("watch seat per-run read lacks %s: %v", c, got)
		}
	}
}

// watchActUnrelatedCategory is a run-bound-readable row on A's chain.
const watchActUnrelatedCategory = "run_created"

// The decoder and the fold skip what owes nothing: a nil act row, a nil or
// foreign-category notice row, an undecodable payload and another act's row.
// A claim recorded without an attempt is numbered by its position, so its
// failed outcome's backoff is attempt 1's. The guard refuses inside that
// backoff and admits after it. Counterfactual: drop the attempt fallback ->
// the backoff is computed for attempt 0 and retryAt differs.
func TestWatchActNotice_DecodeAndFoldEdges(t *testing.T) {
	if _, ok := watchActFrom(nil); ok {
		t.Fatal("watchActFrom(nil) decoded an act")
	}
	const seq = 7
	ts := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	raw := func(p watchActNoticePayload) []byte {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	claim := raw(watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: seq})
	rows := []*audit.Entry{
		nil,
		{Sequence: 1, Timestamp: ts, Category: CategoryMergeQueuePromoted, Payload: claim},
		{Sequence: 2, Timestamp: ts, Category: CategoryWatchActNotice, Payload: []byte("{")},
		{Sequence: 3, Timestamp: ts, Category: CategoryWatchActNotice, Payload: raw(watchActNoticePayload{Phase: holdNoticePhaseSent, ActSequence: seq + 1})},
		{Sequence: 4, Timestamp: ts, Category: CategoryWatchActNotice, Payload: claim},
		{Sequence: 5, Timestamp: ts, Category: CategoryWatchActNotice, Payload: raw(watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: seq, ClaimSequence: 4})},
	}
	st := watchActNoticeStateOf(rows, seq)
	if st.claims != 1 || st.sent || st.refused || st.legacy || !st.failed || !st.pendingClaimAt.IsZero() {
		t.Fatalf("state = %+v, want one failed claim and nothing else", st)
	}
	if want := ts.Add(noticeRetryBackoff(1)); !st.retryAt.Equal(want) {
		t.Fatalf("retryAt = %v, want attempt 1's %v", st.retryAt, want)
	}
	if err := noticeClaimAdmits(st, st.retryAt.Add(-time.Second)); !errors.Is(err, errNoticeClaimLost) {
		t.Fatalf("inside the backoff: err = %v, want errNoticeClaimLost", err)
	}
	if err := noticeClaimAdmits(st, st.retryAt); err != nil {
		t.Fatalf("at the backoff's end: err = %v, want admitted", err)
	}
}

// A notice_runs entry that is not a run id is skipped with a WARN; every valid
// run (deduplicated against the promoted run) still gets its notice.
// Counterfactual: abort the act on an invalid entry -> q gets nothing.
func TestWatchActNotice_InvalidNoticeRunsSkipped(t *testing.T) {
	w := newWatchActFixture(t)
	p, q := uuid.New(), uuid.New()
	act := w.aud.seed(t, p, CategoryMergeQueuePromoted, w.clock(), "watch/o/r", map[string]any{
		"reason": "r", "seat_id": "seat-1", "notice_runs": []string{"not-a-run", q.String(), p.String()},
	})
	rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
	if err != nil || rep.Claims != 2 || len(rep.Deliveries) != 2 {
		t.Fatalf("rep = %+v err = %v, want two claimed deliveries", rep, err)
	}
	if got := w.sentTo(); len(got[p.String()]) != 1 || len(got[q.String()]) != 1 || len(got) != 2 {
		t.Fatalf("sends by run = %v, want exactly one each for p and q", got)
	}
	if logs := w.log.String(); !strings.Contains(logs, "notice_runs entries are not run ids") || !strings.Contains(logs, "invalid=1") {
		t.Fatalf("no WARN naming the invalid entry: %s", logs)
	}
}

// A claim inside its lease with no outcome is in flight elsewhere: the pass
// reports it claimed and neither claims nor sends. Counterfactual: drop the
// in-lease pre-check -> the guard refuses and the phase reads lost.
func TestWatchActNotice_InLeaseClaimInFlight(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	w.seedNotice(t, p, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: 1})
	rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
	if err != nil || rep.Claims != 0 || len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != holdNoticePhaseClaimed {
		t.Fatalf("rep = %+v err = %v, want one in-flight claimed delivery", rep, err)
	}
	if n := len(w.sender.all()); n != 0 {
		t.Fatalf("sends = %d, want 0", n)
	}
}

// watchActGuardReadFail is a guarded appender whose guard read fails: the
// out-of-lock pre-read succeeds, but the guard sees a ChainReader that
// errors, as a failed tx-bound read would.
type watchActGuardReadFail struct{ *holdNoticeAudit }

// watchActFailingReader is a ChainReader whose every read fails.
type watchActFailingReader struct{}

func (watchActFailingReader) ListForRunByCategory(context.Context, uuid.UUID, string) ([]*audit.Entry, error) {
	return nil, errHoldFault
}

func (watchActGuardReadFail) AppendChainedGuarded(ctx context.Context, _ audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	return nil, guard(ctx, watchActFailingReader{})
}

// A failed append leaves the obligation owed and logs a WARN: the claim
// (by the append or by its guard's read) and the outcome (the claim's lease
// and backoff then decide a retry, so the pass reports claimed).
// Counterfactual: treat a failed claim append as a won claim -> a send.
func TestWatchActNotice_AppendFailuresStayOwed(t *testing.T) {
	t.Run("claim append", func(t *testing.T) {
		w := newWatchActFixture(t)
		p := uuid.New()
		act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
		w.fault(nil, func(n int) bool { return n == 1 })
		rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if err != nil || rep.Claims != 0 || rep.Deliveries[0].Phase != "" || len(w.sender.all()) != 0 {
			t.Fatalf("rep = %+v err = %v sends = %d, want nothing claimed or sent", rep, err, len(w.sender.all()))
		}
		if !strings.Contains(w.log.String(), "claim append failed") {
			t.Fatalf("no claim WARN: %s", w.log.String())
		}
		if rep, _ := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); rep.Deliveries[0].Phase != holdNoticePhaseSent {
			t.Fatalf("the owed obligation was not sent on the next pass: %+v", rep)
		}
	})
	t.Run("claim guard read", func(t *testing.T) {
		w := newWatchActFixture(t)
		p := uuid.New()
		act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
		w.s.cfg.AuditRepo = watchActGuardReadFail{w.aud}
		rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if err != nil || rep.Claims != 0 || rep.Deliveries[0].Phase != "" || len(w.sender.all()) != 0 {
			t.Fatalf("rep = %+v err = %v, want nothing claimed or sent", rep, err)
		}
		if logs := w.log.String(); !strings.Contains(logs, "claim append failed") || !strings.Contains(logs, errHoldFault.Error()) {
			t.Fatalf("no claim WARN naming the read failure: %s", logs)
		}
	})
	t.Run("outcome append", func(t *testing.T) {
		w := newWatchActFixture(t)
		p := uuid.New()
		act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
		w.fault(nil, func(n int) bool { return n == 2 })
		rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if err != nil || rep.Claims != 1 || rep.Deliveries[0].Phase != holdNoticePhaseClaimed || len(w.sender.all()) != 1 {
			t.Fatalf("rep = %+v err = %v sends = %d, want one send left claimed", rep, err, len(w.sender.all()))
		}
		if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || ph[holdNoticePhaseSent] != 0 {
			t.Fatalf("phases = %v, want only the claim", ph)
		}
		if !strings.Contains(w.log.String(), "outcome append failed") {
			t.Fatalf("no outcome WARN: %s", w.log.String())
		}
	})
}

// A detached delivery that cannot run logs a WARN and leaves the act for the
// sweep. Counterfactual: discard the error -> no WARN.
func TestWatchActNotice_DetachedDeliveryUnavailableLogged(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	watchCrewSendReady = func(*Server) bool { return false }
	w.s.startWatchActNoticeDelivery(context.Background(), act)
	w.s.waitWatchActNotices()
	if !strings.Contains(w.log.String(), "detached delivery failed; the sweep retries it") {
		t.Fatalf("no detached WARN: %s", w.log.String())
	}
	if len(w.aud.rows(p, CategoryWatchActNotice)) != 0 {
		t.Fatal("an unavailable detached delivery claimed")
	}
}

// The sweep loop runs a boot tick, then one per interval, until its context
// ends: the act is sent once, settled on a later tick, and an all-settled tick
// reads no notices. A cancelled context returns before any tick.
// Counterfactual: return after the boot tick -> the read count stalls at 2.
func TestWatchActNoticeSweep_LoopTicksUntilCancelled(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	reads := func() int {
		w.seq.mu.Lock()
		defer w.seq.mu.Unlock()
		return w.seq.calls
	}
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	w.s.runWatchActNoticeSweep(cancelled, time.Millisecond)
	if n := reads(); n != 0 {
		t.Fatalf("a cancelled sweep read %d pages", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.s.runWatchActNoticeSweep(ctx, time.Millisecond); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for reads() < 6 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("the sweep loop stalled at %d reads", reads())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep loop did not return after cancel")
	}
	if n := len(w.sender.all()); n != 1 {
		t.Fatalf("sends = %d, want exactly 1 across ticks", n)
	}
}

// watchActSeqInject appends extra rows to each read of its first category.
type watchActSeqInject struct {
	inner audit.SequenceReader
	extra map[string][]*audit.Entry
}

func (r watchActSeqInject) ReadAfterSequence(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
	page, err := r.inner.ReadAfterSequence(ctx, p)
	if err != nil {
		return nil, err
	}
	return append(page, r.extra[p.Categories[0]]...), nil
}

// A tick skips a nil or run-less notice row and an undecodable one, settles a
// returned row that is not a watch act without delivering, and still sends the
// real act's notice. Counterfactual: drop the RunID check -> a nil
// dereference panic.
func TestWatchActNoticeSweep_SkipsMalformedRows(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	w.aud.seed(t, p, CategoryWatchActNotice, w.clock().Add(-time.Hour), runDispatchHoldSystemActor, "not an object")
	const runless = 1_000_000
	w.s.cfg.AuditSequence = watchActSeqInject{inner: w.seq, extra: map[string][]*audit.Entry{
		watchActCategories[0]:  {{Sequence: runless, Category: CategoryMergeQueuePromoted}},
		CategoryWatchActNotice: {nil, {Sequence: runless + 1, Category: CategoryWatchActNotice}},
	}}
	st := newWatchActSweepState()
	tick := w.sweepOnce(st)
	if tick.ReadError || tick.Claims != 1 || !st.settled[runless] || !st.settled[act.Sequence] {
		t.Fatalf("tick = %+v settled = %v, want one claim, the run-less row settled and the sent act settled", tick, st.settled)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want sent", ph)
	}
}

// When one act's fresh pairs fill the tick budget, a later act is deferred to
// the next tick. Counterfactual: drop the budget cap in scheduleNotices ->
// act 2 is delivered past the budget.
func TestWatchActNoticeSweep_BudgetDefersLaterActs(t *testing.T) {
	w := newWatchActFixture(t)
	old := w.clock().Add(-time.Hour)
	first := uuid.New()
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", first, old, "r", append([]uuid.UUID{first}, newRunIDs(noticeTickBudget-1)...))
	second := uuid.New()
	act2 := w.seedAct(t, CategoryStageConcurrencyPromoted, "watch/o/r", second, old, "r", []uuid.UUID{second})
	st := newWatchActSweepState()
	tick := w.sweepOnce(st)
	if tick.Claims != noticeTickBudget || tick.Deferred != 1 || len(w.aud.rows(second, CategoryWatchActNotice)) != 0 {
		t.Fatalf("tick 1 = %+v, want %d claims and the second act deferred", tick, noticeTickBudget)
	}
	w.sweepOnce(st)
	if ph := w.phases(second, act2.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("tick 2 phases = %v, want the deferred act sent", ph)
	}
}

// watchActAppendRefusedFor is a guarded appender that refuses every append
// on one run's chain, as a notice_runs id with no run row would, and counts
// those attempts.
type watchActAppendRefusedFor struct {
	*holdNoticeAudit
	bad      uuid.UUID
	attempts *int
}

func (a watchActAppendRefusedFor) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if p.RunID == a.bad {
		*a.attempts++
		return nil, errHoldFault
	}
	return a.holdNoticeAudit.AppendChainedGuarded(ctx, p, guard)
}

// (12) ClaimAppendFailureParks (#6019 review 792e7751, reworked for #6184):
// a recipient whose run does not exist (its claim append fails and the run
// store answers run.ErrNotFound) is PARKED on the failure ladder: over 9
// ticks a minute apart it is attempted only at ticks 1, 2, 3, 5 and 9 (30 s,
// 1 m, 2 m, 4 m), each attempt counted in Attempts, each park logged once at
// ERROR. The other recipient is sent once. Counterfactual (CF7): delete the
// sweep's parkFailure call -> a claim attempt every tick: RED.
func TestWatchActNoticeSweep_ClaimAppendFailureParks(t *testing.T) {
	w := newWatchActFixture(t)
	p, bad := uuid.New(), uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p, bad})
	attempts := 0
	w.s.cfg.AuditRepo = watchActAppendRefusedFor{holdNoticeAudit: w.aud, bad: bad, attempts: &attempts}
	st := newWatchActSweepState()
	var attemptTicks []int
	totalAttempts := 0
	for i := 1; i <= 9; i++ {
		before := attempts
		tick := w.sweepOnce(st)
		totalAttempts += tick.Attempts
		if attempts > before {
			attemptTicks = append(attemptTicks, i)
		}
		w.advance(time.Minute)
	}
	if want := []int{1, 2, 3, 5, 9}; fmt.Sprint(attemptTicks) != fmt.Sprint(want) {
		t.Fatalf("claim appends on the unappendable chain at ticks %v, want %v (the park ladder)", attemptTicks, want)
	}
	if totalAttempts != 5+1 {
		t.Errorf("tick Attempts total = %d, want 6 (5 parked-pair attempts + 1 send)", totalAttempts)
	}
	if n := strings.Count(w.log.String(), "notice obligation parked"); n != 5 || strings.Count(w.log.String(), "level=ERROR") != 5 {
		t.Errorf("park lines = %d (want 5, one per park, each at ERROR):\n%s", n, w.log.String())
	}
	if st.settled[act.Sequence] {
		t.Error("an owed pair's act settled")
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseSent] != 1 || len(w.sender.all()) != 1 {
		t.Errorf("deliverable recipient phases = %v sends = %d, want sent once", ph, len(w.sender.all()))
	}
}

// A tick whose delivery is unavailable logs a WARN, sends nothing and retries
// the act next tick. Counterfactual: settle the act on the error -> tick 2
// sends nothing.
func TestWatchActNoticeSweep_UnavailableRetriedNextTick(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	watchCrewSendReady = func(*Server) bool { return false }
	st := newWatchActSweepState()
	if tick := w.sweepOnce(st); tick.Claims != 0 || len(w.sender.all()) != 0 || len(st.settled) != 0 {
		t.Fatalf("tick 1 = %+v sends = %d, want nothing", tick, len(w.sender.all()))
	}
	if !strings.Contains(w.log.String(), "delivery unavailable; retried next tick") {
		t.Fatalf("no sweep WARN: %s", w.log.String())
	}
	watchCrewSendReady = func(*Server) bool { return true }
	w.sweepOnce(st)
	if n := len(w.sender.all()); n != 1 {
		t.Fatalf("tick 2 sends = %d, want 1", n)
	}
}

// watchActAppendFlaky is a guarded appender that refuses every append on one
// run's chain while *refusing is true, with a retryable infrastructure error
// (errHoldFault, no identity the classification recognises), and counts the
// refused appends.
type watchActAppendFlaky struct {
	*holdNoticeAudit
	rcpt     uuid.UUID
	refusing *bool
	refused  *int
}

func (a watchActAppendFlaky) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if p.RunID == a.rcpt && *a.refusing {
		*a.refused++
		return nil, errHoldFault
	}
	return a.holdNoticeAudit.AppendChainedGuarded(ctx, p, guard)
}

// #6019 concerns f4e53080 / b60c33ce, reworked for #6184: a RECOVERABLE
// claim append failure (a write outage; the recipient's run exists) parks the
// pair on the ladder at WARN (claim_append_failed, never ERROR) and never
// settles it; once the writes recover, the same sweep goroutine (no restart)
// sends the notice exactly once and the act settles. Counterfactual: treat a
// failed claim append as terminal -> never sent: RED.
func TestWatchActNoticeSweep_TransientClaimFailuresRecover(t *testing.T) {
	w := newWatchActFixture(t)
	p := w.newRun().ID
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	refusing, refused := true, 0
	w.s.cfg.AuditRepo = watchActAppendFlaky{holdNoticeAudit: w.aud, rcpt: p, refusing: &refusing, refused: &refused}
	st := newWatchActSweepState()
	for i := 0; i < 7; i++ {
		w.sweepOnce(st)
		w.advance(time.Minute)
	}
	if refused != 4 || len(w.sender.all()) != 0 || st.settled[act.Sequence] {
		t.Fatalf("refused = %d sends = %d settled = %v; want 4 ladder attempts, nothing sent, the act open",
			refused, len(w.sender.all()), st.settled[act.Sequence])
	}
	logs := w.log.String()
	if strings.Contains(logs, "level=ERROR") || strings.Count(logs, "reason=claim_append_failed") != 4 {
		t.Fatalf("want 4 WARN park lines and no ERROR:\n%s", logs)
	}
	refusing = false
	for i := 0; i < 5 && !st.settled[act.Sequence]; i++ {
		w.advance(time.Minute)
		w.sweepOnce(st)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || ph[holdNoticePhaseSent] != 1 || len(w.sender.all()) != 1 {
		t.Fatalf("after recovery phases = %v sends = %d, want exactly one claim and one send", ph, len(w.sender.all()))
	}
	if !st.settled[act.Sequence] || st.park.size() != 0 {
		t.Errorf("settled = %v park entries = %d, want settled and evicted", st.settled[act.Sequence], st.park.size())
	}
}

// docKey returns the dedupe_key line of a sent document's detail.
func docKey(t *testing.T, raw []byte) string {
	t.Helper()
	var m crewmessage.Message
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	i := strings.LastIndex(m.Payload.Detail, "\ndedupe_key: ")
	if i < 0 {
		t.Fatalf("no dedupe_key line in %q", m.Payload.Detail)
	}
	return m.Payload.Detail[i+len("\ndedupe_key: "):]
}

// (7) DedupeKeyEveryRow (D67 9): the claimed, failed, lease_short, sent and
// refused rows of an obligation carry one key, equal to the document's key
// line. Counterfactual (CF9): include the attempt in the key -> RED.
func TestWatchActNotice_DedupeKeyEveryRow(t *testing.T) {
	w := newWatchActFixture(t)
	p, q := uuid.New(), uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	actQ := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", q, w.clock(), "r", []uuid.UUID{q})
	var docs [][]byte
	calls := 0
	w.setSend(func(ctx context.Context, sp crewmessage.SendParams) (int64, error) {
		calls++
		docs = append(docs, sp.RawMessage)
		switch {
		case strings.Contains(string(sp.RawMessage), q.String()):
			return 0, &crewmessage.SchemaError{}
		case calls == 1:
			return 0, errors.New("mailbox down")
		}
		return w.fakeSend(ctx, sp)
	})
	claimsSeen := 0
	setNoticeLockedHook(t, func(_ context.Context, key string) {
		if key == watchActNoticeKey(act.Sequence, p) {
			if claimsSeen++; claimsSeen == 2 {
				w.advance(100 * time.Second) // the second claim is lease_short
			}
		}
	})
	for i := 0; i < 3; i++ {
		rep, _ := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if d := rep.Deliveries[0]; !d.Due.IsZero() {
			w.mu.Lock()
			w.now = d.Due
			w.mu.Unlock()
		}
	}
	_, _ = w.s.deliverWatchActNotices(context.Background(), actQ, nil, nil)
	for rcpt, seq := range map[uuid.UUID]int64{p: act.Sequence, q: actQ.Sequence} {
		want := watchActNoticeKey(seq, rcpt)
		for _, e := range w.aud.rows(rcpt, CategoryWatchActNotice) {
			var pl watchActNoticePayload
			_ = json.Unmarshal(e.Payload, &pl)
			if pl.DedupeKey != want {
				t.Fatalf("%s row (attempt %d) dedupe_key = %q, want %q", pl.Phase, pl.Attempt, pl.DedupeKey, want)
			}
		}
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 3 || ph[holdNoticePhaseFailed] != 2 || ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("p phases = %v, want 3 claims, 2 failed (send, lease_short), 1 sent", ph)
	}
	if ph := w.phases(q, actQ.Sequence); ph[noticePhaseRefused] != 1 {
		t.Fatalf("q phases = %v, want refused", ph)
	}
	if len(docs) != 3 {
		t.Fatalf("documents sent = %d, want 3 (failed, sent, refused)", len(docs))
	}
	for _, d := range docs {
		k := docKey(t, d)
		if k != watchActNoticeKey(act.Sequence, p) && k != watchActNoticeKey(actQ.Sequence, q) {
			t.Fatalf("document key line %q matches no obligation", k)
		}
	}
}

// seedLegacy seeds a pre-#6184 exhausted obligation: 5 claims + 5 failed of
// class, then the exhausted row, then later claim/failure pairs, all at old.
func (w *watchActFixture) seedLegacy(t *testing.T, rcpt uuid.UUID, act int64, old time.Time, class string, later int) {
	t.Helper()
	pair := func(i int, class string) {
		c := w.seedNotice(t, rcpt, old, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act, Attempt: i})
		w.seedNotice(t, rcpt, old, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Attempt: i, ClaimSequence: c.Sequence, ErrorClass: class})
	}
	for i := 1; i <= 5; i++ {
		pair(i, class)
	}
	w.seedNotice(t, rcpt, old, watchActNoticePayload{Phase: holdNoticePhaseExhausted, ActSequence: act, Attempt: 5})
	for i := 1; i <= later; i++ {
		pair(5+i, holdNoticeErrorClassSend)
	}
}

// (8) LegacyExhaustedReopens (D60 Q2, approval condition C2): a legacy
// send_failed obligation is delivered once due; a legacy message_invalid one
// is refused and nothing is sent; a TERMINAL recipient is delivered, both with
// the exhausted row inside the read window and with 17 later claim/failure
// pairs pushing it out of the 32-row window; a MISSING recipient claims
// nothing, and the sweep parks it with one ERROR. Counterfactuals: restore
// the terminal-recipient refusal (or refuse every legacy obligation, CF5) ->
// the in-window terminal case is refused: RED.
func TestWatchActNotice_LegacyExhaustedReopens(t *testing.T) {
	cases := []struct {
		name     string
		class    string
		terminal bool
		later    int
		want     string
	}{
		{"send_failed delivered", holdNoticeErrorClassSend, false, 0, holdNoticePhaseSent},
		{"message_invalid refused", holdNoticeErrorClassInvalid, false, 0, noticePhaseRefused},
		{"terminal recipient delivered", holdNoticeErrorClassSend, true, 0, holdNoticePhaseSent},
		{"terminal recipient past the window delivered", holdNoticeErrorClassSend, true, 17, holdNoticePhaseSent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWatchActFixture(t)
			r := w.newRun()
			if tc.terminal {
				w.rr.mu.Lock()
				r.State = run.StateSucceeded
				w.rr.mu.Unlock()
			}
			old := w.clock().Add(-3 * time.Hour)
			act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r.ID, old, "r", []uuid.UUID{r.ID})
			w.seedLegacy(t, r.ID, act.Sequence, old, tc.class, tc.later)
			rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
			if err != nil || rep.Deliveries[0].Phase != tc.want {
				t.Fatalf("rep = %+v err = %v, want %s", rep, err, tc.want)
			}
			wantSends := 0
			if tc.want == holdNoticePhaseSent {
				wantSends = 1
			}
			if n := len(w.sender.all()); n != wantSends {
				t.Fatalf("sends = %d, want %d", n, wantSends)
			}
		})
	}
	t.Run("missing recipient parked", func(t *testing.T) {
		w := newWatchActFixture(t)
		gone := uuid.New()
		old := w.clock().Add(-3 * time.Hour)
		act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", gone, old, "r", []uuid.UUID{gone})
		w.seedLegacy(t, gone, act.Sequence, old, holdNoticeErrorClassSend, 0)
		before := w.phases(gone, act.Sequence)[holdNoticePhaseClaimed]
		st := newWatchActSweepState()
		tick := w.sweepOnce(st)
		if tick.Parked != 1 || w.phases(gone, act.Sequence)[holdNoticePhaseClaimed] != before || len(w.sender.all()) != 0 {
			t.Fatalf("tick = %+v, want parked with no claim and no send", tick)
		}
		if logs := w.log.String(); strings.Count(logs, "level=ERROR") != 1 || !strings.Contains(logs, "reason=recipient_missing") {
			t.Fatalf("want one ERROR park line:\n%s", logs)
		}
	})
}

// C2 window independence (D74 item i), watch engine: for each c2Histories
// history the sweep's discovery (the bulk read: the pair's full history)
// and the inline delivery's bounded pre-read fold the same. (a) and (b) are
// refused by both, with no claim and no send; (c) is owed and sent. This runs
// the Go fallback read (the fixture's audit fake has no ObligationReader).
// Counterfactual: drop the pin (watchActNoticeQuery PinPhases nil) -> the
// delivery claims and sends (a) and (b): RED.
func TestWatchActNotice_C2BoundedReadAgreesWithSweep(t *testing.T) {
	for _, h := range c2Histories {
		t.Run(h.name, func(t *testing.T) {
			seedOne := func(w *watchActFixture) (*audit.Entry, uuid.UUID) {
				r := w.newRun()
				old := w.clock().Add(-3 * time.Hour)
				act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r.ID, old, "r", []uuid.UUID{r.ID})
				c2Payloads(h.rows, func(p map[string]any) int64 {
					p["act_sequence"], p["act_category"] = act.Sequence, CategoryMergeQueuePromoted
					return w.aud.seed(t, r.ID, CategoryWatchActNotice, old, runDispatchHoldSystemActor, p).Sequence
				})
				return act, r.ID
			}
			wantSends := 1
			if h.refused {
				wantSends = 0
			}
			// The sweep: discovery folds the full history.
			w := newWatchActFixture(t)
			act, rcpt := seedOne(w)
			claimsBefore := w.phases(rcpt, act.Sequence)[holdNoticePhaseClaimed]
			tick := w.sweepOnce(newWatchActSweepState())
			if n := len(w.sender.all()); n != wantSends || (h.refused && tick.Attempts != 0) {
				t.Fatalf("sweep: sends = %d attempts = %d, want %d sends (refused %v)", n, tick.Attempts, wantSends, h.refused)
			}
			// The inline delivery: the bounded pre-read and the locked read.
			w2 := newWatchActFixture(t)
			act2, rcpt2 := seedOne(w2)
			rep, err := w2.s.deliverWatchActNotices(context.Background(), act2, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := holdNoticePhaseSent
			if h.refused {
				want = noticePhaseRefused
			}
			if len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != want || len(w2.sender.all()) != wantSends {
				t.Fatalf("delivery: %+v sends = %d, want %s with %d sends (the sweep's fold)", rep.Deliveries, len(w2.sender.all()), want, wantSends)
			}
			if h.refused && w2.phases(rcpt2, act2.Sequence)[holdNoticePhaseClaimed] != claimsBefore {
				t.Fatalf("delivery claimed a refused obligation: %v", w2.phases(rcpt2, act2.Sequence))
			}
		})
	}
}

// D74 item iii (watch): an inline caller's claim is in flight when the
// sweep discovers it, and its FAILED outcome lands AFTER discovery. The pair
// is deferred only until the claim's wakeAt (stamp + backoff(1) = 30 s), so
// the first tick after the durable retry_at (+65 s) retries it and sends.
// Counterfactual: defer until stamp + lease (wakeAt = stamp + max(lease,
// backoff)) -> not due at +65 s, nothing sent: RED.
func TestWatchActNoticeSweep_FailureAfterDiscoveryRetriedAtDurableDue(t *testing.T) {
	w := newWatchActFixture(t)
	r := w.newRun()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r.ID, w.clock().Add(-2*time.Minute), "r", []uuid.UUID{r.ID})
	stamp := w.clock()
	claim := w.seedNotice(t, r.ID, stamp, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: 1})
	w.advance(5 * time.Second)
	st := newWatchActSweepState()
	if tick := w.sweepOnce(st); tick.Attempts != 0 || len(w.sender.all()) != 0 {
		t.Fatalf("tick 1 = %+v, sends %d; want no attempt inside the claim's lease", tick, len(w.sender.all()))
	}
	retry := stamp.Add(noticeRetryBackoff(1))
	w.seedNotice(t, r.ID, stamp.Add(6*time.Second), watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act.Sequence, Attempt: 1,
		ClaimSequence: claim.Sequence, ErrorClass: holdNoticeErrorClassSend, RetryAt: &retry})
	w.advance(time.Minute) // stamp + 65 s: the first tick after retry_at
	tick := w.sweepOnce(st)
	if ph := w.phases(r.ID, act.Sequence); ph[holdNoticePhaseSent] != 1 || tick.Claims != 1 {
		t.Fatalf("tick 2 = %+v, phases %v; want the retry sent on the first tick after its retry_at", tick, ph)
	}
}

// D74 item iii (watch): a returned row with an EARLIER retry_at overrides a
// LATER park deadline. r1 is parked until +30 m having seen no rows; an
// inline caller then claims and fails it (retry_at in the past). r2, an
// unparked pair of the same act, pins the bulk-read floor, so the tick reads
// r1's newer rows, drops the park (refresh) and retries r1 at once.
// Counterfactual: refresh never drops -> r1 waits until +30 m: RED.
func TestWatchActNoticeSweep_NewerRowOverridesLaterPark(t *testing.T) {
	w := newWatchActFixture(t)
	r1, r2 := w.newRun(), w.newRun()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r1.ID, w.clock().Add(-2*time.Minute), "r", []uuid.UUID{r1.ID, r2.ID})
	st := newWatchActSweepState()
	key := watchActNoticeKey(act.Sequence, r1.ID)
	st.park.parkUntil(context.Background(), nil, key, noticeParkClaimAppendFailed, w.clock().Add(30*time.Minute), nil)
	st.park.see(key, 0)
	c := w.seedNotice(t, r1.ID, w.clock().Add(-time.Minute), watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: 1})
	w.seedNotice(t, r1.ID, w.clock().Add(-time.Minute), watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act.Sequence, Attempt: 1,
		ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	tick := w.sweepOnce(st)
	if ph := w.phases(r1.ID, act.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("tick = %+v, r1 phases %v; want the newer failed row's earlier retry_at to override the park", tick, ph)
	}
}

// D74 pass 2 item 2 (watch, concern 5d50ac31): an OLDER act A's pair is
// parked until +30 m having seen no rows; a NEWER act B's unparked pair
// (inside its grace) pins the bulk-read floor at B; AFTER B, an inline caller
// claims A's pair and fails it (retry_at +30 s), so the bulk read above B
// returns A's new rows although A is below the floor. Tick 1 (+10 s) reads
// A's full state with its bounded read (limit 32, never the bulk slice),
// drops the stale park and defers A only until its durable retry_at; tick 2
// (+31 s, the first after that retry_at, B still in its grace and still the
// floor) attempts and sends A. Without the control A keeps the +30 m park.
// Counterfactual: classify A without the refresh (no bounded read for a
// below-floor parked pair) -> A's entry stays due +30 m: RED.
func TestWatchActNoticeSweep_BelowFloorParkedActRefreshedFromBoundedRead(t *testing.T) {
	w := newWatchActFixture(t)
	stamped := useNoticeStampAudit(w.holdNoticeFixture)
	pA, pB := w.newRun(), w.newRun()
	a1 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", pA.ID, w.clock().Add(-time.Hour), "r", []uuid.UUID{pA.ID})
	st := newWatchActSweepState()
	keyA := watchActNoticeKey(a1.Sequence, pA.ID)
	st.park.parkUntil(context.Background(), nil, keyA, noticeParkClaimAppendFailed, w.clock().Add(30*time.Minute), nil)
	st.park.see(keyA, 0)
	a2 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", pB.ID, w.clock(), "r", []uuid.UUID{pB.ID})
	t0 := w.clock()
	retry := t0.Add(noticeRetryBackoff(1))
	c := w.seedNotice(t, pA.ID, t0, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: a1.Sequence, Attempt: 1})
	w.seedNotice(t, pA.ID, t0, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: a1.Sequence, Attempt: 1,
		ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend, RetryAt: &retry})
	afters := w.bulkAfters()
	w.advance(10 * time.Second)
	tick := w.sweepOnce(st)
	if len(*afters) != 1 || (*afters)[0] != a2.Sequence-1 {
		t.Fatalf("tick 1 bulk read Afters = %v, want B's floor [%d]", *afters, a2.Sequence-1)
	}
	if tick.Attempts != 0 {
		t.Fatalf("tick 1 = %+v, want no attempt inside A's backoff (and B inside its grace)", tick)
	}
	if e, ok := st.park.lookup(keyA); !ok || !e.due.Equal(retry) {
		t.Fatalf("A's entry = %+v %v, want it refreshed to its durable retry_at %v", e, ok, retry)
	}
	boundedRead := false
	for _, q := range stamped.obligationReads() {
		if q.RunID == pA.ID && q.ActSequence == a1.Sequence && q.Limit == noticeObligationReadLimit {
			boundedRead = true
		}
	}
	if !boundedRead {
		t.Fatal("A's state was not read with its bounded per-obligation read")
	}
	w.advance(21 * time.Second) // t0 + 31 s: the first tick after A's retry_at
	tick = w.sweepOnce(st)
	if len(*afters) != 2 || (*afters)[1] != a2.Sequence-1 {
		t.Fatalf("tick 2 bulk read Afters = %v, want B still the floor", *afters)
	}
	if ph := w.phases(pA.ID, a1.Sequence); ph[holdNoticePhaseSent] != 1 || tick.Claims != 1 {
		t.Fatalf("tick 2 = %+v, A phases %v; want A attempted and sent on the first tick after its retry_at", tick, ph)
	}
}

// watchFailReadAudit fails (and counts) every watch_act_notice read of one
// run's chain: the fallback per-obligation read path.
type watchFailReadAudit struct {
	*holdNoticeAudit
	fail  uuid.UUID
	reads *int
}

func (a watchFailReadAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == CategoryWatchActNotice && runID == a.fail {
		*a.reads++
		return nil, errHoldFault
	}
	return a.holdNoticeAudit.ListForRunByCategory(ctx, runID, category)
}

// D74 pass 2 item 2, the bounded read's failure: a below-floor parked pair
// with a newer bulk row whose bounded read FAILS is parked on the failure
// ladder (read_failed) and records the newer row, so the next tick, with no
// newer row, does not read it again. Counterfactual: drop the see after the
// failed read -> tick 2 reads it again (2 reads): RED.
func TestWatchActNoticeSweep_BelowFloorBoundedReadFailureParks(t *testing.T) {
	w := newWatchActFixture(t)
	reads := 0
	pA, pB := w.newRun(), w.newRun()
	w.s.cfg.AuditRepo = watchFailReadAudit{holdNoticeAudit: w.aud, fail: pA.ID, reads: &reads}
	a1 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", pA.ID, w.clock().Add(-time.Hour), "r", []uuid.UUID{pA.ID})
	st := newWatchActSweepState()
	keyA := watchActNoticeKey(a1.Sequence, pA.ID)
	st.park.parkUntil(context.Background(), nil, keyA, noticeParkClaimAppendFailed, w.clock().Add(30*time.Minute), nil)
	st.park.see(keyA, 0)
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", pB.ID, w.clock(), "r", []uuid.UUID{pB.ID})
	c := w.seedNotice(t, pA.ID, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: a1.Sequence, Attempt: 1})
	failed := w.seedNotice(t, pA.ID, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: a1.Sequence, Attempt: 1,
		ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	w.advance(10 * time.Second)
	if tick := w.sweepOnce(st); tick.Parked != 1 || reads != 1 {
		t.Fatalf("tick 1 = %+v, reads %d; want A's failed bounded read parked", tick, reads)
	}
	if e, _ := st.park.lookup(keyA); e.failures != 2 || e.seen != failed.Sequence || !e.due.Equal(w.clock().Add(noticeRetryBackoff(2))) {
		t.Fatalf("A's entry = %+v, want the ladder's second step recording row %d", e, failed.Sequence)
	}
	if !strings.Contains(w.log.String(), "reason=read_failed") {
		t.Errorf("want a read_failed park line:\n%s", w.log.String())
	}
	w.advance(10 * time.Second)
	w.sweepOnce(st)
	if reads != 1 {
		t.Fatalf("tick 2 read A %d times in all, want 1: no newer row, so no second bounded read", reads)
	}
}

// watchSlowReadAudit fails the notice read of the runs in fail after
// advancing the fixture clock by noticeClaimTimeout: a pre-read that times
// out, on the clock the tick's wall budget reads (no real sleep).
type watchSlowReadAudit struct {
	*holdNoticeAudit
	fail    map[uuid.UUID]bool
	advance func(time.Duration)
}

func (a *watchSlowReadAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == CategoryWatchActNotice && a.fail[runID] {
		a.advance(noticeClaimTimeout)
		return nil, context.DeadlineExceeded
	}
	return a.holdNoticeAudit.ListForRunByCategory(ctx, runID, category)
}

// D74 item v: the two OLDEST fresh pairs' pre-reads time out (30 s each on
// the tick's clock), and a third healthy pair follows them. Tick 1 spends the
// 45 s wall budget on the two (both parked, read_failed) and defers the
// healthy one; tick 2, a minute later, schedules the healthy pair FRESH ahead
// of the two parked retries and sends it. Bound: sent by tick 2.
// Counterfactual: no park on a pre-read failure -> the two stay the oldest
// fresh pairs, fill every tick's wall budget, and the healthy pair is never
// sent: RED.
func TestWatchActNoticeSweep_SlowPreReadFailuresParkAndHealthyProgresses(t *testing.T) {
	w := newWatchActFixture(t)
	bad1, bad2, good := w.newRun(), w.newRun(), w.newRun()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", bad1.ID, w.clock().Add(-2*time.Minute), "r",
		[]uuid.UUID{bad1.ID, bad2.ID, good.ID})
	w.s.cfg.AuditRepo = &watchSlowReadAudit{holdNoticeAudit: w.aud, fail: map[uuid.UUID]bool{bad1.ID: true, bad2.ID: true}, advance: w.advance}
	st := newWatchActSweepState()
	tick := w.sweepOnce(st)
	if tick.Parked != 2 || tick.Deferred != 1 || len(w.sender.all()) != 0 {
		t.Errorf("tick 1 = %+v, sends %d; want the two slow pairs parked and the healthy one deferred", tick, len(w.sender.all()))
	}
	if !strings.Contains(w.log.String(), "reason=read_failed") {
		t.Errorf("want a read_failed park line:\n%s", w.log.String())
	}
	sentBy := 0
	for i := 2; i <= 4 && sentBy == 0; i++ {
		w.advance(WatchActNoticeSweepInterval)
		w.sweepOnce(st)
		if w.phases(good.ID, act.Sequence)[holdNoticePhaseSent] == 1 {
			sentBy = i
		}
	}
	if sentBy != 2 {
		t.Fatalf("healthy pair sent by tick %d (0 = not within 4 ticks), want tick 2", sentBy)
	}
}

// (9) FreshNotStarved (watch): 250 older pairs whose sends fail and are due,
// plus one fresh healthy pair past its 60 s grace: the fresh pair is sent on
// that tick. Counterfactual (CF2a): merge the classes by Order only -> the
// 250 lower-order retries fill all 200 slots: RED.
func TestWatchActNoticeSweep_FreshNotStarved(t *testing.T) {
	w := newWatchActFixture(t)
	old := w.clock().Add(-time.Hour)
	failing := newRunIDs(250)
	a1 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", failing[0], old, "r", failing)
	for _, rcpt := range failing {
		c := w.seedNotice(t, rcpt, old, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: a1.Sequence, Attempt: 1})
		w.seedNotice(t, rcpt, old, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: a1.Sequence, Attempt: 1, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	}
	fresh := uuid.New()
	a2 := w.seedAct(t, CategoryStageConcurrencyPromoted, "watch/o/r", fresh, w.clock().Add(-61*time.Second), "r", []uuid.UUID{fresh})
	w.setSend(func(ctx context.Context, sp crewmessage.SendParams) (int64, error) {
		if !strings.Contains(string(sp.RawMessage), fresh.String()) {
			return 0, errors.New("mailbox down")
		}
		return w.fakeSend(ctx, sp)
	})
	tick := w.sweepOnce(newWatchActSweepState())
	if ph := w.phases(fresh, a2.Sequence); ph[holdNoticePhaseSent] != 1 || tick.Attempts != noticeTickBudget {
		t.Fatalf("tick = %+v fresh phases = %v, want the fresh pair sent within %d attempts", tick, ph, noticeTickBudget)
	}
}

// (10) RetriesNotStarvedByFresh: 250 new fresh obligations before every tick,
// plus one owed retry due with a healed mailbox: the retry is sent within 2
// ticks. Counterfactual (CF2b): noticeTickRetryShare = 0 -> no spill, the
// retry gets 0 slots: RED.
func TestWatchActNoticeSweep_RetriesNotStarvedByFresh(t *testing.T) {
	w := newWatchActFixture(t)
	old := w.clock().Add(-time.Hour)
	r := uuid.New()
	ra := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", r, old, "r", []uuid.UUID{r})
	c := w.seedNotice(t, r, old, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: ra.Sequence, Attempt: 1})
	w.seedNotice(t, r, old, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: ra.Sequence, Attempt: 1, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	st := newWatchActSweepState()
	for i := 0; i < 2 && w.phases(r, ra.Sequence)[holdNoticePhaseSent] == 0; i++ {
		runs := newRunIDs(250)
		w.seedAct(t, CategoryStageConcurrencyPromoted, "watch/o/r", runs[0], w.clock().Add(-2*time.Minute), "r", runs)
		w.sweepOnce(st)
		w.advance(time.Minute)
	}
	if ph := w.phases(r, ra.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("retry phases = %v, want sent within 2 ticks", ph)
	}
}

// (11) WallBudget: a 100 s discovery (the sequence reads) still leaves full
// shares, because the tick starts at EXECUTE; a 46 s first attempt leaves
// exactly one fresh and one retry attempt (each class's first is
// unconditional). Counterfactuals: CF14 (start the tick at discovery) and
// CF13 (no unconditional first attempt) -> RED.
func TestWatchActNoticeSweep_WallBudget(t *testing.T) {
	setup := func(t *testing.T) *watchActFixture {
		w := newWatchActFixture(t)
		old := w.clock().Add(-time.Hour)
		fresh, retry := newRunIDs(3), newRunIDs(3)
		w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", fresh[0], old, "r", fresh)
		ra := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", retry[0], old, "r", retry)
		for _, rc := range retry {
			c := w.seedNotice(t, rc, old, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: ra.Sequence, Attempt: 1})
			w.seedNotice(t, rc, old, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: ra.Sequence, Attempt: 1, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
		}
		return w
	}
	t.Run("slow discovery keeps full shares", func(t *testing.T) {
		w := setup(t)
		w.seq.fail = func(int, audit.SequenceReadParams) error { w.advance(100 * time.Second); return nil }
		if tick := w.sweepOnce(newWatchActSweepState()); tick.Attempts != 6 {
			t.Fatalf("attempts = %d, want 6", tick.Attempts)
		}
	})
	t.Run("46 s at execute start", func(t *testing.T) {
		w := setup(t)
		lockWaitFixture(t, w, 46*time.Second)
		if tick := w.sweepOnce(newWatchActSweepState()); tick.Attempts != 2 || tick.Deferred != 4 {
			t.Fatalf("tick = %+v, want 2 attempts (one per class) and 4 deferred", tick)
		}
	})
}

// watchActOutcomeFail fails every guarded append that is not a claim.
type watchActOutcomeFail struct{ *holdNoticeAudit }

func (a watchActOutcomeFail) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	var pl watchActNoticePayload
	if json.Unmarshal(p.Payload, &pl) == nil && pl.Phase != holdNoticePhaseClaimed {
		return nil, errHoldFault
	}
	return a.holdNoticeAudit.AppendChainedGuarded(ctx, p, guard)
}

// (4) StuckOutcomeAppendCapped: the outcome append always fails; a pass runs
// every fake minute for 180 minutes. Claims land at minutes 0, 2, 4, 6, 10,
// 18, 34, 64, 94, 124 and 154 (gaps max(lease, backoff(n)), capped at 30 m
// from attempt 7), and sends never exceed claims. Counterfactual (CF4): an
// outcome-less retryAt of At + lease -> the gaps stay 2 m: RED.
func TestWatchActNotice_StuckOutcomeAppendCapped(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	w.s.cfg.AuditRepo = watchActOutcomeFail{w.aud}
	var at []int
	for m := 0; m <= 180; m++ {
		rep, _ := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
		if rep.Claims > 0 {
			at = append(at, m)
		}
		w.advance(time.Minute)
	}
	if want := []int{0, 2, 4, 6, 10, 18, 34, 64, 94, 124, 154}; fmt.Sprint(at) != fmt.Sprint(want) {
		t.Fatalf("claims at minutes %v, want %v", at, want)
	}
	if n := len(w.sender.all()); n > len(at) {
		t.Fatalf("sends = %d > claims = %d", n, len(at))
	}
}

// (12) LeaseShortParks: a sweep claim whose lock wait leaves less than
// noticeMinSendWindow writes lease_short, sends nothing and parks the pair
// until its retry_at with one WARN; once due, the next tick sends it.
func TestWatchActNoticeSweep_LeaseShortParks(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	lockWaitFixture(t, w, 100*time.Second)
	st := newWatchActSweepState()
	if tick := w.sweepOnce(st); tick.Parked != 1 || len(w.sender.all()) != 0 {
		t.Fatalf("tick = %+v sends = %d, want parked and nothing sent", tick, len(w.sender.all()))
	}
	if logs := w.log.String(); strings.Count(logs, "reason=lease_short") != 1 || !strings.Contains(logs, "level=WARN") {
		t.Fatalf("want one WARN lease_short park line:\n%s", logs)
	}
	w.advance(time.Minute)
	w.sweepOnce(st)
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want sent once due", ph)
	}
}

// bulkAfters records the After of every bulk notice read.
func (w *watchActFixture) bulkAfters() *[]int64 {
	var afters []int64
	w.seq.fail = func(_ int, p audit.SequenceReadParams) error {
		if p.Categories[0] == CategoryWatchActNotice {
			afters = append(afters, p.After)
		}
		return nil
	}
	return &afters
}

// (12) ParkedActDoesNotPinRead and AllParkedSkipsBulkRead: a parked pair
// (its recipient is missing) of an older act A1 never pins the bulk read's
// floor: with a newer unparked act A2 the recorded After is A2-1 >= A1, and
// with A1 alone no bulk notice read runs. Counterfactual (CF12): the floor
// becomes the lowest open act, ignoring parking -> After = A1-1: RED.
func TestWatchActNoticeSweep_ParkedActDoesNotPinRead(t *testing.T) {
	w := newWatchActFixture(t)
	bad := uuid.New()
	attempts := 0
	w.s.cfg.AuditRepo = watchActAppendRefusedFor{holdNoticeAudit: w.aud, bad: bad, attempts: &attempts}
	a1 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", bad, w.clock().Add(-time.Hour), "r", []uuid.UUID{bad})
	st := newWatchActSweepState()
	if tick := w.sweepOnce(st); tick.Parked != 1 {
		t.Fatalf("tick 1 = %+v, want A1's pair parked", tick)
	}
	afters := w.bulkAfters()
	if tick := w.sweepOnce(st); !tick.BulkReadSkipped || len(*afters) != 0 {
		t.Fatalf("AllParkedSkipsBulkRead: tick = %+v bulk reads = %v, want skipped", tick, *afters)
	}
	p := uuid.New()
	a2 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	w.sweepOnce(st)
	if len(*afters) != 1 || (*afters)[0] != a2.Sequence-1 || (*afters)[0] < a1.Sequence {
		t.Fatalf("bulk read Afters = %v, want [%d] (not A1-1 = %d)", *afters, a2.Sequence-1, a1.Sequence-1)
	}
}

// (12) DurableBackoffDoesNotPinFloor (approval condition C1): an act whose
// only owed pair has failed sends and is inside its durable backoff does not
// pin the floor while newer notice traffic grows: after the tick that folds
// it, the floor is above it (the newer act inside its grace pins instead). Once due it is read per obligation (limit
// 32) and sent. Counterfactual: drop the sweep's deferUntil -> After = A1-1:
// RED.
func TestWatchActNoticeSweep_DurableBackoffDoesNotPinFloor(t *testing.T) {
	w := newWatchActFixture(t)
	stamped := useNoticeStampAudit(w.holdNoticeFixture)
	old := w.clock().Add(-time.Hour)
	p := uuid.New()
	a1 := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, old, "r", []uuid.UUID{p})
	for i := 1; i <= 3; i++ {
		at := w.clock().Add(-time.Duration(4-i) * time.Second)
		c := w.seedNotice(t, p, at, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: a1.Sequence, Attempt: i})
		w.seedNotice(t, p, at, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: a1.Sequence, Attempt: i, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	}
	st := newWatchActSweepState()
	afters := w.bulkAfters()
	w.sweepOnce(st) // folds A1's pair: inside its backoff (2 m)
	for i := 0; i < 2; i++ {
		q := uuid.New()
		w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", q, w.clock(), "r", []uuid.UUID{q}) // newer traffic, inside its grace
		w.advance(10 * time.Second)
		w.sweepOnce(st)
	}
	if len(*afters) != 3 || (*afters)[0] != a1.Sequence-1 || (*afters)[1] < a1.Sequence || (*afters)[2] < a1.Sequence {
		t.Fatalf("bulk read Afters = %v, want A1-1 = %d once, then floors above A1", *afters, a1.Sequence-1)
	}
	w.advance(3 * time.Minute)
	w.sweepOnce(st)
	if ph := w.phases(p, a1.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want sent once due", ph)
	}
	// PerPairReadBounded: every obligation read is floored on its act, names
	// its recipient's chain and is limited to noticeObligationReadLimit.
	reads := stamped.obligationReads()
	if len(reads) == 0 {
		t.Fatal("no per-obligation read recorded")
	}
	for _, q := range reads {
		if q.Limit != noticeObligationReadLimit || q.Category != CategoryWatchActNotice || q.ActSequence <= 0 {
			t.Fatalf("obligation read %+v, want floored on its act with limit %d", q, noticeObligationReadLimit)
		}
		if q.RunID == p && q.ActSequence != a1.Sequence {
			t.Fatalf("p's read floored on %d, want %d", q.ActSequence, a1.Sequence)
		}
	}
}

// --- repository all-stop acts (#6185, ADR-151 D5) ---------------------------

const (
	allStopNoticeStopID = "5d1c0a7e-6185-4c2b-9a11-0000000000a1"
	allStopNoticeActor  = "watch/o/r"
)

// allStopNoticeExpiry is the stop's (original) expiry the fixtures record.
// It carries fractional seconds (6bd0f1e6): a whole-second render would
// drop them, and the parsed notice expiry would no longer equal it.
var allStopNoticeExpiry = time.Date(2026, 12, 3, 9, 30, 0, 750_000_000, time.UTC)

// seedAllStopAct appends an all-stop act BY CONSTRUCTION as a RUN-LESS
// global-chain row: the payload is the real allstop.Event.Payload() shape
// (watch fields set only when watch is true), seeded on the uuid.Nil chain so
// the in-memory sequence reader returns it with a nil RunID (runlessView).
// It returns the run-less view of the row.
func (w *watchActFixture) seedAllStopAct(t *testing.T, category, actor string, ts time.Time, reason string, watch bool, noticeRuns []uuid.UUID) *audit.Entry {
	t.Helper()
	exp := allStopNoticeExpiry
	ev := allstop.Event{Kind: category, Repo: "o/r", StopID: allStopNoticeStopID}
	switch category {
	case allstop.CategoryEngaged:
		ev.Reason, ev.OwnerSubject, ev.OwnerKind, ev.ExpiresAt = reason, actor, string(actorKindForSubject(actor)), &exp
	case allstop.CategoryReleased:
		ev.ReleaserSubject, ev.ReleaserKind, ev.ReleaseBasis = actor, string(actorKindForSubject(actor)), allstop.BasisOwner
		ev.StopReason, ev.Acknowledgment = reason, "ack "+reason
		if watch {
			ev.StopExpiresAt = &exp
		}
	}
	if watch {
		ev.SeatID, ev.SeatGeneration, ev.NoticeRuns = "seat-7", 3, noticeRuns
	}
	raw, err := ev.Payload()
	if err != nil {
		t.Fatalf("all-stop payload: %v", err)
	}
	if !watch && len(noticeRuns) > 0 {
		// A human row carries no notice_runs; inject them to prove the actor
		// gate, not the payload, decides.
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		runs := make([]string, 0, len(noticeRuns))
		for _, id := range noticeRuns {
			runs = append(runs, id.String())
		}
		m["notice_runs"] = runs
		raw, _ = json.Marshal(m)
	}
	return runlessView(w.aud.seed(t, uuid.Nil, category, ts, actor, json.RawMessage(raw)))
}

// noticeRoles returns rcpt's watch_act_notice roles for act.
func (w *watchActFixture) noticeRoles(rcpt uuid.UUID, actSeq int64) map[string]int {
	out := map[string]int{}
	for _, e := range w.aud.rows(rcpt, CategoryWatchActNotice) {
		var p watchActNoticePayload
		if json.Unmarshal(e.Payload, &p) == nil && p.ActSequence == actSeq {
			out[p.Role]++
		}
	}
	return out
}

// detailBody is a notice detail without its dedupe_key line (the only line
// that differs between recipients).
func detailBody(detail string) string {
	if i := strings.LastIndex(detail, "\ndedupe_key: "); i >= 0 {
		return detail[:i]
	}
	return detail
}

// TestWatchActFrom_AllStopRunlessActs (#6185 step 6): a RUN-LESS row is a
// watch act only for the two all-stop categories by a watch actor; its
// recipients are notice_runs only (deduplicated, invalid ids skipped, never
// capped) with role bound for EVERY recipient, the nil uuid included. A
// run-less promotion row, a human engage and a HUMAN release of a
// watch-engaged stop owe nothing (crew.md: only a watch actor's act is a
// watch act). Counterfactuals: drop the all-stop arm of the run-less check ->
// the watch rows are refused; drop the all-stop role case -> the nil-uuid
// recipient reads promoted.
func TestWatchActFrom_AllStopRunlessActs(t *testing.T) {
	w := newWatchActFixture(t)
	a, b := uuid.New(), uuid.New()
	runs := []uuid.UUID{a, b, a, uuid.Nil}
	for _, cat := range []string{allstop.CategoryEngaged, allstop.CategoryReleased} {
		e := w.seedAllStopAct(t, cat, allStopNoticeActor, w.clock(), "stop it", true, runs)
		var m map[string]any
		_ = json.Unmarshal(e.Payload, &m)
		m["notice_runs"] = append(m["notice_runs"].([]any), "not-a-run-id")
		e.Payload, _ = json.Marshal(m)
		act, ok := watchActFrom(e)
		if !ok {
			t.Fatalf("%s: a run-less watch all-stop row is not a watch act", cat)
		}
		if want := []uuid.UUID{a, b, uuid.Nil}; !reflectEqualIDs(act.recipients, want) {
			t.Fatalf("%s: recipients = %v, want notice_runs deduplicated %v", cat, act.recipients, want)
		}
		if act.invalid != 1 {
			t.Fatalf("%s: invalid = %d, want 1", cat, act.invalid)
		}
		for _, r := range act.recipients {
			if got := act.role(r); got != watchActRoleBound {
				t.Fatalf("%s: role(%s) = %q, want bound", cat, r, got)
			}
		}
		if act.stopID != allStopNoticeStopID || act.expiresAt == nil || !act.expiresAt.Equal(allStopNoticeExpiry) {
			t.Fatalf("%s: stop_id=%q expires=%v, want %s and the stop's original expiry", cat, act.stopID, act.expiresAt, allStopNoticeStopID)
		}
		if act.reason != "" {
			t.Fatalf("%s: an all-stop act decoded its reason %q; it must never be carried", cat, act.reason)
		}
	}
	// A run-less promotion row by a watch actor owes nothing.
	promo := runlessView(w.aud.seed(t, uuid.Nil, CategoryMergeQueuePromoted, w.clock(), allStopNoticeActor,
		map[string]any{"notice_runs": []string{a.String()}, "seat_id": "seat-7"}))
	if _, ok := watchActFrom(promo); ok {
		t.Fatal("a run-less promotion row was admitted as a watch act")
	}
	// A human engage and a human release of a watch-engaged stop owe nothing.
	for _, cat := range []string{allstop.CategoryEngaged, allstop.CategoryReleased} {
		e := w.seedAllStopAct(t, cat, "github:captain", w.clock(), "stop it", false, []uuid.UUID{a, b})
		if _, ok := watchActFrom(e); ok {
			t.Fatalf("a human %s row was admitted as a watch act", cat)
		}
		if _, err := w.s.deliverWatchActNotices(context.Background(), e, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(w.sender.all()); n != 0 || len(w.aud.rows(a, CategoryWatchActNotice)) != 0 {
		t.Fatalf("human all-stop rows owed notices: sends = %d", n)
	}
}

func reflectEqualIDs(got, want []uuid.UUID) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// assertAllStopNotice checks one all-stop notice: the closed-vocabulary
// summary, the reason BY REFERENCE, stop_id, the expiry, the rule, the
// dedupe_key last line, evidence exactly [act, recipient], no other run id
// and no reason text.
func assertAllStopNotice(t *testing.T, s holdNoticeSent, act *audit.Entry, rcpt uuid.UUID, summary, rule, reason string, others []uuid.UUID) {
	t.Helper()
	m := s.msg
	if m.Type != crewmessage.TypeNotice || m.SenderRole != crewmessage.RoleWatch || m.RecipientRole != crewmessage.RoleOperator || m.Anchor.RunID != rcpt.String() {
		t.Fatalf("notice to %s: type/roles/anchor = %s/%s/%s/%s", rcpt, m.Type, m.SenderRole, m.RecipientRole, m.Anchor.RunID)
	}
	if m.Payload.Summary != summary {
		t.Fatalf("summary = %q\nwant %q", m.Payload.Summary, summary)
	}
	// The recipient-parsed expiry equals the persisted instant (engage:
	// expires_at; release: the original stop_expires_at), to the nanosecond.
	var shown string
	for _, line := range strings.Split(m.Payload.Detail, "\n") {
		if v, ok := strings.CutPrefix(line, "expires_at: "); ok {
			shown = v
		}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, shown); err != nil || !parsed.Equal(allStopNoticeExpiry) {
		t.Fatalf("notice expires_at %q parses to %v (%v), want the persisted instant %v", shown, parsed, err, allStopNoticeExpiry.Format(time.RFC3339Nano))
	}
	want := "actor: " + allStopNoticeActor +
		"\nreason: by reference: read audit entry " + holdNoticeItoa(act.Sequence) +
		"\nstop_id: " + allStopNoticeStopID +
		"\nexpires_at: " + allStopNoticeExpiry.Format(time.RFC3339Nano) +
		"\nrelease_rule: " + rule +
		"\ndedupe_key: " + watchActNoticeKey(act.Sequence, rcpt)
	if m.Payload.Detail != want {
		t.Fatalf("detail =\n%s\nwant\n%s", m.Payload.Detail, want)
	}
	if len(m.Evidence) != 2 || m.Evidence[0].Kind != crewmessage.EvidenceAuditEntry || m.Evidence[0].Ref != holdNoticeItoa(act.Sequence) ||
		m.Evidence[1].Kind != crewmessage.EvidenceRun || m.Evidence[1].Ref != rcpt.String() {
		t.Fatalf("evidence = %+v, want [audit_entry %d, run %s]", m.Evidence, act.Sequence, rcpt)
	}
	if strings.Contains(s.raw, reason) {
		t.Fatalf("notice to %s carries the reason inline: %s", rcpt, s.raw)
	}
	for _, o := range others {
		if o != rcpt && strings.Contains(s.raw, o.String()) {
			t.Fatalf("notice to %s names another run %s: %s", rcpt, o, s.raw)
		}
	}
	if s.params.Actor.Subject != allStopNoticeActor {
		t.Fatalf("mailbox actor = %+v, want the seat subject", s.params.Actor)
	}
}

// TestWatchActNotice_AllStopEngageContent (#6185 step 6, V4 / #6019 T4): every
// bound run's engage notice carries the reason BY REFERENCE, never inline
// (the reason names a foreign run), plus stop_id, expires_at and the watch
// release rule; evidence is exactly [act, recipient]; each claim row records
// role bound. Counterfactual: route all-stop acts through the promotion text
// -> no stop_id, expiry or rule.
func TestWatchActNotice_AllStopEngageContent(t *testing.T) {
	w := newWatchActFixture(t)
	foreign := uuid.New()
	bound := newRunIDs(3)
	reason := "SECRET-REASON freeze while run " + foreign.String() + " is investigated"
	act := w.seedAllStopAct(t, allstop.CategoryEngaged, allStopNoticeActor, w.clock(), reason, true, bound)
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	got := w.sentTo()
	if len(got) != len(bound) {
		t.Fatalf("notices reached %d runs, want %d", len(got), len(bound))
	}
	summary := "watch act watch_all_stop_engage: repository all stop " + allStopNoticeStopID + " binds this run's repository (seat seat-7)"
	for _, rcpt := range bound {
		if len(got[rcpt.String()]) != 1 {
			t.Fatalf("run %s got %d notices, want 1", rcpt, len(got[rcpt.String()]))
		}
		assertAllStopNotice(t, got[rcpt.String()][0], act, rcpt, summary, allStopReleaseRuleWatch, "SECRET-REASON", append([]uuid.UUID{foreign}, bound...))
		if roles := w.noticeRoles(rcpt, act.Sequence); roles[watchActRoleBound] != 2 || len(roles) != 1 {
			t.Fatalf("run %s notice rows roles = %v, want claimed + sent with role bound", rcpt, roles)
		}
	}
}

// TestWatchActNotice_AllStopReleaseContent: a watch release's notice carries
// the stop's ORIGINAL expiry (stop_expires_at; the release row has no
// expires_at) and the release statement, reason by reference.
// Counterfactual: read the release's expiry from expires_at -> "none
// recorded".
func TestWatchActNotice_AllStopReleaseContent(t *testing.T) {
	w := newWatchActFixture(t)
	bound := newRunIDs(2)
	act := w.seedAllStopAct(t, allstop.CategoryReleased, allStopNoticeActor, w.clock(), "SECRET-REASON thaw", true, bound)
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	got := w.sentTo()
	summary := "watch act watch_all_stop_release: repository all stop " + allStopNoticeStopID + " was released by the watch (seat seat-7)"
	for _, rcpt := range bound {
		if len(got[rcpt.String()]) != 1 {
			t.Fatalf("run %s got %d notices, want 1", rcpt, len(got[rcpt.String()]))
		}
		assertAllStopNotice(t, got[rcpt.String()][0], act, rcpt, summary, watchAllStopReleasedRule, "SECRET-REASON", bound)
	}
}

// TestWatchActNotice_AllStopEveryRecipient: 250 bound runs each get exactly
// one notice in one inline pass: the audience is never capped.
func TestWatchActNotice_AllStopEveryRecipient(t *testing.T) {
	w := newWatchActFixture(t)
	bound := newRunIDs(250)
	act := w.seedAllStopAct(t, allstop.CategoryEngaged, allStopNoticeActor, w.clock(), "r", true, bound)
	rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := w.sentTo()
	if len(got) != 250 || rep.Claims != 250 {
		t.Fatalf("notices reached %d runs (claims %d), want 250", len(got), rep.Claims)
	}
	for _, rcpt := range bound {
		if len(got[rcpt.String()]) != 1 {
			t.Fatalf("run %s got %d notices, want exactly 1", rcpt, len(got[rcpt.String()]))
		}
	}
}

// TestWatchActNoticeSweep_AllStopActRebuiltAfterRestart: the inline pass
// fails one recipient's send; a FRESH sweep state (a restart: nothing in
// memory) derives the owed pair from the run-less act row alone and sends it
// with the same summary and detail (bar the dedupe_key line) the inline pass
// sent the others. Counterfactual: leave the all-stop categories out of
// watchActCategories -> the sweep never reads the act and the pair stays owed.
func TestWatchActNoticeSweep_AllStopActRebuiltAfterRestart(t *testing.T) {
	w := newWatchActFixture(t)
	bound := newRunIDs(3)
	act := w.seedAllStopAct(t, allstop.CategoryEngaged, allStopNoticeActor, w.clock(), "r", true, bound)
	w.sender.fail = 1
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	sent := w.sentTo()
	var owed uuid.UUID
	for _, r := range bound {
		if len(sent[r.String()]) == 0 {
			owed = r
		}
	}
	if owed == uuid.Nil || len(sent) != 2 {
		t.Fatalf("inline pass sent %d, want 2 with one owed", len(sent))
	}
	w.advance(10 * time.Minute)
	tick := w.sweepOnce(newWatchActSweepState())
	got := w.sentTo()[owed.String()]
	if len(got) != 1 || tick.Claims != 1 {
		t.Fatalf("restarted sweep: owed run got %d notices (claims %d), want 1", len(got), tick.Claims)
	}
	ref := w.sentTo()[bound[0].String()][0]
	if owed == bound[0] {
		ref = w.sentTo()[bound[1].String()][0]
	}
	if got[0].msg.Payload.Summary != ref.msg.Payload.Summary || detailBody(got[0].msg.Payload.Detail) != detailBody(ref.msg.Payload.Detail) {
		t.Fatalf("rebuilt notice differs:\n%q / %q\nwant\n%q / %q", got[0].msg.Payload.Summary, got[0].msg.Payload.Detail,
			ref.msg.Payload.Summary, ref.msg.Payload.Detail)
	}
	if ph := w.phases(owed, act.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("owed run phases = %v, want sent", ph)
	}
}

// watchActSeqRecorder records every sequence read's params.
type watchActSeqRecorder struct {
	inner  audit.SequenceReader
	mu     sync.Mutex
	params []audit.SequenceReadParams
}

func (r *watchActSeqRecorder) ReadAfterSequence(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
	r.mu.Lock()
	r.params = append(r.params, p)
	r.mu.Unlock()
	return r.inner.ReadAfterSequence(ctx, p)
}

// TestWatchActNoticeSweep_AllStopOldActBeyondAnyWindow (C2): an all-stop act
// a year old, followed by more than one page of other audit rows, is still
// owed: the act read starts at sequence 0 with every registered category,
// both all-stop ones included, and no lookback. Counterfactual: leave the
// all-stop categories out of the registry -> the old act is never seen.
func TestWatchActNoticeSweep_AllStopOldActBeyondAnyWindow(t *testing.T) {
	w := newWatchActFixture(t)
	rec := &watchActSeqRecorder{inner: w.seq}
	w.s.cfg.AuditSequence = rec
	old := uuid.New()
	act := w.seedAllStopAct(t, allstop.CategoryEngaged, allStopNoticeActor, w.clock().Add(-365*24*time.Hour), "r", true, []uuid.UUID{old})
	for i := 0; i < watchActNoticeSweepPageLimit+5; i++ {
		p := uuid.New()
		w.seedNotice(t, p, w.clock(), watchActNoticePayload{Phase: holdNoticePhaseSent, ActSequence: 1 << 40, CrewSequence: 1})
		w.aud.seed(t, p, CategoryMergeQueuePromoted, w.clock(), "user:alice", map[string]any{"notice_runs": []string{}})
	}
	w.sweepOnce(newWatchActSweepState())
	if got := w.sentTo()[old.String()]; len(got) != 1 {
		t.Fatalf("the year-old all-stop act's recipient got %d notices, want 1", len(got))
	}
	if ph := w.phases(old, act.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want sent", ph)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	first := rec.params[0]
	cats := map[string]bool{}
	for _, c := range first.Categories {
		cats[c] = true
	}
	if first.After != 0 || !cats[allstop.CategoryEngaged] || !cats[allstop.CategoryReleased] {
		t.Fatalf("first act read = %+v, want After 0 with both all-stop categories", first)
	}
}

// TestWatchActNotice_AllStopInventoryFold (approval condition 6): the
// rollback NOTICE INVENTORY classifies each (act, recipient) with the
// engine's own fold over the WHOLE history: SENT and REFUSED are terminal,
// everything else is OWED (no row, a live claim, an expired lease, a failed
// row). A refused obligation stays refused even when a later failed row
// follows. The manual-send list is exactly the owed set.
func TestWatchActNotice_AllStopInventoryFold(t *testing.T) {
	w := newWatchActFixture(t)
	t0 := w.clock().Add(-time.Hour)
	cases := []struct {
		name string
		rows []watchActNoticePayload
		at   []time.Time
		want string
	}{
		{name: "no row", want: "owed"},
		{name: "claimed, lease live", rows: []watchActNoticePayload{{Phase: holdNoticePhaseClaimed, Attempt: 1}}, at: []time.Time{w.clock()}, want: "owed"},
		{name: "claimed, lease expired", rows: []watchActNoticePayload{{Phase: holdNoticePhaseClaimed, Attempt: 1}}, at: []time.Time{t0}, want: "owed"},
		{name: "failed", rows: []watchActNoticePayload{{Phase: holdNoticePhaseClaimed, Attempt: 1}, {Phase: holdNoticePhaseFailed, Attempt: 1, ErrorClass: holdNoticeErrorClassSend}},
			at: []time.Time{t0, t0}, want: "owed"},
		{name: "failed then sent", rows: []watchActNoticePayload{{Phase: holdNoticePhaseClaimed, Attempt: 1}, {Phase: holdNoticePhaseFailed, Attempt: 1, ErrorClass: holdNoticeErrorClassSend},
			{Phase: holdNoticePhaseClaimed, Attempt: 2}, {Phase: holdNoticePhaseSent, Attempt: 2, CrewSequence: 9}},
			at: []time.Time{t0, t0, t0.Add(time.Minute), t0.Add(time.Minute)}, want: "sent"},
		{name: "sent", rows: []watchActNoticePayload{{Phase: holdNoticePhaseClaimed, Attempt: 1}, {Phase: holdNoticePhaseSent, Attempt: 1, CrewSequence: 3}},
			at: []time.Time{t0, t0}, want: "sent"},
		{name: "refused", rows: []watchActNoticePayload{{Phase: holdNoticePhaseClaimed, Attempt: 1}, {Phase: noticePhaseRefused, Attempt: 1, ErrorClass: holdNoticeErrorClassInvalid}},
			at: []time.Time{t0, t0}, want: "refused"},
		{name: "refused then latest failed", rows: []watchActNoticePayload{{Phase: holdNoticePhaseClaimed, Attempt: 1}, {Phase: noticePhaseRefused, Attempt: 1, ErrorClass: holdNoticeErrorClassInvalid},
			{Phase: holdNoticePhaseClaimed, Attempt: 2}, {Phase: holdNoticePhaseFailed, Attempt: 2, ErrorClass: holdNoticeErrorClassSend}},
			at: []time.Time{t0, t0, t0.Add(time.Minute), t0.Add(time.Minute)}, want: "refused"},
	}
	recipients := newRunIDs(len(cases))
	act := w.seedAllStopAct(t, allstop.CategoryEngaged, allStopNoticeActor, t0.Add(-time.Minute), "r", true, recipients)
	var wantOwed []uuid.UUID
	for i, tc := range cases {
		var claim int64
		for j, p := range tc.rows {
			p.ActSequence, p.ActCategory = act.Sequence, allstop.CategoryEngaged
			if p.Phase != holdNoticePhaseClaimed {
				p.ClaimSequence = claim
			}
			e := w.seedNotice(t, recipients[i], tc.at[j], p)
			if p.Phase == holdNoticePhaseClaimed {
				claim = e.Sequence
			}
		}
		if tc.want == "owed" {
			wantOwed = append(wantOwed, recipients[i])
		}
	}
	inventory := func(rcpt uuid.UUID) string {
		st := watchActNoticeStateOf(w.aud.rows(rcpt, CategoryWatchActNotice), act.Sequence)
		switch {
		case st.sent:
			return "sent"
		case st.refused:
			return "refused"
		case st.owed():
			return "owed"
		}
		return "?"
	}
	var manual []uuid.UUID
	for i, tc := range cases {
		got := inventory(recipients[i])
		if got != tc.want {
			t.Fatalf("%s: inventory = %s, want %s", tc.name, got, tc.want)
		}
		if got == "owed" {
			manual = append(manual, recipients[i])
		}
	}
	if !reflectEqualIDs(manual, wantOwed) {
		t.Fatalf("manual-send list = %v, want exactly the owed set %v", manual, wantOwed)
	}
}

// The page must start on commit, even if the parent has gone away or the
// entire recipient lane is stalled. Count registrations before deduplication.
func TestWatchActNotice_AllStopPageTrigger(t *testing.T) {
	for _, n := range []int{0, 1} {
		t.Run(fmt.Sprintf("recipients=%d", n), func(t *testing.T) {
			f := newWatchPagePG(t)
			runs := f.runs.createRunsIn(t, watchAllStopPGRepo, n, nil, run.StateRunning)
			act := f.pageEngage(nil, f.s.nowFunc().Add(time.Minute), runs...).Entry
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if n == 0 {
				cancel()
			}

			var starts, dispatches atomic.Int32
			setVar(t, &watchActPageDispatch, func(e *audit.Entry) {
				dispatches.Add(1)
				if e != act {
					t.Errorf("unexpected page dispatch: %+v", e)
				}
			})
			prevStart, prevDeadline, prevSend := watchPageRegistered, noticeAfterSendDeadline, watchCrewSend
			page, recipient := make(chan struct{}, 1), make(chan struct{}, 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(func() {
				unblock()
				f.drain()
				watchPageRegistered, noticeAfterSendDeadline, watchCrewSend = prevStart, prevDeadline, prevSend
			})
			watchPageRegistered = func(context.Context) { starts.Add(1) }
			noticeAfterSendDeadline = func(_ context.Context, key string) {
				if key == fmt.Sprintf("all-stop:%d:engage", act.Sequence) {
					page <- struct{}{}
					<-release
				}
			}
			watchCrewSend = func(s *Server, ctx context.Context, p crewmessage.SendParams) (int64, error) {
				select {
				case recipient <- struct{}{}:
				case <-release:
				}
				<-release
				return prevSend(s, ctx, p)
			}
			await := func(ch <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(timescale.D(5 * time.Second)):
					t.Fatalf("%s stalled", what)
				}
			}
			returned := make(chan struct{})
			go func() {
				f.s.startWatchActNoticeDelivery(ctx, act)
				close(returned)
			}()
			await(returned, "detached dispatch")
			cancel()
			if starts.Load() != 1 || dispatches.Load() != 1 {
				t.Fatalf("at return: dispatches=%d registrations=%d, want one each", dispatches.Load(), starts.Load())
			}
			drained := make(chan struct{})
			go func() { f.drain(); close(drained) }()
			if n != 0 {
				await(recipient, "recipient")
			}
			await(page, "independent page")
			if f.count("SELECT count(*) FROM audit_entries WHERE category=$1 AND sequence=$2", allstop.CategoryEngaged, act.Sequence) != 1 {
				t.Fatal("engagement missing at send")
			}
			select {
			case <-drained:
				t.Fatal("drain returned with send blocked")
			default:
			}
			unblock()
			await(drained, "dual drain")
			// Pin dispatch itself, independently of the page worker's source
			// validation and the store's suppression of duplicate claims.
			human, releaseAct, promotion, missingActor := *act, *act, *act, *act
			subj := "github:human"
			human.ActorSubject = &subj
			releaseAct.Category = allstop.CategoryReleased
			promoted := f.runs.createRunsIn(t, watchAllStopPGRepo, 1, nil, run.StateRunning)[0]
			promotion.Category, promotion.RunID = CategoryMergeQueuePromoted, &promoted
			missingActor.ActorSubject = nil
			for _, other := range []*audit.Entry{&human, &releaseAct, &promotion, &missingActor, nil} {
				f.s.startWatchActNoticeDelivery(ctx, other)
				f.drain()
			}
			tick := f.s.sweepWatchActNotices(t.Context(), newWatchActSweepState())
			f.drain()
			if tick.ReadError || tick.Acts != 1 || dispatches.Load() != 1 || starts.Load() != 1 || len(f.pageEntries(allstop.CategoryWatchPage)) != 2 || len(f.pageEntries(crewmessage.CategorySent)) != 1 {
				t.Fatalf("after replay: tick=%+v dispatches=%d starts=%d, want one page and one claim/outcome", tick, dispatches.Load(), starts.Load())
			}
		})
	}
}
