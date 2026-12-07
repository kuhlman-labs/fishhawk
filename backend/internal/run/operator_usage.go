package run

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/cost"
)

// OperatorUsage describes one external model turn. InputTokens excludes both cache buckets.
type OperatorUsage struct {
	TurnID                string `json:"turn_id"`
	Model                 string `json:"model"`
	InputTokens           int32  `json:"input_tokens"`
	CacheReadInputTokens  int32  `json:"cache_read_input_tokens"`
	CacheWriteInputTokens int32  `json:"cache_write_input_tokens"`
	OutputTokens          int32  `json:"output_tokens"`
}

// OperatorUsageSummary counts external turns and sums the estimates with known prices.
type OperatorUsageSummary struct {
	Turns         int64    `json:"turns"`
	UnpricedTurns int64    `json:"unpriced_turns"`
	EstimatedUSD  *float64 `json:"estimated_usd"`
}

// OperatorUsageStore persists external usage separately from the runtime budget ledger.
type OperatorUsageStore interface {
	RecordOperatorUsage(context.Context, *Run, string, OperatorUsage) error
	SumOperatorUsage(context.Context, []uuid.UUID) (OperatorUsageSummary, error)
}

// ErrUsageConflict indicates that a previously reported turn has different attribution or counts.
var ErrUsageConflict = errors.New("turn already attributed with a different run or usage")

// The unique key arbitrates concurrent reports, including attempts to charge
// one turn to different PRs. Replays compare only the original usage, so a
// new pricing snapshot never changes the first report.
func (r *postgresRepo) RecordOperatorUsage(ctx context.Context, rn *Run, subject string, u OperatorUsage) error {
	scope := "account:" + rn.AccountID
	if rn.AccountID == "" {
		scope = "repo:" + rn.Repo
	}
	price := cost.FromManifestWithCache(u.Model, int(u.InputTokens), int(u.CacheReadInputTokens), int(u.CacheWriteInputTokens), int(u.OutputTokens))
	var usd *float64
	if price.KnownModel {
		usd = &price.USD
	}
	tag, err := r.pool.Exec(ctx, `INSERT INTO operator_model_usage
        (attribution_scope, turn_id, run_id, reported_by, usage, estimated_usd, pricing_as_of)
        VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (attribution_scope,turn_id) DO NOTHING`,
		scope, u.TurnID, rn.ID, subject, u, usd, price.PricingAsOf)
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	// A new statement sees the winner of a concurrent insert at READ COMMITTED.
	var matches bool
	err = r.pool.QueryRow(ctx, `SELECT run_id = $3 AND usage = $4::jsonb FROM operator_model_usage
        WHERE attribution_scope = $1 AND turn_id = $2`, scope, u.TurnID, rn.ID, u).Scan(&matches)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !matches) {
		return ErrUsageConflict
	}
	return err
}

func (r *postgresRepo) SumOperatorUsage(ctx context.Context, ids []uuid.UUID) (OperatorUsageSummary, error) {
	var s OperatorUsageSummary
	err := r.pool.QueryRow(ctx, `SELECT count(*), count(*) - count(estimated_usd), sum(estimated_usd)
        FROM operator_model_usage WHERE run_id = ANY($1::uuid[])`, ids).Scan(&s.Turns, &s.UnpricedTurns, &s.EstimatedUSD)
	return s, err
}

var _ OperatorUsageStore = (*postgresRepo)(nil)
