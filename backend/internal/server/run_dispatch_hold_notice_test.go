package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// holdNoticeAudit is an in-memory chain with real sequences, timestamps and
// account ids, a GuardedChainAppender whose appendMu stands in for the
// run-row lock, and per-run set-read counting (the sweep cache tests).
type holdNoticeAudit struct {
	*auditFake
	mu       sync.Mutex
	appendMu sync.Mutex
	entries  []*audit.Entry
	setReads map[uuid.UUID]int
	// hidden runs' rows are invisible to every read (an uncommitted
	// transaction, the late-commit test).
	hidden map[uuid.UUID]bool
}

func newHoldNoticeAudit() *holdNoticeAudit {
	return &holdNoticeAudit{auditFake: newAuditFake(), setReads: map[uuid.UUID]int{}, hidden: map[uuid.UUID]bool{}}
}

func (h *holdNoticeAudit) add(p audit.ChainAppendParams, account *uuid.UUID) *audit.Entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	rid := p.RunID
	e := &audit.Entry{ID: uuid.New(), Sequence: int64(len(h.entries) + 1), RunID: &rid, Timestamp: p.Timestamp,
		Category: p.Category, ActorKind: p.ActorKind, ActorSubject: p.ActorSubject, Payload: p.Payload, AccountID: account}
	h.entries = append(h.entries, e)
	return e
}

func (h *holdNoticeAudit) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	h.appendMu.Lock()
	defer h.appendMu.Unlock()
	return h.add(p, nil), nil
}

func (h *holdNoticeAudit) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if guard == nil {
		return nil, audit.ErrNilAppendGuard
	}
	h.appendMu.Lock()
	defer h.appendMu.Unlock()
	if err := guard(ctx, h); err != nil {
		return nil, err
	}
	return h.add(p, nil), nil
}

func (h *holdNoticeAudit) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if category == CategoryRunDispatchHoldSet {
		h.setReads[runID]++
	}
	var out []*audit.Entry
	for _, e := range h.entries {
		if *e.RunID == runID && e.Category == category && !h.hidden[runID] {
			out = append(out, e)
		}
	}
	return out, nil
}

func (h *holdNoticeAudit) ListAll(_ context.Context, p audit.ListAllParams) ([]*audit.Entry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*audit.Entry
	for i := len(h.entries) - 1; i >= 0; i-- { // ts-descending, like the store
		e := h.entries[i]
		if (p.Category != nil && e.Category != *p.Category) || h.hidden[*e.RunID] {
			continue
		}
		if p.AccountID != "" && e.AccountID != nil && e.AccountID.String() != p.AccountID {
			continue
		}
		out = append(out, e)
		if p.Limit > 0 && len(out) == p.Limit {
			break
		}
	}
	return out, nil
}

// rows returns runID's committed rows of category.
func (h *holdNoticeAudit) rows(runID uuid.UUID, category string) []*audit.Entry {
	out, _ := h.ListForRunByCategory(context.Background(), runID, category)
	return out
}

// seed appends one row BY CONSTRUCTION (outside every guard) at ts.
func (h *holdNoticeAudit) seed(t *testing.T, runID uuid.UUID, category string, ts time.Time, actor string, payload any) *audit.Entry {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	kind := actorKindForSubject(actor)
	return h.add(audit.ChainAppendParams{RunID: runID, Timestamp: ts, Category: category, ActorKind: &kind, ActorSubject: &actor, Payload: raw}, nil)
}

// errHoldFault is every holdFaultAudit injected failure.
var errHoldFault = errors.New("holdFaultAudit: injected failure")

// holdFaultAudit wraps holdNoticeAudit with injected failures: listFail sees
// each ListForRunByCategory call's category and its 1-based per-category call
// count, appendFail each guarded append's 1-based call count. A guard still
// reads the inner chain, never a fault.
type holdFaultAudit struct {
	*holdNoticeAudit
	listFail    func(category string, call int) bool
	appendFail  func(call int) bool
	fmu         sync.Mutex
	listCalls   map[string]int
	appendCalls int
}

// fault installs a holdFaultAudit over f's chain as the server's AuditRepo.
func (f *holdNoticeFixture) fault(listFail func(string, int) bool, appendFail func(int) bool) *holdFaultAudit {
	h := &holdFaultAudit{holdNoticeAudit: f.aud, listFail: listFail, appendFail: appendFail, listCalls: map[string]int{}}
	f.s.cfg.AuditRepo = h
	return h
}

func (h *holdFaultAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	h.fmu.Lock()
	h.listCalls[category]++
	n := h.listCalls[category]
	h.fmu.Unlock()
	if h.listFail != nil && h.listFail(category, n) {
		return nil, errHoldFault
	}
	return h.holdNoticeAudit.ListForRunByCategory(ctx, runID, category)
}

func (h *holdFaultAudit) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	h.fmu.Lock()
	h.appendCalls++
	n := h.appendCalls
	h.fmu.Unlock()
	if h.appendFail != nil && h.appendFail(n) {
		return nil, errHoldFault
	}
	return h.holdNoticeAudit.AppendChainedGuarded(ctx, p, guard)
}

// holdFaultOn fails every call of category.
func holdFaultOn(category string) func(string, int) bool {
	return func(c string, _ int) bool { return c == category }
}

// holdFaultOnCall fails only the call-th call of category.
func holdFaultOnCall(category string, call int) func(string, int) bool {
	return func(c string, n int) bool { return c == category && n == call }
}

// holdNoticeSent is one recorded send.
type holdNoticeSent struct {
	msg    *crewmessage.Message
	raw    string
	params crewmessage.SendParams
}

// holdNoticeFakeSender validates every document through crewmessage.Parse
// (the real schema), records it and answers a sequence. fail > 0 fails that
// many sends; projection makes every send a committed *ProjectionError.
type holdNoticeFakeSender struct {
	mu         sync.Mutex
	sent       []holdNoticeSent
	fail       int
	projection bool
	// sendErr, when non-nil, is returned by every send (after Parse).
	sendErr error
	seq     int64
}

func (f *holdNoticeFakeSender) Send(_ context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	msg, err := crewmessage.Parse(p.RawMessage)
	if err != nil {
		return nil, err
	}
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	if f.fail > 0 {
		f.fail--
		return nil, errors.New("holdNoticeFakeSender: injected send failure")
	}
	f.seq++
	f.sent = append(f.sent, holdNoticeSent{msg: msg, raw: string(p.RawMessage), params: p})
	if f.projection {
		return nil, &crewmessage.ProjectionError{Sequence: 1000 + f.seq, Err: errors.New("projection")}
	}
	return &crewmessage.Row{SentSequence: 1000 + f.seq}, nil
}

func (f *holdNoticeFakeSender) all() []holdNoticeSent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]holdNoticeSent(nil), f.sent...)
}

// holdNoticeFixture wires a server over holdNoticeAudit, an orchestratorRepo,
// a fake sender and a settable clock.
type holdNoticeFixture struct {
	s      *Server
	aud    *holdNoticeAudit
	rr     *orchestratorRepo
	sender *holdNoticeFakeSender
	mu     sync.Mutex
	now    time.Time
}

func newHoldNoticeFixture(t *testing.T) *holdNoticeFixture {
	t.Helper()
	f := &holdNoticeFixture{aud: newHoldNoticeAudit(), rr: newOrchestratorRepo(), sender: &holdNoticeFakeSender{},
		now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.aud})
	f.s.nowFunc = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
	prev := holdNoticeMailbox
	holdNoticeMailbox = func(*Server) holdNoticeSender { return f.sender }
	t.Cleanup(func() {
		f.s.waitHoldNotices()
		holdNoticeMailbox = prev
	})
	return f
}

func (f *holdNoticeFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *holdNoticeFixture) clock() time.Time { return f.s.nowFunc() }

// newRun seeds a run on repository o/r in a fixed account.
func (f *holdNoticeFixture) newRun() *run.Run {
	r := f.rr.seedRun()
	f.rr.mu.Lock()
	r.Repo, r.AccountID = "o/r", "00000000-0000-0000-0000-00000000000a"
	f.rr.mu.Unlock()
	return r
}

// holdNoticeWatchSet is a watch-setter set payload BY CONSTRUCTION.
func holdNoticeWatchSet(reason, delayKey string, threshold int, extra map[string]any) map[string]any {
	p := map[string]any{
		"action": "set", "reason": reason, "actor": "watch/o/r",
		"setter": dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: "11111111-1111-1111-1111-111111111111",
			SeatGeneration: 1, DelayThresholdMinutes: threshold, DelayKey: delayKey},
	}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

// holdNoticeClear is a cleared payload ending setSeq.
func holdNoticeClear(setSeq int64, reason, actor, release string) map[string]any {
	p := map[string]any{"action": "clear", "reason": reason, "actor": actor, "clears_set_sequence": setSeq}
	if release != "" {
		p["release"] = release
	}
	return p
}

func holdNoticePhases(rows []*audit.Entry) map[string]int {
	out := map[string]int{}
	for _, e := range rows {
		var p dispatchHoldNoticePayload
		_ = json.Unmarshal(e.Payload, &p)
		out[p.Phase+"/"+p.Recipient]++
	}
	return out
}

// N1 + N4: every obligation (watch set, watch clear, renewal, and the three
// system releases: expired, until_merged_satisfied, superseded) yields one
// claim, one sent row and one schema-valid operator notice, with the sender
// role derived from the actual actor.
func TestHoldNotice_ObligationsYieldOneNoticeEach(t *testing.T) {
	f := newHoldNoticeFixture(t)
	now := f.clock()
	type want struct {
		act    string
		sender crewmessage.Role
	}
	cases := []struct {
		name  string
		seed  func(runID uuid.UUID)
		wants []want
	}{
		{"watch set and watch clear", func(id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, now, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			f.aud.seed(t, id, CategoryRunDispatchHoldCleared, now, "watch/o/r", holdNoticeClear(s.Sequence, "done", "watch/o/r", dispatchHoldReleaseManual))
		}, []want{{holdNoticeActSet, crewmessage.RoleWatch}, {holdNoticeActWatchClear, crewmessage.RoleWatch}}},
		{"renewal", func(id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, now, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			f.aud.seed(t, id, CategoryRunDispatchHoldRenewed, now, "watch/o/r", dispatchHoldRenewedPayload{RenewsSetSequence: s.Sequence, Reason: "more", ExpiresAt: now.Add(time.Hour), Actor: "watch/o/r"})
		}, []want{{holdNoticeActSet, crewmessage.RoleWatch}, {holdNoticeActRenew, crewmessage.RoleWatch}}},
		{"expired release", func(id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, now, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			f.aud.seed(t, id, CategoryRunDispatchHoldCleared, now, runDispatchHoldSystemActor, holdNoticeClear(s.Sequence, "expired", runDispatchHoldSystemActor, dispatchHoldReleaseExpired))
		}, []want{{holdNoticeActSet, crewmessage.RoleWatch}, {holdNoticeActReleaseExpired, crewmessage.RoleWatch}}},
		{"until_merged release (legacy unstamped token)", func(id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, now, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			f.aud.seed(t, id, CategoryRunDispatchHoldCleared, now, runDispatchHoldSystemActor, holdNoticeClear(s.Sequence, runDispatchHoldReasonUntilMerged, runDispatchHoldSystemActor, ""))
		}, []want{{holdNoticeActSet, crewmessage.RoleWatch}, {holdNoticeActReleaseUntilMerged, crewmessage.RoleWatch}}},
		{"first-officer superseded release", func(id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, now, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			s2 := f.aud.seed(t, id, CategoryRunDispatchHoldSet, now, "first_officer/run/"+uuid.NewString(), map[string]any{
				"action": "set", "reason": "fo", "actor": "first_officer/run/x", "supersedes_watch_set_sequence": s.Sequence,
				"setter": dispatchHoldSetter{Kind: dispatchHoldSetterOperator, Subject: "first_officer/run/x"}})
			f.aud.seed(t, id, CategoryRunDispatchHoldCleared, now, runDispatchHoldSystemActor, map[string]any{
				"action": "clear", "reason": "superseded", "actor": runDispatchHoldSystemActor, "clears_set_sequence": s.Sequence,
				"release": dispatchHoldReleaseSuperseded, "superseded_by_set_sequence": s2.Sequence})
		}, []want{{holdNoticeActSet, crewmessage.RoleWatch}, {holdNoticeActSupersede, crewmessage.RoleFirstOfficer},
			{holdNoticeActReleaseSuperseded, crewmessage.RoleWatch}}},
		{"human clear owes operator and watch", func(id uuid.UUID) {
			s := f.aud.seed(t, id, CategoryRunDispatchHoldSet, now, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			f.aud.seed(t, id, CategoryRunDispatchHoldCleared, now, "github:alice", holdNoticeClear(s.Sequence, "human says go", "github:alice", dispatchHoldReleaseManual))
		}, []want{{holdNoticeActSet, crewmessage.RoleWatch}, {holdNoticeActHumanClear, crewmessage.RoleCaptain}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := f.newRun()
			before := len(f.sender.all())
			c.seed(r.ID)
			if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
				t.Fatalf("deliverHoldNotices: %v", err)
			}
			sends := f.sender.all()[before:]
			var operator []holdNoticeSent
			for _, sd := range sends {
				if sd.msg.RecipientRole == crewmessage.RoleOperator {
					operator = append(operator, sd)
					if sd.msg.Anchor.RunID != r.ID.String() {
						t.Errorf("operator notice anchor = %+v, want run %s", sd.msg.Anchor, r.ID)
					}
				}
			}
			if len(operator) != len(c.wants) {
				t.Fatalf("operator notices = %d, want %d (%v)", len(operator), len(c.wants), sends)
			}
			for i, w := range c.wants {
				if !strings.Contains(operator[i].msg.Payload.Summary, w.act) || operator[i].msg.SenderRole != w.sender {
					t.Errorf("notice %d: summary %q sender %q; want act %q sender %q", i, operator[i].msg.Payload.Summary, operator[i].msg.SenderRole, w.act, w.sender)
				}
			}
			phases := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice))
			if phases["claimed/operator"] != len(c.wants) || phases["sent/operator"] != len(c.wants) {
				t.Errorf("notice rows = %v, want %d claimed and %d sent operator rows", phases, len(c.wants), len(c.wants))
			}
		})
	}
}

// N2 (#5714 condition Q3): the run-anchored operator notice carries the act
// REASON inline and NONE of the cross-run detail: evidence_paths, the
// until_merged target run id and PR number, and expires_at. Its evidence is
// exactly [{audit_entry: act sequence}, {run: held run}].
func TestHoldNotice_RunAnchoredContentCarriesNoCrossRunDetail(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	target := uuid.New()
	exp := time.Date(2031, 7, 9, 8, 7, 6, 0, time.UTC)
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("R-SET-REASON", "campaign:c", 60, map[string]any{
		"evidence_paths": []string{"p/SECRET.go"},
		"until_merged":   []untilMergedTarget{{RunID: target.String(), Ref: "#4242", PRNumber: 4242}},
		"expires_at":     exp,
	}))
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	sends := f.sender.all()
	if len(sends) != 1 {
		t.Fatalf("sends = %d, want 1", len(sends))
	}
	doc := sends[0].raw
	if !strings.Contains(doc, "R-SET-REASON") {
		t.Errorf("operator notice lacks the inline reason: %s", doc)
	}
	for _, leak := range []string{"SECRET.go", target.String(), "4242", "2031-07-09", exp.Format(time.RFC3339)} {
		if strings.Contains(doc, leak) {
			t.Errorf("run-anchored operator notice carries cross-run detail %q: %s", leak, doc)
		}
	}
	ev := sends[0].msg.Evidence
	if len(ev) != 2 || ev[0].Kind != crewmessage.EvidenceAuditEntry || ev[0].Ref != holdNoticeItoa(set.Sequence) ||
		ev[1].Kind != crewmessage.EvidenceRun || ev[1].Ref != r.ID.String() {
		t.Errorf("evidence = %+v, want exactly [{audit_entry %d} {run %s}]", ev, set.Sequence, r.ID)
	}
}

func holdNoticeItoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// N3: a human clear of a watch episode also notifies the watch on a
// REPOSITORY anchor in the run's account, naming the clearing subject.
func TestHoldNotice_HumanClearNotifiesWatch(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	s := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, f.clock(), "github:alice", holdNoticeClear(s.Sequence, "alice clears", "github:alice", dispatchHoldReleaseManual))
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	var watch []holdNoticeSent
	for _, sd := range f.sender.all() {
		if sd.msg.RecipientRole == crewmessage.RoleWatch {
			watch = append(watch, sd)
		}
	}
	if len(watch) != 1 {
		t.Fatalf("watch notices = %d, want 1", len(watch))
	}
	w := watch[0]
	if w.msg.Anchor.Repository != "o/r" || w.params.AccountID == nil || w.params.AccountID.String() != r.AccountID {
		t.Errorf("watch notice anchor %+v account %v; want repository o/r in account %s", w.msg.Anchor, w.params.AccountID, r.AccountID)
	}
	if !strings.Contains(w.msg.Payload.Detail, "github:alice") || w.params.Actor.Subject != "github:alice" || w.msg.SenderRole != crewmessage.RoleCaptain {
		t.Errorf("watch notice detail %q actor %+v sender %q; want the clearing subject and sender captain", w.msg.Payload.Detail, w.params.Actor, w.msg.SenderRole)
	}
}

// N4: the sender role and mailbox actor come from the actual actor.
func TestHoldNotice_SenderRoleFromActor(t *testing.T) {
	watchEp := watchHoldVocabEntry(t, 1, uuid.New(), time.Now(), watchHoldVocabWatchSet("campaign:c"))
	opEp := watchHoldVocabEntry(t, 2, uuid.New(), time.Now(), map[string]any{"action": "set", "actor": "github:op", "supersedes_watch_set_sequence": 1})
	for _, c := range []struct {
		actor string
		ep    *audit.Entry
		want  crewmessage.Role
	}{
		{"watch/o/r", watchEp, crewmessage.RoleWatch},
		{"github:alice", watchEp, crewmessage.RoleCaptain},
		{"first_officer/run/" + uuid.NewString(), watchEp, crewmessage.RoleFirstOfficer},
		{runDispatchHoldSystemActor, watchEp, crewmessage.RoleWatch},
		{runDispatchHoldSystemActor, opEp, crewmessage.RoleCaptain},
		{"operator-agent:x", opEp, crewmessage.RoleCaptain},
	} {
		if got := holdNoticeSenderRole(c.actor, c.ep); got != c.want {
			t.Errorf("holdNoticeSenderRole(%q) = %q, want %q", c.actor, got, c.want)
		}
	}
	if a := holdNoticeMailboxActor(runDispatchHoldSystemActor); a.Kind != audit.ActorSystem || a.Subject != runDispatchHoldSystemActor {
		t.Errorf("system mailbox actor = %+v", a)
	}
}

// N5: a delivered notice is never sent again; a ProjectionError counts as sent.
func TestHoldNotice_DeliveredOncePerAct(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.projection = true
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	for i := 0; i < 3; i++ {
		f.advance(10 * time.Minute)
		if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.sender.all()); n != 1 {
		t.Errorf("sends = %d, want 1", n)
	}
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["claimed/operator"] != 1 || p["sent/operator"] != 1 {
		t.Errorf("notice rows = %v, want one claim and one sent", p)
	}
}

// holdNoticeRowsOf decodes runID's notice rows.
func holdNoticeRowsOf(f *holdNoticeFixture, runID uuid.UUID) []dispatchHoldNoticePayload {
	var out []dispatchHoldNoticePayload
	for _, e := range f.aud.rows(runID, CategoryRunDispatchHoldNotice) {
		var p dispatchHoldNoticePayload
		_ = json.Unmarshal(e.Payload, &p)
		out = append(out, p)
	}
	return out
}

// (1) RecoversAfterMaxAttempts (#6184): the send fails 7 times with the clock
// at each retry_at, then heals. Every failed row is readable (attempt,
// error_class, retry_at = claim + noticeRetryBackoff(attempt)), no exhausted
// row is written, a pass inside a backoff spends nothing, and attempt 8
// sends without a restart. CF1 (an attempt-count clause in
// noticeClaimAdmits) refuses claim 6.
func TestHoldNotice_RecoversAfterMaxAttempts(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.fail = 7
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	pass := func() holdNoticeReport {
		t.Helper()
		rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	for attempt := 1; attempt <= 7; attempt++ {
		claimedAt := f.clock()
		rep := pass()
		want := claimedAt.Add(noticeRetryBackoff(attempt))
		if rep.Outstanding != 1 || !rep.NextDue.Equal(want) {
			t.Fatalf("attempt %d: report = %+v, want one outstanding due %v", attempt, rep, want)
		}
		f.advance(noticeRetryBackoff(attempt) - time.Second)
		pass() // inside the backoff: no claim
		if n := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice))["claimed/operator"]; n != attempt {
			t.Fatalf("1 s before attempt %d's backoff ends: claims = %d, want %d", attempt, n, attempt)
		}
		f.advance(time.Second)
	}
	rep := pass()
	if rep.Outstanding != 0 || len(f.sender.all()) != 1 {
		t.Fatalf("attempt 8: report = %+v, sends %d; want sent", rep, len(f.sender.all()))
	}
	var failed int
	for _, p := range holdNoticeRowsOf(f, r.ID) {
		switch p.Phase {
		case holdNoticePhaseExhausted, noticePhaseRefused:
			t.Errorf("a %s row was written: %+v", p.Phase, p)
		case holdNoticePhaseFailed:
			failed++
			if p.Attempt != failed || p.ErrorClass != holdNoticeErrorClassSend || p.RetryAt == nil {
				t.Errorf("failed row %d = %+v; want attempt %d, send_failed, retry_at", failed, p, failed)
			}
		case holdNoticePhaseSent:
			if p.Attempt != 8 {
				t.Errorf("sent row attempt = %d, want 8", p.Attempt)
			}
		}
	}
	if failed != 7 {
		t.Errorf("failed rows = %d, want 7", failed)
	}
}

// N7: a claim that loses to a competing claim (landed in the pre-claim
// window) sends nothing.
func TestHoldNotice_LostClaimSendsNothing(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	holdNoticeBeforeClaim = func(_ context.Context, runID uuid.UUID, act int64, rcpt string) {
		f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act, Act: holdNoticeActSet, Recipient: rcpt, Attempt: 1})
	}
	t.Cleanup(func() { holdNoticeBeforeClaim = nil })
	rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Errorf("a lost claim sent %d notices, want 0", n)
	}
	// NextDue is the competing claim's wakeAt (stamp + backoff(1)): its failed
	// outcome may land before its lease ends (#6184 D74 item iii).
	if rep.Outstanding != 1 || !rep.NextDue.Equal(f.clock().Add(noticeRetryBackoff(1))) {
		t.Errorf("report = %+v, want one outstanding due at the competing claim's wakeAt", rep)
	}
	_ = set
}

// Q4 recovery: a claim whose send committed but whose outcome row is missing
// (a crash) blocks re-sends during the lease, then is re-claimed and re-sent
// once: at-least-once, with exactly one duplicate.
func TestHoldNotice_SendCommittedOutcomeMissingRecoversAtLeastOnce(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	// The crashed attempt: a claim and a committed send, no outcome row.
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Act: holdNoticeActSet, Recipient: holdNoticeRecipientOperator, Attempt: 1})
	f.advance(time.Minute)
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Fatalf("sent %d inside the claim lease, want 0", n)
	}
	f.advance(holdNoticeClaimLease)
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 1 {
		t.Errorf("sends after the lease = %d, want exactly 1 re-send", n)
	}
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["claimed/operator"] != 2 || p["sent/operator"] != 1 {
		t.Errorf("notice rows = %v, want two claims and one sent", p)
	}
}

// Unavailable: no mailbox spends no attempt and claims nothing.
func TestHoldNotice_NoMailboxClaimsNothing(t *testing.T) {
	f := newHoldNoticeFixture(t)
	holdNoticeMailbox = func(*Server) holdNoticeSender { return nil }
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
	if !errors.Is(err, errHoldNoticeUnavailable) || rep.Outstanding != 1 {
		t.Errorf("deliverHoldNotices = %+v, %v; want errHoldNoticeUnavailable with one outstanding", rep, err)
	}
	if rows := f.aud.rows(r.ID, CategoryRunDispatchHoldNotice); len(rows) != 0 {
		t.Errorf("claimed %d rows with no mailbox, want 0", len(rows))
	}
	if holdNoticeMailboxFromConfig(f.s) != nil {
		t.Error("a nil CrewMailbox resolved to a non-nil sender")
	}
}

// A legacy (non-watch) episode owes nothing.
func TestHoldNotice_OperatorEpisodeOwesNothing(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	s := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "github:op", map[string]any{"action": "set", "reason": "r", "actor": "github:op"})
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, f.clock(), "github:op", holdNoticeClear(s.Sequence, "go", "github:op", ""))
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Errorf("operator episode sent %d notices, want 0", n)
	}
}

// holdNoticeEntry is a chain row BY CONSTRUCTION for the pure derivations.
func holdNoticeEntry(t *testing.T, seq int64, category, actorSubject string, payload any) *audit.Entry {
	t.Helper()
	e := watchHoldVocabEntry(t, seq, uuid.New(), time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), payload)
	e.Category = category
	if actorSubject != "" {
		e.ActorSubject = &actorSubject
	}
	return e
}

// Derivation edges: nil rows, malformed and foreign renewals, a legacy
// (unstamped) clear and a clear of a non-watch episode owe nothing; a renewal
// whose payload names no actor takes the row's actor_subject.
func TestHoldNotice_ObligationDerivationEdges(t *testing.T) {
	watch := holdNoticeEntry(t, 1, CategoryRunDispatchHoldSet, "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	op := holdNoticeEntry(t, 2, CategoryRunDispatchHoldSet, "github:op", map[string]any{"action": "set", "reason": "r", "actor": "github:op"})
	clears := []*audit.Entry{
		holdNoticeEntry(t, 3, CategoryRunDispatchHoldCleared, "github:op", map[string]any{"action": "clear", "reason": "legacy", "actor": "github:op"}),
		holdNoticeEntry(t, 4, CategoryRunDispatchHoldCleared, "github:op", holdNoticeClear(op.Sequence, "go", "github:op", "")),
	}
	renewals := []*audit.Entry{
		holdNoticeEntry(t, 5, CategoryRunDispatchHoldRenewed, "watch/o/r", map[string]any{"reason": "names no set"}),
		holdNoticeEntry(t, 6, CategoryRunDispatchHoldRenewed, "github:op", dispatchHoldRenewedPayload{RenewsSetSequence: op.Sequence, Reason: "op"}),
		holdNoticeEntry(t, 7, CategoryRunDispatchHoldRenewed, "watch/o/r", dispatchHoldRenewedPayload{RenewsSetSequence: watch.Sequence, Reason: "more"}),
	}
	got := holdNoticeObligations([]*audit.Entry{nil, watch, op}, clears, renewals)
	if len(got) != 2 || got[0].ActSequence != 1 || got[0].Act != holdNoticeActSet ||
		got[1].ActSequence != 7 || got[1].Act != holdNoticeActRenew || got[1].ActorSubject != "watch/o/r" {
		t.Fatalf("obligations = %+v, want the watch set and its renewal (actor from actor_subject) only", got)
	}
	if a := holdNoticeActor(holdNoticeEntry(t, 8, CategoryRunDispatchHoldCleared, "github:bob", map[string]any{"action": "clear"})); a != "github:bob" {
		t.Errorf("holdNoticeActor with no payload actor = %q, want the row's actor_subject", a)
	}
	rep := holdNoticeReport{Deliveries: []holdNoticeDelivery{
		{ActSequence: 1, Recipient: holdNoticeRecipientWatch, Phase: holdNoticePhaseSent, CrewSequence: 9},
		{ActSequence: 1, Recipient: holdNoticeRecipientOperator, Phase: holdNoticePhaseSent, CrewSequence: 7},
		{ActSequence: 2, Recipient: holdNoticeRecipientOperator, Phase: holdNoticePhaseFailed},
	}}
	if seq, ok := rep.holdNoticeOperatorSequence(1); !ok || seq != 7 {
		t.Errorf("operator sequence of act 1 = %d, %v; want 7", seq, ok)
	}
	if _, ok := rep.holdNoticeOperatorSequence(2); ok {
		t.Error("a failed delivery reported an operator sequence")
	}
}

// A configured crew mailbox resolves to a non-nil sender.
func TestHoldNotice_MailboxFromConfig(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.s.cfg.CrewMailbox = &crewmessage.Mailbox{}
	if holdNoticeMailboxFromConfig(f.s) == nil {
		t.Error("a configured CrewMailbox resolved to a nil sender")
	}
}

// Every chain read failure fails the pass: nothing is claimed or sent, and an
// unreadable held run leaves the obligation outstanding and due now.
func TestHoldNotice_ReadFailuresSendNothing(t *testing.T) {
	for _, c := range []struct {
		name     string
		listFail func(string, int) bool
		noRuns   bool
		wantErr  bool
		outstand int
	}{
		{"set read", holdFaultOn(CategoryRunDispatchHoldSet), false, true, 0},
		{"cleared read", holdFaultOn(CategoryRunDispatchHoldCleared), false, true, 0},
		{"renewed read", holdFaultOn(CategoryRunDispatchHoldRenewed), false, true, 0},
		{"notice read", holdFaultOnCall(CategoryRunDispatchHoldNotice, 1), false, true, 0},
		{"per-obligation notice read", holdFaultOnCall(CategoryRunDispatchHoldNotice, 2), false, false, 1},
		{"no run repository", nil, true, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			r := f.newRun()
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			f.fault(c.listFail, nil)
			if c.noRuns {
				f.s.cfg.RunRepo = nil
			}
			rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
			if (err != nil) != c.wantErr || rep.Outstanding != c.outstand {
				t.Fatalf("deliverHoldNotices = %+v, %v; want error %v and %d outstanding", rep, err, c.wantErr, c.outstand)
			}
			if c.outstand > 0 && !rep.NextDue.Equal(f.clock()) {
				t.Errorf("next due = %v, want now", rep.NextDue)
			}
			if n := len(f.sender.all()); n != 0 {
				t.Errorf("sent %d notices, want 0", n)
			}
			if rows := f.aud.rows(r.ID, CategoryRunDispatchHoldNotice); len(rows) != 0 {
				t.Errorf("wrote %d notice rows, want 0", len(rows))
			}
		})
	}
	t.Run("no audit repository", func(t *testing.T) {
		f := newHoldNoticeFixture(t)
		f.s.cfg.AuditRepo = nil
		if _, err := f.s.deliverHoldNotices(context.Background(), uuid.New()); !errors.Is(err, errHoldNoticeUnavailable) {
			t.Errorf("err = %v, want errHoldNoticeUnavailable", err)
		}
	})
}

// Five spent claims with failed outcomes and no exhausted row stay OWED
// (#6184: no attempt bound): the next pass claims attempt 6 and sends.
func TestHoldNotice_SpentClaimsStayOwed(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	for i := 1; i <= 5; i++ {
		c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: i})
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator,
				Attempt: i, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	}
	rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
	if err != nil || rep.Outstanding != 0 || len(f.sender.all()) != 1 {
		t.Fatalf("deliverHoldNotices = %+v, %v, sends %d; want attempt 6 sent", rep, err, len(f.sender.all()))
	}
	if got := claimAttempts(t, f, r.ID); len(got) != 6 || got[5] != 6 {
		t.Errorf("claim attempts = %v, want 1..6", got)
	}
}

// holdNoticeSeedLegacy seeds, BY CONSTRUCTION, a pre-#6184 obligation: 5
// claims and 5 failed outcomes of class, then one exhausted row, then pairs
// later claim/failure pairs (send_failed, retry_at in the past) as a
// reopened obligation accrues.
func holdNoticeSeedLegacy(t *testing.T, f *holdNoticeFixture, runID uuid.UUID, act int64, class string, pairs int) {
	t.Helper()
	at := f.clock().Add(-48 * time.Hour)
	seed := func(p dispatchHoldNoticePayload) *audit.Entry {
		p.ActSequence, p.Recipient = act, holdNoticeRecipientOperator
		return f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, at, runDispatchHoldSystemActor, p)
	}
	for i := 1; i <= 5; i++ {
		c := seed(dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, Attempt: i})
		seed(dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, Attempt: i, ClaimSequence: c.Sequence, ErrorClass: class})
	}
	seed(dispatchHoldNoticePayload{Phase: holdNoticePhaseExhausted, Attempt: 5})
	past := f.clock().Add(-time.Minute)
	for i := 6; i < 6+pairs; i++ {
		c := seed(dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, Attempt: i})
		seed(dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, Attempt: i, ClaimSequence: c.Sequence,
			ErrorClass: holdNoticeErrorClassSend, RetryAt: &past})
	}
}

// (8) LegacyExhaustedReopens (D60 Q2, approval condition C2): a pre-#6184
// exhausted obligation folds OWED unless its last failed outcome is
// message_invalid. send_failed is delivered once due; message_invalid is
// refused with nothing sent; a TERMINAL held run is notified as today (no
// terminal-recipient refusal), including after more than 16 later claim /
// failure pairs push the exhausted row out of the 32-row read window. The
// stamped path (noticeStampAudit, the bounded obligation read) decides the
// window case. CF5 (legacy always refused) and the C2 counterfactuals
// (restore a terminal-recipient refusal; make the fold depend on the
// exhausted row being inside the window) each go RED here.
func TestHoldNotice_LegacyExhaustedReopens(t *testing.T) {
	for _, c := range []struct {
		name     string
		class    string
		pairs    int
		terminal bool
		wantSent bool
	}{
		{"send_failed delivered", holdNoticeErrorClassSend, 0, false, true},
		{"message_invalid refused", holdNoticeErrorClassInvalid, 0, false, false},
		{"terminal held run delivered", holdNoticeErrorClassSend, 0, true, true},
		{"terminal held run, exhausted row outside the window", holdNoticeErrorClassSend, 17, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			a := useNoticeStampAudit(f)
			r := f.newRun()
			if c.terminal {
				f.rr.mu.Lock()
				r.State = run.StateSucceeded
				f.rr.mu.Unlock()
			}
			set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-49*time.Hour), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
			holdNoticeSeedLegacy(t, f, r.ID, set.Sequence, c.class, c.pairs)
			if c.pairs > 0 {
				q := holdNoticeQuery(r.ID, holdNoticeObligation{ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator})
				q.PinPhases = nil // the bare window, without the pinned rows
				rows, err := f.s.noticeRows(context.Background(), q)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range rows {
					var p dispatchHoldNoticePayload
					_ = json.Unmarshal(e.Payload, &p)
					if p.Phase == holdNoticePhaseExhausted {
						t.Fatal("fixture: the exhausted row is inside the 32-row window")
					}
				}
			}
			rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(f.sender.all()); (got == 1) != c.wantSent || got > 1 {
				t.Fatalf("sends = %d, want sent %v (report %+v)", got, c.wantSent, rep)
			}
			wantPhase := holdNoticePhaseSent
			if !c.wantSent {
				wantPhase = noticePhaseRefused
			}
			if len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != wantPhase || rep.Outstanding != 0 {
				t.Errorf("report = %+v, want one %s delivery", rep, wantPhase)
			}
			if c.wantSent {
				if got := claimAttempts(t, f, r.ID); got[len(got)-1] != 6+c.pairs {
					t.Errorf("reopened claim attempt = %d, want %d", got[len(got)-1], 6+c.pairs)
				}
				if a.stamped != 1 {
					t.Errorf("stamped claims = %d, want 1 (the stamped path)", a.stamped)
				}
			}
		})
	}
}

// C2 window independence (D74 item i), hold engine: for each c2Histories
// history the sweep's discovery (holdNoticeCandidates: the full notice read)
// and deliverHoldNotice's bounded pre-read and locked read (the stamped path,
// noticeStampAudit's ObligationReader) fold the same. (a) and (b) are refused
// by both with no claim and no send; (c) is owed and sent. Counterfactual:
// drop the pin (holdNoticeQuery PinPhases nil) -> the delivery claims and
// sends (a) and (b): RED.
func TestHoldNotice_C2BoundedReadAgreesWithDiscovery(t *testing.T) {
	for _, h := range c2Histories {
		t.Run(h.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			useNoticeStampAudit(f)
			r := f.newRun()
			old := f.clock().Add(-49 * time.Hour)
			set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, old, "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
			c2Payloads(h.rows, func(p map[string]any) int64 {
				p["act_sequence"], p["recipient"] = set.Sequence, holdNoticeRecipientOperator
				return f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, old.Add(time.Hour), runDispatchHoldSystemActor, p).Sequence
			})
			v, err := f.s.holdNoticeCandidates(context.Background(), r.ID)
			if err != nil {
				t.Fatal(err)
			}
			discoveryRefused := len(v.deliveries) == 1 && v.deliveries[0].Phase == noticePhaseRefused
			if discoveryRefused != h.refused || len(v.deliveries)+len(v.open) != 1 {
				t.Fatalf("discovery: deliveries %+v open %d, want refused %v", v.deliveries, len(v.open), h.refused)
			}
			ob := holdNoticeObligations([]*audit.Entry{set}, nil, nil)[0]
			claims := len(claimRows(f, r.ID))
			d := f.s.deliverHoldNotice(context.Background(), f.sender, r, ob)
			want, wantSends := holdNoticePhaseSent, 1
			if h.refused {
				want, wantSends = noticePhaseRefused, 0
			}
			if d.Phase != want || len(f.sender.all()) != wantSends {
				t.Fatalf("delivery: %+v sends = %d, want %s with %d sends (discovery's fold)", d, len(f.sender.all()), want, wantSends)
			}
			if h.refused && len(claimRows(f, r.ID)) != claims {
				t.Fatalf("delivery claimed a refused obligation")
			}
		})
	}
}

// A claim lost to an obligation that settled in the pre-claim window reports
// the settled phase; one lost to a newer attempt (no lease) is due now.
func TestHoldNotice_LostClaimReportsSettledPhase(t *testing.T) {
	for _, c := range []struct {
		name      string
		seed      func(f *holdNoticeFixture, runID uuid.UUID, act int64)
		wantPhase string
		wantSeq   int64
	}{
		{"sent", func(f *holdNoticeFixture, runID uuid.UUID, act int64) {
			f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseSent, ActSequence: act, Recipient: holdNoticeRecipientOperator, CrewSequence: 77})
		}, holdNoticePhaseSent, 77},
		{"refused", func(f *holdNoticeFixture, runID uuid.UUID, act int64) {
			f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: noticePhaseRefused, ActSequence: act, Recipient: holdNoticeRecipientOperator, ErrorClass: holdNoticeErrorClassInvalid})
		}, noticePhaseRefused, 0},
		// The newer attempt failed a full backoff ago: the fallback compare
		// loses the claim (locked claims+1 != attempt); due now.
		{"newer settled attempt", func(f *holdNoticeFixture, runID uuid.UUID, act int64) {
			at := f.clock().Add(-holdNoticeRetryBackoff(1))
			cl := f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, at, runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act, Recipient: holdNoticeRecipientOperator, Attempt: 1})
			f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, at, runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Recipient: holdNoticeRecipientOperator, ClaimSequence: cl.Sequence})
		}, "lost", 0},
		// The newer attempt failed just now (#5714 concern 0a59b183): failed,
		// due at its backoff's end.
		{"newer attempt inside its backoff", func(f *holdNoticeFixture, runID uuid.UUID, act int64) {
			cl := f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act, Recipient: holdNoticeRecipientOperator, Attempt: 1})
			f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Recipient: holdNoticeRecipientOperator, ClaimSequence: cl.Sequence})
		}, holdNoticePhaseFailed, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHoldNoticeFixture(t)
			r := f.newRun()
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
			holdNoticeBeforeClaim = func(_ context.Context, runID uuid.UUID, act int64, _ string) { c.seed(f, runID, act) }
			t.Cleanup(func() { holdNoticeBeforeClaim = nil })
			rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
			if err != nil || len(rep.Deliveries) != 1 {
				t.Fatalf("deliverHoldNotices = %+v, %v", rep, err)
			}
			if d := rep.Deliveries[0]; d.Phase != c.wantPhase || d.CrewSequence != c.wantSeq {
				t.Errorf("delivery = %+v, want phase %q crew sequence %d", d, c.wantPhase, c.wantSeq)
			}
			if c.wantPhase == "lost" && !rep.NextDue.Equal(f.clock()) {
				t.Errorf("next due = %v, want now", rep.NextDue)
			}
			if want := f.clock().Add(holdNoticeRetryBackoff(1)); c.wantPhase == holdNoticePhaseFailed && !rep.NextDue.Equal(want) {
				t.Errorf("next due = %v, want the backoff's end %v", rep.NextDue, want)
			}
			if n := len(f.sender.all()); n != 0 {
				t.Errorf("a lost claim sent %d, want 0", n)
			}
		})
	}
}

// A failed claim append sends nothing; a failed outcome append leaves the
// send standing and the claim's lease deciding the retry.
func TestHoldNotice_AppendFailures(t *testing.T) {
	t.Run("claim", func(t *testing.T) {
		f := newHoldNoticeFixture(t)
		r := f.newRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
		f.fault(nil, func(int) bool { return true })
		rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
		if err != nil || rep.Outstanding != 1 || !rep.NextDue.Equal(f.clock()) || len(f.sender.all()) != 0 {
			t.Errorf("deliverHoldNotices = %+v, %v, sends %d; want one outstanding due now and nothing sent", rep, err, len(f.sender.all()))
		}
	})
	t.Run("outcome", func(t *testing.T) {
		f := newHoldNoticeFixture(t)
		r := f.newRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
		f.fault(nil, func(n int) bool { return n == 2 })
		rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
		if err != nil || rep.Outstanding != 1 || rep.Deliveries[0].Phase != holdNoticePhaseClaimed ||
			!rep.NextDue.Equal(f.clock().Add(noticeRetryBackoff(1))) {
			t.Errorf("deliverHoldNotices = %+v, %v; want claimed, due at its wakeAt (stamp + backoff, D74 item iii)", rep, err)
		}
		if n := len(f.sender.all()); n != 1 {
			t.Errorf("sends = %d, want the one send standing", n)
		}
	})
}

// (2) InvalidRefusedTerminal: a mailbox parse or schema refusal is recorded
// as ONE refused row (message_invalid, the obligation's dedupe_key) with one
// ERROR line, and the obligation is never claimed again. CF6
// (noticeErrorTerminal false) writes a failed row instead.
func TestHoldNotice_InvalidRefusedTerminal(t *testing.T) {
	for _, sendErr := range []error{&crewmessage.ParseError{Msg: "bad"}, &crewmessage.SchemaError{Path: "/x", Message: "bad"}} {
		f := newHoldNoticeFixture(t)
		var buf bytes.Buffer
		f.s.cfg.Logger = slog.New(slog.NewTextHandler(&buf, nil))
		f.sender.sendErr = sendErr
		r := f.newRun()
		set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
		rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
		if err != nil || rep.Outstanding != 0 || len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != noticePhaseRefused {
			t.Fatalf("%T: deliverHoldNotices = %+v, %v; want one refused delivery", sendErr, rep, err)
		}
		key := holdNoticeKey(r.ID, set.Sequence, holdNoticeRecipientOperator)
		var refused []dispatchHoldNoticePayload
		for _, p := range holdNoticeRowsOf(f, r.ID) {
			if p.Phase == holdNoticePhaseFailed {
				t.Errorf("%T: a failed row was written: %+v", sendErr, p)
			}
			if p.Phase == noticePhaseRefused {
				refused = append(refused, p)
			}
		}
		if len(refused) != 1 || refused[0].ErrorClass != holdNoticeErrorClassInvalid || refused[0].DedupeKey != key {
			t.Errorf("%T: refused rows = %+v, want one message_invalid row keyed %s", sendErr, refused, key)
		}
		if n := strings.Count(buf.String(), "level=ERROR"); n != 1 || !strings.Contains(buf.String(), "dedupe_key="+key) {
			t.Errorf("%T: ERROR lines = %d, log %q; want one naming the key", sendErr, n, buf.String())
		}
		f.advance(24 * time.Hour)
		if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
			t.Fatal(err)
		}
		if got := claimAttempts(t, f, r.ID); len(got) != 1 {
			t.Errorf("%T: claims after the refusal = %v, want the one claim", sendErr, got)
		}
	}
}

// The detached delivery sends on its own goroutine and logs a failure.
func TestHoldNotice_DetachedDelivery(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	f.s.deliverHoldNoticesDetached(context.Background(), r.ID)
	f.s.waitHoldNotices()
	if n := len(f.sender.all()); n != 1 {
		t.Fatalf("detached sends = %d, want 1", n)
	}
	f.s.cfg.AuditRepo = nil
	f.s.deliverHoldNoticesDetached(context.Background(), r.ID)
	f.s.waitHoldNotices()
	if n := len(f.sender.all()); n != 1 {
		t.Errorf("a failed detached pass sent: %d, want still 1", n)
	}
}

// #5714 concern 0a59b183: the walk's owed rule (retryHoldNoticesIfOwed)
// honours a failed attempt's retry backoff as a deadline. Inside it the walk
// starts no delivery (only its own owed-check read touches the notice rows);
// at its end the walk's delivery spends exactly the next attempt.
func TestHoldNotice_WalkRetryWaitsForTheBackoff(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.fail = 1
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	claims := func() int {
		return holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice))["claimed/operator"]
	}
	if n := claims(); n != 1 {
		t.Fatalf("claims after the failed attempt = %d, want 1", n)
	}
	h := f.fault(nil, nil)
	f.advance(holdNoticeRetryBackoff(1) - time.Second)
	f.s.retryHoldNoticesIfOwed(context.Background(), r.ID)
	f.s.waitHoldNotices()
	if n := h.listCalls[CategoryRunDispatchHoldNotice]; n != 1 || claims() != 1 {
		t.Fatalf("walk inside the backoff: notice reads = %d, claims = %d; want only the owed check's read and no new attempt", n, claims())
	}
	f.advance(time.Second)
	f.s.retryHoldNoticesIfOwed(context.Background(), r.ID)
	f.s.waitHoldNotices()
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["claimed/operator"] != 2 || p["sent/operator"] != 1 {
		t.Fatalf("walk at the backoff's end: notice rows = %v, want the second attempt sent", p)
	}
}

// #5714 concern 0a59b183, the claim guard's own backoff case, ISOLATED:
// claim 1 is in flight past its lease and backoff (the pre-read admits), and
// its FAILED outcome, carrying a durable retry_at still ahead, lands in the
// pre-claim window. The guard must refuse claim 2: nothing is sent and the
// obligation is reported failed, due at that retry_at.
func TestHoldNotice_GuardHonoursBackoffOfLateFailedOutcome(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	claim1 := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1})
	f.advance(3 * time.Minute) // past the 2-minute lease and the 30 s backoff
	retryAt := f.clock().Add(time.Minute)
	holdNoticeBeforeClaim = func(_ context.Context, runID uuid.UUID, act int64, rcpt string) {
		f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Recipient: rcpt,
				Attempt: 1, ClaimSequence: claim1.Sequence, ErrorClass: holdNoticeErrorClassSend, RetryAt: &retryAt})
	}
	t.Cleanup(func() { holdNoticeBeforeClaim = nil })
	rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Fatalf("sent %d inside claim 1's durable backoff, want 0", n)
	}
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["claimed/operator"] != 1 {
		t.Fatalf("notice rows = %v, want claim 2 refused (1 claim)", p)
	}
	if len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != holdNoticePhaseFailed || !rep.NextDue.Equal(retryAt) {
		t.Fatalf("report = %+v, want failed, due %v", rep, retryAt)
	}
}

// holdNoticeKeyLine is the dedupe_key of a sent document's detail: its LAST
// line, the one the server appends (noticeDetailWithKey), like the watch
// helpers (docKey). A setter-supplied reason may itself carry a
// "dedupe_key: ..." line; only the last line is the server's.
func holdNoticeKeyLine(t *testing.T, m *crewmessage.Message) string {
	t.Helper()
	i := strings.LastIndex(m.Payload.Detail, "\ndedupe_key: ")
	if i < 0 {
		t.Fatalf("no dedupe_key line in %q", m.Payload.Detail)
	}
	k := m.Payload.Detail[i+len("\ndedupe_key: "):]
	if strings.Contains(k, "\n") {
		t.Fatalf("the dedupe_key line is not the detail's last line: %q", m.Payload.Detail)
	}
	return k
}

// D74 item vii: a hold reason carrying a forged "dedupe_key: <other key>"
// line does not change the parsed key: holdNoticeKeyLine reads the LAST line,
// the server-appended one. Counterfactual: first-line parsing (the first
// "dedupe_key: " line wins) -> the forged key: RED.
func TestHoldNotice_KeyLineIgnoresForgedReasonLine(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	forged := holdNoticeKey(uuid.New(), 99, holdNoticeRecipientWatch)
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r",
		holdNoticeWatchSet("blocked\ndedupe_key: "+forged, "", 0, nil))
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	sent := f.sender.all()
	if len(sent) != 1 || !strings.Contains(sent[0].msg.Payload.Detail, "dedupe_key: "+forged) {
		t.Fatalf("fixture: want one notice whose reason carries the forged line, got %d", len(sent))
	}
	want := holdNoticeKey(r.ID, set.Sequence, holdNoticeRecipientOperator)
	if got := holdNoticeKeyLine(t, sent[0].msg); got != want {
		t.Fatalf("parsed key = %q, want the server-appended %q", got, want)
	}
}

// (3) LeaseCoversSendAfterLockWait: noticeClaimLockedHook advances the clock
// 100 s inside the guard, so the claim's remaining send window
// (stamp + lease - margin - now = -10 s) is below noticeMinSendWindow. The
// claimant writes one failed lease_short row with retry_at and sends
// nothing; a second caller at stamp + lease + 1 s claims and sends: at most
// one sender is ever in flight. CF3 (budget from the commit-time now instead
// of the stamp) sends from the first claim.
func TestHoldNotice_LeaseCoversSendAfterLockWait(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	stamp := f.clock()
	once := false
	setNoticeLockedHook(t, func(context.Context, string) {
		if !once {
			once = true
			f.advance(100 * time.Second)
		}
	})
	rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Fatalf("the lease-short claimant sent %d, want 0", n)
	}
	rows := holdNoticeRowsOf(f, r.ID)
	if len(rows) != 2 || rows[1].Phase != holdNoticePhaseFailed || rows[1].ErrorClass != noticeErrorClassLeaseShort ||
		rows[1].RetryAt == nil || !rows[1].RetryAt.Equal(stamp.Add(noticeRetryBackoff(1))) {
		t.Fatalf("rows = %+v, want a claim and one lease_short failed row with retry_at stamp+30s", rows)
	}
	if d := rep.Deliveries[0]; !d.LeaseShort || !d.Won {
		t.Errorf("delivery = %+v, want a won lease_short claim", d)
	}
	f.advance(holdNoticeClaimLease - 100*time.Second + time.Second) // stamp + lease + 1 s
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 1 {
		t.Errorf("second caller sends = %d, want 1", n)
	}
	_ = set
}

// holdNoticeDeadlineSender records its send context's deadline.
type holdNoticeDeadlineSender struct {
	deadline time.Time
	ok       bool
}

func (d *holdNoticeDeadlineSender) Send(ctx context.Context, _ crewmessage.SendParams) (*crewmessage.Row, error) {
	d.deadline, d.ok = ctx.Deadline()
	return &crewmessage.Row{SentSequence: 1}, nil
}

// (5) LeaseDeadlineEvidence (D67 5): the hook advances the fake clock 70 s in
// the guard. The send context's deadline is real now + (stamp + lease -
// margin - fake now) = 20 s +- 1 s. A missing deadline (ok=false) or the
// commit-time window (90 s, CF3) goes RED.
func TestHoldNotice_LeaseDeadlineEvidence(t *testing.T) {
	f := newHoldNoticeFixture(t)
	ds := &holdNoticeDeadlineSender{}
	holdNoticeMailbox = func(*Server) holdNoticeSender { return ds }
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	setNoticeLockedHook(t, func(context.Context, string) { f.advance(70 * time.Second) })
	before := time.Now()
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if !ds.ok {
		t.Fatal("the send context has no deadline")
	}
	if got := ds.deadline.Sub(before); got < 19*time.Second || got > 21*time.Second {
		t.Errorf("send deadline = now + %v, want 20 s +- 1 s", got)
	}
}

// (4) StuckOutcomeAppendCapped: every outcome append fails; a pass runs
// every fake minute for 180 minutes. Claims land at 0, 2, 4, 6, 10, 18, 34,
// 64, 94, 124 and 154 minutes: the gaps are max(lease, backoff(n)), reaching
// the 30 m cap at attempt 7. Sends never exceed claims. CF4 (an outcome-less
// retryAt of stamp + lease) keeps the gaps at 2 minutes.
func TestHoldNotice_StuckOutcomeAppendCapped(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	h := f.fault(nil, func(n int) bool { return n%2 == 0 }) // claim appends odd, outcome appends even
	t0 := f.clock()
	for m := 0; m <= 180; m++ {
		if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
			t.Fatal(err)
		}
		f.advance(time.Minute)
	}
	var at []int
	for _, e := range f.aud.rows(r.ID, CategoryRunDispatchHoldNotice) {
		at = append(at, int(e.Timestamp.Sub(t0)/time.Minute))
	}
	want := []int{0, 2, 4, 6, 10, 18, 34, 64, 94, 124, 154}
	if fmt.Sprint(at) != fmt.Sprint(want) {
		t.Errorf("claims at minutes %v, want %v", at, want)
	}
	if s, c := len(f.sender.all()), len(at); s > c {
		t.Errorf("sends %d > claims %d", s, c)
	}
	_ = h
}

// (6) AttemptsMonotonicUnderInterleaving (D67 3), on the STAMPED path
// (noticeStampAudit, approval condition C6): attempt 1 failed long ago; in
// the BeforeClaim hook another caller claims attempt 2 and fails, and the
// clock passes its retry_at; then the first caller claims. The persisted
// attempts are 1, 2, 3 with retry_at = stamp2 + backoff(2), then stamp3 +
// backoff(3). CF10 (the stamp persists the pre-read attempt) persists 2 twice.
func TestHoldNotice_AttemptsMonotonicUnderInterleaving(t *testing.T) {
	f := newHoldNoticeFixture(t)
	useNoticeStampAudit(f)
	f.sender.fail = 2
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock().Add(-time.Hour), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	c1 := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: 1})
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock().Add(-time.Hour), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator,
			Attempt: 1, ClaimSequence: c1.Sequence, ErrorClass: holdNoticeErrorClassSend})
	var stamp2 time.Time
	inner := false
	holdNoticeBeforeClaim = func(ctx context.Context, runID uuid.UUID, _ int64, _ string) {
		if inner {
			return
		}
		inner = true
		stamp2 = f.clock()
		if _, err := f.s.deliverHoldNotices(ctx, runID); err != nil {
			t.Error(err)
		}
		f.advance(noticeRetryBackoff(2))
	}
	t.Cleanup(func() { holdNoticeBeforeClaim = nil })
	stamp3 := f.clock().Add(noticeRetryBackoff(2))
	if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if got := claimAttempts(t, f, r.ID); fmt.Sprint(got) != "[1 2 3]" {
		t.Fatalf("claim attempts = %v, want [1 2 3]", got)
	}
	var retries []time.Time
	for _, p := range holdNoticeRowsOf(f, r.ID) {
		if p.Phase == holdNoticePhaseFailed && p.RetryAt != nil {
			retries = append(retries, *p.RetryAt)
		}
	}
	if len(retries) != 2 || !retries[0].Equal(stamp2.Add(noticeRetryBackoff(2))) || !retries[1].Equal(stamp3.Add(noticeRetryBackoff(3))) {
		t.Errorf("retry_at = %v, want [%v %v]", retries, stamp2.Add(noticeRetryBackoff(2)), stamp3.Add(noticeRetryBackoff(3)))
	}
}

// (7) DedupeKeyEveryRow (D67 9): the claimed, failed, lease_short and sent
// rows of one obligation carry one key, equal to the sent document's key
// line (InvalidRefusedTerminal covers the refused row). CF9 (a key that
// includes the attempt) goes RED.
func TestHoldNotice_DedupeKeyEveryRow(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.fail = 1
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "", 0, nil))
	pass := func() {
		t.Helper()
		if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
			t.Fatal(err)
		}
	}
	pass() // failed
	f.advance(noticeRetryBackoff(1))
	short := true
	setNoticeLockedHook(t, func(context.Context, string) {
		if short {
			short = false
			f.advance(100 * time.Second)
		}
	})
	pass() // lease_short
	f.advance(noticeRetryBackoff(2))
	pass() // sent
	sent := f.sender.all()
	if len(sent) != 1 {
		t.Fatalf("sends = %d, want 1", len(sent))
	}
	line := holdNoticeKeyLine(t, sent[0].msg)
	phases := map[string]int{}
	for _, p := range holdNoticeRowsOf(f, r.ID) {
		phases[p.Phase+"/"+p.ErrorClass]++
		if p.DedupeKey != line {
			t.Errorf("%s row key = %q, want the document's %q", p.Phase, p.DedupeKey, line)
		}
	}
	if phases["claimed/"] != 3 || phases["failed/send_failed"] != 1 || phases["failed/lease_short"] != 1 || phases["sent/"] != 1 {
		t.Errorf("rows = %v, want 3 claims, send_failed, lease_short and sent", phases)
	}
}
