package receiptcutover

import (
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

var recordCutover = flag.Bool("record-cutover", false, "refresh the selected cutover catalog references from new pgtest clones")

// scripts/test single -count=1 -run '^TestRecordCutover' ./backend/internal/receiptcutover/ -args -record-cutover
// Never take a candidate connection. Review the output against migration SQL
// before rebuilding the test binary (which embeds the previous reference).
func recordCatalog(t *testing.T, p catalogProjection, args ...any) {
	t.Helper()
	if !*recordCutover {
		return
	}
	db := newFixture(t)
	execSQL(t, db.reader, "SET search_path=pg_catalog, pg_temp; SET row_security=off")
	rows, err := p.read(t.Context(), db.reader, args...)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, row := range rows {
		lines = append(lines, fmt.Sprintf(`  {"section": %q, "value": %s}`, row.Section, row.Value))
	}
	document := "[\n" + strings.Join(lines, ",\n") + "\n]\n"
	if err := compareCatalog(document, rows); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgSrcDir, "catalog", p.name+".json"), []byte(document), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestRecordCutoverRelations(t *testing.T) {
	recordCatalog(t, relations, false)
}

func TestCutoverRelations(t *testing.T) {
	db := newFixture(t)
	c := db.writer
	execSQL(t, c, "SET search_path=pg_catalog, pg_temp; SET row_security=off")
	t.Log(value[string](t, c, `SELECT format('super=%s createdb=%s createrole=%s bypassrls=%s',
		rolsuper,rolcreatedb,rolcreaterole,rolbypassrls) FROM pg_roles WHERE rolname=current_user`))
	t.Run("pristine", func(t *testing.T) {
		start := time.Now()
		if err := relations.check(t.Context(), c, false); err != nil {
			t.Fatal(err)
		}
		t.Logf("relations=%s", time.Since(start))
		rows, err := relations.read(t.Context(), c, false)
		if err != nil {
			t.Fatal(err)
		}
		checkRelationInventory(t, rows)
		checkProjectionFields(t, rows)
	})
	t.Run("comparison", func(t *testing.T) { checkCatalogFailures(t, c) })
	for _, installed := range []bool{false, true} {
		name := "inert"
		if installed {
			name = "installed"
		}
		t.Run(name, func(t *testing.T) {
			execSQL(t, c, "BEGIN")
			defer execSQL(t, c, "ROLLBACK")
			if installed {
				// Only the catalog delta. No driver, data, or persistent changes.
				execSQL(t, c, `ALTER TABLE public.receipt_cutover_observation DROP CONSTRAINT receipt_cutover_observation_inert;
					ALTER TABLE public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_inert;
					CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.runs FOR EACH ROW
						EXECUTE FUNCTION public.fishhawk_track_run_terminal_clock()`)
			}
			if err := relations.check(t.Context(), c, installed); err != nil {
				t.Fatal(err)
			}
			t.Run("opposite-state", func(t *testing.T) {
				count := 185
				if installed {
					count = 181
				}
				requireCatalogError(t, relations.check(t.Context(), c, !installed),
					fmt.Sprintf("cutover relations: catalog row count %d, expected 183", count))
			})
			for _, tc := range relationDrifts(t, installed) {
				t.Run(tc.name, func(t *testing.T) {
					execSQL(t, c, "SAVEPOINT defect")
					defer execSQL(t, c, "ROLLBACK TO defect; RELEASE defect")
					execSQL(t, c, tc.ddl)
					if !value[bool](t, c, tc.witness) {
						t.Fatalf("%s not witnessed: %s", tc.name, tc.witness)
					}
					err := relations.check(t.Context(), c, installed)
					if tc.want == "" {
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					requireCatalogError(t, err, "cutover relations: "+tc.want)
				})
			}
		})
	}
}

// Independent of the recorder. See 0001 and 0133 for runs, 0137's ordered
// shape and dependency list, and clockCheck and cutoverCheck in postgres_test.
func checkRelationInventory(t *testing.T, rows []catalogRow) {
	t.Helper()
	counts := map[string]int{}
	var columns []string
	for _, row := range rows {
		counts[row.Section]++
		if row.Section == "column" || row.Section == "runs" {
			var col struct {
				Relname, Attname, Typname string
				Attnotnull                bool
			}
			if err := json.Unmarshal([]byte(row.Value), &col); err != nil {
				t.Fatal(err)
			}
			typ := col.Typname
			if !col.Attnotnull {
				typ += "?"
			}
			columns = append(columns, col.Relname+"."+col.Attname+":"+typ)
		}
	}
	// 139 edges include the three namespace links, three row and three
	// array links, two TOAST links and the statement guard. Do not DISTINCT
	// repeated predicate/key references or normal/automatic check edges.
	if !maps.Equal(counts, map[string]int{"relation": 4, "heap": 3, "type": 3, "column": 31, "runs": 3, "dependency": 139}) {
		t.Fatalf("unexpected relation inventory: %v", counts)
	}
	var want []string
	for _, table := range []struct{ name, columns string }{
		{"operator_action_receipts", `id:uuid decided_at:timestamptz caller_account_id:uuid? idempotency_key:text?
			target_run_id:uuid verb:text actor_kind:text actor_subject:text head_at_decision:text? fingerprint_version:int4
			payload_fingerprint:bytea audit_entry_id:uuid audit_sequence:int8 target_stage_id:uuid? result_run_id:uuid?
			disposition:text result_state:text? refusal_code:text? dispatch_attempt_id:uuid? outcome:text
			unknown_effect:text? unknown_since:timestamptz?`},
		{"receipt_cutover_observation", `singleton:bool database_service:text migration_version:int8 observation_id:uuid
			observed_at:timestamptz backend_pid:int4 backend_start:timestamptz`},
		{"run_terminal_clocks", "run_id:uuid terminal_since:timestamptz"},
		{"runs", "id:uuid repository_id:uuid? state:text"},
	} {
		for _, col := range strings.Fields(table.columns) {
			want = append(want, table.name+"."+col)
		}
	}
	if !slices.Equal(columns, want) {
		t.Fatalf("columns disagree with migrations: %v", columns)
	}
}

// Some fields (for example the reverse array link) cannot be changed
// independently by DDL. Replace just that token in an otherwise real row,
// retaining the original spacing, order, multiplicity and all other rows.
func checkProjectionFields(t *testing.T, rows []catalogRow) {
	t.Helper()
	seen := map[string]bool{}
	for i, row := range rows {
		if seen[row.Section] {
			continue
		}
		seen[row.Section] = true
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(row.Value), &fields); err != nil {
			t.Fatal(err)
		}
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			t.Run(row.Section+"/"+key, func(t *testing.T) {
				changed := slices.Clone(rows)
				prefix := fmt.Sprintf("%q: ", key)
				changed[i].Value = strings.Replace(row.Value, prefix+string(fields[key]), prefix+"null", 1)
				if changed[i] == row || !json.Valid([]byte(changed[i].Value)) {
					t.Fatal("expected one changed JSON value")
				}
				requireCatalogError(t, compareCatalog(relationReference, changed),
					fmt.Sprintf("catalog mismatch at %s row %d", row.Section, i+1))
			})
		}
	}
}

func requireCatalogError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func checkCatalogFailures(t *testing.T, c *pgx.Conn) {
	t.Helper()
	const reference = `[{"section":"a","value":{"x":1}},{"section":"b","value":{"x":2}}]`
	a, b := catalogRow{"a", `{"x":1}`}, catalogRow{"b", `{"x":2}`}
	for _, tc := range []struct {
		name, ref string
		rows      []catalogRow
		want      string
	}{
		{"invalid", "[", nil, "invalid catalog reference"},
		{"null-reference", "null", nil, "invalid catalog reference"},
		{"empty-reference", "[]", nil, "invalid catalog reference"},
		{"empty-section", `[{"section":"","value":{}}]`, []catalogRow{{"", "{}"}}, "invalid catalog reference at row 1"},
		{"missing-value", `[{"section":"a"}]`, []catalogRow{{"a", ""}}, "invalid catalog reference at row 1"},
		{"null-value", `[{"section":"a","value":null}]`, []catalogRow{{"a", "null"}}, "invalid catalog reference at row 1"},
		{"missing", reference, []catalogRow{a}, "catalog row count 1, expected 2"},
		{"extra", reference, []catalogRow{a, b, b}, "catalog row count 3, expected 2"},
		{"reordered", reference, []catalogRow{b, a}, "catalog mismatch at a row 1"},
		{"duplicate", reference, []catalogRow{a, a}, "catalog mismatch at b row 2"},
		{"section", reference, []catalogRow{a, {"a", b.Value}}, "catalog mismatch at b row 2"},
		{"malformed", reference, []catalogRow{a, {"b", "{"}}, "catalog mismatch at b row 2"},
		{"changed", reference, []catalogRow{a, {"b", a.Value}}, "catalog mismatch at b row 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireCatalogError(t, compareCatalog(tc.ref, tc.rows), tc.want)
		})
	}
	for _, tc := range []struct{ name, query, want string }{
		{"query", "SELECT FROM pg_catalog.absent_cutover_probe", "catalog query failed"},
		{"null-section", "SELECT NULL::text,'{}'", "unreadable catalog rows"},
		{"null-item", "SELECT 'a',NULL::text", "unreadable catalog rows"},
		{"extra-field", "SELECT 'a','{}',1", "unreadable catalog rows"},
		{"missing-field", "SELECT 'a'", "unreadable catalog rows"},
		{"empty", "SELECT 'a','{}' WHERE false", "catalog row count 0, expected 2"},
		{"late-error", `SELECT 'a', (1/(2-i))::text FROM generate_series(1,2) i`, "unreadable catalog rows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := catalogProjection{"probe", tc.query, reference}
			if tc.name != "empty" {
				// A failed read must not publish even a partial projection
				// to the recorder, independently of the later count check.
				rows, err := p.read(t.Context(), c)
				requireCatalogError(t, err, tc.want)
				if len(rows) != 0 {
					t.Fatalf("published %d rows on read failure", len(rows))
				}
			}
			requireCatalogError(t, p.check(t.Context(), c), "cutover probe: "+tc.want)
		})
	}
}

// Adapted from postgres/{operator_receipt,run_terminal_clock,receipt_cutover}_down_test.go.
// Each witness reads the catalog directly before the comparison. All role
// changes, including membership, are confined to the same savepoint.
type relationDrift struct {
	name, ddl, witness, want string
}

func relationDrifts(t *testing.T, installed bool) []relationDrift {
	t.Helper()
	const (
		clock       = "public.run_terminal_clocks"
		alter       = "ALTER TABLE " + clock + " "
		rel         = " FROM pg_class WHERE oid='public.run_terminal_clocks'::regclass"
		attr        = " FROM pg_attribute WHERE attrelid='public.run_terminal_clocks'::regclass AND attnum="
		stamp       = alter + "ALTER COLUMN terminal_since "
		observation = "public.receipt_cutover_observation"
		obs         = "ALTER TABLE " + observation + " "
		obsAttr     = " FROM pg_attribute WHERE attrelid='public.receipt_cutover_observation'::regclass AND attnum="
		runs        = "ALTER TABLE public.runs "
		runAttr     = " FROM pg_attribute WHERE attrelid='public.runs'::regclass AND attname="
		heap        = "catalog mismatch at heap row 173"
		relation    = "catalog mismatch at relation row 176"
		column      = "catalog mismatch at column row 31"
	)
	count := func(delta int) string {
		return fmt.Sprintf("catalog row count %d, expected 183", 183+delta)
	}
	role := pgx.Identifier{"Cutover.owner-" + uuid.NewString()}.Sanitize()
	owner := "CREATE ROLE " + role + " NOLOGIN; GRANT " + role + " TO CURRENT_USER WITH INHERIT TRUE, SET TRUE; " +
		"GRANT CREATE ON SCHEMA public TO " + role + "; "
	// PG16 cannot reorder columns or add a stored expression in-place.
	files, _ := migrationSource(t)
	rebuild := func(old, replacement string) string {
		sql := string(files["0139_receipt_cutover_observation.up.sql"].Data)
		ddl := "DROP TABLE " + observation + "; DROP FUNCTION public.fishhawk_reject_cutover_observation_change(); " +
			strings.Replace(sql, old, replacement, 1)
		if installed {
			ddl += obs + "DROP CONSTRAINT receipt_cutover_observation_inert"
		}
		return ddl
	}
	missing := -13
	if installed {
		missing++ // The missing table no longer included the inert edge.
	}
	return []relationDrift{
		{"missing", "DROP TABLE " + clock, "SELECT to_regclass('public.run_terminal_clocks') IS NULL", count(missing)},
		{"replaced", "DROP TABLE " + clock + "; CREATE VIEW " + clock + " AS SELECT NULL::uuid AS run_id WHERE false",
			`SELECT relkind='v' AND (SELECT count(*)=1 FROM pg_depend WHERE classid='pg_rewrite'::regclass
				AND refclassid='pg_class'::regclass AND refobjid='public.run_terminal_clocks'::regclass)` + rel, count(missing + 8)},
		{"extra-relation", "CREATE SEQUENCE public.extra OWNED BY public.run_terminal_clocks.terminal_since",
			`SELECT count(*)=1 FROM pg_depend WHERE classid='pg_class'::regclass AND objid='public.extra'::regclass
			AND refclassid='pg_class'::regclass AND refobjid='public.run_terminal_clocks'::regclass AND refobjsubid=2 AND deptype='a'`, count(1)},
		{"parent", "CREATE TABLE public.extra () INHERITS (public.run_terminal_clocks)",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhparent='public.run_terminal_clocks'::regclass", count(1)},
		{"child", "CREATE TABLE public.extra (); " + alter + "INHERIT public.extra",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhrelid='public.run_terminal_clocks'::regclass", count(1)},
		{"unlogged", alter + "SET UNLOGGED", "SELECT relpersistence='u'" + rel, relation},
		{"typed", "CREATE TYPE public.extra AS (run_id uuid,terminal_since timestamptz); " + alter + "OF public.extra",
			"SELECT reloftype='public.extra'::regtype" + rel, count(1)},
		{"array", alter + "RENAME TO moved; CREATE TYPE public._run_terminal_clocks AS ENUM ('occupied'); ALTER TABLE public.moved RENAME TO run_terminal_clocks",
			`SELECT a.typname<>'_run_terminal_clocks' FROM pg_type r JOIN pg_type a ON a.oid=r.typarray
			WHERE r.typrelid='public.run_terminal_clocks'::regclass`, "catalog mismatch at dependency row 170"},
		{"owner", owner + alter + "OWNER TO " + role, "SELECT pg_get_userbyid(relowner)<>current_user" + rel, relation},
		{"filtered-owner", owner + alter + "OWNER TO " + role + "; " + obs + "OWNER TO " + role +
			"; ALTER TABLE public.operator_action_receipts OWNER TO " + role + "; " + runs + "OWNER TO " + role + "; SET LOCAL ROLE " + role,
			`SELECT count(*)=3 AND bool_and(pg_get_userbyid(relowner)=current_user AND row_security_active(oid))
			 FROM pg_class WHERE oid IN ('public.run_terminal_clocks'::regclass, 'public.receipt_cutover_observation'::regclass,
			 'public.operator_action_receipts'::regclass)`, "catalog mismatch at heap row 171"},
		{"added", alter + "ADD COLUMN extra int", "SELECT attname='extra'" + attr + "3", count(1)},
		{"renamed", alter + "RENAME terminal_since TO other_time", "SELECT attname='other_time'" + attr + "2", column},
		{"dropped", alter + "ADD COLUMN extra int; " + alter + "DROP COLUMN extra", "SELECT attisdropped" + attr + "3", count(1)},
		{"missing-value", alter + "ADD COLUMN extra int DEFAULT 1; " + alter + "ALTER COLUMN extra DROP DEFAULT",
			"SELECT atthasmissing AND attmissingval IS NOT NULL AND NOT atthasdef" + attr + "3", count(1)},
		{"order", rebuild("backend_pid integer NOT NULL,\n    backend_start timestamptz NOT NULL",
			"backend_start timestamptz NOT NULL,\n    backend_pid integer NOT NULL"),
			"SELECT attname='backend_start'" + obsAttr + "6", "catalog mismatch at column row 28"},
		{"type", stamp + "TYPE timestamp", "SELECT atttypid='timestamp'::regtype" + attr + "2", column},
		{"precision", stamp + "TYPE timestamptz(3)", "SELECT atttypmod=3" + attr + "2", column},
		{"nullable", stamp + "DROP NOT NULL", "SELECT NOT attnotnull" + attr + "2", column},
		{"default", stamp + "SET DEFAULT now()", "SELECT atthasdef" + attr + "2", count(1)},
		{"identity", obs + "ALTER COLUMN backend_pid ADD GENERATED ALWAYS AS IDENTITY",
			"SELECT attidentity='a'" + obsAttr + "6", count(1)},
		{"generated", rebuild("backend_pid integer NOT NULL", "backend_pid integer GENERATED ALWAYS AS (1) STORED NOT NULL"),
			"SELECT attgenerated='s'" + obsAttr + "6", count(1)},
		{"collation", obs + `ALTER COLUMN database_service TYPE text COLLATE "C"`,
			`SELECT attcollation='"C"'::regcollation` + obsAttr + "2", "catalog mismatch at column row 24"},
		{"owner-loss", "REVOKE TRUNCATE ON " + clock + " FROM CURRENT_USER",
			"SELECT relacl IS NOT NULL AND NOT EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee=relowner AND privilege_type='TRUNCATE')" + rel, heap},
		{"table-leak", "GRANT SELECT ON " + clock + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee=0 AND privilege_type='SELECT')" + rel, heap},
		{"column-leak", "GRANT SELECT(terminal_since) ON " + clock + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(attacl) WHERE grantee=0 AND privilege_type='SELECT')" + attr + "2", column},
		{"disabled", alter + "DISABLE ROW LEVEL SECURITY", "SELECT NOT relrowsecurity AND relforcerowsecurity" + rel, heap},
		{"no-force", alter + "NO FORCE ROW LEVEL SECURITY", "SELECT relrowsecurity AND NOT relforcerowsecurity" + rel, heap},
		{"policy", "CREATE POLICY extra ON " + clock + " USING(false)",
			"SELECT count(*)=1 FROM pg_policy WHERE polrelid='public.run_terminal_clocks'::regclass", count(1)},
		{"rule", "CREATE RULE extra AS ON DELETE TO " + clock + " DO INSTEAD NOTHING",
			`SELECT count(DISTINCT r.oid)=1 AND count(*)=2 FROM pg_rewrite r JOIN pg_depend d
				ON d.classid='pg_rewrite'::regclass AND d.objid=r.oid AND d.refclassid='pg_class'::regclass AND d.refobjid=r.ev_class
				WHERE r.ev_class='public.run_terminal_clocks'::regclass AND r.rulename='extra'`, count(2)},
		{"view-dependency", "CREATE VIEW public.extra AS SELECT run_id FROM " + clock,
			`SELECT count(*)=1 FROM pg_depend WHERE classid='pg_rewrite'::regclass AND refclassid='pg_class'::regclass
			AND refobjid='public.run_terminal_clocks'::regclass AND refobjsubid=1 AND deptype='n'`, count(1)},
		{"row-dependency", "CREATE TABLE public.extra (item public.run_terminal_clocks)",
			`SELECT count(*)=1 FROM pg_depend WHERE classid='pg_class'::regclass AND objid='public.extra'::regclass
			AND refclassid='pg_type'::regclass AND refobjid='public.run_terminal_clocks'::regtype`, count(1)},
		{"array-dependency", "CREATE TABLE public.extra (items public.run_terminal_clocks[])",
			`SELECT count(*)=1 FROM pg_depend WHERE classid='pg_class'::regclass AND objid='public.extra'::regclass
			AND refclassid='pg_type'::regclass AND refobjid='public.run_terminal_clocks[]'::regtype`, count(1)},
		{"repeated-edge", `DROP INDEX public.operator_action_receipts_attempt_idx;
			CREATE UNIQUE INDEX operator_action_receipts_attempt_idx ON public.operator_action_receipts(dispatch_attempt_id)`,
			`SELECT count(*)=1 FROM pg_depend WHERE classid='pg_class'::regclass AND objid='public.operator_action_receipts_attempt_idx'::regclass
			AND refclassid='pg_class'::regclass AND refobjid='public.operator_action_receipts'::regclass AND refobjsubid=19`, count(-1)},
		{"receipt-barrier", "ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_inert",
			`SELECT count(*)=0 FROM pg_constraint WHERE conrelid='public.operator_action_receipts'::regclass
			AND conname='operator_action_receipts_inert'`, count(-1)},
		{"runs-owner", owner + runs + "OWNER TO " + role,
			"SELECT pg_get_userbyid(relowner)<>current_user FROM pg_class WHERE oid='public.runs'::regclass", "catalog mismatch at relation row 177"},
		{"runs-id", runs + "RENAME id TO other_id", "SELECT atttypid='uuid'::regtype" + runAttr + "'other_id'", count(-1)},
		{"runs-type", runs + "ALTER COLUMN state TYPE varchar", "SELECT atttypid='varchar'::regtype" + runAttr + "'state'", "catalog mismatch at runs row 180"},
		{"runs-state", runs + "ALTER COLUMN state DROP NOT NULL", "SELECT NOT attnotnull" + runAttr + "'state'", "catalog mismatch at runs row 180"},
		{"runs-repository", runs + "ALTER COLUMN repository_id SET NOT NULL", "SELECT attnotnull" + runAttr + "'repository_id'", "catalog mismatch at runs row 179"},
		{"unrelated-runs-column", runs + "ADD COLUMN extra text DEFAULT 'allowed'", "SELECT atthasdef" + runAttr + "'extra'", ""},
	}
}
