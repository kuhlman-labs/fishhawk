package server

// Postgres tests for the watch act-notice engine (#6019): the real audit
// repository (audit.GuardedChainAppender, the recipient's run-row lock), the
// real audit.NewSequenceReader paging, a stubbed watchCrewSend and the
// server's clock.

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

type watchActPG struct {
	pool  *pgxpool.Pool
	ar    audit.Repository
	s     *Server
	mu    sync.Mutex
	sent  map[uuid.UUID]int
	send  func(ctx context.Context, p crewmessage.SendParams) (int64, error)
	calls atomic.Int64
}

func newWatchActPG(t *testing.T) *watchActPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &watchActPG{pool: pool, ar: audit.NewPostgresRepository(pool), sent: map[uuid.UUID]int{}}
	f.s = New(Config{Addr: "127.0.0.1:0", AuditRepo: f.ar, AuditSequence: audit.NewSequenceReader(pool)})
	f.send = f.record
	prevSend, prevReady := watchCrewSend, watchCrewSendReady
	watchCrewSend = func(_ *Server, ctx context.Context, p crewmessage.SendParams) (int64, error) {
		f.mu.Lock()
		fn := f.send
		f.mu.Unlock()
		return fn(ctx, p)
	}
	watchCrewSendReady = func(*Server) bool { return true }
	t.Cleanup(func() { watchCrewSend, watchCrewSendReady = prevSend, prevReady })
	return f
}

// record parses the document and counts it per anchor run.
func (f *watchActPG) record(_ context.Context, p crewmessage.SendParams) (int64, error) {
	msg, err := crewmessage.Parse(p.RawMessage)
	if err != nil {
		return 0, err
	}
	id := uuid.MustParse(msg.Anchor.RunID)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[id]++
	return f.calls.Add(1), nil
}

func (f *watchActPG) sends(id uuid.UUID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[id]
}

func (f *watchActPG) seedRun(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, 'kuhlman-labs/fishhawk', 'feature_change', 'sha', 'cli', 'running', 'local')`, id); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	return id
}

func (f *watchActPG) seed(t *testing.T, runID uuid.UUID, category, actor string, ts time.Time, payload any) *audit.Entry {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	kind := actorKindForSubject(actor)
	e, err := f.ar.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: ts, Category: category, ActorKind: &kind, ActorSubject: &actor, Payload: raw,
	})
	if err != nil {
		t.Fatalf("seed %s: %v", category, err)
	}
	return e
}

func (f *watchActPG) seedAct(t *testing.T, runID uuid.UUID, actor string, ts time.Time) *audit.Entry {
	t.Helper()
	return f.seed(t, runID, CategoryMergeQueuePromoted, actor, ts, map[string]any{
		"run_id": runID.String(), "reason": "r", "actor": actor, "notice_runs": []string{runID.String()},
	})
}

func (f *watchActPG) phases(t *testing.T, rcpt uuid.UUID, actSeq int64) map[string]int {
	t.Helper()
	rows, err := f.ar.ListForRunByCategory(context.Background(), rcpt, CategoryWatchActNotice)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, e := range rows {
		var p watchActNoticePayload
		if json.Unmarshal(e.Payload, &p) == nil && p.ActSequence == actSeq {
			out[p.Phase]++
		}
	}
	return out
}

// B19 (C2): the unsent act U is the NEWEST watch act, behind 600 older
// settled watch acts (outside a single 500-row page), and 600 human
// promotion rows are newer than U. One tick writes U's sent row.
// Counterfactuals: read only the first page of watch acts -> U missed; scan
// AuditRepo.ListAll{merge_queue_promoted, Limit 500} instead -> U is outside
// the newest 500.
func TestWatchActNoticeSweep_SaturationStillRetries(t *testing.T) {
	f := newWatchActPG(t)
	old := time.Now().UTC().Add(-2 * time.Hour)
	settledRun := f.seedRun(t)
	for i := 0; i < 600; i++ {
		act := f.seedAct(t, settledRun, "watch/kuhlman-labs/fishhawk", old)
		c := f.seed(t, settledRun, CategoryWatchActNotice, runDispatchHoldSystemActor, old, watchActNoticePayload{
			Phase: holdNoticePhaseClaimed, ActCategory: CategoryMergeQueuePromoted, ActSequence: act.Sequence, Attempt: 1})
		f.seed(t, settledRun, CategoryWatchActNotice, runDispatchHoldSystemActor, old, watchActNoticePayload{
			Phase: holdNoticePhaseSent, ActCategory: CategoryMergeQueuePromoted, ActSequence: act.Sequence, ClaimSequence: c.Sequence, CrewSequence: 1})
	}
	uRun := f.seedRun(t)
	u := f.seedAct(t, uRun, "watch/kuhlman-labs/fishhawk", old)
	c := f.seed(t, uRun, CategoryWatchActNotice, runDispatchHoldSystemActor, old.Add(time.Minute), watchActNoticePayload{
		Phase: holdNoticePhaseClaimed, ActCategory: CategoryMergeQueuePromoted, ActSequence: u.Sequence, Attempt: 1})
	f.seed(t, uRun, CategoryWatchActNotice, runDispatchHoldSystemActor, old.Add(time.Minute), watchActNoticePayload{
		Phase: holdNoticePhaseFailed, ActCategory: CategoryMergeQueuePromoted, ActSequence: u.Sequence, ClaimSequence: c.Sequence, ErrorClass: holdNoticeErrorClassSend})
	humanRun := f.seedRun(t)
	for i := 0; i < 600; i++ {
		f.seedAct(t, humanRun, "user:alice", old)
	}
	f.s.sweepWatchActNotices(context.Background(), newWatchActSweepState())
	if ph := f.phases(t, uRun, u.Sequence); ph[holdNoticePhaseSent] != 1 || f.sends(uRun) != 1 {
		t.Fatalf("U's phases = %v sends = %d; want one sent row after one tick", ph, f.sends(uRun))
	}
	if n := f.sends(settledRun) + f.sends(humanRun); n != 0 {
		t.Fatalf("settled or human acts were sent %d notices", n)
	}
}

// B20 (C2): an obligation older than any former lookback window (30 days) is
// still delivered on one tick. Counterfactual: a 24-hour timestamp cutoff on
// the act filter -> U skipped.
func TestWatchActNoticeSweep_ObligationOlderThanFormerLookback(t *testing.T) {
	f := newWatchActPG(t)
	uRun := f.seedRun(t)
	u := f.seedAct(t, uRun, "watch/kuhlman-labs/fishhawk", time.Now().UTC().Add(-30*24*time.Hour))
	f.s.sweepWatchActNotices(context.Background(), newWatchActSweepState())
	if ph := f.phases(t, uRun, u.Sequence); ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("30-day-old act phases = %v, want sent", ph)
	}
}

// B21 (C4): two concurrent deliverers through the real AppendChainedGuarded
// and the recipient's run-row lock: exactly one send. Both pass their
// out-of-lock pre-read before either claims (a barrier in the hook), and the
// winner's send is held until the loser returns, so the loser's guard sees an
// in-lease claim with no outcome. Counterfactual: make the guard ignore an
// in-lease claim -> two sends.
func TestWatchActNotice_ClaimGuardOnPostgres(t *testing.T) {
	f := newWatchActPG(t)
	rcpt := f.seedRun(t)
	act := f.seedAct(t, rcpt, "watch/kuhlman-labs/fishhawk", time.Now().UTC())
	var arrived sync.WaitGroup
	arrived.Add(2)
	prev := watchActNoticeBeforeClaim
	watchActNoticeBeforeClaim = func(context.Context, uuid.UUID, int64) { arrived.Done(); arrived.Wait() }
	t.Cleanup(func() { watchActNoticeBeforeClaim = prev })
	loserDone := make(chan struct{}, 2)
	var first atomic.Bool
	f.mu.Lock()
	f.send = func(ctx context.Context, p crewmessage.SendParams) (int64, error) {
		if first.CompareAndSwap(false, true) {
			select {
			case <-loserDone:
			case <-time.After(10 * time.Second):
			}
		}
		return f.record(ctx, p)
	}
	f.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.s.deliverWatchActNotices(context.Background(), act, nil, nil)
			loserDone <- struct{}{}
		}()
	}
	wg.Wait()
	if n := f.sends(rcpt); n != 1 {
		t.Fatalf("sends = %d, want exactly 1", n)
	}
	if ph := f.phases(t, rcpt, act.Sequence); ph[holdNoticePhaseClaimed] != 1 || ph[holdNoticePhaseSent] != 1 {
		t.Fatalf("phases = %v, want one claim and one sent", ph)
	}
}
