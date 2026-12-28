package receiptcutover

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// A projection is one statement on the caller's locked transaction, under
// the verified pg_catalog, pg_temp path. Return (section, jsonb::text) in
// a total order. Preserve duplicates and PostgreSQL's exact representation
// (including numbers and function bodies). Never echo candidate data.
type catalogProjection struct {
	name, query, reference string
}

type catalogRow struct {
	Section string
	Value   string
}

func (p catalogProjection) read(ctx context.Context, q sessionSQL, args ...any) ([]catalogRow, error) {
	rows, err := q.Query(ctx, p.query, args...)
	if err != nil {
		return nil, errors.New("catalog query failed")
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[catalogRow])
	if err != nil {
		return nil, errors.New("unreadable catalog rows")
	}
	// Refuse these tracking faults even during reference capture. Never
	// include candidate identifiers or ACL text in the diagnostic.
	for _, row := range got {
		switch row.Section {
		case "public_execute":
			return nil, errors.New("PUBLIC can EXECUTE a private routine. Restore the REVOKEs on public.fishhawk_track_run_terminal_clock() and public.fishhawk_reject_cutover_observation_change()")
		case "tracker_order":
			return nil, errors.New("track_terminal must fire after all RI triggers on public.runs")
		}
	}
	return got, nil
}

func (p catalogProjection) check(ctx context.Context, q sessionSQL, args ...any) error {
	got, err := p.read(ctx, q, args...)
	if err == nil {
		err = compareCatalog(p.reference, got)
	}
	if err != nil {
		return fmt.Errorf("cutover %s: %w", p.name, err)
	}
	return nil
}

func compareCatalog(reference string, got []catalogRow) error {
	var want []struct {
		Section string          `json:"section"`
		Value   json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(reference), &want); err != nil || len(want) == 0 {
		return errors.New("invalid catalog reference")
	}
	if len(got) != len(want) {
		return fmt.Errorf("catalog row count %d, expected %d", len(got), len(want))
	}
	for i, row := range want {
		if row.Section == "" || len(row.Value) == 0 || row.Value[0] != '{' {
			return fmt.Errorf("invalid catalog reference at row %d", i+1)
		}
		if got[i].Section != row.Section || got[i].Value != string(row.Value) {
			return fmt.Errorf("catalog mismatch at %s row %d", row.Section, i+1)
		}
	}
	return nil
}

//go:embed catalog/relations.json
var relationReference string

var relations = catalogProjection{"relations", relationQuery, relationReference}

// Pass false before installation, true afterwards. The only change to this
// projection is the loss of two automatic constraint dependencies. Add those
// exact edges back to the ordered multiset for the installed comparison. A
// surviving barrier would give a duplicate. The keys projection checks
// the definitions separately.
//
// Keep runs separate from the private heaps. Later migrations may add
// unrelated columns there. Compare owner OIDs locally (including for quoted
// role names), and compare ACLs directly even when the caller is superuser.
const relationQuery = `
WITH rels AS (
	SELECT c.*, n.nspname, c.relowner=u.oid AS owned
	FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
	JOIN pg_catalog.pg_roles u ON u.rolname=current_user
	WHERE n.nspname='public' AND c.relname IN
		('operator_action_receipts','run_terminal_clocks','receipt_cutover_observation','runs')
), heaps AS (
	SELECT * FROM rels WHERE relname<>'runs'
), relations AS (
	SELECT nspname, relname, relkind, relpersistence, owned FROM rels
), protections AS (
	SELECT c.relname, m.amname, c.relispartition, c.reloftype=0 AS untyped,
		NOT EXISTS (SELECT FROM pg_catalog.pg_inherits WHERE inhrelid=c.oid OR inhparent=c.oid) AS standalone,
		c.relrowsecurity, c.relforcerowsecurity, pg_catalog.row_security_active(c.oid) AS filtered,
		coalesce(c.relacl,pg_catalog.acldefault('r',c.relowner))=pg_catalog.acldefault('r',c.relowner) AS owner_acl,
		(SELECT count(*) FROM pg_catalog.pg_attribute WHERE attrelid=c.oid AND attacl IS NOT NULL) AS column_acls,
		(SELECT count(*) FROM pg_catalog.pg_policy WHERE polrelid=c.oid) AS policies,
		(SELECT count(*) FROM pg_catalog.pg_rewrite WHERE ev_class=c.oid) AS rules,
		(SELECT count(*) FROM pg_catalog.pg_attrdef WHERE adrelid=c.oid) AS defaults
	FROM heaps c LEFT JOIN pg_catalog.pg_am m ON m.oid=c.relam
), types AS (
	SELECT c.relname, r.typname, r.typtype, r.typrelid=c.oid AS row_link,
		r.typnamespace=c.relnamespace AS row_schema, r.typowner=c.relowner AS row_owner,
		r.typacl IS NULL AS row_default_acl,
		a.typname AS array_name, a.typtype AS array_kind, a.typelem=r.oid AS array_link,
		a.typnamespace=c.relnamespace AS array_schema, a.typowner=c.relowner AS array_owner,
		a.typacl IS NULL AS array_default_acl
	FROM heaps c JOIN pg_catalog.pg_type r ON r.oid=c.reltype
	JOIN pg_catalog.pg_type a ON a.oid=r.typarray
), attributes AS (
	SELECT c.relname, a.*, n.nspname, t.typname
	FROM rels c JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid AND a.attnum>0
	LEFT JOIN pg_catalog.pg_type t ON t.oid=a.atttypid
	LEFT JOIN pg_catalog.pg_namespace n ON n.oid=t.typnamespace
), columns AS (
	SELECT relname, attnum, attname, nspname, typname, atttypmod, attndims, attnotnull,
		CASE WHEN attcollation=0 THEN 'none'
			WHEN attcollation='pg_catalog."default"'::regcollation THEN 'default' ELSE 'other' END AS collation,
		attisdropped, attislocal, attinhcount, attidentity, attgenerated, atthasdef, atthasmissing,
		attmissingval IS NOT NULL AS missing_value, attacl IS NULL AS no_grants
	FROM attributes WHERE relname<>'runs'
), run_columns AS (
	SELECT relname, attname, nspname, typname, atttypmod, attnotnull
	FROM attributes WHERE relname='runs' AND attname IN ('id','state','repository_id')
),
-- Resolve each address by catalog class AND object OID. Only the three
-- heaps and their row and array types are roots. Accept no unidentified
-- endpoint, even for an automatic, internal or column-level dependency.
nodes(classid, objid, label, root) AS (
	SELECT 'pg_catalog.pg_class'::regclass, oid, 'table:'||relname, true FROM heaps
	UNION ALL
	SELECT 'pg_catalog.pg_type'::regclass, t.oid, 'type:'||t.typname, true
	FROM heaps c JOIN pg_catalog.pg_type r ON r.oid=c.reltype
	JOIN pg_catalog.pg_type t ON t.oid IN (r.oid,r.typarray)
	UNION ALL
	SELECT 'pg_catalog.pg_namespace'::regclass, oid, 'schema:public', false
	FROM pg_catalog.pg_namespace WHERE nspname='public'
	UNION ALL
	SELECT 'pg_catalog.pg_class'::regclass, t.oid, 'toast:'||c.relname, false
	FROM heaps c JOIN pg_catalog.pg_class t ON t.oid=c.reltoastrelid
	WHERE t.relkind='t' AND t.relnamespace='pg_toast'::regnamespace AND t.relowner=c.relowner
	UNION ALL
	SELECT 'pg_catalog.pg_class'::regclass, i.oid, 'index:'||i.relname, false
	FROM heaps c JOIN pg_catalog.pg_index x ON x.indrelid=c.oid
	JOIN pg_catalog.pg_class i ON i.oid=x.indexrelid AND i.relkind='i' AND i.relnamespace=c.relnamespace
	UNION ALL
	SELECT 'pg_catalog.pg_constraint'::regclass, k.oid, 'constraint:'||c.relname||'.'||k.conname, false
	FROM heaps c JOIN pg_catalog.pg_constraint k ON k.conrelid=c.oid
	UNION ALL
	SELECT 'pg_catalog.pg_trigger'::regclass, t.oid, 'trigger:'||c.relname||'.'||t.tgname, false
	FROM heaps c JOIN pg_catalog.pg_trigger t ON t.tgrelid=c.oid
), edges AS (
	SELECT s.label AS source, d.objsubid AS sub, d.deptype, r.label AS target, d.refobjsubid AS col
	FROM pg_catalog.pg_depend d
	LEFT JOIN nodes s ON (s.classid,s.objid)=(d.classid,d.objid)
	LEFT JOIN nodes r ON (r.classid,r.objid)=(d.refclassid,d.refobjid)
	WHERE s.root OR r.root
	UNION ALL
	SELECT 'constraint:'||name||'.'||name||'_inert',0,'a','table:'||name,0
	FROM (VALUES ('receipt_cutover_observation'),('run_terminal_clocks')) removed(name)
	WHERE $1::boolean
), projection(section, name, position, item) AS (
	SELECT 'relation', relname::text, 0, to_jsonb(r) FROM relations r
	UNION ALL SELECT 'heap', relname, 0, to_jsonb(p) FROM protections p
	UNION ALL SELECT 'type', relname, 0, to_jsonb(t) FROM types t
	UNION ALL SELECT 'column', relname, attnum, to_jsonb(a) FROM columns a
	UNION ALL SELECT 'runs', attname, 0, to_jsonb(a) FROM run_columns a
	UNION ALL SELECT 'dependency', target, col, to_jsonb(e) FROM edges e
)
SELECT section, item::text FROM projection
ORDER BY section COLLATE "C", name COLLATE "C", position, item::text COLLATE "C"`
