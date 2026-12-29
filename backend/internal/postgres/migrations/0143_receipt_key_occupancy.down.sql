-- Exclusive disposable reversal only. Inspect untracked callers separately.
SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';

DROP FUNCTION public.fishhawk_start_key_occupied(pg_catalog.text, pg_catalog.text),
              public.fishhawk_legacy_key_occupied(pg_catalog.text, pg_catalog.text) RESTRICT;
