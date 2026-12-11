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
// chain (run_dispatch_hold_notice): the SHARED notice-obligation model of
// notice_obligation.go (#6184: OWED / SENT / REFUSED, the delivery contract,
// the lease rule, the read and park bounds, the D60 Q2 legacy fold). Every
// claim and outcome row carries the obligation's dedupe_key (holdNoticeKey),
// also written into the notice's detail.
//
//  1. PRE-READ: the obligation's newest noticeObligationReadLimit rows above
//     the act for the recipient (s.noticeRows), under one noticeClaimTimeout
//     context that also covers the claim. SENT or REFUSED is terminal; an
//     obligation inside its retryAt reports Due. A LEGACY obligation (a
//     pre-#6184 exhausted row, folded OWED) is delivered like any other: a
//     terminal held run is notified as today (approval condition C2).
//  2. CLAIM: noticeClaim, which derives the attempt under the held run's
//     run-row lock and refuses a sent, refused or not-yet-due obligation
//     (noticeClaimAdmits); there is no attempt-count bound.
//  3. SEND: only after a winning claim, under the ABSOLUTE
//     noticeSendDeadline(claim stamp); below noticeMinSendWindow, checked
//     again immediately before the mailbox call, a failed lease_short row
//     (with retry_at) is written instead. A
//     *crewmessage.ProjectionError counts as sent (the chain entry committed;
//     re-sending would record it twice).
//  4. OUTCOME: phase sent (crew_sequence); phase refused for message_invalid
//     (logged at ERROR, never retried); phase failed (error_class, retry_at =
//     stamp + noticeRetryBackoff(attempt)) for every other failure, which
//     stays owed under capped backoff. The outcome append runs on
//     noticeOutcomeContext; if it fails, the obligation reports claimed with
//     Due = stamp + backoff (its wakeAt; the claim is re-admitted at stamp +
//     max(lease, backoff)).
//
// A lost claim sends nothing. Delivery is AT-LEAST-ONCE with a stable
// dedupe_key, never exactly-once: Mailbox.Send owns its own transaction, so a
// crash after a committed send and before its outcome row leaves a claim with
// no outcome, and once its lease and backoff pass the next caller claims and
// sends again (#5714 condition Q4).
//
// PATHS. Outside the sweep each trigger runs ONE pass over the run's own
// obligations (at most 2 per act): the verb and the clearance commit inline
// per committed act; a walk-committed release and a walk read finding a due
// obligation (retryHoldNoticesIfOwed) detached (deliverHoldNoticesDetached,
// holdNoticeDetachedBudget). The sweep (run_dispatch_hold_watch_sweep.go)
// marks its context sweep-owned, so a release it commits spawns no detached
// pass: its own scheduler delivers it within the tick budget. Across all
// callers the guard admits one claim per obligation per due window.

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

// holdNoticeDelivery is one obligation's state after a pass. Phase is sent or
// refused (terminal), failed or claimed (owed; Due is the next admissible
// claim), lost (the guard refused a claim), or empty (nothing claimed: a read
// failure or a claim-append failure).
type holdNoticeDelivery struct {
	ActSequence  int64
	Recipient    string
	Phase        string
	CrewSequence int64
	// Due is the earliest instant the owed obligation could next be claimable
	// (its wakeAt: an outcome-less claim counts from stamp + backoff, since
	// its failed outcome may still land); zero means now.
	Due time.Time
	// Won reports this pass appended a claim.
	Won bool
	// LeaseShort reports the won claim's send window was below
	// noticeMinSendWindow: a failed lease_short row was written, nothing sent.
	LeaseShort bool
	// ClaimErr is the claim's guarded-append failure (not a guard refusal).
	ClaimErr error
	// ReadErr is the obligation's pre-read failure: nothing was claimed. The
	// inline pass logs it; the sweep parks the obligation (D74 item v).
	ReadErr error
}

// holdNoticeReport is a deliverHoldNotices pass's result. Outstanding counts
// the obligations neither sent nor refused; NextDue is the earliest instant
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
// (condition Q3); the watch notice is repository-anchored. The detail's last
// line is the obligation's dedupe_key, whose ids (the held run and the act
// sequence) are already the evidence.
func holdNoticeMessage(ob holdNoticeObligation, heldRun *run.Run) ([]byte, *uuid.UUID, error) {
	msg := crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion,
		Type:          crewmessage.TypeNotice,
		SenderRole:    holdNoticeSenderRole(ob.ActorSubject, ob.Episode),
		Payload: crewmessage.Payload{
			Summary: holdNoticeSummary(ob),
			Detail:  noticeDetailWithKey("actor: "+ob.ActorSubject+"\nreason: "+ob.Reason, holdNoticeKey(heldRun.ID, ob.ActSequence, ob.Recipient)),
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

// holdNoticeRetryBackoff is the DELAY ESCALATION's spacing after FAILED
// attempt n (run_dispatch_hold_delay.go only, until #6190):
// holdNoticeRetryBackoffBase*2^(n-1) for n in 1..holdNoticeMaxAttempts-1, and
// none after the last attempt. A hold notice uses noticeRetryBackoff.
func holdNoticeRetryBackoff(attempt int) time.Duration {
	if attempt < 1 || attempt >= holdNoticeMaxAttempts {
		return 0
	}
	return holdNoticeRetryBackoffBase << (attempt - 1)
}

// holdNoticeRetryDue is when the DELAY ESCALATION attempt claimed at
// claimedAt may be retried after it FAILED (run_dispatch_hold_delay.go only).
func holdNoticeRetryDue(claimedAt time.Time, attempt int) time.Time {
	return claimedAt.Add(holdNoticeRetryBackoff(attempt))
}

// holdNoticeStateOf folds the notice rows for (actSequence, recipient)
// through the shared model (foldNotice).
func holdNoticeStateOf(rows []*audit.Entry, actSequence int64, recipient string) noticeState {
	return foldNotice(noticeRowsOf(rows, CategoryRunDispatchHoldNotice, actSequence, recipient))
}

// holdNoticeQuery is one obligation's bounded read: the held run's notice
// rows above the act for recipient, newest noticeObligationReadLimit, plus the
// pinned legacy-fold rows (noticePinPhases).
func holdNoticeQuery(heldRun uuid.UUID, ob holdNoticeObligation) audit.ObligationQuery {
	return audit.ObligationQuery{RunID: heldRun, Category: CategoryRunDispatchHoldNotice, ActSequence: ob.ActSequence,
		Recipient: ob.Recipient, Limit: noticeObligationReadLimit, PinPhases: noticePinPhases}
}

// holdNoticesOwed reports whether any obligation the chain (sets, clears and
// renewals) derives is OWED in notices: neither sent nor refused. That is an
// obligation never claimed, a claim with no outcome yet (in flight here or on
// another caller, or a send-committed crash), or a failed outcome under its
// capped backoff (a legacy exhausted row reopens it, D60 Q2).
//
// due is the earliest instant a pass can progress an owed obligation: its
// retryAt (a failed attempt's backoff end, or an unanswered claim's lease
// and backoff end) when that is in the future, else now. The callers treat a
// due after now as a DEADLINE: the obligation stays owed (the run is never
// settled past it) but no pass is spent on it before then.
func holdNoticesOwed(sets, clears, renewals, notices []*audit.Entry, now time.Time) (owed bool, due time.Time) {
	return holdNoticesOwedParked(uuid.Nil, sets, clears, renewals, notices, now, nil)
}

// holdNoticesOwedParked is holdNoticesOwed with the sweep's park cache: a
// parked obligation not yet due is due at its park entry's due. With a park
// cache (the sweep's settle) due is a CACHE deadline, so it counts each
// obligation from its wakeAt, never its lease: an outcome-less claim's failed
// outcome may land after this read (D74 item iii). A park entry counts only
// while it is current (noticeParkCache.current): when this read returned a
// row newer than the entry was recorded at (another caller claimed or failed
// it since), the read's wakeAt decides, so an earlier durable retry_at is
// never hidden behind a later park due (D74 pass 2 item 1).
func holdNoticesOwedParked(runID uuid.UUID, sets, clears, renewals, notices []*audit.Entry, now time.Time, park *noticeParkCache) (owed bool, due time.Time) {
	for _, ob := range holdNoticeObligations(sets, clears, renewals) {
		st := holdNoticeStateOf(notices, ob.ActSequence, ob.Recipient)
		if !st.owed() {
			continue
		}
		next := st.retryAt
		if park != nil {
			next = st.wakeAt
		}
		at := now
		if now.Before(next) {
			at = next
		}
		if park != nil {
			if e, ok := park.current(holdNoticeKey(runID, ob.ActSequence, ob.Recipient), st.newest); ok && e.due.After(at) {
				at = e.due
			}
		}
		if !owed || at.Before(due) {
			due = at
		}
		owed = true
	}
	return owed, due
}

// holdNoticeRunView is one held run's notice candidates: the terminal
// deliveries, and the OWED obligations with their folded state, read from
// one per-run notice read (linear in the run's notice rows).
type holdNoticeRunView struct {
	runID      uuid.UUID
	heldRun    *run.Run
	deliveries []holdNoticeDelivery
	open       []holdNoticeOwed
}

// holdNoticeOwed is one owed obligation and its folded state.
type holdNoticeOwed struct {
	ob holdNoticeObligation
	st noticeState
}

// holdNoticeCandidates reads runID's chain, derives its obligations and
// folds each from one notice read. With an owed obligation it also reads the
// held run (the notice's anchor), once for the run. Terminal runs are NOT
// skipped. The error is a chain or held-run read failure, or no audit
// repository (errHoldNoticeUnavailable); a run-read failure still returns the
// owed obligations in view.open.
func (s *Server) holdNoticeCandidates(ctx context.Context, runID uuid.UUID) (holdNoticeRunView, error) {
	v := holdNoticeRunView{runID: runID}
	if s.cfg.AuditRepo == nil {
		return v, errHoldNoticeUnavailable
	}
	read := s.cfg.AuditRepo
	sets, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet)
	if err != nil {
		return v, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldSet, err)
	}
	clears, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldCleared)
	if err != nil {
		return v, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldCleared, err)
	}
	renewals, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldRenewed)
	if err != nil {
		return v, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldRenewed, err)
	}
	obligations := holdNoticeObligations(sets, clears, renewals)
	if len(obligations) == 0 {
		return v, nil
	}
	notices, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
	if err != nil {
		return v, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldNotice, err)
	}
	for _, ob := range obligations {
		st := holdNoticeStateOf(notices, ob.ActSequence, ob.Recipient)
		switch {
		case st.sent:
			v.deliveries = append(v.deliveries, holdNoticeDelivery{ActSequence: ob.ActSequence, Recipient: ob.Recipient,
				Phase: holdNoticePhaseSent, CrewSequence: st.crewSequence})
		case st.refused:
			v.deliveries = append(v.deliveries, holdNoticeDelivery{ActSequence: ob.ActSequence, Recipient: ob.Recipient, Phase: noticePhaseRefused})
		default:
			v.open = append(v.open, holdNoticeOwed{ob: ob, st: st})
		}
	}
	if len(v.open) == 0 {
		return v, nil
	}
	if s.cfg.RunRepo != nil {
		v.heldRun, err = s.cfg.RunRepo.GetRun(ctx, runID)
	}
	if v.heldRun == nil {
		if err == nil {
			err = errors.New("no run repository")
		}
		return v, fmt.Errorf("read held run %s: %w", runID, err)
	}
	return v, nil
}

// holdNoticeReady reports whether a claim can be appended (a guarded append)
// and a notice sent (the mailbox).
func (s *Server) holdNoticeReady() (holdNoticeSender, bool) {
	sender := holdNoticeMailbox(s)
	if s.cfg.AuditRepo == nil || sender == nil {
		return nil, false
	}
	_, guarded := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	return sender, guarded
}

// deliverHoldNotices derives runID's notice obligations and runs the claim /
// send / outcome protocol for each owed one, ONE pass, no tick budget: the
// verb and the clearance commit (one inline pass per committed act), the
// detached walk and release paths. Each pass covers only runID's obligations
// (at most 2 per act). Terminal runs are NOT skipped. A per-obligation
// failure is logged and recorded; the returned error is reserved for a pass
// that could not read the chain or has no mailbox / guarded append
// (errHoldNoticeUnavailable).
func (s *Server) deliverHoldNotices(ctx context.Context, runID uuid.UUID) (holdNoticeReport, error) {
	var rep holdNoticeReport
	v, err := s.holdNoticeCandidates(ctx, runID)
	rep.Deliveries = v.deliveries
	if err != nil {
		if len(v.open) > 0 {
			rep.Outstanding, rep.NextDue = len(v.open), s.nowFunc().UTC()
		}
		return rep, err
	}
	if len(v.open) == 0 {
		return rep, nil
	}
	sender, ok := s.holdNoticeReady()
	if !ok {
		rep.Outstanding, rep.NextDue = len(v.open), s.nowFunc().UTC()
		return rep, errHoldNoticeUnavailable
	}
	for _, o := range v.open {
		d := s.deliverHoldNotice(ctx, sender, v.heldRun, o.ob)
		s.logHoldNoticeDelivery(ctx, runID, o.ob, d)
		rep.add(d, s.nowFunc().UTC())
	}
	return rep, nil
}

// add folds one delivery into the report.
func (r *holdNoticeReport) add(d holdNoticeDelivery, now time.Time) {
	r.Deliveries = append(r.Deliveries, d)
	if d.Phase == holdNoticePhaseSent || d.Phase == noticePhaseRefused {
		return
	}
	due := d.Due
	if due.IsZero() {
		due = now
	}
	r.Outstanding++
	if r.NextDue.IsZero() || due.Before(r.NextDue) {
		r.NextDue = due
	}
}

// logHoldNoticeDelivery logs a pre-read failure, a claim-append failure and
// lease_short (the sweep parks them instead, with its own single log line).
func (s *Server) logHoldNoticeDelivery(ctx context.Context, runID uuid.UUID, ob holdNoticeObligation, d holdNoticeDelivery) {
	switch {
	case d.ReadErr != nil:
		s.holdNoticeWarn(ctx, "dispatch hold notice: notice read failed; retried next pass", runID, ob, d.ReadErr)
	case d.ClaimErr != nil:
		s.holdNoticeWarn(ctx, "dispatch hold notice: claim append failed; the obligation stays owed", runID, ob, d.ClaimErr)
	case d.LeaseShort:
		s.holdNoticeWarn(ctx, "dispatch hold notice: claim lease too short to send; lease_short recorded, retried once due", runID, ob, nil)
	}
}

// deliverHoldNotice runs one owed obligation's protocol (the shared model,
// notice_obligation.go): the bounded pre-read and the claim under one
// noticeClaimTimeout context, the claim through noticeClaim, the send under
// the claim's absolute noticeSendDeadline, and the outcome on
// noticeOutcomeContext. It logs the send, refusal and outcome failures; the
// caller logs (or parks) a pre-read failure, a claim-append failure and
// lease_short. A LEGACY obligation (a
// pre-#6184 exhausted row, folded OWED) is delivered like any other: the held
// run is its row's own run, so it cannot be missing, and a terminal held run
// is notified as today (approval condition C2).
func (s *Server) deliverHoldNotice(ctx context.Context, sender holdNoticeSender, heldRun *run.Run, ob holdNoticeObligation) holdNoticeDelivery {
	d := holdNoticeDelivery{ActSequence: ob.ActSequence, Recipient: ob.Recipient}
	runID := heldRun.ID
	key := holdNoticeKey(runID, ob.ActSequence, ob.Recipient)
	q := holdNoticeQuery(runID, ob)
	cctx, cancel := context.WithTimeout(ctx, noticeClaimTimeout)
	defer cancel()
	rows, err := s.noticeRows(cctx, q)
	if err != nil {
		d.ReadErr = err
		return d
	}
	if holdNoticeSettledPhase(&d, holdNoticeStateOf(rows, ob.ActSequence, ob.Recipient), s.nowFunc().UTC()) {
		return d
	}
	if hook := holdNoticeBeforeClaim; hook != nil {
		hook(ctx, runID, ob.ActSequence, ob.Recipient)
	}
	base := dispatchHoldNoticePayload{ActSequence: ob.ActSequence, Act: ob.Act, Recipient: ob.Recipient, DedupeKey: key}
	st0 := holdNoticeStateOf(rows, ob.ActSequence, ob.Recipient)
	claim, attempt, err := s.noticeClaim(cctx, noticeClaimSpec{Query: q, Key: key, Hint: st0.claims, Payload: func(n int) any {
		p := base
		p.Phase, p.Attempt = holdNoticePhaseClaimed, n
		return p
	}})
	if errors.Is(err, errNoticeClaimLost) {
		// Another caller owns it (or it settled): send nothing, report it.
		d.Phase = "lost"
		if rows, rerr := s.noticeRows(cctx, q); rerr == nil {
			holdNoticeSettledPhase(&d, holdNoticeStateOf(rows, ob.ActSequence, ob.Recipient), s.nowFunc().UTC())
		}
		return d
	}
	if err != nil {
		d.ClaimErr = err
		return d
	}
	d.Won = true
	stamp := claim.Timestamp.UTC()
	out := base
	out.Attempt, out.ClaimSequence = attempt, claim.Sequence
	if _, ok := noticeSendBudget(stamp, s.nowFunc().UTC()); !ok {
		retry := stamp.Add(noticeRetryBackoff(attempt))
		out.Phase, out.ErrorClass, out.RetryAt = holdNoticePhaseFailed, noticeErrorClassLeaseShort, &retry
		d.LeaseShort = true
	} else {
		deadline := noticeSendDeadline(stamp)
		if hook := noticeAfterSendDeadline; hook != nil {
			hook(ctx, key)
		}
		crewSeq, class, serr := s.sendHoldNotice(ctx, sender, heldRun, ob, deadline)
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
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "dispatch hold notice: the notice is invalid; the obligation is refused and never retried",
				slog.String("run_id", runID.String()), slog.Int64("act_sequence", ob.ActSequence), slog.String("recipient", ob.Recipient),
				slog.String("dedupe_key", key), slog.String("error", strings.TrimSpace(fmt.Sprint(serr))))
		default:
			retry := stamp.Add(noticeRetryBackoff(attempt))
			out.Phase, out.ErrorClass, out.RetryAt = holdNoticePhaseFailed, class, &retry
			s.holdNoticeWarn(ctx, "dispatch hold notice: send failed; the obligation stays owed and is retried once its backoff ends", runID, ob, serr)
		}
	}
	// The outcome append is detached from the caller's cancel and bounded by
	// noticeOutcomeDeadline: a detached pass drains within its budget plus
	// noticeOutcomeTimeout (approval condition C4).
	octx, ocancel := noticeOutcomeContext(ctx, stamp, s.nowFunc().UTC())
	defer ocancel()
	if _, oerr := s.appendHoldNoticeRow(octx, runID, out); oerr != nil {
		// The send (if any) stands; the claim's lease and backoff decide a retry.
		s.holdNoticeWarn(ctx, "dispatch hold notice: outcome append failed; the claim's lease and backoff decide a retry", runID, ob, oerr)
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

// holdNoticeSettledPhase reports (into d) an obligation that cannot be
// claimed now: sent or refused (terminal), or inside its retryAt (claimed
// while an unanswered claim's lease runs, else failed; Due = wakeAt, the
// earliest it could become claimable).
func holdNoticeSettledPhase(d *holdNoticeDelivery, st noticeState, now time.Time) bool {
	switch {
	case st.sent:
		d.Phase, d.CrewSequence = holdNoticePhaseSent, st.crewSequence
	case st.refused:
		d.Phase = noticePhaseRefused
	case now.Before(st.retryAt):
		d.Phase, d.Due = holdNoticePhaseFailed, st.wakeAt
		if !st.pendingClaimAt.IsZero() && now.Before(st.pendingClaimAt.Add(holdNoticeClaimLease)) {
			d.Phase = holdNoticePhaseClaimed
		}
	default:
		return false
	}
	return true
}

// sendHoldNotice builds and sends one notice under the claim's ABSOLUTE send
// deadline (noticeSendDeadline). errorClass is empty on success; a
// *crewmessage.ProjectionError counts as sent (the chain entry committed).
func (s *Server) sendHoldNotice(ctx context.Context, sender holdNoticeSender, heldRun *run.Run, ob holdNoticeObligation,
	deadline time.Time) (int64, string, error) {
	raw, account, err := holdNoticeMessage(ob, heldRun)
	if err != nil {
		return 0, holdNoticeErrorClassInvalid, err
	}
	sctx, cancel := s.noticeDeadlineContext(ctx, deadline)
	defer cancel()
	// Re-checked IMMEDIATELY before the mailbox call (D74 pass 2 item 3).
	if !noticeSendWindowOpen(deadline, s.nowFunc()) {
		return 0, noticeErrorClassLeaseShort, errNoticeSendWindowShort
	}
	row, err := sender.Send(sctx, crewmessage.SendParams{RawMessage: raw, Actor: holdNoticeMailboxActor(ob.ActorSubject), AccountID: account})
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
	case row != nil:
		return row.SentSequence, "", nil
	}
	return 0, "", nil
}

// appendHoldNoticeRow appends one outcome row on the held run's chain as the
// system actor (no guard: the claim was the guarded step).
func (s *Server) appendHoldNoticeRow(ctx context.Context, runID uuid.UUID, p dispatchHoldNoticePayload) (*audit.Entry, error) {
	ga, ok := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	if !ok {
		return nil, errHoldNoticeUnavailable
	}
	return s.appendHoldSystemRow(ctx, ga, runID, CategoryRunDispatchHoldNotice, p, nil)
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
	attrs := []slog.Attr{slog.String("run_id", runID.String()), slog.Int64("act_sequence", ob.ActSequence),
		slog.String("recipient", ob.Recipient), slog.String("dedupe_key", holdNoticeKey(runID, ob.ActSequence, ob.Recipient))}
	if err != nil {
		attrs = append(attrs, slog.String("error", strings.TrimSpace(fmt.Sprint(err))))
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg, attrs...)
}

// holdNoticeSweepOwnedKey marks a context as the watch-hold sweep's.
type holdNoticeSweepOwnedKey struct{}

// withHoldNoticeSweepOwned marks ctx as sweep-owned: a release the sweep
// commits (holdSweepEvaluate -> afterHoldRelease) is delivered by the same
// tick's scheduler, within its budget, never by a detached pass.
func withHoldNoticeSweepOwned(ctx context.Context) context.Context {
	return context.WithValue(ctx, holdNoticeSweepOwnedKey{}, true)
}

// holdNoticeSweepOwned reports whether ctx is the watch-hold sweep's.
func holdNoticeSweepOwned(ctx context.Context) bool {
	owned, _ := ctx.Value(holdNoticeSweepOwnedKey{}).(bool)
	return owned
}

// deliverHoldNoticesDetached runs ONE deliverHoldNotices pass on a goroutine
// tracked by bgHoldNotices with a holdNoticeDetachedBudget budget, never
// inline on a read or marker path. Each outcome append has its own detached
// deadline (noticeOutcomeContext), so the drain bound is the budget plus
// noticeOutcomeTimeout (approval condition C4). Under a sweep-owned context
// it spawns nothing: the sweep's scheduler delivers the release.
func (s *Server) deliverHoldNoticesDetached(ctx context.Context, runID uuid.UUID) {
	if holdNoticeSweepOwned(ctx) {
		return
	}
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
