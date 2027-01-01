package account

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

type credentialGrant struct {
	provider                                    string // github if empty
	account, login, retired, role, origin, host string
	number                                      int64
	revoked                                     bool
}

func seedCredentialGrants(t *testing.T, pool *pgxpool.Pool, grants ...credentialGrant) map[string]uuid.UUID {
	t.Helper()
	accounts := map[string]uuid.UUID{}
	null := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	for _, g := range grants {
		if g.account == "" {
			g.account = "one"
		}
		if g.provider == "" {
			g.provider = "github"
		}
		if g.provider != "github" {
			g.account += "-" + g.provider
		}
		policy := "admin"
		if g.account == "lowered" {
			policy = "member"
		}
		if _, ok := accounts[g.account]; !ok {
			accounts[g.account] = uuid.New()
			if _, err := pool.Exec(t.Context(), `INSERT INTO accounts (id,provider,account_key,granularity,auto_join_role)
				VALUES ($1,$2,$3,'organization',$4)`, accounts[g.account], g.provider, g.account, policy); err != nil {
				t.Fatal(err)
			}
		}
		if g.origin == "" {
			g.origin = "invited"
		}
		var number *int64
		if g.number != 0 {
			number = &g.number
		}
		if _, err := pool.Exec(t.Context(), `INSERT INTO account_members
			(id,account_id,provider,member_ref,retired_member_ref,role,origin,forge_host,forge_user_id,revoked_at)
			VALUES (gen_random_uuid(),$1,$2,$3,$4,$5,$6,$7,$8,CASE WHEN $9 THEN now() END)`,
			accounts[g.account], g.provider, null(g.login), null(g.retired), null(g.role), g.origin, null(g.host), number, g.revoked); err != nil {
			t.Fatal(err)
		}
	}
	return accounts
}

func TestLoginMayCreateToken(t *testing.T) {
	alice := identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: "github.com", UserID: 42}
	bound := credentialGrant{login: "alice", role: "admin", host: "github.com", number: 42}
	unbound := credentialGrant{account: "two", login: "alice", role: "admin"}
	with := func(g credentialGrant, change func(*credentialGrant)) credentialGrant { change(&g); return g }
	for _, tc := range []struct {
		name   string
		holder identity.ForgeUser
		grants []credentialGrant
		want   bool
	}{
		{"no grant at all", alice, nil, true},
		{"somebody else's grants", alice, []credentialGrant{{login: "bob", role: "member", host: "github.com", number: 7}, {login: "carol", role: "member"}}, true},
		{"only admin, bound", alice, []credentialGrant{bound}, true},
		{"only admin, unbound", alice, []credentialGrant{unbound}, true},
		{"admin in two workspaces, one bound, one not", alice, []credentialGrant{bound, unbound}, true},
		{"automatic admin", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.origin = "auto_join" })}, true},
		{"member, bound", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.role = "member" })}, false},
		{"member, unbound", alice, []credentialGrant{with(unbound, func(g *credentialGrant) { g.role = "member" })}, false},
		{"no role", alice, []credentialGrant{with(unbound, func(g *credentialGrant) { g.role = "" })}, false},
		{"automatic admin after the policy was lowered", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.account, g.origin = "lowered", "auto_join" })}, false},
		{"revoked, bound", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.revoked = true })}, false},
		{"revoked, unbound", alice, []credentialGrant{with(unbound, func(g *credentialGrant) { g.revoked = true })}, false},
		{"admin here, member elsewhere", alice, []credentialGrant{bound, with(unbound, func(g *credentialGrant) { g.role = "member" })}, false},
		{"member under an earlier login", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.login, g.role = "alice-old", "member" })}, false},
		{"retired under an earlier login", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.login, g.retired, g.revoked = "", "alice-old", true })}, false},
		{"login reused, entry bound to the earlier holder", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.number = 7 })}, true},
		{"another person's number and login on another host", alice, []credentialGrant{{login: "bob", role: "member", host: "old.example", number: 7}}, true},
		{"old host, member with the same number", alice, []credentialGrant{{login: "alice-old", role: "member", host: "old.example", number: 42}}, false},
		{"old host, revoked with the same login", alice, []credentialGrant{{login: "alice", role: "admin", host: "old.example", number: 7, revoked: true}}, false},
		{"old host with a port", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.host = "github.com:8443" })}, false},
		{"moved as the guide describes", alice, []credentialGrant{bound, {retired: "alice", role: "admin", host: "old.example", number: 42, revoked: true}}, true},
		{"moved, but only a member on the new host", alice, []credentialGrant{with(bound, func(g *credentialGrant) { g.role = "member" }),
			{retired: "alice", role: "admin", host: "old.example", number: 42, revoked: true}}, false},
		{"moved in another workspace only", alice, []credentialGrant{bound, {account: "two", login: "alice", role: "admin", host: "old.example", number: 42}}, false},
		{"same number and login at another provider", alice, []credentialGrant{{provider: "gitlab", login: "alice", role: "member", host: "old.example", number: 42}}, true},
		{"unbound, other letter case, revoked", alice, []credentialGrant{{login: "Alice", role: "member", revoked: true}}, false},
		{"unbound, other letter case, admin", alice, []credentialGrant{{login: "Alice", role: "admin"}}, false},
		{"login replaced a bound holder, now bound itself", alice, []credentialGrant{
			bound, {retired: "alice", role: "admin", host: "github.com", number: 7, revoked: true}}, true},
		{"misspelled leftover beside the person's own entry", alice, []credentialGrant{{login: "Alice", role: "admin"}, bound}, true},
		{"revoked misspelled leftover beside the person's own entry", alice, []credentialGrant{{login: "Alice", role: "member", revoked: true}, bound}, true},
		{"misspelled leftover beside a member entry", alice, []credentialGrant{{login: "Alice", role: "admin"}, with(bound, func(g *credentialGrant) { g.role = "member" })}, false},
		{"misspelled leftover beside a revoked entry", alice, []credentialGrant{{login: "Alice", role: "admin"}, with(bound, func(g *credentialGrant) { g.revoked = true })}, false},
		{"misspelled entry in another workspace", alice, []credentialGrant{{account: "two", login: "Alice", role: "member"}, bound}, false},
		{"other letter case, now bound", alice, []credentialGrant{{login: "Alice", role: "admin", host: "github.com", number: 42}}, true},
		{"login replaced a bound holder in other letter case", alice, []credentialGrant{
			{login: "alice", role: "admin"}, {retired: "Alice", role: "admin", host: "github.com", number: 7, revoked: true}}, false},
		{"login replaced a bound holder and isn't bound itself", alice, []credentialGrant{
			{login: "alice", role: "admin"}, {retired: "alice", role: "admin", host: "github.com", number: 7, revoked: true}}, false},
		{"number unknown, only unbound grants", identity.ForgeUser{}, []credentialGrant{unbound}, true},
		{"number unknown, a bound grant exists", identity.ForgeUser{}, []credentialGrant{{login: "bob", role: "admin", host: "github.com", number: 7}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			seedCredentialGrants(t, pool, tc.grants...)
			got, err := NewStore(accountdb.New(pool)).LoginMayCreateToken(t.Context(), "github:alice", tc.holder)
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
	t.Run("unreadable", func(t *testing.T) {
		pool := pgtest.NewPool(t)
		pool.Close()
		if got, err := NewStore(accountdb.New(pool)).LoginMayCreateToken(t.Context(), "github:alice", alice); got || err == nil {
			t.Fatalf("got %v, %v, want an error", got, err)
		}
		if got, err := (*Store)(nil).LoginMayCreateToken(t.Context(), "github:alice", alice); got || err == nil {
			t.Fatalf("no store: got %v, %v, want an error", got, err)
		}
		if got, err := NewStore(accountdb.New(pool)).LoginMayCreateToken(t.Context(), "alice", alice); got || err == nil {
			t.Fatalf("unqualified: got %v, %v, want an error", got, err)
		}
	})
}

func TestStillAdmin(t *testing.T) {
	pool := pgtest.NewPool(t)
	store := NewStore(accountdb.New(pool))
	accounts := seedCredentialGrants(t, pool,
		credentialGrant{login: "alice", role: "admin", host: "github.com", number: 42},
		credentialGrant{login: "bob", role: "member"},
		credentialGrant{login: "carol", role: "admin", revoked: true},
		credentialGrant{login: "erin", role: "admin", origin: "auto_join"},
		credentialGrant{account: "lowered", login: "frank", role: "admin", origin: "auto_join"},
		credentialGrant{account: "two", login: "dave", role: "admin"})
	one, two := accounts["one"].String(), accounts["two"].String()
	entry := func(login string) GrantRevision {
		t.Helper()
		g := GrantRevision{Revision: 1}
		if err := pool.QueryRow(t.Context(), `SELECT id FROM account_members WHERE member_ref=$1`, login).Scan(&g.ID); err != nil {
			t.Fatal(err)
		}
		return g
	}
	check := func(account, provider, subject string, g GrantRevision) (ok bool, err error) {
		tx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context())
		return store.StillAdmin(t.Context(), tx, account, provider, subject, g)
	}
	alice := entry("alice")
	for _, tc := range []struct {
		name, account, provider, subject string
		grant                            GrantRevision
		want                             bool
	}{
		{"admin", one, "github", "github:alice", alice, true},
		{"earlier revision", one, "github", "github:alice", GrantRevision{alice.ID, 0}, false},
		{"later revision", one, "github", "github:alice", GrantRevision{alice.ID, 2}, false},
		{"no entry", one, "github", "github:alice", GrantRevision{}, false},
		{"another entry", one, "github", "github:alice", entry("erin"), false},
		{"entry that is gone", one, "github", "github:alice", GrantRevision{uuid.New(), 1}, false},
		{"member", one, "github", "github:bob", entry("bob"), false},
		{"revoked", one, "github", "github:carol", entry("carol"), false},
		{"automatic admin", one, "github", "github:erin", entry("erin"), true},
		{"automatic admin, policy lowered", accounts["lowered"].String(), "github", "github:frank", entry("frank"), false},
		{"entry of another workspace", one, "github", "github:dave", entry("dave"), false},
		{"admin there", two, "github", "github:dave", entry("dave"), true},
		{"no workspace", "", "github", "github:alice", alice, false},
		{"other provider", one, "gitlab", "gitlab:alice", alice, false},
		{"unqualified subject", one, "github", "alice", alice, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := check(tc.account, tc.provider, tc.subject, tc.grant); err != nil || got != tc.want {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
	if _, err := check("not-a-uuid", "github", "github:alice", alice); err == nil {
		t.Error("a malformed workspace was accepted")
	}
	if got, err := check(uuid.NewString(), "github", "github:alice", alice); got || err == nil {
		t.Errorf("unknown workspace: got %v, %v, want an error", got, err)
	}

	// Until the writing transaction ends, neither the entry nor the policy
	// changes, also not through a writer that skips the workspace lock.
	t.Run("holds", func(t *testing.T) {
		tx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context())
		if ok, err := store.StillAdmin(t.Context(), tx, one, "github", "github:erin", entry("erin")); !ok || err != nil {
			t.Fatal(ok, err)
		}
		for name, sql := range map[string]string{
			"entry":  `UPDATE account_members SET role='member', grant_revision=grant_revision+1 WHERE member_ref='erin'`,
			"policy": `UPDATE accounts SET auto_join_role='member' WHERE account_key='one'`,
			"lock":   `SELECT FROM accounts WHERE account_key='one' FOR NO KEY UPDATE`,
		} {
			_, err := pool.Exec(t.Context(), `SET lock_timeout='100ms'; `+sql+`; RESET lock_timeout`)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "55P03" {
				t.Errorf("%s: %v, want a lock timeout", name, err)
			}
		}
		// Other exchanges in the workspace go on.
		if ok, err := check(one, "github", "github:alice", alice); !ok || err != nil {
			t.Errorf("parallel check: %v, %v", ok, err)
		}
	})
}

func TestApproveAsAdmin(t *testing.T) {
	failed := errors.New("write failed")
	for _, tc := range []struct {
		name, change string // change runs before the session exists
		fault        error
		want         bool
	}{
		{name: "admin", want: true},
		{name: "member", change: "UPDATE account_members SET role='member'"},
		{name: "revoked", change: "UPDATE account_members SET revoked_at=now()"},
		{name: "no cookie"},
		{name: "write fails", fault: failed},
		{name: "unreadable"},
		{name: "no store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			store := NewStore(accountdb.New(f.pool))
			grant := f.grant("alice")
			f.exec("UPDATE account_members SET grant_revision=7")
			if tc.change != "" {
				f.exec(tc.change)
			}
			session := f.session(f.account, f.user, &grant)
			ctx := t.Context()
			if tc.name != "no cookie" {
				ctx = WithCookieEvidence(ctx, func(context.Context) CookieEvidence {
					return CookieEvidence{SessionID: session, UserID: f.user, AccountID: f.account}
				})
			}
			wantErr := tc.fault != nil
			switch tc.name {
			case "unreadable":
				f.exec("ALTER TABLE account_members RENAME TO unreadable")
				wantErr = true
			case "no store":
				store, wantErr = nil, true
			}
			ran := false
			got, err := store.ApproveAsAdmin(ctx, f.account.String(), "github", "github:alice", func(tx pgx.Tx, g GrantRevision) error {
				ran = true
				if want := (GrantRevision{grant, 7}); g != want {
					t.Errorf("entry = %v, want %v", g, want)
				}
				if _, err := tx.Exec(ctx, "UPDATE users SET name='written'"); err != nil {
					t.Error(err)
				}
				// No grant change can start before the write has ended.
				_, err := f.pool.Exec(ctx, "SET lock_timeout='100ms'; SELECT FROM accounts WHERE account_key='acme' FOR NO KEY UPDATE; RESET lock_timeout")
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != "55P03" {
					t.Errorf("workspace lock: %v, want a lock timeout", err)
				}
				return tc.fault
			})
			if got != tc.want || (err != nil) != wantErr || (tc.fault != nil && !errors.Is(err, tc.fault)) {
				t.Errorf("got %v, %v, want %v, error %v", got, err, tc.want, wantErr)
			}
			if ran != (tc.want || tc.fault != nil) {
				t.Errorf("write ran: %v", ran)
			}
			var name string
			grantOK(t, f.pool.QueryRow(t.Context(), "SELECT name FROM users").Scan(&name))
			if (name == "written") != tc.want {
				t.Errorf("written: %q", name)
			}
		})
	}
}

// A consent stays bound to a revision only if every writer raises it. The Go
// copy is what runs, and parts of it are kept by hand.
func TestEntryWritersRaiseRevision(t *testing.T) {
	raises := regexp.MustCompile(`grant_revision = (account_members\.)?grant_revision \+ 1`)
	for _, file := range []string{"queries.sql", "db/queries.sql.go"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		updates := 0
		for _, q := range strings.Split(string(raw), "-- name: ")[1:] {
			q, _, _ = strings.Cut(q, "`\n")
			if strings.Contains(q, "UPDATE account_members") ||
				strings.Contains(q, "INSERT INTO account_members") && strings.Contains(q, "DO UPDATE") {
				updates++
				if !raises.MatchString(q) {
					name, _, _ := strings.Cut(q, " ")
					t.Errorf("%s: %s changes an entry without raising its revision", file, name)
				}
			}
		}
		if updates != 4 {
			t.Errorf("%s: found %d queries that change an entry, want 4", file, updates)
		}
	}
}
