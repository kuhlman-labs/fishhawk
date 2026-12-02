package spec

import (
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
