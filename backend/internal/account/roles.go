// Package account carries the tenancy identity persistence surface (accounts,
// installations, account_members; ADR-057 / ADR-058) and the handler-authz
// role reader the server's account-ownership middleware consults (E44.5 /
// #1829). The sqlc-generated query surface lives in the account/db subpackage.
package account

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// Role tiers the handler-authz middleware bounds a write against (E44.5 /
// #1829). account_members.role is nullable TEXT with no CHECK (migration
// 0055), so the admin/member interpretation is introduced here in Go: an
// explicit "admin" grants the full surface (destructive + admin routes); every
// other value — "member", an unknown string, a NULL role, or no membership —
// resolves to member-tier (least privilege).
const (
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// CookieEvidence is the authenticated browser session, including its original
// account and (when available) verified sign-in observation. It carries no role.
type CookieEvidence struct {
	SessionID, UserID, AccountID uuid.UUID
	ForgeUser                    identity.ForgeUser
}

type cookieEvidenceKey struct{}

// WithCookieEvidence binds the evidence to the current principal. The source
// sees the consuming context so replacing the identity also drops its proof.
func WithCookieEvidence(ctx context.Context, source func(context.Context) CookieEvidence) context.Context {
	return context.WithValue(ctx, cookieEvidenceKey{}, source)
}

// CookieEvidenceFrom returns zero outside an authenticated cookie request.
func CookieEvidenceFrom(ctx context.Context) CookieEvidence {
	source, _ := ctx.Value(cookieEvidenceKey{}).(func(context.Context) CookieEvidence)
	if source == nil {
		return CookieEvidence{}
	}
	return source(ctx)
}

// Store resolves browser roles for both write tiers and repo visibility.
type Store struct {
	q *accountdb.Queries
}

// NewStore requires a pool-backed query handle for tenant-scoped role reads.
func NewStore(q *accountdb.Queries) *Store {
	return &Store{q: q}
}

// MemberRole grants admin only through the exact admission of a live cookie.
// Missing or stale admissions retain member access. Tenant and database faults
// propagate to the caller, including failures to commit the read transaction.
func (s *Store) MemberRole(ctx context.Context, accountID, provider, subject string) (string, error) {
	cookie, ok := cookieFor(ctx, accountID, provider, subject)
	if !ok {
		return "", nil
	}
	if s == nil {
		return "", errors.New("account: missing role store")
	}
	var role string
	err := withGrantTenant(ctx, s.q, cookie.AccountID, func(_ pgx.Tx, q *accountdb.Queries) (err error) {
		role, _, err = sessionGrantRole(ctx, q, cookie, provider, subject)
		return err
	})
	if err != nil {
		return "", err
	}
	return role, nil
}

func cookieFor(ctx context.Context, accountID, provider, subject string) (CookieEvidence, bool) {
	cookie := CookieEvidenceFrom(ctx)
	login, qualified := strings.CutPrefix(subject, provider+":")
	return cookie, cookie.AccountID != uuid.Nil && cookie.AccountID.String() == accountID &&
		cookie.UserID != uuid.Nil && cookie.SessionID != uuid.Nil &&
		provider != "" && qualified && login != ""
}

// sessionGrantRole returns the role together with the entry and revision it
// was read from. Without a usable admission, all are zero.
func sessionGrantRole(ctx context.Context, q *accountdb.Queries, cookie CookieEvidence, provider, subject string) (string, GrantRevision, error) {
	row, err := q.GetSessionGrantRole(ctx, accountdb.GetSessionGrantRoleParams{
		SessionID: cookie.SessionID, UserID: cookie.UserID, AccountID: cookie.AccountID,
		Provider: provider, Subject: subject,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", GrantRevision{}, nil
	}
	if err != nil {
		return "", GrantRevision{}, err
	}
	role := RoleMember
	if row.Role != nil && *row.Role == RoleAdmin && rolePolicyMatches(row, provider, strings.TrimPrefix(subject, provider+":")) &&
		roleHolderMatches(row, provider, subject, cookie.ForgeUser) {
		role = RoleAdmin
	}
	return role, GrantRevision{ID: row.ID, Revision: row.GrantRevision}, nil
}

// SQL checks the configured automatic role. Check the parts of the membership
// predicate available locally without repeating the sign-in forge request.
func rolePolicyMatches(row accountdb.GetSessionGrantRoleRow, provider, login string) bool {
	if row.Origin == "invited" {
		return true
	}
	if row.AccountKey == "" {
		return false
	}
	switch row.Granularity {
	case "user":
		return login == row.AccountKey
	case "enterprise":
		i := strings.LastIndexByte(login, '_')
		return provider == "github" && row.ForgeHost == nil && i > 0 && login[i+1:] == row.AccountKey
	case "organization":
		return provider == "github"
	case "group":
		return provider == "gitlab"
	default:
		return false
	}
}

// The session observation and workspace-grant migration constraints make each observation or binding all-or-none.
// An unbound grant still needs the exact link and current ref checked in SQL.
func roleHolderMatches(row accountdb.GetSessionGrantRoleRow, provider, subject string, verified identity.ForgeUser) bool {
	if row.ForgeHost == nil {
		return true
	}
	if row.SessionHost == nil {
		return false
	}
	holder := identity.ForgeUser{Provider: provider, Subject: subject, Host: *row.ForgeHost, UserID: *row.ForgeUserID}
	observed := identity.ForgeUser{Provider: provider, Subject: *row.ForgeSubject, Host: *row.SessionHost, UserID: *row.SessionForgeUserID}
	return holder.Matches(verified) && holder.Matches(observed)
}
