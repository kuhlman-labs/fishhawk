package spec_test

import (
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/cli/internal/spec"
)

// The cli half of the workflow-v2 `merge_queue` proof (ADR-150 D1; E115.1 /
// #5644): `fishhawk validate` must accept and refuse exactly what the
// backend's ParseBytes does (backend/internal/spec/merge_queue_test.go).

const mqCLIBaseDoc = `version: "2"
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

func TestValidateBytes_MergeQueueAccepted(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"absent (positive control)", mqCLIBaseDoc},
		{"empty block", mqCLIBaseDoc + "merge_queue: {}\n"},
		{"depth 1", mqCLIBaseDoc + "merge_queue: {depth: 1}\n"},
		{"depth 3", mqCLIBaseDoc + "merge_queue:\n  depth: 3\n"},
		{"depth 8", mqCLIBaseDoc + "merge_queue: {depth: 8}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := spec.ValidateBytes([]byte(tc.doc)); err != nil {
				t.Fatalf("ValidateBytes: %v", err)
			}
		})
	}
}

func TestValidateBytes_MergeQueueRejected(t *testing.T) {
	if err := spec.ValidateBytes([]byte(mqCLIBaseDoc)); err != nil {
		t.Fatalf("base document must validate (positive control): %v", err)
	}
	v1Base := strings.Replace(mqCLIBaseDoc, `version: "2"`, `version: "1.1"`, 1)
	v0Base := strings.Replace(mqCLIBaseDoc, `version: "2"`, `version: "0.5"`, 1)
	for _, tc := range []struct {
		name  string
		doc   string
		names []string
	}{
		{"depth zero", mqCLIBaseDoc + "merge_queue: {depth: 0}\n", []string{"merge_queue", "depth"}},
		{"depth negative", mqCLIBaseDoc + "merge_queue: {depth: -1}\n", []string{"merge_queue", "depth"}},
		{"depth above maximum", mqCLIBaseDoc + "merge_queue: {depth: 9}\n", []string{"merge_queue", "depth"}},
		{"depth string", mqCLIBaseDoc + "merge_queue: {depth: \"3\"}\n", []string{"merge_queue", "depth"}},
		{"depth fraction", mqCLIBaseDoc + "merge_queue: {depth: 2.5}\n", []string{"merge_queue", "depth"}},
		{"depth boolean", mqCLIBaseDoc + "merge_queue: {depth: true}\n", []string{"merge_queue", "depth"}},
		{"null block", mqCLIBaseDoc + "merge_queue: null\n", []string{"merge_queue"}},
		{"list block", mqCLIBaseDoc + "merge_queue: [3]\n", []string{"merge_queue"}},
		{"unknown key", mqCLIBaseDoc + "merge_queue: {depth: 2, batch: 1}\n", []string{"merge_queue", "batch"}},
		{"v1 document declaring it", v1Base + "merge_queue: {depth: 2}\n", []string{"merge_queue"}},
		{"v0 document declaring it", v0Base + "merge_queue: {depth: 2}\n", []string{"merge_queue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := spec.ValidateBytes([]byte(tc.doc))
			if err == nil {
				t.Fatal("ValidateBytes accepted the document, want a rejection naming merge_queue")
			}
			for _, name := range tc.names {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not name %s", err, name)
				}
			}
		})
	}
}
