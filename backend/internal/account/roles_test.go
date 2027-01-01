package account

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// Exercise the production transaction from a clean connection where even
// the intended session is invisible until the tenant has been set.
func restrictedRoleStore(f grantQueryFixture) *Store {
	t := f.t
	t.Helper()
	role := pgx.Identifier{"role_reader_" + uuid.NewString()}.Sanitize()
	f.exec("CREATE ROLE " + role + " NOSUPERUSER NOBYPASSRLS")
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+role+"; DROP ROLE "+role)
		if err != nil {
			t.Error(err)
		}
	})
	f.exec("GRANT " + role + " TO CURRENT_USER; GRANT USAGE ON SCHEMA public TO " + role +
		"; GRANT SELECT ON sessions,users,accounts,account_members TO " + role)
	cfg := f.pool.Config()
	cfg.MaxConns = 1
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+role)
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	grantOK(t, err)
	t.Cleanup(pool.Close)
	var isolated bool
	grantOK(t, pool.QueryRow(t.Context(), `SELECT row_security_active('sessions')
		AND relforcerowsecurity AND NOT EXISTS (SELECT FROM sessions)
		FROM pg_class WHERE oid='sessions'::regclass`).Scan(&isolated))
	if !isolated {
		t.Fatal("restricted reader must start with FORCE RLS hiding the linked session")
	}
	return NewStore(accountdb.New(pool))
}

// Override only the tenant readback in a dedicated pool on this test clone.
// The bypass role would otherwise see the admin session even with no setting.
func roleSettingFault(f grantQueryFixture, value string) *Store {
	f.exec("CREATE FUNCTION public.current_setting(text,boolean) RETURNS text LANGUAGE SQL AS $$ SELECT " + value + "::text $$")
	cfg := f.pool.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = "public,pg_catalog"
	p, err := pgxpool.NewWithConfig(f.t.Context(), cfg)
	grantOK(f.t, err)
	f.t.Cleanup(p.Close)
	return NewStore(accountdb.New(p))
}

// Match the whole statement. A substring match would cancel BEGIN ... READ
// COMMITTED before the query could return an otherwise usable admin role.
type cancelRoleCommit struct{}

func (cancelRoleCommit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if d.SQL == "commit" {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled
	}
	return ctx
}

func (cancelRoleCommit) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestMemberRole(t *testing.T) {
	t.Run("invalid-context", testInvalidRoleContext)
	for _, tc := range []struct{ name, want, fault string }{
		{"tenant", RoleAdmin, ""}, {"bypass", RoleAdmin, ""},
		{"missing-setting", "", "missing or mismatched grant tenant"},
		{"empty-setting", "", "missing or mismatched grant tenant"},
		{"wrong-setting", "", "missing or mismatched grant tenant"},
		{"pool-failure", "", "closed pool"}, {"query-failure", "", "context canceled"},
		{"commit-failure", "", "context canceled"}, {"nil-store", "", "missing role store"},
		{"missing-context", "", ""}, {"other-user", "", ""}, {"other-account", "", ""},
		{"wrong-ref", "", ""}, {"wrong-provider", "", ""}, {"wrong-grant", "", ""},
		{"missing-grant", "", ""}, {"no-link", "", ""}, {"expired", "", ""}, {"absolute-expiry", "", ""},
		{"revoked-session", "", ""}, {"revoked-grant", "", ""}, {"retired", "", ""}, {"stale", "", ""}, {"at-update", RoleAdmin, ""}, {"just-before", "", ""},
		{"policy-off", "", ""}, {"policy-changed", "", ""}, {"automatic", RoleAdmin, ""},
		{"wrong-grain", RoleMember, ""}, {"wrong-key", RoleMember, ""}, {"empty-key", RoleMember, ""},
		{"unknown-role", RoleMember, ""}, {"null-role", RoleMember, ""}, {"member", RoleMember, ""},
		{"wrong-id", RoleMember, ""}, {"wrong-host", RoleMember, ""}, {"wrong-subject", RoleMember, ""},
		{"missing-proof", RoleMember, ""}, {"missing-observation", RoleMember, ""},
		{"other-cookie", RoleMember, ""}, {"malformed", RoleMember, ""}, {"unbound", RoleAdmin, ""},
		{"unbound-observed", RoleAdmin, ""}, {"unbound-retired", RoleAdmin, ""}, {"unbound-other-login", RoleAdmin, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			store := NewStore(accountdb.New(f.pool))
			grant := f.grant("alice")
			holder := identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: "forge.example:8443", UserID: 42}
			if tc.name == "malformed" {
				holder.Host = "FORGE.example:8443"
			}
			if !strings.HasPrefix(tc.name, "unbound") {
				f.exec("UPDATE account_members SET forge_host=$1,forge_user_id=$2 WHERE id=$3", holder.Host, holder.UserID, grant)
			}
			switch tc.name {
			case "unbound-retired", "unbound-other-login":
				prior := "alice"
				if tc.name == "unbound-other-login" {
					prior = "bob"
				}
				f.exec(`INSERT INTO account_members(id,account_id,member_ref,retired_member_ref,forge_host,forge_user_id,revoked_at)
                    VALUES(gen_random_uuid(),$1,NULL,$2,'old.example',41,now())`, f.account, prior)
			case "revoked-grant":
				f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", grant)
			case "retired":
				f.exec("UPDATE account_members SET retired_member_ref=member_ref,member_ref=NULL,revoked_at=now() WHERE id=$1", grant)
			case "unknown-role", "null-role", "member":
				f.exec("UPDATE account_members SET role=$1 WHERE id=$2", map[string]any{"unknown-role": "admn", "member": "member"}[tc.name], grant)
			case "policy-off", "policy-changed", "automatic", "wrong-grain", "wrong-key", "empty-key":
				f.exec("UPDATE account_members SET origin='auto_join' WHERE id=$1", grant)
			}
			// Issue after any grant change so freshness cannot mask a refusal.
			link := grant
			if tc.name == "wrong-grant" {
				link = f.grant("bob")
			}
			sid := f.session(f.account, f.user, &link)
			cookie := CookieEvidence{SessionID: sid, UserID: f.user, AccountID: f.account, ForgeUser: holder}
			obs := holder
			provider, subject := holder.Provider, holder.Subject
			switch tc.name {
			case "tenant":
				store = restrictedRoleStore(f)
			case "bypass":
				var bypass bool
				grantOK(t, f.pool.QueryRow(t.Context(), "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user").Scan(&bypass))
				if !bypass {
					t.Fatal("need a bypass principal")
				}
			case "missing-setting", "empty-setting", "wrong-setting":
				store = roleSettingFault(f, map[string]string{"missing-setting": "NULL", "empty-setting": "''", "wrong-setting": "gen_random_uuid()"}[tc.name])
			case "pool-failure":
				store = NewStore(grantWriter(f))
				store.q.DBTX().(*pgxpool.Pool).Close()
			case "nil-store":
				store = nil
			case "query-failure":
				store = NewStore(grantWriterWithFault(f, "GetSessionGrantRole"))
			case "commit-failure":
				cfg := f.pool.Config()
				cfg.ConnConfig.Tracer = cancelRoleCommit{}
				pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
				grantOK(t, err)
				t.Cleanup(pool.Close)
				store = NewStore(accountdb.New(pool))
			case "other-user":
				cookie.UserID = uuid.New()
			case "other-account":
				cookie.AccountID = f.other
			case "wrong-ref":
				subject = "github:bob"
			case "wrong-provider":
				provider, subject = "gitlab", "gitlab:alice"
			case "at-update", "just-before":
				f.exec(`UPDATE sessions SET issued_at=m.updated_at - CASE WHEN $2 THEN interval '1 microsecond' ELSE interval '0' END
					FROM account_members m WHERE sessions.id=$1 AND m.id=sessions.admitted_grant_id`, sid, tc.name == "just-before")
			case "missing-grant":
				f.exec("DELETE FROM account_members WHERE id=$1", grant)
			case "no-link":
				f.exec("UPDATE sessions SET admitted_grant_id=NULL WHERE id=$1", sid)
			case "expired":
				f.exec("UPDATE sessions SET sliding_expires_at=now() WHERE id=$1", sid)
			case "absolute-expiry":
				f.exec("UPDATE sessions SET absolute_expires_at=now() WHERE id=$1", sid)
			case "revoked-session":
				f.exec("UPDATE sessions SET revoked_at=now() WHERE id=$1", sid)
			case "stale":
				f.exec("UPDATE sessions SET issued_at=issued_at-interval '1 day' WHERE id=$1", sid)
			case "policy-off":
				f.exec("UPDATE accounts SET auto_join_role=NULL WHERE id=$1", f.account)
			case "policy-changed":
				f.exec("UPDATE accounts SET auto_join_role='member' WHERE id=$1", f.account)
			case "wrong-grain":
				f.exec("UPDATE accounts SET granularity='group' WHERE id=$1", f.account)
			case "empty-key":
				f.exec("UPDATE accounts SET account_key='' WHERE id=$1", f.account)
			case "wrong-key":
				f.exec("UPDATE accounts SET granularity='user' WHERE id=$1", f.account)
			case "wrong-id":
				obs.UserID++
			case "wrong-host":
				obs.Host = "forge.example:9443"
			case "wrong-subject":
				obs.Subject = "github:other"
			case "missing-proof", "unbound", "unbound-retired":
				cookie.ForgeUser = identity.ForgeUser{}
			case "other-cookie":
				cookie.ForgeUser.UserID++
			}
			if tc.name != "missing-observation" && tc.name != "unbound" && tc.name != "unbound-retired" {
				f.observe(sid, obs.Subject, obs.Host, obs.UserID)
			}
			ctx := t.Context()
			if tc.name != "missing-context" {
				ctx = WithCookieEvidence(ctx, func(context.Context) CookieEvidence { return cookie })
			}
			got, err := store.MemberRole(ctx, cookie.AccountID.String(), provider, subject)
			if got != tc.want || (tc.fault == "" && err != nil) || (tc.fault != "" && (err == nil || !strings.Contains(err.Error(), tc.fault))) {
				t.Fatalf("MemberRole = %q, %v, want %q, fault %q", got, err, tc.want, tc.fault)
			}
		})
	}
}

// A broken pool makes even an attempted lookup observable.
func testInvalidRoleContext(t *testing.T) {
	store := NewStore(nil)
	id := uuid.New()
	good := CookieEvidence{AccountID: id, UserID: uuid.New(), SessionID: uuid.New()}
	for _, tc := range []struct {
		name                    string
		cookie                  CookieEvidence
		acct, provider, subject string
	}{
		{"account", good, uuid.NewString(), "github", "github:alice"},
		{"invalid", good, "bad", "github", "github:alice"},
		{"zero", CookieEvidence{SessionID: good.SessionID, UserID: good.UserID}, uuid.Nil.String(), "github", "github:alice"},
		{"user", CookieEvidence{SessionID: good.SessionID, AccountID: id}, id.String(), "github", "github:alice"},
		{"session", CookieEvidence{UserID: good.UserID, AccountID: id}, id.String(), "github", "github:alice"},
		{"provider", good, id.String(), "", ":alice"},
		{"unqualified", good, id.String(), "github", "alice"},
		{"empty", good, id.String(), "github", "github:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithCookieEvidence(t.Context(), func(context.Context) CookieEvidence { return tc.cookie })
			if got, err := store.MemberRole(ctx, tc.acct, tc.provider, tc.subject); got != "" || err != nil {
				t.Fatalf("invalid evidence reached reader: %q, %v", got, err)
			}
		})
	}
}

// The query checks the configured role. These are the policy facts that
// remain locally checkable without the OAuth token or a live membership call.
func TestMemberRolePolicy(t *testing.T) {
	for _, tc := range []struct {
		name, grain, provider, login string
		bound, want                  bool
	}{
		{"self", "user", "github", "acme", true, true},
		{"other-self", "user", "github", "alice", true, false},
		{"enterprise", "enterprise", "github", "a_b_acme", false, true},
		{"wrong-code", "enterprise", "github", "a_else", false, false},
		{"no-user", "enterprise", "github", "_acme", false, false},
		{"bound-enterprise", "enterprise", "github", "a_acme", true, false},
		{"other-provider", "enterprise", "gitlab", "a_acme", false, false},
		{"org", "organization", "github", "a", true, true},
		{"gitlab-org", "organization", "gitlab", "a", true, false},
		{"group", "group", "gitlab", "a", true, true},
		{"github-group", "group", "github", "a", true, false},
		{"unknown", "unknown", "github", "a", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := accountdb.GetSessionGrantRoleRow{Origin: "auto_join", Granularity: tc.grain, AccountKey: "acme"}
			if tc.bound {
				row.ForgeHost = new("forge.example")
			}
			if got := rolePolicyMatches(row, tc.provider, tc.login); got != tc.want {
				t.Errorf("local policy = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMemberRoleGitLab(t *testing.T) {
	f := newGrantQueryFixture(t)
	f.exec("UPDATE accounts SET provider='gitlab',granularity='group' WHERE id=$1", f.account)
	f.exec("UPDATE users SET provider='gitlab' WHERE id=$1", f.user)
	id := uuid.New()
	f.exec(`INSERT INTO account_members(id,account_id,provider,member_ref,role,origin,forge_host,forge_user_id)
		VALUES($1,$2,'gitlab','alice','admin','auto_join','gitlab.example',42)`, id, f.account)
	session := f.session(f.account, f.user, &id)
	obs := identity.ForgeUser{Provider: "gitlab", Subject: "gitlab:alice", Host: "gitlab.example", UserID: 42}
	f.observe(session, obs.Subject, obs.Host, obs.UserID)
	ctx := WithCookieEvidence(t.Context(), func(context.Context) CookieEvidence {
		return CookieEvidence{AccountID: f.account, UserID: f.user, SessionID: session, ForgeUser: obs}
	})
	got, err := NewStore(accountdb.New(f.pool)).MemberRole(ctx, f.account.String(), obs.Provider, obs.Subject)
	if err != nil || got != RoleAdmin {
		t.Fatalf("GitLab role = %q, %v", got, err)
	}
}
