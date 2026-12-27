package receiptcutover

import _ "embed"

//go:embed catalog/keys.json
var keyReference string

var keys = catalogProjection{"keys", keyQuery, keyReference}

// Like relations, compare the installed state ($1) to the inert release by
// adding back exactly the two removed rows. UNION ALL preserves a surviving
// barrier as an unexpected duplicate. Never filter a candidate by definition.
//
// Resolve names under the session's verified pg_catalog, pg_temp path. Link
// each key to its actual supporting index and both ends of each FK to its
// triggers before replacing local OIDs with portable identities.
const keyQuery = `
WITH heaps AS (
	SELECT oid FROM pg_catalog.pg_class
	WHERE relnamespace='public'::regnamespace AND relname IN
		('operator_action_receipts','run_terminal_clocks','receipt_cutover_observation')
), attached AS (
	SELECT * FROM pg_catalog.pg_constraint
	WHERE conrelid IN (SELECT oid FROM heaps) OR confrelid IN (SELECT oid FROM heaps)
), constraints AS (
	SELECT conrelid::regclass::text AS relation, conname, contype, conkey,
		pg_catalog.pg_get_constraintdef(oid, false) AS definition,
		connamespace='public'::regnamespace AS public_schema, conparentid=0 AS root,
		convalidated, conislocal, coninhcount, connoinherit, condeferrable, condeferred
	FROM attached
	UNION ALL
	SELECT 'public.'||name, name||'_inert', 'c', NULL, 'CHECK (false)',
		true, true, true, true, 0, false, false, false
	FROM (VALUES ('receipt_cutover_observation'),('run_terminal_clocks')) removed(name)
	WHERE $1::boolean
), bindings AS (
	SELECT k.conname, k.confrelid::regclass::text AS parent, a.attname AS target,
		k.confmatchtype, k.confupdtype, k.confdeltype, k.confdelsetcols,
		k.conpfeqop::regoperator[] AS parent_child_eq, k.conppeqop::regoperator[] AS parent_eq,
		k.conffeqop::regoperator[] AS child_eq,
		i.indrelid::regclass::text AS indexed, i.indisprimary, i.indisvalid, i.indisready,
		i.indislive, i.indisunique, i.indimmediate, i.indnkeyatts,
		i.indkey[0]=coalesce(k.confkey[1],k.conkey[1]) AS key_matches
	FROM attached k
	LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid=k.confrelid AND k.confkey=ARRAY[a.attnum]
	LEFT JOIN pg_catalog.pg_index i ON i.indexrelid=k.conindid
	WHERE k.contype IN ('p','f')
), indexes AS (
	SELECT i.indrelid::regclass::text AS relation, r.relname, r.relkind, r.relpersistence,
		r.relnamespace='public'::regnamespace AS public_schema, r.relowner=u.oid AS owned,
		am.amname, r.reloptions, i.indcollation::regcollation[] AS collations,
		i.indnatts, i.indnkeyatts, i.indkey::text, i.indoption::text,
		i.indisunique, i.indnullsnotdistinct, i.indisprimary, i.indisexclusion, i.indimmediate,
		i.indisclustered, i.indisvalid, i.indcheckxmin, i.indisready, i.indislive, i.indisreplident,
		pg_catalog.pg_get_expr(i.indexprs,i.indrelid) AS expressions,
		pg_catalog.pg_get_expr(i.indpred,i.indrelid) AS predicate,
		pg_catalog.pg_get_indexdef(i.indexrelid) AS definition
	FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class r ON r.oid=i.indexrelid
	JOIN pg_catalog.pg_am am ON am.oid=r.relam
	JOIN pg_catalog.pg_roles u ON u.rolname=current_user
	WHERE i.indrelid IN (SELECT oid FROM heaps)
), ri AS (
	-- Generated suffixes are the trigger's own OID. Retain the actual
	-- firing order among these triggers, including those sharing runs.
	SELECT k.conname, t.tgrelid::regclass::text AS relation, t.tgconstrrelid::regclass::text AS peer,
		t.tgconstrindid=k.conindid AS key_matches, t.tgfoid::regprocedure::text AS routine,
		t.tgname='RI_ConstraintTrigger_' ||
			CASE WHEN t.tgrelid=k.conrelid THEN 'c_' ELSE 'a_' END || t.oid AS generated_name,
		row_number() OVER (PARTITION BY t.tgrelid ORDER BY t.tgname COLLATE "C") AS position,
		t.tgtype, t.tgenabled, t.tgisinternal, t.tgparentid=0 AS root,
		t.tgdeferrable, t.tginitdeferred, t.tgnargs, t.tgargs=''::bytea AS empty_args,
		t.tgattr::text, t.tgqual IS NULL AS unconditional, t.tgoldtable, t.tgnewtable,
		(SELECT count(*)=1 AND bool_and(d.refclassid='pg_catalog.pg_constraint'::regclass
			AND d.refobjid=k.oid AND d.deptype='i' AND d.objsubid=0 AND d.refobjsubid=0)
		 FROM pg_catalog.pg_depend d
		 WHERE d.classid='pg_catalog.pg_trigger'::regclass AND d.objid=t.oid) AS owned_by_fk
	FROM pg_catalog.pg_trigger t LEFT JOIN attached k ON k.oid=t.tgconstraint
	WHERE k.oid IS NOT NULL OR t.tgconstrrelid IN (SELECT oid FROM heaps)
		OR (t.tgrelid IN (SELECT oid FROM heaps) AND t.tgisinternal)
), projection(section, name, item) AS (
	SELECT 'constraint', conname::text, to_jsonb(c) FROM constraints c
	UNION ALL SELECT 'binding', conname, to_jsonb(b) FROM bindings b
	UNION ALL SELECT 'index', relname, to_jsonb(i) FROM indexes i
	UNION ALL SELECT 'ri', conname, to_jsonb(t) FROM ri t
)
SELECT section, item::text FROM projection
ORDER BY section COLLATE "C", name COLLATE "C", item::text COLLATE "C"`
