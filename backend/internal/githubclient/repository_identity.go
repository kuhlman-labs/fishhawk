package githubclient

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// RepositoryIdentity is current forge evidence for the offline ADR-105 backfill.
// FullName retains GitHub's spelling. ID is unrelated to the credential scope.
type RepositoryIdentity struct {
	ID        int64     `json:"id"`
	FullName  string    `json:"full_name"`
	CreatedAt time.Time `json:"created_at"`
}

func validRepositoryName(name string) bool {
	if strings.Count(name, "/") != 1 {
		return false
	}
	for s := range strings.SplitSeq(name, "/") {
		if s == "" || s == "." || s == ".." || s != strings.TrimSpace(s) ||
			!utf8.ValidString(s) || strings.ContainsAny(s, `\%`) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

func (r RepositoryIdentity) validate() error {
	switch {
	case r.ID <= 0:
		return errors.New("githubclient: invalid repository id")
	case !validRepositoryName(r.FullName):
		return errors.New("githubclient: invalid full_name")
	case r.CreatedAt.IsZero():
		return errors.New("githubclient: missing or zero created_at")
	}
	return nil
}

// Freeze the route once per operation, including every page and numeric
// refetch. Keep the caller's HTTP policy and branch cache untouched.
type identityRoute struct {
	client  *Client
	scopeID int64
	prefix  string
}

func (c *Client) identityRoute(ctx context.Context, scope forge.CredentialScope, app bool) (*identityRoute, error) {
	if !app && c.Tokens == nil {
		return nil, errors.New("githubclient: missing TokenProvider")
	}
	if c.HTTP == nil {
		return nil, errors.New("githubclient: missing identity HTTP client")
	}
	var id int64
	base := c.endpoint("")
	if !app || !scope.IsZero() {
		var err error
		id, err = installationIDForScope(scope)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != scope.Ref() {
			return nil, errors.New("githubclient: invalid credential scope")
		}
		if c.ResolveBaseURL != nil {
			override, err := c.ResolveBaseURL(ctx, scope.Ref())
			if err != nil {
				return nil, fmt.Errorf("githubclient: resolve identity base: %w", err)
			}
			if override != "" {
				if len(c.AllowedInstallationHosts) > 0 && !account.HostAllowed(override, c.AllowedInstallationHosts) {
					return nil, errors.New("githubclient: identity host outside allowlist")
				}
				base = override
			}
		}
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(base, "?#%\\") ||
		(u.Path != "" && path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") && u.Path != "/") {
		return nil, errors.New("githubclient: unsafe identity base")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if strings.HasPrefix(host, "api.") && strings.HasSuffix(host, ".ghe.com") {
		return nil, errors.New("githubclient: unsupported residency authority")
	}
	hc := *c.HTTP
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	pinned := &Client{BaseURL: strings.TrimSuffix(base, "/"), Tokens: c.Tokens, AppJWT: c.AppJWT, HTTP: &hc}
	return &identityRoute{client: pinned, scopeID: id, prefix: strings.TrimSuffix(u.Path, "/")}, nil
}

// A move is evidence only for the name lookup. Never follow a Location or
// Link URL with either credential. Suppress body excerpts on status errors.
func (r *identityRoute) read(ctx context.Context, target string, app, allowMove bool, dst any) (http.Header, int64, error) {
	c := r.client
	var req *http.Request
	var err error
	if app {
		req, err = c.buildAppJWTRequest(ctx, http.MethodGet, c.endpoint(target), nil)
	} else {
		req, err = c.buildRequest(ctx, http.MethodGet, c.endpoint(target), nil, r.scopeID)
	}
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case 301, 302, 307, 308:
		if allowMove {
			id, err := r.moveID(resp.Header.Values("Location"))
			return nil, id, err
		}
	case http.StatusNotFound:
		if app {
			return nil, 0, ErrNotInstalled
		}
	}
	if resp.StatusCode != http.StatusOK {
		status := &http.Response{StatusCode: resp.StatusCode, Body: http.NoBody}
		if err := classifyStatus("repository identity", status); err != nil {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("githubclient: unexpected identity status %d", resp.StatusCode)
	}
	const limit = 8 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, 0, fmt.Errorf("githubclient: read identity: %w", err)
	}
	if len(body) > limit {
		return nil, 0, errors.New("githubclient: identity response exceeds 8 MiB")
	}
	// v2 requires a single document and rejects duplicate object members.
	if json.Unmarshal(body, dst) != nil {
		return nil, 0, errors.New("githubclient: invalid identity JSON")
	}
	return resp.Header, 0, nil
}

func (r *identityRoute) moveID(locations []string) (int64, error) {
	bad := errors.New("githubclient: invalid numeric repository move")
	if len(locations) != 1 {
		return 0, bad
	}
	raw := locations[0]
	u, err := url.Parse(raw)
	rootRelative := strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//")
	if err != nil || u.User != nil || strings.ContainsAny(raw, "%?#\\") ||
		(!rootRelative && (u.Scheme != "https" || u.Hostname() == "")) {
		return 0, bad
	}
	// Compare the complete path to exclude extra segments and noncanonical ids.
	id, _ := strconv.ParseInt(path.Base(u.Path), 10, 64)
	want := "/repositories/" + strconv.FormatInt(id, 10)
	if id <= 0 || (u.Path != want && u.Path != r.prefix+want) {
		return 0, bad
	}
	return id, nil
}

// LookupRepositoryIdentity admits a direct name match or one numeric move
// confirmed by a new request to the pinned API base.
func (c *Client) LookupRepositoryIdentity(ctx context.Context, scope forge.CredentialScope, repo RepoRef) (RepositoryIdentity, error) {
	var out RepositoryIdentity
	if !validRepositoryName(repo.String()) {
		return out, errors.New("githubclient: invalid repository name")
	}
	r, err := c.identityRoute(ctx, scope, false)
	if err != nil {
		return out, err
	}
	_, move, err := r.read(ctx, "/repos/"+escapePath(repo.String()), false, true, &out)
	if err != nil {
		return RepositoryIdentity{}, err
	}
	if move != 0 {
		got, err := r.byID(ctx, move)
		if errors.Is(err, ErrNotFound) {
			return RepositoryIdentity{}, errors.New("githubclient: missing move target (404)")
		}
		return got, err
	}
	if err := out.validate(); err != nil {
		return RepositoryIdentity{}, err
	}
	// Match the stored D2 lowercase key, including where Unicode simple
	// folding would treat two different keys as equivalent.
	fold := strings.ToLower(repo.String())
	if strings.ToLower(out.FullName) != fold {
		return RepositoryIdentity{}, errors.New("githubclient: repository name mismatch")
	}
	return out, nil
}

// GetRepositoryByID verifies a positive numeric repository id at this scope.
func (c *Client) GetRepositoryByID(ctx context.Context, scope forge.CredentialScope, id int64) (RepositoryIdentity, error) {
	if id <= 0 {
		return RepositoryIdentity{}, errors.New("githubclient: positive repository id required")
	}
	r, err := c.identityRoute(ctx, scope, false)
	if err != nil {
		return RepositoryIdentity{}, err
	}
	return r.byID(ctx, id)
}

func (r *identityRoute) byID(ctx context.Context, id int64) (RepositoryIdentity, error) {
	var out RepositoryIdentity
	if _, _, err := r.read(ctx, "/repositories/"+strconv.FormatInt(id, 10), false, false, &out); err != nil {
		return RepositoryIdentity{}, err
	}
	if err := out.validate(); err != nil {
		return RepositoryIdentity{}, err
	}
	if out.ID != id {
		return RepositoryIdentity{}, errors.New("githubclient: repository id mismatch")
	}
	return out, nil
}

// GetRepositoryInstallation reads App membership for backfill only. A zero
// expected scope requests discovery on the configured deployment base. That
// result alone cannot authorize a binding or a token mint.
func (c *Client) GetRepositoryInstallation(ctx context.Context, expected forge.CredentialScope, repo RepoRef) (forge.CredentialScope, error) {
	var zero forge.CredentialScope
	if !validRepositoryName(repo.String()) {
		return zero, errors.New("githubclient: invalid repository name")
	}
	r, err := c.identityRoute(ctx, expected, true)
	if err != nil {
		return zero, err
	}
	var body struct {
		ID int64 `json:"id"`
	}
	if _, _, err := r.read(ctx, "/repos/"+escapePath(repo.String())+"/installation", true, false, &body); err != nil {
		return zero, err
	}
	if body.ID <= 0 {
		return zero, errors.New("githubclient: invalid membership id")
	}
	if !expected.IsZero() && body.ID != r.scopeID {
		return zero, errors.New("githubclient: membership mismatch")
	}
	return forge.FromGitHubInstallationID(body.ID), nil
}

// ListInstallationRepositories returns only complete inventories. pageLimit
// bounds requests (the backfill uses 50). Link is a continuation signal only.
func (c *Client) ListInstallationRepositories(ctx context.Context, scope forge.CredentialScope, pageLimit int) ([]RepositoryIdentity, error) {
	if pageLimit <= 0 {
		return nil, errors.New("githubclient: positive page limit required")
	}
	r, err := c.identityRoute(ctx, scope, false)
	if err != nil {
		return nil, err
	}
	var all []RepositoryIdentity
	ids := make(map[int64]bool)
	names := make(map[string]bool)
	total := -1
	for page := 1; page <= pageLimit; page++ {
		var batch struct {
			Total        *int                 `json:"total_count"`
			Repositories []RepositoryIdentity `json:"repositories"`
		}
		target := "/installation/repositories?per_page=100&page=" + strconv.Itoa(page)
		header, _, err := r.read(ctx, target, false, false, &batch)
		if err != nil {
			return nil, err
		}
		if batch.Total == nil || *batch.Total < 0 || (page > 1 && total != *batch.Total) {
			return nil, errors.New("githubclient: invalid or inconsistent total_count")
		}
		total = *batch.Total
		if batch.Repositories == nil || len(batch.Repositories) > 100 {
			return nil, errors.New("githubclient: invalid repositories array")
		}
		for _, repo := range batch.Repositories {
			if err := repo.validate(); err != nil {
				return nil, err
			}
			fold := strings.ToLower(repo.FullName)
			if ids[repo.ID] || names[fold] {
				return nil, errors.New("githubclient: duplicate repository id or name")
			}
			ids[repo.ID], names[fold] = true, true
			all = append(all, repo)
		}
		next, err := identityNextPage(header.Values("Link"), page+1)
		if err != nil {
			return nil, err
		}
		if !next {
			if len(all) != total {
				return nil, errors.New("githubclient: incomplete repository total")
			}
			return all, nil
		}
		if len(batch.Repositories) == 0 || len(all) >= total {
			return nil, errors.New("githubclient: inconsistent next page")
		}
	}
	return nil, errors.New("githubclient: repository listing truncated at page limit")
}

// GitHub emits comma-separated <url>; rel="..." links. Reject ambiguous
// continuations even if total_count happens to agree with the prefix.
func identityNextPage(links []string, page int) (bool, error) {
	found := false
	for _, line := range links {
		for _, part := range strings.Split(line, ",") {
			target, rel, _ := strings.Cut(strings.TrimSpace(part), ";")
			switch strings.TrimSpace(rel) {
			case `rel="prev"`, `rel="last"`, `rel="first"`:
				continue
			case `rel="next"`, "rel=next":
			default:
				return false, errors.New("githubclient: malformed pagination link")
			}
			u, err := url.Parse(strings.TrimSuffix(strings.TrimPrefix(target, "<"), ">"))
			if found || err != nil || !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
				return false, errors.New("githubclient: discontinuous next page")
			}
			query, err := url.ParseQuery(u.RawQuery)
			if err != nil || len(query["page"]) != 1 || query.Get("page") != strconv.Itoa(page) {
				return false, errors.New("githubclient: discontinuous next page")
			}
			found = true
		}
	}
	return found, nil
}
