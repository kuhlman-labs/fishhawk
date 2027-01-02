package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func TestImplementCalibrationP95_PostgresStageReads(t *testing.T) {
	const wf = "feature_change"
	ctx := t.Context()
	counter := &workQueryCounter{}
	pool := newFilingTestPool(t, pgtest.NewURL(t), counter)
	rr := run.NewPostgresRepository(pool)
	au, err := decisionindex.NewIndexingRepository(audit.NewPostgresRepository(pool), decisionindex.NewStore(pool), decisionindex.NewPoolResolver(pool), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{RunRepo: rr, AuditRepo: au})
	now := time.Now()
	s.nowFunc = func() time.Time { return now }
	newRun := func(name string) uuid.UUID {
		t.Helper()
		r, err := rr.CreateRun(ctx, run.CreateRunParams{Repo: "acme/widget", WorkflowID: name, WorkflowSHA: "abc", TriggerSource: run.TriggerCLI, WorkflowSpec: p95Spec(name)})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	a, b, foreign := newRun(wf), newRun(wf), newRun("other")
	st, err := rr.CreateStage(ctx, run.CreateStageParams{RunID: a, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	seed := func(id uuid.UUID, category, stage, outcome string, minutes int, predicted string) {
		t.Helper()
		payload := fmt.Sprintf(`{"stage_type":%q,"actual_minutes":%d,"outcome":%q,"predicted_minutes":%s}`, stage, minutes, outcome, predicted)
		kind := audit.ActorSystem
		if _, err := au.AppendChained(ctx, audit.ChainAppendParams{RunID: id, Timestamp: now, Category: category, ActorKind: &kind, Payload: []byte(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(samples int) {
		t.Helper()
		for _, want := range []int64{2, 0} {
			before := counter.n.Load()
			p95, ok := s.implementCalibrationP95(ctx, wf)
			delta := counter.n.Load() - before
			if delta != want || !ok || p95 != 26 {
				t.Fatalf("%d samples: p95=%v,%v queries=%d, want 26,true and %d", samples, p95, ok, delta, want)
			}
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v0/calibration?workflow_id="+wf, nil))
		var res calibrationResult
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Samples != samples || res.ActualP95Minutes != 26 {
			t.Fatalf("calibration status=%d body=%s", w.Code, w.Body.String())
		}
		for _, path := range p95StagePaths(a, st.ID) {
			requireStageP95(t, readStageP95(ctx, s, path), 2340)
		}
	}
	seed(a, "runtime_observed", "implement", "succeeded", 26, "10")
	check(1)

	// Rank 950 is the sole 26. Dropping failures or admitting even one
	// distractor moves it. Repeated observations must retain their weight.
	for i := range 949 {
		seed([]uuid.UUID{a, b}[i%2], "runtime_observed", "implement", "succeeded", 12, "10")
	}
	for range 50 {
		seed(b, "runtime_observed", "implement", "failed", 34, "10")
		seed(foreign, "runtime_observed", "implement", "succeeded", 90, "10")
		seed(a, "other_category", "implement", "succeeded", 90, "10")
		seed(a, "runtime_observed", "plan", "succeeded", 90, "10")
		seed(a, "runtime_observed", "implement", "succeeded", 90, `"wrong type"`)
	}
	now = now.Add(implementP95CacheTTL + time.Second)
	check(1000)
}
