package scopeamendment

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// PendingForRun is one undecided amendment of a run.
type PendingForRun struct {
	RunID       uuid.UUID
	StageID     uuid.UUID
	RequestedAt time.Time
}

// PendingForRunsReader is the OPTIONAL batch read of undecided amendments
// (E40.22 / #6522): one query whatever the number of runs. Kept off
// Repository so the fakes need no stub.
type PendingForRunsReader interface {
	PendingForRuns(ctx context.Context, runIDs []uuid.UUID) ([]PendingForRun, error)
}

var _ PendingForRunsReader = (*postgresRepo)(nil)

// PendingForRuns returns every pending amendment of runIDs, oldest first.
func (r *postgresRepo) PendingForRuns(ctx context.Context, runIDs []uuid.UUID) ([]PendingForRun, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT run_id, stage_id, requested_at
  FROM scope_amendments
 WHERE run_id = ANY($1) AND status = 'pending'
 ORDER BY requested_at, id`, runIDs)
	if err != nil {
		return nil, fmt.Errorf("pending scope amendments for runs: %w", err)
	}
	defer rows.Close()
	var out []PendingForRun
	for rows.Next() {
		var p PendingForRun
		if err := rows.Scan(&p.RunID, &p.StageID, &p.RequestedAt); err != nil {
			return nil, fmt.Errorf("scan pending scope amendment: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pending scope amendments for runs: %w", err)
	}
	return out, nil
}
