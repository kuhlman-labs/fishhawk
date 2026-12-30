package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const (
	keyStart  = "public.fishhawk_start_key_occupied"
	keyLegacy = "public.fishhawk_legacy_key_occupied"
	keyArgs   = "(pg_catalog.text, pg_catalog.text)"
	keyBinds  = "($1::pg_catalog.text, $2::pg_catalog.text)"
)

var keyFunctions = [...]string{keyStart, keyLegacy}

type keyMigration struct {
	up, down, prefix string
	version          uint
}

func keyFiles(t *testing.T) keyMigration {
	t.Helper()
	files := postgres.Migrations()
	up, err := fs.Glob(files, "*_receipt_key_occupancy.up.sql")
	if err != nil || len(up) != 1 {
		t.Fatalf("expected one embedded occupancy migration, found %v: %v", up, err)
	}
	prefix := strings.TrimSuffix(up[0], "_receipt_key_occupancy.up.sql")
	m := keyMigration{up[0], prefix + "_receipt_key_occupancy.down.sql", prefix, migrationVersion(t, prefix)}
	if _, err := fs.Stat(files, m.down); err != nil || m.version <= 1 || m.version > highestEmbeddedMigration(t) {
		t.Fatalf("missing occupancy pair or predecessor for %s: %v", prefix, err)
	}
	return m
}

// Limit the driver to exactly this boundary. Each trial owns its file data.
func (m keyMigration) pairs(t *testing.T) fstest.MapFS {
	t.Helper()
	files := postgres.Migrations()
	prev, err := fs.Glob(files, fmt.Sprintf("%04d_*.up.sql", m.version-1))
	if err != nil || len(prev) != 1 {
		t.Fatalf("expected one predecessor: %v %v", prev, err)
	}
	pairs := fstest.MapFS{}
	for _, name := range []string{prev[0], strings.TrimSuffix(prev[0], ".up.sql") + ".down.sql", m.up, m.down} {
		data, err := fs.ReadFile(files, name)
		if err != nil {
			t.Fatal(err)
		}
		pairs[name] = &fstest.MapFile{Data: data}
	}
	return pairs
}

// Scope repeated predicates to one complete definition. Further edits on
// the same copy are only for independently planted defects.
func keyDefinition(t *testing.T, sql, fn string) string {
	t.Helper()
	start, end := "CREATE FUNCTION "+fn+keyArgs, "$occupancy$;"
	_, tail, ok := strings.Cut(sql, start)
	body, _, closed := strings.Cut(tail, end)
	if !ok || !closed || strings.Count(sql, start) != 1 {
		t.Fatalf("missing or ambiguous definition for %s", fn)
	}
	return start + body + end
}

func (m keyMigration) editFunction(t *testing.T, pairs fstest.MapFS, fn, old, replacement string) fstest.MapFS {
	t.Helper()
	def := keyDefinition(t, string(pairs[m.up].Data), fn)
	if old == "" || strings.Count(def, old) != 1 {
		t.Fatalf("expected exactly one inner edit in %s", fn)
	}
	return migrationVariant(t, pairs, m.up, def, strings.Replace(def, old, replacement, 1))
}

func (m keyMigration) predecessor(t *testing.T, dsn string, read *pgx.Conn) {
	t.Helper()
	downThrough(t, dsn, m.prefix)
	checkReceiptVersion(t, dsn, read, m.version-1, false)
}

// Only the specified discrepancy counts. Setup and SQL failures must
// fail the trial directly. Never log inputs or raw function diagnostics.
func keyCounterfactual(t *testing.T, id, red string, probe func(edited bool) string) {
	t.Helper()
	for i, want := range []string{"", red, ""} {
		got := probe(i == 1)
		if t.Failed() {
			t.FailNow()
		}
		if got != want || red == "" {
			t.Fatalf("%s phase %d: mismatch %q, want %q", id, i, got, want)
		}
	}
	t.Logf("%s RED %s, restored PASS", id, red)
}

// Shared clean body trials. A data fixture may stay committed across
// the down/up cycles. Each observation uses the newly installed pair.
func (m keyMigration) trial(t *testing.T, dsn, id, red string, variant fstest.MapFS, observe func(*pgx.Conn) string) {
	t.Helper()
	keyCounterfactual(t, id, red, func(edited bool) string {
		read := clockRead(t, dsn)
		defer read.Close(t.Context())
		m.predecessor(t, dsn, read)
		pairs := m.pairs(t)
		if edited {
			pairs = variant
		}
		if err := op137Step(dsn, pairs, true); err != nil {
			t.Fatalf("%s up: %s", id, pg16ErrorCode(err))
		}
		checkReceiptVersion(t, dsn, read, m.version, false)
		return observe(read)
	})
}

func keySeed(t *testing.T, db *pgx.Conn, repo, key string) {
	t.Helper()
	repositoryExec(t, db, `INSERT INTO public.runs(id,repo,idempotency_key,workflow_id,workflow_sha,trigger_source,state)
        VALUES ($1,$2,$3,'wf','sha','cli','pending')`, uuid.New(), repo, key)
}

func keyInstalled(t *testing.T, db *pgx.Conn) {
	t.Helper()
	m := keyFiles(t)
	sql := string(m.pairs(t)[m.up].Data)
	for _, fn := range keyFunctions {
		body := strings.Split(keyDefinition(t, sql, fn), "$occupancy$")[1]
		if !repositoryValue[bool](t, db, `SELECT count(*)=1 AND bool_and(
            p.oid=to_regprocedure($1) AND p.proowner=current_user::regrole AND p.prokind='f'
            AND p.pronargs=2 AND p.proallargtypes IS NULL AND p.provariadic=0
            AND p.pronargdefaults=0 AND p.proargdefaults IS NULL AND NOT p.proretset
            AND p.prorettype='pg_catalog.bool'::regtype AND l.lanname='plpgsql'
            AND p.provolatile='s' AND p.prosecdef AND NOT p.proisstrict AND NOT p.proleakproof
            AND p.proconfig=ARRAY['search_path=pg_catalog, pg_temp','row_security=off']
            AND p.prosrc=$2 AND has_function_privilege(p.oid,'EXECUTE')
            AND coalesce(proacl,acldefault('f',proowner))=ARRAY[makeaclitem(proowner,proowner,'EXECUTE',false)]
        ) IS TRUE FROM pg_proc p JOIN pg_language l ON l.oid=p.prolang
        WHERE p.pronamespace='public'::regnamespace AND p.proname=$3`, fn+keyArgs, body, strings.TrimPrefix(fn, "public.")) {
			t.Fatalf("unexpected %s identity, overload, definition or access", fn)
		}
	}
}

func TestReceiptKeyInstall(t *testing.T) {
	m := keyFiles(t)
	dsn := pgtest.NewURL(t)
	db := clockRead(t, dsn)
	m.predecessor(t, dsn, db)
	historicalPrefix(t, dsn, m.prefix)
	checkReceiptVersion(t, dsn, db, m.version, false)
	keyInstalled(t, db)
	if !repositoryValue[bool](t, db, `SELECT count(*)=2 AND bool_and(relowner=current_user::regrole
        AND relrowsecurity AND relforcerowsecurity AND ARRAY(SELECT polname FROM pg_policy WHERE polrelid=c.oid)
        =CASE WHEN c.oid='public.runs'::regclass THEN ARRAY['runs_tenant_isolation'::name] ELSE ARRAY[]::name[] END)
        FROM pg_class c WHERE c.oid IN ('public.runs'::regclass,'public.operator_action_receipts'::regclass)`) {
		t.Fatal("unexpected source ownership or row security")
	}
	op137Deny(t, db, op137Valid(t, db))
	op137CheckInert(t, clockRead(t, dsn))

	// Exercise the body through the real driver. Neither a well-typed
	// constant nor a routine that falls off the end is an answer.
	keySeed(t, db, "Owner/Repo", "occupied")
	for _, fn := range keyFunctions {
		t.Run(fn, func(t *testing.T) {
			def := keyDefinition(t, string(m.pairs(t)[m.up].Data), fn)
			body := strings.Split(def, "$occupancy$")[1]
			for _, tc := range []struct{ body, red string }{
				{"BEGIN RETURN false; END", "lost hit"},
				{"BEGIN END", "no return"},
			} {
				variant := m.editFunction(t, m.pairs(t), fn, body, tc.body)
				m.trial(t, dsn, "body "+fn, tc.red, variant, func(c *pgx.Conn) string {
					var hit bool
					err := c.QueryRow(t.Context(), "SELECT "+fn+keyBinds, "Owner/Repo", "occupied").Scan(&hit)
					var pg *pgconn.PgError
					switch {
					case errors.As(err, &pg) && pg.Code == "2F005" && pg.Message == "control reached end of function without RETURN":
						return "no return"
					case err != nil:
						t.Fatalf("body trial: %s", pg16ErrorCode(err))
					case !hit:
						return "lost hit"
					}
					return ""
				})
			}
		})
	}
	t.Run("smoke", func(t *testing.T) {
		url := pgtest.NewURL(t)
		c := clockRead(t, url)
		downThrough(t, url, fmt.Sprintf("%04d", m.version+1))
		row := op137Valid(t, c)
		op137Deny(t, c, row)
		repo := repositoryValue[string](t, c, "SELECT repo FROM public.runs WHERE id=$1", row["target_run_id"])
		repositoryExec(t, c, "BEGIN")
		defer clockRollbackOpen(t, c)
		repositoryExec(t, c, op137RemoveBarrier)
		for _, tc := range []struct {
			name            string
			legacy, receipt bool
		}{
			{"neither", false, false}, {"legacy", true, false}, {"receipt", false, true}, {"both", true, true},
		} {
			op137Savepoint(t, c, func() {
				if tc.legacy {
					keySeed(t, c, repo, row["idempotency_key"].(string))
				}
				if tc.receipt {
					repositoryExec(t, c, op137Insert, row)
				}
				for _, fn := range keyFunctions {
					got := repositoryValue[bool](t, c, "SELECT "+fn+keyBinds, repo, row["idempotency_key"])
					if got != (tc.legacy || fn == keyStart && tc.receipt) {
						t.Errorf("%s %s: got %t", tc.name, fn, got)
					}
				}
			})
		}
		repositoryExec(t, c, "ROLLBACK")
		op137CheckInert(t, clockRead(t, url))
	})
}

// I1–I5. Observe the actual prologue before any DDL and again after
// transaction exit. An abort alone masks a session-wide SET.
func TestReceiptKeySettings(t *testing.T) {
	db := clockRead(t, pgtest.NewURL(t))
	m := keyFiles(t)
	const path = "SET LOCAL search_path = pg_catalog, pg_temp;"
	const limit = "LEAST(2000, NULLIF(setting::integer, 0))"
	const caller = "public, pg_catalog"
	const trusted = "pg_catalog, pg_temp"
	read := func(t *testing.T) (string, int) {
		var p string
		var ms int
		if err := db.QueryRow(t.Context(), `SELECT current_setting('search_path'),setting::int
            FROM pg_settings WHERE name='lock_timeout'`).Scan(&p, &ms); err != nil {
			t.Fatal(err)
		}
		return p, ms
	}
	check := func(t *testing.T, prologue string, inherited, want int, end string) string {
		repositoryExec(t, db, fmt.Sprintf("SET search_path = %s; SET lock_timeout = %d", caller, inherited))
		if p, v := read(t); p != caller || v != inherited {
			t.Fatal("wrong initial settings")
		}
		repositoryExec(t, db, "BEGIN")
		repositoryExec(t, db, prologue)
		livePath, live := read(t)
		repositoryExec(t, db, end)
		afterPath, after := read(t)
		switch {
		case livePath != trusted:
			return "live path " + livePath
		case live != want:
			return fmt.Sprintf("live timeout %d", live)
		case afterPath != caller:
			return "persisted path " + afterPath
		case after != inherited:
			return fmt.Sprintf("persisted timeout %d", after)
		}
		return ""
	}
	for _, file := range []string{m.up, m.down} {
		t.Run(file, func(t *testing.T) {
			prologue := func(pairs fstest.MapFS) string {
				ddl := "CREATE FUNCTION "
				if file == m.down {
					ddl = "DROP FUNCTION "
				}
				head, _, ok := strings.Cut(string(pairs[file].Data), ddl)
				if !ok {
					t.Fatal("missing DDL boundary")
				}
				return head
			}
			original := prologue(m.pairs(t))
			for _, end := range []string{"COMMIT", "ROLLBACK"} {
				for _, tc := range []struct{ in, want int }{{0, 2000}, {3500, 2000}, {750, 750}} {
					if diff := check(t, original, tc.in, tc.want, end); diff != "" {
						t.Fatalf("%s %d: %s", end, tc.in, diff)
					}
				}
			}
			for _, tc := range []struct {
				id, old, new, red string
				in, want          int
			}{
				{"I1", path, "", "live path " + caller, 3500, 2000},
				{"I2", path, strings.Replace(path, "LOCAL ", "", 1), "persisted path " + trusted, 0, 2000},
				{"I3", limit, "setting::integer", "live timeout 3500", 3500, 2000},
				{"I3", limit, "setting::integer", "live timeout 0", 0, 2000},
				{"I4", limit, "2000", "live timeout 2000", 750, 750},
				{"I5", "::text, true)", "::text, false)", "persisted timeout 2000", 3500, 2000},
			} {
				mutant := prologue(migrationVariant(t, m.pairs(t), file, tc.old, tc.new))
				keyCounterfactual(t, tc.id, tc.red, func(edited bool) string {
					if edited {
						return check(t, mutant, tc.in, tc.want, "COMMIT")
					}
					return check(t, original, tc.in, tc.want, "COMMIT")
				})
			}
		})
	}
}

// A compatible decoy deliberately answers true on a miss. Exercise both
// inputs even when the signature should fail resolution.
func keyBehavior(t *testing.T, db *pgx.Conn, fn string) string {
	t.Helper()
	var answers [2]string
	for i, key := range []string{"occupied", "unused"} {
		var hit bool
		err := db.QueryRow(t.Context(), "SELECT "+fn+keyBinds, "Owner/Repo", key).Scan(&hit)
		var pg *pgconn.PgError
		switch {
		case errors.As(err, &pg) && pg.Code == "42883" && pg.Where == "":
			answers[i] = "missing"
		case err != nil:
			t.Fatalf("call %s: %s", fn, pg16ErrorCode(err))
		default:
			answers[i] = fmt.Sprint(hit)
		}
	}
	return strings.Join(answers[:], "/")
}

const (
	keyAbsent = "missing/missing"
	keyLive   = "true/false"
	keyDecoy  = "true/true"
)

// receiptCatalog's eighth group contains all public routines. Discard
// only these two rows and their outgoing edges. An incoming dependency,
// changed trigger, grant, default, data or tuple xmin must still differ.
func keyPrevious(t *testing.T, db *pgx.Conn, before, after opCatState) {
	t.Helper()
	if !repositoryValue[bool](t, db, `WITH added AS (
        SELECT unnest(ARRAY[to_regprocedure($5)::oid,to_regprocedure($6)::oid]) AS oid
    )
    SELECT $1::jsonb=jsonb_set($2::jsonb,'{7}',(
        SELECT jsonb_agg(p ORDER BY pos) FROM jsonb_array_elements($2::jsonb->7) WITH ORDINALITY r(p,pos)
        WHERE (p->>'oid')::oid NOT IN (SELECT oid FROM added)))
    AND $3::jsonb=(SELECT jsonb_agg(edge ORDER BY pos)
        FROM jsonb_array_elements($4::jsonb) WITH ORDINALITY d(edge,pos)
        WHERE (edge->>'classid')::oid<>'pg_proc'::regclass OR (edge->>'objid')::oid NOT IN (SELECT oid FROM added))`,
		before.catalog, after.catalog, before.edges, after.edges, keyStart+keyArgs, keyLegacy+keyArgs) {
		t.Fatal("unexpected catalog or dependency delta outside occupancy routines")
	}
	before.catalog, before.edges, before.journal = after.catalog, after.edges, after.journal
	if before != after {
		t.Fatal("occupancy installation changed earlier data, identity, defaults or visibility")
	}
}

// Keep explicit owner rights distinct from effective access, which a
// bootstrap superuser retains even after losing its own ACL entry.
type keyRights struct{ owner, public, named, effective bool }

func keyAccess(t *testing.T, c *pgx.Conn, fn, login string) keyRights {
	t.Helper()
	var r keyRights
	err := c.QueryRow(t.Context(), `SELECT
        EXISTS(SELECT FROM aclexplode(a) WHERE grantee=proowner AND privilege_type='EXECUTE'),
        EXISTS(SELECT FROM aclexplode(a) WHERE grantee=0 AND privilege_type='EXECUTE'),
        EXISTS(SELECT FROM aclexplode(a) WHERE grantee=$2::name::regrole AND privilege_type='EXECUTE'),
        has_function_privilege($2::name,oid,'EXECUTE')
        FROM (SELECT oid,proowner,coalesce(proacl,acldefault('f',proowner)) a FROM pg_proc
        WHERE oid=to_regprocedure($1) AND proowner=current_user::regrole
        AND NOT pg_has_role($2::name,proowner,'MEMBER')) p`,
		fn+keyArgs, login).Scan(&r.owner, &r.public, &r.named, &r.effective)
	if err != nil {
		t.Fatalf("inspect %s as nonmember: %s", fn, pg16ErrorCode(err))
	}
	return r
}

func keyAdvice(fn string) string {
	return "0143 up: " + strings.TrimPrefix(fn, "public.") + " requires owner-only EXECUTE"
}

// I7. With the entire file a missing revoke is masked by the installer.
// Run that case too, then inspect the actual prefix in a savepoint.
func (m keyMigration) revokes(t *testing.T, f *pg16Roles) {
	t.Helper()
	c := f.admin
	repositoryExec(t, c, "BEGIN")
	defer op137Rollback(t, c, "ROLLBACK")
	for _, fn := range keyFunctions {
		revoke := "REVOKE EXECUTE ON FUNCTION " + fn + keyArgs + " FROM PUBLIC;"
		keyCounterfactual(t, "I7 "+fn, "PUBLIC and nonmember EXECUTE", func(edited bool) string {
			pairs := m.pairs(t)
			end := revoke
			if edited {
				end = "-- missing revoke"
				migrationVariant(t, pairs, m.up, revoke, end)
				op137Savepoint(t, c, func() {
					_, err := c.Exec(t.Context(), string(pairs[m.up].Data))
					var pg *pgconn.PgError
					if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != keyAdvice(fn) || pg.Detail != opDownAdvice {
						t.Fatalf("absent revoke should reach %s ACL refusal, got %s", fn, pg16ErrorCode(err))
					}
				})
			}
			prefix, _, ok := strings.Cut(string(pairs[m.up].Data), end)
			if !ok {
				t.Fatal("missing revoke boundary")
			}
			var rights keyRights
			op137Savepoint(t, c, func() {
				repositoryExec(t, c, prefix+end)
				rights = keyAccess(t, c, fn, f.writer.Config().User)
			})
			switch rights {
			case keyRights{owner: true}:
				return ""
			case keyRights{owner: true, public: true, effective: true}:
				return "PUBLIC and nonmember EXECUTE"
			default:
				t.Fatalf("unexpected revoke result %+v", rights)
			}
			return ""
		})
	}
}

// I8. Global defaults would poison both signatures. Change exactly one
// after the revokes and prove the sibling is clean before either verifier.
func (m keyMigration) aclTrial(t *testing.T, fn, other string, loss, edited bool) string {
	t.Helper()
	diff := ""
	opPrivRoles(t, func(_ context.Context, f *pg16Roles, observe func() *pgx.Conn) {
		dsn := f.admin.Config().ConnString()
		m.predecessor(t, dsn, f.observer)
		login := f.writer.Config().User
		t.Cleanup(func() { pg16Drop(t, f.admin, "DROP FUNCTION IF EXISTS "+fn+keyArgs+", "+other+keyArgs) })
		plant := "GRANT EXECUTE ON FUNCTION " + fn + keyArgs + " TO " + pgx.Identifier{login}.Sanitize() + ";"
		want := keyRights{owner: true, named: true, effective: true}
		if loss {
			plant = "REVOKE EXECUTE ON FUNCTION " + fn + keyArgs + " FROM CURRENT_USER;"
			want = keyRights{}
		}
		pairs := migrationVariant(t, m.pairs(t), m.up, "DO $$", plant+"\nDO $$")
		if edited {
			sql := string(pairs[m.up].Data)
			start := "    IF NOT EXISTS (\n        SELECT FROM pg_catalog.pg_proc\n        WHERE oid = '" + fn + keyArgs + "'"
			_, tail, ok := strings.Cut(sql, start)
			body, _, closed := strings.Cut(tail, "\n    END IF;")
			if !ok || !closed || !strings.Contains(body, keyAdvice(fn)) {
				t.Fatal("expected one complete installer guard")
			}
			migrationVariant(t, pairs, m.up, start+body+"\n    END IF;", "")
		}
		witness := func(c *pgx.Conn) {
			t.Helper()
			if got := keyAccess(t, c, fn, login); got != want {
				t.Fatalf("expected isolated ACL %+v, got %+v", want, got)
			}
			if got := keyAccess(t, c, other, login); got != (keyRights{owner: true}) {
				t.Fatalf("sibling ACL %+v", got)
			}
		}
		prefix, _, ok := strings.Cut(string(pairs[m.up].Data), "DO $$")
		if !ok {
			t.Fatal("missing ACL guard block")
		}
		repositoryExec(t, f.admin, "BEGIN")
		defer clockRollbackOpen(t, f.admin)
		op137Savepoint(t, f.admin, func() {
			repositoryExec(t, f.admin, prefix)
			witness(f.admin)
		})
		repositoryExec(t, f.admin, "ROLLBACK")
		before := opCatSnapshot(t, f.observer)
		err := op137Step(dsn, pairs, true)
		if err != nil {
			migrationRefusal{code: "P0001", reason: keyAdvice(fn)}.check(t, dsn, observe, before, m.version, err)
			return
		}
		read := observe()
		checkReceiptVersion(t, dsn, read, m.version, false)
		witness(read)
		keyPrevious(t, read, before, opCatSnapshot(t, read))
		diff = "committed named EXECUTE"
		if loss {
			diff = "committed missing owner EXECUTE"
		}
		if err := op137Step(dsn, m.pairs(t), false); err != nil {
			t.Fatalf("inverse: %s", pg16ErrorCode(err))
		}
		checkReceiptVersion(t, dsn, observe(), m.version-1, false)
	})
	return diff
}

// Role fixtures have a private clone and schema, with UUID logins. Default
// privilege edits stay in the clone and cleanup targets only the attempted logins.
func TestReceiptKeyDefaults(t *testing.T) {
	t.Parallel()
	m := keyFiles(t)
	for _, name := range []string{"ordinary", "private", "execute-global", "execute-schema", "owner-execute"} {
		t.Run(name, func(t *testing.T) {
			opPrivRoles(t, func(_ context.Context, f *pg16Roles, observe func() *pgx.Conn) {
				dsn := f.admin.Config().ConnString()
				m.predecessor(t, dsn, f.observer)
				// clockDefaultsFor handles the sibling objects and first
				// signature. This migration creates no companion table.
				t.Cleanup(func() { pg16Drop(t, f.admin, "DROP FUNCTION IF EXISTS "+keyLegacy+keyArgs) })
				clockDefaultsFor(t, f, name, "public.occupancy_unused_table", keyStart+keyArgs)
				if name == "ordinary" {
					m.revokes(t, f)
				}
				before := opCatSnapshot(t, f.observer)
				err := op137Step(dsn, m.pairs(t), true)
				if name != "ordinary" && name != "private" {
					migrationRefusal{code: "P0001", reason: keyAdvice(keyStart)}.check(t, dsn, observe, before, m.version, err)
					return
				}
				if err != nil {
					t.Fatalf("install with %s defaults: %s", name, pg16ErrorCode(err))
				}
				read := observe()
				checkReceiptVersion(t, dsn, read, m.version, false)
				keyInstalled(t, read)
				keyPrevious(t, read, before, opCatSnapshot(t, read))
				for _, fn := range keyFunctions {
					if got := keyAccess(t, read, fn, f.writer.Config().User); got != (keyRights{owner: true}) {
						t.Fatalf("%s ACL %+v", fn, got)
					}
				}
			})
		})
	}
	for i, fn := range keyFunctions {
		for _, tc := range []struct {
			name, red string
			loss      bool
		}{
			{"named", "committed named EXECUTE", false},
			{"owner", "committed missing owner EXECUTE", true},
		} {
			t.Run(fn+"/"+tc.name, func(t *testing.T) {
				// Refusals leave dirty journals. Each phase needs an
				// independent clone of the same clean predecessor.
				keyCounterfactual(t, "I8 "+fn, tc.red, func(edited bool) string {
					return m.aclTrial(t, fn, keyFunctions[1-i], tc.loss, edited)
				})
			})
		}
	}
}

// Preserve definitions, identities and effective execution independently
// of the journal. The dependent must both keep its OID and still run.
type keyObjects struct {
	target, other, definitions string
	targetOID, viewOID         uint32
}

func keyInspect(t *testing.T, c *pgx.Conn, fn, other string) keyObjects {
	t.Helper()
	var s keyObjects
	err := c.QueryRow(t.Context(), `SELECT coalesce(to_regprocedure($1)::oid,0),
        coalesce(to_regclass('public.key_dependent')::oid,0),
        coalesce(jsonb_agg(jsonb_build_array(oid,pg_get_functiondef(oid),proowner,proacl,
            has_function_privilege(oid,'EXECUTE')) ORDER BY oid)::text,'[]')
        FROM pg_proc WHERE oid IN (to_regprocedure($1),to_regprocedure($2))`,
		fn+keyArgs, other+keyArgs).Scan(&s.targetOID, &s.viewOID, &s.definitions)
	if err != nil {
		t.Fatal(pg16ErrorCode(err))
	}
	s.target = keyBehavior(t, c, fn)
	s.other = keyBehavior(t, c, other)
	if s.viewOID != 0 && !repositoryValue[bool](t, c, "SELECT count(*)=1 AND bool_and(hit) IS TRUE FROM public.key_dependent") {
		t.Fatal("dependent view lost its hit")
	}
	return s
}

type keyRefusal struct {
	id, code, red string
}

// I6, I10 and I11 are driver trials. Each refusal leaves a dirty
// destination, so only the embedded clone template is reusable.
func (tc keyRefusal) probe(t *testing.T, m keyMigration, fn, other string, edited bool) string {
	t.Helper()
	dsn := pgtest.NewURL(t)
	observe := func() *pgx.Conn { return clockRead(t, dsn) }
	c := observe()
	m.predecessor(t, dsn, c)
	keySeed(t, c, "Owner/Repo", "occupied")
	base := opCatSnapshot(t, c)
	up := tc.id == "I6"
	destination := m.version
	if !up {
		if err := op137Step(dsn, m.pairs(t), true); err != nil {
			t.Fatalf("install pair: %s", pg16ErrorCode(err))
		}
		checkReceiptVersion(t, dsn, c, m.version, false)
		destination--
	}
	pairs := m.pairs(t)
	want, wantOther := keyLive, keyLive
	switch tc.id {
	case "I6":
		repositoryExec(t, c, "CREATE FUNCTION "+fn+keyArgs+" RETURNS boolean LANGUAGE sql AS 'SELECT true'")
		want, wantOther = keyDecoy, keyAbsent
		if edited {
			migrationVariant(t, pairs, m.up, "CREATE FUNCTION "+fn+keyArgs, "CREATE OR REPLACE FUNCTION "+fn+keyArgs)
		}
	case "I10":
		repositoryExec(t, c, "DROP FUNCTION "+fn+keyArgs)
		want = keyAbsent
		if edited {
			migrationVariant(t, pairs, m.down, "DROP FUNCTION ", "DROP FUNCTION IF EXISTS ")
		}
	case "I11":
		repositoryExec(t, c, "CREATE VIEW public.key_dependent AS SELECT "+fn+"(repo,idempotency_key) AS hit FROM public.runs WHERE idempotency_key IS NOT NULL")
		if edited {
			migrationVariant(t, pairs, m.down, " RESTRICT;", " CASCADE;")
		}
	}
	planted := keyInspect(t, c, fn, other)
	if planted.target != want || planted.other != wantOther || (planted.viewOID != 0) != (tc.id == "I11") || (planted.targetOID == 0) != (want == keyAbsent) {
		t.Fatalf("%s wrong initial callable objects: %s, %s", tc.id, planted.target, planted.other)
	}
	before := opCatSnapshot(t, c)
	err := op137Step(dsn, pairs, up)
	read := observe()
	got := keyInspect(t, read, fn, other)
	if err != nil {
		refusal := migrationRefusal{code: tc.code}
		switch tc.id {
		case "I6":
			refusal.reason = fmt.Sprintf(`function "%s" already exists with same argument types`, strings.TrimPrefix(fn, "public."))
		case "I10":
			refusal.reason = "function " + fn + "(text, text) does not exist"
		case "I11":
			refusal.reason = "cannot drop desired object(s) because other objects depend on them"
			refusal.dependent = "view public.key_dependent depends on function " + fn + "(text,text)"
		}
		refusal.check(t, dsn, observe, before, destination, err)
		if got != planted {
			t.Fatal("refusal changed a definition, OID, effective access or call result")
		}
		return ""
	}
	checkReceiptVersion(t, dsn, read, destination, false)
	after := opCatSnapshot(t, read)
	if up {
		if got.targetOID != planted.targetOID || got.target != keyLive || got.other != keyLive || got.definitions == planted.definitions {
			t.Fatal("expected replacement at the original OID and installation of the sibling")
		}
		keyInstalled(t, read)
		keyPrevious(t, read, base, after)
		return "overwrote callable decoy"
	}
	base.journal = after.journal
	if after != base || got.target != keyAbsent || got.other != keyAbsent || got.viewOID != 0 || got.definitions != "[]" {
		t.Fatal("permissive down did not remove precisely the remaining objects")
	}
	if planted.viewOID != 0 {
		return "destroyed dependent view"
	}
	return "dropped remaining signature"
}

// Each probe owns the clone, dirty journal and migration variant it uses.
func TestReceiptKeyMigrationRefusals(t *testing.T) {
	t.Parallel()
	m := keyFiles(t)
	for i, fn := range keyFunctions {
		for _, tc := range []keyRefusal{
			{"I6", "42723", "overwrote callable decoy"},
			{"I10", "42883", "dropped remaining signature"},
			{"I11", "2BP01", "destroyed dependent view"},
		} {
			t.Run(tc.id+"/"+fn, func(t *testing.T) {
				keyCounterfactual(t, tc.id+" "+fn, tc.red, func(edited bool) string {
					return tc.probe(t, m, fn, keyFunctions[1-i], edited)
				})
			})
		}
	}
}
