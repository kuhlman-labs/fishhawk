-- ADR-177 §3. Dormant storage only. A future attachment requires verified
-- owner rights and complete visibility (BYPASSRLS or existing superuser).
SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';

CREATE TABLE public.run_terminal_clocks (
    run_id uuid CONSTRAINT run_terminal_clocks_pkey PRIMARY KEY
        CONSTRAINT run_terminal_clocks_run_id_fkey REFERENCES public.runs(id) ON DELETE CASCADE,
    terminal_since timestamptz NOT NULL,
    CONSTRAINT run_terminal_clocks_finite CHECK (pg_catalog.isfinite(terminal_since)),
    CONSTRAINT run_terminal_clocks_inert CHECK (false)
) USING heap;

ALTER TABLE public.run_terminal_clocks ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.run_terminal_clocks FORCE ROW LEVEL SECURITY;

-- Future AFTER INSERT OR UPDATE FOR EACH ROW contract. Never reconstruct
-- evidence on an edit, or mask an inconsistent duplicate on entry.
CREATE FUNCTION public.fishhawk_track_run_terminal_clock() RETURNS trigger
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
SET row_security = off
AS $clock$
DECLARE
    was_terminal boolean := false;
    is_terminal boolean;
BEGIN
    IF TG_RELID <> 'public.runs'::pg_catalog.regclass THEN
        RAISE EXCEPTION 'fishhawk_track_run_terminal_clock requires public.runs';
    END IF;
    IF TG_WHEN <> 'AFTER' OR TG_LEVEL <> 'ROW' OR TG_OP NOT IN ('INSERT', 'UPDATE') THEN
        RAISE EXCEPTION 'fishhawk_track_run_terminal_clock requires AFTER INSERT OR UPDATE FOR EACH ROW';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        was_terminal := OLD.state IN ('succeeded', 'failed', 'cancelled');
    END IF;
    is_terminal := NEW.state IN ('succeeded', 'failed', 'cancelled');
    IF is_terminal AND NOT was_terminal THEN
        INSERT INTO public.run_terminal_clocks (run_id, terminal_since)
        VALUES (NEW.id, pg_catalog.clock_timestamp());
    ELSIF was_terminal AND NOT is_terminal THEN
        DELETE FROM public.run_terminal_clocks WHERE run_id = OLD.id;
    END IF;
    RETURN NEW;
END
$clock$;

REVOKE EXECUTE ON FUNCTION public.fishhawk_track_run_terminal_clock() FROM PUBLIC;

DO $$
DECLARE
    advice CONSTANT text := 'Stop and check the actual schema and migration journal separately.';
    clocks CONSTANT oid := 'public.run_terminal_clocks'::pg_catalog.regclass;
BEGIN
    -- PostgreSQL can silently pick another array name on collision. Check
    -- the actual array created before committing a non-reversible prefix.
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_type r JOIN pg_catalog.pg_type a ON a.oid = r.typarray
        WHERE r.typrelid = clocks AND a.typname = '_run_terminal_clocks'
    ) THEN
        RAISE EXCEPTION '0138 up: public._run_terminal_clocks type name collision' USING DETAIL = advice;
    END IF;
    IF EXISTS (
        SELECT FROM pg_catalog.pg_class WHERE oid = clocks
          AND COALESCE(relacl, pg_catalog.acldefault('r', relowner))
              IS DISTINCT FROM pg_catalog.acldefault('r', relowner)
    ) OR EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid = clocks AND attacl IS NOT NULL) THEN
        RAISE EXCEPTION '0138 up: run_terminal_clocks requires owner-only table and column ACLs' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc
        WHERE oid = 'public.fishhawk_track_run_terminal_clock()'::pg_catalog.regprocedure
          AND COALESCE(proacl, pg_catalog.acldefault('f', proowner))
              = ARRAY[pg_catalog.makeaclitem(proowner, proowner, 'EXECUTE', false)]
    ) THEN
        RAISE EXCEPTION '0138 up: fishhawk_track_run_terminal_clock requires owner-only EXECUTE' USING DETAIL = advice;
    END IF;
END
$$;
