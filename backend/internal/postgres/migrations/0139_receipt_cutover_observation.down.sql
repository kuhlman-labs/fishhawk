SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';
SET LOCAL row_security = off;

-- Disposable databases only. Exclude other administration, including
-- routine replacement and trigger creation on unrelated relations.
DO $$
DECLARE
    advice CONSTANT text := 'Stop and check the actual schema and migration journal separately.';
    observation oid;
    tracker oid;
    barrier oid;
    pk oid;
    value_checks oid[];
    guard_function oid;
    guard_trigger oid;
    whitespace CONSTANT text := E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000';
BEGIN
    IF (SELECT pg_catalog.count(*) <> 1 OR pg_catalog.count(*) FILTER (WHERE version = 138 AND dirty IS TRUE) <> 1
        FROM public.schema_migrations) THEN
        RAISE EXCEPTION '0139 down: expected exactly one dirty 138 migration marker' USING DETAIL = advice;
    END IF;
    IF pg_catalog.current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION '0139 down: requires READ COMMITTED' USING DETAIL = advice;
    END IF;

    -- Serialize trigger DDL on runs before taking the heap lock. All
    -- catalog and evidence reads below must see commits during either wait.
    LOCK TABLE ONLY public.runs IN SHARE UPDATE EXCLUSIVE MODE;
    LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS EXCLUSIVE MODE;
    observation := 'public.receipt_cutover_observation'::pg_catalog.regclass;
    tracker := pg_catalog.to_regprocedure('public.fishhawk_track_run_terminal_clock()');
    IF tracker IS NULL OR EXISTS (SELECT FROM pg_catalog.pg_trigger WHERE tgfoid = tracker) THEN
        RAISE EXCEPTION '0139 down: missing or attached fishhawk_track_run_terminal_clock()' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_trigger
        WHERE tgrelid = 'public.runs'::pg_catalog.regclass AND NOT tgisinternal
        HAVING pg_catalog.count(*) = 2 AND pg_catalog.count(*) FILTER (
            WHERE tgenabled = 'O' AND tgtype = 19 AND tgnargs = 0 AND tgqual IS NULL
              AND tgconstraint = 0 AND tgoldtable IS NULL AND tgnewtable IS NULL
              AND (tgname, tgfoid, tgattr::text) IN (
                ('runs_set_updated_at', pg_catalog.to_regprocedure('public.fishhawk_set_updated_at()'), ''),
                ('zz_repo_bind_time', pg_catalog.to_regprocedure('public.fishhawk_keep_repo_bind_time()'),
                    (SELECT attnum::text FROM pg_catalog.pg_attribute
                     WHERE attrelid = 'public.runs'::pg_catalog.regclass AND attname = 'repository_id'))
              )) = 2
    ) THEN
        RAISE EXCEPTION '0139 down: unexpected public.runs triggers' USING DETAIL = advice;
    END IF;

    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_type r ON r.oid = c.reltype
        JOIN pg_catalog.pg_type a ON a.oid = r.typarray
        WHERE c.oid = observation AND c.relkind = 'r' AND c.relpersistence = 'p'
          AND NOT c.relispartition AND c.reloftype = 0
          AND c.relam = (SELECT oid FROM pg_catalog.pg_am WHERE amname = 'heap')
          AND NOT EXISTS (SELECT FROM pg_catalog.pg_inherits WHERE inhparent = observation OR inhrelid = observation)
          AND r.typrelid = observation AND r.typtype = 'c' AND r.typname = c.relname
          AND a.typelem = r.oid AND a.typtype = 'b' AND a.typname = '_receipt_cutover_observation'
          AND r.typnamespace = c.relnamespace AND a.typnamespace = c.relnamespace
          AND r.typowner = c.relowner AND a.typowner = c.relowner
    ) THEN
        RAISE EXCEPTION '0139 down: unexpected receipt_cutover_observation relation or row types' USING DETAIL = advice;
    END IF;
    IF EXISTS (SELECT FROM pg_catalog.pg_class WHERE oid = observation
               AND pg_catalog.pg_get_userbyid(relowner) <> current_user) THEN
        RAISE EXCEPTION '0139 down: unexpected receipt_cutover_observation owner' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_attribute WHERE attrelid = observation AND attnum > 0
        HAVING pg_catalog.count(*) = 7 AND pg_catalog.bool_and(
            (attnum, attname, atttypid) IN (
                (1, 'singleton', 'pg_catalog.bool'::pg_catalog.regtype),
                (2, 'database_service', 'pg_catalog.text'::pg_catalog.regtype),
                (3, 'migration_version', 'pg_catalog.int8'::pg_catalog.regtype),
                (4, 'observation_id', 'pg_catalog.uuid'::pg_catalog.regtype),
                (5, 'observed_at', 'pg_catalog.timestamptz'::pg_catalog.regtype),
                (6, 'backend_pid', 'pg_catalog.int4'::pg_catalog.regtype),
                (7, 'backend_start', 'pg_catalog.timestamptz'::pg_catalog.regtype))
            AND atttypmod = -1 AND attnotnull AND NOT attisdropped AND attislocal
            AND attinhcount = 0 AND NOT atthasdef AND NOT atthasmissing
            AND attidentity = '' AND attgenerated = '' AND attndims = 0
            AND attcollation = CASE WHEN attnum = 2 THEN 'pg_catalog."default"'::pg_catalog.regcollation ELSE 0 END)
    ) THEN
        RAISE EXCEPTION '0139 down: unexpected receipt_cutover_observation columns' USING DETAIL = advice;
    END IF;

    -- A filtered zero cannot establish absence. Diagnose a real observation
    -- before checking the barrier that had to change to allow it.
    IF EXISTS (SELECT FROM public.receipt_cutover_observation) THEN
        RAISE EXCEPTION '0139 down: receipt_cutover_observation is not empty' USING DETAIL = advice;
    END IF;
    SELECT oid INTO barrier FROM pg_catalog.pg_constraint
    WHERE conrelid = observation AND conname = 'receipt_cutover_observation_inert' AND contype = 'c'
      AND convalidated AND conislocal AND NOT connoinherit AND conkey IS NULL
      AND pg_catalog.pg_get_expr(conbin, conrelid) = 'false';
    IF barrier IS NULL THEN
        RAISE EXCEPTION '0139 down: missing or invalid receipt_cutover_observation_inert barrier' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_class WHERE oid = observation AND relrowsecurity AND relforcerowsecurity
    ) OR EXISTS (SELECT FROM pg_catalog.pg_policy WHERE polrelid = observation) THEN
        RAISE EXCEPTION '0139 down: receipt_cutover_observation requires forced RLS without policies' USING DETAIL = advice;
    END IF;
    IF EXISTS (
        SELECT FROM pg_catalog.pg_class WHERE oid = observation
          AND COALESCE(relacl, pg_catalog.acldefault('r', relowner))
              IS DISTINCT FROM pg_catalog.acldefault('r', relowner)
    ) OR EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid = observation AND attacl IS NOT NULL) THEN
        RAISE EXCEPTION '0139 down: receipt_cutover_observation requires owner-only table and column ACLs' USING DETAIL = advice;
    END IF;

    -- Match the server's deparsed expressions under the fixed path. Only
    -- these verified constraints may account for automatic column edges.
    SELECT pg_catalog.array_agg(c.oid) INTO value_checks
    FROM pg_catalog.pg_constraint c JOIN (VALUES
        ('singleton', 1, '(singleton IS TRUE)'),
        ('service', 2, $expr$(((database_service COLLATE "C") <> ''::text) AND ((database_service COLLATE "C") = btrim(database_service, $expr$
            || pg_catalog.quote_literal(whitespace) || $expr$::text)) AND ((database_service COLLATE "C") !~ '[[:cntrl:]]'::text))$expr$),
        ('version', 3, '(migration_version > 139)'),
        ('id', 4, $expr$(observation_id <> '00000000-0000-0000-0000-000000000000'::uuid)$expr$),
        ('instant', 5, 'isfinite(observed_at)'),
        ('pid', 6, '(backend_pid > 0)'),
        ('start', 7, 'isfinite(backend_start)')
    ) expected(suffix, col, expression)
      ON c.conname = 'receipt_cutover_observation_' || expected.suffix
     AND c.conkey = ARRAY[expected.col]::smallint[]
     AND pg_catalog.pg_get_expr(c.conbin, c.conrelid) = expected.expression
    WHERE c.conrelid = observation AND c.contype = 'c' AND c.convalidated AND c.conislocal AND NOT c.connoinherit;
    IF pg_catalog.cardinality(value_checks) IS DISTINCT FROM 7 THEN
        RAISE EXCEPTION '0139 down: missing or invalid receipt_cutover_observation value checks' USING DETAIL = advice;
    END IF;
    SELECT c.oid INTO pk FROM pg_catalog.pg_constraint c
    JOIN pg_catalog.pg_index i ON i.indexrelid = c.conindid AND i.indrelid = observation
    JOIN pg_catalog.pg_class r ON r.oid = i.indexrelid
    WHERE c.conrelid = observation AND c.conname = 'receipt_cutover_observation_pkey' AND c.contype = 'p'
      AND c.conkey = ARRAY[1]::smallint[] AND c.conislocal AND c.convalidated AND NOT c.condeferrable
      AND r.relkind = 'i' AND r.relpersistence = 'p' AND pg_catalog.pg_get_userbyid(r.relowner) = current_user
      AND i.indisprimary AND i.indisunique AND i.indisvalid AND i.indisready AND i.indislive AND i.indimmediate
      AND pg_catalog.pg_get_indexdef(i.indexrelid) =
          'CREATE UNIQUE INDEX receipt_cutover_observation_pkey ON public.receipt_cutover_observation USING btree (singleton)';
    IF pk IS NULL THEN
        RAISE EXCEPTION '0139 down: missing or invalid receipt_cutover_observation_pkey' USING DETAIL = advice;
    END IF;

    guard_function := pg_catalog.to_regprocedure('public.fishhawk_reject_cutover_observation_change()');
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_language l ON l.oid = p.prolang
        WHERE p.oid = guard_function AND pg_catalog.pg_get_userbyid(p.proowner) = current_user
          AND p.prokind = 'f' AND p.pronargs = 0 AND p.proallargtypes IS NULL
          AND p.prorettype = 'pg_catalog.trigger'::pg_catalog.regtype AND NOT p.proretset
          AND l.lanname = 'plpgsql' AND p.provolatile = 'v' AND NOT p.prosecdef
          AND NOT p.proisstrict AND NOT p.proleakproof AND p.proparallel = 'u'
          AND p.proconfig = ARRAY['search_path=pg_catalog, pg_temp']
          AND p.prosrc = $guard$
BEGIN
    RAISE EXCEPTION 'receipt_cutover_observation is immutable';
END
$guard$
    ) THEN
        RAISE EXCEPTION '0139 down: missing or altered fishhawk_reject_cutover_observation_change()' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_proc WHERE oid = guard_function
          AND COALESCE(proacl, pg_catalog.acldefault('f', proowner))
              = ARRAY[pg_catalog.makeaclitem(proowner, proowner, 'EXECUTE', false)]
    ) THEN
        RAISE EXCEPTION '0139 down: fishhawk_reject_cutover_observation_change requires owner-only EXECUTE' USING DETAIL = advice;
    END IF;

    -- BEFORE (2) DELETE (8) UPDATE (16) TRUNCATE (32), statement level.
    SELECT oid INTO guard_trigger FROM pg_catalog.pg_trigger
    WHERE tgrelid = observation AND tgname = 'receipt_cutover_observation_immutable'
      AND tgfoid = guard_function AND tgtype = 58 AND tgenabled = 'A' AND NOT tgisinternal
      AND tgconstraint = 0 AND tgparentid = 0 AND tgnargs = 0 AND tgargs = ''::bytea
      AND tgattr = ''::pg_catalog.int2vector AND tgqual IS NULL AND tgoldtable IS NULL AND tgnewtable IS NULL;
    IF guard_trigger IS NULL THEN
        RAISE EXCEPTION '0139 down: missing or invalid receipt_cutover_observation_immutable trigger' USING DETAIL = advice;
    END IF;

    -- RESTRICT alone would also remove unknown automatic/internal dependents.
    IF EXISTS (
        SELECT classid, objid, objsubid, refobjsubid, deptype FROM pg_catalog.pg_depend
        WHERE refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass AND refobjid = observation
          AND deptype IN ('a', 'i')
        EXCEPT ALL
        SELECT 'pg_catalog.pg_type'::pg_catalog.regclass, reltype, 0, 0, 'i'::"char"
        FROM pg_catalog.pg_class WHERE oid = observation
        EXCEPT ALL
        SELECT 'pg_catalog.pg_class'::pg_catalog.regclass, t.oid, 0, 0, 'i'::"char"
        FROM pg_catalog.pg_class t JOIN pg_catalog.pg_class r ON r.reltoastrelid = t.oid
        WHERE r.oid = observation AND t.relkind = 't' AND t.relnamespace = 'pg_toast'::pg_catalog.regnamespace
        EXCEPT ALL
        SELECT 'pg_catalog.pg_constraint'::pg_catalog.regclass, oid, 0, COALESCE(conkey[1], 0), 'a'::"char"
        FROM pg_catalog.pg_constraint WHERE oid IN (pk, barrier) OR oid = ANY(value_checks)
        EXCEPT ALL
        SELECT 'pg_catalog.pg_trigger'::pg_catalog.regclass, guard_trigger, 0, 0, 'a'::"char"
    ) THEN
        RAISE EXCEPTION '0139 down: unexpected dependency on receipt_cutover_observation' USING DETAIL = advice;
    END IF;

    DROP TRIGGER receipt_cutover_observation_immutable ON public.receipt_cutover_observation RESTRICT;
    DROP FUNCTION public.fishhawk_reject_cutover_observation_change() RESTRICT;
    DROP TABLE public.receipt_cutover_observation RESTRICT;
END
$$;
