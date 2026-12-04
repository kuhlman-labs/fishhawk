package server

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// campaign_drop_dependencies_pg_test.go is the END-TO-END proof of the
// campaign edge-drop verb (E86.95 / #4512) over the REAL Postgres campaign
// repository: the append handler persists an admitted external blocker, the
// drop handler releases it through DropCampaignItemDependencies (row locks,
// re-validation, the recorded campaign_item_dropped_dependencies row, the
// strict audit recorder), and a later status refresh — with the tracker still
// reporting the edge — reads the recorded drop through ListDroppedDependencies
// and never re-adds it. Each boundary (request payload, domain classifier,
// Postgres persistence, rollup render) is crossed with real code.

// dropPGItem re-reads one item by issue ref from the committed state.
func dropPGItem(t *testing.T, repo campaign.Repository, campaignID uuid.UUID, ref string) *campaign.Item {
	t.Helper()
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	for _, it := range items {
		if it.IssueRef == ref {
			return it
		}
	}
	t.Fatalf("no item %s in campaign %s", ref, campaignID)
	return nil
}

type dropPGRow struct{ Ref, Shape string }

// dropPGRows reads the committed recorded drops of one item.
func dropPGRows(t *testing.T, pool *pgxpool.Pool, itemID uuid.UUID) []dropPGRow {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT ref, shape FROM campaign_item_dropped_dependencies WHERE item_id = $1 ORDER BY ref`, itemID)
	if err != nil {
		t.Fatalf("read dropped rows: %v", err)
	}
	defer rows.Close()
	var out []dropPGRow
	for rows.Next() {
		var r dropPGRow
		if err := rows.Scan(&r.Ref, &r.Shape); err != nil {
			t.Fatalf("scan dropped row: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read dropped rows: %v", err)
	}
	return out
}

// TestDropCampaignDependencies_EndToEnd_PG: append with
// allow_external_blockers persists issue:10 -> issue:999 and the status rollup
// holds issue:10 blocked; the drop answers 200 eligible and commits the
// depends_on rewrite plus one recorded external row; a status refresh past the
// 30 s interval, with the tracker still reporting the edge, reads the tracker
// again, commits nothing, and serves issue:10 Eligible with depends_on still
// lacking the ref.
func TestDropCampaignDependencies_EndToEnd_PG(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)
	h := newRefreshHarness(t, Config{})
	h.s.cfg.CampaignRepo = repo
	ctx := context.Background()

	c, err := repo.CreateCampaign(ctx, campaign.CreateCampaignParams{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:1", PausePolicy: campaign.PausePolicyPauseCampaign,
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	if _, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:5"}); err != nil {
		t.Fatalf("create item: %v", err)
	}

	// The real append handler persists the admitted external blocker.
	h.res.deps[10] = []int{999}
	if w := postAppend(t, h.s, c.ID.String(), `{"items":["issue:10"],"allow_external_blockers":true}`, testOperatorIdentity()); w.Code != http.StatusCreated {
		t.Fatalf("append = %d %s, want 201", w.Code, w.Body.String())
	}
	item := dropPGItem(t, repo, c.ID, "issue:10")
	if !reflect.DeepEqual(item.DependsOn, []string{"issue:999"}) {
		t.Fatalf("appended depends_on = %v, want [issue:999]", item.DependsOn)
	}
	if st := mustStatus(t, h.s, c.ID); !containsRef(st.Rollup.Blocked, "issue:10") {
		t.Fatalf("status before drop: blocked = %v, want issue:10 held", st.Rollup.Blocked)
	}

	// The real drop handler over the real repository.
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
	if w.Code != http.StatusOK {
		t.Fatalf("drop = %d %s, want 200", w.Code, w.Body.String())
	}
	b := decodeDrop(t, w)
	if b.Eligibility != "eligible" || len(b.RemainingBlockers) != 0 || len(b.Item.DependsOn) != 0 {
		t.Errorf("drop response = %+v, want eligible with no blockers", b)
	}
	if len(b.Dropped) != 1 || b.Dropped[0].Ref != "issue:999" || b.Dropped[0].Shape != campaign.DropShapeExternal {
		t.Errorf("dropped = %+v, want issue:999 external", b.Dropped)
	}
	if got := dropPGItem(t, repo, c.ID, "issue:10").DependsOn; len(got) != 0 {
		t.Errorf("committed depends_on = %v, want empty", got)
	}
	if got := dropPGRows(t, pool, item.ID); !reflect.DeepEqual(got, []dropPGRow{{"issue:999", campaign.DropShapeExternal}}) {
		t.Errorf("recorded drops = %v, want one issue:999 external row", got)
	}
	if n := h.aud.count(categoryCampaignDependenciesDropped); n != 1 {
		t.Errorf("campaign_dependencies_dropped rows = %d, want 1", n)
	}

	// A refresh past the interval re-reads the tracker (still reporting the
	// edge) and never re-adds the recorded drop.
	refreshedBefore, callsBefore := h.aud.count(categoryCampaignDependenciesRefreshed), h.res.callCount()
	h.clk.advance(31 * time.Second)
	st := mustStatus(t, h.s, c.ID)
	if st.DependencyRefresh == nil || !st.DependencyRefresh.Performed || !st.DependencyRefresh.Committed || len(st.DependencyRefresh.Added) != 0 {
		t.Errorf("dependency_refresh = %+v, want a performed, committed refresh that added nothing", st.DependencyRefresh)
	}
	if h.res.callCount() <= callsBefore {
		t.Errorf("tracker reads %d -> %d, want the refresh to re-read the tracker", callsBefore, h.res.callCount())
	}
	if !containsRef(st.Rollup.Eligible, "issue:10") {
		t.Errorf("status after drop: eligible = %v, want issue:10", st.Rollup.Eligible)
	}
	if got := dropPGItem(t, repo, c.ID, "issue:10").DependsOn; len(got) != 0 {
		t.Errorf("depends_on after refresh = %v, want the dropped ref never re-added", got)
	}
	if n := h.aud.count(categoryCampaignDependenciesRefreshed); n != refreshedBefore {
		t.Errorf("campaign_dependencies_refreshed rows %d -> %d, want no new row", refreshedBefore, n)
	}
}
