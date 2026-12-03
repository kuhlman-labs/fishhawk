-- Revert 0128: drop the captain_requests projection. The table is DERIVED from
-- the audit chain, so dropping it loses nothing the chain lacks; re-applying
-- 0128 and running captainrequest.Rebuild reconstructs every row.

DROP POLICY IF EXISTS captain_requests_tenant_isolation ON captain_requests;
DROP TABLE IF EXISTS captain_requests;
