-- 0124: audit_entries.xact_id, the commit-order key of the repository audit
-- feed (ADR-151 D3, #5716). The watch events read delivers audit rows after a
-- resumable cursor, and the table-wide BIGSERIAL sequence alone cannot be that
-- cursor: a sequence is allocated at INSERT, but transactions commit in any
-- order, so a reader that advanced past sequence N could later see a row with
-- a LOWER sequence commit and never deliver it.
--
--   * xact_id is the writing transaction's top-level id (pg_current_xact_id(),
--     assigned on the first write and the same for every row the transaction
--     appends, savepoints included). The feed orders by (xact_id, sequence)
--     and delivers only rows whose xact_id is below the reading statement's
--     snapshot xmin, so every transaction it can see is already complete and
--     no later commit can land behind the cursor (backend/internal/audit
--     README.md, "Repository feed").
--   * The column is added nullable with NO default, so the ALTER rewrites no
--     row; the default is set in a second statement and applies to new rows
--     only. Rows written before this migration read NULL and the feed never
--     delivers them (a feed session starts at the current horizon).
--   * xact_id is derived metadata OUTSIDE the canonical entry hash
--     (HashInputs), so it changes no chain. The append-only triggers refuse
--     only UPDATE and DELETE, so the ALTER is legal on the existing table.
--   * The partial index serves the feed's (xact_id, sequence) range scan and
--     skips the legacy NULL rows.
--   * The generated sqlc output (backend/internal/audit/db) intentionally
--     omits the column; the feed SQL is hand-written pgx
--     (backend/internal/audit/feed.go).

ALTER TABLE audit_entries ADD COLUMN xact_id xid8;

ALTER TABLE audit_entries ALTER COLUMN xact_id SET DEFAULT pg_current_xact_id();

CREATE INDEX audit_entries_xact_seq_idx ON audit_entries (xact_id, sequence)
    WHERE xact_id IS NOT NULL;

COMMENT ON COLUMN audit_entries.xact_id IS
    'Writing transaction id (pg_current_xact_id()). Orders the ADR-151 D3 repository audit feed by commit horizon; outside the entry hash; NULL on rows written before migration 0124.';
