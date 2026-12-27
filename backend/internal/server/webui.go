package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"
)

// webUIPolicy lets the UI load only its own files, and stops another site from
// framing a page that holds approval buttons. The UI ships no inline script.
const webUIPolicy = "default-src 'self'; img-src 'self' data:; object-src 'none'; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

const webUIIndex = "index.html"

// CheckWebDir reports why dir can't be served as the Web UI (#6531). An empty
// dir means the UI is off, which is fine.
func CheckWebDir(dir string) error {
	if dir == "" {
		return nil
	}
	info, err := os.Stat(path.Join(dir, webUIIndex))
	if err != nil {
		return fmt.Errorf("web dir %q holds no built Web UI (run make build-frontend): %w", dir, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("web dir %q: %s is not a file", dir, webUIIndex)
	}
	return nil
}

// ownedSegments records the first path segment of every route, so a new API
// route is never shadowed by the UI and no second list has to be kept.
type ownedSegments map[string]bool

func (o ownedSegments) HandleFunc(pattern string, _ func(http.ResponseWriter, *http.Request)) {
	if i := strings.Index(pattern, "/"); i >= 0 {
		o[firstSegment(pattern[i:])] = true
	}
}

func firstSegment(p string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	return seg
}

// webUI serves the built Web UI for the paths the API doesn't own. It wraps the
// API instead of registering "GET /", which would turn the API's 404 and 405
// answers into pages. Everything it serves is public: the UI asks the API for
// data, and that is where access is checked.
func (s *Server) webUI(api http.Handler) http.Handler {
	if s.cfg.WebDir == "" {
		return api
	}
	owned := ownedSegments{}
	s.registerRoutes(owned)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A path that isn't clean could name an API route in disguise, so the
		// API answers it.
		clean := path.Clean(r.URL.Path)
		tidy := r.URL.Path == clean || r.URL.Path == clean+"/"
		read := r.Method == http.MethodGet || r.Method == http.MethodHead
		if !read || !tidy || owned[firstSegment(clean)] {
			api.ServeHTTP(w, r)
			return
		}
		s.serveWebUI(w, r, strings.TrimPrefix(clean, "/"))
	})
}

func (s *Server) serveWebUI(w http.ResponseWriter, r *http.Request, name string) {
	h := w.Header()
	h.Set("Content-Security-Policy", webUIPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")

	// Opened for each request, so a rebuild that replaces the directory shows
	// at once. os.Root refuses a name or link that leads outside it.
	root, err := os.OpenRoot(s.cfg.WebDir)
	if err != nil {
		s.webUIUnavailable(w, r, err)
		return
	}
	defer func() { _ = root.Close() }()

	if name != "" {
		served, err := serveWebFile(w, r, root, name)
		if served {
			return
		}
		// A missing asset is an error. Only a page address falls back to the UI,
		// and a page can hold a dot below the top (/repos/acme/site.js).
		asset := firstSegment(name) == "assets" || (!strings.Contains(name, "/") && path.Ext(name) != "")
		if asset || !errors.Is(err, fs.ErrNotExist) {
			h.Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}
	}
	if served, err := serveWebFile(w, r, root, webUIIndex); !served {
		s.webUIUnavailable(w, r, err)
	}
}

// serveWebFile answers with a regular file, or reports why it couldn't.
func serveWebFile(w http.ResponseWriter, r *http.Request, root *os.Root, name string) (bool, error) {
	f, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fs.ErrNotExist
	}
	// The build puts a content hash in the name of everything under assets/.
	cache := "no-cache"
	if strings.HasPrefix(name, "assets/") {
		cache = "public, max-age=31536000, immutable"
	}
	w.Header().Set("Cache-Control", cache)
	http.ServeContent(w, r, name, info.ModTime(), f)
	return true, nil
}

func (s *Server) webUIUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "web UI can't be read",
		slog.String("web_dir", s.cfg.WebDir), slog.Any("error", err))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, "The Web UI isn't built. Run make build-frontend, then reload this page.\n")
}
