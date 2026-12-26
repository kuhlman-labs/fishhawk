package scopeamendment_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

func TestPendingForRuns(t *testing.T) {
	t.Parallel()
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	runs := run.NewPostgresRepository(pool)
	reader := scopeamendment.NewPostgresRepository(pool).(scopeamendment.PendingForRunsReader)
	add := func() (uuid.UUID, uuid.UUID) {
		r, err := runs.CreateRun(ctx, run.CreateRunParams{Repo: "acme/app", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI})
		if err != nil {
			t.Fatal(err)
		}
		st, err := runs.CreateStage(ctx, run.CreateStageParams{RunID: r.ID, Sequence: 1, Type: run.StageTypeImplement,
			ExecutorKind: run.ExecutorAgent, ExecutorRef: "x"})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID, st.ID
	}
	file := func(runID, stageID uuid.UUID, status, age string) {
		if _, err := pool.Exec(ctx, `INSERT INTO scope_amendments (id, run_id, stage_id, paths, reason, status, requested_at)
VALUES ($1,$2,$3,'[]','r',$4,now()-$5::interval)`, uuid.New(), runID, stageID, status, age); err != nil {
			t.Fatal(err)
		}
	}
	a, aStage := add()
	b, bStage := add()
	other, otherStage := add()
	file(b, bStage, "pending", "1 hour")
	file(a, aStage, "pending", "2 hours")
	file(a, aStage, "denied", "3 hours")
	file(other, otherStage, "pending", "4 hours")

	got, err := reader.PendingForRuns(ctx, []uuid.UUID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].RunID != a || got[0].StageID != aStage || got[1].RunID != b || got[1].RequestedAt.Before(got[0].RequestedAt) {
		t.Errorf("pending = %+v, want run a then run b", got)
	}
	pool.Close()
	if got, err := reader.PendingForRuns(ctx, nil); err != nil || got != nil {
		t.Errorf("no runs: %v, %v, want nothing read", got, err)
	}
	if _, err := reader.PendingForRuns(ctx, []uuid.UUID{a}); err == nil {
		t.Error("a failed read returned no error")
	}
}
