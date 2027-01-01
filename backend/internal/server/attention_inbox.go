package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
)

// The amendment waiter's workspace probe gets min(10s, remaining/3).
// Reserve most of even a one-second probe for parked work and transport.
const attentionInboxBudget = 250 * time.Millisecond

var (
	errInboxTimeout    = errors.New("attention inbox: 250ms deadline exceeded")
	errInboxVisibility = errors.New("attention inbox: repository visibility")
)

type attentionInbox struct {
	Unavailable                  bool   `json:"unavailable"`
	PageCut                      bool   `json:"page_cut"`
	EscalationsTruncated         bool   `json:"escalations_truncated"`
	ClosedEscalationCount        *int   `json:"closed_escalation_count,omitempty"`
	EscalationCompletenessNotice string `json:"escalation_completeness_notice,omitempty"`
}

type attentionListFunc func(context.Context, captainrequest.ListParams) (captainrequest.ListResult, error)

// Only the worker uses filter from here on. It can finish after cancellation
// without touching the response or blocking on delivery.
func readAttentionInbox(parent context.Context, filter *repoFilter, list attentionListFunc) (captainrequest.ListResult, error) {
	budget, stop := context.WithTimeoutCause(parent, attentionInboxBudget, errInboxTimeout)
	defer stop()
	ctx, cancel := context.WithCancelCause(budget)
	defer cancel(nil)
	params := captainListParams(ctx, filter, func(err error) {
		cancel(fmt.Errorf("%w: %w", errInboxVisibility, err))
	})
	type result struct {
		page captainrequest.ListResult
		err  error
	}
	done := make(chan result, 1)
	go func() {
		var res result
		defer func() {
			if v := recover(); v != nil {
				res.err = fmt.Errorf("attention inbox: panic: %v", v)
			}
			done <- res
		}()
		res.page, res.err = list(ctx, params)
	}()
	var out result
	select {
	case <-ctx.Done():
	case out = <-done:
	}
	// The first cause wins even if both cases were ready. A lookup timing
	// out independently of our budget is a real visibility failure.
	if cause := context.Cause(ctx); cause != nil {
		return captainrequest.ListResult{}, cause
	}
	return out.page, out.err
}

func (s *Server) appendAttentionInbox(w http.ResponseWriter, r *http.Request, filter *repoFilter, list attentionListFunc, limit int, resp *attentionResponse, viewer *runLineageViewer) bool {
	ctx := r.Context()
	page, err := readAttentionInbox(ctx, filter, list)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		code := captainrequest.Code(err)
		if code == "" {
			code = "service_unavailable"
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "attention: captain inbox read failed",
			slog.String("code", code), slog.String("error", err.Error()))
		if errors.Is(err, errInboxVisibility) {
			s.writeRepoFilterUnavailable(w, r)
			return false
		}
		resp.CaptainInbox = &attentionInbox{Unavailable: true}
		return true
	}

	captainrequest.SortListed(page.Items)
	slots := limit - len(resp.Items)
	resp.CaptainInbox = &attentionInbox{
		PageCut:                      len(page.Items) > slots,
		EscalationsTruncated:         page.EscalationsTruncated,
		ClosedEscalationCount:        &page.ClosedEscalationCount,
		EscalationCompletenessNotice: escalationCompletenessNotice,
	}
	shown := page.Items[:min(slots, len(page.Items))]
	// Every command before any other text: what it looks up is remembered, so
	// the other texts of the response can't use up its lookups. Then what the
	// reviewers wrote in the parked items.
	for _, l := range shown {
		if l.Request != nil {
			viewer.projectRunIDs(l.Request.Raised.Command, uuid.Nil)
		}
	}
	viewer.projectAttentionPoints(resp.Items)
	id := IdentityFrom(ctx)
	for _, l := range shown {
		resp.Items = append(resp.Items, s.attentionInboxItem(id, viewer.projectCaptainRequest(l, captainRequestSession(id)), page.AsOf))
	}
	return true
}

func (s *Server) attentionInboxItem(id Identity, l captainrequest.Listed, asOf time.Time) attentionItem {
	it := attentionItem{Kind: l.Source(), Priority: attentionPriority[l.Source()]}
	if e := l.Escalation; e != nil {
		ref := listedEscalation(e, asOf)
		seq := strconv.FormatInt(ref.SentSequence, 10)
		it.ID, it.Title = it.Kind+":"+seq, "Crew escalation "+seq
		it.Context.CrewEscalation = &ref
		return it
	}

	key := l.Request.ID().String()
	it.ID, it.Title = it.Kind+":"+key, "Captain request "+key
	it.Since = &l.Request.RaisedAt
	it.Context.CaptainRequest = s.listedRequest(id, l, asOf)
	// Carry forward the credential-safe repository, including View's empty
	// fallback for a malformed stored value.
	switch body := it.Context.CaptainRequest.(type) {
	case captainRequestResponse:
		it.Repo = body.Repository
	case captainRequestAgentResponse:
		it.Repo = body.Request.Repository
	}
	return it
}
