// Package gitlab is the GitLab implementation of forge.Forge (ADR-058 /
// E45.5, #1859). It adapts the GitLab REST v4 client (gitlabclient) onto
// the forge-neutral vocabulary: it resolves a per-call token through a
// forge.CredentialProvider, constructs a cheap gitlabclient.Client for the
// call against a configurable base URL (GitLab.com SaaS and self-managed
// alike), and maps GitLab's status codes onto the forge sentinels so a
// forge-neutral caller switches on forge.ErrNotFound / ErrForbidden / …
// rather than on a GitLab-shaped error.
//
// # Scope refs
//
// ResolveRepoScope returns a "gitlab:<numeric-project-id>" credential scope.
// The ref is non-numeric AS A WHOLE STRING, so forge.CredentialScope's
// GitHubInstallationID() keeps failing closed on it per the forge README
// parse rule — a GitLab ref can never be mistaken for a GitHub installation
// id. Every other method parses the project id back out of the scope ref
// (see projectIDFromScope) and rejects a non-gitlab-shaped ref rather than
// dispatching against a wrong project.
//
// # Unsupported operations
//
// Three Forge methods have no GitLab REST expression and fail closed with
// forge.ErrUnsupported: the git-data trio (GetCommit's tree SHA,
// CreateTree, CreateCommit — GitLab has no git-data API; commit authoring is
// POST .../repository/commits with an actions[] array) and MergeBranch
// (GitLab has no server-side branch-merge endpoint outside a merge request).
// Their only consumers today are GitHub-flow-specific (onboarding scaffold,
// ADR-041 fan-in), so GitLab fan-in is a documented deferral.
//
// # Credentials
//
// v0 GitLab credentials are the configured group/project access token
// (ADR-058 scope decision 2's fallback), supplied via a static
// forge.CredentialProvider (see StaticCredentialProvider). The
// group-scoped OAuth application broker is deliberately out of scope here.
package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/gitlabclient"
)

// forgeName is the registry id this adapter registers under and Name
// returns. It is the value serve.go passes to forge.Get and the value
// stored on run rows as the forge discriminator.
const forgeName = "gitlab"

// scopeRefPrefix is the "gitlab:<id>" credential-scope ref prefix
// ResolveRepoScope emits and every other method parses back.
const scopeRefPrefix = "gitlab:"

// Forge adapts the GitLab REST v4 client onto forge.Forge. It holds a
// forge.CredentialProvider that resolves a scope to a PRIVATE-TOKEN bearer and
// a gitlabclient.Factory that constructs a client per call. A concrete
// gitlabclient.Client is a cheap struct, constructed per call around the
// freshly-resolved token rather than cached, mirroring the scope-first shape
// the interface declares.
//
// The factory carries the deployment-default instance base URL, the optional
// injectable Doer (so tests drive every method against a stub without touching
// the network), and the ADR-057 Amendment A1 per-installation endpoint routing
// (E44.16 / #2094): when a resolver is wired, a scope-taking method resolves
// the instance base URL for that installation, validated + allowlisted +
// fail-closed, so a workspace owning both a github.com install and a
// gitlab.com group resolves each endpoint independently. A nil resolver keeps
// the deployment default byte-identical (Mode 1).
type Forge struct {
	provider forge.CredentialProvider
	factory  *gitlabclient.Factory
}

// forgeConfig accumulates Option mutations before New builds the factory.
type forgeConfig struct {
	doer                     gitlabclient.Doer // optional; nil → gitlabclient's http.DefaultClient
	resolveBaseURL           func(ctx context.Context, installationRef string) (string, error)
	allowedInstallationHosts []string
}

// Compile-time assertion that *Forge satisfies the full Forge surface.
var _ forge.Forge = (*Forge)(nil)

// Compile-time assertion that the adapter also provides the standalone
// file-read capability the per-repo conventions loader consumes (#2022).
var _ forge.FileFetcher = (*Forge)(nil)

// Compile-time assertion that the adapter provides the standalone
// issue-thread capability the split-parent auto-close watcher consumes
// (E50.17 / #2900).
var _ forge.IssueOperations = (*Forge)(nil)

// Compile-time assertion that the adapter provides the optional
// edit-in-place comment capability the issuecomment notifier negotiates
// for its living anchor on a non-GitHub forge (E45.52 / #3481).
var _ forge.IssueCommentEditor = (*Forge)(nil)

// Compile-time assertion that the adapter provides the standalone
// merge-requirement read capability the GitLab run-creation path consumes
// to capture a run's RequiredChecksSnapshot (E45.55 / #3490).
var _ forge.CIRequirementReader = (*Forge)(nil)

// Compile-time assertion that the adapter provides the standalone
// branch-protection read capability the onboarding readiness
// `gitlab_merge_gate` rung consumes (E45.66 / #3580).
var _ forge.MergeProtectionReader = (*Forge)(nil)

// Compile-time assertion that the adapter provides the standalone
// branch-delete capability the run-branch sweep consumes (E68.67 / #3562).
var _ forge.RefDeleter = (*Forge)(nil)

// Compile-time assertion that the adapter provides the optional head-pinned
// synchronous merge the merge queue's merge-on-pass consumes (ADR-093 D3,
// E87.5 / #4296).
var _ forge.HeadPinnedMerger = (*Forge)(nil)

// Option customises a Forge at construction.
type Option func(*forgeConfig)

// WithHTTPClient injects the HTTP transport used for every per-call
// gitlabclient.Client. Tests pass a stub Doer here; production leaves it
// unset so the client uses http.DefaultClient.
func WithHTTPClient(d gitlabclient.Doer) Option {
	return func(c *forgeConfig) { c.doer = d }
}

// WithResolveBaseURL wires the per-installation base-URL resolver (E44.16 /
// #2094). When set, a scope-taking method resolves the instance base URL for
// the scope's installation ref, validated + allowlisted + fail-closed before
// the PRIVATE-TOKEN ships. A nil fn (the default) keeps the deployment default
// byte-identical. serve.go builds this closure over account.EndpointResolver.
func WithResolveBaseURL(fn func(ctx context.Context, installationRef string) (string, error)) Option {
	return func(c *forgeConfig) { c.resolveBaseURL = fn }
}

// WithAllowedInstallationHosts pins the resolved per-installation host to an
// operator-configured allowlist (account.HostAllowed). An empty slice leaves
// the resolved base subject to scheme/parse validation only.
func WithAllowedInstallationHosts(hosts []string) Option {
	return func(c *forgeConfig) { c.allowedInstallationHosts = hosts }
}

// New returns a GitLab Forge for the instance at baseURL, resolving tokens
// through provider. baseURL covers GitLab.com (https://gitlab.com) and a
// self-managed host identically — gitlabclient normalises the trailing
// slash. provider is the credential seam; v0 wires a StaticCredentialProvider
// carrying the configured group/project access token.
func New(baseURL string, provider forge.CredentialProvider, opts ...Option) *Forge {
	cfg := &forgeConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	facOpts := []gitlabclient.FactoryOption{}
	if cfg.doer != nil {
		facOpts = append(facOpts, gitlabclient.WithFactoryHTTPClient(cfg.doer))
	}
	if cfg.resolveBaseURL != nil {
		facOpts = append(facOpts, gitlabclient.WithFactoryResolveBaseURL(cfg.resolveBaseURL))
	}
	if len(cfg.allowedInstallationHosts) > 0 {
		facOpts = append(facOpts, gitlabclient.WithFactoryAllowedInstallationHosts(cfg.allowedInstallationHosts))
	}
	return &Forge{provider: provider, factory: gitlabclient.NewFactory(baseURL, facOpts...)}
}

// Name returns the forge id ("gitlab").
func (*Forge) Name() string { return forgeName }

// StaticCredentialProvider is a forge.CredentialProvider that returns one
// fixed token for every scope — the v0 GitLab credential path (ADR-058 scope
// decision 2's fallback: the configured group/project access token, resolved
// without a broker). The group-scoped OAuth application broker is deferred.
type StaticCredentialProvider struct {
	token string
}

// NewStaticCredentialProvider wraps token as a fixed-token
// forge.CredentialProvider.
func NewStaticCredentialProvider(token string) StaticCredentialProvider {
	return StaticCredentialProvider{token: token}
}

// Token returns the fixed token, ignoring the scope. The scope still carries
// the "gitlab:<id>" project ref the adapter parses for addressing; it just
// does not select a credential in v0.
func (p StaticCredentialProvider) Token(context.Context, forge.CredentialScope) (string, error) {
	return p.token, nil
}

var _ forge.CredentialProvider = StaticCredentialProvider{}

// client constructs a deployment-default gitlabclient.Client for one call,
// authed with token and pointed at the factory's configured base URL. It is
// the no-installation path (ResolveRepoScope, which PRODUCES a scope): passing
// an empty installation ref skips per-installation resolution, so it never
// fails closed and never touches the resolver. The injected Doer (if any) is
// threaded so tests observe the request.
func (f *Forge) client(ctx context.Context, token string) (*gitlabclient.Client, error) {
	return f.factory.Client(ctx, "", token)
}

// resolve is the per-call entry shared by every scope-taking method: it
// resolves the token for scope, parses the project id back out of the scope
// ref, and constructs a per-installation client bound to the resolved instance
// base URL for the scope's installation ref (E44.16 / #2094). A non-gitlab-
// shaped ref, a token-resolution failure, OR a per-installation base-URL
// fail-closed (resolver fault / disallowed host / bad scheme) all fail closed
// here before any HTTP call.
func (f *Forge) resolve(ctx context.Context, scope forge.CredentialScope) (*gitlabclient.Client, int, error) {
	pid, err := projectIDFromScope(scope)
	if err != nil {
		return nil, 0, err
	}
	token, err := f.provider.Token(ctx, scope)
	if err != nil {
		return nil, 0, err
	}
	c, err := f.factory.Client(ctx, scope.Ref(), token)
	if err != nil {
		return nil, 0, err
	}
	return c, pid, nil
}

// projectIDFromScope parses the numeric project id out of a
// "gitlab:<id>" credential-scope ref. It rejects a ref that is not
// gitlab-shaped or that carries a non-positive/non-numeric id, so a wrong
// forge's scope can never address a GitLab project.
func projectIDFromScope(scope forge.CredentialScope) (int, error) {
	ref := scope.Ref()
	rest, ok := strings.CutPrefix(ref, scopeRefPrefix)
	if !ok {
		return 0, fmt.Errorf("gitlab: credential scope ref %q is not gitlab-shaped (want %q<project-id>)", ref, scopeRefPrefix)
	}
	id, err := strconv.Atoi(rest)
	if err != nil {
		return 0, fmt.Errorf("gitlab: credential scope ref %q carries a non-numeric project id: %w", ref, err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("gitlab: credential scope ref %q carries a non-positive project id %d", ref, id)
	}
	return id, nil
}

// apiStatus returns the HTTP status of a *gitlabclient.APIError anywhere in
// err's chain, or 0 when err is not (or does not wrap) an APIError.
func apiStatus(err error) int {
	var apiErr *gitlabclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// mapError translates a gitlabclient error into the forge sentinel a
// forge-neutral caller switches on, preserving the original (APIError
// status + body) alongside the sentinel via errors.Join so both remain
// matchable. A non-APIError (transport failure) and any unmapped status pass
// through unchanged.
func mapError(err error) error {
	switch apiStatus(err) {
	case http.StatusNotFound:
		return errors.Join(forge.ErrNotFound, err)
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.Join(forge.ErrForbidden, err)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return errors.Join(forge.ErrValidation, err)
	default:
		return err
	}
}

// --- repo scope ---------------------------------------------------------

// ResolveRepoScope resolves the credential scope for repo by looking its
// namespaced path (Owner may carry nested groups) up to a numeric project id
// and returning a "gitlab:<id>" scope. A 404 on the lookup means the project
// is not visible to the configured token — mapped to forge.ErrNotInstalled
// (distinct from ErrNotFound) so a caller surfaces a precise not-installed
// error rather than a generic not-found.
func (f *Forge) ResolveRepoScope(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error) {
	// ResolveRepoScope PRODUCES a scope, so it cannot take one; it resolves
	// the token against the zero scope (the static provider ignores it).
	token, err := f.provider.Token(ctx, forge.CredentialScope{})
	if err != nil {
		return forge.CredentialScope{}, err
	}
	// The scope is being PRODUCED here — no installation is known yet — so this
	// read stays on the deployment default (empty installation ref).
	c, err := f.client(ctx, token)
	if err != nil {
		return forge.CredentialScope{}, err
	}
	proj, err := c.GetProject(ctx, repo.String())
	if err != nil {
		if apiStatus(err) == http.StatusNotFound {
			return forge.CredentialScope{}, errors.Join(forge.ErrNotInstalled, err)
		}
		return forge.CredentialScope{}, mapError(err)
	}
	return forge.FromRef(scopeRefPrefix + strconv.Itoa(proj.ID)), nil
}

// --- refs ---------------------------------------------------------------

// CreateRef creates branch pointing at sha.
func (f *Forge) CreateRef(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, branch, sha string) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if _, err := c.CreateBranch(ctx, pid, branch, sha); err != nil {
		return mapError(err)
	}
	return nil
}

// ForceUpdateRef force-updates branch to newSHA. GitLab's Branches API has
// no update/force operation, so this is delete-then-recreate: it deletes the
// existing branch (tolerating a 404 — the branch may already be absent) and
// recreates it at newSHA. The window between the two calls is NON-ATOMIC and
// briefly drops branch protection state on a protected branch; this is the
// documented cost of GitLab's missing force-update.
func (f *Forge) ForceUpdateRef(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, branch, newSHA string) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if err := c.DeleteBranch(ctx, pid, branch); err != nil {
		// A missing branch is fine — the goal is a branch pointing at newSHA.
		if apiStatus(err) != http.StatusNotFound {
			return mapError(err)
		}
	}
	if _, err := c.CreateBranch(ctx, pid, branch, newSHA); err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteRef implements forge.RefDeleter over the Branches API
// (DELETE /projects/:id/repository/branches/:branch, E68.67 / #3562). A
// 404 — the branch is already absent — is nil, the same absent-branch
// tolerance ForceUpdateRef applies, so a re-sweep is an idempotent no-op.
// Every other failure maps through mapError (a protected-branch 403 is
// forge.ErrForbidden). repo is unused: the project is addressed by the
// scope's project id, as on every other GitLab method.
func (f *Forge) DeleteRef(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, branch string) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if err := c.DeleteBranch(ctx, pid, branch); err != nil {
		if apiStatus(err) == http.StatusNotFound {
			return nil
		}
		return mapError(err)
	}
	return nil
}

// GetBranchSHA returns branch's tip SHA. A missing branch is ("", false,
// nil) — the interface's existence contract — not an error.
func (f *Forge) GetBranchSHA(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, branch string) (string, bool, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return "", false, err
	}
	b, err := c.GetBranch(ctx, pid, branch)
	if err != nil {
		if apiStatus(err) == http.StatusNotFound {
			return "", false, nil
		}
		return "", false, mapError(err)
	}
	if b.Commit == nil {
		return "", false, nil
	}
	return b.Commit.ID, true, nil
}

// MergeBranch is unsupported: GitLab has no server-side branch-merge
// endpoint outside a merge request. See the package doc + ErrUnsupported.
func (*Forge) MergeBranch(context.Context, forge.CredentialScope, forge.RepoRef, string, string, string) (string, error) {
	return "", fmt.Errorf("gitlab: MergeBranch: %w", forge.ErrUnsupported)
}

// --- git data -----------------------------------------------------------

// GetRepository fetches repository metadata (the default branch) by parsing
// the project id out of the scope ref and reading the project.
func (f *Forge) GetRepository(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef) (*forge.Repository, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	info, err := c.GetProjectByID(ctx, pid)
	if err != nil {
		return nil, mapError(err)
	}
	return &forge.Repository{DefaultBranch: info.DefaultBranch}, nil
}

// GetCommit is unsupported: GitLab exposes no tree SHA on a commit object,
// which is the field this method exists to read. See ErrUnsupported.
func (*Forge) GetCommit(context.Context, forge.CredentialScope, forge.RepoRef, string) (*forge.GitCommit, error) {
	return nil, fmt.Errorf("gitlab: GetCommit: %w", forge.ErrUnsupported)
}

// CreateTree is unsupported: GitLab has no git-data tree API. See
// ErrUnsupported.
func (*Forge) CreateTree(context.Context, forge.CredentialScope, forge.RepoRef, string, []forge.TreeEntry) (string, error) {
	return "", fmt.Errorf("gitlab: CreateTree: %w", forge.ErrUnsupported)
}

// CreateCommit is unsupported: GitLab has no git-data commit-object API
// (commit authoring is POST .../repository/commits with an actions[] array).
// See ErrUnsupported.
func (*Forge) CreateCommit(context.Context, forge.CredentialScope, forge.RepoRef, string, string, []string) (string, error) {
	return "", fmt.Errorf("gitlab: CreateCommit: %w", forge.ErrUnsupported)
}

// --- pull requests ------------------------------------------------------

// CreatePullRequest opens a merge request from head into base. A 409 means
// an MR already exists for the head/base pair — mapped to
// forge.ErrPullRequestExists so the ADR-032 lost-race recovery
// (ListOpenPullRequestsByHead) runs unchanged.
func (f *Forge) CreatePullRequest(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, head, base, title, body string) (*forge.PullRequest, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	mr, err := c.CreateMergeRequest(ctx, pid, gitlabclient.CreateMergeRequestParams{
		SourceBranch: head,
		TargetBranch: base,
		Title:        title,
		Description:  body,
	})
	if err != nil {
		if apiStatus(err) == http.StatusConflict {
			return nil, errors.Join(forge.ErrPullRequestExists, err)
		}
		return nil, mapError(err)
	}
	return mergeRequestToPR(mr), nil
}

// GetPullRequest fetches a merge request by its project-scoped iid.
func (f *Forge) GetPullRequest(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int) (*forge.PullRequest, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	mr, err := c.GetMergeRequest(ctx, pid, number)
	if err != nil {
		return nil, mapError(err)
	}
	return mergeRequestToPR(mr), nil
}

// EditPullRequest replaces a merge request's description.
func (f *Forge) EditPullRequest(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int, body string) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if _, err := c.UpdateMergeRequest(ctx, pid, number, gitlabclient.UpdateMergeRequestParams{Description: &body}); err != nil {
		return mapError(err)
	}
	return nil
}

// ClosePullRequest closes a merge request without merging it.
func (f *Forge) ClosePullRequest(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if _, err := c.UpdateMergeRequest(ctx, pid, number, gitlabclient.UpdateMergeRequestParams{StateEvent: "close"}); err != nil {
		return mapError(err)
	}
	return nil
}

// ListOpenPullRequestsByHead lists the open merge requests from headBranch
// into base — the recovery read for ErrPullRequestExists.
func (f *Forge) ListOpenPullRequestsByHead(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, headBranch, base string) ([]forge.PullRequest, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	mrs, err := c.ListMergeRequests(ctx, pid, gitlabclient.ListMergeRequestsParams{
		State:        "opened",
		SourceBranch: headBranch,
		TargetBranch: base,
	})
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]forge.PullRequest, 0, len(mrs))
	for i := range mrs {
		out = append(out, *mergeRequestToPR(&mrs[i]))
	}
	return out, nil
}

// ListPullRequestsForCommit returns the merge requests associated with a
// commit — how the release-evidence walk maps a commit back to its MR.
func (f *Forge) ListPullRequestsForCommit(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, sha string) ([]forge.PullRequestRef, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	mrs, err := c.ListMergeRequestsForCommit(ctx, pid, sha)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]forge.PullRequestRef, 0, len(mrs))
	for i := range mrs {
		out = append(out, forge.PullRequestRef{
			Number: mrs[i].IID,
			URL:    mrs[i].WebURL,
			Title:  mrs[i].Title,
		})
	}
	return out, nil
}

// EnableAutoMerge queues a merge request to merge once its pipeline
// succeeds (merge_when_pipeline_succeeds=true). A 405/406 means the MR is
// not in a mergeable state — mapped to forge.ErrPullRequestNotMergeable.
// GitLab has no ErrPullRequestCleanStatus analog: a merge-ready MR merges
// synchronously on the same call, so that sentinel is never produced here.
// The method maps per refuseRebaseMerge's doc (E93.2 / #4658).
func (f *Forge) EnableAutoMerge(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, prNumber int, method forge.MergeMethod) error {
	if err := refuseRebaseMerge(method); err != nil {
		return err
	}
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	_, err = c.MergeMergeRequest(ctx, pid, prNumber, gitlabclient.MergeMergeRequestParams{
		SquashSet:                 true,
		Squash:                    method == forge.MergeMethodSquash,
		MergeWhenPipelineSucceeds: true,
	})
	return mapMergeError(err)
}

// MergePullRequest merges a merge request synchronously. A 405/406 maps to
// forge.ErrPullRequestNotMergeable. The method maps per refuseRebaseMerge's
// doc (E93.2 / #4658).
func (f *Forge) MergePullRequest(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, prNumber int, method forge.MergeMethod) error {
	if err := refuseRebaseMerge(method); err != nil {
		return err
	}
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	_, err = c.MergeMergeRequest(ctx, pid, prNumber, gitlabclient.MergeMergeRequestParams{
		SquashSet: true,
		Squash:    method == forge.MergeMethodSquash,
	})
	return mapMergeError(err)
}

// refuseRebaseMerge is the adapter's merge-method guard (E93.2 / #4658).
// GitLab's merge API carries no merge method — only a squash boolean — so a
// per-request REBASE cannot be expressed: it is refused with
// forge.ErrMergeMethodUnsupported (and forge.ErrUnsupported) BEFORE any
// credential resolution or HTTP call. The server refuses a gitlab x rebase
// declaration before its merge-dispatch claim (forge.MergeMethodsForFamily),
// so this is defence in depth. Every other method sends an EXPLICIT squash
// (SquashSet): squash -> "squash": true; merge -> "squash": false, overriding
// an MR author's squash selection so the project's merge-method setting
// decides the commit shape.
func refuseRebaseMerge(method forge.MergeMethod) error {
	if method == forge.MergeMethodRebase {
		return fmt.Errorf("%w: %w: forge/gitlab: a merge request merge cannot request a rebase merge; the project's merge method setting governs; declare squash or merge",
			forge.ErrMergeMethodUnsupported, forge.ErrUnsupported)
	}
	return nil
}

// MergePullRequestAtHead merges a merge request SYNCHRONOUSLY with the source
// head pinned to expectedHeadSHA (forge.HeadPinnedMerger, ADR-093 D3 / E87.5).
// It never sets merge_when_pipeline_succeeds: a queued merge would wait on the
// pipeline while the base may move. GitLab answers 409 when sha differs from
// the source branch HEAD — mapped to forge.ErrMergeConflict; 405/406 map to
// forge.ErrPullRequestNotMergeable via mapMergeError. An empty expectedHeadSHA
// is refused before any credential or HTTP call.
func (f *Forge) MergePullRequestAtHead(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, prNumber int, method forge.MergeMethod, expectedHeadSHA string) error {
	if strings.TrimSpace(expectedHeadSHA) == "" {
		return errors.New("forge/gitlab: merge pull request at head: expected head sha required")
	}
	if err := refuseRebaseMerge(method); err != nil {
		return err
	}
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	_, err = c.MergeMergeRequest(ctx, pid, prNumber, gitlabclient.MergeMergeRequestParams{
		SquashSet: true,
		Squash:    method == forge.MergeMethodSquash,
		SHA:       expectedHeadSHA,
	})
	// 409 = sha does not match the source branch HEAD (the head moved after
	// verification). Mapped to forge.ErrMergeConflict, the head-pin contract's
	// sentinel; only this pinned path maps it, so the unpinned merges keep
	// their existing error shape.
	if apiStatus(err) == http.StatusConflict {
		return errors.Join(forge.ErrMergeConflict, err)
	}
	return mapMergeError(err)
}

// mapMergeError maps a merge-endpoint error: 405/406 → not-mergeable, else
// the base sentinel mapping. nil passes through.
func mapMergeError(err error) error {
	if err == nil {
		return nil
	}
	if s := apiStatus(err); s == http.StatusMethodNotAllowed || s == http.StatusNotAcceptable {
		return errors.Join(forge.ErrPullRequestNotMergeable, err)
	}
	return mapError(err)
}

// --- commit status ------------------------------------------------------

// CreateCheckRun publishes a commit status on p.HeadSHA. The
// CheckRunStatus/Conclusion pair is mapped onto GitLab's closed set of
// pipeline-status words (see checkState); the status identity (p.Name) is
// sent as the `name` parameter so it does not collapse to GitLab's default
// label. An unmappable status/conclusion fails closed with ErrValidation
// rather than posting an invalid state.
func (f *Forge) CreateCheckRun(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, p forge.CreateCheckRunParams) (*forge.CreateCheckRunResult, error) {
	state, err := checkState(p.Status, p.Conclusion)
	if err != nil {
		return nil, err
	}
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	// Prefer the summary as the human-facing description, falling back to
	// the title; GitLab carries a single free-text description field.
	desc := p.OutputSummary
	if desc == "" {
		desc = p.OutputTitle
	}
	st, err := c.SetCommitStatus(ctx, pid, p.HeadSHA, gitlabclient.SetCommitStatusParams{
		State:       state,
		Name:        p.Name,
		TargetURL:   p.DetailsURL,
		Description: desc,
	})
	if err != nil {
		return nil, mapError(err)
	}
	return &forge.CreateCheckRunResult{ID: int64(st.ID), HTMLURL: st.TargetURL}, nil
}

// checkState maps a Forge CheckRunStatus (+ Conclusion when completed) onto
// GitLab's closed pipeline-status set: pending, running, success, failed,
// canceled. It is total over the defined enum members — a queued/in_progress
// status maps directly; a completed status maps on its conclusion — and
// fails closed (ErrValidation) on an unknown status, or a completed status
// carrying an empty/unknown conclusion, rather than emitting an invalid
// GitLab state.
func checkState(status forge.CheckRunStatus, conclusion forge.CheckRunConclusion) (string, error) {
	switch status {
	case forge.CheckRunStatusQueued:
		return "pending", nil
	case forge.CheckRunStatusInProgress:
		return "running", nil
	case forge.CheckRunStatusCompleted:
		switch conclusion {
		case forge.CheckRunConclusionSuccess:
			return "success", nil
		case forge.CheckRunConclusionFailure:
			return "failed", nil
		case forge.CheckRunConclusionCancelled:
			return "canceled", nil
		// Non-failing terminal conclusions map to success so a required
		// status does not block: GitLab has no neutral/skipped state.
		case forge.CheckRunConclusionNeutral, forge.CheckRunConclusionSkipped:
			return "success", nil
		// A timeout or action-required outcome is a non-success terminal
		// state, mapped to failed.
		case forge.CheckRunConclusionTimedOut, forge.CheckRunConclusionActionRequired:
			return "failed", nil
		default:
			return "", fmt.Errorf("gitlab: CreateCheckRun: %w: completed status carries unmappable conclusion %q", forge.ErrValidation, conclusion)
		}
	default:
		return "", fmt.Errorf("gitlab: CreateCheckRun: %w: unmappable status %q", forge.ErrValidation, status)
	}
}

// --- pipelines ----------------------------------------------------------

// TriggerPipeline creates a GitLab CI/CD pipeline on ref, carrying vars as
// CI/CD variables. It is the thin wrapper the runnerbackend.GitLabCI dispatch
// backend (#1861) resolves through forge.Get("gitlab"): f.resolve parses the
// project id back out of the "gitlab:<id>" scope and authenticates, then
// gitlabclient.CreatePipeline issues the POST. This method is NOT part of the
// forge.Forge interface — it is a gitlab-specific extension the narrow
// runnerbackend.PipelineTrigger interface is satisfied by. It is dispatch-only:
// it never publishes a commit status (that stays auditcheckpublisher's job).
func (f *Forge) TriggerPipeline(ctx context.Context, scope forge.CredentialScope, ref string, vars []gitlabclient.PipelineVariable) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if _, err := c.CreatePipeline(ctx, pid, gitlabclient.CreatePipelineParams{Ref: ref, Variables: vars}); err != nil {
		return mapError(err)
	}
	return nil
}

// --- protection ---------------------------------------------------------

// GetBranchProtection reads a branch's classic protection. GitLab protection
// carries NO required-status-check contexts, so a present entry maps to an
// empty context list; a 404 (no protection configured) maps to
// forge.ErrNotFound, which the ADR-017 dispatcher treats as "no classic
// protection".
func (f *Forge) GetBranchProtection(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, branch string) (*forge.BranchProtection, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	if _, err := c.GetProtectedBranch(ctx, pid, branch); err != nil {
		return nil, mapError(err)
	}
	return &forge.BranchProtection{RequiredStatusCheckContexts: nil}, nil
}

// ListRulesetRequiredChecks returns (nil, nil): GitLab protected branches
// carry no required-status-check contexts, which the ADR-017 dispatcher
// treats as "no required checks".
func (*Forge) ListRulesetRequiredChecks(context.Context, forge.CredentialScope, forge.RepoRef, string) ([]forge.RulesetRequiredCheck, error) {
	return nil, nil
}

// --- diffs --------------------------------------------------------------

// CompareCommits returns the changed file paths for base...head. GitLab's
// compare with straight=false gives merge-base (three-dot) semantics
// matching the GitHub base...head contract.
func (f *Forge) CompareCommits(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, base, head string) ([]string, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	cmp, err := c.Compare(ctx, pid, base, head, false)
	if err != nil {
		return nil, mapError(err)
	}
	paths := make([]string, 0, len(cmp.Diffs))
	for i := range cmp.Diffs {
		paths = append(paths, changedPath(&cmp.Diffs[i]))
	}
	return paths, nil
}

// ComparePatch returns the unified diff + changed-file list for base...head,
// reconstructing a git-style patch: each changed file's GitLab hunk body is
// prefixed with a synthetic `diff --git a/<old> b/<new>` header so a
// downstream content reviewer reads it as an ordinary git diff — mirroring
// the GitHub ComparePatchResult contract. A `renamed_file` entry's
// `old_path` becomes ComparePatchFile.PreviousPath (the rename source). A
// GitLab compare_timeout is surfaced as Truncated (not an error).
func (f *Forge) ComparePatch(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, base, head string) (*forge.ComparePatchResult, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	cmp, err := c.Compare(ctx, pid, base, head, false)
	if err != nil {
		return nil, mapError(err)
	}

	res := &forge.ComparePatchResult{}
	if cmp.Commit != nil {
		res.HeadSHA = cmp.Commit.ID
	}
	// A missing timeout flag cannot establish a complete comparison.
	res.FilesComplete = cmp.CompareTimeout != nil && !*cmp.CompareTimeout &&
		cmp.Diffs != nil && len(cmp.Diffs) < cmp.DiffFileLimit
	var patch strings.Builder
	res.Files = make([]forge.ComparePatchFile, 0, len(cmp.Diffs))
	for i := range cmp.Diffs {
		d := &cmp.Diffs[i]
		file := forge.ComparePatchFile{
			Path:   changedPath(d),
			Status: diffStatus(d),
		}
		// Even a legitimate bodyless rename is indistinguishable from
		// an omitted diff. Keep all reported rows and any visible hunks.
		if strings.TrimSpace(file.Path) == "" || d.Collapsed || d.TooLarge || d.Diff == "" {
			res.FilesComplete = false
		}
		// A renamed_file entry's old_path is the rename SOURCE; on every
		// other entry old_path equals new_path (or is the deletion's only
		// path) and is not a previous path.
		if d.RenamedFile {
			file.PreviousPath = d.OldPath
		}
		res.Files = append(res.Files, file)
		if d.Diff != "" {
			fmt.Fprintf(&patch, "diff --git a/%s b/%s\n", d.OldPath, d.NewPath)
			patch.WriteString(d.Diff)
			if !strings.HasSuffix(d.Diff, "\n") {
				patch.WriteByte('\n')
			}
		}
	}
	res.Patch = patch.String()
	if cmp.CompareTimeout != nil && *cmp.CompareTimeout {
		res.Truncated = true
		res.TruncationReason = "gitlab compare_timeout: the diff was capped server-side"
	}
	return res, nil
}

// --- files --------------------------------------------------------------

// FetchFile implements forge.FileFetcher: it reads one file from repo at
// ref via the Repository Files API. Unlike the scope-parsing Forge methods
// it addresses the project by repo's namespaced path — its consumer (the
// per-repo conventions loader, #2022) holds a deployment-level credential
// scope that need not carry a "gitlab:<id>" project ref, and GitLab
// accepts the URL-encoded path wherever it accepts the numeric id. The
// scope still selects the credential via the provider. An empty ref
// becomes HEAD — the explicit ref the Repository Files API requires — and
// a 404 maps to forge.ErrNotFound.
func (f *Forge) FetchFile(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, path, ref string) (*forge.FileContent, error) {
	token, err := f.provider.Token(ctx, scope)
	if err != nil {
		return nil, err
	}
	if ref == "" {
		ref = "HEAD"
	}
	// FetchFile carries a scope, so it routes per-installation on the scope's
	// installation ref (fail-closed on resolver fault / disallowed host / bad
	// scheme); a deployment-level scope with an empty ref keeps the default.
	c, err := f.factory.Client(ctx, scope.Ref(), token)
	if err != nil {
		return nil, err
	}
	file, err := c.GetFile(ctx, repo.String(), path, ref)
	if err != nil {
		return nil, mapError(err)
	}
	return &forge.FileContent{Path: file.FilePath, Content: file.Content, SHA: file.BlobID}, nil
}

// --- forge.CIRequirementReader (E45.55 / #3490) -------------------------

// ReadCIRequirement implements forge.CIRequirementReader: it reads the
// project's two merge-requirement settings from GET /projects/:id and maps
// them onto the forge-neutral CIRequirement. The project is the scope's
// "gitlab:<id>" — repo is ignored, as on every other scope-taking method,
// because the scope already names the project authoritatively. Errors map
// through mapError (404 → ErrNotFound, 401/403 → ErrForbidden).
func (f *Forge) ReadCIRequirement(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef) (*forge.CIRequirement, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	pi, err := c.GetProjectByID(ctx, pid)
	if err != nil {
		return nil, mapError(err)
	}
	return &forge.CIRequirement{
		PipelineMustSucceed:  pi.OnlyAllowMergeIfPipelineSucceeds,
		AllowSkippedPipeline: pi.AllowMergeOnSkippedPipeline,
	}, nil
}

// --- forge.MergeProtectionReader (E45.66 / #3580) -----------------------

// ReadMergeProtection implements forge.MergeProtectionReader for the scope's
// "gitlab:<id>" project (repo is ignored, as on every other scope-taking
// method — the scope already names the project authoritatively).
//
// ORDER IS LOAD-BEARING. The project read (GET /projects/:id) comes FIRST,
// so a project the credential cannot see is a real failure — 404 →
// ErrNotFound, 401/403 → ErrForbidden — and never an "unprotected" verdict;
// it also resolves an empty branch to the project's real default branch (an
// empty default branch is ErrNotFound: an empty repository has nothing to
// protect). Only THEN is the rule list read (GET
// /projects/:id/protected_branches, paged to exhaustion), and only an
// AUTHORITATIVE list with no rule matching the branch means Protected:false.
// The list endpoint needs at least the Maintainer role, so a 403 there maps
// to ErrForbidden — the consumer renders `unknown`, never "unprotected".
//
// Matching follows GitLab's semantics: every rule that covers the branch —
// the exact-name rule and any `*` wildcard rule
// (https://docs.gitlab.com/user/project/repository/branches/protected/#use-wildcard-rules)
// — applies, and GitLab enforces the MOST PERMISSIVE of them. So the result
// names every matched rule (exact first, then wildcards in API order) and
// reports the UNION of their push/merge access levels (deduplicated by
// level, ascending so the most permissive level is first) with
// AllowForcePush OR'd across them. See protectedBranchRules.
func (f *Forge) ReadMergeProtection(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, branch string) (*forge.MergeProtection, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	pi, err := c.GetProjectByID(ctx, pid)
	if err != nil {
		return nil, mapError(err)
	}
	if branch == "" {
		branch = pi.DefaultBranch
	}
	if branch == "" {
		return nil, fmt.Errorf("gitlab: ReadMergeProtection: %w: project %d carries no default branch", forge.ErrNotFound, pid)
	}
	rules, err := c.ListProtectedBranches(ctx, pid)
	if err != nil {
		return nil, mapError(err)
	}

	matched := protectedBranchRules(rules, branch)
	out := &forge.MergeProtection{
		Branch:                    branch,
		Protected:                 len(matched) > 0,
		PipelineMustSucceed:       pi.OnlyAllowMergeIfPipelineSucceeds,
		AllowSkippedPipeline:      pi.AllowMergeOnSkippedPipeline,
		DiscussionsMustBeResolved: pi.OnlyAllowMergeIfAllDiscussionsAreResolved,
	}
	for i := range matched {
		r := &matched[i]
		out.MatchedRules = append(out.MatchedRules, r.Name)
		out.AllowForcePush = out.AllowForcePush || r.AllowForcePush
		out.PushAccessLevels = unionAccessLevels(out.PushAccessLevels, r.PushAccessLevels)
		out.MergeAccessLevels = unionAccessLevels(out.MergeAccessLevels, r.MergeAccessLevels)
	}
	return out, nil
}

// protectedBranchRules returns EVERY rule covering branch: the exact-name
// rule(s) first, then each `*`-bearing rule whose glob matches, in API
// order. GitLab applies the most permissive of all matching rules, so a
// single first-match pick would misreport the effective protection. An
// empty result means no rule covers the branch.
func protectedBranchRules(rules []gitlabclient.ProtectedBranch, branch string) []gitlabclient.ProtectedBranch {
	var out []gitlabclient.ProtectedBranch
	for _, r := range rules {
		if r.Name == branch {
			out = append(out, r)
		}
	}
	for _, r := range rules {
		if strings.Contains(r.Name, "*") && wildcardMatch(r.Name, branch) {
			out = append(out, r)
		}
	}
	return out
}

// wildcardMatch reports whether name matches a GitLab protected-branch
// wildcard pattern, where `*` (the only metacharacter GitLab documents)
// matches any run of characters — INCLUDING `/`, a deliberate choice since
// GitLab does not document `/` as special; path.Match would stop at it.
func wildcardMatch(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	last := parts[len(parts)-1]
	if !strings.HasSuffix(name, last) {
		return false
	}
	name = name[:len(name)-len(last)]
	for _, mid := range parts[1 : len(parts)-1] {
		idx := strings.Index(name, mid)
		if idx < 0 {
			return false
		}
		name = name[idx+len(mid):]
	}
	return true
}

// unionAccessLevels folds add into acc, deduplicating by numeric level
// (the first-seen description wins) and keeping the result sorted
// ascending so the lowest — most permissive — level is first.
func unionAccessLevels(acc []forge.AccessLevel, add []gitlabclient.BranchAccessLevel) []forge.AccessLevel {
	for _, a := range add {
		dup := false
		for _, have := range acc {
			if have.Level == a.AccessLevel {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		acc = append(acc, forge.AccessLevel{Level: a.AccessLevel, Description: a.AccessLevelDescription})
	}
	sort.Slice(acc, func(i, j int) bool { return acc[i].Level < acc[j].Level })
	return acc
}

// --- forge.IssueOperations (E50.17 / #2900) -----------------------------

// GitLab's issue lifecycle words and the state_event verbs that move
// between them (https://docs.gitlab.com/ee/api/issues.html#edit-issue).
const (
	gitlabIssueStateOpened = "opened"
	gitlabIssueStateClosed = "closed"
	gitlabStateEventClose  = "close"
	gitlabStateEventReopen = "reopen"
)

// FetchIssue reads an issue by its project-scoped iid and NORMALIZES its
// state onto the forge-neutral vocabulary: GitLab's "opened" becomes
// "open", "closed" stays "closed", and any other value passes through
// unchanged. Without the normalization the watcher's already-closed
// short-circuit (which compares against "closed") would still work, but a
// consumer comparing against "open" would silently never match — and the
// failure mode of a missed match is a duplicate comment, not an error.
//
// StateReason is left EMPTY on purpose: GitLab's issue object has no
// state_reason field, so there is nothing to carry and fabricating
// "completed" for every closed issue would turn the watcher's
// not-planned gate into a lie. This is a named gap, documented in the
// forge README.
func (f *Forge) FetchIssue(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int) (*forge.Issue, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	is, err := c.GetIssue(ctx, pid, number)
	if err != nil {
		return nil, mapError(err)
	}
	return &forge.Issue{
		Number:  is.IID,
		Title:   is.Title,
		Body:    is.Description,
		State:   normalizeIssueState(is.State),
		Labels:  is.Labels,
		HTMLURL: is.WebURL,
	}, nil
}

// normalizeIssueState maps GitLab's native issue state onto the
// forge-neutral "open"|"closed" words, passing an unrecognized value
// through so a consumer sees it rather than a guessed mapping.
func normalizeIssueState(s string) string {
	switch s {
	case gitlabIssueStateOpened:
		return "open"
	case gitlabIssueStateClosed:
		return "closed"
	default:
		return s
	}
}

// FetchIssueComments lists the issue's notes, paged to exhaustion by the
// client, and maps them onto forge.IssueComment. GitLab `system` notes
// (label/milestone activity) are INCLUDED: they never carry a Fishhawk
// marker, so filtering them would add a branch with no behavioral effect.
func (f *Forge) FetchIssueComments(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int) ([]forge.IssueComment, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return nil, err
	}
	notes, err := c.ListIssueNotes(ctx, pid, number)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]forge.IssueComment, 0, len(notes))
	for _, n := range notes {
		out = append(out, forge.IssueComment{ID: n.ID, Author: n.Author, Body: n.Body, CreatedAt: n.CreatedAt})
	}
	return out, nil
}

// PostIssueComment posts body as a new note on the issue.
func (f *Forge) PostIssueComment(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int, body string) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if _, err := c.CreateIssueNote(ctx, pid, number, body); err != nil {
		return mapError(err)
	}
	return nil
}

// --- forge.IssueCommentEditor (E45.52 / #3481) --------------------------

// PostIssueCommentWithID posts body as a new note on the issue and returns
// the note id GitLab assigned, so the notifier's living anchor can address
// it through EditIssueComment later. Same CreateIssueNote delegation as
// PostIssueComment; the RepoRef is ignored because the scope's numeric
// project id addresses the project.
func (f *Forge) PostIssueCommentWithID(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int, body string) (int64, error) {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return 0, err
	}
	n, err := c.CreateIssueNote(ctx, pid, number, body)
	if err != nil {
		return 0, mapError(err)
	}
	return n.ID, nil
}

// EditIssueComment rewrites note commentID on issue number in place via
// PUT /projects/:id/issues/:iid/notes/:note_id. The issue number is
// load-bearing here, not ceremony: GitLab's note endpoints are issue-scoped
// and there is no note-id-only edit route. A 404 (the note was deleted)
// maps to forge.ErrNotFound through mapError — the sentinel the notifier's
// deleted-comment fallback keys on to create a fresh anchor.
func (f *Forge) EditIssueComment(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int, commentID int64, body string) error {
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if _, err := c.UpdateIssueNote(ctx, pid, number, commentID, body); err != nil {
		return mapError(err)
	}
	return nil
}

// SetIssueState translates the forge-neutral target state onto GitLab's
// state_event verb — "closed" -> "close", "open" -> "reopen" — because the
// edit-issue endpoint changes state only through state_event, never by
// writing `state` directly. A nil State, or a State that is neither word,
// is refused with forge.ErrValidation BEFORE any HTTP call. u.StateReason
// is IGNORED per the interface's best-effort contract: GitLab has no
// state_reason concept, so the state change is recorded and the reason is
// dropped rather than the call failing.
func (f *Forge) SetIssueState(ctx context.Context, scope forge.CredentialScope, _ forge.RepoRef, number int, u forge.IssueStateUpdate) error {
	event, err := issueStateEvent(u.State)
	if err != nil {
		return err
	}
	c, pid, err := f.resolve(ctx, scope)
	if err != nil {
		return err
	}
	if _, err := c.UpdateIssue(ctx, pid, number, gitlabclient.UpdateIssueParams{StateEvent: event}); err != nil {
		return mapError(err)
	}
	return nil
}

// issueStateEvent maps a forge-neutral target state onto GitLab's
// state_event verb, refusing (ErrValidation) an absent or unknown state.
func issueStateEvent(state *string) (string, error) {
	if state == nil {
		return "", fmt.Errorf("%w: set issue state requires a target state", forge.ErrValidation)
	}
	switch *state {
	case "closed":
		return gitlabStateEventClose, nil
	case "open":
		return gitlabStateEventReopen, nil
	default:
		return "", fmt.Errorf("%w: set issue state: unknown target state %q (want \"open\" or \"closed\")", forge.ErrValidation, *state)
	}
}

// changedPath returns the path a compare diff entry reports as changed — the
// new path, except for a deletion where only the old path exists.
func changedPath(d *gitlabclient.CompareDiff) string {
	if d.DeletedFile && d.NewPath == "" {
		return d.OldPath
	}
	return d.NewPath
}

// diffStatus maps a GitLab compare diff entry onto the GitHub-shaped status
// word the ComparePatchResult contract uses.
func diffStatus(d *gitlabclient.CompareDiff) string {
	switch {
	case d.NewFile:
		return "added"
	case d.DeletedFile:
		return "removed"
	case d.RenamedFile:
		return "renamed"
	default:
		return "modified"
	}
}

// mergeRequestToPR maps a GitLab merge request onto the forge PullRequest
// vocabulary: State collapses GitLab's lifecycle word to open|closed, Merged
// is derived from state=="merged", and the source/target branches become
// Head/BaseRef.
//
// It also carries the merge evidence (E64.32 / #3136): MergedAt and
// MergeCommitSHA are STRAIGHT PASS-THROUGHS of the MR payload — never derived
// from State — so a merged-but-not-yet-populated MR stays UNKNOWN (nil MergedAt,
// empty SHA) rather than being synthesised into a merge the payload does not
// yet report. The record-merge-observation verb refuses on those zero values.
func mergeRequestToPR(mr *gitlabclient.MergeRequest) *forge.PullRequest {
	state := "closed"
	if mr.State == "opened" {
		state = "open"
	}
	// The merger (#4132): merge_user, else the deprecated merged_by. Gated on
	// the merged state because merge_user names the auto-merge setter on a
	// still-open MR, which is not a merger.
	mergedBy := ""
	if mr.State == "merged" {
		if mr.MergeUser != nil {
			mergedBy = mr.MergeUser.Username
		}
		if mergedBy == "" && mr.MergedBy != nil {
			mergedBy = mr.MergedBy.Username
		}
	}
	return &forge.PullRequest{
		HeadSHA:        mr.SHA,
		State:          state,
		Merged:         mr.State == "merged",
		BaseRef:        mr.TargetBranch,
		HeadRef:        mr.SourceBranch,
		Number:         mr.IID,
		HTMLURL:        mr.WebURL,
		Body:           mr.Description,
		MergedAt:       mr.MergedAt,
		MergeCommitSHA: mr.MergeCommitSHA,
		MergedBy:       mergedBy,
	}
}
