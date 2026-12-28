package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// TestDescribeGitOrigin runs the table shared with redaction.GitOrigin.
func TestDescribeGitOrigin(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/wire/git_origins.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct{ Remote, Want string }
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 30 {
		t.Fatalf("fixture has %d cases, want at least 30", len(fixture.Cases))
	}
	for _, c := range fixture.Cases {
		want := c.Want
		if want == "" {
			want = unrecognizedOrigin
		}
		got := describeGitOrigin(c.Remote)
		if got != want {
			t.Errorf("describeGitOrigin(%q) = %q, want %q", c.Remote, got, want)
		}
		if strings.Contains(got, "S3CRET") {
			t.Errorf("describeGitOrigin(%q) shows the secret: %q", c.Remote, got)
		}
	}
}
