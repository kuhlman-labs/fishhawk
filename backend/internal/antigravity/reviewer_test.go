package antigravity

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/reviewsandbox"
)

func TestReviewer_MetadataAndSetMaxRetries(t *testing.T) {
	r := NewReviewer(Config{
		Binary:          "/opt/bin/agy",
		ReasoningEffort: "medium",
	})
	if got := r.ReviewerBinaryPath(); got != "/opt/bin/agy" {
		t.Errorf("ReviewerBinaryPath = %q, want /opt/bin/agy", got)
	}
	if got := r.ReasoningEffort(); got != "medium" {
		t.Errorf("ReasoningEffort = %q, want medium", got)
	}

	r.SetMaxRetries(0)
	if r.client.cfg.MaxRetries != 0 {
		t.Errorf("MaxRetries = %d, want 0", r.client.cfg.MaxRetries)
	}
	r.SetMaxRetries(-5)
	if r.client.cfg.MaxRetries != 0 {
		t.Errorf("MaxRetries(-5) = %d, want 0", r.client.cfg.MaxRetries)
	}

	r.client.Cmd = fakeShCmd(`printf '1.5.25\n'`)
	if got := r.ProbeVersion(context.Background()); got != "1.5.25" {
		t.Errorf("ProbeVersion = %q, want 1.5.25", got)
	}
}

func TestReviewer_ReviewAndReviewGrounded(t *testing.T) {
	t.Run("decodes valid verdict and attaches usage", func(t *testing.T) {
		r := NewReviewer(Config{Model: "gemini-2.5-pro"})
		r.SetMaxRetries(0)
		r.client.Cmd = fakeShCmd(`
cat >/dev/null
printf '{"event":"init","init":{"model":"gemini-3.1-pro"}}\n'
printf '{"event":"result","result":{"status":"SUCCESS","num_turns":1,"structured_output":{"verdict":"approve","summary":"clean diff"},"usage":{"input_tokens":80,"output_tokens":20,"thinking_tokens":5,"cache_read_tokens":40}}}\n'
`)
		verdict, model, err := r.Review(context.Background(), "review prompt")
		if err != nil {
			t.Fatalf("Review: %v", err)
		}
		if verdict.Verdict != planreview.VerdictApprove {
			t.Errorf("verdict = %+v, want approve", verdict)
		}
		if model != "gemini-3.1-pro" {
			t.Errorf("model = %q, want gemini-3.1-pro", model)
		}
		if !verdict.Usage.Known || verdict.Usage.InputTokens != 80 || verdict.Usage.CacheReadInputTokens != 40 || verdict.Usage.OutputTokens != 20 {
			t.Errorf("usage = %+v", verdict.Usage)
		}
	})

	t.Run("grounded review passes exported tree", func(t *testing.T) {
		home := t.TempDir()
		export := t.TempDir()
		hp := reviewsandbox.HostPaths{
			HomeDir:   home,
			CodexHome: home,
			TempDir:   t.TempDir(),
			Canonical: func(p string) (string, error) { return p, nil },
		}
		r := NewReviewer(Config{Model: "gemini-2.5-pro"})
		r.SetMaxRetries(0)
		r.client.HostPaths = &hp
		r.client.GOOS = "linux"
		r.client.Cmd = fakeShCmd(`
cat >/dev/null
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\",\"summary\":\"grounded ok\"}"}}'
`)
		verdict, _, err := r.ReviewGrounded(context.Background(), "review prompt", export)
		if err != nil {
			t.Fatalf("ReviewGrounded: %v", err)
		}
		if verdict.Verdict != "approve" {
			t.Errorf("verdict = %q, want approve", verdict.Verdict)
		}
	})

	t.Run("retries malformed verdict JSON once", func(t *testing.T) {
		calls := 0
		r := NewReviewer(Config{})
		r.SetMaxRetries(1)
		r.client.Cmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			calls++
			if calls == 1 {
				return fakeShCmd(`
cat >/dev/null
printf '{"event":"result","result":{"status":"SUCCESS","response":"not json at all"}}\n'
`)(ctx, name, args...)
			}
			return fakeShCmd(`
cat >/dev/null
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\",\"summary\":\"second try\"}"}}'
`)(ctx, name, args...)
		}
		verdict, _, err := r.Review(context.Background(), "prompt")
		if err != nil {
			t.Fatalf("Review retry: %v", err)
		}
		if verdict.Verdict != "approve" || calls != 2 {
			t.Errorf("verdict=%+v calls=%d, want approve on attempt 2", verdict, calls)
		}
	})

	t.Run("rejects unknown verdict", func(t *testing.T) {
		r := NewReviewer(Config{})
		r.SetMaxRetries(0)
		r.client.Cmd = fakeShCmd(`
cat >/dev/null
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"maybe\",\"summary\":\"unsure\"}"}}'
`)
		_, _, err := r.Review(context.Background(), "prompt")
		if err == nil || !strings.Contains(err.Error(), "unknown verdict") {
			t.Fatalf("err = %v, want unknown verdict", err)
		}
	})

	t.Run("wraps inference failure distinctly from decode failure", func(t *testing.T) {
		r := NewReviewer(Config{Binary: "/nonexistent/agy-reviewer-missing"})
		r.SetMaxRetries(0)
		_, _, err := r.Review(context.Background(), "prompt")
		if err == nil || !strings.Contains(err.Error(), "antigravity: inference failed:") {
			t.Fatalf("err = %v, want antigravity: inference failed", err)
		}
	})
}
