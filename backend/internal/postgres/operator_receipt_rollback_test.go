package postgres_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type rollbackBoundary struct {
	version                         uint
	up, down, table, routine, abort string
	clone                           func(*testing.T, *pg16Timing) historicalDB
	pairs                           func(*testing.T) fstest.MapFS
	previous                        func(*testing.T, *pgx.Conn, opCatState)
}

func receiptBoundary() rollbackBoundary {
	return rollbackBoundary{
		version: 137, up: op137Up, down: op137Down, table: op137Table, abort: opDownAbort,
		clone: op137Clone, pairs: op137Pairs, previous: opCatPrevious,
	}
}

// Take LIKE/AS copies from the real heap before rewinding the private clone.
func (b rollbackBoundary) opRollbackStart(t *testing.T, timer *pg16Timing, setup string) historicalDB {
	t.Helper()
	db := b.clone(t, timer)
	if setup != "" {
		repositoryExec(t, db.writer, setup)
	}
	downThrough(t, db.url, fmt.Sprintf("%04d", b.version))
	checkReceiptVersion(t, db.url, db.reader, b.version-1, false)
	populateProgressHistory(t, db)
	db.boundRun(t)
	return db
}

// R17–18: moving the final fault past COMMIT changes the heap despite the
// same 22012 and dirty destination. R19–20: admitting the clean INSERT
// changes just the marker outcome, with the body already committed.
func TestOperatorReceiptRollback(t *testing.T) {
	receiptBoundary().faults(t)
}

func (b rollbackBoundary) faults(t *testing.T) {
	t.Helper()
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
			db := b.opRollbackStart(t, timer, "")
			observe := func() *pgx.Conn { return clockRead(t, db.url) }
			file, target := b.down, b.version-1
			if tc.up {
				file, target = b.up, b.version
			}
			const constraint = "reject_clean_destination"
			if tc.clean {
				// NOT VALID leaves the original clean row alone on
				// clean-down. Every new row is checked, including both
				// markers on the intervening successful up.
				repositoryExec(t, db.writer, fmt.Sprintf(`ALTER TABLE public.schema_migrations
					ADD CONSTRAINT reject_clean_destination CHECK (dirty OR version <> %d) NOT VALID`, target))
			}
			prefix := opCatSnapshot(t, observe())
			before := prefix
			if !tc.up {
				if err := op137Step(db.url, b.pairs(t), true); err != nil {
					t.Fatalf("prepare %d: %s", b.version, pg16ErrorCode(err))
				}
				read := observe()
				checkReceiptVersion(t, db.url, read, b.version, false)
				b.previous(t, read, prefix)
				before = opCatSnapshot(t, read)
			}
			if !tc.clean {
				const end = "END\n$$;\n"
				// Witness CREATE or DROP in this message, before forcing
				// rollback. A no-op body must not pass on 22012 alone.
				match := fmt.Sprintf("(to_regclass('%s') IS NOT NULL) = %t", b.table, tc.up)
				if b.routine != "" {
					match += fmt.Sprintf(" AND (to_regprocedure('%s') IS NOT NULL) = %t", b.routine, tc.up)
				}
				fault := opDownProbe("SELECT 1", match) + "SELECT 1/0;\n"
				pairs := migrationVariant(t, b.pairs(t), file, end, end+fault)
				err := op137Step(db.url, pairs, tc.up)
				migrationRefusal{code: "22012", reason: "division by zero"}.check(t, db.url, observe, before, target, err)
				return
			}

			err := op137Step(db.url, b.pairs(t), tc.up)
			checkReversalError(t, err, "23514", constraint)
			var marker *database.Error
			var pg *pgconn.PgError
			if !errors.As(err, &marker) || !errors.As(marker.OrigErr, &pg) ||
				pg.SchemaName != "public" || pg.TableName != "schema_migrations" ||
				pg.Message != `new row for relation "schema_migrations" violates check constraint "reject_clean_destination"` ||
				pg.Detail != fmt.Sprintf("Failing row contains (%d, f).", target) {
				t.Errorf("expected rejection of only the clean public journal row at %d", target)
			}
			read := observe()
			after := opCatSnapshot(t, read)
			t.Logf("journal=%s -> %s receipt=%d -> %d clock=%d -> %d tracker=%d -> %d cursor xmin=%s",
				before.journal, after.journal, before.oid, after.oid, before.clockOID, after.clockOID, before.trackerOID, after.trackerOID, after.seed)
			if tc.up {
				b.previous(t, read, prefix)
			} else {
				prefix.journal = after.journal
				if after != prefix {
					t.Error("clean-down failure did not leave the exact earlier prefix")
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
			receiptBoundary().collision(t, tc.setup, tc.collision, tc.witness, tc.code, tc.reason)
		})
	}
}

func (b rollbackBoundary) collision(t *testing.T, setup, collision, witness, code, reason string) {
	t.Helper()
	timer := pg16StartTiming(t)
	defer timer.done()
	db := b.opRollbackStart(t, timer, setup)
	observe := func() *pgx.Conn { return clockRead(t, db.url) }
	repositoryExec(t, db.writer, collision)
	read := observe()
	if !repositoryValue[bool](t, read, witness) {
		t.Fatal("missing namespace collision")
	}
	before := opCatSnapshot(t, read)
	err := op137Step(db.url, b.pairs(t), true)
	migrationRefusal{code: code, reason: reason}.check(t, db.url, observe, before, b.version, err)
}

// R1–3 redirect one FK each. R4 collides with the shadow heap, R5–6
// protect the wrong heap, R12 and R21–24 attach one index there, and
// R13 reads its reduced owner ACL. Keep the decoy index-compatible.
func opRollbackShadow(t *testing.T) {
	receiptBoundary().opRollbackShadow(t, `
		CREATE TABLE shadow.accounts (id uuid PRIMARY KEY);
		CREATE TABLE shadow.audit_entries (id uuid PRIMARY KEY);
		CREATE TABLE shadow.operator_action_receipts AS TABLE public.operator_action_receipts WITH NO DATA;
		REVOKE TRUNCATE ON shadow.operator_action_receipts FROM CURRENT_USER;
		INSERT INTO shadow.operator_action_receipts (id) VALUES ('11111111-1111-1111-1111-111111111111')`, "receipt")
}

func (b rollbackBoundary) opRollbackShadow(t *testing.T, setup, variable string) {
	t.Helper()
	timer := pg16StartTiming(t)
	defer timer.done()
	name := strings.TrimPrefix(b.table, "public.")
	db := b.opRollbackStart(t, timer, fmt.Sprintf(`
		CREATE SCHEMA shadow;
		CREATE TABLE shadow.runs (id uuid PRIMARY KEY);
		CREATE TABLE shadow.schema_migrations (version bigint, dirty boolean);
		INSERT INTO shadow.schema_migrations VALUES (%d, false);`, b.version)+setup)
	read := db.reader
	if !repositoryValue[bool](t, read, fmt.Sprintf(`SELECT
		(SELECT version=%d AND NOT dirty FROM shadow.schema_migrations)
		AND (SELECT count(*)=1 FROM shadow.%s)
		AND (SELECT relacl IS DISTINCT FROM acldefault('r',relowner)
			FROM pg_class WHERE oid='shadow.%s'::regclass)`, b.version, name, name)) {
		t.Fatal("expected contrary shadow journal, row and owner ACL")
	}

	// Change only the body path, after the trusted settings and the
	// driver's public dirty write. Prove the decoys actually win lookup.
	hostile := fmt.Sprintf(`
DO $settings$
BEGIN
    IF current_setting('search_path') <> 'pg_catalog, pg_temp' THEN
        RAISE EXCEPTION 'unexpected migration path: %%', current_setting('search_path');
    END IF;
END
$settings$;
SET LOCAL search_path = shadow, pg_catalog, public, pg_temp;
DO $path$
BEGIN
    IF current_schema() <> 'shadow' OR '%s'::regclass <> 'shadow.%s'::regclass
       OR 'runs'::regclass <> 'shadow.runs'::regclass
       OR 'schema_migrations'::regclass <> 'shadow.schema_migrations'::regclass
       OR (SELECT dirty FROM public.schema_migrations) IS NOT TRUE THEN
        RAISE EXCEPTION 'expected shadow path with dirty public journal';
    END IF;
END
$path$;
`, name, name)
	const upEnd = "FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';"
	up := migrationVariant(t, b.pairs(t), b.up, upEnd, upEnd+hostile)
	// R7 selects the contrary marker. R8 must be visible before DROP
	// can acquire the right lock itself. R9 sees nullable shadow columns,
	// R10 sees its row, and R11 removes it instead of the public heap.
	lockWitness := fmt.Sprintf(`    IF NOT EXISTS (SELECT FROM pg_catalog.pg_locks
        WHERE pid=pg_backend_pid() AND granted AND mode='AccessExclusiveLock'
          AND relation='%s'::regclass) THEN
        RAISE EXCEPTION 'missing exclusive lock on %s before inspection';
    END IF;
`, b.table, b.table)
	const downEnd = "SET LOCAL row_security = off;"
	down := b.pairs(t)
	head, _, ok := strings.Cut(string(down[b.down].Data), "    "+variable+" := ")
	if !ok || strings.Count(head, downEnd) != 1 {
		t.Fatal("expected down settings followed by the locked OID lookup")
	}
	migrationVariant(t, down, b.down, head, strings.Replace(head, downEnd, downEnd+hostile, 1)+lockWitness)
	b.namespaceWalk(t, db, up, down, opRollbackDecoys(t, read, name))
}

func (b rollbackBoundary) namespaceWalk(t *testing.T, db historicalDB, up, down fstest.MapFS, shadow string) {
	t.Helper()
	name := strings.TrimPrefix(b.table, "public.")
	observe := func() *pgx.Conn { return clockRead(t, db.url) }
	prefix := opCatSnapshot(t, db.reader)
	err := op137Step(db.url, up, true)
	read := b.opRollbackResult(t, observe, prefix, b.version, err)
	if shadow != "" && opRollbackDecoys(t, read, name) != shadow {
		t.Error("up changed shadow relations, indexes, access, data or journal")
	}
	t.Logf("FK targets=%s", repositoryValue[string](t, read, `SELECT string_agg(
		confrelid::regclass::text||'='||confrelid::text, ',' ORDER BY conname)
		FROM pg_constraint WHERE conrelid=$1::regclass AND contype='f'`, b.table))
	b.previous(t, read, prefix)

	installed := opCatSnapshot(t, read)
	err = op137Step(db.url, down, false)
	read = b.opRollbackResult(t, observe, installed, b.version-1, err)
	after := opCatSnapshot(t, read)
	prefix.journal = after.journal
	if after != prefix {
		t.Errorf("down did not restore %d, receipt=%d clock=%d tracker=%d", b.version-1, after.oid, after.clockOID, after.trackerOID)
	}
	if shadow != "" && opRollbackDecoys(t, read, name) != shadow {
		t.Error("down changed shadow relations, indexes, access, data or journal")
	}
}

func opRollbackDecoys(t *testing.T, read *pgx.Conn, name string) string {
	t.Helper()
	return repositoryValue[string](t, read, opRollbackDecoyState("shadow", name))
}

// Both names are fixture constants. Temporary rows are created and checked
// in one driver transaction, so include ctid to catch same-xmin rewrites.
func opRollbackDecoyState(schema, name string) string {
	return fmt.Sprintf(`WITH ns AS (SELECT relnamespace AS id FROM pg_class WHERE oid='%[1]s.runs'::regclass)
		SELECT jsonb_build_array(
		(SELECT jsonb_agg(jsonb_build_array(oid,relname,relacl,relrowsecurity,relforcerowsecurity)
		 ORDER BY oid) FROM pg_class WHERE relnamespace=(SELECT id FROM ns)),
		(SELECT jsonb_agg(p ORDER BY oid) FROM pg_proc p
		 WHERE pronamespace=(SELECT id FROM ns)),
		(SELECT jsonb_agg(jsonb_build_array(xmin,ctid,m)) FROM %[1]s.schema_migrations m),
		(SELECT jsonb_agg(jsonb_build_array(xmin,ctid,r)) FROM %[1]s.runs r),
		(SELECT jsonb_agg(jsonb_build_array(xmin,ctid,c)) FROM %[1]s.%[2]s c))::text`, schema, name)
}

func (b rollbackBoundary) opRollbackResult(t *testing.T, observe func() *pgx.Conn, before opCatState, target uint, err error) *pgx.Conn {
	t.Helper()
	read := observe()
	dsn := read.Config().ConnString()
	t.Logf("journal=%s public=%d shadow=%d", receiptJournalIdentity(t, read),
		repositoryValue[uint32](t, read, "SELECT coalesce(to_regclass($1)::oid,0)", b.table),
		repositoryValue[uint32](t, read, "SELECT coalesce(to_regclass($1)::oid,0)", "shadow."+strings.TrimPrefix(b.table, "public.")))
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
