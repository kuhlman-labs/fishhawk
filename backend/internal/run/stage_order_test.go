package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

type orderStage struct {
	typ   StageType
	state StageState
}

// orderRun creates a running run with the given stages in this order.
func orderRun(t *testing.T, pool *pgxpool.Pool, stages ...orderStage) (runID uuid.UUID, ids []uuid.UUID) {
	t.Helper()
	repo, ctx := NewPostgresRepository(pool), t.Context()
	r, err := repo.CreateRun(ctx, CreateRunParams{Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: TriggerCLI})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.TransitionRun(ctx, r.ID, StateRunning); err != nil {
		t.Fatal(err)
	}
	for i, s := range stages {
		st, err := repo.CreateStage(ctx, CreateStageParams{RunID: r.ID, Sequence: i, Type: s.typ, ExecutorKind: ExecutorAgent, ExecutorRef: "x"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, st.ID)
		category := (*string)(nil)
		if s.state == StageStateFailed {
			c := string(FailureC)
			category = &c
		}
		if _, err := pool.Exec(ctx, "UPDATE stages SET state = $2, failure_category = $3 WHERE id = $1", st.ID, string(s.state), category); err != nil {
			t.Fatal(err)
		}
	}
	return r.ID, ids
}

func orderStates(t *testing.T, repo Repository, runID uuid.UUID) string {
	t.Helper()
	stages, err := repo.ListStagesForRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range stages {
		out = append(out, string(s.State))
	}
	return strings.Join(out, " ")
}

// No way to move a stage starts one behind an unfinished implement stage. Once
// that has finished, the same call goes through.
func TestStageOrder_EveryStageWriterStarts(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool).(*postgresRepo)
	for name, move := range stageWriters {
		from, to := StageStateAwaitingHostDispatch, StageStateDispatched
		switch name {
		case "RetryStage":
			from, to = StageStateFailed, StageStateAwaitingChildren
		case "FailStage", "TransitionStageFromPlan": // see TestPlanHold: the same check, called with these edges there
			continue
		}
		for _, state := range []StageState{StageStatePending, StageStateRunning, StageStateAwaitingApproval, StageStateSucceeded} {
			_, ids := orderRun(t, pool, orderStage{StageTypeImplement, state}, orderStage{StageTypeAcceptance, from})
			err := move(t.Context(), repo, ids[1], from, to)
			after, gerr := repo.GetStage(t.Context(), ids[1])
			if gerr != nil {
				t.Fatal(gerr)
			}
			var held ImplementNotFinishedError
			if state == StageStateSucceeded {
				if err != nil || after.State != to {
					t.Errorf("%s behind a finished implement stage: %v, stage %s; want %s", name, err, after.State, to)
				}
			} else if !errors.As(err, &held) || held.ImplementStageID != ids[0] || held.ImplementState != state || held.StageID != ids[1] || after.State != from {
				t.Errorf("%s behind a %s implement stage: %v, stage %s; want it held at %s", name, state, err, after.State, from)
			}
		}
	}
}

// The rule is about the stages before a start and after a reopening, not about
// any other stage of the run.
func TestStageOrder_BeforeAndAfter(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	impl, acc, dep := StageTypeImplement, StageTypeAcceptance, StageTypeDeploy
	for _, tc := range []struct {
		name   string
		stages []orderStage
		move   int
		to     StageState
		want   error // nil, or an instance of the refusal
	}{
		{"start behind a failed one", []orderStage{{impl, StageStateFailed}, {acc, StageStatePending}}, 1, StageStateDispatched, nil},
		{"start behind a cancelled one", []orderStage{{impl, StageStateCancelled}, {acc, StageStatePending}}, 1, StageStateDispatched, nil},
		{"start before one", []orderStage{{acc, StageStatePending}, {impl, StageStateRunning}}, 0, StageStateDispatched, nil},
		{"second implement stage behind the first", []orderStage{{impl, StageStateRunning}, {impl, StageStatePending}}, 1, StageStateDispatched, ImplementNotFinishedError{}},
		{"an acceptance stage in between does not count", []orderStage{{impl, StageStateSucceeded}, {acc, StageStateRunning}, {dep, StageStateAwaitingDeployApproval}}, 2, StageStateDispatched, nil},
		{"parking for approval", []orderStage{{impl, StageStateRunning}, {dep, StageStatePending}}, 1, StageStateAwaitingDeployApproval, ImplementNotFinishedError{}},
		{"a started stage goes on", []orderStage{{impl, StageStateRunning}, {acc, StageStateDispatched}}, 1, StageStateRunning, nil},
		{"a waiting stage is cancelled", []orderStage{{impl, StageStateRunning}, {acc, StageStatePending}}, 1, StageStateCancelled, nil},

		{"reopen before a dispatched one", []orderStage{{impl, StageStateSucceeded}, {acc, StageStateDispatched}}, 0, StageStatePending, LaterStageAtWorkError{StageState: StageStateDispatched}},
		{"reopen before a running one", []orderStage{{impl, StageStateSucceeded}, {acc, StageStateRunning}}, 0, StageStatePending, LaterStageAtWorkError{StageState: StageStateRunning}},
		{"reopen before children", []orderStage{{impl, StageStateSucceeded}, {impl, StageStateAwaitingChildren}}, 0, StageStatePending, LaterStageAtWorkError{StageState: StageStateAwaitingChildren}},
		{"reopen before a deployment", []orderStage{{impl, StageStateSucceeded}, {dep, StageStateAwaitingDeployment}}, 0, StageStatePending, LaterStageAtWorkError{StageState: StageStateAwaitingDeployment}},
		{"reopen before a waiting one", []orderStage{{impl, StageStateSucceeded}, {acc, StageStateAwaitingHostDispatch}}, 0, StageStatePending, nil},
		{"reopen before a gate", []orderStage{{impl, StageStateSucceeded}, {dep, StageStateAwaitingDeployApproval}}, 0, StageStatePending, nil},
		{"reopen behind a running one", []orderStage{{impl, StageStateRunning}, {impl, StageStateSucceeded}}, 1, StageStatePending, nil},
		{"another stage reopens", []orderStage{{acc, StageStateSucceeded}, {impl, StageStateRunning}}, 0, StageStatePending, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, ids := orderRun(t, pool, tc.stages...)
			before := orderStates(t, repo, runID)
			_, err := repo.TransitionStage(t.Context(), ids[tc.move], tc.to, nil)
			after := orderStates(t, repo, runID)
			switch want := tc.want.(type) {
			case nil:
				if err != nil {
					t.Errorf("refused: %v", err)
				}
			case ImplementNotFinishedError:
				if !errors.As(err, &want) || want.ImplementStageID != ids[0] || after != before {
					t.Errorf("%v, stages %s; want ImplementNotFinishedError and %s", err, after, before)
				}
			case LaterStageAtWorkError:
				var got LaterStageAtWorkError
				if !errors.As(err, &got) || got.StageID != ids[1] || got.StageState != want.StageState || after != before {
					t.Errorf("%v, stages %s; want LaterStageAtWorkError and %s", err, after, before)
				}
			}
		})
	}
}

// A retry reopens as well, to its own work or to its children's.
func TestStageOrder_RetryBeforeWork(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	for _, to := range []StageState{StageStatePending, StageStateAwaitingChildren, StageStateAwaitingApproval} {
		runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateFailed}, orderStage{StageTypeAcceptance, StageStateRunning})
		_, err := repo.RetryStage(t.Context(), ids[0], to)
		reopens := to != StageStateAwaitingApproval
		if got := errors.As(err, new(LaterStageAtWorkError)); got != reopens || (!reopens && err != nil) {
			t.Errorf("retry to %s: %v; refused should be %v", to, err, reopens)
		}
		if states := orderStates(t, repo, runID); reopens && states != "failed running" {
			t.Errorf("retry to %s left %s", to, states)
		}
	}
}

func TestLaterStageAtWorkError(t *testing.T) {
	id := uuid.New()
	for _, target := range []error{ErrRetryNotApplicable, ErrReviveNotApplicable} {
		if !errors.Is(ImplementNotFinishedError{StageID: id}, target) {
			t.Errorf("a held start is not %v", target)
		}
	}
	for state, remedy := range map[StageState]string{
		StageStateDispatched:         "fishhawk_reap_stage",
		StageStateRunning:            "fishhawk_reap_stage",
		StageStateAwaitingChildren:   "child runs have ended",
		StageStateAwaitingDeployment: "deployment has ended",
	} {
		err := LaterStageAtWorkError{StageID: id, StageType: StageTypeAcceptance, StageState: state}
		if msg := err.Error(); !strings.Contains(msg, remedy) || !strings.Contains(msg, id.String()) || !strings.Contains(msg, string(state)) {
			t.Errorf("%s: %q, want the stage and %q", state, msg, remedy)
		}
		for _, target := range []error{ErrFixupNotApplicable, ErrRetryNotApplicable, ErrRedriveNotApplicable, ErrReviveNotApplicable} {
			if !errors.Is(err, target) {
				t.Errorf("%s is not %v", state, target)
			}
		}
		if errors.Is(err, ErrFixupBudgetExhausted) {
			t.Errorf("%s reads as a spent budget", state)
		}
	}
}

// waitForLock returns once some session of the test database waits for a lock.
// done holds the result of the call that should be waiting.
func waitForLock(t *testing.T, pool *pgxpool.Pool, done chan error) {
	t.Helper()
	for {
		var waiting bool
		if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if len(done) > 0 {
			t.Fatalf("the call ended before it waited: %v", <-done)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var fixupOnce = FixupOptions{MaxPasses: 1, HardCeiling: 1, TolerateUndispatchedAcceptance: true}

// A start and a reopening at the same moment: the first one wins, the other one
// is refused, whichever comes first.
func TestStageOrder_StartAndReopeningAtOnce(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	seed := func() (uuid.UUID, []uuid.UUID) {
		return orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
			orderStage{StageTypeAcceptance, StageStateAwaitingHostDispatch}, orderStage{StageTypeReview, StageStateAwaitingApproval})
	}
	t.Run("start first", func(t *testing.T) {
		runID, ids := seed()
		done := make(chan error, 1)
		if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			if _, err := TransitionStageFromLiveRunTx(t.Context(), tx, ids[1], StageStateAwaitingHostDispatch, StageStateDispatched); err != nil {
				return err
			}
			go func() {
				_, err := FixupStage(context.WithoutCancel(t.Context()), repo, ids[0], fixupOnce)
				done <- err
			}()
			waitForLock(t, pool, done)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.As(err, new(LaterStageAtWorkError)) || !errors.Is(err, ErrFixupNotApplicable) {
			t.Errorf("fix-up: %v, want LaterStageAtWorkError", err)
		}
		if got := orderStates(t, repo, runID); got != "succeeded dispatched awaiting_approval" {
			t.Errorf("stages %s; want only the acceptance stage started and the review untouched", got)
		}
	})
	t.Run("reopening first", func(t *testing.T) {
		runID, ids := seed()
		done := make(chan error, 1)
		if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			if _, err := TransitionStageFromTx(t.Context(), tx, ids[0], StageStateSucceeded, StageStatePending); err != nil {
				return err
			}
			go func() {
				_, err := repo.TransitionStage(context.WithoutCancel(t.Context()), ids[1], StageStateDispatched, nil)
				done <- err
			}()
			waitForLock(t, pool, done)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.As(err, new(ImplementNotFinishedError)) {
			t.Errorf("start: %v, want ImplementNotFinishedError", err)
		}
		if got := orderStates(t, repo, runID); got != "pending awaiting_host_dispatch awaiting_approval" {
			t.Errorf("stages %s; want the acceptance stage still parked", got)
		}
	})
}

// Between the steps of a fix-up nobody sees a stage that waits again beside an
// implement stage that still reads finished, and a refused fix-up moves nothing.
func TestStageOrder_FixupMovesAllStagesAtOnce(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	for _, tc := range []struct {
		acceptance StageState
		review     StageState
		opts       func(acceptance uuid.UUID) FixupOptions
		before     string
	}{
		{StageStateSucceeded, StageStateAwaitingApproval, func(id uuid.UUID) FixupOptions {
			return FixupOptions{MaxPasses: 1, HardCeiling: 1, AcceptanceStageID: &id}
		}, "succeeded succeeded awaiting_approval"},
		{StageStateFailed, StageStatePending, func(uuid.UUID) FixupOptions {
			return FixupOptions{MaxPasses: 1, HardCeiling: 1, AdmitInfraParkedAcceptance: true}
		}, "succeeded failed pending"},
	} {
		t.Run(string(tc.acceptance), func(t *testing.T) {
			runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
				orderStage{StageTypeAcceptance, tc.acceptance}, orderStage{StageTypeReview, tc.review})
			done := make(chan error, 1)
			var dec *FixupDecision
			if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
				// The implement row is the last one the fix-up moves.
				if _, err := rundb.New(tx).LockStageForUpdate(t.Context(), ids[0]); err != nil {
					return err
				}
				go func() {
					var err error
					dec, err = FixupStage(context.WithoutCancel(t.Context()), repo, ids[0], tc.opts(ids[1]))
					done <- err
				}()
				waitForLock(t, pool, done)
				if got := orderStates(t, repo, runID); got != tc.before {
					t.Errorf("between the steps: %s, want %s", got, tc.before)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := orderStates(t, repo, runID); got != "pending pending pending" {
				t.Errorf("after the fix-up: %s", got)
			}
			acc := dec.ReopenedAcceptance
			if tc.acceptance == StageStateFailed {
				acc = dec.ReparkedAcceptance
			}
			if dec.Stage.State != StageStatePending || (dec.ReparkedReview != nil) != (tc.review == StageStateAwaitingApproval) || acc == nil || acc.State != StageStatePending {
				t.Errorf("decision %+v; want the three moved rows", dec)
			}
		})
	}
	// The last step is refused: the steps before it do not stand.
	runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
		orderStage{StageTypeAcceptance, StageStateFailed}, orderStage{StageTypeReview, StageStatePending}, orderStage{StageTypeDeploy, StageStatePending})
	opts := FixupOptions{MaxPasses: 1, HardCeiling: 1, AdmitInfraParkedAcceptance: true}
	adm, err := admitFixup(t.Context(), repo, ids[0], opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), "UPDATE stages SET state = 'awaiting_deployment' WHERE id = $1", ids[3]); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.(fixupReopener).reopenForFixup(t.Context(), adm); !errors.As(err, new(LaterStageAtWorkError)) {
		t.Errorf("a deployment since the admission: %v, want LaterStageAtWorkError", err)
	}
	if got := orderStates(t, repo, runID); got != "succeeded failed pending awaiting_deployment" {
		t.Errorf("a refused fix-up left %s", got)
	}
}

// The admission refuses before anything is written, for every later stage and not
// only for the acceptance stage in front of the review.
func TestStageOrder_FixupAdmission(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	_, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
		orderStage{StageTypeReview, StageStateAwaitingApproval}, orderStage{StageTypeDeploy, StageStateAwaitingDeployment})
	var busy LaterStageAtWorkError
	if err := FixupApplicable(t.Context(), repo, ids[0], fixupOnce); !errors.As(err, &busy) || busy.StageID != ids[2] {
		t.Errorf("before a deployment: %v, want LaterStageAtWorkError", err)
	}
	_, ids = orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
		orderStage{StageTypeAcceptance, StageStateRunning}, orderStage{StageTypeReview, StageStatePending})
	err := FixupApplicable(t.Context(), repo, ids[0], fixupOnce)
	if !errors.As(err, &busy) || busy.StageID != ids[1] || !strings.Contains(err.Error(), "fishhawk_reap_stage") || !errors.Is(err, ErrFixupNotApplicable) {
		t.Errorf("before a running acceptance stage: %v, want its remedy", err)
	}
}

// An acceptance stage hangs because its runner is gone. The fix-up is refused with
// the remedy, and goes through once the stage has been reaped.
func TestStageOrder_FixupAfterAReap(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	for _, hanging := range []StageState{StageStateDispatched, StageStateRunning} {
		runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
			orderStage{StageTypeAcceptance, hanging}, orderStage{StageTypeReview, StageStatePending})
		opts := FixupOptions{MaxPasses: 1, HardCeiling: 1, AdmitInfraParkedAcceptance: true}
		if _, err := FixupStage(t.Context(), repo, ids[0], opts); !errors.As(err, new(LaterStageAtWorkError)) || !strings.Contains(err.Error(), "fishhawk_reap_stage") {
			t.Fatalf("while it is %s: %v, want the remedy", hanging, err)
		}
		if _, err := FailStage(t.Context(), repo, ids[1], FailureC, "the runner is gone"); err != nil {
			t.Fatal(err)
		}
		if _, err := FixupStage(t.Context(), repo, ids[0], opts); err != nil {
			t.Fatalf("after the reap: %v", err)
		}
		if got := orderStates(t, repo, runID); got != "pending pending pending" {
			t.Errorf("after the fix-up: %s", got)
		}
	}
}

// An audit append holds the run and then needs the stage. It never takes the stage
// order lock, so neither side fails, in both orders of arrival.
func TestStageOrder_DuringAnAppend(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool).(*postgresRepo)
	runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateRunning}, orderStage{StageTypeReview, StageStatePending})
	entry := audit.ChainAppendParams{RunID: runID, StageID: &ids[0], Timestamp: time.Now().UTC(), Category: "x", Payload: []byte(`{}`)}
	guarded := func(from, to StageState) error {
		_, err := repo.TransitionStageFromAttemptGuarded(context.WithoutCancel(t.Context()), ids[0], from, to, "", nil,
			StageEdgeGuard{Categories: []string{"x"}, Decide: func([]StageEdgeGuardRow) error { return nil }, LegacyIdentity: true})
		return err
	}
	done := make(chan error, 1)
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := rundb.New(tx).LockRunForUpdate(t.Context(), runID); err != nil {
			return err
		}
		go func() { done <- guarded(StageStateRunning, StageStateSucceeded) }()
		waitForLock(t, pool, done)
		_, err := audit.AppendChainedTx(t.Context(), tx, entry)
		return err
	}); err != nil {
		t.Fatalf("append first: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the edge behind it: %v", err)
	}
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := lockStageOrder(t.Context(), tx, ids[0]); err != nil {
			return err
		}
		go func() {
			_, err := audit.NewPostgresRepository(pool).AppendChained(context.WithoutCancel(t.Context()), entry)
			done <- err
		}()
		select {
		case err := <-done: // the append goes on beside the lock
			return err
		case <-time.After(30 * time.Second):
			return errors.New("the append waits for the stage order lock")
		}
	}); err != nil {
		t.Fatalf("append beside the lock: %v", err)
	}
}

// Runs do not wait for each other.
func TestStageOrder_LockIsPerRun(t *testing.T) {
	pool := pgtest.NewPool(t)
	runA, a := orderRun(t, pool, orderStage{StageTypeImplement, StageStatePending})
	runB, _ := orderRun(t, pool, orderStage{StageTypeImplement, StageStatePending})
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := lockStageOrder(t.Context(), tx, a[0]); err != nil {
			return err
		}
		for id, want := range map[uuid.UUID]bool{runA: false, runB: true} {
			var free bool
			// The same key as lockRunStageOrder takes.
			if err := pool.QueryRow(t.Context(), `SELECT pg_try_advisory_xact_lock(hashtextextended('fishhawk:stage-order:' || $1::text, 0))`, id.String()).Scan(&free); err != nil {
				return err
			}
			if free != want {
				t.Errorf("the lock of run %s is free: %v, want %v", id, free, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Whoever starts or reopens a stage takes the stage order lock before a row lock.
func TestStageOrder_LockComesFirst(t *testing.T) {
	writes := regexp.MustCompile(`\b(transitionStageTx|retryLockedStage|lockRecoveryRows|run\.TransitionStageFrom\w*Tx)\(ctx`)
	order := regexp.MustCompile(`\b(lockStageOrder|lockRunStageOrder|transitionStageTx|retryStageTx|lockRecoveryRows|LockRecoveryTx|LockStageOrder|TransitionStageFrom\w*Tx)\(ctx`)
	rows := regexp.MustCompile(`LockStageForUpdate\(|LockRunForUpdate\(|lockStageForGuardedEdge|stagepin\.LockTx\(|FOR (NO KEY )?UPDATE`)
	function := regexp.MustCompile(`(?m)^func (?:\([^)]*\) )?(\w+)`)
	comment := regexp.MustCompile(`(?m)^\s*//.*$`)
	// Called with the lock held; each caller of theirs is checked here as well.
	inside := map[string]bool{"retryLockedStage": true}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.Glob("../*/*.go")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, outside...)
	checked := map[string]int{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		code := comment.ReplaceAllString(string(src), "")
		at := function.FindAllStringSubmatchIndex(code, -1)
		for i, m := range at {
			end := len(code)
			if i+1 < len(at) {
				end = at[i+1][0]
			}
			name, body := code[m[2]:m[3]], code[m[3]:end]
			if !writes.MatchString(body) && name != "transitionStageTx" && name != "lockRecoveryRows" || inside[name] {
				continue
			}
			checked[filepath.Base(filepath.Dir(f))]++
			lock, row := order.FindStringIndex(body), rows.FindStringIndex(body)
			if lock == nil || (row != nil && row[0] < lock[0]) {
				t.Errorf("%s: %s locks a row before the stage order", f, name)
			}
		}
	}
	if checked["."] < 8 || checked["concurrency"] != 1 {
		t.Errorf("checked %v functions; want at least 8 here and the slot admission", checked)
	}
}

// AdmitStart gives a caller's transaction the answer a start would get, and a
// reopening waits until that transaction has ended.
func TestStageOrder_AdmitStart(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	_, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded}, orderStage{StageTypeDeploy, StageStateAwaitingDeployApproval})
	done := make(chan error, 1)
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := AdmitStart(t.Context(), tx, ids[1]); err != nil {
			return err
		}
		go func() {
			_, err := repo.TransitionStage(context.Background(), ids[0], StageStatePending, nil)
			done <- err
		}()
		waitForLock(t, pool, done)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the reopening afterwards: %v", err)
	}
	var held ImplementNotFinishedError
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error { return AdmitStart(t.Context(), tx, ids[1]) }); !errors.As(err, &held) || held.ImplementStageID != ids[0] {
		t.Errorf("behind the reopened stage: %v; want it held", err)
	}
}

// Every writer waits for the order lock before it changes anything: a request that
// ends while another one holds the lock leaves the stages as they were.
func TestStageOrder_EveryStageWriterWaitsForTheLock(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool).(*postgresRepo)
	runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
		orderStage{StageTypeAcceptance, StageStateFailed}, orderStage{StageTypeReview, StageStatePending}, orderStage{StageTypeDeploy, StageStateAwaitingHostDispatch})
	implement, err := repo.GetStage(t.Context(), ids[0])
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]func(context.Context) error{
		"reopenForFixup": func(ctx context.Context) error {
			_, err := repo.reopenForFixup(ctx, &fixupAdmission{stage: implement})
			return err
		},
		"inPinnedStageTx": func(ctx context.Context) error {
			return repo.inPinnedStageTx(ctx, ids[3], runID, func(pgx.Tx, StageState) error { return nil })
		},
		"AdmitStart": func(ctx context.Context) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return AdmitStart(ctx, tx, ids[3]) })
		},
		"LockStageOrder": func(ctx context.Context) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return LockStageOrder(ctx, tx, ids[3]) })
		},
		"lockRecoveryRows": func(ctx context.Context) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return lockRecoveryRows(ctx, tx, nil, map[uuid.UUID]*Run{runID: {ID: runID}})
			})
		},
	}
	for name, move := range stageWriters {
		id, from, to := ids[3], StageStateAwaitingHostDispatch, StageStateDispatched
		if name == "RetryStage" {
			id, from, to = ids[1], StageStateFailed, StageStatePending
		}
		calls[name] = func(ctx context.Context) error { return move(ctx, repo, id, from, to) }
	}
	before := orderStates(t, repo, runID)
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := lockRunStageOrder(t.Context(), tx, runID); err != nil {
			return err
		}
		for name, call := range calls {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			if err := call(ctx); err == nil || ctx.Err() == nil {
				t.Errorf("%s did not wait for the lock: %v", name, err)
			}
			cancel()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := orderStates(t, repo, runID); got != before {
		t.Errorf("stages %s, want %s", got, before)
	}
}

// A stage that moved since the admission refuses the whole fix-up.
func TestStageOrder_FixupOfAMovedStage(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool).(*postgresRepo)
	runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded},
		orderStage{StageTypeAcceptance, StageStateCancelled}, orderStage{StageTypeReview, StageStateCancelled})
	at := func(i int, typ StageType, state StageState) *Stage {
		return &Stage{ID: ids[i], RunID: runID, Type: typ, State: state}
	}
	implement := at(0, StageTypeImplement, StageStateSucceeded)
	for name, adm := range map[string]*fixupAdmission{
		"review":            {stage: implement, reviewToRepark: at(2, StageTypeReview, StageStateAwaitingApproval)},
		"acceptance":        {stage: implement, acceptance: at(1, StageTypeAcceptance, StageStateSucceeded)},
		"parked acceptance": {stage: implement, parkedAcceptance: at(1, StageTypeAcceptance, StageStateFailed)},
	} {
		if _, err := repo.reopenForFixup(t.Context(), adm); err == nil {
			t.Errorf("%s: moved from cancelled", name)
		}
		if got := orderStates(t, repo, runID); got != "succeeded cancelled cancelled" {
			t.Errorf("%s: stages %s", name, got)
		}
	}
}

// A retry that resumes child runs is a start: it waits for the implement stage
// before it, and uses up no retry.
func TestStageOrder_RetryResumesChildren(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	runID, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateRunning}, orderStage{StageTypeImplement, StageStateFailed})
	if _, err := pool.Exec(t.Context(), `UPDATE stages SET failure_category = 'C', failure_reason = 'x' WHERE id = $1`, ids[1]); err != nil {
		t.Fatal(err)
	}
	child, _ := orderRun(t, pool, orderStage{StageTypeImplement, StageStatePending})
	if _, err := pool.Exec(t.Context(), `UPDATE runs SET decomposed_from = $2 WHERE id = $1`, child, runID); err != nil {
		t.Fatal(err)
	}
	var held ImplementNotFinishedError
	if _, err := RetryStage(t.Context(), repo, ids[1], RetryOptions{}); !errors.As(err, &held) || held.ImplementStageID != ids[0] || !errors.Is(err, ErrRetryNotApplicable) {
		t.Fatalf("%v; want it to wait for the first implement stage", err)
	}
	if st, err := repo.GetStage(t.Context(), ids[1]); err != nil || st.SelfRetryCount != 0 {
		t.Errorf("%+v, %v; want no retry used up", st, err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE stages SET state = 'succeeded' WHERE id = $1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if dec, err := RetryStage(t.Context(), repo, ids[1], RetryOptions{}); err != nil || dec.Stage.State != StageStateAwaitingChildren {
		t.Errorf("after it: %+v, %v", dec, err)
	}
}

// A rejection ends every stage that a failure may end, by its locked state, also
// behind an unfinished implement stage. No other category takes the short way.
func TestRejectStage(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	told := 0
	repo.(StageTerminalObservable).SetStageTerminalObserver(func(context.Context, *Stage) { told++ })
	for from, ends := range map[StageState]bool{
		StageStatePending: true, StageStateAwaitingHostDispatch: true, StageStateDispatched: true, StageStateRunning: true,
		StageStateAwaitingApproval: true, StageStateAwaitingChildren: false, StageStateSucceeded: false,
	} {
		_, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateRunning}, orderStage{StageTypeAcceptance, from})
		before := told
		out, err := RejectStage(t.Context(), repo, ids[1], "no")
		if (err == nil) != ends {
			t.Errorf("%s: %v; should end: %v", from, err, ends)
		}
		if ended := told > before; ended != ends {
			t.Errorf("%s: the terminal observer was called: %v", from, ended)
		}
		if err == nil && (out.State != StageStateFailed || *out.FailureCategory != FailureD || *out.FailureReason != "no" || out.EndedAt == nil) {
			t.Errorf("%s: %+v", from, out)
		}
	}
	_, ids := orderRun(t, pool, orderStage{StageTypeImplement, StageStateSucceeded}, orderStage{StageTypeAcceptance, StageStateAwaitingHostDispatch})
	cat, reason := FailureC, "x"
	if _, err := repo.TransitionStage(t.Context(), ids[1], StageStateFailed, &StageCompletion{FailureCategory: &cat, FailureReason: &reason}); err == nil {
		t.Error("another category took the short way")
	}
	if _, err := RejectStage(t.Context(), repo, uuid.New(), "no"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such stage: %v", err)
	}
}
