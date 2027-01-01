package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// credentialHTTP signs in through the real callback and keeps the real
// sessions, grants, tokens and OAuth store.
type credentialHTTP struct{ *captainHTTP }

func newCredentialHTTP(t *testing.T) credentialHTTP {
	t.Helper()
	f := newCaptainHTTP(t)
	cfg := f.srv.cfg
	cfg.OAuthASIssuer, cfg.OAuthCIMDFetcher = testIssuer, newCIMDFetcher(newCIMD())
	store := oauthstore.NewPostgresRepository(f.pool)
	cfg.OAuthStore = store
	cfg.OperatorDefaultScopes = []string{"read:runs", "write:runs"}
	cfg.CampaignRepo = campaign.NewPostgresRepository(f.pool)
	f.srv = New(cfg)
	if _, err := store.UpsertClient(t.Context(), oauthstore.NewClient{Metadata: oauthas.ClientMetadata{
		ClientID: "client-x", RedirectURIs: []string{"https://app.example/cb"}, TokenEndpointAuthMethod: "none",
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
	}}); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE account_members SET role='admin' WHERE member_ref='alice'`)
	return credentialHTTP{f}
}

func (f *captainHTTP) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (f credentialHTTP) send(t *testing.T, c captainClient, method, path, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	if c.session != "" {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: c.session})
		req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: c.csrf})
		req.Header.Set(CSRFHeaderName, c.csrf)
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w
}

func (f credentialHTTP) createToken(t *testing.T, c captainClient) *httptest.ResponseRecorder {
	return f.send(t, c, "POST", "/v0/tokens", "application/json", `{"scopes":["read:runs"]}`)
}

func (f credentialHTTP) consent(t *testing.T, c captainClient, action string) *httptest.ResponseRecorder {
	return f.send(t, c, "POST", "/v0/oauth/authorize", "application/x-www-form-urlencoded",
		consentForm(map[string]string{"action": action}).Encode())
}

func (f credentialHTTP) token(t *testing.T, form url.Values) *httptest.ResponseRecorder {
	return f.send(t, captainClient{}, "POST", "/v0/oauth/token", "application/x-www-form-urlencoded", form.Encode())
}

func (f credentialHTTP) credentials(t *testing.T) (n int) {
	t.Helper()
	if err := f.reader.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM api_tokens) + (SELECT count(*) FROM oauth_authorization_codes)
		+ (SELECT count(*) FROM oauth_access_tokens) + (SELECT count(*) FROM oauth_refresh_tokens)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func refused(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || !strings.Contains(w.Body.String(), `"`+code+`"`) {
		t.Errorf("got %d %s, want %d %s", w.Code, w.Body, status, code)
	}
}

func TestCredentialRole_BrowserSession(t *testing.T) {
	f := newCredentialHTTP(t)
	admin, member := f.login(t, "a"), f.login(t, "b")

	for name, w := range map[string]*httptest.ResponseRecorder{
		"token":        f.createToken(t, member),
		"consent page": f.send(t, member, "GET", "/v0/oauth/authorize?"+authorizeQuery(nil), "", ""),
		"consent":      f.consent(t, member, "approve"),
	} {
		t.Run("member/"+name, func(t *testing.T) {
			refused(t, w, http.StatusForbidden, "insufficient_role")
			if !strings.Contains(w.Body.String(), "fishhawkd member invite --role admin") {
				t.Error("the refusal doesn't name the operator's way")
			}
		})
	}
	if n := f.credentials(t); n != 0 {
		t.Fatalf("a member created %d credentials", n)
	}
	roles := f.srv.cfg.AccountRoles
	f.srv.cfg.AccountRoles = fakeAccountRoles{err: errors.New("database down")}
	refused(t, f.createToken(t, admin), http.StatusServiceUnavailable, "service_unavailable")
	refused(t, f.send(t, admin, "GET", "/v0/oauth/authorize?"+authorizeQuery(nil), "", ""), http.StatusServiceUnavailable, "service_unavailable")
	refused(t, f.consent(t, admin, "approve"), http.StatusServiceUnavailable, "service_unavailable")
	if n := f.credentials(t); n != 0 {
		t.Fatalf("%d credentials without a readable role", n)
	}
	if w := f.consent(t, admin, "deny"); w.Code != http.StatusFound {
		t.Errorf("deny without a readable role: %d %s", w.Code, w.Body)
	}
	f.srv.cfg.AccountRoles = roles
	// Refusing consent needs no role.
	if w := f.consent(t, member, "deny"); w.Code != http.StatusFound || redirectQuery(t, w).Get("error") != "access_denied" {
		t.Errorf("member denies: %d %s", w.Code, w.Body)
	}

	if w := f.createToken(t, admin); w.Code != http.StatusCreated {
		t.Errorf("admin token: %d %s", w.Code, w.Body)
	}
	if w := f.send(t, admin, "GET", "/v0/oauth/authorize?"+authorizeQuery(nil), "", ""); w.Code != http.StatusOK {
		t.Errorf("admin consent page: %d %s", w.Code, w.Body)
	}
	if w := f.consent(t, admin, "approve"); redirectQuery(t, w).Get("code") == "" {
		t.Errorf("admin consent: %d %s", w.Code, w.Body)
	}

	// The role is read now, not at sign-in.
	before := f.credentials(t)
	f.exec(t, `UPDATE account_members SET role='member' WHERE member_ref='alice'`)
	refused(t, f.createToken(t, admin), http.StatusForbidden, "insufficient_role")
	refused(t, f.consent(t, admin, "approve"), http.StatusForbidden, "insufficient_role")
	// Nor does promotion reach a session from before it.
	f.exec(t, `UPDATE account_members SET role='admin' WHERE member_ref='bob'`)
	refused(t, f.createToken(t, member), http.StatusForbidden, "insufficient_role")
	if n := f.credentials(t); n != before {
		t.Errorf("credentials went from %d to %d", before, n)
	}
	if w := f.createToken(t, f.login(t, "b")); w.Code != http.StatusCreated {
		t.Errorf("promoted member after a new sign-in: %d %s", w.Code, w.Body)
	}
}

// A new installation has no admin. The operator's command creates one
// without a browser, and that person then signs in.
func TestCredentialRole_FreshInstallation(t *testing.T) {
	f := newCredentialHTTP(t)
	f.exec(t, `DELETE FROM account_members`)
	q := accountdb.New(f.pool)
	if _, err := account.ChangeMember(t.Context(), q, account.MemberChange{
		MemberSelection: account.MemberSelection{Provider: "github", AccountKey: "demo", MemberRef: "alice"},
		Action:          account.MemberInvite, Role: account.RoleAdmin, Authority: f.host,
		Proof: identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: f.host, UserID: 71},
	}); err != nil {
		t.Fatal(err)
	}
	if w := f.createToken(t, f.login(t, "a")); w.Code != http.StatusCreated {
		t.Errorf("first admin: %d %s", w.Code, w.Body)
	}
}

func TestCredentialRole_TokenEndpoint(t *testing.T) {
	code := func(t *testing.T, f credentialHTTP) string {
		t.Helper()
		c := redirectQuery(t, f.consent(t, f.login(t, "a"), "approve")).Get("code")
		if c == "" {
			t.Fatal("no code")
		}
		return c
	}
	changes := map[string]string{
		"demoted": `UPDATE account_members SET role='member' WHERE member_ref='alice'`,
		"revoked": `UPDATE account_members SET revoked_at=now() WHERE member_ref='alice'`,
		"bound":   `UPDATE account_members SET forge_host='forge.example', forge_user_id=71 WHERE member_ref='alice'`,
	}
	for name, change := range changes {
		t.Run("exchange/"+name, func(t *testing.T) {
			f := newCredentialHTTP(t)
			c := code(t, f)
			f.exec(t, change)
			refused(t, f.token(t, codeExchangeForm(c)), http.StatusBadRequest, "invalid_grant")
			if n := f.credentials(t); n != 1 {
				t.Errorf("credentials = %d, want only the code", n)
			}
			if n := f.consumed(t, "oauth_authorization_codes"); n != 0 {
				t.Errorf("the refusal consumed %d codes", n)
			}
			// Once it is redeemed, a replay ends its tokens whatever the role.
			f.exec(t, `UPDATE account_members SET role='admin', revoked_at=NULL WHERE member_ref='alice'`)
			f.exec(t, `UPDATE oauth_authorization_codes SET issued_at=now()`)
			decodeToken(t, f.token(t, codeExchangeForm(c)))
			f.exec(t, change)
			f.srv.cfg.AccountRoles = fakeAccountRoles{err: errors.New("database down")}
			refused(t, f.token(t, codeExchangeForm(c)), http.StatusBadRequest, "invalid_grant")
			f.noLiveTokens(t)
		})
		t.Run("refresh/"+name, func(t *testing.T) {
			f := newCredentialHTTP(t)
			first := decodeToken(t, f.token(t, codeExchangeForm(code(t, f))))
			second := decodeToken(t, f.token(t, refreshForm(first.RefreshToken)))
			before := f.credentials(t)
			f.exec(t, change)
			refused(t, f.token(t, refreshForm(second.RefreshToken)), http.StatusBadRequest, "invalid_grant")
			if n := f.credentials(t); n != before {
				t.Errorf("credentials went from %d to %d", before, n)
			}
			if live := f.liveTokens(t); live == 0 {
				t.Error("the refusal ended the connection's tokens")
			}
			if n := f.consumed(t, "oauth_refresh_tokens"); n != 1 {
				t.Errorf("consumed refresh tokens = %d, want only the first", n)
			}
			// A replay after the change still ends the whole lineage.
			refused(t, f.token(t, refreshForm(first.RefreshToken)), http.StatusBadRequest, "invalid_grant")
			f.noLiveTokens(t)
		})
	}
	t.Run("unreadable role consumes nothing", func(t *testing.T) {
		f := newCredentialHTTP(t)
		c, roles := code(t, f), f.srv.cfg.AccountRoles
		for _, broken := range []AccountRoles{fakeAccountRoles{err: errors.New("database down")}, nil} {
			f.srv.cfg.AccountRoles = broken
			refused(t, f.token(t, codeExchangeForm(c)), http.StatusServiceUnavailable, "temporarily_unavailable")
		}
		f.srv.cfg.AccountRoles = roles
		grant := decodeToken(t, f.token(t, codeExchangeForm(c)))
		f.srv.cfg.AccountRoles = fakeAccountRoles{err: errors.New("database down")}
		refused(t, f.token(t, refreshForm(grant.RefreshToken)), http.StatusServiceUnavailable, "temporarily_unavailable")
		f.srv.cfg.AccountRoles = roles
		decodeToken(t, f.token(t, refreshForm(grant.RefreshToken)))
	})
	// The store itself can't be read, so its verify callback never runs.
	t.Run("unreadable store", func(t *testing.T) {
		f := newCredentialHTTP(t)
		c := code(t, f)
		grant := decodeToken(t, f.token(t, codeExchangeForm(code(t, f))))
		for table, form := range map[string]url.Values{
			"oauth_authorization_codes": codeExchangeForm(c), "oauth_refresh_tokens": refreshForm(grant.RefreshToken),
		} {
			f.exec(t, `ALTER TABLE `+table+` RENAME TO unreadable`)
			refused(t, f.token(t, form), http.StatusServiceUnavailable, "temporarily_unavailable")
			f.exec(t, `ALTER TABLE unreadable RENAME TO `+table)
			decodeToken(t, f.token(t, form))
		}
	})
}

func (f credentialHTTP) consumed(t *testing.T, table string) (n int) {
	t.Helper()
	if err := f.reader.QueryRow(t.Context(), `SELECT count(*) FROM `+table+` WHERE consumed_at IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f credentialHTTP) liveTokens(t *testing.T) (n int) {
	t.Helper()
	if err := f.reader.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM oauth_access_tokens WHERE revoked_at IS NULL)
		+ (SELECT count(*) FROM oauth_refresh_tokens WHERE revoked_at IS NULL)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f credentialHTTP) noLiveTokens(t *testing.T) {
	t.Helper()
	if n := f.liveTokens(t); n != 0 {
		t.Errorf("live tokens after a replay = %d", n)
	}
}

func TestCredentialRole_Unresolved(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     Identity
		roles  AccountRoles
		status int
		code   string
	}{
		{"role unreadable", cookieID(authzAcctA), fakeAccountRoles{err: errors.New("database down")}, 503, "service_unavailable"},
		{"no role reader", cookieID(authzAcctA), nil, 503, "service_unavailable"},
		{"no workspace", cookieID(""), fakeAccountRoles{role: account.RoleAdmin}, 403, "account_unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeTokenRepo()
			s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo, AccountRoles: tc.roles, OperatorDefaultScopes: []string{"read:runs"}})
			refused(t, mintAs(t, s, tc.id, []string{"read:runs"}), tc.status, tc.code)
			requireTokenCount(t, repo, tc.id.Subject, 0)
		})
	}
}

// A bearer's token creation doesn't depend on the role reader.
func TestCredentialRole_BearerNeedsNoRole(t *testing.T) {
	repo := newFakeTokenRepo()
	s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo, AccountRoles: fakeAccountRoles{err: errors.New("database down")}})
	id := Identity{Subject: "github:alice", TokenID: uuid.NewString(), Scopes: []string{"read:runs"}}
	if w := mintAs(t, s, id, []string{"read:runs"}); w.Code != http.StatusCreated {
		t.Errorf("bearer: %d %s", w.Code, w.Body)
	}
	refused(t, mintAs(t, s, id, []string{"write:runs"}), http.StatusForbidden, "scope_escalation_refused")
}

// Without a captain a member can't attach a seat. The sitting captain can,
// whatever their role, and so can an admin while the seat is vacant.
func TestCredentialRole_FirstOfficerSeat(t *testing.T) {
	f := newCredentialHTTP(t)
	admin, member := f.login(t, "a"), f.login(t, "b")
	attach := func(c captainClient) *httptest.ResponseRecorder {
		id := uuid.New()
		f.exec(t, `INSERT INTO runs (id,account_id,repo,workflow_id,workflow_sha,trigger_source,state,runner_kind)
			VALUES ($1,$2,'acme/app','feature_change','sha','cli','running','local')`, id, f.account)
		return f.send(t, c, "POST", "/v0/first-officer-seats", "application/json", attachBody(firstofficer.AnchorRun, id))
	}
	refused(t, attach(member), http.StatusForbidden, "insufficient_role")
	if n := f.credentials(t); n != 0 {
		t.Fatalf("a member created %d seat tokens", n)
	}
	if w := attach(admin); w.Code != http.StatusCreated {
		t.Errorf("admin, vacant: %d %s", w.Code, w.Body)
	}
	f.seatCaptain(t, "acme/app", "github:bob")
	if w := attach(member); w.Code != http.StatusCreated {
		t.Errorf("member as captain: %d %s", w.Code, w.Body)
	}
	refused(t, attach(admin), http.StatusForbidden, "first_officer_attach_not_captain")

	roles, captains, before := f.srv.cfg.AccountRoles, f.srv.cfg.CaptainStore, f.credentials(t)
	f.srv.cfg.AccountRoles = fakeAccountRoles{err: errors.New("database down")}
	if w := attach(member); w.Code != http.StatusCreated {
		t.Errorf("captain while roles are unreadable: %d %s", w.Code, w.Body)
	}
	before++
	// Nobody can tell whether this member is the captain.
	closed := pgtest.NewPool(t)
	closed.Close()
	f.srv.cfg.CaptainStore = captain.NewStore(closed)
	refused(t, attach(member), http.StatusServiceUnavailable, "service_unavailable")
	refused(t, attach(admin), http.StatusServiceUnavailable, "service_unavailable")
	f.srv.cfg.AccountRoles = roles
	refused(t, attach(member), http.StatusServiceUnavailable, "service_unavailable")
	if n := f.credentials(t); n != before {
		t.Errorf("credentials went from %d to %d", before, n)
	}
	if w := attach(admin); w.Code != http.StatusCreated {
		t.Errorf("admin while the captain is unreadable: %d %s", w.Code, w.Body)
	}
	f.srv.cfg.CaptainStore = captains
}

type verifiedLogin struct {
	fakeIdentityProvider
	user identity.ForgeUser
}

func (p *verifiedLogin) VerifyDeviceIdentity(context.Context, string) (identity.ForgeUser, error) {
	return p.user, nil
}

func (p *verifiedLogin) PermissionIdentity(context.Context, string, string) (identity.ForgeUser, identity.Permission, error) {
	return p.user, p.perm, nil
}

// The rules for entries are in account.TestLoginMayCreateToken. This covers
// the route, for both kinds of login token.
func TestCredentialRole_DeviceLogin(t *testing.T) {
	pool := pgtest.NewPool(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts (id,provider,account_key) VALUES ('` + authzAcctA + `','github','one'),('` + authzAcctB + `','github','two')`)
	exec(`INSERT INTO account_members (id,account_id,provider,member_ref,role,origin,forge_host,forge_user_id) VALUES
		(gen_random_uuid(),'` + authzAcctA + `','github','alice','admin','invited','github.com',42),
		(gen_random_uuid(),'` + authzAcctB + `','github','alice','admin','invited',NULL,NULL)`)
	idp := &verifiedLogin{fakeIdentityProvider: fakeIdentityProvider{subject: "github:alice", perm: identity.PermissionWrite},
		user: identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: "github.com", UserID: 42}}
	cfg := loginConfig(apitoken.NewPostgresRepository(pool), idp)
	cfg.AccountRoles = account.NewStore(accountdb.New(pool))
	login := func(s *Server, scopes ...string) *httptest.ResponseRecorder {
		body := map[string]any{"access_token": "gho_cli"}
		if scopes != nil {
			body["scopes"] = scopes
		}
		return tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "", body)
	}
	tokens := func() (n int) {
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM api_tokens`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	s := New(cfg)
	// The only admin, with one bound and one unbound entry.
	if w := login(s); w.Code != http.StatusCreated {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
	if w := login(s, apitoken.RatificationScope); w.Code != http.StatusCreated {
		t.Fatalf("admin, ratification: %d %s", w.Code, w.Body)
	}
	// Somebody without an entry, verified or not once nothing is bound.
	idp.subject, idp.user = "github:dave", identity.ForgeUser{Provider: "github", Subject: "github:dave", Host: "github.com", UserID: 9}
	if w := login(s); w.Code != http.StatusCreated {
		t.Errorf("without an entry: %d %s", w.Code, w.Body)
	}
	idp.subject, idp.user = "github:alice", identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: "github.com", UserID: 42}
	before := tokens()
	idp.perm = identity.PermissionRead
	refused(t, login(s), http.StatusForbidden, "insufficient_permission")
	idp.perm = identity.PermissionWrite

	broken := cfg
	broken.AccountRoles = fakeAccountRoles{err: errors.New("database down")}
	refused(t, login(New(broken)), http.StatusServiceUnavailable, "service_unavailable")
	refused(t, login(New(broken), apitoken.RatificationScope), http.StatusServiceUnavailable, "service_unavailable")
	broken.AccountRoles = nil
	refused(t, login(New(broken)), http.StatusServiceUnavailable, "service_unavailable")

	exec(`UPDATE account_members SET role='member' WHERE account_id='` + authzAcctB + `'`)
	for command, scopes := range map[string][]string{"fishhawkd token issue": nil, "fishhawkd member list": {apitoken.RatificationScope}} {
		w := login(s, scopes...)
		refused(t, w, http.StatusForbidden, "insufficient_role")
		if !strings.Contains(w.Body.String(), command) {
			t.Errorf("the refusal doesn't name %s: %s", command, w.Body)
		}
	}
	if n := tokens(); n != before {
		t.Errorf("tokens went from %d to %d", before, n)
	}
}

func (f *captainHTTP) seatCaptain(t *testing.T, repo, subject string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"repo": repo, "subject": subject, "identity_verified": true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.cfg.AuditRepo.AppendGlobalChained(t.Context(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: captain.CategoryAssigned, AccountID: &f.account, Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
}
