package account

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// MemberSelection identifies one current grant from MemberInventory. Only a
// create-only invitation omits both GrantID and Revision.
type MemberSelection struct {
	Provider, AccountKey, MemberRef string
	GrantID                         uuid.UUID
	Revision                        int64
}

// MemberAction selects exactly one operator transition.
type MemberAction string

// Member actions never take an operator-supplied origin.
const (
	MemberInvite  MemberAction = "invite"
	MemberEnroll  MemberAction = "enroll"
	MemberRename  MemberAction = "rename"
	MemberRenew   MemberAction = "renew"
	MemberReplace MemberAction = "replace"
	MemberRevoke  MemberAction = "revoke"
)

// MemberChange carries the deployment authority separately from independently
// verified proof for the target login (NewMemberRef for a rename). Unsupported
// means configuration positively ruled out proof. Leave both authority fields
// unset on a configuration error. Only proofless removal can then proceed.
type MemberChange struct {
	MemberSelection
	Action                        MemberAction
	Role, NewMemberRef            string
	Authority                     string
	Unsupported                   bool
	Proof                         identity.ForgeUser
	Unbound, AcknowledgeLoginOnly bool
}

// MemberResult reports committed effects. Replacement returns the active grant.
type MemberResult struct {
	Grant                      accountdb.MemberGrant
	EndedSessions              int
	Returned, RemovedLoginOnly bool
}

// MemberInventory includes revoked and displaced grants with their selectors.
func MemberInventory(ctx context.Context, q *accountdb.Queries) ([]accountdb.GrantInventoryRow, error) {
	return q.ListGrantInventory(ctx)
}

func (r MemberChange) inviteDefaults() InviteMemberRequest {
	return InviteMemberRequest{Provider: r.Provider, AccountKey: r.AccountKey, MemberRef: r.MemberRef, Role: r.Role}.resolveDefaults()
}

// Validate checks the operation before opening a transaction. The locked
// grant determines whether the transition is still possible.
func (r MemberChange) Validate() error {
	return r.validate(r.inviteDefaults())
}

func (r MemberChange) validate(base InviteMemberRequest) error {
	if err := base.Validate(); err != nil {
		return err
	}
	if base.AccountKey == "" || base.AccountKey != r.AccountKey || base.Provider != r.Provider ||
		base.MemberRef != r.MemberRef || r.Role != strings.TrimSpace(r.Role) {
		return fmt.Errorf("%w: require --account-key and unpadded member arguments", ErrValidation)
	}
	if r.Action != MemberInvite || r.GrantID != uuid.Nil || r.Revision != 0 {
		if r.GrantID == uuid.Nil || r.Revision <= 0 {
			return fmt.Errorf("%w: require --grant-id and positive --revision", ErrValidation)
		}
	}
	switch r.Action {
	case MemberInvite, MemberEnroll, MemberRename, MemberRenew, MemberReplace, MemberRevoke:
	default:
		return fmt.Errorf("%w: unknown member action %q", ErrValidation, r.Action)
	}
	if r.Action != MemberInvite && r.Role != "" ||
		(r.Action == MemberRename) != (r.NewMemberRef != "") ||
		r.NewMemberRef != strings.TrimSpace(r.NewMemberRef) || r.NewMemberRef == r.MemberRef ||
		r.AcknowledgeLoginOnly && (r.Action != MemberRevoke || r.Proof != (identity.ForgeUser{})) {
		return fmt.Errorf("%w: conflicting member options", ErrValidation)
	}
	if r.Unbound {
		// A supported enterprise auto-join renewal is checked under lock.
		allowed := r.Action == MemberRenew || (r.Action == MemberInvite || r.Action == MemberReplace) && r.Unsupported
		if !allowed || r.Proof != (identity.ForgeUser{}) || r.Unsupported != (r.Authority == "") {
			return fmt.Errorf("%w: --unbound requires an unsupported invitation, unsupported replacement or unbound renewal", ErrValidation)
		}
		return nil
	}
	if r.Action == MemberRevoke && r.Proof == (identity.ForgeUser{}) {
		return nil // The locked grant may already identify the holder.
	}
	want := identity.ForgeUser{Provider: r.Provider, Subject: r.Provider + ":" + r.targetRef(), Host: r.Authority, UserID: r.Proof.UserID}
	if r.Unsupported || !r.Proof.Matches(want) {
		return fmt.Errorf("%w: verify --forge-host and --forge-user-id for this login and configured authority", ErrValidation)
	}
	return nil
}

func (r MemberChange) targetRef() string {
	if r.Action == MemberRename {
		return r.NewMemberRef
	}
	return r.MemberRef
}

// ChangeMember resolves the workspace once and rechecks the selection under
// the same account and grant locks as sign-in, including on a freshness retry.
func ChangeMember(ctx context.Context, q *accountdb.Queries, r MemberChange) (MemberResult, error) {
	base := r.inviteDefaults()
	if err := r.validate(base); err != nil {
		return MemberResult{}, err
	}
	a, err := q.GetAccountByKey(ctx, accountdb.GetAccountByKeyParams{Provider: r.Provider, AccountKey: r.AccountKey})
	if errors.Is(err, pgx.ErrNoRows) {
		return MemberResult{}, fmt.Errorf("account: no %s account with account_key %q; create it first with: fishhawkd account create --provider %s --account-key %s: %w",
			r.Provider, r.AccountKey, r.Provider, r.AccountKey, ErrAccountNotFound)
	}
	if err != nil {
		return MemberResult{}, err
	}
	var result MemberResult
	err = WithGrantTransaction(ctx, q, a.ID, func(g GrantTx) error {
		var changeErr error
		result, changeErr = g.changeMember(ctx, r)
		return changeErr
	})
	if err != nil {
		return MemberResult{}, err
	}
	return result, nil
}

func (g GrantTx) changeMember(ctx context.Context, r MemberChange) (MemberResult, error) {
	var result MemberResult
	if g.Account.Provider != r.Provider || g.Account.AccountKey != r.AccountKey {
		return result, ErrGrantConflict
	}
	var old accountdb.MemberGrant
	if r.GrantID != uuid.Nil {
		m, err := g.lockGrant(ctx, r.GrantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return result, ErrGrantConflict
		}
		if err != nil {
			return result, err
		}
		if !sameValue(m.MemberRef, &r.MemberRef) || m.GrantRevision != r.Revision {
			return result, ErrGrantConflict
		}
		old = m
		if err := r.checkTransition(old, g.Account.Granularity); err != nil {
			return result, err
		}
	}

	if r.Role == "" {
		r.Role = DefaultInviteRole
	}
	target := accountdb.ListGrantConflictsParams{Provider: r.Provider, MemberRef: r.targetRef()}
	if r.Proof != (identity.ForgeUser{}) {
		target.ForgeHost, target.ForgeUserID = &r.Proof.Host, &r.Proof.UserID
	}
	rows, err := g.conflicts(ctx, target)
	if err != nil {
		return result, err
	}
	// The login slot is unique. A second row can only match the exact
	// proven host and ID in this workspace. Restore it only at its old login.
	var returning *accountdb.MemberGrant
	for _, row := range rows {
		if row.ID == r.GrantID {
			continue
		}
		if r.Action != MemberReplace || !sameValue(row.RetiredMemberRef, &r.MemberRef) {
			return result, fmt.Errorf("%w: login occupied or holder reserved", ErrGrantConflict)
		}
		returning = &row.MemberGrant
	}
	if r.Action == MemberReplace && old.ForgeUserID == nil && returning == nil {
		return result, fmt.Errorf("%w: replacement requires a verified predecessor or proof of a returning holder", ErrGrantConflict)
	}

	if r.GrantID != uuid.Nil {
		result, err = g.applyMemberChange(ctx, old, r, target)
		if err != nil || r.Action != MemberReplace {
			return result, err
		}
	}
	// Replacement cannot specify a role and always starts at member.
	if returning != nil {
		result.Returned = true
		result.Grant, err = g.updateGrant(ctx, accountdb.UpdateMemberGrantParams{
			Expected: *returning, MemberRef: &r.MemberRef, Role: &r.Role, Origin: "invited",
			ForgeHost: target.ForgeHost, ForgeUserID: target.ForgeUserID,
		})
		return result, err
	}
	result.Grant, err = g.Queries.InsertInvitedGrant(ctx, accountdb.InsertInvitedGrantParams{
		ID: uuid.New(), AccountID: g.Account.ID, Provider: r.Provider, MemberRef: r.MemberRef,
		Role: r.Role, ForgeHost: target.ForgeHost, ForgeUserID: target.ForgeUserID,
	})
	return result, err
}

func (r MemberChange) checkTransition(old accountdb.MemberGrant, granularity string) error {
	bound := old.ForgeUserID != nil
	proved := r.Proof != (identity.ForgeUser{})
	enterprise := old.Origin == "auto_join" && granularity == "enterprise"
	if enterprise && proved && r.Action != MemberInvite && r.Action != MemberReplace {
		return fmt.Errorf("%w: enterprise auto-join must stay unbound", ErrGrantConflict)
	}
	// Proof names the target login, including on a rename. Compare the
	// canonical authority and ID with the same exact match used at sign-in.
	sameHolder := bound && r.Proof.Matches(identity.ForgeUser{
		Provider: old.Provider, Subject: old.Provider + ":" + r.targetRef(), Host: *old.ForgeHost, UserID: *old.ForgeUserID,
	})
	if r.Action == MemberReplace {
		if !old.RevokedAt.Valid || sameHolder {
			return fmt.Errorf("%w: replacement requires a revoked predecessor and a different host or ID, or --unbound on an unsupported authority", ErrGrantConflict)
		}
		return nil
	}
	if bound && proved && !sameHolder {
		return fmt.Errorf("%w: proof contradicts the stored holder", ErrGrantConflict)
	}
	switch r.Action {
	case MemberInvite:
		convertingEnterprise := enterprise && proved
		if old.RevokedAt.Valid || bound != proved && !convertingEnterprise {
			return fmt.Errorf("%w: re-invite requires an active grant with unchanged binding", ErrGrantConflict)
		}
		if r.Role == "" && old.Role != nil && *old.Role == RoleAdmin {
			return fmt.Errorf("%w: specify --role when re-inviting an admin", ErrValidation)
		}
	case MemberEnroll:
		if bound {
			return fmt.Errorf("%w: grant is already bound", ErrGrantConflict)
		}
	case MemberRename:
		if !bound {
			return fmt.Errorf("%w: verify and enroll before rename", ErrGrantConflict)
		}
	case MemberRenew:
		if !old.RevokedAt.Valid || r.Unbound && (bound || !r.Unsupported && !enterprise) {
			return fmt.Errorf("%w: renewal requires a revoked grant and verification unless explicitly unbound on an unsupported authority or enterprise auto-join", ErrGrantConflict)
		}
	case MemberRevoke:
		if !bound && !proved && !r.AcknowledgeLoginOnly {
			return fmt.Errorf("%w: verify the holder or use --acknowledge-login-only", ErrValidation)
		}
	}
	return nil
}

func (g GrantTx) applyMemberChange(ctx context.Context, old accountdb.MemberGrant, r MemberChange, target accountdb.ListGrantConflictsParams) (MemberResult, error) {
	p := accountdb.UpdateMemberGrantParams{Expected: old, MemberRef: &target.MemberRef, Role: old.Role, Origin: old.Origin,
		ForgeHost: old.ForgeHost, ForgeUserID: old.ForgeUserID, Revoked: old.RevokedAt.Valid}
	switch r.Action {
	case MemberInvite:
		p.Role, p.Origin = &r.Role, "invited"
	case MemberRenew:
		p.Revoked = false
	case MemberRevoke:
		p.Revoked = true
	case MemberReplace:
		p.MemberRef = nil
	}

	// Keep the original slot for the sweep, even when retiring it. A newly
	// verified holder can identify historical sessions during revocation.
	holder := old
	enrolling := r.Action != MemberReplace && old.ForgeUserID == nil && target.ForgeUserID != nil
	if enrolling {
		holder.ForgeHost, holder.ForgeUserID = target.ForgeHost, target.ForgeUserID
		p.ForgeHost, p.ForgeUserID = holder.ForgeHost, holder.ForgeUserID
	}
	var result MemberResult
	removing := r.Action == MemberRevoke || r.Action == MemberReplace
	if removing || enrolling {
		n, err := g.endGrantSessions(ctx, holder, !removing)
		if err != nil {
			return MemberResult{}, err
		}
		result.EndedSessions = n
	}
	if r.Action == MemberReplace && old.ForgeUserID == nil {
		// Login-only rows cannot be retired. The returning proof belongs
		// to the reserved row, never to the entry just swept.
		result.RemovedLoginOnly = true
		return result, g.Queries.DeleteLoginOnlyGrant(ctx, old)
	}
	var err error
	result.Grant, err = g.updateGrant(ctx, p)
	return result, err
}
