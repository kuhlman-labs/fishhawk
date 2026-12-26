-- 0140: stages.state_entered_at — when a stage entered the state it is in
-- (#6519), so GET /v0/attention can say how long a person has been waited on.
--
-- No existing column answers that. started_at is when the stage began WORKING
-- and is never reset, ended_at is set only on a terminal state, and updated_at
-- moves on EVERY stages UPDATE (stages_set_updated_at, 0001), including the
-- runner's progress heartbeat, which is accepted in every non-terminal state,
-- parked ones included. The audit chain records no entry for several parks
-- (plan, implement, review and deploy gates).
--
-- The stamp is keyed on the TRANSITION: an UPDATE that leaves state alone
-- never moves it, and a stage that parks again gets the time of its latest
-- park.
--
-- Additive and nullable, with NO backfill: for a row already parked when this
-- lands the true time is not recorded anywhere, so it stays NULL (readers
-- report no time) until the stage next changes state.
ALTER TABLE stages ADD COLUMN state_entered_at TIMESTAMPTZ;

-- The TG_OP branch is load-bearing: OLD is unassigned inside an INSERT-fired
-- trigger (see 0072). This fires beside stages_set_updated_at and
-- stages_stamp_dispatched_at; the three assign disjoint NEW fields, so their
-- fire order is immaterial.
CREATE FUNCTION fishhawk_stamp_stage_state_entered_at() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'INSERT' OR OLD.state IS DISTINCT FROM NEW.state THEN
        NEW.state_entered_at := now();
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER stages_stamp_state_entered_at
    BEFORE INSERT OR UPDATE ON stages
    FOR EACH ROW
    EXECUTE FUNCTION fishhawk_stamp_stage_state_entered_at();
