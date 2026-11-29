-- Revert 0122: drop watch_seats with its immutability trigger and function,
-- its tenant policy and its indexes. The table holds only seat records; the
-- attach and retire facts stay on the audit chain (watch_seat_attached,
-- watch_seat_retired), so dropping it loses no history.
--
-- Rollback order: retire every live seat AND revoke every api_tokens row whose
-- subject starts with watch/ (verify each revoked_at is set), then revert or
-- redeploy fishhawkd, then run this down. A reverted binary neither fences a
-- watch/ token nor reads this table, so a live watch token would otherwise act
-- as a plain read:runs + read:audit bearer.

DROP TRIGGER IF EXISTS watch_seats_immutable ON watch_seats;
DROP POLICY IF EXISTS watch_seats_tenant_isolation ON watch_seats;
DROP TABLE IF EXISTS watch_seats;
DROP FUNCTION IF EXISTS watch_seats_refuse_update();
