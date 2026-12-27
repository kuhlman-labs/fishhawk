package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
)

// --- fixtures ---------------------------------------------------------------

// pageEventLog orders the pager's calls against the audit appends, so a test
// can assert the crew_escalation_page row is written AFTER the page call.
type pageEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *pageEventLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *pageEventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// pageAudit is an auditFake whose GLOBAL appends get real sequences and can
// fail for one category. Like the pool, it refuses a done context, and an
// append of stallCategory blocks until its context is done (a held advisory
// lock).
type pageAudit struct {
	*auditFake
	log           *pageEventLog
	failCategory  string
	stallCategory string
	gmu           sync.Mutex
	seq           int64
	global        []*audit.Entry
}

func newPageAudit(log *pageEventLog) *pageAudit {
	return &pageAudit{auditFake: newAuditFake(), log: log}
}

func (a *pageAudit) AppendGlobalChained(ctx context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	if a.stallCategory != "" && p.Category == a.stallCategory {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.failCategory != "" && p.Category == a.failCategory {
		return nil, errors.New("pageAudit: injected global append failure")
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	a.seq++
	e := &audit.Entry{ID: uuid.New(), Sequence: 9000 + a.seq, Timestamp: p.Timestamp, Category: p.Category,
		ActorKind: p.ActorKind, Payload: p.Payload, AccountID: p.AccountID}
	a.global = append(a.global, e)
	if a.log != nil {
		a.log.add("append:" + p.Category)
	}
	return e, nil
}

func (a *pageAudit) globalRows(category string) []*audit.Entry {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	var out []*audit.Entry
	for _, e := range a.global {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out
}

// pageRowsOf decodes every crew_escalation_page row the fake holds.
func pageRowsOf(t *testing.T, a *pageAudit) []crewEscalationPagePayload {
	t.Helper()
	var out []crewEscalationPagePayload
	for _, e := range a.globalRows(CategoryCrewEscalationPage) {
		var p crewEscalationPagePayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode %s: %v", e.Payload, err)
		}
		out = append(out, p)
	}
	return out
}

// claimSequenceOf returns the sequence of the push_notification_sent claim
// row carrying source_sequence seq.
func claimSequenceOf(t *testing.T, a *pageAudit, seq int64) int64 {
	t.Helper()
	for _, e := range a.globalRows(issuecomment.CategoryPushNotificationSent) {
		var p struct {
			SourceSequence int64 `json:"source_sequence"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		if p.SourceSequence == seq {
			return e.Sequence
		}
	}
	t.Fatalf("no push_notification_sent claim row for source_sequence %d", seq)
	return 0
}

// stubRepositoryPager is a run-page recorder that is ALSO a RepositoryPager
// with a configurable sink list and return. block makes PageRepository wait
// for its context to be done and fail as a stalled claim append does.
type stubRepositoryPager struct {
	*pageClassRecorder
	log   *pageEventLog
	sinks []string
	res   issuecomment.RepositoryPageResult
	err   error
	block bool
	mu    sync.Mutex
	pages []issuecomment.RepositoryPage
}

func (p *stubRepositoryPager) RepositoryPageSinks() []string { return p.sinks }

func (p *stubRepositoryPager) PageRepository(ctx context.Context, pg issuecomment.RepositoryPage) (issuecomment.RepositoryPageResult, error) {
	p.mu.Lock()
	p.pages = append(p.pages, pg)
	p.mu.Unlock()
	if p.log != nil {
		p.log.add("page")
	}
	if p.block {
		<-ctx.Done()
		return issuecomment.RepositoryPageResult{}, fmt.Errorf("%w: %v", issuecomment.ErrRepositoryPageClaimFailed, ctx.Err())
	}
	return p.res, p.err
}

func (p *stubRepositoryPager) calls() []issuecomment.RepositoryPage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]issuecomment.RepositoryPage(nil), p.pages...)
}

// captainLookup is one recorded watchCaptainRead call.
type captainLookup struct {
	account *uuid.UUID
	repo    string
}

// captainStub is the watchCaptainRead seam: it records every lookup and
// answers per (account, repository), or with err. Like the real store, it
// refuses a done context.
type captainStub struct {
	mu    sync.Mutex
	calls []captainLookup
	seats map[string]*captain.Record
	err   error
}

func captainKey(account *uuid.UUID, repo string) string {
	if account == nil {
		return "<nil>|" + repo
	}
	return account.String() + "|" + repo
}

func (c *captainStub) seat(account *uuid.UUID, repo, subject string, verified bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seats == nil {
		c.seats = map[string]*captain.Record{}
	}
	c.seats[captainKey(account, repo)] = &captain.Record{Subject: subject, IdentityVerified: verified}
}

func (c *captainStub) read(ctx context.Context, account *uuid.UUID, repo string) (*captain.Record, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, captainLookup{account: account, repo: repo})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.err != nil {
		return nil, c.err
	}
	return c.seats[captainKey(account, repo)], nil
}

func (c *captainStub) lookups() []captainLookup {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]captainLookup(nil), c.calls...)
}

// pageHarness is a hermetic server with the captain seam stubbed, a
// sequence-assigning audit fake and a captured log.
type pageHarness struct {
	t    *testing.T
	s    *Server
	aud  *pageAudit
	log  *pageEventLog
	cap  *captainStub
	logs *bytes.Buffer
}

func newPageHarness(t *testing.T) *pageHarness {
	t.Helper()
	h := &pageHarness{t: t, log: &pageEventLog{}, cap: &captainStub{}, logs: &bytes.Buffer{}}
	h.aud = newPageAudit(h.log)
	h.s = New(Config{Addr: "127.0.0.1:0", AuditRepo: h.aud,
		Logger: slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	h.s.watchCaptainRead = h.cap.read
	return h
}

// pager installs a stub pager over sinks as the issue notifier.
func (h *pageHarness) pager(sinks ...string) *stubRepositoryPager {
	p := &stubRepositoryPager{pageClassRecorder: &pageClassRecorder{}, log: h.log, sinks: sinks}
	if len(sinks) > 0 {
		p.res = issuecomment.RepositoryPageResult{Sinks: append([]string(nil), sinks...), ClaimSequences: []int64{77}}
	}
	h.s.issueNotifier = p
	return p
}

// send drives the ONE page hook a send site calls, as a root escalation,
// then waits for the detached page.
func (h *pageHarness) send(row *crewmessage.Row) {
	h.s.notifyRootEscalationPage(context.Background(), &crewmessage.Message{Type: crewmessage.TypeEscalation}, nil, row)
	h.waitPages()
}

// waitPages waits for every detached page, failing when one is still
// running after pageWaitLimit (a stalled page never released).
func (h *pageHarness) waitPages() {
	h.t.Helper()
	waitDetachedPages(h.t, h.s)
}

// pageWaitLimit bounds a test's wait for a detached page. Every budget a
// test shortens is far below it.
const pageWaitLimit = 20 * time.Second

func waitDetachedPages(t *testing.T, s *Server) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		s.waitHoldNotices()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(pageWaitLimit):
		t.Fatalf("a detached escalation page is still running after %s: a stalled append was never released", pageWaitLimit)
	}
}

// shortenPageBudget sets crewEscalationPageBudget for one test. Register it
// BEFORE the harness, so the restore runs after the harness drains.
func shortenPageBudget(t *testing.T, d time.Duration) {
	t.Helper()
	prev := crewEscalationPageBudget
	crewEscalationPageBudget = d
	t.Cleanup(func() { crewEscalationPageBudget = prev })
}

var pageSentAt = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)

// repoEscalationRow is a committed repository-anchored root escalation row.
func repoEscalationRow(account *uuid.UUID, repo string, recipient crewmessage.Role, seq int64) *crewmessage.Row {
	return &crewmessage.Row{
		SentSequence: seq, AccountID: account, Repository: repo,
		MessageType: crewmessage.TypeEscalation, SenderRole: crewmessage.RoleWatch, RecipientRole: recipient,
		ThreadRootSequence: seq, State: crewmessage.StateOpen, SentAt: pageSentAt,
	}
}

func onlyPageRow(t *testing.T, h *pageHarness) crewEscalationPagePayload {
	t.Helper()
	rows := pageRowsOf(t, h.aud)
	if len(rows) != 1 {
		t.Fatalf("crew_escalation_page rows = %+v; want exactly one", rows)
	}
	return rows[0]
}

// --- the sitting-captain route ------------------------------------------------

// A sitting captain and a configured sink: the reader is keyed on exactly the
// row's (account, repository), one page reaches the pager, and ONE row records
// paged AFTER the page call.
func TestRepositoryEscalationPage_SittingCaptainPages(t *testing.T) {
	h := newPageHarness(t)
	acctA := uuid.New()
	h.cap.seat(&acctA, "o/r", "github:captain", true)
	p := h.pager("webhook")

	h.send(repoEscalationRow(&acctA, "o/r", crewmessage.RoleCaptain, 41))

	look := h.cap.lookups()
	if len(look) != 1 || look[0].account == nil || *look[0].account != acctA || look[0].repo != "o/r" {
		t.Fatalf("captain lookups = %+v; want exactly (acctA, o/r)", look)
	}
	calls := p.calls()
	if len(calls) != 1 {
		t.Fatalf("PageRepository calls = %d; want 1", len(calls))
	}
	c := calls[0]
	if c.Repository != "o/r" || c.SourceSequence != 41 || c.CaptainSubject != "github:captain" ||
		c.AccountID == nil || *c.AccountID != acctA || c.Decision != "Crew escalation to the captain" ||
		c.Event != "crew_escalation_sent" || !c.OccurredAt.Equal(pageSentAt) {
		t.Fatalf("page = %+v", c)
	}
	row := onlyPageRow(t, h)
	if row.Outcome != "paged" || row.CaptainSubject != "github:captain" || row.IdentityVerified == nil || !*row.IdentityVerified ||
		len(row.Sinks) != 1 || row.Sinks[0] != "webhook" || len(row.ClaimSequences) != 1 || row.ClaimSequences[0] != 77 ||
		row.SourceSequence != 41 || row.Repository != "o/r" {
		t.Fatalf("row = %+v; want paged naming the captain, [webhook] and claim [77]", row)
	}
	entries := h.aud.globalRows(CategoryCrewEscalationPage)
	if entries[0].AccountID == nil || *entries[0].AccountID != acctA {
		t.Errorf("row account = %v; want acctA's global partition", entries[0].AccountID)
	}
	if got := strings.Join(h.log.all(), ","); got != "page,append:crew_escalation_page" {
		t.Errorf("order = %s; want the page call BEFORE the record", got)
	}
	if len(p.pageClass) != 0 {
		t.Errorf("run page-class hook fired %v for a run-less row", p.pageClass)
	}
}

// Constraint 5b: the captain is keyed by (account, repository). Two sends on
// the same repository in two partitions resolve their own captains.
func TestRepositoryEscalationPage_CaptainKeyedByAccountAndRepository(t *testing.T) {
	h := newPageHarness(t)
	acctA, acctB := uuid.New(), uuid.New()
	h.cap.seat(&acctA, "o/r", "github:captain-a", true)
	h.cap.seat(&acctB, "o/r", "github:captain-b", false)
	p := h.pager("webhook")

	h.send(repoEscalationRow(&acctA, "o/r", crewmessage.RoleCaptain, 51))
	h.send(repoEscalationRow(&acctB, "o/r", crewmessage.RoleCaptain, 52))

	rows := pageRowsOf(t, h.aud)
	if len(rows) != 2 || rows[0].Outcome != "paged" || rows[0].CaptainSubject != "github:captain-a" ||
		rows[1].Outcome != "paged" || rows[1].CaptainSubject != "github:captain-b" || *rows[1].IdentityVerified {
		t.Fatalf("rows = %+v; want captain A then captain B (unverified)", rows)
	}
	calls := p.calls()
	if len(calls) != 2 || calls[0].CaptainSubject != "github:captain-a" || calls[1].CaptainSubject != "github:captain-b" {
		t.Fatalf("pages = %+v", calls)
	}
}

// --- no sitting captain -------------------------------------------------------

// A vacant seat pages nobody. The pager has a sink, so a page WOULD fire
// without the basis guard.
func TestRepositoryEscalationPage_VacantSeatPagesNobody(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	p := h.pager("webhook")

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 61))

	if n := len(p.calls()); n != 0 {
		t.Fatalf("a vacant seat paged %d times", n)
	}
	if row := onlyPageRow(t, h); row.Outcome != "vacant" || row.CaptainSubject != "" || row.Reason != "" {
		t.Fatalf("row = %+v; want vacant", row)
	}
}

// A failed captain read is unavailable (captain_read_failed), never vacant,
// and pages nobody.
func TestRepositoryEscalationPage_CaptainReadFailurePagesNobody(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	h.cap.err = errors.New("captain store down")
	p := h.pager("webhook")

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 62))

	if n := len(p.calls()); n != 0 {
		t.Fatalf("an unreadable captain record paged %d times", n)
	}
	if row := onlyPageRow(t, h); row.Outcome != "unavailable" || row.Reason != "captain_read_failed" {
		t.Fatalf("row = %+v; want unavailable / captain_read_failed", row)
	}
	if !strings.Contains(h.logs.String(), "captain record unreadable") {
		t.Errorf("no WARN for the failed read; logs:\n%s", h.logs.String())
	}
}

// An unwired captain store is unavailable (captain_store_unconfigured).
func TestRepositoryEscalationPage_UnwiredCaptainStorePagesNobody(t *testing.T) {
	h := newPageHarness(t)
	h.s.watchCaptainRead = nil
	acct := uuid.New()
	p := h.pager("webhook")

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 63))

	if n := len(p.calls()); n != 0 {
		t.Fatalf("an unwired captain store paged %d times", n)
	}
	if row := onlyPageRow(t, h); row.Outcome != "unavailable" || row.Reason != "captain_store_unconfigured" {
		t.Fatalf("row = %+v; want unavailable / captain_store_unconfigured", row)
	}
}

// --- no page channel ------------------------------------------------------------

// A sitting captain with (i) no notifier and (ii) a pager with no sink records
// no_channel naming the captain and never calls the pager.
func TestRepositoryEscalationPage_NoChannelRecordsWhy(t *testing.T) {
	t.Run("no notifier", func(t *testing.T) {
		h := newPageHarness(t)
		acct := uuid.New()
		h.cap.seat(&acct, "o/r", "github:captain", true)
		h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 71))
		if row := onlyPageRow(t, h); row.Outcome != "no_channel" || row.CaptainSubject != "github:captain" {
			t.Fatalf("row = %+v; want no_channel naming the captain", row)
		}
	})
	t.Run("notifier is not a pager", func(t *testing.T) {
		h := newPageHarness(t)
		acct := uuid.New()
		h.cap.seat(&acct, "o/r", "github:captain", true)
		h.s.issueNotifier = &pageClassRecorder{}
		h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 72))
		if row := onlyPageRow(t, h); row.Outcome != "no_channel" {
			t.Fatalf("row = %+v; want no_channel", row)
		}
	})
	t.Run("pager with no sink", func(t *testing.T) {
		h := newPageHarness(t)
		acct := uuid.New()
		h.cap.seat(&acct, "o/r", "github:captain", true)
		p := h.pager()
		h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 73))
		if n := len(p.calls()); n != 0 {
			t.Fatalf("a sink-less pager was called %d times", n)
		}
		if row := onlyPageRow(t, h); row.Outcome != "no_channel" || row.CaptainSubject != "github:captain" {
			t.Fatalf("row = %+v; want no_channel naming the captain", row)
		}
	})
}

// A configured sink whose pager reports neither a sink nor an error is a
// delivery that was never confirmed: claim_failed / page_unconfirmed with a
// WARN, never no_channel (approval condition 5 reserves no_channel for a
// deployment with no sink configured).
func TestRepositoryEscalationPage_EmptyPagerResultIsNotNoChannel(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")
	p.res = issuecomment.RepositoryPageResult{}
	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 74))
	if n := len(p.calls()); n != 1 {
		t.Fatalf("pager calls = %d; want 1", n)
	}
	if row := onlyPageRow(t, h); row.Outcome != "claim_failed" || row.Reason != "page_unconfirmed" || len(row.Sinks) != 0 {
		t.Fatalf("row = %+v; want claim_failed / page_unconfirmed (a sink is configured; nothing was confirmed sent)", row)
	}
	if !strings.Contains(h.logs.String(), "the pager confirmed no sink and no error") {
		t.Errorf("no WARN for the unconfirmed page; logs:\n%s", h.logs.String())
	}
}

// --- the pager's failures -------------------------------------------------------

// Constraint 4: a claim failure records claim_failed and NEVER paged. Any
// other pager error is claim_failed with reason page_failed; the raw error
// never reaches the chain.
func TestRepositoryEscalationPage_ClaimFailureRecordsClaimFailed(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		reason string
	}{
		{"claim append failed", issuecomment.ErrRepositoryPageClaimFailed, "claim_append_failed"},
		{"other pager error", errors.New("secret-bearing transport detail"), "page_failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newPageHarness(t)
			acct := uuid.New()
			h.cap.seat(&acct, "o/r", "github:captain", true)
			p := h.pager("webhook")
			p.res, p.err = issuecomment.RepositoryPageResult{}, c.err
			h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 81))
			row := onlyPageRow(t, h)
			if row.Outcome != "claim_failed" || row.Reason != c.reason || len(row.Sinks) != 0 {
				t.Fatalf("row = %+v; want claim_failed / %s", row, c.reason)
			}
			raw := h.aud.globalRows(CategoryCrewEscalationPage)[0].Payload
			if strings.Contains(string(raw), "secret-bearing") {
				t.Errorf("the raw pager error reached the chain: %s", raw)
			}
		})
	}
}

// A stub pager's queue-full return records queue_full with its claim
// sequences, never paged. Supplementary to the real-Router test below.
func TestRepositoryEscalationPage_QueueFullRecordsQueueFull(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")
	p.res, p.err = issuecomment.RepositoryPageResult{ClaimSequences: []int64{9}}, issuecomment.ErrRepositoryPageQueueFull
	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 82))
	row := onlyPageRow(t, h)
	if row.Outcome != "queue_full" || len(row.ClaimSequences) != 1 || row.ClaimSequences[0] != 9 || len(row.Sinks) != 0 {
		t.Fatalf("row = %+v; want queue_full citing claim [9]", row)
	}
}

// A partial Router failure beside a success is still paged (the page reached
// a sink), logged WARN.
func TestRepositoryEscalationPage_PartialFailureBesideSuccessIsPaged(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")
	p.res = issuecomment.RepositoryPageResult{Sinks: []string{"webhook"}, ClaimSequences: []int64{5, 6}}
	p.err = issuecomment.ErrRepositoryPageClaimFailed
	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 83))
	if row := onlyPageRow(t, h); row.Outcome != "paged" || len(row.ClaimSequences) != 2 {
		t.Fatalf("row = %+v; want paged with both claims", row)
	}
	if !strings.Contains(h.logs.String(), "a page channel failed beside a successful page") {
		t.Errorf("no WARN for the partial failure; logs:\n%s", h.logs.String())
	}
}

// --- through the real Router and PushChannel -------------------------------------

// gatedPushSink records deliveries; Deliver signals entered and then blocks
// on gate when one is set.
type gatedPushSink struct {
	name    string
	gate    chan struct{}
	entered chan struct{}
	mu      sync.Mutex
	events  []pushnotify.Event
}

func (s *gatedPushSink) Name() string { return s.name }

func (s *gatedPushSink) Deliver(_ context.Context, e pushnotify.Event) error {
	if s.entered != nil {
		select {
		case s.entered <- struct{}{}:
		default:
		}
	}
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
	return nil
}

func (s *gatedPushSink) delivered() []pushnotify.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]pushnotify.Event(nil), s.events...)
}

// realPushRouter wires a real Router over a real PushChannel and Dispatcher
// (one sink) as the issue notifier, auditing into aud.
func realPushRouter(t *testing.T, s *Server, aud audit.Repository, sink pushnotify.Sink, opts pushnotify.Options) *pushnotify.Dispatcher {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Logger = quiet
	opts.OnOutcome = issuecomment.PushOutcomeRecorder(aud, nil, quiet)
	d := pushnotify.NewDispatcher([]pushnotify.Sink{sink}, opts)
	ch := issuecomment.NewPushChannel(issuecomment.PushDeps{Runs: newOrchestratorRepo(), Audit: aud, Dispatcher: d, Logger: quiet})
	if ch == nil {
		t.Fatal("NewPushChannel returned nil")
	}
	s.issueNotifier = issuecomment.NewRouter(ch)
	return d
}

// Condition 5: with a push sink configured, a sitting captain's escalation
// records paged through the real Router and PushChannel, and the sink gets
// one run-less event addressed to the captain.
func TestRepositoryEscalationPage_PagedThroughRealPushChannel(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	sink := &gatedPushSink{name: "webhook"}
	d := realPushRouter(t, h.s, h.aud, sink, pushnotify.Options{})

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 91))
	if err := d.Close(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}

	row := onlyPageRow(t, h)
	claim := claimSequenceOf(t, h.aud, 91)
	if row.Outcome != "paged" || len(row.ClaimSequences) != 1 || row.ClaimSequences[0] != claim ||
		len(row.Sinks) != 1 || row.Sinks[0] != "webhook" {
		t.Fatalf("row = %+v; want paged citing claim %d", row, claim)
	}
	evs := sink.delivered()
	if len(evs) != 1 || evs[0].RunID != "" || evs[0].Repo != "o/r" || evs[0].Captain != "github:captain" ||
		pushnotify.DeliveryID(evs[0]) != "global:91" {
		t.Fatalf("deliveries = %+v; want one run-less page to github:captain", evs)
	}
}

// Condition 2 (DECIDING): a real PushChannel saturated behind the real Router
// — the worker observed blocked in delivery, then the queue filled — records
// queue_full on the final crew_escalation_page row, citing the ACTUAL
// committed claim sequence.
func TestRepositoryEscalationPage_QueueFullThroughRealRouterAndPushChannel(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	gate := make(chan struct{})
	sink := &gatedPushSink{name: "webhook", gate: gate, entered: make(chan struct{}, 1)}
	d := realPushRouter(t, h.s, h.aud, sink, pushnotify.Options{QueueSize: 1, Workers: 1, SinkTimeout: time.Hour})
	t.Cleanup(func() {
		close(gate)
		_ = d.Close(context.Background())
	})

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 101))
	select {
	case <-sink.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first page never reached the sink")
	}
	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 102)) // fills the one queue slot
	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 103)) // dropped

	rows := pageRowsOf(t, h.aud)
	if len(rows) != 3 || rows[0].Outcome != "paged" || rows[1].Outcome != "paged" {
		t.Fatalf("rows = %+v; want paged, paged, queue_full", rows)
	}
	last := rows[2]
	claim := claimSequenceOf(t, h.aud, 103)
	if last.SourceSequence != 103 || last.Outcome != "queue_full" || len(last.Sinks) != 0 ||
		len(last.ClaimSequences) != 1 || last.ClaimSequences[0] != claim {
		t.Fatalf("final row = %+v; want queue_full citing the committed claim %d", last, claim)
	}
}

// --- record failure after a successful claim ---------------------------------------

// Constraint 4, accepted behaviour: when the crew_escalation_page append
// fails after the pager succeeded, the page stands (one pager call), no row
// is written, and a WARN names the source_sequence and the lost outcome.
func TestRepositoryEscalationPage_RecordFailureAfterClaimStillPages(t *testing.T) {
	h := newPageHarness(t)
	h.aud.failCategory = CategoryCrewEscalationPage
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 111))

	if n := len(p.calls()); n != 1 {
		t.Fatalf("pager calls = %d; want exactly 1 (no retry, no skip)", n)
	}
	if rows := pageRowsOf(t, h.aud); len(rows) != 0 {
		t.Fatalf("rows = %+v; want none (the append failed)", rows)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, "outcome record append failed") || !strings.Contains(logs, "source_sequence=111") ||
		!strings.Contains(logs, "outcome=paged") {
		t.Errorf("WARN does not name the source_sequence and the lost outcome; logs:\n%s", logs)
	}
}

// A nil audit repository logs WARN and still pages.
func TestRepositoryEscalationPage_NoAuditRepoWarns(t *testing.T) {
	h := newPageHarness(t)
	h.s.cfg.AuditRepo = nil
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")
	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 112))
	if n := len(p.calls()); n != 1 {
		t.Fatalf("pager calls = %d; want 1", n)
	}
	if !strings.Contains(h.logs.String(), "no audit repository; outcome not recorded") {
		t.Errorf("no WARN for the missing audit repository; logs:\n%s", h.logs.String())
	}
}

// --- what pages nobody and records nothing -------------------------------------------

// An escalation addressed to the watch never pages the captain. The seat is
// SITTING and the pager has a sink, so only the recipient guard decides.
func TestRepositoryEscalationPage_AddressedToWatchPagesNobody(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")
	row := repoEscalationRow(&acct, "o/r", crewmessage.RoleWatch, 121)
	row.SenderRole = crewmessage.RoleCaptain

	h.send(row)

	if n := len(p.calls()); n != 0 {
		t.Fatalf("an escalation to the watch paged the captain %d times", n)
	}
	if rows := pageRowsOf(t, h.aud); len(rows) != 0 {
		t.Fatalf("rows = %+v; want none", rows)
	}
}

// Condition 6: a captain-addressed issue_ref or decision_record_id escalation
// (run-less, no repository) makes zero captain lookups, zero pager calls and
// writes zero rows. The stub would answer a captain for ANY repository key
// the reader is asked about, so the repository guard alone decides.
func TestRepositoryEscalationPage_NonRepositoryAnchorPagesNobody(t *testing.T) {
	for name, mutate := range map[string]func(*crewmessage.Row){
		"issue_ref":          func(r *crewmessage.Row) { r.IssueRef = "o/r#5" },
		"decision_record_id": func(r *crewmessage.Row) { r.DecisionRecordID = "ADR-151" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newPageHarness(t)
			acct := uuid.New()
			h.cap.seat(&acct, "", "github:captain", true)
			p := h.pager("webhook")
			row := repoEscalationRow(&acct, "", crewmessage.RoleCaptain, 131)
			mutate(row)

			h.send(row)

			if n := len(h.cap.lookups()); n != 0 {
				t.Errorf("captain lookups = %d; want 0", n)
			}
			if n := len(p.calls()); n != 0 {
				t.Errorf("pager calls = %d; want 0", n)
			}
			if rows := pageRowsOf(t, h.aud); len(rows) != 0 {
				t.Errorf("rows = %+v; want none", rows)
			}
		})
	}
}

// A threaded reply and a non-escalation root page nobody and record nothing,
// even with a sitting captain and a sink.
func TestRepositoryEscalationPage_ThreadedReplyAndNonEscalationPageNobody(t *testing.T) {
	root := int64(140)
	for name, c := range map[string]struct {
		msg        *crewmessage.Message
		threadRoot *int64
	}{
		"threaded escalation reply": {&crewmessage.Message{Type: crewmessage.TypeEscalation}, &root},
		"root consult":              {&crewmessage.Message{Type: crewmessage.TypeConsult}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPageHarness(t)
			acct := uuid.New()
			h.cap.seat(&acct, "o/r", "github:captain", true)
			p := h.pager("webhook")
			h.s.notifyRootEscalationPage(context.Background(), c.msg, c.threadRoot,
				repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 141))
			h.waitPages()
			if n := len(p.calls()); n != 0 {
				t.Errorf("pager calls = %d; want 0", n)
			}
			if rows := pageRowsOf(t, h.aud); len(rows) != 0 {
				t.Errorf("rows = %+v; want none", rows)
			}
		})
	}
}

// A run-anchored root escalation keeps the run page-class hook (E77.6) and
// never reaches the run-less pager.
func TestRepositoryEscalationPage_RunAnchoredPathUnchanged(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")
	runID := uuid.New()
	row := &crewmessage.Row{SentSequence: 151, AccountID: &acct, RunID: &runID,
		MessageType: crewmessage.TypeEscalation, RecipientRole: crewmessage.RoleCaptain}

	h.send(row)

	if len(p.pageClass) != 1 || p.pageClass[0] != runID {
		t.Fatalf("run page-class calls = %v; want exactly [%s]", p.pageClass, runID)
	}
	if n := len(p.calls()); n != 0 {
		t.Errorf("PageRepository calls = %d; want 0", n)
	}
	if n := len(h.cap.lookups()); n != 0 {
		t.Errorf("captain lookups = %d; want 0", n)
	}
	if rows := pageRowsOf(t, h.aud); len(rows) != 0 {
		t.Errorf("rows = %+v; want none", rows)
	}
}

// --- the detached page lifetime (#5769 review) ------------------------------------

// A client disconnect AFTER the escalation committed never suppresses the
// page. The send context is already cancelled when the hook runs; the
// captain reader and the audit fake refuse a done context as the captain
// store and the pool do, so only the page's detached context lets the
// lookup, the real PushChannel's claim and the outcome row through: one
// claim, one delivery, one paged row citing that claim.
func TestRepositoryEscalationPage_CallerCancellationAfterCommitStillPages(t *testing.T) {
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	sink := &gatedPushSink{name: "webhook"}
	d := realPushRouter(t, h.s, h.aud, sink, pushnotify.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	h.s.notifyRootEscalationPage(ctx, &crewmessage.Message{Type: crewmessage.TypeEscalation}, nil,
		repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 161))
	h.waitPages()
	if err := d.Close(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}

	if n := len(h.cap.lookups()); n != 1 {
		t.Fatalf("captain lookups = %d; want 1", n)
	}
	if n := len(h.aud.globalRows(issuecomment.CategoryPushNotificationSent)); n != 1 {
		t.Fatalf("push claim rows = %d; want exactly 1", n)
	}
	claim := claimSequenceOf(t, h.aud, 161)
	if row := onlyPageRow(t, h); row.Outcome != "paged" || len(row.ClaimSequences) != 1 || row.ClaimSequences[0] != claim {
		t.Fatalf("row = %+v; want paged citing claim %d (the cancelled send must not suppress the page)", row, claim)
	}
	if evs := sink.delivered(); len(evs) != 1 || evs[0].Captain != "github:captain" {
		t.Fatalf("deliveries = %+v; want exactly one page to github:captain", evs)
	}
}

// A pager that runs out the page budget (a claim append stalled until the
// deadline) still gets its outcome recorded: the outcome append runs on a
// FRESH budget. The audit fake refuses a done context as the pool does, so
// an outcome append reusing the spent page context would write nothing.
func TestRepositoryEscalationPage_OutcomeRecordedAfterPagerSpendsBudget(t *testing.T) {
	shortenPageBudget(t, 100*time.Millisecond)
	h := newPageHarness(t)
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")
	p.block = true

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 171))

	if n := len(p.calls()); n != 1 {
		t.Fatalf("pager calls = %d; want 1", n)
	}
	if row := onlyPageRow(t, h); row.Outcome != "claim_failed" || row.Reason != "claim_append_failed" {
		t.Fatalf("row = %+v; want claim_failed / claim_append_failed recorded on the fresh budget", row)
	}
}

// A stalled outcome append (the account's advisory lock held) is released at
// its budget: the hook returns, the page stands, and the WARN names the lost
// outcome.
func TestRepositoryEscalationPage_StalledOutcomeAppendReleasedAtBudget(t *testing.T) {
	shortenPageBudget(t, 100*time.Millisecond)
	h := newPageHarness(t)
	h.aud.stallCategory = CategoryCrewEscalationPage
	acct := uuid.New()
	h.cap.seat(&acct, "o/r", "github:captain", true)
	p := h.pager("webhook")

	h.send(repoEscalationRow(&acct, "o/r", crewmessage.RoleCaptain, 181))

	if n := len(p.calls()); n != 1 {
		t.Fatalf("pager calls = %d; want 1", n)
	}
	if rows := pageRowsOf(t, h.aud); len(rows) != 0 {
		t.Fatalf("rows = %+v; want none (the append was stalled, then released)", rows)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "outcome record append failed") || !strings.Contains(logs, "outcome=paged") ||
		!strings.Contains(logs, "deadline exceeded") {
		t.Errorf("WARN does not name the lost outcome and the deadline; logs:\n%s", logs)
	}
}
