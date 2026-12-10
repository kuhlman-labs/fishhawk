package server

// watch_act_notice.go delivers the MANDATORY NOTICES of a watch act (#6019,
// ADR-151 D2(c) and its mandatory-effects clause): every act the officer of
// the watch commits owes a durable notice to the operator of EVERY run it
// affects.
//
// A WATCH ACT is a row of a registered category (watchActCategories) whose
// actor_subject satisfies watchseat.IsSubject. That single check lives in
// deliverWatchActNotices, so the inline and the sweep paths share it: a human
// or system promotion owes nothing here. The obligation set is the act
// payload's notice_runs, the COMPLETE list of affected run ids (never capped
// or truncated), plus the act's own run.
//
// Obligations are DERIVED from the act rows, never queued: a crash, a failed
// send or a missed trigger loses nothing, because the sweep finds the act
// again. Per (act_category, act_sequence, recipient run) the E116.5 protocol
// of run_dispatch_hold_notice.go runs, with rows of the category
// watch_act_notice on the RECIPIENT's chain:
//
//  1. CLAIM: a guarded append of phase claimed, refused under the recipient's
//     run-row lock (on the tx-bound reader) when the obligation has a sent or
//     exhausted row, a claim younger than holdNoticeClaimLease with no
//     outcome, a FAILED attempt still inside holdNoticeRetryBackoff, or
//     holdNoticeMaxAttempts claims. The guard carries NO attempt-compare
//     (unlike holdNoticeClaimAdmits): the in-guard claim count is the bound,
//     and each refusal reason is the only one that can fire on its own
//     fixture (approval condition T6).
//  2. SEND: only after a winning claim, through the watchCrewSend seam, under
//     a deadline of watchActNoticeSendTimeout (holdNoticeClaimLease minus
//     watchActNoticeSendMargin), so a sender never outlives its claim's lease
//     (approval condition T5). A *crewmessage.ProjectionError counts as sent.
//  3. OUTCOME: phase sent (crew_sequence) or phase failed (error_class).
//
// Delivery is AT-LEAST-ONCE, never exactly-once: Mailbox.Send owns its own
// transaction, so a duplicate is confined to the window between a committed
// send and its missing outcome row (a crash there leaves a claim with no
// outcome, and once the lease passes the next caller claims and sends again).
// Concurrent senders never exceed holdNoticeMaxAttempts: the count is checked
// inside the guard. After holdNoticeMaxAttempts claims with no sent row, a
// later pass appends one phase exhausted row and logs a WARN. No guarded
// append or no mailbox: nothing is claimed or sent, the obligation stays owed
// and a WARN is logged.
//
// CONTENT. A run-anchored crew-message-v1 notice to recipient_role operator,
// sender_role watch, mailbox Actor the seat subject. The summary is composed
// from a closed vocabulary (the act token, the role promoted | passed, the
// seat id). Only the PROMOTED run's own notice carries the act's reason
// inline; a PASSED run's notice carries it BY REFERENCE only (approval
// condition T4), because the reason is free text that may name other runs.
// Evidence is exactly [{audit_entry: act sequence}, {run: recipient}]: no
// other run id enters a notice, and the cross-run detail is read by reference
// through the act row, which reads.go withholds from run-bound readers and
// from callers lacking read:audit.
//
// DELIVERY PATHS. Inline: startWatchActNoticeDelivery, DETACHED on a
// bgWatchActNotices goroutine with a watchActNoticeDetachedBudget budget;
// recipients it does not finish stay owed for the sweep. Sweep:
// StartWatchActNoticeSweep, registered with bgWatchActNotices BEFORE its
// goroutine starts. Each tick pages EVERY watch act from sequence 0
// (audit.SequenceReader, watchActNoticeSweepPageLimit rows per page, no page
// cap, no lookback window, no newest-N read) and reads the watch_act_notice
// rows above the lowest unsettled act. STATED BOUNDS: the read cost is linear
// in all rows of the registered categories (the actor prefix keeps human and
// system promotions off the returned pages, not out of the scan), and a tick
// spends at most watchActNoticeTickBudget claims: at the budget the tick
// stops and the remaining pairs stay derivable from the act rows for the next
// tick. A READ ERROR is logged at ERROR with its cause and the tick is
// abandoned without sending on partial data; the next tick retries from
// sequence 0. The settled set (acts whose every recipient is sent or
// exhausted) is in memory only and never persisted as a watermark: sequence
// is a BIGSERIAL, so allocation order is not commit order. A failed claim
// append spends no attempt and is classified by error IDENTITY, never by its
// message: only a NON-RECOVERABLE failure counts, the recipient's run not
// existing (the run store answers run.ErrNotFound for it after the append
// failed). Every other append error (a write outage, a timeout, a read-only
// failover, an unreadable run store) stays retryable, like the dispatch-hold
// notices, spends no count and never sets the pair aside, so the notice is
// delivered once the writes recover. A pair whose recipient run is missing on
// holdNoticeMaxAttempts CONSECUTIVE sweep passes is set aside in memory:
// logged once at ERROR, no longer owed for the rest of the sweep goroutine's
// life, so its act can settle and stops pinning the notice read; any other
// outcome for the pair (its claim appended, a retryable failure, a pre-check
// answer) resets its count. Nothing durable records the set-aside: after a
// restart the pair is derived again from its act row and gets the same
// bounded tries.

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
// these written by a watch subject owes notices. Phase 2 (#6020) appends the
// all-stop categories.
var watchActCategories = []string{CategoryMergeQueuePromoted, CategoryStageConcurrencyPromoted}

// watchActTokens maps each registered category to its closed-vocabulary act
// token.
var watchActTokens = map[string]string{
	CategoryMergeQueuePromoted:       "watch_promote_merge_queue",
	CategoryStageConcurrencyPromoted: "watch_promote_stage",
}

// Notice roles: the recipient run was the one promoted, or one passed.
const (
	watchActRolePromoted = "promoted"
	watchActRolePassed   = "passed"
)

// Engine constants (#6019 plan step 3, approval condition T5).
const (
	// watchActNoticeDetachedBudget bounds the inline (detached) delivery.
	watchActNoticeDetachedBudget = 30 * time.Second
	// WatchActNoticeSweepInterval is the sweep's tick (serve.go).
	WatchActNoticeSweepInterval = 60 * time.Second
	// watchActNoticeSweepPageLimit is the rows per sequence-read page.
	watchActNoticeSweepPageLimit = 500
	// watchActNoticeTickBudget caps the claims (and so the sends) per tick.
	watchActNoticeTickBudget = 200
	// watchActNoticeSweepGrace leaves a fresh act to its inline delivery.
	watchActNoticeSweepGrace = 60 * time.Second
	// watchActNoticeSendMargin is how much earlier than the claim lease a
	// send's deadline falls.
	watchActNoticeSendMargin = 30 * time.Second
)

// watchActNoticeSendTimeout is every notice send's deadline: the claim lease
// minus watchActNoticeSendMargin (90 s), so a sender cannot outlive its claim
// (approval condition T5). A var ONLY so a test can shorten it.
var watchActNoticeSendTimeout = holdNoticeClaimLease - watchActNoticeSendMargin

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

// errWatchActNoticeClaimLost: the claim guard refused. Nothing is sent.
var errWatchActNoticeClaimLost = errors.New("watch act notice: claim lost")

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
}

// watchActPayload is the subset of an act row's payload the engine reads.
type watchActPayload struct {
	Reason     string   `json:"reason"`
	SeatID     string   `json:"seat_id"`
	NoticeRuns []string `json:"notice_runs"`
}

// watchAct is one decoded watch act.
type watchAct struct {
	entry    *audit.Entry
	token    string
	actor    string
	reason   string
	seatID   string
	promoted uuid.UUID
	// recipients is every affected run: the act's own run first, then
	// notice_runs in order, deduplicated. Never capped.
	recipients []uuid.UUID
	// invalid counts notice_runs entries that are not run ids.
	invalid int
}

// watchActFrom decodes e as a watch act. ok is false for a nil row, a
// run-less row, an unregistered category or a non-watch actor: such a row
// owes no watch notice.
func watchActFrom(e *audit.Entry) (watchAct, bool) {
	if e == nil || e.RunID == nil || e.ActorSubject == nil {
		return watchAct{}, false
	}
	token, registered := watchActTokens[e.Category]
	if !registered || !watchseat.IsSubject(*e.ActorSubject) {
		return watchAct{}, false
	}
	var p watchActPayload
	_ = json.Unmarshal(e.Payload, &p)
	act := watchAct{entry: e, token: token, actor: *e.ActorSubject, reason: p.Reason, seatID: p.SeatID, promoted: *e.RunID}
	seen := map[uuid.UUID]bool{*e.RunID: true}
	act.recipients = append(act.recipients, *e.RunID)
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

// role is the recipient's role in the act.
func (a watchAct) role(recipient uuid.UUID) string {
	if recipient == a.promoted {
		return watchActRolePromoted
	}
	return watchActRolePassed
}

// watchActNoticeStateOf folds a recipient's notice rows for actSequence.
func watchActNoticeStateOf(rows []*audit.Entry, actSequence int64) holdNoticeState {
	var st holdNoticeState
	outcome := map[int64]bool{}
	failed := map[int64]bool{}
	type claim struct {
		seq     int64
		at      time.Time
		attempt int
	}
	var claims []claim
	for _, e := range rows {
		if e == nil || e.Category != CategoryWatchActNotice {
			continue
		}
		var p watchActNoticePayload
		if json.Unmarshal(e.Payload, &p) != nil || p.ActSequence != actSequence {
			continue
		}
		switch p.Phase {
		case holdNoticePhaseClaimed:
			attempt := p.Attempt
			if attempt < 1 {
				attempt = len(claims) + 1
			}
			claims = append(claims, claim{e.Sequence, e.Timestamp, attempt})
		case holdNoticePhaseSent:
			st.sent, st.crewSequence = true, p.CrewSequence
			outcome[p.ClaimSequence] = true
		case holdNoticePhaseFailed:
			st.failed = true
			outcome[p.ClaimSequence] = true
			failed[p.ClaimSequence] = true
		case holdNoticePhaseExhausted:
			st.exhausted = true
		}
	}
	st.claims = len(claims)
	for _, c := range claims {
		if !outcome[c.seq] && c.at.After(st.pendingClaimAt) {
			st.pendingClaimAt = c.at
		}
		if failed[c.seq] {
			if due := holdNoticeRetryDue(c.at, c.attempt); due.After(st.retryAt) {
				st.retryAt = due
			}
		}
	}
	return st
}

// watchActNoticeClaimAdmits is the claim guard, evaluated under the
// recipient's run-row lock on the committed rows. It carries no
// attempt-compare (approval condition T6): each clause is the only refusal on
// the fixture that exercises it.
func watchActNoticeClaimAdmits(st holdNoticeState, now time.Time) error {
	switch {
	case st.sent, st.exhausted:
		return errWatchActNoticeClaimLost
	case st.claims >= holdNoticeMaxAttempts:
		return errWatchActNoticeClaimLost
	case !st.pendingClaimAt.IsZero() && now.Sub(st.pendingClaimAt) < holdNoticeClaimLease:
		return errWatchActNoticeClaimLost
	case now.Before(st.retryAt):
		return errWatchActNoticeClaimLost
	}
	return nil
}

// watchActDelivery is one recipient's state after a pass: sent, exhausted,
// failed, claimed (in flight elsewhere), lost (a competing claim won), or
// empty (nothing attempted: a read or append failure, or the budget).
type watchActDelivery struct {
	Recipient    uuid.UUID
	Phase        string
	CrewSequence int64
	// RecipientMissing reports the claim's guarded append failed AND the run
	// store answered run.ErrNotFound for the recipient: the one
	// non-recoverable claim failure. Nothing was claimed or sent. Any other
	// claim append failure leaves it false (retryable, counted by nobody).
	RecipientMissing bool
}

// watchActReport is one deliverWatchActNotices pass. Claims counts the
// claims this pass won (each is one send); Deferred counts recipients left
// for a later pass by the tick budget.
type watchActReport struct {
	Deliveries []watchActDelivery
	Claims     int
	Deferred   int
}

// deliverWatchActNotices runs the protocol for every recipient of act (or
// only those in only, when non-nil). budget (may be nil) caps the claims this
// pass may win and is decremented per win. It is the single place the watch
// check runs: a row that is not a watch act owes nothing.
func (s *Server) deliverWatchActNotices(ctx context.Context, e *audit.Entry, only []uuid.UUID, budget *int) (watchActReport, error) {
	var rep watchActReport
	act, ok := watchActFrom(e)
	if !ok {
		return rep, nil
	}
	if act.invalid > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch act notice: notice_runs entries are not run ids; skipped",
			slog.Int64("act_sequence", e.Sequence), slog.Int("invalid", act.invalid))
	}
	var ga audit.GuardedChainAppender
	if s.cfg.AuditRepo != nil {
		ga, _ = s.cfg.AuditRepo.(audit.GuardedChainAppender)
	}
	if ga == nil || !watchCrewSendReady(s) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch act notice: no mailbox or guarded append; the notices stay owed",
			slog.Int64("act_sequence", e.Sequence))
		return rep, errWatchActNoticeUnavailable
	}
	recipients := act.recipients
	if only != nil {
		recipients = only
	}
	for _, rcpt := range recipients {
		if budget != nil && *budget <= 0 {
			rep.Deferred++
			continue
		}
		d, won := s.deliverWatchActNotice(ctx, ga, act, rcpt, budget)
		if won {
			rep.Claims++
		}
		rep.Deliveries = append(rep.Deliveries, d)
	}
	return rep, nil
}

// deliverWatchActNotice runs one (act, recipient) obligation's protocol and
// reports whether it won a claim.
func (s *Server) deliverWatchActNotice(ctx context.Context, ga audit.GuardedChainAppender, act watchAct, rcpt uuid.UUID, budget *int) (watchActDelivery, bool) {
	d := watchActDelivery{Recipient: rcpt}
	seq := act.entry.Sequence
	now := s.nowFunc().UTC()
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, rcpt, CategoryWatchActNotice)
	if err != nil {
		s.watchActNoticeWarn(ctx, "watch act notice: notice read failed; retried next pass", act, rcpt, err)
		return d, false
	}
	st0 := watchActNoticeStateOf(rows, seq)
	inLease := !st0.pendingClaimAt.IsZero() && now.Sub(st0.pendingClaimAt) < holdNoticeClaimLease
	switch {
	case st0.sent:
		d.Phase, d.CrewSequence = holdNoticePhaseSent, st0.crewSequence
		return d, false
	case st0.exhausted:
		d.Phase = holdNoticePhaseExhausted
		return d, false
	case st0.claims >= holdNoticeMaxAttempts && !inLease:
		if s.markWatchActNoticeExhausted(ctx, ga, act, rcpt, st0.claims) {
			d.Phase = holdNoticePhaseExhausted
		}
		return d, false
	case inLease:
		d.Phase = holdNoticePhaseClaimed
		return d, false
	case now.Before(st0.retryAt):
		d.Phase = holdNoticePhaseFailed
		return d, false
	}
	if hook := watchActNoticeBeforeClaim; hook != nil {
		hook(ctx, rcpt, seq)
	}
	role := act.role(rcpt)
	attempt := st0.claims + 1
	claim, err := s.appendWatchActNoticeRow(ctx, ga, rcpt, watchActNoticePayload{
		Phase: holdNoticePhaseClaimed, ActCategory: act.entry.Category, ActSequence: seq, Act: act.token, Role: role, Attempt: attempt,
	}, func(ctx context.Context, read audit.ChainReader) error {
		rows, err := read.ListForRunByCategory(ctx, rcpt, CategoryWatchActNotice)
		if err != nil {
			return err
		}
		return watchActNoticeClaimAdmits(watchActNoticeStateOf(rows, seq), now)
	})
	if errors.Is(err, errWatchActNoticeClaimLost) {
		d.Phase = "lost"
		return d, false
	}
	if err != nil {
		if s.watchActRecipientMissing(ctx, rcpt) {
			s.watchActNoticeWarn(ctx, "watch act notice: claim append failed and the recipient run does not exist", act, rcpt, err)
			d.RecipientMissing = true
			return d, false
		}
		s.watchActNoticeWarn(ctx, "watch act notice: claim append failed; retried next pass", act, rcpt, err)
		return d, false
	}
	if budget != nil {
		*budget--
	}
	crewSeq, errorClass, serr := s.sendWatchActNotice(ctx, act, rcpt)
	outcome := watchActNoticePayload{
		ActCategory: act.entry.Category, ActSequence: seq, Act: act.token, Role: role, Attempt: attempt, ClaimSequence: claim.Sequence,
	}
	if errorClass != "" {
		s.watchActNoticeWarn(ctx, "watch act notice: send failed; retried once its backoff ends", act, rcpt, serr)
		outcome.Phase, outcome.ErrorClass = holdNoticePhaseFailed, errorClass
	} else {
		outcome.Phase, outcome.CrewSequence = holdNoticePhaseSent, crewSeq
	}
	if _, oerr := s.appendWatchActNoticeRow(ctx, ga, rcpt, outcome, nil); oerr != nil {
		// The send stands; the claim's lease expiring re-sends (at-least-once).
		s.watchActNoticeWarn(ctx, "watch act notice: outcome append failed; the claim lease decides a retry", act, rcpt, oerr)
		d.Phase = holdNoticePhaseClaimed
		return d, true
	}
	d.Phase, d.CrewSequence = outcome.Phase, crewSeq
	return d, true
}

// watchActRecipientMissing classifies a failed claim append by error
// IDENTITY: true only when the run store answers run.ErrNotFound for rcpt.
// A run store error, or no run store, is not proof the run is gone, so the
// failure stays retryable.
func (s *Server) watchActRecipientMissing(ctx context.Context, rcpt uuid.UUID) bool {
	if s.cfg.RunRepo == nil {
		return false
	}
	_, err := s.cfg.RunRepo.GetRun(ctx, rcpt)
	return errors.Is(err, run.ErrNotFound)
}

// sendWatchActNotice builds and sends one notice under the
// watchActNoticeSendTimeout deadline. errorClass is empty on success.
func (s *Server) sendWatchActNotice(ctx context.Context, act watchAct, rcpt uuid.UUID) (int64, string, error) {
	raw, err := watchActNoticeMessage(act, rcpt)
	if err != nil {
		return 0, holdNoticeErrorClassInvalid, err
	}
	sctx, cancel := context.WithTimeout(ctx, watchActNoticeSendTimeout)
	defer cancel()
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
// promoted run's notice carries the reason inline (approval condition T4).
func watchActNoticeMessage(act watchAct, rcpt uuid.UUID) ([]byte, error) {
	role := act.role(rcpt)
	summary := fmt.Sprintf("watch act %s: this run was %s", act.token, role)
	if act.seatID != "" {
		summary += " (seat " + act.seatID + ")"
	}
	reason := "by reference: read audit entry " + strconv.FormatInt(act.entry.Sequence, 10)
	if role == watchActRolePromoted {
		reason = act.reason
	}
	msg := crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion,
		Type:          crewmessage.TypeNotice,
		SenderRole:    crewmessage.RoleWatch,
		RecipientRole: crewmessage.RoleOperator,
		Anchor:        crewmessage.Anchor{RunID: rcpt.String()},
		Payload: crewmessage.Payload{
			Summary: summary,
			Detail:  "actor: " + act.actor + "\nreason: " + reason,
		},
		Evidence: []crewmessage.EvidenceReference{
			{Kind: crewmessage.EvidenceAuditEntry, Ref: strconv.FormatInt(act.entry.Sequence, 10)},
			{Kind: crewmessage.EvidenceRun, Ref: rcpt.String()},
		},
	}
	return json.Marshal(msg)
}

// markWatchActNoticeExhausted records the exhausted state once and logs a
// WARN naming the obligation. It reports whether the obligation now reads
// exhausted.
func (s *Server) markWatchActNoticeExhausted(ctx context.Context, ga audit.GuardedChainAppender, act watchAct, rcpt uuid.UUID, attempts int) bool {
	seq := act.entry.Sequence
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"watch act notice: delivery attempts exhausted; the obligation is recorded exhausted and is not retried",
		slog.String("run_id", rcpt.String()), slog.Int64("act_sequence", seq),
		slog.String("act", act.token), slog.Int("attempts", attempts))
	_, err := s.appendWatchActNoticeRow(ctx, ga, rcpt, watchActNoticePayload{
		Phase: holdNoticePhaseExhausted, ActCategory: act.entry.Category, ActSequence: seq, Act: act.token, Role: act.role(rcpt), Attempt: attempts,
	}, func(ctx context.Context, read audit.ChainReader) error {
		rows, err := read.ListForRunByCategory(ctx, rcpt, CategoryWatchActNotice)
		if err != nil {
			return err
		}
		if st := watchActNoticeStateOf(rows, seq); st.sent || st.exhausted {
			return errWatchActNoticeClaimLost
		}
		return nil
	})
	if err != nil && !errors.Is(err, errWatchActNoticeClaimLost) {
		s.watchActNoticeWarn(ctx, "watch act notice: exhausted append failed", act, rcpt, err)
		return false
	}
	return true
}

// appendWatchActNoticeRow appends one watch_act_notice row on rcpt's chain as
// the system actor. check (may be nil) runs under the run-row lock.
func (s *Server) appendWatchActNoticeRow(ctx context.Context, ga audit.GuardedChainAppender, rcpt uuid.UUID, p watchActNoticePayload,
	check audit.AppendGuard) (*audit.Entry, error) {
	return s.appendHoldSystemRow(ctx, ga, rcpt, CategoryWatchActNotice, p, check)
}

// watchActNoticeWarn logs one obligation's failure.
func (s *Server) watchActNoticeWarn(ctx context.Context, msg string, act watchAct, rcpt uuid.UUID, err error) {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg,
		slog.String("run_id", rcpt.String()), slog.Int64("act_sequence", act.entry.Sequence),
		slog.String("error", strings.TrimSpace(fmt.Sprint(err))))
}

// startWatchActNoticeDelivery delivers act's notices DETACHED: it joins
// bgWatchActNotices on the caller's goroutine, then runs the pass on its own
// goroutine with a watchActNoticeDetachedBudget budget, never inline on the
// act's request. Recipients it does not finish stay owed for the sweep.
func (s *Server) startWatchActNoticeDelivery(ctx context.Context, act *audit.Entry) {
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
// persisted: the settled set (act sequences whose every recipient is sent,
// exhausted or set aside), each pair's CONSECUTIVE missing-recipient claim
// failures, and the pairs set aside after holdNoticeMaxAttempts of them.
type watchActSweepState struct {
	settled        map[int64]bool
	missingStreaks map[watchActPairKey]int
	setAside       map[watchActPairKey]bool
}

func newWatchActSweepState() *watchActSweepState {
	return &watchActSweepState{settled: map[int64]bool{}, missingStreaks: map[watchActPairKey]int{}, setAside: map[watchActPairKey]bool{}}
}

// noteDeliveries counts one act's missing-recipient claim failures per pair;
// the holdNoticeMaxAttempts-th CONSECUTIVE one sets the pair aside with one
// ERROR. Any other outcome for the pair (its claim appended, a retryable
// append failure, a pre-check answer) resets its count: a retryable failure
// never counts toward the set-aside.
func (st *watchActSweepState) noteDeliveries(ctx context.Context, s *Server, act int64, ds []watchActDelivery) {
	for _, d := range ds {
		k := watchActPairKey{act: act, recipient: d.Recipient}
		if !d.RecipientMissing {
			delete(st.missingStreaks, k)
			continue
		}
		st.missingStreaks[k]++
		if st.missingStreaks[k] < holdNoticeMaxAttempts {
			continue
		}
		delete(st.missingStreaks, k)
		st.setAside[k] = true
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
			"watch act notice sweep: the recipient run does not exist, so the claim cannot be appended; the obligation is set aside until restart and its notice is NOT delivered",
			slog.String("run_id", d.Recipient.String()), slog.Int64("act_sequence", act),
			slog.Int("missing_recipient_passes", holdNoticeMaxAttempts))
	}
}

// watchActSweepTick is one tick's counts (logging and tests).
type watchActSweepTick struct {
	Acts      int
	Settled   int
	Claims    int
	Deferred  int
	ReadError bool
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

// sweepWatchActNotices runs one tick.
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
	var open []*audit.Entry
	for _, e := range acts {
		if e != nil && !st.settled[e.Sequence] {
			open = append(open, e)
		}
	}
	if len(open) == 0 {
		tick.Settled = len(st.settled)
		return tick
	}
	// An outcome is appended only after its act committed, so it carries a
	// larger sequence than the act: reading above the lowest unsettled act
	// sees every notice row an open act has.
	notices, err := s.readAllAfter(ctx, audit.SequenceReadParams{
		Categories: []string{CategoryWatchActNotice}, After: open[0].Sequence - 1, Limit: watchActNoticeSweepPageLimit,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch act notice sweep: notice read failed; tick abandoned with nothing sent, retried from sequence 0 next tick",
			slog.String("error", err.Error()))
		tick.ReadError = true
		return tick
	}
	byPair := map[watchActPairKey][]*audit.Entry{}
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
	now := s.nowFunc().UTC()
	budget := watchActNoticeTickBudget
	for _, e := range open {
		act, ok := watchActFrom(e)
		if !ok {
			st.settled[e.Sequence] = true // not a watch act: owes nothing
			continue
		}
		var owed []uuid.UUID
		for _, rcpt := range act.recipients {
			k := watchActPairKey{act: e.Sequence, recipient: rcpt}
			ps := watchActNoticeStateOf(byPair[k], e.Sequence)
			if !ps.sent && !ps.exhausted && !st.setAside[k] {
				owed = append(owed, rcpt)
			}
		}
		if len(owed) == 0 {
			st.settled[e.Sequence] = true
			continue
		}
		if now.Sub(e.Timestamp) < watchActNoticeSweepGrace {
			continue // the inline delivery's turn
		}
		if budget <= 0 {
			tick.Deferred += len(owed)
			continue
		}
		rep, err := s.deliverWatchActNotices(ctx, e, owed, &budget)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch act notice sweep: delivery unavailable; retried next tick",
				slog.Int64("act_sequence", e.Sequence), slog.String("error", err.Error()))
			continue
		}
		st.noteDeliveries(ctx, s, e.Sequence, rep.Deliveries)
		tick.Claims += rep.Claims
		tick.Deferred += rep.Deferred
	}
	tick.Settled = len(st.settled)
	return tick
}
