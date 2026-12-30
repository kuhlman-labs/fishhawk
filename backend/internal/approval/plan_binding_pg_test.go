package approval_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

var finished = []string{"succeeded", "failed", "cancelled", "superseded"}

func storePlan(ctx context.Context, pool *pgxpool.Pool, stageID uuid.UUID, refuse []string) (*artifact.Artifact, error) {
	v := "standard_v1"
	return artifact.NewPostgresRepository(pool).Create(ctx, artifact.CreateParams{
		StageID: stageID, Kind: artifact.KindPlan, SchemaVersion: &v,
		Content: json.RawMessage(`{}`), ContentHash: uuid.NewString(), RefuseStageStates: refuse,
	})
}

func mustStorePlan(t *testing.T, pool *pgxpool.Pool, stageID uuid.UUID) uuid.UUID {
	t.Helper()
	a, err := storePlan(t.Context(), pool, stageID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func walkStage(t *testing.T, pool *pgxpool.Pool, stageID uuid.UUID, to ...run.StageState) {
	t.Helper()
	repo := run.NewPostgresRepository(pool)
	for _, st := range to {
		if _, err := repo.TransitionStage(t.Context(), stageID, st, nil); err != nil {
			t.Fatalf("to %s: %v", st, err)
		}
	}
}

// at is the stage as a decision that is being made now reads it.
func at(t *testing.T, pool *pgxpool.Pool, stageID uuid.UUID) approval.ObservedStage {
	t.Helper()
	st, err := run.NewPostgresRepository(pool).GetStage(t.Context(), stageID)
	if err != nil {
		t.Fatal(err)
	}
	return approval.ObservedStage{State: string(st.State), DispatchedAt: st.DispatchedAt}
}

func bound(stageID, planID uuid.UUID, who string, seen approval.ObservedStage) approval.SubmitParams {
	seen.PlanArtifactID = &planID
	return approval.SubmitParams{StageID: stageID, ApproverSubject: who, Decision: approval.DecisionApprove, Observed: &seen}
}

func votes(t *testing.T, repo approval.Repository, stageID uuid.UUID) int {
	t.Helper()
	rows, err := repo.ListForStage(t.Context(), stageID)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

func TestPostgres_Submit_BoundToPlan(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := approval.NewPostgresRepository(pool)
	_, stageID := seedRunAndStage(t, pool)
	older := mustStorePlan(t, pool, stageID)

	newest := mustStorePlan(t, pool, stageID)
	walkStage(t, pool, stageID, run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval)

	seen := at(t, pool, stageID)
	var changed *approval.PlanChangedError
	if _, err := repo.Submit(t.Context(), bound(stageID, older, "a", seen)); !errors.As(err, &changed) || changed.Newest != newest {
		t.Fatalf("older plan: err = %v, want PlanChangedError naming %s", err, newest)
	}
	if n := votes(t, repo, stageID); n != 0 {
		t.Fatalf("refused decisions left %d rows", n)
	}
	res, err := repo.Submit(t.Context(), bound(stageID, newest, "a", seen))
	if err != nil || !res.Inserted || res.Approval.PlanArtifactID == nil || *res.Approval.PlanArtifactID != newest {
		t.Fatalf("newest plan: %+v, %v", res, err)
	}
	// A repeat is a duplicate, whichever plan it names.
	res, err = repo.Submit(t.Context(), bound(stageID, older, "a", seen))
	if err != nil || res.Inserted || res.Approval.PlanArtifactID != nil {
		t.Fatalf("repeat: %+v, %v", res, err)
	}
}

// whileStageLocked starts first, which must block on the stage row this test
// holds, then lets the holder run and commit.
func whileStageLocked(t *testing.T, pool *pgxpool.Pool, stageID uuid.UUID, blocked func(context.Context), holder string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM stages WHERE id = $1 FOR UPDATE`, stageID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() { blocked(ctx) })
	for {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := tx.Exec(ctx, holder, args...); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
}

const insertPlan = `INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash, created_at)
	VALUES ($1, $2, 'plan', 'standard_v1', '{}', 'late', clock_timestamp())`

func TestPostgres_UploadAgainstTransitionAndApproval(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := approval.NewPostgresRepository(pool)
	atGate := []run.StageState{run.StageStateDispatched, run.StageStateRunning}

	t.Run("the stage finishes first, the upload is refused", func(t *testing.T) {
		_, stageID := seedRunAndStage(t, pool)
		mustStorePlan(t, pool, stageID)
		walkStage(t, pool, stageID, append(atGate, run.StageStateAwaitingApproval)...)
		var err error
		whileStageLocked(t, pool, stageID, func(ctx context.Context) {
			_, err = storePlan(ctx, pool, stageID, finished)
		}, `UPDATE stages SET state = 'succeeded' WHERE id = $1`, stageID)
		var settled *artifact.StageSettledError
		if !errors.As(err, &settled) || settled.State != "succeeded" {
			t.Fatalf("err = %v, want StageSettledError", err)
		}
	})
	t.Run("the upload commits first, the approval is refused", func(t *testing.T) {
		_, stageID := seedRunAndStage(t, pool)
		read := mustStorePlan(t, pool, stageID)
		walkStage(t, pool, stageID, append(atGate, run.StageStateAwaitingApproval)...)
		late := uuid.New()
		p := bound(stageID, read, "a", at(t, pool, stageID))
		var err error
		whileStageLocked(t, pool, stageID, func(ctx context.Context) {
			_, err = repo.Submit(ctx, p)
		}, insertPlan, late, stageID)
		var changed *approval.PlanChangedError
		if !errors.As(err, &changed) || changed.Newest != late {
			t.Fatalf("err = %v, want PlanChangedError naming %s", err, late)
		}
		if n := votes(t, repo, stageID); n != 0 {
			t.Fatalf("a refused approval left %d rows", n)
		}
	})
	t.Run("a revision commits first, no decision is recorded", func(t *testing.T) {
		for _, decision := range []approval.Decision{approval.DecisionApprove, approval.DecisionReject} {
			_, stageID := seedRunAndStage(t, pool)
			read := mustStorePlan(t, pool, stageID)
			walkStage(t, pool, stageID, append(atGate, run.StageStateAwaitingApproval)...)
			p := bound(stageID, read, "a", at(t, pool, stageID))
			if p.Decision = decision; decision == approval.DecisionReject {
				p.Observed.PlanArtifactID = nil // an old client's reject names no plan
			}
			var err error
			whileStageLocked(t, pool, stageID, func(ctx context.Context) {
				_, err = repo.Submit(ctx, p)
			}, `UPDATE stages SET state = 'pending' WHERE id = $1`, stageID)
			var moved *approval.StageMovedError
			if !errors.As(err, &moved) || votes(t, repo, stageID) != 0 {
				t.Fatalf("%s: err = %v, want StageMovedError and no row", decision, err)
			}
		}
	})
	// The next attempt waits at the gate again when the decision arrives: the
	// state is the same and only the dispatch time tells the two apart.
	t.Run("a decision made on the attempt before is not recorded", func(t *testing.T) {
		_, stageID := seedRunAndStage(t, pool)
		mustStorePlan(t, pool, stageID)
		walkStage(t, pool, stageID, append(atGate, run.StageStateAwaitingApproval)...)
		old := at(t, pool, stageID)
		walkStage(t, pool, stageID, append([]run.StageState{run.StageStatePending}, append(atGate, run.StageStateAwaitingApproval)...)...)
		next := mustStorePlan(t, pool, stageID)
		var moved *approval.StageMovedError
		if _, err := repo.Submit(t.Context(), bound(stageID, next, "a", old)); !errors.As(err, &moved) || votes(t, repo, stageID) != 0 {
			t.Fatalf("err = %v, want StageMovedError and no row", err)
		}
		if res, err := repo.Submit(t.Context(), bound(stageID, next, "a", at(t, pool, stageID))); err != nil || !res.Inserted {
			t.Fatalf("the same person decides again: %+v, %v", res, err)
		}
	})
	t.Run("a finished stage records another person's approval", func(t *testing.T) {
		_, stageID := seedRunAndStage(t, pool)
		read := mustStorePlan(t, pool, stageID)
		walkStage(t, pool, stageID, append(atGate, run.StageStateAwaitingApproval, run.StageStateSucceeded)...)
		if res, err := repo.Submit(t.Context(), bound(stageID, read, "b", at(t, pool, stageID))); err != nil || !res.Inserted {
			t.Fatalf("%+v, %v; want a row", res, err)
		}
	})
	// Neither transaction waits for the run row, so neither can take part in a
	// run -> stage cycle.
	t.Run("a held run lock blocks neither", func(t *testing.T) {
		runID, stageID := seedRunAndStage(t, pool)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		walkStage(t, pool, stageID, atGate...)
		if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE`, runID); err != nil {
			t.Fatal(err)
		}
		a, err := storePlan(ctx, pool, stageID, finished)
		if err != nil {
			t.Fatalf("upload under a held run lock: %v", err)
		}
		walkStage(t, pool, stageID, run.StageStateAwaitingApproval)
		if _, err := repo.Submit(ctx, bound(stageID, a.ID, "a", at(t, pool, stageID))); err != nil {
			t.Fatalf("approval under a held run lock: %v", err)
		}
	})
}

// An insert without a plan id holds the approver's unique-index entry and then
// needs the stage through its foreign key. A bound decision of the same person
// holds the stage and then needs that entry. Neither may wait for the other.
func TestPostgres_Submit_BoundAndUnboundDoNotDeadlock(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := approval.NewPostgresRepository(pool)
	for range 25 {
		_, stageID := seedRunAndStage(t, pool)
		id := mustStorePlan(t, pool, stageID)
		walkStage(t, pool, stageID, run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		p := bound(stageID, id, "a", at(t, pool, stageID))
		wg.Go(func() { _, errs[0] = repo.Submit(t.Context(), p) })
		wg.Go(func() {
			_, errs[1] = repo.Submit(t.Context(), approval.SubmitParams{StageID: stageID, ApproverSubject: "a", Decision: approval.DecisionReject})
		})
		wg.Wait()
		if err := errors.Join(errs...); err != nil || votes(t, repo, stageID) != 1 {
			t.Fatalf("err = %v, votes = %d, want one vote", err, votes(t, repo, stageID))
		}
	}
}

// The nil id means "this stage holds no plan".
func TestPostgres_Submit_NilPlan(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := approval.NewPostgresRepository(pool)
	_, stageID := seedRunAndStage(t, pool)
	walkStage(t, pool, stageID, run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval)
	res, err := repo.Submit(t.Context(), bound(stageID, uuid.Nil, "a", at(t, pool, stageID)))
	if err != nil || !res.Inserted || res.Approval.PlanArtifactID != nil {
		t.Fatalf("no plan: %+v, %v", res, err)
	}
	mustStorePlan(t, pool, stageID)
	var changed *approval.PlanChangedError
	if _, err := repo.Submit(t.Context(), bound(stageID, uuid.Nil, "b", at(t, pool, stageID))); !errors.As(err, &changed) {
		t.Fatalf("a plan was stored: err = %v, want PlanChangedError", err)
	}
}
