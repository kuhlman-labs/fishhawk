package postgres_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

func TestReceiptCutoverCatalog(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		dsn := startContainer(t)
		historicalPrefix(t, dsn, "0139")
		db := historicalOpen(t, timer, dsn, 139)
		checkReceiptVersion(t, dsn, db.reader, 139, false)
		cutoverCheck(t, db.reader)
	})
	t.Run("upgrade", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := clockClone(t, timer)
		populateProgressHistory(t, db)
		db.boundRun(t)
		repositoryExec(t, db.writer, clockInsertRun, uuid.New(), "succeeded")
		before := opCatSnapshot(t, db.reader)
		if err := op137Step(db.url, cutoverPairs(t), true); err != nil {
			t.Fatal(err)
		}
		read := clockRead(t, db.url)
		checkReceiptVersion(t, db.url, read, 139, false)
		cutoverCheck(t, read)
		cutoverPrevious(t, read, before)
	})
	t.Run("repeat", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := cutoverClone(t, timer)
		before := cutoverCheck(t, db.reader)
		if err := op137Step(db.url, cutoverPairs(t), true); err != nil {
			t.Fatal(err)
		}
		if cutoverCheck(t, clockRead(t, db.url)) != before {
			t.Error("repeat up changed catalog, dependencies, rows or journal xmin")
		}
	})
	t.Run("template", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		dsn := pgtest.NewURL(t)
		read := clockRead(t, dsn)
		timer.version = repositoryValue[int](t, read, "SELECT current_setting('server_version_num')::int")
		timer.ready()
		// Even MigrateVersion opens a migrator. Inspect the clone first.
		before := cutoverCheck(t, read)
		checkReceiptVersion(t, dsn, read, highestEmbeddedMigration(t), false)
		if err := postgres.MigrateUp(dsn); err != nil {
			t.Fatal(err)
		}
		if opCatSnapshot(t, clockRead(t, dsn)) != before {
			t.Error("opening the migrator or repeating up changed the template clone")
		}
	})
}

// Inspect the installed objects independently of the down file. clockCheck
// includes both earlier barriers, the TRUE/NULL seed and all tracker uses.
func cutoverCheck(t *testing.T, read *pgx.Conn) opCatState {
	t.Helper()
	s := clockCheck(t, read)
	if s.cutoverOID == 0 || s.guardOID == 0 || s.triggerOID == 0 || s.cutoverRows != "[]" || s.rows != "[]" {
		t.Fatalf("expected visible empty receipts and observation with guard, got receipts=%s heap=%d rows=%s routine=%d trigger=%d",
			s.rows, s.cutoverOID, s.cutoverRows, s.guardOID, s.triggerOID)
	}
	if !repositoryValue[bool](t, read, `SELECT count(*)=2 AND bool_and((tgname,tgfoid) IN (
		('runs_set_updated_at','public.fishhawk_set_updated_at()'::regprocedure),
		('zz_repo_bind_time','public.fishhawk_keep_repo_bind_time()'::regprocedure)))
		FROM pg_trigger WHERE tgrelid='public.runs'::regclass AND NOT tgisinternal`) {
		t.Error("unexpected runs trigger attachment or binding")
	}
	opPrivOwnerOnly(t, read, cutoverTable)
	if !repositoryValue[bool](t, read, `SELECT c.relkind='r' AND c.relpersistence='p' AND am.amname='heap'
		AND c.reloftype=0 AND NOT c.relispartition AND NOT EXISTS (SELECT FROM pg_inherits WHERE inhrelid=c.oid OR inhparent=c.oid)
		AND c.relrowsecurity AND c.relforcerowsecurity AND r.typrelid=c.oid AND r.typtype='c'
		AND r.oid='public.receipt_cutover_observation'::regtype AND r.typowner=c.relowner
		AND a.oid='public._receipt_cutover_observation'::regtype AND a.typelem=r.oid AND a.typtype='b' AND a.typowner=c.relowner
		FROM pg_class c JOIN pg_am am ON am.oid=c.relam JOIN pg_type r ON r.oid=c.reltype
		JOIN pg_type a ON a.oid=r.typarray WHERE c.oid=$1`, s.cutoverOID) {
		t.Error("unexpected observation heap, RLS or row/array types")
	}
	if !repositoryValue[bool](t, read, `SELECT array_agg(attnum||':'||attname||':'||format_type(atttypid,atttypmod)
		ORDER BY attnum)=ARRAY['1:singleton:boolean','2:database_service:text','3:migration_version:bigint',
			'4:observation_id:uuid','5:observed_at:timestamp with time zone','6:backend_pid:integer','7:backend_start:timestamp with time zone']
		AND bool_and(attnotnull AND NOT attisdropped AND attislocal AND attinhcount=0 AND attndims=0
			AND attidentity='' AND attgenerated='' AND NOT atthasdef AND NOT atthasmissing
			AND attcollation=(SELECT typcollation FROM pg_type WHERE oid=atttypid))
		AND NOT EXISTS (SELECT FROM pg_attrdef WHERE adrelid=$1)
		FROM pg_attribute WHERE attrelid=$1 AND attnum>0`, s.cutoverOID) {
		t.Error("unexpected observation columns, types, nullability or defaults")
	}
	cutoverKeys(t, read, s.cutoverOID)
	cutoverGuard(t, read, s)
	return s
}

func cutoverKeys(t *testing.T, read *pgx.Conn, oid uint32) {
	t.Helper()
	const spaces = "' \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'::text"
	checks := map[string]string{
		"singleton": "(singleton IS TRUE)",
		"service":   `(((database_service COLLATE "C") <> ''::text) AND ((database_service COLLATE "C") = btrim(database_service, ` + spaces + `)) AND ((database_service COLLATE "C") !~ '[[:cntrl:]]'::text))`,
		"version":   "(migration_version > 139)",
		"id":        "(observation_id <> '00000000-0000-0000-0000-000000000000'::uuid)",
		"instant":   "isfinite(observed_at)",
		"pid":       "(backend_pid > 0)",
		"start":     "isfinite(backend_start)",
		"inert":     "false",
	}
	got := repositoryValue[map[string]string](t, read, `SELECT jsonb_object_agg(conname,pg_get_expr(conbin,conrelid))
		FROM pg_constraint WHERE conrelid=$1 AND contype='c'`, oid)
	for suffix, want := range checks {
		if expr := got["receipt_cutover_observation_"+suffix]; expr != want {
			t.Errorf("observation check %s = %q, want %q", suffix, expr, want)
		}
	}
	if !repositoryValue[bool](t, read, `SELECT count(*)=$2 AND bool_and(conrelid=$1 AND convalidated AND conislocal
		AND NOT condeferrable AND NOT condeferred AND (contype<>'c' OR NOT connoinherit))
		AND count(*) FILTER (WHERE contype='p' AND conname='receipt_cutover_observation_pkey'
			AND conkey=ARRAY[1]::smallint[] AND conindid=to_regclass('public.receipt_cutover_observation_pkey'))=1
		FROM pg_constraint WHERE conrelid=$1 OR confrelid=$1`, oid, len(checks)+1) {
		t.Error("unexpected observation constraints, validation or primary key")
	}
	if !repositoryValue[bool](t, read, `SELECT count(*)=1 AND bool_and(i.indisprimary AND i.indisunique
		AND i.indimmediate AND i.indisready AND i.indisvalid AND i.indislive AND r.relkind='i'
		AND r.relpersistence='p' AND r.relowner=current_user::regrole AND pg_get_indexdef(i.indexrelid)=
		'CREATE UNIQUE INDEX receipt_cutover_observation_pkey ON public.receipt_cutover_observation USING btree (singleton)')
		FROM pg_index i JOIN pg_class r ON r.oid=i.indexrelid WHERE i.indrelid=$1`, oid) {
		t.Error("expected only the observation primary btree")
	}
}

const cutoverBody = `
BEGIN
    RAISE EXCEPTION 'receipt_cutover_observation is immutable';
END
`

func cutoverGuard(t *testing.T, read *pgx.Conn, s opCatState) {
	t.Helper()
	if !repositoryValue[bool](t, read, `SELECT pg_get_userbyid(p.proowner)=current_user AND p.prokind='f'
		AND p.pronargs=0 AND p.proallargtypes IS NULL AND p.prorettype='trigger'::regtype AND NOT p.proretset
		AND l.lanname='plpgsql' AND p.provolatile='v' AND NOT p.prosecdef AND NOT p.proisstrict
		AND NOT p.proleakproof AND p.proparallel='u' AND p.prosrc=$2
		AND p.proconfig=ARRAY['search_path=pg_catalog, pg_temp']
		AND (SELECT count(*)=1 AND bool_and(grantee=p.proowner AND grantor=p.proowner
			AND privilege_type='EXECUTE' AND NOT is_grantable)
			FROM aclexplode(coalesce(p.proacl,acldefault('f',p.proowner))))
		FROM pg_proc p JOIN pg_language l ON l.oid=p.prolang WHERE p.oid=$1`, s.guardOID, cutoverBody) {
		t.Error("unexpected guard signature, owner, body, settings or EXECUTE grants")
	}
	if !repositoryValue[bool](t, read, `SELECT count(*)=1 AND bool_and(oid=$3 AND tgrelid=$1 AND tgfoid=$2
		AND tgname='receipt_cutover_observation_immutable' AND tgtype=58 AND tgenabled='A' AND NOT tgisinternal
		AND tgconstraint=0 AND tgparentid=0 AND tgnargs=0 AND tgargs=''::bytea AND tgattr=''::int2vector
		AND tgqual IS NULL AND tgoldtable IS NULL AND tgnewtable IS NULL)
		FROM pg_trigger WHERE tgrelid=$1 OR tgfoid=$2`, s.cutoverOID, s.guardOID, s.triggerOID) {
		t.Error("expected only the ALWAYS statement guard before UPDATE, DELETE and TRUNCATE")
	}
}
