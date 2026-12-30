package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const (
	keyRuns       = "public.runs"
	keyTables     = keyRuns + ", " + op137Table
	keySignatures = keyStart + keyArgs + ", " + keyLegacy + keyArgs
)

// Keep pg16Roles' independent session and role cleanup checks. Reclaim any
// transferred objects before removing grants, including on a failed trial.
func keyRole(t *testing.T, f *pg16Roles, db *pgx.Conn, transfer bool) string {
	t.Helper()
	role := pgx.Identifier{db.Config().User}.Sanitize()
	t.Cleanup(func() {
		if f.admin.PgConn().TxStatus() != 'I' {
			pg16Drop(t, f.admin, "ROLLBACK")
		}
		if transfer {
			pg16Drop(t, f.admin, "REASSIGN OWNED BY "+role+" TO CURRENT_USER")
			pg16Drop(t, f.admin, "DROP OWNED BY "+role)
		} else {
			pg16Drop(t, f.admin, "REVOKE ALL ON "+keyTables+" FROM "+role+"; REVOKE ALL ON FUNCTION "+keySignatures+" FROM "+role)
		}
	})
	if transfer {
		repositoryExec(t, f.admin, "GRANT "+role+" TO CURRENT_USER WITH INHERIT TRUE, SET TRUE; GRANT USAGE, CREATE ON SCHEMA public TO "+role)
		if !repositoryValue[bool](t, f.admin, `SELECT EXISTS(SELECT FROM pg_auth_members
			WHERE roleid=$1::name::regrole AND member=current_user::regrole AND inherit_option AND set_option)`, db.Config().User) {
			t.Fatal("expected inheritable membership with SET")
		}
	}
	return role
}

func keyRoleSession(t *testing.T, f *pg16Roles, login *pgx.Conn) *keySession {
	t.Helper()
	s := new(keySession)
	cfg := login.Config()
	cfg.OnNotice = func(*pgconn.PgConn, *pgconn.Notice) { s.notices++ }
	s.Conn = f.connect(t, t.Context(), cfg)
	return s
}

func keyLogin(t *testing.T, f *pg16Roles, login *pgx.Conn) *keySession {
	t.Helper()
	s := keyRoleSession(t, f, login)
	if pg16ReadFlags(t, t.Context(), s.Conn) != (pg16Flags{login: true}) ||
		!repositoryValue[bool](t, s.Conn, `SELECT has_schema_privilege('public','USAGE')
		AND current_setting('server_version_num')='160016' AND count(*)=4
		AND bool_and(owner <> current_user::regrole AND NOT pg_has_role(owner,'MEMBER')
			AND NOT pg_has_role(owner,'USAGE') AND NOT pg_has_role(owner,'SET'))
		FROM (SELECT relowner AS owner FROM pg_class WHERE oid IN
			('public.runs'::regclass,'public.operator_action_receipts'::regclass)
			UNION ALL SELECT proowner FROM pg_proc WHERE oid IN (to_regprocedure($1),to_regprocedure($2))) owners`,
			keyStart+keyArgs, keyLegacy+keyArgs) {
		t.Fatal("expected independent restricted public schema login")
	}
	return s
}

// reuse is trial without reinstalling a pair the previous trial restored on
// this same clone. The first phase inspects both complete definitions, owners
// and ACLs. The edited and restored phases always go through the driver.
func (m keyMigration) reuse(t *testing.T, dsn, id, red string, variant fstest.MapFS, observe func(*pgx.Conn) string) {
	t.Helper()
	phase := 0
	keyCounterfactual(t, id, red, func(edited bool) string {
		phase++
		read := clockRead(t, dsn)
		defer read.Close(t.Context())
		if phase > 1 || highestEmbeddedMigration(t) != m.version {
			m.predecessor(t, dsn, read)
			pairs := m.pairs(t)
			if edited {
				pairs = variant
			}
			if err := op137Step(dsn, pairs, true); err != nil {
				t.Fatalf("%s up: %s", id, pg16ErrorCode(err))
			}
		}
		checkReceiptVersion(t, dsn, read, m.version, false)
		if !edited {
			keyInstalled(t, read)
		}
		return observe(read)
	})
}

func (e keyEdit) reuse(t *testing.T, dsn, fn, want, red string, call func() string) {
	t.Helper()
	m := keyFiles(t)
	variant := m.editFunction(t, m.pairs(t), fn, e.from, e.to)
	m.reuse(t, dsn, e.id+" "+fn, keyDiff(red, want), variant, func(*pgx.Conn) string {
		return keyDiff(call(), want)
	})
}

func keyRequire(t *testing.T, got, want string) {
	t.Helper()
	if diff := keyDiff(got, want); diff != "" {
		t.Fatal(diff)
	}
}

func keyDenied(t *testing.T, s *keySession, sql, reason string) {
	t.Helper()
	before := s.notices
	pg := keyFailure(t, s.PgConn().ExecParams(t.Context(), sql, nil, nil, nil, nil).Read())
	if pg.Code != "42501" || pg.Message != reason || s.notices != before {
		t.Fatalf("wrong direct privilege refusal (%s)", pg.Code)
	}
}

func keyNoExecute(t *testing.T, s *keySession) {
	t.Helper()
	for _, fn := range keyFunctions {
		m := keyMarkers{repo: keyAway, key: "Child"}
		pg := keyFailure(t, m.call(t, s, fn))
		if pg.Code != "42501" || pg.Message != "permission denied for function "+strings.TrimPrefix(fn, "public.") {
			t.Fatalf("wrong EXECUTE denial (%s)", pg.Code)
		}
	}
}

func keyNoRead(t *testing.T, s *keySession) {
	t.Helper()
	for _, table := range []string{keyRuns, op137Table} {
		keyDenied(t, s, "SELECT FROM "+table, "permission denied for table "+strings.TrimPrefix(table, "public."))
	}
}

func keyTenantMatrix(t *testing.T, matrix keyMatrix, owner, writer *keySession, tenant string) {
	t.Helper()
	for _, s := range []*keySession{owner, writer} {
		repositoryExec(t, s.Conn, "BEGIN")
		defer op137Rollback(t, s.Conn, "ROLLBACK")
		if tenant == "" && !repositoryValue[bool](t, s.Conn, "SELECT current_setting($1,true) IS NULL", postgres.TenantGUC) {
			t.Fatal("expected fresh tenant setting")
		}
		if err := postgres.SetTenant(t.Context(), s.Conn, tenant); err != nil {
			t.Fatal("set tenant failed")
		}
		for _, tc := range matrix.cases {
			s.pair(t, tc.repo, tc.key, strconv.FormatBool(tc.start), strconv.FormatBool(tc.legacy))
		}
	}
	for _, tc := range []struct {
		key     string
		visible bool
	}{
		{"Start", tenant == matrix.accountA.String()}, {"Child", tenant == matrix.accountB.String()}, {"Both", true},
	} {
		keyRequire(t, writer.query(t, "SELECT EXISTS(SELECT FROM public.runs WHERE idempotency_key=$1)", tc.key), strconv.FormatBool(tc.visible))
	}
	keyRequire(t, writer.query(t, "SELECT EXISTS(SELECT FROM public.operator_action_receipts)"), "false")
	keyRequire(t, owner.query(t, "SELECT EXISTS(SELECT FROM public.operator_action_receipts)"), "true")
}

func TestReceiptKeyPrivileges(t *testing.T) {
	t.Parallel()
	opPrivRoles(t, func(_ context.Context, f *pg16Roles, _ func() *pgx.Conn) {
		matrix := seedKeyMatrix(t, f.admin)
		// Pair a key padded at both ends with its own exact row as well as the
		// clean one. Without the edge guard both functions find the former.
		const clean, padded = "Edges", "\u3000Edges\t"
		for _, key := range []string{clean, padded} {
			keySeed(t, f.admin, keyHome, key)
			keyLookup(t, f.admin, keyHome, key, true)
		}
		role := keyRole(t, f, f.writer, false)
		writer, reader := keyLogin(t, f, f.writer), keyLogin(t, f, f.owner)
		for _, s := range []*keySession{reader, writer} {
			keyNoExecute(t, s)
			keyNoRead(t, s)
		}
		grant := "GRANT EXECUTE ON FUNCTION " + keySignatures + " TO " + role
		repositoryExec(t, f.admin, grant)
		keyNoExecute(t, reader)
		keyNoRead(t, reader)
		keyNoRead(t, writer)
		writer.pair(t, keyAway, "Child", "true", "true")
		writer.pair(t, keyHome, "Retry", "true", "false")
		writer.pair(t, keyHome, clean, "true", "true")
		writer.pair(t, keyHome, padded, "22023", "22023")
		for _, fn := range keyFunctions {
			keyEdit{"both-edges", keyEdge, ""}.trial(t, f.admin.Config().ConnString(), fn, "22023", "true", func() string {
				repositoryExec(t, f.admin, grant)
				keyRequire(t, writer.query(t, "SELECT "+fn+keyBinds, keyHome, clean), "true")
				return writer.query(t, "SELECT "+fn+keyBinds, keyHome, padded)
			})
			keyEdit{"R7", " SECURITY DEFINER", ""}.trial(t, f.admin.Config().ConnString(), fn, "true", "55000", func() string {
				repositoryExec(t, f.admin, grant)
				keyNoRead(t, writer)
				return writer.query(t, "SELECT "+fn+keyBinds, keyAway, "Child")
			})
		}
		repositoryExec(t, f.admin, "GRANT SELECT ON "+keyTables+" TO "+role)
		keyNoRead(t, reader)
		keyNoExecute(t, reader)
		for _, tenant := range []string{matrix.accountA.String(), matrix.accountB.String(), ""} {
			keyTenantMatrix(t, matrix, keyRoleSession(t, f, f.admin), keyLogin(t, f, f.writer), tenant)
		}
	})
}

// Both tables and both routines change hands together. FORCE applies even
// though every positive catalog predicate still holds.
func TestReceiptKeyOwner(t *testing.T) {
	t.Parallel()
	opPrivRoles(t, func(_ context.Context, f *pg16Roles, _ func() *pgx.Conn) {
		seedKeyMatrix(t, f.admin)
		s := keyLogin(t, f, f.owner)
		role := keyRole(t, f, f.owner, true)
		for _, table := range []string{keyRuns, op137Table} {
			repositoryExec(t, f.admin, "ALTER TABLE "+table+" OWNER TO "+role)
		}
		repositoryExec(t, s.Conn, "SET row_security=on")
		privileged := keyRoleSession(t, f, f.admin)
		for _, fn := range keyFunctions {
			keyEdit{"R9", "SET row_security = off", ""}.trial(t, f.admin.Config().ConnString(), fn, "55000", "false", func() string {
				for _, name := range keyFunctions {
					repositoryExec(t, f.admin, "ALTER FUNCTION "+name+keyArgs+" OWNER TO "+role)
					if !repositoryValue[bool](t, s.Conn, `SELECT proowner=current_user::regrole
						AND proacl=ARRAY[makeaclitem(proowner,proowner,'EXECUTE',false)]
						FROM pg_proc WHERE oid=to_regprocedure($1)`, name+keyArgs) {
						t.Fatal("unexpected routine owner or ACL")
					}
				}
				for _, table := range []string{keyRuns, op137Table} {
					if !repositoryValue[bool](t, s.Conn, `SELECT relowner=current_user::regrole AND relrowsecurity AND relforcerowsecurity
						AND row_security_active(oid) AND has_table_privilege(oid,'SELECT')
						AND EXISTS(SELECT FROM aclexplode(coalesce(relacl,acldefault('r',relowner))) WHERE grantee=relowner AND privilege_type='SELECT')
						AND ARRAY(SELECT polname FROM pg_policy WHERE polrelid=c.oid)=
						CASE WHEN oid='public.runs'::regclass THEN ARRAY['runs_tenant_isolation'::name] ELSE ARRAY[]::name[] END
						FROM pg_class c WHERE oid=to_regclass($1)`, table) {
						t.Fatal("unexpected restricted owner visibility or policies")
					}
					key := "Child"
					if table == op137Table {
						key = "Retry"
					}
					read := "SELECT EXISTS(SELECT FROM " + table + " WHERE idempotency_key=$1)"
					keyRequire(t, privileged.query(t, read, key), "true")
					keyRequire(t, s.query(t, read, key), "false")
					repositoryExec(t, s.Conn, "SET row_security=off")
					keyDenied(t, s, "SELECT FROM "+table, fmt.Sprintf("query would be affected by row-level security policy for table %q", strings.TrimPrefix(table, "public.")))
					repositoryExec(t, s.Conn, "SET row_security=on")
				}
				answer := s.query(t, "SELECT "+fn+keyBinds, keyAway, "Child")
				keyRequire(t, s.query(t, "SELECT "+fn+keyBinds, keyHome, "Absent"), answer)
				keyRequire(t, s.query(t, "SELECT "+fn+keyBinds, keyHome, "Retry"), answer)
				return answer
			})
		}
	})
}

// Every invocation gets a new backend, including the first plan of each
// PL/pgSQL expression. The impostor operator disagrees only for Home so
// that catalog comparisons and the independently qualified joins still work.
func keyShadow(t *testing.T, f *pg16Roles, schema, role, fn, key string, target uuid.UUID) string {
	t.Helper()
	repositoryExec(t, f.admin, "GRANT EXECUTE ON FUNCTION "+fn+keyArgs+" TO "+role)
	s := keyLogin(t, f, f.owner)
	defer s.Close(t.Context())
	repositoryExec(t, s.Conn, `CREATE TEMP TABLE runs(id uuid,repo text,idempotency_key text);
		CREATE TEMP TABLE operator_action_receipts(target_run_id uuid,idempotency_key text);
		GRANT SELECT ON pg_temp.runs,pg_temp.operator_action_receipts TO `+pgx.Identifier{f.admin.Config().User}.Sanitize())
	repositoryExec(t, s.Conn, "INSERT INTO pg_temp.runs VALUES($1,$2,$3)", target, keyAway, "Decoy")
	repositoryExec(t, s.Conn, "INSERT INTO pg_temp.operator_action_receipts VALUES($1,$2)", target, "Decoy")
	path := schema + ", pg_temp, pg_catalog, public"
	repositoryExec(t, s.Conn, "SET search_path="+path+"; SET row_security=on")
	keyRequire(t, s.query(t, "SELECT $1::text=$2::text", keyHome, keyHome), "false")
	keyRequire(t, s.query(t, "SELECT "+strings.TrimPrefix(fn, "public.")+keyBinds, keyHome, key), "false")
	keyRequire(t, s.query(t, `SELECT EXISTS(SELECT FROM runs r JOIN operator_action_receipts a ON r.id=a.target_run_id
		WHERE r.id=$1::uuid AND r.repo=$2 AND r.idempotency_key=$3 AND a.idempotency_key=$3)`, target.String(), keyAway, "Decoy"), "true")
	check := func() {
		if repositoryValue[string](t, s.Conn, "SHOW search_path") != path || repositoryValue[string](t, s.Conn, "SHOW row_security") != "on" {
			t.Fatal("lost caller settings")
		}
	}
	got := s.query(t, "SELECT "+fn+keyBinds, keyHome, key)
	check()
	repositoryExec(t, s.Conn, "BEGIN")
	keyRequire(t, s.query(t, "SELECT "+fn+keyBinds, keyHome, ""), "22023")
	repositoryExec(t, s.Conn, "ROLLBACK")
	check()
	return got
}

func TestReceiptKeyNamespace(t *testing.T) {
	t.Parallel()
	opPrivRoles(t, func(_ context.Context, f *pg16Roles, _ func() *pgx.Conn) {
		target := keyLift(t, f.admin)["target_run_id"].(uuid.UUID)
		keySeed(t, f.admin, keyHome, "Real")
		role := keyRole(t, f, f.owner, false)
		schema := pgx.Identifier{f.schema}.Sanitize()
		repositoryExec(t, f.owner, `CREATE FUNCTION `+schema+`.disagree(text,text) RETURNS bool LANGUAGE sql
			AS $$ SELECT $1 OPERATOR(pg_catalog.=) $2 AND $1 OPERATOR(pg_catalog.<>) 'Home' $$;
			CREATE OPERATOR `+schema+`.= (FUNCTION=`+schema+`.disagree, LEFTARG=text, RIGHTARG=text)`)
		for _, fn := range keyFunctions {
			repositoryExec(t, f.owner, "CREATE FUNCTION "+schema+"."+strings.TrimPrefix(fn, "public.")+keyArgs+" RETURNS bool LANGUAGE sql AS $$SELECT false$$")
			for _, tc := range []struct {
				edit keyEdit
				key  string
			}{
				{keyEdit{"R8", "SET search_path = pg_catalog, pg_temp", ""}, "Real"},
				{keyEdit{"R12 legacy", "FROM public.runs r", "FROM runs r"}, "Real"},
				{keyEdit{"R12 target", "JOIN public.runs target", "JOIN runs target"}, "Retry"},
				{keyEdit{"R12 receipts", "FROM public.operator_action_receipts a", "FROM operator_action_receipts a"}, "Retry"},
			} {
				if fn == keyLegacy && tc.key == "Retry" {
					continue
				}
				tc.edit.trial(t, f.admin.Config().ConnString(), fn, "true", "false", func() string {
					return keyShadow(t, f, schema, role, fn, tc.key, target)
				})
			}
		}
		repositoryExec(t, f.admin, "REVOKE EXECUTE ON FUNCTION "+keySignatures+" FROM "+role)
		keyQualifications(t, f.admin)
	})
}

// The independent pg_catalog-first path masks these qualification-only
// edits: text, bool, oid, name, octet_length, btrim, pg_roles, pg_proc,
// to_regprocedure, aclexplode, acldefault, pg_class, to_regclass, pg_policy
// and "default". Exercise each spelling separately, including signature
// literals, and enforce the explicit qualifications by definition inspection.
func keyQualifications(t *testing.T, db *pgx.Conn) {
	t.Helper()
	m := keyFiles(t)
	keyInstalled(t, db)
	s := &keySession{Conn: db}
	repositoryExec(t, db, "BEGIN")
	defer op137Rollback(t, db, "ROLLBACK")
	qualified := regexp.MustCompile(`pg_catalog\.([a-z_]+|"default")`)
	for _, fn := range keyFunctions {
		n := 1
		if fn == keyStart {
			n = 2
		}
		counts := map[string]int{"text": 5, "bool": 1 + n, "oid": 1, "name": 1, "octet_length": 4, "btrim": 1, "pg_roles": 1, "pg_proc": 1,
			"to_regprocedure": 1, "aclexplode": 1 + n, "acldefault": 1 + n, "pg_class": n, "to_regclass": n, "pg_policy": n, `"default"`: 2 * n}
		def := keyDefinition(t, string(m.pairs(t)[m.up].Data), fn)
		sites := qualified.FindAllStringSubmatchIndex(def, -1)
		probe := func() {
			keyRequire(t, s.query(t, "SELECT "+fn+keyBinds, keyHome, "Real"), "true")
			keyRequire(t, s.query(t, "SELECT "+fn+keyBinds, keyHome, "Retry"), strconv.FormatBool(fn == keyStart))
		}
		probe()
		for _, site := range sites {
			counts[def[site[2]:site[3]]]--
			op137Savepoint(t, db, func() {
				edit := def[:site[0]] + def[site[2]:]
				files := migrationVariant(t, m.pairs(t), m.up, def, edit)
				if strings.Count(string(files[m.up].Data), edit) != 1 {
					t.Fatal("ambiguous qualification edit")
				}
				repositoryExec(t, db, "DROP FUNCTION "+fn+keyArgs+"; "+edit+" REVOKE EXECUTE ON FUNCTION "+fn+keyArgs+" FROM PUBLIC")
				probe()
			})
			probe()
		}
		for name, left := range counts {
			if left != 0 {
				t.Fatalf("%s qualification count changed for %s", fn, name)
			}
		}
		t.Logf("%s: %d qualification-only edits masked by trusted path, restored PASS", fn, len(sites))
	}
}

// Each drift observation starts after the driver committed. Roll back even
// failed statements individually so legacy can be probed in the same state.
func keyDriftProbe(t *testing.T, s *keySession, ddl string, probe func() string) string {
	t.Helper()
	repositoryExec(t, s.Conn, "BEGIN")
	defer op137Rollback(t, s.Conn, "ROLLBACK")
	if ddl != "" {
		repositoryExec(t, s.Conn, ddl)
	}
	return probe()
}

func keySavedCall(t *testing.T, s *keySession, fn, key string) string {
	t.Helper()
	var answer string
	op137Savepoint(t, s.Conn, func() {
		answer = s.query(t, "SELECT "+fn+keyBinds, keyHome, key)
	})
	return answer
}

const (
	keyGuardEnd = `
        ) THEN
            RAISE SQLSTATE '55000';
        END IF;`
	keyOwnerACL    = "COALESCE(c.relacl, pg_catalog.acldefault('r', c.relowner))"
	keySelectGuard = `AND EXISTS (
                  SELECT FROM pg_catalog.aclexplode(` + keyOwnerACL + `)
                  WHERE grantee = c.relowner AND privilege_type = 'SELECT'
              )`
	keyPolicyRuns = `AND ARRAY(SELECT polname FROM pg_catalog.pg_policy WHERE polrelid = c.oid)
                  = ARRAY['runs_tenant_isolation'::pg_catalog.name]`
	keyPolicyReceipts = "AND NOT EXISTS (SELECT FROM pg_catalog.pg_policy WHERE polrelid = c.oid)"
	keyFirstRead      = "SELECT EXISTS (\n            SELECT FROM public.runs r"
)

func keyGuard(t *testing.T, fn, start string) string {
	t.Helper()
	m := keyFiles(t)
	def := keyDefinition(t, string(m.pairs(t)[m.up].Data), fn)
	prefix := "IF NOT EXISTS (\n            SELECT FROM pg_catalog." + start
	_, tail, found := strings.Cut(def, prefix)
	body, _, closed := strings.Cut(tail, keyGuardEnd)
	if !found || !closed || strings.Count(def, prefix) != 1 {
		t.Fatal("ambiguous catalog guard")
	}
	return prefix + body + keyGuardEnd
}

type keyRelationCase struct {
	edit         keyEdit
	ddl, witness string
}

func keyRelationCases(table, role string) []keyRelationCase {
	alter := "ALTER TABLE " + table
	const direct = `EXISTS (SELECT FROM aclexplode(coalesce(relacl,acldefault('r',relowner)))
		WHERE grantee=relowner AND privilege_type='SELECT')`
	const policies = "ARRAY(SELECT polname FROM pg_policy WHERE polrelid=c.oid ORDER BY polname)"
	cases := []keyRelationCase{
		{keyEdit{"R1", "AND c.relowner = definer_oid", ""}, alter + " OWNER TO " + role,
			"relowner<>current_user::regrole AND relowner='" + role + "'::regrole AND " + direct},
		{keyEdit{"R2", "c.relrowsecurity AND ", ""}, alter + " DISABLE ROW LEVEL SECURITY", "NOT relrowsecurity AND relforcerowsecurity"},
		{keyEdit{"R3", " AND c.relforcerowsecurity", ""}, alter + " NO FORCE ROW LEVEL SECURITY", "relrowsecurity AND NOT relforcerowsecurity"},
		{keyEdit{"R4", keySelectGuard, ""}, "GRANT SELECT ON " + table + " TO " + role + "; REVOKE SELECT ON " + table + " FROM CURRENT_USER",
			"NOT " + direct + " AND pg_has_role('" + role + "'::regrole,'USAGE') AND EXISTS(SELECT FROM aclexplode(relacl) WHERE grantee='" + role + "'::regrole AND privilege_type='SELECT')"},
		{keyEdit{"R5", keyOwnerACL, "c.relacl"}, "", "relacl IS NULL AND " + direct},
	}
	add := "CREATE POLICY extra ON " + table + " USING (false)"
	if table == op137Table {
		return append(cases, keyRelationCase{keyEdit{"R6 add", keyPolicyReceipts, ""}, add, policies + "=ARRAY['extra'::name]"})
	}
	return append(cases,
		keyRelationCase{keyEdit{"R6 drop", keyPolicyRuns, ""}, "DROP POLICY runs_tenant_isolation ON public.runs", policies + "=ARRAY[]::name[]"},
		keyRelationCase{keyEdit{"R6 rename", keyPolicyRuns, ""}, "ALTER POLICY runs_tenant_isolation ON public.runs RENAME TO renamed", policies + "=ARRAY['renamed'::name]"},
		keyRelationCase{keyEdit{"R6 add", keyPolicyRuns, ""}, add, policies + "=ARRAY['extra','runs_tenant_isolation']::name[]"})
}

func keyRelationDrift(t *testing.T, s *keySession, role, fn, table string) {
	t.Helper()
	guard := keyGuard(t, fn, "pg_class c\n            WHERE c.oid = pg_catalog.to_regclass('"+table+"')")
	key := "Real"
	if table == op137Table {
		key = "Retry"
	}
	dsn := s.Config().ConnString()
	for _, tc := range keyRelationCases(table, role) {
		want, red := "55000", "true"
		if tc.edit.id == "R5" {
			want, red = red, want
		}
		if strings.Count(guard, tc.edit.from) != 1 {
			t.Fatal("ambiguous relation predicate")
		}
		edit := keyEdit{tc.edit.id + " " + table, guard, strings.Replace(guard, tc.edit.from, tc.edit.to, 1)}
		edit.reuse(t, dsn, fn, want, red, func() string {
			return keyDriftProbe(t, s, tc.ddl, func() string {
				if !repositoryValue[bool](t, s.Conn, "SELECT has_table_privilege(oid,'SELECT') AND NOT row_security_active(oid) AND "+
					tc.witness+" FROM pg_class c WHERE oid=to_regclass($1)", table) {
					t.Fatalf("%s: drift precondition missing", edit.id)
				}
				keyRequire(t, s.query(t, "SELECT EXISTS(SELECT FROM "+table+" WHERE idempotency_key=$1)", key), "true")
				if table == op137Table {
					keyRequire(t, keySavedCall(t, s, keyLegacy, "Real"), "true")
				}
				return keySavedCall(t, s, fn, key)
			})
		})
	}

	// Even without the entire guard, the subsequent SELECT against a
	// missing relation is translated to 55000. Observe that masking first,
	// then stop both definitions at the end of the actual catalog prefix.
	m := keyFiles(t)
	variant := m.editFunction(t, m.pairs(t), fn, guard, "")
	m.reuse(t, dsn, "missing "+fn+" "+table, keyDiff("true", "55000"), variant, func(db *pgx.Conn) string {
		return keyDriftProbe(t, s, "ALTER TABLE "+table+" RENAME TO displaced", func() string {
			if table == op137Table {
				keyRequire(t, keySavedCall(t, s, keyLegacy, "Real"), "true")
			}
			keyRequire(t, keySavedCall(t, s, fn, key), "55000")
			def := repositoryValue[string](t, db, "SELECT prosrc FROM pg_proc WHERE oid=to_regprocedure($1)", fn+keyArgs)
			if strings.Count(def, keyFirstRead) != 1 {
				t.Fatal("missing catalog boundary")
			}
			prefix := strings.Replace(def, keyFirstRead, "RETURN true; "+keyFirstRead, 1)
			repositoryExec(t, s.Conn, "CREATE OR REPLACE FUNCTION "+fn+keyArgs+` RETURNS bool LANGUAGE plpgsql STABLE SECURITY DEFINER
				SET search_path=pg_catalog,pg_temp SET row_security=off AS $occupancy$`+prefix+"$occupancy$")
			return keyDiff(keySavedCall(t, s, fn, key), "55000")
		})
	})
}

const keyProcACL = "COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))"
const keyPublicGuard = `AND NOT EXISTS (
                  SELECT FROM pg_catalog.aclexplode(` + keyProcACL + `)
                  WHERE grantee = 0 AND privilege_type = 'EXECUTE'
              )`

func keyRoutineDrift(t *testing.T, s *keySession, login, fn, other string) {
	t.Helper()
	m := keyFiles(t)
	for _, tc := range []struct {
		edit  keyEdit
		setup string
	}{
		{keyEdit{"R10 public", keyPublicGuard, ""}, "grant"},
		{keyEdit{"R10 identity", keyGuard(t, fn, "pg_proc p"), ""}, "rename"},
		{keyEdit{"R11", keyProcACL, "p.proacl"}, "recreate"},
	} {
		variant := m.editFunction(t, m.pairs(t), fn, tc.edit.from, tc.edit.to)
		m.reuse(t, s.Config().ConnString(), tc.edit.id+" "+fn, keyDiff("true", "55000"), variant, func(db *pgx.Conn) string {
			diff := keyDriftProbe(t, s, "", func() string {
				if keyAccess(t, s.Conn, other, login) != (keyRights{owner: true}) || keyAccess(t, s.Conn, fn, login) != (keyRights{owner: true}) {
					t.Fatal("expected two private functions")
				}
				switch tc.setup {
				case "rename":
					repositoryExec(t, s.Conn, "ALTER FUNCTION "+fn+keyArgs+" RENAME TO relocated")
					keyRequire(t, keySavedCall(t, s, fn, "Real"), "42883")
					keyRequire(t, keySavedCall(t, s, other, "Real"), "true")
					return keyDiff(keySavedCall(t, s, "public.relocated", "Real"), "55000")
				case "grant":
					repositoryExec(t, s.Conn, "GRANT EXECUTE ON FUNCTION "+fn+keyArgs+" TO PUBLIC")
				case "recreate":
					// Ordinary defaults produce a real NULL ACL. Use the exact
					// CREATE installed by this phase, omitting only the suffix.
					files := m.pairs(t)
					body := repositoryValue[string](t, db, "SELECT prosrc FROM pg_proc WHERE oid=to_regprocedure($1)", fn+keyArgs)
					if !strings.Contains(body, keyProcACL) {
						files = variant
					}
					create := keyDefinition(t, string(files[m.up].Data), fn)
					repositoryExec(t, s.Conn, "DROP FUNCTION "+fn+keyArgs+"; "+create)
					if !repositoryValue[bool](t, s.Conn, `SELECT proacl IS NULL AND prosrc=$2 AND proowner=current_user::regrole
						AND proconfig=ARRAY['search_path=pg_catalog, pg_temp','row_security=off'] AND prosecdef
						AND EXISTS(SELECT FROM aclexplode(acldefault('f',proowner)) WHERE grantee=0 AND privilege_type='EXECUTE')
						FROM pg_proc WHERE oid=to_regprocedure($1)`, fn+keyArgs, body) {
						t.Fatal("default function exposure was not isolated")
					}
				}
				if keyAccess(t, s.Conn, fn, login) != (keyRights{owner: true, public: true, effective: true}) || keyAccess(t, s.Conn, other, login) != (keyRights{owner: true}) {
					t.Fatal("expected effective unrelated access to one routine only")
				}
				keyRequire(t, keySavedCall(t, s, other, "Real"), "true")
				return keyDiff(keySavedCall(t, s, fn, "Real"), "55000")
			})
			for _, name := range []string{fn, other} {
				if keyAccess(t, s.Conn, name, login) != (keyRights{owner: true}) {
					t.Fatal("rollback did not restore private access")
				}
			}
			return diff
		})
	}
}

func TestReceiptKeyDrift(t *testing.T) {
	for i, fn := range keyFunctions {
		t.Run(fn, func(t *testing.T) {
			t.Parallel()
			opPrivRoles(t, func(_ context.Context, f *pg16Roles, _ func() *pgx.Conn) {
				s := keyRoleSession(t, f, f.admin)
				keyLift(t, s.Conn)
				keySeed(t, s.Conn, keyHome, "Real")
				role := keyRole(t, f, f.owner, true)
				keyRelationDrift(t, s, role, fn, keyRuns)
				if fn == keyStart {
					keyRelationDrift(t, s, role, fn, op137Table)
				}
				keyRoutineDrift(t, s, f.writer.Config().User, fn, keyFunctions[1-i])
				keyRequire(t, keyDriftProbe(t, s, "ALTER TABLE public.runs RENAME COLUMN idempotency_key TO displaced", func() string {
					return keySavedCall(t, s, fn, "Real")
				}), "55000")
				if fn == keyStart {
					keyEarlyReturn(t, s)
				}
			})
		})
	}
}

// R13. A legacy hit cannot hide an unavailable receipt read.
func keyEarlyReturn(t *testing.T, s *keySession) {
	t.Helper()
	edit := keyEdit{"R13", "INTO legacy_hit;", "INTO legacy_hit; IF legacy_hit THEN RETURN true; END IF;"}
	edit.reuse(t, s.Config().ConnString(), keyStart, "55000", "true", func() string {
		return keyDriftProbe(t, s, "ALTER TABLE "+op137Table+" RENAME COLUMN idempotency_key TO displaced", func() string {
			keyRequire(t, keySavedCall(t, s, keyLegacy, "Real"), "true")
			keyRequire(t, keySavedCall(t, s, keyStart, "Retry"), "55000")
			return keySavedCall(t, s, keyStart, "Real")
		})
	})
}

type keyMarkers struct {
	repo, key, account, row, count string
}

func keyMark(t *testing.T, s *keySession, n int) keyMarkers {
	t.Helper()
	account, row := uuid.New(), uuid.New()
	m := keyMarkers{"repo-" + uuid.NewString(), "key-" + uuid.NewString(), account.String(), row.String(), strconv.Itoa(n)}
	repositoryExec(t, s.Conn, "INSERT INTO public.accounts(id,account_key) VALUES($1,$2)", account, m.account)
	repositoryExec(t, s.Conn, `INSERT INTO public.runs(id,repo,idempotency_key,workflow_id,workflow_sha,trigger_source,state,account_id)
		SELECT CASE WHEN i=1 THEN $1::uuid ELSE gen_random_uuid() END,$2,CASE WHEN i=1 THEN $3 END,'wf','sha','cli','pending',$4
		FROM generate_series(1,$5::int) i`, row, m.repo, m.key, account, n)
	keyRequire(t, s.query(t, "SELECT count(*)=$2::int FROM public.runs WHERE repo=$1", m.repo, m.count), "true")
	s.pair(t, m.repo, m.key, "true", "true")
	return m
}

// Preserve every row and every error field for in-memory comparison. Raw
// server diagnostics must never reach the test log, even on unexpected RED.
func (m keyMarkers) run(ctx context.Context, s *keySession, sql string) *pgconn.Result {
	return s.PgConn().ExecParams(ctx, sql, [][]byte{[]byte(m.repo), []byte(m.key)}, []uint32{pgtype.TextOID, pgtype.TextOID}, nil, nil).Read()
}

func keyFailure(t *testing.T, r *pgconn.Result) *pgconn.PgError {
	t.Helper()
	var pg *pgconn.PgError
	if len(r.Rows) != 0 || !errors.As(r.Err, &pg) {
		t.Fatalf("expected server refusal without rows, got %s", pg16ErrorCode(r.Err))
	}
	return pg
}

func (m keyMarkers) private(t *testing.T, pg *pgconn.PgError) {
	t.Helper()
	for _, field := range []string{pg.Message, pg.Detail, pg.Hint, pg.Where, pg.InternalQuery, pg.SchemaName, pg.TableName, pg.ColumnName, pg.ConstraintName, pg.DataTypeName} {
		for _, marker := range []string{m.repo, m.key, m.account, m.row} {
			if strings.Contains(field, marker) {
				t.Fatal("disclosed occupancy marker")
			}
		}
	}
	// Deadlock detail has actual PIDs and OIDs, checked exactly against
	// the two sessions below. None of the other fields may contain counts.
	if strings.Contains(strings.Join([]string{pg.Message, pg.Hint, pg.Where, pg.InternalQuery}, " "), m.count) ||
		(pg.Code != "40P01" && strings.Contains(pg.Detail, m.count)) {
		t.Fatal("disclosed cardinality")
	}
	if pg.SchemaName != "" || pg.TableName != "" || pg.ColumnName != "" || pg.ConstraintName != "" || pg.DataTypeName != "" {
		t.Fatal("unexpected diagnostic fields")
	}
}

// The two lookups exactly as PostgreSQL quotes them in an error context.
const (
	keyRunsLookup = `SELECT EXISTS (
            SELECT FROM public.runs r
            WHERE r.repo = $1 COLLATE pg_catalog."default"
              AND r.idempotency_key = $2 COLLATE pg_catalog."default"
        )`
	keyReceiptLookup = `SELECT EXISTS (
            SELECT FROM public.operator_action_receipts a
            JOIN public.runs target ON target.id = a.target_run_id
            WHERE target.repo = $1 COLLATE pg_catalog."default"
              AND a.idempotency_key = $2 COLLATE pg_catalog."default"
        )`
)

// Match the entire static statement and function frame. In particular, a
// result count cannot pass as extra text, even if it resembles a line number.
// at is RAISE or the one lookup that must have been interrupted.
func keyFrame(t *testing.T, fn string, pg *pgconn.PgError, at string) {
	t.Helper()
	if fn == "" {
		if pg.Where != "" || pg.InternalQuery != "" {
			t.Fatal("unexpected direct SQL context")
		}
		return
	}
	read, lookup := at, at != "RAISE"
	if lookup {
		at = "SQL statement"
	}
	frame := `PL/pgSQL function (public\.)?` + strings.TrimPrefix(fn, "public.") + `\(text,text\) line [1-9][0-9]* at ` + at
	if lookup {
		switch pg.InternalQuery {
		case read: // The lock wait interrupted planning.
		case "":
			frame = regexp.QuoteMeta("SQL statement \""+read+"\"\n") + frame
		default:
			t.Fatal("unexpected internal SQL statement")
		}
	} else if pg.InternalQuery != "" {
		t.Fatal("internal SQL with fixed refusal")
	}
	if !regexp.MustCompile("^" + frame + "$").MatchString(pg.Where) {
		t.Fatalf("unexpected %s frame (length %d)", at, len(pg.Where))
	}
}

func (m keyMarkers) fixed(t *testing.T, fn string, pg *pgconn.PgError) string {
	t.Helper()
	m.private(t, pg)
	keyFrame(t, fn, pg, "RAISE")
	valid := pg.Code == "22023" && pg.Message == "invalid occupancy input" ||
		pg.Code == "55000" && pg.Message == "occupancy check unavailable"
	if !valid || pg.Detail != "" || pg.Hint != "" {
		t.Fatalf("unexpected occupancy refusal (%s)", pg.Code)
	}
	return pg.Code
}

// table is the relation whose lock the peer holds.
type keyIncident struct {
	edit                 keyEdit
	table, code, message string
}

type keyBlockers struct {
	check, peer, observer             *keySession
	runs, receipts, scratch, database uint32
}

func newKeyBlockers(t *testing.T, open func() *keySession) keyBlockers {
	t.Helper()
	b := keyBlockers{check: open(), peer: open(), observer: open()}
	repositoryExec(t, b.observer.Conn, "CREATE TABLE public.key_scratch(i int)")
	if err := b.observer.QueryRow(t.Context(), `SELECT 'public.runs'::regclass::oid,'public.operator_action_receipts'::regclass::oid,
		'public.key_scratch'::regclass::oid,oid
		FROM pg_database WHERE datname=current_database()`).Scan(&b.runs, &b.receipts, &b.scratch, &b.database); err != nil {
		t.Fatal("missing blocker identities")
	}
	if b.check.PgConn().PID() == b.peer.PgConn().PID() || b.check.PgConn().PID() == b.observer.PgConn().PID() || b.observer.PgConn().PID() == b.peer.PgConn().PID() {
		t.Fatal("expected independent blocker sessions")
	}
	return b
}

func (b keyBlockers) ready(t *testing.T, ctx context.Context, table string, cancel bool) {
	t.Helper()
	// Cancel only the observed waiter, in the same statement that proves
	// its backend identity, database, lock and blocking peer.
	const wait = `SELECT CASE WHEN $5 THEN pg_cancel_backend(l.pid) ELSE true END
		FROM pg_locks l JOIN pg_stat_activity a USING(pid)
		WHERE l.pid=$1 AND l.relation=$2 AND l.database=$3 AND a.datid=l.database
		AND a.usename=current_user AND a.wait_event_type='Lock' AND l.mode='AccessShareLock'
		AND NOT l.granted AND $4=ANY(pg_blocking_pids(l.pid))`
	relation := b.runs
	if table == op137Table {
		relation = b.receipts
	}
	for {
		var ok bool
		err := b.observer.QueryRow(ctx, wait, b.check.PgConn().PID(), relation, b.database, b.peer.PgConn().PID(), cancel).Scan(&ok)
		if err == nil && ok {
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("unconfirmed lock wait or cancellation: %s", pg16ErrorCode(err))
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiter did not become ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (b keyBlockers) cleanup(t *testing.T) {
	t.Helper()
	for _, s := range []*keySession{b.check, b.peer} {
		if s.PgConn().TxStatus() != 'I' {
			op137Rollback(t, s.Conn, "ROLLBACK")
		}
	}
	// A finished serializable transaction keeps its SIReadLocks while any
	// overlapping one is open, even in another database of this cluster.
	if !repositoryValue[bool](t, b.observer.Conn, `SELECT NOT EXISTS(SELECT FROM pg_locks WHERE pid IN ($1,$2)
		AND relation IN ($3,$4,$5) AND database=$6 AND mode<>'SIReadLock') AND (SELECT count(*)=2 FROM pg_stat_activity
		WHERE pid IN ($1,$2) AND datid=$6 AND xact_start IS NULL)`, b.check.PgConn().PID(), b.peer.PgConn().PID(), b.runs, b.receipts, b.scratch, b.database) {
		t.Fatal("incident left open transactions or locks")
	}
}

// Both serializable readers see an empty heap, then each writes it. Peer
// commits first. Only the subsequent read in the pivot counts as evidence.
func (b keyBlockers) serial(t *testing.T, ctx context.Context, m keyMarkers, sql string) *pgconn.Result {
	t.Helper()
	repositoryExec(t, b.observer.Conn, "TRUNCATE public.key_scratch")
	for _, s := range []*keySession{b.check, b.peer} {
		repositoryExec(t, s.Conn, "BEGIN ISOLATION LEVEL SERIALIZABLE")
		keyRequire(t, s.query(t, "SELECT count(*)=0 FROM public.key_scratch"), "true")
	}
	repositoryExec(t, b.check.Conn, "INSERT INTO public.key_scratch VALUES (1)")
	repositoryExec(t, b.peer.Conn, "INSERT INTO public.key_scratch VALUES (2)")
	repositoryExec(t, b.peer.Conn, "COMMIT")
	return m.run(ctx, b.check, sql)
}

func (b keyBlockers) attempt(t *testing.T, tc keyIncident, m keyMarkers, sql string) (*pgconn.Result, bool) {
	t.Helper()
	ctx, cancel := pg16Context()
	defer cancel()
	defer b.cleanup(t)
	if tc.code == "40001" {
		return b.serial(t, ctx, m, sql), false
	}
	repositoryExec(t, b.peer.Conn, "BEGIN; LOCK "+tc.table+" IN ACCESS EXCLUSIVE MODE")
	repositoryExec(t, b.check.Conn, "BEGIN")
	lock, stmt := time.Duration(0), timescale.D(8*time.Second)
	short := timescale.D(750 * time.Millisecond)
	switch tc.edit.id {
	case "R17", "R17 receipts":
		lock = short
	case "R18 timeout":
		stmt = short
	case "R19":
		repositoryExec(t, b.check.Conn, "LOCK public.key_scratch IN ACCESS EXCLUSIVE MODE")
	}
	repositoryExec(t, b.check.Conn, `SELECT set_config('lock_timeout',$1,true),set_config('statement_timeout',$2,true)`,
		strconv.FormatInt(lock.Milliseconds(), 10), strconv.FormatInt(stmt.Milliseconds(), 10))
	done := make(chan *pgconn.Result, 1)
	go func() {
		defer close(done)
		done <- m.run(ctx, b.check, sql)
	}()
	// Join the query before rollback, including on a failed readiness probe.
	defer func() { cancel(); <-done }()
	b.ready(t, ctx, tc.table, strings.HasPrefix(tc.edit.id, "R18 cancel"))
	if tc.code == "40P01" {
		// The check began waiting first. Start the peer clearly later, so the
		// check's own deadlock_timeout expires while the cycle is complete.
		time.Sleep(200 * time.Millisecond)
		_, err := b.peer.Exec(ctx, "SELECT FROM public.key_scratch")
		if pg16ErrorCode(err) == "SQLSTATE 40P01" {
			r := <-done
			if r.Err != nil || len(r.Rows) != 1 || len(r.Rows[0]) != 1 || string(r.Rows[0][0]) != "t" {
				t.Fatal("peer victim did not release check")
			}
			return nil, true
		}
		if err != nil {
			t.Fatalf("unexpected peer result: %s", pg16ErrorCode(err))
		}
	}
	return <-done, false
}

func (b keyBlockers) incident(t *testing.T, tc keyIncident, m keyMarkers, sql string) *pgconn.PgError {
	t.Helper()
	for i := 1; i <= 5; i++ {
		before := b.check.notices
		r, peerVictim := b.attempt(t, tc, m, sql)
		if b.check.notices != before {
			t.Fatal("unexpected incident notice")
		}
		if !peerVictim {
			return keyFailure(t, r)
		}
		t.Logf("R19 attempt %d: peer victim", i)
	}
	t.Fatal("deadlock setup did not produce the check as victim in five attempts")
	return nil
}

func (b keyBlockers) native(t *testing.T, tc keyIncident, m keyMarkers, fn string, pg *pgconn.PgError) {
	t.Helper()
	m.private(t, pg)
	if pg.Code != tc.code || pg.Message != tc.message {
		t.Fatalf("%s: wrong native refusal (%s)", tc.edit.id, pg.Code)
	}
	var detail, hint string
	switch tc.code {
	case "40P01":
		line := "Process %d waits for AccessShareLock on relation %d of database %d; blocked by process %d."
		a, p := b.check.PgConn().PID(), b.peer.PgConn().PID()
		detail = fmt.Sprintf(line, a, b.runs, b.database, p) + "\n" + fmt.Sprintf(line, p, b.scratch, b.database, a)
		hint = "See server log for query details."
	case "40001":
		detail = "Reason code: Canceled on identification as a pivot, during conflict out checking."
		hint = "The transaction might succeed if retried."
	}
	if pg.Detail != detail || pg.Hint != hint {
		t.Fatalf("%s: unexpected native detail or hint (lengths %d/%d)", tc.edit.id, len(pg.Detail), len(pg.Hint))
	}
	lookup := keyRunsLookup
	if tc.table == op137Table {
		lookup = keyReceiptLookup
	}
	keyFrame(t, fn, pg, lookup)
}

func TestReceiptKeyErrors(t *testing.T) {
	for _, fn := range keyFunctions {
		t.Run(fn, func(t *testing.T) {
			t.Parallel()
			dsn, open := keyFixture(t)
			b := newKeyBlockers(t, open)
			keyCatchable(t, dsn, b.check, fn, keyMark(t, b.observer, 217))
			keyNative(t, dsn, b, fn)
			if fn == keyLegacy {
				keyReceiptsLocked(t, dsn, b)
			}
		})
	}
}

func keyNative(t *testing.T, dsn string, b keyBlockers, fn string) {
	t.Helper()
	const handlers = "WHEN lock_not_available OR deadlock_detected OR serialization_failure THEN"
	const cancelled = "WHEN query_canceled THEN RAISE EXCEPTION 'occupancy check unavailable' USING ERRCODE = '55000';\n        " + handlers
	const (
		lockTimeout = "canceling statement due to lock timeout"
		userCancel  = "canceling statement due to user request"
	)
	incidents := []keyIncident{
		{keyEdit{"R17", "lock_not_available OR ", ""}, keyRuns, "55P03", lockTimeout},
		{keyEdit{"R18 timeout", handlers, cancelled}, keyRuns, "57014", "canceling statement due to statement timeout"},
		{keyEdit{"R18 cancel", handlers, cancelled}, keyRuns, "57014", userCancel},
		{keyEdit{"R19", " OR deadlock_detected", ""}, keyRuns, "40P01", "deadlock detected"},
		{keyEdit{"R20", " OR serialization_failure", ""}, keyRuns, "40001", "could not serialize access due to read/write dependencies among transactions"},
	}
	if fn == keyStart {
		// The runs lookup finishes. Only the receipt lookup waits.
		incidents = append(incidents,
			keyIncident{keyEdit{"R17 receipts", "lock_not_available OR ", ""}, op137Table, "55P03", lockTimeout},
			keyIncident{keyEdit{"R18 cancel receipts", handlers, cancelled}, op137Table, "57014", userCancel})
	}
	for i, tc := range incidents {
		direct := "SELECT EXISTS(SELECT FROM public.runs WHERE repo=$1::text AND idempotency_key=$2::text)"
		if tc.table == op137Table {
			direct = `SELECT EXISTS(SELECT FROM public.operator_action_receipts a JOIN public.runs r ON r.id=a.target_run_id
				WHERE r.repo=$1::text AND a.idempotency_key=$2::text)`
		}
		m := keyMark(t, b.observer, 101+i)
		control := b.incident(t, tc, m, direct)
		b.native(t, tc, m, "", control)
		tc.edit.reuse(t, dsn, fn, tc.code, "55000", func() string {
			pg := b.incident(t, tc, m, "SELECT "+fn+keyBinds)
			if pg.Code == "55000" {
				return m.fixed(t, fn, pg)
			}
			b.native(t, tc, m, fn, pg)
			if pg.Message != control.Message || pg.Detail != control.Detail || pg.Hint != control.Hint {
				t.Fatal("native failure differs from direct control")
			}
			return pg.Code
		})
	}
}

// The legacy check reads no receipts, so a lock on them cannot delay it.
func keyReceiptsLocked(t *testing.T, dsn string, b keyBlockers) {
	t.Helper()
	m := keyMark(t, b.observer, 108)
	timeout := strconv.FormatInt(timescale.D(100*time.Millisecond).Milliseconds(), 10)
	edit := keyEdit{"receipts locked", "RETURN legacy_hit;", "PERFORM FROM public.operator_action_receipts; RETURN legacy_hit;"}
	edit.reuse(t, dsn, keyLegacy, "true", "55P03", func() string {
		defer b.cleanup(t)
		repositoryExec(t, b.peer.Conn, "BEGIN; LOCK "+op137Table+" IN ACCESS EXCLUSIVE MODE")
		return keyDriftProbe(t, b.check, "SET LOCAL lock_timeout="+timeout, func() string {
			op137Savepoint(t, b.check.Conn, func() {
				keyRequire(t, b.check.query(t, "SELECT EXISTS(SELECT FROM "+op137Table+")"), "55P03")
			})
			return b.check.query(t, "SELECT "+keyLegacy+keyBinds, m.repo, m.key)
		})
	})
}

const keyTranslate = "RAISE EXCEPTION 'occupancy check unavailable' USING ERRCODE = '55000';"

func (m keyMarkers) call(t *testing.T, s *keySession, fn string) *pgconn.Result {
	t.Helper()
	before := s.notices
	r := m.run(t.Context(), s, "SELECT "+fn+keyBinds)
	if s.notices != before {
		t.Fatal("unexpected occupancy notice")
	}
	return r
}

func keyCatchable(t *testing.T, dsn string, s *keySession, fn string, m keyMarkers) {
	t.Helper()
	bad := m
	bad.key = " " + m.key
	keyEdit{"R14", "RAISE EXCEPTION 'invalid occupancy input' USING ERRCODE = '22023';",
		"RAISE SQLSTATE '22023' USING MESSAGE=$2;"}.reuse(t, dsn, fn, "22023", "echoed key", func() string {
		pg := keyFailure(t, bad.call(t, s, fn))
		if pg.Code == "22023" && pg.Message == bad.key && pg.Detail == "" && pg.Hint == "" {
			keyFrame(t, fn, pg, "RAISE")
			return "echoed key"
		}
		return bad.fixed(t, fn, pg)
	})
	keyEdit{"R16", keyTranslate, "RETURN false;"}.reuse(t, dsn, fn, "55000", "false", func() string {
		return keyDriftProbe(t, s, "ALTER TABLE public.runs RENAME TO unavailable", func() string {
			op137Savepoint(t, s.Conn, func() {
				keyRequire(t, bad.fixed(t, fn, keyFailure(t, bad.call(t, s, fn))), "22023")
			})
			r := m.call(t, s, fn)
			if r.Err == nil && len(r.Rows) == 1 && len(r.Rows[0]) == 1 && r.FieldDescriptions[0].DataTypeOID == pgtype.BoolOID && string(r.Rows[0][0]) == "f" {
				return "false"
			}
			return m.fixed(t, fn, keyFailure(t, r))
		})
	})
	for _, tc := range []struct {
		edit keyEdit
		code string
	}{
		{keyEdit{"R15", keyTranslate, "RAISE;"}, "P0001"},
		{keyEdit{"R21", "assert_failure OR ", ""}, "P0004"},
	} {
		// Get the row, account and cardinality from the same planted repo.
		// Inject first, then change only the handler, then restore both.
		const anchor = "SELECT oid INTO definer_oid"
		injection := "RAISE SQLSTATE '" + tc.code + `' USING MESSAGE=$1, DETAIL=$2,
			HINT=(SELECT account_id::text || '/' || id::text || '/' ||
				(SELECT count(*)::text FROM public.runs WHERE repo=$1)
				FROM public.runs WHERE repo=$1 AND idempotency_key=$2);
		` + anchor
		mig := keyFiles(t)
		keyRequire(t, s.query(t, "SELECT "+fn+keyBinds, m.repo, m.key), "true")
		keyCounterfactual(t, tc.edit.id+" "+fn, tc.code+" with marked fields", func(edited bool) string {
			files := mig.editFunction(t, mig.pairs(t), fn, anchor, injection)
			if edited {
				files = mig.editFunction(t, files, fn, tc.edit.from, tc.edit.to)
			}
			mig.predecessor(t, dsn, s.Conn)
			if err := op137Step(dsn, files, true); err != nil {
				t.Fatalf("injection up: %s", pg16ErrorCode(err))
			}
			checkReceiptVersion(t, dsn, s.Conn, mig.version, false)
			pg := keyFailure(t, m.call(t, s, fn))
			if pg.Code == tc.code && pg.Message == m.repo && pg.Detail == m.key && pg.Hint == m.account+"/"+m.row+"/"+m.count {
				keyFrame(t, fn, pg, "RAISE")
				return tc.code + " with marked fields"
			}
			return keyDiff(m.fixed(t, fn, pg), "55000")
		})
		mig.predecessor(t, dsn, s.Conn)
		if err := op137Step(dsn, mig.pairs(t), true); err != nil {
			t.Fatalf("restore after injection: %s", pg16ErrorCode(err))
		}
		checkReceiptVersion(t, dsn, s.Conn, mig.version, false)
		keyInstalled(t, s.Conn)
		keyRequire(t, s.query(t, "SELECT "+fn+keyBinds, m.repo, m.key), "true")
	}
}
