-- Read back the exact INSERT RETURNING instant and the locked evidence.
-- Materialize the read before sampling the database clock once. This
-- bounds the installation statement only. It cannot prove lock release.
WITH readback AS MATERIALIZED (
    SELECT count(*) = 1 AND count(*) FILTER (
        WHERE singleton IS TRUE AND database_service COLLATE "C" = $1
          AND migration_version = $2 AND observation_id = $3
          AND backend_pid = $4 AND backend_start = $5 AND observed_at = $6
    ) = 1
    AND NOT EXISTS (SELECT FROM ONLY public.operator_action_receipts)
    AND NOT EXISTS (SELECT FROM ONLY public.run_terminal_clocks)
    AND (SELECT count(*) = 1 AND count(*) FILTER (WHERE version = $2 AND dirty IS FALSE) = 1
         FROM ONLY public.schema_migrations) AS intact
    FROM ONLY public.receipt_cutover_observation
), sampled AS MATERIALIZED (
    SELECT intact, pg_catalog.clock_timestamp() AS checked_at FROM readback
)
SELECT intact, pg_catalog.isfinite(checked_at) AND checked_at >= $6 AND checked_at < $7, checked_at
FROM sampled
