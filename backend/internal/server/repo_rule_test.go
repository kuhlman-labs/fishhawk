package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// repoRuleUserID is the numeric forge ID test sessions are bound to and
// repoRuleIDP reports by default.
const repoRuleUserID int64 = 4242

// repoRuleSession is a browser session for subject bound to repoRuleUserID.
func repoRuleSession(subject string) *Identity {
	return &Identity{Subject: subject, SessionID: "sess-" + subject, sessionForgeUserID: repoRuleUserID}
}

// withRepoRule puts content on the default branch of every repository s reads
// (nil = no file there).
func withRepoRule(s *Server, content []byte) *Server {
	s.readRepoRule = func(context.Context, string) ([]byte, string, error) {
		if content == nil {
			return nil, "", errRepoRuleMissing
		}
		return content, "github.com", nil
	}
	return s
}

// repoRuleIDP adds PermissionIdentity to fakeIdentityProvider: the tier comes
// with the numeric ID of its holder. holders, when set, is the answer to call
// i (the last repeats).
type repoRuleIDP struct {
	*fakeIdentityProvider
	holders []identity.ForgeUser
	perms   []identity.Permission // like holders; empty = the fake's perm
	calls   int
	ctxs    []context.Context
}

func (p *repoRuleIDP) VerifyDeviceIdentity(context.Context, string) (identity.ForgeUser, error) {
	return identity.ForgeUser{}, errors.New("not used")
}

func (p *repoRuleIDP) PermissionIdentity(ctx context.Context, repo, subject string) (identity.ForgeUser, identity.Permission, error) {
	i := p.calls
	p.calls++
	p.ctxs = append(p.ctxs, ctx)
	perm, err := p.PermissionLevel(ctx, repo, subject)
	if err != nil {
		return identity.ForgeUser{}, identity.PermissionNone, err
	}
	if len(p.perms) > 0 {
		perm = p.perms[min(i, len(p.perms)-1)]
	}
	if len(p.holders) > 0 {
		return p.holders[min(i, len(p.holders)-1)], perm, nil
	}
	return repoRuleHolder(subject, repoRuleUserID), perm, nil
}

func (p *repoRuleIDP) ResolveMembership(ctx context.Context, group, subject string) (bool, error) {
	p.ctxs = append(p.ctxs, ctx)
	return p.fakeIdentityProvider.ResolveMembership(ctx, group, subject)
}

func repoRuleHolder(subject string, id int64) identity.ForgeUser {
	return identity.ForgeUser{Provider: identity.ProviderOf(subject), Host: "github.com", Subject: subject, UserID: id}
}

// repoRuleAccounts is the account registry's lister: provider rows by owner.
type repoRuleAccounts struct {
	providers []string
	err       error
}

func (a repoRuleAccounts) ListAccountsByAccountKey(_ context.Context, owner string) ([]accountdb.Account, error) {
	var rows []accountdb.Account
	for _, p := range a.providers {
		rows = append(rows, accountdb.Account{Provider: p, AccountKey: owner})
	}
	return rows, a.err
}

// repoRuleRegistry is the real resolver over an owner registered on providers.
func repoRuleRegistry(providers ...string) ProviderResolver {
	return account.NewResolver(repoRuleAccounts{providers: providers})
}

// repoRuleBareResolver cannot tell why an owner did not resolve.
type repoRuleBareResolver struct{}

func (repoRuleBareResolver) ResolveProvider(context.Context, string) (string, bool, error) {
	return "", false, nil
}

// TestClassifyRepoRule_Outcomes pins one case per outcome AND per
// undeterminable basis: a rule that cannot be read is NEVER trivial.
func TestClassifyRepoRule_Outcomes(t *testing.T) {
	trivial, admin := captainApprovalSpec([2]string{}), captainApprovalSpec([2]string{"admin", ""})
	member := captainApprovalSpec([2]string{"", "acme/leads"})
	one := func() run.Repository { return &captainRunRepo{rows: []*run.Run{captainRunRow(nil)}} }
	admits := func(holders ...identity.ForgeUser) *repoRuleIDP {
		return &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin, member: true}, holders: holders}
	}
	gitlabRow := captainRunRow(nil)
	gitlabRow.InstallationRef = new("gitlab:12")
	const claimant = "github:claimant"
	session := func(host string) Identity {
		id := repoRuleSession(claimant)
		if host != "" {
			id.cookieForgeUser = repoRuleHolder(claimant, repoRuleUserID)
			id.cookieForgeUser.Host = host
		}
		return *id
	}
	device := Identity{Subject: claimant, TokenID: "t", Scopes: []string{"adr:ratify"}, forgeProvider: "github", forgeHost: "github.com", forgeUserID: repoRuleUserID}
	cases := []struct {
		name      string
		runs      func() run.Repository
		forges    ProviderResolver
		rule      []byte
		ruleErr   error
		idp       identity.IdentityProvider
		id        Identity
		subjects  []*run.Run
		want      captain.PredicateOutcome // zero: undeterminable
		wantBasis string
		retryable bool
	}{
		{name: "no run repository", runs: func() run.Repository { return nil }, rule: trivial, wantBasis: repoRuleNoRunRepository},
		{name: "list runs failed", runs: func() run.Repository { return &captainRunRepo{err: errors.New("db down")} }, rule: trivial, wantBasis: repoRuleListRunsFailed, retryable: true},
		{name: "no run", runs: func() run.Repository { return &captainRunRepo{} }, rule: trivial, wantBasis: repoRuleNoRun},
		{name: "no rule on the default branch", wantBasis: repoRuleMissing},
		{name: "default branch unreadable", ruleErr: errors.New("forge down"), wantBasis: repoRuleUnavailable, retryable: true},
		{name: "no forge client", ruleErr: errRepoRuleSourceUnconfigured, wantBasis: repoRuleSourceUnconfigured},
		{name: "malformed rule", rule: []byte("version: [not yaml"), wantBasis: repoRuleUnparseable},
		{name: "legacy approvers gate", rule: []byte(dashSpec), wantBasis: repoRuleLegacyApprovers},
		{name: "trivial", rule: trivial, want: captain.PredicateTrivial, wantBasis: captainTrivialBasis},
		{name: "registered on github", forges: repoRuleRegistry("github"), rule: trivial, want: captain.PredicateTrivial, wantBasis: captainTrivialBasis},
		{name: "owner not registered", forges: repoRuleRegistry(), rule: trivial, want: captain.PredicateTrivial, wantBasis: captainTrivialBasis},
		{name: "owner not registered, app not installed", forges: repoRuleRegistry(), wantBasis: repoRuleMissing},
		{name: "owner not registered, run of another forge", runs: func() run.Repository { return &captainRunRepo{rows: []*run.Run{gitlabRow}} },
			forges: repoRuleRegistry(), rule: trivial, wantBasis: repoRuleSourceUnsupported},
		{name: "owner registered on two forges", forges: repoRuleRegistry("github", "gitlab"), rule: trivial, wantBasis: repoRuleForgeUnproven},
		{name: "resolver cannot tell", forges: repoRuleBareResolver{}, rule: trivial, wantBasis: repoRuleForgeUnproven},
		{name: "newest run of another forge", runs: func() run.Repository { return &captainRunRepo{rows: []*run.Run{gitlabRow}} },
			forges: repoRuleRegistry("github"), rule: trivial, wantBasis: repoRuleSourceUnsupported},
		{name: "subject run of another forge", subjects: []*run.Run{gitlabRow}, forges: repoRuleRegistry("github"), rule: trivial, wantBasis: repoRuleSourceUnsupported},
		{name: "registered on gitlab", forges: repoRuleRegistry("gitlab"), rule: trivial, wantBasis: repoRuleSourceUnsupported},
		{name: "forge lookup failed", forges: account.NewResolver(repoRuleAccounts{err: errors.New("db down")}), rule: trivial, wantBasis: repoRuleUnavailable, retryable: true},
		{name: "satisfied", rule: admin, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin}}, want: captain.PredicateNonTrivialSatisfied, wantBasis: "min_permission:admin"},
		{name: "satisfied with a device credential", rule: admin, id: device, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin}}, want: captain.PredicateNonTrivialSatisfied, wantBasis: "min_permission:admin"},
		{name: "rejected", rule: admin, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionRead}}, want: captain.PredicateNonTrivialRejected, wantBasis: "min_permission:admin"},
		{name: "no access at all", rule: admin, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionNone}, holders: []identity.ForgeUser{{}}}, want: captain.PredicateNonTrivialRejected, wantBasis: "min_permission:admin"},
		{name: "identity unavailable", rule: admin, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{permErr: identity.ErrRateLimited}}, wantBasis: repoRuleIdentityUnavailable, retryable: true},
		{name: "identity unconfigured", rule: admin, wantBasis: repoRuleIdentityUnconfig},
		{name: "provider names no holder", rule: admin, idp: &fakeIdentityProvider{perm: identity.PermissionAdmin}, wantBasis: repoRuleIdentityUnconfig},
		{name: "credential without a numeric ID", rule: admin, id: Identity{Subject: claimant, TokenID: "t"}, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin}}, wantBasis: repoRuleIdentityUnproven},
		{name: "ordinary sign-in token with a numeric ID", rule: admin, id: Identity{Subject: claimant, TokenID: "t", AuthMethod: "oauth", Scopes: []string{"write:runs"}, forgeProvider: "github", forgeHost: "github.com", forgeUserID: repoRuleUserID}, idp: admits(), wantBasis: repoRuleIdentityUnproven},
		{name: "session without a numeric ID", rule: admin, id: Identity{Subject: claimant, SessionID: "s"}, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin}}, wantBasis: repoRuleIdentityUnproven},
		{name: "credential of another forge", rule: admin, id: *repoRuleSession("gitlab:claimant"), idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin}}, wantBasis: repoRuleIdentityUnproven},
		{name: "session sign-in on another host", rule: admin, id: session("ghe.example"), idp: admits(), wantBasis: repoRuleIdentityMismatch},
		{name: "session sign-in on rule host", rule: admin, id: session("github.com"), idp: admits(), want: captain.PredicateNonTrivialSatisfied, wantBasis: "min_permission:admin"},
		{name: "session sign-in without recorded host", rule: admin, id: session(""), idp: admits(), want: captain.PredicateNonTrivialSatisfied, wantBasis: "min_permission:admin"},
		{name: "different numeric ID", rule: admin, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionAdmin}, holders: []identity.ForgeUser{repoRuleHolder(claimant, 7)}}, wantBasis: repoRuleIdentityMismatch},
		{name: "account on another host", rule: admin, idp: admits(identity.ForgeUser{Provider: "github", Host: "ghe.example", Subject: claimant, UserID: repoRuleUserID}), wantBasis: repoRuleIdentityOtherHost},
		{name: "device credential of another host", rule: admin, id: Identity{Subject: claimant, TokenID: "t", Scopes: []string{"adr:ratify"}, forgeProvider: "github", forgeHost: "ghe.example", forgeUserID: repoRuleUserID},
			idp: admits(), wantBasis: repoRuleIdentityMismatch},
		{name: "identity provider misconfigured", rule: admin, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{permErr: identity.ErrUnsafeBase}}, wantBasis: repoRuleIdentityUnconfig},
		{name: "permission lowered during the membership read", rule: captainApprovalSpec([2]string{"admin", "acme/leads"}), idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{member: true, perm: identity.PermissionAdmin},
			perms: []identity.Permission{identity.PermissionAdmin, identity.PermissionRead}}, want: captain.PredicateNonTrivialRejected, wantBasis: "min_permission:admin;member_of:acme/leads"},
		{name: "member", rule: member, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{member: true, perm: identity.PermissionRead}}, want: captain.PredicateNonTrivialSatisfied, wantBasis: "member_of:acme/leads"},
		{name: "not a member", rule: member, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionRead}}, want: captain.PredicateNonTrivialRejected, wantBasis: "member_of:acme/leads"},
		{name: "membership unreadable", rule: member, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{memberErr: errors.New("forge down"), perm: identity.PermissionRead}}, wantBasis: repoRuleIdentityUnavailable, retryable: true},
		{name: "member with no named holder", rule: member, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{member: true, perm: identity.PermissionNone}, holders: []identity.ForgeUser{{}}}, wantBasis: repoRuleIdentityMismatch},
		{name: "numeric ID changes during the membership read", rule: member, idp: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{member: true, perm: identity.PermissionRead},
			holders: []identity.ForgeUser{repoRuleHolder(claimant, repoRuleUserID), repoRuleHolder(claimant, 7)}}, wantBasis: repoRuleIdentityMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.runs == nil {
				tc.runs = one
			}
			if tc.want == 0 {
				tc.want = captain.PredicateUndeterminable
			}
			if tc.id.Subject == "" {
				tc.id = *repoRuleSession(claimant)
			}
			s := withRepoRule(New(Config{RunRepo: tc.runs(), RepoProviders: tc.forges, IdentityProvider: tc.idp}), tc.rule)
			if tc.ruleErr != nil {
				s.readRepoRule = func(context.Context, string) ([]byte, string, error) { return nil, "", tc.ruleErr }
			}
			got, basis, _ := s.classifyRepoRule(context.Background(), captainUnitRepo, tc.id, tc.subjects...)
			if got != tc.want || basis != tc.wantBasis {
				t.Errorf("classifyRepoRule = (%d, %q), want (%d, %q) (check docs/api/v0.md)", got, basis, tc.want, tc.wantBasis)
			}
			if repoRuleRetryable(basis) != tc.retryable {
				t.Errorf("retryable(%q) = %v, want %v", basis, !tc.retryable, tc.retryable)
			}
		})
	}
}

// TestClassifyRepoRule_RuleComesFromTheDefaultBranch: the default branch
// supplies the whole rule, whatever spec the newest run caches, and the run
// read asks only for one run of the repository.
func TestClassifyRepoRule_RuleComesFromTheDefaultBranch(t *testing.T) {
	trivial, admin := captainApprovalSpec([2]string{}), captainApprovalSpec([2]string{"admin", ""})
	for _, tc := range []struct {
		name           string
		cached, branch []byte
		want           captain.PredicateOutcome
	}{
		{"branch asks for admin", trivial, admin, captain.PredicateNonTrivialRejected},
		{"branch asks for nothing", admin, trivial, captain.PredicateTrivial},
		{"branch carries no file", trivial, nil, captain.PredicateUndeterminable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := &captainRunRepo{rows: []*run.Run{captainRunRow(tc.cached)}}
			s := withRepoRule(New(Config{RunRepo: rr,
				IdentityProvider: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionRead}}}), tc.branch)
			got, basis, _ := s.classifyRepoRule(context.Background(), captainUnitRepo, *repoRuleSession("github:claimant"))
			if got != tc.want {
				t.Errorf("outcome = %d (%s), want %d", got, basis, tc.want)
			}
			if len(rr.filters) != 1 || rr.filters[0].Limit != 1 || rr.filters[0].Repo != captainUnitRepo {
				t.Errorf("ListRuns filters = %+v, want one Limit-1 call for %s", rr.filters, captainUnitRepo)
			}
		})
	}
}

// TestClassifyRepoRule_OneReadSuppliesTheWholeRule: the default branch changes
// on every read. One classification reads it once, so the outcome and the
// returned rule are of one version.
func TestClassifyRepoRule_OneReadSuppliesTheWholeRule(t *testing.T) {
	versions := [][]byte{
		watchHoldPolicySpec([]string{"count: 1\nmembers: [github:carol]"}, nil),
		watchHoldPolicySpec([]string{"count: 1\nmin_permission: admin"}, nil),
	}
	reads := 0
	s := New(Config{RunRepo: &captainRunRepo{rows: []*run.Run{captainRunRow(nil)}},
		IdentityProvider: &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionRead}}})
	s.readRepoRule = func(context.Context, string) ([]byte, string, error) {
		reads++
		return versions[(reads-1)%2], "github.com", nil
	}
	check := func(want captain.PredicateOutcome, wantMembers bool) {
		t.Helper()
		before := reads
		got, basis, rule := s.classifyRepoRule(context.Background(), captainUnitRepo, *repoRuleSession("github:bob"))
		if got != want || rule == nil || watchHoldSpecDeclaresMembers(rule) != wantMembers {
			t.Errorf("= (%d, %q, rule %v), want outcome %d with members %v", got, basis, rule != nil, want, wantMembers)
		}
		if reads != before+1 {
			t.Errorf("default-branch reads = %d, want 1", reads-before)
		}
	}
	check(captain.PredicateTrivial, true)
	check(captain.PredicateNonTrivialRejected, false)
}

// TestClassifyRepoRule_ReadsShareOneDeadline: the rule read, both identity
// observations and the membership read between them carry the same bounded deadline.
func TestClassifyRepoRule_ReadsShareOneDeadline(t *testing.T) {
	idp := &repoRuleIDP{fakeIdentityProvider: &fakeIdentityProvider{perm: identity.PermissionRead, member: true}}
	s := New(Config{RunRepo: &captainRunRepo{rows: []*run.Run{captainRunRow(nil)}}, IdentityProvider: idp})
	var ruleCtx context.Context
	s.readRepoRule = func(ctx context.Context, _ string) ([]byte, string, error) {
		ruleCtx = ctx
		return captainApprovalSpec([2]string{"", "acme/leads"}), "github.com", nil
	}
	if got, basis, _ := s.classifyRepoRule(context.Background(), captainUnitRepo, *repoRuleSession("github:claimant")); got != captain.PredicateNonTrivialSatisfied {
		t.Fatalf("= (%d, %q), want satisfied", got, basis)
	}
	want, ok := ruleCtx.Deadline()
	if !ok || time.Until(want) > repoRuleTimeout {
		t.Fatalf("rule read deadline = %v (set %v), want within %s", want, ok, repoRuleTimeout)
	}
	if len(idp.ctxs) != 3 {
		t.Fatalf("identity reads = %d, want 3", len(idp.ctxs))
	}
	for i, ctx := range idp.ctxs {
		if got, ok := ctx.Deadline(); !ok || !got.Equal(want) {
			t.Errorf("identity read %d deadline = %v, want %v", i, got, want)
		}
	}
}

// repoRuleTransport sends every request to srv and records the host it named.
type repoRuleTransport struct {
	srv   *httptest.Server
	hosts *[]string
}

func (t repoRuleTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	*t.hosts = append(*t.hosts, r.URL.Host)
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host = "http", strings.TrimPrefix(t.srv.URL, "http://")
	return t.srv.Client().Transport.RoundTrip(out)
}

// TestFetchRepoRule drives the real GitHub client against a fake server: the
// request names no ref (the default branch's head), and an absent file or App
// is told apart from a failed read.
func TestFetchRepoRule(t *testing.T) {
	rule := string(captainApprovalSpec([2]string{}))
	cases := []struct {
		name                  string
		installCode, fileCode int
		content               string
		wantErr               error // nil with wantOther false = success
		wantOther             bool
		override              string
		wantHost, wantAPI     string
	}{
		{name: "read", installCode: 200, fileCode: 200, content: rule, wantHost: "github.com", wantAPI: "api.github.com"},
		{name: "read from the installation's own host", installCode: 200, fileCode: 200, content: rule, override: "https://ghe.example", wantHost: "ghe.example", wantAPI: "ghe.example"},
		{name: "installation host not usable", installCode: 200, override: "http://ghe.example", wantErr: errRepoRuleSourceUnconfigured},
		{name: "installation host not allowed", installCode: 200, override: "https://other.example", wantErr: errRepoRuleSourceUnconfigured},
		{name: "oversized reply", installCode: 200, fileCode: 200, content: rule + strings.Repeat("#", 9<<20), wantOther: true},
		{name: "empty file", installCode: 200, fileCode: 200, content: " \n", wantErr: errRepoRuleMissing},
		{name: "no file", installCode: 200, fileCode: 404, wantErr: errRepoRuleMissing},
		{name: "app not installed", installCode: 404, wantErr: errRepoRuleMissing},
		{name: "installation read failed", installCode: 502, wantOther: true},
		{name: "file read failed", installCode: 200, fileCode: 502, wantOther: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hosts []string
			mux := http.NewServeMux()
			mux.HandleFunc("/repos/acme/app/installation", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.installCode)
				_, _ = w.Write([]byte(`{"id":9}`))
			})
			mux.HandleFunc("/repos/acme/app/contents/"+githubclient.WorkflowSpecPath, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("ref") {
					t.Errorf("read named ref %q, want the default branch", r.URL.Query().Get("ref"))
				}
				w.WriteHeader(tc.fileCode)
				_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "sha": "s",
					"path": githubclient.WorkflowSpecPath, "content": base64.StdEncoding.EncodeToString([]byte(tc.content))})
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			client := githubclient.New(seamTokenProvider{})
			client.HTTP = &http.Client{Transport: repoRuleTransport{srv: srv, hosts: &hosts}}
			client.AppJWT = func() (string, error) { return "jwt", nil }
			if tc.override != "" {
				client.AllowedInstallationHosts = []string{"ghe.example"}
				client.ResolveBaseURL = func(context.Context, string) (string, error) { return tc.override, nil }
			}
			got, host, err := New(Config{GitHub: client}).readRepoRule(context.Background(), "acme/app")
			switch {
			case tc.wantOther:
				if err == nil || errors.Is(err, errRepoRuleMissing) {
					t.Errorf("err = %v, want a read failure", err)
				}
			case !errors.Is(err, tc.wantErr):
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			case err == nil && (string(got) != rule || host != tc.wantHost || hosts[len(hosts)-1] != tc.wantAPI):
				t.Errorf("read %d bytes, host %q, from %v; want the rule, %q, from %q", len(got), host, hosts, tc.wantHost, tc.wantAPI)
			}
		})
	}
	noJWT, noTokens := githubclient.New(seamTokenProvider{}), githubclient.New(nil)
	noTokens.AppJWT = func() (string, error) { return "jwt", nil }
	for name, client := range map[string]*githubclient.Client{"no client": nil, "no App key": noJWT, "no token provider": noTokens} {
		if _, _, err := New(Config{GitHub: client}).readRepoRule(context.Background(), "acme/app"); !errors.Is(err, errRepoRuleSourceUnconfigured) {
			t.Errorf("%s: err = %v, want errRepoRuleSourceUnconfigured", name, err)
		}
	}
}

// TestCaptain_ClaimRefusalNamesTheRemedy: the claim says whether a retry may
// help, and what to do otherwise.
func TestCaptain_ClaimRefusalNamesTheRemedy(t *testing.T) {
	f := newCaptainPG(t, &fakeIdentityProvider{perm: identity.PermissionAdmin})
	const repo = "acme/remedy"
	claim := func(id *Identity) errorEnvelope {
		t.Helper()
		w := serveCaptain(t, f.srv, http.MethodPost, "/v0/captain/claim", captainBody(repo), id)
		var env errorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("claim = %d %s, want 422", w.Code, w.Body.String())
		}
		return env
	}
	f.seedRule(t, repo, captainApprovalSpec([2]string{"admin", ""}))
	env := claim(&Identity{Subject: "github:bob", TokenID: "t", Scopes: []string{"write:approvals"}})
	if env.Error.Details["predicate_basis"] != repoRuleIdentityUnproven || env.Error.Details["retryable"] != false ||
		!strings.Contains(env.Error.Message, "sign in to the Web UI") {
		t.Errorf("no numeric ID: %+v, want the Web UI remedy and retryable false", env.Error)
	}
	f.srv.readRepoRule = func(context.Context, string) ([]byte, string, error) { return nil, "", errors.New("forge down") }
	env = claim(repoRuleSession("github:bob"))
	if env.Error.Details["predicate_basis"] != repoRuleUnavailable || env.Error.Details["retryable"] != true ||
		!strings.Contains(env.Error.Message, "try again") {
		t.Errorf("unreadable: %+v, want a retry hint and retryable true", env.Error)
	}
	if n := len(f.chain(t, repo)); n != 0 {
		t.Errorf("chain has %d entries, want 0", n)
	}
}

// TestAllStopRelease_GitLabRepository: the captain tier's rule cannot be read
// for a GitLab repository, so it releases nothing there. The engager and the
// sitting captain still can.
func TestAllStopRelease_GitLabRepository(t *testing.T) {
	f := newAllStopPG(t, &fakeIdentityProvider{perm: identity.PermissionAdmin})
	f.seedRule(t, allStopVerbRepo, trivialSpec)
	f.srv.cfg.RepoProviders = repoRuleRegistry("gitlab")
	f.seedCaptain(t, allStopVerbRepo, "gitlab:cap")
	release := func(stopID string, id Identity) *httptest.ResponseRecorder {
		return serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stopID), id)
	}
	stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "gitlab:owner", "maintenance")
	w := release(stop.StopID, allStopHuman("gitlab:other", ""))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), repoRuleSourceUnsupported) || !strings.Contains(w.Body.String(), `"remedy"`) {
		t.Fatalf("captain tier = %d %s; want 403 %s with a remedy", w.Code, w.Body.String(), repoRuleSourceUnsupported)
	}
	if w = release(stop.StopID, allStopHuman("gitlab:owner", "")); w.Code != http.StatusOK {
		t.Fatalf("engager = %d %s; want 200", w.Code, w.Body.String())
	}
	stop = engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "gitlab:owner", "maintenance")
	if w = release(stop.StopID, allStopHuman("gitlab:cap", "")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"release_basis":"captain"`) {
		t.Fatalf("sitting captain = %d %s; want 200 basis captain", w.Code, w.Body.String())
	}
}

// TestWatchHoldPolicy_RefusalNamesTheCaptainTierRemedy: a refused clear says
// how to reach the captain tier, and never points at a clear in the Web UI. A
// held run of another forge is not judged by the GitHub repository's rule.
func TestWatchHoldPolicy_RefusalNamesTheCaptainTierRemedy(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec(nil, []string{"count: 1\nmin_permission: admin"}), &fakeIdentityProvider{perm: identity.PermissionAdmin})
	auth, ref := f.authorize(watchHoldStaticToken("github:bob", "write:approvals"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if remedy, _ := ref.Details["remedy"].(string); !strings.Contains(remedy, "ask the sitting captain, or sign in to the Web UI and claim the seat") {
		t.Errorf("remedy = %q", remedy)
	}
	withRepoRule(f.s, watchHoldPolicySpec(nil, []string{"count: 1"}))
	f.held.InstallationRef = new("gitlab:12")
	f.s.cfg.RunRepo = &captainRunRepo{rows: []*run.Run{captainRunRow(nil)}}
	auth, ref = f.authorize(watchHoldSession("github:bob"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if basis, _ := watchHoldLegBasis(ref, dispatchHoldAuthorityCaptainTier); basis != repoRuleSourceUnsupported {
		t.Errorf("captain tier basis = %q, want %s", basis, repoRuleSourceUnsupported)
	}
}

// TestWatchHoldPolicy_OneRuleReadPerDecision: the hold clear judges the tier
// and its members exception from one read, while the default branch changes on
// every read.
func TestWatchHoldPolicy_OneRuleReadPerDecision(t *testing.T) {
	members := watchHoldPolicySpec([]string{"count: 1\nmembers: [github:carol]"}, nil)
	open := watchHoldPolicySpec(nil, []string{"count: 1"})
	f := newWatchHoldPolicyFixture(t, members, nil)
	reads := 0
	f.s.readRepoRule = func(context.Context, string) ([]byte, string, error) {
		reads++
		return [][]byte{members, open}[(reads-1)%2], "github.com", nil
	}
	auth, ref := f.authorize(watchHoldSession("github:bob"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if reads != 1 {
		t.Fatalf("reads = %d, want 1", reads)
	}
	auth, ref = f.authorize(watchHoldSession("github:bob"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityCaptainTier)
	if reads != 2 {
		t.Fatalf("reads = %d, want 2", reads)
	}
}
