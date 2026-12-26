package postgres_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// Pin prosrc independently of the down guard, including whitespace.
const clockBody = `
DECLARE
    was_terminal boolean := false;
    is_terminal boolean;
BEGIN
    IF TG_RELID <> 'public.runs'::pg_catalog.regclass THEN
        RAISE EXCEPTION 'fishhawk_track_run_terminal_clock requires public.runs';
    END IF;
    IF TG_WHEN <> 'AFTER' OR TG_LEVEL <> 'ROW' OR TG_OP NOT IN ('INSERT', 'UPDATE') THEN
        RAISE EXCEPTION 'fishhawk_track_run_terminal_clock requires AFTER INSERT OR UPDATE FOR EACH ROW';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        was_terminal := OLD.state IN ('succeeded', 'failed', 'cancelled');
    END IF;
    is_terminal := NEW.state IN ('succeeded', 'failed', 'cancelled');
    IF is_terminal AND NOT was_terminal THEN
        INSERT INTO public.run_terminal_clocks (run_id, terminal_since)
        VALUES (NEW.id, pg_catalog.clock_timestamp());
    ELSIF was_terminal AND NOT is_terminal THEN
        DELETE FROM public.run_terminal_clocks WHERE run_id = OLD.id;
    END IF;
    RETURN NEW;
END
`

func clockCheck(t *testing.T, read *pgx.Conn) opCatState {
	t.Helper()
	s := opCatSnapshot(t, read)
	t.Logf("clock=%d routine=%d rows=%s journal=%s", s.clockOID, s.trackerOID, s.clockRows, s.journal)
	if s.clockOID == 0 || s.trackerOID == 0 || s.clockRows != "[]" {
		t.Fatal("want visible empty clock and installed routine")
	}
	opCatCheck(t, read)
	if !repositoryValue[bool](t, read, `SELECT c.relkind='r' AND c.relpersistence='p' AND am.amname='heap'
		AND NOT c.relispartition AND NOT EXISTS (SELECT FROM pg_inherits WHERE inhrelid=c.oid OR inhparent=c.oid)
		AND c.relowner=current_user::regrole AND c.relrowsecurity AND c.relforcerowsecurity
		AND NOT EXISTS (SELECT FROM pg_policy WHERE polrelid=c.oid)
		AND coalesce(c.relacl,acldefault('r',c.relowner))=acldefault('r',c.relowner)
		AND r.oid='public.run_terminal_clocks'::regtype AND r.typrelid=c.oid AND r.typtype='c'
		AND a.oid='public._run_terminal_clocks'::regtype AND a.typelem=r.oid AND a.typtype='b'
		AND r.typowner=c.relowner AND a.typowner=c.relowner
		FROM pg_class c JOIN pg_am am ON am.oid=c.relam JOIN pg_type r ON r.oid=c.reltype
		JOIN pg_type a ON a.oid=r.typarray WHERE c.oid=$1`, s.clockOID) {
		t.Error("unexpected clock heap, ownership, RLS, policy, ACL or row/array types")
	}
	if !repositoryValue[bool](t, read, `SELECT array_agg(attnum||':'||attname||':'||format_type(atttypid,atttypmod)
		ORDER BY attnum)=ARRAY['1:run_id:uuid','2:terminal_since:timestamp with time zone']
		AND bool_and(attnotnull AND NOT attisdropped AND attislocal AND attinhcount=0 AND attacl IS NULL
			AND attidentity='' AND attgenerated='' AND NOT atthasdef AND NOT atthasmissing AND attcollation=0 AND attndims=0)
		AND NOT EXISTS (SELECT FROM pg_attrdef WHERE adrelid=$1)
		FROM pg_attribute WHERE attrelid=$1 AND attnum>0`, s.clockOID) {
		t.Error("unexpected clock columns, attributes, defaults or column grants")
	}
	clockKeys(t, read, s.clockOID)
	if !repositoryValue[bool](t, read, `SELECT p.proowner=current_user::regrole AND p.prokind='f'
		AND p.pronargs=0 AND p.proallargtypes IS NULL AND p.prorettype='trigger'::regtype AND NOT p.proretset
		AND l.lanname='plpgsql' AND p.provolatile='v' AND p.prosecdef AND NOT p.proisstrict
		AND NOT p.proleakproof AND p.proparallel='u' AND p.prosrc=$2
		AND p.proconfig=ARRAY['search_path=pg_catalog, pg_temp','row_security=off']
		AND (SELECT count(*)=1 AND bool_and(grantee=p.proowner AND grantor=p.proowner
			AND privilege_type='EXECUTE' AND NOT is_grantable)
			FROM aclexplode(coalesce(p.proacl,acldefault('f',p.proowner))))
		FROM pg_proc p JOIN pg_language l ON l.oid=p.prolang WHERE p.oid=$1`, s.trackerOID, clockBody) {
		t.Error("unexpected tracker signature, owner, body, settings or EXECUTE grants")
	}
	if repositoryValue[bool](t, read, "SELECT EXISTS(SELECT FROM pg_trigger WHERE tgfoid=$1)", s.trackerOID) {
		t.Error("tracker is attached")
	}
	return s
}

func clockKeys(t *testing.T, read *pgx.Conn, oid uint32) {
	t.Helper()
	if !repositoryValue[bool](t, read, `SELECT count(*)=4 AND bool_and(convalidated AND conislocal
		AND NOT condeferrable AND NOT condeferred AND conrelid=$1)
		AND count(*) FILTER (WHERE contype='p' AND conname='run_terminal_clocks_pkey'
			AND conkey=ARRAY[1]::smallint[] AND conindid=to_regclass('public.run_terminal_clocks_pkey'))=1
		AND count(*) FILTER (WHERE contype='f' AND conname='run_terminal_clocks_run_id_fkey'
			AND conkey=ARRAY[1]::smallint[] AND confrelid='public.runs'::regclass AND confdeltype='c'
			AND conindid=(SELECT indexrelid FROM pg_index WHERE indrelid='public.runs'::regclass AND indisprimary)
			AND confupdtype='a' AND confmatchtype='s' AND confkey=ARRAY[(SELECT attnum FROM pg_attribute
				WHERE attrelid='public.runs'::regclass AND attname='id')])=1
		AND count(*) FILTER (WHERE contype='c' AND NOT connoinherit AND conname='run_terminal_clocks_finite'
			AND pg_get_expr(conbin,conrelid)='isfinite(terminal_since)')=1
		AND count(*) FILTER (WHERE contype='c' AND NOT connoinherit AND conname='run_terminal_clocks_inert'
			AND pg_get_expr(conbin,conrelid)='false')=1
		FROM pg_constraint WHERE conrelid=$1 OR confrelid=$1`, oid) {
		t.Error("unexpected clock constraints or validation")
	}
	if !repositoryValue[bool](t, read, `SELECT count(*)=1 AND bool_and(i.indisprimary AND i.indisunique
		AND i.indimmediate AND i.indisready AND i.indisvalid AND i.indislive AND r.relkind='i'
		AND r.relpersistence='p' AND r.relowner=current_user::regrole AND pg_get_indexdef(i.indexrelid)=
		'CREATE UNIQUE INDEX run_terminal_clocks_pkey ON public.run_terminal_clocks USING btree (run_id)')
		FROM pg_index i JOIN pg_class r ON r.oid=i.indexrelid WHERE i.indrelid=$1`, oid) {
		t.Error("expected just the clock primary btree")
	}
	if !repositoryValue[bool](t, read, `WITH fk AS (SELECT * FROM pg_constraint WHERE conrelid=$1 AND contype='f')
		SELECT count(*)=4 AND count(DISTINCT t.tgfoid)=4 AND bool_and(t.tgisinternal AND t.tgenabled='O'
			AND t.tgconstraint=f.oid AND t.tgconstrindid=f.conindid AND NOT t.tgdeferrable AND NOT t.tginitdeferred
			AND p.pronamespace='pg_catalog'::regnamespace AND (t.tgrelid,t.tgconstrrelid,t.tgtype,p.proname) IN (
				($1,f.confrelid,5,'RI_FKey_check_ins'),($1,f.confrelid,17,'RI_FKey_check_upd'),
				(f.confrelid,$1,9,'RI_FKey_cascade_del'),(f.confrelid,$1,17,'RI_FKey_noaction_upd')))
		FROM fk f CROSS JOIN pg_trigger t JOIN pg_proc p ON p.oid=t.tgfoid
		WHERE t.tgrelid=$1 OR t.tgconstrrelid=$1 OR t.tgconstraint=f.oid`, oid) {
		t.Error("expected four enabled internal clock FK triggers")
	}
}

func clockPrevious(t *testing.T, read *pgx.Conn, before opCatState) {
	t.Helper()
	after := clockCheck(t, read)
	if before.clockOID != 0 || before.trackerOID != 0 || before.oid != after.oid || before.rows != after.rows ||
		before.visibility != after.visibility || before.seed != after.seed || before.legacy != after.legacy ||
		before.identities != after.identities || before.defaults != after.defaults || before.sequences != after.sequences {
		t.Error("0138 changed earlier rows, xmin, receipts, identities, defaults, sequences or progress")
	}
	opCatDelta(t, read, before, after, after.clockOID, after.trackerOID)
}

func TestRunTerminalClockCatalog(t *testing.T) {
	for _, name := range []string{"fresh", "template", "upgrade"} {
		t.Run(name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			if name == "upgrade" {
				db := op137Clone(t, timer)
				before := clockPrefix(t, db)
				if err := op137Step(db.url, clockPairs(t), true); err != nil {
					t.Fatal(err)
				}
				read := clockRead(t, db.url)
				checkReceiptVersion(t, db.url, read, 138, false)
				clockPrevious(t, read, before)
				return
			}
			var dsn string
			if name == "template" {
				dsn = pgtest.NewURL(t)
			} else {
				dsn = startContainer(t)
				if err := postgres.MigrateUp(dsn); err != nil {
					t.Fatal(err)
				}
			}
			read := clockRead(t, dsn)
			timer.version = repositoryValue[int](t, read, "SELECT current_setting('server_version_num')::int")
			timer.ready()
			before := clockCheck(t, read)
			checkReceiptVersion(t, dsn, read, highestEmbeddedMigration(t), false)
			if err := postgres.MigrateUp(dsn); err != nil {
				t.Fatal(err)
			}
			if clockCheck(t, clockRead(t, dsn)) != before {
				t.Error("repeat up changed catalog, rows or journal xmin")
			}
		})
	}
}

func TestRunTerminalClockSnapshotExclusions(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := op137Clone(t, timer)
	repositoryExec(t, db.writer, insertRepositoryRun, uuid.New())
	before := planDefectLegacySnapshot(t, db.reader, false)
	historicalPrefix(t, db.url, "0138")
	clockCheck(t, db.reader)
	if planDefectLegacySnapshot(t, db.reader, false) != before {
		t.Fatal("clock additions leaked into legacy snapshot")
	}
	for _, tc := range []struct{ name, ddl, undo string }{
		{"near-index", "CREATE INDEX run_terminal_clocks_pkey_extra ON public.run_terminal_clocks(run_id)", "DROP INDEX public.run_terminal_clocks_pkey_extra"},
		{"extra-check", "ALTER TABLE public.run_terminal_clocks ADD CONSTRAINT run_terminal_clocks_extra CHECK (run_id IS NOT NULL)", "ALTER TABLE public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_extra"},
		{"other-relation", "ALTER TABLE public.runs ADD CONSTRAINT run_terminal_clocks_inert CHECK (repo IS NOT NULL)", "ALTER TABLE public.runs DROP CONSTRAINT run_terminal_clocks_inert"},
		{"user-trigger", clockAttach, "DROP TRIGGER track_terminal ON public.runs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repositoryExec(t, db.writer, tc.ddl)
			if planDefectLegacySnapshot(t, db.reader, false) == before {
				t.Errorf("legacy snapshot hid committed %s", tc.name)
			}
			repositoryExec(t, db.writer, tc.undo)
			if planDefectLegacySnapshot(t, db.reader, false) != before {
				t.Fatal("legacy snapshot did not return to baseline")
			}
		})
	}
}
