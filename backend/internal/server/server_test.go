package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// TestServer_FullStack drives a request through the entire middleware
// chain (recovery → requestID → logging → authStub → mux) by spinning
// up an httptest.Server with the real Server.Handler() output.
func TestServer_FullStack(t *testing.T) {
	s := New(Config{})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Request-ID"); got == "" {
		t.Error("X-Request-ID header missing — requestID middleware did not run")
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("Content-Type = %q, want application/json...", got)
	}

	var body healthResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Status != "ok" {
		t.Errorf("status = %q, want ok", body.Status)
	}
	if body.Version == "" {
		t.Error("version must not be empty")
	}
}

// TestServer_DefaultsNoOpIdentityProvider asserts New defaults a nil
// Config.IdentityProvider to the deny-by-default NoOp (so every existing
// server test that omits the field stays green and an OAuth-unconfigured
// backend fails closed) and preserves an explicitly injected provider.
func TestServer_DefaultsNoOpIdentityProvider(t *testing.T) {
	// Nil → NoOp default.
	s := New(Config{})
	if s.cfg.IdentityProvider == nil {
		t.Fatal("New left Config.IdentityProvider nil; want NoOp default")
	}
	if _, ok := s.cfg.IdentityProvider.(*identity.NoOpIdentityProvider); !ok {
		t.Errorf("default IdentityProvider = %T, want *identity.NoOpIdentityProvider", s.cfg.IdentityProvider)
	}

	// Explicit injection is preserved (not overwritten by the default).
	injected := identity.NewGitHubIdentityProvider("client-id", nil)
	s2 := New(Config{IdentityProvider: injected})
	if s2.cfg.IdentityProvider != injected {
		t.Errorf("New overwrote an injected IdentityProvider: got %#v, want %#v",
			s2.cfg.IdentityProvider, injected)
	}
}

// TestServer_MethodMismatch confirms the Go 1.22 ServeMux's
// method-aware routing returns 405 for the wrong verb on a registered
// path, rather than 404.
// TestServer_WiresImplementModelConfig asserts the implement-model deployment
// config (#1013) is threaded from Config onto the Server: the default rung and
// the per-adapter allowed-model policy are reachable for the prompt resolver
// and the approval gate respectively.
func TestServer_WiresImplementModelConfig(t *testing.T) {
	policy := ParseAllowedModels("claudecode=claude-opus-4-8")
	s := New(Config{
		ImplementModelDefault:  "claude-sonnet-4-6",
		ImplementAllowedModels: policy,
	})
	if s.cfg.ImplementModelDefault != "claude-sonnet-4-6" {
		t.Errorf("ImplementModelDefault = %q, want claude-sonnet-4-6", s.cfg.ImplementModelDefault)
	}
	if !s.cfg.ImplementAllowedModels.IsAllowed("claudecode", "claude-opus-4-8") {
		t.Error("allowed-model policy not threaded onto the server")
	}
	if s.cfg.ImplementAllowedModels.IsAllowed("claudecode", "gpt-5.5") {
		t.Error("threaded policy should still reject an unlisted model")
	}
}

func TestServer_MethodMismatch(t *testing.T) {
	s := New(Config{})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/healthz", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /healthz: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", resp.StatusCode)
	}
}

// TestServer_UnknownPath confirms unregistered paths return 404.
func TestServer_UnknownPath(t *testing.T) {
	s := New(Config{})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/does-not-exist")
	if err != nil {
		t.Fatalf("GET unknown: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

// TestServer_ShutdownIsClean asserts that Shutdown returns nil when
// the server has not been started and that the timeout from Config is
// honored.
func TestServer_ShutdownWithoutStart(t *testing.T) {
	s := New(Config{ShutdownTimeout: 100 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown without Start returned %v, want nil", err)
	}
}

// --- ObserveParkedReviewForDrive (#1023) ---------------------------------

// driveObserverHarness wires the run/audit/stage-check fakes the
// mergereconciler-invoked drive observer reads.
type driveObserverHarness struct {
	s     *Server
	repo  *approvalRunRepo
	au    *auditFake
	scs   *fakeStageCheckRepo
	cr    *fakeConcernRepo
	stage *run.Stage
	runID uuid.UUID
}

func newDriveObserverHarness(t *testing.T, driveOn bool) *driveObserverHarness {
	t.Helper()
	repo := newApprovalRunRepo()
	au := newAuditFake()
	scs := newFakeStageCheckRepo()
	cr := newFakeConcernRepo()
	s := New(Config{
		Addr:           "127.0.0.1:0",
		RunRepo:        repo,
		AuditRepo:      au,
		StageCheckRepo: scs,
		// A wired ConcernRepo with zero concerns keeps every existing
		// drive-observer case on the clean advisory branch (#2487) — its
		// exact-string assertions stay green because the clean branch
		// returns today's phrasing byte-for-byte.
		ConcernRepo: cr,
	})
	stage := repo.seedStage(run.StageStateAwaitingApproval)
	repo.mu.Lock()
	stage.Type = run.StageTypeReview
	repo.mu.Unlock()
	repo.seedRun(&run.Run{ID: stage.RunID, Drive: driveOn, State: run.StateRunning})
	return &driveObserverHarness{s: s, repo: repo, au: au, scs: scs, cr: cr, stage: stage, runID: stage.RunID}
}

// seedImplementReviewRound seeds an implement_review_started entry with
// the given configured-agent count plus n terminal implement_reviewed
// entries (empty payloads — no reject) sequenced after it.
func (h *driveObserverHarness) seedImplementReviewRound(t *testing.T, configured, terminal int, baseSeq int64) {
	t.Helper()
	payload, _ := json.Marshal(planreview.ReviewStartedPayload{ConfiguredAgents: configured})
	rid := h.runID
	h.au.seeded = append(h.au.seeded, &audit.Entry{
		RunID: &rid, Sequence: baseSeq, Category: "implement_review_started", Payload: payload,
	})
	for i := 0; i < terminal; i++ {
		h.au.seeded = append(h.au.seeded, &audit.Entry{
			RunID: &rid, Sequence: baseSeq + 1 + int64(i), Category: "implement_reviewed", Payload: []byte(`{}`),
		})
	}
}

// seedImplementReviewRoundWithRejects seeds an implement_review_started
// entry plus `terminal` implement_reviewed entries sequenced after it, of
// which the first `rejects` carry a VerdictReject payload and the rest a
// clean approve payload (#2487). Rejects are seeded BY CONSTRUCTION so the
// derivation under test — not the test's own setup — decides the count.
func (h *driveObserverHarness) seedImplementReviewRoundWithRejects(t *testing.T, configured, terminal, rejects int, baseSeq int64) {
	t.Helper()
	payload, _ := json.Marshal(planreview.ReviewStartedPayload{ConfiguredAgents: configured})
	rid := h.runID
	h.au.seeded = append(h.au.seeded, &audit.Entry{
		RunID: &rid, Sequence: baseSeq, Category: "implement_review_started", Payload: payload,
	})
	for i := 0; i < terminal; i++ {
		verdict := planreview.VerdictApprove
		if i < rejects {
			verdict = planreview.VerdictReject
		}
		vp, _ := json.Marshal(planreview.ImplementReviewedPayload{Verdict: verdict})
		h.au.seeded = append(h.au.seeded, &audit.Entry{
			RunID: &rid, Sequence: baseSeq + 1 + int64(i), Category: "implement_reviewed", Payload: vp,
		})
	}
}

// seedImplementReviewRoundMalformed seeds an implement_review_started
// entry plus one implement_reviewed entry carrying a payload that fails
// to decode as ImplementReviewedPayload (#2487, binding condition 1) — the
// truncated-review-returned-success failure mode. The round is otherwise
// terminal (one verdict landed), so the gate would reach awaiting_merge;
// the malformed payload must force the read-first hedge.
func (h *driveObserverHarness) seedImplementReviewRoundMalformed(t *testing.T, configured int, baseSeq int64) {
	t.Helper()
	payload, _ := json.Marshal(planreview.ReviewStartedPayload{ConfiguredAgents: configured})
	rid := h.runID
	h.au.seeded = append(h.au.seeded,
		&audit.Entry{RunID: &rid, Sequence: baseSeq, Category: "implement_review_started", Payload: payload},
		// A JSON value that is not an object cannot decode into the
		// struct — the truncated/garbled payload shape.
		&audit.Entry{RunID: &rid, Sequence: baseSeq + 1, Category: "implement_reviewed", Payload: []byte(`"truncated`)},
	)
}

// seedOpenConcerns seeds n open (raised) concerns on the fake ConcernRepo
// for the harness run, so ListOpenByRun reports them run-wide (#2487).
func (h *driveObserverHarness) seedOpenConcerns(n int) {
	h.cr.mu.Lock()
	defer h.cr.mu.Unlock()
	for i := 0; i < n; i++ {
		h.cr.rows = append(h.cr.rows, &concern.Concern{
			ID: uuid.New(), RunID: h.runID, State: concern.StateRaised,
		})
	}
}

// driveAdvances decodes appended run_auto_advanced payloads.
func (h *driveObserverHarness) driveAdvances(t *testing.T) []drive.Advance {
	t.Helper()
	var out []drive.Advance
	for _, e := range h.au.appended {
		if e.Category != drive.Category {
			continue
		}
		var adv drive.Advance
		if err := json.Unmarshal(e.Payload, &adv); err != nil {
			t.Fatalf("run_auto_advanced payload unmarshal: %v", err)
		}
		out = append(out, adv)
	}
	return out
}

const driveObserverPRURL = "https://github.com/x/y/pull/42"

// TestObserveParkedReview_Settled2of2_StampsBothRules pins the
// heterogeneous dual-review shape (2-of-2 verdicts, live since
// 2026-06-09): once both implement reviews are terminal and no
// required checks are declared, ONE tick stamps reviews_settled_gate
// AND the derived checks_green_awaiting_merge.
func TestObserveParkedReview_Settled2of2_StampsBothRules(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 2, 2, 10)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 {
		t.Fatalf("run_auto_advanced entries = %d, want 2 (%+v)", len(advances), advances)
	}
	if advances[0].Rule != drive.RuleReviewsSettledGate {
		t.Errorf("first rule = %q, want reviews_settled_gate", advances[0].Rule)
	}
	if advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Errorf("second rule = %q, want checks_green_awaiting_merge", advances[1].Rule)
	}
	if advances[1].To != "awaiting_merge" {
		t.Errorf("To = %q, want awaiting_merge", advances[1].To)
	}
	if advances[1].NextAction == nil || advances[1].NextAction.Action != "merge_pr" || advances[1].NextAction.PRURL != driveObserverPRURL {
		t.Errorf("NextAction = %+v, want merge_pr with PR URL", advances[1].NextAction)
	}
}

// TestObserveParkedReview_OneOfTwoVerdicts_NoStamp pins in-flight
// detection: a 2-of-2 round with one verdict landed stamps nothing —
// a reject from one reviewer never auto-resolves the gate either (the
// gate itself stays a judgment point; only settlement is detected).
func TestObserveParkedReview_OneOfTwoVerdicts_NoStamp(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 2, 1, 10)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if advances := h.driveAdvances(t); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none while a review is in flight", advances)
	}
}

// TestObserveParkedReview_FreshRoundAfterRepark_NotSettledByOldRound
// pins round delimiting: a settled FIRST round followed by a fix-up
// re-park's fresh started entry must not satisfy the gate.
func TestObserveParkedReview_FreshRoundAfterRepark_NotSettledByOldRound(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10) // first round settled
	h.seedImplementReviewRound(t, 1, 0, 20) // re-review round in flight

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if advances := h.driveAdvances(t); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none: the re-review round is in flight", advances)
	}
}

// TestObserveParkedReview_ChecksPending_NoAwaitingMergeNoCIFailed pins
// the conservative checks gate from both sides: settled reviews but a
// still-running (StatePending) required check stamps reviews_settled_gate
// only — neither awaiting_merge (not green) nor ci_failed (not red), so
// an in-flight check can never trip either derived status.
func TestObserveParkedReview_ChecksPending_NoAwaitingMergeNoCIFailed(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.repo.seedRun(&run.Run{
		ID: h.runID, Drive: true, State: run.StateRunning,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{Contexts: []string{"ci_pass"}},
	})
	h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StatePending)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 1 || advances[0].Rule != drive.RuleReviewsSettledGate {
		t.Fatalf("run_auto_advanced = %+v, want only reviews_settled_gate", advances)
	}
}

// TestObserveParkedReview_ChecksFailed_StampsCIFailed pins the negative
// mirror (#1045): settled reviews with a red (StateFail) required check
// stamp reviews_settled_gate + ci_failed, the ci_failed entry naming the
// failed check and carrying the classify next action. Idempotent across
// two ticks (single stamp per stage).
func TestObserveParkedReview_ChecksFailed_StampsCIFailed(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.repo.seedRun(&run.Run{
		ID: h.runID, Drive: true, State: run.StateRunning,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{Contexts: []string{"ci_pass"}},
	})
	h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StateFail)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)
	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 {
		t.Fatalf("run_auto_advanced = %+v, want settled + ci_failed (idempotent across two ticks)", advances)
	}
	if advances[1].Rule != drive.RuleCIFailed || advances[1].To != "ci_failed" {
		t.Fatalf("second entry = %+v, want ci_failed -> ci_failed", advances[1])
	}
	if !strings.Contains(advances[1].Event, "ci_pass") {
		t.Errorf("Event = %q, want it to name the failed check ci_pass", advances[1].Event)
	}
	if advances[1].NextAction == nil || advances[1].NextAction.Action != "classify_ci_failure" || advances[1].NextAction.PRURL != driveObserverPRURL {
		t.Errorf("NextAction = %+v, want classify_ci_failure with PR URL", advances[1].NextAction)
	}
}

// TestObserveParkedReview_ChecksGreen_StampsAwaitingMerge pins the
// full path with a declared required check that has passed.
func TestObserveParkedReview_ChecksGreen_StampsAwaitingMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.repo.seedRun(&run.Run{
		ID: h.runID, Drive: true, State: run.StateRunning,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{Contexts: []string{"ci_pass"}},
	})
	h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StatePass)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + awaiting_merge", advances)
	}
}

// --- ci_recovered lifecycle (#3414) ----------------------------------------

// seedResolvedSnapshotRun re-seeds the harness run with a required-checks
// snapshot so reviewChecksResolution reports resolved=true (the checks
// branch is reached).
func (h *driveObserverHarness) seedResolvedSnapshotRun(contexts ...string) {
	h.repo.seedRun(&run.Run{
		ID: h.runID, Drive: true, State: run.StateRunning,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{Contexts: contexts},
	})
}

// countRule counts appended (observer-stamped) run_auto_advanced entries
// naming rule.
func (h *driveObserverHarness) countRule(t *testing.T, rule drive.Rule) int {
	t.Helper()
	n := 0
	for _, a := range h.driveAdvances(t) {
		if a.Rule == rule {
			n++
		}
	}
	return n
}

// T1: a superseded cancelled/stale required check carries NO red verdict,
// so it must NOT park ci_failed — only reviews_settled_gate is stamped
// (#3414). Done-means for control 1 (RedVerdict in reviewChecksFailed).
func TestObserveParkedReview_CancelledRequiredCheck_DoesNotParkCIFailed(t *testing.T) {
	for _, conclusion := range []string{"cancelled", "stale"} {
		t.Run(conclusion, func(t *testing.T) {
			h := newDriveObserverHarness(t, true)
			h.seedImplementReviewRound(t, 1, 1, 10)
			h.seedResolvedSnapshotRun("ci_pass")
			h.scs.seedWithConclusion(h.stage.ID, "ci_pass", stagecheck.StateFail, conclusion)

			h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

			advances := h.driveAdvances(t)
			if len(advances) != 1 || advances[0].Rule != drive.RuleReviewsSettledGate {
				t.Fatalf("run_auto_advanced = %+v, want only reviews_settled_gate (a %s conclusion carries no red verdict)", advances, conclusion)
			}
		})
	}
}

// T2: a `failure` required check DOES carry a red verdict and still parks
// ci_failed — the positive control so T1 cannot pass by never reaching the
// branch.
func TestObserveParkedReview_FailureConclusion_StillParksCIFailed(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.scs.seedWithConclusion(h.stage.ID, "ci_pass", stagecheck.StateFail, "failure")

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleCIFailed || advances[1].To != "ci_failed" {
		t.Fatalf("run_auto_advanced = %+v, want settled + ci_failed on a genuine failure conclusion", advances)
	}
}

// T3: the run's latest auto-advance is ci_failed but no required check
// carries a red verdict at the latest rows (one superseded cancelled, one
// pending) → exactly one ci_recovered stamp, From ci_failed, next_action
// await_checks, Detail naming the outstanding contexts (#3414). Done-means
// for control 2 (the ci_recovered block). Also pins condition 5: the
// surfaced posture is the rule + next_action, independent of the To field.
func TestObserveParkedReview_CIFailedLatest_NoRedAtLatestRows_StampsCIRecovered(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass", "fishhawk_audit_complete")
	h.seedRunAutoAdvanced(40, drive.RuleCIFailed) // prior park is the latest entry
	h.scs.seedWithConclusion(h.stage.ID, "ci_pass", stagecheck.StateFail, "cancelled")
	h.scs.seed(h.stage.ID, "fishhawk_audit_complete", stagecheck.StatePending)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if n := h.countRule(t, drive.RuleCIRecovered); n != 1 {
		t.Fatalf("ci_recovered stamps = %d, want exactly 1", n)
	}
	var rec drive.Advance
	for _, a := range h.driveAdvances(t) {
		if a.Rule == drive.RuleCIRecovered {
			rec = a
		}
	}
	if rec.From != "ci_failed" {
		t.Errorf("ci_recovered From = %q, want ci_failed", rec.From)
	}
	if rec.NextAction == nil || rec.NextAction.Action != "await_checks" {
		t.Fatalf("ci_recovered NextAction = %+v, want await_checks", rec.NextAction)
	}
	if !strings.Contains(rec.NextAction.Detail, "fishhawk_audit_complete") {
		t.Errorf("ci_recovered Detail = %q, want it to name the pending fishhawk_audit_complete", rec.NextAction.Detail)
	}
	// Condition 5: the recovery posture consumers read is the rule string
	// and next_action — NOT the To field, which is a fixed presentation
	// label. Pin that the load-bearing surface fields are set as designed so
	// a future To change cannot be mistaken for a posture change.
	if rec.To != "review:awaiting_approval" {
		t.Errorf("ci_recovered To = %q, want review:awaiting_approval (a fixed label; consumers key on Rule+NextAction, not To)", rec.To)
	}
}

// T4: with ci_recovered already the latest entry and the same rows, a fresh
// tick appends NO duplicate ci_recovered — anti-oscillation (#3414). The
// recovery stamp fires only when the latest entry is ci_failed.
func TestObserveParkedReview_CIRecoveredLatest_NoDuplicate(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.seedRunAutoAdvanced(30, drive.RuleCIFailed)
	h.seedRunAutoAdvanced(40, drive.RuleCIRecovered) // already the latest entry
	h.scs.seedWithConclusion(h.stage.ID, "ci_pass", stagecheck.StateFail, "cancelled")

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if n := h.countRule(t, drive.RuleCIRecovered); n != 0 {
		t.Fatalf("ci_recovered stamps = %d, want 0 (already latest — no oscillation)", n)
	}
}

// T5: a genuine red verdict AFTER a recovery re-parks ci_failed. The prior
// ci_failed@30 was ever-recorded, so only a LatestRuleIs guard (not
// Recorded) re-stamps — done-means for control 3 (the ci_failed guard).
func TestObserveParkedReview_RedAgainAfterRecovery_RestampsCIFailed(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.seedRunAutoAdvanced(30, drive.RuleCIFailed)
	h.seedRunAutoAdvanced(40, drive.RuleCIRecovered) // recovery is the latest entry
	h.scs.seedWithConclusion(h.stage.ID, "ci_pass", stagecheck.StateFail, "failure")

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if n := h.countRule(t, drive.RuleCIFailed); n != 1 {
		t.Fatalf("fresh ci_failed stamps = %d, want 1 (a new red re-parks after ci_recovered)", n)
	}
}

// T6: a run that went green AFTER a ci_failed (or ci_recovered) latest entry
// re-stamps checks_green_awaiting_merge although it was ever-recorded —
// done-means for control 4 (the awaiting_merge carve-out).
func TestObserveParkedReview_GreenAfterCIFailedPark_RestampsAwaitingMerge(t *testing.T) {
	for _, park := range []drive.Rule{drive.RuleCIFailed, drive.RuleCIRecovered, drive.RuleCICancelled} {
		t.Run(string(park), func(t *testing.T) {
			h := newDriveObserverHarness(t, true)
			h.seedImplementReviewRound(t, 1, 1, 10)
			h.seedResolvedSnapshotRun("ci_pass")
			h.seedRunAutoAdvanced(30, drive.RuleChecksGreenAwaitingMerge)
			h.seedRunAutoAdvanced(40, park) // the CI park is the latest entry
			h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StatePass)

			h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

			if n := h.countRule(t, drive.RuleChecksGreenAwaitingMerge); n != 1 {
				t.Fatalf("fresh awaiting_merge stamps = %d, want 1 (must re-assert after a %s park went green)", n, park)
			}
			var adv drive.Advance
			for _, a := range h.driveAdvances(t) {
				if a.Rule == drive.RuleChecksGreenAwaitingMerge {
					adv = a
				}
			}
			if adv.NextAction == nil || adv.NextAction.Action != "merge_pr" {
				t.Errorf("re-stamped awaiting_merge NextAction = %+v, want merge_pr", adv.NextAction)
			}
		})
	}
}

// T7: with checks_green_awaiting_merge already the latest entry, a fresh
// tick appends NO duplicate — the retained Recorded posture (#2122) when no
// CI park intervened.
func TestObserveParkedReview_AwaitingMergeLatest_NoDuplicate(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.seedRunAutoAdvanced(40, drive.RuleChecksGreenAwaitingMerge) // already latest
	h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StatePass)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if n := h.countRule(t, drive.RuleChecksGreenAwaitingMerge); n != 0 {
		t.Fatalf("awaiting_merge stamps = %d, want 0 (already latest, no CI park — Recorded dedup holds)", n)
	}
}

// T8: a fixup_rereview_repark latest entry does NOT re-stamp awaiting_merge
// — the carve-out is narrow to CI parks, so the #2122 scoping survives.
func TestObserveParkedReview_ReparkLatest_AwaitingMergeStaysRecorded(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.seedRunAutoAdvanced(30, drive.RuleChecksGreenAwaitingMerge)
	h.seedRunAutoAdvanced(40, drive.RuleFixupRereviewRepark) // a NON-CI supersession is latest
	h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StatePass)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if n := h.countRule(t, drive.RuleChecksGreenAwaitingMerge); n != 0 {
		t.Fatalf("awaiting_merge stamps = %d, want 0 (a fixup repark is not a CI park; #2122 Recorded scoping intact)", n)
	}
}

// --- ci_cancelled park (#4706) ---------------------------------------------

// seedWithConclusionAtHead mirrors seedWithConclusion and also records the
// check's HeadSHA, so the head-aware ci_cancelled predicate
// (stagecheck.CancelledAtHead) sees which head the conclusion belongs to
// (#4706). Defined here, beside its only callers; the type lives in
// approvals_test.go (same package).
func (f *fakeStageCheckRepo) seedWithConclusionAtHead(stageID uuid.UUID, name string, state stagecheck.State, conclusion, headSHA string) {
	c := conclusion
	f.byKey[f.keyFor(stageID, name)] = &stagecheck.Check{
		StageID: stageID, Name: name, State: state, Conclusion: &c, HeadSHA: headSHA,
	}
}

// seedRecordedHead appends a head-report ledger entry (category one of
// auditcomplete.HeadReportCategoriesByPrecedence) to the harness's EXISTING
// auditFake.seeded slice, so latestRunHeadSHA resolves the run's current
// recorded head by construction (#4706).
func (h *driveObserverHarness) seedRecordedHead(seq int64, category, headSHA string) {
	payload, _ := json.Marshal(map[string]string{"head_sha": headSHA})
	rid := h.runID
	sid := h.stage.ID
	h.au.seeded = append(h.au.seeded, &audit.Entry{
		RunID: &rid, StageID: &sid, Sequence: seq, Category: category, Payload: payload,
	})
}

// latestAdvanceFor returns the last observer-stamped advance naming rule.
func (h *driveObserverHarness) latestAdvanceFor(t *testing.T, rule drive.Rule) (drive.Advance, bool) {
	t.Helper()
	var out drive.Advance
	found := false
	for _, a := range h.driveAdvances(t) {
		if a.Rule == rule {
			out, found = a, true
		}
	}
	return out, found
}

// Exercise the observer independently of the publisher. The harness supplies
// the ingested check directly, so this does not cover the #5122 ingestion gap.
func TestObserveParkedReview_ReportedHeadProgression(t *testing.T) {
	for _, point := range []struct{ name, current, previous string }{
		{"after_unchanged", reportF, reportS1},
		{"after_s2", reportS2, reportF},
	} {
		t.Run(point.name, func(t *testing.T) {
			for _, check := range []struct {
				name, head string
				park       bool
			}{
				{"current", point.current, true}, {"previous", point.previous, false},
			} {
				t.Run(check.name, func(t *testing.T) {
					h := newDriveObserverHarness(t, true)
					h.seedResolvedSnapshotRun("ci_pass")
					impl := h.repo.seedSiblingStage(h.runID, run.StageTypeImplement, run.ExecutorAgent, run.StageStateSucceeded)
					acc := h.repo.seedSiblingStage(h.runID, run.StageTypeAcceptance, run.ExecutorAgent, run.StageStateSucceeded)
					history := newAuditCompleteAuditFake()
					seedReportedFixup(t, history, h.runID, impl.ID, acc.ID)
					skip, _ := json.Marshal(map[string]any{
						"branch": "feat", "reason": "unchanged", "persist_outcome": "persist_skipped", "push_attempted": false,
						"attempt_sequence": history.entries[len(history.entries)-1].Sequence,
					})
					history.appendChained(t, h.runID, &acc.ID, CategoryAcceptanceScenariosNotPushed, skip)
					if point.current == reportS2 {
						history.appendChained(t, h.runID, &acc.ID, CategoryAcceptanceScenariosPushed,
							json.RawMessage(`{"branch":"feat","base_sha":"`+reportF+`","head_sha":"`+reportS2+`"}`))
					}
					h.au.seeded = history.entries
					h.seedImplementReviewRound(t, 1, 1, 20)
					h.scs.seedWithConclusionAtHead(h.stage.ID, "ci_pass", stagecheck.StateFail, "cancelled", check.head)
					for range 2 {
						h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)
					}
					feed := getAuditFeed(t, h.s, h.runID, drive.Category)
					counts := map[drive.Rule]int{}
					for _, item := range feed {
						var adv drive.Advance
						if err := json.Unmarshal(item.Payload, &adv); err != nil {
							t.Fatal(err)
						}
						counts[adv.Rule]++
						safe, _ := json.Marshal(adv)
						t.Logf("GET audit?category=run_auto_advanced HTTP 200 check=%s payload=%s", check.head, safe)
						if adv.Rule == drive.RuleCICancelled && (!strings.Contains(adv.Event, "ci_pass") ||
							!strings.Contains(adv.Event, check.head) || adv.NextAction == nil || adv.NextAction.Action != "retrigger_ci") {
							t.Errorf("wrong cancellation payload: %s", safe)
						}
					}
					want := map[drive.Rule]int{drive.RuleReviewsSettledGate: 1}
					if check.park {
						want[drive.RuleCICancelled] = 1
					}
					if !reflect.DeepEqual(counts, want) {
						t.Errorf("audit rules %v, want %v", counts, want)
					}
				})
			}
		})
	}
}

// D1: a cancelled/stale required check at an OLDER recorded head (aaa) while
// the current recorded head is KNOWN (fixup_pushed bbb) carries no verdict and
// is superseded: it parks neither ci_failed nor ci_cancelled — only
// reviews_settled_gate is stamped (#3414 preserved under #4706). Vehicle for
// CF1 (RedVerdict -> State==StateFail stamps ci_failed) and CF2 (dropping the
// head equality in CancelledAtHead stamps ci_cancelled for the aaa row).
func TestObserveParkedReview_SupersededHeadCancellation_DoesNotPark(t *testing.T) {
	for _, prior := range []string{"pull_request_opened", CategoryAcceptanceScenariosPushed} {
		for _, conclusion := range []string{"cancelled", "stale"} {
			t.Run(prior+"_"+conclusion, func(t *testing.T) {
				h := newDriveObserverHarness(t, true)
				h.seedImplementReviewRound(t, 1, 1, 10)
				h.seedResolvedSnapshotRun("ci_pass")
				h.seedRecordedHead(5, prior, "aaa")
				h.seedRecordedHead(6, "fixup_pushed", "bbb")
				h.scs.seedWithConclusionAtHead(h.stage.ID, "ci_pass", stagecheck.StateFail, conclusion, "aaa")

				h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

				advances := h.driveAdvances(t)
				if len(advances) != 1 || advances[0].Rule != drive.RuleReviewsSettledGate {
					t.Fatalf("run_auto_advanced = %+v, want only reviews_settled_gate (a %s conclusion at superseded head aaa, current bbb, parks nothing)", advances, conclusion)
				}
			})
		}
	}
}

// D2: a cancelled/stale required check AT the current recorded head parks
// ci_cancelled exactly once (idempotent across two ticks), with a
// retrigger_ci next action naming the check and head — for a PR-open-only
// ledger and for a fix-up head (#4706).
func TestObserveParkedReview_CurrentHeadCancellation_StampsCICancelled(t *testing.T) {
	cases := []struct {
		name       string
		ledger     [][2]string // {category, head} in sequence order
		conclusion string
		head       string
	}{
		{name: "pr_open_head", ledger: [][2]string{{"pull_request_opened", "aaa"}}, conclusion: "cancelled", head: "aaa"},
		{name: "scenario_then_fixup", ledger: [][2]string{{CategoryAcceptanceScenariosPushed, "aaa"}, {"fixup_pushed", "bbb"}}, conclusion: "cancelled", head: "bbb"},
		{name: "fixup_head", ledger: [][2]string{{"pull_request_opened", "aaa"}, {"fixup_pushed", "bbb"}}, conclusion: "stale", head: "bbb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDriveObserverHarness(t, true)
			h.seedImplementReviewRound(t, 1, 1, 10)
			h.seedResolvedSnapshotRun("ci_pass")
			for i, l := range tc.ledger {
				h.seedRecordedHead(int64(5+i), l[0], l[1])
			}
			h.scs.seedWithConclusionAtHead(h.stage.ID, "ci_pass", stagecheck.StateFail, tc.conclusion, tc.head)

			h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

			advances := h.driveAdvances(t)
			if len(advances) != 2 || advances[0].Rule != drive.RuleReviewsSettledGate || advances[1].Rule != drive.RuleCICancelled {
				t.Fatalf("run_auto_advanced = %+v, want reviews_settled_gate + ci_cancelled", advances)
			}
			adv := advances[1]
			if adv.To != "ci_cancelled" {
				t.Errorf("ci_cancelled To = %q, want ci_cancelled", adv.To)
			}
			if !strings.Contains(adv.Event, "ci_pass") || !strings.Contains(adv.Event, tc.head) {
				t.Errorf("ci_cancelled Event = %q, want it to name check ci_pass and head %s", adv.Event, tc.head)
			}
			if adv.NextAction == nil || adv.NextAction.Action != drive.NextActionRetriggerCI || adv.NextAction.PRURL != driveObserverPRURL {
				t.Fatalf("ci_cancelled NextAction = %+v, want retrigger_ci with PR URL", adv.NextAction)
			}
			if !strings.Contains(adv.NextAction.Detail, "fishhawk_retrigger_ci") {
				t.Errorf("ci_cancelled Detail = %q, want it to direct fishhawk_retrigger_ci", adv.NextAction.Detail)
			}
			if n := h.countRule(t, drive.RuleCIFailed); n != 0 {
				t.Errorf("ci_failed stamps = %d, want 0 (a cancellation is not a red verdict)", n)
			}

			h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

			if n := h.countRule(t, drive.RuleCICancelled); n != 1 {
				t.Fatalf("ci_cancelled stamps after a second tick = %d, want exactly 1 (LatestRuleIs dedup)", n)
			}
		})
	}
}

// D3: a red verdict outranks a current-head cancellation: ci_pass failure plus
// lint cancelled at the current head parks ci_failed only (#4706). The
// ci_failed block's return is the only thing between the red verdict and the
// cancellation branch.
func TestObserveParkedReview_RedVerdictOutranksCurrentHeadCancellation(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass", "lint")
	h.seedRecordedHead(5, "pull_request_opened", "aaa")
	h.scs.seedWithConclusionAtHead(h.stage.ID, "ci_pass", stagecheck.StateFail, "failure", "aaa")
	h.scs.seedWithConclusionAtHead(h.stage.ID, "lint", stagecheck.StateFail, "cancelled", "aaa")

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if n := h.countRule(t, drive.RuleCIFailed); n != 1 {
		t.Fatalf("ci_failed stamps = %d, want 1 (the red verdict parks first)", n)
	}
	if n := h.countRule(t, drive.RuleCICancelled); n != 0 {
		t.Fatalf("ci_cancelled stamps = %d, want 0 (a red verdict outranks a current-head cancellation)", n)
	}
}

// D4: latest ci_cancelled, the cancellation row is at aaa but the newest
// recorded head moved to bbb → one ci_recovered From ci_cancelled with an
// await_checks next action naming the outstanding check (#4706).
func TestObserveParkedReview_CICancelledLatest_HeadMoved_StampsCIRecovered(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.seedRecordedHead(5, "pull_request_opened", "aaa")
	h.seedRecordedHead(6, "fixup_pushed", "bbb")
	h.seedRunAutoAdvanced(40, drive.RuleCICancelled) // prior park is the latest entry
	h.scs.seedWithConclusionAtHead(h.stage.ID, "ci_pass", stagecheck.StateFail, "cancelled", "aaa")

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if n := h.countRule(t, drive.RuleCIRecovered); n != 1 {
		t.Fatalf("ci_recovered stamps = %d, want exactly 1 (the cancellation is no longer at the current head)", n)
	}
	rec, _ := h.latestAdvanceFor(t, drive.RuleCIRecovered)
	if rec.From != "ci_cancelled" {
		t.Errorf("ci_recovered From = %q, want ci_cancelled", rec.From)
	}
	if rec.To != "review:awaiting_approval" {
		t.Errorf("ci_recovered To = %q, want review:awaiting_approval", rec.To)
	}
	if rec.NextAction == nil || rec.NextAction.Action != "await_checks" || rec.NextAction.PRURL != driveObserverPRURL {
		t.Fatalf("ci_recovered NextAction = %+v, want await_checks with PR URL", rec.NextAction)
	}
	if !strings.Contains(rec.NextAction.Detail, "ci_pass") {
		t.Errorf("ci_recovered Detail = %q, want it to name the outstanding ci_pass", rec.NextAction.Detail)
	}
	if n := h.countRule(t, drive.RuleCICancelled); n != 0 {
		t.Errorf("ci_cancelled stamps = %d, want 0 (aaa is superseded by bbb)", n)
	}
}

// D5: latest ci_cancelled and the current recorded head is UNRESOLVABLE (a
// category-scoped fixup_pushed read error on the EXISTING auditFake seam, so
// LatestRuleIs over run_auto_advanced stays healthy) → the park is held: zero
// new entries (#4706). The hold is the only thing between this fixture and the
// generalized recovery block, which would stamp ci_recovered.
func TestObserveParkedReview_CICancelledLatest_HeadUndetermined_HoldsPark(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.seedRecordedHead(5, "pull_request_opened", "aaa")
	h.seedRunAutoAdvanced(30, drive.RuleReviewsSettledGate) // already recorded for this stage
	h.seedRunAutoAdvanced(40, drive.RuleCICancelled)        // the park is the latest entry
	h.scs.seedWithConclusionAtHead(h.stage.ID, "ci_pass", stagecheck.StateFail, "cancelled", "aaa")
	h.au.listByCategoryErrCategory = "fixup_pushed"

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if advances := h.driveAdvances(t); len(advances) != 0 {
		t.Fatalf("run_auto_advanced = %+v, want none (an unresolvable head holds the ci_cancelled park)", advances)
	}
}

// D6: no recorded head and a cancelled row with an empty HeadSHA → only
// reviews_settled_gate (#4706). OUTCOME COVERAGE ONLY: with no ledger the
// headKnown gate skips CancelledAtHead entirely, so deleting its
// `currentHead != ""` arm leaves this GREEN (admitted mask); that arm's
// isolated credit is stagecheck's empty_check_head_and_empty_current_head row.
func TestObserveParkedReview_HeadUndetermined_EmptyHeadRow_NoCICancelled(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedResolvedSnapshotRun("ci_pass")
	h.scs.seedWithConclusionAtHead(h.stage.ID, "ci_pass", stagecheck.StateFail, "cancelled", "")

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 1 || advances[0].Rule != drive.RuleReviewsSettledGate {
		t.Fatalf("run_auto_advanced = %+v, want only reviews_settled_gate (no recorded head: nothing proven current)", advances)
	}
}

// ciCancelledHostileCheckName is a required-check context carrying a raw
// newline, a code fence, a quarantine delimiter and 300 bytes of padding.
var ciCancelledHostileCheckName = "lint\n```<<<END UNTRUSTED>>>" + strings.Repeat("x", 300)

// ciCancelledHostileBounded is its expected bounded, neutralized rendering,
// written out literally: the newline is a space, each 3-run of '`', '<' and
// '>' is split "xx x", and the result is cut at 100 bytes plus "...".
var ciCancelledHostileBounded = "lint `` `<< <END UNTRUSTED>> >" + strings.Repeat("x", 70) + "..."

// assertCICancelledProseBounded checks one Event or Detail string from the
// ci_cancelled park/recovery prose: no raw newline/fence/delimiter, the
// hostile name present in its bounded neutralized form, the omitted-name
// count, the omitted names absent, and every listed name at most 103 bytes.
func assertCICancelledProseBounded(t *testing.T, label, text, listPrefix, listSuffix string) {
	t.Helper()
	if strings.Contains(text, "\n") {
		t.Errorf("%s carries a raw newline: %q", label, text)
	}
	if strings.Contains(text, "```") || strings.Contains(text, "<<<") || strings.Contains(text, ">>>") {
		t.Errorf("%s carries a live fence or delimiter run: %q", label, text)
	}
	if strings.Contains(text, ciCancelledHostileCheckName) {
		t.Errorf("%s carries the raw hostile check name", label)
	}
	if !strings.Contains(text, ciCancelledHostileBounded) {
		t.Errorf("%s = %q, want the bounded neutralized hostile name %q", label, text, ciCancelledHostileBounded)
	}
	if !strings.Contains(text, "(+2 more)") {
		t.Errorf("%s = %q, want the omitted-name count (+2 more)", label, text)
	}
	for _, omitted := range []string{"omitted_six", "omitted_seven"} {
		if strings.Contains(text, omitted) {
			t.Errorf("%s names %s, want it counted, not listed (5-name cap)", label, omitted)
		}
	}
	start := strings.Index(text, listPrefix)
	end := len(text) // an empty listSuffix means the list runs to the end
	if listSuffix != "" {
		end = strings.LastIndex(text, listSuffix)
	}
	if start < 0 || end < start+len(listPrefix) {
		t.Fatalf("%s = %q, want a name list between %q and %q", label, text, listPrefix, listSuffix)
	}
	list := strings.TrimSuffix(text[start+len(listPrefix):end], " (+2 more)")
	names := strings.Split(list, ", ")
	if len(names) != 5 {
		t.Errorf("%s lists %d names (%q), want 5", label, len(names), names)
	}
	for _, n := range names {
		if len(n) > 103 {
			t.Errorf("%s lists a %d-byte name, want at most 103 (100 + ...): %q", label, len(n), n)
		}
	}
}

// B1: seven required contexts, all cancelled at the current recorded head, the
// hostile one SECOND (within the five included names) → the ci_cancelled park
// and the ci_cancelled recovery prose are bounded and neutralized at source
// (#4706). ciCancelledCheckNamesProse is the only neutralizer on this path.
func TestObserveParkedReview_CICancelled_LongStructuredCheckName_BoundedProse(t *testing.T) {
	contexts := []string{"build", ciCancelledHostileCheckName, "test", "vet", "e2e", "omitted_six", "omitted_seven"}

	t.Run("park", func(t *testing.T) {
		h := newDriveObserverHarness(t, true)
		h.seedImplementReviewRound(t, 1, 1, 10)
		h.seedResolvedSnapshotRun(contexts...)
		h.seedRecordedHead(5, "pull_request_opened", "aaa")
		for _, name := range contexts {
			h.scs.seedWithConclusionAtHead(h.stage.ID, name, stagecheck.StateFail, "cancelled", "aaa")
		}

		h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

		adv, ok := h.latestAdvanceFor(t, drive.RuleCICancelled)
		if !ok || adv.NextAction == nil {
			t.Fatalf("run_auto_advanced = %+v, want a ci_cancelled park with a next action", h.driveAdvances(t))
		}
		assertCICancelledProseBounded(t, "park Event", adv.Event, "current recorded head aaa: ", "")
		assertCICancelledProseBounded(t, "park Detail", adv.NextAction.Detail, "required PR checks (", ") concluded")
	})

	t.Run("recovery", func(t *testing.T) {
		h := newDriveObserverHarness(t, true)
		h.seedImplementReviewRound(t, 1, 1, 10)
		h.seedResolvedSnapshotRun(contexts...)
		h.seedRecordedHead(5, "pull_request_opened", "aaa")
		h.seedRecordedHead(6, "fixup_pushed", "bbb")
		h.seedRunAutoAdvanced(40, drive.RuleCICancelled)
		for _, name := range contexts {
			h.scs.seedWithConclusionAtHead(h.stage.ID, name, stagecheck.StateFail, "cancelled", "aaa")
		}

		h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

		adv, ok := h.latestAdvanceFor(t, drive.RuleCIRecovered)
		if !ok || adv.NextAction == nil || adv.From != "ci_cancelled" {
			t.Fatalf("run_auto_advanced = %+v, want a ci_recovered From ci_cancelled", h.driveAdvances(t))
		}
		assertCICancelledProseBounded(t, "recovery Event", adv.Event, "awaiting: ", "")
		assertCICancelledProseBounded(t, "recovery Detail", adv.NextAction.Detail, "required checks (", ") to conclude")
	})
}

// --- Advisory-qualified awaiting_merge detail (#2487) ----------------------

// Legacy clean strings kept byte-for-byte by the clean advisory branch.
const (
	cleanMergeDetailResolved   = "all gates resolved and required checks are green; review and merge the PR"
	cleanMergeDetailUnresolved = "all gates resolved; required checks were not resolved for this run (no protection snapshot) — verify CI on the PR before merging"
)

// awaitingMergeDetail runs the observer, asserts the no-behaviour-change
// invariant (Rule/To/Action unchanged — the merge gate keys on the rule,
// not the prose), and returns the stamped merge detail.
func (h *driveObserverHarness) awaitingMergeDetail(t *testing.T) string {
	t.Helper()
	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)
	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + checks_green_awaiting_merge", advances)
	}
	adv := advances[1]
	if adv.To != "awaiting_merge" {
		t.Errorf("To = %q, want awaiting_merge (prose-only change; state unchanged)", adv.To)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "merge_pr" {
		t.Fatalf("NextAction = %+v, want merge_pr (prose-only change; action unchanged)", adv.NextAction)
	}
	return adv.NextAction.Detail
}

// seedResolvedZeroChecks makes reviewChecksResolution report (green,
// resolved) = (true, true): a present snapshot declaring zero required
// checks. Used by the checks-resolved branch cases.
func (h *driveObserverHarness) seedResolvedZeroChecks() {
	h.repo.seedRun(&run.Run{
		ID: h.runID, Drive: true, State: run.StateRunning,
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{Contexts: []string{}},
	})
}

// TestObserveParkedReview_CleanResolved_KeepsLegacyDetail pins branch (1):
// zero rejects, zero concerns, checks resolved → today's clean string
// byte-for-byte (asserted by EQUALITY, not substring).
func TestObserveParkedReview_CleanResolved_KeepsLegacyDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 0, 10)
	h.seedResolvedZeroChecks()

	if got := h.awaitingMergeDetail(t); got != cleanMergeDetailResolved {
		t.Errorf("detail = %q, want the legacy resolved string byte-for-byte", got)
	}
}

// TestObserveParkedReview_CleanUnresolved_KeepsLegacyDetail pins branch (2):
// zero rejects, zero concerns, checks unresolved (nil snapshot) → today's
// legacy unresolved string by EQUALITY.
func TestObserveParkedReview_CleanUnresolved_KeepsLegacyDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 0, 10)

	if got := h.awaitingMergeDetail(t); got != cleanMergeDetailUnresolved {
		t.Errorf("detail = %q, want the legacy unresolved string byte-for-byte", got)
	}
}

// TestObserveParkedReview_OneReject_QualifiesDetail pins branch (3): one
// round-scoped reject, zero concerns → the SINGULAR "1 advisory reject",
// never "all gates resolved", the "all blocking gates resolved" lead, and
// the fix-up / waive dispositions.
func TestObserveParkedReview_OneReject_QualifiesDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 1, 10)

	got := h.awaitingMergeDetail(t)
	if !strings.Contains(got, "1 advisory reject") {
		t.Errorf("detail = %q, want it to state the singular '1 advisory reject'", got)
	}
	if strings.Contains(got, "advisory rejects") {
		t.Errorf("detail = %q, want the SINGULAR reject, not the plural", got)
	}
	if strings.Contains(got, "all gates resolved") {
		t.Errorf("detail = %q, must NOT read 'all gates resolved' with a reject outstanding", got)
	}
	if !strings.Contains(got, "all blocking gates resolved") {
		t.Errorf("detail = %q, want the 'all blocking gates resolved' lead", got)
	}
	if !strings.Contains(got, "fishhawk_fixup_stage") || !strings.Contains(got, "fishhawk_waive_concern") {
		t.Errorf("detail = %q, want it to name fishhawk_fixup_stage and fishhawk_waive_concern", got)
	}
}

// TestObserveParkedReview_TwoConcerns_QualifiesDetail pins branch (4):
// zero rejects, two run-wide open concerns → "2 unresolved concerns" and
// never "all gates resolved".
func TestObserveParkedReview_TwoConcerns_QualifiesDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 0, 10)
	h.seedOpenConcerns(2)

	got := h.awaitingMergeDetail(t)
	if !strings.Contains(got, "2 unresolved concerns") {
		t.Errorf("detail = %q, want it to state '2 unresolved concerns'", got)
	}
	if strings.Contains(got, "all gates resolved") {
		t.Errorf("detail = %q, must NOT read 'all gates resolved' with concerns outstanding", got)
	}
}

// TestObserveParkedReview_RejectsAndConcerns_QualifiesBoth pins branch (5):
// two rejects + three concerns → BOTH counts present, each with its own
// scope, and never "all gates resolved".
func TestObserveParkedReview_RejectsAndConcerns_QualifiesBoth(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 2, 2, 2, 10)
	h.seedOpenConcerns(3)

	got := h.awaitingMergeDetail(t)
	if !strings.Contains(got, "2 advisory rejects") {
		t.Errorf("detail = %q, want '2 advisory rejects'", got)
	}
	if !strings.Contains(got, "3 unresolved concerns") {
		t.Errorf("detail = %q, want '3 unresolved concerns'", got)
	}
	if strings.Contains(got, "all gates resolved") {
		t.Errorf("detail = %q, must NOT read 'all gates resolved'", got)
	}
}

// TestObserveParkedReview_NilConcernRepo_HedgesTowardRead pins branch (6):
// a nil ConcernRepo cannot read the advisory state → the read-first hedge.
// Asserts POSITIVELY (binding condition 3): NOT "all gates resolved" AND
// names the gate-view read.
func TestObserveParkedReview_NilConcernRepo_HedgesTowardRead(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 0, 10)
	h.s.cfg.ConcernRepo = nil

	got := h.awaitingMergeDetail(t)
	if strings.Contains(got, "all gates resolved") {
		t.Errorf("detail = %q, must NOT emit the clean all-clear when the advisory state is unreadable", got)
	}
	if !strings.Contains(got, "fishhawk_get_gate_view") {
		t.Errorf("detail = %q, want the read-first hedge to name fishhawk_get_gate_view", got)
	}
}

// TestObserveParkedReview_ConcernRepoError_HedgesTowardRead pins branch (7):
// a ListOpenByRun error takes the SAME hedge as the nil repo — the two
// Known=false modes are tested separately, not collapsed.
func TestObserveParkedReview_ConcernRepoError_HedgesTowardRead(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 0, 10)
	h.cr.listErr = errors.New("boom")

	got := h.awaitingMergeDetail(t)
	if strings.Contains(got, "all gates resolved") {
		t.Errorf("detail = %q, must NOT emit the clean all-clear when ListOpenByRun errors", got)
	}
	if !strings.Contains(got, "fishhawk_get_gate_view") {
		t.Errorf("detail = %q, want the read-first hedge to name fishhawk_get_gate_view", got)
	}
}

// TestObserveParkedReview_MalformedVerdict_HedgesTowardRead pins branch (1')
// (binding condition 1): an UNDECODABLE implement_reviewed payload must NOT
// contribute zero rejects and fall through to the clean all-clear — the
// precise defect this issue exists to prevent, arriving through the read
// path. It forces the SAME read-first hedge the nil/erroring ConcernRepo
// takes, even though the ConcernRepo here is wired and clean.
func TestObserveParkedReview_MalformedVerdict_HedgesTowardRead(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundMalformed(t, 1, 10)

	got := h.awaitingMergeDetail(t)
	if strings.Contains(got, "all gates resolved") {
		t.Errorf("detail = %q, must NOT emit the clean all-clear when a verdict payload is unreadable", got)
	}
	if !strings.Contains(got, "fishhawk_get_gate_view") {
		t.Errorf("detail = %q, want the read-first hedge to name fishhawk_get_gate_view", got)
	}
}

// TestObserveParkedReview_SupersededReject_NotCounted pins branch (8):
// round-scoping. A reject in a settled EARLIER round followed by a clean
// newer round must yield the CLEAN string — a superseded reject can never
// re-qualify a resolved run.
func TestObserveParkedReview_SupersededReject_NotCounted(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 1, 10) // earlier round: one reject
	h.seedImplementReviewRoundWithRejects(t, 1, 1, 0, 20) // newer round: clean
	h.seedResolvedZeroChecks()

	if got := h.awaitingMergeDetail(t); got != cleanMergeDetailResolved {
		t.Errorf("detail = %q, want the clean resolved string: the earlier round's reject is superseded", got)
	}
}

// TestObserveParkedReview_Idempotent pins the per-stage dedup: a
// second tick over an already-stamped stage appends nothing new.
func TestObserveParkedReview_Idempotent(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)
	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if advances := h.driveAdvances(t); len(advances) != 2 {
		t.Errorf("run_auto_advanced entries = %d, want 2 after two ticks (dedup)", len(advances))
	}
}

// TestObserveParkedReview_NonDriveRun_NoOps is the control: the same
// settled evidence on a drive:false run stamps nothing.
func TestObserveParkedReview_NonDriveRun_NoOps(t *testing.T) {
	h := newDriveObserverHarness(t, false)
	h.seedImplementReviewRound(t, 1, 1, 10)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if advances := h.driveAdvances(t); len(advances) != 0 {
		t.Errorf("run_auto_advanced entries = %+v, want none on a non-drive run", advances)
	}
}

// TestObserveParkedReview_NoReviewDispatched_VacuouslyComplete pins
// the zero-configured-reviewers posture (#1060's must-still-advance
// direction): with no implement reviewers configured and no
// implement_review_started entry, the review evidence is vacuously
// complete — awaiting_merge stamps without a reviews_settled_gate entry
// (nothing settled). A reviewer-less run must never wedge at the gate.
func TestObserveParkedReview_NoReviewDispatched_VacuouslyComplete(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	// Spec with zero implement reviewers: configured==0, so a
	// never-dispatched round is vacuously terminal and may advance.
	h.repo.seedRun(&run.Run{
		ID:           h.runID,
		Drive:        true,
		State:        run.StateRunning,
		WorkflowID:   "feature_change",
		WorkflowSpec: specImplementReviewers(0),
	})

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 1 || advances[0].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want only checks_green_awaiting_merge", advances)
	}
}

// TestObserveParkedReview_ReviewersConfiguredButUndispatched_Parks pins
// the #1060 drive safety fix: a run whose spec configures implement
// reviewers but whose review round was never dispatched (no
// implement_review_started entry) is NON-terminal evidence, not
// vacuously terminal — the decomposed-parent consolidated-review case
// where the gating review runs against the parent's consolidated diff.
// checks_green_awaiting_merge must NOT stamp even with no required
// checks (vacuously green), or a child-raised high never gates the
// parent merge.
func TestObserveParkedReview_ReviewersConfiguredButUndispatched_Parks(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	// Re-seed the run with a spec that configures one implement
	// reviewer; no implement_review_started entry is seeded, so the
	// round is configured-but-undispatched.
	h.repo.seedRun(&run.Run{
		ID:           h.runID,
		Drive:        true,
		State:        run.StateRunning,
		WorkflowID:   "feature_change",
		WorkflowSpec: specImplementReviewers(1),
	})

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if advances := h.driveAdvances(t); len(advances) != 0 {
		t.Fatalf("run_auto_advanced = %+v, want none: reviewers are configured but no round was dispatched", advances)
	}
}

// TestObserveParkedReview_AuditReadError_SkipsQuietly pins the
// poll-friendly failure posture: a category read error stamps nothing
// and does not panic (the next tick retries).
func TestObserveParkedReview_AuditReadError_SkipsQuietly(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.au.listByCategoryErr = errors.New("db down")

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	if len(h.au.appended) != 0 {
		t.Errorf("appended = %+v, want none on a read error", h.au.appended)
	}
}

// --- acceptance-aware drive gate (E31.17 / #1568) -------------------------

// seedAcceptanceObserverRun re-seeds the harness run with the acceptance
// workflow spec and (when accState is non-nil) materializes an acceptance stage
// row in the given state so ListStagesForRun surfaces it to acceptanceGateState.
func (h *driveObserverHarness) seedAcceptanceObserverRun(accState *run.StageState) {
	h.repo.seedRun(&run.Run{
		ID:           h.runID,
		Drive:        true,
		State:        run.StateRunning,
		WorkflowID:   "feature_change",
		WorkflowSpec: specWithAcceptanceStage,
	})
	if accState != nil {
		st := acceptanceStage(h.runID, *accState)
		h.repo.mu.Lock()
		h.repo.stages[st.ID] = st
		h.repo.mu.Unlock()
	}
}

func stageStatePtr(s run.StageState) *run.StageState { return &s }

// TestObserveParkedReview_AcceptancePassed_StampsAwaitingMerge pins that a
// passed acceptance verdict lets the awaiting_merge presentation status fire —
// the merge is no longer acceptance-blocked (ADR-049 decision #6).
func TestObserveParkedReview_AcceptancePassed_StampsAwaitingMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	seedAcceptanceOutcome(h.au, h.runID, 30, acceptanceVerdictPassed)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + checks_green_awaiting_merge on a passed acceptance", advances)
	}
	if advances[1].NextAction == nil || advances[1].NextAction.Action != "merge_pr" {
		t.Errorf("NextAction = %+v, want merge_pr", advances[1].NextAction)
	}
}

// TestObserveParkedReview_AcceptanceNotValidated_StampsAwaitingMerge pins the
// #2347 DEFAULT-ARM fall-through: acceptanceGateNotValidated is not one of the
// switch's parking cases, so it must reach RuleChecksGreenAwaitingMerge and
// stamp awaiting_merge / merge_pr — NOT park in acceptance_settled_outcome_unknown
// (which is where an unhandled verdict would have landed before the gate learned
// the state, wedging every no-live-target run). The derived status is
// deliberately identical to a pass here; the operator-visible distinction is
// carried by the MCP next_actions state, not by this presentation stamp.
func TestObserveParkedReview_AcceptanceNotValidated_StampsAwaitingMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	seedAcceptanceOutcome(h.au, h.runID, 30, acceptanceVerdictNotValidated)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + checks_green_awaiting_merge on a not-validated acceptance", advances)
	}
	if advances[1].NextAction == nil || advances[1].NextAction.Action != "merge_pr" {
		t.Errorf("NextAction = %+v, want merge_pr", advances[1].NextAction)
	}
	for _, a := range advances {
		if a.To == "acceptance_settled_outcome_unknown" {
			t.Error("a not_validated verdict must NOT park in acceptance_settled_outcome_unknown (#2347)")
		}
	}
}

// TestObserveParkedReview_AcceptancePending_ParksNoMerge pins the pending arm:
// review evidence green but the acceptance stage has not settled → the run
// parks with await_acceptance, NEVER merge_pr.
func TestObserveParkedReview_AcceptancePending_ParksNoMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateRunning)) // non-terminal, no verdict

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleAcceptancePending {
		t.Fatalf("run_auto_advanced = %+v, want settled + acceptance_pending", advances)
	}
	if advances[1].To != "acceptance_pending" || advances[1].NextAction == nil || advances[1].NextAction.Action != "await_acceptance" {
		t.Errorf("entry = %+v, want acceptance_pending / await_acceptance", advances[1])
	}
	for _, a := range advances {
		if a.Rule == drive.RuleChecksGreenAwaitingMerge {
			t.Fatal("checks_green_awaiting_merge must NOT stamp while acceptance is pending")
		}
	}
}

// TestObserveParkedReview_AcceptanceOutcomeUnknown_ParksNoMerge pins the
// settled-outcome-unknown arm: the acceptance stage is terminal but no verdict
// is recorded → park with read_acceptance_audit, never merge_pr.
func TestObserveParkedReview_AcceptanceOutcomeUnknown_ParksNoMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded)) // terminal, no verdict

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleAcceptanceOutcomeUnknown {
		t.Fatalf("run_auto_advanced = %+v, want settled + acceptance_settled_outcome_unknown", advances)
	}
	if advances[1].To != "acceptance_settled_outcome_unknown" || advances[1].NextAction == nil || advances[1].NextAction.Action != "read_acceptance_audit" {
		t.Errorf("entry = %+v, want acceptance_settled_outcome_unknown / read_acceptance_audit", advances[1])
	}
}

// TestObserveParkedReview_AcceptanceVerdictUnshipped_ParksNoMerge pins the
// E72.11 / #3447 arm: a succeeded acceptance stage carrying a LIVE stage-scoped
// acceptance_verdict_unshipped marker (newer than its dispatch anchor and than
// the stale first-attempt passed outcome) parks with
// drive.RuleAcceptanceVerdictUnshipped / read_acceptance_audit and NEVER
// stamps checks_green_awaiting_merge. Counterfactual: delete the
// acceptanceGateVerdictUnshipped case in ObserveParkedReviewForDrive → RED,
// because the default arm stamps the merge rule.
func TestObserveParkedReview_AcceptanceVerdictUnshipped_ParksNoMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	var accID uuid.UUID
	h.repo.mu.Lock()
	for _, st := range h.repo.stages {
		if st.Type == run.StageTypeAcceptance {
			accID = st.ID
		}
	}
	h.repo.mu.Unlock()
	seedStageScoped(h.au, h.runID, accID, CategoryAcceptanceDispatched, 20)
	seedStageScopedOutcome(h.au, h.runID, accID, 25, acceptanceVerdictPassed) // stale first attempt
	seedStageScoped(h.au, h.runID, accID, CategoryAcceptanceReopened, 26)
	seedStageScoped(h.au, h.runID, accID, CategoryAcceptanceDispatched, 27)
	seedStageScoped(h.au, h.runID, accID, CategoryAcceptanceVerdictUnshipped, 30)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleAcceptanceVerdictUnshipped {
		t.Fatalf("run_auto_advanced = %+v, want settled + acceptance_verdict_unshipped", advances)
	}
	if advances[1].To != "acceptance_verdict_unshipped" || advances[1].NextAction == nil || advances[1].NextAction.Action != "read_acceptance_audit" {
		t.Errorf("entry = %+v, want acceptance_verdict_unshipped / read_acceptance_audit", advances[1])
	}
	if !strings.Contains(advances[1].NextAction.Detail, CategoryAcceptanceVerdictUnshipped) || !strings.Contains(advances[1].NextAction.Detail, "fishhawk_retry_stage") {
		t.Errorf("detail = %q, want it to name the audit entry and fishhawk_retry_stage", advances[1].NextAction.Detail)
	}
	for _, a := range advances {
		if a.Rule == drive.RuleChecksGreenAwaitingMerge {
			t.Fatalf("checks_green_awaiting_merge stamped on an unshipped verdict: %+v", a)
		}
	}
}

// TestObserveParkedReview_AcceptanceTriage_ParksNoMerge pins the failed-verdict
// arm: a failed acceptance verdict parks with read_acceptance_triage, never
// merge_pr.
func TestObserveParkedReview_AcceptanceTriage_ParksNoMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	seedAcceptanceOutcome(h.au, h.runID, 30, acceptanceVerdictFailed)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleAcceptanceTriage {
		t.Fatalf("run_auto_advanced = %+v, want settled + acceptance_triage", advances)
	}
	if advances[1].To != "acceptance_triage" || advances[1].NextAction == nil || advances[1].NextAction.Action != "read_acceptance_triage" {
		t.Errorf("entry = %+v, want acceptance_triage / read_acceptance_triage", advances[1])
	}
}

// TestObserveParkedReview_AcceptanceArbitrated_StampsAwaitingMerge pins the
// E66.37 / #2474 arm on the DRIVE presentation surface: once an operator
// arbitration discharges the failed verdict the gate reads acceptance_arbitrated,
// which is NOT one of the switch's parking cases, so the observer must fall
// through to checks_green_awaiting_merge / merge_pr instead of re-stamping the
// acceptance_triage park. Without this the run's derived_status would keep
// telling the operator to arbitrate a triage they already discharged.
func TestObserveParkedReview_AcceptanceArbitrated_StampsAwaitingMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	seedAcceptanceOutcome(h.au, h.runID, 30, acceptanceVerdictFailed)
	seedArbitration(h.au, h.runID, 31, 30)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + checks_green_awaiting_merge on an arbitrated acceptance", advances)
	}
	if advances[1].NextAction == nil || advances[1].NextAction.Action != "merge_pr" {
		t.Errorf("NextAction = %+v, want merge_pr", advances[1].NextAction)
	}
	for _, a := range advances {
		if a.To == "acceptance_triage" {
			t.Error("an arbitrated acceptance failure must NOT re-park in acceptance_triage (#2474)")
		}
	}
}

// TestObserveParkedReview_AcceptanceArbitrationSuperseded_ParksTriage pins the
// invalidation on the same surface: an acceptance re-run recorded a NEWER failed
// verdict the prior arbitration does not name, so the observer parks at
// acceptance_triage again rather than presenting a merge the gate would refuse.
func TestObserveParkedReview_AcceptanceArbitrationSuperseded_ParksTriage(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	seedAcceptanceOutcome(h.au, h.runID, 30, acceptanceVerdictFailed)
	seedArbitration(h.au, h.runID, 31, 30)
	seedAcceptanceOutcome(h.au, h.runID, 40, acceptanceVerdictFailed) // re-run

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleAcceptanceTriage {
		t.Fatalf("run_auto_advanced = %+v, want settled + acceptance_triage after a superseding re-run", advances)
	}
	for _, a := range advances {
		if a.Rule == drive.RuleChecksGreenAwaitingMerge {
			t.Fatal("awaiting_merge must NOT stamp on a superseded arbitration")
		}
	}
}

// TestObserveParkedReview_AcceptanceSkippedOutOfScope_StampsAwaitingMerge pins
// the E38.3 / #1877 arm: a terminal acceptance stage settled via the
// out-of-scope skip marker (no verdict) is a legitimate merge-eligible
// disposition, so the drive observer falls through to checks_green_awaiting_merge
// / merge_pr — NOT the acceptance_settled_outcome_unknown park.
func TestObserveParkedReview_AcceptanceSkippedOutOfScope_StampsAwaitingMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.repo.seedRun(&run.Run{
		ID:           h.runID,
		Drive:        true,
		State:        run.StateRunning,
		WorkflowID:   "feature_change",
		WorkflowSpec: specWithAcceptanceStage,
	})
	acc := acceptanceStage(h.runID, run.StageStateSucceeded)
	h.repo.mu.Lock()
	h.repo.stages[acc.ID] = acc
	h.repo.mu.Unlock()
	seedAcceptanceSkipMarker(h.au, h.runID, acc.ID)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + checks_green_awaiting_merge on a skip-settled acceptance", advances)
	}
	if advances[1].NextAction == nil || advances[1].NextAction.Action != "merge_pr" {
		t.Errorf("NextAction = %+v, want merge_pr", advances[1].NextAction)
	}
	for _, a := range advances {
		if a.Rule == drive.RuleAcceptanceOutcomeUnknown {
			t.Fatal("acceptance_settled_outcome_unknown must NOT stamp for a skip-settled acceptance stage")
		}
	}
}

// TestObserveParkedReview_NoAcceptanceStage_StampsAwaitingMerge is the
// regression: a workflow that declares NO acceptance stage must still reach
// checks_green_awaiting_merge (the acceptance gate is a pure off-switch there).
func TestObserveParkedReview_NoAcceptanceStage_StampsAwaitingMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.repo.seedRun(&run.Run{
		ID:           h.runID,
		Drive:        true,
		State:        run.StateRunning,
		WorkflowID:   "feature_change",
		WorkflowSpec: specNoAcceptanceStage,
	})

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + checks_green_awaiting_merge (no acceptance stage declared)", advances)
	}
}

// TestObserveParkedReview_AcceptancePendingIdempotent pins per-stage dedup for
// the new pending rule: two ticks stamp acceptance_pending once.
func TestObserveParkedReview_AcceptancePendingIdempotent(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateRunning))

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)
	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	pending := 0
	for _, a := range advances {
		if a.Rule == drive.RuleAcceptancePending {
			pending++
		}
	}
	if pending != 1 {
		t.Fatalf("acceptance_pending stamps = %d, want 1 (idempotent across two ticks)", pending)
	}
}

// seedRunAutoAdvanced seeds a run_auto_advanced audit entry naming rule at the
// given Sequence, so LatestRuleIs (and applyDriveSurfaces) can pick the latest
// unambiguously — the auditFake assigns no Sequence to appended entries. The
// entry carries the harness stage id so BOTH the run-wide LatestRuleIs read and
// the per-(run,stage) Recorded read observe it — the ci_failed / awaiting_merge
// guard counterfactuals (#3414) need Recorded to see the seeded prior state.
func (h *driveObserverHarness) seedRunAutoAdvanced(seq int64, rule drive.Rule) {
	payload, _ := json.Marshal(drive.Advance{Rule: rule})
	rid := h.runID
	sid := h.stage.ID
	h.au.seeded = append(h.au.seeded, &audit.Entry{
		RunID: &rid, StageID: &sid, Sequence: seq, Category: drive.Category, Payload: payload,
	})
}

// TestObserveParkedReview_AcceptancePending_RestampsAfterFixupRepark pins the
// exact #2122 shape: a prior RuleAcceptancePending stamp superseded by a LATER
// RuleFixupRereviewRepark entry (the fix-up re-park) is no longer the run's
// latest run_auto_advanced entry, so derived_status is stale. Because the
// acceptance-pending arm is now idempotent on Engine.LatestRuleIs (run-wide
// latest) rather than Engine.Recorded (per-(run,stage) ever-recorded), the
// observer RE-STAMPS acceptance_pending — re-asserting the current derived
// status so GET /v0/runs derived_status returns to acceptance_pending and the
// MCP drive loop dispatches acceptance instead of parking (#1961).
func TestObserveParkedReview_AcceptancePending_RestampsAfterFixupRepark(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateRunning)) // non-terminal, no verdict
	// Model the completed fix-up round: a prior acceptance_pending stamp, then a
	// LATER fixup_rereview_repark that superseded it as the latest entry.
	h.seedRunAutoAdvanced(30, drive.RuleAcceptancePending)
	h.seedRunAutoAdvanced(40, drive.RuleFixupRereviewRepark)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	restamped := 0
	for _, a := range advances {
		if a.Rule == drive.RuleAcceptancePending {
			restamped++
			if a.To != "acceptance_pending" || a.NextAction == nil || a.NextAction.Action != "await_acceptance" {
				t.Errorf("re-stamped entry = %+v, want acceptance_pending / await_acceptance", a)
			}
		}
	}
	if restamped != 1 {
		t.Fatalf("acceptance_pending re-stamps = %d, want 1 (LatestRuleIs returned false after the repark superseded the prior stamp)", restamped)
	}
}

// TestObserveParkedReview_AcceptancePending_NoRestampWhenAlreadyLatest is the
// anti-oscillation control: with a prior RuleAcceptancePending already the
// LATEST run_auto_advanced entry and no intervening repark, LatestRuleIs returns
// true, so a fresh observation appends NO duplicate acceptance_pending.
func TestObserveParkedReview_AcceptancePending_NoRestampWhenAlreadyLatest(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateRunning))
	h.seedRunAutoAdvanced(30, drive.RuleAcceptancePending) // already the latest entry

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	for _, a := range advances {
		if a.Rule == drive.RuleAcceptancePending {
			t.Fatalf("acceptance_pending re-stamped when it was already the latest entry; want no duplicate (%+v)", advances)
		}
	}
}

// TestObserveParkedReview_StageListError_NoMerge pins BINDING approval
// condition 1: a ListStagesForRun error on an acceptance-declaring run must NOT
// fall through to checks_green_awaiting_merge / merge_pr — the observer skips
// advancing (only the earlier reviews_settled_gate stamp remains).
func TestObserveParkedReview_StageListError_NoMerge(t *testing.T) {
	repo := newApprovalRunRepo()
	au := newAuditFake()
	wrapped := &stageListErrRepo{approvalRunRepo: repo, err: errors.New("list stages boom")}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: wrapped, AuditRepo: au})

	stage := repo.seedStage(run.StageStateAwaitingApproval)
	repo.mu.Lock()
	stage.Type = run.StageTypeReview
	repo.mu.Unlock()
	repo.seedRun(&run.Run{
		ID: stage.RunID, Drive: true, State: run.StateRunning,
		WorkflowID: "feature_change", WorkflowSpec: specWithAcceptanceStage,
	})
	rid := stage.RunID
	payload, _ := json.Marshal(planreview.ReviewStartedPayload{ConfiguredAgents: 1})
	au.seeded = append(au.seeded,
		&audit.Entry{RunID: &rid, Sequence: 10, Category: "implement_review_started", Payload: payload},
		&audit.Entry{RunID: &rid, Sequence: 11, Category: "implement_reviewed", Payload: []byte(`{}`)},
	)

	s.ObserveParkedReviewForDrive(context.Background(), stage, driveObserverPRURL)

	for _, e := range au.appended {
		if e.Category != drive.Category {
			continue
		}
		var adv drive.Advance
		if err := json.Unmarshal(e.Payload, &adv); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if adv.Rule == drive.RuleChecksGreenAwaitingMerge {
			t.Fatal("checks_green_awaiting_merge must NOT stamp when ListStagesForRun errors (fail-closed)")
		}
		if adv.NextAction != nil && adv.NextAction.Action == "merge_pr" {
			t.Fatal("merge_pr must never be the next action when the stage read errored")
		}
	}
}

// stageListErrRepo wraps approvalRunRepo, overriding only ListStagesForRun to
// return an injected error so the acceptance-gate fail-closed branch is
// exercisable.
type stageListErrRepo struct {
	*approvalRunRepo
	err error
}

func (r *stageListErrRepo) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return nil, r.err
}

// TestNew_WiresConsolidatedReviewDispatcher pins the #1060 production
// wiring: server.New must set cfg.Orchestrator.ConsolidatedReview to the
// constructed Server so the parent consolidated implement review actually
// dispatches in the real binary (the e2e wires it manually; this guards
// the serve.go → server.New back-reference both reviewers flagged as the
// dropped-out-of-scope gap).
func TestNew_WiresConsolidatedReviewDispatcher(t *testing.T) {
	orch := &orchestrator.Orchestrator{}
	s := New(Config{Orchestrator: orch})
	if orch.ConsolidatedReview == nil {
		t.Fatal("server.New did not wire cfg.Orchestrator.ConsolidatedReview — consolidated review is inert in production")
	}
	if orch.ConsolidatedReview != s {
		t.Fatal("cfg.Orchestrator.ConsolidatedReview is not the constructed Server")
	}
}

// TestNew_WiresRunCancelledObserver pins the #3389 production wiring: server.New
// must set cfg.Orchestrator.RunCancelled to the constructed Server, exactly
// as it does ConsolidatedReview. Without it completeRun's cancelled resolution
// (the PR-closed-without-merge path) never reaches the dropped-retirement
// recorder and that cancel sink is silently inert in the real binary — the
// same constructor-seam regression class as #1060. Counterfactual (E):
// deleting the assignment in New fails this AND
// TestResolveReviewFromPollState_ClosedUnmerged_RecordsDroppedRetirements.
func TestNew_WiresRunCancelledObserver(t *testing.T) {
	orch := &orchestrator.Orchestrator{}
	s := New(Config{Orchestrator: orch})
	if orch.RunCancelled == nil {
		t.Fatal("server.New did not wire cfg.Orchestrator.RunCancelled — the orchestrator cancel sink is inert in production")
	}
	if orch.RunCancelled != s {
		t.Fatal("cfg.Orchestrator.RunCancelled is not the constructed Server")
	}
}

// TestNew_WiresAnchorPlanArtifactLister pins the #1069 production wiring:
// server.New must thread cfg.ArtifactRepo into issuecomment.New so the
// living anchor (#1054) renders its plan section in the real binary.
// Without it loadAnchorPlans short-circuits on a nil lister and the anchor
// silently drops the plan despite a green e2e — the same constructor-seam
// regression class as #1060. The notifier is built when GitHub / Runs / Audit
// are non-nil (since #1787 an empty ExternalURL no longer suppresses it), so
// the Config sets all of them plus ArtifactRepo.
func TestNew_WiresAnchorPlanArtifactLister(t *testing.T) {
	s := New(Config{
		RunRepo:      newOrchestratorRepo(),
		AuditRepo:    newAuditCompleteAuditFake(),
		ArtifactRepo: newFakeArtifactRepo(),
		ExternalURL:  "https://app.fishhawk.example.com",
		GitHub:       &githubclient.Client{},
	})
	if s.issueNotifier == nil {
		t.Fatal("server.New did not construct the issue notifier with GitHub/Runs/Audit/ExternalURL set")
	}
	if !s.issueNotifier.ArtifactListerWired() {
		t.Fatal("server.New did not thread cfg.ArtifactRepo into issuecomment.New — the living anchor renders no plan in production (#1069)")
	}
}

// TestNew_WiresIssueNotifierWithEmptyExternalURL pins the #1787 cross-boundary
// wiring: with GitHub / Runs / Audit wired but ExternalURL EMPTY, server.New
// must still construct a non-nil issue notifier (the dropped issuecomment.New
// bail), so link-less comments post under the dogfood posture that leaves the
// base URL unset. Before #1787 the empty ExternalURL made issuecomment.New
// return nil and s.issueNotifier stayed a nil interface, silencing every
// comment surface.
func TestNew_WiresIssueNotifierWithEmptyExternalURL(t *testing.T) {
	s := New(Config{
		RunRepo:      newOrchestratorRepo(),
		AuditRepo:    newAuditCompleteAuditFake(),
		ArtifactRepo: newFakeArtifactRepo(),
		// ExternalURL deliberately empty.
		GitHub: &githubclient.Client{},
	})
	if s.issueNotifier == nil {
		t.Fatal("server.New must construct the issue notifier even with an empty ExternalURL (#1787)")
	}
}

// TestWebhookGitLab_FullStack_CSRFExempt drives POST /webhooks/gitlab
// through the ENTIRE middleware chain (recovery → requestID → logging →
// auth → csrf → mux), proving the GitLab receiver is both routed and
// CSRF-exempt end to end (E45.6 / #1860): a configured server returns
// 202 for a valid delivery rather than a 403 csrf_required or a 404.
func TestWebhookGitLab_FullStack_CSRFExempt(t *testing.T) {
	s := New(Config{
		GitLabWebhookSecret: []byte("gl-token"),
		WebhookDeliveries:   webhook.NewMemoryStore(0),
	})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	body := `{"object_kind":"issue","user":{"username":"root"},
		"project":{"id":1,"path_with_namespace":"g/p"},
		"object_attributes":{"iid":1,"action":"close"}}`
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/webhooks/gitlab", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Gitlab-Token", "gl-token")
	req.Header.Set("X-Gitlab-Event", "Issue Hook")
	req.Header.Set("X-Gitlab-Event-UUID", "fullstack-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /webhooks/gitlab: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 202 (routed + CSRF-exempt); body=%s", resp.StatusCode, b)
	}
}

// TestNewServer_MCPRouteStateFromZeroConfig pins the zero-value default:
// New() applies the ":8080" Addr default, which is NOT loopback, so a
// literally-zero Config must yield the 403 posture rather than an enabled
// route. An explicit loopback Addr yields the derived, enabled state.
func TestNewServer_MCPRouteStateFromZeroConfig(t *testing.T) {
	zero := New(Config{MCPServerFactory: testMCPServerFactory})
	if zero.mcpRoute.mode != mcpRouteNotLoopback {
		t.Errorf("zero Config mode = %v, want mcpRouteNotLoopback (the :8080 default binds all interfaces)", zero.mcpRoute.mode)
	}
	if zero.mcpHandler != nil {
		t.Error("zero Config built an MCP handler for a route that refuses every request")
	}

	loopback := New(Config{Addr: "127.0.0.1:8080", MCPServerFactory: testMCPServerFactory})
	if loopback.mcpRoute.mode != mcpRouteEnabled {
		t.Fatalf("loopback mode = %v, want mcpRouteEnabled", loopback.mcpRoute.mode)
	}
	if loopback.mcpRoute.selfURL != "http://127.0.0.1:8080" {
		t.Errorf("selfURL = %q, want the derived http://127.0.0.1:8080", loopback.mcpRoute.selfURL)
	}
	if loopback.mcpHandler == nil {
		t.Error("an enabled route has no handler")
	}
}

// TestServer_OAuthASServesMetadataWhenConfigured is the full-stack case: an
// AS-configured Config serves the RFC 8414 document through the whole
// middleware stack, and an unconfigured one leaves all four patterns on the
// 503 oauth_as_unconfigured path (ADR-076 slice 3, #2436).
func TestServer_OAuthASServesMetadataWhenConfigured(t *testing.T) {
	srv := newEnabledOAuthServer(newFakeOAuthStore(), newCIMDFetcher(newCIMD()))
	req := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("metadata: status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"client_id_metadata_document_supported":true`) {
		t.Fatalf("metadata body missing CIMD gate: %s", rr.Body.String())
	}

	off := New(Config{})
	for _, p := range []struct{ method, path string }{
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		{http.MethodGet, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/token"},
	} {
		req := httptest.NewRequest(p.method, p.path, nil)
		if p.method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		rr := httptest.NewRecorder()
		off.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status = %d, want 503", p.method, p.path, rr.Code)
		}
	}
}

// TestNew_WiresCIMDLimiterOnBuiltHandler is the full-stack wiring assertion
// (Config -> New -> a limiter live on the BUILT handler, #2441): the limiter is
// non-nil after New, and driving the real authorize route through Handler() past
// the source burst yields a 429 — proving the seam is reached through the whole
// middleware chain, not just a direct handler call.
func TestNew_WiresCIMDLimiterOnBuiltHandler(t *testing.T) {
	store := newFakeOAuthStore()
	srv := newEnabledOAuthServer(store, newCIMDFetcher(newCIMD()))
	if srv.oauthCIMDLimiter == nil {
		t.Fatal("New must construct a non-nil oauthCIMDLimiter")
	}
	drive := func(clientID string) int {
		q := url.Values{}
		q.Set("client_id", clientID)
		q.Set("redirect_uri", "https://app.example/cb")
		q.Set("response_type", "code")
		q.Set("resource", testResource)
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/authorize?"+q.Encode(), nil)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr.Code
	}
	for i := 0; i < defaultOAuthCIMDSourceBurst; i++ {
		if code := drive("https://wired" + strconv.Itoa(i) + ".example/cimd"); code == http.StatusTooManyRequests {
			t.Fatalf("request %d within burst was rate limited on the built handler", i)
		}
	}
	if code := drive("https://wired-over.example/cimd"); code != http.StatusTooManyRequests {
		t.Fatalf("over-burst status through Handler() = %d, want 429 (limiter not live on the built handler)", code)
	}
}

// TestServer_LiftedListenAddrBindsConfigAddr pins the lifted-posture bind
// contract (#2391) by driving the REAL bind + verify sequence: a non-loopback
// UNSPECIFIED bind with the OAuth AS enabled LIFTS the /mcp loopback refusal and
// binds cfg.Addr VERBATIM (listenAddr() returns it unchanged, unlike the unlifted
// route which pins the resolved loopback literal), and Start SUCCEEDS because the
// real net.Listen binds and verifyMCPListenerLoopback passes on a lift carrying a
// resource. An earlier form asserted only listenAddr()/verifyMCPListenerLoopback
// directly and so passed regardless of whether Start's real bind/verify sequence
// worked — the vacuity this now closes. TestMCPRoute_StartBindsPinnedLoopbackIP
// covers the unlifted pinned-literal direction; the specific-host pin (where the
// lifted bind IS pinned) is TestResolveMCPRouteState_LiftedBindPinnedToSelfURLHost.
func TestServer_LiftedListenAddrBindsConfigAddr(t *testing.T) {
	// An unspecified non-loopback bind with the OAuth AS enabled is the lifted
	// posture; :0 takes an ephemeral port so the real bind is deterministic.
	s := New(Config{
		Addr:             "0.0.0.0:0",
		MCPServerFactory: testMCPServerFactory,
		OAuthASIssuer:    testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	if s.mcpRoute.mode != mcpRouteEnabled || !s.mcpRoute.authenticatedOnly {
		t.Fatalf("route not lifted: mode=%v authOnly=%v (reason %q)", s.mcpRoute.mode, s.mcpRoute.authenticatedOnly, s.mcpRoute.reason)
	}
	// An unspecified bind pins nothing (net.Listen binds every interface, which
	// includes the loopback the selfURL dials), so listenAddr() is cfg.Addr
	// verbatim.
	if s.mcpRoute.listenAddr != "" {
		t.Errorf("lifted unspecified listenAddr = %q, want empty so listenAddr() returns cfg.Addr verbatim", s.mcpRoute.listenAddr)
	}
	if got := s.listenAddr(); got != "0.0.0.0:0" {
		t.Errorf("listenAddr() = %q, want the configured 0.0.0.0:0 verbatim in the lifted posture", got)
	}

	// Drive the REAL bind + verify: Start calls net.Listen then
	// verifyMCPListenerLoopback before Serve, so a bind failure or a verify
	// refusal surfaces here as a non-nil Start error. A resourced lift must bind
	// off-host cleanly.
	errCh := make(chan error, 1)
	go func() { errCh <- s.Start() }()
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start = %v; the lifted off-host bind failed its real bind/verify sequence", err)
	}
}

// --- #2497: required-checks resolution (nil vs empty snapshot) -------------

// seedSnapshotRun re-seeds the harness run with the given required-checks
// snapshot pointer (nil = absent = unresolved). Keeps Drive on and the
// running state so ObserveParkedReviewForDrive processes it.
func (h *driveObserverHarness) seedSnapshotRun(snap *run.RequiredChecksSnapshot) {
	h.repo.seedRun(&run.Run{
		ID: h.runID, Drive: true, State: run.StateRunning,
		RequiredChecksSnapshot: snap,
	})
}

// lastAdvance returns the final drive advance stamped this tick.
func (h *driveObserverHarness) lastAdvance(t *testing.T) drive.Advance {
	t.Helper()
	advances := h.driveAdvances(t)
	if len(advances) == 0 {
		t.Fatal("no drive advances stamped")
	}
	return advances[len(advances)-1]
}

// TestObserveParkedReview_NilSnapshot_StampsUnresolvedDetail is the wording
// counterfactual vehicle (#2497). A nil snapshot (the common local-loop path)
// still stamps checks_green_awaiting_merge with action merge_pr — so the local
// loop is NOT wedged and delegation's may_merge input is preserved — but the
// Event and next_action.Detail carry the unresolved phrasing and make no
// "green" claim. Deleting the unresolved branch of checksMergeDetail /
// checksEvidencePhrase (hardcoding the green string) turns these assertions
// RED.
func TestObserveParkedReview_NilSnapshot_StampsUnresolvedDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedSnapshotRun(nil) // absent snapshot: protection never looked up

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	adv := h.lastAdvance(t)
	if adv.Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("rule = %q, want checks_green_awaiting_merge (local loop must not wedge)", adv.Rule)
	}
	if adv.To != "awaiting_merge" {
		t.Errorf("To = %q, want awaiting_merge", adv.To)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "merge_pr" {
		t.Fatalf("NextAction = %+v, want merge_pr (delegation may_merge input preserved)", adv.NextAction)
	}
	if strings.Contains(adv.NextAction.Detail, "green") {
		t.Errorf("Detail = %q, must not claim checks are green on an unresolved run", adv.NextAction.Detail)
	}
	if !strings.Contains(adv.NextAction.Detail, "not resolved") {
		t.Errorf("Detail = %q, want the unresolved-checks wording", adv.NextAction.Detail)
	}
	if strings.Contains(adv.Event, "green") {
		t.Errorf("Event = %q, must not claim green on an unresolved run", adv.Event)
	}
	if !strings.Contains(adv.Event, "not resolved") {
		t.Errorf("Event = %q, want the unresolved-checks wording", adv.Event)
	}
}

// TestObserveParkedReview_EmptySnapshot_StampsGreenPhrasing pins the
// non-regression the issue's done-means requires: a present-but-EMPTY snapshot
// (a repo that genuinely declares zero required checks) is vacuously green and
// advances normally with the green phrasing — the empty case must NOT inherit
// the unresolved wording.
func TestObserveParkedReview_EmptySnapshot_StampsGreenPhrasing(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedSnapshotRun(&run.RequiredChecksSnapshot{Contexts: nil})

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	adv := h.lastAdvance(t)
	if adv.Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("rule = %q, want checks_green_awaiting_merge", adv.Rule)
	}
	if !strings.Contains(adv.NextAction.Detail, "required checks are green") {
		t.Errorf("Detail = %q, want the green phrasing for a genuinely-zero-required-checks repo", adv.NextAction.Detail)
	}
	if strings.Contains(adv.NextAction.Detail, "not resolved") {
		t.Errorf("Detail = %q, an empty (present) snapshot must not carry the unresolved wording", adv.NextAction.Detail)
	}
}

// TestObserveParkedReview_AllChecksPass_StampsGreenPhrasing pins a present
// snapshot whose single required context is recorded StatePass: green phrasing.
func TestObserveParkedReview_AllChecksPass_StampsGreenPhrasing(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedSnapshotRun(&run.RequiredChecksSnapshot{Contexts: []string{"ci_pass"}})
	h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StatePass)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	adv := h.lastAdvance(t)
	if adv.Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("rule = %q, want checks_green_awaiting_merge", adv.Rule)
	}
	if !strings.Contains(adv.NextAction.Detail, "required checks are green") {
		t.Errorf("Detail = %q, want the green phrasing on an all-pass snapshot", adv.NextAction.Detail)
	}
}

// TestObserveParkedReview_UnreportedRequiredCheck_StampsNothing pins the
// total-Actions-outage posture the issue reports, once a snapshot EXISTS: a
// present snapshot whose required context has no row at all is unknown (not
// green, not failed) — the observer stamps only reviews_settled_gate, never
// awaiting_merge or ci_failed.
func TestObserveParkedReview_UnreportedRequiredCheck_StampsNothing(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedSnapshotRun(&run.RequiredChecksSnapshot{Contexts: []string{"ci_pass"}})
	// No row seeded for ci_pass: unreported.

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 1 || advances[0].Rule != drive.RuleReviewsSettledGate {
		t.Fatalf("run_auto_advanced = %+v, want only reviews_settled_gate on an unreported required check", advances)
	}
}

// TestObserveParkedReview_FailedRequiredCheck_StampsCIFailed pins that the
// resolved-and-red mirror survives the `resolved && !green` refactor: a present
// snapshot whose required context is StateFail still stamps ci_failed.
func TestObserveParkedReview_FailedRequiredCheck_StampsCIFailed(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedSnapshotRun(&run.RequiredChecksSnapshot{Contexts: []string{"ci_pass"}})
	h.scs.seed(h.stage.ID, "ci_pass", stagecheck.StateFail)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	adv := h.lastAdvance(t)
	if adv.Rule != drive.RuleCIFailed {
		t.Fatalf("rule = %q, want ci_failed on a red required check", adv.Rule)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "classify_ci_failure" {
		t.Errorf("NextAction = %+v, want classify_ci_failure", adv.NextAction)
	}
}

// TestObserveParkedReview_NilSnapshot_AcceptancePending_UnresolvedDetail pins
// binding approval condition 1: a nil-snapshot run on an acceptance-declaring
// workflow with a pending acceptance stage stamps acceptance_pending whose
// Event and Detail carry the unresolved phrasing (no "green" claim). Every
// local run has a nil snapshot, so this is the common local acceptance path.
func TestObserveParkedReview_NilSnapshot_AcceptancePending_UnresolvedDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	// seedAcceptanceObserverRun re-seeds WITHOUT a snapshot (nil).
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateRunning))

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	adv := h.lastAdvance(t)
	if adv.Rule != drive.RuleAcceptancePending {
		t.Fatalf("rule = %q, want acceptance_pending", adv.Rule)
	}
	if adv.NextAction == nil || adv.NextAction.Action != "await_acceptance" {
		t.Fatalf("NextAction = %+v, want await_acceptance", adv.NextAction)
	}
	if strings.Contains(adv.NextAction.Detail, "green") {
		t.Errorf("Detail = %q, must not claim green on an unresolved acceptance park", adv.NextAction.Detail)
	}
	if !strings.Contains(adv.NextAction.Detail, "not resolved") {
		t.Errorf("Detail = %q, want the unresolved-checks wording", adv.NextAction.Detail)
	}
	if strings.Contains(adv.Event, "green") {
		t.Errorf("Event = %q, must not claim green on an unresolved acceptance park", adv.Event)
	}
}

// TestObserveParkedReview_NilSnapshot_AcceptanceTriage_UnresolvedDetail and
// _OutcomeUnknown_ pin condition 1 across the other two acceptance parks: on a
// nil-snapshot run each carries the unresolved phrasing in its Detail.
func TestObserveParkedReview_NilSnapshot_AcceptanceTriage_UnresolvedDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	seedAcceptanceOutcome(h.au, h.runID, 30, acceptanceVerdictFailed)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	adv := h.lastAdvance(t)
	if adv.Rule != drive.RuleAcceptanceTriage {
		t.Fatalf("rule = %q, want acceptance_triage", adv.Rule)
	}
	if strings.Contains(adv.NextAction.Detail, "green") {
		t.Errorf("Detail = %q, must not claim green on an unresolved acceptance_triage park", adv.NextAction.Detail)
	}
	if !strings.Contains(adv.NextAction.Detail, "not resolved") {
		t.Errorf("Detail = %q, want the unresolved-checks wording", adv.NextAction.Detail)
	}
}

func TestObserveParkedReview_NilSnapshot_AcceptanceOutcomeUnknown_UnresolvedDetail(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded)) // terminal, no verdict

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	adv := h.lastAdvance(t)
	if adv.Rule != drive.RuleAcceptanceOutcomeUnknown {
		t.Fatalf("rule = %q, want acceptance_settled_outcome_unknown", adv.Rule)
	}
	if strings.Contains(adv.NextAction.Detail, "green") {
		t.Errorf("Detail = %q, must not claim green on an unresolved acceptance_outcome_unknown park", adv.NextAction.Detail)
	}
	if !strings.Contains(adv.NextAction.Detail, "not resolved") {
		t.Errorf("Detail = %q, want the unresolved-checks wording", adv.NextAction.Detail)
	}
}

// TestObserveParkedReview_AcceptanceUndecidable_StampsAwaitingMerge is the
// #2512 pin on the DRIVE PRESENTATION surface — the third merge consumer. The
// switch's parking cases are the pending / triage / outcome-unknown arms;
// acceptanceGateUndecidable is in none of them, so the observer must reach
// RuleChecksGreenAwaitingMerge and stamp awaiting_merge / merge_pr.
//
// The two negative assertions are the load-bearing half. Parking an undecidable
// run in acceptance_settled_outcome_unknown would wedge it behind a read arm
// that has nothing to read, and parking it in acceptance_triage would tell the
// operator to arbitrate a disposition that was never written — an undecidable
// row is not a defect and routes no acceptance_triage_decided at all.
func TestObserveParkedReview_AcceptanceUndecidable_StampsAwaitingMerge(t *testing.T) {
	h := newDriveObserverHarness(t, true)
	h.seedImplementReviewRound(t, 1, 1, 10)
	h.seedAcceptanceObserverRun(stageStatePtr(run.StageStateSucceeded))
	seedAcceptanceOutcome(h.au, h.runID, 30, acceptanceVerdictUndecidable)

	h.s.ObserveParkedReviewForDrive(context.Background(), h.stage, driveObserverPRURL)

	advances := h.driveAdvances(t)
	if len(advances) != 2 || advances[1].Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("run_auto_advanced = %+v, want settled + checks_green_awaiting_merge on an undecidable acceptance", advances)
	}
	if advances[1].NextAction == nil || advances[1].NextAction.Action != "merge_pr" {
		t.Errorf("NextAction = %+v, want merge_pr", advances[1].NextAction)
	}
	for _, a := range advances {
		if a.To == "acceptance_settled_outcome_unknown" {
			t.Error("an undecidable verdict must NOT park in acceptance_settled_outcome_unknown (#2512)")
		}
		if a.To == "acceptance_triage" {
			t.Error("an undecidable verdict must NOT park in acceptance_triage — it routes no triage disposition to arbitrate (#2512)")
		}
	}
}

// -------- forge-keyed identity provider enumeration (E66.4 / #2392,
// binding constraint 8) --------

// TestNew_NilIdentityProvidersMap_ExcludesNoOp drives the NIL-map path
// SPECIFICALLY — Config{} and Config{OAuthClientID: …} with
// IdentityProviders LEFT NIL, which is a different branch in New than an
// explicitly-empty map. A bare server must enumerate ZERO providers and
// answer GET /v0/tokens/login 503 tokens_unconfigured: the NoOp installed
// by New's nil-provider default is deny-by-default precisely BECAUSE no
// forge is configured, so advertising it would advertise a provider that
// cannot authenticate anyone.
func TestNew_NilIdentityProvidersMap_ExcludesNoOp(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"bare", Config{Addr: "127.0.0.1:0"}},
		{"client id without provider", Config{Addr: "127.0.0.1:0", OAuthClientID: "Iv1.abc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(tc.cfg)
			if got := s.configuredIdentityProviders(); len(got) != 0 {
				t.Fatalf("configuredIdentityProviders() = %v, want empty", got)
			}
			w := tokenRequest(t, s, http.MethodGet, "/v0/tokens/login", "", nil)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("GET /v0/tokens/login status = %d, want 503:\n%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "tokens_unconfigured") {
				t.Errorf("body missing tokens_unconfigured:\n%s", w.Body.String())
			}
		})
	}
}

// TestNew_EmptyIdentityProvidersMap_ExcludesNoOp is the sibling for the
// explicitly-EMPTY map, which takes a different branch in New's seeding
// (the range copies nothing but the map is non-nil), plus the positive
// case: a real non-NoOp provider WITH a device client id IS enumerated.
func TestNew_EmptyIdentityProvidersMap_ExcludesNoOp(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0",
		IdentityProviders:       map[string]identity.IdentityProvider{},
		IdentityDeviceClientIDs: map[string]string{},
	})
	if got := s.configuredIdentityProviders(); len(got) != 0 {
		t.Fatalf("configuredIdentityProviders() = %v, want empty", got)
	}

	// An explicitly-wired NoOp is excluded too — the type check, not the
	// seeding order, is what rejects this one.
	sNoOp := New(Config{Addr: "127.0.0.1:0",
		IdentityProviders:       map[string]identity.IdentityProvider{identity.ProviderGitHub: identity.NewNoOp()},
		IdentityDeviceClientIDs: map[string]string{identity.ProviderGitHub: "Iv1.abc"},
	})
	if got := sNoOp.configuredIdentityProviders(); len(got) != 0 {
		t.Fatalf("explicitly-wired NoOp enumerated: %v, want empty", got)
	}

	// Positive control: a real provider with a device client id IS configured.
	sReal := New(Config{Addr: "127.0.0.1:0",
		IdentityProvider: &fakeIdentityProvider{subject: "github:octocat"},
		OAuthClientID:    "Iv1.abc",
	})
	if got := sReal.configuredIdentityProviders(); len(got) != 1 {
		t.Fatalf("configuredIdentityProviders() = %v, want exactly github", got)
	}
}

// TestNew_ProviderWithoutDeviceClientID_NotConfigured pins the SECOND
// exclusion in configuredIdentityProviders: discovery exists to tell the
// CLI which client_id to drive the device flow with, so a provider it
// cannot drive must not be advertised.
func TestNew_ProviderWithoutDeviceClientID_NotConfigured(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0",
		IdentityProviders: map[string]identity.IdentityProvider{
			identity.ProviderGitLab: &fakeIdentityProvider{subject: "gitlab:alice"},
		},
	})
	if got := s.configuredIdentityProviders(); len(got) != 0 {
		t.Fatalf("provider without a device client id enumerated: %v", got)
	}
}

// TestNew_RawIdentityProvidersMap_NeverContainsNoOp isolates the SEEDING
// ORDER invariant, which the filtered enumeration cannot observe (BC3): a
// NoOp seeded after the default is excluded by type, so
// TestNew_NilIdentityProvidersMap_ExcludesNoOp stays green either way.
// This reads the RAW, UNFILTERED cfg.IdentityProviders map instead — moving
// New's seeding block after the nil-provider default makes cfg.IdentityProvider
// non-nil (the freshly installed NoOp) at seeding time, so the map gains a
// github→NoOp entry and this assertion goes red. It is the only observation
// in the suite that distinguishes the two layers.
func TestNew_RawIdentityProvidersMap_NeverContainsNoOp(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"bare", Config{Addr: "127.0.0.1:0"}},
		{"client id without provider", Config{Addr: "127.0.0.1:0", OAuthClientID: "Iv1.abc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(tc.cfg)
			if len(s.cfg.IdentityProviders) != 0 {
				t.Fatalf("raw IdentityProviders = %#v, want no entry at all: the NoOp default must never be seeded", s.cfg.IdentityProviders)
			}
		})
	}
}

// TestConfiguredIdentityProviderNames_DeterministicOrder pins the
// github-then-gitlab order the discovery response and its legacy
// first-entry mirror depend on, against Go's randomized map iteration.
func TestConfiguredIdentityProviderNames_DeterministicOrder(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0",
		IdentityProviders: map[string]identity.IdentityProvider{
			identity.ProviderGitLab:  &fakeIdentityProvider{subject: "gitlab:alice"},
			identity.ProviderGitHub:  &fakeIdentityProvider{subject: "github:octocat"},
			"zzz-future-forge-still": &fakeIdentityProvider{subject: "zzz:bob"},
		},
		IdentityDeviceClientIDs: map[string]string{
			identity.ProviderGitLab:  "gl-device",
			identity.ProviderGitHub:  "Iv1.abc",
			"zzz-future-forge-still": "zz-device",
		},
	})
	want := []string{identity.ProviderGitHub, identity.ProviderGitLab, "zzz-future-forge-still"}
	for i := 0; i < 20; i++ {
		if got := s.configuredIdentityProviderNames(); !reflect.DeepEqual(got, want) {
			t.Fatalf("configuredIdentityProviderNames() = %v, want %v", got, want)
		}
	}
}

// coverageObserverAdvances decodes every run_auto_advanced row appended so far.
func coverageObserverAdvances(t *testing.T, au *auditFake) []drive.Advance {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []drive.Advance
	for _, e := range au.appended {
		if e.Category != drive.Category {
			continue
		}
		var adv drive.Advance
		if err := json.Unmarshal(e.Payload, &adv); err != nil {
			t.Fatalf("run_auto_advanced payload unmarshal: %v", err)
		}
		out = append(out, adv)
	}
	return out
}

// TestObserveParkedReview_ReviewCoverageHold_ThenReassertsAwaitingMerge pins
// the #4219 drive hold: a drive-enabled decomposed parent whose consolidated
// round settled with zero verdicts and a never-reviewed slice parks in
// review_coverage_incomplete with a rerun_review next action — NEVER
// checks_green_awaiting_merge — and once a re-run verdict lands, the carve-out
// on the Recorded guard re-asserts awaiting_merge even though an earlier
// awaiting_merge stamp exists for the stage (the on-deploy re-stamp shape).
func TestObserveParkedReview_ReviewCoverageHold_ThenReassertsAwaitingMerge(t *testing.T) {
	h := newCoverageHarness(t)
	h.d3b1d915(t)
	h.parent.Drive = true
	stage := &run.Stage{ID: uuid.New(), RunID: h.parentID, Type: run.StageTypeReview, State: run.StageStateAwaitingApproval}
	ctx := context.Background()

	// An awaiting_merge stamp a pre-#4219 daemon recorded for this stage.
	h.s.drive.Record(ctx, h.parentID, &stage.ID, drive.Advance{Rule: drive.RuleChecksGreenAwaitingMerge, To: "awaiting_merge",
		NextAction: &drive.NextAction{Action: "merge_pr"}})

	h.s.ObserveParkedReviewForDrive(ctx, stage, mergePR)
	advs := coverageObserverAdvances(t, h.au)
	last := advs[len(advs)-1]
	if last.Rule != drive.RuleReviewCoverageIncomplete || last.To != "review_coverage_incomplete" {
		t.Fatalf("latest advance = %+v, want review_coverage_incomplete", last)
	}
	if last.NextAction == nil || last.NextAction.Action != "rerun_review" || !strings.Contains(last.NextAction.Detail, "fishhawk_rerun_review") {
		t.Errorf("next_action = %+v, want rerun_review naming fishhawk_rerun_review", last.NextAction)
	}
	// Idempotent: a second tick on the same hold stamps nothing new.
	h.s.ObserveParkedReviewForDrive(ctx, stage, mergePR)
	if n := len(coverageObserverAdvances(t, h.au)); n != len(advs) {
		t.Errorf("advances after a second tick = %d, want %d (LatestRuleIs idempotence)", n, len(advs))
	}

	// The re-run round records a verdict: the hold clears and awaiting_merge
	// is re-asserted despite the earlier Recorded stamp.
	h.round(h.parentID, 40, 1, "implement_reviewed")
	h.s.ObserveParkedReviewForDrive(ctx, stage, mergePR)
	advs = coverageObserverAdvances(t, h.au)
	if last = advs[len(advs)-1]; last.Rule != drive.RuleChecksGreenAwaitingMerge {
		t.Fatalf("latest advance after the verdict = %+v, want checks_green_awaiting_merge re-asserted", last)
	}
}

// TestObserveParkedReview_ReviewCoverageReadError_SkipsAdvance pins the
// fail-closed observer: a coverage read error stamps nothing (no hold, and
// above all no awaiting_merge) so the next tick retries.
func TestObserveParkedReview_ReviewCoverageReadError_SkipsAdvance(t *testing.T) {
	h := newCoverageHarness(t)
	c1 := h.d3b1d915(t)
	h.parent.Drive = true
	h.s.cfg.AuditRepo = runScopedErrAudit{auditFake: h.au, failRun: c1}
	stage := &run.Stage{ID: uuid.New(), RunID: h.parentID, Type: run.StageTypeReview, State: run.StageStateAwaitingApproval}

	h.s.ObserveParkedReviewForDrive(context.Background(), stage, mergePR)
	for _, a := range coverageObserverAdvances(t, h.au) {
		if a.Rule == drive.RuleChecksGreenAwaitingMerge || a.Rule == drive.RuleReviewCoverageIncomplete {
			t.Fatalf("stamped %s on a coverage read error, want no merge-path advance", a.Rule)
		}
	}
}

// TestNew_WatchAllStopMaxExpiryDefault (#6185): a zero
// Config.WatchAllStopMaxExpiry resolves to allstop.DefaultWatchMaxExpiry; a
// configured value (a negative one included, refused later by
// allstop.CheckWatchExpiry) is passed through unchanged.
func TestNew_WatchAllStopMaxExpiryDefault(t *testing.T) {
	if got := New(Config{Addr: "127.0.0.1:0"}).watchAllStopMaxExpiry(); got != allstop.DefaultWatchMaxExpiry {
		t.Fatalf("zero bound resolves to %s; want allstop.DefaultWatchMaxExpiry (24h)", got)
	}
	for _, d := range []time.Duration{48 * time.Hour, -time.Hour} {
		if got := New(Config{Addr: "127.0.0.1:0", WatchAllStopMaxExpiry: d}).watchAllStopMaxExpiry(); got != d {
			t.Fatalf("configured %s resolves to %s", d, got)
		}
	}
}

func TestNew_WiresChildPRRecoveryResolver(t *testing.T) {
	o := new(orchestrator.Orchestrator)
	New(Config{Orchestrator: o})
	if o.ChildPRRecovery == nil || o.ChildPRRecovery(t.Context(), nil) != orchestrator.ChildPRUnknown {
		t.Fatal("bare orchestrator did not receive the server recovery resolver")
	}
}

func TestServer_ShutdownP95Refresh(t *testing.T) {
	for _, name := range []string{"drain", "bounded"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			entered := make(chan struct{})
			cancelled := make(chan error, 1)
			hold, release := p95Barrier(t)
			f := &p95Audit{load: func(ctx context.Context, n int) ([]*audit.Entry, error) {
				if n == 1 {
					close(entered)
					select {
					case <-ctx.Done():
						cancelled <- context.Cause(ctx)
					case <-hold:
					}
					<-hold
				}
				return []*audit.Entry{runtimeObservedImplementEntry(id, 34)}, nil
			}}
			s := staleP95Server(f, id)
			defer func() { release(); s.bgP95.Wait() }()
			old := cachedP95(s, "wf")
			s.stageReadP95("wf")
			waitP95(t, entered)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- s.Shutdown(ctx) }()
			select {
			case cause := <-cancelled:
				if !errors.Is(cause, context.Canceled) {
					t.Fatalf("cause=%v, want shutdown cancellation", cause)
				}
			case <-time.After(timescale.D(time.Second)):
				t.Fatal("shutdown left background refresh uncancelled")
			}
			select {
			case err := <-done:
				t.Fatalf("shutdown returned before worker release: %v", err)
			case <-time.After(timescale.D(20 * time.Millisecond)):
			}
			if name == "bounded" {
				cancel()
				waitP95(t, done)
				release()
			} else {
				release()
				if err := waitP95(t, done); err != nil {
					t.Fatal(err)
				}
			}
			s.bgP95.Wait()
			if got, ok := s.stageReadP95("stopped"); got != 0 || ok {
				t.Fatalf("unexpected post-stop result %v,%v", got, ok)
			}
			s.bgP95.Wait()
			if f.calls() != 1 || cachedP95(s, "wf") != old || len(s.p95Refreshes) != 0 {
				t.Fatalf("shutdown scans=%d cache=%v", f.calls(), s.p95Cache)
			}
		})
	}
}
