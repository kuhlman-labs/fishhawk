package campaign

// dropdeps_postgres.go is the hand-written pgx persistence of the campaign
// edge-drop verb (#4512) and its record table,
// campaign_item_dropped_dependencies. Like the 0106 and 0119 child tables it
// is deliberately NOT sqlc: the record lives beside campaign_items rather than
// in a new column, so every sqlc SELECT * / RETURNING * scan of that table is
// untouched. The drop reuses the generated GetCampaign,
// ListCampaignItemsForCampaign, LockCampaignItemForUpdate and
// SetCampaignItemDependsOn queries. The campaign row is locked by a
// hand-written FOR NO KEY UPDATE rather than the generated
// LockCampaignForUpdate's FOR UPDATE (see campaignRowLock).

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	campaigndb "github.com/kuhlman-labs/fishhawk/backend/internal/campaign/db"
)

// DropCampaignItemDependencies releases named held edges from one item and
// records each one, in ONE transaction (see the Repository doc for the
// contract and the error set).
//
// Lock order: the campaign row (FOR NO KEY UPDATE, campaignRowLock), then the
// dropping item's row, then each member
// TARGET row being dropped, in queue order. Under READ COMMITTED a FOR UPDATE
// that waited on a concurrent committed update returns the NEW row version, so
// the classification below reads each target's state as of the moment this
// transaction holds it, never the earlier list snapshot. Every guard runs
// before the first write, so a refusal commits nothing. The returned
// DropOutcome.Item does not carry Item.Expedite (like SetCampaignItemRun).
func (r *postgresRepo) DropCampaignItemDependencies(ctx context.Context, p DropCampaignItemDependenciesParams) (*DropOutcome, error) {
	if err := ValidateDropParams(p); err != nil {
		return nil, err
	}
	var out *DropOutcome
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)

		// 1. Lock and guard the CAMPAIGN row first (the package-wide order).
		current, err := lockCampaignNoKeyUpdate(ctx, tx, p.CampaignID)
		if err != nil {
			return err
		}
		if st := State(current.State); st.IsTerminal() {
			return InvalidTransitionError{Kind: "campaign", From: string(st), To: "drop_dependencies"}
		}

		// 2. List the members (an unlocked in-transaction snapshot, in queue
		// order) and locate the item. An item of another campaign is not in
		// this list, so it is reported as an item miss.
		rows, err := q.ListCampaignItemsForCampaign(ctx, p.CampaignID)
		if err != nil {
			return fmt.Errorf("list campaign items: %w", err)
		}
		members := make([]*Item, 0, len(rows))
		found := false
		for _, row := range rows {
			it := rowToCampaignItem(row)
			members = append(members, it)
			if it.ID == p.ItemID {
				found = true
			}
		}
		if !found {
			return ErrCampaignItemNotFound
		}

		// 3. Lock the dropping item's row FIRST, then every member target named
		// by p.Refs, in the list's queue order, once each.
		locked := map[uuid.UUID]*Item{}
		lockItem := func(id uuid.UUID) error {
			row, err := q.LockCampaignItemForUpdate(ctx, id)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCampaignItemNotFound
			}
			if err != nil {
				return fmt.Errorf("lock campaign item: %w", err)
			}
			locked[id] = rowToCampaignItem(row)
			return nil
		}
		if err := lockItem(p.ItemID); err != nil {
			return err
		}
		targets := make(map[string]bool, len(p.Refs))
		for _, ref := range p.Refs {
			targets[ref] = true
		}
		for _, m := range members {
			if _, done := locked[m.ID]; done || !targets[m.IssueRef] {
				continue
			}
			if err := lockItem(m.ID); err != nil {
				return err
			}
		}

		// 4. Re-validate the item and every target FROM THE LOCKED ROWS: the
		// classification view is the snapshot with each locked row substituted.
		item := locked[p.ItemID]
		if err := ValidateDropTarget(item); err != nil {
			return err
		}
		view := make([]*Item, len(members))
		for i, m := range members {
			view[i] = m
			if l, ok := locked[m.ID]; ok {
				view[i] = l
			}
		}
		dropped, err := ClassifyDrop(item, view, p.Refs)
		if err != nil {
			return err
		}

		// 5. Rewrite depends_on without the refs, record each drop, then call
		// Record before commit: its error rolls every write back.
		before := append([]string{}, item.DependsOn...)
		deps, err := marshalDependsOn(RemoveDependsOn(item.DependsOn, p.Refs))
		if err != nil {
			return err
		}
		updated, err := q.SetCampaignItemDependsOn(ctx, campaigndb.SetCampaignItemDependsOnParams{ID: item.ID, DependsOn: deps})
		if err != nil {
			return fmt.Errorf("set campaign item depends_on: %w", err)
		}
		for _, d := range dropped {
			if _, err := tx.Exec(ctx,
				`INSERT INTO campaign_item_dropped_dependencies (item_id, campaign_id, ref, shape, dropped_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (item_id, ref) DO UPDATE SET shape = EXCLUDED.shape, dropped_at = EXCLUDED.dropped_at`,
				item.ID, p.CampaignID, d.Ref, d.Shape, p.DroppedAt); err != nil {
				return fmt.Errorf("record campaign item dropped dependency: %w", err)
			}
		}
		outcome := DropOutcome{
			Campaign:        rowToCampaign(current),
			Item:            rowToCampaignItem(updated),
			Dropped:         dropped,
			DependsOnBefore: before,
		}
		if err := p.Record(ctx, outcome); err != nil {
			return fmt.Errorf("%w: %w", ErrDropUnrecorded, err)
		}
		out = &outcome
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// campaignRowLock is the campaign-row lock mode the drop takes. FOR NO KEY
// UPDATE, not FOR UPDATE, is load-bearing for deadlock freedom: a single-item
// writer that updates its item row twice in one transaction (RestartCampaignItem
// clears the run link, then resets the state) re-runs the campaign_id foreign
// key check on its second UPDATE, because its own transaction wrote that row
// version, and the check takes FOR KEY SHARE on the campaign row WHILE HOLDING
// the item row. FOR UPDATE conflicts with FOR KEY SHARE, so a drop holding the
// campaign FOR UPDATE and waiting on that item would deadlock with it. FOR NO
// KEY UPDATE does not conflict with FOR KEY SHARE, and still conflicts with FOR
// UPDATE and FOR NO KEY UPDATE, so drops still serialize with each other and
// with every FOR UPDATE campaign writer (append, reopen, transition, hold
// release). TestDropCampaignItemDependencies_PG_ConcurrentRestartSerializes
// (restart_first) runs a real restart while the drop holds this lock.
const campaignRowLock = `FOR NO KEY UPDATE`

// lockCampaignNoKeyUpdate locks the campaign row (campaignRowLock) and reads it
// back through the generated GetCampaign inside the same transaction, so the
// row is the locked one. A missing campaign is ErrCampaignNotFound.
func lockCampaignNoKeyUpdate(ctx context.Context, tx pgx.Tx, id uuid.UUID) (campaigndb.Campaign, error) {
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM campaigns WHERE id = $1 `+campaignRowLock, id).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return campaigndb.Campaign{}, ErrCampaignNotFound
		}
		return campaigndb.Campaign{}, fmt.Errorf("lock campaign: %w", err)
	}
	row, err := campaigndb.New(tx).GetCampaign(ctx, id)
	if err != nil {
		return campaigndb.Campaign{}, fmt.Errorf("read locked campaign: %w", err)
	}
	return row, nil
}

// ListDroppedDependencies returns the campaign's recorded dropped edges as item
// id -> refs (each item's refs sorted). A read error is returned, never "none".
func (r *postgresRepo) ListDroppedDependencies(ctx context.Context, campaignID uuid.UUID) (map[uuid.UUID][]string, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT item_id, ref FROM campaign_item_dropped_dependencies WHERE campaign_id = $1 ORDER BY item_id, ref`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("list campaign dropped dependencies: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID][]string{}
	for rows.Next() {
		var id uuid.UUID
		var ref string
		if err := rows.Scan(&id, &ref); err != nil {
			return nil, fmt.Errorf("scan campaign dropped dependency: %w", err)
		}
		out[id] = append(out[id], ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list campaign dropped dependencies: %w", err)
	}
	return out, nil
}

// droppedRefsForItem reads one item's recorded dropped refs inside tx. The
// caller (AppendCampaignItems) holds the campaign row lock, which every drop
// writer takes first, so the record cannot change under it.
func droppedRefsForItem(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) ([]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT ref FROM campaign_item_dropped_dependencies WHERE item_id = $1 ORDER BY ref`, itemID)
	if err != nil {
		return nil, fmt.Errorf("read campaign item dropped dependencies: %w", err)
	}
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, fmt.Errorf("scan campaign item dropped dependency: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read campaign item dropped dependencies: %w", err)
	}
	return refs, nil
}
