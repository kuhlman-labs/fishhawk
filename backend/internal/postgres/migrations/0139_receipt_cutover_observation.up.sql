-- ADR-177 §2. Reserve storage only. The observation belongs to a later
-- authorized migration that also installs continuous tracking.
SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';

CREATE TABLE public.receipt_cutover_observation (
    singleton boolean NOT NULL CONSTRAINT receipt_cutover_observation_pkey PRIMARY KEY,
    database_service text NOT NULL,
    migration_version bigint NOT NULL,
    observation_id uuid NOT NULL,
    observed_at timestamptz NOT NULL,
    backend_pid integer NOT NULL,
    backend_start timestamptz NOT NULL,
    CONSTRAINT receipt_cutover_observation_singleton CHECK (singleton IS TRUE),
    CONSTRAINT receipt_cutover_observation_service CHECK (
        database_service COLLATE "C" <> '' AND database_service COLLATE "C" =
        btrim(database_service, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')
        AND database_service COLLATE "C" !~ '[[:cntrl:]]'
    ),
    CONSTRAINT receipt_cutover_observation_version CHECK (migration_version > 139),
    CONSTRAINT receipt_cutover_observation_id CHECK (observation_id <> '00000000-0000-0000-0000-000000000000'),
    CONSTRAINT receipt_cutover_observation_instant CHECK (pg_catalog.isfinite(observed_at)),
    CONSTRAINT receipt_cutover_observation_pid CHECK (backend_pid > 0),
    CONSTRAINT receipt_cutover_observation_start CHECK (pg_catalog.isfinite(backend_start)),
    CONSTRAINT receipt_cutover_observation_inert CHECK (false)
) USING heap;

ALTER TABLE public.receipt_cutover_observation ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.receipt_cutover_observation FORCE ROW LEVEL SECURITY;

CREATE FUNCTION public.fishhawk_reject_cutover_observation_change() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY INVOKER
SET search_path = pg_catalog, pg_temp
AS $guard$
BEGIN
    RAISE EXCEPTION 'receipt_cutover_observation is immutable';
END
$guard$;

REVOKE EXECUTE ON FUNCTION public.fishhawk_reject_cutover_observation_change() FROM PUBLIC;

DO $$
DECLARE
    advice CONSTANT text := 'Stop and check the actual schema and migration journal separately.';
    observation CONSTANT oid := 'public.receipt_cutover_observation'::pg_catalog.regclass;
BEGIN
    -- An existing type can cause PostgreSQL to choose another array name.
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_type r JOIN pg_catalog.pg_type a ON a.oid = r.typarray
        WHERE r.typrelid = observation AND r.typname = 'receipt_cutover_observation'
          AND a.typname = '_receipt_cutover_observation'
    ) THEN
        RAISE EXCEPTION '0139 up: public._receipt_cutover_observation type name collision' USING DETAIL = advice;
    END IF;
    IF EXISTS (
        SELECT FROM pg_catalog.pg_class WHERE oid = observation
          AND COALESCE(relacl, pg_catalog.acldefault('r', relowner))
              IS DISTINCT FROM pg_catalog.acldefault('r', relowner)
    ) OR EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid = observation AND attacl IS NOT NULL) THEN
        RAISE EXCEPTION '0139 up: receipt_cutover_observation requires owner-only table and column ACLs' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc
        WHERE oid = 'public.fishhawk_reject_cutover_observation_change()'::pg_catalog.regprocedure
          AND COALESCE(proacl, pg_catalog.acldefault('f', proowner))
              = ARRAY[pg_catalog.makeaclitem(proowner, proowner, 'EXECUTE', false)]
    ) THEN
        RAISE EXCEPTION '0139 up: fishhawk_reject_cutover_observation_change requires owner-only EXECUTE' USING DETAIL = advice;
    END IF;

    CREATE TRIGGER receipt_cutover_observation_immutable
        BEFORE UPDATE OR DELETE OR TRUNCATE ON public.receipt_cutover_observation
        FOR EACH STATEMENT EXECUTE FUNCTION public.fishhawk_reject_cutover_observation_change();
    ALTER TABLE public.receipt_cutover_observation ENABLE ALWAYS TRIGGER receipt_cutover_observation_immutable;
END
$$;
