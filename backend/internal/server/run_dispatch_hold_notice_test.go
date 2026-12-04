package server

import (
	"context"
	"encoding/json"
	"errors"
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
	t.Cleanup(func() { holdNoticeMailbox = prev })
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

// N6 + Q4: five failed attempts, then no sixth claim; the obligation is
// recorded exhausted (the surfaced state) exactly once.
//
// The attempts are SPACED (#5714 concern 0a59b183): five immediate passes at
// one frozen instant spend exactly ONE attempt; a pass one second before a
// failed attempt's backoff (30 s, 1 m, 2 m, 4 m) ends spends none; a pass at
// its end spends exactly the next, and a second pass at that instant none.
func TestHoldNotice_AttemptsBoundedAndExhaustionSurfaced(t *testing.T) {
	f := newHoldNoticeFixture(t)
	f.sender.fail = 100
	r := f.newRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	pass := func() holdNoticeReport {
		t.Helper()
		rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	claims := func() int {
		return holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice))["claimed/operator"]
	}
	h := f.fault(nil, nil)
	// claimed is the report of the pass that spent an attempt; again, of a
	// further pass at the same instant. Both name the backoff's end.
	claimed := pass()
	appends := h.appendCalls
	var again holdNoticeReport
	for i := 0; i < 4; i++ {
		again = pass()
	}
	if n := claims(); n != 1 {
		t.Fatalf("five immediate passes at one instant spent %d attempts, want exactly 1", n)
	}
	// The pre-claim backoff check: a pass inside the backoff does not even
	// attempt the guarded claim append.
	if n := h.appendCalls - appends; n != 0 {
		t.Fatalf("passes inside the backoff attempted %d guarded appends, want 0", n)
	}
	for attempt := 1; attempt < holdNoticeMaxAttempts; attempt++ {
		backoff := holdNoticeRetryBackoff(attempt)
		want := f.clock().Add(backoff)
		for name, rep := range map[string]holdNoticeReport{"the failing pass": claimed, "a later pass": again} {
			if rep.Outstanding != 1 || !rep.NextDue.Equal(want) {
				t.Fatalf("after attempt %d, %s: report = %+v, want one outstanding due at %v (+%v)", attempt, name, rep, want, backoff)
			}
		}
		f.advance(backoff - time.Second)
		pass()
		if n := claims(); n != attempt {
			t.Fatalf("1 s before attempt %d's backoff ends: claims = %d, want %d", attempt, n, attempt)
		}
		f.advance(time.Second)
		claimed = pass()
		again = pass()
		if n := claims(); n != attempt+1 {
			t.Fatalf("at attempt %d's backoff end, two passes: claims = %d, want exactly %d", attempt, n, attempt+1)
		}
	}
	rep := again
	p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice))
	if p["claimed/operator"] != holdNoticeMaxAttempts || p["failed/operator"] != holdNoticeMaxAttempts || p["exhausted/operator"] != 1 {
		t.Errorf("notice rows = %v, want %d claims, %d failed and one exhausted", p, holdNoticeMaxAttempts, holdNoticeMaxAttempts)
	}
	if rep.Outstanding != 0 {
		t.Errorf("an exhausted obligation reads outstanding: %+v", rep)
	}
	f.advance(time.Hour)
	pass()
	if q := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); q["claimed/operator"] != holdNoticeMaxAttempts || q["exhausted/operator"] != 1 {
		t.Errorf("a pass after exhaustion changed the rows: %v", q)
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
	if rep.Outstanding != 1 || !rep.NextDue.Equal(f.clock().Add(holdNoticeClaimLease)) {
		t.Errorf("report = %+v, want one outstanding due at the competing claim's lease end", rep)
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

// Claims spent with no exhausted row (a crash before it) are recorded
// exhausted on the next pass, with no sixth claim or send.
func TestHoldNotice_SpentClaimsRecordedExhausted(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	for i := 1; i <= holdNoticeMaxAttempts; i++ {
		c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: i})
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, ClaimSequence: c.Sequence})
	}
	rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
	if err != nil || rep.Outstanding != 0 || len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != holdNoticePhaseExhausted {
		t.Fatalf("deliverHoldNotices = %+v, %v; want the obligation exhausted", rep, err)
	}
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["exhausted/operator"] != 1 || p["claimed/operator"] != holdNoticeMaxAttempts {
		t.Errorf("notice rows = %v, want one exhausted and no further claim", p)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Errorf("sent %d, want 0", n)
	}
}

// markHoldNoticeExhausted: a settled obligation reads exhausted with no new
// row; a failed append reports not exhausted.
func TestHoldNotice_MarkExhaustedGuardAndFailure(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	ob := holdNoticeObligation{ActSequence: 1, Act: holdNoticeActSet, Recipient: holdNoticeRecipientOperator}
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
		dispatchHoldNoticePayload{Phase: holdNoticePhaseSent, ActSequence: 1, Recipient: holdNoticeRecipientOperator})
	if !f.s.markHoldNoticeExhausted(context.Background(), f.aud, r.ID, ob, holdNoticeMaxAttempts) {
		t.Error("a sent obligation did not read settled")
	}
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["exhausted/operator"] != 0 {
		t.Errorf("notice rows = %v, want no exhausted row over a sent one", p)
	}
	h := f.fault(nil, func(int) bool { return true })
	if f.s.markHoldNoticeExhausted(context.Background(), h, uuid.New(), ob, holdNoticeMaxAttempts) {
		t.Error("a failed exhausted append reported exhausted")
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
		{"exhausted", func(f *holdNoticeFixture, runID uuid.UUID, act int64) {
			f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseExhausted, ActSequence: act, Recipient: holdNoticeRecipientOperator})
		}, holdNoticePhaseExhausted, 0},
		// The newer attempt failed a full backoff ago: due now.
		{"newer settled attempt", func(f *holdNoticeFixture, runID uuid.UUID, act int64) {
			at := f.clock().Add(-holdNoticeRetryBackoff(1))
			cl := f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, at, runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: act, Recipient: holdNoticeRecipientOperator, Attempt: 1})
			f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, at, runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Recipient: holdNoticeRecipientOperator, ClaimSequence: cl.Sequence})
		}, "", 0},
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
			if c.wantPhase == "" && !rep.NextDue.Equal(f.clock()) {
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
			!rep.NextDue.Equal(f.clock().Add(holdNoticeClaimLease)) {
			t.Errorf("deliverHoldNotices = %+v, %v; want claimed, due at the lease end", rep, err)
		}
		if n := len(f.sender.all()); n != 1 {
			t.Errorf("sends = %d, want the one send standing", n)
		}
	})
}

// A mailbox parse or schema refusal is recorded as message_invalid.
func TestHoldNotice_InvalidDocumentClassified(t *testing.T) {
	for _, sendErr := range []error{&crewmessage.ParseError{Msg: "bad"}, &crewmessage.SchemaError{Path: "/x", Message: "bad"}} {
		f := newHoldNoticeFixture(t)
		f.sender.sendErr = sendErr
		r := f.newRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
		if _, err := f.s.deliverHoldNotices(context.Background(), r.ID); err != nil {
			t.Fatal(err)
		}
		var classes []string
		for _, e := range f.aud.rows(r.ID, CategoryRunDispatchHoldNotice) {
			var p dispatchHoldNoticePayload
			_ = json.Unmarshal(e.Payload, &p)
			if p.Phase == holdNoticePhaseFailed {
				classes = append(classes, p.ErrorClass)
			}
		}
		if len(classes) != 1 || classes[0] != holdNoticeErrorClassInvalid {
			t.Errorf("%T: failed classes = %v, want [%s]", sendErr, classes, holdNoticeErrorClassInvalid)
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

// #5714 concern 0a59b183, the claim guard's own backoff case, ISOLATED: claim
// 4 is in flight past its lease (the pre-claim read sees no outcome, so the
// pre-claim backoff check cannot fire), and its FAILED outcome lands in the
// pre-claim window. Claim 4 failed with a 4-minute backoff 3 minutes after
// it was claimed, so the guard must refuse claim 5: nothing is sent and the
// obligation is reported failed, due at claim 4's time + 4 m.
func TestHoldNotice_GuardHonoursBackoffOfLateFailedOutcome(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	set := f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, f.clock(), "watch/o/r", holdNoticeWatchSet("r", "campaign:c", 60, nil))
	var claim4 *audit.Entry
	for attempt := 1; attempt <= 4; attempt++ {
		c := f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseClaimed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator, Attempt: attempt})
		if attempt < 4 {
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
				dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: set.Sequence, Recipient: holdNoticeRecipientOperator,
					Attempt: attempt, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
			f.advance(holdNoticeRetryBackoff(attempt))
		}
		claim4 = c
	}
	claimedAt := f.clock()
	f.advance(3 * time.Minute) // past the 2-minute lease, inside the 4-minute backoff
	holdNoticeBeforeClaim = func(_ context.Context, runID uuid.UUID, act int64, rcpt string) {
		f.aud.seed(t, runID, CategoryRunDispatchHoldNotice, f.clock(), runDispatchHoldSystemActor,
			dispatchHoldNoticePayload{Phase: holdNoticePhaseFailed, ActSequence: act, Recipient: rcpt,
				Attempt: 4, ClaimSequence: claim4.Sequence, ErrorClass: holdNoticeErrorClassSend})
	}
	t.Cleanup(func() { holdNoticeBeforeClaim = nil })
	rep, err := f.s.deliverHoldNotices(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Fatalf("sent %d inside claim 4's backoff, want 0", n)
	}
	if p := holdNoticePhases(f.aud.rows(r.ID, CategoryRunDispatchHoldNotice)); p["claimed/operator"] != 4 {
		t.Fatalf("notice rows = %v, want claim 5 refused (4 claims)", p)
	}
	want := claimedAt.Add(holdNoticeRetryBackoff(4))
	if len(rep.Deliveries) != 1 || rep.Deliveries[0].Phase != holdNoticePhaseFailed || !rep.NextDue.Equal(want) {
		t.Fatalf("report = %+v, want failed, due %v", rep, want)
	}
}
