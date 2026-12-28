package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// fixupPassEnv is a run whose implement stage runs a fix-up pass with the
// review stage re-parked.
type fixupPassEnv struct {
	s            *Server
	sf           *signingFake
	rr           *fixupRecoveryRepo
	au           *storingAuditFake
	runRow       *run.Run
	impl, review *run.Stage
}

func newFixupPassEnv(t *testing.T, spec string) *fixupPassEnv {
	t.Helper()
	e := &fixupPassEnv{rr: &fixupRecoveryRepo{orchestratorRepo: newOrchestratorRepo()}, au: newStoringAuditFake(), sf: newSigningFake()}
	e.runRow, e.impl, e.review = seedFailedFixupRun(e.rr)
	e.rr.mu.Lock()
	e.runRow.WorkflowID = "feature_change"
	e.runRow.WorkflowSpec = []byte(spec)
	e.impl.State, e.impl.FailureCategory, e.impl.FailureReason = run.StageStateRunning, nil, nil
	e.rr.mu.Unlock()
	seedFixupTriggered(t, e.au, e.runRow.ID, e.impl.ID, run.StageStateSucceeded, &e.review.ID)
	e.s = New(Config{Addr: "127.0.0.1:0", SigningRepo: e.sf, TraceStore: newTraceStoreFake(), AuditRepo: e.au, RunRepo: e.rr})
	return e
}

func (e *fixupPassEnv) ship(t *testing.T, variant string, body []byte) traceUploadResponse {
	t.Helper()
	priv, _ := e.sf.issue(t, e.runRow.ID)
	w := shipRequest(t, e.s, e.runRow.ID, e.impl.ID, variant, priv, body, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	resp, _ := decodeTraceAccepted(t, w.Body.Bytes())
	return resp
}

func (e *fixupPassEnv) state(t *testing.T, id uuid.UUID) run.StageState {
	t.Helper()
	st, err := e.rr.GetStage(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return st.State
}

// assertRefused ships body and wants failed/trace_rejected although the
// recovery has put the stage and the review gate back, once.
func (e *fixupPassEnv) assertRefused(t *testing.T, variant string, body []byte) {
	t.Helper()
	resp := e.ship(t, variant, body)
	if resp.StageState != string(run.StageStateFailed) || resp.StageFailureKind != traceFailureKindTraceRejected {
		t.Errorf("%s: 202 stage_state/stage_failure_kind = %q/%q, want failed/trace_rejected", variant, resp.StageState, resp.StageFailureKind)
	}
	if impl, review := e.state(t, e.impl.ID), e.state(t, e.review.ID); impl != run.StageStateSucceeded || review != run.StageStateAwaitingApproval {
		t.Errorf("%s: implement/review = %s/%s, want succeeded/awaiting_approval (restored)", variant, impl, review)
	}
	rec, err := e.au.ListForRunByCategory(t.Context(), e.runRow.ID, CategoryStageFixupRecovered)
	if err != nil || len(rec) != 1 {
		t.Errorf("%s: stage_fixup_recovered entries = %d (%v), want 1", variant, len(rec), err)
	}
}

func fixupPassBundle(t *testing.T, files []map[string]string) []byte {
	t.Helper()
	return withVerifyPin(t, makeTestBundle(t, files), strings.Repeat("a", 40), true)
}

func modifiedFiles(paths ...string) []map[string]string {
	out := []map[string]string{}
	for _, p := range paths {
		out = append(out, map[string]string{"path": p, "status": "M"})
	}
	return out
}

func numberedPaths(n int) []string {
	out := []string{"backend/a_test.go"}
	for i := 1; i < n; i++ {
		out = append(out, fmt.Sprintf("backend/f%d.go", i))
	}
	return out
}

// TestShipTrace_RefusedFixup_AnswersRefused replays the rule and the size of
// four fix-up diffs the policy refused: raw, redacted and a repeat of each get
// the refusal, although the stage is back at its gate after the first.
func TestShipTrace_RefusedFixup_AnswersRefused(t *testing.T) {
	const old = `          - forbidden_paths:
              - "infra/**"
          - max_files_changed: 10
`
	const rules = `          - forbidden_paths:
              - ".github/workflows/**"
          - max_files_changed: 45
          - required_outcomes: [tests_added_or_updated, ci_green]
`
	spec := strings.Replace(testWorkflowSpec, old, rules, 1)
	if spec == testWorkflowSpec {
		t.Fatal("fixture: the constraints were not replaced")
	}
	for name, paths := range map[string][]string{
		"79 files over 45":            numberedPaths(79),
		"50 files over 45, parent":    numberedPaths(50),
		"workflow file":               append(numberedPaths(19), ".github/workflows/ci.yml"),
		"one file, no test, a parent": {"backend/internal/server/scope_overlap.go"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFixupPassEnv(t, spec)
			body := fixupPassBundle(t, modifiedFiles(paths...))
			for _, variant := range []string{"raw", "redacted", "raw", "redacted"} {
				e.assertRefused(t, variant, body)
			}
		})
	}
}

// TestShipTrace_RefusedFixup_EveryArm covers the other trace-time arms.
func TestShipTrace_RefusedFixup_EveryArm(t *testing.T) {
	g := readTraceTimeFailureGolden(t)
	for _, arm := range []string{"bundle_unreadable", "no_diff_captured", "verify_infra_tempfail", "verify_gate_no_verdict", "diff_coverage_not_measured", "policy_violations"} {
		t.Run(arm, func(t *testing.T) {
			_, _, src, body := traceTimeArmFixture(t, arm, g)
			body = withVerifyPin(t, body, g.ExampleSHA, true)
			e := newFixupPassEnv(t, string(src.runRow.WorkflowSpec))
			e.assertRefused(t, "raw", body)
			e.assertRefused(t, "redacted", body)
		})
	}
}

// TestShipTrace_GoodFixup_Answers lists every state a fix-up that no rule
// refuses is answered with. The runner's fixupPushCleared and its
// TestRun_Fixup_PushFollowsUploadAnswers rely on it: running whenever the
// bundle's diff holds a file, and only then.
func TestShipTrace_GoodFixup_Answers(t *testing.T) {
	changed, empty := modifiedFiles("backend/main.go"), modifiedFiles()
	for _, tc := range []struct {
		name     string
		files    []map[string]string
		from     run.StageState
		approval bool
		want     run.StageState
	}{
		// An ordinary run's diff is the whole change, a parent's only what the
		// pass added to the consolidated branch; both hold a file here.
		{"changes", changed, run.StageStateRunning, false, run.StageStateRunning},
		{"changes, stage dispatched", changed, run.StageStateDispatched, false, run.StageStateRunning},
		{"changes, stage pending", changed, run.StageStatePending, false, run.StageStateRunning},
		{"changes, stage with its own approval", changed, run.StageStateRunning, true, run.StageStateRunning},
		// Only a parent's pass that changed nothing has an empty diff.
		{"parent, no changes", empty, run.StageStateRunning, false, run.StageStateSucceeded},
		{"parent, no changes, own approval", empty, run.StageStateRunning, true, run.StageStateAwaitingApproval},
		// A runner without --check-base-ref sends no diff.
		{"no diff captured", nil, run.StageStateRunning, false, run.StageStateSucceeded},
		{"no diff captured, own approval", nil, run.StageStateRunning, true, run.StageStateAwaitingApproval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFixupPassEnv(t, testWorkflowSpec)
			e.rr.mu.Lock()
			e.impl.State, e.impl.RequiresApproval = tc.from, tc.approval
			e.rr.mu.Unlock()
			body := fixupPassBundle(t, tc.files)
			for _, variant := range []string{"raw", "redacted", "redacted"} {
				if resp := e.ship(t, variant, body); resp.StageState != string(tc.want) || resp.StageFailureKind != "" {
					t.Errorf("%s: 202 stage_state/stage_failure_kind = %q/%q, want %s without a kind", variant, resp.StageState, resp.StageFailureKind, tc.want)
				}
			}
		})
	}
}

// failedTransitionRepo refuses to store a failed stage.
type failedTransitionRepo struct{ *fixupRecoveryRepo }

func (r *failedTransitionRepo) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if to == run.StageStateFailed {
		return nil, errors.New("storage unavailable")
	}
	return r.fixupRecoveryRepo.TransitionStage(ctx, id, to, c)
}

func (r *failedTransitionRepo) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if to == run.StageStateFailed {
		return nil, errors.New("storage unavailable")
	}
	return r.fixupRecoveryRepo.TransitionStageFrom(ctx, id, from, to, c)
}

// TestShipTrace_RefusalNotStored_StillRefused: the verdict belongs to the
// bundle, so a transition that did not land does not turn it into "running".
func TestShipTrace_RefusalNotStored_StillRefused(t *testing.T) {
	e := newFixupPassEnv(t, testWorkflowSpec)
	e.s.cfg.RunRepo = &failedTransitionRepo{e.rr}
	resp := e.ship(t, "raw", fixupPassBundle(t, modifiedFiles("infra/main.tf")))
	if got := e.state(t, e.impl.ID); got != run.StageStateRunning {
		t.Fatalf("fixture: implement state = %q, want running", got)
	}
	if resp.StageState != string(run.StageStateFailed) || resp.StageFailureKind != traceFailureKindTraceRejected {
		t.Errorf("202 stage_state/stage_failure_kind = %q/%q, want failed/trace_rejected", resp.StageState, resp.StageFailureKind)
	}
}

func TestWriteTraceRefused_OmitsStateForAnotherRunsStage(t *testing.T) {
	e := newFixupPassEnv(t, testWorkflowSpec)
	w := httptest.NewRecorder()
	e.s.writeTraceRefused(w, httptest.NewRequest(http.MethodPost, "/", nil), uuid.New(), e.impl.ID, "raw", "h")
	_, keys := decodeTraceAccepted(t, w.Body.Bytes())
	for _, k := range []string{"stage_state", "stage_failure_kind"} {
		if _, ok := keys[k]; ok {
			t.Errorf("202 carries %s for another run's stage", k)
		}
	}
}
