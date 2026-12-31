package auth

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	authdb "github.com/kuhlman-labs/fishhawk/backend/internal/auth/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

type postgresRepo struct {
	pool     *pgxpool.Pool
	now      func() time.Time
	issuance *admissionIssuance // nil on the shared repository
}

type admissionIssuance struct {
	snapshot admissionSnapshot
	used     atomic.Bool
	stored   atomic.Pointer[StoredAdmission]
}

// NewPostgresRepository wraps a pgxpool.Pool to satisfy Repository.
// Caller retains ownership of the pool.
func NewPostgresRepository(pool *pgxpool.Pool) Repository {
	return &postgresRepo{
		pool: pool,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// ForAdmission binds a single attempt to the resolver's private selection.
// The callback can inspect the public IDs, but cannot substitute either one.
func (r *postgresRepo) ForAdmission(a Admission) (AdmissionIssuer, error) {
	s := a.snapshot
	if s == nil || a.AccountID == uuid.Nil || a.GrantID == uuid.Nil ||
		a.AccountID != s.grant.AccountID || a.GrantID != s.grant.ID ||
		s.claim.ForgeUserID == nil || *s.claim.ForgeUserID <= 0 {
		return nil, errors.New("auth: invalid admission snapshot")
	}
	issuer := *r
	issuer.issuance = &admissionIssuance{snapshot: *s}
	return &issuer, nil
}

func (r *postgresRepo) StoredAdmission() (StoredAdmission, bool) {
	if r.issuance != nil {
		if stored := r.issuance.stored.Load(); stored != nil {
			return *stored, true
		}
	}
	return StoredAdmission{}, false
}

func (r *postgresRepo) SignIn(ctx context.Context, provider string, p GitHubProfile, accountID uuid.UUID) (*User, *Session, error) {
	if issue := r.issuance; issue != nil {
		if issue.used.Swap(true) {
			return nil, nil, errors.New("auth: admission issuer already used")
		}
		s := issue.snapshot
		if accountID != s.grant.AccountID || provider != s.claim.Provider ||
			p.Login != s.claim.MemberRef || p.ID != *s.claim.ForgeUserID ||
			p.observation != s.observation || p.unsupportedProvider != s.unsupportedProvider {
			return nil, nil, errors.New("auth: sign-in does not match admission")
		}
	}
	if p.ID == 0 || p.Login == "" {
		return nil, nil, errors.New("auth: forge profile id + login required")
	}

	plaintext, err := generatePlaintext()
	if err != nil {
		return nil, nil, err
	}
	hash, err := HashPlaintext(plaintext)
	if err != nil {
		return nil, nil, err
	}
	params := authdb.CreateSessionParams{ID: uuid.New(), TokenHash: hash}
	if accountID != uuid.Nil {
		params.AccountID = &accountID
	}
	// Only the explicit callback provider can supply 0142 evidence.
	o, _ := p.grantIdentity(provider)
	if o.Host != "" {
		params.ForgeSubject, params.ForgeHost, params.ForgeUserID = &o.Subject, &o.Host, &o.UserID
	}
	if provider == "" {
		provider = "github"
	}

	var user authdb.User
	var session authdb.Session
	write := func(tx pgx.Tx) error {
		q := authdb.New(tx)
		var err error
		user, err = q.UpsertUser(ctx, authdb.UpsertUserParams{
			ID: uuid.New(), Provider: provider, GithubUserID: p.ID, GithubLogin: p.Login,
			Name: p.Name, Email: p.Email,
		})
		if err != nil {
			return fmt.Errorf("auth: upsert user: %w", err)
		}
		now := r.now()
		params.UserID = user.ID
		params.SlidingExpiresAt = pgtype.Timestamptz{Time: now.Add(SessionSlidingTTL), Valid: true}
		params.AbsoluteExpiresAt = pgtype.Timestamptz{Time: now.Add(SessionAbsoluteTTL), Valid: true}
		session, err = q.CreateSession(ctx, params)
		if err != nil {
			return fmt.Errorf("auth: create session: %w", err)
		}
		return nil
	}

	if r.issuance == nil {
		// Direct fixtures may carry an account and observation, never a grant.
		err = pgx.BeginFunc(ctx, r.pool, write)
	} else {
		s := r.issuance.snapshot
		var receipt StoredAdmission
		err = account.WithGrantTransaction(ctx, accountdb.New(r.pool), accountID, func(g account.GrantTx) error {
			grant, err := g.RecheckGrant(ctx, s.grant, s.claim, s.unsupported)
			if errors.Is(err, pgx.ErrNoRows) {
				return account.ErrGrantConflict
			}
			if err != nil {
				return fmt.Errorf("auth: recheck admission: %w", err)
			}
			if err := write(g.Tx); err != nil {
				return err
			}
			receipt, err = linkAdmission(ctx, g.Queries, grant, params, session)
			return err
		})
		if err == nil {
			r.issuance.stored.Store(&receipt)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	sess := rowToSession(session)
	sess.PlainText = plaintext
	return rowToUser(user), sess, nil
}

// linkAdmission checks the stored row against the generated ID and hash,
// independently of both INSERT RETURNING and the UPDATE command tag.
func linkAdmission(ctx context.Context, q *accountdb.Queries, grant accountdb.MemberGrant, want authdb.CreateSessionParams, session authdb.Session) (StoredAdmission, error) {
	n, err := q.LinkSessionGrant(ctx, accountdb.LinkSessionGrantParams{
		ID: want.ID, UserID: want.UserID, AccountID: grant.AccountID, AdmittedGrantID: grant.ID,
	})
	if err != nil {
		return StoredAdmission{}, fmt.Errorf("auth: link session grant: %w", err)
	}
	if n != 1 {
		return StoredAdmission{}, fmt.Errorf("auth: linked %d sessions, want one", n)
	}
	row, err := q.GetSessionAdmission(ctx, accountdb.GetSessionAdmissionParams{
		ID: want.ID, AccountID: grant.AccountID, TokenHash: want.TokenHash,
	})
	if err != nil {
		return StoredAdmission{}, fmt.Errorf("auth: read session admission: %w", err)
	}
	if row.ID != want.ID || row.UserID != want.UserID || row.AccountID != grant.AccountID ||
		row.AdmittedGrantID == nil || *row.AdmittedGrantID != grant.ID || !row.TokenMatches ||
		!equalField(row.ForgeSubject, want.ForgeSubject) || !equalField(row.ForgeHost, want.ForgeHost) ||
		!equalField(row.ForgeUserID, want.ForgeUserID) || row.IssuedAt.InfinityModifier != session.IssuedAt.InfinityModifier ||
		!row.IssuedAt.Time.Equal(session.IssuedAt.Time) ||
		row.IssuedAt.InfinityModifier != pgtype.Finite || grant.UpdatedAt.InfinityModifier != pgtype.Finite ||
		row.IssuedAt.Time.Before(grant.UpdatedAt.Time) {
		return StoredAdmission{}, errors.New("auth: persisted session does not match admission")
	}
	return StoredAdmission{SessionID: row.ID, UserID: row.UserID, AccountID: row.AccountID, GrantID: *row.AdmittedGrantID}, nil
}

func equalField[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func (r *postgresRepo) Authenticate(ctx context.Context, plaintext string) (*User, *Session, error) {
	hash, err := HashPlaintext(plaintext)
	if err != nil {
		return nil, nil, err
	}
	q := authdb.New(r.pool)

	sessRow, err := q.GetSessionByHash(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("auth: lookup session: %w", err)
	}

	now := r.now()
	sess := rowToSession(sessRow)
	if sess.IsExpired(now) {
		return nil, nil, ErrSessionNotFound
	}

	userRow, err := q.GetUser(ctx, sessRow.UserID)
	if err != nil {
		return nil, nil, fmt.Errorf("auth: get user: %w", err)
	}

	// Slide the sliding-expiry forward. Best-effort — a transient
	// failure here doesn't invalidate the auth decision.
	_ = q.TouchSession(ctx, authdb.TouchSessionParams{
		ID:               sessRow.ID,
		LastUsedAt:       pgtype.Timestamptz{Time: now, Valid: true},
		SlidingExpiresAt: pgtype.Timestamptz{Time: now.Add(SessionSlidingTTL), Valid: true},
	})

	return rowToUser(userRow), sess, nil
}

func (r *postgresRepo) Revoke(ctx context.Context, sessionID uuid.UUID) error {
	q := authdb.New(r.pool)
	return q.RevokeSessionByID(ctx, authdb.RevokeSessionByIDParams{
		ID:        sessionID,
		RevokedAt: pgtype.Timestamptz{Time: r.now(), Valid: true},
	})
}

func (r *postgresRepo) GetUser(ctx context.Context, id uuid.UUID) (*User, error) {
	q := authdb.New(r.pool)
	row, err := q.GetUser(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("auth: get user: %w", err)
	}
	return rowToUser(row), nil
}

func (r *postgresRepo) EvictExpired(ctx context.Context, beforeUnix int64) (int64, error) {
	q := authdb.New(r.pool)
	n, err := q.EvictExpiredSessions(ctx, pgtype.Timestamptz{
		Time:  time.Unix(beforeUnix, 0).UTC(),
		Valid: true,
	})
	if err != nil {
		return 0, fmt.Errorf("auth: evict sessions: %w", err)
	}
	return n, nil
}

func rowToUser(r authdb.User) *User {
	return &User{
		ID:           r.ID.String(),
		Provider:     r.Provider,
		GitHubUserID: r.GithubUserID,
		GitHubLogin:  r.GithubLogin,
		Name:         r.Name,
		Email:        r.Email,
		CreatedAt:    r.CreatedAt.Time,
		UpdatedAt:    r.UpdatedAt.Time,
	}
}

func rowToSession(r authdb.Session) *Session {
	out := &Session{
		ID:                r.ID.String(),
		UserID:            r.UserID.String(),
		IssuedAt:          r.IssuedAt.Time,
		LastUsedAt:        r.LastUsedAt.Time,
		SlidingExpiresAt:  r.SlidingExpiresAt.Time,
		AbsoluteExpiresAt: r.AbsoluteExpiresAt.Time,
	}
	if r.RevokedAt.Valid {
		t := r.RevokedAt.Time
		out.RevokedAt = &t
	}
	if r.AccountID != nil {
		out.AccountID = r.AccountID.String()
	}
	if r.ForgeSubject != nil && r.ForgeHost != nil && r.ForgeUserID != nil {
		out.observation = identity.ForgeUser{
			Provider: identity.ProviderOf(*r.ForgeSubject),
			Subject:  *r.ForgeSubject,
			Host:     *r.ForgeHost,
			UserID:   *r.ForgeUserID,
		}
	}
	return out
}

// Compile-time check.
var (
	_ Repository          = (*postgresRepo)(nil)
	_ AdmissionRepository = (*postgresRepo)(nil)
)
