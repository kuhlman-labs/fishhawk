package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// specImplementPathConstraints is a feature_change workflow whose
// implement stage carries forbidden_paths, allowed_paths,
// max_files_changed, AND a required_outcomes constraint. The precheck
// must evaluate only the path/max_files constraints and drop
// required_outcomes (binding condition 1).
var specImplementPathConstraints = []byte(`version: "0.3"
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
        constraints:
          - max_files_changed: 3
          - forbidden_paths:
              - ".github/workflows/**"
          - allowed_paths:
              - "backend/**"
          - required_outcomes:
              - tests_added_or_updated
              - ci_green
`)

// newScopePrecheckServer wires a Server with a run carrying the given
// workflow spec, plus a plan stage. It returns the server, the audit
// fake, and the run row so callers can drive runScopePrecheck and read
// back the appended plan_scope_precheck entry.
func newScopePrecheckServer(t *testing.T, workflowSpec []byte) (*Server, *auditFake, *run.Run) {
	t.Helper()
	rr := newOrchestratorRepo()
	au := newAuditFake()

	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = workflowSpec

	s := New(Config{
		Addr:      "127.0.0.1:0",
		AuditRepo: au,
		RunRepo:   rr,
	})
	return s, au, runRow
}

// scopePlanBody builds a schema-valid standard_v1 plan body carrying the
// given scope files via the centralized planfixture so it tracks any new
// required schema fields. runScopePrecheck's parse mirrors the production
// precondition (validation already passed in handleShipPlan).
func scopePlanBody(t *testing.T, files []plan.ScopeFile) []byte {
	t.Helper()
	fileMaps := make([]any, 0, len(files))
	for _, f := range files {
		fileMaps = append(fileMaps, map[string]any{
			"path":      f.Path,
			"operation": string(f.Operation),
		})
	}
	m := planfixture.Valid(func(p map[string]any) {
		p["scope"] = map[string]any{"files": fileMaps}
	})
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if err := plan.Validate(body); err != nil {
		t.Fatalf("fixture plan does not validate: %v", err)
	}
	return body
}

// lastScopePrecheckEntry decodes the single plan_scope_precheck payload
// the audit fake captured, failing the test when none was written.
func lastScopePrecheckEntry(t *testing.T, au *auditFake) ScopePrecheckPayload {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var payloads []ScopePrecheckPayload
	for _, ap := range au.appended {
		if ap.Category != categoryPlanScopePrecheck {
			continue
		}
		var p ScopePrecheckPayload
		if err := json.Unmarshal(ap.Payload, &p); err != nil {
			t.Fatalf("unmarshal scope precheck payload: %v", err)
		}
		payloads = append(payloads, p)
	}
	if len(payloads) != 1 {
		t.Fatalf("want exactly 1 plan_scope_precheck entry, got %d", len(payloads))
	}
	return payloads[0]
}

// countScopePrecheckEntries counts the plan_scope_precheck entries the
// audit fake captured.
func countScopePrecheckEntries(au *auditFake) int {
	au.mu.Lock()
	defer au.mu.Unlock()
	n := 0
	for _, ap := range au.appended {
		if ap.Category == categoryPlanScopePrecheck {
			n++
		}
	}
	return n
}

func TestScopePrecheck_ForbiddenMatchFlagged(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: ".github/workflows/ci.yml", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if got.WorkflowID != "feature_change" {
		t.Errorf("WorkflowID = %q, want feature_change", got.WorkflowID)
	}
	if got.ImplementStageID != "implement" {
		t.Errorf("ImplementStageID = %q, want implement", got.ImplementStageID)
	}
	if got.ScannedFiles != 1 {
		t.Errorf("ScannedFiles = %d, want 1", got.ScannedFiles)
	}
	if !hasViolation(got, "forbidden_paths") {
		t.Fatalf("want a forbidden_paths violation; got %+v", got.Violations)
	}
}

func TestScopePrecheck_AllowedViolationFlagged(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	// outside-of-allowlist file (allowed_paths is backend/**).
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "frontend/src/app.ts", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if !hasViolation(got, "allowed_paths") {
		t.Fatalf("want an allowed_paths violation; got %+v", got.Violations)
	}
}

func TestScopePrecheck_MaxFilesOverCapFlagged(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	// 4 files exceeds max_files_changed: 3. Keep them inside the allowlist
	// so the only violation is max_files_changed.
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/a.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
		{Path: "backend/c.go", Operation: plan.FileOpModify},
		{Path: "backend/d.go", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if !hasViolation(got, "max_files_changed") {
		t.Fatalf("want a max_files_changed violation; got %+v", got.Violations)
	}
}

// TestScopePrecheck_GeneratedPathsExemptFromScannedCount is the #2054
// approval-time assertion, symmetric across BOTH allowlist branches
// (sqlc db, vendored): generated/vendored scope.files are exempt from
// ScannedFiles (the max_files_changed count) at the plan gate, exactly
// as they are at the post-implement policy gate. Every path stays under
// the spec's allowed_paths (backend/**) so the exemption — which only
// affects max_files_changed, not allowed_paths — is the sole variable.
// Assertions read the genuine serialized plan_scope_precheck payload
// (lastScopePrecheckEntry decodes ap.Payload) so a serialization
// divergence would be caught server-side.
func TestScopePrecheck_GeneratedPathsExemptFromScannedCount(t *testing.T) {
	cases := []struct {
		name  string
		files []plan.ScopeFile
		want  int
	}{
		{
			// db-only scope: every file exempt -> ScannedFiles == 0.
			name: "db-only",
			files: []plan.ScopeFile{
				{Path: "backend/internal/audit/db/queries.sql.go", Operation: plan.FileOpModify},
				{Path: "backend/internal/audit/db/models.go", Operation: plan.FileOpModify},
			},
			want: 0,
		},
		{
			// vendor-only scope: every file exempt -> ScannedFiles == 0.
			name: "vendor-only",
			files: []plan.ScopeFile{
				{Path: "backend/vendor/github.com/foo/bar.go", Operation: plan.FileOpModify},
				{Path: "backend/vendor/github.com/foo/baz.go", Operation: plan.FileOpModify},
			},
			want: 0,
		},
		{
			// N=2 non-generated + M db + M vendor -> ScannedFiles == 2.
			name: "mixed non-generated + db + vendor",
			files: []plan.ScopeFile{
				{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
				{Path: "backend/internal/foo/bar.go", Operation: plan.FileOpModify},
				{Path: "backend/internal/foo/db/queries.sql.go", Operation: plan.FileOpModify},
				{Path: "backend/vendor/github.com/x/y.go", Operation: plan.FileOpModify},
			},
			want: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
			body := scopePlanBody(t, tc.files)

			s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

			got := lastScopePrecheckEntry(t, au)
			if got.ScannedFiles != tc.want {
				t.Errorf("ScannedFiles = %d, want %d", got.ScannedFiles, tc.want)
			}
			if len(got.Violations) != 0 {
				t.Fatalf("exempt/in-allowlist scope must produce no violation; got %+v", got.Violations)
			}
		})
	}
}

// TestScopePrecheck_MinChangedFilesReported is the #2415 done-means assertion:
// the plan_scope_precheck payload carries min_changed_files, and for a
// rename-shaped scope (declared delete+create pairs) it DIFFERS from
// scanned_files — 2 creates + 2 deletes give scanned_files 4 but a minimum
// physical count of 2 (each pair can collapse into one rename row). A no-op or
// comment-only touch of the payload struct that failed to populate the field
// would leave it 0 and fail this test.
func TestScopePrecheck_MinChangedFilesReported(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/new1.go", Operation: plan.FileOpCreate},
		{Path: "backend/new2.go", Operation: plan.FileOpCreate},
		{Path: "backend/old1.go", Operation: plan.FileOpDelete},
		{Path: "backend/old2.go", Operation: plan.FileOpDelete},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if got.ScannedFiles != 4 {
		t.Errorf("ScannedFiles = %d, want 4", got.ScannedFiles)
	}
	if got.MinChangedFiles != 2 {
		t.Errorf("MinChangedFiles = %d, want 2 (2 delete+create pairs collapse to 2 rename rows)", got.MinChangedFiles)
	}
	if got.MinChangedFiles == got.ScannedFiles {
		t.Errorf("min_changed_files (%d) must DIFFER from scanned_files (%d) for a rename-shaped scope", got.MinChangedFiles, got.ScannedFiles)
	}
}

// TestScopePrecheck_MinChangedFilesExemptsGenerated asserts min_changed_files
// applies the same generated/vendored exemption as scanned_files (#2415): a
// generated-path-heavy scope reports both counts exempted.
func TestScopePrecheck_MinChangedFilesExemptsGenerated(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/audit/db/queries.sql.go", Operation: plan.FileOpDelete},
		{Path: "backend/internal/audit/db/models.go", Operation: plan.FileOpCreate},
		{Path: "backend/real.go", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if got.ScannedFiles != 1 {
		t.Errorf("ScannedFiles = %d, want 1 (db paths exempt)", got.ScannedFiles)
	}
	// The db create+delete pair is exempt, leaving only the single real modify.
	if got.MinChangedFiles != 1 {
		t.Errorf("MinChangedFiles = %d, want 1 (generated create/delete exempt)", got.MinChangedFiles)
	}
}

func TestScopePrecheck_CleanScopeWritesEmptyViolations(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if len(got.Violations) != 0 {
		t.Fatalf("want zero violations on a clean scope; got %+v", got.Violations)
	}
	if got.ScannedFiles != 1 {
		t.Errorf("ScannedFiles = %d, want 1", got.ScannedFiles)
	}
}

// TestScopePrecheck_NoTestFileNoRequiredOutcomesViolation is the binding
// condition 1 assertion: a plan whose scope.files lists no _test.go must
// NOT produce a required_outcomes (tests_added_or_updated) violation — the
// precheck evaluates only the path/max_files constraints.
func TestScopePrecheck_NoTestFileNoRequiredOutcomesViolation(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	// A single non-test source file inside the allowlist, under the cap:
	// the only constraint it could trip is the (excluded) required_outcomes.
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if hasViolation(got, "required_outcomes") {
		t.Fatalf("required_outcomes must be excluded from the precheck; got %+v", got.Violations)
	}
	if len(got.Violations) != 0 {
		t.Fatalf("want zero violations; got %+v", got.Violations)
	}
}

// TestScopePrecheck_DeleteUnderForbiddenStillFlags proves Status is not
// load-bearing: a delete-operation file under a forbidden glob still
// produces a forbidden_paths violation (path checks match on Path only).
func TestScopePrecheck_DeleteUnderForbiddenStillFlags(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: ".github/workflows/old.yml", Operation: plan.FileOpDelete},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if !hasViolation(got, "forbidden_paths") {
		t.Fatalf("a delete under a forbidden glob must still flag; got %+v", got.Violations)
	}
}

// TestScopePrecheck_NilSpecFailOpen verifies the fail-open contract: a run
// with no workflow spec writes no entry and never errors.
func TestScopePrecheck_NilSpecFailOpen(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, nil)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: ".github/workflows/ci.yml", Operation: plan.FileOpModify},
	})

	got := s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	if n := countScopePrecheckEntries(au); n != 0 {
		t.Fatalf("want no entry written for a nil-spec run; got %d", n)
	}
	if got != nil {
		t.Fatalf("fail-open must return a nil result (#963); got %+v", got)
	}
}

// TestScopePrecheck_NoImplementStageFailOpen verifies fail-open when the
// workflow has no implement stage.
func TestScopePrecheck_NoImplementStageFailOpen(t *testing.T) {
	specNoImplement := []byte(`version: "0.3"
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
`)
	s, au, runRow := newScopePrecheckServer(t, specNoImplement)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: ".github/workflows/ci.yml", Operation: plan.FileOpModify},
	})

	got := s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	if n := countScopePrecheckEntries(au); n != 0 {
		t.Fatalf("want no entry written when there is no implement stage; got %d", n)
	}
	if got != nil {
		t.Fatalf("fail-open must return a nil result (#963); got %+v", got)
	}
}

// TestScopePrecheck_ReturnsComputedPayload pins the #963 return contract:
// the function returns the same result payload it records in the audit
// entry, so handleShipPlan can thread it into the plan-review prompt
// without a read-back.
func TestScopePrecheck_ReturnsComputedPayload(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: ".github/workflows/ci.yml", Operation: plan.FileOpModify},
	})

	got := s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)
	if got == nil {
		t.Fatal("want a non-nil result when the precheck ran")
	}

	recorded := lastScopePrecheckEntry(t, au)
	gotJSON, _ := json.Marshal(got)
	recordedJSON, _ := json.Marshal(recorded)
	if string(gotJSON) != string(recordedJSON) {
		t.Errorf("returned result diverges from the recorded audit payload:\nreturned: %s\nrecorded: %s", gotJSON, recordedJSON)
	}
	if !hasViolation(*got, "forbidden_paths") {
		t.Errorf("returned result missing the forbidden_paths violation: %+v", got.Violations)
	}
}

// TestScopePrecheck_PayloadCarriesCapWhenClean is the #983 headroom
// assertion: even a clean (no-violations) payload records the resolved
// max_files_changed so downstream surfaces can render the 29/30
// near-miss a violations-only payload hides.
func TestScopePrecheck_PayloadCarriesCapWhenClean(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if len(got.Violations) != 0 {
		t.Fatalf("want zero violations; got %+v", got.Violations)
	}
	if got.MaxFilesChanged != 3 {
		t.Errorf("MaxFilesChanged = %d, want 3", got.MaxFilesChanged)
	}
}

// TestScopePrecheck_PayloadCarriesCapWhenOverCap asserts the cap rides
// the payload alongside the max_files_changed violation.
func TestScopePrecheck_PayloadCarriesCapWhenOverCap(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	body := scopePlanBody(t, []plan.ScopeFile{
		{Path: "backend/a.go", Operation: plan.FileOpModify},
		{Path: "backend/b.go", Operation: plan.FileOpModify},
		{Path: "backend/c.go", Operation: plan.FileOpModify},
		{Path: "backend/d.go", Operation: plan.FileOpModify},
	})

	s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, body)

	got := lastScopePrecheckEntry(t, au)
	if !hasViolation(got, "max_files_changed") {
		t.Fatalf("want a max_files_changed violation; got %+v", got.Violations)
	}
	if got.MaxFilesChanged != 3 {
		t.Errorf("MaxFilesChanged = %d, want 3", got.MaxFilesChanged)
	}
}

// TestFlattenPathConstraints_MaxFilesMinWins asserts the flatten keeps
// the MINIMUM when two constraints set max_files_changed, matching the
// post-implement gate's mergeConstraints (trace.go) — the previous
// last-wins behavior was a latent divergence (#983).
func TestFlattenPathConstraints_MaxFilesMinWins(t *testing.T) {
	got := flattenPathConstraints([]spec.Constraint{
		{MaxFilesChanged: 5},
		{MaxFilesChanged: 8},
	})
	if got.MaxFilesChanged != 5 {
		t.Errorf("MaxFilesChanged = %d, want 5 (min-wins)", got.MaxFilesChanged)
	}
	got = flattenPathConstraints([]spec.Constraint{
		{MaxFilesChanged: 8},
		{MaxFilesChanged: 5},
	})
	if got.MaxFilesChanged != 5 {
		t.Errorf("MaxFilesChanged = %d, want 5 (min-wins regardless of order)", got.MaxFilesChanged)
	}
}

func hasViolation(p ScopePrecheckPayload, constraint string) bool {
	for _, v := range p.Violations {
		if v.Constraint == constraint {
			return true
		}
	}
	return false
}

// v2PrecheckAgentPathsSpec is a workflow-v2 feature_change whose implement
// stage declares ONLY max_files_changed: 45 plus the given extra constraint
// lines, so with a 3-file scope nothing but the built-in agent_instruction_paths
// constraint (E80.12 / #3942) can record a violation.
func v2PrecheckAgentPathsSpec(extra string) []byte {
	return []byte(`version: "2"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          max_files_changed: 45
` + extra + `        produces:
          - artifact: pull_request
`)
}

// TestScopePrecheck_AgentInstructionPathsBuiltIn is the plan-gate half of the
// built-in (E80.12 / #3942): resolveImplementConstraints applies the stage's
// AgentInstructionPathsRule, so a plan scoping a nested config-dir file is
// flagged at plan time exactly as the post-implement gate would flag it, and
// an opted-out stage records nothing.
func TestScopePrecheck_AgentInstructionPathsBuiltIn(t *testing.T) {
	scope := []plan.ScopeFile{
		{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
		{Path: "backend/.claude/skills/x/SKILL.md", Operation: plan.FileOpCreate},
		{Path: "docs/notes.md", Operation: plan.FileOpModify},
	}

	t.Run("default-on flags the config-dir file", func(t *testing.T) {
		s, au, runRow := newScopePrecheckServer(t, v2PrecheckAgentPathsSpec(""))
		s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, scopePlanBody(t, scope))

		got := lastScopePrecheckEntry(t, au)
		if len(got.Violations) != 1 || got.Violations[0].Constraint != "agent_instruction_paths" ||
			len(got.Violations[0].Files) != 1 || got.Violations[0].Files[0] != "backend/.claude/skills/x/SKILL.md" {
			t.Fatalf("violations = %+v, want one agent_instruction_paths violation naming the .claude file", got.Violations)
		}
		if got.MaxFilesChanged != 45 {
			t.Errorf("MaxFilesChanged = %d, want 45", got.MaxFilesChanged)
		}
	})

	t.Run("enforce false records none", func(t *testing.T) {
		spec := v2PrecheckAgentPathsSpec("          agent_instruction_paths:\n            enforce: false\n")
		s, au, runRow := newScopePrecheckServer(t, spec)
		s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, scopePlanBody(t, scope))

		if got := lastScopePrecheckEntry(t, au); len(got.Violations) != 0 {
			t.Fatalf("violations = %+v, want none for an opted-out stage", got.Violations)
		}
	})
}

// v2PrecheckTwoImplementSpec is a workflow-v2 feature_change with TWO
// implement stages: the first caps max_files_changed at 45 and the second at
// 10, each followed by its given extra constraint lines (#4311).
func v2PrecheckTwoImplementSpec(firstExtra, secondExtra string) []byte {
	return []byte(`version: "2"
workflows:
  feature_change:
    stages:
      - id: implement_a
        type: implement
        executor:
          agent: claude-code
        constraints:
          max_files_changed: 45
` + firstExtra + `        produces:
          - artifact: pull_request
      - id: implement_b
        type: implement
        executor:
          agent: claude-code
        constraints:
          max_files_changed: 10
` + secondExtra + `        produces:
          - artifact: pull_request
`)
}

// TestScopePrecheck_AgentInstructionPaths_StrictestAcrossImplementStages pins
// the plan-gate fold (#4311): a plan does not say which implement stage writes
// which file, so the precheck flags a path iff SOME implement stage's
// post-implement gate would flag it — enforced when any stage enforces, with
// writable the intersection of the ENFORCING stages' lists. The other path
// constraints stay first-of-type (MaxFilesChanged == 45, not 10).
func TestScopePrecheck_AgentInstructionPaths_StrictestAcrossImplementStages(t *testing.T) {
	const (
		optOut   = "          agent_instruction_paths:\n            enforce: false\n"
		wAgents  = "          agent_instruction_paths:\n            writable: [AGENTS.md]\n"
		wAgentsC = "          agent_instruction_paths:\n            writable: [AGENTS.md, CLAUDE.md]\n"
	)
	scope := []plan.ScopeFile{
		{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
		{Path: "AGENTS.md", Operation: plan.FileOpModify},
		{Path: "CLAUDE.md", Operation: plan.FileOpModify},
		{Path: "backend/.claude/skills/x/SKILL.md", Operation: plan.FileOpCreate},
	}
	cases := []struct {
		name      string
		first     string
		second    string
		wantFiles []string // nil = no agent_instruction_paths violation
	}{
		{"P1 stage 1 opt-out, stage 2 writable AGENTS.md", optOut, wAgents,
			[]string{"CLAUDE.md", "backend/.claude/skills/x/SKILL.md"}},
		{"P2 stage 1 writable AGENTS.md, stage 2 default", wAgents, "",
			[]string{"AGENTS.md", "CLAUDE.md", "backend/.claude/skills/x/SKILL.md"}},
		{"P3 intersection of the enforcing stages' writable lists", wAgentsC, wAgents,
			[]string{"CLAUDE.md", "backend/.claude/skills/x/SKILL.md"}},
		{"P4 both stages opted out", optOut, optOut, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, au, runRow := newScopePrecheckServer(t, v2PrecheckTwoImplementSpec(tc.first, tc.second))
			s.runScopePrecheck(context.Background(), runRow.ID, runRow.ID, scopePlanBody(t, scope))

			got := lastScopePrecheckEntry(t, au)
			if got.MaxFilesChanged != 45 {
				t.Errorf("MaxFilesChanged = %d, want 45 (first-of-type)", got.MaxFilesChanged)
			}
			if tc.wantFiles == nil {
				if len(got.Violations) != 0 {
					t.Fatalf("violations = %+v, want none", got.Violations)
				}
				return
			}
			if len(got.Violations) != 1 || got.Violations[0].Constraint != "agent_instruction_paths" ||
				!reflect.DeepEqual(got.Violations[0].Files, tc.wantFiles) {
				t.Fatalf("violations = %+v, want one agent_instruction_paths violation naming %v", got.Violations, tc.wantFiles)
			}
		})
	}
}

// TestStrictestAgentInstructionPolicy is the pure table over the fold helper.
func TestStrictestAgentInstructionPolicy(t *testing.T) {
	off := false
	impl := func(cs ...spec.Constraint) spec.Stage {
		return spec.Stage{Type: spec.StageTypeImplement, Constraints: cs}
	}
	optOut := spec.Constraint{AgentInstructionPaths: &spec.AgentInstructionPathsConstraint{Enforce: &off}}
	writable := func(p ...string) spec.Constraint {
		return spec.Constraint{AgentInstructionPaths: &spec.AgentInstructionPathsConstraint{Writable: p}}
	}
	cases := []struct {
		name   string
		stages []spec.Stage
		want   *policy.AgentInstructionPathsConfig
	}{
		{"no stages", nil, nil},
		{"none enforcing", []spec.Stage{impl(optOut), impl(optOut)}, nil},
		{"one enforcing keeps its list", []spec.Stage{impl(optOut), impl(writable("CLAUDE.md", "AGENTS.md"))},
			&policy.AgentInstructionPathsConfig{Writable: []string{"AGENTS.md", "CLAUDE.md"}}},
		{"default enforcing stage", []spec.Stage{impl()}, &policy.AgentInstructionPathsConfig{}},
		{"disjoint lists intersect to none", []spec.Stage{impl(writable("AGENTS.md")), impl(writable("CLAUDE.md"))},
			&policy.AgentInstructionPathsConfig{}},
		{"intersection is sorted and order-stable", []spec.Stage{
			impl(writable("c/CLAUDE.md", "AGENTS.md", "b/AGENTS.md")),
			impl(writable("b/AGENTS.md", "c/CLAUDE.md", "AGENTS.md")),
			impl(optOut),
		}, &policy.AgentInstructionPathsConfig{Writable: []string{"AGENTS.md", "b/AGENTS.md", "c/CLAUDE.md"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strictestAgentInstructionPolicy(tc.stages); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("strictestAgentInstructionPolicy = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// --- Advisory-sweep skip notes (#5392 HH6 / PP2) ---

// sharedFileDecompositionBody returns a SCHEMA-valid but Parse-INVALID plan
// body: its two decomposition slices both scope one file, which
// checkCrossSliceSharedFiles rejects inside plan.Parse but plan.Validate (the
// only check handleShipPlan runs before the sweeps) admits. It is the shape of
// TestShipPlan_ReviewParseFailure_EmitsPlanReviewFailed. A plan carrying both a
// decomposition and a split_proposal no longer reaches the sweeps (the upload
// refuses it first), so the skip notes are decided on this shape.
func sharedFileDecompositionBody(t *testing.T) []byte {
	t.Helper()
	const shared = "backend/internal/server/server.go"
	m := planfixture.Valid(func(m map[string]any) {
		m["decomposition"] = map[string]any{
			"rationale": "split by layer",
			"sub_plans": []any{
				map[string]any{
					"title":      "slice 1",
					"scope_hint": "first",
					"scope": map[string]any{"files": []any{
						map[string]any{"path": shared, "operation": "modify"},
						map[string]any{"path": "backend/internal/server/a.go", "operation": "modify"},
					}},
					"predicted_runtime_minutes":    10,
					"predicted_runtime_confidence": "medium",
				},
				map[string]any{
					"title":      "slice 2",
					"scope_hint": "second",
					"scope": map[string]any{"files": []any{
						map[string]any{"path": shared, "operation": "modify"},
						map[string]any{"path": "backend/internal/server/b.go", "operation": "modify"},
					}},
					"predicted_runtime_minutes":    10,
					"predicted_runtime_confidence": "medium",
				},
			},
		}
	})
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Validate(body); err != nil {
		t.Fatalf("fixture must be schema-valid: %v", err)
	}
	if _, err := plan.Parse(body); err == nil {
		t.Fatal("fixture must be Parse-invalid so the sweep's parse branch is its only exit")
	}
	return body
}

// assertSweepSkippedNote asserts au holds exactly one
// plan_advisory_sweep_skipped row, for sweep, carrying skipped=parse_error and
// the shared-file Parse failure, and NO row of the sweep's own category.
func assertSweepSkippedNote(t *testing.T, au *auditFake, sweep, ownCategory string) {
	t.Helper()
	notes := auditPayloadsByCategory(t, au, categoryPlanAdvisorySweepSkipped)
	if len(notes) != 1 {
		t.Fatalf("plan_advisory_sweep_skipped rows = %d, want 1", len(notes))
	}
	n := notes[0]
	if n["sweep"] != sweep {
		t.Errorf("sweep = %v, want %s", n["sweep"], sweep)
	}
	if n["skipped"] != "parse_error" {
		t.Errorf("skipped = %v, want parse_error", n["skipped"])
	}
	if e, _ := n["error"].(string); !strings.Contains(e, "scoped by multiple slices") {
		t.Errorf("error = %q, want the Parse failure", e)
	}
	if got := len(auditPayloadsByCategory(t, au, ownCategory)); got != 0 {
		t.Errorf("%s rows = %d, want 0: a skipped sweep writes no row of its own category", ownCategory, got)
	}
}

// TestRunScopePrecheck_ParseError_RecordsSkippedNote: with implement
// constraints resolvable, plan.Parse is the precheck's only exit, and it
// records the scope_precheck skip note and returns nil (fail-open).
func TestRunScopePrecheck_ParseError_RecordsSkippedNote(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	if got := s.runScopePrecheck(context.Background(), runRow.ID, uuid.New(), sharedFileDecompositionBody(t)); got != nil {
		t.Fatalf("runScopePrecheck = %+v, want nil on a parse failure", got)
	}
	assertSweepSkippedNote(t, au, advisorySweepScopePrecheck, categoryPlanScopePrecheck)
}

// TestRunSurfaceSweep_ParseError_RecordsSkippedNote: on a resolvable run the
// surface sweep reaches plan.Parse, records the surface_sweep skip note and
// returns nil.
func TestRunSurfaceSweep_ParseError_RecordsSkippedNote(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	if got := s.runSurfaceSweep(context.Background(), runRow.ID, uuid.New(), sharedFileDecompositionBody(t)); got != nil {
		t.Fatalf("runSurfaceSweep = %+v, want nil on a parse failure", got)
	}
	assertSweepSkippedNote(t, au, advisorySweepSurfaceSweep, categoryPlanSurfaceSweep)
}

// TestRunTestSweep_ParseError_RecordsSkippedNote: with a GitHub client and an
// installation id wired, the test sweep reaches plan.Parse, records the
// test_sweep skip note and returns nil.
func TestRunTestSweep_ParseError_RecordsSkippedNote(t *testing.T) {
	s, au, runID := newTestSweepServer(t, &contentsFake{dirs: map[string][]string{}})
	if got := s.runTestSweep(context.Background(), runID, uuid.New(), sharedFileDecompositionBody(t)); got != nil {
		t.Fatalf("runTestSweep = %+v, want nil on a parse failure", got)
	}
	assertSweepSkippedNote(t, au, advisorySweepTestSweep, categoryPlanTestSweep)
}

// TestRunScopeRegression_ParseError_RecordsSkippedNote: with a non-nil base
// (a revise pass) and an AuditRepo, the regression sweep reaches plan.Parse,
// records the scope_regression skip note and returns nil.
func TestRunScopeRegression_ParseError_RecordsSkippedNote(t *testing.T) {
	s, au, runRow := newScopePrecheckServer(t, specImplementPathConstraints)
	base := &plan.Plan{Scope: plan.Scope{Files: []plan.ScopeFile{{Path: "backend/internal/server/a.go", Operation: plan.FileOpModify}}}}
	if got := s.runScopeRegression(context.Background(), runRow.ID, uuid.New(), base, sharedFileDecompositionBody(t)); got != nil {
		t.Fatalf("runScopeRegression = %+v, want nil on a parse failure", got)
	}
	assertSweepSkippedNote(t, au, advisorySweepScopeRegression, categoryPlanScopeRegression)
}

// TestRecordAdvisorySweepSkipped_PayloadShape pins the skip note's payload
// (sweep, skipped, error; actor system; the run and stage), the 1024-byte
// truncation on a rune boundary, and the append-failure WARN path (logged,
// never a panic or a block).
func TestRecordAdvisorySweepSkipped_PayloadShape(t *testing.T) {
	t.Run("payload and actor", func(t *testing.T) {
		au := newAuditFake()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		runID, stageID := uuid.New(), uuid.New()
		s.recordAdvisorySweepSkipped(context.Background(), runID, stageID, advisorySweepTestSweep, errors.New("plan: semantic: boom"))
		if len(au.appended) != 1 {
			t.Fatalf("rows = %d, want 1", len(au.appended))
		}
		e := au.appended[0]
		if e.Category != categoryPlanAdvisorySweepSkipped || e.RunID != runID || e.StageID == nil || *e.StageID != stageID {
			t.Errorf("row = %s run %s stage %v, want %s on %s/%s", e.Category, e.RunID, e.StageID, categoryPlanAdvisorySweepSkipped, runID, stageID)
		}
		if e.ActorKind == nil || *e.ActorKind != "system" {
			t.Errorf("actor = %v, want system", e.ActorKind)
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"sweep": advisorySweepTestSweep, "skipped": "parse_error", "error": "plan: semantic: boom"}
		if !reflect.DeepEqual(p, want) {
			t.Errorf("payload = %v, want %v", p, want)
		}
	})

	t.Run("error truncated to 1024 bytes on a rune boundary", func(t *testing.T) {
		au := newAuditFake()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		// 1023 ASCII bytes then a 3-byte rune straddling the 1024 cap.
		long := strings.Repeat("a", maxAdvisorySweepSkipErrorBytes-1) + "€" + strings.Repeat("b", 100)
		s.recordAdvisorySweepSkipped(context.Background(), uuid.New(), uuid.New(), advisorySweepScopePrecheck, errors.New(long))
		var p map[string]any
		if err := json.Unmarshal(au.appended[0].Payload, &p); err != nil {
			t.Fatal(err)
		}
		got, _ := p["error"].(string)
		if len(got) > maxAdvisorySweepSkipErrorBytes {
			t.Errorf("error length = %d, want <= %d", len(got), maxAdvisorySweepSkipErrorBytes)
		}
		if got != strings.Repeat("a", maxAdvisorySweepSkipErrorBytes-1) {
			t.Errorf("error not cut back to the rune boundary: len %d, valid=%v", len(got), utf8.ValidString(got))
		}
	})

	t.Run("append failure WARN-logs and continues", func(t *testing.T) {
		au := newAuditFake()
		au.appendErrCategory = categoryPlanAdvisorySweepSkipped
		var logBuf bytes.Buffer
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, Logger: slog.New(slog.NewTextHandler(&logBuf, nil))})
		s.recordAdvisorySweepSkipped(context.Background(), uuid.New(), uuid.New(), advisorySweepSurfaceSweep, errors.New("boom"))
		if len(au.appended) != 0 {
			t.Errorf("rows = %d, want 0 on an append failure", len(au.appended))
		}
		out := logBuf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "advisory sweep: append skipped note failed") || !strings.Contains(out, "sweep=surface_sweep") {
			t.Errorf("log = %q, want a WARN naming the sweep", out)
		}
	})

	t.Run("nil AuditRepo writes nothing", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0"})
		s.recordAdvisorySweepSkipped(context.Background(), uuid.New(), uuid.New(), advisorySweepScopeRegression, errors.New("boom"))
	})
}
