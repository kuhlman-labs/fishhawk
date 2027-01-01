package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func newRepoWithPool(t *testing.T) (auth.Repository, *pgxpool.Pool) {
	t.Helper()
	url := pgtest.NewURL(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return auth.NewPostgresRepository(pool), pool
}

func newRepo(t *testing.T) auth.Repository {
	t.Helper()
	r, _ := newRepoWithPool(t)
	return r
}

// seedAccount inserts an accounts row and returns its id, for tests
// asserting the session->account binding.
func seedAccount(t *testing.T, pool *pgxpool.Pool, provider, key string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key) VALUES ($1, $2, $3)`,
		id, provider, key,
	); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return id
}

func ptrStr(s string) *string { return &s }

var sampleProfile = auth.GitHubProfile{
	ID:    42,
	Login: "octocat",
	Name:  "The Octo Cat",
	Email: ptrStr("octo@example.com"),
}

func TestPostgres_SignIn_CreatesUserAndSession(t *testing.T) {
	r := newRepo(t)
	user, sess, err := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if user.GitHubLogin != "octocat" || user.GitHubUserID != 42 {
		t.Errorf("user = %+v", user)
	}
	if sess.PlainText == "" {
		t.Error("session PlainText empty")
	}
	if !strings.HasPrefix(sess.PlainText, auth.SessionTokenPrefix) {
		t.Errorf("plaintext missing prefix: %q", sess.PlainText)
	}
	if sess.AbsoluteExpiresAt.Before(time.Now().Add(6 * 24 * time.Hour)) {
		t.Errorf("AbsoluteExpiresAt too soon: %v", sess.AbsoluteExpiresAt)
	}
}

func TestPostgres_SignIn_UpsertsOnSecondSignIn(t *testing.T) {
	r := newRepo(t)
	first, _, err := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}

	// Second sign-in: same GitHub id, renamed login.
	renamed := sampleProfile
	renamed.Login = "octocat-renamed"
	second, _, err := r.SignIn(context.Background(), "github", renamed, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID {
		t.Errorf("user ID changed across sign-ins: %s vs %s", first.ID, second.ID)
	}
	if second.GitHubLogin != "octocat-renamed" {
		t.Errorf("login not updated: %q", second.GitHubLogin)
	}
}

func TestPostgres_Authenticate_HappyPath(t *testing.T) {
	r := newRepo(t)
	_, sess, _ := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)

	user, gotSess, err := r.Authenticate(context.Background(), sess.PlainText)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if user.GitHubLogin != "octocat" {
		t.Errorf("user = %+v", user)
	}
	if gotSess.ID != sess.ID {
		t.Errorf("session id mismatch")
	}
	if gotSess.PlainText != "" {
		t.Errorf("PlainText leaked from Authenticate: %q", gotSess.PlainText)
	}
}

func TestPostgres_Authenticate_RevokedSessionRejected(t *testing.T) {
	r := newRepo(t)
	_, sess, _ := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)
	sid, _ := uuid.Parse(sess.ID)
	if err := r.Revoke(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
	_, _, err := r.Authenticate(context.Background(), sess.PlainText)
	if !errors.Is(err, auth.ErrSessionNotFound) {
		t.Errorf("err = %v, want ErrSessionNotFound", err)
	}
}

func TestPostgres_Authenticate_Malformed(t *testing.T) {
	r := newRepo(t)
	_, _, err := r.Authenticate(context.Background(), "not-a-token")
	if !errors.Is(err, auth.ErrMalformedToken) {
		t.Errorf("err = %v, want ErrMalformedToken", err)
	}
}

func TestPostgres_Authenticate_NotFound(t *testing.T) {
	r := newRepo(t)
	_, _, err := r.Authenticate(context.Background(),
		auth.SessionTokenPrefix+"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if !errors.Is(err, auth.ErrSessionNotFound) {
		t.Errorf("err = %v, want ErrSessionNotFound", err)
	}
}

func TestPostgres_GetUser_HappyPath(t *testing.T) {
	r := newRepo(t)
	user, _, _ := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)
	uid, _ := uuid.Parse(user.ID)
	got, err := r.GetUser(context.Background(), uid)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if got.GitHubLogin != "octocat" {
		t.Errorf("login = %q", got.GitHubLogin)
	}
}

func TestPostgres_Revoke_Idempotent(t *testing.T) {
	r := newRepo(t)
	_, sess, _ := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)
	sid, _ := uuid.Parse(sess.ID)
	if err := r.Revoke(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
	if err := r.Revoke(context.Background(), sid); err != nil {
		t.Errorf("second Revoke errored: %v", err)
	}
}

func TestPostgres_EvictExpired(t *testing.T) {
	r := newRepo(t)
	_, _, _ = r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)

	// Cutoff well past the absolute TTL (7 days); should evict
	// the row regardless of when SignIn ran.
	n, err := r.EvictExpired(context.Background(), time.Now().Add(30*24*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("EvictExpired returned %d, want 1", n)
	}
}

func TestPostgres_EvictExpired_RespectsCutoff(t *testing.T) {
	r := newRepo(t)
	_, _, _ = r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)

	// Cutoff before the session's absolute_expires_at (~7d from
	// now). Nothing should be evicted.
	n, err := r.EvictExpired(context.Background(), time.Now().Add(-time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("EvictExpired returned %d, want 0", n)
	}
}

// TestPostgres_SignIn_BindsAccountID pins the E44.3 session->account
// binding: SignIn persists sessions.account_id and both the returned
// and the re-authenticated Session carry it.
func TestPostgres_SignIn_BindsAccountID(t *testing.T) {
	r, pool := newRepoWithPool(t)
	accountID := seedAccount(t, pool, "github", "acme-corp")

	_, sess, err := r.SignIn(context.Background(), "github", sampleProfile, accountID)
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if sess.AccountID != accountID.String() {
		t.Errorf("returned Session.AccountID = %q, want %s", sess.AccountID, accountID)
	}

	var persisted *uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT account_id FROM sessions WHERE id = $1`, uuid.MustParse(sess.ID),
	).Scan(&persisted); err != nil {
		t.Fatalf("read sessions.account_id: %v", err)
	}
	if persisted == nil || *persisted != accountID {
		t.Errorf("sessions.account_id = %v, want %s", persisted, accountID)
	}

	_, got, err := r.Authenticate(context.Background(), sess.PlainText)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got.AccountID != accountID.String() {
		t.Errorf("Authenticate Session.AccountID = %q, want %s", got.AccountID, accountID)
	}
}

// TestPostgres_SignIn_NilAccountIDStaysNull pins the uuid.Nil -> NULL
// mapping: an unbound sign-in leaves account_id NULL and the Session
// carries an empty AccountID (which /v0/auth/me then refuses).
func TestPostgres_SignIn_NilAccountIDStaysNull(t *testing.T) {
	r, pool := newRepoWithPool(t)
	_, sess, err := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if sess.AccountID != "" {
		t.Errorf("Session.AccountID = %q, want empty", sess.AccountID)
	}
	var persisted *uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT account_id FROM sessions WHERE id = $1`, uuid.MustParse(sess.ID),
	).Scan(&persisted); err != nil {
		t.Fatalf("read sessions.account_id: %v", err)
	}
	if persisted != nil {
		t.Errorf("sessions.account_id = %v, want NULL", persisted)
	}
}

func TestPostgres_SignIn_RejectsEmptyProfile(t *testing.T) {
	r := newRepo(t)
	_, _, err := r.SignIn(context.Background(), "github", auth.GitHubProfile{ID: 0, Login: ""}, uuid.Nil)
	if err == nil {
		t.Error("expected error on empty profile")
	}
}

// TestPostgres_SignIn_ProviderRoundTrips pins that the provider passed to
// SignIn is persisted and read back on the User (E44.22 / #2109).
func TestPostgres_SignIn_ProviderRoundTrips(t *testing.T) {
	r := newRepo(t)
	glProfile := auth.GitHubProfile{ID: 7, Login: "octo", Name: "Octo", Email: ptrStr("o@ex.com")}
	user, _, err := r.SignIn(context.Background(), "gitlab", glProfile, uuid.Nil)
	if err != nil {
		t.Fatalf("SignIn(gitlab): %v", err)
	}
	if user.Provider != "gitlab" {
		t.Errorf("User.Provider = %q, want gitlab", user.Provider)
	}
	// A GitHub sign-in defaults the discriminator to github.
	ghUser, _, err := r.SignIn(context.Background(), "github", sampleProfile, uuid.Nil)
	if err != nil {
		t.Fatalf("SignIn(github): %v", err)
	}
	if ghUser.Provider != "github" {
		t.Errorf("User.Provider = %q, want github", ghUser.Provider)
	}

	// Defensive default: an empty provider falls back to github rather than
	// writing an empty discriminator (which the CHECK would reject).
	emptyProv := auth.GitHubProfile{ID: 8, Login: "empty-prov", Name: "E"}
	defUser, _, err := r.SignIn(context.Background(), "", emptyProv, uuid.Nil)
	if err != nil {
		t.Fatalf("SignIn(empty provider): %v", err)
	}
	if defUser.Provider != "github" {
		t.Errorf("empty-provider User.Provider = %q, want github (defaulted)", defUser.Provider)
	}
}

// TestPostgres_SignIn_NoCollisionAcrossProviders is the identity-no-collision
// done-means (E44.22 / #2109): a GitLab profile whose numeric id equals a
// pre-existing GitHub user's id upserts a DISTINCT users row under the new
// UNIQUE (provider, github_user_id) — a GitLab id can never overwrite a GitHub
// user of the same numeric id.
func TestPostgres_SignIn_NoCollisionAcrossProviders(t *testing.T) {
	r := newRepo(t)
	ctx := context.Background()

	ghUser, _, err := r.SignIn(ctx, "github",
		auth.GitHubProfile{ID: 100, Login: "gh-user", Name: "GH", Email: ptrStr("gh@ex.com")}, uuid.Nil)
	if err != nil {
		t.Fatalf("SignIn(github): %v", err)
	}
	glUser, _, err := r.SignIn(ctx, "gitlab",
		auth.GitHubProfile{ID: 100, Login: "gl-user", Name: "GL", Email: ptrStr("gl@ex.com")}, uuid.Nil)
	if err != nil {
		t.Fatalf("SignIn(gitlab) with colliding numeric id: %v", err)
	}
	if ghUser.ID == glUser.ID {
		t.Fatalf("GitLab sign-in reused the GitHub user's row (id %s); the composite UNIQUE must keep them distinct", ghUser.ID)
	}
	if glUser.GitHubLogin != "gl-user" {
		t.Errorf("GitLab user login = %q, want gl-user", glUser.GitHubLogin)
	}
	// The GitHub row is untouched — re-fetch it by its id.
	got, err := r.GetUser(ctx, uuid.MustParse(ghUser.ID))
	if err != nil {
		t.Fatalf("GetUser(github): %v", err)
	}
	if got.GitHubLogin != "gh-user" || got.Provider != "github" {
		t.Errorf("github row after gitlab sign-in = %+v, want login=gh-user provider=github (not overwritten)", got)
	}
}

// Obtain evidence only through the real paired exchange and profile read.
func sessionGitHubProfile(t *testing.T, login string) (auth.GitHubProfile, identity.ForgeUser) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		accessToken := "private-test-token"
		if err := json.NewEncoder(w).Encode(map[string]string{"access_token": accessToken}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"id":9007199254740993,"login":%q}`, login)
	})
	f := httptest.NewTLSServer(mux)
	defer f.Close()
	g := auth.NewGitHubOAuth("id", "secret", "https://app.example/callback", auth.OAuthURLs{
		AuthorizeURL: f.URL + "/authorize", TokenURL: f.URL + "/token", UserURL: f.URL + "/user",
	}, auth.WithOAuthTransport(f.Client().Transport))
	e, err := g.ExchangeForSession(t.Context(), "code")
	if err != nil {
		t.Fatal(err)
	}
	p, err := g.FetchSessionProfile(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	return *p, identity.ForgeUser{Provider: "github", Subject: "github:" + login, Host: f.Listener.Addr().String(), UserID: 9007199254740993}
}

func TestSessionForgeIdentity_Postgres(t *testing.T) {
	profile, verified := sessionGitHubProfile(t, "alice")
	var none identity.ForgeUser
	for _, name := range []string{
		"matching", "authenticate", "touch-session", "legacy-nulls", "raw-profile", "empty-provider",
		"provider-mismatch", "altered-login", "altered-id", "rename", "legacy-after-login",
		"revocation", "sliding-expiry", "absolute-expiry",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.NewPool(t)
			repo := auth.NewPostgresRepository(pool)
			account := seedAccount(t, pool, "github", "acme")
			reader, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Release()
			stored := func(sess *auth.Session, want identity.ForgeUser) {
				t.Helper()
				var subject, host *string
				var id *int64
				if err := reader.QueryRow(ctx, `SELECT forge_subject,forge_host,forge_user_id FROM sessions WHERE id=$1`, sess.ID).Scan(&subject, &host, &id); err != nil {
					t.Fatal(err)
				}
				if want == none {
					if subject != nil || host != nil || id != nil {
						t.Fatal("expected three SQL NULLs, found committed forge evidence")
					}
				} else if subject == nil || host == nil || id == nil || *subject != want.Subject || *host != want.Host || *id != want.UserID {
					t.Fatal("stored observation does not match direct profile")
				}
			}
			check := func(u *auth.User, s *auth.Session, provider string, p auth.GitHubProfile, want identity.ForgeUser) {
				t.Helper()
				if u.Provider != provider || u.GitHubLogin != p.Login || u.GitHubUserID != p.ID || u.ID != s.UserID || s.AccountID != account.String() {
					t.Fatal("wrong authenticated user or account")
				}
				if got := s.VerifiedForgeUser(u); got != want {
					t.Fatalf("observation = %+v, want %+v", got, want)
				}
			}
			p, provider, want := profile, "github", verified
			switch name {
			case "raw-profile", "legacy-after-login":
				p = auth.GitHubProfile{ID: p.ID, Login: p.Login, Name: p.Name}
				want = none
			case "empty-provider":
				provider, want = "", none
			case "provider-mismatch":
				provider, want = "gitlab", none
			case "altered-login":
				p.Login, want = "bob", none
			case "altered-id":
				p.ID++
				want = none
			}
			u, s, err := repo.SignIn(ctx, provider, p, account)
			if err != nil {
				t.Fatal(err)
			}
			stored(s, want)
			if provider == "" {
				provider = "github"
			}
			check(u, s, provider, p, want)
			authenticate := func(current auth.GitHubProfile, proof identity.ForgeUser) {
				t.Helper()
				user, sess, err := repo.Authenticate(ctx, s.PlainText)
				if err != nil {
					t.Fatal(err)
				}
				if sess.ID != s.ID || user.ID != u.ID || sess.PlainText != "" {
					t.Fatal("wrong session or returned plaintext")
				}
				check(user, sess, provider, current, proof)
				stored(s, want)
			}
			switch name {
			case "legacy-nulls":
				if _, err := pool.Exec(ctx, `UPDATE sessions SET forge_subject=NULL, forge_host=NULL, forge_user_id=NULL WHERE id=$1`, s.ID); err != nil {
					t.Fatal(err)
				}
				want = none
			case "authenticate":
				repo = auth.NewPostgresRepository(pool)
			case "touch-session":
				if _, err := pool.Exec(ctx, `UPDATE sessions SET sliding_expires_at=now()+interval '2 hours', last_used_at=now()-interval '1 day' WHERE id=$1`, s.ID); err != nil {
					t.Fatal(err)
				}
			}
			authenticate(p, want)
			switch name {
			case "touch-session":
				var touched bool
				if err := reader.QueryRow(ctx, `SELECT sliding_expires_at=last_used_at+interval '24 hours' AND absolute_expires_at=$2 FROM sessions WHERE id=$1`, s.ID, s.AbsoluteExpiresAt).Scan(&touched); err != nil || !touched {
					t.Fatalf("touch TTLs or absolute limit changed: %v", err)
				}
			case "rename", "legacy-after-login":
				next, proof := profile, verified
				if name == "rename" {
					next, proof = sessionGitHubProfile(t, "bob")
				}
				other, fresh, err := repo.SignIn(ctx, "github", next, account)
				if err != nil {
					t.Fatal(err)
				}
				if other.ID != u.ID || fresh.ID == s.ID {
					t.Fatal("expected a new session for the same user")
				}
				stored(fresh, proof)
				check(other, fresh, "github", next, proof)
				stored(s, want)
				authenticate(next, none)
			case "revocation", "sliding-expiry", "absolute-expiry":
				switch name {
				case "revocation":
					err = repo.Revoke(ctx, uuid.MustParse(s.ID))
				case "sliding-expiry":
					_, err = pool.Exec(ctx, `UPDATE sessions SET sliding_expires_at=now()-interval '1 day' WHERE id=$1`, s.ID)
				case "absolute-expiry":
					_, err = pool.Exec(ctx, `UPDATE sessions SET absolute_expires_at=now()-interval '1 day' WHERE id=$1`, s.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				if user, sess, err := repo.Authenticate(ctx, s.PlainText); !errors.Is(err, auth.ErrSessionNotFound) || user != nil || sess != nil {
					t.Errorf("expected no user or session and ErrSessionNotFound, got %v", err)
				}
				stored(s, want)
			}
		})
	}
}

type admissionTrace struct {
	upserts, reads atomic.Int32
	readZone       *time.Location
	beforeInsert   func(uint32)
}

func (tr *admissionTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch {
	case strings.HasPrefix(data.SQL, "-- name: CreateSession ") && tr.beforeInsert != nil:
		tr.beforeInsert(conn.PgConn().PID())
	case strings.HasPrefix(data.SQL, "-- name: UpsertUser "):
		tr.upserts.Add(1)
	case strings.HasPrefix(data.SQL, "-- name: GetSessionAdmission "):
		tr.reads.Add(1)
		// Make the two decodes use distinct location pointers even when
		// pgx normalizes the text protocol timestamps on this host.
		if tr.readZone != nil {
			conn.TypeMap().RegisterType(&pgtype.Type{Name: "timestamptz", OID: pgtype.TimestamptzOID,
				Codec: &pgtype.TimestamptzCodec{ScanLocation: tr.readZone}})
		}
	}
	return ctx
}

func (*admissionTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type signInFixture struct {
	*grantFixture
	trace    admissionTrace
	repo     auth.Repository
	selected auth.Admission
}

func newSignInFixture(t *testing.T, name string) *signInFixture {
	t.Helper()
	provider, mode := "github", "direct"
	switch name {
	case "automatic":
		provider = "gitlab"
	case "wrong-disposition", "unsupported":
		mode = "unsupported"
	case "uncertain":
		mode = "uncertain"
	}
	f := &signInFixture{grantFixture: newGrantFixture(t, provider, mode)}
	id := f.account(t, f.profile.Login, "user")
	if name == "zero-account" {
		f.exec(t, "UPDATE accounts SET id=$1 WHERE id=$2", uuid.Nil, id)
		id = uuid.Nil
	}
	origin, host, number := "invited", f.forge.host, f.profile.ID
	var listCalls int32
	switch name {
	case "policy-lost", "policy-change", "automatic":
		origin, listCalls = "auto_join", 1
	case "stored-unbound", "reserved", "wrong-disposition", "unsupported", "uncertain", "invalid-profile":
		host, number = "", 0
	}
	if name == "invalid-profile" {
		f.profile.ID = 0
	}
	grant := f.seed(t, id, f.profile.Login, origin, host, number)
	if name == "zero-grant" {
		f.exec(t, "UPDATE account_members SET id=$1 WHERE id=$2", uuid.Nil, grant)
		grant = uuid.Nil
	}
	f.exec(t, "UPDATE account_members SET role='member' WHERE id=$1", grant)
	got := f.resolve(t, listCalls, 0)
	if len(got) != 1 || got[0].AccountID != id || got[0].GrantID != grant {
		t.Fatalf("%s: resolver did not select the seeded grant: %v", name, got)
	}
	f.selected = got[0]

	// Trace only the issuer. All setup and durable checks use other connections.
	cfg := f.pool.Config()
	cfg.ConnConfig.Tracer = &f.trace
	if name == "text-zone" {
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		cfg.ConnConfig.RuntimeParams["timezone"] = "Asia/Kathmandu"
		f.trace.readZone = time.FixedZone("readback", 0)
	}
	writer, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(writer.Close)
	f.repo = auth.NewPostgresRepository(writer)
	return f
}

func (f *signInFixture) prepare(t *testing.T) auth.AdmissionIssuer {
	t.Helper()
	issuer, err := f.repo.(auth.AdmissionRepository).ForAdmission(f.selected)
	if err != nil {
		t.Fatal(err)
	}
	noReceipt(t, issuer)
	return issuer
}

func noReceipt(t *testing.T, issuer auth.AdmissionIssuer) {
	t.Helper()
	if got, ok := issuer.StoredAdmission(); ok || got != (auth.StoredAdmission{}) {
		t.Errorf("unexpected receipt %+v (ok=%v)", got, ok)
	}
}

func (f *signInFixture) checkRollback(t *testing.T, before string) {
	t.Helper()
	var users string
	var sessions int
	err := f.pool.QueryRow(t.Context(), `SELECT coalesce(jsonb_agg(u ORDER BY id)::text, '[]'),
		(SELECT count(*) FROM sessions) FROM users u`).Scan(&users, &sessions)
	if err != nil || users != before || sessions != 0 {
		t.Errorf("rollback: users changed=%v, sessions=%d, err=%v", users != before, sessions, err)
	}
}

func (f *signInFixture) sessionTrigger(t *testing.T, event, body string) {
	t.Helper()
	f.exec(t, `CREATE FUNCTION change_session() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN `+body+` END $$;
		CREATE TRIGGER change_session BEFORE `+event+` ON sessions FOR EACH ROW EXECUTE FUNCTION change_session()`)
}

func TestAdmittedSignIn(t *testing.T) {
	for _, name := range []string{
		"missing-private-snapshot", "tampered-account", "tampered-grant", "zero-account", "zero-grant", "invalid-profile",
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignInFixture(t, name)
			a := f.selected
			switch name {
			case "missing-private-snapshot":
				a = auth.Admission{AccountID: a.AccountID, GrantID: a.GrantID}
			case "tampered-account":
				a.AccountID = uuid.New()
			case "tampered-grant":
				a.GrantID = uuid.New()
			}
			issuer, err := f.repo.(auth.AdmissionRepository).ForAdmission(a)
			if err == nil || issuer != nil || err.Error() != "auth: invalid admission snapshot" {
				t.Errorf("preparation returned issuer=%v, err=%v", issuer != nil, err)
			}
			f.checkRollback(t, "[]")
		})
	}

	for _, name := range []string{"stored-bound", "text-zone", "stored-unbound", "automatic", "unsupported", "uncertain", "unprepared"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newSignInFixture(t, name)
			a := f.selected
			shared := f.repo.(auth.AdmissionIssuer)
			issuer := shared
			if name != "unprepared" {
				issuer = f.prepare(t)
			}
			other := f.prepare(t)
			u, s, err := issuer.SignIn(ctx, f.provider, f.profile, a.AccountID)
			if err != nil || u == nil || s == nil || s.PlainText == "" || u.ID != s.UserID || s.AccountID != a.AccountID.String() {
				t.Fatalf("expected a session for the selected account: %v", err)
			}
			noReceipt(t, shared)
			noReceipt(t, other)
			hash, err := auth.HashPlaintext(s.PlainText)
			if err != nil {
				t.Fatal(err)
			}
			want := auth.StoredAdmission{SessionID: uuid.MustParse(s.ID), UserID: uuid.MustParse(u.ID), AccountID: a.AccountID, GrantID: a.GrantID}
			row, err := f.reader.GetSessionAdmission(ctx, accountdb.GetSessionAdmissionParams{
				ID: want.SessionID, AccountID: a.AccountID, TokenHash: hash,
			})
			if err != nil || !row.TokenMatches || row.UserID != want.UserID || !row.IssuedAt.Time.Equal(s.IssuedAt) {
				t.Fatalf("wrong persisted user, timestamp or token: %v", err)
			}
			proof := identity.ForgeUser{Provider: f.provider, Subject: f.provider + ":" + f.profile.Login, Host: f.forge.host, UserID: f.profile.ID}
			if name == "unsupported" || name == "uncertain" {
				proof = identity.ForgeUser{}
				if row.ForgeSubject != nil || row.ForgeHost != nil || row.ForgeUserID != nil {
					t.Error("sign-in without direct evidence persisted an observation")
				}
			} else if row.ForgeSubject == nil || *row.ForgeSubject != proof.Subject || row.ForgeHost == nil || *row.ForgeHost != proof.Host || row.ForgeUserID == nil || *row.ForgeUserID != proof.UserID {
				t.Error("stored observation differs from the paired profile")
			}
			if s.VerifiedForgeUser(u) != proof {
				t.Error("returned observation differs from the paired profile")
			}
			if name == "unprepared" {
				if row.AdmittedGrantID != nil {
					t.Error("direct fixture acquired a grant link")
				}
				return
			}
			if got, ok := issuer.StoredAdmission(); !ok || got != want || row.AdmittedGrantID == nil || *row.AdmittedGrantID != a.GrantID {
				t.Fatalf("committed link or receipt mismatch: %+v, want %+v", got, want)
			}
			assertConsumed(t, f, issuer)
		})
	}

	for _, name := range []string{
		"wrong-account", "wrong-provider", "wrong-profile", "wrong-login", "wrong-observation", "wrong-disposition",
		"missing-account", "missing-grant", "changed-role", "changed-origin", "changed-revision", "changed-binding", "changed-key",
		"policy-lost", "reserved", "revoked", "user-upsert", "session-insert", "link-error", "link-zero",
		"link-wrong", "read-error", "wrong-token-hash", "wrong-user", "missing-link", "wrong-session",
		"wrong-host", "wrong-subject", "wrong-id", "stale-issue", "changed-issue", "infinite-issue", "changed-infinity", "infinite-grant",
		"commit-error", "new-user-rollback",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newSignInFixture(t, name)
			a := f.selected
			issuer := f.prepare(t)
			id, p, provider := a.AccountID, f.profile, f.provider
			var before string
			if name != "new-user-rollback" {
				f.exec(t, `INSERT INTO users (id,provider,github_user_id,github_login,name)
					VALUES ($1,'github',$2,'previous','prior name')`, uuid.New(), p.ID)
			}
			var writes, reads int32
			const mismatch = "auth: sign-in does not match admission"
			reason := account.ErrGrantConflict.Error()
			switch name {
			case "wrong-account":
				reason = mismatch
				id = f.account(t, "other", "organization")
			case "wrong-provider":
				reason = mismatch
				provider = ""
			case "wrong-profile":
				reason = mismatch
				p.ID++
			case "wrong-login":
				reason = mismatch
				p.Login = "bob"
			case "wrong-observation":
				reason = mismatch
				p = newMembershipForge(t, provider, "direct").profile(t, p.Login)
			case "wrong-disposition":
				reason = mismatch
				p = auth.GitHubProfile{ID: p.ID, Login: p.Login}
			case "missing-account":
				f.exec(t, "DELETE FROM accounts WHERE id=$1", a.AccountID)
			case "missing-grant":
				f.exec(t, "DELETE FROM account_members WHERE id=$1", a.GrantID)
			case "changed-role":
				f.exec(t, "UPDATE account_members SET role='admin' WHERE id=$1", a.GrantID)
			case "changed-origin":
				f.exec(t, "UPDATE account_members SET origin='auto_join' WHERE id=$1", a.GrantID)
			case "changed-revision":
				f.exec(t, "UPDATE account_members SET role='admin',grant_revision=grant_revision+1 WHERE id=$1", a.GrantID)
				f.exec(t, "UPDATE account_members SET role='member',grant_revision=grant_revision+1 WHERE id=$1", a.GrantID)
			case "changed-binding":
				f.exec(t, "UPDATE account_members SET forge_host=NULL,forge_user_id=NULL WHERE id=$1", a.GrantID)
			case "changed-key":
				f.exec(t, "UPDATE accounts SET account_key='other' WHERE id=$1", id)
			case "policy-lost":
				f.exec(t, "UPDATE accounts SET auto_join_role=NULL WHERE id=$1", id)
			case "reserved":
				f.seed(t, id, "alias", "invited", f.forge.host, p.ID)
			case "revoked":
				f.exec(t, "UPDATE account_members SET revoked_at=now() WHERE id=$1", a.GrantID)
			case "user-upsert":
				f.exec(t, "ALTER TABLE users ADD CONSTRAINT reject_login CHECK (github_login='previous')")
				writes, reason = 1, "auth: upsert user:"
			case "session-insert":
				f.sessionTrigger(t, "INSERT", "RETURN NULL;")
				writes, reason = 1, "auth: create session: no rows"
			case "link-error":
				f.sessionTrigger(t, "UPDATE", "RAISE EXCEPTION 'link failed';")
				writes, reason = 1, "auth: link session grant: ERROR: link failed"
			case "link-zero":
				f.sessionTrigger(t, "UPDATE", "RETURN NULL;")
				writes, reason = 1, "auth: linked 0 sessions, want one"
			case "wrong-session":
				f.sessionTrigger(t, "INSERT", "NEW.id=gen_random_uuid(); RETURN NEW;")
				writes, reason = 1, "auth: linked 0 sessions, want one"
			case "read-error":
				f.sessionTrigger(t, "UPDATE", "NEW.account_id=NULL; RETURN NEW;")
				writes, reads, reason = 1, 1, "auth: read session admission: no rows"
			case "commit-error", "new-user-rollback":
				f.exec(t, `CREATE FUNCTION abort_commit() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN RAISE EXCEPTION 'deferred sign-in failure'; END $$;
					CREATE CONSTRAINT TRIGGER reject_commit AFTER INSERT ON sessions
					DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION abort_commit()`)
				writes, reads, reason = 1, 1, "deferred sign-in failure"
			default:
				f.divertAdmission(t, name)
				writes, reads, reason = 1, 1, "auth: persisted session does not match admission"
			}
			if err := f.pool.QueryRow(ctx, "SELECT coalesce(jsonb_agg(u ORDER BY id)::text, '[]') FROM users u").Scan(&before); err != nil {
				t.Fatal(err)
			}
			u, s, err := issuer.SignIn(ctx, provider, p, id)
			if (name == "missing-grant" || name == "missing-account") && !errors.Is(err, account.ErrGrantConflict) {
				t.Errorf("vanished grant: %v, want ErrGrantConflict", err)
			}
			if err == nil || !strings.Contains(err.Error(), reason) || u != nil || s != nil {
				t.Errorf("sign-in returned user=%v session=%v err=%v, want %q", u != nil, s != nil, err, reason)
			}
			if f.trace.upserts.Load() != writes || f.trace.reads.Load() != reads {
				t.Errorf("upserts=%d reads=%d, want %d/%d", f.trace.upserts.Load(), f.trace.reads.Load(), writes, reads)
			}
			noReceipt(t, issuer)
			f.checkRollback(t, before)
			if name == "wrong-profile" {
				assertConsumed(t, f, issuer)
			}
		})
	}
}

func assertConsumed(t *testing.T, f *signInFixture, issuer auth.AdmissionIssuer) {
	t.Helper()
	attempts := f.trace.upserts.Load()
	u, s, err := issuer.SignIn(t.Context(), f.provider, f.profile, f.selected.AccountID)
	if err == nil || err.Error() != "auth: admission issuer already used" || u != nil || s != nil || attempts != f.trace.upserts.Load() {
		t.Errorf("reused issuer returned user=%v session=%v err=%v", u != nil, s != nil, err)
	}
}

// Change just one field with a successful command tag. The hash and initial
// issue time are changed on INSERT so trusting RETURNING would mask the fault.
func (f *signInFixture) divertAdmission(t *testing.T, name string) {
	t.Helper()
	event := "UPDATE"
	var change string
	switch name {
	case "link-wrong":
		other := f.seed(t, f.selected.AccountID, "bob", "invited", "", 0)
		change = fmt.Sprintf("admitted_grant_id='%s'", other)
	case "missing-link":
		change = "admitted_grant_id=NULL"
	case "wrong-token-hash":
		event, change = "INSERT", "token_hash=repeat('0',64)"
	case "wrong-user":
		other := uuid.New()
		f.exec(t, "INSERT INTO users(id,provider,github_user_id,github_login,name) VALUES ($1,'github',999,'bob','bob')", other)
		change = fmt.Sprintf("user_id='%s'", other)
	case "wrong-host":
		change = "forge_host='another.example'"
	case "wrong-subject":
		change = "forge_subject='github:bob'"
	case "wrong-id":
		change = "forge_user_id=999"
	case "stale-issue":
		event, change = "INSERT", "issued_at=now()-interval '1 day'"
	case "changed-issue":
		change = "issued_at=now()+interval '1 hour'"
	case "changed-infinity":
		// Both values decode to the zero Go time. Only the modifier differs.
		f.exec(t, "ALTER TABLE account_members DISABLE TRIGGER account_members_set_updated_at")
		f.exec(t, "UPDATE account_members SET updated_at='0001-01-01 00:00:00+00' WHERE id=$1", f.selected.GrantID)
		f.sessionTrigger(t, "INSERT OR UPDATE", `IF TG_OP='INSERT' THEN NEW.issued_at='infinity'; ELSE NEW.issued_at='0001-01-01 00:00:00+00'; END IF; RETURN NEW;`)
		return
	case "infinite-issue":
		event, change = "INSERT", "issued_at='infinity'"
	case "infinite-grant":
		f.exec(t, "ALTER TABLE account_members DISABLE TRIGGER account_members_set_updated_at")
		f.exec(t, "UPDATE account_members SET updated_at='infinity' WHERE id=$1", f.selected.GrantID)
		return
	default:
		t.Fatalf("unknown diversion %s", name)
	}
	f.sessionTrigger(t, event, "NEW."+change+"; RETURN NEW;")
}

func TestChangeMemberBehindIssuance(t *testing.T) {
	for _, action := range []account.MemberAction{account.MemberInvite, account.MemberRevoke} {
		t.Run(string(action), func(t *testing.T) {
			f := newSignInFixture(t, "bound")
			// Make issuance later than the waiting writer's transaction time.
			f.sessionTrigger(t, "INSERT", "NEW.issued_at=clock_timestamp(); RETURN NEW;")
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
			defer cancel()
			ready, release := make(chan uint32, 1), make(chan struct{})
			f.trace.beforeInsert = func(pid uint32) {
				ready <- pid
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			issuer := f.prepare(t)
			issued := make(chan error, 1)
			go func() {
				_, _, err := issuer.SignIn(ctx, f.provider, f.profile, f.selected.AccountID)
				issued <- err
			}()
			var pid uint32
			select {
			case pid = <-ready:
			case err := <-issued:
				t.Fatalf("issuance did not pause: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			r := account.MemberChange{Action: action, MemberSelection: account.MemberSelection{
				Provider: f.provider, AccountKey: f.profile.Login, MemberRef: f.profile.Login, GrantID: f.selected.GrantID, Revision: 1}}
			if action == account.MemberInvite {
				r.Role, r.Authority = "admin", f.forge.host
				r.Proof = identity.ForgeUser{Provider: f.provider, Subject: "github:" + f.profile.Login, Host: f.forge.host, UserID: f.profile.ID}
			}
			var result account.MemberResult
			changed := make(chan error, 1)
			go func() {
				var err error
				result, err = account.ChangeMember(ctx, accountdb.New(f.pool), r)
				changed <- err
			}()
			for {
				select {
				case err := <-changed:
					t.Fatalf("change passed in-flight sign-in: %v", err)
				default:
				}
				var waiting bool
				if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
					WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))
					AND query LIKE '%LockGrantAccount%')`, int32(pid)).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			close(release)
			if err := <-issued; err != nil {
				t.Fatal(err)
			}
			if err := <-changed; err != nil {
				t.Fatal(err)
			}
			receipt, ok := issuer.StoredAdmission()
			var later, ended bool
			err := f.pool.QueryRow(ctx, `SELECT m.updated_at>s.issued_at,s.revoked_at IS NOT NULL
				FROM sessions s JOIN account_members m ON m.id=s.admitted_grant_id WHERE s.id=$1 AND m.id=$2`,
				receipt.SessionID, r.GrantID).Scan(&later, &ended)
			if !ok || err != nil || result.Grant.GrantRevision != 2 {
				t.Fatalf("receipt=%+v result=%+v err=%v", receipt, result, err)
			}
			if action == account.MemberInvite {
				if !later || ended || *result.Grant.Role != "admin" {
					t.Errorf("promotion did not retry past live session: later=%t ended=%t", later, ended)
				}
			} else if !ended || result.EndedSessions != 1 || !result.Grant.RevokedAt.Valid {
				t.Errorf("removal missed issued session: ended=%t count=%d", ended, result.EndedSessions)
			}
		})
	}
}

func TestAdmissionInterleaving(t *testing.T) {
	for _, name := range []string{"sign-in-first", "revoke-first", "replace-first", "policy-change"} {
		t.Run(name, func(t *testing.T) {
			f := newSignInFixture(t, name)
			a := f.selected
			issuer := f.prepare(t)
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
			defer cancel()
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context())
			if err := postgres.SetTenant(ctx, tx, a.AccountID.String()); err != nil {
				t.Fatal(err)
			}
			// Leave the grant free and allow the session FK's KEY SHARE.
			var blocker int32
			if err := tx.QueryRow(ctx, "SELECT pg_backend_pid() FROM accounts WHERE id=$1 FOR NO KEY UPDATE", a.AccountID).Scan(&blocker); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := issuer.SignIn(ctx, f.provider, f.profile, a.AccountID)
				done <- err
			}()
			for {
				select {
				case err := <-done:
					t.Fatalf("sign-in completed while workspace lock held: %v", err)
				default:
				}
				var waiting bool
				err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
					WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))
					AND query LIKE '%LockGrantAccount%')`, blocker).Scan(&waiting)
				if err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
			}
			noReceipt(t, issuer)
			switch name {
			case "policy-change":
				_, err = tx.Exec(ctx, "UPDATE accounts SET auto_join_role=NULL WHERE id=$1", a.AccountID)
			case "revoke-first", "replace-first":
				err = revokeSelected(ctx, accountdb.New(tx), a, name == "replace-first")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if name != "sign-in-first" {
				if !errors.Is(err, account.ErrGrantConflict) || f.trace.upserts.Load() != 0 {
					t.Errorf("stale selection reached %d upserts, err=%v", f.trace.upserts.Load(), err)
				}
				noReceipt(t, issuer)
				f.checkRollback(t, "[]")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			receipt, ok := issuer.StoredAdmission()
			var live int
			err = f.pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE id=$1 AND user_id=$2 AND account_id=$3
				AND admitted_grant_id=$4 AND revoked_at IS NULL`, receipt.SessionID, receipt.UserID, a.AccountID, a.GrantID).Scan(&live)
			if err != nil || !ok || live != 1 {
				t.Fatalf("after lock release: receipt=%v live=%d err=%v", ok, live, err)
			}
			// A later removal must find precisely the committed session.
			err = account.WithGrantTransaction(ctx, accountdb.New(f.pool), a.AccountID, func(g account.GrantTx) error {
				return revokeSelected(ctx, g.Queries, a, false)
			})
			if err != nil {
				t.Fatal(err)
			}
			var ended bool
			if err := f.pool.QueryRow(ctx, "SELECT revoked_at IS NOT NULL FROM sessions WHERE id=$1", receipt.SessionID).Scan(&ended); err != nil || !ended {
				t.Errorf("session escaped the subsequent sweep: %v", err)
			}
		})
	}
}

// Exercise the statement primitives under the workspace lock, independently
// of the operator command and its selection logic.
func revokeSelected(ctx context.Context, q *accountdb.Queries, a auth.Admission, replace bool) error {
	m, err := q.LockMemberGrant(ctx, accountdb.LockMemberGrantParams{AccountID: a.AccountID, ID: a.GrantID})
	if err != nil {
		return err
	}
	ids, err := q.LockGrantSessions(ctx, accountdb.LockGrantSessionsParams{
		AccountID: m.AccountID, GrantID: m.ID, Provider: m.Provider, MemberRef: *m.MemberRef,
		ForgeHost: m.ForgeHost, ForgeUserID: m.ForgeUserID,
	})
	if err != nil {
		return err
	}
	if _, err := q.RevokeGrantSessions(ctx, accountdb.GrantSessionIDs{AccountID: m.AccountID, IDs: ids}); err != nil {
		return err
	}
	change := accountdb.UpdateMemberGrantParams{Expected: m, MemberRef: m.MemberRef, Role: m.Role, Origin: m.Origin,
		ForgeHost: m.ForgeHost, ForgeUserID: m.ForgeUserID, Revoked: true}
	revoked, err := q.UpdateMemberGrant(ctx, change)
	if err != nil || !replace {
		return err
	}
	change.Expected, change.MemberRef = revoked, nil
	if _, err := q.UpdateMemberGrant(ctx, change); err != nil {
		return err
	}
	_, err = q.InsertInvitedGrant(ctx, accountdb.InsertInvitedGrantParams{
		ID: uuid.New(), AccountID: m.AccountID, Provider: m.Provider, MemberRef: *m.MemberRef,
		Role: "member", ForgeHost: m.ForgeHost, ForgeUserID: new(*m.ForgeUserID + 1),
	})
	return err
}
