package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
)

func TestArms(t *testing.T) {
	input := `{
	  "Repo":"demo/repo", "IssueNumber":42, "IssueBody":"NEVER SHOW ME",
	  "ApprovedPlan":{"summary":"unique approved deliverable",
	    "scope":{"files":[{"path":"only.go","operation":"modify"}]},
	    "verification":{"acceptance_criteria":[{"id":"stable-result","statement":"same result"}]}},
	  "InjectedDocuments":[{"Heading":"Release decisions","Path":"decisions.md","Body":"pinned decision text"}],
	  "ApprovalConditions":"retain the old reader", "ImplementRunID":"run",
	  "ImplementStageID":"stage","VerifyGateConfigured":true
	}`
	var trigger prompt.Trigger
	if err := json.Unmarshal([]byte(input), &trigger); err != nil {
		t.Fatal(err)
	}
	current, err := prompt.Build("implement", trigger)
	if err != nil {
		t.Fatal(err)
	}
	for _, arm := range []string{"current", "short"} {
		var buf bytes.Buffer
		if err := render([]string{arm}, strings.NewReader(input), &buf); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Arm, SHA256, Prompt string
			Criteria            []plan.AcceptanceCriterion `json:"acceptance_criteria"`
		}
		if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Arm != arm || got.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(got.Prompt))) {
			t.Fatal("bad provenance")
		}
		if len(got.Criteria) != 1 || got.Criteria[0].ID != "stable-result" {
			t.Fatal("missing approved acceptance criterion")
		}
		if arm == "current" && got.Prompt != current {
			t.Fatal("baseline differs from production")
		}
		if arm == "short" && len(got.Prompt) >= len(current) {
			t.Fatal("expected a shorter brief")
		}
		for _, s := range []string{"only.go", "retain the old reader", "pinned decision text", "unique approved deliverable", "Closes #42", "Concurrent verify", "## Test plan", "Mid-stage scope amendments", "counterfactual"} {
			if !strings.Contains(got.Prompt, s) {
				t.Errorf("%s missing %q", arm, s)
			}
		}
		if strings.Contains(got.Prompt, "NEVER SHOW ME") {
			t.Fatal("issue body leaked")
		}
	}
}

func TestRejectInvalidTrial(t *testing.T) {
	for _, tc := range []struct {
		arm   []string
		input string
	}{
		{nil, "{}"}, {[]string{"short"}, "{}"}, {[]string{"short"}, "{"},
		{[]string{"short"}, "{} {}"}, {[]string{"unknown"}, `{"ApprovedPlan":{}}`},
	} {
		if err := render(tc.arm, strings.NewReader(tc.input), new(bytes.Buffer)); err == nil {
			t.Fatal("accepted invalid trial")
		}
	}
}

// Exercise the documented stdin/stdout interface independently of render.
func TestCommandWritesOneEnvelope(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "trigger.json")
	if err := os.WriteFile(input, []byte(`{"ApprovedPlan":{"summary":"demo"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(input)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	output := filepath.Join(dir, "result.json")
	out, err := os.Create(output)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	args, stdin, stdout := os.Args, os.Stdin, os.Stdout
	defer func() { os.Args, os.Stdin, os.Stdout = args, stdin, stdout }()
	os.Args, os.Stdin, os.Stdout = []string{"fishhawk-trial-brief", "short"}, in, out
	main()
	data, err := os.ReadFile(output)
	if err != nil || !json.Valid(data) {
		t.Fatalf("invalid command output: %v", err)
	}
}
