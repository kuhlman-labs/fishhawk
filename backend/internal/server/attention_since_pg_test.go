package server

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// attnPGNow reads the database clock, the only clock `since` is compared to
// in this file (docs/agents/testing.md: one clock domain per comparison).
func attnPGNow(t *testing.T, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var now time.Time
	if err := pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatalf("read database clock: %v", err)
	}
	return now
}

// attnPGSince returns the one listed item's raw `since`, "" when absent.
func attnPGSince(t *testing.T, s *Server, stageID uuid.UUID) string {
	t.Helper()
	for _, it := range attnRawItems(t, getAttention(t, s, attnReader(""), "")) {
		if it["stage_id"] == stageID.String() {
			since, _ := it["since"].(string)
			return since
		}
	}
	t.Fatalf("no item for stage %s", stageID)
	return ""
}

// TestAttention_Since_IsWhenThePlanStartedWaiting (#6519) drives the REAL run
// repository and handler: a plan stage that ran for 20 minutes and has waited
// 5 reads `since` 5 minutes ago, a runner heartbeat on the parked stage does
// not move it, and a revised plan's second wait replaces it.
func TestAttention_Since_IsWhenThePlanStartedWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runs := run.NewPostgresRepository(pool)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: runs})

	ru, err := runs.CreateRun(ctx, run.CreateRunParams{
		Repo: "acme/app", WorkflowID: "feature_change", WorkflowSHA: "sha", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	st, err := runs.CreateStage(ctx, run.CreateStageParams{
		RunID: ru.ID, Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", RequiresApproval: true,
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	to := func(states ...run.StageState) {
		t.Helper()
		for _, next := range states {
			if _, err := runs.TransitionStage(ctx, st.ID, next, nil); err != nil {
				t.Fatalf("stage -> %s: %v", next, err)
			}
		}
	}
	to(run.StageStateDispatched, run.StageStateRunning)
	if _, err := pool.Exec(ctx, `UPDATE stages SET started_at = now() - interval '25 minutes' WHERE id = $1`, st.ID); err != nil {
		t.Fatalf("backdate start: %v", err)
	}
	before := attnPGNow(t, pool)
	to(run.StageStateAwaitingApproval)
	after := attnPGNow(t, pool)

	since := attnPGSince(t, s, st.ID)
	parked, err := time.Parse(time.RFC3339Nano, since)
	if err != nil || parked.Before(before) || parked.After(after) {
		t.Fatalf("since = %q (%v), want the park between %s and %s (the plan STARTED 25 minutes ago)", since, err, before, after)
	}

	// The heartbeat is accepted on a parked stage and bumps updated_at, so it
	// is what disqualifies updated_at as the source.
	if applied, err := runs.(run.StageProgressStore).RecordStageProgress(ctx, st.ID, run.StageProgress{LastEvent: "assistant"}); err != nil || !applied {
		t.Fatalf("heartbeat applied = %v err = %v, want it recorded on the parked stage", applied, err)
	}
	if got := attnPGSince(t, s, st.ID); got != since {
		t.Errorf("since moved from %s to %s on a heartbeat", since, got)
	}

	// Reject-and-revise: the second wait is a new one.
	if _, err := pool.Exec(ctx, `UPDATE stages SET state = 'pending' WHERE id = $1`, st.ID); err != nil {
		t.Fatalf("re-open the plan: %v", err)
	}
	to(run.StageStateDispatched, run.StageStateRunning)
	before = attnPGNow(t, pool)
	to(run.StageStateAwaitingApproval)
	again, err := time.Parse(time.RFC3339Nano, attnPGSince(t, s, st.ID))
	if err != nil || again.Before(before) {
		t.Errorf("since after the revised plan = %s (%v), want the latest wait, at or after %s", again, err, before)
	}
}
