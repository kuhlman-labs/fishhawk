package issuecomment_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// TestPRReviewEventComment_IsCommentInvariant pins the load-bearing safety
// property (binding condition 2): the agent-review PR-review event constant is
// COMMENT and can NEVER be a branch-protection-blocking event. A regression to
// APPROVE / REQUEST_CHANGES would silently change gate semantics.
func TestPRReviewEventComment_IsCommentInvariant(t *testing.T) {
	if issuecomment.PRReviewEventComment != "COMMENT" {
		t.Fatalf("PRReviewEventComment = %q, want COMMENT", issuecomment.PRReviewEventComment)
	}
	if issuecomment.PRReviewEventComment == "APPROVE" || issuecomment.PRReviewEventComment == "REQUEST_CHANGES" {
		t.Fatalf("PRReviewEventComment must never be a branch-protection-blocking event; got %q",
			issuecomment.PRReviewEventComment)
	}
}

func implementReviewedEntry(t *testing.T, seq int64, p planreview.ImplementReviewedPayload) *audit.Entry {
	t.Helper()
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return &audit.Entry{Sequence: seq, Category: "implement_reviewed", Payload: body}
}

func TestRenderPRReviewBody(t *testing.T) {
	runRow := &run.Run{ID: uuid.New()}
	const externalURL = "https://app.example"

	t.Run("approve renders verdict + attribution", func(t *testing.T) {
		entry := implementReviewedEntry(t, 5, planreview.ImplementReviewedPayload{
			ReviewerModel: "claude-opus-4-8",
			Verdict:       planreview.VerdictApprove,
			FreeForm:      "Looks correct and well tested.",
		})
		got := issuecomment.RenderPRReviewBody(entry, runRow, externalURL)
		if !strings.Contains(got, "`approve`") {
			t.Errorf("missing verdict token; got:\n%s", got)
		}
		if strings.Contains(got, "Looks correct and well tested.") {
			t.Errorf("unexpected free_form; got:\n%s", got)
		}
		// Attribution line names the reviewer model + a run link.
		if !strings.Contains(got, "claude-opus-4-8") {
			t.Errorf("attribution missing reviewer model; got:\n%s", got)
		}
		if !strings.Contains(got, "/runs/"+runRow.ID.String()) {
			t.Errorf("attribution missing run link; got:\n%s", got)
		}
	})

	t.Run("reject with severity-bucketed concerns", func(t *testing.T) {
		entry := implementReviewedEntry(t, 6, planreview.ImplementReviewedPayload{
			ReviewerModel: "gpt-5.5",
			Verdict:       planreview.VerdictReject,
			Concerns: []planreview.Concern{
				{Severity: planreview.SeverityHigh, Category: "correctness", Note: "off-by-one in the loop"},
				{Severity: planreview.SeverityLow, Category: "style", Note: "rename foo"},
			},
		})
		got := issuecomment.RenderPRReviewBody(entry, runRow, externalURL)
		if !strings.Contains(got, "`reject`") {
			t.Errorf("missing reject verdict; got:\n%s", got)
		}
		// Severity-bucketed count suffix on the header.
		if !strings.Contains(got, "(1 high · 1 low)") {
			t.Errorf("missing severity-bucketed count suffix; got:\n%s", got)
		}
		for _, private := range []string{"correctness", "style", "off-by-one", "rename foo", "- **"} {
			if strings.Contains(got, private) {
				t.Errorf("review exposed %q:\n%s", private, got)
			}
		}
	})

	t.Run("unset base URL omits the attribution run link", func(t *testing.T) {
		// #1787: with the base URL unset the attribution drops the "view run"
		// link (and its middot) rather than posting a dead link; the reviewer
		// model still renders. Configured, the link is present (asserted above).
		entry := implementReviewedEntry(t, 7, planreview.ImplementReviewedPayload{
			ReviewerModel: "claude-opus-4-8",
			Verdict:       planreview.VerdictApprove,
			FreeForm:      "looks correct",
		})
		got := issuecomment.RenderPRReviewBody(entry, runRow, "")
		if strings.Contains(got, "localhost") || strings.Contains(got, "/runs/") || strings.Contains(got, "](/") {
			t.Errorf("unset PR review leaked a run link:\n%s", got)
		}
		if strings.Contains(got, "view run") {
			t.Errorf("unset PR review should omit the view-run link:\n%s", got)
		}
		if !strings.Contains(got, "_Advisory review by `claude-opus-4-8`._") {
			t.Errorf("unset PR review attribution should read clean with no dangling middot:\n%s", got)
		}
	})

	t.Run("undecodable payload renders empty", func(t *testing.T) {
		entry := &audit.Entry{Sequence: 1, Category: "implement_reviewed", Payload: json.RawMessage(`not json`)}
		if got := issuecomment.RenderPRReviewBody(entry, runRow, externalURL); got != "" {
			t.Errorf("undecodable payload should render empty; got:\n%s", got)
		}
	})

	t.Run("verdictless payload renders empty", func(t *testing.T) {
		entry := implementReviewedEntry(t, 2, planreview.ImplementReviewedPayload{ReviewerModel: "x"})
		if got := issuecomment.RenderPRReviewBody(entry, runRow, externalURL); got != "" {
			t.Errorf("verdictless payload should render empty; got:\n%s", got)
		}
	})

	t.Run("nil entry renders empty", func(t *testing.T) {
		if got := issuecomment.RenderPRReviewBody(nil, runRow, externalURL); got != "" {
			t.Errorf("nil entry should render empty; got:\n%s", got)
		}
	})
}

func TestRenderPRReviewBody_PriorConcernMetadata(t *testing.T) {
	p := planreview.ImplementReviewedPayload{ReviewerModel: "m-prior", Verdict: "approve"}
	const header = "### 🤖 PR Reviewer — agent implement review\n\n**Verdict:** `approve`\n\n"
	const footer = "_Advisory review by `m-prior`._"
	if got := issuecomment.RenderPRReviewBody(implementReviewedEntry(t, 1, p), nil, ""); got != header+footer {
		t.Errorf("unexpected first review %q", got)
	}
	p.ConcernResolutions = []planreview.ConcernResolution{
		{ID: "1A2B3C4D-2222-3333-4444-555555555555", Resolution: "confirmed", Note: "PRIVATE_CONFIRMED_NOTE"},
		{ID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", Resolution: "reopened", Note: "PRIVATE_REOPENED_NOTE"},
		{ID: "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee", Resolution: "superseded", Note: "PRIVATE_SUPERSEDED_NOTE"},
		{ID: "cccccccc-bbbb-cccc-dddd-eeeeeeeeeeee", Resolution: "PRIVATE_OUTCOME"},
		{ID: "dddddddd-bbbb-cccc-dddd-eeeeeeeeeeee", Resolution: ""},
		{ID: "PRIVATE1-invalid", Resolution: "confirmed"},
		{ID: "", Resolution: "reopened"},
	}
	entry := implementReviewedEntry(t, 2, p)
	before := string(entry.Payload)
	got := issuecomment.RenderPRReviewBody(entry, nil, "")
	want := header + "**Prior concerns**\n\n- `1a2b3c4d` → **confirmed**\n- `aaaaaaaa` → **reopened**\n- `bbbbbbbb` → **superseded**\n" +
		"- `cccccccc` → **unknown**\n- `dddddddd` → **unknown**\n- `concern` → **confirmed**\n- `concern` → **reopened**\n\n" + footer
	if got != want {
		t.Errorf("prior concerns:\n%s\nwant:\n%s", got, want)
	}
	if string(entry.Payload) != before {
		t.Error("mutated resolution payload")
	}
	entry.Payload = json.RawMessage(`{"reviewer_model":"m-prior","verdict":"approve","concern_resolutions":[{"resolution":"confirmed"}]}`)
	if got := issuecomment.RenderPRReviewBody(entry, nil, ""); got != header+"**Prior concerns**\n\n- `concern` → **confirmed**\n\n"+footer {
		t.Errorf("absent ID must yield fixed label: %s", got)
	}
}

func TestRenderPRReviewBody_ConcernEvidence(t *testing.T) {
	for _, evidence := range []string{"", " \n\t", "PRIVATE_evidence"} {
		entry := implementReviewedEntry(t, 7, planreview.ImplementReviewedPayload{
			Verdict:  planreview.VerdictReject,
			Concerns: []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "PRIVATE_category", Note: "PRIVATE_note", NewEvidence: evidence}},
		})
		got := issuecomment.RenderPRReviewBody(entry, nil, "")
		if got != "### 🤖 PR Reviewer — agent implement review\n\n**Verdict:** `reject` (1 high)\n\n_Advisory review by `agent reviewer`._" {
			t.Errorf("expected counts only for evidence %q:\n%s", evidence, got)
		}
	}
}

// TestRenderPRReviewBody_NamesReviewerRole pins the PR review heading's role
// attribution (E89.33 / #4669, AC1): a standard verdict's heading names "PR
// Reviewer", a persona verdict's names the persona's role, and the attribution
// line still names the reviewer model.
func TestRenderPRReviewBody_NamesReviewerRole(t *testing.T) {
	runRow := &run.Run{ID: uuid.New()}
	cases := []struct {
		name, persona, wantHeader string
	}{
		{"standard", "", "### 🤖 PR Reviewer — agent implement review\n"},
		{"security persona", "security", "### 🤖 Security Reviewer — agent implement review\n"},
		{"undeclared-here persona", "compliance", "### 🤖 Compliance Reviewer — agent implement review\n"},
		{"invalid persona name", "@ops [x](y)", "### 🤖 Persona Reviewer — agent implement review\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := issuecomment.RenderPRReviewBody(implementReviewedEntry(t, 5, planreview.ImplementReviewedPayload{
				ReviewerModel: "claude-opus-5-5",
				Verdict:       planreview.VerdictApprove,
				Persona:       tc.persona,
			}), runRow, "https://app.example")
			if !strings.HasPrefix(got, tc.wantHeader) {
				t.Errorf("heading: want prefix %q; got:\n%s", tc.wantHeader, got)
			}
			if !strings.Contains(got, "_Advisory review by `claude-opus-5-5`") {
				t.Errorf("attribution line must still name the model; got:\n%s", got)
			}
			if tc.persona != "" && strings.Contains(got, "@ops") {
				t.Errorf("an invalid persona name must never be echoed; got:\n%s", got)
			}
		})
	}
}
