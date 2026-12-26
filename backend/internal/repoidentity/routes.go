package repoidentity

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/gitlabclient"
)

// SourceConfig supplies offline credentials and deployment defaults. Only
// installation overrides are subject to the provider-specific host lists.
type SourceConfig struct {
	GitHubSigner               *githubapp.Signer
	GitHubAPIBase              string
	GitHubAllowedHosts         []string
	GitLabBaseURL, GitLabToken string
	GitLabAllowedHosts         []string
	Transport                  http.RoundTripper
}

func (c SourceConfig) githubBase() string {
	if c.GitHubAPIBase == "" {
		return githubapp.DefaultGitHubAPIBase
	}
	return c.GitHubAPIBase
}

var (
	errUnsafeBase = errors.New("unsafe repository API base")
	errResidency  = errors.New("unsupported GitHub residency authority")
	errRegistry   = errors.New("invalid or noncanonical installation registration")
)

// Endpoint preserves the snapshot spelling for the transaction recheck.
// root is the validated request prefix, host the D1 identity authority.
type sourceRoute struct {
	Provider, Endpoint, Host string
	Scope                    forge.CredentialScope
	AccountID                *uuid.UUID
	accountKey, projectPath  string
	projectID                int64
	root                     string
	override                 bool
	problem                  error
}

func identityEndpoint(provider, base string) (host, root string, err error) {
	if account.ValidateResolvedBaseURL(base) != nil {
		return "", "", errUnsafeBase
	}
	u, _ := url.Parse(base) // parsed by ValidateResolvedBaseURL above
	if u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || strings.Contains(u.Path, "//") ||
		strings.ContainsAny(base, "?#%\\") || u.EscapedPath() != u.Path ||
		(u.Path != "" && u.Path != "/" && path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/")) {
		return "", "", errUnsafeBase
	}
	if port := u.Port(); port != "" {
		n, _ := strconv.ParseUint(port, 10, 16)
		if n == 0 || strconv.FormatUint(n, 10) != port {
			return "", "", errUnsafeBase
		}
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimSuffix(u.Path, "/")
	host, root = u.Host, u.String()
	if provider == "github" {
		dns := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if strings.HasPrefix(dns, "api.") && strings.HasSuffix(dns, ".ghe.com") {
			return "", "", errResidency
		}
		if host == "api.github.com" {
			host = "github.com"
		}
	}
	return host, root, nil
}

func (c SourceConfig) route(provider string, scope forge.CredentialScope, override *string) sourceRoute {
	base := c.githubBase()
	if provider == "gitlab" {
		base = c.GitLabBaseURL
	}
	if override != nil {
		base = *override
	}
	r := sourceRoute{Provider: provider, Scope: scope, Endpoint: base, override: override != nil}
	if base != "" || override != nil {
		r.Host, r.root, r.problem = identityEndpoint(provider, base)
	}
	return r
}

// Validate the entire registry before allocating any token cache. In
// particular, a registration for "07" must never alias a local scope "7".
func freezeRoutes(c SourceConfig, snap inventory) ([]sourceRoute, error) {
	if (c.GitLabBaseURL == "") != (c.GitLabToken == "") || strings.TrimSpace(c.GitLabToken) != c.GitLabToken {
		return nil, errors.New("incomplete GitLab configuration")
	}
	accounts := make(map[uuid.UUID]string)
	for _, a := range snap.Accounts {
		accounts[a.ID] = a.AccountKey
	}
	var routes []sourceRoute
	known := make(map[forge.CredentialScope]bool)
	for _, i := range snap.Installations {
		ref := i.InstallationRef
		digits := strings.TrimPrefix(ref, "gitlab:")
		n, _ := strconv.ParseInt(digits, 10, 64)
		if account.ValidateInstallationRef(i.Provider, ref) != nil || strconv.FormatInt(n, 10) != digits {
			return nil, errRegistry
		}
		r := c.route(i.Provider, forge.FromRef(ref), i.ForgeBaseUrl)
		r.AccountID, r.accountKey = &i.AccountID, accounts[i.AccountID]
		if i.Provider == "gitlab" {
			r.projectID = n
		}
		if i.ProjectPath != nil {
			r.projectPath = *i.ProjectPath
		}
		routes = append(routes, r)
		known[r.Scope] = true
	}
	for _, row := range snap.Rows {
		h := row.effectiveHints()
		if h.Provider == "github" && h.AccountID == nil && !h.Scope.IsZero() && !known[h.Scope] {
			routes = append(routes, c.route("github", h.Scope, nil))
			known[h.Scope] = true
		}
	}

	// A deployment credential contributes visibility, never a new
	// installation. Existing scopes on that same API already cover it.
	for _, provider := range []string{"github", "gitlab"} {
		r := c.route(provider, forge.CredentialScope{}, nil)
		if r.problem != nil {
			return nil, r.problem
		}
		if (provider == "github" && c.GitHubSigner == nil) || (provider == "gitlab" && c.GitLabToken == "") {
			continue
		}
		if !slices.ContainsFunc(routes, func(other sourceRoute) bool {
			return other.Provider == provider && other.root == r.root
		}) {
			routes = append(routes, r)
		}
	}

	roots := make(map[[2]string]string)
	for _, r := range routes {
		if r.problem != nil || r.Host == "" {
			continue // isolated unavailable installation
		}
		key := [2]string{r.Provider, r.Host}
		if prev, ok := roots[key]; ok && prev != r.root {
			return nil, errors.New("ambiguous API roots for repository authority")
		}
		roots[key] = r.root
	}
	slices.SortFunc(routes, func(a, b sourceRoute) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Scope.Ref(), b.Scope.Ref()))
	})
	return routes, nil
}

// No lookup against a mutable registry. The clients use an empty override
// for a deployment default and independently enforce their own allowlists.
func (r sourceRoute) resolve(_ context.Context, ref string) (string, error) {
	switch {
	case ref != r.Scope.Ref():
		return "", errors.New("unexpected credential scope")
	case r.problem != nil:
		return "", r.problem
	case r.override:
		return r.root, nil
	default:
		return "", nil
	}
}

type backfillClients struct {
	mint      *githubapp.Client
	rest, app *githubclient.Client
	lab       *gitlabclient.Factory
}

func newBackfillClients(c SourceConfig, r sourceRoute) backfillClients {
	client := func() *http.Client {
		return &http.Client{
			Transport: c.Transport, Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if r.Provider == "gitlab" {
		return backfillClients{lab: gitlabclient.NewFactory(r.root,
			gitlabclient.WithFactoryResolveBaseURL(r.resolve),
			gitlabclient.WithFactoryAllowedInstallationHosts(slices.Clone(c.GitLabAllowedHosts)),
			gitlabclient.WithFactoryHTTPClient(client()))}
	}
	mint := githubapp.NewClient(c.GitHubSigner)
	mint.BaseURL, mint.HTTP = r.root, client()
	mint.ResolveBaseURL = r.resolve
	mint.AllowedInstallationHosts = slices.Clone(c.GitHubAllowedHosts)
	tokens := githubapp.NewCachedProvider(mint)
	api := func() *githubclient.Client {
		g := githubclient.NewWithSigner(tokens, c.GitHubSigner)
		g.BaseURL, g.HTTP = r.root, client()
		g.ResolveBaseURL = r.resolve
		g.AllowedInstallationHosts = slices.Clone(c.GitHubAllowedHosts)
		return g
	}
	return backfillClients{mint: mint, rest: api(), app: api()}
}
