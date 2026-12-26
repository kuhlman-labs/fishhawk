package audit

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// NewestForRunsReader is the OPTIONAL batch read behind GET /v0/work (E40.22 /
// #6522): the newest entry of each category on each run's chain, in one query
// whatever the number of runs. Kept off Repository like the other
// capabilities, so the full-interface fakes need no stub.
type NewestForRunsReader interface {
	NewestForRuns(ctx context.Context, runIDs []uuid.UUID, categories []string) ([]*Entry, error)
}

var _ NewestForRunsReader = (*postgresRepo)(nil)

// NewestForRuns returns at most one entry per (run, category), the one with
// the highest sequence. Only RunID, Category, Sequence, Timestamp and Payload
// are set. An empty argument reads nothing.
func (r *postgresRepo) NewestForRuns(ctx context.Context, runIDs []uuid.UUID, categories []string) ([]*Entry, error) {
	if len(runIDs) == 0 || len(categories) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT ON (run_id, category) run_id, category, sequence, ts, payload
  FROM audit_entries
 WHERE run_id = ANY($1) AND category = ANY($2)
 ORDER BY run_id, category, sequence DESC`, runIDs, categories)
	if err != nil {
		return nil, fmt.Errorf("newest audit entries for runs: %w", err)
	}
	defer rows.Close()
	var out []*Entry
	for rows.Next() {
		e := &Entry{}
		if err := rows.Scan(&e.RunID, &e.Category, &e.Sequence, &e.Timestamp, &e.Payload); err != nil {
			return nil, fmt.Errorf("scan newest audit entry: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("newest audit entries for runs: %w", err)
	}
	return out, nil
}
