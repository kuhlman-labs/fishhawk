package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The watch promotion arm tests (#6019 slice B2, P1-P17 and approval
// conditions T1, T3, L3, L4). Both handlers run for real over fake stores
// that call the REAL Guard closure with a seeded check and call Record only
// when it returns nil (the store contract), a MemoryRepository seat, the
// holdNoticeAudit chain and the watchCrewSend stub of watchActFixture.
// Verdicts are read from committed state: the act rows, the Record count, the
// watch_action_refused rows and the notices sent.

const wpAccount = "00000000-0000-0000-0000-00000000000a"

// wpMQStore is a merge-queue store whose Promote runs the store contract over
// a seeded PromoteCheck. Every other Store method is unused (nil interface);
// AdmitNext and ListForBase answer an error so the detached pump stops.
type wpMQStore struct {
	mergequeue.Store
	mu             sync.Mutex
	check          mergequeue.PromoteCheck
	unchanged      bool
	skipGuard      bool
	promoteCalls   int
	recordCalls    int
	guardInstalled bool
}

var errWPUnused = errors.New("wp fake: unused")

func (m *wpMQStore) AdmitNext(context.Context, mergequeue.Base) (mergequeue.Admission, error) {
	return mergequeue.Admission{}, errWPUnused
}

func (m *wpMQStore) ListForBase(context.Context, mergequeue.Base) ([]mergequeue.Entry, error) {
	return nil, errWPUnused
}

func (m *wpMQStore) ActiveForRun(context.Context, uuid.UUID) (mergequeue.Status, bool, error) {
	return mergequeue.Status{}, false, errWPUnused
}

func (m *wpMQStore) Promote(ctx context.Context, req mergequeue.PromoteRequest) (mergequeue.Promotion, error) {
	m.mu.Lock()
	m.promoteCalls++
	m.guardInstalled = req.Guard != nil
	m.mu.Unlock()
	c := m.check
	p := mergequeue.Promotion{Entry: c.Entry, Changed: !m.unchanged, OldPosition: c.OldPosition, NewPosition: c.NewPosition, Invalidated: c.Invalidated}
	if m.unchanged {
		p.NewPosition = p.OldPosition
		return p, nil
	}
	if req.Guard != nil && !m.skipGuard {
		if err := req.Guard(ctx, nil, c); err != nil {
			return mergequeue.Promotion{}, fmt.Errorf("mergequeue: promote: guard: %w", err)
		}
	}
	m.mu.Lock()
	m.recordCalls++
	m.mu.Unlock()
	if err := req.Record(ctx, nil, p); err != nil {
		return mergequeue.Promotion{}, err
	}
	return p, nil
}

// wpConcStore is a concurrency store whose Promote runs the store contract
// over seeded passed waiters. beforeGuard runs after the handler's fast path
// and before the Guard (the L3 window).
type wpConcStore struct {
	mu             sync.Mutex
	passed         []concurrency.PassedWaiter
	promo          concurrency.Promotion
	unchanged      bool
	beforeGuard    func()
	promoteCalls   int
	recordCalls    int
	guardInstalled bool
}

func (c *wpConcStore) Admit(context.Context, concurrency.Request) (concurrency.Admission, error) {
	return concurrency.Admission{}, errWPUnused
}

func (c *wpConcStore) StatusForStages(context.Context, []uuid.UUID) (map[uuid.UUID]concurrency.Status, error) {
	return nil, errWPUnused
}

func (c *wpConcStore) Promote(ctx context.Context, req concurrency.PromoteRequest) (concurrency.Promotion, error) {
	c.mu.Lock()
	c.promoteCalls++
	c.guardInstalled = req.Guard != nil
	c.mu.Unlock()
	p := c.promo
	p.StageID = req.StageID
	if c.unchanged {
		p.Changed, p.NewPosition = false, p.OldPosition
		return p, nil
	}
	p.Changed = true
	if c.beforeGuard != nil {
		c.beforeGuard()
	}
	if req.Guard != nil {
		if err := req.Guard(ctx, nil, c.passed); err != nil {
			return concurrency.Promotion{}, fmt.Errorf("concurrency: promote stage %s: guard: %w", req.StageID, err)
		}
	}
	c.mu.Lock()
	c.recordCalls++
	c.mu.Unlock()
	if err := req.Record(ctx, nil, p); err != nil {
		return concurrency.Promotion{}, err
	}
	return p, nil
}

// wpFixture is a watchActFixture with a watch seat, both fake stores and the
// promote append routed to the chain fake.
type wpFixture struct {
	*watchActFixture
	seats *watchseat.MemoryRepository
	seat  watchseat.Seat
	mq    *wpMQStore
	cs    *wpConcStore
}

func newWPFixture(t *testing.T, grants ...string) *wpFixture {
	t.Helper()
	w := newWatchActFixture(t)
	if grants == nil {
		grants = []string{watchseat.GrantPromotion}
	}
	f := &wpFixture{watchActFixture: w, seats: watchseat.NewMemoryRepository(), mq: &wpMQStore{}, cs: &wpConcStore{}}
	f.seat = f.seats.Put(watchseat.Seat{AccountID: wpAccount, Repository: "o/r", Generation: 3, Grants: grants,
		TokenID: uuid.NewString(), AttachedAt: time.Now().UTC()})
	w.s.cfg.MergeQueue = f.mq
	w.s.cfg.Concurrency = f.cs
	w.s.cfg.WatchSeatRepo = f.seats
	w.s.promoteAuditAppendOverride = func(ctx context.Context, _ pgx.Tx, p audit.ChainAppendParams) (*audit.Entry, error) {
		return w.aud.AppendChained(ctx, p)
	}
	return f
}

// watchID is the seat's bearer identity.
func (f *wpFixture) watchID() Identity {
	return Identity{Subject: f.seat.Subject(), TokenID: f.seat.TokenID, Scopes: []string{"write:runs"}, AccountID: f.seat.AccountID}
}

// asWatch puts the seat and its identity on req.
func (f *wpFixture) asWatch(req *http.Request) *http.Request {
	req = withIdentity(req, f.watchID())
	return req.WithContext(withWatchSeat(req.Context(), &f.seat))
}

func wpAs(id Identity) func(*http.Request) *http.Request {
	return func(req *http.Request) *http.Request { return withIdentity(req, id) }
}

// postMQ drives the merge-queue promote handler for runID and drains the
// detached deliveries.
func (f *wpFixture) postMQ(runID uuid.UUID, as func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/merge-queue/promote", strings.NewReader(`{"reason":"unblocks the release"}`))
	req.SetPathValue("run_id", runID.String())
	req = as(req)
	w := httptest.NewRecorder()
	f.s.handleMergeQueuePromote(w, req)
	f.s.waitWatchActNotices()
	return w
}

// postStage drives the stage promote handler for stageID.
func (f *wpFixture) postStage(stageID uuid.UUID, as func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v0/stages/"+stageID.String()+"/concurrency/promote", strings.NewReader(`{"reason":"unblocks the release"}`))
	req.SetPathValue("stage_id", stageID.String())
	req = as(req)
	w := httptest.NewRecorder()
	f.s.handlePromoteQueuedStage(w, req)
	f.s.waitWatchActNotices()
	return w
}

// newRunIn seeds a run in repo and account.
func (f *wpFixture) newRunIn(repo, account string) *run.Run {
	r := f.rr.seedRun()
	f.rr.mu.Lock()
	r.Repo, r.AccountID = repo, account
	f.rr.mu.Unlock()
	return r
}

// seedRow appends a row BY CONSTRUCTION with an explicit actor kind and an
// optional stage id.
func (f *wpFixture) seedRow(t *testing.T, runID uuid.UUID, stageID *uuid.UUID, category string, kind audit.ActorKind, subject string, payload any) *audit.Entry {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	e := f.aud.add(audit.ChainAppendParams{RunID: runID, Timestamp: f.clock(), Category: category, ActorKind: &kind, ActorSubject: &subject, Payload: raw}, nil)
	f.aud.mu.Lock()
	e.StageID = stageID
	f.aud.mu.Unlock()
	return e
}

// refusals counts the watch_action_refused rows with code.
func (f *wpFixture) refusals(code string) int {
	f.aud.auditFake.mu.Lock()
	defer f.aud.auditFake.mu.Unlock()
	n := 0
	for _, p := range f.aud.globalAppended {
		var body map[string]any
		if p.Category == auditWatchActionRefused && json.Unmarshal(p.Payload, &body) == nil && body["code"] == code {
			n++
		}
	}
	return n
}

// allRefusals counts every watch_action_refused row.
func (f *wpFixture) allRefusals() int {
	f.aud.auditFake.mu.Lock()
	defer f.aud.auditFake.mu.Unlock()
	n := 0
	for _, p := range f.aud.globalAppended {
		if p.Category == auditWatchActionRefused {
			n++
		}
	}
	return n
}

// wpWant asserts status and code and returns the error details.
func wpWant(t *testing.T, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != status || body.Error.Code != code {
		t.Fatalf("response = %d %q, want %d %q:\n%s", w.Code, body.Error.Code, status, code, w.Body.String())
	}
	return body.Error.Details
}

// mqWorld seeds a promoted run P (entry eP) and passed runs, all in o/r.
type mqWorld struct {
	p      *run.Run
	passed []*run.Run
	eP     uuid.UUID
	eIDs   []uuid.UUID
}

func (f *wpFixture) mqWorld(promoted []bool) *mqWorld {
	m := &mqWorld{p: f.newRunIn("o/r", wpAccount), eP: uuid.New()}
	f.mq.check = mergequeue.PromoteCheck{
		Base:        mergequeue.Base{Repo: "o/r", BaseRef: "main"},
		Entry:       mergequeue.Entry{ID: m.eP, RunID: m.p.ID, Repo: "o/r", BaseRef: "main"},
		OldPosition: len(promoted) + 1, NewPosition: 1, Passed: []mergequeue.PassedEntry{},
	}
	for _, pr := range promoted {
		r := f.newRunIn("o/r", wpAccount)
		id := uuid.New()
		m.passed = append(m.passed, r)
		m.eIDs = append(m.eIDs, id)
		f.mq.check.Passed = append(f.mq.check.Passed, mergequeue.PassedEntry{EntryID: id, RunID: r.ID, Promoted: pr})
	}
	return m
}

// seedMQPromotion records a merge_queue_promoted row naming entryID on runID.
func (f *wpFixture) seedMQPromotion(t *testing.T, runID, entryID uuid.UUID, kind audit.ActorKind, subject string) {
	t.Helper()
	f.seedRow(t, runID, nil, CategoryMergeQueuePromoted, kind, subject, map[string]any{
		"entry_id": entryID.String(), "run_id": runID.String(), "reason": "operator call", "actor": subject})
}

// actRows is P's merge_queue_promoted rows written by the handler.
func (f *wpFixture) actRows(runID uuid.UUID, category string) []*audit.Entry {
	return f.aud.rows(runID, category)
}

// requireNothingCommitted asserts no act row on runID, no Record call and no
// send.
func (f *wpFixture) requireNothingCommitted(t *testing.T, runID uuid.UUID, category string, recordCalls int) {
	t.Helper()
	if n := len(f.actRows(runID, category)); n != 0 {
		t.Errorf("%d %s rows on the promoted run, want 0", n, category)
	}
	if recordCalls != 0 {
		t.Errorf("Record called %d times, want 0", recordCalls)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Errorf("%d notices sent, want 0", n)
	}
}

// P1: an in-flight pass invalidation is refused, nothing commits, one refusal
// row. Counterfactual: delete the Invalidated branch -> 200 promoted:true.
func TestWatchMergeQueuePromote_InFlightPassRefused(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{false})
	f.mq.check.Invalidated = []mergequeue.Invalidation{{CandidateID: uuid.New(), EntryID: m.eIDs[0], RunID: m.passed[0].ID, Cause: "promoted"}}
	d := wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_promotion_invalidates_pass")
	ids, _ := d["invalidated_run_ids"].([]any)
	if len(ids) != 1 || ids[0] != m.passed[0].ID.String() {
		t.Errorf("invalidated_run_ids = %v, want [%s]", d["invalidated_run_ids"], m.passed[0].ID)
	}
	f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
	if n := f.allRefusals(); n != 1 || f.refusals("watch_promotion_invalidates_pass") != 1 {
		t.Errorf("refusal rows = %d, want exactly one watch_promotion_invalidates_pass", n)
	}
}

// P2: a passed entry whose only promotion row is a human's stands.
func TestWatchMergeQueuePromote_PastHumanPromotionRefused(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{true})
	f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorUser, "user:alice")
	d := wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
	if d["basis"] != watchPromotionBasisNonAgent {
		t.Errorf("basis = %v, want %s", d["basis"], watchPromotionBasisNonAgent)
	}
	f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
	if n := f.allRefusals(); n != 1 {
		t.Errorf("refusal rows = %d, want 1", n)
	}
}

// P3: the paired negative: an agent's latest promotion may be passed.
func TestWatchMergeQueuePromote_PastAgentPromotionAdmitted(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{true})
	f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorAgent, "operator-agent/operator-role-v0")
	resp := decodeMQPromote(t, f.postMQ(m.p.ID, f.asWatch))
	if !resp.Promoted || f.mq.recordCalls != 1 {
		t.Fatalf("promote = %+v (record %d), want promoted once", resp, f.mq.recordCalls)
	}
}

// P4: a system promotion counts as non-agent (the campaign-hotfix
// auto-promote's merge-queue analogue). Counterfactual: compare against user
// instead of agent -> admitted.
func TestWatchMergeQueuePromote_SystemPromotionCountsAsNonAgent(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{true})
	f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorSystem, campaignHotfixPromoteSubject)
	d := wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
	if d["basis"] != watchPromotionBasisNonAgent {
		t.Errorf("basis = %v, want %s", d["basis"], watchPromotionBasisNonAgent)
	}
}

// P5: the LATEST row decides, both ways. Counterfactual: pick the first row
// -> the mirror is admitted.
func TestWatchMergeQueuePromote_LatestRowDecides(t *testing.T) {
	t.Run("older human newer agent admits", func(t *testing.T) {
		f := newWPFixture(t)
		m := f.mqWorld([]bool{true})
		f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorUser, "user:alice")
		f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorAgent, "watch/o/r")
		if resp := decodeMQPromote(t, f.postMQ(m.p.ID, f.asWatch)); !resp.Promoted {
			t.Fatalf("promote = %+v, want promoted", resp)
		}
	})
	t.Run("older agent newer human refuses", func(t *testing.T) {
		f := newWPFixture(t)
		m := f.mqWorld([]bool{true})
		f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorAgent, "watch/o/r")
		f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorUser, "user:alice")
		wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
		f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
	})
}

// P5b (#6019 D45 low (a)): a newest promotion row whose payload cannot be
// read (entry_id is not a string) may name the passed entry, so it is the
// latest and NOT passable, even as an agent's row; an older agent row naming
// the entry does not stand behind it. The mirror: an unreadable row OLDER
// than the agent row decides nothing. Counterfactual: skip an unreadable row
// again -> the older agent row admits the promote: RED.
func TestWatchMergeQueuePromote_UnreadableNewestRowRefused(t *testing.T) {
	unreadable := func(f *wpFixture, t *testing.T, m *mqWorld) {
		f.seedRow(t, m.passed[0].ID, nil, CategoryMergeQueuePromoted, audit.ActorAgent, "watch/o/r",
			map[string]any{"entry_id": 42, "run_id": m.passed[0].ID.String()})
	}
	t.Run("newest unreadable refuses", func(t *testing.T) {
		f := newWPFixture(t)
		m := f.mqWorld([]bool{true})
		f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorAgent, "watch/o/r")
		unreadable(f, t, m)
		d := wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
		if d["basis"] != watchPromotionBasisNonAgent || d["passed"] != m.eIDs[0].String() {
			t.Errorf("details = %v, want basis %s passed %s", d, watchPromotionBasisNonAgent, m.eIDs[0])
		}
		f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
	})
	t.Run("older unreadable decides nothing", func(t *testing.T) {
		f := newWPFixture(t)
		m := f.mqWorld([]bool{true})
		unreadable(f, t, m)
		f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorAgent, "watch/o/r")
		if resp := decodeMQPromote(t, f.postMQ(m.p.ID, f.asWatch)); !resp.Promoted {
			t.Fatalf("promote = %+v, want promoted past the newer agent row", resp)
		}
	})
}

// P6: an agent row for an EARLIER entry of the same run does not vouch for
// the current entry. Counterfactual: drop the entry_id filter -> admitted.
func TestWatchMergeQueuePromote_OtherEntryRowIgnored(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{true})
	f.seedMQPromotion(t, m.passed[0].ID, uuid.New(), audit.ActorAgent, "watch/o/r")
	d := wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
	if d["basis"] != watchPromotionBasisMissing {
		t.Errorf("basis = %v, want %s", d["basis"], watchPromotionBasisMissing)
	}
}

// P7 (R8f): a promoted entry with no promotion row fails closed.
// Counterfactual: the missing-row branch returns nil -> admitted.
func TestWatchMergeQueuePromote_PromotedWithoutRecordRefused(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{true})
	d := wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
	if d["basis"] != watchPromotionBasisMissing {
		t.Errorf("basis = %v, want %s", d["basis"], watchPromotionBasisMissing)
	}
	f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
}

// stageWorld seeds the promoted stage S of run P and passed waiters, all in
// o/r unless repos says otherwise.
type stageWorld struct {
	p      *run.Run
	stage  *run.Stage
	passed []*run.Run
	sIDs   []uuid.UUID
}

func (f *wpFixture) stageWorld(promoted []bool, repos ...string) *stageWorld {
	sw := &stageWorld{p: f.newRunIn("o/r", wpAccount)}
	sw.stage = f.rr.seedStage(sw.p.ID, 1, run.StageStatePending)
	f.cs.promo = concurrency.Promotion{RunID: sw.p.ID, GroupKey: "spec:o/r:deploy", Limit: 1, OldPosition: len(promoted) + 1, NewPosition: 1,
		Holders: []concurrency.Holder{}}
	f.cs.passed = []concurrency.PassedWaiter{}
	for i, pr := range promoted {
		repo := "o/r"
		if i < len(repos) && repos[i] != "" {
			repo = repos[i]
		}
		r := f.newRunIn(repo, wpAccount)
		id := uuid.New()
		sw.passed = append(sw.passed, r)
		sw.sIDs = append(sw.sIDs, id)
		f.cs.passed = append(f.cs.passed, concurrency.PassedWaiter{StageID: id, RunID: r.ID, Repo: repo, Promoted: pr})
	}
	return sw
}

// seedStagePromotion records a stage_concurrency_promoted row naming stageID.
func (f *wpFixture) seedStagePromotion(t *testing.T, runID, stageID uuid.UUID, kind audit.ActorKind, subject, reason string) {
	t.Helper()
	sid := stageID
	f.seedRow(t, runID, &sid, CategoryStageConcurrencyPromoted, kind, subject, map[string]any{
		"stage_id": stageID.String(), "run_id": runID.String(), "reason": reason, "actor": subject})
}

func decodeStagePromote(t *testing.T, w *httptest.ResponseRecorder) promoteQueuedStageResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("stage promote = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promoteQueuedStageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// P8: the stage arm's latest-row and missing-row rules.
func TestWatchStagePromote_PastHumanPromotionRefused(t *testing.T) {
	f := newWPFixture(t)
	sw := f.stageWorld([]bool{true})
	f.seedStagePromotion(t, sw.passed[0].ID, sw.sIDs[0], audit.ActorUser, "user:alice", "hotfix first")
	d := wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
	if d["basis"] != watchPromotionBasisNonAgent {
		t.Errorf("basis = %v, want %s", d["basis"], watchPromotionBasisNonAgent)
	}
	f.requireNothingCommitted(t, sw.p.ID, CategoryStageConcurrencyPromoted, f.cs.recordCalls)
	if n := f.allRefusals(); n != 1 {
		t.Errorf("refusal rows = %d, want 1", n)
	}
}

func TestWatchStagePromote_PromotedWithoutRecordRefused(t *testing.T) {
	f := newWPFixture(t)
	sw := f.stageWorld([]bool{true})
	d := wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
	if d["basis"] != watchPromotionBasisMissing {
		t.Errorf("basis = %v, want %s", d["basis"], watchPromotionBasisMissing)
	}
	f.requireNothingCommitted(t, sw.p.ID, CategoryStageConcurrencyPromoted, f.cs.recordCalls)
}

// T1: the ADR-094 A7 head-of-line row is the ONE non-agent row the watch may
// pass. Counterfactual: drop the exemption -> this test goes RED.
func TestWatchStagePromote_PastA7HeadOfLinePromotionAdmitted(t *testing.T) {
	f := newWPFixture(t)
	sw := f.stageWorld([]bool{true})
	f.seedStagePromotion(t, sw.passed[0].ID, sw.sIDs[0], audit.ActorSystem, headOfLineAdmitSubject, headOfLineAdmitReason)
	resp := decodeStagePromote(t, f.postStage(sw.stage.ID, f.asWatch))
	if !resp.Promoted || f.cs.recordCalls != 1 {
		t.Fatalf("promote past A7 = %+v (record %d), want promoted", resp, f.cs.recordCalls)
	}
}

// T1: the campaign-hotfix auto-promote carries the operator's expedite
// intent and stands; so does any near-miss of the A7 row (exactness).
func TestWatchStagePromote_PastCampaignHotfixPromotionRefused(t *testing.T) {
	for name, row := range map[string]struct {
		kind            audit.ActorKind
		subject, reason string
	}{
		"campaign hotfix":          {audit.ActorSystem, campaignHotfixPromoteSubject, "campaign hotfix"},
		"A7 reason, other actor":   {audit.ActorSystem, campaignHotfixPromoteSubject, headOfLineAdmitReason},
		"A7 subject, other reason": {audit.ActorSystem, headOfLineAdmitSubject, "operator call"},
		"A7 subject, user kind":    {audit.ActorUser, headOfLineAdmitSubject, headOfLineAdmitReason},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWPFixture(t)
			sw := f.stageWorld([]bool{true})
			f.seedStagePromotion(t, sw.passed[0].ID, sw.sIDs[0], row.kind, row.subject, row.reason)
			d := wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusForbidden, "watch_promotion_past_human_promotion")
			if d["basis"] != watchPromotionBasisNonAgent {
				t.Errorf("basis = %v, want %s", d["basis"], watchPromotionBasisNonAgent)
			}
			f.requireNothingCommitted(t, sw.p.ID, CategoryStageConcurrencyPromoted, f.cs.recordCalls)
		})
	}
}

// P9: a passed waiter of another repository is refused even when it is not
// promoted (so the promotion rule cannot mask it). The refusal preserves
// repository confidentiality (#6019 review 1aed9ba6): the foreign waiter's
// stage id, run id and repository appear in neither the 403 body nor the
// seat-readable watch_action_refused row. Counterfactual: put the foreign
// stage id back into the refusal's details -> RED.
func TestWatchStagePromote_CrossRepositoryWaiterRefused(t *testing.T) {
	f := newWPFixture(t)
	sw := f.stageWorld([]bool{false}, "other/repo")
	w := f.postStage(sw.stage.ID, f.asWatch)
	wpWant(t, w, http.StatusForbidden, "watch_promotion_crosses_repository")
	f.requireNothingCommitted(t, sw.p.ID, CategoryStageConcurrencyPromoted, f.cs.recordCalls)
	if n := f.allRefusals(); n != 1 {
		t.Errorf("refusal rows = %d, want 1", n)
	}
	foreign := []string{sw.sIDs[0].String(), sw.passed[0].ID.String(), "other/repo"}
	for _, id := range foreign {
		if strings.Contains(w.Body.String(), id) {
			t.Errorf("403 body discloses foreign %q: %s", id, w.Body.String())
		}
	}
	f.aud.auditFake.mu.Lock()
	defer f.aud.auditFake.mu.Unlock()
	for _, p := range f.aud.globalAppended {
		if p.Category != auditWatchActionRefused {
			continue
		}
		for _, id := range foreign {
			if strings.Contains(string(p.Payload), id) {
				t.Errorf("refusal row discloses foreign %q: %s", id, p.Payload)
			}
		}
	}
}

// seedTrigger records a live merge-candidate verify trigger on stageID.
func (f *wpFixture) seedTrigger(t *testing.T, runID, stageID uuid.UUID, payload any) {
	t.Helper()
	sid := stageID
	f.seedRow(t, runID, &sid, CategoryStageMergeCandidateVerifyTriggered, audit.ActorSystem, mergeCandidateSystemSubject, payload)
}

func wpLiveTriggerPayload() mergeCandidateVerifyTrigger {
	return mergeCandidateVerifyTrigger{Branch: "fishhawk/run-x", BaseRef: "main", ExpectedHeadSHA: "abc123",
		Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: "scripts/verify"}
}

// P10: a held verify pass is never promoted by the watch: the fast path
// refuses before Promote; a malformed trigger answers 503.
func TestWatchStagePromote_HeldVerifyPassRefused(t *testing.T) {
	t.Run("live trigger", func(t *testing.T) {
		f := newWPFixture(t)
		sw := f.stageWorld([]bool{false})
		f.seedTrigger(t, sw.p.ID, sw.stage.ID, wpLiveTriggerPayload())
		wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusForbidden, "watch_promotion_not_granted")
		if f.cs.promoteCalls != 0 {
			t.Errorf("store Promote called %d times, want 0", f.cs.promoteCalls)
		}
		if n := f.allRefusals(); n != 1 {
			t.Errorf("refusal rows = %d, want 1", n)
		}
	})
	t.Run("consumed trigger admits", func(t *testing.T) {
		f := newWPFixture(t)
		sw := f.stageWorld([]bool{false})
		f.seedTrigger(t, sw.p.ID, sw.stage.ID, wpLiveTriggerPayload())
		sid := sw.stage.ID
		f.seedRow(t, sw.p.ID, &sid, CategoryMergeCandidateVerified, audit.ActorSystem, mergeCandidateSystemSubject, map[string]any{"result": "passed"})
		decodeStagePromote(t, f.postStage(sw.stage.ID, f.asWatch))
	})
	t.Run("unreadable trigger", func(t *testing.T) {
		f := newWPFixture(t)
		sw := f.stageWorld([]bool{false})
		f.seedTrigger(t, sw.p.ID, sw.stage.ID, map[string]any{"branch": ""})
		wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusServiceUnavailable, "watch_promotion_unverifiable")
		if f.cs.promoteCalls != 0 || f.refusals("watch_promotion_unverifiable") != 1 {
			t.Errorf("promote calls %d, refusal rows %d; want 0 and 1", f.cs.promoteCalls, f.refusals("watch_promotion_unverifiable"))
		}
	})
}

// L3: the held verify pass is re-checked INSIDE the Guard, under the group
// locks: a trigger landing after the fast path still refuses. Counterfactual:
// delete the in-Guard check -> 200.
func TestWatchStagePromote_HeldVerifyPassRecheckedInGuard(t *testing.T) {
	f := newWPFixture(t)
	sw := f.stageWorld([]bool{false})
	f.cs.beforeGuard = func() { f.seedTrigger(t, sw.p.ID, sw.stage.ID, wpLiveTriggerPayload()) }
	wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusForbidden, "watch_promotion_not_granted")
	if f.cs.promoteCalls != 1 {
		t.Fatalf("store Promote called %d times, want 1 (the fast path must pass)", f.cs.promoteCalls)
	}
	f.requireNothingCommitted(t, sw.p.ID, CategoryStageConcurrencyPromoted, f.cs.recordCalls)
}

// P11: the payload-bound route binds the stage's run to the seat.
func TestWatchStagePromote_RepositoryMismatch(t *testing.T) {
	t.Run("other repository", func(t *testing.T) {
		f := newWPFixture(t)
		r := f.newRunIn("o/other", wpAccount)
		st := f.rr.seedStage(r.ID, 1, run.StageStatePending)
		wpWant(t, f.postStage(st.ID, f.asWatch), http.StatusForbidden, "watch_repository_mismatch")
		if f.cs.promoteCalls != 0 || f.allRefusals() != 1 {
			t.Errorf("promote calls %d, refusal rows %d; want 0 and 1", f.cs.promoteCalls, f.allRefusals())
		}
	})
	t.Run("other account", func(t *testing.T) {
		f := newWPFixture(t)
		r := f.newRunIn("o/r", "00000000-0000-0000-0000-0000000000bb")
		st := f.rr.seedStage(r.ID, 1, run.StageStatePending)
		wpWant(t, f.postStage(st.ID, f.asWatch), http.StatusNotFound, "stage_not_found")
		if f.cs.promoteCalls != 0 || f.refusals("stage_not_found") != 1 {
			t.Errorf("promote calls %d, refusal rows %d; want 0 and 1", f.cs.promoteCalls, f.refusals("stage_not_found"))
		}
	})
	t.Run("missing stage", func(t *testing.T) {
		f := newWPFixture(t)
		wpWant(t, f.postStage(uuid.New(), f.asWatch), http.StatusNotFound, "stage_not_found")
		if f.cs.promoteCalls != 0 {
			t.Errorf("promote calls %d, want 0", f.cs.promoteCalls)
		}
	})
}

// P12: an audit read error inside the Guard is exactly 503
// watch_promotion_unverifiable with one refusal row and nothing committed.
// The fixture (a promoted passed entry) isolates it from the missing-row 403.
func TestWatchPromote_AuditReadFailure503(t *testing.T) {
	t.Run("merge queue", func(t *testing.T) {
		f := newWPFixture(t)
		m := f.mqWorld([]bool{true})
		f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorAgent, "watch/o/r")
		f.fault(holdFaultOn(CategoryMergeQueuePromoted), nil)
		wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusServiceUnavailable, "watch_promotion_unverifiable")
		f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
		if n := f.allRefusals(); n != 1 {
			t.Errorf("refusal rows = %d, want 1", n)
		}
	})
	t.Run("stage", func(t *testing.T) {
		f := newWPFixture(t)
		sw := f.stageWorld([]bool{true})
		f.seedStagePromotion(t, sw.passed[0].ID, sw.sIDs[0], audit.ActorAgent, "watch/o/r", "x")
		f.fault(holdFaultOn(CategoryStageConcurrencyPromoted), nil)
		wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusServiceUnavailable, "watch_promotion_unverifiable")
		f.requireNothingCommitted(t, sw.p.ID, CategoryStageConcurrencyPromoted, f.cs.recordCalls)
		if n := f.allRefusals(); n != 1 {
			t.Errorf("refusal rows = %d, want 1", n)
		}
	})
}

// P13: a seat retired after the arm admitted the caller and before the act
// commits answers 401 watch_seat_retired; Record never runs. Counterfactual:
// call Promote outside WithLiveSeat -> it commits.
func TestWatchPromote_RetiredSeatRefused(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{false})
	prev := watchPromotionBeforeCommit
	watchPromotionBeforeCommit = func(ctx context.Context, seat watchseat.Seat) {
		if _, err := f.seats.Retire(ctx, seat.AccountID, seat.ID, watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"}); err != nil {
			t.Errorf("retire in hook: %v", err)
		}
	}
	t.Cleanup(func() { watchPromotionBeforeCommit = prev })
	wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusUnauthorized, "watch_seat_retired")
	f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
	if f.mq.promoteCalls != 0 || f.refusals("watch_seat_retired") != 1 || f.allRefusals() != 1 {
		t.Errorf("promote calls %d, refusal rows %d; want 0 and exactly 1 watch_seat_retired", f.mq.promoteCalls, f.allRefusals())
	}
}

// P14: the handler's own grant check, behind the fence. Counterfactual:
// delete it -> admitted.
func TestWatchPromote_HandlerGrantCheck(t *testing.T) {
	f := newWPFixture(t, watchseat.GrantHoldDispatch)
	m := f.mqWorld([]bool{false})
	wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusForbidden, "watch_grant_not_held")
	sw := f.stageWorld([]bool{false})
	wpWant(t, f.postStage(sw.stage.ID, f.asWatch), http.StatusForbidden, "watch_grant_not_held")
	if f.mq.promoteCalls != 0 || f.cs.promoteCalls != 0 || f.allRefusals() != 2 {
		t.Errorf("promote calls %d/%d, refusal rows %d; want 0/0 and 2", f.mq.promoteCalls, f.cs.promoteCalls, f.allRefusals())
	}
}

// L4: a watch subject with no resolved seat on the context is refused 401
// watch_seat_invalid before Promote. Counterfactual: fall through as a
// non-watch caller -> admitted.
func TestWatchPromote_WatchSubjectWithoutSeatRefused(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{false})
	wpWant(t, f.postMQ(m.p.ID, wpAs(f.watchID())), http.StatusUnauthorized, "watch_seat_invalid")
	sw := f.stageWorld([]bool{false})
	wpWant(t, f.postStage(sw.stage.ID, wpAs(f.watchID())), http.StatusUnauthorized, "watch_seat_invalid")
	if f.mq.promoteCalls != 0 || f.cs.promoteCalls != 0 || f.refusals("watch_seat_invalid") != 2 {
		t.Errorf("promote calls %d/%d, refusal rows %d; want 0/0 and 2", f.mq.promoteCalls, f.cs.promoteCalls, f.refusals("watch_seat_invalid"))
	}
}

// actPayload decodes the single act row of category on runID.
func (f *wpFixture) actPayload(t *testing.T, runID uuid.UUID, category string) (map[string]any, *audit.Entry) {
	t.Helper()
	rows := f.actRows(runID, category)
	if len(rows) != 1 {
		t.Fatalf("%d %s rows on %s, want 1", len(rows), category, runID)
	}
	var p map[string]any
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p, rows[0]
}

func wpStrings(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, x := range raw {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

// P15: a success records the act with seat_id, seat_generation, passed and
// notice_runs (promoted plus passed runs, deduplicated), and after the
// detached delivery drains each run got exactly one notice.
func TestWatchPromote_SuccessRecordsActAndNotices(t *testing.T) {
	t.Run("merge queue", func(t *testing.T) {
		f := newWPFixture(t)
		m := f.mqWorld([]bool{false, true, false})
		f.seedMQPromotion(t, m.passed[1].ID, m.eIDs[1], audit.ActorAgent, "watch/o/r")
		// The third passed entry belongs to the promoted run's own earlier
		// lane: notice_runs dedupes it.
		f.mq.check.Passed[2].RunID = m.p.ID
		resp := decodeMQPromote(t, f.postMQ(m.p.ID, f.asWatch))
		if !resp.Promoted || resp.AuditSequence == nil {
			t.Fatalf("promote = %+v, want promoted with audit_sequence", resp)
		}
		p, e := f.actPayload(t, m.p.ID, CategoryMergeQueuePromoted)
		if p["seat_id"] != f.seat.ID || p["seat_generation"] != float64(3) {
			t.Errorf("seat_id/generation = %v/%v, want %s/3", p["seat_id"], p["seat_generation"], f.seat.ID)
		}
		if got, want := wpStrings(p["passed"]), []string{m.eIDs[0].String(), m.eIDs[1].String(), m.eIDs[2].String()}; strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("passed = %v, want %v", got, want)
		}
		want := []string{m.p.ID.String(), m.passed[0].ID.String(), m.passed[1].ID.String()}
		if got := wpStrings(p["notice_runs"]); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("notice_runs = %v, want %v", got, want)
		}
		if e.ActorKind == nil || *e.ActorKind != audit.ActorAgent || *e.ActorSubject != f.seat.Subject() {
			t.Errorf("act actor = %v %v, want agent %s", e.ActorKind, e.ActorSubject, f.seat.Subject())
		}
		sent := f.sentTo()
		for _, id := range want {
			if len(sent[id]) != 1 {
				t.Errorf("run %s got %d notices, want 1", id, len(sent[id]))
			}
		}
		if len(f.sender.all()) != len(want) {
			t.Errorf("%d notices sent, want %d", len(f.sender.all()), len(want))
		}
	})
	t.Run("stage", func(t *testing.T) {
		f := newWPFixture(t)
		sw := f.stageWorld([]bool{false, false})
		decodeStagePromote(t, f.postStage(sw.stage.ID, f.asWatch))
		p, _ := f.actPayload(t, sw.p.ID, CategoryStageConcurrencyPromoted)
		want := []string{sw.p.ID.String(), sw.passed[0].ID.String(), sw.passed[1].ID.String()}
		if got := wpStrings(p["notice_runs"]); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("notice_runs = %v, want %v", got, want)
		}
		if got := wpStrings(p["passed"]); len(got) != 2 || got[0] != sw.sIDs[0].String() {
			t.Errorf("passed = %v, want the two stage ids", got)
		}
		if n := len(f.sender.all()); n != 3 {
			t.Errorf("%d notices sent, want 3", n)
		}
	})
}

// P16: a no-change watch promote answers promoted:false, writes no act and
// sends nothing.
func TestWatchPromote_NoChangeNoActNoNotice(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld(nil)
	f.mq.unchanged = true
	resp := decodeMQPromote(t, f.postMQ(m.p.ID, f.asWatch))
	if resp.Promoted || resp.AuditSequence != nil {
		t.Fatalf("no-op = %+v, want promoted:false without audit_sequence", resp)
	}
	f.requireNothingCommitted(t, m.p.ID, CategoryMergeQueuePromoted, f.mq.recordCalls)
	sw := f.stageWorld(nil)
	f.cs.unchanged = true
	if resp := decodeStagePromote(t, f.postStage(sw.stage.ID, f.asWatch)); resp.Promoted {
		t.Fatalf("stage no-op = %+v, want promoted:false", resp)
	}
	f.requireNothingCommitted(t, sw.p.ID, CategoryStageConcurrencyPromoted, f.cs.recordCalls)
}

// P17: a human caller is untouched: no Guard, no watch payload keys, no
// notice, even past a human promotion and an invalidation. Counterfactual:
// install the watch Guard for every caller -> refused.
func TestHumanPromote_Unchanged(t *testing.T) {
	f := newWPFixture(t)
	human := Identity{Subject: "github:alice", TokenID: "tok-h", Scopes: []string{"write:runs"}, AccountID: wpAccount}
	m := f.mqWorld([]bool{true})
	f.seedMQPromotion(t, m.passed[0].ID, m.eIDs[0], audit.ActorUser, "user:bob")
	f.mq.check.Invalidated = []mergequeue.Invalidation{{RunID: m.passed[0].ID}}
	if resp := decodeMQPromote(t, f.postMQ(m.p.ID, wpAs(human))); !resp.Promoted {
		t.Fatalf("human promote = %+v, want promoted", resp)
	}
	p, _ := f.actPayload(t, m.p.ID, CategoryMergeQueuePromoted)
	for _, k := range []string{"seat_id", "seat_generation", "passed", "notice_runs"} {
		if _, ok := p[k]; ok {
			t.Errorf("human act payload carries %q: %v", k, p)
		}
	}
	sw := f.stageWorld([]bool{true}, "other/repo")
	if resp := decodeStagePromote(t, f.postStage(sw.stage.ID, wpAs(human))); !resp.Promoted {
		t.Fatalf("human stage promote = %+v, want promoted", resp)
	}
	if f.mq.guardInstalled || f.cs.guardInstalled {
		t.Errorf("a Guard was installed for a human caller (mq %v, stage %v)", f.mq.guardInstalled, f.cs.guardInstalled)
	}
	if n := len(f.sender.all()); n != 0 {
		t.Errorf("%d notices sent for human promotions, want 0", n)
	}
}

// T3: on a host-scoped binding group the watch's 200 body, promoted:false
// body and act row withhold limit, old_position, new_position and holders[]
// (a holder of another repository). Counterfactual: skip the redaction ->
// RED. A repository group keeps its counts (the paired negative).
func TestWatchStagePromote_HostGroupCountsWithheld(t *testing.T) {
	other := uuid.New()
	setHost := func(f *wpFixture, group string) {
		f.cs.promo.GroupKey, f.cs.promo.Limit, f.cs.promo.OldPosition, f.cs.promo.NewPosition = group, 4, 3, 1
		f.cs.promo.Holders = []concurrency.Holder{{RunID: other, StageID: uuid.New(), Since: time.Now().UTC()}}
	}
	for _, group := range []string{"local-implement:h1", "local-verify:h1", "host:h1:capacity"} {
		t.Run(group, func(t *testing.T) {
			f := newWPFixture(t)
			sw := f.stageWorld([]bool{false})
			setHost(f, group)
			w := f.postStage(sw.stage.ID, f.asWatch)
			resp := decodeStagePromote(t, w)
			if resp.Limit != 0 || resp.OldPosition != 0 || resp.NewPosition != 0 || len(resp.Holders) != 0 || strings.Contains(w.Body.String(), other.String()) {
				t.Errorf("200 body = %s, want limit/positions/holders withheld", w.Body.String())
			}
			_, e := f.actPayload(t, sw.p.ID, CategoryStageConcurrencyPromoted)
			var p map[string]any
			_ = json.Unmarshal(e.Payload, &p)
			if p["limit"] != float64(0) || p["old_position"] != float64(0) || p["new_position"] != float64(0) || strings.Contains(string(e.Payload), other.String()) {
				t.Errorf("act row = %s, want limit/positions withheld", e.Payload)
			}
			// promoted:false body.
			f.cs.unchanged = true
			w = f.postStage(sw.stage.ID, f.asWatch)
			resp = decodeStagePromote(t, w)
			if resp.Promoted || resp.Limit != 0 || resp.OldPosition != 0 || len(resp.Holders) != 0 || strings.Contains(w.Body.String(), other.String()) {
				t.Errorf("promoted:false body = %s, want counts withheld", w.Body.String())
			}
		})
	}
	t.Run("repository group keeps counts", func(t *testing.T) {
		f := newWPFixture(t)
		sw := f.stageWorld([]bool{false})
		setHost(f, "spec:o/r:deploy")
		resp := decodeStagePromote(t, f.postStage(sw.stage.ID, f.asWatch))
		if resp.Limit != 4 || resp.OldPosition != 3 || resp.NewPosition != 1 || len(resp.Holders) != 1 {
			t.Errorf("repository group response = %+v, want its counts", resp)
		}
	})
	t.Run("human caller keeps host counts", func(t *testing.T) {
		f := newWPFixture(t)
		sw := f.stageWorld([]bool{false})
		setHost(f, "local-implement:h1")
		human := Identity{Subject: "github:alice", TokenID: "tok-h", Scopes: []string{"write:runs"}, AccountID: wpAccount}
		resp := decodeStagePromote(t, f.postStage(sw.stage.ID, wpAs(human)))
		if resp.Limit != 4 || len(resp.Holders) != 1 {
			t.Errorf("human response = %+v, want its counts", resp)
		}
	})
}

// T2: the Guard reads on the transaction the store hands it, never through
// the pooled audit repository, whenever there is one.
func TestWatchPromotionReader_UsesTheStoreTransaction(t *testing.T) {
	f := newWPFixture(t)
	if _, ok := f.s.watchPromotionReader(wpFakeTx{}).(watchPromotionTxReader); !ok {
		t.Fatalf("reader for a non-nil tx is %T, want watchPromotionTxReader", f.s.watchPromotionReader(wpFakeTx{}))
	}
	if r := f.s.watchPromotionReader(nil); r != audit.ChainReader(f.aud) {
		t.Fatalf("reader for a nil tx is %T, want the audit repository", r)
	}
}

// wpFakeTx is a non-nil pgx.Tx for the reader-selection test; it is never
// queried.
type wpFakeTx struct{ pgx.Tx }

// A watch act never commits without the Guard's notice obligations: a store
// that reached Record without running the Guard is refused inside the
// promotion (500, nothing appended). Counterfactual: drop the fields check ->
// an act row with no notice_runs commits.
func TestWatchPromote_RecordRefusesWithoutGuardObligations(t *testing.T) {
	f := newWPFixture(t)
	m := f.mqWorld([]bool{false})
	f.mq.skipGuard = true
	wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusInternalServerError, mqPromoteCodeFailed)
	if n := len(f.actRows(m.p.ID, CategoryMergeQueuePromoted)); n != 0 || len(f.sender.all()) != 0 {
		t.Errorf("%d act rows and %d notices, want none", n, len(f.sender.all()))
	}
}

// No seat store: the watch act is refused 503 watch_seat_unverifiable before
// Promote, with one refusal row.
func TestWatchPromote_UnconfiguredSeatStoreRefused(t *testing.T) {
	f := newWPFixture(t)
	f.s.cfg.WatchSeatRepo = nil
	m := f.mqWorld([]bool{false})
	wpWant(t, f.postMQ(m.p.ID, f.asWatch), http.StatusServiceUnavailable, "watch_seat_unverifiable")
	if f.mq.promoteCalls != 0 || f.refusals("watch_seat_unverifiable") != 1 {
		t.Errorf("promote calls %d, refusal rows %d; want 0 and 1", f.mq.promoteCalls, f.refusals("watch_seat_unverifiable"))
	}
}
