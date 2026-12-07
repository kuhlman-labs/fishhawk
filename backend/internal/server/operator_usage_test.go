package server

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func postUsage(s *Server, runID string, id Identity, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID+"/external-usage", strings.NewReader(body))
	r.SetPathValue("run_id", runID)
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleReportOperatorUsage(w, r)
	return w
}

func TestOperatorUsageAdoptionDeclaration(t *testing.T) {
	for _, tc := range []struct {
		id, declaration string
		want            bool
	}{
		{"routine_change", routineChangeReviewSpec, true},
		{"feature_change", featureChangeReviewSpec, false},
		{"missing", routineChangeReviewSpec, false},
		{"missing", "", false},
		{"routine_change", strings.Replace(routineChangeReviewSpec, "inputs:", "produces:\n          - artifact: pull_request\n        inputs:", 1), false},
		{"routine_change", strings.Replace(routineChangeReviewSpec, "human: true", "agent: claude-code", 1), false},
	} {
		if got := adoptsExternalPR(&run.Run{WorkflowID: tc.id, WorkflowSpec: []byte(tc.declaration)}); got != tc.want {
			t.Errorf("declaration %s: got %t want %t", tc.declaration, got, tc.want)
		}
	}
}

func TestOperatorUsageAuthorization(t *testing.T) {
	s := New(Config{})
	for _, tc := range []struct {
		id     Identity
		status int
		code   string
	}{
		{Identity{}, 401, "authentication_required"},
		{Identity{Subject: "operator", TokenID: "read"}, 403, "insufficient_scope"},
		{Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "test", Scopes: []string{"write:runs"}}, 403, "run_token_forbidden"},
		{observeWriteRunsBearer(), 503, "operator_usage_unconfigured"},
	} {
		w := postUsage(s, uuid.NewString(), tc.id, "{}")
		assertObserveRefusal(t, w, tc.status, tc.code)
	}
	// Reach the mounted route through authentication middleware.
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v0/runs/"+uuid.NewString()+"/external-usage", nil))
	assertObserveRefusal(t, w, 401, "authentication_required")
}

func TestOperatorUsageAttribution(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	af := &costAuditFake{mergedByRun: map[uuid.UUID][]*audit.Entry{}}
	s := New(Config{RunRepo: repo, AuditRepo: af})
	makeRun := func(workflow, declaration string) *run.Run {
		t.Helper()
		rn, err := repo.CreateRun(ctx, run.CreateRunParams{Repo: "acme/widgets", WorkflowID: workflow, WorkflowSpec: []byte(declaration), WorkflowSHA: "base", TriggerSource: run.TriggerCLI})
		if err != nil {
			t.Fatal(err)
		}
		return rn
	}
	rn := makeRun("routine_change", routineChangeReviewSpec)
	other := makeRun("routine_change", routineChangeReviewSpec)
	planned := makeRun("feature_change", featureChangeReviewSpec)
	operator := observeWriteRunsBearer()
	const priced = `{"model":"gpt-6.2-sol","turn_id":"session/1","input_tokens":1000000,"cache_read_input_tokens":1000000,"output_tokens":1000000}`
	const unpriced = `{"model":"unpriced-example","turn_id":"session/2","output_tokens":12}`
	check := func(runID string, body string, status int, code string) {
		t.Helper()
		w := postUsage(s, runID, operator, body)
		if w.Code != status || !strings.Contains(w.Body.String(), code) {
			t.Fatalf("status %d body %s, want %d %s", w.Code, w.Body.String(), status, code)
		}
	}
	check("invalid", priced, 400, "validation_failed")
	check(uuid.NewString(), priced, 404, "run_not_found")
	check(planned.ID.String(), priced, 409, "external_usage_requires_pr_adoption")
	for _, body := range []string{"", "null", "{}", "{} {}", strings.Replace(priced, "1000000", "-1", 1),
		strings.Replace(priced, "1000000", "999999999999", 1), strings.Replace(priced, "session/1", " ", 1),
		strings.Replace(priced, "input_tokens", "bogus", 1), `{"model":"x","turn_id":"y"}`} {
		check(rn.ID.String(), body, 400, "validation_failed")
	}
	// Backfill the unknown-model turn after the run has ended.
	if _, err := pool.Exec(ctx, `UPDATE runs SET state='succeeded' WHERE id=$1`, other.ID); err != nil {
		t.Fatal(err)
	}
	check(other.ID.String(), unpriced, 204, "")
	summary, err := s.runCostSummary(ctx, other.ID, other)
	if err != nil || summary == nil || summary.OperatorReported == nil || summary.OperatorReported.EstimatedUSD != nil || summary.OperatorReported.UnpricedTurns != 1 {
		t.Fatalf("unpriced summary %+v, %v", summary, err)
	}
	summary, err = s.runCostSummary(ctx, rn.ID, rn)
	if err != nil || summary != nil {
		t.Fatalf("unreported summary %+v, %v", summary, err)
	}
	// Identical, concurrent retries must converge on a single billable turn.
	results := make(chan int, 8)
	for range cap(results) {
		go func() { results <- postUsage(s, rn.ID.String(), operator, priced).Code }()
	}
	for range cap(results) {
		if status := <-results; status != 204 {
			t.Fatalf("concurrent report: %d", status)
		}
	}
	check(other.ID.String(), priced, 409, "external_usage_conflict")
	check(rn.ID.String(), strings.Replace(priced, "1000000", "1", 1), 409, "external_usage_conflict")
	const pr = "https://github.com/acme/widgets/pull/123"
	for _, r := range []*run.Run{rn, other} {
		if _, err := repo.SetRunPullRequestURL(ctx, r.ID, pr); err != nil {
			t.Fatal(err)
		}
	}
	af.mergedByRun[rn.ID] = []*audit.Entry{{Category: CategoryPRMerged}}
	rn, err = repo.GetRun(ctx, rn.ID)
	if err != nil || rn.CostUSDTotal != 0 {
		t.Fatalf("runner spend changed: %+v %v", rn, err)
	}
	summary, err = s.runCostSummary(ctx, rn.ID, rn)
	if err != nil {
		t.Fatal(err)
	}
	if summary == nil || summary.OperatorReported == nil || summary.OperatorReported.Turns != 1 || summary.OperatorReported.UnpricedTurns != 0 ||
		len(summary.Stages) != 1 || summary.Stages[0].Source != "operator_reported" || math.Abs(summary.TotalCostUSD-12.1) > 1e-7 {
		t.Fatalf("run estimate %+v", summary)
	}
	merged := summary.MergedPR
	if merged == nil || merged.OperatorReported == nil || merged.RunCount != 2 || merged.OperatorReported.Turns != 2 || merged.OperatorReported.UnpricedTurns != 1 ||
		merged.CostPerMergedPRUSD != summary.TotalCostUSD {
		t.Fatalf("merged estimate %+v", merged)
	}
	var subject, model, date string
	if err := pool.QueryRow(ctx, `SELECT reported_by, usage->>'model', pricing_as_of FROM operator_model_usage WHERE run_id=$1`, rn.ID).Scan(&subject, &model, &date); err != nil || subject != operator.Subject || model != "gpt-6.2-sol" || date == "" {
		t.Fatalf("first report %q %q %q: %v", subject, model, date, err)
	}
}
