package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// TestRunMemberInvite_UsageErrors covers each missing-required flag branch with
// NO database: every case must exit exitUsage AND name the offending flag in the
// log, so a command failing for an unrelated reason cannot green a case. The
// dummy --db URL is never connected to because the guards fire first.
func TestRunMemberInvite_UsageErrors(t *testing.T) {
	memberEnvironment(t)
	const dummyDB = "postgres://%"
	cases := []struct {
		name    string
		args    []string
		wantSub string
	}{
		{"missing db", []string{"invite", "--provider", "github", "--account-key", "acme", "--member-ref", "octocat"}, "--db"},
		{"missing provider", []string{"invite", "--db", dummyDB, "--account-key", "acme", "--member-ref", "octocat"}, "--provider required"},
		{"missing account-key", []string{"invite", "--db", dummyDB, "--provider", "github", "--member-ref", "octocat"}, "--account-key required"},
		{"missing member-ref", []string{"invite", "--db", dummyDB, "--provider", "github", "--account-key", "acme"}, "--member-ref required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			got := runMember(tc.args, &out)
			if got != exitUsage {
				t.Fatalf("exit = %d, want %d; log:\n%s", got, exitUsage, out.String())
			}
			if !strings.Contains(out.String(), tc.wantSub) {
				t.Errorf("log %q does not name %q", out.String(), tc.wantSub)
			}
		})
	}
}

// TestRunMemberList_MissingDBIsUsage covers the list verb's own --db guard.
func TestRunMemberList_MissingDBIsUsage(t *testing.T) {
	memberEnvironment(t)
	var out bytes.Buffer
	if got := runMember([]string{"list"}, &out); got != exitUsage {
		t.Fatalf("exit = %d, want %d; log:\n%s", got, exitUsage, out.String())
	}
	if !strings.Contains(out.String(), "--db") {
		t.Errorf("log %q does not name --db", out.String())
	}
}

// TestRunMember_UnknownSubcommand pins the dispatch usage path.
func TestRunMember_UnknownSubcommand(t *testing.T) {
	var out bytes.Buffer
	if got := runMember([]string{"banana"}, &out); got != exitUsage {
		t.Fatalf("exit = %d, want %d", got, exitUsage)
	}
	if !strings.Contains(out.String(), "unknown subcommand") {
		t.Errorf("log missing usage error: %s", out.String())
	}
}

// With an existing account and complete proof, only the domain role
// allow-list prevents this command from granting a misspelled role.
func TestRunMemberInvite_InvalidRoleIsUsage(t *testing.T) {
	memberEnvironment(t)
	url := pgtest.NewURL(t)
	// The account must exist so the role check (not the missing-account check) is
	// what refuses.
	seedAccount(t, url, "github", "acme")

	var out bytes.Buffer
	got := runMember([]string{"invite", "--db", url, "--provider", "github", "--account-key", "acme", "--member-ref", "octocat", "--role", "superuser", "--forge-host", "github.com", "--forge-user-id", "42"}, &out)
	if got != exitUsage {
		t.Fatalf("exit = %d, want %d (validation → usage); log:\n%s", got, exitUsage, out.String())
	}
	if !strings.Contains(out.String(), `"superuser"`) {
		t.Errorf("log %q does not name the rejected role", out.String())
	}
}

// An unknown account is an operational failure. Check the account-create
// remedy and read committed state through a separate pool.
func TestRunMemberInvite_UnknownAccountFailsClosed(t *testing.T) {
	memberEnvironment(t)
	url := pgtest.NewURL(t)

	var out bytes.Buffer
	got := runMember([]string{"invite", "--db", url, "--provider", "github", "--account-key", "never-created", "--member-ref", "octocat", "--forge-host", "github.com", "--forge-user-id", "42"}, &out)
	if got != exitFailure {
		t.Fatalf("exit = %d, want %d (unknown account → failure, not usage); log:\n%s", got, exitFailure, out.String())
	}
	if !strings.Contains(out.String(), "fishhawkd account create") {
		t.Errorf("log %q does not name the account-create remedy", out.String())
	}

	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	var count int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM account_members`).Scan(&count); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if count != 0 {
		t.Errorf("account_members count = %d after a fail-closed invite, want 0 (no implicit write)", count)
	}
}

// TestRunMemberInvite_PrintsSuccessLineAndSeamAdmitsDBOnly is the cross-boundary
// seam test (CLI → domain → sqlc → Postgres → login gate). It drives the real
// verbs, asserts the invite success line prints every documented field
// (condition 4), then constructs the real membership resolver with an EMPTY
// lister registry — the load-bearing part: it proves the invited grant admits
// from the database ALONE, with no registered provider lister consulted
// (ADR-057 Amendment A2) — and asserts the invited login is admitted to exactly
// the created account while an uninvited login is admitted to nothing.
func TestRunMemberInvite_PrintsSuccessLineAndSeamAdmitsDBOnly(t *testing.T) {
	memberEnvironment(t)
	url := pgtest.NewURL(t)

	var requests atomic.Int32
	forge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"paired"}`)
		case "/user":
			fmt.Fprint(w, `{"login":"octocat","id":42}`)
		default:
			t.Errorf("unexpected forge request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer forge.Close()
	host := forge.Listener.Addr().String()
	urls := auth.OAuthURLs{AuthorizeURL: forge.URL + "/authorize", TokenURL: forge.URL + "/token", UserURL: forge.URL + "/user", OrgsURL: forge.URL + "/orgs"}
	t.Setenv("FISHHAWKD_OAUTH_AUTHORIZE_URL", urls.AuthorizeURL)
	t.Setenv("FISHHAWKD_OAUTH_TOKEN_URL", urls.TokenURL)
	t.Setenv("FISHHAWKD_OAUTH_USER_URL", urls.UserURL)
	t.Setenv("FISHHAWKD_OAUTH_ORGS_URL", urls.OrgsURL)
	t.Setenv("FISHHAWKD_GITHUB_API_URL", "https://api.other.example")
	t.Setenv("FISHHAWKD_GITHUB_UPLOAD_URL", "https://upload.other.example")
	out := captureStdout(t, func() {
		var log bytes.Buffer
		if got := runAccount([]string{"create", "--db", url, "--provider", "github", "--account-key", "acme"}, &log); got != exitOK {
			t.Fatalf("account create exit = %d; log:\n%s", got, log.String())
		}
		if got := runMember([]string{"invite", "--db", url, "--provider", "github", "--account-key", "acme", "--member-ref", "octocat", "--role", "admin", "--forge-host", host, "--forge-user-id", "42"}, &log); got != exitOK {
			t.Fatalf("member invite exit = %d; log:\n%s", got, log.String())
		}
	})
	if n := requests.Load(); n != 0 {
		t.Errorf("offline invite made %d forge requests", n)
	}
	for _, want := range []string{"invited member id=", "account_key=acme", "provider=github", "member_ref=octocat", "role=admin", "origin=invited", "revision=1", "forge_host=" + host + " forge_user_id=42", "status=active"} {
		if !strings.Contains(out, want) {
			t.Errorf("invite success line %q missing %q", out, want)
		}
	}

	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var acctID string
	if err := pool.QueryRow(ctx, `SELECT id FROM accounts WHERE provider = 'github' AND account_key = 'acme'`).Scan(&acctID); err != nil {
		t.Fatalf("read account id: %v", err)
	}

	// The empty lister map is deliberate: an invited grant must admit with NO
	// registered lister, forge-independently.
	resolver := auth.NewMembershipResolver(
		auth.NewAccountMembershipStore(accountdb.New(pool)),
		map[string]auth.ForgeMembershipLister{},
	)

	client := auth.NewGitHubOAuth("client", "secret", "", urls, auth.WithOAuthTransport(forge.Client().Transport))
	exchange, err := client.ExchangeForSession(ctx, "code")
	if err != nil {
		t.Fatal(err)
	}
	profile, err := client.FetchSessionProfile(ctx, exchange)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := resolver.ResolveAccounts(ctx, "github", exchange.AccessToken(), *profile)
	if err != nil {
		t.Fatalf("ResolveAccounts(invited): %v", err)
	}
	if len(ids) != 1 || ids[0].String() != acctID {
		t.Errorf("invited login admitted to %v, want exactly [%s]", ids, acctID)
	}

	if n := requests.Load(); n != 2 {
		t.Errorf("expected only the token and profile requests, got %d", n)
	}
	uninvited, err := resolver.ResolveAccounts(ctx, "github", "", auth.GitHubProfile{Login: "stranger", ID: 43})
	if err != nil {
		t.Fatalf("ResolveAccounts(uninvited): %v", err)
	}
	if len(uninvited) != 0 {
		t.Errorf("uninvited login admitted to %v, want nothing", uninvited)
	}
}

// TestRunMemberList_RendersOriginAndFilters asserts the list surface: the
// empty-result line on a fresh database, an invited row rendered with its origin
// and owning account_key, and the --provider / --account-key filters (a row under
// a different provider is excluded).
func TestRunMemberList_RendersOriginAndFilters(t *testing.T) {
	memberEnvironment(t)
	url := pgtest.NewURL(t)

	empty := captureStdout(t, func() {
		var log bytes.Buffer
		if got := runMember([]string{"list", "--db", url}, &log); got != exitOK {
			t.Fatalf("list on empty db exit = %d; log:\n%s", got, log.String())
		}
	})
	if !strings.Contains(empty, "no members granted") {
		t.Errorf("empty list output %q missing the no-members line", empty)
	}

	seedAccount(t, url, "github", "acme")
	seedAccount(t, url, "gitlab", "widgets")
	t.Setenv("FISHHAWKD_GITLAB_BASE_URL", "https://gitlab.example:8443/prefix")
	invite := func(provider, key, ref, host string) {
		var log bytes.Buffer
		if got := runMember([]string{"invite", "--db", url, "--provider", provider, "--account-key", key, "--member-ref", ref, "--forge-host", host, "--forge-user-id", "42"}, &log); got != exitOK {
			t.Fatalf("invite %s/%s/%s exit = %d; log:\n%s", provider, key, ref, got, log.String())
		}
	}
	invite("github", "acme", "octocat", "github.com")
	invite("gitlab", "widgets", "gluser", "gitlab.example:8443")

	all := captureMemberList(t, []string{"list", "--db", url})
	if !strings.Contains(all, "octocat") || !strings.Contains(all, "invited") || !strings.Contains(all, "acme") {
		t.Errorf("unfiltered list %q missing the invited row / origin / account_key", all)
	}

	byProvider := captureMemberList(t, []string{"list", "--db", url, "--provider", "github"})
	if !strings.Contains(byProvider, "octocat") {
		t.Errorf("github-filtered list %q missing octocat", byProvider)
	}
	if strings.Contains(byProvider, "gluser") {
		t.Errorf("github-filtered list %q leaked the gitlab member gluser", byProvider)
	}

	byKey := captureMemberList(t, []string{"list", "--db", url, "--account-key", "widgets"})
	if !strings.Contains(byKey, "gluser") || !strings.Contains(byKey, "forge_host=gitlab.example:8443 forge_user_id=42") {
		t.Errorf("widgets-filtered list %q missing gluser", byKey)
	}
	if strings.Contains(byKey, "octocat") {
		t.Errorf("widgets-filtered list %q leaked the acme member octocat", byKey)
	}
}

// seedAccount creates an account via the shipped account verb so the member
// tests do not hand-roll an INSERT.
func seedAccount(t *testing.T, url, provider, key string) {
	t.Helper()
	var out bytes.Buffer
	if got := runAccount([]string{"create", "--db", url, "--provider", provider, "--account-key", key}, &out); got != exitOK {
		t.Fatalf("seed account %s/%s exit = %d; log:\n%s", provider, key, got, out.String())
	}
}

// captureMemberList returns the rendered inventory on stdout.
func captureMemberList(t *testing.T, args []string) string {
	t.Helper()
	return captureStdout(t, func() {
		var log bytes.Buffer
		if got := runMember(args, &log); got != exitOK {
			t.Fatalf("member list exit = %d; log:\n%s", got, log.String())
		}
	})
}

func memberEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"DATABASE_URL", "GITHUB_API_URL", "GITHUB_UPLOAD_URL", "OAUTH_AUTHORIZE_URL",
		"OAUTH_TOKEN_URL", "OAUTH_USER_URL", "OAUTH_ORGS_URL", "GITLAB_BASE_URL"} {
		t.Setenv("FISHHAWKD_"+name, "")
	}
}

type memberCLI struct {
	db   string
	pool *pgxpool.Pool
}

func newMemberCLI(t *testing.T) memberCLI {
	t.Helper()
	memberEnvironment(t)
	db := pgtest.NewURL(t)
	pool, err := pgxpool.New(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c := memberCLI{db, pool}
	c.exec(t, `INSERT INTO accounts(id,provider,account_key,granularity) VALUES
		(gen_random_uuid(),'github','acme','organization'),
		(gen_random_uuid(),'github','other','organization'),
		(gen_random_uuid(),'gitlab','acme','group')`)
	return c
}

func (c memberCLI) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := c.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

const memberLogin = "--provider github --account-key acme --member-ref alice"
const memberHolder = "--forge-host github.com --forge-user-id 42"

func (c memberCLI) seed(t *testing.T, bound, revoked bool) string {
	t.Helper()
	id := uuid.New()
	c.exec(t, `INSERT INTO account_members(id,account_id,provider,member_ref,origin,role,forge_host,forge_user_id,revoked_at)
		SELECT $1,id,provider,'alice','invited','admin',CASE WHEN $2 THEN 'github.com' END,
		CASE WHEN $2 THEN 42 END,CASE WHEN $3 THEN now() END FROM accounts WHERE provider='github' AND account_key='acme'`, id, bound, revoked)
	c.exec(t, `INSERT INTO account_members(id,account_id,provider,member_ref,origin)
		SELECT gen_random_uuid(),id,provider,'decoy','auto_join' FROM accounts`)
	return memberLogin + " --grant-id " + id.String() + " --revision 1"
}

func (c memberCLI) snapshot(t *testing.T) []accountdb.GrantInventoryRow {
	t.Helper()
	rows, err := accountdb.New(c.pool).ListGrantInventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (c memberCLI) run(t *testing.T, cmd, flags string, extra ...string) (int, string, string) {
	t.Helper()
	args := append([]string{cmd, "--db", c.db}, strings.Fields(flags)...)
	var code int
	var log bytes.Buffer
	out := captureStdout(t, func() { code = runMember(append(args, extra...), &log) })
	return code, out, log.String()
}

func (c memberCLI) refuse(t *testing.T, cmd, flags string, want int, reason string, extra ...string) {
	t.Helper()
	before := c.snapshot(t)
	code, out, log := c.run(t, cmd, flags, extra...)
	first, _, _ := strings.Cut(log, "\n")
	if code != want || out != "" || !strings.Contains(first, reason) {
		t.Errorf("got exit %d stdout %q stderr %q, want exit %d with %q and no stdout", code, out, log, want, reason)
	}
	if !reflect.DeepEqual(before, c.snapshot(t)) {
		t.Error("refused command changed committed grants")
	}
}

func TestMemberCLISelection(t *testing.T) {
	for _, cmd := range []string{"invite", "list", "bind", "revoke"} {
		t.Run(cmd, func(t *testing.T) {
			c := newMemberCLI(t)
			selection := c.seed(t, true, cmd == "bind")
			c.selectorCases(t, cmd, selection)
			switch cmd {
			case "invite":
				c.inviteCases(t)
				t.Run("admin-needs-role", func(t *testing.T) {
					c.refuse(t, "invite", selection+" "+memberHolder, exitUsage, "specify --role")
				})
				t.Run("duplicate", func(t *testing.T) {
					flags := "--member-ref wrong --provider github --account-key acme --member-ref bob --forge-host github.com --forge-user-id 43"
					c.refuse(t, cmd, flags, exitUsage, "duplicate --member-ref")
				})
				t.Run("port-mismatch", func(t *testing.T) {
					flags := memberLogin + " --forge-host github.com:443 --forge-user-id 42"
					const reason = "--forge-host must match the canonical configured web OAuth authority including port"
					_, r, err := parseMember(cmd, strings.Fields("--db "+c.db+" "+flags))
					if err == nil || err.Error() != reason || r.Authority != "" {
						t.Errorf("parser passed mismatched proof: authority=%q err=%v", r.Authority, err)
					}
					c.refuse(t, cmd, flags, exitUsage, reason)
				})
			case "list":
				c.listCases(t, selection)
				t.Run("stale", func(t *testing.T) {
					c.refuse(t, cmd, strings.Replace(selection, "--revision 1", "--revision 2", 1), exitFailure, "stale or missing grant selection")
				})
			case "bind":
				c.bindCases(t, selection)
				t.Run("bad-combination", func(t *testing.T) {
					c.refuse(t, cmd, selection+" --renew --replace --forge-host github.com --forge-user-id 43", exitUsage, "choose only one")
				})
			case "revoke":
				testRevokeCases(t)
				t.Run("mixed-ack", func(t *testing.T) {
					c.refuse(t, cmd, selection+" --acknowledge-login-only "+memberHolder, exitUsage, "cannot combine holder proof")
				})
			}
		})
	}
}

// Seed conflicting observations directly on both the selected and a decoy
// grant. A committed sweep must end exactly the former, even on enrollment.
func TestMemberRemovalOutput(t *testing.T) {
	for _, name := range []string{"revoke", "replace", "login-only", "enroll", "rollback", "replace-rollback"} {
		t.Run(name, func(t *testing.T) {
			c := newMemberCLI(t)
			rollback := strings.HasSuffix(name, "rollback")
			sel := c.seed(t, name != "login-only" && name != "enroll", name == "replace" || name == "replace-rollback")
			c.exec(t, `INSERT INTO users(id,github_user_id,github_login,name) VALUES(gen_random_uuid(),91,'moved','Different')`)
			c.exec(t, `INSERT INTO sessions(id,user_id,account_id,admitted_grant_id,token_hash,sliding_expires_at,absolute_expires_at,forge_subject,forge_host,forge_user_id)
				SELECT gen_random_uuid(),u.id,a.id,m.id,m.member_ref,now()+interval '1 day',now()+interval '7 days','github:moved','github.com',91
				FROM users u CROSS JOIN accounts a JOIN account_members m ON m.account_id=a.id
				WHERE a.provider='github' AND a.account_key='acme' AND u.github_user_id=91`)
			cmd := "revoke"
			switch name {
			case "replace", "replace-rollback":
				cmd, sel = "bind", sel+" --replace --forge-host github.com --forge-user-id 43"
			case "login-only":
				sel += " --acknowledge-login-only"
			case "enroll":
				cmd, sel = "bind", sel+" "+memberHolder
			}
			if rollback {
				c.exec(t, `CREATE FUNCTION fail_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'write blocked'; END $$;
					CREATE TRIGGER fail_change BEFORE UPDATE ON account_members FOR EACH ROW EXECUTE FUNCTION fail_change()`)
			}
			t.Setenv("OWNER_TOKEN", "owner-secret-marker")
			t.Setenv("FISHHAWKD_DATABASE_URL", "db-secret-marker")
			if rollback {
				c.refuse(t, cmd, sel, exitFailure, "write blocked")
			} else {
				code, out, log := c.run(t, cmd, sel)
				if code != exitOK || log != "" || !strings.Contains(out, "account_key=acme provider=github") || !strings.Contains(out, "ended_sessions=1") {
					t.Fatalf("exit %d out %q err %q", code, out, log)
				}
				if name == "enroll" {
					if !strings.Contains(out, "forge_user_id=42") || strings.Contains(out, "curl") {
						t.Errorf("enrollment output %q", out)
					}
				} else {
					if strings.Contains(out, c.db) || strings.Contains(out, "--db") {
						t.Error("removal output includes database argument")
					}
					checkRemovalWarning(t, out, name == "login-only")
					if name == "revoke" {
						// Run the printed example only against this disposable clone.
						t.Setenv("FISHHAWKD_DATABASE_URL", c.db)
						var diagnostic bytes.Buffer
						captureStdout(t, func() {
							if code := run([]string{"oauth", "token", "revoke", "--subject", "github:alice"}, &diagnostic); code != exitOK {
								t.Errorf("check removal advice in member.go and docs/deploy/self-hosted.md: %s", diagnostic.String())
							}
						})
					}
				}
			}
			var revoked, live []string
			err := c.pool.QueryRow(t.Context(), `SELECT array_agg(token_hash ORDER BY token_hash) FILTER (WHERE revoked_at IS NOT NULL),
					array_agg(token_hash ORDER BY token_hash) FILTER (WHERE revoked_at IS NULL) FROM sessions`).Scan(&revoked, &live)
			if err != nil {
				t.Fatal(err)
			}
			want := "[alice] [decoy]"
			if rollback {
				want = "[] [alice decoy]"
			}
			if got := fmt.Sprint(revoked, " ", live); got != want {
				t.Errorf("committed ended/live sessions %s, want %s", got, want)
			}
		})
	}
}

func checkRemovalWarning(t *testing.T, out string, loginOnly bool) {
	t.Helper()
	prev := -1
	for _, part := range []string{
		"remove the person's permission on the operator repository", "prevent fresh login tokens",
		"member access", "24-hour idle", "seven-day absolute", "Review login reuse", "neither API nor OAuth tokens",
		"current and previous subjects", "dedicated tokens", "separate valid owner credential",
		`curl -fsS -H "Authorization: Bearer $OWNER_TOKEN" "$BASE/v0/tokens"`,
		`curl -fsS -X DELETE -H "Authorization: Bearer $OWNER_TOKEN" "$BASE/v0/tokens/$TOKEN_ID"`,
		`FROM api_tokens WHERE subject = 'github:alice' AND revoked_at IS NULL`, "superuser", "BYPASSRLS", "UPDATE 1",
		`UPDATE api_tokens SET revoked_at = now() WHERE id = '<reviewed-id>' AND revoked_at IS NULL`,
		"subject-wide across all clients", "refresh and access",
		`fishhawkd oauth token revoke --subject 'github:alice'`,
		"Re-inventory after outstanding exchanges", "cleanup credential last",
	} {
		pos := strings.Index(out, part)
		if pos <= prev {
			t.Fatalf("missing or out of order %q in %q (keep docs/deploy/self-hosted.md and backend/cmd/fishhawkd/README.md in sync)", part, out)
		}
		prev = pos
	}
	if strings.Contains(out, "secret-marker") || strings.Contains(out, "--client") ||
		strings.Contains(out, "turn off auto-join") != loginOnly ||
		strings.Contains(out, "cannot identify a renamed holder's unlinked sessions or reserve an unknown ID") != loginOnly {
		t.Errorf("unsafe or inaccurate cleanup advice %q", out)
	}
}

func (c memberCLI) success(t *testing.T, cmd, flags string, want ...string) string {
	t.Helper()
	code, out, log := c.run(t, cmd, flags)
	if code != exitOK || log != "" {
		t.Fatalf("%s exit=%d stderr=%q", cmd, code, log)
	}
	for _, part := range want {
		if !strings.Contains(out, part) {
			t.Errorf("%s output %q missing %q (check backend/cmd/fishhawkd/README.md, backend/internal/account/README.md and docs/deploy/self-hosted.md)", cmd, out, part)
		}
	}
	return out
}

func (c memberCLI) selectorCases(t *testing.T, cmd, sel string) {
	suffix := map[string]string{"invite": " " + memberHolder, "bind": " --renew " + memberHolder}[cmd]
	full := sel + suffix
	id := strings.Fields(sel)[7]
	for _, tc := range []struct{ name, flags, reason string }{
		{"missing", strings.Replace(full, "--account-key acme", "", 1), "--account-key required"},
		{"invalid-provider", strings.Replace(full, "github", "other", 1), `provider "other"`},
		{"unknown-flag", full + " --origin invited", `unknown flag "--origin"`},
		{"extra-argument", full + " extra", "unexpected argument"},
		{"terminator", full + " --", "unexpected argument"},
		{"partial-selector", strings.Replace(full, "--revision 1", "", 1), "--revision requires"},
		{"missing-id", memberLogin + " --revision 1", "--grant-id required"},
		{"invalid-uuid", strings.Replace(full, id, "bad", 1), "canonical nonzero UUID"},
		{"zero-uuid", strings.Replace(full, id, uuid.Nil.String(), 1), "canonical nonzero UUID"},
		{"compact-uuid", strings.Replace(full, id, strings.ReplaceAll(id, "-", ""), 1), "canonical nonzero UUID"},
		{"bad-revision", strings.Replace(full, "--revision 1", "--revision 0", 1), "--revision requires"},
		{"blank", strings.Replace(full, "--account-key acme", "--account-key=", 1), "--account-key requires a nonempty"},
		{"flag-as-value", strings.Replace(full, "--account-key acme", "--account-key", 1), "--account-key requires a value"},
		{"inline-flag", strings.Replace(full, "--account-key acme", "--account-key=--role", 1), "--account-key requires a nonempty"},
	} {
		t.Run(tc.name, func(t *testing.T) { c.refuse(t, cmd, tc.flags, exitUsage, tc.reason) })
	}
	t.Run("padded", func(t *testing.T) {
		c.refuse(t, cmd, strings.Replace(full, "--account-key acme", "", 1), exitUsage, "--account-key requires a nonempty, unpadded value", "--account-key", " acme")
	})
	t.Run("truncated", func(t *testing.T) {
		c.refuse(t, cmd, strings.Replace(full, "--account-key acme", "", 1), exitUsage, "--account-key requires a value", "--account-key")
	})
	if cmd != "invite" {
		t.Run("duplicate", func(t *testing.T) { c.refuse(t, cmd, "--provider=gitlab "+full, exitUsage, "duplicate --provider") })
		t.Run("no-selection", func(t *testing.T) { c.refuse(t, cmd, memberLogin, exitUsage, "--grant-id required") })
	}
	if cmd != "list" {
		t.Run("stale", func(t *testing.T) {
			c.refuse(t, cmd, strings.Replace(full, "--revision 1", "--revision 2", 1), exitFailure, "grant or policy changed")
		})
	}
	t.Run("conflict", func(t *testing.T) {
		reason := "grant or policy changed"
		if cmd == "list" {
			reason = "stale or missing grant selection"
		}
		c.refuse(t, cmd, strings.Replace(full, "alice", "other", 1), exitFailure, reason)
	})
}

func (c memberCLI) inviteCases(t *testing.T) {
	const fresh = "--provider github --account-key acme --member-ref fresh"
	for _, tc := range []struct{ name, proof, reason string }{
		{"missing-proof", "", "--forge-host required"},
		{"partial-host", "--forge-host github.com", "--forge-user-id requires"},
		{"partial-id", "--forge-user-id 43", "--forge-host required"},
		{"zero", "--forge-host github.com --forge-user-id 0", "--forge-user-id requires"},
		{"negative", "--forge-host github.com --forge-user-id -1", "--forge-user-id requires"},
		{"overflow", "--forge-host github.com --forge-user-id 9223372036854775808", "--forge-user-id requires"},
		{"nondecimal", "--forge-host github.com --forge-user-id 0x2b", "--forge-user-id requires"},
		{"leading-zero", "--forge-host github.com --forge-user-id 043", "--forge-user-id requires"},
		{"signed", "--forge-host github.com --forge-user-id +44", "--forge-user-id requires"},
		{"noncanonical", "--forge-host GitHub.com --forge-user-id 43", "--forge-host must match"},
		{"host-mismatch", "--forge-host example.com --forge-user-id 43", "--forge-host must match"},
		{"mixed", "--unbound " + memberHolder, "cannot combine holder proof"},
		{"supported-unbound", "--unbound", "--unbound requires"},
		{"wrong-rename-mode", memberHolder + " --new-member-ref bob", `unknown flag "--new-member-ref"`},
		{"wrong-renew-mode", memberHolder + " --renew", `unknown flag "--renew"`},
		{"wrong-ack-mode", memberHolder + " --acknowledge-login-only", `unknown flag "--acknowledge-login-only"`},
		{"blank-role", memberHolder + " --role=", "--role requires a nonempty"},
		{"false-switch", "--unbound=false", "--unbound takes no value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.refuse(t, "invite", fresh+"-"+tc.name+" "+tc.proof, exitUsage, tc.reason)
		})
	}
	t.Run("unknown-account", func(t *testing.T) {
		c.refuse(t, "invite", strings.Replace(fresh, "acme", "unknown", 1)+" "+memberHolder, exitFailure, "fishhawkd account create")
	})
	t.Run("create-only", func(t *testing.T) {
		c.refuse(t, "invite", memberLogin+" "+memberHolder, exitFailure, "login occupied")
	})
	t.Run("bad-config", func(t *testing.T) {
		for _, env := range []string{"AUTHORIZE", "TOKEN", "USER", "ORGS"} {
			t.Run(env, func(t *testing.T) {
				t.Setenv("FISHHAWKD_OAUTH_"+env+"_URL", "://malformed")
				c.refuse(t, "invite", fresh+"-"+strings.ToLower(env)+" --unbound", exitUsage, "invalid github web OAuth configuration")
			})
		}
		c.refuse(t, "invite", strings.Replace(fresh, "github", "gitlab", 1)+" --unbound", exitUsage, "invalid gitlab web OAuth configuration")
	})
	t.Run("unsupported", func(t *testing.T) {
		for _, provider := range []string{"github", "gitlab"} {
			t.Run(provider, func(t *testing.T) {
				t.Setenv("FISHHAWKD_OAUTH_TOKEN_URL", "https://other.example/token")
				t.Setenv("FISHHAWKD_GITLAB_BASE_URL", "http://gitlab.example")
				login := strings.Replace(fresh, "github", provider, 1)
				c.refuse(t, "invite", login+" "+memberHolder, exitUsage, "use --unbound")
				out := c.success(t, "invite", login+" --unbound", "role=member origin=invited status=active unbound", "ineligible for ratification", "login reuse")
				if strings.Contains(out, "forge_user_id=") {
					t.Error("unsupported grant reported a binding")
				}
				var unbound bool
				err := c.pool.QueryRow(t.Context(), `SELECT forge_host IS NULL AND forge_user_id IS NULL FROM account_members WHERE provider=$1 AND member_ref='fresh'`, provider).Scan(&unbound)
				if err != nil || !unbound {
					t.Fatalf("stored unbound=%v err=%v", unbound, err)
				}
			})
		}
	})
}

func (c memberCLI) listCases(t *testing.T, sel string) {
	t.Run("empty", func(t *testing.T) {
		if out := c.success(t, "list", "--account-key=absent"); out != "no members granted\n" {
			t.Errorf("empty inventory: %q", out)
		}
	})
	t.Run("filter", func(t *testing.T) {
		out := c.success(t, "list", "--provider github --account-key acme", "member_ref=alice", "member_ref=decoy")
		if strings.Count(out, "\n") != 2 || strings.Contains(out, "other") || strings.Contains(out, "gitlab") {
			t.Errorf("leaked grants %q", out)
		}
	})
	t.Run("exact", func(t *testing.T) {
		id := strings.Fields(sel)[7]
		out := c.success(t, "list", sel)
		if out != "id="+id+" revision=1 account_key=acme provider=github member_ref=alice role=admin origin=invited status=active forge_host=github.com forge_user_id=42\n" {
			t.Errorf("wrong exact roster %q", out)
		}
		for _, pair := range [][2]string{{id, uuid.NewString()}, {"github", "gitlab"}, {"acme", "other"}} {
			c.refuse(t, "list", strings.Replace(sel, pair[0], pair[1], 1), exitFailure, "stale or missing grant selection")
		}
	})
	t.Run("retired", func(t *testing.T) {
		id := uuid.New()
		c.exec(t, `INSERT INTO account_members(id,account_id,provider,member_ref,retired_member_ref,origin,revoked_at,forge_host,forge_user_id)
			SELECT $1,id,provider,NULL,'alice','invited',now(),'github.com',77 FROM accounts WHERE provider='github' AND account_key='acme'`, id)
		out := c.success(t, "list", memberLogin+" --grant-id "+id.String()+" --revision 1", "retired_member_ref=alice role=NULL origin=invited status=retired", "forge_user_id=77")
		if strings.Count(out, "\n") != 1 {
			t.Errorf("history mixed with current %q", out)
		}
	})
	t.Run("unbound", func(t *testing.T) {
		c.success(t, "list", "--provider gitlab", "role=NULL origin=auto_join status=active unbound", "ineligible for ratification", "login reuse")
	})
	t.Run("legacy", func(t *testing.T) {
		c.exec(t, `UPDATE account_members SET member_ref=E'line\nbreak',role='two words' WHERE provider='gitlab'`)
		c.success(t, "list", "--provider gitlab", `member_ref="line\nbreak" role="two words"`)
	})
	t.Run("unbound-flag", func(t *testing.T) { c.refuse(t, "list", sel+" --unbound", exitUsage, `unknown flag "--unbound"`) })
	t.Run("proof-flag", func(t *testing.T) {
		c.refuse(t, "list", sel+" "+memberHolder, exitUsage, `unknown flag "--forge-host"`)
	})
	t.Run("id-alone", func(t *testing.T) {
		c.refuse(t, "list", "--grant-id "+uuid.NewString(), exitUsage, "--provider required")
	})
	t.Run("revision-alone", func(t *testing.T) { c.refuse(t, "list", "--revision 1", exitUsage, "--provider required") })
}

func (c memberCLI) bindCases(t *testing.T, sel string) {
	t.Run("missing-proof", func(t *testing.T) { c.refuse(t, "bind", sel, exitUsage, "--forge-host required") })
	t.Run("role-override", func(t *testing.T) {
		c.refuse(t, "bind", sel+" --replace --forge-host github.com --forge-user-id 43 --role admin", exitUsage, `unknown flag "--role"`)
	})
	t.Run("occupied", func(t *testing.T) {
		c.refuse(t, "bind", sel+" --new-member-ref decoy "+memberHolder, exitFailure, "login occupied")
	})
	t.Run("rename-renew", func(t *testing.T) {
		c.refuse(t, "bind", sel+" --new-member-ref free --renew "+memberHolder, exitUsage, "choose only one")
	})
	t.Run("rename-replace", func(t *testing.T) {
		c.refuse(t, "bind", sel+" --new-member-ref free --replace "+memberHolder, exitUsage, "choose only one")
	})
	t.Run("unbound-replace", func(t *testing.T) {
		f := newMemberCLI(t)
		selected := f.seed(t, true, true)
		f.refuse(t, "bind", selected+" --replace --unbound", exitUsage, "--unbound requires")
		t.Setenv("FISHHAWKD_OAUTH_TOKEN_URL", "https://other.example/token")
		out := f.success(t, "bind", selected+" --replace --unbound", "replaced member", "role=member origin=invited status=active unbound")
		checkRemovalWarning(t, out, false)
	})
	t.Run("unsupported-proof", func(t *testing.T) {
		t.Setenv("FISHHAWKD_OAUTH_TOKEN_URL", "https://other.example/token")
		c.refuse(t, "revoke", sel+" "+memberHolder, exitUsage, "--acknowledge-login-only")
		c.refuse(t, "bind", sel+" "+memberHolder, exitUsage, "enrollment is unavailable")
		c.refuse(t, "bind", sel+" --new-member-ref new "+memberHolder, exitUsage, "rename is unavailable")
		c.refuse(t, "bind", sel+" --replace "+memberHolder, exitUsage, "use --unbound")
		c.refuse(t, "bind", sel+" --renew "+memberHolder, exitUsage, "use --unbound")
	})
	t.Run("return", func(t *testing.T) {
		f := newMemberCLI(t)
		selected := f.seed(t, false, true)
		f.exec(t, `INSERT INTO account_members(id,account_id,provider,member_ref,retired_member_ref,role,forge_host,forge_user_id,revoked_at)
			SELECT gen_random_uuid(),account_id,provider,NULL,'alice','admin','github.com',42,now()
			FROM account_members WHERE member_ref='alice'`)
		out := f.success(t, "bind", selected+" --replace "+memberHolder, "returned member", "removed the login-only entry", "role=member origin=invited status=active")
		checkRemovalWarning(t, out, false)
	})
	t.Run("unbound-renew", func(t *testing.T) {
		f := newMemberCLI(t)
		selected := f.seed(t, false, true)
		f.refuse(t, "bind", selected+" --renew --unbound", exitFailure, "renewal requires")
		t.Setenv("FISHHAWKD_OAUTH_TOKEN_URL", "https://other.example/token")
		f.success(t, "bind", selected+" --renew --unbound", "renewed member", "status=active unbound")
	})
	t.Run("rename-renew-success", func(t *testing.T) {
		f := newMemberCLI(t)
		selected := f.seed(t, true, true)
		f.success(t, "bind", selected+" --new-member-ref free "+memberHolder, "renamed member", "member_ref=free", "revision=2", "status=revoked", "forge_user_id=42")
		selected = strings.NewReplacer("alice", "free", "--revision 1", "--revision 2").Replace(selected)
		f.success(t, "bind", selected+" --renew "+memberHolder, "renewed member", "revision=3", "status=active")
		f.success(t, "invite", strings.Replace(selected, "--revision 2", "--revision 3", 1)+" --role member "+memberHolder, "revision=4", "role=member")
	})
}

func testRevokeCases(t *testing.T) {
	for _, name := range []string{"missing-ack", "proofless", "stored-proof", "verify", "contradiction", "partial-proof"} {
		t.Run(name, func(t *testing.T) {
			f := newMemberCLI(t)
			sel := f.seed(t, name == "stored-proof" || name == "contradiction", false)
			switch name {
			case "verify":
				f.success(t, "revoke", sel+" "+memberHolder, "status=revoked", "forge_user_id=42", "ended_sessions=0")
			case "contradiction":
				f.refuse(t, "revoke", sel+" --forge-host github.com --forge-user-id 43", exitFailure, "proof contradicts")
			case "partial-proof":
				f.refuse(t, "revoke", sel+" --forge-host github.com", exitUsage, "--forge-user-id requires")
			case "missing-ack":
				f.refuse(t, "revoke", sel, exitUsage, "verify the holder or use --acknowledge-login-only")
			case "proofless":
				t.Setenv("FISHHAWKD_OAUTH_USER_URL", "://malformed")
				f.success(t, "revoke", sel+" --acknowledge-login-only", "status=revoked unbound", "ended_sessions=0", "Login-only revocation")
			case "stored-proof":
				t.Setenv("FISHHAWKD_OAUTH_USER_URL", "://malformed")
				f.success(t, "revoke", sel, "status=revoked", "forge_user_id=42", "ended_sessions=0")
			}
		})
	}
}

func TestRunMemberHelp(t *testing.T) {
	t.Setenv("FISHHAWKD_DATABASE_URL", "secret-marker")
	for _, cmd := range []string{"invite", "bind", "list", "revoke"} {
		for _, arg := range []string{"-h", "--help", "--unknown"} {
			var log bytes.Buffer
			code := runMember([]string{cmd, arg}, &log)
			if code != exitUsage || strings.Contains(log.String(), "secret-marker") || !strings.Contains(log.String(), "Usage of fishhawkd member "+cmd) ||
				(arg != "--unknown" && !strings.HasPrefix(log.String(), "Usage of")) {
				t.Errorf("%s %s: exit=%d unexpected or unsafe usage", cmd, arg, code)
			}
			for _, flag := range []string{"--db", "--grant-id", "--revision", "--new-member-ref", "--replace", "--renew", "--forge-host", "--forge-user-id", "--unbound", "--acknowledge-login-only"} {
				if !strings.Contains(log.String(), flag) {
					t.Errorf("%s usage missing %s (check docs/deploy/self-hosted.md and backend/cmd/fishhawkd/README.md)", cmd, flag)
				}
			}
		}
	}
}

func TestRunMemberDatabase(t *testing.T) {
	c := newMemberCLI(t)
	t.Setenv("FISHHAWKD_DATABASE_URL", c.db)
	t.Run("env", func(t *testing.T) {
		if got := captureMemberList(t, []string{"list"}); got != "no members granted\n" {
			t.Errorf("env inventory %q", got)
		}
	})
	t.Run("blank-override", func(t *testing.T) {
		var log bytes.Buffer
		if code := runMember([]string{"list", "--db="}, &log); code != exitUsage || !strings.Contains(log.String(), "--db requires a nonempty") {
			t.Errorf("exit %d err %q", code, log.String())
		}
	})
	t.Run("padded-env", func(t *testing.T) {
		t.Setenv("FISHHAWKD_DATABASE_URL", " "+c.db)
		if _, _, err := parseMember("list", nil); err == nil || !strings.Contains(err.Error(), "must be unpadded") {
			t.Errorf("db parse=%v", err)
		}
	})
	t.Run("connect", func(t *testing.T) {
		f := memberCLI{"postgres://%", c.pool}
		f.refuse(t, "list", "", exitFailure, "connect: parse db url")
	})
	t.Run("read", func(t *testing.T) {
		c.exec(t, "ALTER TABLE account_members RENAME TO unavailable")
		code, out, log := c.run(t, "list", "")
		if code != exitFailure || out != "" || !strings.Contains(log, `relation "account_members" does not exist`) {
			t.Errorf("exit %d out %q err %q", code, out, log)
		}
	})
}

func TestRunMemberPinsSelection(t *testing.T) {
	c := newMemberCLI(t)
	sel := c.seed(t, false, false)
	t.Setenv("FISHHAWKD_DATABASE_URL", c.db)
	args := strings.Fields(sel + " " + memberHolder)
	db, change, err := parseMember("bind", args)
	if err != nil {
		t.Fatal(err)
	}
	// A second read of any of these sources would select different values.
	t.Setenv("FISHHAWKD_DATABASE_URL", "postgres://%")
	t.Setenv("FISHHAWKD_OAUTH_TOKEN_URL", "https://other.example/token")
	args[5], args[7], args[9], args[11], args[13] = "other", uuid.NewString(), "2", "other.example", "43"
	var log bytes.Buffer
	var code int
	out := captureStdout(t, func() { code = executeMember("bind", db, change, &log) })
	if code != exitOK || log.Len() != 0 || !strings.Contains(out, "enrolled member") {
		t.Fatalf("exit %d out %q err %q", code, out, log.String())
	}
	var matches bool
	err = c.pool.QueryRow(t.Context(), `SELECT forge_host='github.com' AND forge_user_id=42 AND grant_revision=2 AND member_ref='alice' FROM account_members WHERE id=$1`, strings.Fields(sel)[7]).Scan(&matches)
	if err != nil || !matches {
		t.Errorf("validated selection not committed: matches=%v err=%v", matches, err)
	}
}

// The listener is reachable and closes each connection immediately. A late
// refusal by ChangeMember could otherwise mask a missing pre-connect check.
func TestRunMemberBeforeConnect(t *testing.T) {
	memberEnvironment(t)
	var dials atomic.Int32
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew {
			dials.Add(1)
			_ = conn.Close()
		}
	}
	server.Start()
	defer server.Close()
	db := "postgres://test@" + server.Listener.Addr().String() + "/db?sslmode=disable"
	t.Setenv("FISHHAWKD_DATABASE_URL", db)
	for _, tc := range []struct{ cmd, flags, reason string }{
		{"invite", memberLogin + " " + memberHolder + " --role admn", `role "admn"`},
		{"invite", memberLogin + " --forge-host github.com", "--forge-user-id requires"},
		{"invite", memberLogin + " --unbound", "--unbound requires"},
		{"bind", memberLogin, "--grant-id required"},
		{"revoke", memberLogin, "--grant-id required"},
		{"list", "--member-ref alice", "--provider required"},
		{"list", "--provider invalid", `provider "invalid"`},
	} {
		var log bytes.Buffer
		code := runMember(append([]string{tc.cmd}, strings.Fields(tc.flags)...), &log)
		if code != exitUsage || !strings.Contains(log.String(), tc.reason) || dials.Load() != 0 {
			t.Fatalf("%s exit=%d database dials=%d log=%q", tc.cmd, code, dials.Load(), log.String())
		}
	}
	var log bytes.Buffer
	if code := runMember([]string{"list"}, &log); code != exitFailure || dials.Load() == 0 {
		t.Fatalf("valid list failed to reach the database listener: exit=%d dials=%d", code, dials.Load())
	}
}

// Exercise the bootstrap commands from docs/deploy/self-hosted.md with an
// isolated database. The login alone is insufficient on public GitHub.
func TestRunMemberBootstrap(t *testing.T) {
	memberEnvironment(t)
	db := pgtest.NewURL(t)
	t.Setenv("FISHHAWKD_DATABASE_URL", db)
	seedAccount(t, db, "github", "acme-corp")
	args := []string{"invite", "--db", db, "--provider", "github", "--account-key", "acme-corp", "--member-ref", "outside-collaborator", "--role", "member"}
	var log bytes.Buffer
	if code := runMember(args, &log); code != exitUsage || !strings.Contains(log.String(), "--forge-host required") {
		t.Fatalf("check docs/deploy/self-hosted.md and backend/cmd/fishhawkd/README.md: login-only invite exit=%d err=%q", code, log.String())
	}
	log.Reset()
	if code := runMember(append(args, "--forge-host", "github.com", "--forge-user-id", "42"), &log); code != exitOK {
		t.Fatalf("invite exit %d err=%q", code, log.String())
	}
	if got := captureMemberList(t, []string{"list", "--db", db}); !strings.Contains(got, "member_ref=outside-collaborator role=member origin=invited status=active forge_host=github.com forge_user_id=42") {
		t.Errorf("check docs/deploy/self-hosted.md and backend/internal/account/README.md: got %q", got)
	}
}
