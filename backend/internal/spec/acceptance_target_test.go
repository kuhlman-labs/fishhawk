package spec

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The acceptance target declaration (ADR-086 decision 4 / #3796; #4659): an
// acceptance stage's optional `target: {provisioner: <name>|none}`. These tests
// pin the parse, the acceptance-only binding, the reserved-suffix refusal
// (schema AND semantic copy), the one-target-per-workflow rule and the
// whole-block extends merge.

// targetDoc renders a v2 document with one workflow `wf` of three stages
// (plan, implement, acceptance). implementTarget / acceptanceTarget are
// inserted verbatim as the stage's `target` block when non-empty.
func targetDoc(implementTarget, acceptanceTarget string) []byte {
	block := func(t string) string {
		if t == "" {
			return ""
		}
		return "        target:\n" + t
	}
	return []byte(`version: "2"
workflows:
  wf:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
        executor:
          agent: claude-code
` + block(implementTarget) + `      - id: acceptance
        type: acceptance
        executor:
          agent: claude-code
` + block(acceptanceTarget))
}

func provisionerBlock(name string) string {
	return "          provisioner: " + name + "\n"
}

// TestParseBytes_AcceptanceTargetProvisioner is the done-means for the shipped
// field: a declared name and the reserved `none` parse onto Stage.Target
// verbatim.
func TestParseBytes_AcceptanceTargetProvisioner(t *testing.T) {
	for _, name := range []string{"dev_preview", ProvisionerNone} {
		t.Run(name, func(t *testing.T) {
			parsed, err := ParseBytes(targetDoc("", provisionerBlock(name)))
			if err != nil {
				t.Fatalf("ParseBytes: %v", err)
			}
			st := parsed.Workflows["wf"].Stages[2]
			if st.Target == nil {
				t.Fatal("Stage.Target is nil; the declared target did not survive the typed decode")
			}
			if st.Target.Provisioner != name {
				t.Errorf("Target.Provisioner = %q, want %q", st.Target.Provisioner, name)
			}
		})
	}
}

// TestParseBytes_TargetAbsentIsNil: an acceptance stage without `target`
// decodes to a nil Target (the legacy-variable path).
func TestParseBytes_TargetAbsentIsNil(t *testing.T) {
	parsed, err := ParseBytes(targetDoc("", ""))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	for i, st := range parsed.Workflows["wf"].Stages {
		if st.Target != nil {
			t.Errorf("stage %d Target = %+v, want nil", i, st.Target)
		}
	}
}

// TestValidate_TargetRejectedOnNonAcceptanceStage: the SAME otherwise-valid
// document with the block moved to the implement stage is rejected at the
// stage's `target` key with exactly MsgFmtTargetNotAcceptance. The schema
// admits `target` on every stage, so this semantic check is the only thing
// that rejects it.
func TestValidate_TargetRejectedOnNonAcceptanceStage(t *testing.T) {
	_, err := ParseBytes(targetDoc(provisionerBlock("dev_preview"), ""))
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("ParseBytes error = %v (%T), want *ValidationError", err, err)
	}
	if want := "/workflows/wf/stages/1/target"; ve.Path != want {
		t.Errorf("Path = %q, want %q", ve.Path, want)
	}
	if want := fmt.Sprintf(MsgFmtTargetNotAcceptance, "wf", "implement", "implement"); ve.Message != want {
		t.Errorf("Message = %q,\nwant %q", ve.Message, want)
	}
}

// TestParseBytes_TargetProvisionerShape: every malformed block is a SCHEMA
// rejection. The reserved-suffix names are asserted as *SchemaError so the
// semantic copy of that rule (which would otherwise reject them with a
// *ValidationError) cannot mask a schema whose not-pattern was dropped.
func TestParseBytes_TargetProvisionerShape(t *testing.T) {
	cases := map[string]string{
		"uppercase":         provisionerBlock("Dev-Preview"),
		"33 chars":          provisionerBlock("a" + strings.Repeat("b", 32)),
		"empty":             provisionerBlock(`""`),
		"leading digit":     provisionerBlock("1preview"),
		"no provisioner":    "          other: x\n",
		"extra key":         provisionerBlock("dev_preview") + "          environment: staging\n",
		"suffix _teardown":  provisionerBlock("dev_preview_teardown"),
		"suffix _ready":     provisionerBlock("x_ready"),
		"bare _ready start": provisionerBlock("a_ready"),
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseBytes(targetDoc("", block))
			var se *SchemaError
			if !errors.As(err, &se) {
				t.Fatalf("ParseBytes error = %v (%T), want a *SchemaError", err, err)
			}
			if !strings.HasPrefix(se.Path, "/workflows/wf/stages/2/target") {
				t.Errorf("SchemaError.Path = %q, want under /workflows/wf/stages/2/target", se.Path)
			}
		})
	}
	// Positive controls at the boundaries: 32 characters, and the suffixes
	// appearing somewhere other than the end.
	for _, ok := range []string{"a" + strings.Repeat("b", 31), "ready_x", "teardown_pool", "x_readyz"} {
		if _, err := ParseBytes(targetDoc("", provisionerBlock(ok))); err != nil {
			t.Errorf("provisioner %q: ParseBytes = %v, want accepted", ok, err)
		}
	}
}

// TestValidate_TargetProvisionerReservedSuffix pins the SEMANTIC copy of the
// reserved-suffix rule (H2 on #4659): Validate on a spec whose provisioner was
// set after the schema ran rejects it at target/provisioner with exactly
// MsgFmtTargetProvisionerReservedSuffix.
func TestValidate_TargetProvisionerReservedSuffix(t *testing.T) {
	for _, name := range []string{"dev_preview_teardown", "x_ready"} {
		t.Run(name, func(t *testing.T) {
			parsed, err := ParseBytes(targetDoc("", provisionerBlock("dev_preview")))
			if err != nil {
				t.Fatalf("ParseBytes: %v", err)
			}
			parsed.Workflows["wf"].Stages[2].Target.Provisioner = name
			err = Validate(parsed)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("Validate = %v (%T), want *ValidationError", err, err)
			}
			if want := "/workflows/wf/stages/2/target/provisioner"; ve.Path != want {
				t.Errorf("Path = %q, want %q", ve.Path, want)
			}
			if want := fmt.Sprintf(MsgFmtTargetProvisionerReservedSuffix, "wf", "acceptance", name); ve.Message != want {
				t.Errorf("Message = %q,\nwant %q", ve.Message, want)
			}
		})
	}
}

// twoAcceptanceDoc renders a workflow with an implement stage and two
// acceptance stages carrying the given target blocks ("" = none).
func twoAcceptanceDoc(first, second string) []byte {
	block := func(t string) string {
		if t == "" {
			return ""
		}
		return "        target:\n" + t
	}
	return []byte(`version: "2"
workflows:
  wf:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
      - id: acceptance
        type: acceptance
        executor:
          agent: claude-code
` + block(first) + `      - id: acceptance_2
        type: acceptance
        executor:
          agent: claude-code
` + block(second))
}

// TestValidate_AcceptanceTargetsDiffer pins H8 on #4659: a workflow whose
// acceptance stages declare different targets — an absent one included — is
// rejected, because the stage read resolves the FIRST acceptance stage's
// target. Agreeing declarations (and all-absent) are accepted.
func TestValidate_AcceptanceTargetsDiffer(t *testing.T) {
	cases := []struct {
		name          string
		first, second string
		wantPath      string
		wantGot       string
		wantFirst     string
	}{
		{"different names", provisionerBlock("a"), provisionerBlock("b"), "/workflows/wf/stages/2/target", `target.provisioner "b"`, `target.provisioner "a"`},
		{"name vs none", provisionerBlock("a"), provisionerBlock("none"), "/workflows/wf/stages/2/target", `target.provisioner "none"`, `target.provisioner "a"`},
		{"later absent", provisionerBlock("a"), "", "/workflows/wf/stages/2", "no target", `target.provisioner "a"`},
		{"first absent", "", provisionerBlock("a"), "/workflows/wf/stages/2/target", `target.provisioner "a"`, "no target"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseBytes(twoAcceptanceDoc(tc.first, tc.second))
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("ParseBytes error = %v (%T), want *ValidationError", err, err)
			}
			if ve.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", ve.Path, tc.wantPath)
			}
			want := fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, "wf", "acceptance_2", tc.wantGot, "acceptance", tc.wantFirst)
			if ve.Message != want {
				t.Errorf("Message = %q,\nwant %q", ve.Message, want)
			}
		})
	}
	for name, pair := range map[string][2]string{
		"both declare a": {provisionerBlock("a"), provisionerBlock("a")},
		"both absent":    {"", ""},
	} {
		if _, err := ParseBytes(twoAcceptanceDoc(pair[0], pair[1])); err != nil {
			t.Errorf("%s: ParseBytes = %v, want accepted", name, err)
		}
	}
}

// TestMergeStage_TargetTakenWhole: under extends a deriving stage's `target`
// replaces the base block whole. The base block carries a key the deriving
// block omits, which a key-wise merge would retain.
func TestMergeStage_TargetTakenWhole(t *testing.T) {
	base := map[string]any{
		"id":     "acceptance",
		"type":   "acceptance",
		"target": map[string]any{"provisioner": "a", "x": 1},
	}
	own := map[string]any{
		"id":     "acceptance",
		"target": map[string]any{"provisioner": "b"},
	}
	got := mergeStage(base, own)["target"]
	want := map[string]any{"provisioner": "b"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged target = %#v, want exactly %#v", got, want)
	}
}

// TestParseBytes_TargetThroughExtends: a deriving workflow inherits the base
// acceptance stage's target, and a deriving redeclaration replaces it.
func TestParseBytes_TargetThroughExtends(t *testing.T) {
	doc := []byte(`version: "2"
workflows:
  base:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
      - id: acceptance
        type: acceptance
        executor:
          agent: claude-code
        target:
          provisioner: base_preview
  inherits:
    extends: base
  overrides:
    extends: base
    stages:
      - id: acceptance
        target:
          provisioner: none
`)
	parsed, err := ParseBytes(doc)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	for wf, want := range map[string]string{"base": "base_preview", "inherits": "base_preview", "overrides": ProvisionerNone} {
		st := parsed.Workflows[wf].Stages[1]
		if st.Target == nil || st.Target.Provisioner != want {
			t.Errorf("workflow %s acceptance Target = %+v, want provisioner %q", wf, st.Target, want)
		}
	}
}
