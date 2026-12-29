package spec_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

type forgeCase struct {
	Name, YAML, Version, Expect, Path, Message string
	Nanoseconds                                int64
}

type forgeCorpus struct {
	Base            string
	Admission, Wait []forgeCase
}

func loadForgeCorpus(t *testing.T) forgeCorpus {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../testdata/wire/forge_checks_validation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c forgeCorpus
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if c.Base == "" || len(c.Admission) == 0 || len(c.Wait) == 0 {
		t.Fatal("empty forge_checks validation corpus")
	}
	for _, version := range []string{"0.5", "1.1", "2"} {
		if _, err := spec.ParseBytes([]byte(c.base(version))); err != nil {
			t.Fatalf("base %s: %v", version, err)
		}
	}
	return c
}

func (c forgeCorpus) base(version string) string {
	if version == "" {
		version = "2"
	}
	return "version: \"" + version + "\"\n" + c.Base
}

func TestForgeChecks_Admission(t *testing.T) {
	c := loadForgeCorpus(t)
	c.run(t, c.Admission)
}

func TestForgeChecks_WaitBounds(t *testing.T) {
	c := loadForgeCorpus(t)
	c.run(t, c.Wait)
}

func (c forgeCorpus) run(t *testing.T, cases []forgeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			doc := []byte(c.base(tc.Version) + tc.YAML + "\n")
			s, err := spec.ParseBytes(doc)
			if tc.Expect == "valid" {
				if err != nil {
					t.Fatalf("ParseBytes: %v", err)
				}
				if tc.Nanoseconds != 0 && s.ForgeChecks.Wait.Nanoseconds() != tc.Nanoseconds {
					t.Errorf("wait = %v, want %dns", s.ForgeChecks.Wait, tc.Nanoseconds)
				}
				return
			}
			var se *spec.SchemaError
			if !errors.As(err, &se) || se.Path != tc.Path || se.Message != tc.Message {
				t.Fatalf("got %v, want SchemaError %s: %s", err, tc.Path, tc.Message)
			}
			if tc.Expect != "range" {
				kind := spec.SchemaErrorLeafKind(se)
				if kind == nil || kind.KeywordPath()[0] != tc.Expect {
					t.Errorf("got keyword %T, want %s", kind, tc.Expect)
				}
			}
		})
	}
}

func parseForge(t *testing.T, doc string) *spec.Spec {
	t.Helper()
	s, err := spec.ParseBytes([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func assertEligible(t *testing.T, f *spec.ForgeChecks, reason string) {
	t.Helper()
	if ok, got := f.Eligible(); ok != (reason == "") || got != reason {
		t.Fatalf("Eligible = (%t, %q), want (%t, %q)", ok, got, reason == "", reason)
	}
}

func TestForgeChecks_ParseAndResolve(t *testing.T) {
	c := loadForgeCorpus(t)
	base := c.base("2")
	if parseForge(t, base).ForgeChecks != nil {
		t.Fatal("absent block populated")
	}
	if got := parseForge(t, base+"forge_checks: {}").ForgeChecks; !reflect.DeepEqual(got, &spec.ForgeChecks{}) {
		t.Fatalf("empty declaration = %+v", got)
	}
	if _, err := spec.ParseBytes([]byte(base + "forge_checks: null")); err == nil {
		t.Fatal("accepted null block")
	}

	ref := "Patch"
	want := &spec.ForgeChecks{
		Mode: "enforce",
		Checks: []spec.ForgeCheck{
			{Name: "Unit tests", App: "github-actions", Workflow: ".github/workflows/unit.yml"},
			{Name: "Patch", App: "ci-2", Workflow: ".github/workflows/coverage.yaml"},
		},
		OutsideVerify:      []string{"Publish"},
		TestedTree:         "head_checkout",
		DisqualifyingPaths: []string{"scripts/**", "ci/*.sh"},
		Wait:               spec.Duration{Duration: 123 * time.Second},
		Attestations:       &spec.ForgeChecksAttestations{Coverage: true, CheckCredentials: true, TestedTree: true, PatchCoverage: true},
		PatchCoverageCheck: &ref,
		PathFilteredJobs: []spec.ForgePathFilteredJob{
			{Name: "Web", Paths: []string{"web/**", "shared/**"}},
			{Name: "Docs", Paths: []string{"docs/**"}},
		},
	}
	doc, err := os.ReadFile(filepath.Join(pkgSrcDir, v2DocPath))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(doc), "## Forge checks (`forge_checks`)")
	_, example, fenced := strings.Cut(section, "```yaml\n")
	block, _, closed := strings.Cut(example, "```")
	if !found || !fenced || !closed {
		t.Fatal("missing forge_checks example in docs/spec/workflow-v2.md")
	}
	f := parseForge(t, base+block).ForgeChecks
	if !reflect.DeepEqual(f, want) || !f.HasAttestedPatchCoverage() {
		t.Fatalf("documented declaration = %+v, want %+v with patch coverage", f, want)
	}
	assertEligible(t, f, "")
	changed := strings.NewReplacer("mode: enforce", "mode: shadow", "2m3s", "9m", "scripts/**", "tools/**", "patch_coverage: true", "patch_coverage: false").Replace(block)
	other := parseForge(t, base+changed).ForgeChecks
	if other.EffectiveMode() != "shadow" || other.EffectiveWait() != 9*time.Minute || other.HasAttestedPatchCoverage() ||
		!slices.Equal(other.EffectiveDisqualifyingPaths(), []string{".fishhawk/workflows.yaml", ".github/workflows/**", ".github/actions/**", "tools/**", "ci/*.sh"}) {
		t.Fatalf("changed declaration ignored: %+v", other)
	}
	reuse := strings.Replace(base, "        executor: {agent: claude-code}\n", "", 1) + "  second: {extends: release_tools}\ndefaults: {executor: {agent: claude-code}}\n"
	before, after := parseForge(t, reuse), parseForge(t, reuse+block)
	if !reflect.DeepEqual(after.ForgeChecks, want) || len(after.Workflows["second"].Stages) != 1 || !reflect.DeepEqual(before.Workflows, after.Workflows) {
		t.Fatal("reuse lost root policy or changed inherited stages")
	}
}

func TestForgeChecks_EffectiveMode(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	for _, tc := range []struct{ body, want string }{
		{"", "shadow"}, {"forge_checks: {}", "shadow"}, {"forge_checks: {wait: 2m}", "shadow"},
		{"forge_checks: {mode: shadow}", "shadow"}, {"forge_checks: {mode: enforce}", "enforce"},
	} {
		if got := parseForge(t, base+tc.body).ForgeChecks.EffectiveMode(); got != tc.want {
			t.Errorf("%q mode = %q, want %q", tc.body, got, tc.want)
		}
	}
	if got := (&spec.ForgeChecks{Mode: "unknown"}).EffectiveMode(); got != "shadow" {
		t.Errorf("unknown mode = %q", got)
	}
}

func TestForgeChecks_EffectiveWait(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	for _, tc := range []struct {
		body string
		want time.Duration
	}{
		{"", 15 * time.Minute}, {"forge_checks: {}", 15 * time.Minute}, {"forge_checks: {mode: enforce}", 15 * time.Minute},
		{"forge_checks: {wait: 3m2s}", 182 * time.Second},
	} {
		if got := parseForge(t, base+tc.body).ForgeChecks.EffectiveWait(); got != tc.want {
			t.Errorf("%q wait = %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestForgeChecks_BuiltinDisqualifyingPathsSurvive(t *testing.T) {
	minimum := []string{".fishhawk/workflows.yaml", ".github/workflows/**", ".github/actions/**"}
	if githubclient.WorkflowSpecPath != minimum[0] {
		t.Fatalf("spec path changed to %s", githubclient.WorkflowSpecPath)
	}
	got := spec.BuiltinForgeChecksDisqualifyingPaths()
	if !slices.Equal(got, minimum) {
		t.Fatalf("built-ins = %q", got)
	}
	for i, paths := range [][]string{{".fishhawk/workflows.yaml"}, {".github/workflows/a.yml", ".github/workflows/sub/b.yml"}, {".github/actions/test/action.yml", ".github/actions/a"}} {
		for _, name := range paths {
			if ok, err := doublestar.Match(got[i], name); err != nil || !ok {
				t.Errorf("%q misses %q: %v", got[i], name, err)
			}
		}
	}
	got[0] = "changed"
	if fresh := spec.BuiltinForgeChecksDisqualifyingPaths(); !slices.Equal(fresh, minimum) {
		t.Fatalf("shared built-ins: %q", fresh)
	}
	base := loadForgeCorpus(t).base("2")
	for _, tc := range []struct {
		body  string
		extra []string
	}{
		{"", nil}, {"forge_checks: {}", nil}, {"forge_checks: {mode: shadow}", nil},
		{`forge_checks: {disqualifying_paths: ["scripts/**"]}`, []string{"scripts/**"}},
		{`forge_checks: {disqualifying_paths: ["scripts/**", ".github/actions/**", "ci/**", "scripts/**", ".github/actions/**"]}`, []string{"scripts/**", "ci/**"}},
	} {
		f := parseForge(t, base+tc.body).ForgeChecks
		var src []string
		if f != nil {
			src = f.DisqualifyingPaths
		}
		before := slices.Clone(src)
		want := slices.Concat(minimum, tc.extra)
		out := f.EffectiveDisqualifyingPaths()
		if !slices.Equal(out, want) {
			t.Fatalf("%s union = %q, want %q", tc.body, out, want)
		}
		out[0], out[len(out)-1] = "changed", "changed"
		fresh := f.EffectiveDisqualifyingPaths()
		if !slices.Equal(fresh, want) || !slices.Equal(src, before) {
			t.Fatalf("shared result or input: %q, %q", fresh, src)
		}
		if len(src) > 0 {
			src[0] = "changed"
			if !slices.Equal(fresh, want) {
				t.Fatalf("input aliases union: %q", fresh)
			}
		}
	}
}

const (
	forgeJob      = `{name: Unit, app: ci-app, workflow: .github/workflows/test.yml}`
	forgeRequired = `tested_tree: head_checkout, attestations: {coverage: true, check_credentials: true, tested_tree: true}`
	forgeReady    = `checks: [` + forgeJob + `], ` + forgeRequired
)

func forgeBlock(t *testing.T, base, fields string) *spec.ForgeChecks {
	t.Helper()
	return parseForge(t, base+"forge_checks: {"+fields+"}").ForgeChecks
}

func TestForgeChecks_RemovalAttemptRefused(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	minimum := []string{".fishhawk/workflows.yaml", ".github/workflows/**", ".github/actions/**"}
	for _, p := range minimum {
		t.Run(p, func(t *testing.T) {
			f := forgeBlock(t, base, forgeReady+`, disqualifying_paths: ["!`+p+`"]`)
			if got := f.EffectiveDisqualifyingPaths(); !slices.Equal(got, slices.Concat(minimum, []string{"!" + p})) {
				t.Fatalf("union = %q", got)
			}
			assertEligible(t, f, "declaration_invalid:disqualifying_paths")
		})
	}
}

func TestForgeChecks_DeclarationInvalid(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	bad := func(name, fields, member string) {
		t.Run(name, func(t *testing.T) {
			assertEligible(t, forgeBlock(t, base, fields), "declaration_invalid:"+member)
		})
	}
	for _, tc := range []struct{ label, value string }{
		{"blank", ""}, {"spaces", "  "}, {"padded", " New "}, {"control", "Ne\tw"},
	} {
		q := strconv.Quote(tc.value)
		bad("check_"+tc.label, "checks: ["+strings.Replace(forgeJob, "Unit", q, 1)+"], "+forgeRequired, "checks")
		bad("outside_"+tc.label, forgeReady+", outside_verify: ["+q+"]", "outside_verify")
		bad("filtered_"+tc.label, forgeReady+", path_filtered_jobs: [{name: "+q+", paths: [docs]}]", "path_filtered_jobs")
	}
	for _, tc := range []struct{ name, from, to string }{
		{"missing_name", "name: Unit, ", ""},
		{"missing_app", "app: ci-app, ", ""},
		{"slash", "ci-app", "bad/app"}, {"space", "ci-app", "bad app"}, {"hyphens", "ci-app", "ci--app"},
		{"empty_workflow", ".github/workflows/test.yml", `""`},
		{"bare", ".github/workflows/", ""},
		{"directory", ".github/workflows/", ".github/actions/"},
		{"subdir", "test.yml", "sub/test.yml"},
		{"extension", "test.yml", "test.txt"},
		{"canonical", "test.yml", `te\st.yml`},
	} {
		bad(tc.name, "checks: ["+strings.Replace(forgeJob, tc.from, tc.to, 1)+"], "+forgeRequired, "checks")
	}
	const filtered = "{name: Web, paths: [web]}"
	bad("filtered_missing_name", forgeReady+", path_filtered_jobs: [{paths: [docs]}]", "path_filtered_jobs")
	bad("duplicate_checks", "checks: ["+forgeJob+", {name: Unit, app: other, workflow: .github/workflows/other.yaml}], "+forgeRequired, "checks")
	bad("duplicate_outside", forgeReady+", outside_verify: [Docs, Docs]", "outside_verify")
	bad("duplicate_filtered", forgeReady+", path_filtered_jobs: ["+filtered+", "+filtered+"]", "path_filtered_jobs")
	bad("check_outside", forgeReady+", outside_verify: [Unit]", "outside_verify")
	bad("check_filtered", forgeReady+", path_filtered_jobs: [{name: Unit, paths: [web]}]", "path_filtered_jobs")
	bad("outside_filtered", forgeReady+", outside_verify: [Web], path_filtered_jobs: ["+filtered+"]", "path_filtered_jobs")
	assertEligible(t, forgeBlock(t, base, "checks: ["+forgeJob+", "+strings.Replace(forgeJob, "Unit", "unit", 1)+"], "+forgeRequired), "")
}

func TestForgeChecks_FilteredPaths(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	for _, tc := range []struct{ name, paths string }{
		{"missing", ""}, {"empty", ", paths: []"}, {"second", `, paths: ["web/**","bad/["]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := forgeBlock(t, base, forgeReady+", path_filtered_jobs: [{name: Web"+tc.paths+"}]")
			assertEligible(t, f, "declaration_invalid:path_filtered_jobs")
		})
	}
	f := forgeBlock(t, base, forgeReady+`, path_filtered_jobs: [{name: Web, paths: ["web/**", "lib/*.js"]}]`)
	assertEligible(t, f, "")
	if !slices.Equal(f.PathFilteredJobs[0].Paths, []string{"web/**", "lib/*.js"}) || len(f.EffectiveDisqualifyingPaths()) != 3 {
		t.Fatal("filtered paths lost or folded into D4")
	}
}

func TestForgeChecks_PathSyntax(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	for _, tc := range []struct{ label, p string }{
		{"empty", ""}, {"absolute", "/absolute"}, {"dot", "./dot"}, {"parent", "a/../b"}, {"gap", "a//b"},
		{"backslash", `a\b`}, {"control", "a\tb"}, {"exclusion", "!docs/**"}, {"pattern", "scripts/["},
		{"leading", " docs/**"}, {"trailing", "docs/** "},
	} {
		t.Run(tc.label, func(t *testing.T) {
			paths := `["ok/**", ` + strconv.Quote(tc.p) + "]"
			assertEligible(t, forgeBlock(t, base, forgeReady+", disqualifying_paths: "+paths), "declaration_invalid:disqualifying_paths")
			assertEligible(t, forgeBlock(t, base, forgeReady+", path_filtered_jobs: [{name: Web, paths: "+paths+"}]"), "declaration_invalid:path_filtered_jobs")
		})
	}
}

func TestForgeChecks_PatchCoverage(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	var absent *spec.ForgeChecks
	if absent.HasAttestedPatchCoverage() {
		t.Fatal("absent declaration attests patch coverage")
	}
	for _, ref := range []string{"", ", patch_coverage_check: Unit"} {
		for _, bit := range []string{"", ", patch_coverage: false", ", patch_coverage: true"} {
			fields := strings.Replace(forgeReady, "tested_tree: true", "tested_tree: true"+bit, 1) + ref
			f := forgeBlock(t, base, fields)
			assertEligible(t, f, "")
			if got := f.HasAttestedPatchCoverage(); got != (ref != "" && bit == ", patch_coverage: true") {
				t.Errorf("ref %q bit %q: capability = %t", ref, bit, got)
			}
		}
	}
	for _, name := range []string{"", "unit", "unknown", "Docs", "Web"} {
		t.Run("invalid_"+name, func(t *testing.T) {
			f := forgeBlock(t, base, forgeReady+", outside_verify: [Docs], path_filtered_jobs: [{name: Web, paths: [web]}], patch_coverage_check: "+strconv.Quote(name))
			assertEligible(t, f, "declaration_invalid:patch_coverage_check")
			if f.HasAttestedPatchCoverage() {
				t.Error("invalid patch reference attested")
			}
		})
	}
	fields := strings.Replace(forgeReady, "coverage: true", "coverage: false, patch_coverage: true", 1) + ", patch_coverage_check: Unit"
	if forgeBlock(t, base, fields).HasAttestedPatchCoverage() {
		t.Error("ineligible declaration attested")
	}
}

func TestForgeChecks_EligibleOrder(t *testing.T) {
	base := loadForgeCorpus(t).base("2")
	assertEligible(t, nil, "forge_checks_undeclared")
	const checks = "checks: [" + forgeJob + "]"
	const tree = checks + ", tested_tree: head_checkout"
	noTree := strings.TrimPrefix(forgeRequired, "tested_tree: head_checkout, ")
	for _, tc := range []struct{ name, fields, reason string }{
		{"empty", "", "checks_empty"},
		{"missing_checks", forgeRequired, "checks_empty"},
		{"empty_checks", "checks: [], " + forgeRequired, "checks_empty"},
		{"tree", checks + ", " + noTree, "tested_tree_undeclared"},
		{"nil_attestations", tree, "attestation_missing:coverage"},
		{"empty_attestations", tree + ", attestations: {}", "attestation_missing:coverage"},
		{"shadow", forgeReady + ", mode: shadow", ""},
		{"enforce", forgeReady + ", mode: enforce", ""},
	} {
		t.Run(tc.name, func(t *testing.T) { assertEligible(t, forgeBlock(t, base, tc.fields), tc.reason) })
	}
	for _, key := range []string{"coverage", "check_credentials", "tested_tree"} {
		for _, value := range []string{"absent", "false"} {
			t.Run(key+"_"+value, func(t *testing.T) {
				fields := strings.Replace(forgeReady, key+": true", key+": false", 1)
				if value == "absent" {
					fields = strings.NewReplacer(key+": false, ", "", ", "+key+": false", "").Replace(fields)
				}
				assertEligible(t, forgeBlock(t, base, fields), "attestation_missing:"+key)
			})
		}
	}
	// Repair one defect at a time. Each step exposes the next priority.
	f := forgeBlock(t, base, `checks: [{}], outside_verify: [""], path_filtered_jobs: [{}], patch_coverage_check: missing, disqualifying_paths: ["!ci"]`)
	assertEligible(t, f, "declaration_invalid:checks")
	f.Checks = nil
	assertEligible(t, f, "declaration_invalid:outside_verify")
	f.OutsideVerify = nil
	assertEligible(t, f, "declaration_invalid:path_filtered_jobs")
	f.PathFilteredJobs = nil
	assertEligible(t, f, "declaration_invalid:patch_coverage_check")
	f.PatchCoverageCheck = nil
	assertEligible(t, f, "declaration_invalid:disqualifying_paths")
	f.DisqualifyingPaths = nil
	assertEligible(t, f, "checks_empty")
	f.Checks = forgeBlock(t, base, checks).Checks
	assertEligible(t, f, "tested_tree_undeclared")
	f.TestedTree = "head_checkout"
	f.Attestations = &spec.ForgeChecksAttestations{}
	assertEligible(t, f, "attestation_missing:coverage")
	f.Attestations.Coverage = true
	assertEligible(t, f, "attestation_missing:check_credentials")
	f.Attestations.CheckCredentials = true
	assertEligible(t, f, "attestation_missing:tested_tree")
	f.Attestations.TestedTree = true
	assertEligible(t, f, "")
}

// Keep both root inventories in the human reference in sync with the schema.
func TestForgeChecks_RootInventory(t *testing.T) {
	schema, err := os.ReadFile(filepath.Join(pkgSrcDir, v2SchemaPath))
	if err != nil {
		t.Fatal(err)
	}
	var root struct{ Properties map[string]json.RawMessage }
	if err := json.Unmarshal(schema, &root); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(filepath.Join(pkgSrcDir, v2DocPath))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "## Top-level shape")
	section, _, _ = strings.Cut(section, "\n## ")
	sketch, list, _ := strings.Cut(section, "```\n\n")
	if len(root.Properties) != 10 || !strings.Contains(list, "ten keys") {
		t.Errorf("schema has %d properties, update the root count and both inventories in docs/spec/workflow-v2.md", len(root.Properties))
	}
	for key := range root.Properties {
		if !strings.Contains(sketch, "\n"+key+":") || !strings.Contains(list, "`"+key+"`") {
			t.Errorf("add %s to both the top-level sketch and list in docs/spec/workflow-v2.md", key)
		}
	}
}
