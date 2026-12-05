-- 0130 down: drop the limit provenance columns (their CHECK constraints go
-- with them). Every slot row, its slot_limit and its queue/held state survive;
-- read surfaces of a binary that knows the columns are not running at this
-- version, and a reverted binary never read them.
ALTER TABLE stage_concurrency_slots
  DROP COLUMN IF EXISTS ignored_declaration_limit,
  DROP COLUMN IF EXISTS ignored_declaration,
  DROP COLUMN IF EXISTS limit_source;
