package postgres_test

import (
	"context"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// Frozen from backend/internal/run/db/{queries.sql.go,models.go} at
// 490e6ab2 (0132) and 4c7a875e (0135). CreateRun has the same 25 bindings
// in both. RETURNING and GetRun share the same positional projection in
// each revision. Keep these independent of future sqlc regeneration.
type historicalClient string

const (
	historicalInsert = `INSERT INTO runs (
		id, repo, workflow_id, workflow_sha, trigger_source, trigger_ref, state,
		installation_id, installation_ref, idempotency_key, parent_run_id,
		required_checks_snapshot, workflow_spec, retry_attempt, max_retries_snapshot,
		runner_kind, issue_context, decomposed_from, drive, slice_index, upstream_run_id,
		working_dir, requires_charter, document_base_commit, auto_dispatch)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
		$17, $18, $19, $20, $21, $22, $23, $24, $25)
	RETURNING `
	historical0132 historicalClient = `id, repo, workflow_id, workflow_sha, trigger_source,
		trigger_ref, state, created_at, updated_at, installation_id, idempotency_key,
		parent_run_id, pull_request_url, required_checks_snapshot, workflow_spec,
		retry_attempt, max_retries_snapshot, runner_kind, issue_context, decomposed_from,
		cost_usd_total, resolved_model, drive, slice_index, runner_kind_resolved,
		upstream_run_id, account_id, working_dir, predicted_runtime_minutes,
		installation_ref, requires_charter, document_base_commit, auto_dispatch`
	historical0135 = historical0132 + ", repository_id"
)

type historicalRun struct {
	ID                      uuid.UUID
	Repo                    string
	WorkflowID              string
	WorkflowSha             string
	TriggerSource           string
	TriggerRef              *string
	State                   string
	CreatedAt               pgtype.Timestamptz
	UpdatedAt               pgtype.Timestamptz
	InstallationID          *int64
	IdempotencyKey          *string
	ParentRunID             *uuid.UUID
	PullRequestUrl          *string
	RequiredChecksSnapshot  []byte
	WorkflowSpec            []byte
	RetryAttempt            int32
	MaxRetriesSnapshot      int32
	RunnerKind              string
	IssueContext            []byte
	DecomposedFrom          *uuid.UUID
	CostUsdTotal            float64
	ResolvedModel           string
	Drive                   bool
	SliceIndex              *int32
	RunnerKindResolved      bool
	UpstreamRunID           *uuid.UUID
	AccountID               *uuid.UUID
	WorkingDir              string
	PredictedRuntimeMinutes int32
	InstallationRef         *string
	RequiresCharter         *bool
	DocumentBaseCommit      *string
	AutoDispatch            bool
	RepositoryID            *uuid.UUID
}

func (c historicalClient) scan(row pgx.Row) (historicalRun, error) {
	var r historicalRun
	dest := []any{
		&r.ID, &r.Repo, &r.WorkflowID, &r.WorkflowSha, &r.TriggerSource, &r.TriggerRef,
		&r.State, &r.CreatedAt, &r.UpdatedAt, &r.InstallationID, &r.IdempotencyKey,
		&r.ParentRunID, &r.PullRequestUrl, &r.RequiredChecksSnapshot, &r.WorkflowSpec,
		&r.RetryAttempt, &r.MaxRetriesSnapshot, &r.RunnerKind, &r.IssueContext,
		&r.DecomposedFrom, &r.CostUsdTotal, &r.ResolvedModel, &r.Drive, &r.SliceIndex,
		&r.RunnerKindResolved, &r.UpstreamRunID, &r.AccountID, &r.WorkingDir,
		&r.PredictedRuntimeMinutes, &r.InstallationRef, &r.RequiresCharter,
		&r.DocumentBaseCommit, &r.AutoDispatch,
	}
	if c == historical0135 {
		dest = append(dest, &r.RepositoryID)
	}
	err := row.Scan(dest...)
	return r, err
}

func (c historicalClient) createRun(ctx context.Context, db *pgx.Conn, arg historicalRun) (historicalRun, error) {
	return c.scan(db.QueryRow(ctx, historicalInsert+string(c),
		arg.ID, arg.Repo, arg.WorkflowID, arg.WorkflowSha, arg.TriggerSource, arg.TriggerRef,
		arg.State, arg.InstallationID, arg.InstallationRef, arg.IdempotencyKey, arg.ParentRunID,
		arg.RequiredChecksSnapshot, arg.WorkflowSpec, arg.RetryAttempt, arg.MaxRetriesSnapshot,
		arg.RunnerKind, arg.IssueContext, arg.DecomposedFrom, arg.Drive, arg.SliceIndex,
		arg.UpstreamRunID, arg.WorkingDir, arg.RequiresCharter, arg.DocumentBaseCommit, arg.AutoDispatch,
	))
}

func (c historicalClient) getRun(ctx context.Context, db *pgx.Conn, id uuid.UUID) (historicalRun, error) {
	return c.scan(db.QueryRow(ctx, "SELECT "+string(c)+" FROM runs WHERE id = $1", id))
}

func historicalPrefix(t *testing.T, url, target string) {
	t.Helper()
	want := migrationVersion(t, target)
	embedded := postgres.Migrations()
	entries, err := fs.ReadDir(embedded, ".")
	if err != nil {
		t.Fatal(err)
	}
	prefix := fstest.MapFS{}
	for _, entry := range entries {
		name := entry.Name()
		n, ok := migrationNumPrefix(name)
		if !ok || n > uint64(want) {
			continue
		}
		data, err := fs.ReadFile(embedded, name)
		if err != nil {
			t.Fatal(err)
		}
		prefix[name] = &fstest.MapFile{Data: data}
	}
	for _, base := range []string{
		"0132_merge_queue_external_advances", "0133_repository_identity",
		"0134_plan_defects", "0135_child_pr_evidence",
	} {
		if migrationVersion(t, base[:4]) <= want {
			for _, suffix := range []string{".up.sql", ".down.sql"} {
				if prefix[base+suffix] == nil {
					t.Fatalf("prefix %s missing %s%s", target, base, suffix)
				}
			}
		}
	}
	if err := postgres.MigrateUpFS(prefix, url); err != nil {
		t.Fatalf("apply prefix %s: %v", target, err)
	}
}

func historicalSchema(t *testing.T, url string, db *pgx.Conn, want uint) {
	t.Helper()
	version, dirty, err := postgres.MigrateVersion(url)
	if err != nil || version != want || dirty {
		t.Fatalf("migration=%d dirty=%t err=%v, want clean %d", version, dirty, err, want)
	}
	for i, table := range []string{"merge_queue_external_advances", "repositories", "plan_defects", "child_pr_evidence"} {
		exists := repositoryValue[bool](t, db, "SELECT to_regclass($1) IS NOT NULL", "public."+table)
		if exists != (want >= 132+uint(i)) {
			t.Fatalf("migration %d: %s present=%t", version, table, exists)
		}
	}
	column := repositoryValue[string](t, db, `SELECT COALESCE((
		SELECT data_type || '/' || is_nullable FROM information_schema.columns
		WHERE table_schema='public' AND table_name='runs' AND column_name='repository_id'), 'absent')`)
	expected := "absent"
	if want >= 133 {
		expected = "uuid/YES"
	}
	if column != expected {
		t.Fatalf("migration %d: runs.repository_id type/nullability=%s, want %s", version, column, expected)
	}
}

type historicalDB struct {
	url            string
	writer, reader *pgx.Conn
}

func historicalOpen(t *testing.T, timer *pg16Timing, url string, version uint) historicalDB {
	t.Helper()
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatalf("parse historical database config: %s", pg16ErrorCode(err))
	}
	ctx := t.Context()
	db := historicalDB{url, pg16Open(t, ctx, cfg), pg16Open(t, ctx, cfg)}
	timer.version = repositoryValue[int](t, db.writer, "SELECT current_setting('server_version_num')::int")
	t.Logf("route=%s flags=%+v", timer.route, pg16ReadFlags(t, ctx, db.writer))
	historicalSchema(t, url, db.reader, version)
	timer.ready()
	return db
}

func historicalInput(t *testing.T, label, state string) historicalRun {
	key := t.Name() + "-" + label
	return historicalRun{
		ID: uuid.New(), Repo: "FishHawk/MixedCase", IdempotencyKey: &key, State: state,
		WorkflowID: "wf", WorkflowSha: "sha", TriggerSource: "cli", RunnerKind: "local",
	}
}

func historicalCheck(t *testing.T, op string, got historicalRun, err error, want historicalRun) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s %s: %v", op, want.ID, err)
	}
	var key string
	if got.IdempotencyKey != nil {
		key = *got.IdempotencyKey
	}
	if got.ID != want.ID || got.Repo != want.Repo || key == "" || key != *want.IdempotencyKey {
		t.Fatalf("%s id=%s repo=%q key=%q, want %s %q %q", op, got.ID, got.Repo, key, want.ID, want.Repo, *want.IdempotencyKey)
	}
	if got.State != want.State {
		t.Fatalf("%s id=%s repo=%q key=%q state=%q, want %q", op, got.ID, got.Repo, key, got.State, want.State)
	}
	if !reflect.DeepEqual(got.RepositoryID, want.RepositoryID) {
		t.Fatalf("%s id=%s repository_id=%v, want %v", op, got.ID, got.RepositoryID, want.RepositoryID)
	}
}

func (c historicalClient) read(t *testing.T, reader *pgx.Conn, want historicalRun) historicalRun {
	t.Helper()
	got, err := c.getRun(t.Context(), reader, want.ID)
	historicalCheck(t, "GetRun", got, err, want)
	return got
}

func (c historicalClient) roundTrip(t *testing.T, db historicalDB, want historicalRun) historicalRun {
	t.Helper()
	got, err := c.createRun(t.Context(), db.writer, want)
	historicalCheck(t, "CreateRun", got, err, want)
	return c.read(t, db.reader, want)
}

// Leave the original row unbound. A second row distinguishes a correct NULL
// scan from a client that silently discards the last column.
func (db historicalDB) boundRun(t *testing.T) historicalRun {
	t.Helper()
	run := historical0135.roundTrip(t, db, historicalInput(t, "bound", "pending"))
	id := uuid.New()
	repositoryExec(t, db.writer, insertRepository, id, "github", "github.com", "42", run.Repo)
	repositoryExec(t, db.writer, "UPDATE runs SET repository_id=$1 WHERE id=$2", id, run.ID)
	run.RepositoryID = &id
	return historical0135.read(t, db.reader, run)
}

func historicalReadBoth(t *testing.T, reader *pgx.Conn, saved historicalRun) {
	t.Helper()
	historical0135.read(t, reader, saved)
	saved.RepositoryID = nil // 0132 cannot project the binding.
	historical0132.read(t, reader, saved)
}

func (db historicalDB) upgrade(t *testing.T, saved historicalRun) {
	t.Helper()
	bound := db.boundRun(t)
	if err := postgres.MigrateUp(db.url); err != nil {
		t.Fatalf("upgrade to tip: %v", err)
	}
	reader := pg16Open(t, t.Context(), db.reader.Config())
	historicalSchema(t, db.url, reader, highestEmbeddedMigration(t))
	historicalReadBoth(t, reader, saved)
	historicalReadBoth(t, reader, bound)
}

func TestHistoricalClient0132(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	url := startContainer(t)
	historicalPrefix(t, url, "0132")
	db := historicalOpen(t, timer, url, migrationVersion(t, "0132"))
	saved := historical0132.roundTrip(t, db, historicalInput(t, "legacy", "failed"))
	_, err := historical0135.getRun(t.Context(), db.reader, saved.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42703" || !strings.Contains(pgErr.Message, `"repository_id"`) {
		t.Fatalf("0135 GetRun on 0132: got %v, want 42703 naming repository_id", err)
	}

	historicalPrefix(t, url, "0133")
	historicalSchema(t, url, db.reader, migrationVersion(t, "0133"))
	historicalReadBoth(t, db.reader, saved)
	db.upgrade(t, saved)
}

func historicalAtPrefix(t *testing.T, target, state string) {
	t.Helper()
	timer := pg16StartTiming(t)
	defer timer.done()
	url := startContainer(t)
	historicalPrefix(t, url, target)
	db := historicalOpen(t, timer, url, migrationVersion(t, target))
	saved := historical0135.roundTrip(t, db, historicalInput(t, target, state))
	db.upgrade(t, saved)
}

func TestHistoricalClient0133(t *testing.T) { historicalAtPrefix(t, "0133", "pending") }
func TestHistoricalClient0134(t *testing.T) { historicalAtPrefix(t, "0134", "succeeded") }
func TestHistoricalClient0135(t *testing.T) { historicalAtPrefix(t, "0135", "failed") }

func TestHistoricalClientTip(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := historicalOpen(t, timer, pgtest.NewURL(t), highestEmbeddedMigration(t))
	saved := historical0135.roundTrip(t, db, historicalInput(t, "tip", "pending"))
	bound := db.boundRun(t)

	// Exercise the live sqlc client independently, then cross-read both ways.
	ctx := t.Context()
	input := historicalInput(t, "current", "succeeded")
	got, err := rundb.New(db.writer).CreateRun(ctx, rundb.CreateRunParams{
		ID: input.ID, Repo: input.Repo, WorkflowID: input.WorkflowID, WorkflowSha: input.WorkflowSha,
		TriggerSource: input.TriggerSource, State: input.State, IdempotencyKey: input.IdempotencyKey,
		RunnerKind: input.RunnerKind,
	})
	historicalCheck(t, "current CreateRun", historicalCurrent(got), err, input)
	for _, want := range []historicalRun{input, saved, bound} {
		got, err := rundb.New(db.reader).GetRun(ctx, want.ID)
		historicalCheck(t, "current GetRun", historicalCurrent(got), err, want)
		historicalReadBoth(t, db.reader, want)
	}
}

func historicalCurrent(r rundb.Run) historicalRun {
	return historicalRun{ID: r.ID, Repo: r.Repo, IdempotencyKey: r.IdempotencyKey, State: r.State, RepositoryID: r.RepositoryID}
}
