package receiptcutover

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRecordCutoverKeys(t *testing.T) {
	recordCatalog(t, keys, false)
}

func TestCutoverKeys(t *testing.T) {
	c := newFixture(t).writer
	execSQL(t, c, "SET search_path=pg_catalog, pg_temp; SET row_security=off")
	t.Log(value[string](t, c, `SELECT format('super=%s createdb=%s createrole=%s bypassrls=%s',
		rolsuper,rolcreatedb,rolcreaterole,rolbypassrls) FROM pg_roles WHERE rolname=current_user`))
	for _, installed := range []bool{false, true} {
		state, opposite := "inert", 76
		if installed {
			state, opposite = "installed", 72
		}
		t.Run(state, func(t *testing.T) {
			execSQL(t, c, "BEGIN")
			defer execSQL(t, c, "ROLLBACK")
			if installed {
				execSQL(t, c, `ALTER TABLE public.receipt_cutover_observation DROP CONSTRAINT receipt_cutover_observation_inert;
					ALTER TABLE public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_inert;
					CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.runs FOR EACH ROW
						EXECUTE FUNCTION public.fishhawk_track_run_terminal_clock()`)
			}
			t.Run("pristine", func(t *testing.T) {
				start := time.Now()
				if err := keys.check(t.Context(), c, installed); err != nil {
					t.Fatal(err)
				}
				t.Logf("keys=%s", time.Since(start))
				rows, err := keys.read(t.Context(), c, installed)
				if err != nil {
					t.Fatal(err)
				}
				checkRIMultiplicity(t, keys, rows, keyCount)
				checkKeyInventory(t, rows)
				checkKeyFields(t, rows)
			})
			t.Run("opposite-state", func(t *testing.T) {
				requireCatalogError(t, keys.check(t.Context(), c, !installed),
					fmt.Sprintf("cutover keys: catalog row count %d, expected 74", opposite))
			})
			for _, tc := range keyDrifts(installed) {
				t.Run(tc.name, func(t *testing.T) {
					execSQL(t, c, "SAVEPOINT defect")
					defer execSQL(t, c, "ROLLBACK TO defect; RELEASE defect")
					execSQL(t, c, tc.ddl)
					if !value[bool](t, c, tc.witness) {
						t.Fatalf("%s not witnessed: %s", tc.name, tc.witness)
					}
					err := keys.check(t.Context(), c, installed)
					if tc.want != "" {
						requireCatalogError(t, err, "cutover keys: "+tc.want)
					} else if err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

const (
	keyReceipts    = "operator_action_receipts"
	keyClocks      = "run_terminal_clocks"
	keyObservation = "receipt_cutover_observation"
)

// Independent of the recorder. See 0137–0139 up, opCatConstraints,
// opCatIndexes, clockCheck and cutoverCheck in postgres_test.
var keyFKs = []struct {
	name, child, parent, action string
	childRow, parentRow         int
}{
	{keyReceipts + "_audit_entry_id_fkey", keyReceipts, "audit_entries", "restrict", 60, 62},
	{keyReceipts + "_caller_account_id_fkey", keyReceipts, "accounts", "restrict", 64, 66},
	{keyReceipts + "_target_run_id_fkey", keyReceipts, "runs", "cascade", 70, 68},
	{keyClocks + "_run_id_fkey", keyClocks, "runs", "cascade", 74, 72},
}

func checkKeyInventory(t *testing.T, rows []catalogRow) {
	t.Helper()
	counts := map[string]int{}
	var triggers, want []string
	for _, row := range rows {
		var v struct {
			Conname, Contype, Relation, Peer, Routine string
			Tgtype                                    int
			Indisvalid, Indisready, Indislive         bool
		}
		if err := json.Unmarshal([]byte(row.Value), &v); err != nil {
			t.Fatal(err)
		}
		switch row.Section {
		case "constraint":
			counts[v.Relation+"."+v.Contype]++
		case "index":
			if !v.Indisvalid || !v.Indisready || !v.Indislive {
				t.Fatalf("expected valid, ready, live index: %s", row.Value)
			}
			counts[v.Relation+".index"]++
		case "ri":
			triggers = append(triggers, fmt.Sprintf("%s %s %s %d %s", v.Conname, v.Relation, v.Peer, v.Tgtype, v.Routine))
		default:
			counts[row.Section]++
		}
	}
	if !maps.Equal(counts, map[string]int{
		"public.operator_action_receipts.c": 26, "public.operator_action_receipts.p": 1,
		"public.operator_action_receipts.f": 3, "public.operator_action_receipts.index": 6,
		"public.run_terminal_clocks.c": 2, "public.run_terminal_clocks.p": 1,
		"public.run_terminal_clocks.f": 1, "public.run_terminal_clocks.index": 1,
		"public.receipt_cutover_observation.c": 8, "public.receipt_cutover_observation.p": 1,
		"public.receipt_cutover_observation.index": 1, "binding": 7,
	}) {
		t.Fatalf("key inventory disagrees with migrations: %v", counts)
	}
	for _, fk := range keyFKs {
		child := fk.name + " public." + fk.child + " public." + fk.parent
		parent := fk.name + " public." + fk.parent + " public." + fk.child
		want = append(want, child+` 5 "RI_FKey_check_ins"()`, child+` 17 "RI_FKey_check_upd"()`,
			parent+` 9 "RI_FKey_`+fk.action+`_del"()`, parent+` 17 "RI_FKey_noaction_upd"()`)
	}
	slices.Sort(want)
	slices.Sort(triggers)
	if !slices.Equal(triggers, want) {
		t.Fatalf("RI inventory disagrees with migrations: %v", triggers)
	}
}

// PG16 couples several fields (e.g. index readiness and validity) and
// requires superuser to disable an RI trigger. Change one token of the
// live projection instead, including each end of each FK on both profiles.
func checkKeyFields(t *testing.T, rows []catalogRow) {
	t.Helper()
	seen := map[string]bool{}
	for i, row := range rows {
		if seen[row.Section] && row.Section != "ri" {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(row.Value), &fields); err != nil {
			t.Fatal(err)
		}
		for _, field := range slices.Sorted(maps.Keys(fields)) {
			if seen[row.Section] && field != "key_matches" && field != "tgenabled" && field != "peer" && field != "routine" {
				continue
			}
			t.Run(fmt.Sprintf("%s-%d/%s", row.Section, i+1, field), func(t *testing.T) {
				changed := slices.Clone(rows)
				prefix := fmt.Sprintf("%q: ", field)
				old, replacement := string(fields[field]), "null"
				switch old {
				case "true":
					replacement = "false"
				case "false", "null":
					replacement = "true"
				case `"O"`:
					replacement = `"D"`
				}
				switch field {
				case "peer":
					replacement = `"public.decoy"`
				case "routine":
					replacement = `"fishhawk_set_updated_at()"`
				}
				changed[i].Value = strings.Replace(row.Value, prefix+old, prefix+replacement, 1)
				if changed[i] == row || !json.Valid([]byte(changed[i].Value)) {
					t.Fatal("expected one changed key field")
				}
				requireCatalogError(t, compareCatalog(keyReference, changed),
					keyMismatch(row.Section, i+1))
			})
		}
		seen[row.Section] = true
	}
}

// PG16 generates RI triggers in pairs. Exercise a single missing or
// duplicated projected row without modifying system catalogs.
func checkRIMultiplicity(t *testing.T, p catalogProjection, rows []catalogRow, count func(int) string) {
	t.Helper()
	i := slices.IndexFunc(rows, func(r catalogRow) bool { return r.Section == "ri" })
	t.Run("ri-missing", func(t *testing.T) {
		requireCatalogError(t, compareCatalog(p.reference, slices.Delete(slices.Clone(rows), i, i+1)), count(-1))
	})
	t.Run("ri-duplicate", func(t *testing.T) {
		requireCatalogError(t, compareCatalog(p.reference, slices.Insert(slices.Clone(rows), i, rows[i])), count(1))
	})
}

// Rebuild the two runs FKs in reverse migration order. The new trigger
// OIDs must not enter either reference.
var reorderedFKs = relationDrift{"ri-recreated",
	`ALTER TABLE public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_run_id_fkey,
		ADD CONSTRAINT run_terminal_clocks_run_id_fkey FOREIGN KEY(run_id) REFERENCES public.runs(id) ON DELETE CASCADE;
	ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_target_run_id_fkey,
		ADD CONSTRAINT operator_action_receipts_target_run_id_fkey FOREIGN KEY(target_run_id) REFERENCES public.runs(id) ON DELETE CASCADE`,
	`SELECT a.oid < b.oid FROM pg_constraint a, pg_constraint b
	 WHERE a.conname='run_terminal_clocks_run_id_fkey' AND b.conname='operator_action_receipts_target_run_id_fkey'`, ""}

func keyCount(delta int) string {
	return fmt.Sprintf("catalog row count %d, expected 74", 74+delta)
}

func keyMismatch(section string, row int) string {
	return fmt.Sprintf("catalog mismatch at %s row %d", section, row)
}

// Keep the SQL and witness together for use through the driver as well.
// Each case runs on an otherwise pristine state in its own savepoint.
func keyDrifts(installed bool) []relationDrift {
	cases := []relationDrift{
		{"unrelated-runs-column", "ALTER TABLE public.runs ADD COLUMN extra text",
			"SELECT atttypid='text'::regtype FROM pg_attribute WHERE attrelid='public.runs'::regclass AND attname='extra'", ""},
	}
	for _, b := range []struct {
		table string
		row   int
	}{
		{keyReceipts, 21}, {keyObservation, 39}, {keyClocks, 48},
	} {
		name := b.table + "_inert"
		alter := "ALTER TABLE public." + b.table + " "
		drop := alter + "DROP CONSTRAINT " + name
		add := alter + "ADD CONSTRAINT " + name
		where := " FROM pg_constraint WHERE conrelid='public." + b.table + "'::regclass AND conname='" + name + "'"
		if installed && b.table != keyReceipts {
			cases = append(cases, relationDrift{name + "/survived", add + " CHECK(false)",
				"SELECT convalidated AND pg_get_expr(conbin,conrelid)='false'" + where, keyCount(1)})
			continue
		}
		replace := drop + "; " + add
		mismatch := keyMismatch("constraint", b.row)
		cases = append(cases,
			relationDrift{name + "/missing", drop, "SELECT NOT EXISTS(SELECT" + where + ")", keyCount(-1)},
			relationDrift{name + "/renamed", alter + "RENAME CONSTRAINT " + name + " TO " + name + "2",
				"SELECT pg_get_expr(conbin,conrelid)='false' FROM pg_constraint WHERE conname='" + name + "2'", mismatch},
			relationDrift{name + "/decoy", drop + "; CREATE TABLE public.decoy(CONSTRAINT " + name + " CHECK(false))",
				"SELECT conrelid='public.decoy'::regclass AND pg_get_expr(conbin,conrelid)='false' FROM pg_constraint WHERE conname='" + name + "'", keyCount(-1)},
			relationDrift{name + "/true", replace + " CHECK(true)", "SELECT convalidated AND pg_get_expr(conbin,conrelid)='true'" + where, mismatch},
			relationDrift{name + "/unvalidated", replace + " CHECK(false) NOT VALID", "SELECT NOT convalidated AND pg_get_expr(conbin,conrelid)='false'" + where, mismatch},
			relationDrift{name + "/no-inherit", replace + " CHECK(false) NO INHERIT", "SELECT connoinherit AND pg_get_expr(conbin,conrelid)='false'" + where, mismatch})
	}
	cases = append(cases, valueCheckDrifts()...)
	cases = append(cases, primaryKeyDrifts()...)
	cases = append(cases, foreignKeyDrifts()...)
	return append(cases, indexDrifts()...)
}

func valueCheckDrifts() []relationDrift {
	var cases []relationDrift
	for _, v := range []struct {
		table, suffix, column string
		row                   int
	}{
		{keyReceipts, "actor_kind", "actor_kind", 8}, {keyReceipts, "actor_subject", "actor_subject", 9},
		{keyReceipts, "attempt", "dispatch_attempt_id", 10}, {keyReceipts, "attempt_id", "dispatch_attempt_id", 11},
		{keyReceipts, "audit", "audit_entry_id", 12}, {keyReceipts, "caller", "caller_account_id", 14},
		{keyReceipts, "decided", "decided_at", 16}, {keyReceipts, "disposition", "disposition", 17},
		{keyReceipts, "fingerprint", "payload_fingerprint", 18}, {keyReceipts, "head", "head_at_decision", 19},
		{keyReceipts, "id", "id", 20}, {keyReceipts, "key", "idempotency_key", 22}, {keyReceipts, "outcome", "outcome", 23},
		{keyReceipts, "queue", "disposition", 25}, {keyReceipts, "refusal", "refusal_code", 26},
		{keyReceipts, "result", "result_run_id", 27}, {keyReceipts, "result_id", "result_run_id", 28},
		{keyReceipts, "sequence", "audit_sequence", 29}, {keyReceipts, "stage", "target_stage_id", 30},
		{keyReceipts, "stage_id", "target_stage_id", 31}, {keyReceipts, "state", "result_state", 32},
		{keyReceipts, "target", "target_run_id", 33}, {keyReceipts, "transition", "result_state", 35},
		{keyReceipts, "verb", "verb", 36}, {keyReceipts, "version", "fingerprint_version", 37},
		{keyObservation, "id", "observation_id", 38}, {keyObservation, "instant", "observed_at", 40},
		{keyObservation, "pid", "backend_pid", 41}, {keyObservation, "service", "database_service", 43},
		{keyObservation, "singleton", "singleton", 44}, {keyObservation, "start", "backend_start", 45},
		{keyObservation, "version", "migration_version", 46}, {keyClocks, "finite", "terminal_since", 47},
	} {
		name := v.table + "_" + v.suffix
		drop := "ALTER TABLE public." + v.table + " DROP CONSTRAINT " + name
		where := " FROM pg_constraint WHERE conrelid='public." + v.table + "'::regclass AND conname='" + name + "'"
		cases = append(cases,
			relationDrift{name + "/missing", drop, "SELECT NOT EXISTS(SELECT" + where + ")", keyCount(-1)},
			relationDrift{name + "/changed", drop + ", ADD CONSTRAINT " + name + " CHECK (" + v.column + " IS NOT NULL)",
				"SELECT convalidated AND pg_get_expr(conbin,conrelid)='(" + v.column + " IS NOT NULL)'" + where, keyMismatch("constraint", v.row)})
	}
	const (
		singleton = `ALTER TABLE public.receipt_cutover_observation DROP CONSTRAINT receipt_cutover_observation_singleton,
			ADD CONSTRAINT receipt_cutover_observation_singleton CHECK(singleton IS TRUE) `
		where = " FROM pg_constraint WHERE conrelid='public.receipt_cutover_observation'::regclass AND conname='receipt_cutover_observation_singleton'"
	)
	return append(cases,
		relationDrift{"singleton-unvalidated", singleton + "NOT VALID", "SELECT NOT convalidated" + where, keyMismatch("constraint", 44)},
		relationDrift{"singleton-no-inherit", singleton + "NO INHERIT", "SELECT connoinherit" + where, keyMismatch("constraint", 44)},
		relationDrift{"wrong-check-column", `ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_target,
			ADD CONSTRAINT operator_action_receipts_target CHECK(id <> '00000000-0000-0000-0000-000000000000')`,
			"SELECT conkey::text='{1}' FROM pg_constraint WHERE conname='operator_action_receipts_target'", keyMismatch("constraint", 33)},
		relationDrift{"extra-check", "ALTER TABLE public.run_terminal_clocks ADD CONSTRAINT extra CHECK(run_id IS NOT NULL)",
			"SELECT conkey::text='{1}' FROM pg_constraint WHERE conrelid='public.run_terminal_clocks'::regclass AND conname='extra'", keyCount(1)})
}

func primaryKeyDrifts() []relationDrift {
	var cases []relationDrift
	for _, pk := range []struct {
		table, col, other string
		row               int
	}{
		{keyReceipts, "id", "target_run_id", 24},
		{keyObservation, "singleton", "backend_pid", 42},
		{keyClocks, "run_id", "terminal_since", 49},
	} {
		name := pk.table + "_pkey"
		drop := "ALTER TABLE public." + pk.table + " DROP CONSTRAINT " + name
		replace := drop + ", ADD CONSTRAINT " + name + " PRIMARY KEY ("
		where := " FROM pg_constraint WHERE conrelid='public." + pk.table + "'::regclass AND contype='p'"
		cases = append(cases,
			relationDrift{name + "/missing", drop, "SELECT NOT EXISTS(SELECT" + where + ")", keyCount(-3)},
			relationDrift{name + "/column", replace + pk.other + ")", "SELECT pg_get_constraintdef(oid)='PRIMARY KEY (" + pk.other + ")'" + where, keyMismatch("constraint", pk.row)},
			relationDrift{name + "/include", replace + pk.col + ") INCLUDE (" + pk.other + ")",
				"SELECT indnkeyatts=1 AND indnatts=2 FROM pg_index WHERE indexrelid='public." + name + "'::regclass", keyMismatch("constraint", pk.row)},
			relationDrift{name + "/deferred", replace + pk.col + ") DEFERRABLE INITIALLY DEFERRED",
				`SELECT condeferrable AND condeferred AND (SELECT count(*)=1 FROM pg_trigger t
					WHERE t.tgconstraint=pg_constraint.oid AND t.tgisinternal AND t.tginitdeferred)` + where, keyCount(1)})
	}
	return cases
}

func foreignKeyDrifts() []relationDrift {
	const (
		clockAlter = "ALTER TABLE public.run_terminal_clocks "
		fk         = "run_terminal_clocks_run_id_fkey"
		drop       = clockAlter + "DROP CONSTRAINT " + fk
		replace    = drop + ", ADD CONSTRAINT " + fk + " FOREIGN KEY(run_id) REFERENCES public."
		where      = " FROM pg_constraint WHERE conrelid='public.run_terminal_clocks'::regclass AND contype='f'"
		target     = `ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_target_run_id_fkey,
			ADD CONSTRAINT operator_action_receipts_target_run_id_fkey FOREIGN KEY(target_run_id) REFERENCES public.`
		targetWhere = " FROM pg_constraint WHERE conname='operator_action_receipts_target_run_id_fkey'"
	)
	cases := []relationDrift{
		{"fk-parent", replace + "accounts(id) ON DELETE CASCADE", "SELECT confrelid='public.accounts'::regclass" + where, keyMismatch("binding", 7)},
		{"fk-column", "ALTER TABLE public.runs ADD COLUMN other_id uuid UNIQUE; " + replace + "runs(other_id) ON DELETE CASCADE",
			"SELECT confkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=confrelid AND attname='other_id')]" + where, keyMismatch("binding", 7)},
		{"fk-delete", replace + "runs(id) ON DELETE RESTRICT", "SELECT confdeltype='r'" + where, keyMismatch("binding", 7)},
		{"fk-update", replace + "runs(id) ON DELETE CASCADE ON UPDATE CASCADE", "SELECT confupdtype='c'" + where, keyMismatch("binding", 7)},
		{"fk-match", replace + "runs(id) MATCH FULL ON DELETE CASCADE", "SELECT confmatchtype='f'" + where, keyMismatch("binding", 7)},
		{"fk-validation", replace + "runs(id) ON DELETE CASCADE NOT VALID", "SELECT NOT convalidated" + where, keyMismatch("constraint", 50)},
		{"fk-absent", drop, "SELECT NOT EXISTS(SELECT" + where + ") AND NOT EXISTS(SELECT FROM pg_trigger WHERE 'public.run_terminal_clocks'::regclass IN (tgrelid,tgconstrrelid))", keyCount(-6)},
		{"fk-deferrable", clockAlter + "ALTER CONSTRAINT " + fk + " DEFERRABLE", "SELECT condeferrable AND NOT condeferred" + where, keyMismatch("constraint", 50)},
		{"fk-deferred", clockAlter + "ALTER CONSTRAINT " + fk + " DEFERRABLE INITIALLY DEFERRED", "SELECT condeferrable AND condeferred" + where, keyMismatch("constraint", 50)},
		{"receipt-fk-parent", target + "accounts(id) ON DELETE CASCADE", "SELECT confrelid='public.accounts'::regclass" + targetWhere, keyMismatch("binding", 4)},
		{"receipt-fk-column", "ALTER TABLE public.runs ADD COLUMN other_id uuid UNIQUE; " + target + "runs(other_id) ON DELETE CASCADE",
			"SELECT confkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=confrelid AND attname='other_id')]" + targetWhere, keyMismatch("binding", 4)},
		{"receipt-fk-child", `ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_target_run_id_fkey,
			ADD CONSTRAINT operator_action_receipts_target_run_id_fkey FOREIGN KEY(result_run_id) REFERENCES public.runs(id) ON DELETE CASCADE`,
			"SELECT conkey::text='{15}'" + targetWhere, keyMismatch("constraint", 34)},
		{"receipt-fk-delete", target + "runs(id) ON DELETE RESTRICT", "SELECT confdeltype='r'" + targetWhere, keyMismatch("binding", 4)},
		{"fk-incoming", "CREATE TABLE public.extra(id uuid REFERENCES public.run_terminal_clocks(run_id))",
			"SELECT confrelid='public.run_terminal_clocks'::regclass FROM pg_constraint WHERE conrelid='public.extra'::regclass", keyCount(6)},
		// Same qualified target and DDL, but bound to a non-primary unique index.
		{"fk-support", `ALTER TABLE public.audit_entries RENAME TO previous;
			CREATE TABLE public.audit_entries(id uuid UNIQUE);
			ALTER TABLE public.operator_action_receipts DROP CONSTRAINT operator_action_receipts_audit_entry_id_fkey,
			ADD CONSTRAINT operator_action_receipts_audit_entry_id_fkey FOREIGN KEY(audit_entry_id) REFERENCES public.audit_entries(id) ON DELETE RESTRICT`,
			`SELECT i.indisunique AND NOT i.indisprimary FROM pg_constraint k JOIN pg_index i ON k.conindid=i.indexrelid
			WHERE k.conname='operator_action_receipts_audit_entry_id_fkey' AND i.indrelid='public.audit_entries'::regclass`, keyMismatch("binding", 1)},
		reorderedFKs,
		// Moving the clock DELETE before the receipt actions invalidates
		// only the renamed trigger's own generated name.
		{"ri-order", `DO $$ DECLARE n text; BEGIN
			SELECT tgname INTO STRICT n FROM pg_trigger WHERE tgrelid='public.runs'::regclass
				AND tgconstrrelid='public.run_terminal_clocks'::regclass AND tgtype=9;
			EXECUTE format('ALTER TRIGGER %I ON public.runs RENAME TO %I', n,'RI_ConstraintTrigger_a_0');
			END $$`,
			`SELECT a.tgname>b.tgname FROM pg_trigger a,pg_trigger b WHERE a.tgrelid='public.runs'::regclass
			AND b.tgrelid=a.tgrelid AND a.tgtype=9 AND b.tgtype=9 AND a.tgconstrrelid='public.operator_action_receipts'::regclass
			AND b.tgconstrrelid='public.run_terminal_clocks'::regclass`, keyMismatch("ri", 72)},
	}
	// Preserve the generated-looking prefix and relative ordering. Only the
	// suffix's local link to the actual trigger OID is broken.
	for _, f := range keyFKs {
		for _, end := range []struct {
			side, table string
			event, row  int
		}{
			{"child", f.child, 5, f.childRow},
			{"parent", f.parent, 9, f.parentRow},
		} {
			from := fmt.Sprintf(` FROM pg_trigger t JOIN pg_constraint k ON k.oid=t.tgconstraint
				WHERE k.conname='%s' AND t.tgrelid='public.%s'::regclass AND t.tgtype=%d`, f.name, end.table, end.event)
			ddl := `DO $$ DECLARE n text; BEGIN SELECT t.tgname INTO STRICT n` + from +
				`; EXECUTE format('ALTER TRIGGER %I ON public.` + end.table + ` RENAME TO %I',n,n||'0'); END $$`
			cases = append(cases, relationDrift{f.name + "/" + end.side, ddl,
				"SELECT t.tgisinternal AND t.tgname LIKE '%_'||t.oid||'0'" + from, keyMismatch("ri", end.row)})
		}
	}
	return cases
}

func indexDrifts() []relationDrift {
	const (
		table       = " ON public.operator_action_receipts"
		caller      = "INDEX operator_action_receipts_caller_key_idx" + table + " (caller_account_id,idempotency_key)"
		filter      = " WHERE idempotency_key IS NOT NULL"
		dropCaller  = "DROP INDEX public.operator_action_receipts_caller_key_idx; CREATE "
		callerWhere = " FROM pg_index WHERE indexrelid='public.operator_action_receipts_caller_key_idx'::regclass"
		dropTarget  = "DROP INDEX public.operator_action_receipts_target_id_idx"
		target      = dropTarget + "; CREATE INDEX operator_action_receipts_target_id_idx" + table
		targetWhere = " FROM pg_index WHERE indexrelid='public.operator_action_receipts_target_id_idx'::regclass"
	)
	return []relationDrift{
		{"index-missing", dropTarget, "SELECT to_regclass('public.operator_action_receipts_target_id_idx') IS NULL", keyCount(-1)},
		{"index-extra", "CREATE INDEX extra" + table + "(verb)", "SELECT indkey::text='6' FROM pg_index WHERE indexrelid='public.extra'::regclass", keyCount(1)},
		{"index-decoy", dropTarget + `; CREATE SCHEMA other; CREATE TABLE other.decoy(target_run_id uuid,id uuid);
			CREATE INDEX operator_action_receipts_target_id_idx ON other.decoy(target_run_id,id)`,
			"SELECT indrelid='other.decoy'::regclass FROM pg_index WHERE indexrelid='other.operator_action_receipts_target_id_idx'::regclass", keyCount(-1)},
		{"index-impostor", dropTarget + "; CREATE SEQUENCE public.operator_action_receipts_target_id_idx OWNED BY public.operator_action_receipts.audit_sequence",
			"SELECT relkind='S' FROM pg_class WHERE oid='public.operator_action_receipts_target_id_idx'::regclass", keyCount(-1)},
		{"index-rename", "ALTER INDEX public.operator_action_receipts_target_id_idx RENAME TO operator_action_receipts_target_id_idx2",
			"SELECT indkey::text='5 1' FROM pg_index WHERE indexrelid='public.operator_action_receipts_target_id_idx2'::regclass", keyMismatch("index", 56)},
		{"index-order", target + "(id,target_run_id)", "SELECT indkey::text='1 5'" + targetWhere, keyMismatch("index", 56)},
		{"index-include", target + "(target_run_id) INCLUDE(id)", "SELECT indnkeyatts=1 AND indkey::text='5 1'" + targetWhere, keyMismatch("index", 56)},
		{"index-nonunique", dropCaller + caller + " NULLS NOT DISTINCT" + filter, "SELECT NOT indisunique AND indnullsnotdistinct" + callerWhere, keyMismatch("index", 52)},
		{"index-nulls", dropCaller + "UNIQUE " + caller + " NULLS DISTINCT" + filter, "SELECT indisunique AND NOT indnullsnotdistinct" + callerWhere, keyMismatch("index", 52)},
		{"index-no-predicate", `DROP INDEX public.operator_action_receipts_key_target_idx;
			CREATE INDEX operator_action_receipts_key_target_idx ON public.operator_action_receipts(idempotency_key,target_run_id)`,
			"SELECT indpred IS NULL FROM pg_index WHERE indexrelid='public.operator_action_receipts_key_target_idx'::regclass", keyMismatch("index", 54)},
		{"index-attempt", `DROP INDEX public.operator_action_receipts_attempt_idx;
			CREATE UNIQUE INDEX operator_action_receipts_attempt_idx ON public.operator_action_receipts(dispatch_attempt_id)`,
			"SELECT indpred IS NULL FROM pg_index WHERE indexrelid='public.operator_action_receipts_attempt_idx'::regclass", keyMismatch("index", 51)},
		{"index-expiry", `DROP INDEX public.operator_action_receipts_expiry_idx;
			CREATE INDEX operator_action_receipts_expiry_idx ON public.operator_action_receipts(id) WHERE idempotency_key IS NULL`,
			"SELECT pg_get_expr(indpred,indrelid)='(idempotency_key IS NULL)' FROM pg_index WHERE indexrelid='public.operator_action_receipts_expiry_idx'::regclass", keyMismatch("index", 53)},
		{"index-predicate", dropCaller + "UNIQUE " + caller + " NULLS NOT DISTINCT WHERE idempotency_key IS NULL",
			"SELECT pg_get_expr(indpred,indrelid)='(idempotency_key IS NULL)'" + callerWhere, keyMismatch("index", 52)},
		{"index-collation", dropCaller + `UNIQUE INDEX operator_action_receipts_caller_key_idx` + table + `(caller_account_id,idempotency_key COLLATE "C") NULLS NOT DISTINCT` + filter,
			`SELECT indcollation[1]='"C"'::regcollation` + callerWhere, keyMismatch("index", 52)},
		{"index-expression", target + "(target_run_id,(id::text))", "SELECT indexprs IS NOT NULL" + targetWhere, keyMismatch("index", 56)},
		{"index-method", target + " USING hash(id)", "SELECT relam=(SELECT oid FROM pg_am WHERE amname='hash') FROM pg_class WHERE oid='public.operator_action_receipts_target_id_idx'::regclass", keyMismatch("index", 56)},
		{"index-cluster", "ALTER TABLE public.operator_action_receipts CLUSTER ON operator_action_receipts_target_id_idx", "SELECT indisclustered" + targetWhere, keyMismatch("index", 56)},
		{"index-replica", "ALTER TABLE public.run_terminal_clocks REPLICA IDENTITY USING INDEX run_terminal_clocks_pkey",
			"SELECT indisreplident FROM pg_index WHERE indexrelid='public.run_terminal_clocks_pkey'::regclass", keyMismatch("index", 58)},
	}
}
