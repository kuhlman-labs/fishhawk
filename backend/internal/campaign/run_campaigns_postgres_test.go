package campaign_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func TestCampaignsForRuns(t *testing.T) {
	t.Parallel()
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	reader := campaign.NewPostgresRepository(pool).(campaign.RunCampaignsReader)
	acct := seedScopeAccounts(t, pool, 1)[0]
	var runs [2]uuid.UUID
	for i := range runs {
		r, err := run.NewPostgresRepository(pool).CreateRun(ctx, run.CreateRunParams{
			Repo: "acme/app", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI})
		if err != nil {
			t.Fatal(err)
		}
		runs[i] = r.ID
	}
	link := func(account *uuid.UUID, age string) uuid.UUID {
		id := uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref, account_id) VALUES ($1,'acme/app','issue:1',$2)`, id, account); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO campaign_items (id, campaign_id, issue_ref, run_id, created_at) VALUES ($1,$2,'issue:2',$3,now()-$4::interval)`,
			uuid.New(), id, runs[0], age); err != nil {
			t.Fatal(err)
		}
		return id
	}
	newest := link(&acct, "1 hour")
	link(nil, "2 hours")

	got, err := reader.CampaignsForRuns(ctx, runs[:])
	if err != nil {
		t.Fatal(err)
	}
	want := campaign.RunCampaign{CampaignID: newest, Repo: "acme/app", AccountID: acct.String()}
	if len(got) != 1 || got[runs[0]] != want {
		t.Errorf("campaigns = %+v, want only the first run, linked to the newest item's %+v", got, want)
	}
	pool.Close()
	if got, err := reader.CampaignsForRuns(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("no runs: %v, %v, want nothing read", got, err)
	}
	if _, err := reader.CampaignsForRuns(ctx, runs[:]); err == nil {
		t.Error("a failed read returned no error")
	}
}
