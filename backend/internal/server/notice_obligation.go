package server

// notice_obligation.go is the SHARED NOTICE-OBLIGATION MODEL (#6184) every
// mandatory-notice engine cites: the watch act notices (watch_act_notice.go,
// #6019) and the dispatch-hold notices (run_dispatch_hold_notice.go, #5714).
// It replaces the attempt-count terminal (holdNoticeMaxAttempts, exhausted)
// with three states.
//
// STATES. An obligation is OWED (never claimed, a claim with no outcome, or a
// recoverable failure under capped backoff), SENT (a sent row: terminal) or
// REFUSED (a refused row: terminal). Only message_invalid is refused
// (noticeErrorTerminal); the engine logs it at ERROR and never retries it.
// Every other failure stays owed: after FAILED attempt n the next claim is
// admitted from that claim's stamp + noticeRetryBackoff(n), which is 30 s,
// 1 m, 2 m, 4 m, 8 m, 16 m and then the noticeRetryBackoffCap (30 m) from
// attempt 7 on. It is never zero and never terminal.
//
// DELIVERY CONTRACT: at-least-once, with a stable dedupe_key. The bound is on
// CLAIMS, and each claim makes at most one send. After attempt n:
//
//	(a) a recorded failed outcome (a send error, or a deadline or ack loss
//	    after the mailbox committed) is next claimable at
//	    stamp + noticeRetryBackoff(n);
//	(b) an outcome-less claim (an outcome-append failure, or a crash between
//	    send and outcome) is next claimable at
//	    stamp + max(holdNoticeClaimLease, noticeRetryBackoff(n)): 2, 2, 2, 4,
//	    8, 16 and then 30 minutes;
//	(c) a successful outcome landing after a re-claim needs clock skew above
//	    noticeSendMargin, or a commit acknowledged after its deadline (the
//	    outcome deadline is noticeOutcomeDeadline = min(now + 30 s,
//	    stamp + lease)); it is spaced as (b).
//
// The steady worst case is one claim per 30 minutes per obligation (48 a
// day), at most 2 audit rows per claim. Every claim and outcome row carries
// the obligation's dedupe_key (watchActNoticeKey, holdNoticeKey), also written
// into the notice's detail (noticeDetailWithKey), so a recipient can drop a
// duplicate. A key never includes the attempt; its format is not a contract.
//
// LEASE RULE. The claim's STAMP is its row timestamp, taken before the
// run-row lock is requested. Every other claimant reads the claim's lease
// from that stamp, so the sender's deadline derives from it too: the send
// context ends at the ABSOLUTE instant noticeSendDeadline = stamp + lease -
// noticeSendMargin (context.WithDeadline), and noticeSendBudget = that
// deadline - now. A sender whose
// budget is below noticeMinSendWindow (10 s: a send shorter than that is
// more likely to time out after the mailbox committed than to deliver)
// writes a failed lease_short row and does not send. The window is checked
// again immediately before the mailbox call (noticeSendWindowOpen), so a
// pause after the first check cannot start a send shorter than the minimum.
// A lock wait therefore shortens the send, never the lease.
//
// ATTEMPT UNDER THE LOCK. noticeClaim derives the attempt from the LOCKED
// read through audit.GuardedStampAppender: the persisted attempt is the
// locked claims+1. A repository without the capability (test fakes) falls
// back to AppendChainedGuarded with the pre-read attempt plus the compare
// "locked claims+1 != attempt loses the claim", so either way the persisted
// attempt equals the locked claims+1.
//
// READ BOUND. A per-obligation read (noticeObligationRows) returns the newest
// noticeObligationReadLimit (32) rows above the act (16 claim/outcome pairs:
// the newest attempt and its outcome) PLUS the newest exhausted row and the
// newest failed row wherever they lie (noticePinPhases), at most 34 rows. The
// fold derives claims from the highest attempt seen, so a newest-K read still
// yields the next attempt.
//
// LEGACY (D60 Q2). A pre-#6184 exhausted row reopens the obligation: it folds
// REFUSED only when the obligation's newest failed outcome is message_invalid,
// else OWED. Terminal recipients are notified as today (no terminal-recipient
// refusal). The fold reads only two history-wide facts, "an exhausted row
// exists" and "the newest failed class", and every obligation read (the bulk
// sweep read, the bounded pre-read and the locked read) carries both pinned
// rows, so a full and a bounded read fold the same result whatever the 32-row
// window holds. That includes the mixed-version history an older replica can
// write: a failed message_invalid, then outcome-less claims, then exhausted.
//
// FAIR SCHEDULER. A sweep tick is discovery, then EXECUTE, then settle.
// scheduleNotices orders fresh candidates by Order and retries by Due then
// Order, gives each class its share (noticeTickFreshShare,
// noticeTickRetryShare) plus the other class's unused share, caps the total
// at noticeTickBudget, and interleaves the classes. noticeTick starts at
// EXECUTE: each class's first attempt is unconditional, and no other attempt
// starts once noticeTickWallBudget (45 s on s.nowFunc) has elapsed. Every
// claim attempt spends one unit, won or not.
//
// FAIRNESS BOUND. With k_f fresh and k_r retry attempts started per tick, a
// due retry with D due retries ahead is attempted within ceil((D+1)/k_r)
// completed ticks, a fresh obligation with F ahead within ceil((F+1)/k_f).
// When the attempts finish within the wall budget (instantaneous failures, as
// the tests use), k = the class's share plus spill (at least 100). The SLOW
// case is an assumption, not a test: when one claim attempt takes latency L,
// a tick starts about 45 s / L attempts after its unconditional firsts, split
// between the classes by the interleave, so k is about max(1, 45 s / (2 L))
// and the bound in ticks grows as L does.
//
// PARK CACHE. noticeParkCache holds an in-memory {due, failures} per OWED
// obligation a sweep could not claim (a failed or timed-out pre-read, a
// claim-append failure, lease_short, a missing recipient). parkFailure applies noticeRetryBackoff(consecutive
// failures). A parked key is a retry candidate once due, never fresh. Entries
// are evicted when the obligation is terminal or its act or run settles, and
// pruned each tick, so the cache is bounded by the owed obligations the sweep
// derives. Each park logs exactly one line at a level fixed per reason (WARN;
// ERROR for a missing recipient), never escalated or suppressed by count.
// deferUntil records a DURABLE backoff (a failed row's retry_at) the same
// way, without logging, so an obligation inside its backoff does not pin a
// bulk-read floor (#6184 approval condition C1).
//
// CACHE DEADLINES (D74 item iii, pass 2 item 5). There are two kinds.
//
//   - A DURABLE deadline is derived from the obligation's rows: a watch
//     deferUntil entry, and the wakeAt term of a hold run's settle cache. It
//     never runs past the obligation's wakeAt: an outcome-less claim counts
//     only until stamp + backoff(attempt), the earliest it could become due
//     if its failed outcome lands after the read, never until stamp + lease.
//     An outcome-less claim whose wakeAt has passed while its lease still
//     runs is not cached at all: it is folded again next tick (at most the
//     lease, 2 minutes).
//   - A FAILURE-LADDER park (parkFailure, parkUntil: a failed pre-read or
//     claim append, lease_short, a missing recipient) is due at now +
//     noticeRetryBackoff(failures), up to the 30-minute cap, INDEPENDENT of
//     wakeAt; the hold settle caches the run until the later of the park due
//     and wakeAt.
//
// Each entry records the newest row it was derived from (see). A
// failure-ladder park is overridden only when a tick READS a newer row of the
// obligation (another caller claimed, failed or sent it since); the durable
// state then decides. The hold discovery and the watch covered pairs drop the
// entry (refresh); the hold settle skips it (current); a watch pair parked
// below the bulk-read floor whose newer rows the bulk read returns is read
// with its bounded read and refreshed. A run the hold sweep skips as cached
// reads no rows. The same holds for a parked watch pair whose newer rows the
// tick does not read: the bulk read is skipped, or the rows lie below the
// floor. In those cases an earlier durable retry_at waits for the park's
// due. That delay is bounded by the 30-minute cap. A hold walk that reads the
// run (retryHoldNoticesIfOwed) still retries at the durable due.
//
// DETACHED DRAIN BOUND (approval condition C4). An outcome append runs on its
// own context (noticeOutcomeContext), detached from the caller's cancel and
// bounded by noticeOutcomeDeadline. A detached pass with budget B therefore
// drains within B + noticeOutcomeTimeout.
//
// RESIDUALS. Clock skew: the lease is stamp-relative on the claimant's clock,
// so a replica whose clock leads by more than noticeSendMargin can claim while
// a send is in flight; the tests use one clock. H2 (#6191): under an
// RLS-enforced runtime role the guarded appends and Mailbox.Send set no tenant
// GUC, so tenanted delivery fails and the obligation stays owed and parks;
// latent while the runtime role is a superuser.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// noticePhaseRefused is the terminal phase of an obligation whose notice can
// never be sent (message_invalid).
const noticePhaseRefused = "refused"

// noticeErrorClassLeaseShort is a failed row written instead of a send when
// the claim's remaining lease is below noticeMinSendWindow.
const noticeErrorClassLeaseShort = "lease_short"

// Model constants (#6184 plan step 1).
const (
	// noticeRetryBackoffCap caps noticeRetryBackoff: an awareness notice
	// waits at most 30 minutes after its mailbox recovers.
	noticeRetryBackoffCap = 30 * time.Minute
	// noticeSendMargin is how much earlier than the lease's end a send's
	// deadline falls.
	noticeSendMargin = 30 * time.Second
	// noticeMinSendWindow is the shortest send worth starting.
	noticeMinSendWindow = 10 * time.Second
	// noticeClaimTimeout bounds one claim: the pre-read and the claim append.
	noticeClaimTimeout = 30 * time.Second
	// noticeOutcomeTimeout bounds one outcome append.
	noticeOutcomeTimeout = 30 * time.Second
	// noticeTickFreshShare and noticeTickRetryShare are each class's reserved
	// attempts per tick; noticeTickBudget is their sum.
	noticeTickFreshShare = 100
	noticeTickRetryShare = 100
	noticeTickBudget     = 200
	// noticeTickWallBudget: no attempt but each class's first starts once
	// this much of the execute phase has elapsed.
	noticeTickWallBudget = 45 * time.Second
	// noticeObligationReadLimit bounds a per-obligation read's window.
	noticeObligationReadLimit = 32
)

// noticePinPhases are the phases whose NEWEST row every obligation read also
// returns, outside the window: the two facts the legacy fold reads (C2).
var noticePinPhases = []string{holdNoticePhaseExhausted, holdNoticePhaseFailed}

// errNoticeClaimLost: the claim was refused under the run-row lock (the
// obligation is sent or refused, inside its backoff or lease, or, on the
// fallback path, another claim landed). Nothing was written or sent.
var errNoticeClaimLost = errors.New("notice obligation: claim lost")

// errNoticeClaimUnavailable: no audit repository or no guarded append.
var errNoticeClaimUnavailable = errors.New("notice obligation: needs the audit repository's guarded append")

// noticeClaimLockedHook is a test-only hook run under the run-row lock, after
// the locked read and before the admit decision, on both claim paths.
var noticeClaimLockedHook func(ctx context.Context, key string)

// noticeRetryBackoff is the spacing after FAILED attempt n:
// holdNoticeRetryBackoffBase*2^(n-1), capped at noticeRetryBackoffCap. An
// attempt below 1 is treated as 1: the result is never zero.
func noticeRetryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := holdNoticeRetryBackoffBase
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= noticeRetryBackoffCap {
			return noticeRetryBackoffCap
		}
	}
	return min(d, noticeRetryBackoffCap)
}

// noticeErrorTerminal reports whether a failure class refuses the obligation.
func noticeErrorTerminal(class string) bool { return class == holdNoticeErrorClassInvalid }

// noticeRow is one claim or outcome row of an obligation, normalized from
// either engine's payload (their JSON field names are shared).
type noticeRow struct {
	Sequence      int64
	At            time.Time
	Phase         string
	Attempt       int
	ClaimSequence int64
	CrewSequence  int64
	ErrorClass    string
	RetryAt       time.Time
	DedupeKey     string
}

// noticeRowPayload is the shared subset of both engines' notice payloads.
type noticeRowPayload struct {
	Phase         string     `json:"phase"`
	ActSequence   int64      `json:"act_sequence"`
	Recipient     string     `json:"recipient"`
	Attempt       int        `json:"attempt"`
	ClaimSequence int64      `json:"claim_sequence"`
	CrewSequence  int64      `json:"crew_sequence"`
	ErrorClass    string     `json:"error_class"`
	RetryAt       *time.Time `json:"retry_at"`
	DedupeKey     string     `json:"dedupe_key"`
}

// noticeNewestSequence is the highest sequence among entries (zero: none).
func noticeNewestSequence(entries []*audit.Entry) int64 {
	var n int64
	for _, e := range entries {
		if e != nil && e.Sequence > n {
			n = e.Sequence
		}
	}
	return n
}

// noticeRowsOf normalizes the rows of category for (actSequence, recipient),
// ascending by sequence. recipient "" matches a payload with no recipient (a
// watch act notice, whose recipient is the row's own run).
func noticeRowsOf(entries []*audit.Entry, category string, actSequence int64, recipient string) []noticeRow {
	var out []noticeRow
	for _, e := range entries {
		if e == nil || e.Category != category {
			continue
		}
		var p noticeRowPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.ActSequence != actSequence || p.Recipient != recipient {
			continue
		}
		r := noticeRow{Sequence: e.Sequence, At: e.Timestamp, Phase: p.Phase, Attempt: p.Attempt,
			ClaimSequence: p.ClaimSequence, CrewSequence: p.CrewSequence, ErrorClass: p.ErrorClass, DedupeKey: p.DedupeKey}
		if p.RetryAt != nil {
			r.RetryAt = *p.RetryAt
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out
}

// noticeState is one obligation's protocol state folded from its rows.
type noticeState struct {
	sent         bool
	crewSequence int64
	// claims is the highest attempt seen (an attempt-less claim counts as the
	// next ordinal), so a newest-K read still yields the next attempt.
	claims int
	// pendingClaimAt is the newest claim with no outcome, zero when none.
	pendingClaimAt time.Time
	failed         bool
	// retryAt is the earliest instant a claim is admitted: the latest of each
	// failed claim's stamp + backoff(attempt) (or its row's retry_at) and each
	// outcome-less claim's stamp + max(lease, backoff(attempt)).
	retryAt time.Time
	// wakeAt is the earliest instant the obligation COULD become claimable:
	// retryAt with each outcome-less claim counted from stamp +
	// backoff(attempt), because its failed outcome may still land. A DURABLE
	// cache deadline never runs past it (#6184 D74 item iii); a failure-ladder
	// park may, until a newer row is read (see CACHE DEADLINES).
	wakeAt time.Time
	// newest is the highest row sequence folded: a cache entry recorded at a
	// lower one is stale once a fold returns a newer row.
	newest       int64
	refused      bool
	refusedClass string
	// legacy: a pre-#6184 exhausted row was read (D60 Q2).
	legacy bool
	// lastErrorClass is the newest failed row's error class.
	lastErrorClass string
}

// owed reports whether the obligation is neither sent nor refused.
func (st noticeState) owed() bool { return !st.sent && !st.refused }

// foldNotice folds one obligation's normalized rows (ascending).
func foldNotice(rows []noticeRow) noticeState {
	var st noticeState
	claims := map[int64]noticeRow{}
	outcome := map[int64]bool{}
	var failed []noticeRow
	for _, r := range rows {
		st.newest = max(st.newest, r.Sequence)
		switch r.Phase {
		case holdNoticePhaseClaimed:
			if r.Attempt < 1 {
				r.Attempt = st.claims + 1
			}
			claims[r.Sequence] = r
		case holdNoticePhaseSent:
			st.sent, st.crewSequence = true, r.CrewSequence
			outcome[r.ClaimSequence] = true
		case holdNoticePhaseFailed:
			st.failed = true
			outcome[r.ClaimSequence] = true
			failed = append(failed, r)
			st.lastErrorClass = r.ErrorClass
		case noticePhaseRefused:
			st.refused, st.refusedClass = true, r.ErrorClass
			outcome[r.ClaimSequence] = true
		case holdNoticePhaseExhausted:
			st.legacy = true
		}
		st.claims = max(st.claims, r.Attempt)
	}
	for _, r := range failed {
		due := r.RetryAt
		if due.IsZero() {
			attempt, at := r.Attempt, r.At
			if c, ok := claims[r.ClaimSequence]; ok {
				attempt, at = c.Attempt, c.At
			}
			due = at.Add(noticeRetryBackoff(attempt))
		}
		if due.After(st.retryAt) {
			st.retryAt = due
		}
		if due.After(st.wakeAt) {
			st.wakeAt = due
		}
	}
	for seq, c := range claims {
		if outcome[seq] {
			continue
		}
		if c.At.After(st.pendingClaimAt) {
			st.pendingClaimAt = c.At
		}
		if due := c.At.Add(max(holdNoticeClaimLease, noticeRetryBackoff(c.Attempt))); due.After(st.retryAt) {
			st.retryAt = due
		}
		if wake := c.At.Add(noticeRetryBackoff(c.Attempt)); wake.After(st.wakeAt) {
			st.wakeAt = wake
		}
	}
	if st.legacy && !st.sent && !st.refused && noticeErrorTerminal(st.lastErrorClass) {
		st.refused, st.refusedClass = true, st.lastErrorClass
	}
	return st
}

// noticeClaimAdmits is the claim guard, evaluated under the run-row lock on
// the locked read at the claim's stamp. It refuses only a sent or refused
// obligation or one inside its retryAt; there is no attempt-count clause.
func noticeClaimAdmits(st noticeState, now time.Time) error {
	switch {
	case st.sent, st.refused:
		return errNoticeClaimLost
	case now.Before(st.retryAt):
		return errNoticeClaimLost
	}
	return nil
}

// noticeSendBudget is the send's remaining window from its claim's stamp:
// noticeSendDeadline(stamp) - now. ok is false below noticeMinSendWindow (the
// sender writes lease_short instead of sending).
func noticeSendBudget(stamp, now time.Time) (time.Duration, bool) {
	d := noticeSendDeadline(stamp).Sub(now)
	return d, d >= noticeMinSendWindow
}

// noticeSendWindowOpen reports whether a send may start at now against its
// absolute deadline: deadline - now >= noticeMinSendWindow. Both engines
// check it again IMMEDIATELY before the mailbox call (after the message is
// built and the send context exists), so a pause after noticeSendBudget's
// check cannot start a send with less than the minimum window; below it the
// mailbox is not called and lease_short is recorded (#6184 D74 pass 2 item
// 3).
func noticeSendWindowOpen(deadline, now time.Time) bool {
	return deadline.Sub(now) >= noticeMinSendWindow
}

// errNoticeSendWindowShort: the send window fell below noticeMinSendWindow
// between the budget check and the mailbox call. Nothing was sent.
var errNoticeSendWindowShort = errors.New("notice obligation: send window below the minimum at send time; the mailbox was not called")

// noticeSendDeadline is the send's ABSOLUTE deadline, stamp + lease -
// noticeSendMargin. The send context is bounded by this instant
// (noticeDeadlineContext), never by a duration computed earlier, so a pause
// between the budget check and the send shortens the send and can never move
// its end past the lease (#6184 D74 item ii).
func noticeSendDeadline(stamp time.Time) time.Time {
	return stamp.Add(holdNoticeClaimLease - noticeSendMargin)
}

// noticeAfterSendDeadline is a test-only hook run after a won claim's send
// deadline is fixed and before the send's context is created, on both
// engines.
var noticeAfterSendDeadline func(ctx context.Context, key string)

// noticeDeadlineContext bounds ctx by deadline, an instant on s.nowFunc's
// clock, through context.WithDeadline. The instant is mapped to the wall
// clock when the context is created (time.Now() + deadline - s.nowFunc()),
// so in production (nowFunc = time.Now) it is the deadline itself, and any
// time that passed since the deadline was computed is not added back.
func (s *Server) noticeDeadlineContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, time.Now().Add(deadline.Sub(s.nowFunc())))
}

// noticeOutcomeDeadline is min(now + noticeOutcomeTimeout, stamp + lease): an
// outcome never lands after its claim's lease on the sender's clock.
func noticeOutcomeDeadline(stamp, now time.Time) time.Time {
	d := now.Add(noticeOutcomeTimeout)
	if end := stamp.Add(holdNoticeClaimLease); end.Before(d) {
		return end
	}
	return d
}

// noticeOutcomeContext is the outcome append's context: detached from the
// caller's cancel and bounded by noticeOutcomeDeadline (measured on
// s.nowFunc, applied to the real clock).
func noticeOutcomeContext(ctx context.Context, stamp, now time.Time) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), noticeOutcomeDeadline(stamp, now).Sub(now))
}

// watchActNoticeKey is a watch act notice's dedupe key.
func watchActNoticeKey(actSequence int64, recipient uuid.UUID) string {
	return fmt.Sprintf("%s:%d:%s", CategoryWatchActNotice, actSequence, recipient)
}

// holdNoticeKey is a dispatch-hold notice's dedupe key.
func holdNoticeKey(heldRun uuid.UUID, actSequence int64, recipient string) string {
	return fmt.Sprintf("%s:%s:%d:%s", CategoryRunDispatchHoldNotice, heldRun, actSequence, recipient)
}

// noticeDetailWithKey appends the dedupe_key line to a notice's detail.
func noticeDetailWithKey(detail, key string) string {
	return detail + "\ndedupe_key: " + key
}

// noticeClass is a tick candidate's class.
type noticeClass int

const (
	noticeClassFresh noticeClass = iota
	noticeClassRetry
)

// noticeCandidate is one owed obligation a tick may attempt. Order is the
// engine's age order (lower first); Due is when a retry became due.
type noticeCandidate[T any] struct {
	Class noticeClass
	Order int64
	Due   time.Time
	Item  T
}

// scheduleNotices orders and caps a tick's candidates: fresh by Order,
// retries by Due then Order; slots_r = min(R, retryShare + max(0,
// freshShare - F)) and slots_f symmetrically, at most noticeTickBudget in
// all; then the classes interleave (fresh first).
func scheduleNotices[T any](cands []noticeCandidate[T]) []noticeCandidate[T] {
	var fresh, retry []noticeCandidate[T]
	for _, c := range cands {
		if c.Class == noticeClassRetry {
			retry = append(retry, c)
		} else {
			fresh = append(fresh, c)
		}
	}
	sort.SliceStable(fresh, func(i, j int) bool { return fresh[i].Order < fresh[j].Order })
	sort.SliceStable(retry, func(i, j int) bool {
		if !retry[i].Due.Equal(retry[j].Due) {
			return retry[i].Due.Before(retry[j].Due)
		}
		return retry[i].Order < retry[j].Order
	})
	F, R := len(fresh), len(retry)
	slotsF := min(F, noticeTickFreshShare+max(0, noticeTickRetryShare-R))
	slotsR := min(R, noticeTickRetryShare+max(0, noticeTickFreshShare-F))
	fresh, retry = fresh[:slotsF], retry[:slotsR]
	out := make([]noticeCandidate[T], 0, slotsF+slotsR)
	for i := 0; i < max(slotsF, slotsR); i++ {
		if i < slotsF {
			out = append(out, fresh[i])
		}
		if i < slotsR {
			out = append(out, retry[i])
		}
	}
	if len(out) > noticeTickBudget {
		out = out[:noticeTickBudget]
	}
	return out
}

// noticeTick is one sweep tick's EXECUTE phase. A nil *noticeTick (the inline
// path) is always open and counts nothing.
type noticeTick struct {
	now      func() time.Time
	start    time.Time
	attempts [2]int
}

// newNoticeTick starts a tick's execute phase now: create it AFTER discovery.
func newNoticeTick(now func() time.Time) *noticeTick {
	return &noticeTick{now: now, start: now()}
}

// open reports whether an attempt of class may start: each class's first is
// unconditional; any other only while less than noticeTickWallBudget of the
// execute phase has elapsed.
func (t *noticeTick) open(c noticeClass) bool {
	if t == nil || t.attempts[c] == 0 {
		return true
	}
	return t.now().Sub(t.start) < noticeTickWallBudget
}

// spend records one claim attempt of class (won, lost, append-failed or
// lease_short alike).
func (t *noticeTick) spend(c noticeClass) {
	if t != nil {
		t.attempts[c]++
	}
}

// Attempts is the tick's total claim attempts.
func (t *noticeTick) Attempts() int {
	if t == nil {
		return 0
	}
	return t.attempts[noticeClassFresh] + t.attempts[noticeClassRetry]
}

// runNoticeSchedule executes a scheduled tick: each candidate is attempted
// only while tick.open(its class), spending one unit first. It returns the
// attempted and deferred counts.
func runNoticeSchedule[T any](tick *noticeTick, sched []noticeCandidate[T], attempt func(noticeCandidate[T])) (attempted, deferred int) {
	for _, c := range sched {
		if !tick.open(c.Class) {
			deferred++
			continue
		}
		tick.spend(c.Class)
		attempted++
		attempt(c)
	}
	return attempted, deferred
}

// noticeParkReason is why a sweep parked an owed obligation. Each reason logs
// at one fixed level.
type noticeParkReason string

const (
	noticeParkClaimAppendFailed noticeParkReason = "claim_append_failed"
	noticeParkLeaseShort        noticeParkReason = "lease_short"
	noticeParkRecipientMissing  noticeParkReason = "recipient_missing"
	// noticeParkReadFailed: the obligation's own pre-read failed (or timed
	// out). Parking it stops it spending a fresh slot, and up to
	// noticeClaimTimeout of the tick, every tick (D74 item v).
	noticeParkReadFailed noticeParkReason = "read_failed"
)

// level is the reason's fixed log level: ERROR for a missing recipient, WARN
// otherwise.
func (r noticeParkReason) level() slog.Level {
	if r == noticeParkRecipientMissing {
		return slog.LevelError
	}
	return slog.LevelWarn
}

// noticeParkEntry is one parked obligation. seen is the obligation's newest
// row sequence when the entry was recorded (zero: none known).
type noticeParkEntry struct {
	due      time.Time
	failures int
	seen     int64
}

// noticeParkCache is a sweep's in-memory park state, keyed by dedupe key.
// It is owned by one sweep goroutine and is not safe for concurrent use.
type noticeParkCache struct {
	entries map[string]noticeParkEntry
}

func newNoticeParkCache() *noticeParkCache {
	return &noticeParkCache{entries: map[string]noticeParkEntry{}}
}

// parkFailure records one more consecutive failure for key, parks it until
// now + noticeRetryBackoff(failures), logs exactly one line at reason's level
// and returns the due.
func (c *noticeParkCache) parkFailure(ctx context.Context, logger *slog.Logger, key string, reason noticeParkReason, now time.Time,
	cause error, attrs ...slog.Attr) time.Time {
	e := c.entries[key]
	e.failures++
	e.due = now.Add(noticeRetryBackoff(e.failures))
	c.entries[key] = e
	c.log(ctx, logger, key, reason, e, cause, attrs)
	return e.due
}

// parkUntil parks key until due (a lease_short failed row's retry_at),
// counting one more failure and logging exactly one line at reason's level.
func (c *noticeParkCache) parkUntil(ctx context.Context, logger *slog.Logger, key string, reason noticeParkReason, due time.Time,
	cause error, attrs ...slog.Attr) {
	e := c.entries[key]
	e.failures++
	e.due = due
	c.entries[key] = e
	c.log(ctx, logger, key, reason, e, cause, attrs)
}

// deferUntil records a DURABLE backoff (an owed obligation's retryAt in the
// future) so it does not pin a bulk-read floor (approval condition C1). It
// logs nothing (the failure was logged when its row was written) and counts
// no failure.
func (c *noticeParkCache) deferUntil(key string, due time.Time) {
	e := c.entries[key]
	e.due = due
	c.entries[key] = e
}

func (*noticeParkCache) log(ctx context.Context, logger *slog.Logger, key string, reason noticeParkReason, e noticeParkEntry,
	cause error, attrs []slog.Attr) {
	if logger == nil {
		return
	}
	all := append([]slog.Attr{
		slog.String("dedupe_key", key), slog.String("reason", string(reason)),
		slog.Int("failures", e.failures), slog.Time("due", e.due),
	}, attrs...)
	if cause != nil {
		all = append(all, slog.String("error", cause.Error()))
	}
	logger.LogAttrs(ctx, reason.level(), "notice obligation parked; retried once due", all...)
}

// see records the newest row sequence the entry's deadline was derived from.
func (c *noticeParkCache) see(key string, seen int64) {
	if e, ok := c.entries[key]; ok {
		e.seen = seen
		c.entries[key] = e
	}
}

// refresh drops key's entry when a fold of the obligation's rows holds a row
// newer than the entry was recorded at (newest > seen): a row landed since,
// so its deadline is the fold's, which may be EARLIER than the cached or
// parked one (#6184 D74 item iii). It reports whether it dropped the entry.
func (c *noticeParkCache) refresh(key string, newest int64) bool {
	e, ok := c.entries[key]
	if !ok || newest <= e.seen {
		return false
	}
	delete(c.entries, key)
	return true
}

// lookup returns key's entry.
func (c *noticeParkCache) lookup(key string) (noticeParkEntry, bool) {
	e, ok := c.entries[key]
	return e, ok
}

// current returns key's entry only while it is CURRENT for a read whose
// newest row of the obligation is newest: an entry recorded before a newer
// row landed is stale and is not returned, so the read's durable state
// decides (the refresh rule, without mutating the cache; #6184 D74 item iii).
func (c *noticeParkCache) current(key string, newest int64) (noticeParkEntry, bool) {
	e, ok := c.entries[key]
	if !ok || newest > e.seen {
		return noticeParkEntry{}, false
	}
	return e, true
}

// waiting reports whether key is parked (or deferred) and not yet due: such
// an obligation is neither attempted nor a bulk-read floor.
func (c *noticeParkCache) waiting(key string, now time.Time) bool {
	e, ok := c.entries[key]
	return ok && now.Before(e.due)
}

// evict drops key: its obligation is terminal, claimed, or its act or run
// settled.
func (c *noticeParkCache) evict(key string) { delete(c.entries, key) }

// prune drops every entry keep rejects (an obligation no longer owed) and
// returns how many it dropped.
func (c *noticeParkCache) prune(keep func(key string) bool) int {
	n := 0
	for k := range c.entries {
		if !keep(k) {
			delete(c.entries, k)
			n++
		}
	}
	return n
}

// size is the number of entries.
func (c *noticeParkCache) size() int { return len(c.entries) }

// noticeCandidateClass classifies an OWED obligation for a tick: a parked
// (or deferred) one is a retry, due at the later of its park due and retryAt;
// a never-claimed one is fresh; a claimed one is a retry due at retryAt.
// ready is false while it is not yet due. A grace (watch) is the engine's.
func noticeCandidateClass(st noticeState, park *noticeParkCache, key string, now time.Time) (class noticeClass, due time.Time, ready bool) {
	due = st.retryAt
	if park != nil {
		if e, ok := park.lookup(key); ok {
			if e.due.After(due) {
				due = e.due
			}
			return noticeClassRetry, due, !now.Before(due)
		}
	}
	if st.claims == 0 {
		return noticeClassFresh, now, true
	}
	if due.IsZero() {
		due = now
	}
	return noticeClassRetry, due, !now.Before(due)
}

// noticeObligationRows reads one obligation's newest q.Limit rows above its
// act plus the newest row of each q.PinPhases phase, ascending: through
// read's audit.ObligationReader when it has one (the store and the tx-bound
// reader), else ListForRunByCategory with the same filter, the newest-K cut
// and the pins in Go. The query is validated the same way on both paths.
func noticeObligationRows(ctx context.Context, read audit.ChainReader, q audit.ObligationQuery) ([]*audit.Entry, error) {
	if read == nil {
		return nil, errNoticeClaimUnavailable
	}
	if or, ok := read.(audit.ObligationReader); ok {
		return or.ReadObligationRows(ctx, q)
	}
	if err := audit.ValidateObligationQuery(q); err != nil {
		return nil, err
	}
	all, err := read.ListForRunByCategory(ctx, q.RunID, q.Category)
	if err != nil {
		return nil, err
	}
	var out []*audit.Entry
	for _, e := range all {
		if e == nil || e.Sequence <= q.ActSequence {
			continue
		}
		var p struct {
			ActSequence int64  `json:"act_sequence"`
			Recipient   string `json:"recipient"`
		}
		if json.Unmarshal(e.Payload, &p) != nil || p.ActSequence != q.ActSequence {
			continue
		}
		if q.Recipient != "" && p.Recipient != q.Recipient {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	if len(out) <= q.Limit {
		return out, nil
	}
	cut := len(out) - q.Limit
	var pinned []*audit.Entry
	for _, phase := range q.PinPhases {
		for i := len(out) - 1; i >= 0; i-- {
			var p struct {
				Phase string `json:"phase"`
			}
			if json.Unmarshal(out[i].Payload, &p) == nil && p.Phase == phase {
				if i < cut {
					pinned = append(pinned, out[i])
				}
				break
			}
		}
	}
	out = append(pinned, out[cut:]...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out, nil
}

// noticeRows is noticeObligationRows on the server's audit repository.
func (s *Server) noticeRows(ctx context.Context, q audit.ObligationQuery) ([]*audit.Entry, error) {
	if s.cfg.AuditRepo == nil {
		return nil, errNoticeClaimUnavailable
	}
	return noticeObligationRows(ctx, s.cfg.AuditRepo, q)
}

// noticeClaimSpec is one claim attempt.
type noticeClaimSpec struct {
	// Query names the obligation's rows; Limit 0 means
	// noticeObligationReadLimit.
	Query audit.ObligationQuery
	// Key is the obligation's dedupe key (the locked hook's argument).
	Key string
	// Hint is the pre-read claims count. Only the fallback path uses it: it
	// persists Hint+1 and loses the claim when the locked claims+1 differs.
	Hint int
	// Payload builds the claim row's payload for attempt.
	Payload func(attempt int) any
}

// noticeClaim appends one claim row, deriving its attempt under the run-row
// lock. On a repository with audit.GuardedStampAppender the stamp folds the
// locked read, runs noticeClaimLockedHook, admits at the claim's stamp and
// persists attempt = locked claims+1. Otherwise AppendChainedGuarded persists
// Hint+1 and the guard also loses the claim when locked claims+1 != Hint+1.
// It returns the claim row and its attempt; a refusal is errNoticeClaimLost.
func (s *Server) noticeClaim(ctx context.Context, spec noticeClaimSpec) (*audit.Entry, int, error) {
	if s.cfg.AuditRepo == nil {
		return nil, 0, errNoticeClaimUnavailable
	}
	q := spec.Query
	if q.Limit == 0 {
		q.Limit = noticeObligationReadLimit
	}
	stamp := s.nowFunc().UTC()
	kind, subject := audit.ActorSystem, runDispatchHoldSystemActor
	p := audit.ChainAppendParams{RunID: q.RunID, Timestamp: stamp, Category: q.Category, ActorKind: &kind, ActorSubject: &subject}
	locked := func(ctx context.Context, read audit.ChainReader) (noticeState, error) {
		rows, err := noticeObligationRows(ctx, read, q)
		if err != nil {
			return noticeState{}, err
		}
		st := foldNotice(noticeRowsOf(rows, q.Category, q.ActSequence, q.Recipient))
		if hook := noticeClaimLockedHook; hook != nil {
			hook(ctx, spec.Key)
		}
		return st, nil
	}
	if sa, ok := s.cfg.AuditRepo.(audit.GuardedStampAppender); ok {
		attempt := 0
		e, err := sa.AppendChainedGuardedStamped(ctx, p, func(ctx context.Context, read audit.ChainReader) (json.RawMessage, error) {
			st, err := locked(ctx, read)
			if err != nil {
				return nil, err
			}
			if err := noticeClaimAdmits(st, stamp); err != nil {
				return nil, err
			}
			attempt = st.claims + 1
			return json.Marshal(spec.Payload(attempt))
		})
		if err != nil {
			return nil, 0, err
		}
		return e, attempt, nil
	}
	ga, ok := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	if !ok {
		return nil, 0, errNoticeClaimUnavailable
	}
	attempt := spec.Hint + 1
	raw, err := json.Marshal(spec.Payload(attempt))
	if err != nil {
		return nil, 0, err
	}
	p.Payload = raw
	e, err := ga.AppendChainedGuarded(ctx, p, func(ctx context.Context, read audit.ChainReader) error {
		st, err := locked(ctx, read)
		if err != nil {
			return err
		}
		if err := noticeClaimAdmits(st, stamp); err != nil {
			return err
		}
		if st.claims+1 != attempt {
			return errNoticeClaimLost
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return e, attempt, nil
}
