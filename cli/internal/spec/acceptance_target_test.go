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

// TestTargetMessageParity is the mechanical drift guard for the six
// hand-duplicated target messages: both source files must declare each
// constant on one identical line.
func TestTargetMessageParity(t *testing.T) {
	wants := []string{
		`const MsgFmtTargetNotAcceptance = ` + strconv.Quote(MsgFmtTargetNotAcceptance),
		`const MsgFmtTargetProvisionerReservedSuffix = ` + strconv.Quote(MsgFmtTargetProvisionerReservedSuffix),
		`const MsgFmtTargetAcceptanceStagesDiffer = ` + strconv.Quote(MsgFmtTargetAcceptanceStagesDiffer),
		`const MsgFmtTargetStageEnvironmentExternal = ` + strconv.Quote(MsgFmtTargetStageEnvironmentExternal),
		`const MsgFmtTargetStageEnvironmentEgress = ` + strconv.Quote(MsgFmtTargetStageEnvironmentEgress),
		`const MsgFmtTargetStageEnvironmentPreviewTarget = ` + strconv.Quote(MsgFmtTargetStageEnvironmentPreviewTarget),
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

// The CLI mirror of the per-stage environment opt-in rules (ADR-115 /
// #4019): `fishhawk validate` reports R1-R3 at the backend's path with the
// backend's message. Every refusal fixture is the accepted fixture with one
// delta, so the refusal under test is the only thing that can reject it.

const cliStageEnvTarget = "        target:\n          provisioner: dev_preview\n          stage_environment: true\n"

func cliStageEnvEgress(hosts ...string) string {
	if len(hosts) == 0 {
		return ""
	}
	out := "        egress:\n          target_hosts:\n"
	for _, h := range hosts {
		out += "            - " + strconv.Quote(h) + "\n"
	}
	return out
}

func cliStageEnvNetwork(hosts ...string) string {
	out := "        permissions:\n          network:\n            target_hosts:\n"
	for _, h := range hosts {
		out += "              - " + strconv.Quote(h) + "\n"
	}
	return out
}

func cliStageEnvGroups(group, scope string) string {
	return "        concurrency:\n          groups:\n            - group: " + group + "\n              scope: " + scope + "\n"
}

func cliStageEnvDoc(blocks ...string) []byte {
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
` + strings.Join(blocks, ""))
}

const cliStageEnvPath = "/workflows/wf/stages/1/target/stage_environment"

// cliStageEnvRaw resolves doc to its raw tree and returns it with the
// acceptance stage's map, for the rows that bypass the schema.
func cliStageEnvRaw(t *testing.T, doc []byte) (any, map[string]any) {
	t.Helper()
	raw, _, _, err := decodeAndResolve(doc)
	if err != nil {
		t.Fatalf("decodeAndResolve: %v", err)
	}
	stage := raw.(map[string]any)["workflows"].(map[string]any)["wf"].(map[string]any)["stages"].([]any)[1].(map[string]any)
	return raw, stage
}

func wantCLIStageEnvRefusal(t *testing.T, err error, message string) {
	t.Helper()
	entries := validationEntries(t, err)
	want := ValidationErrorEntry{Path: cliStageEnvPath, Message: message}
	if len(entries) != 1 || entries[0] != want {
		t.Errorf("entries = %+v,\nwant exactly [%+v]", entries, want)
	}
}

// TestValidate_StageEnvironment_Accepted (CLI).
func TestValidate_StageEnvironment_Accepted(t *testing.T) {
	for name, egress := range map[string]string{
		"localhost":            cliStageEnvEgress("localhost:8090"),
		"LOCALHOST":            cliStageEnvEgress("LOCALHOST:8090"),
		"127.0.0.1":            cliStageEnvEgress("127.0.0.1:9000"),
		"permissions spelling": cliStageEnvNetwork("localhost:8090"),
	} {
		if err := ValidateBytes(cliStageEnvDoc(cliStageEnvTarget, egress)); err != nil {
			t.Errorf("%s: ValidateBytes = %v, want nil", name, err)
		}
	}
}

// TestValidate_StageEnvironment_FalseOrAbsentUntouched (CLI): a stage that
// has not opted in never reaches R1-R3.
func TestValidate_StageEnvironment_FalseOrAbsentUntouched(t *testing.T) {
	for name, target := range map[string]string{
		"absent": "        target:\n          provisioner: none\n",
		"false":  "        target:\n          provisioner: none\n          stage_environment: false\n",
	} {
		doc := cliStageEnvDoc(target, cliStageEnvEgress("staging.example.com:443", "api.example.com:443"), cliStageEnvGroups("preview-target", "host"))
		if err := ValidateBytes(doc); err != nil {
			t.Errorf("%s: ValidateBytes = %v, want nil", name, err)
		}
	}
}

// TestValidate_StageEnvironment_RefusesProvisionerNone (CLI R1). The fixture
// is the accepted fixture with provisioner `none`, so without R1 it validates.
func TestValidate_StageEnvironment_RefusesProvisionerNone(t *testing.T) {
	err := ValidateBytes(cliStageEnvDoc(
		"        target:\n          provisioner: none\n          stage_environment: true\n",
		cliStageEnvEgress("localhost:8090")))
	wantCLIStageEnvRefusal(t, err, fmt.Sprintf(MsgFmtTargetStageEnvironmentExternal, "wf", "acceptance"))
}

// TestValidate_StageEnvironment_RefusesEgressShape (CLI R2). `[::1]:9000`
// fails the schema's host grammar first, so that row bypasses the schema:
// the accepted raw tree with its hosts replaced goes straight to the
// semantic sweep.
func TestValidate_StageEnvironment_RefusesEgressShape(t *testing.T) {
	cases := []struct {
		name   string
		egress string
		bypass []any
		want   []string
	}{
		{name: "no egress block", egress: "", want: nil},
		{name: "two hosts", egress: cliStageEnvEgress("localhost:8090", "localhost:8091"), want: []string{"localhost:8090", "localhost:8091"}},
		{name: "remote host", egress: cliStageEnvEgress("staging.example.com:443"), want: []string{"staging.example.com:443"}},
		{name: "other 127/8 literal", egress: cliStageEnvEgress("127.0.0.2:9000"), want: []string{"127.0.0.2:9000"}},
		{name: "ipv6 loopback", bypass: []any{"[::1]:9000"}, want: []string{"[::1]:9000"}},
		{name: "localhost without a port", egress: cliStageEnvEgress("localhost"), want: []string{"localhost"}},
		{name: "port zero", egress: cliStageEnvEgress("localhost:0"), want: []string{"localhost:0"}},
		{name: "port above 65535", egress: cliStageEnvEgress("localhost:65536"), want: []string{"localhost:65536"}},
		{name: "leading zero port", egress: cliStageEnvEgress("localhost:08090"), want: []string{"localhost:08090"}},
		{name: "permissions spelling, two hosts", egress: cliStageEnvNetwork("localhost:8090", "127.0.0.1:9000"), want: []string{"localhost:8090", "127.0.0.1:9000"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.bypass != nil {
				raw, stage := cliStageEnvRaw(t, cliStageEnvDoc(cliStageEnvTarget, cliStageEnvEgress("localhost:8090")))
				stage["egress"].(map[string]any)["target_hosts"] = tc.bypass
				err = validateAgentVersions(raw)
			} else {
				err = ValidateBytes(cliStageEnvDoc(cliStageEnvTarget, tc.egress))
			}
			wantCLIStageEnvRefusal(t, err, fmt.Sprintf(MsgFmtTargetStageEnvironmentEgress, "wf", "acceptance", tc.want))
		})
	}
}

// TestValidate_StageEnvironment_RefusesHostPreviewTarget (CLI R3). The plain
// row goes through ValidateBytes and is the real control; the case- and
// whitespace-folded rows cannot pass the schema, so they BYPASS it by
// replacing the groups list on the resolved raw tree.
func TestValidate_StageEnvironment_RefusesHostPreviewTarget(t *testing.T) {
	want := fmt.Sprintf(MsgFmtTargetStageEnvironmentPreviewTarget, "wf", "acceptance")
	t.Run("plain", func(t *testing.T) {
		err := ValidateBytes(cliStageEnvDoc(cliStageEnvTarget, cliStageEnvEgress("localhost:8090"), cliStageEnvGroups("preview-target", "host")))
		wantCLIStageEnvRefusal(t, err, want)
	})
	for name, entry := range map[string][2]string{
		"upper scope":       {"preview-target", "HOST"},
		"mixed-case group":  {"Preview-Target", "host"},
		"padded scope":      {"preview-target", " host "},
		"padded upper both": {" PREVIEW-TARGET\t", "Host "},
	} {
		t.Run("schema bypass: "+name, func(t *testing.T) {
			raw, stage := cliStageEnvRaw(t, cliStageEnvDoc(cliStageEnvTarget, cliStageEnvEgress("localhost:8090"), cliStageEnvGroups("other", "repository")))
			stage["concurrency"].(map[string]any)["groups"] = []any{map[string]any{"group": entry[0], "scope": entry[1]}}
			wantCLIStageEnvRefusal(t, validateAgentVersions(raw), want)
		})
	}
	for name, block := range map[string]string{
		"repository-scoped preview-target": cliStageEnvGroups("preview-target", "repository"),
		"single-group shorthand":           "        concurrency:\n          group: preview-target\n",
	} {
		if err := ValidateBytes(cliStageEnvDoc(cliStageEnvTarget, cliStageEnvEgress("localhost:8090"), block)); err != nil {
			t.Errorf("%s: ValidateBytes = %v, want nil", name, err)
		}
	}
}

// TestValidate_StageEnvironment_TargetsAgree (CLI): same labels as the
// backend's targetDeclLabel.
func TestValidate_StageEnvironment_TargetsAgree(t *testing.T) {
	const optedIn = "          provisioner: a\n          stage_environment: true\n" +
		"        egress:\n          target_hosts:\n            - \"localhost:8090\"\n"
	const optedOut = "          provisioner: a\n          stage_environment: false\n"
	const absent = "          provisioner: a\n"
	for name, pair := range map[string][2]string{
		"false vs absent": {optedOut, absent},
		"absent vs false": {absent, optedOut},
		"true vs true":    {optedIn, optedIn},
	} {
		if err := ValidateBytes(cliTwoAcceptanceDoc(pair[0], pair[1])); err != nil {
			t.Errorf("%s: ValidateBytes = %v, want nil", name, err)
		}
	}
	cases := []struct {
		name               string
		first, second      string
		wantGot, wantFirst string
	}{
		{"true vs absent", optedIn, absent, `target.provisioner "a"`, `target.provisioner "a", target.stage_environment true`},
		{"absent vs true", absent, optedIn, `target.provisioner "a", target.stage_environment true`, `target.provisioner "a"`},
		{"true vs false", optedIn, optedOut, `target.provisioner "a"`, `target.provisioner "a", target.stage_environment true`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := validationEntries(t, ValidateBytes(cliTwoAcceptanceDoc(tc.first, tc.second)))
			want := ValidationErrorEntry{
				Path:    "/workflows/wf/stages/2/target",
				Message: fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, "wf", "acceptance_2", tc.wantGot, "acceptance", tc.wantFirst),
			}
			if len(entries) != 1 || entries[0] != want {
				t.Errorf("entries = %+v,\nwant exactly [%+v]", entries, want)
			}
		})
	}
}

// TestValidateBytes_StageEnvironmentShape: the CLI schema mirror rejects a
// non-boolean value and an unknown target key.
func TestValidateBytes_StageEnvironmentShape(t *testing.T) {
	for name, target := range map[string]string{
		"string value": "        target:\n          provisioner: dev_preview\n          stage_environment: \"yes\"\n",
		"unknown key":  "        target:\n          provisioner: dev_preview\n          stage_env: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			entries := validationEntries(t, ValidateBytes(cliStageEnvDoc(target, cliStageEnvEgress("localhost:8090"))))
			saw := false
			for _, e := range entries {
				if strings.HasPrefix(e.Path, "/workflows/wf/stages/1/target") {
					saw = true
				}
			}
			if !saw {
				t.Errorf("entries = %+v, want a schema error under /workflows/wf/stages/1/target", entries)
			}
		})
	}
}
