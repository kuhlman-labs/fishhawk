package server

// The repository's approval rule for the captain claim, the all-stop release
// and the watch-hold clear (ADR-083 rule 4, ADR-151 D2(a) and D5).
//
// The rule is `.fishhawk/workflows.yaml` at the head of the repository's
// default branch, read from the forge when the decision is made. A run never
// supplies it: no cache and no fallback. One read supplies the whole rule, so
// one decision never mixes two versions of the file. The permission counts
// only for the numeric forge ID the caller's credential is bound to. Anything
// that cannot be read or proven refuses.

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// repoRuleTimeout bounds every forge read of one classification together.
const repoRuleTimeout = 15 * time.Second

// The bases of an undeterminable rule. repoRuleRetryable names the ones a
// retry may clear.
const (
	repoRuleNoRunRepository     = "undeterminable:no_run_repository"
	repoRuleListRunsFailed      = "undeterminable:list_runs_failed"
	repoRuleNoRun               = "undeterminable:no_run"
	repoRuleUnavailable         = "undeterminable:rule_unavailable"
	repoRuleMissing             = "undeterminable:rule_missing"
	repoRuleSourceUnconfigured  = "undeterminable:rule_source_unconfigured"
	repoRuleSourceUnsupported   = "undeterminable:rule_source_unsupported"
	repoRuleForgeUnproven       = "undeterminable:forge_unproven"
	repoRuleUnparseable         = "undeterminable:spec_unparseable"
	repoRuleLegacyApprovers     = "undeterminable:legacy_approvers_gate"
	repoRuleIdentityUnavailable = "undeterminable:identity_unavailable"
	repoRuleIdentityUnconfig    = "undeterminable:identity_unconfigured"
	repoRuleIdentityUnproven    = "undeterminable:identity_unproven"
	repoRuleIdentityMismatch    = "undeterminable:identity_mismatch"
	repoRuleIdentityOtherHost   = "undeterminable:identity_other_host"
)

// repoRuleRetryable reports whether basis names a failed read, as opposed to
// something that was read and grants nothing. The all-stop release and the
// watch-hold clear answer 503 for it; the claim keeps its 422 and says that a
// retry may help.
func repoRuleRetryable(basis string) bool {
	switch basis {
	case repoRuleListRunsFailed, repoRuleUnavailable, repoRuleIdentityUnavailable:
		return true
	}
	return false
}

// repoRuleRemedy tells the caller what to do about an undeterminable basis;
// empty when there is nothing specific to say. claim is true for the captain
// claim, which the Web UI offers; it offers neither a release nor a hold
// clear, so there the way is the captain's seat.
func repoRuleRemedy(basis string, claim bool) string {
	switch {
	case repoRuleRetryable(basis):
		return "a read failed; try again"
	case basis == repoRuleIdentityUnproven && claim:
		return "this credential does not prove a numeric forge ID; sign in to the Web UI and claim the seat there"
	case basis == repoRuleIdentityUnproven:
		return "this credential does not prove a numeric forge ID; ask the sitting captain, or sign in to the Web UI and claim the seat if it is vacant"
	case basis == repoRuleIdentityMismatch:
		return "the forge did not confirm this login for the account that signed in; check that the server's GitHub App can read the repository's collaborators, then sign in to the Web UI again"
	case basis == repoRuleIdentityUnconfig:
		return "configure this server's sign-in for the forge that holds the repository"
	case basis == repoRuleIdentityOtherHost:
		return "this server's sign-in uses another GitHub host than the repository, so its accounts cannot be compared"
	case basis == repoRuleMissing:
		return "add " + githubclient.WorkflowSpecPath + " to the default branch, and check that the GitHub App is installed on the repository"
	case basis == repoRuleForgeUnproven:
		return "the repository's owner is registered here on two forges, so the rule's source is unclear; ask the sitting captain"
	case basis == repoRuleSourceUnconfigured:
		return "check this server's GitHub App and API host configuration; the rule is read from the default branch"
	case basis == repoRuleSourceUnsupported:
		return "Fishhawk cannot read a GitLab repository's rule from its default branch yet"
	}
	return ""
}

// errRepoRuleMissing reports that the default branch carries no rule: the App
// is not installed, or the file is absent or empty.
var errRepoRuleMissing = errors.New("the default branch carries no workflow file")

// errRepoRuleSourceUnconfigured reports that no forge client is wired.
var errRepoRuleSourceUnconfigured = errors.New("no usable forge client is configured")

// fetchRepoRule is the production Server.readRepoRule: ONE read of the
// workflow file at the default branch's head. host is the canonical forge
// host, empty when the deployment's base has none.
func (s *Server) fetchRepoRule(ctx context.Context, repo string) ([]byte, string, error) {
	if s.cfg.GitHub == nil || s.cfg.GitHub.AppJWT == nil || s.cfg.GitHub.Tokens == nil {
		return nil, "", errRepoRuleSourceUnconfigured
	}
	ref, err := parseRepoRef(repo)
	if err != nil {
		return nil, "", errRepoRuleMissing
	}
	file, base, err := s.cfg.GitHub.GetDefaultBranchWorkflowSpec(ctx, ref)
	if err != nil {
		if errors.Is(err, forge.ErrNotInstalled) || errors.Is(err, forge.ErrNotFound) {
			return nil, "", errRepoRuleMissing
		}
		if errors.Is(err, githubclient.ErrInstallationBase) {
			return nil, "", errRepoRuleSourceUnconfigured
		}
		return nil, "", err
	}
	if len(bytes.TrimSpace(file.Content)) == 0 {
		return nil, "", errRepoRuleMissing
	}
	host, _, err := identity.IdentityEndpoint(identity.ProviderGitHub, base)
	if err != nil {
		host = "" // A declared permission then refuses: no holder matches it.
	}
	return file.Content, host, nil
}

// ownerForgeResolver is the part of the account registry that tells an
// unregistered owner from one registered on two forges (*account.Resolver).
type ownerForgeResolver interface {
	OwnerProviders(ctx context.Context, repo string) ([]string, error)
}

// repoRuleForge returns the forge that holds repo, or an undeterminable
// basis. The registry of owners decides; an owner it knows on two forges
// refuses. An owner it does not know is normal (an account can stand for an
// enterprise, and a local stack has none): the App installation that the rule
// read needs then shows a GitHub repository of that name. The newest visible
// run or the held run being of another forge refuses, because the name then
// stands for two repositories. A run never selects the forge.
func (s *Server) repoRuleForge(ctx context.Context, repo string, runs ...*run.Run) (string, string) {
	if s.cfg.RepoProviders != nil {
		owners, ok := s.cfg.RepoProviders.(ownerForgeResolver)
		if !ok {
			return "", repoRuleForgeUnproven
		}
		providers, err := owners.OwnerProviders(ctx, repo)
		switch {
		case err != nil:
			return "", repoRuleUnavailable
		case len(providers) > 1:
			return "", repoRuleForgeUnproven
		case len(providers) == 1 && providers[0] != identity.ProviderGitHub:
			return "", repoRuleSourceUnsupported
		}
	}
	for _, r := range runs {
		if observationForgeID(r.InstallationRef) != identity.ProviderGitHub {
			return "", repoRuleSourceUnsupported
		}
	}
	return identity.ProviderGitHub, ""
}

// classifyRepoRule resolves id against repo's rule and returns the parsed
// rule it used (nil when none was read). It FAILS CLOSED:
//
//   - Undeterminable: nothing in the caller's partition links it to the
//     repository (no run), the rule or the forge could not be read, the rule
//     carries a legacy GitHub-handle `approvers` gate, or the caller's
//     numeric forge ID is missing, different or unreadable. An unreadable
//     rule is NEVER trivial.
//   - Trivial: the rule was read, and folded strictest-per-dimension across
//     every approval gate it declares no min_permission and no member_of.
//   - NonTrivialSatisfied / NonTrivialRejected: the fold declares one or
//     both, and the forge resolved the same numeric ID against it.
//
// subjects are the runs the decision is about (the held run); each must be of
// the forge the rule is read from.
func (s *Server) classifyRepoRule(ctx context.Context, repo string, id Identity, subjects ...*run.Run) (captain.PredicateOutcome, string, *spec.Spec) {
	undeterminable := func(basis string) (captain.PredicateOutcome, string, *spec.Spec) {
		return captain.PredicateUndeterminable, basis, nil
	}
	if s.cfg.RunRepo == nil {
		return undeterminable(repoRuleNoRunRepository)
	}
	// Tenancy only: the caller must see a run of the repository.
	rows, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
		Repo: repo, AccountID: IdentityFrom(ctx).AccountID, Limit: 1,
	})
	if err != nil {
		return undeterminable(repoRuleListRunsFailed)
	}
	if len(rows) == 0 {
		return undeterminable(repoRuleNoRun)
	}
	ctx, cancel := context.WithTimeout(ctx, repoRuleTimeout)
	defer cancel()
	provider, basis := s.repoRuleForge(ctx, repo, append(subjects, rows[0])...)
	if basis != "" {
		return undeterminable(basis)
	}
	content, host, err := s.readRepoRule(ctx, repo)
	switch {
	case errors.Is(err, errRepoRuleMissing):
		return undeterminable(repoRuleMissing)
	case errors.Is(err, errRepoRuleSourceUnconfigured):
		return undeterminable(repoRuleSourceUnconfigured)
	case err != nil:
		s.cfg.Logger.Warn("repository rule: reading the default branch failed; refusing", "repo", repo, "error", err.Error())
		return undeterminable(repoRuleUnavailable)
	}
	rule, err := spec.ParseBytes(content)
	if err != nil {
		return undeterminable(repoRuleUnparseable)
	}
	folded, legacy := foldRepoApprovals(rule)
	if legacy {
		return captain.PredicateUndeterminable, repoRuleLegacyApprovers, rule
	}
	if folded.minPermission == "" && len(folded.memberOf) == 0 {
		return captain.PredicateTrivial, captainTrivialBasis, rule
	}
	outcome, basis := s.resolveRepoRuleFor(ctx, provider, host, repo, id, folded)
	return outcome, basis, rule
}

// resolveRepoRuleFor evaluates the folded rule for the numeric forge ID id is
// bound to. The permission arrives with its holder, so both describe one
// account. Membership is by login only; the holder is therefore observed
// again after the membership reads.
func (s *Server) resolveRepoRuleFor(ctx context.Context, provider, host, repo string, id Identity, folded escalatedApprovals) (captain.PredicateOutcome, string) {
	required := identity.PermissionNone
	if folded.minPermission != "" {
		var ok bool
		if required, ok = identity.ParsePermission(folded.minPermission); !ok {
			return captain.PredicateUndeterminable, repoRuleUnparseable
		}
	}
	idp, ok := s.predicateIdentityProvider(provider)
	if !ok {
		return captain.PredicateUndeterminable, repoRuleIdentityUnconfig
	}
	observer, ok := idp.(identity.DeviceIdentityProvider)
	if !ok {
		return captain.PredicateUndeterminable, repoRuleIdentityUnconfig
	}
	if _, proven := callerForgeID(id, provider); !proven {
		return captain.PredicateUndeterminable, repoRuleIdentityUnproven
	}
	satisfied, basis := captain.PredicateNonTrivialSatisfied, captainPredicateBasis(folded)

	perm, refused := observeCallerPermission(ctx, observer, provider, host, repo, id, required)
	if refused != "" {
		return captain.PredicateUndeterminable, refused
	}
	if !perm.AtLeast(required) {
		return captain.PredicateNonTrivialRejected, basis
	}
	if len(folded.memberOf) == 0 {
		return satisfied, basis
	}
	for _, group := range folded.memberOf {
		member, err := idp.ResolveMembership(ctx, group, id.Subject)
		if err != nil {
			return captain.PredicateUndeterminable, repoRuleIdentityUnavailable
		}
		if !member {
			return captain.PredicateNonTrivialRejected, basis
		}
	}
	if perm, refused = observeCallerPermission(ctx, observer, provider, host, repo, id, required); refused != "" {
		return captain.PredicateUndeterminable, refused
	}
	if !perm.AtLeast(required) {
		return captain.PredicateNonTrivialRejected, basis
	}
	return satisfied, basis
}

// observeCallerPermission reads id's permission together with the account
// that holds it, and returns a refusal basis unless that account is id's own
// numeric ID on the host that supplied the rule. GitHub names no holder for an explicit "none": that is a plain
// rejection under a required permission, and no proof of identity otherwise.
func observeCallerPermission(ctx context.Context, observer identity.DeviceIdentityProvider, provider, host, repo string, id Identity, required identity.Permission) (identity.Permission, string) {
	want, ok := callerForgeID(id, provider)
	if !ok {
		return identity.PermissionNone, repoRuleIdentityUnproven
	}
	holder, perm, err := observer.PermissionIdentity(ctx, repo, id.Subject)
	switch {
	case errors.Is(err, identity.ErrInvalidForgeUser):
		return identity.PermissionNone, repoRuleIdentityMismatch
	case isTokenConfigError(err):
		return identity.PermissionNone, repoRuleIdentityUnconfig
	case err != nil:
		return identity.PermissionNone, repoRuleIdentityUnavailable
	case holder == (identity.ForgeUser{}) && perm == identity.PermissionNone && required != identity.PermissionNone:
		return identity.PermissionNone, ""
	case !holder.Valid() || holder.Provider != want.Provider || holder.Subject != want.Subject ||
		holder.UserID != want.UserID || (want.Host != "" && holder.Host != want.Host):
		return identity.PermissionNone, repoRuleIdentityMismatch
	case holder.Host != host:
		return identity.PermissionNone, repoRuleIdentityOtherHost
	}
	return perm, ""
}

// callerForgeID returns the forge account id's credential is bound to. A
// browser session carries its sign-in ID and host when recorded. A dedicated
// device credential carries host and ID. No other credential proves one: an
// ordinary sign-in token may store both, and does not count here, because an
// agent can hold it.
func callerForgeID(id Identity, provider string) (identity.ForgeUser, bool) {
	if identity.ProviderOf(id.Subject) != provider || strings.TrimPrefix(id.Subject, provider+":") == "" {
		return identity.ForgeUser{}, false
	}
	user := identity.ForgeUser{Provider: provider, Subject: id.Subject}
	switch {
	case id.SessionID != "" && id.TokenID == "":
		user.UserID = id.sessionForgeUserID
		user.Host = id.cookieForgeUser.Host
	case id.TokenID != "" && id.forgeProvider == provider && id.forgeHost != "" &&
		slices.Equal(id.Scopes, []string{apitoken.RatificationScope}):
		user.Host, user.UserID = id.forgeHost, id.forgeUserID
	}
	return user, user.UserID > 0
}
