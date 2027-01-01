package spec

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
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

// TestTargetMessageParity is the mechanical drift guard for the twelve
// hand-duplicated target messages and the two target.provision caps: both
// source files must declare each constant on one identical line. The
// wants are built from the CLI's own values, so an edit to one module's
// copy fails against the other file.
func TestTargetMessageParity(t *testing.T) {
	wants := []string{
		`const MsgFmtTargetNotAcceptance = ` + strconv.Quote(MsgFmtTargetNotAcceptance),
		`const MsgFmtTargetProvisionerReservedSuffix = ` + strconv.Quote(MsgFmtTargetProvisionerReservedSuffix),
		`const MsgFmtTargetAcceptanceStagesDiffer = ` + strconv.Quote(MsgFmtTargetAcceptanceStagesDiffer),
		`const MsgFmtTargetStageEnvironmentExternal = ` + strconv.Quote(MsgFmtTargetStageEnvironmentExternal),
		`const MsgFmtTargetStageEnvironmentEgress = ` + strconv.Quote(MsgFmtTargetStageEnvironmentEgress),
		`const MsgFmtTargetStageEnvironmentPreviewTarget = ` + strconv.Quote(MsgFmtTargetStageEnvironmentPreviewTarget),
		`const MsgFmtTargetNoSource = ` + strconv.Quote(MsgFmtTargetNoSource),
		`const MsgFmtTargetBothSources = ` + strconv.Quote(MsgFmtTargetBothSources),
		`const MsgFmtTargetProvisionArgv = ` + strconv.Quote(MsgFmtTargetProvisionArgv),
		`const MsgFmtTargetProvisionBudget = ` + strconv.Quote(MsgFmtTargetProvisionBudget),
		`const MsgFmtTargetProvisionArgvTooLarge = ` + strconv.Quote(MsgFmtTargetProvisionArgvTooLarge),
		`const MsgFmtTargetProvisionEgress = ` + strconv.Quote(MsgFmtTargetProvisionEgress),
		`const targetProvisionArgvMaxBytes = ` + strconv.Itoa(targetProvisionArgvMaxBytes),
		`const targetProvisionBudgetMaxSecs = ` + strconv.Itoa(targetProvisionBudgetMaxSecs),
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

// The CLI mirror of the spec-declared provisioner (ADR-160 D1 / #5988). Every
// fixture is the backend test's fixture (backend/internal/spec/
// acceptance_target_test.go), with the same expected outcome and the same
// literal labels.

func cliProvisionBlock(lines ...string) string {
	out := "          provision:\n"
	for _, l := range lines {
		out += "            " + l + "\n"
	}
	return out
}

const cliProvisionEgress = "        egress:\n          target_hosts:\n            - \"preview.example.com:443\"\n"

func cliProvisionTarget(lines ...string) string {
	return cliProvisionBlock(lines...) + cliProvisionEgress
}

const cliProvisionPath = "/workflows/wf/stages/2/target/provision"

// wantCLIEntries asserts err carries exactly want, in order.
func wantCLIEntries(t *testing.T, err error, want ...ValidationErrorEntry) {
	t.Helper()
	entries := validationEntries(t, err)
	if !reflect.DeepEqual(entries, want) {
		t.Errorf("entries = %+v,\nwant exactly %+v", entries, want)
	}
}

// cliProvisionSemanticMessages are every semantic target.provision message a
// fixture of stage "acceptance" could carry, so a schema-shape test can
// assert none of its entries came from the semantic copy.
func cliProvisionSemanticMessages() map[string]bool {
	out := map[string]bool{
		fmt.Sprintf(MsgFmtTargetNoSource, "wf", "acceptance"):    true,
		fmt.Sprintf(MsgFmtTargetBothSources, "wf", "acceptance"): true,
	}
	for _, k := range []string{"argv", "teardown_argv"} {
		out[fmt.Sprintf(MsgFmtTargetProvisionArgv, "wf", "acceptance", k)] = true
	}
	for _, k := range []string{"timeout_secs", "ready_timeout_secs"} {
		out[fmt.Sprintf(MsgFmtTargetProvisionBudget, "wf", "acceptance", k, targetProvisionBudgetMaxSecs)] = true
	}
	out[fmt.Sprintf(msgFmtTargetProvisionUnknownKey, "wf", "acceptance", "x")] = true
	// The total-size cap for the one 4097-byte argv element of the "argv
	// element over 4096 B" shape case (#5988 carry-forward 2a): with the
	// schema's per-element maxLength deleted, this semantic message is the
	// only entry left, and listing it here turns that case RED.
	out[fmt.Sprintf(MsgFmtTargetProvisionArgvTooLarge, "wf", "acceptance", 4097, 4096)] = true
	return out
}

// TestValidateBytes_TargetProvision is the CLI done-means: the full block and
// the minimal argv-only block validate.
func TestValidateBytes_TargetProvision(t *testing.T) {
	full := cliProvisionTarget(
		`argv: ["scripts/dev", "preview"]`,
		`teardown_argv: ["scripts/dev", "preview-down"]`,
		"timeout_secs: 900",
		"ready_timeout_secs: 30",
	)
	for name, block := range map[string]string{"full": full, "minimal": cliProvisionTarget(`argv: ["scripts/dev", "preview"]`)} {
		if err := ValidateBytes(cliTargetDoc("", block)); err != nil {
			t.Errorf("%s: ValidateBytes = %v, want nil", name, err)
		}
	}
}

// TestValidateBytes_TargetProvisionShape mirrors the backend's schema-shape
// table. The CLI collector can expand one schema failure (a oneOf above all)
// into several leaves, so each case asserts at least one entry, EVERY entry
// under the stage's target, and none carrying a semantic message: with the
// schema rule deleted, the semantic copy's message surfaces and fails it.
func TestValidateBytes_TargetProvisionShape(t *testing.T) {
	argv := `argv: ["scripts/dev", "preview"]`
	cases := map[string]string{
		"neither key":              "          stage_environment: false\n" + cliProvisionEgress,
		"both keys":                cliProvisioner("dev_preview") + cliProvisionTarget(argv),
		"argv missing":             cliProvisionTarget(`teardown_argv: ["down"]`),
		"argv empty":               cliProvisionTarget("argv: []"),
		"argv empty element":       cliProvisionTarget(`argv: ["a", ""]`),
		"argv non-string element":  cliProvisionTarget(`argv: ["a", 1]`),
		"teardown_argv empty":      cliProvisionTarget(argv, "teardown_argv: []"),
		"teardown empty element":   cliProvisionTarget(argv, `teardown_argv: [""]`),
		"timeout_secs 0":           cliProvisionTarget(argv, "timeout_secs: 0"),
		"timeout_secs -1":          cliProvisionTarget(argv, "timeout_secs: -1"),
		"timeout_secs string":      cliProvisionTarget(argv, `timeout_secs: "300"`),
		"timeout_secs 86401":       cliProvisionTarget(argv, "timeout_secs: 86401"),
		"timeout_secs 2^63":        cliProvisionTarget(argv, "timeout_secs: 9223372036854775808"),
		"ready_timeout_secs 0":     cliProvisionTarget(argv, "ready_timeout_secs: 0"),
		"ready_timeout_secs 1.5":   cliProvisionTarget(argv, "ready_timeout_secs: 1.5"),
		"unknown provision key":    cliProvisionTarget(argv, "x: 1"),
		"argv element over 4096 B": cliProvisionTarget(`argv: ["` + strings.Repeat("a", 4097) + `"]`),
	}
	semantic := cliProvisionSemanticMessages()
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			entries := validationEntries(t, ValidateBytes(cliTargetDoc("", block)))
			if len(entries) == 0 {
				t.Fatal("no entries, want at least one schema error under the target")
			}
			for _, e := range entries {
				if !strings.HasPrefix(e.Path, "/workflows/wf/stages/2/target") {
					t.Errorf("entry %+v is not under /workflows/wf/stages/2/target", e)
				}
				if semantic[e.Message] {
					t.Errorf("entry %+v is a semantic message; the schema did not reject the block", e)
				}
			}
		})
	}
}

// TestValidateBytes_TargetProvisionBudgetEdges mirrors the backend's
// (approval condition 1c): 300.0 and 86400 are accepted; the refusals are in
// TestValidateBytes_TargetProvisionShape.
func TestValidateBytes_TargetProvisionBudgetEdges(t *testing.T) {
	for _, line := range []string{"timeout_secs: 300.0", "timeout_secs: 86400"} {
		if err := ValidateBytes(cliTargetDoc("", cliProvisionTarget(`argv: ["preview"]`, line))); err != nil {
			t.Errorf("%s: ValidateBytes = %v, want nil", line, err)
		}
	}
}

// TestValidateBytes_TargetProvisionArgvCap mirrors the backend's size-cap test.
func TestValidateBytes_TargetProvisionArgvCap(t *testing.T) {
	doc := func(teardown int) []byte {
		return cliTargetDoc("", cliProvisionTarget(
			`argv: ["`+strings.Repeat("a", 2000)+`", "`+strings.Repeat("b", 1000)+`"]`,
			`teardown_argv: ["`+strings.Repeat("c", teardown)+`"]`,
		))
	}
	if err := ValidateBytes(doc(1096)); err != nil {
		t.Errorf("ValidateBytes(4096 bytes) = %v, want nil", err)
	}
	wantCLIEntries(t, ValidateBytes(doc(1097)), ValidationErrorEntry{
		Path:    cliProvisionPath,
		Message: fmt.Sprintf(MsgFmtTargetProvisionArgvTooLarge, "wf", "acceptance", 4097, 4096),
	})
}

// TestValidateBytes_TargetProvisionEgressCount mirrors the backend's
// egress-count test: stage_environment OFF, so R2 cannot mask the count.
func TestValidateBytes_TargetProvisionEgressCount(t *testing.T) {
	block := cliProvisionBlock(`argv: ["preview"]`)
	cases := []struct {
		name   string
		egress string
		hosts  []string
	}{
		{"no egress block", "", nil},
		{"two hosts", cliStageEnvEgress("a.example.com:443", "b.example.com:443"), []string{"a.example.com:443", "b.example.com:443"}},
		{"two hosts, permissions spelling", cliStageEnvNetwork("a.example.com:443", "b.example.com:443"), []string{"a.example.com:443", "b.example.com:443"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantCLIEntries(t, ValidateBytes(cliTargetDoc("", block+tc.egress)), ValidationErrorEntry{
				Path:    cliProvisionPath,
				Message: fmt.Sprintf(MsgFmtTargetProvisionEgress, "wf", "acceptance", tc.hosts),
			})
		})
	}
	if err := ValidateBytes(cliTargetDoc("", block+cliStageEnvEgress("preview.example.com:443"))); err != nil {
		t.Errorf("ValidateBytes(one non-loopback host) = %v, want nil", err)
	}
}

// TestValidateBytes_TargetProvisionStageEnvironment mirrors the backend's:
// R1-R3 apply to a provision stage unchanged.
func TestValidateBytes_TargetProvisionStageEnvironment(t *testing.T) {
	target := "        target:\n" + cliProvisionBlock(`argv: ["preview"]`) + "          stage_environment: true\n"
	if err := ValidateBytes(cliStageEnvDoc(target, cliStageEnvEgress("localhost:8090"))); err != nil {
		t.Errorf("ValidateBytes(one loopback host) = %v, want nil", err)
	}
	wantCLIStageEnvRefusal(t, ValidateBytes(cliStageEnvDoc(target, cliStageEnvEgress("preview.example.com:443"))),
		fmt.Sprintf(MsgFmtTargetStageEnvironmentEgress, "wf", "acceptance", []string{"preview.example.com:443"}))
	wantCLIStageEnvRefusal(t, ValidateBytes(cliStageEnvDoc(target, cliStageEnvEgress("localhost:8090"), cliStageEnvGroups("preview-target", "host"))),
		fmt.Sprintf(MsgFmtTargetStageEnvironmentPreviewTarget, "wf", "acceptance"))
}

// The literal labels the backend test asserts for the same fixtures.
const (
	cliLabelProvisionPreview   = "target.provision (sha256:2f8d9bf9f4df)"
	cliLabelProvisionPreviewA  = "target.provision (sha256:ccf1d1e3d3a0)"
	cliLabelProvisionPreviewB  = "target.provision (sha256:4de13ae8fcbd)"
	cliLabelProvisionCollision = "target.provision (sha256:259d40d939bb)"
)

// TestValidateBytes_AcceptanceTargetsDifferProvision mirrors the backend's,
// with the same literal labels and the fingerprint-collision row (approval
// condition 3).
func TestValidateBytes_AcceptanceTargetsDifferProvision(t *testing.T) {
	pv := func(argv string) string { return cliProvisionTarget("argv: " + argv) }
	cases := []struct {
		name                       string
		first, second              string
		wantPath, wantGot, wantFst string
	}{
		{"provision vs name", cliProvisioner("a"), pv(`["preview"]`), "/workflows/wf/stages/2/target", cliLabelProvisionPreview, `target.provisioner "a"`},
		{"two provision blocks", pv(`["preview", "a"]`), pv(`["preview", "b"]`), "/workflows/wf/stages/2/target", cliLabelProvisionPreviewB, cliLabelProvisionPreviewA},
		{"provision vs absent", pv(`["preview"]`), "", "/workflows/wf/stages/2", "no target", cliLabelProvisionPreview},
		{"fingerprint collision", pv(`["preview", "22724114"]`), pv(`["preview", "30997285"]`), "/workflows/wf/stages/2/target", cliLabelProvisionCollision, cliLabelProvisionCollision},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantCLIEntries(t, ValidateBytes(cliTwoAcceptanceDoc(tc.first, tc.second)), ValidationErrorEntry{
				Path:    tc.wantPath,
				Message: fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, "wf", "acceptance_2", tc.wantGot, "acceptance", tc.wantFst),
			})
		})
	}
	if err := ValidateBytes(cliTwoAcceptanceDoc(pv(`["preview", "a"]`), pv(`["preview", "a"]`))); err != nil {
		t.Errorf("identical provision blocks: ValidateBytes = %v, want nil", err)
	}
	// 300.0 and 300 declare the same budget, as the backend's *int decode
	// reads them, so the two stages agree.
	if err := ValidateBytes(cliTwoAcceptanceDoc(cliProvisionTarget(`argv: ["preview"]`, "timeout_secs: 300.0"), cliProvisionTarget(`argv: ["preview"]`, "timeout_secs: 300"))); err != nil {
		t.Errorf("300.0 vs 300: ValidateBytes = %v, want nil", err)
	}
}

// TestTargetDeclKey_ComparesFullCanonical mirrors the backend's (approval
// condition 3) over the raw tree: the labels collide, the keys do not, and an
// integral float budget keys as its integer.
func TestTargetDeclKey_ComparesFullCanonical(t *testing.T) {
	stage := func(argv ...any) map[string]any {
		return map[string]any{"target": map[string]any{"provision": map[string]any{"argv": argv}}}
	}
	a, b := stage("preview", "22724114"), stage("preview", "30997285")
	if targetDeclLabel(a) != targetDeclLabel(b) {
		t.Fatalf("fixture: labels %q and %q no longer collide", targetDeclLabel(a), targetDeclLabel(b))
	}
	if want := `target.provision argv=["preview" "22724114"];teardown_argv=[];timeout_secs=0;ready_timeout_secs=0`; targetDeclKey(a) != want {
		t.Errorf("targetDeclKey = %q, want %q", targetDeclKey(a), want)
	}
	if targetDeclKey(a) == targetDeclKey(b) {
		t.Errorf("targetDeclKey(a) == targetDeclKey(b) = %q: two different blocks compare equal", targetDeclKey(a))
	}
	declared := map[string]any{"target": map[string]any{
		"provision":         map[string]any{"argv": []any{"preview"}, "timeout_secs": float64(300)},
		"stage_environment": true,
	}}
	if want := `target.provision argv=["preview"];teardown_argv=[];timeout_secs=300;ready_timeout_secs=0, target.stage_environment true`; targetDeclKey(declared) != want {
		t.Errorf("targetDeclKey(declared budget) = %q, want %q", targetDeclKey(declared), want)
	}
}

// TestCheckStageTarget_ProvisionRawBypass pins every raw semantic copy:
// validateAgentVersions runs over a resolved accepted tree whose provision
// block is mutated by exactly one delta, skipping the schema, so the branch
// under test is the only thing that can report it.
func TestCheckStageTarget_ProvisionRawBypass(t *testing.T) {
	const target = "/workflows/wf/stages/2/target"
	argvEntry := func(key string) ValidationErrorEntry {
		return ValidationErrorEntry{Path: cliProvisionPath + "/" + key, Message: fmt.Sprintf(MsgFmtTargetProvisionArgv, "wf", "acceptance", key)}
	}
	budgetEntry := func(key string) ValidationErrorEntry {
		return ValidationErrorEntry{Path: cliProvisionPath + "/" + key, Message: fmt.Sprintf(MsgFmtTargetProvisionBudget, "wf", "acceptance", key, targetProvisionBudgetMaxSecs)}
	}
	cases := []struct {
		name   string
		mutate func(target, provision map[string]any)
		want   ValidationErrorEntry
	}{
		{"neither", func(tg, _ map[string]any) { delete(tg, "provision") },
			ValidationErrorEntry{Path: target, Message: fmt.Sprintf(MsgFmtTargetNoSource, "wf", "acceptance")}},
		{"both", func(tg, _ map[string]any) { tg["provisioner"] = "dev_preview" },
			ValidationErrorEntry{Path: target, Message: fmt.Sprintf(MsgFmtTargetBothSources, "wf", "acceptance")}},
		{"argv absent", func(_, p map[string]any) { delete(p, "argv") }, argvEntry("argv")},
		{"argv empty", func(_, p map[string]any) { p["argv"] = []any{} }, argvEntry("argv")},
		{"argv not a list", func(_, p map[string]any) { p["argv"] = "preview" }, argvEntry("argv")},
		{"argv empty element", func(_, p map[string]any) { p["argv"] = []any{"a", ""} }, argvEntry("argv")},
		{"argv non-string element", func(_, p map[string]any) { p["argv"] = []any{"a", 1} }, argvEntry("argv")},
		{"teardown_argv empty", func(_, p map[string]any) { p["teardown_argv"] = []any{} }, argvEntry("teardown_argv")},
		{"teardown_argv empty element", func(_, p map[string]any) { p["teardown_argv"] = []any{""} }, argvEntry("teardown_argv")},
		{"timeout_secs 0", func(_, p map[string]any) { p["timeout_secs"] = 0 }, budgetEntry("timeout_secs")},
		{"timeout_secs -1", func(_, p map[string]any) { p["timeout_secs"] = -1 }, budgetEntry("timeout_secs")},
		{"timeout_secs 1.5", func(_, p map[string]any) { p["timeout_secs"] = 1.5 }, budgetEntry("timeout_secs")},
		{"timeout_secs string", func(_, p map[string]any) { p["timeout_secs"] = "300" }, budgetEntry("timeout_secs")},
		{"timeout_secs 86401", func(_, p map[string]any) { p["timeout_secs"] = 86401 }, budgetEntry("timeout_secs")},
		{"timeout_secs 86401.0", func(_, p map[string]any) { p["timeout_secs"] = float64(86401) }, budgetEntry("timeout_secs")},
		{"timeout_secs int64 86401", func(_, p map[string]any) { p["timeout_secs"] = int64(86401) }, budgetEntry("timeout_secs")},
		{"timeout_secs uint64 2^63", func(_, p map[string]any) { p["timeout_secs"] = uint64(1) << 63 }, budgetEntry("timeout_secs")},
		{"timeout_secs float 2^64", func(_, p map[string]any) { p["timeout_secs"] = float64(1 << 64) }, budgetEntry("timeout_secs")},
		{"ready_timeout_secs 0", func(_, p map[string]any) { p["ready_timeout_secs"] = 0 }, budgetEntry("ready_timeout_secs")},
		{"unknown key", func(_, p map[string]any) { p["x"] = 1 },
			ValidationErrorEntry{Path: cliProvisionPath + "/x", Message: fmt.Sprintf(msgFmtTargetProvisionUnknownKey, "wf", "acceptance", "x")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _, _, err := decodeAndResolve(cliTargetDoc("", cliProvisionTarget(`argv: ["scripts/dev", "preview"]`)))
			if err != nil {
				t.Fatalf("decodeAndResolve: %v", err)
			}
			if err := validateAgentVersions(raw); err != nil {
				t.Fatalf("validateAgentVersions(accepted fixture) = %v, want nil", err)
			}
			stage := raw.(map[string]any)["workflows"].(map[string]any)["wf"].(map[string]any)["stages"].([]any)[2].(map[string]any)
			tg := stage["target"].(map[string]any)
			p, _ := tg["provision"].(map[string]any)
			tc.mutate(tg, p)
			wantCLIEntries(t, validateAgentVersions(raw), tc.want)
		})
	}
	// Every accepted budget form, at both bounds.
	for name, v := range map[string]any{"int 1": 1, "int64 86400": int64(86400), "uint64 86400": uint64(86400), "float64 300.0": float64(300), "int 86400": 86400} {
		raw, _, _, err := decodeAndResolve(cliTargetDoc("", cliProvisionTarget(`argv: ["preview"]`)))
		if err != nil {
			t.Fatalf("decodeAndResolve: %v", err)
		}
		stage := raw.(map[string]any)["workflows"].(map[string]any)["wf"].(map[string]any)["stages"].([]any)[2].(map[string]any)
		stage["target"].(map[string]any)["provision"].(map[string]any)["ready_timeout_secs"] = v
		if err := validateAgentVersions(raw); err != nil {
			t.Errorf("budget %s: validateAgentVersions = %v, want nil", name, err)
		}
	}
}

// TestValidateBytes_TargetProvisionThroughExtends mirrors the backend's: a
// provision block is inherited whole, and a deriving provisioner name replaces
// it whole rather than blending into a both-keys block.
func TestValidateBytes_TargetProvisionThroughExtends(t *testing.T) {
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
          provision:
            argv: ["scripts/dev", "preview"]
            timeout_secs: 900
        egress:
          target_hosts:
            - "preview.example.com:443"
  inherits:
    extends: base
  overrides:
    extends: base
    stages:
      - id: acceptance
        target:
          provisioner: none
`)
	if err := ValidateBytes(doc); err != nil {
		t.Errorf("ValidateBytes = %v, want nil", err)
	}

	// ValidateBytes accepts the document whether or not inheritance ran, so
	// the resolved tree is what proves it (#5988 carry-forward 2b): inherits'
	// acceptance stage carries the base provision block whole, and overrides'
	// target is exactly the deriving provisioner with no provision key.
	var raw any
	if err := yaml.Unmarshal(doc, &raw); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if err := resolveV2Reuse(raw); err != nil {
		t.Fatalf("resolveV2Reuse: %v", err)
	}
	workflows, _ := raw.(map[string]any)["workflows"].(map[string]any)
	acceptanceTarget := func(wf string) map[string]any {
		t.Helper()
		w, _ := workflows[wf].(map[string]any)
		stages, _ := w["stages"].([]any)
		for _, st := range stages {
			m, _ := st.(map[string]any)
			if m["id"] == "acceptance" {
				target, _ := m["target"].(map[string]any)
				return target
			}
		}
		t.Fatalf("workflow %q resolved no acceptance stage; stages = %v", wf, stages)
		return nil
	}
	wantProvision := map[string]any{
		"argv":         []any{"scripts/dev", "preview"},
		"timeout_secs": 900,
	}
	if got := acceptanceTarget("inherits")["provision"]; !reflect.DeepEqual(got, wantProvision) {
		t.Errorf("inherits acceptance target.provision = %#v, want %#v (inherited whole from base)", got, wantProvision)
	}
	wantOverride := map[string]any{"provisioner": "none"}
	if got := acceptanceTarget("overrides"); !reflect.DeepEqual(got, wantOverride) {
		t.Errorf("overrides acceptance target = %#v, want exactly %#v (no provision key blended in)", got, wantOverride)
	}
}

// Capture the source directory at init, including under -trimpath.
var replaySpecDir, replaySpecDirErr = os.Getwd()

type replayLeaves struct {
	MaxScenarios *int    `json:"max_scenarios" yaml:"max_scenarios"`
	TimeCap      *string `json:"time_cap" yaml:"time_cap"`
}

type replayCase struct {
	Name, YAML, Expect, Path, Message, Member, Keyword string
	Resolved                                           map[string][]*replayLeaves
}

func replayCases(t *testing.T) []replayCase {
	t.Helper()
	if replaySpecDirErr != nil {
		t.Fatal(replaySpecDirErr)
	}
	data, err := os.ReadFile(filepath.Join(replaySpecDir, "../../../testdata/wire/acceptance_replay_validation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct{ Cases []replayCase }
	if err := json.Unmarshal(data, &corpus); err != nil || len(corpus.Cases) == 0 {
		t.Fatalf("invalid replay cases: %v", err)
	}
	return corpus.Cases
}

// Isolate each schema keyword from typed decoding and semantic checks.
// Each of these complete workflows varies only the replay declaration.
func TestReplaySchema(t *testing.T) {
	for _, tc := range replayCases(t) {
		if tc.Keyword == "" && tc.Name != "zero" {
			continue
		}
		t.Run(tc.Name, func(t *testing.T) {
			var raw any
			if err := yaml.Unmarshal([]byte(tc.YAML), &raw); err != nil {
				t.Fatal(err)
			}
			err := compiledSchemas[2].Validate(raw)
			if tc.Expect == "ACCEPT" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var leaf *jsonschema.ValidationError
			if !errors.As(err, &leaf) {
				t.Fatalf("schema = %v, want %s at %s", err, tc.Keyword, tc.Path)
			}
			for len(leaf.Causes) == 1 {
				leaf = leaf.Causes[0]
			}
			if "/"+joinPointer(leaf.InstanceLocation) != tc.Path || joinPointer(leaf.ErrorKind.KeywordPath()) != tc.Keyword {
				t.Fatalf("got %v, want %s at %s", err, tc.Keyword, tc.Path)
			}
		})
	}
}

func TestValidateBytes_AcceptanceReplay(t *testing.T) {
	for _, tc := range replayCases(t) {
		t.Run(tc.Name, func(t *testing.T) {
			doc := []byte(tc.YAML)
			err := ValidateBytes(doc)
			if tc.Expect == "REJECT" {
				if err == nil {
					t.Fatalf("ValidateBytes accepted, want rejection at %s", tc.Path)
				}
				entries := validationEntries(t, err)
				if len(entries) != 1 || entries[0].Path != tc.Path ||
					(tc.Message != "" && entries[0].Message != tc.Message) || !strings.Contains(entries[0].Message, tc.Member) {
					t.Fatalf("got %+v, want %s message %q member %q", entries, tc.Path, tc.Message, tc.Member)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := ResolveReuse(doc)
			if err != nil {
				t.Fatal(err)
			}
			var resolved struct {
				Workflows map[string]struct {
					Stages []struct{ Replay *replayLeaves }
				}
			}
			if err := yaml.Unmarshal(out, &resolved); err != nil {
				t.Fatal(err)
			}
			got := make(map[string][]*replayLeaves)
			for name, wf := range resolved.Workflows {
				for _, stage := range wf.Stages {
					got[name] = append(got[name], stage.Replay)
				}
			}
			if !reflect.DeepEqual(got, tc.Resolved) {
				t.Fatalf("unexpected replay values after ResolveReuse:\n%s", out)
			}
		})
	}
}
