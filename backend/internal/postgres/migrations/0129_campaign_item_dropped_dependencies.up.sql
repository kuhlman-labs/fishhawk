-- 0129: campaign_item_dropped_dependencies — the record of an operator's
-- audited campaign edge drop (#4512).
--
-- Why: a campaign item's depends_on is MONOTONE under the tracker refresh
-- (#4358): the refresh only ever adds edges. The operator drop verb
-- (POST /v0/campaigns/{campaign_id}/drop-dependencies) removes named held
-- edges from a pending or blocked item, and records each one here. The
-- refresh skips a recorded edge at every point it could re-add it (the
-- pre-write filter, the under-lock filter in AppendCampaignItems, and the
-- cached-hold replay), so a released edge stays released while the tracker
-- still reports it. The primary key is (item_id, ref): one record per edge.
-- There is no un-drop in this delivery; a re-drop refreshes shape and
-- dropped_at.
--
-- shape is the drop's classification: 'external' (the ref is not a campaign
-- member) or 'cancelled_member' (a member that was cancelled or failed when
-- the drop committed). ref is the canonical issue:N form only.
--
-- Clock domain: dropped_at is stamped by fishhawkd from its own clock (never
-- Postgres now()) and compared only against that same clock
-- (docs/agents/testing.md, #3048).
--
-- Tenancy: like campaign_items and the 0106 and 0119 tables it carries no
-- account_id and no RLS; tenancy is the parent campaign row's, enforced by
-- the caller. It is a hand-written-pgx child table rather than a new
-- campaign_items column, so the sqlc SELECT * / RETURNING * scans of
-- campaign_items are untouched. A record cascades with its item and with its
-- campaign.
CREATE TABLE campaign_item_dropped_dependencies (
    item_id     UUID        NOT NULL REFERENCES campaign_items (id) ON DELETE CASCADE,
    campaign_id UUID        NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    ref         TEXT        NOT NULL CONSTRAINT campaign_item_dropped_dependencies_ref_check
                            CHECK (ref ~ '^issue:[1-9][0-9]*$'),
    shape       TEXT        NOT NULL CONSTRAINT campaign_item_dropped_dependencies_shape_check
                            CHECK (shape IN ('external', 'cancelled_member')),
    dropped_at  TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (item_id, ref)
);

CREATE INDEX campaign_item_dropped_dependencies_campaign_idx
    ON campaign_item_dropped_dependencies (campaign_id);
