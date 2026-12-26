package run_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/pricing"
)

func TestOperatorUsageStoreReplayPreservesOriginalEstimate(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	original := makeRun(t, repo)
	sibling := makeRun(t, repo)
	ctx := t.Context()
	store := repo.(run.OperatorUsageStore)
	usage := run.OperatorUsage{TurnID: "tool/session/1", Model: "gpt-6.2-sol", InputTokens: 500, CacheReadInputTokens: 120, CacheWriteInputTokens: 60, OutputTokens: 40}
	if err := store.RecordOperatorUsage(ctx, original, "first", usage); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOperatorUsage(ctx, original, "retry", usage); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOperatorUsage(ctx, sibling, "retry", usage); !errors.Is(err, run.ErrUsageConflict) {
		t.Fatalf("reattribution: %v", err)
	}

	var reporter, asOf string
	if err := pool.QueryRow(ctx, `SELECT reported_by, pricing_as_of FROM operator_model_usage WHERE run_id=$1`, original.ID).Scan(&reporter, &asOf); err != nil {
		t.Fatal(err)
	}
	if reporter != "first" || asOf != pricing.AsOf {
		t.Fatalf("stored provenance %q, price snapshot %q", reporter, asOf)
	}
	unknown := run.OperatorUsage{TurnID: "tool/session/2", Model: "unpriced-example", InputTokens: 10}
	if err := store.RecordOperatorUsage(ctx, sibling, "first", unknown); err != nil {
		t.Fatal(err)
	}
	summary, err := store.SumOperatorUsage(ctx, []uuid.UUID{original.ID, sibling.ID})
	if err != nil {
		t.Fatal(err)
	}
	want, known := pricing.CostWithCache(usage.Model, 500, 120, 60, 40)
	if !known || summary.Turns != 2 || summary.UnpricedTurns != 1 || summary.EstimatedUSD == nil || *summary.EstimatedUSD != want {
		t.Fatalf("summary %+v, want two turns with one priced at %g", summary, want)
	}
	onlyUnknown, err := store.SumOperatorUsage(ctx, []uuid.UUID{sibling.ID})
	if err != nil || onlyUnknown.EstimatedUSD != nil || onlyUnknown.Turns != 1 {
		t.Fatalf("unpriced report %+v, %v", onlyUnknown, err)
	}
}
