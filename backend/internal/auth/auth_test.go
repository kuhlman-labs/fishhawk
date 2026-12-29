package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	authdb "github.com/kuhlman-labs/fishhawk/backend/internal/auth/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

func TestGeneratePlaintext_ProductPrefix(t *testing.T) {
	pt, err := generatePlaintext()
	if err != nil {
		t.Fatalf("generatePlaintext: %v", err)
	}
	if !strings.HasPrefix(pt, SessionTokenPrefix) {
		t.Errorf("plaintext = %q, want prefix %q", pt, SessionTokenPrefix)
	}
	// prefix (4) + base64(32 bytes) = 4 + 43 = 47.
	if len(pt) < 40 || len(pt) > 60 {
		t.Errorf("plaintext len = %d", len(pt))
	}
}

func TestGeneratePlaintext_Unique(t *testing.T) {
	a, _ := generatePlaintext()
	b, _ := generatePlaintext()
	if a == b {
		t.Error("two consecutive Generate calls returned identical token")
	}
}

func TestHashPlaintext_HappyPath(t *testing.T) {
	pt, _ := generatePlaintext()
	h, err := HashPlaintext(pt)
	if err != nil {
		t.Fatalf("HashPlaintext: %v", err)
	}
	if len(h) != 64 {
		t.Errorf("hash len = %d, want 64 (sha256 hex)", len(h))
	}
	h2, _ := HashPlaintext(pt)
	if h != h2 {
		t.Errorf("HashPlaintext non-deterministic")
	}
}

func TestHashPlaintext_Malformed(t *testing.T) {
	cases := []string{
		"",
		"random_string_no_prefix",
		"fhk_aaaa",  // wrong product prefix
		"fhs_",      // prefix only
		"fhs_short", // too short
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

func TestGenerateState_Unique(t *testing.T) {
	a, err := GenerateState()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := GenerateState()
	if a == b {
		t.Error("state values collided")
	}
	if len(a) < 20 {
		t.Errorf("state len = %d, want >= 20", len(a))
	}
}

func TestSession_IsExpired(t *testing.T) {
	now := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		s    Session
		want bool
	}{
		{
			name: "active",
			s: Session{
				SlidingExpiresAt:  now.Add(time.Hour),
				AbsoluteExpiresAt: now.Add(24 * time.Hour),
			},
			want: false,
		},
		{
			name: "sliding expired",
			s: Session{
				SlidingExpiresAt:  now.Add(-time.Minute),
				AbsoluteExpiresAt: now.Add(time.Hour),
			},
			want: true,
		},
		{
			name: "absolute expired",
			s: Session{
				SlidingExpiresAt:  now.Add(time.Hour),
				AbsoluteExpiresAt: now.Add(-time.Minute),
			},
			want: true,
		},
		{
			name: "revoked",
			s: Session{
				RevokedAt:         &now,
				SlidingExpiresAt:  now.Add(time.Hour),
				AbsoluteExpiresAt: now.Add(time.Hour),
			},
			want: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.s.IsExpired(now); got != c.want {
				t.Errorf("IsExpired = %v, want %v", got, c.want)
			}
		})
	}
}

func TestSessionForgeUser(t *testing.T) {
	want := identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: "forge.example:443", UserID: 71}
	user := User{ID: uuid.NewString(), Provider: "github", GitHubLogin: "alice", GitHubUserID: 71}
	session := Session{UserID: user.ID, observation: want}

	t.Run("session-lifetime", func(t *testing.T) {
		if SessionSlidingTTL != 24*time.Hour || SessionAbsoluteTTL != 7*24*time.Hour {
			t.Error("session lifetime changed, review auth/README.md and ADR-005")
		}
	})
	t.Run("value-copy", func(t *testing.T) {
		got := session.VerifiedForgeUser(&user)
		if got != want {
			t.Fatalf("observation = %+v", got)
		}
		got.Host = "other.example"
		if again := session.VerifiedForgeUser(&user); again != want || again == got {
			t.Fatal("caller changed session observation")
		}
	})
	t.Run("nil-user", func(t *testing.T) {
		if got := session.VerifiedForgeUser(nil); got != (identity.ForgeUser{}) {
			t.Errorf("nil user got %+v", got)
		}
	})
	for _, tc := range []struct {
		name   string
		change func(*Session, *User)
	}{
		{"absent", func(s *Session, _ *User) { s.observation = identity.ForgeUser{} }},
		{"wrong-user", func(_ *Session, u *User) { u.ID = uuid.NewString() }},
		{"missing-link", func(s *Session, u *User) { s.UserID = ""; u.ID = "" }},
		{"empty-provider", func(_ *Session, u *User) { u.Provider = "" }},
		{"provider-mismatch", func(_ *Session, u *User) { u.Provider = "gitlab" }},
		{"login-drift", func(_ *Session, u *User) { u.GitHubLogin = "bob" }},
		{"changed-id", func(_ *Session, u *User) { u.GitHubUserID++ }},
		{"missing-host", func(s *Session, _ *User) { s.observation.Host = "" }},
		{"bad-host", func(s *Session, _ *User) { s.observation.Host = "FORGE.example" }},
		{"invalid-provider", func(s *Session, u *User) {
			u.Provider = "other"
			s.observation.Provider = u.Provider
			s.observation.Subject = "other:alice"
		}},
		{"invalid-id", func(s *Session, u *User) { s.observation.UserID = -1; u.GitHubUserID = -1 }},
		{"blank-login", func(s *Session, u *User) { s.observation.Subject = "github: "; u.GitHubLogin = " " }},
		{"unqualified", func(s *Session, _ *User) { s.observation.Subject = "alice" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, u := session, user
			tc.change(&s, &u)
			if got := s.VerifiedForgeUser(&u); got != (identity.ForgeUser{}) {
				t.Errorf("unexpected sign-in evidence %+v", got)
			}
		})
	}
}

func TestRowToSessionPartialObservation(t *testing.T) {
	subject, host, id := "github:alice", "forge.example", int64(71)
	for name, row := range map[string]authdb.Session{
		"missing-subject": {ForgeHost: &host, ForgeUserID: &id},
		"missing-host":    {ForgeSubject: &subject, ForgeUserID: &id},
		"missing-id":      {ForgeSubject: &subject, ForgeHost: &host},
	} {
		t.Run(name, func(t *testing.T) {
			if got := rowToSession(row).observation; got != (identity.ForgeUser{}) {
				t.Errorf("partial row decoded as %+v", got)
			}
		})
	}
}

// Construct an invalid observation directly so no OAuth guard can mask the
// persistence check. The host is nonblank and passes the database CHECK.
func TestSignInInvalidObservation_Postgres(t *testing.T) {
	t.Run("bad-host", func(t *testing.T) {
		ctx := t.Context()
		pool := pgtest.NewPool(t)
		read, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Release()
		p := GitHubProfile{ID: 71, Login: "alice", observation: identity.ForgeUser{
			Provider: "github", Subject: "github:alice", Host: "FORGE.example", UserID: 71,
		}}
		u, s, err := NewPostgresRepository(pool).SignIn(ctx, "github", p, uuid.Nil)
		if err != nil {
			t.Fatal(err)
		}
		var empty bool
		if err := read.QueryRow(ctx, `SELECT forge_subject IS NULL AND forge_host IS NULL AND forge_user_id IS NULL FROM sessions WHERE id=$1`, s.ID).Scan(&empty); err != nil || !empty {
			t.Fatalf("invalid observation must leave three SQL NULLs: empty=%t err=%v", empty, err)
		}
		if got := s.VerifiedForgeUser(u); got != (identity.ForgeUser{}) {
			t.Errorf("invalid observation returned %+v", got)
		}
	})
}
