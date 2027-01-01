package account

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// A credential carries no role, so the role is read before one is created.
// Both readers below fail closed: an error is never an answer.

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

// AdminSince reports whether subject's grant in the workspace is an active
// admin grant that has not changed since issued. It serves the OAuth token
// endpoint, where the consent is known but no browser session exists. Any
// later change to the grant therefore ends the consent, as it ends a session.
func (s *Store) AdminSince(ctx context.Context, accountID, provider, subject string, issued time.Time) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	acct, err := uuid.Parse(accountID)
	if err != nil {
		return false, err
	}
	login, qualified := strings.CutPrefix(subject, provider+":")
	if acct == uuid.Nil || provider == "" || !qualified || login == "" {
		return false, nil
	}
	if s == nil || s.q == nil {
		return false, errors.New("account: missing role store")
	}
	rows, err := s.q.ListGrantConflicts(ctx, accountdb.ListGrantConflictsParams{Provider: provider, MemberRef: login})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(r accountdb.GrantInventoryRow) bool {
		return r.AccountID == acct && sameValue(r.MemberRef, &login) && activeAdmin(r, login) &&
			r.UpdatedAt.Valid && !issued.Before(r.UpdatedAt.Time)
	}), nil
}

func activeAdmin(r accountdb.GrantInventoryRow, login string) bool {
	return !r.RevokedAt.Valid && r.RetiredMemberRef == nil && r.Role != nil && *r.Role == RoleAdmin &&
		(r.Origin == "invited" || sameValue(r.AutoJoinRole, r.Role)) &&
		rolePolicyMatches(accountdb.GetSessionGrantRoleRow{
			Origin: r.Origin, AccountKey: r.AccountKey, Granularity: r.Granularity, ForgeHost: r.ForgeHost,
		}, r.Provider, login)
}
