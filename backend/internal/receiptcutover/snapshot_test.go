package receiptcutover

import (
	"maps"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Like postgres_test's opCatSnapshot and receiptCatalog, compare actual OIDs
// within one clone. Exclude physical storage and planner statistics (including
// files replaced by journal TRUNCATE). Never use this as a release reference.
type dbSnapshot map[string]string

func (s dbSnapshot) empty(table string) bool {
	return s[table] == "[]"
}

const catalogSQL = `WITH rels AS (
	SELECT * FROM pg_class WHERE relnamespace='public'::regnamespace
)
SELECT json_build_array(
	(SELECT json_agg(json_build_array(oid,relname,relkind,relowner,relacl,relam,
		relpersistence,relrowsecurity,relforcerowsecurity,reloptions,reltype,reltoastrelid,
		relispartition,relpartbound) ORDER BY oid) FROM rels),
	(SELECT json_agg(t ORDER BY oid) FROM pg_type t WHERE typnamespace='public'::regnamespace),
	(SELECT json_agg(a ORDER BY attrelid,attnum) FROM pg_attribute a WHERE attrelid IN (SELECT oid FROM rels)),
	(SELECT json_agg(d ORDER BY oid) FROM pg_attrdef d WHERE adrelid IN (SELECT oid FROM rels)),
	(SELECT json_agg(i ORDER BY indexrelid) FROM pg_index i WHERE indrelid IN (SELECT oid FROM rels)),
	(SELECT json_agg(i ORDER BY inhrelid,inhseqno) FROM pg_inherits i WHERE inhparent IN (SELECT oid FROM rels)
		OR inhrelid IN (SELECT oid FROM rels)),
	(SELECT json_agg(r ORDER BY oid) FROM pg_rewrite r WHERE ev_class IN (SELECT oid FROM rels)),
	(SELECT json_agg(p ORDER BY oid) FROM pg_proc p WHERE pronamespace='public'::regnamespace),
	(SELECT json_agg(p ORDER BY oid) FROM pg_policy p WHERE polrelid IN (SELECT oid FROM rels)),
	(SELECT json_agg(d ORDER BY oid) FROM pg_default_acl d)
)::text`

// Keep the endpoints, column numbers and dependency kinds even for objects
// outside public (e.g. a view referencing a protected column).
const dependencySQL = `WITH objects(classid, id) AS (
	SELECT 'pg_class'::regclass,oid FROM pg_class WHERE relnamespace='public'::regnamespace
	UNION ALL SELECT 'pg_proc'::regclass,oid FROM pg_proc WHERE pronamespace='public'::regnamespace
	UNION ALL SELECT 'pg_type'::regclass,oid FROM pg_type WHERE typnamespace='public'::regnamespace
)
SELECT json_agg(d ORDER BY classid,objid,objsubid,refclassid,refobjid,refobjsubid,deptype)::text
FROM pg_depend d WHERE (classid,objid) IN (SELECT * FROM objects)
	OR (refclassid,refobjid) IN (SELECT * FROM objects)`

// Capture each image on a new observer. Keep one MVCC snapshot across
// catalog and data reads. An RLS-filtered read must fail, never look empty.
func snapshot(t *testing.T, db *fixture) dbSnapshot {
	t.Helper()
	c := db.connect(t)
	defer closeSession(t, c)
	execSQL(t, c, `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
		SET LOCAL search_path = pg_catalog, pg_temp; SET LOCAL row_security = off`)
	s := dbSnapshot{}
	var batch pgx.Batch
	capture := func(section, sql string) {
		batch.Queue(sql).QueryRow(func(row pgx.Row) error {
			var data string
			err := row.Scan(&data)
			s[section] = data
			return err
		})
	}
	capture("catalog", catalogSQL)
	capture("constraints", `SELECT json_agg(k ORDER BY oid)::text FROM pg_constraint k
		WHERE connamespace='public'::regnamespace`)
	capture("triggers", `SELECT json_agg(g ORDER BY oid)::text FROM pg_trigger g
		WHERE tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace='public'::regnamespace)
		OR tgfoid IN (SELECT oid FROM pg_proc WHERE pronamespace='public'::regnamespace)`)
	capture("dependencies", dependencySQL)
	capture("sequences", `SELECT coalesce(json_agg(json_build_array(s,v.last_value)
		ORDER BY seqrelid)::text,'[]') FROM pg_sequence s JOIN pg_class c ON c.oid=s.seqrelid
		JOIN pg_sequences v ON v.schemaname='public' AND v.sequencename=c.relname
		WHERE c.relnamespace='public'::regnamespace`)
	kinds := value[map[string]string](t, c, `SELECT json_object_agg(relname,relkind::text)
		FROM pg_class WHERE relnamespace='public'::regnamespace`)
	// Adapt receiptLegacyRows, receiptJournalIdentity and cutoverCheckRow.
	// Keep all tuples, including xmin, even for malformed or multiple rows.
	for _, name := range []string{
		"accounts", "repositories", "repository_names", "runs", "stages", "mcp_tokens", "api_tokens",
		"audit_entries", "plan_defects", "child_pr_evidence", "receipt_expiry_progress",
		"operator_action_receipts", "run_terminal_clocks", "receipt_cutover_observation", "schema_migrations",
	} {
		table := pgx.Identifier{"public", name}.Sanitize()
		switch kind := kinds[name]; kind {
		case "r", "p":
			capture(name, `SELECT coalesce(json_agg(json_build_array(tableoid,xmin,r)
				ORDER BY tableoid,ctid)::text,'[]') FROM `+table+` r`)
		case "v":
			capture(name, "SELECT 'view:' || coalesce(json_agg(v ORDER BY to_jsonb(v))::text,'[]') FROM "+table+" v")
		default:
			s[name] = "not a table: " + kind
		}
	}
	if err := c.SendBatch(t.Context(), &batch).Close(); err != nil {
		t.Fatalf("read independent snapshot: %v", err)
	}
	execSQL(t, c, "ROLLBACK")
	return s
}

// Report only section names. Never print the contents of token or audit rows.
func (before dbSnapshot) requireChanges(t *testing.T, after dbSnapshot, want ...string) {
	t.Helper()
	all := maps.Clone(before)
	maps.Copy(all, after)
	var changed []string
	for name := range all {
		old, was := before[name]
		current, now := after[name]
		if was != now || old != current {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	if !slices.Equal(changed, want) {
		t.Fatalf("durable changes %v, want %v", changed, want)
	}
}

func TestCutoverSnapshot(t *testing.T) {
	// Like postgres_test's clockDrift, commit just one change on a private
	// clone. Witness it directly before asking the snapshot to distinguish it.
	for _, tc := range []struct{ name, section, change, witness string }{
		{"same-value", "receipt_expiry_progress",
			"UPDATE public.receipt_expiry_progress SET cursor_id=cursor_id",
			"SELECT xmin::text FROM public.receipt_expiry_progress WHERE singleton AND cursor_id IS NULL"},
		{"constraint", "constraints",
			"ALTER TABLE public.run_terminal_clocks RENAME CONSTRAINT run_terminal_clocks_inert TO drift",
			`SELECT conname FROM pg_constraint WHERE conrelid='public.run_terminal_clocks'::regclass
				AND pg_get_constraintdef(oid)='CHECK (false)'`},
		{"trigger", "triggers",
			"ALTER TABLE public.receipt_cutover_observation DISABLE TRIGGER receipt_cutover_observation_immutable",
			`SELECT tgenabled::text FROM pg_trigger WHERE tgrelid='public.receipt_cutover_observation'::regclass
				AND tgname='receipt_cutover_observation_immutable'`},
		{"dependency", "dependencies",
			"ALTER SEQUENCE public.audit_entries_sequence_seq OWNED BY public.run_terminal_clocks.run_id",
			`SELECT refobjid::regclass::text FROM pg_depend WHERE classid='pg_class'::regclass
				AND objid='public.audit_entries_sequence_seq'::regclass AND deptype='a'`},
		{"journal-identity", "schema_migrations",
			"UPDATE public.schema_migrations SET dirty=dirty",
			"SELECT xmin::text FROM public.schema_migrations"},
		{"privilege", "catalog",
			"REVOKE TRUNCATE ON public.run_terminal_clocks FROM CURRENT_USER",
			"SELECT coalesce(relacl::text,'default') FROM pg_class WHERE oid='public.run_terminal_clocks'::regclass"},
		{"sequence", "sequences",
			"SELECT nextval('public.audit_entries_sequence_seq')",
			"SELECT coalesce(last_value::text,'unused') FROM pg_sequences WHERE schemaname='public' AND sequencename='audit_entries_sequence_seq'"},
		{"legacy", "runs",
			"UPDATE public.runs SET state='cancelled'",
			"SELECT state FROM public.runs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newFixture(t)
			createOldRun(t, db.writer, "running")
			old := value[string](t, db.reader, tc.witness)
			before := snapshot(t, db)
			execSQL(t, db.writer, tc.change)
			got := value[string](t, db.reader, tc.witness)
			if old == got {
				t.Fatalf("drift was not committed: %s stayed %q", tc.name, got)
			}
			after := snapshot(t, db)
			t.Logf("%s: %s -> %s", tc.name, old, got)
			before.requireChanges(t, after, tc.section)
		})
	}

	t.Run("missing-and-view", func(t *testing.T) {
		db := newFixture(t)
		const table = "receipt_cutover_observation"
		execSQL(t, db.writer, "ALTER TABLE public.receipt_cutover_observation RENAME TO saved_observation")
		missing := snapshot(t, db)
		if missing.empty(table) {
			t.Fatal("missing relation reported as an empty table")
		}
		execSQL(t, db.writer, "CREATE VIEW public.receipt_cutover_observation AS SELECT * FROM public.saved_observation")
		view := snapshot(t, db)
		if view.empty(table) || view[table] == missing[table] {
			t.Fatal("empty view indistinguishable from a table or missing relation")
		}
		missing.requireChanges(t, view, "catalog", "dependencies", table)
	})

	_, tip := migrationSource(t)
	for _, probe := range barrierProbes() {
		t.Run(probe.table, func(t *testing.T) {
			db := newFixture(t)
			args := seedProbes(t, db.writer, createOldRun(t, db.writer, "failed").ID, tip)
			table := pgx.Identifier{"public", probe.table}.Sanitize()
			barrier := pgx.Identifier{probe.table + "_inert"}.Sanitize()
			// The same SQLSTATE from a different constraint must not count.
			execSQL(t, db.writer, "ALTER TABLE "+table+" RENAME CONSTRAINT "+barrier+" TO other_check")
			_, err := db.writer.Exec(t.Context(), probe.insert, args)
			if !probe.rejected(err, "other_check") || probe.rejected(err, probe.table+"_inert") {
				t.Fatalf("%s must distinguish other_check from its inert barrier: %v", probe.table, err)
			}
			execSQL(t, db.writer, "ALTER TABLE "+table+" DROP CONSTRAINT other_check")
			before := snapshot(t, db)
			execSQL(t, db.writer, probe.insert, args)
			xmin := value[string](t, db.reader, "SELECT xmin::text FROM "+table)
			after := snapshot(t, db)
			if !before.empty(probe.table) || after.empty(probe.table) {
				t.Fatalf("%s insert at xmin %s did not change emptiness", probe.table, xmin)
			}
			before.requireChanges(t, after, probe.table)
			after.requireChanges(t, snapshot(t, db))
		})
	}
}
