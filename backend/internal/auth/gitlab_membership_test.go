package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

func TestNewGitLabMembershipLister_EmptyBaseURL_Nil(t *testing.T) {
	for _, in := range []string{"", "   "} {
		if l := NewGitLabMembershipLister(in); l != nil {
			t.Errorf("NewGitLabMembershipLister(%q) = %v, want nil (unconfigured ⇒ no lister)", in, l)
		}
	}
}

func TestGitLabMembershipLister_ListUserOrgKeys_DecodesFullPath(t *testing.T) {
	var gotAuth, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		// "name" is a display string; only full_path is a usable key.
		_, _ = w.Write([]byte(`[
			{"full_path":"acme/platform","name":"Platform"},
			{"full_path":"acme","name":"Acme"},
			{"full_path":"","name":"unusable"}
		]`))
	}))
	defer srv.Close()

	keys, err := NewGitLabMembershipLister(srv.URL).
		ListUserOrgKeys(context.Background(), "gl-user-token")
	if err != nil {
		t.Fatalf("ListUserOrgKeys: %v", err)
	}
	if len(keys) != 2 || keys[0] != "acme/platform" || keys[1] != "acme" {
		t.Errorf("keys = %v, want the two non-empty full_path values", keys)
	}
	// The USER's OAuth token, never the deployment PRIVATE-TOKEN.
	if gotAuth != "Bearer gl-user-token" {
		t.Errorf("Authorization = %q, want the per-call user token", gotAuth)
	}
	if gotPath != "/api/v4/groups" {
		t.Errorf("path = %q, want /api/v4/groups", gotPath)
	}
	if !strings.Contains(gotQuery, "min_access_level=10") {
		t.Errorf("query = %q, want min_access_level=10", gotQuery)
	}
}

// CONDITION (2): a matching group on a LATER page must still be found.
func TestGitLabMembershipLister_FollowsPagination(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		w.Header().Set("Content-Type", "application/json")
		if page == "1" {
			w.Header().Set("Link", `<http://example.invalid/api/v4/groups?page=2>; rel="next", <http://example.invalid/api/v4/groups?page=2>; rel="last"`)
			_, _ = w.Write([]byte(`[{"full_path":"first/page-group"}]`))
			return
		}
		// Last page: no Link rel="next".
		w.Header().Set("Link", `<http://example.invalid/api/v4/groups?page=1>; rel="prev"`)
		_, _ = w.Write([]byte(`[{"full_path":"acme/platform"}]`))
	}))
	defer srv.Close()

	keys, err := NewGitLabMembershipLister(srv.URL).
		ListUserOrgKeys(context.Background(), "gl-user-token")
	if err != nil {
		t.Fatalf("ListUserOrgKeys: %v", err)
	}
	if len(keys) != 2 || keys[1] != "acme/platform" {
		t.Errorf("keys = %v, want both pages including the page-2 match", keys)
	}
	if len(pages) != 2 || pages[0] != "1" || pages[1] != "2" {
		t.Errorf("requested pages = %v, want [1 2]", pages)
	}
}

// With no Link header the walk falls back to "a full page implies
// another" — and stops on a short page.
func TestGitLabMembershipLister_PaginationWithoutLinkHeader(t *testing.T) {
	var requested int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			var b strings.Builder
			b.WriteString("[")
			for i := range 100 {
				if i > 0 {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, `{"full_path":"g/%d"}`, i)
			}
			b.WriteString("]")
			_, _ = w.Write([]byte(b.String()))
			return
		}
		_, _ = w.Write([]byte(`[{"full_path":"acme/platform"}]`))
	}))
	defer srv.Close()

	keys, err := NewGitLabMembershipLister(srv.URL).
		ListUserOrgKeys(context.Background(), "gl-user-token")
	if err != nil {
		t.Fatalf("ListUserOrgKeys: %v", err)
	}
	if len(keys) != 101 || keys[100] != "acme/platform" {
		t.Errorf("keys = %d entries (last %q), want 101 ending in the page-2 match", len(keys), keys[len(keys)-1])
	}
	if requested != 2 {
		t.Errorf("requested %d pages, want 2 (stop on the short page)", requested)
	}
}

// The pagination walk is bounded: a server that always advertises a
// next page errors out rather than looping unbounded.
func TestGitLabMembershipLister_PaginationCap_FailsClosed(t *testing.T) {
	var requested int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested++
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", `<http://example.invalid/x>; rel="next"`)
		_, _ = w.Write([]byte(`[{"full_path":"g/x"}]`))
	}))
	defer srv.Close()

	keys, err := NewGitLabMembershipLister(srv.URL).
		ListUserOrgKeys(context.Background(), "gl-user-token")
	if err == nil {
		t.Fatalf("ListUserOrgKeys = %v, want an error at the page cap", keys)
	}
	if requested > 60 {
		t.Errorf("requested %d pages, want the walk bounded well under that", requested)
	}
}

// An oversized page body is REJECTED, not truncated-and-parsed. The
// page cap bounds the number of requests but not the size of any one
// response, so without a byte cap a compromised GitLab endpoint could
// stream unbounded data into memory during an authentication request.
// The handler keeps writing whitespace padding inside an otherwise
// valid JSON array; it stops as soon as the client hangs up, which is
// itself the evidence the read is bounded.
func TestGitLabMembershipLister_OversizedBody_FailsClosed(t *testing.T) {
	const maxBytes = 4 << 20 // must track gitLabMaxPageBytes
	var wrote int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`[{"full_path":"g/x"}`)); err != nil {
			return
		}
		wrote += 20
		pad := strings.Repeat(" ", 64<<10)
		for wrote < 2*maxBytes {
			n, err := w.Write([]byte(pad))
			wrote += n
			if err != nil {
				return
			}
		}
		_, _ = w.Write([]byte(`]`))
	}))
	defer srv.Close()

	keys, err := NewGitLabMembershipLister(srv.URL).
		ListUserOrgKeys(context.Background(), "gl-user-token")
	if err == nil {
		t.Fatalf("ListUserOrgKeys = %v, want an error on an oversized body", keys)
	}
	if keys != nil {
		t.Errorf("keys = %v on the oversized-body path, want nil (fail closed)", keys)
	}
	if !strings.Contains(err.Error(), "exceeded") {
		t.Errorf("error = %v, want it to name the byte cap", err)
	}
}

func TestGitLabMembershipLister_FailClosedModes(t *testing.T) {
	t.Run("empty access token", func(t *testing.T) {
		called := false
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
		defer srv.Close()
		if _, err := NewGitLabMembershipLister(srv.URL).
			ListUserOrgKeys(context.Background(), ""); err == nil {
			t.Error("ListUserOrgKeys with an empty token = nil error, want an error")
		}
		if called {
			t.Error("an empty token still issued a request")
		}
	})
	t.Run("non-200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()
		if _, err := NewGitLabMembershipLister(srv.URL).
			ListUserOrgKeys(context.Background(), "tok"); err == nil {
			t.Error("ListUserOrgKeys on 403 = nil error, want an error")
		}
	})
	t.Run("malformed body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{not json`))
		}))
		defer srv.Close()
		if _, err := NewGitLabMembershipLister(srv.URL).
			ListUserOrgKeys(context.Background(), "tok"); err == nil {
			t.Error("ListUserOrgKeys on a malformed body = nil error, want an error")
		}
	})
	t.Run("transport error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := srv.URL
		srv.Close() // nothing is listening now
		if _, err := NewGitLabMembershipLister(url).
			ListUserOrgKeys(context.Background(), "tok"); err == nil {
			t.Error("ListUserOrgKeys against a dead server = nil error, want an error")
		}
	})
}

func grantURLs(issuer, api string) OAuthURLs {
	return OAuthURLs{AuthorizeURL: issuer + "/authorize", TokenURL: issuer + "/token",
		UserURL: api + "/user", OrgsURL: api + "/orgs"}
}

func grantClient(provider string, u OAuthURLs, transport http.RoundTripper) sessionOAuth {
	option := WithOAuthTransport(transport)
	if provider == "gitlab" {
		return NewGitLabOAuth("", "id", "secret", "cb", GitLabOAuthURLs{
			AuthorizeURL: u.AuthorizeURL, TokenURL: u.TokenURL, UserURL: u.UserURL,
		}, option)
	}
	return NewGitHubOAuth("id", "secret", "cb", u, option)
}

func grantProfile(t *testing.T, issuer, reader sessionOAuth, code string) *GitHubProfile {
	t.Helper()
	e, err := issuer.ExchangeForSession(t.Context(), code)
	if err != nil {
		t.Fatal(err)
	}
	p, err := reader.FetchSessionProfile(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func checkGrantProfile(t *testing.T, p *GitHubProfile, provider, host string, mint bool) {
	t.Helper()
	var want identity.ForgeUser
	if host != "" {
		login := map[string]string{"github": "Alice_org", "gitlab": "Lab.User"}[provider]
		want = identity.ForgeUser{Provider: provider, Subject: provider + ":" + login, Host: host, UserID: sessionProfileID}
	}
	o, ok := p.grantIdentity(provider)
	if ok != mint || o != want || p.observation != want {
		t.Errorf("grant identity = %+v, mint = %t, observation = %+v, want %+v, mint = %t", o, ok, p.observation, want, mint)
	}
}

func checkGrantRefusal(t *testing.T, p GitHubProfile, provider string) {
	t.Helper()
	if o, ok := p.grantIdentity(provider); ok || o != (identity.ForgeUser{}) {
		t.Errorf("changed profile %+v with provider %q yielded %+v, mint = %t", p, provider, o, ok)
	}
}

func TestGrantAuthority(t *testing.T) {
	f := newSessionForge(t)
	const public = "https://github.com"
	const api = "https://api.github.com"
	const port = "https://Forge.Example:8443"
	for _, tc := range []struct {
		name, provider, issuer, user, host string
	}{
		{"public", "github", public, api, "github.com"},
		{"port", "github", port, port, "forge.example:8443"},
		{"gitlab", "gitlab", port, port, "forge.example:8443"},
		{"unsupported/github/http", "github", f.plain.URL, f.plain.URL, ""},
		{"unsupported/gitlab/http", "gitlab", f.plain.URL, f.plain.URL, ""},
		{"unsupported/github/split", "github", f.other.URL, f.home.URL, ""},
		{"unsupported/gitlab/split", "gitlab", f.other.URL, f.home.URL, ""},
		{"unsupported/github/user-http", "github", "https://forge.example", "http://forge.example", ""},
		{"invalid/github/split-list", "github", f.other.URL, f.home.URL, ""},
		{"invalid/github/issuer-alias", "github", api, api, ""},
		{"invalid/github/token-port", "github", public, api, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.expectReads(t, 2, 1)
			u := grantURLs(tc.issuer, tc.user)
			if tc.name == "invalid/github/split-list" {
				u.OrgsURL = f.other.URL + "/orgs"
			}
			if tc.name == "invalid/github/token-port" {
				u.TokenURL = public + ":443/token"
			}
			// GitLab production has one base. Split endpoints are only
			// possible with explicit test overrides.
			if tc.provider != "gitlab" || tc.user == tc.issuer {
				config := u
				if tc.name == "public" {
					config = OAuthURLs{}
				}
				host, err := ConfiguredGrantAuthority(tc.provider, config, tc.user+"/")
				if (err != nil) != strings.HasPrefix(tc.name, "invalid/") || host != tc.host {
					t.Errorf("configured authority = %q, %v, want %q", host, err, tc.host)
				}
			}
			c := grantClient(tc.provider, u, f.transport)
			p := grantProfile(t, c, c, "ok")
			checkGrantProfile(t, p, tc.provider, tc.host, !strings.HasPrefix(tc.name, "invalid/"))
			for _, bad := range []string{"", "other"} {
				checkGrantRefusal(t, *p, bad)
			}
			changed := *p
			changed.Login = " "
			checkGrantRefusal(t, changed, tc.provider)
			changed = *p
			changed.ID = 0
			checkGrantRefusal(t, changed, tc.provider)
			if tc.host != "" {
				changed = *p
				changed.ID++
				checkGrantRefusal(t, changed, tc.provider)
				changed = *p
				changed.Login += "_renamed"
				checkGrantRefusal(t, changed, tc.provider)
			}
		})
	}
	t.Run("unsafe", func(t *testing.T) {
		t.Run("invalid-provider", func(t *testing.T) {
			e := OAuthExchange{provider: "other", direct: true, client: f.home.Client(), authorizeURL: "http://forge", tokenURL: port}
			p := GitHubProfile{ID: 1, Login: "alice"}
			e.observeProfile(&p, e.client, &oauthHops{count: 1}, port)
			checkGrantProfile(t, &p, "other", "", false)
			if p.unsupportedProvider != "" {
				t.Fatal("invalid provider classified as unsupported")
			}
		})
		t.Run("blank-login", func(t *testing.T) {
			u := grantURLs(f.plain.URL, f.plain.URL)
			e := OAuthExchange{provider: "github", direct: true, client: f.plain.Client(), authorizeURL: u.AuthorizeURL, tokenURL: u.TokenURL}
			p := GitHubProfile{ID: 1, Login: " "}
			e.observeProfile(&p, e.client, &oauthHops{count: 1}, u.UserURL)
			if p.unsupportedProvider != "" {
				t.Error("blank login marked unsupported")
			}
		})
		for _, tc := range []struct {
			name, provider string
			urls           OAuthURLs
			base           string
		}{
			{"unknown", "other", OAuthURLs{}, port},
			{"missing", "gitlab", OAuthURLs{}, ""},
			{"gitlab", "gitlab", OAuthURLs{}, "http://user@forge.example"},
			{"relative", "gitlab", OAuthURLs{}, "gitlab.example"},
			{"authorize", "github", OAuthURLs{AuthorizeURL: "://bad"}, ""},
			{"token", "github", OAuthURLs{TokenURL: "https://bad:0/token"}, ""},
			{"user", "github", OAuthURLs{UserURL: "http://user@forge.example/user"}, ""},
			{"list", "github", OAuthURLs{OrgsURL: "https://forge.example/../orgs"}, ""},
			{"residency-http", "github", grantURLs("https://acme.ghe.com", "http://api.acme.ghe.com"), ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if host, err := ConfiguredGrantAuthority(tc.provider, tc.urls, tc.base); host != "" || !errors.Is(err, identity.ErrUnsafeBase) {
					t.Errorf("invalid config returned host %q, err %v", host, err)
				}
			})
		}
		for _, provider := range []string{"github", "gitlab"} {
			t.Run(provider+"-profile", func(t *testing.T) {
				f.expectReads(t, 2, 1)
				u := grantURLs(f.home.URL, f.home.URL)
				u.AuthorizeURL = "http://user@forge.example"
				c := grantClient(provider, u, f.transport)
				checkGrantProfile(t, grantProfile(t, c, c, "ok"), provider, "", false)
			})
		}
	})
	for _, provider := range []string{"github", "gitlab"} {
		c := grantClient(provider, grantURLs(f.plain.URL, f.plain.URL), f.transport)
		t.Run("standalone/"+provider, func(t *testing.T) {
			f.expectReads(t, 1, 1)
			p, err := c.FetchProfile(t.Context(), "token-ok")
			if err != nil {
				t.Fatal(err)
			}
			checkGrantProfile(t, p, provider, "", false)
			checkGrantRefusal(t, *p, "")
		})
		t.Run("missing-id/"+provider, func(t *testing.T) {
			f.expectReads(t, 4, 2)
			e, err := c.ExchangeForSession(t.Context(), "missing-id")
			if err != nil {
				t.Fatal(err)
			}
			p, err := c.FetchSessionProfile(t.Context(), e)
			if p != nil || err == nil || !strings.Contains(err.Error(), "missing id") {
				t.Fatalf("missing ID returned %+v, %v", p, err)
			}
			p = grantProfile(t, c, c, "negative")
			checkGrantProfile(t, p, provider, "", false)
			if p.unsupportedProvider != "" {
				t.Error("negative ID marked unsupported")
			}
		})
	}
	t.Run("residency", func(t *testing.T) {
		const issuer = "https://acme.ghe.com:8443"
		const api = "https://api.acme.ghe.com:8443"
		for _, tc := range []struct {
			name, auth, token, user, list string
			valid                         bool
		}{
			{"coherent", issuer, issuer, api, api, true},
			{"slug", issuer, issuer, "https://api.other.ghe.com:8443", "https://api.other.ghe.com:8443", false},
			{"port", issuer, issuer, "https://api.acme.ghe.com", "https://api.acme.ghe.com", false},
			{"token", issuer, "https://other.ghe.com:8443", api, api, false},
			{"list", issuer, issuer, api, "https://api.acme.ghe.com", false},
			{"list-public", issuer, issuer, api, "https://api.github.com", false},
			{"insecure", "http://acme.ghe.com:8443", issuer, api, api, false},
			{"api-as-issuer", api, api, api, api, false},
			{"no-emu", "https://ghe.com", "https://ghe.com", "https://api.ghe.com", "https://api.ghe.com", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.expectReads(t, 2, 1)
				u := grantURLs(tc.auth, tc.user)
				u.TokenURL, u.OrgsURL = tc.token+"/token", tc.list+"/orgs"
				host, err := ConfiguredGrantAuthority("github", u, "")
				if host != "" || (err == nil) != tc.valid {
					t.Errorf("offline host = %q, err = %v, want unsupported = %t", host, err, tc.valid)
				}
				c := grantClient("github", u, f.transport)
				checkGrantProfile(t, grantProfile(t, c, c, "ok"), "github", "", tc.valid)
			})
		}
	})
	for _, name := range []string{"wrong-client", "redirect-token", "redirect-profile"} {
		t.Run(name, func(t *testing.T) {
			for _, provider := range []string{"github", "gitlab"} {
				for _, mode := range []string{"supported", "unsupported"} {
					t.Run(provider+"/"+mode, func(t *testing.T) {
						u := grantURLs(f.home.URL, f.home.URL)
						if mode == "unsupported" {
							u.AuthorizeURL = f.other.URL + "/authorize"
						}
						switch name {
						case "redirect-token":
							u.TokenURL = f.home.URL + "/away/token"
						case "redirect-profile":
							u.UserURL = f.home.URL + "/away/user"
						}
						c := grantClient(provider, u, f.transport)
						reader := c
						if name == "wrong-client" {
							reader = grantClient(provider, u, f.transport)
							f.expectReads(t, 2, 1)
						} else {
							f.expectReads(t, 4, 1)
						}
						checkGrantProfile(t, grantProfile(t, c, reader, "ok"), provider, "", false)
					})
				}
			}
		})
	}
	for _, name := range []string{
		"list-origin", "list-redirect", "gitlab-pages", "enterprise-prefix", "http-list", "list-error",
		"list-uncertain", "list-first-redirect", "list-wrapper", "list-provider", "list-mode", "list-invalid", "list-unsafe-config",
	} {
		t.Run(name, func(t *testing.T) {
			for _, provider := range []string{"github", "gitlab"} {
				if (name == "gitlab-pages" || name == "list-first-redirect") && provider == "github" {
					continue
				}
				t.Run(provider, func(t *testing.T) {
					testGrantList(t, provider, name)
				})
			}
		})
	}
}

func testGrantList(t *testing.T, provider, name string) {
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/{prefix}/token", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"access_token":"token-ok"}`)
	})
	mux.HandleFunc("/{prefix}/user", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"id":%d,"login":"Alice_org","username":"Lab.User"}`, sessionProfileID)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer token-ok" {
			t.Error("missing user token")
		}
		if name == "list-error" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		key := "acme"
		if name == "list-first-redirect" && r.URL.Query().Get("page") == "1" && r.URL.Path != "/final" {
			http.Redirect(w, r, "/final?page=1", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("Link", `</groups?page=2>; rel="next"`)
			key = "first"
		} else if name == "list-redirect" && r.URL.Path != "/final" {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			return
		}
		fmt.Fprintf(w, `[{"login":%q,"full_path":%q}]`, key, key)
	})
	start := httptest.NewTLSServer
	if name == "http-list" || name == "list-uncertain" {
		start = httptest.NewServer
	}
	home := start(mux)
	defer home.Close()
	base := home.URL + "/enterprise"
	u := grantURLs(base, base)
	switch name {
	case "list-origin":
		other := httptest.NewTLSServer(mux)
		defer other.Close()
		base, u.OrgsURL = other.URL, other.URL+"/orgs"
	case "list-invalid", "list-unsafe-config":
		base = strings.Replace(base, "https://", "https://user@", 1)
		u.OrgsURL = base + "/orgs"
	}
	c := NewGitHubOAuth("id", "secret", "cb", u, WithOAuthTransport(home.Client().Transport))
	var oauth sessionOAuth = c
	var lister ForgeMembershipLister = c
	wantKeys := []string{"acme"}
	if provider == "gitlab" {
		oauth = grantClient(provider, u, home.Client().Transport)
		lister = NewGitLabMembershipLister(base, WithOAuthTransport(home.Client().Transport))
		wantKeys = []string{"first", "acme"}
	}
	p := grantProfile(t, oauth, oauth, "ok")
	wantHost := home.Listener.Addr().String()
	if name == "http-list" {
		wantHost = ""
	}
	if name == "list-uncertain" {
		standalone, err := oauth.FetchProfile(t.Context(), "token-ok")
		if err != nil {
			t.Fatal(err)
		}
		p = standalone
		wantHost = ""
	}
	switch name {
	case "enterprise-prefix", "http-list":
		host, err := ConfiguredGrantAuthority(provider, u, base)
		if host != wantHost || err != nil {
			t.Errorf("offline list config returned %q, %v, want %q", host, err, wantHost)
		}
	case "list-wrapper":
		lister = struct{ ForgeMembershipLister }{lister}
	case "list-provider":
		other := map[string]string{"github": "gitlab", "gitlab": "github"}[provider]
		reader := grantClient(other, u, home.Client().Transport)
		p = grantProfile(t, reader, reader, "ok")
		provider = other
	case "list-mode", "list-unsafe-config":
		u.AuthorizeURL = "https://other.example/authorize"
		reader := grantClient(provider, u, home.Client().Transport)
		p = grantProfile(t, reader, reader, "ok")
		wantHost = ""
	}
	before := *p
	keys, mint, err := p.listMemberships(t.Context(), provider, "token-ok", lister)
	wantHits := int32(len(wantKeys))
	if name == "list-redirect" || name == "list-first-redirect" {
		wantHits++
	}
	wantMint := name == "gitlab-pages" || name == "enterprise-prefix" || name == "http-list"
	if name == "list-error" {
		if err == nil || !strings.Contains(err.Error(), "endpoint returned 403") || mint || keys != nil || hits.Load() != 1 {
			t.Errorf("failed list = %v, mint = %t, hits = %d, err = %v", keys, mint, hits.Load(), err)
		}
	} else if err != nil || !slices.Equal(keys, wantKeys) || hits.Load() != wantHits || mint != wantMint {
		t.Errorf("list = %v, mint = %t, hits = %d, err = %v", keys, mint, hits.Load(), err)
	}
	if *p != before {
		t.Error("list changed profile evidence")
	}
	badList := provider == "github" && (name == "list-origin" || name == "list-invalid" || name == "list-unsafe-config")
	checkGrantProfile(t, p, provider, wantHost, name != "list-uncertain" && !badList)
}

func TestGitLabMembershipLister_Transport(t *testing.T) {
	defaultTransport := http.DefaultTransport
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/groups" || r.Header.Get("Authorization") != "Bearer token" {
			t.Error("unexpected group request")
		}
		fmt.Fprint(w, `[{"full_path":"acme"}]`)
	}))
	defer s.Close()
	tr := s.Client().Transport
	l := NewGitLabMembershipLister(s.URL, WithOAuthTransport(tr))
	keys, err := l.ListUserOrgKeys(t.Context(), "token")
	if err != nil || !slices.Equal(keys, []string{"acme"}) {
		t.Errorf("private transport returned %v, %v", keys, err)
	}
	if l.http.Transport != tr || l.http.Timeout != 30*time.Second || l.http.CheckRedirect != nil ||
		NewGitLabMembershipLister(s.URL).http.Transport != nil || http.DefaultTransport != defaultTransport {
		t.Error("GitLab transport changed the client policy, a sibling or process defaults")
	}
}
