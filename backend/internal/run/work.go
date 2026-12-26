package run

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// WorkRun is the narrow run projection the work list reads (E40.22 / #6522).
// It carries no workflow spec and no issue body.
type WorkRun struct {
	ID             uuid.UUID
	Repo           string
	TriggerRef     string
	IssueTitle     string
	State          State
	PullRequestURL string
	RunnerKind     string
	AutoDispatch   bool
	AccountID      string
	CreatedAt      time.Time
	// Merged reports merge evidence (audit.MergeEvidenceCategories) on the
	// run's own chain. Never set on a child.
	Merged bool
	// DecomposedFrom and SliceIndex are set on children only.
	DecomposedFrom *uuid.UUID
	SliceIndex     *int
}

// WorkStage is one stage with its last heartbeat. Only ID, RunID, Sequence,
// Type, State and the clocks of Stage are set (CreatedAt is not read).
type WorkStage struct {
	Stage
	// LastReportAt is the database-stamped time of the newest heartbeat on
	// the row, whichever attempt sent it; nil with none or an undecodable one.
	LastReportAt *time.Time
}

// ShippedWork is one merged run.
type ShippedWork struct {
	ID             uuid.UUID
	Repo           string
	TriggerRef     string
	IssueTitle     string
	PullRequestURL string
	CreatedAt      time.Time
	MergedAt       time.Time
}

// WorkRunsFilter bounds ListWorkRuns.
type WorkRunsFilter struct {
	// AccountID keeps that account's runs plus untenanted ones, as
	// ListRunsFilter.AccountID does; "" is no constraint. A malformed id is
	// an error, never "no constraint".
	AccountID string
	// SettledAfter is the oldest settle time a failed run, or a succeeded run
	// with an unmerged pull request, may have.
	SettledAfter time.Time
	// ClosedCategory is the audit category that records a pull request closed
	// without a merge.
	ClosedCategory string
	Limit          int
}

// ShippedWorkFilter bounds ListShippedWork. Limit counts runs.
type ShippedWorkFilter struct {
	AccountID string
	Since     time.Time
	Limit     int
}

// WorkReader is the OPTIONAL batch-read capability behind GET /v0/work. Like
// DispatchLivenessLister it is kept off Repository. Each method is ONE query
// whatever the number of runs. README.md, "Work list reads", is the contract.
type WorkReader interface {
	ListWorkRuns(ctx context.Context, f WorkRunsFilter) ([]WorkRun, error)
	ListWorkChildren(ctx context.Context, accountID string, parentIDs []uuid.UUID) ([]WorkRun, error)
	ListWorkStages(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID][]WorkStage, error)
	ListShippedWork(ctx context.Context, f ShippedWorkFilter) (work []ShippedWork, truncated bool, err error)
}

var _ WorkReader = (*postgresRepo)(nil)

// workAccountArg is accountIDArg that refuses a malformed id instead of
// widening the read to every account.
func workAccountArg(s string) (*uuid.UUID, error) {
	if s == "" {
		return nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("work list: account id %q is not a UUID: %w", s, err)
	}
	return &id, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func workAccountString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// ListWorkRuns returns the unfinished pieces of work, oldest first.
func (r *postgresRepo) ListWorkRuns(ctx context.Context, f WorkRunsFilter) ([]WorkRun, error) {
	account, err := workAccountArg(f.AccountID)
	if err != nil {
		return nil, err
	}
	if f.Limit <= 0 {
		return nil, fmt.Errorf("list work runs: limit must be > 0")
	}
	rows, err := rundb.New(r.pool).ListWorkRuns(ctx, rundb.ListWorkRunsParams{
		MergeCategories: audit.MergeEvidenceCategories(),
		AccountID:       account,
		SettledAfter:    pgtype.Timestamptz{Time: f.SettledAfter, Valid: true},
		ClosedCategory:  f.ClosedCategory,
		Lim:             int32(f.Limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list work runs: %w", err)
	}
	out := make([]WorkRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, WorkRun{
			ID: row.ID, Repo: row.Repo, TriggerRef: derefString(row.TriggerRef), IssueTitle: row.IssueTitle,
			State: State(row.State), PullRequestURL: derefString(row.PullRequestUrl),
			RunnerKind: row.RunnerKind, AutoDispatch: row.AutoDispatch,
			AccountID: workAccountString(row.AccountID), CreatedAt: row.CreatedAt.Time.UTC(), Merged: row.Merged,
		})
	}
	return out, nil
}

// ListWorkChildren returns every decomposition child of parentIDs, oldest
// first. No ids, no query.
func (r *postgresRepo) ListWorkChildren(ctx context.Context, accountID string, parentIDs []uuid.UUID) ([]WorkRun, error) {
	account, err := workAccountArg(accountID)
	if err != nil {
		return nil, err
	}
	if len(parentIDs) == 0 {
		return nil, nil
	}
	rows, err := rundb.New(r.pool).ListWorkChildren(ctx, rundb.ListWorkChildrenParams{ParentIds: parentIDs, AccountID: account})
	if err != nil {
		return nil, fmt.Errorf("list work children: %w", err)
	}
	out := make([]WorkRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, WorkRun{
			ID: row.ID, Repo: row.Repo, TriggerRef: derefString(row.TriggerRef), State: State(row.State),
			RunnerKind: row.RunnerKind, AutoDispatch: row.AutoDispatch,
			AccountID: workAccountString(row.AccountID), CreatedAt: row.CreatedAt.Time.UTC(),
			DecomposedFrom: row.DecomposedFrom, SliceIndex: int32PtrToIntPtr(row.SliceIndex),
		})
	}
	return out, nil
}

// ListWorkStages returns every stage of runIDs keyed by run, in sequence
// order. No ids, no query.
func (r *postgresRepo) ListWorkStages(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID][]WorkStage, error) {
	out := make(map[uuid.UUID][]WorkStage, len(runIDs))
	if len(runIDs) == 0 {
		return out, nil
	}
	rows, err := rundb.New(r.pool).ListWorkStages(ctx, runIDs)
	if err != nil {
		return nil, fmt.Errorf("list work stages: %w", err)
	}
	for _, row := range rows {
		st := WorkStage{Stage: Stage{
			ID: row.ID, RunID: row.RunID, Sequence: int(row.Sequence),
			Type: StageType(row.StageType), State: StageState(row.State),
			StartedAt: timestamptzToPtr(row.StartedAt), EndedAt: timestamptzToPtr(row.EndedAt),
			DispatchedAt: timestamptzToPtr(row.DispatchedAt), UpdatedAt: row.UpdatedAt.Time.UTC(),
			StateEnteredAt: timestamptzToPtr(row.StateEnteredAt),
		}}
		if p := decodeStageProgress(row.Progress); p != nil && !p.ReportedAt.IsZero() {
			t := p.ReportedAt.UTC()
			st.LastReportAt = &t
		}
		out[row.RunID] = append(out[row.RunID], st)
	}
	return out, nil
}

// ListShippedWork returns the runs merged since f.Since. MergedAt is the
// EARLIEST merge time on the run's chain: the forge's own merged_at where a
// row carries one (merge_observation_recorded), else when Fishhawk recorded
// the merge. truncated reports that more than f.Limit runs gained evidence.
func (r *postgresRepo) ListShippedWork(ctx context.Context, f ShippedWorkFilter) ([]ShippedWork, bool, error) {
	account, err := workAccountArg(f.AccountID)
	if err != nil {
		return nil, false, err
	}
	if f.Limit <= 0 {
		return nil, false, fmt.Errorf("list shipped work: limit must be > 0")
	}
	rows, err := rundb.New(r.pool).ListShippedWork(ctx, rundb.ListShippedWorkParams{
		MergeCategories: audit.MergeEvidenceCategories(),
		Since:           pgtype.Timestamptz{Time: f.Since, Valid: true},
		AccountID:       account,
		Lim:             int32(f.Limit) + 1,
	})
	if err != nil {
		return nil, false, fmt.Errorf("list shipped work: %w", err)
	}
	var all []ShippedWork
	for _, row := range rows {
		at := row.Ts.Time.UTC()
		if t, perr := time.Parse(time.RFC3339, row.PayloadMergedAt); perr == nil && !t.IsZero() {
			at = t.UTC()
		}
		if n := len(all); n == 0 || all[n-1].ID != row.ID {
			all = append(all, ShippedWork{
				ID: row.ID, Repo: row.Repo, TriggerRef: derefString(row.TriggerRef), IssueTitle: row.IssueTitle,
				PullRequestURL: derefString(row.PullRequestUrl), CreatedAt: row.CreatedAt.Time.UTC(), MergedAt: at,
			})
		}
		cur := &all[len(all)-1]
		if at.Before(cur.MergedAt) {
			cur.MergedAt = at
		}
		if cur.PullRequestURL == "" {
			cur.PullRequestURL = row.PayloadPrUrl
		}
	}
	truncated := len(all) > f.Limit
	if truncated {
		all = all[:f.Limit]
	}
	out := make([]ShippedWork, 0, len(all))
	for _, w := range all {
		if !w.MergedAt.Before(f.Since) {
			out = append(out, w)
		}
	}
	return out, truncated, nil
}
