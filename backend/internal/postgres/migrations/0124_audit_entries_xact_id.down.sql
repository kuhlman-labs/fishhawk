-- Revert 0124: drop the repository-feed index, then the xact_id column.
-- xact_id is derived metadata outside the entry hash that only the watch
-- events feed reads (backend/internal/audit/feed.go), so dropping it loses no
-- audit data and breaks no chain. Revert or redeploy fishhawkd first: a binary
-- that still serves the feed reads the column and fails every feed read once
-- it is gone. Rows appended while the column is absent read NULL after a
-- re-apply, so the feed never delivers them; a watch session should
-- re-initialize without a cursor after a down/up cycle.

DROP INDEX IF EXISTS audit_entries_xact_seq_idx;
ALTER TABLE audit_entries DROP COLUMN IF EXISTS xact_id;
