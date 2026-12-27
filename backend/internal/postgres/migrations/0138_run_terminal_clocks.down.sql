SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';
SET LOCAL row_security = off;

-- Exclusive disposable reversal only. Exclude concurrent administration,
-- including routine replacement, for the duration of the driver step.
DO $$
DECLARE
    advice CONSTANT text := 'Stop and check the actual schema and migration journal separately.';
    clocks oid;
    tracker oid;
    fk oid;
    pk oid;
    barrier oid;
    finite_check oid;
BEGIN
    IF (SELECT pg_catalog.count(*) <> 1 OR pg_catalog.count(*) FILTER (WHERE version = 137 AND dirty IS TRUE) <> 1
        FROM public.schema_migrations) THEN
        RAISE EXCEPTION '0138 down: expected exactly one dirty 137 migration marker' USING DETAIL = advice;
    END IF;

    LOCK TABLE ONLY public.run_terminal_clocks IN ACCESS EXCLUSIVE MODE;
    clocks := 'public.run_terminal_clocks'::pg_catalog.regclass;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_type r ON r.oid = c.reltype
        JOIN pg_catalog.pg_type a ON a.oid = r.typarray
        WHERE c.oid = clocks AND c.relkind = 'r' AND c.relpersistence = 'p'
          AND pg_catalog.pg_get_userbyid(c.relowner) = current_user AND NOT c.relispartition
          AND c.relam = (SELECT oid FROM pg_catalog.pg_am WHERE amname = 'heap')
          AND NOT EXISTS (SELECT FROM pg_catalog.pg_inherits WHERE inhparent = clocks OR inhrelid = clocks)
          AND r.typrelid = clocks AND r.typtype = 'c' AND r.typname = c.relname
          AND a.typelem = r.oid AND a.typtype = 'b' AND a.typname = '_run_terminal_clocks'
          AND r.typnamespace = c.relnamespace AND a.typnamespace = c.relnamespace
          AND r.typowner = c.relowner AND a.typowner = c.relowner
    ) THEN
        RAISE EXCEPTION '0138 down: unexpected run_terminal_clocks relation or row types' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_attribute WHERE attrelid = clocks AND attnum > 0
        HAVING pg_catalog.count(*) = 2 AND pg_catalog.bool_and(
            (attnum, attname, atttypid) IN ((1, 'run_id', 'pg_catalog.uuid'::pg_catalog.regtype),
                (2, 'terminal_since', 'pg_catalog.timestamptz'::pg_catalog.regtype))
            AND atttypmod = -1 AND attnotnull AND NOT attisdropped AND attislocal
            AND attinhcount = 0 AND NOT atthasdef AND NOT atthasmissing
            AND attidentity = '' AND attgenerated = '' AND attcollation = 0 AND attndims = 0)
    ) THEN
        RAISE EXCEPTION '0138 down: unexpected run_terminal_clocks columns' USING DETAIL = advice;
    END IF;

    -- A filtered read fails even on an empty heap. Diagnose actual evidence
    -- before the missing or altered barrier that allowed it to be written.
    IF EXISTS (SELECT FROM public.run_terminal_clocks) THEN
        RAISE EXCEPTION '0138 down: run_terminal_clocks is not empty' USING DETAIL = advice;
    END IF;
    SELECT oid INTO barrier FROM pg_catalog.pg_constraint
    WHERE conrelid = clocks AND conname = 'run_terminal_clocks_inert' AND contype = 'c'
      AND convalidated AND conislocal AND NOT connoinherit AND conkey IS NULL
      AND pg_catalog.pg_get_expr(conbin, conrelid) = 'false';
    IF barrier IS NULL THEN
        RAISE EXCEPTION '0138 down: missing or invalid run_terminal_clocks_inert barrier' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_class WHERE oid = clocks AND relrowsecurity AND relforcerowsecurity
    ) OR EXISTS (SELECT FROM pg_catalog.pg_policy WHERE polrelid = clocks) THEN
        RAISE EXCEPTION '0138 down: run_terminal_clocks requires forced RLS without policies' USING DETAIL = advice;
    END IF;
    IF EXISTS (
        SELECT FROM pg_catalog.pg_class WHERE oid = clocks
          AND COALESCE(relacl, pg_catalog.acldefault('r', relowner))
              IS DISTINCT FROM pg_catalog.acldefault('r', relowner)
    ) OR EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid = clocks AND attacl IS NOT NULL) THEN
        RAISE EXCEPTION '0138 down: run_terminal_clocks requires owner-only table and column ACLs' USING DETAIL = advice;
    END IF;

    SELECT oid INTO finite_check FROM pg_catalog.pg_constraint
    WHERE conrelid = clocks AND conname = 'run_terminal_clocks_finite' AND contype = 'c'
      AND convalidated AND conislocal AND NOT connoinherit AND conkey = ARRAY[2]::smallint[]
      AND pg_catalog.pg_get_expr(conbin, conrelid) = 'isfinite(terminal_since)';
    IF finite_check IS NULL THEN
        RAISE EXCEPTION '0138 down: missing or invalid run_terminal_clocks_finite check' USING DETAIL = advice;
    END IF;
    SELECT c.oid INTO pk FROM pg_catalog.pg_constraint c
    JOIN pg_catalog.pg_index i ON i.indexrelid = c.conindid AND i.indrelid = clocks
    JOIN pg_catalog.pg_class r ON r.oid = i.indexrelid
    WHERE c.conrelid = clocks AND c.conname = 'run_terminal_clocks_pkey' AND c.contype = 'p'
      AND c.conkey = ARRAY[1]::smallint[] AND c.conislocal AND c.convalidated AND NOT c.condeferrable
      AND r.relkind = 'i' AND r.relpersistence = 'p' AND pg_catalog.pg_get_userbyid(r.relowner) = current_user
      AND i.indisprimary AND i.indisunique AND i.indisvalid AND i.indisready AND i.indislive AND i.indimmediate
      AND pg_catalog.pg_get_indexdef(i.indexrelid) =
          'CREATE UNIQUE INDEX run_terminal_clocks_pkey ON public.run_terminal_clocks USING btree (run_id)';
    IF pk IS NULL THEN
        RAISE EXCEPTION '0138 down: missing or invalid run_terminal_clocks_pkey' USING DETAIL = advice;
    END IF;
    SELECT c.oid INTO fk FROM pg_catalog.pg_constraint c
    JOIN pg_catalog.pg_attribute a ON a.attrelid = c.confrelid AND a.attname = 'id'
    JOIN pg_catalog.pg_index i ON i.indrelid = c.confrelid AND i.indexrelid = c.conindid AND i.indisprimary
    WHERE c.conrelid = clocks AND c.conname = 'run_terminal_clocks_run_id_fkey' AND c.contype = 'f'
      AND c.conislocal AND c.convalidated AND NOT c.condeferrable AND NOT c.condeferred
      AND c.confrelid = 'public.runs'::pg_catalog.regclass
      AND c.conkey = ARRAY[1]::smallint[] AND c.confkey = ARRAY[a.attnum]
      AND c.confdeltype = 'c' AND c.confupdtype = 'a' AND c.confmatchtype = 's';
    IF fk IS NULL OR NOT EXISTS (
        SELECT FROM pg_catalog.pg_trigger t JOIN pg_catalog.pg_constraint c ON c.oid = t.tgconstraint
        WHERE t.tgconstraint = fk
        HAVING pg_catalog.count(*) = 4 AND pg_catalog.count(DISTINCT t.tgfoid) = 4
          AND pg_catalog.bool_and(t.tgisinternal AND t.tgenabled = 'O' AND t.tgconstrindid = c.conindid
            AND NOT t.tgdeferrable AND NOT t.tginitdeferred
            AND (t.tgrelid, t.tgconstrrelid, t.tgtype, t.tgfoid) IN (
                (clocks, c.confrelid, 5, 'pg_catalog."RI_FKey_check_ins"()'::pg_catalog.regprocedure),
                (clocks, c.confrelid, 17, 'pg_catalog."RI_FKey_check_upd"()'::pg_catalog.regprocedure),
                (c.confrelid, clocks, 9, 'pg_catalog."RI_FKey_cascade_del"()'::pg_catalog.regprocedure),
                (c.confrelid, clocks, 17, 'pg_catalog."RI_FKey_noaction_upd"()'::pg_catalog.regprocedure)))
    ) THEN
        RAISE EXCEPTION '0138 down: missing or invalid run_terminal_clocks_run_id_fkey or RI triggers' USING DETAIL = advice;
    END IF;

    tracker := pg_catalog.to_regprocedure('public.fishhawk_track_run_terminal_clock()');
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_language l ON l.oid = p.prolang
        WHERE p.oid = tracker AND pg_catalog.pg_get_userbyid(p.proowner) = current_user
          AND p.prokind = 'f' AND p.pronargs = 0 AND p.proallargtypes IS NULL
          AND p.prorettype = 'pg_catalog.trigger'::pg_catalog.regtype AND NOT p.proretset
          AND l.lanname = 'plpgsql' AND p.provolatile = 'v' AND p.prosecdef
          AND NOT p.proisstrict AND NOT p.proleakproof AND p.proparallel = 'u'
          AND p.proconfig = ARRAY['search_path=pg_catalog, pg_temp', 'row_security=off']
          AND p.prosrc = $clock$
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
$clock$
    ) THEN
        RAISE EXCEPTION '0138 down: missing or altered fishhawk_track_run_terminal_clock()' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc WHERE oid = tracker
          AND COALESCE(proacl, pg_catalog.acldefault('f', proowner))
              = ARRAY[pg_catalog.makeaclitem(proowner, proowner, 'EXECUTE', false)]
    ) THEN
        RAISE EXCEPTION '0138 down: fishhawk_track_run_terminal_clock requires owner-only EXECUTE' USING DETAIL = advice;
    END IF;

    -- RESTRICT can silently drop automatic and internal dependents. Only the
    -- checked row type and constraints may depend directly on this heap or
    -- its columns. Compare subobject numbers even for whole-table objects.
    IF EXISTS (
        SELECT d.classid, d.objid, d.objsubid, d.refobjsubid, d.deptype
        FROM pg_catalog.pg_depend d
        WHERE d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refobjid = clocks
          AND d.deptype IN ('a', 'i')
        EXCEPT ALL
        SELECT 'pg_catalog.pg_type'::pg_catalog.regclass, reltype, 0, 0, 'i'::"char"
        FROM pg_catalog.pg_class WHERE oid = clocks
        EXCEPT ALL
        SELECT 'pg_catalog.pg_constraint'::pg_catalog.regclass, id, 0, col, 'a'::"char"
        FROM (VALUES (pk, 1), (fk, 1), (barrier, 0), (finite_check, 2)) expected(id, col)
    ) THEN
        RAISE EXCEPTION '0138 down: unexpected dependency on run_terminal_clocks' USING DETAIL = advice;
    END IF;

    -- Even a disabled trigger must veto the routine drop. A later table
    -- dependency veto rolls this drop back in the same driver transaction.
    DROP FUNCTION public.fishhawk_track_run_terminal_clock() RESTRICT;
    DROP TABLE public.run_terminal_clocks RESTRICT;
END
$$;
