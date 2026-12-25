package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// holdAudit is the dispatch-hold tests' audit repository: an auditFake that
// stamps every appended entry with its 1-based append index as Sequence (on
// the append's return and on every category read), the way the real chain
// orders entries, and can fail the hold categories' reads in isolation.
// holdListFailAfter > 0 lets that many hold-category reads succeed and fails
// every later one (the verb's post-act re-read). beforeAppend runs before
// each verb append; appends are serialized so a concurrent append's Sequence
// is its own.
//
// It implements audit.GuardedChainAppender (#4762): appendMu stands in for
// the run-row lock, the guard reads the COMMITTED chain through the inner
// fake (the tx-bound reader), and the one-shot beforeGuard hook fires for its
// category AFTER the caller's pre-check and BEFORE the guard, so a competing
// row can be injected into that window (waive_proposal_test's
// guardedAuditWrapper shape).
type holdAudit struct {
	*auditFake
	holdListErr       error
	holdListFailAfter int
	holdReads         int
	beforeAppend      func()
	appendMu          sync.Mutex

	hookMu       sync.Mutex
	hookCategory string
	hook         func()
	// guardCalls counts guard evaluations (a guard returning nil included).
	guardCalls int
}

// untilMergedArmHook arms the one-shot pre-guard hook for category.
func (h *holdAudit) untilMergedArmHook(category string, hook func()) {
	h.hookMu.Lock()
	defer h.hookMu.Unlock()
	h.hookCategory, h.hook = category, hook
}

func (h *holdAudit) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if guard == nil {
		return nil, audit.ErrNilAppendGuard
	}
	if h.beforeAppend != nil {
		h.beforeAppend()
	}
	h.hookMu.Lock()
	var hook func()
	if h.hook != nil && h.hookCategory == p.Category {
		hook, h.hook = h.hook, nil
	}
	h.hookMu.Unlock()
	if hook != nil {
		hook()
	}
	h.appendMu.Lock()
	defer h.appendMu.Unlock()
	h.mu.Lock()
	h.guardCalls++
	h.mu.Unlock()
	if err := guard(ctx, h.auditFake); err != nil {
		return nil, err
	}
	e, err := h.auditFake.AppendChained(ctx, p)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	e.Sequence = int64(len(h.appended))
	h.mu.Unlock()
	return e, nil
}

// untilMergedSeedPayload appends one row with payload for runID BY
// CONSTRUCTION, outside any guard, and returns its Sequence.
func (h *holdAudit) untilMergedSeedPayload(t *testing.T, runID uuid.UUID, category string, payload any) int64 {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.auditFake.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: category, Payload: raw,
	}); err != nil {
		t.Fatalf("seed %s: %v", category, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return int64(len(h.appended))
}

// untilMergedRowsOf returns runID's committed rows of category.
func (h *holdAudit) untilMergedRowsOf(runID uuid.UUID, category string) []audit.ChainAppendParams {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, p := range h.appended {
		if p.RunID == runID && p.Category == category {
			out = append(out, p)
		}
	}
	return out
}

func newHoldAudit() *holdAudit { return &holdAudit{auditFake: &auditFake{stampSequence: true}} }

func (h *holdAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if h.beforeAppend != nil {
		h.beforeAppend()
	}
	h.appendMu.Lock()
	defer h.appendMu.Unlock()
	e, err := h.auditFake.AppendChained(ctx, p)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	e.Sequence = int64(len(h.appended))
	h.mu.Unlock()
	return e, nil
}

func (h *holdAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == CategoryRunDispatchHoldSet || category == CategoryRunDispatchHoldCleared {
		if h.holdListErr != nil {
			return nil, h.holdListErr
		}
		h.mu.Lock()
		h.holdReads++
		n := h.holdReads
		h.mu.Unlock()
		if h.holdListFailAfter > 0 && n > h.holdListFailAfter {
			return nil, errors.New("holdAudit: injected hold read error after the own-state read")
		}
	}
	return h.auditFake.ListForRunByCategory(ctx, runID, category)
}

// holdRows is the COMMITTED chain state: runID's hold rows, in append order.
func (h *holdAudit) holdRows(runID uuid.UUID) []audit.ChainAppendParams {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, p := range h.appended {
		if p.RunID == runID && (p.Category == CategoryRunDispatchHoldSet || p.Category == CategoryRunDispatchHoldCleared) {
			out = append(out, p)
		}
	}
	return out
}

// seed appends one hold row for runID BY CONSTRUCTION (never through the verb
// under test).
func (h *holdAudit) seed(t *testing.T, runID uuid.UUID, category, reason string) {
	t.Helper()
	action := runDispatchHoldActionSet
	if category == CategoryRunDispatchHoldCleared {
		action = runDispatchHoldActionClear
	}
	raw, _ := json.Marshal(runDispatchHoldAuditPayload{Action: action, Reason: reason, Actor: "github:seed"})
	if _, err := h.auditFake.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: category, Payload: raw,
	}); err != nil {
		t.Fatalf("seed %s: %v", category, err)
	}
}

type runHoldFixture struct {
	s   *Server
	rr  *orchestratorRepo
	aud *holdAudit
}

func newRunHoldFixture(t *testing.T) *runHoldFixture {
	t.Helper()
	f := &runHoldFixture{rr: newOrchestratorRepo(), aud: newHoldAudit()}
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.aud})
	// Some fixtures replace the server during setup. Drain the one they used.
	t.Cleanup(func() { f.s.waitHoldNotices() })
	return f
}

// childOf seeds a run decomposed from parent.
func (f *runHoldFixture) childOf(parent uuid.UUID) *run.Run {
	r := f.rr.seedRun()
	f.rr.mu.Lock()
	r.DecomposedFrom = &parent
	f.rr.mu.Unlock()
	return r
}

func (f *runHoldFixture) followUpOf(parent uuid.UUID) *run.Run {
	r := f.rr.seedRun()
	f.rr.mu.Lock()
	r.ParentRunID = &parent
	f.rr.mu.Unlock()
	return r
}

func (f *runHoldFixture) stage(runID uuid.UUID, typ run.StageType, state run.StageState) *run.Stage {
	st := f.rr.seedStage(runID, 0, state)
	f.rr.mu.Lock()
	st.Type = typ
	f.rr.mu.Unlock()
	return st
}

func (f *runHoldFixture) stageState(t *testing.T, id uuid.UUID) run.StageState {
	t.Helper()
	st, err := f.rr.GetStage(context.Background(), id)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	return st.State
}

func holdOperator(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"write:runs"},
	}))
}

// postHold calls the verb's handler directly with withID's identity.
func (f *runHoldFixture) postHold(t *testing.T, runID, body string, withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID+"/dispatch-hold", strings.NewReader(body))
	req.SetPathValue("run_id", runID)
	w := httptest.NewRecorder()
	if withID != nil {
		req = withID(req)
	}
	f.s.handleRunDispatchHold(w, req)
	return w
}

func decodeHoldResponse(t *testing.T, w *httptest.ResponseRecorder) runDispatchHoldResponse {
	t.Helper()
	var resp runDispatchHoldResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	return resp
}

// TestRunDispatchHold_SetAndClearAudited: set then clear each answer 200
// changed:true with an audit_sequence, and the chain READ after each call
// holds exactly the expected rows, reason and actor included.
func TestRunDispatchHold_SetAndClearAudited(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()

	w := f.postHold(t, r.ID.String(), `{"action":"set","reason":"wave 2 must wait for #5486"}`, holdOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	resp := decodeHoldResponse(t, w)
	if !resp.Changed || resp.AuditSequence == 0 || resp.DispatchHold == nil || resp.DispatchHold.Inherited ||
		resp.DispatchHold.HeldRunID != r.ID.String() || resp.DispatchHold.Reason != "wave 2 must wait for #5486" {
		t.Fatalf("set response = %+v / %+v", resp, resp.DispatchHold)
	}
	rows := f.aud.holdRows(r.ID)
	if len(rows) != 1 || rows[0].Category != CategoryRunDispatchHoldSet {
		t.Fatalf("chain after set = %+v, want one run_dispatch_hold_set", rows)
	}
	var p runDispatchHoldAuditPayload
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil || p.Reason != "wave 2 must wait for #5486" || p.Actor != "github:ops" || p.Action != "set" {
		t.Fatalf("set payload = %+v (%v)", p, err)
	}
	if rows[0].ActorSubject == nil || *rows[0].ActorSubject != "github:ops" || rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorUser {
		t.Fatalf("set actor = %v / %v", rows[0].ActorSubject, rows[0].ActorKind)
	}

	w = f.postHold(t, r.ID.String(), `{"action":"clear","reason":"predecessor integrated"}`, holdOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("clear = %d %s", w.Code, w.Body.String())
	}
	resp = decodeHoldResponse(t, w)
	if !resp.Changed || resp.AuditSequence == 0 || resp.DispatchHold != nil {
		t.Fatalf("clear response = %+v", resp)
	}
	rows = f.aud.holdRows(r.ID)
	if len(rows) != 2 || rows[1].Category != CategoryRunDispatchHoldCleared {
		t.Fatalf("chain after clear = %+v, want set then cleared", rows)
	}
	if err := json.Unmarshal(rows[1].Payload, &p); err != nil || p.Reason != "predecessor integrated" || p.Action != "clear" {
		t.Fatalf("clear payload = %+v (%v)", p, err)
	}
}

// TestRunDispatchHold_Refusals: one row per rung; each asserts status, code
// and that the committed chain gained no row.
func TestRunDispatchHold_Refusals(t *testing.T) {
	withIdent := func(id Identity) func(*http.Request) *http.Request {
		return func(req *http.Request) *http.Request {
			return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
		}
	}
	long := strings.Repeat("x", promoteReasonMax+1)
	type row struct {
		name     string
		body     string
		runID    func(f *runHoldFixture, r *run.Run) string
		withID   func(*http.Request) *http.Request
		setup    func(f *runHoldFixture, r *run.Run)
		noAudit  bool
		wantCode int
		wantErr  string
	}
	ok := `{"action":"set","reason":"hold it"}`
	self := func(_ *runHoldFixture, r *run.Run) string { return r.ID.String() }
	rows := []row{
		{name: "anonymous", body: ok, withID: nil, wantCode: http.StatusUnauthorized, wantErr: "authentication_required"},
		// The run-bound token carries write:runs, so no later rung refuses it.
		{name: "run-bound token", body: ok, wantCode: http.StatusForbidden, wantErr: "run_token_forbidden"},
		{name: "no write:runs", body: ok, withID: withIdent(Identity{Subject: "github:ro", TokenID: "tok-ro", Scopes: []string{"read:runs"}}),
			wantCode: http.StatusForbidden, wantErr: "insufficient_scope"},
		{name: "non-uuid run_id", body: ok, runID: func(*runHoldFixture, *run.Run) string { return "not-a-uuid" },
			wantCode: http.StatusBadRequest, wantErr: "validation_failed"},
		{name: "unknown action", body: `{"action":"pause","reason":"x"}`, wantCode: http.StatusBadRequest, wantErr: "validation_failed"},
		{name: "empty reason", body: `{"action":"set","reason":"   "}`, wantCode: http.StatusBadRequest, wantErr: "validation_failed"},
		{name: "over-1000-byte reason", body: `{"action":"set","reason":"` + long + `"}`, wantCode: http.StatusBadRequest, wantErr: "validation_failed"},
		{name: "unknown field", body: `{"action":"set","reason":"x","force":true}`, wantCode: http.StatusBadRequest, wantErr: "validation_failed"},
		{name: "trailing content", body: ok + `{}`, wantCode: http.StatusBadRequest, wantErr: "validation_failed"},
		{name: "missing run", body: ok, runID: func(*runHoldFixture, *run.Run) string { return uuid.NewString() },
			wantCode: http.StatusNotFound, wantErr: "run_not_found"},
		{name: "set on a terminal run", body: ok, setup: func(f *runHoldFixture, r *run.Run) {
			f.rr.mu.Lock()
			f.rr.runs[r.ID].State = run.StateCancelled
			f.rr.mu.Unlock()
		}, wantCode: http.StatusConflict, wantErr: "run_terminal"},
		{name: "nil audit repo", body: ok, noAudit: true, wantCode: http.StatusServiceUnavailable, wantErr: "dispatch_hold_unavailable"},
		{name: "failing append", body: ok, setup: func(f *runHoldFixture, _ *run.Run) { f.aud.appendErr = errors.New("chain down") },
			wantCode: http.StatusInternalServerError, wantErr: "dispatch_hold_failed"},
		{name: "own-state read error", body: ok, setup: func(f *runHoldFixture, _ *run.Run) { f.aud.holdListErr = errors.New("read down") },
			wantCode: http.StatusInternalServerError, wantErr: "dispatch_hold_failed"},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			if tc.noAudit {
				f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr})
			}
			r := f.rr.seedRun()
			if tc.setup != nil {
				tc.setup(f, r)
			}
			withID := tc.withID
			switch tc.name {
			case "run-bound token":
				withID = withIdent(Identity{Subject: "mcp:run:" + r.ID.String(), TokenID: "tok-run", Scopes: []string{"write:runs"}})
			case "anonymous":
				withID = nil
			default:
				if withID == nil {
					withID = holdOperator
				}
			}
			rid := self
			if tc.runID != nil {
				rid = tc.runID
			}
			w := f.postHold(t, rid(f, r), tc.body, withID)
			code, _ := decodeCampaignErrorDetails(t, w)
			if w.Code != tc.wantCode || code != tc.wantErr {
				t.Fatalf("= %d %s, want %d %s", w.Code, w.Body.String(), tc.wantCode, tc.wantErr)
			}
			if rows := f.aud.holdRows(r.ID); len(rows) != 0 {
				t.Fatalf("a refusal appended %d hold rows: %+v", len(rows), rows)
			}
		})
	}
}

// TestRunDispatchHold_IdempotentNoop: a second set and a clear-when-unheld
// answer changed:false and leave the COMMITTED chain row count unchanged.
func TestRunDispatchHold_IdempotentNoop(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	if w := f.postHold(t, r.ID.String(), `{"reason":"first"}`, holdOperator); w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
		t.Fatalf("first set (default action) = %d %s", w.Code, w.Body.String())
	}
	w := f.postHold(t, r.ID.String(), `{"action":"set","reason":"again"}`, holdOperator)
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || resp.Changed || resp.AuditSequence != 0 || resp.DispatchHold == nil || resp.DispatchHold.Reason != "first" {
		t.Fatalf("second set = %d %+v", w.Code, resp)
	}
	if n := len(f.aud.holdRows(r.ID)); n != 1 {
		t.Fatalf("chain rows after a second set = %d, want 1", n)
	}

	other := f.rr.seedRun()
	w = f.postHold(t, other.ID.String(), `{"action":"clear","reason":"nothing held"}`, holdOperator)
	resp = decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || resp.Changed || resp.DispatchHold != nil {
		t.Fatalf("clear-when-unheld = %d %+v", w.Code, resp)
	}
	if n := len(f.aud.holdRows(other.ID)); n != 0 {
		t.Fatalf("chain rows after a clear-when-unheld = %d, want 0", n)
	}
}

// TestRunDispatchHold_ClearInheritedIsNoop: clearing a child that inherits a
// parent's hold changes nothing and says which run holds it.
func TestRunDispatchHold_ClearInheritedIsNoop(t *testing.T) {
	f := newRunHoldFixture(t)
	parent := f.rr.seedRun()
	child := f.childOf(parent.ID)
	f.aud.seed(t, parent.ID, CategoryRunDispatchHoldSet, "parent hold")
	w := f.postHold(t, child.ID.String(), `{"action":"clear","reason":"try the child"}`, holdOperator)
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || resp.Changed || resp.DispatchHold == nil || !resp.DispatchHold.Inherited ||
		resp.DispatchHold.HeldRunID != parent.ID.String() {
		t.Fatalf("clear child = %d %+v / %+v", w.Code, resp, resp.DispatchHold)
	}
	if n := len(f.aud.holdRows(child.ID)); n != 0 {
		t.Fatalf("child chain rows = %d, want 0", n)
	}
}

// TestRunDispatchHold_PostActReadFailureReportsUnavailable: the append
// committed but the effective-hold re-read failed. The verb answers 200
// changed:true with the row's audit_sequence and dispatch_hold_unavailable,
// never a 500 (which the client reads as "nothing recorded"), and exactly
// one row is committed.
func TestRunDispatchHold_PostActReadFailureReportsUnavailable(t *testing.T) {
	check := func(t *testing.T, f *runHoldFixture, runID uuid.UUID, body string, before int, wantCategory string) {
		t.Helper()
		w := f.postHold(t, runID.String(), body, holdOperator)
		if w.Code != http.StatusOK {
			t.Fatalf("= %d %s, want 200", w.Code, w.Body.String())
		}
		resp := decodeHoldResponse(t, w)
		if !resp.Changed || resp.AuditSequence == 0 || !resp.DispatchHoldUnavailable || resp.DispatchHold != nil {
			t.Fatalf("response = %+v; want changed, a non-zero audit_sequence, dispatch_hold_unavailable and no dispatch_hold", resp)
		}
		rows := f.aud.holdRows(runID)
		if len(rows) != before+1 || rows[len(rows)-1].Category != wantCategory {
			t.Fatalf("chain = %+v; want exactly one new %s row", rows, wantCategory)
		}
	}
	t.Run("set, hold re-read fails", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		// The set's until_merged pre-evaluation and its own-state pre-check
		// each read the two hold categories; the post-act re-read then fails.
		f.aud.holdListFailAfter = 4
		check(t, f, r.ID, `{"action":"set","reason":"hold"}`, 0, CategoryRunDispatchHoldSet)
	})
	t.Run("clear on a child, ancestor re-read fails", func(t *testing.T) {
		f := newRunHoldFixture(t)
		p := f.rr.seedRun()
		c := f.childOf(p.ID)
		f.aud.seed(t, c.ID, CategoryRunDispatchHoldSet, "child hold")
		f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: &holdGetRunErrRepo{orchestratorRepo: f.rr, failID: p.ID}, AuditRepo: f.aud})
		check(t, f, c.ID, `{"action":"clear","reason":"release"}`, 1, CategoryRunDispatchHoldCleared)
	})
}

// TestRunDispatchHold_ConcurrentSetsOneEpisode (E4, #4762; replaces the
// pre-#4762 latest-row-decides race): 16 simultaneous sets all pass the
// out-of-lock own-state pre-check (a barrier before the guarded append), and
// the in-lock guard lets exactly one append. The chain holds ONE set row and
// every other caller reads changed:false.
func TestRunDispatchHold_ConcurrentSetsOneEpisode(t *testing.T) {
	const n = 16
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	var arrived sync.WaitGroup
	arrived.Add(n)
	release := make(chan struct{})
	go func() { arrived.Wait(); close(release) }()
	f.aud.beforeAppend = func() {
		arrived.Done()
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	}
	var wg sync.WaitGroup
	got := make([]*httptest.ResponseRecorder, n)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = f.postHold(t, r.ID.String(), fmt.Sprintf(`{"action":"set","reason":"set %d"}`, i), holdOperator)
		}()
	}
	wg.Wait()
	f.aud.beforeAppend = nil
	changed := 0
	for i, w := range got {
		if w.Code != http.StatusOK {
			t.Fatalf("set %d = %d %s", i, w.Code, w.Body.String())
		}
		if decodeHoldResponse(t, w).Changed {
			changed++
		}
	}
	rows := f.aud.holdRows(r.ID)
	if len(rows) != 1 || changed != 1 {
		t.Fatalf("chain = %d set rows, %d changed:true responses; want exactly one of each", len(rows), changed)
	}
}

// TestRunDispatchHold_ManualClearRacingReSetLeavesReSetHeld (E1): the clear
// observes S1; the hook, firing before the clear's guard, appends a clear of
// S1 and a new set S2. The guard refuses (S1 no longer active): 200
// changed:false naming S2, S2 still held, and no extra cleared row.
func TestRunDispatchHold_ManualClearRacingReSetLeavesReSetHeld(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	s1 := f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set", Reason: "S1", Actor: "github:seed"})
	var s2 int64
	f.aud.untilMergedArmHook(CategoryRunDispatchHoldCleared, func() {
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldCleared, runDispatchHoldAuditPayload{Action: "clear", Reason: "racer", Actor: "github:racer", ClearsSetSequence: s1})
		s2 = f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set", Reason: "S2", Actor: "github:racer"})
	})
	w := f.postHold(t, r.ID.String(), `{"action":"clear","reason":"release S1"}`, holdOperator)
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || resp.Changed || resp.DispatchHold == nil || resp.DispatchHold.AuditSequence != s2 || resp.DispatchHold.Reason != "S2" {
		t.Fatalf("racing clear = %d %+v / %+v; want changed:false naming S2 (seq %d)", w.Code, resp, resp.DispatchHold, s2)
	}
	if hold, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil || hold == nil || hold.AuditSequence != s2 {
		t.Fatalf("after the race hold = %+v (%v); want S2 held", hold, err)
	}
	if n := len(f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldCleared)); n != 1 {
		t.Fatalf("cleared rows = %d, want only the racer's one", n)
	}
}

// TestRunDispatchHold_ClearStampsObservedSetSequence (E2).
func TestRunDispatchHold_ClearStampsObservedSetSequence(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	f.aud.untilMergedSeedPayload(t, uuid.New(), CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set"}) // offset sequences
	s1 := f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set", Reason: "S1"})
	if w := f.postHold(t, r.ID.String(), `{"action":"clear","reason":"release"}`, holdOperator); w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
		t.Fatalf("clear = %d %s", w.Code, w.Body.String())
	}
	rows := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldCleared)
	var p runDispatchHoldAuditPayload
	if len(rows) != 1 || json.Unmarshal(rows[0].Payload, &p) != nil || p.ClearsSetSequence != s1 {
		t.Fatalf("cleared rows = %+v (payload %+v); want one stamped clears_set_sequence %d", rows, p, s1)
	}
}

// TestRunDispatchHold_LegacyClearRowsStillLatestWins (E3): a legacy cleared
// row (no clears_set_sequence) after S ends S; one before S does not; a
// stamped clear for an OLDER set never ends a newer one.
func TestRunDispatchHold_LegacyClearRowsStillLatestWins(t *testing.T) {
	legacyClear := runDispatchHoldAuditPayload{Action: "clear", Reason: "legacy"}
	set := runDispatchHoldAuditPayload{Action: "set", Reason: "S"}
	t.Run("legacy clear after S ends it", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet, set)
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldCleared, legacyClear)
		if hold, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil || hold != nil {
			t.Fatalf("hold = %+v (%v); want not held", hold, err)
		}
	})
	t.Run("legacy clear before S does not", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldCleared, legacyClear)
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet, set)
		if hold, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil || hold == nil {
			t.Fatalf("hold = %+v (%v); want held", hold, err)
		}
	})
	t.Run("stamped clear of an older set does not end a newer one", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		s1 := f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet, set)
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldCleared, legacyClear)
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet, set)
		f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldCleared, runDispatchHoldAuditPayload{Action: "clear", ClearsSetSequence: s1})
		if hold, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil || hold == nil {
			t.Fatalf("hold = %+v (%v); want the newer set held", hold, err)
		}
	})
}

// untilMergedNoGuardRepo hides audit.GuardedChainAppender: only the
// Repository method set is promoted.
type untilMergedNoGuardRepo struct{ audit.Repository }

// TestRunDispatchHold_GuardedAppendUnavailableFailsClosed (E5): without the
// atomic guarded append, set and clear answer 503 and append nothing.
func TestRunDispatchHold_GuardedAppendUnavailableFailsClosed(t *testing.T) {
	for _, body := range []string{`{"action":"set","reason":"hold"}`, `{"action":"clear","reason":"release"}`} {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		if strings.Contains(body, "clear") {
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "held")
		}
		before := len(f.aud.holdRows(r.ID))
		f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: untilMergedNoGuardRepo{f.aud}})
		w := f.postHold(t, r.ID.String(), body, holdOperator)
		code, _ := decodeCampaignErrorDetails(t, w)
		if w.Code != http.StatusServiceUnavailable || code != runDispatchHoldCodeUnavailable ||
			!strings.Contains(decodeCampaignErrorMessage(t, w), "atomic guarded append") {
			t.Fatalf("%s = %d %s; want 503 dispatch_hold_unavailable naming the missing append", body, w.Code, w.Body.String())
		}
		if n := len(f.aud.holdRows(r.ID)); n != before {
			t.Fatalf("%s appended %d rows without the guarded capability", body, n-before)
		}
	}
}

// TestRunDispatchHold_ClearAllowedOnTerminalRun: clear is always allowed, so
// a hold left on a run that went terminal can still be released.
func TestRunDispatchHold_ClearAllowedOnTerminalRun(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "held")
	f.rr.mu.Lock()
	f.rr.runs[r.ID].State = run.StateCancelled
	f.rr.mu.Unlock()
	w := f.postHold(t, r.ID.String(), `{"action":"clear","reason":"release"}`, holdOperator)
	if w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
		t.Fatalf("clear on terminal = %d %s", w.Code, w.Body.String())
	}
}

// TestResolveRunDispatchHold_Ancestry: one row per resolver mode.
func TestResolveRunDispatchHold_Ancestry(t *testing.T) {
	ctx := context.Background()
	type result struct {
		held      bool
		inherited bool
		heldRun   uuid.UUID
		err       bool
	}
	check := func(t *testing.T, f *runHoldFixture, target *run.Run, want result) {
		t.Helper()
		got, err := f.s.resolveRunDispatchHold(ctx, target)
		if (err != nil) != want.err {
			t.Fatalf("err = %v, want err %v", err, want.err)
		}
		if (got != nil) != want.held {
			t.Fatalf("hold = %+v, want held %v", got, want.held)
		}
		if got != nil && (got.Inherited != want.inherited || got.HeldRunID != want.heldRun.String()) {
			t.Fatalf("hold = %+v, want inherited %v held_run_id %s", got, want.inherited, want.heldRun)
		}
	}
	t.Run("own hold", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "own")
		check(t, f, r, result{held: true, heldRun: r.ID})
	})
	t.Run("inherited through DecomposedFrom", func(t *testing.T) {
		f := newRunHoldFixture(t)
		p := f.rr.seedRun()
		c := f.childOf(p.ID)
		f.aud.seed(t, p.ID, CategoryRunDispatchHoldSet, "parent")
		check(t, f, c, result{held: true, inherited: true, heldRun: p.ID})
	})
	t.Run("inherited through ParentRunID", func(t *testing.T) {
		f := newRunHoldFixture(t)
		p := f.rr.seedRun()
		c := f.followUpOf(p.ID)
		f.aud.seed(t, p.ID, CategoryRunDispatchHoldSet, "predecessor")
		check(t, f, c, result{held: true, inherited: true, heldRun: p.ID})
	})
	t.Run("latest wins: set clear set is held", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "1")
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, "2")
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "3")
		check(t, f, r, result{held: true, heldRun: r.ID})
	})
	t.Run("latest wins: set clear is not held", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "1")
		f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, "2")
		check(t, f, r, result{})
	})
	t.Run("missing parent decides on the runs read", func(t *testing.T) {
		f := newRunHoldFixture(t)
		c := f.childOf(uuid.New())
		check(t, f, c, result{})
		f.aud.seed(t, c.ID, CategoryRunDispatchHoldSet, "own")
		check(t, f, c, result{held: true, heldRun: c.ID})
	})
	t.Run("cycle stops", func(t *testing.T) {
		f := newRunHoldFixture(t)
		a := f.rr.seedRun()
		b := f.childOf(a.ID)
		f.rr.mu.Lock()
		f.rr.runs[a.ID].DecomposedFrom = &b.ID
		f.rr.mu.Unlock()
		check(t, f, b, result{})
	})
	t.Run("depth: 8 hops held, 9 hops not", func(t *testing.T) {
		f := newRunHoldFixture(t)
		chain := []*run.Run{f.rr.seedRun()}
		for range maxCampaignAncestorDepth + 1 {
			chain = append(chain, f.childOf(chain[len(chain)-1].ID))
		}
		leaf := chain[len(chain)-1] // 9 hops below chain[0]
		f.aud.seed(t, chain[0].ID, CategoryRunDispatchHoldSet, "root")
		check(t, f, leaf, result{})
		check(t, f, chain[maxCampaignAncestorDepth], result{held: true, inherited: true, heldRun: chain[0].ID}) // exactly 8 hops
	})
	t.Run("audit read error is returned", func(t *testing.T) {
		f := newRunHoldFixture(t)
		r := f.rr.seedRun()
		f.aud.holdListErr = errors.New("read down")
		check(t, f, r, result{err: true})
	})
	t.Run("ancestor read error is returned", func(t *testing.T) {
		f := newRunHoldFixture(t)
		p := f.rr.seedRun()
		c := f.childOf(p.ID)
		f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: &holdGetRunErrRepo{orchestratorRepo: f.rr, failID: p.ID}, AuditRepo: f.aud})
		check(t, f, c, result{err: true})
	})
	t.Run("nil audit repo is inert", func(t *testing.T) {
		f := newRunHoldFixture(t)
		f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr})
		check(t, f, f.rr.seedRun(), result{})
	})
}

// TestHostDispatch_RunDispatchHoldRefusesMarker: one row per stage type. A
// held run's marker answers 409 run_dispatch_held with the held run and
// reason in details, the stage re-reads its pre-call state and the slot store
// saw no Admit. Without the guard the fixture's CAS admits (dispatched).
func TestHostDispatch_RunDispatchHoldRefusesMarker(t *testing.T) {
	for _, typ := range []run.StageType{run.StageTypePlan, run.StageTypeImplement, run.StageTypeAcceptance} {
		t.Run(string(typ), func(t *testing.T) {
			f := newRunHoldFixture(t)
			store := &countingAdmitStore{}
			f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.aud, Concurrency: store})
			r := f.rr.seedRun()
			st := f.stage(r.ID, typ, run.StageStateAwaitingHostDispatch)
			f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "operator says wait")
			w := postHostDispatch(t, f.s, r.ID, st.ID, withHostDispatchOperator)
			code, details := decodeCampaignErrorDetails(t, w)
			if w.Code != http.StatusConflict || code != "run_dispatch_held" {
				t.Fatalf("marker = %d %s, want 409 run_dispatch_held", w.Code, w.Body.String())
			}
			if details["held_run_id"] != r.ID.String() || details["inherited"] != false || details["reason"] != "operator says wait" ||
				details["stage_id"] != st.ID.String() {
				t.Fatalf("details = %v", details)
			}
			if strings.Contains(decodeCampaignErrorMessage(t, w), "operator says wait") {
				t.Fatal("the refusal message embeds the operator's free-text reason; it must stay a data field")
			}
			if got := f.stageState(t, st.ID); got != run.StageStateAwaitingHostDispatch {
				t.Fatalf("stage = %s after refusal, want awaiting_host_dispatch", got)
			}
			if n := store.count(); n != 0 {
				t.Fatalf("slot Admit calls = %d, want 0", n)
			}
		})
	}
}

// TestHostDispatch_RunDispatchHoldInheritedByDecomposedChild: a wave-2 child
// stage of a held parent is refused with inherited true. The set row lives
// ONLY on the parent's chain.
func TestHostDispatch_RunDispatchHoldInheritedByDecomposedChild(t *testing.T) {
	f := newRunHoldFixture(t)
	parent := f.rr.seedRun()
	child := f.childOf(parent.ID)
	st := f.stage(child.ID, run.StageTypePlan, run.StageStatePending)
	f.aud.seed(t, parent.ID, CategoryRunDispatchHoldSet, "parent hold")
	w := postHostDispatch(t, f.s, child.ID, st.ID, withHostDispatchOperator)
	code, details := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusConflict || code != "run_dispatch_held" || details["inherited"] != true ||
		details["held_run_id"] != parent.ID.String() || details["run_id"] != child.ID.String() {
		t.Fatalf("child marker = %d %s", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStatePending {
		t.Fatalf("child stage = %s, want pending", got)
	}
}

// TestHostDispatch_RunDispatchHoldClearReadmits: after a clear the same
// marker answers 200 transitioned:true and the stage reads dispatched.
func TestHostDispatch_RunDispatchHoldClearReadmits(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	st := f.stage(r.ID, run.StageTypePlan, run.StageStatePending)
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "hold")
	if w := postHostDispatch(t, f.s, r.ID, st.ID, withHostDispatchOperator); w.Code != http.StatusConflict {
		t.Fatalf("held marker = %d %s, want 409", w.Code, w.Body.String())
	}
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldCleared, "release")
	w := postHostDispatch(t, f.s, r.ID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK || !decodeHostDispatch(t, w).Transitioned {
		t.Fatalf("marker after clear = %d %s, want 200 transitioned", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStateDispatched {
		t.Fatalf("stage = %s after clear, want dispatched", got)
	}
}

// TestHostDispatch_RunDispatchHoldReadFailsClosed: a hold read error answers
// 500 dependency_check_failed and the stage is unchanged.
func TestHostDispatch_RunDispatchHoldReadFailsClosed(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	st := f.stage(r.ID, run.StageTypePlan, run.StageStatePending)
	f.aud.holdListErr = errors.New("chain read down")
	w := postHostDispatch(t, f.s, r.ID, st.ID, withHostDispatchOperator)
	code, _ := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusInternalServerError || code != "dependency_check_failed" {
		t.Fatalf("marker = %d %s, want 500 dependency_check_failed", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStatePending {
		t.Fatalf("stage = %s, want pending", got)
	}
}

// TestHostDispatch_RunDispatchHoldQueuedWaiterRePostRefused (#4826): an
// implement stage left at awaiting_host_dispatch by a queued slot (the queue
// row never moves the stage) is refused on its re-POST BEFORE Admit. The
// unheld control proves the fixture reaches Admit.
func TestHostDispatch_RunDispatchHoldQueuedWaiterRePostRefused(t *testing.T) {
	for _, tc := range []struct {
		name       string
		held       bool
		wantCode   int
		wantAdmits int
	}{
		{"held", true, http.StatusConflict, 0},
		{"not held", false, http.StatusInternalServerError, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			store := &countingAdmitStore{}
			f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.aud, Concurrency: store})
			r := f.rr.seedRun()
			st := f.stage(r.ID, run.StageTypeImplement, run.StageStateAwaitingHostDispatch)
			if tc.held {
				f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "hold the waiter")
			}
			w := postHostDispatch(t, f.s, r.ID, st.ID, withHostDispatchOperator)
			if w.Code != tc.wantCode {
				t.Fatalf("re-POST = %d %s, want %d", w.Code, w.Body.String(), tc.wantCode)
			}
			if n := store.count(); n != tc.wantAdmits {
				t.Fatalf("Admit calls = %d, want %d", n, tc.wantAdmits)
			}
		})
	}
}

// TestHostDispatch_RunDispatchHoldDispatchedArmUnaffected: the idempotent
// dispatched arm still answers 200 transitioned:false under a hold.
func TestHostDispatch_RunDispatchHoldDispatchedArmUnaffected(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	st := f.stage(r.ID, run.StageTypePlan, run.StageStateDispatched)
	f.aud.seed(t, r.ID, CategoryRunDispatchHoldSet, "hold")
	w := postHostDispatch(t, f.s, r.ID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK || decodeHostDispatch(t, w).Transitioned {
		t.Fatalf("dispatched arm = %d %s, want 200 transitioned:false", w.Code, w.Body.String())
	}
}

// TestRunDispatchHold_EndToEndParentHoldsChildMarker drives server.New over
// HTTP with real bearer tokens: request -> handler -> audit persistence ->
// resolver -> marker -> GET projection, then the clear readmits.
func TestRunDispatchHold_EndToEndParentHoldsChildMarker(t *testing.T) {
	rr := newOrchestratorRepo()
	aud := newHoldAudit()
	tokens := newFakeTokenRepo()
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, AuditRepo: aud, APITokenRepo: tokens})
	tok, err := tokens.Issue(context.Background(), "github:ops", []string{"read:runs", "write:runs"})
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok.PlainText)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}
	parent := rr.seedRun()
	child := rr.seedRun()
	rr.mu.Lock()
	child.DecomposedFrom = &parent.ID
	rr.mu.Unlock()
	wave2 := rr.seedStage(child.ID, 0, run.StageStatePending)
	marker := "/v0/runs/" + child.ID.String() + "/stages/" + wave2.ID.String() + "/host-dispatch"

	if w := do(http.MethodPost, "/v0/runs/"+parent.ID.String()+"/dispatch-hold", `{"action":"set","reason":"park wave 2"}`); w.Code != http.StatusOK {
		t.Fatalf("set over HTTP = %d %s", w.Code, w.Body.String())
	}
	w := do(http.MethodGet, "/v0/runs/"+child.ID.String(), "")
	var got runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("GET child = %d %s (%v)", w.Code, w.Body.String(), err)
	}
	if got.DispatchHold == nil || !got.DispatchHold.Inherited || got.DispatchHold.HeldRunID != parent.ID.String() || got.DispatchHold.Reason != "park wave 2" {
		t.Fatalf("GET child dispatch_hold = %+v", got.DispatchHold)
	}
	w = do(http.MethodPost, marker, "")
	if code, _ := decodeCampaignErrorDetails(t, w); w.Code != http.StatusConflict || code != "run_dispatch_held" {
		t.Fatalf("held child marker = %d %s", w.Code, w.Body.String())
	}
	if st, _ := rr.GetStage(context.Background(), wave2.ID); st.State != run.StageStatePending {
		t.Fatalf("held child stage = %s, want pending", st.State)
	}
	if rows := aud.holdRows(parent.ID); len(rows) != 1 || rows[0].Category != CategoryRunDispatchHoldSet {
		t.Fatalf("parent chain = %+v, want one set row", rows)
	}
	if rows := aud.holdRows(child.ID); len(rows) != 0 {
		t.Fatalf("child chain = %+v, want none", rows)
	}
	if w := do(http.MethodPost, "/v0/runs/"+parent.ID.String()+"/dispatch-hold", `{"action":"clear","reason":"wave 1 integrated"}`); w.Code != http.StatusOK {
		t.Fatalf("clear over HTTP = %d %s", w.Code, w.Body.String())
	}
	w = do(http.MethodPost, marker, "")
	if w.Code != http.StatusOK || !decodeHostDispatch(t, w).Transitioned {
		t.Fatalf("marker after clear = %d %s, want 200 transitioned", w.Code, w.Body.String())
	}
	if st, _ := rr.GetStage(context.Background(), wave2.ID); st.State != run.StageStateDispatched {
		t.Fatalf("child stage after clear = %s, want dispatched", st.State)
	}
}

// runDispatchHoldDocumentedCodes is every code the verb and the marker guard
// answer; the openapi operation must name each.
var runDispatchHoldDocumentedCodes = []string{
	"authentication_required", "run_token_forbidden", "insufficient_scope", "validation_failed",
	runDispatchHoldCodeUnavailable, "run_not_found", runDispatchHoldCodeTerminal, runDispatchHoldCodeFailed,
}

// TestOpenAPI_RunDispatchHoldRouteDocumented pins the route, its refusal
// codes, the RunDispatchHoldFull schema, the run fields, the awaiting block field
// and reason, and run_dispatch_held on the host-dispatch marker.
func TestOpenAPI_RunDispatchHoldRouteDocumented(t *testing.T) {
	doc, _ := escapeOpenAPIDoc(t)
	op := escapeMapAt(t, doc, "paths", "/v0/runs/{run_id}/dispatch-hold", "post")
	if op["operationId"] != "setRunDispatchHold" {
		t.Errorf("docs/api/v0.openapi.yaml: dispatch-hold operationId = %v, want setRunDispatchHold", op["operationId"])
	}
	opYAML, _ := yaml.Marshal(op)
	for _, code := range runDispatchHoldDocumentedCodes {
		if !strings.Contains(string(opYAML), code) {
			t.Errorf("docs/api/v0.openapi.yaml POST /v0/runs/{run_id}/dispatch-hold does not name code %q", code)
		}
	}
	schemas := escapeMapAt(t, doc, "components", "schemas")
	// RunDispatchHold is a oneOf since #6198; the visible payload's fields
	// live on its RunDispatchHoldFull branch.
	hold := escapeMapAt(t, schemas, "RunDispatchHoldFull", "properties")
	for _, field := range []string{"held_run_id", "inherited", "reason", "held_by", "held_at", "audit_sequence"} {
		if _, ok := hold[field]; !ok {
			t.Errorf("docs/api/v0.openapi.yaml RunDispatchHoldFull is missing %q (runDispatchHoldPayload)", field)
		}
	}
	req := escapeMapAt(t, schemas, "RunDispatchHoldRequest")
	if req["additionalProperties"] != false {
		t.Error("docs/api/v0.openapi.yaml RunDispatchHoldRequest must set additionalProperties: false (strict decode)")
	}
	runProps := escapeMapAt(t, schemas, "Run", "properties")
	for _, field := range []string{"dispatch_hold", "dispatch_hold_unavailable"} {
		if _, ok := runProps[field]; !ok {
			t.Errorf("docs/api/v0.openapi.yaml Run is missing %q (runResponse)", field)
		}
	}
	awaiting := escapeMapAt(t, schemas, "CampaignItemAwaiting")
	if _, ok := escapeMapAt(t, awaiting, "properties")["dispatch_hold"]; !ok {
		t.Error("docs/api/v0.openapi.yaml CampaignItemAwaiting is missing dispatch_hold")
	}
	awaitingYAML, _ := yaml.Marshal(awaiting)
	if !strings.Contains(string(awaitingYAML), awaitingReasonDispatchHeld) {
		t.Errorf("docs/api/v0.openapi.yaml CampaignItemAwaiting does not name reason %q", awaitingReasonDispatchHeld)
	}
	marker := escapeMapAt(t, doc, "paths", "/v0/runs/{run_id}/stages/{stage_id}/host-dispatch", "post")
	markerYAML, _ := yaml.Marshal(marker)
	if !strings.Contains(string(markerYAML), runDispatchHoldCodeHeld) {
		t.Errorf("docs/api/v0.openapi.yaml host-dispatch marker does not name %q", runDispatchHoldCodeHeld)
	}
}

// --- #5714 slice 3: expiry, renew, CAS, supersede, repair, refusal dedupe ---

// holdSupersedeOperatorAgent is a delegated operator-agent identity.
func holdSupersedeOperatorAgent(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: "operator-agent/ops", TokenID: "tok-oa", Scopes: []string{"write:runs"},
	}))
}

// holdSupersedeClock pins f.s.nowFunc to a settable, mutex-guarded clock: a
// detached notice delivery reads it while the test moves it.
func holdSupersedeClock(f *runHoldFixture, at time.Time) *testClock {
	c := &testClock{t: at}
	f.s.nowFunc = c.now
	return c
}

// holdClockSet moves c to at under its lock.
func holdClockSet(c *testClock, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = at
}

// holdSupersedeSeedWatch seeds a watch-set row on runID BY CONSTRUCTION with
// an expiry, returning its sequence.
func holdSupersedeSeedWatch(t *testing.T, f *runHoldFixture, runID uuid.UUID, expires time.Time) int64 {
	t.Helper()
	p := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: "watch: wave conflicts", Actor: "watch/o/r"}
	p.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: "seat-1", SeatGeneration: 1, DelayThresholdMinutes: 60, DelayKey: "lineage:" + runID.String()}
	p.ExpiresAt = &expires
	p.EvidencePaths = []string{"p/x.go"}
	return f.aud.untilMergedSeedPayload(t, runID, CategoryRunDispatchHoldSet, p)
}

// holdSupersedeClears returns runID's committed cleared payloads.
func holdSupersedeClears(t *testing.T, f *runHoldFixture, runID uuid.UUID) []runDispatchHoldAuditPayload {
	t.Helper()
	var out []runDispatchHoldAuditPayload
	for _, row := range f.aud.untilMergedRowsOf(runID, CategoryRunDispatchHoldCleared) {
		var p runDispatchHoldAuditPayload
		if err := json.Unmarshal(row.Payload, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// G1/G2: past its expiry an episode reads NOT held on the pure projection,
// which writes nothing; the write-capable resolver commits exactly one
// {release expired} system clear, and a second read adds none.
func TestDispatchHold_ExpiredEpisodeIsNotHeld(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	now := holdSupersedeClock(f, base)
	setSeq := holdSupersedeSeedWatch(t, f, r.ID, base.Add(30*time.Minute))
	if hold, err := f.s.projectRunDispatchHold(context.Background(), r); err != nil || hold == nil {
		t.Fatalf("before expiry: hold = %+v, %v; want held", hold, err)
	}
	holdClockSet(now, base.Add(31*time.Minute))
	if hold, err := f.s.projectRunDispatchHold(context.Background(), r); err != nil || hold != nil {
		t.Fatalf("pure projection after expiry = %+v, %v; want not held", hold, err)
	}
	if n := len(holdSupersedeClears(t, f, r.ID)); n != 0 {
		t.Fatalf("pure projection wrote %d cleared rows; want 0", n)
	}
	for i := 0; i < 2; i++ {
		if hold, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil || hold != nil {
			t.Fatalf("resolver after expiry = %+v, %v; want not held", hold, err)
		}
	}
	f.s.bgHoldNotices.Wait()
	clears := holdSupersedeClears(t, f, r.ID)
	if len(clears) != 1 || clears[0].Release != dispatchHoldReleaseExpired || clears[0].ClearsSetSequence != setSeq ||
		clears[0].Actor != runDispatchHoldSystemActor || clears[0].ClearedSetterKind != dispatchHoldSetterWatch {
		t.Fatalf("cleared rows = %+v; want one {release expired, clears %d, actor system}", clears, setSeq)
	}
}

// G3: a set that lands between the release's read and its guarded append is
// never ended by the stale expiry release.
func TestDispatchHold_ExpiryReleaseEndsOnlyItsEpisode(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	now := holdSupersedeClock(f, base)
	holdSupersedeSeedWatch(t, f, r.ID, base.Add(time.Minute))
	holdClockSet(now, base.Add(2*time.Minute))
	var s2 int64
	f.aud.untilMergedArmHook(CategoryRunDispatchHoldCleared, func() {
		s2 = f.aud.untilMergedSeedPayload(t, r.ID, CategoryRunDispatchHoldSet,
			runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: "new", Actor: "github:ops"})
	})
	hold, err := f.s.resolveRunDispatchHold(context.Background(), r)
	if err != nil || hold == nil || hold.AuditSequence != s2 {
		t.Fatalf("hold = %+v, %v; want S2 (%d) active", hold, err, s2)
	}
	if n := len(holdSupersedeClears(t, f, r.ID)); n != 0 {
		t.Fatalf("cleared rows = %d; want 0 (the stale release must not commit)", n)
	}
}

// G4-G7: renewal refuses a reused reason and a shortening, replaces the
// expiry from now, and a stale episode_sequence is a changed:false no-op.
func TestDispatchHold_RenewRules(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	now := holdSupersedeClock(f, base)
	w := f.postHold(t, r.ID.String(), `{"action":"set","reason":"r1","expires_in_minutes":60}`, holdOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	seq := decodeHoldResponse(t, w).AuditSequence
	body := func(reason string, mins int, ep int64) string {
		return fmt.Sprintf(`{"action":"renew","reason":%q,"expires_in_minutes":%d,"episode_sequence":%d}`, reason, mins, ep)
	}
	for _, tc := range []struct {
		name, body, code string
	}{
		{"reused reason", body("r1", 90, seq), dispatchHoldCodeReasonNotFresh},
		{"shortens", body("r2", 30, seq), dispatchHoldCodeRenewShortens},
	} {
		w := f.postHold(t, r.ID.String(), tc.body, holdOperator)
		code, _ := decodeCampaignErrorDetails(t, w)
		if w.Code != http.StatusConflict || code != tc.code {
			t.Fatalf("%s = %d %s; want 409 %s", tc.name, w.Code, w.Body.String(), tc.code)
		}
		if n := len(f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldRenewed)); n != 0 {
			t.Fatalf("%s committed %d renewed rows", tc.name, n)
		}
	}
	w = f.postHold(t, r.ID.String(), body("r2", 90, seq+100), holdOperator)
	if resp := decodeHoldResponse(t, w); w.Code != http.StatusOK || resp.Changed {
		t.Fatalf("stale episode_sequence = %d %s; want 200 changed:false", w.Code, w.Body.String())
	}
	holdClockSet(now, base.Add(10*time.Minute))
	w = f.postHold(t, r.ID.String(), body("r2", 90, seq), holdOperator)
	resp := decodeHoldResponse(t, w)
	want := base.Add(100 * time.Minute)
	if w.Code != http.StatusOK || !resp.Changed || resp.DispatchHold == nil || resp.DispatchHold.ExpiresAt == nil || !resp.DispatchHold.ExpiresAt.Equal(want) {
		t.Fatalf("renew = %d %s; want changed with expires_at %v", w.Code, w.Body.String(), want)
	}
}

// G8: a renewal whose pre-check passed but whose episode lapsed before the
// guarded append is refused in the lock and commits nothing.
func TestDispatchHold_RenewAfterExpiryInLockRefused(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	now := holdSupersedeClock(f, base)
	w := f.postHold(t, r.ID.String(), `{"action":"set","reason":"r1","expires_in_minutes":5}`, holdOperator)
	seq := decodeHoldResponse(t, w).AuditSequence
	holdRenewBeforeCommit = func() { holdClockSet(now, base.Add(6*time.Minute)) }
	t.Cleanup(func() { holdRenewBeforeCommit = nil })
	w = f.postHold(t, r.ID.String(), fmt.Sprintf(`{"action":"renew","reason":"r2","expires_in_minutes":60,"episode_sequence":%d}`, seq), holdOperator)
	code, _ := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusConflict || code != dispatchHoldCodeExpired {
		t.Fatalf("renew = %d %s; want 409 %s", w.Code, w.Body.String(), dispatchHoldCodeExpired)
	}
	if n := len(f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldRenewed)); n != 0 {
		t.Fatalf("renewed rows = %d; want 0", n)
	}
}

// G9 / G14 / G17: an operator agent may not renew or clear a watch-protected
// episode; each refusal records ONE clear_refused row per (set, actor, code).
func TestDispatchHold_OperatorAgentRefusedOnWatchEpisode(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	holdSupersedeClock(f, base)
	seq := holdSupersedeSeedWatch(t, f, r.ID, base.Add(time.Hour))
	for i := 0; i < 3; i++ {
		w := f.postHold(t, r.ID.String(), `{"action":"clear","reason":"go"}`, holdSupersedeOperatorAgent)
		code, _ := decodeCampaignErrorDetails(t, w)
		if w.Code != http.StatusForbidden || code != dispatchHoldCodeClearForbidden {
			t.Fatalf("clear = %d %s; want 403 %s", w.Code, w.Body.String(), dispatchHoldCodeClearForbidden)
		}
	}
	w := f.postHold(t, r.ID.String(), fmt.Sprintf(`{"action":"renew","reason":"more","expires_in_minutes":120,"episode_sequence":%d}`, seq), holdSupersedeOperatorAgent)
	code, _ := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusForbidden || code != dispatchHoldCodeRenewForbidden {
		t.Fatalf("renew = %d %s; want 403 %s", w.Code, w.Body.String(), dispatchHoldCodeRenewForbidden)
	}
	if n := len(holdSupersedeClears(t, f, r.ID)); n != 0 {
		t.Fatalf("cleared rows = %d; want 0", n)
	}
	if n := len(f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldRenewed)); n != 0 {
		t.Fatalf("renewed rows = %d; want 0", n)
	}
	refused := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldClearRefused)
	if len(refused) != 2 {
		t.Fatalf("clear_refused rows = %d; want 2 (one per code, the three identical clears deduplicated)", len(refused))
	}
}

// G10: an operator-agent set with no expiry supersedes a watch episode: S2
// {supersedes S} and one {release superseded} clear of S; at +2 h (past S's
// expiry) the run is still held by S2.
func TestDispatchHold_OperatorSetSupersedesWatchEpisode(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	now := holdSupersedeClock(f, base)
	sSeq := holdSupersedeSeedWatch(t, f, r.ID, base.Add(time.Hour))
	w := f.postHold(t, r.ID.String(), `{"action":"set","reason":"keep held"}`, holdSupersedeOperatorAgent)
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || !resp.Changed {
		t.Fatalf("supersede = %d %s; want 200 changed", w.Code, w.Body.String())
	}
	clears := holdSupersedeClears(t, f, r.ID)
	if len(clears) != 1 || clears[0].Release != dispatchHoldReleaseSuperseded || clears[0].ClearsSetSequence != sSeq ||
		clears[0].SupersededBySetSequence != resp.AuditSequence {
		t.Fatalf("cleared rows = %+v; want one {release superseded} of %d by %d", clears, sSeq, resp.AuditSequence)
	}
	holdClockSet(now, base.Add(2*time.Hour))
	if hold, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil || hold == nil || hold.AuditSequence != resp.AuditSequence {
		t.Fatalf("hold at +2h = %+v, %v; want S2 held", hold, err)
	}
}

// G11 / G12: an operator agent's supersede carrying expires_in_minutes is
// refused 403 with no S2 and one clear_refused row; at +2 min the run is
// still held by S.
func TestDispatchHold_OperatorAgentSupersedeWithShortExpiryRefused(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	now := holdSupersedeClock(f, base)
	sSeq := holdSupersedeSeedWatch(t, f, r.ID, base.Add(time.Hour))
	w := f.postHold(t, r.ID.String(), `{"action":"set","reason":"shorten","expires_in_minutes":1}`, holdSupersedeOperatorAgent)
	code, _ := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusForbidden || code != dispatchHoldCodeSupersedeForbidden {
		t.Fatalf("supersede = %d %s; want 403 %s", w.Code, w.Body.String(), dispatchHoldCodeSupersedeForbidden)
	}
	if n := len(f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldSet)); n != 1 {
		t.Fatalf("set rows = %d; want only S", n)
	}
	refused := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldClearRefused)
	var rp dispatchHoldClearRefusedPayload
	if len(refused) != 1 || json.Unmarshal(refused[0].Payload, &rp) != nil || rp.Action != "supersede" || rp.SetSequence != sSeq {
		t.Fatalf("clear_refused rows = %+v; want one {action supersede}", refused)
	}
	holdClockSet(now, base.Add(2*time.Minute))
	if hold, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil || hold == nil || hold.AuditSequence != sSeq {
		t.Fatalf("hold at +2m = %+v, %v; want S held", hold, err)
	}
}

// G15: a supersede whose second append failed answers 200 changed:true; the
// next write-capable read repairs the release of S exactly once.
func TestDispatchHold_SupersedeRepairAfterLostSecondAppend(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	holdSupersedeClock(f, base)
	sSeq := holdSupersedeSeedWatch(t, f, r.ID, base.Add(time.Hour))
	holdSupersedeBeforeRelease = func(context.Context, uuid.UUID) error { return errors.New("injected: second append lost") }
	w := f.postHold(t, r.ID.String(), `{"action":"set","reason":"keep held"}`, holdSupersedeOperatorAgent)
	holdSupersedeBeforeRelease = nil
	t.Cleanup(func() { holdSupersedeBeforeRelease = nil })
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || !resp.Changed {
		t.Fatalf("supersede = %d %s; want 200 changed", w.Code, w.Body.String())
	}
	// The verb's own post-act read already repairs; count the repair rows.
	for i := 0; i < 2; i++ {
		if _, err := f.s.resolveRunDispatchHold(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	f.s.bgHoldNotices.Wait()
	clears := holdSupersedeClears(t, f, r.ID)
	if len(clears) != 1 || clears[0].Release != dispatchHoldReleaseSuperseded || clears[0].ClearsSetSequence != sSeq ||
		clears[0].SupersededBySetSequence != resp.AuditSequence {
		t.Fatalf("cleared rows = %+v; want exactly one repaired {release superseded} of %d", clears, sSeq)
	}
}

// Parser: evidence_paths and expires_in_minutes bounds are refused 400 with
// nothing written.
func TestDispatchHold_EvidenceAndExpiryValidation(t *testing.T) {
	for _, tc := range []struct{ name, body, field string }{
		{"dotdot", `{"action":"set","reason":"r","evidence_paths":["a/../b"]}`, "evidence_paths"},
		{"absolute", `{"action":"set","reason":"r","evidence_paths":["/etc/x"]}`, "evidence_paths"},
		{"backslash", `{"action":"set","reason":"r","evidence_paths":["a\\b"]}`, "evidence_paths"},
		{"control", `{"action":"set","reason":"r","evidence_paths":["a\u0001b"]}`, "evidence_paths"},
		{"empty list", `{"action":"set","reason":"r","evidence_paths":[]}`, "evidence_paths"},
		{"too long", `{"action":"set","reason":"r","evidence_paths":["` + strings.Repeat("a", holdEvidencePathMaxBytes+1) + `"]}`, "evidence_paths"},
		{"evidence on clear", `{"action":"clear","reason":"r","evidence_paths":["a"]}`, "evidence_paths"},
		{"expiry zero", `{"action":"set","reason":"r","expires_in_minutes":0}`, "expires_in_minutes"},
		{"expiry over", `{"action":"set","reason":"r","expires_in_minutes":1441}`, "expires_in_minutes"},
		{"expiry on clear", `{"action":"clear","reason":"r","expires_in_minutes":5}`, "expires_in_minutes"},
		{"renew without expiry", `{"action":"renew","reason":"r"}`, "expires_in_minutes"},
		{"episode on set", `{"action":"set","reason":"r","episode_sequence":3}`, "episode_sequence"},
		{"episode zero", `{"action":"clear","reason":"r","episode_sequence":0}`, "episode_sequence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			r := f.rr.seedRun()
			w := f.postHold(t, r.ID.String(), tc.body, holdOperator)
			code, details := decodeCampaignErrorDetails(t, w)
			if w.Code != http.StatusBadRequest || code != "validation_failed" || details["field"] != tc.field {
				t.Fatalf("= %d %s; want 400 on %s", w.Code, w.Body.String(), tc.field)
			}
			if n := len(f.aud.holdRows(r.ID)); n != 0 {
				t.Fatalf("rows = %d; want 0", n)
			}
		})
	}
}

// --- #5714 fix-up pass 3: G16, G13/G12 until_merged, an admitted renew ---

// holdAuthzSession is a human cookie-session identity (a forge-verified
// credential kind, past the clear authority's credential gate).
func holdAuthzSession(subject string) func(*http.Request) *http.Request {
	return func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{Subject: subject, SessionID: "sess-" + subject}))
	}
}

// holdAuthzCaptain wires the repository's sitting captain as subject,
// identity-verified.
func holdAuthzCaptain(f *runHoldFixture, subject string) {
	f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		return &captain.Record{Subject: subject, IdentityVerified: true}, nil
	}
}

// G16 (#5714 concern 2acf0149): a WATCH-set hold on a non-hotfix parent does
// not hold its hotfix child's dispatch, while an operator hold still does.
// The exemption is evaluated on the DISPATCHED run (the parent itself stays
// held by its watch episode), and the walk CONTINUES past a skipped episode
// (a grandparent's operator hold still holds the hotfix child).
func TestDispatchHold_WatchHoldOnNonHotfixParentNotAppliedToHotfixChild(t *testing.T) {
	type marker struct {
		heldRun uuid.UUID // uuid.Nil: admitted
	}
	cases := []struct {
		name          string
		parentWatch   bool
		parentOp      bool
		grandparentOp bool
		want          func(grandparent, parent uuid.UUID) marker
	}{
		{name: "watch hold on the non-hotfix parent", parentWatch: true,
			want: func(uuid.UUID, uuid.UUID) marker { return marker{} }},
		{name: "operator hold on the non-hotfix parent", parentOp: true,
			want: func(_, parent uuid.UUID) marker { return marker{heldRun: parent} }},
		{name: "watch hold on the parent, operator hold on the grandparent", parentWatch: true, grandparentOp: true,
			want: func(grandparent, _ uuid.UUID) marker { return marker{heldRun: grandparent} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			cmp := &watchHoldPolicyCampaignRepo{byRun: map[uuid.UUID][]*campaign.Item{}}
			f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.aud, CampaignRepo: cmp})
			base := time.Now().UTC()
			holdSupersedeClock(f, base)
			grandparent := f.rr.seedRun()
			parent := f.childOf(grandparent.ID)
			child := f.childOf(parent.ID)
			link := func(runID uuid.UUID, hotfix bool) {
				it := &campaign.Item{ID: uuid.New(), CampaignID: uuid.New(), RunID: &runID}
				if hotfix {
					it.Expedite = &campaign.Expedite{Kind: campaign.ExpediteKindHotfix}
				}
				cmp.byRun[runID] = append(cmp.byRun[runID], it)
			}
			link(parent.ID, false)
			link(child.ID, true)
			if tc.grandparentOp {
				f.aud.seed(t, grandparent.ID, CategoryRunDispatchHoldSet, "grandparent operator hold")
			}
			if tc.parentWatch {
				holdSupersedeSeedWatch(t, f, parent.ID, base.Add(time.Hour))
			}
			if tc.parentOp {
				f.aud.seed(t, parent.ID, CategoryRunDispatchHoldSet, "parent operator hold")
			}
			// Control: the parent itself (not a hotfix item) is held by its
			// own episode, so the child's admission is the exemption's.
			pst := f.stage(parent.ID, run.StageTypePlan, run.StageStatePending)
			if w := postHostDispatch(t, f.s, parent.ID, pst.ID, withHostDispatchOperator); w.Code != http.StatusConflict {
				t.Fatalf("parent marker = %d %s; want 409 (the parent is not a hotfix item)", w.Code, w.Body.String())
			}
			st := f.stage(child.ID, run.StageTypePlan, run.StageStatePending)
			w := postHostDispatch(t, f.s, child.ID, st.ID, withHostDispatchOperator)
			f.s.bgHoldNotices.Wait()
			want := tc.want(grandparent.ID, parent.ID)
			if want.heldRun == uuid.Nil {
				if w.Code != http.StatusOK || !decodeHostDispatch(t, w).Transitioned {
					t.Fatalf("hotfix child marker = %d %s; want 200 transitioned (the watch hold is not applied)", w.Code, w.Body.String())
				}
				return
			}
			code, details := decodeCampaignErrorDetails(t, w)
			if w.Code != http.StatusConflict || code != "run_dispatch_held" || details["held_run_id"] != want.heldRun.String() ||
				details["inherited"] != true {
				t.Fatalf("hotfix child marker = %d %s; want 409 run_dispatch_held inherited from %s", w.Code, w.Body.String(), want.heldRun)
			}
			if got := f.stageState(t, st.ID); got != run.StageStatePending {
				t.Fatalf("child stage = %s, want pending", got)
			}
		})
	}
}

// G13 / G12 (#5714 concern c6f93adf): an AUTHORISED supersede (the
// forge-verified sitting captain on a session) of a watch episode may carry
// expires_in_minutes or until_merged: S2 commits it, stamped with the
// admitting authority, and S is released. The SAME request from a human the
// clear authority does not admit (same credential kind, not the captain) and
// from an operator agent is refused 403 dispatch_hold_supersede_forbidden with
// no S2, so the refusal is the authority check's, not a blanket rule.
func TestDispatchHold_AuthorizedSupersedeMayCarryExpiry(t *testing.T) {
	for _, untilMerged := range []bool{false, true} {
		name := "expires_in_minutes"
		if untilMerged {
			name = "until_merged"
		}
		t.Run(name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			r := f.rr.seedRun()
			base := time.Now().UTC()
			holdSupersedeClock(f, base)
			holdAuthzCaptain(f, "github:cap")
			sSeq := holdSupersedeSeedWatch(t, f, r.ID, base.Add(time.Hour))
			extra := `"expires_in_minutes":30`
			var target *run.Run
			if untilMerged {
				target = untilMergedTargetRun(f, 0, run.StateRunning, 0)
				extra = fmt.Sprintf(`"until_merged":[%q]`, target.ID.String())
			}
			body := `{"action":"set","reason":"captain takes it",` + extra + `}`
			for _, who := range []struct {
				name string
				id   func(*http.Request) *http.Request
			}{{"non-captain human", holdAuthzSession("github:bob")}, {"operator agent", holdSupersedeOperatorAgent}} {
				w := f.postHold(t, r.ID.String(), body, who.id)
				code, _ := decodeCampaignErrorDetails(t, w)
				if w.Code != http.StatusForbidden || code != dispatchHoldCodeSupersedeForbidden {
					t.Fatalf("%s supersede = %d %s; want 403 %s", who.name, w.Code, w.Body.String(), dispatchHoldCodeSupersedeForbidden)
				}
				if n := len(f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldSet)); n != 1 {
					t.Fatalf("%s: set rows = %d; want only S", who.name, n)
				}
			}
			w := f.postHold(t, r.ID.String(), body, holdAuthzSession("github:cap"))
			resp := decodeHoldResponse(t, w)
			if w.Code != http.StatusOK || !resp.Changed {
				t.Fatalf("captain supersede = %d %s; want 200 changed", w.Code, w.Body.String())
			}
			rows := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldSet)
			if len(rows) != 2 {
				t.Fatalf("set rows = %d; want S and S2", len(rows))
			}
			var p runDispatchHoldAuditPayload
			if err := json.Unmarshal(rows[1].Payload, &p); err != nil {
				t.Fatal(err)
			}
			if p.SupersedesWatchSetSequence != sSeq || p.Authority == nil || p.Authority.Kind != dispatchHoldAuthoritySittingCaptain {
				t.Fatalf("S2 = %+v; want supersedes %d stamped with the sitting-captain authority", p, sSeq)
			}
			if untilMerged {
				if len(p.UntilMerged) != 1 || p.UntilMerged[0].RunID != target.ID.String() || p.ExpiresAt != nil {
					t.Fatalf("S2 until_merged = %+v, expires_at %v; want the one target and no expiry", p.UntilMerged, p.ExpiresAt)
				}
			} else if p.ExpiresAt == nil || !p.ExpiresAt.Equal(base.Add(30*time.Minute)) {
				t.Fatalf("S2 expires_at = %v; want %v", p.ExpiresAt, base.Add(30*time.Minute))
			}
			clears := holdSupersedeClears(t, f, r.ID)
			if len(clears) != 1 || clears[0].Release != dispatchHoldReleaseSuperseded || clears[0].ClearsSetSequence != sSeq ||
				clears[0].SupersededBySetSequence != resp.AuditSequence {
				t.Fatalf("cleared rows = %+v; want one {release superseded} of %d by %d", clears, sSeq, resp.AuditSequence)
			}
			f.s.bgHoldNotices.Wait()
		})
	}
}

// #5714 concern 72d6ff52: an ADMITTED non-watch renew of a watch-protected
// episode through the handler. The forge-verified sitting captain on a
// session renews a seeded watch episode and one run_dispatch_hold_renewed row
// commits; the same renew from a human the authority does not admit is
// refused 403 dispatch_hold_renew_forbidden with none.
func TestDispatchHold_SittingCaptainRenewsWatchEpisode(t *testing.T) {
	f := newRunHoldFixture(t)
	r := f.rr.seedRun()
	base := time.Now().UTC()
	holdSupersedeClock(f, base)
	holdAuthzCaptain(f, "github:cap")
	seq := holdSupersedeSeedWatch(t, f, r.ID, base.Add(time.Hour))
	body := fmt.Sprintf(`{"action":"renew","reason":"captain extends","expires_in_minutes":120,"episode_sequence":%d}`, seq)
	w := f.postHold(t, r.ID.String(), body, holdAuthzSession("github:bob"))
	code, _ := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusForbidden || code != dispatchHoldCodeRenewForbidden {
		t.Fatalf("non-captain renew = %d %s; want 403 %s", w.Code, w.Body.String(), dispatchHoldCodeRenewForbidden)
	}
	if n := len(f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldRenewed)); n != 0 {
		t.Fatalf("a refused renew committed %d renewed rows", n)
	}
	w = f.postHold(t, r.ID.String(), body, holdAuthzSession("github:cap"))
	resp := decodeHoldResponse(t, w)
	want := base.Add(120 * time.Minute)
	if w.Code != http.StatusOK || !resp.Changed || resp.DispatchHold == nil || resp.DispatchHold.ExpiresAt == nil ||
		!resp.DispatchHold.ExpiresAt.Equal(want) {
		t.Fatalf("captain renew = %d %s; want 200 changed with expires_at %v", w.Code, w.Body.String(), want)
	}
	rows := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldRenewed)
	if len(rows) != 1 {
		t.Fatalf("renewed rows = %d; want 1", len(rows))
	}
	var p dispatchHoldRenewedPayload
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.RenewsSetSequence != seq || p.Actor != "github:cap" || !p.ExpiresAt.Equal(want) {
		t.Fatalf("renewed row = %+v; want renews %d by github:cap to %v", p, seq, want)
	}
	f.s.bgHoldNotices.Wait()
}

// --- #6036 slice 2: the clearance hold cores (C0a, C0b, U2, L3, L6, V6, W5).
// Every test reads COMMITTED chain state after the call and seeds prior state
// BY CONSTRUCTION.

// clearanceHoldSetPayload is a clearance-shaped set payload for runID's seat.
func clearanceHoldSetPayload(seat watchseat.Seat, gen int, marker watchClearanceHoldMarker) runDispatchHoldAuditPayload {
	p := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: watchClearanceHoldReason, Actor: seat.Subject()}
	p.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: seat.ID, SeatGeneration: gen, DelayThresholdMinutes: 60, DelayKey: "lineage:x"}
	p.watchClearanceHoldMarker = marker
	return p
}

// clearanceHoldSeedSet seeds one set row for runID BY CONSTRUCTION and
// returns its sequence.
func clearanceHoldSeedSet(t *testing.T, f *watchHoldCommitFixture, runID uuid.UUID, p runDispatchHoldAuditPayload) int64 {
	t.Helper()
	return watchHoldHandlerSeed(t, f.aud, runID, CategoryRunDispatchHoldSet, audit.ActorAgent, f.seat.Subject(), p)
}

func clearanceHoldAdmit(context.Context, audit.ChainReader) error { return nil }

// clearanceHoldPayloadOf decodes a committed row's payload.
func clearanceHoldPayloadOf(t *testing.T, row audit.ChainAppendParams) runDispatchHoldAuditPayload {
	t.Helper()
	var p runDispatchHoldAuditPayload
	if err := json.Unmarshal(row.Payload, &p); err != nil {
		t.Fatalf("decode %s: %v", row.Category, err)
	}
	return p
}

// C0a: the inner core refuses a seat without hold_dispatch with
// errWatchClearanceNoGrant and records NOTHING (the run's audit is read
// back). The same call with the grant commits one row, so the refusal is the
// grant check's alone.
func TestClearanceCommitHoldSet_RefusesSeatWithoutGrant(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldCommitFixture(t)
	grantless := f.seat
	grantless.Grants = []string{watchseat.GrantAllStop}
	grantless.DelayThresholdMinutes = nil
	payload := clearanceHoldSetPayload(f.seat, f.seat.Generation, watchClearanceHoldMarker{})
	if _, err := f.s.clearanceCommitHoldSet(ctx, nil, grantless, f.params(), payload, clearanceHoldAdmit); !errors.Is(err, errWatchClearanceNoGrant) {
		t.Fatalf("grant-less core: err = %v, want errWatchClearanceNoGrant", err)
	}
	if rows, err := f.aud.ListForRunByCategory(ctx, f.runID, CategoryRunDispatchHoldSet); err != nil || len(rows) != 0 {
		t.Fatalf("grant-less core committed %d set rows (err %v), want 0", len(rows), err)
	}
	if _, err := f.s.clearanceCommitHoldSet(ctx, nil, f.seat, f.params(), payload, clearanceHoldAdmit); err != nil {
		t.Fatalf("granted core: %v", err)
	}
	if rows, _ := f.aud.ListForRunByCategory(ctx, f.runID, CategoryRunDispatchHoldSet); len(rows) != 1 {
		t.Fatalf("granted core committed %d set rows, want 1", len(rows))
	}
}

// C0b: a clearance-initiated set carries the marker (initiated_by, trigger,
// clearance_id) and the evidence counts on the committed row; the core keeps
// the given evidence order (it never sorts or caps).
func TestClearanceCommitHoldSet_InitiationMarker(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldCommitFixture(t)
	cid := uuid.NewString()
	payload := clearanceHoldSetPayload(f.seat, f.seat.Generation, watchClearanceHoldMarker{
		InitiatedBy: watchClearanceInitiatedBy, Trigger: watchClearanceTriggerPlanSubmitted, ClearanceID: cid})
	payload.EvidencePaths = []string{"z/a.go", "a/b.go"}
	payload.EvidenceDroppedInvalid, payload.EvidenceOverflow = 1, 5
	base := f.params()
	base.Category = CategoryRunDispatchHoldCleared // the core forces the set category
	entry, err := f.s.clearanceCommitHoldSet(ctx, nil, f.seat, base, payload, clearanceHoldAdmit)
	if err != nil || entry == nil {
		t.Fatalf("core: entry %v, err %v", entry, err)
	}
	rows := f.aud.untilMergedRowsOf(f.runID, CategoryRunDispatchHoldSet)
	if len(rows) != 1 {
		t.Fatalf("set rows = %d, want 1", len(rows))
	}
	got := clearanceHoldPayloadOf(t, rows[0])
	if got.InitiatedBy != watchClearanceInitiatedBy || got.Trigger != watchClearanceTriggerPlanSubmitted || got.ClearanceID != cid {
		t.Fatalf("marker = %+v, want clearance_trigger / plan_submitted / %s", got.watchClearanceHoldMarker, cid)
	}
	if got.Reason != watchClearanceHoldReason || got.EvidenceDroppedInvalid != 1 || got.EvidenceOverflow != 5 {
		t.Fatalf("reason %q, dropped %d, overflow %d; want the fixed reason, 1, 5", got.Reason, got.EvidenceDroppedInvalid, got.EvidenceOverflow)
	}
	if strings.Join(got.EvidencePaths, ",") != "z/a.go,a/b.go" {
		t.Fatalf("evidence = %v, want the given order", got.EvidencePaths)
	}
}

// U2: the trigger's evidence bound drops invalid paths (counted), dedupes,
// sorts and keeps the first holdEvidenceMaxPaths (the rest counted).
func TestClearanceBoundEvidencePaths(t *testing.T) {
	var in []string
	for i := 25; i >= 1; i-- {
		in = append(in, fmt.Sprintf("p/f%02d.go", i))
	}
	in = append(in, "../x")
	got, dropped, overflow := clearanceBoundEvidencePaths(in)
	if len(got) != holdEvidenceMaxPaths || dropped != 1 || overflow != 5 {
		t.Fatalf("bounded %d paths, dropped %d, overflow %d; want %d, 1, 5", len(got), dropped, overflow, holdEvidenceMaxPaths)
	}
	for i, p := range got {
		if want := fmt.Sprintf("p/f%02d.go", i+1); p != want {
			t.Fatalf("bounded[%d] = %q, want %q (the lowest sorted valid paths)", i, p, want)
		}
	}
	got, dropped, overflow = clearanceBoundEvidencePaths([]string{"b.go", "a.go", "b.go", "/abs", ""})
	if strings.Join(got, ",") != "a.go,b.go" || dropped != 2 || overflow != 0 {
		t.Fatalf("dedupe row: %v dropped %d overflow %d; want [a.go b.go] 2 0", got, dropped, overflow)
	}
	if got, dropped, overflow = clearanceBoundEvidencePaths(nil); len(got) != 0 || dropped != 0 || overflow != 0 {
		t.Fatalf("empty row: %v %d %d", got, dropped, overflow)
	}
}

// L3: a seat VERB set keeps the request's evidence order on the committed
// row: the core never sorts.
func TestRunDispatchHold_VerbEvidenceOrderPreserved(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	r := f.rr.seedRun()
	body := `{"action":"set","reason":"watch: order","expires_in_minutes":30,"evidence_paths":["z/a.go","a/b.go","m/c.go"]}`
	if w := f.post(t, r.ID, body, f.asWatch); w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	rows := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldSet)
	if len(rows) != 1 {
		t.Fatalf("set rows = %d, want 1", len(rows))
	}
	if got := clearanceHoldPayloadOf(t, rows[0]).EvidencePaths; strings.Join(got, ",") != "z/a.go,a/b.go,m/c.go" {
		t.Fatalf("stored evidence = %v, want the request order z/a.go,a/b.go,m/c.go", got)
	}
}

// W5: the rerouted seat verb set writes exactly one set row whose payload KEY
// SET is today's (no marker or evidence count keys), and the route's seat
// fence still refuses a grant-less seat (403 watch_grant_not_held). The
// grant-less half drives fenceWatchSeat only, not the handler, so it pins
// the refusal and makes no claim about rows.
func TestRunDispatchHold_VerbSeatSetUnchanged(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	r := f.rr.seedRun()
	if w := f.post(t, r.ID, watchHoldHandlerValidSet, f.asWatch); w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	rows := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldSet)
	if len(rows) != 1 {
		t.Fatalf("set rows = %d, want 1", len(rows))
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(rows[0].Payload, &keys); err != nil {
		t.Fatal(err)
	}
	var got []string
	for k := range keys {
		got = append(got, k)
	}
	sort.Strings(got)
	if want := []string{"action", "actor", "evidence_paths", "expires_at", "reason", "setter"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("verb set payload keys = %v, want %v", got, want)
	}

	grantless := f.seat
	grantless.Grants = []string{watchseat.GrantAllStop}
	grantless.DelayThresholdMinutes = nil
	other := f.rr.seedRun()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+other.ID.String()+"/dispatch-hold", strings.NewReader(watchHoldHandlerValidSet))
	w := httptest.NewRecorder()
	if _, ok := f.s.fenceWatchSeat(w, req, Identity{Subject: grantless.Subject(), TokenID: grantless.TokenID}, &grantless); ok {
		t.Fatal("the route admitted a seat without hold_dispatch")
	}
	watchHoldHandlerWant(t, w, http.StatusForbidden, "watch_grant_not_held")
}

// L6: the verb cannot stamp initiated_by: a seat body carrying it is 400
// validation_failed (unknown field) and no set row is read back.
func TestRunDispatchHold_VerbCannotStampInitiatedBy(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	r := f.rr.seedRun()
	body := `{"action":"set","reason":"watch: x","expires_in_minutes":30,"evidence_paths":["p/a.go"],"initiated_by":"clearance_trigger"}`
	watchHoldHandlerWant(t, f.post(t, r.ID, body, f.asWatch), http.StatusBadRequest, "validation_failed")
	if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldSet); n != 0 {
		t.Fatalf("set rows = %d, want 0", n)
	}
}

// clearanceHoldClears returns runID's committed cleared rows.
func clearanceHoldClears(f *watchHoldCommitFixture, runID uuid.UUID) []audit.ChainAppendParams {
	return f.aud.untilMergedRowsOf(runID, CategoryRunDispatchHoldCleared)
}

// V6: two subjects, same seat generation: a MANUAL watch-set episode (no
// marker) is not released (no cleared row read back), a clearance episode
// is, and its cleared row carries the fixed reason, release manual, cleared
// setter kind watch, the seat's subject and the marker, with no authority.
func TestClearanceCommitHoldRelease_OnlyClearanceEpisodes(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldCommitFixture(t)
	manualRun, clearRun := uuid.New(), uuid.New()
	manual := clearanceHoldSetPayload(f.seat, f.seat.Generation, watchClearanceHoldMarker{})
	manual.Reason = "watch: manual"
	manualSeq := clearanceHoldSeedSet(t, f, manualRun, manual)
	cid := uuid.NewString()
	clearSeq := clearanceHoldSeedSet(t, f, clearRun, clearanceHoldSetPayload(f.seat, f.seat.Generation, watchClearanceHoldMarker{
		InitiatedBy: watchClearanceInitiatedBy, Trigger: watchClearanceTriggerPlanSubmitted, ClearanceID: cid}))

	// The manual episode is passed its OWN (empty) clearance_id, so only
	// clearanceEpisodeReleasable can refuse it (the clearance_id match admits).
	if _, err := f.s.clearanceCommitHoldRelease(ctx, nil, f.seat, manualRun, manualSeq, "", watchClearanceTriggerPlanSubmitted); !errors.Is(err, errWatchClearanceNotReleasable) {
		t.Fatalf("manual episode release: err = %v, want errWatchClearanceNotReleasable", err)
	}
	if n := len(clearanceHoldClears(f, manualRun)); n != 0 {
		t.Fatalf("manual episode: %d cleared rows, want 0", n)
	}

	entry, err := f.s.clearanceCommitHoldRelease(ctx, nil, f.seat, clearRun, clearSeq, cid, watchClearanceTriggerAmendmentPending)
	if err != nil || entry == nil {
		t.Fatalf("clearance episode release: entry %v, err %v", entry, err)
	}
	rows := clearanceHoldClears(f, clearRun)
	if len(rows) != 1 {
		t.Fatalf("clearance episode: %d cleared rows, want 1", len(rows))
	}
	got := clearanceHoldPayloadOf(t, rows[0])
	if got.Reason != watchClearanceReleaseReason || got.Release != dispatchHoldReleaseManual || got.ClearedSetterKind != dispatchHoldSetterWatch ||
		got.ClearsSetSequence != clearSeq || got.Actor != f.seat.Subject() || *rows[0].ActorSubject != f.seat.Subject() {
		t.Fatalf("cleared row = %+v; want the fixed release by %s of %d", got, f.seat.Subject(), clearSeq)
	}
	if got.InitiatedBy != watchClearanceInitiatedBy || got.Trigger != watchClearanceTriggerAmendmentPending || got.ClearanceID != cid {
		t.Fatalf("cleared marker = %+v", got.watchClearanceHoldMarker)
	}
	if got.Authority != nil {
		t.Fatalf("a granted release stamped authority %+v, want none", got.Authority)
	}
}

// V6: the release guard refuses, recording nothing, an episode of another
// seat generation, a clearance_id other than the one decided on, and an
// observed episode that is no longer the active one.
func TestClearanceCommitHoldRelease_OtherGenerationRefused(t *testing.T) {
	ctx := context.Background()
	marker := func(cid string) watchClearanceHoldMarker {
		return watchClearanceHoldMarker{InitiatedBy: watchClearanceInitiatedBy, Trigger: watchClearanceTriggerPlanSubmitted, ClearanceID: cid}
	}
	t.Run("other generation", func(t *testing.T) {
		f := newWatchHoldCommitFixture(t)
		cid := uuid.NewString()
		seq := clearanceHoldSeedSet(t, f, f.runID, clearanceHoldSetPayload(f.seat, f.seat.Generation+1, marker(cid)))
		if _, err := f.s.clearanceCommitHoldRelease(ctx, nil, f.seat, f.runID, seq, cid, watchClearanceTriggerPlanSubmitted); !errors.Is(err, errWatchClearanceNotReleasable) {
			t.Fatalf("err = %v, want errWatchClearanceNotReleasable", err)
		}
		if n := len(clearanceHoldClears(f, f.runID)); n != 0 {
			t.Fatalf("%d cleared rows, want 0", n)
		}
	})
	t.Run("different clearance id", func(t *testing.T) {
		f := newWatchHoldCommitFixture(t)
		seq := clearanceHoldSeedSet(t, f, f.runID, clearanceHoldSetPayload(f.seat, f.seat.Generation, marker(uuid.NewString())))
		if _, err := f.s.clearanceCommitHoldRelease(ctx, nil, f.seat, f.runID, seq, uuid.NewString(), watchClearanceTriggerPlanSubmitted); !errors.Is(err, errWatchClearanceNotReleasable) {
			t.Fatalf("err = %v, want errWatchClearanceNotReleasable", err)
		}
		if n := len(clearanceHoldClears(f, f.runID)); n != 0 {
			t.Fatalf("%d cleared rows, want 0", n)
		}
	})
	t.Run("observed episode moved", func(t *testing.T) {
		f := newWatchHoldCommitFixture(t)
		oldCID := uuid.NewString()
		oldSeq := clearanceHoldSeedSet(t, f, f.runID, clearanceHoldSetPayload(f.seat, f.seat.Generation, marker(oldCID)))
		cleared := runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: "human", Actor: "github:human", ClearsSetSequence: oldSeq}
		watchHoldHandlerSeed(t, f.aud, f.runID, CategoryRunDispatchHoldCleared, audit.ActorUser, "github:human", cleared)
		clearanceHoldSeedSet(t, f, f.runID, clearanceHoldSetPayload(f.seat, f.seat.Generation, marker(uuid.NewString())))
		if _, err := f.s.clearanceCommitHoldRelease(ctx, nil, f.seat, f.runID, oldSeq, oldCID, watchClearanceTriggerPlanSubmitted); !errors.Is(err, errRunDispatchHoldEpisodeMoved) {
			t.Fatalf("err = %v, want errRunDispatchHoldEpisodeMoved", err)
		}
		if n := len(clearanceHoldClears(f, f.runID)); n != 1 {
			t.Fatalf("%d cleared rows, want only the seeded 1", n)
		}
	})
}

// L6 / Y7: a release by a seat WITHOUT hold_dispatch still ends its own
// clearance episode and stamps authority {kind clearance_release_no_grant}.
// The grant-less seat is HAND-BUILT: seat grants are immutable (migration
// 0123 watch_seats_refuse_update), so production cannot produce it.
func TestClearanceCommitHoldRelease_GrantlessMarksAuthority(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldCommitFixture(t)
	cid := uuid.NewString()
	seq := clearanceHoldSeedSet(t, f, f.runID, clearanceHoldSetPayload(f.seat, f.seat.Generation, watchClearanceHoldMarker{
		InitiatedBy: watchClearanceInitiatedBy, Trigger: watchClearanceTriggerPlanSubmitted, ClearanceID: cid}))
	grantless := f.seat
	grantless.Grants = nil
	grantless.DelayThresholdMinutes = nil
	if _, err := f.s.clearanceCommitHoldRelease(ctx, nil, grantless, f.runID, seq, cid, watchClearanceTriggerPlanSubmitted); err != nil {
		t.Fatalf("grant-less release: %v", err)
	}
	rows := clearanceHoldClears(f, f.runID)
	if len(rows) != 1 {
		t.Fatalf("cleared rows = %d, want 1", len(rows))
	}
	if got := clearanceHoldPayloadOf(t, rows[0]); got.Authority == nil || got.Authority.Kind != watchClearanceAuthorityNoGrant {
		t.Fatalf("authority = %+v, want kind %s", got.Authority, watchClearanceAuthorityNoGrant)
	}
}
