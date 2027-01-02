package account

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// A credential carries no role, so the role is read before one is created.
// Every reader below fails closed: an error is never an answer.

// LoginMayCreateToken decides whether a device login, which has no browser
// session, may create a token. Such a token has no workspace and reaches all
// of them, so EVERY grant of this person must be an active admin grant.
// Without any grant the forge permission alone decides, which the caller
// checks separately.
//
// A bound grant belongs to its host and numeric ID, including after a rename
// or retirement. An unbound grant belongs to its login. Without a verified
// holder a bound grant cannot be ruled out, so its existence refuses. After
// the forge moved to another host, an older grant with the same number or
// login still counts until the person is bound as an admin on the new host.
func (s *Store) LoginMayCreateToken(ctx context.Context, subject string, holder identity.ForgeUser) (bool, error) {
	provider, login, ok := strings.Cut(subject, ":")
	if !ok || provider == "" || login == "" {
		return false, errors.New("account: login requires a qualified subject")
	}
	if s == nil || s.q == nil {
		return false, errors.New("account: missing role store")
	}
	verified := holder.Valid() && holder.Provider == provider && holder.Subject == subject
	rows, err := s.q.ListGrantInventory(ctx)
	if err != nil {
		return false, err
	}
	rows = slices.DeleteFunc(rows, func(r accountdb.GrantInventoryRow) bool { return r.Provider != provider })
	bound := func(r accountdb.GrantInventoryRow) bool {
		return r.ForgeUserID != nil && sameValue(r.ForgeHost, &holder.Host) && *r.ForgeUserID == holder.UserID
	}
	for _, r := range rows {
		switch {
		case r.ForgeUserID == nil:
			if !sameLogin(r.MemberRef, login) {
				continue
			}
			// Sign-in compares exactly, so another spelling admits nobody. If
			// this person is bound in the workspace, it is a leftover and their
			// own entry decides.
			if verified && *r.MemberRef != login && slices.ContainsFunc(rows, func(own accountdb.GrantInventoryRow) bool {
				return own.AccountID == r.AccountID && bound(own)
			}) {
				continue
			}
			// As in GetSessionGrantRole: a login can change hands, a number
			// can't. So a login that replaced a bound holder has member access
			// until its entry is bound itself.
			if *r.MemberRef != login || slices.ContainsFunc(rows, func(prior accountdb.GrantInventoryRow) bool {
				return prior.AccountID == r.AccountID && prior.ForgeUserID != nil && sameLogin(prior.RetiredMemberRef, login)
			}) {
				return false, nil
			}
		case !verified:
			return false, nil
		case bound(r):
		case sameValue(r.ForgeHost, &holder.Host):
			continue
		case *r.ForgeUserID != holder.UserID && !sameLogin(r.MemberRef, login) && !sameLogin(r.RetiredMemberRef, login):
			continue
		default:
			// Bound on another host, so probably from before the forge moved.
			// It is settled by this person's entry for the new host in the same
			// workspace, which has to be an active admin entry like all others.
			if !slices.ContainsFunc(rows, func(moved accountdb.GrantInventoryRow) bool {
				return moved.AccountID == r.AccountID && bound(moved)
			}) {
				return false, nil
			}
			continue
		}
		if !activeAdmin(r, login) {
			return false, nil
		}
	}
	return true, nil
}

// sameLogin ignores case, as the forges do. Use it only where a match refuses.
func sameLogin(stored *string, login string) bool {
	return stored != nil && strings.EqualFold(*stored, login)
}

// GrantRevision names a workspace entry in one exact state: every change to
// an entry raises its revision, and a deleted entry's ID never returns. The
// zero value names none.
type GrantRevision struct {
	ID       uuid.UUID
	Revision int64
}

// ApproveAsAdmin runs fn if the cookie session's entry is an active admin
// entry, and reports whether it did. fn stores the entry's revision with what
// it writes, in the transaction that read the role and holds the workspace
// lock. So no grant change lies between the check and the write.
func (s *Store) ApproveAsAdmin(ctx context.Context, accountID, provider, subject string, fn func(pgx.Tx, GrantRevision) error) (bool, error) {
	cookie, ok := cookieFor(ctx, accountID, provider, subject)
	if !ok {
		return false, nil
	}
	if s == nil {
		return false, errors.New("account: missing role store")
	}
	approved := false
	err := WithGrantTransaction(ctx, s.q, cookie.AccountID, func(g GrantTx) error {
		role, grant, err := sessionGrantRole(ctx, g.Queries, cookie, provider, subject)
		if err != nil || role != RoleAdmin {
			return err
		}
		approved = true
		return fn(g.Tx, grant)
	})
	if err != nil {
		return false, err
	}
	return approved, nil
}

// StillAdmin reports whether exactly this revision of subject's entry is still
// there and is an active admin entry. It serves the OAuth token endpoint,
// where no browser session exists. tx is the transaction that writes the
// tokens: until it ends, the entry and the workspace's policy can't change.
func (*Store) StillAdmin(ctx context.Context, tx pgx.Tx, accountID, provider, subject string, grant GrantRevision) (bool, error) {
	login, qualified := strings.CutPrefix(subject, provider+":")
	if grant.ID == uuid.Nil || accountID == "" || provider == "" || !qualified || login == "" {
		return false, nil
	}
	acct, err := uuid.Parse(accountID)
	if err != nil {
		return false, err
	}
	if err := postgres.SetTenant(ctx, tx, acct.String()); err != nil {
		return false, err
	}
	q := accountdb.New(tx)
	// The workspace first, in the order of all grant changes.
	if _, err := q.ShareGrantAccount(ctx, acct); err != nil {
		return false, err
	}
	row, err := q.ShareGrantRevision(ctx, accountdb.ShareGrantRevisionParams{
		AccountID: acct, ID: grant.ID, GrantRevision: grant.Revision,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return row.Provider == provider && sameValue(row.MemberRef, &login) && activeAdmin(row, login), nil
}

func activeAdmin(r accountdb.GrantInventoryRow, login string) bool {
	return !r.RevokedAt.Valid && r.RetiredMemberRef == nil && r.Role != nil && *r.Role == RoleAdmin &&
		(r.Origin == "invited" || sameValue(r.AutoJoinRole, r.Role)) &&
		rolePolicyMatches(accountdb.GetSessionGrantRoleRow{
			Origin: r.Origin, AccountKey: r.AccountKey, Granularity: r.Granularity, ForgeHost: r.ForgeHost,
		}, r.Provider, login)
}
