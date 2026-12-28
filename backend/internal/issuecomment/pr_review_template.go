package issuecomment

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// PRReviewEventComment is the ONLY GitHub pull-request-review event Fishhawk
// ever posts from the agent-review surface (E42.2 / #1785). Agent reviewer
// verdicts are ADVISORY — the operator arbitrates the gate — so they post as
// COMMENT-type reviews, which do NOT participate in branch protection.
// APPROVE / REQUEST_CHANGES are the branch-protection-relevant blocking
// events; posting one from a bot would silently hard-block (or unblock) merge
// under branch protection, changing gate semantics. This constant is the
// load-bearing safety property: the COMMENT-type invariant is pinned by a
// dedicated test asserting it can never be "APPROVE" or "REQUEST_CHANGES".
const PRReviewEventComment = "COMMENT"

// RenderPRReviewBody projects a recorded implement verdict as an advisory
// COMMENT review. An undecodable or verdictless row produces no post.
func RenderPRReviewBody(entry *audit.Entry, runRow *run.Run, externalURL string) string {
	if entry == nil {
		return ""
	}
	review, ok := decodeAnchorVerdict("implement", entry.Payload)
	if !ok || !review.hasVerdict {
		return ""
	}
	v := review.summary
	var b strings.Builder
	fmt.Fprintf(&b, "### 🤖 %s — agent implement review\n\n", v.role)
	fmt.Fprintf(&b, "**Verdict:** `%s`%s\n", v.verdict, v.severityCountSuffix())

	if len(review.resolutions) > 0 {
		b.WriteString("\n**Prior concerns**\n\n")
		for _, r := range review.resolutions {
			id := shortConcernID(r.ID)
			if id == "" {
				id = "concern"
			}
			outcome := r.Resolution
			switch outcome {
			case "confirmed", "reopened", "superseded":
			default:
				outcome = "unknown"
			}
			fmt.Fprintf(&b, "- `%s` → **%s**\n", id, outcome)
		}
	}

	model := v.reviewerModel
	if model == "" {
		model = "agent reviewer"
	}
	fmt.Fprintf(&b, "\n_Advisory review by `%s`", model)
	// Omit the run link (and its middot) when the base URL is unset (#1787); the
	// attribution then reads "_Advisory review by `<model>`._" with no dead link.
	if runRow != nil {
		if link := viewRunLink("view run →", externalURL, runRow.ID); link != "" {
			fmt.Fprintf(&b, " · %s", link)
		}
	}
	b.WriteString("._\n")

	return strings.TrimRight(b.String(), "\n")
}

// shortConcernID returns only a canonical UUID prefix, never raw input.
func shortConcernID(id string) string {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return ""
	}
	return shortID(parsed)
}
