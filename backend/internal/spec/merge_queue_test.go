package spec_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// The workflow-v2 top-level `merge_queue` block (ADR-150 D1; E115.1 / #5644):
// the declared speculative merge-train depth, 1..8, absent = 1. The cli twin
// is cli/internal/spec/merge_queue_test.go.

// mqBaseDoc is a minimal valid v2 document; every case appends only a
// top-level merge_queue declaration to it, so the positive control proves any
// rejection is the declaration's.
const mqBaseDoc = `version: "2"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

// mqV1BaseDoc and mqV0BaseDoc are mqBaseDoc at a frozen major whose closed
// root declares no merge_queue.
var (
	mqV1BaseDoc = strings.Replace(mqBaseDoc, `version: "2"`, `version: "1.1"`, 1)
	mqV0BaseDoc = strings.Replace(mqBaseDoc, `version: "2"`, `version: "0.5"`, 1)
)

func TestMergeQueue_ParseExposesDeclaredDepth(t *testing.T) {
	for _, tc := range []struct {
		name      string
		doc       string
		wantBlock bool
		want      int
	}{
		{"absent block", mqBaseDoc, false, 1},
		{"empty block", mqBaseDoc + "merge_queue: {}\n", true, 1},
		{"depth 1", mqBaseDoc + "merge_queue: {depth: 1}\n", true, 1},
		{"depth 3", mqBaseDoc + "merge_queue:\n  depth: 3\n", true, 3},
		{"depth 8", mqBaseDoc + "merge_queue: {depth: 8}\n", true, 8},
		{"v1.1 document", mqV1BaseDoc, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := spec.ParseBytes([]byte(tc.doc))
			if err != nil {
				t.Fatalf("ParseBytes: %v", err)
			}
			if got := s.MergeQueue != nil; got != tc.wantBlock {
				t.Errorf("MergeQueue present = %t, want %t", got, tc.wantBlock)
			}
			if got := s.DeclaredMergeQueueDepth(); got != tc.want {
				t.Errorf("DeclaredMergeQueueDepth() = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestMergeQueue_ParseRefuses asserts the error TYPE as well as its text: the
// typed decode's DisallowUnknownFields would otherwise mask the schema's closed
// block or integer type behind a plain decode error.
func TestMergeQueue_ParseRefuses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		doc   string
		names []string
	}{
		{"depth zero", mqBaseDoc + "merge_queue: {depth: 0}\n", []string{"merge_queue", "depth"}},
		{"depth negative", mqBaseDoc + "merge_queue: {depth: -1}\n", []string{"merge_queue", "depth"}},
		{"depth above maximum", mqBaseDoc + "merge_queue: {depth: 9}\n", []string{"merge_queue", "depth"}},
		{"depth string", mqBaseDoc + "merge_queue: {depth: \"3\"}\n", []string{"merge_queue", "depth"}},
		{"depth fraction", mqBaseDoc + "merge_queue: {depth: 2.5}\n", []string{"merge_queue", "depth"}},
		{"depth boolean", mqBaseDoc + "merge_queue: {depth: true}\n", []string{"merge_queue", "depth"}},
		{"null block", mqBaseDoc + "merge_queue: null\n", []string{"merge_queue"}},
		{"list block", mqBaseDoc + "merge_queue: [3]\n", []string{"merge_queue"}},
		{"unknown key", mqBaseDoc + "merge_queue: {depth: 2, batch: 1}\n", []string{"merge_queue", "batch"}},
		{"v1 document declaring it", mqV1BaseDoc + "merge_queue: {depth: 2}\n", []string{"merge_queue"}},
		{"v0 document declaring it", mqV0BaseDoc + "merge_queue: {depth: 2}\n", []string{"merge_queue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := spec.ParseBytes([]byte(tc.doc))
			var se *spec.SchemaError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v, want *SchemaError refusing merge_queue", err)
			}
			for _, name := range tc.names {
				if !strings.Contains(se.Error(), name) {
					t.Errorf("error %q does not name %s", se.Error(), name)
				}
			}
		})
	}
}

func TestMergeQueue_DeclaredDepthNilSafe(t *testing.T) {
	var nilSpec *spec.Spec
	if got := nilSpec.DeclaredMergeQueueDepth(); got != spec.DefaultMergeQueueDepth {
		t.Errorf("nil Spec: depth = %d, want %d", got, spec.DefaultMergeQueueDepth)
	}
	if got := (&spec.Spec{}).DeclaredMergeQueueDepth(); got != spec.DefaultMergeQueueDepth {
		t.Errorf("zero Spec: depth = %d, want %d", got, spec.DefaultMergeQueueDepth)
	}
}

// TestMergeQueue_CapturedSpecsResolveDepthOne: documents written before the
// key existed keep depth 1. The assertion is keyed on the raw root, so a later
// declaration in this repository's own spec does not redden it.
func TestMergeQueue_CapturedSpecsResolveDepthOne(t *testing.T) {
	fixtures, err := filepath.Glob("testdata/valid/*.yaml")
	if err != nil || len(fixtures) == 0 {
		t.Fatalf("glob testdata/valid: %d fixtures, err %v", len(fixtures), err)
	}
	docs := map[string][]byte{}
	for _, path := range append(fixtures, shippedSpecRelPath) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		docs[path] = raw
	}
	for _, p := range []spec.Preset{spec.PresetLow, spec.PresetMedium, spec.PresetHigh} {
		raw, err := spec.PresetBytes(p)
		if err != nil {
			t.Fatalf("PresetBytes(%q): %v", p, err)
		}
		docs["preset "+string(p)] = raw
	}

	checked := 0
	for name, raw := range docs {
		s, err := spec.ParseBytes(raw)
		if err != nil {
			t.Errorf("ParseBytes(%s): %v", name, err)
			continue
		}
		var root map[string]any
		if err := yaml.Unmarshal(raw, &root); err != nil {
			t.Fatalf("yaml.Unmarshal(%s): %v", name, err)
		}
		if _, declared := root["merge_queue"]; declared {
			continue
		}
		checked++
		if got := s.DeclaredMergeQueueDepth(); got != 1 {
			t.Errorf("%s: DeclaredMergeQueueDepth() = %d, want 1", name, got)
		}
	}
	// This repository's own spec may declare a depth, so it is not required.
	if want := len(fixtures) + 3; checked < want {
		t.Errorf("checked %d documents, want at least %d", checked, want)
	}
}
