package postgres_test

import (
	"errors"
	"io/fs"
	"maps"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const (
	op137Up            = "0137_operator_action_receipts.up.sql"
	op137Down          = "0137_operator_action_receipts.down.sql"
	op137Barrier       = "operator_action_receipts_inert"
	op137Table         = "public.operator_action_receipts"
	op137RemoveBarrier = "ALTER TABLE " + op137Table + " DROP CONSTRAINT " + op137Barrier
)

// Make a fresh source per invocation, before launching a competing migrator.
func op137Pairs(t *testing.T) fstest.MapFS {
	t.Helper()
	pairs := fstest.MapFS{}
	for _, name := range []string{"0136_receipt_expiry_progress.up.sql", "0136_receipt_expiry_progress.down.sql", op137Up, op137Down} {
		data, err := fs.ReadFile(postgres.Migrations(), name)
		if err != nil {
			t.Fatal(err)
		}
		pairs[name] = &fstest.MapFile{Data: data}
	}
	return pairs
}

func op137Variant(t *testing.T, name, old, replacement string) fstest.MapFS {
	t.Helper()
	return migrationVariant(t, op137Pairs(t), name, old, replacement)
}

func migrationVariant(t *testing.T, pairs fstest.MapFS, name, old, replacement string) fstest.MapFS {
	t.Helper()
	file := pairs[name]
	if file == nil || old == "" || old == replacement || strings.Count(string(file.Data), old) != 1 {
		t.Fatalf("%s: expected exactly one distinct migration edit", name)
	}
	file.Data = []byte(strings.Replace(string(file.Data), old, replacement, 1))
	return pairs
}

// Use the real journal and the driver's single-message transaction for each
// file. The caller verifies the clean starting version before entry.
func op137Step(dsn string, pairs fstest.MapFS, up bool) error {
	if up {
		return postgres.MigrateUpFS(pairs, dsn)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return errors.New("invalid fixture URL")
	}
	u.Scheme = "pgx5"
	src, err := iofs.New(pairs, ".")
	if err != nil {
		return err
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, u.String())
	if err != nil {
		return errors.Join(err, src.Close())
	}
	err = m.Steps(-1)
	sourceErr, dbErr := m.Close()
	return errors.Join(err, sourceErr, dbErr)
}

// Clone with maps.Clone before changing a single field. Untyped nil is an
// explicit SQL NULL. The same parameters drive insertion and full readback.
type op137Row = pgx.StrictNamedArgs

const op137Values = `(@id, @decided_at, @caller_account_id, @idempotency_key, @target_run_id,
	@verb, @actor_kind, @actor_subject, @head_at_decision, @fingerprint_version, @payload_fingerprint,
	@audit_entry_id, @audit_sequence, @target_stage_id, @result_run_id, @disposition, @result_state,
	@refusal_code, @dispatch_attempt_id, @outcome, @unknown_effect, @unknown_since)`

const op137Insert = "INSERT INTO " + op137Table + " VALUES " + op137Values

// The account has no other dependencies. The accountless target owns the
// stage and audit anchor. Seed them before opening the rollback-only fixture.
func op137Valid(t *testing.T, db *pgx.Conn) op137Row {
	t.Helper()
	account := uuid.New()
	repositoryExec(t, db, "INSERT INTO public.accounts(id,account_key) VALUES ($1,$2)", account, account.String())
	f := newChildPRFixture(t, db, nil)
	entry := appendMigrationAudit(t, db, f.run, f.stage, "stage_started", "{}")
	return op137Row{
		"id": uuid.New(), "decided_at": time.Now().UTC().Truncate(time.Microsecond),
		"caller_account_id": account, "idempotency_key": uuid.NewString(), "target_run_id": f.run,
		"verb": "retry", "actor_kind": "agent", "actor_subject": "operator", "head_at_decision": strings.Repeat("a", 40),
		"fingerprint_version": 1, "payload_fingerprint": childPRDigest("decision"),
		"audit_entry_id": entry.ID, "audit_sequence": entry.Sequence, "target_stage_id": f.stage,
		"result_run_id": nil, "disposition": "accepted", "result_state": "pending", "refusal_code": nil,
		"dispatch_attempt_id": nil, "outcome": "none", "unknown_effect": nil, "unknown_since": nil,
	}
}

func op137CheckRow(t *testing.T, db *pgx.Conn, row op137Row) {
	t.Helper()
	if got := repositoryValue[int](t, db, "SELECT count(*) FROM "+op137Table+
		" r WHERE r IS NOT DISTINCT FROM ROW"+op137Values+"::"+op137Table, row); got != 1 {
		t.Fatalf("exact %v/%v receipt count=%d, want 1", row["verb"], row["disposition"], got)
	}
}

// Never commit a receipt, even on an unexpectedly successful denial probe
// or Fatal in a subtest. Close the session on any rollback failure.
func op137Rollback(t *testing.T, db *pgx.Conn, sql string) {
	t.Helper()
	ctx, cancel := pg16Context()
	defer cancel()
	if _, err := db.Exec(ctx, sql); err != nil {
		t.Errorf("%s failed: %v", sql, err)
		if err := db.Close(ctx); err != nil {
			t.Errorf("close after rollback failure: %v", err)
		}
	}
}

func op137Savepoint(t *testing.T, db *pgx.Conn, run func()) {
	t.Helper()
	repositoryExec(t, db, "SAVEPOINT receipt_case")
	defer op137Rollback(t, db, "ROLLBACK TO receipt_case; RELEASE receipt_case")
	run()
}

func op137Deny(t *testing.T, db *pgx.Conn, row op137Row) {
	t.Helper()
	repositoryExec(t, db, "BEGIN")
	defer op137Rollback(t, db, "ROLLBACK")
	var id uuid.UUID
	err := db.QueryRow(t.Context(), op137Insert+" RETURNING id", row).Scan(&id)
	if err == nil {
		op137CheckRow(t, db, row)
		t.Errorf("barrier admitted receipt %s before rollback", id)
		return
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23514" || pg.TableName != "operator_action_receipts" || pg.ConstraintName != op137Barrier {
		t.Errorf("want 23514 on %s, got %v", op137Barrier, err)
		return
	}
	t.Logf("first=%s constraint=%s", pg.Code, pg.ConstraintName)
}

func op137CheckInert(t *testing.T, read *pgx.Conn) {
	t.Helper()
	if !repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM pg_constraint
		WHERE conrelid='public.operator_action_receipts'::regclass AND contype='c'
		AND conname='operator_action_receipts_inert' AND conislocal AND convalidated
		AND pg_get_expr(conbin,conrelid)='false')`) {
		t.Fatal("missing validated local false barrier")
	}
	if n := repositoryValue[int](t, read, "SELECT count(*) FROM "+op137Table); n != 0 {
		t.Fatalf("found %d durable receipts", n)
	}
	t.Log("validated false barrier, zero durable receipts")
}

func op137Clone(t *testing.T, timer *pg16Timing) historicalDB {
	t.Helper()
	dsn := pgtest.NewURL(t)
	downThrough(t, dsn, "0138")
	db := historicalOpen(t, timer, dsn, 137)
	checkReceiptVersion(t, dsn, db.reader, 137, false)
	if !repositoryValue[bool](t, db.writer, `SELECT relowner=current_user::regrole AND (rolsuper OR rolbypassrls)
		FROM pg_class JOIN pg_roles ON pg_roles.oid=relowner WHERE pg_class.oid='public.operator_action_receipts'::regclass`) {
		t.Fatal("receipt probe requires a bypass-capable migration owner")
	}
	op137CheckInert(t, db.reader)
	return db
}

// A1: replacing false with true in this transaction returns the referenced
// decision. The independent session must still see no durable rows.
func TestOperatorReceiptBarrier(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := op137Clone(t, timer)
	row := op137Valid(t, db.writer)
	op137Deny(t, db.writer, row)
	op137CheckInert(t, migrationConn(t, db.url))
}

// Each case can use op137Savepoint to recover even from a failed statement.
// A separate valid control stays visible until the unconditional outer abort.
func op137WithRows(t *testing.T, run func(*pgx.Conn, op137Row)) {
	t.Helper()
	timer := pg16StartTiming(t)
	defer timer.done()
	db := op137Clone(t, timer)
	row := op137Valid(t, db.writer)
	control := op137Valid(t, db.writer)
	before, seed := receiptLegacyRows(t, db.reader), receiptSeed(t, db.reader)
	defer func() {
		read := migrationConn(t, db.url)
		op137CheckInert(t, read)
		if receiptLegacyRows(t, read) != before || receiptSeed(t, read) != seed {
			t.Error("row probe changed legacy data or progress xmin")
		}
		op137Deny(t, read, row)
		op137CheckInert(t, migrationConn(t, db.url))
	}()
	repositoryExec(t, db.writer, "BEGIN")
	defer op137Rollback(t, db.writer, "ROLLBACK")
	repositoryExec(t, db.writer, op137RemoveBarrier)
	repositoryExec(t, db.writer, op137Insert, control)
	op137CheckRow(t, db.writer, control)
	run(db.writer, row)
	op137CheckRow(t, db.writer, control)
}

// Extend the 0136 witness with default privileges and the relation and
// column edges on the receipt and its parents, including FK attachments.
type op137SmokeState struct {
	reversalState
	defaults, dependencies string
}

func op137SmokeSnapshot(t *testing.T, read *pgx.Conn) op137SmokeState {
	t.Helper()
	return op137SmokeState{
		reversalState: reversalSnapshot(t, read),
		defaults: repositoryValue[string](t, read, `SELECT coalesce(jsonb_agg(d ORDER BY oid)::text,'[]')
			FROM pg_default_acl d`),
		dependencies: repositoryValue[string](t, read, `SELECT jsonb_agg(d ORDER BY refobjid,refobjsubid,
			classid,objid,objsubid,deptype)::text FROM pg_depend d WHERE refclassid='pg_class'::regclass
			AND refobjid IN ('public.accounts'::regclass,'public.runs'::regclass,'public.audit_entries'::regclass,
				to_regclass('public.operator_action_receipts'))`),
	}
}

func TestOperatorReceiptSmoke(t *testing.T) {
	t.Run("rows", func(t *testing.T) {
		op137WithRows(t, func(db *pgx.Conn, base op137Row) {
			for _, tc := range []struct {
				verb, disposition string
				state, refusal    any
			}{
				{"recover", "accepted", "pending", nil},
				{"recover", "refused", nil, "recovery_not_eligible"},
				{"retry", "accepted", "pending", nil},
				{"retry", "refused", nil, "retry_not_applicable"},
				{"retry", "refused", nil, "delegation_condition_unmet"},
				{"dispatch", "accepted", "dispatched", nil},
				{"dispatch", "queued", "queued", nil},
				{"dispatch", "refused", nil, "dispatch_not_admissible"},
				{"dispatch", "refused", nil, "slot_waiter_expired"},
			} {
				name := tc.verb + "/" + tc.disposition
				if code, ok := tc.refusal.(string); ok {
					name += "/" + code
				}
				t.Run(name, func(t *testing.T) {
					op137Savepoint(t, db, func() {
						r := maps.Clone(base)
						r["verb"], r["disposition"], r["result_state"], r["refusal_code"] = tc.verb, tc.disposition, tc.state, tc.refusal
						switch tc.verb {
						case "recover":
							r["target_stage_id"] = nil
							if tc.disposition == "accepted" {
								r["result_run_id"] = uuid.New()
							}
						case "dispatch":
							if tc.refusal != "dispatch_not_admissible" {
								r["dispatch_attempt_id"] = uuid.New()
							}
							if tc.disposition == "accepted" {
								r["outcome"], r["unknown_effect"], r["unknown_since"] = "unknown", "runner_spawn", r["decided_at"]
							}
						}
						repositoryExec(t, db, op137Insert, r)
						op137CheckRow(t, db, r)
					})
				})
			}
		})
	})
	t.Run("direct-down", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		db := op137Clone(t, timer)
		populateProgressHistory(t, db)
		before, journal := op137SmokeSnapshot(t, db.reader), receiptJournalIdentity(t, db.reader)
		_, err := db.writer.Exec(t.Context(), string(op137Pairs(t)[op137Down].Data))
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != "0137 down: expected exactly one dirty 136 migration marker" ||
			pg.Detail != "Stop and check the actual schema and migration journal separately." {
			t.Errorf("want marker refusal with recovery advice, got %v", err)
		} else {
			t.Logf("first=%s %s %s", pg.Code, pg.Message, pg.Detail)
		}
		read := migrationConn(t, db.url)
		if receiptJournalIdentity(t, read) != journal || op137SmokeSnapshot(t, read) != before {
			t.Error("direct down changed journal, catalog, rows or cursor")
		}
		checkReceiptVersion(t, db.url, read, 137, false)
		op137CheckInert(t, read)
	})
	// A2: suppressing the final fault installs the table at clean 137.
	t.Run("abort", func(t *testing.T) {
		timer := pg16StartTiming(t)
		defer timer.done()
		dsn := pgtest.NewURL(t)
		downThrough(t, dsn, "0137")
		db := historicalOpen(t, timer, dsn, 136)
		checkReceiptVersion(t, dsn, db.reader, 136, false)
		populateProgressHistory(t, db)
		before := op137SmokeSnapshot(t, db.reader)
		receiptSeed(t, db.reader)
		const end = "END\n$$;\n"
		pairs := op137Variant(t, op137Up, end, end+"SELECT 1/0;\n")
		err := op137Step(dsn, pairs, true)
		read := migrationConn(t, dsn)
		present := repositoryValue[bool](t, read, "SELECT to_regclass('public.operator_action_receipts') IS NOT NULL")
		t.Logf("journal=%s heap=%t", receiptJournal(t, read), present)
		checkReversalError(t, err, "22012", "division by zero")
		after := op137SmokeSnapshot(t, read)
		if present || after != before {
			t.Error("aborted up changed committed schema, dependencies, defaults, cursor or data")
		}
		checkReceiptVersion(t, dsn, read, 137, true)
		journal := receiptJournalIdentity(t, read)
		for i, retry := range []func(string) error{postgres.MigrateUp, postgres.MigrateDown} {
			err := retry(dsn)
			var dirty migrate.ErrDirty
			if !errors.As(err, &dirty) || dirty.Version != 137 {
				t.Errorf("retry %d: want ErrDirty at 137, got %s", i, pg16ErrorCode(err))
			}
			again := migrationConn(t, dsn)
			checkReceiptVersion(t, dsn, again, 137, true)
			if receiptJournalIdentity(t, again) != journal || op137SmokeSnapshot(t, again) != before {
				t.Fatalf("retry %d changed committed state or dirty journal", i)
			}
			t.Logf("retry %d: dirty %d, unchanged journal xmin and prior state", i, dirty.Version)
		}
	})
}
