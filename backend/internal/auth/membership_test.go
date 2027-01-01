package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// Exercise the same paired token, profile and membership clients as the
// callback. Even the residency authorities dial only this private server.
type membershipForge struct {
	keys      []string
	err       error
	calls     atomic.Int32
	redirects atomic.Int32
	host      string
	option    auth.OAuthOption
	lister    auth.ForgeMembershipLister
	client    interface {
		ExchangeForSession(context.Context, string) (auth.OAuthExchange, error)
		FetchSessionProfile(context.Context, auth.OAuthExchange) (*auth.GitHubProfile, error)
	}
}

func newMembershipForge(t *testing.T, provider, mode string) *membershipForge {
	t.Helper()
	f := &membershipForge{}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"access_token":%q}`, r.FormValue("code"))
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		login := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		fmt.Fprintf(w, `{"id":42,"login":%q,"username":%q}`, login, login)
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		f.redirects.Add(1)
		http.Redirect(w, r, "/user", http.StatusTemporaryRedirect)
	})
	list := func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if mode == "list-redirect" && r.URL.Path != "/final" {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			return
		}
		if f.err != nil {
			http.Error(w, f.err.Error(), http.StatusServiceUnavailable)
			return
		}
		rows := make([]map[string]string, 0, len(f.keys))
		for _, key := range f.keys {
			rows = append(rows, map[string]string{"login": key, "full_path": key})
		}
		if err := json.NewEncoder(w).Encode(rows); err != nil {
			t.Error(err)
		}
	}
	mux.HandleFunc("/orgs", list)
	mux.HandleFunc("/api/v4/groups", list)
	mux.HandleFunc("/final", list)
	start := httptest.NewTLSServer
	if mode == "unsupported" {
		start = httptest.NewServer
	}
	srv := start(mux)
	t.Cleanup(srv.Close)
	f.host = srv.Listener.Addr().String()
	issuer, api := srv.URL, srv.URL
	transport := srv.Client().Transport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	if mode == "residency" {
		issuer, api = "https://acme.ghe.com", "https://api.acme.ghe.com"
		transport.TLSClientConfig.ServerName = "example.com"
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, f.host)
		}
	}
	f.option = auth.WithOAuthTransport(transport)
	user := api + "/user"
	if mode == "uncertain" {
		user = api + "/redirect"
	}
	f.configure(provider, issuer, api, user)
	return f
}

func (f *membershipForge) configure(provider, issuer, api, user string) {
	if provider == "github" {
		gh := auth.NewGitHubOAuth("id", "secret", "cb", auth.OAuthURLs{
			AuthorizeURL: issuer + "/authorize", TokenURL: issuer + "/token", UserURL: user, OrgsURL: api + "/orgs",
		}, f.option)
		f.client, f.lister = gh, gh
	} else {
		f.client = auth.NewGitLabOAuth(issuer, "id", "secret", "cb", auth.GitLabOAuthURLs{
			TokenURL: issuer + "/token", UserURL: user,
		}, f.option)
		f.lister = auth.NewGitLabMembershipLister(api, f.option)
	}
}

func (f *membershipForge) profile(t *testing.T, login string) auth.GitHubProfile {
	t.Helper()
	exchange, err := f.client.ExchangeForSession(t.Context(), login)
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.client.FetchSessionProfile(t.Context(), exchange)
	if err != nil || p.Login != login || p.ID != 42 {
		t.Fatalf("profile = %+v, err = %v", p, err)
	}
	return *p
}

func newMembershipFixture(t *testing.T) (*pgxpool.Pool, *membershipForge, auth.MembershipResolver) {
	return membershipFixture(t, "github")
}

func newEMUFixture(t *testing.T) (*pgxpool.Pool, *membershipForge, auth.MembershipResolver) {
	return membershipFixture(t, "github", auth.WithEMUOAuthHost("https://acme.ghe.com/login/oauth/authorize"))
}

func newGitLabFixture(t *testing.T) (*pgxpool.Pool, *membershipForge, auth.MembershipResolver) {
	return membershipFixture(t, "gitlab")
}

func membershipFixture(t *testing.T, provider string, opts ...auth.ResolverOption) (*pgxpool.Pool, *membershipForge, auth.MembershipResolver) {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := newMembershipForge(t, provider, "direct")
	return pool, f, auth.NewMembershipResolver(auth.NewAccountMembershipStore(accountdb.New(pool)),
		map[string]auth.ForgeMembershipLister{provider: f.lister}, opts...)
}

// seedGitHubAccount inserts a github account with the given
// granularity and auto-join policy role (nil = no policy).
func seedGitHubAccount(t *testing.T, pool *pgxpool.Pool, key, granularity string, autoJoinRole *string) uuid.UUID {
	t.Helper()
	return seedProviderAccount(t, pool, "github", key, granularity, autoJoinRole)
}

func seedProviderAccount(t *testing.T, pool *pgxpool.Pool, provider, key, granularity string, autoJoinRole *string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key, granularity, auto_join_role)
		 VALUES ($1, $2, $3, $4, $5)`,
		id, provider, key, granularity, autoJoinRole,
	); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return id
}

// seedMember inserts an account_members row with an explicit origin.
func seedMember(t *testing.T, pool *pgxpool.Pool, accountID uuid.UUID, memberRef, origin string) {
	t.Helper()
	seedMemberFor(t, pool, "github", accountID, memberRef, origin)
}

func seedMemberFor(t *testing.T, pool *pgxpool.Pool, provider string, accountID uuid.UUID, memberRef, origin string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO account_members (id, account_id, provider, member_ref, origin)
		 VALUES ($1, $2, $3, $4, $5)`,
		uuid.New(), accountID, provider, memberRef, origin,
	); err != nil {
		t.Fatalf("seed member: %v", err)
	}
}

func resolve(t *testing.T, r auth.MembershipResolver, f *membershipForge) ([]uuid.UUID, error) {
	t.Helper()
	return r.ResolveAccounts(t.Context(), "github", "octocat", f.profile(t, "octocat"))
}

// (a) An invited row admits with the forge lister ERRORING — the
// DB-only path: forge availability can never lock out an invited
// member.
func TestMembership_InvitedRowAdmits_ForgeErroring(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	accountID := seedGitHubAccount(t, pool, "acme-corp", "organization", nil)
	seedMember(t, pool, accountID, "octocat", auth.MemberOriginInvited)
	lister.err = errors.New("github is down")

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Errorf("admitted = %v, want [%s]", got, accountID)
	}
}

// An invited row admits WITHOUT the forge lister being called at all —
// the stronger 'not called' assertion (mirrors the GitLab-deny check)
// proving invited admission is forge-INDEPENDENT, not merely
// forge-error-tolerant (ADR-057 Amendment A2). The lister here would
// SUCCEED; admission must still make no forge call.
func TestMembership_InvitedRowAdmits_ForgeNeverCalled(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	accountID := seedGitHubAccount(t, pool, "acme-corp", "organization", nil)
	seedMember(t, pool, accountID, "octocat", auth.MemberOriginInvited)
	lister.keys = []string{"acme-corp"} // a healthy forge would return this

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Errorf("admitted = %v, want [%s]", got, accountID)
	}
	if lister.calls.Load() != 0 {
		t.Errorf("forge lister called %d times on the invited-admit path, want 0", lister.calls.Load())
	}
}

// (b) No row + a matching auto-join policy: admits AND mints an
// audited origin='auto_join' row bound to the right account with the
// policy role.
func TestMembership_AutoJoinBootstrap_MintsAuditedRow(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	accountID := seedGitHubAccount(t, pool, "acme-corp", "organization", &role)
	lister.keys = []string{"acme-corp", "unrelated-org"}

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want [%s]", got, accountID)
	}

	var origin, memberRef string
	var gotRole *string
	if err := pool.QueryRow(context.Background(),
		`SELECT origin, member_ref, role FROM account_members WHERE account_id = $1`,
		accountID,
	).Scan(&origin, &memberRef, &gotRole); err != nil {
		t.Fatalf("read minted grant: %v", err)
	}
	if origin != auth.MemberOriginAutoJoin {
		t.Errorf("origin = %q, want auto_join", origin)
	}
	if memberRef != "octocat" {
		t.Errorf("member_ref = %q, want octocat", memberRef)
	}
	if gotRole == nil || *gotRole != "member" {
		t.Errorf("role = %v, want policy role 'member'", gotRole)
	}
}

// (c) An existing auto_join row whose predicate no longer holds stops
// admitting — but the row is KEPT for audit. Both predicate legs are
// exercised: policy revoked, and user no longer in the org.
func TestMembership_AutoJoinReverify_PredicateFailed_Denies(t *testing.T) {
	t.Run("policy revoked", func(t *testing.T) {
		pool, lister, r := newMembershipFixture(t)
		accountID := seedGitHubAccount(t, pool, "acme-corp", "organization", nil) // no policy
		seedMember(t, pool, accountID, "octocat", auth.MemberOriginAutoJoin)
		lister.keys = []string{"acme-corp"} // still a live org member

		got, err := resolve(t, r, lister)
		if err != nil {
			t.Fatalf("ResolveAccounts: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("admitted = %v, want deny (policy revoked)", got)
		}
		assertMemberRowCount(t, pool, accountID, 1) // kept for audit
	})
	t.Run("left the org", func(t *testing.T) {
		pool, lister, r := newMembershipFixture(t)
		role := "member"
		accountID := seedGitHubAccount(t, pool, "acme-corp", "organization", &role)
		seedMember(t, pool, accountID, "octocat", auth.MemberOriginAutoJoin)
		lister.keys = nil // live list no longer contains acme-corp

		got, err := resolve(t, r, lister)
		if err != nil {
			t.Fatalf("ResolveAccounts: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("admitted = %v, want deny (no longer an org member)", got)
		}
		assertMemberRowCount(t, pool, accountID, 1) // kept for audit
	})
}

// A still-valid auto_join row re-verifies and admits again without
// minting a duplicate.
func TestMembership_AutoJoinReverify_PredicateHolds_Admits(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	accountID := seedGitHubAccount(t, pool, "acme-corp", "organization", &role)
	seedMember(t, pool, accountID, "octocat", auth.MemberOriginAutoJoin)
	lister.keys = []string{"acme-corp"}

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Errorf("admitted = %v, want [%s]", got, accountID)
	}
	assertMemberRowCount(t, pool, accountID, 1)
}

// (d) No grant and no matching policy: deny (empty, nil error — the
// callback turns this into the access-denied redirect with no cookie).
func TestMembership_NoRowNoPolicy_Denies(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	seedGitHubAccount(t, pool, "acme-corp", "organization", nil)
	lister.keys = []string{"acme-corp"} // org member, but the account has no auto-join policy

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny", got)
	}
}

// (e) A forge error during auto-join eval with NO invited row fails
// CLOSED: error, no admission.
func TestMembership_ForgeError_NoInvitedRow_FailsClosed(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	seedGitHubAccount(t, pool, "acme-corp", "organization", &role)
	lister.err = errors.New("github is down")

	got, err := resolve(t, r, lister)
	if err == nil {
		t.Fatalf("ResolveAccounts = %v, want fail-closed error", got)
	}
}

// (f) invited vs auto_join origins persist distinctly on their rows.
// (b) already covers minting an auto_join row; here both origins coexist
// for one user across different accounts and read back distinctly. They
// are seeded directly because the invited short-circuit (A2) means a
// single login with an invited grant never also mints an auto_join row.
func TestMembership_OriginsPersistDistinctly(t *testing.T) {
	pool, _, _ := newMembershipFixture(t)
	invitedID := seedGitHubAccount(t, pool, "invited-org", "organization", nil)
	seedMember(t, pool, invitedID, "octocat", auth.MemberOriginInvited)
	role := "admin"
	autoID := seedGitHubAccount(t, pool, "auto-org", "organization", &role)
	seedMember(t, pool, autoID, "octocat", auth.MemberOriginAutoJoin)

	for _, tc := range []struct {
		accountID  uuid.UUID
		wantOrigin string
	}{
		{invitedID, auth.MemberOriginInvited},
		{autoID, auth.MemberOriginAutoJoin},
	} {
		var origin string
		if err := pool.QueryRow(context.Background(),
			`SELECT origin FROM account_members WHERE account_id = $1 AND member_ref = 'octocat'`,
			tc.accountID,
		).Scan(&origin); err != nil {
			t.Fatalf("read origin for %s: %v", tc.accountID, err)
		}
		if origin != tc.wantOrigin {
			t.Errorf("origin for %s = %q, want %q", tc.accountID, origin, tc.wantOrigin)
		}
	}
}

// A provider with NO registered lister (gitlab when
// FISHHAWKD_GITLAB_BASE_URL is unset) denies when no grant admits: the
// auto_join eval cannot run, and the github lister is never called for
// another provider's login.
func TestMembership_UnregisteredProvider_Denies(t *testing.T) {
	_, lister, r := newMembershipFixture(t)
	got, err := r.ResolveAccounts(context.Background(), "gitlab", "glpat-tok",
		auth.GitHubProfile{ID: 7, Login: "gl-user"})
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny (no gitlab lister registered)", got)
	}
	if lister.calls.Load() != 0 {
		t.Errorf("forge lister called %d times for an unregistered provider, want 0", lister.calls.Load())
	}
}

// CONDITION (1) — the key/granularity product must NOT admit across
// granularities. Both directions asserted, both DENIALS.
func TestMembership_KeyGranularityPairing_NoCrossGranularityAdmission(t *testing.T) {
	// (a) A live ORG key "acme" must not admit an ENTERPRISE account
	// keyed "acme": the user is merely an org member.
	t.Run("org key does not admit an enterprise account of the same key", func(t *testing.T) {
		pool, lister, r := newEMUFixture(t)
		role := "member"
		seedGitHubAccount(t, pool, "acme", "enterprise", &role)
		lister.keys = []string{"acme"} // org membership only

		got, err := r.ResolveAccounts(context.Background(), "github", "octocat",
			// A login with no underscore derives NO enterprise key, so
			// the only candidate pair is ("acme", organization).
			lister.profile(t, "octocat"))
		if err != nil {
			t.Fatalf("ResolveAccounts: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("admitted = %v, want deny (org key must not admit an enterprise account)", got)
		}
	})
	// (b) A derived ENTERPRISE short code "acme" must not admit an
	// ORGANIZATION account keyed "acme".
	t.Run("enterprise short code does not admit an organization account of the same key", func(t *testing.T) {
		pool, lister, r := newEMUFixture(t)
		role := "member"
		seedGitHubAccount(t, pool, "acme", "organization", &role)
		lister.keys = nil // NOT an org member of acme

		got, err := r.ResolveAccounts(context.Background(), "github", "alice_acme",
			lister.profile(t, "alice_acme"))
		if err != nil {
			t.Fatalf("ResolveAccounts: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("admitted = %v, want deny (enterprise short code must not admit an organization account)", got)
		}
	})
	// The same pairing governs RE-VERIFICATION of an existing
	// auto_join grant: an enterprise-granularity grant must not
	// re-admit off a same-named live ORG key.
	t.Run("reverification does not cross granularities", func(t *testing.T) {
		pool, lister, r := newEMUFixture(t)
		role := "member"
		accountID := seedGitHubAccount(t, pool, "acme", "enterprise", &role)
		seedMember(t, pool, accountID, "octocat", auth.MemberOriginAutoJoin)
		lister.keys = []string{"acme"} // org membership only

		got, err := r.ResolveAccounts(context.Background(), "github", "octocat",
			lister.profile(t, "octocat"))
		if err != nil {
			t.Fatalf("ResolveAccounts: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("admitted = %v, want deny (grant re-verification must stay granularity-bound)", got)
		}
		assertMemberRowCount(t, pool, accountID, 1) // kept for audit
	})
}

// TestMembership_TwoPairMixedGranularity_NoCrossAdmission is the
// counterfactual vehicle for the ListAutoJoinAccountsByKeys pairing
// predicate itself (#2880). The two pairing tests above each resolve a
// SINGLE (key, granularity) pair per ListAutoJoinAccounts call, and a
// cartesian product of one-element arrays is indistinguishable from
// positional pairing — so they stay GREEN with the `g.ord = k.ord`
// predicate deleted. This test drives ONE call carrying TWO pairs of MIXED
// granularity — ("beta", organization) from the live org listing and
// ("acme", enterprise) from the EMU short code of login "alice_acme" — and
// seeds the two CROSS accounts, ("acme", organization) and ("beta",
// enterprise). Positional pairing matches neither; the cartesian product
// admits both. Both must be DENIED.
func TestMembership_TwoPairMixedGranularity_NoCrossAdmission(t *testing.T) {
	pool, lister, r := newEMUFixture(t)
	role := "member"
	crossOrg := seedGitHubAccount(t, pool, "acme", "organization", &role)
	crossEnt := seedGitHubAccount(t, pool, "beta", "enterprise", &role)
	lister.keys = []string{"beta"} // org membership of beta only

	got, err := r.ResolveAccounts(context.Background(), "github", "alice_acme",
		lister.profile(t, "alice_acme"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny of both cross-granularity accounts (org acme=%s, enterprise beta=%s): the two-pair call must match positionally, never as a cartesian product",
			got, crossOrg, crossEnt)
	}
	assertMemberRowCount(t, pool, crossOrg, 0)
	assertMemberRowCount(t, pool, crossEnt, 0)
}

// EMU posture: an enterprise-granularity policy account keyed by the
// login's short code ADMITS and mints an audited grant. A no-op change
// leaving the query at granularity='organization' fails this.
func TestMembership_EMUEnterpriseAutoJoin_Admits(t *testing.T) {
	pool, lister, r := newEMUFixture(t)
	role := "member"
	accountID := seedGitHubAccount(t, pool, "acme", "enterprise", &role)
	lister.keys = nil // no org membership at all

	got, err := r.ResolveAccounts(context.Background(), "github", "alice_acme",
		lister.profile(t, "alice_acme"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want [%s]", got, accountID)
	}
	var origin, memberRef string
	if err := pool.QueryRow(context.Background(),
		`SELECT origin, member_ref FROM account_members WHERE account_id = $1`,
		accountID).Scan(&origin, &memberRef); err != nil {
		t.Fatalf("read minted grant: %v", err)
	}
	if origin != auth.MemberOriginAutoJoin {
		t.Errorf("origin = %q, want auto_join", origin)
	}
	// The FULL login (short code included) stays the identity key.
	if memberRef != "alice_acme" {
		t.Errorf("member_ref = %q, want the full login alice_acme", memberRef)
	}
}

// SPOOFING GUARD: on github.com posture NO enterprise key is derived,
// so a crafted underscore-bearing login cannot claim an enterprise.
func TestMembership_GitHubDotComPosture_UnderscoreLogin_DerivesNoEnterpriseKey(t *testing.T) {
	pool, lister, r := newMembershipFixture(t) // no WithEMUOAuthHost
	role := "member"
	seedGitHubAccount(t, pool, "acme", "enterprise", &role)
	lister.keys = nil

	got, err := r.ResolveAccounts(context.Background(), "github", "alice_acme",
		lister.profile(t, "alice_acme"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny (no EMU posture ⇒ no enterprise derivation)", got)
	}
}

// EMU posture + a login with NO underscore contributes no enterprise
// key; org auto-join is unaffected.
func TestMembership_EMUPosture_NoUnderscoreLogin_OrgAutoJoinUnaffected(t *testing.T) {
	pool, lister, r := newEMUFixture(t)
	role := "member"
	entID := seedGitHubAccount(t, pool, "octocat", "enterprise", &role)
	orgID := seedGitHubAccount(t, pool, "acme-corp", "organization", &role)
	lister.keys = []string{"acme-corp"}

	got, err := r.ResolveAccounts(context.Background(), "github", "octocat",
		lister.profile(t, "octocat"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != orgID {
		t.Fatalf("admitted = %v, want only the org account [%s] (enterprise %s must not admit)",
			got, orgID, entID)
	}
}

// EMU posture + a derived short code with no matching policy account:
// deny (empty, nil error).
func TestMembership_EMUPosture_NoMatchingEnterpriseAccount_Denies(t *testing.T) {
	pool, lister, r := newEMUFixture(t)
	role := "member"
	seedGitHubAccount(t, pool, "other-ent", "enterprise", &role)
	lister.keys = nil

	got, err := r.ResolveAccounts(context.Background(), "github", "alice_acme",
		lister.profile(t, "alice_acme"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny", got)
	}
}

// An existing ENTERPRISE auto_join grant whose short code no longer
// matches stops admitting; the row is kept for audit.
func TestMembership_EMUReverify_ShortCodeChanged_Denies(t *testing.T) {
	pool, lister, r := newEMUFixture(t)
	role := "member"
	accountID := seedGitHubAccount(t, pool, "acme", "enterprise", &role)
	seedMember(t, pool, accountID, "alice_other", auth.MemberOriginAutoJoin)
	lister.keys = nil

	got, err := r.ResolveAccounts(context.Background(), "github", "alice_other",
		lister.profile(t, "alice_other"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny (short code no longer matches)", got)
	}
	assertMemberRowCount(t, pool, accountID, 1)
}

// GitLab: a group-granularity policy account admits a member whose
// live group list carries its full_path.
func TestMembership_GitLabGroupAutoJoin_Admits(t *testing.T) {
	pool, lister, r := newGitLabFixture(t)
	role := "member"
	accountID := seedProviderAccount(t, pool, "gitlab", "acme/platform", "group", &role)
	lister.keys = []string{"acme/platform", "unrelated/group"}

	got, err := r.ResolveAccounts(context.Background(), "gitlab", "gl-user",
		lister.profile(t, "gl-user"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want [%s]", got, accountID)
	}
	var origin string
	if err := pool.QueryRow(context.Background(),
		`SELECT origin FROM account_members WHERE account_id = $1`, accountID).Scan(&origin); err != nil {
		t.Fatalf("read minted grant: %v", err)
	}
	if origin != auth.MemberOriginAutoJoin {
		t.Errorf("origin = %q, want auto_join", origin)
	}
}

// GitLab lister error with NO invited grant fails CLOSED: error, and
// no grant minted.
func TestMembership_GitLabListerError_NoInvitedRow_FailsClosed(t *testing.T) {
	pool, lister, r := newGitLabFixture(t)
	role := "member"
	accountID := seedProviderAccount(t, pool, "gitlab", "acme/platform", "group", &role)
	lister.err = errors.New("gitlab is down")

	got, err := r.ResolveAccounts(context.Background(), "gitlab", "gl-user",
		lister.profile(t, "gl-user"))
	if err == nil {
		t.Fatalf("ResolveAccounts = %v, want fail-closed error", got)
	}
	assertMemberRowCount(t, pool, accountID, 0)
}

// GitLab invited grant admits DB-ONLY: the group lister is never
// called (the invariant the GitHub path already holds).
func TestMembership_GitLabInvitedRow_ListerNeverCalled(t *testing.T) {
	pool, lister, r := newGitLabFixture(t)
	accountID := seedProviderAccount(t, pool, "gitlab", "acme/platform", "group", nil)
	seedMemberFor(t, pool, "gitlab", accountID, "gl-user", auth.MemberOriginInvited)
	lister.keys = []string{"acme/platform"}

	got, err := r.ResolveAccounts(context.Background(), "gitlab", "gl-user",
		lister.profile(t, "gl-user"))
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want [%s]", got, accountID)
	}
	if lister.calls.Load() != 0 {
		t.Errorf("gitlab lister called %d times on the invited-admit path, want 0", lister.calls.Load())
	}
}

// An invited grant admits for a provider with NO registered lister.
// Invited admission is DB-only and forge-INDEPENDENT, so it cannot be
// conditioned on the forge being configured at all: here only github
// has a lister, yet a gitlab invited grant still admits. (The lister
// lookup is on the auto_join path only.)
func TestMembership_InvitedRow_UnregisteredProviderLister_StillAdmits(t *testing.T) {
	// The github-only fixture: no gitlab lister is registered.
	pool, ghLister, r := newMembershipFixture(t)
	accountID := seedProviderAccount(t, pool, "gitlab", "acme/platform", "group", nil)
	seedMemberFor(t, pool, "gitlab", accountID, "gl-user", auth.MemberOriginInvited)

	got, err := r.ResolveAccounts(context.Background(), "gitlab", "gl-tok",
		auth.GitHubProfile{ID: 7, Login: "gl-user"})
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want [%s] (invited grants are forge-independent)", got, accountID)
	}
	if ghLister.calls.Load() != 0 {
		t.Errorf("github lister called %d times resolving a gitlab login, want 0", ghLister.calls.Load())
	}
}

// The same provider with no lister and NO invited grant still denies:
// an auto_join evaluation is impossible without a live membership read.
func TestMembership_UnregisteredProviderLister_NoInvitedRow_Denies(t *testing.T) {
	pool, _, r := newMembershipFixture(t)
	role := "member"
	seedProviderAccount(t, pool, "gitlab", "acme/platform", "group", &role)

	got, err := r.ResolveAccounts(context.Background(), "gitlab", "gl-tok",
		auth.GitHubProfile{ID: 7, Login: "gl-user"})
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny (no gitlab lister ⇒ no auto_join eval)", got)
	}
}

// A failed grant mint aborts the admission: the minted row IS the
// audit record, so if it can't be written the admission doesn't happen.
func TestMembership_MintGrantError_FailsClosed(t *testing.T) {
	lister := newMembershipForge(t, "github", "direct")
	lister.keys = []string{"acme-corp"}
	role := "member"
	accountID := uuid.New()
	store := &fakeMembershipStore{
		policies: []accountdb.LockGrantAccountRow{{
			ID: accountID, AccountKey: "acme-corp",
			Granularity: "organization", AutoJoinRole: &role,
		}},
		mintErr: errors.New("write failed"),
	}
	r := auth.NewMembershipResolver(store,
		map[string]auth.ForgeMembershipLister{"github": lister.lister})

	got, err := resolve(t, r, lister)
	if !errors.Is(err, store.mintErr) || len(got) != 0 || store.mints != 1 || lister.calls.Load() != 1 {
		t.Fatalf("ResolveAccounts = %v, err=%v, want fail-closed error on mint failure", got, err)
	}
}

// The fake preserves the pair intersection and accepts the resolver's
// binding verbatim, isolating the resolver from the SQL writer's own fence.
type fakeMembershipStore struct {
	grants   []accountdb.GrantInventoryRow
	policies []accountdb.LockGrantAccountRow
	mintErr  error
	gotPairs []auth.MembershipKey
	mints    int
}

func (f *fakeMembershipStore) ListGrantConflicts(context.Context, accountdb.ListGrantConflictsParams) ([]accountdb.GrantInventoryRow, error) {
	return f.grants, nil
}

func (f *fakeMembershipStore) ListAutoJoinAccounts(_ context.Context, _ string, pairs []auth.MembershipKey) ([]accountdb.LockGrantAccountRow, error) {
	f.gotPairs = pairs
	var matches []accountdb.LockGrantAccountRow
	for _, p := range f.policies {
		if slices.Contains(pairs, auth.MembershipKey{Key: p.AccountKey, Granularity: p.Granularity}) {
			matches = append(matches, p)
		}
	}
	return matches, nil
}

func (f *fakeMembershipStore) MintAutoJoinGrant(_ context.Context, p accountdb.LockGrantAccountRow, claim accountdb.ListGrantConflictsParams) (*accountdb.GrantInventoryRow, error) {
	f.mints++
	if f.mintErr != nil {
		return nil, f.mintErr
	}
	m := accountdb.MemberGrant{ID: uuid.New(), AccountID: p.ID, Provider: claim.Provider, MemberRef: &claim.MemberRef,
		Role: p.AutoJoinRole, Origin: auth.MemberOriginAutoJoin, GrantRevision: 1}
	if claim.ForgeHost != nil {
		m.ForgeHost, m.ForgeUserID = claim.ForgeHost, claim.ForgeUserID
	}
	g := accountdb.GrantInventoryRow{MemberGrant: m, AccountKey: p.AccountKey, Granularity: p.Granularity, AutoJoinRole: p.AutoJoinRole}
	f.grants = append(f.grants, g)
	return &g, nil
}

// The resolver hands the store PAIRS, each key bound to the
// granularity it was derived from — the in-process half of condition
// (1) (the SQL half is asserted by the DB-backed denial tests above).
func TestMembership_DerivedPairsStayGranularityBound(t *testing.T) {
	store := &fakeMembershipStore{}
	lister := newMembershipForge(t, "github", "direct")
	lister.keys = []string{"acme-corp", "acme-corp"}
	r := auth.NewMembershipResolver(store,
		map[string]auth.ForgeMembershipLister{"github": lister.lister},
		auth.WithEMUOAuthHost("https://acme.ghe.com/login/oauth/authorize"))

	if _, err := r.ResolveAccounts(context.Background(), "github", "alice_acme",
		lister.profile(t, "alice_acme")); err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	want := []auth.MembershipKey{
		{Key: "acme-corp", Granularity: "organization"},
		{Key: "acme", Granularity: "enterprise"},
	}
	if len(store.gotPairs) != len(want) {
		t.Fatalf("pairs = %v, want %v", store.gotPairs, want)
	}
	for i, p := range want {
		if store.gotPairs[i] != p {
			t.Errorf("pair[%d] = %v, want %v", i, store.gotPairs[i], p)
		}
	}
}

// Multi-account admission is deterministic: the returned order is
// stable across calls (the callback binds the FIRST id).
func TestMembership_MultiAccount_DeterministicOrder(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	a := seedGitHubAccount(t, pool, "org-a", "organization", nil)
	b := seedGitHubAccount(t, pool, "org-b", "organization", nil)
	seedMember(t, pool, a, "octocat", auth.MemberOriginInvited)
	seedMember(t, pool, b, "octocat", auth.MemberOriginInvited)
	lister.keys = nil

	first, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	second, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("admitted = %v / %v, want both accounts twice", first, second)
	}
	if first[0] != second[0] || first[1] != second[1] {
		t.Errorf("order not deterministic: %v vs %v", first, second)
	}
	if first[0].String() > first[1].String() {
		t.Errorf("ids not sorted: %v", first)
	}
}

// ---------------------------------------------------------------------
// E44.35 (#2925): the forge-INDEPENDENT user-granularity tier.
//
// The load-bearing property is that a user-granularity account's
// ADMISSION DOES NOT DEPEND ON the forge listing call — NOT that the
// process never dials the forge (it still does whenever a healthy lister
// is registered, because the OTHER granularities need it, condition 1).
// So M1 (healthy lister) asserts admission + the minted row and does NOT
// assert a zero call-count; the no-call evidence lives in M2 (provider
// absent from the lister map ⇒ no call possible, fake call-count == 0)
// and M3 (lister errors ⇒ its result cannot have been used).
// ---------------------------------------------------------------------

// M1 [real pgtest]: a user-granularity account keyed 'octocat' AND an
// organization account keyed 'acme-corp' with a live org membership BOTH
// admit through a HEALTHY lister — the UNION of the forge-INDEPENDENT user
// admission and the forge-DERIVED org admission (approval condition 1).
// Seeding the org account is load-bearing: it discriminates a resolver
// that short-circuits after the user account admits and drops the
// forge-derived set (the literal no-call remedy condition 1 FORBADE). A
// test that admitted only the user account would still pass under that
// broken short circuit; asserting the org account too catches it. Each
// account mints exactly one origin='auto_join' row and a second resolve
// leaves both at 1 — the shared occupancy no-remint guarantee across the
// two evalAutoJoin calls and across resolves. Admission does NOT turn on
// the lister call itself; that no-call independence is what M2/M3 prove,
// so M1 asserts no zero call-count.
func TestMembership_UserGranularityAutoJoin_Admits(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	userID := seedGitHubAccount(t, pool, "octocat", "user", &role)
	orgID := seedGitHubAccount(t, pool, "acme-corp", "organization", &role)
	lister.keys = []string{"acme-corp"} // healthy forge: octocat is an org member

	for i := 1; i <= 2; i++ {
		got, err := resolve(t, r, lister)
		if err != nil {
			t.Fatalf("ResolveAccounts (resolve #%d): %v", i, err)
		}
		if len(got) != 2 || !admits(got, userID) || !admits(got, orgID) {
			t.Fatalf("resolve #%d admitted = %v, want BOTH the user account %s and the forge-derived org account %s (a short circuit after the user admit would drop the org account)",
				i, got, userID, orgID)
		}
	}

	// The user account minted an audited auto_join row bound to the login
	// with the policy role.
	var origin, memberRef string
	var gotRole *string
	if err := pool.QueryRow(context.Background(),
		`SELECT origin, member_ref, role FROM account_members WHERE account_id = $1`,
		userID).Scan(&origin, &memberRef, &gotRole); err != nil {
		t.Fatalf("read minted user grant: %v", err)
	}
	if origin != auth.MemberOriginAutoJoin {
		t.Errorf("user grant origin = %q, want auto_join", origin)
	}
	if memberRef != "octocat" {
		t.Errorf("user grant member_ref = %q, want octocat", memberRef)
	}
	if gotRole == nil || *gotRole != "member" {
		t.Errorf("user grant role = %v, want policy role 'member'", gotRole)
	}
	// Neither account re-minted across the two resolves.
	assertMemberRowCount(t, pool, userID, 1)
	assertMemberRowCount(t, pool, orgID, 1)
}

// M2 [real pgtest]: the SAME admission with the provider ABSENT from the
// lister map — no forge call is possible, and the user-granularity
// account still admits. The lister (registered under a DIFFERENT
// provider) records ZERO calls, the executable no-call evidence for
// `user-granularity-admission-does-not-depend-on-the-listing-call`.
func TestMembership_UserGranularity_UnregisteredLister_StillAdmits(t *testing.T) {
	pool := pgtest.NewPool(t)
	// A lister registered under 'gitlab' only; resolving 'github'
	// finds no lister, so no forge call is even reachable for github.
	lister := newMembershipForge(t, "github", "direct")
	lister.keys = []string{"some-org"}
	r := auth.NewMembershipResolver(
		auth.NewAccountMembershipStore(accountdb.New(pool)),
		map[string]auth.ForgeMembershipLister{"gitlab": lister.lister})
	role := "member"
	accountID := seedGitHubAccount(t, pool, "octocat", "user", &role)

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want [%s] (a user-granularity account admits with no forge configured)", got, accountID)
	}
	if lister.calls.Load() != 0 {
		t.Errorf("forge lister called %d times admitting a user-granularity account with the provider unregistered, want 0", lister.calls.Load())
	}
	assertMemberRowCount(t, pool, accountID, 1)
}

// M3 [real pgtest]: the SAME admission with the lister returning an
// ERROR. The forge failure cannot deny a predicate that never needed the
// forge — the moved fail-closed edge (condition 1). Its result cannot
// have been used, so admission proves independence.
func TestMembership_UserGranularity_ListerError_StillAdmits(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	accountID := seedGitHubAccount(t, pool, "octocat", "user", &role)
	lister.err = errors.New("github is down")

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v — a forge error must not deny a user-granularity account", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want [%s]", got, accountID)
	}
	assertMemberRowCount(t, pool, accountID, 1)
}

// M4 [real pgtest]: the regression pin for the edge that must NOT be
// loosened. A forge error with NO user-granularity account (and no
// invited grant) still fails CLOSED — an organization account whose
// admission genuinely needed the forge is denied when the forge errors.
func TestMembership_ForgeError_NoUserGranularityAccount_FailsClosed(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	seedGitHubAccount(t, pool, "acme-corp", "organization", &role)
	lister.err = errors.New("github is down")

	got, err := resolve(t, r, lister)
	if err == nil {
		t.Fatalf("ResolveAccounts = %v, want fail-closed error (no user-granularity account admits)", got)
	}
}

// M5 [real pgtest]: a user account keyed 'someone-else' DENIES login
// 'octocat' — the byte-exact `login == account_key` predicate. (Case
// sensitivity is deliberately not normalized: an operator whose account
// key casing differs from the canonical login is denied here too;
// docs/deploy/self-hosted.md states the key must match EXACTLY.)
func TestMembership_UserGranularity_LoginMismatch_Denies(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	seedGitHubAccount(t, pool, "someone-else", "user", &role)
	lister.keys = nil

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny (user account keyed 'someone-else' must not admit octocat)", got)
	}
}

// M6 [real pgtest]: the (key, granularity) pairing must not cross
// granularities, BOTH directions.
func TestMembership_UserGranularityPairing_NoCrossGranularityAdmission(t *testing.T) {
	// (a) An ORGANIZATION account keyed 'octocat' is NOT admitted by the
	// login-derived user pair {octocat, user}: the org account needs a
	// live org membership, which the user tier never supplies.
	t.Run("user pair does not admit an organization account of the login name", func(t *testing.T) {
		pool, lister, r := newMembershipFixture(t)
		role := "member"
		seedGitHubAccount(t, pool, "octocat", "organization", &role)
		lister.keys = nil // NOT an org member of 'octocat'

		got, err := resolve(t, r, lister)
		if err != nil {
			t.Fatalf("ResolveAccounts: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("admitted = %v, want deny (the user pair must not admit an organization account)", got)
		}
	})
	// (b) A USER account keyed 'acme-corp' is NOT admitted by the org key
	// 'acme-corp' the lister returns: the user tier binds to the login,
	// not to an org membership of the same name.
	t.Run("org key does not admit a user account of the same key", func(t *testing.T) {
		pool, lister, r := newMembershipFixture(t)
		role := "member"
		seedGitHubAccount(t, pool, "acme-corp", "user", &role)
		lister.keys = []string{"acme-corp"} // an org membership of the same name

		got, err := resolve(t, r, lister)
		if err != nil {
			t.Fatalf("ResolveAccounts: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("admitted = %v, want deny (an org key must not admit a user account of the same key)", got)
		}
	})
}

// M7 [real pgtest]: re-verification stays login-bound. An existing
// origin='auto_join' grant on a user account whose account_key no longer
// equals the login stops admitting, and the row survives for audit.
func TestMembership_UserGranularityReverify_KeyChanged_Denies(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	// The account was re-keyed to 'someone-else' after the grant was minted.
	accountID := seedGitHubAccount(t, pool, "someone-else", "user", &role)
	seedMember(t, pool, accountID, "octocat", auth.MemberOriginAutoJoin)
	lister.keys = nil

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("admitted = %v, want deny (user account_key no longer equals the login)", got)
	}
	assertMemberRowCount(t, pool, accountID, 1) // kept for audit
}

// M8 [fake store]: a mint failure on the user path fails CLOSED. The fake
// store returns a write failure before the list can run. The minted
// row IS the audit record, so a failed write must abort the
// admission. (M9 covers the no-duplicate-row property, which is only
// observable against the REAL store.)
func TestMembership_UserGranularity_MintGrantError_FailsClosed(t *testing.T) {
	lister := newMembershipForge(t, "github", "direct")
	lister.keys = []string{"some-org"}
	role := "member"
	accountID := uuid.New()
	store := &fakeMembershipStore{
		policies: []accountdb.LockGrantAccountRow{{
			ID: accountID, AccountKey: "octocat",
			Granularity: "user", AutoJoinRole: &role,
		}},
		mintErr: errors.New("write failed"),
	}
	r := auth.NewMembershipResolver(store,
		map[string]auth.ForgeMembershipLister{"github": lister.lister})

	got, err := resolve(t, r, lister)
	if !errors.Is(err, store.mintErr) || len(got) != 0 || store.mints != 1 || lister.calls.Load() != 0 {
		t.Fatalf("ResolveAccounts = %v, err=%v, want fail-closed error before listing on user-path mint failure", got, err)
	}
}

// M9: the second login keeps the same row version. Count alone cannot
// detect a writer that updates the slot on conflict.
func TestMembership_UserGranularity_SecondResolve_NoDuplicateRow(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	role := "member"
	accountID := seedGitHubAccount(t, pool, "octocat", "user", &role)
	lister.keys = nil

	// First resolve mints the grant.
	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts (resolve #1): %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("resolve #1 admitted = %v, want [%s]", got, accountID)
	}
	xmin1 := memberRowXmin(t, pool, accountID)

	// Second resolve re-verifies the existing grant and must NOT re-upsert.
	got, err = resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts (resolve #2): %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("resolve #2 admitted = %v, want [%s]", got, accountID)
	}
	xmin2 := memberRowXmin(t, pool, accountID)

	if xmin2 != xmin1 {
		t.Errorf("account_members row xmin changed %q -> %q: the second resolve rewrote an occupied slot", xmin1, xmin2)
	}
	assertMemberRowCount(t, pool, accountID, 1) // no duplicate minted row
}

// CROSS-BOUNDARY (condition 2), user tier: single-tenant CONFIG →
// bootstrap CREATE → resolver ADMISSION. The bootstrap writes the one
// implicit account at granularity=user, and the REAL resolver then
// admits its owner login even on a failed membership read — the exact
// personal-namespace path #2925 stands up. Seeding a row by hand would
// pass even if the bootstrap wrote a granularity/account_key the
// resolver's pair binding does not match; driving the real bootstrap
// catches that wiring failure.
func TestMembershipResolver_AdmitsViaSingleTenantBootstrap_UserGranularity(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	accountID, bootstrapped, err := account.EnsureSingleTenantAccount(context.Background(),
		accountdb.New(pool), account.SingleTenantConfig{
			AccountKey:   "octocat",
			Granularity:  "user",
			AutoJoinRole: "member",
		}, logger)
	if err != nil {
		t.Fatalf("EnsureSingleTenantAccount: %v", err)
	}
	if !bootstrapped {
		t.Fatal("bootstrapped = false, want true")
	}

	// The forge is UNREACHABLE — the personal-namespace admission must
	// not need it.
	lister.err = errors.New("forge unreachable")

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want the bootstrapped user account [%s]", got, accountID)
	}
	var origin string
	var mrole *string
	if err := pool.QueryRow(context.Background(),
		`SELECT origin, role FROM account_members WHERE account_id = $1`, accountID,
	).Scan(&origin, &mrole); err != nil {
		t.Fatalf("read minted grant: %v", err)
	}
	if origin != auth.MemberOriginAutoJoin {
		t.Errorf("origin = %q, want auto_join", origin)
	}
	if mrole == nil || *mrole != "member" {
		t.Errorf("role = %v, want the profile's auto-join role 'member'", mrole)
	}
}

// admits reports whether id is in the admitted set (order-independent).
func admits(got []uuid.UUID, id uuid.UUID) bool {
	for _, g := range got {
		if g == id {
			return true
		}
	}
	return false
}

// memberRowXmin reads the single account_members row's system transaction
// id (xmin), which Postgres rewrites on every UPDATE — including an ON
// CONFLICT DO UPDATE that leaves the row's values unchanged. A stable xmin
// across two resolves proves the second resolve performed no second upsert.
func memberRowXmin(t *testing.T, pool *pgxpool.Pool, accountID uuid.UUID) string {
	t.Helper()
	var xmin string
	if err := pool.QueryRow(context.Background(),
		`SELECT xmin::text FROM account_members WHERE account_id = $1`, accountID,
	).Scan(&xmin); err != nil {
		t.Fatalf("read row xmin: %v", err)
	}
	return xmin
}

func assertMemberRowCount(t *testing.T, pool *pgxpool.Pool, accountID uuid.UUID, want int) {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM account_members WHERE account_id = $1`, accountID,
	).Scan(&n); err != nil {
		t.Fatalf("count member rows: %v", err)
	}
	if n != want {
		t.Errorf("account_members rows for %s = %d, want %d", accountID, n, want)
	}
}

// CROSS-BOUNDARY (E44.9 / #1833): deployment config → persistence → auth
// admission. The single-tenant profile's REAL bootstrap writes the one
// implicit account, and the REAL MembershipResolver then admits a member of
// it — the seam per-layer unit tests would both pass while it broke, since
// the bootstrap's whole purpose is to make the resolver's admission set
// non-empty on a fresh install.
func TestMembershipResolver_AdmitsViaSingleTenantBootstrap(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	accountID, bootstrapped, err := account.EnsureSingleTenantAccount(context.Background(),
		accountdb.New(pool), account.SingleTenantConfig{
			AccountKey:   "acme-corp",
			Granularity:  "organization",
			AutoJoinRole: "member",
		}, logger)
	if err != nil {
		t.Fatalf("EnsureSingleTenantAccount: %v", err)
	}
	if !bootstrapped {
		t.Fatal("bootstrapped = false, want true")
	}

	// The signing-in user is a member of the configured org on the forge.
	lister.keys = []string{"acme-corp"}

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 1 || got[0] != accountID {
		t.Fatalf("admitted = %v, want the bootstrapped account [%s]", got, accountID)
	}

	var origin string
	var role *string
	if err := pool.QueryRow(context.Background(),
		`SELECT origin, role FROM account_members WHERE account_id = $1`, accountID,
	).Scan(&origin, &role); err != nil {
		t.Fatalf("read minted grant: %v", err)
	}
	if origin != auth.MemberOriginAutoJoin {
		t.Errorf("origin = %q, want auto_join", origin)
	}
	if role == nil || *role != "member" {
		t.Errorf("role = %v, want the profile's auto-join role 'member'", role)
	}
}

// The negative twin: the bootstrapped account's granularity must still BIND
// its key. A profile bootstrapped at ENTERPRISE granularity is not admitted by
// an ORGANIZATION key of the same name (no EMU posture here), so the profile
// cannot widen admission across granularities.
func TestMembershipResolver_SingleTenantBootstrap_NonMatchingGranularityDenied(t *testing.T) {
	pool, lister, r := newMembershipFixture(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	accountID, _, err := account.EnsureSingleTenantAccount(context.Background(),
		accountdb.New(pool), account.SingleTenantConfig{
			AccountKey:   "acme-corp",
			Granularity:  "enterprise",
			AutoJoinRole: "member",
		}, logger)
	if err != nil {
		t.Fatalf("EnsureSingleTenantAccount: %v", err)
	}

	lister.keys = []string{"acme-corp"} // an ORG key of the same name

	got, err := resolve(t, r, lister)
	if err != nil {
		t.Fatalf("ResolveAccounts: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("admitted = %v, want none — an organization key must not admit an enterprise-granularity account", got)
	}
	assertMemberRowCount(t, pool, accountID, 0)
}

// Count attempts before the transactional writer can independently fence
// an occupied slot. A nil winner models a policy change while waiting.
type admissionStore struct {
	auth.MembershipStore
	mints int
	lost  bool
}

func (s *admissionStore) MintAutoJoinGrant(ctx context.Context, p accountdb.LockGrantAccountRow, c accountdb.ListGrantConflictsParams) (*accountdb.GrantInventoryRow, error) {
	s.mints++
	if s.lost {
		return nil, nil
	}
	return s.MembershipStore.MintAutoJoinGrant(ctx, p, c)
}

type grantFixture struct {
	pool            *pgxpool.Pool
	reader          *accountdb.Queries
	store           *admissionStore
	forge           *membershipForge
	provider, grain string
	profile         auth.GitHubProfile
	resolver        auth.AdmissionResolver
}

func newGrantFixture(t *testing.T, provider, mode string) *grantFixture {
	t.Helper()
	pool := pgtest.NewPool(t)
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Release)
	f := newMembershipForge(t, provider, mode)
	f.keys = []string{"team"}
	store := &admissionStore{MembershipStore: auth.NewAccountMembershipStore(accountdb.New(pool))}
	r := auth.NewMembershipResolver(store, map[string]auth.ForgeMembershipLister{provider: f.lister},
		auth.WithEMUOAuthHost("https://acme.ghe.com"))
	return &grantFixture{pool: pool, reader: accountdb.New(conn), store: store, forge: f, provider: provider,
		grain:   map[string]string{"github": "organization", "gitlab": "group"}[provider],
		profile: f.profile(t, "alice_acme"), resolver: r.(auth.AdmissionResolver)}
}

func (f *grantFixture) account(t *testing.T, key, grain string) uuid.UUID {
	t.Helper()
	role := "member"
	return seedProviderAccount(t, f.pool, f.provider, key, grain, &role)
}

func (f *grantFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *grantFixture) seed(t *testing.T, workspace uuid.UUID, login, origin, host string, id int64) uuid.UUID {
	t.Helper()
	grant := uuid.New()
	f.exec(t, `INSERT INTO account_members (id, account_id, provider, member_ref, origin, forge_host, forge_user_id)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6::text,''),NULLIF($7::bigint,0))`, grant, workspace, f.provider, login, origin, host, id)
	return grant
}

func (f *grantFixture) inventory(t *testing.T) []accountdb.GrantInventoryRow {
	t.Helper()
	rows, err := f.reader.ListGrantInventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (f *grantFixture) resolve(t *testing.T, calls int32, mints int) []auth.Admission {
	t.Helper()
	got, err := f.resolver.ResolveAdmissions(t.Context(), f.provider, "alice_acme", f.profile)
	if err != nil {
		t.Fatal(err)
	}
	if f.forge.calls.Load() != calls || f.store.mints != mints {
		t.Errorf("list calls = %d, mint attempts = %d, want %d/%d", f.forge.calls.Load(), f.store.mints, calls, mints)
	}
	return got
}

func (f *grantFixture) unchanged(t *testing.T, calls int32, want ...auth.Admission) {
	t.Helper()
	before := f.inventory(t)
	got := f.resolve(t, calls, 0)
	if !slices.EqualFunc(got, want, func(a, b auth.Admission) bool { return a.AccountID == b.AccountID && a.GrantID == b.GrantID }) {
		t.Errorf("admissions = %+v, want %+v", got, want)
	}
	if after := f.inventory(t); !reflect.DeepEqual(before, after) {
		t.Errorf("grant set changed from %+v to %+v", before, after)
	}
}

// Fail just one statement at the adapter boundary. The other read and
// the independent inventory remain available.
type failingGrantRead struct {
	accountdb.DBTX
	query string
	fault error
}

func (db failingGrantRead) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(query, "-- name: "+db.query+" ") {
		return nil, db.fault
	}
	return db.DBTX.Query(ctx, query, args...)
}

func TestGrantAdmission(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		t.Run(provider, func(t *testing.T) {
			for _, name := range []string{"bound", "wrong-id", "wrong-host", "wrong-port", "wrong-provider", "wrong-login", "changed-login", "changed-id", "absent-proof"} {
				t.Run(name, func(t *testing.T) {
					f := newGrantFixture(t, provider, "direct")
					a := f.account(t, "team", f.grain)
					host, id, login := f.forge.host, f.profile.ID, f.profile.Login
					switch name {
					case "wrong-id":
						id++
					case "wrong-host":
						host = strings.Replace(host, "127.0.0.1", "localhost", 1)
					case "wrong-port":
						host = "127.0.0.1:1"
					case "wrong-provider":
						other := map[string]string{"github": "gitlab", "gitlab": "github"}[provider]
						// Same listener, ID and login, different issuing provider.
						u := "https://" + host
						f.forge.configure(other, u, u, u+"/user")
						f.profile = f.forge.profile(t, login)
					case "wrong-login":
						login = "previous"
					case "changed-login":
						login = "changed"
						f.profile.Login = login
					case "changed-id":
						id++
						f.profile.ID = id
					case "absent-proof":
						f.profile = auth.GitHubProfile{Login: login, ID: id}
					}
					g := f.seed(t, a, login, "invited", host, id)
					if name == "bound" {
						f.unchanged(t, 0, auth.Admission{AccountID: a, GrantID: g})
					} else {
						f.unchanged(t, 1)
					}
				})
			}
			t.Run("reserved-under-alias", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "team", f.grain)
				old := f.seed(t, a, "old", "invited", f.forge.host, 42)
				f.exec(t, `UPDATE account_members SET revoked_at=now(),retired_member_ref=member_ref,member_ref=NULL WHERE id=$1`, old)
				f.seed(t, a, f.profile.Login, "invited", "", 0)
				b := f.account(t, "other", f.grain)
				g := f.seed(t, b, f.profile.Login, "invited", f.forge.host, 42)
				f.unchanged(t, 0, auth.Admission{AccountID: b, GrantID: g})
			})
			t.Run("uncertain", func(t *testing.T) {
				f := newGrantFixture(t, provider, "uncertain")
				f.account(t, "team", f.grain)
				if f.forge.redirects.Load() != 1 {
					t.Fatal("profile did not follow the redirect")
				}
				f.unchanged(t, 1)
			})
			t.Run("empty-login", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				f.profile.Login = ""
				got, err := f.resolver.ResolveAdmissions(t.Context(), provider, "token", f.profile)
				if err == nil || err.Error() != "auth: membership resolution requires a login" || len(got) != 0 || f.forge.calls.Load() != 0 {
					t.Errorf("empty login: admissions=%v err=%v list=%d", got, err, f.forge.calls.Load())
				}
			})
			// The migrated store forbids partial bindings and a missing
			// current ref on active grants. Inject them directly here.
			for _, name := range []string{"no-ref", "other-ref", "other-provider", "host-only", "id-only", "bad-origin"} {
				t.Run("invalid-row/"+name, func(t *testing.T) {
					p := auth.GitHubProfile{ID: 42, Login: "alice"}
					m := accountdb.MemberGrant{ID: uuid.New(), AccountID: uuid.New(), Provider: provider, Origin: "invited", MemberRef: &p.Login}
					switch name {
					case "no-ref":
						m.MemberRef = nil
					case "other-ref":
						other := "other"
						m.MemberRef = &other
					case "other-provider":
						m.Provider = "other"
					case "host-only":
						host := "example.com"
						m.ForgeHost = &host
					case "id-only":
						m.ForgeUserID = &p.ID
					case "bad-origin":
						m.Origin = "unknown"
					}
					store := &fakeMembershipStore{grants: []accountdb.GrantInventoryRow{{MemberGrant: m}}}
					got, err := auth.NewMembershipResolver(store, nil).ResolveAccounts(t.Context(), provider, "token", p)
					if err != nil || len(got) != 0 || store.mints != 0 {
						t.Errorf("invalid grant admitted %v, err=%v, attempts=%d", got, err, store.mints)
					}
				})
			}
			t.Run("invited-no-list", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "invitation", f.grain)
				g := f.seed(t, a, f.profile.Login, "invited", "", 0)
				f.account(t, "team", f.grain)
				f.account(t, f.profile.Login, "user")
				f.unchanged(t, 0, auth.Admission{AccountID: a, GrantID: g})
			})
			for _, origin := range []string{"invited", "auto_join"} {
				for _, mode := range []string{"uncertain", "unsupported"} {
					t.Run("legacy/"+mode+"/"+origin, func(t *testing.T) {
						f := newGrantFixture(t, provider, mode)
						a := f.account(t, "team", f.grain)
						g := f.seed(t, a, f.profile.Login, origin, "", 0)
						calls := int32(0)
						if origin == "auto_join" {
							calls = 1
						}
						f.unchanged(t, calls, auth.Admission{AccountID: a, GrantID: g})
					})
				}
			}
			t.Run("new-mint", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				f.minted(t, f.account(t, "team", f.grain), 1, true)
			})
			t.Run("repeated-mint", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "team", f.grain)
				f.minted(t, a, 1, true)
				g := f.inventory(t)[0].ID
				f.store.mints = 0
				f.profile = f.forge.profile(t, f.profile.Login)
				f.unchanged(t, 2, auth.Admission{AccountID: a, GrantID: g})
			})
			t.Run("auto-recheck", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "team", f.grain)
				g := f.seed(t, a, f.profile.Login, "auto_join", f.forge.host, 42)
				f.unchanged(t, 1, auth.Admission{AccountID: a, GrantID: g})
				f.exec(t, `UPDATE accounts SET account_key='departed' WHERE id=$1`, a)
				f.unchanged(t, 2)
			})
			t.Run("revoked", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "team", f.grain)
				g := f.seed(t, a, f.profile.Login, "auto_join", f.forge.host, 42)
				f.exec(t, `UPDATE account_members SET revoked_at=now() WHERE id=$1`, g)
				f.unchanged(t, 1)
			})
			t.Run("retired", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "team", f.grain)
				g := f.seed(t, a, "displaced", "invited", f.forge.host, 42)
				f.exec(t, `UPDATE account_members SET revoked_at=now(),retired_member_ref=member_ref,member_ref=NULL WHERE id=$1`, g)
				f.unchanged(t, 1)
			})
			t.Run("conflict-plus-good", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "conflict", f.grain)
				f.seed(t, a, f.profile.Login, "invited", f.forge.host, 43)
				b := f.account(t, "team", f.grain)
				g := f.seed(t, b, f.profile.Login, "auto_join", f.forge.host, 42)
				f.unchanged(t, 1, auth.Admission{AccountID: b, GrantID: g})
			})
			t.Run("policy-loss", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "team", f.grain)
				f.seed(t, a, f.profile.Login, "auto_join", f.forge.host, 42)
				f.exec(t, `UPDATE accounts SET auto_join_role=NULL WHERE id=$1`, a)
				f.unchanged(t, 1)
			})
			t.Run("lost-during-mint", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				f.account(t, "team", f.grain)
				f.store.lost = true
				if got := f.resolve(t, 1, 1); len(got) != 0 || len(f.inventory(t)) != 0 {
					t.Errorf("lost policy admitted %v", got)
				}
			})
			t.Run("self", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				f.forge.err = errors.New("unavailable")
				f.minted(t, f.account(t, f.profile.Login, "user"), 1, true)
			})
			t.Run("unsupported", func(t *testing.T) {
				f := newGrantFixture(t, provider, "unsupported")
				f.minted(t, f.account(t, "team", f.grain), 1, false)
			})
			if provider == "github" {
				t.Run("residency", func(t *testing.T) {
					f := newGrantFixture(t, provider, "residency")
					f.minted(t, f.account(t, "acme", "enterprise"), 1, false)
				})
			}
			t.Run("empty-list", func(t *testing.T) {
				f := newMembershipForge(t, provider, "direct")
				store := &fakeMembershipStore{}
				r := auth.NewMembershipResolver(store, map[string]auth.ForgeMembershipLister{provider: f.lister})
				got, err := r.ResolveAccounts(t.Context(), provider, "alice", f.profile(t, "alice"))
				if err != nil || len(got) != 0 || f.calls.Load() != 1 || !slices.Equal(store.gotPairs, []auth.MembershipKey{{Key: "alice", Granularity: "user"}}) {
					t.Errorf("empty list: admissions=%v err=%v calls=%d last query=%v", got, err, f.calls.Load(), store.gotPairs)
				}
			})
			t.Run("uncertain-self", func(t *testing.T) {
				f := newGrantFixture(t, provider, "uncertain")
				f.account(t, f.profile.Login, "user")
				f.unchanged(t, 1)
			})
			t.Run("uncertain-reservation", func(t *testing.T) {
				f := newGrantFixture(t, provider, "uncertain")
				a := f.account(t, "team", f.grain)
				f.seed(t, a, "old", "invited", "other.example", 42)
				f.seed(t, a, f.profile.Login, "invited", "", 0)
				f.unchanged(t, 1)
			})
			t.Run("different-authority", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "team", f.grain)
				f.seed(t, a, "old", "invited", "other.example", 42)
				g := f.seed(t, a, f.profile.Login, "invited", "", 0)
				f.unchanged(t, 0, auth.Admission{AccountID: a, GrantID: g})
			})
			t.Run("legacy-list-redirect", func(t *testing.T) {
				f := newGrantFixture(t, provider, "list-redirect")
				a := f.account(t, "team", f.grain)
				g := f.seed(t, a, f.profile.Login, "auto_join", "", 0)
				f.unchanged(t, 2, auth.Admission{AccountID: a, GrantID: g})
			})
			t.Run("list-redirect", func(t *testing.T) {
				f := newGrantFixture(t, provider, "list-redirect")
				f.account(t, "team", f.grain)
				f.unchanged(t, 2)
			})
			for name, query := range map[string]string{"grant-read": "ListGrantConflicts", "policy-read": "ListAutoJoinAccountsByKeys"} {
				t.Run(name, func(t *testing.T) {
					f := newGrantFixture(t, provider, "direct")
					// No later query can mask the first failure. Ignoring a
					// grant fault would fall through to a clean empty walk.
					// Ignoring a policy fault would return the self grant.
					f.forge.keys = nil
					f.profile = f.forge.profile(t, "alice")
					if name == "policy-read" {
						a := f.account(t, f.profile.Login, "user")
						f.seed(t, a, f.profile.Login, "auto_join", "", 0)
					}
					before := f.inventory(t)
					fault := errors.New(name + " unavailable")
					f.store.MembershipStore = auth.NewAccountMembershipStore(accountdb.New(failingGrantRead{f.pool, query, fault}))
					got, err := f.resolver.ResolveAdmissions(t.Context(), provider, f.profile.Login, f.profile)
					if !errors.Is(err, fault) || len(got) != 0 || f.forge.calls.Load() != 0 || f.store.mints != 0 ||
						!reflect.DeepEqual(before, f.inventory(t)) {
						t.Errorf("%s: admissions=%v err=%v list=%d mint=%d", name, got, err, f.forge.calls.Load(), f.store.mints)
					}
				})
			}
			t.Run("duplicate-policy", func(t *testing.T) {
				f := newMembershipForge(t, provider, "direct")
				role := "member"
				p := accountdb.LockGrantAccountRow{ID: uuid.New(), Provider: provider, AccountKey: "alice", Granularity: "user", AutoJoinRole: &role}
				store := &fakeMembershipStore{policies: []accountdb.LockGrantAccountRow{p, p}}
				r := auth.NewMembershipResolver(store, nil)
				got, err := r.ResolveAccounts(t.Context(), provider, "alice", f.profile(t, "alice"))
				if err != nil || !slices.Equal(got, []uuid.UUID{p.ID}) || store.mints != 1 {
					t.Errorf("duplicate policies returned %v, err=%v attempts=%d", got, err, store.mints)
				}
			})
			t.Run("enterprise", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				a := f.account(t, "acme", "enterprise")
				if provider == "gitlab" {
					f.unchanged(t, 1)
					return
				}
				// This fake echoes the reservation claim. Only the real
				// writer below strips the binding on enterprise insert.
				role := "member"
				fake := &fakeMembershipStore{policies: []accountdb.LockGrantAccountRow{{ID: a, Provider: provider,
					AccountKey: "acme", Granularity: "enterprise", AutoJoinRole: &role}}}
				r := auth.NewMembershipResolver(fake, map[string]auth.ForgeMembershipLister{provider: f.forge.lister},
					auth.WithEMUOAuthHost("https://acme.ghe.com"))
				got, err := r.ResolveAccounts(t.Context(), provider, f.profile.Login, f.profile)
				if err != nil || !slices.Equal(got, []uuid.UUID{a}) || len(fake.grants) != 1 ||
					fake.grants[0].ForgeHost == nil || *fake.grants[0].ForgeHost != f.forge.host || fake.grants[0].ForgeUserID == nil || *fake.grants[0].ForgeUserID != f.profile.ID {
					t.Errorf("enterprise writer received %+v, admissions %v, error %v", fake.grants, got, err)
				}
				f.minted(t, a, 2, false)
			})
			t.Run("mint-error", func(t *testing.T) {
				f := newGrantFixture(t, provider, "direct")
				self := f.account(t, f.profile.Login, "user")
				f.seed(t, self, f.profile.Login, "auto_join", "", 0)
				f.account(t, "team", f.grain)
				f.exec(t, `ALTER TABLE account_members ADD CONSTRAINT refuse_mint CHECK (false) NOT VALID`)
				before := f.inventory(t)
				got, err := f.resolver.ResolveAdmissions(t.Context(), provider, f.profile.Login, f.profile)
				if err == nil || !strings.Contains(err.Error(), "refuse_mint") || len(got) != 0 || f.store.mints != 1 || f.forge.calls.Load() != 1 {
					t.Errorf("group mint fault after self admission: admissions=%v err=%v attempts=%d", got, err, f.store.mints)
				}
				if !reflect.DeepEqual(before, f.inventory(t)) {
					t.Error("failed mint changed the grant set")
				}
			})
		})
	}
}

func (f *grantFixture) minted(t *testing.T, accountID uuid.UUID, calls int32, bound bool) {
	t.Helper()
	got := f.resolve(t, calls, 1)
	rows := f.inventory(t)
	if len(rows) != 1 || len(got) != 1 || got[0].AccountID != accountID || got[0].GrantID != rows[0].ID ||
		rows[0].AccountID != accountID || rows[0].Provider != f.provider || rows[0].MemberRef == nil || *rows[0].MemberRef != f.profile.Login ||
		rows[0].Origin != "auto_join" || rows[0].Role == nil || *rows[0].Role != "member" || rows[0].RevokedAt.Valid || rows[0].GrantRevision != 1 {
		t.Fatalf("admissions=%+v stored=%+v, want one new grant for %s", got, rows, accountID)
	}
	g := rows[0]
	if bound {
		if g.ForgeHost == nil || *g.ForgeHost != f.forge.host || g.ForgeUserID == nil || *g.ForgeUserID != f.profile.ID {
			t.Errorf("missing or wrong binding: %+v", g)
		}
	} else if g.ForgeHost != nil || g.ForgeUserID != nil {
		t.Errorf("unexpected binding: %+v", g)
	}
}

// Exercise the next sign-in and the role reader using the issued cookie.
func (f *grantFixture) signIn(t *testing.T, grant uuid.UUID) *auth.Session {
	t.Helper()
	got, err := f.resolver.ResolveAdmissions(t.Context(), f.provider, f.profile.Login, f.profile)
	if err != nil || len(got) != 1 || got[0].GrantID != grant {
		t.Fatalf("admissions=%v err=%v, want only grant %s", got, err, grant)
	}
	issuer, err := auth.NewPostgresRepository(f.pool).(auth.AdmissionRepository).ForAdmission(got[0])
	if err != nil {
		t.Fatal(err)
	}
	_, session, err := issuer.SignIn(t.Context(), f.provider, f.profile, got[0].AccountID)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func (f *grantFixture) checkRole(t *testing.T, cookie *auth.Session, wantAdmin bool) {
	t.Helper()
	user, session, err := auth.NewPostgresRepository(f.pool).Authenticate(t.Context(), cookie.PlainText)
	if err != nil {
		t.Fatal(err)
	}
	ctx := account.WithCookieEvidence(t.Context(), func(context.Context) account.CookieEvidence {
		return account.CookieEvidence{SessionID: uuid.MustParse(session.ID), UserID: uuid.MustParse(user.ID),
			AccountID: uuid.MustParse(session.AccountID), ForgeUser: session.VerifiedForgeUser(user)}
	})
	role, err := account.NewStore(accountdb.New(f.pool)).MemberRole(ctx, session.AccountID, f.provider, f.provider+":"+user.GitHubLogin)
	if err != nil || (role == "admin") != wantAdmin {
		t.Fatalf("role=%q err=%v, want admin=%t", role, err, wantAdmin)
	}
}

func (f *grantFixture) change(t *testing.T, r *account.MemberChange, action account.MemberAction) account.MemberResult {
	t.Helper()
	r.Action = action
	result, err := account.ChangeMember(t.Context(), accountdb.New(f.pool), *r)
	if err != nil {
		t.Fatal(err)
	}
	r.GrantID, r.Revision = result.Grant.ID, result.Grant.GrantRevision
	return result
}

func TestGrantHostChange(t *testing.T) {
	for _, mode := range []string{"verified", "unbound"} {
		t.Run(mode, func(t *testing.T) {
			f := newGrantFixture(t, "github", "direct")
			a := f.account(t, "team", "organization")
			old := f.seed(t, a, f.profile.Login, "invited", f.forge.host, 42)
			f.exec(t, "UPDATE account_members SET role='admin' WHERE id=$1", old)
			session := f.signIn(t, old)
			f.checkRole(t, session, true)
			r := account.MemberChange{MemberSelection: account.MemberSelection{Provider: "github", AccountKey: "team", MemberRef: f.profile.Login, GrantID: old, Revision: 1}}
			revoked := f.change(t, &r, account.MemberRevoke)
			if revoked.EndedSessions != 1 {
				t.Fatal("old session not swept")
			}
			next := newMembershipForge(t, "github", "direct")
			proof := identity.ForgeUser{Provider: "github", Subject: "github:" + f.profile.Login, Host: next.host, UserID: 42}
			if mode == "verified" {
				r.Authority, r.Proof = next.host, proof
			} else {
				r.Unsupported, r.Unbound = true, true
			}
			m := f.change(t, &r, account.MemberReplace).Grant
			if m.ID == old || *m.Role != "member" || m.Origin != "invited" || m.RevokedAt.Valid {
				t.Fatalf("replacement=%+v", m)
			}
			r.Role = "admin"
			f.change(t, &r, account.MemberInvite)
			rows := f.inventory(t)
			if len(rows) != 2 || rows[0].ID != old || *rows[0].RetiredMemberRef != f.profile.Login || rows[0].RevokedAt != revoked.Grant.RevokedAt ||
				*rows[0].ForgeHost != f.forge.host || *rows[0].ForgeUserID != 42 || rows[1].ID != m.ID || *rows[1].Role != "admin" {
				t.Fatalf("replacement lost history or new grant: %+v", rows)
			}
			if _, _, err := auth.NewPostgresRepository(f.pool).Authenticate(t.Context(), session.PlainText); !errors.Is(err, auth.ErrSessionNotFound) {
				t.Fatalf("old cookie: %v", err)
			}
			f.unchanged(t, 1)
			if mode == "unbound" {
				if m.ForgeHost != nil || m.ForgeUserID != nil {
					t.Fatal("unsupported replacement bound")
				}
			} else if *rows[1].ForgeHost != next.host || *rows[1].ForgeUserID != 42 {
				t.Fatal("wrong new holder")
			}
			f.profile = next.profile(t, f.profile.Login)
			f.checkRole(t, f.signIn(t, m.ID), mode == "verified")
			if mode == "unbound" {
				// A genuinely unsupported authority returns the same ID without a host.
				f.profile = newMembershipForge(t, "github", "unsupported").profile(t, f.profile.Login)
				f.checkRole(t, f.signIn(t, m.ID), true)
				f.profile = next.profile(t, f.profile.Login)
				r.Role, r.Unsupported, r.Unbound, r.Authority, r.Proof = "", false, false, next.host, proof
				f.change(t, &r, account.MemberEnroll)
				f.checkRole(t, f.signIn(t, m.ID), true)
			}
		})
	}
}

func TestReturnToGrantHost(t *testing.T) {
	for _, mode := range []string{"direct", "unsupported"} {
		t.Run(mode, func(t *testing.T) {
			f := newGrantFixture(t, "github", "direct")
			a := f.account(t, "team", "organization")
			original := f.profile
			old := f.seed(t, a, original.Login, "invited", f.forge.host, 42)
			f.exec(t, "UPDATE account_members SET role='admin' WHERE id=$1", old)
			first := f.signIn(t, old)
			f.checkRole(t, first, true)
			r := account.MemberChange{MemberSelection: account.MemberSelection{Provider: "github", AccountKey: "team", MemberRef: original.Login, GrantID: old, Revision: 1}}
			f.change(t, &r, account.MemberRevoke)
			next := newMembershipForge(t, "github", mode)
			proof := identity.ForgeUser{Provider: "github", Subject: "github:" + original.Login, Host: next.host, UserID: 42}
			unbound := mode == "unsupported"
			if unbound {
				r.Unsupported, r.Unbound = true, true
			} else {
				r.Authority, r.Proof = next.host, proof
			}
			second := f.change(t, &r, account.MemberReplace).Grant
			f.profile = next.profile(t, original.Login)
			away := f.signIn(t, second.ID)
			r.Unbound, r.AcknowledgeLoginOnly = false, unbound
			f.change(t, &r, account.MemberRevoke)
			proof.Host = f.forge.host
			r.Unsupported, r.AcknowledgeLoginOnly, r.Authority, r.Proof = false, false, proof.Host, proof
			back := f.change(t, &r, account.MemberReplace)
			if !back.Returned || back.RemovedLoginOnly != unbound || back.Grant.ID != old || back.Grant.GrantRevision != 4 ||
				back.Grant.Origin != "invited" || *back.Grant.Role != "member" || back.Grant.RevokedAt.Valid || back.Grant.RetiredMemberRef != nil {
				t.Fatalf("wrong return after host change: %+v (update account/README.md, fishhawkd/README.md, docs/ARCHITECTURE.md and docs/deploy/self-hosted.md)", back)
			}
			rows := f.inventory(t)
			if unbound && len(rows) != 1 || !unbound && (len(rows) != 2 || rows[1].ID != second.ID || *rows[1].RetiredMemberRef != original.Login) {
				t.Fatalf("wrong displaced grant: %+v", rows)
			}
			f.profile = original
			f.checkRole(t, f.signIn(t, old), false)
			r.Role = "admin"
			f.change(t, &r, account.MemberInvite)
			f.checkRole(t, f.signIn(t, old), true)
			for _, cookie := range []*auth.Session{first, away} {
				if _, _, err := auth.NewPostgresRepository(f.pool).Authenticate(t.Context(), cookie.PlainText); !errors.Is(err, auth.ErrSessionNotFound) {
					t.Errorf("ended cookie after return: %v", err)
				}
			}
		})
	}
}

func TestUnboundReplacementConflicts(t *testing.T) {
	for _, name := range []string{"other-login", "other-workspace", "automatic", "uncertain", "supported", "no-invitation"} {
		t.Run(name, func(t *testing.T) {
			mode := "unsupported"
			if name == "uncertain" || name == "supported" {
				mode = name
			}
			f := newGrantFixture(t, "github", mode)
			a := f.account(t, "team", f.grain)
			login, origin := f.profile.Login, "invited"
			if name == "other-login" {
				login = "bob"
			}
			old := f.seed(t, a, login, "invited", f.forge.host, 42)
			f.exec(t, "UPDATE account_members SET revoked_at=now(),retired_member_ref=member_ref,member_ref=NULL WHERE id=$1", old)
			if name == "other-workspace" {
				other := f.account(t, "other", f.grain)
				id := f.seed(t, other, login, origin, "", 0)
				f.unchanged(t, 0, auth.Admission{AccountID: other, GrantID: id})
				// Without the other invitation short-circuit, the reservation
				// must still block auto-join in its own workspace.
				f.exec(t, "DELETE FROM account_members WHERE id=$1", id)
			} else if name != "no-invitation" {
				if name == "automatic" {
					origin = "auto_join"
				}
				f.seed(t, a, f.profile.Login, origin, "", 0)
			}
			f.unchanged(t, 1)
		})
	}
}

func TestEnterpriseConversion(t *testing.T) {
	f := newGrantFixture(t, "github", "direct")
	a := f.account(t, "acme", "enterprise")
	f.exec(t, "UPDATE accounts SET auto_join_role='admin' WHERE id=$1", a)
	id := f.seed(t, a, f.profile.Login, "auto_join", "", 0)
	f.exec(t, "UPDATE account_members SET role='admin' WHERE id=$1", id)
	session := f.signIn(t, id)
	f.checkRole(t, session, true)
	f.exec(t, `INSERT INTO sessions(id,user_id,account_id,admitted_grant_id,token_hash,sliding_expires_at,absolute_expires_at,forge_subject,forge_host,forge_user_id)
		SELECT gen_random_uuid(),user_id,account_id,admitted_grant_id,'other',sliding_expires_at,absolute_expires_at,forge_subject,forge_host,43 FROM sessions WHERE id=$1`, session.ID)
	r := account.MemberChange{MemberSelection: account.MemberSelection{Provider: "github", AccountKey: "acme", MemberRef: f.profile.Login, GrantID: id, Revision: 1},
		Role: "member", Authority: f.forge.host, Proof: identity.ForgeUser{Provider: "github", Subject: "github:" + f.profile.Login, Host: f.forge.host, UserID: 42}}
	result := f.change(t, &r, account.MemberInvite)
	if result.EndedSessions != 1 {
		t.Fatalf("conversion ended %d sessions", result.EndedSessions)
	}
	f.checkRole(t, session, false)
	f.checkRole(t, f.signIn(t, id), false)
	rows := f.inventory(t)
	if len(rows) != 1 || rows[0].ID != id || rows[0].Origin != "invited" || *rows[0].Role != "member" ||
		*rows[0].ForgeHost != f.forge.host || *rows[0].ForgeUserID != 42 || f.forge.calls.Load() != 1 {
		t.Fatalf("enterprise invitation changed on sign-in: %+v", rows)
	}
}

func TestEnterpriseReservation(t *testing.T) {
	for _, which := range []string{"same", "other"} {
		t.Run(which, func(t *testing.T) {
			f := newGrantFixture(t, "github", "direct")
			a := f.account(t, "acme", "enterprise")
			host := f.forge.host
			if which == "other" {
				host = "other.example"
			}
			id := f.seed(t, a, "former", "invited", host, 42)
			f.exec(t, "UPDATE account_members SET revoked_at=now(),retired_member_ref=member_ref,member_ref=NULL WHERE id=$1", id)
			if which == "same" {
				f.unchanged(t, 1)
				return
			}
			got := f.resolve(t, 1, 1)
			rows := f.inventory(t)
			if len(got) != 1 || len(rows) != 2 || rows[1].ID != got[0].GrantID || rows[1].ForgeHost != nil || rows[1].ForgeUserID != nil {
				t.Fatalf("other host blocked unbound enterprise grant: %v %+v", got, rows)
			}
		})
	}
}

func TestPersonalGrantConfiguration(t *testing.T) {
	for _, name := range []string{"invalid-list", "mismatched-list", "api-as-issuer"} {
		t.Run(name, func(t *testing.T) {
			f := newGrantFixture(t, "github", "direct")
			a := f.account(t, f.profile.Login, "user")
			home := "https://" + f.forge.host
			u := auth.OAuthURLs{AuthorizeURL: home + "/authorize", TokenURL: home + "/token", UserURL: home + "/user", OrgsURL: home + "/orgs"}
			switch name {
			case "invalid-list":
				u.OrgsURL += "?unexpected=true"
			case "mismatched-list":
				other := newMembershipForge(t, "github", "direct")
				u.OrgsURL = "https://" + other.host + "/orgs"
			case "api-as-issuer":
				u.AuthorizeURL = "https://api.github.com/authorize"
			}
			if _, err := auth.ConfiguredGrantAuthority("github", u, ""); err == nil {
				t.Error("offline grant creation allowed")
			}
			client := auth.NewGitHubOAuth("id", "secret", "cb", u, f.forge.option)
			f.forge.client = client
			f.profile = f.forge.profile(t, f.profile.Login)
			f.resolver = auth.NewMembershipResolver(f.store, map[string]auth.ForgeMembershipLister{"github": client}).(auth.AdmissionResolver)
			before := f.inventory(t)
			got, err := f.resolver.ResolveAdmissions(t.Context(), "github", f.profile.Login, f.profile)
			if err != nil || len(got) != 0 || f.store.mints != 0 || !reflect.DeepEqual(f.inventory(t), before) {
				t.Fatalf("new personal grant: admissions=%v err=%v mints=%d rows=%v", got, err, f.store.mints, f.inventory(t))
			}
			host, id := f.forge.host, f.profile.ID
			if name == "api-as-issuer" {
				host, id = "", 0
			}
			grant := f.seed(t, a, f.profile.Login, "auto_join", host, id)
			f.exec(t, "UPDATE account_members SET role='member' WHERE id=$1", grant)
			f.signIn(t, grant)
			if rows := f.inventory(t); len(rows) != 1 || rows[0].ID != grant || rows[0].GrantRevision != 1 {
				t.Fatalf("existing grant changed: %+v", rows)
			}
		})
	}
}
