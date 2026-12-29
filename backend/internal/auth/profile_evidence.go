package auth

import (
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

// Only the user API may use GitHub's public api.github.com alias. Compare
// the actual OAuth authorities in the canonical HTTPS roots, including ports.
func (e OAuthExchange) sessionHost(client *http.Client, user string) (string, bool) {
	host, _, err := identity.IdentityEndpoint(e.provider, user)
	_, authRoot, authErr := identity.IdentityEndpoint(e.provider, e.authorizeURL)
	_, tokenRoot, tokenErr := identity.IdentityEndpoint(e.provider, e.tokenURL)
	prefix := "https://" + host + "/"
	return host, client == e.client && err == nil && authErr == nil && tokenErr == nil &&
		strings.HasPrefix(authRoot+"/", prefix) && strings.HasPrefix(tokenRoot+"/", prefix)
}

func (e OAuthExchange) observeProfile(p *GitHubProfile, client *http.Client, hops *oauthHops, user string) {
	if !e.direct || hops.count != 1 {
		return
	}
	host, eligible := e.sessionHost(client, user)
	if !eligible {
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
