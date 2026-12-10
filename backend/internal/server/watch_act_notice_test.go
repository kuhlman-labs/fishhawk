package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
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
		out = append(out, e)
		if len(out) == p.Limit {
			break
		}
	}
	return out, nil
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

// B4 (C4): 4 failed attempts past their backoff; caller X pre-reads 4 claims
// and is held by the hook while caller Y claims attempt 5, whose send fails
// (no backoff after attempt 5, and Y's claim has an outcome, so neither lease
// nor backoff refuses X). X's guard must refuse on the attempt count. Then
// exactly 5 claims, and the next pass writes exactly one exhausted row.
// Counterfactual: delete the claims >= holdNoticeMaxAttempts clause INSIDE the
// guard (keep the pre-check) -> X claims a 6th attempt.
func TestWatchActNotice_AttemptBoundUnderConcurrency(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	for i := 1; i <= 4; i++ {
		at := w.clock().Add(-time.Hour + time.Duration(i)*time.Minute)
		c := w.seedNotice(t, p, at, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: i})
		w.seedNotice(t, p, at, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act.Sequence, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	}
	w.setSend(func(context.Context, crewmessage.SendParams) (int64, error) { return 0, errors.New("mailbox down") })
	var fired atomic.Bool
	setWatchActHook(t, func(context.Context, uuid.UUID, int64) {
		if fired.CompareAndSwap(false, true) {
			_, _ = w.s.deliverWatchActNotices(context.Background(), act, nil, nil) // caller Y
		}
	})
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 5 || ph[holdNoticePhaseExhausted] != 0 {
		t.Fatalf("phases = %v, want exactly 5 claims and no exhausted row yet", ph)
	}
	setWatchActHook(t, nil)
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 5 || ph[holdNoticePhaseExhausted] != 1 {
		t.Fatalf("phases = %v, want 5 claims and exactly one exhausted row", ph)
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

// B7: five failed attempts exhaust the obligation: the next pass writes
// exactly one exhausted row and a WARN and sends nothing; a later pass writes
// nothing. Counterfactual: delete the attempt bound (pre-check and guard) -> a
// sixth send.
func TestWatchActNotice_ExhaustedAfterFiveAttempts(t *testing.T) {
	w := newWatchActFixture(t)
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	calls := 0
	w.setSend(func(context.Context, crewmessage.SendParams) (int64, error) {
		calls++
		return 0, errors.New("mailbox down")
	})
	for i := 1; i <= holdNoticeMaxAttempts; i++ {
		if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
			t.Fatal(err)
		}
		w.advance(holdNoticeRetryBackoff(i) + time.Second)
	}
	if calls != holdNoticeMaxAttempts {
		t.Fatalf("send calls = %d, want %d", calls, holdNoticeMaxAttempts)
	}
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if ph := w.phases(p, act.Sequence); calls != holdNoticeMaxAttempts || ph[holdNoticePhaseExhausted] != 1 || ph[holdNoticePhaseClaimed] != holdNoticeMaxAttempts {
		t.Fatalf("after the cap: calls = %d phases = %v; want no sixth send and one exhausted row", calls, ph)
	}
	if !strings.Contains(w.log.String(), "delivery attempts exhausted") {
		t.Fatalf("no exhausted WARN logged: %s", w.log.String())
	}
	w.advance(time.Hour)
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	if ph := w.phases(p, act.Sequence); calls != holdNoticeMaxAttempts || ph[holdNoticePhaseExhausted] != 1 {
		t.Fatalf("a later pass wrote or sent: calls = %d phases = %v", calls, ph)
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

// B9: at most watchActNoticeTickBudget claims per tick; the remainder stays
// owed and the next tick sends it. Counterfactual: delete the budget -> tick
// 1 sends 250.
func TestWatchActNotice_TickBudgetCarriesRemainder(t *testing.T) {
	w := newWatchActFixture(t)
	promoted := uuid.New()
	all := append([]uuid.UUID{promoted}, newRunIDs(249)...)
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", promoted, w.clock().Add(-time.Hour), "r", all)
	st := newWatchActSweepState()
	tick := w.sweepOnce(st)
	if n := len(w.sender.all()); n != watchActNoticeTickBudget || tick.Deferred != 50 {
		t.Fatalf("tick 1 sends = %d deferred = %d, want %d and 50", n, tick.Deferred, watchActNoticeTickBudget)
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

// A committed send whose projection failed counts as sent; a schema-invalid
// document is classified message_invalid; a read failure claims nothing.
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
		if pl.Phase == holdNoticePhaseFailed {
			classes = append(classes, pl.ErrorClass)
		}
	}
	if len(classes) != 1 || classes[0] != holdNoticeErrorClassInvalid {
		t.Fatalf("schema error classes = %v, want [%s]", classes, holdNoticeErrorClassInvalid)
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

// T5: every send runs under a deadline shorter than the claim lease minus the
// stated margin, so a slow sender never outlives its claim. Sender 1 is slow
// past its deadline; sender 2 claims after the lease; at most one send
// completes. Counterfactual: drop the send deadline -> sender 1 completes too
// (two sends).
func TestWatchActNotice_SendDeadlineBeatsLease(t *testing.T) {
	if watchActNoticeSendTimeout != holdNoticeClaimLease-watchActNoticeSendMargin || watchActNoticeSendMargin <= 0 {
		t.Fatalf("send timeout %v is not the lease %v minus a positive margin %v", watchActNoticeSendTimeout, holdNoticeClaimLease, watchActNoticeSendMargin)
	}
	w := newWatchActFixture(t)
	prev := watchActNoticeSendTimeout
	watchActNoticeSendTimeout = 100 * time.Millisecond
	t.Cleanup(func() { watchActNoticeSendTimeout = prev })
	p := uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock(), "r", []uuid.UUID{p})
	var mu sync.Mutex
	calls, completed := 0, 0
	release := make(chan struct{})
	w.setSend(func(ctx context.Context, sp crewmessage.SendParams) (int64, error) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-release:
			}
		}
		mu.Lock()
		completed++
		mu.Unlock()
		return w.fakeSend(ctx, sp)
	})
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		_, _ = w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
	}()
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
	}
	w.advance(holdNoticeClaimLease + time.Second)
	if _, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-done1
	mu.Lock()
	defer mu.Unlock()
	if completed != 1 {
		t.Fatalf("completed sends = %d, want at most one for the attempt", completed)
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
	if st.claims != 1 || st.sent || st.exhausted || !st.failed || !st.pendingClaimAt.IsZero() {
		t.Fatalf("state = %+v, want one failed claim and nothing else", st)
	}
	if want := holdNoticeRetryDue(ts, 1); !st.retryAt.Equal(want) {
		t.Fatalf("retryAt = %v, want attempt 1's %v", st.retryAt, want)
	}
	if err := watchActNoticeClaimAdmits(st, st.retryAt.Add(-time.Second)); !errors.Is(err, errWatchActNoticeClaimLost) {
		t.Fatalf("inside the backoff: err = %v, want errWatchActNoticeClaimLost", err)
	}
	if err := watchActNoticeClaimAdmits(st, st.retryAt); err != nil {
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
// (by the append or by its guard's read), the outcome (the claim's lease then
// decides a retry, so the pass reports claimed) and the exhausted marker.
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
	for name, install := range map[string]func(w *watchActFixture){
		"exhausted append":     func(w *watchActFixture) { w.fault(nil, func(int) bool { return true }) },
		"exhausted guard read": func(w *watchActFixture) { w.s.cfg.AuditRepo = watchActGuardReadFail{w.aud} },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWatchActFixture(t)
			p := uuid.New()
			old := w.clock().Add(-time.Hour)
			act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, old, "r", []uuid.UUID{p})
			for i := 1; i <= holdNoticeMaxAttempts; i++ {
				c := w.seedNotice(t, p, old, watchActNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act.Sequence, Attempt: i})
				w.seedNotice(t, p, old, watchActNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act.Sequence, Attempt: i,
					ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
			}
			install(w)
			rep, err := w.s.deliverWatchActNotices(context.Background(), act, nil, nil)
			if err != nil || rep.Deliveries[0].Phase != "" || len(w.sender.all()) != 0 {
				t.Fatalf("rep = %+v err = %v, want an unrecorded exhaustion and no send", rep, err)
			}
			if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseExhausted] != 0 {
				t.Fatalf("phases = %v, want no exhausted row", ph)
			}
			if !strings.Contains(w.log.String(), "exhausted append failed") {
				t.Fatalf("no exhausted-append WARN: %s", w.log.String())
			}
		})
	}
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
	if tick.ReadError || tick.Claims != 1 || !st.settled[runless] || st.settled[act.Sequence] {
		t.Fatalf("tick = %+v settled = %v, want one claim and only the run-less row settled", tick, st.settled)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want sent", ph)
	}
}

// When one act spends the whole tick budget, a later act is deferred whole to
// the next tick. Counterfactual: drop the per-act budget check -> act 2 is
// delivered past the budget.
func TestWatchActNoticeSweep_BudgetDefersLaterActs(t *testing.T) {
	w := newWatchActFixture(t)
	old := w.clock().Add(-time.Hour)
	first := uuid.New()
	w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", first, old, "r", append([]uuid.UUID{first}, newRunIDs(watchActNoticeTickBudget-1)...))
	second := uuid.New()
	act2 := w.seedAct(t, CategoryStageConcurrencyPromoted, "watch/o/r", second, old, "r", []uuid.UUID{second})
	st := newWatchActSweepState()
	tick := w.sweepOnce(st)
	if tick.Claims != watchActNoticeTickBudget || tick.Deferred != 1 || len(w.aud.rows(second, CategoryWatchActNotice)) != 0 {
		t.Fatalf("tick 1 = %+v, want %d claims and the second act deferred", tick, watchActNoticeTickBudget)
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

// #6019 review 792e7751: a recipient whose run does not exist (its claim
// append fails and the run store answers run.ErrNotFound; a failed claim
// append spends no attempt) is set aside after holdNoticeMaxAttempts
// consecutive sweep passes with one ERROR, so its act settles and later ticks
// neither retry it nor re-read its notices. The other recipient is sent once.
// Counterfactual: drop the set-aside check from the owed set -> the pair is
// retried on every tick and the act never settles: RED.
func TestWatchActNoticeSweep_UnappendableClaimSetAside(t *testing.T) {
	w := newWatchActFixture(t)
	p, bad := uuid.New(), uuid.New()
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p, bad})
	attempts := 0
	w.s.cfg.AuditRepo = watchActAppendRefusedFor{holdNoticeAudit: w.aud, bad: bad, attempts: &attempts}
	st := newWatchActSweepState()
	for i := 0; i < holdNoticeMaxAttempts+3; i++ {
		w.sweepOnce(st)
	}
	if attempts != holdNoticeMaxAttempts {
		t.Errorf("claim appends on the unappendable chain = %d, want %d", attempts, holdNoticeMaxAttempts)
	}
	if !st.settled[act.Sequence] {
		t.Error("the act never settled: the unappendable pair keeps it open")
	}
	if n := strings.Count(w.log.String(), "set aside until restart"); n != 1 {
		t.Errorf("set-aside ERROR logged %d times, want 1:\n%s", n, w.log.String())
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

// watchActRunProbe answers run.ErrNotFound for every run while *missing is
// true, and otherwise defers to the fixture's run repository.
type watchActRunProbe struct {
	*orchestratorRepo
	missing *bool
}

func (r watchActRunProbe) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if *r.missing {
		return nil, run.ErrNotFound
	}
	return r.orchestratorRepo.GetRun(ctx, id)
}

// #6019 concerns f4e53080 / b60c33ce: a RECOVERABLE claim append failure (a
// write outage while reads still work; the recipient's run exists) never sets
// the pair aside. holdNoticeMaxAttempts+2 sweep passes fail the claim append,
// the writes recover, and the same sweep goroutine (no restart) sends the
// notice exactly once. Counterfactual: restore the any-error classification
// (every non-lost append error counts toward the set-aside) -> the pair is
// set aside at the fifth failure and never sent: RED.
func TestWatchActNoticeSweep_TransientClaimFailuresRecover(t *testing.T) {
	w := newWatchActFixture(t)
	p := w.newRun().ID
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	refusing, refused := true, 0
	w.s.cfg.AuditRepo = watchActAppendFlaky{holdNoticeAudit: w.aud, rcpt: p, refusing: &refusing, refused: &refused}
	st := newWatchActSweepState()
	for i := 0; i < holdNoticeMaxAttempts+2; i++ {
		w.sweepOnce(st)
	}
	if refused != holdNoticeMaxAttempts+2 || len(w.sender.all()) != 0 {
		t.Fatalf("refused claim appends = %d, sends = %d; want %d refused and nothing sent during the outage",
			refused, len(w.sender.all()), holdNoticeMaxAttempts+2)
	}
	if st.setAside[watchActPairKey{act: act.Sequence, recipient: p}] || st.settled[act.Sequence] {
		t.Fatal("a recoverable claim append failure set the pair aside or settled the act")
	}
	refusing = false
	for i := 0; i < 3; i++ {
		w.sweepOnce(st)
	}
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || ph[holdNoticePhaseSent] != 1 || len(w.sender.all()) != 1 {
		t.Fatalf("after recovery phases = %v sends = %d, want exactly one claim and one send", ph, len(w.sender.all()))
	}
	if !st.settled[act.Sequence] {
		t.Error("the act did not settle once its notice was sent")
	}
	if strings.Contains(w.log.String(), "set aside until restart") {
		t.Errorf("a recoverable failure logged a set-aside:\n%s", w.log.String())
	}
}

// #6019 concerns f4e53080 / b60c33ce: only CONSECUTIVE missing-recipient
// passes set a pair aside. Three cycles of holdNoticeMaxAttempts-1
// missing-recipient failures, each broken by one retryable failure (the run
// store finds the run), are 12 missing failures and never a set-aside; once
// the writes recover the notice is sent exactly once. Counterfactual: drop
// the count reset in noteDeliveries -> the fifth missing failure sets the
// pair aside and the notice is never sent: RED.
func TestWatchActNoticeSweep_NonConsecutiveFailuresNeverSetAside(t *testing.T) {
	w := newWatchActFixture(t)
	p := w.newRun().ID
	act := w.seedAct(t, CategoryMergeQueuePromoted, "watch/o/r", p, w.clock().Add(-time.Hour), "r", []uuid.UUID{p})
	refusing, refused, missing := true, 0, false
	w.s.cfg.AuditRepo = watchActAppendFlaky{holdNoticeAudit: w.aud, rcpt: p, refusing: &refusing, refused: &refused}
	w.s.cfg.RunRepo = watchActRunProbe{orchestratorRepo: w.rr, missing: &missing}
	st := newWatchActSweepState()
	for cycle := 0; cycle < 3; cycle++ {
		missing = true
		for i := 0; i < holdNoticeMaxAttempts-1; i++ {
			w.sweepOnce(st)
		}
		missing = false
		w.sweepOnce(st)
	}
	if refused != 3*holdNoticeMaxAttempts {
		t.Fatalf("refused claim appends = %d, want %d", refused, 3*holdNoticeMaxAttempts)
	}
	if st.setAside[watchActPairKey{act: act.Sequence, recipient: p}] || strings.Contains(w.log.String(), "set aside until restart") {
		t.Fatalf("non-consecutive missing-recipient failures set the pair aside:\n%s", w.log.String())
	}
	refusing = false
	w.sweepOnce(st)
	if ph := w.phases(p, act.Sequence); ph[holdNoticePhaseSent] != 1 || len(w.sender.all()) != 1 {
		t.Fatalf("after recovery phases = %v sends = %d, want sent exactly once", ph, len(w.sender.all()))
	}
}
