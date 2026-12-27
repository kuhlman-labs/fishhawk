package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testUI = "<!doctype html><title>Fishhawk UI</title>"

func newWebUIServer(t *testing.T) (*Server, string) {
	t.Helper()
	parent := t.TempDir()
	dir := filepath.Join(parent, "dist")
	files := map[string]string{
		filepath.Join(parent, "secret.txt"):   "secret",
		filepath.Join(dir, "index.html"):      testUI,
		filepath.Join(dir, "theme-init.js"):   "theme",
		filepath.Join(dir, "assets", "a1.js"): "script",
	}
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return New(Config{Addr: "127.0.0.1:0", WebDir: dir}), dir
}

func fetch(t *testing.T, s *Server, method, target string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	res := rec.Result()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(body)
}

func TestWebUI_ServesPagesAndFiles(t *testing.T) {
	s, _ := newWebUIServer(t)
	const forever = "public, max-age=31536000, immutable"
	for _, tc := range []struct{ target, body, cache string }{
		{"/", testUI, "no-cache"},
		{"/runs/r1", testUI, "no-cache"},
		{"/runs/r1/stages/", testUI, "no-cache"},
		{"/requests/group/team/app/D7", testUI, "no-cache"},
		{"/repos/acme/site.js", testUI, "no-cache"},
		{"/login?next=/record", testUI, "no-cache"},
		{"/theme-init.js", "theme", "no-cache"},
		{"/assets/a1.js", "script", forever},
	} {
		res, body := fetch(t, s, http.MethodGet, tc.target)
		if res.StatusCode != http.StatusOK || body != tc.body {
			t.Errorf("GET %s = %d %q, want 200 %q", tc.target, res.StatusCode, body, tc.body)
		}
		if got := res.Header.Get("Cache-Control"); got != tc.cache {
			t.Errorf("GET %s Cache-Control = %q, want %q", tc.target, got, tc.cache)
		}
		if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("GET %s can be framed: Content-Security-Policy = %q", tc.target, csp)
		}
	}
	if res, body := fetch(t, s, http.MethodHead, "/runs/r1"); res.StatusCode != http.StatusOK || body != "" {
		t.Errorf("HEAD /runs/r1 = %d %q, want 200 and no body", res.StatusCode, body)
	}
}

// Every answer for a path the API owns, and for a write, must be the one the
// API gives without the UI.
func TestWebUI_NeverAnswersForTheAPI(t *testing.T) {
	with, _ := newWebUIServer(t)
	without := New(Config{Addr: "127.0.0.1:0"})
	for _, tc := range [][2]string{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/readyz"},
		{http.MethodGet, "/access-denied"},
		{http.MethodGet, "/v0"},
		{http.MethodGet, "/v0/no-such-route"},
		{http.MethodGet, "/v0/runs/r1/no-such-route"},
		{http.MethodPut, "/v0/runs"},
		{http.MethodGet, "/mcp"},
		{http.MethodGet, "/mcp/other"},
		{http.MethodGet, "/webhooks/github"},
		{http.MethodGet, "/.well-known/no-such-document"},
		{http.MethodPost, "/runs/r1"},
		{http.MethodDelete, "/"},
		{http.MethodGet, "//v0/runs"},
		{http.MethodGet, "/runs/../v0/runs"},
	} {
		got, body := fetch(t, with, tc[0], tc[1])
		want, _ := fetch(t, without, tc[0], tc[1])
		if got.StatusCode != want.StatusCode || strings.Contains(body, "Fishhawk UI") {
			t.Errorf("%s %s = %d with the UI, %d without", tc[0], tc[1], got.StatusCode, want.StatusCode)
		}
		if a, b := got.Header.Get("Allow"), want.Header.Get("Allow"); a != b {
			t.Errorf("%s %s Allow = %q with the UI, %q without", tc[0], tc[1], a, b)
		}
	}
}

// Page addresses of the UI. A new API route must not take one of them over.
func TestWebUI_APIOwnsNoPage(t *testing.T) {
	owned := ownedSegments{}
	(&Server{}).registerRoutes(owned)
	if !owned["v0"] || !owned["healthz"] {
		t.Fatalf("owned segments = %v, want the API's own", owned)
	}
	for _, page := range []string{"", "login", "runs", "campaigns", "repos", "record", "audit", "decisions", "requests", "assets"} {
		if owned[page] {
			t.Errorf("an API route owns /%s, so the UI can't show that page", page)
		}
	}
}

func TestWebUI_MissingFilesAreNotPages(t *testing.T) {
	s, dir := newWebUIServer(t)
	if err := os.Symlink(filepath.Join(dir, "..", "secret.txt"), filepath.Join(dir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"/assets/gone.js", "/assets/", "/assets", "/favicon.ico", "/leak.txt",
		"/..%2fsecret.txt", "/%2e%2e/secret.txt",
	} {
		res, body := fetch(t, s, http.MethodGet, target)
		if body == "secret" {
			t.Errorf("GET %s leaked a file outside the web dir", target)
		}
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", target, res.StatusCode)
		}
	}
	// The API's router redirects this one to the clean path.
	if res, body := fetch(t, s, http.MethodGet, "/../secret.txt"); res.StatusCode != http.StatusTemporaryRedirect || body == "secret" {
		t.Errorf("GET /../secret.txt = %d %q, want a redirect", res.StatusCode, body)
	}
}

func TestWebUI_SaysWhenTheBuildIsGone(t *testing.T) {
	s, dir := newWebUIServer(t)
	if err := os.Remove(filepath.Join(dir, "index.html")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		res, body := fetch(t, s, http.MethodGet, "/runs/r1")
		if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "make build-frontend") {
			t.Errorf("GET /runs/r1 = %d %q, want 503 naming the build", res.StatusCode, body)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWebUI_OffByDefault(t *testing.T) {
	res, _ := fetch(t, New(Config{Addr: "127.0.0.1:0"}), http.MethodGet, "/")
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("GET / without a web dir = %d, want 404", res.StatusCode)
	}
}

func TestCheckWebDir(t *testing.T) {
	_, dir := newWebUIServer(t)
	notFile := t.TempDir()
	if err := os.Mkdir(filepath.Join(notFile, "index.html"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dir string
		ok  bool
	}{{"", true}, {dir, true}, {t.TempDir(), false}, {notFile, false}} {
		if err := CheckWebDir(tc.dir); (err == nil) != tc.ok {
			t.Errorf("CheckWebDir(%q) = %v, want ok=%v", tc.dir, err, tc.ok)
		}
	}
}
