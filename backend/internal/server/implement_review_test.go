package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// runImplementReviewLoop is the count-form test entry retained for callers
// written against the pre-#955 signature (an agent count instead of resolved
// invocations — today TestImplementReviewLoop_RepublishesAuditCompleteWhenReviewLands
// in trace_test.go). It expands the bare count into default-reviewer
// invocations exactly as resolveReviewerInvocations does for the count form,
// then delegates to runImplementReviewInvocations.
func (s *Server) runImplementReviewLoop(ctx context.Context, runID, stageID uuid.UUID, agents int, authority planreview.AuthorityMode, promptText, authorModel string) bool {
	invocations := make([]reviewerInvocation, agents)
	for i := range invocations {
		invocations[i] = reviewerInvocation{reviewer: s.defaultPlanReviewer()}
	}
	// roundSeq 0 (#3593): the count-form test entry seeds no started row, so
	// its verdicts carry no recorded round key — byte-identical to pre-#3593.
	return s.runImplementReviewInvocations(ctx, runID, stageID, invocations, authority, promptText, authorModel, "", "", s.cfg.ReviewBudget, "", 0)
}

// Implement-stage workflow specs with reviewers config. The implement
// stage carries no constraints so the trace handler's policy re-eval
// passes and reaches the implement-review hook (ADR-027 impl 2/2).
var (
	specImplementGatingReviewers = []byte(`version: "0.3"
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
        reviewers:
          agent: 1
          human: 0
`)

	specImplementAdvisoryReviewers = []byte(`version: "0.3"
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
        reviewers:
          agent: 1
          human: 1
`)

	// specImplementGatingReviewersV1ReviewTimeout is a workflow-v1 spec whose
	// implement-stage gating reviewers block declares a per-stage review_timeout
	// (47s) — observably distinct from the deployment-default floor the #1494
	// e2e test pins.
	specImplementGatingReviewersV1ReviewTimeout = []byte(`version: "1.0"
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
        reviewers:
          agent: 1
          human: 0
          review_timeout: 47s
`)
)

// newImplementReviewServer wires an orchestratorRepo seeded with a
// succeeded plan stage (carrying a plan artifact) and a dispatched
// implement stage requiring approval, plus the given reviewer and spec.
// Returns the server, signing fake, audit fake, run repo, and the
// implement stage so callers can assert its post-trace state.
func newImplementReviewServer(t *testing.T, reviewer PlanReviewer, workflowSpec []byte) (
	*Server, *signingFake, *auditFake, *orchestratorRepo, *run.Run, *run.Stage,
) {
	t.Helper()
	return newImplementReviewServerWithSet(t, singleReviewerSet{reviewer}, workflowSpec)
}

// newImplementReviewServerWithSet is the ReviewerSet-injecting variant of
// newImplementReviewServer for heterogeneous reviewers.agents tests (#955).
func newImplementReviewServerWithSet(t *testing.T, set ReviewerSet, workflowSpec []byte) (
	*Server, *signingFake, *auditFake, *orchestratorRepo, *run.Run, *run.Stage,
) {
	t.Helper()
	rr := newOrchestratorRepo()
	art := newFakeArtifactRepo()
	sf := newSigningFake()
	ts := newTraceStoreFake()
	au := newAuditFake()

	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = workflowSpec
	runRow.Repo = "kuhlman-labs/example"

	planStage := rr.seedStage(runRow.ID, 0, run.StageStateSucceeded)
	seedBudgetPlanArtifact(t, art, planStage.ID, &plan.Plan{
		PlanVersion:                "standard_v1",
		Summary:                    "Add foo helper",
		PredictedRuntimeMinutes:    10,
		PredictedRuntimeConfidence: plan.RuntimeConfidenceMedium,
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
			},
		},
	})

	implStage := rr.seedStage(runRow.ID, 1, run.StageStateDispatched)
	implStage.Type = run.StageTypeImplement
	implStage.RequiresApproval = true

	s := New(Config{
		Addr:          "127.0.0.1:0",
		SigningRepo:   sf,
		TraceStore:    ts,
		AuditRepo:     au,
		RunRepo:       rr,
		ArtifactRepo:  art,
		PlanReviewers: set,
	})
	return s, sf, au, rr, runRow, implStage
}

// implementDiffBundle builds a trace bundle carrying a git_diff event so
// bundle.ExtractDiff yields the given changed files.
func implementDiffBundle(t *testing.T, files []map[string]string) []byte {
	t.Helper()
	return makeTestBundle(t, files)
}

// implementDiffBundleWithPatch builds a trace bundle whose git_diff
// event carries both the name-status file list AND the unified-diff
// patch text, so the trace handler threads diff.Patch into the
// implement-review prompt (#585).
func implementDiffBundleWithPatch(t *testing.T, files []map[string]string, patch string) []byte {
	t.Helper()
	var raw bytes.Buffer
	manifest, _ := json.Marshal(map[string]any{"bundle_schema": "v1"})
	manifestLine, _ := json.Marshal(map[string]any{"seq": 1, "kind": "manifest", "data": json.RawMessage(manifest)})
	raw.Write(manifestLine)
	raw.WriteByte('\n')

	payload, _ := json.Marshal(map[string]any{
		"kind":      "name_status",
		"base_ref":  "origin/main",
		"files":     files,
		"num_files": len(files),
		"patch":     patch,
	})
	diffLine, _ := json.Marshal(map[string]any{
		"seq": 2, "kind": "git_diff", "data": json.RawMessage(payload),
	})
	raw.Write(diffLine)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()
	return gz.Bytes()
}

// implementDiffBundleWithScopeDrift builds a trace bundle carrying BOTH a
// git_diff event and a scope_drift policy_event, so bundle.ExtractScopeDrift
// yields the given undeclared paths alongside the scoped diff. Used by the
// cross-boundary test that proves the drift list reaches the reviewer prompt
// end-to-end (#695).
func implementDiffBundleWithScopeDrift(t *testing.T, files []map[string]string, drift []string) []byte {
	t.Helper()
	var raw bytes.Buffer
	manifest, _ := json.Marshal(map[string]any{"bundle_schema": "v1"})
	manifestLine, _ := json.Marshal(map[string]any{"seq": 1, "kind": "manifest", "data": json.RawMessage(manifest)})
	raw.Write(manifestLine)
	raw.WriteByte('\n')

	diffPayload, _ := json.Marshal(map[string]any{
		"kind":      "name_status",
		"base_ref":  "origin/main",
		"files":     files,
		"num_files": len(files),
	})
	diffLine, _ := json.Marshal(map[string]any{
		"seq": 2, "kind": "git_diff", "data": json.RawMessage(diffPayload),
	})
	raw.Write(diffLine)
	raw.WriteByte('\n')

	driftPayload, _ := json.Marshal(map[string]any{
		"check":      "scope_drift",
		"outcome":    "excluded",
		"undeclared": drift,
	})
	driftLine, _ := json.Marshal(map[string]any{
		"seq": 3, "kind": "policy_event", "data": json.RawMessage(driftPayload),
	})
	raw.Write(driftLine)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()
	return gz.Bytes()
}

// implementFixupBundleWithHeadSHA builds a push_fixup implement bundle (so the
// forward-gate keeps the stage in `running` across uploads, like a fix-up
// re-dispatch / a retried raw upload) carrying a git_diff AND a verify_run
// event with the given committed-tree head_sha. The head_sha is the #797
// implement-review dedup key: raw and redacted variants of one pack carry the
// same value, while a re-pack carries a new one.
func implementFixupBundleWithHeadSHA(t *testing.T, fileCount int, headSHA string) []byte {
	t.Helper()
	var raw bytes.Buffer
	manifest, _ := json.Marshal(bundle.Manifest{BundleSchema: "v1", PushFixup: true})
	manifestLine, _ := json.Marshal(map[string]any{"seq": 1, "kind": "manifest", "data": json.RawMessage(manifest)})
	raw.Write(manifestLine)
	raw.WriteByte('\n')

	files := make([]map[string]string, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		files = append(files, map[string]string{"path": fmt.Sprintf("file%d.go", i), "status": "modified"})
	}
	diffPayload, _ := json.Marshal(map[string]any{
		"kind": "name_status", "base_ref": "origin/main", "files": files, "num_files": fileCount,
	})
	diffLine, _ := json.Marshal(map[string]any{"seq": 2, "kind": "git_diff", "data": json.RawMessage(diffPayload)})
	raw.Write(diffLine)
	raw.WriteByte('\n')

	verifyPayload, _ := json.Marshal(map[string]any{
		"command": "go build ./...", "head_sha": headSHA, "exit_code": 0, "output": "", "outcome": "passed",
	})
	verifyLine, _ := json.Marshal(map[string]any{"seq": 3, "kind": "verify_run", "data": json.RawMessage(verifyPayload)})
	raw.Write(verifyLine)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()
	return gz.Bytes()
}

// implementPushGatedBundleWithHeadSHA is the #2884 sibling of
// implementFixupBundleWithHeadSHA: identical shape and the same (stage_id,
// head_sha) #797 dedup key, but a PushToSharedBranch manifest (a decomposed
// child) instead of PushFixup. It forward-gates IDENTICALLY — childPushGated
// keeps the stage in `running` across uploads — WITHOUT being a push_fixup, so
// it still dispatches the trace-time implement review that control 2 now
// suppresses for push_fixup. The two #797/#788 dedup tests borrow it for the
// forward gate so they keep asserting exactly what they assert.
func implementPushGatedBundleWithHeadSHA(t *testing.T, fileCount int, headSHA string) []byte {
	t.Helper()
	var raw bytes.Buffer
	manifest, _ := json.Marshal(bundle.Manifest{BundleSchema: "v1", PushToSharedBranch: true})
	manifestLine, _ := json.Marshal(map[string]any{"seq": 1, "kind": "manifest", "data": json.RawMessage(manifest)})
	raw.Write(manifestLine)
	raw.WriteByte('\n')

	files := make([]map[string]string, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		files = append(files, map[string]string{"path": fmt.Sprintf("file%d.go", i), "status": "modified"})
	}
	diffPayload, _ := json.Marshal(map[string]any{
		"kind": "name_status", "base_ref": "origin/main", "files": files, "num_files": fileCount,
	})
	diffLine, _ := json.Marshal(map[string]any{"seq": 2, "kind": "git_diff", "data": json.RawMessage(diffPayload)})
	raw.Write(diffLine)
	raw.WriteByte('\n')

	verifyPayload, _ := json.Marshal(map[string]any{
		"command": "go build ./...", "head_sha": headSHA, "exit_code": 0, "output": "", "outcome": "passed",
	})
	verifyLine, _ := json.Marshal(map[string]any{"seq": 3, "kind": "verify_run", "data": json.RawMessage(verifyPayload)})
	raw.Write(verifyLine)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()
	return gz.Bytes()
}

// implementDiffBundleWithGateEvidence builds a trace bundle carrying BOTH a
// git_diff event and a runner-shaped gate_evidence event (#963) whose
// verify_run digest FAILED with a [build failed] tail. Used by the
// cross-boundary test proving the gate evidence reaches the reviewer prompt
// end-to-end. The payload JSON here is the lockstep runner↔backend wire
// contract — field names must match the runner's composeGateEvidence.
func implementDiffBundleWithGateEvidence(t *testing.T, files []map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	manifest, _ := json.Marshal(map[string]any{"bundle_schema": "v1"})
	manifestLine, _ := json.Marshal(map[string]any{"seq": 1, "kind": "manifest", "data": json.RawMessage(manifest)})
	raw.Write(manifestLine)
	raw.WriteByte('\n')

	diffPayload, _ := json.Marshal(map[string]any{
		"kind":      "name_status",
		"base_ref":  "origin/main",
		"files":     files,
		"num_files": len(files),
	})
	diffLine, _ := json.Marshal(map[string]any{
		"seq": 2, "kind": "git_diff", "data": json.RawMessage(diffPayload),
	})
	raw.Write(diffLine)
	raw.WriteByte('\n')

	evidencePayload, _ := json.Marshal(map[string]any{
		"verify_runs": []map[string]any{
			{
				"command":     "scripts/test",
				"head_sha":    "abc123",
				"tree_sha":    "def456",
				"exit_code":   2,
				"outcome":     "failed",
				"output_tail": "FAIL\tgithub.com/kuhlman-labs/fishhawk/backend/internal/foo [build failed]",
			},
		},
		"verify_summary": map[string]any{
			"outcome": "failed", "iterations": 1, "max_iterations": 3,
		},
		"scope_facts": map[string]any{
			"declared_files": 2, "staged_files": 1,
			"undeclared_paths": []string{"backend/internal/foo/helper.go"},
			"undeclared_categorized": []map[string]any{
				{"path": "backend/internal/foo/helper.go", "category": "A", "disposition": "excluded_from_commit"},
			},
		},
	})
	evidenceLine, _ := json.Marshal(map[string]any{
		"seq": 3, "kind": "gate_evidence", "data": json.RawMessage(evidencePayload),
	})
	raw.Write(evidenceLine)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()
	return gz.Bytes()
}

// TestShipTrace_ImplementReview_GateEvidenceThreadedIntoPrompt is the
// cross-boundary integration test for #963: a real trace bundle carrying a
// gate_evidence event with a FAILING verify_run digest ships through
// handleShipTrace (the raw-variant implement-review hook), and the captured
// reviewer prompt renders the '### Gate evidence' section naming the
// [build failed] tail with the binding outrank guidance — proving the
// bundle-reader → trace-handler → prompt-render seam end-to-end (the run
// 07bce059 gap: a reviewer producing a text-level verdict about a head the
// gates already knew did not compile). Per-layer units miss this seam.
func TestShipTrace_ImplementReview_GateEvidenceThreadedIntoPrompt(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundleWithGateEvidence(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		"### Gate evidence (machine-verified — outranks text-level findings)",
		"outcome: failed (exit code 2)",
		"[build failed]",
		"name it FIRST in `concerns`",
		"Verify summary: outcome=failed (iterations 1/3)",
		"- declared scope.files: 2",
		"- files staged into the commit: 1",
		// The per-path drift category (#991) crosses the wire-decode →
		// server-map → render seam intact.
		"- backend/internal/foo/helper.go (category A: agent edit to a tracked file EXCLUDED from the commit — " +
			"the pushed head may be missing a required change)",
		// The softened non-goals preamble defers to the evidence section.
		"Mechanical correctness is reported by the deterministic gates in the 'Gate evidence' section below",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q from threaded gate evidence:\n%s", want, got)
		}
	}
}

// erroringScopeAmendmentRepo is a minimal scopeamendment.Repository whose
// lookups all fail, driving the #2820 fail-open contract at the end-to-end layer:
// a failing child amendment lookup must still yield a DISPATCHED implement review
// (nothing downstream treats the resolver's nil as fatal). It is NOT a copy of
// the stateful fakeScopeAmendmentRepo — it is a distinct error stub.
type erroringScopeAmendmentRepo struct{}

func (erroringScopeAmendmentRepo) Create(context.Context, scopeamendment.CreateParams) (*scopeamendment.Amendment, error) {
	return nil, errors.New("scopeamendment unavailable")
}
func (erroringScopeAmendmentRepo) GetByID(context.Context, uuid.UUID) (*scopeamendment.Amendment, error) {
	return nil, errors.New("scopeamendment unavailable")
}
func (erroringScopeAmendmentRepo) ListByRun(context.Context, uuid.UUID) ([]*scopeamendment.Amendment, error) {
	return nil, errors.New("scopeamendment unavailable")
}
func (erroringScopeAmendmentRepo) CountByStage(context.Context, uuid.UUID) (int, error) {
	return 0, errors.New("scopeamendment unavailable")
}
func (erroringScopeAmendmentRepo) Decide(context.Context, scopeamendment.DecideParams) (*scopeamendment.Amendment, error) {
	return nil, errors.New("scopeamendment unavailable")
}

var _ scopeamendment.Repository = erroringScopeAmendmentRepo{}

// TestShipTrace_ImplementReview_ChildScopeAmendment_RolledUp is the #2820
// cross-boundary regression test the done-means names: a decomposed PARENT ships
// its consolidated implement bundle, one of whose changed files was authorized by
// an APPROVED mid-stage amendment on a fan-out CHILD (a path NOT in the parent's
// plan scope.files). The captured review prompt must name the child slice
// authorization as in-scope / NOT drift AND fold the path under
// child-scope-amendment in the Declared-scope provenance block, rather than
// leaving it as an unexplained residual (#2237, #2239). Crosses server resolver →
// Trigger → rendered prompt, a seam the per-layer units do not exercise.
func TestShipTrace_ImplementReview_ChildScopeAmendment_RolledUp(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, rr, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	sar := newFakeScopeAmendmentRepo()
	s.cfg.ScopeAmendmentRepo = sar
	// A fan-out child of the parent run holding an APPROVED amendment for a path
	// that appears in the consolidated diff but NOT the parent's plan scope.
	child := rr.seedDecomposedChild(runRow.ID, 4, run.StateSucceeded)
	amID := seedAmendment(sar, child.ID, scopeamendment.StatusApproved, "backend/internal/foo/childonly.go")

	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
		{"path": "backend/internal/foo/childonly.go", "status": "A"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		// The review section, its NOT-drift and no-ratification instructions.
		"### Scope authorized by child slice amendments (decomposed parent — in-scope, NOT drift)",
		"backend/internal/foo/childonly.go (authorized by approved amendment " + amID.String() +
			" on child slice 4, child run " + child.ID.String() + ")",
		"Do NOT record a scope-drift concern for any of them",
		"do NOT ask for a ratification amendment at parent level",
		// The Declared-scope provenance fold with its Detail — the path is folded
		// under child-scope-amendment, NOT counted as an unexplained residual.
		"backend/internal/foo/childonly.go (folded: child-scope-amendment) (authorized by approved amendment " +
			amID.String() + " on child slice 4, child run " + child.ID.String() + ")",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q:\n%s", want, got)
		}
	}
}

// TestShipTrace_ImplementReview_ChildScopeAmendment_ListError_ReviewStillDispatches
// is the #2820 C2 end-to-end degrade assertion: a failing child amendment lookup
// must NOT block the parent's implement review — the review still DISPATCHES and
// the child-amendment section is simply ABSENT. This verifies the degrade at the
// layer the criterion names (the dispatched review), not just that the resolver
// returns nil.
func TestShipTrace_ImplementReview_ChildScopeAmendment_ListError_ReviewStillDispatches(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, rr, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	s.cfg.ScopeAmendmentRepo = erroringScopeAmendmentRepo{} // every amendment lookup fails
	rr.seedDecomposedChild(runRow.ID, 0, run.StateSucceeded)

	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
		{"path": "backend/internal/foo/childonly.go", "status": "A"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("review must still dispatch under a failing amendment lookup; reviewer invoked %d times, want 1",
			len(reviewer.calls))
	}
	if strings.Contains(reviewer.calls[0], "### Scope authorized by child slice amendments") {
		t.Errorf("child-amendment section must be ABSENT when the amendment lookup fails:\n%s", reviewer.calls[0])
	}
}

// TestShipTrace_ImplementReview_NoGateEvidence_PromptUnchanged asserts the
// fail-open contract (#963): a bundle WITHOUT a gate_evidence event (every
// pre-#963 bundle, every no-gate stage) dispatches the review with no Gate
// evidence section — absent evidence never blocks or alters the dispatch. Per
// ADR-059 / #1883 that no-evidence dispatch now threads the inverted default:
// the captured reviewer prompt carries the no-evidence preamble and the
// enabled correctness lens end-to-end.
func TestShipTrace_ImplementReview_NoGateEvidence_PromptUnchanged(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	if strings.Contains(got, "### Gate evidence") {
		t.Errorf("no-evidence bundle must not render a Gate evidence section:\n%s", got)
	}
	if !strings.Contains(got, "**No machine-verified gate evidence accompanies this diff.**") {
		t.Errorf("no-evidence prompt must render the inverted no-evidence preamble:\n%s", got)
	}
	if !strings.Contains(got, "Correctness on the paths the diff touches (enabled — no gate evidence is held for this run)") {
		t.Errorf("no-evidence prompt must render the enabled correctness lens:\n%s", got)
	}
}

// TestShipTrace_ImplementReview_ScopeDriftThreadedIntoPrompt is the
// cross-boundary integration test for #695: a real trace bundle carrying
// BOTH a git_diff event and a scope_drift policy_event ships through
// handleShipTrace, and the captured reviewer prompt names the drifted path
// with the operator-may-stage framing — proving the bundle-reader →
// trace-handler → prompt-render seam end-to-end, not just per-layer.
func TestShipTrace_ImplementReview_ScopeDriftThreadedIntoPrompt(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundleWithScopeDrift(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}},
		[]string{"backend/internal/foo/foo_test.go"})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		"Scope drift (excluded from the diff above — operator may stage)",
		"backend/internal/foo/foo_test.go",
		"operator may stage",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q from threaded scope drift:\n%s", want, got)
		}
	}
}

// TestShipTrace_ImplementReview_AmendedScopeThreadedIntoPrompt is the
// cross-boundary integration test for #829: an operator-authorized scope
// amendment recorded at approval time — via the #824 structured
// add_scope_files fold AND the #730 approval-condition prose fold — must reach
// the implement-review prompt's "Scope amended at approval" section so the
// reviewer treats those paths as in-scope instead of flagging them as drift.
// runImplementReviews builds the review prompt directly from the raw plan
// scope, so this proves the approval-store -> trace-handler -> prompt-builder
// seam end-to-end: the resolvers are re-applied review-side, not just on the
// implement-stage prompt path (handleGetStagePrompt). Per-layer units miss
// this seam.
func TestShipTrace_ImplementReview_AmendedScopeThreadedIntoPrompt(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)

	// Seed the approval entries the resolvers read back: one structured
	// add_scope_files fold (#824) and one approval-condition comment naming a
	// path (#730). The raw plan scope is backend/internal/foo/foo.go (seeded by
	// newImplementReviewServer); neither amended path is in it.
	au.seeded = append(au.seeded,
		makeApproveWithScopeFilesEntry(runRow.ID, []string{"backend/cmd/fishhawk-mcp/README.md"}),
		makeApproveWithCommentEntry(runRow.ID, "Approved — also update docs/extra.md to reflect the change."),
	)

	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		"Scope amended at approval (operator-authorized — in-scope, NOT drift)",
		"backend/cmd/fishhawk-mcp/README.md", // #824 structured fold
		"docs/extra.md",                      // #730 prose fold
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q from threaded amended scope:\n%s", want, got)
		}
	}
	// The raw plan scope file must NOT appear in the amended-scope section — it
	// is already rendered by writePlanForReview. Assert it is not listed as a
	// bullet under the amended-scope header.
	amendedIdx := strings.Index(got, "### Scope amended at approval")
	if amendedIdx < 0 {
		t.Fatalf("amended-scope section header absent:\n%s", got)
	}
	nextSection := strings.Index(got[amendedIdx+1:], "\n### ")
	end := len(got)
	if nextSection >= 0 {
		end = amendedIdx + 1 + nextSection
	}
	if strings.Contains(got[amendedIdx:end], "- backend/internal/foo/foo.go") {
		t.Errorf("raw plan scope file must not be listed in amended-scope section:\n%s", got[amendedIdx:end])
	}
}

// TestShipTrace_ImplementReview_ApprovalConditionsThreadedIntoPrompt is the
// cross-boundary integration test for #1021: the operator's binding
// approve-with-conditions text (#558) recorded in the audit log must reach
// the implement-review prompt's "Approval conditions" section so the
// reviewer judges the diff against the amended plan instead of flagging a
// correctly implemented amendment as a plan deviation (runs 338d6b0f,
// 256032f6). It exercises the audit-store -> resolveApprovalConditions ->
// prompt.Trigger -> buildImplementReview seam end-to-end through a real raw
// trace bundle, the same harness the #829 amended-scope threading test uses.
func TestShipTrace_ImplementReview_ApprovalConditionsThreadedIntoPrompt(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)

	// Seed the approval_submitted entry resolveApprovalConditions reads back.
	const condition = "Approved with one amendment: validate the nonce server-side, not in the CLI."
	au.seeded = append(au.seeded, makeApproveWithCommentEntry(runRow.ID, condition))

	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		"### Approval conditions (binding — AMEND the plan, win on conflict)",
		"that is NOT a plan deviation",
		condition,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q from threaded approval conditions:\n%s", want, got)
		}
	}
}

// TestShipTrace_ImplementReview_NoApprovalConditions_SectionAbsent is the
// #1021 companion boundary: with no approval comment seeded, the review
// prompt must not render the Approval-conditions section — the
// no-conditions prompt stays byte-identical to today.
func TestShipTrace_ImplementReview_NoApprovalConditions_SectionAbsent(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	if got := reviewer.calls[0]; strings.Contains(got, "### Approval conditions") {
		t.Errorf("approval-conditions section should be absent when no approval comment is seeded:\n%s", got)
	}
}

// TestShipTrace_ImplementReview_PatchThreadedIntoPrompt asserts the
// git_diff event's patch text reaches the reviewer prompt end-to-end:
// the trace handler sets trig.DiffPatch from diff.Patch, and
// buildImplementReview renders the real hunks (#585).
func TestShipTrace_ImplementReview_PatchThreadedIntoPrompt(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	patch := "diff --git a/backend/internal/foo/foo.go b/backend/internal/foo/foo.go\n" +
		"@@ -1,2 +1,2 @@\n-old impl\n+new impl\n"
	bundleBytes := implementDiffBundleWithPatch(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	}, patch)
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{"-old impl", "+new impl", "@@ -1,2 +1,2 @@", "both added and removed lines are visible above"} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q from threaded patch:\n%s", want, got)
		}
	}
}

// TestShipTrace_ImplementReview_GatingReject_StageFailedB asserts that
// under gating authority (agent>=1, human==0) a reject verdict fails the
// implement stage as category-B rather than advancing it to
// awaiting_approval.
func TestShipTrace_ImplementReview_GatingReject_StageFailedB(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	if implStage.State != run.StageStateFailed {
		t.Fatalf("implement stage state = %q, want failed", implStage.State)
	}
	if implStage.FailureCategory == nil || *implStage.FailureCategory != run.FailureB {
		t.Errorf("failure category = %v, want B", implStage.FailureCategory)
	}

	// One implement_reviewed audit entry with gating authority + reject.
	var found bool
	au.mu.Lock()
	for _, e := range au.appended {
		if e.Category == "implement_reviewed" {
			found = true
		}
	}
	au.mu.Unlock()
	if !found {
		t.Error("no implement_reviewed audit entry emitted")
	}

	// The reviewer received a non-empty diff in its prompt.
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	if !strings.Contains(reviewer.calls[0], "backend/internal/foo/foo.go") {
		t.Errorf("reviewer prompt missing the diff's changed file:\n%s", reviewer.calls[0])
	}
}

// TestShipTrace_ImplementReview_GatingReject_ReportsReviewRejectedKind pins
// the W1 split of the #5535 trace 202 (stage_failure_kind): a gating
// implement-review reject fails the stage during the raw-trace upload, and
// the 202 reports it as implement_review_rejected, NOT trace_rejected, so
// the runner still pushes and the /pull-request handler's #877 dangling-PR
// close (keyed on implementReviewGatingRejectPrefix, the prefix asserted
// here) runs. The harness carries no PR-close recorder; the close itself is
// pinned by TestShipPullRequest_ClosesDanglingPROnGatingReject.
func TestShipTrace_ImplementReview_GatingReject_ReportsReviewRejectedKind(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	if implStage.State != run.StageStateFailed || implStage.FailureReason == nil ||
		!strings.HasPrefix(*implStage.FailureReason, implementReviewGatingRejectPrefix) {
		t.Fatalf("stage = %q / %v, want failed with the %q prefix the #877 close keys on",
			implStage.State, implStage.FailureReason, implementReviewGatingRejectPrefix)
	}
	var resp traceUploadResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode 202: %v", err)
	}
	if resp.StageState != string(run.StageStateFailed) || resp.StageFailureKind != traceFailureKindImplementReviewRejected {
		t.Errorf("202 stage_state/stage_failure_kind = %q/%q, want failed/implement_review_rejected", resp.StageState, resp.StageFailureKind)
	}
}

// TestShipTrace_ImplementReview_ReviewerError_EmitsImplementReviewFailed is
// the #664 symmetric producer-contract test for the implement stage: a
// reviewer that errors (modelling a timeout) writes exactly one terminal
// implement_review_failed audit entry carrying the error string, and zero
// implement_reviewed entries. It also pins that gating advance semantics are
// untouched (#574): an erroring gating reviewer does not fail the stage.
func TestShipTrace_ImplementReview_ReviewerError_EmitsImplementReviewFailed(t *testing.T) {
	reviewer := &fakePlanReviewer{
		err: fmt.Errorf("review timed out: context deadline exceeded"),
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	// Exactly one implement_review_failed entry; zero implement_reviewed.
	var failedEntries []planreview.ReviewFailedPayload
	au.mu.Lock()
	for _, e := range au.appended {
		switch e.Category {
		case "implement_review_failed":
			var p planreview.ReviewFailedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				au.mu.Unlock()
				t.Fatalf("decode implement_review_failed payload: %v", err)
			}
			failedEntries = append(failedEntries, p)
		case "implement_reviewed":
			t.Errorf("unexpected implement_reviewed entry on the reviewer-error path")
		}
	}
	au.mu.Unlock()
	if len(failedEntries) != 1 {
		t.Fatalf("implement_review_failed entries = %d, want 1", len(failedEntries))
	}
	if failedEntries[0].Reason != "review timed out: context deadline exceeded" {
		t.Errorf("reason = %q, want the reviewer error string", failedEntries[0].Reason)
	}
	if failedEntries[0].Authority != planreview.AuthorityGating {
		t.Errorf("authority = %q, want gating", failedEntries[0].Authority)
	}
	// #747: a fast, non-deadline error is not a timeout-kill.
	if failedEntries[0].Timeout {
		t.Errorf("timeout = true, want false for a non-deadline reviewer error")
	}

	// #574: an erroring gating reviewer must NOT fail the stage.
	if implStage.State == run.StageStateFailed {
		t.Errorf("reviewer error must not fail the gating implement stage; state = %q", implStage.State)
	}
}

// TestShipTrace_ImplementReview_BudgetTimeout_EmitsTimeoutTrue is the #747
// server-level seam test for the implement stage: a reviewer that blocks until
// its invocation deadline fires, run under a tiny review budget, must produce
// exactly one implement_review_failed entry carrying Timeout=true. Exercises
// budget computation + deadline application + audit emit together (cf. #618).
func TestShipTrace_ImplementReview_BudgetTimeout_EmitsTimeoutTrue(t *testing.T) {
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, deadlineWaitingReviewer{}, specImplementGatingReviewers)
	s.cfg.ReviewBudget = planreview.ReviewBudget{Floor: 20 * time.Millisecond}
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	var failedEntries []planreview.ReviewFailedPayload
	au.mu.Lock()
	for _, e := range au.appended {
		switch e.Category {
		case "implement_review_failed":
			var p planreview.ReviewFailedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				au.mu.Unlock()
				t.Fatalf("decode implement_review_failed payload: %v", err)
			}
			failedEntries = append(failedEntries, p)
		case "implement_reviewed":
			t.Errorf("unexpected implement_reviewed entry on the budget-timeout path")
		}
	}
	au.mu.Unlock()
	if len(failedEntries) != 1 {
		t.Fatalf("implement_review_failed entries = %d, want 1", len(failedEntries))
	}
	if !failedEntries[0].Timeout {
		t.Errorf("timeout = false, want true for a budget-deadline kill")
	}
}

// TestShipTrace_ImplementReview_StageReviewTimeoutOverridesDefault is the
// #1494 cross-boundary seam test for the implement stage, mirroring the
// plan-stage arm: a spec carrying reviewers.review_timeout drives the
// review-wait budget FLOOR off that spec value (47s) rather than the
// FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default (11s). It crosses
// schema-decode -> ResolveReviewTimeout -> planreview.Budget at the real
// gating implement-review dispatch site; PerKB/Cap are zeroed so the applied
// budget equals the resolved Floor, read off the reviewer's invocation deadline.
func TestShipTrace_ImplementReview_StageReviewTimeoutOverridesDefault(t *testing.T) {
	rev := &budgetCapturingReviewer{}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, rev, specImplementGatingReviewersV1ReviewTimeout)
	s.cfg.ReviewBudget = planreview.ReviewBudget{Floor: 11 * time.Second}
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	rev.mu.Lock()
	budget, hadDeadline := rev.budget, rev.hadDeadline
	rev.mu.Unlock()
	if !hadDeadline {
		t.Fatal("reviewer invocation carried no deadline; budget was not applied")
	}
	if budget <= 45*time.Second || budget > 47*time.Second {
		t.Errorf("review budget = %v, want ~47s (implement stage review_timeout wins over the 11s deployment default)", budget)
	}
}

// TestShipTrace_ImplementReview_NoReviewTimeoutUsesDefault is the converse
// #1494 implement-stage seam test: absent reviewers.review_timeout, the budget
// FLOOR falls back to the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default. It
// reuses the v0.3 gating spec (no review_timeout) so the fallback is exercised.
func TestShipTrace_ImplementReview_NoReviewTimeoutUsesDefault(t *testing.T) {
	rev := &budgetCapturingReviewer{}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, rev, specImplementGatingReviewers)
	s.cfg.ReviewBudget = planreview.ReviewBudget{Floor: 11 * time.Second}
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	rev.mu.Lock()
	budget, hadDeadline := rev.budget, rev.hadDeadline
	rev.mu.Unlock()
	if !hadDeadline {
		t.Fatal("reviewer invocation carried no deadline; budget was not applied")
	}
	if budget <= 9*time.Second || budget > 11*time.Second {
		t.Errorf("review budget = %v, want ~11s (deployment default floor when review_timeout is absent)", budget)
	}
}

// TestShipTrace_ImplementReview_GatingApprove_Advances asserts that under
// gating authority an approve verdict lets the stage advance to its
// terminal state (awaiting_approval, since the stage requires approval).
func TestShipTrace_ImplementReview_GatingApprove_Advances(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	if implStage.State != run.StageStateAwaitingApproval {
		t.Errorf("implement stage state = %q, want awaiting_approval", implStage.State)
	}
}

// TestShipTrace_ImplementReview_FixupForwardGated_StillReviews is CONDITION 3
// of #794: the advisory implement RE-REVIEW must still fire at trace time for a
// forward-gated stage. Since #2884 the forward gate is exercised with a
// PushToSharedBranch manifest, NOT push_fixup: control 2 deliberately suppresses
// the trace-time review for push_fixup (that is asserted by
// TestShipTrace_ImplementReview_PushFixupManifest_NoTraceTimeDispatch), because
// its only available head there is the throwaway verify sha. This test borrows
// the push-gated child manifest purely for its identical forward gate —
// childPushGated keeps the stage in `running` until the /pull-request report —
// while still dispatching the trace-time review, so a regression that silently
// stopped a forward-gated stage's re-review from firing must fail here.
func TestShipTrace_ImplementReview_FixupForwardGated_StillReviews(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, rr, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementPushGatedBundleWithHeadSHA(t, 2, "fwd-gated-sha")
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	// Forward-gated: the terminal transition is deferred to the /pull-request
	// report, so the stage stays running (NOT awaiting_approval).
	got, err := rr.GetStage(t.Context(), implStage.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != run.StageStateRunning {
		t.Errorf("fix-up stage state = %q, want %q (terminal transition deferred)",
			got.State, run.StageStateRunning)
	}

	// Re-review still fired at trace time despite the gate. Advisory reviews
	// run detached (#584); drain before asserting on the audit entry.
	s.waitBackgroundReviews()
	if n := countAuditCategory(au, "implement_reviewed"); n != 1 {
		t.Errorf("implement_reviewed entries = %d, want 1 (fix-up re-review must fire even when the terminal transition is forward-gated)", n)
	}
}

// TestShipTrace_ImplementReview_DoubleVariantUpload_DispatchesOnce is the
// #793 regression: the runner POSTs BOTH the raw and the redacted variant of
// the same bundle, and a forward-gated implement stage stays in `running`
// across both uploads, so advanceStageAfterTrace re-enters the implement-review
// block on the redacted upload too. Before the variant gate this dispatched a
// SECOND review (2x cost, divergent verdicts). With the raw-variant gate
// (mirroring the recordCost #678 gate) the redacted upload is a no-op: exactly
// one implement_review_started and one implement_reviewed for the bundle. Fails
// on main with two of each. Since #2884 the forward gate is a PushToSharedBranch
// manifest, borrowed purely for its identical forward gate: push_fixup no longer
// dispatches a trace-time review, so it cannot vehicle a raw-variant dedup test.
func TestShipTrace_ImplementReview_DoubleVariantUpload_DispatchesOnce(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	// One bundle, two variants. The runner uploads raw first, then redacted,
	// as two separate signed requests over the same stage_id.
	bundleBytes := implementPushGatedBundleWithHeadSHA(t, 2, "double-variant-sha")
	for _, variant := range []string{"raw", "redacted"} {
		w := shipRequest(t, s, runRow.ID, implStage.ID, variant, priv, bundleBytes, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s upload status = %d, want 202:\n%s", variant, w.Code, w.Body.String())
		}
	}

	// Advisory reviews run detached (#584); drain before asserting.
	s.waitBackgroundReviews()
	if n := countAuditCategory(au, "implement_review_started"); n != 1 {
		t.Errorf("implement_review_started entries = %d, want 1 (redacted variant must not re-dispatch)", n)
	}
	if n := countAuditCategory(au, "implement_reviewed"); n != 1 {
		t.Errorf("implement_reviewed entries = %d, want 1 (redacted variant must not re-dispatch)", n)
	}
}

// TestShipTrace_ImplementReview_FixupRedispatch_StillReviews is CONDITION 3 of
// the #793 plan and the guard against a stage_id-only dedup regression. A
// fix-up re-dispatch (#788/#794) re-opens the SAME stage_id with a NEW diff and
// re-uploads its own raw variant — it is a separate upload cycle, not the
// redacted half of the first. The raw-variant gate must NOT suppress it: each
// cycle's raw upload fires its own single review on its own diff. A guard keyed
// on stage_id alone would find the first cycle's implement_review_started and
// skip the fix-up's re-review entirely — this test fails in that case.
func TestShipTrace_ImplementReview_FixupRedispatch_StillReviews(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	// Two separate upload cycles for the SAME stage_id. The forward-gate keeps
	// the stage in `running` across both, mirroring a fix-up re-dispatch onto
	// the existing PR branch. Each cycle carries a DISTINCT verify_run head_sha
	// (a re-pack runs a new committed-tree verify → new commit SHA), proving the
	// (stage_id, head_sha) key discriminates by SHA — not merely by the
	// empty-head_sha bypass.
	for i, headSHA := range []string{"fixupsha-cycle-1", "fixupsha-cycle-2"} {
		// #2884: migrated onto the PushToSharedBranch forward-gate builder. It
		// gates identically but still dispatches the trace-time review (control 2
		// suppresses that only for push_fixup), preserving this test's #797
		// (stage_id, head_sha) dedup assertion.
		bundleBytes := implementPushGatedBundleWithHeadSHA(t, 2+i, headSHA)
		w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("fix-up cycle (head_sha %s) status = %d, want 202:\n%s", headSHA, w.Code, w.Body.String())
		}
	}

	// Advisory reviews run detached (#584); drain before asserting.
	s.waitBackgroundReviews()
	if n := countAuditCategory(au, "implement_review_started"); n != 2 {
		t.Errorf("implement_review_started entries = %d, want 2 (fix-up re-dispatch must get its own review)", n)
	}
	if n := countAuditCategory(au, "implement_reviewed"); n != 2 {
		t.Errorf("implement_reviewed entries = %d, want 2 (fix-up re-dispatch must get its own review)", n)
	}
}

// TestShipTrace_ImplementReview_RetriedRawUpload_DedupsBySHA is the #797
// regression: the raw-variant gate (#793) dedups the raw+redacted pair of one
// pack, but NOT a RETRIED raw upload — a transient 5xx after the review already
// dispatched makes the runner re-POST the same raw bundle, which under the
// variant-only gate dispatched a SECOND review (divergent verdicts, #777 hint
// over-fire). The (stage_id, head_sha) idempotency guard suppresses the retry:
// the same head_sha already has an implement_review_started entry, so the
// second raw upload is a no-op. This drives the real extract → emit → guard
// seam end-to-end (advanceStageAfterTrace → bundle.ExtractHeadSHA →
// runImplementReviews → emitReviewStarted write → implementReviewAlreadyStarted
// read) — a per-layer unit would pass while this producer/consumer seam breaks
// (cf. #618). Fails before #797 with two of each.
func TestShipTrace_ImplementReview_RetriedRawUpload_DedupsBySHA(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	// One pack with a fixed verify_run head_sha, POSTed raw TWICE — a
	// transient-5xx retry re-uploads the identical raw bundle.
	// #2884: migrated onto the PushToSharedBranch forward-gate builder (gates
	// identically, still dispatches the trace-time review) so the #797 retry
	// dedup assertion is unchanged.
	bundleBytes := implementPushGatedBundleWithHeadSHA(t, 2, "retried-raw-sha")
	for i := 0; i < 2; i++ {
		w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("raw upload %d status = %d, want 202:\n%s", i, w.Code, w.Body.String())
		}
	}

	// Advisory reviews run detached (#584); drain before asserting.
	s.waitBackgroundReviews()
	if n := countAuditCategory(au, "implement_review_started"); n != 1 {
		t.Errorf("implement_review_started entries = %d, want 1 (retried raw upload must dedup on head_sha)", n)
	}
	if n := countAuditCategory(au, "implement_reviewed"); n != 1 {
		t.Errorf("implement_reviewed entries = %d, want 1 (retried raw upload must dedup on head_sha)", n)
	}
}

// TestShipTrace_ImplementReview_PushFixupManifest_NoTraceTimeDispatch is
// control 2 of #2884 (M8): a raw push_fixup trace must dispatch ZERO trace-time
// implement reviews. The fix-up's trace ships BEFORE the push, so the only head
// here is the throwaway verify sha — an orphan. The re-review is deferred to the
// fixup_pushed report against the pushed head. Counterfactual (c): delete the
// manifest.PushFixup skip in advanceStageAfterTrace → this goes RED.
func TestShipTrace_ImplementReview_PushFixupManifest_NoTraceTimeDispatch(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementFixupBundleWithHeadSHA(t, 2, "orphan-wip-sha")
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	s.waitBackgroundReviews()
	if n := countAuditCategory(au, "implement_review_started"); n != 0 {
		t.Errorf("implement_review_started entries = %d, want 0 (push_fixup must not dispatch a trace-time review)", n)
	}
	if n := countAuditCategory(au, "implement_reviewed"); n != 0 {
		t.Errorf("implement_reviewed entries = %d, want 0", n)
	}
}

// TestShipTrace_ImplementReview_NonFixupManifest_StillDispatches is the M9
// control proving the skip is keyed on the push_fixup flag, not a blanket break:
// an ordinary (non-fix-up) implement raw trace still dispatches exactly one
// trace-time review.
func TestShipTrace_ImplementReview_NonFixupManifest_StillDispatches(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	s.waitBackgroundReviews()
	if n := countAuditCategory(au, "implement_review_started"); n != 1 {
		t.Errorf("implement_review_started entries = %d, want 1 (a non-fix-up implement trace still reviews)", n)
	}
}

// TestShipTrace_ImplementReview_ScopeDriftOnly_Advances asserts the
// flag-only contract (ADR-027 Decision Q6): a reviewer returning
// approve_with_concerns with a single {category:"scope"} concern under
// gating authority does NOT fail the stage — drift alone never blocks.
func TestShipTrace_ImplementReview_ScopeDriftOnly_Advances(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict: planreview.VerdictApproveWithConcerns,
			Concerns: []planreview.Concern{
				{Severity: planreview.SeverityLow, Category: "scope", Note: "touched a file outside scope.files"},
			},
		},
		model: "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
		{"path": "backend/internal/other/other.go", "status": "A"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	if implStage.State == run.StageStateFailed {
		t.Fatalf("scope drift alone must not fail the stage; state = %q", implStage.State)
	}
	if implStage.State != run.StageStateAwaitingApproval {
		t.Errorf("implement stage state = %q, want awaiting_approval", implStage.State)
	}
}

// TestShipTrace_ImplementReview_Advisory_RecordsVerdictRequiresApproval
// asserts that under advisory authority (agent>=1, human>=1) even a reject
// verdict is recorded as implement_reviewed but does NOT block — the human
// gate stays authoritative and the stage advances to awaiting_approval.
func TestShipTrace_ImplementReview_Advisory_RecordsVerdictRequiresApproval(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "claude-opus-4-7",
	}
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	if implStage.State != run.StageStateAwaitingApproval {
		t.Errorf("advisory: implement stage state = %q, want awaiting_approval", implStage.State)
	}
	// Advisory review runs detached (#584); drain it before asserting on
	// the audit entry it writes.
	s.waitBackgroundReviews()

	// Verdict still recorded with advisory authority.
	var rec *planreview.ImplementReviewedPayload
	au.mu.Lock()
	for i := range au.appended {
		if au.appended[i].Category == "implement_reviewed" {
			var p planreview.ImplementReviewedPayload
			if err := json.Unmarshal(au.appended[i].Payload, &p); err == nil {
				rec = &p
			}
		}
	}
	au.mu.Unlock()
	if rec == nil {
		t.Fatal("no implement_reviewed audit entry emitted under advisory authority")
	}
	if rec.Authority != planreview.AuthorityAdvisory {
		t.Errorf("authority = %q, want advisory", rec.Authority)
	}
	if rec.Verdict != planreview.VerdictReject {
		t.Errorf("verdict = %q, want reject (recorded but non-blocking)", rec.Verdict)
	}
}

// TestShipTrace_ImplementReview_Advisory_RunsAsync asserts the #584
// decoupling for the implement path: under advisory authority the trace
// upload returns 202 AND the stage advances to its terminal
// awaiting_approval state BEFORE the (blocked) reviewer finishes. Once
// released and drained, the implement_reviewed audit entry lands. The
// human gate stays authoritative, so the advisory verdict arriving after
// advancement is correct.
func TestShipTrace_ImplementReview_Advisory_RunsAsync(t *testing.T) {
	reviewer := newBlockingPlanReviewer(
		&planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		"claude-sonnet-4-6",
	)
	s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t, []map[string]string{
		{"path": "backend/internal/foo/foo.go", "status": "M"},
	})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	// Terminal transition happened synchronously despite the blocked
	// reviewer — the review is detached.
	if implStage.State != run.StageStateAwaitingApproval {
		t.Errorf("implement stage state = %q, want awaiting_approval (advanced before review)", implStage.State)
	}

	// The async review cannot have recorded yet (release not closed).
	if n := countAuditCategory(au, "implement_reviewed"); n != 0 {
		t.Fatalf("implement_reviewed entries = %d before release, want 0 (review was not async)", n)
	}

	close(reviewer.release)
	s.waitBackgroundReviews()

	if n := countAuditCategory(au, "implement_reviewed"); n != 1 {
		t.Errorf("implement_reviewed entries = %d after release, want 1", n)
	}
}

// TestShipTrace_ImplementReview_Started_PrecedesReviewed asserts the #600
// ordering invariant for the implement path: the implement_review_started
// audit entry is appended BEFORE the terminal implement_reviewed entry under
// both gating (synchronous) and advisory (detached goroutine) authority. The
// MCP review_status proxy reads started as 'pending' and reviewed as the
// terminal state; a started landing after reviewed would misreport an
// already-complete review as pending.
func TestShipTrace_ImplementReview_Started_PrecedesReviewed(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec []byte
	}{
		{"gating", specImplementGatingReviewers},
		{"advisory", specImplementAdvisoryReviewers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reviewer := &fakePlanReviewer{
				verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
				model:   "claude-opus-4-7",
			}
			s, sf, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, tc.spec)
			priv, _ := sf.issue(t, runRow.ID)

			bundleBytes := implementDiffBundle(t, []map[string]string{
				{"path": "backend/internal/foo/foo.go", "status": "M"},
			})
			w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
			}
			// Advisory dispatches detached (#584); drain before asserting.
			s.waitBackgroundReviews()

			au.mu.Lock()
			defer au.mu.Unlock()
			startedIdx, reviewedIdx := -1, -1
			for i, e := range au.appended {
				switch e.Category {
				case "implement_review_started":
					if startedIdx == -1 {
						startedIdx = i
					}
				case "implement_reviewed":
					if reviewedIdx == -1 {
						reviewedIdx = i
					}
				}
			}
			if startedIdx == -1 {
				t.Fatal("no implement_review_started audit entry emitted")
			}
			if reviewedIdx == -1 {
				t.Fatal("no implement_reviewed audit entry emitted")
			}
			if startedIdx >= reviewedIdx {
				t.Errorf("implement_review_started index %d must precede implement_reviewed index %d", startedIdx, reviewedIdx)
			}
			var p planreview.ReviewStartedPayload
			if err := json.Unmarshal(au.appended[startedIdx].Payload, &p); err != nil {
				t.Fatalf("decode implement_review_started payload: %v", err)
			}
			if p.ConfiguredAgents != 1 {
				t.Errorf("configured_agents = %d, want 1", p.ConfiguredAgents)
			}
		})
	}
}

// TestShipTrace_ImplementReview_Advisory_ContextDetached asserts the
// detached implement review survives cancellation of the context passed
// into runImplementReviews (simulating the upload client disconnect
// cancelling r.Context() mid-review). The verdict must still record, which
// it only does if the goroutine runs on a context.WithoutCancel'd context.
func TestShipTrace_ImplementReview_Advisory_ContextDetached(t *testing.T) {
	reviewer := newBlockingPlanReviewer(
		&planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		"claude-sonnet-4-6",
	)
	s, _, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementAdvisoryReviewers)

	diff := policy.Diff{
		ChangedFiles: []policy.ChangedFile{
			{Path: "backend/internal/foo/foo.go", Status: policy.StatusModified},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Advisory → dispatches a detached goroutine and returns false.
	if s.runImplementReviews(ctx, runRow.ID, implStage.ID, diff, nil, "", nil) {
		t.Fatal("advisory runImplementReviews returned true (advisory must never gate)")
	}

	<-reviewer.started
	cancel()
	close(reviewer.release)

	s.waitBackgroundReviews()

	if n := countAuditCategory(au, "implement_reviewed"); n != 1 {
		t.Errorf("implement_reviewed entries = %d, want 1 — detached review must survive parent-context cancel", n)
	}
}

// specImplementHeterogeneousGating declares the #955 heterogeneous agents
// list on the implement stage (human 0 → gating, so the review loop runs
// synchronously inside the trace upload).
var specImplementHeterogeneousGating = []byte(`version: "0.3"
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
        reviewers:
          agents:
            - provider: anthropic
              model: claude-opus-4-8
            - provider: codex
              model: gpt-5.5
          human: 0
`)

// TestShipTrace_ImplementReview_Heterogeneous_CrossBoundary is the #955
// cross-boundary integration test for the implement loop: a real workflow
// spec declaring two heterogeneous agent reviewers drives the trace-upload
// path end-to-end and produces exactly two implement_reviewed entries with
// the two distinct ReviewerModel values, two reviewer-cost recordings, and
// a started proxy reporting the effective count len(agents)==2.
func TestShipTrace_ImplementReview_Heterogeneous_CrossBoundary(t *testing.T) {
	anthropicFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	codexFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5.5",
	}
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": anthropicFake,
		"codex":     codexFake,
	}, def: anthropicFake}
	s, sf, au, _, runRow, implStage := newImplementReviewServerWithSet(t, set, specImplementHeterogeneousGating)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	anthropicFake.mu.Lock()
	codexFake.mu.Lock()
	if len(anthropicFake.calls) != 1 || len(codexFake.calls) != 1 {
		t.Errorf("adapter calls = anthropic:%d codex:%d, want 1 each",
			len(anthropicFake.calls), len(codexFake.calls))
	}
	codexFake.mu.Unlock()
	anthropicFake.mu.Unlock()

	var reviewed []planreview.ImplementReviewedPayload
	costs := 0
	for _, e := range au.appended {
		switch e.Category {
		case "implement_reviewed":
			var p planreview.ImplementReviewedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("decode implement_reviewed payload: %v", err)
			}
			reviewed = append(reviewed, p)
		case "cost_recorded":
			if strings.Contains(string(e.Payload), `"source":"implement_review"`) {
				costs++
			}
		case "implement_review_started":
			var p planreview.ReviewStartedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("decode implement_review_started payload: %v", err)
			}
			if p.ConfiguredAgents != 2 {
				t.Errorf("started configured_agents = %d, want 2 (len(agents))", p.ConfiguredAgents)
			}
		}
	}
	if len(reviewed) != 2 {
		t.Fatalf("implement_reviewed entries = %d, want 2", len(reviewed))
	}
	models := map[string]bool{}
	for _, p := range reviewed {
		models[p.ReviewerModel] = true
		if p.Authority != planreview.AuthorityGating {
			t.Errorf("authority = %q, want gating (agents list, human 0)", p.Authority)
		}
	}
	if !models["claude-opus-4-8"] || !models["gpt-5.5"] {
		t.Errorf("reviewer models = %v, want both claude-opus-4-8 and gpt-5.5", models)
	}
	if costs != 2 {
		t.Errorf("implement_review cost_recorded entries = %d, want 2", costs)
	}
}

// reviewModelResolvedEntry builds a review-stage model_resolved audit entry
// (#1416) carrying the operator's gate-resolved review model, seeded into the
// auditFake so gateResolvedReviewModel reads it back at implement-review time.
func reviewModelResolvedEntry(runID uuid.UUID, model string) *audit.Entry {
	payload, _ := json.Marshal(modelResolvedPayload{
		ResolvedModel: ResolvedModel{Value: model, Source: ModelSourceOperator},
		StageType:     string(run.StageTypeReview),
	})
	return &audit.Entry{RunID: &runID, Category: CategoryModelResolved, Payload: payload}
}

// TestRunImplementReviews_ReviewModelOverride_Threaded is the #1426
// cross-boundary behavioral test: it drives the REAL production
// runImplementReviews entrypoint and asserts that the gate-resolved review_model
// override actually reaches the reviewer-adapter lookup. The gap #1426 closes is
// precisely the seam between the gate-resolved audit value (gateResolvedReviewModel)
// and the reviewer invocation (resolveReviewerInvocationsWithReviewModel) — a per-
// layer unit passes on each side while the seam stays unwired (cf. #618). Two
// named branches: (1) override present — a seeded review model_resolved entry
// makes the capturingReviewerSet resolve EVERY heterogeneous reviewer under the
// operator override model; (2) override absent (fail-open) — no review
// model_resolved entry leaves each reviewer on its spec-declared model, byte-
// identical to today.
func TestRunImplementReviews_ReviewModelOverride_Threaded(t *testing.T) {
	diff := policy.Diff{ChangedFiles: []policy.ChangedFile{
		{Path: "backend/internal/foo/foo.go", Status: policy.StatusModified},
	}}

	t.Run("override present — every reviewer resolved under the operator model", func(t *testing.T) {
		set := &capturingReviewerSet{reviewer: &fakePlanReviewer{
			verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
			model:   "operator-review-model",
		}}
		s, _, au, _, runRow, implStage := newImplementReviewServerWithSet(t, set, specImplementHeterogeneousGating)
		// The plan gate recorded the operator's review_model for the review stage.
		au.seeded = append(au.seeded, reviewModelResolvedEntry(runRow.ID, "operator-review-model"))

		s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, diff, nil, "", nil)

		if len(set.calls) != 2 {
			t.Fatalf("For called %d times, want 2 (one per heterogeneous reviewer)", len(set.calls))
		}
		for i, c := range set.calls {
			if c.model != "operator-review-model" {
				t.Errorf("For call %d resolved model %q, want operator-review-model (override threaded through the audit-read → resolve → lookup seam)", i, c.model)
			}
		}
	})

	t.Run("override absent (fail-open) — every reviewer resolved under its spec model", func(t *testing.T) {
		set := &capturingReviewerSet{reviewer: &fakePlanReviewer{
			verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		}}
		s, _, _, _, runRow, implStage := newImplementReviewServerWithSet(t, set, specImplementHeterogeneousGating)
		// No review model_resolved entry seeded → gateResolvedReviewModel returns
		// "" → the spawn stays byte-identical to today.

		s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, diff, nil, "", nil)

		if len(set.calls) != 2 {
			t.Fatalf("For called %d times, want 2 (one per heterogeneous reviewer)", len(set.calls))
		}
		gotModels := map[string]bool{set.calls[0].model: true, set.calls[1].model: true}
		if !gotModels["claude-opus-4-8"] || !gotModels["gpt-5.5"] {
			t.Errorf("For models = %v, want the spec models {claude-opus-4-8, gpt-5.5} (fail-open: no override leaves the spec model byte-identical)", gotModels)
		}
	})
}

// specImplementHeterogeneousGatingV1Optional is specImplementHeterogeneousGating
// as workflow-v1 with codex's optional flag settable (#1495 — v1-only field).
func specImplementHeterogeneousGatingV1Optional(codexOptional bool) []byte {
	return fmt.Appendf(nil, `version: "1.0"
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
        reviewers:
          agents:
            - provider: anthropic
              model: claude-opus-4-8
            - provider: codex
              model: gpt-5.5
              optional: %t
          human: 0
`, codexOptional)
}

// collectImplementReviewSkipped decodes every implement_review_skipped entry.
func collectImplementReviewSkipped(t *testing.T, au *auditFake) []planreview.ReviewSkippedPayload {
	t.Helper()
	var out []planreview.ReviewSkippedPayload
	au.mu.Lock()
	defer au.mu.Unlock()
	for _, e := range au.appended {
		if e.Category != "implement_review_skipped" {
			continue
		}
		var p planreview.ReviewSkippedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode implement_review_skipped payload: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// TestShipTrace_ImplementReview_Heterogeneous_UnavailableProvider_Gating_SkippedLoud
// pins the implement-loop analog of the plan-side #1495 capability reframe (was
// #955's implement_review_failed): an unavailable declared gating reviewer emits
// exactly one capability-framed implement_review_skipped entry (reason
// reviewer_unavailable, provider codex, optional=false loud) — NOT
// implement_review_failed — leaves hasRejection untouched, and the resolvable
// reviewer's approve verdict still governs: the stage must not fail.
func TestShipTrace_ImplementReview_Heterogeneous_UnavailableProvider_Gating_SkippedLoud(t *testing.T) {
	anthropicFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	// codex deliberately absent from the set → For("codex") errors.
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": anthropicFake,
	}, def: anthropicFake}
	s, sf, au, _, runRow, implStage := newImplementReviewServerWithSet(t, set, specImplementHeterogeneousGating)
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	var reviewed []planreview.ImplementReviewedPayload
	au.mu.Lock()
	for _, e := range au.appended {
		if e.Category == "implement_reviewed" {
			var p planreview.ImplementReviewedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				au.mu.Unlock()
				t.Fatalf("decode implement_reviewed payload: %v", err)
			}
			reviewed = append(reviewed, p)
		}
		if e.Category == "implement_review_failed" {
			au.mu.Unlock()
			t.Fatalf("capability gap must emit implement_review_skipped, NOT implement_review_failed")
		}
	}
	au.mu.Unlock()

	if len(reviewed) != 1 {
		t.Fatalf("implement_reviewed entries = %d, want 1 (the resolvable anthropic reviewer)", len(reviewed))
	}
	if reviewed[0].ReviewerModel != "claude-opus-4-8" || reviewed[0].Authority != planreview.AuthorityGating {
		t.Errorf("reviewed entry = model %q authority %q, want claude-opus-4-8 / gating",
			reviewed[0].ReviewerModel, reviewed[0].Authority)
	}

	skipped := collectImplementReviewSkipped(t, au)
	if len(skipped) != 1 {
		t.Fatalf("implement_review_skipped entries = %d, want 1 (the unavailable codex reviewer)", len(skipped))
	}
	if skipped[0].Reason != planreview.ReasonReviewerUnavailable || skipped[0].Provider != "codex" {
		t.Errorf("skip entry = %+v, want reason reviewer_unavailable provider codex", skipped[0])
	}
	if skipped[0].Optional {
		t.Errorf("skip optional = true, want false (loud, default)")
	}
	if skipped[0].Authority != planreview.AuthorityGating {
		t.Errorf("skip authority = %q, want gating", skipped[0].Authority)
	}

	// A capability skip must not count as a rejection: the resolvable
	// reviewer approved, so the gating implement stage must not fail.
	if implStage.State == run.StageStateFailed {
		t.Errorf("gating capability skip must not fail the stage; state = %q", implStage.State)
	}
}

// TestShipTrace_ImplementReview_Heterogeneous_UnavailableProvider_Gating_OptionalTrue_SkippedQuiet
// is the optional:true half: an unavailable codex marked optional:true emits an
// implement_review_skipped entry carrying optional=true (quiet graceful skip),
// still terminal, still no stage failure.
func TestShipTrace_ImplementReview_Heterogeneous_UnavailableProvider_Gating_OptionalTrue_SkippedQuiet(t *testing.T) {
	anthropicFake := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	set := fakeReviewerSet{providers: map[string]PlanReviewer{
		"anthropic": anthropicFake,
	}, def: anthropicFake}
	s, sf, au, _, runRow, implStage := newImplementReviewServerWithSet(t, set, specImplementHeterogeneousGatingV1Optional(true))
	priv, _ := sf.issue(t, runRow.ID)

	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	skipped := collectImplementReviewSkipped(t, au)
	if len(skipped) != 1 {
		t.Fatalf("implement_review_skipped entries = %d, want 1", len(skipped))
	}
	if !skipped[0].Optional {
		t.Errorf("skip optional = false, want true (quiet graceful skip)")
	}
	if skipped[0].Reason != planreview.ReasonReviewerUnavailable || skipped[0].Provider != "codex" {
		t.Errorf("skip entry = %+v, want reason reviewer_unavailable provider codex", skipped[0])
	}
	if implStage.State == run.StageStateFailed {
		t.Errorf("optional:true capability skip must not fail the stage; state = %q", implStage.State)
	}
}

// TestImplementReviewLoop_PersistsConcernsWithOriginSequence is the #964
// insert-AFTER-append contract test: two implement_reviewed entries from
// different reviewer models append, and each verdict's concerns persist
// in the durable store with origin_review_sequence equal to THAT entry's
// returned audit sequence, state raised, stage_kind implement.
func TestImplementReviewLoop_PersistsConcernsWithOriginSequence(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	rev1 := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict: planreview.VerdictApproveWithConcerns,
			Concerns: []planreview.Concern{
				{Severity: planreview.SeverityHigh, Category: "correctness", Note: "first-a"},
				{Severity: planreview.SeverityLow, Category: "style", Note: "first-b"},
			},
		},
		model: "claude-opus-4-8",
	}
	rev2 := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict:  planreview.VerdictApproveWithConcerns,
			Concerns: []planreview.Concern{{Severity: planreview.SeverityMedium, Category: "scope", Note: "second-a"}},
		},
		model: "gpt-5.5",
	}

	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev1}, {reviewer: rev2}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	reviewed := au.entriesByCategory("implement_reviewed")
	if len(reviewed) != 2 {
		t.Fatalf("implement_reviewed entries = %d, want 2", len(reviewed))
	}

	rows, err := cr.ListByRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("persisted concerns = %d, want 3", len(rows))
	}
	for i, row := range rows {
		if row.StageID != stageID {
			t.Errorf("row %d StageID = %s, want %s", i, row.StageID, stageID)
		}
		if row.StageKind != concern.StageKindImplement {
			t.Errorf("row %d StageKind = %q, want implement", i, row.StageKind)
		}
		if row.State != concern.StateRaised {
			t.Errorf("row %d State = %q, want raised", i, row.State)
		}
	}
	// The first verdict's two concerns carry the FIRST entry's returned
	// sequence + model; the second verdict's concern carries the SECOND's.
	for i := 0; i < 2; i++ {
		if rows[i].OriginReviewSequence != reviewed[0].Sequence {
			t.Errorf("row %d sequence = %d, want first entry's %d", i, rows[i].OriginReviewSequence, reviewed[0].Sequence)
		}
		if rows[i].ReviewerModel == nil || *rows[i].ReviewerModel != "claude-opus-4-8" {
			t.Errorf("row %d ReviewerModel = %v, want claude-opus-4-8", i, rows[i].ReviewerModel)
		}
	}
	if rows[2].OriginReviewSequence != reviewed[1].Sequence {
		t.Errorf("row 2 sequence = %d, want second entry's %d", rows[2].OriginReviewSequence, reviewed[1].Sequence)
	}
	if rows[2].ReviewerModel == nil || *rows[2].ReviewerModel != "gpt-5.5" {
		t.Errorf("row 2 ReviewerModel = %v, want gpt-5.5", rows[2].ReviewerModel)
	}
	if reviewed[0].Sequence == reviewed[1].Sequence {
		t.Error("the two entries must carry distinct sequences")
	}
}

// TestImplementReview_ConditionClaim_ResolvesOnConfirmingVerdict is the #1956
// end-to-end integration test crossing every layer: the HTTP approvals handler
// records claims_concern_ids on the approval_submitted audit payload; the
// implement-review loop, on ONE confirming (non-reject) verdict, resolves the
// claimed plan-stage concern to terminal addressed_by_condition and appends a
// concern_addressed_by_condition lineage entry.
func TestImplementReview_ConditionClaim_ResolvesOnConfirmingVerdict(t *testing.T) {
	ar := newFakeApprovalRepo()
	rr := newApprovalRunRepo()
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: ar,
		RunRepo:      rr,
		AuditRepo:    au,
		ConcernRepo:  cr,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})

	planStage := rr.seedStage(run.StageStateAwaitingApproval)
	runID := planStage.RunID
	claimed := seedConcernRow(t, cr, runID, planStage.ID, concern.StageKindPlan, 5, "the retry cap is not enforced")

	// Approve the plan claiming the concern via the HTTP handler.
	w := submitApproval(t, s, planStage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, claimed.ID.String()))
	if w.Code != http.StatusOK {
		t.Fatalf("approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// Run the implement-review loop with a confirming reviewer.
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApproveWithConcerns},
		model:   "claude-opus-4-8",
	}
	implStageID := uuid.New()
	s.runImplementReviewInvocations(context.Background(), runID, implStageID,
		[]reviewerInvocation{{reviewer: reviewer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	rows, _ := cr.GetByIDs(context.Background(), []uuid.UUID{claimed.ID})
	if rows[0].State != concern.StateAddressedByCondition {
		t.Fatalf("claimed concern state = %q, want addressed_by_condition", rows[0].State)
	}

	entries := au.entriesByCategory(CategoryConcernAddressedByCondition)
	if len(entries) != 1 {
		t.Fatalf("concern_addressed_by_condition entries = %d, want 1", len(entries))
	}
	var payload map[string]any
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
		t.Fatalf("decode lineage payload: %v", err)
	}
	if payload["concern_id"] != claimed.ID.String() {
		t.Errorf("concern_id = %v, want %s", payload["concern_id"], claimed.ID)
	}
	if payload["prior_state"] != string(concern.StateRaised) {
		t.Errorf("prior_state = %v, want raised", payload["prior_state"])
	}
	if payload["reviewer_model"] != "claude-opus-4-8" {
		t.Errorf("reviewer_model = %v, want claude-opus-4-8", payload["reviewer_model"])
	}
	if _, ok := payload["approval_sequence"]; !ok {
		t.Error("lineage payload missing approval_sequence")
	}
	// The confirming_review_sequence must equal the implement_reviewed entry's
	// audit sequence (the lineage triple's review leg).
	reviewed := au.entriesByCategory("implement_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("implement_reviewed entries = %d, want 1", len(reviewed))
	}
	if payload["confirming_review_sequence"] != float64(reviewed[0].Sequence) {
		t.Errorf("confirming_review_sequence = %v, want the implement_reviewed sequence %d",
			payload["confirming_review_sequence"], reviewed[0].Sequence)
	}
}

// TestImplementReview_ConditionClaim_QualifiedWhenConfirmingReviewRaisesFreshConcerns
// is the #2066 cross-boundary wiring test: it drives the real
// runImplementReviewInvocations loop with a confirming approve_with_concerns
// reviewer that mints its OWN fresh implement concerns, and asserts the trace.go
// seam (persistReviewConcerns return -> fresh-ids capture ->
// resolveConditionClaimedPlanConcerns) qualifies the resolution. The claimed
// plan concern still resolves to addressed_by_condition, but the state_reason
// drops the unqualified "confirmed delivered" wording and the lineage payload
// cross-links the fresh implement concern ids minted in the SAME review. The
// direct-call unit tests bypass this seam by calling the resolver directly.
func TestImplementReview_ConditionClaim_QualifiedWhenConfirmingReviewRaisesFreshConcerns(t *testing.T) {
	ar := newFakeApprovalRepo()
	rr := newApprovalRunRepo()
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: ar,
		RunRepo:      rr,
		AuditRepo:    au,
		ConcernRepo:  cr,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})

	planStage := rr.seedStage(run.StageStateAwaitingApproval)
	runID := planStage.RunID
	claimed := seedConcernRow(t, cr, runID, planStage.ID, concern.StageKindPlan, 5, "the retry cap is not enforced")

	w := submitApproval(t, s, planStage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, claimed.ID.String()))
	if w.Code != http.StatusOK {
		t.Fatalf("approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// The confirming review is non-reject BUT raises its own fresh implement
	// concerns re-litigating the same substance (the run cae3666a shape).
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict: planreview.VerdictApproveWithConcerns,
			Concerns: []planreview.Concern{
				{Severity: planreview.SeverityHigh, Category: "correctness", Note: "the retry cap is STILL not enforced"},
			},
		},
		model: "claude-opus-4-8",
	}
	implStageID := uuid.New()
	s.runImplementReviewInvocations(context.Background(), runID, implStageID,
		[]reviewerInvocation{{reviewer: reviewer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	// The claim still resolves — the operator's binding condition is the authority.
	rows, _ := cr.GetByIDs(context.Background(), []uuid.UUID{claimed.ID})
	if rows[0].State != concern.StateAddressedByCondition {
		t.Fatalf("claimed concern state = %q, want addressed_by_condition", rows[0].State)
	}
	if strings.Contains(rows[0].StateReason, "confirmed delivered") {
		t.Errorf("state_reason = %q, must NOT assert unqualified \"confirmed delivered\" when the confirming review raised fresh concerns", rows[0].StateReason)
	}
	if !strings.Contains(rows[0].StateReason, "1 fresh implement concern") {
		t.Errorf("state_reason = %q, want it to name the fresh-concern count (1)", rows[0].StateReason)
	}

	// The fresh implement concern the review minted in the same pass.
	all, _ := cr.ListByRun(context.Background(), runID)
	var freshImplIDs []string
	for _, row := range all {
		if row.StageKind == concern.StageKindImplement {
			freshImplIDs = append(freshImplIDs, row.ID.String())
		}
	}
	if len(freshImplIDs) != 1 {
		t.Fatalf("minted implement concerns = %d, want 1", len(freshImplIDs))
	}

	entries := au.entriesByCategory(CategoryConcernAddressedByCondition)
	if len(entries) != 1 {
		t.Fatalf("concern_addressed_by_condition entries = %d, want 1", len(entries))
	}
	var payload map[string]any
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
		t.Fatalf("decode lineage payload: %v", err)
	}
	if payload["confirming_review_qualified"] != true {
		t.Errorf("confirming_review_qualified = %v, want true", payload["confirming_review_qualified"])
	}
	raw, ok := payload["confirming_review_fresh_concern_ids"].([]any)
	if !ok {
		t.Fatalf("confirming_review_fresh_concern_ids = %v, want a []string cross-linking the fresh concern", payload["confirming_review_fresh_concern_ids"])
	}
	got := make([]string, 0, len(raw))
	for _, v := range raw {
		got = append(got, v.(string))
	}
	if len(got) != 1 || got[0] != freshImplIDs[0] {
		t.Errorf("confirming_review_fresh_concern_ids = %v, want the minted implement concern %v", got, freshImplIDs)
	}
}

// TestImplementReview_ConditionClaim_RejectLeavesConcernOpen is the #1956
// reject control: an all-reject review round resolves nothing — the claimed
// concern stays open (the ONE-confirming-review contract).
func TestImplementReview_ConditionClaim_RejectLeavesConcernOpen(t *testing.T) {
	ar := newFakeApprovalRepo()
	rr := newApprovalRunRepo()
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		ApprovalRepo: ar,
		RunRepo:      rr,
		AuditRepo:    au,
		ConcernRepo:  cr,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage),
	})

	planStage := rr.seedStage(run.StageStateAwaitingApproval)
	runID := planStage.RunID
	claimed := seedConcernRow(t, cr, runID, planStage.ID, concern.StageKindPlan, 5, "condition")

	w := submitApproval(t, s, planStage.ID,
		fmt.Sprintf(`{"decision":"approve","claims_concern_ids":[%q]}`, claimed.ID.String()))
	if w.Code != http.StatusOK {
		t.Fatalf("approve status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "claude-opus-4-8",
	}
	implStageID := uuid.New()
	s.runImplementReviewInvocations(context.Background(), runID, implStageID,
		[]reviewerInvocation{{reviewer: reviewer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	rows, _ := cr.GetByIDs(context.Background(), []uuid.UUID{claimed.ID})
	if rows[0].State != concern.StateRaised {
		t.Errorf("claimed concern state = %q, want raised (a reject resolves nothing)", rows[0].State)
	}
	if n := len(au.entriesByCategory(CategoryConcernAddressedByCondition)); n != 0 {
		t.Errorf("concern_addressed_by_condition entries = %d, want 0 on an all-reject round", n)
	}
}

// TestImplementReviewLoop_StampsReviewerProvenance asserts the #1768 happy path
// for the implement loop: a codex-capable reviewer's probed CLI version AND
// binary path are resolved once via resolveReviewerProvenance and stamped
// end-to-end onto the emitted implement_reviewed audit payload (binding
// approval condition: BOTH fields).
func TestImplementReviewLoop_StampsReviewerProvenance(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &probingReviewer{
		version: "0.30.5 (codex-cli)",
		binary:  "/opt/codex-override",
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5-codex",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev, provider: "codex"}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	reviewed := au.entriesByCategory("implement_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("implement_reviewed entries = %d, want 1", len(reviewed))
	}
	var p planreview.ImplementReviewedPayload
	if err := json.Unmarshal(reviewed[0].Payload, &p); err != nil {
		t.Fatalf("unmarshal implement_reviewed payload: %v", err)
	}
	if p.ReviewerVersion != "0.30.5 (codex-cli)" {
		t.Errorf("ReviewerVersion = %q, want %q", p.ReviewerVersion, "0.30.5 (codex-cli)")
	}
	if p.ReviewerBinary != "/opt/codex-override" {
		t.Errorf("ReviewerBinary = %q, want %q", p.ReviewerBinary, "/opt/codex-override")
	}
}

// TestImplementReviewLoop_ProvenanceUnknownVersionDegrades asserts a codex
// reviewer whose CLI version is "unknown" still records a terminal
// implement_reviewed entry (NOT implement_review_failed) carrying
// reviewer_version=="unknown" — the provenance probe degrades without failing
// the review (#1768).
func TestImplementReviewLoop_ProvenanceUnknownVersionDegrades(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &probingReviewer{
		version: "unknown",
		binary:  "codex",
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "gpt-5-codex",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev, provider: "codex"}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if n := len(au.entriesByCategory("implement_review_failed")); n != 0 {
		t.Fatalf("implement_review_failed entries = %d, want 0 (an unknown version degrades, never fails)", n)
	}
	reviewed := au.entriesByCategory("implement_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("implement_reviewed entries = %d, want 1", len(reviewed))
	}
	var p planreview.ImplementReviewedPayload
	if err := json.Unmarshal(reviewed[0].Payload, &p); err != nil {
		t.Fatalf("unmarshal implement_reviewed payload: %v", err)
	}
	if p.ReviewerVersion != "unknown" {
		t.Errorf("ReviewerVersion = %q, want %q", p.ReviewerVersion, "unknown")
	}
	if p.ReviewerBinary != "codex" {
		t.Errorf("ReviewerBinary = %q, want %q", p.ReviewerBinary, "codex")
	}
}

// TestImplementReviewLoop_NonProbingReviewerOmitsProvenance asserts the
// both-fields omit path (binding approval condition): a reviewer that implements
// neither the versionProber nor the binaryReporter capability leaves BOTH
// reviewer_version and reviewer_binary empty, and the emitted implement_reviewed
// payload omits both keys (omitempty byte-compat).
func TestImplementReviewLoop_NonProbingReviewerOmitsProvenance(t *testing.T) {
	au := newSeqAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-8",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev, provider: "anthropic"}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	reviewed := au.entriesByCategory("implement_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("implement_reviewed entries = %d, want 1", len(reviewed))
	}
	if strings.Contains(string(reviewed[0].Payload), "reviewer_version") {
		t.Errorf("non-probing reviewer payload must omit reviewer_version: %s", reviewed[0].Payload)
	}
	if strings.Contains(string(reviewed[0].Payload), "reviewer_binary") {
		t.Errorf("non-probing reviewer payload must omit reviewer_binary: %s", reviewed[0].Payload)
	}
	var p planreview.ImplementReviewedPayload
	if err := json.Unmarshal(reviewed[0].Payload, &p); err != nil {
		t.Fatalf("unmarshal implement_reviewed payload: %v", err)
	}
	if p.ReviewerVersion != "" || p.ReviewerBinary != "" {
		t.Errorf("ReviewerVersion=%q ReviewerBinary=%q, want both empty for a non-probing reviewer", p.ReviewerVersion, p.ReviewerBinary)
	}
}

// TestImplementReviewLoop_FailedAppendSkipsConcernPersistence: when the
// audit append fails there is no sequence to stamp, so concern
// persistence for that verdict is skipped (warn-only) — the audit chain
// stays the sole sequence authority.
func TestImplementReviewLoop_FailedAppendSkipsConcernPersistence(t *testing.T) {
	au := newAuditFake()
	au.appendErr = errors.New("db down")
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict:  planreview.VerdictApproveWithConcerns,
			Concerns: []planreview.Concern{{Severity: planreview.SeverityMedium, Category: "scope", Note: "n"}},
		},
		model: "claude-opus-4-8",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author", "", "", planreview.DefaultReviewBudget, "", 0)

	rows, _ := cr.ListByRun(context.Background(), runID)
	if len(rows) != 0 {
		t.Errorf("persisted concerns = %d, want 0 when the append failed", len(rows))
	}
}

// TestImplementReviewLoop_ConcernInsertFailureDoesNotFailLoop: a concern
// store failure warn-logs and never affects the loop's verdict handling —
// the audit payload remains authoritative.
func TestImplementReviewLoop_ConcernInsertFailureDoesNotFailLoop(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	cr.insertErr = errors.New("store down")
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict:  planreview.VerdictReject,
			Concerns: []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "correctness", Note: "n"}},
		},
		model: "claude-opus-4-8",
	}
	hasRejection := s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author", "", "", planreview.DefaultReviewBudget, "", 0)

	if !hasRejection {
		t.Error("hasRejection = false, want true (insert failure must not mask the verdict)")
	}
	if len(au.entriesByCategory("implement_reviewed")) != 1 {
		t.Error("the implement_reviewed entry must still have appended")
	}
}

// TestImplementReviewLoop_AdvisoryReject_LeavesConcernOpenForMergeGate is
// CONDITION 2(b) of #2884. Control 2 removes the trace-time gating-reject
// dispatch for fix-ups; in this repo's advisory-reviewer deployment (every
// shipped spec/preset declares implement reviewers with human>0, so they never
// gate) the protection that actually holds is that a rejecting re-review still
// leaves its concerns OPEN, so they surface at the operator's merge gate rather
// than being silently dropped. A rejecting ADVISORY review that raises a NEW
// concern must persist it in an open state — ListOpenByRun (the merge gate's
// source) returns it — while the loop reports the rejection WITHOUT the caller
// failing the stage (advisory authority).
func TestImplementReviewLoop_AdvisoryReject_LeavesConcernOpenForMergeGate(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict:  planreview.VerdictReject,
			Concerns: []planreview.Concern{{Severity: planreview.SeverityHigh, Category: "correctness", Note: "unhandled nil deref on the fixed path"}},
		},
		model: "claude-opus-4-8",
	}
	hasRejection := s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author", "", "", planreview.DefaultReviewBudget, "pushed-head-sha", 0)

	if !hasRejection {
		t.Error("hasRejection = false, want true (an advisory reject is still a rejection the caller may act on)")
	}
	open, err := cr.ListOpenByRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListOpenByRun: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("open concerns = %d, want 1 (a rejecting re-review's concern must stay open for the merge gate)", len(open))
	}
	if !open[0].State.IsOpen() {
		t.Errorf("concern state = %q, want an open state so the merge gate surfaces it", open[0].State)
	}
}

// ---------------------------------------------------------------------------
// Delta-verifying re-reviews + resolution processing (#984)
// ---------------------------------------------------------------------------

// TestImplementReviewLoop_ConfirmedResolutionTransitionsToAddressed is the
// #984 wire → decode → process → store seam: a reviewer verdict carrying a
// confirmed concern_resolutions entry transitions the seeded
// addressed_pending row to addressed, and the resolutions are recorded on
// the authoritative implement_reviewed audit payload.
func TestImplementReviewLoop_ConfirmedResolutionTransitionsToAddressed(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	row := seedConcernRow(t, cr, runID, stageID, concern.StageKindImplement, 100, "unhandled error path")
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{row.ID}, "routed"); err != nil {
		t.Fatalf("seed addressed_pending: %v", err)
	}

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict: planreview.VerdictApprove,
			ConcernResolutions: []planreview.ConcernResolution{
				{ID: row.ID.String(), Resolution: "confirmed", Note: "the fixup handles the error"},
			},
		},
		model: "claude-opus-4-8",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author", "", "", planreview.DefaultReviewBudget, "", 0)

	rows, _ := cr.GetByIDs(context.Background(), []uuid.UUID{row.ID})
	if rows[0].State != concern.StateAddressed {
		t.Errorf("state = %q, want addressed", rows[0].State)
	}
	if rows[0].StateReason != "the fixup handles the error" {
		t.Errorf("state_reason = %q, want the resolution note", rows[0].StateReason)
	}

	reviewed := au.entriesByCategory("implement_reviewed")
	if len(reviewed) != 1 {
		t.Fatalf("implement_reviewed entries = %d, want 1", len(reviewed))
	}
	var p planreview.ImplementReviewedPayload
	if err := json.Unmarshal(reviewed[0].Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if len(p.ConcernResolutions) != 1 || p.ConcernResolutions[0].ID != row.ID.String() ||
		p.ConcernResolutions[0].Resolution != "confirmed" {
		t.Errorf("payload resolutions = %+v, want the confirmed entry recorded authoritatively", p.ConcernResolutions)
	}
}

// TestImplementReviewLoop_ReopenWinsBothOrders pins #984's REOPEN WINS
// contract across heterogeneous reviewers in BOTH arrival orders: a
// confirm landing before the reopen is overridden (addressed → reopened
// is a valid edge), and a confirm landing after the reopen is rejected
// by the state machine (reopened → addressed is absent, warn-skipped).
// Both interleavings end reopened — order-independent, no reconciliation
// pass.
func TestImplementReviewLoop_ReopenWinsBothOrders(t *testing.T) {
	for _, tc := range []struct {
		name        string
		resolutions [2]string // reviewer A's then reviewer B's resolution
	}{
		{"confirm_then_reopen", [2]string{"confirmed", "reopened"}},
		{"reopen_then_confirm", [2]string{"reopened", "confirmed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			au := newSeqAuditFake()
			cr := newFakeConcernRepo()
			s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
			runID, stageID := uuid.New(), uuid.New()

			row := seedConcernRow(t, cr, runID, stageID, concern.StageKindImplement, 100, "contested concern")
			if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{row.ID}, "routed"); err != nil {
				t.Fatalf("seed addressed_pending: %v", err)
			}

			revA := &fakePlanReviewer{
				verdict: &planreview.ReviewVerdict{
					Verdict:            planreview.VerdictApprove,
					ConcernResolutions: []planreview.ConcernResolution{{ID: row.ID.String(), Resolution: tc.resolutions[0]}},
				},
				model: "claude-opus-4-8",
			}
			revB := &fakePlanReviewer{
				verdict: &planreview.ReviewVerdict{
					Verdict:            planreview.VerdictApprove,
					ConcernResolutions: []planreview.ConcernResolution{{ID: row.ID.String(), Resolution: tc.resolutions[1]}},
				},
				model: "gpt-5.5",
			}
			s.runImplementReviewInvocations(context.Background(), runID, stageID,
				[]reviewerInvocation{{reviewer: revA}, {reviewer: revB}},
				planreview.AuthorityAdvisory, "prompt", "author", "", "", planreview.DefaultReviewBudget, "", 0)

			rows, _ := cr.GetByIDs(context.Background(), []uuid.UUID{row.ID})
			if rows[0].State != concern.StateReopened {
				t.Errorf("state = %q, want reopened (reopen wins over confirm in order %v)", rows[0].State, tc.resolutions)
			}
		})
	}
}

// TestImplementReviewLoop_SloppyResolutionsWarnSkip: every malformed or
// inapplicable resolution entry — garbage UUID, unknown ID, unknown
// resolution string, a plan-stage concern's ID — is warn-skipped while
// the valid sibling entry still applies, and the loop returns normally.
// A sloppy reviewer can never wedge the gate (#984 / #982 posture).
func TestImplementReviewLoop_SloppyResolutionsWarnSkip(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	valid := seedConcernRow(t, cr, runID, stageID, concern.StageKindImplement, 100, "valid concern")
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{valid.ID}, "routed"); err != nil {
		t.Fatalf("seed addressed_pending: %v", err)
	}
	planConcern := seedConcernRow(t, cr, runID, uuid.New(), concern.StageKindPlan, 90, "plan-stage concern")

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict: planreview.VerdictApprove,
			ConcernResolutions: []planreview.ConcernResolution{
				{ID: "not-a-uuid", Resolution: "confirmed"},
				{ID: uuid.NewString(), Resolution: "confirmed"},        // unknown ID
				{ID: planConcern.ID.String(), Resolution: "confirmed"}, // plan-stage concern
				{ID: valid.ID.String(), Resolution: "fixed-i-promise"}, // unknown resolution string
				{ID: valid.ID.String(), Resolution: "confirmed"},       // the valid sibling
			},
		},
		model: "claude-opus-4-8",
	}
	hasRejection := s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author", "", "", planreview.DefaultReviewBudget, "", 0)
	if hasRejection {
		t.Error("hasRejection = true, want false (sloppy resolutions must not affect the verdict)")
	}

	rows, _ := cr.GetByIDs(context.Background(), []uuid.UUID{valid.ID, planConcern.ID})
	if rows[0].State != concern.StateAddressed {
		t.Errorf("valid concern state = %q, want addressed (valid sibling still applied)", rows[0].State)
	}
	if rows[1].State != concern.StateRaised {
		t.Errorf("plan concern state = %q, want raised (a reviewer can never touch a plan-stage concern)", rows[1].State)
	}
}

// TestShipTrace_ImplementReview_PriorConcernsThreadedIntoPrompt is the
// #984 cross-boundary prompt test: seeded addressed_pending AND waived
// concern rows for the stage reach the built reviewer prompt's delta-
// verification section end-to-end through the trace-upload path —
// the waived one with the operator's audited reason and the not-
// re-litigable framing, the addressed_pending one under the mandatory-
// resolution rule.
func TestShipTrace_ImplementReview_PriorConcernsThreadedIntoPrompt(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr

	pending := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 100, "unhandled error path")
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{pending.ID}, "routed"); err != nil {
		t.Fatalf("seed addressed_pending: %v", err)
	}
	waived := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 101, "doc companion drift")
	if _, err := cr.ApplyResolution(context.Background(), waived.ID, concern.StateWaived, "accepted trade-off"); err != nil {
		t.Fatalf("seed waived: %v", err)
	}
	// A foreign-stage concern must NOT thread into this stage's prompt.
	foreign := seedConcernRow(t, cr, runRow.ID, uuid.New(), concern.StageKindImplement, 102, "other-stage concern")

	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		// The OPEN (addressed_pending) concern stays in the delta-verification section.
		"### Prior concerns (delta verification)",
		pending.ID.String(),
		"state: addressed_pending",
		"you MUST emit exactly one entry in the verdict's `concern_resolutions` array",
		// Since #1913 the WAIVED concern moved into the settled ledger.
		"### Settled concerns (operator arbitrations and resolved findings — binding)",
		waived.ID.String(),
		"state: waived",
		"operator waived reason: accepted trade-off",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q from threaded concerns:\n%s", want, got)
		}
	}
	if strings.Contains(got, foreign.ID.String()) {
		t.Errorf("reviewer prompt must not carry another stage's concern %s:\n%s", foreign.ID, got)
	}
}

// TestShipTrace_ImplementReview_NoConcerns_PromptUnchanged: a stage with
// no recorded concerns dispatches a review prompt with neither the
// prior-concerns section nor the schema's concern_resolutions member —
// the first review's prompt is unchanged from the pre-#984 output (the
// byte-level identity is pinned in prompt_test.go; this guards the
// trace-handler seam).
func TestShipTrace_ImplementReview_NoConcerns_PromptUnchanged(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	s.cfg.ConcernRepo = newFakeConcernRepo()

	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	w := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	if strings.Contains(got, "### Prior concerns") {
		t.Errorf("concern-free stage must not render the prior-concerns section:\n%s", got)
	}
	if strings.Contains(got, "concern_resolutions") {
		t.Errorf("concern-free stage must not extend the verdict schema:\n%s", got)
	}
}

// TestWaiveConcern_SuppressedFromOpenConcernsButThreadedIntoPrompt is the
// #984 done-means end-to-end: after the operator waives a concern through
// the real handler, it disappears from GET /v0/runs/{id}'s open-states-
// only concerns block AND appears only in the next re-review prompt's
// not-re-litigable section.
func TestWaiveConcern_SuppressedFromOpenConcernsButThreadedIntoPrompt(t *testing.T) {
	reviewer := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "claude-opus-4-7",
	}
	s, sf, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr

	stillOpen := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 100, "still open")
	toWaive := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 101, "waive me")

	// Waive through the real handler so the audit-first contract runs.
	if w := postWaive(t, s, toWaive.ID.String(), waiveConcernRequest{Reason: "false positive"}); w.Code != http.StatusOK {
		t.Fatalf("waive status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// The run's concerns block lists ONLY the open concern.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runRow.ID.String(), nil)
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("get run status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal run: %v", err)
	}
	if resp.Concerns == nil {
		t.Fatalf("concerns block missing:\n%s", w.Body.String())
	}
	if resp.Concerns.Open != 1 {
		t.Errorf("concerns.open = %d, want 1 (the waived concern is suppressed)", resp.Concerns.Open)
	}
	for _, item := range resp.Concerns.Items {
		if item.ID == toWaive.ID {
			t.Errorf("waived concern %s listed in the open-concerns block", toWaive.ID)
		}
	}

	// The re-review prompt carries the waived concern ONLY in the
	// not-re-litigable prior-concerns section, with the audited reason.
	priv, _ := sf.issue(t, runRow.ID)
	bundleBytes := implementDiffBundle(t,
		[]map[string]string{{"path": "backend/internal/foo/foo.go", "status": "M"}})
	wr := shipRequest(t, s, runRow.ID, implStage.ID, "raw", priv, bundleBytes, "")
	if wr.Code != http.StatusAccepted {
		t.Fatalf("ship status = %d, want 202:\n%s", wr.Code, wr.Body.String())
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		// Since #1913 the waived concern rides the settled ledger, with the
		// audited reason; the still-open concern stays in the prior-concerns section.
		"### Settled concerns (operator arbitrations and resolved findings — binding)",
		toWaive.ID.String(),
		"state: waived",
		"operator waived reason: false positive",
		"### Prior concerns (delta verification)",
		stillOpen.ID.String(),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reviewer prompt missing %q:\n%s", want, got)
		}
	}
}

// ---------------------------------------------------------------------------
// #1725: delta re-reviews after fix-up. On a post-fix-up re-review (prior
// concerns present), runImplementReviews replaces the full base..head PR diff
// with ONLY the fix-up delta since the previous review's head, via
// githubclient.ComparePatch. First reviews and every named fail-closed degrade
// keep the full diff. These cross-boundary tests drive runImplementReviews
// directly (the same seam the #1407 integration tests use) so the current head
// SHA is controllable, and assert on the prompt the reviewer actually received.
// ---------------------------------------------------------------------------

// deltaCompareBody is a ComparePatch response DISTINCT from the full bundle
// diff, so a test can prove the fix-up delta (not the full PR diff) reached the
// reviewer. Its head SHA matches the current head passed to runImplementReviews.
const deltaCompareBody = `{
	"total_commits": 1,
	"commits": [{"sha":"currenthead"}],
	"files": [{"filename":"delta/only.go","status":"modified","changes":2,"patch":"@@ -1 +1 @@\n-a\n+DELTA_MARKER"}]
}`

// fullReReviewBundleDiff is the full base..head diff handed to
// runImplementReviews; a delta re-review must REPLACE it with the ComparePatch
// delta, and every degrade path must RETAIN it.
func fullReReviewBundleDiff() policy.Diff {
	return policy.Diff{
		ChangedFiles: []policy.ChangedFile{{Path: "full/only.go", Status: policy.StatusModified}},
		Patch:        "diff --git a/full/only.go b/full/only.go\n@@ -1 +1 @@\n-x\n+FULL_MARKER\n",
	}
}

// failingComparePatchClient builds a githubclient.Client whose compare endpoint
// returns 500, so ComparePatch returns an error — the #1725 compare-error
// degrade mode.
func failingComparePatchClient(t *testing.T) *githubclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL,
		Tokens: &fakeTokenProvider{tok: "ghs_t"},
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		AppJWT: func() (string, error) { return "ghs_jwt", nil },
	}
}

// seedReReview wires the re-review preconditions onto a fresh implement-review
// server: a concern store with one addressed_pending concern for the stage (so
// priorConcernsForReview is non-empty → the re-review branch), an installation +
// open PR on the run, and (when priorHead != "") a prior implement_review_started
// head entry so resolvePriorReviewedHeadSHA resolves. Returns the concern repo.
func seedReReview(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID, priorHead string) *fakeConcernRepo {
	t.Helper()
	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr
	c := seedConcernRow(t, cr, runRow.ID, stageID, concern.StageKindImplement, 100, "unhandled error path")
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{c.ID}, "routed"); err != nil {
		t.Fatalf("seed addressed_pending: %v", err)
	}
	inst := int64(55)
	runRow.InstallationID = &inst
	prURL := "https://github.com/kuhlman-labs/example/pull/7"
	runRow.PullRequestURL = &prURL
	if priorHead != "" {
		// Seed the prior head as the previous round's implement_reviewed entry
		// (resolvePriorReviewedHeadSHA priority 1). Deliberately NOT as
		// implement_review_started: the #797 pre-dispatch dedup keys on
		// (stage_id, implement_review_started.head_sha), so seeding a started
		// entry whose head_sha equals the current head would suppress the whole
		// re-review instead of exercising the delta/degrade path under test.
		sid := stageID
		seedHeadEntry(au, runRow.ID, &sid, "implement_reviewed", 50, map[string]any{"head_sha": priorHead})
	}
	return cr
}

// assertFullDiffRetained asserts the reviewer prompt carries the FULL bundle
// diff (the degrade fallback) and NOT the ComparePatch delta or the delta
// framing.
func assertFullDiffRetained(t *testing.T, prompt string) {
	t.Helper()
	for _, want := range []string{"FULL_MARKER", "full/only.go"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("degrade must retain the full diff, missing %q:\n%s", want, prompt)
		}
	}
	for _, absent := range []string{"DELTA_MARKER", "delta/only.go", "This is a DELTA re-review after a fix-up."} {
		if strings.Contains(prompt, absent) {
			t.Errorf("degrade must NOT carry the delta marker/framing %q:\n%s", absent, prompt)
		}
	}
}

// TestRunImplementReviews_FirstReview_UsesFullDiff (case a): a first review (no
// prior concerns) never enters the delta branch — the full bundle diff reaches
// the reviewer and no delta framing renders, even with a GitHub client wired.
func TestRunImplementReviews_FirstReview_UsesFullDiff(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	// A GitHub client + PR + prior head are present, but with NO prior concerns
	// the re-review branch is never entered.
	s.cfg.ConcernRepo = newFakeConcernRepo()
	s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
	inst := int64(55)
	runRow.InstallationID = &inst
	prURL := "https://github.com/kuhlman-labs/example/pull/7"
	runRow.PullRequestURL = &prURL
	sid := implStage.ID
	seedHeadEntry(au, runRow.ID, &sid, "implement_review_started", 50, map[string]any{"head_sha": "priorhead"})

	if s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, fullReReviewBundleDiff(), nil, "currenthead", nil) {
		t.Fatal("gating approve must not gate")
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	assertFullDiffRetained(t, reviewer.calls[0])
}

// TestRunImplementReviews_ReReview_WaivedOnlyUsesFullDiff (waived-only edge
// path, #1725): a re-review whose only prior concerns are WAIVED — none routed
// for fix-up (no addressed_pending row) — must NOT collapse to the ComparePatch
// delta. priorConcernsForReview threads waived concerns as not-re-litigable
// context, so gating the delta on len(PriorConcerns) alone would wrongly fire
// here; the addressed_pending discriminator keeps the full bundle diff and no
// delta framing renders even with a GitHub client + PR + prior head all wired.
func TestRunImplementReviews_ReReview_WaivedOnlyUsesFullDiff(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)

	// Seed the full delta preconditions (GitHub client, PR, prior head) EXCEPT
	// the routed concern: the sole prior concern is waived, never addressed_pending.
	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr
	waived := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 100, "accepted trade-off")
	if _, err := cr.ApplyResolution(context.Background(), waived.ID, concern.StateWaived, "operator waived"); err != nil {
		t.Fatalf("seed waived: %v", err)
	}
	s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
	inst := int64(55)
	runRow.InstallationID = &inst
	prURL := "https://github.com/kuhlman-labs/example/pull/7"
	runRow.PullRequestURL = &prURL
	sid := implStage.ID
	seedHeadEntry(au, runRow.ID, &sid, "implement_reviewed", 50, map[string]any{"head_sha": "priorhead"})

	if s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, fullReReviewBundleDiff(), nil, "currenthead", nil) {
		t.Fatal("gating approve must not gate")
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	// Since #1913 the waived concern rides the SETTLED ledger, not the
	// prior-concerns delta-verification section; with no open concern the
	// delta-verification section is absent entirely.
	for _, want := range []string{"### Settled concerns (operator arbitrations and resolved findings — binding)", "state: waived"} {
		if !strings.Contains(got, want) {
			t.Errorf("waived-only re-review prompt missing settled-ledger fidelity %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "### Prior concerns (delta verification)") {
		t.Errorf("waived-only re-review must NOT render the open prior-concerns section:\n%s", got)
	}
	// …and the diff must be the FULL bundle diff, NOT the ComparePatch delta.
	assertFullDiffRetained(t, got)
}

// TestRunImplementReviews_ReReview_UsesComparePatchDelta (cases b + c): a
// post-fix-up re-review substitutes the ComparePatch delta for the full diff,
// renders the delta framing, AND preserves the "### Prior concerns (delta
// verification)" block + the concern_resolutions verdict-schema member (#984
// fidelity).
func TestRunImplementReviews_ReReview_UsesComparePatchDelta(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	seedReReview(t, s, au, runRow, implStage.ID, "priorhead")
	s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)

	if s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, fullReReviewBundleDiff(), nil, "currenthead", nil) {
		t.Fatal("gating approve must not gate")
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	// (b) the ComparePatch delta replaced the full bundle diff.
	for _, want := range []string{"DELTA_MARKER", "delta/only.go", "This is a DELTA re-review after a fix-up."} {
		if !strings.Contains(got, want) {
			t.Errorf("re-review prompt missing delta content %q:\n%s", want, got)
		}
	}
	for _, absent := range []string{"FULL_MARKER", "full/only.go"} {
		if strings.Contains(got, absent) {
			t.Errorf("re-review prompt must NOT carry the full diff %q:\n%s", absent, got)
		}
	}
	// (c) prior-concerns delta-verification fidelity is preserved.
	for _, want := range []string{
		"### Prior concerns (delta verification)",
		"concern_resolutions",
		"state: addressed_pending",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("re-review prompt missing delta-verification fidelity %q:\n%s", want, got)
		}
	}
}

// TestRunImplementReviews_ReReview_DegradesToFullDiff table-drives every named
// #1725 fail-closed mode, each asserting fallback to the full diff. A delta
// GitHub client is wired in every case EXCEPT the no-client one, so a fallback
// proves the guard (not a missing client) forced it.
func TestRunImplementReviews_ReReview_DegradesToFullDiff(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID)
		curHead string
	}{
		{
			name: "no_github_client",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				seedReReview(t, s, au, runRow, stageID, "priorhead")
				s.cfg.GitHub = nil
			},
			curHead: "currenthead",
		},
		{
			name: "no_installation",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				seedReReview(t, s, au, runRow, stageID, "priorhead")
				s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
				runRow.InstallationID = nil
			},
			curHead: "currenthead",
		},
		{
			name: "missing_pr_number",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				seedReReview(t, s, au, runRow, stageID, "priorhead")
				s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
				runRow.PullRequestURL = nil
			},
			curHead: "currenthead",
		},
		{
			name: "empty_current_head",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				seedReReview(t, s, au, runRow, stageID, "priorhead")
				s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
			},
			curHead: "", // no current head to diff against
		},
		{
			name: "prior_head_unresolvable",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				// priorHead="" seeds no head entry and no ledger, so the resolver
				// returns "".
				seedReReview(t, s, au, runRow, stageID, "")
				s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
			},
			curHead: "currenthead",
		},
		{
			name: "prior_head_equals_current",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				// The prior-reviewed head equals the current head — a degenerate
				// no-op compare that would starve the reviewer of any diff.
				seedReReview(t, s, au, runRow, stageID, "currenthead")
				s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
			},
			curHead: "currenthead",
		},
		{
			name: "repo_parse_error",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				seedReReview(t, s, au, runRow, stageID, "priorhead")
				s.cfg.GitHub = cannedComparePatchClient(t, deltaCompareBody)
				runRow.Repo = "no-slash-here" // parseRepoOwnerName fails
			},
			curHead: "currenthead",
		},
		{
			name: "compare_error",
			mutate: func(t *testing.T, s *Server, au *auditFake, runRow *run.Run, stageID uuid.UUID) {
				seedReReview(t, s, au, runRow, stageID, "priorhead")
				s.cfg.GitHub = failingComparePatchClient(t)
			},
			curHead: "currenthead",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
			s, _, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
			tc.mutate(t, s, au, runRow, implStage.ID)

			if s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, fullReReviewBundleDiff(), nil, tc.curHead, nil) {
				t.Fatal("gating approve must not gate")
			}
			reviewer.mu.Lock()
			defer reviewer.mu.Unlock()
			if len(reviewer.calls) != 1 {
				t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
			}
			assertFullDiffRetained(t, reviewer.calls[0])
		})
	}
}

// TestResolvePriorReviewedHeadSHA covers the #1725 prior-head resolver's
// source precedence: (1) newest implement_reviewed head, (2) newest
// implement_review_started head when no reviewed head, (3) second-newest
// DISTINCT reported-head ledger entry when no review entry carries a head, and
// the "" miss.
func TestResolvePriorReviewedHeadSHA(t *testing.T) {
	stageID := uuid.New()
	other := uuid.New()

	t.Run("prefers newest implement_reviewed head", func(t *testing.T) {
		au := newAuditFake()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		runID := uuid.New()
		sid := stageID
		seedHeadEntry(au, runID, &sid, "implement_reviewed", 10, map[string]any{"head_sha": "reviewed-old"})
		seedHeadEntry(au, runID, &sid, "implement_reviewed", 20, map[string]any{"head_sha": "reviewed-new"})
		seedHeadEntry(au, runID, &sid, "implement_review_started", 30, map[string]any{"head_sha": "started"})
		// A different stage's reviewed head must be ignored.
		osid := other
		seedHeadEntry(au, runID, &osid, "implement_reviewed", 40, map[string]any{"head_sha": "other-stage"})
		if got := s.resolvePriorReviewedHeadSHA(context.Background(), runID, stageID); got != "reviewed-new" {
			t.Errorf("resolvePriorReviewedHeadSHA = %q, want reviewed-new", got)
		}
	})

	t.Run("falls back to implement_review_started head", func(t *testing.T) {
		au := newAuditFake()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		runID := uuid.New()
		sid := stageID
		// No implement_reviewed head carries a SHA; the started head does.
		seedHeadEntry(au, runID, &sid, "implement_reviewed", 10, map[string]any{}) // head_sha absent
		seedHeadEntry(au, runID, &sid, "implement_review_started", 20, map[string]any{"head_sha": "started-head"})
		if got := s.resolvePriorReviewedHeadSHA(context.Background(), runID, stageID); got != "started-head" {
			t.Errorf("resolvePriorReviewedHeadSHA = %q, want started-head", got)
		}
	})

	t.Run("falls back to second-newest ledger head", func(t *testing.T) {
		au := newAuditFake()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		runID := uuid.New()
		// No review entry carries a head; the ledger has PR-open then fixup.
		seedHeadEntry(au, runID, nil, "pull_request_opened", 10, map[string]any{"head_sha": "prior-ledger-head"})
		seedHeadEntry(au, runID, nil, "fixup_pushed", 20, map[string]any{"head_sha": "current-ledger-head"})
		if got := s.resolvePriorReviewedHeadSHA(context.Background(), runID, stageID); got != "prior-ledger-head" {
			t.Errorf("resolvePriorReviewedHeadSHA = %q, want prior-ledger-head (second-newest)", got)
		}
	})

	t.Run("returns empty on total miss", func(t *testing.T) {
		au := newAuditFake()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		if got := s.resolvePriorReviewedHeadSHA(context.Background(), uuid.New(), stageID); got != "" {
			t.Errorf("resolvePriorReviewedHeadSHA = %q, want empty on no entries", got)
		}
	})
}

// ---------------------------------------------------------------------------
// #1913: re-review convergence — multi-round delta + settled ledger + the
// deterministic re-litigation guard.
// ---------------------------------------------------------------------------

// deltaCompareBodyFor builds a ComparePatch response with a distinct marker +
// filename so a test can prove which round's delta reached the reviewer.
func deltaCompareBodyFor(marker, file string) string {
	return `{"total_commits":1,"commits":[{"sha":"x"}],"files":[{"filename":"` + file +
		`","status":"modified","changes":2,"patch":"@@ -1 +1 @@\n-a\n+` + marker + `"}]}`
}

// spanAwareComparePatchClient returns a ComparePatch client whose response is
// keyed on the base...head span in the compare URL path — so a multi-round test
// can prove round N's compare spans priorReviewedHead(N-1)..currentHead. A path
// matching no configured span returns 500 (a compare error → the caller degrades
// to the full diff, which the test would catch).
//
// onRequest, when supplied, fires once per SERVED compare request (matched or
// 500) so a caller can count forge round-trips — which is what makes a "this
// degrade must not reach the forge" claim load-bearing (#3029 fix-up).
func spanAwareComparePatchClient(t *testing.T, bySpan map[string]string, onRequest ...func()) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		for _, fn := range onRequest {
			fn()
		}
		for span, body := range bySpan {
			if strings.Contains(r.URL.Path, span) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, body)
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL,
		Tokens: &fakeTokenProvider{tok: "ghs_t"},
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		AppJWT: func() (string, error) { return "ghs_jwt", nil },
	}
}

// TestRunImplementReviews_MultiRoundDeltaPerRound is the #1913 multi-round delta
// regression: rounds 2 AND 3 each receive the ComparePatch delta spanning the
// PREVIOUS round's reviewed head..the current head — never the full bundle diff
// and never the OTHER round's delta. Round 2 compares h1...h2 (h1 = round 1's
// reviewed head, seeded as an implement_review_started head); round 2's own
// started(h2) entry then becomes round 3's prior head, so round 3 compares
// h2...h3. This pins that the #1725 delta gate fires per-round for N>=2.
func TestRunImplementReviews_MultiRoundDeltaPerRound(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)

	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr
	// A routed (addressed_pending) concern makes every round a fix-up delta round.
	c := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 100, "unhandled error path")
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{c.ID}, "routed"); err != nil {
		t.Fatalf("route: %v", err)
	}
	inst := int64(55)
	runRow.InstallationID = &inst
	prURL := "https://github.com/kuhlman-labs/example/pull/7"
	runRow.PullRequestURL = &prURL
	s.cfg.GitHub = spanAwareComparePatchClient(t, map[string]string{
		"h1...h2": deltaCompareBodyFor("ROUND2_DELTA", "round2/only.go"),
		"h2...h3": deltaCompareBodyFor("ROUND3_DELTA", "round3/only.go"),
	})

	// Round 1's reviewed head is h1, seeded as a started head so the resolver
	// carries it forward (a real implement_reviewed entry carries no head_sha).
	sid := implStage.ID
	seedHeadEntry(au, runRow.ID, &sid, "implement_review_started", 40, map[string]any{"head_sha": "h1"})

	// Round 2: prior head h1, current head h2 → compare h1...h2.
	if s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, fullReReviewBundleDiff(), nil, "h2", nil) {
		t.Fatal("round 2 gating approve must not gate")
	}
	// Round 3: prior head h2 (round 2's own started entry), current head h3 → compare h2...h3.
	if s.runImplementReviews(t.Context(), runRow.ID, implStage.ID, fullReReviewBundleDiff(), nil, "h3", nil) {
		t.Fatal("round 3 gating approve must not gate")
	}

	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 2 {
		t.Fatalf("reviewer invoked %d times, want 2 (one per re-review round)", len(reviewer.calls))
	}
	round2, round3 := reviewer.calls[0], reviewer.calls[1]

	// Round 2 carries ONLY its own delta + the delta framing.
	for _, want := range []string{"ROUND2_DELTA", "round2/only.go", "This is a DELTA re-review after a fix-up."} {
		if !strings.Contains(round2, want) {
			t.Errorf("round 2 prompt missing %q:\n%s", want, round2)
		}
	}
	for _, absent := range []string{"FULL_MARKER", "full/only.go", "ROUND3_DELTA"} {
		if strings.Contains(round2, absent) {
			t.Errorf("round 2 prompt must NOT carry %q (its delta must span h1...h2 only):\n%s", absent, round2)
		}
	}
	// Round 3 carries ONLY its own delta + the delta framing.
	for _, want := range []string{"ROUND3_DELTA", "round3/only.go", "This is a DELTA re-review after a fix-up."} {
		if !strings.Contains(round3, want) {
			t.Errorf("round 3 prompt missing %q:\n%s", want, round3)
		}
	}
	for _, absent := range []string{"FULL_MARKER", "full/only.go", "ROUND2_DELTA"} {
		if strings.Contains(round3, absent) {
			t.Errorf("round 3 prompt must NOT carry %q (its delta must span h2...h3 only):\n%s", absent, round3)
		}
	}
}

// TestRunImplementReviews_SettledLedgerThreading pins step 5(ii): after a waive,
// a defer, and a confirmed (addressed) resolution, the next round's prompt
// renders all three in the settled ledger with the operator reasons — and the
// DEFERRED concern (invisible to the reviewer before #1913) is present.
func TestRunImplementReviews_SettledLedgerThreading(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr
	ctx := context.Background()

	waived := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 100, "waived finding")
	if _, err := cr.ApplyResolution(ctx, waived.ID, concern.StateWaived, "operator accepts it"); err != nil {
		t.Fatalf("waive: %v", err)
	}
	deferred := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 101, "deferred finding")
	if _, err := cr.ApplyResolution(ctx, deferred.ID, concern.StateDeferred, "filed follow-up #999"); err != nil {
		t.Fatalf("defer: %v", err)
	}
	addressed := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 102, "resolved finding")
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{addressed.ID}, "routed"); err != nil {
		t.Fatalf("route: %v", err)
	}
	if _, err := cr.ApplyResolution(ctx, addressed.ID, concern.StateAddressed, "confirmed by reviewer"); err != nil {
		t.Fatalf("confirm: %v", err)
	}

	if s.runImplementReviews(t.Context(), runRow.ID, implStage.ID,
		policy.Diff{ChangedFiles: []policy.ChangedFile{{Path: "backend/internal/foo/foo.go", Status: policy.StatusModified}}}, nil, "", nil) {
		t.Fatal("gating approve must not gate")
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		"### Settled concerns (operator arbitrations and resolved findings — binding)",
		waived.ID.String(), "state: waived", "operator waived reason: operator accepts it",
		deferred.ID.String(), "state: deferred", "operator deferred reason: filed follow-up #999",
		addressed.ID.String(), "state: addressed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("settled ledger missing %q:\n%s", want, got)
		}
	}
	// No open concern → the delta-verification prior-concerns section is absent.
	if strings.Contains(got, "### Prior concerns (delta verification)") {
		t.Errorf("all-settled run must not render the open prior-concerns section:\n%s", got)
	}
}

// guardServer builds a minimal server wired with a concern store + audit fake
// for the persistReviewConcerns re-litigation-guard matrix.
func guardServer(t *testing.T) (*Server, *fakeConcernRepo, *auditFake) {
	t.Helper()
	au := newAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	return s, cr, au
}

// countRaisedWithNote counts freshly-minted (raised) concern rows with the note.
func countRaisedWithNote(cr *fakeConcernRepo, note string) int {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	n := 0
	for _, r := range cr.rows {
		if r.Note == note && r.State == concern.StateRaised {
			n++
		}
	}
	return n
}

// countSuppressionAudits counts appended audit entries of a category.
func countSuppressionAudits(au *auditFake, category string) int {
	au.mu.Lock()
	defer au.mu.Unlock()
	n := 0
	for _, ap := range au.appended {
		if ap.Category == category {
			n++
		}
	}
	return n
}

// findSuppressionAudit returns the single concern_relitigation_suppressed entry
// appended to au, failing if there is not exactly one. Used to assert the
// entry's payload contents and actor attribution, not just its category count.
func findSuppressionAudit(t *testing.T, au *auditFake) audit.ChainAppendParams {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var found []audit.ChainAppendParams
	for _, ap := range au.appended {
		if ap.Category == concernRelitigationSuppressedCategory {
			found = append(found, ap)
		}
	}
	if len(found) != 1 {
		t.Fatalf("concern_relitigation_suppressed entries = %d, want 1", len(found))
	}
	return found[0]
}

// lookupErrConcernRepo wraps fakeConcernRepo to inject a GetByIDs store error —
// the only guard branch the base fake cannot express (a missing row surfaces as
// ErrNotFound; this simulates a genuine store outage).
type lookupErrConcernRepo struct {
	*fakeConcernRepo
	getErr error
}

func (r *lookupErrConcernRepo) GetByIDs(ctx context.Context, ids []uuid.UUID) ([]*concern.Concern, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return r.fakeConcernRepo.GetByIDs(ctx, ids)
}

// seedSettled seeds an implement-stage concern and drives it to the given
// terminal state, returning its id string. Waived/deferred set an operator
// reason.
func seedSettled(t *testing.T, cr *fakeConcernRepo, runID, stageID uuid.UUID, state concern.State) string {
	t.Helper()
	return seedSettledKind(t, cr, runID, stageID, concern.StageKindImplement, state)
}

// seedSettledKind is seedSettled with an explicit stage kind, for the guard's
// cross-stage-kind fail-open branch (a same-run/same-stage ref whose settled
// concern was raised under a different stage kind).
func seedSettledKind(t *testing.T, cr *fakeConcernRepo, runID, stageID uuid.UUID, stageKind string, state concern.State) string {
	t.Helper()
	ctx := context.Background()
	c := seedConcernRow(t, cr, runID, stageID, stageKind, 100, "settled finding")
	switch state {
	case concern.StateWaived, concern.StateDeferred:
		if _, err := cr.ApplyResolution(ctx, c.ID, state, "operator arbitration"); err != nil {
			t.Fatalf("seed %s: %v", state, err)
		}
	case concern.StateAddressed:
		if err := cr.MarkAddressedPending(ctx, []uuid.UUID{c.ID}, "routed"); err != nil {
			t.Fatalf("route: %v", err)
		}
		if _, err := cr.ApplyResolution(ctx, c.ID, concern.StateAddressed, "confirmed"); err != nil {
			t.Fatalf("seed addressed: %v", err)
		}
	}
	return c.ID.String()
}

// TestPersistReviewConcerns_RelitigationGuardMatrix drives every enumerated
// branch of the #1913 re-litigation guard through persistReviewConcerns, each
// asserting the observable outcome: a suppressed re-raise mints NO open row and
// appends exactly one concern_relitigation_suppressed entry; every fail-open
// branch mints the row and appends NO suppression entry.
// TestPersistReviewConcerns_CarriesEvidenceOntoMintedRow pins the persistence
// boundary #2353 was lost at: persistReviewConcerns decoded a verdict whose
// concern carried new_evidence and settled_ref, then built a RaisedConcern
// literal with neither — so the audit payload kept them while the durable row
// (which the gate view reads) did not. Asserting only that a row was MINTED,
// as the guard matrix below does, passes with both fields dropped.
func TestPersistReviewConcerns_CarriesEvidenceOntoMintedRow(t *testing.T) {
	// The real repository's round-trip is pinned against Postgres by
	// concern.TestPostgres_NewEvidenceAndSettledRef_RoundTripAllQueries.
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: newAuditFake(), ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()
	const evidence = "gofmt -l reports backend/internal/server/trace.go at HEAD; the fixup never ran it"
	// A settled_ref pointing at nothing resolvable: the relitigation guard
	// falls open (unknown ref → insert), so the row mints and both fields must
	// survive onto it.
	ref := uuid.New().String()

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement, "m", "", 300,
		[]planreview.Concern{
			{Severity: "high", Category: "correctness", Note: "evidenced", NewEvidence: evidence, SettledRef: ref},
			{Severity: "low", Category: "style", Note: "bare"},
		})
	if len(minted) != 2 {
		t.Fatalf("minted %d rows, want 2", len(minted))
	}
	if minted[0].NewEvidence != evidence {
		t.Errorf("minted[0].NewEvidence = %q, want %q — the reviewer's evidence was dropped at the persistence boundary",
			minted[0].NewEvidence, evidence)
	}
	if minted[0].SettledRef != ref {
		t.Errorf("minted[0].SettledRef = %q, want %q", minted[0].SettledRef, ref)
	}
	if minted[1].NewEvidence != "" || minted[1].SettledRef != "" {
		t.Errorf("minted[1] = (%q, %q), want both empty for a concern carrying neither",
			minted[1].NewEvidence, minted[1].SettledRef)
	}

	// Read back through the repository, not just the returned slice: the row the
	// gate view later reads is the STORED one.
	stored, err := cr.GetByIDs(context.Background(), []uuid.UUID{minted[0].ID})
	if err != nil {
		t.Fatalf("GetByIDs: %v", err)
	}
	if stored[0].NewEvidence != evidence || stored[0].SettledRef != ref {
		t.Errorf("stored row = (%q, %q), want (%q, %q)",
			stored[0].NewEvidence, stored[0].SettledRef, evidence, ref)
	}
}

func TestPersistReviewConcerns_RelitigationGuardMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("waived_ref_no_evidence_suppressed", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		ref := seedSettled(t, cr, runID, stageID, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 0 {
			t.Errorf("waived no-evidence re-raise minted %d rows, want 0 (suppressed)", got)
		}
		// The suppression is not merely counted: its audit entry carries the full
		// operator-visibility payload documented as the server/README.md
		// concern_relitigation_suppressed contract, attributed to the system actor.
		// A regression that emitted the right category with a wrong/empty payload
		// would pass a count-only assertion while breaking that contract.
		entry := findSuppressionAudit(t, au)
		if entry.ActorKind == nil || *entry.ActorKind != audit.ActorSystem {
			t.Errorf("suppression ActorKind = %v, want system", entry.ActorKind)
		}
		var p concernRelitigationSuppressedPayload
		if err := json.Unmarshal(entry.Payload, &p); err != nil {
			t.Fatalf("decode suppression payload: %v", err)
		}
		want := concernRelitigationSuppressedPayload{
			SettledRef:           ref,
			SettledState:         string(concern.StateWaived),
			Severity:             "high",
			Category:             "correctness",
			Note:                 "re-raise",
			ReviewerModel:        "m",
			OriginReviewSequence: 200,
		}
		if p != want {
			t.Errorf("suppression payload = %+v, want %+v", p, want)
		}
	})

	t.Run("deferred_ref_no_evidence_suppressed", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		ref := seedSettled(t, cr, runID, stageID, concern.StateDeferred)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "low", Category: "scope", Note: "re-raise", SettledRef: ref}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 0 {
			t.Errorf("deferred no-evidence re-raise minted %d rows, want 0 (suppressed)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 1 {
			t.Errorf("suppression audit entries = %d, want 1", got)
		}
	})

	t.Run("ref_with_new_evidence_inserted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		ref := seedSettled(t, cr, runID, stageID, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise",
				SettledRef: ref, NewEvidence: "genuinely regressed in the fixup"}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("re-raise WITH new_evidence minted %d rows, want 1 (fail-open)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0 (evidence-backed re-raise recorded)", got)
		}
	})

	t.Run("unparsable_ref_inserted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		seedSettled(t, cr, runID, stageID, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: "not-a-uuid"}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("unparsable settled_ref minted %d rows, want 1 (fail-open)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0", got)
		}
	})

	t.Run("unknown_uuid_ref_inserted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		seedSettled(t, cr, runID, stageID, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: uuid.New().String()}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("unknown-UUID settled_ref minted %d rows, want 1 (fail-open)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0", got)
		}
	})

	t.Run("other_stage_ref_inserted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		// Waived concern belongs to a DIFFERENT stage of the same run.
		otherStage := uuid.New()
		ref := seedSettled(t, cr, runID, otherStage, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("other-stage settled_ref minted %d rows, want 1 (fail-open)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0", got)
		}
	})

	t.Run("other_run_ref_inserted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		// The security-flavored case (row.RunID != runID): the waived concern
		// belongs to a DIFFERENT run entirely. A reviewer can never suppress via a
		// ref to another run's concern — it falls open to the normal insert.
		otherRun := uuid.New()
		ref := seedSettled(t, cr, otherRun, stageID, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("other-run settled_ref minted %d rows, want 1 (fail-open)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0", got)
		}
	})

	t.Run("other_stage_kind_ref_inserted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		// Same run AND same stage id, but the settled concern was raised under a
		// DIFFERENT stage kind (plan vs the implement re-raise) — the third
		// disjunct of the guard's cross-scope check (row.StageKind != stageKind).
		// It falls open to the normal insert.
		ref := seedSettledKind(t, cr, runID, stageID, concern.StageKindPlan, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("other-stage-kind settled_ref minted %d rows, want 1 (fail-open)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0", got)
		}
	})

	t.Run("addressed_ref_inserted_regression_path", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		// An ADDRESSED (resolved) concern is NOT guard-eligible: a genuine
		// regression must reach the operator, so a no-evidence re-raise still inserts.
		ref := seedSettled(t, cr, runID, stageID, concern.StateAddressed)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("addressed settled_ref minted %d rows, want 1 (insertable regression path)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0 (addressed is not guard-eligible)", got)
		}
	})

	t.Run("repo_lookup_error_inserted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		ref := seedSettled(t, cr, runID, stageID, concern.StateWaived)
		// Swap in a wrapper that fails GetByIDs AFTER seeding — a store outage.
		wrapper := &lookupErrConcernRepo{fakeConcernRepo: cr, getErr: errors.New("db down")}
		s.cfg.ConcernRepo = wrapper
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref}})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("lookup-error re-raise minted %d rows, want 1 (fail-open, loop never wedged)", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 0 {
			t.Errorf("suppression audit entries = %d, want 0 on a lookup error", got)
		}
	})

	t.Run("audit_append_failure_falls_open", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		ref := seedSettled(t, cr, runID, stageID, concern.StateWaived)
		// The suppression audit append fails: the guard must fall open (insert)
		// so the suppression is never SILENT, and sibling concerns still persist.
		au.appendErrCategory = concernRelitigationSuppressedCategory
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{
				{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref},
				{Severity: "low", Category: "scope", Note: "genuinely new"},
			})
		if got := countRaisedWithNote(cr, "re-raise"); got != 1 {
			t.Errorf("audit-append-failure re-raise minted %d rows, want 1 (fail-open)", got)
		}
		if got := countRaisedWithNote(cr, "genuinely new"); got != 1 {
			t.Errorf("sibling concern minted %d rows, want 1 (remaining concerns still persisted)", got)
		}
	})

	t.Run("suppressed_sibling_new_concern_still_persisted", func(t *testing.T) {
		s, cr, au := guardServer(t)
		runID, stageID := uuid.New(), uuid.New()
		ref := seedSettled(t, cr, runID, stageID, concern.StateWaived)
		s.persistReviewConcerns(ctx, runID, stageID, concern.StageKindImplement, "m", "", 200,
			[]planreview.Concern{
				{Severity: "high", Category: "correctness", Note: "re-raise", SettledRef: ref},
				{Severity: "low", Category: "scope", Note: "genuinely new"},
			})
		if got := countRaisedWithNote(cr, "re-raise"); got != 0 {
			t.Errorf("suppressed re-raise minted %d rows, want 0", got)
		}
		if got := countRaisedWithNote(cr, "genuinely new"); got != 1 {
			t.Errorf("genuinely-new sibling minted %d rows, want 1", got)
		}
		if got := countSuppressionAudits(au, concernRelitigationSuppressedCategory); got != 1 {
			t.Errorf("suppression audit entries = %d, want 1", got)
		}
	})
}

// --- #1932 fix-up re-review backstop ------------------------------------------

// newFixupReReviewBackstopServer wires an orchestratorRepo run with a succeeded
// plan stage (+ plan artifact), a RUNNING implement stage requiring approval,
// the advisory-reviewer feature_change spec, and an installation — the fixture
// the #1932 fix-up re-review backstop dispatches against. ghBody wires a canned
// ComparePatch GitHub client (the backstop's diff source); ghErr wires a compare
// client that 500s instead; both empty leaves GitHub unwired. Returns the
// server, signing fake, audit fake, run repo, run row, and implement stage.
func newFixupReReviewBackstopServer(t *testing.T, reviewer PlanReviewer, ghBody string, ghErr bool) (
	*Server, *signingFake, *auditFake, *orchestratorRepo, *run.Run, *run.Stage,
) {
	t.Helper()
	sf := newSigningFake()
	art := newFakeArtifactRepo()
	au := newAuditFake()
	rr := newOrchestratorRepo()

	runRow := rr.seedRun()
	runRow.WorkflowID = "feature_change"
	runRow.WorkflowSpec = specImplementAdvisoryReviewers
	runRow.Repo = "kuhlman-labs/example"
	instID := int64(55)
	runRow.InstallationID = &instID

	planStage := rr.seedStage(runRow.ID, 0, run.StageStateSucceeded)
	seedBudgetPlanArtifact(t, art, planStage.ID, &plan.Plan{
		PlanVersion:                "standard_v1",
		Summary:                    "Add foo helper",
		PredictedRuntimeMinutes:    10,
		PredictedRuntimeConfidence: plan.RuntimeConfidenceMedium,
		Scope:                      plan.Scope{Files: []plan.ScopeFile{{Path: "x.go", Operation: plan.FileOpModify}}},
	})

	implStage := rr.seedStage(runRow.ID, 1, run.StageStateRunning)
	implStage.Type = run.StageTypeImplement
	implStage.RequiresApproval = true

	cfg := Config{
		Addr:          "127.0.0.1:0",
		SigningRepo:   sf,
		ArtifactRepo:  art,
		AuditRepo:     au,
		RunRepo:       rr,
		PlanReviewers: singleReviewerSet{reviewer},
	}
	switch {
	case ghErr:
		cfg.GitHub = erroringComparePatchClient(t)
	case ghBody != "":
		cfg.GitHub = cannedComparePatchClient(t, ghBody)
	}
	s := New(cfg)
	return s, sf, au, rr, runRow, implStage
}

// erroringComparePatchClient builds a githubclient.Client whose compare endpoint
// always 500s, so ComparePatch returns an error — the #1932 backstop's
// compare-error skip path.
func erroringComparePatchClient(t *testing.T) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL,
		Tokens: &fakeTokenProvider{tok: "ghs_t"},
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		AppJWT: func() (string, error) { return "ghs_jwt", nil },
	}
}

// seedImplementReviewStarted appends an implement_review_started audit entry
// keyed to (stageID, headSHA) with the given timestamp, standing in for a prior
// review round's pending-signal so a #1932 backstop test can seed the
// pre-existing ledger state (a prior-head round, the same-head round, or an
// unkeyed round) before driving the backstop.
func seedImplementReviewStarted(t *testing.T, au *auditFake, runID, stageID uuid.UUID, headSHA string, ts time.Time) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"head_sha": headSHA, "configured_agents": 1, "authority": "advisory",
	})
	if _, err := au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: ts,
		Category:  "implement_review_started",
		Payload:   payload,
	}); err != nil {
		t.Fatalf("seed implement_review_started: %v", err)
	}
}

// seedImplementReviewStartedSeq seeds an implement_review_started audit entry
// keyed to (stageID, headSHA) directly into the fake's history with an explicit
// Sequence, so the #1957 same-pass guard (which compares started sequences
// against the pass's newest stage_fixup_triggered sequence) has real, ordered
// sequences to reason over — AppendChained does not assign one.
func seedImplementReviewStartedSeq(au *auditFake, runID, stageID uuid.UUID, headSHA string, seq int64) {
	payload, _ := json.Marshal(map[string]any{
		"head_sha": headSHA, "configured_agents": 1, "authority": "advisory",
	})
	rid := runID
	sid := stageID
	au.mu.Lock()
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, StageID: &sid, Category: "implement_review_started", Sequence: seq, Payload: payload,
	})
	au.mu.Unlock()
}

// startedHeadSHAs returns the head_sha of every implement_review_started audit
// entry recorded for the run, in append order.
func startedHeadSHAs(t *testing.T, au *auditFake, runID uuid.UUID) []string {
	t.Helper()
	entries, err := au.ListForRunByCategory(context.Background(), runID, "implement_review_started")
	if err != nil {
		t.Fatalf("list implement_review_started: %v", err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		var p struct {
			HeadSHA string `json:"head_sha"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("unmarshal started payload: %v", err)
		}
		out = append(out, p.HeadSHA)
	}
	return out
}

// TestBackstopFixupReReview_AlreadyStarted_NoOp pins guard (b): when an
// implement_review_started entry already exists for (stage, NEW head) — the
// normal path where the trace-time hook (#793) already dispatched for this head
// — the backstop detects it and is a no-op: exactly one started entry, and the
// reviewer is never invoked. Review cost is unchanged on the happy path.
func TestBackstopFixupReReview_AlreadyStarted_NoOp(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newFixupReReviewBackstopServer(t, reviewer, cannedCompareOneFile, false)

	const newHead = "head-new"
	seedImplementReviewStarted(t, au, runRow.ID, implStage.ID, newHead, time.Now().UTC())

	s.maybeBackstopFixupReReview(context.Background(), runRow.ID, implStage, newHead, "base-old")
	s.waitBackgroundReviews()

	if got := startedHeadSHAs(t, au, runRow.ID); len(got) != 1 {
		t.Errorf("implement_review_started entries = %v, want exactly the seeded one (backstop must no-op when the head already started)", got)
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 0 {
		t.Errorf("reviewer invocations = %d, want 0 (already-started head must not re-review)", len(reviewer.calls))
	}
}

// TestBackstopFixupReReview_ComparePatchError_NoDispatch pins the goroutine's
// compare-error skip: a wired GitHub client whose ComparePatch 500s means the
// delta cannot be resolved, so runImplementReviews is never called — no
// implement_review_started for the new head and the reviewer is never invoked.
// The miss stays diagnosable in the WARN log.
func TestBackstopFixupReReview_ComparePatchError_NoDispatch(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newFixupReReviewBackstopServer(t, reviewer, "", true)

	seedImplementReviewStarted(t, au, runRow.ID, implStage.ID, "head-old", time.Now().UTC())

	s.maybeBackstopFixupReReview(context.Background(), runRow.ID, implStage, "head-new", "base-old")
	s.waitBackgroundReviews()

	// Only the seeded prior-head started survives; the compare error aborts the
	// goroutine before runImplementReviews emits a new started for the new head.
	if got := startedHeadSHAs(t, au, runRow.ID); len(got) != 1 || got[0] != "head-old" {
		t.Errorf("implement_review_started entries = %v, want only the seeded [head-old] (compare error must not dispatch)", got)
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 0 {
		t.Errorf("reviewer invocations = %d, want 0 (compare error must not reach the reviewer)", len(reviewer.calls))
	}
}

// TestShipPullRequest_FixupPush_BackstopReReview_GitHubNotWired pins guard (d)
// at the handler level: with GitHub unwired (CLI/dev posture) a fixup_pushed
// report still drives the terminal transition and records the fixup_pushed audit
// entry (200 OK), but the backstop dispatches no re-review — no
// implement_review_started lands and the reviewer is never invoked.
func TestShipPullRequest_FixupPush_BackstopReReview_GitHubNotWired(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, sf, au, _, runRow, implStage := newFixupReReviewBackstopServer(t, reviewer, "", false)

	seedImplementReviewStarted(t, au, runRow.ID, implStage.ID, "head-old", time.Now().UTC())

	priv, _ := sf.issue(t, runRow.ID)
	body, err := json.Marshal(map[string]any{
		"outcome":             "fixup_pushed",
		"branch":              "fishhawk/run-aaaaaaaa/stage-bbbbbbbb",
		"head_sha":            "head-new",
		"base_sha":            "base-old",
		"files_changed_count": 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	w := shipPRRequest(t, s, runRow.ID, implStage.ID, priv, body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	s.waitBackgroundReviews()

	if n := countAuditCategory(au, "fixup_pushed"); n != 1 {
		t.Errorf("fixup_pushed audit entries = %d, want 1 (handler must still record the push)", n)
	}
	if got := startedHeadSHAs(t, au, runRow.ID); len(got) != 1 || got[0] != "head-old" {
		t.Errorf("implement_review_started entries = %v, want only the seeded [head-old] (GitHub-not-wired must not dispatch)", got)
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 0 {
		t.Errorf("reviewer invocations = %d, want 0 (GitHub-not-wired backstop must not review)", len(reviewer.calls))
	}
}

// TestBackstopFixupReReview_TraceHookAlreadyRanForPass_NoOp pins the #1957
// same-pass guard: when the fix-up's trace-time review hook (#793) already
// dispatched THIS pass's round — keyed on the throwaway WIP-commit verify SHA,
// a DIFFERENT string than the pushed PR head — an implement_review_started
// entry exists AFTER the pass's stage_fixup_triggered entry, so the backstop
// must NOT double-dispatch against the pushed head. This is the ff203d6e
// double-dispatch; it fails on pre-#1957 code (guard (b) never matches the WIP
// SHA, so the backstop fires a second round).
func TestBackstopFixupReReview_TraceHookAlreadyRanForPass_NoOp(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newFixupReReviewBackstopServer(t, reviewer, cannedCompareOneFile, false)

	const (
		wipSHA    = "wip-verify-e0e052d1" // trace-time hook keyed on the throwaway WIP verify SHA
		pushedSHA = "pushed-813616d6"     // the backstop keys on the pushed PR head
	)
	// The pass's trigger (seq 10) then the trace-time hook's started round keyed
	// on the WIP SHA (seq 20, AFTER the trigger) — the ff203d6e normal-path shape.
	seedFixupTriggeredSeq(au, runRow.ID, implStage.ID, 10)
	seedImplementReviewStartedSeq(au, runRow.ID, implStage.ID, wipSHA, 20)

	s.maybeBackstopFixupReReview(context.Background(), runRow.ID, implStage, pushedSHA, "base-old")
	s.waitBackgroundReviews()

	if got := startedHeadSHAs(t, au, runRow.ID); len(got) != 1 || got[0] != wipSHA {
		t.Errorf("implement_review_started entries = %v, want only the seeded WIP-SHA round (same-pass guard must suppress the pushed-head re-dispatch)", got)
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 0 {
		t.Errorf("reviewer invocations = %d, want 0 (trace-time hook already ran this pass's round)", len(reviewer.calls))
	}
}

// TestBackstopFixupReReview_NoStartedAfterTrigger_StillDispatches pins the
// genuine #1932 miss survives the #1957 guard: a prior pass's started round
// exists, then THIS pass's trigger, but the raw trace was routed to
// failStageCategoryB before the review hook, so NO started entry landed after
// the trigger. The same-pass guard passes through and the backstop still
// dispatches — the regression guard for the original #1932 wedge fix.
func TestBackstopFixupReReview_NoStartedAfterTrigger_StillDispatches(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newFixupReReviewBackstopServer(t, reviewer, cannedCompareOneFile, false)

	const (
		oldHead = "head-old-prior"
		newHead = "head-new-pushed"
	)
	// Prior pass's started round (seq 10) BEFORE this pass's trigger (seq 20); no
	// started entry after the trigger (the failStageCategoryB miss).
	seedImplementReviewStartedSeq(au, runRow.ID, implStage.ID, oldHead, 10)
	seedFixupTriggeredSeq(au, runRow.ID, implStage.ID, 20)

	s.maybeBackstopFixupReReview(context.Background(), runRow.ID, implStage, newHead, "base-old")
	s.waitBackgroundReviews()

	started := startedHeadSHAs(t, au, runRow.ID)
	if len(started) != 2 {
		t.Fatalf("implement_review_started heads = %v, want 2 (seeded prior + backstop's new-head round)", started)
	}
	var sawNew bool
	for _, h := range started {
		if h == newHead {
			sawNew = true
		}
	}
	if !sawNew {
		t.Errorf("no implement_review_started keyed to the new head %q: got %v (genuine #1932 miss must still dispatch)", newHead, started)
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Errorf("reviewer invocations = %d, want 1 (genuine miss dispatches)", len(reviewer.calls))
	}
}

// TestBackstopFixupReReview_TriggeredListError_FailsClosed pins the #1957
// same-pass guard's fail-closed branch (guard (a2)): when the
// stage_fixup_triggered ListForRunByCategory read errors, the backstop WARN-logs
// and skips entirely rather than risk a double-dispatch under an unknown trigger
// state. No implement_review_started for the new head lands and the reviewer is
// never invoked — the load-bearing fail-closed posture the merge gate relies on
// (an erroring audit store must not silently suppress OR double-fire the #1932
// backstop).
func TestBackstopFixupReReview_TriggeredListError_FailsClosed(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, au, _, runRow, implStage := newFixupReReviewBackstopServer(t, reviewer, cannedCompareOneFile, false)

	// A prior-head started round exists so guard (a)'s implement_review_started
	// read succeeds and returns a non-empty ledger; the stage_fixup_triggered read
	// then errors, tripping the (a2) fail-closed skip BEFORE any dispatch.
	seedImplementReviewStarted(t, au, runRow.ID, implStage.ID, "head-old", time.Now().UTC())
	s.cfg.AuditRepo = &categoryErrAuditRepo{
		auditFake:   au,
		errCategory: CategoryStageFixupTriggered,
		err:         errors.New("audit store unavailable"),
	}

	s.maybeBackstopFixupReReview(context.Background(), runRow.ID, implStage, "head-new", "base-old")
	s.waitBackgroundReviews()

	if got := startedHeadSHAs(t, au, runRow.ID); len(got) != 1 || got[0] != "head-old" {
		t.Errorf("implement_review_started entries = %v, want only the seeded [head-old] (triggered-list error must fail closed to no dispatch)", got)
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 0 {
		t.Errorf("reviewer invocations = %d, want 0 (triggered-list error must fail closed, not dispatch)", len(reviewer.calls))
	}
}

// --- Operator concern in the re-review leg (#2623) ---------------------------
//
// These pin the behaviour the minted operator concern INHERITS from the durable
// store: it is threaded into the delta-verification prompt on the same footing
// as an id-routed concern, a re-review that ignores it leaves it OPEN (the
// done-means), and confirmed/reopened resolutions drive it to its terminal
// states through applyConcernResolutions.

// fixupReviewServer wires fixupServerWithConcerns's fix-up-capable run repo
// (approvalRunRepo — the one whose TransitionStage admits the fix-up re-park
// edge, #762) PLUS the reviewer, workflow spec, and approved-plan artifact that
// runImplementReviews reads. This lets a done-means test mint an operator
// concern through the REAL fix-up handler AND then drive the REAL implement
// re-review loop against the same run (#2623) — orchestratorRepo (the
// newImplementReviewServer harness) cannot, as its TransitionStage rejects the
// awaiting_approval → pending fix-up edge. Returns the server, the concern
// store, the run row, and the implement gate stage.
func fixupReviewServer(t *testing.T, reviewer PlanReviewer) (*Server, *fakeConcernRepo, *run.Run, *run.Stage) {
	t.Helper()
	repo := newApprovalRunRepo()
	au := newAuditFake()
	cr := newFakeConcernRepo()
	art := newFakeArtifactRepo()

	// Implement stage parked at its review gate (the fix-up precondition), plus a
	// succeeded plan stage on the SAME run carrying an approved standard_v1 plan
	// artifact so loadApprovedPlanForRun resolves and the review dispatches.
	implStage := repo.seedGatelessStage(run.StageStateAwaitingApproval)
	runRow := &run.Run{
		ID:           implStage.RunID,
		State:        run.StateRunning,
		WorkflowID:   "feature_change",
		Repo:         "kuhlman-labs/example",
		WorkflowSpec: specImplementGatingReviewers,
	}
	repo.seedRun(runRow)

	planStage := repo.seedStageOnRun(implStage.RunID, run.StageTypePlan, run.StageStateSucceeded)
	seedBudgetPlanArtifact(t, art, planStage.ID, &plan.Plan{
		PlanVersion:                "standard_v1",
		Summary:                    "Add foo helper",
		PredictedRuntimeMinutes:    10,
		PredictedRuntimeConfidence: plan.RuntimeConfidenceMedium,
		Scope: plan.Scope{
			Files: []plan.ScopeFile{
				{Path: "backend/internal/foo/foo.go", Operation: plan.FileOpModify},
			},
		},
	})

	s := New(Config{
		Addr:          "127.0.0.1:0",
		RunRepo:       repo,
		AuditRepo:     au,
		ConcernRepo:   cr,
		ArtifactRepo:  art,
		PlanReviewers: singleReviewerSet{reviewer},
	})
	return s, cr, runRow, implStage
}

// TestImplementReview_OperatorConcern_ThreadedIntoPriorConcerns renders the
// implement-review prompt with a minted operator concern in addressed_pending and
// asserts it appears in the "### Prior concerns (delta verification)" section with
// its stable id — so the binding "you MUST emit exactly one entry in
// concern_resolutions" rule covers it.
func TestImplementReview_OperatorConcern_ThreadedIntoPriorConcerns(t *testing.T) {
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, _, _, _, runRow, implStage := newImplementReviewServer(t, reviewer, specImplementGatingReviewers)
	cr := newFakeConcernRepo()
	s.cfg.ConcernRepo = cr
	ctx := context.Background()

	// A minted operator concern in addressed_pending (the mintOperatorConcern
	// output shape: category operator, severity high, routed back).
	opConcern := seedConcernRow(t, cr, runRow.ID, implStage.ID, concern.StageKindImplement, 100, "operator: sanitize the path before os.Open")
	opConcern.Category = operatorConcernCategory
	opConcern.Severity = string(operatorConcernSeverity)
	if err := cr.MarkAddressedPending(ctx, []uuid.UUID{opConcern.ID}, "required CodeQL gate"); err != nil {
		t.Fatalf("route: %v", err)
	}

	if s.runImplementReviews(ctx, runRow.ID, implStage.ID,
		policy.Diff{ChangedFiles: []policy.ChangedFile{{Path: "backend/internal/foo/foo.go", Status: policy.StatusModified}}}, nil, "", nil) {
		t.Fatal("gating approve must not gate")
	}
	reviewer.mu.Lock()
	defer reviewer.mu.Unlock()
	if len(reviewer.calls) != 1 {
		t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
	}
	got := reviewer.calls[0]
	for _, want := range []string{
		"### Prior concerns (delta verification)",
		opConcern.ID.String(),
		"state: addressed_pending",
		"operator: sanitize the path before os.Open",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("delta-verification section missing %q:\n%s", want, got)
		}
	}
}

// TestImplementReview_OperatorConcern_NoResolution_StaysOpen is THE DONE-MEANS
// test (#2623): a fix-up carrying an operator_concern the agent does not address
// leaves an OPEN concern after re-review. It mints the concern through the REAL
// fix-up handler (postFixup), then DRIVES THE REAL RE-REVIEW LOOP
// (runImplementReviews) with a gating approve verdict that carries NO
// concern_resolutions — the agent stayed silent. Routing through the loop rather
// than calling applyConcernResolutions directly (its no-op-on-empty resolution
// step) exercises EVERY post-verdict close channel the loop runs — the resolution
// step AND resolveConditionClaimedPlanConcerns AND any future auto-close-on-
// approve behaviour — so the silent-drop contract is verified where it actually
// lives, not narrowed to one seam. Asserts ListOpenByRun STILL reports the
// operator concern OPEN: silence does not close it. Reddens iff the mint call
// site is deleted (an empty store has no open concern after re-review); a
// regression that closed the concern through the loop would also flip it.
func TestImplementReview_OperatorConcern_NoResolution_StaysOpen(t *testing.T) {
	// A gating approve verdict with NO ConcernResolutions is the silent-skip
	// case: the re-review approved without resolving the routed operator concern.
	reviewer := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, model: "claude-opus-4-8"}
	s, cr, runRow, implStage := fixupReviewServer(t, reviewer)
	ctx := context.Background()

	// Mint the operator concern through the REAL fix-up handler — the production
	// path, not a direct store seed. The implement stage is parked at its review
	// gate (fixupReviewServer), so the commit-yourself flow admits it.
	const text = "the agent will silently skip this operator instruction"
	if w := postFixup(t, s, implStage.ID, fixupRequest{OperatorConcern: text, Reason: "required gate"}); w.Code != http.StatusOK {
		t.Fatalf("fix-up status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// Drive the REAL re-review loop with the resolution-less approve verdict.
	if s.runImplementReviews(ctx, runRow.ID, implStage.ID,
		policy.Diff{ChangedFiles: []policy.ChangedFile{{Path: "backend/internal/foo/foo.go", Status: policy.StatusModified}}}, nil, "", nil) {
		t.Fatal("gating approve must not gate")
	}
	// Guard against a vacuous pass: the loop must have GENUINELY dispatched the
	// reviewer (not early-returned at a nil plan / nil reviewer / no-reviewers
	// spec), or "the concern stayed open" would prove nothing.
	reviewer.mu.Lock()
	calls := len(reviewer.calls)
	reviewer.mu.Unlock()
	if calls != 1 {
		t.Fatalf("reviewer invoked %d times, want 1 (the re-review loop must actually run)", calls)
	}

	open, err := cr.ListOpenByRun(ctx, runRow.ID)
	if err != nil {
		t.Fatalf("ListOpenByRun: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("ListOpenByRun = %d, want 1 (an unaddressed operator concern stays OPEN after the real re-review loop)", len(open))
	}
	if open[0].Category != operatorConcernCategory || open[0].State != concern.StateAddressedPending {
		t.Errorf("open concern = {%s, %s}, want {operator, addressed_pending} (silence did not close it)", open[0].Category, open[0].State)
	}
}

// TestImplementReview_OperatorConcern_ReopenedAndConfirmedResolutions proves the
// operator concern participates in the resolution payload on the same footing as
// an id-routed one: a `reopened` verdict drives it to StateReopened, a `confirmed`
// verdict to StateAddressed, through the round-level resolution pass.
func TestImplementReview_OperatorConcern_ReopenedAndConfirmedResolutions(t *testing.T) {
	ctx := context.Background()

	t.Run("reopened", func(t *testing.T) {
		s, repo, _, cr := fixupServerWithConcerns(t)
		stage := seedImplementGateStage(repo)
		if w := postFixup(t, s, stage.ID, fixupRequest{OperatorConcern: "steer to reopen", Reason: "r"}); w.Code != http.StatusOK {
			t.Fatalf("fix-up status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		id := operatorConcernRows(cr)[0].ID
		s.applyRoundConcernResolutions(ctx, stage.RunID, stage.ID, []roundReviewVerdict{{
			model:   "claude-opus-4-8",
			verdict: planreview.VerdictReject,
			resolutions: []planreview.ConcernResolution{
				{ID: id.String(), Resolution: "reopened", Note: "still not fixed"},
			},
			reviewSequence: 7,
		}}, "")
		if got := operatorConcernRows(cr)[0].State; got != concern.StateReopened {
			t.Errorf("state = %q, want reopened", got)
		}
	})

	t.Run("confirmed", func(t *testing.T) {
		s, repo, _, cr := fixupServerWithConcerns(t)
		stage := seedImplementGateStage(repo)
		if w := postFixup(t, s, stage.ID, fixupRequest{OperatorConcern: "steer to confirm", Reason: "r"}); w.Code != http.StatusOK {
			t.Fatalf("fix-up status = %d, want 200:\n%s", w.Code, w.Body.String())
		}
		id := operatorConcernRows(cr)[0].ID
		s.applyRoundConcernResolutions(ctx, stage.RunID, stage.ID, []roundReviewVerdict{{
			model:   "claude-opus-4-8",
			verdict: planreview.VerdictApprove,
			resolutions: []planreview.ConcernResolution{
				{ID: id.String(), Resolution: "confirmed", Note: "diff resolves it"},
			},
			reviewSequence: 7,
		}}, "")
		if got := operatorConcernRows(cr)[0].State; got != concern.StateAddressed {
			t.Errorf("state = %q, want addressed", got)
		}
	})
}

// TestImplementReview_OperatorConcernOnlyFixup_CountsAsRoutedRound pins the
// changed classification (#2623): after an operator-concern-only fix-up,
// hasFixupRoutedConcern(priorConcernsForReview(...)) is TRUE, so the re-review
// takes the delta-diff / fixupPass path it previously missed. Reddens iff the
// mint is deleted (no addressed_pending prior concern → false).
func TestImplementReview_OperatorConcernOnlyFixup_CountsAsRoutedRound(t *testing.T) {
	s, repo, _, _ := fixupServerWithConcerns(t)
	stage := seedImplementGateStage(repo)
	ctx := context.Background()

	if w := postFixup(t, s, stage.ID, fixupRequest{OperatorConcern: "operator-only steer", Reason: "r"}); w.Code != http.StatusOK {
		t.Fatalf("fix-up status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	prior := s.priorConcernsForReview(ctx, stage.RunID, stage.ID)
	if !hasFixupRoutedConcern(prior) {
		t.Errorf("hasFixupRoutedConcern = false, want true (an operator-concern-only fix-up is a routed round)")
	}
}

// --- Round-level resolution veto (E48.103 / #2551) ---------------------------
//
// These pin the four deterministic veto arms that stop a routed concern from
// auto-resolving on ONE reviewer's `confirmed` while the round's evidence
// contradicts it, plus the two non-veto CONTROLS that prove the ordinary
// resolve path is untouched. Every veto case READS THE CONCERN ROW BACK from
// the store after the round returns — the veto's effect is COMMITTED STATE, so
// asserting on a log line or an error would not discriminate.

// vetoRoundServer wires the audit + concern stores the veto pass reads, with
// no RunRepo (runImplementReviewInvocations needs none).
func vetoRoundServer() (*Server, *auditFake, *fakeConcernRepo, uuid.UUID, uuid.UUID) {
	au := newAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	return s, au, cr, uuid.New(), uuid.New()
}

// seedRoutedConcern mints one implement concern raised by `model` and routes it
// back (addressed_pending) with `reason` as its state_reason — the state a
// `confirmed` resolution transitions from, seeded BY CONSTRUCTION so a veto
// deletion reddens on the behavioural assertion rather than on setup.
func seedRoutedConcern(t *testing.T, cr *fakeConcernRepo, runID, stageID uuid.UUID, model, note, reason string) *concern.Concern {
	t.Helper()
	rows, err := cr.InsertRaised(context.Background(), concern.InsertRaisedParams{
		RunID:                runID,
		StageID:              stageID,
		StageKind:            concern.StageKindImplement,
		ReviewerModel:        model,
		OriginReviewSequence: 100,
		Concerns:             []concern.RaisedConcern{{Severity: "high", Category: "authz", Note: note}},
	})
	if err != nil {
		t.Fatalf("seed concern: %v", err)
	}
	if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{rows[0].ID}, reason); err != nil {
		t.Fatalf("route concern: %v", err)
	}
	return rows[0]
}

// seedAuditEntry appends a pre-existing audit entry with an explicit sequence
// (auditFake stamps appended entries with sequence 0, which the no-change
// ordering derivation needs to distinguish).
func seedStageAuditEntry(t *testing.T, au *auditFake, runID, stageID uuid.UUID, seq int64, category string, fields map[string]any) {
	t.Helper()
	payload, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal %s payload: %v", category, err)
	}
	rid, sid := runID, stageID
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &rid,
		StageID:  &sid,
		Sequence: seq,
		Category: category,
		Payload:  payload,
	})
}

// vetoEntries decodes every concern_resolution_vetoed entry appended in a test.
func vetoEntries(t *testing.T, au *auditFake) []concernResolutionVetoedPayload {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []concernResolutionVetoedPayload
	for _, ap := range au.appended {
		if ap.Category != concernResolutionVetoedCategory {
			continue
		}
		var p concernResolutionVetoedPayload
		if err := json.Unmarshal(ap.Payload, &p); err != nil {
			t.Fatalf("decode %s payload: %v", concernResolutionVetoedCategory, err)
		}
		out = append(out, p)
	}
	return out
}

// concernRowAfterRound re-reads one concern row from the store.
func concernRowAfterRound(t *testing.T, cr *fakeConcernRepo, id uuid.UUID) *concern.Concern {
	t.Helper()
	rows, err := cr.GetByIDs(context.Background(), []uuid.UUID{id})
	if err != nil {
		t.Fatalf("GetByIDs: %v", err)
	}
	return rows[0]
}

// confirmingReviewer is a reviewer whose verdict resolves `id` as confirmed.
func confirmingReviewer(model, id, note string, verdict planreview.Verdict) *fakePlanReviewer {
	return &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict:            verdict,
			ConcernResolutions: []planreview.ConcernResolution{{ID: id, Resolution: "confirmed", Note: note}},
		},
		model: model,
	}
}

// TestImplementReviewRound_V1_PeerConfirmVetoedWhileRaiserRejects is the
// observed run (9bba554d / concern 3b012c1f): the reviewer that RAISED the high
// authz concern rejects the pass, and a DIFFERENT reviewer confirms it in the
// same round. The confirm must be refused and the concern left open.
func TestImplementReviewRound_V1_PeerConfirmVetoedWhileRaiserRejects(t *testing.T) {
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "the handler still trusts the caller-supplied subject", "routing reason: fix the authz check")

	raiser := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject},
		model:   "gpt-5.6-sol",
	}
	peer := confirmingReviewer("fable-5", row.ID.String(), "diff looks right to me", planreview.VerdictApprove)

	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: raiser}, {reviewer: peer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	got := concernRowAfterRound(t, cr, row.ID)
	if got.State != concern.StateAddressedPending {
		t.Errorf("state = %q, want addressed_pending (a peer confirm cannot retire a concern its raiser is still rejecting)", got.State)
	}
	if got.StateReason != "routing reason: fix the authz check" {
		t.Errorf("state_reason = %q, want the routing reason intact", got.StateReason)
	}
	vetoes := vetoEntries(t, au)
	if len(vetoes) != 1 {
		t.Fatalf("%s entries = %d, want 1", concernResolutionVetoedCategory, len(vetoes))
	}
	v := vetoes[0]
	if v.VetoReason != vetoRaiserRejectedSameRound {
		t.Errorf("veto_reason = %q, want %q", v.VetoReason, vetoRaiserRejectedSameRound)
	}
	if v.ConfirmingReviewerModel != "fable-5" || v.RaisingReviewerModel != "gpt-5.6-sol" {
		t.Errorf("models = {confirming %q, raising %q}, want {fable-5, gpt-5.6-sol}", v.ConfirmingReviewerModel, v.RaisingReviewerModel)
	}
	if v.ConcernID != row.ID.String() || v.Resolution != "confirmed" || v.ConcernSeverity != "high" {
		t.Errorf("payload = %+v, want the concern's id/resolution/severity", v)
	}
}

// TestImplementReviewRound_V2_ConfirmVetoedOnOperatorEvidence: a pass routed
// with operator_evidence makes the operator — who executed a reproduction —
// the authority a reviewer confirmation alone cannot override. No reviewer
// rejects here, so V1 provably cannot be what fires.
func TestImplementReviewRound_V2_ConfirmVetoedOnOperatorEvidence(t *testing.T) {
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "path traversal reproduces", "routed with a repro")
	seedStageAuditEntry(t, au, runID, stageID, 10, CategoryStageFixupTriggered, map[string]any{
		"concern_ids":       []string{row.ID.String()},
		"operator_evidence": "curl -X GET '/v0/files?p=../../etc/passwd' returns 200 on the fix-up head",
	})

	peer := confirmingReviewer("fable-5", row.ID.String(), "the guard reads correct", planreview.VerdictApprove)
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: peer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateAddressedPending {
		t.Errorf("state = %q, want addressed_pending (operator-executed evidence outranks a reviewer confirmation)", got.State)
	}
	vetoes := vetoEntries(t, au)
	if len(vetoes) != 1 || vetoes[0].VetoReason != vetoOperatorEvidenceRouted {
		t.Fatalf("vetoes = %+v, want exactly one %s", vetoes, vetoOperatorEvidenceRouted)
	}
}

// TestImplementReviewRound_V3_ConfirmVetoedOnNoChangePass: the fix-up pass that
// routed the concern landed NOTHING, so nothing can have been fixed.
func TestImplementReviewRound_V3_ConfirmVetoedOnNoChangePass(t *testing.T) {
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "unbounded read", "routed")
	seedStageAuditEntry(t, au, runID, stageID, 10, CategoryStageFixupTriggered, map[string]any{
		"concern_ids": []string{row.ID.String()},
	})
	seedStageAuditEntry(t, au, runID, stageID, 11, "fixup_no_changes", map[string]any{})

	peer := confirmingReviewer("fable-5", row.ID.String(), "resolved", planreview.VerdictApprove)
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: peer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateAddressedPending {
		t.Errorf("state = %q, want addressed_pending (a no-change pass cannot have fixed anything)", got.State)
	}
	vetoes := vetoEntries(t, au)
	if len(vetoes) != 1 || vetoes[0].VetoReason != vetoFixupPassNoChanges {
		t.Fatalf("vetoes = %+v, want exactly one %s", vetoes, vetoFixupPassNoChanges)
	}
}

// TestImplementReviewRound_V3_NoOutcomeYet_ConfirmApplies pins the boundary of
// the no-change arm: the concern's newest routing trigger has NO following
// fixup_pushed/fixup_no_changes entry at all. The arm fires on positive
// evidence of a no-change pass, so an ABSENT outcome does not veto — a
// deliberate reading, since the only way to reach it in a real round is a
// best-effort outcome append that failed (a re-review runs after the pass
// terminalizes), and vetoing there would refuse confirms for a pass that DID
// push with no later entry to clear the veto. Deleting the `found &&` guard in
// buildResolutionVetoContext reddens this on the state assertion.
func TestImplementReviewRound_V3_NoOutcomeYet_ConfirmApplies(t *testing.T) {
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "unbounded read", "routed")
	seedStageAuditEntry(t, au, runID, stageID, 10, CategoryStageFixupTriggered, map[string]any{
		"concern_ids": []string{row.ID.String()},
	})
	// No fixup_pushed / fixup_no_changes entry follows sequence 10.

	peer := confirmingReviewer("fable-5", row.ID.String(), "the bound landed", planreview.VerdictApprove)
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: peer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateAddressed {
		t.Errorf("state = %q, want addressed (an absent outcome entry is not evidence of a no-change pass)", got.State)
	}
	if v := vetoEntries(t, au); len(v) != 0 {
		t.Errorf("%s entries = %+v, want none", concernResolutionVetoedCategory, v)
	}
}

// TestImplementReviewRound_V4_ConfirmVetoedWhenEvidenceLookupFails is the
// FAIL-CLOSED arm: with the trigger read erroring, the veto pass cannot know
// whether the concern carried operator evidence or rode a no-change pass, so
// the confirm is refused rather than applied on unknown evidence.
func TestImplementReviewRound_V4_ConfirmVetoedWhenEvidenceLookupFails(t *testing.T) {
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "unbounded read", "routed")
	s.cfg.AuditRepo = &categoryErrAuditRepo{
		auditFake:   au,
		errCategory: CategoryStageFixupTriggered,
		err:         errors.New("audit store unavailable"),
	}

	peer := confirmingReviewer("fable-5", row.ID.String(), "resolved", planreview.VerdictApprove)
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: peer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateAddressedPending {
		t.Errorf("state = %q, want addressed_pending (an unreadable evidence lookup must fail closed)", got.State)
	}
	vetoes := vetoEntries(t, au)
	if len(vetoes) != 1 || vetoes[0].VetoReason != vetoEvidenceLookupFailed {
		t.Fatalf("vetoes = %+v, want exactly one %s", vetoes, vetoEvidenceLookupFailed)
	}
}

// TestImplementReviewRound_Control_LoneConfirmResolves is the criterion-4
// regression guard: ONE reviewer confirming with no dissent, after a pass that
// PUSHED, resolves exactly as before this change.
func TestImplementReviewRound_Control_LoneConfirmResolves(t *testing.T) {
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "missing nil check", "routed")
	seedStageAuditEntry(t, au, runID, stageID, 10, CategoryStageFixupTriggered, map[string]any{
		"concern_ids": []string{row.ID.String()},
	})
	seedStageAuditEntry(t, au, runID, stageID, 11, "fixup_pushed", map[string]any{"head_sha": "abc123"})

	peer := confirmingReviewer("fable-5", row.ID.String(), "the nil check landed", planreview.VerdictApprove)
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: peer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateAddressed {
		t.Errorf("state = %q, want addressed (an undisputed confirm must still resolve)", got.State)
	}
	if v := vetoEntries(t, au); len(v) != 0 {
		t.Errorf("%s entries = %+v, want none", concernResolutionVetoedCategory, v)
	}
}

// TestImplementReviewRound_Control_RaiserConfirmsOwnConcernResolves: the
// raising reviewer IS the authority the veto exists to respect, so its own
// confirm resolves even while it rejects the pass overall.
func TestImplementReviewRound_Control_RaiserConfirmsOwnConcernResolves(t *testing.T) {
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "missing nil check", "routed")

	raiser := confirmingReviewer("gpt-5.6-sol", row.ID.String(), "this one is fixed; I reject on a NEW finding", planreview.VerdictReject)
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: raiser}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateAddressed {
		t.Errorf("state = %q, want addressed (a reviewer may always confirm its OWN concern)", got.State)
	}
	if v := vetoEntries(t, au); len(v) != 0 {
		t.Errorf("%s entries = %+v, want none", concernResolutionVetoedCategory, v)
	}
}

// TestImplementReviewRound_ReopenedAndSupersededNeverVetoed: the veto sits in
// front of the confirm edge ONLY. A rejecting peer's reopened/superseded
// resolutions still apply.
func TestImplementReviewRound_ReopenedAndSupersededNeverVetoed(t *testing.T) {
	for _, tc := range []struct {
		resolution string
		want       concern.State
	}{
		{"reopened", concern.StateReopened},
		{"superseded", concern.StateSuperseded},
	} {
		t.Run(tc.resolution, func(t *testing.T) {
			s, au, cr, runID, stageID := vetoRoundServer()
			row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "still broken", "routed")
			// Operator evidence AND a same-round raiser rejection: every veto
			// input is present, so a resolution that still applies proves the
			// veto is confirm-only.
			seedStageAuditEntry(t, au, runID, stageID, 10, CategoryStageFixupTriggered, map[string]any{
				"concern_ids":       []string{row.ID.String()},
				"operator_evidence": "reproduced",
			})
			raiser := &fakePlanReviewer{verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictReject}, model: "gpt-5.6-sol"}
			peer := &fakePlanReviewer{
				verdict: &planreview.ReviewVerdict{
					Verdict:            planreview.VerdictApprove,
					ConcernResolutions: []planreview.ConcernResolution{{ID: row.ID.String(), Resolution: tc.resolution, Note: "n"}},
				},
				model: "fable-5",
			}
			s.runImplementReviewInvocations(context.Background(), runID, stageID,
				[]reviewerInvocation{{reviewer: raiser}, {reviewer: peer}},
				planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

			if got := concernRowAfterRound(t, cr, row.ID); got.State != tc.want {
				t.Errorf("state = %q, want %q (%s is never vetoed)", got.State, tc.want, tc.resolution)
			}
			if v := vetoEntries(t, au); len(v) != 0 {
				t.Errorf("%s entries = %+v, want none", concernResolutionVetoedCategory, v)
			}
		})
	}
}

// TestImplementReviewRound_ReopenWinsUnderBuffering pins that moving the
// resolution application from inside the invocation loop to a single post-loop
// pass is behaviour-preserving for the REOPEN-WINS ordering: BOTH orders end
// reopened, the confirm-after-reopen surfacing as the warn-logged
// InvalidTransitionError exactly as before.
func TestImplementReviewRound_ReopenWinsUnderBuffering(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{"confirm_then_reopen", "confirmed", "reopened"},
		{"reopen_then_confirm", "reopened", "confirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, cr, runID, stageID := vetoRoundServer()
			// Both reviewers use the SAME model as the raiser so V1 cannot fire
			// and the ordering — not the veto — is what the assertion reads.
			row := seedRoutedConcern(t, cr, runID, stageID, "claude-opus-4-8", "ordering", "routed")
			mk := func(resolution string) *fakePlanReviewer {
				return &fakePlanReviewer{
					verdict: &planreview.ReviewVerdict{
						Verdict:            planreview.VerdictApprove,
						ConcernResolutions: []planreview.ConcernResolution{{ID: row.ID.String(), Resolution: resolution, Note: resolution}},
					},
					model: "claude-opus-4-8",
				}
			}
			s.runImplementReviewInvocations(context.Background(), runID, stageID,
				[]reviewerInvocation{{reviewer: mk(tc.first)}, {reviewer: mk(tc.second)}},
				planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

			if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateReopened {
				t.Errorf("state = %q, want reopened (REOPEN WINS in either order)", got.State)
			}
		})
	}
}

// TestImplementReviewRound_OperatorEvidenceEndToEnd drives a REAL fix-up HTTP
// request carrying operator_evidence, through audit persistence, and out the
// other side into the veto decision (operator binding condition 2): a
// json-tag or field-name mismatch anywhere on that path leaves the concern
// resolvable and reddens this test.
func TestImplementReviewRound_OperatorEvidenceEndToEnd(t *testing.T) {
	s, repo, au, cr := fixupServerWithConcerns(t)
	stage := seedImplementGateStage(repo)
	row := seedConcernRow(t, cr, stage.RunID, stage.ID, concern.StageKindImplement, 101, "the traversal still reproduces")

	if w := postFixup(t, s, stage.ID, fixupRequest{
		ConcernIDs:       []string{row.ID.String()},
		Reason:           "fix the traversal",
		OperatorEvidence: "I ran the repro against the fix-up head: still 200",
	}); w.Code != http.StatusOK {
		t.Fatalf("fix-up status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// A DIFFERENT reviewer than the raiser ("claude-opus-4-8"), approving, so
	// only the operator-evidence arm can fire.
	peer := confirmingReviewer("fable-5", row.ID.String(), "reads fixed to me", planreview.VerdictApprove)
	s.runImplementReviewInvocations(context.Background(), stage.RunID, stage.ID,
		[]reviewerInvocation{{reviewer: peer}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	if got := concernRowAfterRound(t, cr, row.ID); got.State != concern.StateAddressedPending {
		t.Errorf("state = %q, want addressed_pending (the real fix-up's operator_evidence must reach the veto)", got.State)
	}
	vetoes := vetoEntries(t, au)
	if len(vetoes) != 1 || vetoes[0].VetoReason != vetoOperatorEvidenceRouted {
		t.Fatalf("vetoes = %+v, want exactly one %s", vetoes, vetoOperatorEvidenceRouted)
	}
}

// findBackfillAudits returns every concern_note_backfilled entry appended to au.
func findBackfillAudits(au *auditFake) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, ap := range au.appended {
		if ap.Category == concernNoteBackfilledCategory {
			out = append(out, ap)
		}
	}
	return out
}

// decodeBackfillPayload decodes one concern_note_backfilled payload.

// decodeBackfillPayload decodes one concern_note_backfilled payload.
func decodeBackfillPayload(t *testing.T, ap audit.ChainAppendParams) concernNoteBackfilledPayload {
	t.Helper()
	var p concernNoteBackfilledPayload
	if err := json.Unmarshal(ap.Payload, &p); err != nil {
		t.Fatalf("decode concern_note_backfilled payload: %v", err)
	}
	return p
}

// TestPersistReviewConcerns_BlankNoteBackfilledFromFreeForm: a blank note with
// substantive free_form is persisted carrying the recovery marker AND the
// free_form substance, so the gate view shows something actionable.

// TestPersistReviewConcerns_BlankNoteBackfilledFromFreeForm: a blank note with
// substantive free_form is persisted carrying the recovery marker AND the
// free_form substance, so the gate view shows something actionable.
func TestPersistReviewConcerns_BlankNoteBackfilledFromFreeForm(t *testing.T) {
	s, cr, _ := guardServer(t)
	runID, stageID := uuid.New(), uuid.New()
	const freeForm = "The added helper never asserts the error path; the test asserts only the happy branch."

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"claude-opus-4-8", freeForm, 42,
		[]planreview.Concern{{Severity: "medium", Category: "coverage", Note: ""}})
	if len(minted) != 1 {
		t.Fatalf("minted %d rows, want 1 — a blank-note concern is NEVER dropped", len(minted))
	}
	// Read the STORED row, not just the returned struct: the gate view reads
	// what the repository holds.
	stored, err := cr.GetByIDs(context.Background(), []uuid.UUID{minted[0].ID})
	if err != nil {
		t.Fatalf("GetByIDs: %v", err)
	}
	got := stored[0].Note
	if strings.TrimSpace(got) == "" {
		t.Fatal("persisted note is blank — the concern still holds the gate open carrying nothing")
	}
	if !strings.Contains(got, concern.MissingNoteMarker) {
		t.Errorf("persisted note = %q, want the %q marker so the note is self-describing as synthesized",
			got, concern.MissingNoteMarker)
	}
	if !strings.Contains(got, freeForm) {
		t.Errorf("persisted note = %q, want it to carry the recovered free_form substance %q", got, freeForm)
	}
	// The marker must warn that free_form is round-level: a round emitting two
	// blank concerns gets the SAME prose on both rows, so an operator must not
	// read it as this concern's authored note.
	if !strings.Contains(got, "may cover other findings from the same round") {
		t.Errorf("persisted note = %q, want it to state the free_form may cover other findings from the round", got)
	}
}

// TestPersistReviewConcerns_BlankNoteNoFreeFormPointer: with no free_form to
// recover from, the persisted note is the audit-entry pointer naming the origin
// sequence, stage kind, and reviewer model.

// TestPersistReviewConcerns_BlankNoteNoFreeFormPointer: with no free_form to
// recover from, the persisted note is the audit-entry pointer naming the origin
// sequence, stage kind, and reviewer model.
func TestPersistReviewConcerns_BlankNoteNoFreeFormPointer(t *testing.T) {
	s, cr, _ := guardServer(t)
	runID, stageID := uuid.New(), uuid.New()

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"gpt-5-codex", "   ", 108,
		[]planreview.Concern{{Severity: "high", Category: "correctness", Note: ""}})
	if len(minted) != 1 {
		t.Fatalf("minted %d rows, want 1", len(minted))
	}
	stored, err := cr.GetByIDs(context.Background(), []uuid.UUID{minted[0].ID})
	if err != nil {
		t.Fatalf("GetByIDs: %v", err)
	}
	got := stored[0].Note
	if strings.TrimSpace(got) == "" {
		t.Fatal("persisted note is blank with no free_form to recover from — want the audit-entry pointer")
	}
	for _, want := range []string{concern.MissingNoteMarker, "gpt-5-codex", concern.StageKindImplement, "108"} {
		if !strings.Contains(got, want) {
			t.Errorf("persisted note = %q, want it to name %q", got, want)
		}
	}
}

// TestPersistReviewConcerns_WhitespaceOnlyNoteTreatedAsBlank: a note of only
// whitespace passes a naive `note != ""` check but is equally unactionable.

// TestPersistReviewConcerns_WhitespaceOnlyNoteTreatedAsBlank: a note of only
// whitespace passes a naive `note != ""` check but is equally unactionable.
func TestPersistReviewConcerns_WhitespaceOnlyNoteTreatedAsBlank(t *testing.T) {
	s, cr, au := guardServer(t)
	runID, stageID := uuid.New(), uuid.New()

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"m", "free-form substance here", 7,
		[]planreview.Concern{{Severity: "low", Category: "style", Note: "   \n\t "}})
	if len(minted) != 1 {
		t.Fatalf("minted %d rows, want 1", len(minted))
	}
	stored, _ := cr.GetByIDs(context.Background(), []uuid.UUID{minted[0].ID})
	if !strings.Contains(stored[0].Note, concern.MissingNoteMarker) {
		t.Errorf("persisted note = %q, want the whitespace-only note treated as blank and backfilled", stored[0].Note)
	}
	if n := len(findBackfillAudits(au)); n != 1 {
		t.Errorf("concern_note_backfilled entries = %d, want 1", n)
	}
}

// TestPersistReviewConcerns_NonBlankNoteUnchanged is the counterfactual the
// issue demands: a well-formed concern is persisted BYTE-IDENTICAL and emits NO
// backfill audit entry. A backfill that rewrote every note would pass the
// blank-note tests above and fail here.

// TestPersistReviewConcerns_NonBlankNoteUnchanged is the counterfactual the
// issue demands: a well-formed concern is persisted BYTE-IDENTICAL and emits NO
// backfill audit entry. A backfill that rewrote every note would pass the
// blank-note tests above and fail here.
func TestPersistReviewConcerns_NonBlankNoteUnchanged(t *testing.T) {
	s, cr, au := guardServer(t)
	runID, stageID := uuid.New(), uuid.New()
	const note = "handleGetStage drops the reviewer model when ReviewerModel is NULL; add the derefStr fallback"

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"m", "unrelated round commentary", 9,
		[]planreview.Concern{{Severity: "medium", Category: "correctness", Note: note}})
	if len(minted) != 1 {
		t.Fatalf("minted %d rows, want 1", len(minted))
	}
	stored, _ := cr.GetByIDs(context.Background(), []uuid.UUID{minted[0].ID})
	if stored[0].Note != note {
		t.Errorf("persisted note = %q, want the authored note byte-identical (%q)", stored[0].Note, note)
	}
	if n := len(findBackfillAudits(au)); n != 0 {
		t.Errorf("concern_note_backfilled entries = %d for an authored note, want 0", n)
	}
}

// TestPersistReviewConcerns_LongFreeFormTruncated: the recovered prose is
// bounded (the note is rendered whole by the gate view and quoted into filed
// follow-ups) and the cut is marked. The BOUND is the load-bearing assertion —
// a marker and a truncated=true flag on an implementation that still copied the
// whole free_form would leave the swamped-surface defect intact — so the
// recovered body is measured against concernNoteFreeFormMaxBytes and against
// the oversized input, not merely inspected for the marker.

// TestPersistReviewConcerns_LongFreeFormTruncated: the recovered prose is
// bounded (the note is rendered whole by the gate view and quoted into filed
// follow-ups) and the cut is marked. The BOUND is the load-bearing assertion —
// a marker and a truncated=true flag on an implementation that still copied the
// whole free_form would leave the swamped-surface defect intact — so the
// recovered body is measured against concernNoteFreeFormMaxBytes and against
// the oversized input, not merely inspected for the marker.
func TestPersistReviewConcerns_LongFreeFormTruncated(t *testing.T) {
	s, cr, au := guardServer(t)
	runID, stageID := uuid.New(), uuid.New()
	// Multi-byte runes so a naive byte cut would land mid-rune and emit U+FFFD.
	// 2 bytes per rune, so the input is twice the bound — comfortably oversized.
	freeForm := strings.Repeat("é", concernNoteFreeFormMaxBytes)

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"m", freeForm, 3,
		[]planreview.Concern{{Severity: "low", Category: "coverage", Note: ""}})
	if len(minted) != 1 {
		t.Fatalf("minted %d rows, want 1", len(minted))
	}
	stored, _ := cr.GetByIDs(context.Background(), []uuid.UUID{minted[0].ID})
	got := stored[0].Note
	if !strings.Contains(got, concernNoteTruncationMarker) {
		t.Errorf("persisted note = %q…, want the truncation marker", got[:min(len(got), 200)])
	}
	if strings.ContainsRune(got, '�') {
		t.Error("persisted note contains U+FFFD — the byte cut landed mid-rune")
	}
	// The recovered body is everything after the synthesized preamble, which
	// backfillConcernNote separates with a blank line.
	parts := strings.SplitN(got, "\n\n", 2)
	if len(parts) != 2 {
		t.Fatalf("persisted note has no recovered body separated by a blank line: %q", got)
	}
	body := parts[1]
	if len(body) > concernNoteFreeFormMaxBytes {
		t.Errorf("recovered body = %d bytes, want <= concernNoteFreeFormMaxBytes (%d) — the bound did not hold",
			len(body), concernNoteFreeFormMaxBytes)
	}
	if len(body) >= len(freeForm) {
		t.Errorf("recovered body = %d bytes, want strictly fewer than the %d-byte input — nothing was cut",
			len(body), len(freeForm))
	}
	// The retained prose must be a genuine head of the input (not a stub, not a
	// rewrite) — otherwise "bounded" could be satisfied by discarding it all.
	retained := strings.TrimSuffix(body, concernNoteTruncationMarker)
	if retained == body {
		t.Errorf("recovered body does not END with the truncation marker: %q", body[max(0, len(body)-120):])
	}
	if !strings.HasPrefix(freeForm, retained) {
		t.Error("retained prose is not a prefix of the input free_form")
	}
	// A cut backtracks at most one rune (utf8.UTFMax-1 bytes) off the boundary,
	// so anything materially shorter means the recovery threw prose away.
	if wantMin := concernNoteFreeFormMaxBytes - len(concernNoteTruncationMarker) - (utf8.UTFMax - 1); len(retained) < wantMin {
		t.Errorf("retained prose = %d bytes, want >= %d — the recovery discarded prose it had room for",
			len(retained), wantMin)
	}
	entries := findBackfillAudits(au)
	if len(entries) != 1 {
		t.Fatalf("concern_note_backfilled entries = %d, want 1", len(entries))
	}
	if p := decodeBackfillPayload(t, entries[0]); !p.FreeFormTruncated {
		t.Error("payload.free_form_truncated = false, want true")
	}
}

// TestPersistReviewConcerns_BackfillAuditEntryEmitted: exactly one advisory
// entry per backfilled concern, carrying the right source marker — and none for
// the authored concern in the same batch.

// TestPersistReviewConcerns_BackfillAuditEntryEmitted: exactly one advisory
// entry per backfilled concern, carrying the right source marker — and none for
// the authored concern in the same batch.
func TestPersistReviewConcerns_BackfillAuditEntryEmitted(t *testing.T) {
	s, _, au := guardServer(t)
	runID, stageID := uuid.New(), uuid.New()

	s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"claude-opus-4-8", "round commentary", 55,
		[]planreview.Concern{
			{Severity: "high", Category: "correctness", Note: ""},
			{Severity: "low", Category: "style", Note: "authored"},
		})
	entries := findBackfillAudits(au)
	if len(entries) != 1 {
		t.Fatalf("concern_note_backfilled entries = %d, want exactly 1 (one blank concern of two)", len(entries))
	}
	if entries[0].ActorKind == nil || *entries[0].ActorKind != audit.ActorSystem {
		t.Errorf("ActorKind = %v, want system", entries[0].ActorKind)
	}
	p := decodeBackfillPayload(t, entries[0])
	if p.Source != backfillSourceFreeForm {
		t.Errorf("payload.source = %q, want %q", p.Source, backfillSourceFreeForm)
	}
	if p.Severity != "high" || p.Category != "correctness" || p.OriginReviewSequence != 55 {
		t.Errorf("payload = %+v, want it keyed back to the emitting concern and review", p)
	}
	if strings.TrimSpace(p.Note) == "" {
		t.Error("payload.note is blank, want the substituted text")
	}

	// The no-free_form path records the other source marker.
	s2, _, au2 := guardServer(t)
	s2.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement, "m", "", 56,
		[]planreview.Concern{{Severity: "low", Category: "coverage", Note: ""}})
	e2 := findBackfillAudits(au2)
	if len(e2) != 1 {
		t.Fatalf("concern_note_backfilled entries = %d, want 1", len(e2))
	}
	if p := decodeBackfillPayload(t, e2[0]); p.Source != backfillSourceNone {
		t.Errorf("payload.source = %q, want %q", p.Source, backfillSourceNone)
	}
}

// TestPersistReviewConcerns_BackfillAuditAppendFailureStillBackfills pins the
// INVERSE fail direction against suppressRelitigation: an audit-append failure
// warn-logs and the backfill STILL applies. Refusing to backfill because
// bookkeeping failed would re-persist the blank row this control exists to
// prevent. The synthesized note on the row IS the durable record; the audit
// entry only adds traceability.

// TestPersistReviewConcerns_BackfillAuditAppendFailureStillBackfills pins the
// INVERSE fail direction against suppressRelitigation: an audit-append failure
// warn-logs and the backfill STILL applies. Refusing to backfill because
// bookkeeping failed would re-persist the blank row this control exists to
// prevent. The synthesized note on the row IS the durable record; the audit
// entry only adds traceability.
func TestPersistReviewConcerns_BackfillAuditAppendFailureStillBackfills(t *testing.T) {
	s, cr, au := guardServer(t)
	au.appendErrCategory = concernNoteBackfilledCategory
	runID, stageID := uuid.New(), uuid.New()

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"m", "recoverable commentary", 21,
		[]planreview.Concern{{Severity: "medium", Category: "coverage", Note: ""}})
	if len(minted) != 1 {
		t.Fatalf("minted %d rows, want 1 — an audit failure must never drop the concern", len(minted))
	}
	stored, _ := cr.GetByIDs(context.Background(), []uuid.UUID{minted[0].ID})
	if strings.TrimSpace(stored[0].Note) == "" {
		t.Fatal("persisted note is blank after an audit-append failure — the fix fell open to the defect")
	}
	if !strings.Contains(stored[0].Note, concern.MissingNoteMarker) {
		t.Errorf("persisted note = %q, want the self-describing stand-in — it IS the durable record of the substitution",
			stored[0].Note)
	}
	if n := len(findBackfillAudits(au)); n != 0 {
		t.Fatalf("concern_note_backfilled entries = %d, want 0 (the append was injected to fail)", n)
	}
}

// TestPersistReviewConcerns_InsertFailureEmitsNoBackfillEntry is the
// partial-failure ordering control: the advisory concern_note_backfilled entry
// is appended only AFTER InsertRaised persists the batch, so a store failure
// leaves NO audit entry describing a substitution onto a row that was never
// minted. Appending inside the per-concern loop (the pre-fix-up ordering) makes
// the audit chain disagree with derived state — the same slip
// TestPersistReviewConcerns_SuppressedBlankNoteStillSuppressed guards on the
// suppression path, here on the insert-failure path.
//
// The blank note is seeded BY CONSTRUCTION (a literal ""), and the insert is
// failed by injection, so the RED lands on the audit-entry assertion rather
// than on fixture setup.

// TestPersistReviewConcerns_InsertFailureEmitsNoBackfillEntry is the
// partial-failure ordering control: the advisory concern_note_backfilled entry
// is appended only AFTER InsertRaised persists the batch, so a store failure
// leaves NO audit entry describing a substitution onto a row that was never
// minted. Appending inside the per-concern loop (the pre-fix-up ordering) makes
// the audit chain disagree with derived state — the same slip
// TestPersistReviewConcerns_SuppressedBlankNoteStillSuppressed guards on the
// suppression path, here on the insert-failure path.
//
// The blank note is seeded BY CONSTRUCTION (a literal ""), and the insert is
// failed by injection, so the RED lands on the audit-entry assertion rather
// than on fixture setup.
func TestPersistReviewConcerns_InsertFailureEmitsNoBackfillEntry(t *testing.T) {
	s, cr, au := guardServer(t)
	cr.insertErr = errors.New("store down")
	runID, stageID := uuid.New(), uuid.New()

	before := countRaised(cr)
	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"claude-opus-4-8", "round commentary worth recovering", 77,
		[]planreview.Concern{
			{Severity: "high", Category: "correctness", Note: ""},
			{Severity: "low", Category: "style", Note: "authored"},
		})
	if minted != nil {
		t.Fatalf("minted = %v, want nil — InsertRaised was injected to fail", minted)
	}
	// Derived state: no row exists.
	if got := countRaised(cr) - before; got != 0 {
		t.Fatalf("minted %d rows after an injected insert failure, want 0", got)
	}
	// Audit evidence must agree with it: no entry claiming a substitution.
	if n := len(findBackfillAudits(au)); n != 0 {
		t.Errorf("concern_note_backfilled entries = %d after the insert failed, want 0 — "+
			"the audit chain claims a substituted note was recorded onto a row that was never minted", n)
	}
}

// TestPersistReviewConcerns_BackfillNilAuditRepoStillBackfills: the other
// append-unavailable branch — no AuditRepo wired at all.

// TestPersistReviewConcerns_BackfillNilAuditRepoStillBackfills: the other
// append-unavailable branch — no AuditRepo wired at all.
func TestPersistReviewConcerns_BackfillNilAuditRepoStillBackfills(t *testing.T) {
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()

	minted := s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"m", "", 4, []planreview.Concern{{Severity: "low", Category: "coverage", Note: ""}})
	if len(minted) != 1 {
		t.Fatalf("minted %d rows, want 1", len(minted))
	}
	if strings.TrimSpace(minted[0].Note) == "" {
		t.Error("persisted note is blank with no AuditRepo wired — the backfill must not depend on the audit append")
	}
}

// TestPersistReviewConcerns_SuppressedBlankNoteStillSuppressed: the #1913
// re-litigation guard runs FIRST and still wins — a suppressed blank-note
// re-raise mints no row and emits no backfill entry (an ordering slip that
// backfilled before suppressing would emit a stray advisory entry for a concern
// that was never persisted).

// TestPersistReviewConcerns_SuppressedBlankNoteStillSuppressed: the #1913
// re-litigation guard runs FIRST and still wins — a suppressed blank-note
// re-raise mints no row and emits no backfill entry (an ordering slip that
// backfilled before suppressing would emit a stray advisory entry for a concern
// that was never persisted).
func TestPersistReviewConcerns_SuppressedBlankNoteStillSuppressed(t *testing.T) {
	s, cr, au := guardServer(t)
	runID, stageID := uuid.New(), uuid.New()
	ref := seedSettled(t, cr, runID, stageID, concern.StateWaived)

	before := countRaised(cr)
	s.persistReviewConcerns(context.Background(), runID, stageID, concern.StageKindImplement,
		"m", "round commentary", 200,
		[]planreview.Concern{{Severity: "high", Category: "correctness", Note: "", SettledRef: ref}})
	if got := countRaised(cr) - before; got != 0 {
		t.Errorf("suppressed blank-note re-raise minted %d new rows, want 0", got)
	}
	if n := len(findBackfillAudits(au)); n != 0 {
		t.Errorf("concern_note_backfilled entries = %d for a suppressed concern, want 0", n)
	}
	if n := countSuppressionAudits(au, concernRelitigationSuppressedCategory); n != 1 {
		t.Errorf("concern_relitigation_suppressed entries = %d, want 1", n)
	}
}

// countRaised counts all rows in state raised.

// countRaised counts all rows in state raised.
func countRaised(cr *fakeConcernRepo) int {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	n := 0
	for _, r := range cr.rows {
		if r.State == concern.StateRaised {
			n++
		}
	}
	return n
}

// TestPriorConcernsForReview_BlankNoteThreadsPointer is the re-review criterion
// (#2555, binding approval condition 1): a LEGACY blank-note row — one minted
// before the write-side backfill landed, seeded here by construction — must
// reach the next review round's prompt carrying substance, not an empty field.
// This is the wall the issue reports: a later review could not delta-verify two
// concerns because their notes were empty.

// TestPriorConcernsForReview_BlankNoteThreadsPointer is the re-review criterion
// (#2555, binding approval condition 1): a LEGACY blank-note row — one minted
// before the write-side backfill landed, seeded here by construction — must
// reach the next review round's prompt carrying substance, not an empty field.
// This is the wall the issue reports: a later review could not delta-verify two
// concerns because their notes were empty.
func TestPriorConcernsForReview_BlankNoteThreadsPointer(t *testing.T) {
	s, cr, _ := guardServer(t)
	ctx := context.Background()
	runID, stageID := uuid.New(), uuid.New()

	// A legacy row: inserted with a literal blank note, bypassing the write-side
	// control entirely (exactly how the rows already in the store were minted).
	rows, err := cr.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID: runID, StageID: stageID, StageKind: concern.StageKindImplement,
		ReviewerModel: "gpt-5-codex", OriginReviewSequence: 64,
		Concerns: []concern.RaisedConcern{{Severity: "medium", Category: "coverage", Note: ""}},
	})
	if err != nil {
		t.Fatalf("seed legacy blank row: %v", err)
	}
	// A settled sibling, so the settled ledger is exercised too.
	settled, err := cr.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID: runID, StageID: stageID, StageKind: concern.StageKindImplement,
		ReviewerModel: "gpt-5-codex", OriginReviewSequence: 65,
		Concerns: []concern.RaisedConcern{{Severity: "low", Category: "style", Note: "  "}},
	})
	if err != nil {
		t.Fatalf("seed settled blank row: %v", err)
	}
	if _, err := cr.ApplyResolution(ctx, settled[0].ID, concern.StateWaived, "operator arbitration"); err != nil {
		t.Fatalf("waive: %v", err)
	}

	prior := s.priorConcernsForReview(ctx, runID, stageID)
	if len(prior) != 1 {
		t.Fatalf("priorConcernsForReview returned %d concerns, want 1", len(prior))
	}
	if strings.TrimSpace(prior[0].Note) == "" {
		t.Fatal("the re-review prompt received an EMPTY prior-concern note — the reviewer cannot delta-verify it")
	}
	for _, want := range []string{concern.MissingNoteMarker, "64", "gpt-5-codex"} {
		if !strings.Contains(prior[0].Note, want) {
			t.Errorf("prior concern note = %q, want it to name %q", prior[0].Note, want)
		}
	}
	if prior[0].ID != rows[0].ID.String() {
		t.Errorf("prior concern id = %q, want the seeded row's id", prior[0].ID)
	}

	ledger := s.settledConcernsForReview(ctx, runID, stageID)
	if len(ledger) != 1 {
		t.Fatalf("settledConcernsForReview returned %d concerns, want 1", len(ledger))
	}
	if strings.TrimSpace(ledger[0].Note) == "" {
		t.Error("the settled ledger threaded an EMPTY note — a blank ledger row cannot stop a re-raise")
	}
}

// TestMaybeBackstopFixupReReview_EvaluatesStageCumulativeDelivery is the #3029
// CROSS-BOUNDARY test: it drives the REAL emission path end to end —
// maybeBackstopFixupReReview -> runImplementReviews -> writeGateEvidence + the
// operator_scope_path_undelivered audit append — rather than seeding a
// GateEvidence fixture, because per-layer units pass while the seam that
// actually mis-scoped the set stays broken.
//
// The span-aware compare client serves the two spans DISTINCTLY: the fix-up
// delta (fixupbase...h3, the diff the reviewer reads) omits the granted path,
// while the stage-cumulative span (stagebase...h3) contains it. That is exactly
// the shape that produced #3029's six false reports.
func TestMaybeBackstopFixupReReview_EvaluatesStageCumulativeDelivery(t *testing.T) {
	const (
		addPath   = "frontend/src/components/stage-detail.test.tsx"
		newHead   = "h3"
		fixupBase = "fixupbase"
		stageBase = "stagebase"
	)

	// newBackstopServer builds the backstop harness with a span-aware compare
	// client, an approved add_scope_files grant, and the stage's push ledger.
	newBackstopServer := func(t *testing.T, bySpan map[string]string) (*Server, *auditFake, *run.Run, *run.Stage, *fakePlanReviewer) {
		t.Helper()
		reviewer := &fakePlanReviewer{
			verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
			model:   "claude-opus-4-8",
		}
		s, _, au, _, runRow, implStage := newFixupReReviewBackstopServer(t, reviewer, "", false)
		s.cfg.GitHub = spanAwareComparePatchClient(t, bySpan)
		au.seeded = append(au.seeded, makeApproveWithScopeFilesEntry(runRow.ID, []string{addPath}))
		sid := implStage.ID
		seedHeadEntry(au, runRow.ID, &sid, "pull_request_opened", 10,
			map[string]any{"head_sha": "h2", "base_sha": stageBase})
		seedHeadEntry(au, runRow.ID, &sid, "fixup_pushed", 20,
			map[string]any{"head_sha": newHead, "base_sha": fixupBase})
		return s, au, runRow, implStage, reviewer
	}

	t.Run("prior_pass_delivery_is_not_reported", func(t *testing.T) {
		s, au, runRow, implStage, reviewer := newBackstopServer(t, map[string]string{
			// The reviewed diff: the fix-up delta, WITHOUT the granted path.
			fixupBase + "..." + newHead: deltaCompareBodyFor("DELTA_MARKER", "delta/only.go"),
			// The evaluation set: the stage's cumulative committed state, WITH it.
			stageBase + "..." + newHead: cumulativeCompareBody("cumulative/only.go", addPath),
		})

		s.maybeBackstopFixupReReview(context.Background(), runRow.ID, implStage, newHead, fixupBase)
		s.waitBackgroundReviews()

		if payload, ok := operatorScopeUndeliveredAuditPayload(t, au); ok {
			t.Errorf("a grant delivered by an earlier pass must NOT be reported undelivered; got %v",
				payload.UndeliveredPaths)
		}
		reviewer.mu.Lock()
		defer reviewer.mu.Unlock()
		if len(reviewer.calls) != 1 {
			t.Fatalf("reviewer invoked %d times, want 1", len(reviewer.calls))
		}
		got := reviewer.calls[0]
		if strings.Contains(got, "operator_scope_path_undelivered (") {
			t.Errorf("prompt must render no undelivered block:\n%s", got)
		}
		// The #1725 delta framing is UNCHANGED by this fix: the reviewer still
		// reads the FIX-UP DELTA, not the cumulative span. Only the evaluation
		// set moved.
		if !strings.Contains(got, "delta/only.go") {
			t.Errorf("reviewed diff must still be the fix-up delta:\n%s", got)
		}
		if strings.Contains(got, "cumulative/only.go") {
			t.Errorf("the cumulative span must NOT become the reviewed diff:\n%s", got)
		}
	})

	t.Run("truncated_cumulative_compare_hedges_to_this_pass", func(t *testing.T) {
		s, au, runRow, implStage, reviewer := newBackstopServer(t, map[string]string{
			fixupBase + "..." + newHead: deltaCompareBodyFor("DELTA_MARKER", "delta/only.go"),
			// A forge-TRUNCATED cumulative inventory can omit a delivered path,
			// so the cumulative state is NOT established.
			stageBase + "..." + newHead: truncatedCompareBody(addPath),
		})

		s.maybeBackstopFixupReReview(context.Background(), runRow.ID, implStage, newHead, fixupBase)
		s.waitBackgroundReviews()

		payload, ok := operatorScopeUndeliveredAuditPayload(t, au)
		if !ok {
			t.Fatal("the signal must still fire on a truncated compare — it is only labelled honestly")
		}
		if payload.EvaluatedAgainst != evaluatedAgainstThisPass || payload.HistoryComplete {
			t.Errorf("evaluated_against=%q history_complete=%v, want %q/false",
				payload.EvaluatedAgainst, payload.HistoryComplete, evaluatedAgainstThisPass)
		}
		if payload.IncompleteReason != cumulativeReasonCompareTruncated {
			t.Errorf("incomplete_reason = %q, want %q", payload.IncompleteReason, cumulativeReasonCompareTruncated)
		}
		reviewer.mu.Lock()
		defer reviewer.mu.Unlock()
		got := reviewer.calls[0]
		for _, want := range []string{
			"operator_scope_path_undelivered (THIS PASS ONLY — operator-added scope path absent from this pass's committed diff):",
			"could not be established (reason: " + cumulativeReasonCompareTruncated + ")",
			"- " + addPath,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("hedged prompt missing %q:\n%s", want, got)
			}
		}
	})
}

// --- Clean-round auto-close, WIRED through the production loop (E45.84 / #3619)
//
// The unit + guard coverage of autoCloseUnjudgedRoutedConcerns lives in
// trace_test.go. These two are the CROSS-LAYER assertions: that the pass is
// actually REACHED from runImplementReviewInvocations (not merely callable),
// that the concern row committed to the store reflects it, and that the
// run-status derivation the merge gate reads sees the closed count.

// autoCloseRoundServer is vetoRoundServer with a SEQUENCE-STAMPING audit fake.
// The round's reviewSequence comes from the implement_reviewed append, and the
// auto-close's eligibility test is `row.OriginReviewSequence < the round's
// minimum` — a fake stamping every entry sequence 0 would make every row
// ineligible for reasons that have nothing to do with the behaviour under test.
func autoCloseRoundServer() (*Server, *seqAuditFake, *fakeConcernRepo, uuid.UUID, uuid.UUID) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	return s, au, cr, uuid.New(), uuid.New()
}

// openImplementCount runs the SAME derivation handleGetRun's concerns block
// uses (buildRunConcernsPayload over ConcernRepo.ListByRun), so the assertion
// reads the operator-visible count rather than a test-local recount.
func openImplementCount(t *testing.T, cr *fakeConcernRepo, runID uuid.UUID) int {
	t.Helper()
	all, err := cr.ListByRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	return buildRunConcernsPayload(all, nil).OpenImplement
}

// TestImplementReviewRound_CleanRoundAutoClosesRoutedConcern drives the REAL
// runImplementReviewInvocations loop with a reviewer that approves the
// post-fix-up tree and emits NO concern_resolutions — the run f199dcf1 shape.
// Before #3619 the routed concern stayed addressed_pending forever and
// open_implement never dropped.
func TestImplementReviewRound_CleanRoundAutoClosesRoutedConcern(t *testing.T) {
	s, au, cr, runID, stageID := autoCloseRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "the handler still trusts the caller subject", "routing reason: fix the authz check")
	// A routing pass that PUSHED, so neither evidence veto arm can fire.
	seedStageAuditEntry(t, au.auditFake, runID, stageID, 10, CategoryStageFixupTriggered, map[string]any{
		"concern_ids": []string{row.ID.String()},
	})
	seedStageAuditEntry(t, au.auditFake, runID, stageID, 11, "fixup_pushed", map[string]any{"head_sha": "abc123"})

	if got := openImplementCount(t, cr, runID); got != 1 {
		t.Fatalf("open_implement before the round = %d, want 1", got)
	}

	silent := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove, FreeForm: "the authz check reads correct now"},
		model:   "fable-5",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: silent}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "abc123", planreview.DefaultReviewBudget, "", 0)

	got := concernRowAfterRound(t, cr, row.ID)
	if got.State != concern.StateAddressed {
		t.Fatalf("committed state = %q, want addressed — the production loop must reach the auto-close pass", got.State)
	}
	if !strings.Contains(got.StateReason, autoCloseBasisCleanReReview) || !strings.Contains(got.StateReason, "fable-5") {
		t.Errorf("state_reason = %q, want it to name the basis and the closing reviewer", got.StateReason)
	}
	if n := openImplementCount(t, cr, runID); n != 0 {
		t.Errorf("open_implement after the round = %d, want 0 — the merge-gate count must see the closure", n)
	}
	entries := autoClosedEntries(t, au.auditFake)
	if len(entries) != 1 || entries[0].ConcernID != row.ID.String() {
		t.Errorf("%s entries = %+v, want exactly one naming the closed concern", concernAutoClosedCategory, entries)
	}
}

// TestImplementReviewRound_CleanFirstReviewAutoClosesNothing is the INVERSE: a
// clean round with NO addressed_pending rows (a FIRST review, where the
// reviewer's own fresh concerns are `raised`) must leave every concern
// byte-identical and append no concern_auto_closed entry.
func TestImplementReviewRound_CleanFirstReviewAutoClosesNothing(t *testing.T) {
	s, au, cr, runID, stageID := autoCloseRoundServer()
	raised := seedConcernRow(t, cr, runID, stageID, concern.StageKindImplement, 100, "a never-routed first-round concern")
	before := *raised

	silent := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{Verdict: planreview.VerdictApprove},
		model:   "fable-5",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: silent}},
		planreview.AuthorityAdvisory, "prompt", "author-model", "", "", planreview.DefaultReviewBudget, "", 0)

	after := concernRowAfterRound(t, cr, raised.ID)
	if after.State != before.State || after.StateReason != before.StateReason {
		t.Errorf("row changed: state %q -> %q, state_reason %q -> %q; the pass must be inert on a first review",
			before.State, after.State, before.StateReason, after.StateReason)
	}
	if n := len(autoClosedEntries(t, au.auditFake)); n != 0 {
		t.Errorf("%s entries = %d, want 0", concernAutoClosedCategory, n)
	}
	if n := openImplementCount(t, cr, runID); n != 1 {
		t.Errorf("open_implement = %d, want 1 — a raised concern is untouched", n)
	}
}

// TestImplementReviewRound_ConfirmRecordsOutcomeFixed (E94.2 / #4693, ADR-117
// D1): a reviewer's `confirmed` resolution is a system writer's close, so the
// row lands addressed with outcome fixed and its judgement UNTOUCHED — a
// never-judged row still reads unlabelled, a pre-labelled one keeps its label.
// A `reopened` resolution in the same round records no outcome. The fixture
// rows start with an empty outcome and nothing else in the round writes one, so
// only the confirm's ApplyDisposition can produce fixed.
func TestImplementReviewRound_ConfirmRecordsOutcomeFixed(t *testing.T) {
	au := newSeqAuditFake()
	cr := newFakeConcernRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, ConcernRepo: cr})
	runID, stageID := uuid.New(), uuid.New()
	route := func(note string) *concern.Concern {
		row := seedConcernRow(t, cr, runID, stageID, concern.StageKindImplement, 100, note)
		if err := cr.MarkAddressedPending(context.Background(), []uuid.UUID{row.ID}, "routed"); err != nil {
			t.Fatalf("route: %v", err)
		}
		return row
	}
	fresh := route("unhandled error path")
	labelled := route("missing bounds check")
	labelled.Judgement = concern.JudgementDefect
	reopened := route("race on the cache map")

	rev := &fakePlanReviewer{
		verdict: &planreview.ReviewVerdict{
			Verdict: planreview.VerdictApprove,
			ConcernResolutions: []planreview.ConcernResolution{
				{ID: fresh.ID.String(), Resolution: "confirmed", Note: "the fixup handles the error"},
				{ID: labelled.ID.String(), Resolution: "confirmed", Note: "bounds check added"},
				{ID: reopened.ID.String(), Resolution: "reopened", Note: "the map is still written without the lock"},
			},
		},
		model: "claude-opus-4-8",
	}
	s.runImplementReviewInvocations(context.Background(), runID, stageID,
		[]reviewerInvocation{{reviewer: rev}}, planreview.AuthorityAdvisory, "prompt", "author", "", "", planreview.DefaultReviewBudget, "", 0)

	for _, c := range []struct {
		row  *concern.Concern
		want concern.Judgement
	}{{fresh, concern.JudgementUnlabelled}, {labelled, concern.JudgementDefect}} {
		got := concernRowAfterRound(t, cr, c.row.ID)
		if got.State != concern.StateAddressed {
			t.Errorf("%s state = %q, want addressed", c.row.Note, got.State)
		}
		if got.Outcome != concern.OutcomeFixed {
			t.Errorf("%s outcome = %q, want fixed — a reviewer confirm records fixed", c.row.Note, got.Outcome)
		}
		if j := concern.NormalizeJudgement(string(got.Judgement)); j != c.want {
			t.Errorf("%s judgement = %q, want %q — a system writer never touches the judgement", c.row.Note, j, c.want)
		}
	}
	got := concernRowAfterRound(t, cr, reopened.ID)
	if got.State != concern.StateReopened || got.Outcome != "" {
		t.Errorf("reopened row = state %q outcome %q, want reopened / '' — only a confirm records fixed", got.State, got.Outcome)
	}
}

// TestAutoCloseUnjudgedRoutedConcerns_RecordsOutcomeFixed: the clean-round
// auto-close is a system writer's close — outcome fixed, judgement untouched.
func TestAutoCloseUnjudgedRoutedConcerns_RecordsOutcomeFixed(t *testing.T) {
	ctx := context.Background()
	s, au, cr, runID, stageID := vetoRoundServer()
	row := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "the handler still trusts the caller subject", "routed")
	seedPushedFixupPass(t, au, runID, stageID, row.ID)

	s.autoCloseUnjudgedRoutedConcerns(ctx, runID, stageID, []roundReviewVerdict{
		autoCloseRound("gpt-5.6-sol", 200, planreview.VerdictApprove),
	}, 1, "deadbeef")

	got := concernRowAfterRound(t, cr, row.ID)
	if got.State != concern.StateAddressed {
		t.Fatalf("state = %q, want addressed", got.State)
	}
	if got.Outcome != concern.OutcomeFixed {
		t.Errorf("outcome = %q, want fixed — the auto-close records fixed", got.Outcome)
	}
	if j := concern.NormalizeJudgement(string(got.Judgement)); j != concern.JudgementUnlabelled {
		t.Errorf("judgement = %q, want unlabelled", j)
	}
}

// TestReviewConcernThreads_ExcludeOutcomeAndJudgement pins the review-prompt
// freeze (E94.2 / #4693): the prior-concern and settled-ledger threads carry
// the state_reason a reviewer needs (the waive reason) and NOTHING of the
// outcome, judgement, tradeoff cost or duplicate link. The sentinels live only
// on those fields, so any copy of them into a prompt.PriorConcern surfaces.
func TestReviewConcernThreads_ExcludeOutcomeAndJudgement(t *testing.T) {
	ctx := context.Background()
	s, _, cr, runID, stageID := vetoRoundServer()
	const waiveReason = "operator waived: accepted for this release"
	const costSentinel = "SENTINEL-COST-4693"
	// The duplicate's root sits on ANOTHER stage, so its id can reach this
	// stage's threads only by a leaked duplicate link.
	root := seedConcernRow(t, cr, runID, uuid.New(), concern.StageKindImplement, 90, "root concern")
	waived := seedConcernRow(t, cr, runID, stageID, concern.StageKindImplement, 100, "waived concern")
	waived.State, waived.StateReason = concern.StateWaived, waiveReason
	waived.Judgement, waived.TradeoffCost, waived.Outcome = concern.JudgementDefectPreExisting, costSentinel, concern.OutcomeWaived
	waived.JudgementActorKind, waived.DuplicateOf = "user", &root.ID
	open := seedRoutedConcern(t, cr, runID, stageID, "gpt-5.6-sol", "routed concern", "routed")
	open.Judgement, open.TradeoffCost = concern.JudgementTradeoff, costSentinel

	prior, err := json.Marshal(s.priorConcernsForReview(ctx, runID, stageID))
	if err != nil {
		t.Fatal(err)
	}
	settled, err := json.Marshal(s.settledConcernsForReview(ctx, runID, stageID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(settled), waiveReason) {
		t.Fatalf("settled ledger %s is missing the waive reason — the fixture does not reach the ledger", settled)
	}
	if !strings.Contains(string(prior), open.ID.String()) {
		t.Fatalf("prior concerns %s are missing the routed row — the fixture does not reach the thread", prior)
	}
	for name, body := range map[string]string{"prior": string(prior), "settled": string(settled)} {
		for _, leak := range []string{costSentinel, string(concern.JudgementDefectPreExisting), string(concern.JudgementTradeoff),
			"duplicate_of", root.ID.String(), "judgement", "outcome"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s thread carries %q — outcome and judgement never reach a review prompt\n%s", name, leak, body)
			}
		}
	}
}

func (f *fanInFixture) seedLaterParentFixup() {
	prior := advisoryImplementStarted(reviewRoundOriginConsolidated, "release", repairPriorHead)
	prior.ReviewedHead = &planreview.ReviewedHead{Status: "recorded", Kind: "compare_head", Origin: "consolidated", BaseSHA: "release", SHA: repairPriorHead, DiffMode: "full", Files: []string{"survives.go", "reverted.go", "grant.go", "new.go"}}
	f.appendRow(&f.impl.ID, "implement_review_started", prior)
	cr := f.s.cfg.ConcernRepo.(*fakeConcernRepo)
	row := seedConcernRow(f.t, cr, f.parent.ID, f.impl.ID, concern.StageKindImplement, 1, firstRepairNote)
	if err := cr.MarkAddressedPending(f.t.Context(), []uuid.UUID{row.ID}, "repair"); err != nil {
		f.t.Fatal(err)
	}
	f.appendRow(&f.impl.ID, CategoryStageFixupTriggered, map[string]string{"prior_state": "succeeded"})
	f.recordFirstRepairPush()
}

func TestParentScopeProvenance_FixupDelta(t *testing.T) {
	for _, base := range []string{"release", "stable"} {
		t.Run(base, func(t *testing.T) {
			grants := []string{"grant.go", "missing.go"}
			if base == "stable" {
				grants = grants[:1]
			}
			paths := []string{"survives.go", "old.go", "repair.go", "never.go", "reverted.go", "base-only.go"}
			f, g, row := parentScopeFixture(t, paths, grants)
			row["base_ref"] = base
			f.appendRow(nil, lineageIntegrationLedgerCategory, row)
			f.seedLaterParentFixup()
			delta := scopeCompare("repair.go", "reverted.go")
			delta.Files[1].Status = "removed"
			delta.Patch = strings.Replace(delta.Patch, "@@ -0,0 +1 @@\n+hunk-reverted.go", "@@ -1 +0,0 @@\n-hunk-reverted.go", 1)
			g.spans[scopeDelta] = delta
			net := base + "..." + fanInHead
			for _, key := range []string{net, "stale..." + fanInHead} {
				files := []string{"survives.go", "grant.go", "repair.go", "new.go"}
				if key != net {
					files = append(files, "base-only.go")
				}
				c := scopeCompare(files...)
				c.Files[3].Status, c.Files[3].PreviousPath = "renamed", "old.go"
				g.spans[key] = c
			}
			f.startRepairReview(false)
			text, rh := checkParentScope(t, f, fanInHead, "", paths[3:], grants[1:])
			g.checkReads(t, scopeDelta, scopeDelta, net)
			block := scopeBlock(t, text)
			if !strings.Contains(block, "old.go (plan scope, TOUCHED as the SOURCE side of a rename -> new.go in the consolidated change. The rename need not appear in the changed-file list above.") || strings.Contains(block, "IS shown") {
				t.Errorf("slice-only rename must not claim to appear above: %s", block)
			}
			if !strings.Contains(text, "DELTA re-review") || !strings.Contains(text, "hunk-repair.go") || !strings.Contains(text, "-hunk-reverted.go") || strings.Contains(text, "hunk-survives.go") || strings.Contains(text, "hunk-new.go") || strings.Contains(text, "R old.go -> new.go") {
				t.Error("display changed from the repair and revert delta")
			}
			if rh.SHA != fanInHead || rh.BaseSHA != repairPriorHead || rh.DiffMode != "delta" || strings.Join(rh.Files, ",") != "repair.go,reverted.go" || len(rh.OmittedFiles)+len(rh.PartialFiles) > 0 {
				t.Errorf("reviewed_head %+v", rh)
			}
		})
	}
}
