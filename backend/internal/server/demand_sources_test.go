package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/configsource"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Demand-source record (ADR-161 D6 / #5996), server half.
//
// COUNTERFACTUAL CONVENTION: every arm guarding a control asserts COMMITTED
// STATE (the stored demand_sources_recorded rows and their sources), never a
// log line alone or an error identity.

// dsProbeEntry is a registered runner field the shared golden does NOT report,
// so every implement-stage upload must synthesize it as unreported.
var dsProbeEntry = configsource.Entry{
	Variable:   "FISHHAWK_DEMAND_PROBE",
	Field:      "stages[].demand_probe",
	Process:    configsource.ProcessRunner,
	StageKinds: []run.StageType{run.StageTypeImplement},
}

// dsRegistry builds a validated registry over entries.
func dsRegistry(t *testing.T, entries ...configsource.Entry) *configsource.Registry {
	t.Helper()
	reg, err := configsource.NewRegistry(entries...)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

// dsGolden reads the SHARED cross-module golden
// testdata/wire/demand_sources_evidence.json — the exact bytes the runner
// marshals into gate_evidence.demand_sources.
func dsGolden(t *testing.T) json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "demand_sources_evidence.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	var m struct {
		DemandSources json.RawMessage `json:"demand_sources"`
	}
	if err := json.Unmarshal(b, &m); err != nil || len(m.DemandSources) == 0 {
		t.Fatalf("decode shared wire fixture: %v (member %q)", err, m.DemandSources)
	}
	return m.DemandSources
}

// dsEvidence composes a gate_evidence payload whose demand_sources member is
// the given entries.
func dsEvidence(t *testing.T, entries any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"demand_sources": entries})
	if err != nil {
		t.Fatalf("marshal gate_evidence: %v", err)
	}
	return string(b)
}

// dsSetup returns a trace server wired with a RunRepo holding one run and one
// stage of kind, plus the registry reg.
func dsSetup(t *testing.T, kind run.StageType, reg *configsource.Registry) (*Server, *signingFake, *auditFake, *fakeRepo, uuid.UUID, uuid.UUID) {
	t.Helper()
	s, sf, _, au := newTraceServer(t)
	repo := newFakeRepo()
	runID := seedGateRun(t, repo)
	stage, err := repo.CreateStage(context.Background(), run.CreateStageParams{RunID: runID, Sequence: 1, Type: kind})
	if err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	s.cfg.RunRepo = repo
	s.cfg.ConfigSources = reg
	return s, sf, au, repo, runID, stage.ID
}

// dsRows returns every appended demand_sources_recorded row.
func dsRows(au *auditFake) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, p := range au.appended {
		if p.Category == CategoryDemandSourcesRecorded {
			out = append(out, p)
		}
	}
	return out
}

// dsOnlyRow asserts exactly one row and decodes it.
func dsOnlyRow(t *testing.T, au *auditFake) demandSourcesRecordedPayload {
	t.Helper()
	rows := dsRows(au)
	if len(rows) != 1 {
		t.Fatalf("demand_sources_recorded rows = %d, want 1", len(rows))
	}
	var p demandSourcesRecordedPayload
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return p
}

// dsLogs swaps in a captured logger.
func dsLogs(s *Server) *bytes.Buffer {
	var buf bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &buf
}

func TestRecordDemandSources_RecordsReportedSources(t *testing.T) {
	s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t))
	priv, _ := sf.issue(t, runID)
	golden := dsGolden(t)
	body := gateIsolationBundle(t, nil, `{"demand_sources":`+string(golden)+`}`)
	if w := shipRequest(t, s, runID, stageID, "raw", priv, body, ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	rows := dsRows(au)
	if len(rows) != 1 || rows[0].StageID == nil || *rows[0].StageID != stageID {
		t.Fatalf("rows = %+v, want one row scoped to stage %s", rows, stageID)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rows[0].Payload, &raw); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var got, want any
	_ = json.Unmarshal(raw["sources"], &got)
	_ = json.Unmarshal(golden, &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sources = %s, want the golden as sent %s", raw["sources"], golden)
	}
	p := dsOnlyRow(t, au)
	if p.StageID != stageID.String() || p.StageType != "implement" || p.ContentHash != sha256Hex(body) {
		t.Errorf("coordinates = (%q, %q, %q), want (%s, implement, %s)", p.StageID, p.StageType, p.ContentHash, stageID, sha256Hex(body))
	}
}

// TestRecordDemandSources_RawVariantOnly pins the raw-variant guard placement.
func TestRecordDemandSources_RawVariantOnly(t *testing.T) {
	s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t, dsProbeEntry))
	priv, _ := sf.issue(t, runID)
	body := gateIsolationBundle(t, nil, `{"demand_sources":`+string(dsGolden(t))+`}`)
	if w := shipRequest(t, s, runID, stageID, "redacted", priv, body, ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	if rows := dsRows(au); len(rows) != 0 {
		t.Fatalf("redacted upload recorded %d rows, want 0", len(rows))
	}
}

// TestRecordDemandSources_OlderRunnerReadsUnreported: a registered implement
// field the runner did not report reads unreported, never spec. Deleting the
// synthesis loop records no row; deleting the stage-kind filter records one on
// the plan stage.
func TestRecordDemandSources_OlderRunnerReadsUnreported(t *testing.T) {
	cases := []struct {
		name     string
		evidence string
	}{
		{"gate_evidence without the member", ""}, // filled below: isolation only
		{"no gate_evidence at all", "-"},
		{"unparsable gate_evidence", "[1,2]"},
		{"member omits the field", `{"demand_sources":[{"field":"verify.timeout_seconds","source":"default"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := tc.evidence
			switch ev {
			case "":
				ev = isolationOnlyEvidence(t, "fallback")
			case "-":
				ev = ""
			}
			s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t, dsProbeEntry))
			priv, _ := sf.issue(t, runID)
			if w := shipRequest(t, s, runID, stageID, "raw", priv, gateIsolationBundle(t, nil, ev), ""); w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			p := dsOnlyRow(t, au)
			last := p.Sources[len(p.Sources)-1]
			if last != (demandSourceEntry{Field: dsProbeEntry.Field, Source: configsource.SourceUnreported}) {
				t.Errorf("sources = %+v, want the registered field last as unreported", p.Sources)
			}
			for _, e := range p.Sources {
				if e.Field == dsProbeEntry.Field && e.Source == configsource.SourceSpec {
					t.Errorf("registered field recorded as spec: %+v", e)
				}
			}
		})
	}

	t.Run("plan stage records nothing", func(t *testing.T) {
		s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypePlan, dsRegistry(t, dsProbeEntry))
		priv, _ := sf.issue(t, runID)
		if w := shipRequest(t, s, runID, stageID, "raw", priv, gateIsolationBundle(t, nil, isolationOnlyEvidence(t, "fallback")), ""); w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		if rows := dsRows(au); len(rows) != 0 {
			t.Fatalf("plan stage recorded %d rows for an implement-only field, want 0", len(rows))
		}
	})
}

// TestRecordDemandSources_UnknownSourceRecordedUnreported: sources outside the
// vocabulary, and spec without a valid level, are recorded unreported.
func TestRecordDemandSources_UnknownSourceRecordedUnreported(t *testing.T) {
	s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t))
	priv, _ := sf.issue(t, runID)
	ev := dsEvidence(t, []map[string]any{
		{"field": "a.honoured", "source": "honoured"},
		{"field": "a.nolevel", "source": "spec"},
		{"field": "a.badlevel", "source": "spec", "level": "repository"},
		{"field": "a.empty", "source": ""},
	})
	if w := shipRequest(t, s, runID, stageID, "raw", priv, gateIsolationBundle(t, nil, ev), ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	want := []demandSourceEntry{
		{Field: "a.honoured", Source: "unreported"},
		{Field: "a.nolevel", Source: "unreported"},
		{Field: "a.badlevel", Source: "unreported"},
		{Field: "a.empty", Source: "unreported"},
	}
	if got := dsOnlyRow(t, au).Sources; !reflect.DeepEqual(got, want) {
		t.Errorf("sources = %+v, want %+v", got, want)
	}
}

// TestRecordDemandSources_BoundsAndDropsMalformed pins the per-entry
// normalization: a malformed field drops the entry, a malformed or overlong
// variable is omitted from host_fallback, a variable or level outside its
// source is dropped, and at most 32 reported entries are kept.
func TestRecordDemandSources_BoundsAndDropsMalformed(t *testing.T) {
	t.Run("malformed tokens", func(t *testing.T) {
		s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t))
		priv, _ := sf.issue(t, runID)
		long := "a" + strings.Repeat("b", demandSourceTokenMaxBytes)
		ev := dsEvidence(t, []map[string]any{
			{"field": "Bad-Field", "source": "default"},
			{"field": long, "source": "default"},
			{"field": "h.badvar", "source": "host_fallback", "variable": "lower_case"},
			{"field": "h.longvar", "source": "host_fallback", "variable": "FISHHAWK_" + strings.Repeat("X", demandSourceTokenMaxBytes)},
			{"field": "h.goodvar", "source": "host_fallback", "variable": "FISHHAWK_GATE_MEMORY", "level": "stage"},
			{"field": "s.var", "source": "spec", "level": "workflow", "variable": "FISHHAWK_GATE_MEMORY"},
			{"field": "d.level", "source": "default", "level": "stage", "variable": "FISHHAWK_X", "declared_unhonored": true},
		})
		if w := shipRequest(t, s, runID, stageID, "raw", priv, gateIsolationBundle(t, nil, ev), ""); w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		want := []demandSourceEntry{
			{Field: "h.badvar", Source: "host_fallback"},
			{Field: "h.longvar", Source: "host_fallback"},
			{Field: "h.goodvar", Source: "host_fallback", Variable: "FISHHAWK_GATE_MEMORY"},
			{Field: "s.var", Source: "spec", Level: "workflow"},
			{Field: "d.level", Source: "default", DeclaredUnhonored: true},
		}
		if got := dsOnlyRow(t, au).Sources; !reflect.DeepEqual(got, want) {
			t.Errorf("sources =\n%+v\nwant\n%+v", got, want)
		}
	})

	t.Run("at most 32 reported", func(t *testing.T) {
		s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t))
		priv, _ := sf.issue(t, runID)
		entries := make([]map[string]any, 40)
		for i := range entries {
			entries[i] = map[string]any{"field": fmt.Sprintf("f%02d", i), "source": "default"}
		}
		if w := shipRequest(t, s, runID, stageID, "raw", priv, gateIsolationBundle(t, nil, dsEvidence(t, entries)), ""); w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		got := dsOnlyRow(t, au).Sources
		if len(got) != demandSourcesReportedCap || got[0].Field != "f00" || got[31].Field != "f31" {
			t.Fatalf("kept %d entries (%+v), want the first 32", len(got), got)
		}
	})
}

// TestRecordDemandSources_CapBeforeSynthesis (approval condition C2): 40
// reported entries with one registered field missing yield 32 reported + 1
// unreported — the cap bounds the REPORTED entries before synthesis, and a
// registered field cut by the cap reads unreported.
func TestRecordDemandSources_CapBeforeSynthesis(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reportedAt int // -1: the registered field is not reported at all
	}{
		{"registered field not reported", -1},
		{"registered field cut by the cap", 36},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t, dsProbeEntry))
			priv, _ := sf.issue(t, runID)
			entries := make([]map[string]any, 40)
			for i := range entries {
				entries[i] = map[string]any{"field": fmt.Sprintf("f%02d", i), "source": "spec", "level": "stage"}
			}
			if tc.reportedAt >= 0 {
				entries[tc.reportedAt]["field"] = dsProbeEntry.Field
			}
			if w := shipRequest(t, s, runID, stageID, "raw", priv, gateIsolationBundle(t, nil, dsEvidence(t, entries)), ""); w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			got := dsOnlyRow(t, au).Sources
			if len(got) != demandSourcesReportedCap+1 {
				t.Fatalf("kept %d entries, want 32 reported + 1 unreported", len(got))
			}
			for i, e := range got[:demandSourcesReportedCap] {
				if e.Source != configsource.SourceSpec || e.Field != fmt.Sprintf("f%02d", i) {
					t.Fatalf("entry %d = %+v, want reported f%02d as spec", i, e, i)
				}
			}
			if last := got[demandSourcesReportedCap]; last != (demandSourceEntry{Field: dsProbeEntry.Field, Source: configsource.SourceUnreported}) {
				t.Errorf("entry 32 = %+v, want the registered field as unreported", last)
			}
		})
	}
}

// TestRecordDemandSources_DedupsSameBundle: a re-POST of the same raw bundle
// leaves one row; a different bundle for the stage appends its own.
func TestRecordDemandSources_DedupsSameBundle(t *testing.T) {
	s, sf, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t, dsProbeEntry))
	priv, _ := sf.issue(t, runID)
	body := gateIsolationBundle(t, nil, `{"demand_sources":`+string(dsGolden(t))+`}`)
	for i := 0; i < 2; i++ {
		if w := shipRequest(t, s, runID, stageID, "raw", priv, body, ""); w.Code != http.StatusAccepted {
			t.Fatalf("POST %d status = %d:\n%s", i, w.Code, w.Body.String())
		}
	}
	if rows := dsRows(au); len(rows) != 1 {
		t.Fatalf("rows after a re-POST = %d, want 1", len(rows))
	}
	other := gateIsolationBundle(t, map[string]any{"attempt": 2}, `{"demand_sources":`+string(dsGolden(t))+`}`)
	if w := shipRequest(t, s, runID, stageID, "raw", priv, other, ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	if rows := dsRows(au); len(rows) != 2 {
		t.Fatalf("rows after a different bundle = %d, want 2", len(rows))
	}
}

// TestRecordDemandSources_DedupReadErrorStillRecords: a failed dedup read
// appends anyway (a lost record is worse than a duplicate).
func TestRecordDemandSources_DedupReadErrorStillRecords(t *testing.T) {
	s, _, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t, dsProbeEntry))
	au.listByCategoryErrCategory = CategoryDemandSourcesRecorded
	s.recordDemandSources(context.Background(), runID, stageID, "h", gateIsolationBundle(t, nil, ""))
	if rows := dsRows(au); len(rows) != 1 {
		t.Fatalf("rows after a failed dedup read = %d, want 1", len(rows))
	}
}

// TestRecordDemandSources_NoRowWhenNothingApplies: an empty registry and no
// member append nothing.
func TestRecordDemandSources_NoRowWhenNothingApplies(t *testing.T) {
	for name, ev := range map[string]string{
		"no gate_evidence":    "",
		"member absent":       "-",
		"empty member":        `{"demand_sources":[]}`,
		"every entry dropped": `{"demand_sources":[{"field":"Bad","source":"spec","level":"stage"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if ev == "-" {
				ev = isolationOnlyEvidence(t, "container")
			}
			s, _, au, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t))
			s.recordDemandSources(context.Background(), runID, stageID, "h", gateIsolationBundle(t, nil, ev))
			if rows := dsRows(au); len(rows) != 0 {
				t.Fatalf("rows = %d, want 0", len(rows))
			}
		})
	}
}

// dsGetStageRepo overrides GetStage with a fixed result.
type dsGetStageRepo struct {
	*fakeRepo
	stage *run.Stage
	err   error
}

func (r *dsGetStageRepo) GetStage(context.Context, uuid.UUID) (*run.Stage, error) {
	return r.stage, r.err
}

// TestRecordDemandSources_StageUnresolvedRecordsNothing (approval condition
// C1): a nil RunRepo, a failed lookup or a stage of another run WARN-logs a
// named reason and records NOTHING — no reported entry, no synthesis. The
// lookup-error fixture returns a SAME-RUN implement stage alongside the error,
// so only the error check stands between it and a row.
func TestRecordDemandSources_StageUnresolvedRecordsNothing(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		wire   func(s *Server, repo *fakeRepo, runID, stageID uuid.UUID)
	}{
		{"nil run repo", "run_repo_unconfigured", func(s *Server, _ *fakeRepo, _, _ uuid.UUID) {
			s.cfg.RunRepo = nil
		}},
		{"lookup error", "stage_lookup_failed", func(s *Server, repo *fakeRepo, runID, stageID uuid.UUID) {
			s.cfg.RunRepo = &dsGetStageRepo{fakeRepo: repo, err: errors.New("stage read: connection reset"),
				stage: &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement}}
		}},
		{"stage of another run", "stage_not_in_run", func(s *Server, repo *fakeRepo, _, stageID uuid.UUID) {
			s.cfg.RunRepo = &dsGetStageRepo{fakeRepo: repo,
				stage: &run.Stage{ID: stageID, RunID: uuid.New(), Type: run.StageTypeImplement}}
		}},
		{"nil stage", "stage_not_in_run", func(s *Server, repo *fakeRepo, _, _ uuid.UUID) {
			s.cfg.RunRepo = &dsGetStageRepo{fakeRepo: repo}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, au, repo, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t, dsProbeEntry))
			tc.wire(s, repo, runID, stageID)
			logs := dsLogs(s)
			body := gateIsolationBundle(t, nil, `{"demand_sources":`+string(dsGolden(t))+`}`)
			s.recordDemandSources(context.Background(), runID, stageID, "h", body)
			if rows := dsRows(au); len(rows) != 0 {
				t.Fatalf("rows = %d, want 0 when the stage is unresolved", len(rows))
			}
			if !strings.Contains(logs.String(), "reason="+tc.reason) {
				t.Errorf("log = %q, want a WARN naming reason=%s", logs.String(), tc.reason)
			}
		})
	}
}

// TestRecordDemandSources_NilAuditRepoIsSafe: no AuditRepo records nothing and
// does not panic.
func TestRecordDemandSources_NilAuditRepoIsSafe(t *testing.T) {
	s, _, _, _, runID, stageID := dsSetup(t, run.StageTypeImplement, dsRegistry(t, dsProbeEntry))
	s.cfg.AuditRepo = nil
	s.recordDemandSources(context.Background(), runID, stageID, "h", gateIsolationBundle(t, nil, ""))
}

// TestRecordDemandSources_DefaultRegistryWhenUnset: a nil ConfigSources reads
// the shipped table.
func TestRecordDemandSources_DefaultRegistryWhenUnset(t *testing.T) {
	s, _, _, _, _, _ := dsSetup(t, run.StageTypeImplement, nil)
	if got := s.configSources(); got != configsource.Default() {
		t.Fatalf("configSources() = %p, want configsource.Default() %p", got, configsource.Default())
	}
}

// TestRecordDemandSources_ShippedScopedPrepassEntry drives the SHIPPED table
// (nil ConfigSources reads configsource.Default()) through a real raw trace
// upload, with the first shipped entry, executor.verify.scoped_prepass
// (E118.30 / #6000), named from the shared fixture
// testdata/wire/scoped_prepass_demand.json.
//
// A gate-less implement stage (no verify command, so the runner never
// resolves the field and ships no gate_evidence) records exactly
// {field, unreported} — EXPECTED for a gate-less stage, not a sign of an
// older runner. A runner that resolved the spec value records spec/stage, and
// a plan stage records no row. With the shipped entry removed, the gate-less
// arm records no row at all.
func TestRecordDemandSources_ShippedScopedPrepassEntry(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "scoped_prepass_demand.json"))
	if err != nil {
		t.Fatalf("read shared scoped_prepass demand fixture: %v", err)
	}
	var demand struct {
		Field    string `json:"field"`
		Variable string `json:"variable"`
	}
	if err := json.Unmarshal(b, &demand); err != nil || demand.Field == "" {
		t.Fatalf("decode fixture: %v (%+v)", err, demand)
	}
	upload := func(t *testing.T, kind run.StageType, evidence string) *auditFake {
		t.Helper()
		s, sf, au, _, runID, stageID := dsSetup(t, kind, nil)
		priv, _ := sf.issue(t, runID)
		if w := shipRequest(t, s, runID, stageID, "raw", priv, gateIsolationBundle(t, nil, evidence), ""); w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		return au
	}

	t.Run("gate-less implement stage records unreported", func(t *testing.T) {
		p := dsOnlyRow(t, upload(t, run.StageTypeImplement, ""))
		want := []demandSourceEntry{{Field: demand.Field, Source: configsource.SourceUnreported}}
		if !reflect.DeepEqual(p.Sources, want) || p.StageType != "implement" {
			t.Errorf("row = %+v, want implement with exactly %+v", p, want)
		}
	})
	t.Run("spec-resolved implement stage records spec", func(t *testing.T) {
		ev := dsEvidence(t, []map[string]any{{"field": demand.Field, "source": "spec", "level": "stage"}})
		p := dsOnlyRow(t, upload(t, run.StageTypeImplement, ev))
		want := []demandSourceEntry{{Field: demand.Field, Source: configsource.SourceSpec, Level: configsource.LevelStage}}
		if !reflect.DeepEqual(p.Sources, want) {
			t.Errorf("sources = %+v, want exactly %+v", p.Sources, want)
		}
	})
	t.Run("host-fallback implement stage records the variable", func(t *testing.T) {
		ev := dsEvidence(t, []map[string]any{{"field": demand.Field, "source": "host_fallback", "variable": demand.Variable}})
		p := dsOnlyRow(t, upload(t, run.StageTypeImplement, ev))
		want := []demandSourceEntry{{Field: demand.Field, Source: configsource.SourceHostFallback, Variable: demand.Variable}}
		if !reflect.DeepEqual(p.Sources, want) {
			t.Errorf("sources = %+v, want exactly %+v", p.Sources, want)
		}
	})
	t.Run("plan stage records no row", func(t *testing.T) {
		if rows := dsRows(upload(t, run.StageTypePlan, "")); len(rows) != 0 {
			t.Fatalf("plan stage recorded %d rows for the implement-only shipped field, want 0", len(rows))
		}
	})
}
