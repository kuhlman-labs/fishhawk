-- ADR-177 §4. Dormant until the writer protocol and independent owner,
-- privilege and schema checks are in place. Neither operation reserves a key.
SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';

CREATE FUNCTION public.fishhawk_start_key_occupied(pg_catalog.text, pg_catalog.text)
RETURNS pg_catalog.bool
LANGUAGE plpgsql STABLE CALLED ON NULL INPUT SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
SET row_security = off
AS $occupancy$
DECLARE
    whitespace CONSTANT pg_catalog.text := E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000';
    definer_oid pg_catalog.oid;
    legacy_hit pg_catalog.bool;
    receipt_hit pg_catalog.bool;
BEGIN
    IF $1 IS NULL OR $2 IS NULL
       OR pg_catalog.octet_length($1) = 0 OR pg_catalog.octet_length($2) = 0
       OR pg_catalog.octet_length($2) <> pg_catalog.octet_length(pg_catalog.btrim($2, whitespace)) THEN
        RAISE EXCEPTION 'invalid occupancy input' USING ERRCODE = '22023';
    END IF;

    BEGIN
        SELECT oid INTO definer_oid FROM pg_catalog.pg_roles WHERE rolname = current_user;
        IF NOT EXISTS (
            SELECT FROM pg_catalog.pg_proc p
            WHERE p.oid = pg_catalog.to_regprocedure('public.fishhawk_start_key_occupied(pg_catalog.text, pg_catalog.text)')
              AND NOT EXISTS (
                  SELECT FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner)))
                  WHERE grantee = 0 AND privilege_type = 'EXECUTE'
              )
        ) THEN
            RAISE SQLSTATE '55000';
        END IF;
        IF NOT EXISTS (
            SELECT FROM pg_catalog.pg_class c
            WHERE c.oid = pg_catalog.to_regclass('public.runs')
              AND c.relowner = definer_oid
              AND c.relrowsecurity AND c.relforcerowsecurity
              AND EXISTS (
                  SELECT FROM pg_catalog.aclexplode(COALESCE(c.relacl, pg_catalog.acldefault('r', c.relowner)))
                  WHERE grantee = c.relowner AND privilege_type = 'SELECT'
              )
              AND ARRAY(SELECT polname FROM pg_catalog.pg_policy WHERE polrelid = c.oid)
                  = ARRAY['runs_tenant_isolation'::pg_catalog.name]
        ) THEN
            RAISE SQLSTATE '55000';
        END IF;
        IF NOT EXISTS (
            SELECT FROM pg_catalog.pg_class c
            WHERE c.oid = pg_catalog.to_regclass('public.operator_action_receipts')
              AND c.relowner = definer_oid
              AND c.relrowsecurity AND c.relforcerowsecurity
              AND EXISTS (
                  SELECT FROM pg_catalog.aclexplode(COALESCE(c.relacl, pg_catalog.acldefault('r', c.relowner)))
                  WHERE grantee = c.relowner AND privilege_type = 'SELECT'
              )
              AND NOT EXISTS (SELECT FROM pg_catalog.pg_policy WHERE polrelid = c.oid)
        ) THEN
            RAISE SQLSTATE '55000';
        END IF;

        SELECT EXISTS (
            SELECT FROM public.runs r
            WHERE r.repo = $1 COLLATE pg_catalog."default"
              AND r.idempotency_key = $2 COLLATE pg_catalog."default"
        ) INTO legacy_hit;
        -- A legacy hit must never short-circuit an unavailable receipt read.
        SELECT EXISTS (
            SELECT FROM public.operator_action_receipts a
            JOIN public.runs target ON target.id = a.target_run_id
            WHERE target.repo = $1 COLLATE pg_catalog."default"
              AND a.idempotency_key = $2 COLLATE pg_catalog."default"
        ) INTO receipt_hit;
        RETURN legacy_hit OR receipt_hit;
    EXCEPTION
        -- query_canceled already bypasses OTHERS.
        WHEN lock_not_available OR deadlock_detected OR serialization_failure THEN
            RAISE;
        WHEN assert_failure OR OTHERS THEN
            RAISE EXCEPTION 'occupancy check unavailable' USING ERRCODE = '55000';
    END;
END
$occupancy$;

CREATE FUNCTION public.fishhawk_legacy_key_occupied(pg_catalog.text, pg_catalog.text)
RETURNS pg_catalog.bool
LANGUAGE plpgsql STABLE CALLED ON NULL INPUT SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
SET row_security = off
AS $occupancy$
DECLARE
    whitespace CONSTANT pg_catalog.text := E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000';
    definer_oid pg_catalog.oid;
    legacy_hit pg_catalog.bool;
BEGIN
    IF $1 IS NULL OR $2 IS NULL
       OR pg_catalog.octet_length($1) = 0 OR pg_catalog.octet_length($2) = 0
       OR pg_catalog.octet_length($2) <> pg_catalog.octet_length(pg_catalog.btrim($2, whitespace)) THEN
        RAISE EXCEPTION 'invalid occupancy input' USING ERRCODE = '22023';
    END IF;

    BEGIN
        SELECT oid INTO definer_oid FROM pg_catalog.pg_roles WHERE rolname = current_user;
        IF NOT EXISTS (
            SELECT FROM pg_catalog.pg_proc p
            WHERE p.oid = pg_catalog.to_regprocedure('public.fishhawk_legacy_key_occupied(pg_catalog.text, pg_catalog.text)')
              AND NOT EXISTS (
                  SELECT FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner)))
                  WHERE grantee = 0 AND privilege_type = 'EXECUTE'
              )
        ) THEN
            RAISE SQLSTATE '55000';
        END IF;
        IF NOT EXISTS (
            SELECT FROM pg_catalog.pg_class c
            WHERE c.oid = pg_catalog.to_regclass('public.runs')
              AND c.relowner = definer_oid
              AND c.relrowsecurity AND c.relforcerowsecurity
              AND EXISTS (
                  SELECT FROM pg_catalog.aclexplode(COALESCE(c.relacl, pg_catalog.acldefault('r', c.relowner)))
                  WHERE grantee = c.relowner AND privilege_type = 'SELECT'
              )
              AND ARRAY(SELECT polname FROM pg_catalog.pg_policy WHERE polrelid = c.oid)
                  = ARRAY['runs_tenant_isolation'::pg_catalog.name]
        ) THEN
            RAISE SQLSTATE '55000';
        END IF;

        SELECT EXISTS (
            SELECT FROM public.runs r
            WHERE r.repo = $1 COLLATE pg_catalog."default"
              AND r.idempotency_key = $2 COLLATE pg_catalog."default"
        ) INTO legacy_hit;
        RETURN legacy_hit;
    EXCEPTION
        -- query_canceled already bypasses OTHERS.
        WHEN lock_not_available OR deadlock_detected OR serialization_failure THEN
            RAISE;
        WHEN assert_failure OR OTHERS THEN
            RAISE EXCEPTION 'occupancy check unavailable' USING ERRCODE = '55000';
    END;
END
$occupancy$;

REVOKE EXECUTE ON FUNCTION public.fishhawk_start_key_occupied(pg_catalog.text, pg_catalog.text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION public.fishhawk_legacy_key_occupied(pg_catalog.text, pg_catalog.text) FROM PUBLIC;

DO $$
DECLARE
    advice CONSTANT pg_catalog.text := 'Stop and check the actual schema and migration journal separately.';
BEGIN
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc
        WHERE oid = 'public.fishhawk_start_key_occupied(pg_catalog.text, pg_catalog.text)'::pg_catalog.regprocedure
          AND COALESCE(proacl, pg_catalog.acldefault('f', proowner))
              = ARRAY[pg_catalog.makeaclitem(proowner, proowner, 'EXECUTE', false)]
    ) THEN
        RAISE EXCEPTION '0143 up: fishhawk_start_key_occupied requires owner-only EXECUTE' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc
        WHERE oid = 'public.fishhawk_legacy_key_occupied(pg_catalog.text, pg_catalog.text)'::pg_catalog.regprocedure
          AND COALESCE(proacl, pg_catalog.acldefault('f', proowner))
              = ARRAY[pg_catalog.makeaclitem(proowner, proowner, 'EXECUTE', false)]
    ) THEN
        RAISE EXCEPTION '0143 up: fishhawk_legacy_key_occupied requires owner-only EXECUTE' USING DETAIL = advice;
    END IF;
END
$$;
