-- Reverse 0144. The other triggers on stages are deliberately untouched.
ALTER TABLE artifacts DROP COLUMN execution;
DROP TRIGGER IF EXISTS stages_count_execution ON stages;
DROP FUNCTION IF EXISTS fishhawk_count_stage_execution();
ALTER TABLE stages DROP COLUMN execution;
