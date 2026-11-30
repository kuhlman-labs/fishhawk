-- Revert 0122: drop the speculative-train tables (their indexes, triggers and
-- tenant policies go with them) in dependency order, then the two
-- merge_candidate_queue_entries columns. Every dropped row is derived
-- operational state, never a chain fact: nothing in production builds a
-- candidate or takes a reservation until the later E115 children ship.
--
-- Rollback order: revert or redeploy fishhawkd FIRST, then run this down. A
-- fishhawkd that still reads the train tables or the entry columns would fail
-- every merge-queue write against a missing relation; a reverted binary never
-- reads or writes them. Revert before any landing child is deployed.

DROP POLICY IF EXISTS merge_queue_landing_reservations_tenant_isolation ON merge_queue_landing_reservations;
DROP TABLE IF EXISTS merge_queue_landing_reservations;

DROP POLICY IF EXISTS merge_queue_verdicts_tenant_isolation ON merge_queue_verdicts;
DROP TABLE IF EXISTS merge_queue_verdicts;

DROP POLICY IF EXISTS merge_queue_candidates_tenant_isolation ON merge_queue_candidates;
DROP TABLE IF EXISTS merge_queue_candidates;

DROP POLICY IF EXISTS merge_queue_trains_tenant_isolation ON merge_queue_trains;
DROP TABLE IF EXISTS merge_queue_trains;

ALTER TABLE merge_candidate_queue_entries
    DROP COLUMN IF EXISTS train_barrier,
    DROP COLUMN IF EXISTS train_conflict_at;
