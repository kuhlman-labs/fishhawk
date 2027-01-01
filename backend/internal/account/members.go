package account

import (
	"fmt"
	"slices"
	"strings"
)

// memberRoles is the allow-list InviteMemberRequest.Validate enforces.
// account_members.role is nullable TEXT with NO database CHECK (migration 0055),
// and Store.MemberRole (roles.go) resolves EVERY non-"admin" value — including a
// typo like "admn" — to member-tier (least privilege). So a mis-typed --role
// would be accepted by the database and silently produce a member-tier grant
// with no error at any layer. This Go-side allow-list is the ONLY guard against
// that and must reject out-of-set values.
var memberRoles = []string{RoleAdmin, RoleMember}

// DefaultInviteRole is the role an invite resolves to when --role is omitted:
// member-tier, least privilege.
const DefaultInviteRole = RoleMember

// InviteMemberRequest holds the common fields normalized by MemberChange.
type InviteMemberRequest struct {
	Provider   string
	AccountKey string
	MemberRef  string
	Role       string
}

// resolveDefaults trims every field and fills Role with DefaultInviteRole when
// empty. Trimming happens BEFORE validation so a whitespace-only member ref is
// rejected as empty and a padded role still matches the allow-list.
func (r InviteMemberRequest) resolveDefaults() InviteMemberRequest {
	out := InviteMemberRequest{
		Provider:   strings.TrimSpace(r.Provider),
		AccountKey: strings.TrimSpace(r.AccountKey),
		MemberRef:  strings.TrimSpace(r.MemberRef),
		Role:       strings.TrimSpace(r.Role),
	}
	if out.Role == "" {
		out.Role = DefaultInviteRole
	}
	return out
}

// Validate checks a RESOLVED request, each failure wrapping ErrValidation
// (reused from registry.go) and naming the offending value + flag: empty member
// ref, provider not in accountProviders, role not in memberRoles.
func (r InviteMemberRequest) Validate() error {
	if r.MemberRef == "" {
		return fmt.Errorf("account: member ref must be non-empty (--member-ref): %w", ErrValidation)
	}
	if err := ValidateMemberProvider(r.Provider); err != nil {
		return err
	}
	if !slices.Contains(memberRoles, r.Role) {
		return fmt.Errorf("account: role %q is not one of %s (--role): %w", r.Role, strings.Join(memberRoles, ", "), ErrValidation)
	}
	return nil
}

// ValidateMemberProvider checks an explicit inventory filter or write selector.
func ValidateMemberProvider(provider string) error {
	if !slices.Contains(accountProviders, provider) {
		return fmt.Errorf("account: provider %q is not one of %s (--provider): %w",
			provider, strings.Join(accountProviders, ", "), ErrValidation)
	}
	return nil
}
