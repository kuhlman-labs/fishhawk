package captainrequest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// lockObserver reads pg_locks on its own connection, outside every raise.
type lockObserver struct {
	t    *testing.T
	mu   sync.Mutex
	conn *pgx.Conn
}

func newLockObserver(t *testing.T, f *deskFixture) *lockObserver {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return &lockObserver{t: t, conn: conn}
}

// waiting counts sessions waiting (granted = false) on the advisory lock key.
func (o *lockObserver) waiting(key int64) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	k := uint64(key)
	var n int
	if err := o.conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND classid = $1::bigint::oid AND objid = $2::bigint::oid
		  AND objsubid = 1 AND NOT granted
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		int64(k>>32), int64(k&0xffffffff)).Scan(&n); err != nil {
		o.t.Errorf("read pg_locks: %v", err)
		return 0
	}
	return n
}

// barrier holds each of n participants at a hook until every other one has
// arrived, returned, or is observed WAITING on key in pg_locks (approval
// condition C5). Correct code releases at once; 5 s is only a backstop.
type barrier struct {
	obs       *lockObserver
	key       int64
	n         int
	arrived   atomic.Int32
	returned  atomic.Int32
	backstops atomic.Int32
}

func (b *barrier) hold() {
	b.arrived.Add(1)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if int(b.arrived.Load())-1+int(b.returned.Load())+b.obs.waiting(b.key) >= b.n-1 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	b.backstops.Add(1)
}

func (b *barrier) logBackstops(t *testing.T) {
	if n := b.backstops.Load(); n != 0 {
		t.Logf("barrier backstop fired %d times", n)
	}
}

// TestDesk_Raise_ConcurrentDistinctIDsAcrossSubjectsAndRepos (ADR-159 D1):
// two subjects in two repositories raise in one account and kind at once.
// afterCounterRead holds the first until the second is observed waiting on
// the allocation lock (or has itself read the counter). With one lock per
// account and kind they serialize: both succeed with distinct IDs, D1 and D2.
// COUNTERFACTUAL: narrow the allocation lock to include the subject -> both
// read MAX = 0 -> both allocate D1 and the second fails (duplicate ID) -> red.
func TestDesk_Raise_ConcurrentDistinctIDsAcrossSubjectsAndRepos(t *testing.T) {
	f := newDeskFixture(t, Options{})
	obs := newLockObserver(t, f)
	for iter := 0; iter < 3; iter++ {
		b := &barrier{obs: obs, key: allocLockKey(f.acct, KindDecision), n: 2}
		f.desk.afterCounterRead = func(context.Context) { b.hold() }
		raises := []struct {
			actor Actor
			repo  string
		}{{raiser, "o/a"}, {otherRaiser, "o/b"}}
		ids := make([]ID, len(raises))
		errs := make([]error, len(raises))
		var wg sync.WaitGroup
		for i, r := range raises {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer b.returned.Add(1)
				res, err := f.raiseAs(r.actor, qBody(r.repo, fmt.Sprintf("Iteration %d?", iter)))
				errs[i] = err
				if err == nil {
					ids[i] = res.Request.ID()
				}
			}()
		}
		wg.Wait()
		f.desk.afterCounterRead = nil
		b.logBackstops(t)
		for i, err := range errs {
			if err != nil {
				t.Fatalf("iter %d raise %d: %v", iter, i, err)
			}
		}
		if ids[0] == ids[1] {
			t.Fatalf("iter %d: both raises allocated %s", iter, ids[0])
		}
	}
	if n := f.raisedCount(t); n != 6 {
		t.Errorf("chain holds %d raised entries, want 6", n)
	}
}

// TestDesk_Raise_ConcurrentIdenticalCreateOne (ADR-159 D4): eight identical
// raises by one subject at once create ONE request; every caller gets its ID
// and exactly one is not a collapse. afterChainRead holds each raise until
// the others are past their chain read or waiting on the subject lock.
// COUNTERFACTUAL: drop the subject lock in raiseTx -> all eight read an
// empty chain -> eight raised entries -> red.
func TestDesk_Raise_ConcurrentIdenticalCreateOne(t *testing.T) {
	f := newDeskFixture(t, Options{})
	const n = 8
	b := &barrier{obs: newLockObserver(t, f), key: subjectLockKey(f.acct, "o/r", raiserSubject), n: n}
	f.desk.afterChainRead = func(context.Context) { b.hold() }
	results := make([]*RaiseResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer b.returned.Add(1)
			results[i], errs[i] = f.raiseAs(raiser, qBody("o/r", "Same?"))
		}()
	}
	wg.Wait()
	f.desk.afterChainRead = nil
	b.logBackstops(t)

	created := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("raise %d: %v", i, errs[i])
		}
		if results[i].Request.ID() != (ID{KindDecision, 1}) {
			t.Errorf("raise %d got %s, want D1", i, results[i].Request.ID())
		}
		if !results[i].Collapsed {
			created++
		}
	}
	if c := f.raisedCount(t); c != 1 || created != 1 {
		t.Errorf("chain holds %d raised entries and %d raises created, want 1 and 1", c, created)
	}
}

// TestDesk_Raise_ConcurrentAtCapBoundary (ADR-159 D2, Cap = 3): six distinct
// raises by one subject at once admit exactly three; the rest are
// ErrCapReached.
// COUNTERFACTUAL: drop the subject lock in raiseTx -> all six count zero
// open requests -> six raised entries -> red.
func TestDesk_Raise_ConcurrentAtCapBoundary(t *testing.T) {
	f := newDeskFixture(t, capLimits(3))
	const n = 6
	b := &barrier{obs: newLockObserver(t, f), key: subjectLockKey(f.acct, "o/r", raiserSubject), n: n}
	f.desk.afterChainRead = func(context.Context) { b.hold() }
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer b.returned.Add(1)
			_, errs[i] = f.raiseAs(raiser, qBody("o/r", fmt.Sprintf("Distinct %d?", i)))
		}()
	}
	wg.Wait()
	f.desk.afterChainRead = nil
	b.logBackstops(t)
	admitted := 0
	for i, err := range errs {
		switch {
		case err == nil:
			admitted++
		case !errors.Is(err, ErrCapReached):
			t.Errorf("raise %d: %v, want nil or ErrCapReached", i, err)
		}
	}
	if c := f.raisedCount(t); c != 3 || admitted != 3 {
		t.Errorf("chain holds %d raised entries and %d raises were admitted, want 3 and 3", c, admitted)
	}
}

// TestDesk_Raise_SupersedingLosesToAnswer_Racing (ADR-159 D4): an answer
// holds A's request lock first; a superseding raise reads A open, then blocks
// on A's lock (observed in pg_locks) while the answer commits. Under the lock
// the raise re-reads A from the chain, sees it answered, and is ErrClosed:
// one raised entry and one terminal entry on the CHAIN.
// COUNTERFACTUAL: in lockTarget, read the target BEFORE taking its lock ->
// the raise uses the stale open read -> the new request is raised (2 raised
// entries on the chain) -> red.
func TestDesk_Raise_SupersedingLosesToAnswer_Racing(t *testing.T) {
	f := newDeskFixture(t, Options{})
	obs := newLockObserver(t, f)
	ctx := context.Background()
	a := f.mustRaise(t, raiser, qBody("o/r", "Old?"))
	key := requestLockKey(f.acct, a.ID())

	inside := make(chan struct{})
	var backstop atomic.Bool
	f.desk.afterTerminalCheck = func(context.Context, string) {
		close(inside)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if obs.waiting(key) >= 1 {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		backstop.Store(true)
	}
	answerErr := make(chan error, 1)
	go func() {
		_, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: a.ID(), Actor: captain, Input: AnswerInput{Choice: "A"}})
		answerErr <- err
	}()
	<-inside
	sup := qBody("o/r", "New?")
	sup.Supersedes = a.ID().String()
	_, raiseErr := f.raiseAs(raiser, sup)
	if err := <-answerErr; err != nil {
		t.Fatalf("answer: %v", err)
	}
	f.desk.afterTerminalCheck = nil
	if backstop.Load() {
		t.Log("barrier backstop fired: the raise was never observed waiting on the request lock")
	}
	if !errors.Is(raiseErr, ErrClosed) {
		t.Errorf("superseding raise: err = %v, want ErrClosed", raiseErr)
	}
	if n, m := f.raisedCount(t), f.terminalCount(t, a.ID()); n != 1 || m != 1 {
		t.Errorf("chain holds %d raised and %d terminal entries, want 1 and 1", n, m)
	}
}

// TestDesk_Raise_NoDeadlockUnderConcurrentSupersedeAndAnswer: 20 rounds of a
// superseding raise, an answer, a withdrawal, an unrelated raise by the same
// subject and one by another subject, all at once, finish within the
// deadline with no SQLSTATE 40P01, and the target holds exactly one terminal
// entry each round.
// COUNTERFACTUAL: take the target's request lock AFTER the raised append
// (partition lock before request lock, the reverse of the terminal ops'
// order) -> see docs/raise.md for the observed outcome.
func TestDesk_Raise_NoDeadlockUnderConcurrentSupersedeAndAnswer(t *testing.T) {
	f := newDeskFixture(t, Options{Limits: func() Limits { l := DefaultLimits(); l.Cap = 1000; return l }()})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for iter := 0; iter < 20; iter++ {
		a := f.mustRaise(t, raiser, qBody("o/r", fmt.Sprintf("Target %d?", iter)))
		sup := qBody("o/r", fmt.Sprintf("Replacement %d?", iter))
		sup.Supersedes = a.ID().String()
		ops := []func() error{
			func() error {
				_, err := f.desk.Raise(ctx, RaiseParams{AccountID: f.acct, Actor: raiser, Input: sup})
				return err
			},
			func() error {
				_, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: a.ID(), Actor: captain, Input: AnswerInput{Choice: "A"}})
				return err
			},
			func() error { _, err := f.desk.Withdraw(ctx, closeBy(f, raiser, a.ID())); return err },
			func() error {
				_, err := f.desk.Raise(ctx, RaiseParams{AccountID: f.acct, Actor: raiser, Input: qBody("o/r", fmt.Sprintf("Unrelated %d?", iter))})
				return err
			},
			func() error {
				_, err := f.desk.Raise(ctx, RaiseParams{AccountID: f.acct, Actor: otherRaiser, Input: qBody("o/r", fmt.Sprintf("Other %d?", iter))})
				return err
			},
		}
		errs := make([]error, len(ops))
		var wg sync.WaitGroup
		for i, op := range ops {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = op() }()
		}
		wg.Wait()
		for i, err := range errs {
			var pgErr *pgconn.PgError
			switch {
			case err == nil, errors.Is(err, ErrClosed):
			case errors.As(err, &pgErr) && pgErr.Code == "40P01":
				t.Fatalf("iter %d op %d deadlocked: %v", iter, i, err)
			default:
				t.Fatalf("iter %d op %d: %v", iter, i, err)
			}
		}
		if m := f.terminalCount(t, a.ID()); m != 1 {
			t.Fatalf("iter %d: %s holds %d terminal entries, want 1", iter, a.ID(), m)
		}
	}
}

// TestDesk_Raise_LockOrderRequestBeforeAllocAndPartition pins the raise's
// lock order (subject -> target request -> alloc -> audit partition) as a
// deterministic control, where the load test above can only fail to observe
// a deadlock. A blocker transaction holds the supersession target's request
// lock; the superseding raise is observed WAITING on that lock in pg_locks;
// the blocker then takes a later lock in the order (the alloc lock, or the
// audit partition lock by appending an unrelated global-chain entry) and
// commits. Under the documented order the waiting raise holds neither, so
// the blocker takes it at once, and the raise then succeeds.
// COUNTERFACTUAL (alloc): take allocLockKey before lockTarget -> the raise
// holds alloc while it waits on the request lock and the blocker waits on
// alloc -> PostgreSQL aborts one with SQLSTATE 40P01 -> red.
// COUNTERFACTUAL (partition): take the target's request lock after the
// raised append -> the raise holds the partition lock while it waits ->
// 40P01 -> red.
func TestDesk_Raise_LockOrderRequestBeforeAllocAndPartition(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second func(ctx context.Context, tx pgx.Tx, f *deskFixture) error
	}{
		{"alloc", func(ctx context.Context, tx pgx.Tx, f *deskFixture) error {
			return lockXact(ctx, tx, allocLockKey(f.acct, KindDecision), "alloc")
		}},
		{"partition", func(ctx context.Context, tx pgx.Tx, f *deskFixture) error {
			k, s := audit.ActorSystem, "lock-order-blocker"
			_, err := audit.AppendGlobalChainedTx(ctx, tx, audit.GlobalChainAppendParams{
				Timestamp: testBase, Category: "token_issued", ActorKind: &k, ActorSubject: &s,
				Payload: json.RawMessage(`{}`), AccountID: f.acct,
			})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeskFixture(t, Options{})
			obs := newLockObserver(t, f)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			a := f.mustRaise(t, raiser, qBody("o/r", "Old?"))
			key := requestLockKey(f.acct, a.ID())

			blocker, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(context.Background()) }()
			if err := lockXact(ctx, blocker, key, "request"); err != nil {
				t.Fatal(err)
			}

			sup := qBody("o/r", "New?")
			sup.Supersedes = a.ID().String()
			raiseErr := make(chan error, 1)
			go func() {
				_, err := f.desk.Raise(ctx, RaiseParams{AccountID: f.acct, Actor: raiser, Input: sup})
				raiseErr <- err
			}()
			deadline := time.Now().Add(5 * time.Second)
			for obs.waiting(key) < 1 {
				if time.Now().After(deadline) {
					t.Fatal("precondition: the superseding raise was never observed waiting on the target's request lock")
				}
				time.Sleep(2 * time.Millisecond)
			}

			secondErr := tc.second(ctx, blocker, f)
			if secondErr == nil {
				secondErr = blocker.Commit(ctx)
			} else {
				_ = blocker.Rollback(ctx)
			}
			err = <-raiseErr
			for who, e := range map[string]error{"blocker taking the " + tc.name + " lock": secondErr, "superseding raise": err} {
				var pgErr *pgconn.PgError
				switch {
				case e == nil:
				case errors.As(e, &pgErr) && pgErr.Code == "40P01":
					t.Errorf("%s deadlocked (lock order inverted): %v", who, e)
				default:
					t.Errorf("%s: %v", who, e)
				}
			}
		})
	}
}
