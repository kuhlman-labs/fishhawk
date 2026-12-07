package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	bundlepkg "github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

// stubWorkflowSpecFetcher returns a canned workflow spec.
type stubWorkflowSpecFetcher struct {
	content []byte
	sha     string
	getErr  error
	calls   int
	mu      sync.Mutex
	gotInst int64
	gotRepo githubclient.RepoRef
	gotRef  string
}

func (s *stubWorkflowSpecFetcher) GetWorkflowSpec(_ context.Context, installationID int64, repo githubclient.RepoRef, ref string) (*githubclient.FileContent, error) {
	s.mu.Lock()
	s.calls++
	s.gotInst = installationID
	s.gotRepo = repo
	s.gotRef = ref
	s.mu.Unlock()
	if s.getErr != nil {
		return nil, s.getErr
	}
	return &githubclient.FileContent{
		Path:    "workflows.yaml",
		Content: s.content,
		SHA:     s.sha,
	}, nil
}

// policyRunRepo is the test fake for the trace handler's policy
// re-eval path. Combines GetStage + GetRun + TransitionStage with
// recorded transitions.
type policyRunRepo struct {
	mu          sync.Mutex
	stage       *run.Stage
	runRow      *run.Run
	transitions []approvalTransition
	// siblings are the run's OTHER stage rows, returned by ListStagesForRun
	// after stage so the per-stage agent_instruction_paths resolution (#4311)
	// sees a realistic multi-row run. listErr, when set, fails that read.
	siblings []*run.Stage
	listErr  error
	// runTransitions records every TransitionRun target, so a test that
	// wires a real orchestrator can tell a parked run (no transition to
	// failed) from a completed-failed one (#5264).
	runTransitions []run.State
}

func newPolicyRunRepo(stage *run.Stage, runRow *run.Run) *policyRunRepo {
	return &policyRunRepo{stage: stage, runRow: runRow}
}

func (r *policyRunRepo) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	if r.stage != nil && r.stage.ID == id {
		return r.stage, nil
	}
	return nil, run.ErrNotFound
}

func (r *policyRunRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if r.runRow != nil && r.runRow.ID == id {
		return r.runRow, nil
	}
	return nil, run.ErrNotFound
}

func (r *policyRunRepo) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transitions = append(r.transitions, approvalTransition{StageID: id, To: to, Completion: c})
	if r.stage != nil && r.stage.ID == id {
		r.stage.State = to
		if c != nil {
			r.stage.FailureCategory = c.FailureCategory
			r.stage.FailureReason = c.FailureReason
		}
		// Mirror the real repo's ended_at stamp on a terminal failure: it is
		// half of the infra-park episode identity (run.InfraParkEpisode).
		if to == run.StageStateFailed {
			now := time.Now().UTC()
			r.stage.EndedAt = &now
		}
	}
	return r.stage, nil
}

func (r *policyRunRepo) CreateRun(context.Context, run.CreateRunParams) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *policyRunRepo) GetRunByIdempotencyKey(context.Context, string, string) (*run.Run, error) {
	return nil, run.ErrNotFound
}
func (r *policyRunRepo) ListRuns(context.Context, run.ListRunsFilter) ([]*run.Run, error) {
	// (nil, nil) = the run has no decomposition children, so run.RetryStage's
	// decomposed-parent detection (#1891) treats a failed implement stage as a
	// standalone retry (→ pending), not an awaiting_children restore. Returning
	// an error here would fail the retry closed (the fail-closed detection
	// path), breaking the category-C retryability seam this file asserts.
	return nil, nil
}
func (r *policyRunRepo) TransitionRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runRow == nil || r.runRow.ID != id {
		return nil, run.ErrNotFound
	}
	r.runTransitions = append(r.runTransitions, to)
	r.runRow.State = to
	return r.runRow, nil
}
func (r *policyRunRepo) RetryRun(context.Context, uuid.UUID, run.State) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *policyRunRepo) SetRunPullRequestURL(context.Context, uuid.UUID, string) (*run.Run, error) {
	return nil, errors.New("not used")
}
func (r *policyRunRepo) CreateStage(context.Context, run.CreateStageParams) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *policyRunRepo) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return append([]*run.Stage{r.stage}, r.siblings...), nil
}
func (r *policyRunRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}
func (r *policyRunRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *policyRunRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("not used")
}

func (r *policyRunRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (r *policyRunRepo) RetryStage(_ context.Context, id uuid.UUID, to run.StageState) (*run.Stage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stage != nil && r.stage.ID == id {
		r.stage.State = to
		r.stage.FailureCategory = nil
		r.stage.FailureReason = nil
		// Mirror RetryStageState: a failed → pending re-open clears ended_at
		// and bumps self_retry_count, so each failure is a distinct
		// infra-park episode.
		r.stage.EndedAt = nil
		r.stage.SelfRetryCount++
		return r.stage, nil
	}
	return nil, run.ErrNotFound
}

// makeTestBundle builds a *.jsonl.gz with a manifest, an optional
// git_diff event, and a trailer. Used to drive the trace handler
// end-to-end without depending on the runner package.
func makeTestBundle(t *testing.T, files []map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	manifest, _ := json.Marshal(map[string]any{"bundle_schema": "v1"})
	manifestLine, _ := json.Marshal(map[string]any{"seq": 1, "kind": "manifest", "data": json.RawMessage(manifest)})
	raw.Write(manifestLine)
	raw.WriteByte('\n')

	if files != nil {
		payload, _ := json.Marshal(map[string]any{
			"kind":      "name_status",
			"base_ref":  "origin/main",
			"files":     files,
			"num_files": len(files),
		})
		diffLine, _ := json.Marshal(map[string]any{
			"seq": 2, "kind": "git_diff", "data": json.RawMessage(payload),
		})
		raw.Write(diffLine)
		raw.WriteByte('\n')
	}

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()
	return gz.Bytes()
}

// gateEvidenceSpec describes the runner-shaped `gate_evidence` event a
// bundle should carry. Nil verifyRuns + nil summary means "emit no
// gate_evidence event at all" — the no-evidence case.
type gateEvidenceSpec struct {
	verifyRuns    []map[string]any
	verifySummary map[string]any
	// rawPayload, when non-empty, is written as the event's `data`
	// VERBATIM instead of composing one from the fields above. Used to
	// feed a structurally malformed payload — valid JSON at the event
	// line level, undecodable into bundle.GateEvidence — through the
	// extractor's error path (#1886 fix-up).
	rawPayload json.RawMessage
}

// makeTestBundleWithGateEvidence extends makeTestBundle with a
// runner-shaped `gate_evidence` event (#963). The payload is written as
// raw maps, NOT via bundle.GateEvidence, so the test exercises the
// actual json tags of the runner↔backend wire contract: a tag drift
// between the runner's composer and the backend's extractor shows up
// here as a missing signal rather than silently reading a zero value.
func makeTestBundleWithGateEvidence(t *testing.T, files []map[string]string, ge *gateEvidenceSpec) []byte {
	t.Helper()
	base := makeTestBundle(t, files)
	if ge == nil {
		return base
	}

	// Unpack the gz produced above, append the event, re-pack.
	zr, err := gzip.NewReader(bytes.NewReader(base))
	if err != nil {
		t.Fatalf("gunzip base bundle: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read base bundle: %v", err)
	}

	payload := ge.rawPayload
	if len(payload) == 0 {
		payloadMap := map[string]any{}
		if ge.verifyRuns != nil {
			payloadMap["verify_runs"] = ge.verifyRuns
		}
		if ge.verifySummary != nil {
			payloadMap["verify_summary"] = ge.verifySummary
		}
		var err error
		payload, err = json.Marshal(payloadMap)
		if err != nil {
			t.Fatalf("marshal gate_evidence payload: %v", err)
		}
	}
	line, err := json.Marshal(map[string]any{
		"seq": 3, "kind": "gate_evidence", "data": json.RawMessage(payload),
	})
	if err != nil {
		t.Fatalf("marshal gate_evidence line: %v", err)
	}
	raw = append(raw, line...)
	raw = append(raw, '\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(raw); err != nil {
		t.Fatalf("gzip: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return gz.Bytes()
}

// testWorkflowSpecRequireVerification opts the implement stage into the
// workflow-v1.5 `verification_reported` required outcome (#1886 /
// ADR-059). Pinned at version "1.5" — the outcome is workflow-v1-only.
const testWorkflowSpecRequireVerification = `
version: "1.5"
roles:
  eng_team:
    members: ["@org/eng"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
          verify:
            command: scripts/test verify
        constraints:
          - required_outcomes:
              - verification_reported
        gates:
          - type: approval
            approvers:
              any_of: [eng_team]
            sla: 4_hours
`

const testWorkflowSpec = `
version: "0.3"
roles:
  eng_team:
    members: ["@org/eng"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - forbidden_paths:
              - "infra/**"
          - max_files_changed: 10
        gates:
          - type: approval
            approvers:
              any_of: [eng_team]
            sla: 4_hours
`

// testWorkflowSpecRequireTests adds a tests_added_or_updated
// required-outcome so an empty (present-but-zero-file) diff fails the
// outcome — the only policy path an empty implement diff can fail
// (#692). Used by the empty-diff → category-C reclassification test.
const testWorkflowSpecRequireTests = `
version: "0.3"
roles:
  eng_team:
    members: ["@org/eng"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - required_outcomes:
              - tests_added_or_updated
        gates:
          - type: approval
            approvers:
              any_of: [eng_team]
            sla: 4_hours
`

// testWorkflowSpecInvalidGlob carries a malformed forbidden_paths
// pattern (`[bad` — an unterminated character class). policy.matchAny
// validates the glob against an empty path before the per-file loop,
// so this emits an `invalid pattern` violation even on an empty diff.
// Used to prove the noDiffCaptured carve-out keeps a genuine
// spec-config category-B from being reclassified to retryable C.
const testWorkflowSpecInvalidGlob = `
version: "0.3"
roles:
  eng_team:
    members: ["@org/eng"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - forbidden_paths:
              - "[bad"
        gates:
          - type: approval
            approvers:
              any_of: [eng_team]
            sla: 4_hours
`

// newPolicyTraceServer wires a Server with the full policy
// re-eval stack: signing, tracestore, audit, run repo (with stage
// + run rows). The run row's WorkflowSpec is populated from
// testWorkflowSpec so the trace handler's policy re-eval reads
// constraints from the cache (#283) rather than refetching from
// GitHub.
func newPolicyTraceServer(t *testing.T, files []map[string]string) (
	*Server, *signingFake, *policyRunRepo, *auditFake,
) {
	t.Helper()
	stageID := uuid.New()
	runID := uuid.New()
	installation := int64(99)

	stage := &run.Stage{
		ID:           stageID,
		RunID:        runID,
		Type:         run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
		State:        run.StageStateDispatched,
		// Tests in this file assert awaiting_approval as the
		// post-policy-pass state. Per #207's gate-aware transition,
		// that requires the stage to be marked as gated. The stage
		// TYPE here is informational; what drives the trace
		// handler's terminal state is RequiresApproval.
		RequiresApproval: true,
	}
	runRow := &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/example",
		WorkflowID:     "feature_change",
		WorkflowSHA:    "abc123",
		InstallationID: &installation,
		// Cache the spec on the run row (#283). The trace handler's
		// policy re-eval reads constraints from here instead of
		// refetching from GitHub.
		WorkflowSpec: []byte(testWorkflowSpec),
	}
	repo := newPolicyRunRepo(stage, runRow)

	s, sf, _, au := newTraceServer(t)
	s.cfg.RunRepo = repo
	_ = files
	return s, sf, repo, au
}

func TestShipTrace_PolicyReEval_CleanDiff_AwaitingApproval(t *testing.T) {
	clean := []map[string]string{
		{"path": "backend/main.go", "status": "M"},
		{"path": "backend/main_test.go", "status": "A"},
	}
	s, sf, repo, au := newPolicyTraceServer(t, clean)
	bundle := makeTestBundle(t, clean)
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundle, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	if repo.stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
	}
	// Audit appended: trace_uploaded + policy_evaluated.
	au.mu.Lock()
	categories := []string{}
	for _, e := range au.appended {
		categories = append(categories, e.Category)
	}
	au.mu.Unlock()
	hasPolicy := false
	for _, c := range categories {
		if c == "policy_evaluated" {
			hasPolicy = true
		}
	}
	if !hasPolicy {
		t.Errorf("expected policy_evaluated audit entry, got categories %v", categories)
	}
}

func TestShipTrace_PolicyReEval_ForbiddenPath_FailedB(t *testing.T) {
	violating := []map[string]string{
		{"path": "infra/terraform.tf", "status": "M"},
		{"path": "backend/main.go", "status": "M"},
	}
	s, sf, repo, au := newPolicyTraceServer(t, violating)
	bundle := makeTestBundle(t, violating)
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundle, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	if repo.stage.State != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureB {
		t.Errorf("FailureCategory = %v, want B", repo.stage.FailureCategory)
	}

	au.mu.Lock()
	defer au.mu.Unlock()
	hasPolicy, hasViolations := false, false
	for _, e := range au.appended {
		if e.Category == "policy_evaluated" {
			hasPolicy = true
			if bytes.Contains(e.Payload, []byte("forbidden_paths")) {
				hasViolations = true
			}
		}
	}
	if !hasPolicy {
		t.Errorf("expected policy_evaluated audit entry")
	}
	if !hasViolations {
		t.Errorf("expected forbidden_paths in payload, got %+v", au.appended)
	}
}

func TestShipTrace_PolicyReEval_EmptyDiff_FailedC_Retryable(t *testing.T) {
	// #691/#692: an implement stage whose bundle carries a
	// PRESENT-but-empty git_diff event (num_files:0) is the staging-bug
	// signature. With a tests_added_or_updated required-outcome the
	// empty diff fails policy, but the failure is a capture miss, not a
	// constraint breach — so the trace handler stamps a retryable
	// category-C with a no_diff_captured reason rather than an
	// un-redrivable category-B. The seam check below then drives
	// run.RetryStage across the trace-handler → run-repo boundary and
	// asserts failed → pending, proving the recovery path the issue
	// says is missing works end to end.
	s, sf, repo, _ := newPolicyTraceServer(t, nil)
	repo.runRow.WorkflowSpec = []byte(testWorkflowSpecRequireTests)
	// An empty non-nil slice emits a git_diff event with num_files:0,
	// distinct from the nil/no-event case (no_diff_in_bundle skip→pass).
	bundle := makeTestBundle(t, []map[string]string{})
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundle, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	if repo.stage.State != run.StageStateFailed {
		t.Fatalf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureC {
		t.Fatalf("FailureCategory = %v, want C", repo.stage.FailureCategory)
	}
	if repo.stage.FailureReason == nil || !strings.HasPrefix(*repo.stage.FailureReason, "no_diff_captured:") {
		t.Errorf("FailureReason = %v, want a no_diff_captured reason", repo.stage.FailureReason)
	}

	// Seam: the resulting category-C failed stage must be retryable —
	// failed → pending, NOT ErrRetryNotApplicable (which is what a
	// category-B would yield).
	dec, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{})
	if err != nil {
		t.Fatalf("RetryStage on category-C failed stage = %v, want nil", err)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("post-retry state = %q, want pending", dec.Stage.State)
	}
}

func TestShipTrace_PolicyReEval_EmptyDiff_InvalidPattern_StaysFailedB(t *testing.T) {
	// Carve-out (correctness): an empty diff combined with a malformed
	// forbidden_paths glob emits an `invalid pattern` violation. That's
	// a genuine spec-config category-B, so noDiffCaptured must NOT
	// reclassify it to retryable C even though the diff is empty.
	s, sf, repo, _ := newPolicyTraceServer(t, nil)
	repo.runRow.WorkflowSpec = []byte(testWorkflowSpecInvalidGlob)
	bundle := makeTestBundle(t, []map[string]string{})
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundle, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	if repo.stage.State != run.StageStateFailed {
		t.Fatalf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureB {
		t.Errorf("FailureCategory = %v, want B (invalid-pattern config error must not be reclassified)", repo.stage.FailureCategory)
	}
}

// testWorkflowSpecRequireTestsAndVerification declares BOTH
// tests_added_or_updated and verification_reported, so a diff with no test
// file under an exit-75 verify carries TWO violations (#5264): the
// verify_infra_tempfail arm must leave that a category B.
const testWorkflowSpecRequireTestsAndVerification = `
version: "1.5"
roles:
  eng_team:
    members: ["@org/eng"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
          verify:
            command: scripts/test verify
        constraints:
          - required_outcomes:
              - tests_added_or_updated
              - verification_reported
        gates:
          - type: approval
            approvers:
              any_of: [eng_team]
            sla: 4_hours
`

// newVerifyTempFailTraceServer wires the policy trace server with a REAL
// orchestrator (Runs + Audit) so the category-C infra-park decision runs
// for real, and caches spec on the run row.
func newVerifyTempFailTraceServer(t *testing.T, spec string, changed []map[string]string) (
	*Server, *signingFake, *policyRunRepo, *auditFake,
) {
	t.Helper()
	s, sf, repo, au := newPolicyTraceServer(t, changed)
	repo.runRow.WorkflowSpec = []byte(spec)
	repo.runRow.State = run.StateRunning
	s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: repo, Audit: au}
	return s, sf, repo, au
}

// verifyTempFailEvidence is a runner-shaped exit-75 committed-tree verify:
// a superseded first exit-75 run, a terminal exit-75 run, and a failed
// verify_summary.
func verifyTempFailEvidence() *gateEvidenceSpec {
	return &gateEvidenceSpec{
		verifySummary: map[string]any{"outcome": "failed", "iterations": 2, "max_iterations": 3},
		verifyRuns: []map[string]any{
			{"command": "scripts/test verify", "exit_code": 75, "outcome": "failed", "superseded": true},
			{"command": "scripts/test verify", "exit_code": 75, "outcome": "failed"},
		},
	}
}

func countRunTransitionsTo(repo *policyRunRepo, want run.State) int {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	n := 0
	for _, st := range repo.runTransitions {
		if st == want {
			n++
		}
	}
	return n
}

func countTraceAuditCategory(au *auditFake, category string) int {
	au.mu.Lock()
	defer au.mu.Unlock()
	n := 0
	for _, c := range categoryNames(au.appended) {
		if c == category {
			n++
		}
	}
	return n
}

// TestShipTrace_PolicyReEval_VerifyInfraTempFail_FailedC_Retryable is the
// #5264 cross-boundary assertion: a real trace upload whose committed-tree
// verify exited 75 (EX_TEMPFAIL, the change was not judged) and whose ONLY
// policy violation is that verification_reported one crosses the bundle
// extractor, verificationSignalFromBundle, the policy evaluator, the trace
// switch, run.FailStage, the real orchestrator's infra-park decision and
// run.RetryStage. The stage fails category C with the verify_infra_tempfail
// reason, the run is PARKED (no transition to failed, a stage_infra_parked
// row), and retry_stage's seam admits the stage back to pending.
// Counterfactual vehicle for the trace.go switch arm: neutralise it and
// the stage falls to the default arm's category B, failing this test.
func TestShipTrace_PolicyReEval_VerifyInfraTempFail_FailedC_Retryable(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	s, sf, repo, au := newVerifyTempFailTraceServer(t, testWorkflowSpecRequireVerification, changed)
	b := makeTestBundleWithGateEvidence(t, changed, verifyTempFailEvidence())
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	pl := decodePolicyPayload(t, au)
	wantDetail := policy.VerificationNotPassedDetail(&policy.VerificationSignal{
		Outcome:  "failed",
		Commands: []policy.VerificationCommand{{Command: "scripts/test verify", ExitCode: 75, Outcome: "failed"}},
	})
	if pl.Passed || len(pl.Violations) != 1 ||
		pl.Violations[0].Constraint != "required_outcomes" || pl.Violations[0].Detail != wantDetail {
		t.Fatalf("policy payload passed=%v violations=%+v, want exactly the one exit-75 verification violation %q",
			pl.Passed, pl.Violations, wantDetail)
	}

	if repo.stage.State != run.StageStateFailed {
		t.Fatalf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureC {
		t.Fatalf("FailureCategory = %v, want C (exit-75 verify is an infrastructure failure, not a policy breach)",
			repo.stage.FailureCategory)
	}
	if repo.stage.FailureReason == nil || *repo.stage.FailureReason != verifyInfraTempFailTraceReason ||
		!strings.HasPrefix(*repo.stage.FailureReason, "verify_infra_tempfail:") {
		t.Errorf("FailureReason = %v, want verifyInfraTempFailTraceReason", repo.stage.FailureReason)
	}
	if n := countRunTransitionsTo(repo, run.StateFailed); n != 0 {
		t.Errorf("run transitions to failed = %d, want 0 (category-C implement failure parks the run)", n)
	}
	if n := countTraceAuditCategory(au, run.CategoryStageInfraParked); n != 1 {
		t.Errorf("%s rows = %d, want 1", run.CategoryStageInfraParked, n)
	}

	dec, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{})
	if err != nil {
		t.Fatalf("RetryStage on the verify_infra_tempfail stage = %v, want nil", err)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("post-retry state = %q, want pending", dec.Stage.State)
	}
}

// TestShipTrace_PolicyReEval_VerifyFailure_StaysFailedB is the control and
// fail-closed table for the verify_infra_tempfail arm (#5264): every row
// carries a verification_reported violation that is NOT the sole exit-75
// signature, so the stage must stay category B, the run must complete
// failed, and retry_stage must refuse. Each row isolates one predicate
// check (named in the row comment) so deleting that check flips the row.
func TestShipTrace_PolicyReEval_VerifyFailure_StaysFailedB(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	cases := []struct {
		name           string
		spec           string
		evidence       *gateEvidenceSpec
		wantViolations int
	}{
		{
			// Exit-code check: a real red verify.
			name:           "exit_1",
			spec:           testWorkflowSpecRequireVerification,
			evidence:       &gateEvidenceSpec{verifyRuns: []map[string]any{{"command": "scripts/test verify", "exit_code": 1, "outcome": "failed"}}},
			wantViolations: 1,
		},
		{
			// Exit-code check, summary path.
			name: "exit_2_summary",
			spec: testWorkflowSpecRequireVerification,
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "failed", "iterations": 3, "max_iterations": 3},
				verifyRuns:    []map[string]any{{"command": "scripts/test verify", "exit_code": 2, "outcome": "failed"}},
			},
			wantViolations: 1,
		},
		{
			// Sole-violation check: the verify exited 75, but the diff has
			// no test file under tests_added_or_updated — a second, genuine
			// policy violation.
			name:           "exit_75_plus_tests_violation",
			spec:           testWorkflowSpecRequireTestsAndVerification,
			evidence:       &gateEvidenceSpec{verifyRuns: []map[string]any{{"command": "scripts/test verify", "exit_code": 75, "outcome": "failed"}}},
			wantViolations: 2,
		},
		{
			// Exit-code check across EVERY non-superseded failing command:
			// one exit 75 and one real exit 1.
			name: "mixed_75_and_1",
			spec: testWorkflowSpecRequireVerification,
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "failed", "iterations": 1, "max_iterations": 3},
				verifyRuns: []map[string]any{
					{"command": "scripts/test verify", "exit_code": 75, "outcome": "failed"},
					{"command": "scripts/test verify", "exit_code": 1, "outcome": "failed"},
				},
			},
			wantViolations: 1,
		},
		{
			// Zero-failing-command check: a failed summary over a passing
			// command list has nothing that exited 75.
			name: "failed_summary_passing_command",
			spec: testWorkflowSpecRequireVerification,
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "failed", "iterations": 3, "max_iterations": 3},
				verifyRuns:    []map[string]any{{"command": "scripts/test verify", "exit_code": 0, "outcome": "passed"}},
			},
			wantViolations: 1,
		},
		{
			// Outcome check: a skipped gate is not an infrastructure
			// failure, even when its command exited 75.
			name: "skipped_summary_exit_75_command",
			spec: testWorkflowSpecRequireVerification,
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "skipped"},
				verifyRuns:    []map[string]any{{"command": "scripts/test verify", "exit_code": 75, "outcome": "failed"}},
			},
			wantViolations: 1,
		},
		{
			// Nil-signal check: no gate_evidence at all.
			name:           "no_gate_evidence",
			spec:           testWorkflowSpecRequireVerification,
			evidence:       nil,
			wantViolations: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, repo, au := newVerifyTempFailTraceServer(t, tc.spec, changed)
			b := makeTestBundleWithGateEvidence(t, changed, tc.evidence)
			priv, _ := sf.issue(t, repo.runRow.ID)

			w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			pl := decodePolicyPayload(t, au)
			if len(pl.Violations) != tc.wantViolations {
				t.Fatalf("violations = %+v, want %d", pl.Violations, tc.wantViolations)
			}
			if repo.stage.State != run.StageStateFailed {
				t.Fatalf("stage state = %q, want failed", repo.stage.State)
			}
			if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureB {
				t.Fatalf("FailureCategory = %v (reason %v), want B", repo.stage.FailureCategory, repo.stage.FailureReason)
			}
			if repo.stage.FailureReason == nil || *repo.stage.FailureReason != "policy violations on backend re-evaluation" {
				t.Errorf("FailureReason = %v, want the category-B re-evaluation reason", repo.stage.FailureReason)
			}
			if n := countRunTransitionsTo(repo, run.StateFailed); n != 1 {
				t.Errorf("run transitions to failed = %d, want 1", n)
			}
			if _, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{}); !errors.Is(err, run.ErrRetryNotApplicable) {
				t.Errorf("RetryStage on a category-B stage = %v, want ErrRetryNotApplicable", err)
			}
		})
	}
}

// TestVerifyInfraTempFailOnly_StageGuards covers the predicate's stage
// and empty-list guards directly (#5264): a non-implement stage carries no implement
// constraints through the trace handler, so the stage-type check is only
// reachable by calling the predicate. The implement row is the control
// proving the same bundle and violation otherwise reclassify.
func TestVerifyInfraTempFailOnly_StageGuards(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	b := makeTestBundleWithGateEvidence(t, changed, verifyTempFailEvidence())
	sig := verificationSignalFromBundle(b)
	if sig == nil {
		t.Fatal("verificationSignalFromBundle = nil, want the exit-75 signal")
	}
	violations := []policy.Violation{{Constraint: "required_outcomes", Detail: policy.VerificationNotPassedDetail(sig)}}

	for _, tc := range []struct {
		name         string
		stageType    run.StageType
		unknownID    bool
		noViolations bool
		want         bool
	}{
		{name: "implement_control", stageType: run.StageTypeImplement, want: true},
		{name: "review_stage", stageType: run.StageTypeReview, want: false},
		{name: "acceptance_stage", stageType: run.StageTypeAcceptance, want: false},
		{name: "stage_read_error", stageType: run.StageTypeImplement, unknownID: true, want: false},
		// Defense in depth: the switch only reaches the predicate with a
		// non-empty violation list, so an empty one is only reachable here.
		{name: "no_violations", stageType: run.StageTypeImplement, noViolations: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, repo, _ := newPolicyTraceServer(t, changed)
			repo.stage.Type = tc.stageType
			id := repo.stage.ID
			if tc.unknownID {
				id = uuid.New()
			}
			vs := violations
			if tc.noViolations {
				vs = nil
			}
			if got := s.verifyInfraTempFailOnly(context.Background(), id, b, vs); got != tc.want {
				t.Errorf("verifyInfraTempFailOnly = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestShipTrace_VerifyInfraTempFail_ParkBudgetExhaustsToTerminal pins that
// the verify_infra_tempfail category C cannot loop forever (#5264, binding
// condition H3): a stage whose committed-tree verify exits 75 on every
// attempt parks the run InfraFailureParkRetryBudget times, each followed by
// an admitted retry, and the next exit-75 upload fails the run terminal
// with a stage_infra_park_budget_exhausted row. The loop crosses the trace
// handler, the real orchestrator's park budget and run.RetryStage on every
// iteration.
func TestShipTrace_VerifyInfraTempFail_ParkBudgetExhaustsToTerminal(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	s, sf, repo, au := newVerifyTempFailTraceServer(t, testWorkflowSpecRequireVerification, changed)
	b := makeTestBundleWithGateEvidence(t, changed, verifyTempFailEvidence())
	priv, _ := sf.issue(t, repo.runRow.ID)

	for i := 0; i <= run.InfraFailureParkRetryBudget; i++ {
		// The orchestrator's re-dispatch of the retried stage.
		repo.stage.State = run.StageStateDispatched
		w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("attempt %d: status = %d:\n%s", i+1, w.Code, w.Body.String())
		}
		if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureC {
			t.Fatalf("attempt %d: FailureCategory = %v, want C", i+1, repo.stage.FailureCategory)
		}
		if i < run.InfraFailureParkRetryBudget {
			if n := countRunTransitionsTo(repo, run.StateFailed); n != 0 {
				t.Fatalf("attempt %d: run transitions to failed = %d, want 0 (parked)", i+1, n)
			}
			if n := countTraceAuditCategory(au, run.CategoryStageInfraParked); n != i+1 {
				t.Fatalf("attempt %d: %s rows = %d, want %d", i+1, run.CategoryStageInfraParked, n, i+1)
			}
			if _, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{}); err != nil {
				t.Fatalf("attempt %d: RetryStage = %v, want nil", i+1, err)
			}
			continue
		}
		if n := countRunTransitionsTo(repo, run.StateFailed); n != 1 {
			t.Fatalf("attempt %d: run transitions to failed = %d, want 1 (park budget exhausted)", i+1, n)
		}
		if repo.runRow.State != run.StateFailed {
			t.Errorf("run state = %q, want failed", repo.runRow.State)
		}
		if n := countTraceAuditCategory(au, run.CategoryStageInfraParkBudgetExhausted); n != 1 {
			t.Errorf("%s rows = %d, want 1", run.CategoryStageInfraParkBudgetExhausted, n)
		}
		if n := countTraceAuditCategory(au, run.CategoryStageInfraParked); n != run.InfraFailureParkRetryBudget {
			t.Errorf("%s rows = %d, want %d", run.CategoryStageInfraParked, n, run.InfraFailureParkRetryBudget)
		}
	}
}

// noVerdictHead and noVerdictTree are the committed-tree identity the #5812
// no-verdict fixtures declare; noVerdictOtherHead / noVerdictOtherTree name
// a different commit and tree.
const (
	noVerdictHead      = "0123456789abcdef0123456789abcdef01234567"
	noVerdictTree      = "89abcdef0123456789abcdef0123456789abcdef"
	noVerdictOtherHead = "fedcba9876543210fedcba9876543210fedcba98"
	noVerdictOtherTree = "76543210fedcba9876543210fedcba9876543210"
)

// noVerdictRun is a runner-shaped committed-tree verify_run over
// noVerdictHead / noVerdictTree. A non-empty disposition is the runner's
// no_verdict declaration; "" omits the key, as the runner does.
func noVerdictRun(exit int, disposition string) map[string]any {
	r := map[string]any{
		"command":     "scripts/verify-change",
		"exit_code":   exit,
		"outcome":     "failed",
		"head_sha":    noVerdictHead,
		"tree_sha":    noVerdictTree,
		"output_tail": "gate isolation refused: no safe gate runtime",
	}
	if disposition != "" {
		r["no_verdict"] = disposition
	}
	return r
}

// noVerdictEvidence is the runner-shaped gate_evidence of a committed-tree
// verify gate that reached no verdict: a failed verify_summary over one
// terminal run carrying exit and (when non-empty) the no_verdict value.
func noVerdictEvidence(exit int, disposition string) *gateEvidenceSpec {
	return &gateEvidenceSpec{
		verifySummary: map[string]any{"outcome": "failed", "iterations": 1, "max_iterations": 3},
		verifyRuns:    []map[string]any{noVerdictRun(exit, disposition)},
	}
}

// shipNoVerdictTrace ships one no-verdict trace through a server wired with
// the real orchestrator and returns the policy fixture's repo and audit.
func shipNoVerdictTrace(t *testing.T, ev *gateEvidenceSpec) (*policyRunRepo, *auditFake) {
	t.Helper()
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	s, sf, repo, au := newVerifyTempFailTraceServer(t, testWorkflowSpecRequireVerification, changed)
	b := makeTestBundleWithGateEvidence(t, changed, ev)
	priv, _ := sf.issue(t, repo.runRow.ID)
	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	pl := decodePolicyPayload(t, au)
	if pl.Passed || len(pl.Violations) != 1 || pl.Violations[0].Constraint != "required_outcomes" {
		t.Fatalf("policy payload passed=%v violations=%+v, want exactly the one verification_reported violation",
			pl.Passed, pl.Violations)
	}
	return repo, au
}

// assertNoVerdictFailedC asserts the #5812 arm's committed state: the stage
// failed category C with the verify_gate_no_verdict reason naming
// disposition, the run parked (never failed), and run.RetryStage (the seam
// behind fishhawk_retry_stage / POST /v0/stages/{id}/retry) admitting the
// stage back to pending.
func assertNoVerdictFailedC(t *testing.T, repo *policyRunRepo, au *auditFake, disposition string) {
	t.Helper()
	if repo.stage.State != run.StageStateFailed {
		t.Fatalf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureC {
		t.Fatalf("FailureCategory = %v (reason %v), want C (the gate reached no verdict)",
			repo.stage.FailureCategory, derefReason(repo.stage.FailureReason))
	}
	reason := derefReason(repo.stage.FailureReason)
	if reason != verifyGateNoVerdictTraceReason(disposition) ||
		!strings.HasPrefix(reason, "verify_gate_no_verdict:") ||
		!strings.Contains(reason, "runner-declared disposition "+disposition+":") {
		t.Errorf("FailureReason = %q, want verifyGateNoVerdictTraceReason(%q)", reason, disposition)
	}
	// #5807 (ADR-102 A2): only oom_killed names the runner's memory bound and
	// its remedy; every other disposition's reason must not.
	const oomHint = "OOM-killed under the runner's FISHHAWK_GATE_MEMORY bound (ADR-102 A2): raise or unset FISHHAWK_GATE_MEMORY on the runner host before retrying"
	if got, want := strings.Contains(reason, oomHint), disposition == "oom_killed"; got != want {
		t.Errorf("FailureReason names the FISHHAWK_GATE_MEMORY remedy = %v, want %v for disposition %q:\n%s", got, want, disposition, reason)
	}
	if n := countRunTransitionsTo(repo, run.StateFailed); n != 0 {
		t.Errorf("run transitions to failed = %d, want 0 (category-C implement failure parks the run)", n)
	}
	if n := countTraceAuditCategory(au, run.CategoryStageInfraParked); n != 1 {
		t.Errorf("%s rows = %d, want 1", run.CategoryStageInfraParked, n)
	}
	dec, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{})
	if err != nil {
		t.Fatalf("RetryStage on the verify_gate_no_verdict stage = %v, want nil", err)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Errorf("post-retry state = %q, want pending", dec.Stage.State)
	}
}

// assertNoVerdictTwinFailedB asserts the undeclared twin's committed state:
// the genuine category B, the run failed, and retry refused.
func assertNoVerdictTwinFailedB(t *testing.T, repo *policyRunRepo) {
	t.Helper()
	if repo.stage.State != run.StageStateFailed {
		t.Fatalf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureB {
		t.Fatalf("FailureCategory = %v (reason %v), want B (no runner declaration)",
			repo.stage.FailureCategory, derefReason(repo.stage.FailureReason))
	}
	if reason := derefReason(repo.stage.FailureReason); reason != policyViolationsTraceReason {
		t.Errorf("FailureReason = %q, want the category-B re-evaluation reason", reason)
	}
	if n := countRunTransitionsTo(repo, run.StateFailed); n != 1 {
		t.Errorf("run transitions to failed = %d, want 1", n)
	}
	if _, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{}); !errors.Is(err, run.ErrRetryNotApplicable) {
		t.Errorf("RetryStage on a category-B stage = %v, want ErrRetryNotApplicable", err)
	}
}

// TestShipTrace_PolicyReEval_VerifyGateNoVerdict_FailedC_Retryable is the
// #5812 cross-boundary assertion: a real trace upload whose committed-tree
// verify gate declared a runner no_verdict disposition, and whose ONLY
// policy violation is the resulting verification_reported one, crosses the
// bundle extractor, the policy evaluator, the trace switch, run.FailStage,
// the real orchestrator's infra-park decision and run.RetryStage. Each row's
// twin ships the SAME bundle minus no_verdict and stays category B, so the
// declaration alone decides C. Counterfactual vehicle for the trace.go
// switch arm: neutralise it and every row records B.
func TestShipTrace_PolicyReEval_VerifyGateNoVerdict_FailedC_Retryable(t *testing.T) {
	for _, tc := range []struct {
		disposition string
		exit        int
	}{
		{verifyNoVerdictRefused, -1},
		{verifyNoVerdictUnavailable, -1},
		{verifyNoVerdictLaunchFailed, -1},
		{verifyNoVerdictTimedOut, -1},
		{verifyNoVerdictLockContended, 73},
	} {
		t.Run(tc.disposition, func(t *testing.T) {
			repo, au := shipNoVerdictTrace(t, noVerdictEvidence(tc.exit, tc.disposition))
			assertNoVerdictFailedC(t, repo, au, tc.disposition)
		})
		t.Run(tc.disposition+"/undeclared_twin", func(t *testing.T) {
			repo, _ := shipNoVerdictTrace(t, noVerdictEvidence(tc.exit, ""))
			assertNoVerdictTwinFailedB(t, repo)
		})
	}
}

// TestShipTrace_PolicyReEval_VerifyGateNoVerdict_OOMKilled_FailedC pins the
// ADR-102 A2 value the runner's gateOOMKilled produces since #5807: a
// declared oom_killed is a member of the closed set and records C whose
// reason names the FISHHAWK_GATE_MEMORY remedy (assertNoVerdictFailedC); the
// same trace without it records B. The runner-golden twin is
// TestShipTrace_PolicyReEval_VerifyGateOOMKilled_RunnerGolden.
func TestShipTrace_PolicyReEval_VerifyGateNoVerdict_OOMKilled_FailedC(t *testing.T) {
	t.Run("declared", func(t *testing.T) {
		repo, au := shipNoVerdictTrace(t, noVerdictEvidence(-1, verifyNoVerdictOOMKilled))
		assertNoVerdictFailedC(t, repo, au, "oom_killed")
	})
	t.Run("undeclared_twin", func(t *testing.T) {
		repo, _ := shipNoVerdictTrace(t, noVerdictEvidence(-1, ""))
		assertNoVerdictTwinFailedB(t, repo)
	})
}

// TestVerifyGateNoVerdictOnly_Refusals is the predicate's fail-closed table
// (#5812, binding condition C1). Each false row isolates ONE check: with
// that check deleted the row's bundle otherwise satisfies every other
// check, so the row flips to true. The true rows pin what the guard must
// NOT refuse (an executed red on another commit and tree, an exit-75
// no-verdict on the same head, empty trees that must not match).
func TestVerifyGateNoVerdictOnly_Refusals(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	withRun := func(r map[string]any, kv ...any) map[string]any {
		out := map[string]any{}
		for k, v := range r {
			out[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			k := kv[i].(string)
			if kv[i+1] == nil {
				delete(out, k)
				continue
			}
			out[k] = kv[i+1]
		}
		return out
	}
	declared := noVerdictRun(-1, verifyNoVerdictRefused)
	failedSummary := map[string]any{"outcome": "failed", "iterations": 2, "max_iterations": 3}
	for _, tc := range []struct {
		name           string
		evidence       *gateEvidenceSpec
		stageType      run.StageType
		unknownStage   bool
		extraViolation bool
		noViolations   bool
		want           bool
	}{
		{name: "declared_control", evidence: noVerdictEvidence(-1, verifyNoVerdictRefused), want: true},
		// Closed-set check: no declaration.
		{name: "undeclared_exit_minus_1", evidence: noVerdictEvidence(-1, ""), want: false},
		// Closed-set check: a value outside the vocabulary. (The executed-red
		// guard also refuses it: an unknown value counts as an executed red
		// on its own head.)
		{name: "unknown_value", evidence: noVerdictEvidence(-1, "bogus"), want: false},
		// Closed-set check, isolated for an unknown value: on a run that did
		// not fail (`skipped`) the executed-red guard does not apply, so only
		// the closed-set membership check refuses "bogus".
		{name: "unknown_value_skipped_terminal", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns:    []map[string]any{withRun(declared, "outcome", "skipped", "no_verdict", "bogus")},
		}, want: false},
		// Closed-set check, isolated: an undeclared terminal exit 75 is not an
		// executed red, so only the closed-set check refuses it here (the
		// verify_infra_tempfail arm owns that signature).
		{name: "undeclared_exit_75_terminal", evidence: noVerdictEvidence(75, ""), want: false},
		// C5: a never-executed `skipped` gate declares nothing and stays B
		// (#5833).
		{name: "undeclared_skipped_terminal", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns:    []map[string]any{withRun(declared, "outcome", "skipped", "no_verdict", nil)},
		}, want: false},
		// Empty-head check.
		{name: "empty_head_sha", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns:    []map[string]any{withRun(declared, "head_sha", "")},
		}, want: false},
		// Zero-declared check: a failed summary over a passing run.
		{name: "failed_summary_no_failing_run", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns:    []map[string]any{withRun(declared, "exit_code", 0, "outcome", "passed", "no_verdict", nil)},
		}, want: false},
		// Executed-red guard, head match: a superseded real red on the SAME
		// head. It records no tree_sha, so only the head match can refuse it.
		{name: "superseded_executed_red_same_head", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "exit_code", 1, "no_verdict", nil, "superseded", true, "tree_sha", nil),
				declared,
			},
		}, want: false},
		// Executed-red guard, tree match (C1): the same tree judged red under
		// a different head.
		{name: "superseded_executed_red_same_tree_other_head", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "exit_code", 1, "no_verdict", nil, "superseded", true, "head_sha", noVerdictOtherHead),
				declared,
			},
		}, want: false},
		// Executed-red guard, unknown value (C1): a superseded run on the
		// same head whose no_verdict is outside the closed set fails closed.
		{name: "superseded_unknown_value_same_head", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "no_verdict", "bogus", "superseded", true),
				declared,
			},
		}, want: false},
		// Closed-set check on the terminal run: a declared superseded run
		// does not cover an undeclared failing terminal run.
		{name: "declared_superseded_undeclared_terminal", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "superseded", true),
				withRun(declared, "exit_code", 1, "no_verdict", nil),
			},
		}, want: false},
		// Sole-violation check.
		{name: "second_violation_forbidden_paths", evidence: noVerdictEvidence(-1, verifyNoVerdictRefused), extraViolation: true, want: false},
		// Defense in depth: the switch only reaches the predicate with a
		// non-empty violation list.
		{name: "no_violations", evidence: noVerdictEvidence(-1, verifyNoVerdictRefused), noViolations: true, want: false},
		// Stage guards.
		{name: "plan_stage", evidence: noVerdictEvidence(-1, verifyNoVerdictRefused), stageType: run.StageTypePlan, want: false},
		{name: "stage_read_error", evidence: noVerdictEvidence(-1, verifyNoVerdictRefused), unknownStage: true, want: false},
		// Outcome check: a passed signal (a passed summary over a declared
		// run) is not a failed gate.
		{name: "passed_signal", evidence: &gateEvidenceSpec{
			verifySummary: map[string]any{"outcome": "passed", "iterations": 1, "max_iterations": 3},
			verifyRuns:    []map[string]any{declared},
		}, want: false},
		// The guard is commit-scoped: a real red on a different head AND a
		// different tree was a different change, superseded by the fix.
		{name: "executed_red_other_head_other_tree", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "exit_code", 1, "no_verdict", nil, "superseded", true,
					"head_sha", noVerdictOtherHead, "tree_sha", noVerdictOtherTree),
				declared,
			},
		}, want: true},
		// Empty trees never match: a real red on another head where both
		// runs carry no tree_sha.
		{name: "executed_red_other_head_both_trees_empty", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "exit_code", 1, "no_verdict", nil, "superseded", true,
					"head_sha", noVerdictOtherHead, "tree_sha", nil),
				withRun(declared, "tree_sha", nil),
			},
		}, want: true},
		// Only a FAILED run is an executed red: a superseded never-executed
		// `skipped` run on the same head judged nothing.
		{name: "superseded_skipped_same_head", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "outcome", "skipped", "no_verdict", nil, "superseded", true),
				declared,
			},
		}, want: true},
		// Exit 75 is itself no-verdict (ADR-102 exit-code contract), so a
		// superseded undeclared exit 75 on the same head is not an executed
		// red.
		{name: "superseded_exit_75_same_head", evidence: &gateEvidenceSpec{
			verifySummary: failedSummary,
			verifyRuns: []map[string]any{
				withRun(declared, "exit_code", 75, "no_verdict", nil, "superseded", true),
				declared,
			},
		}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, repo, _ := newPolicyTraceServer(t, changed)
			if tc.stageType != "" {
				repo.stage.Type = tc.stageType
			}
			b := makeTestBundleWithGateEvidence(t, changed, tc.evidence)
			sig := verificationSignalFromBundle(b)
			if sig == nil {
				t.Fatal("fixture: verificationSignalFromBundle = nil, want a signal")
			}
			var vs []policy.Violation
			if !tc.noViolations {
				vs = append(vs, policy.Violation{Constraint: "required_outcomes", Detail: policy.VerificationNotPassedDetail(sig)})
			}
			if tc.extraViolation {
				vs = append(vs, policy.Violation{Constraint: "forbidden_paths", Detail: "infra/terraform.tf matches infra/**"})
			}
			id := repo.stage.ID
			if tc.unknownStage {
				id = uuid.New()
			}
			if got := s.verifyGateNoVerdictOnly(context.Background(), id, b, vs); got != tc.want {
				t.Errorf("verifyGateNoVerdictOnly = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDeclaredVerifyNoVerdict pins the reason's value source: the LAST
// non-superseded non-passing run's closed-set value, never an unknown one.
func TestDeclaredVerifyNoVerdict(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	for _, tc := range []struct {
		name string
		runs []map[string]any
		want string
	}{
		{"terminal", []map[string]any{noVerdictRun(-1, verifyNoVerdictRefused)}, "refused"},
		{"last wins", []map[string]any{noVerdictRun(-1, verifyNoVerdictRefused), noVerdictRun(73, verifyNoVerdictLockContended)}, "lock_contended"},
		{"unknown renders nothing", []map[string]any{noVerdictRun(-1, "refused; rm -rf /")}, ""},
		{"undeclared", []map[string]any{noVerdictRun(-1, "")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := makeTestBundleWithGateEvidence(t, changed, &gateEvidenceSpec{verifyRuns: tc.runs})
			if got := declaredVerifyNoVerdict(b); got != tc.want {
				t.Errorf("declaredVerifyNoVerdict = %q, want %q", got, tc.want)
			}
		})
	}
	if got := declaredVerifyNoVerdict([]byte("not gzip")); got != "" {
		t.Errorf("declaredVerifyNoVerdict(unreadable) = %q, want \"\"", got)
	}
}

// TestVerifyNoVerdictValues_MatchSharedWireGolden pins trace.go's mirror of
// the runner's no_verdict vocabulary to the shared golden the runner's
// TestNoVerdictValues_MatchSharedWireGolden reads (#5812): the closed set
// equals the golden's values exactly.
func TestVerifyNoVerdictValues_MatchSharedWireGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "verify_no_verdict_values.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Values []string `json:"values"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{}{}
	for _, v := range g.Values {
		want[v] = struct{}{}
	}
	if len(want) != len(g.Values) || len(want) == 0 {
		t.Fatalf("golden values %q are empty or carry duplicates", g.Values)
	}
	if !reflect.DeepEqual(verifyNoVerdictDispositions, want) {
		t.Errorf("verifyNoVerdictDispositions = %v, want the golden's values %v", verifyNoVerdictDispositions, want)
	}
}

// readWireGolden reads a shared testdata/wire golden, trimmed of its trailing
// newline, so its bytes can be spliced verbatim into a bundle payload.
func readWireGolden(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", name))
	if err != nil {
		t.Fatalf("read shared golden %s: %v", name, err)
	}
	return bytes.TrimSpace(raw)
}

// oomGoldenGateEvidence is the fix-loop shape over the runner's #5807 golden:
// gate_evidence whose verify_runs are an earlier executed red (marked
// superseded, as composeGateEvidence marks every run but the last) followed
// by the golden testdata/wire/gate_verify_run_oom_killed.json bytes VERBATIM
// as the deciding run, under a failed verify_summary.
func oomGoldenGateEvidence(t *testing.T, golden []byte, earlierRed map[string]any) *gateEvidenceSpec {
	t.Helper()
	red, err := json.Marshal(earlierRed)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"verify_runs":[` + string(red) + `,` + string(golden) +
		`],"verify_summary":{"outcome":"failed","iterations":2,"max_iterations":3}}`
	return &gateEvidenceSpec{rawPayload: json.RawMessage(payload)}
}

// TestShipTrace_PolicyReEval_VerifyGateOOMKilled_RunnerGolden is the #5807
// (ADR-102 A2) CROSS-BOUNDARY test over the RUNNER's bytes. The runner's
// TestVerifyRunEvidence_OOMKilled_MatchesSharedWireGolden proves
// composeGateEvidence emits testdata/wire/gate_verify_run_oom_killed.json
// for an OOM-attested committed-tree verify (no_verdict oom_killed); here
// those bytes, as the LAST verify_run after a superseded executed red on a
// different head and tree, cross the real trace handler: bundle extract,
// policy evaluation under a verification_reported workflow, the trace
// switch, run.FailStage, the real orchestrator's infra park and
// run.RetryStage (the seam behind fishhawk_retry_stage). The stage records
// category C verify_gate_no_verdict: naming oom_killed and the
// FISHHAWK_GATE_MEMORY remedy, and the 202 reports trace_rejected. Twins:
// the same golden with no_verdict removed records B; an executed red on the
// SAME head, or on the same tree under another head, records B (#5812's
// guard intact, ADR-102 A2.6, approval condition C1: an OOM-attested #2645
// infra-absorb re-run of an executed-red commit keeps stage-row B even
// though the runner reports C).
func TestShipTrace_PolicyReEval_VerifyGateOOMKilled_RunnerGolden(t *testing.T) {
	golden := readWireGolden(t, "gate_verify_run_oom_killed.json")
	var g struct {
		HeadSHA   string `json:"head_sha"`
		TreeSHA   string `json:"tree_sha"`
		NoVerdict string `json:"no_verdict"`
		Outcome   string `json:"outcome"`
	}
	if err := json.Unmarshal(golden, &g); err != nil {
		t.Fatalf("golden is not JSON: %v", err)
	}
	// The twins below key on these: the golden must sit on the fixture's
	// head and tree and declare oom_killed on a failed run.
	if g.HeadSHA != noVerdictHead || g.TreeSHA != noVerdictTree || g.NoVerdict != "oom_killed" || g.Outcome != "failed" {
		t.Fatalf("golden = %+v, want head %s, tree %s, failed, no_verdict oom_killed", g, noVerdictHead, noVerdictTree)
	}
	red := func(head, tree string) map[string]any {
		r := map[string]any{
			"command": "scripts/verify-change", "exit_code": 1, "outcome": "failed", "superseded": true,
			"head_sha": head, "output_tail": "--- FAIL: TestRed (0.01s)\nFAIL\n",
		}
		if tree != "" {
			r["tree_sha"] = tree
		}
		return r
	}
	ship := func(t *testing.T, ev *gateEvidenceSpec) (*policyRunRepo, *auditFake, traceUploadResponse) {
		t.Helper()
		changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
		s, sf, repo, au := newVerifyTempFailTraceServer(t, testWorkflowSpecRequireVerification, changed)
		b := makeTestBundleWithGateEvidence(t, changed, ev)
		priv, _ := sf.issue(t, repo.runRow.ID)
		w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		pl := decodePolicyPayload(t, au)
		if pl.Passed || len(pl.Violations) != 1 || pl.Violations[0].Constraint != "required_outcomes" {
			t.Fatalf("policy payload passed=%v violations=%+v, want exactly the one verification_reported violation",
				pl.Passed, pl.Violations)
		}
		resp, _ := decodeTraceAccepted(t, w.Body.Bytes())
		return repo, au, resp
	}

	t.Run("oom_killed_after_red_on_other_commit", func(t *testing.T) {
		repo, au, resp := ship(t, oomGoldenGateEvidence(t, golden, red(noVerdictOtherHead, noVerdictOtherTree)))
		if resp.StageState != string(run.StageStateFailed) || resp.StageFailureKind != traceFailureKindTraceRejected {
			t.Errorf("202 stage_state/stage_failure_kind = %q/%q, want failed/trace_rejected", resp.StageState, resp.StageFailureKind)
		}
		reason := derefReason(repo.stage.FailureReason)
		if !strings.HasPrefix(reason, "verify_gate_no_verdict:") ||
			!strings.Contains(reason, "runner-declared disposition oom_killed:") ||
			!strings.Contains(reason, "FISHHAWK_GATE_MEMORY") {
			t.Errorf("FailureReason = %q, want verify_gate_no_verdict: naming oom_killed and FISHHAWK_GATE_MEMORY", reason)
		}
		assertNoVerdictFailedC(t, repo, au, "oom_killed")
	})
	t.Run("undeclared_twin", func(t *testing.T) {
		undeclared := bytes.Replace(golden, []byte(`,"no_verdict":"oom_killed"`), nil, 1)
		if bytes.Equal(undeclared, golden) || bytes.Contains(undeclared, []byte("no_verdict")) {
			t.Fatal("fixture: could not strip no_verdict from the golden")
		}
		repo, _, _ := ship(t, oomGoldenGateEvidence(t, undeclared, red(noVerdictOtherHead, noVerdictOtherTree)))
		assertNoVerdictTwinFailedB(t, repo)
	})
	// C1 / A2.6: the OOM-attested re-run shares its head with an executed
	// red (no tree recorded on the red, so only the head match can refuse).
	t.Run("executed_red_same_head_stays_B", func(t *testing.T) {
		repo, _, _ := ship(t, oomGoldenGateEvidence(t, golden, red(noVerdictHead, "")))
		assertNoVerdictTwinFailedB(t, repo)
	})
	// C1 / A2.6: the same tree judged red under another head.
	t.Run("executed_red_same_tree_stays_B", func(t *testing.T) {
		repo, _, _ := ship(t, oomGoldenGateEvidence(t, golden, red(noVerdictOtherHead, noVerdictTree)))
		assertNoVerdictTwinFailedB(t, repo)
	})
}

// diffCoverageGateEvidence is runner-shaped gate_evidence carrying dcRecord
// (raw JSON, nil for no diff-coverage record) VERBATIM as diff_coverage,
// beside a committed-tree verify whose outcome is verifyOutcome ("passed",
// "failed", or "" for no verify evidence at all).
func diffCoverageGateEvidence(t *testing.T, dcRecord []byte, verifyOutcome string) *gateEvidenceSpec {
	t.Helper()
	parts := []string{}
	if dcRecord != nil {
		parts = append(parts, `"diff_coverage":`+string(dcRecord))
	}
	switch verifyOutcome {
	case "passed":
		parts = append(parts,
			`"verify_runs":[{"command":"scripts/verify-change","exit_code":0,"outcome":"passed","head_sha":"`+noVerdictHead+`"}]`,
			`"verify_summary":{"outcome":"passed","iterations":1,"max_iterations":3}`)
	case "failed":
		parts = append(parts,
			`"verify_runs":[{"command":"scripts/verify-change","exit_code":1,"outcome":"failed","head_sha":"`+noVerdictHead+`","output_tail":"--- FAIL: TestRed"}]`,
			`"verify_summary":{"outcome":"failed","iterations":3,"max_iterations":3}`)
	case "":
	default:
		t.Fatalf("fixture: unknown verify outcome %q", verifyOutcome)
	}
	return &gateEvidenceSpec{rawPayload: json.RawMessage("{" + strings.Join(parts, ",") + "}")}
}

// notMeasuredAsFailed is the not_measured golden re-labelled outcome failed:
// the record a runner without the #5807 arm would have shipped.
func notMeasuredAsFailed(t *testing.T, golden []byte) []byte {
	t.Helper()
	out := bytes.Replace(golden, []byte(`"outcome":"not_measured"`), []byte(`"outcome":"failed"`), 1)
	if bytes.Equal(out, golden) {
		t.Fatal("fixture: golden carries no not_measured outcome")
	}
	return out
}

// TestShipTrace_PolicyReEval_DiffCoverageNotMeasured_FailedC is the #5807
// (ADR-102 A2) diff-coverage cross-boundary test: the runner's shared golden
// testdata/wire/diff_coverage_not_measured_evidence.json (which the runner's
// TestDiffCoverageEvidence_NotMeasured_MatchesSharedWireGolden pins) rides
// the bundle VERBATIM as the diff-coverage record under a diff_coverage
// workflow, beside a passed verify. It crosses the bundle extractor,
// diffCoverageSignalFromBundle, the policy evaluator (still fail-closed: the
// policy_evaluated row lists the diff_coverage violation), the trace switch,
// run.FailStage, the real orchestrator's infra park and run.RetryStage. The
// stage records category C with the diff_coverage_not_measured: reason and
// the 202 reports trace_rejected. Twins stay B: the same record with outcome
// failed, and the not_measured record beside a FAILED verify (the
// verification-failed refusal, which this workflow does not otherwise
// surface because it declares no verification_reported outcome).
func TestShipTrace_PolicyReEval_DiffCoverageNotMeasured_FailedC(t *testing.T) {
	golden := readWireGolden(t, "diff_coverage_not_measured_evidence.json")
	ship := func(t *testing.T, ev *gateEvidenceSpec) (*policyRunRepo, *auditFake, traceUploadResponse) {
		t.Helper()
		changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
		s, sf, repo, au := newVerifyTempFailTraceServer(t, testWorkflowSpecRequireDiffCoverage, changed)
		b := makeTestBundleWithGateEvidence(t, changed, ev)
		priv, _ := sf.issue(t, repo.runRow.ID)
		w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		pl := decodePolicyPayload(t, au)
		if pl.Passed || len(pl.Violations) != 1 || pl.Violations[0].Constraint != "diff_coverage" {
			t.Fatalf("policy payload passed=%v violations=%+v, want exactly the one diff_coverage violation (fail-closed)",
				pl.Passed, pl.Violations)
		}
		resp, _ := decodeTraceAccepted(t, w.Body.Bytes())
		return repo, au, resp
	}

	t.Run("not_measured", func(t *testing.T) {
		repo, au, resp := ship(t, diffCoverageGateEvidence(t, golden, "passed"))
		pl := decodePolicyPayload(t, au)
		if pl.Applied.DiffCoverageSignal == nil || pl.Applied.DiffCoverageSignal.Outcome != "not_measured" {
			t.Fatalf("Applied.DiffCoverageSignal = %+v, want outcome not_measured", pl.Applied.DiffCoverageSignal)
		}
		if repo.stage.State != run.StageStateFailed {
			t.Fatalf("stage state = %q, want failed", repo.stage.State)
		}
		if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureC {
			t.Fatalf("FailureCategory = %v (reason %v), want C (coverage was never measured)",
				repo.stage.FailureCategory, derefReason(repo.stage.FailureReason))
		}
		reason := derefReason(repo.stage.FailureReason)
		if reason != diffCoverageNotMeasuredTraceReason || !strings.HasPrefix(reason, "diff_coverage_not_measured:") ||
			!strings.Contains(reason, "FISHHAWK_GATE_MEMORY") {
			t.Errorf("FailureReason = %q, want diffCoverageNotMeasuredTraceReason", reason)
		}
		if strings.Contains(reason, "512m") {
			t.Errorf("FailureReason = %q carries runner free text; the stored reason must be the constant", reason)
		}
		if resp.StageState != string(run.StageStateFailed) || resp.StageFailureKind != traceFailureKindTraceRejected {
			t.Errorf("202 stage_state/stage_failure_kind = %q/%q, want failed/trace_rejected", resp.StageState, resp.StageFailureKind)
		}
		if n := countRunTransitionsTo(repo, run.StateFailed); n != 0 {
			t.Errorf("run transitions to failed = %d, want 0 (category-C implement failure parks the run)", n)
		}
		if n := countTraceAuditCategory(au, run.CategoryStageInfraParked); n != 1 {
			t.Errorf("%s rows = %d, want 1", run.CategoryStageInfraParked, n)
		}
		dec, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{})
		if err != nil {
			t.Fatalf("RetryStage on the diff_coverage_not_measured stage = %v, want nil", err)
		}
		if dec.Stage.State != run.StageStatePending {
			t.Errorf("post-retry state = %q, want pending", dec.Stage.State)
		}
	})
	t.Run("outcome_failed_twin_stays_B", func(t *testing.T) {
		repo, _, _ := ship(t, diffCoverageGateEvidence(t, notMeasuredAsFailed(t, golden), "passed"))
		assertNoVerdictTwinFailedB(t, repo)
	})
	t.Run("verification_failed_stays_B", func(t *testing.T) {
		repo, _, _ := ship(t, diffCoverageGateEvidence(t, golden, "failed"))
		assertNoVerdictTwinFailedB(t, repo)
	})
}

// TestDiffCoverageNotMeasuredOnly_Refusals is the #5807 predicate's
// fail-closed table. Each false row isolates ONE check: the rest of its
// bundle and violations satisfy every other check, so deleting that check
// flips the row to true. The verification_failed row passes only the
// diff_coverage violation, so the verification-signal guard alone refuses
// it (approval constraint item 3: not masked by the Constraint check).
func TestDiffCoverageNotMeasuredOnly_Refusals(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	golden := readWireGolden(t, "diff_coverage_not_measured_evidence.json")
	measured := []byte(`{"outcome":"measured","command":"make coverage","exit_code":0,"report_path":"coverage.lcov","base_ref":"main","new_lines":10,"covered_new_lines":1,"percent":10}`)
	dcViolation := policy.Violation{Constraint: "diff_coverage", Detail: "diff-coverage outcome \"not_measured\", want \"measured\""}
	for _, tc := range []struct {
		name          string
		dcRecord      []byte
		verifyOutcome string
		violations    []policy.Violation
		stageType     run.StageType
		unknownStage  bool
		want          bool
	}{
		{name: "control", dcRecord: golden, verifyOutcome: "passed", violations: []policy.Violation{dcViolation}, want: true},
		// A nil verification signal is not failed.
		{name: "no_verification_signal", dcRecord: golden, verifyOutcome: "", violations: []policy.Violation{dcViolation}, want: true},
		// (1) Outcome check: a failed measurement is a genuine B.
		{name: "outcome_failed", dcRecord: notMeasuredAsFailed(t, golden), verifyOutcome: "passed", violations: []policy.Violation{dcViolation}, want: false},
		// (1) Outcome check: a measured shortfall is a genuine B.
		{name: "outcome_measured", dcRecord: measured, verifyOutcome: "passed", violations: []policy.Violation{dcViolation}, want: false},
		// (2) Nil-signal check: no diff-coverage record at all.
		{name: "no_diff_coverage_record", dcRecord: nil, verifyOutcome: "passed", violations: []policy.Violation{dcViolation}, want: false},
		// (3) Constraint check: a second violation of another constraint.
		{name: "second_violation_required_outcomes", dcRecord: golden, verifyOutcome: "passed", violations: []policy.Violation{
			dcViolation, {Constraint: "required_outcomes", Detail: "no test files added or updated"},
		}, want: false},
		// (4) Verification guard, isolated: the only violation is the
		// diff_coverage one, so only the failed-verification check refuses.
		{name: "verification_failed", dcRecord: golden, verifyOutcome: "failed", violations: []policy.Violation{dcViolation}, want: false},
		// (5) Stage guards.
		{name: "plan_stage", dcRecord: golden, verifyOutcome: "passed", violations: []policy.Violation{dcViolation}, stageType: run.StageTypePlan, want: false},
		{name: "stage_read_error", dcRecord: golden, verifyOutcome: "passed", violations: []policy.Violation{dcViolation}, unknownStage: true, want: false},
		// (6) Zero violations (defense in depth: the switch reaches the
		// predicate only with a non-empty list).
		{name: "no_violations", dcRecord: golden, verifyOutcome: "passed", violations: nil, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, repo, _ := newPolicyTraceServer(t, changed)
			if tc.stageType != "" {
				repo.stage.Type = tc.stageType
			}
			b := makeTestBundleWithGateEvidence(t, changed, diffCoverageGateEvidence(t, tc.dcRecord, tc.verifyOutcome))
			id := repo.stage.ID
			if tc.unknownStage {
				id = uuid.New()
			}
			if got := s.diffCoverageNotMeasuredOnly(context.Background(), id, b, tc.violations); got != tc.want {
				t.Errorf("diffCoverageNotMeasuredOnly = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestShipTrace_PolicyReEval_NoDiffEvent_EmitsSkippedAndAdvances(t *testing.T) {
	// Older-runner case (or stage that doesn't produce a diff): no
	// git_diff event in the bundle. The trace handler emits a
	// policy_evaluated audit entry with `skip_reason =
	// no_diff_in_bundle` (#283 — was previously rendered as a
	// generic pass via #247; #283 made the skip reason structured
	// so the SPA can render it precisely).
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	bundle := makeTestBundle(t, nil) // no files = no git_diff event
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundle, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	if repo.stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
	}
	au.mu.Lock()
	defer au.mu.Unlock()
	var policyEntry *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "policy_evaluated" {
			policyEntry = &au.appended[i]
			break
		}
	}
	if policyEntry == nil {
		t.Fatalf("expected policy_evaluated audit entry; got %v", categoryNames(au.appended))
	}
	if !strings.Contains(string(policyEntry.Payload), `"skip_reason":"no_diff_in_bundle"`) {
		t.Errorf("payload missing skip_reason=no_diff_in_bundle:\n%s", policyEntry.Payload)
	}
}

func TestShipTrace_PolicyReEval_NoCachedSpec_EmitsSkippedAndProceedsToAwaitingApproval(t *testing.T) {
	// Legacy run row (pre-#283 migration) has no cached spec bytes.
	// The trace handler must emit a `policy_evaluated` audit entry
	// with `skip_reason = spec_unavailable` instead of leaving the
	// SPA's <PolicySection> stuck on "pending" (the bug #283 fixed).
	// Pre-#283 this code path tried to refetch the spec from GitHub
	// using `runRow.WorkflowSHA` as the contents-API ref — but the
	// SHA was a blob SHA, not a commit ref, so GitHub returned 404
	// for every call.
	clean := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	s, sf, repo, au := newPolicyTraceServer(t, clean)
	repo.runRow.WorkflowSpec = nil // simulate legacy row
	bundleBytes := makeTestBundle(t, clean)
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	// Best-effort: a missing cache shouldn't black-hole the stage.
	if repo.stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
	}
	// The audit row STILL lands, with the skip_reason populated so
	// the SPA can render the reason instead of "pending."
	au.mu.Lock()
	defer au.mu.Unlock()
	var policyEntry *audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == "policy_evaluated" {
			policyEntry = &au.appended[i]
			break
		}
	}
	if policyEntry == nil {
		t.Fatalf("expected a policy_evaluated audit entry with skip_reason; got categories %v",
			categoryNames(au.appended))
	}
	if !strings.Contains(string(policyEntry.Payload), `"skip_reason":"spec_unavailable"`) {
		t.Errorf("payload missing skip_reason=spec_unavailable:\n%s", policyEntry.Payload)
	}
}

// E8.5 (#163): a bundle whose manifest carries `agent_failed: true`
// flips the stage to failed-A — bypassing both the policy
// re-evaluation and the awaiting_approval advance.
func TestShipTrace_AgentFailed_TransitionsToFailedA(t *testing.T) {
	s, sf, repo, _ := newPolicyTraceServer(t, nil)
	bundleBytes := makeTestBundleAgentFailed(t, "agent process exited 137 (OOM)")
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	if repo.stage.State != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureA {
		t.Errorf("FailureCategory = %v, want A", repo.stage.FailureCategory)
	}
	if repo.stage.FailureReason == nil || *repo.stage.FailureReason != "agent process exited 137 (OOM)" {
		t.Errorf("FailureReason = %v", repo.stage.FailureReason)
	}
}

func TestShipTrace_AgentFailedNoReason_StampsFallbackString(t *testing.T) {
	s, sf, repo, _ := newPolicyTraceServer(t, nil)
	bundleBytes := makeTestBundleAgentFailed(t, "") // no reason supplied
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	if repo.stage.FailureReason == nil || *repo.stage.FailureReason == "" {
		t.Errorf("FailureReason should fall back to a non-empty string when reason is omitted")
	}
}

// makeTestBundleAgentFailed builds a *.jsonl.gz with a manifest
// stamped with agent_failed=true (E8.5). No git_diff event — when
// the agent fails, no plan exists to evaluate.
func makeTestBundleAgentFailed(t *testing.T, reason string) []byte {
	t.Helper()
	manifestPayload := map[string]any{
		"bundle_schema": "v1",
		"agent_failed":  true,
	}
	if reason != "" {
		manifestPayload["agent_failure_reason"] = reason
	}
	mp, _ := json.Marshal(manifestPayload)
	manifestLine, _ := json.Marshal(map[string]any{
		"seq": 1, "kind": "manifest", "data": json.RawMessage(mp),
	})
	var raw bytes.Buffer
	raw.Write(manifestLine)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()
	return gz.Bytes()
}

func TestMergeConstraints(t *testing.T) {
	in := []spec.Constraint{
		{ForbiddenPaths: []string{"infra/**"}},
		{MaxFilesChanged: 10},
		{ForbiddenPaths: []string{".github/**"}},
		{AllowedPaths: []string{"backend/**"}},
		{RequiredOutcomes: []string{"tests_added_or_updated"}},
		{MaxFilesChanged: 5}, // more restrictive — wins
	}
	got := mergeConstraints(in)
	if len(got.ForbiddenPaths) != 2 {
		t.Errorf("ForbiddenPaths = %v, want 2 entries", got.ForbiddenPaths)
	}
	if len(got.AllowedPaths) != 1 {
		t.Errorf("AllowedPaths = %v", got.AllowedPaths)
	}
	if got.MaxFilesChanged != 5 {
		t.Errorf("MaxFilesChanged = %d, want 5 (most restrictive)", got.MaxFilesChanged)
	}
	if len(got.RequiredOutcomes) != 1 {
		t.Errorf("RequiredOutcomes = %v", got.RequiredOutcomes)
	}
}

func TestIsEmptyConstraints(t *testing.T) {
	if !isEmptyConstraints(policy.Constraints{}) {
		t.Error("empty Constraints should be empty")
	}
	if isEmptyConstraints(policy.Constraints{MaxFilesChanged: 1}) {
		t.Error("non-empty Constraints flagged as empty")
	}
	if isEmptyConstraints(policy.Constraints{AgentInstructionPaths: &policy.AgentInstructionPathsConfig{}}) {
		t.Error("a Constraints carrying only the enforced agent_instruction_paths built-in flagged as empty")
	}
}

// categoryNames is a tiny helper for error messages: list the
// audit categories that landed on the fake so the assertion can
// say "got [x, y, z]" without a manual loop in each test.
func categoryNames(entries []audit.ChainAppendParams) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Category)
	}
	return out
}

// GetRunAccountID satisfies the REQUIRED run.AccountGetter portion of
// run.Repository (E44.11 / #2074). Untenanted: this fake's runs carry no
// tenant account, matching its pre-promotion effective behavior.
func (*policyRunRepo) GetRunAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", nil
}

// decodePolicyPayload returns the first appended policy_evaluated
// audit payload, decoded. Fails the test when none was written.
func decodePolicyPayload(t *testing.T, au *auditFake) policy.EvaluationPayload {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	for i := range au.appended {
		if au.appended[i].Category != "policy_evaluated" {
			continue
		}
		var pl policy.EvaluationPayload
		if err := json.Unmarshal(au.appended[i].Payload, &pl); err != nil {
			t.Fatalf("decode policy_evaluated payload: %v", err)
		}
		return pl
	}
	t.Fatalf("expected policy_evaluated audit entry; got %v", categoryNames(au.appended))
	return policy.EvaluationPayload{}
}

// TestShipTrace_PolicyReEval_VerificationReported is the CROSS-BOUNDARY
// end-to-end assertion for #1886 / ADR-059: it drives a real trace
// upload carrying a runner-shaped `gate_evidence` event through the
// bundle extractor, the signal derivation in trace.go, and the policy
// evaluator, and asserts the emitted `policy_evaluated` audit payload.
// scope.files for this change spans all four layers, so THIS test —
// not the per-layer units — is what fails if the gate_evidence field
// names drift between the runner and the backend.
func TestShipTrace_PolicyReEval_VerificationReported(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}

	cases := []struct {
		name            string
		evidence        *gateEvidenceSpec
		wantPassed      bool
		wantOutcome     string // expected applied_constraints.verification.outcome ("" = nil signal)
		wantViolationIs string
		wantState       run.StageState
	}{
		{
			name: "verify_summary passed satisfies",
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "passed", "iterations": 1, "max_iterations": 3},
				verifyRuns: []map[string]any{
					{"command": "scripts/test verify", "exit_code": 0, "outcome": "passed"},
				},
			},
			wantPassed:  true,
			wantOutcome: "passed",
			wantState:   run.StageStateAwaitingApproval,
		},
		{
			name: "verify_summary failed violates",
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "failed", "iterations": 3, "max_iterations": 3},
				verifyRuns: []map[string]any{
					{"command": "scripts/test verify", "exit_code": 1, "outcome": "failed"},
				},
			},
			wantPassed:      false,
			wantOutcome:     "failed",
			wantViolationIs: "scripts/test verify",
			wantState:       run.StageStateFailed,
		},
		{
			// A skipped verify gate is not a passed gate.
			name: "verify_summary skipped violates",
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "skipped"},
			},
			wantPassed:      false,
			wantOutcome:     "skipped",
			wantViolationIs: `"skipped"`,
			wantState:       run.StageStateFailed,
		},
		{
			// Superseded case (#1205): the verify-fix loop's first
			// iteration FAILED and was absorbed, the terminal run
			// passed, and no summary was emitted. The last
			// non-superseded run is authoritative → satisfied.
			name: "superseded failing run then passing terminal run satisfies",
			evidence: &gateEvidenceSpec{
				verifyRuns: []map[string]any{
					{"command": "scripts/test verify", "exit_code": 1, "outcome": "failed", "superseded": true},
					{"command": "scripts/test verify", "exit_code": 0, "outcome": "passed"},
				},
			},
			wantPassed:  true,
			wantOutcome: "passed",
			wantState:   run.StageStateAwaitingApproval,
		},
		{
			// No summary, single-shot committed gate that failed.
			name: "last verify_run failed violates",
			evidence: &gateEvidenceSpec{
				verifyRuns: []map[string]any{
					{"command": "scripts/test verify", "exit_code": 2, "outcome": "failed"},
				},
			},
			wantPassed:      false,
			wantOutcome:     "failed",
			wantViolationIs: "scripts/test verify",
			wantState:       run.StageStateFailed,
		},
		{
			// No gate_evidence event at all (older runner, or a stage
			// that ran no gates). Fail-closed: nil signal → violation.
			name:            "no gate_evidence violates",
			evidence:        nil,
			wantPassed:      false,
			wantOutcome:     "",
			wantViolationIs: "no verification evidence in trace",
			wantState:       run.StageStateFailed,
		},
		{
			// gate_evidence present but carrying neither a summary nor
			// any verify run — nothing to assert on, so still nil.
			name:            "empty gate_evidence violates",
			evidence:        &gateEvidenceSpec{},
			wantPassed:      false,
			wantOutcome:     "",
			wantViolationIs: "no verification evidence in trace",
			wantState:       run.StageStateFailed,
		},
		{
			// The OTHER flavor of the extractor's error branch: the
			// event is present and its `data` is valid JSON, but it
			// does not decode into bundle.GateEvidence (verify_runs is
			// a number, not an array). ExtractGateEvidence returns a
			// parse error rather than ErrNoGateEvidence, and the
			// derivation must fail closed exactly the same way — a
			// garbled payload is never a passed gate.
			name:            "malformed gate_evidence violates",
			evidence:        &gateEvidenceSpec{rawPayload: json.RawMessage(`{"verify_runs":42}`)},
			wantPassed:      false,
			wantOutcome:     "",
			wantViolationIs: "no verification evidence in trace",
			wantState:       run.StageStateFailed,
		},
		{
			// Summary precedence, conflict direction 1: the terminal
			// non-superseded run PASSED but the once-per-stage summary
			// says failed. The summary wins, so this violates — a
			// last-run-wins implementation would pass it.
			name: "failed summary beats passing terminal run",
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "failed", "iterations": 3, "max_iterations": 3},
				verifyRuns: []map[string]any{
					{"command": "scripts/test verify", "exit_code": 0, "outcome": "passed"},
				},
			},
			wantPassed:  false,
			wantOutcome: "failed",
			// No non-passing command to name, so the detail falls back
			// to the bare outcome — itself proof the summary, not the
			// run list, produced the verdict.
			wantViolationIs: `verification outcome "failed", want "passed"`,
			wantState:       run.StageStateFailed,
		},
		{
			// Summary precedence, conflict direction 2: the terminal
			// non-superseded run FAILED but the summary says passed
			// (the verify-fix loop's last iteration is recorded as the
			// summary). The summary wins, so this satisfies.
			name: "passing summary beats failing terminal run",
			evidence: &gateEvidenceSpec{
				verifySummary: map[string]any{"outcome": "passed", "iterations": 2, "max_iterations": 3},
				verifyRuns: []map[string]any{
					{"command": "scripts/test verify", "exit_code": 1, "outcome": "failed"},
				},
			},
			wantPassed:  true,
			wantOutcome: "passed",
			wantState:   run.StageStateAwaitingApproval,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, repo, au := newPolicyTraceServer(t, changed)
			repo.runRow.WorkflowSpec = []byte(testWorkflowSpecRequireVerification)
			b := makeTestBundleWithGateEvidence(t, changed, tc.evidence)
			priv, _ := sf.issue(t, repo.runRow.ID)

			w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}

			pl := decodePolicyPayload(t, au)
			if pl.Passed != tc.wantPassed {
				t.Errorf("Passed = %v, want %v (violations %+v)", pl.Passed, tc.wantPassed, pl.Violations)
			}
			if tc.wantOutcome == "" {
				if pl.Applied.Verification != nil {
					t.Errorf("Applied.Verification = %+v, want nil", pl.Applied.Verification)
				}
			} else {
				if pl.Applied.Verification == nil {
					t.Fatalf("Applied.Verification = nil, want outcome %q", tc.wantOutcome)
				}
				if pl.Applied.Verification.Outcome != tc.wantOutcome {
					t.Errorf("Verification.Outcome = %q, want %q",
						pl.Applied.Verification.Outcome, tc.wantOutcome)
				}
			}
			if tc.wantViolationIs == "" {
				if len(pl.Violations) != 0 {
					t.Errorf("Violations = %+v, want none", pl.Violations)
				}
			} else {
				if len(pl.Violations) != 1 {
					t.Fatalf("Violations = %+v, want exactly 1", pl.Violations)
				}
				if pl.Violations[0].Constraint != "required_outcomes" ||
					!strings.Contains(pl.Violations[0].Detail, tc.wantViolationIs) {
					t.Errorf("Violation = %+v, want required_outcomes containing %q",
						pl.Violations[0], tc.wantViolationIs)
				}
			}
			// verification_reported is never deferred.
			if len(pl.DeferredOutcomes) != 0 {
				t.Errorf("DeferredOutcomes = %v, want empty", pl.DeferredOutcomes)
			}
			if repo.stage.State != tc.wantState {
				t.Errorf("stage state = %q, want %q", repo.stage.State, tc.wantState)
			}
		})
	}
}

// testWorkflowSpecRequireCIGreen declares ci_green as a required outcome so
// the trace-upload handler's permanent-deferral flag (#3465) is exercised
// end to end.
const testWorkflowSpecRequireCIGreen = `
version: "0.3"
roles:
  eng_team:
    members: ["@org/eng"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - required_outcomes:
              - ci_green
        gates:
          - type: approval
            approvers:
              any_of: [eng_team]
            sla: 4_hours
`

// TestShipTrace_PolicyReEval_CIGreenDeferral_MarkedUnresolvableWithoutSnapshot
// is the CROSS-BOUNDARY assertion for #3465: a real trace upload on a run
// whose cached spec declares required_outcomes [ci_green] flows bundle →
// cached-spec constraints → run-row snapshot presence → persisted
// policy_evaluated row. A NIL snapshot marks the (still passing) deferral
// deferred_unresolvable; a PRESENT-but-empty snapshot keeps the plain #297
// deferral; a spec that never declared ci_green carries neither key even on
// a snapshot-less run. Counterfactual vehicle for the trace.go assignment:
// delete it and only the nil-snapshot arm goes RED.
func TestShipTrace_PolicyReEval_CIGreenDeferral_MarkedUnresolvableWithoutSnapshot(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	cases := []struct {
		name             string
		specYAML         string
		snapshot         *run.RequiredChecksSnapshot
		wantDeferred     []string
		wantUnresolvable []string
	}{
		{
			name:             "ci_green declared, nil snapshot → unresolvable",
			specYAML:         testWorkflowSpecRequireCIGreen,
			snapshot:         nil,
			wantDeferred:     []string{"ci_green"},
			wantUnresolvable: []string{"ci_green"},
		},
		{
			name:             "ci_green declared, present-but-empty snapshot → deferred only",
			specYAML:         testWorkflowSpecRequireCIGreen,
			snapshot:         &run.RequiredChecksSnapshot{},
			wantDeferred:     []string{"ci_green"},
			wantUnresolvable: nil,
		},
		{
			name:             "ci_green not declared, nil snapshot → neither",
			specYAML:         testWorkflowSpec,
			snapshot:         nil,
			wantDeferred:     nil,
			wantUnresolvable: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, repo, au := newPolicyTraceServer(t, changed)
			repo.runRow.WorkflowSpec = []byte(tc.specYAML)
			repo.runRow.RequiredChecksSnapshot = tc.snapshot
			b := makeTestBundle(t, changed)
			priv, _ := sf.issue(t, repo.runRow.ID)

			w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}

			pl := decodePolicyPayload(t, au)
			if !pl.Passed {
				t.Errorf("Passed = false, want true (a deferred ci_green is never a violation): %+v", pl.Violations)
			}
			if !reflect.DeepEqual(pl.DeferredOutcomes, tc.wantDeferred) {
				t.Errorf("DeferredOutcomes = %v, want %v", pl.DeferredOutcomes, tc.wantDeferred)
			}
			if !reflect.DeepEqual(pl.DeferredUnresolvable, tc.wantUnresolvable) {
				t.Errorf("DeferredUnresolvable = %v, want %v", pl.DeferredUnresolvable, tc.wantUnresolvable)
			}
			if pl.Applied.CIGreenUnresolvable != (tc.wantUnresolvable != nil) {
				t.Errorf("Applied.CIGreenUnresolvable = %v, want %v", pl.Applied.CIGreenUnresolvable, tc.wantUnresolvable != nil)
			}
		})
	}
}

// TestShipTrace_PolicyReEval_VerificationSignal_NotDerivedWithoutOptIn
// asserts the derivation is inert for a workflow that did NOT opt in:
// the signal is still recorded on the audit payload (it is cheap and
// useful evidence), but it produces no violation and cannot change the
// verdict of a spec declaring only tests_added_or_updated.
func TestShipTrace_PolicyReEval_VerificationSignal_NotDerivedWithoutOptIn(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	s, sf, repo, au := newPolicyTraceServer(t, changed)
	// testWorkflowSpec declares forbidden_paths + max_files_changed
	// only — no required_outcomes at all.
	b := makeTestBundleWithGateEvidence(t, changed, &gateEvidenceSpec{
		verifySummary: map[string]any{"outcome": "failed"},
	})
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	pl := decodePolicyPayload(t, au)
	if !pl.Passed || len(pl.Violations) != 0 {
		t.Errorf("Passed = %v violations = %+v, want a clean pass (outcome not declared)",
			pl.Passed, pl.Violations)
	}
	if repo.stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
	}
	// The documented side behavior: reEvaluatePolicy sets
	// constraints.Verification unconditionally, so the failed signal is
	// still recorded as evidence on the payload even though the
	// workflow never declared the outcome.
	if pl.Applied.Verification == nil {
		t.Fatal("Applied.Verification = nil; the signal should still be recorded for a non-opted-in workflow")
	}
	if pl.Applied.Verification.Outcome != "failed" {
		t.Errorf("Applied.Verification.Outcome = %q, want failed",
			pl.Applied.Verification.Outcome)
	}
}

// testWorkflowSpecRequireDiffCoverage opts the implement stage into the
// workflow-v1.6 `diff_coverage` constraint (#1888 / ADR-059) at an 80%
// threshold. Pinned at version "1.6" — the kind is workflow-v1-only.
const testWorkflowSpecRequireDiffCoverage = `
version: "1.6"
roles:
  eng_team:
    members: ["@org/eng"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        constraints:
          - diff_coverage:
              command: make coverage
              report_path: coverage.lcov
              min_new_line_coverage: 80
`

// TestShipTrace_PolicyReEval_DiffCoverage is the CROSS-BOUNDARY
// end-to-end assertion for #1888 / ADR-059. Each case packs a bundle
// carrying the RUNNER's literal `gate_evidence` json — field names spelled
// exactly as runner/cmd/fishhawk-runner/gateevidence.go emits them, NOT
// composed via bundle.GateEvidence — and drives it through the real trace
// upload: the bundle extractor, diffCoverageSignalFromBundle, the spec
// constraint load, and the policy evaluator, asserting the emitted
// `policy_evaluated` payload and the resulting stage state.
//
// This change spans payload, evidence, persistence and evaluation layers,
// so THIS test — not the per-layer units, which all pass through a tag
// drift — is what fails when the runner and backend mirror structs
// disagree.
func TestShipTrace_PolicyReEval_DiffCoverage(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}

	cases := []struct {
		name string
		// runnerJSON is the runner's literal gate_evidence payload.
		runnerJSON      string
		wantPassed      bool
		wantOutcome     string // applied_constraints.diff_coverage_signal.outcome ("" = nil signal)
		wantViolationIs string
		wantState       run.StageState
	}{
		{
			// The POSITIVE criterion: coverage above the threshold PASSES.
			name: "above threshold passes",
			runnerJSON: `{"diff_coverage":{"outcome":"measured","command":"make coverage",
				"exit_code":0,"report_path":"coverage.lcov","base_ref":"main",
				"new_lines":10,"covered_new_lines":10,"percent":100}}`,
			wantPassed:  true,
			wantOutcome: "measured",
			wantState:   run.StageStateAwaitingApproval,
		},
		{
			// Boundary: exactly AT the threshold passes (>= comparison).
			name: "exactly at threshold passes",
			runnerJSON: `{"diff_coverage":{"outcome":"measured","command":"make coverage",
				"exit_code":0,"report_path":"coverage.lcov","base_ref":"main",
				"new_lines":5,"covered_new_lines":4,"percent":80}}`,
			wantPassed:  true,
			wantOutcome: "measured",
			wantState:   run.StageStateAwaitingApproval,
		},
		{
			// One below the boundary fails.
			name: "one below threshold fails",
			runnerJSON: `{"diff_coverage":{"outcome":"measured","command":"make coverage",
				"exit_code":0,"report_path":"coverage.lcov","base_ref":"main",
				"new_lines":100,"covered_new_lines":79,"percent":79,
				"uncovered_files":["src/app.go"]}}`,
			wantPassed:      false,
			wantOutcome:     "measured",
			wantViolationIs: "below the required 80%",
			wantState:       run.StageStateFailed,
		},
		{
			// Condition 1: a configured stage whose diff added no coverable
			// lines receives the documented VACUOUS PASS, carried as an
			// explicit measured-with-zero signal rather than as silence.
			name: "configured stage with no new lines passes",
			runnerJSON: `{"diff_coverage":{"outcome":"measured","command":"make coverage",
				"exit_code":0,"report_path":"coverage.lcov","base_ref":"main",
				"new_lines":0,"covered_new_lines":0,"percent":0,
				"reason":"no added lines against \"main\"; nothing to measure"}}`,
			wantPassed:  true,
			wantOutcome: "measured",
			wantState:   run.StageStateAwaitingApproval,
		},
		{
			// Fail-closed: no diff-coverage record in the evidence at all.
			name:            "gate evidence without a diff-coverage record violates",
			runnerJSON:      `{"verify_summary":{"outcome":"passed"}}`,
			wantPassed:      false,
			wantOutcome:     "",
			wantViolationIs: "no diff-coverage evidence in trace",
			wantState:       run.StageStateFailed,
		},
		{
			name: "measurement failure violates with the runner's reason",
			runnerJSON: `{"diff_coverage":{"outcome":"failed","command":"make coverage",
				"exit_code":2,"report_path":"coverage.lcov",
				"reason":"coverage command exited 2: FAIL ./pkg"}}`,
			wantPassed:      false,
			wantOutcome:     "failed",
			wantViolationIs: "FAIL ./pkg",
			wantState:       run.StageStateFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, repo, au := newPolicyTraceServer(t, changed)
			repo.runRow.WorkflowSpec = []byte(testWorkflowSpecRequireDiffCoverage)
			b := makeTestBundleWithGateEvidence(t, changed, &gateEvidenceSpec{
				rawPayload: json.RawMessage(tc.runnerJSON),
			})
			priv, _ := sf.issue(t, repo.runRow.ID)

			w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}

			pl := decodePolicyPayload(t, au)
			if pl.Passed != tc.wantPassed {
				t.Errorf("Passed = %v, want %v (violations %+v)", pl.Passed, tc.wantPassed, pl.Violations)
			}
			// The DECLARED constraint must round-trip onto the payload, or
			// the post-CI re-evaluation would lose the gate entirely.
			if pl.Applied.DiffCoverage == nil {
				t.Fatalf("Applied.DiffCoverage = nil, want the declared constraint")
			}
			if pl.Applied.DiffCoverage.MinNewLineCoverage != 80 {
				t.Errorf("Applied.DiffCoverage.MinNewLineCoverage = %d, want 80",
					pl.Applied.DiffCoverage.MinNewLineCoverage)
			}
			if tc.wantOutcome == "" {
				if pl.Applied.DiffCoverageSignal != nil {
					t.Errorf("Applied.DiffCoverageSignal = %+v, want nil", pl.Applied.DiffCoverageSignal)
				}
			} else {
				if pl.Applied.DiffCoverageSignal == nil {
					t.Fatalf("Applied.DiffCoverageSignal = nil, want outcome %q — the runner's json field names did not survive the wire contract",
						tc.wantOutcome)
				}
				if pl.Applied.DiffCoverageSignal.Outcome != tc.wantOutcome {
					t.Errorf("DiffCoverageSignal.Outcome = %q, want %q",
						pl.Applied.DiffCoverageSignal.Outcome, tc.wantOutcome)
				}
			}
			if tc.wantViolationIs == "" {
				if len(pl.Violations) != 0 {
					t.Errorf("Violations = %+v, want none", pl.Violations)
				}
			} else {
				if len(pl.Violations) != 1 {
					t.Fatalf("Violations = %+v, want exactly 1", pl.Violations)
				}
				if pl.Violations[0].Constraint != "diff_coverage" ||
					!strings.Contains(pl.Violations[0].Detail, tc.wantViolationIs) {
					t.Errorf("Violation = %+v, want diff_coverage containing %q",
						pl.Violations[0], tc.wantViolationIs)
				}
			}
			// diff_coverage is never deferred.
			if len(pl.DeferredOutcomes) != 0 {
				t.Errorf("DeferredOutcomes = %v, want empty", pl.DeferredOutcomes)
			}
			if repo.stage.State != tc.wantState {
				t.Errorf("stage state = %q, want %q", repo.stage.State, tc.wantState)
			}
		})
	}
}

// TestShipTrace_PolicyReEval_DiffCoverage_SignalInertWithoutOptIn asserts
// the derivation is inert for a workflow that did NOT declare the
// constraint: a bundle carrying a catastrophic 0%-coverage measurement
// produces no violation at all, so an opt-out workflow takes no new code
// path (the revert-safety and no-regression property).
func TestShipTrace_PolicyReEval_DiffCoverage_SignalInertWithoutOptIn(t *testing.T) {
	changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
	s, sf, repo, au := newPolicyTraceServer(t, changed)
	// testWorkflowSpec declares forbidden_paths + max_files_changed only.
	b := makeTestBundleWithGateEvidence(t, changed, &gateEvidenceSpec{
		rawPayload: json.RawMessage(`{"diff_coverage":{"outcome":"measured",
			"new_lines":100,"covered_new_lines":0,"percent":0}}`),
	})
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	pl := decodePolicyPayload(t, au)
	if !pl.Passed || len(pl.Violations) != 0 {
		t.Errorf("Passed = %v violations = %+v, want a clean pass (constraint not declared)",
			pl.Passed, pl.Violations)
	}
	if pl.Applied.DiffCoverage != nil {
		t.Errorf("Applied.DiffCoverage = %+v, want nil when not declared", pl.Applied.DiffCoverage)
	}
	if repo.stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
	}
}

// TestMergeConstraints_DiffCoverage pins the fold: the constraint is
// carried onto policy.Constraints with its declared values, the most
// restrictive threshold wins when declared twice, and a stage whose ONLY
// constraint is diff_coverage is not treated as constraint-free.
func TestMergeConstraints_DiffCoverage(t *testing.T) {
	got := mergeConstraints([]spec.Constraint{
		{DiffCoverage: &spec.DiffCoverageConstraint{
			Command: "a", ReportPath: "a.lcov", MinNewLineCoverage: 60,
		}},
		{DiffCoverage: &spec.DiffCoverageConstraint{
			Command: "b", ReportPath: "b.lcov", MinNewLineCoverage: 90, BaseRef: "release",
		}},
	})
	if got.DiffCoverage == nil {
		t.Fatal("DiffCoverage = nil, want the folded constraint")
	}
	if got.DiffCoverage.MinNewLineCoverage != 90 {
		t.Errorf("MinNewLineCoverage = %d, want 90 (most restrictive)", got.DiffCoverage.MinNewLineCoverage)
	}
	if got.DiffCoverage.Command != "b" || got.DiffCoverage.BaseRef != "release" {
		t.Errorf("folded constraint = %+v, want the winning entry's fields", got.DiffCoverage)
	}
	if isEmptyConstraints(got) {
		t.Error("a stage whose only constraint is diff_coverage was treated as constraint-free")
	}
}

// --- comment-only Go exemption, end to end (#2660) ---------------------

// runnerWireFixturePath is the shared wire fixture the RUNNER generates
// through its real emit path (computeAndEmitDiff → makeGitDiffEventStats)
// in runner/cmd/fishhawk-runner/main_test.go's
// TestComputeAndEmitDiff_CommentOnlyWireFixture, committed so THIS side can
// consume the SAME BYTES (binding approval condition 1).
//
// runner and backend are separate Go modules that cannot import each other,
// so this file is what turns a link-by-link chain into an asserted wire
// contract: the runner asserts byte-equality against it, the tests below
// wrap it VERBATIM as the bundle's git_diff `data`, and a drift at either
// end reddens both. Regenerate with FISHHAWK_UPDATE_GOLDEN=1 on the runner
// test — never by hand.
const runnerWireFixturePath = "../../../runner/cmd/fishhawk-runner/testdata/git_diff_comment_only.json"

// readRunnerWireFixture returns the runner-produced git_diff payload. A
// missing or unreadable fixture FAILS — degrading to a synthetic payload
// would silently restore the gap this vehicle exists to close.
func readRunnerWireFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(runnerWireFixturePath)
	if err != nil {
		t.Fatalf("read the runner-produced wire fixture (regenerate with "+
			"FISHHAWK_UPDATE_GOLDEN=1 go test ./cmd/fishhawk-runner/ -run "+
			"TestComputeAndEmitDiff_CommentOnlyWireFixture from the runner module): %v", err)
	}
	return b
}

// bundleWithRawGitDiff packs a bundle whose git_diff event carries the given
// payload bytes VERBATIM as its `data`, so no backend-side re-marshalling can
// launder a wire-shape difference.
func bundleWithRawGitDiff(t *testing.T, payload []byte) []byte {
	t.Helper()
	var raw bytes.Buffer
	manifest, _ := json.Marshal(map[string]any{"bundle_schema": "v1"})
	manifestLine, _ := json.Marshal(map[string]any{"seq": 1, "kind": "manifest", "data": json.RawMessage(manifest)})
	raw.Write(manifestLine)
	raw.WriteByte('\n')
	diffLine, err := json.Marshal(map[string]any{
		"seq": 2, "kind": "git_diff", "data": json.RawMessage(payload),
	})
	if err != nil {
		t.Fatalf("marshal git_diff line: %v", err)
	}
	raw.Write(diffLine)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(raw.Bytes()); err != nil {
		t.Fatalf("gzip: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return gz.Bytes()
}

// mutateWireFixture returns the fixture payload with its `patch` field
// replaced, keeping every other key and its ordering intact — the vehicle for
// the mirror-image cases below.
func mutateWireFixture(t *testing.T, payload []byte, patch string) []byte {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatalf("decode wire fixture: %v", err)
	}
	enc, _ := json.Marshal(patch)
	m["patch"] = enc
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("re-encode wire fixture: %v", err)
	}
	return out
}

// shipCommentOnlyBundle drives the whole seam — runner-produced git_diff
// payload → bundle → trace handler → bundle.ExtractDiff → DetectCommentOnlyGo
// → policy.Evaluate → policy_evaluated audit entry — and returns the emitted
// evaluation payload.
func shipCommentOnlyBundle(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	repo.runRow.WorkflowSpec = []byte(testWorkflowSpecRequireTests)
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv,
		bundleWithRawGitDiff(t, payload), "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}

	au.mu.Lock()
	defer au.mu.Unlock()
	for i := len(au.appended) - 1; i >= 0; i-- {
		if au.appended[i].Category != "policy_evaluated" {
			continue
		}
		var out map[string]any
		if err := json.Unmarshal(au.appended[i].Payload, &out); err != nil {
			t.Fatalf("decode policy_evaluated payload: %v", err)
		}
		return out
	}
	t.Fatal("no policy_evaluated audit entry")
	return nil
}

// TestShipTrace_PolicyReEval_CommentOnlyGo_WireFixture_Passes is the
// CROSS-BOUNDARY assertion for the envelope (#2660): a bundle whose git_diff
// payload was produced by the RUNNER's real emit path — one modified .go file
// whose only changed lines are a doc comment — satisfies
// required_outcomes: tests_added_or_updated with no test file in the diff,
// and the emitted audit entry carries the derived verdict under
// applied_constraints.comment_only.
func TestShipTrace_PolicyReEval_CommentOnlyGo_WireFixture_Passes(t *testing.T) {
	payload := shipCommentOnlyBundle(t, readRunnerWireFixture(t))

	if passed, _ := payload["passed"].(bool); !passed {
		t.Fatalf("expected the comment-only landing to pass, got %v", payload)
	}
	applied, ok := payload["applied_constraints"].(map[string]any)
	if !ok {
		t.Fatalf("applied_constraints missing: %v", payload)
	}
	co, ok := applied["comment_only"].(map[string]any)
	if !ok {
		t.Fatalf("applied_constraints.comment_only missing — the verdict must ride on the audit payload "+
			"or the post-CI re-evaluation cannot re-emit it: %v", applied)
	}
	if got, _ := co["comment_only"].(bool); !got {
		t.Fatalf("comment_only = false, want true: %v", co)
	}
}

// TestShipTrace_PolicyReEval_CommentOnlyGo_WireFixture_MirrorImages is the
// fail-closed half of the same seam, built from the SAME runner-produced
// payload so only the tested property differs: a patch that touches a
// statement violates, and a patch_truncated bundle violates.
func TestShipTrace_PolicyReEval_CommentOnlyGo_WireFixture_MirrorImages(t *testing.T) {
	fixture := readRunnerWireFixture(t)

	t.Run("statement-touching patch violates", func(t *testing.T) {
		statement := "diff --git a/foo.go b/foo.go\n" +
			"--- a/foo.go\n" +
			"+++ b/foo.go\n" +
			"@@ -1,4 +1,4 @@\n" +
			" package foo\n" +
			"-func Foo() int { return 1 }\n" +
			"+func Foo() int { return 2 }\n"
		payload := shipCommentOnlyBundle(t, mutateWireFixture(t, fixture, statement))
		assertNoTestFilesViolation(t, payload)
	})

	t.Run("truncated patch violates", func(t *testing.T) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(fixture, &m); err != nil {
			t.Fatalf("decode wire fixture: %v", err)
		}
		m["patch_truncated"] = json.RawMessage("true")
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("re-encode wire fixture: %v", err)
		}
		payload := shipCommentOnlyBundle(t, raw)
		assertNoTestFilesViolation(t, payload)
	})
}

// assertNoTestFilesViolation asserts the evaluation failed on the unchanged
// tests_added_or_updated detail, and that the carried verdict says NOT
// comment-only.
func assertNoTestFilesViolation(t *testing.T, payload map[string]any) {
	t.Helper()
	if passed, _ := payload["passed"].(bool); passed {
		t.Fatalf("expected a violation, got a pass: %v", payload)
	}
	body, _ := json.Marshal(payload)
	if !strings.Contains(string(body), "no test files added or updated") {
		t.Fatalf("expected the unchanged tests_added_or_updated violation: %s", body)
	}
	applied, _ := payload["applied_constraints"].(map[string]any)
	co, ok := applied["comment_only"].(map[string]any)
	if !ok {
		t.Fatalf("applied_constraints.comment_only missing: %v", applied)
	}
	if got, _ := co["comment_only"].(bool); got {
		t.Fatalf("comment_only = true on a refused diff: %v", co)
	}
	if reason, _ := co["reason"].(string); reason == "" {
		t.Fatalf("a refusal must carry a closed-set reason code: %v", co)
	}
}

// v2AgentPathsSpec renders a workflow-v2 feature_change whose implement stage
// declares ONLY the given constraints block ("" for no constraints at all), so
// the built-in agent_instruction_paths constraint (E80.12 / #3942) is the only
// thing that can fail the stage.
func v2AgentPathsSpec(constraints string) string {
	return `version: "2"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
` + constraints + `        produces:
          - artifact: pull_request
`
}

// TestShipTrace_PolicyReEval_AgentInstructionPaths is the CROSS-LAYER
// assertion for the built-in agent-instruction-path constraint (E80.12 /
// #3942): a cached v2 spec parsed by spec.ParseBytes, resolved through
// loadStageConstraintsFromCache (Stage.AgentInstructionPathsRule mapped by
// applyAgentInstructionPolicy), evaluated by policy.Evaluate, persisted as
// the policy_evaluated audit row, and reflected in the stage state. The
// default-on arm's spec declares NO constraints, so only the built-in can
// fail the stage.
func TestShipTrace_PolicyReEval_AgentInstructionPaths(t *testing.T) {
	cases := []struct {
		name         string
		constraints  string
		path         string
		wantPassed   bool
		wantApplied  *policy.AgentInstructionPathsConfig
		wantViolFile string
	}{
		{
			name:         "default-on: no constraints declared, nested instruction file fails category B",
			path:         "backend/internal/AGENTS.md",
			wantPassed:   false,
			wantApplied:  &policy.AgentInstructionPathsConfig{},
			wantViolFile: "backend/internal/AGENTS.md",
		},
		{
			name:        "enforce false opts the stage out",
			constraints: "        constraints:\n          agent_instruction_paths:\n            enforce: false\n",
			path:        "backend/internal/AGENTS.md",
			wantPassed:  true,
		},
		{
			name:        "writable exempts the exact root AGENTS.md",
			constraints: "        constraints:\n          agent_instruction_paths:\n            writable: [AGENTS.md]\n",
			path:        "AGENTS.md",
			wantPassed:  true,
			wantApplied: &policy.AgentInstructionPathsConfig{Writable: []string{"AGENTS.md"}},
		},
		{
			name:         "writable is case-sensitive: root agents.md still fails",
			constraints:  "        constraints:\n          agent_instruction_paths:\n            writable: [AGENTS.md]\n",
			path:         "agents.md",
			wantPassed:   false,
			wantApplied:  &policy.AgentInstructionPathsConfig{Writable: []string{"AGENTS.md"}},
			wantViolFile: "agents.md",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := []map[string]string{{"path": tc.path, "status": "M"}}
			s, sf, repo, au := newPolicyTraceServer(t, files)
			repo.runRow.WorkflowSpec = []byte(v2AgentPathsSpec(tc.constraints))
			priv, _ := sf.issue(t, repo.runRow.ID)

			w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, makeTestBundle(t, files), "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}

			pl := decodePolicyPayload(t, au)
			if pl.SkipReason != "" {
				t.Fatalf("policy evaluation skipped (%s: %s); the cached v2 spec must resolve", pl.SkipReason, pl.SkipDetail)
			}
			if !reflect.DeepEqual(pl.Applied.AgentInstructionPaths, tc.wantApplied) {
				t.Errorf("applied agent_instruction_paths = %+v, want %+v", pl.Applied.AgentInstructionPaths, tc.wantApplied)
			}
			if pl.Passed != tc.wantPassed {
				t.Errorf("passed = %v, want %v (violations %+v)", pl.Passed, tc.wantPassed, pl.Violations)
			}
			if tc.wantPassed {
				if len(pl.Violations) != 0 {
					t.Errorf("violations = %+v, want none", pl.Violations)
				}
				if repo.stage.State != run.StageStateAwaitingApproval {
					t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
				}
				return
			}
			if len(pl.Violations) != 1 || pl.Violations[0].Constraint != "agent_instruction_paths" ||
				!reflect.DeepEqual(pl.Violations[0].Files, []string{tc.wantViolFile}) {
				t.Errorf("violations = %+v, want one agent_instruction_paths violation naming %q", pl.Violations, tc.wantViolFile)
			}
			if repo.stage.State != run.StageStateFailed {
				t.Errorf("stage state = %q, want failed", repo.stage.State)
			}
			if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureB {
				t.Errorf("FailureCategory = %v, want B", repo.stage.FailureCategory)
			}
		})
	}
}

// TestShipTrace_PolicyReEval_AgentInstructionPaths_SkipGetsNoBuiltIn pins the
// narrowed claim (E80.12 / #3942): the built-in is resolved from the cached
// spec, so a stage whose spec does not resolve is skipped and evaluates
// nothing, an instruction-path diff included.
func TestShipTrace_PolicyReEval_AgentInstructionPaths_SkipGetsNoBuiltIn(t *testing.T) {
	files := []map[string]string{{"path": "AGENTS.md", "status": "M"}}
	s, sf, repo, au := newPolicyTraceServer(t, files)
	repo.runRow.WorkflowSpec = nil
	priv, _ := sf.issue(t, repo.runRow.ID)

	w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, makeTestBundle(t, files), "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	pl := decodePolicyPayload(t, au)
	if pl.SkipReason != policy.SkipSpecUnavailable || pl.Applied.AgentInstructionPaths != nil || !pl.Passed {
		t.Fatalf("payload = %+v, want a spec_unavailable skip with nothing applied", pl)
	}
}

// TestApplyAgentInstructionPolicy pins the ONE spec→policy mapping both the
// post-implement gate and the plan-gate precheck call: an enforced stage gets
// a non-nil config with its writable exemptions, an unenforced one (opt-out or
// non-implement) is left nil — including when c arrived non-nil.
func TestApplyAgentInstructionPolicy(t *testing.T) {
	off := false
	cases := []struct {
		name  string
		stage spec.Stage
		want  *policy.AgentInstructionPathsConfig
	}{
		{"implement default", spec.Stage{Type: spec.StageTypeImplement}, &policy.AgentInstructionPathsConfig{}},
		{"implement writable", spec.Stage{Type: spec.StageTypeImplement, Constraints: []spec.Constraint{
			{AgentInstructionPaths: &spec.AgentInstructionPathsConstraint{Writable: []string{"AGENTS.md"}}},
		}}, &policy.AgentInstructionPathsConfig{Writable: []string{"AGENTS.md"}}},
		{"implement opt-out", spec.Stage{Type: spec.StageTypeImplement, Constraints: []spec.Constraint{
			{AgentInstructionPaths: &spec.AgentInstructionPathsConstraint{Enforce: &off}},
		}}, nil},
		{"non-implement", spec.Stage{Type: spec.StageTypePlan}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := policy.Constraints{
				MaxFilesChanged:       7,
				AgentInstructionPaths: &policy.AgentInstructionPathsConfig{Writable: []string{"stale"}},
			}
			applyAgentInstructionPolicy(tc.stage, &c)
			if !reflect.DeepEqual(c.AgentInstructionPaths, tc.want) {
				t.Errorf("AgentInstructionPaths = %+v, want %+v", c.AgentInstructionPaths, tc.want)
			}
			if c.MaxFilesChanged != 7 {
				t.Errorf("MaxFilesChanged = %d, want 7 (other constraints untouched)", c.MaxFilesChanged)
			}
		})
	}
}

// Stage-body constraint fragments for the per-implement-stage fixtures (#4311).
const (
	aipOptOut         = "        constraints:\n          agent_instruction_paths:\n            enforce: false\n"
	aipWritableAgents = "        constraints:\n          agent_instruction_paths:\n            writable: [AGENTS.md]\n"
)

// v2TwoImplementSpec is a workflow-v2 feature_change with TWO implement stages,
// both producing pull_request, carrying the given constraint fragments.
func v2TwoImplementSpec(first, second string) string {
	return `version: "2"
workflows:
  feature_change:
    stages:
      - id: implement_a
        type: implement
        executor:
          agent: claude-code
` + first + `        produces:
          - artifact: pull_request
      - id: implement_b
        type: implement
        executor:
          agent: claude-code
` + second + `        produces:
          - artifact: pull_request
`
}

// v2PlanOnlySpec is a workflow-v2 feature_change declaring NO implement stage.
const v2PlanOnlySpec = `version: "2"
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
`

// TestShipTrace_PolicyReEval_AgentInstructionPaths_PerImplementStage is the
// CROSS-LAYER pin for #4311: with two implement stages, the built-in is
// resolved from the EVALUATED run stage's own spec stage (type ordinal), so
// one stage's opt-out or broad writable list never covers the other's diff.
// Driven bundle -> reEvaluatePolicy -> loadStageConstraintsFromCache ->
// policy.Evaluate -> the policy_evaluated row -> stage state.
func TestShipTrace_PolicyReEval_AgentInstructionPaths_PerImplementStage(t *testing.T) {
	cases := []struct {
		name         string
		first        string
		second       string
		evalSecond   bool // the trace belongs to the run row at Sequence 1
		path         string
		wantPassed   bool
		wantApplied  *policy.AgentInstructionPathsConfig
		wantViolFile string
	}{
		{
			name:         "(a) stage 1 opt-out does not cover stage 2's CLAUDE.md",
			first:        aipOptOut,
			second:       aipWritableAgents,
			evalSecond:   true,
			path:         "CLAUDE.md",
			wantApplied:  &policy.AgentInstructionPathsConfig{Writable: []string{"AGENTS.md"}},
			wantViolFile: "CLAUDE.md",
		},
		{
			name:        "(b) stage 2's own writable exempts its AGENTS.md",
			first:       aipOptOut,
			second:      aipWritableAgents,
			evalSecond:  true,
			path:        "AGENTS.md",
			wantPassed:  true,
			wantApplied: &policy.AgentInstructionPathsConfig{Writable: []string{"AGENTS.md"}},
		},
		{
			name:       "(c) stage 1 keeps its own opt-out",
			first:      aipOptOut,
			second:     aipWritableAgents,
			evalSecond: false,
			path:       "CLAUDE.md",
			wantPassed: true,
		},
		{
			name:         "(d) stage 1's broad writable does not cover stage 2's AGENTS.md",
			first:        aipWritableAgents,
			second:       "",
			evalSecond:   true,
			path:         "AGENTS.md",
			wantApplied:  &policy.AgentInstructionPathsConfig{},
			wantViolFile: "AGENTS.md",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := []map[string]string{{"path": tc.path, "status": "M"}}
			s, sf, repo, au := newPolicyTraceServer(t, files)
			repo.runRow.WorkflowSpec = []byte(v2TwoImplementSpec(tc.first, tc.second))
			sibling := &run.Stage{ID: uuid.New(), RunID: repo.runRow.ID, Type: run.StageTypeImplement}
			if tc.evalSecond {
				sibling.Sequence, repo.stage.Sequence = 0, 1
			} else {
				repo.stage.Sequence, sibling.Sequence = 0, 1
			}
			repo.siblings = []*run.Stage{sibling}
			priv, _ := sf.issue(t, repo.runRow.ID)

			w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, makeTestBundle(t, files), "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			pl := decodePolicyPayload(t, au)
			if pl.SkipReason != "" {
				t.Fatalf("policy evaluation skipped (%s: %s); the cached v2 spec must resolve", pl.SkipReason, pl.SkipDetail)
			}
			if !reflect.DeepEqual(pl.Applied.AgentInstructionPaths, tc.wantApplied) {
				t.Errorf("applied agent_instruction_paths = %+v, want %+v", pl.Applied.AgentInstructionPaths, tc.wantApplied)
			}
			if pl.Passed != tc.wantPassed {
				t.Errorf("passed = %v, want %v (violations %+v)", pl.Passed, tc.wantPassed, pl.Violations)
			}
			if tc.wantPassed {
				if len(pl.Violations) != 0 {
					t.Errorf("violations = %+v, want none", pl.Violations)
				}
				if repo.stage.State != run.StageStateAwaitingApproval {
					t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
				}
				return
			}
			if len(pl.Violations) != 1 || pl.Violations[0].Constraint != "agent_instruction_paths" ||
				!reflect.DeepEqual(pl.Violations[0].Files, []string{tc.wantViolFile}) {
				t.Errorf("violations = %+v, want one agent_instruction_paths violation naming %q", pl.Violations, tc.wantViolFile)
			}
			if repo.stage.State != run.StageStateFailed {
				t.Errorf("stage state = %q, want failed", repo.stage.State)
			}
			if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureB {
				t.Errorf("FailureCategory = %v, want B", repo.stage.FailureCategory)
			}
		})
	}
}

// TestLoadStageConstraintsFromCache_AgentInstructionPaths_FailClosed pins one
// arm per way the evaluated implement stage can fail to map to its own spec
// stage (#4311): each FAILS CLOSED to the built-in enforced with no writable
// list. Every fixture's only implement spec stage declares enforce: false, so a
// fail-OPEN fallback (nil) and a first-of-type fallback (the opt-out, nil) are
// both distinguishable from the fail-closed &{}.
func TestLoadStageConstraintsFromCache_AgentInstructionPaths_FailClosed(t *testing.T) {
	enforcedNoWritable := &policy.AgentInstructionPathsConfig{}
	optOutSpec := []byte(v2AgentPathsSpec(aipOptOut))

	t.Run("m1 list stages error", func(t *testing.T) {
		s, _, repo, _ := newPolicyTraceServer(t, nil)
		repo.runRow.WorkflowSpec = optOutSpec
		repo.listErr = errors.New("db down")
		c, reason, detail, ok := s.loadStageConstraintsFromCache(context.Background(), repo.runRow, repo.stage)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q detail=%q, want an evaluation", ok, reason, detail)
		}
		if !reflect.DeepEqual(c.AgentInstructionPaths, enforcedNoWritable) {
			t.Errorf("AgentInstructionPaths = %+v, want %+v (fail closed)", c.AgentInstructionPaths, enforcedNoWritable)
		}
	})

	t.Run("m2 evaluated stage absent from the run's rows", func(t *testing.T) {
		s, _, repo, _ := newPolicyTraceServer(t, nil)
		repo.runRow.WorkflowSpec = optOutSpec
		// The listed rows carry only repo.stage; the evaluated row is another.
		evaluated := &run.Stage{ID: uuid.New(), RunID: repo.runRow.ID, Type: run.StageTypeImplement}
		c, reason, detail, ok := s.loadStageConstraintsFromCache(context.Background(), repo.runRow, evaluated)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q detail=%q, want an evaluation", ok, reason, detail)
		}
		if !reflect.DeepEqual(c.AgentInstructionPaths, enforcedNoWritable) {
			t.Errorf("AgentInstructionPaths = %+v, want %+v (fail closed)", c.AgentInstructionPaths, enforcedNoWritable)
		}
	})

	t.Run("m3 type ordinal past the spec's implement stages", func(t *testing.T) {
		s, _, repo, _ := newPolicyTraceServer(t, nil)
		repo.runRow.WorkflowSpec = optOutSpec
		repo.stage.Sequence = 1
		repo.siblings = []*run.Stage{{ID: uuid.New(), RunID: repo.runRow.ID, Type: run.StageTypeImplement, Sequence: 0}}
		c, reason, detail, ok := s.loadStageConstraintsFromCache(context.Background(), repo.runRow, repo.stage)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q detail=%q, want an evaluation", ok, reason, detail)
		}
		if !reflect.DeepEqual(c.AgentInstructionPaths, enforcedNoWritable) {
			t.Errorf("AgentInstructionPaths = %+v, want %+v (fail closed)", c.AgentInstructionPaths, enforcedNoWritable)
		}
	})

	t.Run("m4 implement type absent from the spec is evaluated, not skipped", func(t *testing.T) {
		s, _, repo, _ := newPolicyTraceServer(t, nil)
		repo.runRow.WorkflowSpec = []byte(v2PlanOnlySpec)
		c, reason, detail, ok := s.loadStageConstraintsFromCache(context.Background(), repo.runRow, repo.stage)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q detail=%q, want an evaluation (no stage_not_in_spec skip)", ok, reason, detail)
		}
		if want := (policy.Constraints{AgentInstructionPaths: enforcedNoWritable}); !reflect.DeepEqual(c, want) {
			t.Errorf("constraints = %+v, want the built-in alone %+v", c, want)
		}
	})

	t.Run("m4 through shipRequest: AGENTS.md fails category B with no skip reason", func(t *testing.T) {
		files := []map[string]string{{"path": "AGENTS.md", "status": "M"}}
		s, sf, repo, au := newPolicyTraceServer(t, files)
		repo.runRow.WorkflowSpec = []byte(v2PlanOnlySpec)
		priv, _ := sf.issue(t, repo.runRow.ID)

		w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, makeTestBundle(t, files), "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		pl := decodePolicyPayload(t, au)
		if pl.SkipReason != "" || pl.Passed {
			t.Fatalf("payload skip_reason=%q passed=%v, want an evaluated failure", pl.SkipReason, pl.Passed)
		}
		if !reflect.DeepEqual(pl.Applied.AgentInstructionPaths, enforcedNoWritable) {
			t.Errorf("applied agent_instruction_paths = %+v, want %+v", pl.Applied.AgentInstructionPaths, enforcedNoWritable)
		}
		if len(pl.Violations) != 1 || pl.Violations[0].Constraint != "agent_instruction_paths" ||
			!reflect.DeepEqual(pl.Violations[0].Files, []string{"AGENTS.md"}) {
			t.Errorf("violations = %+v, want one agent_instruction_paths violation naming AGENTS.md", pl.Violations)
		}
		if repo.stage.State != run.StageStateFailed ||
			repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureB {
			t.Errorf("stage state = %q category = %v, want failed / B", repo.stage.State, repo.stage.FailureCategory)
		}
	})

	t.Run("g1 non-implement type absent from the spec still skips", func(t *testing.T) {
		s, _, repo, _ := newPolicyTraceServer(t, nil)
		repo.runRow.WorkflowSpec = []byte(v2AgentPathsSpec(""))
		repo.stage.Type = run.StageTypeAcceptance
		_, reason, _, ok := s.loadStageConstraintsFromCache(context.Background(), repo.runRow, repo.stage)
		if ok || reason != policy.SkipStageNotInSpec {
			t.Fatalf("ok=%v reason=%q, want a stage_not_in_spec skip", ok, reason)
		}
	})

	t.Run("g2 non-implement stage never gets the built-in, even on a list error", func(t *testing.T) {
		s, _, repo, _ := newPolicyTraceServer(t, nil)
		repo.runRow.WorkflowSpec = []byte(v2PlanOnlySpec)
		repo.stage.Type = run.StageTypePlan
		repo.listErr = errors.New("db down")
		c, reason, detail, ok := s.loadStageConstraintsFromCache(context.Background(), repo.runRow, repo.stage)
		if !ok || reason != "" {
			t.Fatalf("ok=%v reason=%q detail=%q, want an evaluation", ok, reason, detail)
		}
		if c.AgentInstructionPaths != nil {
			t.Errorf("AgentInstructionPaths = %+v, want nil for a plan stage", c.AgentInstructionPaths)
		}
	})
}

// gzipJSONL gzips raw JSONL verbatim so a #5535 fixture is unreadable BY
// CONSTRUCTION, never by calling the control under test.
func gzipJSONL(t *testing.T, raw string) []byte {
	t.Helper()
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

const unreadableManifestLine = `{"seq":1,"kind":"manifest","data":{"bundle_schema":"v1"}}` + "\n"

const unreadableDiffLine = `{"seq":3,"kind":"git_diff","data":{"kind":"name_status","base_ref":"origin/main","files":[{"path":"backend/main.go","status":"M"}],"num_files":1}}` + "\n"

// unreadableBundleMalformedLine: a non-JSON second line makes the WHOLE
// bundle unreadable (ExtractManifest fails first), the #5535 incident class.
func unreadableBundleMalformedLine(t *testing.T) []byte {
	return gzipJSONL(t, unreadableManifestLine+"not a json line\n"+unreadableDiffLine)
}

// unreadableBundleMalformedGitDiff: a readable manifest, but the git_diff
// payload has the wrong shape (files is a string).
func unreadableBundleMalformedGitDiff(t *testing.T) []byte {
	return gzipJSONL(t, unreadableManifestLine+`{"seq":2,"kind":"git_diff","data":{"files":"oops"}}`+"\n")
}

// unreadableBundleTruncatedGzip: a valid bundle with its gzip stream cut
// mid-body.
func unreadableBundleTruncatedGzip(t *testing.T) []byte {
	b := gzipJSONL(t, unreadableManifestLine+unreadableDiffLine)
	return b[:len(b)-12]
}

// unreadableBundleNoManifest: every line parses and the git_diff is
// readable, but the first line is not a manifest (bundle.ErrNoManifest).
func unreadableBundleNoManifest(t *testing.T) []byte {
	return gzipJSONL(t, unreadableDiffLine)
}

// unreadableBundleMalformedManifest: every line parses and the git_diff is
// readable, but the manifest payload has the wrong shape (agent_failed is a
// string), so ExtractManifest fails with `bundle: parse manifest`.
func unreadableBundleMalformedManifest(t *testing.T) []byte {
	return gzipJSONL(t, `{"seq":1,"kind":"manifest","data":{"bundle_schema":"v1","agent_failed":"yes"}}`+"\n"+unreadableDiffLine)
}

// policyPayloads returns every persisted policy_evaluated payload.
func policyPayloads(t *testing.T, au *auditFake) []policy.EvaluationPayload {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []policy.EvaluationPayload
	for _, e := range au.appended {
		if e.Category != policy.CategoryPolicyEvaluated {
			continue
		}
		var p policy.EvaluationPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode policy payload: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// assertBundleUnreadableFailedC pins the #5535 fail-closed outcome: the
// implement stage is failed category C with a bundle_unreadable reason
// naming the read error, it never reached succeeded or awaiting_approval,
// and the last policy_evaluated row is passed:false bundle_unreadable.
func assertBundleUnreadableFailedC(t *testing.T, repo *policyRunRepo, au *auditFake) {
	t.Helper()
	if repo.stage.State != run.StageStateFailed {
		t.Fatalf("stage state = %q, want failed", repo.stage.State)
	}
	if repo.stage.FailureCategory == nil || *repo.stage.FailureCategory != run.FailureC {
		t.Fatalf("FailureCategory = %v, want C", repo.stage.FailureCategory)
	}
	if repo.stage.FailureReason == nil || !strings.HasPrefix(*repo.stage.FailureReason, "bundle_unreadable: ") {
		t.Fatalf("FailureReason = %v, want a bundle_unreadable: reason", repo.stage.FailureReason)
	}
	if !strings.Contains(*repo.stage.FailureReason, "bundle: ") || !strings.Contains(*repo.stage.FailureReason, "#5535") {
		t.Errorf("FailureReason %q does not name the read error and #5535", *repo.stage.FailureReason)
	}
	repo.mu.Lock()
	for _, tr := range repo.transitions {
		if tr.To == run.StageStateSucceeded || tr.To == run.StageStateAwaitingApproval {
			t.Errorf("stage transitioned to %q on an unreadable bundle", tr.To)
		}
	}
	repo.mu.Unlock()
	rows := policyPayloads(t, au)
	if len(rows) == 0 {
		t.Fatal("no policy_evaluated row recorded")
	}
	last := rows[len(rows)-1]
	if last.Passed || last.SkipReason != policy.SkipBundleUnreadable {
		t.Errorf("policy row = passed:%v skip_reason:%q, want passed:false bundle_unreadable", last.Passed, last.SkipReason)
	}
	if last.SkipDetail == "" || len(last.SkipDetail) > maxBundleErrDetailBytes {
		t.Errorf("skip_detail = %q, want a non-empty bounded read error", last.SkipDetail)
	}
}

func TestShipTrace_UnreadableBundle_MalformedLine_FailedC(t *testing.T) {
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	repo.runRow.State = run.StateRunning
	s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: repo, Audit: au}
	b := unreadableBundleMalformedLine(t)
	priv, _ := sf.issue(t, repo.runRow.ID)

	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, ""); w.Code != http.StatusAccepted {
		t.Fatalf("raw status = %d:\n%s", w.Code, w.Body.String())
	}
	assertBundleUnreadableFailedC(t, repo, au)
	if !strings.Contains(*repo.stage.FailureReason, "parse line") {
		t.Errorf("FailureReason %q does not name the parse-line error", *repo.stage.FailureReason)
	}

	// B2: the redacted variant of the SAME bundle arrives while the stage is
	// STILL failed. It must change nothing: no further stage transition, no
	// second advanceAfterFailure / orchestrator Advance (no run transition,
	// no further orchestrator audit), no second runtime_observed.
	reason := *repo.stage.FailureReason
	repo.mu.Lock()
	stageTransitions, runTransitions := len(repo.transitions), len(repo.runTransitions)
	repo.mu.Unlock()
	nonUpload := func() int {
		au.mu.Lock()
		defer au.mu.Unlock()
		n := 0
		for _, e := range au.appended {
			if e.Category != "trace_uploaded" && e.Category != policy.CategoryPolicyEvaluated {
				n++
			}
		}
		return n
	}
	otherAudit := nonUpload()
	runtimeObserved := countTraceAuditCategory(au, "runtime_observed")

	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "redacted", priv, b, ""); w.Code != http.StatusAccepted {
		t.Fatalf("redacted status = %d:\n%s", w.Code, w.Body.String())
	}
	repo.mu.Lock()
	gotStage, gotRun := len(repo.transitions), len(repo.runTransitions)
	repo.mu.Unlock()
	if gotStage != stageTransitions {
		t.Errorf("redacted re-upload made %d further stage transition(s), want 0", gotStage-stageTransitions)
	}
	if gotRun != runTransitions {
		t.Errorf("redacted re-upload made %d further run transition(s), want 0 (second Advance)", gotRun-runTransitions)
	}
	if got := nonUpload(); got != otherAudit {
		t.Errorf("redacted re-upload appended %d further non-upload audit entries, want 0 (second advanceAfterFailure)", got-otherAudit)
	}
	if got := countTraceAuditCategory(au, "runtime_observed"); got != runtimeObserved {
		t.Errorf("runtime_observed = %d after the re-upload, want %d", got, runtimeObserved)
	}
	if repo.stage.State != run.StageStateFailed || *repo.stage.FailureReason != reason {
		t.Errorf("stage after redacted re-upload = %q / %q, want failed with the reason unchanged", repo.stage.State, *repo.stage.FailureReason)
	}
}

// TestShipTrace_UnreadableBundle_RetryThenStaleUpload is the RetryStage
// seam. The category-C failure is retryable (failed -> pending). A STALE
// upload of the same unreadable bundle arriving after the retry finds a
// stage that is no longer failed, so the intended outcome is that it fails
// the retried stage category C again: an unreadable bundle can never
// advance a stage, whatever its state, and the operator retries again.
func TestShipTrace_UnreadableBundle_RetryThenStaleUpload(t *testing.T) {
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	b := unreadableBundleMalformedLine(t)
	priv, _ := sf.issue(t, repo.runRow.ID)
	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, ""); w.Code != http.StatusAccepted {
		t.Fatalf("raw status = %d", w.Code)
	}
	assertBundleUnreadableFailedC(t, repo, au)

	dec, err := run.RetryStage(context.Background(), repo, repo.stage.ID, run.RetryOptions{})
	if err != nil {
		t.Fatalf("RetryStage on the bundle_unreadable stage = %v, want nil (category C is retryable)", err)
	}
	if dec.Stage.State != run.StageStatePending {
		t.Fatalf("post-retry state = %q, want pending", dec.Stage.State)
	}

	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "redacted", priv, b, ""); w.Code != http.StatusAccepted {
		t.Fatalf("stale redacted status = %d", w.Code)
	}
	assertBundleUnreadableFailedC(t, repo, au)
}

func TestShipTrace_UnreadableBundle_MalformedGitDiff_FailedC(t *testing.T) {
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	priv, _ := sf.issue(t, repo.runRow.ID)
	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, unreadableBundleMalformedGitDiff(t), ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	assertBundleUnreadableFailedC(t, repo, au)
	if !strings.Contains(*repo.stage.FailureReason, "parse git_diff payload") {
		t.Errorf("FailureReason %q does not name the git_diff payload error", *repo.stage.FailureReason)
	}
}

func TestShipTrace_UnreadableBundle_TruncatedGzip_FailedC(t *testing.T) {
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	priv, _ := sf.issue(t, repo.runRow.ID)
	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, unreadableBundleTruncatedGzip(t), ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	assertBundleUnreadableFailedC(t, repo, au)
	if !strings.Contains(*repo.stage.FailureReason, "bundle: read:") {
		t.Errorf("FailureReason %q does not name the read error", *repo.stage.FailureReason)
	}
}

// TestShipTrace_UnreadableManifest_FailedC pins the manifest-only class: a
// bundle whose lines and git_diff all read cleanly but whose manifest cannot
// be read (missing first-line manifest, or a wrong-shaped manifest payload)
// is unreadable. The implement stage fails category C with a named
// bundle_unreadable reason rather than being held in running by the push
// gates with runtime_observed succeeded.
func TestShipTrace_UnreadableManifest_FailedC(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bundle func(*testing.T) []byte
		want   string
	}{
		{"no_manifest", unreadableBundleNoManifest, "manifest line missing"},
		{"malformed_manifest", unreadableBundleMalformedManifest, "parse manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, repo, au := newPolicyTraceServer(t, nil)
			priv, _ := sf.issue(t, repo.runRow.ID)
			if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, tc.bundle(t), ""); w.Code != http.StatusAccepted {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			assertBundleUnreadableFailedC(t, repo, au)
			if !strings.Contains(*repo.stage.FailureReason, tc.want) {
				t.Errorf("FailureReason %q does not name the manifest error %q", *repo.stage.FailureReason, tc.want)
			}
		})
	}
}

// flappingPolicyRepo fails every GetStage made from inside the function
// named failGetStageFrom and, when getRunErr is set, every GetRun call, so
// a test can prove the unreadable-bundle decision does not hang on a
// repository read (#5535 B1). Failing by caller, not by call count, keeps
// the injected failure on the lookup under test rather than on whichever
// handler read happens to come first.
type flappingPolicyRepo struct {
	*policyRunRepo
	failGetStageFrom string
	getRunErr        error
}

// calledFrom reports whether a function whose name ends in fn is on the
// caller's stack.
func calledFrom(fn string) bool {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, fn) {
			return true
		}
		if !more {
			return false
		}
	}
}

func (f *flappingPolicyRepo) GetStage(ctx context.Context, id uuid.UUID) (*run.Stage, error) {
	if f.failGetStageFrom != "" && calledFrom(f.failGetStageFrom) {
		return nil, errors.New("get stage flapped")
	}
	return f.policyRunRepo.GetStage(ctx, id)
}

func (f *flappingPolicyRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if f.getRunErr != nil {
		return nil, f.getRunErr
	}
	return f.policyRunRepo.GetRun(ctx, id)
}

// TestShipTrace_UnreadableBundle_GetRunError_NotSucceeded pins B1: a GetRun
// error, which makes reEvaluatePolicy return early, cannot let an
// unreadable bundle reach a terminal pass. The stage fails C and the
// not-passed policy row is still recorded (the readability check runs
// before the run lookup).
func TestShipTrace_UnreadableBundle_GetRunError_NotSucceeded(t *testing.T) {
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	s.cfg.RunRepo = &flappingPolicyRepo{policyRunRepo: repo, getRunErr: errors.New("get run flapped")}
	priv, _ := sf.issue(t, repo.runRow.ID)
	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, unreadableBundleMalformedLine(t), ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	if repo.stage.State == run.StageStateSucceeded || repo.stage.State == run.StageStateAwaitingApproval {
		t.Fatalf("stage = %q on an unreadable bundle with GetRun failing", repo.stage.State)
	}
	assertBundleUnreadableFailedC(t, repo, au)
}

// TestShipTrace_UnreadableBundle_StageLookupFlap_FailsC isolates the
// handler's byte-derived decision: reEvaluatePolicy's GetStage fails, so
// reEvaluatePolicy reports nothing, and the stage must still be failed C
// from the bundle bytes alone rather than held or advanced.
func TestShipTrace_UnreadableBundle_StageLookupFlap_FailsC(t *testing.T) {
	s, sf, repo, _ := newPolicyTraceServer(t, nil)
	s.cfg.RunRepo = &flappingPolicyRepo{policyRunRepo: repo, failGetStageFrom: ".reEvaluatePolicy"}
	priv, _ := sf.issue(t, repo.runRow.ID)
	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, unreadableBundleMalformedLine(t), ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	if repo.stage.State != run.StageStateFailed || repo.stage.FailureReason == nil ||
		!strings.HasPrefix(*repo.stage.FailureReason, "bundle_unreadable: ") {
		t.Fatalf("stage = %q / %v, want failed with a bundle_unreadable reason", repo.stage.State, repo.stage.FailureReason)
	}
}

// TestShipTrace_UnreadableBundle_FailArmStageLookupFlap_NoTransition pins
// failUnreadableImplementBundle's own GetStage-error branch: with the stage
// unknown, an unreadable bundle leaves it exactly where it was (no
// transition at all), because advancing an unknown stage on an unreadable
// bundle could reach terminal succeeded.
func TestShipTrace_UnreadableBundle_FailArmStageLookupFlap_NoTransition(t *testing.T) {
	s, sf, repo, _ := newPolicyTraceServer(t, nil)
	s.cfg.RunRepo = &flappingPolicyRepo{policyRunRepo: repo, failGetStageFrom: ".failUnreadableImplementBundle"}
	priv, _ := sf.issue(t, repo.runRow.ID)
	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, unreadableBundleMalformedLine(t), ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	repo.mu.Lock()
	n := len(repo.transitions)
	repo.mu.Unlock()
	if n != 0 || repo.stage.State != run.StageStateDispatched {
		t.Fatalf("stage = %q after %d transition(s), want dispatched with none", repo.stage.State, n)
	}
}

// TestShipTrace_UnreadableBundle_PlanStage_RowFailsAdvanceUnchanged pins the
// non-implement fall-through: a plan stage's unreadable bundle records
// policy_evaluated passed:false bundle_unreadable, but the stage keeps the
// advancement a readable bundle gets (the control run below), because only
// an implement stage's diff, review and push are undeterminable.
func TestShipTrace_UnreadableBundle_PlanStage_RowFailsAdvanceUnchanged(t *testing.T) {
	ship := func(t *testing.T, b []byte) (*policyRunRepo, *auditFake) {
		t.Helper()
		s, sf, repo, au := newPolicyTraceServer(t, nil)
		repo.stage.Type = run.StageTypePlan
		priv, _ := sf.issue(t, repo.runRow.ID)
		if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, ""); w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		return repo, au
	}
	control, _ := ship(t, makeTestBundle(t, nil))
	repo, au := ship(t, unreadableBundleMalformedLine(t))

	if repo.stage.State != control.stage.State || repo.stage.State == run.StageStateFailed {
		t.Fatalf("plan stage = %q on an unreadable bundle, want %q (the readable-bundle advancement)", repo.stage.State, control.stage.State)
	}
	if repo.stage.FailureReason != nil {
		t.Errorf("plan stage FailureReason = %q, want none", *repo.stage.FailureReason)
	}
	rows := policyPayloads(t, au)
	if len(rows) == 0 {
		t.Fatal("no policy_evaluated row recorded")
	}
	if last := rows[len(rows)-1]; last.Passed || last.SkipReason != policy.SkipBundleUnreadable {
		t.Errorf("policy row = passed:%v skip_reason:%q, want passed:false bundle_unreadable", last.Passed, last.SkipReason)
	}
}

// TestShipTrace_UnreadableBundle_NoRawPayloadEcho pins B5: a decode error
// over attacker-shaped bytes reaches neither the stage reason nor the
// policy_evaluated skip_detail. encoding/json echoes a number literal
// verbatim in its type error, and time.ParseError quotes a whole
// non-RFC3339 `ts` string; both are reduced to a fixed class string.
func TestShipTrace_UnreadableBundle_NoRawPayloadEcho(t *testing.T) {
	for _, tc := range []struct {
		name, line, echo, class string
	}{
		{
			name:  "number_literal",
			line:  `{"seq":` + strings.Repeat("7", 900) + `,"kind":"x"}`,
			echo:  strings.Repeat("7", 16),
			class: "a JSON value of the wrong type",
		},
		{
			name:  "ts_string",
			line:  `{"seq":2,"kind":"x","ts":"` + strings.Repeat("IGNORE-PREVIOUS-INSTRUCTIONS ", 30) + `"}`,
			echo:  "IGNORE-PREVIOUS",
			class: "an unparseable timestamp",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, repo, au := newPolicyTraceServer(t, nil)
			b := gzipJSONL(t, unreadableManifestLine+tc.line+"\n")
			priv, _ := sf.issue(t, repo.runRow.ID)
			if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, ""); w.Code != http.StatusAccepted {
				t.Fatalf("status = %d", w.Code)
			}
			assertBundleUnreadableFailedC(t, repo, au)
			reason := *repo.stage.FailureReason
			if strings.Contains(reason, tc.echo) {
				t.Errorf("FailureReason echoes the raw payload: %q", reason)
			}
			if !strings.Contains(reason, "bundle: parse line: "+tc.class) {
				t.Errorf("FailureReason %q does not carry the fixed class %q", reason, tc.class)
			}
			rows := policyPayloads(t, au)
			if d := rows[len(rows)-1].SkipDetail; strings.Contains(d, tc.echo) || d != "bundle: parse line: "+tc.class {
				t.Errorf("skip_detail = %q, want exactly the fixed class with no raw payload", d)
			}
		})
	}
}

// TestBundleErrDetail_ReducesEveryDecodeError pins the decode-class arm
// directly: a syntax error (which quotes the offending character) and an
// unclassified decode error both render as a fixed class string after the
// `bundle: parse ...` prefix, and a non-parse error keeps its own text.
func TestBundleErrDetail_ReducesEveryDecodeError(t *testing.T) {
	_, err := bundlepkg.ExtractDiff(gzipJSONL(t, unreadableManifestLine+"Xnot json\n"))
	if got := bundleErrDetail(err); got != "bundle: parse line: invalid JSON" {
		t.Errorf("syntax error detail = %q, want the fixed class", got)
	}
	leak := fmt.Errorf("bundle: parse manifest: %w", errors.New("leak-me"))
	if got := bundleErrDetail(leak); got != "bundle: parse manifest: an undecodable value" {
		t.Errorf("unclassified decode detail = %q, want the fixed default class", got)
	}
	if got := bundleErrDetail(bundlepkg.ErrNoManifest); got != bundlepkg.ErrNoManifest.Error() {
		t.Errorf("non-parse detail = %q, want its own fixed text", got)
	}
}

// TestBundleErrDetail_SanitizesAndBounds pins the control-character and
// length arms of bundleErrDetail directly.
func TestBundleErrDetail_SanitizesAndBounds(t *testing.T) {
	got := bundleErrDetail(errors.New("bad\x1b[31m\x00line\n\xff"))
	for _, r := range got {
		if unicode.IsControl(r) {
			t.Fatalf("detail %q keeps a control character", got)
		}
	}
	if !utf8.ValidString(got) {
		t.Fatalf("detail %q is not valid UTF-8", got)
	}
	long := bundleErrDetail(errors.New(strings.Repeat("é", 1000)))
	if len(long) > maxBundleErrDetailBytes || !utf8.ValidString(long) {
		t.Fatalf("detail len = %d (valid=%v), want <= %d and valid UTF-8", len(long), utf8.ValidString(long), maxBundleErrDetailBytes)
	}
}

// TestShipTrace_NoDiffEvent_StillSkipPass pins the carve-out: a cleanly read
// bundle with NO git_diff event keeps passed:true no_diff_in_bundle and
// advances, rather than failing as unreadable.
func TestShipTrace_NoDiffEvent_StillSkipPass(t *testing.T) {
	s, sf, repo, au := newPolicyTraceServer(t, nil)
	priv, _ := sf.issue(t, repo.runRow.ID)
	if w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, makeTestBundle(t, nil), ""); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d", w.Code)
	}
	if repo.stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", repo.stage.State)
	}
	rows := policyPayloads(t, au)
	if len(rows) != 1 || !rows[0].Passed || rows[0].SkipReason != policy.SkipNoDiffInBundle {
		t.Fatalf("policy rows = %+v, want one passed:true no_diff_in_bundle", rows)
	}
}

// --- #5535 slice 1: verify-pin clause, stage_state and stage_failure_kind ---

// traceTimeFailureGolden is testdata/wire/trace_time_failure_reasons.json.
type traceTimeFailureGolden struct {
	ExampleSHA string `json:"example_sha"`
	RunID      string `json:"run_id"`
	StageID    string `json:"stage_id"`
	VerifyRef  string `json:"verify_ref"`
	Reasons    []struct {
		Arm             string `json:"arm"`
		FailureCategory string `json:"failure_category"`
		ReasonTemplate  string `json:"reason_template"`
	} `json:"reasons"`
}

func readTraceTimeFailureGolden(t *testing.T) traceTimeFailureGolden {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "trace_time_failure_reasons.json"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var g traceTimeFailureGolden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatalf("golden is not JSON: %v", err)
	}
	return g
}

// reason returns arm's rendered reason (with the clause) and its category.
func (g traceTimeFailureGolden) reason(t *testing.T, arm string) (string, string) {
	t.Helper()
	for _, r := range g.Reasons {
		if r.Arm == arm {
			return strings.ReplaceAll(r.ReasonTemplate, "<sha>", g.ExampleSHA), r.FailureCategory
		}
	}
	t.Fatalf("golden has no %q reason", arm)
	return "", ""
}

// clause is the verify-pin clause the golden's reasons end with.
func (g traceTimeFailureGolden) clause() string {
	return "; verified head " + g.ExampleSHA + " pinned at " + g.VerifyRef
}

// withVerifyPin rewrites line 1 (the manifest) of a gzipped bundle to
// declare verify_pin_head_sha = sha and, when pushFixup, push_fixup:true,
// leaving every later line byte-identical (a malformed later line stays
// malformed).
func withVerifyPin(t *testing.T, b []byte, sha string, pushFixup bool) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	first, rest, _ := bytes.Cut(raw, []byte("\n"))
	var line map[string]json.RawMessage
	if err := json.Unmarshal(first, &line); err != nil {
		t.Fatalf("line 1 is not JSON: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(line["data"], &data); err != nil {
		t.Fatalf("manifest data: %v", err)
	}
	data["verify_pin_head_sha"] = sha
	if pushFixup {
		data["push_fixup"] = true
	}
	line["data"], _ = json.Marshal(data)
	newFirst, _ := json.Marshal(line)
	return gzipJSONL(t, string(newFirst)+"\n"+string(rest))
}

// decodeTraceAccepted decodes a 202 trace body into the response struct and
// the raw key set, so a test can tell an omitted field from an empty one.
func decodeTraceAccepted(t *testing.T, body []byte) (traceUploadResponse, map[string]json.RawMessage) {
	t.Helper()
	var resp traceUploadResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode 202: %v\n%s", err, body)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		t.Fatal(err)
	}
	return resp, keys
}

// setTraceIDs re-keys the policy fixture's run and stage to fixed ids, so
// the rendered reason can be compared with the golden byte for byte.
func setTraceIDs(t *testing.T, repo *policyRunRepo, runID, stageID string) {
	t.Helper()
	repo.runRow.ID = uuid.MustParse(runID)
	repo.stage.RunID = repo.runRow.ID
	repo.stage.ID = uuid.MustParse(stageID)
}

// traceTimeArmFixture builds one of the six trace-time failure arms of
// handleShipTrace over the fixed golden ids, returning the server and the
// bundle (with no verify pin declared) that drives that arm.
func traceTimeArmFixture(t *testing.T, arm string, g traceTimeFailureGolden) (*Server, *signingFake, *policyRunRepo, []byte) {
	t.Helper()
	var (
		s    *Server
		sf   *signingFake
		repo *policyRunRepo
		b    []byte
	)
	switch arm {
	case "bundle_unreadable":
		var au *auditFake
		s, sf, repo, au = newPolicyTraceServer(t, nil)
		repo.runRow.State = run.StateRunning
		s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: repo, Audit: au}
		b = unreadableBundleMalformedLine(t)
	case "no_diff_captured":
		s, sf, repo, _ = newPolicyTraceServer(t, nil)
		repo.runRow.WorkflowSpec = []byte(testWorkflowSpecRequireTests)
		b = makeTestBundle(t, []map[string]string{})
	case "verify_infra_tempfail":
		changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
		s, sf, repo, _ = newVerifyTempFailTraceServer(t, testWorkflowSpecRequireVerification, changed)
		b = makeTestBundleWithGateEvidence(t, changed, verifyTempFailEvidence())
	case "verify_gate_no_verdict":
		changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
		s, sf, repo, _ = newVerifyTempFailTraceServer(t, testWorkflowSpecRequireVerification, changed)
		b = makeTestBundleWithGateEvidence(t, changed, noVerdictEvidence(-1, verifyNoVerdictRefused))
	case "diff_coverage_not_measured":
		changed := []map[string]string{{"path": "backend/main.go", "status": "M"}}
		s, sf, repo, _ = newVerifyTempFailTraceServer(t, testWorkflowSpecRequireDiffCoverage, changed)
		b = makeTestBundleWithGateEvidence(t, changed,
			diffCoverageGateEvidence(t, readWireGolden(t, "diff_coverage_not_measured_evidence.json"), "passed"))
	case "policy_violations":
		violating := []map[string]string{{"path": "infra/terraform.tf", "status": "M"}}
		s, sf, repo, _ = newPolicyTraceServer(t, violating)
		b = makeTestBundle(t, violating)
	default:
		t.Fatalf("unknown arm %q", arm)
	}
	setTraceIDs(t, repo, g.RunID, g.StageID)
	return s, sf, repo, b
}

// TestShipTrace_TraceTimeFailure_ReasonsMatchWireGolden pins every trace-time
// failure arm (#5535): with a verify pin declared in the signed manifest the
// stored reason equals the golden (base reason plus the clause), with no pin
// or a fix-up manifest (Y7) it is the base reason byte for byte, and the 202
// reports stage_state failed with stage_failure_kind trace_rejected in every
// case. The bundle_unreadable fixture's line 2 is malformed, so the clause is
// rendered only because verifyPinClause reads line 1 alone (PeekManifest).
func TestShipTrace_TraceTimeFailure_ReasonsMatchWireGolden(t *testing.T) {
	g := readTraceTimeFailureGolden(t)
	for _, arm := range []string{"bundle_unreadable", "no_diff_captured", "verify_infra_tempfail", "verify_gate_no_verdict", "diff_coverage_not_measured", "policy_violations"} {
		want, wantCat := g.reason(t, arm)
		if !strings.HasSuffix(want, g.clause()) {
			t.Fatalf("%s: golden reason does not end with the clause %q", arm, g.clause())
		}
		base := strings.TrimSuffix(want, g.clause())
		for _, tc := range []struct {
			name       string
			pin        bool
			pushFixup  bool
			wantReason string
		}{
			{"pin declared", true, false, want},
			{"no pin", false, false, base},
			{"fix-up manifest omits the clause", true, true, base},
		} {
			t.Run(arm+"/"+tc.name, func(t *testing.T) {
				s, sf, repo, b := traceTimeArmFixture(t, arm, g)
				if tc.pin {
					b = withVerifyPin(t, b, g.ExampleSHA, tc.pushFixup)
				}
				priv, _ := sf.issue(t, repo.runRow.ID)
				w := shipRequest(t, s, repo.runRow.ID, repo.stage.ID, "raw", priv, b, "")
				if w.Code != http.StatusAccepted {
					t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
				}
				if repo.stage.State != run.StageStateFailed {
					t.Fatalf("stage state = %q (reason %v), want failed", repo.stage.State, repo.stage.FailureReason)
				}
				if repo.stage.FailureCategory == nil || string(*repo.stage.FailureCategory) != wantCat {
					t.Errorf("FailureCategory = %v, want %s", repo.stage.FailureCategory, wantCat)
				}
				if repo.stage.FailureReason == nil || *repo.stage.FailureReason != tc.wantReason {
					t.Errorf("FailureReason =\n  %v\nwant\n  %q", derefReason(repo.stage.FailureReason), tc.wantReason)
				}
				resp, _ := decodeTraceAccepted(t, w.Body.Bytes())
				if resp.StageState != string(run.StageStateFailed) || resp.StageFailureKind != traceFailureKindTraceRejected {
					t.Errorf("202 stage_state/stage_failure_kind = %q/%q, want failed/trace_rejected", resp.StageState, resp.StageFailureKind)
				}
			})
		}
	}
}

func derefReason(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// TestVerifyPinClause_MatchesSharedClauseFixture pins the clause text to the
// `verify` entry of testdata/wire/implement_failure_reason_clauses.json, the
// fixture the mcpserver checkpoint-ref extractor and the runner's own -verify
// clause producer are pinned against.
func TestVerifyPinClause_MatchesSharedClauseFixture(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "implement_failure_reason_clauses.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		ExampleSHA        string `json:"example_sha"`
		CheckpointClauses []struct {
			Kind           string `json:"kind"`
			RunID          string `json:"run_id"`
			StageID        string `json:"stage_id"`
			ClauseTemplate string `json:"clause_template"`
		} `json:"checkpoint_clauses"`
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	for _, c := range fx.CheckpointClauses {
		if c.Kind != "verify" {
			continue
		}
		bundle := withVerifyPin(t, makeTestBundle(t, nil), fx.ExampleSHA, false)
		got := verifyPinClause(bundle, uuid.MustParse(c.RunID), uuid.MustParse(c.StageID))
		if want := strings.ReplaceAll(c.ClauseTemplate, "<sha>", fx.ExampleSHA); got != want {
			t.Fatalf("verifyPinClause = %q, want the shared fixture's verify clause %q", got, want)
		}
		return
	}
	t.Fatal("implement_failure_reason_clauses.json has no verify clause")
}

// TestVerifyPinClause_Shapes pins the fail-open naming rules: only a 40- or
// 64-character lowercase hex claim renders, a fix-up manifest renders nothing
// (Y7), and an unreadable line 1 renders nothing.
func TestVerifyPinClause_Shapes(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	ref := "refs/fishhawk/checkpoints/" + runID.String() + "/" + stageID.String() + "-verify"
	sha40 := strings.Repeat("ab", 20)
	sha64 := strings.Repeat("cd", 32)
	for _, tc := range []struct {
		name string
		b    []byte
		want string
	}{
		{"sha1", withVerifyPin(t, makeTestBundle(t, nil), sha40, false), "; verified head " + sha40 + " pinned at " + ref},
		{"sha256", withVerifyPin(t, makeTestBundle(t, nil), sha64, false), "; verified head " + sha64 + " pinned at " + ref},
		{"malformed line 2 still names it", withVerifyPin(t, unreadableBundleMalformedLine(t), sha40, false), "; verified head " + sha40 + " pinned at " + ref},
		{"39 characters", withVerifyPin(t, makeTestBundle(t, nil), sha40[:39], false), ""},
		{"41 characters", withVerifyPin(t, makeTestBundle(t, nil), sha40+"a", false), ""},
		{"non-hex", withVerifyPin(t, makeTestBundle(t, nil), strings.Repeat("g", 40), false), ""},
		{"uppercase hex", withVerifyPin(t, makeTestBundle(t, nil), strings.ToUpper(sha40), false), ""},
		{"injection tail", withVerifyPin(t, makeTestBundle(t, nil), sha40+"; rm -rf /", false), ""},
		{"empty claim", makeTestBundle(t, nil), ""},
		{"push_fixup", withVerifyPin(t, makeTestBundle(t, nil), sha40, true), ""},
		{"corrupt gzip", []byte("not gzip"), ""},
		{"non-manifest line 1", gzipJSONL(t, `{"seq":1,"kind":"raw","data":{"verify_pin_head_sha":"`+sha40+`"}}`+"\n"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := verifyPinClause(tc.b, runID, stageID); got != tc.want {
				t.Errorf("verifyPinClause = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTraceStageFailureKind pins the W1 classification table: the five
// trace-time arms are trace_rejected, the #877 gating reject is
// implement_review_rejected, and anything else (an agent category-A reason, a
// runner /pull-request reason, a non-failed stage, a nil reason) is "".
func TestTraceStageFailureKind(t *testing.T) {
	failed := func(reason string) *run.Stage {
		return &run.Stage{State: run.StageStateFailed, FailureReason: &reason}
	}
	running := policyViolationsTraceReason
	for _, tc := range []struct {
		name  string
		stage *run.Stage
		want  string
	}{
		{"bundle_unreadable", failed(bundleUnreadableTraceReason(errors.New("bundle: x"))), traceFailureKindTraceRejected},
		{"no_diff_captured", failed(noDiffCapturedTraceReason), traceFailureKindTraceRejected},
		{"verify_infra_tempfail", failed(verifyInfraTempFailTraceReason), traceFailureKindTraceRejected},
		{"verify_gate_no_verdict", failed(verifyGateNoVerdictTraceReason(verifyNoVerdictRefused)), traceFailureKindTraceRejected},
		{"policy violations with clause", failed(policyViolationsTraceReason + "; verified head " + strings.Repeat("a", 40) + " pinned at x"), traceFailureKindTraceRejected},
		{"gating reject", failed(implementReviewGatingRejectReason), traceFailureKindImplementReviewRejected},
		{"agent category A", failed(`verify command "scripts/verify-change" still failing after 2 iteration(s): boom`), ""},
		{"runner pull-request report", failed("commit+push: push rejected"), ""},
		{"nil reason", &run.Stage{State: run.StageStateFailed}, ""},
		{"running stage", &run.Stage{State: run.StageStateRunning, FailureReason: &running}, ""},
		{"nil stage", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := traceStageFailureKind(tc.stage); got != tc.want {
				t.Errorf("traceStageFailureKind = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestShipTrace_HeldOversizedLineStage_ReportsRunning: a push_and_open_pr
// stage whose bundle carries a ~5 MiB event line (the #5535 incident shape)
// is held for its PR, and the 202 says so with stage_state running and no
// stage_failure_kind.
func TestShipTrace_HeldOversizedLineStage_ReportsRunning(t *testing.T) {
	rr := newOrchestratorRepo()
	art := newFakeArtifactRepo()
	sf := newSigningFake()
	au := newAuditFake()
	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = []byte(testWorkflowSpec)
	planStage := rr.seedStage(runRow.ID, 0, run.StageStateSucceeded)
	seedPlanArtifactForRun(t, art, planStage.ID, 15)
	implStage := rr.seedStage(runRow.ID, 1, run.StageStateDispatched)
	implStage.Type = run.StageTypeImplement
	implStage.RequiresApproval = true
	priv, _ := sf.issue(t, runRow.ID)

	big, err := json.Marshal(map[string]any{"seq": 5, "kind": "agent_output", "data": map[string]string{"text": strings.Repeat("x", 5*1024*1024)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(big) <= 4*1024*1024 {
		t.Fatalf("fixture line = %d bytes, want over the old 4 MiB cap", len(big))
	}
	files := `[{"path":"file0.go","status":"modified"}]`
	b := gateBundle(t, bundlepkg.Manifest{BundleSchema: "v1", PushAndOpenPR: true, VerifyPinHeadSHA: strings.Repeat("a", 40)},
		string(big)+"\n"+`{"seq":6,"kind":"git_diff","data":{"files":`+files+`,"num_files":1}}`+"\n")
	s := New(Config{
		Addr: "127.0.0.1:0", SigningRepo: sf, TraceStore: newTraceStoreFake(),
		AuditRepo: au, RunRepo: rr, ArtifactRepo: art,
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, b, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	resp, keys := decodeTraceAccepted(t, w.Body.Bytes())
	if resp.StageState != string(run.StageStateRunning) {
		t.Fatalf("202 stage_state = %q, want running (held for the PR)", resp.StageState)
	}
	if _, ok := keys["stage_failure_kind"]; ok {
		t.Errorf("202 carries stage_failure_kind on a held stage: %s", w.Body.String())
	}
}

// TestShipTrace_StageStateOmittedForOtherRunOrLookupError pins W7 as defense
// in depth on writeTraceAccepted (after #5587 made handleShipTrace refuse
// foreign and missing stages before any side effect): writeTraceAccepted
// reports stage_state and stage_failure_kind only for a stage that belongs to
// the URL's run. A stage seeded FAILED with a trace-time reason under ANOTHER
// run id gets neither field, and so does a failed stage lookup.
func TestShipTrace_StageStateOmittedForOtherRunOrLookupError(t *testing.T) {
	assertOmitted := func(t *testing.T, w []byte) {
		t.Helper()
		_, keys := decodeTraceAccepted(t, w)
		for _, k := range []string{"stage_state", "stage_failure_kind"} {
			if _, ok := keys[k]; ok {
				t.Errorf("202 carries %s: %s", k, w)
			}
		}
	}
	t.Run("stage of another run", func(t *testing.T) {
		clean := []map[string]string{{"path": "backend/main.go", "status": "M"}}
		s, _, repo, _ := newPolicyTraceServer(t, clean)
		reason := policyViolationsTraceReason
		cat := run.FailureB
		repo.stage.RunID = uuid.New()
		repo.stage.State = run.StageStateFailed
		repo.stage.FailureReason = &reason
		repo.stage.FailureCategory = &cat
		if got, err := repo.GetStage(t.Context(), repo.stage.ID); err != nil || got.State == "" {
			t.Fatalf("fixture: stage lookup = %v, %v; want a readable stage so only the RunID guard omits the fields", got, err)
		}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+repo.runRow.ID.String()+"/trace", nil)
		s.writeTraceAccepted(w, req, repo.runRow.ID, repo.stage.ID, tracestore.VariantRaw, strings.Repeat("a", 64))
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		assertOmitted(t, w.Body.Bytes())
	})
	t.Run("stage lookup error", func(t *testing.T) {
		clean := []map[string]string{{"path": "backend/main.go", "status": "M"}}
		s, _, repo, _ := newPolicyTraceServer(t, clean)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+repo.runRow.ID.String()+"/trace", nil)
		s.writeTraceAccepted(w, req, repo.runRow.ID, uuid.New(), tracestore.VariantRaw, strings.Repeat("a", 64))
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		assertOmitted(t, w.Body.Bytes())
	})
}

// TestTraceUploadResponse_MatchesWireGolden is the backend end of the trace
// 202 seam: traceUploadResponse marshals to exactly
// testdata/wire/trace_upload_response.json, which runner/internal/upload's
// TestShipTrace_DecodesTraceUploadResponseGolden decodes into ShipResult.
func TestTraceUploadResponse_MatchesWireGolden(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "trace_upload_response.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(golden, &want); err != nil {
		t.Fatal(err)
	}
	resp := traceUploadResponse{
		RunID:            uuid.MustParse("8d3f6c2a-41b7-4e59-9a0c-7f15e2b3d904"),
		StageID:          uuid.MustParse("c5e1a9b7-2f48-4d63-8b0e-19a7d4c6f203"),
		Variant:          "raw",
		ContentHash:      "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		StageState:       string(run.StageStateFailed),
		StageFailureKind: traceFailureKindTraceRejected,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("traceUploadResponse marshals to %s, want the golden %s", b, golden)
	}
}
