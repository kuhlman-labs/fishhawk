package spec

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// The CLI mirror of the acceptance target rules (ADR-086 decision 4 / #3796;
// #4659). `fishhawk validate` must report the same path and message the
// backend does for the same spec error.

func cliTargetDoc(implementTarget, acceptanceTarget string) []byte {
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

func cliProvisioner(name string) string {
	return "          provisioner: " + name + "\n"
}

func validationEntries(t *testing.T, err error) []ValidationErrorEntry {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error = %v (%T), want *ValidationError", err, err)
	}
	return ve.Errors
}

// TestValidateBytes_TargetOnAcceptanceAccepted: a declared name and `none`
// validate on an acceptance stage.
func TestValidateBytes_TargetOnAcceptanceAccepted(t *testing.T) {
	for _, name := range []string{"dev_preview", "none"} {
		if err := ValidateBytes(cliTargetDoc("", cliProvisioner(name))); err != nil {
			t.Errorf("provisioner %q: ValidateBytes = %v, want nil", name, err)
		}
	}
}

// TestValidateBytes_TargetRejectedOnNonAcceptanceStage: the block on the
// implement stage is rejected at the backend's path with the backend's
// message. The schema admits `target` on every stage, so checkStageTarget is
// the only thing that rejects it.
func TestValidateBytes_TargetRejectedOnNonAcceptanceStage(t *testing.T) {
	entries := validationEntries(t, ValidateBytes(cliTargetDoc(cliProvisioner("dev_preview"), "")))
	want := ValidationErrorEntry{
		Path:    "/workflows/wf/stages/1/target",
		Message: fmt.Sprintf(MsgFmtTargetNotAcceptance, "wf", "implement", "implement"),
	}
	if len(entries) != 1 || entries[0] != want {
		t.Errorf("entries = %+v,\nwant exactly [%+v]", entries, want)
	}
}

// TestValidateBytes_TargetReservedSuffixIsSchemaRejected pins the CLI schema
// mirror's not-pattern (H2 on #4659): the rejection must come from the SCHEMA
// tier, not the semantic copy — ValidateBytes returns schema errors before
// the semantic sweep runs, so a dropped not-pattern surfaces the semantic
// message instead and fails this test.
func TestValidateBytes_TargetReservedSuffixIsSchemaRejected(t *testing.T) {
	for _, name := range []string{"dev_preview_teardown", "x_ready"} {
		t.Run(name, func(t *testing.T) {
			entries := validationEntries(t, ValidateBytes(cliTargetDoc("", cliProvisioner(name))))
			semantic := fmt.Sprintf(MsgFmtTargetProvisionerReservedSuffix, "wf", "acceptance", name)
			sawTarget := false
			for _, e := range entries {
				if e.Message == semantic {
					t.Errorf("entry %+v is the semantic message; the schema's not-pattern did not reject %q", e, name)
				}
				if strings.HasPrefix(e.Path, "/workflows/wf/stages/2/target") {
					sawTarget = true
				}
			}
			if !sawTarget {
				t.Errorf("entries = %+v, want a schema error under /workflows/wf/stages/2/target", entries)
			}
		})
	}
}

// TestCheckStageTarget_ReservedSuffix pins the SEMANTIC copy (H2 on #4659):
// validateAgentVersions over the resolved raw tree, bypassing the schema,
// rejects the suffix at target/provisioner with the parity message.
func TestCheckStageTarget_ReservedSuffix(t *testing.T) {
	for _, name := range []string{"dev_preview_teardown", "x_ready"} {
		t.Run(name, func(t *testing.T) {
			raw, _, _, err := decodeAndResolve(cliTargetDoc("", cliProvisioner(name)))
			if err != nil {
				t.Fatalf("decodeAndResolve: %v", err)
			}
			entries := validationEntries(t, validateAgentVersions(raw))
			want := ValidationErrorEntry{
				Path:    "/workflows/wf/stages/2/target/provisioner",
				Message: fmt.Sprintf(MsgFmtTargetProvisionerReservedSuffix, "wf", "acceptance", name),
			}
			if len(entries) != 1 || entries[0] != want {
				t.Errorf("entries = %+v,\nwant exactly [%+v]", entries, want)
			}
		})
	}
}

func cliTwoAcceptanceDoc(first, second string) []byte {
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

// TestValidateBytes_AcceptanceTargetsDiffer mirrors the backend's
// TestValidate_AcceptanceTargetsDiffer (H8 on #4659): same paths, same
// rendered message.
func TestValidateBytes_AcceptanceTargetsDiffer(t *testing.T) {
	cases := []struct {
		name                       string
		first, second              string
		wantPath, wantGot, wantFst string
	}{
		{"different names", cliProvisioner("a"), cliProvisioner("b"), "/workflows/wf/stages/2/target", `target.provisioner "b"`, `target.provisioner "a"`},
		{"name vs none", cliProvisioner("a"), cliProvisioner("none"), "/workflows/wf/stages/2/target", `target.provisioner "none"`, `target.provisioner "a"`},
		{"later absent", cliProvisioner("a"), "", "/workflows/wf/stages/2", "no target", `target.provisioner "a"`},
		{"first absent", "", cliProvisioner("a"), "/workflows/wf/stages/2/target", `target.provisioner "a"`, "no target"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := validationEntries(t, ValidateBytes(cliTwoAcceptanceDoc(tc.first, tc.second)))
			want := ValidationErrorEntry{
				Path:    tc.wantPath,
				Message: fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, "wf", "acceptance_2", tc.wantGot, "acceptance", tc.wantFst),
			}
			if len(entries) != 1 || entries[0] != want {
				t.Errorf("entries = %+v,\nwant exactly [%+v]", entries, want)
			}
		})
	}
	for name, pair := range map[string][2]string{
		"both declare a": {cliProvisioner("a"), cliProvisioner("a")},
		"both absent":    {"", ""},
	} {
		if err := ValidateBytes(cliTwoAcceptanceDoc(pair[0], pair[1])); err != nil {
			t.Errorf("%s: ValidateBytes = %v, want nil", name, err)
		}
	}
}

// TestTargetMessageParity is the mechanical drift guard for the three
// hand-duplicated target messages: both source files must declare each
// constant on one identical line.
func TestTargetMessageParity(t *testing.T) {
	wants := []string{
		`const MsgFmtTargetNotAcceptance = ` + strconv.Quote(MsgFmtTargetNotAcceptance),
		`const MsgFmtTargetProvisionerReservedSuffix = ` + strconv.Quote(MsgFmtTargetProvisionerReservedSuffix),
		`const MsgFmtTargetAcceptanceStagesDiffer = ` + strconv.Quote(MsgFmtTargetAcceptanceStagesDiffer),
	}
	for _, path := range []string{
		"../../../backend/internal/spec/validate.go",
		"../../../cli/internal/spec/validate.go",
	} {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, want := range wants {
			if !strings.Contains(string(src), want) {
				t.Errorf("%s does not declare a target message verbatim;\nwant the line: %s\n"+
					"The two modules cannot share a constant, so the backend and CLI copies must stay byte-identical or `fishhawk validate` and the backend will report different text for the same spec error.", path, want)
			}
		}
	}
}

// TestMergeStage_TargetTakenWhole (CLI): a deriving stage's `target`
// replaces the base block whole; the base-only key must not survive.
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
