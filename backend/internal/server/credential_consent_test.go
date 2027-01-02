package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

func (f credentialHTTP) code(t *testing.T) string {
	t.Helper()
	w := f.consent(t, f.login(t, "a"), "approve")
	if w.Code != http.StatusFound {
		t.Fatalf("consent: %d %s", w.Code, w.Body)
	}
	return redirectQuery(t, w).Get("code")
}

// change runs the operator's member command on alice's current entry.
func (f credentialHTTP) change(t *testing.T, edit func(*account.MemberChange)) {
	t.Helper()
	c := account.MemberChange{
		MemberSelection: account.MemberSelection{Provider: "github", AccountKey: "demo", MemberRef: "alice"},
		Authority:       f.host,
	}
	if err := f.reader.QueryRow(t.Context(), `SELECT id, grant_revision FROM account_members WHERE member_ref='alice'`).
		Scan(&c.GrantID, &c.Revision); err != nil {
		t.Fatal(err)
	}
	edit(&c)
	if _, err := account.ChangeMember(t.Context(), accountdb.New(f.pool), c); err != nil {
		t.Fatal(err)
	}
}

func (f credentialHTTP) proof(login string, number int64) identity.ForgeUser {
	return identity.ForgeUser{Provider: "github", Subject: "github:" + login, Host: f.host, UserID: number}
}

// A code carries the entry and the revision that approved it.
func TestConsentRevision_Recorded(t *testing.T) {
	f := newCredentialHTTP(t)
	f.exec(t, `UPDATE account_members SET grant_revision=7 WHERE member_ref='alice'`)
	c := f.code(t)
	var match bool
	if err := f.reader.QueryRow(t.Context(), `SELECT c.grant_id = m.id AND c.grant_revision = 7
		FROM oauth_authorization_codes c, account_members m WHERE m.member_ref='alice'`).Scan(&match); err != nil || !match {
		t.Fatalf("the code doesn't name its entry: %v", err)
	}
	decodeToken(t, f.token(t, codeExchangeForm(c)))
}

// Every change ends the connection, also one that leaves an active admin.
func TestConsentRevision_EachChange(t *testing.T) {
	enroll := func(f credentialHTTP) func(*account.MemberChange) {
		return func(c *account.MemberChange) {
			c.Action, c.Proof = account.MemberEnroll, f.proof("alice", 71)
		}
	}
	for name, change := range map[string]func(*testing.T, credentialHTTP){
		"bound": func(t *testing.T, f credentialHTTP) { f.change(t, enroll(f)) },
		"bound to another person": func(t *testing.T, f credentialHTTP) {
			f.change(t, func(c *account.MemberChange) { c.Action, c.Proof = account.MemberEnroll, f.proof("alice", 93) })
		},
		"revoked": func(t *testing.T, f credentialHTTP) {
			f.change(t, func(c *account.MemberChange) { c.Action, c.AcknowledgeLoginOnly = account.MemberRevoke, true })
		},
		"revoked and renewed": func(t *testing.T, f credentialHTTP) {
			f.change(t, enroll(f))
			f.change(t, func(c *account.MemberChange) { c.Action = account.MemberRevoke })
			f.change(t, func(c *account.MemberChange) { c.Action, c.Proof = account.MemberRenew, f.proof("alice", 71) })
		},
		// The older writer takes no workspace lock.
		"same role written again": func(t *testing.T, f credentialHTTP) {
			role := account.RoleAdmin
			if _, err := accountdb.New(f.pool).UpsertAccountMember(t.Context(), accountdb.UpsertAccountMemberParams{
				ID: f.account, AccountID: f.account, Provider: "github", MemberRef: "alice", Role: &role,
			}); err != nil {
				t.Fatal(err)
			}
		},
		"removed and invited again": func(t *testing.T, f credentialHTTP) {
			f.exec(t, `WITH old AS (DELETE FROM account_members WHERE member_ref='alice' RETURNING *)
				INSERT INTO account_members (id,account_id,provider,member_ref,role,origin)
				SELECT gen_random_uuid(),account_id,provider,member_ref,role,origin FROM old`)
		},
		"approval from before the migration": func(t *testing.T, f credentialHTTP) {
			f.exec(t, `UPDATE oauth_authorization_codes SET grant_id=NULL, grant_revision=NULL`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCredentialHTTP(t)
			grant, c := decodeToken(t, f.token(t, codeExchangeForm(f.code(t)))), f.code(t)
			before := f.credentials(t)
			change(t, f)
			// The text is the same for every refusal and says what to do.
			for _, form := range []url.Values{codeExchangeForm(c), refreshForm(grant.RefreshToken)} {
				w := f.token(t, form)
				refused(t, w, http.StatusBadRequest, "invalid_grant")
				if !strings.Contains(w.Body.String(), "connect the client again") {
					t.Errorf("the refusal doesn't say what to do: %s", w.Body)
				}
			}
			if n := f.credentials(t); n != before {
				t.Errorf("credentials went from %d to %d", before, n)
			}
			if codes, refresh := f.consumed(t, "oauth_authorization_codes"), f.consumed(t, "oauth_refresh_tokens"); codes != 1 || refresh != 0 {
				t.Errorf("the refusals consumed something: %d codes, %d refresh tokens", codes, refresh)
			}
		})
	}
	// The workspace's automatic role is not part of the entry.
	t.Run("automatic role lowered", func(t *testing.T) {
		f := newCredentialHTTP(t)
		f.exec(t, `UPDATE accounts SET auto_join_role='admin', granularity='organization'`)
		f.exec(t, `UPDATE account_members SET origin='auto_join' WHERE member_ref='alice'`)
		f.exec(t, `INSERT INTO oauth_authorization_codes (id,code_hash,client_id,redirect_uri,code_challenge,code_challenge_method,
				scopes,subject,provider,account_id,expires_at,grant_id,grant_revision)
				SELECT gen_random_uuid(),'unused','client-x','https://app.example/cb','x','S256','{}','github:alice','github',account_id,
				now()+interval '1 minute',id,grant_revision FROM account_members WHERE member_ref='alice'`)
		check := func() (ok bool) {
			if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
				var g account.GrantRevision
				if err := tx.QueryRow(t.Context(), `SELECT grant_id,grant_revision FROM oauth_authorization_codes`).Scan(&g.ID, &g.Revision); err != nil {
					return err
				}
				var err error
				ok, err = f.srv.cfg.AccountRoles.StillAdmin(t.Context(), tx, f.account.String(), "github", "github:alice", g)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return ok
		}
		if !check() {
			t.Fatal("refused before the change")
		}
		f.exec(t, `UPDATE accounts SET auto_join_role='member'`)
		if check() {
			t.Error("accepted after the workspace's automatic role was lowered")
		}
	})
}

// whileChanging sends a request while an uncommitted change holds the
// workspace, waits until the request stands behind it, and commits.
func (f credentialHTTP) whileChanging(t *testing.T, change string, send func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	for _, sql := range []string{`SELECT FROM accounts FOR NO KEY UPDATE`, change} {
		if _, err := tx.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- send() }()
	awaitBlockedBy(t, f.pool, int32(tx.Conn().PgConn().PID()))
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// The change is uncommitted while the request arrives. The early role check
// still sees the old entry, and the writing transaction sees the new one.
func TestConsentRevision_ChangeInBetween(t *testing.T) {
	const bind = `UPDATE account_members SET forge_host='forge.example', forge_user_id=93,
		grant_revision=grant_revision+1, updated_at=now() WHERE member_ref='alice'`
	t.Run("consent", func(t *testing.T) {
		f := newCredentialHTTP(t)
		admin := f.login(t, "a")
		w := f.whileChanging(t, bind, func() *httptest.ResponseRecorder { return f.consent(t, admin, "approve") })
		refused(t, w, http.StatusForbidden, "insufficient_role")
		if n := f.credentials(t); n != 0 {
			t.Errorf("%d codes for an entry that changed", n)
		}
	})
	t.Run("token endpoint", func(t *testing.T) {
		f := newCredentialHTTP(t)
		grant, c := decodeToken(t, f.token(t, codeExchangeForm(f.code(t)))), f.code(t)
		before := f.credentials(t)
		for name, form := range map[string]url.Values{"exchange": codeExchangeForm(c), "refresh": refreshForm(grant.RefreshToken)} {
			f.exec(t, `UPDATE account_members SET forge_host=NULL, forge_user_id=NULL, grant_revision=1 WHERE member_ref='alice'`)
			w := f.whileChanging(t, bind, func() *httptest.ResponseRecorder { return f.token(t, form) })
			if w.Code != http.StatusBadRequest {
				t.Errorf("%s: %d %s", name, w.Code, w.Body)
			}
		}
		if n := f.credentials(t); n != before {
			t.Errorf("credentials went from %d to %d", before, n)
		}
		if codes, refresh := f.consumed(t, "oauth_authorization_codes"), f.consumed(t, "oauth_refresh_tokens"); codes != 1 || refresh != 0 {
			t.Errorf("the refusals consumed something: %d codes, %d refresh tokens", codes, refresh)
		}
	})
}

// The entry itself can't be read: nobody gets a credential, nothing is
// consumed, and the same requests work afterwards.
func TestConsentRevision_Unreadable(t *testing.T) {
	f := newCredentialHTTP(t)
	admin := f.login(t, "a")
	grant, c := decodeToken(t, f.token(t, codeExchangeForm(f.code(t)))), f.code(t)
	before := f.credentials(t)
	f.exec(t, `ALTER TABLE account_members RENAME TO unreadable`)
	refused(t, f.consent(t, admin, "approve"), http.StatusServiceUnavailable, "service_unavailable")
	refused(t, f.token(t, codeExchangeForm(c)), http.StatusServiceUnavailable, "temporarily_unavailable")
	refused(t, f.token(t, refreshForm(grant.RefreshToken)), http.StatusServiceUnavailable, "temporarily_unavailable")
	f.exec(t, `ALTER TABLE unreadable RENAME TO account_members`)
	if n := f.credentials(t); n != before {
		t.Errorf("credentials went from %d to %d", before, n)
	}
	decodeToken(t, f.token(t, codeExchangeForm(c)))
	decodeToken(t, f.token(t, refreshForm(grant.RefreshToken)))
	if w := f.consent(t, admin, "approve"); redirectQuery(t, w).Get("code") == "" {
		t.Errorf("consent afterwards: %d %s", w.Code, w.Body)
	}
}
