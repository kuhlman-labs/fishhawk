package antigravity

import (
	"context"
	"fmt"

	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
)

// Reviewer implements server.PlanReviewer by shelling out to the `agy` CLI.
// It mirrors backend/internal/codex.Reviewer: prompts ride over stdin as
// stream-json NDJSON (avoiding E2BIG), verdicts are decoded via
// planreview.DecodeVerdictRetrying, and token usage is attached from the CLI's
// cumulative result event.
type Reviewer struct {
	client *Client
}

// NewReviewer returns a Reviewer backed by a new Client constructed from cfg.
func NewReviewer(cfg Config) *Reviewer {
	return &Reviewer{client: NewClient(cfg)}
}

// ReviewerBinaryPath reports the resolved `agy` binary name or path for review
// audit provenance.
func (r *Reviewer) ReviewerBinaryPath() string {
	return r.client.cfg.Binary
}

// ReasoningEffort reports the reasoning-effort pin the Reviewer's client was
// constructed with (empty means no `--effort` flag on spawn).
func (r *Reviewer) ReasoningEffort() string {
	return r.client.cfg.ReasoningEffort
}

// SetMaxRetries overrides the retry budget on the underlying Client after
// construction, bypassing NewClient's zero->1 normalisation. A negative value
// is clamped to 0 (single attempt, retries disabled).
func (r *Reviewer) SetMaxRetries(n int) {
	if n < 0 {
		n = 0
	}
	r.client.cfg.MaxRetries = n
}

// Review invokes the `agy` CLI in the ungrounded (empty scratch dir) posture.
func (r *Reviewer) Review(ctx context.Context, promptText string) (*planreview.ReviewVerdict, string, error) {
	return r.ReviewGrounded(ctx, promptText, "")
}

// ReviewGrounded implements the server's groundedReviewer capability. When
// treeDir is non-empty, `agy` runs from the exported read-only tree under
// `--sandbox` and reviewsandbox.AntigravityDenyRules; when empty it runs in the
// ungrounded empty-scratch-dir posture.
func (r *Reviewer) ReviewGrounded(ctx context.Context, promptText, treeDir string) (*planreview.ReviewVerdict, string, error) {
	var inferFailed bool
	infer := func(ctx context.Context) (string, string, planreview.Usage, error) {
		responseText, modelName, usage, err := r.client.InferenceInTree(ctx, promptText, treeDir)
		if err != nil {
			inferFailed = true
			return "", "", planreview.Usage{}, fmt.Errorf("antigravity: inference failed: %w", err)
		}
		return responseText, modelName, usage, nil
	}

	verdict, modelName, usage, err := planreview.DecodeVerdictRetrying(ctx, r.client.cfg.MaxRetries, infer)
	if err != nil {
		if inferFailed {
			return nil, "", err
		}
		return nil, "", fmt.Errorf("antigravity: decode verdict JSON: %w", err)
	}

	if !verdict.Verdict.Valid() {
		return nil, "", fmt.Errorf("antigravity: unknown verdict %q", verdict.Verdict)
	}

	verdict.Usage = usage
	return &verdict, modelName, nil
}
