package apitoken

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

func TestGeneratePlaintext_StartsWithPrefix(t *testing.T) {
	pt, err := generatePlaintext()
	if err != nil {
		t.Fatalf("generatePlaintext: %v", err)
	}
	if !strings.HasPrefix(pt, TokenPrefix) {
		t.Errorf("plaintext = %q, want prefix %q", pt, TokenPrefix)
	}
	// Total length should be roughly prefix + base64(32) = 4 + 43.
	if len(pt) < 40 || len(pt) > 60 {
		t.Errorf("plaintext len = %d, want ~47", len(pt))
	}
}

func TestGeneratePlaintext_DistinctValues(t *testing.T) {
	a, _ := generatePlaintext()
	b, _ := generatePlaintext()
	if a == b {
		t.Errorf("two consecutive Generate calls returned identical token: %q", a)
	}
}

func TestHashPlaintext_HappyPath(t *testing.T) {
	pt, _ := generatePlaintext()
	h, err := HashPlaintext(pt)
	if err != nil {
		t.Fatalf("HashPlaintext: %v", err)
	}
	if len(h) != 64 {
		t.Errorf("hash len = %d, want 64 hex chars (sha256)", len(h))
	}
	// Determinism: same input → same hash.
	h2, _ := HashPlaintext(pt)
	if h != h2 {
		t.Errorf("HashPlaintext non-deterministic")
	}
	// Different input → different hash.
	pt2, _ := generatePlaintext()
	h3, _ := HashPlaintext(pt2)
	if h == h3 {
		t.Errorf("two distinct plaintexts produced same hash")
	}
}

func TestHashPlaintext_Malformed(t *testing.T) {
	cases := []string{
		"",
		"not-a-fishhawk-token",
		"github_pat_xxx", // wrong product prefix
		"fhk_",           // prefix but no entropy
		"fhk_12345678",   // exactly eight secret bytes
		"fhk_short",      // too short
	}
	for _, c := range cases {
		t.Run(c, func(t *testing.T) {
			_, err := HashPlaintext(c)
			if !errors.Is(err, ErrMalformedToken) {
				t.Errorf("err = %v, want ErrMalformedToken", err)
			}
		})
	}
}

func TestToken_IsRevoked(t *testing.T) {
	tok := Token{}
	if tok.IsRevoked() {
		t.Errorf("zero-value Token.IsRevoked() = true, want false")
	}
}

// TestIssue_DefaultsAuthMethodStatic pins the #1708 persistence contract:
// the static Issue path (fishhawkd token issue) must record
// auth_method='static' via the column DEFAULT and leave provider NULL, and
// Authenticate must read those back. Without this, an operator token's
// approval could not be attributed to the static credential class.
func TestIssue_DefaultsAuthMethodStatic(t *testing.T) {
	pool := pgtest.NewPool(t)
	r := NewPostgresRepository(pool)

	tok, err := r.Issue(context.Background(), "github:42", []string{"read:runs"})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if tok.AuthMethod != "static" {
		t.Errorf("Issue AuthMethod = %q, want static (column default)", tok.AuthMethod)
	}
	if tok.Provider != "" {
		t.Errorf("Issue Provider = %q, want empty for a static token", tok.Provider)
	}

	// Authenticate returns the persisted method/provider.
	got, err := r.Authenticate(context.Background(), tok.PlainText)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got.AuthMethod != "static" {
		t.Errorf("Authenticate AuthMethod = %q, want static", got.AuthMethod)
	}
	if got.Provider != "" {
		t.Errorf("Authenticate Provider = %q, want empty for a static token", got.Provider)
	}
}

// TestIssueOAuth_StampsOAuthAndProvider pins the additive OAuth mint path:
// IssueOAuth records auth_method='oauth' + the provider, and Authenticate
// returns both. This is the persistence half the mint endpoint depends on.
func TestIssueOAuth_StampsOAuthAndProvider(t *testing.T) {
	pool := pgtest.NewPool(t)
	r := NewPostgresRepository(pool).(OAuthIssuer)

	tok, err := r.IssueOAuth(context.Background(), "github:alice", []string{"read:runs"}, "github")
	if err != nil {
		t.Fatalf("IssueOAuth: %v", err)
	}
	if tok.PlainText == "" {
		t.Error("IssueOAuth returned empty PlainText")
	}
	if tok.AuthMethod != "oauth" {
		t.Errorf("IssueOAuth AuthMethod = %q, want oauth", tok.AuthMethod)
	}
	if tok.Provider != "github" {
		t.Errorf("IssueOAuth Provider = %q, want github", tok.Provider)
	}

	got, err := r.Authenticate(context.Background(), tok.PlainText)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got.AuthMethod != "oauth" || got.Provider != "github" {
		t.Errorf("Authenticate = (auth_method=%q, provider=%q), want (oauth, github)", got.AuthMethod, got.Provider)
	}
}

// TestIssueOAuth_RejectsEmptyProvider covers the provider-required guard: an
// OAuth mint with no provider is rejected before any row is written, so a row
// can never carry auth_method='oauth' with a NULL provider.
func TestIssueOAuth_RejectsEmptyProvider(t *testing.T) {
	pool := pgtest.NewPool(t)
	r := NewPostgresRepository(pool).(OAuthIssuer)

	_, err := r.IssueOAuth(context.Background(), "github:alice", nil, "")
	if err == nil || !strings.Contains(err.Error(), "provider") {
		t.Errorf("err = %v, want provider-required error", err)
	}
}

// TestIssueOAuth_RejectsEmptySubject covers the subject-required guard shared
// with Issue.
func TestIssueOAuth_RejectsEmptySubject(t *testing.T) {
	pool := pgtest.NewPool(t)
	r := NewPostgresRepository(pool).(OAuthIssuer)

	_, err := r.IssueOAuth(context.Background(), "", nil, "github")
	if err == nil || !strings.Contains(err.Error(), "subject") {
		t.Errorf("err = %v, want subject-required error", err)
	}
}

func TestIssueOAuth_NilScopes(t *testing.T) {
	issuer := NewPostgresRepository(pgtest.NewPool(t)).(OAuthIssuer)
	tok, err := issuer.IssueOAuth(t.Context(), "github:ordinary", nil, "github")
	if err != nil || tok == nil || tok.Scopes == nil || len(tok.Scopes) != 0 {
		t.Fatalf("expected empty scope array for ordinary login, error type %T", err)
	}
}

func TestIssueIdentifiedOAuth(t *testing.T) {
	repo := NewPostgresRepository(pgtest.NewPool(t))
	issuer := repo.(IdentifiedIssuer)
	user := identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: "github.com", UserID: 9007199254740993}
	issued, err := issuer.IssueIdentifiedOAuth(t.Context(), user, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.Authenticate(t.Context(), issued.PlainText)
	if err != nil || got.Subject != user.Subject || got.Provider != "github" || got.AuthMethod != "oauth" || got.AccountID != "" ||
		got.ForgeHost != user.Host || got.ForgeUserID != user.UserID || got.Scopes == nil || len(got.Scopes) != 0 {
		t.Fatalf("token = %+v, %v", got, err)
	}
	if _, err := issuer.IssueIdentifiedOAuth(t.Context(), user, []string{"read:runs", RatificationScope}); err == nil {
		t.Error("an ordinary token took the ratification scope")
	}
	user.UserID = 0
	if _, err := issuer.IssueIdentifiedOAuth(t.Context(), user, nil); !errors.Is(err, identity.ErrInvalidForgeUser) {
		t.Errorf("incomplete account = %v", err)
	}
	if all, err := repo.ListForSubject(t.Context(), "github:alice"); err != nil || len(all) != 1 {
		t.Errorf("rows = %d, %v; a refused mint wrote one", len(all), err)
	}
}

func TestIssueRatificationOAuth(t *testing.T) {
	pool := pgtest.NewPool(t)
	issuer := NewPostgresRepository(pool).(RatificationIssuer)
	checkEmpty := func(t *testing.T) {
		t.Helper()
		var count int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM api_tokens`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("refused mint left %d committed rows", count)
		}
	}
	for name, user := range map[string]identity.ForgeUser{
		"foreign_subject":  {Provider: "github", Subject: "gitlab:Alice", Host: "github.com", UserID: 42},
		"unknown_provider": {Provider: "other", Subject: "other:Alice", Host: "forge.example", UserID: 42},
		"unqualified":      {Provider: "github", Subject: "Alice", Host: "github.com", UserID: 42},
		"blank_login":      {Provider: "github", Subject: "github:  ", Host: "github.com", UserID: 42},
		"bad_authority":    {Provider: "github", Subject: "github:Alice", Host: "github.com/path", UserID: 42},
		"noncanonical":     {Provider: "github", Subject: "github:Alice", Host: "GitHub.com", UserID: 42},
		"missing_host":     {Provider: "github", Subject: "github:Alice", UserID: 42},
		"zero_id":          {Provider: "github", Subject: "github:Alice", Host: "github.com"},
		"negative_id":      {Provider: "github", Subject: "github:Alice", Host: "github.com", UserID: -1},
		"unbound":          {Provider: "github", Subject: "github:Alice"},
	} {
		t.Run(name, func(t *testing.T) {
			tok, err := issuer.IssueRatificationOAuth(t.Context(), user)
			if tok != nil || !errors.Is(err, identity.ErrInvalidForgeUser) {
				t.Errorf("want issuer refusal ErrInvalidForgeUser, got token=%t, error type %T", tok != nil, err)
			}
			checkEmpty(t)
		})
	}

	// A real insert failure must retain typed diagnostics without returning a bearer.
	t.Run("database_error", func(t *testing.T) {
		ctx := t.Context()
		if _, err := pool.Exec(ctx, `ALTER TABLE api_tokens ADD CONSTRAINT test_no_binding CHECK (forge_host IS NULL)`); err != nil {
			t.Fatal(err)
		}
		tok, err := issuer.IssueRatificationOAuth(ctx, identity.ForgeUser{
			Provider: "github", Subject: "github:Alice", Host: "github.com", UserID: 42,
		})
		var pgErr *pgconn.PgError
		if tok != nil || !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "test_no_binding" {
			t.Errorf("want no token and wrapped test_no_binding violation, got token=%t, error type %T", tok != nil, err)
		}
		checkEmpty(t)
	})
}

func TestPostgres_RatificationTokenRoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	account := uuid.New()
	if _, err := pool.Exec(t.Context(), `INSERT INTO accounts (id, account_key) VALUES ($1, 'test-ratification')`, account); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		want Token
	}{
		{"github", Token{
			Subject: "github:Alice_acme", AuthMethod: "oauth", Provider: "github",
			ForgeHost: "gh.example:8443", ForgeUserID: 9007199254740993, Scopes: []string{"adr:ratify"},
		}},
		{"gitlab", Token{
			Subject: "gitlab:Bob", AuthMethod: "oauth", Provider: "gitlab",
			ForgeHost: "gitlab.example", ForgeUserID: 9007199254740995, Scopes: []string{"adr:ratify"},
		}},
		{"ordinary", Token{Subject: "github:ordinary", AuthMethod: "oauth", Provider: "github", Scopes: []string{"read:runs"}}},
		{"static", Token{Subject: "github:static", AuthMethod: "static", Scopes: []string{"adr:ratify"}}},
		{"tenanted", Token{Subject: "github:tenant", AuthMethod: "static", AccountID: account.String(), Scopes: []string{"read:runs"}}},
		{"legacy", Token{Subject: "github:legacy", AuthMethod: "oauth", Provider: "github", Scopes: []string{"adr:ratify"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			want := tc.want
			var issued *Token
			var err error
			switch tc.name {
			case "github", "gitlab":
				issued, err = repo.(RatificationIssuer).IssueRatificationOAuth(ctx, identity.ForgeUser{
					Provider: want.Provider, Subject: want.Subject, Host: want.ForgeHost, UserID: want.ForgeUserID,
				})
			case "ordinary":
				issued, err = repo.(OAuthIssuer).IssueOAuth(ctx, want.Subject, want.Scopes, want.Provider)
			case "static":
				issued, err = repo.Issue(ctx, want.Subject, want.Scopes)
			case "tenanted":
				issued, err = repo.IssueForAccount(ctx, want.Subject, want.Scopes, want.AccountID)
			case "legacy":
				// A pre-0141 OAuth token with a literal scope has no proof.
				issued = &Token{ID: uuid.New(), PlainText: "fhk_synthetic_legacy"}
				hash, hashErr := HashPlaintext(issued.PlainText)
				if hashErr != nil {
					t.Fatal(hashErr)
				}
				_, err = pool.Exec(ctx, `INSERT INTO api_tokens (id, subject, token_hash, scopes, auth_method, provider)
					VALUES ($1, $2, $3, '{adr:ratify}', 'oauth', 'github')`, issued.ID, want.Subject, hash)
			}
			if err != nil || issued == nil || issued.ID == uuid.Nil || !strings.HasPrefix(issued.PlainText, TokenPrefix) {
				t.Fatalf("expected usable token at issuance, error type %T", err)
			}
			want.ID = issued.ID
			check := func(op string, got *Token, err error, revoked bool) {
				t.Helper()
				if err != nil || got == nil {
					t.Fatalf("%s: missing token, error type %T", op, err)
				}
				if got.ID != want.ID || got.Subject != want.Subject || got.Provider != want.Provider ||
					got.AuthMethod != want.AuthMethod || got.IsRevoked() != revoked {
					t.Errorf("%s: wrong token identity, method or revocation", op)
				}
				if !slices.Equal(got.Scopes, want.Scopes) {
					t.Errorf("%s: scopes = %v, want %v. Check backend/internal/apitoken/README.md and backend/internal/server/docs/auth.md", op, got.Scopes, want.Scopes)
				}
				if got.AccountID != want.AccountID || got.ForgeHost != want.ForgeHost || got.ForgeUserID != want.ForgeUserID {
					t.Errorf("%s: wrong account or forge binding (%q, %q, %d)", op, got.AccountID, got.ForgeHost, got.ForgeUserID)
				}
				if op != "issue" && got.PlainText != "" {
					t.Errorf("%s: returned a secret after issuance", op)
				}
			}
			if tc.name != "legacy" {
				check("issue", issued, err, false)
			}

			// Check NULLs and the exact digest independently of sqlc and rowToToken.
			var matches bool
			err = pool.QueryRow(ctx, `SELECT subject = $2 AND scopes = $3 AND token_hash = $4
				AND auth_method = $5 AND provider IS NOT DISTINCT FROM NULLIF($6::text, '')
				AND account_id::text IS NOT DISTINCT FROM NULLIF($7::text, '')
				AND forge_host IS NOT DISTINCT FROM NULLIF($8::text, '')
				AND forge_user_id IS NOT DISTINCT FROM NULLIF($9::bigint, 0)
				AND revoked_at IS NULL FROM api_tokens WHERE id = $1`,
				want.ID, want.Subject, want.Scopes, fmt.Sprintf("%x", sha256.Sum256([]byte(issued.PlainText))),
				want.AuthMethod, want.Provider, want.AccountID, want.ForgeHost, want.ForgeUserID).Scan(&matches)
			if err != nil || !matches {
				t.Fatalf("committed token differs from expected metadata or digest, error type %T", err)
			}

			reader := NewPostgresRepository(pool)
			got, err := reader.Authenticate(ctx, issued.PlainText)
			check("authenticate", got, err, false)
			got, err = reader.GetByID(ctx, want.ID)
			check("get", got, err, false)
			list, err := reader.ListForSubject(ctx, want.Subject)
			if err != nil || len(list) != 1 {
				t.Fatalf("want one active token, got %d, error type %T", len(list), err)
			}
			check("list", list[0], err, false)
			got, err = reader.Revoke(ctx, want.ID, want.Subject)
			check("revoke", got, err, true)
			got, err = reader.GetByID(ctx, want.ID)
			check("get revoked", got, err, true)
			if got, err = reader.Authenticate(ctx, issued.PlainText); got != nil || !errors.Is(err, ErrNotFound) {
				t.Error("revoked token must not authenticate")
			}
			if list, err = reader.ListForSubject(ctx, want.Subject); err != nil || len(list) != 0 {
				t.Error("revoked token must be absent from active list")
			}
		})
	}
}
