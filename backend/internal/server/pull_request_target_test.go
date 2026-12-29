package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func TestGitHubPullRequestTarget(t *testing.T) {
	row := &run.Run{Repo: "x/y"}
	for link, host := range map[string]string{
		"https://github.com/x/y/pull/5":        "github.com",
		"https://GitHub.com/X/Y/pull/5":        "github.com",
		"https://ghes.example:8443/x/y/pull/5": "ghes.example:8443",
		"http://ghes.example/x/y/pull/5":       "ghes.example",
	} {
		repo, n, err := GitHubPullRequestTarget(row, link, host)
		if err != nil || n != 5 || repo.String() != "x/y" {
			t.Errorf("%q = %s#%d, %v; want x/y#5", link, repo, n, err)
		}
	}
	for _, link := range []string{
		"", "not-a-url", "httpteam/other/pull/5", "x/y/pull/5", "ftp://github.com/x/y/pull/5",
		"https://github.com/x/z/pull/5", "https://github.com/z/y/pull/5",
		"https://ghes.example/x/y/pull/5", "https://github.com:8443/x/y/pull/5", "https://user@github.com/x/y/pull/5",
		"https://github.com/x/y/pull/5\n", " https://github.com/x/y/pull/5", "https://github.com/x/y/pull/5 ",
		"https://github.com/x/y/pull/5/", "https://github.com/x/y/pull/5/files", "https://github.com//x/y/pull/5",
		"https://github.com/x/y/pull/5?a=1", "https://github.com/x/y/pull/5#a", "https://github.com/x/%79/pull/5",
		"https://github.com/x/y/pull/05", "https://github.com/x/y/pull/+5", "https://github.com/x/y/pull/0", "https://github.com/x/y/pull/-5",
		"https://github.com/x/y/issues/5", "https://github.com/x/y/pull/",
	} {
		if repo, n, err := GitHubPullRequestTarget(row, link, "github.com"); !errors.Is(err, forge.ErrPullRequestNotMergeable) || n != 0 || repo != (forge.RepoRef{}) {
			t.Errorf("%q = %s#%d, %v; want a refusal", link, repo, n, err)
		}
	}
	if _, _, err := GitHubPullRequestTarget(&run.Run{Repo: "nope"}, "https://github.com/x/y/pull/5", "github.com"); !errors.Is(err, forge.ErrPullRequestNotMergeable) {
		t.Errorf("unusable run repository: err = %v, want a refusal", err)
	}
	_, _, err := GitHubPullRequestTarget(row, "https://github.com/x/new-name/pull/5", "github.com")
	for _, want := range []string{"github.com/x/new-name", "github.com/x/y", "start a new run"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("mismatch message %v does not contain %q", err, want)
		}
	}
	// Nothing was sent, so the dispatch claim is released.
	if got := classifyMergeDispatchOutcome(err); got != mergeDispatchRelease {
		t.Errorf("dispatch outcome = %q, want released", got)
	}
}

func TestGitLabMergeRequestTarget(t *testing.T) {
	row := &run.Run{Repo: "group/project"}
	for _, c := range []struct {
		link string
		iid  int
	}{
		{"https://gitlab.example/group/project/-/merge_requests/7", 7},
		{"http://gitlab.example/group/project/merge_requests/7", 7},
		{"https://gitlab.example:8443/Group/Project/-/merge_requests/7", 7},
		{"https://host.example/gitlab/group/project/-/merge_requests/7", 7},
		{"https://gitlab.example/group/other/-/merge_requests/7", 0},
		{"https://gitlab.example/topgroup/project/-/merge_requests/7", 0},
		{"https://gitlab.example/group/project/more/-/merge_requests/7", 0},
		{"https://gitlab.example/group/project/-/merge_requests/7/diffs", 0},
		{"https://gitlab.example/group/project/-/merge_requests/07", 0},
		{"https://gitlab.example/group/project/-/merge_requests/0", 0},
		{"https://gitlab.example/group/project/-/merge_requests/7?a=b", 0},
		{"https://gitlab.example/group/project/-/merge_requests/7#note", 0},
		{"https://user@gitlab.example/group/project/-/merge_requests/7", 0},
		{"ftp://gitlab.example/group/project/-/merge_requests/7", 0},
		{"/group/project/-/merge_requests/7", 0},
		{"https://gitlab.example/group/project/pull/7", 0},
		{"", 0},
	} {
		iid, refusal := gitLabMergeRequestTarget(row, c.link)
		if iid != c.iid || (refusal == "") != (c.iid != 0) {
			t.Errorf("gitLabMergeRequestTarget(%q) = %d, %q, want %d", c.link, iid, refusal, c.iid)
		}
	}
}

// TestShipPullRequest_ForeignLinkStoresNothing pins the upload refusal: no
// artifact, no audit row, no recorded link, no stage change, and a 409 whose
// code is not pull_request_invalid (the runner fails that one as category B).
func TestShipPullRequest_ForeignLinkStoresNothing(t *testing.T) {
	cases := []struct {
		name, link string
		number     int
		installRef string
		repo       string
		noRun      bool
		client     *githubclient.Client
		want       int
	}{
		{name: "own repository", link: "https://github.com/x/y/pull/42", number: 42, want: http.StatusCreated},
		{name: "other case", link: "https://github.com/X/Y/pull/42", number: 42, want: http.StatusCreated},
		{name: "another repository", link: "https://github.com/x/other/pull/42", number: 42, want: http.StatusConflict},
		{name: "another host", link: "https://ghes.example/x/y/pull/42", number: 42, want: http.StatusConflict},
		{name: "trailing newline", link: "https://github.com/x/y/pull/42\n", number: 42, want: http.StatusConflict},
		{name: "number differs", link: "https://github.com/x/y/pull/42", number: 43, want: http.StatusConflict},
		{name: "enterprise host", link: "https://ghes.example/x/y/pull/42", number: 42, client: &githubclient.Client{BaseURL: "https://ghes.example/api/v3"}, want: http.StatusCreated},
		{name: "public link on an enterprise deployment", link: "https://github.com/x/y/pull/42", number: 42, client: &githubclient.Client{BaseURL: "https://ghes.example/api/v3"}, want: http.StatusConflict},
		{name: "forge host unresolvable", link: "https://github.com/x/y/pull/42", number: 42, client: &githubclient.Client{BaseURL: "nohost"}, want: http.StatusInternalServerError},
		{name: "run unreadable", link: "https://github.com/x/y/pull/42", number: 42, noRun: true, want: http.StatusInternalServerError},
		{name: "gitlab own project", link: "https://gitlab.example/Group/sub/project/-/merge_requests/42", number: 42, installRef: "gitlab:5", repo: "group/sub/project", want: http.StatusCreated},
		{name: "gitlab another project", link: "https://gitlab.example/group/other/-/merge_requests/42", number: 42, installRef: "gitlab:5", repo: "group/project", want: http.StatusConflict},
		{name: "gitlab number differs", link: "https://gitlab.example/group/project/-/merge_requests/42", number: 43, installRef: "gitlab:5", repo: "group/project", want: http.StatusConflict},
		{name: "gitlab under a path", link: "https://host.example/gitlab/group/project/-/merge_requests/42", number: 42, installRef: "gitlab:5", repo: "group/project", want: http.StatusCreated},
		{name: "another forge is not judged", link: "https://forge.example/any/42", number: 42, installRef: "gitea:5", want: http.StatusCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			s, sf, ar, au, rr := newPRServer(t, runID, stageID)
			s.cfg.GitHub = tc.client
			row := rr.getRuns[runID]
			if tc.repo != "" {
				row.Repo = tc.repo
			}
			if tc.installRef != "" {
				row.InstallationRef = &tc.installRef
			}
			if tc.noRun {
				delete(rr.getRuns, runID)
			}
			priv, _ := sf.issue(t, runID)
			var body map[string]any
			if err := json.Unmarshal(validPRBytes(t), &body); err != nil {
				t.Fatal(err)
			}
			body["pr_url"], body["pr_number"] = tc.link, tc.number
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			state := rr.getStages[stageID].State
			w := shipPRRequest(t, s, runID, stageID, priv, raw, "")
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.want, w.Body.String())
			}
			if tc.want == http.StatusCreated {
				return
			}
			if len(ar.all) != 0 || len(au.appended) != 0 || row.PullRequestURL != nil || rr.getStages[stageID].State != state {
				t.Errorf("a refused upload left something behind: artifacts %d, audit rows %d, link %v, stage %q",
					len(ar.all), len(au.appended), row.PullRequestURL, rr.getStages[stageID].State)
			}
			if tc.want == http.StatusConflict && (!strings.Contains(w.Body.String(), "pull_request_target_mismatch") || strings.Contains(w.Body.String(), "pull_request_invalid")) {
				t.Errorf("refusal code wrong:\n%s", w.Body.String())
			}
		})
	}
}

// TestShipPullRequest_AcceptedReplayStaysIdempotent: an identical upload
// answers as before when the forge host has changed or cannot be resolved, also
// when the first one never recorded its link. Another body under a recorded link
// is a new upload and is judged.
func TestShipPullRequest_AcceptedReplayStaysIdempotent(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, _, rr := newPRServer(t, runID, stageID)
	priv, _ := sf.issue(t, runID)
	body := validPRBytes(t)
	if w := shipPRRequest(t, s, runID, stageID, priv, body, ""); w.Code != http.StatusCreated {
		t.Fatalf("first upload = %d:\n%s", w.Code, w.Body.String())
	}
	link := "https://github.com/x/y/pull/42"
	for _, recorded := range []*string{&link, nil} { // nil: the best-effort backfill failed
		rr.getRuns[runID].PullRequestURL = recorded
		for _, base := range []string{"https://ghes.example/api/v3", "nohost"} {
			s.cfg.GitHub = &githubclient.Client{BaseURL: base}
			if w := shipPRRequest(t, s, runID, stageID, priv, body, ""); w.Code != http.StatusOK {
				t.Errorf("replay with link %v, base %q = %d, want 200:\n%s", recorded, base, w.Code, w.Body.String())
			}
		}
	}
	rr.getRuns[runID].PullRequestURL = &link
	s.cfg.GitHub = &githubclient.Client{BaseURL: "https://ghes.example/api/v3"}
	other := []byte(strings.Replace(string(body), `"files_changed_count":3`, `"files_changed_count":4`, 1))
	if w := shipPRRequest(t, s, runID, stageID, priv, other, ""); w.Code != http.StatusConflict {
		t.Errorf("new body under the recorded link = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	if len(ar.all) != 1 {
		t.Errorf("artifacts = %d, want the first upload's one", len(ar.all))
	}
}

// TestShipPullRequest_StoredLookupFaultIsRetryable: when it is unknown whether a
// refused upload was stored before, the answer is a 500, which the runner retries.
func TestShipPullRequest_StoredLookupFaultIsRetryable(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, ar, _, rr := newPRServer(t, runID, stageID)
	rr.getRuns[runID].Repo = "x/other"
	s.cfg.ArtifactRepo = hashFaultArtifactRepo{ar}
	priv, _ := sf.issue(t, runID)
	if w := shipPRRequest(t, s, runID, stageID, priv, validPRBytes(t), ""); w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500:\n%s", w.Code, w.Body.String())
	}
}

type hashFaultArtifactRepo struct{ *fakeArtifactRepo }

func (hashFaultArtifactRepo) GetByHash(context.Context, uuid.UUID, string) (*artifact.Artifact, error) {
	return nil, errors.New("db down")
}

// TestShipPullRequest_RenameRemedySurvivesTruncation: the runner keeps the first
// 256 bytes of an error answer (upload.briefBodyLimit); the way out is in them.
func TestShipPullRequest_RenameRemedySurvivesTruncation(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	s, sf, _, _, rr := newPRServer(t, runID, stageID)
	rr.getRuns[runID].Repo = "acme-corporation/a-rather-long-repository-name"
	priv, _ := sf.issue(t, runID)
	got := shipPRRequest(t, s, runID, stageID, priv, validPRBytes(t), "").Body.String()
	if !strings.Contains(got[:min(len(got), 256)], "start a new run under its current name") {
		t.Errorf("the first 256 bytes lack the remedy:\n%s", got)
	}
}

// TestShipPullRequest_LinkFreeReportsSkipTargetCheck: a fix-up, a slice and a
// failure report record no link, so the target check never answers them, not
// even one that carries a foreign link nobody reads.
func TestShipPullRequest_LinkFreeReportsSkipTargetCheck(t *testing.T) {
	for _, body := range []string{
		`{"outcome":"fixup_pushed","branch":"b","head_sha":"h","base_sha":"s","pr_url":"https://github.com/x/other/pull/42"}`,
		`{"outcome":"pushed","branch":"b","head_sha":"h","base_sha":"s","pr_url":"https://github.com/x/other/pull/42"}`,
		`{"outcome":"failed","category":"C","reason":"r","pr_url":"https://github.com/x/other/pull/42"}`,
	} {
		runID, stageID := uuid.New(), uuid.New()
		s, sf, _, _, rr := newPRServer(t, runID, stageID)
		rr.getStages[stageID].Type = run.StageTypeImplement
		rr.getStages[stageID].State = run.StageStateRunning
		priv, _ := sf.issue(t, runID)
		w := shipPRRequest(t, s, runID, stageID, priv, []byte(body), "")
		if w.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200:\n%s", body, w.Code, w.Body.String())
		}
		if got := rr.getRuns[runID].PullRequestURL; got != nil {
			t.Errorf("%s: recorded link %q, want none", body, *got)
		}
	}
}

// TestPullRequestClosed_ForeignLinkSettlesNothing: a merge or close of another
// repository's pull request moves no stage and writes no audit row, through
// the guard the webhook shares with the reconciler poll.
func TestPullRequestClosed_ForeignLinkSettlesNothing(t *testing.T) {
	for _, tc := range []struct {
		merged     bool
		link, base string
	}{
		{true, "https://github.com/x/other/pull/42", "https://api.github.com"},
		{false, "https://github.com/x/other/pull/42", "https://api.github.com"},
		{true, "https://github.com/x/y/pull/42", "https://ghes.example/api/v3"},
	} {
		merged, link := tc.merged, tc.link
		runID := uuid.New()
		rr := &prEventsRunRepo{
			listResult: []*run.Run{{ID: runID, Repo: "x/y", PullRequestURL: &link}},
			stages: map[uuid.UUID][]*run.Stage{runID: {
				{ID: uuid.New(), RunID: runID, Type: run.StageTypeReview, State: run.StageStateAwaitingApproval},
			}},
		}
		ar := &prEventsAuditRepo{}
		s := prEventsTestServer(t, rr, ar)
		s.cfg.GitHub = &githubclient.Client{BaseURL: tc.base}
		payload, err := json.Marshal(map[string]any{
			"pull_request": map[string]any{"html_url": link, "number": 42, "merged": merged, "merged_by": map[string]any{"login": "alice"}},
			"sender":       map[string]any{"login": "alice"},
		})
		if err != nil {
			t.Fatal(err)
		}
		s.handlePullRequestClosed(context.Background(), payload)
		if len(rr.listURLs) == 0 {
			t.Fatal("setup: the webhook never looked the run up")
		}
		if len(rr.transitions) != 0 || len(ar.appended) != 0 {
			t.Errorf("merged=%t %s at %s: transitions %v, audit rows %v, want none", merged, link, tc.base, rr.transitions, auditCategories(ar.appended))
		}
	}
}

// TestPullRequestClosed_UnresolvableHostStillSettles: a passing fault while the
// one merge webhook is handled must not leave a merged run open.
func TestPullRequestClosed_UnresolvableHostStillSettles(t *testing.T) {
	runID := uuid.New()
	link := "https://github.com/x/y/pull/42"
	rr := &prEventsRunRepo{
		listResult: []*run.Run{{ID: runID, Repo: "x/y", PullRequestURL: &link}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: uuid.New(), RunID: runID, Type: run.StageTypeReview, State: run.StageStateAwaitingApproval},
		}},
	}
	ar := &prEventsAuditRepo{}
	s := prEventsTestServer(t, rr, ar)
	s.cfg.GitHub = &githubclient.Client{BaseURL: "nohost"}
	s.handlePullRequestClosed(context.Background(), []byte(`{"pull_request":{"html_url":"`+link+`","number":42,"merged":true,"merged_by":{"login":"alice"}},"sender":{"login":"alice"}}`))
	if len(rr.transitions) != 1 || rr.transitions[0].To != run.StageStateSucceeded || findCategory(ar.appended, CategoryPRMerged) == nil {
		t.Errorf("transitions %v, audit rows %v, want the run settled as merged", rr.transitions, auditCategories(ar.appended))
	}
}

func TestForeignPullRequestLink(t *testing.T) {
	gitlab := "gitlab:5"
	cases := []struct {
		row  *run.Run
		link string
		want bool
	}{
		{&run.Run{Repo: "x/y"}, "https://github.com/X/y/pull/5", false},
		{&run.Run{Repo: "x/y"}, "https://github.com/x/z/pull/5", true},
		{&run.Run{Repo: "x/y"}, "https://ghes.example/x/y/pull/5", true},
		{&run.Run{Repo: "x/y"}, "https://github.com:443/x/y/pull/5", false},
		{&run.Run{Repo: "x/y"}, "not-a-url", true},
		{&run.Run{Repo: "x/y"}, "", false},
		{&run.Run{Repo: "group/sub/project"}, "https://gitlab.example/group/sub/project/-/merge_requests/5", true},
		{&run.Run{Repo: "x/y", InstallationRef: &gitlab}, "https://gitlab.example/x/z/-/merge_requests/5", false},
	}
	s := New(Config{GitHub: &githubclient.Client{WebBaseURL: testGitHubWebBaseURL}})
	for _, tc := range cases {
		if got := s.foreignPullRequestLink(context.Background(), tc.row, tc.link); got != tc.want {
			t.Errorf("foreignPullRequestLink(%s, %q) = %t, want %t", tc.row.Repo, tc.link, got, tc.want)
		}
	}
	s.cfg.GitHub = &githubclient.Client{BaseURL: "nohost"}
	for link, want := range map[string]bool{"https://github.com/x/y/pull/5": false, "https://github.com/x/z/pull/5": true, "https://gitlab.example/x/y/-/merge_requests/5": true} {
		if got := s.foreignPullRequestLink(context.Background(), &run.Run{Repo: "x/y"}, link); got != want {
			t.Errorf("unresolvable host, %q = %t, want %t", link, got, want)
		}
	}
}

// testGitHubWebBaseURL is the browser origin of the httptest GitHub fakes,
// whose recorded links are github.com ones.
const testGitHubWebBaseURL = "https://github.com"
