package server

// crew_escalation_page.go pages the sitting captain on a REPOSITORY-anchored
// root crew escalation (E116.16 / #5769, ADR-151 D10). Every watch escalation
// is repository-anchored (authorizeWatchSend), and a repository anchor has no
// run chain and no issue thread, so the run page-class hook cannot carry it.
// Instead the server resolves the captain through the captain record (the
// watchCaptainRead seam the watch seat binds to), hands the page to the
// notifier's optional run-less issuecomment.RepositoryPager (the push channel;
// every deployment-wide push sink is the captain's page channel, Captain D80 A
// — sinks are operator-owned and deployment-scoped; per-captain routing is a
// follow-up, #6205), and only THEN records ONE crew_escalation_page row on the
// account's global chain naming what happened.
//
// Ordering is the contract: `paged` is written only AFTER the pager reported
// a successful push claim, never on a claim failure. When the
// crew_escalation_page append itself fails after a successful claim, the page
// stands — the push_notification_sent claim row carrying the same
// source_sequence is its durable record — a WARN names the source_sequence and
// the outcome that was lost, and nothing retries (a retry would double-page).
//
// Lifetime: the page runs DETACHED (pageRepositoryEscalationDetached), on a
// goroutine tracked by bgHoldNotices under a context free of the caller's
// cancellation and bounded by crewEscalationPageBudget, the shape of
// pageUntilMergedDetached. The escalation is committed before the hook runs,
// so a client disconnect on the HTTP send must not suppress its page, and a
// stalled captain read or global-chain append must never pin the caller (the
// HTTP handler, or the serial hold-delay sweep): the caller returns at once
// and a stalled page is released at its deadline.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
)

// CategoryCrewEscalationPage is the RUN-LESS global-chain row recording the
// outcome of paging the captain on a repository-anchored root escalation
// (#5769). INTERNAL: not an issue-comment surface. Payload:
// crewEscalationPagePayload.
const CategoryCrewEscalationPage = "crew_escalation_page"

// Outcomes a crew_escalation_page row records.
const (
	// crewEscalationPageOutcomePaged: a sitting captain, a configured sink,
	// and the push claim committed and the page was enqueued.
	crewEscalationPageOutcomePaged = "paged"
	// crewEscalationPageOutcomeClaimFailed: the pager could not commit its
	// claim row (or failed otherwise), so nothing was sent.
	crewEscalationPageOutcomeClaimFailed = "claim_failed"
	// crewEscalationPageOutcomeQueueFull: the claim committed, then the
	// dispatcher queue was full and the page was dropped.
	crewEscalationPageOutcomeQueueFull = "queue_full"
	// crewEscalationPageOutcomeVacant: the captain record read fine and no
	// captain sits; nobody is paged.
	crewEscalationPageOutcomeVacant = "vacant"
	// crewEscalationPageOutcomeUnavailable: the captain record is not wired
	// or could not be read; never reported as vacant.
	crewEscalationPageOutcomeUnavailable = "unavailable"
	// crewEscalationPageOutcomeNoChannel: a captain sits but no run-less page
	// channel is configured (no push sink — a GitHub-only deployment).
	crewEscalationPageOutcomeNoChannel = "no_channel"
)

// Reasons a crew_escalation_page row carries beside a non-paged outcome. Each
// is a fixed token: a raw error never reaches the chain.
const (
	crewEscalationPageReasonStoreUnconfigured = "captain_store_unconfigured"
	crewEscalationPageReasonReadFailed        = "captain_read_failed"
	crewEscalationPageReasonClaimAppendFailed = "claim_append_failed"
	crewEscalationPageReasonPageFailed        = "page_failed"
	// crewEscalationPageReasonPageUnconfirmed: a sink is configured, yet the
	// pager reported neither a sink it handed the page to nor an error, so
	// no delivery was confirmed. A delivery failure, never no_channel.
	crewEscalationPageReasonPageUnconfirmed = "page_unconfirmed"
)

// crewEscalationPageBudget bounds one detached repository page: the captain
// read and the pager share one budget, and the outcome append gets a fresh
// one, so a pager that spent its budget never also costs the outcome row. A
// var so a test can shorten it; it is read on the caller's goroutine.
var crewEscalationPageBudget = 30 * time.Second

// crewEscalationPageEvent is the page-class kind token a run-less page
// carries: the escalation's crew_message_sent.
const crewEscalationPageEvent = "crew_escalation_sent"

// crewEscalationPageDecision is the page's one-line ask. It deliberately
// omits the repository: renderers append `on <repository>`, so it is named
// exactly once.
const crewEscalationPageDecision = "Crew escalation to the captain"

// crewEscalationPagePayload is the crew_escalation_page row body.
type crewEscalationPagePayload struct {
	SourceSequence   int64    `json:"source_sequence"`
	Repository       string   `json:"repository"`
	Outcome          string   `json:"outcome"`
	Reason           string   `json:"reason,omitempty"`
	CaptainSubject   string   `json:"captain_subject,omitempty"`
	IdentityVerified *bool    `json:"identity_verified,omitempty"`
	Sinks            []string `json:"sinks,omitempty"`
	ClaimSequences   []int64  `json:"claim_sequences,omitempty"`
}

// pageRepositoryEscalationDetached runs pageRepositoryEscalation for row on a
// goroutine tracked by bgHoldNotices (drained at shutdown) under a context
// detached from ctx's cancellation and bounded by crewEscalationPageBudget.
// It copies row, so the caller may reuse it. Every guard stays in
// pageRepositoryEscalation.
func (s *Server) pageRepositoryEscalationDetached(ctx context.Context, row *crewmessage.Row) {
	r, budget := *row, crewEscalationPageBudget
	s.bgHoldNotices.Add(1)
	go func() {
		defer s.bgHoldNotices.Done()
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
		s.pageRepositoryEscalation(pctx, &r, budget)
	}()
}

// pageRepositoryEscalation pages the sitting captain for a sent ROOT
// escalation anchored on a repository and addressed to the captain, then
// records the outcome. notifyRootEscalationPage has already established
// "root escalation"; this enforces the anchor and the recipient. Any other
// run-less anchor (issue_ref / decision_record_id) and an escalation
// addressed to anyone but the captain page nobody and record nothing. ctx
// bounds the captain read and the pager; recordBudget bounds the outcome
// append on its own.
func (s *Server) pageRepositoryEscalation(ctx context.Context, row *crewmessage.Row, recordBudget time.Duration) {
	if row.Repository == "" {
		return
	}
	if row.RecipientRole != crewmessage.RoleCaptain {
		return
	}
	rec := crewEscalationPagePayload{SourceSequence: row.SentSequence, Repository: row.Repository}
	subject, verified, basis, reason := s.repositoryEscalationCaptain(ctx, row)
	if basis != captainBasisCaptain {
		rec.Outcome, rec.Reason = crewEscalationPageOutcomeVacant, reason
		if basis == captainBasisUnavailable {
			rec.Outcome = crewEscalationPageOutcomeUnavailable
		}
		s.recordCrewEscalationPage(ctx, row, rec, recordBudget)
		return
	}
	rec.CaptainSubject, rec.IdentityVerified = subject, &verified
	pager, _ := s.issueNotifier.(issuecomment.RepositoryPager)
	if pager == nil || len(pager.RepositoryPageSinks()) == 0 {
		rec.Outcome = crewEscalationPageOutcomeNoChannel
		s.recordCrewEscalationPage(ctx, row, rec, recordBudget)
		return
	}
	res, err := pager.PageRepository(ctx, issuecomment.RepositoryPage{
		AccountID: row.AccountID, Repository: row.Repository, SourceSequence: row.SentSequence,
		Event: crewEscalationPageEvent, CaptainSubject: subject, Decision: crewEscalationPageDecision,
		OccurredAt: row.SentAt,
	})
	switch {
	case len(res.Sinks) > 0:
		rec.Outcome, rec.Sinks, rec.ClaimSequences = crewEscalationPageOutcomePaged, res.Sinks, res.ClaimSequences
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "crew escalation page: a page channel failed beside a successful page",
				slog.Int64("source_sequence", row.SentSequence), slog.String("repository", row.Repository),
				slog.String("error", err.Error()))
		}
	case errors.Is(err, issuecomment.ErrRepositoryPageQueueFull):
		rec.Outcome, rec.ClaimSequences = crewEscalationPageOutcomeQueueFull, res.ClaimSequences
	case err != nil:
		rec.Outcome, rec.Reason = crewEscalationPageOutcomeClaimFailed, crewEscalationPageReasonPageFailed
		if errors.Is(err, issuecomment.ErrRepositoryPageClaimFailed) {
			rec.Reason = crewEscalationPageReasonClaimAppendFailed
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "crew escalation page: page not sent",
			slog.Int64("source_sequence", row.SentSequence), slog.String("repository", row.Repository),
			slog.String("error", err.Error()))
	default:
		// RepositoryPageSinks named a sink, yet the pager confirmed none and
		// reported no error: nothing is known to have been handed to a sink.
		// That is a delivery failure; no_channel is reserved for a
		// deployment with no sink configured (approval condition 5).
		rec.Outcome, rec.Reason = crewEscalationPageOutcomeClaimFailed, crewEscalationPageReasonPageUnconfirmed
		rec.ClaimSequences = res.ClaimSequences
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "crew escalation page: the pager confirmed no sink and no error; page not confirmed sent",
			slog.Int64("source_sequence", row.SentSequence), slog.String("repository", row.Repository))
	}
	s.recordCrewEscalationPage(ctx, row, rec, recordBudget)
}

// repositoryEscalationCaptain resolves the sitting captain of row's
// (account, repository) through the captain record. An unwired store or a
// read error is unavailable (with its reason), never vacant.
func (s *Server) repositoryEscalationCaptain(ctx context.Context, row *crewmessage.Row) (subject string, verified bool, basis, reason string) {
	if s.watchCaptainRead == nil {
		return "", false, captainBasisUnavailable, crewEscalationPageReasonStoreUnconfigured
	}
	rec, err := s.watchCaptainRead(ctx, row.AccountID, row.Repository)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "crew escalation page: captain record unreadable; nobody paged",
			slog.Int64("source_sequence", row.SentSequence), slog.String("repository", row.Repository),
			slog.String("error", err.Error()))
		return "", false, captainBasisUnavailable, crewEscalationPageReasonReadFailed
	}
	if rec == nil {
		return "", false, captainBasisVacant, ""
	}
	return rec.Subject, rec.IdentityVerified, captainBasisCaptain, ""
}

// recordCrewEscalationPage appends ONE crew_escalation_page row on row's
// account global chain under a FRESH budget detached from ctx (the
// escalation is already committed, and the page may have spent ctx's
// budget), so a stalled append is released at budget. A failure is a WARN
// naming the source_sequence and the lost outcome; it never retries,
// because a retry after a successful claim would double-page.
func (s *Server) recordCrewEscalationPage(ctx context.Context, row *crewmessage.Row, p crewEscalationPagePayload, budget time.Duration) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	if s.cfg.AuditRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "crew escalation page: no audit repository; outcome not recorded",
			slog.Int64("source_sequence", p.SourceSequence), slog.String("outcome", p.Outcome))
		return
	}
	payload, err := json.Marshal(p)
	if err == nil {
		systemKind := audit.ActorSystem
		_, err = s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
			Timestamp: s.nowFunc().UTC(),
			Category:  CategoryCrewEscalationPage,
			ActorKind: &systemKind,
			Payload:   payload,
			AccountID: row.AccountID,
		})
	}
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"crew escalation page: outcome record append failed; a push_notification_sent claim row with this source_sequence, if any, is the page's durable record",
			slog.Int64("source_sequence", p.SourceSequence), slog.String("outcome", p.Outcome),
			slog.String("error", err.Error()))
	}
}
