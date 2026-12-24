-- Inert storage only. This does not start retention observation or cleanup.
SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';

CREATE TABLE public.receipt_expiry_progress (
    singleton boolean CONSTRAINT receipt_expiry_progress_pkey PRIMARY KEY,
    cursor_id uuid,
    CONSTRAINT receipt_expiry_progress_singleton_true CHECK (singleton IS TRUE),
    CONSTRAINT receipt_expiry_progress_cursor_null CHECK (cursor_id IS NULL)
) USING heap;

ALTER TABLE public.receipt_expiry_progress ENABLE ROW LEVEL SECURITY;

-- Reject ambient grants or missing owner privileges before seeding.
DO $$
BEGIN
    IF EXISTS (
        SELECT FROM pg_catalog.pg_class
        WHERE oid = 'public.receipt_expiry_progress'::regclass
          AND COALESCE(relacl, pg_catalog.acldefault('r', relowner))
              IS DISTINCT FROM pg_catalog.acldefault('r', relowner)
    ) THEN
        RAISE EXCEPTION '0136 up: receipt_expiry_progress requires the default owner-only ACL'
            USING DETAIL = 'Stop and check the actual schema and migration journal separately.';
    END IF;
END
$$;

INSERT INTO public.receipt_expiry_progress (singleton, cursor_id) VALUES (TRUE, NULL);
