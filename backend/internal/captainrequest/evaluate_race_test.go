package captainrequest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// TestEvaluator_NoDeadlock_SupersedeRaceWithCascade (ADR-159 D4 Cascade;
// approval condition C6). Subject A holds R1; subject B holds R2, which
// declares request_closed on R1. Raise A' supersedes R1 and is paused in
// afterRaisedAppend, holding subject A, R1's lock, alloc and the partition
// lock. Raise B' supersedes R2: it takes subject B and R2's lock, then is
// OBSERVED waiting on alloc in pg_locks. A' is released: it commits, its
// post-commit cascade waits on R2's lock, B' commits (R2 retired superseded)
// and the cascade sees R2 closed and appends nothing. Both raises, and the
// cascade (which runs inside A's Raise call), must return before a
// completion deadline SHORTER than the evaluator's HookTimeout.
// COUNTERFACTUAL: fire the cascade inside the transaction of A-prime, before commit ->
// the cascade waits on R2's lock while B' waits on alloc held by A' (whose
// connection idles in the client, so PostgreSQL sees no cycle) -> hang ->
// the completion deadline fails the test (observed: hang (deadline)).
func TestEvaluator_NoDeadlock_SupersedeRaceWithCascade(t *testing.T) {
	limits := DefaultLimits()
	limits.HookTimeout = 10 * time.Second
	const completion = 5 * time.Second
	f := newEvalFixture(t, limits)
	obs := newLockObserver(t, f.deskFixture)
	ctx := context.Background()

	r1 := f.mustRaise(t, raiser, qBody("o/r", "r1"))
	r2 := f.mustRaise(t, otherRaiser, retireBody("o/r", "r2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: r1.ID().String()}))

	paused, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	f.desk.afterRaisedAppend = func(context.Context) error {
		if first.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
		return nil
	}

	supA := qBody("o/r", "r1 again")
	supA.Supersedes = r1.ID().String()
	supB := qBody("o/r", "r2 again")
	supB.Supersedes = r2.ID().String()

	var errA, errB error
	doneA, doneB := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(doneA)
		_, errA = f.raiseAs(raiser, supA)
	}()
	select {
	case <-paused:
	case <-time.After(completion):
		t.Fatal("A' never reached afterRaisedAppend")
	}
	go func() {
		defer close(doneB)
		_, errB = f.raiseAs(otherRaiser, supB)
	}()
	allocKey := allocLockKey(f.acct, KindDecision)
	observed := false
	for deadline := time.Now().Add(completion); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if obs.waiting(allocKey) >= 1 {
			observed = true
			break
		}
	}
	if !observed {
		close(release)
		t.Fatal("B' was never observed waiting on the alloc lock")
	}
	close(release)

	timeout := time.After(completion)
	for _, d := range []struct {
		name string
		ch   chan struct{}
	}{{"A' (with its cascade)", doneA}, {"B'", doneB}} {
		select {
		case <-d.ch:
		case <-timeout:
			t.Fatalf("%s did not return within %v (HookTimeout %v): the cascade deadlocked", d.name, completion, limits.HookTimeout)
		}
	}
	for name, err := range map[string]error{"A'": errA, "B'": errB} {
		if isDeadlock(err) {
			t.Fatalf("%s: SQLSTATE 40P01: %v", name, err)
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if n := f.terminalCount(t, r2.ID()); n != 1 {
		t.Fatalf("R2: %d terminal entries, want 1", n)
	}
	got := f.retiredEntries(t, f.acct, r2.ID())
	if len(got) != 1 || got[0].payload.Predicate != PredicateSuperseded {
		t.Fatalf("R2 retired entries %+v, want one superseded", got)
	}
	if n := f.terminalCount(t, r1.ID()); n != 1 {
		t.Fatalf("R1: %d terminal entries, want 1", n)
	}
	_ = ctx
}

// TestEvaluator_ConcurrentSupersedeAnswerCascade is the load variant: in each
// iteration, superseding raises, answers and the cascades they fire race on
// R1 and R2 (R2 declares request_closed on R1). It pins exactly one terminal
// entry per request under load: every operation succeeds or is refused
// captain_request_closed, and none fails with SQLSTATE 40P01. The operations
// are released together but their overlap is not forced, so this test does
// NOT decide deadlock freedom; TestEvaluator_NoDeadlock_SupersedeRaceWithCascade
// does. HookTimeout is raised above the per-iteration completion deadline, so
// a cascade stalled on a lock fails the test at that deadline instead of
// being swallowed by the hook's own timeout.
func TestEvaluator_ConcurrentSupersedeAnswerCascade(t *testing.T) {
	limits := DefaultLimits()
	limits.HookTimeout = 10 * time.Second
	const completion = 5 * time.Second
	f := newEvalFixture(t, limits)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		r1 := f.mustRaise(t, raiser, qBody("o/r", "r1"))
		r2 := f.mustRaise(t, otherRaiser, retireBody("o/r", "r2", RetirePredicate{Predicate: PredicateRequestClosed, Ref: r1.ID().String()}))
		supA := qBody("o/r", "r1 again")
		supA.Supersedes = r1.ID().String()
		supB := qBody("o/r", "r2 again")
		supB.Supersedes = r2.ID().String()
		ops := []func() error{
			func() error { _, err := f.raiseAs(raiser, supA); return err },
			func() error { _, err := f.raiseAs(otherRaiser, supB); return err },
			func() error {
				_, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: r1.ID(), Actor: captain, Input: AnswerInput{Choice: "A"}})
				return err
			},
			func() error {
				_, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: r2.ID(), Actor: captain, Input: AnswerInput{Choice: "A"}})
				return err
			},
		}
		errs := make([]error, len(ops))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for j, op := range ops {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[j] = op()
			}()
		}
		close(start)
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(completion):
			t.Fatalf("iteration %d: the operations did not return within %v (HookTimeout %v)", i, completion, limits.HookTimeout)
		}
		for j, err := range errs {
			if isDeadlock(err) || (err != nil && !errors.Is(err, ErrClosed)) {
				t.Fatalf("iteration %d op %d: %v", i, j, err)
			}
		}
		for _, id := range []ID{r1.ID(), r2.ID()} {
			if n := f.terminalCount(t, id); n != 1 {
				t.Fatalf("iteration %d: %s has %d terminal entries, want 1", i, id, n)
			}
		}
		// Each superseding raise left a new open request; close them so the
		// next iteration starts from the same shape.
		for _, id := range f.openIDs(t, "o/r", raiser.Subject) {
			if _, err := f.desk.Withdraw(ctx, closeBy(f.deskFixture, raiser, id)); err != nil && !errors.Is(err, ErrClosed) {
				t.Fatal(err)
			}
		}
		for _, id := range f.openIDs(t, "o/r", otherRaiser.Subject) {
			if _, err := f.desk.Withdraw(ctx, closeBy(f.deskFixture, otherRaiser, id)); err != nil && !errors.Is(err, ErrClosed) {
				t.Fatal(err)
			}
		}
	}
}
