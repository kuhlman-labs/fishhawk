package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// seedRun inserts a run with controlled fields directly into the
// fake's map so list/cancel tests don't depend on POST /v0/runs.
func seedRun(repo *fakeRepo, repoName, workflowID string, state run.State, createdAt time.Time) *run.Run {
	r := &run.Run{
		ID:            uuid.New(),
		Repo:          repoName,
		WorkflowID:    workflowID,
		WorkflowSHA:   "sha-" + string(state),
		TriggerSource: run.TriggerCLI,
		State:         state,
		CreatedAt:     createdAt,
		UpdatedAt:     createdAt,
	}
	repo.mu.Lock()
	repo.runs[r.ID] = r
	repo.mu.Unlock()
	return r
}

func strPtr(s string) *string { return &s }

func TestListRuns_HappyPath(t *testing.T) {
	repo := newFakeRepo()
	t0 := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	seedRun(repo, "x/y", "feature_change", run.StatePending, t0)
	seedRun(repo, "x/y", "feature_change", run.StateRunning, t0.Add(time.Second))
	seedRun(repo, "a/b", "hotfix", run.StateSucceeded, t0.Add(2*time.Second))
	s := newServer(t, repo)

	req := httptest.NewRequest(http.MethodGet, "/v0/runs", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var got struct {
		Items      []runResponse `json:"items"`
		NextCursor string        `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 3 {
		t.Errorf("items = %d, want 3", len(got.Items))
	}
	// created_at DESC: most-recently created comes first.
	if got.Items[0].State != string(run.StateSucceeded) {
		t.Errorf("first state = %q, want succeeded", got.Items[0].State)
	}
	if got.NextCursor != "" {
		t.Errorf("next_cursor = %q, want empty", got.NextCursor)
	}
}

func TestListRuns_RepoFilter(t *testing.T) {
	repo := newFakeRepo()
	t0 := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	seedRun(repo, "x/y", "w", run.StatePending, t0)
	seedRun(repo, "a/b", "w", run.StatePending, t0)
	s := newServer(t, repo)

	req := httptest.NewRequest(http.MethodGet, "/v0/runs?repo=x/y", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got struct {
		Items []runResponse `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Items) != 1 || got.Items[0].Repo != "x/y" {
		t.Errorf("repo filter broken: %+v", got.Items)
	}
}

func TestListRuns_PullRequestURLFilter(t *testing.T) {
	// Threaded-runs view (#216) filters by pull_request_url to find
	// every run on a PR.
	repo := newFakeRepo()
	t0 := time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC)
	target := "https://github.com/x/y/pull/42"
	r1 := seedRun(repo, "x/y", "w", run.StateRunning, t0)
	r1.PullRequestURL = strPtr(target)
	r2 := seedRun(repo, "x/y", "w", run.StateSucceeded, t0.Add(time.Minute))
	r2.PullRequestURL = strPtr(target)
	other := seedRun(repo, "x/y", "w", run.StateRunning, t0.Add(2*time.Minute))
	other.PullRequestURL = strPtr("https://github.com/x/y/pull/99")

	s := newServer(t, repo)

	req := httptest.NewRequest(http.MethodGet, "/v0/runs?pull_request_url="+target, nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got struct {
		Items []runResponse `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Items) != 2 {
		t.Fatalf("filter returned %d items, want 2; items=%+v", len(got.Items), got.Items)
	}
	for _, it := range got.Items {
		if it.PullRequestURL == nil || *it.PullRequestURL != target {
			t.Errorf("filtered row has PullRequestURL = %v, want %s", it.PullRequestURL, target)
		}
	}
}

func TestListRuns_TriggerRefFilter(t *testing.T) {
	// Threaded-runs view (#216) also filters by trigger_ref so the
	// dispatcher's parent-finder + the SPA's "all runs on this
	// issue" view share the same query path.
	repo := newFakeRepo()
	t0 := time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC)
	r1 := seedRun(repo, "x/y", "w", run.StateRunning, t0)
	r1.TriggerRef = strPtr("issue:42")
	r2 := seedRun(repo, "x/y", "w", run.StateSucceeded, t0.Add(time.Minute))
	r2.TriggerRef = strPtr("issue:99")

	s := newServer(t, repo)
	req := httptest.NewRequest(http.MethodGet, "/v0/runs?trigger_ref=issue:42", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got struct {
		Items []runResponse `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Items) != 1 {
		t.Fatalf("filter returned %d items, want 1; items=%+v", len(got.Items), got.Items)
	}
	if got.Items[0].TriggerRef == nil || *got.Items[0].TriggerRef != "issue:42" {
		t.Errorf("filtered row TriggerRef = %v", got.Items[0].TriggerRef)
	}
}

func TestListRuns_StateFilter_BadValue(t *testing.T) {
	s := newServer(t, newFakeRepo())
	req := httptest.NewRequest(http.MethodGet, "/v0/runs?state=fake", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"validation_failed"`) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
}

func TestListRuns_Pagination(t *testing.T) {
	repo := newFakeRepo()
	t0 := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		seedRun(repo, "x/y", "w", run.StatePending, t0.Add(time.Duration(i)*time.Second))
	}
	s := newServer(t, repo)

	// Page 1: limit=2.
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs?limit=2", nil))
	var page1 struct {
		Items      []runResponse `json:"items"`
		NextCursor string        `json:"next_cursor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page1)
	if len(page1.Items) != 2 {
		t.Errorf("page1 size = %d, want 2", len(page1.Items))
	}
	if page1.NextCursor == "" {
		t.Fatal("page1 next_cursor empty")
	}

	// Follow cursor — page 2.
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs?limit=2&cursor="+page1.NextCursor, nil))
	var page2 struct {
		Items      []runResponse `json:"items"`
		NextCursor string        `json:"next_cursor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page2)
	if len(page2.Items) != 2 {
		t.Errorf("page2 size = %d, want 2", len(page2.Items))
	}
	if page2.NextCursor == "" {
		t.Fatal("page2 next_cursor empty")
	}

	// Page 3 — last item, empty cursor.
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs?limit=2&cursor="+page2.NextCursor, nil))
	var page3 struct {
		Items      []runResponse `json:"items"`
		NextCursor string        `json:"next_cursor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page3)
	if len(page3.Items) != 1 {
		t.Errorf("page3 size = %d, want 1", len(page3.Items))
	}
	if page3.NextCursor != "" {
		t.Errorf("page3 cursor = %q, want empty", page3.NextCursor)
	}
}

func TestListRuns_RepoError(t *testing.T) {
	repo := newFakeRepo()
	repo.listErr = errors.New("db down")
	s := newServer(t, repo)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs", nil))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

// TestListRuns_SliceIndexPresent_DependsOnAbsent (E48.99 / #2546) pins the
// deliberate no-N+1 split: slice_index (a pure row projection) rides the list
// row for a decomposed child, but slice_depends_on (which needs a per-row plan
// load) is ABSENT — a later refactor that quietly added a per-row plan load
// would break this.
func TestListRuns_SliceIndexPresent_DependsOnAbsent(t *testing.T) {
	repo := newFakeRepo()
	child := seedRun(repo, "x/y", "feature_change", run.StateRunning, time.Now().UTC())
	parentID := uuid.New()
	idx := 2
	child.DecomposedFrom = &parentID
	child.SliceIndex = &idx
	s := newServer(t, repo)

	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	var got struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(got.Items))
	}
	if si, ok := got.Items[0]["slice_index"]; !ok || si != float64(2) {
		t.Errorf("list row slice_index = %v (present=%v), want 2", si, ok)
	}
	if _, present := got.Items[0]["slice_depends_on"]; present {
		t.Error("list row carries slice_depends_on — the list path must stay free of the per-row plan load (no N+1)")
	}
}

// TestFakeRepo_ListRuns_DecomposedFromFilter pins the step-5 fake fix (#2546):
// fakeRepo.ListRuns must honour the DecomposedFrom filter the wave-order guard's
// sibling walk depends on. Without the arm every seeded run appears as a sibling
// of any parent, so a guard test could pass for the wrong reason. A decoy run
// under a DIFFERENT parent must be excluded. (The guard's own tests run against
// orchestratorRepo, which can serve the plan load fakeRepo cannot; this pins the
// fakeRepo arm directly so the edit is load-bearing.)
func TestFakeRepo_ListRuns_DecomposedFromFilter(t *testing.T) {
	repo := newFakeRepo()
	parentA, parentB := uuid.New(), uuid.New()
	childA := seedRun(repo, "x/y", "w", run.StateRunning, time.Now().UTC())
	childA.DecomposedFrom = &parentA
	decoy := seedRun(repo, "x/y", "w", run.StateRunning, time.Now().UTC())
	decoy.DecomposedFrom = &parentB

	got, err := repo.ListRuns(context.Background(), run.ListRunsFilter{
		DecomposedFrom: &parentA, Limit: 100,
	})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(got) != 1 || got[0].ID != childA.ID {
		t.Errorf("ListRuns(DecomposedFrom=A) = %d rows, want only childA %s (decoy under B must be excluded)", len(got), childA.ID)
	}
}

func TestListRuns_NilRepo(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/runs", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestListRuns_RunnerKindFilter_Forwards(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)
	req := httptest.NewRequest(http.MethodGet, "/v0/runs?runner_kind=github_actions", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	if repo.lastListFilter.RunnerKind == nil {
		t.Fatal("RunnerKind filter not forwarded to repo")
	}
	if *repo.lastListFilter.RunnerKind != run.RunnerKindGitHubActions {
		t.Errorf("RunnerKind filter = %q, want github_actions", *repo.lastListFilter.RunnerKind)
	}
}

func TestListRuns_RunnerKindFilter_RejectsUnknown(t *testing.T) {
	repo := newFakeRepo()
	s := newServer(t, repo)
	req := httptest.NewRequest(http.MethodGet, "/v0/runs?runner_kind=k8s", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

// --- Repo-scoped list filtering (#2071) ---

// listRunsVisible drives GET /v0/runs through the handler with a filtered
// cookie identity and returns the decoded page.
func listRunsVisible(t *testing.T, s *Server, query string) (repos []string, nextCursor string, rec *httptest.ResponseRecorder) {
	t.Helper()
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/v0/runs"+query, nil), memberIdentity())
	rec = httptest.NewRecorder()
	s.handleListRuns(rec, req)
	if rec.Code != http.StatusOK {
		return nil, "", rec
	}
	var got struct {
		Items      []runResponse `json:"items"`
		NextCursor string        `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, it := range got.Items {
		repos = append(repos, it.Repo)
	}
	return repos, got.NextCursor, rec
}

func visibilityListServer(repo *fakeRepo, vis RepoVisibility, role string) *Server {
	return New(Config{Addr: "127.0.0.1:0", RunRepo: repo,
		AccountRoles: fakeAccountRoles{role: role}, RepoVisibility: vis})
}

// TestListRuns_RepoVisibilityFiltersPage covers the member (filtered) view,
// the admin bypass (mode f), and the no-mirror posture (mode g).
func TestListRuns_RepoVisibilityFiltersPage(t *testing.T) {
	t0 := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	newRepo := func() *fakeRepo {
		fr := newFakeRepo()
		seedRun(fr, "acme/app", "feature_change", run.StatePending, t0)
		seedRun(fr, "other/secret", "feature_change", run.StatePending, t0.Add(time.Second))
		return fr
	}
	visible := map[string]bool{"acme/app": true}

	t.Run("member sees only the repos they can read", func(t *testing.T) {
		s := visibilityListServer(newRepo(), newFakeRepoVisibility(visible), account.RoleMember)
		repos, _, rec := listRunsVisible(t, s, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(repos) != 1 || repos[0] != "acme/app" {
			t.Fatalf("repos = %v, want [acme/app]", repos)
		}
	})

	t.Run("mode f: admin sees every repo", func(t *testing.T) {
		s := visibilityListServer(newRepo(), newFakeRepoVisibility(visible), account.RoleAdmin)
		repos, _, _ := listRunsVisible(t, s, "")
		if len(repos) != 2 {
			t.Fatalf("repos = %v, want both", repos)
		}
	})

	t.Run("mode g: no mirror wired lists everything", func(t *testing.T) {
		s := visibilityListServer(newRepo(), nil, account.RoleMember)
		repos, _, _ := listRunsVisible(t, s, "")
		if len(repos) != 2 {
			t.Fatalf("repos = %v, want both", repos)
		}
	})

	t.Run("mode h: mirror store fault 503s the page", func(t *testing.T) {
		vis := &fakeRepoVisibility{visible: map[string]bool{}, err: errors.New("db down")}
		s := visibilityListServer(newRepo(), vis, account.RoleMember)
		_, _, rec := listRunsVisible(t, s, "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body %s", rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec, "service_unavailable")
	})

	t.Run("mode e: cross-forge rows are denied with no forge call", func(t *testing.T) {
		fr := newFakeRepo()
		seedRun(fr, "acme/app", "feature_change", run.StatePending, t0)
		seedRun(fr, "gl-group/app", "feature_change", run.StatePending, t0.Add(time.Second))
		vis := newFakeRepoVisibility(map[string]bool{"acme/app": true, "gl-group/app": true})
		s := New(Config{Addr: "127.0.0.1:0", RunRepo: fr,
			AccountRoles:   fakeAccountRoles{role: account.RoleMember},
			RepoVisibility: vis,
			RepoProviders:  mapProviderResolver{"acme/app": "github", "gl-group/app": "gitlab"}})
		repos, _, _ := listRunsVisible(t, s, "")
		if len(repos) != 1 || repos[0] != "acme/app" {
			t.Fatalf("repos = %v, want [acme/app] — the gitlab row is cross-forge", repos)
		}
		for _, c := range vis.calls {
			if strings.Contains(c, "gl-group/app") {
				t.Fatalf("mirror consulted for a cross-forge repo: %v", vis.calls)
			}
		}
	})
}

// TestListRuns_RepoVisibilityShortPagesFollowCursor pins the accepted
// pagination artifact: because the offset cursor counts PRE-filter rows, a
// filtered page can come back shorter than `limit` with next_cursor still set.
// Following the cursor to exhaustion must still yield every visible run
// exactly once — the property clients actually depend on.
func TestListRuns_RepoVisibilityShortPagesFollowCursor(t *testing.T) {
	fr := newFakeRepo()
	t0 := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	wantVisible := map[string]bool{}
	// Interleave visible and invisible repos so most pages are short.
	for i := 0; i < 10; i++ {
		repoName := "other/secret"
		if i%2 == 0 {
			repoName = "acme/app"
		}
		r := seedRun(fr, repoName, "feature_change", run.StatePending, t0.Add(time.Duration(i)*time.Second))
		if repoName == "acme/app" {
			wantVisible[r.ID.String()] = true
		}
	}
	s := visibilityListServer(fr, newFakeRepoVisibility(map[string]bool{"acme/app": true}), account.RoleMember)

	seen := map[string]int{}
	cursor := ""
	sawShortPage := false
	for pages := 0; pages < 20; pages++ {
		q := "?limit=2"
		if cursor != "" {
			q += "&cursor=" + cursor
		}
		req := withIdentity(httptest.NewRequest(http.MethodGet, "/v0/runs"+q, nil), memberIdentity())
		rec := httptest.NewRecorder()
		s.handleListRuns(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		var got struct {
			Items      []runResponse `json:"items"`
			NextCursor string        `json:"next_cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Items) < 2 && got.NextCursor != "" {
			sawShortPage = true
		}
		for _, it := range got.Items {
			if it.Repo != "acme/app" {
				t.Fatalf("page leaked a non-visible repo: %s", it.Repo)
			}
			seen[it.ID.String()]++
		}
		cursor = got.NextCursor
		if cursor == "" {
			break
		}
	}
	if cursor != "" {
		t.Fatal("cursor never exhausted")
	}
	if !sawShortPage {
		t.Error("expected at least one short page with a non-empty next_cursor")
	}
	if len(seen) != len(wantVisible) {
		t.Fatalf("saw %d distinct visible runs, want %d", len(seen), len(wantVisible))
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("run %s returned %d times, want exactly 1", id, n)
		}
		if !wantVisible[id] {
			t.Errorf("run %s should not be visible", id)
		}
	}
}

// --- include=merge_candidate_pass (#5683) ---

// headOfLineWireListPass drives GET /v0/runs with id and returns the
// recorder plus each row's merge_candidate_pass block by run id.
func headOfLineWireListPass(t *testing.T, s *Server, query string, id Identity) (*httptest.ResponseRecorder, map[uuid.UUID]*runMergeCandidatePassPayload) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleListRuns(rec, withIdentity(httptest.NewRequest(http.MethodGet, "/v0/runs"+query, nil), id))
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	var got struct {
		Items []runResponse `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	out := map[uuid.UUID]*runMergeCandidatePassPayload{}
	for _, it := range got.Items {
		out[it.ID] = it.MergeCandidatePass
	}
	return rec, out
}

// TestListRuns_HeadOfLineWireIncludeMergeCandidatePass (#5683 r1) on the real
// stores: A is live with a re-opened pending implement and a live trigger
// (live_head true); B is held with a live trigger on a pending implement
// (live_head false); C has a pending implement and no trigger (no block); D's
// trigger was consumed by a merge_candidate_verified row (no block). Without
// the include no row carries a block. Counterfactual: the resolver body
// returns nil → A and B RED.
func TestListRuns_HeadOfLineWireIncludeMergeCandidatePass(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	f.setStage(a.impl.ID, run.StageStatePending)
	f.setStage(b.impl.ID, run.StageStatePending)
	f.seedTrigger(b, "b0")
	c := f.seed("c", "c0", []byte(mcvUndelegatedSpecYAML))
	f.setStage(c.impl.ID, run.StageStatePending)
	d := f.seed("d", "d0", []byte(mcvUndelegatedSpecYAML))
	f.seedTrigger(d, "d0")
	f.verdict(d, mergeCandidateResultPassed)
	f.setStage(d.impl.ID, run.StageStatePending)
	op := mqrOperator("")

	rec, blocks := headOfLineWireListPass(t, f.srv, "?include=merge_candidate_pass", op)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d:\n%s", rec.Code, rec.Body.String())
	}
	if p := blocks[a.id]; p == nil || p.StageID != a.impl.ID.String() || p.TriggerSequence <= 0 || !p.LiveHead {
		t.Fatalf("A block = %+v, want stage %s, a trigger sequence and live_head true", p, a.impl.ID)
	}
	if p := blocks[b.id]; p == nil || p.StageID != b.impl.ID.String() || p.LiveHead {
		t.Fatalf("B block = %+v, want stage %s with live_head false", p, b.impl.ID)
	}
	if p := blocks[c.id]; p != nil {
		t.Fatalf("C block = %+v, want none (no trigger)", p)
	}
	if p := blocks[d.id]; p != nil {
		t.Fatalf("D block = %+v, want none (consumed trigger)", p)
	}
	if !strings.Contains(rec.Body.String(), `"live_head":false`) {
		t.Fatalf("live_head false must be on the wire:\n%s", rec.Body.String())
	}

	_, plain := headOfLineWireListPass(t, f.srv, "", op)
	for id, p := range plain {
		if p != nil {
			t.Fatalf("run %s carries merge_candidate_pass without the include: %+v", id, p)
		}
	}
	// Comma-separated and repeated forms parse the same.
	if _, again := headOfLineWireListPass(t, f.srv, "?include=merge_candidate_pass,&include=merge_candidate_pass", op); again[a.id] == nil {
		t.Fatal("repeated / comma-separated include dropped A's block")
	}
}

// TestListRuns_HeadOfLineWireIncludeRefusals (#5683 r2): with a real run
// present, include=merge_candidate_pass refuses an anonymous caller 401
// authentication_required and a run-bound mcp:run token 403
// run_token_forbidden, and include=bogus is 400 validation_failed naming the
// field, the value and the allowed set. Counterfactual: delete each check in
// turn → 200 → RED.
func TestListRuns_HeadOfLineWireIncludeRefusals(t *testing.T) {
	f := newMCQFixture(t)
	f.wave()
	cases := []struct {
		name   string
		query  string
		id     Identity
		status int
		code   string
	}{
		{"anonymous", "?include=merge_candidate_pass", Identity{Subject: "anonymous"}, http.StatusUnauthorized, "authentication_required"},
		{"run-bound", "?include=merge_candidate_pass", Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "t-run", Scopes: []string{"read:runs", "read:audit"}}, http.StatusForbidden, "run_token_forbidden"},
		{"bogus include", "?include=bogus", mqrOperator(""), http.StatusBadRequest, "validation_failed"},
		{"bogus beside a good include", "?include=merge_candidate_pass,bogus", mqrOperator(""), http.StatusBadRequest, "validation_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := headOfLineWireListPass(t, f.srv, tc.query, tc.id)
			requireErrorCode(t, rec, tc.status, tc.code)
			if tc.status == http.StatusBadRequest && (!strings.Contains(rec.Body.String(), `"field":"include"`) || !strings.Contains(rec.Body.String(), `"got":"bogus"`)) {
				t.Fatalf("400 details = %s, want field include and got bogus", rec.Body.String())
			}
		})
	}
	// Without the include, an anonymous and a run-bound caller list as before.
	for _, id := range []Identity{{Subject: "anonymous"}, {Subject: "mcp:run:" + uuid.NewString(), TokenID: "t-run"}} {
		if rec, _ := headOfLineWireListPass(t, f.srv, "", id); rec.Code != http.StatusOK {
			t.Fatalf("plain list for %s = %d, want 200", id.Subject, rec.Code)
		}
	}
}

// TestListRuns_HeadOfLineWireIncludeRunBoundMintedToken (#5683 criterion
// include-run-bound-403): a run-bound token MINTED by the real mcptoken store
// for a seeded run, presented as a bearer through bearerAuth, is refused 403
// run_token_forbidden under include=merge_candidate_pass with no pass block
// in the body, while the same bearer lists 200 without the include (so the
// 403 is the include check, not an authentication failure). Counterfactual:
// delete the run-bound check in handleListRuns → 200 → RED.
func TestListRuns_HeadOfLineWireIncludeRunBoundMintedToken(t *testing.T) {
	f := newMCQFixture(t)
	a, _ := f.wave()
	tok, err := mcptoken.NewPostgresRepository(f.pool).Issue(context.Background(), mcptoken.IssueParams{
		RunID: a.id, Scopes: []string{"mcp:read", "read:runs", "read:audit"}})
	if err != nil {
		t.Fatalf("mint run-bound token: %v", err)
	}
	h := f.srv.bearerAuth(nil, mcptoken.NewPostgresRepository(f.pool), nil)(http.HandlerFunc(f.srv.handleListRuns))
	call := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/runs"+query, nil)
		req.Header.Set("Authorization", "Bearer "+tok.PlainText)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := call(""); rec.Code != http.StatusOK {
		t.Fatalf("fixture: plain list with the minted run-bound bearer = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	rec := call("?include=merge_candidate_pass")
	requireErrorCode(t, rec, http.StatusForbidden, "run_token_forbidden")
	if body := rec.Body.String(); strings.Contains(body, "merge_candidate_pass\":{") || strings.Contains(body, a.impl.ID.String()) {
		t.Fatalf("refusal body leaks a pass block:\n%s", body)
	}
}
