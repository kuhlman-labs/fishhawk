package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// OAuthOption configures one GitHub or GitLab web OAuth client.
type OAuthOption struct {
	transport http.RoundTripper
}

// WithOAuthTransport routes a client's requests through transport. Tests can
// serve the configured authorities locally without changing process defaults.
func WithOAuthTransport(transport http.RoundTripper) OAuthOption {
	return OAuthOption{transport: transport}
}

func newOAuthClient(options []OAuthOption) *http.Client {
	client := &http.Client{Timeout: 30 * time.Second}
	for _, option := range options {
		client.Transport = option.transport
	}
	return client
}

// OAuthExchange keeps a callback's access token paired with its issuing
// client and the outcome of the token request. Keep it request-local.
type OAuthExchange struct {
	token        string
	client       *http.Client
	provider     string
	authorizeURL string
	tokenURL     string
	direct       bool
}

// AccessToken returns the user token for the membership check.
func (e OAuthExchange) AccessToken() string { return e.token }

// Observe each RoundTrip on a private client copy. This leaves CheckRedirect
// (including the standard hop limit) intact even on a return to the first URL.
type oauthHops struct {
	http.RoundTripper
	count int
}

func (h *oauthHops) RoundTrip(req *http.Request) (*http.Response, error) {
	h.count++
	return h.RoundTripper.RoundTrip(req)
}

func observeOAuth(client *http.Client) (*http.Client, *oauthHops) {
	c := *client
	hops := &oauthHops{RoundTripper: c.Transport}
	if hops.RoundTripper == nil {
		hops.RoundTripper = http.DefaultTransport
	}
	c.Transport = hops
	return &c, hops
}

// grantEndpoint uses IdentityEndpoint's syntax checks even on HTTP deployments.
// Keep the real scheme in the origin so HTTP can never qualify as proof.
func grantEndpoint(provider, raw string) (host, origin string, err error) {
	scheme, rest, _ := strings.Cut(raw, "://")
	scheme = strings.ToLower(scheme)
	if scheme == "http" {
		raw = "https://" + rest
	}
	host, root, err := identity.IdentityEndpoint(provider, raw)
	// ErrResidency is returned only after syntax validation, without
	// a canonical root. Preserve that API origin for the issuer check.
	if err == identity.ErrResidency {
		root = strings.ToLower(raw)
	}
	authority, _, _ := strings.Cut(strings.TrimPrefix(root, "https://"), "/")
	return host, scheme + "://" + authority, err
}

// sessionHost reports profile evidence independently of list eligibility.
func (e OAuthExchange) sessionHost(client *http.Client, user string) (string, bool) {
	host, supported, _ := e.grantAuthority(client, user)
	return host, supported
}

// Public GitHub has distinct OAuth and API origins. A near miss is a
// configuration error, not a self-managed deployment without proof.
func publicMismatch(origin, want string) bool {
	_, authority, _ := strings.Cut(origin, "://")
	dns, _, _ := strings.Cut(authority, ":")
	switch strings.TrimSuffix(dns, ".") {
	case "github.com", "api.github.com":
		return origin != want
	}
	return false
}

// A nonempty host with supported=false permits only unbound grants. A list
// error bars creation but leaves a valid profile observation intact.
func (e OAuthExchange) grantAuthority(client *http.Client, user string, lists ...string) (host string, supported bool, err error) {
	if client != e.client || e.provider != identity.ProviderGitHub && e.provider != identity.ProviderGitLab {
		return "", false, identity.ErrUnsafeBase
	}
	_, issuer, authErr := grantEndpoint(e.provider, e.authorizeURL)
	_, token, tokenErr := grantEndpoint(e.provider, e.tokenURL)
	host, api, apiErr := grantEndpoint(e.provider, user)
	if authErr != nil || tokenErr != nil || apiErr != nil && apiErr != identity.ErrResidency {
		return "", false, identity.ErrUnsafeBase
	}
	if e.provider == identity.ProviderGitHub {
		for _, endpoint := range []struct{ origin, want, setting string }{
			{issuer, "https://github.com", "FISHHAWKD_OAUTH_AUTHORIZE_URL"},
			{token, "https://github.com", "FISHHAWKD_OAUTH_TOKEN_URL"},
			{api, "https://api.github.com", "FISHHAWKD_OAUTH_USER_URL"},
		} {
			if publicMismatch(endpoint.origin, endpoint.want) {
				return "", false, fmt.Errorf("%s: %w", endpoint.setting, identity.ErrUnsafeBase)
			}
		}
	}
	if apiErr == identity.ErrResidency {
		tenant, secureAPI := strings.CutPrefix(api, "https://api.")
		if !secureAPI || issuer != "https://"+tenant || issuer != token || !IsEMUOAuthHost(issuer) {
			return "", false, identity.ErrUnsafeBase
		}
		host = "api." + tenant
	} else {
		supported = strings.HasPrefix(api, "https://") && issuer == "https://"+host && token == issuer
	}
	for _, list := range lists {
		_, origin, listErr := grantEndpoint(e.provider, list)
		if listErr != apiErr || origin != api {
			return host, supported, fmt.Errorf("FISHHAWKD_OAUTH_ORGS_URL: %w", identity.ErrUnsafeBase)
		}
	}
	return host, supported, nil
}

func (e OAuthExchange) observeProfile(p *GitHubProfile, client *http.Client, hops *oauthHops, user string, lists ...string) {
	if !e.direct || hops.count != 1 || p.ID <= 0 || strings.TrimSpace(p.Login) == "" {
		return
	}
	host, eligible, err := e.grantAuthority(client, user, lists...)
	p.mintBlocked = err != nil
	if host == "" {
		return
	}
	if !eligible {
		p.unsupportedProvider = e.provider
		return
	}
	observation := identity.ForgeUser{
		Provider: e.provider,
		Subject:  e.provider + ":" + p.Login,
		Host:     host,
		UserID:   p.ID,
	}
	if observation.Valid() {
		p.observation = observation
	}
}

// grantIdentity returns profile proof separately from creation permission.
// A zero identity with ok=true permits only an unbound grant.
func (p GitHubProfile) grantIdentity(provider string) (identity.ForgeUser, bool) {
	o := p.observation
	if o.Matches(identity.ForgeUser{Provider: provider, Subject: provider + ":" + p.Login, Host: o.Host, UserID: p.ID}) {
		return o, !p.mintBlocked
	}
	return identity.ForgeUser{}, !p.mintBlocked && provider != "" && provider == p.unsupportedProvider &&
		p.ID > 0 && strings.TrimSpace(p.Login) != ""
}

// ConfiguredGrantAuthority resolves the web OAuth defaults without credentials
// or network I/O. An empty host with no error permits only unbound grants.
func ConfiguredGrantAuthority(provider string, github OAuthURLs, gitlabBase string) (string, error) {
	var urls OAuthURLs
	switch provider {
	case identity.ProviderGitHub:
		urls = NewGitHubOAuth("", "", "", github).urls
	case identity.ProviderGitLab:
		gl := NewGitLabOAuth(gitlabBase, "", "", "", GitLabOAuthURLs{}).urls
		urls = OAuthURLs{AuthorizeURL: gl.AuthorizeURL, TokenURL: gl.TokenURL, UserURL: gl.UserURL,
			OrgsURL: strings.TrimRight(strings.TrimSpace(gitlabBase), "/") + gitLabGroupsPath}
	default:
		return "", identity.ErrUnsafeBase
	}
	e := OAuthExchange{provider: provider, authorizeURL: urls.AuthorizeURL, tokenURL: urls.TokenURL}
	host, supported, err := e.grantAuthority(nil, urls.UserURL, urls.OrgsURL)
	if err != nil {
		return "", err
	}
	if supported {
		return host, nil
	}
	return "", nil
}

// listMemberships preserves ordinary membership results, including errors.
// Only a direct read from the paired authority may support a new grant.
func (p GitHubProfile) listMemberships(ctx context.Context, provider, token string, lister ForgeMembershipLister) ([]string, bool, error) {
	var keys []string
	var direct bool
	var github OAuthURLs
	var gitlabBase, endpoint string
	var err error
	switch l := lister.(type) {
	case *GitHubOAuth:
		g := *l
		client, hops := observeOAuth(g.http)
		g.http = client
		keys, err = g.ListUserOrgKeys(ctx, token)
		direct = provider == identity.ProviderGitHub && hops.count == 1
		github, endpoint = g.urls, g.urls.OrgsURL
	case *GitLabMembershipLister:
		g := *l
		keys, direct, err = g.listGroups(ctx, token)
		direct = provider == identity.ProviderGitLab && direct
		gitlabBase, endpoint = g.baseURL, g.baseURL+gitLabGroupsPath
	default:
		keys, err = lister.ListUserOrgKeys(ctx, token)
		return keys, false, err
	}
	o, ok := p.grantIdentity(provider)
	if !direct || err != nil || !ok {
		return keys, false, err
	}
	if o.Host == "" {
		// With no observation, require the lister's own deployment
		// configuration to confirm the unsupported mode.
		host, configErr := ConfiguredGrantAuthority(provider, github, gitlabBase)
		return keys, configErr == nil && host == "", nil
	}
	host, _, _ := identity.IdentityEndpoint(provider, endpoint)
	return keys, host == o.Host, nil
}

// Each page starts its own hop count on a private copy, including pages
// reached after an earlier redirect. Never change the shared lister.
func (l GitLabMembershipLister) observeGroupPage(ctx context.Context, token string, page int) ([]string, bool, bool, error) {
	client, hops := observeOAuth(l.http)
	l.http = client
	keys, more, err := l.listGroupPage(ctx, token, page)
	return keys, more, hops.count == 1, err
}
