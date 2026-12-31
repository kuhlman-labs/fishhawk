package artifact

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	artifactdb "github.com/kuhlman-labs/fishhawk/backend/internal/artifact/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// postgresRepo is the production Repository implementation, backed
// by sqlc-generated queries and a pgxpool connection.
type postgresRepo struct {
	pool *pgxpool.Pool
}

// NewPostgresRepository wraps a pgxpool.Pool to satisfy Repository.
// Caller retains ownership of the pool.
func NewPostgresRepository(pool *pgxpool.Pool) Repository {
	return &postgresRepo{pool: pool}
}

func (r *postgresRepo) Create(ctx context.Context, p CreateParams) (*Artifact, error) {
	_, pinned := stagepin.Execution(ctx, p.StageID)
	if len(p.RefuseStageStates) == 0 && p.Execution == nil && !pinned {
		return createArtifact(ctx, artifactdb.New(r.pool), p)
	}
	var out *Artifact
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// The stage row is the only explicit lock here. The insert's foreign
		// key re-locks that same row, and no run row is touched, so this
		// transaction cannot close a cycle with the stage -> run order.
		var (
			state     string
			execution int
		)
		if err := tx.QueryRow(ctx, lockStageState, p.StageID).Scan(&state, &execution); err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		if err := stagepin.Check(ctx, p.StageID, execution); err != nil {
			return err
		}
		if p.Execution != nil {
			attempt := int32(*p.Execution) //nolint:gosec // counts reopenings of one stage
			row, err := artifactdb.New(tx).GetPlanOfExecution(ctx, artifactdb.GetPlanOfExecutionParams{
				StageID: p.StageID, ContentHash: p.ContentHash, Execution: &attempt,
			})
			if err == nil {
				return &DuplicateError{Existing: rowToArtifact(row)}
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("find plan of attempt: %w", err)
			}
		}
		if slices.Contains(p.RefuseStageStates, state) {
			return &StageSettledError{State: state}
		}
		var err error
		out, err = createArtifact(ctx, artifactdb.New(tx), p)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// NewestPlanTx returns the id of the stage's newest standard_v1 plan, the one a
// decision is about, or uuid.Nil when there is none. The caller holds the stage
// row lock, so no plan can be stored while it uses the answer.
func NewestPlanTx(ctx context.Context, tx pgx.Tx, stageID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM artifacts
		WHERE stage_id = $1 AND kind = 'plan' AND schema_version = 'standard_v1'
		ORDER BY created_at DESC, id LIMIT 1`, stageID).Scan(&id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("artifact: read newest plan: %w", err)
	}
	return id, nil
}

// lockStageState conflicts with run.LockStageForUpdate and with every state
// change, but not with the KEY SHARE lock a concurrent insert takes through its
// foreign key. It is spelled here because run imports this package.
const lockStageState = `SELECT state, execution FROM stages WHERE id = $1 FOR NO KEY UPDATE`

func createArtifact(ctx context.Context, q *artifactdb.Queries, p CreateParams) (*Artifact, error) {
	var execution *int32
	if p.Execution != nil {
		n := int32(*p.Execution) //nolint:gosec // counts reopenings of one stage
		execution = &n
	}
	row, err := q.CreateArtifact(ctx, artifactdb.CreateArtifactParams{
		ID:            uuid.New(),
		StageID:       p.StageID,
		Kind:          string(p.Kind),
		SchemaVersion: p.SchemaVersion,
		Content:       []byte(p.Content),
		ContentHash:   p.ContentHash,
		Execution:     execution,
	})
	if err != nil {
		return nil, fmt.Errorf("create artifact: %w", err)
	}
	return rowToArtifact(row), nil
}

func (r *postgresRepo) Get(ctx context.Context, id uuid.UUID) (*Artifact, error) {
	q := artifactdb.New(r.pool)
	row, err := q.GetArtifact(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get artifact: %w", err)
	}
	return rowToArtifact(row), nil
}

func (r *postgresRepo) ListForStage(ctx context.Context, stageID uuid.UUID) ([]*Artifact, error) {
	return listForStage(ctx, artifactdb.New(r.pool), stageID)
}

// ListForStageTx returns all stage artifacts in creation order on tx.
// The caller owns postgres.SetTenant before use, commit and rollback.
func ListForStageTx(ctx context.Context, tx pgx.Tx, stageID uuid.UUID) ([]*Artifact, error) {
	if tx == nil {
		return nil, errors.New("list artifacts: a transaction is required")
	}
	return listForStage(ctx, artifactdb.New(tx), stageID)
}

func listForStage(ctx context.Context, q *artifactdb.Queries, stageID uuid.UUID) ([]*Artifact, error) {
	rows, err := q.ListArtifactsForStage(ctx, stageID)
	if err != nil {
		return nil, fmt.Errorf("list artifacts: %w", err)
	}
	out := make([]*Artifact, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToArtifact(row))
	}
	return out, nil
}

func (r *postgresRepo) GetByHash(ctx context.Context, stageID uuid.UUID, contentHash string) (*Artifact, error) {
	q := artifactdb.New(r.pool)
	row, err := q.GetArtifactByHash(ctx, artifactdb.GetArtifactByHashParams{
		StageID:     stageID,
		ContentHash: contentHash,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get artifact by hash: %w", err)
	}
	return rowToArtifact(row), nil
}

func rowToArtifact(r artifactdb.Artifact) *Artifact {
	out := &Artifact{
		ID:            r.ID,
		StageID:       r.StageID,
		Kind:          Kind(r.Kind),
		SchemaVersion: r.SchemaVersion,
		Content:       r.Content,
		ContentHash:   r.ContentHash,
		CreatedAt:     r.CreatedAt.Time,
	}
	if r.Execution != nil {
		n := int(*r.Execution)
		out.Execution = &n
	}
	return out
}

// Compile-time check that postgresRepo implements Repository.
var _ Repository = (*postgresRepo)(nil)
