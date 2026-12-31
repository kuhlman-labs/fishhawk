-- 0144: stages.execution, the number of the attempt a stage is in.
--
-- A stage is attempted again after a retry, a revision, an answered
-- clarification or a revive. Every one of those moves it back to 'pending', and
-- nothing else does, so counting the changes INTO 'pending' counts the attempts.
-- The attempt ends when the stage is reopened, not when it is next dispatched:
-- dispatched_at (0072) keeps the earlier attempt's value in between and cannot
-- tell the two apart. A retried approval deadline returns straight to
-- 'awaiting_approval' and stays in its attempt.
--
-- Existing stages get 2, which means "not known to be the first attempt": what
-- names no attempt is accepted in the first one only. The value comes from the
-- column default, so no row is updated and the updated_at the approval
-- deadlines count from stays as it is. New stages start at 1.
ALTER TABLE stages ADD COLUMN execution INTEGER NOT NULL DEFAULT 2;
ALTER TABLE stages ALTER COLUMN execution SET DEFAULT 1;

-- Fires beside the other BEFORE triggers on stages (0001, 0072, 0140); they
-- assign disjoint NEW fields, so their order is immaterial.
CREATE FUNCTION fishhawk_count_stage_execution() RETURNS trigger AS $$
BEGIN
    IF NEW.state = 'pending' AND OLD.state IS DISTINCT FROM 'pending' THEN
        NEW.execution := OLD.execution + 1;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER stages_count_execution
    BEFORE UPDATE ON stages
    FOR EACH ROW
    EXECUTE FUNCTION fishhawk_count_stage_execution();

-- The attempt that stored the artifact. NULL for rows from before 0144 and for
-- kinds that do not record it. Plans do: a new attempt that produces the same
-- bytes stores its own plan, with its own id and review.
ALTER TABLE artifacts ADD COLUMN execution INTEGER;
