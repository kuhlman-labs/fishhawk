SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';
SET LOCAL row_security = off;

-- Local reversal only. Steps(-1) has committed the dirty destination.
DO $$
DECLARE
    advice CONSTANT text := 'Stop and check the actual schema and migration journal separately.';
    row_count bigint;
    bad_keys bigint;
    cursors bigint;
BEGIN
    IF (SELECT count(*) <> 1 OR count(*) FILTER (WHERE version = 135 AND dirty IS TRUE) <> 1
        FROM public.schema_migrations) THEN
        RAISE EXCEPTION '0136 down: expected exactly one dirty 135 migration marker' USING DETAIL = advice;
    END IF;

    LOCK TABLE ONLY public.receipt_expiry_progress IN ACCESS EXCLUSIVE MODE;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
        WHERE c.oid = 'public.receipt_expiry_progress'::regclass AND c.relkind = 'r'
          AND a.attnum > 0 AND NOT a.attisdropped
        HAVING array_agg(a.attname || ':' || a.atttypid::regtype ORDER BY a.attnum)
               = ARRAY['singleton:boolean', 'cursor_id:uuid']
    ) THEN
        RAISE EXCEPTION '0136 down: unexpected receipt_expiry_progress relation or column shape' USING DETAIL = advice;
    END IF;

    SELECT count(*), count(*) FILTER (WHERE singleton IS NOT TRUE), count(cursor_id)
    INTO row_count, bad_keys, cursors
    FROM public.receipt_expiry_progress;
    IF row_count <> 1 THEN
        RAISE EXCEPTION '0136 down: expected one progress row, found %', row_count USING DETAIL = advice;
    END IF;
    IF bad_keys <> 0 THEN
        RAISE EXCEPTION '0136 down: progress singleton is not TRUE' USING DETAIL = advice;
    END IF;
    IF cursors <> 0 THEN
        RAISE EXCEPTION '0136 down: progress cursor_id is not NULL' USING DETAIL = advice;
    END IF;

    -- RESTRICT alone silently drops automatic dependents such as owned sequences.
    IF EXISTS (
        SELECT FROM pg_catalog.pg_depend d
        WHERE d.refclassid = 'pg_catalog.pg_class'::regclass
          AND d.refobjid = 'public.receipt_expiry_progress'::regclass AND d.deptype = 'a'
          AND NOT EXISTS (
              SELECT FROM pg_catalog.pg_constraint c
              WHERE d.classid = 'pg_catalog.pg_constraint'::regclass
                AND c.oid = d.objid AND c.conrelid = d.refobjid
                AND (c.contype, c.conname) IN (
                    ('p', 'receipt_expiry_progress_pkey'),
                    ('c', 'receipt_expiry_progress_singleton_true'),
                    ('c', 'receipt_expiry_progress_cursor_null'))
          )
    ) THEN
        RAISE EXCEPTION '0136 down: unexpected automatic dependency on receipt_expiry_progress' USING DETAIL = advice;
    END IF;

    DROP TABLE public.receipt_expiry_progress RESTRICT;
END
$$;
