package mcpe2e_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

// ADR-156 (E115.25 / #5886), the cross-boundary half of fishhawk_merge_window:
// open -> read merge_window -> re-open refused -> release -> read closed
// crosses every hop the per-layer units cannot exercise together —
//
//  1. the real fishhawk-mcp binary over stdio (fishhawk_merge_window and
//     fishhawk_get_merge_queue);
//  2. the client.go mirrors (mergeWindow, mergeWindowOpenResult,
//     mergeWindowReleaseResult, mergeQueueBase.MergeWindow);
//  3. the REAL handleOpenMergeWindow, handleReleaseMergeWindow and
//     handleGetMergeQueue;
//  4. the REAL mergequeue.PostgresStore and the global audit chain on one
//     pgtest pool.
//
// A drifted json tag in any client.go mirror decodes to a zero value here and
// the test goes RED; a hand-written httptest backend cannot catch that. The
// forge is an httptest fake reached through githubclient.Client.BaseURL with
// AppJWT and Tokens set, as mqeForge is.

// mwePR is the run-less pull request the window names.
const mwePR = 77

// mweForgeError is the seeded last_forge_error: plain text the server's
// egress sanitiser leaves unchanged.
const mweForgeError = "forge read failed: HTTP 502 from the pulls endpoint"

func mweGitHub(t *testing.T) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/installation", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":1}`)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("number") != "77" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"node_id":"PR_77","number":77,"state":"open","merged":false,"head":{"sha":"pr77-head","ref":"dep-bump"},"base":{"ref":"main"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  mqeTokens{},
		HTTP:    &http.Client{Timeout: 10 * time.Second},
		AppJWT:  func() (string, error) { return "ghs_jwt", nil },
	}
}

// mweWindow is the merge-window wire shape the test reads back (server
// spelling), independent of the client mirror it checks.
type mweWindow struct {
	WindowID         string     `json:"window_id"`
	Repo             string     `json:"repo"`
	BaseRef          string     `json:"base_ref"`
	PRNumber         int64      `json:"pr_number"`
	PRURL            string     `json:"pr_url"`
	State            string     `json:"state"`
	OpenedBy         string     `json:"opened_by"`
	OpenedAt         *time.Time `json:"opened_at"`
	AgeSeconds       *int64     `json:"age_seconds"`
	EffectiveAt      *time.Time `json:"effective_at"`
	WaitPagedAt      *time.Time `json:"wait_paged_at"`
	WaitBoundSeconds int64      `json:"wait_bound_seconds"`
	OpenBoundSeconds int64      `json:"open_bound_seconds"`
	LastForgeError   string     `json:"last_forge_error"`
	LastForgeErrorAt *time.Time `json:"last_forge_error_at"`
	ClosedAt         *time.Time `json:"closed_at"`
	CloseReason      string     `json:"close_reason"`
	ClosedBy         string     `json:"closed_by"`
}

type mweQueue struct {
	Repo  string `json:"repo"`
	Bases []struct {
		BaseRef     string     `json:"base_ref"`
		MergeWindow *mweWindow `json:"merge_window"`
	} `json:"bases"`
}

// mweCallError invokes one tool and answers its tool-error text, failing
// when the call succeeds (approval condition L7: mqeCall t.Fatalf's on
// IsError, so the refused re-open calls session.CallTool directly).
func mweCallError(t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if !res.IsError {
		t.Fatalf("%s succeeded, want a tool error: %s", name, toolContentString(t, res))
	}
	return toolContentString(t, res)
}

// TestE2E_MergeWindow_OpenReadReleaseSurviveEveryHop: on an empty base the
// open takes effect at once; the omitted wait bound reaches fishhawkd's
// CONFIGURED 7m default (420s, not the 30m built-in) and the given open bound
// is forwarded. SQL-seeded wait_paged_at / last_forge_error /
// last_forge_error_at and every other field survive the queue read on a
// window-only base; a second open is refused merge_window_exists naming the
// standing window id; release closes it; the base then carries no
// merge_window; the committed row and the audit chain agree.
func TestE2E_MergeWindow_OpenReadReleaseSurviveEveryHop(t *testing.T) {
	t.Parallel()
	fx := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	srv := server.New(server.Config{
		Addr:                 "127.0.0.1:0",
		RunRepo:              fx.runRepo,
		AuditRepo:            audit.NewPostgresRepository(fx.pool),
		SigningRepo:          signing.NewPostgresRepository(fx.pool),
		APITokenRepo:         fx.apitokenRepo,
		GitHub:               mweGitHub(t),
		MergeQueue:           mergequeue.NewPostgresStore(fx.pool),
		MergeWindowWaitBound: 7 * time.Minute,
	})
	if err := srv.MergeWindowWiringError(); err != nil {
		t.Fatalf("MergeWindowWiringError = %v, want nil (audit and queue share one pool)", err)
	}
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	session := connectMCPClient(t, ctx, fx.mcpBinary, fx.operatorTok, httpSrv.URL)

	// (a) open: no wait bound (the configured default applies), open bound 600.
	var opened struct {
		Action   string    `json:"action"`
		Window   mweWindow `json:"window"`
		Blockers []string  `json:"blockers"`
		Message  string    `json:"message"`
	}
	raw := mqeCall(t, ctx, session, "fishhawk_merge_window", map[string]any{
		"action": "open", "repo": mqeRepo, "base_ref": mqeBase, "pr_number": mwePR,
		"open_bound_seconds": 600, "reason": "dependency bump between line turns",
	}, &opened)
	w := opened.Window
	if opened.Action != "open" || w.State != "in_effect" || w.EffectiveAt == nil {
		t.Fatalf("open = %+v, want in_effect on the empty base\nraw: %s", opened, raw)
	}
	if opened.Blockers != nil {
		t.Errorf("blockers = %v, want absent for a window that took effect at once", opened.Blockers)
	}
	if w.WaitBoundSeconds != 420 {
		t.Errorf("wait_bound_seconds = %d, want 420 (the CONFIGURED 7m default, reached through an omitted field)", w.WaitBoundSeconds)
	}
	if w.OpenBoundSeconds != 600 {
		t.Errorf("open_bound_seconds = %d, want 600 (forwarded)", w.OpenBoundSeconds)
	}
	if w.WindowID == "" || w.Repo != mqeRepo || w.BaseRef != mqeBase || w.PRNumber != mwePR || w.OpenedBy == "" {
		t.Fatalf("open window identity did not survive: %+v", w)
	}

	// (b) seed the forge-error pair and the page BY SQL, all three together
	// (merge_windows_forge_error_pair_check), then read the window-only base
	// with no base_ref.
	if _, err := fx.pool.Exec(ctx, `UPDATE merge_windows SET wait_paged_at = clock_timestamp(),
  last_forge_error = $2, last_forge_error_at = clock_timestamp() WHERE id = $1`, w.WindowID, mweForgeError); err != nil {
		t.Fatalf("seed window: %v", err)
	}
	var q mweQueue
	raw = mqeCall(t, ctx, session, "fishhawk_get_merge_queue", map[string]any{"repo": mqeRepo}, &q)
	if len(q.Bases) != 1 || q.Bases[0].BaseRef != mqeBase || q.Bases[0].MergeWindow == nil {
		t.Fatalf("queue read = %+v, want the window-only base main listed with its merge_window\nraw: %s", q, raw)
	}
	rw := q.Bases[0].MergeWindow
	if rw.WindowID != w.WindowID || rw.PRNumber != mwePR || rw.PRURL != "https://github.com/x/y/pull/77" ||
		rw.State != "in_effect" || rw.OpenedAt == nil || rw.EffectiveAt == nil || rw.AgeSeconds == nil ||
		rw.WaitPagedAt == nil || rw.OpenedBy != w.OpenedBy || rw.LastForgeError != mweForgeError ||
		rw.LastForgeErrorAt == nil || rw.WaitBoundSeconds != 420 || rw.OpenBoundSeconds != 600 {
		t.Errorf("merge_window did not survive every hop: %+v\nraw: %s", rw, raw)
	}

	// (c) a second open on the base is refused merge_window_exists, and the
	// follow-up read crossing the real server names the standing window.
	errText := mweCallError(t, ctx, session, "fishhawk_merge_window", map[string]any{
		"action": "open", "repo": mqeRepo, "base_ref": mqeBase, "pr_number": mwePR,
	})
	if !strings.Contains(errText, "merge_window_exists") || !strings.Contains(errText, w.WindowID) {
		t.Errorf("re-open error = %s, want merge_window_exists naming window %s", errText, w.WindowID)
	}
	if strings.Contains(errText, mweForgeError) {
		t.Errorf("the re-open hint carries last_forge_error: %s", errText)
	}

	// (d) release.
	var released struct {
		Released *bool     `json:"released"`
		Window   mweWindow `json:"window"`
	}
	raw = mqeCall(t, ctx, session, "fishhawk_merge_window", map[string]any{
		"action": "release", "repo": mqeRepo, "window_id": w.WindowID, "reason": "merged elsewhere",
	}, &released)
	if released.Released == nil || !*released.Released || released.Window.State != "closed" ||
		released.Window.CloseReason != "released" || released.Window.ClosedAt == nil || released.Window.WindowID != w.WindowID {
		t.Fatalf("release = %+v, want released true, state closed, close_reason released, closed_at set\nraw: %s", released, raw)
	}

	// (e) the base carries no merge_window once closed.
	var after mweQueue
	raw = mqeCall(t, ctx, session, "fishhawk_get_merge_queue", map[string]any{"repo": mqeRepo, "base_ref": mqeBase}, &after)
	for _, b := range after.Bases {
		if b.MergeWindow != nil {
			t.Errorf("base %s still carries merge_window %+v after release\nraw: %s", b.BaseRef, b.MergeWindow, raw)
		}
	}

	// Committed state: the row closed released, and the global chain holds
	// the opened and closed rows for the window.
	var closedAt *time.Time
	var closeReason *string
	if err := fx.pool.QueryRow(ctx, `SELECT closed_at, close_reason FROM merge_windows WHERE id = $1`, w.WindowID).Scan(&closedAt, &closeReason); err != nil {
		t.Fatalf("read window row: %v", err)
	}
	if closedAt == nil || closeReason == nil || *closeReason != "released" {
		t.Errorf("committed row closed_at=%v close_reason=%v, want closed released", closedAt, closeReason)
	}
	for _, cat := range []string{"merge_window_opened", "merge_window_closed"} {
		var n int
		if err := fx.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'window_id' = $2`, cat, w.WindowID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", cat, err)
		}
		if n != 1 {
			t.Errorf("%s rows for window %s = %d, want 1", cat, w.WindowID, n)
		}
	}
}
