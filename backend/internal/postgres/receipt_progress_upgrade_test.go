package postgres_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// historicalCheck requires a nonempty key. A NULL key must survive both
// RETURNING and each independent GetRun, even with other NULLs in this repo.
func checkUnkeyed(t *testing.T, op string, got historicalRun, err error, want historicalRun) {
	t.Helper()
	if err != nil || got.ID != want.ID || got.Repo != want.Repo || got.State != want.State ||
		got.IdempotencyKey != nil || got.RepositoryID != nil {
		t.Fatalf("%s id=%s repo=%q state=%q key=%v repository_id=%v err=%v, want %s %q %q NULL NULL",
			op, got.ID, got.Repo, got.State, got.IdempotencyKey, got.RepositoryID, err, want.ID, want.Repo, want.State)
	}
}

func crossReadProgressRuns(t *testing.T, read *pgx.Conn, saved []historicalRun) {
	t.Helper()
	ctx := t.Context()
	current := rundb.New(read)
	for _, want := range saved {
		row, err := current.GetRun(ctx, want.ID)
		projected := historicalCurrent(row)
		if want.IdempotencyKey == nil {
			checkUnkeyed(t, "current GetRun", projected, err, want)
			for _, client := range []historicalClient{historical0132, historical0135} {
				got, err := client.getRun(ctx, read, want.ID)
				checkUnkeyed(t, "legacy GetRun", got, err, want)
			}
			continue
		}
		historicalCheck(t, "current GetRun", projected, err, want)
		historicalReadBoth(t, read, want)
		found, err := current.GetRunByIdempotencyKey(ctx, rundb.GetRunByIdempotencyKeyParams{
			Repo: want.Repo, IdempotencyKey: want.IdempotencyKey,
		})
		historicalCheck(t, "current key lookup", historicalCurrent(found), err, want)
	}
}

func progressRunParams(input historicalRun) rundb.CreateRunParams {
	return rundb.CreateRunParams{
		ID: input.ID, Repo: input.Repo, WorkflowID: input.WorkflowID, WorkflowSha: input.WorkflowSha,
		TriggerSource: input.TriggerSource, State: input.State, IdempotencyKey: input.IdempotencyKey,
		RunnerKind: input.RunnerKind,
	}
}

func writeProgressRuns(t *testing.T, writer *pgx.Conn, phase string) []historicalRun {
	t.Helper()
	ctx := t.Context()
	legacy := historicalInput(t, phase+"-legacy", "failed")
	got, err := historical0132.createRun(ctx, writer, legacy)
	historicalCheck(t, "0132 CreateRun", got, err, legacy)
	unkeyed := historicalInput(t, phase+"-unkeyed", "running")
	unkeyed.IdempotencyKey = nil
	got, err = historical0135.createRun(ctx, writer, unkeyed)
	checkUnkeyed(t, "0135 CreateRun", got, err, unkeyed)

	current := rundb.New(writer)
	conflict := progressRunParams(legacy)
	conflict.ID = uuid.New()
	_, err = current.CreateRun(ctx, conflict)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23505" || pg.ConstraintName != "runs_idempotency_key_repo_idx" {
		t.Fatalf("duplicate legacy key: want 23505 on runs_idempotency_key_repo_idx, got %v", err)
	}
	keyed := historicalInput(t, phase+"-current", "succeeded")
	row, err := current.CreateRun(ctx, progressRunParams(keyed))
	historicalCheck(t, "current CreateRun", historicalCurrent(row), err, keyed)
	other := historicalInput(t, phase+"-other", "pending")
	other.IdempotencyKey = nil
	row, err = current.CreateRun(ctx, progressRunParams(other))
	checkUnkeyed(t, "current CreateRun", historicalCurrent(row), err, other)
	return []historicalRun{legacy, unkeyed, keyed, other}
}

func populateProgressHistory(t *testing.T, db historicalDB) {
	t.Helper()
	f := newChildPRFixture(t, db.writer, nil)
	repositoryExec(t, db.writer, insertPlanDefectToken, f.run, []string{"write:plan-defects"}, f.stage, "attempt", strings.Repeat("a", 40))
	report := appendMigrationAudit(t, db.writer, f.run, f.stage, "plan_defect", `{"report":{"assumption":"fixture"}}`)
	repositoryExec(t, db.writer, insertPlanDefectIndex, report.Sequence, report.EntryHash, nil, f.run, f.stage)
	upload := f.source(t, db.writer, "trace_uploaded")
	if _, err := auditdb.New(db.writer).InsertChildPREvidence(t.Context(), childPRParams(upload, "upload", "A", nil)); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptProgressWriters(t *testing.T) {
	for _, name := range []string{"spanning", "locked-progress", "reverse", "reapply"} {
		t.Run(name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			url := startContainer(t)
			historicalPrefix(t, url, "0135")
			observer := migrationConn(t, url)
			var sessions []*pgx.Conn
			t.Cleanup(func() { pg16WaitForExit(t, observer, sessions) })
			db := historicalOpen(t, timer, url, 135)
			sessions = append(sessions, db.writer, db.reader)
			checkReceiptVersion(t, url, db.reader, 135, false)
			populateProgressHistory(t, db)
			saved := append([]historicalRun{db.boundRun(t)}, writeProgressRuns(t, db.writer, "before")...)
			crossReadProgressRuns(t, db.reader, saved)

			// Calls are synchronous. SQL lock timeouts bound conflicts while
			// the other session holds its transaction until return. historicalOpen
			// closes both connections (including any open transaction) on Fatal.
			if name == "spanning" {
				repositoryExec(t, db.writer, "BEGIN")
				pending := historicalInput(t, "spanning", "pending")
				got, err := historical0132.createRun(t.Context(), db.writer, pending)
				historicalCheck(t, "uncommitted CreateRun", got, err, pending)
				saved = append(saved, pending)
				t.Logf("legacy insert PID=%d", db.writer.PgConn().PID())
			}
			// Include the writer's uncommitted tuple and xmin in the expected
			// snapshot. Compare on a new connection only after COMMIT.
			before := receiptLegacyRows(t, db.writer)
			if err := progressUp136(t, url); err != nil {
				t.Fatalf("0136 up with legacy writers: %v", err)
			}
			if name == "spanning" {
				checkReceiptVersion(t, url, db.reader, 136, false)
				repositoryExec(t, db.writer, "COMMIT")
			}
			exercise := func(phase string, version uint, locked bool) {
				t.Helper()
				read := migrationConn(t, url)
				sessions = append(sessions, read)
				checkReceiptVersion(t, url, read, version, false)
				if !repositoryValue[bool](t, read, "SELECT $1::jsonb = $2::jsonb", receiptLegacyRows(t, read), before) {
					t.Fatal("migration changed existing runs, timestamps, evidence or xmin")
				}
				crossReadProgressRuns(t, read, saved)
				var xmin string
				if version == 136 {
					xmin = receiptSeed(t, read)
				} else if repositoryValue[bool](t, read, "SELECT to_regclass('public.receipt_expiry_progress') IS NOT NULL") {
					t.Fatal("progress survived reversal")
				}
				if locked {
					repositoryExec(t, db.writer, fmt.Sprintf("SET lock_timeout=%d", timescale.D(2*time.Second).Milliseconds()))
					repositoryExec(t, db.reader, "BEGIN; LOCK TABLE public.receipt_expiry_progress IN ACCESS EXCLUSIVE MODE")
					t.Logf("progress locked PID=%d writer=%d", db.reader.PgConn().PID(), db.writer.PgConn().PID())
				}
				saved = append(saved, writeProgressRuns(t, db.writer, phase)...)
				if locked {
					repositoryExec(t, db.reader, "ROLLBACK")
				}
				after := migrationConn(t, url)
				sessions = append(sessions, after)
				crossReadProgressRuns(t, after, saved)
				if version == 136 {
					if got := receiptSeed(t, after); got != xmin {
						t.Fatalf("writers changed TRUE/NULL seed xmin from %s to %s", xmin, got)
					}
				}
				// Allow new runs while preserving every prior (xmin, row)
				// pair, including the audit chain and both evidence indexes.
				next := receiptLegacyRows(t, after)
				if !repositoryValue[bool](t, after, "SELECT $1::jsonb @> $2::jsonb", next, before) {
					t.Fatal("writers changed earlier rows or xmin")
				}
				before = next
			}
			exercise("up", 136, name == "locked-progress")
			if name == "reverse" || name == "reapply" {
				downThrough(t, url, "0137")
				if err := postgres.MigrateDown(url); err != nil {
					t.Fatal(err)
				}
				exercise("down", 135, false)
			}
			if name == "reapply" {
				historicalPrefix(t, url, "0136")
				exercise("again", 136, false)
			}
		})
	}
}
