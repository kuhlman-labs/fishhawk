package server

import (
	"strings"
	"testing"
)

// Check each operation in isolation. A code in another response or a shared
// schema must not satisfy the release contract (#6186).
func TestOpenAPI_WatchAllStopContract(t *testing.T) {
	doc, _ := escapeOpenAPIDoc(t)
	for _, tc := range []struct {
		path, method, scope string
		description         []string
		responses           map[string][]string
	}{
		{"/v0/all-stop", "get", "read:runs",
			[]string{"release_by", "grant generation"}, nil},
		{"/v0/all-stop/engage", "post", "write:runs",
			[]string{"timeout or lost connection", "status first", "expires_at", "FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY", "24h", "captain", "engagement and expiry", "still blocks admission"},
			map[string][]string{
				"400": {"watch_all_stop_expiry_required", "watch_all_stop_expiry_too_far"},
				"500": {"watch_all_stop_bound_invalid"},
			}},
		{"/v0/all-stop/release", "post", "write:runs",
			[]string{"timeout or lost connection", "status first", "grant generation", "active charter lease", "READ COMMITTED"},
			map[string][]string{
				"403": {"watch_all_stop_not_owned", "watch_all_stop_release_charter_lease"},
				"503": {"charter_lease_unverifiable"},
			}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			op := escapeMapAt(t, doc, "paths", tc.path, tc.method)
			check := func(status string, terms ...string) {
				t.Helper()
				node := op
				if status != "" {
					node = escapeMapAt(t, op, "responses", status)
				}
				desc, _ := node["description"].(string)
				desc = strings.Join(strings.Fields(desc), " ")
				if strings.Contains(strings.ToLower(desc), "pending") {
					t.Errorf("%s %s still describes a pending watch verb", tc.path, status)
				}
				for _, term := range terms {
					if !strings.Contains(desc, term) {
						t.Errorf("docs/api/v0.openapi.yaml %s %s %s description missing %q (check docs/api/v0.md and regenerate the site reference)", tc.method, tc.path, status, term)
					}
				}
			}
			check("", tc.scope, "live `all_stop` grant", "exact repository", "watch_action_refused")
			if tc.method == "post" {
				check("", "live `all_stop` grant, `write:runs`")
			}
			check("", tc.description...)
			check("403", "watch_grant_not_held", "watch_repository_mismatch")
			check("503", "repository_all_stop_unavailable", "watch_seat_unverifiable")
			for status, terms := range tc.responses {
				check(status, terms...)
			}
		})
	}
}
