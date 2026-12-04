package campaign_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// dropNow is microsecond-precision so a TIMESTAMPTZ round-trip compares Equal.
var dropNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func dropParams(c, item uuid.UUID, refs ...string) campaign.DropCampaignItemDependenciesParams {
	return campaign.DropCampaignItemDependenciesParams{
		CampaignID: c, ItemID: item, Refs: refs, DroppedAt: dropNow, Record: noopDropRecord,
	}
}

func setItemState(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, st campaign.ItemState) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE campaign_items SET state = $2 WHERE id = $1`, id, string(st)); err != nil {
		t.Fatalf("set item %s state %s: %v", id, st, err)
	}
}

// readDependsOn re-reads one item's committed depends_on.
func readDependsOn(t *testing.T, repo campaign.Repository, id uuid.UUID) []string {
	t.Helper()
	it, err := repo.GetCampaignItem(context.Background(), id)
	if err != nil {
		t.Fatalf("get item: %v", err)
	}
	return it.DependsOn
}

type droppedRow struct {
	Ref, Shape string
	DroppedAt  time.Time
}

// readDroppedRows reads the committed campaign_item_dropped_dependencies rows
// of one campaign, ordered by ref.
func readDroppedRows(t *testing.T, pool *pgxpool.Pool, campaignID uuid.UUID) []droppedRow {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT ref, shape, dropped_at FROM campaign_item_dropped_dependencies WHERE campaign_id = $1 ORDER BY ref`, campaignID)
	if err != nil {
		t.Fatalf("read dropped rows: %v", err)
	}
	defer rows.Close()
	var out []droppedRow
	for rows.Next() {
		var r droppedRow
		if err := rows.Scan(&r.Ref, &r.Shape, &r.DroppedAt); err != nil {
			t.Fatalf("scan dropped row: %v", err)
		}
		r.DroppedAt = r.DroppedAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read dropped rows: %v", err)
	}
	return out
}

func TestDropCampaignItemDependencies_PG_ExternalAndCancelledMember(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:900", "issue:11", "issue:12"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:11"},
		campaign.CreateCampaignItemParams{IssueRef: "issue:12"},
	)
	a := items["issue:10"]
	setItemState(t, pool, a.ID, campaign.ItemStateBlocked)
	setItemState(t, pool, items["issue:11"].ID, campaign.ItemStateCancelled)
	var recorded *campaign.DropOutcome
	p := dropParams(c.ID, a.ID, "issue:900", "issue:11")
	p.Record = func(_ context.Context, o campaign.DropOutcome) error { recorded = &o; return nil }
	out, err := repo.DropCampaignItemDependencies(context.Background(), p)
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	wantDropped := []campaign.DroppedDependency{
		{Ref: "issue:900", Shape: campaign.DropShapeExternal},
		{Ref: "issue:11", Shape: campaign.DropShapeCancelledMember, TargetState: campaign.ItemStateCancelled},
	}
	if !reflect.DeepEqual(out.Dropped, wantDropped) {
		t.Errorf("dropped = %+v, want %+v", out.Dropped, wantDropped)
	}
	if recorded == nil || !reflect.DeepEqual(recorded.Dropped, wantDropped) {
		t.Errorf("Record saw %+v, want the outcome", recorded)
	}
	if want := []string{"issue:900", "issue:11", "issue:12"}; !reflect.DeepEqual(out.DependsOnBefore, want) {
		t.Errorf("depends_on_before = %v, want %v", out.DependsOnBefore, want)
	}
	if want := []string{"issue:12"}; !reflect.DeepEqual(out.Item.DependsOn, want) {
		t.Errorf("outcome item depends_on = %v, want %v", out.Item.DependsOn, want)
	}
	if out.Campaign == nil || out.Campaign.ID != c.ID {
		t.Errorf("outcome campaign = %+v, want %s", out.Campaign, c.ID)
	}
	if got, want := readDependsOn(t, repo, a.ID), []string{"issue:12"}; !reflect.DeepEqual(got, want) {
		t.Errorf("committed depends_on = %v, want %v", got, want)
	}
	wantRows := []droppedRow{
		{Ref: "issue:11", Shape: campaign.DropShapeCancelledMember, DroppedAt: dropNow},
		{Ref: "issue:900", Shape: campaign.DropShapeExternal, DroppedAt: dropNow},
	}
	if got := readDroppedRows(t, pool, c.ID); !reflect.DeepEqual(got, wantRows) {
		t.Errorf("dropped rows = %+v, want %+v", got, wantRows)
	}
	// The item's state is untouched: blocked is derived from depends_on.
	if got := readItems(t, repo, c.ID)["issue:10"].State; got != campaign.ItemStateBlocked {
		t.Errorf("item state = %s, want blocked (no state write)", got)
	}
}

func TestDropCampaignItemDependencies_PG_FailedMemberRecordsCancelledMemberShape(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:11"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:11"},
	)
	setItemState(t, pool, items["issue:11"].ID, campaign.ItemStateFailed)
	out, err := repo.DropCampaignItemDependencies(context.Background(), dropParams(c.ID, items["issue:10"].ID, "issue:11"))
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	want := []campaign.DroppedDependency{{Ref: "issue:11", Shape: campaign.DropShapeCancelledMember, TargetState: campaign.ItemStateFailed}}
	if !reflect.DeepEqual(out.Dropped, want) {
		t.Errorf("dropped = %+v, want %+v", out.Dropped, want)
	}
	if got := readDroppedRows(t, pool, c.ID); len(got) != 1 || got[0].Shape != campaign.DropShapeCancelledMember {
		t.Errorf("dropped rows = %+v, want one cancelled_member row", got)
	}
}

// TestDropCampaignItemDependencies_PG_RecordErrorRollsBack reads the
// COMMITTED state after a failed Record: the depends_on rewrite and the
// dropped row were both written before Record and must both be rolled back.
func TestDropCampaignItemDependencies_PG_RecordErrorRollsBack(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:900"}},
	)
	boom := errors.New("audit down")
	p := dropParams(c.ID, items["issue:10"].ID, "issue:900")
	p.Record = func(context.Context, campaign.DropOutcome) error { return boom }
	out, err := repo.DropCampaignItemDependencies(context.Background(), p)
	if out != nil || !errors.Is(err, campaign.ErrDropUnrecorded) || !errors.Is(err, boom) {
		t.Fatalf("drop = %+v, %v; want nil, ErrDropUnrecorded wrapping the callback error", out, err)
	}
	if got, want := readDependsOn(t, repo, items["issue:10"].ID), []string{"issue:900"}; !reflect.DeepEqual(got, want) {
		t.Errorf("committed depends_on = %v, want %v (rolled back)", got, want)
	}
	if got := readDroppedRows(t, pool, c.ID); len(got) != 0 {
		t.Errorf("dropped rows = %+v, want none (rolled back)", got)
	}
}

// TestDropCampaignItemDependencies_PG_StartedUnderLockRefused pins that the
// adapter re-validates the item FROM ITS LOCKED ROW: a running item, and a
// pending item already linked to a run, are refused with nothing written.
func TestDropCampaignItemDependencies_PG_StartedUnderLockRefused(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:900"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:11", DependsOn: []string{"issue:900"}},
	)
	ctx := context.Background()
	setItemState(t, pool, items["issue:10"].ID, campaign.ItemStateRunning)
	r, err := run.NewPostgresRepository(pool).CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := repo.SetCampaignItemRun(ctx, items["issue:11"].ID, &r.ID); err != nil {
		t.Fatalf("link run: %v", err)
	}
	for ref, wantLinked := range map[string]bool{"issue:10": false, "issue:11": true} {
		_, err := repo.DropCampaignItemDependencies(ctx, dropParams(c.ID, items[ref].ID, "issue:900"))
		var nd *campaign.ItemNotDroppableError
		if !errors.As(err, &nd) || nd.Linked != wantLinked {
			t.Errorf("%s: err = %v, want *ItemNotDroppableError (linked %t)", ref, err, wantLinked)
		}
		if got := readDependsOn(t, repo, items[ref].ID); !reflect.DeepEqual(got, []string{"issue:900"}) {
			t.Errorf("%s: depends_on = %v, want unchanged", ref, got)
		}
	}
	if got := readDroppedRows(t, pool, c.ID); len(got) != 0 {
		t.Errorf("dropped rows = %+v, want none", got)
	}
}

func TestDropCampaignItemDependencies_PG_UnsafeTargetRefused(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:900", "issue:11"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:11"},
	)
	_, err := repo.DropCampaignItemDependencies(context.Background(), dropParams(c.ID, items["issue:10"].ID, "issue:900", "issue:11"))
	var ue *campaign.UnsafeDependencyDropError
	if !errors.As(err, &ue) || len(ue.Targets) != 1 || ue.Targets[0].Ref != "issue:11" || ue.Targets[0].State != campaign.ItemStatePending {
		t.Fatalf("err = %v, want *UnsafeDependencyDropError naming issue:11 pending", err)
	}
	if got, want := readDependsOn(t, repo, items["issue:10"].ID), []string{"issue:900", "issue:11"}; !reflect.DeepEqual(got, want) {
		t.Errorf("depends_on = %v, want %v (all or nothing)", got, want)
	}
	if got := readDroppedRows(t, pool, c.ID); len(got) != 0 {
		t.Errorf("dropped rows = %+v, want none", got)
	}
}

// TestDropCampaignItemDependencies_PG_UnknownItemRefused covers a missing item
// and an item of ANOTHER campaign, plus the ref-level refusals the adapter
// re-runs under the lock (not held, malformed, empty, duplicate).
func TestDropCampaignItemDependencies_PG_UnknownItemRefused(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:900"}},
	)
	ctx := context.Background()
	other := makeCampaign(t, repo)
	foreign, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: other.ID, IssueRef: "issue:50", DependsOn: []string{"issue:900"}})
	if err != nil {
		t.Fatalf("seed foreign item: %v", err)
	}
	a := items["issue:10"].ID
	for name, tc := range map[string]struct {
		p    campaign.DropCampaignItemDependenciesParams
		want error
	}{
		"missing item":   {dropParams(c.ID, uuid.New(), "issue:900"), campaign.ErrCampaignItemNotFound},
		"other campaign": {dropParams(c.ID, foreign.ID, "issue:900"), campaign.ErrCampaignItemNotFound},
		"ref not held":   {dropParams(c.ID, a, "issue:901"), campaign.ErrDependencyNotHeld},
		"malformed ref":  {dropParams(c.ID, a, "#900"), campaign.ErrInvalidDependencyRef},
		"no refs":        {dropParams(c.ID, a), campaign.ErrDropInvalid},
		"duplicate ref":  {dropParams(c.ID, a, "issue:900", "issue:900"), campaign.ErrDropInvalid},
		"nil record": {func() campaign.DropCampaignItemDependenciesParams {
			p := dropParams(c.ID, a, "issue:900")
			p.Record = nil
			return p
		}(), campaign.ErrDropInvalid},
		"zero dropped_at": {func() campaign.DropCampaignItemDependenciesParams {
			p := dropParams(c.ID, a, "issue:900")
			p.DroppedAt = time.Time{}
			return p
		}(), campaign.ErrDropInvalid},
		"missing campaign":   {dropParams(uuid.New(), a, "issue:900"), campaign.ErrCampaignNotFound},
		"missing everything": {dropParams(uuid.New(), uuid.New(), "issue:900"), campaign.ErrCampaignNotFound},
	} {
		if out, err := repo.DropCampaignItemDependencies(ctx, tc.p); out != nil || !errors.Is(err, tc.want) {
			t.Errorf("%s: drop = %+v, %v; want nil, %v", name, out, err, tc.want)
		}
	}
	if got := readDependsOn(t, repo, a); !reflect.DeepEqual(got, []string{"issue:900"}) {
		t.Errorf("depends_on = %v, want unchanged", got)
	}
	if got := readDependsOn(t, repo, foreign.ID); !reflect.DeepEqual(got, []string{"issue:900"}) {
		t.Errorf("foreign depends_on = %v, want unchanged", got)
	}
	if got := readDroppedRows(t, pool, c.ID); len(got) != 0 {
		t.Errorf("dropped rows = %+v, want none", got)
	}
}

func TestDropCampaignItemDependencies_PG_TerminalCampaignRefused(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:900"}},
	)
	if _, err := pool.Exec(context.Background(), `UPDATE campaigns SET state = 'cancelled' WHERE id = $1`, c.ID); err != nil {
		t.Fatalf("cancel campaign: %v", err)
	}
	_, err := repo.DropCampaignItemDependencies(context.Background(), dropParams(c.ID, items["issue:10"].ID, "issue:900"))
	var ite campaign.InvalidTransitionError
	if !errors.As(err, &ite) || ite.Kind != "campaign" || ite.From != "cancelled" {
		t.Fatalf("err = %v, want InvalidTransitionError{Kind: campaign, From: cancelled}", err)
	}
	if got := readDependsOn(t, repo, items["issue:10"].ID); !reflect.DeepEqual(got, []string{"issue:900"}) {
		t.Errorf("depends_on = %v, want unchanged", got)
	}
	if got := readDroppedRows(t, pool, c.ID); len(got) != 0 {
		t.Errorf("dropped rows = %+v, want none", got)
	}
}

// TestListDroppedDependencies_PG_RoundTrip pins the read shape (item id ->
// sorted refs, an empty non-nil map for none) and the re-drop upsert: an edge
// that regained its depends_on entry outside the verb can be dropped again,
// refreshing shape and dropped_at rather than failing on the primary key.
func TestListDroppedDependencies_PG_RoundTrip(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:902", "issue:900"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:11", DependsOn: []string{"issue:12"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:12"},
	)
	ctx := context.Background()
	if got, err := repo.ListDroppedDependencies(ctx, c.ID); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("before any drop = %v, %v; want an empty non-nil map", got, err)
	}
	setItemState(t, pool, items["issue:12"].ID, campaign.ItemStateCancelled)
	if _, err := repo.DropCampaignItemDependencies(ctx, dropParams(c.ID, items["issue:10"].ID, "issue:902", "issue:900")); err != nil {
		t.Fatalf("drop A: %v", err)
	}
	if _, err := repo.DropCampaignItemDependencies(ctx, dropParams(c.ID, items["issue:11"].ID, "issue:12")); err != nil {
		t.Fatalf("drop B: %v", err)
	}
	got, err := repo.ListDroppedDependencies(ctx, c.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := map[uuid.UUID][]string{
		items["issue:10"].ID: {"issue:900", "issue:902"},
		items["issue:11"].ID: {"issue:12"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dropped = %v, want %v", got, want)
	}
	if other, err := repo.ListDroppedDependencies(ctx, makeCampaign(t, repo).ID); err != nil || len(other) != 0 {
		t.Errorf("another campaign = %v, %v; want empty (scoped by campaign)", other, err)
	}

	// Re-drop: the edge comes back outside the verb (e.g. a rollback window).
	if _, err := pool.Exec(ctx, `UPDATE campaign_items SET depends_on = '["issue:900"]' WHERE id = $1`, items["issue:10"].ID); err != nil {
		t.Fatalf("restore edge: %v", err)
	}
	later := dropNow.Add(time.Hour)
	p := dropParams(c.ID, items["issue:10"].ID, "issue:900")
	p.DroppedAt = later
	if _, err := repo.DropCampaignItemDependencies(ctx, p); err != nil {
		t.Fatalf("re-drop: %v", err)
	}
	rows := readDroppedRows(t, pool, c.ID)
	var at time.Time
	n := 0
	for _, r := range rows {
		if r.Ref == "issue:900" {
			n++
			at = r.DroppedAt
		}
	}
	if n != 1 || !at.Equal(later) {
		t.Errorf("issue:900 rows = %d at %s, want one row at %s (upserted)", n, at, later)
	}
}

// TestAppendCampaignItems_PG_SkipsDroppedAddition calls the adapter directly,
// with NO server pre-filter in the path: AddDependencies names the dropped ref
// itself, so only the under-lock filter keeps it out, while a second,
// non-dropped ref is still added.
func TestAppendCampaignItems_PG_SkipsDroppedAddition(t *testing.T) {
	repo, _, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:900"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:11"},
	)
	ctx := context.Background()
	a := items["issue:10"].ID
	if _, err := repo.DropCampaignItemDependencies(ctx, dropParams(c.ID, a, "issue:900")); err != nil {
		t.Fatalf("drop: %v", err)
	}
	var recorded *campaign.AppendOutcome
	out, err := repo.AppendCampaignItems(ctx, campaign.AppendCampaignItemsParams{
		CampaignID:      c.ID,
		AddDependencies: map[uuid.UUID][]string{a: {"issue:900", "issue:901"}},
		Record:          func(_ context.Context, o campaign.AppendOutcome) error { recorded = &o; return nil },
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if got, want := readDependsOn(t, repo, a), []string{"issue:901"}; !reflect.DeepEqual(got, want) {
		t.Errorf("depends_on = %v, want %v (dropped ref skipped, other ref added)", got, want)
	}
	wantAdded := []campaign.AppliedAddition{{ItemID: a, IssueRef: "issue:10", Refs: []string{"issue:901"}}}
	if !reflect.DeepEqual(out.Added, wantAdded) || recorded == nil || !reflect.DeepEqual(recorded.Added, wantAdded) {
		t.Errorf("added = %+v (recorded %+v), want %+v", out.Added, recorded, wantAdded)
	}

	// An addition left empty by the filter writes nothing and reports nothing.
	out, err = repo.AppendCampaignItems(ctx, campaign.AppendCampaignItemsParams{
		CampaignID:      c.ID,
		AddDependencies: map[uuid.UUID][]string{a: {"issue:900"}},
		Record:          noopAppendRecord,
	})
	if err != nil {
		t.Fatalf("append dropped-only: %v", err)
	}
	if len(out.Added) != 0 {
		t.Errorf("dropped-only addition added = %+v, want none", out.Added)
	}
	if got, want := readDependsOn(t, repo, a), []string{"issue:901"}; !reflect.DeepEqual(got, want) {
		t.Errorf("depends_on after dropped-only addition = %v, want %v", got, want)
	}

	// The record is per item: another item may still gain the same ref.
	if _, err := repo.AppendCampaignItems(ctx, campaign.AppendCampaignItemsParams{
		CampaignID:      c.ID,
		AddDependencies: map[uuid.UUID][]string{items["issue:11"].ID: {"issue:900"}},
		Record:          noopAppendRecord,
	}); err != nil {
		t.Fatalf("append to B: %v", err)
	}
	if got, want := readDependsOn(t, repo, items["issue:11"].ID), []string{"issue:900"}; !reflect.DeepEqual(got, want) {
		t.Errorf("B depends_on = %v, want %v (the drop is scoped to its item)", got, want)
	}
}

func noopAppendRecord(context.Context, campaign.AppendOutcome) error { return nil }

// TestDropCampaignItemDependencies_PG_RestartAfterDropDoesNotRestoreEdge pins
// the documented behaviour of a restart after a cancelled_member drop
// (approval condition C2): restarting the dropped target does NOT restore the
// edge. The refresh's re-add of A -> T (an AppendCampaignItems addition) is
// skipped by the record, so A stays released while T runs again; the operator
// re-orders by hand if they need the edge back.
func TestDropCampaignItemDependencies_PG_RestartAfterDropDoesNotRestoreEdge(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:11"}},
		campaign.CreateCampaignItemParams{IssueRef: "issue:11"},
	)
	ctx := context.Background()
	a, tgt := items["issue:10"].ID, items["issue:11"].ID
	setItemState(t, pool, tgt, campaign.ItemStateCancelled)
	if _, err := repo.DropCampaignItemDependencies(ctx, dropParams(c.ID, a, "issue:11")); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if got, err := repo.RestartCampaignItem(ctx, tgt); err != nil || got.State != campaign.ItemStatePending {
		t.Fatalf("restart T = %+v, %v; want pending", got, err)
	}
	if _, err := repo.AppendCampaignItems(ctx, campaign.AppendCampaignItemsParams{
		CampaignID:      c.ID,
		AddDependencies: map[uuid.UUID][]string{a: {"issue:11"}},
		Record:          noopAppendRecord,
	}); err != nil {
		t.Fatalf("refresh re-add: %v", err)
	}
	if got := readDependsOn(t, repo, a); len(got) != 0 {
		t.Errorf("A depends_on after restart + refresh = %v, want [] (the drop is not undone)", got)
	}
	all, err := repo.ListCampaignItemsForCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	el := campaign.NextEligible(all).Eligible
	found := false
	for _, ref := range el {
		if ref == "issue:10" {
			found = true
		}
	}
	if !found {
		t.Errorf("Eligible = %v, want issue:10 (A stays released)", el)
	}
}

// TestDropCampaignItemDependencies_PG_ReadErrorFailsClosed pins that an
// unreadable record table FAILS every reader rather than reporting "no drops":
// ListDroppedDependencies errors, and an append addition (which would
// otherwise re-add a dropped edge) errors with nothing written.
func TestDropCampaignItemDependencies_PG_ReadErrorFailsClosed(t *testing.T) {
	repo, pool, c, items := appendFixture(t,
		campaign.CreateCampaignItemParams{IssueRef: "issue:10"},
	)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE campaign_item_dropped_dependencies RENAME TO campaign_item_dropped_dependencies_gone`); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if got, err := repo.ListDroppedDependencies(ctx, c.ID); err == nil {
		t.Errorf("ListDroppedDependencies with the table gone = %v, want an error (never \"no drops\")", got)
	}
	if _, err := repo.AppendCampaignItems(ctx, campaign.AppendCampaignItemsParams{
		CampaignID:      c.ID,
		AddDependencies: map[uuid.UUID][]string{items["issue:10"].ID: {"issue:900"}},
		Record:          noopAppendRecord,
	}); err == nil {
		t.Error("append addition with the table gone succeeded, want an error")
	}
	if got := readDependsOn(t, repo, items["issue:10"].ID); len(got) != 0 {
		t.Errorf("depends_on = %v, want [] (nothing written)", got)
	}
}

type dropResult struct {
	out *campaign.DropOutcome
	err error
}

// TestDropCampaignItemDependencies_PG_ConcurrentRestartSerializes pins the
// target-row locking (approval constraint item 2): the drop re-validates a
// cancelled target FROM ITS LOCKED ROW, so it never commits against a target a
// concurrent restart has already reset to pending.
func TestDropCampaignItemDependencies_PG_ConcurrentRestartSerializes(t *testing.T) {
	t.Run("restart_first", func(t *testing.T) {
		repo, pool, c, items := appendFixture(t,
			campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:11"}},
			campaign.CreateCampaignItemParams{IssueRef: "issue:11"},
		)
		ctx := context.Background()
		a, tgt := items["issue:10"].ID, items["issue:11"].ID
		setItemState(t, pool, tgt, campaign.ItemStateCancelled)

		// A blocker holds A's row, so the drop takes the campaign lock, lists
		// the members (T still cancelled in that snapshot) and waits on A.
		blocker, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker: %v", err)
		}
		defer func() { _ = blocker.Rollback(ctx) }()
		if _, err := blocker.Exec(ctx, `SELECT id FROM campaign_items WHERE id = $1 FOR UPDATE`, a); err != nil {
			t.Fatalf("blocker lock A: %v", err)
		}
		res, dropDone := make(chan dropResult, 1), make(chan struct{})
		go func() {
			defer close(dropDone)
			out, err := repo.DropCampaignItemDependencies(ctx, dropParams(c.ID, a, "issue:11"))
			res <- dropResult{out, err}
		}()
		waitForLockWaiter(t, pool, dropDone)

		// The real restart locks T, which nobody holds, and (on its second
		// UPDATE of T) re-runs the campaign_id foreign-key check, taking FOR KEY
		// SHARE on the campaign row the drop holds. It must still commit: the
		// drop's campaign lock mode does not conflict with that check. A bounded
		// context turns a lock-mode regression into a failure, not a hang.
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if got, err := repo.RestartCampaignItem(rctx, tgt); err != nil || got.State != campaign.ItemStatePending {
			t.Fatalf("restart T while the drop holds the campaign row = %+v, %v; want pending (a campaign lock that conflicts with FOR KEY SHARE deadlocks the restart)", got, err)
		}
		if err := blocker.Commit(ctx); err != nil {
			t.Fatalf("commit blocker: %v", err)
		}
		var r dropResult
		select {
		case r = <-res:
		case <-time.After(15 * time.Second):
			t.Fatal("drop did not return after the blocker committed")
		}
		var ue *campaign.UnsafeDependencyDropError
		if !errors.As(r.err, &ue) || len(ue.Targets) != 1 || ue.Targets[0].Ref != "issue:11" || ue.Targets[0].State != campaign.ItemStatePending {
			t.Errorf("drop = %+v, %v; want *UnsafeDependencyDropError naming issue:11 pending", r.out, r.err)
		}
		// The control's effect is committed state: T is still held, no record.
		if got := readDependsOn(t, repo, a); !reflect.DeepEqual(got, []string{"issue:11"}) {
			t.Errorf("A depends_on = %v, want [issue:11] (the drop did not commit)", got)
		}
		if got := readDroppedRows(t, pool, c.ID); len(got) != 0 {
			t.Errorf("dropped rows = %+v, want none", got)
		}
	})

	t.Run("drop_first", func(t *testing.T) {
		repo, pool, c, items := appendFixture(t,
			campaign.CreateCampaignItemParams{IssueRef: "issue:10", DependsOn: []string{"issue:11"}},
			campaign.CreateCampaignItemParams{IssueRef: "issue:11"},
		)
		ctx := context.Background()
		a, tgt := items["issue:10"].ID, items["issue:11"].ID
		setItemState(t, pool, tgt, campaign.ItemStateCancelled)

		entered, release := make(chan struct{}), make(chan struct{})
		p := dropParams(c.ID, a, "issue:11")
		p.Record = func(context.Context, campaign.DropOutcome) error {
			close(entered)
			<-release
			return nil
		}
		res := make(chan dropResult, 1)
		go func() {
			out, err := repo.DropCampaignItemDependencies(ctx, p)
			res <- dropResult{out, err}
		}()
		select {
		case <-entered:
		case <-time.After(15 * time.Second):
			t.Fatal("drop never reached Record")
		}
		type restartResult struct {
			it  *campaign.Item
			err error
		}
		restarted, restartDone := make(chan restartResult, 1), make(chan struct{})
		go func() {
			defer close(restartDone)
			it, err := repo.RestartCampaignItem(ctx, tgt)
			restarted <- restartResult{it, err}
		}()
		func() {
			// Release the drop even when the wait fails, so its goroutine ends.
			defer close(release)
			waitForLockWaiter(t, pool, restartDone)
		}()

		r := <-res
		if r.err != nil {
			t.Fatalf("drop: %v", r.err)
		}
		want := []campaign.DroppedDependency{{Ref: "issue:11", Shape: campaign.DropShapeCancelledMember, TargetState: campaign.ItemStateCancelled}}
		if !reflect.DeepEqual(r.out.Dropped, want) {
			t.Errorf("dropped = %+v, want %+v", r.out.Dropped, want)
		}
		var rr restartResult
		select {
		case rr = <-restarted:
		case <-time.After(15 * time.Second):
			t.Fatal("restart did not complete after the drop committed")
		}
		if rr.err != nil || rr.it.State != campaign.ItemStatePending {
			t.Errorf("restart T = %+v, %v; want pending", rr.it, rr.err)
		}
		if got := readDependsOn(t, repo, a); len(got) != 0 {
			t.Errorf("A depends_on = %v, want [] (the drop committed first)", got)
		}
		rows := readDroppedRows(t, pool, c.ID)
		if len(rows) != 1 || rows[0].Ref != "issue:11" || rows[0].Shape != campaign.DropShapeCancelledMember {
			t.Errorf("dropped rows = %+v, want one issue:11 cancelled_member row", rows)
		}
		if got := readItems(t, repo, c.ID)["issue:11"].State; got != campaign.ItemStatePending {
			t.Errorf("T state = %s, want pending", got)
		}
	})
}
