-- Revert 0129: drop merge_queue_external_advances (its indexes go with it).
-- No other table references it, so dropping it loses only records a reverted
-- binary ignores. The merge_queue_external_advance audit rows stay on the
-- global chain; their category registration and the run-bound withhold are
-- kept across a revert.
DROP TABLE IF EXISTS merge_queue_external_advances;
