package wirecontract

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The modules share no code, so the names that carry a stage's attempt number
// (run.Stage.Execution) are written out in each of them.
func TestStageExecution_NamesAgreeAcrossModules(t *testing.T) {
	const (
		header, env = `"X-Fishhawk-Stage-Execution"`, "FISHHAWK_STAGE_EXECUTION"
		superseded  = `"stage_attempt_superseded"`
		required    = `"stage_attempt_required"`
		execution   = "StageExecution int `json:\"stage_execution\"`"
		expected    = "`json:\"expected_execution,omitempty\"`"
	)
	root, err := RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	for file, names := range map[string][]string{
		"backend/internal/server/plan_execution.go":      {header, superseded, required, `= "manual"`, `= "unknown"`, env + "=manual"},
		"backend/internal/server/prompt.go":              {execution},
		"backend/internal/server/host_dispatch.go":       {execution},
		"backend/internal/server/reads.go":               {execution},
		"backend/internal/server/reap_failure.go":        {"ExpectedExecution json.RawMessage " + expected},
		"backend/internal/mcpserver/client.go":           {execution, "StageExecution int `json:\"stage_execution,omitempty\"`", "ExpectedExecution int " + expected, superseded, required},
		"backend/internal/mcpserver/concurrency_slot.go": {`"` + env + `"`},
		"runner/internal/upload/upload.go":               {header, execution, superseded, required, `= "manual"`, `= "unknown"`},
		"runner/cmd/fishhawk-runner/main.go":             {`"` + env + `"`},
		"cli/cmd/fishhawk/runner.go":                     {`"` + env + `=manual"`},
	} {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Error(err)
			continue
		}
		text := strings.Join(strings.Fields(string(src)), " ") // gofmt aligns struct tags
		for _, name := range names {
			if !strings.Contains(text, name) {
				t.Errorf("%s does not contain %s", file, name)
			}
		}
	}
}
