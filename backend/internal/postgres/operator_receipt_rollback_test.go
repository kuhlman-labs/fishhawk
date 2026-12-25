package postgres_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Take any LIKE/AS copies from the real heap before rewinding the private
// clone. All cases start with the same populated, independently read 0136.
func opRollbackStart(t *testing.T, timer *pg16Timing, setup string) historicalDB {
	t.Helper()
	db := op137Clone(t, timer)
	if setup != "" {
		repositoryExec(t, db.writer, setup)
	}
	downThrough(t, db.url, "0137")
	checkReceiptVersion(t, db.url, db.reader, 136, false)
	populateProgressHistory(t, db)
	db.boundRun(t)
	return db
}

// R17–18: moving the final fault past COMMIT changes the heap despite the
// same 22012 and dirty destination. R19–20: admitting the clean INSERT
// changes just the marker outcome, with the body already committed.
func TestOperatorReceiptRollback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		up, clean bool
	}{
		{"after-create", true, false},
		{"after-drop", false, false},
		{"clean-up", true, true},
		{"clean-down", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := opRollbackStart(t, timer, "")
			observe := func() *pgx.Conn { return migrationConn(t, db.url) }
			file, target := op137Down, uint(136)
			if tc.up {
				file, target = op137Up, 137
			}
			const constraint = "reject_clean_destination"
			if tc.clean {
				// NOT VALID leaves the existing clean 136 row alone on
				// clean-down. Every new row is checked, including both
				// markers on the intervening successful up.
				repositoryExec(t, db.writer, fmt.Sprintf(`ALTER TABLE public.schema_migrations
					ADD CONSTRAINT reject_clean_destination CHECK (dirty OR version <> %d) NOT VALID`, target))
			}
			prefix := opCatSnapshot(t, observe())
			before := prefix
			if !tc.up {
				if err := op137Step(db.url, op137Pairs(t), true); err != nil {
					t.Fatalf("prepare 137: %s", pg16ErrorCode(err))
				}
				read := observe()
				checkReceiptVersion(t, db.url, read, 137, false)
				opCatPrevious(t, read, prefix)
				before = opCatSnapshot(t, read)
			}
			if !tc.clean {
				const end = "END\n$$;\n"
				// Witness CREATE or DROP in this message, before forcing
				// rollback. A no-op body must not pass on 22012 alone.
				fault := fmt.Sprintf(`DO $witness$
BEGIN
    IF (to_regclass('public.operator_action_receipts') IS NOT NULL) <> %t THEN
        RAISE EXCEPTION 'unexpected receipt presence before final fault';
    END IF;
END
$witness$;
SELECT 1/0;
`, tc.up)
				pairs := op137Variant(t, file, end, end+fault)
				err := op137Step(db.url, pairs, tc.up)
				opCatFailure(t, db.url, observe, before, target, err, "22012", "division by zero")
				return
			}

			err := op137Step(db.url, op137Pairs(t), tc.up)
			checkReversalError(t, err, "23514", constraint)
			var marker *database.Error
			var pg *pgconn.PgError
			if !errors.As(err, &marker) || !errors.As(marker.OrigErr, &pg) ||
				pg.SchemaName != "public" || pg.TableName != "schema_migrations" ||
				pg.Detail != fmt.Sprintf("Failing row contains (%d, f).", target) {
				t.Errorf("expected rejection of only the clean public journal row at %d", target)
			}
			read := observe()
			after := opCatSnapshot(t, read)
			t.Logf("journal=%s -> %s receipt=%d -> %d cursor xmin=%s",
				before.journal, after.journal, before.oid, after.oid, after.seed)
			if tc.up {
				opCatPrevious(t, read, prefix)
			} else {
				prefix.journal = after.journal
				if after != prefix {
					t.Error("clean-down failure did not leave the exact earlier 136 prefix")
				}
			}
			checkReceiptVersion(t, db.url, read, target, true)
			opCatRetries(t, db.url, observe, target, after)
		})
	}
}

func TestOperatorReceiptNamespace(t *testing.T) {
	t.Run("shadow", opRollbackShadow)
	// R14–16: IF NOT EXISTS adopts a compatible table, renaming the
	// occupying type frees the name, and skipping the last index leaves
	// the unrelated runs index in place. Each bypasses its native error.
	for _, tc := range []struct {
		name, setup, collision, witness, code, reason string
	}{
		{"table", "CREATE TABLE public.occupied (LIKE public.operator_action_receipts)",
			"ALTER TABLE public.occupied RENAME TO operator_action_receipts",
			`SELECT relkind='r' AND NOT EXISTS (SELECT FROM public.operator_action_receipts)
			 FROM pg_class WHERE oid='public.operator_action_receipts'::regclass`,
			"42P07", `relation "operator_action_receipts" already exists`},
		{"row-type", "", "CREATE TYPE public.operator_action_receipts AS ENUM ('occupied')",
			`SELECT typtype='e' AND typrelid=0 AND to_regclass('public.operator_action_receipts') IS NULL
			 FROM pg_type WHERE oid='public.operator_action_receipts'::regtype`,
			"42710", `type "operator_action_receipts" already exists`},
		{"late-index", "", "CREATE INDEX operator_action_receipts_attempt_idx ON public.runs (id)",
			`SELECT indisvalid AND indrelid='public.runs'::regclass
			 FROM pg_index WHERE indexrelid='public.operator_action_receipts_attempt_idx'::regclass`,
			"42P07", `relation "operator_action_receipts_attempt_idx" already exists`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			db := opRollbackStart(t, timer, tc.setup)
			observe := func() *pgx.Conn { return migrationConn(t, db.url) }
			repositoryExec(t, db.writer, tc.collision)
			read := observe()
			if !repositoryValue[bool](t, read, tc.witness) {
				t.Fatal("missing namespace collision")
			}
			before := opCatSnapshot(t, read)
			err := op137Step(db.url, op137Pairs(t), true)
			opCatFailure(t, db.url, observe, before, 137, err, tc.code, tc.reason)
		})
	}
}

// R1–3 redirect one FK each. R4 collides with the shadow heap, R5–6
// protect the wrong heap, R12 and R21–24 attach one index there, and
// R13 reads its reduced owner ACL. Keep the decoy index-compatible.
func opRollbackShadow(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := opRollbackStart(t, timer, `
		CREATE SCHEMA shadow;
		CREATE TABLE shadow.accounts (id uuid PRIMARY KEY);
		CREATE TABLE shadow.runs (id uuid PRIMARY KEY);
		CREATE TABLE shadow.audit_entries (id uuid PRIMARY KEY);
		CREATE TABLE shadow.schema_migrations (version bigint, dirty boolean);
		INSERT INTO shadow.schema_migrations VALUES (137, false);
		CREATE TABLE shadow.operator_action_receipts AS TABLE public.operator_action_receipts WITH NO DATA;
		REVOKE TRUNCATE ON shadow.operator_action_receipts FROM CURRENT_USER;
		INSERT INTO shadow.operator_action_receipts (id) VALUES ('11111111-1111-1111-1111-111111111111')`)
	observe := func() *pgx.Conn { return migrationConn(t, db.url) }
	read := observe()
	if !repositoryValue[bool](t, read, `SELECT
		(SELECT version=137 AND NOT dirty FROM shadow.schema_migrations)
		AND (SELECT count(*)=1 FROM shadow.operator_action_receipts)
		AND (SELECT relacl IS DISTINCT FROM acldefault('r',relowner)
			FROM pg_class WHERE oid='shadow.operator_action_receipts'::regclass)`) {
		t.Fatal("expected contrary shadow journal, row and owner ACL")
	}
	shadow := opRollbackDecoys(t, read)
	prefix := opCatSnapshot(t, read)

	// Change only the body path, after the trusted settings and the
	// driver's public dirty write. Prove the decoys actually win lookup.
	const hostile = `
SET LOCAL search_path = shadow, pg_catalog, public, pg_temp;
DO $path$
BEGIN
    IF current_schema() <> 'shadow' OR 'operator_action_receipts'::regclass <> 'shadow.operator_action_receipts'::regclass
       OR 'schema_migrations'::regclass <> 'shadow.schema_migrations'::regclass
       OR (SELECT dirty FROM public.schema_migrations) IS NOT TRUE THEN
        RAISE EXCEPTION 'expected shadow path with dirty public journal';
    END IF;
END
$path$;
`
	const upEnd = "FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';"
	up := op137Variant(t, op137Up, upEnd, upEnd+hostile)
	err := op137Step(db.url, up, true)
	read = opRollbackResult(t, observe, prefix, 137, err)
	if opRollbackDecoys(t, read) != shadow {
		t.Error("up changed shadow relations, indexes, access, data or journal")
	}
	t.Logf("FK targets=%s", repositoryValue[string](t, read, `SELECT string_agg(
		confrelid::regclass::text||'='||confrelid::text, ',' ORDER BY conname)
		FROM pg_constraint WHERE conrelid='public.operator_action_receipts'::regclass AND contype='f'`))
	opCatPrevious(t, read, prefix)

	// R7 selects the contrary marker. R8 must be visible before DROP
	// can acquire the right lock itself. R9 sees nullable shadow columns,
	// R10 sees its row, and R11 removes it instead of the public heap.
	const lockWitness = `    IF NOT EXISTS (SELECT FROM pg_catalog.pg_locks
        WHERE pid=pg_backend_pid() AND granted AND mode='AccessExclusiveLock'
          AND relation='public.operator_action_receipts'::regclass) THEN
        RAISE EXCEPTION 'missing exclusive lock on public receipt before inspection';
    END IF;
`
	const downEnd = "SET LOCAL row_security = off;"
	head, _, ok := strings.Cut(string(op137Pairs(t)[op137Down].Data), "    receipt := ")
	if !ok || strings.Count(head, downEnd) != 1 {
		t.Fatal("expected down settings followed by the locked OID lookup")
	}
	down := op137Variant(t, op137Down, head, strings.Replace(head, downEnd, downEnd+hostile, 1)+lockWitness)
	installed := opCatSnapshot(t, read)
	err = op137Step(db.url, down, false)
	read = opRollbackResult(t, observe, installed, 136, err)
	after := opCatSnapshot(t, read)
	prefix.journal = after.journal
	if after != prefix {
		t.Errorf("down did not restore 136, surviving public receipt OID=%d", after.oid)
	}
	if opRollbackDecoys(t, read) != shadow {
		t.Error("down changed shadow relations, indexes, access, data or journal")
	}
}

func opRollbackDecoys(t *testing.T, read *pgx.Conn) string {
	t.Helper()
	return repositoryValue[string](t, read, `SELECT jsonb_build_array(
		(SELECT jsonb_agg(jsonb_build_array(oid,relname,relacl,relrowsecurity,relforcerowsecurity)
		 ORDER BY oid) FROM pg_class WHERE relnamespace='shadow'::regnamespace),
		(SELECT jsonb_agg(jsonb_build_array(xmin,m)) FROM shadow.schema_migrations m),
		(SELECT jsonb_agg(jsonb_build_array(xmin,r)) FROM shadow.operator_action_receipts r))::text`)
}

func opRollbackResult(t *testing.T, observe func() *pgx.Conn, before opCatState, target uint, err error) *pgx.Conn {
	t.Helper()
	read := observe()
	dsn := read.Config().ConnString()
	t.Logf("journal=%s public=%d shadow=%d", receiptJournalIdentity(t, read),
		repositoryValue[uint32](t, read, "SELECT coalesce(to_regclass('public.operator_action_receipts')::oid,0)"),
		repositoryValue[uint32](t, read, "SELECT coalesce(to_regclass('shadow.operator_action_receipts')::oid,0)"))
	if err != nil {
		var body database.Error
		var pg *pgconn.PgError
		if errors.As(err, &body) && errors.As(body.OrigErr, &pg) {
			t.Errorf("qualified step to %d: %s %s %s", target, pg.Code, pg.Message, pg.Detail)
		} else {
			t.Errorf("qualified step to %d: %s", target, pg16ErrorCode(err))
		}
		after := opCatSnapshot(t, read)
		before.journal = after.journal
		if before != after {
			t.Error("unexpected namespace failure also changed the public prefix")
		}
		checkReceiptVersion(t, dsn, read, target, true)
		opCatRetries(t, dsn, observe, target, after)
		t.FailNow()
	}
	checkReceiptVersion(t, dsn, read, target, false)
	return read
}
