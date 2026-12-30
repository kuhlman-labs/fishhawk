package githubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

var publicationTestRepo = RepoRef{Owner: "o", Name: "r"}

func publicationTestClient(t *testing.T, status int, body string) (*Client, *http.Request) {
	t.Helper()
	seen := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = *r
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	return c, seen
}

func TestCompareCommitsWithAuthors(t *testing.T) {
	scope := forge.FromGitHubInstallationID(1)
	for _, tc := range []struct {
		name, body string
		complete   bool
		commits    int
	}{
		{"complete", `{"total_commits":2,"merge_base_commit":{"sha":"m"},"files":[{"filename":"a"}],"commits":[{"sha":"a","author":{"login":"alice","id":7,"type":"User"}},{"sha":"b","author":null}]}`, true, 2},
		{"empty author object", `{"total_commits":1,"commits":[{"sha":"a","author":{}}]}`, true, 1},
		{"truncated", `{"total_commits":3,"commits":[{"sha":"a","author":null},{"sha":"b","author":null}]}`, false, 2},
		{"no total", `{"commits":[{"sha":"a","author":null}]}`, false, 1},
		{"repeated", `{"total_commits":2,"commits":[{"sha":"a","author":null},{"sha":"a","author":null}]}`, false, 2},
		{"unnamed", `{"total_commits":1,"commits":[{"sha":"","author":null}]}`, false, 1},
		{"half an author", `{"total_commits":1,"commits":[{"sha":"a","author":{"node_id":"x"}}]}`, false, 1},
		{"author field absent", `{"total_commits":1,"commits":[{"sha":"a"}]}`, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, seen := publicationTestClient(t, http.StatusOK, tc.body)
			got, err := c.CompareCommitsWithAuthors(context.Background(), scope, publicationTestRepo, "main", "a/b")
			if err != nil || got.Complete != tc.complete || len(got.Commits) != tc.commits {
				t.Fatalf("got %+v, %v", got, err)
			}
			if seen.URL.Path != "/repos/o/r/compare/main...a/b" {
				t.Fatalf("path = %s", seen.URL.Path)
			}
			if tc.name == "complete" && (got.MergeBaseSHA != "m" || got.FilesChanged != 1 ||
				got.Commits[0].Author != (CompareAccount{Login: "alice", ID: 7, Type: "User"}) || got.Commits[1].Author != (CompareAccount{})) {
				t.Fatalf("got %+v", got)
			}
			if tc.name == "empty author object" && got.Commits[0].Author != (CompareAccount{}) {
				t.Fatalf("author = %+v", got.Commits[0].Author)
			}
		})
	}
}

func TestListPullRequestsByHead(t *testing.T) {
	c, seen := publicationTestClient(t, http.StatusOK, `[
{"number":3,"html_url":"u","title":"t","body":"b","state":"closed","user":{"login":"app[bot]","id":9,"type":"Bot"},"head":{"ref":"x","sha":"s","repo":{"full_name":"o/r"}},"base":{"ref":"main"},"auto_merge":{"merge_method":"squash"}},
{"number":4,"state":"open","body":null,"user":null,"head":{"ref":"x","sha":"s","repo":null},"base":{"ref":"main"},"auto_merge":null}]`)
	got, err := c.ListPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(1), publicationTestRepo, "x")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	want := HeadPullRequest{Number: 3, HTMLURL: "u", Title: "t", Body: "b", State: "closed", Author: CompareAccount{Login: "app[bot]", ID: 9, Type: "Bot"},
		HeadRef: "x", HeadSHA: "s", HeadRepo: "o/r", BaseRef: "main", AutoMergeSet: true}
	if got[0] != want || got[1] != (HeadPullRequest{Number: 4, State: "open", HeadRef: "x", HeadSHA: "s", BaseRef: "main"}) {
		t.Fatalf("got %+v", got)
	}
	q := seen.URL.Query()
	if q.Get("head") != "o:x" || q.Get("state") != "all" || q.Get("per_page") != "100" {
		t.Fatalf("query = %v", q)
	}
	full, _ := publicationTestClient(t, http.StatusOK, "["+strings.TrimSuffix(strings.Repeat(`{"number":1},`, 100), ",")+"]")
	if _, err := full.ListPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(1), publicationTestRepo, "x"); err == nil {
		t.Fatal("a list that never ends was taken for the whole list")
	}
	// The second page is read.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte("[" + strings.TrimSuffix(strings.Repeat(`{"number":1},`, 100), ",") + "]"))
			return
		}
		_, _ = w.Write([]byte(`[{"number":2}]`))
	}))
	t.Cleanup(srv.Close)
	paged, _ := newTestClient(t, srv, nil)
	if all, err := paged.ListPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(1), publicationTestRepo, "x"); err != nil || len(all) != 101 || all[100].Number != 2 {
		t.Fatalf("two pages = %d, %v", len(all), err)
	}
	badAuthor, _ := publicationTestClient(t, http.StatusOK, `{"total_commits":1,"commits":[{"sha":"a","author":3}]}`)
	if _, err := badAuthor.CompareCommitsWithAuthors(context.Background(), forge.FromGitHubInstallationID(1), publicationTestRepo, "main", "h"); err == nil {
		t.Fatal("a malformed author was accepted")
	}
}

func TestPublicationReads_Errors(t *testing.T) {
	ctx, scope := context.Background(), forge.FromGitHubInstallationID(1)
	both := func(c *Client, s forge.CredentialScope, r RepoRef) []error {
		_, a := c.CompareCommitsWithAuthors(ctx, s, r, "main", "h")
		_, b := c.ListPullRequestsByHead(ctx, s, r, "x")
		return []error{a, b}
	}
	missing, _ := publicationTestClient(t, http.StatusNotFound, "{}")
	for _, err := range both(missing, scope, publicationTestRepo) {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("404 = %v", err)
		}
	}
	garbled, _ := publicationTestClient(t, http.StatusOK, "nope")
	unreachable := &Client{BaseURL: "http://127.0.0.1:1", Tokens: garbled.Tokens, HTTP: garbled.HTTP}
	var errs []error
	errs = append(errs, both(garbled, scope, publicationTestRepo)...)
	errs = append(errs, both(unreachable, scope, publicationTestRepo)...)
	errs = append(errs, both(garbled, scope, RepoRef{})...)
	errs = append(errs, both(garbled, forge.FromRef("gitlab:5"), publicationTestRepo)...)
	errs = append(errs, both(&Client{}, scope, publicationTestRepo)...)
	_, e1 := garbled.CompareCommitsWithAuthors(ctx, scope, publicationTestRepo, "", "h")
	_, e2 := garbled.ListPullRequestsByHead(ctx, scope, publicationTestRepo, "")
	for i, err := range append(errs, e1, e2) {
		if err == nil {
			t.Fatalf("case %d returned no error", i)
		}
	}
}

func TestGetAccount(t *testing.T) {
	c, _ := publicationTestClient(t, http.StatusOK, `{"login":"Alice","id":7,"type":"User"}`)
	got, err := c.GetAccount(context.Background(), forge.FromGitHubInstallationID(1), "alice")
	if err != nil || *got != (CompareAccount{Login: "Alice", ID: 7, Type: "User"}) {
		t.Fatalf("account = %+v, %v", got, err)
	}
	if _, err := c.GetAccount(context.Background(), forge.FromGitHubInstallationID(1), ""); err == nil {
		t.Fatal("an empty login was read")
	}
	missing, _ := publicationTestClient(t, http.StatusNotFound, `{}`)
	if _, err := missing.GetAccount(context.Background(), forge.FromGitHubInstallationID(1), "alice"); err == nil {
		t.Fatal("a missing account was accepted")
	}
}
