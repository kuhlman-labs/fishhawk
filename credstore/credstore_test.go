package credstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// withXDG points the store at a throwaway dir for the duration of a
// test via XDG_CONFIG_HOME, returning the expected credentials path.
func withXDG(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return filepath.Join(dir, dirName, fileName)
}

func TestStoreLoadRoundTrip(t *testing.T) {
	withXDG(t)

	exp := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	want := Credential{
		Token:     "fhk_abc123",
		Subject:   "github:octocat",
		Scopes:    []string{"read:runs", "write:approvals"},
		Provider:  "github",
		ExpiresAt: &exp,
	}
	const backend = "http://localhost:8080"

	if err := Store(backend, want); err != nil {
		t.Fatalf("Store: %v", err)
	}
	got, err := Load(backend)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Token != want.Token || got.Subject != want.Subject || got.Provider != want.Provider {
		t.Fatalf("round-trip mismatch: got %+v want %+v", got, want)
	}
	if len(got.Scopes) != 2 || got.Scopes[0] != "read:runs" {
		t.Fatalf("scopes not preserved: %+v", got.Scopes)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("expiry not preserved: %v", got.ExpiresAt)
	}
}

// A trailing slash on the backend URL must address the same key.
func TestLoadNormalizesTrailingSlash(t *testing.T) {
	withXDG(t)
	if err := Store("http://localhost:8080/", Credential{Token: "fhk_x"}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	got, err := Load("http://localhost:8080")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Token != "fhk_x" {
		t.Fatalf("normalized lookup failed: %+v", got)
	}
}

func TestLoadNotFound(t *testing.T) {
	withXDG(t)
	// No store file at all.
	if _, err := Load("http://localhost:8080"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound on empty store, got %v", err)
	}
	// Store a different backend, then miss on ours.
	if err := Store("http://other:9090", Credential{Token: "fhk_o"}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if _, err := Load("http://localhost:8080"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound for absent backend, got %v", err)
	}
}

// Storing two backends keeps both; a re-store of one overwrites only
// that key.
func TestStoreMergesAndOverwrites(t *testing.T) {
	withXDG(t)
	if err := Store("http://a:8080", Credential{Token: "fhk_a1"}); err != nil {
		t.Fatalf("Store a: %v", err)
	}
	if err := Store("http://b:8080", Credential{Token: "fhk_b1"}); err != nil {
		t.Fatalf("Store b: %v", err)
	}
	if err := Store("http://a:8080", Credential{Token: "fhk_a2"}); err != nil {
		t.Fatalf("re-store a: %v", err)
	}

	all, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("want 2 backends, got %d: %+v", len(all), all)
	}
	if all["http://a:8080"].Token != "fhk_a2" {
		t.Fatalf("overwrite failed: %+v", all["http://a:8080"])
	}
	if all["http://b:8080"].Token != "fhk_b1" {
		t.Fatalf("sibling clobbered: %+v", all["http://b:8080"])
	}
}

// The credentials file must be mode 0600 — it holds live secrets.
func TestStoreFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file mode semantics do not apply on windows")
	}
	path := withXDG(t)
	if err := Store("http://localhost:8080", Credential{Token: "fhk_secret"}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != filePerm {
		t.Fatalf("credentials file mode = %o, want %o", perm, filePerm)
	}
}

func TestListEmptyWhenNoFile(t *testing.T) {
	withXDG(t)
	all, err := List()
	if err != nil {
		t.Fatalf("List on empty store: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("want empty map, got %+v", all)
	}
}

func TestOrdinaryNullStore(t *testing.T) {
	const backend = "https://one"
	path := withXDG(t)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if all, err := List(); err != nil || len(all) != 0 {
		t.Fatalf("List on null store: count %d, err %v", len(all), err)
	}
	if _, err := Load(backend); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load on null store: %v, want ErrNotFound", err)
	}
	want := Credential{Token: "fhk_ordinary"}
	if err := Store(backend, want); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(backend); err != nil || got.Token != want.Token {
		t.Error("ordinary credential missing after Store on null")
	}
}

// A corrupt store file surfaces an error rather than silently
// degrading to "no credentials".
func TestListCorruptFileErrors(t *testing.T) {
	path := withXDG(t)
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), filePerm); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	if _, err := List(); err == nil {
		t.Fatal("want error on corrupt store, got nil")
	}
	if _, err := Load("http://localhost:8080"); err == nil {
		t.Fatal("Load must propagate the parse error, got nil")
	}
}

func TestPathHonorsXDG(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	p, err := Path()
	if err != nil {
		t.Fatalf("Path: %v", err)
	}
	want := filepath.Join(dir, dirName, fileName)
	if p != want {
		t.Fatalf("Path = %q, want %q", p, want)
	}
}

// --- refresh fields + derived skew (#2393 / ADR-076) ------------------------

// The refresh fields round-trip through the store, and a store written
// before they existed (an fhk_ device-flow record with none of them)
// still decodes unchanged.
func TestStoreLoadRoundTripRefreshFields(t *testing.T) {
	withXDG(t)
	issued := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	exp := issued.Add(15 * time.Minute)
	want := Credential{
		Token:         "fho_access",
		RefreshToken:  "fhr_refresh",
		ClientID:      "fishhawk-cli",
		TokenEndpoint: "http://localhost:8080/v0/oauth/token",
		IssuedAt:      &issued,
		ExpiresAt:     &exp,
	}
	if err := Store("http://localhost:8080", want); err != nil {
		t.Fatalf("Store: %v", err)
	}
	got, err := Load("http://localhost:8080")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.RefreshToken != want.RefreshToken || got.ClientID != want.ClientID || got.TokenEndpoint != want.TokenEndpoint {
		t.Fatalf("refresh fields not preserved: %+v", got)
	}
	if got.IssuedAt == nil || !got.IssuedAt.Equal(issued) {
		t.Fatalf("issued_at not preserved: %v", got.IssuedAt)
	}
}

func TestLegacyStoreWithoutRefreshFieldsDecodes(t *testing.T) {
	path := withXDG(t)
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		t.Fatal(err)
	}
	legacy := `{"http://localhost:8080":{"token":"fhk_legacy","subject":"github:octocat"}}`
	if err := os.WriteFile(path, []byte(legacy), filePerm); err != nil {
		t.Fatal(err)
	}
	got, err := Load("http://localhost:8080")
	if err != nil {
		t.Fatalf("Load legacy store: %v", err)
	}
	if got.Token != "fhk_legacy" || got.Refreshable() || got.ExpiresAt != nil || got.IssuedAt != nil {
		t.Fatalf("legacy record decoded wrong: %+v", got)
	}
	if NeedsRefresh(got, time.Now()) {
		t.Fatal("a legacy non-expiring credential must never need refresh")
	}
}

func TestRefreshSkew_DerivedFromLifetime(t *testing.T) {
	cases := []struct {
		lifetime, want time.Duration
	}{
		{15 * time.Minute, 2 * time.Minute}, // the shipped default: lifetime*2/15
		{time.Hour, 8 * time.Minute},        // scales with the lifetime
		{0, 0},                              // no lifetime, no margin
		{-time.Minute, 0},
	}
	for _, c := range cases {
		if got := RefreshSkew(c.lifetime); got != c.want {
			t.Errorf("RefreshSkew(%v) = %v, want %v", c.lifetime, got, c.want)
		}
	}
}

// A very short lifetime is floored at 30s — lifetime*2/15 of 3 minutes
// is 24s, thinner than a refresh round-trip can be relied on to be.
func TestRefreshSkew_FloorAppliesAtVeryShortLifetime(t *testing.T) {
	if got := RefreshSkew(3 * time.Minute); got != 30*time.Second {
		t.Fatalf("RefreshSkew(3m) = %v, want the 30s floor", got)
	}
}

// The floor is itself capped at lifetime/2 so a 40s token gets a 20s
// margin, not a 30s one that exceeds its own remaining life.
func TestRefreshSkew_CapAppliesAtHalfLifetime(t *testing.T) {
	if got := RefreshSkew(40 * time.Second); got != 20*time.Second {
		t.Fatalf("RefreshSkew(40s) = %v, want the lifetime/2 cap of 20s", got)
	}
}

func refreshableAt(issued time.Time, lifetime time.Duration) Credential {
	exp := issued.Add(lifetime)
	return Credential{
		Token:         "fho_a",
		RefreshToken:  "fhr_a",
		ClientID:      "fishhawk-cli",
		TokenEndpoint: "http://localhost:8080/v0/oauth/token",
		IssuedAt:      &issued,
		ExpiresAt:     &exp,
	}
}

func TestNeedsRefresh_NilExpiresAtIsNonExpiring(t *testing.T) {
	c := Credential{Token: "fho_a", RefreshToken: "fhr_a", ClientID: "c", TokenEndpoint: "http://as/token"}
	if NeedsRefresh(c, time.Now()) {
		t.Fatal("nil ExpiresAt means non-expiring; must not need refresh")
	}
}

// An fhk_ device-flow credential with an expiry but no refresh token /
// client id / token endpoint has nothing to refresh WITH — deleting this
// guard would send it to an empty token endpoint.
func TestNeedsRefresh_NoRefreshTokenIsNotRefreshable(t *testing.T) {
	now := time.Now()
	exp := now.Add(30 * time.Second)
	c := Credential{Token: "fhk_a", ExpiresAt: &exp}
	if NeedsRefresh(c, now) {
		t.Fatal("a credential with no refresh token must not need refresh")
	}
	// Each of the three fields is individually load-bearing.
	full := refreshableAt(now.Add(-14*time.Minute), 15*time.Minute)
	for name, mut := range map[string]func(*Credential){
		"refresh_token":  func(c *Credential) { c.RefreshToken = "" },
		"client_id":      func(c *Credential) { c.ClientID = "" },
		"token_endpoint": func(c *Credential) { c.TokenEndpoint = "" },
	} {
		c := full
		mut(&c)
		if NeedsRefresh(c, now) {
			t.Errorf("missing %s must make the credential non-refreshable", name)
		}
	}
	if !NeedsRefresh(full, now) {
		t.Fatal("control: the full credential inside its skew must need refresh")
	}
}

func TestNeedsRefresh_InsideSkewIsTrue(t *testing.T) {
	now := time.Now()
	// 15m lifetime → 2m skew; 90s left is inside it.
	c := refreshableAt(now.Add(-13*time.Minute-30*time.Second), 15*time.Minute)
	if !NeedsRefresh(c, now) {
		t.Fatal("90s left on a 15m token is inside the 2m skew; must need refresh")
	}
	// Already expired and still refreshable → still true: refresh, don't fail.
	expired := refreshableAt(now.Add(-time.Hour), 15*time.Minute)
	if !NeedsRefresh(expired, now) {
		t.Fatal("an expired refreshable credential must need refresh")
	}
}

func TestNeedsRefresh_OutsideSkewIsFalse(t *testing.T) {
	now := time.Now()
	// 15m lifetime → 2m skew; 5m left is outside it.
	c := refreshableAt(now.Add(-10*time.Minute), 15*time.Minute)
	if NeedsRefresh(c, now) {
		t.Fatal("5m left on a 15m token is outside the 2m skew; must not need refresh")
	}
}

// With no IssuedAt the lifetime is unknown, so the skew for the shipped
// default lifetime applies rather than a zero margin.
func TestNeedsRefresh_NilIssuedAtUsesDefaultLifetimeSkew(t *testing.T) {
	now := time.Now()
	c := refreshableAt(now, 15*time.Minute)
	c.IssuedAt = nil
	if c.Lifetime() != DefaultLifetime {
		t.Fatalf("Lifetime() with nil IssuedAt = %v, want DefaultLifetime", c.Lifetime())
	}
	exp := now.Add(90 * time.Second) // inside RefreshSkew(DefaultLifetime)=2m
	c.ExpiresAt = &exp
	if !NeedsRefresh(c, now) {
		t.Fatal("90s left with unknown lifetime must fall inside the default 2m skew")
	}
	exp2 := now.Add(5 * time.Minute)
	c.ExpiresAt = &exp2
	if NeedsRefresh(c, now) {
		t.Fatal("5m left with unknown lifetime must be outside the default 2m skew")
	}
}

func TestExpired(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Second)
	future := now.Add(time.Second)
	if (Credential{}).Expired(now) {
		t.Error("nil ExpiresAt must never be expired")
	}
	if !(Credential{ExpiresAt: &past}).Expired(now) {
		t.Error("past expiry must be expired")
	}
	if (Credential{ExpiresAt: &future}).Expired(now) {
		t.Error("future expiry must not be expired")
	}
}

func ratificationCred(provider, suffix string) Credential {
	return Credential{
		Token: "fhk_" + suffix, Provider: provider, Subject: provider + ":octocat_emu",
		Scopes: []string{"adr:ratify"},
	}
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRatificationStoreIsolation(t *testing.T) {
	const backend, other = "https://one", "https://two"
	for _, order := range []string{"ordinary_first", "dedicated_first"} {
		t.Run(order, func(t *testing.T) {
			ordinary := withXDG(t)
			as := newRefreshAS(t, "fhr_seed")
			seed := seedCred(as, time.Now().Add(-14*time.Minute), 15*time.Minute)
			if order == "ordinary_first" {
				if err := Store(backend, seed); err != nil {
					t.Fatal(err)
				}
			}
			gh := ratificationCred("github", "123456789") // minimum accepted secret
			gl := ratificationCred("gitlab", "gitlab-first")
			second := ratificationCred("github", "github-second")
			future := time.Now().UTC().Add(time.Hour)
			second.ExpiresAt = &future
			for _, entry := range []struct {
				url  string
				cred Credential
			}{
				{backend, ratificationCred("github", "github-old")},
				{other, second}, {backend, gl}, {"  " + backend + "/// ", gh},
			} {
				if err := StoreRatification(entry.url, entry.cred.Provider, entry.cred); err != nil {
					t.Fatal(err)
				}
			}
			if order == "dedicated_first" {
				if _, err := os.Stat(ordinary); !errors.Is(err, os.ErrNotExist) {
					t.Error("dedicated write created ordinary file")
				}
				if all, err := List(); err != nil || len(all) != 0 {
					t.Error("List exposed dedicated credentials")
				}
				if _, err := Load(backend); !errors.Is(err, ErrNotFound) {
					t.Error("Load found a dedicated credential")
				}
				if _, err := RefreshStored(t.Context(), nil, backend); !errors.Is(err, ErrNotFound) {
					t.Error("RefreshStored found a dedicated credential")
				}
				if err := Store(backend, seed); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := Load(backend); err != nil || got.RefreshToken != seed.RefreshToken {
				t.Fatal("ordinary refresh credential was replaced")
			}
			fresh, err := RefreshStored(t.Context(), as.srv.Client(), backend)
			if err != nil || fresh.RefreshToken != "fhr_rotated_1" {
				t.Fatalf("ordinary rotation failed: %v", err)
			}
			if all, err := List(); err != nil || len(all) != 1 || all[backend].RefreshToken != fresh.RefreshToken {
				t.Error("List must contain only the rotated ordinary entry")
			}
			// Inspect the documented files independently of the reader.
			for provider, want := range map[string]map[string]Credential{
				"github": {backend: gh, other: second}, "gitlab": {backend: gl},
			} {
				path := filepath.Join(filepath.Dir(ordinary), "credentials-adr-ratify-"+provider)
				if got, err := RatificationPath(provider); err != nil || got != path {
					t.Fatalf("wrong %s destination; check credstore/README.md cleanup paths", provider)
				}
				var disk map[string]Credential
				if err := json.Unmarshal(readBytes(t, path), &disk); err != nil || !reflect.DeepEqual(disk, want) {
					t.Errorf("%s file has wrong entries or backend keys", provider)
				}
				for key, c := range want {
					got, err := LoadRatification(" "+key+"/ ", provider)
					if err != nil || !reflect.DeepEqual(got, c) {
						t.Errorf("wrong dedicated credential for %s on %s: %v", provider, key, err)
					}
				}
			}
		})
	}
}

func TestRatificationStoreRefusals(t *testing.T) {
	const backend = "https://one"
	ordinary := withXDG(t)
	good := ratificationCred("github", "dedicated-good")
	// A usable ordinary entry must never satisfy a dedicated lookup, even
	// if a legacy credential happens to pass all the metadata checks.
	if err := Store(backend, ratificationCred("github", "legacy-ordinary")); err != nil {
		t.Fatal(err)
	}
	before := readBytes(t, ordinary)
	path := filepath.Join(filepath.Dir(ordinary), "credentials-adr-ratify-github")
	write := func(t *testing.T, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	record := func(t *testing.T, c Credential) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]Credential{backend: c})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, provider := range []string{"", "GitHub", "../github", "unknown"} {
		if p, err := RatificationPath(provider); err == nil || p != "" {
			t.Errorf("unknown provider %q got a path", provider)
		}
		if err := StoreRatification(backend, provider, ratificationCred(provider, "unknown-forge")); err == nil {
			t.Errorf("saved unknown provider %q", provider)
		}
		if _, err := LoadRatification(backend, provider); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("looked up unknown provider %q", provider)
		}
	}
	if _, err := LoadRatification(backend, "github"); !errors.Is(err, ErrNotFound) {
		t.Error("missing file must return ErrNotFound without ordinary fallback")
	}
	write(t, record(t, good))
	if _, err := LoadRatification(backend, "gitlab"); !errors.Is(err, ErrNotFound) {
		t.Error("GitLab read must not fall back to the GitHub file")
	}
	const otherToken = "fhk_other-backend"
	other, err := json.Marshal(map[string]Credential{"https://two": {
		Token: otherToken, Provider: "github", Subject: "github:user", Scopes: []string{"adr:ratify"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, other)
	if _, err := LoadRatification(backend, "github"); !errors.Is(err, ErrNotFound) {
		t.Error("missing backend must return ErrNotFound without fallback")
	}
	for _, data := range []string{"", "{broken", "null", "[]"} {
		write(t, []byte(data))
		if _, err := LoadRatification(backend, "github"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("corrupt file %q treated as absent or usable", data)
		}
		if err := StoreRatification(backend, "github", good); err == nil {
			t.Errorf("no write error for corrupt file %q", data)
		}
		if string(readBytes(t, path)) != data {
			t.Errorf("corrupt file %q silently replaced", data)
		}
	}
	t.Run("read_error", func(t *testing.T) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(path)
		if _, err := LoadRatification(backend, "github"); !errors.Is(err, syscall.EISDIR) {
			t.Errorf("lost load error: %v", err)
		}
		if err := StoreRatification(backend, "github", good); !errors.Is(err, syscall.EISDIR) {
			t.Errorf("lost merge read error: %v", err)
		}
	})
	t.Run("config", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("HOME", t.TempDir())
		want := filepath.Join(os.Getenv("HOME"), ".config", "fishhawk", "credentials-adr-ratify-gitlab")
		if got, err := RatificationPath("gitlab"); err != nil || got != want {
			t.Error("wrong HOME fallback; check credstore/README.md cleanup paths")
		}
		t.Setenv("HOME", "")
		if _, err := RatificationPath("github"); err == nil {
			t.Error("resolved dedicated path without a config directory")
		}
		if _, err := Load(backend); err == nil || errors.Is(err, ErrNotFound) {
			t.Error("lost ordinary path error")
		}
	})
	past := time.Now().Add(-time.Hour)
	for name, change := range map[string]func(*Credential){
		"empty":            func(c *Credential) { c.Token = "" },
		"prefix_only":      func(c *Credential) { c.Token = "fhk_" },
		"eight_bytes":      func(c *Credential) { c.Token = "fhk_12345678" },
		"wrong_prefix":     func(c *Credential) { c.Token = "fho_long-enough" },
		"expired":          func(c *Credential) { c.ExpiresAt = &past },
		"foreign_provider": func(c *Credential) { c.Provider = "gitlab" },
		"foreign_pair":     func(c *Credential) { *c = ratificationCred("gitlab", "foreign-pair") },
		"unqualified":      func(c *Credential) { c.Subject = "octocat" },
		"wrong_subject":    func(c *Credential) { c.Subject = "gitlab:octocat" },
		"empty_login":      func(c *Credential) { c.Subject = "github:" },
		"blank_login":      func(c *Credential) { c.Subject = "github: \t" },
		"refresh":          func(c *Credential) { c.RefreshToken = "fhr_refresh" },
		"refresh_only":     func(c *Credential) { c.Token, c.RefreshToken = "", "fhr_refresh" },
		"no_scopes":        func(c *Credential) { c.Scopes = nil },
		"wrong_scope":      func(c *Credential) { c.Scopes = []string{"read:runs"} },
		"repeated":         func(c *Credential) { c.Scopes = []string{"adr:ratify", "adr:ratify"} },
		"mixed":            func(c *Credential) { c.Scopes = []string{"adr:ratify", "read:runs"} },
	} {
		t.Run(name, func(t *testing.T) {
			bad := ratificationCred("github", "different-token")
			change(&bad)
			original := record(t, good)
			write(t, original)
			if err := StoreRatification(backend, "github", bad); !errors.Is(err, errInvalidRatification) {
				t.Errorf("invalid save did not return credential refusal: %v", err)
			}
			if !bytes.Equal(readBytes(t, path), original) {
				t.Error("invalid save replaced dedicated file")
			}
			write(t, record(t, bad)) // bypass the writer to isolate the reader
			got, err := LoadRatification(backend, "github")
			if !errors.Is(err, errInvalidRatification) || !reflect.DeepEqual(got, Credential{}) {
				t.Errorf("invalid load did not refuse and withhold credential: %v", err)
			}
		})
	}
	if !bytes.Equal(readBytes(t, ordinary), before) {
		t.Error("refusal changed ordinary credentials")
	}
}

func TestRatificationStoreLockAndModes(t *testing.T) {
	const backend, other = "https://one", "https://two"
	first := ratificationCred("github", "first-backend")
	second := ratificationCred("github", "other-backend")

	t.Run("modes", func(t *testing.T) {
		// Umask is process-wide. Use a child so even unrelated file
		// creation in this test binary keeps the caller's mask.
		if os.Getenv("CREDSTORE_TEST_UMASK") != "1" {
			cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestRatificationStoreLockAndModes$/^modes$")
			cmd.Env = append(os.Environ(), "CREDSTORE_TEST_UMASK=1")
			if out, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(out, []byte("--- PASS: "+t.Name()+" (")) {
				t.Fatalf("mode check: %v\n%s", err, out)
			}
			return
		}
		dir := filepath.Dir(withXDG(t))
		defer syscall.Umask(syscall.Umask(0))
		if err := StoreRatification(backend, "github", first); err != nil {
			t.Fatal(err)
		}
		for path, mode := range map[string]os.FileMode{
			dir: 0o700,
			filepath.Join(dir, "credentials-adr-ratify-github"): 0o600,
		} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != mode {
				t.Errorf("mode of %s = %o, want %o", path, got, mode)
			}
		}
		// CreateTemp already requests 0600. Mask owner write to make
		// setting the final mode on the open file independently observable.
		syscall.Umask(0o200)
		if err := StoreRatification(other, "github", second); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(dir, "credentials-adr-ratify-github"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Error("replacement did not restore 0600 under restrictive umask")
		}
	})

	t.Run("serialize", func(t *testing.T) {
		withXDG(t)
		paused, release := make(chan struct{}), make(chan struct{})
		storeMergeBarrier = func(key string) {
			if key == backend {
				close(paused)
				<-release
			}
		}
		t.Cleanup(func() { storeMergeBarrier = nil })
		done := make(chan error, 1)
		go func() { done <- StoreRatification(backend, "github", first) }()
		select {
		case err := <-done:
			t.Fatalf("first writer missed merge barrier: %v", err)
		case <-paused:
		}
		// Without the lock the second merge can commit before the first
		// resumes, then the first writer's stale map drops the second key.
		timer := time.AfterFunc(300*time.Millisecond, func() { close(release) })
		err := StoreRatification(other, "github", second)
		if timer.Stop() {
			close(release)
			t.Error("second writer finished inside first merge")
		}
		if firstErr := <-done; firstErr != nil || err != nil {
			t.Fatalf("writers: %v, %v", firstErr, err)
		}
		for key, want := range map[string]Credential{backend: first, other: second} {
			if got, err := LoadRatification(key, "github"); err != nil || got.Token != want.Token {
				t.Errorf("lost committed credential for %s", key)
			}
		}
	})

	t.Run("bounded", func(t *testing.T) {
		ordinary := withXDG(t)
		if err := StoreRatification(backend, "github", first); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(filepath.Dir(ordinary), "credentials-adr-ratify-github")
		before := readBytes(t, path)
		unlock, err := lockExclusive(t.Context(), ordinary+".lock")
		if err != nil {
			t.Fatal(err)
		}
		// A regression to a blocking flock must still let the test exit.
		timer := time.AfterFunc(2*lockWait, unlock)
		err = StoreRatification(other, "github", second)
		if timer.Stop() {
			unlock()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("contended save must return the lock deadline: %v", err)
		}
		if !bytes.Equal(readBytes(t, path), before) {
			t.Error("contended save changed the file")
		}
	})

	t.Run("replacement", func(t *testing.T) {
		dir := filepath.Dir(withXDG(t))
		path := filepath.Join(dir, "credentials-adr-ratify-github")
		if err := StoreRatification(backend, "github", first); err != nil {
			t.Fatal(err)
		}
		before := readBytes(t, path)
		unencodable := second
		future := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		unencodable.ExpiresAt = &future
		var encodeErr *json.MarshalerError
		if err := StoreRatification(other, "github", unencodable); !errors.As(err, &encodeErr) {
			t.Errorf("expected encoding failure: %v", err)
		}
		if !bytes.Equal(readBytes(t, path), before) {
			t.Error("encoding failure changed previous bytes")
		}
		// Force a real rename failure after reading the original map.
		// Keep the old inode for comparison across both attempts.
		old := path + ".old"
		storeMergeBarrier = func(string) {
			if err := os.Rename(path, old); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { storeMergeBarrier = nil })
		err := StoreRatification(other, "github", second)
		var linkErr *os.LinkError
		if !errors.As(err, &linkErr) || linkErr.Op != "rename" || linkErr.New != path {
			t.Fatalf("expected rename failure for provider file: %v", err)
		}
		if !bytes.Equal(readBytes(t, old), before) {
			t.Error("rename failure lost previous bytes")
		}
		if _, err := os.Stat(linkErr.Old); !errors.Is(err, os.ErrNotExist) {
			t.Error("temporary file left behind after failed rename")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(old, path); err != nil {
			t.Fatal(err)
		}
		// Even if XDG changes mid-merge, replacement must use the original
		// destination. A direct truncating write would also change old.
		alternate := t.TempDir()
		if err := os.Mkdir(filepath.Join(alternate, "fishhawk"), 0o700); err != nil {
			t.Fatal(err)
		}
		storeMergeBarrier = func(string) { t.Setenv("XDG_CONFIG_HOME", alternate) }
		if err := StoreRatification(other, "github", second); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(readBytes(t, old), before) {
			t.Error("successful save modified old inode in place")
		}
		var disk map[string]Credential
		if err := json.Unmarshal(readBytes(t, path), &disk); err != nil || len(disk) != 2 ||
			disk[backend].Token != first.Token || disk[other].Token != second.Token {
			t.Error("replacement missing complete map at original path")
		}
	})
}
