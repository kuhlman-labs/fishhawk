package server

// run_dispatch_hold_delay.go is the BOUNDED DELAY of watch-set dispatch holds
// (E116.5 / #5714, ADR-151 D2(a)): the watch-set hold time of one DELAY KEY
// (a campaign, 'campaign:<id>', or the lineage root of a run outside every
// campaign, 'lineage:<root run id>') is summed, and each time the sum crosses
// another multiple of the seat's delay threshold the captain gets ONE
// escalation.
//
// Rows. watchHoldDelayRows returns EVERY watch-setter set row carrying the key,
// on any run: campaign item membership is never consulted, so a replaced item
// run's episodes stay counted (#5714 R10c). The key is stamped on the set row
// at set time; a run whose lineage reaches items of more than one campaign was
// stamped with its NEAREST campaign item's key (#5714 condition Q6), so its
// episodes count toward that one key only.
//
// Episode length. An episode starts at its set row's timestamp and ends at the
// earliest of: its stamped clear (or a legacy clear newer than it), the next
// set row on the same run, its effective expiry (renewals included), the run's
// UpdatedAt when the run is terminal, and now.
//
// Threshold. The newest counted row's delay_threshold_minutes; k =
// floor(total / threshold). Only the highest crossed multiple is claimed;
// skipped multiples are never back-filled.
//
// Anchor and dedupe. The claim is a guarded append on the key's ANCHOR run
// (watchHoldDelayAnchor: the run of the lowest-sequence SETTLED watch-set row).
// Two halves bound the escalations (#5714 condition Q2, operator ruling on
// concern 07913868):
//
//   - (i) ONE ESCALATION PER ANCHOR. The claim is refused under the anchor
//     run's row lock when the key already has a sent or exhausted row there at
//     a multiple >= k, or an in-lease claim at a multiple >= k with no
//     outcome, so a given anchor run sends at most once per (key, multiple).
//   - (ii) THE ANCHOR MOVES ONLY DOWN. Right before claiming, the evaluator
//     re-reads the key's watch-set rows (holdDelayLowerRow) and stands down
//     when any carries a LOWER sequence than its anchor's. An evaluator
//     holding a stale listing therefore never claims on a higher anchor once
//     a lower one is visible; claims are decided on strictly decreasing anchor
//     sequences.
//
// Before claiming, the evaluator also reads the delay rows of every run
// carrying the key and stands down when any already has a sent or exhausted
// row at a multiple >= k. GUARANTEE: under in-order audit commits, at most
// ONE escalation per (key, multiple). Audit sequences are allocated at insert
// and transactions commit in any order, so each LATE-COMMITTING lower-sequence
// watch-set row (one committing after a higher row anchored a decision) can
// move the anchor once more, and an evaluator already past both checks on the
// old anchor can still claim it. The escalations per (key, multiple) are
// therefore at most 1 + the number of times the anchor moves to a lower
// sequence. Delivery is AT-LEAST-ONCE on top of that: a crash between a
// committed send and its outcome row re-sends once the claim lease passes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// holdDelayEvidenceMax bounds the runs and set sequences an escalation cites.
const holdDelayEvidenceMax = 20

// holdDelayBeforeClaim is a test-only hook run before the anchor claim's
// guarded append, after every pre-claim check (the cross-run sent check and
// the holdDelayLowerRow re-read): the window the bound's residual lives in.
var holdDelayBeforeClaim func(ctx context.Context, anchor uuid.UUID, delayKey string, multiple int)

// errHoldDelayClaimLost: the claim guard refused (already escalated at this
// multiple, a claim in flight, or the attempts are spent). Nothing is sent.
var errHoldDelayClaimLost = errors.New("dispatch hold delay: claim lost")

// holdDelayReport is one evaluation's result. Multiple is the highest crossed
// multiple (0 below the threshold); Phase is the escalation's state at that
// multiple (sent, exhausted, failed, claimed or empty; empty also when a
// lower-sequence row made the anchor stale). NextDeadline is the earliest
// instant a further evaluation can change the outcome (zero when no
// time-dependent work remains): the next multiple's projected crossing, the
// anchor's settle (or a visible lower row's settle, now when it has already
// settled), a claim lease's end, or now for a failed send.
type holdDelayReport struct {
	TotalMinutes     int
	ThresholdMinutes int
	Multiple         int
	Anchor           uuid.UUID
	Phase            string
	ActiveEpisodes   int
	NextDeadline     time.Time
}

// holdDelayRun is one run's chain state for the episode lengths.
type holdDelayRun struct {
	sets, clears, renewals []*audit.Entry
	terminalAt             time.Time
}

// holdDelayEpisodeEnd returns set's end bound before now (now when open).
func holdDelayEpisodeEnd(set *audit.Entry, r holdDelayRun, now time.Time) (time.Time, bool) {
	end, open := now, true
	cut := func(t time.Time) {
		if !t.IsZero() && t.Before(end) {
			end, open = t, false
		}
	}
	for _, c := range r.clears {
		var p runDispatchHoldAuditPayload
		if c == nil || !decodeHoldPayload(c, &p) {
			continue
		}
		if p.ClearsSetSequence == set.Sequence || (p.ClearsSetSequence == 0 && c.Sequence > set.Sequence) {
			cut(c.Timestamp)
		}
	}
	for _, other := range r.sets {
		if other != nil && other.Sequence > set.Sequence {
			cut(other.Timestamp)
		}
	}
	if exp, ok := effectiveExpiry(set, r.renewals); ok {
		cut(exp)
	}
	cut(r.terminalAt)
	if end.Before(set.Timestamp) {
		end = set.Timestamp
	}
	return end, open
}

// holdDelayEvaluation is the pure sum over rows.
type holdDelayEvaluation struct {
	total      time.Duration
	threshold  time.Duration
	thresholdM int
	active     int
	seatID     string
	seatGen    int
	heldRuns   []string
	setSeqs    []int64
	// accountID and anchorSeq identify the anchor the escalation claims on:
	// the evaluator's account partition and the anchor row's sequence, which
	// holdDelayLowerRow re-checks right before the claim.
	accountID string
	anchorSeq int64
}

func holdDelayEvaluate(rows []*audit.Entry, runs map[uuid.UUID]holdDelayRun, now time.Time) holdDelayEvaluation {
	var ev holdDelayEvaluation
	seenRun := map[uuid.UUID]bool{}
	var newest *audit.Entry
	for _, set := range rows {
		if set == nil || set.RunID == nil {
			continue
		}
		end, open := holdDelayEpisodeEnd(set, runs[*set.RunID], now)
		ev.total += end.Sub(set.Timestamp)
		if open {
			ev.active++
		}
		if !seenRun[*set.RunID] && len(ev.heldRuns) < holdDelayEvidenceMax {
			seenRun[*set.RunID] = true
			ev.heldRuns = append(ev.heldRuns, set.RunID.String())
		}
		if len(ev.setSeqs) < holdDelayEvidenceMax {
			ev.setSeqs = append(ev.setSeqs, set.Sequence)
		}
		if newest == nil || set.Sequence > newest.Sequence {
			newest = set
		}
	}
	if newest != nil {
		st := setterOf(newest)
		ev.thresholdM, ev.seatID, ev.seatGen = st.DelayThresholdMinutes, st.SeatID, st.SeatGeneration
		ev.threshold = time.Duration(st.DelayThresholdMinutes) * time.Minute
	}
	return ev
}

// holdDelayStateOf folds a run's delay rows for (key, multiple >= k).
type holdDelayState struct {
	escalated      bool // a sent or exhausted row at a multiple >= k
	pendingClaimAt time.Time
	claimsAtK      int
	failedAtK      bool
	sentAtK        bool
	exhaustedAtK   bool
	// retryAt is the end of the newest FAILED claim at k's retry backoff
	// (holdNoticeRetryBackoff, the notices' spacing): no claim at k is
	// admitted before it.
	retryAt time.Time
}

func holdDelayStateOf(rows []*audit.Entry, key string, k int) holdDelayState {
	var st holdDelayState
	outcome := map[int64]bool{}
	failed := map[int64]bool{}
	type claim struct {
		seq     int64
		at      time.Time
		m       int
		attempt int
	}
	var claims []claim
	for _, e := range rows {
		var p dispatchHoldDelayPayload
		if !decodeHoldPayload(e, &p) || p.DelayKey != key {
			continue
		}
		switch p.Phase {
		case holdNoticePhaseClaimed:
			claims = append(claims, claim{e.Sequence, e.Timestamp, p.Multiple, p.Attempt})
		case holdNoticePhaseSent:
			outcome[p.ClaimSequence] = true
			if p.Multiple >= k {
				st.escalated = true
			}
			if p.Multiple == k {
				st.sentAtK = true
			}
		case holdNoticePhaseFailed:
			outcome[p.ClaimSequence] = true
			failed[p.ClaimSequence] = true
			if p.Multiple == k {
				st.failedAtK = true
			}
		case holdNoticePhaseExhausted:
			if p.Multiple >= k {
				st.escalated = true
			}
			if p.Multiple == k {
				st.exhaustedAtK = true
			}
		}
	}
	for _, c := range claims {
		if c.m == k {
			st.claimsAtK++
			attempt := c.attempt
			if attempt < 1 {
				attempt = st.claimsAtK
			}
			if failed[c.seq] {
				if due := holdNoticeRetryDue(c.at, attempt); due.After(st.retryAt) {
					st.retryAt = due
				}
			}
		}
		if c.m >= k && !outcome[c.seq] && c.at.After(st.pendingClaimAt) {
			st.pendingClaimAt = c.at
		}
	}
	return st
}

// evaluateWatchHoldDelay sums delayKey's watch-set hold time in accountID's
// partition ("" = every account, the sweep's system read) and claims, sends
// and records the escalation of the highest crossed multiple on the key's
// anchor run. Terminal runs are counted up to their UpdatedAt.
func (s *Server) evaluateWatchHoldDelay(ctx context.Context, accountID, delayKey string) (holdDelayReport, error) {
	var rep holdDelayReport
	rows, err := s.watchHoldDelayRows(ctx, accountID, delayKey)
	if err != nil || len(rows) == 0 {
		return rep, err
	}
	now := s.nowFunc().UTC()
	runs := make(map[uuid.UUID]holdDelayRun)
	runRows := make(map[uuid.UUID]*run.Run)
	for _, e := range rows {
		if _, ok := runs[*e.RunID]; ok {
			continue
		}
		hr, rr, err := s.readHoldDelayRun(ctx, *e.RunID)
		if err != nil {
			return rep, err
		}
		runs[*e.RunID], runRows[*e.RunID] = hr, rr
	}
	ev := holdDelayEvaluate(rows, runs, now)
	rep.TotalMinutes, rep.ThresholdMinutes, rep.ActiveEpisodes = int(ev.total/time.Minute), ev.thresholdM, ev.active
	if ev.threshold <= 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"dispatch hold delay: the newest watch set carries no delay threshold; the key is not evaluated",
			slog.String("delay_key", delayKey))
		return rep, nil
	}
	k := int(ev.total / ev.threshold)
	rep.Multiple = k
	if ev.active > 0 {
		remaining := time.Duration(k+1)*ev.threshold - ev.total
		rep.NextDeadline = now.Add(remaining / time.Duration(ev.active))
	}
	if k < 1 {
		return rep, nil
	}
	anchorRow := watchHoldDelayAnchorRow(rows, now)
	if anchorRow == nil {
		settleAt := rows[0].Timestamp.Add(holdDelayAnchorSettle)
		for _, e := range rows {
			if t := e.Timestamp.Add(holdDelayAnchorSettle); t.Before(settleAt) {
				settleAt = t
			}
		}
		rep.NextDeadline = holdDelayEarlier(rep.NextDeadline, settleAt)
		return rep, nil
	}
	anchor := *anchorRow.RunID
	rep.Anchor = anchor
	ev.accountID, ev.anchorSeq = accountID, anchorRow.Sequence
	// Cross-run stand-down: any carrying run already escalated at >= k (a
	// previous anchor before a late lower-sequence commit moved it).
	for runID := range runs {
		drows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldDelayEscalated)
		if err != nil {
			return rep, fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldDelayEscalated, runID, err)
		}
		if holdDelayStateOf(drows, delayKey, k).escalated {
			rep.Phase = holdNoticePhaseSent
			return rep, nil
		}
	}
	phase, due, err := s.escalateHoldDelayOnAnchor(ctx, runRows[anchor], delayKey, k, ev, now)
	rep.Phase = phase
	if !due.IsZero() {
		rep.NextDeadline = holdDelayEarlier(rep.NextDeadline, due)
	}
	return rep, err
}

// holdDelayEarlier returns the earlier non-zero instant.
func holdDelayEarlier(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// readHoldDelayRun reads one carrying run's set, cleared and renewed rows and
// its terminal instant. A run missing from the run store is counted with no
// terminal cap.
func (s *Server) readHoldDelayRun(ctx context.Context, runID uuid.UUID) (holdDelayRun, *run.Run, error) {
	var hr holdDelayRun
	var err error
	read := s.cfg.AuditRepo
	if hr.sets, err = read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet); err != nil {
		return hr, nil, fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldSet, runID, err)
	}
	if hr.clears, err = read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldCleared); err != nil {
		return hr, nil, fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldCleared, runID, err)
	}
	if hr.renewals, err = read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldRenewed); err != nil {
		return hr, nil, fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldRenewed, runID, err)
	}
	if s.cfg.RunRepo == nil {
		return hr, nil, nil
	}
	rr, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if errors.Is(err, run.ErrNotFound) {
		return hr, nil, nil
	}
	if err != nil {
		return hr, nil, fmt.Errorf("read run %s: %w", runID, err)
	}
	if rr.State.IsTerminal() {
		hr.terminalAt = rr.UpdatedAt
	}
	return hr, rr, nil
}

// escalateHoldDelayOnAnchor runs the claim / send / outcome protocol of
// (delayKey, k) on the anchor run. It returns the escalation's phase and when
// a further evaluation can make progress (zero when settled).
func (s *Server) escalateHoldDelayOnAnchor(ctx context.Context, anchor *run.Run, delayKey string, k int,
	ev holdDelayEvaluation, now time.Time) (string, time.Time, error) {
	if anchor == nil {
		return "", now, errors.New("dispatch hold delay: the anchor run is not readable")
	}
	sender := holdNoticeMailbox(s)
	ga, guarded := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	if sender == nil || !guarded {
		return "", now, errHoldNoticeUnavailable
	}
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, anchor.ID, CategoryRunDispatchHoldDelayEscalated)
	if err != nil {
		return "", now, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldDelayEscalated, err)
	}
	st0 := holdDelayStateOf(rows, delayKey, k)
	switch {
	case st0.escalated:
		return holdNoticePhaseSent, time.Time{}, nil
	case !st0.pendingClaimAt.IsZero() && now.Sub(st0.pendingClaimAt) < holdNoticeClaimLease:
		return holdNoticePhaseClaimed, st0.pendingClaimAt.Add(holdNoticeClaimLease), nil
	case now.Before(st0.retryAt):
		// A failed send's retry backoff: no claim, no attempt spent.
		return holdNoticePhaseFailed, st0.retryAt, nil
	case st0.claimsAtK >= holdNoticeMaxAttempts:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"dispatch hold delay: escalation attempts exhausted; recorded exhausted and not retried",
			slog.String("anchor_run_id", anchor.ID.String()), slog.String("delay_key", delayKey), slog.Int("multiple", k))
		_, err := s.appendHoldSystemRow(ctx, ga, anchor.ID, CategoryRunDispatchHoldDelayEscalated, dispatchHoldDelayPayload{
			Phase: holdNoticePhaseExhausted, DelayKey: delayKey, Multiple: k, Attempt: st0.claimsAtK,
		}, func(ctx context.Context, read audit.ChainReader) error {
			r, err := read.ListForRunByCategory(ctx, anchor.ID, CategoryRunDispatchHoldDelayEscalated)
			if err != nil {
				return err
			}
			if holdDelayStateOf(r, delayKey, k).escalated {
				return errHoldDelayClaimLost
			}
			return nil
		})
		if err != nil && !errors.Is(err, errHoldDelayClaimLost) {
			return "", now, err
		}
		return holdNoticePhaseExhausted, time.Time{}, nil
	}
	// Half (ii): the anchor moves only DOWN. A lower-sequence row visible now
	// (committed after this evaluator's listing, or not yet settled) means
	// this anchor is stale or premature: claim nothing and come back when
	// the lower row has settled.
	lower, err := s.holdDelayLowerRow(ctx, ev.accountID, delayKey, ev.anchorSeq)
	if err != nil {
		return "", now, err
	}
	if lower != nil {
		due := lower.Timestamp.Add(holdDelayAnchorSettle)
		if due.Before(now) {
			due = now
		}
		return "", due, nil
	}
	if hook := holdDelayBeforeClaim; hook != nil {
		hook(ctx, anchor.ID, delayKey, k)
	}
	attempt := st0.claimsAtK + 1
	base := dispatchHoldDelayPayload{
		DelayKey: delayKey, Multiple: k, ThresholdMinutes: ev.thresholdM, TotalMinutes: int(ev.total / time.Minute),
		SeatID: ev.seatID, SeatGeneration: ev.seatGen, HeldRuns: ev.heldRuns, SetSequences: ev.setSeqs, Attempt: attempt,
	}
	claimP := base
	claimP.Phase = holdNoticePhaseClaimed
	claim, err := s.appendHoldSystemRow(ctx, ga, anchor.ID, CategoryRunDispatchHoldDelayEscalated, claimP,
		func(ctx context.Context, read audit.ChainReader) error {
			r, err := read.ListForRunByCategory(ctx, anchor.ID, CategoryRunDispatchHoldDelayEscalated)
			if err != nil {
				return err
			}
			st := holdDelayStateOf(r, delayKey, k)
			switch {
			case st.escalated, st.claimsAtK >= holdNoticeMaxAttempts, st.claimsAtK+1 != attempt:
				return errHoldDelayClaimLost
			case !st.pendingClaimAt.IsZero() && now.Sub(st.pendingClaimAt) < holdNoticeClaimLease:
				return errHoldDelayClaimLost
			case now.Before(st.retryAt):
				return errHoldDelayClaimLost
			}
			return nil
		})
	if errors.Is(err, errHoldDelayClaimLost) {
		return holdNoticePhaseClaimed, now.Add(holdNoticeClaimLease), nil
	}
	if err != nil {
		return "", now, err
	}
	raw, account, err := holdDelayMessage(anchor, delayKey, k, ev)
	outcome := base
	outcome.ClaimSequence = claim.Sequence
	if err == nil {
		row, serr := sender.Send(ctx, crewmessage.SendParams{
			RawMessage: raw, AccountID: account,
			Actor: crewmessage.Actor{Kind: audit.ActorSystem, Subject: runDispatchHoldSystemActor},
		})
		var pe *crewmessage.ProjectionError
		switch {
		case errors.As(serr, &pe):
			outcome.CrewSequence = pe.Sequence
		case serr != nil:
			err = serr
		case row != nil:
			outcome.CrewSequence = row.SentSequence
			// ADR-151 D10 / #5769: a committed escalation pages the sitting
			// captain through the SAME hook as the HTTP send, detached on its
			// own bounded budget, so a stalled page never pins this evaluator
			// or the serial sweep's next delay key. Only this arm
			// pages: a failed send returned no row, and a ProjectionError send
			// (on the chain, unprojected) is a stated residual, unpaged. The
			// mailbox accepted these exact bytes, so Parse cannot fail here.
			if msg, perr := crewmessage.Parse(raw); perr == nil {
				s.notifyRootEscalationPage(ctx, msg, nil, row)
			}
		}
	}
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold delay: escalation send failed; retried once its backoff ends",
			slog.String("anchor_run_id", anchor.ID.String()), slog.String("delay_key", delayKey),
			slog.Int("multiple", k), slog.String("error", err.Error()))
		outcome.Phase, outcome.ErrorClass = holdNoticePhaseFailed, holdNoticeErrorClassSend
	} else {
		outcome.Phase = holdNoticePhaseSent
	}
	if _, oerr := s.appendHoldSystemRow(ctx, ga, anchor.ID, CategoryRunDispatchHoldDelayEscalated, outcome, nil); oerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold delay: outcome append failed; the claim lease decides a retry",
			slog.String("anchor_run_id", anchor.ID.String()), slog.String("error", oerr.Error()))
		return holdNoticePhaseClaimed, now.Add(holdNoticeClaimLease), nil
	}
	if outcome.Phase == holdNoticePhaseFailed {
		claimedAt := claim.Timestamp
		if claimedAt.IsZero() {
			claimedAt = now
		}
		return holdNoticePhaseFailed, holdNoticeRetryDue(claimedAt, attempt), nil
	}
	return holdNoticePhaseSent, time.Time{}, nil
}

// holdDelayLowerRow returns the lowest-sequence watch-set row carrying
// delayKey in accountID's partition when its sequence is below anchorSeq, or
// nil when anchorSeq is still the lowest. It is a fresh read, independent of
// the evaluator's own listing and of any clock: rows are append-only, so once
// a lower row is visible every later read sees it.
func (s *Server) holdDelayLowerRow(ctx context.Context, accountID, delayKey string, anchorSeq int64) (*audit.Entry, error) {
	rows, err := s.watchHoldDelayRows(ctx, accountID, delayKey)
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 && rows[0].Sequence < anchorSeq {
		return rows[0], nil
	}
	return nil, nil
}

// holdDelayMessage builds the escalation: sender watch, recipient captain, a
// repository anchor (the global chain).
func holdDelayMessage(anchor *run.Run, delayKey string, k int, ev holdDelayEvaluation) ([]byte, *uuid.UUID, error) {
	evidence := make([]crewmessage.EvidenceReference, 0, len(ev.heldRuns)+len(ev.setSeqs))
	for _, r := range ev.heldRuns {
		evidence = append(evidence, crewmessage.EvidenceReference{Kind: crewmessage.EvidenceRun, Ref: r})
	}
	sort.Slice(ev.setSeqs, func(i, j int) bool { return ev.setSeqs[i] < ev.setSeqs[j] })
	for _, seq := range ev.setSeqs {
		evidence = append(evidence, crewmessage.EvidenceReference{Kind: crewmessage.EvidenceAuditEntry, Ref: strconv.FormatInt(seq, 10)})
	}
	msg := crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion,
		Type:          crewmessage.TypeEscalation,
		SenderRole:    crewmessage.RoleWatch,
		RecipientRole: crewmessage.RoleCaptain,
		Anchor:        crewmessage.Anchor{Repository: anchor.Repo},
		Payload: crewmessage.Payload{
			Summary: fmt.Sprintf("watch dispatch holds under %s have held %d minutes, %dx the %d-minute delay threshold",
				delayKey, int(ev.total/time.Minute), k, ev.thresholdM),
			RecommendedDefault: "clear or let the holds expire",
			Tradeoffs:          "clearing resumes host dispatch of the held runs now; letting the holds stand keeps them parked until each expires or its until_merged condition releases it",
		},
		Evidence: evidence,
	}
	var account *uuid.UUID
	if id, err := uuid.Parse(anchor.AccountID); err == nil {
		account = &id
	}
	raw, err := json.Marshal(msg)
	return raw, account, err
}

// evaluateWatchHoldDelayDetached runs evaluateWatchHoldDelay on a goroutine
// tracked by bgHoldNotices with the notice budget.
func (s *Server) evaluateWatchHoldDelayDetached(ctx context.Context, accountID, delayKey string) {
	if delayKey == "" {
		return
	}
	s.bgHoldNotices.Add(1)
	go func() {
		defer s.bgHoldNotices.Done()
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), holdNoticeDetachedBudget)
		defer cancel()
		if _, err := s.evaluateWatchHoldDelay(dctx, accountID, delayKey); err != nil {
			s.cfg.Logger.LogAttrs(dctx, slog.LevelWarn, "dispatch hold delay: detached evaluation failed; the sweep retries it",
				slog.String("delay_key", delayKey), slog.String("error", err.Error()))
		}
	}()
}
