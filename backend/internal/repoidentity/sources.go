package repoidentity

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	"github.com/kuhlman-labs/fishhawk/backend/internal/gitlabclient"
)

// Visibility can refute uniqueness, but only Proven supplies current
// membership. Neither implies a historical window or permission to adopt.
// Failure denotes incomplete evidence. Reason is ordinary unresolved residue.
type sourceFact struct {
	Identity        identityKey
	Conflict        identityKey // contradictory reads can only disqualify this identity
	Discovered      bool        // positive App discovery without a repository ID
	DisplayName     string
	CreatedAt       time.Time
	Proven          bool
	Reason, Failure string
}

type scopeEvidence struct {
	sourceRoute
	Failure string                // blocks every dependent name
	Listed  map[string]sourceFact // complete first pass, keyed by D2 fold
	ByName  map[string]sourceFact // only names requested in this partition
}

func (r sourceRoute) relevant(h rowHints) bool {
	return h.Reason == "" && (h.Provider == "" || h.Provider == r.Provider) &&
		(h.Scope.IsZero() || h.Scope == r.Scope) &&
		(h.AccountID == nil || sameUUID(h.AccountID, r.AccountID))
}

func validSourceName(provider, name string) bool {
	if !strings.Contains(name, "/") || (provider == "github" && strings.Count(name, "/") != 1) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." || strings.TrimSpace(part) != part ||
			!utf8.ValidString(part) || strings.ContainsAny(part, "\\%") || strings.IndexFunc(part, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

// Select the whole lookup set before seeing any results. Keep one original
// spelling per fold and credential, independent of inventory order.
func (r sourceRoute) names(rows []observation) map[string]string {
	names := make(map[string]string)
	for _, row := range rows {
		if !r.relevant(row.effectiveHints()) || !validSourceName(r.Provider, *row.Repo) {
			continue
		}
		name := *row.Repo
		key := foldName(name)
		if prev, ok := names[key]; !ok || name < prev {
			names[key] = name
		}
	}
	return names
}

type sourcePass struct {
	scopeEvidence
	names   map[string]string
	clients backfillClients
	lab     *gitlabclient.Client
}

// collectSources runs outside the inventory transaction. The final check is
// mandatory for previews too. No evidence escapes a failed snapshot recheck.
func collectSources(ctx context.Context, c SourceConfig, snap inventory, check func(context.Context, registrations) error) ([]scopeEvidence, error) {
	routes, err := freezeRoutes(c, snap)
	if err != nil {
		return nil, err
	}
	passes := make([]sourcePass, len(routes))
	for i, r := range routes {
		p := &passes[i]
		p.sourceRoute, p.names = r, r.names(snap.Rows)
		p.clients = newBackfillClients(c, r)
		p.Listed = make(map[string]sourceFact)
		p.ByName = make(map[string]sourceFact)
	}
	for i := range passes {
		p := &passes[i]
		p.Failure = p.list(ctx, c)
	}
	// All GitLab routes use the deployment token. Share raw path reads
	// within one endpoint, never the registration's ownership proof.
	labReads := make(map[[2]string]sourceFact)
	out := make([]scopeEvidence, len(passes))
	for i := range passes {
		p := &passes[i]
		if p.Failure == "" {
			for _, fold := range slices.Sorted(maps.Keys(p.names)) {
				p.ByName[fold] = p.lookup(ctx, fold, labReads)
			}
		}
		out[i] = p.scopeEvidence
	}
	if err := check(ctx, snap.registrations); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *sourcePass) list(ctx context.Context, c SourceConfig) string {
	switch {
	case p.problem != nil:
		return p.problem.Error()
	case p.Provider == "github" && c.GitHubSigner == nil, p.Provider == "gitlab" && c.GitLabToken == "":
		return "missing credentials"
	}
	if p.Provider == "github" {
		if !p.Scope.IsZero() {
			all, err := p.clients.rest.ListInstallationRepositories(ctx, p.Scope, 50)
			if err != nil {
				return sourceFailure(err)
			}
			for _, item := range all {
				f := p.fact(item.ID, item.FullName, item.CreatedAt)
				f.Proven = true
				p.Listed[foldName(f.DisplayName)] = f
			}
		}
		return ""
	}
	lab, err := p.clients.lab.Client(ctx, p.Scope.Ref(), c.GitLabToken)
	if err != nil {
		return "unsafe installation route"
	}
	p.lab = lab
	if !p.Scope.IsZero() {
		item, err := lab.GetProjectIdentityByID(ctx, p.projectID)
		if err != nil {
			return sourceFailure(err)
		}
		f := p.fact(item.ID, item.PathWithNamespace, item.CreatedAt)
		if account.ValidateGitLabProjectPath(p.accountKey, p.projectPath) != nil || p.projectPath != f.DisplayName {
			f.Reason = "unproven project registration"
		} else {
			f.Proven = true
		}
		p.Listed[foldName(f.DisplayName)] = f
	}
	return ""
}

func (r sourceRoute) fact(id int64, name string, created time.Time) sourceFact {
	return sourceFact{Identity: identityKey{r.Provider, r.Host, strconv.FormatInt(id, 10)}, DisplayName: name, CreatedAt: created}
}

func (f sourceFact) agrees(other sourceFact) bool {
	return f.Identity == other.Identity && f.DisplayName == other.DisplayName && f.CreatedAt.Equal(other.CreatedAt)
}

func (p *sourcePass) lookup(ctx context.Context, fold string, labReads map[[2]string]sourceFact) sourceFact {
	name := p.names[fold]
	if p.Provider == "github" {
		if hit, ok := p.Listed[fold]; ok {
			return hit
		}
		return p.githubLookup(ctx, name)
	}
	key := [2]string{p.root, fold}
	f, ok := labReads[key]
	if !ok {
		f = p.gitlabLookup(ctx, name)
		labReads[key] = f
	}
	if f.Identity == (identityKey{}) {
		return f
	}
	for _, registered := range p.Listed { // at most one GitLab project
		if registered.agrees(f) {
			return registered
		}
		if registered.Identity == f.Identity || foldName(registered.DisplayName) == foldName(f.DisplayName) {
			return sourceFact{Failure: "inconsistent registered project"}
		}
	}
	f.Reason = "visible only"
	return f
}

func repoRef(name string) forge.RepoRef {
	owner, repo, _ := strings.Cut(name, "/")
	return forge.RepoRef{Owner: owner, Name: repo}
}

func (p *sourcePass) githubLookup(ctx context.Context, name string) sourceFact {
	if p.Scope.IsZero() {
		// All known installations at this endpoint would already have a
		// pass. A discovery result cannot start a mint or create a route.
		_, err := p.clients.app.GetRepositoryInstallation(ctx, p.Scope, repoRef(name))
		if err != nil {
			return membershipRefusal(sourceFact{}, err)
		}
		return sourceFact{Discovered: true, Reason: "unknown installation"}
	}
	item, err := p.clients.rest.LookupRepositoryIdentity(ctx, p.Scope, repoRef(name))
	if errors.Is(err, forge.ErrNotFound) {
		return sourceFact{Reason: "not found or invisible"}
	}
	if err != nil {
		return sourceFact{Failure: sourceFailure(err)}
	}
	f := p.fact(item.ID, item.FullName, item.CreatedAt)
	_, err = p.clients.app.GetRepositoryInstallation(ctx, p.Scope, repoRef(item.FullName))
	if err != nil {
		return membershipRefusal(f, err)
	}
	fresh, err := p.clients.rest.GetRepositoryByID(ctx, p.Scope, item.ID)
	if err != nil {
		return sourceFact{Failure: sourceFailure(err)}
	}
	if !f.agrees(p.fact(fresh.ID, fresh.FullName, fresh.CreatedAt)) {
		return sourceFact{Conflict: f.Identity, Failure: "inconsistent repository identity"}
	}
	f.Proven = true
	return f
}

func membershipRefusal(f sourceFact, err error) sourceFact {
	switch {
	case errors.Is(err, forge.ErrNotInstalled):
		f.Reason = "unproven installation"
	case err.Error() == "githubclient: membership mismatch":
		f.Reason = "different installation"
	default:
		f.Failure = sourceFailure(err)
	}
	return f
}

func (p *sourcePass) gitlabLookup(ctx context.Context, name string) sourceFact {
	item, err := p.lab.LookupProjectIdentity(ctx, name)
	if err != nil {
		var api *gitlabclient.APIError
		if errors.As(err, &api) && api.StatusCode == 404 && api.Op == "project identity by path" {
			return sourceFact{Reason: "not found or invisible"}
		}
		return sourceFact{Failure: sourceFailure(err)}
	}
	f := p.fact(item.ID, item.PathWithNamespace, item.CreatedAt)
	fresh, err := p.lab.GetProjectIdentityByID(ctx, item.ID)
	if err != nil {
		return sourceFact{Failure: sourceFailure(err)}
	}
	if !f.agrees(p.fact(fresh.ID, fresh.PathWithNamespace, fresh.CreatedAt)) {
		return sourceFact{Failure: "inconsistent project identity"}
	}
	return f
}

// The concrete clients expose some statuses only as formatted errors.
// Never forward an upstream message, URL, token or response excerpt.
func sourceFailure(err error) string {
	var api *gitlabclient.APIError
	var transport *url.Error
	msg := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, forge.ErrForbidden), errors.Is(err, githubapp.ErrUnauthorized):
		return "authorization denied"
	case errors.Is(err, forge.ErrNotFound), errors.Is(err, githubapp.ErrInstallationNotFound):
		return "required resource missing"
	case errors.As(err, &api):
		switch api.StatusCode {
		case 401, 403:
			return "authorization denied"
		case 404:
			return "required resource missing"
		}
		return "forge error"
	case strings.HasPrefix(msg, "githubclient: repository listing truncated"):
		return "listing truncated"
	case strings.HasPrefix(msg, "githubclient: missing move target"):
		return "required resource missing"
	case strings.HasPrefix(msg, "githubclient: get token: githubapp: 403:"):
		return "authorization denied"
	case strings.HasPrefix(msg, "githubclient: repository identity: 5"), strings.HasPrefix(msg, "githubclient: get token: githubapp: 5"):
		return "forge error"
	case strings.HasPrefix(msg, "githubclient: identity host outside allowlist"), strings.HasPrefix(msg, "githubclient: get token: githubapp: installation base url host not in configured allowlist"),
		strings.Contains(msg, "gitlabclient: refusing redirect target"), strings.Contains(msg, "gitlabclient: forbidden identity userinfo"),
		strings.HasPrefix(msg, "githubclient: repository identity: 3"), strings.HasPrefix(msg, "githubclient: get token: githubapp: 3"),
		strings.HasPrefix(msg, "githubclient: invalid numeric repository move"):
		return "unsafe installation route"
	case errors.As(err, &transport):
		return "transport failure"
	default:
		return "malformed response"
	}
}
