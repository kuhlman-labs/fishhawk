package issuecomment

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// ---------------------------------------------------------------------
// Fakes. Every fake guards its bookkeeping with a mutex: the concurrency
// test drives 8 concurrent notifier calls, and a racy fake would make a
// -race RED attributable to the FAKE rather than the claim lock (#2586).
// ---------------------------------------------------------------------

type pushFakeRuns struct {
	run.Repository
	mu     sync.Mutex
	runs   map[uuid.UUID]*run.Run
	stages map[uuid.UUID][]*run.Stage
}

func (f *pushFakeRuns) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return r, nil
}

func (f *pushFakeRuns) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*run.Stage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stages[id], nil
}

type pushFakeAudit struct {
	audit.Repository
	mu        sync.Mutex
	entries   []*audit.Entry
	failOnCat string
	// globalNilEntry makes AppendGlobalChained return (nil, nil): a repo
	// contract violation the run-less claim treats as a failed claim.
	globalNilEntry bool
}

// AppendGlobalChained records a run-less (RunID nil) entry in the page's
// account partition. failOnCat refuses it like AppendChained.
func (f *pushFakeAudit) AppendGlobalChained(_ context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOnCat != "" && p.Category == f.failOnCat {
		return nil, errors.New("fake audit: global append refused")
	}
	if f.globalNilEntry {
		return nil, nil
	}
	var acct *uuid.UUID
	if p.AccountID != nil {
		a := *p.AccountID
		acct = &a
	}
	e := &audit.Entry{ID: uuid.New(), Sequence: int64(len(f.entries) + 1), Category: p.Category,
		Timestamp: p.Timestamp, Payload: p.Payload, AccountID: acct}
	f.entries = append(f.entries, e)
	return e, nil
}

// globalRows returns the run-less entries of category, in append order.
func (f *pushFakeAudit) globalRows(category string) []*audit.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*audit.Entry
	for _, e := range f.entries {
		if e.RunID == nil && e.Category == category {
			out = append(out, e)
		}
	}
	return out
}

func (f *pushFakeAudit) seed(runID uuid.UUID, stageID *uuid.UUID, category string, ts time.Time, payload any) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := json.Marshal(payload)
	r := runID
	e := &audit.Entry{ID: uuid.New(), Sequence: int64(len(f.entries) + 1), RunID: &r, StageID: stageID,
		Category: category, Timestamp: ts, Payload: body}
	f.entries = append(f.entries, e)
	return e.Sequence
}

func (f *pushFakeAudit) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOnCat != "" && p.Category == f.failOnCat {
		return nil, errors.New("fake audit: append refused")
	}
	r := p.RunID
	e := &audit.Entry{ID: uuid.New(), Sequence: int64(len(f.entries) + 1), RunID: &r, StageID: p.StageID,
		Category: p.Category, Timestamp: p.Timestamp, Payload: p.Payload}
	f.entries = append(f.entries, e)
	return e, nil
}

func (f *pushFakeAudit) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*audit.Entry
	for _, e := range f.entries {
		if e.RunID != nil && *e.RunID == runID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *pushFakeAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	all, _ := f.ListForRun(ctx, runID)
	var out []*audit.Entry
	for _, e := range all {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

// recordingSink counts deliveries and records each Event + the ctx error
// observed at delivery. gate, when non-nil, blocks Deliver until closed.
type recordingSink struct {
	name   string
	gate   chan struct{}
	err    error
	mu     sync.Mutex
	events []pushnotify.Event
	ctxErr []error
	// entered is signalled (non-blocking) when Deliver starts.
	entered chan struct{}
}

func (s *recordingSink) Name() string { return s.name }

func (s *recordingSink) Deliver(ctx context.Context, e pushnotify.Event) error {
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
	s.ctxErr = append(s.ctxErr, ctx.Err())
	s.mu.Unlock()
	return s.err
}

func (s *recordingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

func (s *recordingSink) snapshot() ([]pushnotify.Event, []error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]pushnotify.Event(nil), s.events...), append([]error(nil), s.ctxErr...)
}

var pushT0 = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

type pushHarness struct {
	runID uuid.UUID
	runs  *pushFakeRuns
	au    *pushFakeAudit
	disp  *pushnotify.Dispatcher
	ch    *PushChannel
	logs  *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newPushHarness wires a PushChannel over fakes and a REAL dispatcher. The
// run is issue-anchored unless r overrides it.
func newPushHarness(t *testing.T, opts pushnotify.Options, sinks ...pushnotify.Sink) *pushHarness {
	t.Helper()
	h := &pushHarness{runID: uuid.New(), au: &pushFakeAudit{}, logs: &syncBuffer{}}
	ref := "issue:42"
	h.runs = &pushFakeRuns{
		runs: map[uuid.UUID]*run.Run{h.runID: {
			ID: h.runID, Repo: "acme/widgets", WorkflowID: "feature_change",
			TriggerSource: run.TriggerGitHubIssue, TriggerRef: &ref, CreatedAt: pushT0,
		}},
		stages: map[uuid.UUID][]*run.Stage{},
	}
	log := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	opts.Logger = log
	if opts.OnOutcome == nil {
		opts.OnOutcome = PushOutcomeRecorder(h.au, func() time.Time { return pushT0 }, log)
	}
	h.disp = pushnotify.NewDispatcher(sinks, opts)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timescale.D(5*time.Second))
		defer cancel()
		_ = h.disp.Close(ctx)
	})
	h.ch = NewPushChannel(PushDeps{
		Runs: h.runs, Audit: h.au, ExternalURL: "https://fishhawk.example.com",
		Dispatcher: h.disp, Now: func() time.Time { return pushT0 }, Logger: log,
	})
	if h.ch == nil {
		t.Fatal("NewPushChannel returned nil")
	}
	return h
}

func (h *pushHarness) drain(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
	defer cancel()
	if err := h.disp.Drain(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
}

func (h *pushHarness) rows(t *testing.T, category string) []map[string]any {
	t.Helper()
	es, _ := h.au.ListForRunByCategory(context.Background(), h.runID, category)
	out := make([]map[string]any, 0, len(es))
	for _, e := range es {
		var m map[string]any
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			t.Fatalf("decode %s payload: %v", category, err)
		}
		out = append(out, m)
	}
	return out
}

func (h *pushHarness) seedScopeAmendment() int64 {
	return h.au.seed(h.runID, nil, "scope_amendment_requested", pushT0.Add(time.Minute), map[string]any{})
}

// ---------------------------------------------------------------------
// End-to-end: pgtest-backed chain -> projection -> claim -> queue ->
// worker -> REAL webhook sink -> HTTP wire.
// ---------------------------------------------------------------------

type capturedDelivery struct {
	body    []byte
	headers http.Header
}

func TestPushChannel_EndToEndWebhookDelivery(t *testing.T) {
	pool := pgtest.NewPool(t)
	runs := run.NewPostgresRepository(pool)
	au := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	var mu sync.Mutex
	var got []capturedDelivery
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, capturedDelivery{body: b, headers: r.Header.Clone()})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	const secret = "e2e-shared-secret"
	sinks, err := pushnotify.SinksFromEnv(envMap(map[string]string{
		pushnotify.EnvWebhookURL:    srv.URL + "/hook",
		pushnotify.EnvWebhookSecret: secret,
	}))
	if err != nil || len(sinks) != 1 {
		t.Fatalf("SinksFromEnv = %v, %v", sinks, err)
	}
	disp := pushnotify.NewDispatcher(sinks, pushnotify.Options{OnOutcome: PushOutcomeRecorder(au, nil, nil)})
	t.Cleanup(func() { _ = disp.Close(context.Background()) })
	ch := NewPushChannel(PushDeps{Runs: runs, Audit: au, ExternalURL: "https://fishhawk.example.com", Dispatcher: disp})

	// mkRun creates a run with a plan stage; parked moves the stage to
	// awaiting_approval and seeds a two-round plan chain so gate latency is
	// non-trivial (8m on the first round's approval gate).
	mkRun := func(t *testing.T, source run.TriggerSource, ref *string, parked bool) (*run.Run, *run.Stage, int64) {
		t.Helper()
		r, err := runs.CreateRun(ctx, run.CreateRunParams{Repo: "acme/widgets", WorkflowID: "feature_change",
			WorkflowSHA: "deadbeef", TriggerSource: source, TriggerRef: ref})
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		st, err := runs.CreateStage(ctx, run.CreateStageParams{RunID: r.ID, Type: run.StageTypePlan,
			ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code"})
		if err != nil {
			t.Fatalf("create stage: %v", err)
		}
		states := []run.StageState{run.StageStateDispatched, run.StageStateRunning}
		if parked {
			states = append(states, run.StageStateAwaitingApproval)
		}
		for _, s := range states {
			if _, err := runs.TransitionStage(ctx, st.ID, s, nil); err != nil {
				t.Fatalf("transition %s: %v", s, err)
			}
		}
		sys := audit.ActorSystem
		app := func(cat string, at time.Duration, payload any) int64 {
			b, _ := json.Marshal(payload)
			sid := st.ID
			e, err := au.AppendChained(ctx, audit.ChainAppendParams{RunID: r.ID, StageID: &sid,
				Timestamp: r.CreatedAt.Add(at), Category: cat, ActorKind: &sys, Payload: b})
			if err != nil {
				t.Fatalf("append %s: %v", cat, err)
			}
			return e.Sequence
		}
		app("plan_generated", time.Minute, map[string]any{})
		app("approval_submitted", 9*time.Minute, map[string]any{"decision": "reject"})
		parkSeq := app("plan_generated", 10*time.Minute, map[string]any{})
		app("plan_reviewed", 11*time.Minute, map[string]any{"verdict": "approve", "reviewer_model": "model-a"})
		app("plan_reviewed", 12*time.Minute, map[string]any{"verdict": "approve", "reviewer_model": "model-b"})
		return r, st, parkSeq
	}

	decode := func(t *testing.T, b []byte) pushnotify.Event {
		t.Helper()
		var e pushnotify.Event
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			t.Fatalf("decode delivered body: %v\n%s", err, b)
		}
		return e
	}
	take := func() []capturedDelivery {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
	drain := func(t *testing.T) {
		t.Helper()
		dctx, cancel := context.WithTimeout(ctx, timescale.D(10*time.Second))
		defer cancel()
		if err := disp.Drain(dctx); err != nil {
			t.Fatalf("drain: %v", err)
		}
	}

	t.Run("issue_anchored", func(t *testing.T) {
		ref := "issue:42"
		r, st, parkSeq := mkRun(t, run.TriggerGitHubIssue, &ref, true)
		if err := ch.NotifyPageClassForRun(ctx, r.ID); err != nil {
			t.Fatalf("notify: %v", err)
		}
		drain(t)
		ds := take()
		if len(ds) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(ds))
		}
		e := decode(t, ds[0].body)
		if e.RunID != r.ID.String() || e.Repo != "acme/widgets" || e.SourceSequence != parkSeq ||
			e.Event != "plan_awaiting_approval" {
			t.Errorf("identity fields wrong: %+v", e)
		}
		if e.Issue == nil || e.Issue.Number != 42 || e.Links.Issue != "https://github.com/acme/widgets/issues/42" {
			t.Errorf("issue block wrong: %+v links=%+v", e.Issue, e.Links)
		}
		if e.Decision != "A plan is ready and awaiting your review" {
			t.Errorf("decision = %q", e.Decision)
		}
		if len(e.Verdicts) != 2 || e.Verdicts[0].ReviewerModel != "model-a" || e.Verdicts[1].Verdict != "approve" {
			t.Errorf("verdicts = %+v", e.Verdicts)
		}
		if e.Stage == nil || e.Stage.Type != string(run.StageTypePlan) || e.Stage.State != string(run.StageStateAwaitingApproval) {
			t.Errorf("stage = %+v (stage id %s)", e.Stage, st.ID)
		}
		// Gate latency is the BuildRunEconomics fold over the SAME chain.
		entries, _ := au.ListForRun(ctx, r.ID)
		want := pushGateLatency(BuildRunEconomics(r, entries, nil))
		if want.TotalWaitOnHumanSeconds < 8*60 {
			t.Fatalf("fixture produced no gate latency: %+v", want)
		}
		if e.GateLatency.TotalWaitOnHumanSeconds != want.TotalWaitOnHumanSeconds || len(e.GateLatency.Gates) != len(want.Gates) {
			t.Errorf("gate_latency = %+v, want %+v", e.GateLatency, want)
		}
		if e.Links.Run != "https://fishhawk.example.com/runs/"+r.ID.String() {
			t.Errorf("run link = %q", e.Links.Run)
		}
		if h := ds[0].headers.Get(pushnotify.HeaderDelivery); h != fmt.Sprintf("%s:%d", r.ID, parkSeq) {
			t.Errorf("X-Fishhawk-Delivery = %q", h)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(ds[0].body)
		if h := ds[0].headers.Get(pushnotify.HeaderSignature); h != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("signature header does not verify over the received body")
		}
		claims, _ := au.ListForRunByCategory(ctx, r.ID, CategoryPushNotificationSent)
		if len(claims) != 1 {
			t.Fatalf("committed claim rows = %d, want 1", len(claims))
		}
		var c struct {
			SourceSequence int64    `json:"source_sequence"`
			Sinks          []string `json:"sinks"`
		}
		_ = json.Unmarshal(claims[0].Payload, &c)
		if c.SourceSequence != parkSeq || len(c.Sinks) != 1 || c.Sinks[0] != "webhook" {
			t.Errorf("claim payload = %s", claims[0].Payload)
		}
		// A second notify re-reads the committed claim and sends nothing.
		_ = ch.NotifyStatusUpdateForRun(ctx, r.ID)
		drain(t)
		if n := len(take()); n != 0 {
			t.Errorf("re-notify delivered %d, want 0", n)
		}
	})

	t.Run("cli_triggered_not_issue_anchored", func(t *testing.T) {
		r, _, parkSeq := mkRun(t, run.TriggerCLI, nil, true)
		if err := ch.NotifyPageClassForRun(ctx, r.ID); err != nil {
			t.Fatalf("notify: %v", err)
		}
		drain(t)
		ds := take()
		if len(ds) != 1 {
			t.Fatalf("CLI-triggered run: deliveries = %d, want 1 (push must fire for every run)", len(ds))
		}
		e := decode(t, ds[0].body)
		if e.Issue != nil || e.Links.Issue != "" {
			t.Errorf("CLI run carried an issue block/link: %+v %+v", e.Issue, e.Links)
		}
		if e.SourceSequence != parkSeq || bytes.Contains(ds[0].body, []byte(`"issue"`)) {
			t.Errorf("CLI payload wrong: %s", ds[0].body)
		}
	})

	t.Run("no_parked_plan_delivers_nothing", func(t *testing.T) {
		ref := "issue:43"
		r, _, _ := mkRun(t, run.TriggerGitHubIssue, &ref, false)
		_ = ch.NotifyPageClassForRun(ctx, r.ID)
		drain(t)
		if n := len(take()); n != 0 {
			t.Errorf("unparked run delivered %d, want 0", n)
		}
	})
}

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// ---------------------------------------------------------------------
// Async / request-path (constraint 1).
// ---------------------------------------------------------------------

// A1: the notifier returns promptly while a sink is still blocked, and the
// claim has already landed.
func TestPushChannel_DoesNotBlockOnSlowSink(t *testing.T) {
	gate := make(chan struct{})
	sink := &recordingSink{name: "slow", gate: gate}
	h := newPushHarness(t, pushnotify.Options{SinkTimeout: time.Hour}, sink)
	t.Cleanup(func() { close(gate) })
	h.seedScopeAmendment()

	bound := timescale.D(500 * time.Millisecond)
	start := time.Now()
	if err := h.ch.NotifyPageClassForRun(context.Background(), h.runID); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if el := time.Since(start); el > bound {
		t.Fatalf("NotifyPageClassForRun took %v while the sink was blocked (bound %v): delivery is on the request path", el, bound)
	}
	if n := len(h.rows(t, CategoryPushNotificationSent)); n != 1 {
		t.Errorf("claim rows = %d, want 1", n)
	}
}

// A2: the REQUEST context is cancelled while the sink is blocked; at
// release the sink's ctx must still be live.
func TestDispatcher_DeliverySurvivesCallerContextCancellation(t *testing.T) {
	gate := make(chan struct{})
	sink := &recordingSink{name: "rec", gate: gate, entered: make(chan struct{}, 1)}
	h := newPushHarness(t, pushnotify.Options{SinkTimeout: timescale.D(10 * time.Second)}, sink)
	h.seedScopeAmendment()

	reqCtx, cancel := context.WithCancel(context.Background())
	if err := h.ch.NotifyPageClassForRun(reqCtx, h.runID); err != nil {
		t.Fatalf("notify: %v", err)
	}
	select {
	case <-sink.entered:
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("sink never entered Deliver")
	}
	cancel()
	close(gate)
	h.drain(t)
	evs, errs := sink.snapshot()
	if len(evs) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(evs))
	}
	if errs[0] != nil {
		t.Errorf("sink ctx.Err() at release = %v, want nil (worker ctx derived from the request ctx)", errs[0])
	}
}

// A4: a full queue drops without blocking and records a queue_full row.
func TestDispatcher_FullQueueDropsWithFailureRow(t *testing.T) {
	gate := make(chan struct{})
	sink := &recordingSink{name: "gated", gate: gate, entered: make(chan struct{}, 1)}
	h := newPushHarness(t, pushnotify.Options{QueueSize: 1, Workers: 1, SinkTimeout: time.Hour}, sink)
	t.Cleanup(func() { close(gate) })
	// First event occupies the worker.
	h.seedScopeAmendment()
	if err := h.ch.NotifyPageClassForRun(context.Background(), h.runID); err != nil {
		t.Fatalf("notify: %v", err)
	}
	select {
	case <-sink.entered:
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("worker never picked up the first event")
	}
	// Second fills the queue (size 1); third must drop.
	h.seedScopeAmendment()
	h.seedScopeAmendment()
	done := make(chan error, 1)
	go func() { done <- h.ch.NotifyPageClassForRun(context.Background(), h.runID) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("notify returned %v, want nil", err)
		}
	case <-time.After(timescale.D(2 * time.Second)):
		t.Fatal("NotifyPageClassForRun blocked on a full queue")
	}
	fails := h.rows(t, CategoryPushNotificationFailed)
	if len(fails) != 1 || fails[0]["sink"] != "*" || fails[0]["error"] != pushQueueFullReason {
		t.Fatalf("failure rows = %v, want one queue_full row with sink \"*\"", fails)
	}
	if !strings.Contains(h.logs.String(), "queue full") {
		t.Errorf("no queue-full WARN logged")
	}
}

// ---------------------------------------------------------------------
// At-most-once (constraint 2 / binding condition 3).
// ---------------------------------------------------------------------

// C1: the hook between the dedup read and the claim append waits until N
// callers arrived OR a scaled timeout. With the claim lock callers arrive
// one at a time, so only the first sends; without it all N arrive together,
// all read "unclaimed", and delivery count > 1.
func TestPushChannel_ConcurrentNotifiesDeliverExactlyOnce(t *testing.T) {
	sink := &recordingSink{name: "count"}
	h := newPushHarness(t, pushnotify.Options{}, sink)
	h.seedScopeAmendment()

	const n = 8
	wait := timescale.D(50 * time.Millisecond)
	var amu sync.Mutex
	arrived := 0
	all := make(chan struct{})
	h.ch.afterDedupRead = func(uuid.UUID) {
		amu.Lock()
		arrived++
		if arrived == n {
			close(all)
		}
		amu.Unlock()
		select {
		case <-all:
		case <-time.After(wait):
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.ch.NotifyPageClassForRun(context.Background(), h.runID)
		}()
	}
	wg.Wait()
	h.drain(t)
	if c := sink.count(); c != 1 {
		t.Errorf("deliveries = %d, want exactly 1", c)
	}
	if rows := h.rows(t, CategoryPushNotificationSent); len(rows) != 1 {
		t.Errorf("committed claim rows = %d, want exactly 1", len(rows))
	}
}

// C2: a failed claim append sends NOTHING and WARNs.
func TestPushChannel_ClaimBeforeDispatch(t *testing.T) {
	sink := &recordingSink{name: "count"}
	h := newPushHarness(t, pushnotify.Options{}, sink)
	h.au.failOnCat = CategoryPushNotificationSent
	h.seedScopeAmendment()
	if err := h.ch.NotifyPageClassForRun(context.Background(), h.runID); err != nil {
		t.Fatalf("notify returned %v, want nil", err)
	}
	h.drain(t)
	if c := sink.count(); c != 0 {
		t.Errorf("deliveries = %d after a failed claim, want 0", c)
	}
	if !strings.Contains(h.logs.String(), "claim append failed") {
		t.Errorf("no claim-failure WARN logged:\n%s", h.logs.String())
	}
}

// C3: an event already carrying a committed claim row never re-pushes.
func TestPushChannel_DoesNotRePushSamePageEvent(t *testing.T) {
	sink := &recordingSink{name: "count"}
	h := newPushHarness(t, pushnotify.Options{}, sink)
	seq := h.seedScopeAmendment()
	h.au.seed(h.runID, nil, CategoryPushNotificationSent, pushT0, map[string]any{"source_sequence": seq, "event": "scope_amendment"})
	for i := 0; i < 2; i++ {
		_ = h.ch.NotifyPageClassForRun(context.Background(), h.runID)
	}
	h.drain(t)
	if c := sink.count(); c != 0 {
		t.Errorf("deliveries = %d, want 0 for an already-claimed event", c)
	}
	if rows := h.rows(t, CategoryPushNotificationSent); len(rows) != 1 {
		t.Errorf("claim rows = %d, want exactly 1", len(rows))
	}
}

// C4 (AC7): a fixup re-park does not re-push the old reject; a genuinely
// new source sequence pushes once.
func TestPushChannel_FixupRepark_DoesNotRePush(t *testing.T) {
	sink := &recordingSink{name: "count"}
	h := newPushHarness(t, pushnotify.Options{}, sink)
	rej := h.au.seed(h.runID, nil, "implement_reviewed", pushT0, map[string]any{"verdict": "reject", "reviewer_model": "model-x"})
	_ = h.ch.NotifyPageClassForRun(context.Background(), h.runID)
	h.drain(t)
	if c := sink.count(); c != 1 {
		t.Fatalf("first reject deliveries = %d, want 1", c)
	}
	h.au.seed(h.runID, nil, "stage_fixup_triggered", pushT0.Add(time.Minute), map[string]any{})
	_ = h.ch.NotifyStatusUpdateForRun(context.Background(), h.runID)
	h.drain(t)
	if c := sink.count(); c != 1 {
		t.Fatalf("after fixup re-park deliveries = %d, want still 1", c)
	}
	rej2 := h.au.seed(h.runID, nil, "implement_reviewed", pushT0.Add(2*time.Minute), map[string]any{"verdict": "reject", "reviewer_model": "model-y"})
	_ = h.ch.NotifyPageClassForRun(context.Background(), h.runID)
	h.drain(t)
	evs, _ := sink.snapshot()
	if len(evs) != 2 || evs[0].SourceSequence != rej || evs[1].SourceSequence != rej2 {
		t.Fatalf("deliveries = %+v, want exactly [%d, %d]", evs, rej, rej2)
	}
	if len(evs[1].Verdicts) != 1 || evs[1].Verdicts[0].ReviewerModel != "model-y" {
		t.Errorf("second-round verdicts = %+v, want only model-y", evs[1].Verdicts)
	}
}

// A stale (already-arbitrated) reviewer reject is claimed but never sent.
func TestPushChannel_ResolvedRejectClaimedNotSent(t *testing.T) {
	sink := &recordingSink{name: "count"}
	h := newPushHarness(t, pushnotify.Options{}, sink)
	h.au.seed(h.runID, nil, "plan_reviewed", pushT0, map[string]any{"verdict": "reject"})
	h.au.seed(h.runID, nil, "approval_submitted", pushT0.Add(time.Minute), map[string]any{"decision": "approve"})
	_ = h.ch.NotifyPageClassForRun(context.Background(), h.runID)
	h.drain(t)
	if c := sink.count(); c != 0 {
		t.Errorf("deliveries = %d, want 0 for a resolved reject", c)
	}
	rows := h.rows(t, CategoryPushNotificationSent)
	if len(rows) != 1 || rows[0]["suppressed"] != "resolved" {
		t.Errorf("claim rows = %v, want one suppressed=resolved row", rows)
	}
}

// H1 (#5497): firePushes passes its already-loaded stages and run row to
// pageEventResolved, so a stall page whose episode ended (the stage was
// retried and re-failed) is claimed suppressed=resolved and never enqueued,
// while the same row against the live episode is delivered.
func TestPushChannel_ResolvedStallPageClaimedNotSent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refail     bool
		wantSent   int
		suppressed any
	}{
		{"live episode delivers", false, 1, nil},
		{"ended episode is suppressed", true, 0, "resolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingSink{name: "count"}
			h := newPushHarness(t, pushnotify.Options{}, sink)
			c := run.FailureC
			ended := pushT0
			st := &run.Stage{ID: uuid.New(), RunID: h.runID, Type: run.StageTypeImplement, State: run.StageStateFailed,
				FailureCategory: &c, EndedAt: &ended}
			key, _ := FailedStageStallEpisode(st)
			h.au.seed(h.runID, &st.ID, "stage_failed_awaiting_operator", pushT0.Add(time.Minute), map[string]any{
				"stage_id": st.ID.String(), "episode_key": key, "next_action": "fishhawk_retry_stage",
			})
			if tc.refail {
				later := pushT0.Add(time.Hour)
				st.EndedAt = &later
				st.SelfRetryCount = 1
			}
			h.runs.stages[h.runID] = []*run.Stage{st}
			_ = h.ch.NotifyPageClassForRun(context.Background(), h.runID)
			h.drain(t)
			if c := sink.count(); c != tc.wantSent {
				t.Errorf("deliveries = %d, want %d", c, tc.wantSent)
			}
			rows := h.rows(t, CategoryPushNotificationSent)
			if len(rows) != 1 || rows[0]["suppressed"] != tc.suppressed || rows[0]["event"] != "failed_stage_stalled" {
				t.Errorf("claim rows = %v, want one failed_stage_stalled claim with suppressed=%v", rows, tc.suppressed)
			}
		})
	}
}

// Concern 986dc02f (M4): firePushes reads the decomposition parent for a
// child-dispatch stall page. With the child's state and stage stamps
// unchanged, a terminal parent claims the page suppressed=resolved and
// enqueues nothing; a live parent delivers it.
func TestPushChannel_StallPageUnderTerminalParentClaimedNotSent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parent     run.State
		unreadable bool
		wantSent   int
		wantClaims int
		suppressed any
	}{
		{"live parent delivers", run.StateRunning, false, 1, 1, nil},
		{"terminal parent is suppressed", run.StateCancelled, false, 0, 1, "resolved"},
		// A parent read error claims and sends nothing (fail toward silence).
		{"unreadable parent sends and claims nothing", run.StateRunning, true, 0, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingSink{name: "count"}
			h := newPushHarness(t, pushnotify.Options{}, sink)
			parentID := uuid.New()
			if !tc.unreadable {
				h.runs.runs[parentID] = &run.Run{ID: parentID, State: tc.parent}
			}
			h.runs.runs[h.runID].State = run.StateRunning
			h.runs.runs[h.runID].DecomposedFrom = &parentID
			st := &run.Stage{ID: uuid.New(), RunID: h.runID, Type: run.StageTypeImplement, State: run.StageStatePending}
			key, _ := ChildDispatchStallEpisode(st)
			h.au.seed(h.runID, &st.ID, "child_dispatch_awaiting_operator", pushT0.Add(time.Minute), map[string]any{
				"stage_id": st.ID.String(), "episode_key": key, "next_action": "fishhawk_run_children",
				"next_action_target": parentID.String(),
			})
			h.runs.stages[h.runID] = []*run.Stage{st}
			_ = h.ch.NotifyPageClassForRun(context.Background(), h.runID)
			h.drain(t)
			if c := sink.count(); c != tc.wantSent {
				t.Errorf("deliveries = %d, want %d", c, tc.wantSent)
			}
			rows := h.rows(t, CategoryPushNotificationSent)
			if len(rows) != tc.wantClaims {
				t.Fatalf("claim rows = %v, want %d", rows, tc.wantClaims)
			}
			if tc.wantClaims == 1 && (rows[0]["suppressed"] != tc.suppressed || rows[0]["event"] != "child_dispatch_stalled") {
				t.Errorf("claim rows = %v, want one child_dispatch_stalled claim with suppressed=%v", rows, tc.suppressed)
			}
		})
	}
}

// ---------------------------------------------------------------------
// Outcome recording (constraint 3).
// ---------------------------------------------------------------------

// O1: a failing sink records a separate failure row; the notifier still
// returns nil and the claim row names the target sinks.
func TestPushChannel_SinkFailureRecordsFailureRow(t *testing.T) {
	failing := &recordingSink{name: "webhook", err: &pushnotify.DeliveryError{Sink: "webhook", Host: "hooks.example", Reason: "http status 500"}}
	h := newPushHarness(t, pushnotify.Options{}, failing)
	seq := h.seedScopeAmendment()
	if err := h.ch.NotifyPageClassForRun(context.Background(), h.runID); err != nil {
		t.Fatalf("notify returned %v, want nil", err)
	}
	h.drain(t)
	claims := h.rows(t, CategoryPushNotificationSent)
	if len(claims) != 1 || claims[0]["event"] != "scope_amendment" || claims[0]["source_sequence"] != float64(seq) {
		t.Fatalf("claim rows = %v", claims)
	}
	if sinks, _ := claims[0]["sinks"].([]any); len(sinks) != 1 || sinks[0] != "webhook" {
		t.Errorf("claim sinks = %v, want [webhook]", claims[0]["sinks"])
	}
	fails := h.rows(t, CategoryPushNotificationFailed)
	if len(fails) != 1 || fails[0]["sink"] != "webhook" || fails[0]["source_sequence"] != float64(seq) ||
		fails[0]["error"] != `push sink "webhook": hooks.example: http status 500` {
		t.Fatalf("failure rows = %v", fails)
	}
}

// O2 pair: neither push category is operator-timeline activity.
func TestPushCategoriesAreNotActivity(t *testing.T) {
	for _, c := range []string{CategoryPushNotificationSent, CategoryPushNotificationFailed} {
		if !audit.IsKnownCategory(c) {
			t.Errorf("%q not registered in audit/categories.go", c)
		}
		if _, ok := activityCategories[c]; ok {
			t.Errorf("%q is in activityCategories; push rows are delivery records, not activity", c)
		}
	}
}

// ---------------------------------------------------------------------
// Credential leaks (binding condition 2): canary in URL path, query and
// userinfo, plus the SMTP password; a transport error for every sink.
// ---------------------------------------------------------------------

func TestPushChannel_TransportErrorsLeakNoCredentials(t *testing.T) {
	const (
		canaryPath  = "CANARYPATH0001"
		canaryQuery = "CANARYQUERY0002"
		canaryUser  = "CANARYUSER0003"
		canaryPass  = "CANARYPASS0004"
		canarySMTP  = "CANARYSMTPPW0005"
		canarySec   = "CANARYSECRET0006"
	)
	url := "http://" + canaryUser + ":" + canaryPass + "@127.0.0.1:1/services/" + canaryPath + "?token=" + canaryQuery
	sinks, err := pushnotify.SinksFromEnv(envMap(map[string]string{
		pushnotify.EnvWebhookURL:      url,
		pushnotify.EnvWebhookSecret:   canarySec,
		pushnotify.EnvSlackWebhookURL: url,
		pushnotify.EnvEmailSMTPAddr:   "127.0.0.1:1",
		pushnotify.EnvEmailFrom:       "fishhawk@example.com",
		pushnotify.EnvEmailTo:         "ops@example.com",
		pushnotify.EnvEmailUsername:   "ops",
		pushnotify.EnvEmailPassword:   canarySMTP,
	}))
	if err != nil || len(sinks) != 3 {
		t.Fatalf("SinksFromEnv = %d sinks, %v", len(sinks), err)
	}
	h := newPushHarness(t, pushnotify.Options{SinkTimeout: timescale.D(5 * time.Second)}, sinks...)
	h.seedScopeAmendment()
	if err := h.ch.NotifyPageClassForRun(context.Background(), h.runID); err != nil {
		t.Fatalf("notify: %v", err)
	}
	h.drain(t)
	fails, _ := h.au.ListForRunByCategory(context.Background(), h.runID, CategoryPushNotificationFailed)
	if len(fails) != 3 {
		t.Fatalf("failure rows = %d, want 3 (one per sink)", len(fails))
	}
	var rows strings.Builder
	for _, f := range fails {
		rows.Write(f.Payload)
	}
	logs := h.logs.String()
	for _, name := range []string{"webhook", "slack", "email"} {
		if !strings.Contains(rows.String(), `"sink":"`+name+`"`) || !strings.Contains(logs, name) {
			t.Fatalf("sink %q absent from rows/logs — the leak assertion would pass vacuously\nrows=%s", name, rows.String())
		}
	}
	for _, c := range []string{canaryPath, canaryQuery, canaryUser, canaryPass, canarySMTP, canarySec} {
		if strings.Contains(rows.String(), c) {
			t.Errorf("canary %q leaked into a push_notification_failed row", c)
		}
		if strings.Contains(logs, c) {
			t.Errorf("canary %q leaked into a log record", c)
		}
	}
}

// ---------------------------------------------------------------------
// Documented payload contract.
// ---------------------------------------------------------------------

// TestDocumentedPayloadMatchesEventStruct reads the canonical fenced JSON
// block out of docs/notifications.md (between the push-payload markers) and
// asserts it decodes into pushnotify.Event with DisallowUnknownFields and
// re-marshals to the same field set — so the external contract cannot drift
// from the struct.
func TestDocumentedPayloadMatchesEventStruct(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "notifications.md"))
	if err != nil {
		t.Fatalf("read docs/notifications.md: %v", err)
	}
	const begin, end = "<!-- BEGIN canonical-payload -->", "<!-- END canonical-payload -->"
	s := string(doc)
	i, j := strings.Index(s, begin), strings.Index(s, end)
	if i < 0 || j < i {
		t.Fatalf("docs/notifications.md lacks the %s / %s markers", begin, end)
	}
	block := s[i+len(begin) : j]
	block = block[strings.Index(block, "```json")+len("```json"):]
	block = block[:strings.Index(block, "```")]

	var e pushnotify.Event
	dec := json.NewDecoder(strings.NewReader(block))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		t.Fatalf("documented payload does not decode into pushnotify.Event: %v", err)
	}
	if e.SourceSequence == 0 {
		t.Error("documented payload omits source_sequence")
	}
	var docFields, structFields map[string]any
	_ = json.Unmarshal([]byte(block), &docFields)
	b, _ := pushnotify.MarshalEvent(e)
	_ = json.Unmarshal(b, &structFields)
	if !sameKeys(docFields, structFields) {
		t.Errorf("field set drift:\n doc    = %v\n struct = %v", keysOf(docFields), keysOf(structFields))
	}
}

func sameKeys(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			return false
		}
		am, aok := av.(map[string]any)
		bm, bok := bv.(map[string]any)
		if aok != bok || (aok && !sameKeys(am, bm)) {
			return false
		}
	}
	return true
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ---------------------------------------------------------------------
// Run-less repository pages (#5769): PageRepository claims on the account's
// GLOBAL chain, then enqueues a run-less Event.
// ---------------------------------------------------------------------

// repoPage is a repository-anchored escalation page in account acct.
func repoPage(acct *uuid.UUID, seq int64) RepositoryPage {
	return RepositoryPage{
		AccountID:      acct,
		Repository:     "o/r",
		SourceSequence: seq,
		Event:          "crew_escalation_sent",
		CaptainSubject: "github:captain",
		Decision:       "Crew escalation to the captain",
		OccurredAt:     pushT0.Add(time.Minute),
	}
}

func decodePayload(t *testing.T, e *audit.Entry) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.Payload, &m); err != nil {
		t.Fatalf("decode %s payload: %v", e.Category, err)
	}
	return m
}

// claimSequenceFor returns the audit sequence of the run-less claim row whose
// payload names sourceSeq, failing the test when there is not exactly one.
func claimSequenceFor(t *testing.T, au *pushFakeAudit, sourceSeq int64) int64 {
	t.Helper()
	var found []int64
	for _, e := range au.globalRows(CategoryPushNotificationSent) {
		if decodePayload(t, e)["source_sequence"] == float64(sourceSeq) {
			found = append(found, e.Sequence)
		}
	}
	if len(found) != 1 {
		t.Fatalf("claim rows for source_sequence %d = %v; want exactly one", sourceSeq, found)
	}
	return found[0]
}

func awaitEntered(t *testing.T, sink *recordingSink, what string) {
	t.Helper()
	select {
	case <-sink.entered:
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatalf("sink never entered Deliver for %s", what)
	}
}

func TestPushChannel_PageRepository_ClaimThenEnqueue(t *testing.T) {
	sink := &recordingSink{name: "webhook"}
	h := newPushHarness(t, pushnotify.Options{}, sink)
	acct := uuid.New()
	res, err := h.ch.PageRepository(context.Background(), repoPage(&acct, 501))
	if err != nil {
		t.Fatalf("PageRepository: %v", err)
	}
	h.drain(t)

	claims := h.au.globalRows(CategoryPushNotificationSent)
	if len(claims) != 1 {
		t.Fatalf("global claim rows = %d; want 1", len(claims))
	}
	c := claims[0]
	if c.RunID != nil || c.AccountID == nil || *c.AccountID != acct {
		t.Fatalf("claim row run=%v account=%v; want the GLOBAL chain in account %s", c.RunID, c.AccountID, acct)
	}
	if m := decodePayload(t, c); m["source_sequence"] != float64(501) || m["repository"] != "o/r" ||
		m["captain_subject"] != "github:captain" || m["event"] != "crew_escalation_sent" {
		t.Fatalf("claim payload = %v", m)
	}
	if got := h.rows(t, CategoryPushNotificationSent); len(got) != 0 {
		t.Fatalf("a run-less page wrote a per-run claim: %v", got)
	}
	if len(res.Sinks) != 1 || res.Sinks[0] != "webhook" || len(res.ClaimSequences) != 1 || res.ClaimSequences[0] != c.Sequence {
		t.Fatalf("result = %+v; want sinks [webhook] and claim [%d]", res, c.Sequence)
	}

	evs, _ := sink.snapshot()
	if len(evs) != 1 {
		t.Fatalf("deliveries = %d; want 1", len(evs))
	}
	e := evs[0]
	if e.RunID != "" || e.RunShortID != "" || e.Event != "crew_escalation_sent" || e.Captain != "github:captain" ||
		e.Repo != "o/r" || e.SourceSequence != 501 || e.AccountID != acct.String() ||
		e.Decision != "Crew escalation to the captain" || e.Issue != nil || e.Stage != nil || e.Links != (pushnotify.Links{}) {
		t.Fatalf("delivered event = %+v; want a run-less escalation page", e)
	}
	if got := pushnotify.DeliveryID(e); got != "global:501" {
		t.Fatalf("delivery id = %q; want global:501", got)
	}
	if got := h.au.globalRows(CategoryPushNotificationFailed); len(got) != 0 {
		t.Fatalf("unexpected failure rows: %d", len(got))
	}
}

// A failed claim enqueues NOTHING: with the return-on-claim-failure deleted
// the Event reaches the sink. The (nil, nil) arm pins the nil-entry guard.
func TestPushChannel_PageRepository_ClaimFailureSendsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(*pushFakeAudit)
	}{
		{"append error", func(a *pushFakeAudit) { a.failOnCat = CategoryPushNotificationSent }},
		{"nil entry", func(a *pushFakeAudit) { a.globalNilEntry = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingSink{name: "webhook"}
			h := newPushHarness(t, pushnotify.Options{}, sink)
			tc.arm(h.au)
			acct := uuid.New()
			res, err := h.ch.PageRepository(context.Background(), repoPage(&acct, 502))
			if !errors.Is(err, ErrRepositoryPageClaimFailed) {
				t.Fatalf("err = %v; want ErrRepositoryPageClaimFailed", err)
			}
			if len(res.Sinks) != 0 || len(res.ClaimSequences) != 0 {
				t.Fatalf("result = %+v; want zero", res)
			}
			h.drain(t)
			if n := sink.count(); n != 0 {
				t.Fatalf("sink received %d events after a failed claim; want 0", n)
			}
			if !strings.Contains(h.logs.String(), "repository page claim append failed") {
				t.Errorf("no WARN for the failed claim")
			}
		})
	}
}

// saturate fills a QueueSize-1, single-worker dispatcher: page 601 is
// OBSERVED blocked in delivery, then page 602 fills the queue.
func saturate(t *testing.T, h *pushHarness, sink *recordingSink, pager RepositoryPager, acct *uuid.UUID) {
	t.Helper()
	if _, err := pager.PageRepository(context.Background(), repoPage(acct, 601)); err != nil {
		t.Fatalf("first page: %v", err)
	}
	awaitEntered(t, sink, "page 601")
	if _, err := pager.PageRepository(context.Background(), repoPage(acct, 602)); err != nil {
		t.Fatalf("queue-filling page: %v", err)
	}
	if got := h.au.globalRows(CategoryPushNotificationFailed); len(got) != 0 {
		t.Fatalf("failure rows before saturation = %d; want 0", len(got))
	}
}

func TestPushChannel_PageRepository_QueueFullRecordsFailure(t *testing.T) {
	gate := make(chan struct{})
	sink := &recordingSink{name: "gated", gate: gate, entered: make(chan struct{}, 1)}
	h := newPushHarness(t, pushnotify.Options{QueueSize: 1, Workers: 1, SinkTimeout: time.Hour}, sink)
	t.Cleanup(func() { close(gate) })
	acct := uuid.New()
	saturate(t, h, sink, h.ch, &acct)

	res, err := h.ch.PageRepository(context.Background(), repoPage(&acct, 603))
	if !errors.Is(err, ErrRepositoryPageQueueFull) {
		t.Fatalf("err = %v; want ErrRepositoryPageQueueFull", err)
	}
	claim := claimSequenceFor(t, h.au, 603)
	if len(res.Sinks) != 0 || len(res.ClaimSequences) != 1 || res.ClaimSequences[0] != claim {
		t.Fatalf("result = %+v; want no sinks and claim [%d]", res, claim)
	}
	fails := h.au.globalRows(CategoryPushNotificationFailed)
	if len(fails) != 1 {
		t.Fatalf("global failure rows = %d; want 1", len(fails))
	}
	if fails[0].AccountID == nil || *fails[0].AccountID != acct {
		t.Fatalf("failure row account = %v; want %s", fails[0].AccountID, acct)
	}
	if m := decodePayload(t, fails[0]); m["sink"] != "*" || m["error"] != pushQueueFullReason ||
		m["source_sequence"] != float64(603) || m["repository"] != "o/r" {
		t.Fatalf("failure payload = %v; want sink * queue_full for 603", m)
	}
}

// Approval condition 2 at the notifier seam: a REAL PushChannel saturated
// behind the REAL Router. The Router propagates the committed claim sequence
// beside ErrRepositoryPageQueueFull (server-side, the crew_escalation_page
// row cites it).
func TestRouter_PageRepository_QueueFullThroughRealPushChannel(t *testing.T) {
	gate := make(chan struct{})
	sink := &recordingSink{name: "gated", gate: gate, entered: make(chan struct{}, 1)}
	h := newPushHarness(t, pushnotify.Options{QueueSize: 1, Workers: 1, SinkTimeout: time.Hour}, sink)
	t.Cleanup(func() { close(gate) })
	router := NewRouter(h.ch)
	acct := uuid.New()
	saturate(t, h, sink, router, &acct)

	res, err := router.PageRepository(context.Background(), repoPage(&acct, 603))
	if !errors.Is(err, ErrRepositoryPageQueueFull) {
		t.Fatalf("err = %v; want ErrRepositoryPageQueueFull through the Router", err)
	}
	claim := claimSequenceFor(t, h.au, 603)
	if len(res.Sinks) != 0 || len(res.ClaimSequences) != 1 || res.ClaimSequences[0] != claim {
		t.Fatalf("Router result = %+v; want no sinks and the committed claim [%d]", res, claim)
	}
}

// Constraint 5f: a burst of run-less pages up to the queue bound does not
// starve run page-class events once it drains. Deterministic hooks only.
func TestPushChannel_RunPagesStillEnqueueAfterRunlessBurst(t *testing.T) {
	const queue = 4
	gate := make(chan struct{})
	var openGate sync.Once
	sink := &recordingSink{name: "gated", gate: gate, entered: make(chan struct{}, queue+1)}
	h := newPushHarness(t, pushnotify.Options{QueueSize: queue, Workers: 1, SinkTimeout: time.Hour}, sink)
	t.Cleanup(func() { openGate.Do(func() { close(gate) }) })
	acct := uuid.New()

	if _, err := h.ch.PageRepository(context.Background(), repoPage(&acct, 700)); err != nil {
		t.Fatalf("page 700: %v", err)
	}
	awaitEntered(t, sink, "page 700")
	for i := int64(1); i <= queue; i++ {
		if _, err := h.ch.PageRepository(context.Background(), repoPage(&acct, 700+i)); err != nil {
			t.Fatalf("page %d (queue slot %d of %d): %v", 700+i, i, queue, err)
		}
	}
	if got := h.au.globalRows(CategoryPushNotificationFailed); len(got) != 0 {
		t.Fatalf("burst within the bound dropped %d pages", len(got))
	}
	openGate.Do(func() { close(gate) })
	for i := int64(1); i <= queue; i++ {
		awaitEntered(t, sink, fmt.Sprintf("burst page %d", 700+i))
	}

	h.seedScopeAmendment()
	if err := h.ch.NotifyPageClassForRun(context.Background(), h.runID); err != nil {
		t.Fatalf("notify: %v", err)
	}
	h.drain(t)
	evs, _ := sink.snapshot()
	var runEvents int
	for _, e := range evs {
		if e.RunID == h.runID.String() && e.Event == "scope_amendment" {
			runEvents++
		}
	}
	if runEvents != 1 || len(evs) != queue+2 {
		t.Fatalf("deliveries = %d (run events %d); want %d run-less + 1 run event", len(evs), runEvents, queue+1)
	}
	if fails := h.rows(t, CategoryPushNotificationFailed); len(fails) != 0 {
		t.Fatalf("run chain carries failure rows after the burst drained: %v", fails)
	}
}

func TestPushChannel_PageRepository_NilIsNoOp(t *testing.T) {
	var ch *PushChannel
	if s := ch.RepositoryPageSinks(); len(s) != 0 {
		t.Fatalf("nil channel sinks = %v", s)
	}
	res, err := ch.PageRepository(context.Background(), repoPage(nil, 1))
	if err != nil || len(res.Sinks) != 0 || len(res.ClaimSequences) != 0 {
		t.Fatalf("nil channel PageRepository = %+v, %v; want zero, nil", res, err)
	}
	sink := &recordingSink{name: "webhook"}
	h := newPushHarness(t, pushnotify.Options{}, sink)
	if s := h.ch.RepositoryPageSinks(); len(s) != 1 || s[0] != "webhook" {
		t.Fatalf("RepositoryPageSinks = %v; want [webhook]", s)
	}
}

// A run-less outcome (empty RunID) chains its failure row GLOBALLY in the
// event's account partition. With the run-less branch deleted the recorder
// returns at uuid.Parse("") and writes nothing.
func TestPushOutcomeRecorder_RunLessFailureChainsGlobally(t *testing.T) {
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	derr := &pushnotify.DeliveryError{Sink: "webhook", Host: "hooks.example", Reason: "http status 500"}
	outcome := func(account string) pushnotify.Outcome {
		return pushnotify.Outcome{
			Event: pushnotify.Event{Event: "crew_escalation_sent", SourceSequence: 41, Repo: "o/r", AccountID: account},
			Sink:  "webhook", Err: derr,
		}
	}

	t.Run("tenant account", func(t *testing.T) {
		au := &pushFakeAudit{}
		acct := uuid.New()
		PushOutcomeRecorder(au, func() time.Time { return pushT0 }, log)(context.Background(), outcome(acct.String()))
		fails := au.globalRows(CategoryPushNotificationFailed)
		if len(fails) != 1 || fails[0].AccountID == nil || *fails[0].AccountID != acct {
			t.Fatalf("global failure rows = %d (account %v); want one in %s", len(fails), fails, acct)
		}
		if m := decodePayload(t, fails[0]); m["sink"] != "webhook" || m["source_sequence"] != float64(41) ||
			m["error"] != derr.Error() || m["repository"] != "o/r" {
			t.Fatalf("failure payload = %v", m)
		}
	})
	t.Run("untenanted", func(t *testing.T) {
		au := &pushFakeAudit{}
		PushOutcomeRecorder(au, func() time.Time { return pushT0 }, log)(context.Background(), outcome(""))
		fails := au.globalRows(CategoryPushNotificationFailed)
		if len(fails) != 1 || fails[0].AccountID != nil {
			t.Fatalf("global failure rows = %d; want one in the untenanted (nil) partition", len(fails))
		}
	})
	t.Run("unparseable account", func(t *testing.T) {
		au := &pushFakeAudit{}
		PushOutcomeRecorder(au, func() time.Time { return pushT0 }, log)(context.Background(), outcome("not-a-uuid"))
		if fails := au.globalRows(CategoryPushNotificationFailed); len(fails) != 0 {
			t.Fatalf("unparseable account wrote %d rows; want 0 (never mis-partitioned)", len(fails))
		}
		if !strings.Contains(logs.String(), "unparseable account id") {
			t.Errorf("no WARN for the unparseable account id")
		}
	})
}
