package plan_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
)

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return b
}

// --- Happy paths ---

func TestParse_Example(t *testing.T) {
	p, err := plan.Parse(readFixture(t, "valid/example.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.PlanVersion != "standard_v1" {
		t.Errorf("PlanVersion = %q", p.PlanVersion)
	}
	if p.TicketReference.Type != plan.TicketTypeGitHubIssue {
		t.Errorf("TicketReference.Type = %q", p.TicketReference.Type)
	}
	if p.GeneratedBy.Agent != "claude-code" {
		t.Errorf("Agent = %q", p.GeneratedBy.Agent)
	}
	if p.GeneratedBy.Timestamp.IsZero() {
		t.Error("Timestamp should parse to a non-zero time.Time")
	}
	if got, want := p.GeneratedBy.Timestamp.UTC(), time.Date(2026, 4, 30, 14, 22, 11, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Timestamp = %v, want %v", got, want)
	}
	if got, want := len(p.Scope.Files), 2; got != want {
		t.Errorf("scope.files len = %d, want %d", got, want)
	}
	if p.Scope.Files[0].Operation != plan.FileOpCreate {
		t.Errorf("first file op = %q", p.Scope.Files[0].Operation)
	}
	if got, want := len(p.Approach), 2; got != want {
		t.Errorf("approach len = %d, want %d", got, want)
	}
	if p.Approach[0].Step != 1 {
		t.Errorf("first step = %d", p.Approach[0].Step)
	}
}

func TestValidate_Example(t *testing.T) {
	if err := plan.Validate(readFixture(t, "valid/example.json")); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- ParseError cases ---

func TestParse_Empty(t *testing.T) {
	_, err := plan.Parse(nil)
	var pe *plan.ParseError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *ParseError", err)
	}
}

func TestParse_Whitespace(t *testing.T) {
	_, err := plan.Parse([]byte("   \n\t  "))
	var pe *plan.ParseError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *ParseError", err)
	}
}

func TestParse_MalformedJSON(t *testing.T) {
	_, err := plan.Parse([]byte(`{"plan_version": "standard_v1",`))
	var pe *plan.ParseError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *ParseError", err)
	}
}

// --- SchemaError cases ---

func TestParse_MissingPlanVersion(t *testing.T) {
	_, err := plan.Parse([]byte(`{
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"}
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

func TestParse_WrongPlanVersion(t *testing.T) {
	_, err := plan.Parse([]byte(`{
  "plan_version": "v999",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"}
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

func TestParse_UnknownFileOperation(t *testing.T) {
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "rename"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"}
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

func TestParse_EmptyApproach(t *testing.T) {
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [],
  "verification": {"test_strategy": "x", "rollback_plan": "x"}
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

func TestParse_AdditionalPropertyRejected(t *testing.T) {
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"},
  "extra_field": "not allowed"
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

func TestParse_NonRFC3339Timestamp(t *testing.T) {
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "yesterday"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"}
}`))
	// JSON Schema's "format: date-time" is annotation-only by default in
	// many validators. If the schema we ship asserts it, this test
	// passes via *SchemaError; if not, the typed json.Unmarshal of
	// time.Time will fail in Parse and surface as an internal error.
	// Either path is acceptable; we just require the call to fail.
	if err == nil {
		t.Fatal("expected error on non-RFC-3339 timestamp")
	}
	var se *plan.SchemaError
	var pe *plan.ParseError
	if !errors.As(err, &se) && !errors.As(err, &pe) && !strings.Contains(err.Error(), "decode to Plan") {
		t.Errorf("err = %v, want *SchemaError, *ParseError, or internal decode error", err)
	}
}

// --- Validate-only path ---

func TestValidate_ReturnsSameErrorAsParseSchemaPath(t *testing.T) {
	bad := []byte(`{"plan_version": "standard_v1"}`) // missing required fields
	if err := plan.Validate(bad); err == nil {
		t.Fatal("Validate(bad) should error")
	}
	if _, err := plan.Parse(bad); err == nil {
		t.Fatal("Parse(bad) should error")
	}
}

// --- Error formatting + unwrap ---

func TestParseError_FormatsMessageWithPrefix(t *testing.T) {
	err := &plan.ParseError{Msg: "broken"}
	if got, want := err.Error(), "plan: parse: broken"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestParseError_FormatsCauseWhenMsgEmpty(t *testing.T) {
	cause := errors.New("syntax error at line 4")
	err := &plan.ParseError{Cause: cause}
	if got := err.Error(); !strings.Contains(got, "syntax error") {
		t.Errorf("Error() = %q, want it to contain the cause", got)
	}
}

func TestParseError_UnknownErrorWhenBothEmpty(t *testing.T) {
	err := &plan.ParseError{}
	if got, want := err.Error(), "plan: parse: unknown error"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestParseError_UnwrapExposesCause(t *testing.T) {
	cause := errors.New("eof")
	err := &plan.ParseError{Cause: cause}
	if !errors.Is(err, cause) {
		t.Errorf("errors.Is should resolve through Unwrap")
	}
}

func TestSchemaError_FormatsPathAndMessage(t *testing.T) {
	err := &plan.SchemaError{Path: "/scope/files/0", Message: "missing 'path'"}
	if got, want := err.Error(), "plan: schema: /scope/files/0: missing 'path'"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// marshalFixture marshals a fixture map to JSON, failing the test on error.
func marshalFixture(t *testing.T, m map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// --- predicted_runtime_minutes / predicted_runtime_confidence schema errors ---

func TestParse_MissingPredictedRuntimeMinutes(t *testing.T) {
	// Regression guard: plans produced before this PR (without the new required
	// fields) fail validation after deploy — this is the intentional breaking change.
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"},
  "predicted_runtime_confidence": "medium"
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

func TestParse_MissingPredictedRuntimeConfidence(t *testing.T) {
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"},
  "predicted_runtime_minutes": 10
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

// --- Pre-D2 shape regression guard ---

func TestParse_PreD2Shape_NoRuntimeFields_IsSchemaError(t *testing.T) {
	// Explicit regression guard: the pre-D2 wire format (no predicted_runtime_minutes
	// or predicted_runtime_confidence) must be rejected as *SchemaError after this PR.
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"}
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("pre-D2 plan shape should produce *SchemaError, got %v", err)
	}
}

// --- decomposition schema errors ---

func TestParse_DecompositionOneSubPlan_IsSchemaError(t *testing.T) {
	// minItems:2 violation — a single sub-plan is rejected structurally.
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "too big",
			"sub_plans": []any{
				map[string]any{
					"title": "Part A", "scope_hint": "first half",
					"predicted_runtime_minutes": 10, "predicted_runtime_confidence": "medium",
				},
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

// --- decomposition happy path ---

func TestParse_DecompositionTwoSubPlans_Succeeds(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Decomposed()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Decomposition == nil {
		t.Fatal("Decomposition should be non-nil")
	}
	if got, want := len(p.Decomposition.SubPlans), 2; got != want {
		t.Errorf("sub_plans len = %d, want %d", got, want)
	}
}

// TestParse_OverCap_RoundTrips covers the additive optional over_cap hint
// (#2053): a plan with over_cap:true decodes and round-trips into the typed
// Plan.OverCap. NOTE: decoding this flag is NOT what triggers the plan-gate
// over-cap advisory — that advisory is count-derived in the server's
// runPlanWarnings (len(scope.files) > resolved cap) and never reads OverCap.
// This test pins the decode/round-trip contract only, not the detection
// contract; a future editor must not mistake it for the latter. over_cap:true
// parses cleanly WITHOUT a split_proposal: over_cap is hint-only and
// semanticCheck enforces no over_cap ⇒ split_proposal coupling (#2055 fixup).
func TestParse_OverCap_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["over_cap"] = true
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !p.OverCap {
		t.Error("OverCap = false, want true after decoding over_cap:true")
	}
}

// TestParse_WithoutOverCap_StillValidates confirms the field is optional: a
// plan that omits over_cap validates and decodes to the zero value (#2053).
func TestParse_WithoutOverCap_StillValidates(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.OverCap {
		t.Error("OverCap = true, want false when over_cap is omitted")
	}
}

// TestParse_SubPlanScope_RoundTrips covers the additive per-sub-plan
// scope field (#676): a decomposition whose sub_plans carry their own
// scope.files validates against the schema and decodes into the typed
// SubPlanSummary.Scope.
func TestParse_SubPlanScope_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				map[string]any{
					"title": "Part A", "scope_hint": "first slice",
					"scope": map[string]any{
						"files": []any{
							map[string]any{"path": "pkg/a/a.go", "operation": "create"},
						},
					},
					"predicted_runtime_minutes": 10, "predicted_runtime_confidence": "high",
				},
				map[string]any{
					"title": "Part B", "scope_hint": "second slice",
					"scope": map[string]any{
						"files": []any{
							map[string]any{"path": "pkg/b/b.go", "operation": "modify"},
						},
					},
					"predicted_runtime_minutes": 15, "predicted_runtime_confidence": "medium",
				},
			},
		}
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	subs := p.Decomposition.SubPlans
	if subs[0].Scope == nil {
		t.Fatal("sub_plans[0].Scope should be non-nil")
	}
	if got, want := len(subs[0].Scope.Files), 1; got != want {
		t.Fatalf("sub_plans[0].Scope.Files len = %d, want %d", got, want)
	}
	if got, want := subs[0].Scope.Files[0].Path, "pkg/a/a.go"; got != want {
		t.Errorf("sub_plans[0].Scope.Files[0].Path = %q, want %q", got, want)
	}
	// Each slice carries its own disjoint scope — both round-trip into the
	// typed SubPlanSummary.Scope (per-slice scope is now mandatory, #1669).
	if subs[1].Scope == nil {
		t.Fatal("sub_plans[1].Scope should be non-nil")
	}
	if got, want := subs[1].Scope.Files[0].Path, "pkg/b/b.go"; got != want {
		t.Errorf("sub_plans[1].Scope.Files[0].Path = %q, want %q", got, want)
	}
}

// TestParse_DecompositionOneSliceMissingScope_IsSemanticError covers the
// #1669 gate at its narrowest: a two-slice decomposition where exactly ONE
// slice omits scope.files is rejected, and the error names only the offending
// slice (not the scoped sibling).
func TestParse_DecompositionOneSliceMissingScope_IsSemanticError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				subPlanWithScope("alpha slice", "first", "backend/internal/server/a.go"),
				map[string]any{
					"title": "omega slice", "scope_hint": "second",
					"predicted_runtime_minutes": 5, "predicted_runtime_confidence": "low",
				},
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "omega slice") {
		t.Errorf("SemanticError should name the unscoped slice, got %q", se.Error())
	}
	if strings.Contains(se.Error(), "alpha slice") {
		t.Errorf("SemanticError should NOT name the already-scoped slice, got %q", se.Error())
	}
}

// --- model_recommendation (#1013) ---

// TestParse_ModelRecommendation_RoundTrips covers the additive top-level
// model_recommendation: a plan carrying it validates and decodes all three
// fields into the typed Plan.ModelRecommendation.
func TestParse_ModelRecommendation_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["model_recommendation"] = map[string]any{
			"implement_model":     "claude-opus-4-8",
			"rationale":           "cross-layer change with non-trivial seams",
			"complexity_assessed": "high",
		}
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.ModelRecommendation == nil {
		t.Fatal("ModelRecommendation should be non-nil")
	}
	if got, want := p.ModelRecommendation.ImplementModel, "claude-opus-4-8"; got != want {
		t.Errorf("ImplementModel = %q, want %q", got, want)
	}
	if got, want := p.ModelRecommendation.Rationale, "cross-layer change with non-trivial seams"; got != want {
		t.Errorf("Rationale = %q, want %q", got, want)
	}
	if got, want := p.ModelRecommendation.ComplexityAssessed, plan.ComplexityHigh; got != want {
		t.Errorf("ComplexityAssessed = %q, want %q", got, want)
	}
}

// TestParse_WithoutModelRecommendation_StillValidates confirms the field is
// additive-optional: the minimal valid plan (no recommendation) parses and the
// typed field is nil. Failure here would indicate an accidental required
// promotion.
func TestParse_WithoutModelRecommendation_StillValidates(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.ModelRecommendation != nil {
		t.Errorf("ModelRecommendation = %+v, want nil (field omitted)", p.ModelRecommendation)
	}
}

// --- surface_sweep_exemptions (#1544) ---

// TestParse_SurfaceSweepExemptions_RoundTrips covers the additive top-level
// surface_sweep_exemptions array: a plan carrying it validates against the
// schema and decodes each {pattern, sibling, reason} into the typed
// Plan.SurfaceSweepExemptions.
func TestParse_SurfaceSweepExemptions_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["surface_sweep_exemptions"] = []any{
			map[string]any{
				"pattern": "actor @-mention render surfaces",
				"sibling": "backend/internal/issuecomment/notifier.go",
				"reason":  "system-actor render adds no @-mention, so the notifier peer needs no change",
			},
		}
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got, want := len(p.SurfaceSweepExemptions), 1; got != want {
		t.Fatalf("SurfaceSweepExemptions len = %d, want %d", got, want)
	}
	e := p.SurfaceSweepExemptions[0]
	if e.Pattern != "actor @-mention render surfaces" {
		t.Errorf("Pattern = %q", e.Pattern)
	}
	if e.Sibling != "backend/internal/issuecomment/notifier.go" {
		t.Errorf("Sibling = %q", e.Sibling)
	}
	if e.Reason != "system-actor render adds no @-mention, so the notifier peer needs no change" {
		t.Errorf("Reason = %q", e.Reason)
	}
}

// TestParse_WithoutSurfaceSweepExemptions_StillValidates confirms the field
// is additive-optional: the minimal valid plan (no exemptions) parses and the
// typed slice is nil. Failure here would indicate an accidental required
// promotion.
func TestParse_WithoutSurfaceSweepExemptions_StillValidates(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.SurfaceSweepExemptions != nil {
		t.Errorf("SurfaceSweepExemptions = %+v, want nil (field omitted)", p.SurfaceSweepExemptions)
	}
}

// TestParse_SurfaceSweepExemptionMissingReason_IsSchemaError pins the
// required-fields contract on the exemption $def: an entry omitting reason
// (the load-bearing challengeable justification) is rejected at validation.
func TestParse_SurfaceSweepExemptionMissingReason_IsSchemaError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["surface_sweep_exemptions"] = []any{
			map[string]any{
				"pattern": "actor @-mention render surfaces",
				"sibling": "backend/internal/issuecomment/notifier.go",
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError for a missing required reason", err)
	}
}

// --- scope_removals (#2516) ---

// TestParse_ScopeRemovals_RoundTrips covers the additive top-level
// scope_removals array: a plan carrying it validates against the schema and
// STRICT-decodes (DisallowUnknownFields) each {path, reason} into the typed
// Plan.ScopeRemovals. The strict decode is the point — without the struct
// field a schema-admitted plan would fail to parse.
func TestParse_ScopeRemovals_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["scope_removals"] = []any{
			map[string]any{
				"path":   "backend/internal/server/legacy_shim.go",
				"reason": "the constraint replaces the shim with the direct call path",
			},
			map[string]any{
				"path":   "backend/internal/server/legacy_shim_test.go",
				"reason": "its subject file is dropped by this revision",
			},
		}
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got, want := len(p.ScopeRemovals), 2; got != want {
		t.Fatalf("ScopeRemovals len = %d, want %d", got, want)
	}
	if p.ScopeRemovals[0].Path != "backend/internal/server/legacy_shim.go" {
		t.Errorf("ScopeRemovals[0].Path = %q", p.ScopeRemovals[0].Path)
	}
	if p.ScopeRemovals[0].Reason != "the constraint replaces the shim with the direct call path" {
		t.Errorf("ScopeRemovals[0].Reason = %q", p.ScopeRemovals[0].Reason)
	}
	if p.ScopeRemovals[1].Path != "backend/internal/server/legacy_shim_test.go" {
		t.Errorf("ScopeRemovals[1].Path = %q", p.ScopeRemovals[1].Path)
	}
}

// TestParse_WithoutScopeRemovals_StillValidates confirms the field is
// additive-optional: the minimal valid plan parses and the typed slice is nil
// (so it marshals back out omitted, per the omitempty tag). Failure here
// would indicate an accidental required promotion.
func TestParse_WithoutScopeRemovals_StillValidates(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.ScopeRemovals != nil {
		t.Errorf("ScopeRemovals = %+v, want nil (field omitted)", p.ScopeRemovals)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Contains(raw, []byte("scope_removals")) {
		t.Errorf("re-marshalled plan carries scope_removals; omitempty is not holding: %s", raw)
	}
}

// TestParse_ScopeRemovalMissingReason_IsSchemaError pins the required-fields
// contract on the scope-removal $def: an entry omitting reason (the
// load-bearing challengeable justification a reviewer reads) is rejected at
// validation, so a declaration can never suppress a refusal wordlessly.
func TestParse_ScopeRemovalMissingReason_IsSchemaError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["scope_removals"] = []any{
			map[string]any{"path": "backend/internal/server/legacy_shim.go"},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError for a missing required reason", err)
	}
}

// TestParse_SubPlanModelRecommendation_RoundTrips covers the per-child
// recommendation: a sub-plan carrying model_recommendation decodes into the
// typed SubPlanSummary.ModelRecommendation, while a sibling without it decodes
// to nil (additive-optional, per-slice).
func TestParse_SubPlanModelRecommendation_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				map[string]any{
					"title": "Part A", "scope_hint": "first slice",
					"scope": map[string]any{"files": []any{
						map[string]any{"path": "pkg/a/a.go", "operation": "modify"},
					}},
					"predicted_runtime_minutes": 10, "predicted_runtime_confidence": "high",
					"model_recommendation": map[string]any{
						"implement_model":     "claude-sonnet-4-6",
						"rationale":           "mechanical slice",
						"complexity_assessed": "low",
					},
				},
				map[string]any{
					"title": "Part B", "scope_hint": "second slice",
					"scope": map[string]any{"files": []any{
						map[string]any{"path": "pkg/b/b.go", "operation": "modify"},
					}},
					"predicted_runtime_minutes": 15, "predicted_runtime_confidence": "medium",
				},
			},
		}
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	subs := p.Decomposition.SubPlans
	if subs[0].ModelRecommendation == nil {
		t.Fatal("sub_plans[0].ModelRecommendation should be non-nil")
	}
	if got, want := subs[0].ModelRecommendation.ImplementModel, "claude-sonnet-4-6"; got != want {
		t.Errorf("sub_plans[0].ModelRecommendation.ImplementModel = %q, want %q", got, want)
	}
	if got, want := subs[0].ModelRecommendation.ComplexityAssessed, plan.ComplexityLow; got != want {
		t.Errorf("sub_plans[0].ModelRecommendation.ComplexityAssessed = %q, want %q", got, want)
	}
	if subs[1].ModelRecommendation != nil {
		t.Errorf("sub_plans[1].ModelRecommendation = %+v, want nil (field omitted)", subs[1].ModelRecommendation)
	}
}

// TestParse_ModelRecommendation_BadComplexity_IsSchemaError locks the closed
// complexity_assessed enum: an out-of-set value is rejected structurally.
func TestParse_ModelRecommendation_BadComplexity_IsSchemaError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["model_recommendation"] = map[string]any{
			"implement_model":     "claude-opus-4-8",
			"rationale":           "x",
			"complexity_assessed": "extreme",
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

// TestParse_ModelRecommendation_MissingImplementModel_IsSchemaError confirms
// the three fields are required WHEN the object is present (additive at the
// top level, complete within): a recommendation without its load-bearing
// implement_model is rejected.
func TestParse_ModelRecommendation_MissingImplementModel_IsSchemaError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["model_recommendation"] = map[string]any{
			"rationale":           "x",
			"complexity_assessed": "low",
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

// --- decomposition semantic errors ---

func TestParse_DecompositionDuplicateTitles_IsSemanticError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "too big",
			"sub_plans": []any{
				map[string]any{
					"title": "Same Title", "scope_hint": "first",
					"predicted_runtime_minutes": 5, "predicted_runtime_confidence": "low",
				},
				map[string]any{
					"title": "Same Title", "scope_hint": "second",
					"predicted_runtime_minutes": 5, "predicted_runtime_confidence": "low",
				},
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "duplicate title") {
		t.Errorf("SemanticError message should mention duplicate title, got %q", se.Error())
	}
}

// subPlanWithScope builds a sub_plans entry whose scope.files lists the given
// modify-operation paths.
func subPlanWithScope(title, hint string, paths ...string) map[string]any {
	files := make([]any, len(paths))
	for i, p := range paths {
		files[i] = map[string]any{"path": p, "operation": "modify"}
	}
	return map[string]any{
		"title": title, "scope_hint": hint,
		"scope":                        map[string]any{"files": files},
		"predicted_runtime_minutes":    5,
		"predicted_runtime_confidence": "low",
	}
}

// TestParse_DecompositionCrossSliceSharedFile_IsSemanticError covers #1062:
// two sub-plans whose declared scope.files share a path are rejected because
// the non-owning slice's edit to that file would be drift-excluded.
func TestParse_DecompositionCrossSliceSharedFile_IsSemanticError(t *testing.T) {
	const shared = "backend/internal/server/server.go"
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				subPlanWithScope("slice 1", "first", shared, "backend/internal/server/a.go"),
				subPlanWithScope("slice 2", "second", shared, "backend/internal/server/b.go"),
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), shared) {
		t.Errorf("SemanticError message should name the shared path %q, got %q", shared, se.Error())
	}
	if !strings.Contains(se.Error(), "slice 1") || !strings.Contains(se.Error(), "slice 2") {
		t.Errorf("SemanticError message should name both slices, got %q", se.Error())
	}
}

// TestParse_DecompositionDisjointSliceScopes_Succeeds confirms the check does
// not fire when each slice scopes a distinct set of files.
func TestParse_DecompositionDisjointSliceScopes_Succeeds(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				subPlanWithScope("slice 1", "first", "backend/internal/server/a.go"),
				subPlanWithScope("slice 2", "second", "backend/internal/server/b.go"),
			},
		}
	})
	if _, err := plan.Parse(marshalFixture(t, m)); err != nil {
		t.Fatalf("Parse disjoint-slice decomposition: %v", err)
	}
}

// TestParse_DecompositionAllSlicesMissingScope_IsSemanticError is the #1669
// gate: a decomposition where EVERY sub-plan omits scope.files (the old
// full-scope-inheritance shape that made every fan-out child implement the
// whole plan) is now rejected, and the error names each offending slice.
func TestParse_DecompositionAllSlicesMissingScope_IsSemanticError(t *testing.T) {
	// Build the old full-scope-inheritance shape directly: two slices, neither
	// declaring scope.files (planfixture.Decomposed applies its opts inside
	// Valid, before the decomposition is added, so it can't strip per-slice
	// scope — hence the inline fixture).
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "scope exceeded single-stage budget",
			"sub_plans": []any{
				map[string]any{
					"title": "Part A", "scope_hint": "a",
					"predicted_runtime_minutes": 10, "predicted_runtime_confidence": "medium",
				},
				map[string]any{
					"title": "Part B", "scope_hint": "b",
					"predicted_runtime_minutes": 10, "predicted_runtime_confidence": "medium",
				},
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "Part A") || !strings.Contains(se.Error(), "Part B") {
		t.Errorf("SemanticError should name every unscoped slice, got %q", se.Error())
	}
	if !strings.Contains(se.Error(), "scope.files") {
		t.Errorf("SemanticError should mention scope.files, got %q", se.Error())
	}
}

// TestParse_DecompositionFullyScopedMultiSlice_Succeeds is the positive path:
// a three-slice decomposition where every slice declares its own disjoint
// scope.files parses cleanly under the #1669 gate.
func TestParse_DecompositionFullyScopedMultiSlice_Succeeds(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				subPlanWithScope("slice 1", "first", "backend/internal/a/a.go"),
				subPlanWithScope("slice 2", "second", "backend/internal/b/b.go"),
				subPlanWithScope("slice 3", "third", "backend/internal/c/c.go"),
			},
		}
	})
	if _, err := plan.Parse(marshalFixture(t, m)); err != nil {
		t.Fatalf("Parse fully-scoped multi-slice decomposition: %v", err)
	}
}

// TestParse_DecompositionSingleSliceRepeatedPath_Succeeds confirms only
// distinct slices trip the check: one slice listing the same path twice is a
// single claimant, not a cross-slice conflict.
func TestParse_DecompositionSingleSliceRepeatedPath_Succeeds(t *testing.T) {
	const dup = "backend/internal/server/server.go"
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				subPlanWithScope("slice 1", "first", dup, dup),
				subPlanWithScope("slice 2", "second", "backend/internal/server/b.go"),
			},
		}
	})
	if _, err := plan.Parse(marshalFixture(t, m)); err != nil {
		t.Fatalf("Parse single-slice repeated-path decomposition: %v", err)
	}
}

// --- depends_on / plan.Waves (#1258) ---

// subPlanDep builds a minimal sub_plans entry with an optional depends_on.
// A nil deps slice omits the field entirely (additive-optional path). Each
// entry declares a distinct per-slice scope.files (derived from the unique
// title) so the decomposition satisfies the mandatory-per-slice-scope gate
// (#1669); depends_on tests exercise Waves, not the scope check.
func subPlanDep(title string, deps []int) map[string]any {
	sp := map[string]any{
		"title": title, "scope_hint": title,
		"scope": map[string]any{"files": []any{
			map[string]any{"path": "pkg/" + title + "/" + title + ".go", "operation": "modify"},
		}},
		"predicted_runtime_minutes": 5, "predicted_runtime_confidence": "low",
	}
	if deps != nil {
		anyDeps := make([]any, len(deps))
		for i, d := range deps {
			anyDeps[i] = d
		}
		sp["depends_on"] = anyDeps
	}
	return sp
}

// decompositionWith wraps the given sub_plans entries in a plan fixture.
func decompositionWith(subPlans ...map[string]any) []byte {
	entries := make([]any, len(subPlans))
	for i, sp := range subPlans {
		entries[i] = sp
	}
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split with dependencies",
			"sub_plans": entries,
		}
	})
	b, _ := json.Marshal(m)
	return b
}

// TestParse_DependsOn_RoundTrips covers the additive depends_on field: a
// decomposition whose sub_plans carry depends_on validates and decodes into
// the typed SubPlanSummary.DependsOn, while a sibling that omits it decodes to
// a nil slice (additive-optional).
func TestParse_DependsOn_RoundTrips(t *testing.T) {
	data := decompositionWith(
		subPlanDep("A", nil),
		subPlanDep("B", nil),
		subPlanDep("C", []int{0, 1}),
	)
	p, err := plan.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	subs := p.Decomposition.SubPlans
	if subs[0].DependsOn != nil {
		t.Errorf("sub_plans[0].DependsOn = %v, want nil (field omitted)", subs[0].DependsOn)
	}
	if got, want := subs[2].DependsOn, []int{0, 1}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("sub_plans[2].DependsOn = %v, want %v", got, want)
	}
}

// TestWaves_BackCompat_SingleWave covers the back-compat collapse: a
// decomposition with no depends_on anywhere yields a single wave containing
// every index in ascending order.
func TestWaves_BackCompat_SingleWave(t *testing.T) {
	d := &plan.Decomposition{SubPlans: []plan.SubPlanSummary{
		{Title: "A"}, {Title: "B"}, {Title: "C"},
	}}
	waves, err := plan.Waves(d)
	if err != nil {
		t.Fatalf("Waves: %v", err)
	}
	if got, want := waves, [][]int{{0, 1, 2}}; !equalWaves(got, want) {
		t.Errorf("Waves = %v, want %v", got, want)
	}
}

// TestWaves_MultiWaveDAG covers the happy multi-wave path: independent 0 and 1,
// 2 depends on 0, and 3 depends on 1 and 2 layers into [[0,1],[2],[3]].
func TestWaves_MultiWaveDAG(t *testing.T) {
	d := &plan.Decomposition{SubPlans: []plan.SubPlanSummary{
		{Title: "A"},
		{Title: "B"},
		{Title: "C", DependsOn: []int{0}},
		{Title: "D", DependsOn: []int{1, 2}},
	}}
	waves, err := plan.Waves(d)
	if err != nil {
		t.Fatalf("Waves: %v", err)
	}
	if got, want := waves, [][]int{{0, 1}, {2}, {3}}; !equalWaves(got, want) {
		t.Errorf("Waves = %v, want %v", got, want)
	}
}

// TestWaves_NilAndEmpty covers the defensive guard: a nil decomposition and an
// empty sub_plans list both return (nil, nil).
func TestWaves_NilAndEmpty(t *testing.T) {
	if waves, err := plan.Waves(nil); err != nil || waves != nil {
		t.Errorf("Waves(nil) = (%v, %v), want (nil, nil)", waves, err)
	}
	if waves, err := plan.Waves(&plan.Decomposition{}); err != nil || waves != nil {
		t.Errorf("Waves(empty) = (%v, %v), want (nil, nil)", waves, err)
	}
}

// TestParse_DependsOn_Cycle_IsSemanticError covers cycle detection: 0 depends
// on 1 and 1 depends on 0 is rejected as a *SemanticError naming the cyclic
// indices.
func TestParse_DependsOn_Cycle_IsSemanticError(t *testing.T) {
	data := decompositionWith(
		subPlanDep("A", []int{1}),
		subPlanDep("B", []int{0}),
	)
	_, err := plan.Parse(data)
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "cycle") {
		t.Errorf("SemanticError message should mention a cycle, got %q", se.Error())
	}
}

// TestParse_DependsOn_OutOfRange_IsSemanticError covers the out-of-range guard:
// a depends_on index >= len(sub_plans) is rejected as a *SemanticError.
func TestParse_DependsOn_OutOfRange_IsSemanticError(t *testing.T) {
	data := decompositionWith(
		subPlanDep("A", nil),
		subPlanDep("B", []int{99}),
	)
	_, err := plan.Parse(data)
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "out of range") {
		t.Errorf("SemanticError message should mention out of range, got %q", se.Error())
	}
}

// TestParse_DependsOn_SelfIndex_IsSemanticError covers the self-dependency
// guard: a node depending on its own index is rejected as a *SemanticError.
func TestParse_DependsOn_SelfIndex_IsSemanticError(t *testing.T) {
	data := decompositionWith(
		subPlanDep("A", []int{0}),
		subPlanDep("B", nil),
	)
	_, err := plan.Parse(data)
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "itself") {
		t.Errorf("SemanticError message should mention self-dependency, got %q", se.Error())
	}
}

// TestParse_DependsOn_NegativeIndex_IsSchemaError confirms a negative index is
// caught structurally by the schema (items minimum 0), surfacing as a
// *SchemaError rather than reaching the semantic Waves check.
func TestParse_DependsOn_NegativeIndex_IsSchemaError(t *testing.T) {
	data := decompositionWith(
		subPlanDep("A", nil),
		subPlanDep("B", []int{-1}),
	)
	_, err := plan.Parse(data)
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

// equalWaves reports whether two wave slices are element-wise equal.
func equalWaves(a, b [][]int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				return false
			}
		}
	}
	return true
}

// --- Warnings ---

func TestWarnings_SubPlanSumLessThanParent_Explicit(t *testing.T) {
	p, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"},
  "predicted_runtime_minutes": 30,
  "predicted_runtime_confidence": "medium",
  "decomposition": {
    "rationale": "split",
    "sub_plans": [
      {"title": "Part A", "scope_hint": "a", "scope": {"files": [{"path": "a.go", "operation": "create"}]}, "predicted_runtime_minutes": 8, "predicted_runtime_confidence": "medium"},
      {"title": "Part B", "scope_hint": "b", "scope": {"files": [{"path": "b.go", "operation": "create"}]}, "predicted_runtime_minutes": 6, "predicted_runtime_confidence": "medium"}
    ]
  }
}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	warns := plan.Warnings(p)
	if len(warns) == 0 {
		t.Fatal("expected at least one warning when sub-plan sum < parent runtime")
	}
}

func TestWarnings_SubPlanSumGeParent_NoWarnings(t *testing.T) {
	p, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": [{"step": 1, "description": "x"}],
  "verification": {"test_strategy": "x", "rollback_plan": "x"},
  "predicted_runtime_minutes": 10,
  "predicted_runtime_confidence": "medium",
  "decomposition": {
    "rationale": "split",
    "sub_plans": [
      {"title": "Part A", "scope_hint": "a", "scope": {"files": [{"path": "a.go", "operation": "create"}]}, "predicted_runtime_minutes": 8, "predicted_runtime_confidence": "medium"},
      {"title": "Part B", "scope_hint": "b", "scope": {"files": [{"path": "b.go", "operation": "create"}]}, "predicted_runtime_minutes": 6, "predicted_runtime_confidence": "medium", "depends_on": [0]}
    ]
  }
}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if warns := plan.Warnings(p); len(warns) != 0 {
		t.Errorf("expected no warnings when sub-plan sum >= parent, got %v", warns)
	}
}

// TestWarnings_MultiSliceAllEmptyDependsOn covers the #1679 advisory: a
// multi-slice decomposition where every sub_plan omits depends_on is flagged
// as a soft warning (never a *SemanticError) because such a decomposition
// dispatches every slice in parallel in wave 0, so a producer->consumer chain
// would fail typecheck on the not-yet-integrated symbol.
func TestWarnings_MultiSliceAllEmptyDependsOn(t *testing.T) {
	data := decompositionWith(
		subPlanWithScope("slice 1", "first", "backend/internal/a/a.go"),
		subPlanWithScope("slice 2", "second", "backend/internal/b/b.go"),
	)
	p, err := plan.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	warns := plan.Warnings(p)
	found := false
	for _, w := range warns {
		if strings.Contains(w, "none declares depends_on") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected all-empty-depends_on advisory, got %v", warns)
	}
}

// TestWarnings_MultiSliceWithDependsOnEdge_NoFire confirms the advisory does
// not fire when at least one sub_plan declares depends_on.
func TestWarnings_MultiSliceWithDependsOnEdge_NoFire(t *testing.T) {
	data := decompositionWith(
		subPlanDep("A", nil),
		subPlanDep("B", []int{0}),
	)
	p, err := plan.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	for _, w := range plan.Warnings(p) {
		if strings.Contains(w, "none declares depends_on") {
			t.Errorf("advisory should not fire when a depends_on edge is present, got %v", w)
		}
	}
}

// TestWarnings_SingleSliceDecomposition_NoFire confirms the advisory does not
// fire for a single-slice decomposition — there is no wave-ordering risk with
// only one slice. The standard_v1 schema requires >= 2 sub_plans, so this
// case is built directly against the Plan struct (as TestWaves_BackCompat_*
// does above) rather than through Parse.
func TestWarnings_SingleSliceDecomposition_NoFire(t *testing.T) {
	p := &plan.Plan{
		PredictedRuntimeMinutes: 5,
		Decomposition: &plan.Decomposition{
			SubPlans: []plan.SubPlanSummary{
				{Title: "slice 1", PredictedRuntimeMinutes: 5},
			},
		},
	}
	for _, w := range plan.Warnings(p) {
		if strings.Contains(w, "none declares depends_on") {
			t.Errorf("advisory should not fire for a single-slice decomposition, got %v", w)
		}
	}
}

func TestWarnings_ExpensiveTestStrategy(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
		runtime  int
		wantWarn bool
	}{
		{
			name:     "count100_race_fullrepo_low_runtime",
			strategy: "go test -count 100 -race ./...",
			runtime:  10,
			wantWarn: true,
		},
		{
			name:     "race_fullrepo_low_runtime",
			strategy: "go test -race ./...",
			runtime:  5,
			wantWarn: true,
		},
		{
			name:     "count100_high_runtime",
			strategy: "go test -count 100 ./internal/foo/...",
			runtime:  25,
			wantWarn: false,
		},
		{
			name:     "no_expensive_flags",
			strategy: "go test ./internal/foo/...",
			runtime:  5,
			wantWarn: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &plan.Plan{
				Verification:            plan.Verification{TestStrategy: tc.strategy},
				PredictedRuntimeMinutes: tc.runtime,
			}
			warns := plan.Warnings(p)
			hasWarn := false
			for _, w := range warns {
				if strings.Contains(w, "expensive gate") {
					hasWarn = true
					break
				}
			}
			if hasWarn != tc.wantWarn {
				t.Errorf("wantWarn=%v hasWarn=%v strategy=%q runtime=%d warns=%v",
					tc.wantWarn, hasWarn, tc.strategy, tc.runtime, warns)
			}
		})
	}
}

func TestSchemaError_MultiViolation(t *testing.T) {
	// approach must be an array of step-objects; verification must be an
	// object. Providing bare strings for both should produce violations at
	// both /approach and /verification rather than only the first one.
	_, err := plan.Parse([]byte(`{
  "plan_version": "standard_v1",
  "ticket_reference": {"type": "github_issue", "url": "https://x", "id": "x"},
  "generated_by": {"agent": "a", "model": "m", "timestamp": "2026-01-01T00:00:00Z"},
  "summary": "x",
  "scope": {"files": [{"path": "a.go", "operation": "create"}]},
  "approach": "should be an array",
  "verification": "should be an object",
  "predicted_runtime_minutes": 10,
  "predicted_runtime_confidence": "medium"
}`))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
	hasApproach := false
	hasVerification := false
	for _, v := range se.Violations {
		if v.Path == "/approach" {
			hasApproach = true
		}
		if v.Path == "/verification" {
			hasVerification = true
		}
	}
	if !hasApproach {
		t.Errorf("Violations missing /approach entry; got %+v", se.Violations)
	}
	if !hasVerification {
		t.Errorf("Violations missing /verification entry; got %+v", se.Violations)
	}
}

func TestSemanticError_FormatsMessage(t *testing.T) {
	err := &plan.SemanticError{Message: "duplicate title \"Foo\""}
	want := "plan: semantic: duplicate title \"Foo\""
	if got := err.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// --- clarification_request sibling (#1057 slice 1) ---

// validClarificationJSON returns a schema-conformant clarification_request
// artifact. The mutate callback can tamper with the decoded map before it is
// re-marshalled, mirroring planfixture.Valid's option style.
func validClarificationJSON(t *testing.T, mutate ...func(map[string]any)) []byte {
	t.Helper()
	m := map[string]any{
		"kind": "clarification_request",
		"ticket_reference": map[string]any{
			"type": "github_issue",
			"url":  "https://github.com/kuhlman-labs/fishhawk/issues/1057",
			"id":   "kuhlman-labs/fishhawk#1057",
		},
		"generated_by": map[string]any{
			"agent":     "claude-code",
			"model":     "claude-opus-4-8",
			"timestamp": "2026-06-13T21:00:00Z",
		},
		"summary": "The issue needs an operator decision not derivable from the codebase.",
		"questions": []any{
			map[string]any{
				"id":                  "store",
				"question":            "Which store backs the limiter?",
				"recommended_default": "in-process",
				"tradeoffs":           "resets on restart vs an added dependency",
			},
			map[string]any{
				"id":                  "policy",
				"question":            "What ceiling?",
				"recommended_default": "60/min",
				"tradeoffs":           "tighter protects, looser permits bursts",
			},
		},
	}
	for _, fn := range mutate {
		fn(m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal clarification fixture: %v", err)
	}
	return b
}

// TestValidateClarificationRequest_StrippedPayloadAccepted pins the
// runner-strip -> backend-strict-validate seam from the backend side (#1837,
// binding approval condition 2). The runner's StripUnknownClarificationProps
// removes undeclared properties at every level of a clarification_request
// (top-level, questions[], ticket_reference, generated_by) so the backend's
// strict (additionalProperties:false) validator accepts an artifact an agent
// emitted with a benign extra field (observed: recommended_default_choice).
//
// The backend cannot import the runner package (module boundary), so this test
// reconstructs both sides against the REAL validator plan.ValidateClarification-
// Request, which compiles the canonical docs/spec-embedded schema — the shared
// contract, not the runner's hand-written mirror struct:
//   - the PRE-strip payload, carrying an unknown prop at every level, is
//     REJECTED (proving the strip is load-bearing, not decorative), and
//   - the POST-strip payload (declared allowlist fields only) is ACCEPTED.
func TestValidateClarificationRequest_StrippedPayloadAccepted(t *testing.T) {
	// Pre-strip: an unknown prop at each of the four filtered levels.
	preStrip := validClarificationJSON(t, func(m map[string]any) {
		m["plan_version"] = "standard_v1" // alien top-level field
		m["ticket_reference"].(map[string]any)["source"] = "linear"
		m["generated_by"].(map[string]any)["temperature"] = 0.2
		m["questions"].([]any)[0].(map[string]any)["recommended_default_choice"] = "in-process"
	})
	if err := plan.ValidateClarificationRequest(preStrip); err == nil {
		t.Fatal("pre-strip payload with unknown props at every level: want strict-validation error, got nil")
	}

	// Post-strip: exactly what StripUnknownClarificationProps yields — the same
	// artifact with the four unknown props removed and every declared field kept.
	postStrip := validClarificationJSON(t)
	if err := plan.ValidateClarificationRequest(postStrip); err != nil {
		t.Fatalf("post-strip payload (declared fields only): want accept, got %v", err)
	}
}

func TestDetectArtifactKind(t *testing.T) {
	k, err := plan.DetectArtifactKind(validClarificationJSON(t))
	if err != nil {
		t.Fatalf("DetectArtifactKind(clarification): %v", err)
	}
	if k != plan.ArtifactKindClarificationRequest {
		t.Errorf("kind = %q, want %q", k, plan.ArtifactKindClarificationRequest)
	}

	// The grooming_report sibling (#2235) is the SECOND additive kind routed
	// by the same discriminator; the plan default below must stay unchanged.
	k, err = plan.DetectArtifactKind(groomingMinimal())
	if err != nil {
		t.Fatalf("DetectArtifactKind(grooming_report): %v", err)
	}
	if k != plan.ArtifactKindGroomingReport {
		t.Errorf("kind = %q, want %q", k, plan.ArtifactKindGroomingReport)
	}

	// The upkeep_report sibling (#3921) is the THIRD additive kind.
	k, err = plan.DetectArtifactKind([]byte(`{"kind":"upkeep_report"}`))
	if err != nil {
		t.Fatalf("DetectArtifactKind(upkeep_report): %v", err)
	}
	if k != plan.ArtifactKindUpkeepReport {
		t.Errorf("kind = %q, want %q", k, plan.ArtifactKindUpkeepReport)
	}

	// The comms_report sibling (#4015) is the FOURTH additive kind.
	k, err = plan.DetectArtifactKind(commsExampleBytes(t))
	if err != nil {
		t.Fatalf("DetectArtifactKind(comms_report): %v", err)
	}
	if k != plan.ArtifactKindCommsReport {
		t.Errorf("kind = %q, want %q", k, plan.ArtifactKindCommsReport)
	}

	k, err = plan.DetectArtifactKind(readFixture(t, "valid/example.json"))
	if err != nil {
		t.Fatalf("DetectArtifactKind(plan): %v", err)
	}
	if k != plan.ArtifactKindPlan {
		t.Errorf("kind = %q, want %q", k, plan.ArtifactKindPlan)
	}

	var perr *plan.ParseError
	if _, err := plan.DetectArtifactKind(nil); !errors.As(err, &perr) {
		t.Errorf("empty: err = %v, want *ParseError", err)
	}
	if _, err := plan.DetectArtifactKind([]byte("{ not json")); !errors.As(err, &perr) {
		t.Errorf("malformed: err = %v, want *ParseError", err)
	}
}

// TestAllArtifactKinds_EnumeratesEveryDeclaredConst is the structural guard
// behind AllArtifactKinds' promise (#2837 C2): a new plan-stage sibling cannot
// be declared without entering the enumeration the cross-sibling settle table
// drives. It parses THIS package's own non-test source — every .go file, not
// just plan.go — so a kind declared in a different file of the package is still
// caught; a single-file scan would fail silently the day the const block is
// split, which is the worst way for a guard to fail.
//
// It fails naming the exact const and the exact file it was found in, so a
// future reader sees what to add to AllArtifactKinds() rather than a bare
// regexp mismatch.
func TestAllArtifactKinds_EnumeratesEveryDeclaredConst(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}

	// Collect every `Ident ArtifactKind = "value"` const declaration's string
	// value across all non-test .go files, mapping value -> declaring file so a
	// failure can name where to look. Enumerating files directly (rather than
	// parser.ParseDir, deprecated in Go 1.25) still covers the whole package.
	fset := token.NewFileSet()
	declared := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, perr := parser.ParseFile(fset, name, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				id, ok := vs.Type.(*ast.Ident)
				if !ok || id.Name != "ArtifactKind" || len(vs.Values) == 0 {
					continue
				}
				lit, ok := vs.Values[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("ArtifactKind const %v has a non-string-literal value in %s; the guard cannot resolve its kind string", vs.Names, name)
				}
				val, uerr := strconv.Unquote(lit.Value)
				if uerr != nil {
					t.Fatalf("unquote ArtifactKind literal %q in %s: %v", lit.Value, name, uerr)
				}
				declared[val] = name
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no ArtifactKind const declarations; the parser or the type name drifted")
	}

	enumerated := map[string]bool{}
	for _, k := range plan.AllArtifactKinds() {
		enumerated[string(k)] = true
	}

	// Every declared const must be enumerated.
	for val, fileName := range declared {
		if !enumerated[val] {
			t.Errorf("ArtifactKind %q declared in %s is missing from plan.AllArtifactKinds(); a new sibling must declare the state its ingest settles to (#2837)", val, fileName)
		}
	}
	// And no enumerated member may lack a declaring const.
	for _, k := range plan.AllArtifactKinds() {
		if _, ok := declared[string(k)]; !ok {
			t.Errorf("plan.AllArtifactKinds() lists %q but no `ArtifactKind = %q` const declares it in the package source", k, string(k))
		}
	}
}

func TestValidateArtifact_RoutesByKind(t *testing.T) {
	if err := plan.ValidateArtifact(validClarificationJSON(t)); err != nil {
		t.Errorf("ValidateArtifact(clarification): %v", err)
	}
	if err := plan.ValidateArtifact(groomingMinimal()); err != nil {
		t.Errorf("ValidateArtifact(grooming_report): %v", err)
	}
	if err := plan.ValidateArtifact(commsExampleBytes(t)); err != nil {
		t.Errorf("ValidateArtifact(comms_report): %v", err)
	}
	if err := plan.ValidateArtifact(readFixture(t, "valid/example.json")); err != nil {
		t.Errorf("ValidateArtifact(plan): %v", err)
	}
	// A comms_report violating ONLY a semantic rule must reach the comms
	// validator: routed to the plan schema it would be a *SchemaError instead.
	notDerived := commsExampleMutated(t, func(m map[string]any) {
		commsDraftAt(m, 0)["id"] = "draft:UR-issue-12"
	})
	var se *plan.SemanticError
	if err := plan.ValidateArtifact(notDerived); !errors.As(err, &se) {
		t.Errorf("ValidateArtifact(comms_report, rule b): err = %v, want *SemanticError", err)
	}
}

// TestParseCommsReport_ErrorTyping pins ParseCommsReport's order and error
// types (#4015): parse, then the embedded comms-report-v1 schema, then the
// strict decode, then CheckCommsReportSemantics.
func TestParseCommsReport_ErrorTyping(t *testing.T) {
	r, err := plan.ParseCommsReport(commsExampleBytes(t))
	if err != nil {
		t.Fatalf("ParseCommsReport(example): %v", err)
	}
	if r.Kind != plan.KindCommsReport || r.ReportVersion != plan.CommsReportVersion {
		t.Errorf("kind/version = %q/%q", r.Kind, r.ReportVersion)
	}
	if len(r.Drafts) != 1 || r.Drafts[0].ID != "draft:UR-issue-12+UR-issue-40" || len(r.NDrift) != 1 || len(r.NotDrafted) != 1 {
		t.Errorf("decoded report = %+v, want the example's one draft, one n_drift, one not_drafted", r)
	}
	if err := plan.ValidateCommsReport(commsExampleBytes(t)); err != nil {
		t.Errorf("ValidateCommsReport(example): %v", err)
	}

	var pe *plan.ParseError
	for name, body := range map[string][]byte{"empty": nil, "blank": []byte("  \n"), "not json": []byte("{ nope")} {
		if _, err := plan.ParseCommsReport(body); !errors.As(err, &pe) {
			t.Errorf("%s: err = %v, want *ParseError", name, err)
		}
	}

	var sch *plan.SchemaError
	extra := commsExampleMutated(t, func(m map[string]any) { m["extra"] = true })
	if _, err := plan.ParseCommsReport(extra); !errors.As(err, &sch) {
		t.Errorf("extra property: err = %v, want *SchemaError", err)
	}
	wrongVersion := commsExampleMutated(t, func(m map[string]any) { m["report_version"] = "comms_report_v2" })
	if _, err := plan.ParseCommsReport(wrongVersion); !errors.As(err, &sch) {
		t.Errorf("wrong report_version: err = %v, want *SchemaError (the schema const is the first line)", err)
	}

	var se *plan.SemanticError
	autonomy := commsExampleMutated(t, func(m map[string]any) {
		commsIssueAt(m, 0)["labels"] = []any{"area:backend", "autonomy:high"}
	})
	if _, err := plan.ParseCommsReport(autonomy); !errors.As(err, &se) || !strings.HasPrefix(se.Message, "/drafts/0/proposed_issue/labels/1:") {
		t.Errorf("autonomy label: err = %v, want *SemanticError at /drafts/0/proposed_issue/labels/1", err)
	}
	if err := plan.ValidateCommsReport(autonomy); !errors.As(err, &se) {
		t.Errorf("ValidateCommsReport(autonomy label): err = %v, want *SemanticError", err)
	}
}

// TestEmbeddedCommsReportSchemaHash pins the advertised hash to the embedded
// mirror's canonical bytes (#4015).
func TestEmbeddedCommsReportSchemaHash(t *testing.T) {
	raw, err := os.ReadFile("schemas/comms-report-v1.schema.json")
	if err != nil {
		t.Fatalf("read mirror: %v", err)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("parse mirror: %v", err)
	}
	canonical, _ := json.Marshal(v)
	sum := sha256.Sum256(canonical)
	if got, want := plan.EmbeddedCommsReportSchemaHash(), hex.EncodeToString(sum[:]); got != want {
		t.Errorf("EmbeddedCommsReportSchemaHash = %s, want %s", got, want)
	}
	if plan.EmbeddedCommsReportSchemaHash() == plan.EmbeddedUpkeepReportSchemaHash() {
		t.Error("comms and upkeep schema hashes are equal; the embed points at the wrong file")
	}
}

func TestParseClarificationRequest_Valid(t *testing.T) {
	cr, err := plan.ParseClarificationRequest(validClarificationJSON(t))
	if err != nil {
		t.Fatalf("ParseClarificationRequest: %v", err)
	}
	if cr.Kind != plan.KindClarificationRequest {
		t.Errorf("Kind = %q", cr.Kind)
	}
	if len(cr.Questions) != 2 {
		t.Fatalf("questions = %d, want 2", len(cr.Questions))
	}
	if cr.Questions[0].ID != "store" || cr.Questions[0].RecommendedDefault != "in-process" {
		t.Errorf("question[0] = %+v", cr.Questions[0])
	}
	if cr.TicketReference.Type != plan.TicketTypeGitHubIssue {
		t.Errorf("ticket type = %q", cr.TicketReference.Type)
	}
}

// TestValidateClarificationRequest_DuplicateID locks the binding-condition
// fix: a duplicate question id must be rejected by the VALIDATE path (not only
// the typed parse path), because operator answers are keyed by id.
func TestValidateClarificationRequest_DuplicateID(t *testing.T) {
	dup := validClarificationJSON(t, func(m map[string]any) {
		qs := m["questions"].([]any)
		qs[1].(map[string]any)["id"] = "store" // collide with questions[0]
	})

	var se *plan.SemanticError
	if err := plan.ValidateClarificationRequest(dup); !errors.As(err, &se) {
		t.Fatalf("ValidateClarificationRequest: err = %v, want *SemanticError", err)
	} else if !strings.Contains(se.Message, "duplicate id") {
		t.Errorf("message = %q, want it to mention duplicate id", se.Message)
	}

	// The discriminating entry point and the typed parse must reject it too.
	if err := plan.ValidateArtifact(dup); !errors.As(err, &se) {
		t.Errorf("ValidateArtifact: err = %v, want *SemanticError", err)
	}
	if _, err := plan.ParseClarificationRequest(dup); !errors.As(err, &se) {
		t.Errorf("ParseClarificationRequest: err = %v, want *SemanticError", err)
	}
}

func TestValidateClarificationRequest_SchemaViolations(t *testing.T) {
	// Missing recommended_default — required by the calibration guard.
	missingDefault := validClarificationJSON(t, func(m map[string]any) {
		q := m["questions"].([]any)[0].(map[string]any)
		delete(q, "recommended_default")
	})
	var se *plan.SchemaError
	if err := plan.ValidateClarificationRequest(missingDefault); !errors.As(err, &se) {
		t.Errorf("missing recommended_default: err = %v, want *SchemaError", err)
	}

	// Wrong discriminator value is rejected by the const constraint.
	badKind := validClarificationJSON(t, func(m map[string]any) {
		m["kind"] = "something_else"
	})
	// DetectArtifactKind routes a non-clarification kind to the plan schema,
	// which rejects it (no plan_version etc). ValidateArtifact must error.
	if err := plan.ValidateArtifact(badKind); err == nil {
		t.Error("ValidateArtifact(bad kind): want error, got nil")
	}

	var pe *plan.ParseError
	if err := plan.ValidateClarificationRequest(nil); !errors.As(err, &pe) {
		t.Errorf("empty: err = %v, want *ParseError", err)
	}
}

// TestPlanSchemaFrozen pins the embedded plan-standard-v1 schema's sha256
// as a drift guard: any byte change (an unintended edit, or a docs/spec
// sync that did not land in the embedded copy) fails this test deliberately.
// The hash is re-pinned only for a sanctioned additive-optional change within
// standard_v1.x, or for an ANNOTATION-only description correction that changes
// no validation behavior — most recently the E85.3 / #4143 top-level
// counterfactuals array and its counterfactual / counterfactual-mutation /
// counterfactual-tests $defs (runner-executed counterfactuals; the 8-entry cap
// and the exactly-one-mutation-form rule are semantic, because maxItems and
// oneOf would reach the derived structured-output schema). Before that: the
// E83.52 / #4085 top-level
// delivery / remaining_scope pair and the root if/then requiring
// remaining_scope when delivery is partial (the planner's declaration that a
// plan delivers only a slice of its triggering issue, so the PR references the
// issue with Refs instead of Closes). Before that: the E78.4 / #3748 top-level
// new_architectural_decision field (the planner's declaration that a plan sets
// new architectural direction, read only by the plan-gate advisory pass and
// never by an enforcement site). Before that: the E72.1 / #3325
// verification.acceptance_surface enum (`none`: the plan's explicit declaration
// that no operator-observable surface exists, which the plan gate reads to omit
// the acceptance stage at approval and semanticCheck rejects alongside any
// drivable criterion). Before that: the #2862 top-level
// raw_predicted_runtime_minutes field (the planner's PRE-calibration runtime
// estimate, which the implement-budget gate reads via Plan.GateRuntimeMinutes as
// max(predicted, raw) so a sub-1.0 fleet calibration factor cannot dissolve a
// required decomposition). Before that: the #2412 top-level irreducible field
// (the structured DECLINE-a-split declaration for a compile-atomic over-cap
// change, which the server gate reads to widen the over-cap reject into an
// advisory). Before that: the #2516 top-level scope_removals
// field (the machine-readable declaration that a revision deliberately drops a
// revision-base-scoped path, which the plan gate's undeclared-narrowing
// refusal subtracts). Before that: the #2347 skip_expected /
// requires_live_validation description fix (their prose still promised the
// all-skip short-circuit produced a "passed" verdict after it began recording
// not_validated; no property, type, or conditional changed). Before that: the
// #2045 acceptance-criterion requires_live_validation marker, the #2055 top-level
// split_proposal over-cap phase-split field, the #2053 top-level over_cap
// planner self-declaration hint, the #1748 acceptance-criterion
// skip_expected / expectation_basis marker, the #1544 top-level
// surface_sweep_exemptions field, and the #1529
// verification.acceptance_criteria / out_of_scope fields. A standard_v1 plan
// that omits the new optional fields must still
// validate unchanged through the plan-only Validate entry point (asserted
// below), which is the proof the change did not break the schema in place.
func TestPlanSchemaFrozen(t *testing.T) {
	const wantHash = "131f1571ec463868332a5d93a616a8b1ef36224cad4d6d1361a61f8d47244d6b"
	b, err := os.ReadFile("schemas/plan-standard-v1.schema.json")
	if err != nil {
		t.Fatalf("read embedded plan schema: %v", err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != wantHash {
		t.Errorf("plan-standard-v1.schema.json sha256 = %s, want %s (the plan schema is frozen — do not edit it)", got, wantHash)
	}

	if err := plan.Validate(readFixture(t, "valid/example.json")); err != nil {
		t.Errorf("standard_v1 plan no longer validates through Validate: %v", err)
	}
}

// --- verification.acceptance_criteria (#1529) ---

// TestParse_AcceptanceCriteria_RoundTrips exercises the full seam (schema →
// JSON-decode → semanticCheck) via plan.Parse on the well-formed fixture,
// asserting the criteria decode faithfully — ids, source values, and the
// *bool Blocking pointer that distinguishes an explicit false from omitted.
func TestParse_AcceptanceCriteria_RoundTrips(t *testing.T) {
	p, err := plan.Parse(readFixture(t, "valid/acceptance-criteria.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ac := p.Verification.AcceptanceCriteria
	if got, want := len(ac), 2; got != want {
		t.Fatalf("acceptance_criteria len = %d, want %d", got, want)
	}
	if got, want := ac[0].ID, "typed-criteria-parse"; got != want {
		t.Errorf("criteria[0].ID = %q, want %q", got, want)
	}
	if got, want := ac[0].Source, plan.CriterionSourceExplicit; got != want {
		t.Errorf("criteria[0].Source = %q, want %q", got, want)
	}
	if ac[0].Blocking != nil {
		t.Errorf("criteria[0].Blocking = %v, want nil (omitted)", *ac[0].Blocking)
	}
	if got, want := ac[1].ID, "blocking-default-applied"; got != want {
		t.Errorf("criteria[1].ID = %q, want %q", got, want)
	}
	if got, want := ac[1].Source, plan.CriterionSourceInferred; got != want {
		t.Errorf("criteria[1].Source = %q, want %q", got, want)
	}
	if ac[1].Rationale == "" {
		t.Error("criteria[1].Rationale should be populated for an inferred criterion")
	}
	if ac[1].Blocking == nil {
		t.Fatal("criteria[1].Blocking should be non-nil (explicit false)")
	}
	if *ac[1].Blocking {
		t.Errorf("criteria[1].Blocking = true, want false")
	}
	if got, want := len(ac[1].Preconditions), 1; got != want {
		t.Errorf("criteria[1].Preconditions len = %d, want %d", got, want)
	}
	if got, want := len(p.Verification.OutOfScope), 1; got != want {
		t.Errorf("out_of_scope len = %d, want %d", got, want)
	}
}

// acceptanceCriteriaOption returns an Option that sets verification's
// acceptance_criteria to the given list of criterion maps.
func acceptanceCriteriaOption(criteria ...map[string]any) func(map[string]any) {
	return func(m map[string]any) {
		v := m["verification"].(map[string]any)
		items := make([]any, len(criteria))
		for i, c := range criteria {
			items[i] = c
		}
		v["acceptance_criteria"] = items
	}
}

// TestParse_AcceptanceCriteria_DuplicateID_IsSemanticError asserts the new
// semanticCheck branch fires on a NON-decomposed plan — a regression guard
// against re-introducing the pre-check early return.
func TestParse_AcceptanceCriteria_DuplicateID_IsSemanticError(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{"id": "dup", "statement": "first", "source": "explicit"},
		map[string]any{"id": "dup", "statement": "second", "source": "explicit"},
	))
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "acceptance_criteria") || !strings.Contains(se.Error(), "duplicate id") {
		t.Errorf("SemanticError should name acceptance_criteria and duplicate id, got %q", se.Error())
	}
}

// TestParse_AcceptanceCriteria_InferredMissingRationale_IsSchemaError asserts
// the schema if/then conditional (source=inferred → rationale required) — a
// schema-level failure distinct from the semantic duplicate-id path.
func TestParse_AcceptanceCriteria_InferredMissingRationale_IsSchemaError(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{"id": "no-rationale", "statement": "inferred but no rationale", "source": "inferred"},
	))
	err := plan.Validate(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
}

// TestParse_NoAcceptanceCriteria_StillValidates is the additive proof: the
// existing example.json fixture (no acceptance_criteria) validates unchanged.
func TestParse_NoAcceptanceCriteria_StillValidates(t *testing.T) {
	if err := plan.Validate(readFixture(t, "valid/example.json")); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- acceptance-criterion skip_expected / expectation_basis (#1748) ---

// TestParse_AcceptanceCriteria_SkipExpectedWithBasis_RoundTrips proves the new
// additive fields ACCEPT and decode: a criterion carrying skip_expected:true
// with a non-empty expectation_basis validates and round-trips through Parse.
func TestParse_AcceptanceCriteria_SkipExpectedWithBasis_RoundTrips(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{
			"id":                "webhook-skip",
			"statement":         "the webhook fires on close",
			"source":            "inferred",
			"rationale":         "external trigger the sandbox cannot produce",
			"skip_expected":     true,
			"expectation_basis": "validated in webhook_integration_test.go with a fake",
		},
	))
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ac := p.Verification.AcceptanceCriteria
	if len(ac) != 1 {
		t.Fatalf("acceptance_criteria len = %d, want 1", len(ac))
	}
	if !ac[0].SkipExpected {
		t.Errorf("criteria[0].SkipExpected = false, want true")
	}
	if got, want := ac[0].ExpectationBasis, "validated in webhook_integration_test.go with a fake"; got != want {
		t.Errorf("criteria[0].ExpectationBasis = %q, want %q", got, want)
	}
}

// --- acceptance-criterion requires_live_validation (#2045) ---

// TestParse_AcceptanceCriteria_RequiresLiveValidation_RoundTrips proves the new
// additive #2045 field ACCEPTS and decodes: a criterion carrying
// requires_live_validation:true (paired, per the planner contract, with
// skip_expected:true + expectation_basis) validates and round-trips through
// Parse into the RequiresLiveValidation struct field.
func TestParse_AcceptanceCriteria_RequiresLiveValidation_RoundTrips(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{
			"id":                       "live-forge-round-trip",
			"statement":                "the GitHub issue is closed on merge",
			"source":                   "inferred",
			"rationale":                "needs a live forge round-trip the sandbox cannot make",
			"requires_live_validation": true,
			"skip_expected":            true,
			"expectation_basis":        "validated in close_integration_test.go with a fake forge",
		},
	))
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ac := p.Verification.AcceptanceCriteria
	if len(ac) != 1 {
		t.Fatalf("acceptance_criteria len = %d, want 1", len(ac))
	}
	if !ac[0].RequiresLiveValidation {
		t.Errorf("criteria[0].RequiresLiveValidation = false, want true")
	}
}

// TestParse_AcceptanceCriteria_UnmarkedLiveValidation_StillValidates is the
// #2045 additive proof: a criterion that omits requires_live_validation entirely
// validates unchanged (the field is a plain optional boolean with no conditional
// attached), so no legacy plan is affected.
func TestParse_AcceptanceCriteria_UnmarkedLiveValidation_StillValidates(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{"id": "no-live", "statement": "GET returns 200", "source": "explicit", "source_ref": "#1"},
	))
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: an unmarked criterion must validate, got %v", err)
	}
	if p.Verification.AcceptanceCriteria[0].RequiresLiveValidation {
		t.Errorf("criteria[0].RequiresLiveValidation = true, want false (unmarked defaults false)")
	}
}

// TestParse_AcceptanceCriteria_UnmarkedLegacy_StillValidates is the binding
// approval-condition proof: a legacy criterion that omits skip_expected entirely
// (and therefore has no expectation_basis) validates successfully — the
// presence-aware if/then never triggers the then-branch when skip_expected is
// absent, so older plans are unaffected.
func TestParse_AcceptanceCriteria_UnmarkedLegacy_StillValidates(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{"id": "legacy", "statement": "GET returns 200", "source": "explicit", "source_ref": "#1"},
	))
	if err := plan.Validate(marshalFixture(t, m)); err != nil {
		t.Fatalf("Validate: an unmarked legacy criterion must validate, got %v", err)
	}
}

// TestParse_AcceptanceCriteria_SkipExpectedMissingBasis_IsSchemaError asserts
// the new presence-aware if/then conditional: skip_expected:true WITHOUT
// expectation_basis is rejected as a *SchemaError.
func TestParse_AcceptanceCriteria_SkipExpectedMissingBasis_IsSchemaError(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{"id": "marked-no-basis", "statement": "webhook fires", "source": "explicit", "source_ref": "#1", "skip_expected": true},
	))
	err := plan.Validate(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError (skip_expected:true requires expectation_basis)", err)
	}
}

// TestParse_AcceptanceCriteria_MisspelledProperty_IsSchemaError asserts a typo'd
// property inside a criterion is still rejected via additionalProperties:false —
// the second allOf branch does not loosen the closed property set.
func TestParse_AcceptanceCriteria_MisspelledProperty_IsSchemaError(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{"id": "typo", "statement": "a thing", "source": "explicit", "source_ref": "#1", "skip_expcted": true},
	))
	err := plan.Validate(marshalFixture(t, m))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError (a misspelled criterion property is rejected)", err)
	}
}

// --- split_proposal (#2055, E50.3) ---

// splitPhase builds one split_proposal phase map with the given title, its own
// scope.files, and optional depends_on indices — the shape the split_proposal
// schema and semanticCheck validate.
func splitPhase(title string, dependsOn []int, paths ...string) map[string]any {
	files := make([]any, len(paths))
	for i, p := range paths {
		files[i] = map[string]any{"path": p, "operation": "modify"}
	}
	ph := map[string]any{
		"title":      title,
		"scope_hint": title + " phase",
		"scope":      map[string]any{"files": files},
	}
	if dependsOn != nil {
		deps := make([]any, len(dependsOn))
		for i, d := range dependsOn {
			deps[i] = d
		}
		ph["depends_on"] = deps
	}
	return ph
}

// threePhaseSplitOption sets a valid expand->migrate->contract split_proposal
// with depends_on edges expand(0) <- migrate(1) <- contract(2), each phase
// carrying its own disjoint scope.files.
func threePhaseSplitOption() planfixture.Option {
	return func(m map[string]any) {
		m["split_proposal"] = map[string]any{
			"rationale": "rename spans more files than the implement-stage cap; split expand->migrate->contract",
			"phases": []any{
				splitPhase("Expand", nil, "backend/internal/storage/run.go"),
				splitPhase("Migrate", []int{0}, "backend/internal/server/reads.go", "backend/internal/server/runs.go"),
				splitPhase("Contract", []int{1}, "backend/internal/db/migrations/0043_drop.sql"),
			},
		}
	}
}

// TestParse_SplitProposal_RoundTrips covers the additive optional
// split_proposal (#2055): a three-phase expand/migrate/contract proposal
// validates against the schema and decodes into the typed Plan.SplitProposal,
// preserving phase titles, per-phase scope.files, and depends_on edges. It also
// re-marshals cleanly (the round-trip the operator-facing surfaces rely on).
func TestParse_SplitProposal_RoundTrips(t *testing.T) {
	m := planfixture.Valid(threePhaseSplitOption())
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.SplitProposal == nil {
		t.Fatal("SplitProposal should be non-nil")
	}
	if p.SplitProposal.Rationale == "" {
		t.Error("SplitProposal.Rationale should be non-empty")
	}
	if got, want := len(p.SplitProposal.Phases), 3; got != want {
		t.Fatalf("phases len = %d, want %d", got, want)
	}
	ph := p.SplitProposal.Phases
	if ph[0].Title != "Expand" || ph[1].Title != "Migrate" || ph[2].Title != "Contract" {
		t.Errorf("phase titles = %q/%q/%q, want Expand/Migrate/Contract", ph[0].Title, ph[1].Title, ph[2].Title)
	}
	if ph[1].Scope == nil || len(ph[1].Scope.Files) != 2 {
		t.Errorf("migrate phase should carry 2 scope files, got %+v", ph[1].Scope)
	}
	if len(ph[1].DependsOn) != 1 || ph[1].DependsOn[0] != 0 {
		t.Errorf("migrate depends_on = %v, want [0]", ph[1].DependsOn)
	}
	if len(ph[2].DependsOn) != 1 || ph[2].DependsOn[0] != 1 {
		t.Errorf("contract depends_on = %v, want [1]", ph[2].DependsOn)
	}
	// Re-marshal must not error (the JSON round-trip operator surfaces use).
	if _, err := json.Marshal(p); err != nil {
		t.Fatalf("re-marshal plan: %v", err)
	}
}

// TestParse_WithoutSplitProposal_StillValidates confirms split_proposal is
// optional: a plan omitting it validates and decodes to a nil SplitProposal.
func TestParse_WithoutSplitProposal_StillValidates(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.SplitProposal != nil {
		t.Errorf("SplitProposal = %+v, want nil when split_proposal is omitted", p.SplitProposal)
	}
}

// TestParse_OverCapWithoutSplitProposal_ParsesCleanly pins the hint-only
// contract (#2055 fixup): a plan self-declaring over_cap:true but omitting
// split_proposal parses WITHOUT error. semanticCheck deliberately enforces no
// over_cap ⇒ split_proposal coupling — that count-blind check rejected under-cap
// plans that merely set the hint, turning the advisory into a server rejection
// across every plan.Parse caller. The authoritative over-cap reject is the
// server-side count-derived overCapSplitRejection gate, which never reads
// over_cap.
func TestParse_OverCapWithoutSplitProposal_ParsesCleanly(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["over_cap"] = true
	})
	if _, err := plan.Parse(marshalFixture(t, m)); err != nil {
		t.Fatalf("Parse: over_cap:true without split_proposal must parse cleanly (hint-only), got %v", err)
	}
}

// TestParse_OverCapWithSplitProposal_Succeeds confirms over_cap:true WITH a
// valid split_proposal also parses cleanly (the structural split checks pass).
func TestParse_OverCapWithSplitProposal_Succeeds(t *testing.T) {
	m := planfixture.Valid(threePhaseSplitOption(), func(m map[string]any) {
		m["over_cap"] = true
	})
	if _, err := plan.Parse(marshalFixture(t, m)); err != nil {
		t.Fatalf("Parse: %v", err)
	}
}

// TestParse_SplitProposalEmptyPhaseScope_IsSemanticError covers the
// non-empty-scope invariant: a phase declaring an empty scope.files is rejected
// (schema minItems:1 on scope.files makes this a *SchemaError, the fail-closed
// outcome we assert regardless of layer).
func TestParse_SplitProposalEmptyPhaseScope_IsSemanticError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["split_proposal"] = map[string]any{
			"rationale": "split",
			"phases": []any{
				splitPhase("Expand", nil, "a.go"),
				map[string]any{
					"title": "Empty",
					"scope": map[string]any{"files": []any{}},
				},
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	if err == nil {
		t.Fatal("want an error for a phase with empty scope.files")
	}
	var se *plan.SchemaError
	var sem *plan.SemanticError
	if !errors.As(err, &se) && !errors.As(err, &sem) {
		t.Fatalf("err = %v, want *SchemaError or *SemanticError", err)
	}
}

// TestParse_SplitProposalDuplicatePhaseTitle_IsSemanticError covers the
// unique-title invariant: two phases sharing a title are rejected by
// semanticCheck.
func TestParse_SplitProposalDuplicatePhaseTitle_IsSemanticError(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["split_proposal"] = map[string]any{
			"rationale": "split",
			"phases": []any{
				splitPhase("Same", nil, "a.go"),
				splitPhase("Same", nil, "b.go"),
			},
		}
	})
	_, err := plan.Parse(marshalFixture(t, m))
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SemanticError", err)
	}
	if !strings.Contains(se.Error(), "duplicate title") {
		t.Errorf("SemanticError should name the duplicate title, got %q", se.Error())
	}
}

// TestParse_SplitProposalBadDependsOn_IsSemanticError covers the depends_on DAG
// invariant across its three malformed shapes: out-of-range, self, and cyclic
// indices are each rejected by semanticCheck (reusing the Waves Kahn sort).
func TestParse_SplitProposalBadDependsOn_IsSemanticError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		deps0 []int
		deps1 []int
	}{
		{name: "out-of-range", deps0: nil, deps1: []int{9}},
		{name: "self", deps0: nil, deps1: []int{1}},
		{name: "cycle", deps0: []int{1}, deps1: []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := planfixture.Valid(func(m map[string]any) {
				m["split_proposal"] = map[string]any{
					"rationale": "split",
					"phases": []any{
						splitPhase("Alpha", tc.deps0, "a.go"),
						splitPhase("Beta", tc.deps1, "b.go"),
					},
				}
			})
			_, err := plan.Parse(marshalFixture(t, m))
			var se *plan.SemanticError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v, want *SemanticError", err)
			}
			if !strings.Contains(se.Error(), "depends_on") {
				t.Errorf("SemanticError should name depends_on, got %q", se.Error())
			}
		})
	}
}

// TestParse_SplitProposalExampleFixture_Validates pins the committed sample
// fixture (operator constraint #2) as parseable through the full Parse path
// (schema + semanticCheck), so the round-trip test and the check-jsonschema
// sample-validates criterion anchor on the same artifact.
func TestParse_SplitProposalExampleFixture_Validates(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/spec/examples/split-proposal-example.yaml")
	if err != nil {
		t.Fatalf("read example fixture: %v", err)
	}
	// yaml.v3 decodes maps with string keys, so a re-marshal to JSON yields the
	// wire form plan.Parse consumes.
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode example fixture YAML: %v", err)
	}
	jsonBytes, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("re-encode example fixture as JSON: %v", err)
	}
	p, err := plan.Parse(jsonBytes)
	if err != nil {
		t.Fatalf("Parse example fixture: %v", err)
	}
	if p.SplitProposal == nil || len(p.SplitProposal.Phases) != 3 {
		t.Fatalf("example fixture should carry a 3-phase split_proposal, got %+v", p.SplitProposal)
	}
}

// --- irreducible (#2412) ---

// TestParse_Irreducible_RoundTrips covers the additive optional irreducible
// declaration (#2412): a plan carrying a well-formed irreducible (rationale +
// atomicity_basis) validates against the schema and decodes into the typed
// Plan.Irreducible, round-tripping through re-marshal.
func TestParse_Irreducible_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["irreducible"] = map[string]any{
			"rationale":       "the method's receiver base type must live in its own package",
			"atomicity_basis": "Go requires a method's receiver base type in the method's own package",
		}
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Irreducible == nil {
		t.Fatal("Irreducible should be non-nil")
	}
	if p.Irreducible.Rationale == "" {
		t.Error("Irreducible.Rationale should be non-empty")
	}
	if p.Irreducible.AtomicityBasis == "" {
		t.Error("Irreducible.AtomicityBasis should round-trip")
	}
	if !p.Irreducible.Declared() {
		t.Error("a well-formed irreducible should report Declared() == true")
	}
	if _, err := json.Marshal(p); err != nil {
		t.Fatalf("re-marshal plan: %v", err)
	}
}

// TestParse_WithoutIrreducible_StillValidates confirms the field is optional: a
// plan omitting irreducible validates and decodes to a nil Irreducible (#2412).
func TestParse_WithoutIrreducible_StillValidates(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Irreducible != nil {
		t.Errorf("Irreducible = %+v, want nil when irreducible is omitted", p.Irreducible)
	}
}

// TestSemanticCheck_IrreducibleWithSplitProposalRejected pins the mutual-
// exclusion branch (#2412): a plan carrying BOTH irreducible and split_proposal
// is contradictory (it both declines and proposes a split) and is rejected by
// semanticCheck. This is the counterfactual vehicle for the mutual-exclusion
// control.
func TestSemanticCheck_IrreducibleWithSplitProposalRejected(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["irreducible"] = map[string]any{"rationale": "compile-atomic"}
	}, threePhaseSplitOption())
	_, err := plan.Parse(marshalFixture(t, m))
	var sem *plan.SemanticError
	if !errors.As(err, &sem) {
		t.Fatalf("err = %v, want *SemanticError for irreducible + split_proposal", err)
	}
	if !strings.Contains(sem.Error(), "irreducible") || !strings.Contains(sem.Error(), "split_proposal") {
		t.Errorf("SemanticError should name both fields, got %q", sem.Error())
	}
}

// TestSemanticCheck_IrreducibleBlankRationaleRejected pins the blank-rationale
// branch (#2412). The fixture rationale is a whitespace-only string that the
// schema's minLength:1 ADMITS (a single space passes schema validation), so the
// RED lands on the semantic branch and NOT on schema validation — proving the
// semantic check, not the schema, refuses the bare unjustified declaration.
func TestSemanticCheck_IrreducibleBlankRationaleRejected(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["irreducible"] = map[string]any{"rationale": "   "}
	})
	// First prove the schema itself accepts the whitespace rationale (minLength:1
	// is satisfied by a single space), so the rejection below is semantic, not
	// schema.
	if err := plan.Validate(marshalFixture(t, m)); err != nil {
		t.Fatalf("schema Validate should accept a whitespace-only rationale (minLength:1 admits a space), got %v", err)
	}
	_, err := plan.Parse(marshalFixture(t, m))
	var sem *plan.SemanticError
	if !errors.As(err, &sem) {
		t.Fatalf("err = %v, want *SemanticError for a blank irreducible.rationale", err)
	}
	if !strings.Contains(sem.Error(), "rationale") {
		t.Errorf("SemanticError should name the rationale, got %q", sem.Error())
	}
}

// TestIrreducible_Declared_TruthTable pins the shared Declared() definition of a
// well-formed declaration (#2412): a nil receiver and a whitespace-only
// rationale are NOT declarations; a non-blank rationale is.
func TestIrreducible_Declared_TruthTable(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   *plan.Irreducible
		want bool
	}{
		{"nil", nil, false},
		{"empty rationale", &plan.Irreducible{Rationale: ""}, false},
		{"whitespace rationale", &plan.Irreducible{Rationale: " \t\n"}, false},
		{"non-blank rationale", &plan.Irreducible{Rationale: "compile-atomic"}, true},
		{"non-blank with basis", &plan.Irreducible{Rationale: "atomic", AtomicityBasis: "Go receiver rule"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.Declared(); got != tc.want {
				t.Errorf("Declared() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestParse_RawPredictedRuntimeMinutes_RoundTrips pins the additive-optional
// pre-calibration estimate (#2862): a plan carrying it parses and the field
// reaches the typed struct. If the schema mirror the BACKEND embeds were left
// un-synced, the root's additionalProperties:false would reject these bytes
// here — so this is also the backend half of the mirror-sync assertion.
func TestParse_RawPredictedRuntimeMinutes_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["predicted_runtime_minutes"] = 50
		m["raw_predicted_runtime_minutes"] = 90
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.RawPredictedRuntimeMinutes != 90 {
		t.Errorf("RawPredictedRuntimeMinutes = %d, want 90", p.RawPredictedRuntimeMinutes)
	}
	if p.PredictedRuntimeMinutes != 50 {
		t.Errorf("PredictedRuntimeMinutes = %d, want 50 (the calibrated value keeps its meaning)", p.PredictedRuntimeMinutes)
	}
	if _, err := json.Marshal(p); err != nil {
		t.Fatalf("re-marshal plan: %v", err)
	}
}

// TestParse_WithoutRawPredictedRuntimeMinutes_StillValidates confirms the field
// is optional (#2862): the legacy plan shape still validates against the
// additionalProperties:false root and decodes to a zero raw estimate.
func TestParse_WithoutRawPredictedRuntimeMinutes_StillValidates(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.RawPredictedRuntimeMinutes != 0 {
		t.Errorf("RawPredictedRuntimeMinutes = %d, want 0 when the field is omitted", p.RawPredictedRuntimeMinutes)
	}
}

// TestParse_RawPredictedRuntimeMinutesZero_Rejected proves the embedded mirror
// the backend compiles actually carries the new property's minimum:1 constraint
// rather than the edit landing only in docs/spec/ (#2862). A zero raw estimate
// is the "reported nothing" sentinel on the struct, so the wire form must not
// be able to spell it explicitly.
func TestParse_RawPredictedRuntimeMinutesZero_Rejected(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["raw_predicted_runtime_minutes"] = 0
	})
	_, err := plan.Parse(marshalFixture(t, m))
	if err == nil {
		t.Fatal("Parse accepted raw_predicted_runtime_minutes: 0; the embedded mirror is missing minimum:1")
	}
	var serr *plan.SchemaError
	if !errors.As(err, &serr) {
		t.Fatalf("error = %T (%v), want *plan.SchemaError", err, err)
	}
}

// TestGateRuntimeMinutes is the table over the ONE place the structure-ADDING-
// direction rule is expressed (#2862). A sub-1.0 calibration factor shrinks the
// calibrated value and the maximum keeps the raw estimate in charge; a factor
// above 1.0 grows it and the maximum lets calibration still DEMAND structure;
// an absent raw estimate returns the calibrated value unchanged (exact legacy
// behavior).
func TestGateRuntimeMinutes(t *testing.T) {
	cases := []struct {
		name      string
		predicted int
		raw       int
		want      int
	}{
		{"raw absent (legacy plan) -> predicted", 50, 0, 50},
		{"raw below predicted (factor > 1.0) -> predicted", 70, 40, 70},
		{"raw above predicted (factor < 1.0) -> raw", 50, 90, 90},
		{"raw equals predicted (factor 1.0) -> that value", 60, 60, 60},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &plan.Plan{
				PredictedRuntimeMinutes:    tc.predicted,
				RawPredictedRuntimeMinutes: tc.raw,
			}
			if got := p.GateRuntimeMinutes(); got != tc.want {
				t.Errorf("GateRuntimeMinutes() = %d, want %d (predicted=%d raw=%d)",
					got, tc.want, tc.predicted, tc.raw)
			}
		})
	}
}

// --- verification.acceptance_surface (E72.1 / #3325) ---

// acceptanceSurfaceOption returns an Option that sets
// verification.acceptance_surface to the given value.
func acceptanceSurfaceOption(value string) func(map[string]any) {
	return func(m map[string]any) {
		m["verification"].(map[string]any)["acceptance_surface"] = value
	}
}

// TestParse_AcceptanceSurfaceNone_RejectsDrivableCriterion asserts the
// semanticCheck guard: `none` alongside a drivable criterion is a
// *SemanticError naming the criterion id and both remedies. Three drivable
// shapes — unmarked, skip_expected with a whitespace basis (the schema's
// presence-aware conditional admits a non-empty-but-blank string; the
// TrimSpace reading here matches AcceptanceSkippableAllSkipWithBasis), and a
// drivable criterion AFTER a correctly-skipped one (the scan does not stop at
// the first exempt entry). This is the case the counterfactual deletion of
// checkAcceptanceSurfaceNone must redden.
func TestParse_AcceptanceSurfaceNone_RejectsDrivableCriterion(t *testing.T) {
	skipped := map[string]any{
		"id": "skipped", "statement": "the helper is renamed", "source": "explicit",
		"skip_expected": true, "expectation_basis": "covered by the unit test",
	}
	for _, tc := range []struct {
		name     string
		criteria []map[string]any
		wantID   string
	}{
		{"unmarked", []map[string]any{{"id": "drivable", "statement": "GET /v0/runs returns 200", "source": "explicit"}}, "drivable"},
		{"whitespace basis", []map[string]any{{"id": "blank-basis", "statement": "x", "source": "explicit", "skip_expected": true, "expectation_basis": "  \t"}}, "blank-basis"},
		{"drivable after skipped", []map[string]any{skipped, {"id": "later", "statement": "x", "source": "explicit"}}, "later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := planfixture.Valid(acceptanceCriteriaOption(tc.criteria...), acceptanceSurfaceOption("none"))
			_, err := plan.Parse(marshalFixture(t, m))
			var se *plan.SemanticError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v, want *SemanticError", err)
			}
			msg := se.Error()
			for _, want := range []string{"acceptance_surface", `"` + tc.wantID + `"`, "skip_expected", "expectation_basis", "drop acceptance_surface"} {
				if !strings.Contains(msg, want) {
					t.Errorf("SemanticError should contain %q, got %q", want, msg)
				}
			}
		})
	}
}

// TestCheckAcceptanceSurface_Bytes pins the NARROW exported entry point the
// plan-upload path calls (E72.6 / #3381): plan.Parse is unreachable from
// handleShipPlan, so CheckAcceptanceSurface is what makes the guard fire on
// the ship path. The refusal cases mirror TestParse_AcceptanceSurfaceNone_RejectsDrivableCriterion
// (same guard, same message), the admit cases prove the check is inert for
// every non-none plan, and the non-JSON case pins the FAIL-CLOSED decode
// branch: a non-nil error that is NOT a *SemanticError. Counterfactual:
// replace CheckAcceptanceSurface's body with `return nil` → every refusal
// row and the non-JSON row go RED.
func TestCheckAcceptanceSurface_Bytes(t *testing.T) {
	skipped := map[string]any{
		"id": "skipped", "statement": "the helper is renamed", "source": "explicit",
		"skip_expected": true, "expectation_basis": "covered by the unit test",
	}
	drivable := map[string]any{"id": "drivable", "statement": "GET /v0/runs returns 200", "source": "explicit"}
	for _, tc := range []struct {
		name   string
		opts   []planfixture.Option
		wantID string // non-empty → expect a *SemanticError naming this id
	}{
		{"none + unmarked drivable", []planfixture.Option{acceptanceCriteriaOption(drivable), acceptanceSurfaceOption("none")}, "drivable"},
		{"none + whitespace basis", []planfixture.Option{acceptanceCriteriaOption(map[string]any{
			"id": "blank-basis", "statement": "x", "source": "explicit", "skip_expected": true, "expectation_basis": "  \t",
		}), acceptanceSurfaceOption("none")}, "blank-basis"},
		{"none + drivable after skipped", []planfixture.Option{acceptanceCriteriaOption(skipped, drivable), acceptanceSurfaceOption("none")}, "drivable"},
		{"none + all skip with basis", []planfixture.Option{acceptanceCriteriaOption(skipped), acceptanceSurfaceOption("none")}, ""},
		{"none + zero criteria", []planfixture.Option{acceptanceSurfaceOption("none")}, ""},
		{"no surface + drivable", []planfixture.Option{acceptanceCriteriaOption(drivable)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := plan.CheckAcceptanceSurface(marshalFixture(t, planfixture.Valid(tc.opts...)))
			if tc.wantID == "" {
				if err != nil {
					t.Fatalf("CheckAcceptanceSurface = %v, want nil", err)
				}
				return
			}
			var se *plan.SemanticError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v, want *SemanticError", err)
			}
			msg := se.Error()
			for _, want := range []string{"acceptance_surface", `"` + tc.wantID + `"`, "skip_expected", "expectation_basis", "drop acceptance_surface"} {
				if !strings.Contains(msg, want) {
					t.Errorf("SemanticError should contain %q, got %q", want, msg)
				}
			}
		})
	}

	t.Run("not JSON fails closed", func(t *testing.T) {
		err := plan.CheckAcceptanceSurface([]byte("not json"))
		if err == nil {
			t.Fatal("CheckAcceptanceSurface(non-JSON) = nil, want a non-nil decode error (fail closed)")
		}
		var se *plan.SemanticError
		if errors.As(err, &se) {
			t.Fatalf("err = %v is a *SemanticError, want a plain decode error", err)
		}
		if !strings.Contains(err.Error(), "acceptance_surface check: decode verification") {
			t.Errorf("err = %q, want the decode-branch wrapping", err.Error())
		}
	})
}

// TestParse_AcceptanceSurfaceNone_AcceptsAllSkipCriteria proves the legal
// pairing round-trips: `none` with every criterion skip_expected-with-basis
// parses and decodes into Verification.AcceptanceSurface, and the predicate
// reads it.
func TestParse_AcceptanceSurfaceNone_AcceptsAllSkipCriteria(t *testing.T) {
	m := planfixture.Valid(acceptanceCriteriaOption(
		map[string]any{
			"id": "s1", "statement": "the helper is renamed", "source": "explicit",
			"skip_expected": true, "expectation_basis": "covered by acceptance_check_test.go",
		},
		map[string]any{
			"id": "s2", "statement": "the caller is updated", "source": "inferred", "rationale": "a rename implies its caller moves",
			"skip_expected": true, "expectation_basis": "covered by the same table test",
		},
	), acceptanceSurfaceOption("none"))
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := p.Verification.AcceptanceSurface; got != plan.AcceptanceSurfaceValueNone {
		t.Errorf("AcceptanceSurface = %q, want %q", got, plan.AcceptanceSurfaceValueNone)
	}
	if !plan.DeclaresNoAcceptanceSurface(p.Verification) {
		t.Error("DeclaresNoAcceptanceSurface must read the decoded field")
	}
}

// TestParse_AcceptanceSurfaceNone_AcceptsZeroCriteria: `none` with zero
// criteria is legal with or without out_of_scope.
func TestParse_AcceptanceSurfaceNone_AcceptsZeroCriteria(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []planfixture.Option
	}{
		{"no out_of_scope", nil},
		{"with out_of_scope", []planfixture.Option{func(m map[string]any) {
			m["verification"].(map[string]any)["out_of_scope"] = []any{"no observable surface"}
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]planfixture.Option{acceptanceSurfaceOption("none")}, tc.opts...)
			m := planfixture.Valid(opts...)
			if _, err := plan.Parse(marshalFixture(t, m)); err != nil {
				t.Fatalf("Parse: %v", err)
			}
		})
	}
}

// TestParse_AcceptanceSurfaceNone_SchemaRejectsUnknownValue: the enum admits
// exactly `none` — observable-surface values are deliberately not enumerated.
func TestParse_AcceptanceSurfaceNone_SchemaRejectsUnknownValue(t *testing.T) {
	for _, value := range []string{"http", "None", ""} {
		m := planfixture.Valid(acceptanceSurfaceOption(value))
		err := plan.Validate(marshalFixture(t, m))
		var se *plan.SchemaError
		if !errors.As(err, &se) {
			t.Errorf("acceptance_surface %q: err = %v, want *SchemaError", value, err)
		}
	}
}

// TestParse_AcceptanceSurfaceNone_Fixture parses the committed valid corpus
// entry so the fixture stays a working example of the legal shape.
func TestParse_AcceptanceSurfaceNone_Fixture(t *testing.T) {
	p, err := plan.Parse(readFixture(t, "valid/acceptance-surface-none.json"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !plan.DeclaresNoAcceptanceSurface(p.Verification) {
		t.Fatal("fixture must declare acceptance_surface: none")
	}
	if got := len(p.Verification.AcceptanceCriteria); got != 1 {
		t.Fatalf("fixture criteria = %d, want 1", got)
	}
	// A `none` fixture draws neither the all-skip advisory (moot: the stage is
	// omitted) nor the plan-level no_observable_criterion.
	for _, f := range plan.EvaluateAcceptanceCriteria(p.Verification) {
		if f.Rule == plan.RuleAllCriteriaSkipExpected || f.Rule == plan.RuleNoObservableCriterion {
			t.Errorf("fixture must not draw %s; got %+v", f.Rule, f)
		}
	}
}

// --- counterfactual_mechanism_missing (E68.28 / #3057) ---

// mechanismPlan builds the MINIMAL Plan the mechanism advisory reads: a
// test_strategy and a predicted_runtime_minutes ABOVE
// expensiveTestRuntimeThreshold, with NO decomposition.
//
// That fixture state is what makes the counterfactual below observable: every
// OTHER advisory in plan.Warnings is structurally unable to fire on it — the two
// decomposition advisories need a non-nil decomposition, and the expensive-gate
// advisory needs predicted_runtime_minutes BELOW the threshold — so the returned
// slice is EMPTY unless the mechanism rule populates it. With the rule's call
// deleted from Warnings the count assertions below fail on the returned value,
// not on fixture setup.
func mechanismPlan(strategy string) *plan.Plan {
	return &plan.Plan{
		Verification:            plan.Verification{TestStrategy: strategy},
		PredictedRuntimeMinutes: 45,
	}
}

// mechanismWarnings filters plan.Warnings down to the mechanism rule's strings.
func mechanismWarnings(warns []string) []string {
	var out []string
	for _, w := range warns {
		if strings.Contains(w, plan.RuleCounterfactualMechanismMissing) {
			out = append(out, w)
		}
	}
	return out
}

// TestWarnings_CounterfactualMechanismMissing_Fires is the FIRE case: a
// test_strategy sentence naming a deletion AND a RED outcome with no mechanism
// stated draws exactly one warning, which quotes the offending sentence.
func TestWarnings_CounterfactualMechanismMissing_Fires(t *testing.T) {
	p := mechanismPlan("Delete the VersionMajor gate and TestStageBudget_V0 goes red")

	warns := plan.Warnings(p)
	if len(warns) != 1 {
		t.Fatalf("Warnings = %v, want exactly 1 (the mechanism advisory; the fixture can draw no other)", warns)
	}
	got := warns[0]
	if !strings.Contains(got, plan.RuleCounterfactualMechanismMissing) {
		t.Errorf("warning %q must name the rule %q", got, plan.RuleCounterfactualMechanismMissing)
	}
	if !strings.Contains(got, "Delete the VersionMajor gate and TestStageBudget_V0 goes red") {
		t.Errorf("warning %q must quote the offending sentence", got)
	}
	if !strings.Contains(got, "fixture state that makes the deletion") {
		t.Errorf("warning %q must name the SETUP remedy (state the fixture state)", got)
	}
}

// TestWarnings_CounterfactualMechanismMissing_SilentWhenMechanismStated is the
// DISCRIMINATION CONTROL the issue demands: the byte-identical claim whose
// sentence ALSO states the isolating mechanism draws ZERO warnings. Without this
// case a rule that fired on every plan would pass the fire case above.
//
// Its 'because' clause is deliberately a REAL one; the documented residual is
// that a HOLLOW one clears the rule just as well (the rule is lexical), which the
// vacuous-clause case below pins explicitly.
func TestWarnings_CounterfactualMechanismMissing_SilentWhenMechanismStated(t *testing.T) {
	p := mechanismPlan("Delete the VersionMajor gate and TestStageBudget_V0 goes red because the v0 fixture declares a " +
		"positive limit_usd, so the version gate is the only guard in the path")

	warns := plan.Warnings(p)
	if len(warns) != 0 {
		t.Fatalf("Warnings = %v, want none — a stated mechanism must clear the advisory", warns)
	}
}

// TestWarnings_CounterfactualMechanismMissing_VacuousMechanismAlsoClears pins the
// DOCUMENTED RESIDUAL rather than glossing it: the rule is LEXICAL, so a hollow
// 'because' clause clears it. If this test ever goes red the rule has become
// semantic and the residual recorded in RuleCounterfactualMechanismMissing's doc
// comment, both READMEs and docs/spec/plan-standard-v1.md must be corrected.
func TestWarnings_CounterfactualMechanismMissing_VacuousMechanismAlsoClears(t *testing.T) {
	p := mechanismPlan("Delete the gate and the test goes red because it does")

	if warns := plan.Warnings(p); len(warns) != 0 {
		t.Fatalf("Warnings = %v, want none — the rule is lexical and a vacuous mechanism clause clears it (documented residual)", warns)
	}
}

// TestWarnings_CounterfactualMechanismMissing_FollowingSentenceMechanism: the
// mechanism may be carried into the IMMEDIATELY FOLLOWING sentence.
func TestWarnings_CounterfactualMechanismMissing_FollowingSentenceMechanism(t *testing.T) {
	p := mechanismPlan("Delete the append and TestFoo goes red. The fixture seeds one blocking criterion so no sibling rule can fire")

	if warns := mechanismWarnings(plan.Warnings(p)); len(warns) != 0 {
		t.Fatalf("mechanism warnings = %v, want none — a mechanism in the NEXT sentence clears the claim", warns)
	}
}

// TestWarnings_CounterfactualMechanismMissing_SilenceTable covers the degrade /
// no-fire branches one case each (the per-failure-mode rule).
func TestWarnings_CounterfactualMechanismMissing_SilenceTable(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
	}{
		{name: "empty", strategy: ""},
		{name: "whitespace_only", strategy: "   \n\t "},
		{name: "deletion_without_outcome", strategy: "Delete the helper and restore it byte-identically"},
		{name: "outcome_without_deletion", strategy: "TestFoo fails when the payload is malformed"},
		{name: "red_substring_not_a_token", strategy: "Delete the gate; the required predicted value is reduced"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if warns := mechanismWarnings(plan.Warnings(mechanismPlan(tc.strategy))); len(warns) != 0 {
				t.Errorf("mechanism warnings = %v, want none for strategy %q", warns, tc.strategy)
			}
		})
	}
}

// TestWarnings_CounterfactualMechanismMissing_CapAndSuppressionTail: past the cap
// the payload stays bounded and records the remainder in ONE tail string.
func TestWarnings_CounterfactualMechanismMissing_CapAndSuppressionTail(t *testing.T) {
	var sb strings.Builder
	const claims = 8
	for i := 0; i < claims; i++ {
		fmt.Fprintf(&sb, "Delete control %d and its test goes red. ", i)
	}
	warns := mechanismWarnings(plan.Warnings(mechanismPlan(sb.String())))
	// 5 capped warnings + 1 suppression tail.
	if len(warns) != 6 {
		t.Fatalf("mechanism warnings = %d (%v), want 5 capped + 1 suppression tail", len(warns), warns)
	}
	tail := warns[len(warns)-1]
	if !strings.Contains(tail, "3 more") {
		t.Errorf("suppression tail %q must name the 3 suppressed warnings", tail)
	}
}

// TestWarnings_CounterfactualMechanismMissing_RuneSafeTruncation: an over-long
// sentence is truncated WITHOUT splitting a multi-byte rune.
func TestWarnings_CounterfactualMechanismMissing_RuneSafeTruncation(t *testing.T) {
	// 200 multi-byte runes, then the markers, so truncation lands mid-run.
	long := "Delete " + strings.Repeat("é", 200) + " and it goes red"
	warns := mechanismWarnings(plan.Warnings(mechanismPlan(long)))
	if len(warns) != 1 {
		t.Fatalf("mechanism warnings = %v, want 1", warns)
	}
	if !utf8.ValidString(warns[0]) {
		t.Errorf("warning is not valid UTF-8 — truncation split a rune: %q", warns[0])
	}
	if !strings.Contains(warns[0], "…") {
		t.Errorf("warning %q must carry the truncation ellipsis", warns[0])
	}
}

// --- new_architectural_decision (E78.4 / #3748) ---

// nadFixture returns a well-formed new_architectural_decision map carrying the
// given related_adrs.
func nadFixture(adrs []any) map[string]any {
	return map[string]any{
		"rationale":        "introduces a persistent crew message bus",
		"related_adrs":     adrs,
		"decision_summary": "crew messages move to a durable queue",
	}
}

// TestParse_NewArchitecturalDecision_RoundTrips covers the additive optional
// declaration: a plan carrying it validates, decodes into the typed field,
// reports Declared(), and re-marshals with all three keys.
func TestParse_NewArchitecturalDecision_RoundTrips(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["new_architectural_decision"] = nadFixture([]any{"ADR-082"})
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	d := p.NewArchitecturalDecision
	if d == nil {
		t.Fatal("NewArchitecturalDecision should be non-nil")
	}
	if d.DecisionSummary != "crew messages move to a durable queue" || d.Rationale == "" || len(d.RelatedADRs) != 1 || d.RelatedADRs[0] != "ADR-082" {
		t.Errorf("decoded declaration = %+v", d)
	}
	if !d.Declared() {
		t.Error("a well-formed declaration should report Declared() == true")
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("re-marshal plan: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("decode re-marshalled plan: %v", err)
	}
	nad, ok := back["new_architectural_decision"].(map[string]any)
	if !ok {
		t.Fatalf("re-marshalled plan lost new_architectural_decision: %s", out)
	}
	for _, k := range []string{"rationale", "related_adrs", "decision_summary"} {
		if _, ok := nad[k]; !ok {
			t.Errorf("re-marshalled declaration lost key %q: %v", k, nad)
		}
	}
}

// TestParse_NewArchitecturalDecision_EmptyADRsRoundTripsAsArray pins that an
// EMPTY related_adrs survives re-marshal as `[]` (not null, not dropped), so a
// revision base built by json.MarshalIndent of the typed Plan still validates
// against the schema, which REQUIRES the key and types it as an array.
func TestParse_NewArchitecturalDecision_EmptyADRsRoundTripsAsArray(t *testing.T) {
	m := planfixture.Valid(func(m map[string]any) {
		m["new_architectural_decision"] = nadFixture([]any{})
	})
	p, err := plan.Parse(marshalFixture(t, m))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !p.NewArchitecturalDecision.Declared() {
		t.Error("an empty related_adrs is a valid declaration")
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("re-marshal plan: %v", err)
	}
	if !strings.Contains(string(out), `"related_adrs":[]`) {
		t.Errorf("re-marshalled plan should carry related_adrs as [], got %s", out)
	}
	if _, err := plan.Parse(out); err != nil {
		t.Fatalf("re-marshalled plan must re-validate: %v", err)
	}
}

// TestParse_NewArchitecturalDecision_Omitted confirms the field is additive: a
// legacy plan without it validates and decodes to nil.
func TestParse_NewArchitecturalDecision_Omitted(t *testing.T) {
	p, err := plan.Parse(marshalFixture(t, planfixture.Valid()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.NewArchitecturalDecision != nil {
		t.Errorf("NewArchitecturalDecision = %+v, want nil when omitted", p.NewArchitecturalDecision)
	}
}

// TestParse_NewArchitecturalDecision_SchemaFailures pins one schema-failure
// case per named mode: each missing required key, plus an unknown nested
// property (additionalProperties:false). Each asserts a *SchemaError whose
// Violations name the /new_architectural_decision path and the offending key.
func TestParse_NewArchitecturalDecision_SchemaFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(d map[string]any)
		wantKey string
	}{
		{"missing rationale", func(d map[string]any) { delete(d, "rationale") }, "rationale"},
		{"missing related_adrs", func(d map[string]any) { delete(d, "related_adrs") }, "related_adrs"},
		{"missing decision_summary", func(d map[string]any) { delete(d, "decision_summary") }, "decision_summary"},
		{"unknown nested property", func(d map[string]any) { d["severity"] = "high" }, "severity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := nadFixture([]any{"ADR-082"})
			tc.mutate(d)
			m := planfixture.Valid(func(m map[string]any) {
				m["new_architectural_decision"] = d
			})
			_, err := plan.Parse(marshalFixture(t, m))
			var se *plan.SchemaError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v, want *SchemaError", err)
			}
			found := false
			for _, v := range se.Violations {
				if strings.HasPrefix(v.Path, "/new_architectural_decision") && strings.Contains(v.Message, tc.wantKey) {
					found = true
				}
			}
			if !found {
				t.Errorf("Violations should name /new_architectural_decision and %q; got %+v", tc.wantKey, se.Violations)
			}
		})
	}
}

// TestSemanticCheck_NewArchitecturalDecision_WhitespaceRejected pins one
// semantic-failure case per named mode. Each fixture value is whitespace-only,
// which the schema's minLength:1 ADMITS (proved per case before Parse), so the
// rejection lands on checkNewArchitecturalDecision and not on the schema. Each
// asserts a *SemanticError naming the exact field path.
func TestSemanticCheck_NewArchitecturalDecision_WhitespaceRejected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutate   func(d map[string]any)
		wantPath string
	}{
		{"whitespace rationale", func(d map[string]any) { d["rationale"] = "   " }, "new_architectural_decision.rationale"},
		{"whitespace decision_summary", func(d map[string]any) { d["decision_summary"] = " \t " }, "new_architectural_decision.decision_summary"},
		{"whitespace related_adrs entry", func(d map[string]any) { d["related_adrs"] = []any{"ADR-082", "  "} }, "new_architectural_decision.related_adrs[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := nadFixture([]any{"ADR-082"})
			tc.mutate(d)
			m := planfixture.Valid(func(m map[string]any) {
				m["new_architectural_decision"] = d
			})
			if err := plan.Validate(marshalFixture(t, m)); err != nil {
				t.Fatalf("schema Validate should admit the whitespace value (minLength:1), got %v", err)
			}
			_, err := plan.Parse(marshalFixture(t, m))
			var sem *plan.SemanticError
			if !errors.As(err, &sem) {
				t.Fatalf("err = %v, want *SemanticError", err)
			}
			if !strings.Contains(sem.Error(), tc.wantPath) {
				t.Errorf("SemanticError should name %q, got %q", tc.wantPath, sem.Error())
			}
		})
	}
}

// TestNewArchitecturalDecision_Declared_TruthTable pins the shared Declared()
// definition, which matches checkNewArchitecturalDecision field for field
// (approval condition 4): a whitespace ADR id is NOT a declaration.
func TestNewArchitecturalDecision_Declared_TruthTable(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   *plan.NewArchitecturalDecision
		want bool
	}{
		{"nil", nil, false},
		{"whitespace rationale", &plan.NewArchitecturalDecision{Rationale: " \t", DecisionSummary: "s"}, false},
		{"whitespace summary", &plan.NewArchitecturalDecision{Rationale: "r", DecisionSummary: "  "}, false},
		{"whitespace ADR id", &plan.NewArchitecturalDecision{Rationale: "r", DecisionSummary: "s", RelatedADRs: []string{"ADR-082", " "}}, false},
		{"well-formed, no ADRs", &plan.NewArchitecturalDecision{Rationale: "r", DecisionSummary: "s", RelatedADRs: []string{}}, true},
		{"well-formed with ADRs", &plan.NewArchitecturalDecision{Rationale: "r", DecisionSummary: "s", RelatedADRs: []string{"ADR-082", "#3728"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.Declared(); got != tc.want {
				t.Errorf("Declared() = %v, want %v", got, tc.want)
			}
		})
	}
}

// --- delivery / remaining_scope (E83.52 / #4085) ---

const testRemainingScope = "the merge-time issue comment and the ship-time guard land in a later run"

// deliveryPlan returns a valid plan fixture carrying the given delivery and
// remaining_scope values. An empty string leaves that key absent.
func deliveryPlan(t *testing.T, delivery, remaining string) []byte {
	t.Helper()
	return marshalFixture(t, planfixture.Valid(func(m map[string]any) {
		if delivery != "" {
			m["delivery"] = delivery
		}
		if remaining != "" {
			m["remaining_scope"] = remaining
		}
	}))
}

// TestParse_PartialDelivery_RoundTrips covers the additive optional pair: a
// partial plan carrying remaining_scope validates, decodes both fields, reports
// IsPartialDelivery, and re-marshals with both keys.
func TestParse_PartialDelivery_RoundTrips(t *testing.T) {
	p, err := plan.Parse(deliveryPlan(t, plan.DeliveryPartial, testRemainingScope))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Delivery != plan.DeliveryPartial || p.RemainingScope != testRemainingScope {
		t.Errorf("decoded delivery=%q remaining_scope=%q", p.Delivery, p.RemainingScope)
	}
	if !p.IsPartialDelivery() {
		t.Error("a partial plan should report IsPartialDelivery() == true")
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("re-marshal plan: %v", err)
	}
	if !strings.Contains(string(out), `"delivery":"partial"`) || !strings.Contains(string(out), `"remaining_scope":"`+testRemainingScope+`"`) {
		t.Errorf("re-marshalled plan lost delivery/remaining_scope: %s", out)
	}
	if _, err := plan.Parse(out); err != nil {
		t.Fatalf("re-marshalled plan must re-validate: %v", err)
	}
}

// TestParse_FullDelivery_NoRemainingScope_Accepted pins that an explicit full
// delivery needs no remaining_scope, and that a legacy plan omitting both keys
// still re-marshals without them (omitempty), so a full or legacy plan is
// byte-shape-identical to before.
func TestParse_FullDelivery_NoRemainingScope_Accepted(t *testing.T) {
	p, err := plan.Parse(deliveryPlan(t, plan.DeliveryFull, ""))
	if err != nil {
		t.Fatalf("Parse full delivery: %v", err)
	}
	if p.IsPartialDelivery() {
		t.Error("delivery: full must not report IsPartialDelivery")
	}
	legacy, err := plan.Parse(deliveryPlan(t, "", ""))
	if err != nil {
		t.Fatalf("Parse legacy plan: %v", err)
	}
	out, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("re-marshal legacy plan: %v", err)
	}
	if strings.Contains(string(out), `"delivery"`) || strings.Contains(string(out), `"remaining_scope"`) {
		t.Errorf("legacy plan must re-marshal without delivery/remaining_scope keys: %s", out)
	}
}

// TestValidate_PartialWithoutRemainingScope pins the schema's root if/then,
// which is what the runner's schema-only copy enforces before the plan stage
// succeeds. Validate's delivery leg would also refuse this shape, but it runs
// only after the schema passes, so a *SchemaError naming remaining_scope can
// come only from the root if/then (without it the refusal is a *SemanticError).
func TestValidate_PartialWithoutRemainingScope(t *testing.T) {
	err := plan.Validate(deliveryPlan(t, plan.DeliveryPartial, ""))
	var se *plan.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SchemaError", err)
	}
	found := false
	for _, v := range se.Violations {
		if strings.Contains(v.Message, "remaining_scope") {
			found = true
		}
	}
	if !found {
		t.Errorf("Violations should name remaining_scope; got %+v", se.Violations)
	}
}

// TestValidate_UnknownDeliveryValue_Rejected pins the delivery enum on BOTH
// entry points. The case and whitespace variants matter because
// IsPartialDelivery is case-sensitive: a schema that admitted `Partial` (or
// ` partial`) would let a plan meant as partial read as a full delivery and
// close the issue on merge. The fixtures carry no remaining_scope, so
// checkDelivery has nothing to refuse for a non-`partial` value and only the
// schema enum can reject it.
func TestValidate_UnknownDeliveryValue_Rejected(t *testing.T) {
	for _, value := range []string{"slice", "Partial", "PARTIAL", " partial", "partial ", "none"} {
		data := deliveryPlan(t, value, "")
		for name, run := range map[string]func() error{
			"Validate": func() error { return plan.Validate(data) },
			"Parse":    func() error { _, err := plan.Parse(data); return err },
		} {
			t.Run(fmt.Sprintf("%s/%q", name, value), func(t *testing.T) {
				err := run()
				var se *plan.SchemaError
				if !errors.As(err, &se) {
					t.Fatalf("err = %v, want *SchemaError", err)
				}
				found := false
				for _, v := range se.Violations {
					if v.Path == "/delivery" {
						found = true
					}
				}
				if !found {
					t.Errorf("Violations should name /delivery; got %+v", se.Violations)
				}
			})
		}
	}
}

// TestParse_PartialWithBlankRemainingScope_Rejected pins checkDelivery's blank
// branch on BOTH entry points: a whitespace-only remaining_scope satisfies
// minLength:1 and the root if/then, so only checkDelivery can refuse it —
// through semanticCheck for Parse and through Validate's delivery leg for the
// plan-upload path (handleShipPlan never reaches Parse).
func TestParse_PartialWithBlankRemainingScope_Rejected(t *testing.T) {
	data := deliveryPlan(t, plan.DeliveryPartial, "   ")
	for name, run := range map[string]func() error{
		"Validate": func() error { return plan.Validate(data) },
		"Parse":    func() error { _, err := plan.Parse(data); return err },
	} {
		err := run()
		var sem *plan.SemanticError
		if !errors.As(err, &sem) {
			t.Fatalf("%s: err = %v, want *SemanticError", name, err)
		}
		if !strings.Contains(sem.Error(), "remaining_scope") || !strings.Contains(sem.Error(), "non-blank") {
			t.Errorf("%s: SemanticError should name remaining_scope as blank, got %q", name, sem.Error())
		}
	}
}

// TestParse_RemainingScopeWithoutPartial_Rejected pins checkDelivery's mismatch
// branch, which the schema does not express: a remaining_scope paired with
// delivery full, or with delivery absent, is refused by Validate (the
// plan-upload path; the E83.52 acceptance failure was this pair shipping 201
// because the rule lived only in semanticCheck) AND by Parse.
func TestParse_RemainingScopeWithoutPartial_Rejected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delivery string
	}{
		{"delivery full", plan.DeliveryFull},
		{"delivery absent", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := deliveryPlan(t, tc.delivery, testRemainingScope)
			for name, run := range map[string]func() error{
				"Validate": func() error { return plan.Validate(data) },
				"Parse":    func() error { _, err := plan.Parse(data); return err },
			} {
				err := run()
				var sem *plan.SemanticError
				if !errors.As(err, &sem) {
					t.Fatalf("%s: err = %v, want *SemanticError", name, err)
				}
				if !strings.Contains(sem.Error(), "only valid with delivery: partial") {
					t.Errorf("%s: SemanticError should name the delivery mismatch, got %q", name, sem.Error())
				}
			}
		})
	}
}

// TestParse_DeliveryRule_ErrorPrecedenceUnchanged pins that moving the
// delivery rule into Validate did not change Parse's behaviour: Parse runs the
// schema-only leg and then semanticCheck, where the duplicate-criterion check
// precedes checkDelivery, so a plan breaking BOTH still reports the duplicate
// id first. Validate, which runs only the delivery and counterfactuals rules,
// reports the mismatch.
func TestParse_DeliveryRule_ErrorPrecedenceUnchanged(t *testing.T) {
	crit := map[string]any{"id": "dup", "statement": "the thing works", "source": "explicit", "source_ref": "#4085"}
	data := marshalFixture(t, planfixture.Valid(func(m map[string]any) {
		m["remaining_scope"] = testRemainingScope
		v, _ := m["verification"].(map[string]any)
		v["acceptance_criteria"] = []any{crit, crit}
	}))
	_, err := plan.Parse(data)
	if err == nil || !strings.Contains(err.Error(), `duplicate id "dup"`) {
		t.Errorf("Parse err = %v, want the duplicate-criterion error first (unchanged precedence)", err)
	}
	if err := plan.Validate(data); err == nil || !strings.Contains(err.Error(), "only valid with delivery: partial") {
		t.Errorf("Validate err = %v, want the delivery mismatch", err)
	}
}

// TestPlan_IsPartialDelivery_TruthTable pins the ONE shared definition. A
// partial plan with a blank remaining_scope still reads as partial: consumers
// skip semanticCheck, and partial is the safe direction (the issue stays open).
func TestPlan_IsPartialDelivery_TruthTable(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   *plan.Plan
		want bool
	}{
		{"nil plan", nil, false},
		{"delivery absent", &plan.Plan{}, false},
		{"delivery full", &plan.Plan{Delivery: plan.DeliveryFull}, false},
		{"unknown value", &plan.Plan{Delivery: "Partial"}, false},
		{"delivery partial", &plan.Plan{Delivery: plan.DeliveryPartial, RemainingScope: testRemainingScope}, true},
		{"partial, blank remaining_scope", &plan.Plan{Delivery: plan.DeliveryPartial}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.IsPartialDelivery(); got != tc.want {
				t.Errorf("IsPartialDelivery() = %v, want %v", got, tc.want)
			}
		})
	}
}

// --- counterfactuals (E85.3 / #4143) ---

// validCounterfactual returns one well-formed find/replace counterfactual entry.
// Each call returns a fresh map so a test can mutate it freely.
func validCounterfactual() map[string]any {
	return map[string]any{
		"control_path": "backend/internal/plan/validate.go",
		"mutation":     map[string]any{"find": "len(cfs) > MaxCounterfactuals", "replace": "false"},
		"tests":        map[string]any{"run": "^TestValidate_Counterfactuals_SemanticRules$", "package": "./backend/internal/plan"},
		"expect":       "red",
	}
}

// counterfactualPlan returns a valid plan fixture carrying the given
// counterfactual entries.
func counterfactualPlan(t *testing.T, entries ...map[string]any) []byte {
	t.Helper()
	list := make([]any, len(entries))
	for i, e := range entries {
		list[i] = e
	}
	return marshalFixture(t, planfixture.Valid(func(m map[string]any) {
		m["counterfactuals"] = list
	}))
}

// TestValidate_Counterfactuals_Accepted pins the accepted shapes through BOTH
// Validate (the upload path) and Parse: a find/replace entry, a patch entry,
// and an empty replace (a deletion of the match), with a `/...` package
// wildcard that is not a `..` segment. Parse round-trips every leaf, and the
// empty replace stays distinguishable from an absent one and survives a
// re-marshal of the typed Plan.
func TestValidate_Counterfactuals_Accepted(t *testing.T) {
	deletion := validCounterfactual()
	deletion["mutation"] = map[string]any{"find": "if len(cfs) > MaxCounterfactuals {", "replace": ""}
	deletion["tests"] = map[string]any{"run": "TestValidate_Counterfactuals", "package": "./backend/internal/plan/..."}
	patch := validCounterfactual()
	patch["mutation"] = map[string]any{"patch": "--- a/backend/internal/plan/validate.go\n+++ b/backend/internal/plan/validate.go\n"}
	data := counterfactualPlan(t, validCounterfactual(), patch, deletion)

	if err := plan.Validate(data); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	p, err := plan.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := len(p.Counterfactuals); got != 3 {
		t.Fatalf("len(Counterfactuals) = %d, want 3", got)
	}
	first := p.Counterfactuals[0]
	if first.ControlPath != "backend/internal/plan/validate.go" || first.Expect != plan.CounterfactualExpectRed ||
		first.Tests.Run != "^TestValidate_Counterfactuals_SemanticRules$" || first.Tests.Package != "./backend/internal/plan" {
		t.Errorf("Counterfactuals[0] = %+v, want the fixture's leaves", first)
	}
	if first.Mutation.Find != "len(cfs) > MaxCounterfactuals" || first.Mutation.Replace == nil || *first.Mutation.Replace != "false" || first.Mutation.Patch != "" {
		t.Errorf("Counterfactuals[0].Mutation = %+v, want the find/replace form", first.Mutation)
	}
	if m := p.Counterfactuals[1].Mutation; m.Patch == "" || m.Find != "" || m.Replace != nil {
		t.Errorf("Counterfactuals[1].Mutation = %+v, want the patch form only", m)
	}
	del := p.Counterfactuals[2].Mutation
	if del.Replace == nil || *del.Replace != "" {
		t.Fatalf("Counterfactuals[2].Mutation.Replace = %v, want a non-nil empty string (a deletion)", del.Replace)
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("re-marshal plan: %v", err)
	}
	if !strings.Contains(string(out), `"replace":""`) {
		t.Errorf("re-marshalled plan dropped the empty replace: %s", out)
	}
	if _, err := plan.Parse(out); err != nil {
		t.Errorf("re-marshalled plan no longer parses: %v", err)
	}
}

// TestValidate_Counterfactuals_UnknownMemberRejected pins additionalProperties:
// false on each counterfactual $def: an otherwise-valid entry carrying an extra
// member is a *SchemaError located inside /counterfactuals/0, so a typo'd key
// is refused rather than silently ignored by the runner.
func TestValidate_Counterfactuals_UnknownMemberRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		want string
	}{
		{"entry", func(e map[string]any) { e["extra"] = "x" }, "/counterfactuals/0"},
		{"mutation", func(e map[string]any) { e["mutation"].(map[string]any)["extra"] = "x" }, "/counterfactuals/0/mutation"},
		{"tests", func(e map[string]any) { e["tests"].(map[string]any)["extra"] = "x" }, "/counterfactuals/0/tests"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := validCounterfactual()
			tc.edit(e)
			var serr *plan.SchemaError
			if err := plan.Validate(counterfactualPlan(t, e)); !errors.As(err, &serr) {
				t.Fatalf("Validate err = %v, want *SchemaError", err)
			}
			if serr.Path != tc.want {
				t.Errorf("SchemaError.Path = %q, want %q (%v)", serr.Path, tc.want, serr)
			}
		})
	}
}

// TestValidate_Counterfactuals_SemanticRules pins every checkCounterfactuals
// branch on BOTH Validate (the upload path) and Parse. Each fixture is
// schema-valid and violates exactly ONE rule, so deleting that rule's branch
// makes both calls return nil.
func TestValidate_Counterfactuals_SemanticRules(t *testing.T) {
	set := func(key string, v any) func(map[string]any) {
		return func(e map[string]any) { e[key] = v }
	}
	mut := func(m map[string]any) func(map[string]any) { return set("mutation", m) }
	tests := func(run, pkg string) func(map[string]any) {
		return set("tests", map[string]any{"run": run, "package": pkg})
	}
	for _, tc := range []struct {
		name     string
		edit     func(map[string]any)
		wantPath string
		wantMsg  string
	}{
		{"whitespace control_path", set("control_path", "   "), "/counterfactuals/0/control_path", "non-blank"},
		{"absolute control_path", set("control_path", "/etc/passwd"), "/counterfactuals/0/control_path", "absolute"},
		{"dotdot control_path", set("control_path", "backend/../../x.go"), "/counterfactuals/0/control_path", "`..` segment"},
		{"backslash control_path", set("control_path", `backend\internal\plan\validate.go`), "/counterfactuals/0/control_path", "backslash"},
		{"test-file control_path", set("control_path", "backend/internal/plan/plan_test.go"), "/counterfactuals/0/control_path", "names a test file"},
		// Trimmed before every check (fix-up E): with the TrimSpace in
		// counterfactualControlPathProblem deleted, the trailing space defeats
		// the `_test.go` suffix test and no other rule fires, so both calls
		// return nil.
		{"padded test-file control_path", set("control_path", " backend/internal/plan/plan_test.go "), "/counterfactuals/0/control_path", "names a test file"},
		{"neither form", mut(map[string]any{}), "/counterfactuals/0/mutation", "no form"},
		{"both forms", mut(map[string]any{"find": "a", "replace": "b", "patch": "p"}), "/counterfactuals/0/mutation", "both"},
		{"find without replace", mut(map[string]any{"find": "a"}), "/counterfactuals/0/mutation/replace", "without mutation.replace"},
		{"replace without find", mut(map[string]any{"replace": "b"}), "/counterfactuals/0/mutation/find", "without mutation.find"},
		{"replace equals find", mut(map[string]any{"find": "a", "replace": "a"}), "/counterfactuals/0/mutation/replace", "changes nothing"},
		{"whitespace run", tests(" \t", "./backend/internal/plan"), "/counterfactuals/0/tests/run", "non-blank"},
		{"absolute package", tests("TestX", "/backend/internal/plan"), "/counterfactuals/0/tests/package", "absolute"},
		{"dotdot package", tests("TestX", "./backend/../cli"), "/counterfactuals/0/tests/package", "`..` segment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := validCounterfactual()
			tc.edit(e)
			assertCounterfactualRejected(t, counterfactualPlan(t, e), tc.wantPath, tc.wantMsg)
		})
	}
}

// TestValidate_Counterfactuals_CapEnforced pins the MaxCounterfactuals cap
// (operator condition C1): the schema carries no maxItems, so nine otherwise
// valid entries are refused by checkCounterfactuals on BOTH paths with a
// *SchemaError naming /counterfactuals, while exactly eight are accepted.
func TestValidate_Counterfactuals_CapEnforced(t *testing.T) {
	entries := func(n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = validCounterfactual()
		}
		return out
	}
	atCap := counterfactualPlan(t, entries(plan.MaxCounterfactuals)...)
	if err := plan.Validate(atCap); err != nil {
		t.Errorf("Validate(%d entries) = %v, want nil", plan.MaxCounterfactuals, err)
	}
	if _, err := plan.Parse(atCap); err != nil {
		t.Errorf("Parse(%d entries) = %v, want nil", plan.MaxCounterfactuals, err)
	}
	assertCounterfactualRejected(t, counterfactualPlan(t, entries(plan.MaxCounterfactuals+1)...), "/counterfactuals", "at most 8")
}

// TestValidate_CounterfactualsRuleOnUploadPath pins that Validate — the
// plan-upload path, which never reaches Parse — runs the counterfactuals rules
// itself: a `_test.go` control_path is refused by Validate. Deleting only the
// checkCounterfactualsBytes call from Validate leaves Parse refusing it and
// Validate returning nil.
func TestValidate_CounterfactualsRuleOnUploadPath(t *testing.T) {
	e := validCounterfactual()
	e["control_path"] = "backend/internal/plan/plan_test.go"
	var serr *plan.SchemaError
	if err := plan.Validate(counterfactualPlan(t, e)); !errors.As(err, &serr) {
		t.Fatalf("Validate err = %v, want *SchemaError (the upload path must refuse a test-file control)", err)
	}
	if serr.Path != "/counterfactuals/0/control_path" {
		t.Errorf("SchemaError.Path = %q, want /counterfactuals/0/control_path", serr.Path)
	}
}

// TestValidate_Counterfactuals_CollectsEveryViolation pins that one rejection
// names every broken member across entries, so the planner fixes them in one
// round trip.
func TestValidate_Counterfactuals_CollectsEveryViolation(t *testing.T) {
	bad0 := validCounterfactual()
	bad0["control_path"] = "/abs.go"
	bad0["tests"] = map[string]any{"run": " ", "package": "./x"}
	bad1 := validCounterfactual()
	bad1["mutation"] = map[string]any{"find": "a"}
	var serr *plan.SchemaError
	if err := plan.Validate(counterfactualPlan(t, bad0, validCounterfactual(), bad1)); !errors.As(err, &serr) {
		t.Fatalf("Validate err = %v, want *SchemaError", err)
	}
	var got []string
	for _, v := range serr.Violations {
		got = append(got, v.Path)
	}
	want := []string{"/counterfactuals/0/control_path", "/counterfactuals/0/tests/run", "/counterfactuals/2/mutation/replace"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("violation paths = %v, want %v", got, want)
	}
}

// assertCounterfactualRejected asserts both Validate and Parse refuse data with
// a *SchemaError whose primary violation is at wantPath and whose message
// contains wantMsg.
func assertCounterfactualRejected(t *testing.T, data []byte, wantPath, wantMsg string) {
	t.Helper()
	for name, run := range map[string]func() error{
		"Validate": func() error { return plan.Validate(data) },
		"Parse":    func() error { _, err := plan.Parse(data); return err },
	} {
		var serr *plan.SchemaError
		if err := run(); !errors.As(err, &serr) {
			t.Errorf("%s: err = %v, want *SchemaError", name, err)
			continue
		}
		if serr.Path != wantPath {
			t.Errorf("%s: SchemaError.Path = %q, want %q (%v)", name, serr.Path, wantPath, serr)
		}
		if !strings.Contains(serr.Message, wantMsg) {
			t.Errorf("%s: SchemaError.Message = %q, want it to contain %q", name, serr.Message, wantMsg)
		}
	}
}

// TestWarnings_CounterfactualsOnDecomposedPlan pins the
// counterfactuals_not_executed_for_decomposition advisory: it fires for a
// decomposed plan declaring counterfactuals, and for neither a non-decomposed
// plan declaring them nor a decomposed plan declaring none.
func TestWarnings_CounterfactualsOnDecomposedPlan(t *testing.T) {
	withCF := func(m map[string]any) { m["counterfactuals"] = []any{validCounterfactual()} }
	parse := func(m map[string]any) *plan.Plan {
		t.Helper()
		p, err := plan.Parse(marshalFixture(t, m))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		return p
	}
	has := func(p *plan.Plan) bool {
		for _, w := range plan.Warnings(p) {
			if strings.Contains(w, plan.RuleCounterfactualsNotExecutedForDecomposition) {
				return true
			}
		}
		return false
	}
	if !has(parse(planfixture.Decomposed(withCF))) {
		t.Errorf("decomposed plan with counterfactuals: want a %s advisory", plan.RuleCounterfactualsNotExecutedForDecomposition)
	}
	if has(parse(planfixture.Valid(withCF))) {
		t.Errorf("non-decomposed plan with counterfactuals: want no %s advisory", plan.RuleCounterfactualsNotExecutedForDecomposition)
	}
	if has(parse(planfixture.Decomposed())) {
		t.Errorf("decomposed plan without counterfactuals: want no %s advisory", plan.RuleCounterfactualsNotExecutedForDecomposition)
	}
}

// --- decomposition / split_proposal exclusivity (#5392) ---

// exclusivityPaths returns n distinct repo paths for the #5392 fixtures.
func exclusivityPaths(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("backend/internal/pkg%02d/file.go", i)
	}
	return out
}

// exclusivityScope builds a scope map over the given paths.
func exclusivityScope(paths []string) map[string]any {
	files := make([]any, len(paths))
	for i, p := range paths {
		files[i] = map[string]any{"path": p, "operation": "modify"}
	}
	return map[string]any{"files": files}
}

// exclusivityDecompositionOption sets a structurally valid two-slice
// decomposition partitioning paths into two disjoint halves, slice 1
// depending on slice 0.
func exclusivityDecompositionOption(paths []string) planfixture.Option {
	half := len(paths) / 2
	return func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "over the implement budget; split the run's implement stage into slices",
			"sub_plans": []any{
				map[string]any{
					"title":                        "Slice A",
					"scope_hint":                   "first half",
					"scope":                        exclusivityScope(paths[:half]),
					"predicted_runtime_minutes":    30,
					"predicted_runtime_confidence": "medium",
				},
				map[string]any{
					"title":                        "Slice B",
					"scope_hint":                   "second half",
					"scope":                        exclusivityScope(paths[half:]),
					"depends_on":                   []any{0},
					"predicted_runtime_minutes":    30,
					"predicted_runtime_confidence": "medium",
				},
			},
		}
	}
}

// exclusivitySplitOption sets a structurally valid two-phase split_proposal
// over the SAME partition as exclusivityDecompositionOption (the #5392 shape:
// an identical decomposition and split_proposal), phase 1 depending on phase 0.
func exclusivitySplitOption(paths []string) planfixture.Option {
	half := len(paths) / 2
	return func(m map[string]any) {
		m["split_proposal"] = map[string]any{
			"rationale": "over the file cap by count; file each phase as its own issue",
			"phases": []any{
				map[string]any{"title": "Slice A", "scope_hint": "first half", "scope": exclusivityScope(paths[:half])},
				map[string]any{"title": "Slice B", "scope_hint": "second half", "scope": exclusivityScope(paths[half:]), "depends_on": []any{0}},
			},
		}
	}
}

// exclusivityTopLevelScopeOption sets the plan's top-level scope.files to
// paths and an over-budget estimate (the #5392 plan was over both).
func exclusivityTopLevelScopeOption(paths []string) planfixture.Option {
	return func(m map[string]any) {
		m["scope"] = exclusivityScope(paths)
		m["predicted_runtime_minutes"] = 120
	}
}

// exclusivityBody builds the #5392 plan body: 46 top-level paths (over a
// 45-file cap by count) with the given optional decomposition / split_proposal.
func exclusivityBody(t *testing.T, decomposition, split bool) []byte {
	t.Helper()
	paths := exclusivityPaths(46)
	opts := []planfixture.Option{exclusivityTopLevelScopeOption(paths)}
	if decomposition {
		opts = append(opts, exclusivityDecompositionOption(paths))
	}
	if split {
		opts = append(opts, exclusivitySplitOption(paths))
	}
	return marshalFixture(t, planfixture.Valid(opts...))
}

// assertExclusivityMessage fails unless err is a *plan.SemanticError whose
// message names both fields and the exclusivity rule.
func assertExclusivityMessage(t *testing.T, err error) *plan.SemanticError {
	t.Helper()
	var se *plan.SemanticError
	if !errors.As(err, &se) {
		t.Fatalf("err = %T (%v), want *plan.SemanticError", err, err)
	}
	for _, want := range []string{"decomposition", "split_proposal", "mutually exclusive"} {
		if !strings.Contains(se.Message, want) {
			t.Errorf("SemanticError message missing %q: %s", want, se.Message)
		}
	}
	return se
}

// TestSemanticCheck_DecompositionWithSplitProposalRejected pins the #5392
// plan.Parse rule: a plan carrying an identical two-entry decomposition and
// split_proposal, each structurally valid with every other field valid, is
// rejected with a *SemanticError naming both fields. With the rule's call
// neutralized Parse returns (plan, nil), so the RED lands on the error
// assertion, not on fixture setup.
func TestSemanticCheck_DecompositionWithSplitProposalRejected(t *testing.T) {
	body := exclusivityBody(t, true, true)
	if err := plan.Validate(body); err != nil {
		t.Fatalf("fixture must be schema-valid so only the semantic rule decides: %v", err)
	}
	p, err := plan.Parse(body)
	if err == nil {
		t.Fatalf("Parse accepted a plan carrying both decomposition and split_proposal (%d sub-plans, %d phases), want *plan.SemanticError",
			len(p.Decomposition.SubPlans), len(p.SplitProposal.Phases))
	}
	assertExclusivityMessage(t, err)
}

// TestSemanticCheck_DecompositionAloneAndSplitAloneStillParse guards the
// #5392 rule against an over-broad reading: the same fixture carrying ONLY the
// decomposition, or ONLY the split_proposal, still parses.
func TestSemanticCheck_DecompositionAloneAndSplitAloneStillParse(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		decomposition, split bool
	}{
		{"decomposition only", true, false},
		{"split_proposal only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := plan.Parse(exclusivityBody(t, tc.decomposition, tc.split))
			if err != nil {
				t.Fatalf("Parse: %v, want nil (only one of the two fields is carried)", err)
			}
			if (p.Decomposition != nil) != tc.decomposition || (p.SplitProposal != nil) != tc.split {
				t.Fatalf("decoded decomposition=%v split_proposal=%v, want %v/%v",
					p.Decomposition != nil, p.SplitProposal != nil, tc.decomposition, tc.split)
			}
			if p.CarriesDecompositionAndSplit() {
				t.Error("CarriesDecompositionAndSplit() = true for a plan carrying one field")
			}
		})
	}
}

// TestCheckDecompositionSplitExclusive pins the upload-path guard (#5392
// PP1(a)): the #5392 body returns the SAME *SemanticError message as the Parse
// rule; a body with one field passes; a body whose decomposition does not
// decode returns a non-nil error that is NOT a *SemanticError, so the server
// fails closed.
func TestCheckDecompositionSplitExclusive(t *testing.T) {
	t.Run("both fields refused with the Parse rule's message", func(t *testing.T) {
		body := exclusivityBody(t, true, true)
		err := plan.CheckDecompositionSplitExclusive(body)
		if err == nil {
			t.Fatal("CheckDecompositionSplitExclusive = nil for a plan carrying both, want *plan.SemanticError")
		}
		se := assertExclusivityMessage(t, err)
		_, parseErr := plan.Parse(body)
		var parseSE *plan.SemanticError
		if !errors.As(parseErr, &parseSE) {
			t.Fatalf("Parse err = %v, want *plan.SemanticError", parseErr)
		}
		if se.Message != parseSE.Message {
			t.Errorf("upload guard message differs from the Parse rule:\n guard: %s\n parse: %s", se.Message, parseSE.Message)
		}
	})
	t.Run("one field passes", func(t *testing.T) {
		for _, tc := range []struct {
			name                 string
			decomposition, split bool
		}{
			{"decomposition only", true, false},
			{"split_proposal only", false, true},
			{"neither", false, false},
		} {
			if err := plan.CheckDecompositionSplitExclusive(exclusivityBody(t, tc.decomposition, tc.split)); err != nil {
				t.Errorf("%s: CheckDecompositionSplitExclusive = %v, want nil", tc.name, err)
			}
		}
	})
	t.Run("decode failure fails closed as a non-semantic error", func(t *testing.T) {
		body := []byte(`{"decomposition":"not an object","split_proposal":{"rationale":"r","phases":[]}}`)
		err := plan.CheckDecompositionSplitExclusive(body)
		if err == nil {
			t.Fatal("CheckDecompositionSplitExclusive = nil for an undecodable decomposition, want a non-nil error (fail closed)")
		}
		var se *plan.SemanticError
		if errors.As(err, &se) {
			t.Fatalf("decode failure returned *plan.SemanticError (%v), want a wrapped non-semantic error", err)
		}
	})
}

// TestCarriesDecompositionAndSplit_TruthTable pins the shared #5392 predicate.
// The empty-array rows mirror fanoutIfDecomposed: an empty phases array files
// nothing and does not suppress fan-out, and an empty sub_plans fans nothing
// out, so neither is the refused pairing.
func TestCarriesDecompositionAndSplit_TruthTable(t *testing.T) {
	subPlans := []plan.SubPlanSummary{{Title: "A"}, {Title: "B"}}
	phases := []plan.SplitPhase{{Title: "A"}, {Title: "B"}}
	for _, tc := range []struct {
		name string
		p    *plan.Plan
		want bool
	}{
		{"nil plan", nil, false},
		{"decomposition only", &plan.Plan{Decomposition: &plan.Decomposition{SubPlans: subPlans}}, false},
		{"split only", &plan.Plan{SplitProposal: &plan.SplitProposal{Phases: phases}}, false},
		{"both", &plan.Plan{Decomposition: &plan.Decomposition{SubPlans: subPlans}, SplitProposal: &plan.SplitProposal{Phases: phases}}, true},
		{"both, empty sub_plans", &plan.Plan{Decomposition: &plan.Decomposition{}, SplitProposal: &plan.SplitProposal{Phases: phases}}, false},
		{"both, empty phases", &plan.Plan{Decomposition: &plan.Decomposition{SubPlans: subPlans}, SplitProposal: &plan.SplitProposal{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.CarriesDecompositionAndSplit(); got != tc.want {
				t.Errorf("CarriesDecompositionAndSplit() = %v, want %v", got, tc.want)
			}
		})
	}
}
