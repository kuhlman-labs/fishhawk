package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// calibrationAuditFake is an audit.Repository for calibration tests.
// ListAll and AppendChained are the only methods exercised here.
type calibrationAuditFake struct {
	mu      sync.Mutex
	entries []*audit.Entry

	// listAllCalls counts ListAll invocations so cache tests can assert
	// a hit skips the scan. listAllErr, when set, fails ListAll so the
	// error-not-cached path is reachable.
	listAllCalls int
	listAllErr   error
}

func (f *calibrationAuditFake) Append(_ context.Context, _ audit.AppendParams) (*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	rid := p.RunID
	e := &audit.Entry{
		ID:        uuid.New(),
		RunID:     &rid,
		Timestamp: p.Timestamp,
		Category:  p.Category,
		Payload:   p.Payload,
	}
	f.entries = append(f.entries, e)
	return e, nil
}
func (f *calibrationAuditFake) AppendGlobalChained(_ context.Context, _ audit.GlobalChainAppendParams) (*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) Get(_ context.Context, _ uuid.UUID) (*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) ListForRun(_ context.Context, _ uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) ListGlobal(_ context.Context) ([]*audit.Entry, error) {
	return nil, nil
}

func (f *calibrationAuditFake) ListGlobalByAccount(_ context.Context, _ *uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) LastForRun(_ context.Context, _ uuid.UUID) (*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) ListForRunByCategory(_ context.Context, _ uuid.UUID, _ string) ([]*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) ChainsByParent(_ context.Context, _ uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return nil, nil
}
func (f *calibrationAuditFake) ListAll(_ context.Context, p audit.ListAllParams) ([]*audit.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listAllCalls++
	if f.listAllErr != nil {
		return nil, f.listAllErr
	}
	var out []*audit.Entry
	for _, e := range f.entries {
		if p.Category != nil && e.Category != *p.Category {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// seedRuntimeObserved appends a runtime_observed audit entry with the
// given payload fields to the fake's entries slice.
func seedRuntimeObserved(t *testing.T, f *calibrationAuditFake, runID uuid.UUID, predicted, actual float64, confidence, outcome string, ts time.Time) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"stage_type":        "implement",
		"predicted_minutes": predicted,
		"confidence":        confidence,
		"actual_seconds":    actual * 60,
		"actual_minutes":    actual,
		"delta_minutes":     actual - predicted,
		"outcome":           outcome,
	})
	if err != nil {
		t.Fatal(err)
	}
	rid := runID
	f.entries = append(f.entries, &audit.Entry{
		ID:        uuid.New(),
		RunID:     &rid,
		Timestamp: ts,
		Category:  "runtime_observed",
		Payload:   payload,
	})
}

// TestGetCalibration_UnconfiguredReturns503 confirms the endpoint
// 503s when AuditRepo is not wired.
func TestGetCalibration_UnconfiguredReturns503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// TestGetCalibration_EmptySamples confirms 200 with zero samples.
func TestGetCalibration_EmptySamples(t *testing.T) {
	f := &calibrationAuditFake{}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var res calibrationResult
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Samples != 0 {
		t.Errorf("samples = %d, want 0", res.Samples)
	}
}

// TestGetCalibration_P50P95 seeds 10 runtime_observed entries across
// two confidence levels and asserts correct sample count, p50, p95,
// calibration_ratio, and within_1.5x counts.
func TestGetCalibration_P50P95(t *testing.T) {
	f := &calibrationAuditFake{}
	now := time.Now().UTC()
	runID := uuid.New()

	// 6 low-confidence entries: actuals 10, 12, 14, 16, 18, 20 min; predicted 15
	for _, actual := range []float64{10, 12, 14, 16, 18, 20} {
		seedRuntimeObserved(t, f, runID, 15, actual, "low", "succeeded", now)
	}
	// 4 high-confidence entries: actuals 8, 10, 12, 14 min; predicted 10
	for _, actual := range []float64{8, 10, 12, 14} {
		seedRuntimeObserved(t, f, runID, 10, actual, "high", "succeeded", now)
	}

	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var res calibrationResult
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if res.Samples != 10 {
		t.Errorf("samples = %d, want 10", res.Samples)
	}

	// actuals sorted: 8, 10, 10, 12, 12, 14, 14, 16, 18, 20
	// p50: ceil(10*50/100)-1 = ceil(5)-1 = idx 4 = 12
	if res.ActualP50Minutes != 12.0 {
		t.Errorf("actual_p50 = %v, want 12.0", res.ActualP50Minutes)
	}
	// p95: ceil(10*95/100)-1 = ceil(9.5)-1 = idx 9 = 20
	if res.ActualP95Minutes != 20.0 {
		t.Errorf("actual_p95 = %v, want 20.0", res.ActualP95Minutes)
	}

	// predicted sorted: 10,10,10,10,15,15,15,15,15,15 → p50 idx 4 = 15
	if res.PredictedP50Minutes != 15.0 {
		t.Errorf("predicted_p50 = %v, want 15.0", res.PredictedP50Minutes)
	}

	// calibration_ratio = 12 / 15 ≈ 0.8
	wantRatio := 12.0 / 15.0
	if res.CalibrationRatio < wantRatio-0.001 || res.CalibrationRatio > wantRatio+0.001 {
		t.Errorf("calibration_ratio = %v, want ~%v", res.CalibrationRatio, wantRatio)
	}

	// low: all 6 actuals in [10, 22.5] → 6 within_1.5x
	lowB := res.ConfidenceBandAccuracy["low"]
	if lowB.Samples != 6 {
		t.Errorf("low.samples = %d, want 6", lowB.Samples)
	}
	if lowB.Within1p5x != 6 {
		t.Errorf("low.within_1.5x = %d, want 6", lowB.Within1p5x)
	}

	// high: all 4 actuals in [6.67, 15] → 4 within_1.5x
	highB := res.ConfidenceBandAccuracy["high"]
	if highB.Samples != 4 {
		t.Errorf("high.samples = %d, want 4", highB.Samples)
	}
	if highB.Within1p5x != 4 {
		t.Errorf("high.within_1.5x = %d, want 4", highB.Within1p5x)
	}
}

// TestGetCalibration_SinceFilter confirms entries before 'since' are excluded.
func TestGetCalibration_SinceFilter(t *testing.T) {
	f := &calibrationAuditFake{}
	runID := uuid.New()
	now := time.Now().UTC()
	old := now.Add(-2 * time.Hour)

	seedRuntimeObserved(t, f, runID, 10, 12, "medium", "succeeded", old) // before since → excluded
	seedRuntimeObserved(t, f, runID, 10, 12, "medium", "succeeded", now) // after since → included
	seedRuntimeObserved(t, f, runID, 10, 12, "medium", "succeeded", now) // after since → included

	since := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration?since="+since, nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var res calibrationResult
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Samples != 2 {
		t.Errorf("samples = %d, want 2 (since filter excluded old entry)", res.Samples)
	}
}

// TestGetCalibration_BadSince confirms a 400 on an unparseable since.
func TestGetCalibration_BadSince(t *testing.T) {
	f := &calibrationAuditFake{}
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration?since=not-a-date", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

// TestGetCalibration_WorkflowIDFilter_NilRunRepo confirms that when
// workflow_id is set and RunRepo is nil, entries are skipped.
func TestGetCalibration_WorkflowIDFilter_NilRunRepo(t *testing.T) {
	f := &calibrationAuditFake{}
	runID := uuid.New()
	now := time.Now().UTC()
	seedRuntimeObserved(t, f, runID, 10, 12, "medium", "succeeded", now)

	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration?workflow_id=feature_change", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var res calibrationResult
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// RunRepo is nil → every entry is skipped
	if res.Samples != 0 {
		t.Errorf("samples = %d, want 0 (RunRepo nil skips all workflow_id entries)", res.Samples)
	}
}

// TestGetCalibration_StageTypeDefaultImplement confirms that entries
// whose stage_type is not "implement" are excluded by the default filter.
func TestGetCalibration_StageTypeDefaultImplement(t *testing.T) {
	f := &calibrationAuditFake{}
	runID := uuid.New()
	now := time.Now().UTC()

	// An implement entry (matches default).
	seedRuntimeObserved(t, f, runID, 10, 12, "medium", "succeeded", now)

	// A plan entry (stage_type: plan) — should be excluded.
	planPayload, _ := json.Marshal(map[string]any{
		"stage_type":        "plan",
		"predicted_minutes": 10.0,
		"confidence":        "medium",
		"actual_seconds":    720.0,
		"actual_minutes":    12.0,
		"delta_minutes":     2.0,
		"outcome":           "succeeded",
	})
	planRunID := runID
	f.entries = append(f.entries, &audit.Entry{
		ID:        uuid.New(),
		RunID:     &planRunID,
		Timestamp: now,
		Category:  "runtime_observed",
		Payload:   planPayload,
	})

	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var res calibrationResult
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Samples != 1 {
		t.Errorf("samples = %d, want 1 (plan entry excluded by stage_type=implement)", res.Samples)
	}
	if res.StageType != "implement" {
		t.Errorf("stage_type = %q, want implement", res.StageType)
	}
}

// TestGetCalibration_WorkflowIDFilter_WithRunRepo confirms the
// workflow_id filter matches on run.workflow_id when RunRepo is wired.
func TestGetCalibration_WorkflowIDFilter_WithRunRepo(t *testing.T) {
	f := &calibrationAuditFake{}
	rr := newFakeRepo()
	now := time.Now().UTC()

	runA := uuid.New()
	runB := uuid.New()
	rr.runs[runA] = &run.Run{ID: runA, Repo: "x/y", WorkflowID: "feature_change", State: run.StatePending}
	rr.runs[runB] = &run.Run{ID: runB, Repo: "x/y", WorkflowID: "other_workflow", State: run.StatePending}

	seedRuntimeObserved(t, f, runA, 10, 12, "medium", "succeeded", now) // feature_change → included
	seedRuntimeObserved(t, f, runB, 10, 15, "medium", "succeeded", now) // other_workflow → excluded

	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f, RunRepo: rr})
	req := httptest.NewRequest(http.MethodGet, "/v0/calibration?workflow_id=feature_change", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var res calibrationResult
	if err := json.NewDecoder(w.Body).Decode(&res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Samples != 1 {
		t.Errorf("samples = %d, want 1 (only feature_change)", res.Samples)
	}
	if res.WorkflowID != "feature_change" {
		t.Errorf("workflow_id = %q, want feature_change", res.WorkflowID)
	}
}

// TestComputeCalibration_Percentiles verifies the percentile function
// with a small deterministic dataset.
func TestComputeCalibration_Percentiles(t *testing.T) {
	// 5 entries, actuals 1, 3, 5, 7, 9 (sorted), predicted 5 each.
	// p50: ceil(5*50/100)=ceil(2.5)=3, idx 2 = 5
	// p95: ceil(5*95/100)=ceil(4.75)=5, idx 4 = 9
	samples := []runtimeObservedPayload{
		{StageType: "implement", PredictedMinutes: 5, ActualMinutes: 1, Confidence: "medium"},
		{StageType: "implement", PredictedMinutes: 5, ActualMinutes: 3, Confidence: "medium"},
		{StageType: "implement", PredictedMinutes: 5, ActualMinutes: 5, Confidence: "medium"},
		{StageType: "implement", PredictedMinutes: 5, ActualMinutes: 7, Confidence: "medium"},
		{StageType: "implement", PredictedMinutes: 5, ActualMinutes: 9, Confidence: "medium"},
	}
	res := computeCalibration("", "implement", samples)
	if res.Samples != 5 {
		t.Errorf("samples = %d, want 5", res.Samples)
	}
	if res.ActualP50Minutes != 5.0 {
		t.Errorf("p50 = %v, want 5.0", res.ActualP50Minutes)
	}
	if res.ActualP95Minutes != 9.0 {
		t.Errorf("p95 = %v, want 9.0", res.ActualP95Minutes)
	}
	if res.CalibrationRatio < 1.0-0.001 || res.CalibrationRatio > 1.0+0.001 {
		t.Errorf("calibration_ratio = %v, want 1.0", res.CalibrationRatio)
	}
}

// Cache hits skip both the audit scan and workflow batch. Only a complete
// scan, including one without samples, resets the per-workflow TTL.
func TestImplementCalibrationP95_Cache(t *testing.T) {
	const wf = "feature_change"

	t.Run("hit within TTL skips scan and run-resolve", func(t *testing.T) {
		f := &calibrationAuditFake{}
		rr := newFakeRepo()
		runA := uuid.New()
		rr.runs[runA] = &run.Run{ID: runA, Repo: "x/y", WorkflowID: wf, State: run.StatePending}
		now := time.Now().UTC()
		seedRuntimeObserved(t, f, runA, 10, 8, "medium", "succeeded", now)
		seedRuntimeObserved(t, f, runA, 10, 12, "medium", "failed", now)
		other := uuid.New()
		f.entries = append(f.entries,
			&audit.Entry{Category: "runtime_observed", RunID: &other, Payload: []byte("{")},
			&audit.Entry{Category: "runtime_observed", RunID: &other, Payload: []byte(`{"stage_type":"plan","actual_minutes":99}`)},
			&audit.Entry{Category: "runtime_observed", Payload: []byte(`{"stage_type":"implement","actual_minutes":75}`)},
		)

		clock := now
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f, RunRepo: rr})
		s.nowFunc = func() time.Time { return clock }

		p95a, oka := s.implementCalibrationP95(context.Background(), wf)
		p95b, okb := s.implementCalibrationP95(context.Background(), wf)
		if !oka || !okb {
			t.Fatalf("ok = %v / %v, want both true", oka, okb)
		}
		if p95a != 12 || p95a != p95b {
			t.Errorf("p95 = %v then %v, want 12 across the cache hit", p95a, p95b)
		}
		if f.listAllCalls != 1 {
			t.Errorf("ListAll calls = %d, want 1 (second call is a cache hit)", f.listAllCalls)
		}
		if rr.getRunCalls != 0 || len(rr.workflowBatches) != 1 || len(rr.workflowBatches[0]) != 1 || rr.workflowBatches[0][0] != runA {
			t.Errorf("GetRun calls = %d, batches %v, want zero and one batch of %v", rr.getRunCalls, rr.workflowBatches, runA)
		}
	})

	t.Run("empty replaces positive and unfiltered keeps global rows", func(t *testing.T) {
		rr := newFakeRepo()
		id := uuid.New()
		rr.runs[id] = &run.Run{ID: id, WorkflowID: wf}
		f := &calibrationAuditFake{}
		now := time.Now()
		seedRuntimeObserved(t, f, id, 10, 26, "medium", "succeeded", now)
		s := New(Config{AuditRepo: f, RunRepo: rr})
		s.nowFunc = func() time.Time { return now }
		if got, ok := s.implementCalibrationP95(t.Context(), wf); !ok || got != 26 {
			t.Fatal(got, ok)
		}
		now = now.Add(implementP95CacheTTL + time.Second)
		f.entries[0].RunID = nil
		for range 2 {
			if got, ok := s.implementCalibrationP95(t.Context(), wf); ok || got != 0 {
				t.Fatal(got, ok)
			}
		}
		if f.listAllCalls != 2 || cachedP95(s, wf) != (p95CacheEntry{computedAt: now}) {
			t.Fatal("empty result not cached")
		}
		seedRuntimeObserved(t, f, id, 10, 8, "medium", "failed", now)
		if got, ok := s.implementCalibrationP95(t.Context(), ""); !ok || got != 26 || len(rr.workflowBatches) != 1 || rr.getRunCalls != 0 {
			t.Fatalf("global=%v,%v batches=%v GetRun=%d", got, ok, rr.workflowBatches, rr.getRunCalls)
		}
	})
	t.Run("unconfigured", func(t *testing.T) {
		s := New(Config{})
		if got, ok := s.implementCalibrationP95(t.Context(), wf); ok || got != 0 || len(s.p95Cache) != 0 {
			t.Fatal("cached absent storage")
		}
	})

	t.Run("TTL expiry forces a re-scan", func(t *testing.T) {
		f := &calibrationAuditFake{}
		rr := newFakeRepo()
		runA := uuid.New()
		rr.runs[runA] = &run.Run{ID: runA, Repo: "x/y", WorkflowID: wf, State: run.StatePending}
		base := time.Now().UTC()
		seedRuntimeObserved(t, f, runA, 10, 12, "medium", "succeeded", base)

		clock := base
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f, RunRepo: rr})
		s.nowFunc = func() time.Time { return clock }

		first, ok := s.implementCalibrationP95(context.Background(), wf)
		if !ok || first != 12 {
			t.Fatalf("first p95 = %v ok=%v, want 12 true", first, ok)
		}

		// Append a larger sample and advance the clock past the TTL.
		seedRuntimeObserved(t, f, runA, 10, 30, "medium", "succeeded", base)
		clock = base.Add(implementP95CacheTTL + time.Second)

		second, ok := s.implementCalibrationP95(context.Background(), wf)
		if !ok {
			t.Fatalf("second ok = false, want true")
		}
		if f.listAllCalls != 2 {
			t.Errorf("ListAll calls = %d, want 2 (TTL expiry re-scans)", f.listAllCalls)
		}
		if second != 30 {
			t.Errorf("second p95 = %v, want 30 (reflects newly-appended sample)", second)
		}
	})

	t.Run("distinct workflows key independently", func(t *testing.T) {
		f := &calibrationAuditFake{}
		rr := newFakeRepo()
		runA := uuid.New()
		runB := uuid.New()
		rr.runs[runA] = &run.Run{ID: runA, Repo: "x/y", WorkflowID: "wf_a", State: run.StatePending}
		rr.runs[runB] = &run.Run{ID: runB, Repo: "x/y", WorkflowID: "wf_b", State: run.StatePending}
		now := time.Now().UTC()
		seedRuntimeObserved(t, f, runA, 10, 12, "medium", "succeeded", now)
		seedRuntimeObserved(t, f, runB, 10, 40, "medium", "succeeded", now)

		clock := now
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f, RunRepo: rr})
		s.nowFunc = func() time.Time { return clock }

		pa, oka := s.implementCalibrationP95(context.Background(), "wf_a")
		pb, okb := s.implementCalibrationP95(context.Background(), "wf_b")
		if !oka || !okb {
			t.Fatalf("ok = %v / %v, want both true", oka, okb)
		}
		if f.listAllCalls != 2 {
			t.Errorf("ListAll calls = %d, want 2 (each workflow scans once)", f.listAllCalls)
		}
		if pa != 12 || pb != 40 {
			t.Errorf("p95 = wf_a:%v wf_b:%v, want 12 / 40", pa, pb)
		}
	})

	t.Run("scan error is not cached", func(t *testing.T) {
		f := &calibrationAuditFake{}
		rr := newFakeRepo()
		runA := uuid.New()
		rr.runs[runA] = &run.Run{ID: runA, Repo: "x/y", WorkflowID: wf, State: run.StatePending}
		now := time.Now().UTC()
		seedRuntimeObserved(t, f, runA, 10, 12, "medium", "succeeded", now)

		clock := now
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f, RunRepo: rr})
		s.nowFunc = func() time.Time { return clock }

		f.listAllErr = errors.New("boom")
		if _, ok := s.implementCalibrationP95(context.Background(), wf); ok {
			t.Fatalf("ok = true on scan error, want false")
		}

		// Clearing the error and calling again must re-scan — the error
		// outcome was returned uncached so the transient failure retries.
		f.listAllErr = nil
		p95, ok := s.implementCalibrationP95(context.Background(), wf)
		if !ok || p95 != 12 {
			t.Errorf("after error cleared: p95 = %v ok=%v, want 12 true", p95, ok)
		}
		if f.listAllCalls != 2 {
			t.Errorf("ListAll calls = %d, want 2 (error path did not cache)", f.listAllCalls)
		}
	})

	t.Run("zero-sample result is cached", func(t *testing.T) {
		// No runtime_observed entries → ok=false, but a zero-sample
		// outcome is a real scan result and must be memoized.
		f := &calibrationAuditFake{}
		clock := time.Now().UTC()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: f})
		s.nowFunc = func() time.Time { return clock }

		if _, ok := s.implementCalibrationP95(context.Background(), wf); ok {
			t.Fatalf("ok = true on zero samples, want false")
		}
		if _, ok := s.implementCalibrationP95(context.Background(), wf); ok {
			t.Fatalf("second ok = true, want false")
		}
		if f.listAllCalls != 1 {
			t.Errorf("ListAll calls = %d, want 1 (zero-sample result cached)", f.listAllCalls)
		}
	})
}

// TestGetCalibration_CalibrationRatioZeroWhenNoPredicted confirms the
// calibration_ratio is 0 (not NaN/Inf) when predicted_minutes is 0.
func TestGetCalibration_CalibrationRatioZeroWhenNoPredicted(t *testing.T) {
	samples := []runtimeObservedPayload{
		{StageType: "implement", PredictedMinutes: 0, ActualMinutes: 10, Confidence: "medium"},
	}
	res := computeCalibration("", "implement", samples)
	if res.CalibrationRatio != 0 {
		t.Errorf("calibration_ratio = %v, want 0 when predicted is 0", res.CalibrationRatio)
	}
}

func waitP95[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timescale.D(2 * time.Second)):
		t.Fatal("timed out waiting for p95 barrier")
		var zero T
		return zero
	}
}

type cancelledP95Repo struct {
	*fakeRepo
	second  uuid.UUID
	entered chan struct{}
}

func (r *cancelledP95Repo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if id == r.second && r.entered != nil {
		close(r.entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.fakeRepo.GetRun(ctx, id)
}

func (r *cancelledP95Repo) WorkflowIDsForRuns(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	if r.entered != nil {
		close(r.entered)
		<-ctx.Done()
	}
	return r.fakeRepo.WorkflowIDsForRuns(ctx, ids)
}

func cachedP95(s *Server, wf string) p95CacheEntry {
	s.p95CacheMu.Lock()
	defer s.p95CacheMu.Unlock()
	return s.p95Cache[wf]
}

func TestImplementCalibrationP95_CancelledRefresh(t *testing.T) {
	const wf = "feature_change"
	first, second := uuid.New(), uuid.New()
	rr := &cancelledP95Repo{fakeRepo: newFakeRepo(), second: second}
	for _, id := range []uuid.UUID{first, second} {
		rr.runs[id] = &run.Run{ID: id, WorkflowID: wf}
	}
	f := &calibrationAuditFake{}
	now := time.Now()
	seedRuntimeObserved(t, f, first, 10, 26, "medium", "succeeded", now)
	s := New(Config{RunRepo: rr, AuditRepo: f})
	s.nowFunc = func() time.Time { return now }
	if got, ok := s.implementCalibrationP95(t.Context(), wf); !ok || got != 26 {
		t.Fatalf("prime = %v,%v", got, ok)
	}
	old := cachedP95(s, wf)
	now = now.Add(implementP95CacheTTL + time.Second)
	f.entries = nil
	seedRuntimeObserved(t, f, first, 10, 8, "medium", "succeeded", now)
	seedRuntimeObserved(t, f, second, 10, 42, "medium", "failed", now)
	rr.entered = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := callP95(s, ctx, wf)
	waitP95(t, rr.entered)
	cancel()
	got := waitP95(t, done)
	if current := cachedP95(s, wf); current != old || got.value != 26 || !got.ok {
		t.Fatalf("cancelled refresh returned %+v, cache %+v, want prior %+v", got, current, old)
	}
	rr.entered = nil
	if got, ok := s.implementCalibrationP95(t.Context(), wf); !ok || got != 42 {
		t.Fatalf("retry = %v,%v", got, ok)
	}
}

// p95Audit lets each scan block independently of the others. No callback
// runs under the bookkeeping lock.
type p95Audit struct {
	calibrationAuditFake
	load         func(context.Context, int) ([]*audit.Entry, error)
	active, peak int
}

func (f *p95Audit) ListAll(ctx context.Context, _ audit.ListAllParams) ([]*audit.Entry, error) {
	f.mu.Lock()
	f.listAllCalls++
	n := f.listAllCalls
	f.active++
	f.peak = max(f.peak, f.active)
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.active--; f.mu.Unlock() }()
	return f.load(ctx, n)
}

func (f *p95Audit) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listAllCalls
}

type partialP95Runs struct {
	*fakeRepo
	failure error
}

func (r partialP95Runs) WorkflowIDsForRuns(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out, _ := r.fakeRepo.WorkflowIDsForRuns(ctx, ids)
	delete(out, ids[1])
	return out, r.failure
}

func TestImplementCalibrationP95_RefreshFailure(t *testing.T) {
	const wf = "feature_change"
	for _, mode := range []string{"audit prefix", "batch prefix", "missing ID", "hidden reader", "nil reader"} {
		t.Run(mode, func(t *testing.T) {
			first, second := uuid.New(), uuid.New()
			rr := newFakeRepo()
			for _, id := range []uuid.UUID{first, second} {
				rr.runs[id] = &run.Run{ID: id, WorkflowID: wf}
			}
			rows := []*audit.Entry{runtimeObservedImplementEntry(first, 8), runtimeObservedImplementEntry(second, 42)}
			f := &p95Audit{}
			f.load = func(context.Context, int) ([]*audit.Entry, error) {
				if mode == "audit prefix" {
					return rows[:1], errors.New("audit failed")
				}
				return rows, nil
			}
			var runs run.Repository = rr
			wantBatches := 0
			cause := "audit failed"
			switch mode {
			case "batch prefix":
				runs = partialP95Runs{rr, errors.New("batch failed")}
				wantBatches = 2
				cause = "batch failed"
			case "missing ID":
				runs = partialP95Runs{rr, nil}
				wantBatches = 2
				cause = "unresolved run"
			case "hidden reader":
				runs = struct{ run.Repository }{rr}
				cause = "batch lookup unavailable"
			case "nil reader":
				runs = nil
				cause = "batch lookup unavailable"
			}
			var log bytes.Buffer
			s := New(Config{AuditRepo: f, RunRepo: runs, Logger: slog.New(slog.NewTextHandler(&log, nil))})
			now := time.Now()
			s.nowFunc = func() time.Time { return now }
			if got, ok := s.implementCalibrationP95(t.Context(), wf); ok || got != 0 || len(s.p95Cache) != 0 || len(s.p95Refreshes) != 0 {
				t.Fatalf("cold failure = %v,%v cache=%v", got, ok, s.p95Cache)
			}
			old := p95CacheEntry{value: 26, ok: true, computedAt: now.Add(-2 * time.Minute)}
			s.p95Cache[wf] = old
			if got, ok := s.implementCalibrationP95(t.Context(), wf); !ok || got != 26 || cachedP95(s, wf) != old || len(s.p95Refreshes) != 0 {
				t.Fatalf("stale failure = %v,%v cache=%v", got, ok, s.p95Cache)
			}
			if f.calls() != 2 || len(rr.workflowBatches) != wantBatches || rr.getRunCalls != 0 {
				t.Fatalf("scans=%d batches=%v GetRun=%d", f.calls(), rr.workflowBatches, rr.getRunCalls)
			}
			for _, part := range []string{"level=WARN", "workflow_id=" + wf, cause} {
				if strings.Count(log.String(), part) != 2 {
					t.Errorf("expected %q twice in %s", part, log.String())
				}
			}
			if !strings.Contains(log.String(), "kept_age=none") || !strings.Contains(log.String(), "kept_age=2m0s") {
				t.Errorf("missing age: %s", log.String())
			}
			s.cfg.RunRepo = rr
			f.load = func(context.Context, int) ([]*audit.Entry, error) { return rows, nil }
			if got, ok := s.implementCalibrationP95(t.Context(), wf); !ok || got != 42 || f.calls() != 3 {
				t.Fatalf("recovery = %v,%v", got, ok)
			}
		})
	}
}

type p95WaitContext struct {
	context.Context
	waiting chan struct{}
}

func (c *p95WaitContext) Done() <-chan struct{} {
	c.waiting <- struct{}{}
	return c.Context.Done()
}

func p95Barrier(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	release := sync.OnceFunc(func() { close(ch) })
	t.Cleanup(release)
	return ch, release
}

func callP95(s *Server, ctx context.Context, wf string) <-chan p95CacheEntry {
	result := make(chan p95CacheEntry, 1)
	go func() {
		v, ok := s.implementCalibrationP95(ctx, wf)
		result <- p95CacheEntry{value: v, ok: ok}
	}()
	return result
}

func requireP95(t *testing.T, reply <-chan p95CacheEntry, want float64) {
	t.Helper()
	if got := waitP95(t, reply); got.value != want || got.ok != (want != 0) {
		t.Fatalf("p95=%+v, want %v", got, want)
	}
}

func staleP95Server(f *p95Audit, id uuid.UUID) *Server {
	rr := newFakeRepo()
	rr.runs[id] = &run.Run{ID: id, WorkflowID: "wf"}
	s := New(Config{RunRepo: rr, AuditRepo: f})
	now := time.Now()
	s.nowFunc = func() time.Time { return now }
	s.p95Cache["wf"] = p95CacheEntry{value: 26, ok: true, computedAt: now.Add(-2 * time.Minute)}
	return s
}

func TestImplementCalibrationP95_SharedFlight(t *testing.T) {
	for _, name := range []string{"positive", "empty"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			entered := make(chan struct{})
			hold, release := p95Barrier(t)
			f := &p95Audit{load: func(_ context.Context, n int) ([]*audit.Entry, error) {
				if n == 1 {
					close(entered)
					<-hold
					if name == "empty" {
						return nil, nil
					}
				}
				return []*audit.Entry{runtimeObservedImplementEntry(id, 34)}, nil
			}}
			s := staleP95Server(f, id)
			owner := callP95(s, t.Context(), "wf")
			waitP95(t, entered)
			live := &p95WaitContext{t.Context(), make(chan struct{}, 2)}
			waiter := callP95(s, live, "wf")
			waitP95(t, live.waiting)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			short := &p95WaitContext{ctx, make(chan struct{}, 2)}
			leaving := callP95(s, short, "wf")
			waitP95(t, short.waiting)
			cancel()
			requireP95(t, leaving, 26)
			requireP95(t, callP95(s, t.Context(), "other"), 0)
			release()
			want := 34.0
			if name == "empty" {
				want = 0
			}
			requireP95(t, owner, want)
			requireP95(t, waiter, want)
			if f.calls() != 2 || f.peak != 2 {
				t.Errorf("calls=%d peak=%d, want one scan per workflow and overlap", f.calls(), f.peak)
			}
		})
	}
}

func TestImplementCalibrationP95_CancelledOwnerRetry(t *testing.T) {
	for _, name := range []string{"cancelled", "error", "two failures", "competing"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			first, releaseFirst := p95Barrier(t)
			second, releaseSecond := p95Barrier(t)
			entered := make(chan context.Context, 3)
			f := &p95Audit{load: func(ctx context.Context, n int) ([]*audit.Entry, error) {
				switch n {
				case 1:
					entered <- ctx
					<-first
					if name == "error" {
						return nil, errors.New("read failed")
					}
					return nil, ctx.Err()
				case 2:
					entered <- ctx
					<-second
					if name == "two failures" {
						return nil, errors.New("replacement failed")
					}
					return []*audit.Entry{runtimeObservedImplementEntry(id, 34)}, nil
				default:
					return nil, nil
				}
			}}
			s := staleP95Server(f, id)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner := callP95(s, ctx, "wf")
			if waitP95(t, entered) != ctx {
				t.Fatal("owner context changed")
			}
			count := 1
			if name == "competing" {
				count = 5
			}
			joined := make(chan struct{}, 2*count)
			waiters := make([]<-chan p95CacheEntry, count)
			for i := range waiters {
				waiters[i] = callP95(s, &p95WaitContext{t.Context(), joined}, "wf")
				waitP95(t, joined)
			}
			if name != "error" {
				cancel()
			}
			releaseFirst()
			requireP95(t, owner, 26)
			replacement := waitP95(t, entered)
			if _, ok := replacement.(*p95WaitContext); !ok || replacement.Err() != nil {
				t.Fatal("replacement did not use live waiter context")
			}
			for range count - 1 {
				waitP95(t, joined)
			}
			releaseSecond()
			want := 34.0
			if name == "two failures" {
				want = 26
			}
			for _, w := range waiters {
				requireP95(t, w, want)
			}
			if got := cachedP95(s, "wf"); f.calls() != 2 || f.peak != 1 || got.value != want || !got.ok {
				t.Errorf("scans=%d peak=%d stored=%+v", f.calls(), f.peak, got)
			}
		})
	}
}

func TestImplementCalibrationP95_Deadline(t *testing.T) {
	id := uuid.New()
	f := &p95Audit{load: func(ctx context.Context, n int) ([]*audit.Entry, error) {
		if n == 1 {
			<-ctx.Done()
		}
		return []*audit.Entry{runtimeObservedImplementEntry(id, 34)}, nil
	}}
	s := staleP95Server(f, id)
	old := cachedP95(s, "wf")
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Millisecond))
	defer cancel()
	requireP95(t, callP95(s, ctx, "wf"), 26)
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || cachedP95(s, "wf") != old || len(s.p95Refreshes) != 0 {
		t.Fatal("deadline changed cache or retained ownership")
	}
	requireP95(t, callP95(s, t.Context(), "wf"), 34)
}

func TestImplementCalibrationP95_Panic(t *testing.T) {
	for _, name := range []string{"sync", "background"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			entered := make(chan struct{})
			hold, release := p95Barrier(t)
			f := &p95Audit{load: func(_ context.Context, n int) ([]*audit.Entry, error) {
				if n == 1 {
					close(entered)
					<-hold
					panic("store panic")
				}
				return []*audit.Entry{runtimeObservedImplementEntry(id, 34)}, nil
			}}
			s := staleP95Server(f, id)
			var log bytes.Buffer
			s.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
			panicValue := make(chan any, 1)
			if name == "sync" {
				go func() {
					defer func() { panicValue <- recover() }()
					s.implementCalibrationP95(t.Context(), "wf")
				}()
			} else {
				defer func() { release(); s.bgP95.Wait() }()
				s.stageReadP95("wf")
			}
			waitP95(t, entered)
			ctx := &p95WaitContext{t.Context(), make(chan struct{}, 2)}
			waiter := callP95(s, ctx, "wf")
			waitP95(t, ctx.waiting)
			release()
			if name == "sync" && waitP95(t, panicValue) != "store panic" {
				t.Fatal("lost synchronous panic")
			}
			s.bgP95.Wait()
			requireP95(t, waiter, 34)
			if f.calls() != 2 || len(s.p95Refreshes) != 0 || strings.Count(log.String(), "level=WARN") != 1 || !strings.Contains(log.String(), "panic: store panic") || !strings.Contains(log.String(), "kept_age=2m0s") {
				t.Fatalf("panic cleanup: calls=%d log=%s", f.calls(), log.String())
			}
		})
	}
}
