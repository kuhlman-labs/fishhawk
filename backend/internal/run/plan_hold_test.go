package run

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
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

// planHoldRun creates a run with a plan stage and the given stage behind it, and
// puts both into their states.
func planHoldRun(t *testing.T, pool *pgxpool.Pool, planState StageState, typ StageType, from StageState) (plan, stage uuid.UUID) {
	t.Helper()
	repo, ctx := NewPostgresRepository(pool), t.Context()
	r, err := repo.CreateRun(ctx, CreateRunParams{Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: TriggerCLI})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]uuid.UUID, 2)
	for i, s := range []struct {
		typ   StageType
		state StageState
	}{{StageTypePlan, planState}, {typ, from}} {
		st, err := repo.CreateStage(ctx, CreateStageParams{RunID: r.ID, Sequence: i, Type: s.typ, ExecutorKind: ExecutorAgent, ExecutorRef: "x"})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = st.ID
		if _, err := pool.Exec(ctx, "UPDATE stages SET state = $2 WHERE id = $1", st.ID, string(s.state)); err != nil {
			t.Fatal(err)
		}
	}
	return ids[0], ids[1]
}

// stageWriters are the ways to move a stage to a state of the caller's choice.
var stageWriters = map[string]func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error{
	"TransitionStage": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, _, to StageState) error {
		_, err := repo.TransitionStage(ctx, id, to, nil)
		return err
	},
	"TransitionStageFrom": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error {
		_, err := repo.TransitionStageFrom(ctx, id, from, to, nil)
		return err
	},
	"TransitionStageFromAttempt": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error {
		_, err := repo.TransitionStageFromAttempt(ctx, id, from, to, "", nil)
		return err
	},
	"TransitionStageFromAttemptGuarded": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error {
		_, err := repo.TransitionStageFromAttemptGuarded(ctx, id, from, to, "", nil, StageEdgeGuard{
			Categories: []string{"x"}, Decide: func([]StageEdgeGuardRow) error { return nil }, LegacyIdentity: true})
		return err
	},
	"TransitionStageFromPlan": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error {
		_, err := repo.TransitionStageFromPlan(ctx, id, from, to, "", uuid.Nil)
		return err
	},
	"TransitionStageFromLiveRun": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error {
		_, err := repo.TransitionStageFromLiveRun(ctx, id, from, to)
		return err
	},
	"TransitionStageFromTx": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error {
		return pgx.BeginFunc(ctx, repo.pool, func(tx pgx.Tx) error {
			_, err := TransitionStageFromTx(ctx, tx, id, from, to)
			return err
		})
	},
	"TransitionStageFromLiveRunTx": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, from, to StageState) error {
		return pgx.BeginFunc(ctx, repo.pool, func(tx pgx.Tx) error {
			_, err := TransitionStageFromLiveRunTx(ctx, tx, id, from, to)
			return err
		})
	},
	"FailStage": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, _, _ StageState) error {
		_, err := FailStage(ctx, repo, id, FailureC, "x")
		return err
	},
	"RetryStage": func(ctx context.Context, repo *postgresRepo, id uuid.UUID, _, to StageState) error {
		_, err := repo.RetryStage(ctx, id, to)
		return err
	},
}

// No way to move a stage starts one behind a plan stage that has not succeeded.
// Once it has, the same call is not held.
func TestPlanHold_EveryStageWriter(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool).(*postgresRepo)
	for name, move := range stageWriters {
		typ, from, to := StageTypeImplement, StageStateAwaitingHostDispatch, StageStateDispatched
		if name == "RetryStage" {
			from, to = StageStateFailed, StageStateAwaitingChildren
		}
		for _, planState := range []StageState{StageStateRunning, StageStateSucceeded} {
			plan, id := planHoldRun(t, pool, planState, typ, from)
			err := move(t.Context(), repo, id, from, to)
			after, gerr := repo.GetStage(t.Context(), id)
			if gerr != nil {
				t.Fatal(gerr)
			}
			var held PlanNotSucceededError
			if planState == StageStateSucceeded {
				want := to
				if name == "FailStage" {
					want = StageStateFailed
				}
				if err != nil || after.State != want {
					t.Errorf("%s behind a succeeded plan: %v, stage %s; want %s", name, err, after.State, want)
				}
			} else if !errors.As(err, &held) || held.PlanStageID != plan || held.PlanState != planState || after.State != from {
				t.Errorf("%s behind a %s plan: %v, stage %s; want it held at %s", name, planState, err, after.State, from)
			}
		}
	}
}

// Each edge that starts a stage is held; the ends without work are not.
func TestPlanHold_Edges(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	category := FailureC
	for _, tc := range []struct {
		typ      StageType
		from, to StageState
		held     bool
	}{
		{StageTypeImplement, StageStatePending, StageStateDispatched, true},
		{StageTypeImplement, StageStatePending, StageStateAwaitingHostDispatch, true},
		{StageTypeImplement, StageStatePending, StageStateAwaitingChildren, true},
		{StageTypeDeploy, StageStatePending, StageStateAwaitingDeployApproval, true},
		{StageTypeDeploy, StageStateAwaitingDeployApproval, StageStateDispatched, true},
		{StageTypeReview, StageStatePending, StageStateAwaitingApproval, true},
		{StageTypeImplement, StageStatePending, StageStateCancelled, false},
		{StageTypeImplement, StageStatePending, StageStateFailed, false},
		{StageTypeImplement, StageStateAwaitingHostDispatch, StageStateCancelled, false},
		{StageTypeImplement, StageStateRunning, StageStateAwaitingApproval, false},
	} {
		_, id := planHoldRun(t, pool, StageStateAwaitingApproval, tc.typ, tc.from)
		var completion *StageCompletion
		if tc.to == StageStateFailed {
			completion = &StageCompletion{FailureCategory: &category}
		}
		_, err := repo.TransitionStage(t.Context(), id, tc.to, completion)
		if held := errors.As(err, new(PlanNotSucceededError)); held != tc.held || (!held && err != nil) {
			t.Errorf("%s %s → %s: %v; want held %v", tc.typ, tc.from, tc.to, err, tc.held)
		}
	}
}

// A new way to write a stage's state has to be added here: to stageWriters when
// its caller chooses the state, or below with the reason it starts nothing.
func TestPlanHold_NoOtherStageWriter(t *testing.T) {
	typ, state := reflect.TypeFor[*postgresRepo](), reflect.TypeFor[StageState]()
	for i := range typ.NumMethod() {
		m := typ.Method(i)
		for p := range m.Type.NumIn() {
			if m.Type.In(p) == state && stageWriters[m.Name] == nil && m.Name != "SupersedeStrandedStageOnMerge" { // to superseded only
				t.Errorf("%s takes a stage state and is not in stageWriters", m.Name)
			}
		}
	}

	callers := map[string]string{
		"transitionStageTx":              "checked",
		"retryLockedStage":               "checked",
		"ReviveRunOnReopen":              "a cancelled review stage back to its gate",
		"SupersedeStrandedStageOnMerge":  "to superseded",
		"ResumeAwaitingInputAndAppend":   "back to pending",
		"ParkScopeCompletenessAndAppend": "from running",
	}
	write := regexp.MustCompile(`\.(UpdateStageState|RetryStageState|ParkScopeCompleteness)\(`)
	function := regexp.MustCompile(`^func (?:\([^)]*\) )?(\w+)`)
	update := regexp.MustCompile(`(?i)\bupdate\s+(only\s+)?stages\b`)
	seen, sqlFiles := map[string]bool{}, []string{}
	root := filepath.Join(gateRepoRoot(t), "backend")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") || (!strings.HasSuffix(path, ".go") && filepath.Base(path) != "queries.sql") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		var current string
		var code strings.Builder
		for line := range strings.Lines(string(src)) {
			if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "--") {
				continue
			}
			code.WriteString(line)
			if m := function.FindStringSubmatch(line); m != nil {
				current = m[1]
			} else if write.MatchString(line) {
				seen[current] = true
				if callers[current] == "" {
					t.Errorf("%s: %s writes a stage's state; check refuseStartBehindPlan or name the reason here", rel, current)
				}
			}
		}
		if update.MatchString(code.String()) {
			sqlFiles = append(sqlFiles, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != len(callers) {
		t.Errorf("found the writers %v, want %d", seen, len(callers))
	}
	slices.Sort(sqlFiles)
	if want := []string{"internal/run/db/queries.sql.go", "internal/run/queries.sql"}; !slices.Equal(sqlFiles, want) {
		t.Errorf("stages are updated in %v, want only %v", sqlFiles, want)
	}
	queries, err := os.ReadFile(filepath.Join(root, "internal/run/queries.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(regexp.MustCompile(`(?m)^UPDATE stages\n\s+SET state\b`).FindAll(queries, -1)); n != 3 {
		t.Errorf("%d queries set a stage's state, want the 3 above", n)
	}
}

// A plan stage that never was dispatched has no attempt anchor. A revision that
// read it then does not reopen the attempt that has one.
func TestPlanHold_RevisionReadBeforeTheFirstDispatch(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool).(*postgresRepo)
	plan, _ := planHoldRun(t, pool, StageStateAwaitingApproval, StageTypeImplement, StageStatePending)
	set := func(q string) {
		if _, err := pool.Exec(t.Context(), q, plan); err != nil {
			t.Fatal(err)
		}
	}
	st, err := repo.GetStage(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	p := audit.ChainAppendParams{RunID: st.RunID, StageID: &plan, Timestamp: time.Now().UTC(), Category: "plan_revised", Payload: []byte(`{}`)}
	set("UPDATE stages SET dispatched_at = now() WHERE id = $1")
	var newer StageAttemptChangedError
	if _, err := repo.RevisePlanStageAndAppend(t.Context(), plan, "", p); !errors.As(err, &newer) {
		t.Errorf("a newer attempt: %v, want StageAttemptChangedError", err)
	}
	if st, err = repo.GetStage(t.Context(), plan); err != nil || st.State != StageStateAwaitingApproval {
		t.Errorf("stage = %v, %v; want it at its gate", st, err)
	}
	set("UPDATE stages SET dispatched_at = NULL WHERE id = $1")
	if _, err := repo.RevisePlanStageAndAppend(t.Context(), plan, "", p); err != nil {
		t.Errorf("the same attempt: %v", err)
	}
}

// An audit append holds the run and then needs the stage; the revision takes
// them in the other order. Neither may fail.
func TestPlanHold_RevisionDuringAnAppend(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool).(*postgresRepo)
	plan, _ := planHoldRun(t, pool, StageStateAwaitingApproval, StageTypeImplement, StageStatePending)
	st, err := repo.GetStage(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	entry := func(category string) audit.ChainAppendParams {
		return audit.ChainAppendParams{RunID: st.RunID, StageID: &plan, Timestamp: time.Now().UTC(), Category: category, Payload: []byte(`{}`)}
	}
	revised := make(chan error, 1)
	err = pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := rundb.New(tx).LockRunForUpdate(t.Context(), st.RunID); err != nil {
			return err
		}
		go func() {
			_, err := repo.RevisePlanStageAndAppend(t.Context(), plan, "", entry("plan_revised"))
			revised <- err
		}()
		for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
			if len(revised) > 0 {
				return errors.New("the revision ended before it waited for the run")
			}
			if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
				return err
			}
		}
		_, err := audit.AppendChainedTx(t.Context(), tx, entry("approval_submitted"))
		return err
	})
	if err != nil {
		t.Fatalf("the append: %v", err)
	}
	if err := <-revised; err != nil {
		t.Errorf("the revision: %v", err)
	}
}
