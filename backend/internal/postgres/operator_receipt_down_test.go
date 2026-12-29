package postgres_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const (
	opDownAlter      = "ALTER TABLE " + op137Table + " "
	opDownMarker     = "0137 down: expected exactly one dirty 136 migration marker"
	opDownShape      = "0137 down: unexpected operator_action_receipts relation or column shape"
	opDownBarrier    = "0137 down: missing or invalid operator_action_receipts_inert barrier"
	opDownRLS        = "0137 down: operator_action_receipts requires forced RLS without policies"
	opDownACL        = "0137 down: operator_action_receipts requires owner-only table and column ACLs"
	opDownDependency = "0137 down: unexpected dependency on operator_action_receipts"
	opDownAdvice     = "Stop and check the actual schema and migration journal separately."

	// Even a permissive down must roll back the entire simple query. Distinguish
	// reaching the end with a survivor from reaching it after an actual DROP.
	opDownAbort = `
DO $abort$
BEGIN
    IF to_regclass('public.operator_action_receipts') IS NOT NULL THEN
        RAISE EXCEPTION 'opDown: receipt survived';
    END IF;
    RAISE EXCEPTION 'opDown: witnessed receipt DROP' USING ERRCODE = 'P0137';
END
$abort$;`
)

// Inspect transient drift on the migrating connection, before the unchanged
// body. A setup failure cannot satisfy a migration refusal.
func opDownProbe(setup, witness string) string {
	return setup + ";\nDO $probe$ BEGIN IF (" + witness + `) IS NOT TRUE THEN
		RAISE EXCEPTION 'opDown: fixture missing';
	END IF; END $probe$;
`
}

type migrationRefusal struct {
	code, reason         string
	statement, dependent string
}

func opDownRefuse(t *testing.T, db historicalDB, probe, code, reason string, witness func(*pgx.Conn) string) {
	t.Helper()
	want := migrationRefusal{code: code, reason: reason}
	switch code {
	case "42P01":
		want.statement = "LOCK TABLE ONLY public.operator_action_receipts IN ACCESS EXCLUSIVE MODE"
	case "2BP01":
		want.statement = "DROP TABLE public.operator_action_receipts RESTRICT"
		want.dependent = "view public.op_down_view depends on table public.operator_action_receipts"
	}
	receiptBoundary().refuse(t, db, probe, want, witness)
}

// Witness returns the fixture's identity or query result. Re-read it alongside
// the full snapshot on every new session, including after each dirty retry.
func (b rollbackBoundary) refuse(t *testing.T, db historicalDB, probe string, refusal migrationRefusal, witness func(*pgx.Conn) string) {
	t.Helper()
	checkReceiptVersion(t, db.url, db.reader, b.version, false)
	before := opCatSnapshot(t, db.reader)
	want := witness(db.reader)
	t.Logf("before receipt=%d clock=%d tracker=%d witness=%s", before.oid, before.clockOID, before.trackerOID, want)
	var err error
	if probe == "" {
		err = postgres.MigrateDown(db.url)
	} else {
		pairs := b.pairs(t)
		down := pairs[b.down]
		down.Data = []byte(probe + string(down.Data) + b.abort)
		err = op137Step(db.url, pairs, false)
	}
	refusal.check(t, db.url, func() *pgx.Conn {
		read := clockRead(t, db.url)
		if got := witness(read); got != want {
			t.Errorf("drift or dependent changed: got %s, want %s", got, want)
		}
		return read
	}, before, b.version-1, err)
}

// Also usable after a blocked step, when the caller drives the migration
// and releases its peer before checking the committed state.
func (want migrationRefusal) check(t *testing.T, dsn string, observe func() *pgx.Conn, before opCatState, target uint, err error) {
	t.Helper()
	var body database.Error
	var pg *pgconn.PgError
	if errors.As(err, &body) && errors.As(body.OrigErr, &pg) {
		t.Logf("server context=%s", pg.Where)
		if pg.Message != want.reason || (want.code == "P0001" && pg.Detail != opDownAdvice) ||
			!strings.Contains(pg.Where, want.statement) || !strings.Contains(pg.Detail, want.dependent) {
			t.Errorf("want exact refusal %+v, got %s %q detail=%q context=%q", want, pg.Code, pg.Message, pg.Detail, pg.Where)
		}
	}
	opCatFailure(t, dsn, observe, before, target, err, want.code, want.reason)
}

func opDownPristine(t *testing.T) func(*pgx.Conn) string {
	return func(read *pgx.Conn) string {
		op137CheckInert(t, read)
		return "validated local false check, empty"
	}
}

// G5: removing EXISTS changes the first refusal to the missing barrier.
// With only that fallback held open the same row reaches the DROP sentinel.
func opDownNonempty(t *testing.T, db historicalDB) string {
	t.Helper()
	// Let PostgreSQL encode and quote the typed composite for the driver's
	// parameterless SQL file. Compare all fields after inserting it.
	row := repositoryValue[string](t, db.writer, "SELECT quote_literal((ROW"+op137Values+
		"::"+op137Table+")::text)", op137Valid(t, db.writer)) + "::" + op137Table
	return opDownProbe(op137RemoveBarrier+"; INSERT INTO "+op137Table+" SELECT ("+row+").*",
		"SELECT count(*)=1 AND bool_and(r IS NOT DISTINCT FROM "+row+") FROM "+op137Table+" r")
}

func TestOperatorReceiptDownSafety(t *testing.T) {
	t.Parallel()
	t.Run("nonempty", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := op137Clone(t, timer)
		populateProgressHistory(t, db)
		opDownRefuse(t, db, opDownNonempty(t, db), "P0001", "0137 down: operator_action_receipts is not empty", opDownPristine(t))
	})
	// G6–10: each empty fixture spoils just the named local, validated false
	// barrier. A rename also changes the dependency whitelist match.
	const (
		check   = "SELECT count(*)=1 FROM pg_constraint WHERE conrelid='public.operator_action_receipts'::regclass AND contype='c' AND "
		named   = "conname='operator_action_receipts_inert' AND "
		exact   = "convalidated AND pg_get_expr(conbin,conrelid)='false'"
		replace = op137RemoveBarrier + "; " + opDownAlter + "ADD CONSTRAINT " + op137Barrier
		rel     = " FROM pg_class WHERE oid='public.operator_action_receipts'::regclass"
	)
	// G11–15: independently allow each RLS/ACL change. A policy also adds
	// an automatic edge. Never commit an access change or relaxed barrier.
	// G35: inheritance vetoes an inherited-only barrier before conislocal.
	for _, tc := range []struct{ name, setup, witness, reason string }{
		{"missing-barrier", op137RemoveBarrier,
			"SELECT NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid='public.operator_action_receipts'::regclass AND conname='operator_action_receipts_inert')", opDownBarrier},
		{"renamed-barrier", opDownAlter + "RENAME CONSTRAINT " + op137Barrier + " TO op_down_renamed",
			check + "conname='op_down_renamed' AND conislocal AND " + exact, opDownBarrier},
		{"unvalidated-barrier", replace + " CHECK (false) NOT VALID",
			check + named + "conislocal AND NOT convalidated AND pg_get_expr(conbin,conrelid)='false'", opDownBarrier},
		{"true-barrier", replace + " CHECK (true)",
			check + named + "conislocal AND convalidated AND pg_get_expr(conbin,conrelid)='true'", opDownBarrier},
		{"decoy-barrier", op137RemoveBarrier + "; CREATE TABLE public.op_down_decoy (CONSTRAINT " + op137Barrier + " CHECK (false))",
			"SELECT count(*)=1 AND bool_and(conrelid='public.op_down_decoy'::regclass) FROM pg_constraint WHERE " + named + "conislocal AND " + exact, opDownBarrier},
		{"rls-disabled", opDownAlter + "DISABLE ROW LEVEL SECURITY", "SELECT NOT relrowsecurity AND relforcerowsecurity" + rel, opDownRLS},
		{"no-force", opDownAlter + "NO FORCE ROW LEVEL SECURITY", "SELECT relrowsecurity AND NOT relforcerowsecurity" + rel, opDownRLS},
		{"policy", "CREATE POLICY op_down_policy ON " + op137Table + " USING (true)",
			"SELECT count(*)=1 FROM pg_policy WHERE polrelid='public.operator_action_receipts'::regclass AND polname='op_down_policy'", opDownRLS},
		{"table-acl", "GRANT SELECT ON " + op137Table + " TO PUBLIC",
			"SELECT EXISTS (SELECT FROM aclexplode(relacl) WHERE grantee=0 AND privilege_type='SELECT')" + rel, opDownACL},
		{"owner-loss", "REVOKE TRUNCATE ON " + op137Table + " FROM CURRENT_USER",
			"SELECT relacl IS NOT NULL AND NOT EXISTS (SELECT FROM aclexplode(relacl) WHERE grantee=relowner AND privilege_type='TRUNCATE')" + rel, opDownACL},
		{"column-acl", "GRANT SELECT(id) ON " + op137Table + " TO PUBLIC",
			`SELECT EXISTS (SELECT FROM aclexplode(attacl) WHERE grantee=0 AND privilege_type='SELECT')
			 FROM pg_attribute WHERE attrelid='public.operator_action_receipts'::regclass AND attname='id'`, opDownACL},
		{"inherited-barrier", opDownAlter + "RENAME TO op_down_parent; CREATE TABLE " + op137Table +
			" () INHERITS (public.op_down_parent); " + opDownAlter + "ENABLE ROW LEVEL SECURITY; " + opDownAlter + "FORCE ROW LEVEL SECURITY",
			check + named + "NOT conislocal AND coninhcount=1 AND " + exact, opDownShape},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := op137Clone(t, timer)
			populateProgressHistory(t, db)
			opDownRefuse(t, db, opDownProbe(tc.setup, tc.witness), "P0001", tc.reason, opDownPristine(t))
		})
	}

	// G16–23 and G36: durable drift. The constant view is lockable but
	// fails both heap tests and the column test. Even an isolated permissive
	// shape check cannot make DROP TABLE remove a view.
	const attr = " FROM pg_attribute WHERE attrelid='public.operator_action_receipts'::regclass AND attnum>0 AND NOT attisdropped"
	for _, tc := range []struct{ name, setup, witness string }{
		{"absent", "DROP TABLE " + op137Table, "SELECT to_regclass('public.operator_action_receipts') IS NULL"},
		{"wrong-kind", "DROP TABLE " + op137Table + "; CREATE VIEW " + op137Table + " AS SELECT NULL::uuid AS id WHERE false",
			"SELECT relkind='v' AND relam=0 AND pg_get_viewdef(oid) LIKE '%NULL::uuid%'" + rel},
		{"unlogged", opDownAlter + "SET UNLOGGED", "SELECT relpersistence='u'" + rel},
		{"parent", "CREATE TABLE public.op_down_child () INHERITS (" + op137Table + ")",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhparent='public.operator_action_receipts'::regclass AND inhrelid='public.op_down_child'::regclass"},
		{"child", "CREATE TABLE public.op_down_parent (); " + opDownAlter + "INHERIT public.op_down_parent",
			"SELECT count(*)=1 FROM pg_inherits WHERE inhrelid='public.operator_action_receipts'::regclass AND inhparent='public.op_down_parent'::regclass"},
		{"extra-column", opDownAlter + "ADD COLUMN op_down_extra text", "SELECT count(*)=23 AND bool_or(attname='op_down_extra')" + attr},
		{"renamed-column", opDownAlter + "RENAME COLUMN audit_sequence TO op_down_renamed", "SELECT attname='op_down_renamed'" + attr + " AND attnum=13"},
		{"wrong-type", opDownAlter + "ALTER COLUMN audit_sequence TYPE integer", "SELECT atttypid='integer'::regtype" + attr + " AND attname='audit_sequence'"},
		{"nullable", opDownAlter + "ALTER COLUMN audit_sequence DROP NOT NULL", "SELECT NOT attnotnull" + attr + " AND attname='audit_sequence'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := op137Clone(t, timer)
			populateProgressHistory(t, db)
			repositoryExec(t, db.writer, tc.setup)
			code, reason := "P0001", opDownShape
			if tc.name == "absent" {
				code, reason = "42P01", `relation "public.operator_action_receipts" does not exist`
			}
			opDownRefuse(t, db, "", code, reason, func(read *pgx.Conn) string {
				if !repositoryValue[bool](t, read, tc.witness) {
					t.Fatal("missing committed drift", tc.name)
				}
				return tc.name
			})
		})
	}
}

const opDownTargetIndex = "public.operator_action_receipts_target_id_idx"

// G24/G25: automatic-only inspection loses the identity sequence. Exempting
// the ordinary owned edge loses that sequence too. G29 and G30 attach to a
// different column and reuse a vacated index name respectively.
func TestOperatorReceiptDependencies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, setup, sequence, column, identity, edge string }{
		{"identity-sequence", opDownAlter + "ALTER COLUMN audit_sequence ADD GENERATED ALWAYS AS IDENTITY",
			"public.operator_action_receipts_audit_sequence_seq", "audit_sequence", "a", "i"},
		{"owned-sequence", "CREATE SEQUENCE public.op_down_seq OWNED BY " + op137Table + ".audit_sequence",
			"public.op_down_seq", "audit_sequence", "", "a"},
		{"column-edge", "CREATE SEQUENCE public.op_down_seq OWNED BY " + op137Table + ".fingerprint_version",
			"public.op_down_seq", "fingerprint_version", "", "a"},
		{"impostor-class", "DROP INDEX " + opDownTargetIndex + "; CREATE SEQUENCE " + opDownTargetIndex + " OWNED BY " + op137Table + ".audit_sequence",
			opDownTargetIndex, "audit_sequence", "", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := op137Clone(t, timer)
			populateProgressHistory(t, db)
			oid := opCatCheck(t, db.reader)
			const columns = `SELECT jsonb_agg(CASE WHEN attname='audit_sequence' THEN to_jsonb(a)-'attidentity'
				ELSE to_jsonb(a) END ORDER BY attnum)::text
				FROM pg_attribute a WHERE attrelid=$1 AND attnum>0`
			original := repositoryValue[string](t, db.reader, columns, oid)
			repositoryExec(t, db.writer, tc.setup)
			opDownRefuse(t, db, "", "P0001", opDownDependency, func(read *pgx.Conn) string {
				op137CheckInert(t, read)
				if repositoryValue[string](t, read, columns, oid) != original {
					t.Error("sequence changed column shape or default")
				}
				return repositoryValue[string](t, read, `SELECT jsonb_build_array(r.oid,a.attnum,a.attidentity,
					c.oid,c.relkind,c.relowner,s,d.deptype,state.last_value,state.log_cnt,state.is_called)::text
					FROM pg_class r JOIN pg_attribute a ON a.attrelid=r.oid
					JOIN pg_depend d ON d.refclassid='pg_class'::regclass AND d.refobjid=r.oid AND d.refobjsubid=a.attnum
					JOIN pg_class c ON d.classid='pg_class'::regclass AND d.objid=c.oid AND d.objsubid=0
					JOIN pg_sequence s ON s.seqrelid=c.oid CROSS JOIN `+tc.sequence+` state
					WHERE r.oid=$1 AND r.relrowsecurity AND r.relforcerowsecurity
					AND a.attname=$2 AND a.attidentity=$3 AND a.attnotnull AND NOT a.atthasdef
					AND a.atttypid=CASE WHEN a.attname='audit_sequence' THEN 'bigint'::regtype ELSE 'integer'::regtype END
					AND d.deptype=$4 AND c.oid=$5::text::regclass AND c.relkind='S' AND c.relowner=r.relowner`,
					oid, tc.column, tc.identity, tc.edge, tc.sequence)
			})
		})
	}
	// G26: only native RESTRICT saves the view. G27–28: widening either
	// list loses an extra attached object. G31–32: a right name with wrong
	// keys fails even when another schema has an exact namesake.
	const (
		edge = ` FROM pg_depend d WHERE d.refclassid='pg_class'::regclass
			AND d.refobjid='public.operator_action_receipts'::regclass AND d.objsubid=0 AND `
		idx = edge + `d.classid='pg_class'::regclass AND d.deptype='a' AND EXISTS (
			SELECT FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid WHERE i.indrelid=d.refobjid
			AND c.oid=d.objid AND c.relkind='i' AND c.relowner=current_user::regrole AND `
		attachedIndex      = "SELECT DISTINCT d.objid::text" + idx + "pg_get_indexdef(i.indexrelid)="
		callerIndex        = "INDEX operator_action_receipts_caller_key_idx ON " + op137Table
		callerKeys         = " (caller_account_id, idempotency_key)"
		keyed              = " WHERE (idempotency_key IS NOT NULL)"
		dropCaller         = "DROP INDEX public.operator_action_receipts_caller_key_idx; CREATE "
		attachedConstraint = "SELECT d.objid::text" + edge + `d.classid='pg_constraint'::regclass AND d.deptype='a'
			AND EXISTS (SELECT FROM pg_constraint c WHERE c.oid=d.objid AND c.conrelid=d.refobjid AND `
		replaceFK = opDownAlter + "DROP CONSTRAINT operator_action_receipts_target_run_id_fkey, " +
			"ADD CONSTRAINT operator_action_receipts_target_run_id_fkey FOREIGN KEY (target_run_id) REFERENCES public."
		targetFK = attachedConstraint + `d.refobjsubid=5 AND c.contype='f' AND c.conkey::text='{5}'
			AND c.conname='operator_action_receipts_target_run_id_fkey' AND EXISTS (
				SELECT FROM pg_attribute p WHERE p.attrelid=c.confrelid AND c.confkey=ARRAY[p.attnum] AND `
		wrong   = "DROP INDEX " + opDownTargetIndex + "; CREATE INDEX operator_action_receipts_target_id_idx ON " + op137Table + " (id,target_run_id)"
		swapped = idx + `c.oid='public.operator_action_receipts_target_id_idx'::regclass AND i.indkey::text='1 5')
			AND d.refobjsubid IN (1,5) GROUP BY d.objid HAVING count(DISTINCT d.refobjsubid)=2`
	)
	for _, tc := range []struct{ name, setup, witness string }{
		{"view", "CREATE VIEW public.op_down_view AS SELECT id FROM " + op137Table,
			`SELECT jsonb_build_array(d.objid,'public.op_down_view'::regclass::oid,(SELECT count(*) FROM public.op_down_view))::text` +
				edge + `d.classid='pg_rewrite'::regclass AND d.deptype='n' AND d.refobjsubid=1 AND EXISTS (
				SELECT FROM pg_rewrite w JOIN pg_class v ON v.oid=w.ev_class
				WHERE w.oid=d.objid AND v.oid='public.op_down_view'::regclass AND v.relkind='v' AND v.relowner=current_user::regrole)`},
		{"extra-index", "CREATE INDEX op_down_extra ON " + op137Table + " (verb)",
			"SELECT d.objid::text" + idx + "c.oid='public.op_down_extra'::regclass AND i.indkey::text='6') AND d.refobjsubid=6"},
		{"extra-check", opDownAlter + "ADD CONSTRAINT op_down_extra CHECK (verb IS NOT NULL)",
			"SELECT d.objid::text" + edge + `d.classid='pg_constraint'::regclass AND d.deptype='a' AND d.refobjsubid=6
			AND EXISTS (SELECT FROM pg_constraint c WHERE c.oid=d.objid AND c.conrelid=d.refobjid
			AND c.conname='op_down_extra' AND c.contype='c' AND c.conkey::text='{6}')`},
		{"included-id", "DROP INDEX " + opDownTargetIndex + "; CREATE INDEX operator_action_receipts_target_id_idx ON " + op137Table + " (target_run_id) INCLUDE (id)",
			attachedIndex + "'CREATE INDEX operator_action_receipts_target_id_idx ON public.operator_action_receipts USING btree (target_run_id) INCLUDE (id)')"},
		{"wrong-parent", replaceFK + "accounts(id) ON DELETE CASCADE",
			targetFK + "p.attname='id' AND c.confrelid='public.accounts'::regclass AND c.confdeltype='c'))"},
		{"wrong-parent-column", "ALTER TABLE public.runs ADD COLUMN op_down_other uuid UNIQUE; " + replaceFK + "runs(op_down_other) ON DELETE CASCADE",
			targetFK + "p.attname='op_down_other' AND c.confrelid='public.runs'::regclass AND c.confdeltype='c'))"},
		{"wrong-delete", replaceFK + "runs(id) ON DELETE RESTRICT",
			targetFK + "p.attname='id' AND c.confrelid='public.runs'::regclass AND c.confdeltype='r'))"},
		{"non-unique", dropCaller + callerIndex + callerKeys + " NULLS NOT DISTINCT" + keyed,
			attachedIndex + "'CREATE " + callerIndex + " USING btree" + callerKeys + " NULLS NOT DISTINCT" + keyed + "')"},
		{"nulls-distinct", dropCaller + "UNIQUE " + callerIndex + callerKeys + " NULLS DISTINCT" + keyed,
			attachedIndex + "'CREATE UNIQUE " + callerIndex + " USING btree" + callerKeys + keyed + "')"},
		{"no-predicate", "DROP INDEX public.operator_action_receipts_key_target_idx; CREATE INDEX operator_action_receipts_key_target_idx ON " + op137Table + " (idempotency_key,target_run_id)",
			attachedIndex + "'CREATE INDEX operator_action_receipts_key_target_idx ON public.operator_action_receipts USING btree (idempotency_key, target_run_id)')"},
		{"wrong-check-column", opDownAlter + "DROP CONSTRAINT operator_action_receipts_target, " +
			"ADD CONSTRAINT operator_action_receipts_target CHECK (id <> '00000000-0000-0000-0000-000000000000'::uuid)",
			attachedConstraint + "d.refobjsubid=1 AND c.conname='operator_action_receipts_target' AND c.contype='c' AND c.conkey::text='{1}')"},
		{"wrong-attachment", wrong, "SELECT d.objid::text" + swapped},
		{"owner-binding", wrong + `; CREATE SCHEMA op_down; CREATE TABLE op_down.decoy (LIKE public.operator_action_receipts);
			CREATE INDEX operator_action_receipts_target_id_idx ON op_down.decoy (target_run_id,id)`,
			`SELECT jsonb_build_array(d.objid,'op_down.operator_action_receipts_target_id_idx'::regclass::oid,
				'op_down.decoy'::regclass::oid)::text` + swapped +
				` AND EXISTS (SELECT FROM pg_index WHERE indexrelid='op_down.operator_action_receipts_target_id_idx'::regclass
				AND indrelid='op_down.decoy'::regclass AND indkey::text='5 1')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := op137Clone(t, timer)
			populateProgressHistory(t, db)
			repositoryExec(t, db.writer, tc.setup)
			code, reason := "P0001", opDownDependency
			if tc.name == "view" {
				code, reason = "2BP01", "cannot drop table public.operator_action_receipts because other objects depend on it"
			}
			opDownRefuse(t, db, "", code, reason, func(read *pgx.Conn) string {
				op137CheckInert(t, read)
				return repositoryValue[string](t, read, tc.witness)
			})
		})
	}

	// G33–34: removing either exact internal exemption blocks clean reversal.
	t.Run("clean-internals", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := op137Clone(t, timer)
		populateProgressHistory(t, db)
		oid := opCatCheck(t, db.reader)
		var rowType, toast uint32
		err := db.reader.QueryRow(t.Context(), `SELECT r.reltype,r.reltoastrelid FROM pg_class r
			JOIN pg_type ty ON ty.oid=r.reltype AND ty.typrelid=r.oid
			JOIN pg_class tt ON tt.oid=r.reltoastrelid AND tt.relkind='t' AND tt.relowner=r.relowner
			WHERE r.oid=$1 AND ty.typowner=r.relowner AND 2=(SELECT count(DISTINCT classid) FROM pg_depend
			 WHERE refclassid='pg_class'::regclass AND refobjid=r.oid AND refobjsubid=0 AND deptype='i' AND objsubid=0
			 AND (classid,objid) IN (('pg_type'::regclass,r.reltype),('pg_class'::regclass,r.reltoastrelid)))`, oid).Scan(&rowType, &toast)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("receipt=%d row type=%d TOAST=%d", oid, rowType, toast)
		before := opCatSnapshot(t, db.reader)
		if err := postgres.MigrateDown(db.url); err != nil {
			t.Error("clean reversal refused")
			opCatFailure(t, db.url, func() *pgx.Conn { return migrationConn(t, db.url) }, before, 136, err, "P0001", opDownDependency)
			return
		}
		read := migrationConn(t, db.url)
		after := opCatSnapshot(t, read)
		checkReceiptVersion(t, db.url, read, 136, false)
		if after.oid != 0 || after.seed != before.seed || after.legacy != before.legacy || after.identities != before.identities ||
			!repositoryValue[bool](t, read, `SELECT NOT EXISTS (SELECT FROM pg_class WHERE oid IN ($1,$2))
				AND NOT EXISTS (SELECT FROM pg_type WHERE oid=$3)`, oid, toast, rowType) {
			t.Error("receipt internals survived or earlier rows changed")
		}
	})
}

// G1–4: relaxing dirty, version, total or matching count admits a direct
// DROP. G37 leaves the reason intact but loses the recovery detail.
func TestOperatorReceiptMarker(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, setup, journal string }{
		{"clean-137", "", "137/false"},
		{"clean-136", "UPDATE public.schema_migrations SET version=136", "136/false"},
		{"dirty-137", "UPDATE public.schema_migrations SET dirty=true", "137/true"},
		{"empty", "DELETE FROM public.schema_migrations", ""},
		{"multiple", "UPDATE public.schema_migrations SET dirty=true; INSERT INTO public.schema_migrations VALUES (136,true)", "136/true,137/true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := op137Clone(t, timer)
			populateProgressHistory(t, db)
			if tc.setup != "" {
				repositoryExec(t, db.writer, tc.setup)
			}
			if got := receiptJournal(t, db.reader); got != tc.journal {
				t.Fatalf("journal %q, want %q", got, tc.journal)
			}
			before := opCatSnapshot(t, db.reader)
			_, err := db.writer.Exec(t.Context(), string(op137Pairs(t)[op137Down].Data)+opDownAbort, pgx.QueryExecModeSimpleProtocol)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) {
				t.Errorf("want marker P0001, got %s", pg16ErrorCode(err))
			} else if pg.Code != "P0001" || pg.Message != opDownMarker || pg.Detail != opDownAdvice {
				t.Errorf("want marker P0001 with recovery detail, got %v detail=%q", pg, pg.Detail)
			}
			read := migrationConn(t, db.url)
			after := opCatSnapshot(t, read)
			t.Logf("first=%v journal=%s -> %s receipt=%d -> %d", pg, before.journal, after.journal, before.oid, after.oid)
			if before != after {
				t.Error("direct down changed journal, catalog, dependencies, access or data")
			}
			op137CheckInert(t, read)
		})
	}
}
