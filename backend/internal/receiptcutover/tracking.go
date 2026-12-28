package receiptcutover

import _ "embed"

//go:embed catalog/tracking.json
var trackingReference string

var tracking = catalogProjection{"tracking", trackingQuery, trackingReference}

// Use the same reference on both sides of installation. Only the inert
// projection adds the specified attachment. UNION ALL makes even a perfect
// pre-existing copy a duplicate. Never restrict the search for uses of the
// two private routines by schema, trigger name or enablement.
const trackingQuery = `
WITH functions AS (
	SELECT p.* FROM pg_catalog.pg_proc p
	WHERE p.pronamespace='public'::regnamespace AND p.proname IN (
		'fishhawk_track_run_terminal_clock','fishhawk_reject_cutover_observation_change',
		'fishhawk_set_updated_at','fishhawk_keep_repo_bind_time')
), routines AS (
	SELECT p.oid::regprocedure::text AS routine, p.proowner=u.oid AS owned,
		l.lanname, p.prokind, p.pronargs, p.proallargtypes, p.proargmodes, p.proargnames,
		p.prorettype::regtype::text AS result, p.proretset, p.provolatile, p.prosecdef,
		p.proisstrict, p.proleakproof, p.proparallel, p.proconfig, p.prosrc, p.probin,
		p.prosqlbody IS NULL AS no_sql_body, p.prosupport=0 AS no_support, p.procost, p.prorows,
		coalesce(p.proacl,pg_catalog.acldefault('f',p.proowner)) =
			ARRAY[pg_catalog.makeaclitem(p.proowner,p.proowner,'EXECUTE',false)] AS owner_only,
		coalesce(p.proacl,pg_catalog.acldefault('f',p.proowner)) =
			pg_catalog.acldefault('f',p.proowner) AS default_acl,
		ARRAY(SELECT CASE
			WHEN d.refclassid='pg_catalog.pg_language'::regclass AND d.refobjid=p.prolang THEN 'language'
			WHEN d.refclassid='pg_catalog.pg_namespace'::regclass AND d.refobjid=p.pronamespace THEN 'schema'
			END || ':' || d.deptype::text
			FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::regclass AND d.objid=p.oid
			ORDER BY d.refclassid) AS dependencies,
		(SELECT count(*) FROM pg_catalog.pg_depend d
			WHERE d.refclassid='pg_catalog.pg_proc'::regclass AND d.refobjid=p.oid
			AND NOT EXISTS (SELECT FROM pg_catalog.pg_trigger t
				WHERE d.classid='pg_catalog.pg_trigger'::regclass AND d.objid=t.oid AND t.tgfoid=p.oid
				AND d.deptype='n' AND d.objsubid=0 AND d.refobjsubid=0)) AS other_references
	FROM functions p JOIN pg_catalog.pg_roles u ON u.rolname=current_user
	JOIN pg_catalog.pg_language l ON l.oid=p.prolang
), bindings AS (
	SELECT t.tgrelid::regclass::text AS relation, t.tgname, t.tgfoid::regprocedure::text AS routine,
		t.tgtype, t.tgenabled, t.tgisinternal, t.tgparentid=0 AS root,
		t.tgconstraint=0 AND t.tgconstrrelid=0 AND t.tgconstrindid=0 AS unconstrained,
		t.tgdeferrable, t.tginitdeferred, t.tgnargs, t.tgargs=''::bytea AS empty_args,
		ARRAY(SELECT a.attname FROM unnest(t.tgattr) WITH ORDINALITY x(num,pos)
			LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid=t.tgrelid AND a.attnum=x.num
			ORDER BY x.pos) AS columns,
		t.tgqual IS NULL AS unconditional, t.tgoldtable, t.tgnewtable,
		(SELECT count(*)=1 AND bool_and(d.refobjid=t.tgfoid AND d.deptype='n'
			AND d.objsubid=0 AND d.refobjsubid=0)
		 FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_trigger'::regclass
			AND d.objid=t.oid AND d.refclassid='pg_catalog.pg_proc'::regclass) AS linked
	FROM pg_catalog.pg_trigger t
	WHERE (t.tgrelid='public.runs'::regclass AND NOT t.tgisinternal)
		OR t.tgrelid='public.receipt_cutover_observation'::regclass
		OR t.tgfoid IN (SELECT oid FROM functions WHERE proname IN
			('fishhawk_track_run_terminal_clock','fishhawk_reject_cutover_observation_change'))
	UNION ALL
	SELECT 'public.runs','track_terminal','public.fishhawk_track_run_terminal_clock()',
		21,'O',false,true,true,false,false,0,true,'{}',true,NULL,NULL,true
	WHERE NOT $1::boolean
), ri AS (
	-- Validate the generated suffix before discarding it. Self-referencing
	-- FKs on runs have both check and action triggers on the same heap.
	SELECT t.tgname='RI_ConstraintTrigger_' || CASE WHEN t.tgfoid IN (
			'pg_catalog."RI_FKey_check_ins"()'::regprocedure,
			'pg_catalog."RI_FKey_check_upd"()'::regprocedure) THEN 'c_' ELSE 'a_' END || t.oid AS generated_name,
		t.tgfoid::regprocedure::text AS routine, t.tgtype, t.tgenabled, t.tgparentid=0 AS root,
		t.tgdeferrable, t.tginitdeferred, t.tgnargs, t.tgargs=''::bytea AS empty_args,
		t.tgattr::text, t.tgqual IS NULL AS unconditional, t.tgoldtable, t.tgnewtable,
		k.conname, k.contype, k.conrelid::regclass::text AS child, k.confrelid::regclass::text AS parent,
		c.attname AS source_column, p.attname AS target_column,
		t.tgconstrrelid::regclass::text AS peer, t.tgconstrindid=k.conindid AS key_matches,
		(SELECT count(*)=1 AND bool_and(d.refclassid='pg_catalog.pg_constraint'::regclass
			AND d.refobjid=k.oid AND d.deptype='i' AND d.objsubid=0 AND d.refobjsubid=0)
		 FROM pg_catalog.pg_depend d
		 WHERE d.classid='pg_catalog.pg_trigger'::regclass AND d.objid=t.oid) AS owned_by_fk
	FROM pg_catalog.pg_trigger t LEFT JOIN pg_catalog.pg_constraint k ON k.oid=t.tgconstraint
	LEFT JOIN pg_catalog.pg_attribute c ON c.attrelid=k.conrelid AND k.conkey=ARRAY[c.attnum]
	LEFT JOIN pg_catalog.pg_attribute p ON p.attrelid=k.confrelid AND k.confkey=ARRAY[p.attnum]
	WHERE t.tgrelid='public.runs'::regclass AND t.tgisinternal
), projection(section, relation, name, item) AS (
	SELECT 'binding', relation, tgname::text, to_jsonb(b) FROM bindings b
	UNION ALL SELECT 'ri', '', conname, to_jsonb(i) FROM ri i
	UNION ALL SELECT 'routine', '', routine, to_jsonb(r) FROM routines r
	-- Only runs mixes an application AFTER ROW trigger with RI triggers.
	-- The observation guard is BEFORE STATEMENT and the other protected
	-- heaps have no application triggers. Check the actual or proposed
	-- tracker name against every RI name in PostgreSQL firing order (#6508).
	UNION ALL SELECT 'tracker_order', '', '', '{}'::jsonb WHERE EXISTS (
		SELECT FROM bindings b JOIN pg_catalog.pg_trigger t ON t.tgrelid='public.runs'::regclass
		WHERE b.relation='public.runs' AND b.routine='public.fishhawk_track_run_terminal_clock()'
			AND t.tgisinternal AND t.tgname COLLATE "C" >= b.tgname COLLATE "C")
	UNION ALL SELECT 'public_execute', '', '', '{}'::jsonb WHERE EXISTS (
		SELECT FROM functions p, pg_catalog.aclexplode(coalesce(p.proacl,pg_catalog.acldefault('f',p.proowner))) a
		WHERE p.proname IN ('fishhawk_track_run_terminal_clock','fishhawk_reject_cutover_observation_change')
			AND p.pronargs=0 AND p.prorettype='trigger'::regtype
			AND a.grantee=0 AND a.privilege_type='EXECUTE')
)
SELECT section, item::text FROM projection
ORDER BY section COLLATE "C", relation COLLATE "C", name COLLATE "C", item::text COLLATE "C"`
