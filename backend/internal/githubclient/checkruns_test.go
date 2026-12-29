package githubclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// checkRunsServer serves the check-runs listing from a per-page handler and
// records every request's path + raw query.
type checkRunsServer struct {
	mu       sync.Mutex
	requests []string
}

func (s *checkRunsServer) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func checkRunsClient(t *testing.T, page func(w http.ResponseWriter, page int)) (*Client, *checkRunsServer) {
	t.Helper()
	rec := &checkRunsServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.requests = append(rec.requests, r.Method+" "+r.URL.RequestURI())
		rec.mu.Unlock()
		n, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page(w, n)
	}))
	t.Cleanup(srv.Close)
	return &Client{
		BaseURL: srv.URL,
		Tokens:  &stubTokens{token: "ghs_canned_token"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
	}, rec
}

// checkRunsPage renders n successful checks with consecutive IDs.
func checkRunsPage(total, firstID, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"total_count":%d,"check_runs":[`, total)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":%d,"name":"ci-%d","status":"completed","conclusion":"success","check_suite":{"id":1},"app":{"slug":"github-actions"}}`, firstID+i, firstID+i)
	}
	b.WriteString("]}")
	return b.String()
}

func listCheckRuns(c *Client, ref string) ([]CheckRunSummary, bool, error) {
	return c.ListCheckRunsForRef(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"}, ref)
}

func TestListCheckRunsForRef_QueryAndDecode(t *testing.T) {
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, _ int) {
		_, _ = w.Write([]byte(`{"total_count":2,"check_runs":[
			{"id":7,"name":"CI Pass","status":"completed","conclusion":"failure",
			 "started_at":"2026-09-01T12:00:00Z","completed_at":"2026-09-01T12:05:00Z",
			 "check_suite":{"id":99},"app":{"slug":"github-actions"},"output":{"title":"ignored"}},
			{"id":8,"name":"lint","status":"in_progress","conclusion":null,"started_at":"2026-09-01T12:01:00Z","completed_at":null,
			 "check_suite":{"id":99},"app":{"slug":"github-actions"}}
		]}`))
	})
	runs, truncated, err := listCheckRuns(c, "abc123")
	if err != nil || truncated {
		t.Fatalf("err = %v truncated = %v, want nil/false", err, truncated)
	}
	reqs := rec.recorded()
	if len(reqs) != 1 {
		t.Fatalf("requests = %v, want 1", reqs)
	}
	if reqs[0] != "GET /repos/x/y/commits/abc123/check-runs?filter=all&page=1&per_page=100" {
		t.Errorf("unexpected check-runs request %q", reqs[0])
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %+v, want 2", runs)
	}
	r0 := runs[0]
	if r0.ID != 7 || r0.Name != "CI Pass" || r0.Status != "completed" || r0.Conclusion != "failure" ||
		r0.CheckSuiteID != 99 || r0.AppSlug != "github-actions" || r0.StartedAt == nil || r0.CompletedAt == nil ||
		!r0.CompletedAt.Equal(time.Date(2026, 9, 1, 12, 5, 0, 0, time.UTC)) {
		t.Errorf("run[0] = %+v", r0)
	}
	if runs[1].Conclusion != "" || runs[1].CompletedAt != nil || runs[1].Status != "in_progress" {
		t.Errorf("run[1] = %+v, want empty conclusion and nil completed_at", runs[1])
	}
}

// checkRunsLink points at a reachable second origin. Even a valid next
// relation must never choose the target of an installation-scoped GET.
func checkRunsLink(t *testing.T) string {
	t.Helper()
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = fmt.Fprint(w, checkRunsPage(130, 101, 30))
	}))
	t.Cleanup(func() {
		other.Close()
		if n := hits.Load(); n != 0 {
			t.Errorf("Link target received %d requests, want zero", n)
		}
	})
	return "<" + other.URL + "/checks?page=2>"
}

func assertCheckRunsRequests(t *testing.T, rec *checkRunsServer, want int) {
	t.Helper()
	requests := rec.recorded()
	if len(requests) != want {
		t.Errorf("requests = %d, want %d", len(requests), want)
	}
	for i, got := range requests {
		if expected := fmt.Sprintf("GET /repos/x/y/commits/abc/check-runs?filter=all&page=%d&per_page=100", i+1); got != expected {
			t.Errorf("request = %q, want %q", got, expected)
		}
	}
}

// The repeat fixtures replace only the final ID with 1.
func assertCheckRunsListing(t *testing.T, c *Client, rec *checkRunsServer, pages, rows int, wantTruncated, repeat bool) {
	t.Helper()
	runs, truncated, err := listCheckRuns(c, "abc")
	assertCheckRunsRequests(t, rec, pages)
	if err != nil || truncated != wantTruncated || len(runs) != rows {
		t.Fatalf("len = %d truncated = %v err = %v, want %d/%v/nil (see githubclient/README.md, Merge-outcome reads)", len(runs), truncated, err, rows, wantTruncated)
	}
	for i, r := range runs {
		id := int64(i + 1)
		if repeat && i == rows-1 {
			id = 1
		}
		if r.ID != id || r.Name != fmt.Sprintf("ci-%d", i+1) || r.Conclusion != "success" {
			t.Fatalf("run[%d] = %+v, want successful ci-%d with ID %d", i, r, i+1, id)
		}
	}
}

func TestListCheckRunsForRef_PaginatesToTotalCount(t *testing.T) {
	link := checkRunsLink(t)
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, page int) {
		if page == 1 {
			w.Header().Set("Link", link+`; rel="next"`)
			_, _ = fmt.Fprint(w, checkRunsPage(130, 1, 100))
			return
		}
		w.Header().Set("Link", link+`; rel="prev"`)
		_, _ = fmt.Fprint(w, checkRunsPage(130, 101, 30))
	})
	assertCheckRunsListing(t, c, rec, 2, 130, false, false)
}

func TestListCheckRunsForRef_PageCapTruncates(t *testing.T) {
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, page int) {
		first := (page-1)*100 + 1
		// Page six has the last row, so raising the bound would complete the read.
		_, _ = fmt.Fprint(w, checkRunsPage(501, first, min(100, 502-first)))
	})
	assertCheckRunsListing(t, c, rec, 5, 500, true, false)
}

func TestListCheckRunsForRef_ExactCapComplete(t *testing.T) {
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, page int) {
		_, _ = fmt.Fprint(w, checkRunsPage(500, (page-1)*100+1, 100))
	})
	assertCheckRunsListing(t, c, rec, 5, 500, false, false)
}

func TestListCheckRunsForRef_ShortPageBeforeTotalTruncates(t *testing.T) {
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, page int) {
		if page == 1 {
			_, _ = fmt.Fprint(w, checkRunsPage(50, 1, 10))
			return
		}
		_, _ = fmt.Fprint(w, checkRunsPage(50, 11, 40))
	})
	assertCheckRunsListing(t, c, rec, 1, 10, true, false)
}

func TestListCheckRunsForRef_Completeness(t *testing.T) {
	repeat := func(body string, id int) string {
		return strings.Replace(body, fmt.Sprintf(`"id":%d,`, id), `"id":1,`, 1)
	}
	for _, tc := range []struct {
		name        string
		bodies      []string
		pages, rows int
		repeat      bool
		rel         string
	}{
		{"TotalUp", []string{checkRunsPage(230, 1, 100), checkRunsPage(240, 101, 100), checkRunsPage(240, 201, 40)}, 2, 200, false, ""},
		{"TotalDown", []string{checkRunsPage(240, 1, 100), checkRunsPage(230, 101, 100), checkRunsPage(230, 201, 30)}, 2, 200, false, ""},
		{"ChangedAtTotal", []string{checkRunsPage(230, 1, 100), checkRunsPage(200, 101, 100), checkRunsPage(230, 201, 30)}, 2, 200, false, ""},
		{"RepeatWithinPage", []string{repeat(checkRunsPage(2, 1, 2), 2)}, 1, 2, true, ""},
		{"RepeatAcrossPages", []string{checkRunsPage(101, 1, 100), repeat(checkRunsPage(101, 101, 1), 101)}, 2, 101, true, ""},
		{"ExtraRows", []string{checkRunsPage(1, 1, 2)}, 1, 2, false, ""},
		{"ExtraAfterZero", []string{checkRunsPage(0, 1, 1)}, 1, 1, false, ""},
		{"ExtraFullPage", []string{checkRunsPage(99, 1, 100), checkRunsPage(99, 101, 0)}, 1, 100, false, ""},
		{"OversizedPage", []string{checkRunsPage(101, 1, 101)}, 1, 101, false, ""},
		{"OversizedAtCap", []string{checkRunsPage(501, 1, 100), checkRunsPage(501, 101, 100), checkRunsPage(501, 201, 100),
			checkRunsPage(501, 301, 100), checkRunsPage(501, 401, 101)}, 5, 500, false, ""},
		{"EmptyBeforeTotal", []string{checkRunsPage(1, 1, 0), checkRunsPage(1, 1, 1)}, 1, 0, false, ""},
		{"ShortFinalPage", []string{checkRunsPage(102, 1, 100), checkRunsPage(102, 101, 1), checkRunsPage(102, 102, 1)}, 2, 101, false, ""},
		{"NextAtTotal", []string{checkRunsPage(1, 1, 1)}, 1, 1, false, `rel="next"`},
		{"BareNextAtTotal", []string{checkRunsPage(1, 1, 1)}, 1, 1, false, "rel=next"},
		{"NextAtZero", []string{checkRunsPage(0, 1, 0)}, 1, 0, false, `rel="last next"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := checkRunsLink(t)
			c, rec := checkRunsClient(t, func(w http.ResponseWriter, page int) {
				if tc.rel != "" {
					w.Header().Add("Link", link+`; rel="last"`)
					w.Header().Add("Link", link+"; "+tc.rel)
				}
				if page < 1 || page > len(tc.bodies) {
					http.Error(w, "unexpected page", http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprint(w, tc.bodies[page-1])
			})
			assertCheckRunsListing(t, c, rec, tc.pages, tc.rows, true, tc.repeat)
		})
	}
}

func TestListCheckRunsForRef_EmptyListing(t *testing.T) {
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, _ int) {
		_, _ = w.Write([]byte(`{"total_count":0,"check_runs":[]}`))
	})
	assertCheckRunsListing(t, c, rec, 1, 0, false, false)
}

func TestListCheckRunsForRef_Presence(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"MissingTotal", `{"check_runs":[]}`, "total_count"},
		{"NullTotal", `{"total_count":null,"check_runs":[]}`, "total_count"},
		{"NegativeTotal", `{"total_count":-1,"check_runs":[]}`, "total_count"},
		{"MalformedTotal", `{"total_count":"0","check_runs":[]}`, "cannot unmarshal string"},
		{"MissingCheckRuns", `{"total_count":0}`, "check_runs array"},
		{"NullCheckRuns", `{"total_count":0,"check_runs":null}`, "check_runs array"},
		{"MalformedCheckRuns", `{"total_count":0,"check_runs":{}}`, "cannot unmarshal object"},
		{"MalformedJSON", `{"total_count":0,"check_runs":[}`, "invalid character"},
		{"TrailingJSON", `{"total_count":0,"check_runs":[]}{}`, "after top-level value"},
	} {
		for _, page := range []int{1, 2} {
			name := tc.name
			if page == 2 {
				name = "PageTwo" + name
			}
			t.Run(name, func(t *testing.T) {
				assertCheckRunsError(t, page, tc.want, func(w http.ResponseWriter) {
					_, _ = fmt.Fprint(w, tc.body)
				})
			})
		}
	}
}

func TestListCheckRunsForRef_InvalidID(t *testing.T) {
	for _, tc := range []struct {
		name, field string
	}{
		{"Missing", ""},
		{"Null", `"id":null,`},
		{"Zero", `"id":0,`},
		{"Negative", `"id":-1,`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The only defect on the last page is the successful row's ID.
			assertCheckRunsError(t, 2, "positive check run id", func(w http.ResponseWriter) {
				_, _ = fmt.Fprintf(w, `{"total_count":101,"check_runs":[{%s"name":"ci","status":"completed","conclusion":"success"}]}`, tc.field)
			})
		})
	}
	t.Run("BeyondCap", func(t *testing.T) {
		assertCheckRunsError(t, 1, "positive check run id", func(w http.ResponseWriter) {
			_, _ = fmt.Fprint(w, strings.Replace(checkRunsPage(501, 1, 501), `"id":501,`, `"id":0,`, 1))
		})
	})
	t.Run("AfterDuplicate", func(t *testing.T) {
		assertCheckRunsError(t, 1, "positive check run id", func(w http.ResponseWriter) {
			_, _ = fmt.Fprint(w, `{"total_count":3,"check_runs":[{"id":1},{"id":1},{"id":0}]}`)
		})
	})
}

func TestListCheckRunsForRef_PageTwoError(t *testing.T) {
	t.Run("Status", func(t *testing.T) {
		assertCheckRunsError(t, 2, "githubclient: list check runs: 502:", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprint(w, checkRunsPage(101, 101, 1))
		})
	})
	t.Run("ShortRead", func(t *testing.T) {
		assertCheckRunsError(t, 2, "read check runs: unexpected EOF", func(w http.ResponseWriter) {
			body := checkRunsPage(101, 101, 1)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
			_, _ = fmt.Fprint(w, body)
		})
	})
}

func assertCheckRunsError(t *testing.T, badPage int, want string, respond func(http.ResponseWriter)) {
	t.Helper()
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, page int) {
		if page == badPage {
			respond(w)
			return
		}
		_, _ = fmt.Fprint(w, checkRunsPage(101, 1, 100))
	})
	runs, truncated, err := listCheckRuns(c, "abc")
	assertCheckRunsRequests(t, rec, badPage)
	if runs != nil || truncated || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %d rows, truncated = %v, err = %v, want no result and %q", len(runs), truncated, err, want)
	}
}

func TestListCheckRunsForRef_StatusClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusNotFound, ErrNotFound},
		{http.StatusForbidden, ErrForbidden},
		{http.StatusUnprocessableEntity, ErrValidation},
	} {
		c, _ := checkRunsClient(t, func(w http.ResponseWriter, _ int) { w.WriteHeader(tc.status) })
		if _, _, err := listCheckRuns(c, "abc"); !errors.Is(err, tc.want) {
			t.Errorf("status %d: err = %v, want %v", tc.status, err, tc.want)
		}
	}
	c, _ := checkRunsClient(t, func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusBadGateway) })
	_, _, err := listCheckRuns(c, "abc")
	if err == nil || !strings.Contains(err.Error(), "githubclient: list check runs: 502: ") {
		t.Errorf("502: err = %v, want the untyped status error", err)
	}
}

func TestListCheckRunsForRef_DecodeError(t *testing.T) {
	c, _ := checkRunsClient(t, func(w http.ResponseWriter, _ int) { _, _ = w.Write([]byte(`{not json`)) })
	if _, _, err := listCheckRuns(c, "abc"); err == nil || !strings.Contains(err.Error(), "decode check runs") {
		t.Fatalf("err = %v, want a decode error", err)
	}
}

func TestListCheckRunsForRef_TransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: &stubTokens{token: "t"}, HTTP: &http.Client{Timeout: time.Second}}
	if _, _, err := listCheckRuns(c, "abc"); err == nil || !strings.Contains(err.Error(), "list check runs") {
		t.Fatalf("err = %v, want a transport error", err)
	}
}

func TestListCheckRunsForRef_RefusesBadInput(t *testing.T) {
	c, rec := checkRunsClient(t, func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusOK) })
	ctx := context.Background()
	scope := forge.FromGitHubInstallationID(42)
	cases := map[string]func() error{
		"empty ref": func() error {
			_, _, err := c.ListCheckRunsForRef(ctx, scope, RepoRef{Owner: "x", Name: "y"}, "")
			return err
		},
		"empty repo": func() error {
			_, _, err := c.ListCheckRunsForRef(ctx, scope, RepoRef{Owner: "x"}, "abc")
			return err
		},
		"zero scope": func() error {
			_, _, err := c.ListCheckRunsForRef(ctx, forge.CredentialScope{}, RepoRef{Owner: "x", Name: "y"}, "abc")
			return err
		},
		"no tokens": func() error {
			_, _, err := (&Client{BaseURL: "http://unused"}).ListCheckRunsForRef(ctx, scope, RepoRef{Owner: "x", Name: "y"}, "abc")
			return err
		},
	}
	for name, call := range cases {
		if err := call(); err == nil {
			t.Errorf("%s: err = nil, want a refusal", name)
		}
	}
	if n := len(rec.recorded()); n != 0 {
		t.Fatalf("requests = %d, want 0 (every refusal precedes the call)", n)
	}
}
