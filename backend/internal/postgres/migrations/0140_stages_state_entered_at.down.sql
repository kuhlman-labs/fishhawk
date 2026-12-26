-- Reverse 0140 in dependency order: trigger, function, column. The 0001
-- updated_at and 0072 dispatched_at triggers are deliberately untouched.
DROP TRIGGER IF EXISTS stages_stamp_state_entered_at ON stages;
DROP FUNCTION IF EXISTS fishhawk_stamp_stage_state_entered_at();
ALTER TABLE stages DROP COLUMN state_entered_at;
