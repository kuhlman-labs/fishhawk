package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/onboarding"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// captureDispatcherLogs wires a JSON slog handler into d so tests
// can assert on the structured lines Handle emits.
func captureDispatcherLogs(d *Dispatcher) *bytes.Buffer {
	var buf bytes.Buffer
	d.Logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &buf
}

// --- MatchEvent table tests ---

func TestMatchEvent_BotSenderSkips(t *testing.T) {
	ev := Event{
		Type: "issues", Action: "labeled",
		Sender: "dependabot[bot]", SenderType: "Bot",
		InstallationID: 42, RawBody: []byte(`{}`),
	}
	got := MatchEvent(ev)
	if !got.Skip || !strings.Contains(got.Reason, "bot") {
		t.Errorf("got = %+v, want skip with bot reason", got)
	}
}

func TestMatchEvent_NoInstallationSkips(t *testing.T) {
	ev := Event{Type: "issues", Action: "labeled", InstallationID: 0}
	got := MatchEvent(ev)
	if !got.Skip || !strings.Contains(got.Reason, "installation") {
		t.Errorf("got = %+v, want skip with installation reason", got)
	}
}

func TestMatchEvent_UnrecognizedTypeSkips(t *testing.T) {
	ev := Event{Type: "deployment_status", InstallationID: 1, RawBody: []byte(`{}`)}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip", got)
	}
}

func TestMatchEvent_IssuesLabeled_FishhawkLabel(t *testing.T) {
	body := []byte(`{
		"issue": {"number": 1247},
		"label": {"name": "fishhawk"}
	}`)
	ev := Event{
		Type: "issues", Action: "labeled",
		InstallationID: 42, RawBody: body,
	}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got skip, want dispatch: %+v", got)
	}
	if got.WorkflowID != DefaultWorkflowID {
		t.Errorf("WorkflowID = %q", got.WorkflowID)
	}
	if got.TriggerSource != run.TriggerGitHubIssue {
		t.Errorf("TriggerSource = %q", got.TriggerSource)
	}
	if got.TriggerRef != "issue:1247" {
		t.Errorf("TriggerRef = %q", got.TriggerRef)
	}
	if got.IssueRef == nil || got.IssueRef.Number != 1247 {
		t.Errorf("IssueRef = %+v", got.IssueRef)
	}
}

// TestMatchIssue_CapturesIssueLabels pins the forge-authoritative label capture
// (E53.10 / #2361): the applies_to admission gate evaluates against these, so
// the union of issue.labels[] + the triggering label.name must be correct. The
// fixture DELIBERATELY omits the triggering `fishhawk` label from issue.labels[]
// to prove the union folds it in — the label-provenance assumption is a test,
// not a claim.
func TestMatchIssue_CapturesIssueLabels(t *testing.T) {
	body := []byte(`{
		"issue": {"number": 42, "labels": [{"name": "docs"}, {"name": "chore"}]},
		"label": {"name": "fishhawk"}
	}`)
	ev := Event{Type: "issues", Action: "labeled", InstallationID: 7, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip || got.IssueRef == nil {
		t.Fatalf("got = %+v, want a dispatch with an IssueRef", got)
	}
	labels := got.IssueRef.IssueLabels
	want := map[string]bool{"docs": true, "chore": true, "fishhawk": true}
	if len(labels) != len(want) {
		t.Fatalf("IssueLabels = %v, want the union %v (issue.labels + the triggering label)", labels, want)
	}
	for _, l := range labels {
		if !want[l] {
			t.Errorf("IssueLabels carries unexpected %q; got %v", l, labels)
		}
		delete(want, l)
	}
	if len(want) != 0 {
		t.Errorf("IssueLabels %v is missing %v — the triggering label must be unioned in even when issue.labels omits it", got.IssueRef.IssueLabels, want)
	}
}

// TestMatchIssueComment_CapturesIssueLabels pins the same capture on the
// /fishhawk run comment path. A comment carries no triggering label, so the
// captured set is exactly the issue's own labels.
func TestMatchIssueComment_CapturesIssueLabels(t *testing.T) {
	body := []byte(`{
		"comment": {"body": "/fishhawk run"},
		"issue": {"number": 88, "labels": [{"name": "docs"}]}
	}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 7, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip || got.IssueRef == nil {
		t.Fatalf("got = %+v, want a dispatch with an IssueRef", got)
	}
	if len(got.IssueRef.IssueLabels) != 1 || got.IssueRef.IssueLabels[0] != "docs" {
		t.Errorf("IssueLabels = %v, want [docs]", got.IssueRef.IssueLabels)
	}
}

// TestMatchIssueComment_UnlabelledIssue_CapturesEmptySet proves an unlabelled
// issue yields an EMPTY label set (not nil-as-match-all), which the admission
// gate reads fail-closed against a labels criterion.
func TestMatchIssueComment_UnlabelledIssue_CapturesEmptySet(t *testing.T) {
	body := []byte(`{"comment": {"body": "/fishhawk run"}, "issue": {"number": 5}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 7, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip || got.IssueRef == nil {
		t.Fatalf("got = %+v, want a dispatch", got)
	}
	if len(got.IssueRef.IssueLabels) != 0 {
		t.Errorf("IssueLabels = %v, want empty for an unlabelled issue", got.IssueRef.IssueLabels)
	}
}

func TestMatchEvent_IssuesLabeled_LabelMatchIsCaseInsensitive(t *testing.T) {
	body := []byte(`{"issue":{"number":1},"label":{"name":"FishHawk"}}`)
	ev := Event{Type: "issues", Action: "labeled", InstallationID: 1, RawBody: body}
	if MatchEvent(ev).Skip {
		t.Error("expected case-insensitive label match to dispatch")
	}
}

func TestMatchEvent_IssuesLabeled_OtherLabelSkips(t *testing.T) {
	body := []byte(`{"issue":{"number":1},"label":{"name":"bug"}}`)
	ev := Event{Type: "issues", Action: "labeled", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if !got.Skip || !strings.Contains(got.Reason, "fishhawk") {
		t.Errorf("got = %+v", got)
	}
}

func TestMatchEvent_IssuesNonLabeledActionSkips(t *testing.T) {
	body := []byte(`{"issue":{"number":1},"label":{"name":"fishhawk"}}`)
	ev := Event{Type: "issues", Action: "opened", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip on non-labeled action", got)
	}
}

func TestMatchEvent_IssuesPayloadParseFailureSkips(t *testing.T) {
	ev := Event{Type: "issues", Action: "labeled", InstallationID: 1, RawBody: []byte("{not json")}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v", got)
	}
}

func TestMatchEvent_IssuesMissingNumberSkips(t *testing.T) {
	body := []byte(`{"label":{"name":"fishhawk"}}`)
	ev := Event{Type: "issues", Action: "labeled", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v", got)
	}
}

func TestMatchEvent_IssueComment_Created_TriggerCommand(t *testing.T) {
	body := []byte(`{
		"comment": {"body": "/fishhawk run\n\nplease"},
		"issue":   {"number": 1247}
	}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 42, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want dispatch", got)
	}
	if got.TriggerRef != "issue:1247" {
		t.Errorf("TriggerRef = %q", got.TriggerRef)
	}
	if got.IssueRef == nil || got.IssueRef.Number != 1247 {
		t.Errorf("IssueRef = %+v", got.IssueRef)
	}
}

func TestMatchEvent_IssueComment_NoTriggerCommandSkips(t *testing.T) {
	body := []byte(`{"comment":{"body":"just chatting"},"issue":{"number":1}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if !got.Skip || !strings.Contains(got.Reason, "/fishhawk run") {
		t.Errorf("got = %+v", got)
	}
}

func TestMatchEvent_IssueComment_EditedSkips(t *testing.T) {
	body := []byte(`{"comment":{"body":"/fishhawk run"},"issue":{"number":1}}`)
	ev := Event{Type: "issue_comment", Action: "edited", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip on edit", got)
	}
}

func TestMatchEvent_IssueComment_ApproveCommand(t *testing.T) {
	body := []byte(`{"comment":{"body":"/fishhawk approve"},"issue":{"number":1247}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 42, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want match", got)
	}
	if got.Action != MatchActionApprove {
		t.Errorf("Action = %q, want approve", got.Action)
	}
	if got.IssueRef == nil || got.IssueRef.Number != 1247 {
		t.Errorf("IssueRef = %+v", got.IssueRef)
	}
	if got.CommentBody != "" {
		t.Errorf("CommentBody = %q, want empty", got.CommentBody)
	}
	if got.WorkflowID != "" {
		t.Errorf("WorkflowID should be empty for approve action; got %q", got.WorkflowID)
	}
}

func TestMatchEvent_IssueComment_RejectCommand_WithReason(t *testing.T) {
	body := []byte(`{"comment":{"body":"/fishhawk reject\n\nthe scope is too wide"},"issue":{"number":1247}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 42, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want match", got)
	}
	if got.Action != MatchActionReject {
		t.Errorf("Action = %q, want reject", got.Action)
	}
	if got.CommentBody != "the scope is too wide" {
		t.Errorf("CommentBody = %q", got.CommentBody)
	}
}

func TestMatchEvent_IssueComment_RunCommand_TaggedAction(t *testing.T) {
	body := []byte(`{"comment":{"body":"/fishhawk run"},"issue":{"number":1247}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 42, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want match", got)
	}
	if got.Action != MatchActionRun {
		t.Errorf("Action = %q, want run", got.Action)
	}
	if got.WorkflowID != DefaultWorkflowID {
		t.Errorf("WorkflowID = %q", got.WorkflowID)
	}
}

func TestMatchEvent_IssueComment_NonCommandBodyMentioningCommand_Skips(t *testing.T) {
	// Quoted-reply guard: "/fishhawk approve" inside prose must not
	// classify as a command. Only commands at the start of the
	// trimmed body fire.
	body := []byte(`{"comment":{"body":"Should I /fishhawk approve here?"},"issue":{"number":1}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip", got)
	}
}

func TestMatchEvent_IssueComment_NotMistakenForLongerCommandPrefix(t *testing.T) {
	// "/fishhawk runner" is not "/fishhawk run" — the next byte
	// after the command word must be whitespace or end-of-string.
	body := []byte(`{"comment":{"body":"/fishhawk runner"},"issue":{"number":1}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip", got)
	}
}

// --- MatchEvent: issue_comment reply-pattern approvals (E17.3 / #338) ---

func TestMatchEvent_IssueComment_ApproveCommand_TaggedSlashSource(t *testing.T) {
	body := []byte(`{"comment":{"body":"/fishhawk approve"},"issue":{"number":42}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want match", got)
	}
	if got.ApprovalSource != ApprovalSourceSlash {
		t.Errorf("ApprovalSource = %q, want %q", got.ApprovalSource, ApprovalSourceSlash)
	}
}

func TestMatchEvent_IssueComment_ReplyPatternApproval(t *testing.T) {
	// Pattern matrix — each variant must classify as a reply-comment
	// approval with the right Source tag. Trailing text becomes the
	// optional comment.
	cases := []struct {
		name      string
		body      string
		wantTrail string
	}{
		{"plus-one-bare", "+1", ""},
		{"plus-one-trailing", "+1 looks good", "looks good"},
		{"thumbs-up-emoji", "👍", ""},
		{"plus-one-emoji-shortcode", ":+1:", ""},
		{"lgtm-lowercase", "lgtm", ""},
		{"lgtm-uppercase", "LGTM", ""},
		{"lgtm-trailing-multiline", "lgtm\n\nbut watch the retry cap", "but watch the retry cap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"comment": map[string]any{"body": tc.body},
				"issue":   map[string]any{"number": 42},
			})
			ev := Event{Type: "issue_comment", Action: "created", InstallationID: 1, RawBody: raw}
			got := MatchEvent(ev)
			if got.Skip {
				t.Fatalf("got = %+v, want match", got)
			}
			if got.Action != MatchActionApprove {
				t.Errorf("Action = %q, want approve", got.Action)
			}
			if got.ApprovalSource != ApprovalSourceReplyComment {
				t.Errorf("ApprovalSource = %q, want %q", got.ApprovalSource, ApprovalSourceReplyComment)
			}
			if got.IssueRef == nil || got.IssueRef.Number != 42 {
				t.Errorf("IssueRef = %+v", got.IssueRef)
			}
			if got.CommentBody != tc.wantTrail {
				t.Errorf("CommentBody = %q, want %q", got.CommentBody, tc.wantTrail)
			}
		})
	}
}

func TestMatchEvent_IssueComment_ReplyPattern_OnlyMatchesAtStart(t *testing.T) {
	// "Should we lgtm this?" must NOT classify as a reply-pattern
	// approval — the pattern must anchor the body. Same posture as
	// the slash command's quoted-reply guard.
	cases := []string{
		"Should we lgtm this?",
		"hmm, +1 maybe later",
		"see https://example.com/+1",
		"+10 percent improvement",
	}
	for _, body := range cases {
		t.Run(body, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"comment": map[string]any{"body": body},
				"issue":   map[string]any{"number": 1},
			})
			ev := Event{Type: "issue_comment", Action: "created", InstallationID: 1, RawBody: raw}
			got := MatchEvent(ev)
			if !got.Skip {
				t.Errorf("body %q should not match approval-reply patterns; got %+v", body, got)
			}
		})
	}
}

func TestMatchEvent_IssueComment_SlashCommandWinsOverReplyPattern(t *testing.T) {
	// "/fishhawk approve lgtm" — the slash matcher fires first; the
	// trailing "lgtm" goes into CommentBody rather than triggering
	// the reply-pattern arm. Source is Slash.
	body := []byte(`{"comment":{"body":"/fishhawk approve lgtm"},"issue":{"number":42}}`)
	ev := Event{Type: "issue_comment", Action: "created", InstallationID: 1, RawBody: body}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want match", got)
	}
	if got.Action != MatchActionApprove {
		t.Errorf("Action = %q, want approve", got.Action)
	}
	if got.ApprovalSource != ApprovalSourceSlash {
		t.Errorf("ApprovalSource = %q, want slash", got.ApprovalSource)
	}
	if got.CommentBody != "lgtm" {
		t.Errorf("CommentBody = %q, want lgtm", got.CommentBody)
	}
}

// TestHandle_ReplyPatternApprove_RoutesWithSource is the dispatch
// integration: a reply-pattern comment lands on Handle, which
// forwards an ApprovalCommandParams carrying Source=ReplyComment to
// the handler. The handler's behavior for that source is server-
// side (issue_approval.go) and tested separately.
func TestHandle_ReplyPatternApprove_RoutesWithSource(t *testing.T) {
	d, _, _, _ := newDispatcherWithStubs(t)
	stub := &stubApprovalHandler{}
	d.ApprovalHandler = stub

	body := []byte(`{"comment":{"body":"+1"},"issue":{"number":42}}`)
	if err := d.Handle(context.Background(), Event{
		Type: "issue_comment", Action: "created", InstallationID: 99, Sender: "alice",
		Repo: "x/y", RawBody: body,
	}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(stub.calls) != 1 {
		t.Fatalf("expected 1 approval call; got %d", len(stub.calls))
	}
	got := stub.calls[0]
	if got.Source != ApprovalSourceReplyComment {
		t.Errorf("Source = %q, want reply_comment", got.Source)
	}
	if got.Decision != MatchActionApprove {
		t.Errorf("Decision = %q", got.Decision)
	}
	if got.IssueNumber != 42 {
		t.Errorf("IssueNumber = %d", got.IssueNumber)
	}
	if got.SenderLogin != "alice" {
		t.Errorf("SenderLogin = %q", got.SenderLogin)
	}
}

// TestHandle_ApprovalForwardsForgeAndCredentialRef pins that
// handleApprovalCommand threads ev.Forge + ev.CredentialRef into the
// ApprovalCommandParams for a GitLab-sourced note (E45.19 / #2036),
// and leaves BOTH empty for a GitHub event so the GitHub path stays
// byte-for-byte unchanged.
func TestHandle_ApprovalForwardsForgeAndCredentialRef(t *testing.T) {
	t.Run("gitlab note forwards forge + credential ref", func(t *testing.T) {
		d, _, _, _ := newDispatcherWithStubs(t)
		stub := &stubApprovalHandler{}
		d.ApprovalHandler = stub

		if err := d.Handle(context.Background(), Event{
			Type:          "note",
			Forge:         ForgeGitLab,
			CredentialRef: "gitlab:5",
			Sender:        "root",
			Repo:          "gitlab-org/gitlab-test",
			RawBody:       []byte(glNoteFixture),
		}); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(stub.calls) != 1 {
			t.Fatalf("expected 1 approval call; got %d", len(stub.calls))
		}
		got := stub.calls[0]
		if got.Forge != ForgeGitLab {
			t.Errorf("Forge = %q, want %q", got.Forge, ForgeGitLab)
		}
		if got.CredentialRef != "gitlab:5" {
			t.Errorf("CredentialRef = %q, want gitlab:5", got.CredentialRef)
		}
		if got.Decision != MatchActionApprove {
			t.Errorf("Decision = %q, want approve", got.Decision)
		}
	})

	t.Run("github comment leaves forge + credential ref empty", func(t *testing.T) {
		d, _, _, _ := newDispatcherWithStubs(t)
		stub := &stubApprovalHandler{}
		d.ApprovalHandler = stub

		body := []byte(`{"comment":{"body":"/fishhawk approve"},"issue":{"number":42}}`)
		if err := d.Handle(context.Background(), Event{
			Type: "issue_comment", Action: "created", InstallationID: 99, Sender: "alice",
			Repo: "x/y", RawBody: body,
		}); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(stub.calls) != 1 {
			t.Fatalf("expected 1 approval call; got %d", len(stub.calls))
		}
		got := stub.calls[0]
		if got.Forge != "" {
			t.Errorf("Forge = %q, want empty for GitHub", got.Forge)
		}
		if got.CredentialRef != "" {
			t.Errorf("CredentialRef = %q, want empty for GitHub", got.CredentialRef)
		}
	})
}

// --- MatchEvent: workflow_run ---

func workflowRunBody(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	defaults := map[string]any{
		"id":          int64(987654321),
		"path":        ".github/workflows/fishhawk.yml",
		"conclusion":  "failure",
		"status":      "completed",
		"event":       "workflow_dispatch",
		"head_branch": "main",
		"head_sha":    "abc123",
	}
	for k, v := range fields {
		defaults[k] = v
	}
	body, _ := json.Marshal(map[string]any{"workflow_run": defaults})
	return body
}

func TestMatchEvent_WorkflowRun_FailureCompleted_Matches(t *testing.T) {
	ev := Event{
		Type: "workflow_run", Action: "completed", InstallationID: 42,
		RawBody: workflowRunBody(t, nil),
	}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want match", got)
	}
	if got.Action != MatchActionRunnerActionFailed {
		t.Errorf("Action = %q, want runner_action_failed", got.Action)
	}
	if got.WorkflowRunID != 987654321 {
		t.Errorf("WorkflowRunID = %d", got.WorkflowRunID)
	}
	if got.WorkflowRunConclusion != "failure" {
		t.Errorf("WorkflowRunConclusion = %q", got.WorkflowRunConclusion)
	}
}

func TestMatchEvent_WorkflowRun_NonTerminalAction_Skips(t *testing.T) {
	ev := Event{
		Type: "workflow_run", Action: "in_progress", InstallationID: 42,
		RawBody: workflowRunBody(t, nil),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip on non-terminal action", got)
	}
}

func TestMatchEvent_WorkflowRun_SuccessConclusion_Skips(t *testing.T) {
	ev := Event{
		Type: "workflow_run", Action: "completed", InstallationID: 42,
		RawBody: workflowRunBody(t, map[string]any{"conclusion": "success"}),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip on successful run", got)
	}
}

func TestMatchEvent_WorkflowRun_OtherConclusionsSkip(t *testing.T) {
	for _, c := range []string{"neutral", "skipped", "", "unknown_future_value"} {
		t.Run(c, func(t *testing.T) {
			ev := Event{
				Type: "workflow_run", Action: "completed", InstallationID: 42,
				RawBody: workflowRunBody(t, map[string]any{"conclusion": c}),
			}
			got := MatchEvent(ev)
			if !got.Skip {
				t.Errorf("conclusion=%q got = %+v, want skip", c, got)
			}
		})
	}
}

func TestMatchEvent_WorkflowRun_FailedConclusionsMatch(t *testing.T) {
	for _, c := range []string{"failure", "timed_out", "cancelled", "action_required", "startup_failure", "stale"} {
		t.Run(c, func(t *testing.T) {
			ev := Event{
				Type: "workflow_run", Action: "completed", InstallationID: 42,
				RawBody: workflowRunBody(t, map[string]any{"conclusion": c}),
			}
			got := MatchEvent(ev)
			if got.Skip {
				t.Errorf("conclusion=%q should match; got skip: %s", c, got.Reason)
			}
			if got.WorkflowRunConclusion != c {
				t.Errorf("WorkflowRunConclusion = %q, want %q", got.WorkflowRunConclusion, c)
			}
		})
	}
}

func TestMatchEvent_WorkflowRun_OtherWorkflowFile_Skips(t *testing.T) {
	// A failing CI workflow on the same repo isn't Fishhawk's
	// concern — only the runner action's failures route here.
	ev := Event{
		Type: "workflow_run", Action: "completed", InstallationID: 42,
		RawBody: workflowRunBody(t, map[string]any{"path": ".github/workflows/ci.yml"}),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip for non-fishhawk workflow", got)
	}
}

func TestMatchEvent_BranchProtectionRule_AcknowledgedAsSkip(t *testing.T) {
	// #251: the dispatcher recognizes branch_protection_rule events
	// so the receiver returns 200 with a structured skip-reason
	// rather than silently routing through the unknown-event path.
	// v0 reads protection per-run (no cache to bust) so the action
	// is a no-op; the contract here is "acknowledged".
	body, _ := json.Marshal(map[string]any{
		"action":       "edited",
		"installation": map[string]any{"id": 99},
		"repository":   map[string]any{"full_name": "x/y"},
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	ev, _ := ParseEvent("branch_protection_rule", "deliv-bp1", body)
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("Skip = false, want true")
	}
	if !strings.Contains(got.Reason, "branch_protection_rule") ||
		!strings.Contains(got.Reason, "v0 reads protection per-run") {
		t.Errorf("Reason = %q (want named-event + per-run hint)", got.Reason)
	}
}

func TestMatchEvent_RepositoryRuleset_AcknowledgedAsSkip(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"action":       "created",
		"installation": map[string]any{"id": 99},
		"repository":   map[string]any{"full_name": "x/y"},
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	ev, _ := ParseEvent("repository_ruleset", "deliv-rs1", body)
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("Skip = false, want true")
	}
	if !strings.Contains(got.Reason, "repository_ruleset") ||
		!strings.Contains(got.Reason, "v0 reads protection per-run") {
		t.Errorf("Reason = %q (want named-event + per-run hint)", got.Reason)
	}
}

func TestMatchEvent_WorkflowRun_NonDispatchEvent_Skips(t *testing.T) {
	// A `push`-triggered run of fishhawk.yml (e.g. the customer
	// committed something that triggered the workflow on their
	// own) isn't ours to react to.
	ev := Event{
		Type: "workflow_run", Action: "completed", InstallationID: 42,
		RawBody: workflowRunBody(t, map[string]any{"event": "push"}),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip for non-dispatch event", got)
	}
}

// --- MatchEvent: check_run (#278) ---

// checkRunBody builds a check_run.completed payload with sensible
// defaults (failure conclusion on a non-fishhawk_audit_complete
// check, attached to PR #42). Tests override individual fields via
// `fields` — same pattern as workflowRunBody above.
func checkRunBody(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	defaults := map[string]any{
		"name":       "ci/build",
		"head_sha":   "abc123",
		"conclusion": "failure",
		"status":     "completed",
		"pull_requests": []map[string]any{
			{"number": 42},
		},
	}
	for k, v := range fields {
		defaults[k] = v
	}
	body, _ := json.Marshal(map[string]any{"check_run": defaults})
	return body
}

func TestMatchEvent_CheckRun_FailureCompleted_Matches(t *testing.T) {
	ev := Event{
		Type: "check_run", Action: "completed", InstallationID: 42,
		RawBody: checkRunBody(t, nil),
	}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want match for failure on a required check", got)
	}
	if got.Action != MatchActionCIFailureRetry {
		t.Errorf("Action = %q, want ci_failure_retry", got.Action)
	}
	if got.CheckRunRef == nil {
		t.Fatal("CheckRunRef should be populated for ci_failure_retry")
	}
	if got.CheckRunRef.PRNumber != 42 || got.CheckRunRef.HeadSHA != "abc123" {
		t.Errorf("CheckRunRef = %+v", got.CheckRunRef)
	}
	if got.CheckRunRef.CheckName != "ci/build" || got.CheckRunRef.Conclusion != "failure" {
		t.Errorf("CheckRunRef name/conclusion = %q/%q", got.CheckRunRef.CheckName, got.CheckRunRef.Conclusion)
	}
}

func TestMatchEvent_CheckRun_FailureBucketMatches(t *testing.T) {
	// Every conclusion in the closed "fail" bucket (per
	// stagecheck.DeriveState) should fire the retry trigger.
	// Sharing the same set keeps the SPA's failing-check pill
	// consistent with what triggers a retry — operators can
	// predict from the SPA which failures will fire.
	for _, c := range []string{"failure", "timed_out", "cancelled", "action_required", "stale", "startup_failure"} {
		t.Run(c, func(t *testing.T) {
			ev := Event{
				Type: "check_run", Action: "completed", InstallationID: 42,
				RawBody: checkRunBody(t, map[string]any{"conclusion": c}),
			}
			got := MatchEvent(ev)
			if got.Skip {
				t.Errorf("conclusion %q skipped: %s", c, got.Reason)
			}
			if got.Action != MatchActionCIFailureRetry {
				t.Errorf("conclusion %q Action = %q", c, got.Action)
			}
		})
	}
}

func TestMatchEvent_CheckRun_NonFailureConclusionsSkip(t *testing.T) {
	// success / neutral / skipped are explicitly not failures.
	// Skipping silently is the right behavior — we don't want to
	// retry on a green check.
	for _, c := range []string{"success", "neutral", "skipped"} {
		t.Run(c, func(t *testing.T) {
			ev := Event{
				Type: "check_run", Action: "completed", InstallationID: 42,
				RawBody: checkRunBody(t, map[string]any{"conclusion": c}),
			}
			got := MatchEvent(ev)
			if !got.Skip {
				t.Errorf("conclusion %q matched (want skip): %+v", c, got)
			}
		})
	}
}

func TestMatchEvent_CheckRun_FishhawkAuditComplete_Skips(t *testing.T) {
	// Retrying the agent won't fix Fishhawk's own audit gaps
	// (missing plan, foreign commit, etc.); that's #229's job.
	// Explicit guard so a flapping audit-complete check doesn't
	// pull an infinite retry chain.
	ev := Event{
		Type: "check_run", Action: "completed", InstallationID: 42,
		RawBody: checkRunBody(t, map[string]any{"name": "fishhawk_audit_complete"}),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Fatalf("got = %+v, want skip for fishhawk_audit_complete", got)
	}
	if !strings.Contains(got.Reason, "fishhawk_audit_complete") {
		t.Errorf("Reason should name the offending check: %q", got.Reason)
	}
}

func TestMatchEvent_CheckRun_NonCompletedAction_Skips(t *testing.T) {
	// `created` / `rerequested` actions fire too — we only care
	// about the terminal `completed` event.
	for _, action := range []string{"created", "rerequested", "requested_action"} {
		t.Run(action, func(t *testing.T) {
			ev := Event{
				Type: "check_run", Action: action, InstallationID: 42,
				RawBody: checkRunBody(t, nil),
			}
			got := MatchEvent(ev)
			if !got.Skip {
				t.Errorf("action %q matched (want skip): %+v", action, got)
			}
		})
	}
}

func TestMatchEvent_CheckRun_NoPullRequests_Skips(t *testing.T) {
	// Org-level checks, scheduled scans, etc. arrive with an empty
	// pull_requests[]; nothing to retry against.
	ev := Event{
		Type: "check_run", Action: "completed", InstallationID: 42,
		RawBody: checkRunBody(t, map[string]any{"pull_requests": []map[string]any{}}),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Fatalf("got = %+v, want skip when pull_requests[] empty", got)
	}
	if !strings.Contains(got.Reason, "pull_requests") {
		t.Errorf("Reason should name the missing field: %q", got.Reason)
	}
}

func TestMatchEvent_CheckRun_MalformedPayload_Skips(t *testing.T) {
	ev := Event{
		Type: "check_run", Action: "completed", InstallationID: 42,
		RawBody: []byte("{not json"),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip on parse failure", got)
	}
}

func TestMatchEvent_CheckRun_ZeroPRNumber_Skips(t *testing.T) {
	// Defensive: GitHub *should* never deliver pull_requests with
	// a zero number, but the matcher refuses to forward bogus data
	// downstream to the handler.
	ev := Event{
		Type: "check_run", Action: "completed", InstallationID: 42,
		RawBody: checkRunBody(t, map[string]any{
			"pull_requests": []map[string]any{{"number": 0}},
		}),
	}
	got := MatchEvent(ev)
	if !got.Skip {
		t.Errorf("got = %+v, want skip on zero pr number", got)
	}
}

// --- Dispatcher.Handle tests with stubs ---

// stubGitHub is a minimal GitHubAPI for handler tests. Each call
// returns the configured response or err; the recorder fields let
// tests assert on the request shape.
type stubGitHub struct {
	mu sync.Mutex

	specContent  []byte
	specSHA      string
	specErr      error
	dispatchErr  error
	dispatchCall struct {
		scope forge.CredentialScope
		repo  forge.RepoRef
		file  string
		ref   string
		args  githubclient.DispatchInputs
	}
	specCalls     int
	dispatchCalls int

	// workflowRun is what GetWorkflowRun returns; nil + non-nil err
	// when the lookup should fail.
	workflowRun     *githubclient.WorkflowRun
	workflowRunErr  error
	workflowRunCall struct {
		runID int64
	}
	workflowRunCalls int

	// branchProtection / branchProtectionErr drive
	// GetBranchProtection (#251). Default zero-value returns an
	// empty protection — combine with rulesets to build a
	// no-protection-anywhere refusal scenario.
	branchProtection      *forge.BranchProtection
	branchProtectionErr   error
	branchProtectionCalls int
	// rulesets / rulesetsErr drive ListRulesetRequiredChecksForDefault
	// (#251 / #2506). Default zero-value returns an empty list that is
	// authoritative (rulesetsAuth) so existing snapshot tests behave as
	// before; a test flips rulesetsAuth to false to exercise the
	// non-authoritative arm.
	rulesets              []forge.RulesetRequiredCheck
	rulesetsErr           error
	rulesetsAuthSet       bool
	rulesetsAuth          bool
	rulesetsCalls         int
	rulesetsBranch        string
	rulesetsDefaultBranch string
}

func (s *stubGitHub) GetWorkflowSpec(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, _ string) (*githubclient.FileContent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.specCalls++
	if s.specErr != nil {
		return nil, s.specErr
	}
	return &githubclient.FileContent{Content: s.specContent, SHA: s.specSHA}, nil
}

func (s *stubGitHub) DispatchWorkflow(_ context.Context, scope forge.CredentialScope,
	repo forge.RepoRef, file, ref string, args githubclient.DispatchInputs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatchCalls++
	s.dispatchCall.scope = scope
	s.dispatchCall.repo = repo
	s.dispatchCall.file = file
	s.dispatchCall.ref = ref
	s.dispatchCall.args = args
	return s.dispatchErr
}

func (s *stubGitHub) GetWorkflowRun(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, runID int64) (*githubclient.WorkflowRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workflowRunCalls++
	s.workflowRunCall.runID = runID
	if s.workflowRunErr != nil {
		return nil, s.workflowRunErr
	}
	return s.workflowRun, nil
}

func (s *stubGitHub) GetBranchProtection(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, _ string) (*forge.BranchProtection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.branchProtectionCalls++
	if s.branchProtectionErr != nil {
		return nil, s.branchProtectionErr
	}
	if s.branchProtection != nil {
		return s.branchProtection, nil
	}
	return &forge.BranchProtection{}, nil
}

func (s *stubGitHub) ListRulesetRequiredChecksForDefault(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, branch, defaultBranch string) ([]forge.RulesetRequiredCheck, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rulesetsCalls++
	s.rulesetsBranch = branch
	s.rulesetsDefaultBranch = defaultBranch
	if s.rulesetsErr != nil {
		return nil, false, s.rulesetsErr
	}
	// Default to authoritative so existing snapshot tests are unchanged;
	// a test opts into the non-authoritative arm via rulesetsAuthSet.
	auth := true
	if s.rulesetsAuthSet {
		auth = s.rulesetsAuth
	}
	return s.rulesets, auth, nil
}

// stubRuns is a tiny in-memory run.Repository covering the
// methods Dispatcher.Handle uses: CreateRun, CreateStage,
// TransitionStage. Other methods stay "not used" so accidental
// reads in the dispatcher path are loud.
type stubRuns struct {
	mu            sync.Mutex
	created       []*run.Run
	createdStages []*run.Stage
	transitions   []stubStageTransition
	createErr     error
	// listErr, when set, makes ListRuns fail — the candidate-lookup degrade
	// path the GitLab CI-retry handler must survive without a 5xx.
	listErr error
	// listStagesErr, when set, makes ListStagesForRun fail — the per-candidate
	// head-SHA lookup fault the GitLab correlation walk must skip past.
	listStagesErr error
	// listCalls counts ListRuns invocations, so a test can assert a guard runs
	// BEFORE the candidate query rather than merely discarding its result.
	// Incremented under mu (like every other field here) so it is safe under
	// -race even when the racing-deliveries test drives concurrent calls.
	listCalls int
	// createErrQueue is popped one entry per CreateRun call before
	// createErr is consulted, so a test can make the FIRST create succeed
	// and a LATER one lose the runs_retry_child_once_idx race (a nil entry
	// means "succeed"). Postgres is the real arbiter; this reproduces the
	// loser's error shape via run.ErrRetryChildDuplicate.
	createErrQueue []error
	createStageErr error
	transitionErr  error
	// decomposedProbeErr, when set, fails ONLY a ListRuns call that carries a
	// DecomposedFrom filter — the decomposition-children probe
	// (decomposedParentSkipReason). listErr cannot serve: it fails the PR and
	// candidate lookups first, so a probe-failure fixture would never reach the
	// probe.
	decomposedProbeErr error
}

type stubStageTransition struct {
	StageID uuid.UUID
	To      run.StageState
}

func (s *stubRuns) CreateRun(_ context.Context, p run.CreateRunParams) (*run.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.createErrQueue) > 0 {
		err := s.createErrQueue[0]
		s.createErrQueue = s.createErrQueue[1:]
		if err != nil {
			return nil, err
		}
	}
	if s.createErr != nil {
		return nil, s.createErr
	}
	r := &run.Run{
		ID:             uuid.New(),
		Repo:           p.Repo,
		WorkflowID:     p.WorkflowID,
		WorkflowSHA:    p.WorkflowSHA,
		TriggerSource:  p.TriggerSource,
		TriggerRef:     p.TriggerRef,
		InstallationID: p.InstallationID,
		// InstallationRef is the ADR-057 / ADR-058 forge-neutral credential
		// ref (migration 0076). Carried so the GitLab dispatch assertions
		// witness the stamped "gitlab:<project_id>" rather than passing
		// vacuously against a fake that dropped it.
		InstallationRef:        p.InstallationRef,
		ParentRunID:            p.ParentRunID,
		DecomposedFrom:         p.DecomposedFrom,
		SliceIndex:             p.SliceIndex,
		RequiredChecksSnapshot: p.RequiredChecksSnapshot,
		WorkflowSpec:           p.WorkflowSpec,
		RetryAttempt:           p.RetryAttempt,
		MaxRetriesSnapshot:     p.MaxRetriesSnapshot,
		RunnerKind:             p.RunnerKind,
		// Carry the minted working_dir through (E48.100 / #2547) so the
		// retry-inheritance assertion can witness it. IssueContext is
		// carried for the same reason (E67.17 / #2589 delta 2): a fake
		// that drops the field makes the assertion pass vacuously.
		IssueContext: p.IssueContext,
		WorkingDir:   p.WorkingDir,
		// Carry the persisted grooming determination (E54.13 / #2806)
		// verbatim — nil stays nil — so the stamp assertions read the
		// STORED row rather than passing vacuously against a fake that
		// dropped the field.
		RequiresCharter: p.RequiresCharter,
		// Carry the run-admission document base commit (E55.7 / #3746)
		// verbatim — nil stays nil — so the stamp assertions read the
		// STORED row, not a fake that dropped the field.
		DocumentBaseCommit: p.DocumentBaseCommit,
		State:              run.StatePending,
		CreatedAt:          time.Now().UTC(),
		UpdatedAt:          time.Now().UTC(),
	}
	s.created = append(s.created, r)
	return r, nil
}

func (s *stubRuns) CreateStage(_ context.Context, p run.CreateStageParams) (*run.Stage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.createStageErr != nil {
		return nil, s.createStageErr
	}
	st := &run.Stage{
		ID:               uuid.New(),
		RunID:            p.RunID,
		Sequence:         p.Sequence,
		Type:             p.Type,
		ExecutorKind:     p.ExecutorKind,
		ExecutorRef:      p.ExecutorRef,
		State:            run.StageStatePending,
		GateSLA:          p.GateSLA,
		RequiresApproval: p.RequiresApproval,
		Gate:             p.Gate,
		CreatedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
	}
	s.createdStages = append(s.createdStages, st)
	return st, nil
}

func (s *stubRuns) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, _ *run.StageCompletion) (*run.Stage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transitionErr != nil {
		return nil, s.transitionErr
	}
	s.transitions = append(s.transitions, stubStageTransition{StageID: id, To: to})
	for _, st := range s.createdStages {
		if st.ID == id {
			st.State = to
			return st, nil
		}
	}
	return nil, run.ErrNotFound
}

func (s *stubRuns) GetRun(context.Context, uuid.UUID) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (s *stubRuns) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}
func (s *stubRuns) ListRuns(_ context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls++
	if s.decomposedProbeErr != nil && f.DecomposedFrom != nil {
		return nil, s.decomposedProbeErr
	}
	if s.listErr != nil {
		return nil, s.listErr
	}
	out := make([]*run.Run, 0, len(s.created))
	// Mirror the SQL: created_at DESC tiebreak by id DESC. The
	// dispatcher's parent-finder reads the first non-terminal row,
	// so newest-first ordering matters. Tests append in order so
	// reverse iteration is enough.
	for i := len(s.created) - 1; i >= 0; i-- {
		r := s.created[i]
		if f.Repo != "" && r.Repo != f.Repo {
			continue
		}
		if f.TriggerRef != nil {
			if r.TriggerRef == nil || *r.TriggerRef != *f.TriggerRef {
				continue
			}
		}
		if f.PullRequestURL != nil {
			if r.PullRequestURL == nil || *r.PullRequestURL != *f.PullRequestURL {
				continue
			}
		}
		// RunnerKind narrows the GitLab CI-retry candidate set to
		// gitlab_ci runs (E45.22 / #2043); the GitHub paths pass nil.
		if f.RunnerKind != nil && r.RunnerKind != *f.RunnerKind {
			continue
		}
		// DecomposedFrom narrows to the slice children of one parent — the
		// decomposition probe. Mirrors the SQL: a row with no parent never
		// matches, and a row decomposed from a DIFFERENT parent does not match.
		if f.DecomposedFrom != nil {
			if r.DecomposedFrom == nil || *r.DecomposedFrom != *f.DecomposedFrom {
				continue
			}
		}
		out = append(out, r)
	}
	return out, nil
}
func (s *stubRuns) TransitionRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (s *stubRuns) RetryRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (s *stubRuns) SetRunPullRequestURL(context.Context, uuid.UUID, string) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (s *stubRuns) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.createdStages {
		if st.ID == id {
			return st, nil
		}
	}
	return nil, run.ErrNotFound
}
func (s *stubRuns) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listStagesErr != nil {
		return nil, s.listStagesErr
	}
	var out []*run.Stage
	for _, st := range s.createdStages {
		if st.RunID == runID {
			out = append(out, st)
		}
	}
	return out, nil
}
func (s *stubRuns) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (s *stubRuns) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (s *stubRuns) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (s *stubRuns) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (s *stubRuns) RetryStage(context.Context, uuid.UUID, run.StageState) (*run.Stage, error) {
	return nil, errors.New("not used")
}

// stubArtifacts is a tiny in-memory artifact.Repository covering
// just ListForStage — the CI-retry dedup path is the only consumer
// in the dispatcher.
type stubArtifacts struct {
	mu      sync.Mutex
	byStage map[uuid.UUID][]*artifact.Artifact
}

func (s *stubArtifacts) add(stageID uuid.UUID, a *artifact.Artifact) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byStage == nil {
		s.byStage = map[uuid.UUID][]*artifact.Artifact{}
	}
	s.byStage[stageID] = append(s.byStage[stageID], a)
}

func (s *stubArtifacts) Create(context.Context, artifact.CreateParams) (*artifact.Artifact, error) {
	return nil, errors.New("not used")
}
func (s *stubArtifacts) Get(context.Context, uuid.UUID) (*artifact.Artifact, error) {
	return nil, errors.New("not used")
}
func (s *stubArtifacts) GetByHash(context.Context, uuid.UUID, string) (*artifact.Artifact, error) {
	return nil, errors.New("not used")
}
func (s *stubArtifacts) ListForStage(_ context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byStage[stageID], nil
}

// stubAudit captures every AppendChained call so tests can assert
// audit-entry shape and category.
type stubAudit struct {
	mu             sync.Mutex
	appended       []audit.ChainAppendParams
	globalAppended []audit.GlobalChainAppendParams
	appendErr      error
	// seeded is the run-chained ledger ListForRunByCategory reads (#4706):
	// entries are matched on (RunID, Category).
	seeded []*audit.Entry
	// listByCategoryErrCategory injects a ListForRunByCategory error for
	// EXACTLY this category — the same name and single-category semantics as
	// the server package's auditFake field. It is never a global error, so
	// AppendChained and every other consumer of this fake stays healthy.
	listByCategoryErrCategory string
	// listCalls counts ListForRunByCategory calls, so a test can prove the
	// head lookup was (or was not) reached.
	listCalls int
}

func (s *stubAudit) Append(context.Context, audit.AppendParams) (*audit.Entry, error) {
	return nil, errors.New("not used")
}

func (s *stubAudit) ChainsByParent(_ context.Context, _ uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return nil, nil
}
func (s *stubAudit) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appendErr != nil {
		return nil, s.appendErr
	}
	s.appended = append(s.appended, p)
	rid := p.RunID
	return &audit.Entry{ID: uuid.New(), RunID: &rid}, nil
}

func (s *stubAudit) AppendGlobalChained(_ context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appendErr != nil {
		return nil, s.appendErr
	}
	s.globalAppended = append(s.globalAppended, p)
	return &audit.Entry{ID: uuid.New()}, nil
}
func (s *stubAudit) ListGlobal(context.Context) ([]*audit.Entry, error) {
	return nil, errors.New("not used")
}

func (s *stubAudit) ListGlobalByAccount(context.Context, *uuid.UUID) ([]*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (s *stubAudit) ListAll(context.Context, audit.ListAllParams) ([]*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (s *stubAudit) Get(context.Context, uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (s *stubAudit) ListForRun(context.Context, uuid.UUID) ([]*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (s *stubAudit) LastForRun(context.Context, uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not used")
}
func (s *stubAudit) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls++
	if s.listByCategoryErrCategory != "" && category == s.listByCategoryErrCategory {
		return nil, fmt.Errorf("stubAudit: injected ListForRunByCategory(%s) failure", category)
	}
	var out []*audit.Entry
	for _, e := range s.seeded {
		if e.RunID != nil && *e.RunID == runID && e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

// validSpec is the canonical workflow YAML used in dispatcher
// tests. Mirrors MVP_SPEC §4.2 in shape but with minimal content.
const validSpec = `version: "0.3"
roles:
  tech_lead:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
            sla: 4_business_hours
`

func newDispatcherWithStubs(t *testing.T) (*Dispatcher, *stubGitHub, *stubRuns, *stubAudit) {
	t.Helper()
	gh := &stubGitHub{
		specContent: []byte(validSpec),
		specSHA:     "feedf00d",
		// Default to a protected branch so the dispatcher doesn't
		// refuse every test run on the post-#251 protection check.
		// Tests that exercise the no-protection refusal path zero
		// this out explicitly.
		branchProtection: &forge.BranchProtection{
			RequiredStatusCheckContexts: []string{"ci/build"},
		},
	}
	runs := &stubRuns{}
	au := &stubAudit{}
	d := &Dispatcher{
		GitHub: gh,
		Runs:   runs,
		Audit:  au,
		Now:    func() time.Time { return time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC) },
	}
	return d, gh, runs, au
}

func issueLabeledEvent(t *testing.T) Event {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"action": "labeled",
		"issue":  map[string]any{"number": 1247},
		"label":  map[string]any{"name": "fishhawk"},
		"repository": map[string]any{
			"full_name": "kuhlman-labs/fishhawk",
		},
		"installation": map[string]any{"id": 42},
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	ev, err := ParseEvent("issues", "deliv-1", body)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// specWithMaxRetries3 extends validSpec with an explicit
// on_ci_failure.max_retries=3 so the snapshot test can prove the
// dispatcher reads from the spec rather than always stamping the
// default (1).
const specWithMaxRetries3 = `version: "0.3"
roles:
  tech_lead:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Test workflow
    on_ci_failure:
      max_retries: 3
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
            sla: 4_business_hours
`

// specWithReviewers builds a feature_change spec whose plan stage
// carries a reviewers block with the given agent/human counts. Used
// by the plan-review wiring guard tests (#577 / ADR-027).
func specWithReviewers(agent, human int) string {
	return fmt.Sprintf(`version: "0.3"
roles:
  tech_lead:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agent: %d
          human: %d
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
            sla: 4_business_hours
`, agent, human)
}

// TestHandle_PlanReviewerGuard exercises the dispatch-time plan-review
// wiring guard (#577 / ADR-027): the symmetric counterpart to the
// run-create guard #574 added at handleCreateRun. When a plan stage
// resolves to AuthorityGating (agent>0, human==0) and no PlanReviewer
// is wired, the dispatcher must refuse before minting a run and write
// a run_rejected_misconfigured global-chain entry. Advisory and
// gateless modes — and a configured reviewer — dispatch normally.
func TestHandle_PlanReviewerGuard(t *testing.T) {
	tests := []struct {
		name            string
		agent           int
		human           int
		reviewerWired   bool
		wantDispatched  bool
		wantRejectAudit bool
	}{
		{name: "gating unconfigured rejects", agent: 1, human: 0, reviewerWired: false, wantDispatched: false, wantRejectAudit: true},
		{name: "gating configured dispatches", agent: 1, human: 0, reviewerWired: true, wantDispatched: true, wantRejectAudit: false},
		{name: "advisory unconfigured dispatches", agent: 1, human: 1, reviewerWired: false, wantDispatched: true, wantRejectAudit: false},
		{name: "gateless unconfigured dispatches", agent: 0, human: 0, reviewerWired: false, wantDispatched: true, wantRejectAudit: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, gh, runs, au := newDispatcherWithStubs(t)
			gh.specContent = []byte(specWithReviewers(tc.agent, tc.human))
			d.PlanReviewerConfigured = tc.reviewerWired
			// Wire a recording notifier so the dispatcher→IssueNotifier
			// seam (#599) is asserted: the rejection case must post a
			// run-rejected comment, the dispatch cases must not.
			notifier := &stubIssueNotifier{}
			d.IssueNotifier = notifier

			if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
				t.Fatalf("Handle returned non-nil (must return nil so GitHub doesn't retry): %v", err)
			}

			if tc.wantDispatched {
				if len(runs.created) != 1 {
					t.Fatalf("runs.created = %d, want 1 (run should dispatch)", len(runs.created))
				}
				if gh.dispatchCalls != 1 {
					t.Errorf("dispatchCalls = %d, want 1", gh.dispatchCalls)
				}
			} else {
				if len(runs.created) != 0 {
					t.Errorf("runs.created = %d, want 0 (no run row may be minted on rejection)", len(runs.created))
				}
				if gh.dispatchCalls != 0 {
					t.Errorf("dispatchCalls = %d, want 0", gh.dispatchCalls)
				}
			}

			var rejects []audit.GlobalChainAppendParams
			for _, p := range au.globalAppended {
				if p.Category == "run_rejected_misconfigured" {
					rejects = append(rejects, p)
				}
			}
			if tc.wantRejectAudit {
				if len(rejects) != 1 {
					t.Fatalf("run_rejected_misconfigured global entries = %d, want exactly 1", len(rejects))
				}
				var payload map[string]any
				if err := json.Unmarshal(rejects[0].Payload, &payload); err != nil {
					t.Fatalf("unmarshal reject payload: %v", err)
				}
				if payload["reason"] != "plan_reviewer_unconfigured" {
					t.Errorf("payload reason = %v, want plan_reviewer_unconfigured", payload["reason"])
				}
				if payload["stage"] != "plan" {
					t.Errorf("payload stage = %v, want plan", payload["stage"])
				}
				if payload["workflow_id"] != "feature_change" {
					t.Errorf("payload workflow_id = %v, want feature_change", payload["workflow_id"])
				}
				if payload["repo"] != "kuhlman-labs/fishhawk" {
					t.Errorf("payload repo = %v, want kuhlman-labs/fishhawk", payload["repo"])
				}
				if payload["configured_agents"] != float64(tc.agent) {
					t.Errorf("payload configured_agents = %v, want %d", payload["configured_agents"], tc.agent)
				}
				if payload["delivery_id"] != "deliv-1" {
					t.Errorf("payload delivery_id = %v, want deliv-1", payload["delivery_id"])
				}
				if payload["event"] != "issues" {
					t.Errorf("payload event = %v, want issues", payload["event"])
				}
			} else if len(rejects) != 0 {
				t.Errorf("run_rejected_misconfigured entries = %d, want 0", len(rejects))
			}

			// #599: the dispatcher must surface the refusal to the
			// customer via a run-rejected issue comment on the rejection
			// case, and must NOT post on any dispatch case.
			if tc.wantRejectAudit {
				if len(notifier.rejectCalls) != 1 {
					t.Fatalf("NotifyRunRejected calls = %d, want exactly 1", len(notifier.rejectCalls))
				}
				c := notifier.rejectCalls[0]
				if c.repo != "kuhlman-labs/fishhawk" {
					t.Errorf("reject comment repo = %q, want kuhlman-labs/fishhawk", c.repo)
				}
				if c.scope != forge.FromGitHubInstallationID(42) {
					t.Errorf("reject comment scope = %v, want scope for installation 42", c.scope)
				}
				if c.issueNumber != 1247 {
					t.Errorf("reject comment issueNumber = %d, want 1247", c.issueNumber)
				}
				if c.workflowID != "feature_change" {
					t.Errorf("reject comment workflowID = %q, want feature_change", c.workflowID)
				}
				if c.stageID != "plan" {
					t.Errorf("reject comment stageID = %q, want plan", c.stageID)
				}
			} else if len(notifier.rejectCalls) != 0 {
				t.Errorf("NotifyRunRejected calls = %d, want 0 on a dispatch case", len(notifier.rejectCalls))
			}
		})
	}
}

// TestHandle_PlanReviewerGuard_NilNotifier locks the best-effort guard
// condition: when no IssueNotifier is wired the dispatcher still
// refuses (no run, audit written) and does not panic dereferencing a
// nil notifier (#599).
func TestHandle_PlanReviewerGuard_NilNotifier(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	gh.specContent = []byte(specWithReviewers(1, 0))
	d.PlanReviewerConfigured = false
	d.IssueNotifier = nil

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle returned non-nil: %v", err)
	}
	if len(runs.created) != 0 {
		t.Errorf("runs.created = %d, want 0 (rejection)", len(runs.created))
	}
	var rejects int
	for _, p := range au.globalAppended {
		if p.Category == "run_rejected_misconfigured" {
			rejects++
		}
	}
	if rejects != 1 {
		t.Errorf("run_rejected_misconfigured entries = %d, want 1", rejects)
	}
}

func TestHandle_RunCreate_SnapshotsMaxRetriesFromSpec(t *testing.T) {
	t.Run("default when on_ci_failure is absent", func(t *testing.T) {
		// validSpec has no on_ci_failure block → the snapshot defaults
		// to spec.DefaultMaxRetries (= 1).
		d, _, runs, _ := newDispatcherWithStubs(t)
		if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(runs.created) != 1 {
			t.Fatalf("runs.created = %d, want 1", len(runs.created))
		}
		if runs.created[0].MaxRetriesSnapshot != spec.DefaultMaxRetries {
			t.Errorf("MaxRetriesSnapshot = %d, want %d (default)",
				runs.created[0].MaxRetriesSnapshot, spec.DefaultMaxRetries)
		}
	})
	t.Run("explicit value carries through", func(t *testing.T) {
		d, gh, runs, _ := newDispatcherWithStubs(t)
		gh.specContent = []byte(specWithMaxRetries3)
		if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(runs.created) != 1 {
			t.Fatalf("runs.created = %d, want 1", len(runs.created))
		}
		if runs.created[0].MaxRetriesSnapshot != 3 {
			t.Errorf("MaxRetriesSnapshot = %d, want 3 (from spec)",
				runs.created[0].MaxRetriesSnapshot)
		}
	})
}

func TestHandle_HappyPath_CreatesRunAndDispatches(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	logs := captureDispatcherLogs(d)

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if gh.specCalls != 1 {
		t.Errorf("spec calls = %d, want 1", gh.specCalls)
	}
	if gh.dispatchCalls != 1 {
		t.Errorf("dispatch calls = %d, want 1", gh.dispatchCalls)
	}
	if gh.dispatchCall.file != DefaultActionsWorkflowFile {
		t.Errorf("workflow file = %q", gh.dispatchCall.file)
	}
	if gh.dispatchCall.ref != "main" {
		t.Errorf("ref = %q, want main (default)", gh.dispatchCall.ref)
	}
	if gh.dispatchCall.repo.Owner != "kuhlman-labs" || gh.dispatchCall.repo.Name != "fishhawk" {
		t.Errorf("repo = %+v", gh.dispatchCall.repo)
	}
	if gh.dispatchCall.args["workflow_id"] != "feature_change" {
		t.Errorf("inputs.workflow_id = %q", gh.dispatchCall.args["workflow_id"])
	}
	if _, err := uuid.Parse(gh.dispatchCall.args["run_id"]); err != nil {
		t.Errorf("inputs.run_id not UUID: %v", err)
	}

	if len(runs.created) != 1 {
		t.Fatalf("runs created = %d, want 1", len(runs.created))
	}
	got := runs.created[0]
	if got.WorkflowSHA != "feedf00d" {
		t.Errorf("WorkflowSHA = %q", got.WorkflowSHA)
	}
	if got.TriggerSource != run.TriggerGitHubIssue {
		t.Errorf("TriggerSource = %q", got.TriggerSource)
	}
	if got.TriggerRef == nil || *got.TriggerRef != "issue:1247" {
		t.Errorf("TriggerRef = %v", got.TriggerRef)
	}

	if len(au.appended) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(au.appended))
	}
	if au.appended[0].Category != "run_dispatched" {
		t.Errorf("audit category = %q", au.appended[0].Category)
	}
	if !strings.Contains(string(au.appended[0].Payload), `"outcome":"dispatched"`) {
		t.Errorf("audit payload outcome wrong: %s", au.appended[0].Payload)
	}

	out := logs.String()
	for _, want := range []string{
		`"level":"INFO"`,
		`"msg":"webhook dispatched"`,
		`"event":"issues"`,
		`"action":"labeled"`,
		`"delivery_id":"deliv-1"`,
		`"repo":"kuhlman-labs/fishhawk"`,
		`"workflow_id":"feature_change"`,
		`"run_id":"` + got.ID.String() + `"`,
		`"stage_id":"` + runs.createdStages[0].ID.String() + `"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("success log missing %s:\n%s", want, out)
		}
	}
}

func TestHandle_HappyPath_CreatesStagesAndDispatchesFirst(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	// One stage created (the validSpec defines plan only).
	if len(runs.createdStages) != 1 {
		t.Fatalf("stages = %d, want 1", len(runs.createdStages))
	}
	st := runs.createdStages[0]
	if st.Sequence != 0 {
		t.Errorf("Sequence = %d, want 0", st.Sequence)
	}
	if st.Type != run.StageTypePlan {
		t.Errorf("Type = %q, want plan", st.Type)
	}
	if st.ExecutorKind != run.ExecutorAgent || st.ExecutorRef != "claude-code" {
		t.Errorf("Executor = %q/%q", st.ExecutorKind, st.ExecutorRef)
	}

	// dispatch_inputs carry the stage UUID.
	if gh.dispatchCall.args["stage_id"] != st.ID.String() {
		t.Errorf("stage_id input = %q, want %q",
			gh.dispatchCall.args["stage_id"], st.ID)
	}
	if gh.dispatchCall.args["run_id"] == "" {
		t.Error("run_id input missing")
	}

	// The first stage transitioned to dispatched after workflow_dispatch.
	if len(runs.transitions) != 1 {
		t.Fatalf("transitions = %d, want 1", len(runs.transitions))
	}
	tr := runs.transitions[0]
	if tr.StageID != st.ID {
		t.Errorf("transitioned stage = %s, want %s", tr.StageID, st.ID)
	}
	if tr.To != run.StageStateDispatched {
		t.Errorf("transition to = %q, want dispatched", tr.To)
	}
}

func TestHandle_MultiStageSpec_OnlyFirstDispatched(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.specContent = []byte(`version: "0.3"
roles:
  tech_lead:
    members: ["@x"]
workflows:
  feature_change:
    description: multi-stage
    stages:
      - id: plan
        type: plan
        executor: {agent: claude-code}
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers: {any_of: [tech_lead]}
            sla: 4_business_hours
      - id: implement
        type: implement
        executor: {agent: claude-code}
        inputs:
          - artifact: plan
            from_stage: plan
        produces:
          - artifact: pull_request
        constraints:
          - max_files_changed: 30
      - id: review
        type: review
        executor: {human: true}
        inputs:
          - artifact: pull_request
            from_stage: implement
        gates:
          - type: approval
            approvers: {any_of: [tech_lead]}
`)

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	// All three stages exist.
	if len(runs.createdStages) != 3 {
		t.Fatalf("stages = %d, want 3", len(runs.createdStages))
	}
	// Sequence 0 is plan (agent), 1 is implement (agent), 2 is review (human).
	want := []struct {
		seq      int
		typ      run.StageType
		execKind run.ExecutorKind
	}{
		{0, run.StageTypePlan, run.ExecutorAgent},
		{1, run.StageTypeImplement, run.ExecutorAgent},
		{2, run.StageTypeReview, run.ExecutorHuman},
	}
	for i, w := range want {
		got := runs.createdStages[i]
		if got.Sequence != w.seq || got.Type != w.typ || got.ExecutorKind != w.execKind {
			t.Errorf("stage %d: got (seq=%d type=%q kind=%q), want (seq=%d type=%q kind=%q)",
				i, got.Sequence, got.Type, got.ExecutorKind, w.seq, w.typ, w.execKind)
		}
	}

	// Only the FIRST stage was transitioned.
	if len(runs.transitions) != 1 {
		t.Errorf("transitions = %d, want 1 (only first stage)", len(runs.transitions))
	}
	if runs.transitions[0].StageID != runs.createdStages[0].ID {
		t.Errorf("transitioned stage = %s, want first stage %s",
			runs.transitions[0].StageID, runs.createdStages[0].ID)
	}
}

func TestHandle_HumanStage_ExecutorRefIsConventional(t *testing.T) {
	// Two-stage spec: implement (agent) → review (human). The review
	// stage's from_stage reference must resolve, so we keep both
	// stages and assert the human one's executor mapping.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.specContent = []byte(`version: "0.3"
roles:
  tech_lead:
    members: ["@x"]
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor: {agent: claude-code}
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: pull_request
        constraints:
          - max_files_changed: 30
      - id: review
        type: review
        executor: {human: true}
        inputs:
          - artifact: pull_request
            from_stage: implement
        gates:
          - type: approval
            approvers: {any_of: [tech_lead]}
`)
	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.createdStages) != 2 {
		t.Fatalf("stages = %d, want 2", len(runs.createdStages))
	}
	human := runs.createdStages[1]
	if human.ExecutorKind != run.ExecutorHuman || human.ExecutorRef != "human" {
		t.Errorf("human stage executor = %q/%q, want human/human",
			human.ExecutorKind, human.ExecutorRef)
	}
}

func TestHandle_StageCreateError_ReturnsErrorForRetry(t *testing.T) {
	d, _, runs, au := newDispatcherWithStubs(t)
	runs.createStageErr = errors.New("db down")

	err := d.Handle(context.Background(), issueLabeledEvent(t))
	if err == nil {
		t.Fatal("expected error on stage create failure")
	}
	// Run was created but stages weren't — that's a transient state
	// the next retry will fix (CreateStage is idempotent enough at
	// the SQL layer that the retry repopulates).
	if len(runs.created) != 1 {
		t.Errorf("run created = %d, want 1", len(runs.created))
	}
	// No audit row because we didn't reach the dispatch step.
	if len(au.appended) != 0 {
		t.Errorf("audit entries = %d, want 0", len(au.appended))
	}
}

func TestHandle_TransitionFailure_DoesntFailDispatch(t *testing.T) {
	// The dispatch already fired; failing to transition the stage
	// to dispatched is a non-fatal state-machine issue we log but
	// don't unwind on. The runner picks the stage up either way.
	d, gh, runs, au := newDispatcherWithStubs(t)
	runs.transitionErr = errors.New("state machine refusal")

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if gh.dispatchCalls != 1 {
		t.Errorf("dispatch calls = %d, want 1 (transition error mustn't unwind)", gh.dispatchCalls)
	}
	// Audit still records the dispatch outcome.
	if len(au.appended) != 1 {
		t.Errorf("audit entries = %d, want 1", len(au.appended))
	}
}

func TestHandle_EmptyStagesSpec_NoRun(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	// A workflow with no stages — schema requires at least one,
	// but defense-in-depth: the dispatcher refuses rather than
	// dispatching with no work to do.
	gh.specContent = []byte(`version: "0.3"
workflows:
  feature_change:
    description: empty
    stages: []
`)
	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 0 {
		t.Errorf("created run despite empty stages: %d", len(runs.created))
	}
}

func TestHandle_DispatchError_AuditsFailureCategory(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	logs := captureDispatcherLogs(d)
	gh.dispatchErr = errors.New("github 422: bad ref")

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Errorf("run still created on dispatch failure (correct): %d", len(runs.created))
	}
	if len(au.appended) != 1 {
		t.Fatalf("audit = %d, want 1", len(au.appended))
	}
	if !strings.Contains(string(au.appended[0].Payload), `"outcome":"dispatch_failed"`) {
		t.Errorf("payload missing failure outcome: %s", au.appended[0].Payload)
	}

	out := logs.String()
	for _, want := range []string{
		`"level":"WARN"`,
		`"msg":"webhook dispatch failed"`,
		`"event":"issues"`,
		`"action":"labeled"`,
		`"delivery_id":"deliv-1"`,
		`"repo":"kuhlman-labs/fishhawk"`,
		`"workflow_id":"feature_change"`,
		`"run_id":"` + runs.created[0].ID.String() + `"`,
		`"stage_id":"` + runs.createdStages[0].ID.String() + `"`,
		`"error":"github 422: bad ref"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("failure log missing %s:\n%s", want, out)
		}
	}
}

func TestHandle_SnapshotsBranchProtection(t *testing.T) {
	// Happy path: classic protection contributes one context, a
	// ruleset contributes another. The dispatcher unions them and
	// snapshots the result onto the run.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.branchProtection = &forge.BranchProtection{
		RequiredStatusCheckContexts: []string{"ci/build"},
	}
	gh.rulesets = []forge.RulesetRequiredCheck{
		{RulesetID: 42, Contexts: []string{"audit_complete"}},
	}

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if gh.branchProtectionCalls != 1 || gh.rulesetsCalls != 1 {
		t.Errorf("protection calls: branch=%d rulesets=%d, want 1/1",
			gh.branchProtectionCalls, gh.rulesetsCalls)
	}
	if gh.rulesetsBranch != "main" {
		t.Errorf("rulesets branch = %q, want main", gh.rulesetsBranch)
	}
	if len(runs.created) != 1 {
		t.Fatalf("runs created = %d, want 1", len(runs.created))
	}
	snap := runs.created[0].RequiredChecksSnapshot
	if snap == nil {
		t.Fatal("RequiredChecksSnapshot nil; want populated")
	}
	wantContexts := []string{"ci/build", "audit_complete"}
	if len(snap.Contexts) != 2 || snap.Contexts[0] != wantContexts[0] || snap.Contexts[1] != wantContexts[1] {
		t.Errorf("Contexts = %v, want %v", snap.Contexts, wantContexts)
	}
	wantSources := []string{"branch_protection", "ruleset:42"}
	if len(snap.Sources) != 2 || snap.Sources[0] != wantSources[0] || snap.Sources[1] != wantSources[1] {
		t.Errorf("Sources = %v, want %v", snap.Sources, wantSources)
	}
}

func TestHandle_SnapshotDedupsContexts(t *testing.T) {
	// Same context name from both surfaces: snapshot lists it once
	// but credits both surfaces in `sources` so audits can see what
	// contributed.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.branchProtection = &forge.BranchProtection{
		RequiredStatusCheckContexts: []string{"ci/build"},
	}
	gh.rulesets = []forge.RulesetRequiredCheck{
		{RulesetID: 7, Contexts: []string{"ci/build"}},
	}

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	snap := runs.created[0].RequiredChecksSnapshot
	if snap == nil || len(snap.Contexts) != 1 || snap.Contexts[0] != "ci/build" {
		t.Errorf("dedup failed; Contexts = %v", snap.Contexts)
	}
	if len(snap.Sources) != 2 {
		t.Errorf("Sources = %v, want both surfaces credited", snap.Sources)
	}
}

func TestHandle_NoBranchProtection_RefusesRun(t *testing.T) {
	// Neither classic protection nor any ruleset contributes a
	// context: refuse the dispatch (no run, no audit row, but a
	// WARN log line). v0 won't dispatch into an unprotected branch.
	d, gh, runs, au := newDispatcherWithStubs(t)
	logs := captureDispatcherLogs(d)
	gh.branchProtection = &forge.BranchProtection{}
	gh.rulesets = nil

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 0 {
		t.Errorf("runs created despite no protection: %d", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("dispatched despite no protection: %d", gh.dispatchCalls)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit row written for refusal (writeProtectionRefusalAudit logs only): %d",
			len(au.appended))
	}
	out := logs.String()
	for _, want := range []string{
		`"level":"WARN"`,
		`"msg":"webhook dispatch refused: branch protection"`,
		`"repo":"kuhlman-labs/fishhawk"`,
		`"workflow_id":"feature_change"`,
		`no branch protection`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("refusal log missing %s:\n%s", want, out)
		}
	}
}

func TestHandle_BranchProtectionForbidden_RefusesWithScopeHint(t *testing.T) {
	// Existing install hasn't accepted the administration:read
	// permission bump (#252) — surface as a refusal whose log line
	// names the operator-side fix precisely.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	logs := captureDispatcherLogs(d)
	gh.branchProtectionErr = forge.ErrForbidden

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 0 {
		t.Errorf("runs created on forbidden: %d", len(runs.created))
	}
	if !strings.Contains(logs.String(), "administration:read") {
		t.Errorf("refusal log missing scope-name hint:\n%s", logs.String())
	}
}

func TestHandle_BranchProtectionNotFound_FallsThroughToRulesets(t *testing.T) {
	// 404 from classic protection isn't an error — the branch may
	// be governed only by a ruleset. Treat as "no classic context"
	// and continue.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.branchProtection = nil
	gh.branchProtectionErr = forge.ErrNotFound
	gh.rulesets = []forge.RulesetRequiredCheck{
		{RulesetID: 1, Contexts: []string{"e2e"}},
	}

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Fatalf("runs created = %d, want 1", len(runs.created))
	}
	snap := runs.created[0].RequiredChecksSnapshot
	if snap == nil || len(snap.Contexts) != 1 || snap.Contexts[0] != "e2e" {
		t.Errorf("Contexts = %v, want [e2e]", snap)
	}
	if len(snap.Sources) != 1 || snap.Sources[0] != "ruleset:1" {
		t.Errorf("Sources = %v, want [ruleset:1]", snap.Sources)
	}
}

func sameStrings(a, b []string) bool {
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

func TestResolveRequiredChecks_Table(t *testing.T) {
	// Pins the extracted ResolveRequiredChecks tri-state (#2506): the
	// authoritative bool, the scope-missing / wrapped error arms, and
	// that defaultBranch is threaded to the ruleset lookup.
	scope := forge.FromGitHubInstallationID(42)
	repo := forge.RepoRef{Owner: "kuhlman-labs", Name: "fishhawk"}
	cases := []struct {
		name         string
		setup        func(*stubGitHub)
		wantNil      bool // snapshot pointer nil (only on the error arms)
		wantContexts []string
		wantAuth     bool
		wantErr      error // sentinel to errors.Is against; nil means "no error"
		wantSomeErr  bool  // a non-sentinel (wrapped transport) error
	}{
		{
			name:     "both answer, nothing required -> authoritative empty",
			setup:    func(g *stubGitHub) { g.branchProtection = &forge.BranchProtection{}; g.rulesets = nil },
			wantAuth: true,
		},
		{
			name:     "rulesets 404 -> non-authoritative empty",
			setup:    func(g *stubGitHub) { g.branchProtection = &forge.BranchProtection{}; g.rulesetsErr = forge.ErrNotFound },
			wantAuth: false,
		},
		{
			name: "unevaluatable ruleset token -> non-authoritative",
			setup: func(g *stubGitHub) {
				g.branchProtection = &forge.BranchProtection{}
				g.rulesetsAuthSet = true
				g.rulesetsAuth = false
			},
			wantAuth: false,
		},
		{
			name:    "classic 403 -> scope missing",
			setup:   func(g *stubGitHub) { g.branchProtectionErr = forge.ErrForbidden },
			wantNil: true, wantErr: errProtectionScopeMissing,
		},
		{
			name: "rulesets 403 -> scope missing",
			setup: func(g *stubGitHub) {
				g.branchProtection = &forge.BranchProtection{}
				g.rulesetsErr = forge.ErrForbidden
			},
			wantNil: true, wantErr: errProtectionScopeMissing,
		},
		{
			name:    "classic transport error -> wrapped",
			setup:   func(g *stubGitHub) { g.branchProtectionErr = errors.New("boom") },
			wantNil: true, wantSomeErr: true,
		},
		{
			name: "both contribute -> authoritative snapshot with contexts",
			setup: func(g *stubGitHub) {
				g.branchProtection = &forge.BranchProtection{RequiredStatusCheckContexts: []string{"ci/build"}}
				g.rulesets = []forge.RulesetRequiredCheck{{RulesetID: 9, Contexts: []string{"CI Pass"}}}
			},
			wantContexts: []string{"ci/build", "CI Pass"}, wantAuth: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh := &stubGitHub{}
			tc.setup(gh)
			snap, auth, err := ResolveRequiredChecks(context.Background(), gh, scope, repo, "main", "master")

			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			case tc.wantSomeErr:
				if err == nil || errors.Is(err, errProtectionScopeMissing) {
					t.Fatalf("err = %v, want a wrapped transport error", err)
				}
			default:
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
			}

			if tc.wantNil {
				if snap != nil {
					t.Fatalf("snapshot = %+v, want nil on error arm", snap)
				}
				return
			}
			if snap == nil {
				t.Fatal("snapshot nil; want non-nil (err was nil)")
			}
			if auth != tc.wantAuth {
				t.Errorf("authoritative = %v, want %v", auth, tc.wantAuth)
			}
			if !sameStrings(snap.Contexts, tc.wantContexts) {
				t.Errorf("Contexts = %v, want %v", snap.Contexts, tc.wantContexts)
			}
			// defaultBranch must reach the ruleset lookup verbatim.
			if gh.rulesetsDefaultBranch != "master" {
				t.Errorf("rulesets defaultBranch = %q, want master", gh.rulesetsDefaultBranch)
			}
		})
	}
}

// TestHandle_ResolveRequiredChecks_ThreadsRefAsDefaultBranch pins the
// dispatcher-wrapper behavior the reviewer flagged as an unpinned #2506
// regression: resolveRequiredChecks threads the dispatched ref into BOTH the
// branch AND the defaultBranch positions of ListRulesetRequiredChecksForDefault.
// That threading is what makes the matcher (isolated-tested in githubclient's
// TestRulesetMatchesBranch) evaluate ~DEFAULT_BRANCH against the ref the
// dispatcher actually dispatches against rather than a hardcoded "main":
//
//   - include-flip: on a NON-main ref a ~DEFAULT_BRANCH ruleset now matches
//     (branch == defaultBranch is true), where the old hardcoded-"main"
//     evaluation did not — so a non-main dispatch flips from refuse
//     (errNoBranchProtection) to capture-and-dispatch;
//   - exclude-flip: the exclude arm now honors ~DEFAULT_BRANCH against that
//     same ref.
//
// Both are INTENDED and fail-closed on this path (the dispatcher refuses an
// empty snapshot with errNoBranchProtection, never a vacuous green). The
// default-ref ("" -> "main") case stays byte-identical to the pre-#2506
// dispatcher, which is why it is asserted alongside the non-main case.
func TestHandle_ResolveRequiredChecks_ThreadsRefAsDefaultBranch(t *testing.T) {
	cases := []struct {
		name       string
		defaultRef string
		wantBranch string
	}{
		{name: "default ref stays main (byte-identical pre-#2506)", defaultRef: "", wantBranch: "main"},
		{name: "non-main ref threaded as its own default branch", defaultRef: "develop", wantBranch: "develop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, gh, runs, _ := newDispatcherWithStubs(t)
			d.DefaultRef = tc.defaultRef
			// Model the ~DEFAULT_BRANCH ruleset match the real matcher produces
			// once the wrapper hands it branch == defaultBranch: a required
			// check that on the old hardcoded-"main" evaluation of a non-main
			// ref would NOT have been contributed (the include-flip's cause).
			gh.branchProtection = &forge.BranchProtection{}
			gh.rulesets = []forge.RulesetRequiredCheck{{RulesetID: 3, Contexts: []string{"CI Pass"}}}

			if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			// The wrapper threads the dispatched ref into BOTH positions, so the
			// matcher evaluates ~DEFAULT_BRANCH against the ref, not "main".
			if gh.rulesetsBranch != tc.wantBranch {
				t.Errorf("rulesets branch = %q, want %q", gh.rulesetsBranch, tc.wantBranch)
			}
			if gh.rulesetsDefaultBranch != tc.wantBranch {
				t.Errorf("rulesets defaultBranch = %q, want %q (ref threaded into both positions)",
					gh.rulesetsDefaultBranch, tc.wantBranch)
			}
			// A contributing ruleset captures-and-dispatches (a run row is
			// created) rather than refusing — the include-flip's observable
			// outcome on a non-main ref.
			if len(runs.created) != 1 {
				t.Fatalf("runs created = %d, want 1 (capture-and-dispatch, not refuse)", len(runs.created))
			}
		})
	}
}

func TestHandle_SkipDoesntCreateRunOrAudit(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)

	// "issues.opened" — not a trigger action.
	body, _ := json.Marshal(map[string]any{
		"action":       "opened",
		"installation": map[string]any{"id": 42},
		"repository":   map[string]any{"full_name": "x/y"},
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	ev, _ := ParseEvent("issues", "deliv-2", body)
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if gh.specCalls != 0 || gh.dispatchCalls != 0 {
		t.Errorf("unexpected GitHub calls: spec=%d dispatch=%d", gh.specCalls, gh.dispatchCalls)
	}
	if len(runs.created) != 0 {
		t.Errorf("runs created on skip: %d", len(runs.created))
	}
	if len(au.appended) != 0 {
		t.Errorf("audit on skip: %d", len(au.appended))
	}
}

func TestHandle_SpecForbidden_NoRunNoAudit(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	gh.specErr = forge.ErrForbidden

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle returned err on Forbidden, want nil: %v", err)
	}
	if len(runs.created) != 0 || len(au.appended) != 0 {
		t.Errorf("created run or audit on forbidden: runs=%d audit=%d",
			len(runs.created), len(au.appended))
	}
}

func TestHandle_SpecNotFound_NoRunNoAudit(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.specErr = forge.ErrNotFound

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 0 {
		t.Errorf("run created on spec not-found: %d", len(runs.created))
	}
}

func TestHandle_SpecTransientError_ReturnsErrorForRetry(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.specErr = errors.New("upstream timeout")

	err := d.Handle(context.Background(), issueLabeledEvent(t))
	if err == nil {
		t.Fatal("expected non-nil error on transient spec failure")
	}
	if len(runs.created) != 0 {
		t.Errorf("run created despite transient err: %d", len(runs.created))
	}
}

func TestHandle_SpecParseError_NoRun(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	gh.specContent = []byte("not valid yaml: : :")
	gh.specSHA = "deadbeef"

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	// Refused to dispatch — no run, no audit (rejection logs only).
	if len(runs.created) != 0 || len(au.appended) != 0 {
		t.Errorf("created on parse error: runs=%d audit=%d",
			len(runs.created), len(au.appended))
	}
}

func TestHandle_WorkflowIDNotInSpec_NoRun(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	// Spec parses, but doesn't contain "feature_change".
	gh.specContent = []byte(`version: "0.3"
roles:
  tech_lead:
    members: ["@x"]
workflows:
  hotfix:
    description: only one
    stages:
      - id: plan
        type: plan
        executor: {agent: claude-code}
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers: {any_of: [tech_lead]}
            sla: 4_business_hours
`)
	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 0 {
		t.Errorf("created run when workflow_id missing: %d", len(runs.created))
	}
}

func TestHandle_RunCreateError_ReturnsError(t *testing.T) {
	d, _, runs, _ := newDispatcherWithStubs(t)
	runs.createErr = errors.New("db down")

	err := d.Handle(context.Background(), issueLabeledEvent(t))
	if err == nil {
		t.Fatal("expected error on run create failure")
	}
}

func TestHandle_AuditAppendError_DoesntFailDispatch(t *testing.T) {
	// Dispatcher already fired workflow_dispatch; logging the
	// audit failure is enough — we don't unwind.
	d, gh, runs, au := newDispatcherWithStubs(t)
	au.appendErr = errors.New("audit table down")

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 || gh.dispatchCalls != 1 {
		t.Errorf("audit failure aborted dispatch: runs=%d dispatch=%d",
			len(runs.created), gh.dispatchCalls)
	}
}

func TestHandle_MalformedRepoSkips(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	body, _ := json.Marshal(map[string]any{
		"action":       "labeled",
		"installation": map[string]any{"id": 42},
		"repository":   map[string]any{"full_name": "no-slash"}, // malformed
		"sender":       map[string]any{"login": "alice", "type": "User"},
		"issue":        map[string]any{"number": 1},
		"label":        map[string]any{"name": "fishhawk"},
	})
	ev, _ := ParseEvent("issues", "d", body)
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 0 || gh.specCalls != 0 {
		t.Errorf("acted on malformed repo: runs=%d spec=%d",
			len(runs.created), gh.specCalls)
	}
}

func TestHandle_DefaultsApplied(t *testing.T) {
	d, gh, _, _ := newDispatcherWithStubs(t)
	d.DefaultRef = ""
	d.ActionsWorkflowFile = ""

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatal(err)
	}
	if gh.dispatchCall.ref != "main" {
		t.Errorf("default ref = %q, want main", gh.dispatchCall.ref)
	}
	if gh.dispatchCall.file != DefaultActionsWorkflowFile {
		t.Errorf("default file = %q, want %s", gh.dispatchCall.file, DefaultActionsWorkflowFile)
	}
}

func TestParseRepo(t *testing.T) {
	cases := []struct {
		in    string
		ok    bool
		owner string
		name  string
	}{
		{"x/y", true, "x", "y"},
		{"kuhlman-labs/fishhawk", true, "kuhlman-labs", "fishhawk"},
		{"no-slash", false, "", ""},
		{"/y", false, "", ""},
		{"x/", false, "", ""},
		{"", false, "", ""},
	}
	for _, c := range cases {
		got, err := parseRepo(c.in)
		if c.ok != (err == nil) {
			t.Errorf("parseRepo(%q): err=%v, want ok=%v", c.in, err, c.ok)
		}
		if c.ok && (got.Owner != c.owner || got.Name != c.name) {
			t.Errorf("parseRepo(%q) = %+v", c.in, got)
		}
	}
}

func TestStringPtr(t *testing.T) {
	p := stringPtr("hello")
	if p == nil || *p != "hello" {
		t.Errorf("stringPtr broken: %v", p)
	}
}

func TestHandle_PersistsRequiresApprovalPerStageGate(t *testing.T) {
	// Per #207: stages with an approval-typed gate must have
	// RequiresApproval=true at create time so the trace upload
	// handler picks the right post-upload transition. Stages
	// without an approval gate must have RequiresApproval=false.
	const multiStageSpec = `version: "0.3"
roles:
  founder:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Test workflow with mixed gating
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [founder]
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
        # NO gates — implement is a pure agent stage.
      - id: review
        type: review
        executor:
          human: true
        inputs:
          - artifact: pull_request
            from_stage: implement
        gates:
          - type: approval
            approvers:
              any_of: [founder]
`
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.specContent = []byte(multiStageSpec)

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.createdStages) != 3 {
		t.Fatalf("createdStages = %d, want 3 (plan/implement/review)", len(runs.createdStages))
	}

	want := []struct {
		stageType        string
		requiresApproval bool
	}{
		{"plan", true},       // approval gate
		{"implement", false}, // no gate
		{"review", true},     // approval gate
	}
	for i, w := range want {
		got := runs.createdStages[i]
		if string(got.Type) != w.stageType {
			t.Errorf("stage %d type = %q, want %q", i, got.Type, w.stageType)
		}
		if got.RequiresApproval != w.requiresApproval {
			t.Errorf("stage %d (%s) RequiresApproval = %v, want %v",
				i, w.stageType, got.RequiresApproval, w.requiresApproval)
		}
	}
}

func TestHandle_PersistsGateShapePerStage(t *testing.T) {
	// Per #213 the dispatcher writes the *primary* gate's shape
	// (type + approvers) onto each stages row so the review-stage
	// UI can render it without re-parsing the spec. Primary = first
	// approval gate, else first check gate, else nil. The
	// blocking_checks field was dropped in v0.2 (#254); required
	// CI checks now live in branch protection (#251).
	const spec = `version: "0.3"
roles:
  founder:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: review gate persists approvers
    stages:
      - id: plan
        type: plan
        executor: { agent: claude-code }
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers: { any_of: [founder] }
      - id: implement
        type: implement
        executor: { agent: claude-code }
        produces:
          - artifact: pull_request
      - id: review
        type: review
        executor: { human: true }
        inputs:
          - artifact: pull_request
            from_stage: implement
        gates:
          - type: approval
            approvers: { any_of: [founder] }
`
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.specContent = []byte(spec)

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.createdStages) != 3 {
		t.Fatalf("createdStages = %d, want 3", len(runs.createdStages))
	}

	plan, implement, review := runs.createdStages[0], runs.createdStages[1], runs.createdStages[2]

	if plan.Gate == nil || plan.Gate.Kind != run.GateKindApproval {
		t.Errorf("plan.Gate = %+v, want approval gate", plan.Gate)
	}
	if plan.Gate != nil && plan.Gate.Approvers == nil {
		t.Errorf("plan.Gate.Approvers = nil, want any_of:[founder]")
	}

	// implement stage has no gates: Gate must be nil.
	if implement.Gate != nil {
		t.Errorf("implement.Gate = %+v, want nil (no gates in spec)", implement.Gate)
	}

	// review stage carries the approver list the UI needs to render.
	if review.Gate == nil {
		t.Fatal("review.Gate = nil, want approval gate with approvers")
	}
	if review.Gate.Kind != run.GateKindApproval {
		t.Errorf("review.Gate.Kind = %q, want approval", review.Gate.Kind)
	}
	if review.Gate.Approvers == nil || len(review.Gate.Approvers.AnyOf) != 1 || review.Gate.Approvers.AnyOf[0] != "founder" {
		t.Errorf("review.Gate.Approvers = %+v, want any_of:[founder]", review.Gate.Approvers)
	}
}

// stubIssueNotifier captures dispatcher-side notifier invocations
// without standing up the full issuecomment package wiring.
type stubIssueNotifier struct {
	mu                 sync.Mutex
	retryCalls         []stubCIRetryCall
	statusCalls        []uuid.UUID
	rejectCalls        []stubRunRejectedCall
	notApplicableCalls []stubRunNotApplicableCall
	err                error
}

// stubRunRejectedCall records a NotifyRunRejected invocation for the
// #599 plan-reviewer-guard tests.
type stubRunRejectedCall struct {
	repo        string
	scope       forge.CredentialScope
	issueNumber int
	workflowID  string
	stageID     string
}

// stubRunNotApplicableCall records a NotifyRunNotApplicable invocation for the
// #2361 applies_to admission-gate tests.
type stubRunNotApplicableCall struct {
	repo        string
	scope       forge.CredentialScope
	issueNumber int
	workflowID  string
	message     string
}

func (s *stubIssueNotifier) NotifyRunRejected(_ context.Context, repo string,
	scope forge.CredentialScope, issueNumber int, workflowID, stageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectCalls = append(s.rejectCalls, stubRunRejectedCall{
		repo: repo, scope: scope, issueNumber: issueNumber,
		workflowID: workflowID, stageID: stageID,
	})
	return s.err
}

func (s *stubIssueNotifier) NotifyRunNotApplicable(_ context.Context, repo string,
	scope forge.CredentialScope, issueNumber int, workflowID, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notApplicableCalls = append(s.notApplicableCalls, stubRunNotApplicableCall{
		repo: repo, scope: scope, issueNumber: issueNumber,
		workflowID: workflowID, message: message,
	})
	return s.err
}

// stubCIRetryCall records a NotifyCIRetry invocation for the #279
// retry-handler tests.
type stubCIRetryCall struct {
	runID       uuid.UUID
	parentRunID uuid.UUID
	checkName   string
	attempt     int
	max         int
}

func (s *stubIssueNotifier) NotifyCIRetry(_ context.Context, runID, parentRunID uuid.UUID,
	checkName string, attempt, max int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryCalls = append(s.retryCalls, stubCIRetryCall{
		runID: runID, parentRunID: parentRunID,
		checkName: checkName, attempt: attempt, max: max,
	})
	return s.err
}

func (s *stubIssueNotifier) NotifyStatusUpdateForRun(_ context.Context, runID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusCalls = append(s.statusCalls, runID)
	return s.err
}

// TestHandle_IssueTrigger_FiresStatusUpdate is the dispatcher-side
// integration test for E20.4 / #330. After CreateRun succeeds, the
// dispatcher seeds the sticky status comment so the operator sees
// the run's initial stage list in the issue thread without needing
// to wait for the first trace upload.
func TestHandle_IssueTrigger_FiresStatusUpdate(t *testing.T) {
	d, _, runs, _ := newDispatcherWithStubs(t)
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(notifier.statusCalls) != 1 {
		t.Fatalf("expected 1 NotifyStatusUpdateForRun call; got %d", len(notifier.statusCalls))
	}
	created := runs.created[0]
	if notifier.statusCalls[0] != created.ID {
		t.Errorf("status-update runID = %s, want %s", notifier.statusCalls[0], created.ID)
	}
}

// TestHandle_DispatchFailure_SuppressesStatusUpdate locks the
// failure-path behavior in: the dispatcher only seeds the sticky
// status comment when the workflow_dispatch call succeeded —
// commenting "Plan stage: dispatched" on a run whose dispatch
// returned 422 would be misleading. Mirrors the pickup-comment
// gate at the same call site.
func TestHandle_DispatchFailure_SuppressesStatusUpdate(t *testing.T) {
	d, gh, _, _ := newDispatcherWithStubs(t)
	gh.dispatchErr = errors.New("422 invalid ref")
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(notifier.statusCalls) != 0 {
		t.Errorf("status update should not fire when dispatch failed; got %d calls", len(notifier.statusCalls))
	}
}

// TestHandle_StatusUpdateError_DoesntFailDispatch covers the
// best-effort posture: a status-comment write failure logs but
// never unwinds the dispatch. The run is already in the DB; the
// status comment is operator UI, not state.
func TestHandle_StatusUpdateError_DoesntFailDispatch(t *testing.T) {
	d, _, _, _ := newDispatcherWithStubs(t)
	notifier := &stubIssueNotifier{err: errors.New("403 forbidden")}
	d.IssueNotifier = notifier

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Errorf("Handle should swallow status-update errors; got %v", err)
	}
	if len(notifier.statusCalls) != 1 {
		t.Errorf("notifier should still be called once; got %d", len(notifier.statusCalls))
	}
}

// stubApprovalHandler captures HandleApprovalCommand invocations
// so dispatcher routing tests can assert the handler is reached
// with the right params.
type stubApprovalHandler struct {
	mu    sync.Mutex
	calls []ApprovalCommandParams
	err   error
}

func (s *stubApprovalHandler) HandleApprovalCommand(_ context.Context, p ApprovalCommandParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, p)
	return s.err
}

func issueApproveCommentEvent(t *testing.T, body string) Event {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"action":  "created",
		"comment": map[string]any{"body": body},
		"issue":   map[string]any{"number": 1247},
		"repository": map[string]any{
			"full_name": "kuhlman-labs/fishhawk",
		},
		"installation": map[string]any{"id": 42},
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	ev, err := ParseEvent("issue_comment", "deliv-approve", raw)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestHandle_SlashApprove_RoutesToApprovalHandler(t *testing.T) {
	d, gh, _, _ := newDispatcherWithStubs(t)
	approver := &stubApprovalHandler{}
	d.ApprovalHandler = approver

	if err := d.Handle(context.Background(), issueApproveCommentEvent(t, "/fishhawk approve\n\nlooks good")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("approve command should not fire workflow_dispatch; got %d", gh.dispatchCalls)
	}
	if gh.specCalls != 0 {
		t.Errorf("approve command should not fetch the spec; got %d", gh.specCalls)
	}
	if len(approver.calls) != 1 {
		t.Fatalf("expected 1 approval handler call; got %d", len(approver.calls))
	}
	c := approver.calls[0]
	if c.Decision != MatchActionApprove {
		t.Errorf("decision = %q", c.Decision)
	}
	if c.SenderLogin != "alice" {
		t.Errorf("sender = %q", c.SenderLogin)
	}
	if c.IssueNumber != 1247 {
		t.Errorf("issue = %d", c.IssueNumber)
	}
	if c.Repo != "kuhlman-labs/fishhawk" {
		t.Errorf("repo = %q", c.Repo)
	}
	if c.Comment != "looks good" {
		t.Errorf("comment = %q", c.Comment)
	}
}

func TestHandle_SlashReject_RoutesToApprovalHandler(t *testing.T) {
	d, _, _, _ := newDispatcherWithStubs(t)
	approver := &stubApprovalHandler{}
	d.ApprovalHandler = approver

	if err := d.Handle(context.Background(), issueApproveCommentEvent(t, "/fishhawk reject")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(approver.calls) != 1 {
		t.Fatalf("expected 1 call; got %d", len(approver.calls))
	}
	if approver.calls[0].Decision != MatchActionReject {
		t.Errorf("decision = %q want reject", approver.calls[0].Decision)
	}
}

func TestHandle_SlashApprove_NoHandler_LogsAndSkips(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	// Leave d.ApprovalHandler unset.

	if err := d.Handle(context.Background(), issueApproveCommentEvent(t, "/fishhawk approve")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if gh.dispatchCalls != 0 || gh.specCalls != 0 {
		t.Errorf("approve command should not fire workflow_dispatch or fetch spec without handler")
	}
	if len(runs.created) != 0 {
		t.Errorf("approve command should not create a run; got %+v", runs.created)
	}
}

func TestHandle_SlashApprove_HandlerError_DoesntFailWebhook(t *testing.T) {
	d, _, _, _ := newDispatcherWithStubs(t)
	approver := &stubApprovalHandler{err: errors.New("forbidden")}
	d.ApprovalHandler = approver

	if err := d.Handle(context.Background(), issueApproveCommentEvent(t, "/fishhawk approve")); err != nil {
		t.Errorf("handler errors should be swallowed; got %v", err)
	}
	if len(approver.calls) != 1 {
		t.Errorf("handler should still be called; got %d", len(approver.calls))
	}
}

func TestHandle_ThreadsFollowupAsParent_WhenPriorRunIsActive(t *testing.T) {
	d, _, runs, _ := newDispatcherWithStubs(t)

	// Pre-seed an existing non-terminal run on the same trigger_ref.
	// The dispatcher's findParentRunID reads ListRuns; the stub
	// returns rows newest-first, so the most-recent active run wins.
	tr := "issue:1247"
	priorID := uuid.New()
	runs.created = append(runs.created, &run.Run{
		ID:            priorID,
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    DefaultWorkflowID,
		TriggerSource: run.TriggerGitHubIssue,
		TriggerRef:    &tr,
		State:         run.StateRunning,
		CreatedAt:     time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC),
	})

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if len(runs.created) != 2 {
		t.Fatalf("expected 2 runs (prior + new); got %d", len(runs.created))
	}
	newest := runs.created[len(runs.created)-1]
	if newest.ParentRunID == nil {
		t.Fatalf("ParentRunID should be set when a prior active run exists")
	}
	if *newest.ParentRunID != priorID {
		t.Errorf("ParentRunID = %s, want %s", newest.ParentRunID, priorID)
	}
}

func TestHandle_DoesNotThread_WhenPriorRunIsTerminal(t *testing.T) {
	d, _, runs, _ := newDispatcherWithStubs(t)

	// Pre-seed an existing terminal run; the dispatcher should
	// treat the new trigger as a fresh root rather than threading
	// it under the closed predecessor.
	tr := "issue:1247"
	runs.created = append(runs.created, &run.Run{
		ID:            uuid.New(),
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    DefaultWorkflowID,
		TriggerSource: run.TriggerGitHubIssue,
		TriggerRef:    &tr,
		State:         run.StateSucceeded,
		CreatedAt:     time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC),
	})

	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	newest := runs.created[len(runs.created)-1]
	if newest.ParentRunID != nil {
		t.Errorf("ParentRunID should be nil when prior run is terminal; got %v", newest.ParentRunID)
	}
}

func TestHandle_DoesNotThread_WhenNoPriorRun(t *testing.T) {
	d, _, runs, _ := newDispatcherWithStubs(t)
	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Fatalf("expected 1 run; got %d", len(runs.created))
	}
	if runs.created[0].ParentRunID != nil {
		t.Errorf("ParentRunID should be nil when there's no prior run; got %v", runs.created[0].ParentRunID)
	}
}

// --- workflow_run.failure routing ---

func workflowRunFailedEvent(t *testing.T) Event {
	t.Helper()
	body := workflowRunBody(t, nil) // failure conclusion, dispatch event, fishhawk.yml
	raw, _ := json.Marshal(map[string]any{
		"action": "completed",
		"workflow_run": map[string]any{
			"id":          int64(987654321),
			"path":        ".github/workflows/fishhawk.yml",
			"conclusion":  "failure",
			"status":      "completed",
			"event":       "workflow_dispatch",
			"head_branch": "main",
			"head_sha":    "abc123",
		},
		"repository": map[string]any{
			"full_name": "kuhlman-labs/fishhawk",
		},
		"installation": map[string]any{"id": 42},
		"sender":       map[string]any{"login": "fishhawk-app[bot]", "type": "User"},
	})
	_ = body // produced for the matcher unit tests; we rebuild a richer event here
	ev, err := ParseEvent("workflow_run", "deliv-wfrun", raw)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// seedDispatchedStage adds a fake stage in the `dispatched` state to
// the stub's createdStages so FailStage can walk it through running →
// failed. Returns the stage id for assertion-side use.
func seedDispatchedStage(t *testing.T, runs *stubRuns) uuid.UUID {
	t.Helper()
	id := uuid.New()
	runs.mu.Lock()
	runs.createdStages = append(runs.createdStages, &run.Stage{
		ID: id, RunID: uuid.New(), Sequence: 0, Type: run.StageTypePlan,
		ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
		State: run.StageStateDispatched,
	})
	runs.mu.Unlock()
	return id
}

func TestHandle_RunnerActionFailed_TransitionsStageToFailedC(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	stageID := seedDispatchedStage(t, runs)
	gh.workflowRun = &githubclient.WorkflowRun{
		ID:         987654321,
		Conclusion: "failure",
		Status:     "completed",
		Event:      "workflow_dispatch",
		Inputs: map[string]string{
			"run_id":      uuid.New().String(),
			"stage_id":    stageID.String(),
			"workflow_id": "feature_change",
		},
		HTMLURL: "https://github.com/kuhlman-labs/fishhawk/actions/runs/987654321",
	}

	if err := d.Handle(context.Background(), workflowRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if gh.workflowRunCalls != 1 {
		t.Errorf("expected 1 GetWorkflowRun call; got %d", gh.workflowRunCalls)
	}
	if gh.workflowRunCall.runID != 987654321 {
		t.Errorf("GetWorkflowRun runID = %d", gh.workflowRunCall.runID)
	}

	// FailStage walks dispatched -> running -> failed, so we expect
	// two transition records on the stub.
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if len(runs.transitions) != 2 {
		t.Fatalf("expected 2 transitions (running, failed); got %d: %+v",
			len(runs.transitions), runs.transitions)
	}
	if runs.transitions[0].StageID != stageID || runs.transitions[0].To != run.StageStateRunning {
		t.Errorf("first transition = %+v, want (stageID, running)", runs.transitions[0])
	}
	if runs.transitions[1].StageID != stageID || runs.transitions[1].To != run.StageStateFailed {
		t.Errorf("second transition = %+v, want (stageID, failed)", runs.transitions[1])
	}
}

func TestHandle_RunnerActionFailed_NotADispatchedRun_Skips(t *testing.T) {
	// A workflow_run.completed with no stage_id input — e.g. a
	// run fired by something other than Fishhawk's dispatcher
	// (manual trigger, scheduled cron). We can't match it; just
	// log and move on.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.workflowRun = &githubclient.WorkflowRun{
		ID:     987654321,
		Inputs: map[string]string{},
	}

	if err := d.Handle(context.Background(), workflowRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.transitions) != 0 {
		t.Errorf("no stage_id input should mean no transition; got %+v", runs.transitions)
	}
}

func TestHandle_RunnerActionFailed_StageAlreadyTerminal_Idempotent(t *testing.T) {
	// The trace upload may have landed before the workflow_run
	// webhook arrived (e.g., trace POST then runner exit). The
	// stage is already in awaiting_approval; FailStage's
	// transition to failed-from-awaiting_approval succeeds.
	// Confirms that the handler doesn't 5xx and that re-deliveries
	// don't break.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	stageID := uuid.New()
	runs.mu.Lock()
	runs.createdStages = append(runs.createdStages, &run.Stage{
		ID: stageID, Sequence: 0, Type: run.StageTypePlan,
		ExecutorKind: run.ExecutorAgent,
		State:        run.StageStateAwaitingApproval,
	})
	runs.mu.Unlock()
	gh.workflowRun = &githubclient.WorkflowRun{
		ID:     987654321,
		Inputs: map[string]string{"stage_id": stageID.String()},
	}

	if err := d.Handle(context.Background(), workflowRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	// awaiting_approval -> failed is one transition (no running step).
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if len(runs.transitions) != 1 || runs.transitions[0].To != run.StageStateFailed {
		t.Errorf("expected 1 transition to failed; got %+v", runs.transitions)
	}
}

func TestHandle_RunnerActionFailed_GetWorkflowRunErrors_LogsAndReturns(t *testing.T) {
	d, gh, runs, _ := newDispatcherWithStubs(t)
	gh.workflowRunErr = errors.New("github 5xx")

	// Should not surface as a webhook error. We log + return nil so
	// GitHub doesn't retry the delivery — the watchdog will still
	// time out the stage.
	if err := d.Handle(context.Background(), workflowRunFailedEvent(t)); err != nil {
		t.Errorf("Handle should swallow lookup errors; got %v", err)
	}
	if len(runs.transitions) != 0 {
		t.Errorf("no transition expected on lookup failure; got %+v", runs.transitions)
	}
}

func TestPickPrimaryGate(t *testing.T) {
	// Approval wins over check, in any order, even if the check
	// gate appears first in the spec — the review-stage UI's
	// approval-vs-check decision depends on the right pick.
	checkGate := spec.Gate{Type: spec.GateTypeCheck}
	approvalGate := spec.Gate{Type: spec.GateTypeApproval, Approvers: &spec.Approvers{AnyOf: []string{"founder"}}}

	if got := pickPrimaryGate([]spec.Gate{checkGate, approvalGate}); got == nil || got.Type != spec.GateTypeApproval {
		t.Errorf("approval-after-check: got %+v, want approval", got)
	}
	if got := pickPrimaryGate([]spec.Gate{approvalGate, checkGate}); got == nil || got.Type != spec.GateTypeApproval {
		t.Errorf("approval-before-check: got %+v, want approval", got)
	}
	if got := pickPrimaryGate([]spec.Gate{checkGate}); got == nil || got.Type != spec.GateTypeCheck {
		t.Errorf("check-only: got %+v, want check", got)
	}
	if got := pickPrimaryGate(nil); got != nil {
		t.Errorf("empty gates: got %+v, want nil", got)
	}
}

// --- Dispatcher.Handle: CI-failure retry (#278) ---

// checkRunFailedEvent builds a fully-formed check_run.completed
// event with the failure-bucket defaults checkRunBody uses. The
// Handle path needs the same envelope ParseEvent populates
// (sender, installation, repository) — checkRunBody only fills
// the check_run payload itself.
func checkRunFailedEvent(t *testing.T) Event {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"action": "completed",
		"check_run": map[string]any{
			"name":       "ci/build",
			"head_sha":   "abc123",
			"conclusion": "failure",
			"status":     "completed",
			"pull_requests": []map[string]any{
				{"number": 42},
			},
		},
		"repository":   map[string]any{"full_name": "kuhlman-labs/fishhawk"},
		"installation": map[string]any{"id": 42},
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	ev, err := ParseEvent("check_run", "deliv-checkrun-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// checkRunEventWith is checkRunFailedEvent with the conclusion and head_sha
// chosen by the caller (#4706): the same required check (ci/build) on PR 42.
func checkRunEventWith(t *testing.T, conclusion, headSHA string) Event {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"action": "completed",
		"check_run": map[string]any{
			"name":       "ci/build",
			"head_sha":   headSHA,
			"conclusion": conclusion,
			"status":     "completed",
			"pull_requests": []map[string]any{
				{"number": 42},
			},
		},
		"repository":   map[string]any{"full_name": "kuhlman-labs/fishhawk"},
		"installation": map[string]any{"id": 42},
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	ev, err := ParseEvent("check_run", "deliv-checkrun-"+conclusion+"-"+headSHA, raw)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// ciRetrySpec extends validSpec with a 2-stage shape (plan +
// implement) and an explicit on_ci_failure.max_retries — the retry
// handler reads the cached spec on the parent run to pick the cap.
const ciRetrySpec = `version: "0.3"
roles:
  tech_lead:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Test workflow with retries
    on_ci_failure:
      max_retries: 1
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
            sla: 4_business_hours
      - id: implement
        type: implement
        executor:
          agent: claude-code
`

// seedParentRunForRetry inserts a parent run into the stubRuns that
// matches the PR coordinates used by checkRunFailedEvent (PR #42)
// and is shaped the way a real run would be: trigger ref, PR URL
// stamped, required-checks snapshot covering "ci/build", and the
// cached workflow spec available so resolveRetryPolicy succeeds.
func seedParentRunForRetry(t *testing.T, runs *stubRuns, repo, specYAML string, retryAttempt int) *run.Run {
	t.Helper()
	prURL := "https://github.com/" + repo + "/pull/42"
	triggerRef := "issue:1247"
	installID := int64(42)
	r := &run.Run{
		ID:             uuid.New(),
		Repo:           repo,
		WorkflowID:     "feature_change",
		WorkflowSHA:    "feedf00d",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installID,
		PullRequestURL: &prURL,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{
			Contexts: []string{"ci/build"},
			Sources:  []string{"branch_protection"},
		},
		WorkflowSpec:       []byte(specYAML),
		RetryAttempt:       retryAttempt,
		MaxRetriesSnapshot: 1, // ciRetrySpec sets max_retries: 1
		RunnerKind:         run.RunnerKindGitHubActions,
		State:              run.StateRunning,
		CreatedAt:          time.Now().Add(-time.Minute).UTC(),
		UpdatedAt:          time.Now().Add(-time.Minute).UTC(),
	}
	runs.mu.Lock()
	runs.created = append(runs.created, r)
	runs.mu.Unlock()
	return r
}

// TestHandle_CIFailureRetry_InheritsParentWorkingDir pins the sibling mint
// site of E48.100 / #2547: a CI-failure retry executes against the same
// checkout the run it retries is anchored to, so the retry child inherits the
// parent's #2483 working_dir binding at mint. The unbound case is the paired
// control — an unbound parent still mints an empty binding, so the bound
// assertion cannot be satisfied by stamping a constant. Deleting
// `WorkingDir: parent.WorkingDir` from handleCIFailureRetry's CreateRunParams
// turns the bound case red and leaves the unbound case green.
func TestHandle_CIFailureRetry_InheritsParentWorkingDir(t *testing.T) {
	bound := t.TempDir()
	cases := []struct {
		name    string
		binding string
	}{
		{"bound_parent_child_inherits", bound},
		{"unbound_parent_child_empty", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, _, runs, _ := newDispatcherWithStubs(t)
			d.Artifacts = &stubArtifacts{}
			d.IssueNotifier = &stubIssueNotifier{}
			parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
			// Seeded by construction, before the handler runs.
			parent.WorkingDir = tc.binding

			if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(runs.created) != 2 {
				t.Fatalf("runs.created = %d, want 2 (parent + retry child)", len(runs.created))
			}
			if got := runs.created[1].WorkingDir; got != tc.binding {
				t.Errorf("retry child working_dir = %q, want %q (inherited from parent)", got, tc.binding)
			}
		})
	}
}

// TestHandle_CIFailureRetry_ChildInheritsIssueContext pins delta 2 of
// E67.17 / #2589. Before ChildParamsFrom, IssueContext appeared nowhere in
// handleCIFailureRetry: the retry child was minted with a nil cached issue
// context and the prompt builder fell back to a GitHub refetch that a run
// carrying no installation cannot make. A retry works the SAME issue as the
// run it retries, so it now reuses the parent's cached context — matching
// handleRecoverRun, which already did. The nil-context sibling is the paired
// control: an uncached parent still mints a nil child context, so the bound
// case cannot pass by stamping a constant. Deleting the IssueContext row +
// copy from ChildParamsFrom turns the cached case red and leaves the sibling
// green.
func TestHandle_CIFailureRetry_ChildInheritsIssueContext(t *testing.T) {
	cached := &run.IssueContext{
		Number: 2589,
		Title:  "Inherit run-from-run fields by construction",
		Body:   "the parent's cached issue body",
		URL:    "https://github.com/kuhlman-labs/fishhawk/issues/2589",
	}
	cases := []struct {
		name string
		ic   *run.IssueContext
	}{
		{"cached_parent_child_inherits", cached},
		{"uncached_parent_child_nil", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, _, runs, _ := newDispatcherWithStubs(t)
			d.Artifacts = &stubArtifacts{}
			d.IssueNotifier = &stubIssueNotifier{}
			parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
			// Seeded by construction, before the handler runs.
			parent.IssueContext = tc.ic

			if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(runs.created) != 2 {
				t.Fatalf("runs.created = %d, want 2 (parent + retry child)", len(runs.created))
			}
			got := runs.created[1].IssueContext
			if tc.ic == nil {
				if got != nil {
					t.Errorf("retry child issue_context = %#v, want nil (uncached parent)", got)
				}
				return
			}
			if got == nil {
				t.Fatal("retry child issue_context = nil, want the parent's cached context")
			}
			if got.Number != tc.ic.Number || got.Title != tc.ic.Title {
				t.Errorf("retry child issue_context = {number:%d title:%q}, want {number:%d title:%q}",
					got.Number, got.Title, tc.ic.Number, tc.ic.Title)
			}
		})
	}
}

// TestHandle_CIFailureRetry_ChildDropsEmptyTriggerRefAndZeroInstallationID
// pins the KEPT normalization (E67.17 / #2589 delta 3 — a decision, not a
// change). Handle stamps `InstallationID: &installationID` from the raw
// event, so a webhook run with no App installation persists a
// pointer-to-ZERO; a pointer-to-empty-string trigger_ref is the same shape.
// ChildParamsFrom inherits both verbatim, so handleCIFailureRetry normalizes
// them back to nil after the call rather than handing the retry child a bogus
// installation id where it currently gets nil and falls back to the operator
// token. The non-degenerate sibling asserts REAL values ARE carried, so the
// normalization cannot be satisfied by unconditionally nilling the fields.
// Deleting the two `params.X = nil` lines turns the degenerate case red.
func TestHandle_CIFailureRetry_ChildDropsEmptyTriggerRefAndZeroInstallationID(t *testing.T) {
	emptyRef := ""
	zeroInstall := int64(0)
	realRef := "issue:1247"
	realInstall := int64(42)
	cases := []struct {
		name         string
		triggerRef   *string
		installation *int64
		wantRef      *string
		wantInstall  *int64
	}{
		{"degenerate_parent_child_gets_nil", &emptyRef, &zeroInstall, nil, nil},
		{"real_parent_child_carries_values", &realRef, &realInstall, &realRef, &realInstall},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, _, runs, _ := newDispatcherWithStubs(t)
			d.Artifacts = &stubArtifacts{}
			d.IssueNotifier = &stubIssueNotifier{}
			parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
			// Seeded by construction, before the handler runs.
			parent.TriggerRef = tc.triggerRef
			parent.InstallationID = tc.installation

			if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(runs.created) != 2 {
				t.Fatalf("runs.created = %d, want 2 (parent + retry child)", len(runs.created))
			}
			child := runs.created[1]

			switch {
			case tc.wantRef == nil && child.TriggerRef != nil:
				t.Errorf("retry child trigger_ref = %q, want nil (parent held a pointer to \"\")", *child.TriggerRef)
			case tc.wantRef != nil && child.TriggerRef == nil:
				t.Errorf("retry child trigger_ref = nil, want %q", *tc.wantRef)
			case tc.wantRef != nil && *child.TriggerRef != *tc.wantRef:
				t.Errorf("retry child trigger_ref = %q, want %q", *child.TriggerRef, *tc.wantRef)
			}

			switch {
			case tc.wantInstall == nil && child.InstallationID != nil:
				t.Errorf("retry child installation_id = %d, want nil (parent held a pointer to 0)", *child.InstallationID)
			case tc.wantInstall != nil && child.InstallationID == nil:
				t.Errorf("retry child installation_id = nil, want %d", *tc.wantInstall)
			case tc.wantInstall != nil && *child.InstallationID != *tc.wantInstall:
				t.Errorf("retry child installation_id = %d, want %d", *child.InstallationID, *tc.wantInstall)
			}
		})
	}
}

func TestHandle_CIFailureRetry_HappyPath_DispatchesChild(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	// Child run created with parent_run_id + retry_attempt=1, and
	// the cached spec / snapshot carried forward.
	if len(runs.created) != 2 {
		t.Fatalf("runs.created = %d, want 2 (parent + child)", len(runs.created))
	}
	child := runs.created[1]
	if child.ParentRunID == nil || *child.ParentRunID != parent.ID {
		t.Errorf("child.ParentRunID = %v, want %s", child.ParentRunID, parent.ID)
	}
	if child.RetryAttempt != 1 {
		t.Errorf("child.RetryAttempt = %d, want 1", child.RetryAttempt)
	}
	if child.WorkflowID != parent.WorkflowID || child.WorkflowSHA != parent.WorkflowSHA {
		t.Errorf("child workflow_id/sha = %q/%q, want %q/%q",
			child.WorkflowID, child.WorkflowSHA, parent.WorkflowID, parent.WorkflowSHA)
	}
	if child.RequiredChecksSnapshot == nil ||
		len(child.RequiredChecksSnapshot.Contexts) != 1 ||
		child.RequiredChecksSnapshot.Contexts[0] != "ci/build" {
		t.Errorf("child snapshot didn't carry over: %+v", child.RequiredChecksSnapshot)
	}
	// Child inherits the parent's max_retries snapshot so a long-
	// running chain sees the same N/M on every row (#280).
	if child.MaxRetriesSnapshot != parent.MaxRetriesSnapshot {
		t.Errorf("child.MaxRetriesSnapshot = %d, want %d (inherited)",
			child.MaxRetriesSnapshot, parent.MaxRetriesSnapshot)
	}

	// Only the implement stage should be created for the retry —
	// plan is skipped (variant A from the issue body).
	var childStages []*run.Stage
	for _, st := range runs.createdStages {
		if st.RunID == child.ID {
			childStages = append(childStages, st)
		}
	}
	if len(childStages) != 1 {
		t.Fatalf("child stages = %d, want 1 (plan skipped)", len(childStages))
	}
	if childStages[0].Type != run.StageTypeImplement {
		t.Errorf("child stage type = %q, want implement", childStages[0].Type)
	}

	// workflow_dispatch was fired.
	if gh.dispatchCalls != 1 {
		t.Errorf("DispatchWorkflow calls = %d, want 1", gh.dispatchCalls)
	}
	// E45.8 flip: the CI-retry caller now passes the parent's installation as a
	// forge.CredentialScope (was a bare int64), so the github_actions backend
	// authenticates as the parent's installation (42) rather than skipping.
	if gh.dispatchCall.scope != forge.FromGitHubInstallationID(42) {
		t.Errorf("dispatch scope = %v, want scope for installation 42", gh.dispatchCall.scope)
	}

	// One ci_failure_retry_dispatched audit row chained against the
	// child run.
	var dispatched *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "ci_failure_retry_dispatched" {
			dispatched = &au.appended[i]
			break
		}
	}
	if dispatched == nil {
		t.Fatalf("expected ci_failure_retry_dispatched audit row; got %+v", au.appended)
	}
	if dispatched.RunID != child.ID {
		t.Errorf("audit RunID = %s, want %s (child)", dispatched.RunID, child.ID)
	}

	// Notifier fired with the right attempt/max.
	if len(notifier.retryCalls) != 1 {
		t.Fatalf("notifier.retryCalls = %d, want 1", len(notifier.retryCalls))
	}
	rc := notifier.retryCalls[0]
	if rc.runID != child.ID || rc.parentRunID != parent.ID || rc.attempt != 1 || rc.max != 1 {
		t.Errorf("notifier call = %+v, want runID=%s parent=%s attempt=1 max=1",
			rc, child.ID, parent.ID)
	}
}

// TestHandle_CIFailureRetry_LocalRunner_StaysPending pins the runnerbackend-seam
// host-dispatched branch (E45.7 / ADR-022 / #445): a retry child inheriting a
// LOCAL runner_kind mints the run + implement stage but fires NO
// workflow_dispatch — the stage stays pending for the agent to discover. This
// is the migrated counterpart of the happy path's github_actions fire.
func TestHandle_CIFailureRetry_LocalRunner_StaysPending(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	// Flip the parent to the local runner so the child inherits runner_kind=local.
	parent.RunnerKind = run.RunnerKindLocal

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	// The child run + its implement stage are still created.
	if len(runs.created) != 2 {
		t.Fatalf("runs.created = %d, want 2 (parent + child)", len(runs.created))
	}
	child := runs.created[1]

	// But NO workflow_dispatch fired — the local child stays pending.
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0 (local runner stays pending)", gh.dispatchCalls)
	}
	for _, st := range runs.createdStages {
		if st.RunID == child.ID && st.State != run.StageStatePending {
			t.Errorf("child stage %s state = %q, want pending (no dispatch)", st.Type, st.State)
		}
	}

	// The dispatch audit is still chained (dispatchErr is nil — a skip, not a
	// failure), and the retry comment-back still fires.
	var dispatched *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "ci_failure_retry_dispatched" {
			dispatched = &au.appended[i]
			break
		}
	}
	if dispatched == nil {
		t.Fatalf("expected ci_failure_retry_dispatched audit row; got %+v", au.appended)
	}
	if len(notifier.retryCalls) != 1 {
		t.Errorf("notifier.retryCalls = %d, want 1 (comment-back still fires)", len(notifier.retryCalls))
	}
}

// TestHandle_CIFailureRetry_UnwiredGitHub_NoSilentDispatch pins the
// unwired-GitHub edge of the runnerbackend seam (E45.7 fix-up). A github_actions
// retry child whose backend client is nil must NOT be silently transitioned to
// dispatched: the github_actions backend warn+skips a nil client (TriggerStage
// returns nil), and without the dispatchErr guard the child stage would land in
// dispatched with no runner behind it. The guard surfaces a dispatch failure so
// the stage stays pending, the audit records dispatch_failed, and the
// comment-back does not fire. Handle still returns nil (a dispatch failure here
// is not a transient 5xx).
func TestHandle_CIFailureRetry_UnwiredGitHub_NoSilentDispatch(t *testing.T) {
	d, _, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier
	// Parent inherits github_actions (seedParentRunForRetry default), so the child
	// routes through the github_actions backend — but the client is unwired.
	child := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	_ = child
	d.GitHub = nil // unwired GitHub deployment

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v (unwired GitHub must not surface a transient error)", err)
	}

	// The child run + its implement stage are still created.
	if len(runs.created) != 2 {
		t.Fatalf("runs.created = %d, want 2 (parent + child)", len(runs.created))
	}
	childRun := runs.created[1]

	// No stage was transitioned to dispatched — the child stays pending so a
	// later delivery (or a wired retry) can pick it up.
	for _, tr := range runs.transitions {
		if tr.To == run.StageStateDispatched {
			t.Errorf("unwired github_actions dispatch must not transition a stage to dispatched; got %+v", tr)
		}
	}
	for _, st := range runs.createdStages {
		if st.RunID == childRun.ID && st.State != run.StageStatePending {
			t.Errorf("child stage %s state = %q, want pending (dispatch failed)", st.Type, st.State)
		}
	}

	// The dispatch audit records the failure (outcome=dispatch_failed).
	var dispatched *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "ci_failure_retry_dispatched" {
			dispatched = &au.appended[i]
			break
		}
	}
	if dispatched == nil {
		t.Fatalf("expected ci_failure_retry_dispatched audit row; got %+v", au.appended)
	}
	var payload map[string]any
	if err := json.Unmarshal(dispatched.Payload, &payload); err != nil {
		t.Fatalf("audit payload unmarshal: %v", err)
	}
	if payload["outcome"] != "dispatch_failed" {
		t.Errorf("audit outcome = %v, want dispatch_failed", payload["outcome"])
	}

	// Comment-back does NOT fire on a dispatch failure.
	if len(notifier.retryCalls) != 0 {
		t.Errorf("notifier.retryCalls = %d, want 0 (no comment-back on dispatch failure)", len(notifier.retryCalls))
	}
}

// TestHandle_CIFailureRetry_NoInstallation_NoSilentDispatch pins the sibling
// zero-installation edge of the runnerbackend seam (E45.7 fix-up). A wired
// github_actions deployment whose retry PARENT carries a nil InstallationID
// (dispatcher.go defaults installationID to 0 — e.g. a trigger_source=cli parent
// with runner_kind=github_actions) still reaches TriggerStage, which warn+skips
// a zero InstallationID (returns nil). Without the second dispatchErr guard the
// child stage would land in dispatched with no runner behind it. The guard
// surfaces a dispatch failure so the stage stays pending, the audit records
// dispatch_failed, and the comment-back does not fire — even though d.GitHub is
// wired.
func TestHandle_CIFailureRetry_NoInstallation_NoSilentDispatch(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier
	// Parent inherits github_actions but carries NO installation_id, so the child
	// routes through the wired github_actions backend with installationID 0.
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	parent.InstallationID = nil

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v (zero installation must not surface a transient error)", err)
	}

	// The child run + its implement stage are still created.
	if len(runs.created) != 2 {
		t.Fatalf("runs.created = %d, want 2 (parent + child)", len(runs.created))
	}
	childRun := runs.created[1]

	// The wired github_actions backend warn+skipped on installation 0 — no
	// workflow_dispatch fired.
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0 (installation 0 skips)", gh.dispatchCalls)
	}

	// No stage was transitioned to dispatched — the child stays pending.
	for _, tr := range runs.transitions {
		if tr.To == run.StageStateDispatched {
			t.Errorf("zero-installation github_actions dispatch must not transition a stage to dispatched; got %+v", tr)
		}
	}
	for _, st := range runs.createdStages {
		if st.RunID == childRun.ID && st.State != run.StageStatePending {
			t.Errorf("child stage %s state = %q, want pending (dispatch failed)", st.Type, st.State)
		}
	}

	// The dispatch audit records the failure (outcome=dispatch_failed).
	var dispatched *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "ci_failure_retry_dispatched" {
			dispatched = &au.appended[i]
			break
		}
	}
	if dispatched == nil {
		t.Fatalf("expected ci_failure_retry_dispatched audit row; got %+v", au.appended)
	}
	var payload map[string]any
	if err := json.Unmarshal(dispatched.Payload, &payload); err != nil {
		t.Fatalf("audit payload unmarshal: %v", err)
	}
	if payload["outcome"] != "dispatch_failed" {
		t.Errorf("audit outcome = %v, want dispatch_failed", payload["outcome"])
	}

	// Comment-back does NOT fire on a dispatch failure.
	if len(notifier.retryCalls) != 0 {
		t.Errorf("notifier.retryCalls = %d, want 0 (no comment-back on dispatch failure)", len(notifier.retryCalls))
	}
}

func TestHandle_CIFailureRetry_CapHit_EmitsExhaustedAudit(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	// Parent already at retry_attempt=1, spec caps at 1 → cap hit.
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 1)

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if len(runs.created) != 1 {
		t.Errorf("runs.created = %d, want 1 (no child)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0 (cap hit)", gh.dispatchCalls)
	}
	var exhausted *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "ci_retry_exhausted" {
			exhausted = &au.appended[i]
			break
		}
	}
	if exhausted == nil {
		t.Fatalf("expected ci_retry_exhausted audit row; got %+v", au.appended)
	}
	if exhausted.RunID != parent.ID {
		t.Errorf("exhausted.RunID = %s, want %s (parent)", exhausted.RunID, parent.ID)
	}
}

func TestHandle_CIFailureRetry_PRNotFishhawkManaged_Skips(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	// No parent seeded — no Fishhawk run touches PR #42.

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 0 {
		t.Errorf("runs.created = %d, want 0 (PR not managed)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit rows = %d, want 0", len(au.appended))
	}
}

func TestHandle_CIFailureRetry_CheckNotRequired_Skips(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	// Parent's snapshot only requires "lint", but the event names
	// "ci/build" — failure isn't a merge blocker.
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	parent.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{
		Contexts: []string{"lint"},
		Sources:  []string{"branch_protection"},
	}

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Errorf("runs.created = %d, want 1 (no child)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit rows = %d, want 0 (non-required check skipped silently)", len(au.appended))
	}
}

// --- #4813: decomposed-parent refusal ------------------------------------

// seedSliceChildOf inserts a slice child row decomposed from parentID — the
// shape the decomposition probe (decomposedParentSkipReason) reads. It carries
// no PullRequestURL, like a real slice child before consolidation, so it is
// invisible to the PR-URL lookup and only the DecomposedFrom filter finds it.
func seedSliceChildOf(t *testing.T, runs *stubRuns, repo string, parentID uuid.UUID, kind string) *run.Run {
	t.Helper()
	idx := 0
	r := &run.Run{
		ID:             uuid.New(),
		Repo:           repo,
		WorkflowID:     "feature_change",
		WorkflowSHA:    "feedf00d",
		TriggerSource:  run.TriggerGitHubIssue,
		DecomposedFrom: &parentID,
		SliceIndex:     &idx,
		RunnerKind:     kind,
		State:          run.StateSucceeded,
		CreatedAt:      time.Now().Add(-time.Minute).UTC(),
		UpdatedAt:      time.Now().Add(-time.Minute).UTC(),
	}
	runs.mu.Lock()
	runs.created = append(runs.created, r)
	runs.mu.Unlock()
	return r
}

// ciRetrySkippedRows returns the ci_retry_skipped rows chained to a run, each
// with its decoded payload, in append order.
func ciRetrySkippedRows(t *testing.T, au *stubAudit) ([]audit.ChainAppendParams, []map[string]any) {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var rows []audit.ChainAppendParams
	var payloads []map[string]any
	for _, a := range au.appended {
		if a.Category != "ci_retry_skipped" {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			t.Fatalf("unmarshal ci_retry_skipped payload: %v", err)
		}
		rows = append(rows, a)
		payloads = append(payloads, p)
	}
	return rows, payloads
}

// TestHandle_CIFailureRetry_DecomposedParent_RefusesRetryNamingLineage is the
// done-means test for #4813. The failing required check is on a decomposed
// parent's consolidated PR; a retry child minted there would re-run a lineage
// the decomposition already replaced. The handler must mint nothing, dispatch
// nothing, notify nothing, and leave exactly one ci_retry_skipped row chained to
// the parent naming WHY. Reason strings are compared as LITERALS, not constants,
// so a rename or a no-op touch cannot pass.
//
// Counterfactual: replacing `return ciRetrySkipDecomposedParent` in
// decomposedParentSkipReason with `return ""` lets the parent pass the dedup and
// cap and this test observes a minted child.
func TestHandle_CIFailureRetry_DecomposedParent_RefusesRetryNamingLineage(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	seedSliceChildOf(t, runs, parent.Repo, parent.ID, run.RunnerKindGitHubActions)

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if len(runs.created) != 2 {
		t.Errorf("runs.created = %d, want 2 (parent + slice child; no retry child)", len(runs.created))
	}
	if len(runs.createdStages) != 0 {
		t.Errorf("stages created = %d, want 0 (no retry child, no stage)", len(runs.createdStages))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	if len(notifier.retryCalls) != 0 {
		t.Errorf("NotifyCIRetry calls = %d, want 0", len(notifier.retryCalls))
	}
	for _, a := range au.appended {
		if a.Category == "ci_failure_retry_dispatched" {
			t.Errorf("a ci_failure_retry_dispatched row was written for a refused retry (chained to %s)", a.RunID)
		}
	}
	rows, payloads := ciRetrySkippedRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("ci_retry_skipped rows = %d, want exactly 1; audit categories: %v", len(rows), auditCategories(au))
	}
	if rows[0].RunID != parent.ID {
		t.Errorf("row chained to %s, want the parent %s", rows[0].RunID, parent.ID)
	}
	p := payloads[0]
	if got, _ := p["reason"].(string); got != "decomposed_parent_consolidated_lineage" {
		t.Errorf("reason = %q, want %q", got, "decomposed_parent_consolidated_lineage")
	}
	if got, _ := p["run_id"].(string); got != parent.ID.String() {
		t.Errorf("payload run_id = %q, want %s", got, parent.ID)
	}
	if got, _ := p["check_name"].(string); got != "ci/build" {
		t.Errorf("payload check_name = %q, want ci/build", got)
	}
	if got, _ := p["head_sha"].(string); got != "abc123" {
		t.Errorf("payload head_sha = %q, want abc123", got)
	}
	if got, _ := p["pr_number"].(float64); int(got) != 42 {
		t.Errorf("payload pr_number = %v, want 42", p["pr_number"])
	}
}

// TestHandle_CIFailureRetry_ChildrenLookupFailure_RefusesRetry pins the FAIL
// CLOSED half. decomposedProbeErr fails ONLY the DecomposedFrom-filtered probe —
// listErr cannot serve, it would fail the PR lookup first — and NO slice row is
// seeded, so the only thing standing between this delivery and a minted child is
// the probe-error branch. The fixture records no head and is under the cap, so
// nothing downstream masks a fail-open.
//
// Counterfactual: replacing `return ciRetrySkipChildrenLookupFailed` with
// `return ""` fails open and this test observes a minted child.
func TestHandle_CIFailureRetry_ChildrenLookupFailure_RefusesRetry(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	runs.decomposedProbeErr = errors.New("children lookup: connection reset")

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v (a probe failure must refuse quietly, not 5xx)", err)
	}

	if len(runs.created) != 1 {
		t.Errorf("runs.created = %d, want 1 (no child minted on a failed probe)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	if len(notifier.retryCalls) != 0 {
		t.Errorf("NotifyCIRetry calls = %d, want 0", len(notifier.retryCalls))
	}
	rows, payloads := ciRetrySkippedRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("ci_retry_skipped rows = %d, want exactly 1; audit categories: %v", len(rows), auditCategories(au))
	}
	if rows[0].RunID != parent.ID {
		t.Errorf("row chained to %s, want the parent %s", rows[0].RunID, parent.ID)
	}
	if got, _ := payloads[0]["reason"].(string); got != "decomposition_children_lookup_failed" {
		t.Errorf("reason = %q, want %q", got, "decomposition_children_lookup_failed")
	}
}

// TestHandle_CIFailureRetry_DecomposedParent_AuditAppendFailure_StillRefuses
// pins that a failed audit append never unwinds the refusal: the retry was
// already declined, and an error return would 5xx the delivery so the forge
// redelivers it into the same refusal.
func TestHandle_CIFailureRetry_DecomposedParent_AuditAppendFailure_StillRefuses(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	seedSliceChildOf(t, runs, parent.Repo, parent.ID, run.RunnerKindGitHubActions)
	au.appendErr = errors.New("audit table down")

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v (an audit append failure must not turn a refusal into a 5xx)", err)
	}
	if len(runs.created) != 2 {
		t.Errorf("runs.created = %d, want 2 (a failed audit append must not let a child through)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
}

// TestHandle_CIFailureRetry_DecomposedParent_RefusesBeforeHeadSHADedup is the
// placement pin against the head_sha dedup. The parent's consolidated
// pull_request artifact records the consolidated head SHA, so a failure AT that
// SHA is exactly the failing SHA here. runOnHeadSHAExists then reports a
// duplicate and returns silently — it is a MASKING downstream guard for the
// no-child assertion, which would stay green with the control moved after it.
// Only the ROW assertion isolates the placement: the refusal must be recorded.
//
// Counterfactual: replacing the call site's condition with
// `if reason := ""; reason != "" {` leaves no child either way (the dedup
// swallows it) but writes no row, so the row assertion goes red.
func TestHandle_CIFailureRetry_DecomposedParent_RefusesBeforeHeadSHADedup(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	arts := &stubArtifacts{}
	d.Artifacts = arts
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	seedSliceChildOf(t, runs, parent.Repo, parent.ID, run.RunnerKindGitHubActions)
	recordHeadSHA(t, runs, arts, parent.ID, "abc123") // the failing SHA IS the recorded head

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 2 {
		t.Errorf("runs.created = %d, want 2 (no retry child)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	rows, payloads := ciRetrySkippedRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("ci_retry_skipped rows = %d, want exactly 1 — the head_sha dedup must not swallow the refusal with no record; audit categories: %v",
			len(rows), auditCategories(au))
	}
	if got, _ := payloads[0]["reason"].(string); got != "decomposed_parent_consolidated_lineage" {
		t.Errorf("reason = %q, want %q", got, "decomposed_parent_consolidated_lineage")
	}
}

// TestHandle_CIFailureRetry_DecomposedParent_RefusedAheadOfRetryCap is the
// placement pin against the retry cap: a decomposed parent already at its cap
// must report the REAL reason, not ci_retry_exhausted.
func TestHandle_CIFailureRetry_DecomposedParent_RefusedAheadOfRetryCap(t *testing.T) {
	d, _, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	// retry_attempt=1 with ciRetrySpec's max_retries of 1: the cap is hit.
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 1)
	seedSliceChildOf(t, runs, parent.Repo, parent.ID, run.RunnerKindGitHubActions)

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	for _, a := range au.appended {
		if a.Category == "ci_retry_exhausted" {
			t.Fatalf("a capped decomposed parent reported ci_retry_exhausted; want the real reason (chained to %s)", a.RunID)
		}
	}
	rows, payloads := ciRetrySkippedRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("ci_retry_skipped rows = %d, want exactly 1; audit categories: %v", len(rows), auditCategories(au))
	}
	if rows[0].RunID != parent.ID {
		t.Errorf("row chained to %s, want the parent %s", rows[0].RunID, parent.ID)
	}
	if got, _ := payloads[0]["reason"].(string); got != "decomposed_parent_consolidated_lineage" {
		t.Errorf("reason = %q, want %q", got, "decomposed_parent_consolidated_lineage")
	}
}

// TestHandle_CIFailureRetry_DecomposedParent_NonRequiredCheckWritesNoRow is the
// placement pin against the required-check filter: a non-required check failing
// on a fan-in PR stays SILENT, exactly as it does on any other PR. A guard moved
// above the filter would write a row here.
func TestHandle_CIFailureRetry_DecomposedParent_NonRequiredCheckWritesNoRow(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	parent.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{
		Contexts: []string{"lint"}, // the event names ci/build
		Sources:  []string{"branch_protection"},
	}
	seedSliceChildOf(t, runs, parent.Repo, parent.ID, run.RunnerKindGitHubActions)

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 2 {
		t.Errorf("runs.created = %d, want 2 (no child)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	if len(au.appended) != 0 || len(au.globalAppended) != 0 {
		t.Errorf("audit rows = %d chained + %d global, want 0 (non-required check stays silent): categories %v",
			len(au.appended), len(au.globalAppended), auditCategories(au))
	}
}

// TestHandle_CIFailureRetry_NotDecomposed_StillMintsChild is the positive
// control: the probe is not vacuously refusing everything. A slice row exists in
// the repo but is decomposed from a DIFFERENT parent, so this run is an
// ordinary one and the retry child is minted. Deleting the DecomposedFrom
// filter from the probe returns the parent itself and turns this red.
func TestHandle_CIFailureRetry_NotDecomposed_StillMintsChild(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	d.IssueNotifier = &stubIssueNotifier{}
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	seedSliceChildOf(t, runs, parent.Repo, uuid.New(), run.RunnerKindGitHubActions)

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 3 {
		t.Fatalf("runs.created = %d, want 3 (parent + unrelated slice + retry child)", len(runs.created))
	}
	child := runs.created[2]
	if child.ParentRunID == nil || *child.ParentRunID != parent.ID {
		t.Errorf("child.ParentRunID = %v, want %s", child.ParentRunID, parent.ID)
	}
	if gh.dispatchCalls != 1 {
		t.Errorf("DispatchWorkflow calls = %d, want 1", gh.dispatchCalls)
	}
	if rows, _ := ciRetrySkippedRows(t, au); len(rows) != 0 {
		t.Errorf("ci_retry_skipped rows = %d, want 0 for an ordinary PR", len(rows))
	}
}

// TestHandle_CIFailureRetry_ConstraintDedup replaces the pre-#2043
// read-then-write head_sha guard with the runs_retry_child_once_idx
// CONSTRAINT (E45.22 / #2043, C1). It is not a weakening: the old guard could
// not serialize two CONCURRENT deliveries at all, while the partial unique
// index dedups them in the database. The behaviour under test is the same —
// a second delivery for the same parent produces no second child, no
// dispatch, and no audit row — but the loser now arrives as the driver's
// unique_violation rather than as a pre-read.
//
// The stub returns run.ErrRetryChildDuplicate, the sentinel
// run.IsRetryChildDuplicate recognizes alongside a real 23505 on that index.
func TestHandle_CIFailureRetry_ConstraintDedup(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	runs.createErrQueue = []error{run.ErrRetryChildDuplicate}

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Errorf("runs.created = %d, want 1 (constraint dedup; no child)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	if len(au.appended) != 0 {
		t.Errorf("audit rows = %d, want 0 (race loser is benign, not an outcome)", len(au.appended))
	}
}

// TestHandle_CIFailureRetry_StaleRedeliveryOnRetriedHeadSHACreatesNoSecondChild
// pins the head_sha pre-read the runs_retry_child_once_idx constraint does NOT
// subsume (E45.22 / #2043 fix-up). The index keys on (parent_run_id,
// retry_attempt), so it only dedups deliveries that resolve the SAME parent.
// This drives the case where they do not:
//
//   - the parent has no recorded head_sha, so the first delivery for "abc123"
//     legitimately mints retry child C1;
//   - C1 then lands on the SAME PR and records "abc123" as its own
//     implement-stage head — that commit has now been retried;
//   - the original check_run failure for "abc123" is redelivered.
//
// findRunForCIRetry takes the newest non-terminal row on the PR, which is now
// C1, so the constraint would see parent_run_id = C1 and retry_attempt 2 — no
// collision — and without the pre-read a SECOND child is minted for a SHA that
// was already retried. max_retries is raised to 2 on purpose so the cap check
// cannot be what refuses the redelivery; the head_sha guard has to be.
//
// Counterfactual: delete step 3's runOnHeadSHAExists block in
// handleCIFailureRetry and this observes a second child and goes red.
func TestHandle_CIFailureRetry_StaleRedeliveryOnRetriedHeadSHACreatesNoSecondChild(t *testing.T) {
	const specMaxRetries2 = `version: "0.3"
roles:
  tech_lead:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Test workflow with a two-deep retry chain
    on_ci_failure:
      max_retries: 2
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
`
	d, _, runs, _ := newDispatcherWithStubs(t)
	arts := &stubArtifacts{}
	d.Artifacts = arts
	d.IssueNotifier = &stubIssueNotifier{}

	// The parent records NO head_sha, so nothing yet covers "abc123".
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", specMaxRetries2, 0)

	// First delivery: the legitimate retry.
	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle (first delivery): %v", err)
	}
	children := retryChildren(runs, 1)
	if len(children) != 1 {
		t.Fatalf("after first delivery: retry children = %d, want 1", len(children))
	}
	child := children[0]

	// C1 lands on the SAME PR and records the failing commit as its head —
	// seeded by construction, exactly as the runner would leave it. From here
	// the parent-finder resolves C1, not the parent.
	runs.mu.Lock()
	child.PullRequestURL = parent.PullRequestURL
	runs.mu.Unlock()
	recordHeadSHA(t, runs, arts, child.ID, "abc123")

	// The ORIGINAL failure is redelivered for the now-retried SHA.
	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle (redelivery): %v", err)
	}
	if got := retryChildren(runs, 1); len(got) != 1 {
		t.Fatalf("retry children = %d, want 1 — a redelivery for an already-retried head_sha must mint no second child", len(got))
	}
}

// recordHeadSHA seeds an implement stage on runID carrying a pull_request
// artifact with the given head SHA — the shape the runner leaves behind and
// the only thing the head_sha guard reads.
func recordHeadSHA(t *testing.T, runs *stubRuns, arts *stubArtifacts, runID uuid.UUID, sha string) {
	t.Helper()
	st := &run.Stage{
		ID:    uuid.New(),
		RunID: runID,
		Type:  run.StageTypeImplement,
		State: run.StageStateSucceeded,
	}
	runs.mu.Lock()
	runs.createdStages = append(runs.createdStages, st)
	runs.mu.Unlock()
	arts.add(st.ID, &artifact.Artifact{
		ID:      uuid.New(),
		StageID: st.ID,
		Kind:    artifact.KindPullRequest,
		Content: []byte(fmt.Sprintf(`{"head_sha":%q}`, sha)),
	})
}

// TestHandle_CIFailureRetry_UnrelatedCreateErrorStillFails pins the OTHER
// half of the constraint branch: only the retry-child duplicate is benign.
// Any other CreateRun error must still surface as a 5xx so the forge
// redelivers, rather than being swallowed as a won race.
func TestHandle_CIFailureRetry_UnrelatedCreateErrorStillFails(t *testing.T) {
	d, _, runs, _ := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	runs.createErrQueue = []error{errors.New("connection reset")}

	err := d.Handle(context.Background(), checkRunFailedEvent(t))
	if err == nil {
		t.Fatal("Handle returned nil; want the non-duplicate create error surfaced")
	}
	if !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("error = %v, want it to carry the underlying create failure", err)
	}
}

func TestHandle_CIFailureRetry_LocalRunner_MintsChildSkipsDispatch(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}

	// Seed a parent run with runner_kind=local instead of using
	// seedParentRunForRetry so the RunnerKind is explicit.
	prURL := "https://github.com/kuhlman-labs/fishhawk/pull/42"
	triggerRef := "issue:1247"
	installID := int64(42)
	parent := &run.Run{
		ID:             uuid.New(),
		Repo:           "kuhlman-labs/fishhawk",
		WorkflowID:     "feature_change",
		WorkflowSHA:    "feedf00d",
		TriggerSource:  run.TriggerGitHubIssue,
		TriggerRef:     &triggerRef,
		InstallationID: &installID,
		PullRequestURL: &prURL,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{
			Contexts: []string{"ci/build"},
			Sources:  []string{"branch_protection"},
		},
		WorkflowSpec:       []byte(ciRetrySpec),
		RetryAttempt:       0,
		MaxRetriesSnapshot: 1,
		RunnerKind:         run.RunnerKindLocal,
		State:              run.StateRunning,
		CreatedAt:          time.Now().Add(-time.Minute).UTC(),
		UpdatedAt:          time.Now().Add(-time.Minute).UTC(),
	}
	runs.mu.Lock()
	runs.created = append(runs.created, parent)
	runs.mu.Unlock()

	if err := d.Handle(context.Background(), checkRunFailedEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	// Child run minted (parent + child = 2).
	if len(runs.created) != 2 {
		t.Fatalf("runs.created = %d, want 2 (parent + child)", len(runs.created))
	}
	child := runs.created[1]

	// Child inherits runner_kind=local.
	if child.RunnerKind != run.RunnerKindLocal {
		t.Errorf("child.RunnerKind = %q, want local", child.RunnerKind)
	}

	// No workflow_dispatch fired for local-runner runs.
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0 (local runner)", gh.dispatchCalls)
	}

	// Child's first stage remains in pending (not transitioned to dispatched).
	var childStages []*run.Stage
	for _, st := range runs.createdStages {
		if st.RunID == child.ID {
			childStages = append(childStages, st)
		}
	}
	if len(childStages) == 0 {
		t.Fatal("no child stages created")
	}
	if childStages[0].State != run.StageStatePending {
		t.Errorf("child stage state = %q, want pending (no dispatch for local)", childStages[0].State)
	}

	// One ci_failure_retry_dispatched audit row with runner_kind=local and outcome=dispatched.
	var dispatched *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "ci_failure_retry_dispatched" {
			dispatched = &au.appended[i]
			break
		}
	}
	if dispatched == nil {
		t.Fatalf("expected ci_failure_retry_dispatched audit row; got %+v", au.appended)
	}
	payload := string(dispatched.Payload)
	if !strings.Contains(payload, `"runner_kind":"local"`) {
		t.Errorf("audit payload missing runner_kind:local: %s", payload)
	}
	if !strings.Contains(payload, `"outcome":"dispatched"`) {
		t.Errorf("audit payload missing outcome:dispatched: %s", payload)
	}
}

// --- installation / onboarding-scaffold dispatch (ADR-048 / E29.7) ---

// installationBody builds an `installation` event payload with the given
// action and repository full names, mirroring workflowRunBody/checkRunBody.
func installationBody(t *testing.T, action string, fullNames ...string) []byte {
	t.Helper()
	repos := make([]map[string]any, 0, len(fullNames))
	for _, fn := range fullNames {
		repos = append(repos, map[string]any{"full_name": fn})
	}
	body, _ := json.Marshal(map[string]any{
		"action":       action,
		"installation": map[string]any{"id": 42},
		"repositories": repos,
		"sender":       map[string]any{"login": "alice", "type": "User"},
	})
	return body
}

// installationReposBody builds an `installation_repositories` payload with
// repositories_added set to the given full names.
func installationReposBody(t *testing.T, action string, addedFullNames ...string) []byte {
	t.Helper()
	added := make([]map[string]any, 0, len(addedFullNames))
	for _, fn := range addedFullNames {
		added = append(added, map[string]any{"full_name": fn})
	}
	body, _ := json.Marshal(map[string]any{
		"action":               action,
		"installation":         map[string]any{"id": 42},
		"repositories_added":   added,
		"repositories_removed": []any{},
		"sender":               map[string]any{"login": "alice", "type": "User"},
	})
	return body
}

func TestMatchEvent_Installation_Created_Matches(t *testing.T) {
	ev := Event{
		Type: "installation", Action: "created", InstallationID: 42,
		RawBody: installationBody(t, "created", "acme/api", "acme/web"),
	}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want scaffold match", got)
	}
	if got.Action != MatchActionScaffold {
		t.Errorf("Action = %q, want scaffold", got.Action)
	}
	if strings.Join(got.Repositories, ",") != "acme/api,acme/web" {
		t.Errorf("Repositories = %v, want [acme/api acme/web]", got.Repositories)
	}
}

func TestMatchEvent_InstallationRepositories_Added_Matches(t *testing.T) {
	ev := Event{
		Type: "installation_repositories", Action: "added", InstallationID: 42,
		RawBody: installationReposBody(t, "added", "acme/new"),
	}
	got := MatchEvent(ev)
	if got.Skip {
		t.Fatalf("got = %+v, want scaffold match", got)
	}
	if got.Action != MatchActionScaffold {
		t.Errorf("Action = %q, want scaffold", got.Action)
	}
	if strings.Join(got.Repositories, ",") != "acme/new" {
		t.Errorf("Repositories = %v, want [acme/new]", got.Repositories)
	}
}

func TestMatchEvent_Installation_NonAddingActionsSkip(t *testing.T) {
	cases := []struct {
		evType string
		action string
		body   []byte
	}{
		{"installation", "deleted", installationBody(t, "deleted", "acme/api")},
		{"installation", "suspend", installationBody(t, "suspend", "acme/api")},
		{"installation_repositories", "removed", installationReposBody(t, "removed")},
	}
	for _, tc := range cases {
		t.Run(tc.evType+"."+tc.action, func(t *testing.T) {
			ev := Event{Type: tc.evType, Action: tc.action, InstallationID: 42, RawBody: tc.body}
			got := MatchEvent(ev)
			if !got.Skip {
				t.Errorf("got = %+v, want skip", got)
			}
		})
	}
}

func TestMatchEvent_Installation_NoRepositoriesSkips(t *testing.T) {
	ev := Event{
		Type: "installation", Action: "created", InstallationID: 42,
		RawBody: installationBody(t, "created"), // no repos
	}
	got := MatchEvent(ev)
	if !got.Skip || !strings.Contains(got.Reason, "no repositories") {
		t.Errorf("got = %+v, want skip with no-repositories reason", got)
	}
}

func TestMatchEvent_Installation_BotSenderSkips(t *testing.T) {
	ev := Event{
		Type: "installation", Action: "created", InstallationID: 42,
		Sender: "octobot[bot]", SenderType: "Bot",
		RawBody: installationBody(t, "created", "acme/api"),
	}
	got := MatchEvent(ev)
	if !got.Skip || !strings.Contains(got.Reason, "bot") {
		t.Errorf("got = %+v, want skip with bot reason", got)
	}
}

// stubScaffolder records the repos it was asked to scaffold and returns a
// configurable result/error, per-repo.
type stubScaffolder struct {
	calls   []forge.RepoRef
	result  *onboarding.Result
	err     error
	errRepo string // when set, only this repo's name errors
}

func (s *stubScaffolder) OpenScaffoldPR(_ context.Context, _ forge.CredentialScope,
	repo forge.RepoRef) (*onboarding.Result, error) {
	s.calls = append(s.calls, repo)
	if s.errRepo != "" && repo.Name == s.errRepo {
		return nil, errors.New("scaffold boom")
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.result != nil {
		return s.result, nil
	}
	return &onboarding.Result{PullRequestURL: "https://github.com/" + repo.String() + "/pull/1"}, nil
}

func newScaffoldDispatcher(sc Scaffolder) *Dispatcher {
	return &Dispatcher{
		Scaffolder: sc,
		Now:        func() time.Time { return time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC) },
	}
}

func TestHandleInstallation_ScaffoldsEachRepo(t *testing.T) {
	sc := &stubScaffolder{}
	d := newScaffoldDispatcher(sc)
	ev, err := ParseEvent("installation", "deliv-inst",
		installationBody(t, "created", "acme/api", "acme/web"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(sc.calls) != 2 {
		t.Fatalf("scaffold calls = %d, want 2 (%v)", len(sc.calls), sc.calls)
	}
	if sc.calls[0].String() != "acme/api" || sc.calls[1].String() != "acme/web" {
		t.Errorf("scaffolded repos = %v, want [acme/api acme/web]", sc.calls)
	}
}

func TestHandleInstallation_ScaffolderErrorIsBestEffort(t *testing.T) {
	// The first repo errors; the handler must still scaffold the second and
	// return nil (no webhook 5xx).
	sc := &stubScaffolder{errRepo: "api"}
	d := newScaffoldDispatcher(sc)
	buf := captureDispatcherLogs(d)
	ev, err := ParseEvent("installation", "deliv-inst",
		installationBody(t, "created", "acme/api", "acme/web"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle returned error, want nil (best-effort): %v", err)
	}
	if len(sc.calls) != 2 {
		t.Errorf("scaffold calls = %d, want 2 (error on one repo must not abort the loop)", len(sc.calls))
	}
	if !strings.Contains(buf.String(), "open scaffold PR failed") {
		t.Errorf("expected a scaffold-failure log line; got %s", buf.String())
	}
}

func TestHandleInstallation_SkipAndPRExistsDoNotError(t *testing.T) {
	cases := []struct {
		name   string
		result *onboarding.Result
	}{
		{"already onboarded", &onboarding.Result{Skipped: true, Reason: "already onboarded"}},
		{"PR already open", &onboarding.Result{PRAlreadyExisted: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := &stubScaffolder{result: tc.result}
			d := newScaffoldDispatcher(sc)
			ev, err := ParseEvent("installation", "deliv-inst",
				installationBody(t, "created", "acme/api"))
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Handle(context.Background(), ev); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(sc.calls) != 1 {
				t.Errorf("scaffold calls = %d, want 1", len(sc.calls))
			}
		})
	}
}

func TestHandleInstallation_NilScaffolderSafeSkip(t *testing.T) {
	d := newScaffoldDispatcher(nil) // no scaffolder wired
	buf := captureDispatcherLogs(d)
	ev, err := ParseEvent("installation", "deliv-inst",
		installationBody(t, "created", "acme/api"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if !strings.Contains(buf.String(), "no scaffolder wired") {
		t.Errorf("expected no-scaffolder-wired log; got %s", buf.String())
	}
}

// e2eTokens is a minimal githubapp.TokenProvider for the cross-boundary
// test — satisfied structurally, so no githubapp import is needed.
type e2eTokens struct{}

func (e2eTokens) Token(_ context.Context, _ int64) (string, error) { return "ghs_e2e", nil }

// TestHandleInstallation_CrossBoundary feeds a golden installation.created
// event through MatchEvent -> handleInstallation -> a REAL
// onboarding.Scaffolder wired to a REAL *githubclient.Client backed by an
// httptest GitHub. It asserts the chain terminates in POST /pulls whose head
// branch tree carried all four scaffold paths — crossing the webhook,
// onboarding, and githubclient layers that per-layer units each pass while
// the seam could break (cf. #618).
func TestHandleInstallation_CrossBoundary(t *testing.T) {
	var (
		createdPR   bool
		treeEntries []string
		baseTree    string
	)
	mux := http.NewServeMux()
	// Idempotency probe: not onboarded yet.
	mux.HandleFunc("GET /repos/{owner}/{repo}/contents/{path...}",
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
		})
	// Default branch.
	mux.HandleFunc("GET /repos/{owner}/{repo}",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"default_branch":"main"}`)
		})
	// Branch SHA probes: main resolves; fishhawk/onboarding is absent (404).
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/ref/heads/{branch...}",
		func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, onboarding.OnboardingBranch) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"message":"Not Found"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":{"sha":"basecommit"}}`)
		})
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/commits/{sha}",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"sha":"basecommit","tree":{"sha":"basetree"}}`)
		})
	mux.HandleFunc("POST /repos/{owner}/{repo}/git/trees",
		func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				BaseTree string `json:"base_tree"`
				Tree     []struct {
					Path string `json:"path"`
				} `json:"tree"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			baseTree = body.BaseTree
			for _, e := range body.Tree {
				treeEntries = append(treeEntries, e.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"sha":"newtree"}`)
		})
	mux.HandleFunc("POST /repos/{owner}/{repo}/git/commits",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"sha":"newcommit"}`)
		})
	mux.HandleFunc("POST /repos/{owner}/{repo}/git/refs",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"ref":"refs/heads/fishhawk/onboarding"}`)
		})
	mux.HandleFunc("POST /repos/{owner}/{repo}/pulls",
		func(w http.ResponseWriter, _ *http.Request) {
			createdPR = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"number":7,"html_url":"https://github.com/acme/api/pull/7","node_id":"n","state":"open"}`)
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  e2eTokens{},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
	}
	d := newScaffoldDispatcher(onboarding.NewScaffolder(client))
	ev, err := ParseEvent("installation", "deliv-e2e",
		installationBody(t, "created", "acme/api"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if !createdPR {
		t.Fatal("chain did not terminate in POST /pulls")
	}
	if baseTree != "basetree" {
		t.Errorf("create-tree base_tree = %q, want basetree (a tree sha, not a commit sha)", baseTree)
	}
	want := map[string]bool{
		".fishhawk/workflows.yaml":       false,
		"AGENTS.md":                      false,
		"CLAUDE.md":                      false,
		".github/workflows/fishhawk.yml": false,
	}
	for _, p := range treeEntries {
		if _, ok := want[p]; ok {
			want[p] = true
		}
	}
	for p, seen := range want {
		if !seen {
			t.Errorf("scaffold tree missing path %q (got %v)", p, treeEntries)
		}
	}
}

// --- MatchGitLabEvent (E45.6 / #1860) ---

// gitlabEvent builds a GitLab-sourced Event with the given object_kind,
// sender, and raw body. CredentialRef defaults to a non-empty project
// scope so the empty-CredentialRef skip only fires when a test zeroes it.
func gitlabEvent(kind, sender, body string) Event {
	return Event{
		Type:          kind,
		Sender:        sender,
		Forge:         ForgeGitLab,
		CredentialRef: "gitlab:1",
		RawBody:       []byte(body),
	}
}

// TestMatchGitLabEvent_RunActionCarriesAValidTriggerSource guards the storage
// contract every GitLab run-creating match must satisfy: handleGitLabCreateRun
// passes Match.TriggerSource straight into CreateRun, and
// runs_trigger_source_check rejects any value outside
// run.ValidTriggerSources() — including the empty string a Match that simply
// never set the field carries.
//
// Both GitLab run-creating matchers are covered. The issue path is also proven
// end to end against a real database by
// orchestrator.TestGitLabTrigger_PersistedRunReachesGitLabPipelineDispatch; the
// COMMENT path has no such Postgres coverage, which is exactly why the check is
// restated here as a cheap unit guard rather than left to the one E2E.
//
// The assertion is membership in the real enum, not equality with a literal: a
// matcher that set some plausible-but-unlisted string would satisfy a
// non-empty check while still failing the INSERT.
func TestMatchGitLabEvent_RunActionCarriesAValidTriggerSource(t *testing.T) {
	valid := make(map[run.TriggerSource]bool, len(run.ValidTriggerSources()))
	for _, ts := range run.ValidTriggerSources() {
		valid[ts] = true
	}

	cases := []struct {
		name string
		ev   Event
	}{
		{"issue_labeled", gitlabEvent("issue", "alice",
			`{"object_attributes":{"iid":7,"action":"open"},"labels":[{"title":"fishhawk"}]}`)},
		{"issue_comment_command", gitlabEvent("note", "alice",
			`{"object_attributes":{"noteable_type":"Issue","note":"/fishhawk run"},"issue":{"iid":7}}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := MatchGitLabEvent(tc.ev)
			if m.Action != MatchActionRun {
				t.Fatalf("Action = %q, want %q (fixture must reach the run-creating arm)",
					m.Action, MatchActionRun)
			}
			if !valid[m.TriggerSource] {
				t.Errorf("TriggerSource = %q, which is not in run.ValidTriggerSources() %v; "+
					"CreateRun would be rejected by runs_trigger_source_check",
					m.TriggerSource, run.ValidTriggerSources())
			}
		})
	}
}

func TestMatchGitLabEvent_EmptyCredentialRefSkips(t *testing.T) {
	ev := gitlabEvent("issue", "root", `{"object_attributes":{"iid":1,"action":"open"}}`)
	ev.CredentialRef = ""
	m := MatchGitLabEvent(ev)
	if !m.Skip || m.Reason != "no project id in payload" {
		t.Errorf("got %+v, want skip 'no project id in payload'", m)
	}
}

func TestMatchGitLabEvent_BotUsernameSkips(t *testing.T) {
	for _, u := range []string{"project_42_bot_abc", "group_7_bot_xyz"} {
		t.Run(u, func(t *testing.T) {
			ev := gitlabEvent("note", u, `{"object_attributes":{"note":"/fishhawk run","noteable_type":"Issue"},"issue":{"iid":3}}`)
			m := MatchGitLabEvent(ev)
			if !m.Skip || !strings.Contains(m.Reason, "bot") {
				t.Errorf("got %+v, want bot skip", m)
			}
		})
	}
}

func TestMatchGitLabEvent_IssueLabelAdded_UpdateDiff(t *testing.T) {
	body := `{"object_attributes":{"iid":23,"action":"update"},
		"changes":{"labels":{"previous":[],"current":[{"title":"fishhawk"}]}}}`
	m := MatchGitLabEvent(gitlabEvent("issue", "root", body))
	if m.Skip {
		t.Fatalf("expected a run match; got skip %q", m.Reason)
	}
	if m.Action != MatchActionRun {
		t.Errorf("Action = %q, want run", m.Action)
	}
	if m.TriggerRef != "issue:23" {
		t.Errorf("TriggerRef = %q, want issue:23", m.TriggerRef)
	}
	if m.IssueRef == nil || m.IssueRef.Number != 23 {
		t.Errorf("IssueRef = %+v, want number 23", m.IssueRef)
	}
}

func TestMatchGitLabEvent_IssueLabelPresentOnOpen(t *testing.T) {
	body := `{"object_attributes":{"iid":9,"action":"open"},"labels":[{"title":"Fishhawk"}]}`
	m := MatchGitLabEvent(gitlabEvent("issue", "root", body))
	if m.Skip || m.Action != MatchActionRun {
		t.Errorf("got %+v, want run match (case-insensitive label on open)", m)
	}
}

func TestMatchGitLabEvent_IssueLabelAlreadyPresent_UpdateSkips(t *testing.T) {
	// The fishhawk label was already present before the update (in both
	// previous and current): not a NEW label, so it must not re-fire.
	body := `{"object_attributes":{"iid":23,"action":"update"},
		"changes":{"labels":{"previous":[{"title":"fishhawk"}],"current":[{"title":"fishhawk"}]}}}`
	m := MatchGitLabEvent(gitlabEvent("issue", "root", body))
	if !m.Skip {
		t.Errorf("got %+v, want skip (label not newly present)", m)
	}
}

func TestMatchGitLabEvent_IssueNonTriggerActionSkips(t *testing.T) {
	body := `{"object_attributes":{"iid":23,"action":"close"},"labels":[{"title":"fishhawk"}]}`
	m := MatchGitLabEvent(gitlabEvent("issue", "root", body))
	if !m.Skip {
		t.Errorf("got %+v, want skip (close is not a trigger action)", m)
	}
}

func TestMatchGitLabEvent_NoteCommands(t *testing.T) {
	cases := []struct {
		name       string
		note       string
		wantAction MatchAction
		wantSource ApprovalSource
	}{
		{"run", "/fishhawk run", MatchActionRun, ""},
		{"approve", "/fishhawk approve ship it", MatchActionApprove, ApprovalSourceSlash},
		{"reject", "/fishhawk reject not yet", MatchActionReject, ApprovalSourceSlash},
		{"reply-pattern", "lgtm nice work", MatchActionApprove, ApprovalSourceReplyComment},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"object_attributes":{"note":%q,"noteable_type":"Issue"},"issue":{"iid":17}}`, tc.note)
			m := MatchGitLabEvent(gitlabEvent("note", "root", body))
			if m.Skip {
				t.Fatalf("expected a match; got skip %q", m.Reason)
			}
			if m.Action != tc.wantAction {
				t.Errorf("Action = %q, want %q", m.Action, tc.wantAction)
			}
			if m.ApprovalSource != tc.wantSource {
				t.Errorf("ApprovalSource = %q, want %q", m.ApprovalSource, tc.wantSource)
			}
			if m.IssueRef == nil || m.IssueRef.Number != 17 {
				t.Errorf("IssueRef = %+v, want number 17", m.IssueRef)
			}
		})
	}
}

func TestMatchGitLabEvent_NoteNonIssueNoteableSkips(t *testing.T) {
	body := `{"object_attributes":{"note":"/fishhawk run","noteable_type":"MergeRequest"},"issue":{"iid":17}}`
	m := MatchGitLabEvent(gitlabEvent("note", "root", body))
	if !m.Skip {
		t.Errorf("got %+v, want skip (non-Issue noteable)", m)
	}
}

func TestMatchGitLabEvent_NoteNonCommandSkips(t *testing.T) {
	body := `{"object_attributes":{"note":"just a thought","noteable_type":"Issue"},"issue":{"iid":17}}`
	m := MatchGitLabEvent(gitlabEvent("note", "root", body))
	if !m.Skip {
		t.Errorf("got %+v, want skip (no command)", m)
	}
}

func TestMatchGitLabEvent_MergeRequestSkipsForServerConsumer(t *testing.T) {
	m := MatchGitLabEvent(gitlabEvent("merge_request", "root", `{"object_attributes":{"iid":1,"action":"merge"}}`))
	if !m.Skip || m.Reason != "MR lifecycle consumed server-side" {
		t.Errorf("got %+v, want skip 'MR lifecycle consumed server-side'", m)
	}
}

// TestMatchGitLabEvent_PipelineClassifiedBuildSkipped supersedes the #1861
// "both kinds recognized-and-parked" pin: E45.22 / #2043 UNPARKS the pipeline
// kind as the CI-failure retry trigger while keeping the Job Hook skipped, so
// one failing job drives at most one retry (HIGH 3). Both arms are asserted
// on the SAME failing payload shape so the difference is the classification
// decision, not the payload.
func TestMatchGitLabEvent_PipelineClassifiedBuildSkipped(t *testing.T) {
	const pipelineBody = `{"object_attributes":{"id":9001,"ref":"fishhawk/run-abcdef12","sha":"deadbeef","status":"failed"}}`
	const buildBody = `{"ref":"fishhawk/run-abcdef12","sha":"deadbeef","build_status":"failed","pipeline_id":9001}`

	m := MatchGitLabEvent(gitlabEvent("pipeline", "root", pipelineBody))
	if m.Skip || m.Action != MatchActionCIFailureRetry {
		t.Fatalf("pipeline: got %+v, want MatchActionCIFailureRetry", m)
	}
	if m.PipelineRef == nil || m.PipelineRef.Ref != "fishhawk/run-abcdef12" ||
		m.PipelineRef.SHA != "deadbeef" || m.PipelineRef.PipelineID != 9001 {
		t.Errorf("pipeline ref = %+v, want the ref/sha/id correlation inputs", m.PipelineRef)
	}

	b := MatchGitLabEvent(gitlabEvent("build", "root", buildBody))
	if !b.Skip {
		t.Fatalf("build: got %+v, want a skip (the pipeline hook is the single trigger)", b)
	}
	if !strings.Contains(b.Reason, "single retry trigger") {
		t.Errorf("build skip reason = %q, want it to name the single-trigger rule", b.Reason)
	}
}

// TestMatchGitLabCIFailure_CarriesPipelineSource pins the SOURCE discriminator
// at the matcher seam (E45.30 / #2881). object_attributes.source is the
// documented, primary signal that distinguishes a merge-request pipeline from
// a first-stage default-ref pipeline, and the classification in
// gitlab_ciretry.go can only read it if the matcher carries it onto
// PipelineRef — so the carry gets its own assertion here, independent of the
// end-to-end reason tests.
//
// The absent-source row is the widening's compatibility control: a payload
// omitting the field must still MATCH on ref+sha exactly as it does today, and
// leave Source empty rather than inventing a value.
func TestMatchGitLabCIFailure_CarriesPipelineSource(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantSource string
	}{
		{
			"merge_request_event",
			`{"object_attributes":{"id":9001,"ref":"master","sha":"deadbeef","status":"failed","source":"merge_request_event"},"merge_request":{"iid":7}}`,
			"merge_request_event",
		},
		{
			"push",
			`{"object_attributes":{"id":9001,"ref":"fishhawk/run-abcdef12","sha":"deadbeef","status":"failed","source":"push"}}`,
			"push",
		},
		{
			"absent_source",
			`{"object_attributes":{"id":9001,"ref":"fishhawk/run-abcdef12","sha":"deadbeef","status":"failed"}}`,
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := MatchGitLabEvent(gitlabEvent("pipeline", "root", tc.body))
			if m.Skip || m.Action != MatchActionCIFailureRetry {
				t.Fatalf("match = %+v, want MatchActionCIFailureRetry", m)
			}
			if m.PipelineRef == nil {
				t.Fatal("PipelineRef = nil")
			}
			if got := m.PipelineRef.Source; got != tc.wantSource {
				t.Errorf("PipelineRef.Source = %q, want %q", got, tc.wantSource)
			}
			// The correlation inputs are unaffected by the widening.
			if m.PipelineRef.SHA != "deadbeef" || m.PipelineRef.PipelineID != 9001 {
				t.Errorf("PipelineRef = %+v, want the ref/sha/id correlation inputs intact", m.PipelineRef)
			}
		})
	}
}

func TestMatchGitLabEvent_UnknownKindSkips(t *testing.T) {
	m := MatchGitLabEvent(gitlabEvent("wiki_page", "root", `{}`))
	if !m.Skip || !strings.Contains(m.Reason, "unrecognized gitlab object_kind") {
		t.Errorf("got %+v, want unrecognized-kind skip", m)
	}
}

// --- Dispatcher.Handle routing by forge ---

func TestHandle_GitLabApprove_RoutesWithZeroInstallation(t *testing.T) {
	d, _, _, _ := newDispatcherWithStubs(t)
	stub := &stubApprovalHandler{}
	d.ApprovalHandler = stub

	body := `{"object_attributes":{"note":"/fishhawk approve","noteable_type":"Issue"},"issue":{"iid":42}}`
	ev := gitlabEvent("note", "alice", body)
	ev.DeliveryID = "gitlab:d1"
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(stub.calls) != 1 {
		t.Fatalf("expected 1 approval call; got %d", len(stub.calls))
	}
	got := stub.calls[0]
	if got.InstallationID != 0 {
		t.Errorf("InstallationID = %d, want 0 (GitLab carries no installation id)", got.InstallationID)
	}
	if got.Decision != MatchActionApprove || got.IssueNumber != 42 || got.SenderLogin != "alice" {
		t.Errorf("unexpected approval params: %+v", got)
	}
}

// TestHandle_GitLabRun_CreatesRunInsteadOfParking supersedes the E45.6 /
// #1860 park pin. Run creation from a GitLab trigger is UNPARKED (E45.22 /
// #2043): the same admitted issue trigger that used to log "parked" and
// return now reaches the GitLab create path and mints a gitlab_ci run. The
// old park log must be gone — a surviving park block would create no run and
// fail here.
func TestHandle_GitLabRun_CreatesRunInsteadOfParking(t *testing.T) {
	d, _, runs, _ := newDispatcherWithStubs(t)
	d.GitLabFiles = &stubFileFetcher{content: []byte(validSpec), sha: "g1t1absha"}
	logs := captureDispatcherLogs(d)
	body := `{"object_attributes":{"iid":5,"action":"open"},"labels":[{"title":"fishhawk"}]}`
	ev := gitlabEvent("issue", "alice", body)
	ev.DeliveryID = "gitlab:d2"
	ev.Repo = "group/project"
	// The create path is registry-gated (E45.22 / #2043 fix-up): register the
	// project this event names so the unparking is what the test observes.
	d.GitLabProjects = &stubGitLabProjects{allow: map[string]string{ev.CredentialRef: ev.Repo}}

	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Fatalf("CreateRun called %d times; want 1 (GitLab run creation is live)", len(runs.created))
	}
	if runs.created[0].RunnerKind != run.RunnerKindGitLabCI {
		t.Errorf("runner_kind = %q, want %q", runs.created[0].RunnerKind, run.RunnerKindGitLabCI)
	}
	if got := logs.String(); strings.Contains(got, "gitlab run trigger parked") {
		t.Errorf("park log still emitted; the #1861 boundary should be gone:\n%s", got)
	}
}

func TestHandle_GitHubEvent_StillRoutesThroughMatchEvent(t *testing.T) {
	// A GitHub event (Forge == "") that MatchEvent DISPATCHES must
	// reach CreateRun + workflow_dispatch — positive proof the default
	// matcher ran. This discriminates against the "route everything
	// through MatchGitLabEvent" regression: a GitHub event carries an
	// empty CredentialRef (only GitLab deliveries set it — see
	// webhook.go / gitlab.go), so MatchGitLabEvent would skip this same
	// event at its "no project id in payload" guard and create no run.
	// A dispatched run is therefore only reachable via MatchEvent, so
	// asserting runs.created == 1 fails if the routing regresses —
	// unlike a skip-only assertion, which both matchers satisfy with
	// runs.created == 0.
	d, gh, runs, _ := newDispatcherWithStubs(t)
	if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Fatalf("CreateRun called %d times; a labeled GitHub issue must dispatch via MatchEvent (MatchGitLabEvent would skip on empty CredentialRef)", len(runs.created))
	}
	if gh.dispatchCalls != 1 {
		t.Errorf("dispatchCalls = %d, want 1 (GitHub dispatch path)", gh.dispatchCalls)
	}
}

// --- per-account audit stamping (ADR-057 / #1828) ---

// stubAccountLookup is a canned InstallationAccountLookup.
type stubAccountLookup struct {
	acct string
	err  error
	got  []int64
}

func (s *stubAccountLookup) AccountIDForInstallation(_ context.Context, installationID int64) (string, error) {
	s.got = append(s.got, installationID)
	return s.acct, s.err
}

// TestEventAccountID_Branches pins every defensive degrade of the
// dispatcher's installation → account resolution: each falls back to nil
// (the untenanted NULL partition) rather than failing the audit write it
// feeds.
func TestEventAccountID_Branches(t *testing.T) {
	acct := uuid.New()
	cases := []struct {
		name     string
		accounts InstallationAccountLookup
		instID   int64
		want     *uuid.UUID
	}{
		{"nil seam (not wired)", nil, 42, nil},
		{"zero installation id (event not installation-scoped)", &stubAccountLookup{acct: acct.String()}, 0, nil},
		{"lookup error degrades to untenanted with a warn", &stubAccountLookup{err: errors.New("db down")}, 42, nil},
		{"unmapped installation (empty account)", &stubAccountLookup{acct: ""}, 42, nil},
		{"unparsable account value", &stubAccountLookup{acct: "not-a-uuid"}, 42, nil},
		{"mapped installation resolves its account", &stubAccountLookup{acct: acct.String()}, 42, &acct},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Dispatcher{Accounts: tc.accounts, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			got := d.eventAccountID(context.Background(), Event{InstallationID: tc.instID, DeliveryID: "d1"})
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("got %s, want nil", *got)
			case tc.want != nil && (got == nil || *got != *tc.want):
				t.Fatalf("got %v, want %s", got, *tc.want)
			}
		})
	}
}

// TestWriteReviewerMisconfiguredAudit_StampsInstallationAccount is the
// webhook-dispatcher caller-family assertion: the run-less
// run_rejected_misconfigured entry carries the account owning the event's
// App installation, resolved through the Accounts seam.
func TestWriteReviewerMisconfiguredAudit_StampsInstallationAccount(t *testing.T) {
	acct := uuid.New()
	lookup := &stubAccountLookup{acct: acct.String()}
	au := &stubAudit{}
	d := &Dispatcher{
		Audit:    au,
		Accounts: lookup,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ev := Event{Type: "issues", DeliveryID: "d1", Repo: "acme/widgets", InstallationID: 4242}
	st := spec.Stage{ID: "plan", Reviewers: &spec.ReviewersConfig{Agent: 1}}

	d.writeReviewerMisconfiguredAudit(context.Background(), ev, Match{WorkflowID: "feature_change"}, st, time.Now().UTC())

	if len(au.globalAppended) != 1 {
		t.Fatalf("global appends = %d, want 1", len(au.globalAppended))
	}
	got := au.globalAppended[0]
	if got.Category != "run_rejected_misconfigured" {
		t.Fatalf("category = %q, want run_rejected_misconfigured", got.Category)
	}
	if got.AccountID == nil || *got.AccountID != acct {
		t.Fatalf("AccountID = %v, want %s", got.AccountID, acct)
	}
	if len(lookup.got) != 1 || lookup.got[0] != 4242 {
		t.Fatalf("lookup called with %v, want [4242]", lookup.got)
	}
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*stubRuns) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// groomingV2Spec is a workflow-v2 document whose `feature_change` (the
// dispatcher's DefaultWorkflowID) PRODUCES a grooming_report. The key is
// deliberately the ordinary one: the determination is decided by the produced
// artifact, never by the workflow's name.
const groomingV2Spec = `version: "2"
workflows:
  feature_change:
    stages:
      - id: groom
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: grooming_report
            schema: grooming_report_v1
      - id: apply
        type: implement
        executor:
          agent: claude-code
`

// dbcHookHead is the 40-hex default-branch head the fake document-base hook
// returns in the stamp tests below.
const dbcHookHead = "0123456789abcdef0123456789abcdef01234567"

// recordingDocumentBaseHook returns a DocumentBaseCommit hook that records the
// repo it was asked about and returns value.
func recordingDocumentBaseHook(value *string, repos *[]string) func(context.Context, string) *string {
	return func(_ context.Context, repo string) *string {
		*repos = append(*repos, repo)
		return value
	}
}

// TestDispatcher_StampsDocumentBaseCommit pins the run-admission document base
// commit STAMP on the GitHub webhook root mint seam (E55.7 / #3746, approval
// condition 4): the run row the dispatcher mints carries EXACTLY the value the
// DocumentBaseCommit hook returned, for the event's repo. Asserted on the run
// the fake STORED (runs.created), not on the hook having been called.
//
// COUNTERFACTUAL: delete the `DocumentBaseCommit: documentBaseCommit` field in
// dispatcher.go's root CreateRun call and the value cell goes RED (stored nil).
func TestDispatcher_StampsDocumentBaseCommit(t *testing.T) {
	head := dbcHookHead
	d, _, runs, _ := newDispatcherWithStubs(t)
	var repos []string
	d.DocumentBaseCommit = recordingDocumentBaseHook(&head, &repos)
	ev := issueLabeledEvent(t)
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Fatalf("runs.created = %d, want 1", len(runs.created))
	}
	got := runs.created[0].DocumentBaseCommit
	if got == nil {
		t.Fatalf("stored document_base_commit = nil, want %q — the root mint must stamp the hook's value", head)
	}
	if *got != head {
		t.Errorf("stored document_base_commit = %q, want %q", *got, head)
	}
	if len(repos) != 1 || repos[0] != ev.Repo {
		t.Errorf("hook called for repos %v, want exactly [%q]", repos, ev.Repo)
	}
}

// TestDispatcher_DocumentBaseCommitNilWhenUnrecorded pins the two NIL arms on
// the GitHub root mint seam: no hook wired, and a hook that degraded to nil.
// Both must leave the stored row NULL (no commit recorded) and still mint the
// run — the capture is best-effort, never a refusal.
func TestDispatcher_DocumentBaseCommitNilWhenUnrecorded(t *testing.T) {
	cases := []struct {
		name string
		hook func(context.Context, string) *string
	}{
		{name: "no hook wired", hook: nil},
		{name: "hook degraded to nil", hook: func(context.Context, string) *string { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, _, runs, _ := newDispatcherWithStubs(t)
			d.DocumentBaseCommit = tc.hook
			if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(runs.created) != 1 {
				t.Fatalf("runs.created = %d, want 1 — a nil capture must not refuse the run", len(runs.created))
			}
			if got := runs.created[0].DocumentBaseCommit; got != nil {
				t.Errorf("stored document_base_commit = %q, want nil", *got)
			}
		})
	}
}

// TestDispatcher_PersistsGroomingDetermination pins the requires_charter STAMP
// on the GitHub webhook root mint seam (E54.13 / #2806): the run row the
// dispatcher mints carries a NON-NIL determination equal to the spec's
// grooming-ness. Both directions are asserted (grooming → true, ordinary →
// false) so a stamp hard-wired to either value fails; nil is a distinct
// failure ("no persisted determination"), never conflated with false.
//
// COMMITTED STATE: the assertion reads the run the fake STORED (runs.created),
// not a returned value — a stamp that fired and was dropped would hand back a
// byte-identical success.
//
// COUNTERFACTUAL: delete the `RequiresCharter: &requiresCharter` field in
// dispatcher.go's CreateRun call and both cells go RED on the nil check.
func TestDispatcher_PersistsGroomingDetermination(t *testing.T) {
	cases := []struct {
		name string
		spec string
		want bool
	}{
		{name: "grooming workflow stamps true", spec: groomingV2Spec, want: true},
		{name: "ordinary workflow stamps false", spec: validSpec, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, gh, runs, _ := newDispatcherWithStubs(t)
			gh.specContent = []byte(tc.spec)
			if err := d.Handle(context.Background(), issueLabeledEvent(t)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(runs.created) != 1 {
				t.Fatalf("runs.created = %d, want 1", len(runs.created))
			}
			got := runs.created[0].RequiresCharter
			if got == nil {
				t.Fatalf("stored requires_charter = nil, want %v — the dispatcher must stamp a determination, never leave NULL", tc.want)
			}
			if *got != tc.want {
				t.Errorf("stored requires_charter = %v, want %v", *got, tc.want)
			}
		})
	}
}

// Keep the original same-category control alongside S1 → F (#5160).
func seedSupersessionLedger(au *stubAudit, runID uuid.UUID) {
	seedRetryHeads(au, runID, "fixup_pushed")
}

// Neither abc123 nor def456 has a PR artifact. Only the audit sequence
// distinguishes the superseded cancellation from the eligible retry.
func seedRetryHeads(au *stubAudit, runID uuid.UUID, priorCategory string) {
	rid := runID
	entry := func(seq int64, category, sha string) *audit.Entry {
		return &audit.Entry{
			ID:       uuid.New(),
			Sequence: seq,
			RunID:    &rid,
			Category: category,
			Payload:  []byte(fmt.Sprintf(`{"head_sha":%q}`, sha)),
		}
	}
	au.mu.Lock()
	defer au.mu.Unlock()
	au.seeded = append(au.seeded,
		entry(10, "pull_request_opened", "abc000"),
		entry(20, priorCategory, "abc123"),
		entry(30, "fixup_pushed", "def456"),
	)
}

// TestHandle_CIFailureRetry_SupersededCancellation_RefusedBeforeRetryAccounting
// is the done-means test for the webhook half of #4706: a cancelled or stale
// required check at a head PROVEN older than the current recorded head (abc123
// vs def456) consumes no retry. It mints nothing, dispatches nothing, and leaves
// exactly one ci_retry_skipped row naming check_superseded_by_newer_head — and
// it does so AHEAD of the retry cap, so the capped rows write no
// ci_retry_exhausted. The reason is compared as a LITERAL.
//
// Counterfactual (CF3): disabling Step 2b's call-site condition lets the
// uncapped rows mint a child and the capped rows write ci_retry_exhausted.
// abc123 has no pull_request artifact, so the step-3 dedup cannot mask it.
func TestHandle_CIFailureRetry_SupersededCancellation_RefusedBeforeRetryAccounting(t *testing.T) {
	cases := []struct {
		name          string
		conclusion    string
		retryAttempt  int
		priorCategory string
	}{
		{"cancelled_uncapped", "cancelled", 0, "fixup_pushed"},
		{"cancelled_capped", "cancelled", 1, "fixup_pushed"},
		{"stale_uncapped", "stale", 0, "fixup_pushed"},
		{"stale_capped", "stale", 1, "fixup_pushed"},
		{"S1_then_F_cancelled_at_S1", "cancelled", 0, "acceptance_scenarios_pushed"},
		{"S1_then_F_cancelled_at_S1_capped", "cancelled", 1, "acceptance_scenarios_pushed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, gh, runs, au := newDispatcherWithStubs(t)
			d.Artifacts = &stubArtifacts{}
			notifier := &stubIssueNotifier{}
			d.IssueNotifier = notifier
			// ciRetrySpec caps at max_retries: 1, so retry_attempt 1 is capped.
			parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, c.retryAttempt)
			seedRetryHeads(au, parent.ID, c.priorCategory)

			if err := d.Handle(context.Background(), checkRunEventWith(t, c.conclusion, "abc123")); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(runs.created) != 1 {
				t.Errorf("runs.created = %d, want 1 (a superseded cancellation mints no retry child)", len(runs.created))
			}
			if gh.dispatchCalls != 0 {
				t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
			}
			if len(notifier.retryCalls) != 0 {
				t.Errorf("NotifyCIRetry calls = %d, want 0", len(notifier.retryCalls))
			}
			for _, a := range au.appended {
				if a.Category == "ci_retry_exhausted" {
					t.Errorf("a superseded cancellation reported ci_retry_exhausted; want the real reason ahead of the cap (chained to %s)", a.RunID)
				}
				if a.Category == "ci_failure_retry_dispatched" {
					t.Errorf("a ci_failure_retry_dispatched row was written for a superseded cancellation (chained to %s)", a.RunID)
				}
			}
			rows, payloads := ciRetrySkippedRows(t, au)
			if len(rows) != 1 {
				t.Fatalf("ci_retry_skipped rows = %d, want exactly 1; audit categories: %v", len(rows), auditCategories(au))
			}
			if rows[0].RunID != parent.ID {
				t.Errorf("row chained to %s, want the parent %s", rows[0].RunID, parent.ID)
			}
			if got, _ := payloads[0]["reason"].(string); got != "check_superseded_by_newer_head" {
				t.Errorf("reason = %q, want %q", got, "check_superseded_by_newer_head")
			}
			if got, _ := payloads[0]["conclusion"].(string); got != c.conclusion {
				t.Errorf("payload conclusion = %q, want %q", got, c.conclusion)
			}
			if got, _ := payloads[0]["head_sha"].(string); got != "abc123" {
				t.Errorf("payload head_sha = %q, want abc123", got)
			}
		})
	}
}

// TestHandle_CIFailureRetry_CurrentHeadCancellation_StillRetries is the
// positive control for Step 2b: a cancellation AT the current recorded head
// (def456) was superseded by nothing, so today's retry still runs.
func TestHandle_CIFailureRetry_CurrentHeadCancellation_StillRetries(t *testing.T) {
	for _, tc := range []struct{ name, priorCategory string }{
		{"same_category", "fixup_pushed"},
		{"S1_then_F_cancelled_at_F", "acceptance_scenarios_pushed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, gh, runs, au := newDispatcherWithStubs(t)
			d.Artifacts = &stubArtifacts{}
			d.IssueNotifier = &stubIssueNotifier{}
			parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
			seedRetryHeads(au, parent.ID, tc.priorCategory)

			if err := d.Handle(context.Background(), checkRunEventWith(t, "cancelled", "def456")); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(runs.created) != 2 {
				t.Fatalf("runs.created = %d, want 2 (parent + retry child for a current-head cancellation)", len(runs.created))
			}
			if child := runs.created[1]; child.ParentRunID == nil || *child.ParentRunID != parent.ID {
				t.Errorf("child.ParentRunID = %v, want %s", child.ParentRunID, parent.ID)
			}
			if gh.dispatchCalls != 1 {
				t.Errorf("DispatchWorkflow calls = %d, want 1", gh.dispatchCalls)
			}
			if rows, _ := ciRetrySkippedRows(t, au); len(rows) != 0 {
				t.Errorf("ci_retry_skipped rows = %d, want 0 at the current head", len(rows))
			}
		})
	}
}

// TestHandle_CIFailureRetry_FailureAtSupersededHead_StillRetries is a POSITIVE
// observation: a real failure verdict at an older head still retries, with a
// HEALTHY head lookup. It is an ADMITTED MASK, not a RED vehicle, for either
// conclusion restriction alone: removing only the outer gate leaves it GREEN
// (SupersededByHead's own conclusion check returns false for failure), and
// removing only the inner one leaves it GREEN (the outer gate returns first).
// Their isolated credits are TestHandle_CIFailureRetry_NonSupersessionFailure_
// HeadLookupError_StillRetries and stagecheck's failure_older_head row.
func TestHandle_CIFailureRetry_FailureAtSupersededHead_StillRetries(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	d.IssueNotifier = &stubIssueNotifier{}
	seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	seedSupersessionLedger(au, runs.created[0].ID)

	if err := d.Handle(context.Background(), checkRunEventWith(t, "failure", "abc123")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 2 {
		t.Fatalf("runs.created = %d, want 2 (a failure verdict retries at any head)", len(runs.created))
	}
	if gh.dispatchCalls != 1 {
		t.Errorf("DispatchWorkflow calls = %d, want 1", gh.dispatchCalls)
	}
	if rows, _ := ciRetrySkippedRows(t, au); len(rows) != 0 {
		t.Errorf("ci_retry_skipped rows = %d, want 0 for a failure verdict", len(rows))
	}
}

// TestHandle_CIFailureRetry_SupersededCheck_HeadLookupFailed_RefusesFailClosed
// pins the READ-ERROR half: a cancelled check whose current recorded head
// cannot be read refuses FAIL CLOSED with current_head_lookup_failed, mirroring
// #4813. The fault is scoped to acceptance_scenarios_pushed, the first
// category currentRunHeadSHA reads, so AppendChained stays healthy and the
// refusal row is observable.
//
// Counterfactual (manual): making the lookup-error branch return "" fails open
// — the head stays unknown, nothing is proven superseded, and a child is minted.
func TestHandle_CIFailureRetry_SupersededCheck_HeadLookupFailed_RefusesFailClosed(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	notifier := &stubIssueNotifier{}
	d.IssueNotifier = notifier
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	seedSupersessionLedger(au, parent.ID)
	au.listByCategoryErrCategory = "acceptance_scenarios_pushed"

	if err := d.Handle(context.Background(), checkRunEventWith(t, "cancelled", "abc123")); err != nil {
		t.Fatalf("Handle: %v (a head lookup failure must refuse quietly, not 5xx)", err)
	}
	if len(runs.created) != 1 {
		t.Errorf("runs.created = %d, want 1 (no child minted on a failed head lookup)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	if len(notifier.retryCalls) != 0 {
		t.Errorf("NotifyCIRetry calls = %d, want 0", len(notifier.retryCalls))
	}
	rows, payloads := ciRetrySkippedRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("ci_retry_skipped rows = %d, want exactly 1; audit categories: %v", len(rows), auditCategories(au))
	}
	if rows[0].RunID != parent.ID {
		t.Errorf("row chained to %s, want the parent %s", rows[0].RunID, parent.ID)
	}
	if got, _ := payloads[0]["reason"].(string); got != "current_head_lookup_failed" {
		t.Errorf("reason = %q, want %q", got, "current_head_lookup_failed")
	}
}

// TestHandle_CIFailureRetry_CancelledNoRecordedHead_StillRetries pins the
// CLEAN-MISS half: no head-report ledger entry and no pull_request artifact
// head, so the current head is unknown. An unknown head proves no
// supersession, so today's retry runs. The check head (abc123) is non-empty,
// which isolates SupersededByHead's currentHead arm at handler level. The
// lookup DID run (one read per head-report category): this is a clean miss,
// not an unreached lookup.
func TestHandle_CIFailureRetry_CancelledNoRecordedHead_StillRetries(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	d.IssueNotifier = &stubIssueNotifier{}
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)

	if err := d.Handle(context.Background(), checkRunEventWith(t, "cancelled", "abc123")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 2 {
		t.Fatalf("runs.created = %d, want 2 (a clean miss proves nothing and keeps the retry)", len(runs.created))
	}
	if child := runs.created[1]; child.ParentRunID == nil || *child.ParentRunID != parent.ID {
		t.Errorf("child.ParentRunID = %v, want %s", child.ParentRunID, parent.ID)
	}
	if gh.dispatchCalls != 1 {
		t.Errorf("DispatchWorkflow calls = %d, want 1", gh.dispatchCalls)
	}
	if rows, _ := ciRetrySkippedRows(t, au); len(rows) != 0 {
		t.Errorf("ci_retry_skipped rows = %d, want 0 on a clean miss", len(rows))
	}
	au.mu.Lock()
	calls := au.listCalls
	au.mu.Unlock()
	if calls != 4 {
		t.Errorf("ListForRunByCategory calls = %d, want 4 (one per head-report category: the lookup ran and missed cleanly)", calls)
	}
}

// TestHandle_CIFailureRetry_NonSupersessionFailure_HeadLookupError_StillRetries
// isolates Step 2b's OUTER conclusion gate. A failure verdict carries a
// category-scoped head-lookup fault (acceptance_scenarios_pushed), so the ONLY
// thing between this delivery and a current_head_lookup_failed refusal is the
// gate returning before the lookup. Healthy: one child, no refusal row, and the
// faulted ledger is never read (listCalls == 0).
//
// Counterfactual (CF7): replacing the gate with `if ref == nil {` lets the
// lookup run, hit the scoped fault and refuse — the child-count and
// no-refusal assertions fail and listCalls becomes 1.
func TestHandle_CIFailureRetry_NonSupersessionFailure_HeadLookupError_StillRetries(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	d.Artifacts = &stubArtifacts{}
	d.IssueNotifier = &stubIssueNotifier{}
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	au.listByCategoryErrCategory = "acceptance_scenarios_pushed"

	if err := d.Handle(context.Background(), checkRunEventWith(t, "failure", "abc123")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 2 {
		t.Errorf("runs.created = %d, want 2 (a failure verdict never reaches the head lookup, so its fault cannot refuse the retry)", len(runs.created))
	} else if child := runs.created[1]; child.ParentRunID == nil || *child.ParentRunID != parent.ID {
		t.Errorf("child.ParentRunID = %v, want %s", child.ParentRunID, parent.ID)
	}
	if gh.dispatchCalls != 1 {
		t.Errorf("DispatchWorkflow calls = %d, want 1", gh.dispatchCalls)
	}
	if rows, payloads := ciRetrySkippedRows(t, au); len(rows) != 0 {
		t.Errorf("ci_retry_skipped rows = %d (payloads %v), want 0 for a non-supersession failure", len(rows), payloads)
	}
	au.mu.Lock()
	calls := au.listCalls
	au.mu.Unlock()
	if calls != 0 {
		t.Errorf("ListForRunByCategory calls = %d, want 0 (the outer conclusion gate must return before the head lookup)", calls)
	}
}

// TestHandle_CIFailureRetry_SupersededCancellation_ArtifactHeadFallback_Refuses
// pins currentRunHeadSHA's CLEAN-MISS fallback: with no head-report ledger
// entry, the run's implement-stage pull_request artifact head (def456) is the
// current head, so a cancellation at abc123 is still PROVEN superseded and
// refused. The artifact records def456, not abc123, so the step-3 dedup cannot
// swallow the event.
//
// Counterfactual (manual): replacing the fallback `return d.runHeadSHA(ctx,
// runID)` with `return "", nil` leaves the head unknown, nothing is proven, and
// a child is minted.
func TestHandle_CIFailureRetry_SupersededCancellation_ArtifactHeadFallback_Refuses(t *testing.T) {
	d, gh, runs, au := newDispatcherWithStubs(t)
	arts := &stubArtifacts{}
	d.Artifacts = arts
	d.IssueNotifier = &stubIssueNotifier{}
	parent := seedParentRunForRetry(t, runs, "kuhlman-labs/fishhawk", ciRetrySpec, 0)
	recordHeadSHA(t, runs, arts, parent.ID, "def456")

	if err := d.Handle(context.Background(), checkRunEventWith(t, "cancelled", "abc123")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(runs.created) != 1 {
		t.Errorf("runs.created = %d, want 1 (the artifact head proves supersession on a ledger miss)", len(runs.created))
	}
	if gh.dispatchCalls != 0 {
		t.Errorf("DispatchWorkflow calls = %d, want 0", gh.dispatchCalls)
	}
	rows, payloads := ciRetrySkippedRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("ci_retry_skipped rows = %d, want exactly 1; audit categories: %v", len(rows), auditCategories(au))
	}
	if got, _ := payloads[0]["reason"].(string); got != "check_superseded_by_newer_head" {
		t.Errorf("reason = %q, want %q", got, "check_superseded_by_newer_head")
	}
}
