package approval

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	approvaldb "github.com/kuhlman-labs/fishhawk/backend/internal/approval/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
)

// postgresRepo is the production Repository implementation.
type postgresRepo struct {
	pool *pgxpool.Pool
}

// NewPostgresRepository wraps a pgxpool.Pool to satisfy Repository.
// Caller retains ownership of the pool.
func NewPostgresRepository(pool *pgxpool.Pool) Repository {
	return &postgresRepo{pool: pool}
}

func (r *postgresRepo) Submit(ctx context.Context, p SubmitParams) (*SubmitResult, error) {
	if !p.Decision.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidDecision, p.Decision)
	}
	if p.Surface == "" {
		p.Surface = SurfaceAPI
	}
	if !p.Surface.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidSurface, p.Surface)
	}
	if p.ApproverSubject == "" {
		return nil, ErrEmptyApprover
	}
	if p.StageID == uuid.Nil {
		return nil, fmt.Errorf("approval: StageID required")
	}

	if p.Observed == nil && p.Admit == nil {
		return submit(ctx, approvaldb.New(r.pool), p)
	}
	if p.Observed == nil {
		return r.submitAdmitted(ctx, p)
	}
	var out *SubmitResult
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// The stage row is the only explicit lock here. The insert's foreign
		// key re-locks that same row, and no run row is touched, so this
		// transaction cannot close a cycle with the stage -> run order.
		var state string
		var dispatchedAt *time.Time
		if err := tx.QueryRow(ctx, lockStage, p.StageID).Scan(&state, &dispatchedAt); err != nil {
			return fmt.Errorf("approval: lock stage: %w", err)
		}
		q := approvaldb.New(tx)
		existing, err := q.GetApprovalByApprover(ctx, approvaldb.GetApprovalByApproverParams{
			StageID: p.StageID, ApproverSubject: p.ApproverSubject,
		})
		if err == nil {
			out = &SubmitResult{Approval: rowToApproval(existing)}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("approval: fetch existing: %w", err)
		}
		if state != p.Observed.State || !sameTime(dispatchedAt, p.Observed.DispatchedAt) {
			return &StageMovedError{State: state}
		}
		planID := p.Observed.PlanArtifactID
		if planID != nil {
			newest, err := artifact.NewestPlanTx(ctx, tx, p.StageID)
			if err != nil {
				return err
			}
			if newest != *planID {
				return &PlanChangedError{Expected: *planID, Newest: newest}
			}
		}
		if out, err = submit(ctx, q, p); err != nil {
			return err
		}
		if out.Inserted && planID != nil && *planID != uuid.Nil {
			out.Approval.PlanArtifactID = planID
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r *postgresRepo) submitAdmitted(ctx context.Context, p SubmitParams) (*SubmitResult, error) {
	var out *SubmitResult
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := approvaldb.New(tx)
		existing, err := q.GetApprovalByApprover(ctx, approvaldb.GetApprovalByApproverParams{
			StageID: p.StageID, ApproverSubject: p.ApproverSubject,
		})
		if err == nil {
			out = &SubmitResult{Approval: rowToApproval(existing)}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("approval: fetch existing: %w", err)
		}
		if err := p.Admit(ctx, tx); err != nil {
			return err
		}
		out, err = submit(ctx, q, p)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// NO KEY: an unbound insert takes KEY SHARE on the stage through its foreign key
// while it holds the approver's unique-index entry. FOR UPDATE would wait for
// that entry with the stage locked, which is a deadlock.
const lockStage = `SELECT state, dispatched_at FROM stages WHERE id = $1 FOR NO KEY UPDATE`

func submit(ctx context.Context, q *approvaldb.Queries, p SubmitParams) (*SubmitResult, error) {
	row, err := q.CreateApproval(ctx, approvaldb.CreateApprovalParams{
		ID:              uuid.New(),
		StageID:         p.StageID,
		ApproverSubject: p.ApproverSubject,
		Decision:        string(p.Decision),
		Comment:         p.Comment,
		Surface:         string(p.Surface),
	})
	if err == nil {
		return &SubmitResult{Approval: rowToApproval(row), Inserted: true}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("approval: insert: %w", err)
	}

	// ON CONFLICT DO NOTHING returned no rows; fetch the existing
	// approval so the caller sees the same shape regardless of
	// whether they're the first or second submitter.
	existing, err := q.GetApprovalByApprover(ctx, approvaldb.GetApprovalByApproverParams{
		StageID:         p.StageID,
		ApproverSubject: p.ApproverSubject,
	})
	if err != nil {
		return nil, fmt.Errorf("approval: fetch existing: %w", err)
	}
	return &SubmitResult{Approval: rowToApproval(existing), Inserted: false}, nil
}

func (r *postgresRepo) ListForStage(ctx context.Context, stageID uuid.UUID) ([]*Approval, error) {
	q := approvaldb.New(r.pool)
	rows, err := q.ListApprovalsForStage(ctx, stageID)
	if err != nil {
		return nil, fmt.Errorf("approval: list: %w", err)
	}
	out := make([]*Approval, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToApproval(row))
	}
	return out, nil
}

func rowToApproval(row approvaldb.Approval) *Approval {
	return &Approval{
		ID:              row.ID,
		StageID:         row.StageID,
		ApproverSubject: row.ApproverSubject,
		Decision:        Decision(row.Decision),
		Comment:         row.Comment,
		Surface:         Surface(row.Surface),
		SubmittedAt:     row.SubmittedAt.Time,
	}
}

// Compile-time check.
var _ Repository = (*postgresRepo)(nil)
