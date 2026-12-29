package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The token from FISHHAWK_TOKEN is not printed in -h output or after a mistyped
// flag, still authenticates the fetch, and --token wins over it.
func TestTokenIsNotPrintedAsFlagDefault(t *testing.T) {
	const marker = "flag-default-marker"
	t.Setenv("FISHHAWK_TOKEN", marker)
	for _, arg := range []string{"-h", "--no-such-flag"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{arg}, &stdout, &stderr); code != 2 {
			t.Errorf("%s: exit = %d, want 2", arg, code)
		}
		if strings.Contains(stdout.String()+stderr.String(), marker) {
			t.Errorf("%s: the output contains the configured token", arg)
		}
		if !strings.Contains(stderr.String(), "  -token string") {
			t.Errorf("%s: the flag usage was not printed", arg)
		}
	}

	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		http.Error(w, "no trace", http.StatusNotFound)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "Bearer " + marker},
		{[]string{"--token", "from-flag"}, "Bearer from-flag"},
		{[]string{"--token="}, ""},
	} {
		auth = ""
		var stdout, stderr bytes.Buffer
		args := append([]string{"--stage-id", "6f1f7a4e-6c1c-4a53-9a55-0d3a4f1f0f11", "--case-name", "c", "--issue", "#1",
			"--out-dir", t.TempDir(), "--backend-url", srv.URL}, tc.args...)
		if code := run(args, &stdout, &stderr); code == 0 {
			t.Error("a failed fetch exited 0")
		}
		if auth != tc.want {
			t.Errorf("args %q: Authorization = %q, want %q", tc.args, auth, tc.want)
		}
	}
}
