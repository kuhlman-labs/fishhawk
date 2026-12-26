package postgres_test

import (
	"errors"
	"io/fs"
	"maps"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const (
	cutoverUp            = "0139_receipt_cutover_observation.up.sql"
	cutoverDown          = "0139_receipt_cutover_observation.down.sql"
	cutoverTable         = "public.receipt_cutover_observation"
	cutoverRoutine       = "public.fishhawk_reject_cutover_observation_change()"
	cutoverTrigger       = "receipt_cutover_observation_immutable"
	cutoverBarrier       = "receipt_cutover_observation_inert"
	cutoverAlter         = "ALTER TABLE " + cutoverTable + " "
	cutoverRemoveBarrier = cutoverAlter + "DROP CONSTRAINT " + cutoverBarrier
	cutoverValues        = "(@singleton,@database_service,@migration_version,@observation_id,@observed_at,@backend_pid,@backend_start)"
	cutoverInsert        = "INSERT INTO " + cutoverTable + " VALUES " + cutoverValues
)

func cutoverPairs(t *testing.T) fstest.MapFS {
	t.Helper()
	pairs := clockPairs(t)
	for _, name := range []string{cutoverUp, cutoverDown} {
		data, err := fs.ReadFile(postgres.Migrations(), name)
		if err != nil {
			t.Fatal(err)
		}
		pairs[name] = &fstest.MapFile{Data: data}
	}
	return pairs
}

func cutoverClone(t *testing.T, timer *pg16Timing) historicalDB {
	t.Helper()
	dsn := pgtest.NewURL(t)
	downThrough(t, dsn, "0140")
	db := historicalOpen(t, timer, dsn, 139)
	checkReceiptVersion(t, dsn, db.reader, 139, false)
	return db
}

// Account for the statement trigger separately. Every runs trigger (including
// the 0138 FK internals) and every earlier routine must remain identical.
func cutoverPrevious(t *testing.T, read *pgx.Conn, before opCatState) {
	t.Helper()
	after := clockCheck(t, read)
	if before.cutoverOID != 0 || before.guardOID != 0 || before.triggerOID != 0 ||
		after.cutoverOID == 0 || after.guardOID == 0 || after.triggerOID == 0 || after.cutoverRows != "[]" ||
		!repositoryValue[bool](t, read, `SELECT count(*)=1 AND bool_and(oid=$3 AND tgfoid=$2 AND tgrelid=$1
			AND tgname='receipt_cutover_observation_immutable' AND tgtype=58 AND tgenabled='A'
			AND NOT tgisinternal AND tgattr=''::int2vector AND tgqual IS NULL AND tgnargs=0)
			FROM pg_trigger WHERE tgrelid=$1 OR tgfoid=$2`, after.cutoverOID, after.guardOID, after.triggerOID) {
		t.Fatalf("expected new visible empty observation and sole ALWAYS guard, got heap=%d guard=%d trigger=%d rows=%s",
			after.cutoverOID, after.guardOID, after.triggerOID, after.cutoverRows)
	}
	opCatDeltaWithTrigger(t, read, before, after, after.cutoverOID, after.guardOID, after.triggerOID)
	before.catalog, before.edges, before.journal = after.catalog, after.edges, after.journal
	before.cutoverOID, before.guardOID, before.triggerOID = after.cutoverOID, after.guardOID, after.triggerOID
	before.cutoverVisibility, before.cutoverRows = after.cutoverVisibility, after.cutoverRows
	if before != after {
		t.Error("0139 changed prior rows, xmin, identities, progress, clocks, receipts, defaults or sequences")
	}
}

func cutoverValid(t *testing.T, w *pgx.Conn) pgx.StrictNamedArgs {
	t.Helper()
	start := pg16ReadActivity(t, t.Context(), w, pg16OwnActivity, w.Config().User, false)
	return pgx.StrictNamedArgs{
		"singleton": true, "database_service": "primary EU", "migration_version": int64(140),
		"observation_id": uuid.New(), "observed_at": repositoryValue[time.Time](t, w, "SELECT clock_timestamp()"),
		"backend_pid": w.PgConn().PID(), "backend_start": *start,
	}
}

// Require exactly the supplied tuple, without allowing a filtered zero.
// Return xmin too, so a same-value rewrite is observable across sessions.
func cutoverCheckRow(t *testing.T, read *pgx.Conn, row pgx.StrictNamedArgs) string {
	t.Helper()
	return repositoryValue[string](t, read, `SELECT xmin::text FROM public.receipt_cutover_observation r
		WHERE NOT row_security_active(r.tableoid) AND (SELECT count(*) FROM public.receipt_cutover_observation)=1
		AND r IS NOT DISTINCT FROM ROW`+cutoverValues+"::"+cutoverTable, row)
}

func cutoverReject(t *testing.T, w *pgx.Conn, row pgx.StrictNamedArgs, code, constraint, column string) {
	t.Helper()
	_, err := w.Exec(t.Context(), cutoverInsert, row)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != code || pg.ConstraintName != constraint || pg.ColumnName != column ||
		(code != "22P02" && (pg.SchemaName != "public" || pg.TableName != "receipt_cutover_observation")) ||
		(code == "22P02" && !strings.Contains(pg.Message, `invalid input syntax for type uuid: "malformed"`)) {
		t.Errorf("want %s constraint=%q column=%q, got %v", code, constraint, column, err)
	}
}

func TestReceiptCutoverBarrier(t *testing.T) {
	t.Run("owner", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := cutoverClone(t, timer)
		if !repositoryValue[bool](t, db.writer, `SELECT pg_get_userbyid(relowner)=current_user AND NOT row_security_active(oid)
			FROM pg_class WHERE oid='public.receipt_cutover_observation'::regclass`) {
			t.Fatal("need fully visible owner")
		}
		cutoverReject(t, db.writer, cutoverValid(t, db.writer), "23514", cutoverBarrier, "")
		if got := opCatSnapshot(t, clockRead(t, db.url)).cutoverRows; got != "[]" {
			t.Errorf("durable observations after barrier denial: %s", got)
		}
	})
}

func TestReceiptCutoverValues(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := cutoverClone(t, timer)
	w := db.writer
	repositoryExec(t, w, cutoverRemoveBarrier)
	valid := cutoverValid(t, w)
	repositoryExec(t, w, "BEGIN")
	probe := func(name, field string, value any, code, suffix string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			op137Savepoint(t, w, func() {
				row := maps.Clone(valid)
				row[field] = value
				var constraint, column string
				if suffix != "" {
					constraint = "receipt_cutover_observation_" + suffix
				}
				if code == "23502" {
					column = field
				}
				cutoverReject(t, w, row, code, constraint, column)
			})
		})
	}
	for field := range valid {
		probe("null-"+field, field, nil, "23502", "")
	}
	probe("false-singleton", "singleton", false, "23514", "singleton")
	for name, value := range map[string]string{
		"empty-service": "", "whitespace-only": "\u00a0 \u3000", "leading": "\u2002db",
		"trailing": "db\u202f", "control": "db\x1f1", "del": "db\x7f1",
	} {
		probe(name, "database_service", value, "23514", "service")
	}
	for name, value := range map[string]int{"zero": 0, "negative": -1} {
		probe(name+"-version", "migration_version", value, "23514", "version")
		probe(name+"-pid", "backend_pid", value, "23514", "pid")
	}
	probe("version-139", "migration_version", 139, "23514", "version")
	probe("zero-uuid", "observation_id", uuid.Nil, "23514", "id")
	probe("malformed-uuid", "observation_id", "malformed", "22P02", "")
	for field, suffix := range map[string]string{"observed_at": "instant", "backend_start": "start"} {
		probe(field+"-positive", field, pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}, "23514", suffix)
		probe(field+"-negative", field, pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}, "23514", suffix)
	}
	if !repositoryValue[bool](t, w, `SELECT attnotnull FROM pg_attribute
		WHERE attrelid='public.receipt_cutover_observation'::regclass AND attname='singleton'`) {
		t.Error("singleton must be NOT NULL even with a primary key")
	}
	op137Rollback(t, w, "ROLLBACK")
	repositoryExec(t, w, cutoverInsert, valid)
	xmin := cutoverCheckRow(t, db.reader, valid)
	t.Run("duplicate", func(t *testing.T) {
		other := cutoverValid(t, db.reader)
		other["database_service"], other["migration_version"] = "secondary", 141
		cutoverReject(t, w, other, "23505", "receipt_cutover_observation_pkey", "")
		if cutoverCheckRow(t, clockRead(t, db.url), valid) != xmin {
			t.Error("duplicate changed the committed observation")
		}
	})
}

func TestReceiptCutoverImmutable(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := cutoverClone(t, timer)
	w := db.writer
	repositoryExec(t, w, cutoverRemoveBarrier)
	row := cutoverValid(t, w)
	repositoryExec(t, w, cutoverInsert, row)
	xmin := cutoverCheckRow(t, db.reader, row)
	before := opCatSnapshot(t, db.reader)
	check := func(name, query string, args ...any) {
		t.Run(name, func(t *testing.T) {
			_, err := w.Exec(t.Context(), query, args...)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != "receipt_cutover_observation is immutable" ||
				!strings.Contains(pg.Where, "fishhawk_reject_cutover_observation_change()") {
				t.Errorf("want immutable trigger refusal, got %v", err)
			}
			read := clockRead(t, db.url)
			if opCatSnapshot(t, read) != before || cutoverCheckRow(t, read, row) != xmin {
				t.Error("immutable operation changed committed observation or xmin")
			}
		})
	}
	check("update", "UPDATE "+cutoverTable+" SET migration_version=141")
	check("same-value", "UPDATE "+cutoverTable+" SET singleton=singleton")
	check("upsert", cutoverInsert+" ON CONFLICT (singleton) DO UPDATE SET migration_version=141", row)
	check("merge", "MERGE INTO "+cutoverTable+` AS target USING (VALUES (true)) AS source(singleton)
		ON target.singleton=source.singleton WHEN MATCHED THEN UPDATE SET migration_version=141`)
	check("delete", "DELETE FROM "+cutoverTable)
	check("truncate", "TRUNCATE "+cutoverTable)
	if pg16ReadFlags(t, t.Context(), w).super {
		repositoryExec(t, w, "SET session_replication_role=replica")
		check("replica", "DELETE FROM "+cutoverTable)
	} else {
		t.Log("replica not run: session_replication_role change reserved for the superuser fixture")
	}
}

func TestReceiptCutoverSnapshotExclusions(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := cutoverClone(t, timer)
	w := db.writer
	before := planDefectLegacySnapshot(t, db.reader, false)
	repositoryExec(t, w, "BEGIN")
	defer op137Rollback(t, w, "ROLLBACK")
	const dropPK = cutoverAlter + "DROP CONSTRAINT receipt_cutover_observation_pkey; "
	const events = " BEFORE DELETE OR UPDATE OR TRUNCATE ON "
	const call = " FOR EACH STATEMENT EXECUTE FUNCTION "
	for _, tc := range []struct{ name, ddl string }{
		{"near-index", dropPK + "CREATE UNIQUE INDEX receipt_cutover_observation_pkey ON " + cutoverTable + "(singleton)"},
		{"wrong-key", dropPK + cutoverAlter + "ADD CONSTRAINT receipt_cutover_observation_pkey PRIMARY KEY (backend_pid)"},
		{"extra-check", cutoverAlter + "ADD CONSTRAINT receipt_cutover_observation_extra CHECK (backend_pid>1)"},
		{"other-relation", "ALTER TABLE public.runs ADD CONSTRAINT receipt_cutover_observation_inert CHECK (false) NOT VALID"},
		{"other-trigger", "CREATE TRIGGER other_guard" + events + cutoverTable + call + cutoverRoutine + "; " + cutoverAlter + "ENABLE ALWAYS TRIGGER other_guard"},
		{"changed-binding", "CREATE OR REPLACE TRIGGER " + cutoverTrigger + events + cutoverTable + call + "public.fishhawk_set_updated_at(); " + cutoverAlter + "ENABLE ALWAYS TRIGGER " + cutoverTrigger},
		{"runs-trigger", "CREATE TRIGGER " + cutoverTrigger + events + "public.runs" + call + cutoverRoutine + "; ALTER TABLE public.runs ENABLE ALWAYS TRIGGER " + cutoverTrigger},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op137Savepoint(t, w, func() {
				repositoryExec(t, w, tc.ddl)
				if planDefectLegacySnapshot(t, w, false) == before {
					t.Errorf("legacy snapshot hid %s", tc.ddl)
				}
			})
			if planDefectLegacySnapshot(t, w, false) != before {
				t.Fatal("near miss survived rollback")
			}
		})
	}
}

const (
	cutoverMarker      = "0139 down: expected exactly one dirty 138 migration marker"
	cutoverRel         = " FROM pg_class WHERE oid='public.receipt_cutover_observation'::regclass"
	cutoverProc        = " FROM pg_proc WHERE oid='public.fishhawk_reject_cutover_observation_change()'::regprocedure"
	cutoverConstraints = " FROM pg_constraint WHERE conrelid='public.receipt_cutover_observation'::regclass AND "
	cutoverDirty       = "UPDATE public.schema_migrations SET version=138, dirty=true"
)

// A permissive variant must reach a real CREATE or DROP, not just return
// normally. Inspect the transaction before rolling back the savepoint.
func cutoverTrial(t *testing.T, w *pgx.Conn, sql, refusal string, up bool) {
	t.Helper()
	_, err := w.Exec(t.Context(), sql)
	if err == nil {
		present := repositoryValue[bool](t, w, `SELECT to_regclass('public.receipt_cutover_observation') IS NOT NULL
			AND to_regprocedure('public.fishhawk_reject_cutover_observation_change()') IS NOT NULL
			AND EXISTS (SELECT FROM pg_trigger WHERE tgrelid=to_regclass('public.receipt_cutover_observation')
				AND tgname='receipt_cutover_observation_immutable'
				AND tgfoid=to_regprocedure('public.fishhawk_reject_cutover_observation_change()'))`)
		absent := repositoryValue[bool](t, w, `SELECT to_regclass('public.receipt_cutover_observation') IS NULL
			AND to_regprocedure('public.fishhawk_reject_cutover_observation_change()') IS NULL
			AND NOT EXISTS (SELECT FROM pg_trigger WHERE tgname='receipt_cutover_observation_immutable')`)
		if refusal != "" || present != up || absent == up {
			t.Errorf("want %q, reached end with observation, routine and trigger present=%t absent=%t", refusal, present, absent)
		}
		return
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != refusal || pg.Detail != opDownAdvice {
		t.Errorf("want P0001 %q with recovery detail, got %v", refusal, err)
	}
}

// One transient witness per guard family. Use the real file inside the
// savepoint. Setup assertions run before the body and cannot satisfy it.
func TestReceiptCutoverGuards(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := cutoverClone(t, timer)
	w := db.writer
	before := opCatSnapshot(t, db.reader)
	trial := func(name string, body func(*testing.T)) {
		t.Run(name, func(t *testing.T) {
			begin := "BEGIN"
			if name == "isolation" {
				begin += " ISOLATION LEVEL REPEATABLE READ"
			}
			repositoryExec(t, w, begin)
			defer op137Rollback(t, w, "ROLLBACK")
			op137Savepoint(t, w, func() {
				repositoryExec(t, w, cutoverDirty)
				body(t)
			})
			if opCatSnapshot(t, clockRead(t, db.url)) != before {
				t.Error("guard trial changed committed objects, dependencies, data or journal")
			}
		})
	}
	down := string(cutoverPairs(t)[cutoverDown].Data)
	for _, tc := range []struct{ name, setup, witness, refusal string }{
		{"success", "", "", ""},
		{"up-array", "CREATE TYPE public._receipt_cutover_observation AS (v int)",
			"SELECT typtype='c' FROM pg_type WHERE oid='public._receipt_cutover_observation'::regtype",
			"0139 up: public._receipt_cutover_observation type name collision"},
		{"up-acl", "GRANT SELECT ON " + cutoverTable + " TO PUBLIC",
			"SELECT EXISTS (SELECT FROM aclexplode(relacl) WHERE grantee=0 AND privilege_type='SELECT')" + cutoverRel,
			"0139 up: receipt_cutover_observation requires owner-only table and column ACLs"},
		{"up-execute", "GRANT EXECUTE ON FUNCTION " + cutoverRoutine + " TO PUBLIC",
			"SELECT EXISTS (SELECT FROM aclexplode(proacl) WHERE grantee=0 AND privilege_type='EXECUTE')" + cutoverProc,
			"0139 up: fishhawk_reject_cutover_observation_change requires owner-only EXECUTE"},
	} {
		trial(tc.name, func(t *testing.T) {
			cutoverTrial(t, w, down, "", false)
			repositoryExec(t, w, "UPDATE public.schema_migrations SET version=139")
			pairs := cutoverPairs(t)
			if tc.name == "up-array" {
				repositoryExec(t, w, opDownProbe(tc.setup, tc.witness))
			} else if tc.setup != "" {
				const block = "DO $$\nDECLARE"
				migrationVariant(t, pairs, cutoverUp, block, opDownProbe(tc.setup, tc.witness)+block)
			}
			cutoverTrial(t, w, string(pairs[cutoverUp].Data), tc.refusal, true)
		})
	}

	// This role and its membership exist only inside the owner savepoint.
	role := pgx.Identifier{"cutover-" + uuid.NewString()}.Sanitize()
	for _, tc := range []struct{ name, setup, witness, refusal string }{
		{"isolation", "SELECT 1", "SELECT current_setting('transaction_isolation')='repeatable read'", "0139 down: requires READ COMMITTED"},
		{"marker", "UPDATE public.schema_migrations SET dirty=false", "SELECT version=138 AND NOT dirty FROM public.schema_migrations", cutoverMarker},
		{"tracker", clockAttach, "SELECT EXISTS(SELECT FROM pg_trigger WHERE tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure AND tgrelid='public.runs'::regclass)",
			"0139 down: missing or attached fishhawk_track_run_terminal_clock()"},
		{"runs", "ALTER TABLE public.runs DISABLE TRIGGER zz_repo_bind_time",
			"SELECT tgenabled='D' FROM pg_trigger WHERE tgrelid='public.runs'::regclass AND tgname='zz_repo_bind_time'",
			"0139 down: unexpected public.runs triggers"},
		{"relation", cutoverAlter + "SET UNLOGGED", "SELECT relpersistence='u'" + cutoverRel,
			"0139 down: unexpected receipt_cutover_observation relation or row types"},
		{"owner", "CREATE ROLE " + role + " NOLOGIN; GRANT " + role + " TO CURRENT_USER WITH INHERIT TRUE, SET TRUE; " +
			"GRANT CREATE ON SCHEMA public TO " + role + "; " + cutoverAlter + "OWNER TO " + role,
			"SELECT pg_get_userbyid(relowner)<>current_user" + cutoverRel, "0139 down: unexpected receipt_cutover_observation owner"},
		{"columns", cutoverAlter + "ADD COLUMN extra int",
			"SELECT attnum=8 FROM pg_attribute WHERE attrelid='public.receipt_cutover_observation'::regclass AND attname='extra'",
			"0139 down: unexpected receipt_cutover_observation columns"},
		{"stored-row", cutoverRemoveBarrier, "SELECT count(*)=1 FROM " + cutoverTable,
			"0139 down: receipt_cutover_observation is not empty"},
		{"barrier", cutoverRemoveBarrier, "SELECT count(*)=0" + cutoverConstraints + "conname='receipt_cutover_observation_inert'",
			"0139 down: missing or invalid receipt_cutover_observation_inert barrier"},
		{"rls", cutoverAlter + "NO FORCE ROW LEVEL SECURITY", "SELECT NOT relforcerowsecurity" + cutoverRel,
			"0139 down: receipt_cutover_observation requires forced RLS without policies"},
		{"acl", "GRANT SELECT (singleton) ON " + cutoverTable + " TO PUBLIC",
			"SELECT attacl IS NOT NULL FROM pg_attribute WHERE attrelid='public.receipt_cutover_observation'::regclass AND attnum=1",
			"0139 down: receipt_cutover_observation requires owner-only table and column ACLs"},
		{"values", cutoverAlter + "DROP CONSTRAINT receipt_cutover_observation_version",
			"SELECT count(*)=0" + cutoverConstraints + "conname='receipt_cutover_observation_version'",
			"0139 down: missing or invalid receipt_cutover_observation value checks"},
		{"pk", cutoverAlter + "DROP CONSTRAINT receipt_cutover_observation_pkey", "SELECT count(*)=0" + cutoverConstraints + "contype='p'",
			"0139 down: missing or invalid receipt_cutover_observation_pkey"},
		{"routine", "ALTER FUNCTION " + cutoverRoutine + " STABLE", "SELECT provolatile='s'" + cutoverProc,
			"0139 down: missing or altered fishhawk_reject_cutover_observation_change()"},
		{"execute", "GRANT EXECUTE ON FUNCTION " + cutoverRoutine + " TO PUBLIC",
			"SELECT EXISTS (SELECT FROM aclexplode(proacl) WHERE grantee=0 AND privilege_type='EXECUTE')" + cutoverProc,
			"0139 down: fishhawk_reject_cutover_observation_change requires owner-only EXECUTE"},
		{"trigger", cutoverAlter + "DISABLE TRIGGER " + cutoverTrigger,
			"SELECT tgenabled='D' FROM pg_trigger WHERE tgrelid='public.receipt_cutover_observation'::regclass AND tgname='receipt_cutover_observation_immutable'",
			"0139 down: missing or invalid receipt_cutover_observation_immutable trigger"},
		{"dependencies", "CREATE SEQUENCE public.cutover_owned OWNED BY " + cutoverTable + ".backend_pid",
			`SELECT EXISTS(SELECT FROM pg_depend WHERE classid='pg_class'::regclass AND objid='public.cutover_owned'::regclass
				AND refclassid='pg_class'::regclass AND refobjid='public.receipt_cutover_observation'::regclass AND refobjsubid=6 AND deptype='a')`,
			"0139 down: unexpected dependency on receipt_cutover_observation"},
	} {
		trial(tc.name, func(t *testing.T) {
			repositoryExec(t, w, tc.setup)
			if tc.name == "stored-row" {
				row := cutoverValid(t, w)
				repositoryExec(t, w, cutoverInsert, row)
				cutoverCheckRow(t, w, row)
			}
			if !repositoryValue[bool](t, w, tc.witness) {
				t.Fatal("missing guard fixture")
			}
			cutoverTrial(t, w, down, tc.refusal, false)
		})
	}
}
