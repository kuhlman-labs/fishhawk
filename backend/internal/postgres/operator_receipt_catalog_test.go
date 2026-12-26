package postgres_test

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// Comparable even for a deliberately damaged prefix. Keep the journal separate
// from the catalog: a failed driver step commits the dirty destination, direct
// SQL does not. Never infer which DDL committed from that destination.
type opCatState struct {
	catalog, defaults, edges, sequences string
	legacy, identities, seed, journal   string
	oid                                 uint32
	visibility, rows                    string
	clockOID, trackerOID                uint32
	clockVisibility, clockRows          string
	cutoverOID, guardOID, triggerOID    uint32
	cutoverVisibility, cutoverRows      string
}

func opCatSnapshot(t *testing.T, read *pgx.Conn) opCatState {
	t.Helper()
	s := opCatState{
		catalog: receiptCatalog(t, read, false),
		legacy:  receiptLegacyRows(t, read),
		seed:    receiptSeed(t, read),
		journal: receiptJournalIdentity(t, read),
		identities: repositoryValue[string](t, read, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(jsonb_build_array(xmin,a) ORDER BY id) FROM public.accounts a),
			(SELECT jsonb_agg(jsonb_build_array(xmin,r) ORDER BY id) FROM public.repositories r),
			(SELECT jsonb_agg(jsonb_build_array(xmin,n) ORDER BY provider,forge_host,name_folded)
			 FROM public.repository_names n))::text`),
		defaults: repositoryValue[string](t, read, `SELECT coalesce(jsonb_agg(d ORDER BY oid)::text,'[]')
			FROM pg_default_acl d`),
		// Retain both endpoints, class IDs, dependency kinds and column
		// numbers, including internal as well as automatic dependencies.
		edges: repositoryValue[string](t, read, `WITH rels AS (
			SELECT oid FROM pg_class WHERE relnamespace='public'::regnamespace),
			routines AS (SELECT oid FROM pg_proc WHERE pronamespace='public'::regnamespace)
			SELECT jsonb_agg(d ORDER BY classid,objid,objsubid,refclassid,refobjid,refobjsubid,deptype)::text
			FROM pg_depend d WHERE (refclassid='pg_class'::regclass AND refobjid IN (SELECT oid FROM rels))
				OR (classid='pg_class'::regclass AND objid IN (SELECT oid FROM rels))
				OR (refclassid='pg_proc'::regclass AND refobjid IN (SELECT oid FROM routines))
				OR (classid='pg_proc'::regclass AND objid IN (SELECT oid FROM routines))`),
		sequences: repositoryValue[string](t, read, `SELECT coalesce(jsonb_agg(jsonb_build_array(s,v.last_value)
			ORDER BY seqrelid)::text,'[]') FROM pg_sequence s JOIN pg_class c ON c.oid=s.seqrelid
			JOIN pg_sequences v ON v.schemaname='public' AND v.sequencename=c.relname
			WHERE c.relnamespace='public'::regnamespace`),
		oid:        repositoryValue[uint32](t, read, "SELECT coalesce(to_regclass('public.operator_action_receipts')::oid,0)"),
		clockOID:   repositoryValue[uint32](t, read, "SELECT coalesce(to_regclass('public.run_terminal_clocks')::oid,0)"),
		trackerOID: repositoryValue[uint32](t, read, "SELECT coalesce(to_regprocedure('public.fishhawk_track_run_terminal_clock()')::oid,0)"),
	}
	err := read.QueryRow(t.Context(), `SELECT coalesce(rel,0), coalesce(fn,0),
		coalesce((SELECT oid FROM pg_trigger WHERE tgrelid=rel AND tgname='receipt_cutover_observation_immutable'),0)
		FROM (SELECT to_regclass('public.receipt_cutover_observation')::oid rel,
			to_regprocedure('public.fishhawk_reject_cutover_observation_change()')::oid fn) objects`).
		Scan(&s.cutoverOID, &s.guardOID, &s.triggerOID)
	if err != nil {
		t.Fatal(err)
	}
	s.cutoverVisibility, s.cutoverRows = opCatRows(t, read, s.cutoverOID, cutoverTable)
	s.visibility, s.rows = opCatRows(t, read, s.oid, op137Table)
	s.clockVisibility, s.clockRows = opCatRows(t, read, s.clockOID, clockTable)
	return s
}

// table is a schema-qualified fixture constant.
func opCatRows(t *testing.T, read *pgx.Conn, oid uint32, table string) (visibility, rows string) {
	t.Helper()
	if oid == 0 {
		return "", "absent"
	}
	// A BYPASSRLS observer may still lack SELECT on a restricted creator's
	// table. Preserve that fact through both retries. An independent count
	// in that fixture needs a separate grant after the ACL comparisons.
	var kind string
	var canRead, filtered bool
	err := read.QueryRow(t.Context(), `SELECT c.relkind, has_table_privilege(c.oid,'SELECT'), row_security_active(c.oid),
		jsonb_build_array(current_user::regrole::oid,r.rolsuper,r.rolbypassrls,has_table_privilege(c.oid,'SELECT'),
			row_security_active(c.oid),current_setting('row_security'),c.reltype,c.reltoastrelid)::text
		FROM pg_class c JOIN pg_roles r ON r.rolname=current_user WHERE c.oid=$1`, oid).
		Scan(&kind, &canRead, &filtered, &visibility)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case !canRead:
		rows = "no SELECT"
	case filtered:
		rows = "RLS active"
	case kind == "v":
		rows = repositoryValue[string](t, read, `SELECT coalesce(jsonb_agg(r ORDER BY to_jsonb(r))::text,'[]')
			FROM `+table+` r`)
	default:
		rows = repositoryValue[string](t, read, `SELECT coalesce(jsonb_agg(jsonb_build_array(tableoid,xmin,r)
			ORDER BY tableoid,ctid)::text,'[]') FROM `+table+` r`)
	}
	return visibility, rows
}

// Supply a fresh connection factory so role fixtures can use f.connect and
// preserve clone options even when the migrator uses a different login.
// For a failed clean-marker INSERT, first verify the committed new prefix,
// then pass that observed state (including its dirty journal) to opCatRetries.
func opCatRetries(t *testing.T, dsn string, observe func() *pgx.Conn, target uint, want opCatState) {
	t.Helper()
	for i, retry := range []func(string) error{postgres.MigrateUp, postgres.MigrateDown} {
		err := retry(dsn)
		var dirty migrate.ErrDirty
		if !errors.As(err, &dirty) || dirty.Version != int(target) {
			t.Errorf("retry %d: want ErrDirty at %d, got %s", i, target, pg16ErrorCode(err))
		}
		read := observe()
		got := opCatSnapshot(t, read)
		t.Logf("retry %d: dirty=%d journal=%s receipt=%d cursor xmin=%s unchanged=%t",
			i, dirty.Version, got.journal, got.oid, got.seed, got == want)
		if got != want {
			t.Errorf("retry %d changed dirty journal, catalog, dependencies, access or data", i)
		}
		checkReceiptVersion(t, read.Config().ConnString(), read, target, true)
	}
}

// Use for a body failure with an unchanged schema, including pre-existing
// drift. Read the committed state even when the first cause is unexpected.
func opCatFailure(t *testing.T, dsn string, observe func() *pgx.Conn, before opCatState, target uint, err error, code, reason string) {
	t.Helper()
	checkReversalError(t, err, code, reason)
	read := observe()
	after := opCatSnapshot(t, read)
	t.Logf("journal=%s -> %s receipt=%d -> %d cursor xmin=%s visibility=%s",
		before.journal, after.journal, before.oid, after.oid, after.seed, after.visibility)
	before.journal = after.journal
	if after != before {
		t.Errorf("failed migration changed state: unchanged catalog=%t defaults=%t edges=%t sequences=%t legacy=%t identities=%t seed=%t visibility=%t rows=%t",
			before.catalog == after.catalog, before.defaults == after.defaults, before.edges == after.edges,
			before.sequences == after.sequences, before.legacy == after.legacy, before.identities == after.identities,
			before.seed == after.seed, before.visibility == after.visibility, before.rows == after.rows)
	}
	checkReceiptVersion(t, read.Config().ConnString(), read, target, true)
	opCatRetries(t, dsn, observe, target, after)
}

func TestOperatorReceiptCatalog(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := op137Clone(t, timer)
		before := opCatSnapshot(t, db.reader)
		if opCatSnapshot(t, db.reader) != before {
			t.Fatal("snapshot changed without a write")
		}
		// A rename keeps the same OID, dependencies, rows and journal.
		repositoryExec(t, db.writer, "ALTER INDEX public.operator_action_receipts_target_id_idx RENAME TO op_cat_renamed")
		if opCatSnapshot(t, db.reader) == before {
			t.Fatal("snapshot missed committed index rename")
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		dsn := startContainer(t)
		historicalPrefix(t, dsn, "0136")
		db := historicalOpen(t, timer, dsn, 136)
		checkReceiptVersion(t, dsn, db.reader, 136, false)
		populateProgressHistory(t, db)
		db.boundRun(t)
		before := opCatSnapshot(t, db.reader)
		historicalPrefix(t, dsn, "0137")
		read := migrationConn(t, dsn)
		checkReceiptVersion(t, dsn, read, 137, false)
		t.Logf("journal=%s receipt=%d cursor xmin=%s", receiptJournal(t, read),
			repositoryValue[uint32](t, read, "SELECT 'public.operator_action_receipts'::regclass::oid"), receiptSeed(t, read))
		opCatPrevious(t, read, before)
	})
	for _, name := range []string{"fresh", "repeat", "template"} {
		t.Run(name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			var dsn string
			if name == "template" {
				dsn = pgtest.NewURL(t)
			} else {
				dsn = startContainer(t)
			}
			read := migrationConn(t, dsn)
			timer.version = repositoryValue[int](t, read, "SELECT current_setting('server_version_num')::int")
			t.Logf("route=%s flags=%+v", timer.route, pg16ReadFlags(t, t.Context(), read))
			timer.ready()
			if name != "template" {
				if err := postgres.MigrateUp(dsn); err != nil {
					t.Fatalf("fresh up: %s", pg16ErrorCode(err))
				}
				read = migrationConn(t, dsn)
			}
			// Inspect the untouched template before even MigrateVersion
			// can open the journal.
			t.Logf("journal=%s cursor xmin=%s", receiptJournal(t, read), receiptSeed(t, read))
			opCatCheck(t, read)
			checkReceiptVersion(t, dsn, read, highestEmbeddedMigration(t), false)
			if name == "repeat" {
				before := opCatSnapshot(t, read)
				if err := postgres.MigrateUp(dsn); err != nil {
					t.Fatalf("repeat up: %s", pg16ErrorCode(err))
				}
				again := migrationConn(t, dsn)
				checkReceiptVersion(t, dsn, again, highestEmbeddedMigration(t), false)
				opCatCheck(t, again)
				if opCatSnapshot(t, again) != before {
					t.Fatal("repeat changed catalog OIDs, dependencies, ACLs, data, cursor or journal xmin")
				}
				downThrough(t, dsn, "0138")
				at137 := opCatSnapshot(t, migrationConn(t, dsn))
				historicalPrefix(t, dsn, "0137")
				repeated := migrationConn(t, dsn)
				checkReceiptVersion(t, dsn, repeated, 137, false)
				opCatCheck(t, repeated)
				if opCatSnapshot(t, repeated) != at137 {
					t.Fatal("repeated 0137 changed the installed prefix or journal xmin")
				}
			}
		})
	}
	t.Run("expiry", opCatExpiry)
	t.Run("failed-up", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		dsn := pgtest.NewURL(t)
		downThrough(t, dsn, "0137")
		db := historicalOpen(t, timer, dsn, 136)
		checkReceiptVersion(t, dsn, db.reader, 136, false)
		populateProgressHistory(t, db)
		repositoryExec(t, db.writer, "CREATE INDEX operator_action_receipts_attempt_idx ON public.runs (id)")
		observe := func() *pgx.Conn { return migrationConn(t, dsn) }
		read := observe()
		before := opCatSnapshot(t, read)
		if before.oid != 0 || !repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM pg_index
			WHERE indrelid='public.runs'::regclass AND indexrelid='public.operator_action_receipts_attempt_idx'::regclass
			AND indisvalid)`) {
			t.Fatal("expected only a colliding final index on runs before 0137")
		}
		opCatFailure(t, dsn, observe, before, 137, op137Step(dsn, op137Pairs(t), true),
			"42P07", `relation "operator_action_receipts_attempt_idx" already exists`)
	})
}

// Return the checked OID for comparisons across the 0136/0137 boundary.
// Use the migration owner, with complete visibility, on an independent session.
func opCatCheck(t *testing.T, read *pgx.Conn) uint32 {
	t.Helper()
	oid := repositoryValue[uint32](t, read, "SELECT 'public.operator_action_receipts'::regclass::oid")
	if !repositoryValue[bool](t, read, `SELECT c.relkind='r' AND c.relpersistence='p' AND am.amname='heap'
		AND NOT c.relispartition AND NOT EXISTS (SELECT FROM pg_inherits WHERE inhrelid=c.oid OR inhparent=c.oid)
		AND c.relowner=current_user::regrole AND c.relrowsecurity AND c.relforcerowsecurity
		AND NOT row_security_active(c.oid) AND NOT EXISTS (SELECT FROM pg_policy WHERE polrelid=c.oid)
		AND coalesce(c.relacl,acldefault('r',c.relowner))=acldefault('r',c.relowner)
		AND t.oid='public.operator_action_receipts'::regtype AND t.typrelid=c.oid AND t.typtype='c'
		AND a.oid='public._operator_action_receipts'::regtype AND a.typelem=t.oid
		AND t.typowner=c.relowner AND a.typowner=c.relowner
		FROM pg_class c JOIN pg_am am ON am.oid=c.relam JOIN pg_type t ON t.oid=c.reltype
		JOIN pg_type a ON a.oid=t.typarray WHERE c.oid=$1`, oid) {
		t.Fatal("unexpected receipt heap, ownership, visibility, policy, table ACL or row/array type")
	}
	op137CheckInert(t, read)
	// C13: an ordinary DEFAULT on audit_sequence changes the catalog even
	// without a sequence, a dependency edge or an existing row.
	if !repositoryValue[bool](t, read, `SELECT array_agg(attname||':'||format_type(atttypid,atttypmod)||':'||attnotnull
		ORDER BY attnum) = ARRAY[
		 'id:uuid:true','decided_at:timestamp with time zone:true','caller_account_id:uuid:false',
		 'idempotency_key:text:false','target_run_id:uuid:true','verb:text:true','actor_kind:text:true',
		 'actor_subject:text:true','head_at_decision:text:false','fingerprint_version:integer:true',
		 'payload_fingerprint:bytea:true','audit_entry_id:uuid:true','audit_sequence:bigint:true',
		 'target_stage_id:uuid:false','result_run_id:uuid:false','disposition:text:true','result_state:text:false',
		 'refusal_code:text:false','dispatch_attempt_id:uuid:false','outcome:text:true','unknown_effect:text:false',
		 'unknown_since:timestamp with time zone:false']
		AND bool_and(NOT attisdropped AND attislocal AND attacl IS NULL AND attidentity='' AND attgenerated=''
			AND NOT atthasdef AND attcollation=(SELECT typcollation FROM pg_type WHERE oid=atttypid))
		AND NOT EXISTS (SELECT FROM pg_attrdef WHERE adrelid=$1)
		FROM pg_attribute WHERE attrelid=$1 AND attnum>0`, oid) {
		t.Error("unexpected receipt columns, types, nullability, defaults, generation, collation or column ACLs")
	}
	opCatConstraints(t, read, oid)
	opCatIndexes(t, read, oid)
	return oid
}

func opCatConstraints(t *testing.T, read *pgx.Conn, oid uint32) {
	t.Helper()
	const zero = " <> '00000000-0000-0000-0000-000000000000'::uuid)"
	const spaces = "' \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'::text"
	// pg_get_expr keeps the whitespace literal intact. Pin each expression
	// separately so a renamed or swapped check is visible even on empty tables.
	checks := map[string]string{
		"inert": "false", "id": "(id" + zero, "decided": "isfinite(decided_at)",
		"caller": "(caller_account_id" + zero, "target": "(target_run_id" + zero,
		"audit": "(audit_entry_id" + zero, "stage_id": "(target_stage_id" + zero,
		"result_id": "(result_run_id" + zero, "attempt_id": "(dispatch_attempt_id" + zero,
		"key":           "((idempotency_key <> ''::text) AND (idempotency_key = btrim(idempotency_key, " + spaces + ")))",
		"verb":          "(verb = ANY (ARRAY['recover'::text, 'retry'::text, 'dispatch'::text]))",
		"actor_kind":    "(actor_kind = ANY (ARRAY['user'::text, 'agent'::text, 'system'::text]))",
		"actor_subject": "(btrim(actor_subject, " + spaces + ") <> ''::text)",
		"head":          `((head_at_decision COLLATE "C") ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'::text)`,
		"version":       "(fingerprint_version = 1)", "fingerprint": "(octet_length(payload_fingerprint) = 32)",
		"sequence":    "(audit_sequence > 0)",
		"disposition": "(disposition = ANY (ARRAY['accepted'::text, 'queued'::text, 'refused'::text]))",
		"queue":       "((disposition <> 'queued'::text) OR (verb = 'dispatch'::text))",
		"stage":       "((verb = 'recover'::text) = (target_stage_id IS NULL))",
		"state":       "((disposition = 'refused'::text) = (result_state IS NULL))",
		"result":      "(((verb = 'recover'::text) AND (disposition = 'accepted'::text)) = (result_run_id IS NOT NULL))",
		"transition": `CASE
    WHEN (disposition = 'refused'::text) THEN true
    WHEN (disposition = 'queued'::text) THEN (result_state = 'queued'::text)
    WHEN (verb = 'recover'::text) THEN (((result_state = 'pending'::text) AND (result_run_id <> target_run_id)) OR ((result_state = 'running'::text) AND (result_run_id = target_run_id)))
    WHEN (verb = 'retry'::text) THEN (result_state = ANY (ARRAY['pending'::text, 'awaiting_approval'::text, 'awaiting_children'::text]))
    ELSE (result_state = 'dispatched'::text)
END`,
		"refusal": `CASE
    WHEN (disposition = 'refused'::text) THEN ((refusal_code IS NOT NULL) AND
    CASE verb
        WHEN 'recover'::text THEN (refusal_code = 'recovery_not_eligible'::text)
        WHEN 'retry'::text THEN (refusal_code = ANY (ARRAY['retry_not_applicable'::text, 'delegation_condition_unmet'::text]))
        WHEN 'dispatch'::text THEN (refusal_code = ANY (ARRAY['dispatch_not_admissible'::text, 'slot_waiter_expired'::text]))
        ELSE true
    END)
    ELSE (refusal_code IS NULL)
END`,
		"attempt": `CASE
    WHEN ((verb = 'dispatch'::text) AND ((disposition = ANY (ARRAY['accepted'::text, 'queued'::text])) OR (refusal_code = 'slot_waiter_expired'::text))) THEN (dispatch_attempt_id IS NOT NULL)
    ELSE (dispatch_attempt_id IS NULL)
END`,
		"outcome": `CASE
    WHEN ((verb = 'dispatch'::text) AND (disposition = 'accepted'::text)) THEN ((outcome = 'unknown'::text) AND ((unknown_effect = 'runner_spawn'::text) IS TRUE) AND (unknown_since IS NOT NULL) AND isfinite(unknown_since) AND (unknown_since >= decided_at))
    ELSE ((outcome = 'none'::text) AND (unknown_effect IS NULL) AND (unknown_since IS NULL))
END`,
	}
	got := repositoryValue[map[string]string](t, read, `SELECT jsonb_object_agg(conname,pg_get_expr(conbin,conrelid))
		FROM pg_constraint WHERE conrelid=$1 AND contype='c'`, oid)
	for suffix, want := range checks {
		if expr := strings.TrimSpace(got["operator_action_receipts_"+suffix]); expr != want {
			t.Errorf("receipt check %s = %q, want %q", suffix, expr, want)
		}
	}
	if !repositoryValue[bool](t, read, `SELECT count(*)=$2 AND bool_and(convalidated AND conislocal
		AND NOT condeferrable AND NOT condeferred AND conrelid=$1)
		AND count(*) FILTER (WHERE contype='p' AND conname='operator_action_receipts_pkey'
			AND conkey=ARRAY[1]::smallint[] AND conindid='public.operator_action_receipts_pkey'::regclass)=1
		FROM pg_constraint WHERE conrelid=$1 OR confrelid=$1`, oid, len(checks)+4) {
		t.Error("unexpected constraint inventory, validation, locality or primary key")
	}
	// Each FK contributes two check triggers here and two action triggers
	// on its own parent. Bind both ends through the actual constraint OID.
	if !repositoryValue[bool](t, read, `WITH fk AS (
		SELECT c.* FROM pg_constraint c JOIN pg_attribute p ON p.attrelid=c.confrelid
			AND p.attname='id' AND c.confkey=ARRAY[p.attnum]
		WHERE c.conrelid=$1 AND c.contype='f' AND c.confupdtype='a' AND c.confmatchtype='s'
			AND (c.conname,c.conkey[1],c.confrelid,c.confdeltype) IN (
			 ('operator_action_receipts_caller_account_id_fkey',3,'public.accounts'::regclass,'r'),
			 ('operator_action_receipts_target_run_id_fkey',5,'public.runs'::regclass,'c'),
			 ('operator_action_receipts_audit_entry_id_fkey',12,'public.audit_entries'::regclass,'r'))
	), triggers AS (
		SELECT f.oid,t.tgisinternal AND t.tgenabled='O' AND t.tgconstrindid=f.conindid
			AND NOT t.tgdeferrable AND NOT t.tginitdeferred AND p.pronamespace='pg_catalog'::regnamespace AS ok,
			CASE WHEN t.tgrelid=f.conrelid AND t.tgconstrrelid=f.confrelid AND t.tgtype=5 AND p.proname='RI_FKey_check_ins' THEN 1
			 WHEN t.tgrelid=f.conrelid AND t.tgconstrrelid=f.confrelid AND t.tgtype=17 AND p.proname='RI_FKey_check_upd' THEN 2
			 WHEN t.tgrelid=f.confrelid AND t.tgconstrrelid=f.conrelid AND t.tgtype=17 AND p.proname='RI_FKey_noaction_upd' THEN 3
			 WHEN t.tgrelid=f.confrelid AND t.tgconstrrelid=f.conrelid AND t.tgtype=9
			   AND p.proname=CASE f.confdeltype WHEN 'c' THEN 'RI_FKey_cascade_del' ELSE 'RI_FKey_restrict_del' END THEN 4
			END AS action
		FROM pg_trigger t LEFT JOIN fk f ON t.tgconstraint=f.oid JOIN pg_proc p ON p.oid=t.tgfoid
		WHERE t.tgrelid=$1 OR t.tgconstrrelid=$1 OR f.oid IS NOT NULL)
		SELECT count(*)=12 AND bool_and(ok) AND count(action)=12 AND count(DISTINCT (oid,action))=12 FROM triggers`, oid) {
		t.Error("expected three exact FKs and their twelve internal RI triggers")
	}
}

// C1–3 and C4–6: omitting, reversing or changing the predicate of
// key_target or target_id changes its installed definition. C7–11 exercise
// the expiry index and both membership arms. C12 makes attempt_idx full.
func opCatIndexes(t *testing.T, read *pgx.Conn, oid uint32) {
	t.Helper()
	const keyed = "(idempotency_key IS NOT NULL)"
	want := []struct {
		suffix, keys, numbers, predicate string
		unique, nullsEqual               bool
	}{
		{"pkey", "id", "1", "", true, false},
		{"caller_key_idx", "caller_account_id, idempotency_key", "3 4", keyed, true, true},
		{"key_target_idx", "idempotency_key, target_run_id", "4 5", keyed, false, false},
		{"target_id_idx", "target_run_id, id", "5 1", "", false, false},
		{"expiry_idx", "id", "1", "((idempotency_key IS NULL) OR (disposition = 'refused'::text))", false, false},
		{"attempt_idx", "dispatch_attempt_id", "19", "(dispatch_attempt_id IS NOT NULL)", true, false},
	}
	if n := repositoryValue[int](t, read, "SELECT count(*) FROM pg_index WHERE indrelid=$1", oid); n != len(want) {
		t.Errorf("receipt index count=%d, want %d", n, len(want))
	}
	for _, idx := range want {
		name := "operator_action_receipts_" + idx.suffix
		create := "CREATE "
		if idx.unique {
			create += "UNIQUE "
		}
		ddl := create + "INDEX " + name + " ON " + op137Table + " USING btree (" + idx.keys + ")"
		if idx.nullsEqual {
			ddl += " NULLS NOT DISTINCT"
		}
		if idx.predicate != "" {
			ddl += " WHERE " + idx.predicate
		}
		var def string
		var matches bool
		err := read.QueryRow(t.Context(), `SELECT pg_get_indexdef(i.indexrelid), am.amname='btree'
			AND c.relkind='i' AND c.relpersistence='p' AND c.relowner=current_user::regrole
			AND i.indisready AND i.indisvalid AND i.indimmediate AND i.indislive
			AND i.indisunique=$3 AND i.indnullsnotdistinct=$4 AND i.indisprimary=$5
			AND i.indkey::text=$6 AND i.indnatts=i.indnkeyatts AND i.indexprs IS NULL
			AND coalesce(pg_get_expr(i.indpred,i.indrelid),'')=$7
			AND NOT EXISTS (SELECT FROM generate_series(0,i.indnkeyatts-1) k
				JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[k]
				WHERE i.indcollation[k]<>a.attcollation)
			FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am am ON am.oid=c.relam
			WHERE i.indrelid=$1 AND c.relnamespace='public'::regnamespace AND c.relname=$2`,
			oid, name, idx.unique, idx.nullsEqual, idx.suffix == "pkey", idx.numbers, idx.predicate).Scan(&def, &matches)
		if err != nil || !matches || def != ddl {
			t.Errorf("%s: metadata match=%t, got %q, want %q (err=%v)", name, matches, def, ddl, err)
		}
	}
}

// Compare the complete earlier public catalog after subtracting only the
// independently checked additions. The group numbers follow receiptCatalog:
// relations, types, attributes, defaults, indexes, constraints, views, routines,
// triggers, policies. Retain order and null groups, including empty catalogs.
func opCatPrevious(t *testing.T, read *pgx.Conn, before opCatState) {
	t.Helper()
	oid := opCatCheck(t, read)
	after := opCatSnapshot(t, read)
	if before.oid != 0 || after.oid != oid || after.legacy != before.legacy || after.identities != before.identities ||
		after.seed != before.seed || after.defaults != before.defaults || after.sequences != before.sequences {
		t.Error("0137 changed earlier data, audit, repository identity, defaults, sequences or progress xmin, or wrong receipt identity")
	}
	opCatDelta(t, read, before, after, oid, 0)
}

// A zero routine OID preserves the entire routine group at 0137.
func opCatDelta(t *testing.T, read *pgx.Conn, before, after opCatState, oid, routine uint32) {
	t.Helper()
	opCatDeltaWithTrigger(t, read, before, after, oid, routine, 0)
}

// Only 0139 subtracts a noninternal trigger. Its caller verifies the binding
// and passes the exact trigger OID, never a table-wide exclusion.
func opCatDeltaWithTrigger(t *testing.T, read *pgx.Conn, before, after opCatState, oid, routine, trigger uint32) {
	t.Helper()
	if !repositoryValue[bool](t, read, `WITH rels AS (
			SELECT $3::oid AS oid UNION ALL SELECT indexrelid FROM pg_index WHERE indrelid=$3
		), types AS (
			SELECT oid FROM pg_type WHERE typrelid=$3 UNION ALL SELECT typarray FROM pg_type WHERE typrelid=$3
		), cons AS (SELECT oid FROM pg_constraint WHERE conrelid=$3),
		triggers AS (SELECT $7::oid AS oid WHERE $7<>0
			UNION ALL SELECT oid FROM pg_trigger WHERE tgisinternal AND tgconstraint IN
			(SELECT oid FROM pg_constraint WHERE conrelid=$3 AND contype='f'))
		SELECT $1::jsonb=jsonb_agg((
			SELECT jsonb_agg(obj ORDER BY pos)
			FROM jsonb_array_elements(nullif(grp,'null')) WITH ORDINALITY r(obj,pos)
			WHERE NOT CASE n
			 WHEN 1 THEN (obj->>0)::oid IN (SELECT oid FROM rels)
			 WHEN 2 THEN (obj->>'oid')::oid IN (SELECT oid FROM types)
			 WHEN 3 THEN (obj->>'attrelid')::oid IN (SELECT oid FROM rels)
			 WHEN 5 THEN (obj->>'indexrelid')::oid IN (SELECT oid FROM rels)
			 WHEN 6 THEN (obj->>'oid')::oid IN (SELECT oid FROM cons)
			 WHEN 8 THEN (obj->>'oid')::oid=$6::oid
			 WHEN 9 THEN (obj->>'oid')::oid IN (SELECT oid FROM triggers)
			 ELSE false END
		) ORDER BY n)
		AND $4::jsonb=(SELECT jsonb_agg(edge ORDER BY pos)
			FROM jsonb_array_elements($5::jsonb) WITH ORDINALITY d(edge,pos)
			WHERE ((edge->>'classid')::oid,(edge->>'objid')::oid) NOT IN (
				SELECT 'pg_class'::regclass,oid FROM rels
				UNION ALL SELECT 'pg_class'::regclass,reltoastrelid FROM pg_class WHERE oid=$3
				UNION ALL SELECT 'pg_type'::regclass,oid FROM types
				UNION ALL SELECT 'pg_constraint'::regclass,oid FROM cons
				UNION ALL SELECT 'pg_trigger'::regclass,oid FROM triggers
				UNION ALL SELECT 'pg_proc'::regclass,$6::oid WHERE $6<>0))
		FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY groups(grp,n)`,
		before.catalog, after.catalog, oid, before.edges, after.edges, routine, trigger) {
		t.Error("changed the previous public catalog or dependencies outside the checked OIDs")
	}
}

// Membership is evaluated on the six stored decisions themselves. A tiny
// fixture need not produce an index scan. The seventh row is the independent
// control retained by op137WithRows.
func opCatExpiry(t *testing.T) {
	op137WithRows(t, func(db *pgx.Conn, base op137Row) {
		predicate := repositoryValue[string](t, db, `SELECT coalesce(pg_get_expr(indpred,indrelid),'true')
			FROM pg_index WHERE indrelid='public.operator_action_receipts'::regclass
			AND indexrelid='public.operator_action_receipts_expiry_idx'::regclass`)
		for _, disposition := range []string{"accepted", "queued", "refused"} {
			for _, keyed := range []bool{true, false} {
				row := maps.Clone(base)
				row["id"], row["idempotency_key"], row["disposition"] = uuid.New(), nil, disposition
				if keyed {
					row["idempotency_key"] = uuid.NewString()
				}
				switch disposition {
				case "queued":
					row["verb"], row["result_state"], row["dispatch_attempt_id"] = "dispatch", "queued", uuid.New()
				case "refused":
					row["result_state"], row["refusal_code"] = nil, "retry_not_applicable"
				}
				repositoryExec(t, db, op137Insert, row)
				op137CheckRow(t, db, row)
				got := repositoryValue[bool](t, db, "SELECT ("+predicate+") IS TRUE FROM "+op137Table+" WHERE id=$1", row["id"])
				want := !keyed || disposition == "refused"
				t.Logf("%s keyed=%t expiry=%t", disposition, keyed, got)
				if got != want {
					t.Errorf("%s keyed=%t expiry=%t, want %t", disposition, keyed, got, want)
				}
			}
		}
	})
}

// C14–16: widening either name list or dropping the relation binding
// hides the corresponding committed object from the legacy comparison.
func TestOperatorReceiptSnapshotExclusions(t *testing.T) {
	for _, tc := range []struct{ name, ddl, witness string }{
		{"near-index", "CREATE INDEX operator_action_receipts_expiry_idx_extra ON public.operator_action_receipts(id)",
			`SELECT indexrelid FROM pg_index WHERE indrelid='public.operator_action_receipts'::regclass
			 AND indexrelid='public.operator_action_receipts_expiry_idx_extra'::regclass AND indisvalid`},
		{"extra-check", "ALTER TABLE public.operator_action_receipts ADD CONSTRAINT operator_action_receipts_extra CHECK (id IS NOT NULL)",
			`SELECT oid FROM pg_constraint WHERE conrelid='public.operator_action_receipts'::regclass
			 AND contype='c' AND conname='operator_action_receipts_extra' AND convalidated`},
		{"other-relation", "ALTER TABLE public.runs ADD CONSTRAINT operator_action_receipts_inert CHECK (repo IS NOT NULL)",
			`SELECT oid FROM pg_constraint WHERE conrelid='public.runs'::regclass
			 AND contype='c' AND conname='operator_action_receipts_inert' AND convalidated`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			dsn := pgtest.NewURL(t)
			downThrough(t, dsn, "0137")
			db := historicalOpen(t, timer, dsn, 136)
			checkReceiptVersion(t, dsn, db.reader, 136, false)
			repositoryExec(t, db.writer, insertRepositoryRun, uuid.New())
			before := planDefectLegacySnapshot(t, db.reader, false)
			historicalPrefix(t, dsn, "0137")
			read := migrationConn(t, dsn)
			checkReceiptVersion(t, dsn, read, 137, false)
			opCatCheck(t, read)
			if planDefectLegacySnapshot(t, read, false) != before {
				t.Fatal("0137 indexes or constraints leaked into legacy snapshot")
			}
			repositoryExec(t, db.writer, tc.ddl)
			after := migrationConn(t, dsn)
			t.Logf("committed %s oid=%d", tc.name, repositoryValue[uint32](t, after, tc.witness))
			if planDefectLegacySnapshot(t, after, false) == before {
				t.Errorf("legacy snapshot hid committed %s", tc.ddl)
			}
		})
	}
}
