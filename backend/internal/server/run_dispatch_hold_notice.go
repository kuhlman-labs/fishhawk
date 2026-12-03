package server

// run_dispatch_hold_notice.go delivers the MANDATORY NOTICES of a
// watch-protected dispatch hold (E116.5 / #5714, ADR-151 D2(a)): every act on
// a watch-set episode, and every release or supersede of one, owes the
// operator a crew notice, and a human clear or a supersede also owes the
// watch one.
//
// Obligations are DERIVED from the held run's own chain (holdNoticeObligations),
// never queued: a watch-setter set row, a supersede set row, a renewal of a
// watch-protected episode and a cleared row ending one. So a crash, a failed
// send or a missed trigger loses nothing: the next deliverHoldNotices call (the
// verb, the walk or the traffic-independent sweep) finds the obligation again.
//
// Protocol, per (act_sequence, recipient), each step a row on the held run's
// chain (run_dispatch_hold_notice):
//
//  1. CLAIM: a guarded append of phase claimed, refused under the run-row lock
//     when the obligation has a sent or exhausted row, a claim younger than
//     holdNoticeClaimLease with no outcome, a FAILED attempt still inside its
//     retry backoff (holdNoticeRetryBackoff: 30 s, 1 m, 2 m, 4 m after
//     attempts 1-4, from the failed claim's time), or holdNoticeMaxAttempts
//     claims.
//  2. SEND: only after a winning claim. A *crewmessage.ProjectionError counts
//     as sent (the chain entry committed; re-sending would record it twice).
//  3. OUTCOME: phase sent (crew_sequence) or phase failed (error_class).
//
// A lost claim sends nothing. Delivery is AT-LEAST-ONCE, never exactly-once:
// Mailbox.Send owns its own transaction, so a crash after a committed send and
// before its outcome row leaves a claim with no outcome, and once the lease
// passes the next caller claims and sends again (#5714 condition Q4). After
// holdNoticeMaxAttempts claims with no sent row the obligation is EXHAUSTED:
// one phase exhausted row names it (the surfaced state) and a WARN is logged.
//
// CONTENT (#5714 condition Q3). The OPERATOR notice is run-anchored (the crew
// schema admits only a run anchor for the operator recipient), and a run-bound
// reader of the held run can read that lane. It therefore carries the act's
// REASON inline (GET /v0/runs/{id} already shows that reader its own hold's
// reason) plus a server-composed summary from a closed vocabulary, and its
// evidence is exactly [{audit_entry: act sequence}, {run: held run}]. The
// cross-run detail, evidence_paths, until_merged target run ids and PR numbers
// and expires_at, never enters it: the operator reads that BY REFERENCE through
// the audit_entry, a row reads.go withholds from run-bound readers. The WATCH
// notice is repository-anchored (the global chain, which a run-bound token
// cannot read) and carries the reason and the acting subject.
//
// SENDER ROLE (holdNoticeSenderRole) mirrors the crew send route's derivation
// from the actual actor: a watch subject sends as watch, a first-officer seat
// as first_officer, any other identity as captain; a system release sends as
// the released episode's setter role. The real actor subject is always the
// mailbox Actor and is named in the notice detail.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Notice recipients.
const (
	holdNoticeRecipientOperator = "operator"
	holdNoticeRecipientWatch    = "watch"
)

// Act tokens: the closed vocabulary a notice summary is composed from.
const (
	holdNoticeActSet                  = "watch_set"
	holdNoticeActSupersede            = "supersede"
	holdNoticeActRenew                = "renew"
	holdNoticeActWatchClear           = "watch_clear"
	holdNoticeActHumanClear           = "human_clear"
	holdNoticeActReleaseExpired       = "release_expired"
	holdNoticeActReleaseUntilMerged   = "release_until_merged_satisfied"
	holdNoticeActReleaseSuperseded    = "release_superseded"
	holdNoticeDetachedBudget          = 30 * time.Second
	holdNoticeErrorClassSend          = "send_failed"
	holdNoticeErrorClassInvalid       = "message_invalid"
	holdNoticeErrorClassRunUnreadable = "run_unreadable"
)

// holdNoticeSender is the mailbox seam: *crewmessage.Mailbox satisfies it.
type holdNoticeSender interface {
	Send(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error)
}

// holdNoticeMailbox resolves the sender; nil means no notice can be sent. A var
// ONLY so a unit test can substitute a fake.
var holdNoticeMailbox = holdNoticeMailboxFromConfig

// holdNoticeMailboxFromConfig is the production resolver. The explicit nil
// check runs BEFORE the interface assignment: a nil *Mailbox inside the
// interface would be a non-nil sender (the upkeep_inflight.go precedent).
func holdNoticeMailboxFromConfig(s *Server) holdNoticeSender {
	if s.cfg.CrewMailbox == nil {
		return nil
	}
	return s.cfg.CrewMailbox
}

// holdNoticeBeforeClaim is a test-only hook run before each claim's guarded
// append, so a test can land a competing claim in that window.
var holdNoticeBeforeClaim func(ctx context.Context, runID uuid.UUID, actSequence int64, recipient string)

// errHoldNoticeUnavailable: no mailbox, no audit repository or no guarded
// append; nothing was claimed, so no attempt is spent.
var errHoldNoticeUnavailable = errors.New("dispatch hold notice: needs the crew mailbox and the audit repository's guarded append")

// errHoldNoticeClaimLost: the claim guard refused (sent, exhausted, an
// in-lease claim, or the attempt cap). Nothing is sent.
var errHoldNoticeClaimLost = errors.New("dispatch hold notice: claim lost")

// holdNoticeObligation is one notice owed for an act row.
type holdNoticeObligation struct {
	ActSequence int64
	Act         string
	Recipient   string
	// Reason is the act's own reason, rendered inline (condition Q3).
	Reason string
	// ActorSubject is the real actor of the act (system:dispatch-hold for a
	// system release).
	ActorSubject string
	// Episode is the set row of the episode the act is about.
	Episode *audit.Entry
}

// holdNoticeDelivery is one obligation's state after a deliverHoldNotices
// pass. Phase is sent, exhausted, failed, claimed (in flight on another
// caller) or empty (nothing attempted, e.g. unavailable).
type holdNoticeDelivery struct {
	ActSequence  int64
	Recipient    string
	Phase        string
	CrewSequence int64
}

// holdNoticeReport is a deliverHoldNotices pass's result. Outstanding counts
// the obligations neither sent nor exhausted; NextDue is the earliest instant
// a further pass can make progress on one (zero when none is outstanding).
type holdNoticeReport struct {
	Deliveries  []holdNoticeDelivery
	Outstanding int
	NextDue     time.Time
}

// holdNoticeOperatorSequence returns the crew sequence of the operator notice
// sent for actSequence in r.
func (r holdNoticeReport) holdNoticeOperatorSequence(actSequence int64) (int64, bool) {
	for _, d := range r.Deliveries {
		if d.ActSequence == actSequence && d.Recipient == holdNoticeRecipientOperator && d.Phase == holdNoticePhaseSent {
			return d.CrewSequence, true
		}
	}
	return 0, false
}

// holdNoticeActor returns a row's actor subject: the payload's actor, else the
// row's actor_subject.
func holdNoticeActor(e *audit.Entry) string {
	var p struct {
		Actor string `json:"actor"`
	}
	_ = decodeHoldPayload(e, &p)
	if p.Actor == "" && e != nil && e.ActorSubject != nil {
		return *e.ActorSubject
	}
	return p.Actor
}

// holdNoticeReason returns a row's reason field.
func holdNoticeReason(e *audit.Entry) string {
	var p struct {
		Reason string `json:"reason"`
	}
	_ = decodeHoldPayload(e, &p)
	return p.Reason
}

// holdNoticeObligations derives the notices owed by runID's chain: sets,
// clears and renewals, each list in any order.
func holdNoticeObligations(sets, clears, renewals []*audit.Entry) []holdNoticeObligation {
	bySeq := make(map[int64]*audit.Entry, len(sets))
	for _, e := range sets {
		if e != nil {
			bySeq[e.Sequence] = e
		}
	}
	var out []holdNoticeObligation
	for _, e := range sets {
		if e == nil {
			continue
		}
		f, _ := decodeHoldSetFields(e)
		switch {
		case watchSetEpisode(e):
			out = append(out, holdNoticeObligation{ActSequence: e.Sequence, Act: holdNoticeActSet, Recipient: holdNoticeRecipientOperator,
				Reason: holdNoticeReason(e), ActorSubject: holdNoticeActor(e), Episode: e})
		case f.SupersedesWatchSetSequence > 0:
			for _, rcpt := range []string{holdNoticeRecipientOperator, holdNoticeRecipientWatch} {
				out = append(out, holdNoticeObligation{ActSequence: e.Sequence, Act: holdNoticeActSupersede, Recipient: rcpt,
					Reason: holdNoticeReason(e), ActorSubject: holdNoticeActor(e), Episode: e})
			}
		}
	}
	for _, e := range renewals {
		p, ok := decodeHoldRenewed(e)
		if !ok {
			continue
		}
		set := bySeq[p.RenewsSetSequence]
		if set == nil || !watchProtectedEpisode(set) {
			continue
		}
		actor := p.Actor
		if actor == "" && e.ActorSubject != nil {
			actor = *e.ActorSubject
		}
		out = append(out, holdNoticeObligation{ActSequence: e.Sequence, Act: holdNoticeActRenew, Recipient: holdNoticeRecipientOperator,
			Reason: p.Reason, ActorSubject: actor, Episode: set})
	}
	for _, e := range clears {
		var p runDispatchHoldAuditPayload
		if !decodeHoldPayload(e, &p) || p.ClearsSetSequence <= 0 {
			continue // a legacy clear ends no watch episode (none existed pre-#5714)
		}
		set := bySeq[p.ClearsSetSequence]
		if set == nil || !watchProtectedEpisode(set) {
			continue
		}
		f, _ := decodeHoldClearFields(e)
		actor := holdNoticeActor(e)
		base := holdNoticeObligation{ActSequence: e.Sequence, Recipient: holdNoticeRecipientOperator,
			Reason: p.Reason, ActorSubject: actor, Episode: set}
		switch {
		case f.Release == dispatchHoldReleaseExpired:
			base.Act = holdNoticeActReleaseExpired
		case f.Release == dispatchHoldReleaseSuperseded:
			base.Act = holdNoticeActReleaseSuperseded
		case f.Release == dispatchHoldReleaseUntilMergedSatisfied,
			actor == runDispatchHoldSystemActor && p.Reason == runDispatchHoldReasonUntilMerged:
			base.Act = holdNoticeActReleaseUntilMerged
		case watchseat.IsSubject(actor):
			base.Act = holdNoticeActWatchClear
		default:
			base.Act = holdNoticeActHumanClear
		}
		out = append(out, base)
		if base.Act == holdNoticeActHumanClear {
			w := base
			w.Recipient = holdNoticeRecipientWatch
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ActSequence != out[j].ActSequence {
			return out[i].ActSequence < out[j].ActSequence
		}
		return out[i].Recipient < out[j].Recipient
	})
	return out
}

// holdNoticeSenderRole derives the notice's sender role from the act's real
// actor (#5714 R10b), mirroring the crew send route: a watch subject sends as
// watch, a first-officer seat as first_officer, any other identity as captain
// (an operator identity sends as captain). A system release sends as the
// released episode's setter role: watch for a watch-set episode, captain
// otherwise.
func holdNoticeSenderRole(actorSubject string, episode *audit.Entry) crewmessage.Role {
	switch {
	case actorSubject == runDispatchHoldSystemActor:
		if watchSetEpisode(episode) {
			return crewmessage.RoleWatch
		}
		return crewmessage.RoleCaptain
	case firstofficer.IsSeatSubject(actorSubject):
		return crewmessage.RoleFirstOfficer
	case watchseat.IsSubject(actorSubject):
		return crewmessage.RoleWatch
	}
	return crewmessage.RoleCaptain
}

// holdNoticeMailboxActor is the mailbox Actor of a notice: always the real
// actor subject.
func holdNoticeMailboxActor(actorSubject string) crewmessage.Actor {
	if actorSubject == runDispatchHoldSystemActor || actorSubject == "" {
		return crewmessage.Actor{Kind: audit.ActorSystem, Subject: runDispatchHoldSystemActor}
	}
	return crewmessage.Actor{Kind: actorKindForSubject(actorSubject), Subject: actorSubject}
}

// holdNoticeSummary composes the one-sentence summary from the closed
// vocabulary only: act, setter kind, episode sequence, release token, seat id.
func holdNoticeSummary(ob holdNoticeObligation) string {
	setter := setterOf(ob.Episode)
	seq := int64(0)
	if ob.Episode != nil {
		seq = ob.Episode.Sequence
	}
	s := fmt.Sprintf("dispatch hold %s on episode %d (setter %s", ob.Act, seq, setter.Kind)
	if setter.SeatID != "" {
		s += ", seat " + setter.SeatID
	}
	return s + ")"
}

// holdNoticeMessage builds the crew-message-v1 document for ob on heldRun.
// The operator notice carries the reason inline and NO cross-run detail
// (condition Q3); the watch notice is repository-anchored.
func holdNoticeMessage(ob holdNoticeObligation, heldRun *run.Run) ([]byte, *uuid.UUID, error) {
	msg := crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion,
		Type:          crewmessage.TypeNotice,
		SenderRole:    holdNoticeSenderRole(ob.ActorSubject, ob.Episode),
		Payload: crewmessage.Payload{
			Summary: holdNoticeSummary(ob),
			Detail:  "actor: " + ob.ActorSubject + "\nreason: " + ob.Reason,
		},
		Evidence: []crewmessage.EvidenceReference{
			{Kind: crewmessage.EvidenceAuditEntry, Ref: strconv.FormatInt(ob.ActSequence, 10)},
			{Kind: crewmessage.EvidenceRun, Ref: heldRun.ID.String()},
		},
	}
	var account *uuid.UUID
	switch ob.Recipient {
	case holdNoticeRecipientWatch:
		msg.RecipientRole = crewmessage.RoleWatch
		msg.Anchor = crewmessage.Anchor{Repository: heldRun.Repo}
		if id, err := uuid.Parse(heldRun.AccountID); err == nil {
			account = &id
		}
	default:
		msg.RecipientRole = crewmessage.RoleOperator
		msg.Anchor = crewmessage.Anchor{RunID: heldRun.ID.String()}
	}
	raw, err := json.Marshal(msg)
	return raw, account, err
}

// holdNoticeState is one obligation's protocol state read from notice rows.
type holdNoticeState struct {
	sent, exhausted bool
	crewSequence    int64
	claims          int
	// pendingClaimAt is the newest claim with no outcome, zero when none.
	pendingClaimAt time.Time
	failed         bool
	// retryAt is the end of the newest FAILED attempt's retry backoff: no
	// claim is admitted before it. Zero when no attempt failed.
	retryAt time.Time
}

// holdNoticeRetryBackoff is the spacing after FAILED attempt n:
// holdNoticeRetryBackoffBase*2^(n-1) for n in 1..holdNoticeMaxAttempts-1, and
// none after the last attempt (its failure exhausts the obligation).
func holdNoticeRetryBackoff(attempt int) time.Duration {
	if attempt < 1 || attempt >= holdNoticeMaxAttempts {
		return 0
	}
	return holdNoticeRetryBackoffBase << (attempt - 1)
}

// holdNoticeRetryDue is when the attempt claimed at claimedAt may be retried
// after it FAILED.
func holdNoticeRetryDue(claimedAt time.Time, attempt int) time.Time {
	return claimedAt.Add(holdNoticeRetryBackoff(attempt))
}

// holdNoticeStateOf folds the notice rows for (actSequence, recipient).
func holdNoticeStateOf(rows []*audit.Entry, actSequence int64, recipient string) holdNoticeState {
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
		var p dispatchHoldNoticePayload
		if !decodeHoldPayload(e, &p) || p.ActSequence != actSequence || p.Recipient != recipient {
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

// holdNoticesOwed reports whether any obligation the chain (sets, clears and
// renewals) derives is OWED in notices: neither sent nor exhausted. That is an
// obligation never claimed, a claim with no outcome yet (in flight here or on
// another caller, or a send-committed crash), or a failed outcome still under
// holdNoticeMaxAttempts (the cap's next pass records it exhausted).
//
// due is the earliest instant a pass can progress an owed obligation: the end
// of its retry backoff for a failed attempt still inside it, else now. The
// callers treat a due after now as a DEADLINE: the obligation stays owed
// (the run is never settled past it) but no pass is spent on it before then.
func holdNoticesOwed(sets, clears, renewals, notices []*audit.Entry, now time.Time) (owed bool, due time.Time) {
	for _, ob := range holdNoticeObligations(sets, clears, renewals) {
		st := holdNoticeStateOf(notices, ob.ActSequence, ob.Recipient)
		if st.sent || st.exhausted {
			continue
		}
		at := now
		if st.pendingClaimAt.IsZero() && now.Before(st.retryAt) {
			at = st.retryAt
		}
		if !owed || at.Before(due) {
			due = at
		}
		owed = true
	}
	return owed, due
}

// deliverHoldNotices derives runID's notice obligations and runs the claim /
// send / outcome protocol for each outstanding one. Terminal runs are NOT
// skipped. A per-obligation failure is logged and recorded as phase failed;
// the returned error is reserved for a pass that could not read the chain or
// has no mailbox / guarded append (errHoldNoticeUnavailable).
func (s *Server) deliverHoldNotices(ctx context.Context, runID uuid.UUID) (holdNoticeReport, error) {
	var rep holdNoticeReport
	if s.cfg.AuditRepo == nil {
		return rep, errHoldNoticeUnavailable
	}
	read := s.cfg.AuditRepo
	sets, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet)
	if err != nil {
		return rep, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldSet, err)
	}
	clears, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldCleared)
	if err != nil {
		return rep, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldCleared, err)
	}
	renewals, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldRenewed)
	if err != nil {
		return rep, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldRenewed, err)
	}
	obligations := holdNoticeObligations(sets, clears, renewals)
	if len(obligations) == 0 {
		return rep, nil
	}
	notices, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
	if err != nil {
		return rep, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldNotice, err)
	}
	now := s.nowFunc().UTC()
	var open []holdNoticeObligation
	for _, ob := range obligations {
		st := holdNoticeStateOf(notices, ob.ActSequence, ob.Recipient)
		switch {
		case st.sent:
			rep.Deliveries = append(rep.Deliveries, holdNoticeDelivery{ob.ActSequence, ob.Recipient, holdNoticePhaseSent, st.crewSequence})
		case st.exhausted:
			rep.Deliveries = append(rep.Deliveries, holdNoticeDelivery{ob.ActSequence, ob.Recipient, holdNoticePhaseExhausted, 0})
		default:
			open = append(open, ob)
		}
	}
	if len(open) == 0 {
		return rep, nil
	}
	sender := holdNoticeMailbox(s)
	ga, guarded := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	if sender == nil || !guarded {
		rep.Outstanding = len(open)
		rep.NextDue = now
		return rep, errHoldNoticeUnavailable
	}
	var heldRun *run.Run
	if s.cfg.RunRepo != nil {
		heldRun, err = s.cfg.RunRepo.GetRun(ctx, runID)
	}
	if heldRun == nil {
		if err == nil {
			err = errors.New("no run repository")
		}
		rep.Outstanding = len(open)
		rep.NextDue = now
		return rep, fmt.Errorf("read held run %s: %w", runID, err)
	}
	for _, ob := range open {
		d, due := s.deliverHoldNotice(ctx, ga, sender, heldRun, ob, now)
		rep.Deliveries = append(rep.Deliveries, d)
		if d.Phase == holdNoticePhaseSent || d.Phase == holdNoticePhaseExhausted {
			continue
		}
		rep.Outstanding++
		if rep.NextDue.IsZero() || due.Before(rep.NextDue) {
			rep.NextDue = due
		}
	}
	return rep, nil
}

// deliverHoldNotice runs one obligation's protocol. due is when a further
// pass can make progress on it (the retry backoff's end after a failed send;
// the claim lease's end for one in flight elsewhere).
func (s *Server) deliverHoldNotice(ctx context.Context, ga audit.GuardedChainAppender, sender holdNoticeSender,
	heldRun *run.Run, ob holdNoticeObligation, now time.Time) (holdNoticeDelivery, time.Time) {
	d := holdNoticeDelivery{ActSequence: ob.ActSequence, Recipient: ob.Recipient}
	runID := heldRun.ID
	// The attempt cap: an obligation whose claims are spent is EXHAUSTED.
	notices, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
	if err != nil {
		s.holdNoticeWarn(ctx, "dispatch hold notice: notice read failed; retried next pass", runID, ob, err)
		return d, now
	}
	st0 := holdNoticeStateOf(notices, ob.ActSequence, ob.Recipient)
	if st0.claims >= holdNoticeMaxAttempts && (st0.pendingClaimAt.IsZero() || now.Sub(st0.pendingClaimAt) >= holdNoticeClaimLease) {
		if s.markHoldNoticeExhausted(ctx, ga, runID, ob, st0.claims) {
			d.Phase = holdNoticePhaseExhausted
		}
		return d, now
	}
	if st0.pendingClaimAt.IsZero() && now.Before(st0.retryAt) {
		// A failed attempt's retry backoff: no claim, no attempt spent.
		d.Phase = holdNoticePhaseFailed
		return d, st0.retryAt
	}
	if hook := holdNoticeBeforeClaim; hook != nil {
		hook(ctx, runID, ob.ActSequence, ob.Recipient)
	}
	attempt := st0.claims + 1
	claim, err := s.appendHoldNoticeRow(ctx, ga, runID, dispatchHoldNoticePayload{
		Phase: holdNoticePhaseClaimed, ActSequence: ob.ActSequence, Act: ob.Act, Recipient: ob.Recipient, Attempt: attempt,
	}, func(ctx context.Context, read audit.ChainReader) error {
		rows, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
		if err != nil {
			return err
		}
		return holdNoticeClaimAdmits(holdNoticeStateOf(rows, ob.ActSequence, ob.Recipient), attempt, now)
	})
	if errors.Is(err, errHoldNoticeClaimLost) {
		// Another caller owns it (or it settled): send nothing.
		rows, rerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
		if rerr == nil {
			st := holdNoticeStateOf(rows, ob.ActSequence, ob.Recipient)
			switch {
			case st.sent:
				d.Phase, d.CrewSequence = holdNoticePhaseSent, st.crewSequence
				return d, now
			case st.exhausted:
				d.Phase = holdNoticePhaseExhausted
				return d, now
			case !st.pendingClaimAt.IsZero():
				d.Phase = holdNoticePhaseClaimed
				return d, st.pendingClaimAt.Add(holdNoticeClaimLease)
			case now.Before(st.retryAt):
				d.Phase = holdNoticePhaseFailed
				return d, st.retryAt
			}
		}
		return d, now
	}
	if err != nil {
		s.holdNoticeWarn(ctx, "dispatch hold notice: claim append failed; retried next pass", runID, ob, err)
		return d, now
	}
	raw, account, err := holdNoticeMessage(ob, heldRun)
	var crewSeq int64
	errorClass := ""
	if err != nil {
		errorClass = holdNoticeErrorClassInvalid
	} else {
		row, serr := sender.Send(ctx, crewmessage.SendParams{
			RawMessage: raw, Actor: holdNoticeMailboxActor(ob.ActorSubject), AccountID: account,
		})
		var pe *crewmessage.ProjectionError
		switch {
		case errors.As(serr, &pe):
			crewSeq = pe.Sequence
		case serr != nil:
			err = serr
			errorClass = holdNoticeErrorClassSend
			var pErr *crewmessage.ParseError
			var sErr *crewmessage.SchemaError
			if errors.As(serr, &pErr) || errors.As(serr, &sErr) {
				errorClass = holdNoticeErrorClassInvalid
			}
		case row != nil:
			crewSeq = row.SentSequence
		}
	}
	outcome := dispatchHoldNoticePayload{
		ActSequence: ob.ActSequence, Act: ob.Act, Recipient: ob.Recipient, Attempt: attempt, ClaimSequence: claim.Sequence,
	}
	if errorClass != "" {
		s.holdNoticeWarn(ctx, "dispatch hold notice: send failed; retried once its backoff ends", runID, ob, err)
		outcome.Phase, outcome.ErrorClass = holdNoticePhaseFailed, errorClass
	} else {
		outcome.Phase, outcome.CrewSequence = holdNoticePhaseSent, crewSeq
	}
	if _, oerr := s.appendHoldNoticeRow(ctx, ga, runID, outcome, nil); oerr != nil {
		// The send stands; the claim's lease expiring re-sends (at-least-once).
		s.holdNoticeWarn(ctx, "dispatch hold notice: outcome append failed; the claim lease decides a retry", runID, ob, oerr)
		d.Phase = holdNoticePhaseClaimed
		return d, now.Add(holdNoticeClaimLease)
	}
	if errorClass != "" {
		d.Phase = holdNoticePhaseFailed
		if attempt >= holdNoticeMaxAttempts && s.markHoldNoticeExhausted(ctx, ga, runID, ob, attempt) {
			d.Phase = holdNoticePhaseExhausted
		}
		claimedAt := claim.Timestamp
		if claimedAt.IsZero() {
			claimedAt = now
		}
		return d, holdNoticeRetryDue(claimedAt, attempt)
	}
	d.Phase, d.CrewSequence = holdNoticePhaseSent, crewSeq
	return d, now
}

// holdNoticeClaimAdmits is the claim guard, evaluated under the run-row lock
// on the committed notice rows: it refuses (errHoldNoticeClaimLost) when the
// obligation was sent or exhausted, its claims are spent, a claim younger than
// the lease has no outcome, a failed attempt's retry backoff has not ended, or
// any claim landed since the caller read attempt (a competing claim won).
func holdNoticeClaimAdmits(st holdNoticeState, attempt int, now time.Time) error {
	switch {
	case st.sent, st.exhausted, st.claims >= holdNoticeMaxAttempts:
		return errHoldNoticeClaimLost
	case !st.pendingClaimAt.IsZero() && now.Sub(st.pendingClaimAt) < holdNoticeClaimLease:
		return errHoldNoticeClaimLost
	case now.Before(st.retryAt):
		return errHoldNoticeClaimLost
	case st.claims+1 != attempt:
		return errHoldNoticeClaimLost
	}
	return nil
}

// markHoldNoticeExhausted records the surfaced exhausted state once and logs a
// WARN naming the obligation (#5714 condition Q4). It reports whether the
// obligation now reads exhausted.
func (s *Server) markHoldNoticeExhausted(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, ob holdNoticeObligation, attempts int) bool {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"dispatch hold notice: delivery attempts exhausted; the obligation is recorded exhausted and is not retried",
		slog.String("run_id", runID.String()), slog.Int64("act_sequence", ob.ActSequence),
		slog.String("act", ob.Act), slog.String("recipient", ob.Recipient), slog.Int("attempts", attempts))
	_, err := s.appendHoldNoticeRow(ctx, ga, runID, dispatchHoldNoticePayload{
		Phase: holdNoticePhaseExhausted, ActSequence: ob.ActSequence, Act: ob.Act, Recipient: ob.Recipient, Attempt: attempts,
	}, func(ctx context.Context, read audit.ChainReader) error {
		rows, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
		if err != nil {
			return err
		}
		if st := holdNoticeStateOf(rows, ob.ActSequence, ob.Recipient); st.sent || st.exhausted {
			return errHoldNoticeClaimLost
		}
		return nil
	})
	if err != nil && !errors.Is(err, errHoldNoticeClaimLost) {
		s.holdNoticeWarn(ctx, "dispatch hold notice: exhausted append failed", runID, ob, err)
		return false
	}
	return true
}

// appendHoldNoticeRow appends one run_dispatch_hold_notice row as the system
// actor. check (may be nil) runs under the run-row lock.
func (s *Server) appendHoldNoticeRow(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, p dispatchHoldNoticePayload,
	check audit.AppendGuard) (*audit.Entry, error) {
	return s.appendHoldSystemRow(ctx, ga, runID, CategoryRunDispatchHoldNotice, p, check)
}

// appendHoldSystemRow is the shared guarded system append of the notice and
// delay protocols. check (may be nil) runs under the run-row lock.
func (s *Server) appendHoldSystemRow(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, category string,
	payload any, check audit.AppendGuard) (*audit.Entry, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if check == nil {
		check = func(context.Context, audit.ChainReader) error { return nil }
	}
	kind, subject := audit.ActorSystem, runDispatchHoldSystemActor
	return ga.AppendChainedGuarded(ctx, audit.ChainAppendParams{
		RunID: runID, Timestamp: s.nowFunc().UTC(), Category: category, ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	}, check)
}

// holdNoticeWarn logs one obligation's failure.
func (s *Server) holdNoticeWarn(ctx context.Context, msg string, runID uuid.UUID, ob holdNoticeObligation, err error) {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg,
		slog.String("run_id", runID.String()), slog.Int64("act_sequence", ob.ActSequence),
		slog.String("recipient", ob.Recipient), slog.String("error", strings.TrimSpace(fmt.Sprint(err))))
}

// deliverHoldNoticesDetached runs deliverHoldNotices on a goroutine tracked by
// bgHoldNotices with a holdNoticeDetachedBudget budget, never inline on a read
// or marker path.
func (s *Server) deliverHoldNoticesDetached(ctx context.Context, runID uuid.UUID) {
	s.bgHoldNotices.Add(1)
	go func() {
		defer s.bgHoldNotices.Done()
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), holdNoticeDetachedBudget)
		defer cancel()
		if _, err := s.deliverHoldNotices(dctx, runID); err != nil {
			s.cfg.Logger.LogAttrs(dctx, slog.LevelWarn, "dispatch hold notice: detached delivery failed; the sweep retries it",
				slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		}
	}()
}
