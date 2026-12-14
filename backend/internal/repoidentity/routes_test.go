package repoidentity

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	db "github.com/kuhlman-labs/fishhawk/backend/internal/repoidentity/db"
)

const (
	ghHost   = "api.github.com"
	labHost  = "lab.example"
	mint7    = "/app/installations/7/access_tokens"
	list1    = "/installation/repositories?per_page=100&page=1"
	noRepos  = `{"total_count":0,"repositories":[]}`
	repo202  = `{"id":202,"full_name":"Acme/New","created_at":"2020-01-02T03:04:05Z"}`
	project9 = `{"id":9,"path_with_namespace":"acme/sub/new","created_at":"2020-01-02T03:04:05Z"}`
)

var testSourceSigner = sync.OnceValues(func() (*githubapp.Signer, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return githubapp.NewSignerFromPEM(12, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
})

type sourceReply struct {
	scope          string // expected REST installation, defaults to 7
	target         string
	body           string
	status         int
	location, link string
}

func (r sourceReply) forScope(ref string) sourceReply {
	r.scope = ref
	return r
}

func reply(target, body string) sourceReply { return sourceReply{target: target, body: body} }
func statusReply(target string, status int) sourceReply {
	return sourceReply{target: target, status: status, body: "secret upstream text"}
}

type sourceFixture struct {
	SourceConfig
	tokens         map[string]string
	mu             sync.Mutex
	log            []string
	dials, foreign atomic.Int32
}

// Both origins have trusted fixture certificates. All names, including
// public defaults and redirects, dial literal loopback listeners only.
func fakeSources(t *testing.T, replies ...sourceReply) *sourceFixture {
	t.Helper()
	for _, k := range []string{"FISHHAWKD_GITHUB_APP_ID", "FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE", "FISHHAWKD_GITLAB_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN"} {
		t.Setenv(k, "")
	}
	signer, err := testSourceSigner()
	if err != nil {
		t.Fatal(err)
	}
	f := &sourceFixture{SourceConfig: SourceConfig{GitHubSigner: signer}, tokens: map[string]string{
		"7": rand.Text(), "8": rand.Text(), "77": rand.Text(),
	}}
	decoy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.foreign.Add(1)
		fmt.Fprint(w, repo202)
	}))
	t.Cleanup(decoy.Close)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		n := len(f.log)
		target := r.Host + r.RequestURI
		f.log = append(f.log, target)
		if n >= len(replies) || replies[n].target != target {
			t.Errorf("unexpected request %d %s", n+1, target)
			w.WriteHeader(500)
			return
		}
		step := replies[n]
		auth := r.Header.Get("Authorization")
		method := "GET"
		lab := strings.Contains(r.URL.Path, "/api/v4/")
		app := strings.HasSuffix(r.URL.Path, "/installation") || strings.HasSuffix(r.URL.Path, "/access_tokens")
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			method = "POST"
		}
		ref := step.scope
		if ref == "" {
			ref = "7"
		}
		if !lab && !app && auth != "Bearer "+f.tokens[ref] {
			t.Errorf("wrong installation credential on %s, want scope %s", target, ref)
		}
		if r.Method != method || (lab && (r.Header.Get("Private-Token") != "synthetic-lab" || auth != "")) ||
			(!lab && (r.Header.Get("Private-Token") != "" || !strings.HasPrefix(auth, "Bearer ") || (app && strings.Count(auth, ".") != 2))) {
			t.Errorf("wrong method or credential on %s", target)
		}
		if step.location != "" {
			w.Header().Set("Location", step.location)
		}
		if step.link != "" {
			w.Header().Set("Link", step.link)
		}
		if step.status != 0 {
			w.WriteHeader(step.status)
		}
		if method == "POST" && step.status == http.StatusCreated {
			issued := f.tokens[path.Base(path.Dir(r.URL.Path))]
			if err := json.NewEncoder(w).Encode(map[string]any{"token": issued, "expires_at": time.Now().Add(time.Hour)}); err != nil {
				t.Error(err)
			}
			return
		}
		fmt.Fprint(w, step.body)
	}))
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport)
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		f.dials.Add(1)
		dst := srv.Listener.Addr()
		if strings.HasPrefix(addr, "decoy.example:") {
			dst = decoy.Listener.Addr()
		}
		return (&net.Dialer{}).DialContext(ctx, network, dst.String())
	}
	f.Transport = tr
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.log) != len(replies) || f.foreign.Load() != 0 || (len(replies) == 0 && f.dials.Load() != 0) {
			t.Errorf("got %d requests, %d foreign, %d dials, want %d requests on fixture only: %v", len(f.log), f.foreign.Load(), f.dials.Load(), len(replies), f.log)
		}
	})
	return f
}

func sourceRow(name, ref string) observation {
	return observation{rowFacts: rowFacts{Key: rowKey{Table: "runs", ID: uuid.New()}, Repo: &name, Ref: &ref}}
}

func sourceInstall(ref string, base *string) db.InstallationsRow {
	provider := "github"
	if strings.HasPrefix(ref, "gitlab:") {
		provider = "gitlab"
	}
	return db.InstallationsRow{Provider: provider, InstallationRef: ref, AccountID: uuid.New(), ForgeBaseUrl: base}
}

func (f *sourceFixture) collect(t *testing.T, snap inventory) []scopeEvidence {
	t.Helper()
	out, err := collectSources(t.Context(), f.SourceConfig, snap, func(_ context.Context, r registrations) error { return snap.compare(r) })
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestIdentityHost(t *testing.T) {
	for _, tt := range []struct {
		name, provider, base, host string
		want                       error
	}{
		{"public", "github", "https://API.GitHub.com/", "github.com", nil},
		{"GHES", "github", "https://GH.example/api/v3", "gh.example", nil},
		{"apiPrefix", "github", "https://api.gh.example/api/v3", "api.gh.example", nil},
		{"port", "github", "https://api.github.com:443", "api.github.com:443", nil},
		{"GitLab", "gitlab", "https://api.github.com", "api.github.com", nil},
		{"invalidScheme", "github", "http://gh.example", "", errUnsafeBase},
		{"userinfo", "github", "https://user@gh.example", "", errUnsafeBase},
		{"query", "github", "https://gh.example?", "", errUnsafeBase},
		{"fragment", "github", "https://gh.example#x", "", errUnsafeBase},
		{"missingHost", "github", "https:///api", "", errUnsafeBase},
		{"emptyHost", "github", "https://:443", "", errUnsafeBase},
		{"emptyPort", "github", "https://gh.example:", "", errUnsafeBase},
		{"double", "github", "https://gh.example//", "", errUnsafeBase},
		{"portZero", "github", "https://gh.example:0", "", errUnsafeBase},
		{"portRange", "github", "https://gh.example:65536", "", errUnsafeBase},
		{"portAlias", "github", "https://gh.example:0443", "", errUnsafeBase},
		{"ambiguous", "github", "https://gh.example/a/../api", "", errUnsafeBase},
		{"escaped", "github", "https://gh.example/a%2fb", "", errUnsafeBase},
		{"space", "github", "https://gh.example/a b", "", errUnsafeBase},
		{"residency", "github", "https://api.tenant.ghe.com:888", "", errResidency},
		{"residencyDot", "github", "https://API.TENANT.GHE.COM.", "", errResidency},
		{"enterprise", "github", "https://tenant.ghe.com/api/v3", "tenant.ghe.com", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host, _, err := identityEndpoint(tt.provider, tt.base)
			if host != tt.host || err != tt.want {
				t.Fatalf("host=%q err=%v", host, err)
			}
		})
	}
	for name, override := range map[string]string{"sameAuthorityDifferentRoots": "https://api.github.com/other", "collapsed": "https://github.com"} {
		t.Run(name, func(t *testing.T) {
			f := fakeSources(t)
			var snap inventory
			snap.Installations = []db.InstallationsRow{sourceInstall("7", &override)}
			if _, err := freezeRoutes(f.SourceConfig, snap); err == nil || !strings.Contains(err.Error(), "ambiguous API roots") {
				t.Fatalf("root collision: %v", err)
			}
		})
	}
}

func TestSources_SnapshotRejectsNoncanonicalRefs(t *testing.T) {
	for name, bad := range map[string]string{"07Only": "07", "07and7": "07", "gitlab09": "gitlab:09", "sign": "+7", "overflow": "9223372036854775808", "zero": "0", "badScheme": "github:7", "spaces": " 7"} {
		t.Run(name, func(t *testing.T) {
			f := fakeSources(t)
			snap := inventory{Rows: []observation{sourceRow("a/b", "7")}}
			snap.Installations = []db.InstallationsRow{sourceInstall(bad, nil)}
			if name == "07and7" {
				snap.Installations = append(snap.Installations, sourceInstall("7", nil))
			}
			out, err := collectSources(t.Context(), f.SourceConfig, snap, func(context.Context, registrations) error { return nil })
			if !errors.Is(err, errRegistry) || out != nil || f.dials.Load() != 0 {
				t.Fatalf("registry err=%v dials=%d", err, f.dials.Load())
			}
		})
	}
}

func TestNewBackfillClients_Wiring(t *testing.T) {
	base := "https://gh.example:8443/api/v3/"
	f := fakeSources(t, mintReply("gh.example:8443/api/v3", "7"), reply("gh.example:8443/api/v3"+list1, noRepos))
	f.GitHubAllowedHosts = []string{"gh.example"}
	r := f.route("github", forge.FromRef("7"), &base)
	c := newBackfillClients(f.SourceConfig, r)
	f.GitHubAllowedHosts[0] = "other.example"
	if c.rest.HTTP == c.app.HTTP || c.app.HTTP == c.mint.HTTP || c.mint.HTTP == c.rest.HTTP {
		t.Fatal("shared HTTP client")
	}
	for _, hc := range []*http.Client{c.rest.HTTP, c.app.HTTP, c.mint.HTTP} {
		if hc == http.DefaultClient || hc.Timeout != 30*time.Second || hc.CheckRedirect == nil || hc.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Fatal("missing bounded no-follow policy")
		}
	}
	for _, hosts := range [][]string{c.mint.AllowedInstallationHosts, c.rest.AllowedInstallationHosts, c.app.AllowedInstallationHosts} {
		if !slices.Equal(hosts, []string{"gh.example"}) {
			t.Fatalf("unpinned allowlist %v", hosts)
		}
	}
	if c.app.BaseURL != "https://gh.example:8443/api/v3" || c.mint.BaseURL != c.app.BaseURL || c.rest.BaseURL != c.app.BaseURL {
		t.Fatal("API roots differ")
	}
	if _, err := c.rest.ListInstallationRepositories(t.Context(), r.Scope, 50); err != nil {
		t.Fatal(err)
	}
}

type testSourceTokens struct {
	calls int
	value string
}

func (s *testSourceTokens) Token(context.Context, int64) (string, error) {
	s.calls++
	return s.value, nil
}

func TestNewBackfillClients_MintLegAllowlist(t *testing.T)   { testSourcePolicy(t, "mint") }
func TestNewBackfillClients_RESTLegAllowlist(t *testing.T)   { testSourcePolicy(t, "rest") }
func TestNewBackfillClients_AppLegAllowlist(t *testing.T)    { testSourcePolicy(t, "app") }
func TestNewBackfillClients_GitLabLegAllowlist(t *testing.T) { testSourcePolicy(t, "gitlab") }

func testSourcePolicy(t *testing.T, leg string) {
	for _, tt := range []struct{ name, allow, base, want string }{
		{"exact", "gh.example", "https://gh.example:8443", ""},
		{"suffix", ".example", "https://gh.example:8443", ""},
		{"nearSuffix", ".gh.example", "https://notgh.example", "allowlist"},
		{"resolver", "", "https://gh.example", "unexpected credential scope"},
		{"malformed", "", "http://gh.example", "unsafe repository API base"},
		{"username", "", "https://user@gh.example", "unsafe repository API base"},
		{"default", "other.example", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider, ref := "github", "7"
			if leg == "gitlab" {
				provider, ref = "gitlab", "gitlab:9"
			}
			host := "gh.example:8443"
			var override *string
			if tt.base != "" {
				override = &tt.base
			}
			target := map[string]string{"mint": mint7, "rest": list1, "app": "/repos/Acme/New/installation", "gitlab": "/api/v4/projects/9"}[leg]
			body := map[string]string{"rest": noRepos, "app": `{"id":7}`, "gitlab": project9}[leg]
			var steps []sourceReply
			if tt.want == "" {
				step := reply(host+target, body)
				if leg == "mint" {
					step.status = 201
				}
				steps = append(steps, step)
			}
			f := fakeSources(t, steps...)
			f.GitHubAPIBase, f.GitLabBaseURL = "https://"+host, "https://"+host
			if tt.allow != "" {
				if leg == "gitlab" {
					f.GitLabAllowedHosts = []string{tt.allow}
				} else {
					f.GitHubAllowedHosts = []string{tt.allow}
				}
			}
			scope := forge.FromRef(ref)
			r := f.route(provider, scope, override)
			if tt.name == "resolver" {
				r.Scope = forge.FromRef("8")
			}
			c := newBackfillClients(f.SourceConfig, r)
			if leg == "gitlab" && tt.name == "exact" {
				f.GitLabAllowedHosts[0] = "unrelated.example"
			}
			tokens := &testSourceTokens{value: f.tokens["7"]}
			ctx := t.Context()
			var err error
			switch leg {
			case "mint":
				_, err = c.mint.IssueInstallationToken(ctx, 7)
			case "rest":
				c.rest.Tokens = tokens
				_, err = c.rest.ListInstallationRepositories(ctx, scope, 50)
			case "app":
				_, err = c.app.GetRepositoryInstallation(ctx, scope, repoRef("Acme/New"))
			case "gitlab":
				client, e := c.lab.Client(ctx, ref, "synthetic-lab")
				err = e
				if err == nil {
					_, err = client.GetProjectIdentityByID(ctx, 9)
				}
			}
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) || tokens.calls != 0 || f.dials.Load() != 0 {
				t.Fatalf("policy err=%v tokens=%d dials=%d", err, tokens.calls, f.dials.Load())
			}
		})
	}
}

func TestNewBackfillClients_NoFollowEveryGitHubPath(t *testing.T) {
	for name, target := range map[string]string{"mint307": mint7, "app302": "/repos/Acme/New/installation", "list302": list1, "path301": "/repos/Acme/New", "id302": "/repositories/202"} {
		t.Run(name, func(t *testing.T) {
			step := sourceReply{target: ghHost + target, status: 302, location: "https://decoy.example/repositories/202"}
			if name == "mint307" {
				step.status = 307
			}
			if name == "path301" {
				step.status = 301
				step.location = "https://decoy.example/other"
			}
			f := fakeSources(t, step)
			scope := forge.FromRef("7")
			c := newBackfillClients(f.SourceConfig, f.route("github", scope, nil))
			c.rest.Tokens = &testSourceTokens{value: f.tokens["7"]}
			ctx := t.Context()
			var err error
			switch name {
			case "mint307":
				_, err = c.mint.IssueInstallationToken(ctx, 7)
			case "app302":
				_, err = c.app.GetRepositoryInstallation(ctx, scope, repoRef("Acme/New"))
			case "list302":
				_, err = c.rest.ListInstallationRepositories(ctx, scope, 50)
			case "path301":
				_, err = c.rest.LookupRepositoryIdentity(ctx, scope, repoRef("Acme/New"))
			case "id302":
				_, err = c.rest.GetRepositoryByID(ctx, scope, 202)
			}
			if err == nil || f.foreign.Load() != 0 || f.dials.Load() != 1 {
				t.Fatalf("redirect err=%v foreign=%d dials=%d", err, f.foreign.Load(), f.dials.Load())
			}
		})
	}
}

// Exercise the dedicated clients without the identity methods' second
// redirect guard. Otherwise removing the outer policy is invisible.
func TestNewBackfillClients_DirectRedirectPolicy(t *testing.T) {
	for _, leg := range []string{"app", "rest"} {
		t.Run(leg, func(t *testing.T) {
			f := fakeSources(t, sourceReply{target: ghHost + appNew, status: 302, location: "https://decoy.example/other"})
			c := newBackfillClients(f.SourceConfig, f.route("github", forge.FromRef("7"), nil))
			hc := c.app.HTTP
			if leg == "rest" {
				hc = c.rest.HTTP
			}
			req, err := http.NewRequestWithContext(t.Context(), "GET", "https://"+ghHost+appNew, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", fmt.Sprintf("Bearer %s.%s.%s", rand.Text(), rand.Text(), rand.Text()))
			resp, err := hc.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 302 || f.foreign.Load() != 0 {
				t.Fatalf("status=%d foreign=%d", resp.StatusCode, f.foreign.Load())
			}
		})
	}
}

func TestSources_DeploymentRoutes(t *testing.T) {
	for _, name := range []string{"local", "tenant", "gitlab", "noScope", "registered", "emptyOverride", "defaults", "normalized", "separateProviders"} {
		t.Run(name, func(t *testing.T) {
			f := fakeSources(t)
			snap := inventory{Rows: []observation{sourceRow("acme/new", "7")}}
			count, ref := 1, "7"
			switch name {
			case "tenant":
				id := uuid.New()
				snap.Rows[0].AccountID = &id
				ref = ""
			case "gitlab":
				snap.Rows[0] = sourceRow("acme/new", "gitlab:9")
				ref = ""
			case "noScope":
				snap.Rows[0].Ref = nil
				ref = ""
			case "registered":
				snap.Installations = []db.InstallationsRow{sourceInstall("7", nil)}
			case "emptyOverride":
				ref = ""
				empty := ""
				snap.Installations = []db.InstallationsRow{sourceInstall("7", &empty)}
				count = 2
			case "defaults":
				f.GitHubAPIBase = "https://gh.example/api/v3"
			case "normalized":
				base := "https://API.GitHub.com/"
				snap.Installations = []db.InstallationsRow{sourceInstall("7", &base)}
			case "separateProviders":
				f.GitLabBaseURL, f.GitLabToken = "https://api.github.com", "synthetic-lab"
				count = 2
			}
			routes, err := freezeRoutes(f.SourceConfig, snap)
			if err != nil || len(routes) != count || routes[0].Scope.Ref() != ref {
				t.Fatalf("routes=%d error=%v", len(routes), err)
			}
			if name == "emptyOverride" && routes[1].problem != errUnsafeBase {
				t.Fatal("empty override accepted")
			}
			if name == "defaults" && routes[0].root != "https://gh.example/api/v3" {
				t.Fatal("lost deployment base")
			}
			if name == "normalized" && routes[0].root != "https://api.github.com" {
				t.Fatal("root not canonical")
			}
		})
	}
}
