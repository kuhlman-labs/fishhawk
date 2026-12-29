package spec_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/cli/internal/docgen"
	"github.com/kuhlman-labs/fishhawk/cli/internal/spec"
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
		if err := spec.ValidateBytes([]byte(c.base(version))); err != nil {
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

func TestValidateBytes_ForgeChecksAdmission(t *testing.T) {
	c := loadForgeCorpus(t)
	c.run(t, c.Admission)
}

func TestValidateBytes_ForgeChecksWaitBounds(t *testing.T) {
	c := loadForgeCorpus(t)
	c.run(t, c.Wait)
}

func (c forgeCorpus) run(t *testing.T, cases []forgeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			doc := []byte(c.base(tc.Version) + tc.YAML + "\n")
			err := spec.ValidateBytes(doc)
			if tc.Expect == "valid" {
				if err != nil {
					t.Fatalf("ValidateBytes: %v", err)
				}
				return
			}
			var ve *spec.ValidationError
			want := spec.ValidationErrorEntry{Path: tc.Path, Message: tc.Message}
			if !errors.As(err, &ve) || len(ve.Errors) != 1 || ve.Errors[0] != want {
				t.Fatalf("got %v, want %s failure %+v", err, tc.Expect, want)
			}
		})
	}
}

func TestSiteReference_DocumentsEveryForgeChecksMember(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(pkgSrcDir, "schemas/workflow-v2.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := docgen.RenderSchemaDoc("workflow-v2", data)
	if err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../site/src/content/docs/reference/workflow-spec.md"))
	if err != nil {
		t.Fatal(err)
	}
	// Scope each row to its table. In particular, neither name nor
	// tested_tree in one definition can stand in for another's row.
	for _, table := range []struct {
		def            string
		members, facts []string
	}{
		{"", []string{"forge_checks"}, []string{"| `forge_checks` | `forge_checks` |", "Declaration only", "No server path", "enforce mode", "#6029", "#6030", "#6031", "cached admission spec", "Captain adoption"}},
		{"forge_checks", []string{"mode", "checks", "outside_verify", "tested_tree", "disqualifying_paths", "wait", "attestations", "patch_coverage_check", "path_filtered_jobs"}, []string{"default: `shadow`", "default: `15m`", "1m through 24h inclusive", "#6171", "prior local evidence", "filtered or outside", "fail or hold"}},
		{"forge_check", []string{"name", "app", "workflow"}, []string{"GitHub App", "check-run name"}},
		{"forge_path_filtered_job", []string{"name", "paths"}, []string{"every root-relative path", "require local verification"}},
		{"forge_checks_attestations", []string{"coverage", "check_credentials", "tested_tree", "patch_coverage"}, []string{"neither D4 nor a listed filtered path", "changed-line coverage", "threshold", "exclusions", "minimum-statement floor"}},
	} {
		heading, prefix := "#### workflow-v2 — top-level fields", ""
		if table.def != "" {
			heading = "##### `" + table.def + "`"
			prefix = "/$defs/" + table.def
			if !slices.Contains(r.Rendered, prefix) {
				t.Errorf("missing %s", prefix)
			}
		}
		for _, member := range table.members {
			ptr := prefix + "/properties/" + member
			if !slices.Contains(r.Rendered, ptr) {
				t.Errorf("missing %s", ptr)
			}
		}
		for source, md := range map[string]string{"render": r.Markdown, "site": string(page)} {
			_, v2, _ := strings.Cut(md, "#### workflow-v2 — top-level fields")
			v2, _, _ = strings.Cut(v2, "\n### ")
			if table.def != "" {
				_, v2, _ = strings.Cut(v2, heading+"\n")
			}
			body, _, _ := strings.Cut(v2, "\n####")
			for _, member := range table.members {
				_, rest, ok := strings.Cut(body, "\n| `"+member+"` |")
				row, _, _ := strings.Cut(rest, "\n")
				if !ok || strings.HasSuffix(row, "|  |") {
					t.Errorf("%s %s lacks a described row for %s", source, heading, member)
				}
			}
			for _, fact := range table.facts {
				if !strings.Contains(body, fact) {
					t.Errorf("%s %s missing %q", source, heading, fact)
				}
			}
		}
	}
}
