package adrclause

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const schemaName = "adr-clauses-v1.schema.json"

func TestDeclarationSchema(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(readRepoFile(t, "docs/spec/"+schemaName), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Error("expected Draft 2020-12")
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(schemaName, doc); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile(schemaName)
	if err != nil {
		t.Fatal(err)
	}
	for name, keys := range map[string]string{
		"root":          "adr_id clauses deviations exclusions relationships schema_version scope",
		"clauses":       "heading_path id kind paths qualifies quote",
		"relationships": "from id kind to",
		"deviations":    "affected closure_check id owner_issue",
	} {
		t.Run(name+" keys", func(t *testing.T) {
			obj := schema
			if name != "root" {
				list := schema.Properties[name]
				if list == nil || list.Items2020 == nil {
					t.Fatalf("missing %s items", name)
				}
				obj = list.Items2020
			}
			want := strings.Fields(keys)
			required := slices.Clone(obj.Required)
			slices.Sort(required)
			if obj.AdditionalProperties != false || !slices.Equal(required, want) || !slices.Equal(slices.Sorted(maps.Keys(obj.Properties)), want) {
				t.Errorf("expected closed %s with exactly %v, reconcile docs/spec/adr-clauses-v1.md, docs/configuration-ownership.md, %s and declaration.go", name, want, schemaName)
			}
		})
	}
	check := func(name, raw string, valid bool) {
		t.Run(name, func(t *testing.T) {
			var value any
			if err := json.Unmarshal([]byte(raw), &value); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(value); (err == nil) != valid {
				t.Errorf("schema valid = %t, want %t: %v", err == nil, valid, err)
			}
		})
	}
	for name, raw := range validDeclarations {
		check(name, raw, true)
	}
	for file, raw := range readExample(t) {
		if strings.Contains(file, "/clauses/") {
			check(file, string(raw), true)
		}
	}
	for name, tc := range shapeRefusals(t) {
		check(name, tc.raw, false)
	}
}

func TestSchemaRouting(t *testing.T) {
	root := t.TempDir()
	write := func(path string, raw []byte) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("scripts/sync-schemas", readRepoFile(t, "scripts/sync-schemas"))
	write("docs/spec/"+schemaName, readRepoFile(t, "docs/spec/"+schemaName))
	const control = "unrecognized-control.schema.json"
	write("docs/spec/"+control, []byte("{}"))
	const future = "adr-clauses-v2.schema.json"
	write("docs/spec/"+future, []byte("{}"))
	const prefix = "adr-clauses-v10.schema.json"
	write("docs/spec/"+prefix, []byte("{}"))
	write("cp", []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$COPIES\"\n"))
	copies := filepath.Join(root, "copies")
	cmd := exec.Command(filepath.Join(root, "scripts/sync-schemas"))
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + root + ":/usr/bin:/bin", "COPIES=" + copies}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sync: %v: %s", err, out)
	}
	log, err := os.ReadFile(copies)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "operator-role-default.yaml") || strings.Contains(string(log), schemaName) {
		t.Errorf("expected default copies and no clause mirror, reconcile scripts/sync-schemas, docs/spec/README.md and docs/spec/adr-clauses-v1.md: %s", log)
	}
	for _, name := range []string{control, future, prefix} {
		if !strings.Contains(string(out), "unrecognized schema file '"+name+"'") || strings.Contains(string(out), schemaName) {
			t.Errorf("expected a warning for %s and none for %s, got %s", name, schemaName, out)
		}
	}
}
