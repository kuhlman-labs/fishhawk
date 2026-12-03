package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// ADR-156 operator merge window REST verbs (#5753, slice 4) over the mcq
// fixture: the REAL mergequeue.PostgresStore, run and audit repositories on
// one pgtest pool, and the multi-PR fake GitHub.

// mwPR is the run-less pull request the window tests name.
const mwPR = 700

// mwFixture is the mcq fixture with the window PR open on main and the
// installation seam answering the fixture's installation.
func mwFixture(t *testing.T) *mcqFixture {
	t.Helper()
	f := newMCQFixture(t)
	f.gh.set(func() { f.gh.prs[mwPR] = &mcqPR{head: "w0", branch: "hotfix", state: "open"} })
	prev := mergeWindowRepoInstallation
	mergeWindowRepoInstallation = func(context.Context, *Server, forge.RepoRef) (forge.CredentialScope, error) {
		return forge.FromGitHubInstallationID(99), nil
	}
	t.Cleanup(func() { mergeWindowRepoInstallation = prev })
	return f
}

// mwOperator is a write:runs bearer (untenanted).
func mwOperator() Identity {
	return Identity{Subject: "github:ops", TokenID: "tok-ops", Scopes: []string{"write:runs"}}
}

func mwPost(t *testing.T, s *Server, path string, body string, id Identity, pathValues map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.SetPathValue("owner", "x")
	req.SetPathValue("name", "y")
	for k, v := range pathValues {
		req.SetPathValue(k, v)
	}
	w := httptest.NewRecorder()
	if _, ok := pathValues["window_id"]; ok {
		s.handleReleaseMergeWindow(w, withIdentity(req, id))
	} else {
		s.handleOpenMergeWindow(w, withIdentity(req, id))
	}
	return w
}

func mwOpen(t *testing.T, s *Server, body string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	return mwPost(t, s, "/v0/repos/x/y/merge-windows", body, id, nil)
}

func mwRelease(t *testing.T, s *Server, windowID, body string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	return mwPost(t, s, "/v0/repos/x/y/merge-windows/"+windowID+"/release", body, id, map[string]string{"window_id": windowID})
}

func mwOpenBody(pr int, extra string) string {
	return `{"base_ref":"main","pr_number":` + itoa64(int64(pr)) + extra + `}`
}

func decodeMWOpen(t *testing.T, w *httptest.ResponseRecorder) mergeWindowOpenResponse {
	t.Helper()
	if w.Code != http.StatusCreated {
		t.Fatalf("open = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var resp mergeWindowOpenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode open: %v\n%s", err, w.Body.String())
	}
	return resp
}

// windowRows counts merge_windows rows.
func (f *mcqFixture) windowRows() int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM merge_windows`).Scan(&n); err != nil {
		f.t.Fatalf("count merge_windows: %v", err)
	}
	return n
}

// requireNoWindowWritten asserts a refusal wrote no window and no audit row.
func (f *mcqFixture) requireNoWindowWritten(label string) {
	f.t.Helper()
	if n := f.windowRows(); n != 0 {
		f.t.Fatalf("%s: %d merge_windows rows, want 0 (a refusal must write nothing)", label, n)
	}
	if n := f.globalRows(CategoryMergeWindowOpened); n != 0 {
		f.t.Fatalf("%s: %d merge_window_opened rows, want 0", label, n)
	}
}

// TestMergeWindowHandlers_AuthRungs: every authorization rung refuses before
// any write, on both verbs, and an operator-agent write:runs token is
// admitted. The C5 cookie rung: a session below member (no resolved account)
// is refused account_unresolved on open AND release.
func TestMergeWindowHandlers_AuthRungs(t *testing.T) {
	f := mwFixture(t)
	someID := uuid.NewString()
	cases := []struct {
		name   string
		id     Identity
		status int
		code   string
	}{
		{"anonymous", Identity{}, http.StatusUnauthorized, "authentication_required"},
		{"run-bound", Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok-run", Scopes: []string{"write:runs"}},
			http.StatusForbidden, "run_token_forbidden"},
		{"no write:runs", Identity{Subject: "github:ops", TokenID: "tok-ro", Scopes: []string{"read:audit", "write:approvals"}},
			http.StatusForbidden, "insufficient_scope"},
		{"cookie below member", Identity{Subject: "github:alice", UserID: "00000000-0000-0000-0000-0000000000a1",
			SessionID: "00000000-0000-0000-0000-0000000000a2"}, http.StatusForbidden, "account_unresolved"},
	}
	for _, c := range cases {
		requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), c.id), c.status, c.code)
		requireErrorCode(t, mwRelease(t, f.srv, someID, `{}`, c.id), c.status, c.code)
		f.requireNoWindowWritten(c.name)
	}

	// An operator-agent token holding write:runs is admitted.
	agent := Identity{Subject: "operator-agent/ops", TokenID: "tok-agent", Scopes: []string{"write:runs"}}
	resp := decodeMWOpen(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), agent))
	if resp.OpenedBy != agent.Subject {
		t.Fatalf("opened_by = %q, want %q", resp.OpenedBy, agent.Subject)
	}

	// Neither route is on the watch-seat allow-list.
	for _, p := range []string{"/v0/repos/x/y/merge-windows", "/v0/repos/x/y/merge-windows/" + someID + "/release"} {
		if _, ok := watchseat.MatchRoute(http.MethodPost, p); ok {
			t.Fatalf("watchseat.MatchRoute(POST %s) = true; a watch seat must be refused watch_route_forbidden", p)
		}
	}
}

// TestMergeWindowHandlers_RepoForbidden: a repository the caller cannot see
// is refused before any write.
func TestMergeWindowHandlers_RepoForbidden(t *testing.T) {
	f := mwFixture(t)
	f.srv.cfg.RepoVisibility = newFakeRepoVisibility(map[string]bool{})
	f.srv.cfg.AccountRoles = fakeAccountRoles{role: account.RoleMember}
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), memberIdentity()), http.StatusForbidden, "repo_forbidden")
	requireErrorCode(t, mwRelease(t, f.srv, uuid.NewString(), ``, memberIdentity()), http.StatusForbidden, "repo_forbidden")
	f.requireNoWindowWritten("repo_forbidden")
}

// TestMergeWindowHandlers_Validation: one 400 per invalid field, including
// the C10 reason bound (multi-line, control character, oversize), each
// writing nothing.
func TestMergeWindowHandlers_Validation(t *testing.T) {
	f := mwFixture(t)
	// Fix-up G4(i), open-validation-refused: a missing or negative pr_number
	// is refused by the pr_number rung itself (details.field), before any
	// forge read or write. Run first, as subtests, so each case's RED is
	// observed on its own. Counterfactual: remove the pr_number <= 0 check and
	// both reach the forge read (503 merge_window_forge_unavailable): RED.
	for name, body := range map[string]string{
		"missing pr_number":  `{"base_ref":"main"}`,
		"pr_number negative": `{"base_ref":"main","pr_number":-1}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := mwOpen(t, f.srv, body, mwOperator())
			requireErrorCode(t, w, http.StatusBadRequest, "validation_failed")
			var env struct {
				Error struct {
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Error.Details["field"] != "pr_number" {
				t.Fatalf("details = %v (%v), want field pr_number:\n%s", env.Error.Details, err, w.Body.String())
			}
		})
		f.requireNoWindowWritten(name)
	}
	for name, body := range map[string]string{
		"missing base_ref":  `{"pr_number":700}`,
		"base_ref spaces":   `{"base_ref":"ma in","pr_number":700}`,
		"pr_number zero":    `{"base_ref":"main","pr_number":0}`,
		"wait bound low":    mwOpenBody(mwPR, `,"wait_bound_seconds":59`),
		"wait bound high":   mwOpenBody(mwPR, `,"wait_bound_seconds":86401`),
		"open bound low":    mwOpenBody(mwPR, `,"open_bound_seconds":0`),
		"open bound high":   mwOpenBody(mwPR, `,"open_bound_seconds":90000`),
		"reason two lines":  mwOpenBody(mwPR, `,"reason":"hotfix\nsecond line"`),
		"reason control":    mwOpenBody(mwPR, `,"reason":"hotfix\u0007"`),
		"reason oversize":   mwOpenBody(mwPR, `,"reason":"`+strings.Repeat("r", mergeWindowMaxReasonBytes+1)+`"`),
		"unknown field":     mwOpenBody(mwPR, `,"account_id":"x"`),
		"not json":          `nope`,
		"trailing document": mwOpenBody(mwPR, "") + `{}`,
	} {
		requireErrorCode(t, mwOpen(t, f.srv, body, mwOperator()), http.StatusBadRequest, "validation_failed")
		f.requireNoWindowWritten(name)
	}
	requireErrorCode(t, mwRelease(t, f.srv, "not-a-uuid", `{}`, mwOperator()), http.StatusBadRequest, "validation_failed")
	requireErrorCode(t, mwRelease(t, f.srv, uuid.NewString(), `{"reason":"a\rb"}`, mwOperator()), http.StatusBadRequest, "validation_failed")

	// A reason of exactly 256 bytes on one line is admitted and stored as data.
	reason := strings.Repeat("r", mergeWindowMaxReasonBytes)
	decodeMWOpen(t, mwOpen(t, f.srv, mwOpenBody(mwPR, `,"reason":"`+reason+`"`), mwOperator()))
	rows := f.globalPayloads(CategoryMergeWindowOpened)
	if len(rows) != 1 || rows[0]["operator_reason"] != reason {
		t.Fatalf("merge_window_opened rows = %v, want one carrying operator_reason", rows)
	}
}

// globalPayloads decodes the run-less rows of category.
func (f *mcqFixture) globalPayloads(category string) []map[string]any {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT payload FROM audit_entries WHERE category = $1 AND run_id IS NULL ORDER BY sequence`, category)
	if err != nil {
		f.t.Fatalf("read %s: %v", category, err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			f.t.Fatalf("scan: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			f.t.Fatalf("decode: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// TestMergeWindowHandlers_Unconfigured: a server whose queue store keeps no
// windows answers 503 merge_queue_unconfigured after the auth rungs.
func TestMergeWindowHandlers_Unconfigured(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	requireErrorCode(t, mwOpen(t, s, mwOpenBody(mwPR, ""), mwOperator()), http.StatusServiceUnavailable, "merge_queue_unconfigured")
	requireErrorCode(t, mwRelease(t, s, uuid.NewString(), ``, mwOperator()), http.StatusServiceUnavailable, "merge_queue_unconfigured")
}

// TestMergeWindowHandlers_ForgeRefusals: the named PR is read before any
// write. Merged / closed, a different base, and an unreadable forge each
// refuse with their own code; the forge detail is sanitised.
func TestMergeWindowHandlers_ForgeRefusals(t *testing.T) {
	f := mwFixture(t)
	f.gh.set(func() {
		f.gh.prs[701] = &mcqPR{head: "c0", branch: "c", state: "closed"}
		f.gh.prs[702] = &mcqPR{head: "m0", branch: "m", state: "closed", merged: true}
		f.gh.prs[703] = &mcqPR{head: "r0", branch: "r", state: "open", base: "release"}
	})
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(701, ""), mwOperator()), http.StatusConflict, "merge_window_pr_not_open")
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(702, ""), mwOperator()), http.StatusConflict, "merge_window_pr_not_open")
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(703, ""), mwOperator()), http.StatusConflict, "merge_window_pr_base_mismatch")
	// An unknown PR: the forge read fails (404) -> 503 forge unavailable.
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(799, ""), mwOperator()), http.StatusServiceUnavailable, "merge_window_forge_unavailable")
	f.requireNoWindowWritten("forge refusals")

	// The installation read fails with credential text: the detail is
	// sanitised before it reaches the response and the 5xx operator log
	// record (writeError strips the detail from a 5xx body, so the log record,
	// which carries the full details, is where the sanitiser is observable).
	// The tokens are built at runtime (fix-up G2); the bare token and PAT are
	// redacted only by their prefix, so deleting forgeDetailToken's redaction
	// logs their bodies: RED.
	tok, tokBody, pat, patBody, bearer := forgeDetailFixtureTokens()
	mergeWindowRepoInstallation = func(context.Context, *Server, forge.RepoRef) (forge.CredentialScope, error) {
		return forge.CredentialScope{}, errors.New("401 Authorization: " + bearer + " token " + tok + " pat " + pat + "\nsecond line")
	}
	logs := &syncBuffer{}
	f.srv.cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	w := mwOpen(t, f.srv, mwOpenBody(mwPR, ""), mwOperator())
	requireErrorCode(t, w, http.StatusServiceUnavailable, "merge_window_forge_unavailable")
	if body := w.Body.String(); strings.Contains(body, tokBody) || strings.Contains(body, patBody) || strings.Contains(body, "second line") {
		t.Fatalf("forge detail not sanitised: %s", body)
	}
	if out := logs.String(); !strings.Contains(out, "forge_read_failed: 401") ||
		strings.Contains(out, tokBody) || strings.Contains(out, patBody) || strings.Contains(out, "second line") {
		t.Fatalf("logged forge detail = %q, want the sanitised detail with no token body and no second line", out)
	}
	f.requireNoWindowWritten("installation failure")

	// A GitLab-only deployment (no GitHub client) is unsupported.
	f.srv.cfg.GitHub = nil
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), mwOperator()), http.StatusServiceUnavailable, "merge_window_forge_unsupported")
	f.requireNoWindowWritten("forge unsupported")
}

// TestMergeWindowHandlers_StoreRefusalsAndRelease: a second open on the base
// is 409 merge_window_exists; a PR that belongs to a run is 409
// merge_window_pr_has_run; release answers 200 released=true then false; an
// unknown id is 404, and a window of another account is 404 too.
func TestMergeWindowHandlers_StoreRefusalsAndRelease(t *testing.T) {
	f := mwFixture(t)
	r := f.seed("hasrun", "h0", []byte(mcvUndelegatedSpecYAML))
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(r.pr, ""), mwOperator()), http.StatusConflict, "merge_window_pr_has_run")
	f.requireNoWindowWritten("pr has run")

	open := decodeMWOpen(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), mwOperator()))
	if open.State != mergeWindowStateInEffect && open.State != mergeWindowStateWaiting {
		t.Fatalf("open state = %q", open.State)
	}
	requireErrorCode(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), mwOperator()), http.StatusConflict, "merge_window_exists")
	if n := f.windowRows(); n != 1 {
		t.Fatalf("%d windows after the refused second open, want 1", n)
	}

	// Another account's caller cannot see the window: 404.
	other := Identity{Subject: "github:other", UserID: "00000000-0000-0000-0000-0000000000c1",
		AccountID: "00000000-0000-0000-0000-0000000000c2"}
	requireErrorCode(t, mwRelease(t, f.srv, open.WindowID, `{}`, other), http.StatusNotFound, "merge_window_not_found")
	requireErrorCode(t, mwRelease(t, f.srv, uuid.NewString(), `{}`, mwOperator()), http.StatusNotFound, "merge_window_not_found")

	// Any write:runs operator may release, not only the opener (W10).
	releaser := Identity{Subject: "github:watch-officer", TokenID: "tok-2", Scopes: []string{"write:runs"}}
	for i, want := range []bool{true, false} {
		w := mwRelease(t, f.srv, open.WindowID, `{"reason":"line clear"}`, releaser)
		if w.Code != http.StatusOK {
			t.Fatalf("release #%d = %d:\n%s", i+1, w.Code, w.Body.String())
		}
		var resp mergeWindowReleaseResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode release: %v", err)
		}
		if resp.Released != want || resp.Window.State != mergeWindowStateClosed || resp.Window.CloseReason != mergequeue.WindowCloseReleased ||
			resp.Window.ClosedBy != releaser.Subject {
			t.Fatalf("release #%d = %+v, want released=%v closed released by %s", i+1, resp, want, releaser.Subject)
		}
	}
	if rows := f.globalPayloads(CategoryMergeWindowClosed); len(rows) != 1 || rows[0]["reason"] != mergequeue.WindowCloseReleased {
		t.Fatalf("merge_window_closed rows = %v, want exactly one released row", rows)
	}
}

// TestMergeWindowOpen_BoundsFromConfig (X4): the configured bounds apply
// without a body bound, the built-in defaults apply under a zero Config, and
// a body override wins over both.
func TestMergeWindowOpen_BoundsFromConfig(t *testing.T) {
	f := mwFixture(t)
	release := func(id string) {
		t.Helper()
		if w := mwRelease(t, f.srv, id, ``, mwOperator()); w.Code != http.StatusOK {
			t.Fatalf("release = %d:\n%s", w.Code, w.Body.String())
		}
	}
	f.srv.cfg.MergeWindowWaitBound, f.srv.cfg.MergeWindowOpenBound = 45*time.Minute, 20*time.Minute
	got := decodeMWOpen(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), mwOperator()))
	if got.WaitBoundSeconds != 2700 || got.OpenBoundSeconds != 1200 {
		t.Fatalf("configured bounds = %d/%d, want 2700/1200", got.WaitBoundSeconds, got.OpenBoundSeconds)
	}
	release(got.WindowID)

	got = decodeMWOpen(t, mwOpen(t, f.srv, mwOpenBody(mwPR, `,"wait_bound_seconds":120,"open_bound_seconds":120`), mwOperator()))
	if got.WaitBoundSeconds != 120 || got.OpenBoundSeconds != 120 {
		t.Fatalf("override bounds = %d/%d, want 120/120", got.WaitBoundSeconds, got.OpenBoundSeconds)
	}
	release(got.WindowID)

	f.srv.cfg.MergeWindowWaitBound, f.srv.cfg.MergeWindowOpenBound = 0, 0
	got = decodeMWOpen(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), mwOperator()))
	if got.WaitBoundSeconds != 1800 || got.OpenBoundSeconds != 900 {
		t.Fatalf("default bounds = %d/%d, want 1800/900", got.WaitBoundSeconds, got.OpenBoundSeconds)
	}
}

// mwQueueWindow reads the queue's merge_window block for main.
func mwQueueWindow(t *testing.T, f *mcqFixture) *mergeWindowView {
	t.Helper()
	resp := decodeMergeQueue(t, getMergeQueue(t, f.srv, "", mqrOperator("")))
	for _, b := range resp.Bases {
		if b.BaseRef == mcqBase {
			return b.MergeWindow
		}
	}
	return nil
}

// TestMergeWindow_OpenTakeEffectCloseE2E (W5, C11): REST open -> store ->
// postgres -> pump/tick -> queue read. A window opened while head A verifies
// waits (running_pass); A passes and lands; the tick takes effect and held B
// is not admitted; the named PR merges, the tick closes pr_merged with the
// merge commit, and the pump re-admits B onto the new tip. The landed head
// got no not_executed verdict or re-verify trigger and B got no invalidation.
func TestMergeWindow_OpenTakeEffectCloseE2E(t *testing.T) {
	f := mwFixture(t)
	a, b := f.wave()
	aTriggers := len(f.triggers(a))

	var prMerged bool
	prev := mergeWindowReadPR
	mergeWindowReadPR = func(_ context.Context, _ *Server, w mergequeue.MergeWindow) (*forge.PullRequest, error) {
		if prMerged {
			return &forge.PullRequest{State: "closed", Merged: true, MergeCommitSHA: "wsha", BaseRef: mcqBase}, nil
		}
		return &forge.PullRequest{State: "open", BaseRef: mcqBase}, nil
	}
	t.Cleanup(func() { mergeWindowReadPR = prev })

	open := decodeMWOpen(t, mwOpen(t, f.srv, mwOpenBody(mwPR, ""), mwOperator()))
	if open.State != mergeWindowStateWaiting || len(open.Blockers) == 0 || open.Blockers[0] != "running_pass" {
		t.Fatalf("open = state %q blockers %v, want waiting on running_pass", open.State, open.Blockers)
	}
	if v := mwQueueWindow(t, f); v == nil || v.State != mergeWindowStateWaiting || v.WindowID != open.WindowID {
		t.Fatalf("queue read window = %+v, want waiting %s", v, open.WindowID)
	}

	// A passes and lands.
	f.verdict(a, mergeCandidateResultPassed)
	f.closePR(a, true)
	f.srv.bgMergeQueuePump.Wait()
	f.srv.tickMergeWindows(context.Background())
	if n := f.globalRows(CategoryMergeWindowInEffect); n != 1 {
		t.Fatalf("%d merge_window_in_effect rows, want 1", n)
	}
	if v := mwQueueWindow(t, f); v == nil || v.State != mergeWindowStateInEffect || v.EffectiveAt == nil {
		t.Fatalf("queue read window = %+v, want in_effect", v)
	}
	f.pumpBase(b)
	f.requireState(b, mergequeue.StateHeld, "")

	// The named PR merges: the tick closes the window pr_merged.
	prMerged = true
	f.srv.tickMergeWindows(context.Background())
	f.srv.bgMergeQueuePump.Wait()
	closed := f.globalPayloads(CategoryMergeWindowClosed)
	if len(closed) != 1 || closed[0]["reason"] != mergequeue.WindowClosePRMerged || closed[0]["merge_commit_sha"] != "wsha" {
		t.Fatalf("merge_window_closed rows = %v, want one pr_merged with merge_commit_sha wsha", closed)
	}
	if v := mwQueueWindow(t, f); v != nil {
		t.Fatalf("queue read window after close = %+v, want omitted", v)
	}
	f.pumpBase(b)
	if e := f.entry(b); e.State != mergequeue.StateLive {
		t.Fatalf("B entry = %s, want live (re-admitted after close)", e.State)
	}

	// C11: the landed head A got no not_executed verdict and no re-verify
	// trigger; B got no invalidation.
	for _, v := range f.verdicts(a) {
		if v.Result == mergeCandidateResultNotExecuted {
			t.Fatalf("landed head A got a not_executed verdict: %+v", v)
		}
	}
	if n := len(f.triggers(a)); n != aTriggers {
		t.Fatalf("landed head A has %d triggers, want %d (no re-verify)", n, aTriggers)
	}
	var invalidated int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM merge_queue_candidates WHERE run_id = $1 AND state = 'invalidated'`, b.id).Scan(&invalidated); err != nil {
		t.Fatalf("count B invalidations: %v", err)
	}
	if rows := f.rows(b, "merge_queue_candidate_invalidated"); invalidated != 0 || len(rows) != 0 {
		t.Fatalf("re-admitted B got %d invalidated candidates and %d invalidation rows, want 0", invalidated, len(rows))
	}
}

// TestMergeWindowAudit_WithheldFromRunBound (X8d): the four merge_window_*
// rows are withheld from run-bound and watch-seat subjects and visible to an
// operator.
func TestMergeWindowAudit_WithheldFromRunBound(t *testing.T) {
	cats := []string{CategoryMergeWindowOpened, CategoryMergeWindowInEffect, CategoryMergeWindowWaitOverdue, CategoryMergeWindowClosed}
	in := make([]*audit.Entry, 0, len(cats)+1)
	for _, c := range cats {
		in = append(in, &audit.Entry{Category: c})
	}
	in = append(in, &audit.Entry{Category: "run_started"})
	for _, subject := range []string{"mcp:run:" + uuid.NewString(), watchseat.SubjectPrefix + "x/y"} {
		out := withholdScopeOverlapFromRunBound(in, subject)
		if len(out) != 1 || out[0].Category != "run_started" {
			names := make([]string, 0, len(out))
			for _, e := range out {
				names = append(names, e.Category)
			}
			t.Fatalf("%s reads %v, want only run_started (merge_window_* withheld)", subject, names)
		}
	}
	if out := withholdScopeOverlapFromRunBound(in, "github:ops"); len(out) != len(in) {
		t.Fatalf("operator reads %d rows, want %d", len(out), len(in))
	}
}
