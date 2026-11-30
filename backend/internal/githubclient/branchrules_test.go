package githubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// rulesFakeGitHub serves classic branch protection and the branch-rules
// listing for one repository, with a status and body per endpoint and a
// request counter per endpoint.
type rulesFakeGitHub struct {
	mu sync.Mutex

	protectionStatus int
	protectionBody   string

	rulesStatus int
	// rulesPages is served one element per page; a page other than the last
	// advertises rel="next".
	rulesPages []string
	// rulesNextUntil, when non-zero, makes every page below it advertise
	// rel="next", so the listing is exactly rulesNextUntil pages long.
	rulesNextUntil int
	// rulesPageStatus overrides rulesStatus for one page number.
	rulesPageStatus map[int]int
	// rulesHangup closes the connection on a rules request without a
	// response: a transport error.
	rulesHangup bool

	protectionCalls int
	rulesCalls      int
	rulesPaths      []string
}

func newRulesFakeGitHub(t *testing.T) (*rulesFakeGitHub, *httptest.Server) {
	t.Helper()
	f := &rulesFakeGitHub{
		protectionStatus: http.StatusNotFound,
		protectionBody:   `{"message":"Branch not protected"}`,
		rulesStatus:      http.StatusOK,
		rulesPages:       []string{`[]`},
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := r.URL.EscapedPath()
		switch {
		case strings.HasSuffix(path, "/protection"):
			f.protectionCalls++
			w.WriteHeader(f.protectionStatus)
			_, _ = w.Write([]byte(f.protectionBody))
		case strings.Contains(path, "/rules/branches/"):
			f.rulesCalls++
			f.rulesPaths = append(f.rulesPaths, r.URL.RequestURI())
			if f.rulesHangup {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page < 1 {
				page = 1
			}
			status := f.rulesStatus
			if s, ok := f.rulesPageStatus[page]; ok {
				status = s
			}
			if status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"refused"}`))
				return
			}
			body := `[]`
			if page <= len(f.rulesPages) {
				body = f.rulesPages[page-1]
			}
			if page < len(f.rulesPages) || page < f.rulesNextUntil {
				w.Header().Set("Link", "<"+srv.URL+path+"?per_page=100&page="+strconv.Itoa(page+1)+`>; rel="next"`)
			}
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *rulesFakeGitHub) calls() (protection, rules int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.protectionCalls, f.rulesCalls
}

var rulesTestRepo = RepoRef{Owner: "o", Name: "r"}

func TestGetBranchRules_DecodesRulesAndPaginates(t *testing.T) {
	f, srv := newRulesFakeGitHub(t)
	f.rulesPages = []string{
		`[{"type":"required_status_checks","ruleset_id":7,"ruleset_source_type":"Repository","parameters":{"strict_required_status_checks_policy":true,"required_status_checks":[{"context":"ci"}]}},{"type":"deletion","ruleset_id":7}]`,
		`[{"type":"merge_queue","ruleset_id":9,"ruleset_source_type":"Organization","parameters":{"merge_method":"SQUASH"}}]`,
	}
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetBranchRules(context.Background(), forge.FromGitHubInstallationID(42), rulesTestRepo, "release/v1")
	if err != nil {
		t.Fatalf("GetBranchRules: %v", err)
	}
	want := []BranchRule{
		{Type: "required_status_checks", RulesetID: 7, StrictRequiredStatusChecksPolicy: true},
		{Type: "deletion", RulesetID: 7},
		{Type: "merge_queue", RulesetID: 9},
	}
	if len(got) != len(want) {
		t.Fatalf("rules = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("rule[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if _, rules := f.calls(); rules != 2 {
		t.Errorf("rules requests = %d, want 2 (two pages)", rules)
	}
	if first := f.rulesPaths[0]; first != "/repos/o/r/rules/branches/release%2Fv1?per_page=100" {
		t.Errorf("first request = %q, want the escaped branch path with per_page=100", first)
	}
}

func TestGetBranchRules_ForbiddenAndNotFoundAreErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusForbidden, ErrForbidden},
		{http.StatusNotFound, ErrNotFound},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			f, srv := newRulesFakeGitHub(t)
			f.rulesStatus = tc.status
			c, _ := newTestClient(t, srv, nil)
			got, err := c.GetBranchRules(context.Background(), forge.FromGitHubInstallationID(42), rulesTestRepo, "main")
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if got != nil {
				t.Errorf("rules = %+v, want nil on error", got)
			}
		})
	}
}

// TestGetBranchRules_UnreadableListingIsError pins that a listing the read
// cannot fully decode is an error with nil rules, never "no strict rule".
func TestGetBranchRules_UnreadableListingIsError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(f *rulesFakeGitHub)
		wantSubst string
		wantCalls int
	}{
		{"malformed 200 body", func(f *rulesFakeGitHub) {
			f.rulesPages = []string{`{"not":"a list"}`}
		}, "decode branch rules", 1},
		{"page 2 non-2xx after a good page 1", func(f *rulesFakeGitHub) {
			f.rulesPages = []string{
				`[{"type":"deletion","ruleset_id":1}]`,
				`[{"type":"required_status_checks","ruleset_id":2,"parameters":{"strict_required_status_checks_policy":true}}]`,
			}
			f.rulesPageStatus = map[int]int{2: http.StatusInternalServerError}
		}, "get branch rules: 500", 2},
		{"transport error", func(f *rulesFakeGitHub) {
			f.rulesHangup = true
		}, "githubclient: get branch rules: ", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newRulesFakeGitHub(t)
			tc.setup(f)
			c, _ := newTestClient(t, srv, nil)
			got, err := c.GetBranchRules(context.Background(), forge.FromGitHubInstallationID(42), rulesTestRepo, "main")
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantSubst)
			}
			if got != nil {
				t.Errorf("rules = %+v, want nil (never a partial listing)", got)
			}
			if _, rules := f.calls(); rules < tc.wantCalls {
				t.Errorf("rules requests = %d, want at least %d", rules, tc.wantCalls)
			}
		})
	}
}

func TestGetBranchRules_PageCapIsError(t *testing.T) {
	f, srv := newRulesFakeGitHub(t)
	f.rulesPages = []string{`[{"type":"deletion","ruleset_id":1}]`}
	// One page past the cap: with the cap the read stops at the cap and
	// refuses; without it the listing would end, and succeed, one page later.
	f.rulesNextUntil = branchRulesMaxPages + 1
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetBranchRules(context.Background(), forge.FromGitHubInstallationID(42), rulesTestRepo, "main")
	if !errors.Is(err, errBranchRulesPageCap) {
		t.Fatalf("err = %v, want errBranchRulesPageCap", err)
	}
	if got != nil {
		t.Errorf("rules = %+v, want nil (never a silently cut list)", got)
	}
	if _, rules := f.calls(); rules != branchRulesMaxPages {
		t.Errorf("rules requests = %d, want exactly %d", rules, branchRulesMaxPages)
	}
}

func TestGetBranchRules_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	for _, tc := range []struct {
		name      string
		scope     forge.CredentialScope
		repo      RepoRef
		branch    string
		wantSubst string
	}{
		{"zero scope", forge.CredentialScope{}, rulesTestRepo, "main", "credential scope is empty"},
		{"missing owner", forge.FromGitHubInstallationID(1), RepoRef{Name: "r"}, "main", "owner and name"},
		{"missing name", forge.FromGitHubInstallationID(1), RepoRef{Owner: "o"}, "main", "owner and name"},
		{"empty branch", forge.FromGitHubInstallationID(1), rulesTestRepo, "", "branch is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.GetBranchRules(context.Background(), tc.scope, tc.repo, tc.branch)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want containing %q", err, tc.wantSubst)
			}
		})
	}
	if _, err := (&Client{}).GetBranchRules(context.Background(), forge.FromGitHubInstallationID(1), rulesTestRepo, "main"); err == nil ||
		!strings.Contains(err.Error(), "missing TokenProvider") {
		t.Errorf("nil Tokens: err = %v, want missing TokenProvider", err)
	}
}

func readRequirement(t *testing.T, srv *httptest.Server) (UpToDateRequirement, error) {
	t.Helper()
	c, _ := newTestClient(t, srv, nil)
	return c.ReadBaseUpToDateRequirement(context.Background(), forge.FromGitHubInstallationID(42), rulesTestRepo, "main")
}

func TestReadBaseUpToDateRequirement_RulesetStrict(t *testing.T) {
	for _, tc := range []struct {
		name   string
		strict bool
		want   UpToDateRequirement
	}{
		{"strict true", true, UpToDateRequirement{RulesetStrict: true}},
		{"strict false", false, UpToDateRequirement{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newRulesFakeGitHub(t)
			f.rulesPages = []string{`[{"type":"required_status_checks","ruleset_id":3,"parameters":{"strict_required_status_checks_policy":` +
				strconv.FormatBool(tc.strict) + `}}]`}
			got, err := readRequirement(t, srv)
			if err != nil {
				t.Fatalf("ReadBaseUpToDateRequirement: %v", err)
			}
			if got != tc.want {
				t.Errorf("requirement = %+v, want %+v", got, tc.want)
			}
			if got.Required() != tc.strict {
				t.Errorf("Required() = %v, want %v", got.Required(), tc.strict)
			}
		})
	}
}

func TestReadBaseUpToDateRequirement_ClassicNotFoundIsUnprotected(t *testing.T) {
	f, srv := newRulesFakeGitHub(t) // classic 404, rules []
	got, err := readRequirement(t, srv)
	if err != nil {
		t.Fatalf("ReadBaseUpToDateRequirement: %v, want nil (a classic 404 is not protected)", err)
	}
	if got != (UpToDateRequirement{}) {
		t.Errorf("requirement = %+v, want the zero value", got)
	}
	if protection, rules := f.calls(); protection != 1 || rules != 1 {
		t.Errorf("requests = (protection %d, rules %d), want (1, 1): the rules endpoint is still read", protection, rules)
	}
}

func TestReadBaseUpToDateRequirement_ClassicStrict(t *testing.T) {
	f, srv := newRulesFakeGitHub(t)
	f.protectionStatus = http.StatusOK
	f.protectionBody = `{"required_status_checks":{"strict":true,"contexts":["ci"]}}`
	got, err := readRequirement(t, srv)
	if err != nil {
		t.Fatalf("ReadBaseUpToDateRequirement: %v", err)
	}
	if got != (UpToDateRequirement{ClassicStrict: true}) || !got.Required() {
		t.Errorf("requirement = %+v, want ClassicStrict only and Required()", got)
	}
}

func TestReadBaseUpToDateRequirement_MergeQueueRule(t *testing.T) {
	f, srv := newRulesFakeGitHub(t)
	f.rulesPages = []string{`[{"type":"merge_queue","ruleset_id":4,"parameters":{}}]`}
	got, err := readRequirement(t, srv)
	if err != nil {
		t.Fatalf("ReadBaseUpToDateRequirement: %v", err)
	}
	if got != (UpToDateRequirement{MergeQueueRule: true}) || !got.Required() {
		t.Errorf("requirement = %+v, want MergeQueueRule only and Required()", got)
	}
}

func TestReadBaseUpToDateRequirement_ClassicForbiddenIsError(t *testing.T) {
	f, srv := newRulesFakeGitHub(t)
	f.protectionStatus = http.StatusForbidden
	f.protectionBody = `{"message":"Resource not accessible by integration"}`
	got, err := readRequirement(t, srv)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden (a 403 is not a 404)", err)
	}
	if got != (UpToDateRequirement{}) {
		t.Errorf("requirement = %+v, want the zero value on error", got)
	}
	if _, rules := f.calls(); rules != 0 {
		t.Errorf("rules requests = %d, want 0 after a classic failure", rules)
	}
}

func TestReadBaseUpToDateRequirement_RulesForbiddenIsError(t *testing.T) {
	f, srv := newRulesFakeGitHub(t)
	f.rulesStatus = http.StatusForbidden
	if _, err := readRequirement(t, srv); !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

func TestReadBaseUpToDateRequirement_ServerErrorIsError(t *testing.T) {
	t.Run("classic 500", func(t *testing.T) {
		f, srv := newRulesFakeGitHub(t)
		f.protectionStatus = http.StatusInternalServerError
		f.protectionBody = `boom`
		_, err := readRequirement(t, srv)
		if err == nil || !strings.Contains(err.Error(), "get branch protection: 500") {
			t.Fatalf("err = %v, want the classic 500", err)
		}
	})
	t.Run("rules 500", func(t *testing.T) {
		f, srv := newRulesFakeGitHub(t)
		f.rulesStatus = http.StatusInternalServerError
		_, err := readRequirement(t, srv)
		if err == nil || !strings.Contains(err.Error(), "get branch rules: 500") {
			t.Fatalf("err = %v, want the rules 500", err)
		}
	})
}
