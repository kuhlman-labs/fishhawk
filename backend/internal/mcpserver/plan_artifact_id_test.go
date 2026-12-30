package mcpserver

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPlanDecision_CarriesTheShownPlan(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()
	stageID := seedPlanStage(fb, runID)
	withFakeGh(t, "kuhlman-labs")
	art := seedPlanArtifact(fb, stageID, samplePlanContent(), time.Hour)

	_, got, err := r.getPlan(context.Background(), nil, GetPlanInput{RunID: runID.String()})
	if err != nil || got.PlanArtifactID != art.ID {
		t.Fatalf("get_plan id = %q, err %v, want %s", got.PlanArtifactID, err, art.ID)
	}
	// A plan stored after the read must not change what the decision names.
	seedPlanArtifact(fb, stageID, samplePlanContent(), 0)

	approve := func(id string) error {
		_, _, err := r.approvePlan(context.Background(), nil, ApprovePlanInput{RunID: runID.String(), PlanArtifactID: id})
		return err
	}
	reject := func(id string) error {
		_, _, err := r.rejectPlan(context.Background(), nil, RejectPlanInput{RunID: runID.String(), PlanArtifactID: id})
		return err
	}
	for name, decide := range map[string]func(string) error{"approve": approve, "reject": reject} {
		for _, id := range []string{art.ID, ""} {
			if err := decide(id); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if fb.approvalsBody.Decision != name || fb.approvalsBody.PlanArtifactID != id {
				t.Errorf("%s sent %q with id %q, want id %q", name, fb.approvalsBody.Decision, fb.approvalsBody.PlanArtifactID, id)
			}
		}
		for _, tc := range []struct {
			status     int
			body, want string
		}{
			{http.StatusConflict, `{"error":{"code":"plan_changed","message":"m"}}`, "Read the newest plan"},
			{http.StatusConflict, `{"error":{"code":"plan_artifact_id_required","message":"m"}}`, "pass the plan_artifact_id"},
			{http.StatusBadRequest, `{"error":{"code":"validation_failed","message":"m","details":{"error":"json: unknown field \"plan_artifact_id\""}}}`, "older than plan_artifact_id"},
		} {
			fb.approvalsStatus, fb.approvalsErrBody = tc.status, tc.body
			before := fb.approvalsCalledByID[stageID]
			err := decide(art.ID)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Nothing was recorded") {
				t.Errorf("%s: error = %v, want %q", name, err, tc.want)
			}
			if n := fb.approvalsCalledByID[stageID] - before; n != 1 {
				t.Errorf("%s: %d requests, want 1: a refused decision is never sent again", name, n)
			}
		}
		fb.approvalsStatus, fb.approvalsErrBody = http.StatusOK, ""
	}
}

// A review of the earlier plan that ends after its replacement was stored is
// neither counted nor shown as a review of the replacement.
func TestReviewStatus_CountsTheShownPlanOnly(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()
	stageID := seedPlanStage(fb, runID)
	b := seedPlanArtifact(fb, stageID, samplePlanContent(), time.Hour).ID
	row := func(category string, payload map[string]any) {
		fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], AuditEntry{ID: uuid.NewString(),
			Sequence: int64(len(fb.perRunAuditByRun[runID]) + 1), RunID: runID.String(), Category: category, Payload: payload})
	}
	row("plan_review_started", map[string]any{"configured_agents": 3, "plan_artifact_id": b})
	for _, late := range []string{"plan_reviewed", "plan_review_failed", "plan_review_skipped"} {
		row(late, map[string]any{"verdict": "reject", "plan_artifact_id": uuid.NewString()})
	}
	check := func(status string, reviews int) {
		t.Helper()
		st, err := r.reviewStatusFor(t.Context(), runID, "plan")
		if err != nil || st.Status != status {
			t.Fatalf("status = %+v, %v; want %s", st, err, status)
		}
		_, got, err := r.getPlan(t.Context(), nil, GetPlanInput{RunID: runID.String()})
		if err != nil || len(got.Reviews) != reviews {
			t.Fatalf("get_plan reviews = %+v, %v; want %d", got.Reviews, err, reviews)
		}
	}
	check("pending", 0)
	row("plan_reviewed", map[string]any{"verdict": "approve", "plan_artifact_id": b})
	row("plan_review_skipped", map[string]any{"plan_artifact_id": b})
	check("pending", 2)
	row("plan_reviewed", map[string]any{"verdict": "approve"}) // from an older server
	check("complete", 3)
}

// The start row of the newest plan's round was lost. The round before the
// revision must not hide the reviews that did land.
func TestReviewStatus_LostStartAfterARevision(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()
	b := seedPlanArtifact(fb, seedPlanStage(fb, runID), samplePlanContent(), time.Hour).ID
	for i, e := range []AuditEntry{
		{Category: "plan_review_started", Payload: map[string]any{"configured_agents": 1, "plan_artifact_id": uuid.NewString()}},
		{Category: "plan_revised", Payload: map[string]any{}},
		{Category: "plan_reviewed", Payload: map[string]any{"verdict": "approve", "plan_artifact_id": b}},
	} {
		e.ID, e.Sequence, e.RunID = uuid.NewString(), int64(i+1), runID.String()
		fb.perRunAuditByRun[runID] = append(fb.perRunAuditByRun[runID], e)
	}
	if st, err := r.reviewStatusFor(t.Context(), runID, "plan"); err != nil || st.Status != "complete" {
		t.Fatalf("status = %+v, %v; want complete", st, err)
	}
}
