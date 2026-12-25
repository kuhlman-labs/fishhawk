package postgres_test

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// Recover from a rejected statement, but leave any success visible for
// readback inside the case's rollback-only savepoint.
func opClientProbe(t *testing.T, db *pgx.Conn, query string, arg any) *pgconn.PgError {
	t.Helper()
	repositoryExec(t, db, "SAVEPOINT probe")
	tag, err := db.Exec(t.Context(), query, arg)
	if err == nil {
		repositoryExec(t, db, "RELEASE probe")
		if tag.RowsAffected() != 1 {
			t.Fatalf("%s affected %d rows, want 1", query, tag.RowsAffected())
		}
		return nil
	}
	op137Rollback(t, db, "ROLLBACK TO probe; RELEASE probe")
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		t.Fatal(err)
	}
	t.Logf("first=%s table=%s constraint=%s reason=%s", pg.Code, pg.TableName, pg.ConstraintName, pg.Message)
	return pg
}

func opClientFK(t *testing.T, pg *pgconn.PgError, table, column string) {
	t.Helper()
	name := table + "_" + column + "_fkey"
	if pg == nil || pg.Code != "23503" || pg.SchemaName != "public" || pg.TableName != table || pg.ConstraintName != name {
		t.Errorf("want 23503 on public.%s %s, got %v", table, name, pg)
	}
}

func TestOperatorReceiptReferences(t *testing.T) {
	op137WithRows(t, func(db *pgx.Conn, base op137Row) {
		anchor := func(t *testing.T) string {
			t.Helper()
			return repositoryValue[string](t, db, `SELECT jsonb_build_array(xmin,a)::text FROM public.audit_entries a
				WHERE id=$1 AND sequence=$2 AND run_id=$3 AND stage_id=$4 AND entry_hash<>''`,
				base["audit_entry_id"], base["audit_sequence"], base["target_run_id"], base["target_stage_id"])
		}
		before := anchor(t)
		probe := func(name string, test func(*testing.T, op137Row)) {
			t.Run(name, func(t *testing.T) {
				op137Savepoint(t, db, func() {
					test(t, maps.Clone(base))
					if anchor(t) != before {
						t.Error("audit anchor, hash or xmin changed")
					}
				})
			})
		}

		// F4: SET NULL moves this isolated caller's receipt into local history.
		probe("account", func(t *testing.T, row op137Row) {
			repositoryExec(t, db, op137Insert, row)
			pg := opClientProbe(t, db, "DELETE FROM public.accounts WHERE id=$1", row["caller_account_id"])
			opClientFK(t, pg, "operator_action_receipts", "caller_account_id")
			if !repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM public.accounts WHERE id=$1)", row["caller_account_id"]) {
				local := repositoryValue[bool](t, db, "SELECT caller_account_id IS NULL FROM "+op137Table+" WHERE id=$1", row["id"])
				t.Errorf("account deleted, receipt local=%t", local)
			}
			op137CheckRow(t, db, row)
		})

		// F5: without CASCADE the receipt itself vetoes the delete. Use
		// an independent anchor so neither old audit FK can do so.
		probe("target", func(t *testing.T, row op137Row) {
			const control = "SELECT jsonb_agg(r)::text FROM " + op137Table + " r"
			want := repositoryValue[string](t, db, control)
			free := newChildPRFixture(t, db, nil)
			row["target_run_id"], row["target_stage_id"] = free.run, free.stage
			repositoryExec(t, db, op137Insert, row)
			op137CheckRow(t, db, row)
			pg := opClientProbe(t, db, "DELETE FROM public.runs WHERE id=$1", free.run)
			target := repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM public.runs WHERE id=$1)", free.run)
			receipt := repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM "+op137Table+" WHERE id=$1)", row["id"])
			n := repositoryValue[int](t, db, "SELECT count(*) FROM "+op137Table)
			if pg != nil || target || receipt || n != 1 {
				t.Errorf("cascade: target=%t receipt=%t rows=%d, want only control, err=%v", target, receipt, n, pg)
			} else if repositoryValue[string](t, db, control) != want {
				t.Error("cascade changed the control receipt")
			}
		})
		probe("audited-target", func(t *testing.T, row op137Row) {
			repositoryExec(t, db, op137Insert, row)
			pg := opClientProbe(t, db, "DELETE FROM public.runs WHERE id=$1", row["target_run_id"])
			opClientFK(t, pg, "audit_entries", "run_id")
			if !repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM public.runs WHERE id=$1)", row["target_run_id"]) {
				t.Error("audited target disappeared")
			}
			op137CheckRow(t, db, row)
		})
		probe("receipt", func(t *testing.T, row op137Row) {
			repositoryExec(t, db, op137Insert, row)
			op137CheckRow(t, db, row)
			repositoryExec(t, db, "DELETE FROM "+op137Table+" WHERE id=$1", row["id"])
			if repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM "+op137Table+" WHERE id=$1)", row["id"]) {
				t.Error("deleted receipt still present")
			}
		})

		// F6: the BEFORE trigger still refuses DELETE under CASCADE.
		// Inspect the actual referencing column, parent ID and delete action.
		probe("audit", func(t *testing.T, row op137Row) {
			repositoryExec(t, db, op137Insert, row)
			pg := opClientProbe(t, db, "DELETE FROM public.audit_entries WHERE id=$1", row["audit_entry_id"])
			if pg == nil || pg.Code != "P0001" || pg.Message != "audit_entries is append-only; UPDATE/DELETE is forbidden" {
				t.Errorf("want append-only audit refusal, got %v", pg)
			}
			op137CheckRow(t, db, row)
			got := repositoryValue[string](t, db, `SELECT coalesce(string_agg(
				a.attname||'->'||p.relname||'.'||b.attname||':'||c.confdeltype::text, ',' ORDER BY a.attnum),'')
				FROM pg_constraint c JOIN pg_class p ON p.oid=c.confrelid
				JOIN pg_attribute a ON a.attrelid=c.conrelid AND c.conkey=ARRAY[a.attnum]
				JOIN pg_attribute b ON b.attrelid=p.oid AND c.confkey=ARRAY[b.attnum]
				WHERE c.contype='f' AND c.conrelid='public.operator_action_receipts'::regclass
				AND p.relnamespace='public'::regnamespace`)
			if got != "caller_account_id->accounts.id:r,target_run_id->runs.id:c,audit_entry_id->audit_entries.id:r" {
				t.Errorf("unexpected receipt foreign keys and confdeltype: %s", got)
			}
		})

		// F1–3: removing each FK admits exactly the corresponding orphan.
		for _, column := range []string{"caller_account_id", "target_run_id", "audit_entry_id"} {
			probe("absent-"+column, func(t *testing.T, row op137Row) {
				row[column] = uuid.New()
				pg := opClientProbe(t, db, op137Insert, row)
				opClientFK(t, pg, "operator_action_receipts", column)
				if repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM "+op137Table+" WHERE id=$1)", row["id"]) {
					op137CheckRow(t, db, row)
					t.Errorf("stored orphan %s=%v", column, row[column])
				}
			})
		}

		// F7–8: adding either live FK vetoes deletion of an otherwise
		// free stage or result. The original UUID must remain readable.
		probe("stage", func(t *testing.T, row op137Row) {
			free := newChildPRFixture(t, db, nil)
			row["target_run_id"], row["target_stage_id"] = free.run, free.stage
			repositoryExec(t, db, op137Insert, row)
			pg := opClientProbe(t, db, "DELETE FROM public.stages WHERE id=$1", free.stage)
			if repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM public.stages WHERE id=$1)", free.stage) || pg != nil {
				t.Errorf("stage deletion failed: %v", pg)
			}
			op137CheckRow(t, db, row)
		})
		probe("result", func(t *testing.T, row op137Row) {
			result := uuid.New()
			repositoryExec(t, db, insertRepositoryRun, result)
			row["verb"], row["target_stage_id"], row["result_run_id"] = "recover", nil, result
			repositoryExec(t, db, op137Insert, row)
			pg := opClientProbe(t, db, "DELETE FROM public.runs WHERE id=$1", result)
			if repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM public.runs WHERE id=$1)", result) || pg != nil {
				t.Errorf("result deletion failed: %v", pg)
			}
			op137CheckRow(t, db, row)
		})
	})
}

// writeProgressRuns covers keyed 0132, unkeyed 0135 and both live writes.
// Complete the matrix and retry the 0132 key from a different client.
// F12: suppressing the duplicate key commits the attempted run instead of
// returning the named conflict. Changing only repo must allow that same key.
func opClientWrites(t *testing.T, db historicalDB, phase string) []historicalRun {
	t.Helper()
	saved := writeProgressRuns(t, db.writer, phase)
	unkeyed := historicalInput(t, phase+"-0132", "running")
	unkeyed.IdempotencyKey = nil
	got, err := historical0132.createRun(t.Context(), db.writer, unkeyed)
	checkUnkeyed(t, "0132 CreateRun", got, err, unkeyed)

	duplicate := saved[0]
	duplicate.ID = uuid.New()
	_, err = historical0135.createRun(t.Context(), db.writer, duplicate)
	present := repositoryValue[bool](t, db.reader, "SELECT EXISTS (SELECT FROM public.runs WHERE id=$1)", duplicate.ID)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23505" || pg.TableName != "runs" ||
		pg.ConstraintName != "runs_idempotency_key_repo_idx" || present {
		t.Fatalf("0135 duplicate: want 23505 on runs_idempotency_key_repo_idx, got %v, committed=%t", err, present)
	}
	duplicate.Repo = "FishHawk/Other"
	got, err = historical0135.createRun(t.Context(), db.writer, duplicate)
	historicalCheck(t, "0135 other repo", got, err, duplicate)
	return append(saved, unkeyed, duplicate)
}

// Remove only the just-written run IDs from the new snapshot. Preserve
// exact ordering, values and xmin for every earlier row, including NULLs.
func opClientCheckWrites(t *testing.T, read *pgx.Conn, before opCatState, added []historicalRun) string {
	t.Helper()
	after := opCatSnapshot(t, read)
	ids := make([]uuid.UUID, len(added))
	for i, r := range added {
		ids[i] = r.ID
	}
	if !repositoryValue[bool](t, read, `SELECT $1::jsonb = jsonb_set($2::jsonb, '{0}', (
		SELECT jsonb_agg(pair ORDER BY pos) FROM jsonb_array_elements($2::jsonb->0)
		WITH ORDINALITY AS runs(pair,pos) WHERE (pair->1->>'id')::uuid <> ALL($3::uuid[])))
		AND jsonb_array_length($2::jsonb->0) = jsonb_array_length($1::jsonb->0) + cardinality($3)`,
		before.legacy, after.legacy, ids) {
		t.Fatal("client writes changed prior rows or xmin, or wrote unexpected runs")
	}
	before.legacy = after.legacy
	if after != before {
		t.Fatal("client writes changed catalog, defaults, identities, journal, receipts or cursor xmin")
	}
	return after.legacy
}

func TestOperatorReceiptClients(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	dsn := startContainer(t)
	historicalPrefix(t, dsn, "0136")
	db := historicalOpen(t, timer, dsn, 136)
	checkReceiptVersion(t, dsn, db.reader, 136, false)
	populateProgressHistory(t, db)
	repositoryExec(t, db.writer, "INSERT INTO public.accounts (id,account_key) VALUES ($1,'historical')", uuid.New())
	bound := db.boundRun(t)
	repositoryExec(t, db.writer, insertRepositoryName, "github", "github.com", strings.ToLower(bound.Repo), bound.Repo, bound.RepositoryID)

	// F9–10: identical rewrites still change the run or TRUE/NULL seed xmin.
	const runXmin = "SELECT xmin::text FROM public.runs WHERE id=$1"
	xmin := repositoryValue[string](t, db.reader, runXmin, bound.ID)
	prefix := opCatSnapshot(t, db.reader)
	saved := []historicalRun{bound}
	for _, phase := range []string{"before", "up", "down", "reapply"} {
		// Each client call commits before FK installation or removal.
		version := uint(136)
		switch phase {
		case "up", "reapply":
			historicalPrefix(t, dsn, "0137")
			version = 137
		case "down":
			if err := postgres.MigrateDown(dsn); err != nil {
				t.Fatalf("0137 down: %v", err)
			}
		}

		read := migrationConn(t, dsn)
		checkReceiptVersion(t, dsn, read, version, false)
		before := opCatSnapshot(t, read)
		if got := repositoryValue[string](t, read, runXmin, bound.ID); got != xmin {
			t.Errorf("%s: bound run xmin changed from %s to %s", phase, xmin, got)
		}
		if before.seed != prefix.seed {
			t.Errorf("%s: TRUE/NULL cursor xmin changed from %s to %s", phase, prefix.seed, before.seed)
		}
		if version == 137 {
			opCatPrevious(t, read, prefix)
		} else {
			// Down writes a new journal tuple. Everything else must match
			// the original 0136 prefix plus the verified client writes.
			prefix.journal = before.journal
			if before.oid != 0 || before != prefix {
				t.Fatal("expected populated clean 136 without any 0137 objects or changes to earlier state")
			}
		}

		// F11 and F13: dropping the 0135 binding or changing saved state
		// breaks the keyed projection. The 0132 projection has no binding.
		crossReadProgressRuns(t, read, saved)
		added := opClientWrites(t, db, phase)
		if phase == "up" {
			run := historicalInput(t, "up-bound", "running")
			run.Repo = bound.Repo
			got, err := historical0135.createRun(t.Context(), db.writer, run)
			historicalCheck(t, "0135 before binding", got, err, run)
			run.RepositoryID = bound.RepositoryID
			repositoryExec(t, db.writer, "UPDATE public.runs SET repository_id=$1 WHERE id=$2", run.RepositoryID, run.ID)
			added = append(added, run)
		}
		saved = append(saved, added...)
		crossReadProgressRuns(t, db.reader, saved)
		prefix.legacy = opClientCheckWrites(t, db.reader, before, added)
		t.Logf("%s: clean %d receipt OID=%d run xmin=%s cursor xmin=%s cross-read=%d",
			phase, version, before.oid, xmin, before.seed, len(saved))
	}
}
