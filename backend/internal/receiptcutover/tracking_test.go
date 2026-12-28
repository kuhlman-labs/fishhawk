package receiptcutover

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestRecordCutoverTracking(t *testing.T) {
	recordCatalog(t, tracking, false)
}

const (
	trackerRoutine = "public.fishhawk_track_run_terminal_clock()"
	guardRoutine   = "public.fishhawk_reject_cutover_observation_change()"
	setterRoutine  = "public.fishhawk_set_updated_at()"
	repoRoutine    = "public.fishhawk_keep_repo_bind_time()"
	attachTracker  = "CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.runs FOR EACH ROW EXECUTE FUNCTION " + trackerRoutine
)

func TestCutoverTracking(t *testing.T) {
	c := newFixture(t).writer
	execSQL(t, c, "SET search_path=pg_catalog, pg_temp; SET row_security=off")
	t.Log(value[string](t, c, `SELECT format('super=%s createdb=%s createrole=%s bypassrls=%s',
		rolsuper,rolcreatedb,rolcreaterole,rolbypassrls) FROM pg_roles WHERE rolname=current_user`))
	for _, installed := range []bool{false, true} {
		state, delta := "inert", -1
		if installed {
			state, delta = "installed", 1
		}
		t.Run(state, func(t *testing.T) {
			execSQL(t, c, "BEGIN")
			defer execSQL(t, c, "ROLLBACK")
			if installed {
				execSQL(t, c, `ALTER TABLE public.receipt_cutover_observation DROP CONSTRAINT receipt_cutover_observation_inert;
					ALTER TABLE public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_inert; `+attachTracker)
			}
			t.Run("pristine", func(t *testing.T) {
				start := time.Now()
				if err := tracking.check(t.Context(), c, installed); err != nil {
					t.Fatal(err)
				}
				t.Logf("tracking=%s", time.Since(start))
				rows, err := tracking.read(t.Context(), c, installed)
				if err != nil {
					t.Fatal(err)
				}
				checkRIMultiplicity(t, tracking, rows, trackingCount)
				checkTrackingInventory(t, rows)
				checkTrackingFields(t, rows)
			})
			t.Run("opposite-state", func(t *testing.T) {
				requireCatalogError(t, tracking.check(t.Context(), c, !installed), "cutover tracking: "+trackingCount(delta))
			})
			for _, tc := range trackingDrifts(installed) {
				t.Run(tc.name, func(t *testing.T) {
					execSQL(t, c, "SAVEPOINT defect")
					defer execSQL(t, c, "ROLLBACK TO defect; RELEASE defect")
					execSQL(t, c, tc.ddl)
					if !value[bool](t, c, tc.witness) {
						t.Fatalf("%s not witnessed: %s", tc.name, tc.witness)
					}
					err := tracking.check(t.Context(), c, installed)
					if tc.want != "" {
						requireCatalogError(t, err, "cutover tracking: "+tc.want)
					} else if err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

// Cross-check the capture against the migration sources. There are 22
// action pairs and five check pairs, including three self-references.
// The inert projection supplies just the missing track_terminal row.
func checkTrackingInventory(t *testing.T, rows []catalogRow) {
	t.Helper()
	files, _ := migrationSource(t)
	sources := map[string]string{
		setterRoutine: "0001_runs_stages", repoRoutine: "0133_repository_identity",
		trackerRoutine: "0138_run_terminal_clocks", guardRoutine: "0139_receipt_cutover_observation",
	}
	var bindings, actions, checks []string
	for _, row := range rows {
		var v struct {
			Tgname, Routine, Prosrc, Conname, Tgenabled string
			Tgtype                                      int
			Columns                                     []string
		}
		if err := json.Unmarshal([]byte(row.Value), &v); err != nil {
			t.Fatal(err)
		}
		switch row.Section {
		case "routine":
			source := sources[v.Routine]
			if source == "" || v.Prosrc == "" || !strings.Contains(string(files[source+".up.sql"].Data), v.Prosrc) {
				t.Fatalf("unexpected routine or body: %s", v.Routine)
			}
			delete(sources, v.Routine)
		case "binding":
			bindings = append(bindings, fmt.Sprintf("%s %s %d %s %v", v.Tgname, v.Routine, v.Tgtype, v.Tgenabled, v.Columns))
		case "ri":
			if v.Tgtype == 5 || v.Routine == `"RI_FKey_check_upd"()` {
				checks = append(checks, v.Conname)
			} else {
				actions = append(actions, v.Conname)
			}
		}
	}
	if len(sources) != 0 || !slices.Equal(bindings, []string{
		"receipt_cutover_observation_immutable " + guardRoutine + " 58 A []",
		"runs_set_updated_at " + setterRoutine + " 19 O []",
		"track_terminal " + trackerRoutine + " 21 O []",
		"zz_repo_bind_time " + repoRoutine + " 19 O [repository_id]",
	}) {
		t.Fatalf("missing routines %v or unexpected bindings %v", sources, bindings)
	}
	pairs := func(names string) []string {
		var want []string
		for _, name := range strings.Fields(names) {
			want = append(want, name+"_fkey", name+"_fkey")
		}
		slices.Sort(want)
		return want
	}
	if !slices.Equal(actions, pairs(`stages_run_id audit_entries_run_id signing_keys_run_id runs_parent_run_id
		mcp_tokens_run_id runs_decomposed_from scope_amendments_run_id review_concerns_run_id campaign_items_run_id
		runs_upstream_run_id decision_index_run_id crew_messages_run_id alert_incidents_run_id
		merge_candidate_queue_entries_run_id merge_dispatch_claims_run_id merge_queue_candidates_run_id
		merge_queue_landing_reservations_run_id merge_base_occupancies_run_id operator_model_usage_run_id
		plan_defects_run_id operator_action_receipts_target_run_id run_terminal_clocks_run_id`)) ||
		!slices.Equal(checks, pairs("runs_parent_run_id runs_decomposed_from runs_upstream_run_id runs_account_id runs_repository_id")) {
		t.Fatalf("unexpected runs action/check trigger pairs: %v / %v", actions, checks)
	}
}

// PG16 couples some fields and reserves others (including LEAKPROOF and
// disabling RI triggers) to superusers. Isolate each token on both profiles.
func checkTrackingFields(t *testing.T, rows []catalogRow) {
	t.Helper()
	// Include both private routines even when changing their signatures
	// in SQL would first drop a dependent trigger.
	for _, i := range []int{2, 4, 59, 61} {
		row := rows[i]
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(row.Value), &fields); err != nil {
			t.Fatal(err)
		}
		for _, field := range slices.Sorted(maps.Keys(fields)) {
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
				changed[i].Value = strings.Replace(row.Value, prefix+old, prefix+replacement, 1)
				if changed[i] == row || !json.Valid([]byte(changed[i].Value)) {
					t.Fatal("expected one changed tracking field")
				}
				requireCatalogError(t, compareCatalog(trackingReference, changed), keyMismatch(row.Section, i+1))
			})
		}
	}
}

func trackingCount(delta int) string {
	return fmt.Sprintf("catalog row count %d, expected 62", 62+delta)
}

// Adapt postgres_test's clockDrift and cutoverTrackingDefects for both
// states. Keep the direct witness and expected refusal for driver trials.
func trackingDrifts(installed bool) []relationDrift {
	cases := routineDrifts(installed)
	cases = append(cases, bindingDrifts(installed)...)
	return append(cases, trackingUseDrifts(installed)...)
}

const restoreRevokes = "PUBLIC can EXECUTE a private routine. Restore the REVOKEs on " + trackerRoutine + " and " + guardRoutine

func routineDrifts(installed bool) []relationDrift {
	role := pgx.Identifier{"Tracking.owner-" + uuid.NewString()}.Sanitize()
	createRole := "CREATE ROLE " + role + " NOLOGIN; "
	var cases []relationDrift
	for _, fn := range []struct {
		name, routine, settings string
		row                     int
	}{
		{"repo", repoRoutine, "", 59},
		{"guard", guardRoutine, " SET search_path=pg_catalog,pg_temp", 60},
		{"setter", setterRoutine, "", 61},
		{"tracker", trackerRoutine, " SECURITY DEFINER SET search_path=pg_catalog,pg_temp SET row_security=off", 62},
	} {
		r := fn.routine
		label := fn.name + "-routine/"
		alter := "ALTER FUNCTION " + r + " "
		where := " FROM pg_proc WHERE oid='" + r + "'::regprocedure"
		want := keyMismatch("routine", fn.row)
		add := func(name, ddl, condition string) {
			cases = append(cases, relationDrift{label + name, ddl, "SELECT " + condition + where, want})
		}
		add("body", "CREATE OR REPLACE FUNCTION "+r+" RETURNS trigger LANGUAGE plpgsql"+fn.settings+" AS 'BEGIN RETURN NULL; END'",
			"prosrc='BEGIN RETURN NULL; END'")
		add("owner", createRole+"GRANT "+role+" TO CURRENT_USER WITH INHERIT TRUE, SET TRUE; "+
			"GRANT CREATE ON SCHEMA public TO "+role+"; "+alter+"OWNER TO "+role, "pg_get_userbyid(proowner)<>current_user")
		add("volatility", alter+"STABLE", "provolatile='s'")
		add("strict", alter+"STRICT", "proisstrict")
		add("parallel", alter+"PARALLEL SAFE", "proparallel='s'")
		add("cost", alter+"COST 99", "procost=99")
		add("search-path", alter+"SET search_path=public", "'search_path=public'=ANY(proconfig)")
		add("lost-execute", "REVOKE EXECUTE ON FUNCTION "+r+" FROM CURRENT_USER",
			"NOT EXISTS(SELECT FROM aclexplode(proacl) WHERE grantee=proowner AND privilege_type='EXECUTE')")
		if r == trackerRoutine {
			add("security", alter+"SECURITY INVOKER", "NOT prosecdef")
			add("row-security", alter+"SET row_security=on", "'row_security=on'=ANY(proconfig)")
		} else {
			add("security", alter+"SECURITY DEFINER", "prosecdef")
		}
		if r == repoRoutine || r == setterRoutine {
			add("public-execute", "REVOKE EXECUTE ON FUNCTION "+r+" FROM PUBLIC",
				"NOT EXISTS(SELECT FROM aclexplode(proacl) WHERE grantee=0)")
			continue
		}

		cases = append(cases, relationDrift{label + "public-execute", "GRANT EXECUTE ON FUNCTION " + r + " TO PUBLIC",
			"SELECT EXISTS(SELECT FROM aclexplode(proacl) WHERE grantee=0 AND privilege_type='EXECUTE')" + where, restoreRevokes})
		add("named-execute", createRole+"GRANT EXECUTE ON FUNCTION "+r+" TO "+role,
			"EXISTS(SELECT FROM aclexplode(proacl) WHERE grantee NOT IN (0,proowner) AND privilege_type='EXECUTE')")
		add("reference", "CREATE VIEW public.routine_ref AS SELECT '"+r+"'::regprocedure AS fn",
			`EXISTS(SELECT FROM pg_depend WHERE refclassid='pg_proc'::regclass AND refobjid=pg_proc.oid AND classid='pg_rewrite'::regclass)`)
		add("dependency", alter+"DEPENDS ON EXTENSION plpgsql",
			`EXISTS(SELECT FROM pg_depend WHERE classid='pg_proc'::regclass AND objid=pg_proc.oid AND deptype='x')`)
		overload := strings.TrimSuffix(r, "()") + "(integer)"
		overloadDDL := "CREATE FUNCTION " + overload + " RETURNS integer LANGUAGE sql AS 'SELECT $1'"
		present := "to_regprocedure('" + overload + "') IS NOT NULL"
		gone := "to_regprocedure('" + r + "') IS NULL"
		drop := "DROP FUNCTION " + r + " CASCADE; "
		// A trigger cannot survive the loss of its function. Account for
		// that row too, then exercise the signature with an intact binding.
		delta := 0
		if installed || r == guardRoutine {
			delta = -1
			want = trackingCount(delta)
		}
		cases = append(cases,
			relationDrift{label + "missing", drop, "SELECT " + gone, trackingCount(delta - 1)},
			relationDrift{label + "signature", drop + overloadDDL, "SELECT " + gone + " AND " + present, want},
			relationDrift{label + "extra-overload", overloadDDL, "SELECT " + present + " AND NOT " + gone, trackingCount(1)})
		add("procedure", drop+"CREATE PROCEDURE "+r+" LANGUAGE plpgsql AS 'BEGIN RETURN; END'", "prokind='p'")
		rebuild := drop + "CREATE FUNCTION " + r + " RETURNS integer LANGUAGE "
		private := "; REVOKE EXECUTE ON FUNCTION " + r + " FROM PUBLIC"
		add("result", rebuild+"plpgsql AS 'BEGIN RETURN 1; END'"+private, "prorettype='int'::regtype")
		add("language", rebuild+"sql AS 'SELECT 1'"+private,
			"prolang=(SELECT oid FROM pg_language WHERE lanname='sql') AND prorettype='int'::regtype")
	}
	return cases
}

func bindingDrifts(installed bool) []relationDrift {
	var cases []relationDrift
	for _, b := range []struct {
		name, table, routine, events, level string
		row, mask                           int
	}{
		{"receipt_cutover_observation_immutable", "public.receipt_cutover_observation", guardRoutine, "BEFORE UPDATE OR DELETE OR TRUNCATE", "STATEMENT", 1, 58},
		{"runs_set_updated_at", "public.runs", setterRoutine, "BEFORE UPDATE", "ROW", 2, 19},
		{"track_terminal", "public.runs", trackerRoutine, "AFTER INSERT OR UPDATE", "ROW", 3, 21},
		{"zz_repo_bind_time", "public.runs", repoRoutine, "BEFORE UPDATE OF repository_id", "ROW", 4, 19},
	} {
		where := " FROM pg_trigger WHERE tgrelid='" + b.table + "'::regclass AND tgname='" + b.name + "'"
		on := " ON " + b.table
		alter := "ALTER TABLE " + b.table + " "
		drop := "DROP TRIGGER " + b.name + on
		want := keyMismatch("binding", b.row)
		prefix := ""
		if b.routine == trackerRoutine && !installed {
			cases = append(cases, relationDrift{"track_terminal/present", attachTracker, "SELECT tgtype=21 AND tgenabled='O'" + where, trackingCount(1)})
			prefix = attachTracker + "; "
			want = trackingCount(1)
		} else {
			cases = append(cases, relationDrift{b.name + "/missing", drop, "SELECT NOT EXISTS(SELECT" + where + ")", trackingCount(-1)})
		}
		add := func(name, ddl, condition string) {
			cases = append(cases, relationDrift{b.name + "/" + name, ddl, "SELECT " + condition + where, want})
		}
		add("disabled", prefix+alter+"DISABLE TRIGGER "+b.name, "tgenabled='D'")
		add("replica", prefix+alter+"ENABLE REPLICA TRIGGER "+b.name, "tgenabled='R'")
		restoreMode := ""
		if b.routine == guardRoutine {
			add("ordinary", alter+"ENABLE TRIGGER "+b.name, "tgenabled='O'")
			restoreMode = "; " + alter + "ENABLE ALWAYS TRIGGER " + b.name
		} else {
			add("always", prefix+alter+"ENABLE ALWAYS TRIGGER "+b.name, "tgenabled='A'")
		}
		cases = append(cases, relationDrift{b.name + "/renamed", prefix + "ALTER TRIGGER " + b.name + on + " RENAME TO " + b.name + "_other",
			"SELECT tgfoid='" + b.routine + "'::regprocedure" + strings.Replace(where, b.name, b.name+"_other", 1), want})
		replace := func(events, level, routine string) string {
			return "CREATE OR REPLACE TRIGGER " + b.name + " " + events + on + " FOR EACH " + level + " EXECUTE FUNCTION " + routine + restoreMode
		}
		other := setterRoutine
		if b.routine == setterRoutine {
			other = repoRoutine
		}
		add("redirected", replace(b.events, b.level, other), "tgfoid='"+other+"'::regprocedure")
		decoy := strings.Replace(b.routine, "public.", "other.", 1)
		add("wrong-schema", "CREATE SCHEMA other; CREATE FUNCTION "+decoy+" RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'; "+
			replace(b.events, b.level, decoy), "tgfoid='"+decoy+"'::regprocedure")
		add("arguments", replace(b.events, b.level, strings.TrimSuffix(b.routine, "()")+"('extra')"), "tgnargs=1 AND length(tgargs)>0")
		add("when", replace(b.events, b.level+" WHEN (true)", b.routine), "tgqual IS NOT NULL")
		timing := strings.NewReplacer("BEFORE", "AFTER", "AFTER", "BEFORE").Replace(b.events)
		add("timing", replace(timing, b.level, b.routine), fmt.Sprintf("tgtype=%d", b.mask^2))
		column := "id"
		switch b.routine {
		case guardRoutine:
			// TRUNCATE is statement-only. Hold the reduced event mask
			// constant between the event and row-level trials.
			add("event", replace("BEFORE UPDATE OR DELETE", b.level, b.routine), "tgtype=26")
			add("level", replace("BEFORE UPDATE OR DELETE", "ROW", b.routine), "tgtype=27")
			column = "backend_pid"
		case trackerRoutine:
			add("event", replace("AFTER INSERT", b.level, b.routine), "tgtype=5")
			add("update-only", replace("AFTER UPDATE", b.level, b.routine), "tgtype=17")
			add("level", replace(b.events, "STATEMENT", b.routine), "tgtype=20")
			add("constraint", prefix+drop+"; CREATE CONSTRAINT TRIGGER "+b.name+" "+b.events+on+" FOR EACH ROW EXECUTE FUNCTION "+b.routine,
				"tgconstraint<>0 AND tgtype=21")
			// Transition tables are restricted to one event.
			for _, side := range []string{"old", "new"} {
				add(side+"-table", "CREATE OR REPLACE TRIGGER "+b.name+" AFTER UPDATE"+on+" REFERENCING "+side+
					" TABLE AS changed FOR EACH ROW EXECUTE FUNCTION "+b.routine, "tgtype=17 AND tg"+side+"table='changed'")
			}
			column = "state"
		default:
			add("event", replace(b.events+" OR INSERT", b.level, b.routine), "tgtype=23")
			add("level", replace(b.events, "STATEMENT", b.routine), "tgtype=18")
			if b.routine == repoRoutine {
				add("no-filter", replace("BEFORE UPDATE", b.level, b.routine), "tgattr=''::int2vector")
			}
		}
		events := strings.Replace(strings.TrimSuffix(b.events, " OF repository_id"), "UPDATE", "UPDATE OF "+column, 1)
		add("update-of", replace(events, b.level, b.routine),
			"tgattr::text=(SELECT attnum::text FROM pg_attribute WHERE attrelid=tgrelid AND attname='"+column+"')")
	}
	return cases
}

func trackingUseDrifts(installed bool) []relationDrift {
	const (
		runs        = " FROM pg_trigger WHERE tgrelid='public.runs'::regclass"
		repo        = "ALTER TABLE public.runs DROP CONSTRAINT runs_repository_id_fkey"
		clockUpdate = runs + " AND tgconstrrelid='public.run_terminal_clocks'::regclass AND tgtype=17"
	)
	cases := []relationDrift{
		reorderedFKs,
		{"restore-without-grants", "GRANT EXECUTE ON FUNCTION " + trackerRoutine + ", " + guardRoutine + " TO PUBLIC",
			"SELECT count(*)=2 FROM pg_proc p, aclexplode(coalesce(proacl,acldefault('f',proowner))) a WHERE p.oid IN ('" + trackerRoutine + "'::regprocedure,'" + guardRoutine + "'::regprocedure) AND a.grantee=0 AND a.privilege_type='EXECUTE'", restoreRevokes},
		{"unrelated-runs-column", "ALTER TABLE public.runs ADD COLUMN unrelated text",
			"SELECT atttypid='text'::regtype FROM pg_attribute WHERE attrelid='public.runs'::regclass AND attname='unrelated'", ""},
		{"extra-runs", "CREATE TRIGGER extra BEFORE UPDATE ON public.runs FOR EACH ROW EXECUTE FUNCTION " + setterRoutine,
			"SELECT tgtype=19" + runs + " AND tgname='extra'", trackingCount(1)},
		{"extra-observation", "CREATE TRIGGER extra BEFORE INSERT ON public.receipt_cutover_observation EXECUTE FUNCTION " + setterRoutine,
			"SELECT tgtype=6 FROM pg_trigger WHERE tgrelid='public.receipt_cutover_observation'::regclass AND tgname='extra'", trackingCount(1)},
		{"extra-tracker", strings.Replace(attachTracker, "track_terminal", "disguised", 1),
			"SELECT tgfoid='" + trackerRoutine + "'::regprocedure" + runs + " AND tgname='disguised'", trackingCount(1)},
		{"ri-extra", "CREATE TABLE public.extra(run_id uuid REFERENCES public.runs(id))",
			"SELECT count(*)=2" + runs + " AND tgisinternal AND tgconstrrelid='public.extra'::regclass", trackingCount(2)},
		{"ri-missing", repo, "SELECT count(*)=0" + runs + " AND tgconstrrelid='public.repositories'::regclass", trackingCount(-2)},
		{"ri-source", "ALTER TABLE public.runs RENAME COLUMN account_id TO moved",
			`SELECT conkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=conrelid AND attname='moved')]
			FROM pg_constraint WHERE conrelid='public.runs'::regclass AND conname='runs_account_id_fkey'`, keyMismatch("ri", 37)},
		{"ri-target", "ALTER TABLE public.repositories RENAME COLUMN id TO moved",
			`SELECT confkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=confrelid AND attname='moved')]
			FROM pg_constraint WHERE conrelid='public.runs'::regclass AND conname='runs_repository_id_fkey'`, keyMismatch("ri", 47)},
		{"ri-order", `DO $$ DECLARE n text; BEGIN SELECT tgname INTO STRICT n` + clockUpdate + `;
			EXECUTE format('ALTER TRIGGER %I ON public.runs RENAME TO zz_late',n); END $$`,
			`SELECT tgname COLLATE "C">'track_terminal'` + clockUpdate, "track_terminal must fire after all RI triggers on public.runs"},
		// A displaced generated name still fails the local OID check.
		{"ri-displaced", `DO $$ DECLARE n text; BEGIN SELECT tgname INTO STRICT n` + clockUpdate + `;
			EXECUTE format('ALTER TRIGGER %I ON public.runs RENAME TO %I',n,'RI_ConstraintTrigger_a_0'); END $$`,
			"SELECT tgname='RI_ConstraintTrigger_a_0'" + clockUpdate, keyMismatch("ri", 35)},
		{"ri-suffix", `DO $$ DECLARE n text; BEGIN SELECT tgname INTO STRICT n` + clockUpdate + `;
			EXECUTE format('ALTER TRIGGER %I ON public.runs RENAME TO %I',n,n||'0'); END $$`,
			"SELECT tgname='RI_ConstraintTrigger_a_'||oid||'0'" + clockUpdate, keyMismatch("ri", 35)},
	}
	early := strings.Replace(attachTracker, "track_terminal", `"0early"`, 1)
	if installed {
		early = "ALTER TRIGGER track_terminal ON public.runs RENAME TO \"0early\""
	}
	cases = append(cases, relationDrift{"early-tracker", early,
		`SELECT tgname COLLATE "C" < ALL (SELECT tgname FROM pg_trigger WHERE tgrelid='public.runs'::regclass AND tgisinternal)` + runs + " AND tgname='0early'",
		"track_terminal must fire after all RI triggers on public.runs"})
	for _, fn := range []struct{ name, routine string }{{"tracker", trackerRoutine}, {"guard", guardRoutine}} {
		ddl := "CREATE SCHEMA other; CREATE TABLE other.runs(id uuid); CREATE TRIGGER disguised AFTER UPDATE ON other.runs FOR EACH ROW EXECUTE FUNCTION " + fn.routine
		where := " FROM pg_trigger WHERE tgrelid='other.runs'::regclass AND tgfoid='" + fn.routine + "'::regprocedure"
		cases = append(cases,
			relationDrift{fn.name + "-other-schema", ddl, "SELECT tgenabled='O'" + where, trackingCount(1)},
			relationDrift{fn.name + "-disabled-other-schema", ddl + "; ALTER TABLE other.runs DISABLE TRIGGER disguised",
				"SELECT tgenabled='D'" + where, trackingCount(1)})
	}
	other := "CREATE TABLE public.other(id uuid); " + strings.Replace(attachTracker, "public.runs", "public.other", 1)
	want := trackingCount(1)
	if installed {
		other = "DROP TRIGGER track_terminal ON public.runs; " + other
		want = keyMismatch("binding", 1)
	}
	return append(cases, relationDrift{"tracker-other-table", other,
		"SELECT tgtype=21 AND tgfoid='" + trackerRoutine + "'::regprocedure FROM pg_trigger WHERE tgrelid='public.other'::regclass AND tgname='track_terminal'", want})
}
