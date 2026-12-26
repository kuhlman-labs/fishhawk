package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
)

// seedReviewStartedAudit appends a *_review_started audit entry to the
// fake's per-run audit map — the #600 proxy that marks a dispatched-but-
// not-yet-terminal review as 'pending'.
func seedReviewStartedAudit(fb *fakeBackend, runID uuid.UUID, category string, configuredAgents int, authority string) {
	payload, _ := json.Marshal(map[string]any{
		"configured_agents": configuredAgents,
		"authority":         authority,
	})
	var decoded any
	_ = json.Unmarshal(payload, &decoded)
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		Category: category,
		Payload:  decoded,
	})
	fb.mu.Unlock()
}

// seedReviewSkippedAudit appends a *_review_skipped audit entry.
func seedReviewSkippedAudit(fb *fakeBackend, runID uuid.UUID, category, reason, authority string) {
	payload, _ := json.Marshal(map[string]any{
		"reason":            reason,
		"configured_agents": 1,
		"authority":         authority,
	})
	var decoded any
	_ = json.Unmarshal(payload, &decoded)
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		Category: category,
		Payload:  decoded,
	})
	fb.mu.Unlock()
}

// seedReviewFailedAudit appends a terminal *_review_failed audit entry
// (#664) — the producer's ReviewFailedPayload shape — so the consumer-side
// resolution can be pinned against the exact category + payload the server
// writes.
func seedReviewFailedAudit(fb *fakeBackend, runID uuid.UUID, category, reason, model, authority string) {
	payload, _ := json.Marshal(map[string]any{
		"reason":         reason,
		"reviewer_model": model,
		"authority":      authority,
	})
	var decoded any
	_ = json.Unmarshal(payload, &decoded)
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		Category: category,
		Payload:  decoded,
	})
	fb.mu.Unlock()
}

// --- reviewStatusFor precedence (#600) ---

func TestReviewStatusFor_None_NoEntries(t *testing.T) {
	_, srv := newFakeBackend(t)
	runID := uuid.New()
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "none" {
		t.Errorf("Status = %q, want none", st.Status)
	}
	// #2494: reviews[] has ONE shape — present and EMPTY, never nil/absent.
	if st.Reviews == nil {
		t.Error("Reviews is nil for none; it must be a present, empty slice")
	}
	if len(st.Reviews) != 0 {
		t.Errorf("Reviews should be empty for none; got %+v", st.Reviews)
	}
}

func TestReviewStatusFor_Pending_StartedOnly(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "advisory")
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending", st.Status)
	}
	// #2494: reviews[] has ONE shape — present and EMPTY, never nil/absent.
	if st.Reviews == nil {
		t.Error("Reviews is nil for pending; it must be a present, empty slice")
	}
	if len(st.Reviews) != 0 {
		t.Errorf("Reviews should be empty for pending; got %+v", st.Reviews)
	}
}

// TestReviewStatus_ReviewsAlwaysPresent pins the ONE-shape contract (#2494):
// a none/pending ReviewStatus marshals with `"reviews":[]` — present and
// empty, never absent and never null — while the terminal statuses still carry
// their rows. This is the assertion that fails if `omitempty` is left on the
// field or a construction path leaves the slice nil, so it covers both halves
// of the change.
func TestReviewStatus_ReviewsAlwaysPresent(t *testing.T) {
	t.Run("none and pending marshal to an empty array", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)

		noneRun := uuid.New()
		pendingRun := uuid.New()
		seedReviewStartedAudit(fb, pendingRun, "plan_review_started", 1, "advisory")

		for _, tc := range []struct {
			name       string
			runID      uuid.UUID
			wantStatus string
		}{
			{"none", noneRun, "none"},
			{"pending", pendingRun, "pending"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st, err := r.reviewStatusFor(context.Background(), tc.runID, "plan")
				if err != nil {
					t.Fatalf("reviewStatusFor: %v", err)
				}
				if st.Status != tc.wantStatus {
					t.Fatalf("Status = %q, want %q", st.Status, tc.wantStatus)
				}
				b, err := json.Marshal(st)
				if err != nil {
					t.Fatalf("marshal ReviewStatus: %v", err)
				}
				if !strings.Contains(string(b), `"reviews":[]`) {
					t.Errorf("marshalled %s ReviewStatus = %s, want it to carry \"reviews\":[]", tc.wantStatus, b)
				}
			})
		}
	})

	t.Run("complete still carries its rows", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		runID := uuid.New()
		seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "advisory")
		seedPlanReviewAudit(fb, runID, PlanReview{
			ReviewerKind: "agent",
			Authority:    "advisory",
			Verdict:      "approve",
		})
		r := newResolver(srv, nil)

		st, err := r.reviewStatusFor(context.Background(), runID, "plan")
		if err != nil {
			t.Fatalf("reviewStatusFor: %v", err)
		}
		if st.Status != "complete" || len(st.Reviews) != 1 {
			t.Fatalf("status/reviews = %q/%d, want complete/1", st.Status, len(st.Reviews))
		}
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal ReviewStatus: %v", err)
		}
		if strings.Contains(string(b), `"reviews":[]`) {
			t.Errorf("marshalled complete ReviewStatus dropped its rows: %s", b)
		}
	})
}

func TestReviewStatusFor_Complete_ReviewedWinsOverStarted(t *testing.T) {
	// Both a started and a terminal reviewed entry exist (the normal
	// happy path). Precedence: reviewed → complete, with verdicts.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")
	seedPlanReviewAudit(fb, runID, PlanReview{
		ReviewerKind: "agent",
		Authority:    "gating",
		Verdict:      "approve",
	})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete", st.Status)
	}
	if len(st.Reviews) != 1 || st.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews = %+v, want one approve verdict", st.Reviews)
	}
}

func TestReviewStatusFor_Skipped_WinsOverStarted(t *testing.T) {
	// A skipped entry takes precedence over a started one (a degraded
	// gate is terminal — no verdict will ever land).
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "gating")
	seedReviewSkippedAudit(fb, runID, "implement_review_skipped", "reviewer_not_configured", "gating")
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "skipped" {
		t.Errorf("Status = %q, want skipped", st.Status)
	}
	if len(st.Reviews) != 1 || st.Reviews[0].Verdict != "skipped" {
		t.Errorf("Reviews = %+v, want one skipped verdict", st.Reviews)
	}
	if st.Reviews[0].Reason != "reviewer_not_configured" {
		t.Errorf("Reason = %q, want reviewer_not_configured", st.Reviews[0].Reason)
	}
}

// TestReviewStatusFor_Failed_WinsOverStarted is the #664 consumer-contract
// test: a terminal plan_review_failed entry resolves the status to a definite
// 'failed' (not the old ambiguous 'pending'), carrying the synthesized
// failure reason. It is pinned against the same category string +
// ReviewFailedPayload shape the server producer test writes, so a rename or
// field drift on either side trips a test.
func TestReviewStatusFor_Failed_WinsOverStarted(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "advisory")
	seedReviewFailedAudit(fb, runID, "plan_review_failed",
		"review timed out: context deadline exceeded", "claude-sonnet-4-6", "advisory")
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "failed" {
		t.Errorf("Status = %q, want failed", st.Status)
	}
	if len(st.Reviews) != 1 || st.Reviews[0].Verdict != "failed" {
		t.Fatalf("Reviews = %+v, want one failed verdict", st.Reviews)
	}
	if st.Reviews[0].Reason != "review timed out: context deadline exceeded" {
		t.Errorf("Reason = %q, want the synthesized failure reason", st.Reviews[0].Reason)
	}
}

// TestReviewStatusFor_Fallback_FailedOnly_NoStartedEntry is the #1472
// end-to-end surfacing test for the plan-decomposition parse failure. The
// server's runPlanReviews emits a plan_review_failed entry at the plan.Parse
// guard — BEFORE any plan_review_started entry (started is emitted later, only
// when a reviewer actually dispatches). So a single plan_review_failed entry
// with NO started entry must resolve to 'failed' via reviewStatusFallback
// (review.go:421-428, the any-failed->failed path), NOT the count-gated default
// at review.go:411 (which is unreachable here because configured<=0 routes to
// the fallback first; were the gate reached with configured>=2 it would strand
// on 'pending'). This pins that the operator-visible status cannot regress to
// 'none' or 'pending' for the silently-hung-review case the PR fixes.
func TestReviewStatusFor_Fallback_FailedOnly_NoStartedEntry(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Only a plan_review_failed entry — no plan_review_started (the parse
	// failure fires before the started proxy is emitted), so configured<=0 and
	// the fallback predicate owns the resolution.
	seedReviewFailedAudit(fb, runID, "plan_review_failed",
		"decomposition.sub_plans: file backend/internal/server/server.go is scoped by multiple slices (\"slice 1\", \"slice 2\"); keep all edits to one file in a single slice or re-slice along file boundaries",
		"", "gating")
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "failed" {
		t.Errorf("Status = %q, want failed (any-failed->failed via reviewStatusFallback, not none/pending)", st.Status)
	}
	if len(st.Reviews) != 1 || st.Reviews[0].Verdict != "failed" {
		t.Fatalf("Reviews = %+v, want one failed verdict", st.Reviews)
	}
	if !strings.Contains(st.Reviews[0].Reason, "scoped by multiple slices") ||
		!strings.Contains(st.Reviews[0].Reason, "re-slice along file boundaries") {
		t.Errorf("Reason = %q, want the validator's re-slice message surfaced to the operator", st.Reviews[0].Reason)
	}
}

// TestReviewStatusFor_Complete_WinsOverFailed pins the precedence ordering
// complete > failed: when a real verdict AND a failed entry both exist (e.g.
// a multi-agent stage where one reviewer succeeded and another timed out),
// 'complete' wins so a landed verdict is never masked by a sibling failure.
func TestReviewStatusFor_Complete_WinsOverFailed(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewFailedAudit(fb, runID, "plan_review_failed", "timed out", "claude-sonnet-4-6", "advisory")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete (a landed verdict outranks a sibling failure)", st.Status)
	}
}

// TestAwaitReview_ReturnsImmediately_Failed confirms the await tool resolves
// a terminal failed entry on the fast path (no polling) to status 'failed'
// with the failure reason surfaced.
func TestAwaitReview_ReturnsImmediately_Failed(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewFailedAudit(fb, runID, "implement_review_failed",
		"review timed out: context deadline exceeded", "claude-sonnet-4-6", "gating")
	r := newResolver(srv, nil)

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: runID.String(), Stage: "implement"})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "failed" {
		t.Errorf("Status = %q, want failed", out.Status)
	}
	if len(out.Reviews) != 1 || out.Reviews[0].Reason != "review timed out: context deadline exceeded" {
		t.Errorf("Reviews = %+v, want one failed verdict with the timeout reason", out.Reviews)
	}
}

func TestReviewStatusFor_RejectsBadStage(t *testing.T) {
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	_, err := r.reviewStatusFor(context.Background(), uuid.New(), "review")
	if err == nil {
		t.Fatal("expected error on unknown stage")
	}
	if !strings.Contains(err.Error(), "plan, implement") {
		t.Errorf("error wording: %v", err)
	}
}

// --- get_run_status / get_plan review_status field population (#600) ---

func TestGetRunStatus_ReviewStatusFields_Populated(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), Repo: "x/y", State: "running"}
	// Plan review complete; implement review pending.
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")

	r := newResolver(srv, nil)
	_, out, err := r.getRunStatus(context.Background(), nil, GetRunStatusInput{RunID: runID.String()})
	if err != nil {
		t.Fatalf("getRunStatus: %v", err)
	}
	if out.PlanReviewStatus == nil || out.PlanReviewStatus.Status != "complete" {
		t.Errorf("PlanReviewStatus = %+v, want complete", out.PlanReviewStatus)
	}
	if out.ImplementReviewStatus == nil || out.ImplementReviewStatus.Status != "pending" {
		t.Errorf("ImplementReviewStatus = %+v, want pending", out.ImplementReviewStatus)
	}
	// #879 poll-cadence seam: the hint set ONCE in reviewStatusFor must reach
	// the getRunStatus output through the shared ReviewStatus — present on the
	// pending status, omitted (zero) on the terminal one. This asserts the
	// cross-tool seam, not a second computation in getRunStatus.
	if out.ImplementReviewStatus.PollIntervalSeconds != suggestedReviewPollIntervalSeconds {
		t.Errorf("pending ImplementReviewStatus.PollIntervalSeconds = %d, want %d", out.ImplementReviewStatus.PollIntervalSeconds, suggestedReviewPollIntervalSeconds)
	}
	if out.PlanReviewStatus.PollIntervalSeconds != 0 {
		t.Errorf("complete PlanReviewStatus.PollIntervalSeconds = %d, want 0 (omitted on terminal)", out.PlanReviewStatus.PollIntervalSeconds)
	}
	// Existing ImplementReviews[] driver field must remain unpopulated
	// here (no implement_reviewed entries) — no regression.
	if out.ImplementReviews != nil {
		t.Errorf("ImplementReviews should be nil with no implement_reviewed entries; got %+v", out.ImplementReviews)
	}
}

func TestGetRunStatus_ReviewStatus_NoneWhenNoEntries(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String()}

	r := newResolver(srv, nil)
	_, out, err := r.getRunStatus(context.Background(), nil, GetRunStatusInput{RunID: runID.String()})
	if err != nil {
		t.Fatalf("getRunStatus: %v", err)
	}
	if out.PlanReviewStatus == nil || out.PlanReviewStatus.Status != "none" {
		t.Errorf("PlanReviewStatus = %+v, want none", out.PlanReviewStatus)
	}
	if out.ImplementReviewStatus == nil || out.ImplementReviewStatus.Status != "none" {
		t.Errorf("ImplementReviewStatus = %+v, want none", out.ImplementReviewStatus)
	}
}

func TestGetPlan_PlanReviewStatus_Populated(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	planStageID := uuid.New()
	fb.stagesByRun[runID] = []Stage{
		{ID: planStageID.String(), RunID: runID.String(), Type: "plan", State: "succeeded"},
	}
	seedPlanArtifact(fb, planStageID, samplePlanContent(), time.Hour)
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "advisory")

	r := newResolver(srv, nil)
	_, out, err := r.getPlan(context.Background(), nil, GetPlanInput{RunID: runID.String()})
	if err != nil {
		t.Fatalf("getPlan: %v", err)
	}
	if out.PlanReviewStatus == nil || out.PlanReviewStatus.Status != "pending" {
		t.Errorf("PlanReviewStatus = %+v, want pending", out.PlanReviewStatus)
	}
}

// --- fishhawk_await_review (#600) ---

func TestAwaitReview_RejectsBadInput(t *testing.T) {
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	if _, _, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: "nope", Stage: "plan"}); err == nil {
		t.Error("expected error on bad run_id")
	}
	if _, _, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: uuid.NewString(), Stage: "review"}); err == nil {
		t.Error("expected error on bad stage")
	}
}

func TestAwaitReview_ReturnsImmediately_Complete(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "gating", Verdict: "approve"})
	r := newResolver(srv, nil)
	// A real poll interval would never fire because the fast path returns
	// first; assert that by leaving it at the production default.

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: runID.String(), Stage: "plan"})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Errorf("Status = %q, want complete", out.Status)
	}
	if len(out.Reviews) != 1 {
		t.Errorf("Reviews = %+v, want 1", out.Reviews)
	}
}

func TestAwaitReview_ReturnsImmediately_SkippedAndNone(t *testing.T) {
	fb, srv := newFakeBackend(t)
	skippedRun := uuid.New()
	noneRun := uuid.New()
	seedReviewSkippedAudit(fb, skippedRun, "plan_review_skipped", "reviewer_not_configured", "gating")
	r := newResolver(srv, nil)

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: skippedRun.String(), Stage: "plan"})
	if err != nil {
		t.Fatalf("awaitReview skipped: %v", err)
	}
	if out.Status != "skipped" {
		t.Errorf("Status = %q, want skipped", out.Status)
	}

	_, out, err = r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: noneRun.String(), Stage: "plan"})
	if err != nil {
		t.Fatalf("awaitReview none: %v", err)
	}
	if out.Status != "none" {
		t.Errorf("Status = %q, want none", out.Status)
	}
}

func TestAwaitReview_PollsThenResolves(t *testing.T) {
	// Start pending (only a started entry); flip to complete on the first
	// per-run audit poll. The injected sub-millisecond interval keeps the
	// loop fast and sleep-free.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")

	flipped := false
	fb.reviewFlip = func(category string) {
		// The started-category query is the last one reviewStatusFor makes
		// on a pending resolution; appending the reviewed entry here flips
		// the NEXT reviewStatusFor to complete. Mutates under fb.mu (the
		// handler holds it), so no re-lock.
		if category == "implement_review_started" && !flipped {
			flipped = true
			payload, _ := json.Marshal(PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			var decoded any
			_ = json.Unmarshal(payload, &decoded)
			fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
				ID:       uuid.New().String(),
				Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
				RunID:    runID.String(),
				Category: "implement_reviewed",
				Payload:  decoded,
			})
		}
	}

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Errorf("Status = %q, want complete after poll-resolve", out.Status)
	}
	if len(out.Reviews) != 1 || out.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews = %+v, want one approve verdict", out.Reviews)
	}
}

func TestAwaitReview_PendingOnTimeout(t *testing.T) {
	// Review stays pending forever; the await loop must return 'pending'
	// with the actionable message rather than hanging.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// Drive the deadline deterministically instead of racing a tiny
	// wall-clock parent deadline (#729). A 5ms context.WithTimeout could
	// elapse before the handler's goroutine was scheduled under CI -race, so
	// the fast-path reviewStatusFor (review.go:355) returned context.Canceled
	// and the loop was never entered. Use a cancellable context and cancel it
	// from the audit hook only AFTER the fast path has resolved to 'pending'
	// and the poll loop has begun. reviewStatusFor queries the started
	// category exactly once per pass, as its final lookup (review.go:248): the
	// fast path is pass #1 (count == 1), the first poll iteration is pass #2
	// (count == 2). Cancelling on the 2nd started query guarantees the fast
	// path completes (returns 'pending', review.go:359-361) and the loop is
	// entered (review.go:373) before the cancellation is observed — the next
	// reviewStatusFor(pollCtx) / pollCtx.Done() then yields the pending-timeout
	// output deterministically.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == "plan_review_started" && startedQueries.Add(1) == 2 {
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "plan",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Fatalf("Status = %q, want pending on timeout", out.Status)
	}
	if !strings.Contains(out.Message, "FISHHAWK_PLAN_REVIEW_TIMEOUT") && !strings.Contains(out.Message, "FISHHAWKD_PLAN_REVIEW_TIMEOUT") {
		t.Errorf("pending-timeout message should name the timeout env var: %q", out.Message)
	}
	if !strings.Contains(out.Message, "failed") {
		t.Errorf("pending-timeout message should explain the failed/timed-out case: %q", out.Message)
	}
}

func TestAwaitReview_BoundedPolls_DoesNotHammerBackend(t *testing.T) {
	// A bounded poll loop must terminate within a small number of audit
	// requests, not spin unbounded. Drive a deterministic number of poll
	// iterations via the started-query counter rather than a wall-clock
	// context window that races the fast path (#729), then assert the
	// per-run audit endpoint was polled a bounded, small number of times.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// Started-category queries count reviewStatusFor passes: pass #1 is the
	// fast path, each subsequent pass is one poll iteration (review.go:248).
	// Cancel after a small number so the loop exits promptly with 'pending'.
	const cancelAfterStartedQueries = 3
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == "plan_review_started" && startedQueries.Add(1) == cancelAfterStartedQueries {
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "plan",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Errorf("Status = %q, want pending", out.Status)
	}
	// reviewStatusFor issues exactly one started-category query per pass,
	// and the loop must exit on the first pass that observes cancellation —
	// so the observed count equals the cancel threshold EXACTLY. This pins a
	// real property of the loop (one query per poll iteration, prompt exit
	// on cancel); a regression that issued multiple queries per iteration,
	// or kept polling after cancellation, would push the count past the
	// threshold (or hang) and fail here — unlike a `got < N` upper bound,
	// which the deterministic cancel makes vacuously true by construction.
	if got := startedQueries.Load(); got != cancelAfterStartedQueries {
		t.Errorf("started-category audit queries = %d, want exactly %d (one query per pass, prompt exit on cancel)", got, cancelAfterStartedQueries)
	}
}

func TestAwaitReview_TimeoutClamped(t *testing.T) {
	// The default was recalibrated 120→360 (#878/#879) to exceed the measured
	// 3.5–4.5min review latency and the 300s reviewer budget. Pin the literal
	// so a stray re-bump trips here, not just via the const.
	if awaitReviewTimeoutDefault != 360 {
		t.Fatalf("awaitReviewTimeoutDefault = %d, want 360", awaitReviewTimeoutDefault)
	}
	if got := clampAwaitTimeout(0); got != 360 {
		t.Errorf("clampAwaitTimeout(0) = %d, want 360", got)
	}
	if got := clampAwaitTimeout(99999); got != awaitReviewTimeoutMax {
		t.Errorf("clampAwaitTimeout(99999) = %d, want %d", got, awaitReviewTimeoutMax)
	}
	if got := clampAwaitTimeout(45); got != 45 {
		t.Errorf("clampAwaitTimeout(45) = %d, want 45", got)
	}
}

// TestClampAwaitTimeoutHeartbeat pins the token-OR-long_wait cap (#1963, #2490)
// across all five enumerated regimes (m1–m5). The raised 7200s cap applies when
// EITHER a progressToken heartbeat is present OR long_wait is set; neither keeps
// the byte-identical 360 default / 600 cap that fishhawk_merge_run's
// clampAwaitTimeout call sites depend on. The non-positive -> 360 default is
// unchanged in every regime.
func TestClampAwaitTimeoutHeartbeat(t *testing.T) {
	if awaitHeartbeatTimeoutMax != 7200 {
		t.Fatalf("awaitHeartbeatTimeoutMax = %d, want 7200", awaitHeartbeatTimeoutMax)
	}
	cases := []struct {
		name      string
		n         int
		heartbeat bool
		longWait  bool
		want      int
	}{
		// (m1) neither opt-in: byte-identical to clampAwaitTimeout (600 cap).
		{"m1 no-hb no-lw over-cap clamps to 600", 9999, false, false, 600},
		{"neither passthrough", 45, false, false, 45},
		// (m2) long_wait alone raises the cap to 7200 (the #2490 reachable knob).
		{"m2 lw-only over-cap clamps to 7200", 9999, false, true, 7200},
		{"m2 lw-only passthrough above old cap", 601, false, true, 601},
		// (m3) progressToken alone raises the cap to 7200.
		{"m3 hb-only over-cap clamps to 7200", 9999, true, false, 7200},
		// (m4) both set: no double-widening — still 7200, no interaction bug.
		{"m4 both over-cap clamps to 7200", 9999, true, true, 7200},
		{"m4 both at new cap", 7200, true, true, 7200},
		// (m5) non-positive -> 360 default in EACH of the four regimes.
		{"m5 default neither", 0, false, false, 360},
		{"m5 default lw-only", 0, false, true, 360},
		{"m5 default hb-only", 0, true, false, 360},
		{"m5 default both", -1, true, true, 360},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampAwaitTimeoutHeartbeat(tc.n, tc.heartbeat, tc.longWait); got != tc.want {
				t.Errorf("clampAwaitTimeoutHeartbeat(%d, %v, %v) = %d, want %d", tc.n, tc.heartbeat, tc.longWait, got, tc.want)
			}
			// The neither-opt-in branch must exactly mirror clampAwaitTimeout so
			// the token-less / merge_run cap can never silently diverge.
			if !tc.heartbeat && !tc.longWait {
				if got, want := clampAwaitTimeoutHeartbeat(tc.n, false, false), clampAwaitTimeout(tc.n); got != want {
					t.Errorf("neither-opt-in diverged from clampAwaitTimeout for %d: %d vs %d", tc.n, got, want)
				}
			}
		})
	}
}

// TestEffectiveAwaitCap pins the cap disjunction directly (#2490): 7200 when
// either signal is set, 600 when neither. This is the seam counterfactual c2
// deletes (the `|| longWait` disjunct).
func TestEffectiveAwaitCap(t *testing.T) {
	cases := []struct {
		heartbeat bool
		longWait  bool
		want      int
	}{
		{false, false, awaitReviewTimeoutMax},   // 600
		{false, true, awaitHeartbeatTimeoutMax}, // 7200 — the reachable knob
		{true, false, awaitHeartbeatTimeoutMax}, // 7200
		{true, true, awaitHeartbeatTimeoutMax},  // 7200
	}
	for _, tc := range cases {
		if got := effectiveAwaitCap(tc.heartbeat, tc.longWait); got != tc.want {
			t.Errorf("effectiveAwaitCap(%v, %v) = %d, want %d", tc.heartbeat, tc.longWait, got, tc.want)
		}
	}
}

// awaitReviewHeartbeatFake seeds a pending implement review and flips it to
// complete when the started-category query count reaches settleAt — the pass
// with started-query count settleAt+1 (the NEXT reviewStatusFor pass) then
// observes the reviewed entry and resolves. Since the poll loop emits exactly
// one heartbeat per tick and resolves on the settleAt-th tick, this yields
// EXACTLY settleAt heartbeats. Returns (fb, resolver, runID).
func awaitReviewHeartbeatFake(t *testing.T, settleAt int64) (*fakeBackend, *runResolver, uuid.UUID) {
	t.Helper()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")

	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		// Mutates perRunAuditByRun under fb.mu (the handler holds it).
		if category == "implement_review_started" && startedQueries.Add(1) == settleAt {
			payload, _ := json.Marshal(PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			var decoded any
			_ = json.Unmarshal(payload, &decoded)
			fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
				ID:       uuid.New().String(),
				Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
				RunID:    runID.String(),
				Category: "implement_reviewed",
				Payload:  decoded,
			})
		}
	}

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond
	return fb, r, runID
}

// TestAwaitReview_ProgressHeartbeat_RealMCPBoundary is the mode-1 done-means
// test (#1963): a client holding one long fishhawk_await_review call open with a
// progressToken receives a keep-alive heartbeat once per poll tick, each echoing
// the request token and carrying awaitReviewProgressMessage content. Exercises
// the REAL MCP boundary — in-memory client/server transports + a
// ProgressNotificationHandler — mirroring TestDriveRun_ProgressHeartbeat.
func TestAwaitReview_ProgressHeartbeat_RealMCPBoundary(t *testing.T) {
	ctx := context.Background()
	const wantHeartbeats = 3
	_, r, runID := awaitReviewHeartbeatFake(t, wantHeartbeats)

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitReview(server, r)

	var mu sync.Mutex
	var notes []*mcp.ProgressNotificationParams
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			notes = append(notes, req.Params)
			mu.Unlock()
		},
	})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	params := &mcp.CallToolParams{
		Name:      "fishhawk_await_review",
		Arguments: map[string]any{"run_id": runID.String(), "stage": "implement", "timeout_seconds": 5},
	}
	params.SetProgressToken("review-tok-1")
	res, err := clientSession.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	// The supplied-progressToken result must report heartbeat=true and the
	// raised 7200s cap (#2490).
	if raw, merr := json.Marshal(res.StructuredContent); merr != nil {
		t.Fatalf("marshal StructuredContent: %v", merr)
	} else {
		if !strings.Contains(string(raw), `"heartbeat":true`) {
			t.Errorf("supplied-token result should report heartbeat=true; got %s", raw)
		}
		if !strings.Contains(string(raw), `"timeout_cap_seconds":7200`) {
			t.Errorf("supplied-token result should report timeout_cap_seconds=7200; got %s", raw)
		}
	}

	// Notifications are delivered async; wait for all wantHeartbeats to flush.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(notes)
		mu.Unlock()
		if n >= wantHeartbeats {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) != wantHeartbeats {
		t.Fatalf("received %d progress notifications at the real MCP boundary; want exactly %d (one per poll tick)", len(notes), wantHeartbeats)
	}
	for i, n := range notes {
		if n.ProgressToken != "review-tok-1" {
			t.Errorf("notification[%d] progressToken = %v, want the request token review-tok-1", i, n.ProgressToken)
		}
		if !strings.HasPrefix(n.Message, "await_review: implement review pending") {
			t.Errorf("notification[%d] message = %q, want awaitReviewProgressMessage content", i, n.Message)
		}
		if n.Progress != float64(i+1) {
			t.Errorf("notification[%d] progress = %v, want %d (one increment per poll tick)", i, n.Progress, i+1)
		}
	}
}

// TestAwaitReview_ProgressHeartbeat_NoToken_NoEmission is the mode-2 opt-in
// proof (#1963): a real CallTool that supplies NO progressToken receives ZERO
// progress notifications and still resolves to the normal complete result.
func TestAwaitReview_ProgressHeartbeat_NoToken_NoEmission(t *testing.T) {
	ctx := context.Background()
	_, r, runID := awaitReviewHeartbeatFake(t, 2)

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitReview(server, r)

	var mu sync.Mutex
	var notes int
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, _ *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			notes++
			mu.Unlock()
		},
	})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// No SetProgressToken: the opt-in is not exercised.
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_await_review",
		Arguments: map[string]any{"run_id": runID.String(), "stage": "implement", "timeout_seconds": 5},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	// The result must still be the normal complete verdict.
	raw, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatalf("marshal StructuredContent: %v", merr)
	}
	if !strings.Contains(string(raw), `"status":"complete"`) {
		t.Errorf("no-token result should still resolve complete; got %s", raw)
	}
	// No token and no long_wait: heartbeat=false and the unchanged 600s cap (#2490).
	if !strings.Contains(string(raw), `"heartbeat":false`) {
		t.Errorf("no-token result should report heartbeat=false; got %s", raw)
	}
	if !strings.Contains(string(raw), `"timeout_cap_seconds":600`) {
		t.Errorf("no-token result should report timeout_cap_seconds=600; got %s", raw)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if notes != 0 {
		t.Errorf("received %d progress notifications with no progressToken; want 0 (opt-in)", notes)
	}
}

// TestAwaitReview_LongWait_NoToken_RaisesCapNoEmission is the #2490 reachability
// proof at the real MCP boundary: a CallTool that sets long_wait:true but
// supplies NO progressToken reports the raised 7200s cap with heartbeat=false
// and receives ZERO progress notifications — long_wait widens the cap without
// ever emitting against a token that does not exist. This is the counterfactual
// vehicle for c2 (the `|| longWait` disjunct) and c4 (the progToken != nil
// emission guard).
func TestAwaitReview_LongWait_NoToken_RaisesCapNoEmission(t *testing.T) {
	ctx := context.Background()
	// Timeout is small so the fast path resolves complete quickly; the cap
	// reported is effectiveAwaitCap, independent of the elapsed wait.
	_, r, runID := awaitReviewHeartbeatFake(t, 2)

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitReview(server, r)

	var mu sync.Mutex
	var notes int
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, _ *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			notes++
			mu.Unlock()
		},
	})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// long_wait:true, NO SetProgressToken.
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_await_review",
		Arguments: map[string]any{"run_id": runID.String(), "stage": "implement", "timeout_seconds": 5, "long_wait": true},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	raw, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatalf("marshal StructuredContent: %v", merr)
	}
	if !strings.Contains(string(raw), `"timeout_cap_seconds":7200`) {
		t.Errorf("long_wait result should report the raised timeout_cap_seconds=7200; got %s", raw)
	}
	if !strings.Contains(string(raw), `"heartbeat":false`) {
		t.Errorf("long_wait-without-token result should report heartbeat=false; got %s", raw)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if notes != 0 {
		t.Errorf("received %d progress notifications with long_wait and no progressToken; want 0 (long_wait must never emit against a token that does not exist)", notes)
	}
}

// errNotifySession stands up a real-but-closed MCP server session whose
// NotifyProgress errors on every call, so the heartbeat emission's error-swallow
// resilience (binding condition) can be pinned deterministically.
func errNotifySession(t *testing.T) *mcp.ServerSession {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	// Tear both sides down so any subsequent NotifyProgress write errors.
	_ = clientSession.Close()
	_ = serverSession.Close()
	return serverSession
}

// TestAwaitReview_ProgressHeartbeat_NotifyErrorDoesNotFailWait pins the binding
// condition (#1963): a heartbeat emission whose NotifyProgress FAILS (here, a
// closed session/transport that errors on every notification) must NOT terminate
// or fail the await — the wait still reaches its terminal complete result.
// Without this test the non-authoritative-heartbeat behavior is unpinned and a
// future refactor could silently make a notify error fatal.
func TestAwaitReview_ProgressHeartbeat_NotifyErrorDoesNotFailWait(t *testing.T) {
	_, r, runID := awaitReviewHeartbeatFake(t, 2)

	sess := errNotifySession(t)
	// A request carrying a progressToken AND the closed session: every tick
	// attempts a NotifyProgress that errors. The swallowed error must not break
	// the wait.
	req := &mcp.CallToolRequest{
		Session: sess,
		Params:  &mcp.CallToolParamsRaw{Name: "fishhawk_await_review"},
	}
	req.Params.SetProgressToken("err-tok")

	_, out, err := r.awaitReview(context.Background(), req, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitReview returned error despite a swallowed notify failure: %v", err)
	}
	if out.Status != "complete" {
		t.Fatalf("Status = %q, want complete — the wait must reach its terminal result despite notify errors", out.Status)
	}
	if len(out.Reviews) != 1 || out.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews = %+v, want one approve verdict", out.Reviews)
	}
}

// TestAwaitReviewProgressMessage pins the pure heartbeat-message helper,
// including the #1915 terminal-with-review-in-flight note, which names the
// observed terminal state (#4101).
func TestAwaitReviewProgressMessage(t *testing.T) {
	cases := []struct {
		name          string
		stage         string
		elapsed       time.Duration
		terminalState string
		want          string
	}{
		{"not terminal", "implement", 12 * time.Second, "", "await_review: implement review pending; elapsed 12s"},
		{"failed", "plan", 3 * time.Second, "failed", "await_review: plan review pending; elapsed 3s; run failed with review still in flight"},
		{"succeeded", "implement", 7 * time.Second, "succeeded", "await_review: implement review pending; elapsed 7s; run succeeded with review still in flight"},
		{"cancelled", "plan", 0, "cancelled", "await_review: plan review pending; elapsed 0s; run cancelled with review still in flight"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := awaitReviewProgressMessage(tc.stage, tc.elapsed, tc.terminalState); got != tc.want {
				t.Errorf("message = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestReviewStatusFor_PollIntervalHint_PendingOnly pins the #879 contract:
// reviewStatusFor advertises the server-suggested poll cadence ONLY on the
// 'pending' status (the one state where an agent should keep polling) and
// omits it (zero) on every terminal/none status.
func TestReviewStatusFor_PollIntervalHint_PendingOnly(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	pendingRun := uuid.New()
	seedReviewStartedAudit(fb, pendingRun, "plan_review_started", 1, "advisory")
	st, err := r.reviewStatusFor(context.Background(), pendingRun, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor pending: %v", err)
	}
	if st.Status != "pending" || st.PollIntervalSeconds != suggestedReviewPollIntervalSeconds {
		t.Errorf("pending: Status=%q PollIntervalSeconds=%d, want pending/%d", st.Status, st.PollIntervalSeconds, suggestedReviewPollIntervalSeconds)
	}

	completeRun := uuid.New()
	seedPlanReviewAudit(fb, completeRun, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	st, err = r.reviewStatusFor(context.Background(), completeRun, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor complete: %v", err)
	}
	if st.PollIntervalSeconds != 0 {
		t.Errorf("complete: PollIntervalSeconds = %d, want 0 (omitted on terminal)", st.PollIntervalSeconds)
	}

	skippedRun := uuid.New()
	seedReviewSkippedAudit(fb, skippedRun, "plan_review_skipped", "reviewer_not_configured", "gating")
	st, err = r.reviewStatusFor(context.Background(), skippedRun, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor skipped: %v", err)
	}
	if st.PollIntervalSeconds != 0 {
		t.Errorf("skipped: PollIntervalSeconds = %d, want 0", st.PollIntervalSeconds)
	}

	st, err = r.reviewStatusFor(context.Background(), uuid.New(), "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor none: %v", err)
	}
	if st.PollIntervalSeconds != 0 {
		t.Errorf("none: PollIntervalSeconds = %d, want 0", st.PollIntervalSeconds)
	}
}

// TestAwaitRunTerminalBackstop_NoReviewInFlight_ResolvesEarly unit-pins the
// #874 early-resolve arm as refined by #1915: on a terminal run with NO
// dispatched review in flight (a non-pending status), the backstop resolves
// the wait immediately and reports an empty terminal state. The message names
// the non-progress reason. This is the defensive branch the caller cannot
// reach through the normal 'pending'-only invocation, so it is exercised
// directly.
func TestAwaitRunTerminalBackstop_NoReviewInFlight_ResolvesEarly(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "failed"}
	r := newResolver(srv, nil)

	st := &ReviewStatus{Stage: "plan", Status: "none"}
	out, done, ts := r.awaitRunTerminalBackstop(context.Background(), runID, "plan", st, time.Now(), false, awaitReviewTimeoutMax)
	if !done {
		t.Fatal("backstop should resolve early on a terminal run with no review in flight")
	}
	if ts != "" {
		t.Errorf("terminal state = %q, want empty when no review is in flight", ts)
	}
	if !strings.Contains(out.Message, "can no longer progress") {
		t.Errorf("early-resolve message should explain the review can no longer progress: %q", out.Message)
	}
	// The observed regime is carried on the early-resolve path too (#2490).
	if out.Heartbeat {
		t.Error("Heartbeat should be false (no token passed)")
	}
	if out.TimeoutCapSeconds != awaitReviewTimeoutMax {
		t.Errorf("TimeoutCapSeconds = %d, want %d", out.TimeoutCapSeconds, awaitReviewTimeoutMax)
	}
}

// TestAwaitRunTerminalBackstop_InFlightReview_KeepsPolling unit-pins the #1915
// keep-polling arm: on a terminal run with a review STILL in flight (a pending
// status), the backstop does NOT resolve — it reports done=false with the
// observed terminal state "failed" so the caller keeps polling (the verdict is
// recorded unguarded and WILL land) and a later timeout can name
// fishhawk_revive_run.
func TestAwaitRunTerminalBackstop_InFlightReview_KeepsPolling(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "failed"}
	r := newResolver(srv, nil)

	st := &ReviewStatus{Stage: "implement", Status: "pending"}
	_, done, ts := r.awaitRunTerminalBackstop(context.Background(), runID, "implement", st, time.Now(), false, awaitReviewTimeoutMax)
	if done {
		t.Fatal("backstop must NOT resolve early while a review is in flight on a terminal run (#1915)")
	}
	if ts != "failed" {
		t.Errorf("terminal state = %q, want failed (terminal run + in-flight review)", ts)
	}
}

// TestAwaitRunTerminalBackstop_SucceededRun_InFlightReview_KeepsPolling pins
// the #4101 succeeded arm of the backstop: a SUCCEEDED run (e.g. a
// decomposition child whose slice was integrated) with a review still in
// flight keeps polling exactly like a failed one, and reports the observed
// state "succeeded" so the timeout message can avoid revive advice.
func TestAwaitRunTerminalBackstop_SucceededRun_InFlightReview_KeepsPolling(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "succeeded"}
	r := newResolver(srv, nil)

	st := &ReviewStatus{Stage: "implement", Status: "pending"}
	_, done, ts := r.awaitRunTerminalBackstop(context.Background(), runID, "implement", st, time.Now(), false, awaitReviewTimeoutMax)
	if done {
		t.Fatal("backstop must NOT resolve early while a review is in flight on a succeeded run (#4101)")
	}
	if ts != "succeeded" {
		t.Errorf("terminal state = %q, want succeeded", ts)
	}
}

// TestAwaitReview_TerminalRun_InFlightReview_KeepsPollingThenResolves is the
// #1915 m1 behavioral proof: a run already terminal-failed at call time with a
// review still in flight (a plan_review_started marker, no verdict) does NOT
// short-circuit to 'can no longer progress' anymore — the wait keeps polling
// and returns the verdict once the fake backend lands it mid-wait. This is the
// operator-visible never-freeze behavior: a sibling stage's failure flipping
// the run terminal no longer abandons a healthy stage's in-flight review.
func TestAwaitReview_TerminalRun_InFlightReview_KeepsPollingThenResolves(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Terminal-failed run, review dispatched (=> pending) but no verdict yet.
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "failed"}
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")

	flipped := false
	fb.reviewFlip = func(category string) {
		// Land the verdict on the started-category query (the last query of a
		// reviewStatusFor pass), flipping the NEXT pass to complete. Mutates
		// under fb.mu (the handler holds it).
		if category == "implement_review_started" && !flipped {
			flipped = true
			payload, _ := json.Marshal(PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			var decoded any
			_ = json.Unmarshal(payload, &decoded)
			fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
				ID:       uuid.New().String(),
				Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
				RunID:    runID.String(),
				Category: "implement_reviewed",
				Payload:  decoded,
			})
		}
	}

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// Large timeout: if the wait resolved early on the terminal run the verdict
	// would never be observed; a prompt 'complete' is proof it kept polling.
	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Fatalf("Status = %q, want complete (terminal run must keep polling while the review is in flight)", out.Status)
	}
	if len(out.Reviews) != 1 || out.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews = %+v, want the landed approve verdict", out.Reviews)
	}
}

// TestAwaitReview_TerminalRun_InFlightReview_TimeoutNamesRevive is the #1915 m2
// proof: when the run is terminal, the review stays in flight, and the deadline
// elapses, the wait returns status 'pending' with a message that explains the
// run is terminal but the review is still in flight and names
// fishhawk_revive_run for re-admitting the run.
func TestAwaitReview_TerminalRun_InFlightReview_TimeoutNamesRevive(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "failed"}
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// Drive the deadline deterministically (#729): terminalInFlight is captured
	// by the pre-loop backstop (run already terminal + pending), then cancel on
	// the 2nd started query so the loop times out without a wall-clock wait.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == "plan_review_started" && startedQueries.Add(1) == 2 {
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "plan",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Fatalf("Status = %q, want pending on timeout", out.Status)
	}
	if !strings.Contains(out.Message, "fishhawk_revive_run") {
		t.Errorf("timeout message should name fishhawk_revive_run for a terminal run with an in-flight review: %q", out.Message)
	}
	if !strings.Contains(out.Message, "terminal") {
		t.Errorf("timeout message should explain the run is terminal: %q", out.Message)
	}
}

// awaitTerminalInFlightTimeout drives awaitReview on a run already in
// runState at call time with a plan review in flight, cancelling on the 2nd
// started query so the wait hits its deadline deterministically (#729), and
// returns the pending-timeout output. Shared by the #4101 per-state timeout
// tests.
func awaitTerminalInFlightTimeout(t *testing.T, runState string) AwaitReviewOutput {
	t.Helper()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: runState}
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == "plan_review_started" && startedQueries.Add(1) == 2 {
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "plan",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Fatalf("Status = %q, want pending on timeout", out.Status)
	}
	return out
}

// assertNoReviveAnywhere fails when the WHOLE marshalled await output — not
// just the message — names revive in any form (#4101 C2).
func assertNoReviveAnywhere(t *testing.T, out AwaitReviewOutput) {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "revive") {
		t.Errorf("await output must not name revive in any form for a non-failed run: %s", raw)
	}
}

// TestAwaitReview_SucceededRun_InFlightReview_TimeoutNeverNamesRevive is the
// #4101 succeeded arm: a SUCCEEDED run (a decomposition child whose slice was
// integrated while its review is still landing) must NOT be told to call
// fishhawk_revive_run — run.ReviveRun refuses every non-failed state — and
// must be told to re-call fishhawk_await_review instead.
func TestAwaitReview_SucceededRun_InFlightReview_TimeoutNeverNamesRevive(t *testing.T) {
	out := awaitTerminalInFlightTimeout(t, "succeeded")
	assertNoReviveAnywhere(t, out)
	if !strings.Contains(out.Message, "fishhawk_await_review") {
		t.Errorf("succeeded-run timeout message should tell the operator to re-call fishhawk_await_review: %q", out.Message)
	}
	if !strings.Contains(out.Message, "SUCCEEDED") || !strings.Contains(out.Message, "nothing needs re-admitting") {
		t.Errorf("succeeded-run timeout message should say the run succeeded and needs nothing re-admitted: %q", out.Message)
	}
}

// TestAwaitReview_CancelledRun_InFlightReview_TimeoutNeverNamesRevive is the
// #4101 cancelled arm: a CANCELLED run cannot be re-admitted, so the timeout
// message must not name fishhawk_revive_run and must say the verdict lands as
// a record only.
func TestAwaitReview_CancelledRun_InFlightReview_TimeoutNeverNamesRevive(t *testing.T) {
	out := awaitTerminalInFlightTimeout(t, "cancelled")
	assertNoReviveAnywhere(t, out)
	if !strings.Contains(out.Message, "fishhawk_await_review") {
		t.Errorf("cancelled-run timeout message should tell the operator to re-call fishhawk_await_review: %q", out.Message)
	}
	if !strings.Contains(out.Message, "CANCELLED") || !strings.Contains(out.Message, "cannot be re-admitted") {
		t.Errorf("cancelled-run timeout message should say the run was cancelled and cannot be re-admitted: %q", out.Message)
	}
}

// TestAwaitReview_SucceededRun_InFlightReview_KeepsPollingThenResolves pins
// that the #4101 message change did not change polling: a succeeded run with
// a review in flight keeps waiting and resolves to the verdict once it lands.
func TestAwaitReview_SucceededRun_InFlightReview_KeepsPollingThenResolves(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "succeeded"}
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")

	flipped := false
	fb.reviewFlip = func(category string) {
		if category == "implement_review_started" && !flipped {
			flipped = true
			payload, _ := json.Marshal(PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			var decoded any
			_ = json.Unmarshal(payload, &decoded)
			fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
				ID:       uuid.New().String(),
				Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
				RunID:    runID.String(),
				Category: "implement_reviewed",
				Payload:  decoded,
			})
		}
	}

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Fatalf("Status = %q, want complete (succeeded run must keep polling while the review is in flight)", out.Status)
	}
	if len(out.Reviews) != 1 || out.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews = %+v, want the landed approve verdict", out.Reviews)
	}
}

// TestAwaitReview_SucceededMidLoop_TimeoutNeverNamesRevive pins that the
// IN-LOOP backstop carries the terminal state too (#4101): the run is
// "running" at call time (so the pre-loop backstop records nothing), flips to
// succeeded on poll tick 2, and the deadline then fires. Only the in-loop
// observation can supply the succeeded wording, so dropping its propagation
// falls back to the generic text and reddens the wording assertion.
func TestAwaitReview_SucceededMidLoop_TimeoutNeverNamesRevive(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "running"}
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// started query #1 is the fast path (run "running"); #2 is poll tick 1;
	// flip the run to succeeded on #2 so the in-loop backstop of tick 1 sees
	// it, then cancel on #3 (tick 2) to hit the deadline.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category != "plan_review_started" {
			return
		}
		switch startedQueries.Add(1) {
		case 2:
			fb.getRunByID[runID] = Run{ID: runID.String(), State: "succeeded"}
		case 3:
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "plan",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Fatalf("Status = %q, want pending on timeout", out.Status)
	}
	assertNoReviveAnywhere(t, out)
	if !strings.Contains(out.Message, "SUCCEEDED") {
		t.Errorf("timeout message should carry the succeeded wording observed by the in-loop backstop: %q", out.Message)
	}
}

// TestAwaitReview_SucceededRun_TransientGetRunError_KeepsTerminalState pins
// the sticky terminal state (#4101): the run is observed succeeded by the
// pre-loop backstop, then a later tick's GetRun FAILS (the backstop returns
// ""), and the deadline fires. The observed state must survive the failed
// read, so the timeout still carries the succeeded wording rather than
// regressing to the generic message.
func TestAwaitReview_SucceededRun_TransientGetRunError_KeepsTerminalState(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "succeeded"}
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// started query #1 is the fast path; #2 is poll tick 1 — make GetRun fail
	// from then on so tick 1's in-loop backstop observes nothing; cancel on #3.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category != "plan_review_started" {
			return
		}
		switch startedQueries.Add(1) {
		case 2:
			fb.getStatusByID[runID] = http.StatusInternalServerError
		case 3:
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "plan",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Fatalf("Status = %q, want pending on timeout", out.Status)
	}
	if !strings.Contains(out.Message, "SUCCEEDED") {
		t.Errorf("a failed GetRun on a later tick must not clear the observed succeeded state: %q", out.Message)
	}
	assertNoReviveAnywhere(t, out)
}

// TestAwaitReview_TerminalRunMidLoop_KeepsPolling pins the IN-LOOP #1915 arm:
// the run is non-terminal at call time (the pre-loop backstop sees "running"
// and the loop is entered), then transitions to terminal mid-loop while the
// review is still pending. The in-loop backstop must set terminalInFlight and
// KEEP polling rather than resolve — proven by the verdict landing afterward
// and resolving to 'complete'. A regression that resolved early in-loop would
// return 'pending' (or the stale non-progress message) here.
func TestAwaitReview_TerminalRunMidLoop_KeepsPolling(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "running"}
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")

	// started query #1 is the fast path (run "running"); #2 is the first poll
	// tick — flip the run terminal then, AFTER the pre-loop backstop already
	// observed "running". Land the verdict on query #3 so the in-loop backstop
	// runs at least once on the terminal run before the wait resolves.
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category != "implement_review_started" {
			return
		}
		switch startedQueries.Add(1) {
		case 2:
			fb.getRunByID[runID] = Run{ID: runID.String(), State: "failed"}
		case 3:
			payload, _ := json.Marshal(PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			var decoded any
			_ = json.Unmarshal(payload, &decoded)
			fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
				ID:       uuid.New().String(),
				Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
				RunID:    runID.String(),
				Category: "implement_reviewed",
				Payload:  decoded,
			})
		}
	}

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Fatalf("Status = %q, want complete (in-loop terminal transition must keep polling)", out.Status)
	}
}

// TestAwaitReview_PendingTimeout_CarriesHint_AndIdempotent pins the #879
// resumable contract: a pending-after-timeout result carries the
// poll_interval_seconds hint, the wait holds no state, and a second await
// call resolves cleanly once the verdict lands.
func TestAwaitReview_PendingTimeout_CarriesHint_AndIdempotent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// Drive the deadline deterministically (no wall-clock sleep): cancel on
	// the 2nd started-category query, after the fast path resolved to pending
	// and the poll loop began (same pattern as TestAwaitReview_PendingOnTimeout).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == "plan_review_started" && startedQueries.Add(1) == 2 {
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{RunID: runID.String(), Stage: "plan", TimeoutSeconds: 600})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Fatalf("Status = %q, want pending on timeout", out.Status)
	}
	if out.PollIntervalSeconds != suggestedReviewPollIntervalSeconds {
		t.Errorf("pending-timeout PollIntervalSeconds = %d, want %d", out.PollIntervalSeconds, suggestedReviewPollIntervalSeconds)
	}

	// Idempotent re-call: the wait held nothing. Land the verdict and re-wait;
	// it resolves cleanly on the fast path. Cancelling the first call's request
	// can leave an httptest handler in flight reading the fake's maps under
	// fb.mu, so mutate them under the same lock to stay race-free.
	payload, _ := json.Marshal(PlanReview{ReviewerKind: "agent", Authority: "gating", Verdict: "approve"})
	var decoded any
	_ = json.Unmarshal(payload, &decoded)
	fb.mu.Lock()
	fb.reviewFlip = nil
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		Category: "plan_reviewed",
		Payload:  decoded,
	})
	fb.mu.Unlock()
	_, out2, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: runID.String(), Stage: "plan"})
	if err != nil {
		t.Fatalf("re-wait awaitReview: %v", err)
	}
	if out2.Status != "complete" {
		t.Errorf("re-wait Status = %q, want complete", out2.Status)
	}
}

// seedRunFixupTriggeredAudit appends a RUN-scoped stage_fixup_triggered
// audit entry (no StageID) — the fix-up boundary reviewStatusFor floors the
// implement stage's terminal-verdict reads to (#894). It mirrors the
// stage-keyed seedFixupTriggeredAudit in review_action_hint_test.go, but
// leaves StageID nil because latestImplementFixupSeq reads run-scoped (it
// takes the MAX Sequence across the run's entries regardless of stage). The
// entry's Sequence lands after every previously seeded entry, so a fix-up
// seeded after a round-1 implement_reviewed correctly floors that verdict out.
func seedRunFixupTriggeredAudit(fb *fakeBackend, runID uuid.UUID) {
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		Category: categoryStageFixupTriggered,
	})
	fb.mu.Unlock()
}

// seedRunFixupRecoveredAudit mirrors seedRunFixupTriggeredAudit for the
// stage_fixup_recovered category (#3395): deliveredNothing nil seeds a LEGACY
// payload without the delivered_nothing key; non-nil stamps the key.
func seedRunFixupRecoveredAudit(fb *fakeBackend, runID uuid.UUID, stageID string, deliveredNothing *bool) {
	payload := map[string]any{"restored_state": "succeeded"}
	if deliveredNothing != nil {
		payload["delivered_nothing"] = *deliveredNothing
	}
	var sid *string
	if stageID != "" {
		sid = &stageID
	}
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		StageID:  sid,
		Category: categoryStageFixupRecovered,
		Payload:  payload,
	})
	fb.mu.Unlock()
}

// --- #3395 live fix-up floor ---

func TestLiveFixupFloor(t *testing.T) {
	tr := func(seq int64, stage string) floorEntry { return floorEntry{Sequence: seq, StageID: stage} }
	rec := func(seq int64, stage string, dn bool) floorEntry {
		return floorEntry{Sequence: seq, StageID: stage, DeliveredNothing: dn}
	}
	cases := []struct {
		name       string
		triggers   []floorEntry
		recoveries []floorEntry
		want       int64
	}{
		{"no triggers", nil, []floorEntry{rec(5, "s", true)}, 0},
		{"one trigger, no recovery", []floorEntry{tr(10, "s")}, nil, 10},
		{"trigger voided by delivered-nothing recovery", []floorEntry{tr(10, "s")}, []floorEntry{rec(11, "s", true)}, 0},
		{"recovery with delivered_nothing:false keeps the floor", []floorEntry{tr(10, "s")}, []floorEntry{rec(11, "s", false)}, 10},
		// A legacy entry decodes to DeliveredNothing=false — same row as above,
		// stated separately so the legacy pin survives a change to the false case.
		{"legacy recovery lacking the key keeps the floor", []floorEntry{tr(10, "s")}, []floorEntry{rec(11, "s", false)}, 10},
		{"two triggers, only the newest voided → the older floors", []floorEntry{tr(10, "s"), tr(20, "s")}, []floorEntry{rec(21, "s", true)}, 10},
		{"two triggers both voided", []floorEntry{tr(10, "s"), tr(20, "s")}, []floorEntry{rec(11, "s", true), rec(21, "s", true)}, 0},
		{"recovery after the NEXT trigger does not void the earlier one", []floorEntry{tr(10, "s"), tr(20, "s")}, []floorEntry{rec(21, "s", true)}, 10},
		{"recovery before its trigger does not void", []floorEntry{tr(10, "s")}, []floorEntry{rec(9, "s", true)}, 10},
		{"stage-id mismatch does not void", []floorEntry{tr(10, "s")}, []floorEntry{rec(11, "other", true)}, 10},
		{"empty stage id on the recovery matches", []floorEntry{tr(10, "s")}, []floorEntry{rec(11, "", true)}, 0},
		{"unsorted triggers are sorted before pairing", []floorEntry{tr(20, "s"), tr(10, "s")}, []floorEntry{rec(11, "s", true)}, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveFixupFloor(tc.triggers, tc.recoveries); got != tc.want {
				t.Errorf("liveFixupFloor = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestReviewStatusFor_Implement_CompleteAfterDeliveredNothingRecovery is the
// #3395 shape: round 1 landed every configured verdict, a fix-up was triggered
// (opening a round that is purely a floor), and the pass died having pushed
// nothing. The backend's recovery stamps delivered_nothing:true, which VOIDS
// the trigger as the floor — the round-1 verdicts resurface and the status
// reads complete. Before the fix it read pending with reviews:[] forever.
func TestReviewStatusFor_Implement_CompleteAfterDeliveredNothingRecovery(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 2, "advisory")
	seedImplementReviewAudit(fb, runID, withConcerns(2))
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	seedRunFixupTriggeredAudit(fb, runID)
	dn := true
	seedRunFixupRecoveredAudit(fb, runID, "", &dn)
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete (the delivered-nothing recovery voids the trigger floor)", st.Status)
	}
	if len(st.Reviews) != 2 {
		t.Errorf("Reviews = %d rows, want the 2 round-1 verdicts to resurface", len(st.Reviews))
	}
}

// TestReviewStatusFor_Implement_RecoveredReadErrorFallsBackToPending pins
// the best-effort recovery read: when ONLY the stage_fixup_recovered read
// fails, the status derivation does not error — it falls back to the
// un-voided floor and reads pending (the pre-#3395 answer), never a false
// complete. The trigger read stays fail-closed as before.
func TestReviewStatusFor_Implement_RecoveredReadErrorFallsBackToPending(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")
	seedImplementReviewAudit(fb, runID, withConcerns(2))
	seedRunFixupTriggeredAudit(fb, runID)
	dn := true
	seedRunFixupRecoveredAudit(fb, runID, "", &dn)
	fb.reviewFlip = func(category string) {
		if category == categoryStageFixupRecovered {
			fb.perRunAuditStatus = http.StatusInternalServerError
			return
		}
		fb.perRunAuditStatus = http.StatusOK
	}
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor errored on a failing stage_fixup_recovered read: %v (the recovery read must be best-effort)", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (fall back to the un-voided floor, never a false complete)", st.Status)
	}
}

// TestReviewStatusFor_Implement_LegacyRecoveryStaysPending pins that a
// stage_fixup_recovered entry WITHOUT the delivered_nothing key (pre-#3395)
// does not void the trigger: runs recovered before this change keep the
// pre-#3395 behaviour.
func TestReviewStatusFor_Implement_LegacyRecoveryStaysPending(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")
	seedImplementReviewAudit(fb, runID, withConcerns(2))
	seedRunFixupTriggeredAudit(fb, runID)
	seedRunFixupRecoveredAudit(fb, runID, "", nil)
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (a legacy recovery without delivered_nothing never voids)", st.Status)
	}
}

// TestAwaitReview_ResolvesAfterDeliveredNothingRecovery drives the same seed
// through the await loop: it must return complete without waiting.
func TestAwaitReview_ResolvesAfterDeliveredNothingRecovery(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	seedRunFixupTriggeredAudit(fb, runID)
	dn := true
	seedRunFixupRecoveredAudit(fb, runID, "", &dn)
	r := newResolver(srv, nil)

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: runID.String(), Stage: "implement", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Errorf("Status = %q, want complete without waiting", out.Status)
	}
	if len(out.Reviews) != 1 {
		t.Errorf("Reviews = %d, want 1", len(out.Reviews))
	}
}

// TestReviewRoundStrandFrom_NotStrandedReasonIsTimestampOrdering pins that the
// positive not-stranded reason states what was VERIFIED (a dispatch-after-boot
// timestamp ordering) and no longer infers reviewer liveness from it (#3395).
func TestReviewRoundStrandFrom_NotStrandedReasonIsTimestampOrdering(t *testing.T) {
	boot := time.Now().Add(-time.Hour)
	out := reviewRoundStrandFrom(reviewRound{
		Started: startedRound{Exists: true, ConfiguredAgents: 2, Timestamp: boot.Add(time.Minute)},
	}, healthBoundary{OK: true, ProcessStart: boot})
	if out.Stranded || out.Undecidable {
		t.Fatalf("strand = %+v, want a positive not-stranded verdict", out)
	}
	if strings.Contains(out.Reason, "still running") {
		t.Errorf("reason infers liveness it never observed: %q", out.Reason)
	}
	for _, want := range []string{"postdates", "timestamp ordering", "not observed reviewer liveness"} {
		if !strings.Contains(out.Reason, want) {
			t.Errorf("reason missing %q: %q", want, out.Reason)
		}
	}
}

// TestAwaitPendingTimeoutOutput_VerifiedWordingNamesTimestampOrdering pins the
// exact claim the verified timeout branch makes (#3395, binding condition 2):
// what was checked was a dispatch timestamp ordering against the daemon's
// boot, not reviewer liveness, and the message points at the fixup_recovery
// marker for the fix-up-opened-round case. Acceptance cannot drive this
// wording (it needs a reviewer round that times out), so this unit pin is the
// control.
func TestAwaitPendingTimeoutOutput_VerifiedWordingNamesTimestampOrdering(t *testing.T) {
	r := &runResolver{}
	start := time.Now()
	out := r.awaitPendingTimeoutOutput("implement", 360, start, "", false, 600, &reviewStrand{
		LandedTerminal: 0, ConfiguredAgents: 2,
		StartedAt:          start.Add(-10 * time.Minute),
		DaemonProcessStart: start.Add(-30 * time.Minute),
	})
	// Any "still running" phrasing is forbidden ANYWHERE in the message — not
	// just the three historical forms. The outer clause used to read "the
	// review is still running (…)", asserting exactly the liveness the
	// parenthetical disclaims; a bare substring check is what lets that
	// composite survive a fix that only rewrites the parenthetical.
	for _, forbidden := range []string{"still running", "is running", "are running", "genuinely"} {
		if strings.Contains(out.Message, forbidden) {
			t.Errorf("verified timeout message still asserts unobserved liveness %q: %q", forbidden, out.Message)
		}
	}
	// The COMPLETE emitted message is pinned, so no clause outside the
	// bounded claim can re-introduce a liveness assertion unnoticed.
	const wantExact = "implement review still pending after 360s — no terminal verdict has landed (verified only that the " +
		"round's dispatch postdates the serving fishhawkd's boot, so it was NOT orphaned by a restart — a timestamp " +
		"ordering, not observed reviewer liveness; if this round was opened by a fix-up re-park whose pass then died " +
		"without pushing, fishhawk_get_run_status carries a fixup_recovery marker for the implement stage). The wait " +
		"holds nothing: re-call fishhawk_await_review to resume it, or poll fishhawk_get_run_status every 15s (the " +
		"authoritative path). Check the fishhawkd logs if this persists."
	if out.Message != wantExact {
		t.Errorf("verified timeout message is not the exact bounded message\nwant: %q\ngot:  %q", wantExact, out.Message)
	}
	for _, want := range []string{"timestamp ordering", "fixup_recovery"} {
		if !strings.Contains(out.Message, want) {
			t.Errorf("verified timeout message missing %q: %q", want, out.Message)
		}
	}
}

// TestAwaitPendingTimeoutOutput_NeutralWordingClaimsNoLiveness covers the
// OTHER supported timeout branch — the pre-#2712 neutral fallback taken when
// the boundary comparison never ran (nil strand) — so that no branch of the
// pending-after-timeout message asserts reviewer liveness (#3395 fix-up).
func TestAwaitPendingTimeoutOutput_NeutralWordingClaimsNoLiveness(t *testing.T) {
	r := &runResolver{}
	out := r.awaitPendingTimeoutOutput("plan", 120, time.Now(), "", false, 600, nil)
	for _, forbidden := range []string{"still running", "is running", "are running", "genuinely"} {
		if strings.Contains(out.Message, forbidden) {
			t.Errorf("neutral timeout message asserts unobserved liveness %q: %q", forbidden, out.Message)
		}
	}
	if !strings.HasPrefix(out.Message, "plan review still pending after 120s — no terminal verdict has landed (no terminal audit entry yet;") {
		t.Errorf("neutral timeout message does not open with the audit-trail reading: %q", out.Message)
	}
}

// --- fix-up-boundary flooring (#894) ---

// TestReviewStatusFor_Implement_PendingAfterFixup is the #894 regression:
// after a fix-up re-opens the implement stage, the stale round-1
// implement_reviewed verdict must NOT read as terminal 'complete'. The
// terminal-verdict reads are floored to entries after the latest
// stage_fixup_triggered, but the round-1 *_review_started proxy stays
// unfloored, so with no re-review yet the status resolves to 'pending' — the
// in-flight re-review window. Before the fix this returned 'complete' with
// the stale verdict, instantly resolving fishhawk_await_review.
func TestReviewStatusFor_Implement_PendingAfterFixup(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Round 1: a review was dispatched and landed an approve_with_concerns
	// verdict, then a fix-up was triggered to route the concerns back.
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")
	seedImplementReviewAudit(fb, runID, withConcerns(2))
	seedRunFixupTriggeredAudit(fb, runID)
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (the stale pre-fix-up verdict must not read complete)", st.Status)
	}
	if len(st.Reviews) != 0 {
		t.Errorf("Reviews = %+v, want empty while the re-review is in flight", st.Reviews)
	}
}

// TestReviewStatusFor_Implement_CompleteWithRound2Verdict pins that once the
// re-review of the fix-up head lands, the status resolves to 'complete'
// carrying ONLY the round-2 verdict — the floored-out round-1 verdict does
// not leak into Reviews.
func TestReviewStatusFor_Implement_CompleteWithRound2Verdict(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")
	seedImplementReviewAudit(fb, runID, withConcerns(2)) // round 1: stale
	seedRunFixupTriggeredAudit(fb, runID)
	// Round 2: the re-review of the fix-up head lands a clean approve.
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Fatalf("Status = %q, want complete once the re-review lands", st.Status)
	}
	if len(st.Reviews) != 1 {
		t.Fatalf("Reviews = %+v, want only the round-2 verdict", st.Reviews)
	}
	if st.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews[0].Verdict = %q, want approve (round-2); the round-1 approve_with_concerns must be floored out", st.Reviews[0].Verdict)
	}
}

// TestReviewStatusFor_Plan_FloorExempt confirms the stage_fixup_triggered
// floor applies ONLY to the implement stage: a plan stage with a landed verdict
// resolves to 'complete' even when an unrelated stage_fixup_triggered entry (a
// sequence above the plan verdict) exists. The plan stage floors to plan_revised
// (#1201), NOT stage_fixup_triggered, and no plan_revised entry exists here, so
// the plan floor is 0 and the behavior is byte-for-byte unchanged.
func TestReviewStatusFor_Plan_FloorExempt(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	seedRunFixupTriggeredAudit(fb, runID) // unrelated, higher sequence
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete (the fix-up floor must not touch the plan stage)", st.Status)
	}
}

// TestReviewStatusFor_Implement_SkippedOrFailedAfterFixup confirms the floor
// applies to all three terminal reads: a round-1 implement_reviewed is
// floored out, and a post-fix-up skipped / failed re-review resolves to the
// matching terminal status rather than the stale 'complete'.
func TestReviewStatusFor_Implement_SkippedOrFailedAfterFixup(t *testing.T) {
	t.Run("skipped", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		runID := uuid.New()
		seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "gating")
		seedImplementReviewAudit(fb, runID, withConcerns(1)) // round 1: stale
		seedRunFixupTriggeredAudit(fb, runID)
		seedReviewSkippedAudit(fb, runID, "implement_review_skipped", "reviewer_not_configured", "gating")
		r := newResolver(srv, nil)

		st, err := r.reviewStatusFor(context.Background(), runID, "implement")
		if err != nil {
			t.Fatalf("reviewStatusFor: %v", err)
		}
		if st.Status != "skipped" {
			t.Errorf("Status = %q, want skipped (round-1 verdict floored out)", st.Status)
		}
	})
	t.Run("failed", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		runID := uuid.New()
		seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "gating")
		seedImplementReviewAudit(fb, runID, withConcerns(1)) // round 1: stale
		seedRunFixupTriggeredAudit(fb, runID)
		seedReviewFailedAudit(fb, runID, "implement_review_failed",
			"review timed out", "claude-sonnet-4-6", "gating")
		r := newResolver(srv, nil)

		st, err := r.reviewStatusFor(context.Background(), runID, "implement")
		if err != nil {
			t.Fatalf("reviewStatusFor: %v", err)
		}
		if st.Status != "failed" {
			t.Errorf("Status = %q, want failed (round-1 verdict floored out)", st.Status)
		}
	})
}

// --- plan-revision-boundary flooring (#1201) ---

// seedRunPlanRevisedAudit appends a RUN-scoped plan_revised audit entry — the
// plan-revision boundary reviewStatusFor / loadPlanReviews floor the plan
// stage's terminal-verdict reads to (#1201). Mirrors seedRunFixupTriggeredAudit:
// the entry's Sequence lands after every previously seeded entry, so a revise
// seeded after a round-1 plan_reviewed correctly floors that verdict out. It is
// the plan-stage analog of stage_fixup_triggered.
func seedRunPlanRevisedAudit(fb *fakeBackend, runID uuid.UUID) {
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		Category: categoryPlanRevised,
	})
	fb.mu.Unlock()
}

// TestReviewStatusFor_Plan_PendingAfterRevise is the #1201 regression (the
// plan-stage analog of TestReviewStatusFor_Implement_PendingAfterFixup): after
// a fishhawk_revise_plan re-opens the plan gate, the stale round-1 plan_reviewed
// verdict must NOT read as terminal 'complete'. The terminal reads floor to the
// latest plan_revised, but the round-1 plan_review_started proxy stays unfloored,
// so with no re-review yet the status resolves to 'pending'. Before the fix this
// returned the stale round-1 verdict.
func TestReviewStatusFor_Plan_PendingAfterRevise(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Round 1: a review was dispatched and landed a reject verdict, then the
	// operator revised the plan to re-open the gate.
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "advisory")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	seedRunPlanRevisedAudit(fb, runID)
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (the stale pre-revision verdict must not read complete)", st.Status)
	}
	if len(st.Reviews) != 0 {
		t.Errorf("Reviews = %+v, want empty while the re-review is in flight", st.Reviews)
	}
}

// TestReviewStatusFor_Plan_CompleteWithRound2Verdict pins that once the
// re-review of the revised plan lands, the status resolves to 'complete'
// carrying ONLY the round-2 verdict — the floored-out round-1 reject does not
// leak into Reviews.
func TestReviewStatusFor_Plan_CompleteWithRound2Verdict(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "advisory")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"}) // round 1: stale
	seedRunPlanRevisedAudit(fb, runID)
	// Round 2: the re-review of the revised plan lands a clean approve, with a
	// fresh started entry carrying the current round's configured count.
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "advisory")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Fatalf("Status = %q, want complete once the re-review lands", st.Status)
	}
	if len(st.Reviews) != 1 {
		t.Fatalf("Reviews = %+v, want only the round-2 verdict", st.Reviews)
	}
	if st.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews[0].Verdict = %q, want approve (round-2); the round-1 reject must be floored out", st.Reviews[0].Verdict)
	}
}

// --- retry-boundary flooring (#3690) ---

// seedStageRetriedAudit appends a stage_retried / stage_override_retried audit
// entry — the THIRD re-open boundary reviewStatusFor floors its terminal reads
// to (#3690). stageID is stamped only when non-empty and prior_category only
// when non-empty, so both a legacy payload-less entry and an unstamped stage_id
// (the permissive liveRetryFloor arms) are expressible. Like its fix-up /
// revise siblings the entry's Sequence lands after every previously seeded
// entry, so a retry seeded after a round-1 verdict correctly floors it out.
func seedStageRetriedAudit(fb *fakeBackend, runID uuid.UUID, category, stageID, priorCategory string) {
	var payload any
	if priorCategory != "" {
		payload = map[string]any{"prior_category": priorCategory}
	}
	var sid *string
	if stageID != "" {
		sid = &stageID
	}
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		StageID:  sid,
		Category: category,
		Payload:  payload,
	})
	fb.mu.Unlock()
}

// seedReviewStartedAuditForStage is seedReviewStartedAudit with the entry's
// stage_id STAMPED — the anchor the #3690 retry floor is scoped to. The
// plain seeder deliberately leaves StageID nil (the permissive arm), so every
// pre-#3690 test keeps working untouched.
func seedReviewStartedAuditForStage(fb *fakeBackend, runID uuid.UUID, category string, configuredAgents int, authority, stageID string) {
	payload, _ := json.Marshal(map[string]any{
		"configured_agents": configuredAgents,
		"authority":         authority,
	})
	var decoded any
	_ = json.Unmarshal(payload, &decoded)
	var sid *string
	if stageID != "" {
		sid = &stageID
	}
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:       uuid.New().String(),
		Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:    runID.String(),
		StageID:  sid,
		Category: category,
		Payload:  decoded,
	})
	fb.mu.Unlock()
}

// TestLiveRetryFloor is the pure table over the #3690 floor rule: max
// selection, the category-D void, the stage-id scoping and its permissive
// empty-id arms in BOTH directions.
func TestLiveRetryFloor(t *testing.T) {
	re := func(seq int64, stage, prior string) retryEntry {
		return retryEntry{Sequence: seq, StageID: stage, PriorCategory: prior}
	}
	cases := []struct {
		name         string
		retries      []retryEntry
		roundStageID string
		want         int64
	}{
		{"no retries", nil, "s", 0},
		{"one counting retry floors at its sequence", []retryEntry{re(10, "s", "A")}, "s", 10},
		{"max wins across several", []retryEntry{re(10, "s", "A"), re(30, "s", "B"), re(20, "s", "C")}, "s", 30},
		{"category D does not floor", []retryEntry{re(10, "s", "D")}, "s", 0},
		{"a non-D sibling in the same slice still floors", []retryEntry{re(30, "s", "D"), re(10, "s", "A")}, "s", 10},
		{"stage-id mismatch is skipped", []retryEntry{re(10, "other", "A")}, "s", 0},
		{"empty stage id on the ENTRY matches", []retryEntry{re(10, "", "A")}, "s", 10},
		{"empty stage id on the ROUND matches", []retryEntry{re(10, "s", "A")}, "", 10},
		{"absent prior_category counts (fail-closed)", []retryEntry{re(10, "s", "")}, "s", 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveRetryFloor(tc.retries, tc.roundStageID); got != tc.want {
				t.Errorf("liveRetryFloor = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestReviewStatusFor_Implement_PendingAfterRetryThenCompleteWithRound2 is the
// #3690 done-means, the shape observed on run c9cd4085 / PR #3689: round 1
// landed BOTH configured verdicts (two HIGH rejects), the operator retried the
// implement stage — discarding the tree those verdicts describe — and a fresh
// round opened. Before the fix the two superseded rejects still satisfied the
// #1127 count gate and fishhawk_await_review returned 'complete' carrying them.
func TestReviewStatusFor_Implement_PendingAfterRetryThenCompleteWithRound2(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	implStageID := uuid.New().String()
	// Round 1: two configured reviewers both landed a reject.
	seedReviewStartedAuditForStage(fb, runID, "implement_review_started", 2, "advisory", implStageID)
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	// The operator retries THAT stage: the tree round 1 reviewed is gone.
	seedStageRetriedAudit(fb, runID, categoryStageRetried, implStageID, "A")
	// Attempt 2 succeeds and opens a fresh round with no verdicts yet.
	seedReviewStartedAuditForStage(fb, runID, "implement_review_started", 2, "advisory", implStageID)
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (the superseded pre-retry rejects must not read complete)", st.Status)
	}
	if len(st.Reviews) != 0 {
		t.Errorf("Reviews = %+v, want empty while the post-retry review is in flight", st.Reviews)
	}

	// Round 2's own verdicts land: the status completes carrying EXACTLY those.
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve_with_concerns",
		Concerns: []PlanReviewConcern{{Severity: "low", Category: "style", Note: "nit"}}})

	st, err = r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor (round 2): %v", err)
	}
	if st.Status != "complete" {
		t.Fatalf("Status = %q, want complete once the post-retry round lands", st.Status)
	}
	if len(st.Reviews) != 2 {
		t.Fatalf("Reviews = %+v, want exactly the 2 round-2 verdicts", st.Reviews)
	}
	// Assert the VALUES, so a floored-out round-1 reject cannot pass as a
	// round-2 row on count alone.
	for i, rv := range st.Reviews {
		if rv.Verdict == "reject" {
			t.Errorf("Reviews[%d].Verdict = reject; the round-1 rejects must be floored out", i)
		}
	}
	if st.Reviews[0].Verdict != "approve" || st.Reviews[1].Verdict != "approve_with_concerns" {
		t.Errorf("Reviews verdicts = %q/%q, want approve/approve_with_concerns (the round-2 pair)",
			st.Reviews[0].Verdict, st.Reviews[1].Verdict)
	}
}

// TestReviewStatusFor_Implement_RetryOfDifferentStageDoesNotFloor pins the
// STAGE SCOPING: a retry of a DIFFERENT stage must leave this round UNCHANGED
// — the round-1 verdict still reads 'complete'. The two ids are distinct
// uuid.New() values by construction, so the permissive empty-id arm (which
// would MASK the guard and keep the test green either way) cannot be taken.
// This is counterfactual (2): deleting the stage-id inequality skip from
// liveRetryFloor floors the verdict out and the status flips to 'pending'.
func TestReviewStatusFor_Implement_RetryOfDifferentStageDoesNotFloor(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	implStageID := uuid.New().String()
	planStageID := uuid.New().String()
	seedReviewStartedAuditForStage(fb, runID, "implement_review_started", 1, "advisory", implStageID)
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	// A retry of the PLAN stage, at a HIGHER sequence than the verdict.
	seedStageRetriedAudit(fb, runID, categoryStageRetried, planStageID, "A")
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete (a retry of a DIFFERENT stage must not floor this round)", st.Status)
	}
	if len(st.Reviews) != 1 {
		t.Fatalf("Reviews = %+v, want the round UNCHANGED with its 1 verdict", st.Reviews)
	}
	if st.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews[0].Verdict = %q, want approve (the round is unchanged)", st.Reviews[0].Verdict)
	}
}

// TestReviewStatusFor_Implement_PendingAfterOverrideRetry pins the SECOND
// retry category: an override retry (one admitted past the budget/category
// gate) re-opens the round exactly as a plain retry does. Reading only
// stage_retried would leave the override path with the #3690 false 'complete'.
func TestReviewStatusFor_Implement_PendingAfterOverrideRetry(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	implStageID := uuid.New().String()
	seedReviewStartedAuditForStage(fb, runID, "implement_review_started", 2, "advisory", implStageID)
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	seedStageRetriedAudit(fb, runID, categoryStageOverrideRetried, implStageID, "B")
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (a stage_override_retried entry floors the round too)", st.Status)
	}
	if len(st.Reviews) != 0 {
		t.Errorf("Reviews = %+v, want empty after the override retry", st.Reviews)
	}
}

// TestReviewStatusFor_Plan_CategoryDRetryDoesNotFloor pins the category-D
// VOID and, on the byte-identical fixture, its discriminating pair: a
// category-D (SLA-timeout) retry re-opens the approval GATE rather than
// re-running the agent, so it opens no new round and must NOT floor — while
// the SAME fixture with prior_category "A" must. The pair is what proves the
// D case does not pass vacuously (the entry is present in both arms; only the
// payload value differs). It also exercises the floor on the PLAN stage, where
// the existing boundary is plan_revised.
func TestReviewStatusFor_Plan_CategoryDRetryDoesNotFloor(t *testing.T) {
	seed := func(t *testing.T, priorCategory string) *ReviewStatus {
		t.Helper()
		fb, srv := newFakeBackend(t)
		runID := uuid.New()
		planStageID := uuid.New().String()
		seedReviewStartedAuditForStage(fb, runID, "plan_review_started", 1, "advisory", planStageID)
		seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
		seedStageRetriedAudit(fb, runID, categoryStageRetried, planStageID, priorCategory)
		st, err := newResolver(srv, nil).reviewStatusFor(context.Background(), runID, "plan")
		if err != nil {
			t.Fatalf("reviewStatusFor: %v", err)
		}
		return st
	}
	t.Run("prior_category D does not floor", func(t *testing.T) {
		st := seed(t, "D")
		if st.Status != "complete" {
			t.Errorf("Status = %q, want complete (a D retry re-opens the GATE, opens no round, and must not strand this one)", st.Status)
		}
		if len(st.Reviews) != 1 {
			t.Errorf("Reviews = %+v, want the round UNCHANGED with its 1 verdict", st.Reviews)
		}
	})
	t.Run("prior_category A floors", func(t *testing.T) {
		st := seed(t, "A")
		if st.Status != "pending" {
			t.Errorf("Status = %q, want pending (a non-D retry discards the plan, so its verdict is superseded)", st.Status)
		}
	})
}

// TestReviewStatusFor_Implement_RetryReadErrorFailsClosed pins the FAIL-CLOSED
// read posture, one sub-test per retry category: when a retry read fails,
// reviewStatusFor must propagate the error rather than degrade to a floor of 0
// — which would resurrect exactly the false 'complete' #3690 fixes. The
// fixture is the done-means shape, so a swallowed error yields status
// 'complete' with a nil error.
func TestReviewStatusFor_Implement_RetryReadErrorFailsClosed(t *testing.T) {
	for _, category := range []string{categoryStageRetried, categoryStageOverrideRetried} {
		t.Run(category, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			implStageID := uuid.New().String()
			seedReviewStartedAuditForStage(fb, runID, "implement_review_started", 2, "advisory", implStageID)
			seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
			seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
			seedStageRetriedAudit(fb, runID, categoryStageRetried, implStageID, "A")
			// Fail ONLY this category's read. reviewFlip runs under fb.mu
			// (the audit handler holds it), so it sets the field directly.
			failing := category
			fb.reviewFlip = func(cat string) {
				if cat == failing {
					fb.perRunAuditStatus = http.StatusInternalServerError
					return
				}
				fb.perRunAuditStatus = http.StatusOK
			}
			r := newResolver(srv, nil)

			st, err := r.reviewStatusFor(context.Background(), runID, "implement")
			if err == nil {
				t.Fatalf("reviewStatusFor returned nil error on a failing %s read (status=%q); the retry reads must be FAIL-CLOSED", failing, st.Status)
			}
		})
	}
}

// --- count-based completeness (#1127) ---
//
// In the heterogeneous topology the reviewers run sequentially in one loop and
// each invocation takes minutes, so a poll can catch the window after the
// first reviewer's *_reviewed entry but before the second finishes. Before
// #1127 reviewStatusFor returned 'complete' on that first verdict, dropping the
// slower reviewer's verdict from the surface. The fix gates 'complete' on
// landed_terminal >= configured_agents.

// TestReviewStatusFor_Heterogeneous_PartialIsPending pins the core fix: with
// configured_agents=2 and only ONE verdict landed, the status is 'pending'
// (NOT complete) — the partial-landing window keeps polling.
func TestReviewStatusFor_Heterogeneous_PartialIsPending(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 2, "advisory")
	seedPlanReviewAudit(fb, runID, PlanReview{
		ReviewerKind:  "agent",
		ReviewerModel: "claude-opus-4-8",
		Authority:     "advisory",
		Verdict:       "approve_with_concerns",
		Concerns:      []PlanReviewConcern{{Severity: "medium", Category: "scope", Note: "x"}},
	})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (1 of 2 configured reviewers landed)", st.Status)
	}
	if len(st.Reviews) != 0 {
		t.Errorf("Reviews = %+v, want empty while the round is in flight", st.Reviews)
	}
	if st.PollIntervalSeconds != suggestedReviewPollIntervalSeconds {
		t.Errorf("PollIntervalSeconds = %d, want %d on pending", st.PollIntervalSeconds, suggestedReviewPollIntervalSeconds)
	}
}

// TestReviewStatusFor_Heterogeneous_FullRoundCompletesWithBothVerdicts pins
// the full round: with configured_agents=2 and BOTH verdicts landed, the
// status is 'complete' carrying both rows verbatim — approve_with_concerns is
// NOT collapsed to a bare approve and the reject is present.
func TestReviewStatusFor_Heterogeneous_FullRoundCompletesWithBothVerdicts(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 2, "advisory")
	seedPlanReviewAudit(fb, runID, PlanReview{
		ReviewerKind:  "agent",
		ReviewerModel: "claude-opus-4-8",
		Authority:     "advisory",
		Verdict:       "approve_with_concerns",
		Concerns:      []PlanReviewConcern{{Severity: "medium", Category: "scope", Note: "x"}},
	})
	seedPlanReviewAudit(fb, runID, PlanReview{
		ReviewerKind:  "agent",
		ReviewerModel: "gpt-5.5",
		Authority:     "advisory",
		Verdict:       "reject",
	})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Fatalf("Status = %q, want complete once both configured reviewers landed", st.Status)
	}
	if len(st.Reviews) != 2 {
		t.Fatalf("Reviews = %+v, want both reviewer rows", st.Reviews)
	}
	var sawOpusConcerns, sawCodexReject bool
	for _, rev := range st.Reviews {
		if rev.ReviewerModel == "claude-opus-4-8" && rev.Verdict == "approve_with_concerns" {
			sawOpusConcerns = true
		}
		if rev.ReviewerModel == "gpt-5.5" && rev.Verdict == "reject" {
			sawCodexReject = true
		}
	}
	if !sawOpusConcerns {
		t.Errorf("opus approve_with_concerns missing/collapsed; Reviews = %+v", st.Reviews)
	}
	if !sawCodexReject {
		t.Errorf("gpt-5.5 reject missing; Reviews = %+v", st.Reviews)
	}
}

// TestReviewStatusFor_MixedTerminal_CompleteWithReviewedAndFailedRows pins that
// ANY terminal kind counts toward the round: configured_agents=2 with one
// implement_reviewed approve + one implement_review_failed reaches the
// threshold and resolves 'complete' (a real verdict exists), with BOTH a
// reviewed row and a synthesized failed row in the union.
func TestReviewStatusFor_MixedTerminal_CompleteWithReviewedAndFailedRows(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 2, "advisory")
	seedImplementReviewAudit(fb, runID, PlanReview{
		ReviewerKind:  "agent",
		ReviewerModel: "claude-opus-4-8",
		Authority:     "advisory",
		Verdict:       "approve",
	})
	seedReviewFailedAudit(fb, runID, "implement_review_failed",
		"review timed out: context deadline exceeded", "gpt-5.5", "advisory")
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Fatalf("Status = %q, want complete (a real verdict exists alongside a failure)", st.Status)
	}
	if len(st.Reviews) != 2 {
		t.Fatalf("Reviews = %+v, want a reviewed row + a synthesized failed row", st.Reviews)
	}
	var sawApprove, sawFailed bool
	for _, rev := range st.Reviews {
		if rev.Verdict == "approve" {
			sawApprove = true
		}
		if rev.Verdict == "failed" && rev.Reason == "review timed out: context deadline exceeded" {
			sawFailed = true
		}
	}
	if !sawApprove || !sawFailed {
		t.Errorf("union must carry both the reviewed approve and the synthesized failed row; Reviews = %+v", st.Reviews)
	}
}

// TestReviewStatusFor_SingleReviewer_ResolvesImmediately is the homogeneous
// regression guard: configured_agents=1 with one reviewed entry still resolves
// 'complete' immediately (so a single-reviewer run never polls forever).
func TestReviewStatusFor_SingleReviewer_ResolvesImmediately(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 1, "gating")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "gating", Verdict: "approve"})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete (1 of 1 configured reviewer landed)", st.Status)
	}
	if len(st.Reviews) != 1 || st.Reviews[0].Verdict != "approve" {
		t.Errorf("Reviews = %+v, want one approve verdict", st.Reviews)
	}
}

// TestReviewStatusFor_Fallback_NoStartedEntry pins the fail-safe (step 3): a
// reviewed entry with NO *_review_started entry (an old-run / malformed-payload
// path where ConfiguredAgents is absent or <=0) degrades to the prior
// complete-on-first-verdict predicate rather than stranding on 'pending'.
func TestReviewStatusFor_Fallback_NoStartedEntry(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// No started entry — configured count is absent.
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete (fallback predicate, no configured count)", st.Status)
	}
	if len(st.Reviews) != 1 {
		t.Errorf("Reviews = %+v, want the single decoded verdict", st.Reviews)
	}
}

// TestReviewStatusFor_Fallback_ZeroConfigured pins that a started entry with a
// non-positive configured_agents (a malformed/old payload) also degrades to
// the fallback predicate — never stranding on 'pending'.
func TestReviewStatusFor_Fallback_ZeroConfigured(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "plan_review_started", 0, "advisory")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Errorf("Status = %q, want complete (zero configured => fallback)", st.Status)
	}
}

// TestReviewStatusFor_Implement_PartialAfterFixupReadsRound2Count pins the
// fix-up-round interaction: the count gate must read the LATEST
// implement_review_started entry's ConfiguredAgents, so a re-review round with
// 2 configured reviewers stays 'pending' on a partial landing even though the
// round-1 started entry (also configured) sits below the fix-up floor.
func TestReviewStatusFor_Implement_PartialAfterFixupReadsRound2Count(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Round 1: a single-reviewer round completed, then a fix-up re-opened the
	// stage and dispatched a 2-reviewer re-review round.
	seedReviewStartedAudit(fb, runID, "implement_review_started", 1, "advisory")
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	seedRunFixupTriggeredAudit(fb, runID)
	seedReviewStartedAudit(fb, runID, "implement_review_started", 2, "advisory")
	// Only ONE of the re-review round's two reviewers has landed.
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve_with_concerns"})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "pending" {
		t.Errorf("Status = %q, want pending (re-review round needs 2, only 1 landed)", st.Status)
	}
}

// TestRegisterTools_RegistersAwaitReview is a smoke test that the new tool
// registers without panicking and the SDK accepts its output schema (the
// harness rejects unrepresentable types, so this also exercises ReviewStatus
// + AwaitReviewOutput reflection).
func TestRegisterTools_RegistersAwaitReview(t *testing.T) {
	cfg := config{backendURL: "http://localhost:8080", apiToken: "tok"}
	srv := buildServer(cfg)
	// Reaching here without panic means AddTool accepted the await_review
	// (and review_status) output schemas — the SDK rejects unrepresentable
	// types at registration.
	registerTools(srv, &runResolver{api: newAPIClient(cfg), getenv: envFuncFromMap(nil)})
}

// TestAwaitReview_CarriesConcernEvidence is the done-means for the surface
// #2353 was reported from: fishhawk_await_review is what the operator reads
// when a reviewer rejects, and it rendered `note` alone — so a rejection whose
// substance sat in new_evidence read as an unsupported assertion.
//
// The payload is seeded with RAW WIRE KEYS, so this exercises the actual decode
// (a json-tag typo goes RED here). It also proves the RETROACTIVE reach of this
// leg: nothing is persisted, the fields are read straight off the
// implement_reviewed audit payload, so runs that predate migration 0069 gain
// the evidence on this surface too.
func TestAwaitReview_CarriesConcernEvidence(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	const evidence = "run 90e0ea6a's gate view showed note-only; the verdict payload carried 340 bytes of new_evidence"
	settledRef := uuid.New().String()
	seedRawReviewAudit(fb, runID, "implement_reviewed",
		concernEvidenceWirePayload("reject", evidence, settledRef))
	r := newResolver(srv, nil)

	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{RunID: runID.String(), Stage: "implement"})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Fatalf("Status = %q, want complete", out.Status)
	}
	assertConcernEvidenceDecoded(t, "await_review", out.Reviews, evidence, settledRef)
}

// --- #2712: restart-strand probe ---

// strandBootA / strandBootB are two fishhawkd boot instants with a review
// dispatch between them: a round started at strandDispatch belongs to the
// process that booted at A, and is ORPHANED once the daemon has restarted and
// reports B.
var (
	strandBootA    = time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	strandDispatch = strandBootA.Add(10 * time.Minute)
	strandBootB    = strandBootA.Add(30 * time.Minute)
)

// seedReviewStartedAuditAt is seedReviewStartedAudit with an explicit dispatch
// TIMESTAMP — the field the restart-strand probe compares against the daemon's
// boot instant.
func seedReviewStartedAuditAt(fb *fakeBackend, runID uuid.UUID, category string, configuredAgents int, authority string, ts time.Time) {
	payload, _ := json.Marshal(map[string]any{
		"configured_agents": configuredAgents,
		"authority":         authority,
	})
	var decoded any
	_ = json.Unmarshal(payload, &decoded)
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:        uuid.New().String(),
		Sequence:  int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:     runID.String(),
		Timestamp: ts,
		Category:  category,
		Payload:   decoded,
	})
	fb.mu.Unlock()
}

// TestReviewRoundStrand_Branches pins ONE behavioral assertion per named
// branch of reviewRoundStrand (#2712). The undecidable cases are the
// fail-open direction: an unreadable boundary must never manufacture a strand.
func TestReviewRoundStrand_Branches(t *testing.T) {
	cases := []struct {
		name            string
		seed            func(fb *fakeBackend, runID uuid.UUID)
		healthzStart    string
		healthzStatus   int
		healthzBody     string
		wantStranded    bool
		wantUndecidable bool
	}{
		{
			name:         "no started entry is not stranded",
			seed:         func(*fakeBackend, uuid.UUID) {},
			healthzStart: strandBootB.Format(time.RFC3339Nano),
		},
		{
			name: "zero configured agents is not stranded",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAt(fb, runID, "plan_review_started", 0, "advisory", strandDispatch)
			},
			healthzStart: strandBootB.Format(time.RFC3339Nano),
		},
		{
			name: "fully landed round is not stranded",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAt(fb, runID, "plan_review_started", 1, "advisory", strandDispatch)
				seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve"})
			},
			healthzStart: strandBootB.Format(time.RFC3339Nano),
		},
		{
			name: "unrestarted daemon is not stranded",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
				seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve_with_concerns"})
			},
			// Boot BEFORE the dispatch: the process serving is the one that
			// dispatched the round, so its reviewers are genuinely running.
			healthzStart: strandBootA.Format(time.RFC3339Nano),
		},
		{
			name: "healthz transport error is undecidable",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
				seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve"})
			},
			healthzStatus:   http.StatusInternalServerError,
			wantUndecidable: true,
		},
		{
			name: "healthz without process_start is undecidable",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
				seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve"})
			},
			healthzStart:    "",
			wantUndecidable: true,
		},
		{
			name: "unparseable process_start is undecidable",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
				seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve"})
			},
			healthzBody:     `{"status":"ok","process_start":"not-a-timestamp"}`,
			wantUndecidable: true,
		},
		{
			name: "restarted daemon with a partial landing is stranded",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
				seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve_with_concerns"})
			},
			healthzStart: strandBootB.Format(time.RFC3339Nano),
			wantStranded: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			fb.healthzProcessStart = tc.healthzStart
			fb.healthzBody = tc.healthzBody
			if tc.healthzStatus != 0 {
				fb.healthzStatus = tc.healthzStatus
			}
			tc.seed(fb, runID)

			r := newResolver(srv, nil)
			boundary := r.probeHealthBoundary(context.Background(), time.Now())
			got, err := r.reviewRoundStrand(context.Background(), runID, "plan", boundary)
			if err != nil {
				t.Fatalf("reviewRoundStrand: %v", err)
			}
			if got.Stranded != tc.wantStranded {
				t.Errorf("Stranded = %v, want %v (reason %q)", got.Stranded, tc.wantStranded, got.Reason)
			}
			if got.Undecidable != tc.wantUndecidable {
				t.Errorf("Undecidable = %v, want %v (reason %q)", got.Undecidable, tc.wantUndecidable, got.Reason)
			}
			if got.Undecidable && got.Reason == "" {
				t.Error("an undecidable verdict must carry a reason")
			}
			if got.Undecidable && !got.DaemonProcessStart.IsZero() {
				t.Errorf("an undecidable verdict must not publish a boundary; got %v", got.DaemonProcessStart)
			}
		})
	}
}

// TestReviewRoundStrand_FullyLandedNotStranded is the dedicated counterfactual
// vehicle for the landed<configured conjunct (control (b)): a round whose
// reviewers ALL landed is not stranded even under a restarted daemon —
// deleting that conjunct would report a settled round as stranded.
func TestReviewRoundStrand_FullyLandedNotStranded(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.healthzProcessStart = strandBootB.Format(time.RFC3339Nano)
	seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve"})
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "gpt-5.6-sol", Verdict: "approve"})

	r := newResolver(srv, nil)
	got, err := r.reviewRoundStrand(context.Background(), runID, "plan",
		r.probeHealthBoundary(context.Background(), time.Now()))
	if err != nil {
		t.Fatalf("reviewRoundStrand: %v", err)
	}
	if got.Stranded {
		t.Fatalf("Stranded = true for a fully-landed round (%d of %d); want false",
			got.LandedTerminal, got.ConfiguredAgents)
	}
}

// TestReviewRoundStrand_UnrestartedDaemonNotStranded is acceptance criterion
// 4's control (counterfactual (c)): a genuinely in-flight review under a daemon
// that has NOT restarted must never be reported as stranded. Deleting the
// startedAt.Before(processStart) conjunct turns this RED.
func TestReviewRoundStrand_UnrestartedDaemonNotStranded(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// The serving daemon booted BEFORE the review was dispatched.
	fb.healthzProcessStart = strandBootA.Format(time.RFC3339Nano)
	seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve_with_concerns"})

	r := newResolver(srv, nil)
	got, err := r.reviewRoundStrand(context.Background(), runID, "plan",
		r.probeHealthBoundary(context.Background(), time.Now()))
	if err != nil {
		t.Fatalf("reviewRoundStrand: %v", err)
	}
	if got.Stranded {
		t.Fatal("Stranded = true for a review dispatched by the SERVING daemon; the reviewer is alive, not orphaned")
	}
	if got.Undecidable {
		t.Fatalf("Undecidable = true; want a positive not-stranded verdict (reason %q)", got.Reason)
	}
}

// TestReviewRoundStrand_HealthzUnreachableIsUndecidable is counterfactual (d)'s
// first vehicle: an unreachable /healthz must be UNDECIDABLE, never a zero
// boundary — a zero time.Time compares as before every audit entry and would
// convert every pending review into a false strand.
func TestReviewRoundStrand_HealthzUnreachableIsUndecidable(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.healthzStatus = http.StatusServiceUnavailable
	seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve"})

	r := newResolver(srv, nil)
	got, err := r.reviewRoundStrand(context.Background(), runID, "plan",
		r.probeHealthBoundary(context.Background(), time.Now()))
	if err != nil {
		t.Fatalf("reviewRoundStrand: %v", err)
	}
	if got.Stranded {
		t.Fatal("Stranded = true with an UNREADABLE restart boundary; the probe fabricated a strand")
	}
	if !got.Undecidable {
		t.Fatal("Undecidable = false with an unreachable /healthz; want the fail-open degrade")
	}
}

// TestAwaitReview_UnreachableHealthz_StillWaits is counterfactual (d)'s second
// vehicle at the await surface: with the boundary unreadable the wait behaves
// exactly as it did before this diagnostic existed — it keeps polling and
// times out 'pending', never resolving 'stranded'.
func TestAwaitReview_UnreachableHealthz_StillWaits(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.healthzStatus = http.StatusServiceUnavailable
	seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve_with_concerns"})

	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond
	r.strandProbeTTL = time.Nanosecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == "plan_review_started" && startedQueries.Add(1) >= 4 {
			cancel()
		}
	}

	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID: runID.String(), Stage: "plan", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "pending" {
		t.Fatalf("Status = %q, want pending — an unverifiable boundary must not resolve the wait", out.Status)
	}
	if out.Stranded {
		t.Error("Stranded = true with an unreachable /healthz")
	}
	if !out.Undecidable {
		t.Error("Undecidable = false; the timeout output must report that the daemon could not be verified")
	}
	if strings.Contains(out.Message, "genuinely still running") {
		t.Errorf("the undecidable timeout message must NOT assert the reviewer is alive: %q", out.Message)
	}
	if !strings.Contains(out.Message, "fishhawk_reconcile_reviews") {
		t.Errorf("the undecidable timeout message should name the recovery verb: %q", out.Message)
	}
}

// TestAwaitReview_StrandedResolvesImmediately covers the first-round-trip
// resolution: an ALREADY-stranded round returns 'stranded' without burning the
// timeout, and the message names the shortfall in concrete terms.
func TestAwaitReview_StrandedResolvesImmediately(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.healthzProcessStart = strandBootB.Format(time.RFC3339Nano)
	seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve_with_concerns"})

	r := newResolver(srv, nil)
	r.reviewPollInterval = 10 * time.Millisecond

	start := time.Now()
	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{
		RunID: runID.String(), Stage: "plan", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "stranded" || !out.Stranded {
		t.Fatalf("Status = %q / Stranded = %v, want stranded", out.Status, out.Stranded)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("await took %v, want an immediate resolution rather than the full timeout", elapsed)
	}
	if out.LandedTerminal != 1 || out.ConfiguredAgents != 2 {
		t.Errorf("landed/configured = %d/%d, want 1/2", out.LandedTerminal, out.ConfiguredAgents)
	}
	if out.DaemonRestartedAt == "" {
		t.Error("a stranded result must publish the daemon's boot instant")
	}
	// The shortfall must be CONCRETE — the silent two-reviewers-to-one
	// degradation is half of what makes this failure dangerous.
	for _, want := range []string{"1 of 2 configured reviewers", "claude-fable-5", "fishhawk_reconcile_reviews", "preserved"} {
		if !strings.Contains(out.Message, want) {
			t.Errorf("stranded message missing %q: %q", want, out.Message)
		}
	}
	if strings.Contains(out.Message, "genuinely still running") {
		t.Errorf("a stranded result must not claim the reviewer is running: %q", out.Message)
	}
}

// TestAwaitReview_BoundaryChangesMidWait_SameCallDetectsStrand is BINDING
// CONDITION 1's acceptance test. The wait begins under boundary A — the daemon
// that dispatched the round, so the round is NOT stranded and polling starts —
// and the boundary CHANGES to B mid-wait (the operator lands a sibling campaign
// item with `scripts/dev post-merge` while this review is in flight). The SAME
// in-flight call must detect the strand and return promptly; a boundary sampled
// once at call start and pinned for the call could never see it.
func TestAwaitReview_BoundaryChangesMidWait_SameCallDetectsStrand(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Boundary A: booted BEFORE the dispatch — reviewers alive, wait proceeds.
	fb.healthzProcessStart = strandBootA.Format(time.RFC3339Nano)
	seedReviewStartedAuditAt(fb, runID, "plan_review_started", 2, "advisory", strandDispatch)
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Verdict: "approve_with_concerns"})

	r := newResolver(srv, nil)
	r.reviewPollInterval = 200 * time.Microsecond
	// A sub-millisecond TTL so the boundary is re-probed on the next tick.
	r.strandProbeTTL = time.Nanosecond

	// Flip the boundary to B (the RESTART) after the wait is already polling.
	// The hook runs under fb.mu, which the /healthz handler also takes, so the
	// change is observed by the next probe.
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == "plan_review_started" && startedQueries.Add(1) == 3 {
			fb.healthzProcessStart = strandBootB.Format(time.RFC3339Nano)
		}
	}

	start := time.Now()
	_, out, err := r.awaitReview(context.Background(), nil, AwaitReviewInput{
		RunID: runID.String(), Stage: "plan", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "stranded" {
		t.Fatalf("Status = %q, want stranded — the SAME call must see a restart that happens DURING the wait", out.Status)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Errorf("await took %v; the mid-wait strand must resolve promptly, not at the timeout", elapsed)
	}
	if out.WaitedSeconds <= 0 {
		t.Error("waited_seconds should record the polling that happened before the restart was seen")
	}
	if startedQueries.Load() < 3 {
		t.Fatalf("the wait resolved before the boundary changed (started queries = %d); the test did not exercise the mid-wait case",
			startedQueries.Load())
	}
}

// TestAwaitPendingTimeoutOutput_NoLivenessClaim pins the rewritten
// pending-after-timeout message on both probe branches. The old unconditional
// "the review is genuinely still running" assertion is the exact regression
// #2712 reports: it was simply FALSE for an orphaned round.
func TestAwaitPendingTimeoutOutput_NoLivenessClaim(t *testing.T) {
	r := &runResolver{}
	start := time.Now()

	// The 'verified' fixture carries a REAL boundary: DaemonProcessStart is set
	// only after reviewRoundStrandFrom reached and passed the /healthz
	// comparison, so it is the evidence the claim is gated on.
	verified := r.awaitPendingTimeoutOutput("plan", 360, start, "", false, 600, &reviewStrand{
		LandedTerminal: 1, ConfiguredAgents: 2,
		StartedAt:          start.Add(-10 * time.Minute),
		DaemonProcessStart: start.Add(-30 * time.Minute),
	})
	if !strings.Contains(verified.Message, "verified") {
		t.Errorf("a positively not-stranded timeout should say the dispatching daemon was verified: %q", verified.Message)
	}
	if verified.Undecidable {
		t.Error("Undecidable = true on a decided verdict")
	}

	// A strand from one of reviewRoundStrandFrom's early returns — here the
	// ConfiguredAgents <= 0 legacy round, which is reachable at the timeout
	// path via reviewStatusFallback — carries the SAME !Stranded &&
	// !Undecidable shape while having never consulted /healthz at all (zero
	// DaemonProcessStart). Claiming "verified" there asserts a check that was
	// never performed, under a daemon that may well have restarted. It must
	// fall back to the neutral pre-#2712 wording.
	unprobed := r.awaitPendingTimeoutOutput("plan", 360, start, "", false, 600, &reviewStrand{
		Reason: "the review round records no configured agent count",
	})
	if strings.Contains(unprobed.Message, "verified") {
		t.Errorf("a strand that never reached the boundary check must NOT claim verification: %q", unprobed.Message)
	}
	if strings.Contains(unprobed.Message, "orphaned by a restart") {
		t.Errorf("un-probed timeout message leaked the boundary-comparison wording: %q", unprobed.Message)
	}
	if !strings.Contains(unprobed.Message, "no terminal audit entry yet") {
		t.Errorf("un-probed timeout should keep the neutral pre-#2712 wording: %q", unprobed.Message)
	}
	if unprobed.Undecidable {
		t.Error("Undecidable = true on an early-return verdict")
	}

	undecidable := r.awaitPendingTimeoutOutput("plan", 360, start, "", false, 600, &reviewStrand{
		Undecidable: true, Reason: "/healthz was unreachable (dial tcp: connection refused)",
		LandedTerminal: 1, ConfiguredAgents: 2,
	})
	if strings.Contains(undecidable.Message, "genuinely still running") {
		t.Errorf("the undecidable branch must NOT assert the reviewer is alive: %q", undecidable.Message)
	}
	for _, want := range []string{"could NOT be verified", "connection refused", "fishhawk_reconcile_reviews", "1 of 2"} {
		if !strings.Contains(undecidable.Message, want) {
			t.Errorf("undecidable timeout message missing %q: %q", want, undecidable.Message)
		}
	}
	if !undecidable.Undecidable {
		t.Error("Undecidable = false on an undecidable verdict")
	}

	// No probe verdict at all (the probe itself errored): the message stays
	// on the pre-#2712 wording rather than claiming either way.
	none := r.awaitPendingTimeoutOutput("plan", 360, start, "", false, 600, nil)
	if none.Status != "pending" {
		t.Errorf("Status = %q, want pending", none.Status)
	}
	if none.Undecidable {
		t.Error("Undecidable = true with no probe verdict")
	}
}

// TestAwaitReview_StrandedThenReconciled_EndToEnd is BINDING CONDITION 2's
// cross-boundary control. Nothing here is hand-authored: the REAL MCP api
// client issues real HTTP to the REAL registered fishhawkd handlers
// (server.Handler(), including its bearerAuth + adminWrite wrappers), backed by
// REAL PERSISTED audit rows in Postgres. A divergence between what the handler
// emits and what the client decodes — the failure this change is most exposed
// to, since it adds a new endpoint AND a new tool at once — turns it RED, which
// a fake backend serving a body the test itself wrote could never catch.
//
// The scenario is the observed one (#2712): 2 configured plan reviewers, ONE
// landed verdict, the dispatching daemon since restarted.
func TestAwaitReview_StrandedThenReconciled_EndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)

	r0, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: runpkg.TriggerCLI,
		RunnerKind:    runpkg.RunnerKindLocal,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	planStage, err := runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r0.ID, Sequence: 0, Type: runpkg.StageTypePlan,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}

	// The daemon serving this request booted AFTER the round was dispatched:
	// the restart that orphaned the reviewers.
	boot := time.Now().UTC()
	dispatched := boot.Add(-15 * time.Minute)
	appendE2EAudit(t, auditRepo, r0.ID, &planStage.ID, dispatched, "plan_review_started",
		map[string]any{"configured_agents": 2, "authority": "advisory"})
	appendE2EAudit(t, auditRepo, r0.ID, &planStage.ID, dispatched.Add(time.Minute), "plan_reviewed",
		map[string]any{
			"reviewer_kind": "agent", "reviewer_model": "claude-fable-5",
			"authority": "advisory", "verdict": "approve_with_concerns",
			"free_form": "the boot marker comparison needs a test",
		})

	const bearer = "fhk_reconcile_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:runs", "read:runs"}, PlainText: bearer,
	}}
	srv := server.New(server.Config{
		RunRepo: runRepo, AuditRepo: auditRepo, APITokenRepo: tokRepo, ProcessStart: boot,
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}
	r.reviewPollInterval = 10 * time.Millisecond

	// (a) The wait resolves 'stranded' on the FIRST round-trip, well under the
	// configured timeout, and never claims the dead reviewer is alive.
	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID: r0.ID.String(), Stage: "plan", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "stranded" {
		t.Fatalf("Status = %q, want stranded (message %q)", out.Status, out.Message)
	}
	if out.WaitedSeconds > 30 {
		t.Errorf("waited_seconds = %v, want well under the 600s timeout", out.WaitedSeconds)
	}
	if out.LandedTerminal != 1 || out.ConfiguredAgents != 2 {
		t.Errorf("landed/configured = %d/%d, want 1/2", out.LandedTerminal, out.ConfiguredAgents)
	}
	if strings.Contains(out.Message, "genuinely still running") {
		t.Errorf("stranded message must not claim the reviewer is alive: %q", out.Message)
	}
	if !strings.Contains(out.Message, "1 of 2 configured reviewers") {
		t.Errorf("stranded message must name the shortfall concretely: %q", out.Message)
	}

	// (b) The recovery tool, through the REAL endpoint, synthesizes exactly
	// the ONE missing terminal entry.
	_, rec, err := r.reconcileReviews(ctx, nil, ReconcileReviewsInput{RunID: r0.ID.String()})
	if err != nil {
		t.Fatalf("reconcileReviews: %v", err)
	}
	if !rec.Terminated {
		t.Fatalf("terminated = false, want true; %+v", rec)
	}
	var planRow *ReconcileReviewsStage
	for i := range rec.Stages {
		if rec.Stages[i].Stage == "plan" {
			planRow = &rec.Stages[i]
		}
	}
	if planRow == nil {
		t.Fatalf("no plan stage row in %+v", rec.Stages)
	}
	if planRow.Synthesized != 1 || planRow.LandedBefore != 1 || planRow.ConfiguredAgents != 2 {
		t.Fatalf("plan row = %+v, want synthesized 1 / landed_before 1 / configured 2", *planRow)
	}

	// (c) The review now resolves terminal AND the original verdict survives
	// verbatim — the no-re-pay assertion, read back through the same client.
	st, err := r.reviewStatusFor(ctx, r0.ID, "plan")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" {
		t.Fatalf("review status = %q, want complete once the round settled", st.Status)
	}
	var sawOriginal bool
	for _, rev := range st.Reviews {
		if rev.ReviewerModel == "claude-fable-5" && rev.Verdict == "approve_with_concerns" &&
			rev.FreeForm == "the boot marker comparison needs a test" {
			sawOriginal = true
		}
	}
	if !sawOriginal {
		t.Fatalf("the landed claude-fable-5 approve_with_concerns verdict was not preserved verbatim: %+v", st.Reviews)
	}
	if len(st.Reviews) != 2 {
		t.Errorf("reviews = %d rows, want 2 (the real verdict + one synthesized terminal)", len(st.Reviews))
	}
}

// appendE2EAudit appends one real chained audit entry for the end-to-end test.
func appendE2EAudit(t *testing.T, repo audit.Repository, runID uuid.UUID, stageID *uuid.UUID, ts time.Time, category string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", category, err)
	}
	kind := audit.ActorKind("system")
	if _, err := repo.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, StageID: stageID, Timestamp: ts, Category: category,
		ActorKind: &kind, Payload: raw,
	}); err != nil {
		t.Fatalf("AppendChained %s: %v", category, err)
	}
}

// --- #4865: re-open floor above the latest started row ---

// seedReviewStartedAuditAtForStage is seedReviewStartedAuditAt with the entry's
// stage_id STAMPED too: the strand probe compares the round's dispatch TIMESTAMP
// to the daemon's boot, while the #3690 retry floor is scoped to its stage_id,
// so the fixtures below need both on one row.
func seedReviewStartedAuditAtForStage(fb *fakeBackend, runID uuid.UUID, category string, configuredAgents int, authority string, ts time.Time, stageID string) {
	payload, _ := json.Marshal(map[string]any{
		"configured_agents": configuredAgents,
		"authority":         authority,
	})
	var decoded any
	_ = json.Unmarshal(payload, &decoded)
	var sid *string
	if stageID != "" {
		sid = &stageID
	}
	fb.mu.Lock()
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:        uuid.New().String(),
		Sequence:  int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:     runID.String(),
		StageID:   sid,
		Timestamp: ts,
		Category:  category,
		Payload:   decoded,
	})
	fb.mu.Unlock()
}

// appendAuditEntryLocked appends one entry from INSIDE the fake's reviewFlip
// hook, which already holds fb.mu: the seed* helpers take the same lock, so
// calling one from the hook would deadlock. The caller must hold fb.mu.
func appendAuditEntryLocked(fb *fakeBackend, runID uuid.UUID, category string, payload any, ts time.Time) {
	raw, _ := json.Marshal(payload)
	var decoded any
	_ = json.Unmarshal(raw, &decoded)
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID:        uuid.New().String(),
		Sequence:  int64(len(fb.perRunAuditByRun[runID]) + 1),
		RunID:     runID.String(),
		Timestamp: ts,
		Category:  category,
		Payload:   decoded,
	})
}

// awaitReviewUntilNthStartedQuery drives awaitReview into its poll loop and
// cancels the wait on the nth *_review_started read, so the call ends through
// the pending-timeout path (the cancelled poll context) without burning a real
// wall-clock timeout. The boundary is re-probed on every tick.
func awaitReviewUntilNthStartedQuery(t *testing.T, r *runResolver, fb *fakeBackend, runID uuid.UUID, stage, startedCategory string, n int64) AwaitReviewOutput {
	t.Helper()
	r.reviewPollInterval = 100 * time.Microsecond
	r.strandProbeTTL = time.Nanosecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category == startedCategory && startedQueries.Add(1) >= n {
			cancel()
		}
	}
	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{RunID: runID.String(), Stage: stage, TimeoutSeconds: 600})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	return out
}

// TestAwaitReview_FloorAboveLatestStarted_PendingNotStranded is the #4865
// done-means at the await surface: a stage re-opened by a plan revise, a live
// fix-up, or a counting retry — with the dispatching daemon since restarted and
// NO new *_review_started row yet — reads PENDING with a "no new round" message,
// never 'stranded' and never an Undecidable verdict that advises reconcile.
//
// Every arm seeds the superseded round pre-boot with ALL of its verdicts below
// the floor, so absent the floor branch the strand derivation pairs a pre-boot
// started row with zero floored terminals below the configured count — exactly
// the strand condition — and the await resolves 'stranded'. The 503 arm is the
// ordering control: with /healthz unreadable that same missing branch (or one
// placed after the boundary check) returns Undecidable with the reconcile advice.
func TestAwaitReview_FloorAboveLatestStarted_PendingNotStranded(t *testing.T) {
	implStageID := uuid.New().String()
	planStageID := uuid.New().String()
	cases := []struct {
		name         string
		stage        string
		startedCat   string
		healthz503   bool
		seedOldRound func(fb *fakeBackend, runID uuid.UUID)
		seedFloor    func(fb *fakeBackend, runID uuid.UUID)
	}{
		{
			name: "plan_revised", stage: "plan", startedCat: "plan_review_started",
			seedOldRound: func(fb *fakeBackend, runID uuid.UUID) { seedOldPlanRound(fb, runID, "") },
			seedFloor:    func(fb *fakeBackend, runID uuid.UUID) { seedRunPlanRevisedAudit(fb, runID) },
		},
		{
			name: "stage_fixup_triggered", stage: "implement", startedCat: "implement_review_started",
			seedOldRound: func(fb *fakeBackend, runID uuid.UUID) { seedOldImplementRound(fb, runID, "") },
			seedFloor:    func(fb *fakeBackend, runID uuid.UUID) { seedRunFixupTriggeredAudit(fb, runID) },
		},
		{
			name: "implement stage_retried", stage: "implement", startedCat: "implement_review_started",
			seedOldRound: func(fb *fakeBackend, runID uuid.UUID) { seedOldImplementRound(fb, runID, implStageID) },
			seedFloor: func(fb *fakeBackend, runID uuid.UUID) {
				seedStageRetriedAudit(fb, runID, categoryStageRetried, implStageID, "A")
			},
		},
		{
			name: "plan stage_retried", stage: "plan", startedCat: "plan_review_started",
			seedOldRound: func(fb *fakeBackend, runID uuid.UUID) { seedOldPlanRound(fb, runID, planStageID) },
			seedFloor: func(fb *fakeBackend, runID uuid.UUID) {
				seedStageRetriedAudit(fb, runID, categoryStageRetried, planStageID, "A")
			},
		},
		{
			name: "plan_revised with unreadable healthz", stage: "plan", startedCat: "plan_review_started",
			healthz503:   true,
			seedOldRound: func(fb *fakeBackend, runID uuid.UUID) { seedOldPlanRound(fb, runID, "") },
			seedFloor:    func(fb *fakeBackend, runID uuid.UUID) { seedRunPlanRevisedAudit(fb, runID) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			if tc.healthz503 {
				fb.healthzStatus = http.StatusServiceUnavailable
			} else {
				// The daemon serving now booted AFTER the old round was dispatched:
				// the restart that makes the superseded round look orphaned.
				fb.healthzProcessStart = strandBootB.Format(time.RFC3339Nano)
			}
			tc.seedOldRound(fb, runID)
			tc.seedFloor(fb, runID) // the re-open row; NO new *_review_started follows it
			r := newResolver(srv, nil)

			out := awaitReviewUntilNthStartedQuery(t, r, fb, runID, tc.stage, tc.startedCat, 4)
			if out.Status != "pending" {
				t.Fatalf("Status = %q, want pending (message %q)", out.Status, out.Message)
			}
			if out.Stranded {
				t.Error("Stranded = true for a re-opened stage with no new round")
			}
			if out.Undecidable {
				t.Errorf("Undecidable = true; a re-open window is a positive verdict, not an unreadable one: %q", out.Message)
			}
			if out.ConfiguredAgents != 0 || out.LandedTerminal != 0 {
				t.Errorf("landed/configured = %d/%d, want 0/0 (the superseded round must not be reported)",
					out.LandedTerminal, out.ConfiguredAgents)
			}
			if !strings.Contains(out.Message, "no new round") {
				t.Errorf("message does not say no new round has started: %q", out.Message)
			}
			if strings.Contains(out.Message, "fishhawk_reconcile_reviews") {
				t.Errorf("message prescribes reconcile for a round that does not exist: %q", out.Message)
			}
		})
	}
}

// seedOldPlanRound / seedOldImplementRound seed a SUPERSEDED, fully landed
// 3-reviewer round dispatched before the simulated restart (strandBootB).
func seedOldPlanRound(fb *fakeBackend, runID uuid.UUID, stageID string) {
	seedReviewStartedAuditAtForStage(fb, runID, "plan_review_started", 3, "advisory", strandDispatch, stageID)
	for i := 0; i < 3; i++ {
		seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	}
}

func seedOldImplementRound(fb *fakeBackend, runID uuid.UUID, stageID string) {
	seedReviewStartedAuditAtForStage(fb, runID, "implement_review_started", 3, "advisory", strandDispatch, stageID)
	for i := 0; i < 3; i++ {
		seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	}
}

// TestAwaitReview_ReviseAcrossRestart_PendingThenComplete is the issue's named
// scenario on the fake backend: a fully landed pre-boot round, a plan_revised,
// then (on later polls) the new round's started row and its three verdicts. One
// call must poll through BOTH pending phases and end 'complete' carrying only
// the new round's verdicts. Without the floor branch the first round-trip
// resolves 'stranded' and the call never reaches complete.
func TestAwaitReview_ReviseAcrossRestart_PendingThenComplete(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.healthzProcessStart = strandBootB.Format(time.RFC3339Nano)
	seedOldPlanRound(fb, runID, "")
	seedRunPlanRevisedAudit(fb, runID)

	var startedQueries atomic.Int64
	fb.reviewFlip = func(category string) {
		if category != "plan_review_started" {
			return
		}
		// The hook runs under fb.mu: append directly, never via seed*.
		switch startedQueries.Add(1) {
		case 3: // phase 2: the new round is dispatched AFTER the restart
			appendAuditEntryLocked(fb, runID, "plan_review_started",
				map[string]any{"configured_agents": 3, "authority": "advisory"}, strandBootB.Add(time.Minute))
		case 5: // phase 3: the new round's three verdicts land
			for _, v := range []string{"approve", "approve_with_concerns", "approve"} {
				appendAuditEntryLocked(fb, runID, "plan_reviewed",
					PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: v}, strandBootB.Add(2*time.Minute))
			}
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond
	r.strandProbeTTL = time.Nanosecond

	// Bounded, so a regression fails fast rather than waiting out 600s.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID: runID.String(), Stage: "plan", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "complete" {
		t.Fatalf("Status = %q, want complete (message %q)", out.Status, out.Message)
	}
	if len(out.Reviews) != 3 {
		t.Fatalf("Reviews = %+v, want exactly the 3 new-round verdicts", out.Reviews)
	}
	got := map[string]int{}
	for _, rv := range out.Reviews {
		got[rv.Verdict]++
	}
	if got["approve"] != 2 || got["approve_with_concerns"] != 1 || got["reject"] != 0 {
		t.Errorf("verdict counts = %v, want approve x2 + approve_with_concerns x1 and none of the superseded rejects", got)
	}
	if n := startedQueries.Load(); n < 5 {
		t.Errorf("started queries = %d, want >= 5: the wait must poll through both pending phases in ONE call", n)
	}
}

// TestAwaitReview_ReviseAcrossRestart_EndToEnd is the cross-boundary control for
// #4865: the REAL MCP api client over HTTP to the REAL server.Handler(), over
// REAL persisted Postgres audit rows, so real chained sequences and the real
// category filter decide the floor comparison. It would fail if real audit
// sequencing put a new round's started row at or below its plan_revised.
func TestAwaitReview_ReviseAcrossRestart_EndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)

	r0, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: runpkg.TriggerCLI,
		RunnerKind:    runpkg.RunnerKindLocal,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	planStage, err := runRepo.CreateStage(ctx, runpkg.CreateStageParams{
		RunID: r0.ID, Sequence: 0, Type: runpkg.StageTypePlan,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}

	// The daemon serving these requests booted AFTER the first round was
	// dispatched and landed.
	boot := time.Now().UTC()
	dispatched := boot.Add(-15 * time.Minute)
	appendE2EAudit(t, auditRepo, r0.ID, &planStage.ID, dispatched, "plan_review_started",
		map[string]any{"configured_agents": 2, "authority": "advisory"})
	for _, m := range []string{"claude-fable-5", "gpt-5.6-sol"} {
		appendE2EAudit(t, auditRepo, r0.ID, &planStage.ID, dispatched.Add(time.Minute), "plan_reviewed",
			map[string]any{"reviewer_kind": "agent", "reviewer_model": m, "authority": "advisory", "verdict": "reject"})
	}
	// The operator revises the plan: the superseded round is floored out and no
	// new round has started.
	appendE2EAudit(t, auditRepo, r0.ID, &planStage.ID, dispatched.Add(10*time.Minute), "plan_revised",
		map[string]any{})

	const bearer = "fhk_revise_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:runs", "read:runs"}, PlainText: bearer,
	}}
	srv := server.New(server.Config{
		RunRepo: runRepo, AuditRepo: auditRepo, APITokenRepo: tokRepo, ProcessStart: boot,
	})
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}
	r.reviewPollInterval = 10 * time.Millisecond

	// (a) Revised, no new round: pending with the no-new-round message.
	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{RunID: r0.ID.String(), Stage: "plan", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitReview (before the new round): %v", err)
	}
	if out.Status != "pending" || out.Stranded || out.Undecidable {
		t.Fatalf("before the new round: status %q stranded=%v undecidable=%v (message %q), want a plain pending",
			out.Status, out.Stranded, out.Undecidable, out.Message)
	}
	if !strings.Contains(out.Message, "no new round") || strings.Contains(out.Message, "fishhawk_reconcile_reviews") {
		t.Errorf("before the new round the message must say no new round started and not prescribe reconcile: %q", out.Message)
	}

	// (b) The new round is dispatched after the restart: still pending, now with
	// the boundary-verified timestamp-ordering wording.
	appendE2EAudit(t, auditRepo, r0.ID, &planStage.ID, boot.Add(time.Minute), "plan_review_started",
		map[string]any{"configured_agents": 2, "authority": "advisory"})
	_, out, err = r.awaitReview(ctx, nil, AwaitReviewInput{RunID: r0.ID.String(), Stage: "plan", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitReview (new round dispatched): %v", err)
	}
	if out.Status != "pending" || out.Stranded {
		t.Fatalf("new round dispatched: status %q stranded=%v (message %q), want pending", out.Status, out.Stranded, out.Message)
	}
	if !strings.Contains(out.Message, "verified only") || !strings.Contains(out.Message, "timestamp ordering") {
		t.Errorf("a dispatched, post-boot round should carry the verified timestamp-ordering wording: %q", out.Message)
	}

	// (c) The new round's verdicts land: complete, carrying ONLY those rows.
	for _, v := range []string{"approve", "approve_with_concerns"} {
		appendE2EAudit(t, auditRepo, r0.ID, &planStage.ID, boot.Add(2*time.Minute), "plan_reviewed",
			map[string]any{"reviewer_kind": "agent", "reviewer_model": "claude-fable-5", "authority": "advisory", "verdict": v})
	}
	_, out, err = r.awaitReview(ctx, nil, AwaitReviewInput{RunID: r0.ID.String(), Stage: "plan", TimeoutSeconds: 30})
	if err != nil {
		t.Fatalf("awaitReview (verdicts landed): %v", err)
	}
	if out.Status != "complete" {
		t.Fatalf("Status = %q, want complete (message %q)", out.Status, out.Message)
	}
	if len(out.Reviews) != 2 {
		t.Fatalf("Reviews = %+v, want exactly the 2 new-round rows", out.Reviews)
	}
	for _, rv := range out.Reviews {
		if rv.Verdict == "reject" {
			t.Errorf("a superseded round-1 reject leaked into the new round: %+v", out.Reviews)
		}
	}
}

// TestReviewRoundStrand_OrphanedLatestRoundStillStrands pins that the floor
// branch does not blunt the #2712 classification. The first three arms are the
// floor-present orphans: a NEW round dispatched above each re-open row, pre-boot,
// partially landed — a floor AND a higher started row, so the comparison falls
// through and the round is judged. The last three keep a floor from suppressing
// the strand where the existing rules void or scope it out (a category-D retry,
// a delivered-nothing recovered fix-up, a retry of a DIFFERENT stage); those
// have SinceSeq 0 and pin the floor-derivation rules the branch relies on.
func TestReviewRoundStrand_OrphanedLatestRoundStillStrands(t *testing.T) {
	implStageID := uuid.New().String()
	otherStageID := uuid.New().String()
	cases := []struct {
		name           string
		stage          string
		seed           func(fb *fakeBackend, runID uuid.UUID)
		wantLanded     int
		wantConfigured int
	}{
		{
			name: "new round above plan_revised", stage: "plan",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedOldPlanRound(fb, runID, "")
				seedRunPlanRevisedAudit(fb, runID)
				seedReviewStartedAuditAtForStage(fb, runID, "plan_review_started", 2, "advisory", strandDispatch, "")
				seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			},
			wantLanded: 1, wantConfigured: 2,
		},
		{
			name: "new round above a fix-up trigger", stage: "implement",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedOldImplementRound(fb, runID, "")
				seedRunFixupTriggeredAudit(fb, runID)
				seedReviewStartedAuditAtForStage(fb, runID, "implement_review_started", 2, "advisory", strandDispatch, "")
				seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			},
			wantLanded: 1, wantConfigured: 2,
		},
		{
			name: "new round above a retry", stage: "implement",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedOldImplementRound(fb, runID, implStageID)
				seedStageRetriedAudit(fb, runID, categoryStageRetried, implStageID, "A")
				seedReviewStartedAuditAtForStage(fb, runID, "implement_review_started", 2, "advisory", strandDispatch, implStageID)
				seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
			},
			wantLanded: 1, wantConfigured: 2,
		},
		{
			name: "category-D retry does not floor", stage: "implement",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAtForStage(fb, runID, "implement_review_started", 2, "advisory", strandDispatch, implStageID)
				seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
				seedStageRetriedAudit(fb, runID, categoryStageRetried, implStageID, "D")
			},
			wantLanded: 1, wantConfigured: 2,
		},
		{
			name: "delivered-nothing recovered fix-up does not floor", stage: "implement",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAtForStage(fb, runID, "implement_review_started", 2, "advisory", strandDispatch, "")
				seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
				seedRunFixupTriggeredAudit(fb, runID)
				dn := true
				seedRunFixupRecoveredAudit(fb, runID, "", &dn)
			},
			wantLanded: 1, wantConfigured: 2,
		},
		{
			name: "retry of a different stage does not floor", stage: "implement",
			seed: func(fb *fakeBackend, runID uuid.UUID) {
				seedReviewStartedAuditAtForStage(fb, runID, "implement_review_started", 2, "advisory", strandDispatch, implStageID)
				seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
				seedStageRetriedAudit(fb, runID, categoryStageRetried, otherStageID, "A")
			},
			wantLanded: 1, wantConfigured: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			fb.healthzProcessStart = strandBootB.Format(time.RFC3339Nano)
			tc.seed(fb, runID)

			r := newResolver(srv, nil)
			got, err := r.reviewRoundStrand(context.Background(), runID, tc.stage,
				r.probeHealthBoundary(context.Background(), time.Now()))
			if err != nil {
				t.Fatalf("reviewRoundStrand: %v", err)
			}
			if !got.Stranded || got.AwaitingRedispatch {
				t.Fatalf("Stranded = %v / AwaitingRedispatch = %v, want a genuine strand (reason %q)",
					got.Stranded, got.AwaitingRedispatch, got.Reason)
			}
			if got.LandedTerminal != tc.wantLanded || got.ConfiguredAgents != tc.wantConfigured {
				t.Errorf("landed/configured = %d/%d, want %d/%d (the round being judged)",
					got.LandedTerminal, got.ConfiguredAgents, tc.wantLanded, tc.wantConfigured)
			}
		})
	}
}

// TestAwaitReview_RevisedRoundOrphaned_ResolvesStranded is the original
// report's "judge the LATEST round" expectation at the await surface: a revised
// plan whose NEW round was itself orphaned by a restart resolves 'stranded', and
// the message cites the NEW round's dispatch time, not the superseded one's.
func TestAwaitReview_RevisedRoundOrphaned_ResolvesStranded(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	fb.healthzProcessStart = strandBootB.Format(time.RFC3339Nano)
	oldDispatch := strandBootA.Add(2 * time.Minute)
	newDispatch := strandDispatch
	seedReviewStartedAuditAtForStage(fb, runID, "plan_review_started", 2, "advisory", oldDispatch, "")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "reject"})
	seedRunPlanRevisedAudit(fb, runID)
	seedReviewStartedAuditAtForStage(fb, runID, "plan_review_started", 2, "advisory", newDispatch, "")
	seedPlanReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", ReviewerModel: "claude-fable-5", Authority: "advisory", Verdict: "approve"})

	r := newResolver(srv, nil)
	r.reviewPollInterval = 10 * time.Millisecond
	// A bounded context, so a regression that stops this resolving 'stranded'
	// fails in seconds instead of waiting out the 600s request timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, out, err := r.awaitReview(ctx, nil, AwaitReviewInput{
		RunID: runID.String(), Stage: "plan", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitReview: %v", err)
	}
	if out.Status != "stranded" || !out.Stranded {
		t.Fatalf("Status = %q / Stranded = %v, want stranded (message %q)", out.Status, out.Stranded, out.Message)
	}
	if out.LandedTerminal != 1 || out.ConfiguredAgents != 2 {
		t.Errorf("landed/configured = %d/%d, want the NEW round's 1/2", out.LandedTerminal, out.ConfiguredAgents)
	}
	if want := newDispatch.UTC().Format(time.RFC3339); !strings.Contains(out.Message, want) {
		t.Errorf("stranded message does not cite the new round's dispatch %s: %q", want, out.Message)
	}
	if stale := oldDispatch.UTC().Format(time.RFC3339); strings.Contains(out.Message, stale) {
		t.Errorf("stranded message cites the SUPERSEDED round's dispatch %s: %q", stale, out.Message)
	}
}

// TestReviewRoundStrandFrom_FloorBoundary is the pure table over the floor
// comparison: a started row AT or BELOW the floor is awaiting-redispatch, one
// row above it is judged normally, and a zero floor never suppresses a verdict
// (the SinceSeq > 0 guard — a zero-sequence, zero-floor row would otherwise
// satisfy 0 <= 0).
func TestReviewRoundStrandFrom_FloorBoundary(t *testing.T) {
	boot := strandBootB
	preBoot := strandDispatch
	postBoot := boot.Add(time.Minute)
	cases := []struct {
		name         string
		sinceSeq     int64
		sequence     int64
		ts           time.Time
		wantAwaiting bool
		wantStranded bool
		wantReason   string
	}{
		{name: "sequence equals the floor", sinceSeq: 10, sequence: 10, ts: preBoot, wantAwaiting: true},
		{name: "sequence below the floor", sinceSeq: 10, sequence: 7, ts: preBoot, wantAwaiting: true},
		{name: "sequence one above the floor, pre-boot", sinceSeq: 10, sequence: 11, ts: preBoot, wantStranded: true},
		{name: "sequence one above the floor, post-boot", sinceSeq: 10, sequence: 11, ts: postBoot, wantReason: "postdates"},
		{name: "zero floor, zero sequence", sinceSeq: 0, sequence: 0, ts: postBoot, wantReason: "postdates"},
		{name: "zero floor, zero sequence, pre-boot", sinceSeq: 0, sequence: 0, ts: preBoot, wantStranded: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reviewRoundStrandFrom(reviewRound{
				SinceSeq: tc.sinceSeq,
				Started: startedRound{
					Exists: true, ConfiguredAgents: 3, Timestamp: tc.ts, Sequence: tc.sequence,
				},
			}, healthBoundary{OK: true, ProcessStart: boot})
			if got.AwaitingRedispatch != tc.wantAwaiting {
				t.Errorf("AwaitingRedispatch = %v, want %v (reason %q)", got.AwaitingRedispatch, tc.wantAwaiting, got.Reason)
			}
			if got.Stranded != tc.wantStranded {
				t.Errorf("Stranded = %v, want %v (reason %q)", got.Stranded, tc.wantStranded, got.Reason)
			}
			if got.Undecidable {
				t.Errorf("Undecidable = true: %q", got.Reason)
			}
			if tc.wantAwaiting {
				if got.ConfiguredAgents != 0 || got.LandedTerminal != 0 || !got.StartedAt.IsZero() || !got.DaemonProcessStart.IsZero() {
					t.Errorf("an awaiting-redispatch verdict must not carry the superseded round's fields: %+v", got)
				}
			}
			if tc.wantReason != "" && !strings.Contains(got.Reason, tc.wantReason) {
				t.Errorf("reason = %q, want it to contain %q", got.Reason, tc.wantReason)
			}
		})
	}
}

// TestAwaitPendingTimeoutOutput_AwaitingRedispatchWording pins the COMPLETE
// message the awaiting-redispatch branch emits. It claims no liveness and does
// not name fishhawk_reconcile_reviews: there is no round to wait on and no
// orphaned round for reconcile to settle. Acceptance cannot drive this wording
// (it needs a re-opened stage across a restart), so this exact-string pin is the
// control.
func TestAwaitPendingTimeoutOutput_AwaitingRedispatchWording(t *testing.T) {
	r := &runResolver{}
	out := r.awaitPendingTimeoutOutput("plan", 360, time.Now(), "", false, 600, &reviewStrand{
		AwaitingRedispatch: true,
		Reason:             "the stage was re-opened after its latest review dispatch and no new round has started yet",
	})
	for _, forbidden := range []string{"still running", "is running", "are running", "genuinely", "fishhawk_reconcile_reviews"} {
		if strings.Contains(out.Message, forbidden) {
			t.Errorf("awaiting-redispatch message contains %q: %q", forbidden, out.Message)
		}
	}
	const wantExact = "plan review still pending after 360s — the stage was re-opened (a plan revise, fix-up or retry) after " +
		"its latest review dispatch and no new round has started yet, so no reviewer exists to wait on. The next round " +
		"starts when the re-opened stage produces its new plan or diff; check that stage in fishhawk_get_run_status if " +
		"this persists. The wait holds nothing: re-call fishhawk_await_review to resume it, or poll " +
		"fishhawk_get_run_status every 15s (the authoritative path)."
	if out.Message != wantExact {
		t.Errorf("awaiting-redispatch message is not the exact pinned message\nwant: %q\ngot:  %q", wantExact, out.Message)
	}
	if out.Status != "pending" || out.Undecidable || out.Stranded {
		t.Errorf("status %q undecidable=%v stranded=%v, want a plain pending", out.Status, out.Undecidable, out.Stranded)
	}
	if out.ConfiguredAgents != 0 || out.LandedTerminal != 0 {
		t.Errorf("landed/configured = %d/%d, want 0/0", out.LandedTerminal, out.ConfiguredAgents)
	}
}

// --- #4391 supersession arm of the live fix-up floor ---

// seedRunAuditRow appends one run audit entry of category on stageID (empty =
// no stage) after every previously seeded entry and returns its sequence.
func seedRunAuditRow(fb *fakeBackend, runID uuid.UUID, category, stageID string, payload map[string]any) int64 {
	var sid *string
	if stageID != "" {
		sid = &stageID
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	seq := int64(len(fb.perRunAuditByRun[runID]) + 1)
	fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{
		ID: uuid.New().String(), Sequence: seq, RunID: runID.String(), StageID: sid, Category: category, Payload: payload,
	})
	return seq
}

// TestLatestImplementFixupSeq_Supersession (R6): a CONFIRMED
// stage_fixup_superseded marker (a conversion trigger naming its fix-up
// trigger follows it) voids that trigger, so the floor falls to the previous
// live trigger; an inert marker followed by a dispatch or a push never voids;
// and a failing marker or conversion read leaves every trigger live with NO
// error. MECHANISM (CF): dropping confirmation (voiding on every marker)
// voids the inert rows' trigger, and their floor drops below T; returning the
// marker read error turns the read-error rows into an error.
func TestLatestImplementFixupSeq_Supersession(t *testing.T) {
	const stage = "11111111-1111-1111-1111-111111111111"
	marker := func(tSeq int64) map[string]any {
		return map[string]any{"trigger_sequence": tSeq, "superseded_by": "merge_candidate_verify_rerun"}
	}
	cases := []struct {
		name     string
		seed     func(fb *fakeBackend, runID uuid.UUID, tSeq int64)
		failRead string
		wantPrev bool // floor falls to the previous trigger (T voided)
	}{
		{"confirmed voids T", func(fb *fakeBackend, runID uuid.UUID, tSeq int64) {
			seedRunAuditRow(fb, runID, categoryStageFixupSuperseded, stage, marker(tSeq))
			seedRunAuditRow(fb, runID, categoryStageMergeCandidateVerifyTriggered, stage, map[string]any{"supersedes_fixup_trigger_sequence": tSeq})
		}, "", true},
		{"inert then dispatch keeps T", func(fb *fakeBackend, runID uuid.UUID, tSeq int64) {
			seedRunAuditRow(fb, runID, categoryStageFixupSuperseded, stage, marker(tSeq))
			seedRunAuditRow(fb, runID, "stage_concurrency_admitted", stage, map[string]any{"group": "local-implement:h1"})
		}, "", false},
		{"inert then push keeps T", func(fb *fakeBackend, runID uuid.UUID, tSeq int64) {
			seedRunAuditRow(fb, runID, categoryStageFixupSuperseded, stage, marker(tSeq))
			seedRunAuditRow(fb, runID, categoryFixupPushed, stage, map[string]any{"head_sha": "abc"})
		}, "", false},
		{"marker read error keeps T", func(fb *fakeBackend, runID uuid.UUID, tSeq int64) {
			seedRunAuditRow(fb, runID, categoryStageFixupSuperseded, stage, marker(tSeq))
			seedRunAuditRow(fb, runID, categoryStageMergeCandidateVerifyTriggered, stage, map[string]any{"supersedes_fixup_trigger_sequence": tSeq})
		}, categoryStageFixupSuperseded, false},
		{"conversion read error keeps T", func(fb *fakeBackend, runID uuid.UUID, tSeq int64) {
			seedRunAuditRow(fb, runID, categoryStageFixupSuperseded, stage, marker(tSeq))
			seedRunAuditRow(fb, runID, categoryStageMergeCandidateVerifyTriggered, stage, map[string]any{"supersedes_fixup_trigger_sequence": tSeq})
		}, categoryStageMergeCandidateVerifyTriggered, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			prev := seedRunAuditRow(fb, runID, categoryStageFixupTriggered, stage, map[string]any{})
			tSeq := seedRunAuditRow(fb, runID, categoryStageFixupTriggered, stage, map[string]any{"delegated": "merge_candidate_verify_failed"})
			tc.seed(fb, runID, tSeq)
			if tc.failRead != "" {
				fb.reviewFlip = func(category string) {
					if category == tc.failRead {
						fb.perRunAuditStatus = http.StatusInternalServerError
						return
					}
					fb.perRunAuditStatus = http.StatusOK
				}
			}
			r := newResolver(srv, nil)

			got, err := r.latestImplementFixupSeq(context.Background(), runID)
			if err != nil {
				t.Fatalf("latestImplementFixupSeq errored: %v (the supersession reads are best-effort)", err)
			}
			want := tSeq
			if tc.wantPrev {
				want = prev
			}
			if got != want {
				t.Errorf("floor = %d, want %d (previous trigger %d, T %d)", got, want, prev, tSeq)
			}
		})
	}
}

// TestReviewStatusFor_Implement_CompleteAfterConfirmedSupersession (R6): the
// round-1 verdicts resurface once a confirmed supersession voids the D6
// trigger's floor, so the status reads complete with the prior round's
// verdicts. MECHANISM (CF): deleting the supersessionFloorEntries call leaves
// T as the floor and the status reads pending.
func TestReviewStatusFor_Implement_CompleteAfterConfirmedSupersession(t *testing.T) {
	const stage = "22222222-2222-2222-2222-222222222222"
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedReviewStartedAudit(fb, runID, "implement_review_started", 2, "advisory")
	seedImplementReviewAudit(fb, runID, withConcerns(2))
	seedImplementReviewAudit(fb, runID, PlanReview{ReviewerKind: "agent", Authority: "advisory", Verdict: "approve"})
	tSeq := seedRunAuditRow(fb, runID, categoryStageFixupTriggered, stage, map[string]any{"delegated": "merge_candidate_verify_failed"})
	seedRunAuditRow(fb, runID, categoryStageFixupSuperseded, stage, map[string]any{"trigger_sequence": tSeq})
	seedRunAuditRow(fb, runID, categoryStageMergeCandidateVerifyTriggered, stage, map[string]any{"supersedes_fixup_trigger_sequence": tSeq})
	r := newResolver(srv, nil)

	st, err := r.reviewStatusFor(context.Background(), runID, "implement")
	if err != nil {
		t.Fatalf("reviewStatusFor: %v", err)
	}
	if st.Status != "complete" || len(st.Reviews) != 2 {
		t.Errorf("status = %q with %d reviews, want complete with the 2 round-1 verdicts", st.Status, len(st.Reviews))
	}
}

// TestAwaitReviewDescribesFailedReviewIsNotAVerdict is the DONE-MEANS pin for
// #4745 R18 as refined by binding condition W1 on the SERVED surfaces: a failed
// review is not a verdict, its reason is the reviewer's own error text (no quota
// label is promised, W5d), and fishhawk_rerun_review is offered ONLY with its
// real eligibility (implement round, advisory authority, zero verdicts) — never
// for a failed plan review or a gating / partly-succeeded round.
func TestAwaitReviewDescribesFailedReviewIsNotAVerdict(t *testing.T) {
	desc := fixupGuidanceDescription(t, fixupGuidanceTools(t), "fishhawk_await_review")
	for _, anchor := range []string{
		"a failed review is not a verdict",
		"never count it as an approve or a reject",
		"read the failure reason to learn which",
		"with no separate provider or quota label",
		"take the legal next step from fishhawk_get_run_status next_actions rather than a blanket rerun",
	} {
		if !strings.Contains(desc, anchor) {
			t.Errorf("R18: fishhawk_await_review description lacks %q:\n%s", anchor, desc)
		}
	}

	// W1: rerun_review is named exactly once, inside its eligibility bullet.
	if n := strings.Count(desc, "rerun_review"); n != 1 {
		t.Errorf("W1: fishhawk_await_review names rerun_review %d times, want exactly 1 (its eligibility bullet):\n%s", n, desc)
	}
	rerun := fixupGuidanceSlice(t, desc, "fishhawk_rerun_review is eligible only", "a failed plan review")
	for _, want := range []string{"implement review round", "advisory authority", "zero verdicts"} {
		if !strings.Contains(rerun, want) {
			t.Errorf("W1: the rerun_review bullet does not state its eligibility %q:\n%s", want, rerun)
		}
	}
	plan := fixupGuidanceSlice(t, desc, "a failed plan review", "a gating review")
	if !strings.Contains(plan, "fishhawk_revise_plan") || !strings.Contains(plan, "fishhawk_approve_plan") {
		t.Errorf("W1: the failed-plan-review bullet does not route to revise_plan / the approve-or-reject decision:\n%s", plan)
	}
	gating := fixupGuidanceSlice(t, desc, "a gating review, or a round where some reviewers succeeded", "a \"confirmed\" concern resolution")
	if !strings.Contains(gating, "next_actions") {
		t.Errorf("W1: the gating / partial-round bullet does not name next_actions:\n%s", gating)
	}
	for name, span := range map[string]string{"plan": plan, "gating": gating} {
		if strings.Contains(span, "rerun_review") {
			t.Errorf("W1: the %s failure bullet offers rerun_review:\n%s", name, span)
		}
	}
	reviewFilingAssertRepoAgnostic(t, "fishhawk_await_review failed-review guidance",
		fixupGuidanceSlice(t, desc, "a failed review is not a verdict", "a \"confirmed\" concern resolution"))

	// The ReviewStatus.Status tag carries the same rule, read from the SERVED
	// fishhawk_get_run_status outputSchema (both review_status blocks), not
	// inferred from the Go type.
	tools := fixupGuidanceTools(t)
	for _, block := range []string{"plan_review_status", "implement_review_status"} {
		status := fixupGuidanceFlatten(reviewFilingServedSchemaDescription(t, tools, "fishhawk_get_run_status", true, block, "status"))
		for _, anchor := range []string{
			"is not a verdict",
			"never counts as an approve or a reject",
			"read the failure reason",
			"with no separate provider or quota label",
			"fishhawk_rerun_review applies only to an implement round of advisory authority that recorded zero verdicts",
			"otherwise take the legal next step from next_actions",
		} {
			if !strings.Contains(status, anchor) {
				t.Errorf("R18: served fishhawk_get_run_status %s.status schema lacks %q:\n%s", block, anchor, status)
			}
		}
		reviewFilingAssertRepoAgnostic(t, "fishhawk_get_run_status "+block+".status schema", status)
	}
}

func TestAwaitReview_CampaignAmendmentMidPoll(t *testing.T) {
	withAmendment(t, "review", campaignMidPoll)
}

func TestAwaitReview_AmendmentRearm(t *testing.T) {
	withAmendment(t, "review", amendmentRearm)
}

func TestAwaitReview_AmendmentPrecedence(t *testing.T) {
	for _, mode := range []string{"complete", "failed", "skipped", "none", "stranded", "campaign", "workspace", "extra_error", "extra_late"} {
		t.Run(mode, func(t *testing.T) {
			withAmendment(t, "review", func(f *amendmentFixture) { amendmentPrecedence(f, mode) })
		})
	}
}

func TestAwaitReview_AmendmentNestedTimeout(t *testing.T) {
	withAmendment(t, "review", func(f *amendmentFixture) { nestedAmendment(f, false, "stall") })
}
