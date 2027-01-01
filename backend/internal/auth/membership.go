package auth

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// Workspace admission (ADR-057 Amendment A2) starts with the native
// grant. An active invitation admits without a membership list. Automatic
// grants require their original kind of predicate at each sign-in. Login
// never renews, moves or upgrades an existing grant.

// Member-grant origins (account_members.origin, migration 0056).
const (
	MemberOriginInvited  = "invited"
	MemberOriginAutoJoin = "auto_join"
)

// Providers with forge-derived membership keys.
const (
	providerGitHub = "github"
	providerGitLab = "gitlab"
)

// Auto-join granularities (accounts.granularity, migration 0052).
const (
	// granularityOrganization: GitHub org membership, the granularity
	// a user OAuth token verifies via GET /user/orgs.
	granularityOrganization = "organization"
	// granularityEnterprise: GitHub Enterprise Cloud, derived from an
	// EMU login's short code under EMU posture only.
	granularityEnterprise = "enterprise"
	// granularityGroup: GitLab group membership (full_path).
	granularityGroup = "group"
	// granularityUser: the personal-namespace tier (E44.35 / #2925). Its
	// membership predicate is `authenticated login == account_key` and
	// needs NO forge read — the login is already authenticated by the
	// OAuth handshake, so no live membership listing is consulted to
	// admit it. Any provider.
	granularityUser = "user"
)

// MembershipKey keeps each forge key paired with its own granularity.
// An organization key cannot satisfy an enterprise policy of the same name.
type MembershipKey struct {
	Key         string
	Granularity string
}

// MembershipResolver returns the sorted workspace IDs for a sign-in.
// An empty result denies admission. Issuance needs the full Admission.
type MembershipResolver interface {
	ResolveAccounts(ctx context.Context, provider, accessToken string, profile GitHubProfile) ([]uuid.UUID, error)
}

// ForgeMembershipLister is the live-forge slice of the resolver: the
// authenticated user's membership keys for that forge's auto-join
// granularity. *GitHubOAuth implements it via ListUserOrgKeys (org
// logins); *GitLabMembershipLister implements it via the groups API
// (group full_paths).
type ForgeMembershipLister interface {
	ListUserOrgKeys(ctx context.Context, accessToken string) ([]string, error)
}

// AdmissionResolver retains the exact grants behind the legacy UUID view.
type AdmissionResolver interface {
	ResolveAdmissions(ctx context.Context, provider, accessToken string, profile GitHubProfile) ([]Admission, error)
}

// Admission exposes the selection for the callback's receipt comparison.
// Only the resolver supplies the snapshot required for locked issuance.
type Admission struct {
	AccountID, GrantID uuid.UUID
	snapshot           *admissionSnapshot
}

type admissionSnapshot struct {
	grant               accountdb.GrantInventoryRow
	claim               accountdb.ListGrantConflictsParams
	observation         identity.ForgeUser
	unsupportedProvider string
	unsupported         bool
}

// AdmissionRepository prepares an issuer for one callback only.
type AdmissionRepository interface {
	ForAdmission(Admission) (AdmissionIssuer, error)
}

// AdmissionIssuer reports storage only after SignIn commits.
type AdmissionIssuer interface {
	SignIn(ctx context.Context, provider string, p GitHubProfile, accountID uuid.UUID) (*User, *Session, error)
	StoredAdmission() (StoredAdmission, bool)
}

// StoredAdmission identifies the persisted link on the issued session.
type StoredAdmission struct {
	SessionID, UserID, AccountID, GrantID uuid.UUID
}

// MembershipStore reads every occupied slot and reservation, including
// revoked and retired rows. MintAutoJoinGrant returns the committed row,
// or nil on a policy change or competing holder.
type MembershipStore interface {
	ListGrantConflicts(context.Context, accountdb.ListGrantConflictsParams) ([]accountdb.GrantInventoryRow, error)
	ListAutoJoinAccounts(ctx context.Context, provider string, pairs []MembershipKey) ([]accountdb.LockGrantAccountRow, error)
	MintAutoJoinGrant(context.Context, accountdb.LockGrantAccountRow, accountdb.ListGrantConflictsParams) (*accountdb.GrantInventoryRow, error)
}

type forgeMembershipResolver struct {
	store        MembershipStore
	listers      map[string]ForgeMembershipLister
	emuOAuthHost string
}

// ResolverOption configures the membership resolver.
type ResolverOption func(*forgeMembershipResolver)

// WithEMUOAuthHost carries the deployment's configured GitHub OAuth
// base URL so the resolver can decide EMU posture (IsEMUOAuthHost).
// Enterprise-granularity auto-join is derived ONLY under that posture:
// on github.com a login cannot contain an underscore, so treating one
// as an enterprise short code would let a crafted login claim an
// enterprise.
func WithEMUOAuthHost(oauthBaseURL string) ResolverOption {
	return func(r *forgeMembershipResolver) { r.emuOAuthHost = oauthBaseURL }
}

// NewMembershipResolver supports both MembershipResolver and AdmissionResolver.
// An absent lister disables only the forge-derived predicates.
func NewMembershipResolver(store MembershipStore, listers map[string]ForgeMembershipLister, opts ...ResolverOption) MembershipResolver {
	r := &forgeMembershipResolver{store: store, listers: listers}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// ResolveAccounts projects the same sorted walk used for issuance.
func (r *forgeMembershipResolver) ResolveAccounts(ctx context.Context, provider, accessToken string, profile GitHubProfile) ([]uuid.UUID, error) {
	admissions, err := r.ResolveAdmissions(ctx, provider, accessToken, profile)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(admissions))
	for i, a := range admissions {
		ids[i] = a.AccountID
	}
	return ids, nil
}

type admissionWalk struct {
	claim       accountdb.ListGrantConflictsParams
	profile     GitHubProfile
	unsupported bool
	occupied    map[uuid.UUID]int
	automatic   []accountdb.GrantInventoryRow
	admitted    []Admission
}

func (w *admissionWalk) admit(g accountdb.GrantInventoryRow) {
	w.admitted = append(w.admitted, Admission{
		AccountID: g.AccountID, GrantID: g.ID,
		snapshot: &admissionSnapshot{
			grant: g, claim: w.claim, observation: w.profile.observation,
			unsupportedProvider: w.profile.unsupportedProvider, unsupported: w.unsupported,
		},
	})
}

func (w *admissionWalk) sorted() []Admission {
	sort.Slice(w.admitted, func(i, j int) bool {
		return w.admitted[i].AccountID.String() < w.admitted[j].AccountID.String()
	})
	return w.admitted
}

// ResolveAdmissions chooses invitations first, then unions the independent
// personal account with any healthy forge-derived matches. The callback
// selects the first workspace in UUID order.
func (r *forgeMembershipResolver) ResolveAdmissions(ctx context.Context, provider, accessToken string, profile GitHubProfile) ([]Admission, error) {
	if profile.Login == "" {
		return nil, errors.New("auth: membership resolution requires a login")
	}
	proof, canMint := profile.grantIdentity(provider)
	// Without verified proof, the numeric ID can only widen the search
	// for reservations. It cannot establish a holder or authorize a mint.
	claim := accountdb.ListGrantConflictsParams{Provider: provider, MemberRef: profile.Login, ForgeUserID: &profile.ID}
	if proof.Host != "" {
		claim.ForgeHost = &proof.Host
	}
	grants, err := r.store.ListGrantConflicts(ctx, claim)
	if err != nil {
		return nil, fmt.Errorf("auth: list member grants: %w", err)
	}

	// Pin the direct, unsupported disposition for the locked recheck.
	w := admissionWalk{profile: profile, claim: claim, unsupported: canMint && proof.Host == "",
		occupied: make(map[uuid.UUID]int, len(grants))}
	grants = account.AdmissionConflicts(grants, claim.MemberRef, w.unsupported)
	for _, g := range grants {
		w.occupied[g.AccountID]++
	}
	for _, g := range grants {
		if w.occupied[g.AccountID] != 1 || !admitsHolder(g.MemberGrant, claim, proof) {
			continue
		}
		switch g.Origin {
		case MemberOriginInvited:
			w.admit(g)
		case MemberOriginAutoJoin:
			w.automatic = append(w.automatic, g)
		}
	}
	if len(w.admitted) != 0 {
		return w.sorted(), nil
	}

	if err := w.evalAutoJoin(ctx, r.store, selfPairs(profile.Login), canMint); err != nil {
		return nil, err
	}
	lister := r.listers[provider]
	if lister == nil {
		return w.sorted(), nil
	}
	keys, listCanMint, err := profile.listMemberships(ctx, provider, accessToken, lister)
	if err != nil {
		if len(w.admitted) > 0 {
			return w.sorted(), nil
		}
		return nil, fmt.Errorf("auth: forge membership list failed and neither an invited grant nor a user-granularity account admits: %w", err)
	}
	if err := w.evalAutoJoin(ctx, r.store, r.derivePairs(provider, profile.Login, keys), listCanMint); err != nil {
		return nil, err
	}
	return w.sorted(), nil
}

func admitsHolder(g accountdb.MemberGrant, claim accountdb.ListGrantConflictsParams, proof identity.ForgeUser) bool {
	if g.RevokedAt.Valid || g.MemberRef == nil || *g.MemberRef != claim.MemberRef || g.Provider != claim.Provider {
		return false
	}
	if g.ForgeHost == nil || g.ForgeUserID == nil {
		return g.ForgeHost == nil && g.ForgeUserID == nil
	}
	return proof.Matches(identity.ForgeUser{
		Provider: g.Provider, Subject: g.Provider + ":" + *g.MemberRef, Host: *g.ForgeHost, UserID: *g.ForgeUserID,
	})
}

func selfPairs(login string) []MembershipKey {
	return []MembershipKey{{Key: login, Granularity: granularityUser}}
}

// Recheck existing automatic rows even when this sign-in cannot mint.
// A storage fault aborts the whole walk, including earlier self admission.
func (w *admissionWalk) evalAutoJoin(ctx context.Context, store MembershipStore, pairs []MembershipKey, canMint bool) error {
	pairSet := make(map[MembershipKey]bool, len(pairs))
	for _, p := range pairs {
		pairSet[p] = true
	}
	for _, g := range w.automatic {
		if g.AutoJoinRole != nil && pairSet[MembershipKey{Key: g.AccountKey, Granularity: g.Granularity}] {
			w.admit(g)
		}
	}
	if !canMint || len(pairs) == 0 {
		return nil
	}
	policies, err := store.ListAutoJoinAccounts(ctx, w.claim.Provider, pairs)
	if err != nil {
		return fmt.Errorf("auth: list auto-join accounts: %w", err)
	}
	for _, p := range policies {
		if w.occupied[p.ID] != 0 {
			continue
		}
		// The writer needs the verified host for reservations even when
		// enterprise policy requires the inserted grant to stay unbound.
		g, err := store.MintAutoJoinGrant(ctx, p, w.claim)
		if err != nil {
			return fmt.Errorf("auth: mint auto-join grant: %w", err)
		}
		w.occupied[p.ID] = 1
		if g != nil {
			w.admit(*g)
		}
	}
	return nil
}

// derivePairs turns a provider's live membership listing (plus, for
// GitHub under EMU posture, the login itself) into the (key,
// granularity) pairs the auto-join predicate matches on. Each key is
// bound to the granularity it was derived from; duplicates are dropped
// so a repeated key never mints twice.
func (r *forgeMembershipResolver) derivePairs(provider, login string, liveKeys []string) []MembershipKey {
	granularity := granularityOrganization
	if provider == providerGitLab {
		granularity = granularityGroup
	}

	pairs := make([]MembershipKey, 0, len(liveKeys)+1)
	seen := make(map[MembershipKey]bool, len(liveKeys)+1)
	add := func(p MembershipKey) {
		if p.Key == "" || seen[p] {
			return
		}
		seen[p] = true
		pairs = append(pairs, p)
	}
	for _, k := range liveKeys {
		add(MembershipKey{Key: k, Granularity: granularity})
	}

	// EMU enterprise membership: derived from the login's short code,
	// and ONLY under EMU posture. On github.com posture no enterprise
	// key is derived at all — a public login cannot contain an
	// underscore, so an ungated derivation would be a spoofing surface.
	if provider == providerGitHub && IsEMUOAuthHost(r.emuOAuthHost) {
		if code, ok := EnterpriseShortCode(login); ok {
			add(MembershipKey{Key: code, Granularity: granularityEnterprise})
		}
	}
	return pairs
}

// accountMembershipStore adapts the account/db sqlc queries to
// MembershipStore.
type accountMembershipStore struct {
	q *accountdb.Queries
}

// NewAccountMembershipStore wraps the account/db query layer as the
// resolver's MembershipStore.
func NewAccountMembershipStore(q *accountdb.Queries) MembershipStore {
	return &accountMembershipStore{q: q}
}

func (s *accountMembershipStore) ListGrantConflicts(ctx context.Context, claim accountdb.ListGrantConflictsParams) ([]accountdb.GrantInventoryRow, error) {
	return s.q.ListGrantConflicts(ctx, claim)
}

func (s *accountMembershipStore) ListAutoJoinAccounts(ctx context.Context, provider string, pairs []MembershipKey) ([]accountdb.LockGrantAccountRow, error) {
	// Two POSITIONALLY PAIRED arrays: the query unnests them together,
	// so index i's key only ever matches index i's granularity.
	keys := make([]string, 0, len(pairs))
	granularities := make([]string, 0, len(pairs))
	for _, p := range pairs {
		keys = append(keys, p.Key)
		granularities = append(granularities, p.Granularity)
	}
	rows, err := s.q.ListAutoJoinAccountsByKeys(ctx, accountdb.ListAutoJoinAccountsByKeysParams{
		Provider:      provider,
		AccountKeys:   keys,
		Granularities: granularities,
	})
	if err != nil {
		return nil, err
	}
	out := make([]accountdb.LockGrantAccountRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, accountdb.LockGrantAccountRow{
			ID: row.ID, Provider: provider, AccountKey: row.AccountKey,
			Granularity: row.Granularity, AutoJoinRole: row.AutoJoinRole,
		})
	}
	return out, nil
}

func (s *accountMembershipStore) MintAutoJoinGrant(ctx context.Context, policy accountdb.LockGrantAccountRow, claim accountdb.ListGrantConflictsParams) (*accountdb.GrantInventoryRow, error) {
	return account.AutoJoinGrant(ctx, s.q, policy, claim)
}

// Compile-time checks.
var (
	_ AdmissionResolver     = (*forgeMembershipResolver)(nil)
	_ ForgeMembershipLister = (*GitHubOAuth)(nil)
	_ MembershipStore       = (*accountMembershipStore)(nil)
)
