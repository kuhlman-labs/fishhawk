package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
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

// The per-stage environment opt-in (ADR-115 / #4019): an acceptance stage's
// `target.stage_environment: true`. These tests pin the accepted shape, the
// three refusals R1-R3 (each reported at target/stage_environment), the
// whole-target agreement label and the schema shape. Every refusal fixture is
// the accepted fixture with exactly one delta, so the refusal under test is
// the only thing that can reject it.

// stageEnvTargetBlock is the accepted fixture's target block: a named
// provisioner opted into the per-stage environment.
const stageEnvTargetBlock = "        target:\n          provisioner: dev_preview\n          stage_environment: true\n"

// stageEnvEgressBlock renders an `egress` block listing hosts; no hosts
// renders no block at all.
func stageEnvEgressBlock(hosts ...string) string {
	if len(hosts) == 0 {
		return ""
	}
	out := "        egress:\n          target_hosts:\n"
	for _, h := range hosts {
		out += "            - " + strconv.Quote(h) + "\n"
	}
	return out
}

// stageEnvNetworkBlock renders the `permissions.network` spelling of the
// egress allowance.
func stageEnvNetworkBlock(hosts ...string) string {
	out := "        permissions:\n          network:\n            target_hosts:\n"
	for _, h := range hosts {
		out += "              - " + strconv.Quote(h) + "\n"
	}
	return out
}

// stageEnvGroupsBlock renders a concurrency.groups list of one {group, scope}
// entry.
func stageEnvGroupsBlock(group, scope string) string {
	return "        concurrency:\n          groups:\n            - group: " + group + "\n              scope: " + scope + "\n"
}

// stageEnvDoc renders a v2 workflow `wf` of an implement stage and an
// acceptance stage (index 1) carrying the given blocks verbatim.
func stageEnvDoc(blocks ...string) []byte {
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

// stageEnvPath is where R1-R3 report.
const stageEnvPath = "/workflows/wf/stages/1/target/stage_environment"

// wantStageEnvRefusal asserts err is exactly one *ValidationError at
// stageEnvPath with message want.
func wantStageEnvRefusal(t *testing.T, err error, want string) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error = %v (%T), want *ValidationError", err, err)
	}
	if ve.Path != stageEnvPath {
		t.Errorf("Path = %q, want %q", ve.Path, stageEnvPath)
	}
	if ve.Message != want {
		t.Errorf("Message = %q,\nwant %q", ve.Message, want)
	}
}

// TestValidate_StageEnvironment_Accepted: a named provisioner opted in with
// exactly one loopback target host validates, under either egress spelling
// and either accepted host (localhost case-insensitively, 127.0.0.1), and the
// opt-in survives the typed decode.
func TestValidate_StageEnvironment_Accepted(t *testing.T) {
	cases := map[string]string{
		"localhost":            stageEnvEgressBlock("localhost:8090"),
		"LOCALHOST":            stageEnvEgressBlock("LOCALHOST:8090"),
		"127.0.0.1":            stageEnvEgressBlock("127.0.0.1:9000"),
		"port 65535":           stageEnvEgressBlock("localhost:65535"),
		"permissions spelling": stageEnvNetworkBlock("localhost:8090"),
	}
	for name, egress := range cases {
		t.Run(name, func(t *testing.T) {
			parsed, err := ParseBytes(stageEnvDoc(stageEnvTargetBlock, egress))
			if err != nil {
				t.Fatalf("ParseBytes: %v", err)
			}
			st := parsed.Workflows["wf"].Stages[1]
			if st.Target == nil || !st.Target.StageEnvironment || st.Target.Provisioner != "dev_preview" {
				t.Errorf("Target = %+v, want provisioner dev_preview with StageEnvironment true", st.Target)
			}
		})
	}
}

// TestValidate_StageEnvironment_FalseOrAbsentUntouched: a stage that has not
// opted in (false or absent) never reaches R1-R3, so `none`, two non-loopback
// hosts and the host preview-target group all stay legal on it.
func TestValidate_StageEnvironment_FalseOrAbsentUntouched(t *testing.T) {
	for name, target := range map[string]string{
		"absent": "        target:\n          provisioner: none\n",
		"false":  "        target:\n          provisioner: none\n          stage_environment: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			parsed, err := ParseBytes(stageEnvDoc(target,
				stageEnvEgressBlock("staging.example.com:443", "api.example.com:443"),
				stageEnvGroupsBlock("preview-target", "host")))
			if err != nil {
				t.Fatalf("ParseBytes: %v", err)
			}
			if parsed.Workflows["wf"].Stages[1].Target.StageEnvironment {
				t.Error("StageEnvironment = true, want false")
			}
		})
	}
}

// TestValidate_StageEnvironment_RefusesProvisionerNone (R1). The fixture is
// the accepted fixture with provisioner `none`, so without R1 it validates.
func TestValidate_StageEnvironment_RefusesProvisionerNone(t *testing.T) {
	_, err := ParseBytes(stageEnvDoc(
		"        target:\n          provisioner: none\n          stage_environment: true\n",
		stageEnvEgressBlock("localhost:8090")))
	wantStageEnvRefusal(t, err, fmt.Sprintf(MsgFmtTargetStageEnvironmentExternal, "wf", "acceptance"))
}

// TestValidate_StageEnvironment_RefusesEgressShape (R2). Each row differs from
// the accepted fixture only in egress. The `127.0.0.2:9000` row pins the
// narrowing to the two accepted hosts: a rule widened to any 127/8 literal
// accepts it. `[::1]:9000` is refused by the schema's host grammar first, so
// that row bypasses the schema (the accepted Spec with its hosts replaced,
// passed straight to Validate) to reach R2.
func TestValidate_StageEnvironment_RefusesEgressShape(t *testing.T) {
	cases := []struct {
		name   string
		egress string   // the YAML egress block, parsed through ParseBytes
		bypass []string // when non-nil: the hosts set on the parsed accepted Spec, then Validate
		want   []string // the hosts the message renders
	}{
		{name: "no egress block", egress: "", want: nil},
		{name: "two hosts", egress: stageEnvEgressBlock("localhost:8090", "localhost:8091"), want: []string{"localhost:8090", "localhost:8091"}},
		{name: "remote host", egress: stageEnvEgressBlock("staging.example.com:443"), want: []string{"staging.example.com:443"}},
		{name: "other 127/8 literal", egress: stageEnvEgressBlock("127.0.0.2:9000"), want: []string{"127.0.0.2:9000"}},
		{name: "ipv6 loopback", bypass: []string{"[::1]:9000"}, want: []string{"[::1]:9000"}},
		{name: "localhost without a port", egress: stageEnvEgressBlock("localhost"), want: []string{"localhost"}},
		{name: "port zero", egress: stageEnvEgressBlock("localhost:0"), want: []string{"localhost:0"}},
		{name: "port above 65535", egress: stageEnvEgressBlock("localhost:65536"), want: []string{"localhost:65536"}},
		{name: "leading zero port", egress: stageEnvEgressBlock("localhost:08090"), want: []string{"localhost:08090"}},
		{name: "permissions spelling, two hosts", egress: stageEnvNetworkBlock("localhost:8090", "127.0.0.1:9000"), want: []string{"localhost:8090", "127.0.0.1:9000"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.bypass != nil {
				parsed, perr := ParseBytes(stageEnvDoc(stageEnvTargetBlock, stageEnvEgressBlock("localhost:8090")))
				if perr != nil {
					t.Fatalf("ParseBytes(accepted fixture): %v", perr)
				}
				parsed.Workflows["wf"].Stages[1].Egress.TargetHosts = tc.bypass
				err = Validate(parsed)
			} else {
				_, err = ParseBytes(stageEnvDoc(stageEnvTargetBlock, tc.egress))
			}
			wantStageEnvRefusal(t, err, fmt.Sprintf(MsgFmtTargetStageEnvironmentEgress, "wf", "acceptance", tc.want))
		})
	}
	// A Spec built in Go that carries only the permissions.network spelling
	// (ParseBytes would have folded it into Egress) is judged on those hosts:
	// the message names them, not an empty list.
	t.Run("hand-built permissions.network only", func(t *testing.T) {
		parsed, err := ParseBytes(stageEnvDoc(stageEnvTargetBlock, stageEnvNetworkBlock("localhost:8090")))
		if err != nil {
			t.Fatalf("ParseBytes(accepted fixture): %v", err)
		}
		st := &parsed.Workflows["wf"].Stages[1]
		hosts := []string{"localhost:8090", "localhost:8091"}
		st.Egress = nil
		st.Permissions.Network = &StageEgress{TargetHosts: hosts}
		wantStageEnvRefusal(t, Validate(parsed), fmt.Sprintf(MsgFmtTargetStageEnvironmentEgress, "wf", "acceptance", hosts))
	})
}

// TestValidate_StageEnvironment_RefusesHostPreviewTarget (R3). The only delta
// from the accepted fixture is the host preview-target entry. The plain row
// goes through ParseBytes and is the real control. The case- and
// whitespace-folded rows cannot pass the schema (its group pattern and scope
// enum are lowercase), so they BYPASS it: the parsed plain-row Spec is
// mutated and passed straight to Validate, pinning the canonical fold as the
// backstop for a Spec built in Go. A repository-scoped preview-target entry,
// and the single-group shorthand (always repository-scoped), are accepted.
func TestValidate_StageEnvironment_RefusesHostPreviewTarget(t *testing.T) {
	want := fmt.Sprintf(MsgFmtTargetStageEnvironmentPreviewTarget, "wf", "acceptance")
	plain := stageEnvDoc(stageEnvTargetBlock, stageEnvEgressBlock("localhost:8090"), stageEnvGroupsBlock("preview-target", "host"))
	t.Run("plain", func(t *testing.T) {
		_, err := ParseBytes(plain)
		wantStageEnvRefusal(t, err, want)
	})
	for name, g := range map[string]StageConcurrencyGroup{
		"upper scope":       {Group: "preview-target", Scope: "HOST"},
		"mixed-case group":  {Group: "Preview-Target", Scope: "host"},
		"padded scope":      {Group: "preview-target", Scope: " host "},
		"padded upper both": {Group: " PREVIEW-TARGET\t", Scope: "Host "},
	} {
		t.Run("schema bypass: "+name, func(t *testing.T) {
			parsed, err := ParseBytes(stageEnvDoc(stageEnvTargetBlock, stageEnvEgressBlock("localhost:8090"), stageEnvGroupsBlock("other", "repository")))
			if err != nil {
				t.Fatalf("ParseBytes(base fixture): %v", err)
			}
			parsed.Workflows["wf"].Stages[1].Concurrency.Groups = []StageConcurrencyGroup{g}
			wantStageEnvRefusal(t, Validate(parsed), want)
		})
	}
	for name, block := range map[string]string{
		"repository-scoped preview-target": stageEnvGroupsBlock("preview-target", "repository"),
		"single-group shorthand":           "        concurrency:\n          group: preview-target\n",
	} {
		t.Run("accepted: "+name, func(t *testing.T) {
			if _, err := ParseBytes(stageEnvDoc(stageEnvTargetBlock, stageEnvEgressBlock("localhost:8090"), block)); err != nil {
				t.Errorf("ParseBytes = %v, want accepted", err)
			}
		})
	}
}

// TestValidate_StageEnvironment_TargetsAgree: the workflow-wide agreement rule
// compares the WHOLE target. false and absent declare the same thing and
// agree; true against absent is rejected naming the later stage. Without the
// opt-in suffix in targetDeclLabel both stages render identically and the
// true-vs-absent pair validates.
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
		if _, err := ParseBytes(twoAcceptanceDoc(pair[0], pair[1])); err != nil {
			t.Errorf("%s: ParseBytes = %v, want accepted", name, err)
		}
	}
	cases := []struct {
		name          string
		first, second string
		wantGot       string
		wantFirst     string
	}{
		{"true vs absent", optedIn, absent, `target.provisioner "a"`, `target.provisioner "a", target.stage_environment true`},
		{"absent vs true", absent, optedIn, `target.provisioner "a", target.stage_environment true`, `target.provisioner "a"`},
		{"true vs false", optedIn, optedOut, `target.provisioner "a"`, `target.provisioner "a", target.stage_environment true`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseBytes(twoAcceptanceDoc(tc.first, tc.second))
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("ParseBytes error = %v (%T), want *ValidationError", err, err)
			}
			if want := "/workflows/wf/stages/2/target"; ve.Path != want {
				t.Errorf("Path = %q, want %q", ve.Path, want)
			}
			want := fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, "wf", "acceptance_2", tc.wantGot, "acceptance", tc.wantFirst)
			if ve.Message != want {
				t.Errorf("Message = %q,\nwant %q", ve.Message, want)
			}
		})
	}
}

// TestParseBytes_StageEnvironmentShape: a non-boolean value and an unknown
// target key are SCHEMA rejections under the stage's target.
func TestParseBytes_StageEnvironmentShape(t *testing.T) {
	for name, target := range map[string]string{
		"string value":  "        target:\n          provisioner: dev_preview\n          stage_environment: \"yes\"\n",
		"numeric value": "        target:\n          provisioner: dev_preview\n          stage_environment: 1\n",
		"unknown key":   "        target:\n          provisioner: dev_preview\n          stage_env: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseBytes(stageEnvDoc(target, stageEnvEgressBlock("localhost:8090")))
			var se *SchemaError
			if !errors.As(err, &se) {
				t.Fatalf("ParseBytes error = %v (%T), want a *SchemaError", err, err)
			}
			if !strings.HasPrefix(se.Path, "/workflows/wf/stages/1/target") {
				t.Errorf("SchemaError.Path = %q, want under /workflows/wf/stages/1/target", se.Path)
			}
		})
	}
}

// The spec-declared provisioner (ADR-160 D1 / #5988): an acceptance stage's
// `target.provision` block. These tests pin the parse, the schema shape
// (oneOf exactly-one, the closed block, argv and budget shapes), every
// semantic copy, the 4 KiB argv cap, the single egress target host, R1-R3
// applied unchanged, the one-target rule's fingerprinted label and the
// whole-block extends merge. Every provision fixture carries exactly one
// egress target host unless the case is about the count, so the count rule
// cannot mask the rule under test. The CLI tests in
// cli/internal/spec/acceptance_target_test.go run the same fixtures with the
// same expected outcomes and literal labels.

// provisionBlock renders a `provision:` block under a stage's `target:`, one
// key line per argument.
func provisionBlock(lines ...string) string {
	out := "          provision:\n"
	for _, l := range lines {
		out += "            " + l + "\n"
	}
	return out
}

// provisionEgress is the single non-loopback egress target host every
// provision fixture carries, rendered at stage level after the target block.
const provisionEgress = "        egress:\n          target_hosts:\n            - \"preview.example.com:443\"\n"

// provisionTarget is a provision block plus the single egress host: the body
// targetDoc / twoAcceptanceDoc insert after `target:`.
func provisionTarget(lines ...string) string {
	return provisionBlock(lines...) + provisionEgress
}

// provisionTargetPath is where the size cap and egress count report.
const provisionTargetPath = "/workflows/wf/stages/2/target/provision"

func intPtr(n int) *int { return &n }

// wantTargetRefusal asserts err is a *ValidationError with exactly path and
// message.
func wantTargetRefusal(t *testing.T, err error, path, message string) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error = %v (%T), want *ValidationError", err, err)
	}
	if ve.Path != path {
		t.Errorf("Path = %q, want %q", ve.Path, path)
	}
	if ve.Message != message {
		t.Errorf("Message = %q,\nwant %q", ve.Message, message)
	}
}

// TestParseBytes_TargetProvision is the done-means: a full `target.provision`
// block decodes onto Stage.Target.Provision with every value through the
// DisallowUnknownFields decode and validates; a minimal argv-only block keeps
// absent distinct from empty and zero.
func TestParseBytes_TargetProvision(t *testing.T) {
	parsed, err := ParseBytes(targetDoc("", provisionTarget(
		`argv: ["scripts/dev", "preview"]`,
		`teardown_argv: ["scripts/dev", "preview-down"]`,
		"timeout_secs: 900",
		"ready_timeout_secs: 30",
	)))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	target := parsed.Workflows["wf"].Stages[2].Target
	if target == nil || target.Provision == nil {
		t.Fatalf("Target = %+v, want a decoded Provision block", target)
	}
	if target.Provisioner != "" {
		t.Errorf("Provisioner = %q, want empty", target.Provisioner)
	}
	want := StageProvision{
		Argv:             []string{"scripts/dev", "preview"},
		TeardownArgv:     []string{"scripts/dev", "preview-down"},
		TimeoutSecs:      intPtr(900),
		ReadyTimeoutSecs: intPtr(30),
	}
	if !reflect.DeepEqual(*target.Provision, want) {
		t.Errorf("Provision = %+v, want %+v", *target.Provision, want)
	}

	minimal, err := ParseBytes(targetDoc("", provisionTarget(`argv: ["scripts/dev", "preview"]`)))
	if err != nil {
		t.Fatalf("ParseBytes(minimal): %v", err)
	}
	p := minimal.Workflows["wf"].Stages[2].Target.Provision
	if p == nil || p.TeardownArgv != nil || p.TimeoutSecs != nil || p.ReadyTimeoutSecs != nil {
		t.Errorf("minimal Provision = %+v, want argv only with nil teardown_argv and nil budgets", p)
	}
}

// TestParseBytes_TargetProvisionShape: every malformed block is a SCHEMA
// rejection under the stage's target. Asserting the *SchemaError TYPE isolates
// the schema from the semantic copy, which would otherwise reject neither,
// both, the argv shapes and the budgets with a *ValidationError.
func TestParseBytes_TargetProvisionShape(t *testing.T) {
	argv := `argv: ["scripts/dev", "preview"]`
	cases := map[string]string{
		"neither key":              "          stage_environment: false\n" + provisionEgress,
		"both keys":                provisionerBlock("dev_preview") + provisionTarget(argv),
		"argv missing":             provisionTarget(`teardown_argv: ["down"]`),
		"argv empty":               provisionTarget("argv: []"),
		"argv empty element":       provisionTarget(`argv: ["a", ""]`),
		"argv non-string element":  provisionTarget(`argv: ["a", 1]`),
		"teardown_argv empty":      provisionTarget(argv, "teardown_argv: []"),
		"teardown empty element":   provisionTarget(argv, `teardown_argv: [""]`),
		"timeout_secs 0":           provisionTarget(argv, "timeout_secs: 0"),
		"timeout_secs -1":          provisionTarget(argv, "timeout_secs: -1"),
		"timeout_secs string":      provisionTarget(argv, `timeout_secs: "300"`),
		"timeout_secs 86401":       provisionTarget(argv, "timeout_secs: 86401"),
		"timeout_secs 2^63":        provisionTarget(argv, "timeout_secs: 9223372036854775808"),
		"ready_timeout_secs 0":     provisionTarget(argv, "ready_timeout_secs: 0"),
		"ready_timeout_secs 1.5":   provisionTarget(argv, "ready_timeout_secs: 1.5"),
		"unknown provision key":    provisionTarget(argv, "x: 1"),
		"argv element over 4096 B": provisionTarget(`argv: ["` + strings.Repeat("a", 4097) + `"]`),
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
}

// TestParseBytes_TargetProvisionBudgetEdges (approval condition 1c): the
// budget boundaries both validators must agree on. 300.0 is an integral float
// the schema's integer type admits and the JSON re-marshal decodes into *int;
// 86400 is the maximum. The refusals are asserted in
// TestParseBytes_TargetProvisionShape (86401, 2^63 and 1.5 as *SchemaError,
// never the untyped "internal: decode to Spec" error).
func TestParseBytes_TargetProvisionBudgetEdges(t *testing.T) {
	for line, want := range map[string]int{"timeout_secs: 300.0": 300, "timeout_secs: 86400": 86400} {
		t.Run(line, func(t *testing.T) {
			parsed, err := ParseBytes(targetDoc("", provisionTarget(`argv: ["preview"]`, line)))
			if err != nil {
				t.Fatalf("ParseBytes: %v", err)
			}
			got := parsed.Workflows["wf"].Stages[2].Target.Provision.TimeoutSecs
			if got == nil || *got != want {
				t.Errorf("TimeoutSecs = %v, want %d", got, want)
			}
		})
	}
}

// TestValidate_TargetProvisionSemantic pins every semantic copy: the accepted
// fixture is parsed (the schema has passed), mutated by exactly one delta and
// passed straight to Validate, so the branch under test is the only thing in
// the path that can reject it.
func TestValidate_TargetProvisionSemantic(t *testing.T) {
	const target = "/workflows/wf/stages/2/target"
	argvMsg := func(key string) string { return fmt.Sprintf(MsgFmtTargetProvisionArgv, "wf", "acceptance", key) }
	budgetMsg := func(key string) string {
		return fmt.Sprintf(MsgFmtTargetProvisionBudget, "wf", "acceptance", key, targetProvisionBudgetMaxSecs)
	}
	cases := []struct {
		name     string
		mutate   func(*StageTarget)
		wantPath string
		wantMsg  string
	}{
		{"neither", func(tg *StageTarget) { tg.Provision = nil }, target, fmt.Sprintf(MsgFmtTargetNoSource, "wf", "acceptance")},
		{"both", func(tg *StageTarget) { tg.Provisioner = "dev_preview" }, target, fmt.Sprintf(MsgFmtTargetBothSources, "wf", "acceptance")},
		{"argv nil", func(tg *StageTarget) { tg.Provision.Argv = nil }, target + "/provision/argv", argvMsg("argv")},
		{"argv empty", func(tg *StageTarget) { tg.Provision.Argv = []string{} }, target + "/provision/argv", argvMsg("argv")},
		{"argv empty element", func(tg *StageTarget) { tg.Provision.Argv = []string{"a", ""} }, target + "/provision/argv", argvMsg("argv")},
		{"teardown_argv non-nil empty", func(tg *StageTarget) { tg.Provision.TeardownArgv = []string{} }, target + "/provision/teardown_argv", argvMsg("teardown_argv")},
		{"teardown_argv empty element", func(tg *StageTarget) { tg.Provision.TeardownArgv = []string{""} }, target + "/provision/teardown_argv", argvMsg("teardown_argv")},
		{"timeout_secs 0", func(tg *StageTarget) { tg.Provision.TimeoutSecs = intPtr(0) }, target + "/provision/timeout_secs", budgetMsg("timeout_secs")},
		{"timeout_secs -1", func(tg *StageTarget) { tg.Provision.TimeoutSecs = intPtr(-1) }, target + "/provision/timeout_secs", budgetMsg("timeout_secs")},
		{"timeout_secs 86401", func(tg *StageTarget) { tg.Provision.TimeoutSecs = intPtr(86401) }, target + "/provision/timeout_secs", budgetMsg("timeout_secs")},
		{"ready_timeout_secs 0", func(tg *StageTarget) { tg.Provision.ReadyTimeoutSecs = intPtr(0) }, target + "/provision/ready_timeout_secs", budgetMsg("ready_timeout_secs")},
		{"ready_timeout_secs 86401", func(tg *StageTarget) { tg.Provision.ReadyTimeoutSecs = intPtr(86401) }, target + "/provision/ready_timeout_secs", budgetMsg("ready_timeout_secs")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := ParseBytes(targetDoc("", provisionTarget(`argv: ["scripts/dev", "preview"]`)))
			if err != nil {
				t.Fatalf("ParseBytes(accepted fixture): %v", err)
			}
			tc.mutate(parsed.Workflows["wf"].Stages[2].Target)
			wantTargetRefusal(t, Validate(parsed), tc.wantPath, tc.wantMsg)
		})
	}
	// The boundary budgets stay accepted by the semantic copy.
	parsed, err := ParseBytes(targetDoc("", provisionTarget(`argv: ["preview"]`)))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	p := parsed.Workflows["wf"].Stages[2].Target.Provision
	p.TimeoutSecs, p.ReadyTimeoutSecs = intPtr(1), intPtr(targetProvisionBudgetMaxSecs)
	if err := Validate(parsed); err != nil {
		t.Errorf("Validate(budgets 1 and %d) = %v, want nil", targetProvisionBudgetMaxSecs, err)
	}
}

// TestStageProvision_DisallowUnknownFields: the typed decode ParseBytes runs
// refuses a key StageProvision or StageTarget does not declare, and a full
// valid block round-trips, proving the struct declares every schema key.
func TestStageProvision_DisallowUnknownFields(t *testing.T) {
	decode := func(doc string, into any) error {
		dec := json.NewDecoder(bytes.NewReader([]byte(doc)))
		dec.DisallowUnknownFields()
		return dec.Decode(into)
	}
	if err := decode(`{"argv":["a"],"x":1}`, &StageProvision{}); err == nil {
		t.Error("StageProvision decode of an unknown key = nil, want an error")
	}
	if err := decode(`{"provision":{"argv":["a"]},"x":1}`, &StageTarget{}); err == nil {
		t.Error("StageTarget decode of an unknown key = nil, want an error")
	}
	var got StageTarget
	full := `{"provision":{"argv":["a","b"],"teardown_argv":["c"],"timeout_secs":900,"ready_timeout_secs":30},"stage_environment":true}`
	if err := decode(full, &got); err != nil {
		t.Fatalf("decode(full block) = %v, want nil", err)
	}
	want := StageTarget{
		Provision:        &StageProvision{Argv: []string{"a", "b"}, TeardownArgv: []string{"c"}, TimeoutSecs: intPtr(900), ReadyTimeoutSecs: intPtr(30)},
		StageEnvironment: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decoded = %+v, want %+v", got, want)
	}
	out, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(out) != full {
		t.Errorf("round-trip = %s, want %s", out, full)
	}
}

// TestParseBytes_TargetProvisionArgvCap: the 4 KiB cap counts every argv and
// teardown_argv element's bytes. Each element is under the schema's
// per-element maxLength and the stage has exactly one egress host, so the
// semantic cap is the only control in the path.
func TestParseBytes_TargetProvisionArgvCap(t *testing.T) {
	doc := func(teardown int) []byte {
		return targetDoc("", provisionTarget(
			`argv: ["`+strings.Repeat("a", 2000)+`", "`+strings.Repeat("b", 1000)+`"]`,
			`teardown_argv: ["`+strings.Repeat("c", teardown)+`"]`,
		))
	}
	if _, err := ParseBytes(doc(1096)); err != nil {
		t.Errorf("ParseBytes(4096 bytes) = %v, want accepted", err)
	}
	_, err := ParseBytes(doc(1097))
	wantTargetRefusal(t, err, provisionTargetPath, fmt.Sprintf(MsgFmtTargetProvisionArgvTooLarge, "wf", "acceptance", 4097, 4096))
}

// TestParseBytes_TargetProvisionEgressCount: a provision stage must resolve
// exactly one egress target host. stage_environment is OFF in every fixture,
// so R2 cannot mask the count; the accepted single non-loopback host proves
// the rule is a count, not R2's loopback rule.
func TestParseBytes_TargetProvisionEgressCount(t *testing.T) {
	block := provisionBlock(`argv: ["preview"]`)
	cases := []struct {
		name   string
		egress string
		hosts  []string
	}{
		{"no egress block", "", nil},
		{"two hosts", stageEnvEgressBlock("a.example.com:443", "b.example.com:443"), []string{"a.example.com:443", "b.example.com:443"}},
		{"two hosts, permissions spelling", stageEnvNetworkBlock("a.example.com:443", "b.example.com:443"), []string{"a.example.com:443", "b.example.com:443"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseBytes(targetDoc("", block+tc.egress))
			wantTargetRefusal(t, err, provisionTargetPath, fmt.Sprintf(MsgFmtTargetProvisionEgress, "wf", "acceptance", tc.hosts))
		})
	}
	if _, err := ParseBytes(targetDoc("", block+stageEnvEgressBlock("preview.example.com:443"))); err != nil {
		t.Errorf("ParseBytes(one non-loopback host) = %v, want accepted", err)
	}
}

// TestValidate_TargetProvisionStageEnvironment: R1-R3 apply to a provision
// stage unchanged. One loopback host is accepted; a single non-loopback host
// passes the count and gets R2's refusal only; the host preview-target group
// gets R3's.
func TestValidate_TargetProvisionStageEnvironment(t *testing.T) {
	target := "        target:\n" + provisionBlock(`argv: ["preview"]`) + "          stage_environment: true\n"
	parsed, err := ParseBytes(stageEnvDoc(target, stageEnvEgressBlock("localhost:8090")))
	if err != nil {
		t.Fatalf("ParseBytes(accepted): %v", err)
	}
	if tg := parsed.Workflows["wf"].Stages[1].Target; tg.Provision == nil || !tg.StageEnvironment {
		t.Errorf("Target = %+v, want Provision with StageEnvironment true", tg)
	}
	_, err = ParseBytes(stageEnvDoc(target, stageEnvEgressBlock("preview.example.com:443")))
	wantStageEnvRefusal(t, err, fmt.Sprintf(MsgFmtTargetStageEnvironmentEgress, "wf", "acceptance", []string{"preview.example.com:443"}))
	_, err = ParseBytes(stageEnvDoc(target, stageEnvEgressBlock("localhost:8090"), stageEnvGroupsBlock("preview-target", "host")))
	wantStageEnvRefusal(t, err, fmt.Sprintf(MsgFmtTargetStageEnvironmentPreviewTarget, "wf", "acceptance"))
}

// The literal labels both modules render for the provision fixtures below
// (sha256 of the canonical string, first 12 hex). The CLI test asserts the
// same literals.
const (
	labelProvisionPreview  = "target.provision (sha256:2f8d9bf9f4df)" // argv ["preview"]
	labelProvisionPreviewA = "target.provision (sha256:ccf1d1e3d3a0)" // argv ["preview" "a"]
	labelProvisionPreviewB = "target.provision (sha256:4de13ae8fcbd)" // argv ["preview" "b"]
	// argv ["preview" "22724114"] and ["preview" "30997285"]: distinct
	// canonical strings whose 12-hex fingerprints COLLIDE.
	labelProvisionCollision = "target.provision (sha256:259d40d939bb)"
)

// TestValidate_AcceptanceTargetsDifferProvision extends the one-target rule to
// provision blocks: provision vs a name, two different blocks and provision vs
// absent are refused with literal fingerprinted labels; identical blocks
// agree. The collision row (approval condition 3) has two blocks whose
// LABELS are identical: only the full canonical comparison refuses it.
func TestValidate_AcceptanceTargetsDifferProvision(t *testing.T) {
	pv := func(argv string) string { return provisionTarget("argv: " + argv) }
	cases := []struct {
		name          string
		first, second string
		wantPath      string
		wantGot       string
		wantFirst     string
	}{
		{"provision vs name", provisionerBlock("a"), pv(`["preview"]`), "/workflows/wf/stages/2/target", labelProvisionPreview, `target.provisioner "a"`},
		{"two provision blocks", pv(`["preview", "a"]`), pv(`["preview", "b"]`), "/workflows/wf/stages/2/target", labelProvisionPreviewB, labelProvisionPreviewA},
		{"provision vs absent", pv(`["preview"]`), "", "/workflows/wf/stages/2", "no target", labelProvisionPreview},
		{"fingerprint collision", pv(`["preview", "22724114"]`), pv(`["preview", "30997285"]`), "/workflows/wf/stages/2/target", labelProvisionCollision, labelProvisionCollision},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseBytes(twoAcceptanceDoc(tc.first, tc.second))
			want := fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, "wf", "acceptance_2", tc.wantGot, "acceptance", tc.wantFirst)
			wantTargetRefusal(t, err, tc.wantPath, want)
		})
	}
	if _, err := ParseBytes(twoAcceptanceDoc(pv(`["preview", "a"]`), pv(`["preview", "a"]`))); err != nil {
		t.Errorf("identical provision blocks: ParseBytes = %v, want accepted", err)
	}
	// 300.0 and 300 declare the same budget once decoded into *int, so the
	// two stages agree.
	if _, err := ParseBytes(twoAcceptanceDoc(provisionTarget(`argv: ["preview"]`, "timeout_secs: 300.0"), provisionTarget(`argv: ["preview"]`, "timeout_secs: 300"))); err != nil {
		t.Errorf("300.0 vs 300: ParseBytes = %v, want accepted", err)
	}
}

// TestTargetDeclKey_ComparesFullCanonical (approval condition 3): agreement is
// decided on the FULL canonical string, never the truncated fingerprint the
// label renders. Budgets compare as declared.
func TestTargetDeclKey_ComparesFullCanonical(t *testing.T) {
	a := &StageTarget{Provision: &StageProvision{Argv: []string{"preview", "22724114"}}}
	b := &StageTarget{Provision: &StageProvision{Argv: []string{"preview", "30997285"}}}
	if targetDeclLabel(a) != targetDeclLabel(b) {
		t.Fatalf("fixture: labels %q and %q no longer collide", targetDeclLabel(a), targetDeclLabel(b))
	}
	if want := `target.provision argv=["preview" "22724114"];teardown_argv=[];timeout_secs=0;ready_timeout_secs=0`; targetDeclKey(a) != want {
		t.Errorf("targetDeclKey = %q, want %q", targetDeclKey(a), want)
	}
	if targetDeclKey(a) == targetDeclKey(b) {
		t.Errorf("targetDeclKey(a) == targetDeclKey(b) = %q: two different blocks compare equal", targetDeclKey(a))
	}
	declared := &StageTarget{Provision: &StageProvision{Argv: []string{"preview"}, TimeoutSecs: intPtr(300)}, StageEnvironment: true}
	if want := `target.provision argv=["preview"];teardown_argv=[];timeout_secs=300;ready_timeout_secs=0, target.stage_environment true`; targetDeclKey(declared) != want {
		t.Errorf("targetDeclKey(declared budget) = %q, want %q", targetDeclKey(declared), want)
	}
}

// TestParseBytes_TargetProvisionThroughExtends: a provision block is
// inherited whole, and a deriving provisioner name replaces a base provision
// block whole (a key-wise blend would declare both and be refused).
func TestParseBytes_TargetProvisionThroughExtends(t *testing.T) {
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
	parsed, err := ParseBytes(doc)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	for _, wf := range []string{"base", "inherits"} {
		tg := parsed.Workflows[wf].Stages[1].Target
		if tg == nil || tg.Provision == nil || tg.Provisioner != "" ||
			!reflect.DeepEqual(tg.Provision.Argv, []string{"scripts/dev", "preview"}) ||
			tg.Provision.TimeoutSecs == nil || *tg.Provision.TimeoutSecs != 900 {
			t.Errorf("workflow %s acceptance Target = %+v, want the base provision block", wf, tg)
		}
	}
	if tg := parsed.Workflows["overrides"].Stages[1].Target; tg == nil || tg.Provision != nil || tg.Provisioner != ProvisionerNone {
		t.Errorf("workflow overrides acceptance Target = %+v, want provisioner none and no provision block", tg)
	}
}
