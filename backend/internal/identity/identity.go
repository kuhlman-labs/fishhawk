// Package identity is the backend's forge-neutral identity surface:
// verifying a human operator, reading their permission tier on a
// repository, and resolving org/team membership. The vocabulary here
// deliberately carries NO github.com/* forge type — the interface
// speaks provider-qualified subject strings ("github:<login>") and a
// forge-neutral Permission enum so a non-GitHub forge can implement
// the same contract later.
//
// The concrete GitHub implementation (github.go) is a hand-rolled
// REST client mirroring internal/githubclient + internal/githuboidc:
// net/http + encoding/json, a test-overridable base URL, and explicit
// rate-limit handling. The GitLab implementation (gitlab.go) is its
// co-equal sibling (E66.4 / #2392): the RFC 8628 device flow against a
// configurable GitLab base URL, server-side access-token re-verification,
// and a bounded paginated exact-match members walk. The server depends
// on forge-neutral interfaces; every forge specific lives in this package
// and its _test.go files.
package identity

import (
	"context"
	"errors"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// Permission is the forge-neutral repository permission vocabulary.
// Concrete providers map their own tier names onto these constants;
// callers gate on the ordered set without knowing the forge.
type Permission string

// The permission tiers, least to most privileged. PermissionNone is
// the deny-by-default returned when a subject has no access (or the
// forge returns 404) — never treat an unknown tier as write.
const (
	PermissionNone     Permission = "none"
	PermissionRead     Permission = "read"
	PermissionTriage   Permission = "triage"
	PermissionWrite    Permission = "write"
	PermissionMaintain Permission = "maintain"
	PermissionAdmin    Permission = "admin"
)

// permissionRank orders the tiers so callers can gate on "at least" a
// minimum. An unrecognized ACTUAL permission is absent from the map and
// ranks 0 (none), so a garbage value never satisfies a real minimum —
// deny-by-default. An unrecognized MINIMUM is handled separately by
// AtLeast (comma-ok lookup, fails closed) rather than by this map alone,
// since a plain index would silently treat it as rank 0 and be satisfied
// by any permission.
var permissionRank = map[Permission]int{
	PermissionNone:     0,
	PermissionRead:     1,
	PermissionTriage:   2,
	PermissionWrite:    3,
	PermissionMaintain: 4,
	PermissionAdmin:    5,
}

// AtLeast reports whether p is at least as privileged as min in the
// ordered tier set (none < read < triage < write < maintain < admin).
// Used by the token-mint authz gate (E39.3 / #1708) to require a
// configured minimum repository permission of the verified subject. An
// unrecognized min (e.g. a typo'd config value) is not a recognized
// tier and returns false — deny-by-default — rather than being treated
// as PermissionNone, which any permission (including PermissionNone)
// would satisfy.
func (p Permission) AtLeast(min Permission) bool {
	minRank, ok := permissionRank[min]
	if !ok {
		return false
	}
	return permissionRank[p] >= minRank
}

// ParsePermission maps a tier name to a Permission, reporting ok=false
// for an unrecognized name so a caller (e.g. serve.go flag parsing) can
// fail configuration loudly rather than silently under-gating on a
// typo. The empty string is not recognized; callers supply their own
// default before calling.
func ParsePermission(name string) (Permission, bool) {
	switch Permission(name) {
	case PermissionNone, PermissionRead, PermissionTriage,
		PermissionWrite, PermissionMaintain, PermissionAdmin:
		return Permission(name), true
	default:
		return PermissionNone, false
	}
}

// The provider names that qualify a subject. Every caller that needs to
// discriminate a forge uses these constants rather than re-spelling the
// discriminator as a string literal, so the vocabulary has exactly one
// definition (E66.4 / #2392).
const (
	ProviderGitHub = "github"
	ProviderGitLab = "gitlab"
)

// ProviderOf returns the provider that qualifies subject — the substring
// before the first ':' of a "<provider>:<login>" subject. An unqualified
// subject (no ':') returns "", so a caller can tell "no provider stated"
// apart from a stated one rather than guessing a default. The function is
// deliberately total and allocation-light: it never errors and never
// panics, because it sits on the authorization path where a parse failure
// must degrade to "unknown provider" (which every caller treats as a
// deny) rather than to a 500.
func ProviderOf(subject string) string {
	i := strings.IndexByte(subject, ':')
	if i < 0 {
		return ""
	}
	return subject[:i]
}

// isForgeProvider reports whether provider names a forge whose subjects the
// identity layer stamps from a forge-verified login (github / gitlab). Any
// other provider — the run-bound MCP token's "mcp:run:<uuid>", or a
// hand-spelled "x:y" static subject — is not a forge identity.
func isForgeProvider(provider string) bool {
	return provider == ProviderGitHub || provider == ProviderGitLab
}

// EndpointError identifies unusable deployment configuration before any
// credential is sent. It never includes the supplied URL.
type EndpointError struct{ reason string }

func (e *EndpointError) Error() string { return e.reason }

var (
	// ErrUnsafeBase indicates an unsafe root or disagreeing API and OAuth authorities.
	ErrUnsafeBase = &EndpointError{"unsafe repository API base"}
	// ErrResidency identifies a GitHub data residency authority without a supported mapping.
	ErrResidency = &EndpointError{"unsupported GitHub residency authority"}
)

// IdentityEndpoint returns the forge authority and the HTTPS request prefix.
// Preserve explicit ports and enterprise API paths. Only the public GitHub
// API has a different identity authority.
//
//nolint:revive // shared identity.IdentityEndpoint contract
func IdentityEndpoint(provider, base string) (host, root string, err error) {
	u, err := parseIdentityBase(provider, base)
	if err != nil {
		return "", "", err
	}
	host = u.Host
	if provider == ProviderGitHub && host == "api.github.com" {
		host = "github.com"
	}
	return host, u.String(), nil
}

func parseIdentityBase(provider, base string) (*url.URL, error) {
	// Keep the baseline in sync with account.ValidateResolvedBaseURL.
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, ErrUnsafeBase
	}
	if u.User != nil || strings.HasSuffix(u.Host, ":") || strings.Contains(u.Path, "//") ||
		strings.ContainsAny(base, "?#%\\") || u.EscapedPath() != u.Path ||
		(u.Path != "" && u.Path != "/" && path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/")) {
		return nil, ErrUnsafeBase
	}
	if port := u.Port(); port != "" {
		n, _ := strconv.ParseUint(port, 10, 16)
		if n == 0 || strconv.FormatUint(n, 10) != port {
			return nil, ErrUnsafeBase
		}
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimSuffix(u.Path, "/")
	dns := strings.TrimSuffix(u.Hostname(), ".")
	if provider == ProviderGitHub && strings.HasPrefix(dns, "api.") && strings.HasSuffix(dns, ".ghe.com") {
		return nil, ErrResidency
	}
	return u, nil
}

// ForgeUser binds a full provider-qualified subject to the immutable numeric
// user ID observed on one forge authority. A login alone can be reassigned.
type ForgeUser struct {
	Provider, Subject, Host string
	UserID                  int64
}

// Valid rejects incomplete observations and noncanonical stored authorities.
func (u ForgeUser) Valid() bool {
	provider, login, _ := strings.Cut(u.Subject, ":")
	if !isForgeProvider(u.Provider) || provider != u.Provider || strings.TrimSpace(login) == "" || u.UserID <= 0 {
		return false
	}
	host, _, err := IdentityEndpoint(u.Provider, "https://"+u.Host)
	return err == nil && host == u.Host
}

// Matches requires complete, byte-exact evidence. Equality transfers the
// validity of the receiver to the other observation, including its provider.
func (u ForgeUser) Matches(other ForgeUser) bool {
	return u.Valid() && u == other
}

// DeviceIdentityProvider is an optional capability for device credentials
// that require immutable identity. PermissionIdentity returns the independently
// observed holder and tier together. The caller must match it to the owner.
type DeviceIdentityProvider interface {
	VerifyDeviceIdentity(ctx context.Context, accessToken string) (ForgeUser, error)
	PermissionIdentity(ctx context.Context, repo, subject string) (ForgeUser, Permission, error)
}

// ForgeStatusError exposes only the status of a refused permission read.
type ForgeStatusError struct{ StatusCode int }

func (e *ForgeStatusError) Error() string {
	return "identity: permission: " + strconv.Itoa(e.StatusCode)
}

// CanonicalMember returns the canonical form of one approvals.members entry
// (#4116). A member that already carries a provider prefix
// (ProviderOf(member) != "", e.g. "github:kuhlman-labs") is returned
// VERBATIM; a plain member ("alice") is qualified with forge, the RUN's forge
// family, so "alice" on a GitHub run is "github:alice". An empty member stays
// empty (it can never match a subject). No case folding, no trimming: the
// result is compared byte-exact, so a casing mismatch refuses, never admits.
func CanonicalMember(member, forge string) string {
	if member == "" || ProviderOf(member) != "" {
		return member
	}
	return forge + ":" + member
}

// SubjectListed reports whether subject is on the approvals.members allow-list
// for a run on forge (#4116). The rule, in order:
//
//  1. a provider-qualified member is used verbatim (CanonicalMember);
//  2. a plain member is qualified with the run's forge family (CanonicalMember);
//  3. the SUBJECT is NEVER qualified, and must already be a FORGE identity
//     (a github: or gitlab: subject). A plain subject — a static API token
//     such as "brett@local-mcp", an agent subject "operator-agent/...",
//     "anonymous" — and a non-forge-qualified one such as the run-bound MCP
//     subject "mcp:run:<uuid>" are not forge identities and match no member,
//     even one spelled identically;
//  4. the comparison is byte-exact after steps 1/2 — no case folding, no
//     trimming — so a mismatch refuses and never admits.
//
// Rule 3 implements the 2026-10-08 ruling that approver gates take the
// forge-verified "github:<login>" identity and never a static MCP-token
// subject. It mirrors gitLabLoginFromSubject, which already refuses an
// unqualified bare login as not provably a forge account. Rule 3 is a
// SUBJECT-SHAPE rule only: it cannot tell how the presenting credential was
// minted, so a static API token whose subject is spelled github:<login> passes
// it. The credential-kind leg is enforced by the server caller through
// ForgeVerifiedCredential (#4633). An empty list or an
// empty subject returns false: an empty list is "no restriction", which is the
// CALLER's decision (it must not consult SubjectListed then), never "everyone
// is listed".
func SubjectListed(members []string, subject, forge string) bool {
	if len(members) == 0 || subject == "" {
		return false
	}
	if !isForgeProvider(ProviderOf(subject)) {
		return false
	}
	for _, m := range members {
		if CanonicalMember(m, forge) == subject {
			return true
		}
	}
	return false
}

// IsConfigured reports whether p is a provider that can actually
// authenticate somebody. It is false for a nil interface, for a
// typed-nil concrete provider, and for *NoOpIdentityProvider — the
// deny-by-default stand-in, which is installed precisely BECAUSE no
// forge is configured and so must never be enumerated as one (E66.4 /
// #2392, binding constraint 8).
//
// This is the single primitive the server's provider enumeration is
// built on, and it lives here so the server and the fishhawkd wiring
// consult ONE definition of "configured" rather than each re-deriving
// it. An unrecognized concrete implementation is reported configured:
// the exclusion is a deny-list of known-inert providers, not an
// allow-list of blessed ones, so a future real provider is not
// silently dropped from discovery.
func IsConfigured(p IdentityProvider) bool {
	switch v := p.(type) {
	case nil:
		return false
	case *NoOpIdentityProvider:
		// Catches a typed-nil NoOp too: it is inert either way.
		return false
	case *GitHubIdentityProvider:
		return v != nil
	case *GitLabIdentityProvider:
		return v != nil
	default:
		return true
	}
}

// DeviceCodePrompt is invoked once during VerifyUser with the user
// code and verification URI the human must visit to authorize the
// device flow. It is a plain func so no GitHub-specific display type
// crosses the interface boundary; the caller renders it however it
// likes (CLI stdout, an issue comment, a UI banner).
type DeviceCodePrompt func(userCode, verificationURI string)

// Errors callers may switch on.
var (
	// ErrInvalidForgeUser distinguishes missing proof from an operational
	// failure reading permissions. These errors carry no upstream text.
	ErrInvalidForgeUser          = errors.New("identity: missing or invalid forge user")
	ErrTransport                 = errors.New("identity: forge transport failure")
	ErrCredentialAccessor        = errors.New("identity: failed to resolve token")
	ErrInvalidPermissionResponse = errors.New("identity: invalid permission response")

	// ErrVerificationTimeout means the device-flow authorization did
	// not complete before the device code expired or the context was
	// cancelled. The forge returns an expired-token / pending loop;
	// this is the terminal timeout the caller surfaces to the human.
	ErrVerificationTimeout = errors.New("identity: verification timed out")

	// ErrRateLimited means the forge rejected a read with a
	// rate-limit signal (403/429 carrying X-RateLimit-Remaining: 0 or
	// a Retry-After header). Distinct so the caller can back off
	// rather than treating it as a hard authorization failure.
	ErrRateLimited = errors.New("identity: forge rate limited")

	// ErrNotConfigured means no identity provider is wired — the
	// NoOp provider returns this from VerifyUser so an
	// OAuth-unconfigured backend fails closed instead of silently
	// authorizing.
	ErrNotConfigured = errors.New("identity: no identity provider configured")

	// ErrClientCredentialUnconfigured means a provider lacks the credential
	// its token-introspection call needs (GitHub: the device client's id +
	// secret; GitLab: the device client id), so VerifyAccessToken cannot
	// bind a presented token to the deployment's device OAuth client. It is
	// returned BEFORE any HTTP call. The mint handler maps it to 503
	// tokens_unconfigured — never a fallback to owner-only verification
	// (#4627).
	ErrClientCredentialUnconfigured = errors.New("identity: client credential for token introspection not configured")

	// ErrTokenClientMismatch means the forge's introspection answered, but
	// the issuing client it named is not exactly the provider's configured
	// device OAuth client — or it named none (#4627).
	ErrTokenClientMismatch = errors.New("identity: access token was not issued to the configured OAuth client")

	// ErrIntrospectionRefused means the forge's introspection endpoint
	// answered with a non-success status (other than a rate-limit signal,
	// which is ErrRateLimited): an invalid token, a token the endpoint does
	// not recognise for this client, or a redirect the client refused to
	// follow (#4627).
	ErrIntrospectionRefused = errors.New("identity: token introspection refused the access token")

	// ErrIntrospectionFailed means the introspection exchange itself failed:
	// a transport error (including a refused cross-origin redirect), an
	// unreadable, oversized or undecodable reply (#4627).
	ErrIntrospectionFailed = errors.New("identity: token introspection failed")
)

// IdentityProvider is the forge-neutral identity contract. All four
// methods take a context and speak provider-qualified subject strings;
// no github.com/* forge type appears in any signature. The name is
// deliberate (ADR / #1706): the server's Config field is
// identity.IdentityProvider so a future non-GitHub provider slots in
// without renaming the seam.
//
// SUBJECT SHAPE. Every subject is "<provider>:<login>" — "github:octocat",
// "gitlab:alice" — with the provider drawn from the ProviderGitHub /
// ProviderGitLab constants and readable back out with ProviderOf. A
// provider MUST emit only its own qualification and MUST refuse to
// resolve a subject qualified for a different provider: a github: login
// and a gitlab: login of the same spelling are distinct accounts, so
// resolving one against the other's forge would answer an authorization
// question about the wrong human.
//
// THE NoOp IS NOT A CONFIGURED PROVIDER. NoOpIdentityProvider satisfies
// this interface so an unconfigured backend has something inert to hold,
// but it can authenticate nobody. Callers enumerating "which providers
// are configured" must filter through IsConfigured rather than counting
// non-nil interface values (E66.4 / #2392, binding constraint 8).
//
//nolint:revive // interface name is the mandated forge-neutral seam name; the identity.IdentityProvider "stutter" is intentional.
type IdentityProvider interface {
	// VerifyUser drives an interactive verification (the GitHub OAuth
	// device flow) to completion and returns the provider-qualified
	// subject of the authenticated human. prompt is invoked once with
	// the user code + verification URI. Returns ErrVerificationTimeout
	// if authorization does not complete in time.
	VerifyUser(ctx context.Context, prompt DeviceCodePrompt) (subject string, err error)

	// VerifyAccessToken verifies a forge access token — a GitHub user
	// access token the CLI obtained by driving the device flow itself —
	// server-side and returns the provider-qualified subject
	// ("github:<login>") it authenticates. It is the "server-side
	// re-verify" half of the CLI-driven device-flow login (E39.3 /
	// #1708): the CLI drives the device flow and posts the resulting
	// access token; the backend re-derives the subject from the token
	// rather than trusting a client-supplied login. Returns
	// ErrNotConfigured on the NoOp provider (no forge to verify against).
	//
	// CLIENT BINDING (#4627). Owner resolution alone is not enough: a token
	// the same human obtained through ANY other client (another OAuth app, a
	// personal access token, an automation credential) would resolve the
	// same subject. So an implementation MUST first verify, through the
	// forge's own introspection surface, that the token was issued to the
	// provider's configured device OAuth client, and MUST refuse (non-nil
	// error) when the issuing client differs or cannot be determined — a
	// missing or null issuer, a non-success or undecodable introspection
	// reply, a transport failure. Only then does it resolve the subject.
	// When it lacks the credential introspection needs it returns
	// ErrClientCredentialUnconfigured before any HTTP call. Refusals wrap
	// ErrTokenClientMismatch, ErrIntrospectionRefused,
	// ErrIntrospectionFailed or ErrRateLimited so a caller can classify
	// them without reading the error text.
	VerifyAccessToken(ctx context.Context, accessToken string) (subject string, err error)

	// PermissionLevel returns the subject's forge-neutral permission
	// tier on repo (in "owner/name" form). Returns PermissionNone for
	// a subject with no access (or a 404). Returns ErrRateLimited when
	// the forge signals rate limiting.
	PermissionLevel(ctx context.Context, repo, subject string) (Permission, error)

	// ResolveMembership reports whether subject belongs to the org or
	// team named by ref. ref is either "org" (org membership) or
	// "org/team" (team membership). Returns false for a non-member (or
	// a 404). Returns ErrRateLimited when the forge signals rate
	// limiting.
	ResolveMembership(ctx context.Context, ref, subject string) (bool, error)
}
