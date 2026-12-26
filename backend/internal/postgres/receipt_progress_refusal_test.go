package postgres_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// Include arbitrary extra columns and the automatic edges themselves. Views
// have no xmin, but must remain queryable after a refused reversal.
type reversalState struct {
	catalog, legacy, edges, rows string
}

func reversalSnapshot(t *testing.T, db *pgx.Conn) reversalState {
	t.Helper()
	s := reversalState{catalog: receiptCatalog(t, db, false), legacy: receiptLegacyRows(t, db), rows: "absent"}
	kind := repositoryValue[string](t, db, `SELECT coalesce((SELECT relkind::text FROM pg_class
		WHERE oid=to_regclass('public.receipt_expiry_progress')),'')`)
	if kind == "" {
		return s
	}
	s.edges = repositoryValue[string](t, db, `SELECT coalesce(jsonb_agg(d ORDER BY classid,objid,objsubid,refobjsubid,deptype)::text,'[]')
		FROM pg_depend d WHERE refclassid='pg_class'::regclass AND refobjid='public.receipt_expiry_progress'::regclass`)
	if kind == "v" {
		s.rows = repositoryValue[string](t, db, "SELECT jsonb_agg(p)::text FROM public.receipt_expiry_progress p")
	} else {
		s.rows = repositoryValue[string](t, db, `SELECT coalesce(jsonb_agg(jsonb_build_array(xmin,p) ORDER BY ctid)::text,'[]')
		FROM public.receipt_expiry_progress p`)
	}
	return s
}

// Run returns a database.Error value. The final SetVersion INSERT returns
// a pointer. Inspect the original server error, never the echoed SQL.
func checkReversalError(t *testing.T, err error, code, reason string) {
	t.Helper()
	var body database.Error
	var marker *database.Error
	var pg *pgconn.PgError
	if code == "23514" {
		if !errors.As(err, &marker) || !errors.As(marker.OrigErr, &pg) ||
			!strings.HasPrefix(string(marker.Query), `INSERT INTO "public"."schema_migrations"`) || pg.ConstraintName != reason {
			t.Errorf("want journal INSERT 23514 %s, got %s", reason, pg16ErrorCode(err))
			return
		}
	} else if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) {
		t.Errorf("want body %s %q, got %s", code, reason, pg16ErrorCode(err))
		return
	}
	t.Logf("first=%s %s %s", pg.Code, pg.Message, pg.Detail)
	if pg.Code != code || !strings.Contains(pg.Message, reason) {
		t.Errorf("want %s %q, got %s %q", code, reason, pg.Code, pg.Message)
	}
	if code == "P0001" && !strings.Contains(pg.Message+pg.Detail, "Stop and check the actual schema and migration journal separately") {
		t.Error("missing 0136 recovery advice")
	}
}

func checkReversalRetries(t *testing.T, dsn string, read *pgx.Conn, target uint, want reversalState) {
	t.Helper()
	checkReceiptVersion(t, dsn, read, target, true)
	journal := receiptJournalIdentity(t, read)
	for i, retry := range []func(string) error{postgres.MigrateUp, postgres.MigrateDown} {
		err := retry(dsn)
		var dirty migrate.ErrDirty
		if !errors.As(err, &dirty) || dirty.Version != int(target) {
			t.Fatalf("retry %d: want ErrDirty at %d, got %s", i, target, pg16ErrorCode(err))
		}
		if i == 0 {
			t.Logf("retry contains force %d: %t. Verify actual schema first.", target, strings.Contains(err.Error(), fmt.Sprintf("force %d", target)))
		}
		again := migrationConn(t, dsn)
		checkReceiptVersion(t, dsn, again, target, true)
		if receiptJournalIdentity(t, again) != journal || reversalSnapshot(t, again) != want {
			t.Fatalf("retry %d changed committed state or dirty journal", i)
		}
	}
}

func checkReversalFailure(t *testing.T, dsn string, before reversalState, target uint, err error, code, reason string) {
	t.Helper()
	read := migrationConn(t, dsn)
	after := reversalSnapshot(t, read)
	t.Logf("journal=%s rows before=%s after=%s catalog unchanged=%t edges unchanged=%t", receiptJournal(t, read), before.rows, after.rows, before.catalog == after.catalog, before.edges == after.edges)
	checkReversalError(t, err, code, reason)
	if after != before {
		objects := repositoryValue[string](t, read, `SELECT jsonb_build_array(to_regclass('public.receipt_expiry_progress'),
			to_regclass('public.progress_seq'),to_regclass('public.progress_idx'),
			(SELECT count(*) FROM pg_constraint WHERE conname='progress_extra'))::text`)
		t.Errorf("migration changed catalog, dependencies or rows: progress/seq/index/check count=%s", objects)
	}
	checkReversalRetries(t, dsn, read, target, before)
}

func TestReceiptProgressRefusal(t *testing.T) {
	const (
		auto = `SELECT count(*)>0 FROM pg_depend WHERE refclassid='pg_class'::regclass
			AND refobjid='public.receipt_expiry_progress'::regclass AND deptype='a' AND `
		unexpected = "0136 down: unexpected automatic dependency on receipt_expiry_progress"
		table      = "public.receipt_expiry_progress"
		alter      = "ALTER TABLE " + table + " "
		noPK       = alter + "DROP CONSTRAINT receipt_expiry_progress_pkey"
		shape      = "0136 down: unexpected receipt_expiry_progress relation or column shape"
		badKey     = "0136 down: progress singleton is not TRUE"
	)
	for _, tc := range []struct{ name, setup, witness, reason string }{
		{"empty", "DELETE FROM " + table, "SELECT count(*)=0 FROM " + table, "0136 down: expected one progress row, found 0"},
		{"two", noPK + "; INSERT INTO " + table + " VALUES (TRUE,NULL)",
			"SELECT count(*)=2 AND bool_and(singleton IS TRUE AND cursor_id IS NULL) FROM " + table, "0136 down: expected one progress row, found 2"},
		{"false", alter + "DROP CONSTRAINT receipt_expiry_progress_singleton_true; UPDATE " + table + " SET singleton=false",
			"SELECT singleton IS FALSE AND cursor_id IS NULL FROM " + table, badKey},
		{"null-key", noPK + ", DROP CONSTRAINT receipt_expiry_progress_singleton_true, ALTER singleton DROP NOT NULL; UPDATE " + table + " SET singleton=NULL",
			"SELECT singleton IS NULL AND cursor_id IS NULL FROM " + table, badKey},
		{"uuid", alter + "DROP CONSTRAINT receipt_expiry_progress_cursor_null; UPDATE " + table + " SET cursor_id=gen_random_uuid()",
			"SELECT singleton IS TRUE AND cursor_id IS NOT NULL FROM " + table, "0136 down: progress cursor_id is not NULL"},
		{"extra-column", alter + "ADD COLUMN note text; UPDATE " + table + " SET note='retain'",
			"SELECT note='retain' FROM " + table, shape},
		{"wrong-type", alter + "ALTER cursor_id TYPE text",
			"SELECT pg_typeof(cursor_id)='text'::regtype AND cursor_id IS NULL FROM " + table, shape},
		{"wrong-kind", "DROP TABLE " + table + "; CREATE VIEW " + table + " AS SELECT true AS singleton, NULL::uuid AS cursor_id",
			"SELECT relkind='v' FROM pg_class WHERE oid='public.receipt_expiry_progress'::regclass", shape},
		{"owned-sequence", "CREATE SEQUENCE public.progress_seq OWNED BY " + table + ".cursor_id",
			auto + "classid='pg_class'::regclass AND objid='public.progress_seq'::regclass AND refobjsubid=2", unexpected},
		{"extra-index", "CREATE INDEX progress_idx ON " + table + " (cursor_id)",
			auto + "classid='pg_class'::regclass AND objid='public.progress_idx'::regclass", unexpected},
		{"extra-check", alter + "ADD CONSTRAINT progress_extra CHECK (singleton IS NOT NULL)",
			auto + `classid='pg_constraint'::regclass AND objid=(SELECT oid FROM pg_constraint
				WHERE conrelid=refobjid AND conname='progress_extra')`, unexpected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			dsn := pgtest.NewURL(t)
			downThrough(t, dsn, "0137")
			db := historicalOpen(t, timer, dsn, 136)
			checkReceiptVersion(t, dsn, db.reader, 136, false)
			receiptSeed(t, db.reader)
			newChildPRFixture(t, db.writer, nil)
			repositoryExec(t, db.writer, tc.setup)
			if !repositoryValue[bool](t, db.reader, tc.witness) {
				t.Fatal("missing committed drift", tc.name)
			}
			before := reversalSnapshot(t, db.reader)
			checkReversalFailure(t, dsn, before, 135, postgres.MigrateDown(dsn), "P0001", tc.reason)
		})
	}
}

// Supply the current and next pair to stock migrate on a real 135/136
// database. Read the files before starting a competing migration goroutine.
func progressPairs(t *testing.T) fstest.MapFS {
	t.Helper()
	pairs := fstest.MapFS{}
	for _, base := range []string{"0135_child_pr_evidence", "0136_receipt_expiry_progress"} {
		for _, suffix := range []string{".up.sql", ".down.sql"} {
			name := base + suffix
			data, err := fs.ReadFile(postgres.Migrations(), name)
			if err != nil {
				t.Fatal(err)
			}
			pairs[name] = &fstest.MapFile{Data: data}
		}
	}
	return pairs
}

// Inject a runtime error after DROP in the same unsplit pgx5 Run.
func progressFaultDown(t *testing.T, dsn string) error {
	t.Helper()
	pairs := progressPairs(t)
	down := pairs["0136_receipt_expiry_progress.down.sql"]
	down.Data = append(down.Data, "\nSELECT 1/0;\n"...)
	src, err := iofs.New(pairs, ".")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid fixture URL")
	}
	u.Scheme = "pgx5"
	m, err := migrate.NewWithSourceInstance("iofs", src, u.String())
	if err != nil {
		t.Fatalf("open fault migrator: %s", pg16ErrorCode(err))
	}
	defer func() { _, _ = m.Close() }()
	return m.Steps(-1)
}

// For successful bodies compare the earlier schema and data independently
// of whether the final journal write committed.
func checkProgressBody(t *testing.T, read *pgx.Conn, target uint, catalog, legacy string) {
	t.Helper()
	if target == 136 {
		t.Logf("actual 136 TRUE/NULL xmin=%s", receiptSeed(t, read))
		checkProgressPrivate(t, read)
	} else if repositoryValue[bool](t, read, "SELECT to_regclass('public.receipt_expiry_progress') IS NOT NULL") {
		t.Fatal("actual 135 still contains progress")
	}
	if receiptCatalog(t, read, target == 136) != catalog || receiptLegacyRows(t, read) != legacy {
		t.Fatal("migration changed earlier catalog or data")
	}
}

func TestReceiptProgressRollback(t *testing.T) {
	for _, name := range []string{"after-drop", "clean-down", "clean-up"} {
		t.Run(name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			dsn := startContainer(t)
			from, target := uint(136), uint(135)
			if name == "clean-up" {
				from, target = 135, 136
			}
			historicalPrefix(t, dsn, fmt.Sprintf("%04d", from))
			db := historicalOpen(t, timer, dsn, from)
			checkReceiptVersion(t, dsn, db.reader, from, false)
			newChildPRFixture(t, db.writer, nil)
			if from == 136 {
				receiptSeed(t, db.reader)
			}
			if name == "after-drop" {
				before := reversalSnapshot(t, db.reader)
				checkReversalFailure(t, dsn, before, 135, progressFaultDown(t, dsn), "22012", "division by zero")
				return
			}
			const constraint = "reject_clean_target"
			const reject = `ALTER TABLE public.schema_migrations ADD CONSTRAINT reject_clean_target CHECK (dirty OR version<>%d)`
			repositoryExec(t, db.writer, fmt.Sprintf(reject, target))
			catalog, legacy := receiptCatalog(t, db.reader, from == 136), receiptLegacyRows(t, db.reader)
			var err error
			if target == 135 {
				err = postgres.MigrateDown(dsn)
			} else {
				err = progressUp136(t, dsn)
			}
			read := migrationConn(t, dsn)
			after := reversalSnapshot(t, read)
			t.Logf("final marker journal=%s committed rows=%s", receiptJournal(t, read), after.rows)
			checkProgressBody(t, read, target, catalog, legacy)
			checkReversalError(t, err, "23514", constraint)
			checkReversalRetries(t, dsn, read, target, after)
		})
	}
}
