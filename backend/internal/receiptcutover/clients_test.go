package receiptcutover

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// Frozen CreateRun and GetRun projections from postgres/historical_clients_test.go
// (0135, 4c7a875e). Keep the positional contract independent of sqlc.
const oldRunColumns = `id, repo, workflow_id, workflow_sha, trigger_source,
	trigger_ref, state, created_at, updated_at, installation_id, idempotency_key,
	parent_run_id, pull_request_url, required_checks_snapshot, workflow_spec,
	retry_attempt, max_retries_snapshot, runner_kind, issue_context, decomposed_from,
	cost_usd_total, resolved_model, drive, slice_index, runner_kind_resolved,
	upstream_run_id, account_id, working_dir, predicted_runtime_minutes,
	installation_ref, requires_charter, document_base_commit, auto_dispatch, repository_id`

const oldRunInsert = `INSERT INTO runs (
	id, repo, workflow_id, workflow_sha, trigger_source, trigger_ref, state,
	installation_id, installation_ref, idempotency_key, parent_run_id,
	required_checks_snapshot, workflow_spec, retry_attempt, max_retries_snapshot,
	runner_kind, issue_context, decomposed_from, drive, slice_index, upstream_run_id,
	working_dir, requires_charter, document_base_commit, auto_dispatch)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
		$17, $18, $19, $20, $21, $22, $23, $24, $25)
	RETURNING ` + oldRunColumns

type oldRun struct {
	ID                                           uuid.UUID
	Repo, WorkflowID, WorkflowSha, TriggerSource string
	TriggerRef                                   *string
	State                                        string
	CreatedAt, UpdatedAt                         pgtype.Timestamptz
	InstallationID                               *int64
	IdempotencyKey                               *string
	ParentRunID                                  *uuid.UUID
	PullRequestUrl                               *string
	RequiredChecksSnapshot, WorkflowSpec         []byte
	RetryAttempt, MaxRetriesSnapshot             int32
	RunnerKind                                   string
	IssueContext                                 []byte
	DecomposedFrom                               *uuid.UUID
	CostUsdTotal                                 float64
	ResolvedModel                                string
	Drive                                        bool
	SliceIndex                                   *int32
	RunnerKindResolved                           bool
	UpstreamRunID, AccountID                     *uuid.UUID
	WorkingDir                                   string
	PredictedRuntimeMinutes                      int32
	InstallationRef                              *string
	RequiresCharter                              *bool
	DocumentBaseCommit                           *string
	AutoDispatch                                 bool
	RepositoryID                                 *uuid.UUID
}

func queryOldRun(t *testing.T, conn *pgx.Conn, sql string, args ...any) oldRun {
	t.Helper()
	rows, err := conn.Query(t.Context(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[oldRun])
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func createOldRun(t *testing.T, conn *pgx.Conn, state string) oldRun {
	t.Helper()
	id, key := uuid.New(), uuid.NewString()
	start := time.Now()
	r := queryOldRun(t, conn, oldRunInsert, id, "FishHawk/MixedCase", "wf", "sha", "cli", nil, state,
		nil, nil, key, nil, nil, nil, 0, 0, "local", nil, nil, false, nil, nil, "", nil, nil, false)
	t.Logf("writer-ready=%s", time.Since(start))
	if r.ID != id || r.State != state || r.IdempotencyKey == nil || *r.IdempotencyKey != key {
		t.Fatalf("0135 CreateRun lost id, state or key for %s", id)
	}
	return r
}

// Hold both sessions across migrations. Compare complete returned rows, not
// just the values supplied to CreateRun.
func crossReadRun(t *testing.T, db *fixture, want oldRun) {
	t.Helper()
	old := queryOldRun(t, db.writer, "SELECT "+oldRunColumns+" FROM runs WHERE id=$1", want.ID)
	current, err := rundb.New(db.reader).GetRun(t.Context(), want.ID)
	if err != nil || !reflect.DeepEqual(old, want) || !reflect.DeepEqual(oldRun(current), want) {
		t.Fatalf("0135 and current GetRun must preserve run %s in state %s: %v", want.ID, want.State, err)
	}
}
