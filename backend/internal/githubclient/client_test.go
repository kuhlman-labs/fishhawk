package githubclient

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// stubTokens is a minimal TokenProvider for tests that doesn't
// touch GitHub for token issuance. Returns a canned token, or
// errs deterministically.
type stubTokens struct {
	token string
	err   error

	// installationCalled records the most recent installationID
	// passed to Token(). Tests assert it matches expectations.
	installationCalled int64
}

func (s *stubTokens) Token(_ context.Context, installationID int64) (string, error) {
	s.installationCalled = installationID
	if s.err != nil {
		return "", s.err
	}
	return s.token, nil
}

// fakeGitHub stands in for api.github.com. Tests configure paths
// + responses via fields; the server captures the last request so
// assertions can verify wiring.
type fakeGitHub struct {
	getFileStatus int
	getFileBody   string

	dispatchStatus int
	dispatchBody   string

	getIssueStatus int
	getIssueBody   string

	listIssueCommentsStatus int
	// listIssueCommentsPages holds one JSON body per page; the handler
	// serves them in order and advertises a rel="next" Link to itself
	// until the last page, so a multi-page case proves pagination
	// accumulates. listIssueCommentsHits counts requests served.
	listIssueCommentsPages []string
	listIssueCommentsHits  int

	createCheckRunStatus int
	createCheckRunBody   string

	createIssueCommentStatus int
	createIssueCommentBody   string

	createReviewStatus int
	createReviewBody   string

	updateIssueCommentStatus int
	updateIssueCommentBody   string

	listReactionsStatus int
	listReactionsBody   string

	getWorkflowRunStatus int
	getWorkflowRunBody   string

	listWorkflowRunsStatus int
	listWorkflowRunsBody   string

	getBranchProtectionStatus int
	getBranchProtectionBody   string

	listRulesetsStatus int
	listRulesetsBody   string

	// getRepoStatus / getRepoDefaultBranch answer GET /repos/{owner}/{repo},
	// the default-branch read ListRulesetRequiredChecks resolves through
	// (#4660). hitsMu guards the request counters below.
	getRepoStatus        int
	getRepoDefaultBranch string
	hitsMu               sync.Mutex
	getRepoHits          int
	listRulesetsHits     int

	getRulesetStatus int
	getRulesetBody   map[int64]string

	getPullRequestStatus int
	getPullRequestBody   string

	createPullRequestStatus int
	createPullRequestBody   string

	closePullRequestStatus int
	closePullRequestBody   string

	listPullsStatus int
	listPullsBody   string

	mergePullStatus int
	mergePullBody   string

	graphqlStatus int
	graphqlBody   string

	getInstallationStatus int
	getInstallationBody   string

	getAppStatus int
	getAppBody   string

	getUserStatus int
	getUserBody   string

	gotAuth        string
	gotPath        string
	gotQuery       string
	gotMethod      string
	gotAcceptHdr   string
	gotAPIVersion  string
	gotContentType string
	gotBody        []byte
}

func newFakeGitHub(t *testing.T) (*fakeGitHub, *httptest.Server) {
	t.Helper()
	fg := &fakeGitHub{
		getFileStatus:             http.StatusOK,
		dispatchStatus:            http.StatusNoContent,
		getIssueStatus:            http.StatusOK,
		listIssueCommentsStatus:   http.StatusOK,
		createCheckRunStatus:      http.StatusCreated,
		createCheckRunBody:        `{"id":987654,"html_url":"https://github.com/x/y/runs/987654"}`,
		createIssueCommentStatus:  http.StatusCreated,
		createIssueCommentBody:    `{"id":11111}`,
		createReviewStatus:        http.StatusOK,
		createReviewBody:          `{"id":424242,"html_url":"https://github.com/x/y/pull/7#pullrequestreview-424242"}`,
		updateIssueCommentStatus:  http.StatusOK,
		updateIssueCommentBody:    `{"id":11111,"body":"edited body","html_url":"https://github.com/x/y/issues/17#issuecomment-11111"}`,
		listReactionsStatus:       http.StatusOK,
		listReactionsBody:         `[]`,
		getWorkflowRunStatus:      http.StatusOK,
		getWorkflowRunBody:        `{"id":987654321,"html_url":"https://github.com/x/y/actions/runs/987654321","conclusion":"failure","status":"completed","event":"workflow_dispatch","head_branch":"main","head_sha":"abc","inputs":{"stage_id":"22222222-2222-2222-2222-222222222222","run_id":"11111111-1111-1111-1111-111111111111"}}`,
		getBranchProtectionStatus: http.StatusOK,
		getBranchProtectionBody:   `{"required_status_checks":{"contexts":["ci/build","lint"]}}`,
		listRulesetsStatus:        http.StatusOK,
		getRepoStatus:             http.StatusOK,
		getRepoDefaultBranch:      "main",
		listRulesetsBody:          `[]`,
		getRulesetStatus:          http.StatusOK,
		getRulesetBody:            map[int64]string{},
		getPullRequestStatus:      http.StatusOK,
		getPullRequestBody:        `{"number":42,"node_id":"PR_kwDOABcDEf","state":"open","merged":false,"head":{"sha":"abc123"}}`,
		createPullRequestStatus:   http.StatusCreated,
		createPullRequestBody:     `{"number":99,"node_id":"PR_kwDOABcZ99","state":"open","html_url":"https://github.com/x/y/pull/99","head":{"sha":"def456"}}`,
		closePullRequestStatus:    http.StatusOK,
		closePullRequestBody:      `{"number":42,"node_id":"PR_kwDOABcDEf","state":"closed","head":{"sha":"abc123"}}`,
		listPullsStatus:           http.StatusOK,
		listPullsBody:             `[]`,
		mergePullStatus:           http.StatusOK,
		mergePullBody:             `{"sha":"deadbeef","merged":true,"message":"Pull Request successfully merged"}`,
		graphqlStatus:             http.StatusOK,
		graphqlBody:               `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":42,"url":"https://github.com/x/y/pull/42","state":"OPEN"}}}}`,
		getInstallationStatus:     http.StatusOK,
		getInstallationBody:       `{"id":12345,"app_id":1}`,
		getAppStatus:              http.StatusOK,
		getAppBody:                `{"slug":"fishhawk","name":"Fishhawk"}`,
		getUserStatus:             http.StatusOK,
		getUserBody:               `{"id":41898282,"login":"fishhawk[bot]"}`,
	}
	mux := http.NewServeMux()

	// Capture every request that lands.
	capture := func(r *http.Request) {
		fg.gotAuth = r.Header.Get("Authorization")
		fg.gotPath = r.URL.Path
		fg.gotQuery = r.URL.RawQuery
		fg.gotMethod = r.Method
		fg.gotAcceptHdr = r.Header.Get("Accept")
		fg.gotAPIVersion = r.Header.Get("X-GitHub-Api-Version")
		fg.gotContentType = r.Header.Get("Content-Type")
		fg.gotBody, _ = io.ReadAll(r.Body)
	}

	mux.HandleFunc("GET /repos/{owner}/{repo}/contents/", func(w http.ResponseWriter, r *http.Request) {
		capture(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fg.getFileStatus)
		if fg.getFileBody != "" {
			_, _ = io.WriteString(w, fg.getFileBody)
		}
	})

	mux.HandleFunc("POST /repos/{owner}/{repo}/actions/workflows/{file}/dispatches",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.WriteHeader(fg.dispatchStatus)
			if fg.dispatchBody != "" {
				_, _ = io.WriteString(w, fg.dispatchBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getIssueStatus)
			if fg.getIssueBody != "" {
				_, _ = io.WriteString(w, fg.getIssueBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}/comments",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			if fg.listIssueCommentsStatus != http.StatusOK {
				w.WriteHeader(fg.listIssueCommentsStatus)
				if len(fg.listIssueCommentsPages) > 0 {
					_, _ = io.WriteString(w, fg.listIssueCommentsPages[0])
				}
				return
			}
			idx := fg.listIssueCommentsHits
			fg.listIssueCommentsHits++
			if idx >= len(fg.listIssueCommentsPages) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "[]")
				return
			}
			if idx+1 < len(fg.listIssueCommentsPages) {
				next := "http://" + r.Host + r.URL.Path + "?page=" + strconv.Itoa(idx+2)
				w.Header().Set("Link", "<"+next+`>; rel="next"`)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, fg.listIssueCommentsPages[idx])
		})

	mux.HandleFunc("POST /repos/{owner}/{repo}/check-runs",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.createCheckRunStatus)
			if fg.createCheckRunBody != "" {
				_, _ = io.WriteString(w, fg.createCheckRunBody)
			}
		})

	mux.HandleFunc("POST /repos/{owner}/{repo}/issues/{number}/comments",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.createIssueCommentStatus)
			if fg.createIssueCommentBody != "" {
				_, _ = io.WriteString(w, fg.createIssueCommentBody)
			}
		})

	mux.HandleFunc("PATCH /repos/{owner}/{repo}/issues/comments/{comment_id}",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.updateIssueCommentStatus)
			if fg.updateIssueCommentBody != "" {
				_, _ = io.WriteString(w, fg.updateIssueCommentBody)
			}
		})

	mux.HandleFunc("POST /repos/{owner}/{repo}/pulls/{number}/reviews",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.createReviewStatus)
			if fg.createReviewBody != "" {
				_, _ = io.WriteString(w, fg.createReviewBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs/{run_id}",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getWorkflowRunStatus)
			if fg.getWorkflowRunBody != "" {
				_, _ = io.WriteString(w, fg.getWorkflowRunBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			status := fg.listWorkflowRunsStatus
			if status == 0 {
				status = http.StatusOK
			}
			w.WriteHeader(status)
			body := fg.listWorkflowRunsBody
			if body == "" {
				body = `{"workflow_runs":[]}`
			}
			_, _ = io.WriteString(w, body)
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/branches/{branch}/protection",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getBranchProtectionStatus)
			if fg.getBranchProtectionBody != "" {
				_, _ = io.WriteString(w, fg.getBranchProtectionBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}",
		func(w http.ResponseWriter, _ *http.Request) {
			fg.hitsMu.Lock()
			fg.getRepoHits++
			fg.hitsMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getRepoStatus)
			_, _ = fmt.Fprintf(w, `{"default_branch":%q}`, fg.getRepoDefaultBranch)
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/rulesets",
		func(w http.ResponseWriter, r *http.Request) {
			fg.hitsMu.Lock()
			fg.listRulesetsHits++
			fg.hitsMu.Unlock()
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.listRulesetsStatus)
			if fg.listRulesetsBody != "" {
				_, _ = io.WriteString(w, fg.listRulesetsBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/rulesets/{id}",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
			body, ok := fg.getRulesetBody[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(fg.getRulesetStatus)
			_, _ = io.WriteString(w, body)
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getPullRequestStatus)
			if fg.getPullRequestBody != "" {
				_, _ = io.WriteString(w, fg.getPullRequestBody)
			}
		})

	mux.HandleFunc("POST /repos/{owner}/{repo}/pulls",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.createPullRequestStatus)
			if fg.createPullRequestBody != "" {
				_, _ = io.WriteString(w, fg.createPullRequestBody)
			}
		})

	mux.HandleFunc("PATCH /repos/{owner}/{repo}/pulls/{number}",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.closePullRequestStatus)
			if fg.closePullRequestBody != "" {
				_, _ = io.WriteString(w, fg.closePullRequestBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.listPullsStatus)
			if fg.listPullsBody != "" {
				_, _ = io.WriteString(w, fg.listPullsBody)
			}
		})

	mux.HandleFunc("PUT /repos/{owner}/{repo}/pulls/{number}/merge",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.mergePullStatus)
			if fg.mergePullBody != "" {
				_, _ = io.WriteString(w, fg.mergePullBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/comments/{id}/reactions",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.listReactionsStatus)
			if fg.listReactionsBody != "" {
				_, _ = io.WriteString(w, fg.listReactionsBody)
			}
		})

	mux.HandleFunc("POST /graphql",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.graphqlStatus)
			if fg.graphqlBody != "" {
				_, _ = io.WriteString(w, fg.graphqlBody)
			}
		})

	mux.HandleFunc("GET /app",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getAppStatus)
			if fg.getAppBody != "" {
				_, _ = io.WriteString(w, fg.getAppBody)
			}
		})

	mux.HandleFunc("GET /users/{login}",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getUserStatus)
			if fg.getUserBody != "" {
				_, _ = io.WriteString(w, fg.getUserBody)
			}
		})

	mux.HandleFunc("GET /repos/{owner}/{repo}/installation",
		func(w http.ResponseWriter, r *http.Request) {
			capture(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fg.getInstallationStatus)
			if fg.getInstallationBody != "" {
				_, _ = io.WriteString(w, fg.getInstallationBody)
			}
		})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fg, srv
}

// Build a Client wired to fg/srv with stub tokens.
func newTestClient(t *testing.T, srv *httptest.Server, tokenErr error) (*Client, *stubTokens) {
	t.Helper()
	stub := &stubTokens{token: "ghs_canned_token", err: tokenErr}
	return &Client{
		BaseURL: srv.URL,
		Tokens:  stub,
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "ghs_app_jwt", nil },
	}, stub
}

func TestGetFile_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	content := []byte("workflows:\n  feature_change:\n    description: test\n")
	encoded := base64.StdEncoding.EncodeToString(content)
	// GitHub wraps base64 at 60 chars; insert an escaped newline
	// (JSON's \n) so the parsed string carries a literal newline
	// the unwrap path then strips.
	wrapped := encoded[:30] + `\n` + encoded[30:]
	fg.getFileBody = `{"path":".fishhawk/workflows.yaml","sha":"abc123","content":"` +
		wrapped + `","encoding":"base64","type":"file"}`

	c, stub := newTestClient(t, srv, nil)
	got, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"},
		".fishhawk/workflows.yaml", "main")
	if err != nil {
		t.Fatalf("GetFile: %v", err)
	}
	if !bytes.Equal(got.Content, content) {
		t.Errorf("Content = %q, want %q", got.Content, content)
	}
	if got.SHA != "abc123" {
		t.Errorf("SHA = %q", got.SHA)
	}
	if got.Path != ".fishhawk/workflows.yaml" {
		t.Errorf("Path = %q", got.Path)
	}

	// Wiring assertions.
	if stub.installationCalled != 42 {
		t.Errorf("installation = %d, want 42", stub.installationCalled)
	}
	if fg.gotAuth != "Bearer ghs_canned_token" {
		t.Errorf("Authorization = %q", fg.gotAuth)
	}
	if fg.gotAcceptHdr != "application/vnd.github+json" {
		t.Errorf("Accept = %q", fg.gotAcceptHdr)
	}
	if fg.gotAPIVersion != "2022-11-28" {
		t.Errorf("X-GitHub-Api-Version = %q", fg.gotAPIVersion)
	}
	if !strings.Contains(fg.gotPath, "/contents/.fishhawk/workflows.yaml") {
		t.Errorf("path = %q", fg.gotPath)
	}
	if fg.gotQuery != "ref=main" {
		t.Errorf("query = %q, want ref=main", fg.gotQuery)
	}
}

func TestGetFile_NoRefOmitsQuery(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileBody = `{"path":"x","sha":"a","content":"YQ==","encoding":"base64","type":"file"}`
	c, _ := newTestClient(t, srv, nil)
	if _, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", ""); err != nil {
		t.Fatal(err)
	}
	if fg.gotQuery != "" {
		t.Errorf("query = %q, want empty when ref is empty", fg.gotQuery)
	}
}

func TestGetFile_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileStatus = http.StatusNotFound
	fg.getFileBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestGetFile_Forbidden(t *testing.T) {
	cases := []int{http.StatusUnauthorized, http.StatusForbidden}
	for _, status := range cases {
		t.Run(http.StatusText(status), func(t *testing.T) {
			fg, srv := newFakeGitHub(t)
			fg.getFileStatus = status
			c, _ := newTestClient(t, srv, nil)
			_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
			if !errors.Is(err, ErrForbidden) {
				t.Errorf("err = %v, want ErrForbidden", err)
			}
		})
	}
}

func TestGetFile_OtherStatus(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileStatus = http.StatusInternalServerError
	fg.getFileBody = `{"message":"upstream timeout"}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("err = %v, want contains 500", err)
	}
}

func TestGetFile_NotAFile(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileBody = `{"path":"x","sha":"a","content":"","encoding":"none","type":"dir"}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
	if err == nil || !strings.Contains(err.Error(), `"dir"`) {
		t.Errorf("err = %v, want dir-not-file error", err)
	}
}

func TestGetFile_BadEncoding(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileBody = `{"path":"x","sha":"a","content":"raw","encoding":"utf-8","type":"file"}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
	if err == nil || !strings.Contains(err.Error(), "encoding") {
		t.Errorf("err = %v, want encoding error", err)
	}
}

// TestGetFile_TooLargeToInline pins GetFile's behaviour on GitHub's
// documented response for a 1-100 MB file: 200 with type "file", encoding
// "none" and an EMPTY content. GetFile must return an error that is NOT
// ErrNotFound, so the permission-drift check maps it to a fetch_failed
// unevaluable concern rather than reading the file as absent (#3935) — an
// empty decoded body with a nil error would silently evaluate a too-large
// surface file as having no declarations.
//
// COUNTERFACTUAL (the `body.Encoding != "base64"` check in GetFile mutated
// to `false`): the empty content base64-decodes to zero bytes, so GetFile
// returns an empty FileContent and a nil error — this test goes RED,
// observed `err = <nil> (content ""), want a non-ErrNotFound error`.
func TestGetFile_TooLargeToInline(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileBody = `{"path":"big.yaml","sha":"a","size":52428800,"content":"","encoding":"none","type":"file"}`
	c, _ := newTestClient(t, srv, nil)
	got, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "big.yaml", "main")
	if err == nil {
		t.Fatalf("err = <nil> (content %q), want a non-ErrNotFound error", got.Content)
	}
	if errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want a non-ErrNotFound error (a too-large file exists; it is not absent)", err)
	}
	if !strings.Contains(err.Error(), `"none"`) {
		t.Errorf("err = %v, want it to name the unexpected encoding \"none\"", err)
	}
	if got != nil {
		t.Errorf("content = %+v, want nil on error", got)
	}
}

func TestGetFile_CorruptBase64(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileBody = `{"path":"x","sha":"a","content":"!!!!","encoding":"base64","type":"file"}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
	if err == nil || !strings.Contains(err.Error(), "decode content") {
		t.Errorf("err = %v, want decode error", err)
	}
}

func TestGetFile_TokenError(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, errors.New("no installation"))
	_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
	if err == nil || !strings.Contains(err.Error(), "no installation") {
		t.Errorf("err = %v, want token error wrapped", err)
	}
}

func TestGetFile_ValidationErrors(t *testing.T) {
	c := New(&stubTokens{})
	cases := []struct {
		name      string
		repo      RepoRef
		path      string
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, "x", "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, "x", "owner and name"},
		{"missing path", RepoRef{Owner: "x", Name: "y"}, "", "path required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.path, "main")
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestGetWorkflowSpec_DelegatesToCanonicalPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getFileBody = `{"path":".fishhawk/workflows.yaml","sha":"feedf00d","content":"YQ==","encoding":"base64","type":"file"}`
	c, _ := newTestClient(t, srv, nil)
	got, err := c.GetWorkflowSpec(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatal(err)
	}
	if got.SHA != "feedf00d" {
		t.Errorf("SHA = %q", got.SHA)
	}
	if !strings.Contains(fg.gotPath, ".fishhawk/workflows.yaml") {
		t.Errorf("path = %q, want canonical workflow path", fg.gotPath)
	}
}

func TestDispatchWorkflow_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	err := c.DispatchWorkflow(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"},
		"fishhawk.yml", "main", DispatchInputs{"run_id": "abc-123"})
	if err != nil {
		t.Fatalf("DispatchWorkflow: %v", err)
	}
	if fg.gotMethod != http.MethodPost {
		t.Errorf("method = %q", fg.gotMethod)
	}
	if !strings.Contains(fg.gotPath, "/actions/workflows/fishhawk.yml/dispatches") {
		t.Errorf("path = %q", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("Content-Type = %q", fg.gotContentType)
	}
	// Body shape: {"ref":"main","inputs":{"run_id":"abc-123"}}
	var body struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs"`
	}
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("body unmarshal: %v", err)
	}
	if body.Ref != "main" {
		t.Errorf("ref = %q", body.Ref)
	}
	if body.Inputs["run_id"] != "abc-123" {
		t.Errorf("inputs = %v", body.Inputs)
	}
}

func TestDispatchWorkflow_NoInputs(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	if err := c.DispatchWorkflow(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"},
		"fishhawk.yml", "main", nil); err != nil {
		t.Fatal(err)
	}
	// inputs should be omitted when nil.
	var body map[string]any
	_ = json.Unmarshal(fg.gotBody, &body)
	if _, present := body["inputs"]; present {
		t.Errorf("inputs key present when nil: %v", body)
	}
}

func TestDispatchWorkflow_Validation(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.dispatchStatus = http.StatusUnprocessableEntity
	fg.dispatchBody = `{"message":"No ref found"}`
	c, _ := newTestClient(t, srv, nil)
	err := c.DispatchWorkflow(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"},
		"fishhawk.yml", "no-such-branch", nil)
	if !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation", err)
	}
}

func TestDispatchWorkflow_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.dispatchStatus = http.StatusNotFound
	c, _ := newTestClient(t, srv, nil)
	err := c.DispatchWorkflow(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"},
		"missing.yml", "main", nil)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestDispatchWorkflow_ValidationErrors(t *testing.T) {
	c := New(&stubTokens{})
	cases := []struct {
		name      string
		repo      RepoRef
		file      string
		ref       string
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, "f.yml", "main", "owner and name"},
		{"missing file", RepoRef{Owner: "x", Name: "y"}, "", "main", "workflowFile"},
		{"missing ref", RepoRef{Owner: "x", Name: "y"}, "f.yml", "", "ref required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.DispatchWorkflow(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.file, tc.ref, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestDispatchWorkflow_TokenError(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, errors.New("install revoked"))
	err := c.DispatchWorkflow(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"},
		"f.yml", "main", nil)
	if err == nil || !strings.Contains(err.Error(), "install revoked") {
		t.Errorf("err = %v", err)
	}
}

func TestDispatchWorkflow_NilTokens(t *testing.T) {
	c := &Client{} // no Tokens
	err := c.DispatchWorkflow(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"},
		"f.yml", "main", nil)
	if err == nil || !strings.Contains(err.Error(), "TokenProvider") {
		t.Errorf("err = %v", err)
	}
}

func TestGetFile_NilTokens(t *testing.T) {
	c := &Client{}
	_, err := c.GetFile(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "x", "main")
	if err == nil || !strings.Contains(err.Error(), "TokenProvider") {
		t.Errorf("err = %v", err)
	}
}

func TestRepoRef_String(t *testing.T) {
	if got := (RepoRef{Owner: "x", Name: "y"}).String(); got != "x/y" {
		t.Errorf("String() = %q", got)
	}
}

func TestEscapePath_PreservesSlashes(t *testing.T) {
	if got := escapePath(".fishhawk/workflows.yaml"); got != ".fishhawk/workflows.yaml" {
		t.Errorf("escapePath = %q", got)
	}
	if got := escapePath("path with spaces/sub.yaml"); got != "path%20with%20spaces/sub.yaml" {
		t.Errorf("escapePath = %q", got)
	}
}

func TestNew_Defaults(t *testing.T) {
	c := New(&stubTokens{})
	if c.HTTP.Timeout != 30*time.Second {
		t.Errorf("Timeout = %v", c.HTTP.Timeout)
	}
	if c.BaseURL != "" {
		t.Errorf("BaseURL = %q, want empty", c.BaseURL)
	}
}

func TestEndpoint_DefaultsToGitHub(t *testing.T) {
	c := &Client{}
	if got := c.endpoint("/x"); got != DefaultBaseURL+"/x" {
		t.Errorf("endpoint = %q", got)
	}
}

func TestReadBriefBody(t *testing.T) {
	long := strings.Repeat("a", 1000)
	got := readBriefBody(strings.NewReader(long))
	if len(got) != 256 {
		t.Errorf("len = %d, want 256", len(got))
	}
	got2 := readBriefBody(strings.NewReader("  trim  "))
	if got2 != "trim" {
		t.Errorf("got = %q, want trim", got2)
	}
}

func TestGetIssue_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getIssueBody = `{"number":42,"title":"Add foo","body":"Body text","state":"open","html_url":"https://ghe.example/x/y/issues/42"}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.Number != 42 || got.Title != "Add foo" || got.Body != "Body text" || got.State != "open" {
		t.Errorf("decoded issue = %+v", got)
	}
	// html_url is decoded verbatim (E45.42 / #3347): the prompt handler
	// prefers the forge-reported browse URL over a fabricated one.
	if got.HTMLURL != "https://ghe.example/x/y/issues/42" {
		t.Errorf("HTMLURL = %q, want the payload's html_url", got.HTMLURL)
	}
	if fg.gotMethod != "GET" {
		t.Errorf("method = %q", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/issues/42" {
		t.Errorf("path = %q", fg.gotPath)
	}
	if fg.gotAuth != "Bearer ghs_canned_token" {
		t.Errorf("auth = %q", fg.gotAuth)
	}
}

// Keep the wire fragments literal to distinguish missing, null and wrong types
// across both issue methods and CollaboratorPermission.
type forgeUserCase struct {
	name, fields, login string
	id                  int64
}

var octocatUser = forgeUserCase{"octocat", `,"user":{"login":"octocat","id":583231}`, "octocat", 583231}

var malformedUsers = []forgeUserCase{
	{"user-absent", "", "", 0},
	{"user-null", `,"user":null`, "", 0},
	{"user-empty", `,"user":{}`, "", 0},
	{"user-number", `,"user":123`, "", 0},
	{"user-string", `,"user":"octocat"`, "", 0},
	{"user-array", `,"user":[]`, "", 0},
	{"login-absent", `,"user":{"id":583231}`, "", 583231},
	{"login-null", `,"user":{"login":null,"id":583231}`, "", 583231},
	{"login-number", `,"user":{"login":123,"id":583231}`, "", 583231},
	{"id-absent", `,"user":{"login":"octocat"}`, "octocat", 0},
	{"id-null", `,"user":{"login":"octocat","id":null}`, "octocat", 0},
	{"id-quoted", `,"user":{"login":"octocat","id":"583231"}`, "octocat", 0},
	{"id-zero", `,"user":{"login":"octocat","id":0}`, "octocat", 0},
	{"id-negative", `,"user":{"login":"octocat","id":-1}`, "octocat", 0},
	{"id-fraction", `,"user":{"login":"octocat","id":1.5}`, "octocat", 0},
	{"id-exponent", `,"user":{"login":"octocat","id":1e3}`, "octocat", 0},
	{"id-overflow", `,"user":{"login":"octocat","id":9223372036854775808}`, "octocat", 0},
}

func forgeResponseClient(t *testing.T, method, path, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method || r.URL.RequestURI() != path {
			t.Errorf("request = %s %s, want %s %s", r.Method, r.URL.RequestURI(), method, path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	return c
}

const validUpdatedAt = `,"updated_at":"2026-12-13T14:15:00.120+00:00"`

func TestGetIssue_DecodesUpdatedAtAndAuthor(t *testing.T) {
	checkIssueResponse(t, http.MethodGet, octocatUser, validUpdatedAt, "2026-12-13T14:15:00.120+00:00")
}

func TestUpdateIssue_DecodesUpdatedAtAndAuthor(t *testing.T) {
	checkIssueResponse(t, http.MethodPatch, octocatUser, validUpdatedAt, "2026-12-13T14:15:00.120+00:00")
}

func TestGetIssue_MalformedIdentityFieldsDoNotBreakReaders(t *testing.T) {
	checkMalformedIssueFields(t, http.MethodGet)
}

func TestUpdateIssue_MalformedIdentityFieldsDoNotBreak(t *testing.T) {
	checkMalformedIssueFields(t, http.MethodPatch)
}

func checkMalformedIssueFields(t *testing.T, method string) {
	t.Helper()
	for _, tc := range []struct{ name, field, want string }{
		{"invalid", `,"updated_at":"not-a-time"`, "not-a-time"},
		{"empty", `,"updated_at":""`, ""},
		{"absent", "", ""},
		{"null", `,"updated_at":null`, ""},
		{"number", `,"updated_at":123`, ""},
		{"boolean", `,"updated_at":true`, ""},
		{"array", `,"updated_at":[]`, ""},
		{"object", `,"updated_at":{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkIssueResponse(t, method, octocatUser, tc.field, tc.want)
		})
	}
	for _, user := range malformedUsers {
		t.Run(user.name, func(t *testing.T) {
			checkIssueResponse(t, method, user, validUpdatedAt, "2026-12-13T14:15:00.120+00:00")
		})
	}
}

func checkIssueResponse(t *testing.T, method string, user forgeUserCase, timestamp, wantRaw string) {
	t.Helper()
	const doc = " (see githubclient/README.md, Single issue responses)"
	body := `{"number":42,"title":"Title","body":"Text","state":"closed","state_reason":"completed",` +
		`"html_url":"https://example.com/x/y/issues/42","labels":[{"name":"one"},"two"]` + timestamp + user.fields + "}"
	c := forgeResponseClient(t, method, "/repos/x/y/issues/42", body)
	scope, repo := forge.FromGitHubInstallationID(7), RepoRef{Owner: "x", Name: "y"}
	var got *Issue
	var err error
	var wantURL string
	if method == http.MethodGet {
		wantURL = "https://example.com/x/y/issues/42"
		got, err = c.GetIssue(t.Context(), scope, repo, 42)
	} else {
		got, err = c.UpdateIssue(t.Context(), scope, repo, 42, UpdateIssueParams{Body: strPtr("Text")})
	}
	if err != nil {
		t.Fatalf("%s issue: %v"+doc, method, err)
	}
	if got.Number != 42 || got.Title != "Title" || got.Body != "Text" || got.State != "closed" ||
		got.StateReason != "completed" || got.HTMLURL != wantURL || !slices.Equal(got.Labels, []string{"one", "two"}) {
		t.Errorf("%s changed existing issue fields: %+v", method, got)
	}
	if got.AuthorLogin != user.login || got.AuthorID != user.id {
		t.Errorf("author = %q/%d, want %q/%d"+doc, got.AuthorLogin, got.AuthorID, user.login, user.id)
	}
	if got.UpdatedAt != wantRaw {
		t.Errorf("UpdatedAt = %q, want %q"+doc, got.UpdatedAt, wantRaw)
	}
	parsed, err := got.UpdatedAtTime()
	if timestamp == validUpdatedAt {
		want := time.Date(2026, 12, 13, 14, 15, 0, 120000000, time.UTC)
		if err != nil || !parsed.Equal(want) {
			t.Errorf("UpdatedAtTime = %v, %v, want %v"+doc, parsed, err, want)
		}
	} else if err == nil {
		t.Errorf("UpdatedAtTime(%q) succeeded, want error"+doc, wantRaw)
	}
}

// TestGetIssue_DecodesLabels is the #1616 label-decode pin: GitHub's REST
// issue payload carries `labels` as an array whose entries are label objects
// ({name,color,…}) or plain strings; GetIssue must decode BOTH forms into the
// bare names (the area-derivation path reads issue.Labels). The fixture mixes
// two object-form entries with one string-form entry.
func TestGetIssue_DecodesLabels(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getIssueBody = `{"number":42,"title":"[E22] epic","state":"open",` +
		`"labels":[{"name":"epic","color":"ededed"},{"name":"area:backend"},"autonomy:low"]}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if want := []string{"epic", "area:backend", "autonomy:low"}; strings.Join(got.Labels, ",") != strings.Join(want, ",") {
		t.Errorf("labels = %v, want %v (object + string forms)", got.Labels, want)
	}
}

// TestGetIssue_NoLabels pins the labelless issue to a nil Labels slice — the
// area-derivation path treats it as "no area to derive".
func TestGetIssue_NoLabels(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getIssueBody = `{"number":42,"title":"Add foo","state":"open"}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.Labels != nil {
		t.Errorf("labels = %v, want nil for a labelless issue", got.Labels)
	}
}

// TestGetIssue_DecodesStateReason is the #1558 pin: GitHub's REST issue
// payload carries `state_reason` (completed / not_planned / reopened) on a
// closed issue; the campaign run-less settle pass gates on
// State=="closed" AND StateReason=="completed". A closed-as-completed
// issue must decode both fields.
func TestGetIssue_DecodesStateReason(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getIssueBody = `{"number":42,"title":"done","state":"closed","state_reason":"completed"}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.State != "closed" || got.StateReason != "completed" {
		t.Errorf("state/state_reason = %q/%q, want closed/completed", got.State, got.StateReason)
	}
}

// TestGetIssue_NoStateReason pins a payload with no state_reason to an empty
// StateReason (an open issue, or an older payload) so the settle gate reads
// "not completed" for free.
func TestGetIssue_NoStateReason(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getIssueBody = `{"number":42,"title":"open","state":"open"}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.StateReason != "" {
		t.Errorf("state_reason = %q, want empty when absent", got.StateReason)
	}
}

func TestGetIssue_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getIssueStatus = http.StatusNotFound
	fg.getIssueBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 1)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestGetIssue_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	if _, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{}, 1); err == nil {
		t.Errorf("expected error for empty repo")
	}
	if _, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 0); err == nil {
		t.Errorf("expected error for zero issue number")
	}
	c2 := &Client{}
	if _, err := c2.GetIssue(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 1); err == nil {
		t.Errorf("expected error for missing TokenProvider")
	}
}

func TestGetIssue_DecodeError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getIssueBody = `not json`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetIssue(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 1)
	if err == nil {
		t.Fatalf("expected decode error")
	}
}

// --- ListIssueComments ---

func TestListIssueComments_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listIssueCommentsPages = []string{
		`[{"id":101,"user":{"login":"alice"},"body":"First.","created_at":"2026-05-01T10:00:00Z"},` +
			`{"id":102,"user":{"login":"bob"},"body":"Second.","created_at":"2026-05-01T11:00:00Z"}]`,
	}
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListIssueComments(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("ListIssueComments: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d comments, want 2: %+v", len(got), got)
	}
	if got[0] != (FetchedIssueComment{ID: 101, Author: "alice", Body: "First.", CreatedAt: "2026-05-01T10:00:00Z"}) {
		t.Errorf("comment[0] = %+v", got[0])
	}
	if got[1].Author != "bob" || got[1].Body != "Second." {
		t.Errorf("comment[1] = %+v", got[1])
	}
	if fg.gotMethod != "GET" {
		t.Errorf("method = %q", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/issues/42/comments" {
		t.Errorf("path = %q", fg.gotPath)
	}
}

func TestListIssueComments_Paginates(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listIssueCommentsPages = []string{
		`[{"user":{"login":"alice"},"body":"p1.","created_at":"2026-05-01T10:00:00Z"}]`,
		`[{"user":{"login":"bob"},"body":"p2.","created_at":"2026-05-01T11:00:00Z"}]`,
	}
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListIssueComments(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("ListIssueComments: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d comments, want 2 across pages: %+v", len(got), got)
	}
	if got[0].Author != "alice" || got[1].Author != "bob" {
		t.Errorf("pagination did not accumulate in order: %+v", got)
	}
	if fg.listIssueCommentsHits != 2 {
		t.Errorf("server served %d pages, want 2", fg.listIssueCommentsHits)
	}
}

func TestListIssueComments_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listIssueCommentsStatus = http.StatusNotFound
	fg.listIssueCommentsPages = []string{`{"message":"Not Found"}`}
	c, _ := newTestClient(t, srv, nil)

	_, err := c.ListIssueComments(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 1)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestListIssueComments_DecodeError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listIssueCommentsPages = []string{`not json`}
	c, _ := newTestClient(t, srv, nil)

	_, err := c.ListIssueComments(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 1)
	if err == nil {
		t.Fatalf("expected decode error")
	}
}

func TestListIssueComments_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	if _, err := c.ListIssueComments(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{}, 1); err == nil {
		t.Errorf("expected error for empty repo")
	}
	if _, err := c.ListIssueComments(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 0); err == nil {
		t.Errorf("expected error for zero issue number")
	}
	c2 := &Client{}
	if _, err := c2.ListIssueComments(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, 1); err == nil {
		t.Errorf("expected error for missing TokenProvider")
	}
}

// --- CreateCheckRun ---

func TestCreateCheckRun_Completed_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	got, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{
			Name:          "fishhawk_audit_complete",
			HeadSHA:       "abc123",
			Status:        CheckRunStatusCompleted,
			Conclusion:    CheckRunConclusionSuccess,
			DetailsURL:    "https://app.fishhawk.example.com/runs/RID",
			OutputSummary: "All rules passed.",
		})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	if got.ID != 987654 {
		t.Errorf("ID = %d, want 987654", got.ID)
	}
	if fg.gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/check-runs" {
		t.Errorf("path = %q, want /repos/x/y/check-runs", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("Content-Type = %q", fg.gotContentType)
	}

	var body map[string]any
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	if body["name"] != "fishhawk_audit_complete" {
		t.Errorf("name = %v", body["name"])
	}
	if body["head_sha"] != "abc123" {
		t.Errorf("head_sha = %v", body["head_sha"])
	}
	if body["status"] != "completed" {
		t.Errorf("status = %v", body["status"])
	}
	if body["conclusion"] != "success" {
		t.Errorf("conclusion = %v", body["conclusion"])
	}
	if body["details_url"] != "https://app.fishhawk.example.com/runs/RID" {
		t.Errorf("details_url = %v", body["details_url"])
	}
	output, ok := body["output"].(map[string]any)
	if !ok {
		t.Fatalf("output not a map: %v", body["output"])
	}
	if output["title"] != "fishhawk_audit_complete" {
		t.Errorf("output.title = %v (should default to name)", output["title"])
	}
	if output["summary"] != "All rules passed." {
		t.Errorf("output.summary = %v", output["summary"])
	}
}

func TestCreateCheckRun_InProgress_OmitsConclusion(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{
			Name:    "fishhawk_audit_complete",
			HeadSHA: "abc123",
			Status:  CheckRunStatusInProgress,
		})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	if _, present := body["conclusion"]; present {
		t.Errorf("conclusion should be absent for in_progress; got %v", body["conclusion"])
	}
}

// TestCreateCheckRun_SendsOutputText is the WIRE hop for E64.59 / #3190: it
// drives the REAL marshalled request body through the httptest server and reads
// output.text out of it, so a rename or re-nesting of the JSON key fails HERE
// rather than silently dropping the audit-complete missing list on the way to
// GitHub. Counterfactual: deleting the body["output"]["text"] assignment in
// CreateCheckRun makes this RED.
func TestCreateCheckRun_SendsOutputText(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	const text = "- **stage_not_terminal** — acceptance stage 88538e1a was re-opened by a fix-up push\n"
	_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{
			Name:          "fishhawk_audit_complete",
			HeadSHA:       "abc123",
			Status:        CheckRunStatusInProgress,
			OutputTitle:   "fishhawk_audit_complete",
			OutputSummary: "Audit chain is still being assembled.",
			OutputText:    text,
		})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	output, ok := body["output"].(map[string]any)
	if !ok {
		t.Fatalf("output not a map: %v", body["output"])
	}
	if output["text"] != text {
		t.Errorf("output.text = %v, want %q", output["text"], text)
	}
	// GitHub requires title + summary whenever `output` is present.
	if output["title"] == "" || output["summary"] == "" {
		t.Errorf("output must still carry title+summary: %v", output)
	}
}

// TestCreateCheckRun_OutputTextOnly_DefaultsTitle pins that OutputText ALONE is
// enough to emit `output`, and that the title still defaults to the check name —
// so a caller that sets only text cannot produce a request missing a required
// member.
func TestCreateCheckRun_OutputTextOnly_DefaultsTitle(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{
			Name:       "fishhawk_audit_complete",
			HeadSHA:    "abc123",
			Status:     CheckRunStatusInProgress,
			OutputText: "body only",
		})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	output, ok := body["output"].(map[string]any)
	if !ok {
		t.Fatalf("output not a map: %v", body["output"])
	}
	if output["title"] != "fishhawk_audit_complete" {
		t.Errorf("output.title = %v (should default to name)", output["title"])
	}
	if output["text"] != "body only" {
		t.Errorf("output.text = %v", output["text"])
	}
}

// TestCreateCheckRun_NoOutputFields_OmitsOutput pins the no-regression side: a
// params carrying NO output fields at all must send no `output` member.
func TestCreateCheckRun_NoOutputFields_OmitsOutput(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{Name: "n", HeadSHA: "abc123", Status: CheckRunStatusInProgress})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	if _, present := body["output"]; present {
		t.Errorf("output should be absent when no output field is set; got %v", body["output"])
	}
}

func TestCreateCheckRun_RejectsCompletedWithoutConclusion(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{
			Name:    "fishhawk_audit_complete",
			HeadSHA: "abc123",
			Status:  CheckRunStatusCompleted,
		})
	if err == nil || !strings.Contains(err.Error(), "conclusion required") {
		t.Errorf("err = %v, want conclusion-required error", err)
	}
}

func TestCreateCheckRun_RejectsConclusionWithoutCompleted(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{
			Name:       "fishhawk_audit_complete",
			HeadSHA:    "abc123",
			Status:     CheckRunStatusInProgress,
			Conclusion: CheckRunConclusionSuccess,
		})
	if err == nil || !strings.Contains(err.Error(), "conclusion only allowed") {
		t.Errorf("err = %v, want conclusion-only-allowed error", err)
	}
}

func TestCreateReview_Comment_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	got, err := c.CreateReview(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7,
		CreateReviewParams{
			Body:  "Advisory review by claude-opus-4-8.",
			Event: "COMMENT",
		})
	if err != nil {
		t.Fatalf("CreateReview: %v", err)
	}
	if got.ID != 424242 {
		t.Errorf("ID = %d, want 424242", got.ID)
	}
	if got.HTMLURL != "https://github.com/x/y/pull/7#pullrequestreview-424242" {
		t.Errorf("HTMLURL = %q", got.HTMLURL)
	}
	if fg.gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/pulls/7/reviews" {
		t.Errorf("path = %q, want /repos/x/y/pulls/7/reviews", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("Content-Type = %q", fg.gotContentType)
	}

	var body map[string]any
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("body decode: %v", err)
	}
	if body["event"] != "COMMENT" {
		t.Errorf("event = %v, want COMMENT", body["event"])
	}
	if body["body"] != "Advisory review by claude-opus-4-8." {
		t.Errorf("body = %v", body["body"])
	}
}

func TestCreateReview_StatusMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"not found", http.StatusNotFound, ErrNotFound},
		{"validation", http.StatusUnprocessableEntity, ErrValidation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg, srv := newFakeGitHub(t)
			fg.createReviewStatus = tc.status
			fg.createReviewBody = `{"message":"nope"}`
			c, _ := newTestClient(t, srv, nil)
			_, err := c.CreateReview(context.Background(), forge.FromGitHubInstallationID(42),
				RepoRef{Owner: "x", Name: "y"}, 7,
				CreateReviewParams{Body: "b", Event: "COMMENT"})
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestCreateReview_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name    string
		repo    RepoRef
		pr      int
		params  CreateReviewParams
		wantMsg string
	}{
		{"no owner", RepoRef{Name: "y"}, 7, CreateReviewParams{Event: "COMMENT"}, "owner and name required"},
		{"zero pr", RepoRef{Owner: "x", Name: "y"}, 0, CreateReviewParams{Event: "COMMENT"}, "pr number must be > 0"},
		{"empty event", RepoRef{Owner: "x", Name: "y"}, 7, CreateReviewParams{Body: "b"}, "review event required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.CreateReview(context.Background(), forge.FromGitHubInstallationID(42), tc.repo, tc.pr, tc.params)
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("err = %v, want containing %q", err, tc.wantMsg)
			}
		})
	}
}

func TestCreateCheckRun_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		params    CreateCheckRunParams
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, CreateCheckRunParams{Name: "n", HeadSHA: "s", Status: CheckRunStatusInProgress}, "owner and name"},
		{"missing name", RepoRef{Owner: "x", Name: "y"}, CreateCheckRunParams{HeadSHA: "s", Status: CheckRunStatusInProgress}, "name required"},
		{"missing head_sha", RepoRef{Owner: "x", Name: "y"}, CreateCheckRunParams{Name: "n", Status: CheckRunStatusInProgress}, "head_sha required"},
		{"missing status", RepoRef{Owner: "x", Name: "y"}, CreateCheckRunParams{Name: "n", HeadSHA: "s"}, "status required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.params)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestCreateCheckRun_GitHubError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.createCheckRunStatus = http.StatusForbidden
	fg.createCheckRunBody = `{"message":"Resource not accessible by integration"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreateCheckRun(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"},
		CreateCheckRunParams{
			Name:    "fishhawk_audit_complete",
			HeadSHA: "abc",
			Status:  CheckRunStatusInProgress,
		})
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

// --- CreateIssueComment ---

func TestCreateIssueComment_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	got, err := c.CreateIssueComment(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 17, "Fishhawk picked this up.")
	if err != nil {
		t.Fatalf("CreateIssueComment: %v", err)
	}
	if fg.gotMethod != http.MethodPost {
		t.Errorf("method = %q want POST", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/issues/17/comments" {
		t.Errorf("path = %q", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("content-type = %q", fg.gotContentType)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["body"] != "Fishhawk picked this up." {
		t.Errorf("body = %q", body["body"])
	}
	// Caller can now read the created comment id back — used by the
	// sticky-status-comment flow (E20.2 / #328) and the plan-comment
	// update-on-change flow (E17.2 / #337). The fake server's
	// default body is `{"id":11111}`.
	if got == nil || got.ID != 11111 {
		t.Errorf("returned IssueComment = %+v, want id=11111", got)
	}
}

func TestCreateIssueComment_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		number    int
		body      string
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, 1, "x", "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, 1, "x", "owner and name"},
		{"zero number", RepoRef{Owner: "x", Name: "y"}, 0, "x", "issue number must be"},
		{"empty body", RepoRef{Owner: "x", Name: "y"}, 1, "", "body must be non-empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.CreateIssueComment(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.number, tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestCreateIssueComment_GitHubError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.createIssueCommentStatus = http.StatusForbidden
	fg.createIssueCommentBody = `{"message":"Resource not accessible by integration"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreateIssueComment(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 1, "hi")
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v want ErrForbidden", err)
	}
}

// --- UpdateIssueComment (E20.1 / #327, ADR-019) ---

func TestUpdateIssueComment_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	got, err := c.UpdateIssueComment(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 11111, "edited body")
	if err != nil {
		t.Fatalf("UpdateIssueComment: %v", err)
	}
	if fg.gotMethod != http.MethodPatch {
		t.Errorf("method = %q want PATCH", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/issues/comments/11111" {
		t.Errorf("path = %q", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("content-type = %q", fg.gotContentType)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if body["body"] != "edited body" {
		t.Errorf("request body[\"body\"] = %q", body["body"])
	}
	// Returned struct mirrors the PATCH response body so callers can
	// verify the edit landed (e.g., assert html_url matches the
	// original comment).
	if got == nil || got.ID != 11111 || got.Body != "edited body" ||
		got.HTMLURL != "https://github.com/x/y/issues/17#issuecomment-11111" {
		t.Errorf("returned IssueComment = %+v", got)
	}
}

func TestUpdateIssueComment_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		commentID int64
		body      string
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, 1, "x", "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, 1, "x", "owner and name"},
		{"zero comment id", RepoRef{Owner: "x", Name: "y"}, 0, "x", "comment id must be"},
		{"empty body", RepoRef{Owner: "x", Name: "y"}, 1, "", "body must be non-empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.UpdateIssueComment(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.commentID, tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestUpdateIssueComment_NotFound(t *testing.T) {
	// Operator deleted the comment between Create and Update. The
	// 404 maps to ErrNotFound so the caller (E20.2's NotifyStatusUpdate)
	// can fall back to creating a fresh comment.
	fg, srv := newFakeGitHub(t)
	fg.updateIssueCommentStatus = http.StatusNotFound
	fg.updateIssueCommentBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.UpdateIssueComment(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 9999, "edited")
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v want ErrNotFound", err)
	}
}

func TestUpdateIssueComment_Forbidden(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.updateIssueCommentStatus = http.StatusForbidden
	fg.updateIssueCommentBody = `{"message":"Resource not accessible by integration"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.UpdateIssueComment(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 1, "hi")
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v want ErrForbidden", err)
	}
}

// --- GetWorkflowRun ---

func TestGetWorkflowRun_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetWorkflowRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 987654321)
	if err != nil {
		t.Fatalf("GetWorkflowRun: %v", err)
	}
	if got.ID != 987654321 {
		t.Errorf("ID = %d want 987654321", got.ID)
	}
	if got.Conclusion != "failure" {
		t.Errorf("Conclusion = %q", got.Conclusion)
	}
	if got.Event != "workflow_dispatch" {
		t.Errorf("Event = %q", got.Event)
	}
	if got.Inputs["stage_id"] != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("Inputs.stage_id = %q", got.Inputs["stage_id"])
	}
	if fg.gotMethod != http.MethodGet {
		t.Errorf("method = %q want GET", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/actions/runs/987654321" {
		t.Errorf("path = %q", fg.gotPath)
	}
}

func TestGetWorkflowRun_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getWorkflowRunStatus = http.StatusNotFound
	fg.getWorkflowRunBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetWorkflowRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 987654321)
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v want ErrNotFound", err)
	}
}

func TestGetWorkflowRun_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		runID     int64
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, 1, "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, 1, "owner and name"},
		{"zero run id", RepoRef{Owner: "x", Name: "y"}, 0, "workflow run id must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.GetWorkflowRun(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.runID)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

const corrRunID = "11111111-1111-1111-1111-111111111111"
const corrStageID = "22222222-2222-2222-2222-222222222222"

func deployCorrelation() map[string]string {
	return map[string]string{"fishhawk_run_id": corrRunID, "fishhawk_stage_id": corrStageID}
}

// PRIMARY match: a listed run whose echoed inputs carry the exact correlation is
// resolved unambiguously even when other candidates share the branch.
func TestResolveDispatchedRun_CorrelationMatch(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listWorkflowRunsBody = `{"workflow_runs":[
		{"id":111,"html_url":"https://github.com/x/y/actions/runs/111","status":"queued","event":"workflow_dispatch","head_branch":"main","inputs":{"fishhawk_run_id":"other","fishhawk_stage_id":"other"}},
		{"id":222,"html_url":"https://github.com/x/y/actions/runs/222","status":"in_progress","event":"workflow_dispatch","head_branch":"main","inputs":{"fishhawk_run_id":"` + corrRunID + `","fishhawk_stage_id":"` + corrStageID + `"}}
	]}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main", deployCorrelation(), time.Time{})
	if err != nil {
		t.Fatalf("ResolveDispatchedRun: %v", err)
	}
	if got == nil || got.ID != 222 {
		t.Fatalf("resolved run = %+v, want id 222 (correlation match)", got)
	}
	// The request must filter by event=workflow_dispatch + branch.
	if !strings.Contains(fg.gotQuery, "event=workflow_dispatch") || !strings.Contains(fg.gotQuery, "branch=main") {
		t.Errorf("query = %q, want event + branch filters", fg.gotQuery)
	}
}

// FALLBACK single-match: no run echoes inputs, but exactly one candidate is on
// the branch+created window → safe to associate.
func TestResolveDispatchedRun_FallbackSingleCandidate(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listWorkflowRunsBody = `{"workflow_runs":[
		{"id":333,"html_url":"https://github.com/x/y/actions/runs/333","status":"queued","event":"workflow_dispatch","head_branch":"main"}
	]}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main", deployCorrelation(), time.Time{})
	if err != nil {
		t.Fatalf("ResolveDispatchedRun: %v", err)
	}
	if got == nil || got.ID != 333 {
		t.Fatalf("resolved run = %+v, want id 333 (single-candidate fallback)", got)
	}
}

// AMBIGUOUS (binding condition 1, #1386): multiple concurrent workflow_dispatch
// runs on the same branch with NO correlating inputs must resolve to (nil, nil)
// — never a guessed run. This is the no-mis-association assertion the operator
// condition specifically requires beyond the single-match fallback.
func TestResolveDispatchedRun_AmbiguousNoInputs_Indeterminate(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listWorkflowRunsBody = `{"workflow_runs":[
		{"id":444,"status":"queued","event":"workflow_dispatch","head_branch":"main"},
		{"id":555,"status":"queued","event":"workflow_dispatch","head_branch":"main"}
	]}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main", deployCorrelation(), time.Time{})
	if err != nil {
		t.Fatalf("ResolveDispatchedRun: %v", err)
	}
	if got != nil {
		t.Fatalf("resolved run = %+v, want nil (ambiguous, indeterminate — no mis-association)", got)
	}
}

// Some candidates carry inputs but none match the correlation → the dispatched
// run is not among the listed runs yet (eventual consistency); resolve to nil
// rather than fall back into the inputs-bearing crowd.
func TestResolveDispatchedRun_InputsPresentNoMatch_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listWorkflowRunsBody = `{"workflow_runs":[
		{"id":666,"status":"queued","event":"workflow_dispatch","head_branch":"main","inputs":{"fishhawk_run_id":"someone-else","fishhawk_stage_id":"x"}},
		{"id":777,"status":"queued","event":"workflow_dispatch","head_branch":"main"}
	]}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main", deployCorrelation(), time.Time{})
	if err != nil {
		t.Fatalf("ResolveDispatchedRun: %v", err)
	}
	if got != nil {
		t.Fatalf("resolved run = %+v, want nil (inputs present but none match)", got)
	}
}

// Empty list (no run has appeared yet) → (nil, nil), the retry-later signal.
func TestResolveDispatchedRun_EmptyList_NotFound(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	got, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main", deployCorrelation(), time.Now())
	if err != nil {
		t.Fatalf("ResolveDispatchedRun: %v", err)
	}
	if got != nil {
		t.Fatalf("resolved run = %+v, want nil (empty list)", got)
	}
}

// A hard API failure surfaces as a typed error, not a silent nil.
func TestResolveDispatchedRun_APIError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listWorkflowRunsStatus = http.StatusForbidden
	fg.listWorkflowRunsBody = `{"message":"Forbidden"}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main", deployCorrelation(), time.Time{})
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func TestResolveDispatchedRun_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name        string
		repo        RepoRef
		correlation map[string]string
		wantSubst   string
	}{
		{"missing owner", RepoRef{Name: "y"}, deployCorrelation(), "owner and name"},
		{"empty correlation", RepoRef{Owner: "x", Name: "y"}, nil, "correlation token required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, "main", tc.correlation, time.Time{})
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestResolveDispatchedRun_NilTokens(t *testing.T) {
	c := &Client{}
	_, err := c.ResolveDispatchedRun(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "main", deployCorrelation(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), "TokenProvider") {
		t.Errorf("err = %v", err)
	}
}

func TestGetBranchProtection_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getBranchProtectionBody = `{"required_status_checks":{"contexts":["ci/build","lint"],"checks":[{"context":"ci/build","app_id":1}]}}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetBranchProtection(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatalf("GetBranchProtection: %v", err)
	}
	wantContexts := []string{"ci/build", "lint"}
	if !slicesEq(got.RequiredStatusCheckContexts, wantContexts) {
		t.Errorf("contexts = %v, want %v", got.RequiredStatusCheckContexts, wantContexts)
	}

	if !strings.Contains(fg.gotPath, "/branches/main/protection") {
		t.Errorf("path = %q", fg.gotPath)
	}
	if fg.gotMethod != http.MethodGet {
		t.Errorf("method = %q", fg.gotMethod)
	}
	if fg.gotAuth != "Bearer ghs_canned_token" {
		t.Errorf("Authorization = %q", fg.gotAuth)
	}
}

func TestGetBranchProtection_EmptyContexts(t *testing.T) {
	// A branch with protection but no required_status_checks rule
	// returns 200 with the field absent / nil. The dispatcher should
	// fall through to rulesets, so the contract here is "empty
	// slice, no error" — distinct from "ErrNotFound, branch has no
	// protection at all".
	fg, srv := newFakeGitHub(t)
	fg.getBranchProtectionBody = `{}`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.GetBranchProtection(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatalf("GetBranchProtection: %v", err)
	}
	if len(got.RequiredStatusCheckContexts) != 0 {
		t.Errorf("contexts = %v, want empty", got.RequiredStatusCheckContexts)
	}
}

// TestGetBranchProtection_Strict pins the classic
// required_status_checks.strict decode the ADR-150 D1 depth clamp reads
// (#5645): true and false decode as sent, and an absent
// required_status_checks rule reads false.
func TestGetBranchProtection_Strict(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"strict true", `{"required_status_checks":{"strict":true,"contexts":["ci"]}}`, true},
		{"strict false", `{"required_status_checks":{"strict":false,"contexts":["ci"]}}`, false},
		{"no required_status_checks", `{"enforce_admins":{"enabled":true}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fg, srv := newFakeGitHub(t)
			fg.getBranchProtectionBody = tc.body
			c, _ := newTestClient(t, srv, nil)
			got, err := c.GetBranchProtection(context.Background(), forge.FromGitHubInstallationID(42),
				RepoRef{Owner: "x", Name: "y"}, "main")
			if err != nil {
				t.Fatalf("GetBranchProtection: %v", err)
			}
			if got.RequiredStatusChecksStrict != tc.want {
				t.Errorf("RequiredStatusChecksStrict = %v, want %v", got.RequiredStatusChecksStrict, tc.want)
			}
		})
	}
}

func TestGetBranchProtection_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getBranchProtectionStatus = http.StatusNotFound
	fg.getBranchProtectionBody = `{"message":"Branch not protected"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetBranchProtection(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestGetBranchProtection_Forbidden(t *testing.T) {
	// Missing administration:read scope (existing install pre-#252)
	// surfaces as 403. Maps to ErrForbidden so the dispatcher can
	// distinguish "no protection" (ErrNotFound, fall through) from
	// "missing scope" (ErrForbidden, refuse with a clear audit).
	fg, srv := newFakeGitHub(t)
	fg.getBranchProtectionStatus = http.StatusForbidden
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetBranchProtection(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func TestGetBranchProtection_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		branch    string
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, "main", "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, "main", "owner and name"},
		{"empty branch", RepoRef{Owner: "x", Name: "y"}, "", "branch is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.GetBranchProtection(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.branch)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestListRulesetRequiredChecks_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listRulesetsBody = `[
		{"id":1,"target":"branch","enforcement":"active"},
		{"id":2,"target":"tag","enforcement":"active"},
		{"id":3,"target":"branch","enforcement":"disabled"},
		{"id":4,"target":"branch","enforcement":"active"}
	]`
	fg.getRulesetBody = map[int64]string{
		1: `{"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"]}},"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"audit_complete"}]}}]}`,
		// 2 (tag) is filtered before fetch.
		// 3 (disabled) is filtered before fetch.
		4: `{"conditions":{"ref_name":{"include":["refs/heads/main","refs/heads/release/*"]}},"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"e2e"}]}},{"type":"deletion","parameters":null}]}`,
	}
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatalf("ListRulesetRequiredChecks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d (rulesets included), want 2: %+v", len(got), got)
	}
	if got[0].RulesetID != 1 || !slicesEq(got[0].Contexts, []string{"audit_complete"}) {
		t.Errorf("ruleset[0] = %+v", got[0])
	}
	if got[1].RulesetID != 4 || !slicesEq(got[1].Contexts, []string{"e2e"}) {
		t.Errorf("ruleset[1] = %+v", got[1])
	}
}

func TestListRulesetRequiredChecks_NoneApply(t *testing.T) {
	// Repo has rulesets but none target the branch / require status
	// checks. Expect (nil, nil) — dispatcher then falls through to
	// classic protection alone.
	fg, srv := newFakeGitHub(t)
	fg.listRulesetsBody = `[{"id":7,"target":"branch","enforcement":"active"}]`
	fg.getRulesetBody = map[int64]string{
		7: `{"conditions":{"ref_name":{"include":["refs/heads/release/*"]}},"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"e2e"}]}}]}`,
	}
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatalf("ListRulesetRequiredChecks: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got = %+v, want empty", got)
	}
}

func TestListRulesetRequiredChecks_NoRulesets(t *testing.T) {
	// Repo with no rulesets at all — list returns []. Result is
	// nil, nil; rulesets aren't an error condition.
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatalf("ListRulesetRequiredChecks: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got = %+v, want empty", got)
	}
}

func TestListRulesetRequiredChecks_Forbidden(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listRulesetsStatus = http.StatusForbidden
	c, _ := newTestClient(t, srv, nil)

	_, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func (fg *fakeGitHub) hits() (repo, rulesets int) {
	fg.hitsMu.Lock()
	defer fg.hitsMu.Unlock()
	return fg.getRepoHits, fg.listRulesetsHits
}

// TestListRulesetRequiredChecks_ResolvesDefaultBranchOnce pins R3 (#4660):
// the ruleset read resolves the default branch through the Client's SHARED
// resolver, so a second call inside the positive TTL reads GET /repos/x/y
// zero more times.
func TestListRulesetRequiredChecks_ResolvesDefaultBranchOnce(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	for i := 0; i < 2; i++ {
		if _, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
			RepoRef{Owner: "x", Name: "y"}, "main"); err != nil {
			t.Fatalf("ListRulesetRequiredChecks #%d: %v", i, err)
		}
	}
	repoHits, rulesetHits := fg.hits()
	if repoHits != 1 {
		t.Fatalf("GET /repos/x/y hits = %d, want 1 (the shared resolver caches the default branch)", repoHits)
	}
	if rulesetHits != 2 {
		t.Fatalf("ruleset list hits = %d, want 2", rulesetHits)
	}
}

// TestListRulesetRequiredChecks_MatchesForgeDefaultBranch: a repository
// whose forge default branch is `trunk` evaluates `~DEFAULT_BRANCH` as trunk
// — the ruleset applies to branch trunk and NOT to branch main.
func TestListRulesetRequiredChecks_MatchesForgeDefaultBranch(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getRepoDefaultBranch = "trunk"
	fg.listRulesetsBody = `[{"id":1,"target":"branch","enforcement":"active"}]`
	fg.getRulesetBody = map[int64]string{
		1: `{"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"]}},"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"audit_complete"}]}}]}`,
	}
	c, _ := newTestClient(t, srv, nil)
	repo := RepoRef{Owner: "acme", Name: "widgets"}

	got, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42), repo, "trunk")
	if err != nil {
		t.Fatalf("ListRulesetRequiredChecks(trunk): %v", err)
	}
	if len(got) != 1 || got[0].RulesetID != 1 {
		t.Fatalf("branch trunk: got %+v, want ruleset 1 (~DEFAULT_BRANCH = trunk)", got)
	}
	got, err = c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42), repo, "main")
	if err != nil {
		t.Fatalf("ListRulesetRequiredChecks(main): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("branch main: got %+v, want none (main is not the default branch)", got)
	}
}

// TestListRulesetRequiredChecks_UnresolvedRefuses: an unresolved default
// branch returns the typed refusal and issues NO ruleset request.
func TestListRulesetRequiredChecks_UnresolvedRefuses(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getRepoStatus = http.StatusNotFound
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if reason, ok := defaultbranch.ReasonOf(err); !ok || reason != defaultbranch.ReasonRepositoryNotVisible {
		t.Fatalf("err = %v, want an UnresolvedError with reason repository_not_visible", err)
	}
	if got != nil {
		t.Errorf("checks = %+v, want nil", got)
	}
	if _, rulesetHits := fg.hits(); rulesetHits != 0 {
		t.Fatalf("ruleset list hits = %d, want 0 (no ruleset read on an unresolved default branch)", rulesetHits)
	}
}

// TestListRulesetRequiredChecks_UnresolvedNegativeCached: a failed read is
// negative-cached. A 404 is used because the retry transport retries 5xx
// GETs, which would make the request count nondeterministic.
func TestListRulesetRequiredChecks_UnresolvedNegativeCached(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getRepoStatus = http.StatusNotFound
	c, _ := newTestClient(t, srv, nil)
	for i := 0; i < 2; i++ {
		_, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
			RepoRef{Owner: "x", Name: "y"}, "main")
		if _, ok := defaultbranch.ReasonOf(err); !ok {
			t.Fatalf("call %d: err = %v, want an UnresolvedError", i, err)
		}
	}
	if repoHits, _ := fg.hits(); repoHits != 1 {
		t.Fatalf("GET /repos/x/y hits = %d, want 1 (failure negative-cached)", repoHits)
	}
}

func TestClientDefaultBranches_SameInstance(t *testing.T) {
	c := &Client{}
	a := c.DefaultBranches()
	if a == nil {
		t.Fatal("DefaultBranches() = nil")
	}
	if b := c.DefaultBranches(); a != b {
		t.Fatalf("DefaultBranches() returned %p then %p, want the same instance", a, b)
	}
	if other := (&Client{}).DefaultBranches(); other == a {
		t.Fatal("two Clients share one resolver, want one per Client")
	}

	// A racing first build keeps ONE instance (run under -race).
	fresh := &Client{}
	got := make([]*defaultbranch.Resolver, 16)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = fresh.DefaultBranches()
		}(i)
	}
	wg.Wait()
	for i, r := range got {
		if r == nil || r != got[0] {
			t.Fatalf("concurrent DefaultBranches()[%d] = %p, want the single instance %p", i, r, got[0])
		}
	}
}

func TestRulesetMatchesBranch(t *testing.T) {
	cases := []struct {
		name          string
		include       []string
		exclude       []string
		branch        string
		defaultBranch string
		wantMatch     bool
		wantAuth      bool
	}{
		{"nil conditions matches all", nil, nil, "main", "main", true, true},
		{"~ALL include", []string{"~ALL"}, nil, "main", "main", true, true},
		// Main-default coverage is preserved (#2506 widens correctness,
		// it does not trade one default branch for another).
		{"~DEFAULT_BRANCH on main default", []string{"~DEFAULT_BRANCH"}, nil, "main", "main", true, true},
		// CONDITION 1(a): a repo defaulting to `master` with a
		// ~DEFAULT_BRANCH ruleset must match — this went to a
		// present-but-empty snapshot under the old hardcoded "main".
		{"~DEFAULT_BRANCH on master default", []string{"~DEFAULT_BRANCH"}, nil, "master", "master", true, true},
		// Understood-but-not-this-branch: ~DEFAULT_BRANCH names the
		// default, which is not the queried branch — no match, authoritative.
		{"~DEFAULT_BRANCH on non-default branch", []string{"~DEFAULT_BRANCH"}, nil, "develop", "main", false, true},
		{"refs/heads/<branch>", []string{"refs/heads/main"}, nil, "main", "main", true, true},
		{"plain branch name", []string{"main"}, nil, "main", "main", true, true},
		// A literal ref naming a DIFFERENT branch is understood: no
		// match, but authoritative — it definitely does not apply here.
		{"literal other branch is authoritative non-match", []string{"refs/heads/release"}, nil, "main", "main", false, true},
		// CONDITION 1(b): a glob we cannot evaluate poisons
		// authoritativeness so the capture leaves the snapshot NIL.
		{"unevaluatable glob include", []string{"refs/heads/release/*"}, nil, "main", "main", false, false},
		// CONDITION 1(b): an unknown ~TOKEN is likewise un-evaluatable.
		{"unknown tilde token", []string{"~SOMETHING_ELSE"}, nil, "main", "main", false, false},
		// A matched token wins even when an un-evaluatable sibling is
		// present: the ruleset applies, so nothing is hidden.
		{"match wins over unevaluatable sibling", []string{"refs/heads/main", "refs/heads/release/*"}, nil, "main", "main", true, true},
		{"empty include treated as all", []string{}, nil, "main", "main", true, true},
		{"exclude wins over include", []string{"~ALL"}, []string{"refs/heads/main"}, "main", "main", false, true},
		{"exclude ~DEFAULT_BRANCH on master default", []string{"~ALL"}, []string{"~DEFAULT_BRANCH"}, "master", "master", false, true},
	}
	type cond struct {
		RefName *struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"ref_name"`
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c *cond
			if tc.include != nil || tc.exclude != nil {
				c = &cond{RefName: &struct {
					Include []string `json:"include"`
					Exclude []string `json:"exclude"`
				}{Include: tc.include, Exclude: tc.exclude}}
			}
			gotMatch, gotAuth := rulesetMatchesBranch((*struct {
				RefName *struct {
					Include []string `json:"include"`
					Exclude []string `json:"exclude"`
				} `json:"ref_name"`
			})(c), tc.branch, tc.defaultBranch)
			if gotMatch != tc.wantMatch || gotAuth != tc.wantAuth {
				t.Errorf("rulesetMatchesBranch(%v, %q, %q) = (match=%v, auth=%v), want (match=%v, auth=%v)",
					tc, tc.branch, tc.defaultBranch, gotMatch, gotAuth, tc.wantMatch, tc.wantAuth)
			}
		})
	}
}

func slicesEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestEnableAutoMerge_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, MergeMethodSquash)
	if err != nil {
		t.Fatalf("EnableAutoMerge: %v", err)
	}
	// The capture only retains the LAST request — confirm the
	// graphql mutation hit the /graphql endpoint and carried the
	// node id from the prior REST lookup.
	if fg.gotPath != "/graphql" {
		t.Errorf("final path = %q, want /graphql", fg.gotPath)
	}
	if fg.gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", fg.gotMethod)
	}
	if !strings.Contains(string(fg.gotBody), `"id":"PR_kwDOABcDEf"`) {
		t.Errorf("graphql body missing PR node id:\n%s", fg.gotBody)
	}
	if !strings.Contains(string(fg.gotBody), `"method":"SQUASH"`) {
		t.Errorf("graphql body missing merge method:\n%s", fg.gotBody)
	}
	if !strings.Contains(string(fg.gotBody), "enablePullRequestAutoMerge") {
		t.Errorf("graphql body missing mutation name:\n%s", fg.gotBody)
	}
}

func TestEnableAutoMerge_DefaultsMethodToSquash(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	if err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, ""); err != nil {
		t.Fatalf("EnableAutoMerge: %v", err)
	}
	if !strings.Contains(string(fg.gotBody), `"method":"SQUASH"`) {
		t.Errorf("empty method should default to SQUASH:\n%s", fg.gotBody)
	}
}

func TestEnableAutoMerge_PRNotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getPullRequestStatus = http.StatusNotFound
	fg.getPullRequestBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)

	err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestEnableAutoMerge_GraphQLError_AsValidation(t *testing.T) {
	// GitHub returns 200 even for application-level errors
	// ("auto-merge is not enabled for this repository", "the
	// pull request is in a clean state already", etc.). Surface
	// those as ErrValidation so the orchestrator can audit + skip
	// retry rather than retry-storm.
	fg, srv := newFakeGitHub(t)
	fg.graphqlBody = `{"errors":[{"message":"Pull request is in clean status","type":"UNPROCESSABLE"}]}`
	c, _ := newTestClient(t, srv, nil)

	err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation", err)
	}
	if !strings.Contains(err.Error(), "Pull request is in clean status") {
		t.Errorf("err should surface graphql message: %v", err)
	}
	// The clean-status class ALSO wraps ErrPullRequestCleanStatus so the
	// operator merge path can fall back to a synchronous REST merge on it
	// (#1954), while still satisfying errors.Is(err, ErrValidation) above.
	if !errors.Is(err, ErrPullRequestCleanStatus) {
		t.Errorf("clean-status err should wrap ErrPullRequestCleanStatus, got %v", err)
	}
	// Mirrored negative: the clean-status class must NOT wrap the disjoint
	// unstable-status sentinel (E67.56 / #2717).
	if errors.Is(err, ErrPullRequestUnstableStatus) {
		t.Errorf("clean-status err must NOT wrap ErrPullRequestUnstableStatus, got %v", err)
	}
}

// TestEnableAutoMerge_UnstableGraphQLError_AsUnstableStatus feeds the VERBATIM
// production GraphQL message from run a152a0a5 ("Pull request Pull request is in
// unstable status", #2717) and asserts the multi-%w wrap: ErrValidation AND
// ErrPullRequestUnstableStatus, and NOT the disjoint clean-status sentinel. This
// is the counterfactual vehicle for the step-2 classification: deleting the
// unstable branch in client.go makes this test RED on the errors.Is assertion.
func TestEnableAutoMerge_UnstableGraphQLError_AsUnstableStatus(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.graphqlBody = `{"errors":[{"message":"Pull request Pull request is in unstable status","type":"UNPROCESSABLE"}]}`
	c, _ := newTestClient(t, srv, nil)

	err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation", err)
	}
	if !errors.Is(err, ErrPullRequestUnstableStatus) {
		t.Errorf("unstable-status err should wrap ErrPullRequestUnstableStatus, got %v", err)
	}
	// Disjoint from the clean-status class: the unstable message must NOT wrap
	// ErrPullRequestCleanStatus, so the merge REST fallback never fires on it.
	if errors.Is(err, ErrPullRequestCleanStatus) {
		t.Errorf("unstable-status err must NOT wrap ErrPullRequestCleanStatus, got %v", err)
	}
	if !strings.Contains(err.Error(), "unstable status") {
		t.Errorf("err should surface the graphql message: %v", err)
	}
}

// TestEnableAutoMerge_NonCleanGraphQLError_NotCleanStatus asserts a NON
// clean-status graphql rejection stays ErrValidation only — the clean-status
// sentinel must NOT be attached to an unrelated enable failure, so the merge
// fallback fires exclusively on the already-merge-ready case.
func TestEnableAutoMerge_NonCleanGraphQLError_NotCleanStatus(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.graphqlBody = `{"errors":[{"message":"Auto-merge is not allowed for this repository","type":"UNPROCESSABLE"}]}`
	c, _ := newTestClient(t, srv, nil)

	err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation", err)
	}
	if errors.Is(err, ErrPullRequestCleanStatus) {
		t.Errorf("non-clean-status err must NOT wrap ErrPullRequestCleanStatus, got %v", err)
	}
	// Nor the unstable-status sentinel: an unrelated enable failure wraps
	// neither of the two merge-precondition sentinels (E67.56 / #2717).
	if errors.Is(err, ErrPullRequestUnstableStatus) {
		t.Errorf("unrelated enable err must NOT wrap ErrPullRequestUnstableStatus, got %v", err)
	}
}

func TestMergePullRequest_HappyPath_SquashBody(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	if err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	if fg.gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/pulls/7/merge" {
		t.Errorf("path = %q, want /repos/x/y/pulls/7/merge", fg.gotPath)
	}
	// REST spells the strategy lower-case (distinct from the GraphQL enum).
	if !strings.Contains(string(fg.gotBody), `"merge_method":"squash"`) {
		t.Errorf("body missing lower-cased squash merge_method:\n%s", fg.gotBody)
	}
}

func TestMergePullRequest_DefaultsMethodToSquash(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	if err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, ""); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	if !strings.Contains(string(fg.gotBody), `"merge_method":"squash"`) {
		t.Errorf("empty method should default to squash:\n%s", fg.gotBody)
	}
}

func TestMergePullRequest_NotMergeable405(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.mergePullStatus = http.StatusMethodNotAllowed
	fg.mergePullBody = `{"message":"Pull Request is not mergeable"}`
	c, _ := newTestClient(t, srv, nil)

	err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrPullRequestNotMergeable) {
		t.Errorf("err = %v, want ErrPullRequestNotMergeable", err)
	}
}

func TestMergePullRequest_Conflict409(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.mergePullStatus = http.StatusConflict
	fg.mergePullBody = `{"message":"Head branch was modified. Review and try the merge again."}`
	c, _ := newTestClient(t, srv, nil)

	err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrMergeConflict) {
		t.Errorf("err = %v, want ErrMergeConflict", err)
	}
}

func TestMergePullRequest_NotFound404(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.mergePullStatus = http.StatusNotFound
	fg.mergePullBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)

	err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestMergePullRequest_Forbidden403(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.mergePullStatus = http.StatusForbidden
	fg.mergePullBody = `{"message":"Resource not accessible by integration"}`
	c, _ := newTestClient(t, srv, nil)

	err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash)
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func TestMergePullRequest_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		prNumber  int
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, 1, "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, 1, "owner and name"},
		{"zero pr", RepoRef{Owner: "x", Name: "y"}, 0, "pr number must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.prNumber, MergeMethodSquash)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

// TestMergePullRequestAtHead_SendsShaAndMethod pins the head pin on the wire
// (ADR-093 D3, E87.5 / #4296): the decoded PUT body carries sha == the
// expected head and the lower-cased squash merge_method. Decoding (rather than
// substring-matching) makes an absent sha key read as "", so deleting the
// body["sha"] write turns this RED.
func TestMergePullRequestAtHead_SendsShaAndMethod(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	const head = "0123456789abcdef0123456789abcdef01234567"
	if err := c.MergePullRequestAtHead(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash, head); err != nil {
		t.Fatalf("MergePullRequestAtHead: %v", err)
	}
	if fg.gotMethod != http.MethodPut || fg.gotPath != "/repos/x/y/pulls/7/merge" {
		t.Fatalf("request = %s %s, want PUT /repos/x/y/pulls/7/merge", fg.gotMethod, fg.gotPath)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("decode body %q: %v", fg.gotBody, err)
	}
	if body["sha"] != head {
		t.Errorf("body sha = %q, want %q (body %s)", body["sha"], head, fg.gotBody)
	}
	if body["merge_method"] != "squash" {
		t.Errorf("body merge_method = %q, want squash", body["merge_method"])
	}
}

// TestMergePullRequest_OmitsSha pins that the UNPINNED merge stays byte-shaped
// as before: no sha key, so a pre-existing caller is not suddenly pinned.
func TestMergePullRequest_OmitsSha(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	if err := c.MergePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("decode body %q: %v", fg.gotBody, err)
	}
	if _, ok := body["sha"]; ok {
		t.Errorf("unpinned merge body carries sha: %s", fg.gotBody)
	}
}

// TestMergePullRequestAtHead_EmptyShaRefusedBeforeHTTP: an empty (or
// whitespace) expected head is refused with ZERO requests reaching the server,
// so the pinned seam can never degrade into an unpinned merge.
func TestMergePullRequestAtHead_EmptyShaRefusedBeforeHTTP(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)

	for _, sha := range []string{"", "   "} {
		err := c.MergePullRequestAtHead(context.Background(), forge.FromGitHubInstallationID(42),
			RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash, sha)
		if err == nil || !strings.Contains(err.Error(), "expected head sha required") {
			t.Errorf("sha %q: err = %v, want expected-head-sha refusal", sha, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("server hits = %d, want 0 (refused before HTTP)", n)
	}
}

// TestMergePullRequestAtHead_StatusMapping: the pinned merge maps statuses
// exactly like MergePullRequest — 405 not mergeable, 409 head modified / sha
// mismatch -> ErrMergeConflict, 422 -> ErrValidation.
func TestMergePullRequestAtHead_StatusMapping(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusMethodNotAllowed, `{"message":"Pull Request is not mergeable"}`, ErrPullRequestNotMergeable},
		{http.StatusConflict, `{"message":"Head branch was modified. Review and try the merge again."}`, ErrMergeConflict},
		{http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`, ErrValidation},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			fg, srv := newFakeGitHub(t)
			fg.mergePullStatus = tc.status
			fg.mergePullBody = tc.body
			c, _ := newTestClient(t, srv, nil)

			err := c.MergePullRequestAtHead(context.Background(), forge.FromGitHubInstallationID(42),
				RepoRef{Owner: "x", Name: "y"}, 7, MergeMethodSquash, "abc123")
			if err == nil || !errors.Is(err, tc.want) {
				t.Errorf("status %d: err = %v, want %v", tc.status, err, tc.want)
			}
			// Only the PUT's 422 carries the typed unprocessable refusal the
			// merge-dispatch ledger releases on.
			if got := errors.Is(err, ErrMergeUnprocessable); got != (tc.status == http.StatusUnprocessableEntity) {
				t.Errorf("status %d: errors.Is(err, ErrMergeUnprocessable) = %v", tc.status, got)
			}
		})
	}
}

// TestEnableAutoMerge_GenericGraphQLError_NotATypedRefusal: an HTTP-200
// GraphQL error envelope that is not a known precondition refusal (here an
// INTERNAL error) is ErrValidation ONLY, never a typed refusal sentinel, so
// the merge-dispatch ledger treats its outcome as uncertain.
func TestEnableAutoMerge_GenericGraphQLError_NotATypedRefusal(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.graphqlBody = `{"data":null,"errors":[{"type":"INTERNAL","message":"Something went wrong while executing your query."}]}`
	c, _ := newTestClient(t, srv, nil)
	err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, MergeMethodSquash)
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("err = %v, want ErrValidation", err)
	}
	for _, typed := range []error{ErrMergeUnprocessable, ErrPullRequestUnstableStatus, ErrPullRequestCleanStatus,
		ErrPullRequestNotMergeable, ErrMergeConflict} {
		if errors.Is(err, typed) {
			t.Errorf("a generic GraphQL error must not wrap %v: %v", typed, err)
		}
	}
}

// pinFake is a recording GitHub fake for the merge dispatch (#4641, #4676).
// Unlike newFakeGitHub (which keeps only the LAST request) it records EVERY
// GraphQL and PUT body and serves the PR GET a SEQUENCE of heads (the last one
// repeats). It serves a configurable mergeable_state (default clean),
// mergeable (default absent, JSON null) and state (default open), and its PUT
// answers 200 by default, modelling a bypass-capable App whose PUT GitHub
// would accept whatever the readiness: only the leaf's own readiness check
// can then keep a not-ready PR from merging.
type pinFake struct {
	mu sync.Mutex

	heads          []string // head.sha served on the Nth GET (last repeats)
	getFailAt      int      // 1-based GET hit answered 404 (0 = never)
	getHits        int
	mergeableState string
	mergeable      *bool
	prState        string
	merged         bool

	graphqlBody   string
	graphqlBodies [][]byte

	putStatus int
	putBody   string
	putBodies [][]byte
}

const (
	pinH1 = "1111111111111111111111111111111111111111"
	pinH2 = "2222222222222222222222222222222222222222"
)

func newPinFake(t *testing.T, heads ...string) (*pinFake, *Client) {
	t.Helper()
	pf := &pinFake{
		heads:          heads,
		mergeableState: "clean",
		prState:        "open",
		graphqlBody:    `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":42,"url":"https://github.com/x/y/pull/42","state":"OPEN"}}}}`,
		putStatus:      http.StatusOK,
		putBody:        `{"sha":"deadbeef","merged":true}`,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/x/y/pulls/42", func(w http.ResponseWriter, _ *http.Request) {
		pf.mu.Lock()
		pf.getHits++
		hit := pf.getHits
		head := ""
		if n := len(pf.heads); n > 0 {
			head = pf.heads[min(hit, n)-1]
		}
		fail := pf.getFailAt == hit
		mergeable := "null"
		if pf.mergeable != nil {
			mergeable = strconv.FormatBool(*pf.mergeable)
		}
		body := fmt.Sprintf(`{"number":42,"node_id":"PR_pin","state":%q,"merged":%t,"mergeable":%s,"mergeable_state":%q,"head":{"sha":%q}}`,
			pf.prState, pf.merged, mergeable, pf.mergeableState, head)
		pf.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		_, _ = io.WriteString(w, body)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		pf.mu.Lock()
		pf.graphqlBodies = append(pf.graphqlBodies, b)
		body := pf.graphqlBody
		pf.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
	mux.HandleFunc("PUT /repos/x/y/pulls/42/merge", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		pf.mu.Lock()
		pf.putBodies = append(pf.putBodies, b)
		status, body := pf.putStatus, pf.putBody
		pf.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	return pf, c
}

func (pf *pinFake) counts() (gets, graphqls, puts int) {
	pf.mu.Lock()
	defer pf.mu.Unlock()
	return pf.getHits, len(pf.graphqlBodies), len(pf.putBodies)
}

const pinGenericGraphQLError = `{"data":null,"errors":[{"type":"UNPROCESSABLE","message":"Head sha didn't match expected head oid"}]}`

var pinScope = forge.FromGitHubInstallationID(42)

var pinRepo = RepoRef{Owner: "x", Name: "y"}

// decodeGraphQL decodes one recorded GraphQL request body.
func decodeGraphQL(t *testing.T, raw []byte) (string, map[string]any) {
	t.Helper()
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("decode graphql body %q: %v", raw, err)
	}
	return req.Query, req.Variables
}

func assertGenericPinnedGraphQLError(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("err = %v, want ErrValidation", err)
	}
	if errors.Is(err, ErrMergeConflict) {
		t.Errorf("err = %v must NOT wrap ErrMergeConflict (uncertain outcome, not a typed refusal)", err)
	}
	var hm *HeadMismatchError
	if errors.As(err, &hm) {
		t.Errorf("err carries HeadMismatchError %+v, want none", hm)
	}
}

// TestEnableAutoMerge_UnpinnedRequestUnchanged: the unpinned enable sends the
// pre-#4641 mutation byte-identically (no expectedHeadOid in the query, only
// id + method variables), performs no head pre-check, and takes no re-read on a
// GraphQL error.
func TestEnableAutoMerge_UnpinnedRequestUnchanged(t *testing.T) {
	const unpinned = `mutation EnableAutoMerge($id: ID!, $method: PullRequestMergeMethod!) {
  enablePullRequestAutoMerge(input: { pullRequestId: $id, mergeMethod: $method }) {
    pullRequest { number url state }
  }
}`
	pf, c := newPinFake(t, pinH2)
	if err := c.EnableAutoMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash); err != nil {
		t.Fatalf("EnableAutoMerge: %v", err)
	}
	query, vars := decodeGraphQL(t, pf.graphqlBodies[0])
	if query != unpinned {
		t.Errorf("unpinned mutation changed:\n%s", query)
	}
	if len(vars) != 2 || vars["id"] != "PR_pin" || vars["method"] != "SQUASH" {
		t.Errorf("unpinned variables = %v, want exactly id + method", vars)
	}

	pf2, c2 := newPinFake(t, pinH1, pinH2)
	pf2.graphqlBody = pinGenericGraphQLError
	err := c2.EnableAutoMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash)
	assertGenericPinnedGraphQLError(t, err)
	if g, _, _ := pf2.counts(); g != 1 {
		t.Errorf("unpinned GET requests = %d, want 1 (no re-read without a pin)", g)
	}
}

func decodePut(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode PUT body %q: %v", raw, err)
	}
	return body
}

const pinCleanStatus = `{"errors":[{"message":"Pull request is in clean status","type":"UNPROCESSABLE"}]}`

// TestQueueMerge_UnpinnedCleanStatusFallbackOmitsSha: an empty expected head
// keeps the unpinned ladder — the enable carries no expectedHeadOid and the
// REST fallback no sha.
func TestQueueMerge_UnpinnedCleanStatusFallbackOmitsSha(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	pf.graphqlBody = pinCleanStatus
	if err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, ""); err != nil {
		t.Fatalf("QueueMerge: %v", err)
	}
	if _, q, p := pf.counts(); q != 1 || p != 1 {
		t.Fatalf("requests = %d graphql / %d PUT, want 1 / 1", q, p)
	}
	if query, _ := decodeGraphQL(t, pf.graphqlBodies[0]); strings.Contains(query, "expectedHeadOid") {
		t.Errorf("unpinned enable names expectedHeadOid:\n%s", query)
	}
	if body := decodePut(t, pf.putBodies[0]); body["merge_method"] != "squash" {
		t.Errorf("PUT body = %v, want merge_method squash", body)
	} else if _, ok := body["sha"]; ok {
		t.Errorf("unpinned fallback PUT carries sha: %v", body)
	}
}

// TestQueueMerge_UnstableStatusNoFallback: the unpinned UNSTABLE-status class
// never takes the REST fallback (#2717) — zero PUTs. The pinned arm's unstable
// refusal is TestQueueMerge_PinnedUnstableSendsNoPut.
func TestQueueMerge_UnstableStatusNoFallback(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	pf.graphqlBody = `{"errors":[{"message":"Pull request Pull request is in unstable status","type":"UNPROCESSABLE"}]}`
	err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, "")
	if !errors.Is(err, ErrPullRequestUnstableStatus) {
		t.Errorf("err = %v, want ErrPullRequestUnstableStatus", err)
	}
	if _, _, p := pf.counts(); p != 0 {
		t.Errorf("PUT requests = %d, want 0", p)
	}
}

// TestQueueMerge_EnableSuccessNoFallback: a successful unpinned enable ends
// the ladder — zero PUTs.
func TestQueueMerge_EnableSuccessNoFallback(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	if err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, ""); err != nil {
		t.Errorf("QueueMerge: %v", err)
	}
	if _, q, p := pf.counts(); q != 1 || p != 0 {
		t.Errorf("requests = %d graphql / %d PUT, want 1 / 0", q, p)
	}
}

// assertPinnedPut asserts exactly one PUT carrying sha == pinH1 and the squash
// method, and zero GraphQL requests (no auto-merge armed).
func assertPinnedPut(t *testing.T, pf *pinFake) {
	t.Helper()
	_, q, p := pf.counts()
	if q != 0 || p != 1 {
		t.Fatalf("requests = %d graphql / %d PUT, want 0 / 1 (a pinned dispatch never arms auto-merge)", q, p)
	}
	if body := decodePut(t, pf.putBodies[0]); body["sha"] != pinH1 || body["merge_method"] != "squash" {
		t.Errorf("PUT body = %v, want sha %q merge_method squash", body, pinH1)
	}
}

// assertNothingSent asserts zero GraphQL requests and zero PUTs.
func assertNothingSent(t *testing.T, pf *pinFake) {
	t.Helper()
	if _, q, p := pf.counts(); q != 0 || p != 0 {
		t.Errorf("requests = %d graphql / %d PUT, want 0 / 0 (nothing sent)", q, p)
	}
}

// TestQueueMerge_PinnedNeverArmsAutoMerge (#4676): a head-pinned dispatch on
// a clean PR is ONE synchronous REST merge carrying sha == the pinned head and
// sends NO enablePullRequestAutoMerge mutation. The fake would accept that
// mutation, so routing the pinned arm back to EnableAutoMerge reads as one
// GraphQL request and zero PUTs (C27).
func TestQueueMerge_PinnedNeverArmsAutoMerge(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	if err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1); err != nil {
		t.Fatalf("QueueMerge: %v", err)
	}
	assertPinnedPut(t, pf)
}

// TestQueueMerge_PinnedHasHooksMerges: has_hooks is merge-ready (GitHub's
// HAS_HOOKS: mergeable with passing status and pre-receive hooks).
func TestQueueMerge_PinnedHasHooksMerges(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	pf.mergeableState = "has_hooks"
	if err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1); err != nil {
		t.Fatalf("QueueMerge: %v", err)
	}
	assertPinnedPut(t, pf)
}

// TestQueueMerge_PinnedNotReadyStatesSendNoPut (#4676): every mergeable_state
// other than clean / has_hooks (and unstable, its own row) refuses with a
// *forge.NotMergeReadyError and sends NOTHING. The PUT would answer 200 (a
// bypass-capable App), so the leaf's readiness guard is the only control
// (C28). A conflict — dirty, or mergeable=false whatever the state — carries
// Conflicting (C32); the mergeable=false/clean row would otherwise PUT.
func TestQueueMerge_PinnedNotReadyStatesSendNoPut(t *testing.T) {
	falseV := false
	cases := []struct {
		name        string
		state       string
		mergeable   *bool
		conflicting bool
	}{
		{"blocked", "blocked", nil, false},
		{"unknown", "unknown", nil, false},
		{"behind", "behind", nil, false},
		{"draft", "draft", nil, false},
		{"empty", "", nil, false},
		{"unrecognised", "some_future_state", nil, false},
		{"dirty", "dirty", nil, true},
		{"mergeable_false_clean", "clean", &falseV, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pf, c := newPinFake(t, pinH1)
			pf.mergeableState = tc.state
			pf.mergeable = tc.mergeable
			err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1)
			if !errors.Is(err, forge.ErrPullRequestNotMergeReady) {
				t.Fatalf("err = %v, want forge.ErrPullRequestNotMergeReady", err)
			}
			var nmr *forge.NotMergeReadyError
			if !errors.As(err, &nmr) {
				t.Fatalf("err = %v, want a *forge.NotMergeReadyError", err)
			}
			if nmr.MergeableState != tc.state || nmr.ExpectedHeadSHA != pinH1 || nmr.Conflicting != tc.conflicting {
				t.Errorf("NotMergeReadyError = %+v, want state %q head h1 conflicting %v", nmr, tc.state, tc.conflicting)
			}
			if errors.Is(err, ErrPullRequestUnstableStatus) || errors.Is(err, ErrPullRequestNotMergeable) || errors.Is(err, ErrValidation) {
				t.Errorf("err = %v must not wrap unstable / not-mergeable / validation", err)
			}
			assertNothingSent(t, pf)
		})
	}
}

// TestQueueMerge_PinnedUnstableSendsNoPut: unstable keeps its pre-#4676
// identity (ErrValidation AND ErrPullRequestUnstableStatus, the server's
// checks_pending, CC5) and sends nothing. Without the unstable branch it
// would read as a NotMergeReadyError (C29).
func TestQueueMerge_PinnedUnstableSendsNoPut(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	pf.mergeableState = "unstable"
	err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1)
	if !errors.Is(err, ErrPullRequestUnstableStatus) || !errors.Is(err, ErrValidation) {
		t.Fatalf("err = %v, want ErrPullRequestUnstableStatus AND ErrValidation", err)
	}
	if errors.Is(err, forge.ErrPullRequestNotMergeReady) {
		t.Errorf("err = %v must not be NotMergeReady", err)
	}
	assertNothingSent(t, pf)
}

// TestQueueMerge_PinnedPrecheckHeadMoved: the pre-check GET serves h2 (clean)
// for an expected h1, or an EMPTY head. The PUT would succeed, so without the
// pre-check one PUT is sent (C30); with it the call is a typed head mismatch
// (basis precheck) and nothing is sent.
func TestQueueMerge_PinnedPrecheckHeadMoved(t *testing.T) {
	for _, served := range []string{pinH2, ""} {
		t.Run("served_"+map[bool]string{true: "empty", false: "h2"}[served == ""], func(t *testing.T) {
			pf, c := newPinFake(t, served)
			err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1)
			if !errors.Is(err, ErrMergeConflict) {
				t.Fatalf("err = %v, want ErrMergeConflict", err)
			}
			var hm *HeadMismatchError
			if !errors.As(err, &hm) || hm.Basis != HeadMismatchPrecheck || hm.ExpectedHeadSHA != pinH1 || hm.ObservedHeadSHA != served {
				t.Errorf("HeadMismatchError = %+v, want basis precheck expected h1 observed %q", hm, served)
			}
			assertNothingSent(t, pf)
		})
	}
}

// TestQueueMerge_PinnedShaMismatchIsHeadMismatch: the pinned PUT's 409 ("sha
// was provided and pull request head did not match") is a typed head mismatch
// with basis rest_sha.
func TestQueueMerge_PinnedShaMismatchIsHeadMismatch(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	pf.putStatus = http.StatusConflict
	pf.putBody = `{"message":"Head branch was modified. Review and try the merge again."}`
	err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1)
	if !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("err = %v, want ErrMergeConflict", err)
	}
	var hm *HeadMismatchError
	if !errors.As(err, &hm) || hm.Basis != HeadMismatchRESTSha || hm.ExpectedHeadSHA != pinH1 {
		t.Errorf("HeadMismatchError = %+v, want basis rest_sha expected h1", hm)
	}
	assertPinnedPut(t, pf)
}

// TestQueueMerge_Pinned405IsNotMergeable (X1): the pinned PUT's 405 stays the
// unattributed ErrPullRequestNotMergeable — never a NotMergeReadyError, so the
// server keeps its 502 merge_dispatch_failed.
func TestQueueMerge_Pinned405IsNotMergeable(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	pf.putStatus = http.StatusMethodNotAllowed
	pf.putBody = `{"message":"Pull Request is not mergeable"}`
	err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1)
	if !errors.Is(err, ErrPullRequestNotMergeable) {
		t.Fatalf("err = %v, want ErrPullRequestNotMergeable", err)
	}
	if errors.Is(err, forge.ErrPullRequestNotMergeReady) {
		t.Errorf("err = %v must not be NotMergeReady", err)
	}
	assertPinnedPut(t, pf)
}

// TestQueueMerge_PinnedClosedPRFallsToFailure (CC6): a closed, unmerged PR at
// the pinned head is never a resumable not-merge-ready state. It is refused as
// ErrPullRequestNotMergeable (the existing failure answer: the server's 502
// merge_dispatch_failed) with nothing sent, even though the fake serves clean.
// A merged PR is refused the same way.
func TestQueueMerge_PinnedClosedPRFallsToFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		merged bool
	}{{"closed_unmerged", false}, {"merged", true}} {
		t.Run(tc.name, func(t *testing.T) {
			pf, c := newPinFake(t, pinH1)
			pf.prState = "closed"
			pf.merged = tc.merged
			err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1)
			if !errors.Is(err, ErrPullRequestNotMergeable) {
				t.Fatalf("err = %v, want ErrPullRequestNotMergeable", err)
			}
			if errors.Is(err, forge.ErrPullRequestNotMergeReady) {
				t.Errorf("err = %v must never be a (resumable) NotMergeReady", err)
			}
			assertNothingSent(t, pf)
		})
	}
}

// TestQueueMerge_PinnedGetFailureSendsNothing: a failed readiness GET returns
// its error and sends no merge request.
func TestQueueMerge_PinnedGetFailureSendsNothing(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	pf.getFailAt = 1
	err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, pinH1)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	assertNothingSent(t, pf)
}

// TestQueueMerge_WhitespaceHeadRefused: a whitespace-only head is NOT treated
// as "no head evaluated"; it is refused with zero requests rather than
// degrading to the unpinned ladder.
func TestQueueMerge_WhitespaceHeadRefused(t *testing.T) {
	pf, c := newPinFake(t, pinH1)
	err := c.QueueMerge(context.Background(), pinScope, pinRepo, 42, MergeMethodSquash, "  ")
	if err == nil || !strings.Contains(err.Error(), "expected head sha required") {
		t.Errorf("err = %v, want expected-head-sha refusal", err)
	}
	if g, q, p := pf.counts(); g+q+p != 0 {
		t.Errorf("requests = %d GET / %d graphql / %d PUT, want none", g, q, p)
	}
}

func TestEnableAutoMerge_MissingNodeID(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getPullRequestBody = `{"number":42}` // node_id absent
	c, _ := newTestClient(t, srv, nil)

	err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, 42, MergeMethodSquash)
	if err == nil || !strings.Contains(err.Error(), "node_id") {
		t.Errorf("err = %v, want missing-node_id error", err)
	}
}

func TestEnableAutoMerge_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		prNumber  int
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, 1, "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, 1, "owner and name"},
		{"zero pr", RepoRef{Owner: "x", Name: "y"}, 0, "pr number must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.EnableAutoMerge(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.prNumber, MergeMethodSquash)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestGetPullRequest_HappyPath(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"}, 42)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.NodeID != "PR_kwDOABcDEf" {
		t.Errorf("NodeID = %q", pr.NodeID)
	}
	if pr.HeadSHA != "abc123" {
		t.Errorf("HeadSHA = %q", pr.HeadSHA)
	}
	if pr.State != "open" {
		t.Errorf("State = %q", pr.State)
	}
	if pr.Merged {
		t.Errorf("Merged = true, want false")
	}
}

func TestGetPullRequest_AutoMergeSet(t *testing.T) {
	for raw, want := range map[string]bool{"null": false, `{"merge_method":"squash"}`: true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"node_id":"PR_1","state":"open","auto_merge":` + raw + `}`))
		}))
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"}, 1)
		srv.Close()
		if err != nil || pr.AutoMergeSet != want {
			t.Fatalf("auto_merge %s: %+v, %v", raw, pr, err)
		}
	}
}

func TestGetPullRequest_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getPullRequestStatus = http.StatusNotFound
	fg.getPullRequestBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"}, 42)
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestGetPullRequest_MissingNodeID(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getPullRequestBody = `{"number":42,"head":{"sha":"abc"}}`
	c, _ := newTestClient(t, srv, nil)
	_, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"}, 42)
	if err == nil || !strings.Contains(err.Error(), "node_id") {
		t.Errorf("err = %v, want missing-node_id error", err)
	}
}

func TestGetPullRequest_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		prNumber  int
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, 1, "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, 1, "owner and name"},
		{"zero pr", RepoRef{Owner: "x", Name: "y"}, 0, "pr number must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.prNumber)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

// --- CreatePullRequest (#714 / ADR-032 consolidated decomposition PR) ---

func TestCreatePullRequest_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	pr, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"},
		"fishhawk/run-aaaaaaaa", "main", "Consolidated PR", "body text")
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if fg.gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", fg.gotMethod)
	}
	if fg.gotPath != "/repos/x/y/pulls" {
		t.Errorf("path = %q", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("content-type = %q", fg.gotContentType)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["head"] != "fishhawk/run-aaaaaaaa" || body["base"] != "main" ||
		body["title"] != "Consolidated PR" || body["body"] != "body text" {
		t.Errorf("request body = %+v", body)
	}
	if pr.Number != 99 {
		t.Errorf("Number = %d, want 99", pr.Number)
	}
	if pr.HTMLURL != "https://github.com/x/y/pull/99" {
		t.Errorf("HTMLURL = %q", pr.HTMLURL)
	}
}

func TestCreatePullRequest_AlreadyExists(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.createPullRequestStatus = http.StatusUnprocessableEntity
	fg.createPullRequestBody = `{"message":"Validation Failed","errors":[{"message":"A pull request already exists for x:fishhawk/run-aaaaaaaa."}]}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"},
		"fishhawk/run-aaaaaaaa", "main", "Consolidated PR", "body")
	if err == nil || !errors.Is(err, ErrPullRequestExists) {
		t.Errorf("err = %v, want ErrPullRequestExists", err)
	}
	// A duplicate 422 must NOT be mapped to ErrValidation — the caller
	// switches on ErrPullRequestExists to recover the existing URL.
	if errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, should not also be ErrValidation", err)
	}
}

func TestCreatePullRequest_OtherValidation(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.createPullRequestStatus = http.StatusUnprocessableEntity
	fg.createPullRequestBody = `{"message":"Validation Failed","errors":[{"message":"head branch not found"}]}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"},
		"fishhawk/run-aaaaaaaa", "main", "Consolidated PR", "body")
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation", err)
	}
	if errors.Is(err, ErrPullRequestExists) {
		t.Errorf("err = %v, should not be ErrPullRequestExists for a non-duplicate 422", err)
	}
}

func TestCreatePullRequest_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name       string
		repo       RepoRef
		head, base string
		title      string
		wantSubst  string
	}{
		{"missing owner", RepoRef{Name: "y"}, "h", "main", "t", "owner and name"},
		{"missing head", RepoRef{Owner: "x", Name: "y"}, "", "main", "t", "head and base"},
		{"missing base", RepoRef{Owner: "x", Name: "y"}, "h", "", "t", "head and base"},
		{"missing title", RepoRef{Owner: "x", Name: "y"}, "h", "main", "", "title required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.head, tc.base, tc.title, "b")
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestClosePullRequest_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	if err := c.ClosePullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "o", Name: "r"}, 7); err != nil {
		t.Fatalf("ClosePullRequest: %v", err)
	}
	if fg.gotMethod != http.MethodPatch {
		t.Errorf("method = %q, want PATCH", fg.gotMethod)
	}
	if fg.gotPath != "/repos/o/r/pulls/7" {
		t.Errorf("path = %q, want /repos/o/r/pulls/7", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("content-type = %q", fg.gotContentType)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["state"] != "closed" {
		t.Errorf("state = %q, want closed", body["state"])
	}
}

func TestClosePullRequest_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		number    int
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "r"}, 1, "owner and name"},
		{"missing name", RepoRef{Owner: "o"}, 1, "owner and name"},
		{"zero number", RepoRef{Owner: "o", Name: "r"}, 0, "pr number must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.ClosePullRequest(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.number)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestClosePullRequest_GitHubError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.closePullRequestStatus = http.StatusForbidden
	fg.closePullRequestBody = `{"message":"Resource not accessible by integration"}`
	c, _ := newTestClient(t, srv, nil)

	err := c.ClosePullRequest(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "o", Name: "r"}, 7)
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func TestEditPullRequest_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	if err := c.EditPullRequest(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "o", Name: "r"}, 7, "new body with economics"); err != nil {
		t.Fatalf("EditPullRequest: %v", err)
	}
	if fg.gotMethod != http.MethodPatch {
		t.Errorf("method = %q, want PATCH", fg.gotMethod)
	}
	if fg.gotPath != "/repos/o/r/pulls/7" {
		t.Errorf("path = %q, want /repos/o/r/pulls/7", fg.gotPath)
	}
	if fg.gotContentType != "application/json" {
		t.Errorf("content-type = %q", fg.gotContentType)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.gotBody, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["body"] != "new body with economics" {
		t.Errorf("body field = %q, want the new body", body["body"])
	}
	// The PATCH must carry ONLY the body field — it must not clobber state.
	if _, ok := body["state"]; ok {
		t.Errorf("edit PATCH must not include state: %v", body)
	}
}

func TestEditPullRequest_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		number    int
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "r"}, 1, "owner and name"},
		{"missing name", RepoRef{Owner: "o"}, 1, "owner and name"},
		{"zero number", RepoRef{Owner: "o", Name: "r"}, 0, "pr number must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.EditPullRequest(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.number, "b")
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestEditPullRequest_GitHubError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.closePullRequestStatus = http.StatusForbidden
	fg.closePullRequestBody = `{"message":"Resource not accessible by integration"}`
	c, _ := newTestClient(t, srv, nil)

	err := c.EditPullRequest(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "o", Name: "r"}, 7, "b")
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

// TestGetPullRequest_DecodesBody pins the #1702 body-read half of the stamp:
// GetPullRequest surfaces the PR description so the merge-time stamp can splice
// its section into it.
func TestGetPullRequest_DecodesBody(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getPullRequestBody = `{"number":7,"node_id":"PR_kw7","state":"closed","merged":true,"body":"Existing description.","head":{"sha":"abc"},"base":{"ref":"main"}}`
	c, _ := newTestClient(t, srv, nil)

	pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.Body != "Existing description." {
		t.Errorf("Body = %q, want the decoded PR description", pr.Body)
	}
}

// TestGetPullRequest_DecodesMergeable pins the E64.14 / #3109 conflict-signal
// decode: GetPullRequest surfaces `mergeable` (a *bool, so a still-computing
// JSON null stays distinguishable from false) and `mergeable_state`, the two
// fields the merge endpoint's conflict precondition classifies on.
func TestGetPullRequest_DecodesMergeable(t *testing.T) {
	t.Run("conflict: mergeable false, state dirty", func(t *testing.T) {
		fg, srv := newFakeGitHub(t)
		fg.getPullRequestBody = `{"node_id":"PR_x","state":"open","mergeable":false,"mergeable_state":"dirty","head":{"sha":"abc"},"base":{"ref":"main"}}`
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if pr.Mergeable == nil || *pr.Mergeable {
			t.Errorf("Mergeable = %v, want non-nil false", pr.Mergeable)
		}
		if pr.MergeableState != "dirty" {
			t.Errorf("MergeableState = %q, want dirty", pr.MergeableState)
		}
	})
	t.Run("clean: mergeable true, state clean", func(t *testing.T) {
		fg, srv := newFakeGitHub(t)
		fg.getPullRequestBody = `{"node_id":"PR_x","state":"open","mergeable":true,"mergeable_state":"clean","head":{"sha":"abc"},"base":{"ref":"main"}}`
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if pr.Mergeable == nil || !*pr.Mergeable {
			t.Errorf("Mergeable = %v, want non-nil true", pr.Mergeable)
		}
		if pr.MergeableState != "clean" {
			t.Errorf("MergeableState = %q, want clean", pr.MergeableState)
		}
	})
	t.Run("computing: mergeable null stays nil, not false", func(t *testing.T) {
		fg, srv := newFakeGitHub(t)
		fg.getPullRequestBody = `{"node_id":"PR_x","state":"open","mergeable":null,"mergeable_state":"unknown","head":{"sha":"abc"},"base":{"ref":"main"}}`
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if pr.Mergeable != nil {
			t.Errorf("Mergeable = %v, want nil (null-while-computing must not decode to false)", *pr.Mergeable)
		}
		if pr.MergeableState != "unknown" {
			t.Errorf("MergeableState = %q, want unknown", pr.MergeableState)
		}
	})
}

// TestGetPullRequest_DecodesMergeEvidence pins the E64.32 / #3136 merge-evidence
// decode: GetPullRequest must surface `merged_at` (a *time.Time, so an unmerged
// PR's JSON null stays distinguishable from the zero time) and
// `merge_commit_sha`. These two fields are the whole payload of the
// record-merge-observation verb, so a decode that silently DROPS one passes
// every presence gate and writes an observation carrying no evidence — which is
// exactly what this test refuses.
func TestGetPullRequest_DecodesMergeEvidence(t *testing.T) {
	t.Run("merged: merged_at and merge_commit_sha land on the PR", func(t *testing.T) {
		fg, srv := newFakeGitHub(t)
		fg.getPullRequestBody = `{"node_id":"PR_x","state":"closed","merged":true,` +
			`"merged_at":"2026-08-30T12:34:56Z","merge_commit_sha":"cafebabe1234",` +
			`"head":{"sha":"abc"},"base":{"ref":"main"}}`
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if pr.MergeCommitSHA != "cafebabe1234" {
			t.Errorf("MergeCommitSHA = %q, want cafebabe1234", pr.MergeCommitSHA)
		}
		if pr.MergedAt == nil {
			t.Fatalf("MergedAt = nil, want the forge's decoded merge timestamp")
		}
		want := time.Date(2026, 8, 30, 12, 34, 56, 0, time.UTC)
		if !pr.MergedAt.Equal(want) {
			t.Errorf("MergedAt = %v, want %v", pr.MergedAt.UTC(), want)
		}
	})
	t.Run("unmerged: merged_at null stays nil, not the zero time", func(t *testing.T) {
		fg, srv := newFakeGitHub(t)
		fg.getPullRequestBody = `{"node_id":"PR_x","state":"open","merged":false,` +
			`"merged_at":null,"merge_commit_sha":null,` +
			`"head":{"sha":"abc"},"base":{"ref":"main"}}`
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if pr.MergedAt != nil {
			t.Errorf("MergedAt = %v, want nil (a null merged_at must not decode to the zero time)", pr.MergedAt.UTC())
		}
		if pr.MergeCommitSHA != "" {
			t.Errorf("MergeCommitSHA = %q, want empty on an unmerged PR", pr.MergeCommitSHA)
		}
	})
}

// TestGetPullRequest_MergedBy pins the merger decode the merge-settled
// members check reads (#4132): merged_by.login reaches PullRequest.MergedBy,
// and GitHub's `merged_by: null` on an unmerged PR stays empty.
func TestGetPullRequest_MergedBy(t *testing.T) {
	t.Run("merged: merged_by.login decoded", func(t *testing.T) {
		fg, srv := newFakeGitHub(t)
		fg.getPullRequestBody = `{"node_id":"PR_x","state":"closed","merged":true,` +
			`"merged_by":{"login":"octocat"},"head":{"sha":"abc"},"base":{"ref":"main"}}`
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if pr.MergedBy != "octocat" {
			t.Errorf("MergedBy = %q, want octocat", pr.MergedBy)
		}
	})
	t.Run("unmerged: merged_by null stays empty", func(t *testing.T) {
		fg, srv := newFakeGitHub(t)
		fg.getPullRequestBody = `{"node_id":"PR_x","state":"open","merged":false,` +
			`"merged_by":null,"head":{"sha":"abc"},"base":{"ref":"main"}}`
		c, _ := newTestClient(t, srv, nil)
		pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
		if err != nil {
			t.Fatalf("GetPullRequest: %v", err)
		}
		if pr.MergedBy != "" {
			t.Errorf("MergedBy = %q, want empty on an unmerged PR", pr.MergedBy)
		}
	})
}

// TestGetPullRequest_HeadRepoFullName pins the head-repository decode the
// merge-train fork exclusion reads (ADR-150 D2, #5648): head.repo.full_name
// reaches PullRequest.HeadRepoFullName, a fork's differs from the base, and
// GitHub's `head.repo: null` (a deleted fork) or an absent repo stays empty.
func TestGetPullRequest_HeadRepoFullName(t *testing.T) {
	cases := []struct {
		name string
		head string
		want string
	}{
		{"same repository", `{"sha":"abc","ref":"fishhawk/run-1","repo":{"full_name":"o/r"}}`, "o/r"},
		{"fork", `{"sha":"abc","ref":"patch-1","repo":{"full_name":"forker/r"}}`, "forker/r"},
		{"deleted fork: repo null", `{"sha":"abc","ref":"patch-1","repo":null}`, ""},
		{"repo absent", `{"sha":"abc","ref":"patch-1"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg, srv := newFakeGitHub(t)
			fg.getPullRequestBody = `{"node_id":"PR_x","state":"open","merged":false,` +
				`"head":` + tc.head + `,"base":{"ref":"main","repo":{"full_name":"o/r"}}}`
			c, _ := newTestClient(t, srv, nil)
			pr, err := c.GetPullRequest(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 7)
			if err != nil {
				t.Fatalf("GetPullRequest: %v", err)
			}
			if pr.HeadRepoFullName != tc.want {
				t.Errorf("HeadRepoFullName = %q, want %q", pr.HeadRepoFullName, tc.want)
			}
			if pr.HeadSHA != "abc" {
				t.Errorf("HeadSHA = %q, want abc (the head object still decodes)", pr.HeadSHA)
			}
		})
	}
}

func TestListOpenPullRequestsByHead_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listPullsBody = `[{"number":99,"node_id":"PR_kw99","state":"open","html_url":"https://github.com/x/y/pull/99","head":{"sha":"def456"}}]`
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListOpenPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "x", Name: "y"},
		"fishhawk/run-aaaaaaaa", "main")
	if err != nil {
		t.Fatalf("ListOpenPullRequestsByHead: %v", err)
	}
	if fg.gotPath != "/repos/x/y/pulls" {
		t.Errorf("path = %q", fg.gotPath)
	}
	// head filter must carry the "owner:branch" form and base + state.
	if !strings.Contains(fg.gotQuery, "head=x%3Afishhawk%2Frun-aaaaaaaa") {
		t.Errorf("query = %q, want owner:branch head filter", fg.gotQuery)
	}
	if !strings.Contains(fg.gotQuery, "base=main") || !strings.Contains(fg.gotQuery, "state=open") {
		t.Errorf("query = %q, want base=main & state=open", fg.gotQuery)
	}
	if len(got) != 1 || got[0].Number != 99 || got[0].HTMLURL != "https://github.com/x/y/pull/99" {
		t.Errorf("got = %+v", got)
	}
}

func TestListOpenPullRequestsByHead_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		head      string
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, "h", "owner and name"},
		{"missing head", RepoRef{Owner: "x", Name: "y"}, "", "head branch required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.ListOpenPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.head, "main")
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestListIssueCommentReactions_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listReactionsBody = `[
		{"id":1,"content":"+1","user":{"login":"alice"},"created_at":"2026-05-01T10:00:00Z"},
		{"id":2,"content":"rocket","user":{"login":"bob"}}
	]`

	c, _ := newTestClient(t, srv, nil)
	got, err := c.ListIssueCommentReactions(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 4242)
	if err != nil {
		t.Fatalf("ListIssueCommentReactions: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 reactions; got %d", len(got))
	}
	if got[0].Content != ReactPlusOne || got[0].User.Login != "alice" {
		t.Errorf("got[0] = %+v", got[0])
	}
	// created_at is decoded into CreatedAt (#1054) so the reaction-poller
	// can compare placement time against plan existence.
	wantCreated := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	if !got[0].CreatedAt.Equal(wantCreated) {
		t.Errorf("got[0].CreatedAt = %v, want %v", got[0].CreatedAt, wantCreated)
	}
	if got[1].Content != ReactRocket || got[1].User.Login != "bob" {
		t.Errorf("got[1] = %+v", got[1])
	}
	if !strings.Contains(fg.gotPath, "/issues/comments/4242/reactions") {
		t.Errorf("path = %q, want comment-id 4242", fg.gotPath)
	}
}

func TestListIssueCommentReactions_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listReactionsStatus = http.StatusNotFound
	fg.listReactionsBody = `{"message":"Not Found"}`

	c, _ := newTestClient(t, srv, nil)
	_, err := c.ListIssueCommentReactions(context.Background(), forge.FromGitHubInstallationID(99), RepoRef{Owner: "x", Name: "y"}, 4242)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestListIssueCommentReactions_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	cases := []struct {
		name      string
		repo      RepoRef
		commentID int64
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, 1, "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, 1, "owner and name"},
		{"zero comment id", RepoRef{Owner: "x", Name: "y"}, 0, "comment id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.ListIssueCommentReactions(context.Background(), forge.FromGitHubInstallationID(1), tc.repo, tc.commentID)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

// --- GetRepoInstallation (#413) ---

func TestGetRepoInstallation_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, stub := newTestClient(t, srv, nil)

	id, err := c.GetRepoInstallation(context.Background(), RepoRef{Owner: "x", Name: "y"})
	if err != nil {
		t.Fatalf("GetRepoInstallation: %v", err)
	}
	if id != 12345 {
		t.Errorf("installation id = %d, want 12345", id)
	}
	// Must use App JWT, not an installation token. Token() should NOT
	// be called on the installation-token provider.
	if stub.installationCalled != 0 {
		t.Errorf("Token() called with installationID %d; App-JWT path must not use installation tokens",
			stub.installationCalled)
	}
	if fg.gotAuth != "Bearer ghs_app_jwt" {
		t.Errorf("Authorization = %q, want App JWT", fg.gotAuth)
	}
	if fg.gotPath != "/repos/x/y/installation" {
		t.Errorf("path = %q, want /repos/x/y/installation", fg.gotPath)
	}
	if fg.gotMethod != http.MethodGet {
		t.Errorf("method = %q, want GET", fg.gotMethod)
	}
	if fg.gotAcceptHdr != "application/vnd.github+json" {
		t.Errorf("Accept = %q", fg.gotAcceptHdr)
	}
	if fg.gotAPIVersion != "2022-11-28" {
		t.Errorf("X-GitHub-Api-Version = %q", fg.gotAPIVersion)
	}
}

func TestGetRepoInstallation_NotInstalled(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getInstallationStatus = http.StatusNotFound
	fg.getInstallationBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetRepoInstallation(context.Background(), RepoRef{Owner: "x", Name: "y"})
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, ErrNotInstalled) {
		t.Errorf("err = %v, want ErrNotInstalled", err)
	}
	// ErrNotInstalled must NOT be ErrNotFound — callers switch on both.
	if errors.Is(err, ErrNotFound) {
		t.Errorf("ErrNotInstalled must be distinct from ErrNotFound; err = %v", err)
	}
}

func TestGetRepoInstallation_OtherError(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getInstallationStatus = http.StatusInternalServerError
	fg.getInstallationBody = `{"message":"upstream timeout"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetRepoInstallation(context.Background(), RepoRef{Owner: "x", Name: "y"})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("err = %v, want status code 500 in message", err)
	}
	if errors.Is(err, ErrNotInstalled) {
		t.Errorf("non-404 must not become ErrNotInstalled; err = %v", err)
	}
}

func TestGetRepoInstallation_ValidationErrors(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	cases := []struct {
		name      string
		repo      RepoRef
		wantSubst string
	}{
		{"missing owner", RepoRef{Name: "y"}, "owner and name"},
		{"missing name", RepoRef{Owner: "x"}, "owner and name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.GetRepoInstallation(context.Background(), tc.repo)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubst) {
				t.Errorf("err = %v, want substring %q", err, tc.wantSubst)
			}
		})
	}
}

func TestGetRepoInstallation_NoAppJWT(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	c.AppJWT = nil // remove the AppJWT configured by newTestClient

	_, err := c.GetRepoInstallation(context.Background(), RepoRef{Owner: "x", Name: "y"})
	if err == nil || !strings.Contains(err.Error(), "AppJWT") {
		t.Errorf("err = %v, want AppJWT-not-configured error", err)
	}
}

func TestGetApp_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, stub := newTestClient(t, srv, nil)

	app, err := c.GetApp(context.Background())
	if err != nil {
		t.Fatalf("GetApp: %v", err)
	}
	if app.Slug != "fishhawk" {
		t.Errorf("slug = %q, want fishhawk", app.Slug)
	}
	// Must authenticate as the App (JWT), not an installation token.
	if stub.installationCalled != 0 {
		t.Errorf("Token() called with installationID %d; App-JWT path must not use installation tokens",
			stub.installationCalled)
	}
	if fg.gotAuth != "Bearer ghs_app_jwt" {
		t.Errorf("Authorization = %q, want App JWT", fg.gotAuth)
	}
	if fg.gotPath != "/app" {
		t.Errorf("path = %q, want /app", fg.gotPath)
	}
	if fg.gotAPIVersion != "2022-11-28" {
		t.Errorf("X-GitHub-Api-Version = %q", fg.gotAPIVersion)
	}
}

func TestGetApp_NoAppJWT(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	c.AppJWT = nil // remove the AppJWT configured by newTestClient

	_, err := c.GetApp(context.Background())
	if err == nil || !strings.Contains(err.Error(), "AppJWT") {
		t.Errorf("err = %v, want AppJWT-not-configured error", err)
	}
}

func TestGetApp_Forbidden(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getAppStatus = http.StatusForbidden
	fg.getAppBody = `{"message":"Bad credentials"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetApp(context.Background())
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func TestGetUser_HappyPath(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, stub := newTestClient(t, srv, nil)

	user, err := c.GetUser(context.Background(), "fishhawk[bot]")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if user.ID != 41898282 {
		t.Errorf("id = %d, want 41898282", user.ID)
	}
	if user.Login != "fishhawk[bot]" {
		t.Errorf("login = %q", user.Login)
	}
	if stub.installationCalled != 0 {
		t.Errorf("Token() called with installationID %d; public-user lookup must not use installation tokens",
			stub.installationCalled)
	}
	// Pins the auth shape (regression for #750): GET /users/{login} is a
	// public endpoint and MUST carry no Authorization header. The App JWT
	// is only valid for /app* endpoints; routing this call through it 401'd
	// in production while the in-process server stub never exercised the
	// wire, so #722 passed but the real fetch failed.
	if fg.gotAuth != "" {
		t.Errorf("Authorization = %q, want no auth header on public /users lookup", fg.gotAuth)
	}
	if fg.gotPath != "/users/fishhawk[bot]" {
		t.Errorf("path = %q, want /users/fishhawk[bot]", fg.gotPath)
	}
}

func TestGetUser_NoLogin(t *testing.T) {
	_, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetUser(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "login required") {
		t.Errorf("err = %v, want login-required error", err)
	}
}

// TestGetUser_NoAppJWT_StillResolves proves GetUser is independent of the
// App JWT (#750): with AppJWT nil it must still SUCCEED, because the public
// /users/{login} lookup sends no Authorization header at all.
func TestGetUser_NoAppJWT_StillResolves(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	c, _ := newTestClient(t, srv, nil)
	c.AppJWT = nil

	user, err := c.GetUser(context.Background(), "fishhawk[bot]")
	if err != nil {
		t.Fatalf("GetUser with nil AppJWT: %v", err)
	}
	if user.ID != 41898282 || user.Login != "fishhawk[bot]" {
		t.Errorf("decoded user = %+v, want id=41898282 login=fishhawk[bot]", user)
	}
	if fg.gotAuth != "" {
		t.Errorf("Authorization = %q, want no auth header on public /users lookup", fg.gotAuth)
	}
}

func TestGetUser_NotFound(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.getUserStatus = http.StatusNotFound
	fg.getUserBody = `{"message":"Not Found"}`
	c, _ := newTestClient(t, srv, nil)

	_, err := c.GetUser(context.Background(), "ghost[bot]")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// fakeSigner is a minimal AppJWTSigner for wiring tests: returns a
// canned JWT (or an error) and records the TTL it was called with.
type fakeSigner struct {
	jwt    string
	err    error
	gotTTL time.Duration
	calls  int
}

func (s *fakeSigner) Sign(ttl time.Duration) (string, error) {
	s.calls++
	s.gotTTL = ttl
	if s.err != nil {
		return "", s.err
	}
	return s.jwt, nil
}

// TestNewWithSigner_WiresAppJWT is the regression test for #721: it
// drives GetRepoInstallation through the PRODUCTION constructor
// (NewWithSigner) rather than a hand-wired Client, so it would have
// caught the missing AppJWT wiring that left serve.go's GetRepoInstallation
// hitting the nil guard and stamping installation_id=NULL. The earlier
// hand-built test set AppJWT directly and so masked the omission.
func TestNewWithSigner_WiresAppJWT(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	signer := &fakeSigner{jwt: "fake.app.jwt"}

	// Construct exactly as production does, then point at the fake.
	c := NewWithSigner(&stubTokens{token: "ghs_canned_token"}, signer)
	c.BaseURL = srv.URL
	if c.AppJWT == nil {
		t.Fatal("NewWithSigner left AppJWT nil; App-level endpoints would hit the nil guard")
	}

	// 200 → installation id, via the App-JWT path (not the nil guard).
	id, err := c.GetRepoInstallation(context.Background(), RepoRef{Owner: "x", Name: "y"})
	if err != nil {
		t.Fatalf("GetRepoInstallation through NewWithSigner: %v", err)
	}
	if id != 12345 {
		t.Errorf("installation id = %d, want 12345", id)
	}
	// The outbound request must carry the App JWT minted by the signer.
	if fg.gotAuth != "Bearer fake.app.jwt" {
		t.Errorf("Authorization = %q, want %q (App JWT from signer)", fg.gotAuth, "Bearer fake.app.jwt")
	}
	if signer.calls == 0 {
		t.Error("signer.Sign was never called; AppJWT did not reach the wire")
	}
	// signer.Sign(0) → DefaultJWTTTL (9m), under GitHub's 10m cap.
	if signer.gotTTL != 0 {
		t.Errorf("signer called with ttl = %v, want 0 (clamps to DefaultJWTTTL)", signer.gotTTL)
	}

	// 404 → ErrNotInstalled, still through the production-wired client.
	fg.getInstallationStatus = http.StatusNotFound
	fg.getInstallationBody = `{"message":"Not Found"}`
	if _, err := c.GetRepoInstallation(context.Background(), RepoRef{Owner: "x", Name: "y"}); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("err = %v, want ErrNotInstalled", err)
	}
}

// TestNewWithSigner_SignError_Propagates covers the path where the App
// signer fails to mint a JWT: GetRepoInstallation must surface that error
// (wrapped) instead of reaching the wire. Exercises the fakeSigner.err
// injection the wiring test leaves unused.
func TestNewWithSigner_SignError_Propagates(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	signErr := errors.New("sign boom")
	signer := &fakeSigner{err: signErr}

	c := NewWithSigner(&stubTokens{token: "ghs_canned_token"}, signer)
	c.BaseURL = srv.URL

	_, err := c.GetRepoInstallation(context.Background(), RepoRef{Owner: "x", Name: "y"})
	if err == nil {
		t.Fatal("GetRepoInstallation: want error when signer.Sign fails, got nil")
	}
	if !errors.Is(err, signErr) {
		t.Errorf("err = %v, want it to wrap the signer error", err)
	}
	// The App-JWT mint failed, so no request should have reached the wire.
	if fg.gotAuth != "" {
		t.Errorf("Authorization = %q, want empty (request must not be sent when Sign fails)", fg.gotAuth)
	}
}

// comparePatchServer spins up an httptest server that answers the compare
// endpoint with the canned body and records the request line for the
// wiring assertions. Mirrors newTestClient's plumbing for ComparePatch.
func comparePatchServer(t *testing.T, status int, body string) (*Client, *struct {
	path   string
	accept string
}) {
	t.Helper()
	rec := &struct {
		path   string
		accept string
	}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.path = r.URL.Path
		rec.accept = r.Header.Get("Accept")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	return c, rec
}

func TestComparePatch_HappyPath(t *testing.T) {
	body := `{
		"total_commits": 2,
		"commits": [{"sha":"c1"},{"sha":"c2"}],
		"files": [
			{"filename":"a.go","status":"modified","changes":3,"patch":"@@ -1 +1 @@\n-a\n+b"},
			{"filename":"b.go","status":"added","changes":1,"patch":"@@ -0,0 +1 @@\n+new"},
			{"filename":"docs/a.yaml","previous_filename":"infra/specs/a.yaml","status":"renamed","changes":0}
		]
	}`
	c, rec := comparePatchServer(t, http.StatusOK, body)
	got, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(7), RepoRef{Owner: "o", Name: "r"}, "main", "fishhawk/run-abcd1234")
	if err != nil {
		t.Fatalf("ComparePatch: %v", err)
	}
	if !got.FilesComplete {
		t.Error("FilesComplete = false, want true")
	}
	if got.HeadSHA != "c2" {
		t.Errorf("HeadSHA = %q, want c2 (last commit)", got.HeadSHA)
	}
	if len(got.Files) != 3 {
		t.Fatalf("Files = %d, want 3", len(got.Files))
	}
	if got.Files[0].Path != "a.go" || got.Files[0].Status != "modified" || got.Files[0].PreviousPath != "" {
		t.Errorf("Files[0] = %+v, want a.go modified with no PreviousPath", got.Files[0])
	}
	if got.Files[1].Path != "b.go" || got.Files[1].Status != "added" || got.Files[1].PreviousPath != "" {
		t.Errorf("Files[1] = %+v, want b.go added with no PreviousPath", got.Files[1])
	}
	// The renamed row: previous_filename is decoded into PreviousPath, the
	// rename SOURCE the permission-drift check evaluates (#3935).
	// COUNTERFACTUAL (decode mutated to leave PreviousPath empty in
	// ComparePatch): the fixture's source infra/specs/a.yaml differs from
	// the destination docs/a.yaml, so an undecoded source reads "" here and
	// this assertion goes RED — observed `Files[2] = {Path:docs/a.yaml
	// Status:renamed PreviousPath:}, want PreviousPath infra/specs/a.yaml`.
	if got.Files[2].Path != "docs/a.yaml" || got.Files[2].Status != "renamed" {
		t.Errorf("Files[2] = %+v, want docs/a.yaml renamed", got.Files[2])
	}
	if got.Files[2].PreviousPath != "infra/specs/a.yaml" {
		t.Errorf("Files[2] = %+v, want PreviousPath infra/specs/a.yaml", got.Files[2])
	}
	// A rename with no content change carries no patch body and zero
	// changes, so it is neither hunked nor a truncation.
	if strings.Contains(got.Patch, "docs/a.yaml") {
		t.Errorf("Patch should omit a pure rename with no patch body: %q", got.Patch)
	}
	if !strings.Contains(got.Patch, "diff --git a/a.go b/a.go") ||
		!strings.Contains(got.Patch, "diff --git a/b.go b/b.go") {
		t.Errorf("Patch missing synthetic git headers: %q", got.Patch)
	}
	if !strings.Contains(got.Patch, "+b") || !strings.Contains(got.Patch, "+new") {
		t.Errorf("Patch missing hunk bodies: %q", got.Patch)
	}
	if got.Truncated {
		t.Errorf("Truncated = true, want false for a small comparison (reason %q)", got.TruncationReason)
	}
	if got.CommitsTruncated {
		t.Errorf("CommitsTruncated = true, want false when every commit is listed")
	}
	// Wiring: three-dot compare path + default JSON media type.
	if !strings.Contains(rec.path, "/compare/main...fishhawk/run-abcd1234") {
		t.Errorf("compare path = %q", rec.path)
	}
	if rec.accept != "application/vnd.github+json" {
		t.Errorf("Accept = %q", rec.accept)
	}
}

// TestComparePatch_CommitListingCapped (#3935): GitHub lists at most 250
// commits, so past the cap the last listed commit is not the head tip and
// CommitsTruncated says so; the file list is unaffected (Truncated stays
// false). COUNTERFACTUAL (the CommitsTruncated assignment in ComparePatch
// mutated to false): RED on "want true".
func TestComparePatch_CommitListingCapped(t *testing.T) {
	var commits []string
	for i := 0; i < 250; i++ {
		commits = append(commits, `{"sha":"c`+strconv.Itoa(i)+`"}`)
	}
	body := `{"total_commits":300,"commits":[` + strings.Join(commits, ",") + `],"files":[]}`
	c, _ := comparePatchServer(t, http.StatusOK, body)
	got, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(7), RepoRef{Owner: "o", Name: "r"}, "main", "branch")
	if err != nil {
		t.Fatalf("ComparePatch: %v", err)
	}
	if !got.FilesComplete {
		t.Error("FilesComplete = false, want true")
	}
	if !got.CommitsTruncated {
		t.Errorf("CommitsTruncated = false, want true for total_commits 300 with 250 listed")
	}
	if got.HeadSHA != "c249" || got.Truncated {
		t.Errorf("HeadSHA/Truncated = %q/%v, want the last LISTED commit c249 and no file truncation", got.HeadSHA, got.Truncated)
	}
}

func TestComparePatch_TruncatedFileCap(t *testing.T) {
	var files []string
	for i := 0; i < compareFilesCap; i++ {
		files = append(files, `{"filename":"f`+strconv.Itoa(i)+`.go","status":"modified","changes":1,"patch":"@@ -1 +1 @@\n-x\n+y"}`)
	}
	body := `{"total_commits":1,"commits":[{"sha":"head"}],"files":[` + strings.Join(files, ",") + `]}`
	c, _ := comparePatchServer(t, http.StatusOK, body)
	got, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(7), RepoRef{Owner: "o", Name: "r"}, "main", "head")
	if err != nil {
		t.Fatalf("ComparePatch: %v", err)
	}
	if got.FilesComplete {
		t.Error("FilesComplete = true, want false")
	}
	if !got.Truncated {
		t.Fatal("Truncated = false, want true at the 300-file cap")
	}
	if !strings.Contains(got.TruncationReason, "300-file compare cap") {
		t.Errorf("TruncationReason = %q, want the file-cap reason", got.TruncationReason)
	}
}

func TestComparePatch_TruncatedOmittedPatch(t *testing.T) {
	// A changed file (changes>0) whose patch body GitHub dropped (oversized).
	body := `{
		"total_commits": 1,
		"commits": [{"sha":"head"}],
		"files": [
			{"filename":"huge.go","status":"modified","changes":99999,"patch":""},
			{"filename":"img.png","status":"added","changes":0,"patch":""}
		]
	}`
	c, _ := comparePatchServer(t, http.StatusOK, body)
	got, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(7), RepoRef{Owner: "o", Name: "r"}, "main", "head")
	if err != nil {
		t.Fatalf("ComparePatch: %v", err)
	}
	if !got.FilesComplete {
		t.Error("FilesComplete = false, want true")
	}
	if !got.Truncated {
		t.Fatal("Truncated = false, want true for an omitted oversized patch")
	}
	if !strings.Contains(got.TruncationReason, "omitted") {
		t.Errorf("TruncationReason = %q, want the omitted-patch reason", got.TruncationReason)
	}
	// The binary file (changes==0, no patch) alone must NOT flag truncation —
	// covered implicitly: only huge.go trips it. Sanity: both files listed.
	if len(got.Files) != 2 {
		t.Errorf("Files = %d, want 2", len(got.Files))
	}
}

func TestComparePatch_BinaryOnlyNotTruncated(t *testing.T) {
	body := `{"total_commits":1,"commits":[{"sha":"h"}],"files":[{"filename":"img.png","status":"added","changes":0,"patch":""}]}`
	c, _ := comparePatchServer(t, http.StatusOK, body)
	got, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(7), RepoRef{Owner: "o", Name: "r"}, "main", "h")
	if err != nil {
		t.Fatalf("ComparePatch: %v", err)
	}
	if !got.FilesComplete {
		t.Error("FilesComplete = false, want true")
	}
	if got.Truncated {
		t.Errorf("Truncated = true for a binary-only diff (changes==0); want false")
	}
}

func TestComparePatch_FilesComplete(t *testing.T) {
	const (
		ahead         = `{"total_commits":1,"commits":[{"sha":"head"}]`
		rename        = `{"filename":"new","previous_filename":"old","status":"renamed","changes":1,"patch":"@@ -1 +1 @@\n-x\n+y"}`
		capReason     = "changed-file count reached GitHub's 300-file compare cap; files beyond the cap are not reviewed"
		omittedReason = "one or more changed-file patch bodies omitted by GitHub (oversized diff)"
	)
	renamed := ComparePatchFile{Path: "new", PreviousPath: "old", Status: "renamed"}
	check := func(t *testing.T, body, head string, files []ComparePatchFile, complete bool, reason string) string {
		t.Helper()
		c, _ := comparePatchServer(t, http.StatusOK, body)
		got, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(7), RepoRef{Owner: "o", Name: "r"}, "main", "branch")
		if err != nil {
			t.Fatal(err)
		}
		if got.FilesComplete != complete {
			t.Errorf("FilesComplete = %v, want %v (check forge/README.md and githubclient/README.md)", got.FilesComplete, complete)
		}
		if !slices.Equal(got.Files, files) {
			t.Errorf("Files differ from the wire rows (got %d, want %d)", len(got.Files), len(files))
		}
		if got.Truncated != (reason != "") || got.TruncationReason != reason {
			t.Errorf("Truncated = %v, reason = %q, want %v, %q", got.Truncated, got.TruncationReason, reason != "", reason)
		}
		if got.HeadSHA != head || got.CommitsTruncated {
			t.Errorf("HeadSHA = %q, CommitsTruncated = %v, want %q, false", got.HeadSHA, got.CommitsTruncated, head)
		}
		return got.Patch
	}
	for _, tc := range []struct {
		name, body, head string
		files            []ComparePatchFile
		complete         bool
		reason           string
	}{
		{"missing_files", ahead + `}`, "head", nil, false, ""},
		{"null_files", ahead + `,"files":null}`, "head", nil, false, ""},
		{"empty_files", ahead + `,"files":[]}`, "head", nil, true, ""},
		{"target_contains_head", `{"total_commits":0,"commits":[],"files":[]}`, "", nil, true, ""},
		{"blank_path", ahead + `,"files":[` + rename + `,{"filename":" ","status":"added"}]}`, "head",
			[]ComparePatchFile{renamed, {Path: " ", Status: "added"}}, false, ""},
		{"mixed_omitted_patch", ahead + `,"files":[` + rename + `,{"filename":"big","status":"modified","changes":99999}]}`, "head",
			[]ComparePatchFile{renamed, {Path: "big", Status: "modified"}}, true, omittedReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patch := check(t, tc.body, tc.head, tc.files, tc.complete, tc.reason)
			if tc.reason == omittedReason && patch != "diff --git a/new b/new\n@@ -1 +1 @@\n-x\n+y\n" {
				t.Errorf("unexpected mixed patch %q", patch)
			}
		})
	}
	for _, n := range []int{299, 300, 301} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			rows := []string{rename}
			files := []ComparePatchFile{renamed}
			for i := 1; i < n; i++ {
				path := "f" + strconv.Itoa(i)
				rows = append(rows, `{"filename":"`+path+`","status":"added","changes":1,"patch":"@@ -0,0 +1 @@\n+y"}`)
				files = append(files, ComparePatchFile{Path: path, Status: "added"})
			}
			reason := ""
			if n >= 300 {
				reason = capReason
			}
			patch := check(t, ahead+`,"files":[`+strings.Join(rows, ",")+`]}`, "head", files, n < 300, reason)
			if count := strings.Count(patch, "diff --git "); count != n {
				t.Errorf("got %d hunks, want %d", count, n)
			}
		})
	}
}

func TestComparePatch_NotFound(t *testing.T) {
	c, _ := comparePatchServer(t, http.StatusNotFound, `{"message":"Not Found"}`)
	_, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(7), RepoRef{Owner: "o", Name: "r"}, "main", "head")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestComparePatch_Validation(t *testing.T) {
	c := New(&stubTokens{})
	if _, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "o", Name: "r"}, "", "head"); err == nil {
		t.Error("empty base: want error")
	}
	if _, err := c.ComparePatch(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{}, "main", "head"); err == nil {
		t.Error("empty repo: want error")
	}
}

// fanInClient wires a Client to a one-off httptest server that serves the
// three fan-in primitives (GetBranchSHA / CreateRef / MergeBranch) with
// per-route programmable status + body, recording the last request seen
// on each route. The single mux lets one test exercise the create-then-
// merge sequence while asserting the exact paths/bodies.
func fanInClient(t *testing.T) (*Client, *fanInCapture) {
	t.Helper()
	cap := &fanInCapture{
		getRefStatus: http.StatusOK,
		createStatus: http.StatusCreated,
		mergeStatus:  http.StatusCreated,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/ref/heads/{branch...}",
		func(w http.ResponseWriter, r *http.Request) {
			cap.getRefPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(cap.getRefStatus)
			_, _ = io.WriteString(w, cap.getRefBody)
		})
	mux.HandleFunc("POST /repos/{owner}/{repo}/git/refs",
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &cap.createBody)
			cap.createCalls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(cap.createStatus)
			_, _ = io.WriteString(w, cap.createRespBody)
		})
	mux.HandleFunc("POST /repos/{owner}/{repo}/merges",
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &cap.mergeBody)
			cap.mergeCalls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(cap.mergeStatus)
			_, _ = io.WriteString(w, cap.mergeRespBody)
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{
		BaseURL: srv.URL,
		Tokens:  &stubTokens{token: "ghs_canned_token"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
	}
	return c, cap
}

type fanInCapture struct {
	getRefStatus int
	getRefBody   string
	getRefPath   string

	createStatus   int
	createRespBody string
	createCalls    int
	createBody     struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}

	mergeStatus   int
	mergeRespBody string
	mergeCalls    int
	mergeBody     struct {
		Base          string `json:"base"`
		Head          string `json:"head"`
		CommitMessage string `json:"commit_message"`
	}
}

func TestGetBranchSHA_Found(t *testing.T) {
	c, cap := fanInClient(t)
	cap.getRefStatus = http.StatusOK
	cap.getRefBody = `{"ref":"refs/heads/fishhawk/run-abc","object":{"sha":"sha123"}}`

	sha, exists, err := c.GetBranchSHA(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "fishhawk/run-abc")
	if err != nil {
		t.Fatalf("GetBranchSHA: %v", err)
	}
	if !exists {
		t.Fatal("exists = false, want true")
	}
	if sha != "sha123" {
		t.Errorf("sha = %q, want sha123", sha)
	}
	if want := "/repos/x/y/git/ref/heads/fishhawk/run-abc"; cap.getRefPath != want {
		t.Errorf("path = %q, want %q", cap.getRefPath, want)
	}
}

func TestGetBranchSHA_Absent(t *testing.T) {
	c, cap := fanInClient(t)
	cap.getRefStatus = http.StatusNotFound
	cap.getRefBody = `{"message":"Not Found"}`

	sha, exists, err := c.GetBranchSHA(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "missing")
	if err != nil {
		t.Fatalf("GetBranchSHA on 404 should not error, got %v", err)
	}
	if exists {
		t.Error("exists = true, want false on 404")
	}
	if sha != "" {
		t.Errorf("sha = %q, want empty on 404", sha)
	}
}

func TestGetBranchSHA_Forbidden(t *testing.T) {
	c, cap := fanInClient(t)
	cap.getRefStatus = http.StatusForbidden
	cap.getRefBody = `{"message":"Forbidden"}`

	_, _, err := c.GetBranchSHA(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "b")
	if err == nil || !errors.Is(err, ErrForbidden) {
		t.Errorf("err = %v, want ErrForbidden", err)
	}
}

func TestCreateRef_Created(t *testing.T) {
	c, cap := fanInClient(t)
	cap.createStatus = http.StatusCreated
	cap.createRespBody = `{"ref":"refs/heads/fishhawk/run-abc"}`

	err := c.CreateRef(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "fishhawk/run-abc", "basesha")
	if err != nil {
		t.Fatalf("CreateRef: %v", err)
	}
	if cap.createBody.Ref != "refs/heads/fishhawk/run-abc" {
		t.Errorf("ref = %q, want refs/heads/fishhawk/run-abc", cap.createBody.Ref)
	}
	if cap.createBody.SHA != "basesha" {
		t.Errorf("sha = %q, want basesha", cap.createBody.SHA)
	}
}

func TestCreateRef_AlreadyExistsIsNoOp(t *testing.T) {
	c, cap := fanInClient(t)
	cap.createStatus = http.StatusUnprocessableEntity
	cap.createRespBody = `{"message":"Reference already exists"}`

	// A re-entrant fan-in pass that finds the consolidated branch already
	// created must treat the 422 as a benign no-op, not a failure.
	err := c.CreateRef(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "fishhawk/run-abc", "basesha")
	if err != nil {
		t.Fatalf("CreateRef on 'already exists' should be a no-op, got %v", err)
	}
}

func TestCreateRef_OtherValidationError(t *testing.T) {
	c, cap := fanInClient(t)
	cap.createStatus = http.StatusUnprocessableEntity
	cap.createRespBody = `{"message":"Invalid request: sha is not a valid object"}`

	err := c.CreateRef(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "fishhawk/run-abc", "bad")
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation for a non-duplicate 422", err)
	}
}

func TestMergeBranch_Merged(t *testing.T) {
	c, cap := fanInClient(t)
	cap.mergeStatus = http.StatusCreated
	cap.mergeRespBody = `{"sha":"mergecommit"}`

	sha, err := c.MergeBranch(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "fishhawk/run-abc", "fishhawk/run-abc/slice-0", "Integrate slice 0")
	if err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}
	// The 201 body's sha is the integration merge commit recorded for the
	// ADR-035 lineage ledger (#1459).
	if sha != "mergecommit" {
		t.Errorf("merge sha = %q, want mergecommit", sha)
	}
	if cap.mergeBody.Base != "fishhawk/run-abc" || cap.mergeBody.Head != "fishhawk/run-abc/slice-0" {
		t.Errorf("merge body base/head = %q/%q", cap.mergeBody.Base, cap.mergeBody.Head)
	}
	if cap.mergeBody.CommitMessage != "Integrate slice 0" {
		t.Errorf("commit_message = %q", cap.mergeBody.CommitMessage)
	}
}

func TestMergeBranch_MergedMissingSHAIsBenign(t *testing.T) {
	c, cap := fanInClient(t)
	cap.mergeStatus = http.StatusCreated
	// A 201 whose body lacks/garbles the sha must NOT wedge a fan-in whose
	// merge already happened — decode defensively to ("", nil) (#1459).
	cap.mergeRespBody = `{"not_a_sha":true}`

	sha, err := c.MergeBranch(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "base", "head", "msg")
	if err != nil {
		t.Fatalf("MergeBranch 201 with absent sha should be nil error, got %v", err)
	}
	if sha != "" {
		t.Errorf("merge sha = %q, want empty when 201 body has no sha", sha)
	}
}

func TestMergeBranch_NothingToMerge(t *testing.T) {
	c, cap := fanInClient(t)
	cap.mergeStatus = http.StatusNoContent

	// 204 = base already contains head — idempotent success for a
	// re-entrant fan-in pass over an already-integrated slice; no merge
	// commit was created, so the SHA is empty.
	sha, err := c.MergeBranch(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "base", "head", "msg")
	if err != nil {
		t.Fatalf("MergeBranch 204 should be nil, got %v", err)
	}
	if sha != "" {
		t.Errorf("merge sha = %q, want empty on 204", sha)
	}
}

func TestMergeBranch_Conflict(t *testing.T) {
	c, cap := fanInClient(t)
	cap.mergeStatus = http.StatusConflict
	cap.mergeRespBody = `{"message":"Merge conflict"}`

	sha, err := c.MergeBranch(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "base", "head", "msg")
	if err == nil || !errors.Is(err, ErrMergeConflict) {
		t.Errorf("err = %v, want ErrMergeConflict on 409", err)
	}
	if sha != "" {
		t.Errorf("merge sha = %q, want empty on conflict", sha)
	}
}

func TestMergeBranch_NotFound(t *testing.T) {
	c, cap := fanInClient(t)
	cap.mergeStatus = http.StatusNotFound
	cap.mergeRespBody = `{"message":"Not Found"}`

	sha, err := c.MergeBranch(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "base", "missing", "msg")
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound on 404", err)
	}
	if sha != "" {
		t.Errorf("merge sha = %q, want empty on not found", sha)
	}
}

func TestMergeBranch_Validation(t *testing.T) {
	c, cap := fanInClient(t)
	cap.mergeStatus = http.StatusUnprocessableEntity
	cap.mergeRespBody = `{"message":"Validation Failed"}`

	sha, err := c.MergeBranch(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "base", "head", "msg")
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation on 422", err)
	}
	if sha != "" {
		t.Errorf("merge sha = %q, want empty on validation error", sha)
	}
}

// --- Release publish integration (E33.3 / #1588) ---

// releaseServer spins up an httptest server answering a single canned
// status+body and recording the request line, for the Release GET/PATCH/DELETE
// methods that target the REST API host.
func releaseServer(t *testing.T, status int, body string) (*Client, *struct {
	method      string
	path        string
	rawQuery    string
	contentType string
	reqBody     []byte
}) {
	t.Helper()
	rec := &struct {
		method      string
		path        string
		rawQuery    string
		contentType string
		reqBody     []byte
	}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.rawQuery = r.URL.RawQuery
		rec.contentType = r.Header.Get("Content-Type")
		rec.reqBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	return c, rec
}

func TestGetReleaseByTag_HappyPath(t *testing.T) {
	body := `{"id":555,"tag_name":"v1.2.3","body":"old notes","html_url":"https://github.com/o/r/releases/tag/v1.2.3","assets":[{"id":9001,"name":"release-notes.md","digest":"sha256:abc123"},{"id":9002,"name":"binary.tar.gz","digest":null}]}`
	c, rec := releaseServer(t, http.StatusOK, body)
	rel, err := c.GetReleaseByTag(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, "v1.2.3")
	if err != nil {
		t.Fatalf("GetReleaseByTag: %v", err)
	}
	if rel.ID != 555 || rel.TagName != "v1.2.3" || rel.Body != "old notes" {
		t.Errorf("release = %+v", rel)
	}
	if rel.HTMLURL != "https://github.com/o/r/releases/tag/v1.2.3" {
		t.Errorf("html_url = %q", rel.HTMLURL)
	}
	if len(rel.Assets) != 2 || rel.Assets[0].ID != 9001 || rel.Assets[0].Name != "release-notes.md" {
		t.Errorf("assets = %+v", rel.Assets)
	}
	if len(rel.Assets) == 2 && (rel.Assets[0].Digest != "sha256:abc123" || rel.Assets[1].Digest != "") {
		t.Errorf("asset digests = %q, %q; want sha256:abc123 and empty", rel.Assets[0].Digest, rel.Assets[1].Digest)
	}
	if rec.method != http.MethodGet || rec.path != "/repos/o/r/releases/tags/v1.2.3" {
		t.Errorf("request = %s %s", rec.method, rec.path)
	}
}

// TestGetReleaseByTag_Immutable pins the decode of GitHub's `immutable` flag
// (#4521), which the publish path branches on: true when the payload says so,
// false when the payload omits the field.
func TestGetReleaseByTag_Immutable(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"immutable", `{"id":555,"tag_name":"v1.2.3","immutable":true}`, true},
		{"field-absent", `{"id":555,"tag_name":"v1.2.3"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := releaseServer(t, http.StatusOK, tc.body)
			rel, err := c.GetReleaseByTag(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, "v1.2.3")
			if err != nil {
				t.Fatalf("GetReleaseByTag: %v", err)
			}
			if rel.Immutable != tc.want {
				t.Errorf("Immutable = %v, want %v", rel.Immutable, tc.want)
			}
		})
	}
}

func TestGetReleaseByTag_NotFound(t *testing.T) {
	c, _ := releaseServer(t, http.StatusNotFound, `{"message":"Not Found"}`)
	_, err := c.GetReleaseByTag(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, "v9.9.9")
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestGetReleaseByTag_Validation(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	if _, err := c.GetReleaseByTag(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Name: "r"}, "v1"); err == nil ||
		!strings.Contains(err.Error(), "owner and name") {
		t.Errorf("missing owner err = %v", err)
	}
	if _, err := c.GetReleaseByTag(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "o", Name: "r"}, ""); err == nil ||
		!strings.Contains(err.Error(), "tag is required") {
		t.Errorf("missing tag err = %v", err)
	}
}

func TestUpdateReleaseBody_HappyPath(t *testing.T) {
	c, rec := releaseServer(t, http.StatusOK, `{"id":555}`)
	if err := c.UpdateReleaseBody(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 555, "new release notes"); err != nil {
		t.Fatalf("UpdateReleaseBody: %v", err)
	}
	if rec.method != http.MethodPatch || rec.path != "/repos/o/r/releases/555" {
		t.Errorf("request = %s %s", rec.method, rec.path)
	}
	if rec.contentType != "application/json" {
		t.Errorf("content-type = %q", rec.contentType)
	}
	var got map[string]string
	if err := json.Unmarshal(rec.reqBody, &got); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if got["body"] != "new release notes" {
		t.Errorf("body field = %q", got["body"])
	}
}

func TestUpdateReleaseBody_Errors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"forbidden", http.StatusForbidden, ErrForbidden},
		{"not-found", http.StatusNotFound, ErrNotFound},
		{"validation", http.StatusUnprocessableEntity, ErrValidation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := releaseServer(t, tc.status, `{"message":"boom"}`)
			err := c.UpdateReleaseBody(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 555, "b")
			if err == nil || !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestUpdateReleaseBody_Validation(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	if err := c.UpdateReleaseBody(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "o", Name: "r"}, 0, "b"); err == nil ||
		!strings.Contains(err.Error(), "release id must be") {
		t.Errorf("zero release id err = %v", err)
	}
}

func TestDeleteReleaseAsset_HappyPath(t *testing.T) {
	c, rec := releaseServer(t, http.StatusNoContent, "")
	if err := c.DeleteReleaseAsset(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 9001); err != nil {
		t.Fatalf("DeleteReleaseAsset: %v", err)
	}
	if rec.method != http.MethodDelete || rec.path != "/repos/o/r/releases/assets/9001" {
		t.Errorf("request = %s %s", rec.method, rec.path)
	}
}

func TestDeleteReleaseAsset_Errors(t *testing.T) {
	c, _ := releaseServer(t, http.StatusNotFound, `{"message":"Not Found"}`)
	err := c.DeleteReleaseAsset(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 9001)
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	cc := &Client{Tokens: &stubTokens{}}
	if err := cc.DeleteReleaseAsset(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "o", Name: "r"}, 0); err == nil ||
		!strings.Contains(err.Error(), "asset id must be") {
		t.Errorf("zero asset id err = %v", err)
	}
}

// TestUploadReleaseAsset_TargetsUploadHost is the load-bearing wiring assertion
// from the plan's risk note: the asset POST must hit the SEPARATE upload host
// (UploadBaseURL), NOT the REST API host (BaseURL). Two recording servers prove
// it — the upload server receives the request and the api server receives none.
func TestUploadReleaseAsset_TargetsUploadHost(t *testing.T) {
	var apiHits int
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiHits++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(apiSrv.Close)

	rec := &struct {
		method      string
		path        string
		rawQuery    string
		contentType string
		body        []byte
	}{}
	uploadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.rawQuery = r.URL.RawQuery
		rec.contentType = r.Header.Get("Content-Type")
		rec.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1,"name":"release-notes.md"}`)
	}))
	t.Cleanup(uploadSrv.Close)

	c, _ := newTestClient(t, apiSrv, nil)
	c.UploadBaseURL = uploadSrv.URL

	data := []byte("# Release notes\n\nbody")
	if err := c.UploadReleaseAsset(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 555,
		"release-notes.md", "text/markdown", data); err != nil {
		t.Fatalf("UploadReleaseAsset: %v", err)
	}
	if apiHits != 0 {
		t.Errorf("api host received %d requests, want 0 (upload must target the upload host)", apiHits)
	}
	if rec.method != http.MethodPost || rec.path != "/repos/o/r/releases/555/assets" {
		t.Errorf("upload request = %s %s", rec.method, rec.path)
	}
	if rec.rawQuery != "name=release-notes.md" {
		t.Errorf("query = %q, want name=release-notes.md", rec.rawQuery)
	}
	if rec.contentType != "text/markdown" {
		t.Errorf("content-type = %q, want text/markdown", rec.contentType)
	}
	if !bytes.Equal(rec.body, data) {
		t.Errorf("uploaded body = %q, want %q", rec.body, data)
	}
}

func TestUploadReleaseAsset_Errors(t *testing.T) {
	// Point UploadBaseURL at a server that rejects with 422 (asset name clash).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"message":"already_exists"}`)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	c.UploadBaseURL = srv.URL
	err := c.UploadReleaseAsset(context.Background(), forge.FromGitHubInstallationID(42), RepoRef{Owner: "o", Name: "r"}, 555,
		"release-notes.md", "text/markdown", []byte("x"))
	if err == nil || !errors.Is(err, ErrValidation) {
		t.Errorf("err = %v, want ErrValidation", err)
	}

	cc := &Client{Tokens: &stubTokens{}}
	if err := cc.UploadReleaseAsset(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{Owner: "o", Name: "r"}, 555, "", "text/markdown", nil); err == nil ||
		!strings.Contains(err.Error(), "asset name is required") {
		t.Errorf("missing name err = %v", err)
	}
}

// --- Per-installation REST base-URL routing (Mode 2, E44.16 / #2094) ---------
//
// These tests pin the buildRequest choke-point override: the resolver ->
// buildRequest -> outbound-host cross-boundary path, the per-mode fail-closed
// contract, the deployment-default backward-compat path, and the URL-prefix
// rewrite gate (API base rewritten; upload host + static-token GraphQL not).

// perInstallCSServer serves GET .../code-scanning/alerts with an empty findings
// array, recording the request count and the Authorization header seen. The
// code-scanning read is an out-of-scope sibling method (codescanning.go),
// deliberately used to prove the override applies at the shared buildRequest
// choke point without editing that file. tls picks an https listener (required
// to exercise a resolved https override host).
func perInstallCSServer(t *testing.T, tls bool) (srv *httptest.Server, count *int, gotAuth *string) {
	t.Helper()
	var n int
	var auth string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/code-scanning/alerts",
		func(w http.ResponseWriter, r *http.Request) {
			n++
			auth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "[]")
		})
	if tls {
		srv = httptest.NewTLSServer(mux)
	} else {
		srv = httptest.NewServer(mux)
	}
	t.Cleanup(srv.Close)
	return srv, &n, &auth
}

// anyHostClient trusts srv's TLS cert but dials srv's listener for EVERY host.
// A wrongly-admitted resolved host (e.g. a look-alike) would therefore actually
// reach srv, making the "no request reached any server" fail-closed assertions
// detect real credential transmission rather than a DNS/connection failure.
func anyHostClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	client := srv.Client()
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("srv.Client() transport is %T, want *http.Transport", client.Transport)
	}
	addr := srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.TLSClientConfig.InsecureSkipVerify = true
	return client
}

// TestClient_ResolveBaseURL_RoutesToResolvedHost is the cross-boundary happy
// path: a resolved forge base URL makes a real public method (a code-scanning
// read, routed through the buildRequest choke point) hit the resolved host, not
// the deployment default. Proves the override reaches the wire and carries the
// installation token, and that the resolver is keyed on the stringified id.
func TestClient_ResolveBaseURL_RoutesToResolvedHost(t *testing.T) {
	overrideSrv, overrideCount, overrideAuth := perInstallCSServer(t, true)
	defaultSrv, defaultCount, _ := perInstallCSServer(t, false)

	c := &Client{
		BaseURL: defaultSrv.URL,
		Tokens:  &stubTokens{token: "ghs_canned_token"},
		HTTP:    overrideSrv.Client(), // trust the override host's TLS cert
	}
	var gotRef string
	c.ResolveBaseURL = func(_ context.Context, ref string) (string, error) {
		gotRef = ref
		return overrideSrv.URL, nil
	}

	if _, err := c.ListCodeScanningAlerts(context.Background(),
		forge.FromGitHubInstallationID(77), RepoRef{Owner: "x", Name: "y"}, "main"); err != nil {
		t.Fatalf("ListCodeScanningAlerts: %v", err)
	}
	if gotRef != "77" {
		t.Errorf("ResolveBaseURL got installationRef = %q, want \"77\"", gotRef)
	}
	if *overrideCount != 1 {
		t.Errorf("override host received %d requests, want 1", *overrideCount)
	}
	if *defaultCount != 0 {
		t.Errorf("default host received %d requests, want 0 (override should win)", *defaultCount)
	}
	if *overrideAuth != "Bearer ghs_canned_token" {
		t.Errorf("override host Authorization = %q, want the installation token", *overrideAuth)
	}
}

// TestClient_ResolveBaseURL_FailClosed pins the per-mode fail-closed contract
// (#2094 binding condition 1): a resolver DB fault, a disallowed host, and a
// bad scheme each FAIL the request before the installation token ships, and NO
// outbound request reaches any server. anyHostClient dials the fake for every
// host, so a wrongly-admitted override would actually land — count==0 and an
// empty Authorization prove the credential never shipped.
func TestClient_ResolveBaseURL_FailClosed(t *testing.T) {
	sentinel := errors.New("db unavailable")
	cases := []struct {
		name            string
		allowlist       []string
		resolve         func(context.Context, string) (string, error)
		wantErrContains string
	}{
		{
			name:    "resolver db fault",
			resolve: func(context.Context, string) (string, error) { return "", sentinel },
		},
		{
			name:            "disallowed host (allowlist miss)",
			allowlist:       []string{"acme.ghe.com"},
			resolve:         func(context.Context, string) (string, error) { return "https://notghe.com", nil },
			wantErrContains: "allowlist",
		},
		{
			name:    "bad scheme (http, no TLS)",
			resolve: func(context.Context, string) (string, error) { return "http://evil.example.com", nil },
		},
		{
			name:    "malformed override (missing host)",
			resolve: func(context.Context, string) (string, error) { return "https://", nil },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, count, gotAuth := perInstallCSServer(t, true)
			c := &Client{
				// BaseURL empty → DefaultBaseURL; the code-scanning URL is prefixed
				// by the API base, so the rewrite gate is entered and the
				// fail-closed branch is genuinely exercised.
				Tokens:                   &stubTokens{token: "ghs_canned_token"},
				HTTP:                     anyHostClient(t, srv),
				AllowedInstallationHosts: tc.allowlist,
				ResolveBaseURL:           tc.resolve,
			}
			_, err := c.ListCodeScanningAlerts(context.Background(),
				forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "main")
			if err == nil {
				t.Fatal("ListCodeScanningAlerts succeeded, want a fail-closed error")
			}
			if tc.name == "resolver db fault" && !errors.Is(err, sentinel) {
				t.Errorf("err = %v, want it to wrap the resolver error", err)
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Errorf("err = %v, want it to contain %q", err, tc.wantErrContains)
			}
			if *count != 0 {
				t.Errorf("server received %d requests, want 0 (fail-closed, no request issued)", *count)
			}
			if *gotAuth != "" {
				t.Errorf("server saw Authorization = %q, want empty (token must never ship on fail-closed)", *gotAuth)
			}
		})
	}
}

// TestClient_ResolveBaseURL_BackwardCompat pins the deployment-default posture:
// a nil resolver and an empty resolved base (NULL column / unknown
// installation) both leave the request on the deployment default host,
// byte-identical to Mode 1.
func TestClient_ResolveBaseURL_BackwardCompat(t *testing.T) {
	t.Run("nil resolver", func(t *testing.T) {
		defaultSrv, count, _ := perInstallCSServer(t, false)
		c := &Client{
			BaseURL: defaultSrv.URL,
			Tokens:  &stubTokens{token: "ghs_canned_token"},
			HTTP:    &http.Client{Timeout: 5 * time.Second},
		}
		if _, err := c.ListCodeScanningAlerts(context.Background(),
			forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "main"); err != nil {
			t.Fatalf("ListCodeScanningAlerts: %v", err)
		}
		if *count != 1 {
			t.Errorf("default host received %d requests, want 1 (nil resolver → default)", *count)
		}
	})
	t.Run("empty resolved base", func(t *testing.T) {
		defaultSrv, count, _ := perInstallCSServer(t, false)
		consulted := false
		c := &Client{
			BaseURL: defaultSrv.URL,
			Tokens:  &stubTokens{token: "ghs_canned_token"},
			HTTP:    &http.Client{Timeout: 5 * time.Second},
			ResolveBaseURL: func(context.Context, string) (string, error) {
				consulted = true
				return "", nil
			},
		}
		if _, err := c.ListCodeScanningAlerts(context.Background(),
			forge.FromGitHubInstallationID(1), RepoRef{Owner: "x", Name: "y"}, "main"); err != nil {
			t.Fatalf("ListCodeScanningAlerts: %v", err)
		}
		if !consulted {
			t.Error("resolver was not consulted, want it consulted for the empty-override branch")
		}
		if *count != 1 {
			t.Errorf("default host received %d requests, want 1 (empty override → default)", *count)
		}
	})
}

// TestApplyInstallationBaseURL_RewriteGate pins #2094 binding condition 3 at the
// choke point: the rewrite is gated on the request URL's prefix (API base vs
// upload base), NOT on which caller issued it. An installation-scoped GraphQL
// URL (API base, via buildRequest) IS rewritten; a REST API path IS rewritten;
// a release-asset upload URL (upload base) is NOT.
func TestApplyInstallationBaseURL_RewriteGate(t *testing.T) {
	c := &Client{
		BaseURL:       "https://api.github.com",
		UploadBaseURL: "https://uploads.github.com",
		ResolveBaseURL: func(context.Context, string) (string, error) {
			return "https://acme.ghe.com", nil
		},
	}
	ctx := context.Background()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "installation graphql via buildRequest is rewritten",
			in:   c.endpoint("/graphql"),
			want: "https://acme.ghe.com/graphql",
		},
		{
			name: "rest api path is rewritten",
			in:   c.endpoint("/repos/x/y/contents/z"),
			want: "https://acme.ghe.com/repos/x/y/contents/z",
		},
		{
			name: "upload host is NOT rewritten",
			in:   c.uploadEndpoint("/repos/x/y/releases/1/assets?name=n"),
			want: "https://uploads.github.com/repos/x/y/releases/1/assets?name=n",
		},
		{
			// Security (fix-up): a look-alike host that merely shares the API
			// base as a TEXTUAL prefix is a DIFFERENT host and must never be
			// rewritten — otherwise the installation token would ship to the
			// resolved installation host on a request bound for evil.example.
			// A bare strings.HasPrefix gate would misclassify this; the
			// host+path-boundary check (urlTargetsBase) rejects it.
			name: "look-alike host (shared textual prefix) is NOT rewritten",
			in:   "https://api.github.com.evil.example/repos/x/y",
			want: "https://api.github.com.evil.example/repos/x/y",
		},
		{
			name: "unrelated other-host URL is NOT rewritten",
			in:   "https://example.com/repos/x/y",
			want: "https://example.com/repos/x/y",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.applyInstallationBaseURL(ctx, tc.in, 5)
			if err != nil {
				t.Fatalf("applyInstallationBaseURL: %v", err)
			}
			if got != tc.want {
				t.Errorf("applyInstallationBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestClient_StaticTokenPath_NotRewritten pins #2094 binding condition 3's
// carve-out on the static-token (buildStaticTokenRequest) path specifically:
// user-owned-Projects GraphQL authenticates with the static ProjectsToken and
// is NOT installation-scoped, so it must bypass the per-installation resolver
// entirely. A resolver that would FAIL CLOSED if consulted is wired in; the
// request still lands on the default host, proving the static-token path never
// reaches applyInstallationBaseURL.
func TestClient_StaticTokenPath_NotRewritten(t *testing.T) {
	pf, c := newProjectsFake(t)
	c.ProjectsToken = "pat_projects"
	pf.graphqlByOp["AddItem"] = `{"data":{"addProjectV2ItemById":{"item":{"id":"ITEM"}}}}`
	c.ResolveBaseURL = func(context.Context, string) (string, error) {
		return "", errors.New("resolver must not be consulted on the static-token path")
	}

	ctx := WithProjectsToken(context.Background())
	if _, err := c.AddProjectItem(ctx, forge.FromGitHubInstallationID(7), "PROJ", "ISSUE_NODE"); err != nil {
		t.Fatalf("AddProjectItem: %v (static-token path must bypass the per-installation resolver)", err)
	}
	if pf.gotGraphQLAuth != "Bearer pat_projects" {
		t.Errorf("Authorization = %q, want the projects token on the default host", pf.gotGraphQLAuth)
	}
}

// TestApplyInstallationBaseURL_ResolvedBaseShapes pins the URL-surgery edges the
// applyInstallationBaseURL doc comment promises but the rewrite-gate/cross-
// boundary tests (bare-host httptest URLs) leave uncovered (#2094 fix-up): a
// resolved base carrying its OWN path prefix (GHES-style .../api/v3) is honored
// by APPENDING the endpoint remainder, and a trailing slash on the resolved
// base — bare-host or path-carrying — is trimmed so it behaves identically to
// the no-slash form.
func TestApplyInstallationBaseURL_ResolvedBaseShapes(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		resolved string
		want     string
	}{
		{
			name:     "bare host, no trailing slash",
			resolved: "https://acme.ghe.com",
			want:     "https://acme.ghe.com/repos/x/y/contents/z",
		},
		{
			name:     "bare host, trailing slash is trimmed",
			resolved: "https://acme.ghe.com/",
			want:     "https://acme.ghe.com/repos/x/y/contents/z",
		},
		{
			name:     "path-carrying override (GHES /api/v3) appends the remainder",
			resolved: "https://acme.ghe.com/api/v3",
			want:     "https://acme.ghe.com/api/v3/repos/x/y/contents/z",
		},
		{
			name:     "path-carrying override with trailing slash is trimmed",
			resolved: "https://acme.ghe.com/api/v3/",
			want:     "https://acme.ghe.com/api/v3/repos/x/y/contents/z",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{
				BaseURL: "https://api.github.com",
				ResolveBaseURL: func(context.Context, string) (string, error) {
					return tc.resolved, nil
				},
			}
			got, err := c.applyInstallationBaseURL(ctx, c.endpoint("/repos/x/y/contents/z"), 5)
			if err != nil {
				t.Fatalf("applyInstallationBaseURL: %v", err)
			}
			if got != tc.want {
				t.Errorf("applyInstallationBaseURL(resolved=%q) = %q, want %q", tc.resolved, got, tc.want)
			}
		})
	}
}

// ---- Retry transport (#2167 / E48.45) ----

// recordingTransport is a base RoundTripper that records each request (method +
// body) and returns canned responses in order (the last repeats). It never
// dials, so retries are observed purely by call count.
type recordingTransport struct {
	responses []stubResp
	calls     int
	methods   []string
	bodies    []string
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
		_ = req.Body.Close()
	}
	rt.methods = append(rt.methods, req.Method)
	rt.bodies = append(rt.bodies, body)
	i := rt.calls
	rt.calls++
	if i >= len(rt.responses) {
		i = len(rt.responses) - 1
	}
	r := rt.responses[i]
	h := http.Header{}
	for k, v := range r.headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: r.code,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(r.body)),
		Request:    req,
	}, nil
}

// stubResp is one canned response for recordingTransport.
type stubResp struct {
	code    int
	body    string
	headers map[string]string
}

func newTestRetryTransport(base http.RoundTripper) *retryTransport {
	return &retryTransport{
		base:        base,
		maxRetries:  3,
		backoffBase: time.Microsecond,
		maxDelay:    time.Second,
		sleeper:     func(context.Context, time.Duration) error { return nil },
		now:         time.Now,
	}
}

func retryTestClient(rt *retryTransport) *Client {
	return &Client{
		Tokens: &stubTokens{token: "ghs_canned_token"},
		HTTP:   &http.Client{Transport: rt},
	}
}

// A GET read absorbs a transient 500 and succeeds on the retry.
func TestRetryTransport_GetRetried(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{"message":"down"}`},
		{code: http.StatusOK, body: `[]`},
	}}
	c := retryTestClient(newTestRetryTransport(base))

	_, err := c.ListOpenPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main")
	if err != nil {
		t.Fatalf("ListOpenPullRequestsByHead: %v", err)
	}
	if base.calls != 2 {
		t.Errorf("calls = %d, want 2 (one retry)", base.calls)
	}
}

// An allowlisted create-PR POST absorbs a 500 and replays a BYTE-IDENTICAL body.
func TestRetryTransport_CreatePRRetried_ByteIdenticalBody(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{"message":"down"}`},
		{code: http.StatusCreated, body: `{"number":5,"html_url":"https://x/5","node_id":"n","state":"open","head":{"sha":"abc"}}`},
	}}
	c := retryTestClient(newTestRetryTransport(base))

	pr, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body")
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if pr.Number != 5 {
		t.Errorf("Number = %d, want 5", pr.Number)
	}
	if base.calls != 2 {
		t.Fatalf("calls = %d, want 2 (one retry)", base.calls)
	}
	if base.methods[0] != http.MethodPost || base.methods[1] != http.MethodPost {
		t.Errorf("methods = %v, want two POSTs", base.methods)
	}
	if base.bodies[0] != base.bodies[1] {
		t.Errorf("replayed body differs:\n first=%q\nsecond=%q", base.bodies[0], base.bodies[1])
	}
	if base.bodies[0] == "" {
		t.Error("replayed body was empty; GetBody rewind failed")
	}
}

// A non-allowlisted mutation POST (issue-comment) is NOT retried on a 5xx.
func TestRetryTransport_IssueCommentNotRetried(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{"message":"down"}`},
	}}
	c := retryTestClient(newTestRetryTransport(base))

	_, err := c.CreateIssueComment(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 7, "a comment")
	if err == nil {
		t.Fatal("expected error")
	}
	if base.calls != 1 {
		t.Errorf("calls = %d, want 1 (issue-comment POST must not be retried)", base.calls)
	}
}

// A non-retryable 404 returns promptly with no retry.
func TestRetryTransport_NonRetryable404(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusNotFound, body: `{"message":"nope"}`},
	}}
	c := retryTestClient(newTestRetryTransport(base))

	_, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body")
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if base.calls != 1 {
		t.Errorf("calls = %d, want 1 (no retry)", base.calls)
	}
}

// A sustained 500 exhausts bounded retries (calls == maxRetries+1) and returns
// the classified error promptly.
func TestRetryTransport_SustainedExhausts(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{"message":"down"}`},
	}}
	rt := newTestRetryTransport(base)
	rt.maxRetries = 2
	c := retryTestClient(rt)

	_, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body")
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("err = %v, want a 500 error", err)
	}
	if base.calls != 3 {
		t.Errorf("calls = %d, want 3 (maxRetries+1)", base.calls)
	}
}

// A bodyless (nil GetBody) marked POST is NOT retried: the transport cannot
// safely replay it. Exercised directly since buildRequest always sets GetBody.
func TestRetryTransport_BodylessPOSTNotRetried(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{"message":"down"}`},
	}}
	rt := newTestRetryTransport(base)

	req, err := http.NewRequestWithContext(withRetryableMutation(context.Background()),
		http.MethodPost, "https://api.github.com/x", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.GetBody = nil // force the no-replay path
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	_ = resp.Body.Close()
	if base.calls != 1 {
		t.Errorf("calls = %d, want 1 (bodyless POST must not be retried)", base.calls)
	}
}

// An integer Retry-After header is honored as the exact delay VALUE (capped).
func TestRetryTransport_HonorsRetryAfterDelayValue(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{}`, headers: map[string]string{"Retry-After": "1"}},
		{code: http.StatusCreated, body: `{"number":5,"html_url":"https://x/5"}`},
	}}
	rt := newTestRetryTransport(base)
	rt.maxDelay = 30 * time.Second // large enough that 1s passes through uncapped
	var delays []time.Duration
	rt.sleeper = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}
	c := retryTestClient(rt)

	if _, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body"); err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if len(delays) != 1 {
		t.Fatalf("delays = %v, want exactly one", delays)
	}
	if delays[0] != time.Second {
		t.Errorf("delay = %v, want 1s (honored Retry-After)", delays[0])
	}
}

// A header-gated 403 (rate limit) IS retried; a plain permission 403 is NOT.
func TestRetryTransport_403Pair(t *testing.T) {
	t.Run("rate-limited 403 is retried", func(t *testing.T) {
		base := &recordingTransport{responses: []stubResp{
			{code: http.StatusForbidden, body: `{"message":"rate limited"}`, headers: map[string]string{"Retry-After": "0"}},
			{code: http.StatusCreated, body: `{"number":5,"html_url":"https://x/5"}`},
		}}
		c := retryTestClient(newTestRetryTransport(base))
		if _, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(1),
			RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body"); err != nil {
			t.Fatalf("CreatePullRequest: %v", err)
		}
		if base.calls != 2 {
			t.Errorf("calls = %d, want 2 (retried)", base.calls)
		}
	})

	t.Run("plain 403 is not retried", func(t *testing.T) {
		base := &recordingTransport{responses: []stubResp{
			{code: http.StatusForbidden, body: `{"message":"forbidden"}`},
		}}
		c := retryTestClient(newTestRetryTransport(base))
		_, err := c.CreatePullRequest(context.Background(), forge.FromGitHubInstallationID(1),
			RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body")
		if err == nil || !errors.Is(err, ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden", err)
		}
		if base.calls != 1 {
			t.Errorf("calls = %d, want 1 (plain 403 not retried)", base.calls)
		}
	})
}

// A server delay exceeding the remaining context budget gives up promptly
// instead of sleeping past the deadline. now/deadline are fixed since the
// recording transport ignores the context.
func TestRetryTransport_RetryAfterExceedingBudgetGivesUp(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{}`, headers: map[string]string{"Retry-After": "10"}},
	}}
	fixed := time.Unix(1_700_000_000, 0)
	rt := newTestRetryTransport(base)
	rt.maxDelay = 30 * time.Second
	rt.now = func() time.Time { return fixed }
	sleeperCalled := false
	rt.sleeper = func(context.Context, time.Duration) error { sleeperCalled = true; return nil }
	c := retryTestClient(rt)

	ctx, cancel := context.WithDeadline(context.Background(), fixed.Add(time.Second))
	defer cancel()

	_, err := c.CreatePullRequest(ctx, forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body")
	if err == nil {
		t.Fatal("expected error")
	}
	if base.calls != 1 {
		t.Errorf("calls = %d, want 1 (budget exceeded, no retry)", base.calls)
	}
	if sleeperCalled {
		t.Error("sleeper was called; expected prompt give-up")
	}
}

// A server delay EXACTLY equal to the remaining budget gives up rather than
// sleeping the whole deadline only to retry with no budget left (#2167 boundary:
// delay >= remaining, not just delay > remaining).
func TestRetryTransport_RetryAfterEqualsBudgetGivesUp(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{}`, headers: map[string]string{"Retry-After": "1"}},
	}}
	fixed := time.Unix(1_700_000_000, 0)
	rt := newTestRetryTransport(base)
	rt.maxDelay = 30 * time.Second
	rt.now = func() time.Time { return fixed }
	sleeperCalled := false
	rt.sleeper = func(context.Context, time.Duration) error { sleeperCalled = true; return nil }
	c := retryTestClient(rt)

	// remaining == 1s, honored delay == 1s: exactly on the boundary.
	ctx, cancel := context.WithDeadline(context.Background(), fixed.Add(time.Second))
	defer cancel()

	_, err := c.CreatePullRequest(ctx, forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main", "Title", "body")
	if err == nil {
		t.Fatal("expected error")
	}
	if base.calls != 1 {
		t.Errorf("calls = %d, want 1 (delay == budget, no retry)", base.calls)
	}
	if sleeperCalled {
		t.Error("sleeper was called; expected give-up at the budget boundary")
	}
}

// A GetBody rewind failure on a replay attempt aborts the retry loop with the
// rewind error rather than silently replaying an empty body.
func TestRetryTransport_GetBodyRewindError(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{
		{code: http.StatusInternalServerError, body: `{}`},
	}}
	rt := newTestRetryTransport(base)

	req, err := http.NewRequestWithContext(withRetryableMutation(context.Background()),
		http.MethodPost, "https://api.github.com/x", strings.NewReader("payload"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	wantErr := errors.New("rewind boom")
	req.GetBody = func() (io.ReadCloser, error) { return nil, wantErr }

	_, err = rt.RoundTrip(req)
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if base.calls != 1 {
		t.Errorf("calls = %d, want 1 (aborted before the replay round trip)", base.calls)
	}
}

// contextSleep returns promptly with ctx.Err() on an already-cancelled context.
func TestContextSleep_CancelledReturnsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := contextSleep(ctx, time.Hour); err == nil {
		t.Error("expected ctx.Err() on a cancelled context")
	}
}

// contextSleep returns ctx.Err() when the context is cancelled MID-sleep, taking
// the timer-vs-ctx.Done() select race path (not just the already-cancelled path).
func TestContextSleep_CancelledMidSleep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := contextSleep(ctx, time.Hour); err == nil {
		t.Error("expected ctx.Err() on mid-sleep cancellation")
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Errorf("contextSleep blocked %v; expected a prompt return once cancelled", elapsed)
	}
}

// retryableStatus predicate: all 5xx + 429 + header-gated 403; plain 403/404 not.
func TestRetryableStatus_Predicate(t *testing.T) {
	rl := http.Header{"Retry-After": []string{"1"}}
	primary := http.Header{"X-Ratelimit-Remaining": []string{"0"}}
	cases := []struct {
		code int
		h    http.Header
		want bool
	}{
		{500, nil, true},
		{502, nil, true},
		{503, nil, true},
		{504, nil, true},
		{599, nil, true},
		{429, nil, true},
		{403, rl, true},
		{403, primary, true},
		{403, nil, false},
		{404, nil, false},
		{422, nil, false},
		{200, nil, false},
	}
	for _, tc := range cases {
		if got := retryableStatus(tc.code, tc.h); got != tc.want {
			t.Errorf("retryableStatus(%d, %v) = %v, want %v", tc.code, tc.h, got, tc.want)
		}
	}
}

// errBaseTransport fails every round trip, exercising the transport-error branch.
type errBaseTransport struct{ err error }

func (t errBaseTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

// A transport-level error propagates out of RoundTrip without retry.
func TestRetryTransport_TransportErrorPropagates(t *testing.T) {
	rt := newTestRetryTransport(errBaseTransport{err: io.ErrUnexpectedEOF})
	c := retryTestClient(rt)
	_, err := c.ListOpenPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main")
	if err == nil {
		t.Fatal("expected transport error")
	}
}

// A sleeper error (mid-sleep cancel) aborts the retry loop.
func TestRetryTransport_SleeperErrorAborts(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{{code: http.StatusInternalServerError, body: `{}`}}}
	rt := newTestRetryTransport(base)
	rt.sleeper = func(context.Context, time.Duration) error { return context.Canceled }
	_, err := rt.RoundTrip(mustGet(t, "https://api.github.com/x"))
	if err == nil {
		t.Fatal("expected error from aborted retry")
	}
	if base.calls != 1 {
		t.Errorf("calls = %d, want 1 (aborted before second attempt)", base.calls)
	}
}

func mustGet(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	return req
}

// newRetryTransport (the production constructor) yields a usable, transparent
// transport for a successful response.
func TestNewRetryTransport_Defaults(t *testing.T) {
	base := &recordingTransport{responses: []stubResp{{code: http.StatusOK, body: `[]`}}}
	rt := newRetryTransport(base)
	if rt.maxRetries != defaultMaxRetries || rt.sleeper == nil || rt.now == nil {
		t.Fatalf("defaults not wired: %+v", rt)
	}
	c := retryTestClient(rt)
	if _, err := c.ListOpenPullRequestsByHead(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, "head", "main"); err != nil {
		t.Fatalf("ListOpenPullRequestsByHead: %v", err)
	}
}

func TestRetryDelay(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mk := func(headers map[string]string) *http.Response {
		h := http.Header{}
		for k, v := range headers {
			h.Set(k, v)
		}
		return &http.Response{Header: h}
	}
	limit := 30 * time.Second

	if got := retryDelay(mk(map[string]string{"Retry-After": "5"}), 0, time.Millisecond, limit, now); got != 5*time.Second {
		t.Errorf("integer Retry-After: got %v, want 5s", got)
	}
	if got := retryDelay(mk(map[string]string{"Retry-After": "999999"}), 0, time.Millisecond, limit, now); got != limit {
		t.Errorf("huge Retry-After: got %v, want %v (capped)", got, limit)
	}
	httpDate := now.Add(3 * time.Second).UTC().Format(http.TimeFormat)
	if got := retryDelay(mk(map[string]string{"Retry-After": httpDate}), 0, time.Millisecond, limit, now); got != 3*time.Second {
		t.Errorf("HTTP-date Retry-After: got %v, want 3s", got)
	}
	reset := strconv.FormatInt(now.Add(4*time.Second).Unix(), 10)
	if got := retryDelay(mk(map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}), 0, time.Millisecond, limit, now); got != 4*time.Second {
		t.Errorf("X-RateLimit-Reset: got %v, want 4s", got)
	}
	got := retryDelay(mk(map[string]string{"Retry-After": "not-a-number"}), 0, time.Millisecond, limit, now)
	if got < 0 || got > time.Millisecond {
		t.Errorf("malformed Retry-After: got %v, want backoff in [0, 1ms]", got)
	}
	got = retryDelay(mk(nil), 2, time.Millisecond, limit, now)
	if got < 0 || got > 4*time.Millisecond {
		t.Errorf("backoff attempt=2: got %v, want in [0, 4ms]", got)
	}
}

func TestClampDelay(t *testing.T) {
	limit := 10 * time.Second
	if got := clampDelay(-time.Second, limit); got != 0 {
		t.Errorf("negative: got %v, want 0", got)
	}
	if got := clampDelay(limit+time.Second, limit); got != limit {
		t.Errorf("over cap: got %v, want %v", got, limit)
	}
	if got := clampDelay(3*time.Second, limit); got != 3*time.Second {
		t.Errorf("in range: got %v, want 3s", got)
	}
}

func TestContextSleep_CompletesAndNoop(t *testing.T) {
	if err := contextSleep(context.Background(), time.Millisecond); err != nil {
		t.Errorf("positive sleep: %v", err)
	}
	if err := contextSleep(context.Background(), 0); err != nil {
		t.Errorf("zero sleep: %v", err)
	}
}

// --- UpdateIssue (E54.5 / #2237) ---

// updateIssueServer stands up a PATCH-only httptest server that records the
// method, path and RAW request body of the single call under test, so the
// assertions below read the EXACT bytes that reached the wire rather than a
// re-marshalled approximation.
func updateIssueServer(t *testing.T) (*httptest.Server, *struct {
	method, path, body string
	calls              int
}) {
	t.Helper()
	got := &struct {
		method, path, body string
		calls              int
	}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got.method, got.path, got.body = r.Method, r.URL.Path, string(raw)
		got.calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":42,"title":"t","state":"closed","state_reason":"duplicate","labels":[{"name":"type:bug"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func strPtr(s string) *string       { return &s }
func slicePtr(s []string) *[]string { return &s }

// TestUpdateIssue_RequestBodies is the transport pin: method, path and the
// EXACT serialized request body per case. The load-bearing row is
// "labels-only" paired with "body-only" — the pointer-omission invariant.
// encoding/json marshals a map with sorted keys, so the expected bodies are
// deterministic.
func TestUpdateIssue_RequestBodies(t *testing.T) {
	closed, dup := "closed", "duplicate"
	for _, tc := range []struct {
		name     string
		params   UpdateIssueParams
		wantBody string
	}{
		{
			name:     "labels only",
			params:   UpdateIssueParams{Labels: slicePtr([]string{"type:bug", "area:api"})},
			wantBody: `{"labels":["type:bug","area:api"]}`,
		},
		{
			name:     "close with state reason",
			params:   UpdateIssueParams{State: &closed, StateReason: &dup},
			wantBody: `{"state":"closed","state_reason":"duplicate"}`,
		},
		{
			// The pointer-omission invariant: a body-only update carries NO
			// labels key, so it cannot strip the issue's label set. A
			// value-typed Labels []string would have serialized "labels":null
			// here and wiped every label.
			name:     "body only omits labels",
			params:   UpdateIssueParams{Body: strPtr("new body")},
			wantBody: `{"body":"new body"}`,
		},
		{
			name:     "empty label set is transmitted (strip is a real choice)",
			params:   UpdateIssueParams{Labels: slicePtr([]string{})},
			wantBody: `{"labels":[]}`,
		},
		{
			name: "every field set",
			params: UpdateIssueParams{
				Body: strPtr("b"), Labels: slicePtr([]string{"l"}),
				State: &closed, StateReason: &dup,
			},
			wantBody: `{"body":"b","labels":["l"],"state":"closed","state_reason":"duplicate"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := updateIssueServer(t)
			c, _ := newTestClient(t, srv, nil)

			iss, err := c.UpdateIssue(context.Background(), forge.FromGitHubInstallationID(9),
				RepoRef{Owner: "x", Name: "y"}, 42, tc.params)
			if err != nil {
				t.Fatalf("UpdateIssue: %v", err)
			}
			if got.method != http.MethodPatch {
				t.Errorf("method = %q, want PATCH", got.method)
			}
			if got.path != "/repos/x/y/issues/42" {
				t.Errorf("path = %q", got.path)
			}
			if got.body != tc.wantBody {
				t.Errorf("request body = %s, want %s", got.body, tc.wantBody)
			}
			if iss.Number != 42 || iss.StateReason != "duplicate" {
				t.Errorf("decoded issue = %+v", iss)
			}
			if len(iss.Labels) != 1 || iss.Labels[0] != "type:bug" {
				t.Errorf("labels = %v, want [type:bug]", iss.Labels)
			}
		})
	}
}

// TestUpdateIssue_NoFieldsIsRefusedLocally pins the fail-closed guard: a
// params set with no field at all never reaches the wire (calls stays 0), so a
// caller bug is an error rather than a silent no-op round trip.
func TestUpdateIssue_NoFieldsIsRefusedLocally(t *testing.T) {
	srv, got := updateIssueServer(t)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.UpdateIssue(context.Background(), forge.FromGitHubInstallationID(9),
		RepoRef{Owner: "x", Name: "y"}, 42, UpdateIssueParams{})
	if err == nil || !strings.Contains(err.Error(), "at least one field") {
		t.Fatalf("err = %v, want an at-least-one-field refusal", err)
	}
	if got.calls != 0 {
		t.Errorf("server saw %d calls, want 0 — the guard must refuse before dispatch", got.calls)
	}
}

func TestUpdateIssue_ValidationErrors(t *testing.T) {
	body := strPtr("b")
	c := &Client{Tokens: &stubTokens{}}
	if _, err := c.UpdateIssue(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{}, 1,
		UpdateIssueParams{Body: body}); err == nil {
		t.Errorf("expected error for empty repo")
	}
	if _, err := c.UpdateIssue(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 0, UpdateIssueParams{Body: body}); err == nil {
		t.Errorf("expected error for zero issue number")
	}
	c2 := &Client{}
	if _, err := c2.UpdateIssue(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 1, UpdateIssueParams{Body: body}); err == nil {
		t.Errorf("expected error for missing TokenProvider")
	}
}

// TestUpdateIssue_ForgeErrorsAreClassified pins the two error branches a
// grooming close can hit: a 404 (issue gone) and a 422 (GitHub rejecting an
// unrecognized state_reason — the residual the httptest fixtures CANNOT
// otherwise prove, since a fixture always accepts what it is handed).
func TestUpdateIssue_ForgeErrorsAreClassified(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"not found", http.StatusNotFound, ErrNotFound},
		{"validation", http.StatusUnprocessableEntity, ErrValidation},
		{"forbidden", http.StatusForbidden, ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"message":"nope"}`)
			}))
			t.Cleanup(srv.Close)
			c, _ := newTestClient(t, srv, nil)
			_, err := c.UpdateIssue(context.Background(), forge.FromGitHubInstallationID(1),
				RepoRef{Owner: "x", Name: "y"}, 42, UpdateIssueParams{Body: strPtr("b")})
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestUpdateIssue_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `not json`)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	if _, err := c.UpdateIssue(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 42, UpdateIssueParams{Body: strPtr("b")}); err == nil {
		t.Fatalf("expected decode error")
	}
}

// --- AddIssueLabels (E54.5 / #2237 review: the additive label primitive) ---

// TestAddIssueLabels_RequestShape is the transport pin for the ADDITIVE label
// endpoint: method, path and the EXACT serialized body. The load-bearing
// assertion is the PATH — POST .../issues/42/labels, not PATCH .../issues/42 —
// because that difference is the whole lost-update fix: the dedicated endpoint
// merges server-side, so the payload carries only the labels being ADDED and
// no client ever transmits the full set to clobber a concurrent add with.
func TestAddIssueLabels_RequestShape(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotMethod, gotPath, gotBody = r.Method, r.URL.Path, string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"name":"type:bug"},{"name":"area:api"}]`)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)

	labels, err := c.AddIssueLabels(context.Background(), forge.FromGitHubInstallationID(9),
		RepoRef{Owner: "kuhlman-labs", Name: "fishhawk"}, 42, []string{"area:api"})
	if err != nil {
		t.Fatalf("AddIssueLabels: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/repos/kuhlman-labs/fishhawk/issues/42/labels" {
		t.Errorf("path = %q, want the additive labels sub-resource", gotPath)
	}
	if gotBody != `{"labels":["area:api"]}` {
		t.Errorf("body = %q, want ONLY the added label", gotBody)
	}
	// The endpoint answers with the issue's FULL resulting set, decoded
	// through the same helper GetIssue uses.
	if strings.Join(labels, ",") != "type:bug,area:api" {
		t.Errorf("labels = %v, want the resulting set", labels)
	}
}

// TestAddIssueLabels_EmptyIsRefusedLocally pins the guard: a POST that adds
// nothing never reaches the wire (calls stays 0), so a caller bug is an error
// rather than a silent no-op round trip.
func TestAddIssueLabels_EmptyIsRefusedLocally(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)

	_, err := c.AddIssueLabels(context.Background(), forge.FromGitHubInstallationID(9),
		RepoRef{Owner: "x", Name: "y"}, 42, nil)
	if err == nil || !strings.Contains(err.Error(), "at least one label") {
		t.Fatalf("err = %v, want an at-least-one-label refusal", err)
	}
	if calls != 0 {
		t.Errorf("server saw %d calls, want 0 — the guard must refuse before dispatch", calls)
	}
}

func TestAddIssueLabels_ValidationErrors(t *testing.T) {
	c := &Client{Tokens: &stubTokens{}}
	if _, err := c.AddIssueLabels(context.Background(), forge.FromGitHubInstallationID(1), RepoRef{}, 1,
		[]string{"l"}); err == nil {
		t.Errorf("expected error for empty repo")
	}
	if _, err := c.AddIssueLabels(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 0, []string{"l"}); err == nil {
		t.Errorf("expected error for zero issue number")
	}
	c2 := &Client{}
	if _, err := c2.AddIssueLabels(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 1, []string{"l"}); err == nil {
		t.Errorf("expected error for missing TokenProvider")
	}
}

// TestAddIssueLabels_ForgeErrorsAreClassified pins the error branches: a 404
// (issue or label gone) and a 403 route through the same classifyStatus
// chokepoint the rest of the client uses.
func TestAddIssueLabels_ForgeErrorsAreClassified(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"not found", http.StatusNotFound, ErrNotFound},
		{"validation", http.StatusUnprocessableEntity, ErrValidation},
		{"forbidden", http.StatusForbidden, ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"message":"nope"}`)
			}))
			t.Cleanup(srv.Close)
			c, _ := newTestClient(t, srv, nil)
			_, err := c.AddIssueLabels(context.Background(), forge.FromGitHubInstallationID(1),
				RepoRef{Owner: "x", Name: "y"}, 42, []string{"l"})
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestAddIssueLabels_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `not json`)
	}))
	t.Cleanup(srv.Close)
	c, _ := newTestClient(t, srv, nil)
	if _, err := c.AddIssueLabels(context.Background(), forge.FromGitHubInstallationID(1),
		RepoRef{Owner: "x", Name: "y"}, 42, []string{"l"}); err == nil {
		t.Fatalf("expected decode error")
	}
}

// TestGetBranchProtection_EnforceAdmins pins the #3161 decode of
// `enforce_admins.enabled`. FALSE means repository admins are exempt
// from the branch's required checks; the absent-object case decodes to
// false too, which is the same operator-facing meaning (no rule
// applying the branch's protections to admins).
func TestGetBranchProtection_EnforceAdmins(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "enabled true",
			body: `{"required_status_checks":{"contexts":["ci/build"]},"enforce_admins":{"url":"https://api.github.com/x","enabled":true}}`,
			want: true,
		},
		{
			name: "enabled false: admins are exempt",
			body: `{"required_status_checks":{"contexts":["ci/build"]},"enforce_admins":{"url":"https://api.github.com/x","enabled":false}}`,
			want: false,
		},
		{
			name: "object absent",
			body: `{"required_status_checks":{"contexts":["ci/build"]}}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg, srv := newFakeGitHub(t)
			fg.getBranchProtectionBody = tc.body
			c, _ := newTestClient(t, srv, nil)

			got, err := c.GetBranchProtection(context.Background(), forge.FromGitHubInstallationID(42),
				RepoRef{Owner: "x", Name: "y"}, "main")
			if err != nil {
				t.Fatalf("GetBranchProtection: %v", err)
			}
			if got.EnforceAdmins != tc.want {
				t.Errorf("EnforceAdmins = %v, want %v", got.EnforceAdmins, tc.want)
			}
			// The pre-existing contexts decode must be unaffected.
			if !slicesEq(got.RequiredStatusCheckContexts, []string{"ci/build"}) {
				t.Errorf("contexts = %v, want [ci/build]", got.RequiredStatusCheckContexts)
			}
		})
	}
}

// TestListRulesetRequiredChecks_BypassEntries pins the #3161 decode of
// the ruleset's TOP-LEVEL `bypass_actors` array. Only its length is
// read — the count is of roles/teams/apps, never of people — and it is
// carried PER RULESET so mergegate can model the conjunction rather
// than summing across independently-enforcing sources.
func TestListRulesetRequiredChecks_BypassEntries(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listRulesetsBody = `[
		{"id":11,"target":"branch","enforcement":"active"},
		{"id":12,"target":"branch","enforcement":"active"}
	]`
	fg.getRulesetBody = map[int64]string{
		// Two bypass entries: a repository role and an integration.
		11: `{"bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"},{"actor_id":9,"actor_type":"Integration","bypass_mode":"pull_request"}],"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"]}},"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"fishhawk_audit_complete"}]}}]}`,
		// No bypass_actors key at all -> 0, not a decode error.
		12: `{"conditions":{"ref_name":{"include":["~ALL"]}},"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint"}]}}]}`,
	}
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatalf("ListRulesetRequiredChecks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2: %+v", len(got), got)
	}
	if got[0].RulesetID != 11 || got[0].BypassEntries != 2 {
		t.Errorf("ruleset[0] = %+v, want id 11 with 2 bypass entries", got[0])
	}
	if got[1].RulesetID != 12 || got[1].BypassEntries != 0 {
		t.Errorf("ruleset[1] = %+v, want id 12 with 0 bypass entries", got[1])
	}
}

// TestListRulesetRequiredChecks_BypassEntriesNotSummedAcrossRulesets
// pins that the count stays PER RULESET. A single run-level integer
// would lose which source each entry belongs to, and summing it would
// invert the bypass logic (#3161, approval condition 1(a)).
func TestListRulesetRequiredChecks_BypassEntriesNotSummedAcrossRulesets(t *testing.T) {
	fg, srv := newFakeGitHub(t)
	fg.listRulesetsBody = `[
		{"id":21,"target":"branch","enforcement":"active"},
		{"id":22,"target":"branch","enforcement":"active"}
	]`
	fg.getRulesetBody = map[int64]string{
		21: `{"bypass_actors":[{"actor_id":1,"actor_type":"Team"}],"conditions":null,"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"a"}]}}]}`,
		22: `{"bypass_actors":[{"actor_id":2,"actor_type":"Team"},{"actor_id":3,"actor_type":"Team"},{"actor_id":4,"actor_type":"Team"}],"conditions":null,"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"b"}]}}]}`,
	}
	c, _ := newTestClient(t, srv, nil)

	got, err := c.ListRulesetRequiredChecks(context.Background(), forge.FromGitHubInstallationID(42),
		RepoRef{Owner: "x", Name: "y"}, "main")
	if err != nil {
		t.Fatalf("ListRulesetRequiredChecks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2: %+v", len(got), got)
	}
	if got[0].BypassEntries != 1 {
		t.Errorf("ruleset 21 BypassEntries = %d, want 1 (its own entries only)", got[0].BypassEntries)
	}
	if got[1].BypassEntries != 3 {
		t.Errorf("ruleset 22 BypassEntries = %d, want 3 (its own entries only)", got[1].BypassEntries)
	}
	if got[0].BypassEntries+got[1].BypassEntries != 4 {
		t.Errorf("per-ruleset counts do not add up to the 4 entries served")
	}
}
