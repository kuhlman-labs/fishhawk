package postgres_test

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// Like historicalPrefix, but return the original error for first-cause assertions.
func progressUp136(t *testing.T, dsn string) error {
	t.Helper()
	embedded := postgres.Migrations()
	entries, err := fs.ReadDir(embedded, ".")
	if err != nil {
		t.Fatal(err)
	}
	prefix := fstest.MapFS{}
	for _, entry := range entries {
		name := entry.Name()
		if n, ok := migrationNumPrefix(name); ok && n <= 136 {
			data, err := fs.ReadFile(embedded, name)
			if err != nil {
				t.Fatal(err)
			}
			prefix[name] = &fstest.MapFile{Data: data}
		}
	}
	return postgres.MigrateUpFS(prefix, dsn)
}

func checkProgressPrivate(t *testing.T, db *pgx.Conn) {
	t.Helper()
	checkReceiptAdditions(t, db)
	if !repositoryValue[bool](t, db, `SELECT bool_and(a.grantor=c.relowner AND a.grantee=c.relowner AND NOT a.is_grantable)
		AND array_agg(a.privilege_type ORDER BY a.privilege_type)
			= ARRAY['DELETE','INSERT','REFERENCES','SELECT','TRIGGER','TRUNCATE','UPDATE']
		FROM pg_class c, aclexplode(coalesce(c.relacl,acldefault('r',c.relowner))) a
		WHERE c.oid='public.receipt_expiry_progress'::regclass`) {
		t.Fatal("expected complete owner-only progress ACL without grant options")
	}
	if !repositoryValue[bool](t, db, `WITH target AS (SELECT 'public.receipt_expiry_progress'::regclass AS id)
		SELECT NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid=id AND cardinality(attacl)>0)
		AND NOT EXISTS (SELECT FROM pg_policy WHERE polrelid=id)
		AND NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid=id)
		AND NOT EXISTS (SELECT FROM pg_constraint WHERE (conrelid=id OR confrelid=id) AND (NOT convalidated OR contype='f'))
		AND EXISTS (SELECT FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am a ON a.oid=c.relam
			WHERE i.indrelid=id AND i.indimmediate AND i.indisvalid AND a.amname='btree')
		AND NOT EXISTS (SELECT FROM pg_depend WHERE classid='pg_class'::regclass AND refclassid=classid
			AND (objid,refobjid) IN ((id,'public.runs'::regclass),('public.runs'::regclass,id)))
		FROM target`) {
		t.Fatal("unexpected progress column grants, policy, trigger, constraint, index or runs dependency")
	}
}

func TestReceiptProgressInert(t *testing.T) {
	for _, name := range []string{"fresh", "upgrade", "repeat", "clone"} {
		t.Run(name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			if name == "clone" {
				dsn := pgtest.NewURL(t)
				read := migrationConn(t, dsn)
				timer.version = repositoryValue[int](t, read, "SELECT current_setting('server_version_num')::int")
				timer.ready()
				// Inspect the template's copy before even opening the migrator.
				t.Logf("untouched clone journal=%s xmin=%s", receiptJournal(t, read), receiptSeed(t, read))
				checkProgressPrivate(t, read)
				checkReceiptVersion(t, dsn, read, highestEmbeddedMigration(t), false)
				return
			}
			dsn := startContainer(t)
			var catalog, rows string
			if name == "upgrade" {
				historicalPrefix(t, dsn, "0135")
				db := historicalOpen(t, timer, dsn, 135)
				checkReceiptVersion(t, dsn, db.reader, 135, false)
				f := newChildPRFixture(t, db.writer, nil)
				repositoryExec(t, db.writer, insertPlanDefectToken, f.run, []string{"write:plan-defects"}, f.stage, "attempt", strings.Repeat("a", 40))
				report := appendMigrationAudit(t, db.writer, f.run, f.stage, "plan_defect", `{"report":{"assumption":"fixture"}}`)
				repositoryExec(t, db.writer, insertPlanDefectIndex, report.Sequence, report.EntryHash, nil, f.run, f.stage)
				upload := f.source(t, db.writer, "trace_uploaded")
				if _, err := auditdb.New(db.writer).InsertChildPREvidence(t.Context(), childPRParams(upload, "upload", "A", nil)); err != nil {
					t.Fatal(err)
				}
				catalog, rows = receiptCatalog(t, db.reader, false), receiptLegacyRows(t, db.reader)
				historicalPrefix(t, dsn, "0136")
			} else {
				// Exercise the public current-tip entrypoint from empty and on repeat.
				timer.version = repositoryValue[int](t, migrationConn(t, dsn), "SELECT current_setting('server_version_num')::int")
				timer.ready()
				if err := postgres.MigrateUp(dsn); err != nil {
					t.Fatal(err)
				}
				tip := migrationConn(t, dsn)
				checkReceiptVersion(t, dsn, tip, highestEmbeddedMigration(t), false)
				if name == "repeat" {
					before, xmin := receiptCatalog(t, tip, false), receiptSeed(t, tip)
					if err := postgres.MigrateUp(dsn); err != nil {
						t.Fatal(err)
					}
					again := migrationConn(t, dsn)
					checkReceiptVersion(t, dsn, again, highestEmbeddedMigration(t), false)
					if receiptSeed(t, again) != xmin || receiptCatalog(t, again, false) != before {
						t.Fatal("repeated current up changed seed xmin or catalog identities")
					}
				}
				downThrough(t, dsn, "0137")
				if name == "repeat" {
					at136 := migrationConn(t, dsn)
					before, xmin := receiptCatalog(t, at136, false), receiptSeed(t, at136)
					historicalPrefix(t, dsn, "0136")
					again := migrationConn(t, dsn)
					if receiptSeed(t, again) != xmin || receiptCatalog(t, again, false) != before {
						t.Fatal("repeated 0136 changed seed xmin or catalog identities")
					}
				}
			}
			read := migrationConn(t, dsn)
			checkReceiptVersion(t, dsn, read, 136, false)
			xmin := receiptSeed(t, read)
			rls := repositoryValue[bool](t, read, "SELECT relrowsecurity FROM pg_class WHERE oid='public.receipt_expiry_progress'::regclass")
			t.Logf("clean 136 TRUE/NULL xmin=%s relrowsecurity=%t", xmin, rls)
			checkProgressPrivate(t, read)
			if name == "upgrade" && (receiptCatalog(t, read, true) != catalog || receiptLegacyRows(t, read) != rows) {
				t.Fatal("upgrade changed earlier objects, grants, data or xmin")
			}
		})
	}
}

func TestReceiptProgressConstraints(t *testing.T) {
	const insert = "INSERT INTO public.receipt_expiry_progress VALUES "
	for _, tc := range []struct {
		name, stmt, code, constraint, column string
		empty                                bool
	}{
		{"false", insert + "(false,NULL)", "23514", "receipt_expiry_progress_singleton_true", "", true},
		{"null-key", insert + "(NULL,NULL)", "23502", "", "singleton", true},
		{"duplicate", insert + "(true,NULL)", "23505", "receipt_expiry_progress_pkey", "", false},
		{"uuid-insert", insert + "(true,gen_random_uuid())", "23514", "receipt_expiry_progress_cursor_null", "", true},
		{"uuid-update", "UPDATE public.receipt_expiry_progress SET cursor_id=gen_random_uuid()", "23514", "receipt_expiry_progress_cursor_null", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			dsn := startContainer(t)
			historicalPrefix(t, dsn, "0136")
			db := historicalOpen(t, timer, dsn, 136)
			xmin := receiptSeed(t, db.reader)
			repositoryExec(t, db.writer, "BEGIN")
			if tc.empty {
				repositoryExec(t, db.writer, "DELETE FROM public.receipt_expiry_progress")
			}
			_, err := db.writer.Exec(t.Context(), tc.stmt)
			var pg *pgconn.PgError
			if err == nil {
				t.Errorf("expected %s, accepted rows=%s", tc.code, repositoryValue[string](t, db.writer,
					"SELECT json_agg(p)::text FROM public.receipt_expiry_progress p"))
			} else if !errors.As(err, &pg) || pg.Code != tc.code || pg.ConstraintName != tc.constraint ||
				pg.ColumnName != tc.column || pg.TableName != "receipt_expiry_progress" {
				t.Errorf("expected %s constraint=%s column=%s, got %v", tc.code, tc.constraint, tc.column, err)
			} else {
				t.Logf("%s %s", pg.Code, pg.Message)
			}
			repositoryExec(t, db.writer, "ROLLBACK")
			read := migrationConn(t, dsn)
			checkReceiptVersion(t, dsn, read, 136, false)
			if receiptSeed(t, read) != xmin {
				t.Fatal("seed changed across rollback")
			}
			t.Logf("rolled back, clean 136 original TRUE/NULL xmin=%s", xmin)
		})
	}
}

// Compare the whole committed state separately from the dirty target. The
// decoy's OID, witness grants and forced RLS flag are part of receiptCatalog.
type progressState struct {
	catalog, legacy, defaults, progress string
}

func readProgressState(t *testing.T, db *pgx.Conn) progressState {
	t.Helper()
	s := progressState{
		catalog:  receiptCatalog(t, db, false),
		legacy:   receiptLegacyRows(t, db),
		defaults: repositoryValue[string](t, db, "SELECT coalesce(jsonb_agg(d ORDER BY oid)::text,'[]') FROM pg_default_acl d"),
		progress: "absent",
	}
	if repositoryValue[bool](t, db, "SELECT to_regclass('public.receipt_expiry_progress') IS NOT NULL") {
		s.progress = repositoryValue[string](t, db, `SELECT jsonb_build_array(c.oid,c.relacl,c.relforcerowsecurity,
			(SELECT jsonb_agg(jsonb_build_array(xmin,singleton,cursor_id)) FROM public.receipt_expiry_progress))
			::text FROM pg_class c WHERE c.oid='public.receipt_expiry_progress'::regclass`)
	}
	return s
}

func checkProgressFailure(t *testing.T, dsn string, observe func() *pgx.Conn, before progressState, err error, target uint, code, reason string) {
	t.Helper()
	read := observe()
	after := readProgressState(t, read)
	t.Logf("journal=%s progress before=%s after=%s", receiptJournal(t, read), before.progress, after.progress)
	var body database.Error
	var pg *pgconn.PgError
	if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) {
		t.Fatalf("want %s %q, got %s", code, reason, pg16ErrorCode(err))
	}
	t.Logf("%s %s %s", pg.Code, pg.Message, pg.Detail)
	if pg.Code != code || !strings.Contains(pg.Message, reason) {
		t.Errorf("want %s %q, got %s %q", code, reason, pg.Code, pg.Message)
	}
	if pg.Code == "P0001" && !strings.Contains(pg.Message+pg.Detail, "Stop and check the actual schema and migration journal separately") {
		t.Error("missing 0136 recovery advice")
	}
	checkReceiptVersion(t, read.Config().ConnString(), read, target, true)
	if after != before {
		t.Fatal("failed migration changed public catalog, rows or defaults")
	}
	journal := receiptJournalIdentity(t, read)
	for _, retry := range []func(string) error{postgres.MigrateUp, postgres.MigrateDown} {
		err := retry(dsn)
		var dirty migrate.ErrDirty
		if !errors.As(err, &dirty) || dirty.Version != int(target) {
			t.Fatalf("retry: want ErrDirty at %d, got %s", target, pg16ErrorCode(err))
		}
		read := observe()
		checkReceiptVersion(t, read.Config().ConnString(), read, target, true)
		if receiptJournalIdentity(t, read) != journal || readProgressState(t, read) != before {
			t.Fatal("retry changed dirty journal, schema, ACLs or rows")
		}
	}
	t.Logf("both retries refused at dirty %d, journal and prior state unchanged", target)
}

func TestReceiptProgressUpFailure(t *testing.T) {
	t.Run("collision", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		dsn := startContainer(t)
		historicalPrefix(t, dsn, "0135")
		db := historicalOpen(t, timer, dsn, 135)
		checkReceiptVersion(t, dsn, db.reader, 135, false)
		newChildPRFixture(t, db.writer, nil)
		repositoryExec(t, db.writer, `CREATE TABLE public.receipt_expiry_progress (
			singleton boolean PRIMARY KEY, cursor_id uuid,
			CONSTRAINT receipt_expiry_progress_singleton_true CHECK (singleton IS TRUE),
			CONSTRAINT receipt_expiry_progress_cursor_null CHECK (cursor_id IS NULL)) USING heap;
			ALTER TABLE public.receipt_expiry_progress ENABLE ROW LEVEL SECURITY`)
		checkProgressPrivate(t, db.reader)
		if repositoryValue[int](t, db.reader, "SELECT count(*) FROM public.receipt_expiry_progress") != 0 {
			t.Fatal("expected empty decoy")
		}
		before := readProgressState(t, db.reader)
		observe := func() *pgx.Conn { return migrationConn(t, dsn) }
		checkProgressFailure(t, dsn, observe, before, progressUp136(t, dsn), 136, "42P07", `relation "receipt_expiry_progress" already exists`)
	})
}
