package server

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/configsource"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// CategoryDemandSourcesRecorded is the stage-scoped audit row recording where
// each migrated repository demand field a stage resolved came from (ADR-161 D6
// steps 1-2, #5996). It is appended at RAW trace upload from the bundle's
// gate_evidence.demand_sources member, normalized fail-closed, plus an
// unreported entry for every registered runner field the runner did not
// report. It is distilled by the gate view into its demand_sources block.
// INTERNAL: no issue-comment surface reads it. Run-bound readable (ADR-106):
// the payload names only the same run's stage_id, spec field paths and
// deprecated variable NAMES (never a value).
const CategoryDemandSourcesRecorded = "demand_sources_recorded"

// gateViewGapDemandSources is the history_gaps entry the demand-sources block
// records when its read or decode fails.
const gateViewGapDemandSources = CategoryDemandSourcesRecorded

// demandSourcesReportedCap bounds the runner-REPORTED entries one row keeps
// (the runner's own cap). Synthesized unreported entries are appended after
// the cap, bounded by the validated registry's runner entries for the stage
// kind, so a row carries at most 32 reported + the registered runner fields
// for the stage kind.
const demandSourcesReportedCap = 32

// demandSourceTokenMaxBytes bounds a reported field path or variable name. A
// longer field drops the entry; a longer variable is omitted from it.
const demandSourceTokenMaxBytes = 200

// demandSourceEntry is one recorded demand source: Source is spec |
// host_fallback | default | unreported; Level (stage | workflow) only on spec;
// Variable only on host_fallback; DeclaredUnhonored as the runner sent it.
type demandSourceEntry struct {
	Field             string `json:"field"`
	Source            string `json:"source"`
	Level             string `json:"level,omitempty"`
	Variable          string `json:"variable,omitempty"`
	DeclaredUnhonored bool   `json:"declared_unhonored,omitempty"`
}

// demandSourcesRecordedPayload is the demand_sources_recorded audit payload.
type demandSourcesRecordedPayload struct {
	StageID     string              `json:"stage_id"`
	StageType   string              `json:"stage_type"`
	ContentHash string              `json:"content_hash"`
	Sources     []demandSourceEntry `json:"sources"`
}

// configSources returns the configured registry, or the shipped table.
func (s *Server) configSources() *configsource.Registry {
	if s.cfg.ConfigSources != nil {
		return s.cfg.ConfigSources
	}
	return configsource.Default()
}

// normalizeDemandSource maps one runner-reported entry onto the closed
// vocabulary, fail-closed. ok=false drops the entry (a field outside the
// charset or over the length bound). A source outside {spec, host_fallback,
// default}, or spec without a stage | workflow level, becomes unreported —
// never honoured. Level survives only on spec; Variable only on host_fallback
// and only within the variable charset and length bound.
func normalizeDemandSource(in bundle.DemandSourceEvidence) (demandSourceEntry, bool) {
	if len(in.Field) > demandSourceTokenMaxBytes || !configsource.ValidField(in.Field) {
		return demandSourceEntry{}, false
	}
	out := demandSourceEntry{Field: in.Field, DeclaredUnhonored: in.DeclaredUnhonored}
	switch in.Source {
	case configsource.SourceSpec:
		if in.Level == configsource.LevelStage || in.Level == configsource.LevelWorkflow {
			out.Source, out.Level = configsource.SourceSpec, in.Level
		} else {
			out.Source = configsource.SourceUnreported
		}
	case configsource.SourceHostFallback:
		out.Source = configsource.SourceHostFallback
		if len(in.Variable) <= demandSourceTokenMaxBytes && configsource.ValidVariable(in.Variable) {
			out.Variable = in.Variable
		}
	case configsource.SourceDefault:
		out.Source = configsource.SourceDefault
	default:
		out.Source = configsource.SourceUnreported
	}
	return out, true
}

// hasRunnerEntries reports whether reg registers any runner field, so an
// upload without a reported member can skip the stage lookup when nothing
// could be synthesized.
func hasRunnerEntries(reg *configsource.Registry) bool {
	for _, e := range reg.Entries() {
		if e.Process == configsource.ProcessRunner {
			return true
		}
	}
	return false
}

// demandSourcesStage loads the uploading stage and requires it to belong to
// runID (the writeTraceAccepted #5587 precedent). It WARN-logs a named reason
// and reports ok=false on a nil RunRepo, a failed lookup or a stage of another
// run.
func (s *Server) demandSourcesStage(ctx context.Context, runID, stageID uuid.UUID) (*run.Stage, bool) {
	warn := func(reason string, err error) {
		args := []any{"run_id", runID.String(), "stage_id", stageID.String(), "reason", reason}
		if err != nil {
			args = append(args, "error", err.Error())
		}
		s.cfg.Logger.Warn("demand sources: stage unresolved; recording no demand_sources_recorded", args...)
	}
	if s.cfg.RunRepo == nil {
		warn("run_repo_unconfigured", nil)
		return nil, false
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil {
		warn("stage_lookup_failed", err)
		return nil, false
	}
	if stage == nil || stage.RunID != runID {
		warn("stage_not_in_run", nil)
		return nil, false
	}
	return stage, true
}

// recordDemandSources appends one demand_sources_recorded row for a raw trace
// bundle. The trace handler calls it inside its raw-variant guard right after
// recordGateIsolation.
//
// It loads the stage itself and records NOTHING (WARN, named reason) on a nil
// RunRepo, a failed lookup or a stage of another run. Reported entries are
// normalized fail-closed (normalizeDemandSource) and capped at 32 BEFORE
// synthesis; then every registered runner field for the stage's kind that the
// kept entries do not name is appended as unreported — a missing or
// unparsable gate_evidence, a missing member and an omitted field all count,
// so an older runner's field reads unreported and never honoured. The row is
// appended only when the list is non-empty, deduplicated on (stage_id,
// content_hash).
//
// Best-effort throughout — the bundle is already stored and audited: a failed
// dedup read WARN-logs and appends anyway; a failed marshal or append
// WARN-logs. Nothing unwinds the upload.
func (s *Server) recordDemandSources(ctx context.Context, runID, stageID uuid.UUID, contentHash string, bundleBytes []byte) {
	if s.cfg.AuditRepo == nil {
		return
	}
	var reported []bundle.DemandSourceEvidence
	ev, err := bundle.ExtractGateEvidence(bundleBytes)
	switch {
	case err == nil:
		reported = ev.DemandSources
	case !errors.Is(err, bundle.ErrNoGateEvidence):
		s.cfg.Logger.Warn("demand sources: extract gate evidence failed; treating every registered field as unreported",
			"run_id", runID.String(), "stage_id", stageID.String(), "error", err.Error())
	}
	reg := s.configSources()
	if len(reported) == 0 && !hasRunnerEntries(reg) {
		return
	}
	stage, ok := s.demandSourcesStage(ctx, runID, stageID)
	if !ok {
		return
	}

	sources := make([]demandSourceEntry, 0, len(reported))
	named := map[string]bool{}
	for _, in := range reported {
		if len(sources) == demandSourcesReportedCap {
			break
		}
		e, keep := normalizeDemandSource(in)
		if !keep {
			continue
		}
		sources = append(sources, e)
		named[e.Field] = true
	}
	for _, e := range reg.RunnerEntriesFor(stage.Type) {
		if !named[e.Field] {
			sources = append(sources, demandSourceEntry{Field: e.Field, Source: configsource.SourceUnreported})
			named[e.Field] = true
		}
	}
	if len(sources) == 0 {
		return
	}
	if s.demandSourcesAlreadyRecorded(ctx, runID, stageID, contentHash) {
		return
	}
	payload, err := json.Marshal(demandSourcesRecordedPayload{
		StageID:     stageID.String(),
		StageType:   string(stage.Type),
		ContentHash: contentHash,
		Sources:     sources,
	})
	if err != nil {
		s.cfg.Logger.Warn("demand sources: marshal payload failed",
			"run_id", runID.String(), "stage_id", stageID.String(), "error", err.Error())
		return
	}
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryDemandSourcesRecorded,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.Warn("demand sources: append demand_sources_recorded failed",
			"run_id", runID.String(), "stage_id", stageID.String(), "error", err.Error())
	}
}

// demandSourcesAlreadyRecorded reports whether a demand_sources_recorded row
// for the same (stage_id, content_hash) is already on the run's chain. A read
// failure reports false (append anyway — a duplicate is harmless to the
// newest-per-stage gate view; a lost record is not).
func (s *Server) demandSourcesAlreadyRecorded(ctx context.Context, runID, stageID uuid.UUID, contentHash string) bool {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryDemandSourcesRecorded)
	if err != nil {
		s.cfg.Logger.Warn("demand sources: dedup read failed; appending without dedup",
			"run_id", runID.String(), "stage_id", stageID.String(), "error", err.Error())
		return false
	}
	for _, e := range entries {
		var p struct {
			StageID     string `json:"stage_id"`
			ContentHash string `json:"content_hash"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if p.StageID == stageID.String() && p.ContentHash == contentHash {
			return true
		}
	}
	return false
}

// gateViewDemandSources is the gate view's demand_sources block (ADR-161 D6,
// #5996): the NEWEST demand_sources_recorded row per stage, in sequence order.
type gateViewDemandSources struct {
	Stages []gateViewDemandSourcesStage `json:"stages"`
}

// gateViewDemandSourcesStage is one stage's newest recorded demand sources.
type gateViewDemandSourcesStage struct {
	StageID    string              `json:"stage_id"`
	Sequence   int64               `json:"sequence"`
	RecordedAt time.Time           `json:"recorded_at"`
	Sources    []demandSourceEntry `json:"sources"`
}

// demandSourcesForRun builds the gate view's demand_sources block. It is
// run-level and ignores the stage_kind filter.
//
// Degradation is visible and wholesale, on the gate_isolation posture: a list
// error, or ANY row whose payload does not decode, returns nil with a
// demand_sources_recorded history_gaps entry and history_incomplete — never a
// block built from a partial read, which could show a stage's older sources
// in place of an unreadable newer row. No AuditRepo, or no rows, returns nil
// with no gap (the key is absent).
func (s *Server) demandSourcesForRun(ctx context.Context, runID uuid.UUID, resp *gateViewResponse) *gateViewDemandSources {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	gap := func(what string, err error) *gateViewDemandSources {
		s.cfg.Logger.Warn("gate-view: "+what+"; omitting demand_sources block",
			"run_id", runID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapDemandSources)
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryDemandSourcesRecorded)
	if err != nil {
		return gap("list demand_sources_recorded failed", err)
	}
	if len(entries) == 0 {
		return nil
	}
	// ListForRunByCategory is sequence-ascending, so a later row for the same
	// stage replaces the earlier one in place.
	var stages []gateViewDemandSourcesStage
	index := map[string]int{}
	for _, e := range entries {
		var p demandSourcesRecordedPayload
		if uerr := json.Unmarshal(e.Payload, &p); uerr != nil {
			return gap("decode demand_sources_recorded payload failed", uerr)
		}
		row := gateViewDemandSourcesStage{
			StageID:    p.StageID,
			Sequence:   e.Sequence,
			RecordedAt: e.Timestamp,
			Sources:    p.Sources,
		}
		if row.Sources == nil {
			row.Sources = []demandSourceEntry{}
		}
		if i, seen := index[p.StageID]; seen {
			stages[i] = row
			continue
		}
		index[p.StageID] = len(stages)
		stages = append(stages, row)
	}
	sort.SliceStable(stages, func(i, j int) bool { return stages[i].Sequence < stages[j].Sequence })
	return &gateViewDemandSources{Stages: stages}
}
