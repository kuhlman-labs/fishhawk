package issuecomment_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/latency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// happyDeps wires a Notifier against an issue-triggered run with no
// prior comment audit entries. Returns the notifier and the fakes
// so tests can assert on emitted state.
func happyDeps(t *testing.T) (uuid.UUID, *fakeGitHub, *fakeAudit, *issuecomment.Notifier) {
	t.Helper()
	runID := uuid.New()
	triggerRef := "issue:42"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID:             runID,
			Repo:           "x/y",
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerGitHubIssue,
			TriggerRef:     &triggerRef,
			InstallationID: int64Ptr(99),
		}},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        repoRuns,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
		Now:         func() time.Time { return time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC) },
	})
	if n == nil {
		t.Fatal("notifier nil")
	}
	return runID, gh, au, n
}

// #751 fix at the render seam: when the approval audit payload carries
// a resolved approver_github_login, the footer `@`-mentions THAT login
// even though the provenance `approver` is the raw MCP token subject
// (brett@local-mcp). Without the resolved login, the bare token
// subject renders verbatim inside a code span (#1053) — never as an
// `@`-mention of an unrelated GitHub user.
func TestPlanStatusFooterForAuditPayload_PrefersGithubLogin(t *testing.T) {
	withLogin := mustJSON(t, map[string]any{
		"decision":              "approve",
		"approver":              "brett@local-mcp",
		"approver_github_login": "kuhlman-labs",
	})
	got := issuecomment.PlanStatusFooterForAuditPayload(withLogin)
	if got != "_Status: approved by @kuhlman-labs · implementing now_" {
		t.Errorf("with resolved login, footer = %q, want @kuhlman-labs mention", got)
	}

	bareSubject := mustJSON(t, map[string]any{
		"decision": "approve",
		"approver": "brett@local-mcp",
	})
	got = issuecomment.PlanStatusFooterForAuditPayload(bareSubject)
	if got != "_Status: approved by `brett@local-mcp` · implementing now_" {
		t.Errorf("with bare token subject, footer = %q, want verbatim code-span form (no ping)", got)
	}
}

// TestPlanStatusFooterForAuditPayload_IdentityForms pins the #1053
// three-form identity convention on BOTH approve and reject footer
// branches: resolved login → `@`-mention; operator-agent token subject
// → role instance named, plus the ADR-040 delegation rule when the
// payload recorded one; any other non-login subject → verbatim inside
// a code span with no bare leading `@` (the #751 stop-the-ping
// guarantee); "an approver" strictly for empty / "anonymous". The
// backtick cases pin the security amendment: a subject containing
// backticks (single, double run, or only backticks) must stay inside
// one literal code span — backticks are replaced before wrapping, so
// the subject can never close the span and re-enable markdown or an
// @-mention.
func TestPlanStatusFooterForAuditPayload_IdentityForms(t *testing.T) {
	cases := []struct {
		name      string
		payload   map[string]any
		wantActor string
	}{
		{
			name: "resolved login",
			payload: map[string]any{
				"approver":              "brett@local-mcp",
				"approver_github_login": "kuhlman-labs",
			},
			wantActor: "@kuhlman-labs",
		},
		{
			name: "operator-agent subject with delegated rule",
			payload: map[string]any{
				"approver":  "operator-agent/operator-role-v0",
				"delegated": "clean_dual_approval",
			},
			wantActor: "the operator agent (`operator-agent/operator-role-v0`, delegated: `clean_dual_approval`)",
		},
		{
			name: "operator-agent subject without delegated field",
			payload: map[string]any{
				"approver": "operator-agent/operator-role-v0",
			},
			wantActor: "the operator agent (`operator-agent/operator-role-v0`)",
		},
		{
			// #2381: the DISTINCT operator-agent delegated identity a delegated
			// approval is now recorded under renders through the SAME
			// operator-agent form (IsTokenSubject matches the operator-agent/
			// prefix), names the rule, and carries NO @-mention — an approver
			// identity that could inject a mention into an issue comment is the
			// failure this render path exists to prevent.
			name: "operator-agent delegated identity (#2381)",
			payload: map[string]any{
				"approver":  operatorrole.DelegatedApprovalActorSubject,
				"delegated": "clean_dual_approval",
			},
			wantActor: "the operator agent (`operator-agent/delegated`, delegated: `clean_dual_approval`)",
		},
		{
			// The delegated rule comes from the audit payload; even
			// though writeApprovalAudit only ever stamps a workflow-spec
			// rule identifier, the render must contain a hostile value
			// the same way it contains the subject — backticks replaced,
			// newlines dropped, leading `@` stripped, all inside one
			// code span — so the rule clause can never re-enable
			// markdown or an @-mention.
			name: "delegated rule with backticks, newline, and mention sanitized into its own code span",
			payload: map[string]any{
				"approver":  "operator-agent/operator-role-v0",
				"delegated": "rule`@kuhlman-labs\n**bold**",
			},
			wantActor: "the operator agent (`operator-agent/operator-role-v0`, delegated: `rule'@kuhlman-labs**bold**`)",
		},
		{
			// A rule that sanitizes to empty (only control characters)
			// falls back to the no-rule parenthetical rather than
			// rendering an empty code span.
			name: "delegated rule that sanitizes to empty drops the rule clause",
			payload: map[string]any{
				"approver":  "operator-agent/operator-role-v0",
				"delegated": "\n\t\x07",
			},
			wantActor: "the operator agent (`operator-agent/operator-role-v0`)",
		},
		{
			name:      "other non-login subject renders verbatim in a code span",
			payload:   map[string]any{"approver": "brett@local-mcp"},
			wantActor: "`brett@local-mcp`",
		},
		{
			name:      "single backtick replaced inside the span",
			payload:   map[string]any{"approver": "evil`name"},
			wantActor: "`evil'name`",
		},
		{
			name:      "double backtick run replaced inside the span",
			payload:   map[string]any{"approver": "evil``@kuhlman-labs"},
			wantActor: "`evil''@kuhlman-labs`",
		},
		{
			name:      "subject that is only backticks stays one literal span",
			payload:   map[string]any{"approver": "```"},
			wantActor: "`'''`",
		},
		{
			// Sanitizing can yield "" (every rune dropped); the caller
			// must fall back to "an approver" rather than render an
			// empty code span.
			name:      "subject that is only control characters falls back to an approver",
			payload:   map[string]any{"approver": "\n\t\x07\x1b"},
			wantActor: "an approver",
		},
		{
			// A pathological subject is capped at maxRenderedSubjectRunes
			// (64) so it can't balloon the comment.
			name:      "over-long subject is capped at 64 runes",
			payload:   map[string]any{"approver": strings.Repeat("a", 70)},
			wantActor: "`" + strings.Repeat("a", 64) + "`",
		},
		{
			name:      "empty subject",
			payload:   map[string]any{"approver": ""},
			wantActor: "an approver",
		},
		{
			name:      "anonymous placeholder",
			payload:   map[string]any{"approver": "anonymous"},
			wantActor: "an approver",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for decision, want := range map[string]string{
				"approve": fmt.Sprintf("_Status: approved by %s · implementing now_", tc.wantActor),
				"reject":  fmt.Sprintf("_Status: rejected by %s_", tc.wantActor),
			} {
				payload := map[string]any{"decision": decision}
				for k, v := range tc.payload {
					payload[k] = v
				}
				got := issuecomment.PlanStatusFooterForAuditPayload(mustJSON(t, payload))
				if got != want {
					t.Errorf("%s footer = %q, want %q", decision, got, want)
				}
				// Stop-the-ping (#751): no bare leading `@` outside a
				// code span — every rendered `@` must be the resolved
				// login mention or sit inside backticks.
				if tc.wantActor != "@kuhlman-labs" && strings.Contains(got, " @") {
					t.Errorf("%s footer %q carries a bare @-prefix (mention risk)", decision, got)
				}
			}
		})
	}
}

// TestPlanStatusFooterForAuditPayload_LoginValidation exercises the
// tightened login validator (#751) through the exported render seam:
// a syntactically-valid GitHub login renders as an `@`-mention; any
// non-login string (containing '@'/'.', the "anonymous" placeholder,
// empty, leading/trailing hyphen, or over 39 chars) falls back to
// "an approver". The login is supplied as approver_github_login while
// `approver` is left empty so the fallback is unambiguously "an
// approver" on rejection.
func TestPlanStatusFooterForAuditPayload_LoginValidation(t *testing.T) {
	maxLogin := strings.Repeat("a", 39)
	overLogin := strings.Repeat("a", 40)
	cases := []struct {
		name  string
		login string
		valid bool
	}{
		{"plain login", "kuhlman-labs", true},
		{"single char", "a", true},
		{"39 chars max", maxLogin, true},
		{"internal hyphen", "a-b-c", true},
		{"mcp token subject", "brett@local-mcp", false},
		{"anonymous placeholder", "anonymous", false},
		{"empty", "", false},
		{"leading hyphen", "-foo", false},
		{"trailing hyphen", "foo-", false},
		{"40 chars over cap", overLogin, false},
		{"dotted", "foo.bar", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := mustJSON(t, map[string]any{
				"decision":              "approve",
				"approver":              "",
				"approver_github_login": tc.login,
			})
			got := issuecomment.PlanStatusFooterForAuditPayload(payload)
			if tc.valid {
				want := fmt.Sprintf("_Status: approved by @%s · implementing now_", tc.login)
				if got != want {
					t.Errorf("footer = %q, want %q", got, want)
				}
				return
			}
			if got != "_Status: approved by an approver · implementing now_" {
				t.Errorf("footer = %q, want fallback to \"an approver\"", got)
			}
		})
	}
}

// TestPlanStatusFooterForAuditPayload_NoDecisionAndMalformed confirms
// the exported render seam returns "" for a payload with no terminal
// decision and for a malformed payload (the awaiting-approval and
// corrupt-row cases the live notifier treats as no-status-yet).
func TestPlanStatusFooterForAuditPayload_NoDecisionAndMalformed(t *testing.T) {
	noDecision := mustJSON(t, map[string]any{"approver": "kuhlman-labs"})
	if got := issuecomment.PlanStatusFooterForAuditPayload(noDecision); got != "" {
		t.Errorf("no-decision footer = %q, want empty", got)
	}
	if got := issuecomment.PlanStatusFooterForAuditPayload([]byte("not json")); got != "" {
		t.Errorf("malformed footer = %q, want empty", got)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestNotifyCIRetry_PostsCommentAndAuditEntry(t *testing.T) {
	runID, gh, au, n := happyDeps(t)
	parentID := uuid.New()
	if err := n.NotifyCIRetry(context.Background(), runID, parentID, "ci/build", 1, 1); err != nil {
		t.Fatalf("NotifyCIRetry: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 GitHub call; got %d", len(gh.calls))
	}
	body := gh.calls[0].body
	if !strings.Contains(body, "ci/build") || !strings.Contains(body, "Retry attempt 1 of 1") {
		t.Errorf("body missing expected text: %q", body)
	}
	if !strings.Contains(body, parentID.String()[:8]) {
		t.Errorf("body should include parent short id: %q", body)
	}
	if len(au.appended) != 1 {
		t.Fatalf("expected 1 audit entry; got %d", len(au.appended))
	}
	var p map[string]any
	if err := json.Unmarshal(au.appended[0].Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if p["kind"] != "ci_retry" {
		t.Errorf("payload.kind = %v, want ci_retry", p["kind"])
	}
	if attempt, _ := p["retry_attempt"].(float64); int(attempt) != 1 {
		t.Errorf("payload.retry_attempt = %v, want 1", p["retry_attempt"])
	}
}

func TestNotifyCIRetry_PerAttemptDedup(t *testing.T) {
	runID, gh, au, n := happyDeps(t)
	// Pre-seed a ci_retry audit at retry_attempt=1: a second
	// NotifyCIRetry for the same attempt is the redelivery case
	// and should skip; an attempt=2 call (different run, but for
	// stub-test purposes) still posts because the dedup is
	// per-attempt.
	au.preSeed(runID, issuecomment.CategoryIssueCommented, map[string]any{
		"kind":          "ci_retry",
		"retry_attempt": 1,
	})

	if err := n.NotifyCIRetry(context.Background(), runID, uuid.New(), "ci/build", 1, 1); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 0 {
		t.Errorf("attempt=1 should dedup; got %d calls", len(gh.calls))
	}
	if err := n.NotifyCIRetry(context.Background(), runID, uuid.New(), "ci/build", 2, 2); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 1 {
		t.Errorf("attempt=2 should post; got %d calls", len(gh.calls))
	}
	if len(au.appended) != 1 {
		t.Errorf("expected 1 new audit entry; got %d", len(au.appended))
	}
}

func TestNotifyCIRetry_SkipsNonIssueTrigger(t *testing.T) {
	runID := uuid.New()
	cliRef := "cli:adhoc"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y",
			TriggerSource:  run.TriggerCLI,
			TriggerRef:     &cliRef,
			InstallationID: int64Ptr(99),
		}},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: au, ExternalURL: "https://app.fishhawk.example.com",
	})
	if err := n.NotifyCIRetry(context.Background(), runID, uuid.New(), "ci/build", 1, 1); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 0 || len(au.appended) != 0 {
		t.Errorf("expected no GitHub / audit activity; got %d / %d", len(gh.calls), len(au.appended))
	}
}

// --- NotifyStatusUpdate (E20.2 / #328) ---

func TestNotifyStatusUpdate_NilReceiver_NoOp(t *testing.T) {
	var n *issuecomment.Notifier
	if err := n.NotifyStatusUpdate(context.Background(), uuid.New(), "body"); err != nil {
		t.Errorf("nil receiver should return nil; got %v", err)
	}
}

func TestNotifyStatusUpdate_EmptyBody_NoOp(t *testing.T) {
	// Caller didn't render anything (no transition worth surfacing).
	// Skip without touching GitHub or the audit log.
	runID, gh, au, n := happyDeps(t)
	if err := n.NotifyStatusUpdate(context.Background(), runID, ""); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls)+len(gh.updateCalls) != 0 {
		t.Errorf("expected no GitHub activity on empty body; got %d/%d", len(gh.calls), len(gh.updateCalls))
	}
	if len(au.appended) != 0 {
		t.Errorf("expected no audit activity on empty body; got %d", len(au.appended))
	}
}

func TestNotifyStatusUpdate_NonIssueTrigger_NoOp(t *testing.T) {
	// CLI / PR-triggered runs don't have an originating issue;
	// the status comment has nowhere to land.
	runID := uuid.New()
	cliRef := "cli:adhoc"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y",
			TriggerSource:  run.TriggerCLI,
			TriggerRef:     &cliRef,
			InstallationID: int64Ptr(99),
		}},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if err := n.NotifyStatusUpdate(context.Background(), runID, "body"); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls)+len(gh.updateCalls) != 0 || len(au.appended) != 0 {
		t.Errorf("expected no activity for non-issue-trigger; got gh=%d/%d audit=%d",
			len(gh.calls), len(gh.updateCalls), len(au.appended))
	}
}

func TestNotifyStatusUpdate_FirstCall_CreatesCommentAndAuditRow(t *testing.T) {
	runID, gh, au, n := happyDeps(t)
	if err := n.NotifyStatusUpdate(context.Background(), runID, "status v1"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 create call; got %d", len(gh.calls))
	}
	if gh.calls[0].body != "status v1" {
		t.Errorf("body = %q", gh.calls[0].body)
	}
	if len(gh.updateCalls) != 0 {
		t.Errorf("expected no update calls on first invocation; got %d", len(gh.updateCalls))
	}
	if len(au.appended) != 1 {
		t.Fatalf("expected 1 audit row; got %d", len(au.appended))
	}
	row := au.appended[0]
	if row.Category != issuecomment.CategoryStatusCommentPosted {
		t.Errorf("category = %q, want %q", row.Category, issuecomment.CategoryStatusCommentPosted)
	}
	var body map[string]any
	if err := json.Unmarshal(row.Payload, &body); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	if body["kind"] != string(issuecomment.KindStatusUpdate) {
		t.Errorf("payload.kind = %v, want status_update", body["kind"])
	}
	// fakeGitHub assigns id=1 to the first create.
	if id, _ := body["github_comment_id"].(float64); int64(id) != 1 {
		t.Errorf("payload.github_comment_id = %v, want 1", body["github_comment_id"])
	}
}

func TestNotifyStatusUpdate_SubsequentCall_EditsExistingComment(t *testing.T) {
	// Pre-seed an existing status comment audit row; the second
	// call should call UpdateIssueComment with the seeded id instead
	// of creating a new comment.
	runID, gh, au, n := happyDeps(t)
	au.preSeed(runID, issuecomment.CategoryStatusCommentPosted, map[string]any{
		"kind":              string(issuecomment.KindStatusUpdate),
		"issue_number":      42,
		"repo":              "x/y",
		"github_comment_id": 4242,
	})

	if err := n.NotifyStatusUpdate(context.Background(), runID, "status v2"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	if len(gh.calls) != 0 {
		t.Errorf("expected no create on edit path; got %d", len(gh.calls))
	}
	if len(gh.updateCalls) != 1 {
		t.Fatalf("expected 1 update call; got %d", len(gh.updateCalls))
	}
	upd := gh.updateCalls[0]
	if upd.commentID != 4242 {
		t.Errorf("update.commentID = %d, want 4242 (from preseed)", upd.commentID)
	}
	if upd.body != "status v2" {
		t.Errorf("update.body = %q", upd.body)
	}
	// Fresh audit row for the updated state.
	if len(au.appended) != 1 {
		t.Fatalf("expected 1 audit row; got %d", len(au.appended))
	}
}

func TestNotifyStatusUpdate_404OnUpdate_FallsBackToCreate(t *testing.T) {
	// Operator manually deleted the prior status comment. PATCH
	// returns 404 → ErrNotFound; notifier falls back to creating a
	// fresh comment and recording its id in a new audit row.
	runID, gh, au, n := happyDeps(t)
	au.preSeed(runID, issuecomment.CategoryStatusCommentPosted, map[string]any{
		"kind":              string(issuecomment.KindStatusUpdate),
		"github_comment_id": 9999,
	})
	gh.updateErr = githubclient.ErrNotFound

	if err := n.NotifyStatusUpdate(context.Background(), runID, "status after delete"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	if len(gh.updateCalls) != 1 {
		t.Errorf("expected 1 update attempt; got %d", len(gh.updateCalls))
	}
	if len(gh.calls) != 1 {
		t.Errorf("expected 1 create fallback; got %d", len(gh.calls))
	}
	if len(au.appended) != 1 {
		t.Fatalf("expected 1 audit row; got %d", len(au.appended))
	}
	var body map[string]any
	_ = json.Unmarshal(au.appended[0].Payload, &body)
	// New comment id from the fallback create (fakeGitHub's len-based
	// id assignment; first create returns id=1).
	if id, _ := body["github_comment_id"].(float64); int64(id) != 1 {
		t.Errorf("payload.github_comment_id = %v, want 1 (fresh id from fallback create)", body["github_comment_id"])
	}
}

func TestNotifyStatusUpdate_UpdateErrorOtherThan404_SurfacesError(t *testing.T) {
	// 403 / 500 / other errors should propagate, not fall through
	// to create. The caller decides whether to retry.
	runID, gh, au, n := happyDeps(t)
	au.preSeed(runID, issuecomment.CategoryStatusCommentPosted, map[string]any{
		"github_comment_id": 4242,
	})
	gh.updateErr = githubclient.ErrForbidden

	err := n.NotifyStatusUpdate(context.Background(), runID, "x")
	if err == nil {
		t.Fatalf("expected error on non-404 update failure")
	}
	if len(gh.calls) != 0 {
		t.Errorf("non-404 update failure should not fall back to create; got %d creates", len(gh.calls))
	}
	if len(au.appended) != 0 {
		t.Errorf("non-404 update failure should not append audit row; got %d", len(au.appended))
	}
}

// TestNotifyStatusUpdate_OrphanRediscovery_EditsInPlaceNoSecondCreate pins the
// anchor half of #1793: the audit chain lost the comment id (a prior post
// landed but its audit append failed), so findStatusCommentID returns 0. Rather
// than stack a SECOND comment, the notifier lists the thread, matches the hidden
// anchor marker, and edits the orphan in place — then self-heals by re-persisting
// the recovered id in a fresh audit row.
func TestNotifyStatusUpdate_OrphanRediscovery_EditsInPlaceNoSecondCreate(t *testing.T) {
	runID, gh, au, n := happyDeps(t)
	marker := fmt.Sprintf("<!-- fishhawk-sticky locus=anchor run=%s -->", runID)
	gh.listComments = []githubclient.FetchedIssueComment{
		{ID: 8888, Body: marker + "\n**Fishhawk run** — orphaned body"},
	}
	// Audit chain carries NO status_comment_posted row → the orphan case.
	if err := n.NotifyStatusUpdate(context.Background(), runID, "status body"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	if len(gh.calls) != 0 {
		t.Errorf("orphan re-discovery must NOT create a second comment; got %d creates", len(gh.calls))
	}
	if len(gh.updateCalls) != 1 || gh.updateCalls[0].commentID != 8888 {
		t.Fatalf("expected 1 edit on re-discovered id 8888; got %+v", gh.updateCalls)
	}
	if len(gh.listCalls) != 1 {
		t.Errorf("expected exactly 1 list call for re-discovery; got %d", len(gh.listCalls))
	}
	// Self-heal: the audit row re-persists the recovered id so the NEXT rebuild
	// finds it via the audit chain and never lists again.
	if len(au.appended) != 1 {
		t.Fatalf("expected 1 audit row; got %d", len(au.appended))
	}
	var body map[string]any
	_ = json.Unmarshal(au.appended[0].Payload, &body)
	if id, _ := body["github_comment_id"].(float64); int64(id) != 8888 {
		t.Errorf("self-heal must re-persist recovered id 8888; got %v", body["github_comment_id"])
	}
}

// TestNotifyStatusUpdate_NoMarkerMatch_CreatesFirstComment is the first-post
// negative: an empty audit chain AND no comment on the thread carrying THIS
// run's anchor marker (a genuine first post, or an unrelated thread) must create
// exactly one comment — the fallback must not regress the genuine first post.
func TestNotifyStatusUpdate_NoMarkerMatch_CreatesFirstComment(t *testing.T) {
	runID, gh, au, n := happyDeps(t)
	gh.listComments = []githubclient.FetchedIssueComment{
		{ID: 1, Body: "a human comment"},
		{ID: 2, Body: "<!-- fishhawk-sticky locus=anchor run=00000000-0000-0000-0000-000000000000 -->"},
	}
	if err := n.NotifyStatusUpdate(context.Background(), runID, "first status"); err != nil {
		t.Fatalf("NotifyStatusUpdate: %v", err)
	}
	if len(gh.updateCalls) != 0 {
		t.Errorf("no marker match must NOT edit; got %d edits", len(gh.updateCalls))
	}
	if len(gh.calls) != 1 {
		t.Fatalf("no marker match must create the first comment; got %d creates", len(gh.calls))
	}
	if len(au.appended) != 1 {
		t.Errorf("expected 1 audit row for the create; got %d", len(au.appended))
	}
}

// TestNotifyStatusUpdate_ListError_DegradesToCreate is the list-error fail-open
// branch: when ListIssueComments fails, re-discovery returns 0 and the path
// degrades to today's behavior (create) — the read failure is swallowed, never
// propagated.
func TestNotifyStatusUpdate_ListError_DegradesToCreate(t *testing.T) {
	runID, gh, au, n := happyDeps(t)
	gh.listErr = errors.New("list boom")
	if err := n.NotifyStatusUpdate(context.Background(), runID, "status"); err != nil {
		t.Fatalf("list error must be fail-open, not propagated: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Errorf("list error must degrade to create; got %d creates", len(gh.calls))
	}
	if len(gh.updateCalls) != 0 {
		t.Errorf("no edit on the list-error degrade path; got %d", len(gh.updateCalls))
	}
	if len(au.appended) != 1 {
		t.Errorf("expected 1 audit row for the fallback create; got %d", len(au.appended))
	}
}

// happyDepsWithStages returns the happyDeps fixtures plus a stage
// list so NotifyStatusUpdateForRun has something to render against.
func happyDepsWithStages(t *testing.T) (uuid.UUID, *fakeGitHub, *fakeAudit, *fakeRuns, *issuecomment.Notifier) {
	t.Helper()
	runID := uuid.New()
	triggerRef := "issue:42"
	stages := []*run.Stage{
		{ID: uuid.New(), RunID: runID, Sequence: 1, Type: run.StageTypePlan, State: run.StageStateSucceeded},
		{ID: uuid.New(), RunID: runID, Sequence: 2, Type: run.StageTypeImplement, State: run.StageStateRunning},
	}
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID:             runID,
			Repo:           "x/y",
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerGitHubIssue,
			TriggerRef:     &triggerRef,
			InstallationID: int64Ptr(99),
			State:          run.StateRunning,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: stages},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        repoRuns,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
		Now:         func() time.Time { return time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC) },
	})
	if n == nil {
		t.Fatal("notifier nil")
	}
	return runID, gh, au, repoRuns, n
}

func TestNotifyStatusUpdateForRun_FirstCall_CreatesAndRenders(t *testing.T) {
	runID, gh, au, _, n := happyDepsWithStages(t)
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 create call; got %d", len(gh.calls))
	}
	body := gh.calls[0].body
	// Should carry the rendered header + stage list.
	for _, want := range []string{"Fishhawk run", "feature_change", "plan", "implement"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n---\n%s", want, body)
		}
	}
	if len(au.appended) != 1 {
		t.Fatalf("expected 1 audit row; got %d", len(au.appended))
	}
	if au.appended[0].Category != issuecomment.CategoryStatusCommentPosted {
		t.Errorf("audit category = %q", au.appended[0].Category)
	}
}

func TestNotifyStatusUpdateForRun_SubsequentCall_EditsSameComment(t *testing.T) {
	// Pre-seed an existing status comment audit row; the convenience
	// method should resolve to UpdateIssueComment with that id.
	runID, gh, au, _, n := happyDepsWithStages(t)
	au.preSeed(runID, issuecomment.CategoryStatusCommentPosted, map[string]any{
		"kind":              string(issuecomment.KindStatusUpdate),
		"issue_number":      42,
		"repo":              "x/y",
		"github_comment_id": 4242,
	})
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) != 0 {
		t.Errorf("expected 0 create calls on edit path; got %d", len(gh.calls))
	}
	if len(gh.updateCalls) != 1 {
		t.Fatalf("expected 1 update call; got %d", len(gh.updateCalls))
	}
	if gh.updateCalls[0].commentID != 4242 {
		t.Errorf("update.commentID = %d, want 4242", gh.updateCalls[0].commentID)
	}
}

func TestNotifyStatusUpdateForRun_NonIssueTrigger_SkipsSilently(t *testing.T) {
	runID, gh, au, runs, n := happyDepsWithStages(t)
	runs.runs[runID].TriggerSource = run.TriggerCLI
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls)+len(gh.updateCalls) != 0 {
		t.Errorf("non-issue trigger should skip; got %d creates + %d updates",
			len(gh.calls), len(gh.updateCalls))
	}
	if len(au.appended) != 0 {
		t.Errorf("non-issue trigger should not append audit rows; got %d", len(au.appended))
	}
}

func TestNotifyStatusUpdateForRun_NilReceiver_NoOp(t *testing.T) {
	var n *issuecomment.Notifier
	if err := n.NotifyStatusUpdateForRun(context.Background(), uuid.New()); err != nil {
		t.Errorf("nil receiver should be a no-op; got %v", err)
	}
}

// TestNotifyStatusUpdateForRun_RollsUpChildLineage is the anchor-rebuild
// call-site integration for the lineage rollup (#2100): the real Notifier over
// fake repos, seeded with a decomposition slice child, threads
// NotifyStatusUpdateForRun → LoadChildRunEconomics → BuildRunEconomics(children)
// end to end. The rendered anchor carries the By-run breakdown naming parent +
// child and a displayed total summed from the RUN ROWS ($10 + $5 = $15),
// independent of the child's cost ledger.
func TestNotifyStatusUpdateForRun_RollsUpChildLineage(t *testing.T) {
	runID, gh, au, runs, n := happyDepsWithStages(t)
	runs.runs[runID].CostUSDTotal = 10.00
	childID := uuid.New()
	sliceIdx := 0
	runs.decomposedChildren = []*run.Run{{
		ID: childID, Repo: "x/y", WorkflowID: "feature_change",
		State: run.StateSucceeded, CostUSDTotal: 5.00, SliceIndex: &sliceIdx,
	}}
	// Child cost ledger folds into the per-stage / cache aggregates.
	au.preSeed(childID, "cost_recorded", map[string]any{
		"model": "claude-opus-4-8", "usd": 5.00, "source": "implement",
		"input_tokens": 100, "output_tokens": 50,
	})

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 create call; got %d", len(gh.calls))
	}
	body := gh.calls[0].body
	for _, want := range []string{"**By run**", "parent", runID.String()[:8], "slice 1", childID.String()[:8], "$15.00"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n---\n%s", want, body)
		}
	}
}

// TestNotifyStatusUpdateForRun_ChildListError_DegradesToSingleRun proves the
// anchor-rebuild cErr fallback (#2100): when the DecomposedFrom lineage walk
// itself fails, the rebuild warn-logs and renders the single-run economics
// block (parent cost only, NO By-run breakdown) rather than aborting.
func TestNotifyStatusUpdateForRun_ChildListError_DegradesToSingleRun(t *testing.T) {
	runID, gh, au, runs, n := happyDepsWithStages(t)
	runs.runs[runID].CostUSDTotal = 10.00
	runs.listErr = errors.New("list boom")
	// A parent cost ledger so the single-run block is non-empty.
	au.preSeed(runID, "cost_recorded", map[string]any{
		"model": "claude-opus-4-8", "usd": 10.00, "source": "implement",
		"input_tokens": 100, "output_tokens": 50,
	})

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 create call; got %d", len(gh.calls))
	}
	body := gh.calls[0].body
	if strings.Contains(body, "**By run**") {
		t.Errorf("expected single-run degrade with no By-run breakdown\n---\n%s", body)
	}
	if !strings.Contains(body, "$10.00") {
		t.Errorf("expected the parent's single-run total; body:\n%s", body)
	}
}

// countAppendedCategory returns how many audit rows the notifier appended in
// the given category (page-class dedup-row assertions).
func countAppendedCategory(au *fakeAudit, category string) int {
	n := 0
	for _, p := range au.appended {
		if p.Category == category {
			n++
		}
	}
	return n
}

// TestNotifyPageClassForRun_FiresRejectPingImmediately is the #1786
// cross-boundary integration test: the real Notifier over fake repos + fake
// github, seeded with an implement_reviewed reject, posts exactly one ping
// comment IMMEDIATELY (audit-read → firePings → github-post) and does NOT
// rebuild or edit the living anchor.
func TestNotifyPageClassForRun_FiresRejectPingImmediately(t *testing.T) {
	runID, gh, au, _, n := happyDepsWithStages(t)
	au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject", "reviewer_model": "gpt-5.5"})

	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected exactly 1 ping comment; got %d", len(gh.calls))
	}
	if !strings.Contains(gh.calls[0].body, "flagged a blocking concern") {
		t.Errorf("ping body missing reviewer-reject wording: %q", gh.calls[0].body)
	}
	if strings.Contains(gh.calls[0].body, "Fishhawk run") {
		t.Errorf("NotifyPageClassForRun must NOT rebuild the anchor; got anchor body: %q", gh.calls[0].body)
	}
	if len(gh.updateCalls) != 0 {
		t.Errorf("NotifyPageClassForRun must NOT edit the anchor; got %d edits", len(gh.updateCalls))
	}
	if got := countAppendedCategory(au, issuecomment.CategoryAnchorPingPosted); got != 1 {
		t.Errorf("expected 1 anchor_ping_posted dedup row; got %d", got)
	}
}

// TestNotifyPageClassForRun_UnsetExternalURL_PingHasNoLink pins #1787 for the
// firePings body end-to-end: a notifier built with an UNSET ExternalURL still
// posts the reviewer-reject ping, but the body carries the bare message with no
// anchor link and no localhost literal (the constructor no longer bails, and
// the ping degrades link-less).
func TestNotifyPageClassForRun_UnsetExternalURL_PingHasNoLink(t *testing.T) {
	runID := uuid.New()
	triggerRef := "issue:42"
	stages := []*run.Stage{
		{ID: uuid.New(), RunID: runID, Sequence: 1, Type: run.StageTypeImplement, State: run.StageStateRunning},
	}
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID:             runID,
			Repo:           "x/y",
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerGitHubIssue,
			TriggerRef:     &triggerRef,
			InstallationID: int64Ptr(99),
			State:          run.StateRunning,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: stages},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: au,
		// ExternalURL deliberately unset.
		Now: func() time.Time { return time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC) },
	})
	if n == nil {
		t.Fatal("notifier should construct with an unset ExternalURL (#1787)")
	}
	au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject", "reviewer_model": "gpt-5.5"})

	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected exactly 1 ping comment; got %d", len(gh.calls))
	}
	body := gh.calls[0].body
	if !strings.Contains(body, "flagged a blocking concern") {
		t.Errorf("ping body missing reviewer-reject wording: %q", body)
	}
	if strings.Contains(body, "localhost") || strings.Contains(body, "/runs/") ||
		strings.Contains(body, "](/") || strings.Contains(body, "View the run") {
		t.Errorf("unset-URL ping must carry no run link: %q", body)
	}
}

// TestNotifyPageClassForRun_SkipsResolvedRejectButRecordsDedup proves the
// proposal-2 skip path: a reject already resolved by a later
// stage_fixup_triggered records the dedup row WITHOUT posting, and a second
// pass never re-posts or double-records (source-Sequence dedup).
func TestNotifyPageClassForRun_SkipsResolvedRejectButRecordsDedup(t *testing.T) {
	runID, gh, au, _, n := happyDepsWithStages(t)
	au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject", "reviewer_model": "gpt-5.5"})
	au.preSeed(runID, "stage_fixup_triggered", map[string]any{}) // later resolver

	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("first NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 0 {
		t.Fatalf("a resolved reject must not post a ping; got %d comments", len(gh.calls))
	}
	if got := countAppendedCategory(au, issuecomment.CategoryAnchorPingPosted); got != 1 {
		t.Fatalf("expected the dedup row to be recorded on skip; got %d", got)
	}

	// Second pass: the source Sequence is already pinged → skip entirely.
	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("second NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 0 {
		t.Errorf("second pass must not post; got %d comments", len(gh.calls))
	}
	if got := countAppendedCategory(au, issuecomment.CategoryAnchorPingPosted); got != 1 {
		t.Errorf("second pass must not record a duplicate dedup row; got %d", got)
	}
}

// TestNotifyPageClassForRun_PreexistingDedupRowNeverRefires is the binding
// condition #3 regression: a ping already recorded under the OLD batched path
// (a pre-existing anchor_ping_posted row for the reject's source Sequence)
// must never re-fire under the new immediate path — the source-Sequence dedup
// is byte-compatible across the upgrade.
func TestNotifyPageClassForRun_PreexistingDedupRowNeverRefires(t *testing.T) {
	runID, gh, au, _, n := happyDepsWithStages(t)
	// An UNRESOLVED implement-review reject at seq 1 (no resolver present).
	au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject", "reviewer_model": "gpt-5.5"})
	// The old batched path already pinged this exact source Sequence.
	au.preSeed(runID, issuecomment.CategoryAnchorPingPosted, map[string]any{
		"source_sequence": 1, "event": "implement_review_rejected",
	})

	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 0 {
		t.Errorf("a source Sequence already pinged under the old path must not re-fire; got %d comments", len(gh.calls))
	}
	if got := countAppendedCategory(au, issuecomment.CategoryAnchorPingPosted); got != 0 {
		t.Errorf("no new dedup row expected on a pre-pinged source Sequence; got %d", got)
	}
}

func TestNotifyPageClassForRun_NonIssueTrigger_SkipsSilently(t *testing.T) {
	runID, gh, au, runs, n := happyDepsWithStages(t)
	runs.runs[runID].TriggerSource = run.TriggerCLI
	au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject", "reviewer_model": "x"})
	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls)+len(gh.updateCalls) != 0 {
		t.Errorf("non-issue trigger should skip; got %d creates + %d updates", len(gh.calls), len(gh.updateCalls))
	}
	if got := countAppendedCategory(au, issuecomment.CategoryAnchorPingPosted); got != 0 {
		t.Errorf("non-issue trigger should not append; got %d", got)
	}
}

func TestNotifyPageClassForRun_NilReceiver_NoOp(t *testing.T) {
	var n *issuecomment.Notifier
	if err := n.NotifyPageClassForRun(context.Background(), uuid.New()); err != nil {
		t.Errorf("nil receiver should be a no-op; got %v", err)
	}
}

// TestNotifyPageClassForRun_RunLoadError surfaces the GetRun-error branch: an
// unknown run id returns a wrapped error (best-effort caller logs it) rather
// than posting or panicking.
func TestNotifyPageClassForRun_RunLoadError(t *testing.T) {
	_, gh, _, _, n := happyDepsWithStages(t)
	if err := n.NotifyPageClassForRun(context.Background(), uuid.New()); err == nil {
		t.Error("expected a wrapped error for an unknown run id; got nil")
	}
	if len(gh.calls)+len(gh.updateCalls) != 0 {
		t.Errorf("a load error must post nothing; got %d creates + %d updates", len(gh.calls), len(gh.updateCalls))
	}
}

// TestStatusComment_Lifecycle drives the sticky-status comment through
// the operator-visible transitions of a representative run lifecycle
// (E20.5 / #331): dispatch seed → plan-ready → plan-approved →
// implementing → PR-open → merged. Each transition mutates the
// underlying run/stage state and fires NotifyStatusUpdateForRun; the
// test verifies that the notifier (1) creates exactly one comment,
// (2) edits the same comment id on every subsequent transition, and
// (3) renders the right state content at each step.
//
// This is the cross-cutting integration test promised by #331's
// acceptance criteria. The wiring of each handler is unit-tested per
// transition (dispatcher_test, trace_plannotify_test, issue_approval_test,
// pullrequest_review_events_test); this test sits one level up and
// verifies the audit-log-based edit-in-place loop survives a real
// sequence of transitions.
func TestStatusComment_Lifecycle(t *testing.T) {
	runID := uuid.New()
	triggerRef := "issue:42"
	r := &run.Run{
		ID:             runID,
		Repo:           "x/y",
		WorkflowID:     "feature_change",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: int64Ptr(99),
		State:          run.StatePending,
	}
	planStage := &run.Stage{ID: uuid.New(), RunID: runID, Sequence: 1, Type: run.StageTypePlan, State: run.StageStatePending}
	implementStage := &run.Stage{ID: uuid.New(), RunID: runID, Sequence: 2, Type: run.StageTypeImplement, State: run.StageStatePending}
	reviewStage := &run.Stage{ID: uuid.New(), RunID: runID, Sequence: 3, Type: run.StageTypeReview, State: run.StageStatePending}
	stages := []*run.Stage{planStage, implementStage, reviewStage}

	repoRuns := &fakeRuns{
		runs:   map[uuid.UUID]*run.Run{runID: r},
		stages: map[uuid.UUID][]*run.Stage{runID: stages},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        repoRuns,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
		Now:         func() time.Time { return time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC) },
	})

	ctx := context.Background()

	// Step 1: dispatcher seed. Run is pending, plan stage is
	// pending — the first transition fires after CreateRun. Expect
	// a create call landing comment id=1. This is now the
	// "Fishhawk picked it up" beat (#376 retired the standalone
	// pickup-broadcast).
	r.State = run.StateRunning
	planStage.State = run.StageStateDispatched
	if err := n.NotifyStatusUpdateForRun(ctx, runID); err != nil {
		t.Fatalf("step 1 dispatcher seed: %v", err)
	}
	if len(gh.calls) != 1 || len(gh.updateCalls) != 0 {
		t.Fatalf("step 1: expected 1 create + 0 updates; got %d + %d", len(gh.calls), len(gh.updateCalls))
	}

	// Step 2: plan terminal (trace handler). Plan stage moves to
	// awaiting_approval (the workflow requires approval). Expect an
	// edit on comment id=1.
	planStage.State = run.StageStateAwaitingApproval
	planStage.RequiresApproval = true
	if err := n.NotifyStatusUpdateForRun(ctx, runID); err != nil {
		t.Fatalf("step 2 plan terminal: %v", err)
	}
	if len(gh.calls) != 1 || len(gh.updateCalls) != 1 {
		t.Fatalf("step 2: expected 1 create + 1 update; got %d + %d", len(gh.calls), len(gh.updateCalls))
	}
	if gh.updateCalls[0].commentID != 1 {
		t.Errorf("step 2: edit commentID = %d, want 1", gh.updateCalls[0].commentID)
	}

	// Step 3: plan approved (approval handler). Plan succeeds, implement
	// dispatches.
	planStage.State = run.StageStateSucceeded
	implementStage.State = run.StageStateDispatched
	if err := n.NotifyStatusUpdateForRun(ctx, runID); err != nil {
		t.Fatalf("step 3 plan approved: %v", err)
	}
	if len(gh.calls) != 1 || len(gh.updateCalls) != 2 {
		t.Fatalf("step 3: expected 1 create + 2 updates; got %d + %d", len(gh.calls), len(gh.updateCalls))
	}

	// Step 4: implement terminal (trace handler). Implement succeeds.
	implementStage.State = run.StageStateSucceeded
	if err := n.NotifyStatusUpdateForRun(ctx, runID); err != nil {
		t.Fatalf("step 4 implement terminal: %v", err)
	}
	if len(gh.calls) != 1 || len(gh.updateCalls) != 3 {
		t.Fatalf("step 4: expected 1 create + 3 updates; got %d + %d", len(gh.calls), len(gh.updateCalls))
	}

	// Step 5: PR opened (pullrequest handler). PR URL is stamped on
	// the run; review stage moves to awaiting_approval. Now that the run
	// OWNS a PR, the sticky PR status comment (#1784) fires too: the anchor
	// edit lands on id=1 (update #4) and a NEW PR comment is CREATED (id=2)
	// on the PR number (77, distinct from the issue number 42).
	prURL := "https://github.com/x/y/pull/77"
	r.PullRequestURL = &prURL
	reviewStage.State = run.StageStateAwaitingApproval
	if err := n.NotifyStatusUpdateForRun(ctx, runID); err != nil {
		t.Fatalf("step 5 PR opened: %v", err)
	}
	if len(gh.calls) != 2 || len(gh.updateCalls) != 4 {
		t.Fatalf("step 5: expected 2 creates (anchor + PR) + 4 updates; got %d + %d", len(gh.calls), len(gh.updateCalls))
	}
	// The step-5 anchor edit (update #4, index 3) carries the PR link.
	if !strings.Contains(gh.updateCalls[3].body, prURL) {
		t.Errorf("step 5: anchor comment body should contain PR URL: %q", gh.updateCalls[3].body)
	}

	// Step 6: PR merged (PR-events handler). Review stage succeeds,
	// run state moves to succeeded. Anchor edits id=1 (update #5) and the PR
	// comment (body now differs) edits id=2 (update #6).
	reviewStage.State = run.StageStateSucceeded
	r.State = run.StateSucceeded
	if err := n.NotifyStatusUpdateForRun(ctx, runID); err != nil {
		t.Fatalf("step 6 PR merged: %v", err)
	}
	if len(gh.calls) != 2 || len(gh.updateCalls) != 6 {
		t.Fatalf("step 6: expected 2 creates + 6 updates; got %d + %d", len(gh.calls), len(gh.updateCalls))
	}

	// Every update targets either the anchor (id=1) or the PR comment (id=2) —
	// the test fails loudly if the dedup ever races and stacks a third comment.
	for i, upd := range gh.updateCalls {
		if upd.commentID != 1 && upd.commentID != 2 {
			t.Errorf("update %d targeted comment id %d; expected the anchor (1) or PR comment (2)",
				i, upd.commentID)
		}
	}
	// No stacking: exactly one anchor create (issue 42) and one PR create (77).
	if got := prCreateCount(gh, 42); got != 1 {
		t.Errorf("anchor create count = %d, want 1 (no stacking)", got)
	}
	if got := prCreateCount(gh, 77); got != 1 {
		t.Errorf("PR-comment create count = %d, want 1 (no stacking)", got)
	}

	// The final ANCHOR body should reflect the succeeded state and carry both
	// the run link and the PR link. Select the last update targeting id=1.
	var finalBody string
	for _, upd := range gh.updateCalls {
		if upd.commentID == 1 {
			finalBody = upd.body
		}
	}
	for _, want := range []string{"succeeded", "Pull request", prURL, "View run"} {
		if !strings.Contains(finalBody, want) {
			t.Errorf("final anchor body missing %q\n---\n%s", want, finalBody)
		}
	}

	// Audit-log accounting: one status_comment_posted row per
	// transition (6 total). The chain is what production reads from
	// to find the comment id on subsequent calls, so the count is a
	// load-bearing invariant.
	statusRows := 0
	for _, p := range au.appended {
		if p.Category == issuecomment.CategoryStatusCommentPosted {
			statusRows++
		}
	}
	if statusRows != 6 {
		t.Errorf("expected 6 status_comment_posted audit rows (one per transition); got %d", statusRows)
	}
}

// TestStatusComment_ConcurrentUpdates_TargetSameComment locks in the
// dedup property under concurrent fire (E20.5 / #331 case 3): once a
// status comment exists, concurrent NotifyStatusUpdateForRun calls
// all resolve to UpdateIssueComment with the same id rather than
// racing into multiple CreateIssueComment calls. The production
// path's `ListForRunByCategory` query returns the existing row to
// every concurrent reader, so all callers find the seeded comment id
// and take the edit path.
//
// First-call concurrency (no prior comment) is NOT exercised by this
// test — that's a TOCTOU race the audit-log dedup cannot prevent on
// its own, and the dispatcher's seed step happens before any other
// transition so in practice the race window is bounded.
func TestStatusComment_ConcurrentUpdates_TargetSameComment(t *testing.T) {
	runID, gh, au, _, n := happyDepsWithStages(t)

	// Pre-seed an existing status comment so every concurrent caller
	// reads the same id from the dedup query.
	au.preSeed(runID, issuecomment.CategoryStatusCommentPosted, map[string]any{
		"kind":              string(issuecomment.KindStatusUpdate),
		"issue_number":      42,
		"repo":              "x/y",
		"github_comment_id": 4242,
	})

	const N = 16
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- n.NotifyStatusUpdateForRun(context.Background(), runID)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent NotifyStatusUpdateForRun: %v", err)
		}
	}

	if len(gh.calls) != 0 {
		t.Errorf("no concurrent caller should have taken the create path; got %d", len(gh.calls))
	}
	if len(gh.updateCalls) != N {
		t.Fatalf("expected %d update calls (one per caller); got %d", N, len(gh.updateCalls))
	}
	for i, upd := range gh.updateCalls {
		if upd.commentID != 4242 {
			t.Errorf("update %d targeted comment id %d; want 4242 (seeded)", i, upd.commentID)
		}
	}
}

func TestNew_NilDepsReturnsNilNotifier(t *testing.T) {
	cases := []struct {
		name string
		d    issuecomment.Deps
	}{
		{"no github", issuecomment.Deps{Runs: &fakeRuns{}, Audit: &fakeAudit{}, ExternalURL: "x"}},
		{"no runs", issuecomment.Deps{GitHub: &fakeGitHub{}, Audit: &fakeAudit{}, ExternalURL: "x"}},
		{"no audit", issuecomment.Deps{GitHub: &fakeGitHub{}, Runs: &fakeRuns{}, ExternalURL: "x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if n := issuecomment.New(tc.d); n != nil {
				t.Errorf("expected nil; got %+v", n)
			}
		})
	}
}

// TestNew_EmptyExternalURLStillConstructs pins the #1787 constructor-guard
// relaxation: with GitHub / Runs / Audit wired but ExternalURL empty, New no
// longer bails — the notifier constructs so link-less comments still post (the
// dogfood posture leaves ExternalURL unset). The nil dividing line is "no
// GitHub client", asserted by the "no github" case above.
func TestNew_EmptyExternalURLStillConstructs(t *testing.T) {
	n := issuecomment.New(issuecomment.Deps{
		GitHub: &fakeGitHub{},
		Runs:   &fakeRuns{},
		Audit:  &fakeAudit{},
		// ExternalURL deliberately empty.
	})
	if n == nil {
		t.Fatal("empty ExternalURL should still construct a notifier (#1787); got nil")
	}
}

// TestArtifactListerWired pins the accessor the server-package wiring
// test depends on (#1069): nil receiver and an unset Artifacts dep both
// report false; supplying a lister reports true. This is the contract
// that lets TestNew_WiresAnchorPlanArtifactLister assert the production
// constructor carries cfg.ArtifactRepo through to the Notifier.
func TestArtifactListerWired(t *testing.T) {
	var nilN *issuecomment.Notifier
	if nilN.ArtifactListerWired() {
		t.Error("nil receiver should report unwired")
	}

	unset := issuecomment.New(issuecomment.Deps{
		GitHub:      &fakeGitHub{},
		Runs:        &fakeRuns{},
		Audit:       &fakeAudit{},
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if unset == nil {
		t.Fatal("notifier should construct without Artifacts")
	}
	if unset.ArtifactListerWired() {
		t.Error("notifier built without Artifacts should report unwired")
	}

	wired := issuecomment.New(issuecomment.Deps{
		GitHub:      &fakeGitHub{},
		Runs:        &fakeRuns{},
		Audit:       &fakeAudit{},
		ExternalURL: "https://app.fishhawk.example.com",
		Artifacts:   &fakeArtifacts{},
	})
	if wired == nil {
		t.Fatal("notifier should construct with Artifacts")
	}
	if !wired.ArtifactListerWired() {
		t.Error("notifier built with Artifacts should report wired")
	}
}

func TestNotifySlashApprovalReply_PostsAndDoesNotDedup(t *testing.T) {
	_, _, _, n := happyDeps(t)
	gh := &fakeGitHub{}
	// Replace the inner GitHub fake by reflecting through New
	// again with a fresh notifier sharing the audit log so dedup
	// state would survive if we erroneously persisted it.
	n2 := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Audit:       &fakeAudit{},
		ExternalURL: "https://app.fishhawk.example.com",
	})
	_ = n // unused; happyDeps constructs one we don't need here

	if err := n2.NotifySlashApprovalReply(context.Background(), issuecomment.SlashApprovalReply{
		Repo: "x/y", Scope: forge.FromGitHubInstallationID(99), IssueNumber: 42, Body: "Approved by @alice.",
	}); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 call; got %d", len(gh.calls))
	}
	if gh.calls[0].body != "Approved by @alice." {
		t.Errorf("body = %q", gh.calls[0].body)
	}

	// Second call — replies are not deduped.
	if err := n2.NotifySlashApprovalReply(context.Background(), issuecomment.SlashApprovalReply{
		Repo: "x/y", Scope: forge.FromGitHubInstallationID(99), IssueNumber: 42, Body: "Cannot approve: ci_pass failing.",
	}); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 2 {
		t.Errorf("replies should not be deduped; got %d calls", len(gh.calls))
	}
}

func TestNotifySlashApprovalReply_SkipsBadParams(t *testing.T) {
	gh := &fakeGitHub{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Audit:       &fakeAudit{},
		ExternalURL: "https://app.fishhawk.example.com",
	})
	cases := []struct {
		name string
		p    issuecomment.SlashApprovalReply
	}{
		{"zero issue", issuecomment.SlashApprovalReply{Repo: "x/y", Scope: forge.FromGitHubInstallationID(99), Body: "x"}},
		{"zero scope", issuecomment.SlashApprovalReply{Repo: "x/y", IssueNumber: 1, Body: "x"}},
		{"empty body", issuecomment.SlashApprovalReply{Repo: "x/y", Scope: forge.FromGitHubInstallationID(99), IssueNumber: 1}},
		{"malformed repo", issuecomment.SlashApprovalReply{Repo: "no-slash", Scope: forge.FromGitHubInstallationID(99), IssueNumber: 1, Body: "x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := n.NotifySlashApprovalReply(context.Background(), tc.p); err != nil {
				t.Errorf("expected nil; got %v", err)
			}
		})
	}
	if len(gh.calls) != 0 {
		t.Errorf("expected 0 calls; got %d", len(gh.calls))
	}
}

func TestNotify_NilReceiver_NoOp(t *testing.T) {
	var n *issuecomment.Notifier
	if err := n.NotifyPlanReady(context.Background(), uuid.New(),
		&run.Stage{ID: uuid.New(), Type: run.StageTypePlan}, &plan.Plan{}); err != nil {
		t.Errorf("nil plan should be a no-op; got %v", err)
	}
	if err := n.NotifySlashApprovalReply(context.Background(), issuecomment.SlashApprovalReply{
		Repo: "x/y", Scope: forge.FromGitHubInstallationID(1), IssueNumber: 1, Body: "x",
	}); err != nil {
		t.Errorf("nil reply should be a no-op; got %v", err)
	}
	if err := n.NotifyRunRejected(context.Background(), "x/y", forge.FromGitHubInstallationID(1), 1, "feature_change", "plan"); err != nil {
		t.Errorf("nil run-rejected should be a no-op; got %v", err)
	}
}

// TestNotifyRunRejected_PostsExplanation covers the #599 surface: the
// run-rejected comment names the offending workflow_id + stage and
// both fixes, posts no audit row (runless; canonical record is the
// dispatcher's global-chain entry), and is not deduped.
func TestNotifyRunRejected_PostsExplanation(t *testing.T) {
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := n.NotifyRunRejected(context.Background(), "kuhlman-labs/fishhawk", forge.FromGitHubInstallationID(42), 1247,
		"feature_change", "plan"); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 comment; got %d", len(gh.calls))
	}
	call := gh.calls[0]
	if call.scope != forge.FromGitHubInstallationID(42) {
		t.Errorf("scope = %v, want scope for installation 42", call.scope)
	}
	if call.issueNumber != 1247 {
		t.Errorf("issueNumber = %d, want 1247", call.issueNumber)
	}
	for _, want := range []string{"feature_change", "plan", "FISHHAWKD_ANTHROPIC_API_KEY", "reviewers"} {
		if !strings.Contains(call.body, want) {
			t.Errorf("body missing %q:\n%s", want, call.body)
		}
	}
	// Runless surface: no notifier-level audit row (mirrors
	// NotifySlashApprovalReply).
	if len(au.appended) != 0 {
		t.Errorf("expected no audit rows; got %d", len(au.appended))
	}

	// Not deduped: a second refusal posts again.
	if err := n.NotifyRunRejected(context.Background(), "kuhlman-labs/fishhawk", forge.FromGitHubInstallationID(42), 1247,
		"feature_change", "plan"); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 2 {
		t.Errorf("run-rejected comments should not be deduped; got %d calls", len(gh.calls))
	}
}

// TestNotifyRunRejected_SkipsBadParams exercises the defensive skips:
// zero issue, zero installation, malformed repo all no-op without
// touching GitHub.
func TestNotifyRunRejected_SkipsBadParams(t *testing.T) {
	gh := &fakeGitHub{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Audit:       &fakeAudit{},
		ExternalURL: "https://app.fishhawk.example.com",
	})
	cases := []struct {
		name        string
		repo        string
		scope       forge.CredentialScope
		issueNumber int
	}{
		{"zero issue", "x/y", forge.FromGitHubInstallationID(99), 0},
		{"zero installation", "x/y", forge.CredentialScope{}, 1},
		{"malformed repo", "no-slash", forge.FromGitHubInstallationID(99), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := n.NotifyRunRejected(context.Background(), tc.repo, tc.scope,
				tc.issueNumber, "feature_change", "plan"); err != nil {
				t.Errorf("expected nil; got %v", err)
			}
		})
	}
	if len(gh.calls) != 0 {
		t.Errorf("expected 0 calls; got %d", len(gh.calls))
	}
}

// TestNotifyRunNotApplicable_PostsExplanation covers the #2361 surface: the
// run-not-applicable comment leads with the fixed header, embeds the shared
// appliesto renderer's message VERBATIM, posts no audit row (runless; canonical
// record is the dispatcher's global-chain entry), and is not deduped.
func TestNotifyRunNotApplicable_PostsExplanation(t *testing.T) {
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	const message = `workflow "feature_change" does not accept this change: its applies_to labels criterion requires one of [docs], but the change's labels is [bug]. Workflows that would accept this change: routine_change`
	if err := n.NotifyRunNotApplicable(context.Background(), "kuhlman-labs/fishhawk", forge.FromGitHubInstallationID(42), 1247,
		"feature_change", message); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 comment; got %d", len(gh.calls))
	}
	call := gh.calls[0]
	if call.scope != forge.FromGitHubInstallationID(42) {
		t.Errorf("scope = %v, want scope for installation 42", call.scope)
	}
	if call.issueNumber != 1247 {
		t.Errorf("issueNumber = %d, want 1247", call.issueNumber)
	}
	if !strings.Contains(call.body, "Fishhawk did not start a run.") {
		t.Errorf("body missing the fixed header:\n%s", call.body)
	}
	// The shared renderer's message is embedded VERBATIM so a webhook refusal
	// reads identically to an API one.
	if !strings.Contains(call.body, message) {
		t.Errorf("body must embed the shared renderer's message verbatim:\n%s", call.body)
	}
	if !strings.Contains(call.body, "feature_change") {
		t.Errorf("body must name the workflow:\n%s", call.body)
	}
	// Runless surface: no notifier-level audit row.
	if len(au.appended) != 0 {
		t.Errorf("expected no audit rows; got %d", len(au.appended))
	}

	// Not deduped: a second refusal posts again.
	if err := n.NotifyRunNotApplicable(context.Background(), "kuhlman-labs/fishhawk", forge.FromGitHubInstallationID(42), 1247,
		"feature_change", message); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 2 {
		t.Errorf("run-not-applicable comments should not be deduped; got %d calls", len(gh.calls))
	}
}

// TestNotifyRunNotApplicable_SkipsBadParams exercises the defensive skips:
// nil receiver, zero issue, zero installation, malformed repo all no-op
// without touching GitHub.
func TestNotifyRunNotApplicable_SkipsBadParams(t *testing.T) {
	// Nil receiver skips silently.
	var nilNotifier *issuecomment.Notifier
	if err := nilNotifier.NotifyRunNotApplicable(context.Background(), "x/y", forge.FromGitHubInstallationID(1), 1, "wf", "m"); err != nil {
		t.Errorf("nil receiver must skip; got %v", err)
	}

	gh := &fakeGitHub{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Audit:       &fakeAudit{},
		ExternalURL: "https://app.fishhawk.example.com",
	})
	cases := []struct {
		name        string
		repo        string
		scope       forge.CredentialScope
		issueNumber int
	}{
		{"zero issue", "x/y", forge.FromGitHubInstallationID(99), 0},
		{"zero installation", "x/y", forge.CredentialScope{}, 1},
		{"malformed repo", "no-slash", forge.FromGitHubInstallationID(99), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := n.NotifyRunNotApplicable(context.Background(), tc.repo, tc.scope,
				tc.issueNumber, "feature_change", "m"); err != nil {
				t.Errorf("expected nil; got %v", err)
			}
		})
	}
	if len(gh.calls) != 0 {
		t.Errorf("expected 0 calls; got %d", len(gh.calls))
	}
}

// TestPlanStatusFooter_MentionModePreserved is the behavior-preserving gate for
// the renderApproverIdentity mention-mode split (#1788): the status-comment
// surface (mention=true) still @-mentions a resolved GitHub login and still
// never @-mentions a raw token subject (#751/#755). The anchor's no-@ variant
// (mention=false) is covered in anchor_template_test.go.
func TestPlanStatusFooter_MentionModePreserved(t *testing.T) {
	loginPayload, _ := json.Marshal(map[string]any{
		"decision":              "approve",
		"approver_github_login": "alice",
	})
	if got := issuecomment.PlanStatusFooterForAuditPayload(loginPayload); !strings.Contains(got, "@alice") {
		t.Errorf("status footer should still @-mention a resolved login; got %q", got)
	}

	tokenPayload, _ := json.Marshal(map[string]any{
		"decision": "approve",
		"approver": "brett@local-mcp",
	})
	got := issuecomment.PlanStatusFooterForAuditPayload(tokenPayload)
	if strings.HasPrefix(strings.TrimPrefix(got, "_Status: approved by "), "@") {
		t.Errorf("status footer must not @-mention a token subject (#755); got %q", got)
	}
	if !strings.Contains(got, "`brett@local-mcp`") {
		t.Errorf("token subject should render as a code span; got %q", got)
	}
}

// --- helpers ---

func int64Ptr(v int64) *int64 { return &v }
func ptrStr(s string) *string { return &s }

// --- fakes ---

type ghCommentCall struct {
	scope       forge.CredentialScope
	repo        githubclient.RepoRef
	issueNumber int
	body        string
}

type ghUpdateCommentCall struct {
	scope     forge.CredentialScope
	repo      githubclient.RepoRef
	commentID int64
	body      string
}

type ghReviewCall struct {
	scope    forge.CredentialScope
	repo     githubclient.RepoRef
	prNumber int
	event    string
	body     string
}

type fakeGitHub struct {
	mu          sync.Mutex
	calls       []ghCommentCall
	updateCalls []ghUpdateCommentCall
	reviewCalls []ghReviewCall
	err         error
	updateErr   error
	// reviewErr, when non-nil, fails every CreateReview — proves the
	// agent-review PR-review fail-open path (a CreateReview error is swallowed
	// and never appends a dedup row).
	reviewErr error
	// failOnIssueNumber, when non-zero, fails CreateIssueComment ONLY for that
	// issue/PR number — so a PR-status-comment test can fail the PR-locus post
	// (posted to the PR number) while leaving the anchor post (posted to the
	// triggering issue number) succeeding. Used to prove PR-comment fail-open
	// independently of the anchor.
	failOnIssueNumber int
	// listComments seeds ListIssueComments' return value — the orphan
	// re-discovery fallback (#1793) matches a hidden marker against these.
	listComments []githubclient.FetchedIssueComment
	// listErr, when non-nil, fails every ListIssueComments so tests can prove
	// the list-error fail-open path (re-discovery returns 0 → degrade to create).
	listErr error
	// listCalls records each ListIssueComments call so tests can assert the
	// fallback fired (or did not) on the expected issue/PR number.
	listCalls []ghListCommentsCall
}

// ghListCommentsCall records one ListIssueComments invocation.
type ghListCommentsCall struct {
	scope  forge.CredentialScope
	repo   githubclient.RepoRef
	number int
}

// ListIssueComments returns the seeded comment thread (or listErr), recording
// the call. Backs the orphan-rediscovery fallback (#1793).
func (f *fakeGitHub) ListIssueComments(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, number int) ([]githubclient.FetchedIssueComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls = append(f.listCalls, ghListCommentsCall{scope: scope, repo: repo, number: number})
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.listComments, nil
}

func (f *fakeGitHub) CreateIssueComment(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, issueNumber int, body string) (*githubclient.IssueComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, ghCommentCall{scope: scope, repo: repo, issueNumber: issueNumber, body: body})
	if f.err != nil {
		return nil, f.err
	}
	if f.failOnIssueNumber != 0 && issueNumber == f.failOnIssueNumber {
		return nil, errors.New("fake github: create failed for issue/PR number")
	}
	// Synthesize an id deterministically from the call index so
	// status-comment tests can predict the comment id without
	// extra plumbing. The +1 keeps ids positive (1, 2, 3, …).
	id := int64(len(f.calls))
	return &githubclient.IssueComment{
		ID:      id,
		Body:    body,
		HTMLURL: fmt.Sprintf("https://github.com/%s/issues/%d#issuecomment-%d", repo.String(), issueNumber, id),
	}, nil
}

// UpdateIssueComment records the edit call alongside the existing
// create-call log. Status-comment tests assert on both surfaces.
func (f *fakeGitHub) UpdateIssueComment(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, commentID int64, body string) (*githubclient.IssueComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateCalls = append(f.updateCalls, ghUpdateCommentCall{scope: scope, repo: repo, commentID: commentID, body: body})
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	return &githubclient.IssueComment{
		ID:      commentID,
		Body:    body,
		HTMLURL: fmt.Sprintf("https://github.com/%s#issuecomment-%d", repo.String(), commentID),
	}, nil
}

// CreateReview records the advisory PR-review call. Returns a deterministic
// review id from the call index so tests can predict it.
func (f *fakeGitHub) CreateReview(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, prNumber int, params githubclient.CreateReviewParams) (*githubclient.CreateReviewResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reviewCalls = append(f.reviewCalls, ghReviewCall{
		scope: scope, repo: repo, prNumber: prNumber,
		event: params.Event, body: params.Body,
	})
	if f.reviewErr != nil {
		return nil, f.reviewErr
	}
	id := int64(len(f.reviewCalls))
	return &githubclient.CreateReviewResult{
		ID:      id,
		HTMLURL: fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", repo.String(), prNumber, id),
	}, nil
}

type fakeRuns struct {
	run.Repository
	runs   map[uuid.UUID]*run.Run
	stages map[uuid.UUID][]*run.Stage
	// decomposedChildren, when non-nil, is returned for a DecomposedFrom ListRuns
	// filter (the economics lineage rollup, #2100). Nil by default so every
	// existing test takes the single-run economics path.
	decomposedChildren []*run.Run
	// listErr, when non-nil, fails the DecomposedFrom lineage walk so a test can
	// prove the anchor-rebuild cErr fallback degrades to the single-run block
	// (#2100).
	listErr error
}

// ListRuns serves the decomposition-children lineage walk (#2100). Only the
// DecomposedFrom filter returns children; any other filter yields none.
func (f *fakeRuns) ListRuns(_ context.Context, filter run.ListRunsFilter) ([]*run.Run, error) {
	if filter.DecomposedFrom != nil {
		if f.listErr != nil {
			return nil, f.listErr
		}
		return f.decomposedChildren, nil
	}
	return nil, nil
}

func (f *fakeRuns) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	r, ok := f.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return r, nil
}

func (f *fakeRuns) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*run.Stage, error) {
	if f.stages == nil {
		return nil, nil
	}
	return f.stages[id], nil
}

type fakeAudit struct {
	audit.Repository
	mu       sync.Mutex
	appended []audit.ChainAppendParams
	preSeeds []*audit.Entry
	// appendErrOnCategory, when non-empty, makes AppendChained fail for that
	// category only — used to prove the agent-review audit-append fail-open path
	// (the review posted, but recording the dedup row failed).
	appendErrOnCategory string
}

func (f *fakeAudit) preSeed(runID uuid.UUID, category string, payload map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := json.Marshal(payload)
	r := runID
	f.preSeeds = append(f.preSeeds, &audit.Entry{
		ID: uuid.New(), Sequence: int64(len(f.preSeeds) + 1), RunID: &r, Category: category, Payload: body,
	})
}

// preSeedWithStage is the stage-scoped variant — needed for
// approval rows since the plan-status renderer reads stage_id.
func (f *fakeAudit) preSeedWithStage(runID, stageID uuid.UUID, category string, payload map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := json.Marshal(payload)
	r := runID
	s := stageID
	f.preSeeds = append(f.preSeeds, &audit.Entry{
		ID: uuid.New(), Sequence: int64(len(f.preSeeds) + 1), RunID: &r, StageID: &s, Category: category, Payload: body,
	})
}

func (f *fakeAudit) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appendErrOnCategory != "" && p.Category == f.appendErrOnCategory {
		return nil, errors.New("fake audit: append failed for category")
	}
	f.appended = append(f.appended, p)
	r := p.RunID
	return &audit.Entry{ID: uuid.New(), RunID: &r}, nil
}

// appendedToEntries projects the recorded ChainAppendParams back to
// *audit.Entry rows so the lifecycle / lookup queries can see what the
// production code wrote. Sequence is the 1-indexed position; the
// caller's slice order is the canonical chronological order.
func (f *fakeAudit) appendedToEntries() []*audit.Entry {
	out := make([]*audit.Entry, 0, len(f.appended))
	for i, p := range f.appended {
		r := p.RunID
		out = append(out, &audit.Entry{
			ID:        uuid.New(),
			Sequence:  int64(len(f.preSeeds) + i + 1),
			RunID:     &r,
			StageID:   p.StageID,
			Timestamp: p.Timestamp,
			Category:  p.Category,
			Payload:   p.Payload,
		})
	}
	return out
}

func (f *fakeAudit) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*audit.Entry{}
	for _, e := range f.preSeeds {
		if e.RunID != nil && *e.RunID == runID && e.Category == category {
			out = append(out, e)
		}
	}
	for _, e := range f.appendedToEntries() {
		if e.RunID != nil && *e.RunID == runID && e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeAudit) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*audit.Entry{}
	for _, e := range f.preSeeds {
		if e.RunID != nil && *e.RunID == runID {
			out = append(out, e)
		}
	}
	for _, e := range f.appendedToEntries() {
		if e.RunID != nil && *e.RunID == runID {
			out = append(out, e)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------
// Living-anchor cross-boundary integration (#1054).
// ---------------------------------------------------------------------

type fakeArtifacts struct {
	byStage map[uuid.UUID][]*artifact.Artifact
}

func (f *fakeArtifacts) ListForStage(_ context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	return f.byStage[stageID], nil
}

func planArtifactJSON(t *testing.T, summary string, files ...string) json.RawMessage {
	t.Helper()
	p := plan.Plan{Summary: summary}
	for _, f := range files {
		p.Scope.Files = append(p.Scope.Files, plan.ScopeFile{Path: f, Operation: plan.FileOpModify})
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestNotifyStatusUpdateForRun_ModelRecommendationAndResolved drives the
// #1013 render seam end to end: a plan artifact carrying a model_recommendation
// plus a gate model_resolved audit entry → the anchor comment shows both the
// recommendation (implement_model + rationale) and the resolved {model,
// source} block.
func TestNotifyStatusUpdateForRun_ModelRecommendationAndResolved(t *testing.T) {
	runID := uuid.New()
	planStageID := uuid.New()
	triggerRef := "issue:42"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", WorkflowID: "feature_change", State: run.StateRunning,
			TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef, InstallationID: int64Ptr(99),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateSucceeded},
		}},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	au.preSeedWithStage(runID, planStageID, "approval_submitted", map[string]any{"decision": "approve"})
	au.preSeedWithStage(runID, planStageID, "model_resolved", map[string]any{
		"model": "claude-opus-4-8", "model_source": "operator",
	})

	p := plan.Plan{
		Summary: "Resolve the model at the gate.",
		ModelRecommendation: &plan.ModelRecommendation{
			ImplementModel: "claude-sonnet-4-6", Rationale: "medium complexity", ComplexityAssessed: plan.ComplexityMedium,
		},
	}
	content, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		planStageID: {{ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, Content: content, CreatedAt: time.Unix(100, 0)}},
	}}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: au, Artifacts: arts,
		ExternalURL: "https://app.example",
		Now:         func() time.Time { return time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC) },
	})
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 create call; got %d", len(gh.calls))
	}
	body := gh.calls[0].body
	if !strings.Contains(body, "Model recommendation: `claude-sonnet-4-6` — medium complexity") {
		t.Errorf("anchor missing model recommendation:\n%s", body)
	}
	if !strings.Contains(body, "**Implement model** — `claude-opus-4-8` (source: operator)") {
		t.Errorf("anchor missing resolved model block:\n%s", body)
	}
}

// TestNotifyStatusUpdateForRun_NewArchitecturalDecision drives the E78.4 /
// #3748 anchor seam end to end: a plan artifact carrying
// new_architectural_decision is decoded by loadAnchorPlans, copied into the
// current-plan view, and rendered as the one-line declaration in the posted
// anchor comment. A plan without the field renders no such line.
func TestNotifyStatusUpdateForRun_NewArchitecturalDecision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision *plan.NewArchitecturalDecision
		wantLine bool
	}{
		{
			name: "declared",
			decision: &plan.NewArchitecturalDecision{
				Rationale:       "introduces a per-tenant trust boundary on the audit read path",
				RelatedADRs:     []string{"ADR-057"},
				DecisionSummary: "audit reads resolve through a tenant-scoped repository",
			},
			wantLine: true,
		},
		{name: "absent", decision: nil, wantLine: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			planStageID := uuid.New()
			triggerRef := "issue:42"
			repoRuns := &fakeRuns{
				runs: map[uuid.UUID]*run.Run{runID: {
					ID: runID, Repo: "x/y", WorkflowID: "feature_change", State: run.StateRunning,
					TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef, InstallationID: int64Ptr(99),
				}},
				stages: map[uuid.UUID][]*run.Stage{runID: {
					{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateSucceeded},
				}},
			}
			gh := &fakeGitHub{}
			au := &fakeAudit{}
			au.preSeedWithStage(runID, planStageID, "approval_submitted", map[string]any{"decision": "approve"})

			content, err := json.Marshal(plan.Plan{
				Summary:                  "Route audit reads through a tenant-scoped repository.",
				NewArchitecturalDecision: tc.decision,
			})
			if err != nil {
				t.Fatal(err)
			}
			arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
				planStageID: {{ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, Content: content, CreatedAt: time.Unix(100, 0)}},
			}}
			n := issuecomment.New(issuecomment.Deps{
				GitHub: gh, Runs: repoRuns, Audit: au, Artifacts: arts,
				ExternalURL: "https://app.example",
				Now:         func() time.Time { return time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC) },
			})
			if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
				t.Fatalf("NotifyStatusUpdateForRun: %v", err)
			}
			if len(gh.calls) != 1 {
				t.Fatalf("expected 1 create call; got %d", len(gh.calls))
			}
			body := gh.calls[0].body
			const line = "_New architectural decision: audit reads resolve through a tenant-scoped repository — " +
				"introduces a per-tenant trust boundary on the audit read path (related ADRs: ADR-057). " +
				"The captain decides whether it needs an ADR._"
			if got := strings.Contains(body, line); got != tc.wantLine {
				t.Errorf("anchor carries the new-architectural-decision line = %v, want %v:\n%s", got, tc.wantLine, body)
			}
			if !tc.wantLine && strings.Contains(body, "New architectural decision") {
				t.Errorf("a plan without the field must render no new-architectural-decision line:\n%s", body)
			}
		})
	}
}

// TestNotifyStatusUpdateForRun_AnchorEndToEnd drives a feature_change
// shape across the full audit-chain → anchor-projection → GitHub-I/O
// seam (#1054): a first plan version rejected (with a reason) and
// replanned, two reviewer verdicts (approve + reject), and the replanned
// plan parked at the approval gate. Through repeated
// NotifyStatusUpdateForRun calls it asserts: exactly ONE anchor comment
// (single status_comment_posted id reused + edited in place), page-class
// pings posted once each as NEW comments, reviewer verdicts visible
// inline, the CURRENT plan summary projected from the artifact store, and
// — the supersede/replan path (concern #2) — the SUPERSEDED plan
// preserved collapsed with its rejection reason.
func TestNotifyStatusUpdateForRun_AnchorEndToEnd(t *testing.T) {
	runID := uuid.New()
	planStageID := uuid.New()
	triggerRef := "issue:42"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", WorkflowID: "feature_change", State: run.StateRunning,
			TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef, InstallationID: int64Ptr(99),
		}},
		// The plan stage is parked at its approval gate (the replanned v2
		// awaiting a human) — the precondition for the plan-awaiting ping.
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval},
		}},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	// Round 1: plan v1 generated, reviewed (approve + reject), then the
	// plan gate REJECTED with an operator reason — this is what retires v1.
	au.preSeedWithStage(runID, planStageID, "plan_generated", map[string]any{"schema_version": "standard_v1"})
	au.preSeedWithStage(runID, planStageID, "plan_review_started", map[string]any{})
	au.preSeedWithStage(runID, planStageID, "plan_reviewed", map[string]any{"reviewer_model": "claude-opus-4-8", "verdict": "approve"})
	au.preSeedWithStage(runID, planStageID, "plan_reviewed", map[string]any{
		"reviewer_model": "gpt-5.5", "verdict": "reject",
		"concerns":  []map[string]any{{"severity": "high", "category": "PRIVATE_category", "note": "PRIVATE_note", "new_evidence": "PRIVATE_evidence"}},
		"free_form": "PRIVATE_free_form",
	})
	au.preSeedWithStage(runID, planStageID, "approval_submitted", map[string]any{
		"decision": "reject", "approver_github_login": "alice",
		"rejection_comment": "scoped the wrong fork",
	})
	// Round 2: replanned plan v2 generated (now awaiting approval).
	au.preSeedWithStage(runID, planStageID, "plan_generated", map[string]any{"schema_version": "standard_v1"})

	// Two plan artifacts on the stage: v1 (older, superseded) and v2
	// (newer, current). loadAnchorPlans orders by CreatedAt.
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		planStageID: {
			{ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan,
				Content: planArtifactJSON(t, "First attempt on the wrong fork", "a.go"), CreatedAt: time.Unix(100, 0)},
			{ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan,
				Content: planArtifactJSON(t, "Add the living anchor", "b.go"), CreatedAt: time.Unix(200, 0)},
		},
	}}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: au, Artifacts: arts,
		ExternalURL: "https://app.example",
		Now:         func() time.Time { return time.Date(2026, 6, 13, 12, 0, 0, 0, time.UTC) },
	})

	for i := 0; i < 3; i++ {
		if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}

	anchorCreates, pingCreates := 0, 0
	for _, c := range gh.calls {
		if strings.Contains(c.body, "PRIVATE") {
			t.Errorf("review prose in create: %s", c.body)
		}
		if strings.Contains(c.body, "Fishhawk run") {
			anchorCreates++
		} else {
			pingCreates++
		}
	}
	if anchorCreates != 1 {
		t.Errorf("expected exactly 1 anchor comment create; got %d", anchorCreates)
	}
	// Page-class events in the chain: the plan gate awaiting approval fires
	// its ping (v2 awaiting a human). The round-1 reviewer reject is
	// RESOLVED by the later approval_submitted (the operator arbitrated the
	// gate) so firePings records its dedup row but skips the stale page
	// (#1786) — leaving exactly 1 ping create.
	if pingCreates != 1 {
		t.Errorf("expected 1 page-class ping (plan awaiting; reviewer reject resolved by later approval); got %d", pingCreates)
	}
	if len(gh.updateCalls) < 2 {
		t.Errorf("expected the anchor to edit in place on later transitions; got %d edits", len(gh.updateCalls))
	}

	for _, c := range gh.updateCalls {
		if strings.Contains(c.body, "PRIVATE") || !strings.Contains(c.body, "scoped the wrong fork") || !strings.Contains(c.body, "Plan Reviewer (gpt-5.5): reject (1 high)") {
			t.Errorf("historical edit must preserve the operator reason and review counts only: %s", c.body)
		}
	}
	body := gh.updateCalls[len(gh.updateCalls)-1].body
	if !strings.Contains(body, "Plan Reviewer (claude-opus-4-8): approve") || !strings.Contains(body, "Plan Reviewer (gpt-5.5): reject (1 high)") {
		t.Errorf("anchor missing inline reviewer verdicts:\n%s", body)
	}
	if !strings.Contains(body, "Add the living anchor") {
		t.Errorf("anchor missing CURRENT plan summary projected from artifact store:\n%s", body)
	}
	// Supersede/replan seam (concern #2): the older plan is preserved
	// collapsed, labeled superseded, WITH its rejection reason.
	if !strings.Contains(body, "Superseded plan") || !strings.Contains(body, "First attempt on the wrong fork") {
		t.Errorf("anchor missing superseded plan section:\n%s", body)
	}
	if !strings.Contains(body, "scoped the wrong fork") {
		t.Errorf("superseded plan missing its rejection reason:\n%s", body)
	}
}

// ---------------------------------------------------------------------
// Plan-stage persistence -> issue-echo policy, end to end (E45.41 / #3346).
//
// Each fixture below sets a run row's cached WorkflowSpec to a minimal
// workflow-v2 document whose feature_change plan stage declares a
// specific persistence block, then drives NotifyStatusUpdateForRun and
// asserts on the POSTED anchor body — proving the spec bytes -> spec
// parse -> notifier policy -> anchor render -> IssueCommenter chain end
// to end, not just the pure resolver in package spec.
// ---------------------------------------------------------------------

// persistenceDeclaredUpdateOnChange declares originating_issue/
// rendered_comment WITH update_on_change:true — today's default shape,
// matching every shipped preset and .fishhawk/workflows.yaml.
const persistenceDeclaredUpdateOnChange = `            persistence:
              - target: originating_issue
                mode: rendered_comment
                update_on_change: true
              - target: fishhawk_audit_log
                mode: canonical`

// persistenceDeclaredOmittedFlag declares the same originating_issue/
// rendered_comment entry but OMITS update_on_change — the one-shot case.
const persistenceDeclaredOmittedFlag = `            persistence:
              - target: originating_issue
                mode: rendered_comment
              - target: fishhawk_audit_log
                mode: canonical`

// persistenceAuditLogOnly declares ONLY fishhawk_audit_log/canonical — no
// originating_issue entry at all, so IssueEchoPolicyFor resolves
// !Declared and the anchor suppresses the plan section.
const persistenceAuditLogOnly = `            persistence:
              - target: fishhawk_audit_log
                mode: canonical`

// specWithPlanPersistence builds a minimal workflow-v2 document whose
// feature_change plan stage carries the given persistence YAML block
// (one of the consts above, indented to align under `produces:`).
func specWithPlanPersistence(persistence string) []byte {
	return []byte(fmt.Sprintf(`version: "2"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
%s
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`, persistence))
}

// specOtherWorkflowNoFeatureChange is a parseable workflow-v2 document that
// declares no `feature_change` workflow at all — the workflow-id-absent
// fail-open fixture (test (e) below). The run row's WorkflowID stays
// "feature_change" so the lookup genuinely misses.
const specOtherWorkflowNoFeatureChange = `version: "2"
workflows:
  other_workflow:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

// specUnparseableBytes is not valid YAML — the unparseable-spec fail-open
// fixture (test (d) below).
var specUnparseableBytes = []byte("not: [valid: yaml")

// planEchoPolicyFixture wires a Notifier against an issue-triggered run
// (runID) whose plan stage carries TWO plan artifacts (older "First plan
// version" then newer "Second plan version") and the given cached
// WorkflowSpec bytes (nil for the legacy/no-spec fail-open shape). runID
// is caller-supplied (rather than freshly generated) so the two
// fail-open comparison tests below can drive two independently-faked
// notifiers against the IDENTICAL run id and diff their rendered bodies
// byte for byte — every render surface that embeds the run id (header,
// marker, deep link) then matches by construction, isolating the diff to
// whatever the policy resolution actually changed. Returns the notifier
// and the fakes so each test can drive NotifyStatusUpdateForRun and
// assert on the posted body.
func planEchoPolicyFixture(t *testing.T, runID uuid.UUID, workflowSpec []byte) (*issuecomment.Notifier, *fakeGitHub) {
	t.Helper()
	planStageID := uuid.New()
	triggerRef := "issue:42"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", WorkflowID: "feature_change", State: run.StateRunning,
			TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef, InstallationID: int64Ptr(99),
			WorkflowSpec: workflowSpec,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval},
		}},
	}
	arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		planStageID: {
			{ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan,
				Content: planArtifactJSON(t, "First plan version", "a.go"), CreatedAt: time.Unix(100, 0)},
			{ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan,
				Content: planArtifactJSON(t, "Second plan version", "b.go"), CreatedAt: time.Unix(200, 0)},
		},
	}}
	gh := &fakeGitHub{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: &fakeAudit{}, Artifacts: arts,
		ExternalURL: "https://app.example",
		Now:         func() time.Time { return time.Date(2026, 6, 13, 12, 0, 0, 0, time.UTC) },
	})
	if n == nil {
		t.Fatal("notifier nil")
	}
	return n, gh
}

// TestNotifyStatusUpdateForRun_PlanEchoPolicy_DeclaredUpdateOnChange is case
// (a): declared + update_on_change:true, two plan artifacts -> the body
// carries the NEWER summary as current and the older under superseded.
func TestNotifyStatusUpdateForRun_PlanEchoPolicy_DeclaredUpdateOnChange(t *testing.T) {
	runID := uuid.New()
	n, gh := planEchoPolicyFixture(t, runID, specWithPlanPersistence(persistenceDeclaredUpdateOnChange))
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) == 0 {
		t.Fatal("expected an anchor comment to post")
	}
	body := gh.calls[0].body
	if !strings.Contains(body, "Second plan version") {
		t.Errorf("expected the NEWER plan as current:\n%s", body)
	}
	if !strings.Contains(body, "Superseded plan") || !strings.Contains(body, "First plan version") {
		t.Errorf("expected the older plan superseded:\n%s", body)
	}
	if strings.Contains(body, "Not echoed to this issue") {
		t.Errorf("declared policy must not suppress the plan section:\n%s", body)
	}
}

// TestNotifyStatusUpdateForRun_PlanEchoPolicy_DeclaredOmittedFlag is case
// (b): declared, update_on_change omitted, two artifacts -> the body
// carries the OLDER summary as current (the one-shot pin — binding
// condition 1: confirm the actual sort direction of the collected anchor
// views before indexing), no superseded section, and the
// unpublished-revisions note naming "1 time(s)".
func TestNotifyStatusUpdateForRun_PlanEchoPolicy_DeclaredOmittedFlag(t *testing.T) {
	runID := uuid.New()
	n, gh := planEchoPolicyFixture(t, runID, specWithPlanPersistence(persistenceDeclaredOmittedFlag))
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) == 0 {
		t.Fatal("expected an anchor comment to post")
	}
	body := gh.calls[0].body
	if !strings.Contains(body, "First plan version") {
		t.Errorf("expected the OLDER (first-published) plan as current under the one-shot pin:\n%s", body)
	}
	if strings.Contains(body, "Second plan version") {
		t.Errorf("the newer, never-republished revision must not appear as current or superseded:\n%s", body)
	}
	if strings.Contains(body, "Superseded plan") {
		t.Errorf("the one-shot pin carries no superseded section:\n%s", body)
	}
	if !strings.Contains(body, "revised 1 time(s)") {
		t.Errorf("expected the unpublished-revisions note naming 1 time(s):\n%s", body)
	}
}

// TestNotifyStatusUpdateForRun_PlanEchoPolicy_Undeclared is case (c): the
// plan stage declares only fishhawk_audit_log persistence -> the body
// carries the not-echoed pointer line and NEITHER a plan summary NOR a
// Plan details block.
func TestNotifyStatusUpdateForRun_PlanEchoPolicy_Undeclared(t *testing.T) {
	runID := uuid.New()
	n, gh := planEchoPolicyFixture(t, runID, specWithPlanPersistence(persistenceAuditLogOnly))
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) == 0 {
		t.Fatal("expected an anchor comment to post")
	}
	body := gh.calls[0].body
	if !strings.Contains(body, "Not echoed to this issue") {
		t.Errorf("expected the not-echoed pointer line:\n%s", body)
	}
	if strings.Contains(body, "First plan version") || strings.Contains(body, "Second plan version") {
		t.Errorf("undeclared policy must render no plan summary:\n%s", body)
	}
	if strings.Contains(body, "Plan details") {
		t.Errorf("undeclared policy must render no Plan details block:\n%s", body)
	}
}

// TestNotifyStatusUpdateForRun_PlanEchoPolicy_UnparseableSpecFailsOpen is
// case (d): a cached WorkflowSpec that isn't valid YAML fails open to the
// SAME unconditional-projection shape as the legacy nil-spec fixtures —
// asserted here by diffing the two bodies byte for byte.
func TestNotifyStatusUpdateForRun_PlanEchoPolicy_UnparseableSpecFailsOpen(t *testing.T) {
	runID := uuid.New()
	legacyN, legacyGH := planEchoPolicyFixture(t, runID, nil)
	if err := legacyN.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("legacy NotifyStatusUpdateForRun: %v", err)
	}
	unparseableN, unparseableGH := planEchoPolicyFixture(t, runID, specUnparseableBytes)
	if err := unparseableN.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("unparseable-spec NotifyStatusUpdateForRun: %v", err)
	}
	if len(legacyGH.calls) == 0 || len(unparseableGH.calls) == 0 {
		t.Fatal("expected both fixtures to post an anchor comment")
	}
	if legacyGH.calls[0].body != unparseableGH.calls[0].body {
		t.Errorf("unparseable-spec body diverged from the legacy nil-spec fail-open shape:\nlegacy:\n%s\nunparseable:\n%s",
			legacyGH.calls[0].body, unparseableGH.calls[0].body)
	}
}

// TestNotifyStatusUpdateForRun_PlanEchoPolicy_WorkflowIDMissingFailsOpen is
// case (e): the cached spec parses cleanly but carries no workflow keyed by
// the run's WorkflowID -> the same fail-open shape as (d) and the legacy
// nil-spec fixtures.
func TestNotifyStatusUpdateForRun_PlanEchoPolicy_WorkflowIDMissingFailsOpen(t *testing.T) {
	runID := uuid.New()
	legacyN, legacyGH := planEchoPolicyFixture(t, runID, nil)
	if err := legacyN.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("legacy NotifyStatusUpdateForRun: %v", err)
	}
	missingN, missingGH := planEchoPolicyFixture(t, runID, []byte(specOtherWorkflowNoFeatureChange))
	if err := missingN.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("workflow-id-missing NotifyStatusUpdateForRun: %v", err)
	}
	if len(legacyGH.calls) == 0 || len(missingGH.calls) == 0 {
		t.Fatal("expected both fixtures to post an anchor comment")
	}
	if legacyGH.calls[0].body != missingGH.calls[0].body {
		t.Errorf("workflow-id-missing body diverged from the legacy nil-spec fail-open shape:\nlegacy:\n%s\nmissing:\n%s",
			legacyGH.calls[0].body, missingGH.calls[0].body)
	}
}

// econEntry is a small audit-chain entry builder for the BuildRunEconomics
// fold test: category + ascending sequence + timestamp + optional payload.
func econEntry(seq int64, category string, ts int64, payload map[string]any) *audit.Entry {
	var raw json.RawMessage
	if payload != nil {
		raw, _ = json.Marshal(payload)
	}
	return &audit.Entry{Sequence: seq, Category: category, Timestamp: time.Unix(ts, 0).UTC(), Payload: raw}
}

// TestBuildRunEconomics_FoldsChain exercises the notifier's fold (#1702): a
// seeded chain with cost_recorded ledger rows and all three gate boundaries
// produces the cost / cache / latency rollups, with the authoritative run
// total (CostUSDTotal) as the cost total and the audit-timestamp deltas as the
// gate waits. Also asserts the rendered block reconciles.
func TestBuildRunEconomics_FoldsChain(t *testing.T) {
	runRow := &run.Run{
		ID:           uuid.New(),
		CreatedAt:    time.Unix(100, 0).UTC(),
		CostUSDTotal: 0.40,
	}
	entries := []*audit.Entry{
		econEntry(1, "plan_generated", 100, nil),
		econEntry(2, "approval_submitted", 2800, map[string]any{"decision": "approve"}), // plan approval = 2700
		econEntry(3, "cost_recorded", 2900, map[string]any{
			"usd": 0.30, "source": "", "model": "claude-opus-4-8",
			"input_tokens": 500, "output_tokens": 100,
			"cache_read_input_tokens": 1000, "cache_write_input_tokens": 200,
		}),
		econEntry(4, "implement_reviewed", 5000, nil),
		econEntry(5, "acceptance_dispatched", 6800, nil), // implement_review_to_dispatch = 1800
		econEntry(6, drive.Category, 7000, map[string]any{"rule": string(drive.RuleChecksGreenAwaitingMerge)}),
		econEntry(7, "cost_recorded", 7100, map[string]any{"usd": 0.10, "source": "plan_review", "model": "claude-opus-4-8"}),
		econEntry(8, "pr_merged", 7900, nil), // checks_green_to_merge = 900; wall clock = 7800
	}

	econ := issuecomment.BuildRunEconomics(runRow, entries, nil)
	if econ == nil {
		t.Fatal("BuildRunEconomics returned nil")
	}

	// Cost: authoritative total + per-stage breakdown.
	if econ.Cost.TotalUSD != 0.40 {
		t.Errorf("cost total = %v, want the authoritative 0.40", econ.Cost.TotalUSD)
	}
	stageCost := map[string]float64{}
	for _, st := range econ.Cost.Stages {
		stageCost[st.Source] = st.CostUSD
	}
	if stageCost["agent"] != 0.30 || stageCost["plan_review"] != 0.10 {
		t.Errorf("per-stage cost = %+v, want agent 0.30 + plan_review 0.10", stageCost)
	}

	// Cache: tokens folded, net savings surfaced.
	if econ.Cache.CacheReadTokens != 1000 || econ.Cache.CacheWriteTokens != 200 {
		t.Errorf("cache tokens = read %d / write %d, want 1000 / 200", econ.Cache.CacheReadTokens, econ.Cache.CacheWriteTokens)
	}

	// Latency: three gate waits equal to the audit-timestamp deltas.
	waits := map[string]float64{}
	for _, g := range econ.Latency.Gates {
		waits[g.Gate] = g.WaitSeconds
	}
	if waits[latency.GatePlanApproval] != 2700 {
		t.Errorf("plan approval wait = %v, want 2700", waits[latency.GatePlanApproval])
	}
	if waits[latency.GateImplementReviewToDispatch] != 1800 {
		t.Errorf("implement→dispatch wait = %v, want 1800", waits[latency.GateImplementReviewToDispatch])
	}
	if waits[latency.GateChecksGreenToMerge] != 900 {
		t.Errorf("checks-green→merge wait = %v, want 900", waits[latency.GateChecksGreenToMerge])
	}
	if econ.Latency.WallClockSeconds != 7800 {
		t.Errorf("wall clock = %v, want 7800 (pr_merged - created)", econ.Latency.WallClockSeconds)
	}

	block := issuecomment.RenderEconomicsBlock(*econ)
	for _, want := range []string{"**Total cost**: $0.40", "plan approval: 45m", "**Wall clock**: 2h 10m"} {
		if !strings.Contains(block, want) {
			t.Errorf("rendered block missing %q:\n%s", want, block)
		}
	}
}

// TestBuildRunEconomics_EmptyChainRendersNothing is the defensive branch: a
// run with no cost and no gate boundaries yields an all-zero rollup whose
// rendered block is empty (dropped from the anchor).
func TestBuildRunEconomics_EmptyChainRendersNothing(t *testing.T) {
	runRow := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(100, 0).UTC()}
	econ := issuecomment.BuildRunEconomics(runRow, []*audit.Entry{
		econEntry(1, "stage_dispatched", 200, nil),
	}, nil)
	if got := issuecomment.RenderEconomicsBlock(*econ); got != "" {
		t.Errorf("empty-signal chain should render an empty block; got %q", got)
	}
}

// TestBuildRunEconomics_MalformedCostSkipped is the unparsable-payload branch:
// a cost_recorded entry with an invalid payload is skipped, not fatal — the
// valid entries still fold and the rollup is unaffected.
func TestBuildRunEconomics_MalformedCostSkipped(t *testing.T) {
	runRow := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(100, 0).UTC(), CostUSDTotal: 0.25}
	entries := []*audit.Entry{
		{Sequence: 1, Category: "cost_recorded", Timestamp: time.Unix(150, 0).UTC(), Payload: json.RawMessage(`{not valid json`)},
		econEntry(2, "cost_recorded", 200, map[string]any{"usd": 0.25, "source": "agent", "model": "claude-opus-4-8"}),
	}
	econ := issuecomment.BuildRunEconomics(runRow, entries, nil)
	// The single valid entry is the only stage; the malformed one contributed nothing.
	if len(econ.Cost.Stages) != 1 || econ.Cost.Stages[0].Source != "agent" {
		t.Fatalf("malformed cost entry must be skipped, valid one kept: %+v", econ.Cost.Stages)
	}
	if econ.Cost.Stages[0].CostUSD != 0.25 {
		t.Errorf("agent stage cost = %v, want 0.25", econ.Cost.Stages[0].CostUSD)
	}
}

// TestBuildRunEconomics_SynthesizesCIGreenGate exercises the run_auto_advanced
// → ci_green boundary synthesis: a checks-green auto-advance paired with a
// following pr_merged yields the checks_green_to_merge gate, while a
// non-matching run_auto_advanced rule synthesizes no boundary.
func TestBuildRunEconomics_SynthesizesCIGreenGate(t *testing.T) {
	runRow := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(100, 0).UTC(), CostUSDTotal: 0.10}
	entries := []*audit.Entry{
		econEntry(1, "cost_recorded", 150, map[string]any{"usd": 0.10, "source": "agent"}),
		econEntry(2, drive.Category, 7000, map[string]any{"rule": string(drive.RuleChecksGreenAwaitingMerge)}),
		econEntry(3, "pr_merged", 7900, nil), // checks_green_to_merge = 900
		econEntry(4, drive.Category, 7950, map[string]any{"rule": "some_other_rule"}),
	}
	econ := issuecomment.BuildRunEconomics(runRow, entries, nil)
	var checksGreen float64 = -1
	for _, g := range econ.Latency.Gates {
		if g.Gate == latency.GateChecksGreenToMerge {
			checksGreen = g.WaitSeconds
		}
	}
	if checksGreen != 900 {
		t.Errorf("checks_green_to_merge wait = %v, want 900 (synthesized from run_auto_advanced)", checksGreen)
	}
}

// econIntPtr returns a pointer to i for the nullable SliceIndex field.
func econIntPtr(i int) *int { return &i }

// costChildEntry builds a single-entry cost_recorded ledger for a slice child
// fixture at the given timestamp with the given cost + cache tokens.
func costChildEntry(seq int64, ts int64, source string, usd float64, cacheRead, cacheWrite int) []*audit.Entry {
	return []*audit.Entry{econEntry(seq, "cost_recorded", ts, map[string]any{
		"usd": usd, "source": source, "model": "claude-opus-4-8",
		"input_tokens": 100, "output_tokens": 50,
		"cache_read_input_tokens": cacheRead, "cache_write_input_tokens": cacheWrite,
	})}
}

// TestBuildRunEconomics_RollsUpLineage is the core rollup behavior (#2100): a
// decomposed parent's displayed total = parent.CostUSDTotal + Σ child.Run
// .CostUSDTotal, each child's cache tokens fold in (net savings differs from the
// parent-only value), the wall-clock end bound extends past a child's later
// entry, and PerRun names the parent + each slice with its rolled cost.
func TestBuildRunEconomics_RollsUpLineage(t *testing.T) {
	parentID := uuid.New()
	runRow := &run.Run{ID: parentID, CreatedAt: time.Unix(100, 0).UTC(), CostUSDTotal: 9.29}
	parentEntries := []*audit.Entry{
		econEntry(1, "cost_recorded", 200, map[string]any{"usd": 9.29, "source": "agent", "model": "claude-opus-4-8",
			"cache_read_input_tokens": 500, "cache_write_input_tokens": 100}),
	}
	child0 := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(150, 0).UTC(), CostUSDTotal: 40.00, SliceIndex: econIntPtr(0)}
	child1 := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(160, 0).UTC(), CostUSDTotal: 44.54, SliceIndex: econIntPtr(1)}
	children := []issuecomment.ChildRunEconomics{
		{Run: child0, Entries: costChildEntry(1, 5000, "agent", 40.00, 3000, 400)},
		{Run: child1, Entries: costChildEntry(1, 9000, "agent", 44.54, 2000, 300)}, // ts 9000 > parent max 200
	}

	econ := issuecomment.BuildRunEconomics(runRow, parentEntries, children)

	// (a) Displayed total = parent + Σ children.
	const wantTotal = 9.29 + 40.00 + 44.54
	if math.Abs(econ.Cost.TotalUSD-wantTotal) > 1e-9 {
		t.Errorf("rolled total = %v, want %v (parent + both slices)", econ.Cost.TotalUSD, wantTotal)
	}

	// (b) Cache folds the children's token splits — net savings differs from the
	// parent-only fold.
	parentOnly := issuecomment.BuildRunEconomics(runRow, parentEntries, nil)
	if econ.Cache.CacheReadTokens <= parentOnly.Cache.CacheReadTokens {
		t.Errorf("folded cache read tokens %d should exceed parent-only %d", econ.Cache.CacheReadTokens, parentOnly.Cache.CacheReadTokens)
	}
	if econ.Cache.NetSavingsUSD == parentOnly.Cache.NetSavingsUSD {
		t.Errorf("folded net savings %v should differ from parent-only %v", econ.Cache.NetSavingsUSD, parentOnly.Cache.NetSavingsUSD)
	}

	// (c) Wall clock extends to the latest child entry (ts 9000 - created 100).
	if econ.Latency.WallClockSeconds != 8900 {
		t.Errorf("wall clock = %v, want 8900 (extended by child entry)", econ.Latency.WallClockSeconds)
	}

	// (d) PerRun names parent + each slice with its rolled cost.
	if len(econ.PerRun) != 3 {
		t.Fatalf("PerRun = %d rows, want 3 (parent + 2 slices): %+v", len(econ.PerRun), econ.PerRun)
	}
	if econ.PerRun[0].Label != "parent" || econ.PerRun[0].CostUSD != 9.29 {
		t.Errorf("PerRun[0] = %+v, want parent $9.29", econ.PerRun[0])
	}
	if econ.PerRun[1].Label != "slice 1" || econ.PerRun[1].CostUSD != 40.00 {
		t.Errorf("PerRun[1] = %+v, want slice 1 $40.00", econ.PerRun[1])
	}
	if econ.PerRun[2].Label != "slice 2" || econ.PerRun[2].CostUSD != 44.54 {
		t.Errorf("PerRun[2] = %+v, want slice 2 $44.54", econ.PerRun[2])
	}

	// Rendered block reflects the rolled total + the per-run breakdown.
	block := issuecomment.RenderEconomicsBlock(*econ)
	for _, want := range []string{"**Total cost**: $93.83", "- **By run**:", "slice 1 (", "slice 2 ("} {
		if !strings.Contains(block, want) {
			t.Errorf("rendered block missing %q:\n%s", want, block)
		}
	}
}

// TestBuildRunEconomics_ChildAuditFailureStillCounts pins binding condition 1:
// a child whose cost_recorded audit read failed (nil Entries) STILL appears in
// the displayed total AND the per-run breakdown with its run-row CostUSDTotal;
// ONLY its cache contribution is omitted. The two child data sources are
// separated so an audit-read failure never drops a child.
func TestBuildRunEconomics_ChildAuditFailureStillCounts(t *testing.T) {
	runRow := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(100, 0).UTC(), CostUSDTotal: 9.29}
	parentEntries := []*audit.Entry{
		econEntry(1, "cost_recorded", 200, map[string]any{"usd": 9.29, "source": "agent", "model": "claude-opus-4-8"}),
	}
	okChild := &run.Run{ID: uuid.New(), CostUSDTotal: 40.00, SliceIndex: econIntPtr(0)}
	failedChild := &run.Run{ID: uuid.New(), CostUSDTotal: 44.54, SliceIndex: econIntPtr(1)}
	children := []issuecomment.ChildRunEconomics{
		{Run: okChild, Entries: costChildEntry(1, 5000, "agent", 40.00, 3000, 400)},
		{Run: failedChild, Entries: nil}, // audit read failed -> nil entries
	}

	econ := issuecomment.BuildRunEconomics(runRow, parentEntries, children)

	// Total still includes the failed child's run-row cost.
	const wantTotal = 9.29 + 40.00 + 44.54
	if math.Abs(econ.Cost.TotalUSD-wantTotal) > 1e-9 {
		t.Errorf("total = %v, want %v — a per-child audit failure must not drop the child from the total", econ.Cost.TotalUSD, wantTotal)
	}
	// The failed child still names a per-run row with its cost.
	var sawFailed bool
	for _, pr := range econ.PerRun {
		if pr.RunID == failedChild.ID.String() {
			sawFailed = true
			if pr.CostUSD != 44.54 || pr.Label != "slice 2" {
				t.Errorf("failed child row = %+v, want slice 2 $44.54", pr)
			}
		}
	}
	if !sawFailed {
		t.Error("failed-audit child missing from the per-run breakdown; condition 1 requires it be named")
	}
	// Only the OK child's cache tokens folded — the failed child contributed none.
	if econ.Cache.CacheReadTokens != 3000 || econ.Cache.CacheWriteTokens != 400 {
		t.Errorf("cache tokens = read %d / write %d, want only the OK child's 3000 / 400", econ.Cache.CacheReadTokens, econ.Cache.CacheWriteTokens)
	}
}

// TestBuildRunEconomics_AllZeroLineageSuppressed pins binding condition 3: an
// all-zero-cost lineage (parent + children all CostUSDTotal 0, no cost/stage/
// gate/cache entries) still suppresses the block via economicsEmpty exactly as
// an undecomposed empty run does — a populated PerRun does NOT force the block.
func TestBuildRunEconomics_AllZeroLineageSuppressed(t *testing.T) {
	runRow := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(100, 0).UTC(), CostUSDTotal: 0}
	children := []issuecomment.ChildRunEconomics{
		{Run: &run.Run{ID: uuid.New(), CostUSDTotal: 0, SliceIndex: econIntPtr(0)}},
		{Run: &run.Run{ID: uuid.New(), CostUSDTotal: 0, SliceIndex: econIntPtr(1)}},
	}
	econ := issuecomment.BuildRunEconomics(runRow, nil, children)
	if got := issuecomment.RenderEconomicsBlock(*econ); got != "" {
		t.Errorf("all-zero lineage should render an empty block (byte-identical to today); got %q", got)
	}
}

// TestBuildRunEconomics_ChildLabelFallsBackToShortID pins the childRunLabel
// fallback: a child missing its SliceIndex is labeled "slice <short id>" rather
// than left unlabeled, and still counts toward the total.
func TestBuildRunEconomics_ChildLabelFallsBackToShortID(t *testing.T) {
	runRow := &run.Run{ID: uuid.New(), CreatedAt: time.Unix(100, 0).UTC(), CostUSDTotal: 1.00}
	child := &run.Run{ID: uuid.New(), CostUSDTotal: 2.00} // no SliceIndex
	econ := issuecomment.BuildRunEconomics(runRow, nil, []issuecomment.ChildRunEconomics{{Run: child}})
	if econ.Cost.TotalUSD != 3.00 {
		t.Errorf("total = %v, want 3.00", econ.Cost.TotalUSD)
	}
	if len(econ.PerRun) != 2 {
		t.Fatalf("PerRun = %d rows, want 2", len(econ.PerRun))
	}
	want := "slice " + child.ID.String()[:8]
	if econ.PerRun[1].Label != want {
		t.Errorf("fallback label = %q, want %q", econ.PerRun[1].Label, want)
	}
}

// lineageRuns is a minimal run.Repository for the LoadChildRunEconomics tests:
// ListRuns returns the seeded decomposition children ONLY for a DecomposedFrom
// filter — proving the walk uses the decomposition lineage field, not
// ParentRunID (binding condition 2 / #1751) — and records the filter it saw.
type lineageRuns struct {
	run.Repository
	children       []*run.Run
	listErr        error
	lastFilter     run.ListRunsFilter
	sawParentRunID bool
}

func (r *lineageRuns) ListRuns(_ context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	r.lastFilter = f
	if f.ParentRunID != nil {
		r.sawParentRunID = true
	}
	if r.listErr != nil {
		return nil, r.listErr
	}
	if f.DecomposedFrom == nil {
		return nil, nil
	}
	return r.children, nil
}

// lineageAudit serves per-run cost_recorded entries and can fail the read for
// one specific run id (the per-child audit-failure path, binding condition 1).
type lineageAudit struct {
	audit.Repository
	byRun   map[uuid.UUID][]*audit.Entry
	failFor map[uuid.UUID]bool
}

func (a *lineageAudit) ListForRunByCategory(_ context.Context, runID uuid.UUID, _ string) ([]*audit.Entry, error) {
	if a.failFor[runID] {
		return nil, errors.New("lineageAudit: audit read failed")
	}
	return a.byRun[runID], nil
}

// TestLoadChildRunEconomics covers the loader's branches: a childless parent
// returns empty; the walk filters by DecomposedFrom (NOT ParentRunID); a child
// whose audit read errors is KEPT with nil entries (condition 1); and a
// failure to enumerate the children propagates so the caller can fall back.
func TestLoadChildRunEconomics(t *testing.T) {
	ctx := context.Background()
	parentID := uuid.New()

	t.Run("childless parent returns empty", func(t *testing.T) {
		runs := &lineageRuns{children: nil}
		au := &lineageAudit{}
		got, err := issuecomment.LoadChildRunEconomics(ctx, runs, au, parentID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("childless parent should yield no children; got %+v", got)
		}
		// The walk used the decomposition lineage field, not ParentRunID.
		if runs.lastFilter.DecomposedFrom == nil || *runs.lastFilter.DecomposedFrom != parentID {
			t.Errorf("expected DecomposedFrom=%v filter; got %+v", parentID, runs.lastFilter)
		}
		if runs.sawParentRunID {
			t.Error("loader must NOT filter by ParentRunID (conflates recovery lineage, #1751)")
		}
	})

	t.Run("per-child audit failure keeps the child with nil entries", func(t *testing.T) {
		okChild := &run.Run{ID: uuid.New(), CostUSDTotal: 40.00, SliceIndex: econIntPtr(0)}
		failChild := &run.Run{ID: uuid.New(), CostUSDTotal: 44.54, SliceIndex: econIntPtr(1)}
		runs := &lineageRuns{children: []*run.Run{okChild, failChild}}
		au := &lineageAudit{
			byRun:   map[uuid.UUID][]*audit.Entry{okChild.ID: costChildEntry(1, 5000, "agent", 40.00, 100, 10)},
			failFor: map[uuid.UUID]bool{failChild.ID: true},
		}
		got, err := issuecomment.LoadChildRunEconomics(ctx, runs, au, parentID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("both children must be present; got %d", len(got))
		}
		byID := map[uuid.UUID]issuecomment.ChildRunEconomics{}
		for _, ch := range got {
			byID[ch.Run.ID] = ch
		}
		if got := byID[okChild.ID]; len(got.Entries) != 1 {
			t.Errorf("ok child should carry its 1 ledger entry; got %d", len(got.Entries))
		}
		if got := byID[failChild.ID]; got.Run == nil || got.Entries != nil {
			t.Errorf("failed-audit child must be kept with nil entries; got %+v", got)
		}
	})

	t.Run("enumerate failure propagates", func(t *testing.T) {
		runs := &lineageRuns{listErr: errors.New("boom")}
		au := &lineageAudit{}
		got, err := issuecomment.LoadChildRunEconomics(ctx, runs, au, parentID)
		if err == nil {
			t.Fatal("expected an error when the children ListRuns fails")
		}
		if got != nil {
			t.Errorf("a failed enumeration should return nil children; got %+v", got)
		}
	})
}

// ---------------------------------------------------------------------
// Sticky PR status comment cross-boundary integration (E42.1 / #1784).
// ---------------------------------------------------------------------

// prStatusDeps wires a Notifier against an issue-triggered run that OWNS a PR
// (non-empty pull_request_url) with an acceptance stage and an artifact lister,
// so NotifyStatusUpdateForRun maintains both the issue anchor and the PR status
// comment. The returned run pointer is mutable so a test can change state
// between rebuilds. PR number = 7, issue number = 42.
func prStatusDeps(t *testing.T) (runID, acceptanceStageID uuid.UUID, runRow *run.Run, gh *fakeGitHub, au *fakeAudit, arts *fakeArtifacts, n *issuecomment.Notifier) {
	t.Helper()
	runID = uuid.New()
	acceptanceStageID = uuid.New()
	triggerRef := "issue:42"
	prURL := "https://github.com/x/y/pull/7"
	runRow = &run.Run{
		ID: runID, Repo: "x/y", WorkflowID: "feature_change",
		TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef,
		InstallationID: int64Ptr(99), State: run.StateRunning,
		PullRequestURL: &prURL,
	}
	stages := []*run.Stage{
		{ID: uuid.New(), RunID: runID, Sequence: 1, Type: run.StageTypeImplement, State: run.StageStateSucceeded},
		{ID: acceptanceStageID, RunID: runID, Sequence: 2, Type: run.StageTypeAcceptance, State: run.StageStateSucceeded},
	}
	repoRuns := &fakeRuns{
		runs:   map[uuid.UUID]*run.Run{runID: runRow},
		stages: map[uuid.UUID][]*run.Stage{runID: stages},
	}
	gh = &fakeGitHub{}
	au = &fakeAudit{}
	arts = &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{}}
	n = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: au, Artifacts: arts,
		ExternalURL: "https://app.example",
		Now:         func() time.Time { return time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC) },
	})
	if n == nil {
		t.Fatal("notifier nil")
	}
	return runID, acceptanceStageID, runRow, gh, au, arts, n
}

func prCreateCount(gh *fakeGitHub, issueNumber int) int {
	gh.mu.Lock()
	defer gh.mu.Unlock()
	c := 0
	for _, call := range gh.calls {
		if call.issueNumber == issueNumber {
			c++
		}
	}
	return c
}

func prUpdateCount(gh *fakeGitHub, commentID int64) int {
	gh.mu.Lock()
	defer gh.mu.Unlock()
	c := 0
	for _, call := range gh.updateCalls {
		if call.commentID == commentID {
			c++
		}
	}
	return c
}

func prStatusAuditCount(au *fakeAudit) int {
	c := 0
	for _, p := range au.appended {
		if p.Category == issuecomment.CategoryPRStatusCommentPosted {
			c++
		}
	}
	return c
}

// TestPRStatusComment_CreatesThenEditsSameComment: the first rebuild after
// pull_request_url is stamped CREATES exactly one PR comment; a second rebuild
// (state changed so the body differs) EDITS the same comment id — no stacking.
func TestPRStatusComment_CreatesThenEditsSameComment(t *testing.T) {
	runID, _, runRow, gh, au, _, n := prStatusDeps(t)

	// A historical row predating persona and review_round_sequence is
	// projected on both creates and edits, and relayed just once.
	au.preSeed(runID, "implement_reviewed", map[string]any{
		"reviewer_model": "m-legacy", "verdict": "approve_with_concerns", "free_form": "PRIVATE_prose",
		"concerns": []map[string]any{{"severity": "medium", "category": "PRIVATE_category", "note": "PRIVATE_note", "new_evidence": "PRIVATE_evidence"}},
	})
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	// Anchor create → id 1 (issue 42); PR create → id 2 (issue/PR 7).
	if got := prCreateCount(gh, 7); got != 1 {
		t.Fatalf("expected 1 PR create; got %d", got)
	}
	if got := prStatusAuditCount(au); got != 1 {
		t.Fatalf("expected 1 pr_status_comment_posted row; got %d", got)
	}

	// Change state so the rendered PR body differs, forcing an edit.
	runRow.State = run.StateSucceeded
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	if got := prCreateCount(gh, 7); got != 1 {
		t.Errorf("PR comment stacked: expected 1 create total, got %d", got)
	}
	if got := prUpdateCount(gh, 2); got != 1 {
		t.Errorf("expected 1 PR edit on comment id 2; got %d", got)
	}
	const line = "**Implement review** — PR Reviewer (m-legacy): approve_with_concerns (1 medium)\n"
	for _, c := range gh.calls {
		if strings.Contains(c.body, "PRIVATE") || !strings.Contains(c.body, line) {
			t.Errorf("unexpected create: %s", c.body)
		}
	}
	for _, c := range gh.updateCalls {
		if strings.Contains(c.body, "PRIVATE") || !strings.Contains(c.body, line) {
			t.Errorf("unexpected edit: %s", c.body)
		}
	}
	if len(gh.reviewCalls) != 1 || prReviewAuditCount(au) != 1 || strings.Contains(gh.reviewCalls[0].body, "PRIVATE") || !strings.Contains(gh.reviewCalls[0].body, "`approve_with_concerns` (1 medium)") {
		t.Errorf("expected one metadata-only advisory: %+v", gh.reviewCalls)
	}
}

// TestPRStatusComment_IdenticalBodySkipsEdit: a second rebuild with no state
// change renders an identical body, so the GitHub edit is skipped (no PATCH).
func TestPRStatusComment_IdenticalBodySkipsEdit(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	// PR comment id 2 must NOT have been edited (identical body → skip).
	if got := prUpdateCount(gh, 2); got != 0 {
		t.Errorf("identical body should skip the PR edit; got %d PATCH(es)", got)
	}
	if got := prStatusAuditCount(au); got != 1 {
		t.Errorf("skip should not append a second audit row; got %d", got)
	}
}

// TestPRStatusComment_SkipsWhenNoPR: a run without pull_request_url is skipped
// (owns-PR-only guard) — the anchor still posts, but no PR comment.
func TestPRStatusComment_SkipsWhenNoPR(t *testing.T) {
	runID, _, runRow, gh, au, _, n := prStatusDeps(t)
	runRow.PullRequestURL = nil // does not own a PR

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prCreateCount(gh, 7); got != 0 {
		t.Errorf("no PR comment should be created without pull_request_url; got %d", got)
	}
	if got := prStatusAuditCount(au); got != 0 {
		t.Errorf("no pr_status_comment_posted row without a PR; got %d", got)
	}
	// The anchor still posted to the issue.
	if got := prCreateCount(gh, 42); got != 1 {
		t.Errorf("anchor comment should still be created; got %d", got)
	}
}

// TestPRStatusComment_GitHubErrorSwallowed: a PR-comment post failure is
// swallowed — NotifyStatusUpdateForRun still returns nil and the anchor update
// is unaffected (fail-open).
func TestPRStatusComment_GitHubErrorSwallowed(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	gh.failOnIssueNumber = 7 // fail only the PR-locus create, not the anchor

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("PR-comment failure must not propagate; got %v", err)
	}
	if got := prStatusAuditCount(au); got != 0 {
		t.Errorf("failed post must not append an audit row; got %d", got)
	}
	// The anchor comment landed despite the PR-comment failure.
	if got := prCreateCount(gh, 42); got != 1 {
		t.Errorf("anchor comment unaffected: expected 1 create; got %d", got)
	}
}

// TestPRStatusComment_DeletedCommentRecreated: an operator-deleted PR comment
// (ErrNotFound on edit) is re-created rather than left stale.
func TestPRStatusComment_DeletedCommentRecreated(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	// Seed a prior PR comment id with a stale hash so the rebuild attempts an
	// edit (hash differs) rather than skipping.
	au.preSeed(runID, issuecomment.CategoryPRStatusCommentPosted, map[string]any{
		"kind": "pr_status_update", "pr_number": 7, "repo": "x/y",
		"github_comment_id": 555, "body_hash": "stale",
	})
	gh.updateErr = githubclient.ErrNotFound // the comment was deleted

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	// The edit 404'd, so a fresh create to the PR number happened.
	if got := prCreateCount(gh, 7); got != 1 {
		t.Errorf("deleted comment should be re-created; got %d PR create(s)", got)
	}
	if got := prStatusAuditCount(au); got != 1 {
		t.Errorf("re-create should append one fresh audit row; got %d", got)
	}
}

// TestPRStatusComment_OrphanRediscovery_EditsInPlaceNoSecondCreate pins the PR
// half of #1793: findPRStatusComment returns 0 (the audit append that would have
// recorded the id failed), so the notifier lists the PR thread, matches the
// hidden pr-status marker, and edits the orphan in place instead of stacking a
// SECOND PR comment. It then self-heals by re-persisting the recovered id in a
// pr_status_comment_posted row. The anchor (whose marker is NOT on the thread)
// still creates normally, proving the two loci never cross-match.
func TestPRStatusComment_OrphanRediscovery_EditsInPlaceNoSecondCreate(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	prMarker := fmt.Sprintf("<!-- fishhawk-sticky locus=pr-status run=%s -->", runID)
	gh.listComments = []githubclient.FetchedIssueComment{
		{ID: 5555, Body: prMarker + "\n**Fishhawk run** — orphaned PR body"},
	}

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prCreateCount(gh, 7); got != 0 {
		t.Errorf("PR orphan re-discovery must NOT create a second PR comment; got %d", got)
	}
	if got := prUpdateCount(gh, 5555); got != 1 {
		t.Errorf("expected 1 edit on re-discovered PR comment id 5555; got %d", got)
	}
	// The anchor's marker isn't on the thread, so it creates normally (no false
	// cross-locus match against the pr-status marker).
	if got := prCreateCount(gh, 42); got != 1 {
		t.Errorf("anchor comment should still be created; got %d", got)
	}
	// Self-heal: the pr_status_comment_posted row re-persists the recovered id.
	if got := prStatusAuditCount(au); got != 1 {
		t.Fatalf("expected 1 pr_status_comment_posted row; got %d", got)
	}
	var checked bool
	for _, p := range au.appended {
		if p.Category != issuecomment.CategoryPRStatusCommentPosted {
			continue
		}
		var body map[string]any
		_ = json.Unmarshal(p.Payload, &body)
		if id, _ := body["github_comment_id"].(float64); int64(id) != 5555 {
			t.Errorf("PR self-heal must re-persist recovered id 5555; got %v", body["github_comment_id"])
		}
		checked = true
	}
	if !checked {
		t.Error("no pr_status_comment_posted row appended")
	}
}

// TestPRStatusComment_LoadsAcceptanceArtifact: an acceptance_outcome_recorded
// entry causes the KindAcceptance artifact to be loaded and the per-criterion
// table to render in the PR comment.
func TestPRStatusComment_LoadsAcceptanceArtifact(t *testing.T) {
	runID, acceptanceStageID, _, gh, au, arts, n := prStatusDeps(t)

	// The KindAcceptance artifact carries the per-criterion detail (absent from
	// the audit payload).
	body, _ := json.Marshal(map[string]any{
		"verdict": "failed",
		"criteria": []map[string]any{
			{"id": "AC-1", "result": "passed", "expectation_basis": "issue statement"},
			{"id": "AC-2", "result": "failed", "observed": "returned 500"},
		},
	})
	arts.byStage[acceptanceStageID] = []*artifact.Artifact{
		{ID: uuid.New(), StageID: acceptanceStageID, Kind: artifact.KindAcceptance, ContentHash: "h1", Content: body},
	}
	// The outcome audit row references the acceptance stage + content hash so
	// loadAcceptanceArtifact resolves the artifact above.
	au.preSeed(runID, "acceptance_outcome_recorded", map[string]any{
		"outcome": "rejected", "criteria_passed": 1, "criteria_total": 2,
		"stage_id": acceptanceStageID.String(), "content_hash": "h1",
	})

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}

	// Find the PR-locus create (issue/PR number 7).
	var prBody string
	gh.mu.Lock()
	for _, c := range gh.calls {
		if c.issueNumber == 7 {
			prBody = c.body
		}
	}
	gh.mu.Unlock()
	if prBody == "" {
		t.Fatal("no PR comment was created")
	}
	for _, want := range []string{
		"| Criterion | Result | Basis |",
		"| `AC-1` | ✅ pass | issue statement |",
		"| `AC-2` | ❌ fail | returned 500 |",
	} {
		if !strings.Contains(prBody, want) {
			t.Errorf("PR comment missing acceptance table row %q:\n%s", want, prBody)
		}
	}
}

// ---------------------------------------------------------------------
// Agent-review PR reviews (E42.2 / #1785).
// ---------------------------------------------------------------------

// seedImplementReviewed appends an implement_reviewed audit row for the run.
func seedImplementReviewed(au *fakeAudit, runID uuid.UUID, model, verdict string) {
	au.preSeed(runID, "implement_reviewed", map[string]any{
		"reviewer_model": model,
		"verdict":        verdict,
	})
}

// prReviewCount counts CreateReview calls to the given PR number.
func prReviewCount(gh *fakeGitHub, prNumber int) int {
	gh.mu.Lock()
	defer gh.mu.Unlock()
	c := 0
	for _, call := range gh.reviewCalls {
		if call.prNumber == prNumber {
			c++
		}
	}
	return c
}

// prReviewAuditCount counts pr_review_posted audit rows.
func prReviewAuditCount(au *fakeAudit) int {
	c := 0
	for _, p := range au.appended {
		if p.Category == issuecomment.CategoryPRReviewPosted {
			c++
		}
	}
	return c
}

// assertAllReviewsComment asserts every recorded CreateReview event is COMMENT
// — the load-bearing advisory-never-hard-block invariant (binding condition 2).
func assertAllReviewsComment(t *testing.T, gh *fakeGitHub) {
	t.Helper()
	gh.mu.Lock()
	defer gh.mu.Unlock()
	for i, call := range gh.reviewCalls {
		if call.event != "COMMENT" {
			t.Fatalf("review call %d event = %q, want COMMENT (advisory must never hard-block)", i, call.event)
		}
	}
}

// TestPRReview_OneTerminalVerdict_PostsOneComment: a single terminal
// implement_reviewed entry on a PR-owning run posts exactly one COMMENT review
// and appends one pr_review_posted dedup row.
func TestPRReview_OneTerminalVerdict_PostsOneComment(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	seedImplementReviewed(au, runID, "claude-opus-4-8", "approve")

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("expected 1 PR review; got %d", got)
	}
	if got := prReviewAuditCount(au); got != 1 {
		t.Fatalf("expected 1 pr_review_posted row; got %d", got)
	}
	assertAllReviewsComment(t, gh)
}

// TestPRReview_PersonaVerdict_HeaderNamesRole pins the agent-review PR
// review's role heading end to end on GitHub, the only forge with a PR-review
// surface (E89.33 / #4669, AC1): one round's standard verdict and security
// persona verdict — seeded as json.Marshal of the REAL ImplementReviewedPayload
// — post two CreateReview bodies, each headed by its own role.
func TestPRReview_PersonaVerdict_HeaderNamesRole(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	for _, p := range []planreview.ImplementReviewedPayload{
		{ReviewerKind: "agent", ReviewerModel: "claude-opus-5-5", Authority: planreview.AuthorityAdvisory, Verdict: planreview.VerdictApprove},
		{ReviewerKind: "agent", ReviewerModel: "gpt-6-astra", Authority: planreview.AuthorityAdvisory, Verdict: planreview.VerdictReject,
			Concerns: []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "security", Note: "token logged"}}, Persona: "security"},
	} {
		body, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		au.preSeed(runID, "implement_reviewed", m)
	}

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	gh.mu.Lock()
	calls := append([]ghReviewCall(nil), gh.reviewCalls...)
	gh.mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("expected 2 PR reviews; got %d", len(calls))
	}
	for i, want := range []struct{ header, model string }{
		{"### 🤖 PR Reviewer — agent implement review\n", "claude-opus-5-5"},
		{"### 🤖 Security Reviewer — agent implement review\n", "gpt-6-astra"},
	} {
		if !strings.HasPrefix(calls[i].body, want.header) {
			t.Errorf("review %d: want heading %q; got:\n%s", i, want.header, calls[i].body)
		}
		if !strings.Contains(calls[i].body, "_Advisory review by `"+want.model+"`") {
			t.Errorf("review %d: attribution must still name %q; got:\n%s", i, want.model, calls[i].body)
		}
	}
	assertAllReviewsComment(t, gh)
}

// TestPRReview_TwoReviewersOneRound_PostsTwoReviews: a heterogeneous pair
// (two implement_reviewed entries in one round) posts one review per source
// Sequence — two reviews, two dedup rows.
func TestPRReview_TwoReviewersOneRound_PostsTwoReviews(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	seedImplementReviewed(au, runID, "claude-opus-4-8", "approve")
	seedImplementReviewed(au, runID, "gpt-5.5", "reject")

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 2 {
		t.Fatalf("expected 2 PR reviews (one per Sequence); got %d", got)
	}
	if got := prReviewAuditCount(au); got != 2 {
		t.Fatalf("expected 2 pr_review_posted rows; got %d", got)
	}
	assertAllReviewsComment(t, gh)
}

// TestPRReview_ReinvokeSameEntries_NoDoublePost: re-invoking the fan-out over
// the SAME entries posts no additional review — dedup on source Sequence. A
// presence check would pass here; this fails on a re-post (no-op detector).
func TestPRReview_ReinvokeSameEntries_NoDoublePost(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	seedImplementReviewed(au, runID, "claude-opus-4-8", "approve")

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("dedup failed: expected 1 PR review total across two rebuilds; got %d", got)
	}
	if got := prReviewAuditCount(au); got != 1 {
		t.Fatalf("expected 1 pr_review_posted row total; got %d", got)
	}
}

// TestPRReview_FixupRound_PostsNewReview: a later implement_reviewed entry (a
// post-fixup re-review round, a NEW Sequence) posts a NEW review even after an
// earlier round was already posted.
func TestPRReview_FixupRound_PostsNewReview(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	seedImplementReviewed(au, runID, "claude-opus-4-8", "reject")

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("expected 1 PR review after first round; got %d", got)
	}

	// A post-fixup re-review lands as a NEW implement_reviewed entry (later
	// Sequence).
	seedImplementReviewed(au, runID, "claude-opus-4-8", "approve")
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 2 {
		t.Fatalf("fixup round should post a NEW review; got %d total", got)
	}
	if got := prReviewAuditCount(au); got != 2 {
		t.Fatalf("expected 2 pr_review_posted rows; got %d", got)
	}
	assertAllReviewsComment(t, gh)
}

// TestPRReview_FailOpen_NoPRGuard: a run that does not own a PR posts no
// review (owns-PR guard) and the transition is unaffected.
func TestPRReview_FailOpen_NoPRGuard(t *testing.T) {
	runID, _, runRow, gh, au, _, n := prStatusDeps(t)
	runRow.PullRequestURL = nil // does not own a PR
	seedImplementReviewed(au, runID, "claude-opus-4-8", "approve")

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild must not propagate; got %v", err)
	}
	if got := prReviewCount(gh, 7); got != 0 {
		t.Errorf("no PR review without pull_request_url; got %d", got)
	}
	if got := prReviewAuditCount(au); got != 0 {
		t.Errorf("no pr_review_posted row without a PR; got %d", got)
	}
	// The anchor still posted to the issue.
	if got := prCreateCount(gh, 42); got != 1 {
		t.Errorf("anchor comment should still be created; got %d", got)
	}
}

// TestPRReview_FailOpen_CreateReviewError: a CreateReview error is swallowed —
// the transition still returns nil, no dedup row is written (so a later rebuild
// can retry), and the anchor is unaffected.
func TestPRReview_FailOpen_CreateReviewError(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	gh.reviewErr = errors.New("fake github: create review failed")
	seedImplementReviewed(au, runID, "claude-opus-4-8", "approve")

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("CreateReview failure must not propagate; got %v", err)
	}
	if got := prReviewAuditCount(au); got != 0 {
		t.Errorf("failed review must not append a dedup row; got %d", got)
	}
	// The anchor comment landed despite the review failure.
	if got := prCreateCount(gh, 42); got != 1 {
		t.Errorf("anchor comment unaffected: expected 1 create; got %d", got)
	}
}

// TestPRReview_FailOpen_AuditError: an audit-append failure after a successful
// CreateReview is swallowed — the transition returns nil and the anchor is
// unaffected. (The review posted; a missing dedup row only risks a re-post.)
func TestPRReview_FailOpen_AuditError(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	au.appendErrOnCategory = issuecomment.CategoryPRReviewPosted
	seedImplementReviewed(au, runID, "claude-opus-4-8", "approve")

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("audit-append failure must not propagate; got %v", err)
	}
	// The review itself was posted despite the audit failure.
	if got := prReviewCount(gh, 7); got != 1 {
		t.Errorf("review should still post before the audit append; got %d", got)
	}
	// The anchor comment landed.
	if got := prCreateCount(gh, 42); got != 1 {
		t.Errorf("anchor comment unaffected: expected 1 create; got %d", got)
	}
}

func TestPRReview_UndecodablePayloadSkipped(t *testing.T) {
	for _, tc := range []struct {
		name, wire  string
		verdictless bool
	}{
		{"no bytes", "", false}, {"null", "null", false}, {"malformed", "{", false}, {"non-object", "[]", false},
		{"type error", `{"reviewer_model":"m-bad","verdict":"approve","concerns":"PRIVATE_type"}`, false},
		{"missing verdict", `{"reviewer_model":"m0","persona":"security","concerns":[{"severity":"high"},{}]}`, true},
		{"null verdict", `{"reviewer_model":"m0","persona":"security","verdict":null,"concerns":[{"severity":"high"},{}]}`, true},
		{"empty verdict", `{"reviewer_model":"m0","persona":"security","verdict":"","concerns":[{"severity":"high"},{}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, _, _, gh, au, _, n := prStatusDeps(t)
			au.preSeeds = []*audit.Entry{{ID: uuid.New(), RunID: &runID, Category: "implement_reviewed", Sequence: 1, Payload: json.RawMessage(tc.wire)}}
			if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
				t.Fatal(err)
			}
			if len(gh.reviewCalls) != 0 || prReviewAuditCount(au) != 0 {
				t.Errorf("skipped row posted %d reviews and %d dedup rows", len(gh.reviewCalls), prReviewAuditCount(au))
			}
			if prCreateCount(gh, 42) != 1 || prCreateCount(gh, 7) != 1 {
				t.Fatalf("expected both sticky comments: %+v", gh.calls)
			}
			for _, c := range gh.calls {
				const summary = "**Implement review** — Security Reviewer (m0): unknown (1 high · 1 unknown)\n"
				if strings.Contains(c.body, "**Implement review**") != tc.verdictless || strings.Contains(c.body, summary) != tc.verdictless || strings.Contains(c.body, "m-bad") || strings.Contains(c.body, "PRIVATE") {
					t.Errorf("unexpected sticky summary: %s", c.body)
				}
			}
		})
	}
}

// --- E54.22 / #2826: the suppression guard is ISSUE-ANCHORED, not github_issue-only ---

// notifierForSource builds the notifier over a run with the given trigger
// source and trigger ref (nil ref = an anchored source with nothing to anchor
// TO), plus the two stages NotifyStatusUpdateForRun / NotifyPageClassForRun
// need. Mirrors happyDepsWithStages, varying only what the table varies.
func notifierForSource(t *testing.T, source run.TriggerSource, ref *string) (uuid.UUID, *fakeGitHub, *fakeAudit, *issuecomment.Notifier) {
	t.Helper()
	runID := uuid.New()
	stages := []*run.Stage{
		{ID: uuid.New(), RunID: runID, Sequence: 1, Type: run.StageTypePlan, State: run.StageStateSucceeded},
		{ID: uuid.New(), RunID: runID, Sequence: 2, Type: run.StageTypeImplement, State: run.StageStateRunning},
	}
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID:             runID,
			Repo:           "x/y",
			WorkflowID:     "backlog_grooming",
			TriggerSource:  source,
			TriggerRef:     ref,
			InstallationID: int64Ptr(99),
			State:          run.StateRunning,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: stages},
	}
	gh := &fakeGitHub{}
	au := &fakeAudit{}
	n := issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        repoRuns,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
		Now:         func() time.Time { return time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC) },
	})
	if n == nil {
		t.Fatal("notifier nil")
	}
	return runID, gh, au, n
}

// TestNotify_IssueAnchoredSuppression is the focused table over the notifier
// entry points whose suppression guard this change widened (E54.22 / #2826).
// Three rows, one per behaviour the guard must have:
//
//   - on_demand + issue:N + an installation POSTS. Without this an on-demand
//     grooming run would receive NO comments on the very issue it is about,
//     including the approval-gate comment the live walk depends on.
//   - cli does NOT post — the RETAINED control. This is the row that
//     distinguishes "widened correctly" from "guard removed": a change that
//     made everything post would satisfy the first row alone. Replace
//     IsIssueAnchored with `true` in notifier.go and this row goes RED while
//     the on_demand row stays green.
//   - on_demand with a NIL TriggerRef does NOT post — proving the widened
//     SOURCE check did not swallow the independent ref requirement one line
//     below it.
//
// Each entry point is driven through its EXPORTED function and the assertion
// reads the fake GitHub's recorded calls after the call returns, not a return
// value: the observable effect of the guard is a comment that did or did not
// get posted.
func TestNotify_IssueAnchoredSuppression(t *testing.T) {
	issueRef := "issue:42"

	// entryPoints drives each of the five REACHABLE guard sites. (The sixth,
	// contextFor, has no caller in the tree — see the PR notes.) Each returns
	// the number of GitHub calls the notifier made.
	entryPoints := map[string]func(t *testing.T, source run.TriggerSource, ref *string) int{
		"NotifyCIRetry": func(t *testing.T, source run.TriggerSource, ref *string) int {
			t.Helper()
			runID, gh, _, n := notifierForSource(t, source, ref)
			if err := n.NotifyCIRetry(context.Background(), runID, uuid.New(), "ci/build", 1, 1); err != nil {
				t.Fatalf("NotifyCIRetry: %v", err)
			}
			return len(gh.calls) + len(gh.updateCalls)
		},
		"NotifyBudgetAlert": func(t *testing.T, source run.TriggerSource, ref *string) int {
			t.Helper()
			runID, gh, _, n := notifierForSource(t, source, ref)
			if _, err := n.NotifyBudgetAlert(context.Background(), runID, warnPayload()); err != nil {
				t.Fatalf("NotifyBudgetAlert: %v", err)
			}
			return len(gh.calls) + len(gh.updateCalls)
		},
		"NotifyStatusUpdate": func(t *testing.T, source run.TriggerSource, ref *string) int {
			t.Helper()
			runID, gh, _, n := notifierForSource(t, source, ref)
			if err := n.NotifyStatusUpdate(context.Background(), runID, "status v1"); err != nil {
				t.Fatalf("NotifyStatusUpdate: %v", err)
			}
			return len(gh.calls) + len(gh.updateCalls)
		},
		"NotifyStatusUpdateForRun": func(t *testing.T, source run.TriggerSource, ref *string) int {
			t.Helper()
			runID, gh, _, n := notifierForSource(t, source, ref)
			if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
				t.Fatalf("NotifyStatusUpdateForRun: %v", err)
			}
			return len(gh.calls) + len(gh.updateCalls)
		},
		"NotifyPageClassForRun": func(t *testing.T, source run.TriggerSource, ref *string) int {
			t.Helper()
			runID, gh, au, n := notifierForSource(t, source, ref)
			au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject", "reviewer_model": "gpt-5.5"})
			if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
				t.Fatalf("NotifyPageClassForRun: %v", err)
			}
			return len(gh.calls) + len(gh.updateCalls)
		},
	}

	rows := []struct {
		name     string
		source   run.TriggerSource
		ref      *string
		wantPost bool
		why      string
	}{
		{"on_demand anchored to an issue POSTS", run.TriggerOnDemand, &issueRef, true,
			"an on-demand grooming run is issue-anchored by design; its gate comments must land on that issue"},
		// The cli row is IDENTICAL to the on_demand row in every field but the
		// trigger source — including an `issue:N`-parsable ref. That is
		// load-bearing: the tree's PRE-EXISTING cli suppression tests give the
		// cli run a `cli:adhoc` ref, so the downstream parseIssueRef check
		// suppresses the post whether or not the SOURCE guard exists, and
		// deleting IsIssueAnchored leaves them GREEN. Pairing the cli source
		// with an anchorable ref isolates the source guard as the only thing
		// that can refuse the post.
		{"cli does NOT post", run.TriggerCLI, &issueRef, false,
			"RETAINED CONTROL: a cli run must not post even when its ref would parse; deleting IsIssueAnchored reddens exactly this row"},
		{"on_demand with a nil trigger_ref does NOT post", run.TriggerOnDemand, nil, false,
			"the widened SOURCE check must not swallow the independent TriggerRef requirement"},
	}

	for name, drive := range entryPoints {
		for _, row := range rows {
			t.Run(name+"/"+row.name, func(t *testing.T) {
				got := drive(t, row.source, row.ref)
				if row.wantPost && got == 0 {
					t.Errorf("%s posted nothing for trigger_source=%s ref=%v — %s", name, row.source, derefRef(row.ref), row.why)
				}
				if !row.wantPost && got != 0 {
					t.Errorf("%s posted %d comment(s) for trigger_source=%s ref=%v — %s", name, got, row.source, derefRef(row.ref), row.why)
				}
			})
		}
	}
}

func derefRef(r *string) string {
	if r == nil {
		return "<nil>"
	}
	return *r
}

// --- #3593: retry supersedes the prior review round's PR reviews ----------

// seedImplementReviewedRound seeds an implement_reviewed entry scoped to stage
// with a recorded review_round_sequence (0 omits the key) and an optional
// superseded_by_retry flag.
func seedImplementReviewedRound(au *fakeAudit, runID, stageID uuid.UUID, model, verdict string, roundSeq int64, supersededFlag bool) {
	payload := map[string]any{"reviewer_model": model, "verdict": verdict}
	if roundSeq > 0 {
		payload["review_round_sequence"] = roundSeq
	}
	if supersededFlag {
		payload["superseded_by_retry"] = true
	}
	au.preSeedWithStage(runID, stageID, "implement_reviewed", payload)
}

// prReviewSourceSequences returns the source_sequence of every pr_review_posted
// row the run appended, so a test can assert exactly which verdict was posted.
func prReviewSourceSequences(au *fakeAudit) []int64 {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []int64
	for _, p := range au.appended {
		if p.Category != issuecomment.CategoryPRReviewPosted {
			continue
		}
		var body struct {
			SourceSequence int64 `json:"source_sequence"`
		}
		_ = json.Unmarshal(p.Payload, &body)
		out = append(out, body.SourceSequence)
	}
	return out
}

// TestPRReview_RetrySupersededRound_NotPosted drives the bed3f1d8 chain: two
// attempt-1 rejects (one landing AFTER the retry) carrying the OLD round
// sequence are suppressed; only the retry round's approve is posted (#3593).
func TestPRReview_RetrySupersededRound_NotPosted(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	stageID := uuid.New()

	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{})      // seq 1 = A
	seedImplementReviewedRound(au, runID, stageID, "gpt-5.5", "reject", 1, false)          // seq 2 (round A)
	au.preSeedWithStage(runID, stageID, "stage_retried", map[string]any{})                 // seq 3
	seedImplementReviewedRound(au, runID, stageID, "gpt-5.5", "reject", 1, false)          // seq 4 (round A, late)
	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{})      // seq 5 = B
	seedImplementReviewedRound(au, runID, stageID, "claude-opus-4-8", "approve", 5, false) // seq 6 (round B)

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("expected exactly 1 PR review (the retry-round approve); got %d", got)
	}
	seqs := prReviewSourceSequences(au)
	if len(seqs) != 1 || seqs[0] != 6 {
		t.Fatalf("pr_review_posted source_sequences = %v, want [6] (the approve)", seqs)
	}
}

// TestPRReview_LateOldVerdictAfterNewRoundStart_NotPosted (constraint 2): an
// old-round reject that lands ABOVE the new round's start is correctly
// suppressed by its RECORDED review_round_sequence. The legacy
// "newest-started-below-the-verdict" derivation would misread it as belonging
// to the new round and post it.
func TestPRReview_LateOldVerdictAfterNewRoundStart_NotPosted(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	stageID := uuid.New()

	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{})      // seq 1 = A
	au.preSeedWithStage(runID, stageID, "stage_retried", map[string]any{})                 // seq 2
	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{})      // seq 3 = B
	seedImplementReviewedRound(au, runID, stageID, "gpt-5.5", "reject", 1, false)          // seq 4 (round A, ABOVE B)
	seedImplementReviewedRound(au, runID, stageID, "claude-opus-4-8", "approve", 3, false) // seq 5 (round B)

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("expected 1 PR review (the new round's approve); got %d", got)
	}
	seqs := prReviewSourceSequences(au)
	if len(seqs) != 1 || seqs[0] != 5 {
		t.Fatalf("pr_review_posted source_sequences = %v, want [5] (the approve; the late old reject at seq 4 must NOT post)", seqs)
	}
}

// TestPRReview_SupersededByRetryFlag_NotPosted: the flag arm alone suppresses a
// verdict even with NO retry row seeded.
func TestPRReview_SupersededByRetryFlag_NotPosted(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	stageID := uuid.New()
	seedImplementReviewedRound(au, runID, stageID, "gpt-5.5", "reject", 1, true) // flag=true, no retry row

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 0 {
		t.Fatalf("a superseded_by_retry verdict must not post; got %d", got)
	}
	if len(prReviewSourceSequences(au)) != 0 {
		t.Fatalf("no pr_review_posted row for a flagged verdict")
	}
}

// TestPRReview_LegacyRowFallback: verdicts lacking review_round_sequence use the
// below-the-verdict derivation. started→reject→retry→started→approve posts only
// the approve.
func TestPRReview_LegacyRowFallback(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	stageID := uuid.New()

	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{})      // seq 1
	seedImplementReviewedRound(au, runID, stageID, "gpt-5.5", "reject", 0, false)          // seq 2 (legacy, no rrs)
	au.preSeedWithStage(runID, stageID, "stage_retried", map[string]any{})                 // seq 3
	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{})      // seq 4
	seedImplementReviewedRound(au, runID, stageID, "claude-opus-4-8", "approve", 0, false) // seq 5 (legacy, no rrs)

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("legacy fallback should post only the approve; got %d", got)
	}
	seqs := prReviewSourceSequences(au)
	if len(seqs) != 1 || seqs[0] != 5 {
		t.Fatalf("pr_review_posted source_sequences = %v, want [5]", seqs)
	}
}

// TestPRReview_RetryOnOtherStage_StillPosts: a retry on a DIFFERENT stage does
// not suppress this stage's verdict.
func TestPRReview_RetryOnOtherStage_StillPosts(t *testing.T) {
	runID, _, _, gh, au, _, n := prStatusDeps(t)
	stageID := uuid.New()
	otherStage := uuid.New()

	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{}) // seq 1
	seedImplementReviewedRound(au, runID, stageID, "gpt-5.5", "reject", 1, false)     // seq 2
	au.preSeedWithStage(runID, otherStage, "stage_retried", map[string]any{})         // seq 3 (OTHER stage)

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("a retry on a DIFFERENT stage must not suppress this verdict; got %d", got)
	}
}

// retryListErrAudit wraps *fakeAudit and errors ListForRunByCategory for the
// stage_retried category only, so the relay's retry-list read fails and must
// fail OPEN (post).
type retryListErrAudit struct {
	*fakeAudit
}

func (a *retryListErrAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == "stage_retried" {
		return nil, errors.New("fake audit: injected stage_retried list error")
	}
	return a.fakeAudit.ListForRunByCategory(ctx, runID, category)
}

// TestPRReview_RetryListError_FailsOpen: a read error on the retry-list read
// fails open — a verdict that WOULD be superseded is posted anyway.
func TestPRReview_RetryListError_FailsOpen(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	triggerRef := "issue:42"
	prURL := "https://github.com/x/y/pull/7"
	runRow := &run.Run{
		ID: runID, Repo: "x/y", WorkflowID: "feature_change",
		TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef,
		InstallationID: int64Ptr(99), State: run.StateRunning,
		PullRequestURL: &prURL,
	}
	stages := []*run.Stage{
		{ID: stageID, RunID: runID, Sequence: 1, Type: run.StageTypeImplement, State: run.StageStateSucceeded},
	}
	repoRuns := &fakeRuns{
		runs:   map[uuid.UUID]*run.Run{runID: runRow},
		stages: map[uuid.UUID][]*run.Stage{runID: stages},
	}
	gh := &fakeGitHub{}
	au := &retryListErrAudit{fakeAudit: &fakeAudit{}}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: repoRuns, Audit: au,
		ExternalURL: "https://app.example",
		Now:         func() time.Time { return time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC) },
	})

	au.preSeedWithStage(runID, stageID, "implement_review_started", map[string]any{})       // seq 1
	seedImplementReviewedRound(au.fakeAudit, runID, stageID, "gpt-5.5", "reject", 1, false) // seq 2
	au.preSeedWithStage(runID, stageID, "stage_retried", map[string]any{})                  // seq 3

	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if got := prReviewCount(gh, 7); got != 1 {
		t.Fatalf("a retry-list read error must fail OPEN (post); got %d", got)
	}
}

// captainResolverCall records one CaptainResolver invocation.
type captainResolverCall struct {
	accountID, repo string
}

// fakeCaptainResolver returns a fixed resolution and records every call.
type fakeCaptainResolver struct {
	mu    sync.Mutex
	res   issuecomment.CaptainResolution
	calls []captainResolverCall
}

func (f *fakeCaptainResolver) resolve(_ context.Context, accountID, repo string) issuecomment.CaptainResolution {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, captainResolverCall{accountID: accountID, repo: repo})
	return f.res
}

const captainRunAccountID = "0b6f7f3e-1d2c-4b5a-9e8f-7a6b5c4d3e2f"

// captainHarness builds a github-family, issue-anchored run owned by
// captainRunAccountID with one page-class reject (and a scope-amendment
// request when twoPages), and a notifier whose Captain seam is resolver
// (nil = unwired).
func captainHarness(t *testing.T, resolver issuecomment.CaptainResolver, twoPages bool) (uuid.UUID, *fakeGitHub, *issuecomment.Notifier) {
	t.Helper()
	runID, gh, au, runs, _ := happyDepsWithStages(t)
	runs.runs[runID].AccountID = captainRunAccountID
	au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject", "reviewer_model": "gpt-5.5"})
	if twoPages {
		au.preSeed(runID, "scope_amendment_requested", map[string]any{})
	}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: runs, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
		Now:         func() time.Time { return time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC) },
		Captain:     resolver,
	})
	return runID, gh, n
}

// unaddressedPingBodies returns the pings a notifier with NO captain seam
// posts for the captainHarness fixture — today's exact bodies — with the
// baseline run's id rewritten to forRunID so they compare byte-for-byte.
func unaddressedPingBodies(t *testing.T, twoPages bool, forRunID uuid.UUID) []string {
	t.Helper()
	runID, gh, n := captainHarness(t, nil, twoPages)
	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("baseline NotifyPageClassForRun: %v", err)
	}
	out := make([]string, 0, len(gh.calls))
	for _, c := range gh.calls {
		out = append(out, strings.ReplaceAll(c.body, runID.String(), forRunID.String()))
	}
	return out
}

// TestNotifyPageClassForRun_CaptainAddressed_RunAccountOnce is the E76.3
// (#3766) end-to-end page leg: a seated, verified github captain turns every
// ping into an addressed one, the captain is resolved ONCE for N pages, and
// it is resolved with the RUN's account id and repo from a context carrying
// no request identity (approval condition 4).
func TestNotifyPageClassForRun_CaptainAddressed_RunAccountOnce(t *testing.T) {
	fake := &fakeCaptainResolver{res: issuecomment.CaptainResolution{
		Subject: "github:alice", IdentityVerified: true, Basis: issuecomment.CaptainBasisCaptain,
	}}
	runID, gh, n := captainHarness(t, fake.resolve, true)
	baseline := unaddressedPingBodies(t, true, runID)
	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 2 || len(baseline) != 2 {
		t.Fatalf("expected 2 pings (and 2 baseline); got %d / %d", len(gh.calls), len(baseline))
	}
	for i, c := range gh.calls {
		if want := "Captain @alice: " + baseline[i]; c.body != want {
			t.Errorf("ping %d = %q, want %q", i, c.body, want)
		}
	}
	if len(fake.calls) != 1 {
		t.Fatalf("captain must be resolved once per invocation; got %d calls", len(fake.calls))
	}
	call := fake.calls[0]
	if call.accountID != captainRunAccountID || call.repo != "x/y" {
		t.Errorf("resolver called with (%q, %q), want the run's (%q, %q)", call.accountID, call.repo, captainRunAccountID, "x/y")
	}
}

// TestNotifyPageClassForRun_CaptainVacant_StatesVacancy: a vacant seat posts
// today's exact body plus the explicit vacancy sentence.
func TestNotifyPageClassForRun_CaptainVacant_StatesVacancy(t *testing.T) {
	fake := &fakeCaptainResolver{res: issuecomment.CaptainResolution{Basis: issuecomment.CaptainBasisVacant}}
	runID, gh, n := captainHarness(t, fake.resolve, false)
	baseline := unaddressedPingBodies(t, false, runID)
	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 ping; got %d", len(gh.calls))
	}
	want := baseline[0] + " _This repository has no captain, so this page is unaddressed._"
	if gh.calls[0].body != want {
		t.Errorf("vacant ping = %q, want %q", gh.calls[0].body, want)
	}
}

// TestNotifyPageClassForRun_CaptainUnavailable_TodaysBody: an unreadable
// captain record posts EXACTLY today's unaddressed body — one comment,
// byte-identical to the no-resolver notifier, never a vacancy claim.
func TestNotifyPageClassForRun_CaptainUnavailable_TodaysBody(t *testing.T) {
	fake := &fakeCaptainResolver{res: issuecomment.CaptainResolution{Basis: issuecomment.CaptainBasisUnavailable}}
	runID, gh, n := captainHarness(t, fake.resolve, false)
	baseline := unaddressedPingBodies(t, false, runID)
	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected exactly 1 ping; got %d", len(gh.calls))
	}
	if gh.calls[0].body != baseline[0] {
		t.Errorf("unavailable ping = %q, want today's %q", gh.calls[0].body, baseline[0])
	}
}

// TestNotifyPageClassForRun_CaptainNotResolvedWhenNothingPosts: the read is
// lazy — a run whose only page is already resolved posts nothing and never
// consults the captain record.
func TestNotifyPageClassForRun_CaptainNotResolvedWhenNothingPosts(t *testing.T) {
	runID, gh, au, runs, _ := happyDepsWithStages(t)
	au.preSeed(runID, "implement_reviewed", map[string]any{"verdict": "reject"})
	au.preSeed(runID, "stage_fixup_triggered", map[string]any{})
	fake := &fakeCaptainResolver{res: issuecomment.CaptainResolution{Basis: issuecomment.CaptainBasisVacant}}
	n := issuecomment.New(issuecomment.Deps{GitHub: gh, Runs: runs, Audit: au, Captain: fake.resolve})
	if err := n.NotifyPageClassForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyPageClassForRun: %v", err)
	}
	if len(gh.calls) != 0 || len(fake.calls) != 0 {
		t.Errorf("nothing posted must mean no captain read; got %d posts, %d reads", len(gh.calls), len(fake.calls))
	}
}

// TestNotifyStatusUpdateForRun_AnchorNotesNonCaptainApproval pins the
// anchor leg end to end (ADR-083 rule 4): an approval by github:bob on a
// repository captained by github:alice renders the note on the anchor's
// approval line as a code span (no mention), with ONE captain read shared
// by the anchor and the pings.
func TestNotifyStatusUpdateForRun_AnchorNotesNonCaptainApproval(t *testing.T) {
	runID, gh, au, runs, _ := happyDepsWithStages(t)
	runs.runs[runID].AccountID = captainRunAccountID
	au.preSeed(runID, "approval_submitted", map[string]any{"decision": "approve", "approver": "github:bob"})
	fake := &fakeCaptainResolver{res: issuecomment.CaptainResolution{
		Subject: "github:alice", IdentityVerified: true, Basis: issuecomment.CaptainBasisCaptain,
	}}
	n := issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: runs, Audit: au, ExternalURL: "https://app.fishhawk.example.com", Captain: fake.resolve,
	})
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected the anchor create; got %d calls", len(gh.calls))
	}
	body := gh.calls[0].body
	if !strings.Contains(body, "`github:bob` approved the plan; captain is `github:alice`") {
		t.Errorf("anchor missing the non-captain approval note:\n%s", body)
	}
	if strings.Contains(body, "@alice") {
		t.Errorf("the anchor must never @-mention the captain:\n%s", body)
	}
	if len(fake.calls) != 1 || fake.calls[0].accountID != captainRunAccountID {
		t.Errorf("expected one captain read with the run's account; got %+v", fake.calls)
	}
}

// --- E75.4 / #3732: the anchor's gate precedent section ---------------------

// precedentSurfacedPayload builds a precedent_surfaced payload citing seqs for
// the given gate stage, in the backend's wire shape.
func precedentSurfacedPayload(stageID uuid.UUID, seqs ...int64) map[string]any {
	cited := make([]any, 0, len(seqs))
	for _, s := range seqs {
		cited = append(cited, map[string]any{
			"source_sequence": s, "source_entry_hash": fmt.Sprintf("h%d", s), "outcome": "approved",
			"score": map[string]any{"total": 0.5}, "matched_keys": map[string]any{},
		})
	}
	return map[string]any{
		"decision_class": "plan_approval", "stage_id": stageID.String(), "stage_kind": "plan",
		"index_version": "precedent-rank-v1", "fingerprint": "fp", "cited": cited,
		"summary":  map[string]any{"count": len(seqs), "modal_outcome": "approved", "agreement_ratio": 1},
		"degraded": []any{},
	}
}

// parkPlanGate moves the fixture's plan stage to awaiting_approval (an open
// human gate) and returns its id.
func parkPlanGate(repoRuns *fakeRuns, runID uuid.UUID, state run.StageState) uuid.UUID {
	st := repoRuns.stages[runID][0]
	st.State = state
	return st.ID
}

func renderedAnchor(t *testing.T, gh *fakeGitHub, n *issuecomment.Notifier, runID uuid.UUID) string {
	t.Helper()
	if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
		t.Fatalf("NotifyStatusUpdateForRun: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 create call; got %d", len(gh.calls))
	}
	return gh.calls[0].body
}

// TestNotifyStatusUpdateForRun_PrecedentNewestAtOpenGate: the anchor renders the
// NEWEST precedent_surfaced entry while its gate is still open.
func TestNotifyStatusUpdateForRun_PrecedentNewestAtOpenGate(t *testing.T) {
	runID, gh, au, repoRuns, n := happyDepsWithStages(t)
	gate := parkPlanGate(repoRuns, runID, run.StageStateAwaitingApproval)
	au.preSeed(runID, "precedent_surfaced", precedentSurfacedPayload(gate, 7))
	au.preSeed(runID, "precedent_surfaced", precedentSurfacedPayload(gate, 41, 42))
	body := renderedAnchor(t, gh, n, runID)
	if !strings.Contains(body, issuecomment.AnchorPrecedentHeading) {
		t.Fatalf("anchor missing the precedent section at an open gate:\n%s", body)
	}
	for _, want := range []string{issuecomment.AnchorPrecedentCitationMarker + "41`", issuecomment.AnchorPrecedentCitationMarker + "42`"} {
		if !strings.Contains(body, want) {
			t.Errorf("anchor missing %q from the NEWEST entry", want)
		}
	}
	if strings.Contains(body, issuecomment.AnchorPrecedentCitationMarker+"7`") {
		t.Errorf("anchor rendered the OLDER precedent entry")
	}
}

// TestNotifyStatusUpdateForRun_PrecedentGateClosedOmitted: once the recorded
// gate is no longer open (the captain decided), the section disappears rather
// than lingering as stale context.
func TestNotifyStatusUpdateForRun_PrecedentGateClosedOmitted(t *testing.T) {
	runID, gh, au, repoRuns, n := happyDepsWithStages(t)
	gate := parkPlanGate(repoRuns, runID, run.StageStateSucceeded)
	au.preSeed(runID, "precedent_surfaced", precedentSurfacedPayload(gate, 41))
	if body := renderedAnchor(t, gh, n, runID); strings.Contains(body, issuecomment.AnchorPrecedentHeading) {
		t.Errorf("a closed gate's precedent must not render:\n%s", body)
	}
}

// TestNotifyStatusUpdateForRun_PrecedentUnknownStageOmitted: an entry naming a
// stage the run does not have renders nothing.
func TestNotifyStatusUpdateForRun_PrecedentUnknownStageOmitted(t *testing.T) {
	runID, gh, au, repoRuns, n := happyDepsWithStages(t)
	parkPlanGate(repoRuns, runID, run.StageStateAwaitingApproval)
	au.preSeed(runID, "precedent_surfaced", precedentSurfacedPayload(uuid.New(), 41))
	if body := renderedAnchor(t, gh, n, runID); strings.Contains(body, issuecomment.AnchorPrecedentHeading) {
		t.Errorf("an entry for an unknown stage must not render:\n%s", body)
	}
}

// TestNotifyStatusUpdateForRun_PrecedentUndecodableSkipped: an undecodable
// newest payload is skipped (never fatal) and the next-newest renders.
func TestNotifyStatusUpdateForRun_PrecedentUndecodableSkipped(t *testing.T) {
	runID, gh, au, repoRuns, n := happyDepsWithStages(t)
	gate := parkPlanGate(repoRuns, runID, run.StageStateAwaitingApproval)
	au.preSeed(runID, "precedent_surfaced", precedentSurfacedPayload(gate, 41))
	au.preSeed(runID, "precedent_surfaced", map[string]any{"cited": "not-a-list", "stage_id": gate.String()})
	body := renderedAnchor(t, gh, n, runID)
	if !strings.Contains(body, issuecomment.AnchorPrecedentCitationMarker+"41`") {
		t.Errorf("undecodable newest entry must be skipped for the next-newest:\n%s", body)
	}
}

// TestNotifyStatusUpdateForRun_PrecedentEmptyAndCapped: an entry citing nothing
// renders no section, and an oversized cited list is capped at 3 lines.
func TestNotifyStatusUpdateForRun_PrecedentEmptyAndCapped(t *testing.T) {
	runID, gh, au, repoRuns, n := happyDepsWithStages(t)
	gate := parkPlanGate(repoRuns, runID, run.StageStateAwaitingApproval)
	au.preSeed(runID, "precedent_surfaced", precedentSurfacedPayload(gate))
	if body := renderedAnchor(t, gh, n, runID); strings.Contains(body, issuecomment.AnchorPrecedentHeading) {
		t.Errorf("an entry citing nothing must render no section:\n%s", body)
	}

	runID, gh, au, repoRuns, n = happyDepsWithStages(t)
	gate = parkPlanGate(repoRuns, runID, run.StageStateAwaitingApproval)
	au.preSeed(runID, "precedent_surfaced", precedentSurfacedPayload(gate, 1, 2, 3, 4, 5))
	body := renderedAnchor(t, gh, n, runID)
	if got := strings.Count(body, issuecomment.AnchorPrecedentCitationMarker); got != 3 {
		t.Errorf("cited lines = %d, want 3 (capped)", got)
	}
}

// TestNotifyStatusUpdateForRun_PartialDelivery pins E83.52 / #4085 end to end
// through the anchor: a plan artifact declaring delivery partial is decoded by
// loadAnchorPlans, copied into the current-plan view through
// plan.(*Plan).IsPartialDelivery, and rendered as the bold partial-delivery line
// carrying remaining_scope. A full (and an absent) delivery renders no such line.
func TestNotifyStatusUpdateForRun_PartialDelivery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delivery string
		scope    string
		wantLine bool
	}{
		{name: "partial", delivery: plan.DeliveryPartial, scope: "the merge-time comment lands in a later run", wantLine: true},
		{name: "full", delivery: plan.DeliveryFull, wantLine: false},
		{name: "absent", wantLine: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			planStageID := uuid.New()
			triggerRef := "issue:42"
			repoRuns := &fakeRuns{
				runs: map[uuid.UUID]*run.Run{runID: {
					ID: runID, Repo: "x/y", WorkflowID: "feature_change", State: run.StateRunning,
					TriggerSource: run.TriggerGitHubIssue, TriggerRef: &triggerRef, InstallationID: int64Ptr(99),
				}},
				stages: map[uuid.UUID][]*run.Stage{runID: {
					{ID: planStageID, RunID: runID, Type: run.StageTypePlan, State: run.StageStateSucceeded},
				}},
			}
			gh := &fakeGitHub{}
			au := &fakeAudit{}
			au.preSeedWithStage(runID, planStageID, "approval_submitted", map[string]any{"decision": "approve"})

			content, err := json.Marshal(plan.Plan{
				Summary:        "Ship the schema fields only.",
				Delivery:       tc.delivery,
				RemainingScope: tc.scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			arts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
				planStageID: {{ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, Content: content, CreatedAt: time.Unix(100, 0)}},
			}}
			n := issuecomment.New(issuecomment.Deps{
				GitHub: gh, Runs: repoRuns, Audit: au, Artifacts: arts,
				ExternalURL: "https://app.example",
				Now:         func() time.Time { return time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC) },
			})
			if err := n.NotifyStatusUpdateForRun(context.Background(), runID); err != nil {
				t.Fatalf("NotifyStatusUpdateForRun: %v", err)
			}
			if len(gh.calls) != 1 {
				t.Fatalf("expected 1 create call; got %d", len(gh.calls))
			}
			body := gh.calls[0].body
			const line = "**Partial delivery** — this run delivers only part of this issue; merging it is not meant to close the issue. " +
				"_Remaining scope: the merge-time comment lands in a later run_"
			if got := strings.Contains(body, line); got != tc.wantLine {
				t.Errorf("anchor carries the partial-delivery line = %v, want %v:\n%s", got, tc.wantLine, body)
			}
			if !tc.wantLine && strings.Contains(body, "Partial delivery") {
				t.Errorf("a non-partial plan must render no partial-delivery line:\n%s", body)
			}
		})
	}
}
