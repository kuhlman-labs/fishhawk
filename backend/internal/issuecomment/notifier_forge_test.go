package issuecomment

// Forge-routed issue-locus comment tests (E45.52 / #3481): a run whose
// InstallationRef carries a non-GitHub scheme (`gitlab:5`) posts its anchor,
// pings, CI-retry, budget-alert and generic comments through
// forge.IssueOperations, with edit-in-place negotiated via the optional
// forge.IssueCommentEditor. notifier_test.go / ping_test.go are the
// byte-identical GitHub control and are NOT edited (approval condition 4).
//
// This file is package-INTERNAL (not issuecomment_test) because the generic
// contextFor → post path has NO exported caller in the tree (see
// TestNotify_IssueAnchoredSuppression's note in notifier_test.go), and
// approval condition 2 requires that path pinned on the forge fake
// (TestContextFor_GitLab_GenericPost). The external fakes in notifier_test.go
// live in a different package, so this file carries its own minimal fakes;
// every other test here still drives an EXPORTED Notify* entry point.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	forgegitlab "github.com/kuhlman-labs/fishhawk/backend/internal/forge/gitlab"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// ---------------------------------------------------------------------
// Fakes.
// ---------------------------------------------------------------------

// forgeCall records one forge.IssueOperations / IssueCommentEditor call.
type forgeCall struct {
	method    string // FetchIssueComments | PostIssueComment | PostIssueCommentWithID | EditIssueComment
	scope     forge.CredentialScope
	repo      forge.RepoRef
	number    int
	commentID int64
	body      string
}

// fakeForgeOps implements forge.IssueOperations WITHOUT the editor: the
// append-only forge. Embed it in fakeForgeEditor for the edit-capable one.
type fakeForgeOps struct {
	mu       sync.Mutex
	calls    []forgeCall
	comments []forge.IssueComment
	postErr  error
	fetchErr error
}

var _ forge.IssueOperations = (*fakeForgeOps)(nil)

func (f *fakeForgeOps) record(c forgeCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
}

func (f *fakeForgeOps) callsFor(method string) []forgeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []forgeCall
	for _, c := range f.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeForgeOps) FetchIssue(context.Context, forge.CredentialScope, forge.RepoRef, int) (*forge.Issue, error) {
	return nil, errors.New("fake forge: FetchIssue not expected")
}

func (f *fakeForgeOps) FetchIssueComments(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int) ([]forge.IssueComment, error) {
	f.record(forgeCall{method: "FetchIssueComments", scope: scope, repo: repo, number: number})
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return f.comments, nil
}

func (f *fakeForgeOps) PostIssueComment(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int, body string) error {
	f.record(forgeCall{method: "PostIssueComment", scope: scope, repo: repo, number: number, body: body})
	return f.postErr
}

func (f *fakeForgeOps) SetIssueState(context.Context, forge.CredentialScope, forge.RepoRef, int, forge.IssueStateUpdate) error {
	return errors.New("fake forge: SetIssueState not expected")
}

// fakeForgeEditor is the edit-capable forge: IssueOperations + the optional
// forge.IssueCommentEditor capability.
type fakeForgeEditor struct {
	fakeForgeOps
	nextID  int64
	editErr error
}

var _ forge.IssueCommentEditor = (*fakeForgeEditor)(nil)

func (f *fakeForgeEditor) PostIssueCommentWithID(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int, body string) (int64, error) {
	f.mu.Lock()
	f.nextID++
	id := f.nextID
	f.mu.Unlock()
	f.record(forgeCall{method: "PostIssueCommentWithID", scope: scope, repo: repo, number: number, body: body, commentID: id})
	if f.postErr != nil {
		return 0, f.postErr
	}
	return id, nil
}

func (f *fakeForgeEditor) EditIssueComment(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int, commentID int64, body string) error {
	f.record(forgeCall{method: "EditIssueComment", scope: scope, repo: repo, number: number, commentID: commentID, body: body})
	return f.editErr
}

// forgeTestGitHub is a minimal IssueCommenter whose every call is recorded,
// so a forge-routed test can assert ZERO GitHub calls and the github control
// can assert the create landed here.
type forgeTestGitHub struct {
	mu      sync.Mutex
	creates []forgeCall
	updates []forgeCall
	lists   []forgeCall
}

func (g *forgeTestGitHub) total() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.creates) + len(g.updates) + len(g.lists)
}

func (g *forgeTestGitHub) CreateIssueComment(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, issueNumber int, body string) (*githubclient.IssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.creates = append(g.creates, forgeCall{method: "CreateIssueComment", scope: scope, repo: repo, number: issueNumber, body: body})
	return &githubclient.IssueComment{ID: int64(len(g.creates)), Body: body}, nil
}

func (g *forgeTestGitHub) UpdateIssueComment(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, commentID int64, body string) (*githubclient.IssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.updates = append(g.updates, forgeCall{method: "UpdateIssueComment", scope: scope, repo: repo, commentID: commentID, body: body})
	return &githubclient.IssueComment{ID: commentID, Body: body}, nil
}

func (g *forgeTestGitHub) CreateReview(context.Context, forge.CredentialScope, githubclient.RepoRef, int, githubclient.CreateReviewParams) (*githubclient.CreateReviewResult, error) {
	return nil, errors.New("fake github: CreateReview not expected")
}

func (g *forgeTestGitHub) ListIssueComments(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, number int) ([]githubclient.FetchedIssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lists = append(g.lists, forgeCall{method: "ListIssueComments", scope: scope, repo: repo, number: number})
	return nil, nil
}

// forgeTestRuns is a one-run run.Repository. stages, when set, is what
// ListStagesForRun serves (the anchor renders a stage's reviews only when that
// stage exists on the run).
type forgeTestRuns struct {
	run.Repository
	row    *run.Run
	stages []*run.Stage
}

func (r *forgeTestRuns) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if r.row == nil || r.row.ID != id {
		return nil, run.ErrNotFound
	}
	return r.row, nil
}

func (r *forgeTestRuns) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return r.stages, nil
}

func (r *forgeTestRuns) ListRuns(context.Context, run.ListRunsFilter) ([]*run.Run, error) {
	return nil, nil
}

// forgeTestAudit records appends and serves them (plus pre-seeded rows) back
// through the two list queries the notifier uses.
type forgeTestAudit struct {
	audit.Repository
	mu       sync.Mutex
	seeded   []*audit.Entry
	appended []audit.ChainAppendParams
}

func (a *forgeTestAudit) seed(runID uuid.UUID, category string, payload map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	body, _ := json.Marshal(payload)
	r := runID
	a.seeded = append(a.seeded, &audit.Entry{
		ID: uuid.New(), Sequence: int64(len(a.seeded) + 1), RunID: &r, Category: category, Payload: body,
	})
}

// seedPayload seeds a row whose payload is json.Marshal of v — used with the
// REAL planreview payload structs so a test crosses the payload-struct ↔
// renderer seam on the production wire tags.
func (a *forgeTestAudit) seedPayload(t *testing.T, runID uuid.UUID, category string, v any) {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s payload: %v", category, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	r := runID
	a.seeded = append(a.seeded, &audit.Entry{
		ID: uuid.New(), Sequence: int64(len(a.seeded) + 1), RunID: &r, Category: category, Payload: body,
	})
}

func (a *forgeTestAudit) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appended = append(a.appended, p)
	r := p.RunID
	return &audit.Entry{ID: uuid.New(), RunID: &r}, nil
}

func (a *forgeTestAudit) entries(runID uuid.UUID, category string) []*audit.Entry {
	out := []*audit.Entry{}
	for _, e := range a.seeded {
		if e.RunID != nil && *e.RunID == runID && (category == "" || e.Category == category) {
			out = append(out, e)
		}
	}
	for i, p := range a.appended {
		if p.RunID == runID && (category == "" || p.Category == category) {
			r := p.RunID
			out = append(out, &audit.Entry{
				ID: uuid.New(), Sequence: int64(len(a.seeded) + i + 1), RunID: &r,
				Category: p.Category, Payload: p.Payload, Timestamp: p.Timestamp,
			})
		}
	}
	return out
}

func (a *forgeTestAudit) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.entries(runID, category), nil
}

func (a *forgeTestAudit) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.entries(runID, ""), nil
}

// rowsFor returns the appended rows of one category, decoded.
func (a *forgeTestAudit) rowsFor(category string) []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []map[string]any
	for _, p := range a.appended {
		if p.Category != category {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(p.Payload, &m); err != nil {
			m = map[string]any{"_undecodable": string(p.Payload)}
		}
		out = append(out, m)
	}
	return out
}

// ---------------------------------------------------------------------
// Fixtures.
// ---------------------------------------------------------------------

func strPtr(s string) *string { return &s }
func i64Ptr(v int64) *int64   { return &v }

// gitlabRun is the canonical GitLab-triggered issue-anchored run: NO
// InstallationID, InstallationRef gitlab:5, a NESTED repo path, issue 7.
func gitlabRun() *run.Run {
	return &run.Run{
		ID:              uuid.New(),
		Repo:            "group/sub/proj",
		WorkflowID:      "feature_change",
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      strPtr("issue:7"),
		InstallationRef: strPtr("gitlab:5"),
		State:           run.StateRunning,
	}
}

// githubRun is the GitHub control: InstallationID 99, bare-decimal ref.
func githubRun() *run.Run {
	return &run.Run{
		ID:              uuid.New(),
		Repo:            "x/y",
		WorkflowID:      "feature_change",
		TriggerSource:   run.TriggerGitHubIssue,
		TriggerRef:      strPtr("issue:42"),
		InstallationID:  i64Ptr(99),
		InstallationRef: strPtr("99"),
		State:           run.StateRunning,
	}
}

type forgeHarness struct {
	row   *run.Run
	gh    *forgeTestGitHub
	au    *forgeTestAudit
	n     *Notifier
	asked []string // families the resolver was asked for
}

// newForgeHarness wires a Notifier whose ForgeIssueOps returns ops for the
// "gitlab" family (nil for any other) and records which families it was asked
// for. ops may be nil to model "resolver returns nil".
func newForgeHarness(t *testing.T, row *run.Run, ops forge.IssueOperations) *forgeHarness {
	t.Helper()
	h := &forgeHarness{row: row, gh: &forgeTestGitHub{}, au: &forgeTestAudit{}}
	h.n = New(Deps{
		GitHub: h.gh,
		ForgeIssueOps: func(forgeID string) forge.IssueOperations {
			h.asked = append(h.asked, forgeID)
			if forgeID != commentFamilyGitLab {
				return nil
			}
			return ops
		},
		Runs:        &forgeTestRuns{row: row},
		Audit:       h.au,
		ExternalURL: "https://app.fishhawk.example.com",
		Now:         func() time.Time { return time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC) },
	})
	if h.n == nil {
		t.Fatal("notifier nil")
	}
	return h
}

var (
	wantGitLabScope = forge.FromRef("gitlab:5")
	wantGitLabRepo  = forge.RepoRef{Owner: "group/sub", Name: "proj"}
)

func assertGitLabTarget(t *testing.T, c forgeCall) {
	t.Helper()
	if c.scope != wantGitLabScope {
		t.Errorf("%s scope = %q; want gitlab:5", c.method, c.scope.Ref())
	}
	if c.repo != wantGitLabRepo {
		t.Errorf("%s repo = %+v; want {group/sub proj} (LAST-slash split)", c.method, c.repo)
	}
	if c.number != 7 {
		t.Errorf("%s issue number = %d; want 7", c.method, c.number)
	}
}

func assertNoGitHub(t *testing.T, gh *forgeTestGitHub) {
	t.Helper()
	if n := gh.total(); n != 0 {
		t.Errorf("fakeGitHub received %d call(s); a forge-routed run must never touch the GitHub client", n)
	}
}

// ---------------------------------------------------------------------
// (a) Family derivation.
// ---------------------------------------------------------------------

func TestCommentForgeFamily(t *testing.T) {
	cases := []struct {
		name string
		row  *run.Run
		want string
	}{
		{"nil run", nil, "github"},
		{"nil ref", &run.Run{}, "github"},
		{"empty ref", &run.Run{InstallationRef: strPtr("")}, "github"},
		{"bare decimal (GitHub App installation id)", &run.Run{InstallationRef: strPtr("123")}, "github"},
		{"gitlab scheme", &run.Run{InstallationRef: strPtr("gitlab:5")}, "gitlab"},
		{"gitlab_ci kind with nil ref", &run.Run{RunnerKind: run.RunnerKindGitLabCI}, "gitlab"},
		{"gitlab_ci kind wins over a github ref", &run.Run{RunnerKind: run.RunnerKindGitLabCI, InstallationRef: strPtr("123")}, "gitlab"},
		{"empty scheme returned verbatim, not laundered to github", &run.Run{InstallationRef: strPtr(":x")}, ""},
		{"other scheme", &run.Run{InstallationRef: strPtr("bitbucket:ws")}, "bitbucket"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := commentForgeFamily(tc.row); got != tc.want {
				t.Errorf("commentForgeFamily = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestSplitRepoLastSlash(t *testing.T) {
	cases := []struct {
		in   string
		want forge.RepoRef
		ok   bool
	}{
		{"group/sub/proj", forge.RepoRef{Owner: "group/sub", Name: "proj"}, true},
		{"x/y", forge.RepoRef{Owner: "x", Name: "y"}, true},
		{"no-slash", forge.RepoRef{}, false},
		{"/leading", forge.RepoRef{}, false},
		{"trailing/", forge.RepoRef{}, false},
		{"", forge.RepoRef{}, false},
	}
	for _, tc := range cases {
		got, ok := splitRepoLastSlash(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("splitRepoLastSlash(%q) = (%+v, %v); want (%+v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// ---------------------------------------------------------------------
// (b) Edit-in-place on a forge implementing IssueCommentEditor.
// ---------------------------------------------------------------------

func TestNotifyStatusUpdate_GitLab_EditInPlace(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeEditor{}
	h := newForgeHarness(t, row, ops)
	ctx := context.Background()

	if err := h.n.NotifyStatusUpdate(ctx, row.ID, "status v1"); err != nil {
		t.Fatalf("first NotifyStatusUpdate: %v", err)
	}
	posts := ops.callsFor("PostIssueCommentWithID")
	if len(posts) != 1 {
		t.Fatalf("first call: PostIssueCommentWithID calls = %d; want 1 (calls: %+v)", len(posts), ops.calls)
	}
	assertGitLabTarget(t, posts[0])
	if posts[0].body != "status v1" {
		t.Errorf("posted body = %q", posts[0].body)
	}
	if got := ops.callsFor("PostIssueComment"); len(got) != 0 {
		t.Errorf("editor-capable forge must post via PostIssueCommentWithID, not PostIssueComment; got %d", len(got))
	}
	rows := h.au.rowsFor(CategoryStatusCommentPosted)
	if len(rows) != 1 {
		t.Fatalf("status_comment_posted rows = %d; want 1", len(rows))
	}
	if got := rows[0]["github_comment_id"]; got != float64(1) {
		t.Errorf("github_comment_id = %v; want 1 (the id the forge returned)", got)
	}
	if got := rows[0]["forge"]; got != "gitlab" {
		t.Errorf("forge = %v; want gitlab", got)
	}
	if got := rows[0]["comment_mode"]; got != commentModeEditInPlace {
		t.Errorf("comment_mode = %v; want %s", got, commentModeEditInPlace)
	}
	if got := rows[0]["repo"]; got != "group/sub/proj" {
		t.Errorf("repo = %v; want group/sub/proj", got)
	}
	// The FIRST call legitimately lists the thread once (empty audit chain →
	// orphan rediscovery before creating); the second must not list again.
	listsAfterFirst := len(ops.callsFor("FetchIssueComments"))
	if listsAfterFirst != 1 {
		t.Errorf("first call FetchIssueComments calls = %d; want exactly 1 (rediscovery on an empty chain)", listsAfterFirst)
	}

	if err := h.n.NotifyStatusUpdate(ctx, row.ID, "status v2"); err != nil {
		t.Fatalf("second NotifyStatusUpdate: %v", err)
	}
	edits := ops.callsFor("EditIssueComment")
	if len(edits) != 1 {
		t.Fatalf("second call: EditIssueComment calls = %d; want 1 (calls: %+v)", len(edits), ops.calls)
	}
	assertGitLabTarget(t, edits[0])
	if edits[0].commentID != 1 || edits[0].body != "status v2" {
		t.Errorf("edit = %+v; want id 1 body 'status v2'", edits[0])
	}
	if got := ops.callsFor("PostIssueCommentWithID"); len(got) != 1 {
		t.Errorf("second call must EDIT, not post again; PostIssueCommentWithID calls = %d", len(got))
	}
	if got := ops.callsFor("FetchIssueComments"); len(got) != listsAfterFirst {
		t.Errorf("an audited id must not trigger marker rediscovery; FetchIssueComments calls went %d → %d", listsAfterFirst, len(got))
	}
	rows = h.au.rowsFor(CategoryStatusCommentPosted)
	if len(rows) != 2 || rows[1]["github_comment_id"] != float64(1) || rows[1]["comment_mode"] != commentModeEditInPlace {
		t.Errorf("second audit row = %+v; want id 1, edit_in_place", rows)
	}
	assertNoGitHub(t, h.gh)
}

// ---------------------------------------------------------------------
// (c) Append-only degradation on a forge WITHOUT the editor.
// ---------------------------------------------------------------------

func TestNotifyStatusUpdate_GitLab_AppendOnlyDegradation(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeOps{}
	h := newForgeHarness(t, row, ops)
	ctx := context.Background()

	for _, body := range []string{"status v1", "status v2"} {
		if err := h.n.NotifyStatusUpdate(ctx, row.ID, body); err != nil {
			t.Fatalf("NotifyStatusUpdate(%q): %v", body, err)
		}
	}
	posts := ops.callsFor("PostIssueComment")
	if len(posts) != 2 {
		t.Fatalf("PostIssueComment calls = %d; want 2 (one fresh comment per update; calls: %+v)", len(posts), ops.calls)
	}
	for _, p := range posts {
		assertGitLabTarget(t, p)
	}
	if posts[0].body != "status v1" || posts[1].body != "status v2" {
		t.Errorf("bodies = %q, %q", posts[0].body, posts[1].body)
	}
	if got := ops.callsFor("FetchIssueComments"); len(got) != 0 {
		t.Errorf("append-only forge must skip marker rediscovery (nothing could act on a match); FetchIssueComments calls = %d", len(got))
	}
	rows := h.au.rowsFor(CategoryStatusCommentPosted)
	if len(rows) != 2 {
		t.Fatalf("status_comment_posted rows = %d; want 2", len(rows))
	}
	for i, r := range rows {
		if r["comment_mode"] != commentModeAppendOnly {
			t.Errorf("row %d comment_mode = %v; want %s", i, r["comment_mode"], commentModeAppendOnly)
		}
		if r["forge"] != "gitlab" {
			t.Errorf("row %d forge = %v; want gitlab", i, r["forge"])
		}
		if r["github_comment_id"] != float64(0) {
			t.Errorf("row %d github_comment_id = %v; want 0 (the forge returned no id)", i, r["github_comment_id"])
		}
	}
	assertNoGitHub(t, h.gh)
}

// ---------------------------------------------------------------------
// (d) Deleted-comment fallback keys on forge.ErrNotFound.
// ---------------------------------------------------------------------

func TestNotifyStatusUpdate_GitLab_DeletedCommentFallsBackToCreate(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeEditor{nextID: 40, editErr: forge.ErrNotFound}
	h := newForgeHarness(t, row, ops)
	h.au.seed(row.ID, CategoryStatusCommentPosted, map[string]any{
		"kind": "status_update", "github_comment_id": 40, "forge": "gitlab", "comment_mode": "edit_in_place",
	})

	if err := h.n.NotifyStatusUpdate(context.Background(), row.ID, "status v2"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	edits := ops.callsFor("EditIssueComment")
	if len(edits) != 1 || edits[0].commentID != 40 {
		t.Fatalf("EditIssueComment calls = %+v; want exactly one on id 40", edits)
	}
	posts := ops.callsFor("PostIssueCommentWithID")
	if len(posts) != 1 {
		t.Fatalf("PostIssueCommentWithID calls = %d; want 1 fresh create after ErrNotFound", len(posts))
	}
	assertGitLabTarget(t, posts[0])
	rows := h.au.rowsFor(CategoryStatusCommentPosted)
	if len(rows) != 1 || rows[0]["github_comment_id"] != float64(41) {
		t.Errorf("audit rows = %+v; want one row carrying the NEW id 41", rows)
	}
	assertNoGitHub(t, h.gh)
}

// A NON-ErrNotFound edit failure must NOT fall back to create (that would
// stack duplicate anchors on a transient forge error) — it surfaces.
func TestNotifyStatusUpdate_GitLab_OtherEditErrorSurfaces(t *testing.T) {
	row := gitlabRun()
	boom := errors.New("gitlab: 502")
	ops := &fakeForgeEditor{nextID: 40, editErr: boom}
	h := newForgeHarness(t, row, ops)
	h.au.seed(row.ID, CategoryStatusCommentPosted, map[string]any{"kind": "status_update", "github_comment_id": 40})

	err := h.n.NotifyStatusUpdate(context.Background(), row.ID, "status v2")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v; want the forge edit error surfaced", err)
	}
	if got := ops.callsFor("PostIssueCommentWithID"); len(got) != 0 {
		t.Errorf("a non-NotFound edit error must not create; PostIssueCommentWithID calls = %d", len(got))
	}
	if rows := h.au.rowsFor(CategoryStatusCommentPosted); len(rows) != 0 {
		t.Errorf("no audit row on a failed edit; got %+v", rows)
	}
}

// ---------------------------------------------------------------------
// (e) Orphan rediscovery through FetchIssueComments.
// ---------------------------------------------------------------------

func TestNotifyStatusUpdate_GitLab_OrphanRediscovery(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeEditor{}
	ops.comments = []forge.IssueComment{
		{ID: 501, Body: "unrelated comment"},
		{ID: 777, Body: stickyMarker(stickyLocusAnchor, row.ID) + "\nstatus v1"},
	}
	h := newForgeHarness(t, row, ops)

	if err := h.n.NotifyStatusUpdate(context.Background(), row.ID, "status v2"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	lists := ops.callsFor("FetchIssueComments")
	if len(lists) != 1 {
		t.Fatalf("FetchIssueComments calls = %d; want 1 (empty audit chain → rediscover)", len(lists))
	}
	assertGitLabTarget(t, lists[0])
	edits := ops.callsFor("EditIssueComment")
	if len(edits) != 1 || edits[0].commentID != 777 {
		t.Fatalf("EditIssueComment calls = %+v; want exactly one on the marker-bearing id 777", edits)
	}
	if got := ops.callsFor("PostIssueCommentWithID"); len(got) != 0 {
		t.Errorf("a rediscovered orphan must be edited, not re-posted; PostIssueCommentWithID calls = %d", len(got))
	}
	rows := h.au.rowsFor(CategoryStatusCommentPosted)
	if len(rows) != 1 || rows[0]["github_comment_id"] != float64(777) {
		t.Errorf("audit rows = %+v; want the recovered id 777 re-persisted", rows)
	}
	assertNoGitHub(t, h.gh)
}

// A FetchIssueComments error fails OPEN to create (the pre-#3481 posture).
func TestNotifyStatusUpdate_GitLab_RediscoveryListErrorDegradesToCreate(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeEditor{}
	ops.fetchErr = errors.New("gitlab: 500")
	h := newForgeHarness(t, row, ops)

	if err := h.n.NotifyStatusUpdate(context.Background(), row.ID, "status v1"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	if got := ops.callsFor("PostIssueCommentWithID"); len(got) != 1 {
		t.Errorf("PostIssueCommentWithID calls = %d; want 1 (list error → create)", len(got))
	}
	if got := ops.callsFor("EditIssueComment"); len(got) != 0 {
		t.Errorf("EditIssueComment calls = %d; want 0", len(got))
	}
}

// ---------------------------------------------------------------------
// (f) Skip rungs: every non-GitHub-family skip is silent — nil error, zero
// forge calls, zero GitHub calls, zero audit rows.
// ---------------------------------------------------------------------

func TestNotifyStatusUpdate_GitLab_SkipRungs(t *testing.T) {
	cases := []struct {
		name string
		row  func() *run.Run
		// deps mutates the Deps before New; nil keeps the default (resolver
		// returning the editor for gitlab).
		deps func(d *Deps, ops forge.IssueOperations)
	}{
		{"ForgeIssueOps nil", gitlabRun, func(d *Deps, _ forge.IssueOperations) { d.ForgeIssueOps = nil }},
		{"resolver returns nil", gitlabRun, func(d *Deps, _ forge.IssueOperations) {
			d.ForgeIssueOps = func(string) forge.IssueOperations { return nil }
		}},
		{"gitlab_ci kind with nil ref", func() *run.Run {
			r := gitlabRun()
			r.RunnerKind = run.RunnerKindGitLabCI
			r.InstallationRef = nil
			return r
		}, nil},
		{"empty ref under gitlab_ci kind", func() *run.Run {
			r := gitlabRun()
			r.RunnerKind = run.RunnerKindGitLabCI
			r.InstallationRef = strPtr("")
			return r
		}, nil},
		{"empty scheme ref (:x) resolves to no forge", func() *run.Run {
			r := gitlabRun()
			r.InstallationRef = strPtr(":x")
			return r
		}, nil},
		{"unparseable trigger ref", func() *run.Run {
			r := gitlabRun()
			r.TriggerRef = strPtr("mr:7")
			return r
		}, nil},
		{"nil trigger ref", func() *run.Run {
			r := gitlabRun()
			r.TriggerRef = nil
			return r
		}, nil},
		{"non-issue-anchored source", func() *run.Run {
			r := gitlabRun()
			r.TriggerSource = run.TriggerCLI
			return r
		}, nil},
		{"repo without a slash", func() *run.Run {
			r := gitlabRun()
			r.Repo = "proj"
			return r
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := tc.row()
			ops := &fakeForgeEditor{}
			gh := &forgeTestGitHub{}
			au := &forgeTestAudit{}
			d := Deps{
				GitHub: gh,
				ForgeIssueOps: func(forgeID string) forge.IssueOperations {
					if forgeID != commentFamilyGitLab {
						return nil
					}
					return ops
				},
				Runs:  &forgeTestRuns{row: row},
				Audit: au,
			}
			if tc.deps != nil {
				tc.deps(&d, ops)
			}
			n := New(d)
			if n == nil {
				t.Fatal("notifier nil")
			}
			if err := n.NotifyStatusUpdate(context.Background(), row.ID, "status v1"); err != nil {
				t.Fatalf("NotifyStatusUpdate: %v (a skip rung must be a silent nil)", err)
			}
			if len(ops.calls) != 0 {
				t.Errorf("forge calls = %+v; want none", ops.calls)
			}
			assertNoGitHub(t, gh)
			if len(au.appended) != 0 {
				t.Errorf("audit rows appended = %d; want 0 (a misconfiguration is not a fact about the run)", len(au.appended))
			}
		})
	}
}

// ---------------------------------------------------------------------
// (g) The github family NEVER consults the forge resolver.
// ---------------------------------------------------------------------

func TestNotifyStatusUpdate_GitHub_NeverConsultsForgeOps(t *testing.T) {
	row := githubRun()
	gh := &forgeTestGitHub{}
	au := &forgeTestAudit{}
	n := New(Deps{
		GitHub: gh,
		ForgeIssueOps: func(forgeID string) forge.IssueOperations {
			t.Fatalf("ForgeIssueOps consulted for family %q on a github-family run", forgeID)
			return nil
		},
		Runs:  &forgeTestRuns{row: row},
		Audit: au,
	})
	if n == nil {
		t.Fatal("notifier nil")
	}
	if err := n.NotifyStatusUpdate(context.Background(), row.ID, "status v1"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	if len(gh.creates) != 1 {
		t.Fatalf("GitHub CreateIssueComment calls = %d; want 1", len(gh.creates))
	}
	c := gh.creates[0]
	if c.scope != forge.FromGitHubInstallationID(99) || c.repo != (forge.RepoRef{Owner: "x", Name: "y"}) || c.number != 42 {
		t.Errorf("github create = %+v; want scope installation 99, repo x/y, issue 42", c)
	}
	rows := au.rowsFor(CategoryStatusCommentPosted)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d; want 1", len(rows))
	}
	// The github payload is byte-identical to the pre-#3481 shape: NO forge /
	// comment_mode keys.
	for _, k := range []string{"forge", "comment_mode"} {
		if _, present := rows[0][k]; present {
			t.Errorf("github-family status_comment_posted payload must not carry %q; got %+v", k, rows[0])
		}
	}
	if len(rows[0]) != 4 {
		t.Errorf("github payload keys = %d (%+v); want exactly kind/issue_number/repo/github_comment_id", len(rows[0]), rows[0])
	}
}

// ---------------------------------------------------------------------
// (h) New relaxation: ForgeIssueOps alone constructs; a github-family run
// then skips (no GitHub client) without panicking.
// ---------------------------------------------------------------------

func TestNew_ForgeOpsWithoutGitHub(t *testing.T) {
	ghRow := githubRun()
	au := &forgeTestAudit{}
	ops := &fakeForgeEditor{}
	n := New(Deps{
		ForgeIssueOps: func(string) forge.IssueOperations { return ops },
		Runs:          &forgeTestRuns{row: ghRow},
		Audit:         au,
	})
	if n == nil {
		t.Fatal("New with ForgeIssueOps but no GitHub must construct; got nil")
	}
	if err := n.NotifyStatusUpdate(context.Background(), ghRow.ID, "status v1"); err != nil {
		t.Fatalf("github-family run on a GitHub-less notifier must skip silently; got %v", err)
	}
	if len(ops.calls) != 0 || len(au.appended) != 0 {
		t.Errorf("github-family run must not reach the forge or the audit log; forge calls %+v, audit %d", ops.calls, len(au.appended))
	}

	// And a gitlab-family run on the same GitHub-less notifier posts.
	glRow := gitlabRun()
	n2 := New(Deps{
		ForgeIssueOps: func(string) forge.IssueOperations { return ops },
		Runs:          &forgeTestRuns{row: glRow},
		Audit:         au,
	})
	if err := n2.NotifyStatusUpdate(context.Background(), glRow.ID, "status v1"); err != nil {
		t.Fatalf("gitlab run: %v", err)
	}
	if got := ops.callsFor("PostIssueCommentWithID"); len(got) != 1 {
		t.Errorf("gitlab run on a GitHub-less notifier: PostIssueCommentWithID calls = %d; want 1", len(got))
	}

	// Neither posting client → nil (the existing "no github" TestNew case
	// has no ForgeIssueOps and stays nil).
	if New(Deps{Runs: &forgeTestRuns{}, Audit: au}) != nil {
		t.Error("New with neither GitHub nor ForgeIssueOps must return nil")
	}
}

// ---------------------------------------------------------------------
// (i) The other routed issue-locus surfaces.
// ---------------------------------------------------------------------

func TestNotifyPageClassForRun_GitLab(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeOps{} // pings are one-shot: the plain PostIssueComment suffices
	h := newForgeHarness(t, row, ops)
	h.au.seed(row.ID, "scope_amendment_requested", map[string]any{"paths": []string{"a.go"}})

	if err := h.n.NotifyPageClassForRun(context.Background(), row.ID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	posts := ops.callsFor("PostIssueComment")
	if len(posts) != 1 {
		t.Fatalf("PostIssueComment calls = %d; want 1 ping (calls: %+v)", len(posts), ops.calls)
	}
	assertGitLabTarget(t, posts[0])
	if !strings.Contains(posts[0].body, "scope amendment") {
		t.Errorf("ping body = %q; want the scope-amendment page", posts[0].body)
	}
	if rows := h.au.rowsFor(CategoryAnchorPingPosted); len(rows) != 1 {
		t.Errorf("anchor_ping_posted rows = %d; want 1", len(rows))
	}
	assertNoGitHub(t, h.gh)
}

func TestNotifyCIRetry_GitLab(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeOps{}
	h := newForgeHarness(t, row, ops)

	if err := h.n.NotifyCIRetry(context.Background(), row.ID, uuid.New(), "ci/build", 1, 2); err != nil {
		t.Fatalf("NotifyCIRetry: %v", err)
	}
	posts := ops.callsFor("PostIssueComment")
	if len(posts) != 1 {
		t.Fatalf("PostIssueComment calls = %d; want 1 (calls: %+v)", len(posts), ops.calls)
	}
	assertGitLabTarget(t, posts[0])
	if !strings.Contains(posts[0].body, "ci/build") {
		t.Errorf("ci-retry body = %q; want the check name", posts[0].body)
	}
	rows := h.au.rowsFor(CategoryIssueCommented)
	if len(rows) != 1 || rows[0]["kind"] != string(KindCIRetry) || rows[0]["retry_attempt"] != float64(1) {
		t.Errorf("issue_commented rows = %+v; want one ci_retry attempt 1", rows)
	}
	assertNoGitHub(t, h.gh)
}

// Approval condition 2: the budget-alert surface lands via ops.PostIssueComment
// with scope gitlab:5.
func TestNotifyBudgetAlert_GitLab(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeOps{}
	h := newForgeHarness(t, row, ops)
	warn := 0.8
	p := BudgetAlertPayload{
		WorkflowID: "feature_change", Period: "weekly", PeriodStart: "2026-09-14T00:00:00Z",
		Spent: 42, Limit: 50, Fraction: 0.84, WarnAt: &warn, Tier: "warn",
	}

	posted, err := h.n.NotifyBudgetAlert(context.Background(), row.ID, p)
	if err != nil {
		t.Fatalf("NotifyBudgetAlert: %v", err)
	}
	if !posted {
		t.Fatal("posted = false; want true (the comment landed on the forge)")
	}
	posts := ops.callsFor("PostIssueComment")
	if len(posts) != 1 {
		t.Fatalf("PostIssueComment calls = %d; want 1 (calls: %+v)", len(posts), ops.calls)
	}
	assertGitLabTarget(t, posts[0])
	rows := h.au.rowsFor(CategoryIssueCommented)
	if len(rows) != 1 || rows[0]["kind"] != string(KindBudgetAlert) || rows[0]["budget_tier"] != "warn" {
		t.Errorf("issue_commented rows = %+v; want one budget_alert warn", rows)
	}
	assertNoGitHub(t, h.gh)

	// Per-period/per-tier dedup still holds on the forge path.
	posted, err = h.n.NotifyBudgetAlert(context.Background(), row.ID, p)
	if err != nil || posted {
		t.Errorf("second identical alert: posted=%v err=%v; want a silent dedup skip", posted, err)
	}
	if got := ops.callsFor("PostIssueComment"); len(got) != 1 {
		t.Errorf("dedup: PostIssueComment calls = %d; want still 1", len(got))
	}
}

// Approval condition 2: the generic contextFor → post path (no exported
// caller in the tree, so driven directly) lands on the forge fake with the
// gitlab scope and records the per-kind dedup row.
func TestContextFor_GitLab_GenericPost(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeOps{}
	h := newForgeHarness(t, row, ops)
	ctx := context.Background()

	ctxv, ok, err := h.n.contextFor(ctx, row.ID, KindPlan)
	if err != nil || !ok {
		t.Fatalf("contextFor = (ok=%v, err=%v); want eligible", ok, err)
	}
	if ctxv.family != commentFamilyGitLab || ctxv.ops == nil || ctxv.scope != wantGitLabScope || ctxv.repo != wantGitLabRepo || ctxv.issueNumber != 7 {
		t.Fatalf("contextFor context = %+v; want gitlab family, ops set, scope gitlab:5, repo {group/sub proj}, issue 7", ctxv)
	}
	if err := h.n.post(ctx, ctxv, KindPlan, "generic body"); err != nil {
		t.Fatalf("post: %v", err)
	}
	posts := ops.callsFor("PostIssueComment")
	if len(posts) != 1 || posts[0].body != "generic body" {
		t.Fatalf("PostIssueComment calls = %+v; want one with the generic body", posts)
	}
	assertGitLabTarget(t, posts[0])
	rows := h.au.rowsFor(CategoryIssueCommented)
	if len(rows) != 1 || rows[0]["kind"] != string(KindPlan) || rows[0]["repo"] != "group/sub/proj" {
		t.Errorf("issue_commented rows = %+v; want one plan row for group/sub/proj", rows)
	}
	assertNoGitHub(t, h.gh)

	// The per-kind dedup now suppresses a second contextFor for the same kind.
	if _, ok, err := h.n.contextFor(ctx, row.ID, KindPlan); err != nil || ok {
		t.Errorf("second contextFor(KindPlan) = (ok=%v, err=%v); want deduped skip", ok, err)
	}
}

// editComment on an editor-less forge returns the package sentinel rather
// than panicking or silently posting — the guard NotifyStatusUpdate's
// canEdit gate makes unreachable in practice.
func TestEditComment_ForgeWithoutEditor_ReturnsSentinel(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeOps{}
	h := newForgeHarness(t, row, ops)
	ctxv, ok := h.n.resolveCommentTarget(context.Background(), row)
	if !ok {
		t.Fatal("resolveCommentTarget: want eligible")
	}
	if ctxv.canEdit() {
		t.Fatal("canEdit = true for a forge without IssueCommentEditor")
	}
	if _, err := h.n.editComment(context.Background(), ctxv, 1, "x"); !errors.Is(err, errEditUnsupported) {
		t.Errorf("editComment err = %v; want errEditUnsupported", err)
	}
	if len(ops.calls) != 0 {
		t.Errorf("forge calls = %+v; want none", ops.calls)
	}
}

// ---------------------------------------------------------------------
// (j) Reviewer-role attribution on the forge-routed surfaces (E89.33 / #4669).
// Every review row is json.Marshal of the real planreview payload struct.
// ---------------------------------------------------------------------

// seedRoleRound seeds one plan review round: a standard verdict and a verdict
// from a persona this repository does not declare (`compliance`, ADR-110),
// plus a persona skip and a STANDARD skip that must stay unrendered.
func seedRoleRound(t *testing.T, au *forgeTestAudit, runID uuid.UUID) {
	t.Helper()
	au.seedPayload(t, runID, "plan_review_started", planreview.ReviewStartedPayload{ConfiguredAgents: 4, Authority: planreview.AuthorityAdvisory})
	au.seedPayload(t, runID, "plan_reviewed", planreview.PlanReviewedPayload{
		ReviewerKind: "agent", ReviewerModel: "claude-opus-5-5", Authority: planreview.AuthorityAdvisory, Verdict: planreview.VerdictApprove,
	})
	au.seedPayload(t, runID, "plan_reviewed", planreview.PlanReviewedPayload{
		ReviewerKind: "agent", ReviewerModel: "gpt-6-astra", Authority: planreview.AuthorityAdvisory, Verdict: planreview.VerdictApproveWithConcerns,
		Concerns: []planreview.Concern{{Severity: planreview.SeverityMedium, Category: "compliance", Note: "retention policy unstated"}},
		Persona:  "compliance",
	})
	au.seedPayload(t, runID, "plan_review_skipped", planreview.ReviewSkippedPayload{
		Reason: planreview.ReasonPersonaRemitUnavailable, ConfiguredAgents: 4, Authority: planreview.AuthorityAdvisory, Persona: "architect",
	})
	au.seedPayload(t, runID, "plan_review_skipped", planreview.ReviewSkippedPayload{
		Reason: planreview.ReasonReviewerUnavailable, ConfiguredAgents: 4, Authority: planreview.AuthorityAdvisory,
	})
}

// assertRoleAnchor asserts the posted anchor body names each reviewer's role
// ahead of its model.
func assertRoleAnchor(t *testing.T, body string) {
	t.Helper()
	const want = "**Plan review** — Plan Reviewer (claude-opus-5-5): approve · Compliance Reviewer (gpt-6-astra): approve_with_concerns (1 medium) · Architect Reviewer: skipped (persona_remit_unavailable)\n"
	if !strings.Contains(body, want) || strings.Contains(body, "<details><summary>Compliance Reviewer") || strings.Contains(body, "retention policy unstated") || strings.Contains(body, "reviewer_unavailable") {
		t.Errorf("expected only the public reviewer tokens %q:\n%s", want, body)
	}
}

func TestNotifyStatusUpdateForRun_GitLab_ReviewerRoles(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeEditor{}
	h := newForgeHarness(t, row, ops)
	h.n.runs = &forgeTestRuns{row: row, stages: []*run.Stage{{ID: uuid.New(), RunID: row.ID, Type: run.StageTypePlan, State: run.StageStateRunning}}}
	seedRoleRound(t, h.au, row.ID)

	if err := h.n.NotifyStatusUpdateForRun(context.Background(), row.ID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	posts := ops.callsFor("PostIssueCommentWithID")
	if len(posts) != 1 {
		t.Fatalf("PostIssueCommentWithID calls = %d; want 1 anchor (calls: %+v)", len(posts), ops.calls)
	}
	assertGitLabTarget(t, posts[0])
	assertRoleAnchor(t, posts[0].body)
	assertNoGitHub(t, h.gh)
}

func TestNotifyStatusUpdateForRun_GitHub_ReviewerRoles(t *testing.T) {
	row := githubRun()
	h := newForgeHarness(t, row, nil)
	h.n.runs = &forgeTestRuns{row: row, stages: []*run.Stage{{ID: uuid.New(), RunID: row.ID, Type: run.StageTypePlan, State: run.StageStateRunning}}}
	seedRoleRound(t, h.au, row.ID)

	if err := h.n.NotifyStatusUpdateForRun(context.Background(), row.ID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	h.gh.mu.Lock()
	creates := append([]forgeCall(nil), h.gh.creates...)
	h.gh.mu.Unlock()
	var anchor string
	for _, c := range creates {
		if strings.Contains(c.body, "fishhawk-sticky locus=anchor") {
			anchor = c.body
		}
	}
	if anchor == "" {
		t.Fatalf("no anchor comment created on GitHub; creates: %+v", creates)
	}
	assertRoleAnchor(t, anchor)
}

// seedPersonaReject seeds a security persona's implement reject.
func seedPersonaReject(t *testing.T, au *forgeTestAudit, runID uuid.UUID) {
	t.Helper()
	au.seedPayload(t, runID, "implement_reviewed", planreview.ImplementReviewedPayload{
		ReviewerKind: "agent", ReviewerModel: "claude-opus-5-5", Authority: planreview.AuthorityAdvisory, Verdict: planreview.VerdictReject,
		Concerns: []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "security", Note: "token logged"}},
		Persona:  "security",
	})
}

const wantPersonaRejectPing = "🚫 Security Reviewer (claude-opus-5-5) flagged a blocking concern on the implement (advisory reject)"

func TestNotifyPageClassForRun_GitLab_PersonaRejectPing(t *testing.T) {
	row := gitlabRun()
	ops := &fakeForgeOps{}
	h := newForgeHarness(t, row, ops)
	seedPersonaReject(t, h.au, row.ID)

	if err := h.n.NotifyPageClassForRun(context.Background(), row.ID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	posts := ops.callsFor("PostIssueComment")
	if len(posts) != 1 {
		t.Fatalf("PostIssueComment calls = %d; want 1 ping (calls: %+v)", len(posts), ops.calls)
	}
	assertGitLabTarget(t, posts[0])
	if !strings.Contains(posts[0].body, wantPersonaRejectPing) {
		t.Errorf("ping body = %q; want it to contain %q", posts[0].body, wantPersonaRejectPing)
	}
	assertNoGitHub(t, h.gh)
}

func TestNotifyPageClassForRun_GitHub_PersonaRejectPing(t *testing.T) {
	row := githubRun()
	h := newForgeHarness(t, row, nil)
	seedPersonaReject(t, h.au, row.ID)

	if err := h.n.NotifyPageClassForRun(context.Background(), row.ID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	h.gh.mu.Lock()
	defer h.gh.mu.Unlock()
	if len(h.gh.creates) != 1 {
		t.Fatalf("CreateIssueComment calls = %d; want 1 ping (creates: %+v)", len(h.gh.creates), h.gh.creates)
	}
	if !strings.Contains(h.gh.creates[0].body, wantPersonaRejectPing) {
		t.Errorf("ping body = %q; want it to contain %q", h.gh.creates[0].body, wantPersonaRejectPing)
	}
}

const (
	ghAnchorPath = "/repos/x/y/issues/42/comments"
	glAnchorPath = "/api/v4/projects/5/issues/7/notes"
	ghStatusPath = "/repos/x/y/issues/7/comments"
	ghReviewPath = "/repos/x/y/pulls/7/reviews"
)

// Capture the complete Markdown on the wire, including hidden HTML. The stub
// serves both issue threads but has no PR review endpoint.
func projectionNotifier(t *testing.T, row *run.Run, au *forgeTestAudit, base string) (*Notifier, map[string][]string) {
	t.Helper()
	f := stub.New()
	for _, issue := range []stub.Issue{
		{Forge: stub.ForgeGitHub, Repo: "x/y", Number: 42, State: "open"},
		{Forge: stub.ForgeGitHub, Repo: "x/y", Number: 7, State: "open"},
		{Forge: stub.ForgeGitLab, Repo: "group/sub/proj", ProjectID: 5, Number: 7, State: "open"},
	} {
		if _, err := f.SeedIssue(issue); err != nil {
			t.Fatal(err)
		}
	}
	posts := make(map[string][]string)
	handler := f.Handler()
	client := &http.Client{Transport: stub.Transport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var p struct{ Body, Event string }
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatal(err)
			}
			path := r.URL.Path
			t.Logf("POST %s %s\n%s", path, p.Event, p.Body)
			posts[path] = append(posts[path], p.Body)
			for _, forbidden := range []string{"PRIVATE", "security", "correctness", "m-bad", "reviewer_unavailable", "m-standard-fail"} {
				if strings.Contains(p.Body, forbidden) {
					t.Errorf("%s exposed %q. Check docs/issue-comment-surfaces.md, backend/internal/concern/README.md, "+
						"backend/internal/server/docs/review.md, backend/internal/githubclient/client.go, docs/api/v0.md, "+
						"docs/api/v0.openapi.yaml and site/src/content/docs/operating/reviews.md:\n%s", path, forbidden, p.Body)
				}
			}
			if path == ghReviewPath {
				if p.Event != "COMMENT" {
					t.Errorf("review event = %q", p.Event)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{"id":%d}`, len(posts[path]))
				return
			}
		} else if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		handler.ServeHTTP(w, r)
	}))}
	gl := forgegitlab.New(stub.GitLabBaseURL, forgegitlab.NewStaticCredentialProvider(stub.InstallationToken), forgegitlab.WithHTTPClient(client))
	return New(Deps{
		GitHub: &githubclient.Client{BaseURL: stub.GitHubBaseURL, Tokens: stub.StaticTokens{Value: stub.InstallationToken}, HTTP: client},
		ForgeIssueOps: func(id string) forge.IssueOperations {
			if id != "gitlab" {
				t.Errorf("unexpected forge %s", id)
			}
			return gl
		},
		Runs: &forgeTestRuns{row: row, stages: []*run.Stage{
			{ID: uuid.New(), RunID: row.ID, Type: run.StageTypePlan, State: run.StageStateRunning},
			{ID: uuid.New(), RunID: row.ID, Type: run.StageTypeImplement, State: run.StageStateRunning},
		}},
		Audit: au, ExternalURL: base,
	}), posts
}

func seedPublicReviewRound(t *testing.T, au *forgeTestAudit, id uuid.UUID) {
	t.Helper()
	// Mark every non-public string, including ingest metadata. Check each
	// marker survived marshaling, before testing its absence on the wire.
	var markers []string
	mark := func(field string) string {
		m := "PRIVATE_" + field
		markers = append(markers, m)
		return m
	}
	findings := func(prefix string) []planreview.Concern {
		return []planreview.Concern{
			{Severity: "low", Category: "security", Note: mark(prefix + "security_note")},
			{Severity: "high", Category: mark(prefix + "category"), Note: mark(prefix + "note"), NewEvidence: mark(prefix + "evidence"),
				SuggestedPatch: mark(prefix + "patch"), SettledRef: mark(prefix + "ref"), Provenance: mark(prefix + "provenance"),
				Convention: mark(prefix + "convention"), QuotedPassage: mark(prefix + "passage"), DocumentRef: mark(prefix + "document"),
				SeverityClampedFrom: planreview.ConcernSeverity(mark(prefix + "clamp")), QuoteVerifiedContentHash: mark(prefix + "hash"),
				PersonaSeverityCap: planreview.ConcernSeverity(mark(prefix + "cap")), ReviewerRole: mark(prefix + "role")},
			{Severity: planreview.ConcernSeverity(mark(prefix + "severity")), Category: "correctness"},
			{Severity: "medium", Category: "correctness"},
		}
	}
	au.seedPayload(t, id, "plan_review_started", planreview.ReviewStartedPayload{})
	au.seedPayload(t, id, "plan_reviewed", planreview.PlanReviewedPayload{
		ReviewerModel: "m-plan", ReviewerKind: mark("plan_kind"), Authority: planreview.AuthorityMode(mark("plan_authority")),
		Verdict: "approve_with_concerns", Concerns: findings("plan_"), FreeForm: mark("plan_free_form"),
		ReviewerBinary: mark("plan_binary"), ReviewerVersion: mark("plan_version"), VerdictClampedFrom: planreview.Verdict(mark("plan_verdict_from")),
	})
	au.seedPayload(t, id, "plan_reviewed", planreview.PlanReviewedPayload{
		Persona: "compliance", ReviewerModel: "m-other", Verdict: "approve", FreeForm: mark("compliance_free_form"),
	})
	au.seedPayload(t, id, "implement_review_started", planreview.ReviewStartedPayload{})
	au.seedPayload(t, id, "implement_reviewed", planreview.ImplementReviewedPayload{
		ReviewerModel: "m-first", Verdict: "approve", FreeForm: mark("first_free_form"),
	})
	for _, stage := range []string{"plan", "implement"} {
		au.seedPayload(t, id, stage+"_reviewed", json.RawMessage(`{"persona":"security","reviewer_model":"m-bad","verdict":"approve","concerns":"PRIVATE_TYPE"}`))
		for i, field := range []string{"", `"verdict":null,`, `"verdict":"",`} {
			au.seedPayload(t, id, stage+"_reviewed", json.RawMessage(fmt.Sprintf(`{%s"persona":"security","reviewer_model":"m%d","concerns":[{"severity":"high"},{}]}`, field, i)))
		}
	}
	au.seedPayload(t, id, "implement_reviewed", planreview.ImplementReviewedPayload{
		Persona: "security", ReviewerModel: "m-next", ReviewerKind: mark("kind"), Authority: planreview.AuthorityMode(mark("authority")),
		Verdict: planreview.Verdict(mark("verdict")), Concerns: findings("impl_"), FreeForm: mark("free_form"),
		ReviewerBinary: mark("binary"), ReviewerVersion: mark("version"), VerdictClampedFrom: planreview.Verdict(mark("verdict_from")),
		VerdictRaisedFrom: planreview.Verdict(mark("raised")), Origin: mark("origin"), HeadSHA: mark("head"),
		ConcernResolutions: []planreview.ConcernResolution{
			{ID: "1a2b3c4d-1111-2222-3333-444444444444", Resolution: "confirmed", Note: mark("resolution_note")},
			{ID: "aaaaaaaa-1111-2222-3333-444444444444", Resolution: mark("outcome")},
			{ID: mark("id"), Resolution: "reopened"},
		},
	})
	au.seedPayload(t, id, "implement_review_skipped", planreview.ReviewSkippedPayload{Persona: "architect", Reason: planreview.ReasonPersonaRemitUnavailable})
	au.seedPayload(t, id, "implement_review_failed", planreview.ReviewFailedPayload{Persona: "compliance", ReviewerModel: "m-fail", Reason: mark("failure")})
	au.seedPayload(t, id, "implement_review_failed", planreview.ReviewFailedPayload{Persona: "ops", Timeout: true, Reason: mark("timeout")})
	au.seedPayload(t, id, "implement_review_skipped", planreview.ReviewSkippedPayload{Reason: planreview.ReasonReviewerUnavailable})
	au.seedPayload(t, id, "implement_review_failed", planreview.ReviewFailedPayload{ReviewerModel: "m-standard-fail", Reason: mark("standard_failure")})
	for category, severity := range map[string]string{"concern_waived": "high", "concern_deferred": "medium", "concern_resolved_with_evidence": "low"} {
		fields := map[string]any{"severity": severity}
		for _, key := range []string{"prior_state", "stage_kind", "category", "judgement", "tradeoff_cost"} {
			fields[key] = mark(category + "_" + key)
		}
		switch category {
		case "concern_waived":
			fields["concern_id"] = mark("waiver_id")
			fields["reason"], fields["delegated"], fields["provenance"] = mark("waiver"), mark("delegated"), mark("waiver_source")
		case "concern_deferred":
			fields["concern_id"] = mark("deferred_id")
			fields["issue_number"] = 42
			for _, key := range []string{"reason", "issue_url", "issue_title", "issue_type", "issue_provider"} {
				fields[key] = mark(key)
			}
		case "concern_resolved_with_evidence":
			fields["evidence"], fields["provenance"] = mark("operator_evidence"), mark("resolved_source")
			fields["concern_id"] = "1a2b3c4d-1111-2222-3333-444444444444"
		}
		au.seedPayload(t, id, category, fields)
	}
	var source strings.Builder
	for _, e := range au.seeded {
		source.Write(e.Payload)
	}
	for _, m := range markers {
		if !strings.Contains(source.String(), m+`"`) {
			t.Fatalf("missing source marker %s", m)
		}
	}
}

func TestNotifyStatusUpdateForRun_PublicReviewProjection(t *testing.T) {
	id := uuid.New()
	for _, family := range []string{"github", "gitlab"} {
		for _, base := range []string{"", "https://app.example"} {
			for _, reject := range []string{"", "plan", "implement"} {
				t.Run(fmt.Sprintf("%s/linked=%t/reject=%s", family, base != "", reject), func(t *testing.T) {
					checkPublicReviewProjection(t, id, family, base, reject)
				})
			}
		}
	}
}

func checkPublicReviewProjection(t *testing.T, id uuid.UUID, family, base, reject string) {
	t.Helper()
	row, path := gitlabRun(), glAnchorPath
	if family == "github" {
		row, path = githubRun(), ghAnchorPath
		row.PullRequestURL = strPtr("https://github.com/x/y/pull/7")
	}
	row.ID = id
	au := &forgeTestAudit{}
	n, posts := projectionNotifier(t, row, au, base)
	ctx := context.Background()
	link := base + "/runs/" + id.String()
	wantPosts := map[string]int{path: 1}
	if family == "github" {
		wantPosts[ghStatusPath] = 1
	}
	if reject == "" {
		seedPublicReviewRound(t, au, id)
		if family == "github" {
			wantPosts[ghReviewPath] = 2
		}
	} else {
		wantPosts[path]++
		au.seedPayload(t, id, reject+"_review_started", planreview.ReviewStartedPayload{})
		au.seedPayload(t, id, reject+"_reviewed", json.RawMessage(`{"persona":"security","reviewer_model":"m-alert","verdict":"reject","concerns":"PRIVATE_BAD_CONCERNS","free_form":"PRIVATE_ALERT"}`))
		want := "🚫 Security Reviewer (m-alert) flagged a blocking concern on the " + reject + " (advisory reject) — awaiting operator arbitration."
		if base != "" {
			want += " [View the run →](" + link + ")"
		}
		for range 2 {
			if err := n.NotifyPageClassForRun(ctx, id); err != nil {
				t.Fatal(err)
			}
			if len(posts[path]) != 1 || posts[path][0] != want {
				t.Errorf("want one exact ping %q, got %q", want, posts[path])
			}
			assertSingleRejectPing(t, au)
		}
		if reject == "plan" {
			au.seed(id, "approval_submitted", map[string]any{"decision": "approve", "approver_github_login": "alice"})
		}
	}
	before := make([]string, len(au.seeded))
	for i, e := range au.seeded {
		before[i] = string(e.Payload)
	}
	// Exactly one rebuild per fresh stub. No edit route is needed.
	if err := n.NotifyStatusUpdateForRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	for i, e := range au.seeded {
		if string(e.Payload) != before[i] {
			t.Errorf("mutated source %d", i)
		}
	}
	gotPosts := make(map[string]int)
	for route, bodies := range posts {
		gotPosts[route] = len(bodies)
	}
	if !maps.Equal(gotPosts, wantPosts) {
		t.Fatalf("POST counts %v, want %v", gotPosts, wantPosts)
	}
	if rows := au.rowsFor(CategoryPRReviewPosted); len(rows) != wantPosts[ghReviewPath] {
		t.Errorf("review audit = %v, want one row per review", rows)
	}
	anchor := posts[path][wantPosts[path]-1]
	if !strings.Contains(anchor, "fishhawk-sticky locus=anchor") {
		t.Errorf("missing anchor: %s", anchor)
	}
	if family == "github" && !strings.Contains(posts[ghStatusPath][0], "fishhawk-sticky locus=pr-status") {
		t.Error("missing sticky PR status")
	}
	for _, body := range append([]string{anchor}, posts[ghStatusPath]...) {
		if strings.Contains(body, "/runs/") != (base != "") || base != "" && !strings.Contains(body, link) {
			t.Errorf("bad run link: %s", body)
		}
		if reject != "" && (strings.Contains(body, "review**") || strings.Contains(body, "Security Reviewer") || strings.Contains(body, "m-alert")) {
			t.Errorf("partial attribution or review heading: %s", body)
		}
		for line := range strings.SplitSeq(body, "\n") {
			if strings.Contains(line, "<summary>") && strings.Contains(line, "Reviewer") {
				t.Errorf("unexpected reviewer details: %s", body)
			}
		}
	}
	if reject != "" {
		assertSingleRejectPing(t, au)
		if reject == "plan" && strings.Count(anchor, "approved the plan (over 1 advisory reject)") != 1 {
			t.Errorf("missing approval over malformed reject: %s", anchor)
		}
		return
	}
	assertPublicReviewPosts(t, anchor, posts, base, link)
}

func assertSingleRejectPing(t *testing.T, au *forgeTestAudit) {
	t.Helper()
	if rows := au.rowsFor(CategoryAnchorPingPosted); len(rows) != 1 || rows[0]["source_sequence"] != float64(2) {
		t.Errorf("ping audit = %+v, want one for source 2", rows)
	}
}

func assertPublicReviewPosts(t *testing.T, anchor string, posts map[string][]string, base, link string) {
	t.Helper()
	const counts = " (1 high · 1 medium · 1 low · 1 unknown)"
	const absent = " · Security Reviewer (m0): unknown (1 high · 1 unknown) · Security Reviewer (m1): unknown (1 high · 1 unknown) · Security Reviewer (m2): unknown (1 high · 1 unknown)"
	const planLine = "**Plan review** — Plan Reviewer (m-plan): approve_with_concerns" + counts + " · Compliance Reviewer (m-other): approve" + absent
	const implLine = "**Implement review** — PR Reviewer (m-first): approve" + absent + " · Security Reviewer (m-next): unknown" + counts +
		" · Architect Reviewer: skipped (persona_remit_unavailable) · Compliance Reviewer (m-fail): failed · Ops Reviewer: failed (timeout)"
	for _, want := range []string{planLine + "\n", implLine + "\n", "- Concern waived (high) · ", "- Concern deferred to #42 (medium) · ", "- Concern 1a2b3c4d resolved with operator evidence (low) · "} {
		if strings.Count(anchor, want) != 1 {
			t.Errorf("anchor missing unique %q", want)
		}
	}
	for _, status := range posts[ghStatusPath] {
		if strings.Count(status, implLine+"\n") != 1 || strings.Contains(status, "**Plan review**") {
			t.Errorf("unexpected PR summary: %s", status)
		}
	}
	suffix := "._"
	if base != "" {
		suffix = " · [view run →](" + link + ")._"
	}
	want := []string{
		"### 🤖 PR Reviewer — agent implement review\n\n**Verdict:** `approve`\n\n_Advisory review by `m-first`" + suffix,
		"### 🤖 Security Reviewer — agent implement review\n\n**Verdict:** `unknown`" + counts +
			"\n\n**Prior concerns**\n\n- `1a2b3c4d` → **confirmed**\n- `aaaaaaaa` → **unknown**\n- `concern` → **reopened**\n\n_Advisory review by `m-next`" + suffix,
	}
	for i, body := range posts[ghReviewPath] {
		if body != want[i] {
			t.Errorf("advisory %d = %q, want %q", i, body, want[i])
		}
	}
}
