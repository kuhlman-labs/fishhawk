package account

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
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

func TestAdminSince(t *testing.T) {
	pool := pgtest.NewPool(t)
	store := NewStore(accountdb.New(pool))
	accounts := seedCredentialGrants(t, pool,
		credentialGrant{login: "alice", role: "admin", host: "github.com", number: 42},
		credentialGrant{login: "bob", role: "member"},
		credentialGrant{login: "carol", role: "admin", revoked: true},
		credentialGrant{account: "two", login: "dave", role: "admin"})
	one, two := accounts["one"].String(), accounts["two"].String()
	var changed time.Time
	if err := pool.QueryRow(t.Context(), `SELECT updated_at FROM account_members WHERE member_ref='alice'`).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name, account, provider, subject string
		issued                           time.Time
		want                             bool
	}{
		{"admin", one, "github", "github:alice", later, true},
		{"consent at the moment of the change", one, "github", "github:alice", changed, true},
		{"grant changed after the consent", one, "github", "github:alice", changed.Add(-time.Microsecond), false},
		{"member", one, "github", "github:bob", later, false},
		{"revoked", one, "github", "github:carol", later, false},
		{"admin in another workspace", one, "github", "github:dave", later, false},
		{"admin there", two, "github", "github:dave", later, true},
		{"no workspace", "", "github", "github:alice", later, false},
		{"other provider", one, "gitlab", "github:alice", later, false},
		{"unknown", one, "github", "github:erin", later, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := store.AdminSince(t.Context(), tc.account, tc.provider, tc.subject, tc.issued); err != nil || got != tc.want {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
	if _, err := store.AdminSince(t.Context(), "not-a-uuid", "github", "github:alice", later); err == nil {
		t.Error("a malformed workspace was accepted")
	}
	if got, err := (*Store)(nil).AdminSince(t.Context(), one, "github", "github:alice", later); got || err == nil {
		t.Errorf("no store: got %v, %v, want an error", got, err)
	}
	pool.Close()
	if got, err := store.AdminSince(t.Context(), one, "github", "github:alice", later); got || err == nil || errors.Is(err, t.Context().Err()) {
		t.Errorf("unreadable: got %v, %v, want an error", got, err)
	}
}
