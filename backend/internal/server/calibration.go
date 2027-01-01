package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// calibrationResult is the response body for GET /v0/calibration.
type calibrationResult struct {
	WorkflowID             string                      `json:"workflow_id,omitempty"`
	StageType              string                      `json:"stage_type"`
	Samples                int                         `json:"samples"`
	PredictedP50Minutes    float64                     `json:"predicted_p50_minutes"`
	ActualP50Minutes       float64                     `json:"actual_p50_minutes"`
	ActualP95Minutes       float64                     `json:"actual_p95_minutes"`
	CalibrationRatio       float64                     `json:"calibration_ratio"`
	ConfidenceBandAccuracy map[string]confidenceBucket `json:"confidence_band_accuracy"`
}

// confidenceBucket counts samples and within_1.5x hits for one
// confidence level (low / medium / high).
type confidenceBucket struct {
	Samples    int `json:"samples"`
	Within1p5x int `json:"within_1.5x"`
}

// runtimeObservedPayload is the subset of the runtime_observed audit
// payload that the calibration handler reads. Fields match the keys
// written by emitRuntimeObserved in trace.go.
type runtimeObservedPayload struct {
	StageType        string  `json:"stage_type"`
	PredictedMinutes float64 `json:"predicted_minutes"`
	Confidence       string  `json:"confidence"`
	ActualMinutes    float64 `json:"actual_minutes"`
	Outcome          string  `json:"outcome"`
}

// handleGetCalibration implements GET /v0/calibration.
//
// Loads all runtime_observed audit entries, applies optional filters
// (workflow_id, stage_type, since), and returns aggregate statistics
// so operators and agents can self-correct future plan estimates.
//
// Query params:
//   - workflow_id  (optional) — filter to entries whose run.workflow_id matches
//   - stage_type   (optional, default "implement")
//   - since        (optional, RFC 3339) — exclude entries before this timestamp
//
// Computation:
//   - predicted_p50 / actual_p50 / actual_p95: sort and pick index
//   - calibration_ratio: actual_p50 / predicted_p50 (NaN-safe; 0 when predicted is 0)
//   - confidence_band_accuracy: per-level sample count + count where
//     actual is within 1.5× of predicted in either direction
func (s *Server) handleGetCalibration(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "calibration_unconfigured",
			"calibration endpoint requires the audit repository to be configured", nil)
		return
	}

	// Parse optional query params.
	workflowID := r.URL.Query().Get("workflow_id")
	stageType := r.URL.Query().Get("stage_type")
	if stageType == "" {
		stageType = "implement"
	}
	var since time.Time
	if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
		var err error
		since, err = time.Parse(time.RFC3339, sinceStr)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"since must be an RFC 3339 timestamp",
				map[string]any{"field": "since", "got": sinceStr})
			return
		}
	}

	// Load all runtime_observed entries across both chains.
	category := "runtime_observed"
	entries, err := s.cfg.AuditRepo.ListAll(r.Context(), audit.ListAllParams{
		Category: &category,
	})
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list audit entries failed", map[string]any{"error": err.Error()})
		return
	}

	// Decode payloads and apply filters.
	samples := s.filterRuntimeObservedSamples(r.Context(), entries, stageType, workflowID, since)

	result := computeCalibration(workflowID, stageType, samples)
	s.writeJSON(w, r, http.StatusOK, result)
}

// filterRuntimeObservedSamples decodes runtime_observed audit entries and
// keeps those whose stage_type matches stageType and — when workflowID is
// non-empty — whose run resolves to that workflow. The since cutoff drops
// entries older than the timestamp (zero time disables it). Best-effort:
// entries that fail to decode, lack a run id, or whose run can't be
// resolved are skipped for a workflow filter. The p95 cache requires a
// complete batch instead.
func (s *Server) filterRuntimeObservedSamples(ctx context.Context, entries []*audit.Entry, stageType, workflowID string, since time.Time) []runtimeObservedPayload {
	var samples []runtimeObservedPayload
	for _, e := range entries {
		if !since.IsZero() && e.Timestamp.Before(since) {
			continue
		}
		var p runtimeObservedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		if p.StageType != stageType {
			continue
		}
		if workflowID != "" {
			// Resolve the run to match workflow_id. Best-effort: skip when
			// RunRepo is nil or the run lookup fails — N+1 is acceptable for
			// v0 data volumes.
			if s.cfg.RunRepo == nil || e.RunID == nil {
				continue
			}
			runRow, err := s.cfg.RunRepo.GetRun(ctx, *e.RunID)
			if err != nil || runRow.WorkflowID != workflowID {
				continue
			}
		}
		samples = append(samples, p)
	}
	return samples
}

// Older snapshots remain usable while a refresh runs or after a failure.
const implementP95CacheTTL = 60 * time.Second

// p95CacheEntry memoizes the result of one implement-stage p95 scan.
// computedAt records when the AuditRepo.ListAll scan that produced
// (value, ok) ran, so the TTL can be checked against the server clock.
type p95CacheEntry struct {
	value      float64
	ok         bool
	computedAt time.Time
}

type runWorkflowReader interface {
	WorkflowIDsForRuns(context.Context, []uuid.UUID) (map[uuid.UUID]string, error)
}

// loadImplementP95 deduplicates the lookup, never the observations. An
// unresolved run might belong to this workflow, so it invalidates the scan.
func (s *Server) loadImplementP95(ctx context.Context, workflowID string) (p95CacheEntry, error) {
	category := "runtime_observed"
	entries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &category})
	if err != nil {
		return p95CacheEntry{}, fmt.Errorf("list runtime observations: %w", err)
	}
	var samples []runtimeObservedPayload
	var ids, sampleRuns []uuid.UUID
	seen := make(map[uuid.UUID]bool)
	for _, e := range entries {
		var sample runtimeObservedPayload
		if json.Unmarshal(e.Payload, &sample) != nil || sample.StageType != "implement" {
			continue
		}
		if workflowID != "" {
			if e.RunID == nil {
				continue
			}
			id := *e.RunID
			sampleRuns = append(sampleRuns, id)
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		samples = append(samples, sample)
	}
	if len(ids) > 0 {
		reader, ok := s.cfg.RunRepo.(runWorkflowReader)
		if !ok {
			return p95CacheEntry{}, fmt.Errorf("run workflow batch lookup unavailable")
		}
		workflows, err := reader.WorkflowIDsForRuns(ctx, ids)
		if err != nil {
			return p95CacheEntry{}, fmt.Errorf("resolve run workflows: %w", err)
		}
		matches := samples[:0]
		for i, id := range sampleRuns {
			wf, found := workflows[id]
			if !found {
				return p95CacheEntry{}, fmt.Errorf("unresolved run %s", id)
			}
			if wf == workflowID {
				matches = append(matches, samples[i])
			}
		}
		samples = matches
	}
	return p95CacheEntry{value: computeCalibration(workflowID, "implement", samples).ActualP95Minutes, ok: len(samples) > 0}, nil
}

// One history scan at a time across all background readers in the process.
// Synchronous budget decisions only coordinate with their own workflow.
var p95BackgroundBusy atomic.Bool

type p95Refresh struct {
	result    p95CacheEntry // pinned before waking callers, even if a replacement wins immediately
	done      chan struct{}
	cancel    context.CancelFunc // only set for a background owner
	published bool               // read after done closes; an empty scan also publishes
}

// beginP95 atomically snapshots the cache and elects a single owner. A true
// third return delegates the load to the synchronous caller.
func (s *Server) beginP95(workflowID string, background bool) (p95CacheEntry, *p95Refresh, bool) {
	s.p95CacheMu.Lock()
	defer s.p95CacheMu.Unlock()
	entry, found := s.p95Cache[workflowID]
	if s.cfg.AuditRepo == nil || (found && s.nowFunc().Sub(entry.computedAt) < implementP95CacheTTL) {
		return entry, nil, false
	}
	if current := s.p95Refreshes[workflowID]; current != nil {
		return entry, current, false
	}
	if background && (s.p95Stopped || !p95BackgroundBusy.CompareAndSwap(false, true)) {
		return entry, nil, false
	}
	refresh := &p95Refresh{done: make(chan struct{})}
	s.p95Refreshes[workflowID] = refresh
	if background {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		refresh.cancel = cancel
		s.bgP95.Add(1)
		go func() {
			defer s.bgP95.Done()
			defer p95BackgroundBusy.Store(false)
			defer cancel()
			s.refreshP95(ctx, workflowID, refresh)
		}()
	}
	return entry, refresh, !background
}

func (s *Server) stopP95Refreshes() {
	s.p95CacheMu.Lock()
	defer s.p95CacheMu.Unlock()
	s.p95Stopped = true
	for _, refresh := range s.p95Refreshes {
		if refresh.cancel != nil {
			refresh.cancel()
		}
	}
}

func (s *Server) refreshP95(ctx context.Context, workflowID string, refresh *p95Refresh) {
	var entry p95CacheEntry
	var err error
	defer func() {
		panicked := recover()
		if panicked != nil {
			err = fmt.Errorf("panic: %v", panicked)
		}
		s.finishP95(ctx, workflowID, refresh, entry, err)
		if panicked != nil && refresh.cancel == nil {
			panic(panicked)
		}
	}()
	entry, err = s.loadImplementP95(ctx, workflowID)
}

func (s *Server) finishP95(ctx context.Context, workflowID string, refresh *p95Refresh, entry p95CacheEntry, err error) {
	s.p95CacheMu.Lock()
	now := s.nowFunc()
	old, found := s.p95Cache[workflowID]
	if err == nil && ctx.Err() == nil {
		entry.computedAt = now
		s.p95Cache[workflowID] = entry
		refresh.published = true
	}
	refresh.result = s.p95Cache[workflowID]
	delete(s.p95Refreshes, workflowID)
	close(refresh.done)
	s.p95CacheMu.Unlock()

	if !refresh.published {
		if err == nil {
			err = ctx.Err()
		}
		age := "none"
		if found {
			age = now.Sub(old.computedAt).String()
		}
		s.cfg.Logger.Warn("implement p95 refresh failed", "workflow_id", workflowID, "cause", err, "kept_age", age)
	}
}

func (s *Server) p95Snapshot(workflowID string) (float64, bool) {
	s.p95CacheMu.Lock()
	defer s.p95CacheMu.Unlock()
	entry := s.p95Cache[workflowID]
	return entry.value, entry.ok
}

// implementCalibrationP95 waits for a complete budget decision. A waiter
// whose owner failed may join or own one replacement with its own context.
func (s *Server) implementCalibrationP95(ctx context.Context, workflowID string) (float64, bool) {
	for attempt := 0; ; attempt++ {
		entry, refresh, owner := s.beginP95(workflowID, false)
		if refresh == nil {
			return entry.value, entry.ok
		}
		if owner {
			s.refreshP95(ctx, workflowID, refresh)
			return refresh.result.value, refresh.result.ok
		}
		select {
		case <-ctx.Done():
			return s.p95Snapshot(workflowID)
		case <-refresh.done:
			if ctx.Err() != nil {
				return s.p95Snapshot(workflowID)
			}
			if refresh.published || attempt > 0 {
				return refresh.result.value, refresh.result.ok
			}
		}
	}
}

// stageReadP95 never waits for a scan, including one it just started.
func (s *Server) stageReadP95(workflowID string) (float64, bool) {
	entry, _, _ := s.beginP95(workflowID, true)
	return entry.value, entry.ok
}

// computeCalibration derives statistics from the filtered sample slice.
func computeCalibration(workflowID, stageType string, samples []runtimeObservedPayload) calibrationResult {
	res := calibrationResult{
		WorkflowID:             workflowID,
		StageType:              stageType,
		Samples:                len(samples),
		ConfidenceBandAccuracy: map[string]confidenceBucket{},
	}
	if len(samples) == 0 {
		return res
	}

	// Collect actual and predicted values for percentile computation.
	actuals := make([]float64, 0, len(samples))
	predicteds := make([]float64, 0, len(samples))
	for _, s := range samples {
		actuals = append(actuals, s.ActualMinutes)
		predicteds = append(predicteds, s.PredictedMinutes)
	}
	sort.Float64s(actuals)
	sort.Float64s(predicteds)

	res.PredictedP50Minutes = percentile(predicteds, 50)
	res.ActualP50Minutes = percentile(actuals, 50)
	res.ActualP95Minutes = percentile(actuals, 95)

	if res.PredictedP50Minutes > 0 {
		res.CalibrationRatio = res.ActualP50Minutes / res.PredictedP50Minutes
	}

	// Confidence-band accuracy: per-level within_1.5x counts.
	buckets := map[string]confidenceBucket{}
	for _, s := range samples {
		b := buckets[s.Confidence]
		b.Samples++
		if s.PredictedMinutes > 0 {
			ratio := s.ActualMinutes / s.PredictedMinutes
			if ratio >= (1.0/1.5) && ratio <= 1.5 {
				b.Within1p5x++
			}
		}
		buckets[s.Confidence] = b
	}
	res.ConfidenceBandAccuracy = buckets
	return res
}

// percentile returns the p-th percentile of a sorted float64 slice.
// Uses nearest-rank method; returns 0 on an empty slice.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(float64(len(sorted))*p/100.0)) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
