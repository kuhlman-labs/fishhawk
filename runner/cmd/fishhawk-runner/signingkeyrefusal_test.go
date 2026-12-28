package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// A refused key names the remote-runner limit in the runner's own words, in
// full, and never repeats the backend's response.
func TestRun_SigningKeyRefusal_LogsOnlyFixedText(t *testing.T) {
	for code, tc := range map[string]struct {
		status int
		want   string
	}{
		"signing_key_local_only": {http.StatusForbidden, upload.ErrSigningKeyLocalOnly.Error()},
		"oidc_missing":           {http.StatusUnauthorized, upload.ErrSigningKeyOIDCRequired.Error()},
		"account_forbidden":      {http.StatusForbidden, "signing key unavailable"},
	} {
		t.Run(code, func(t *testing.T) {
			want := tc.want
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, code, refreshCanary)
			}))
			t.Cleanup(srv.Close)
			var log strings.Builder
			exit := run([]string{"--run-id", refreshRun, "--backend-url", srv.URL, "--workflow", "feature_change",
				"--stage", "implement", "--stage-id", refreshRun, "--working-dir", t.TempDir(), "--fetch-prompt"}, &log)
			if exit != exitFailure {
				t.Errorf("exit = %d, want %d", exit, exitFailure)
			}
			if !strings.Contains(log.String(), fmt.Sprintf(`"reason":"issue_key","detail":%q`, want)) {
				t.Errorf("log misses the diagnostic %q:\n%s", want, log.String())
			}
			if strings.Contains(log.String(), refreshCanary) {
				t.Errorf("log repeats the response:\n%s", log.String())
			}
		})
	}
}
