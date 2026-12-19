package mcptoken

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	tokendb "github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// postgresRepo is the production Repository implementation.
type postgresRepo struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// NewPostgresRepository wraps a pgxpool.Pool to satisfy Repository.
// Caller retains ownership of pool.
func NewPostgresRepository(pool *pgxpool.Pool) Repository {
	return &postgresRepo{
		pool: pool,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

func (r *postgresRepo) Issue(ctx context.Context, p IssueParams) (*Token, error) {
	if p.RunID == uuid.Nil {
		return nil, errors.New("mcptoken: run_id required")
	}
	// Snapshot both caller-owned values before validation or a lock wait.
	scopes := slices.Clone(p.Scopes)
	if len(scopes) == 0 {
		scopes = []string{"mcp:read"}
	}
	if slices.Contains(scopes, "write:plan-defects") != (p.Binding != nil) {
		return nil, ErrAttemptMismatch
	}
	var binding Binding
	if p.Binding != nil {
		binding = *p.Binding
		if !binding.Valid() {
			return nil, ErrAttemptMismatch
		}
	}
	ttl := p.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	plaintext, err := generatePlaintext()
	if err != nil {
		return nil, err
	}
	hash, err := HashPlaintext(plaintext)
	if err != nil {
		return nil, err
	}

	params := tokendb.CreateMCPTokenParams{
		ID:        uuid.New(),
		RunID:     p.RunID,
		TokenHash: hash,
		ExpiresAt: pgtype.Timestamptz{Time: r.now().Add(ttl), Valid: true},
		Scopes:    scopes,
	}
	var row tokendb.McpToken
	if p.Binding == nil {
		row, err = tokendb.New(r.pool).CreateMCPToken(ctx, params)
	} else {
		err = postgres.WithTenant(ctx, r.pool, p.AccountID, func(tx pgx.Tx) error {
			q := tokendb.New(tx)
			locked, err := lockBinding(ctx, q, rundb.New(tx), p.RunID, p.AccountID, binding)
			if err != nil {
				return err
			}
			params.StageID = &locked.StageID
			params.StageAttempt = &locked.StageAttempt
			params.BaseSha = &locked.BaseSHA
			row, err = q.CreateMCPToken(ctx, params)
			return err
		})
	}
	if err != nil {
		return nil, fmt.Errorf("mcptoken: create: %w", err)
	}
	tok := rowToToken(row)
	tok.PlainText = plaintext
	return tok, nil
}

// Lock in transition order. The run's FOR UPDATE blocks further stage FK
// inserts. A fresh statement must still account for inserts that committed
// while we waited, even if the first executing stage hasn't changed.
func lockBinding(ctx context.Context, q *tokendb.Queries, runs *rundb.Queries, runID uuid.UUID, account string, b Binding) (Binding, error) {
	if err := q.SetPlanDefectLockTimeout(ctx); err != nil {
		return Binding{}, err
	}
	stages, err := q.LockPlanDefectStages(ctx, runID)
	if err != nil {
		return Binding{}, err
	}
	rn, err := runs.LockRunForUpdate(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Binding{}, ErrAttemptMismatch
	}
	if err != nil {
		return Binding{}, err
	}
	owner, err := runs.GetRunAccountID(ctx, runID)
	if err != nil {
		return Binding{}, err
	}
	var actual string
	if owner != nil {
		actual = owner.String()
	}
	if actual != account || rn.State != string(run.StateRunning) {
		return Binding{}, ErrAttemptMismatch
	}
	fresh, err := runs.ListStagesForRun(ctx, runID)
	if err != nil {
		return Binding{}, err
	}
	lockedIDs := make([]uuid.UUID, len(stages))
	for i := range stages {
		lockedIDs[i] = stages[i].ID
	}
	freshIDs := make([]uuid.UUID, len(fresh))
	for i := range fresh {
		freshIDs[i] = fresh[i].ID
	}
	if !run.SamePlanDefectStageIDs(lockedIDs, freshIDs) {
		return Binding{}, ErrAttemptMismatch
	}
	for _, s := range stages {
		if s.State != string(run.StageStateRunning) && s.State != string(run.StageStateDispatched) {
			continue
		}
		// The query selects only this run. A NULL pgx timestamptz
		// also has zero Time and cannot supply a dispatch.
		if s.ID != b.StageID || s.StageType != string(run.StageTypeImplement) || s.DispatchedAt.Time.IsZero() {
			return Binding{}, ErrAttemptMismatch
		}
		attempt := run.StageAttemptToken(&s.DispatchedAt.Time)
		if !b.MatchesAttempt(attempt) {
			return Binding{}, ErrAttemptMismatch
		}
		return Binding{StageID: s.ID, StageAttempt: attempt, BaseSHA: b.BaseSHA}, nil
	}
	return Binding{}, ErrAttemptMismatch
}

func (r *postgresRepo) Authenticate(ctx context.Context, plaintext string) (*Token, error) {
	hash, err := HashPlaintext(plaintext)
	if err != nil {
		return nil, err
	}
	q := tokendb.New(r.pool)
	row, err := q.GetMCPTokenByHash(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("mcptoken: lookup: %w", err)
	}
	tok := rowToToken(row)
	// TTL check is row-level. Returning ErrExpired (vs ErrNotFound)
	// lets the middleware log the cause without leaking the
	// distinction to clients (both surface as 401).
	if tok.IsExpired(r.now()) {
		return nil, ErrExpired
	}
	// Best-effort touch of last_used_at; a failure here doesn't
	// invalidate the auth decision.
	_ = q.TouchMCPTokenLastUsed(ctx, tokendb.TouchMCPTokenLastUsedParams{
		ID:         row.ID,
		LastUsedAt: pgtype.Timestamptz{Time: r.now(), Valid: true},
	})
	return tok, nil
}

func (r *postgresRepo) Revoke(ctx context.Context, id uuid.UUID) (*Token, error) {
	q := tokendb.New(r.pool)
	existing, err := q.GetMCPTokenByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("mcptoken: get: %w", err)
	}
	updated, err := q.RevokeMCPToken(ctx, tokendb.RevokeMCPTokenParams{
		ID:        id,
		RevokedAt: pgtype.Timestamptz{Time: r.now(), Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("mcptoken: revoke: %w", err)
	}
	_ = existing
	return rowToToken(updated), nil
}

func (r *postgresRepo) RevokeForRun(ctx context.Context, runID uuid.UUID) (int, error) {
	q := tokendb.New(r.pool)
	n, err := q.RevokeMCPTokensForRun(ctx, tokendb.RevokeMCPTokensForRunParams{
		RunID:     runID,
		RevokedAt: pgtype.Timestamptz{Time: r.now(), Valid: true},
	})
	if err != nil {
		return 0, fmt.Errorf("mcptoken: revoke for run: %w", err)
	}
	return int(n), nil
}

func (r *postgresRepo) GetByID(ctx context.Context, id uuid.UUID) (*Token, error) {
	q := tokendb.New(r.pool)
	row, err := q.GetMCPTokenByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("mcptoken: get: %w", err)
	}
	return rowToToken(row), nil
}

func rowToToken(r tokendb.McpToken) *Token {
	out := &Token{
		ID:     r.ID,
		RunID:  r.RunID,
		Scopes: append([]string(nil), r.Scopes...),
	}
	// Migration 0134 enforces all three present or all three NULL.
	if r.StageID != nil {
		out.Binding = &Binding{StageID: *r.StageID, StageAttempt: *r.StageAttempt, BaseSHA: *r.BaseSha}
	}
	if r.IssuedAt.Valid {
		out.IssuedAt = r.IssuedAt.Time
	}
	if r.ExpiresAt.Valid {
		out.ExpiresAt = r.ExpiresAt.Time
	}
	if r.LastUsedAt.Valid {
		t := r.LastUsedAt.Time
		out.LastUsedAt = &t
	}
	if r.RevokedAt.Valid {
		t := r.RevokedAt.Time
		out.RevokedAt = &t
	}
	return out
}

// Compile-time check.
var _ Repository = (*postgresRepo)(nil)
