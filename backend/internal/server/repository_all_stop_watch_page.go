package server

// Each watch engagement owes two independent captain reports. The stop's
// partition lock replaces noticeClaim's run lock. Never call the mailbox
// while holding it. A page settles at durable crew delivery, independently
// of the repository pager and its push outcomes (ADR-151 D5, D10).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

type watchPageStore interface {
	AppendWatchPage(context.Context, *uuid.UUID, string, string, time.Time,
		func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error)
}

var _ watchPageStore = (*allstop.Store)(nil)

const (
	watchPageEngage = "engage"
	watchPageExpiry = "expiry"
)

// The partition lives on the audit entry. Neither discovery nor delivery
// carries the act's reason, acknowledgment or run audience.
type watchPageID struct {
	Partition   *uuid.UUID `json:"-"`
	Repo        string     `json:"repo"`
	StopID      string     `json:"stop_id"`
	ActSequence int64      `json:"act_sequence"`
	PageKind    string     `json:"page_kind"`
}

func (id watchPageID) key() string {
	return fmt.Sprintf("all-stop:%d:%s", id.ActSequence, id.PageKind)
}

func (id watchPageID) matches(other watchPageID) bool {
	return id.ActSequence == other.ActSequence && id.PageKind == other.PageKind &&
		id.StopID == other.StopID && id.Repo == other.Repo && allstop.SamePartition(id.Partition, other.Partition)
}

type watchPagePayload struct {
	watchPageID
	Phase         string     `json:"phase"`
	Attempt       int        `json:"attempt"`
	DedupeKey     string     `json:"dedupe_key"`
	ClaimSequence int64      `json:"claim_sequence,omitempty"`
	CrewSequence  int64      `json:"crew_sequence,omitempty"`
	RetryAt       *time.Time `json:"retry_at,omitempty"`
	ErrorClass    string     `json:"error_class,omitempty"`
}

// Both the store and discovery supply page rows in ascending sequence order.
func (id watchPageID) rows(pages []allstop.ChainEntry) []noticeRow {
	var rows []noticeRow
	for _, e := range pages {
		var p watchPagePayload
		p.Partition = e.AccountID
		if e.Category != allstop.CategoryWatchPage || json.Unmarshal(e.Payload, &p) != nil || !id.matches(p.watchPageID) {
			continue
		}
		r := noticeRow{Sequence: e.Sequence, At: e.Timestamp, Phase: p.Phase, Attempt: p.Attempt,
			ClaimSequence: p.ClaimSequence, CrewSequence: p.CrewSequence, DedupeKey: p.DedupeKey, ErrorClass: p.ErrorClass}
		if p.RetryAt != nil {
			r.RetryAt = *p.RetryAt
		}
		rows = append(rows, r)
	}
	return rows
}

type watchPageCandidate struct {
	id       watchPageID
	state    noticeState
	released bool
}

// watchPageCandidates is shared by discovery and the authoritative locked
// read. The scheduler can inspect owed() and retryAt, but neither a cached
// attempt number nor the earlier observation of release authorizes a send.
func watchPageCandidates(st allstop.State, pages []allstop.ChainEntry, now time.Time) []watchPageCandidate {
	var out []watchPageCandidate
	add := func(stop allstop.Stop, released bool) {
		if !stop.WatchOwned() {
			return
		}
		id := watchPageID{Partition: stop.Partition, Repo: stop.Repo, StopID: stop.StopID, ActSequence: stop.Sequence, PageKind: watchPageEngage}
		out = append(out, watchPageCandidate{id: id, state: foldNotice(id.rows(pages)), released: released})
		if !stop.Expired(now) {
			return
		}
		id.PageKind = watchPageExpiry
		rows := id.rows(pages)
		// A release cancels only an unclaimed expiry. foldNotice counts
		// attempts on outcomes too, so require an actual committed claim.
		if released && !watchPageClaimed(rows) {
			return
		}
		out = append(out, watchPageCandidate{id: id, state: foldNotice(rows), released: released})
	}
	for _, stop := range st.Engaged {
		add(stop, false)
	}
	for _, r := range st.Released {
		add(r.Stop, true)
	}
	return out
}

func watchPageClaimed(rows []noticeRow) bool {
	for _, r := range rows {
		if r.Phase == holdNoticePhaseClaimed {
			return true
		}
	}
	return false
}

type watchPageClaim struct {
	id       watchPageID
	sequence int64
	stamp    time.Time
	deadline time.Time
	attempt  int
	released bool
}

func (s *Server) claimWatchPage(ctx context.Context, store watchPageStore, id watchPageID) (watchPageClaim, error) {
	stamp := s.nowFunc().UTC()
	// Map the caller's remaining budget onto the event clock before
	// waiting for the lock. The claim timeout only bounds the append.
	deadline := noticeSendDeadline(stamp)
	if end, ok := ctx.Deadline(); ok {
		if parent := stamp.Add(time.Until(end)); parent.Before(deadline) {
			deadline = parent
		}
	}
	ctx, cancel := context.WithTimeout(ctx, noticeClaimTimeout)
	defer cancel()
	var claim watchPageClaim
	entry, err := store.AppendWatchPage(ctx, id.Partition, id.Repo, id.StopID, stamp,
		func(st allstop.State, pages []allstop.ChainEntry) (json.RawMessage, error) {
			for _, c := range watchPageCandidates(st, pages, stamp) {
				if !id.matches(c.id) {
					continue
				}
				if err := noticeClaimAdmits(c.state, stamp); err != nil {
					return nil, err
				}
				claim = watchPageClaim{id: c.id, released: c.released, attempt: c.state.claims + 1}
				return json.Marshal(watchPagePayload{watchPageID: c.id, DedupeKey: c.id.key(),
					Phase: holdNoticePhaseClaimed, Attempt: claim.attempt})
			}
			return nil, errNoticeClaimLost
		})
	if err != nil {
		return watchPageClaim{}, err
	}
	claim.sequence, claim.stamp, claim.deadline = entry.Sequence, stamp, deadline
	return claim, nil
}

func (s *Server) recordWatchPageOutcome(ctx context.Context, store watchPageStore, claim watchPageClaim, crewSeq int64, class string) error {
	now := s.nowFunc().UTC()
	ctx, cancel := noticeOutcomeContext(ctx, claim.stamp, now)
	defer cancel()
	id := claim.id
	out := watchPagePayload{watchPageID: id, DedupeKey: id.key(), Attempt: claim.attempt,
		ClaimSequence: claim.sequence, CrewSequence: crewSeq, ErrorClass: class}
	switch {
	case class == "":
		out.Phase = holdNoticePhaseSent
	case noticeErrorTerminal(class):
		out.Phase = noticePhaseRefused
	default:
		retry := claim.stamp.Add(noticeRetryBackoff(claim.attempt))
		out.Phase, out.RetryAt = holdNoticePhaseFailed, &retry
	}
	_, err := store.AppendWatchPage(ctx, id.Partition, id.Repo, id.StopID, now,
		func(_ allstop.State, pages []allstop.ChainEntry) (json.RawMessage, error) {
			for _, r := range id.rows(pages) {
				if r.Sequence == claim.sequence && r.Phase == holdNoticePhaseClaimed && r.Attempt == claim.attempt && r.DedupeKey == out.DedupeKey {
					return json.Marshal(out)
				}
			}
			return nil, errNoticeClaimLost
		})
	return err
}

func watchPageMessage(claim watchPageClaim) crewmessage.Message {
	id := claim.id
	event := "engagement"
	if id.PageKind == watchPageExpiry {
		event = "expiry"
	}
	summary := fmt.Sprintf("Watch all-stop %s for %s, stop %s. This stop may since have been released. Check current status before acting.", event, id.Repo, id.StopID)
	if claim.released {
		summary = fmt.Sprintf("Delayed report of watch all-stop %s for %s, stop %s. This stop has already been released. No release is needed for this stop. Check current repository status for other stops.", event, id.Repo, id.StopID)
	}
	ref := strconv.FormatInt(id.ActSequence, 10)
	return crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion, Type: crewmessage.TypeEscalation,
		SenderRole: crewmessage.RoleWatch, RecipientRole: crewmessage.RoleCaptain,
		Anchor:   crewmessage.Anchor{Repository: id.Repo},
		Evidence: []crewmessage.EvidenceReference{{Kind: crewmessage.EvidenceAuditEntry, Ref: ref}},
		Payload: crewmessage.Payload{
			Summary:            summary + " For the reason, read engagement audit entry " + ref + ".\ndedupe_key: " + id.key(),
			RecommendedDefault: "Review current all-stop status and the reason for each active stop.",
			Tradeoffs:          "Leaving a stop in place blocks new admissions even after expiry. Clearing it too soon can resume unsafe work.",
		},
	}
}

func (s *Server) sendWatchPage(ctx context.Context, sender holdNoticeSender, claim watchPageClaim) (int64, string, error) {
	now := s.nowFunc().UTC()
	deadline := claim.deadline
	if _, ok := noticeSendBudget(claim.stamp, now); !ok || !noticeSendWindowOpen(deadline, now) {
		return 0, noticeErrorClassLeaseShort, errNoticeSendWindowShort
	}
	msg := watchPageMessage(claim)
	raw, err := json.Marshal(msg)
	if err != nil {
		return 0, holdNoticeErrorClassInvalid, err
	}
	params := crewmessage.SendParams{RawMessage: raw, AccountID: claim.id.Partition,
		Actor: crewmessage.Actor{Kind: audit.ActorSystem, Subject: "system:watch-all-stop"}}
	if hook := noticeAfterSendDeadline; hook != nil {
		hook(ctx, claim.id.key())
	}
	sendCtx, cancel := s.noticeDeadlineContext(ctx, deadline)
	defer cancel()
	if !noticeSendWindowOpen(deadline, s.nowFunc().UTC()) || sendCtx.Err() != nil {
		return 0, noticeErrorClassLeaseShort, errNoticeSendWindowShort
	}
	row, err := sender.Send(sendCtx, params)
	var pe *crewmessage.ProjectionError
	var parse *crewmessage.ParseError
	var schema *crewmessage.SchemaError
	switch {
	case errors.As(err, &pe):
		s.cfg.Logger.WarnContext(ctx, "watch all-stop escalation committed but projection failed",
			"dedupe_key", claim.id.key(), "crew_sequence", pe.Sequence, "error", err)
		if row == nil {
			return pe.Sequence, "", nil
		}
	case errors.As(err, &parse), errors.As(err, &schema):
		return 0, holdNoticeErrorClassInvalid, err
	case err != nil:
		return 0, holdNoticeErrorClassSend, err
	case row == nil:
		return 0, holdNoticeErrorClassSend, errors.New("watch all-stop escalation returned no crew row")
	}
	s.notifyRootEscalationPage(ctx, &msg, nil, row)
	return row.SentSequence, "", nil
}

// deliverWatchPage returns only pre-claim failures for the sweep to park.
// Once a claim commits, durable history alone determines the next attempt.
func (s *Server) deliverWatchPage(ctx context.Context, store watchPageStore, sender holdNoticeSender, id watchPageID) error {
	if store == nil || sender == nil {
		err := errors.New("watch all-stop page needs a page store and crew mailbox")
		s.cfg.Logger.WarnContext(ctx, err.Error(), "dedupe_key", id.key())
		return err
	}
	claim, err := s.claimWatchPage(ctx, store, id)
	if errors.Is(err, errNoticeClaimLost) {
		return nil
	}
	if err != nil {
		s.cfg.Logger.WarnContext(ctx, "watch all-stop page claim failed", "dedupe_key", id.key(), "error", err)
		return err
	}
	seq, class, err := s.sendWatchPage(ctx, sender, claim)
	if err != nil {
		level := slog.LevelWarn
		if noticeErrorTerminal(class) {
			level = slog.LevelError
		}
		s.cfg.Logger.Log(ctx, level, "watch all-stop escalation send failed", "dedupe_key", id.key(), "error_class", class, "error", err)
	}
	if err := s.recordWatchPageOutcome(ctx, store, claim, seq, class); err != nil {
		s.cfg.Logger.WarnContext(ctx, "watch all-stop page outcome unconfirmed", "dedupe_key", id.key(), "claim_sequence", claim.sequence, "error", err)
	}
	return nil
}

// watchPageRegistered is a test hook on the caller, after registration and
// before the detached worker can start.
var watchPageRegistered func(context.Context)

func (s *Server) startWatchAllStopPage(ctx context.Context, act *audit.Entry) {
	store, _ := s.cfg.AllStopStore.(watchPageStore)
	sender := holdNoticeMailboxFromConfig(s)
	if store == nil || sender == nil {
		return
	}
	if act == nil || act.Category != allstop.CategoryEngaged || act.RunID != nil || act.ActorSubject == nil || !watchseat.IsSubject(*act.ActorSubject) {
		return
	}
	var p struct {
		Repo   string `json:"repo"`
		StopID string `json:"stop_id"`
	}
	if json.Unmarshal(act.Payload, &p) != nil || p.Repo == "" || p.StopID == "" {
		return
	}
	id := watchPageID{Repo: p.Repo, StopID: p.StopID, ActSequence: act.Sequence, PageKind: watchPageEngage}
	if act.AccountID != nil {
		account := *act.AccountID
		id.Partition = &account
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchActNoticeDetachedBudget)
	s.bgHoldNotices.Add(1)
	if hook := watchPageRegistered; hook != nil {
		hook(dctx)
	}
	go func() {
		defer s.bgHoldNotices.Done()
		defer cancel()
		_ = s.deliverWatchPage(dctx, store, sender, id)
	}()
}
