package campaign

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// RunCampaign names the campaign a run is linked to, with the two fields a
// caller needs to decide whether the reader may see it.
type RunCampaign struct {
	CampaignID uuid.UUID
	Repo       string
	AccountID  string
}

// RunCampaignsReader is the OPTIONAL batch form of ListCampaignItemsForRun
// (E40.22 / #6522): one query whatever the number of runs. Kept off
// Repository so the fakes need no stub.
type RunCampaignsReader interface {
	CampaignsForRuns(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID]RunCampaign, error)
}

var _ RunCampaignsReader = (*postgresRepo)(nil)

// CampaignsForRuns maps each run that an item links DIRECTLY to its campaign;
// a run linked from several takes the newest item's. Unlinked runs are absent.
func (r *postgresRepo) CampaignsForRuns(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID]RunCampaign, error) {
	out := make(map[uuid.UUID]RunCampaign, len(runIDs))
	if len(runIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT ON (i.run_id) i.run_id, c.id, c.repo, COALESCE(c.account_id::text, '')
  FROM campaign_items i
  JOIN campaigns c ON c.id = i.campaign_id
 WHERE i.run_id = ANY($1)
 ORDER BY i.run_id, i.created_at DESC, i.id DESC`, runIDs)
	if err != nil {
		return nil, fmt.Errorf("campaigns for runs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var runID uuid.UUID
		var rc RunCampaign
		if err := rows.Scan(&runID, &rc.CampaignID, &rc.Repo, &rc.AccountID); err != nil {
			return nil, fmt.Errorf("scan campaign for run: %w", err)
		}
		out[runID] = rc
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("campaigns for runs: %w", err)
	}
	return out, nil
}
