package githubclient

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// WebHost returns the lower-cased browser host (with any non-default port) that
// scope's pull request links carry. It is the per-installation base's host
// when one is resolved, else WebBaseURL's, else the API base's. Two API hosts
// differ from their browser host: api.github.com, and a data-residency
// tenant's api.<slug>.ghe.com. A zero scope reads the deployment default.
func (c *Client) WebHost(ctx context.Context, scope forge.CredentialScope) (string, error) {
	def := c.endpoint("")
	base := def
	if !scope.IsZero() {
		id, err := installationIDForScope(scope)
		if err != nil {
			return "", err
		}
		if base, err = c.applyInstallationBaseURL(ctx, def, id); err != nil {
			return "", err
		}
	}
	if base == def && c.WebBaseURL != "" {
		base = c.WebBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", errors.New("githubclient: no browser host in the configured base url")
	}
	host := LinkHost(u)
	if host == "api.github.com" || (strings.HasPrefix(host, "api.") && strings.HasSuffix(host, ".ghe.com")) {
		host = strings.TrimPrefix(host, "api.")
	}
	return host, nil
}

// LinkHost is u's host as pull request links compare it: lower-cased, without
// the scheme's default port.
func LinkHost(u *url.URL) string {
	host := strings.ToLower(u.Host)
	if port := u.Port(); (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		host = strings.TrimSuffix(host, ":"+port)
	}
	return host
}
