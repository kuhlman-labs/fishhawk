package server

// watch_act_notice.go delivers the MANDATORY NOTICES of a watch act (#6019,
// ADR-151 D2(c) and its mandatory-effects clause): every act the officer of
// the watch commits owes a durable notice to the operator of EVERY run it
// affects.
//
// A WATCH ACT is a row of a registered category (watchActCategories) whose
// actor_subject satisfies watchseat.IsSubject. Both run delivery paths use
// watchActFrom to exclude human and system promotions. The obligation set is the act
// payload's notice_runs, the COMPLETE list of affected run ids (never capped
// or truncated), plus the act's own run.
//
// REPOSITORY ALL-STOP ACTS (#6185, ADR-151 D5). A watch engage or release
// (allstop.CategoryEngaged / CategoryReleased) is a RUN-LESS row on the
// global chain; watchActFrom admits a run-less row for these two categories
// only. Its recipients are notice_runs only (the decision-point audience the
// verb recorded under the record lock), each with role bound. A HUMAN all-stop
// row, including a human release of a watch-engaged stop, is not a watch act
// and owes nothing (crew.md).
//
// Obligations are DERIVED from the act rows, never queued: a crash, a failed
// send or a missed trigger loses nothing, because the sweep finds the act
// again. Per (act_category, act_sequence, recipient run) the SHARED
// notice-obligation model of notice_obligation.go (#6184: OWED / SENT /
// REFUSED, the delivery contract, the lease rule, the read and park bounds,
// the D60 Q2 legacy fold) runs, with rows of the category watch_act_notice on
// the RECIPIENT's chain. Every claim and outcome row carries the obligation's
// dedupe_key (watchActNoticeKey), also written into the notice's detail.
//
//  1. PRE-READ: the obligation's newest noticeObligationReadLimit rows above
//     the act (s.noticeRows), under one noticeClaimTimeout context that also
//     covers the claim. SENT or REFUSED is terminal; a pair inside its retryAt
//     reports Due. A LEGACY pair (a pre-#6184 exhausted row read, folded OWED)
//     first runs GetRun(recipient): run.ErrNotFound claims nothing (the sweep
//     parks it, ERROR); a terminal recipient is notified as any other
//     (approval condition C2: no terminal-recipient refusal).
//  2. CLAIM: noticeClaim, which derives the attempt under the recipient's
//     run-row lock and refuses a sent, refused or not-yet-due obligation
//     (noticeClaimAdmits); there is no attempt-count bound.
//  3. SEND: only after a winning claim, through the watchCrewSend seam, under
//     the ABSOLUTE noticeSendDeadline(claim stamp): the deadline derives from
//     the claim's stamp plus the lease, so a lock wait or any later pause
//     shortens the send, never the lease.
//     Below noticeMinSendWindow, checked again immediately before the
//     mailbox call, a failed lease_short row (with retry_at) is written
//     instead of sending. A *crewmessage.ProjectionError counts as sent.
//  4. OUTCOME: phase sent (crew_sequence); phase refused for message_invalid
//     (logged at ERROR, never retried); phase failed (error_class, retry_at =
//     stamp + noticeRetryBackoff(attempt)) for every other failure, which stays
//     owed under capped backoff. The outcome append runs on
//     noticeOutcomeContext, detached from the caller's cancel; if it fails,
//     the pair reports claimed with Due = stamp + backoff (its wakeAt; the
//     claim is re-admitted at stamp + max(lease, backoff)).
//
// Delivery is AT-LEAST-ONCE with a stable dedupe_key (notice_obligation.go's
// delivery contract). No guarded append or no mailbox: nothing is claimed or
// sent, the obligation stays owed and a WARN is logged.
//
// CONTENT. A run-anchored crew-message-v1 notice to recipient_role operator,
// sender_role watch, mailbox Actor the seat subject. The summary is composed
// from a closed vocabulary (the act token, the role promoted | passed, the
// seat id). Only the PROMOTED run's own notice carries the act's reason
// inline; a PASSED run's notice carries it BY REFERENCE only (approval
// condition T4), because the reason is free text that may name other runs.
// The detail's last line is the dedupe_key, whose ids (the act sequence and
// the recipient) are already the evidence. Evidence is exactly [{audit_entry:
// act sequence}, {run: recipient}]: no other run id enters a notice, and the
// cross-run detail is read by reference through the act row, which reads.go
// withholds from run-bound readers and from callers lacking read:audit.
// An all-stop act's notice (watchAllStopNoticeText) carries its reason BY
// REFERENCE for EVERY recipient, plus the stop id, the stop's expiry (a
// release's original stop_expires_at) and the release rule.
//
// DELIVERY PATHS. Inline: startWatchActNoticeDelivery, DETACHED on a
// bgWatchActNotices goroutine: one pass per committed act with a
// watchActNoticeDetachedBudget budget, outside any tick budget; recipients it
// does not finish stay owed for the sweep. Its drain bound is the budget plus
// noticeOutcomeTimeout (the outcome append's own detached deadline, approval
// condition C4). Sweep: StartWatchActNoticeSweep, registered with
// bgWatchActNotices BEFORE its goroutine starts. Each tick is DISCOVERY, then
// EXECUTE, then SETTLE:
//
//   - DISCOVERY pages EVERY watch act from sequence 0 (audit.SequenceReader,
//     watchActNoticeSweepPageLimit rows per page, no page cap, no lookback
//     window): the read cost is linear in all rows of the registered
//     categories. It then reads the watch_act_notice rows above a FLOOR: the
//     lowest open act with an owed pair that is NOT waiting in the park cache.
//     A pair is waiting while it is parked (a claim-append failure,
//     lease_short, a missing recipient) or inside a DURABLE backoff (a failed
//     row's retry_at, recorded with deferUntil, approval condition C1) and not
//     yet due, so neither pins the floor. When every owed pair of every open
//     act is waiting, the bulk read is SKIPPED. A waiting pair, once due, is a
//     retry candidate read per obligation (the limit-32 pre-read). A parked
//     pair below the floor whose newer rows the bulk read returns (another
//     caller claimed or failed it since it was parked) is read with its
//     bounded read, never folded from the partial bulk slice, and its park
//     entry is refreshed, so its durable retry_at decides (D74 pass 2 item 2).
//   - Classification: terminal (sent or refused, remembered in memory); FRESH
//     when never claimed and past watchActNoticeSweepGrace (younger acts are
//     the inline delivery's turn); RETRY when claimed or parked and due.
//   - EXECUTE: scheduleNotices and a noticeTick (created after discovery)
//     share the tick between the classes; every claim attempt spends one unit.
//     A failed or timed-out pre-read or a claim-append failure parks the pair
//     (parkFailure), so a slow recipient stops spending a fresh slot and the
//     tick's wall budget every tick; lease_short parks until its retry_at.
//   - SETTLE: an act whose every pair is terminal is settled, which evicts its
//     park entries; the cache is pruned to the open acts' owed pairs.
//
// A READ ERROR is logged at ERROR with its cause and the tick is abandoned
// without sending on partial data; the next tick retries from sequence 0. The
// settled set, the terminal pairs and the park cache are in memory only and
// never persisted as a watermark: sequence is a BIGSERIAL, so allocation
// order is not commit order. After a restart every owed pair is derived again
// from its act row.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// CategoryWatchActNotice is the durable claim / outcome protocol of one
// mandatory watch-act notice, on the recipient run's chain
// (watchActNoticePayload). Withheld from run-bound readers and from callers
// lacking read:audit.
const CategoryWatchActNotice = "watch_act_notice"

// watchActCategories is the registry of watch act categories: a row of one of
// these written by a watch subject owes notices. The two all-stop categories
// (#6185, ADR-151 D5) are RUN-LESS acts on the global chain: their recipients
// are notice_runs only (watchActFrom).
var watchActCategories = []string{CategoryMergeQueuePromoted, CategoryStageConcurrencyPromoted, allstop.CategoryEngaged, allstop.CategoryReleased}

// watchActTokens maps each registered category to its closed-vocabulary act
// token.
var watchActTokens = map[string]string{
	CategoryMergeQueuePromoted:       "watch_promote_merge_queue",
	CategoryStageConcurrencyPromoted: "watch_promote_stage",
	allstop.CategoryEngaged:          "watch_all_stop_engage",
	allstop.CategoryReleased:         "watch_all_stop_release",
}

// watchActAllStop reports whether category is a repository all-stop act: the
// only categories whose act row may be run-less.
func watchActAllStop(category string) bool {
	return category == allstop.CategoryEngaged || category == allstop.CategoryReleased
}

// Notice roles: the recipient run was the one promoted, or one passed; for an
// all-stop act every recipient is a run the stop binds.
const (
	watchActRolePromoted = "promoted"
	watchActRolePassed   = "passed"
	watchActRoleBound    = "bound"
)

// watchAllStopReleasedRule is the release notice's closed-vocabulary
// statement of what the release changes.
const watchAllStopReleasedRule = "new work is admitted once no other stop binds the repository"

// Engine constants (#6019 plan step 3).
const (
	// watchActNoticeDetachedBudget bounds the inline (detached) delivery.
	watchActNoticeDetachedBudget = 30 * time.Second
	// WatchActNoticeSweepInterval is the sweep's tick (serve.go).
	WatchActNoticeSweepInterval = 60 * time.Second
	// watchActNoticeSweepPageLimit is the rows per sequence-read page.
	watchActNoticeSweepPageLimit = 500
	// watchActNoticeSweepGrace leaves a fresh act to its inline delivery.
	watchActNoticeSweepGrace = 60 * time.Second
)

// watchCrewSend is the ONLY send path for watch notices (the R4 seam). It
// returns the crew_message_sent sequence; a *crewmessage.ProjectionError
// passes through (the caller counts it as sent). A var ONLY so a test can
// substitute it.
var watchCrewSend = func(s *Server, ctx context.Context, p crewmessage.SendParams) (int64, error) {
	// The explicit nil check runs before any interface use: a nil *Mailbox
	// cannot send (holdNoticeMailboxFromConfig's precedent).
	if s.cfg.CrewMailbox == nil {
		return 0, errWatchActNoticeUnavailable
	}
	row, err := s.cfg.CrewMailbox.Send(ctx, p)
	if err != nil {
		return 0, err
	}
	if row == nil {
		return 0, nil
	}
	return row.SentSequence, nil
}

// watchCrewSendReady reports whether watchCrewSend can send. A var ONLY so a
// test that substitutes watchCrewSend can say so.
var watchCrewSendReady = func(s *Server) bool { return s.cfg.CrewMailbox != nil }

// watchActNoticeBeforeClaim is a test-only hook run before each claim's
// guarded append, so a test can land a competing row in that window.
var watchActNoticeBeforeClaim func(ctx context.Context, recipient uuid.UUID, actSequence int64)

// watchActNoticeSweepBeforeFirstTick is a test-only hook run on the sweep
// goroutine before its first tick.
var watchActNoticeSweepBeforeFirstTick func(ctx context.Context)

// errWatchActNoticeUnavailable: no mailbox, no audit repository or no guarded
// append; nothing was claimed, so no attempt is spent.
var errWatchActNoticeUnavailable = errors.New("watch act notice: needs the crew mailbox and the audit repository's guarded append")

// watchActNoticePayload is a watch_act_notice row on the recipient's chain:
// one phase of the notice owed for the act row act_sequence. It names no run
// id: the recipient is the row's own run.
type watchActNoticePayload struct {
	Phase         string `json:"phase"`
	ActCategory   string `json:"act_category"`
	ActSequence   int64  `json:"act_sequence"`
	Act           string `json:"act"`
	Role          string `json:"role"`
	Attempt       int    `json:"attempt,omitempty"`
	ClaimSequence int64  `json:"claim_sequence,omitempty"`
	CrewSequence  int64  `json:"crew_sequence,omitempty"`
	ErrorClass    string `json:"error_class,omitempty"`
	// DedupeKey is the obligation's watchActNoticeKey, on every claim and
	// outcome row.
	DedupeKey string `json:"dedupe_key,omitempty"`
	// RetryAt is a failed row's next admissible claim.
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

// watchActPayload is the subset of an act row's payload the engine reads.
// stop_id, expires_at and stop_expires_at are an all-stop act's (the release
// row records the stop's ORIGINAL expiry as stop_expires_at).
type watchActPayload struct {
	Reason        string     `json:"reason"`
	SeatID        string     `json:"seat_id"`
	NoticeRuns    []string   `json:"notice_runs"`
	StopID        string     `json:"stop_id"`
	ExpiresAt     *time.Time `json:"expires_at"`
	StopExpiresAt *time.Time `json:"stop_expires_at"`
}

// watchAct is one decoded watch act.
type watchAct struct {
	entry    *audit.Entry
	token    string
	actor    string
	reason   string
	seatID   string
	promoted uuid.UUID
	// allStop marks a repository all-stop act: every recipient's role is
	// bound, no reason is ever inlined, and stopID / expiresAt (the stop's
	// expiry; for a release its ORIGINAL expiry) feed the notice.
	allStop   bool
	stopID    string
	expiresAt *time.Time
	// recipients is every affected run: for a promotion the act's own run
	// first, then notice_runs in order; for an all-stop act notice_runs only.
	// Deduplicated, never capped.
	recipients []uuid.UUID
	// invalid counts notice_runs entries that are not run ids.
	invalid int
}

// watchActFrom decodes e as a watch act. ok is false for a nil row, an
// unregistered category, a non-watch actor, or a run-less row of a
// category other than the two all-stop ones: such a row owes no watch
// notice. watchseat.IsSubject is the single watch gate, so a human all-stop
// row (a human engage, or a human release of a watch-engaged stop) owes
// nothing here.
func watchActFrom(e *audit.Entry) (watchAct, bool) {
	if e == nil || e.ActorSubject == nil {
		return watchAct{}, false
	}
	token, registered := watchActTokens[e.Category]
	if !registered || !watchseat.IsSubject(*e.ActorSubject) {
		return watchAct{}, false
	}
	allStop := watchActAllStop(e.Category)
	if e.RunID == nil && !allStop {
		return watchAct{}, false
	}
	var p watchActPayload
	_ = json.Unmarshal(e.Payload, &p)
	act := watchAct{entry: e, token: token, actor: *e.ActorSubject, seatID: p.SeatID}
	seen := map[uuid.UUID]bool{}
	if allStop {
		// Recipients are notice_runs only: an all-stop act names no run of
		// its own, and its reason never enters a notice.
		act.allStop, act.stopID, act.expiresAt = true, p.StopID, p.ExpiresAt
		if e.Category == allstop.CategoryReleased {
			act.expiresAt = p.StopExpiresAt
		}
	} else {
		act.reason, act.promoted = p.Reason, *e.RunID
		seen[*e.RunID] = true
		act.recipients = append(act.recipients, *e.RunID)
	}
	for _, raw := range p.NoticeRuns {
		id, err := uuid.Parse(raw)
		if err != nil {
			act.invalid++
			continue
		}
		if !seen[id] {
			seen[id] = true
			act.recipients = append(act.recipients, id)
		}
	}
	return act, true
}

// role is the recipient's role in the act. Every recipient of an all-stop
// act is bound (checked first, so no recipient id can make it promoted).
func (a watchAct) role(recipient uuid.UUID) string {
	switch {
	case a.allStop:
		return watchActRoleBound
	case recipient == a.promoted:
		return watchActRolePromoted
	}
	return watchActRolePassed
}

// watchActNoticeStateOf folds a recipient's notice rows for actSequence
// through the shared model (foldNotice).
func watchActNoticeStateOf(rows []*audit.Entry, actSequence int64) noticeState {
	return foldNotice(noticeRowsOf(rows, CategoryWatchActNotice, actSequence, ""))
}

// watchActNoticeQuery is one obligation's bounded read: the recipient's
// watch_act_notice rows above the act, newest noticeObligationReadLimit, plus
// the pinned legacy-fold rows (noticePinPhases).
func watchActNoticeQuery(rcpt uuid.UUID, actSequence int64) audit.ObligationQuery {
	return audit.ObligationQuery{RunID: rcpt, Category: CategoryWatchActNotice, ActSequence: actSequence, Limit: noticeObligationReadLimit,
		PinPhases: noticePinPhases}
}

// watchActDelivery is one recipient's state after a pass. Phase is sent or
// refused (terminal), failed or claimed (owed; Due is the next admissible
// claim), lost (the guard refused a claim), or empty (nothing claimed: a read
// failure, a claim-append failure or a missing legacy recipient).
type watchActDelivery struct {
	Recipient    uuid.UUID
	Phase        string
	CrewSequence int64
	// Due is the earliest instant the owed obligation could next be claimable
	// (its wakeAt: an outcome-less claim counts from stamp + backoff, since
	// its failed outcome may still land); zero when unknown.
	Due time.Time
	// Won reports this pass appended a claim.
	Won bool
	// LeaseShort reports the won claim's send window was below
	// noticeMinSendWindow: a failed lease_short row was written, nothing sent.
	LeaseShort bool
	// ClaimErr is the claim's guarded-append failure (not a guard refusal).
	ClaimErr error
	// ReadErr is the obligation's pre-read failure: nothing was claimed. The
	// inline pass logs it; the sweep parks the pair (D74 item v).
	ReadErr error
	// RecipientMissing reports the run store answered run.ErrNotFound for the
	// recipient: after a failed claim append, or before claiming a legacy
	// obligation. Nothing was claimed or sent.
	RecipientMissing bool
}

// watchActReport is one deliverWatchActNotices pass. Claims counts the
// claims this pass won (each makes at most one send); Deferred counts
// recipients a closed tick left for a later pass.
type watchActReport struct {
	Deliveries []watchActDelivery
	Claims     int
	Deferred   int
}

// deliverWatchActNotices runs the protocol for every recipient of act (or
// only those in only, when non-nil), logging each recipient's failure. It is
// the inline entry and the single place the watch check runs: a row that is
// not a watch act owes nothing. tick (nil inline: always open) gates each
// recipient as one fresh attempt; the sweep schedules pairs itself.
func (s *Server) deliverWatchActNotices(ctx context.Context, e *audit.Entry, only []uuid.UUID, tick *noticeTick) (watchActReport, error) {
	var rep watchActReport
	act, ok := watchActFrom(e)
	if !ok {
		return rep, nil
	}
	if act.invalid > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch act notice: notice_runs entries are not run ids; skipped",
			slog.Int64("act_sequence", e.Sequence), slog.Int("invalid", act.invalid))
	}
	if !s.watchActNoticeReady() {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch act notice: no mailbox or guarded append; the notices stay owed",
			slog.Int64("act_sequence", e.Sequence))
		return rep, errWatchActNoticeUnavailable
	}
	recipients := act.recipients
	if only != nil {
		recipients = only
	}
	for _, rcpt := range recipients {
		if !tick.open(noticeClassFresh) {
			rep.Deferred++
			continue
		}
		tick.spend(noticeClassFresh)
		d := s.deliverWatchActNotice(ctx, act, rcpt)
		switch {
		case d.RecipientMissing && d.ClaimErr != nil:
			s.watchActNoticeWarn(ctx, "watch act notice: claim append failed and the recipient run does not exist; the sweep parks it", act, rcpt, d.ClaimErr)
		case d.RecipientMissing:
			s.watchActNoticeWarn(ctx, "watch act notice: the legacy obligation's recipient run does not exist; nothing claimed, the sweep parks it", act, rcpt, nil)
		case d.ReadErr != nil:
			s.watchActNoticeWarn(ctx, "watch act notice: notice read failed; the obligation stays owed for the sweep", act, rcpt, d.ReadErr)
		case d.ClaimErr != nil:
			s.watchActNoticeWarn(ctx, "watch act notice: claim append failed; the obligation stays owed for the sweep", act, rcpt, d.ClaimErr)
		case d.LeaseShort:
			s.watchActNoticeWarn(ctx, "watch act notice: claim lease too short to send; lease_short recorded, retried once due", act, rcpt, nil)
		}
		if d.Won {
			rep.Claims++
		}
		rep.Deliveries = append(rep.Deliveries, d)
	}
	return rep, nil
}

// watchActNoticeReady reports whether a claim can be appended (a guarded
// append) and a notice sent (the mailbox).
func (s *Server) watchActNoticeReady() bool {
	if s.cfg.AuditRepo == nil || !watchCrewSendReady(s) {
		return false
	}
	_, ok := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	return ok
}

// deliverWatchActNotice runs one (act, recipient) obligation's protocol. It
// logs the send, refusal and outcome failures; the caller logs (or parks) a
// pre-read failure, a claim-append failure, a missing recipient and
// lease_short.
func (s *Server) deliverWatchActNotice(ctx context.Context, act watchAct, rcpt uuid.UUID) watchActDelivery {
	d := watchActDelivery{Recipient: rcpt}
	seq := act.entry.Sequence
	key := watchActNoticeKey(seq, rcpt)
	q := watchActNoticeQuery(rcpt, seq)
	// One context covers the pre-read and the claim.
	cctx, cancel := context.WithTimeout(ctx, noticeClaimTimeout)
	defer cancel()
	rows, err := s.noticeRows(cctx, q)
	if err != nil {
		d.ReadErr = err
		return d
	}
	st := watchActNoticeStateOf(rows, seq)
	now := s.nowFunc().UTC()
	switch {
	case st.sent:
		d.Phase, d.CrewSequence = holdNoticePhaseSent, st.crewSequence
		return d
	case st.refused:
		d.Phase = noticePhaseRefused
		return d
	case now.Before(st.retryAt):
		d.Phase, d.Due = holdNoticePhaseFailed, st.wakeAt
		if !st.pendingClaimAt.IsZero() && now.Before(st.pendingClaimAt.Add(holdNoticeClaimLease)) {
			d.Phase = holdNoticePhaseClaimed
		}
		return d
	}
	// D60 Q2: a legacy obligation's recipient must still exist. A terminal
	// recipient is notified like any other (approval condition C2).
	if st.legacy && s.cfg.RunRepo != nil {
		if _, gerr := s.cfg.RunRepo.GetRun(cctx, rcpt); errors.Is(gerr, run.ErrNotFound) {
			d.RecipientMissing = true
			return d
		}
	}
	if hook := watchActNoticeBeforeClaim; hook != nil {
		hook(ctx, rcpt, seq)
	}
	base := watchActNoticePayload{ActCategory: act.entry.Category, ActSequence: seq, Act: act.token, Role: act.role(rcpt), DedupeKey: key}
	claim, attempt, err := s.noticeClaim(cctx, noticeClaimSpec{Query: q, Key: key, Hint: st.claims, Payload: func(n int) any {
		p := base
		p.Phase, p.Attempt = holdNoticePhaseClaimed, n
		return p
	}})
	if errors.Is(err, errNoticeClaimLost) {
		d.Phase = "lost"
		return d
	}
	if err != nil {
		d.ClaimErr = err
		d.RecipientMissing = s.watchActRecipientMissing(cctx, rcpt)
		return d
	}
	d.Won = true
	stamp := claim.Timestamp.UTC()
	out := base
	out.Attempt, out.ClaimSequence = attempt, claim.Sequence
	_, ok := noticeSendBudget(stamp, s.nowFunc().UTC())
	switch {
	case !ok:
		retry := stamp.Add(noticeRetryBackoff(attempt))
		out.Phase, out.ErrorClass, out.RetryAt = holdNoticePhaseFailed, noticeErrorClassLeaseShort, &retry
		d.LeaseShort = true
	default:
		deadline := noticeSendDeadline(stamp)
		if hook := noticeAfterSendDeadline; hook != nil {
			hook(ctx, key)
		}
		crewSeq, class, serr := s.sendWatchActNotice(ctx, act, rcpt, deadline)
		switch {
		case class == "":
			out.Phase, out.CrewSequence = holdNoticePhaseSent, crewSeq
		case class == noticeErrorClassLeaseShort:
			// The window fell below noticeMinSendWindow after the first check
			// (a pause): the mailbox was not called; recorded as lease_short.
			retry := stamp.Add(noticeRetryBackoff(attempt))
			out.Phase, out.ErrorClass, out.RetryAt = holdNoticePhaseFailed, noticeErrorClassLeaseShort, &retry
			d.LeaseShort = true
		case noticeErrorTerminal(class):
			out.Phase, out.ErrorClass = noticePhaseRefused, class
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch act notice: the notice is invalid; the obligation is refused and never retried",
				slog.String("run_id", rcpt.String()), slog.Int64("act_sequence", seq), slog.String("dedupe_key", key),
				slog.String("error", strings.TrimSpace(fmt.Sprint(serr))))
		default:
			retry := stamp.Add(noticeRetryBackoff(attempt))
			out.Phase, out.ErrorClass, out.RetryAt = holdNoticePhaseFailed, class, &retry
			s.watchActNoticeWarn(ctx, "watch act notice: send failed; the obligation stays owed and is retried once its backoff ends", act, rcpt, serr)
		}
	}
	// The outcome append is detached from the caller's cancel and bounded by
	// noticeOutcomeDeadline.
	octx, ocancel := noticeOutcomeContext(ctx, stamp, s.nowFunc().UTC())
	defer ocancel()
	if _, oerr := s.appendWatchActNoticeRow(octx, rcpt, out); oerr != nil {
		// The send (if any) stands; the claim's lease and backoff decide a retry.
		s.watchActNoticeWarn(ctx, "watch act notice: outcome append failed; the claim's lease and backoff decide a retry", act, rcpt, oerr)
		// Due is the earliest it could be claimable (the append may have
		// committed with its ack lost): stamp + backoff, not the lease.
		d.Phase, d.Due = holdNoticePhaseClaimed, stamp.Add(noticeRetryBackoff(attempt))
		return d
	}
	d.Phase, d.CrewSequence = out.Phase, out.CrewSequence
	if out.RetryAt != nil {
		d.Due = *out.RetryAt
	}
	return d
}

// watchActNoticeBoundedRead is one pair's bounded per-obligation read (the
// pre-read's query: the newest noticeObligationReadLimit rows plus the pinned
// phases) under its own noticeClaimTimeout context.
func (s *Server) watchActNoticeBoundedRead(ctx context.Context, rcpt uuid.UUID, seq int64) ([]*audit.Entry, error) {
	rctx, cancel := context.WithTimeout(ctx, noticeClaimTimeout)
	defer cancel()
	return s.noticeRows(rctx, watchActNoticeQuery(rcpt, seq))
}

// watchActRecipientMissing classifies a failed claim append by error
// IDENTITY: true only when the run store answers run.ErrNotFound for rcpt.
// A run store error, or no run store, is not proof the run is gone.
func (s *Server) watchActRecipientMissing(ctx context.Context, rcpt uuid.UUID) bool {
	if s.cfg.RunRepo == nil {
		return false
	}
	_, err := s.cfg.RunRepo.GetRun(ctx, rcpt)
	return errors.Is(err, run.ErrNotFound)
}

// sendWatchActNotice builds and sends one notice under the claim's ABSOLUTE
// send deadline (noticeSendDeadline). errorClass is empty on success.
func (s *Server) sendWatchActNotice(ctx context.Context, act watchAct, rcpt uuid.UUID, deadline time.Time) (int64, string, error) {
	raw, err := watchActNoticeMessage(act, rcpt)
	if err != nil {
		return 0, holdNoticeErrorClassInvalid, err
	}
	sctx, cancel := s.noticeDeadlineContext(ctx, deadline)
	defer cancel()
	// Re-checked IMMEDIATELY before the mailbox call (D74 pass 2 item 3).
	if !noticeSendWindowOpen(deadline, s.nowFunc()) {
		return 0, noticeErrorClassLeaseShort, errNoticeSendWindowShort
	}
	crewSeq, err := watchCrewSend(s, sctx, crewmessage.SendParams{
		RawMessage: raw, Actor: crewmessage.Actor{Kind: actorKindForSubject(act.actor), Subject: act.actor},
	})
	var pe *crewmessage.ProjectionError
	switch {
	case errors.As(err, &pe):
		return pe.Sequence, "", nil
	case err != nil:
		var pErr *crewmessage.ParseError
		var sErr *crewmessage.SchemaError
		if errors.As(err, &pErr) || errors.As(err, &sErr) {
			return 0, holdNoticeErrorClassInvalid, err
		}
		return 0, holdNoticeErrorClassSend, err
	}
	return crewSeq, "", nil
}

// watchActNoticeMessage builds the crew-message-v1 notice for rcpt. Only the
// promoted run's notice carries the reason inline (approval condition T4); an
// all-stop act's notice never does (watchAllStopNoticeText). The detail's
// last line is the obligation's dedupe_key.
func watchActNoticeMessage(act watchAct, rcpt uuid.UUID) ([]byte, error) {
	summary, detail := watchActNoticeText(act, rcpt)
	msg := crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion,
		Type:          crewmessage.TypeNotice,
		SenderRole:    crewmessage.RoleWatch,
		RecipientRole: crewmessage.RoleOperator,
		Anchor:        crewmessage.Anchor{RunID: rcpt.String()},
		Payload: crewmessage.Payload{
			Summary: summary,
			Detail:  noticeDetailWithKey(detail, watchActNoticeKey(act.entry.Sequence, rcpt)),
		},
		Evidence: []crewmessage.EvidenceReference{
			{Kind: crewmessage.EvidenceAuditEntry, Ref: strconv.FormatInt(act.entry.Sequence, 10)},
			{Kind: crewmessage.EvidenceRun, Ref: rcpt.String()},
		},
	}
	return json.Marshal(msg)
}

// watchActNoticeText composes a notice's summary and detail (before the
// dedupe_key line) from the act row alone, so the sweep rebuilds the same
// text after a restart.
func watchActNoticeText(act watchAct, rcpt uuid.UUID) (summary, detail string) {
	ref := "by reference: read audit entry " + strconv.FormatInt(act.entry.Sequence, 10)
	if act.allStop {
		return watchAllStopNoticeText(act, ref)
	}
	role := act.role(rcpt)
	summary = fmt.Sprintf("watch act %s: this run was %s", act.token, role)
	if act.seatID != "" {
		summary += " (seat " + act.seatID + ")"
	}
	reason := ref
	if role == watchActRolePromoted {
		reason = act.reason
	}
	return summary, "actor: " + act.actor + "\nreason: " + reason
}

// watchAllStopNoticeText is an all-stop act's closed-vocabulary content. The
// reason is BY REFERENCE for every recipient (V4, #6019 T4): it is free text
// that may name another account's run. The detail carries the stop id, its
// expiry (a release's ORIGINAL stop_expires_at) and the release rule, which a
// tenanted recipient of an untenanted stop cannot read from the withheld act
// row (crew.md, the accepted residual). The expiry is RFC 3339 with its full
// fractional seconds, so the instant a recipient parses equals the persisted
// one.
func watchAllStopNoticeText(act watchAct, ref string) (summary, detail string) {
	seat := ""
	if act.seatID != "" {
		seat = " (seat " + act.seatID + ")"
	}
	expires := "none recorded"
	if act.expiresAt != nil {
		expires = act.expiresAt.UTC().Format(time.RFC3339Nano)
	}
	rule := allStopReleaseRuleWatch
	if act.entry.Category == allstop.CategoryReleased {
		summary = fmt.Sprintf("watch act %s: repository all stop %s was released by the watch%s", act.token, act.stopID, seat)
		rule = watchAllStopReleasedRule
	} else {
		summary = fmt.Sprintf("watch act %s: repository all stop %s binds this run's repository%s", act.token, act.stopID, seat)
	}
	detail = "actor: " + act.actor + "\nreason: " + ref + "\nstop_id: " + act.stopID +
		"\nexpires_at: " + expires + "\nrelease_rule: " + rule
	return summary, detail
}

// appendWatchActNoticeRow appends one outcome row on rcpt's chain as the
// system actor (no guard: the claim was the guarded step).
func (s *Server) appendWatchActNoticeRow(ctx context.Context, rcpt uuid.UUID, p watchActNoticePayload) (*audit.Entry, error) {
	ga, ok := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	if !ok {
		return nil, errWatchActNoticeUnavailable
	}
	return s.appendHoldSystemRow(ctx, ga, rcpt, CategoryWatchActNotice, p, nil)
}

// watchActNoticeWarn logs one obligation's failure.
func (s *Server) watchActNoticeWarn(ctx context.Context, msg string, act watchAct, rcpt uuid.UUID, err error) {
	attrs := []slog.Attr{slog.String("run_id", rcpt.String()), slog.Int64("act_sequence", act.entry.Sequence),
		slog.String("dedupe_key", watchActNoticeKey(act.entry.Sequence, rcpt))}
	if err != nil {
		attrs = append(attrs, slog.String("error", strings.TrimSpace(fmt.Sprint(err))))
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg, attrs...)
}

// Test observer at dispatch, before the page worker's own source checks.
var watchActPageDispatch func(*audit.Entry)

// startWatchActNoticeDelivery delivers act's notices DETACHED: it joins
// bgWatchActNotices on the caller's goroutine, then runs ONE pass on its own
// goroutine with a watchActNoticeDetachedBudget budget, never inline on the
// act's request and outside any tick budget. Recipients it does not finish
// stay owed for the sweep. Each outcome append has its own detached deadline,
// so the drain bound is the budget plus noticeOutcomeTimeout.
func (s *Server) startWatchActNoticeDelivery(ctx context.Context, act *audit.Entry) {
	// Dispatch on commit even with no recipients. Run replay never enters here.
	if act != nil && act.Category == allstop.CategoryEngaged && act.ActorSubject != nil && watchseat.IsSubject(*act.ActorSubject) {
		if hook := watchActPageDispatch; hook != nil {
			hook(act)
		}
		s.startWatchAllStopPage(ctx, act)
	}
	s.bgWatchActNotices.Add(1)
	go func() {
		defer s.bgWatchActNotices.Done()
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchActNoticeDetachedBudget)
		defer cancel()
		if _, err := s.deliverWatchActNotices(dctx, act, nil, nil); err != nil {
			s.cfg.Logger.LogAttrs(dctx, slog.LevelWarn, "watch act notice: detached delivery failed; the sweep retries it",
				slog.String("error", err.Error()))
		}
	}()
}

// waitWatchActNotices blocks until every detached delivery and the sweep have
// returned (tests).
func (s *Server) waitWatchActNotices() { s.bgWatchActNotices.Wait() }

// watchActSweepState is the sweep goroutine's in-memory state, never
// persisted: the settled acts (every recipient sent or refused), the
// terminal pairs of open acts, and the park cache of owed pairs it could not
// claim or that sit inside a durable backoff.
type watchActSweepState struct {
	settled  map[int64]bool
	terminal map[watchActPairKey]bool
	park     *noticeParkCache
}

func newWatchActSweepState() *watchActSweepState {
	return &watchActSweepState{settled: map[int64]bool{}, terminal: map[watchActPairKey]bool{}, park: newNoticeParkCache()}
}

// watchActSweepTick is one tick's counts (logging and tests). Attempts is the
// claim attempts the tick spent; Parked the pairs it parked; BulkReadSkipped
// reports every owed pair was waiting, so no bulk notice read ran.
type watchActSweepTick struct {
	Acts            int
	Settled         int
	Claims          int
	Deferred        int
	Attempts        int
	Parked          int
	BulkReadSkipped bool
	ReadError       bool
}

// StartWatchActNoticeSweep starts the watch act-notice sweep on its own
// goroutine and returns. It joins bgWatchActNotices on the CALLER's
// goroutine, before the goroutine starts, so a Shutdown that follows at once
// still drains it. With no audit repository, no sequence reader, no guarded
// append or no mailbox it logs a WARN and starts nothing.
func (s *Server) StartWatchActNoticeSweep(ctx context.Context, interval time.Duration) {
	var guarded bool
	if s.cfg.AuditRepo != nil {
		_, guarded = s.cfg.AuditRepo.(audit.GuardedChainAppender)
	}
	if !guarded || s.cfg.AuditSequence == nil || !watchCrewSendReady(s) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"watch act notice sweep not started: needs the audit repository's guarded append, the audit sequence reader and the crew mailbox; watch act notices are delivered inline only",
			slog.Bool("guarded_append", guarded), slog.Bool("audit_sequence", s.cfg.AuditSequence != nil),
			slog.Bool("mailbox", watchCrewSendReady(s)))
		return
	}
	s.bgWatchActNotices.Add(1)
	go func() {
		defer s.bgWatchActNotices.Done()
		if hook := watchActNoticeSweepBeforeFirstTick; hook != nil {
			hook(ctx)
		}
		s.runWatchActNoticeSweep(ctx, interval)
	}()
}

// runWatchActNoticeSweep sweeps once at boot and then on every tick until ctx
// is cancelled. Ticks never overlap: the loop is sequential.
func (s *Server) runWatchActNoticeSweep(ctx context.Context, interval time.Duration) {
	st := newWatchActSweepState()
	if ctx.Err() != nil {
		return
	}
	s.sweepWatchActNotices(ctx, st)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepWatchActNotices(ctx, st)
		}
	}
}

// readAllAfter pages p from p.After until a short page.
func (s *Server) readAllAfter(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
	var out []*audit.Entry
	for {
		page, err := s.cfg.AuditSequence.ReadAfterSequence(ctx, p)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < p.Limit {
			return out, nil
		}
		p.After = page[len(page)-1].Sequence
	}
}

// watchActPairKey is one (act sequence, recipient run) obligation.
type watchActPairKey struct {
	act       int64
	recipient uuid.UUID
}

// watchActPair is one scheduled obligation; seen is the newest row sequence
// its classification read (the park cache records it).
type watchActPair struct {
	act  watchAct
	rcpt uuid.UUID
	seen int64
}

// sweepWatchActNotices runs one tick: discovery, execute, settle.
func (s *Server) sweepWatchActNotices(ctx context.Context, st *watchActSweepState) watchActSweepTick {
	var tick watchActSweepTick
	acts, err := s.readAllAfter(ctx, audit.SequenceReadParams{
		Categories: watchActCategories, ActorSubjectPrefix: watchseat.SubjectPrefix, After: 0, Limit: watchActNoticeSweepPageLimit,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch act notice sweep: act read failed; tick abandoned with nothing sent, retried from sequence 0 next tick",
			slog.String("error", err.Error()))
		tick.ReadError = true
		return tick
	}
	tick.Acts = len(acts)
	now := s.nowFunc().UTC()
	// DISCOVERY. The floor is the lowest open act with an owed pair that is
	// not waiting in the park cache (parked or inside a durable backoff, C1).
	var open []watchAct
	live := map[string]bool{}
	var floor int64
	for _, e := range acts {
		if e == nil || st.settled[e.Sequence] {
			continue
		}
		act, ok := watchActFrom(e)
		if !ok {
			st.settled[e.Sequence] = true // not a watch act: owes nothing
			continue
		}
		open = append(open, act)
		for _, rcpt := range act.recipients {
			if st.terminal[watchActPairKey{act: e.Sequence, recipient: rcpt}] {
				continue
			}
			key := watchActNoticeKey(e.Sequence, rcpt)
			live[key] = true
			if _, parked := st.park.lookup(key); !parked && (floor == 0 || e.Sequence < floor) {
				floor = e.Sequence
			}
		}
	}
	st.park.prune(func(key string) bool { return live[key] })
	byPair := map[watchActPairKey][]*audit.Entry{}
	if floor == 0 {
		tick.BulkReadSkipped = true
	} else {
		// An outcome is appended only after its act committed, so it carries a
		// larger sequence than the act: reading above the floor sees every
		// notice row of every unparked pair.
		notices, err := s.readAllAfter(ctx, audit.SequenceReadParams{
			Categories: []string{CategoryWatchActNotice}, After: floor - 1, Limit: watchActNoticeSweepPageLimit,
		})
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch act notice sweep: notice read failed; tick abandoned with nothing sent, retried from sequence 0 next tick",
				slog.String("error", err.Error()))
			tick.ReadError = true
			return tick
		}
		for _, n := range notices {
			if n == nil || n.RunID == nil {
				continue
			}
			var p watchActNoticePayload
			if json.Unmarshal(n.Payload, &p) != nil {
				continue
			}
			k := watchActPairKey{act: p.ActSequence, recipient: *n.RunID}
			byPair[k] = append(byPair[k], n)
		}
	}
	// Classification: terminal, fresh (never claimed, past the grace) or a
	// due retry (claimed, or parked and due). A waiting pair is skipped. A pair
	// at or above the floor is COVERED: the bulk read returned its whole
	// history, and a row newer than its park entry drops the entry (refresh,
	// D74 item iii). Every unparked pair is covered (it pins the floor). A
	// parked pair BELOW the floor is not covered, but the bulk read still
	// returns its rows above the floor: when one is newer than its park entry
	// (another caller claimed or failed it since), the pair's FULL state is
	// read with its bounded per-obligation read (never folded from the partial
	// bulk slice) and refreshes the entry, so its durable retry_at decides
	// (D74 pass 2 item 2). That read runs at most once per newer row: the
	// entry it leaves records the row.
	var cands []noticeCandidate[watchActPair]
	for _, act := range open {
		seq := act.entry.Sequence
		actCovered := floor != 0 && seq >= floor
		for _, rcpt := range act.recipients {
			k := watchActPairKey{act: seq, recipient: rcpt}
			if st.terminal[k] {
				continue
			}
			key := watchActNoticeKey(seq, rcpt)
			covered := actCovered
			var ps noticeState
			if covered {
				ps = watchActNoticeStateOf(byPair[k], seq)
				st.park.refresh(key, ps.newest)
			} else if e, parked := st.park.lookup(key); parked && noticeNewestSequence(byPair[k]) > e.seen {
				rows, err := s.watchActNoticeBoundedRead(ctx, rcpt, seq)
				if err != nil {
					st.park.parkFailure(ctx, s.cfg.Logger, key, noticeParkReadFailed, now, err,
						slog.String("run_id", rcpt.String()), slog.Int64("act_sequence", seq))
					st.park.see(key, noticeNewestSequence(byPair[k]))
					tick.Parked++
					continue
				}
				ps, covered = watchActNoticeStateOf(rows, seq), true
				st.park.refresh(key, ps.newest)
			}
			park := st.park
			seen := ps.newest
			if e, parked := st.park.lookup(key); !parked {
				if !ps.owed() {
					st.terminal[k] = true
					continue
				}
				park = nil
			} else if !covered {
				seen = e.seen
			}
			class, due, ready := noticeCandidateClass(ps, park, key, now)
			switch {
			case class == noticeClassFresh && now.Sub(act.entry.Timestamp) < watchActNoticeSweepGrace:
				continue // the inline delivery's turn
			case !ready:
				// Off the floor until the EARLIEST it could become due (C1,
				// D74 item iii); a live park keeps its own due.
				switch e, parked := st.park.lookup(key); {
				case parked && e.due.After(now):
				case ps.wakeAt.After(now):
					st.park.deferUntil(key, ps.wakeAt)
					st.park.see(key, ps.newest)
				default:
					st.park.evict(key) // an outcome-less claim past its wakeAt: re-folded next tick
				}
				continue
			}
			cands = append(cands, noticeCandidate[watchActPair]{Class: class, Order: seq, Due: due, Item: watchActPair{act: act, rcpt: rcpt, seen: seen}})
		}
	}
	// EXECUTE.
	if len(cands) > 0 && !s.watchActNoticeReady() {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch act notice sweep: delivery unavailable; retried next tick",
			slog.Int("candidates", len(cands)), slog.String("error", errWatchActNoticeUnavailable.Error()))
		tick.Deferred += len(cands)
		tick.Settled = len(st.settled)
		return tick
	}
	sched := scheduleNotices(cands)
	tick.Deferred += len(cands) - len(sched)
	nt := newNoticeTick(s.nowFunc)
	_, deferred := runNoticeSchedule(nt, sched, func(c noticeCandidate[watchActPair]) {
		d := s.deliverWatchActNotice(ctx, c.Item.act, c.Item.rcpt)
		s.noteWatchActDelivery(ctx, st, &tick, c.Item.act, d, c.Item.seen)
	})
	tick.Deferred += deferred
	tick.Attempts = nt.Attempts()
	// SETTLE: an act whose every pair is terminal settles and drops its
	// pairs' memory and park entries.
	for _, act := range open {
		seq := act.entry.Sequence
		done := true
		for _, rcpt := range act.recipients {
			if !st.terminal[watchActPairKey{act: seq, recipient: rcpt}] {
				done = false
				break
			}
		}
		if !done {
			continue
		}
		st.settled[seq] = true
		for _, rcpt := range act.recipients {
			delete(st.terminal, watchActPairKey{act: seq, recipient: rcpt})
			st.park.evict(watchActNoticeKey(seq, rcpt))
		}
	}
	tick.Settled = len(st.settled)
	return tick
}

// noteWatchActDelivery folds one executed pair into the sweep state: a
// terminal pair is remembered and its park entry evicted; a pre-read failure,
// a claim-append failure or a missing recipient parks it on the failure
// ladder; lease_short
// parks it until its retry_at; a won claim restarts the ladder and, while it
// stays owed, defers it to its due (off the floor, C1) when that is ahead.
// Every entry records seen, the newest row its classification read.
func (s *Server) noteWatchActDelivery(ctx context.Context, st *watchActSweepState, tick *watchActSweepTick, act watchAct, d watchActDelivery,
	seen int64) {
	seq := act.entry.Sequence
	key := watchActNoticeKey(seq, d.Recipient)
	now := s.nowFunc().UTC()
	attrs := []slog.Attr{slog.String("run_id", d.Recipient.String()), slog.Int64("act_sequence", seq)}
	if d.Won {
		tick.Claims++
	}
	switch {
	case d.Phase == holdNoticePhaseSent || d.Phase == noticePhaseRefused:
		st.terminal[watchActPairKey{act: seq, recipient: d.Recipient}] = true
		st.park.evict(key)
	case d.ReadErr != nil:
		st.park.parkFailure(ctx, s.cfg.Logger, key, noticeParkReadFailed, now, d.ReadErr, attrs...)
		tick.Parked++
	case d.RecipientMissing:
		st.park.parkFailure(ctx, s.cfg.Logger, key, noticeParkRecipientMissing, now, d.ClaimErr, attrs...)
		tick.Parked++
	case d.ClaimErr != nil:
		st.park.parkFailure(ctx, s.cfg.Logger, key, noticeParkClaimAppendFailed, now, d.ClaimErr, attrs...)
		tick.Parked++
	case d.LeaseShort:
		st.park.parkUntil(ctx, s.cfg.Logger, key, noticeParkLeaseShort, d.Due, nil, attrs...)
		tick.Parked++
	case d.Won || d.Phase == "lost":
		st.park.evict(key)
		if d.Due.After(now) {
			st.park.deferUntil(key, d.Due)
		}
	case d.Due.After(now):
		st.park.deferUntil(key, d.Due)
	default:
		st.park.evict(key) // past its wakeAt: re-folded next tick
	}
	st.park.see(key, seen)
}
