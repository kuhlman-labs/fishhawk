package server

// Postgres tests for the watch clearance's locked commit (#6036 slice 4: S1,
// U1, U3, V7, X2). They cross the server's commit, the watchseat clearance
// lock (pglock.WithSessionLock on the pool's shared budget), the tx-bound
// audit read and the guarded append, and read the persisted rows back. Every
// lock test runs on TWO pools against one database (two replicas), so one
// pool's pglock budget never masks the advisory lock.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const clearanceCommitPGRepo = "acme/watch-clearance"

// clearanceCommitPG is one database, its seat, and one Server per pool.
type clearanceCommitPG struct {
	t     *testing.T
	url   string
	seat  watchseat.Seat
	posts atomic.Int64
}

func newClearanceCommitPG(t *testing.T) *clearanceCommitPG {
	t.Helper()
	f := &clearanceCommitPG{t: t, url: pgtest.NewURL(t)}
	pool := f.pool(4)
	tok, err := apitoken.NewPostgresRepository(pool).Issue(context.Background(), watchseat.SubjectPrefix+clearanceCommitPGRepo, []string{"write:runs"})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	d := 60
	f.seat, err = watchseat.NewPostgresRepository(pool).Attach(context.Background(), watchseat.AttachParams{Repository: clearanceCommitPGRepo,
		Grants: []string{watchseat.GrantHoldDispatch}, DelayThresholdMinutes: &d, TokenID: tok.ID.String(), AttachedBy: "github:captain",
		CaptainSubject: "github:captain", CaptainSequence: 1, ProofBasis: "test"})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	prev := watchClearancePostCommit
	watchClearancePostCommit = func(context.Context, *Server, uuid.UUID, *audit.Entry) { f.posts.Add(1) }
	t.Cleanup(func() { watchClearancePostCommit = prev })
	return f
}

// pool opens one more pool (a replica) on the test database.
func (f *clearanceCommitPG) pool(maxConns int32) *pgxpool.Pool {
	f.t.Helper()
	cfg, err := pgxpool.ParseConfig(f.url)
	if err != nil {
		f.t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		f.t.Fatalf("open pool: %v", err)
	}
	f.t.Cleanup(pool.Close)
	return pool
}

// server is a Server whose stores all sit on pool.
func (f *clearanceCommitPG) server(pool *pgxpool.Pool) *Server {
	return New(Config{Addr: "127.0.0.1:0", RunRepo: run.NewPostgresRepository(pool), AuditRepo: audit.NewPostgresRepository(pool),
		WatchSeatRepo: watchseat.NewPostgresRepository(pool)})
}

func (f *clearanceCommitPG) seedRun(pool *pgxpool.Pool) *run.Run {
	f.t.Helper()
	ctx := context.Background()
	id := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local')`, id, clearanceCommitPGRepo); err != nil {
		f.t.Fatalf("seed run: %v", err)
	}
	r, err := run.NewPostgresRepository(pool).GetRun(ctx, id)
	if err != nil {
		f.t.Fatalf("read seeded run: %v", err)
	}
	return r
}

// decision is an admitted hold of subject until target merges.
func (f *clearanceCommitPG) decision(target uuid.UUID) watchClearanceDecision {
	return watchClearanceDecision{Action: watchClearanceActionHold, Outcome: watchClearanceOutcomeHoldRecommended,
		Targets: []uuid.UUID{target}, Reciprocity: []uuid.UUID{target},
		Setter: &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: f.seat.ID, SeatGeneration: f.seat.Generation,
			DelayThresholdMinutes: 60, DelayKey: "lineage:x"}}
}

func (f *clearanceCommitPG) commit(ctx context.Context, s *Server, subject *run.Run, target uuid.UUID) watchClearanceCommitResult {
	return s.watchClearanceCommitLocked(ctx, f.seat, subject, codePairs(target), f.decision(target), watchClearanceTriggerPlanSubmitted)
}

// sets reads runID's committed set rows back.
func (f *clearanceCommitPG) sets(pool *pgxpool.Pool, runID uuid.UUID) int {
	f.t.Helper()
	rows, err := audit.NewPostgresRepository(pool).ListForRunByCategory(context.Background(), runID, CategoryRunDispatchHoldSet)
	if err != nil {
		f.t.Fatalf("list sets: %v", err)
	}
	return len(rows)
}

// S1: A and B each waiting on the other commit through two Servers on two
// pools behind a start barrier: the clearance lock serializes them, so the
// second sees the first's committed hold under its own lock and at most one
// hold commits.
func TestWatchClearanceCommit_ConcurrentReciprocal_PG(t *testing.T) {
	f := newClearanceCommitPG(t)
	poolA, poolB := f.pool(6), f.pool(6)
	sA, sB := f.server(poolA), f.server(poolB)
	for i := 0; i < 5; i++ {
		a, b := f.seedRun(poolA), f.seedRun(poolA)
		var wg sync.WaitGroup
		start := make(chan struct{})
		var ra, rb watchClearanceCommitResult
		wg.Add(2)
		go func() { defer wg.Done(); <-start; ra = f.commit(context.Background(), sA, a, b.ID) }()
		go func() { defer wg.Done(); <-start; rb = f.commit(context.Background(), sB, b, a.ID) }()
		close(start)
		wg.Wait()
		total := f.sets(poolA, a.ID) + f.sets(poolA, b.ID)
		if total > 1 {
			t.Fatalf("round %d: %d reciprocal holds committed (A %+v, B %+v), want at most 1", i, total, ra, rb)
		}
		if total != 1 {
			t.Fatalf("round %d: no hold committed (A %+v, B %+v)", i, ra, rb)
		}
		for _, r := range []watchClearanceCommitResult{ra, rb} {
			if r.Outcome != watchClearanceOutcomeHoldSet && r.Reason != watchClearanceReasonReciprocalHold {
				t.Fatalf("round %d: result %+v, want hold_set or reciprocal_hold_present", i, r)
			}
		}
	}
}

// U1c, X2: the locked section uses only the seat's transaction. The pool
// keeps exactly two free connections (the lock connection and fn's): a pool
// read inside fn would wait for a third until the fn budget expired.
func TestWatchClearanceCommit_NoPoolAcquire_PG(t *testing.T) {
	f := newClearanceCommitPG(t)
	pool := f.pool(pglock.MinPoolConns)
	s := f.server(pool)
	subject, peer := f.seedRun(pool), f.seedRun(pool)
	ctx := context.Background()
	var held []*pgxpool.Conn
	for i := 0; i < pglock.MinPoolConns-2; i++ {
		c, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("pin connection: %v", err)
		}
		held = append(held, c)
	}
	t.Cleanup(func() {
		for _, c := range held {
			c.Release()
		}
	})
	begin := time.Now()
	got := f.commit(ctx, s, subject, peer.ID)
	if elapsed := time.Since(begin); elapsed > 3*time.Second {
		t.Fatalf("locked commit took %v with two free connections, want under 3s (a pool read inside fn?)", elapsed)
	}
	if got.Outcome != watchClearanceOutcomeHoldSet || f.sets(pool, subject.ID) != 1 {
		t.Fatalf("result %+v, set rows %d; want hold_set, 1", got, f.sets(pool, subject.ID))
	}
}

// U1f, X2, W2: 12 concurrent locked commits on one repository of a
// production-sized pool (MaxConns 10), alongside two pglock holders on the
// same budget, all return within 15s with hold_set or
// unknown/clearance_lock_unavailable, and an unrelated query completes
// within 300ms meanwhile.
func TestWatchClearanceCommit_PoolSaturation_PG(t *testing.T) {
	f := newClearanceCommitPG(t)
	pool := f.pool(10)
	s := f.server(pool)
	const n = 12
	subjects := make([]*run.Run, n)
	peers := make([]*run.Run, n)
	for i := range subjects {
		subjects[i], peers[i] = f.seedRun(pool), f.seedRun(pool)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]watchClearanceCommitResult, n)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_ = pglock.WithSessionLock(ctx, pool, pglock.BudgetFor(pool), int64(9000+i), pglock.Options{Name: "test holder", FnTimeout: 2 * time.Second},
				func(ctx context.Context) error {
					return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
						time.Sleep(500 * time.Millisecond)
						return nil
					})
				})
		}(i)
	}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = f.commit(ctx, s, subjects[i], peers[i].ID)
		}(i)
	}
	begin := time.Now()
	close(start)
	time.Sleep(100 * time.Millisecond)
	qctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	var one int
	qerr := pool.QueryRow(qctx, "SELECT 1").Scan(&one)
	cancel()
	wg.Wait()
	if elapsed := time.Since(begin); elapsed > 15*time.Second {
		t.Fatalf("saturated commits took %v, want under 15s", elapsed)
	}
	if qerr != nil {
		t.Fatalf("unrelated query under saturation: %v, want it within 300ms", qerr)
	}
	committed := 0
	for i, r := range results {
		switch {
		case r.Outcome == watchClearanceOutcomeHoldSet:
			committed++
			if f.sets(pool, subjects[i].ID) != 1 {
				t.Fatalf("subject %d answered hold_set with no committed row", i)
			}
		case r.Outcome == watchClearanceOutcomeUnknown && len(r.Evidence) == 1 && r.Evidence[0] == watchClearanceEvidenceLockUnavailable:
			if f.sets(pool, subjects[i].ID) != 0 {
				t.Fatalf("subject %d refused but committed a row", i)
			}
		default:
			t.Fatalf("subject %d: result %+v, want hold_set or unknown/clearance_lock_unavailable", i, r)
		}
	}
	if committed == 0 {
		t.Fatal("no commit progressed under saturation")
	}
}

// U3: a caller queued on pool B behind a holder on pool A is cancelled: it
// answers unknown/clearance_lock_unavailable promptly, records nothing, and
// the next caller commits once the holder releases.
func TestWatchClearanceCommit_CancelledCallerReleases_PG(t *testing.T) {
	f := newClearanceCommitPG(t)
	poolA, poolB := f.pool(6), f.pool(6)
	sB := f.server(poolB)
	subject, peer := f.seedRun(poolA), f.seedRun(poolA)
	release := make(chan struct{})
	releaseAll := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseAll) // a failed assertion never strands the holder
	holding := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- watchseat.NewPostgresRepository(poolA).WithLiveSeatClearance(context.Background(), f.seat.AccountID, f.seat.ID, f.seat.Repository,
			func(context.Context, pgx.Tx, watchseat.Seat) error {
				close(holding)
				<-release
				return nil
			})
	}()
	<-holding
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	begin := time.Now()
	got := f.commit(ctx, sB, subject, peer.ID)
	if elapsed := time.Since(begin); elapsed > 2*time.Second {
		t.Fatalf("cancelled caller returned after %v, want within 2s", elapsed)
	}
	wantCommit(t, got, watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLockUnavailable)
	if n := f.sets(poolA, subject.ID); n != 0 {
		t.Fatalf("cancelled caller: rows %d, want 0", n)
	}
	releaseAll()
	if err := <-holderDone; err != nil {
		t.Fatalf("holder: %v", err)
	}
	got = f.commit(context.Background(), sB, subject, peer.ID)
	wantCommit(t, got, watchClearanceOutcomeHoldSet, "")
	if f.sets(poolA, subject.ID) != 1 || f.posts.Load() != 1 {
		t.Fatalf("next caller: rows %d post-commit %d; want 1, 1", f.sets(poolA, subject.ID), f.posts.Load())
	}
	// The pool drops a cancelled caller's closed connection on its own goroutine,
	// after the caller released it (#6315), so wait for it, and only once the
	// holder's budget no longer runs.
	for deadline := time.Now().Add(timescale.D(5 * time.Second)); poolB.Stat().AcquiredConns() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("pool B acquired %d after both callers returned, want 0", poolB.Stat().AcquiredConns())
		}
	}
}

// clearanceCancelLocker cancels the CALLER's context once the clearance lock
// is held, inside fn, before the commit's own fn runs.
type clearanceCancelLocker struct {
	inner     watchClearanceLocker
	caller    context.Context
	cancel    context.CancelFunc
	cancelled atomic.Bool
}

func (l *clearanceCancelLocker) WithLiveSeatClearance(ctx context.Context, accountID, seatID, repository string, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	return l.inner.WithLiveSeatClearance(ctx, accountID, seatID, repository, func(fctx context.Context, tx pgx.Tx, seat watchseat.Seat) error {
		l.cancel()
		l.cancelled.Store(errors.Is(l.caller.Err(), context.Canceled))
		return fn(fctx, tx, seat)
	})
}

// V7: the caller is cancelled INSIDE the locked section (after the lock is
// held, before the guarded append): the commit is not cut off. The result is
// hold_set, its hold_sequence is the committed row read back, and the
// post-commit call ran.
func TestWatchClearanceCommit_CommitReadBack_PG(t *testing.T) {
	f := newClearanceCommitPG(t)
	pool := f.pool(6)
	s := f.server(pool)
	subject, peer := f.seedRun(pool), f.seedRun(pool)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	locks := &clearanceCancelLocker{inner: s.cfg.WatchSeatRepo, caller: ctx, cancel: cancel}
	prev := watchClearanceLockerFor
	watchClearanceLockerFor = func(*Server) watchClearanceLocker { return locks }
	t.Cleanup(func() { watchClearanceLockerFor = prev })

	got := f.commit(ctx, s, subject, peer.ID)
	if !locks.cancelled.Load() {
		t.Fatal("the caller's context was not cancelled inside the locked section")
	}
	rows, err := audit.NewPostgresRepository(pool).ListForRunByCategory(context.Background(), subject.ID, CategoryRunDispatchHoldSet)
	if err != nil || len(rows) != 1 || got.Outcome != watchClearanceOutcomeHoldSet || rows[0].Sequence != got.HoldSequence {
		t.Fatalf("result %+v, committed set rows %d (err %v); want hold_set at the one committed row", got, len(rows), err)
	}
	if f.posts.Load() != 1 {
		t.Fatalf("post-commit calls = %d, want 1", f.posts.Load())
	}
}

// U3, S1: six concurrent hold-deciding triggers in ONE repository, as three
// reciprocal pairs (i waits on j and j on i), spread over three pools (three
// replicas) so each pair crosses pools, behind one start barrier. One
// clearance lock key serializes all six: every caller returns within 15s, and
// per reciprocal pair at most one hold commits. A hold_set answer has its
// committed row, reciprocal_hold_present answers only when the partner's
// hold committed, and clearance_lock_unavailable commits nothing.
func TestWatchClearanceCommit_SixTriggersOneRepo_PG(t *testing.T) {
	f := newClearanceCommitPG(t)
	pools := []*pgxpool.Pool{f.pool(6), f.pool(6), f.pool(6)}
	servers := []*Server{f.server(pools[0]), f.server(pools[1]), f.server(pools[2])}
	const pairs = 3
	for round := 0; round < 3; round++ {
		runs := make([][2]*run.Run, pairs)
		for p := range runs {
			runs[p] = [2]*run.Run{f.seedRun(pools[0]), f.seedRun(pools[0])}
		}
		results := make([]watchClearanceCommitResult, 2*pairs)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 2*pairs; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				p, side := i/2, i%2
				<-start
				results[i] = f.commit(context.Background(), servers[i%len(servers)], runs[p][side], runs[p][1-side].ID)
			}(i)
		}
		begin := time.Now()
		close(start)
		wg.Wait()
		if elapsed := time.Since(begin); elapsed > 15*time.Second {
			t.Fatalf("round %d: six triggers took %v, want under 15s", round, elapsed)
		}
		for p := range runs {
			held := [2]int{f.sets(pools[0], runs[p][0].ID), f.sets(pools[0], runs[p][1].ID)}
			if held[0]+held[1] > 1 {
				t.Fatalf("round %d pair %d: %d reciprocal holds committed (%+v, %+v), want at most 1", round, p, held[0]+held[1], results[2*p], results[2*p+1])
			}
			unavailable := 0
			for side := 0; side < 2; side++ {
				r := results[2*p+side]
				switch {
				case r.Outcome == watchClearanceOutcomeHoldSet:
					if held[side] != 1 {
						t.Fatalf("round %d pair %d side %d: hold_set with no committed row", round, p, side)
					}
				case r.Outcome == watchClearanceOutcomeHoldRecommended && r.Reason == watchClearanceReasonReciprocalHold:
					if held[1-side] != 1 {
						t.Fatalf("round %d pair %d side %d: reciprocal_hold_present but the partner holds nothing", round, p, side)
					}
				case r.Outcome == watchClearanceOutcomeUnknown && len(r.Evidence) == 1 && r.Evidence[0] == watchClearanceEvidenceLockUnavailable:
					unavailable++
					if held[side] != 0 {
						t.Fatalf("round %d pair %d side %d: refused but committed a row", round, p, side)
					}
				default:
					t.Fatalf("round %d pair %d side %d: result %+v, want hold_set, reciprocal_hold_present or clearance_lock_unavailable", round, p, side, r)
				}
			}
			if held[0]+held[1] == 0 && unavailable == 0 {
				t.Fatalf("round %d pair %d: no hold committed and no lock refusal (%+v, %+v)", round, p, results[2*p], results[2*p+1])
			}
		}
	}
}
