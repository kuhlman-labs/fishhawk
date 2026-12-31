package concurrency

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Every time fixture here is set by SQL relative to the database clock.
// dispatched_at is backdated with a direct UPDATE (the 0072 trigger stamps
// only on a transition INTO dispatched), and every such backdate moves the
// slot row's held_dispatched_at with it so the holder stays the SAME attempt
// the row admitted (approval condition 5). updated_at is never used: the 0001
// trigger overwrites it.

const testGroup = "local-implement:h1"

type fixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	repo  run.Repository
	store *PostgresStore
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := pgtest.NewPool(t)
	return &fixture{t: t, pool: pool, repo: run.NewPostgresRepository(pool), store: NewPostgresStore(pool)}
}

// stage creates a run with one implement stage parked at
// awaiting_host_dispatch.
func (f *fixture) stage() *run.Stage {
	f.t.Helper()
	ctx := context.Background()
	r, err := f.repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		f.t.Fatalf("create run: %v", err)
	}
	st, err := f.repo.CreateStage(ctx, run.CreateStageParams{
		RunID: r.ID, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		f.t.Fatalf("create stage: %v", err)
	}
	st, err = f.repo.TransitionStage(ctx, st.ID, run.StageStateAwaitingHostDispatch, nil)
	if err != nil {
		f.t.Fatalf("park stage: %v", err)
	}
	return st
}

func req(st *run.Stage, limit int) Request {
	return Request{StageID: st.ID, RunID: st.RunID, From: run.StageStateAwaitingHostDispatch, GroupKey: testGroup, Limit: limit, Host: "h1"}
}

func (f *fixture) admit(st *run.Stage, limit int) Admission {
	f.t.Helper()
	a, err := f.store.Admit(context.Background(), req(st, limit))
	if err != nil {
		f.t.Fatalf("Admit(%s): %v", st.ID, err)
	}
	return a
}

func (f *fixture) mustAdmit(st *run.Stage) Admission {
	f.t.Helper()
	a := f.admit(st, 1)
	if !a.Admitted {
		f.t.Fatalf("Admit(%s) = queued at position %d (holders %v), want admitted", st.ID, a.Position, a.Holders)
	}
	return a
}

func (f *fixture) mustQueue(st *run.Stage, wantPos int) Admission {
	f.t.Helper()
	a := f.admit(st, 1)
	if a.Admitted {
		f.t.Fatalf("Admit(%s) admitted, want queued at position %d", st.ID, wantPos)
	}
	if a.Position != wantPos {
		f.t.Fatalf("Admit(%s) position = %d, want %d", st.ID, a.Position, wantPos)
	}
	return a
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *fixture) stageState(id uuid.UUID) run.StageState {
	f.t.Helper()
	st, err := f.repo.GetStage(context.Background(), id)
	if err != nil {
		f.t.Fatalf("get stage: %v", err)
	}
	return st.State
}

type slotRow struct {
	state      string
	enqueuedAt time.Time
	lastSeenAt time.Time
	acquiredAt *time.Time
}

func (f *fixture) slot(id uuid.UUID) (slotRow, bool) {
	f.t.Helper()
	var r slotRow
	err := f.pool.QueryRow(context.Background(),
		`SELECT state, enqueued_at, last_seen_at, acquired_at FROM stage_concurrency_slots WHERE stage_id = $1`, id).
		Scan(&r.state, &r.enqueuedAt, &r.lastSeenAt, &r.acquiredAt)
	if err != nil {
		return slotRow{}, false
	}
	return r, true
}

func (f *fixture) to(id uuid.UUID, states ...run.StageState) {
	f.t.Helper()
	for _, s := range states {
		if _, err := f.repo.TransitionStage(context.Background(), id, s, nil); err != nil {
			f.t.Fatalf("transition %s -> %s: %v", id, s, err)
		}
	}
}

// backdateHolder moves a holder's dispatched_at back by `ago` AND keeps the
// slot row's held_dispatched_at on the same attempt.
func (f *fixture) backdateHolder(id uuid.UUID, ago string) {
	f.t.Helper()
	f.exec(`UPDATE stages SET dispatched_at = now() - $2::interval WHERE id = $1`, id, ago)
	f.exec(`UPDATE stage_concurrency_slots s SET held_dispatched_at = st.dispatched_at FROM stages st WHERE st.id = s.stage_id AND s.stage_id = $1`, id)
}

func (f *fixture) staleQueued(id uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE stage_concurrency_slots SET last_seen_at = clock_timestamp() - interval '61 seconds' WHERE stage_id = $1`, id)
}

// holdGroupLock takes the group's advisory lock on a dedicated connection so
// the next Admit misses it deterministically; the returned func releases it.
func (f *fixture) holdGroupLock() func() {
	f.t.Helper()
	ctx := context.Background()
	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		f.t.Fatalf("acquire: %v", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey(nil, testGroup)); err != nil {
		f.t.Fatalf("hold group lock: %v", err)
	}
	return func() {
		_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, lockKey(nil, testGroup))
		conn.Release()
	}
}

func TestAdmit_SecondQueuedBehindHolder(t *testing.T) {
	f := newFixture(t)
	a, b := f.stage(), f.stage()
	adm := f.mustAdmit(a)
	if adm.Stage == nil || adm.Stage.State != run.StageStateDispatched || adm.Stage.DispatchedAt == nil {
		t.Fatalf("admitted stage = %+v, want dispatched with dispatched_at", adm.Stage)
	}
	if row, _ := f.slot(a.ID); row.state != "held" {
		t.Fatalf("A slot state = %q, want held", row.state)
	}
	q := f.mustQueue(b, 1)
	if len(q.Holders) != 1 || q.Holders[0].StageID != a.ID || q.Holders[0].RunID != a.RunID {
		t.Fatalf("B holders = %+v, want [A]", q.Holders)
	}
	if !q.NewlyQueued || q.Contended {
		t.Fatalf("B NewlyQueued=%v Contended=%v, want true/false", q.NewlyQueued, q.Contended)
	}
	if got := f.stageState(b.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("B stage = %s, want awaiting_host_dispatch (queued, never transitioned)", got)
	}
	// A second poll is not a new queue episode.
	if again := f.mustQueue(b, 1); again.NewlyQueued || !again.EnqueuedAt.Equal(q.EnqueuedAt) {
		t.Fatalf("second poll NewlyQueued=%v enqueued_at %v→%v, want false and unchanged", again.NewlyQueued, q.EnqueuedAt, again.EnqueuedAt)
	}
}

func TestAdmit_EmptyHoldersRenderAsList(t *testing.T) {
	f := newFixture(t)
	a := f.mustAdmit(f.stage())
	if a.Holders == nil {
		t.Fatal("Holders is nil, want an empty non-nil slice")
	}
	b, err := json.Marshal(a.Holders)
	if err != nil || string(b) != "[]" {
		t.Fatalf("holders JSON = %s (%v), want []", b, err)
	}
}

func TestAdmit_ReleasesWhenHolderSettlesOrParks(t *testing.T) {
	f := newFixture(t)
	a, b, c := f.stage(), f.stage(), f.stage()
	f.mustAdmit(a)
	f.mustQueue(b, 1)
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.mustAdmit(b)

	// B parks at a scope decision: not dispatched/running, so it releases.
	f.mustQueue(c, 1)
	f.to(b.ID, run.StageStateRunning, run.StageStateAwaitingScopeDecision)
	f.mustAdmit(c)
}

func TestAdmit_FIFO(t *testing.T) {
	f := newFixture(t)
	a, b, c := f.stage(), f.stage(), f.stage()
	f.mustAdmit(a)
	f.mustQueue(b, 1)
	f.mustQueue(c, 2)
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.mustQueue(c, 2) // B is still ahead
	f.mustAdmit(b)
}

func TestAdmit_StaleWaiterSkipped(t *testing.T) {
	f := newFixture(t)
	a, b, c := f.stage(), f.stage(), f.stage()
	f.mustAdmit(a)
	q := f.mustQueue(b, 1)
	f.mustQueue(c, 2)
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.staleQueued(b.ID)
	f.mustAdmit(c)
	// B's next poll restarts at the tail of a new episode.
	again := f.mustQueue(b, 1)
	if !again.NewlyQueued || !again.EnqueuedAt.After(q.EnqueuedAt) {
		t.Fatalf("B after stale: NewlyQueued=%v enqueued_at %v→%v, want a restart at the tail", again.NewlyQueued, q.EnqueuedAt, again.EnqueuedAt)
	}
}

// TestAdmit_StaleWaiterRestartsAtTailOnLockMiss is approval condition 1's
// interleaving: B goes stale while C stays fresh, B then MISSES the group
// lock and refreshes, and on B's next lock hit C is still ahead of B.
func TestAdmit_StaleWaiterRestartsAtTailOnLockMiss(t *testing.T) {
	f := newFixture(t)
	a, b, c := f.stage(), f.stage(), f.stage()
	f.mustAdmit(a)
	before := f.mustQueue(b, 1)
	f.mustQueue(c, 2)
	f.staleQueued(b.ID)

	release := f.holdGroupLock()
	miss := f.admit(b, 1)
	release()
	if !miss.Contended || miss.Admitted {
		t.Fatalf("B under a held group lock: Contended=%v Admitted=%v, want a contended queue", miss.Contended, miss.Admitted)
	}
	row, _ := f.slot(b.ID)
	if row.state != "queued" || !row.enqueuedAt.After(before.EnqueuedAt) || !miss.NewlyQueued {
		t.Fatalf("B row after contended refresh = %+v (NewlyQueued=%v), want queued with enqueued_at restarted past %v", row, miss.NewlyQueued, before.EnqueuedAt)
	}
	if miss.Position != 2 {
		t.Fatalf("B contended position = %d, want 2 (behind C)", miss.Position)
	}
	// #5725: the contended (lock-miss) verdict reports the forfeit too.
	assertStaleForfeit(t, "B contended", miss, before.EnqueuedAt)
	f.mustQueue(b, 2) // lock hit: C still ahead
	f.mustQueue(c, 1)
}

// assertStaleForfeit checks a queued verdict reports a stale restart's
// forfeit (#5725): the reason, the previous episode's enqueued_at and a
// refresh gap past the 61s staleQueued backdate.
func assertStaleForfeit(t *testing.T, who string, a Admission, prevEnqueued time.Time) {
	t.Helper()
	if !a.NewlyQueued || a.RestartReason != RestartReasonStale {
		t.Fatalf("%s: NewlyQueued=%v RestartReason=%q, want true and %q", who, a.NewlyQueued, a.RestartReason, RestartReasonStale)
	}
	if a.PreviousEnqueuedAt == nil || !a.PreviousEnqueuedAt.Equal(prevEnqueued) {
		t.Fatalf("%s: PreviousEnqueuedAt=%v, want %v", who, a.PreviousEnqueuedAt, prevEnqueued)
	}
	if a.RefreshGap < 61*time.Second {
		t.Fatalf("%s: RefreshGap=%v, want >= 61s (the staleQueued backdate)", who, a.RefreshGap)
	}
	if !a.EnqueuedAt.After(prevEnqueued) {
		t.Fatalf("%s: EnqueuedAt=%v, want a tail restart after %v", who, a.EnqueuedAt, prevEnqueued)
	}
}

// assertNoForfeit checks a verdict carries none of the stale-restart fields.
func assertNoForfeit(t *testing.T, who string, a Admission) {
	t.Helper()
	if a.RestartReason != "" || a.PreviousEnqueuedAt != nil || a.RefreshGap != 0 {
		t.Fatalf("%s: RestartReason=%q PreviousEnqueuedAt=%v RefreshGap=%v, want none (no stale row)", who, a.RestartReason, a.PreviousEnqueuedAt, a.RefreshGap)
	}
}

// TestAdmit_StaleRestartRecordsForfeit (#5725): a waiter whose queued row went
// stale past QueueTTL restarts at the tail on a lock hit and the verdict
// reports what it forfeited; the next fresh poll (the keep arm) reports none.
func TestAdmit_StaleRestartRecordsForfeit(t *testing.T) {
	f := newFixture(t)
	a, b := f.stage(), f.stage()
	f.mustAdmit(a)
	first := f.mustQueue(b, 1)
	assertNoForfeit(t, "B first enqueue", first)
	f.staleQueued(b.ID)
	again := f.mustQueue(b, 1)
	if again.Contended {
		t.Fatal("B re-ask Contended = true, want a lock hit")
	}
	assertStaleForfeit(t, "B stale re-ask", again, first.EnqueuedAt)
	keep := f.mustQueue(b, 1)
	if keep.NewlyQueued || !keep.EnqueuedAt.Equal(again.EnqueuedAt) {
		t.Fatalf("B fresh poll NewlyQueued=%v enqueued_at %v→%v, want the keep arm", keep.NewlyQueued, again.EnqueuedAt, keep.EnqueuedAt)
	}
	assertNoForfeit(t, "B fresh poll", keep)
	// An admitted verdict never carries the forfeit.
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	assertNoForfeit(t, "B admitted", f.mustAdmit(b))
}

// TestAdmit_FreshEnqueueRecordsNoForfeit (#5725): a first enqueue restarts
// (no rows) but no queued row was stale, so it reports no forfeit.
func TestAdmit_FreshEnqueueRecordsNoForfeit(t *testing.T) {
	f := newFixture(t)
	a, b := f.stage(), f.stage()
	f.mustAdmit(a)
	q := f.mustQueue(b, 1)
	if !q.NewlyQueued {
		t.Fatal("B first enqueue NewlyQueued = false, want true")
	}
	assertNoForfeit(t, "B first enqueue", q)
}

// TestAdmit_HeldPreviousEpisodeRestartRecordsNoForfeit (#5725): the re-open
// shape of TestAdmit_HeldPreviousEpisodeRestartsOnLockMiss. The episode-1
// HELD row is also backdated past QueueTTL, so the restart rule fires on the
// held row and the staleness clause alike, but a held row is not a forfeited
// queue place: no forfeit is reported.
func TestAdmit_HeldPreviousEpisodeRestartRecordsNoForfeit(t *testing.T) {
	f := newFixture(t)
	a, b := f.stage(), f.stage()
	f.mustAdmit(a)
	f.to(a.ID, run.StageStateRunning, run.StageStateAwaitingApproval, run.StageStatePending, run.StageStateAwaitingHostDispatch)
	f.mustAdmit(b)
	f.staleQueued(a.ID) // backdates the held row's last_seen_at too
	old, _ := f.slot(a.ID)
	if old.state != "held" || old.acquiredAt == nil {
		t.Fatalf("A row before = %+v, want the episode-1 held row", old)
	}
	q := f.mustQueue(a, 1)
	row, _ := f.slot(a.ID)
	if !q.NewlyQueued || row.state != "queued" || !row.enqueuedAt.After(*old.acquiredAt) {
		t.Fatalf("A after re-ask: NewlyQueued=%v row=%+v, want queued restarted after %v", q.NewlyQueued, row, *old.acquiredAt)
	}
	assertNoForfeit(t, "A held previous episode restart", q)
}

// TestAdmit_StaleRestartRecordsForfeitMultiGroup (#5725): a two-group set
// whose rows both went stale reports ONE forfeit whose previous enqueued_at is
// the rows' shared enqueued_at.
func TestAdmit_StaleRestartRecordsForfeitMultiGroup(t *testing.T) {
	f := newFixture(t)
	h, s := f.stage(), f.stage()
	f.mustAdmitSet(h, gr(mg1, 1))
	first := f.mustQueueSet(s, 1, gr(mg1, 1), gr(mg2, 1))
	assertNoForfeit(t, "S first enqueue", first)
	rows := f.setRows(s.ID)
	if len(rows) != 2 || !rows[0].enqueuedAt.Equal(rows[1].enqueuedAt) || !rows[0].enqueuedAt.Equal(first.EnqueuedAt) {
		t.Fatalf("S rows = %+v, want two rows sharing enqueued_at %v", rows, first.EnqueuedAt)
	}
	f.staleQueued(s.ID)
	again := f.mustQueueSet(s, 1, gr(mg1, 1), gr(mg2, 1))
	assertStaleForfeit(t, "S stale re-ask", again, rows[0].enqueuedAt)
}

// TestAdmit_HeldPreviousEpisodeRestartsOnLockMiss is condition 7's second
// contended-path case: a previous-episode held row restarts as queued on a
// lock miss.
func TestAdmit_HeldPreviousEpisodeRestartsOnLockMiss(t *testing.T) {
	f := newFixture(t)
	a, b := f.stage(), f.stage()
	f.mustAdmit(a)
	// Re-open A (fix-up shape) and park it for host dispatch again.
	f.to(a.ID, run.StageStateRunning, run.StageStateAwaitingApproval, run.StageStatePending, run.StageStateAwaitingHostDispatch)
	f.mustAdmit(b)
	old, _ := f.slot(a.ID)
	if old.state != "held" || old.acquiredAt == nil {
		t.Fatalf("A row before = %+v, want the episode-1 held row", old)
	}

	release := f.holdGroupLock()
	miss := f.admit(a, 1)
	release()
	row, _ := f.slot(a.ID)
	if !miss.Contended || row.state != "queued" || !row.enqueuedAt.After(*old.acquiredAt) || row.acquiredAt != nil {
		t.Fatalf("A after contended refresh: Contended=%v row=%+v, want queued restarted after %v", miss.Contended, row, *old.acquiredAt)
	}
}

func TestAdmit_LivenessBackstop(t *testing.T) {
	t.Run("running past RunningStaleAfter without heartbeat releases", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.stage(), f.stage()
		f.mustAdmit(a)
		f.to(a.ID, run.StageStateRunning)
		f.backdateHolder(a.ID, "46 minutes")
		f.mustAdmit(b)
	})
	t.Run("dispatched past DispatchedStaleAfter releases, running at the same age holds", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.stage(), f.stage()
		f.mustAdmit(a)
		f.backdateHolder(a.ID, "20 minutes")
		f.mustAdmit(b)

		g := newFixture(t)
		c, d := g.stage(), g.stage()
		g.mustAdmit(c)
		g.to(c.ID, run.StageStateRunning)
		g.backdateHolder(c.ID, "20 minutes")
		g.mustQueue(d, 1)
	})
	t.Run("fresh heartbeat keeps a holder past the backstop", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.stage(), f.stage()
		f.mustAdmit(a)
		f.to(a.ID, run.StageStateRunning)
		f.backdateHolder(a.ID, "46 minutes")
		f.exec(`UPDATE stages SET progress = jsonb_build_object('reported_at', to_jsonb(now())) WHERE id = $1`, a.ID)
		q := f.mustQueue(b, 1)
		if len(q.Holders) != 1 || q.Holders[0].StageID != a.ID {
			t.Fatalf("holders = %+v, want [A] kept live by its heartbeat", q.Holders)
		}
	})
	for _, bad := range []string{`"garbage"`, `"infinity"`, `"2026-13-45T00:00:00Z"`, `12`} {
		t.Run("malformed heartbeat "+bad+" falls back to dispatched_at", func(t *testing.T) {
			f := newFixture(t)
			a, b := f.stage(), f.stage()
			f.mustAdmit(a)
			f.to(a.ID, run.StageStateRunning)
			f.backdateHolder(a.ID, "46 minutes")
			f.exec(`UPDATE stages SET progress = jsonb_build_object('reported_at', $2::jsonb) WHERE id = $1`, a.ID, bad)
			f.mustAdmit(b)
		})
	}
}

func TestAdmit_StaleHeldRowFromPreviousEpisode(t *testing.T) {
	t.Run("re-opened holder queues behind the live holder", func(t *testing.T) {
		f := newFixture(t)
		a, b, c := f.stage(), f.stage(), f.stage()
		f.mustAdmit(a)
		f.to(a.ID, run.StageStateRunning, run.StageStateAwaitingApproval, run.StageStatePending, run.StageStateAwaitingHostDispatch)
		f.mustAdmit(b)
		old, _ := f.slot(a.ID)
		q := f.mustQueue(a, 1)
		row, _ := f.slot(a.ID)
		if row.state != "queued" || !row.enqueuedAt.After(*old.acquiredAt) || !q.NewlyQueued {
			t.Fatalf("A row = %+v NewlyQueued=%v, want queued, restarted after %v", row, q.NewlyQueued, *old.acquiredAt)
		}
		if len(q.Holders) != 1 || q.Holders[0].StageID != b.ID {
			t.Fatalf("holders = %+v, want [B] (A's old held row must not count)", q.Holders)
		}
		f.mustQueue(c, 2)
	})
	t.Run("a bypass re-dispatch is not the admitted attempt", func(t *testing.T) {
		f := newFixture(t)
		a, b := f.stage(), f.stage()
		f.mustAdmit(a)
		f.to(a.ID, run.StageStateRunning, run.StageStateAwaitingApproval, run.StageStatePending)
		// Bypass: straight to dispatched without the marker → a new dispatched_at.
		f.exec(`UPDATE stages SET state = 'dispatched' WHERE id = $1`, a.ID)
		f.mustAdmit(b)
	})
}

// TestAdmit_FailedTransactionCommitsNothing is the ONE failure contract: an
// error after the CAS rolls the whole admission back.
func TestAdmit_FailedTransactionCommitsNothing(t *testing.T) {
	boom := errors.New("injected after CAS")
	t.Run("never queued: nothing written, next stage admitted", func(t *testing.T) {
		f := newFixture(t)
		a, c := f.stage(), f.stage()
		f.store.afterCAS = func(context.Context) error { return boom }
		if _, err := f.store.Admit(context.Background(), req(a, 1)); !errors.Is(err, boom) {
			t.Fatalf("Admit err = %v, want the injected error", err)
		}
		f.store.afterCAS = nil
		if got := f.stageState(a.ID); got != run.StageStateAwaitingHostDispatch {
			t.Fatalf("A stage after failed admission = %s, want awaiting_host_dispatch", got)
		}
		if _, ok := f.slot(a.ID); ok {
			t.Fatal("A slot row exists after a failed admission, want none")
		}
		f.mustAdmit(c)
	})
	t.Run("queued before: row unchanged, next stage queues behind it until stale", func(t *testing.T) {
		f := newFixture(t)
		a, b, c := f.stage(), f.stage(), f.stage()
		f.mustAdmit(a)
		f.mustQueue(b, 1)
		before, _ := f.slot(b.ID)
		f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
		f.store.afterCAS = func(context.Context) error { return boom }
		if _, err := f.store.Admit(context.Background(), req(b, 1)); !errors.Is(err, boom) {
			t.Fatalf("Admit err = %v, want the injected error", err)
		}
		f.store.afterCAS = nil
		if got := f.stageState(b.ID); got != run.StageStateAwaitingHostDispatch {
			t.Fatalf("B stage after failed admission = %s, want awaiting_host_dispatch", got)
		}
		after, _ := f.slot(b.ID)
		if after.state != before.state || !after.enqueuedAt.Equal(before.enqueuedAt) || !after.lastSeenAt.Equal(before.lastSeenAt) {
			t.Fatalf("B row changed by a failed admission: %+v → %+v", before, after)
		}
		f.mustQueue(c, 2)
		f.staleQueued(b.ID)
		f.mustAdmit(c)
	})
}

// TestAdmit_PoolSmallerThanConcurrentAdmits: eight admitters on a two-
// connection pool all return, and exactly one is admitted in the round.
func TestAdmit_PoolSmallerThanConcurrentAdmits(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(pgtest.NewURL(t))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("small pool: %v", err)
	}
	t.Cleanup(small.Close)
	g := &fixture{t: t, pool: small, repo: run.NewPostgresRepository(small), store: NewPostgresStore(small)}
	const n = 8
	stages := make([]*run.Stage, n)
	for i := range stages {
		stages[i] = g.stage()
	}
	start := make(chan struct{})
	results := make([]Admission, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range stages {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
			defer cancel()
			<-start
			results[i], errs[i] = g.store.Admit(ctx, req(stages[i], 1))
		}(i)
	}
	close(start)
	wg.Wait()
	admitted := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("admitter %d: %v", i, err)
		}
		if results[i].Admitted {
			admitted++
		}
	}
	if admitted != 1 {
		t.Fatalf("admitted = %d of %d, want exactly 1 (never 0 while the slot is free)", admitted, n)
	}
	var dispatched, held int
	if err := small.QueryRow(context.Background(), `SELECT
  (SELECT count(*) FROM stages WHERE state = 'dispatched'),
  (SELECT count(*) FROM stage_concurrency_slots WHERE state = 'held')`).Scan(&dispatched, &held); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if dispatched != 1 || held != 1 {
		t.Fatalf("dispatched=%d held=%d, want 1/1", dispatched, held)
	}
}

// TestAdmit_TryLockSerializesDecision parks admitter X between its decision
// and its CAS (afterDecision) while Y runs: Y misses the group lock and is
// queued, and exactly one stage is admitted.
func TestAdmit_TryLockSerializesDecision(t *testing.T) {
	f := newFixture(t)
	x, y := f.stage(), f.stage()
	parked, resume := make(chan struct{}), make(chan struct{})
	xs := NewPostgresStore(f.pool)
	xs.afterDecision = func(context.Context, bool) { close(parked); <-resume }
	var xa Admission
	var xerr error
	done := make(chan struct{})
	go func() { defer close(done); xa, xerr = xs.Admit(context.Background(), req(x, 1)) }()
	<-parked
	ya, err := f.store.Admit(context.Background(), req(y, 1))
	close(resume)
	<-done
	if err != nil || xerr != nil {
		t.Fatalf("errors: x=%v y=%v", xerr, err)
	}
	if !xa.Admitted || ya.Admitted || !ya.Contended {
		t.Fatalf("x admitted=%v, y admitted=%v contended=%v; want x admitted, y contended-queued", xa.Admitted, ya.Admitted, ya.Contended)
	}
	if got := f.stageState(y.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("y stage = %s, want awaiting_host_dispatch", got)
	}
}

// TestAdmit_SameRoundLoserDoesNotPreemptWinner is approval condition 2: the
// lock winner W is parked right after winning (afterLock) while loser L, which
// started its queue episode EARLIER in the same round, misses and commits a
// queued row. W must still be admitted — a free slot always admits someone.
func TestAdmit_SameRoundLoserDoesNotPreemptWinner(t *testing.T) {
	f := newFixture(t)
	w, l := f.stage(), f.stage()
	parked, resume := make(chan struct{}), make(chan struct{})
	ws := NewPostgresStore(f.pool)
	ws.afterLock = func(_ context.Context, hit bool) {
		if hit {
			close(parked)
			<-resume
		}
	}
	var wa Admission
	var werr error
	done := make(chan struct{})
	go func() { defer close(done); wa, werr = ws.Admit(context.Background(), req(w, 1)) }()
	<-parked
	la, err := f.store.Admit(context.Background(), req(l, 1))
	if err != nil || !la.Contended || la.Admitted {
		t.Fatalf("loser: %+v err=%v, want contended queue", la, err)
	}
	close(resume)
	<-done
	if werr != nil {
		t.Fatalf("winner: %v", werr)
	}
	lrow, _ := f.slot(l.ID)
	if !lrow.enqueuedAt.Before(wa.EnqueuedAt) {
		t.Fatalf("fixture: loser enqueued_at %v not before winner %v — the pre-emption case is not constructed", lrow.enqueuedAt, wa.EnqueuedAt)
	}
	if !wa.Admitted {
		t.Fatalf("winner queued at position %d behind a same-round loser, want admitted", wa.Position)
	}
	// Next round, the loser is first in line behind the holder.
	f.mustQueue(l, 1)
}

// TestAdmit_ContendedHeadAdmittedOnRetry pins the round the same-round rule
// does NOT cover, and the retry that closes it: the slot is free, older B and
// newer C are both queued and fresh, and their polls collide. C wins the lock
// and is parked (afterLock) while B polls: B misses and queues contended, C
// counts B ahead and stays queued, so nobody is admitted that round. B's
// immediate retry (the slot waiter's contended retry) then admits B.
func TestAdmit_ContendedHeadAdmittedOnRetry(t *testing.T) {
	f := newFixture(t)
	a, b, c := f.stage(), f.stage(), f.stage()
	f.mustAdmit(a)
	f.mustQueue(b, 1)
	f.mustQueue(c, 2)
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded) // the slot is free

	parked, resume := make(chan struct{}), make(chan struct{})
	cs := NewPostgresStore(f.pool)
	cs.afterLock = func(_ context.Context, hit bool) {
		if hit {
			close(parked)
			<-resume
		}
	}
	var ca Admission
	var cerr error
	done := make(chan struct{})
	go func() { defer close(done); ca, cerr = cs.Admit(context.Background(), req(c, 1)) }()
	<-parked
	ba, err := f.store.Admit(context.Background(), req(b, 1))
	if err != nil || ba.Admitted || !ba.Contended {
		t.Fatalf("B while C holds the lock: %+v err=%v, want contended queue", ba, err)
	}
	close(resume)
	<-done
	if cerr != nil || ca.Admitted || ca.Position != 2 {
		t.Fatalf("C: %+v err=%v, want queued at 2 behind the older B", ca, cerr)
	}
	if f.stageState(b.ID) != run.StageStateAwaitingHostDispatch || f.stageState(c.ID) != run.StageStateAwaitingHostDispatch {
		t.Fatal("fixture: someone was admitted in the colliding round — the gap is not constructed")
	}
	// B's immediate retry: the lock is free and B is first in line.
	if retry := f.admit(b, 1); !retry.Admitted {
		t.Fatalf("B retry queued at position %d, want admitted on the free slot", retry.Position)
	}
}

// TestAdmit_RecordsAdmissionNonce: an admission records the request's nonce on
// the held row and StatusForStages reports it; a queue upsert clears it (a
// queued row never carries one); an admission without a nonce records NULL.
func TestAdmit_RecordsAdmissionNonce(t *testing.T) {
	f := newFixture(t)
	nonce := func(id uuid.UUID) *string {
		t.Helper()
		var n *string
		if err := f.pool.QueryRow(context.Background(), `SELECT admission_nonce FROM stage_concurrency_slots WHERE stage_id = $1`, id).Scan(&n); err != nil {
			t.Fatalf("read nonce: %v", err)
		}
		return n
	}
	a, b := f.stage(), f.stage()
	ra := req(a, 1)
	ra.AdmissionNonce = "nonce-a"
	if adm, err := f.store.Admit(context.Background(), ra); err != nil || !adm.Admitted {
		t.Fatalf("Admit(a) = %+v, %v; want admitted", adm, err)
	}
	if n := nonce(a.ID); n == nil || *n != "nonce-a" {
		t.Fatalf("a's row nonce = %v, want nonce-a", n)
	}
	st, err := f.store.StatusForStages(context.Background(), []uuid.UUID{a.ID})
	if err != nil || st[a.ID].AdmissionNonce != "nonce-a" {
		t.Fatalf("a status = %+v, %v; want admission nonce nonce-a", st[a.ID], err)
	}

	rb := req(b, 1)
	rb.AdmissionNonce = "nonce-b"
	if adm, err := f.store.Admit(context.Background(), rb); err != nil || adm.Admitted {
		t.Fatalf("Admit(b) = %+v, %v; want queued", adm, err)
	}
	if n := nonce(b.ID); n != nil {
		t.Fatalf("queued b's row nonce = %q, want NULL (only an admission records one)", *n)
	}

	// a's attempt ends and the stage re-opens: its previous-episode held row
	// restarts as queued and loses the old admission's nonce.
	f.to(a.ID, run.StageStateRunning, run.StageStateAwaitingApproval, run.StageStatePending, run.StageStateAwaitingHostDispatch)
	f.mustQueue(a, 2)
	if n := nonce(a.ID); n != nil {
		t.Fatalf("re-queued a's row nonce = %q, want NULL", *n)
	}

	// b is admitted by a request carrying no nonce: NULL, reported as "".
	if adm := f.admit(b, 1); !adm.Admitted {
		t.Fatalf("Admit(b, no nonce) queued at %d, want admitted", adm.Position)
	}
	if n := nonce(b.ID); n != nil {
		t.Fatalf("b's row nonce = %q, want NULL for a nonce-less admission", *n)
	}
	if st, err := f.store.StatusForStages(context.Background(), []uuid.UUID{b.ID}); err != nil || st[b.ID].State != SlotHeld || st[b.ID].AdmissionNonce != "" {
		t.Fatalf("b status = %+v, %v; want held with no admission nonce", st[b.ID], err)
	}
}

func TestAdmit_LimitTwoAdmitsTwo(t *testing.T) {
	f := newFixture(t)
	a, b, c := f.stage(), f.stage(), f.stage()
	for _, st := range []*run.Stage{a, b} {
		if !f.admit(st, 2).Admitted {
			t.Fatalf("limit 2: %s queued, want admitted", st.ID)
		}
	}
	if q := f.admit(c, 2); q.Admitted || q.Position != 1 || len(q.Holders) != 2 {
		t.Fatalf("limit 2 third: %+v, want queued at 1 behind two holders", q)
	}
}

func TestAdmit_StageDriftRefused(t *testing.T) {
	f := newFixture(t)
	a := f.stage()
	r := req(a, 1)
	r.From = run.StageStatePending
	_, err := f.store.Admit(context.Background(), r)
	var changed run.StageStateChangedError
	if !errors.As(err, &changed) || changed.Actual != run.StageStateAwaitingHostDispatch {
		t.Fatalf("err = %v, want StageStateChangedError(actual awaiting_host_dispatch)", err)
	}
	if _, ok := f.slot(a.ID); ok {
		t.Fatal("slot row written on drift, want none")
	}
	if got := f.stageState(a.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("stage = %s after drift refusal", got)
	}
}

// TestAdmit_RunTerminalAtCASNeverAdmits pins the in-transaction run-liveness
// check (#4035): the group is EMPTY, so the decision is admit, and the
// afterDecision hook commits the run's terminal transition on another pooled
// connection AFTER the decision and BEFORE the CAS. Admit holds only the
// advisory lock and the stage row, so the run-row lock TransitionRun takes
// never blocks. Admit must refuse with run.RunTerminalError and roll the whole
// admission back: the stage stays parked and no slot row survives. A later
// live-run admission in the same group is then admitted (nothing leaked).
func TestAdmit_RunTerminalAtCASNeverAdmits(t *testing.T) {
	for _, terminal := range []run.State{run.StateCancelled, run.StateFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			f := newFixture(t)
			a, c := f.stage(), f.stage()
			var hookErr error
			f.store.afterDecision = func(ctx context.Context, admit bool) {
				if !admit {
					hookErr = errors.New("afterDecision saw a queue decision on an empty group")
					return
				}
				_, hookErr = f.repo.TransitionRun(ctx, a.RunID, terminal)
			}
			_, err := f.store.Admit(context.Background(), req(a, 1))
			f.store.afterDecision = nil
			if hookErr != nil {
				t.Fatalf("afterDecision: %v", hookErr)
			}
			var rte run.RunTerminalError
			if !errors.As(err, &rte) || rte.RunID != a.RunID || rte.State != terminal {
				t.Fatalf("Admit err = %v, want run.RunTerminalError{%s %s}", err, a.RunID, terminal)
			}
			if got := f.stageState(a.ID); got != run.StageStateAwaitingHostDispatch {
				t.Fatalf("stage = %s after the terminal-run refusal, want awaiting_host_dispatch", got)
			}
			if row, ok := f.slot(a.ID); ok {
				t.Fatalf("slot row %+v survived the terminal-run refusal, want none (rolled back)", row)
			}
			f.mustAdmit(c)
		})
	}
}

func TestAdmit_InvalidRequestRefused(t *testing.T) {
	f := newFixture(t)
	a := f.stage()
	cases := map[string]func(*Request){
		"nil stage":         func(r *Request) { r.StageID = uuid.Nil },
		"nil run":           func(r *Request) { r.RunID = uuid.Nil },
		"empty group":       func(r *Request) { r.GroupKey = "" },
		"limit 0":           func(r *Request) { r.Limit = 0 },
		"limit 65":          func(r *Request) { r.Limit = MaxLimit + 1 },
		"from dispatched":   func(r *Request) { r.From = run.StageStateDispatched },
		"from running":      func(r *Request) { r.From = run.StageStateRunning },
		"from empty string": func(r *Request) { r.From = "" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			r := req(a, 1)
			mut(&r)
			if _, err := f.store.Admit(context.Background(), r); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
		})
	}
	t.Run("run id of another run", func(t *testing.T) {
		r := req(a, 1)
		r.RunID = f.stage().RunID
		if _, err := f.store.Admit(context.Background(), r); !errors.Is(err, run.ErrNotFound) {
			t.Fatalf("err = %v, want run.ErrNotFound", err)
		}
	})
	if _, ok := f.slot(a.ID); ok {
		t.Fatal("slot row written by a refused request")
	}
}

// TestAdmit_OtherAccountHolderNeitherCountedNorDisclosed is approval
// condition 6. The pgtest role is a superuser and BYPASSES RLS, which is
// exactly the production runtime posture today; the scoping under test is the
// store's explicit runs.account_id match, not RLS.
func TestAdmit_OtherAccountHolderNeitherCountedNorDisclosed(t *testing.T) {
	f := newFixture(t)
	acct1, acct2 := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{acct1, acct2} {
		f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "cc-"+id.String())
	}
	a, b, c := f.stage(), f.stage(), f.stage()
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct1, a.RunID)
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct2, b.RunID)
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct1, c.RunID)
	f.mustAdmit(a)
	adm := f.mustAdmit(b) // same group key, other account
	if len(adm.Holders) != 0 {
		t.Fatalf("account-2 admission disclosed holders %+v, want none", adm.Holders)
	}
	q := f.mustQueue(c, 1)
	if len(q.Holders) != 1 || q.Holders[0].StageID != a.ID {
		t.Fatalf("account-1 holders = %+v, want only A", q.Holders)
	}
	st, err := f.store.StatusForStages(context.Background(), []uuid.UUID{b.ID, c.ID})
	if err != nil {
		t.Fatalf("StatusForStages: %v", err)
	}
	for _, h := range st[c.ID].Holders {
		if h.StageID == b.ID {
			t.Fatalf("C's status disclosed account-2 holder B: %+v", st[c.ID].Holders)
		}
	}
	for _, h := range st[b.ID].Holders {
		if h.StageID == a.ID {
			t.Fatalf("B's status disclosed account-1 holder A: %+v", st[b.ID].Holders)
		}
	}
}

func TestStatusForStages(t *testing.T) {
	f := newFixture(t)
	a, b, settled, bypass := f.stage(), f.stage(), f.stage(), f.stage()
	held := f.mustAdmit(a)
	f.mustQueue(b, 1)
	// settled: admitted then finished.
	f.to(a.ID, run.StageStateRunning)
	f.exec(`UPDATE stages SET progress = jsonb_build_object('reported_at', to_jsonb(now())) WHERE id = $1`, a.ID)
	f.exec(`INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, host, state, acquired_at, held_dispatched_at)
VALUES ($1, $2, $3, 1, 'h1', 'held', now(), now() - interval '1 hour')`, settled.ID, settled.RunID, testGroup)
	f.to(bypass.ID, run.StageStateDispatched) // dispatched without the marker: no row

	got, err := f.store.StatusForStages(context.Background(), []uuid.UUID{a.ID, b.ID, settled.ID, bypass.ID})
	if err != nil {
		t.Fatalf("StatusForStages: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("statuses = %v, want only A (held) and B (queued)", got)
	}
	sa := got[a.ID]
	if sa.State != SlotHeld || sa.AcquiredAt == nil || sa.Host != "h1" || sa.HeldDispatchedAt == nil ||
		!sa.HeldDispatchedAt.Equal(*held.Stage.DispatchedAt) || sa.GroupKey != testGroup || sa.Limit != 1 {
		t.Fatalf("A status = %+v, want held with host h1 and the admitted attempt", sa)
	}
	sb := got[b.ID]
	if sb.State != SlotQueued || sb.Position != 1 || !sb.WaiterLive || len(sb.Holders) != 1 || sb.Holders[0].StageID != a.ID || sb.AcquiredAt != nil {
		t.Fatalf("B status = %+v, want queued at 1, waiter live, holder A", sb)
	}
	f.staleQueued(b.ID)
	got, err = f.store.StatusForStages(context.Background(), []uuid.UUID{b.ID})
	if err != nil {
		t.Fatalf("StatusForStages: %v", err)
	}
	if got[b.ID].WaiterLive {
		t.Fatalf("B status after stale = %+v, want waiter_live false", got[b.ID])
	}
	if empty, err := f.store.StatusForStages(context.Background(), nil); err != nil || len(empty) != 0 {
		t.Fatalf("StatusForStages(nil) = %v, %v", empty, err)
	}
}

// verifyReq is req for the host verify group (ADR-092 D3).
func verifyReq(st *run.Stage) Request {
	r := req(st, DefaultVerifyLimit)
	r.GroupKey = VerifyGroupKey("h1")
	return r
}

func (f *fixture) slotGroup(id uuid.UUID) string {
	f.t.Helper()
	var g string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT group_key FROM stage_concurrency_slots WHERE stage_id = $1`, id).Scan(&g); err != nil {
		f.t.Fatalf("read slot group of %s: %v", id, err)
	}
	return g
}

// TestAdmit_VerifyGroupIndependentOfImplementGroup pins cross-group
// independence for ADR-092 D3: with local-implement:h1 held AND queued, an
// Admit for local-verify:h1 is admitted (holders and queue-ahead are
// group-keyed), and the verify holder is neither counted nor listed in the
// implement group.
func TestAdmit_VerifyGroupIndependentOfImplementGroup(t *testing.T) {
	f := newFixture(t)
	holder, waiting, pass := f.stage(), f.stage(), f.stage()
	f.mustAdmit(holder)
	f.mustQueue(waiting, 1)

	adm, err := f.store.Admit(context.Background(), verifyReq(pass))
	if err != nil {
		t.Fatalf("verify Admit: %v", err)
	}
	if !adm.Admitted || len(adm.Holders) != 0 {
		t.Fatalf("verify Admit = admitted:%v position %d holders %v, want admitted with no holders", adm.Admitted, adm.Position, adm.Holders)
	}
	if g := f.slotGroup(pass.ID); g != "local-verify:h1" {
		t.Fatalf("pass slot group = %q, want local-verify:h1", g)
	}
	again := f.mustQueue(waiting, 1)
	if len(again.Holders) != 1 || again.Holders[0].StageID != holder.ID {
		t.Fatalf("implement queue holders = %+v, want [holder] only", again.Holders)
	}
}

// TestAdmit_RekeysQueuedRowIntoNewGroup is approval condition 5 (the ADR-092
// D3 rollout): a stage QUEUED in local-implement:h1 whose next marker POST
// resolves to local-verify:h1 (its stage became a merge-candidate pass) is
// RE-KEYED by Admit — its one row moves into the new group and restarts at
// that group's TAIL (the episode-restart rule's group_key arm: a fresh
// enqueued_at and NewlyQueued), so it stops counting ahead in the old group.
// The verify group is held here so the re-keyed row's standing is observable.
func TestAdmit_RekeysQueuedRowIntoNewGroup(t *testing.T) {
	f := newFixture(t)
	holder, x, behind, verifyHolder := f.stage(), f.stage(), f.stage(), f.stage()
	f.mustAdmit(holder)
	first := f.mustQueue(x, 1)
	f.mustQueue(behind, 2)
	if adm, err := f.store.Admit(context.Background(), verifyReq(verifyHolder)); err != nil || !adm.Admitted {
		t.Fatalf("verify holder Admit = %+v, %v, want admitted", adm, err)
	}

	q, err := f.store.Admit(context.Background(), verifyReq(x))
	if err != nil {
		t.Fatalf("re-keying Admit: %v", err)
	}
	if q.Admitted || q.Position != 1 || !q.NewlyQueued || !q.EnqueuedAt.After(first.EnqueuedAt) {
		t.Fatalf("re-keyed admission = admitted:%v position %d newly:%v enqueued %v (was %v), want queued at 1 in the new group, restarted at the tail",
			q.Admitted, q.Position, q.NewlyQueued, q.EnqueuedAt, first.EnqueuedAt)
	}
	if len(q.Holders) != 1 || q.Holders[0].StageID != verifyHolder.ID {
		t.Fatalf("re-keyed holders = %+v, want [verify holder]", q.Holders)
	}
	if g := f.slotGroup(x.ID); g != "local-verify:h1" {
		t.Fatalf("re-keyed slot group = %q, want local-verify:h1", g)
	}
	var rows int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM stage_concurrency_slots WHERE stage_id = $1`, x.ID).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("slot rows for the re-keyed stage = %d (%v), want exactly 1", rows, err)
	}
	// The old group no longer counts the re-keyed stage ahead.
	f.mustQueue(behind, 1)
}

func TestGroupKeysAndLockDomain(t *testing.T) {
	if got := DefaultGroupKey("h1"); got != "local-implement:h1" {
		t.Fatalf("DefaultGroupKey = %q", got)
	}
	if got := DefaultGroupKey(""); got != "local-implement:unknown" {
		t.Fatalf("DefaultGroupKey(\"\") = %q", got)
	}
	if got := VerifyGroupKey("h1"); got != "local-verify:h1" {
		t.Fatalf("VerifyGroupKey = %q", got)
	}
	if got := VerifyGroupKey(""); got != "local-verify:unknown" {
		t.Fatalf("VerifyGroupKey(\"\") = %q", got)
	}
	if DefaultVerifyLimit != 1 {
		t.Fatalf("DefaultVerifyLimit = %d, want 1", DefaultVerifyLimit)
	}
	if got := NamedGroupKey("o/r", "deploy-target"); got != "spec:o/r:deploy-target" {
		t.Fatalf("NamedGroupKey = %q", got)
	}
	acct := uuid.New()
	if lockKey(nil, "g") == lockKey(&acct, "g") || lockKey(nil, "g") == lockKey(nil, "h") {
		t.Fatal("lock keys collide across account or group")
	}
	if k1, k2 := lockKey(&acct, "g"), lockKey(&acct, "g"); k1 != k2 {
		t.Fatal("lock key is not deterministic")
	}
}

// seedRunningJob inserts a RUNNING specialist job admitted into group with a
// fresh heartbeat (DB clock), by construction: no specialistjob store call.
func (f *fixture) seedRunningJob(group string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO specialist_jobs
  (kind, state, requester_seat, requester_actor_kind, requester_subject, inputs, admission_group, host,
   execution_nonce, started_at, requested_sequence)
VALUES ('inventory', 'running', 'operator', 'user', 'github:captain', '{}', $1, 'h1', 'n1', clock_timestamp(), 1)
RETURNING id`, group).Scan(&id); err != nil {
		f.t.Fatalf("seed running job: %v", err)
	}
	return id
}

// TestAdmit_VerifyGroupCountsRunningSpecialistJob (ADR-097 D6): the ONLY
// thing in local-verify:h1 is a running job with a fresh heartbeat (no stage
// holder, no waiter), and a verify stage queues behind it.
func TestAdmit_VerifyGroupCountsRunningSpecialistJob(t *testing.T) {
	f := newFixture(t)
	f.seedRunningJob(VerifyGroupKey("h1"))
	pass := f.stage()
	adm, err := f.store.Admit(context.Background(), verifyReq(pass))
	if err != nil {
		t.Fatalf("verify Admit: %v", err)
	}
	if adm.Admitted {
		t.Fatalf("verify Admit admitted beside a live specialist job, want queued")
	}
	if len(adm.Holders) != 0 {
		t.Fatalf("holders = %+v, want stage-only (none)", adm.Holders)
	}
	if s := f.stageState(pass.ID); s != run.StageStateAwaitingHostDispatch {
		t.Fatalf("stage state = %s, want awaiting_host_dispatch", s)
	}
}

// TestAdmit_StaleSpecialistJobReleases: a running job whose heartbeat is
// older than JobHeartbeatTTL (seeded on the DB clock, #3048) stops counting.
func TestAdmit_StaleSpecialistJobReleases(t *testing.T) {
	f := newFixture(t)
	id := f.seedRunningJob(VerifyGroupKey("h1"))
	f.exec(`UPDATE specialist_jobs SET last_seen_at = clock_timestamp() - make_interval(secs => $2) - interval '30 seconds' WHERE id = $1`,
		id, JobHeartbeatTTL.Seconds())
	pass := f.stage()
	adm, err := f.store.Admit(context.Background(), verifyReq(pass))
	if err != nil {
		t.Fatalf("verify Admit: %v", err)
	}
	if !adm.Admitted {
		t.Fatalf("verify Admit queued at %d behind a STALE job, want admitted", adm.Position)
	}
}

// TestAdmit_ImplementGroupIgnoresJobs: a running job in local-verify:h1 never
// occupies local-implement:h1.
func TestAdmit_ImplementGroupIgnoresJobs(t *testing.T) {
	f := newFixture(t)
	f.seedRunningJob(VerifyGroupKey("h1"))
	f.mustAdmit(f.stage())
}

// TestGroupOccupancyTx pins the exported tx helpers: the occupancy counts
// stage holders, fresh stage waiters and live job holders per group, and
// TryGroupLockTx contends on the SAME key Admit takes.
func TestGroupOccupancyTx(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	holder, waiter := f.stage(), f.stage()
	if a, err := f.store.Admit(ctx, verifyReq(holder)); err != nil || !a.Admitted {
		t.Fatalf("holder Admit = %+v, %v", a, err)
	}
	if a, err := f.store.Admit(ctx, verifyReq(waiter)); err != nil || a.Admitted {
		t.Fatalf("waiter Admit = %+v, %v", a, err)
	}
	f.seedRunningJob(VerifyGroupKey("h1"))
	f.seedRunningJob(testGroup)

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	hit, err := TryGroupLockTx(ctx, tx, nil, VerifyGroupKey("h1"))
	if err != nil || !hit {
		t.Fatalf("TryGroupLockTx = %v, %v", hit, err)
	}
	occ, err := GroupOccupancyTx(ctx, tx, nil, VerifyGroupKey("h1"))
	if err != nil {
		t.Fatalf("GroupOccupancyTx: %v", err)
	}
	if occ != (Occupancy{StageHolders: 1, FreshStageWaiters: 1, JobHolders: 1}) {
		t.Fatalf("occupancy = %+v, want 1/1/1", occ)
	}
	other := uuid.New()
	if occ, err := GroupOccupancyTx(ctx, tx, &other, VerifyGroupKey("h1")); err != nil || occ != (Occupancy{}) {
		t.Fatalf("other-account occupancy = %+v, %v, want zero", occ, err)
	}
	// The held job lock makes a stage admission of the same group contended.
	late := f.stage()
	adm, err := f.store.Admit(ctx, verifyReq(late))
	if err != nil {
		t.Fatalf("late Admit: %v", err)
	}
	if !adm.Contended {
		t.Fatalf("stage Admit while TryGroupLockTx holds the group = %+v, want contended", adm)
	}
}

// Another writer moves the same stage while an admission is between its decision
// and its CAS. The writer waits and then finds the stage dispatched; neither of
// them is aborted as a deadlock.
func TestAdmit_TransitionOfTheSameStage(t *testing.T) {
	f := newFixture(t)
	x := f.stage()
	parked, resume := make(chan struct{}), make(chan struct{})
	xs := NewPostgresStore(f.pool)
	xs.afterDecision = func(context.Context, bool) { close(parked); <-resume }
	type result struct {
		adm Admission
		err error
	}
	admitted, moved := make(chan result, 1), make(chan error, 1)
	go func() { adm, err := xs.Admit(context.Background(), req(x, 1)); admitted <- result{adm, err} }()
	<-parked
	go func() {
		_, err := run.NewPostgresRepository(f.pool).(run.StageCASTransitioner).TransitionStageFrom(context.Background(), x.ID, run.StageStateAwaitingHostDispatch, run.StageStateDispatched, nil)
		moved <- err
	}()
	for waiting := false; !waiting && len(moved) == 0; time.Sleep(5 * time.Millisecond) {
		if err := f.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Error(err)
			break
		}
	}
	close(resume)
	if r := <-admitted; r.err != nil || !r.adm.Admitted {
		t.Errorf("admission: %+v, %v; want it admitted", r.adm, r.err)
	}
	if err := <-moved; !errors.As(err, new(run.StageStateChangedError)) {
		t.Errorf("the other writer: %v; want StageStateChangedError", err)
	}
}
