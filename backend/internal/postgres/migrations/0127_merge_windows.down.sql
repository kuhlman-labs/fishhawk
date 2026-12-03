-- Revert 0127: drop merge_queue_candidates.pass_started_at and the
-- merge_windows table (its indexes go with it). No other table references
-- merge_windows, so dropping it loses only window rows a reverted binary
-- ignores. The merge_window_* audit rows stay on the chain; their category
-- registrations and the run-bound withhold are kept across a revert.
ALTER TABLE merge_queue_candidates DROP COLUMN IF EXISTS pass_started_at;
DROP TABLE IF EXISTS merge_windows;
