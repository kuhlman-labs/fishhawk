package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// amendParkUploader wraps the shared fakeUploader to record the ORDER of the
// trace uploads and the /pull-request reports (#5412: the flagged trace must
// precede the park report).
type amendParkUploader struct {
	*fakeUploader
	order []string
}

func (u *amendParkUploader) ShipTrace(ctx context.Context, args upload.ShipArgs) (*upload.ShipResult, error) {
	u.order = append(u.order, "trace:"+args.Variant)
	return u.fakeUploader.ShipTrace(ctx, args)
}

func (u *amendParkUploader) ShipPullRequest(ctx context.Context, args upload.ShipPullRequestArgs) (*upload.ShipPullRequestResult, error) {
	u.order = append(u.order, "pr:"+args.Outcome)
	return u.fakeUploader.ShipPullRequest(ctx, args)
}

// amendParkFixture is one run() fixture: a standalone implement stage over the
// verify-fix base repo whose committed tree PASSES verify, with a verify
// command that writes a marker file (so a skipped gate is observable), and a
// pending scope amendment on every fetch.
type amendParkFixture struct {
	repo, bundlePath, marker string
	fu                       *fakeUploader
	up                       *amendParkUploader
	invoker                  *fakeInvoker
	fp                       *fakePusher
	fpr                      *fakePROpener
}

func amendParkSetup(t *testing.T, capability bool, amendments []upload.ScopeAmendment, invokeErr error) *amendParkFixture {
	t.Helper()
	pinAmendmentWatchInterval(t)
	pinSettleTuningForE2E(t, scaledD(200*time.Millisecond))
	repo := verifyFixBaseRepo(t)
	mustWrite(t, filepath.Join(repo, "mod", "reg.go"), regGetFixed)
	mustWrite(t, filepath.Join(repo, "mod", "reg_test.go"), regGetTest)
	marker := filepath.Join(t.TempDir(), "gate-ran")

	canned := agent.Result{OK: true, Events: []agent.Event{{Kind: "invocation_start"}}}
	if invokeErr != nil {
		canned = agent.Result{OK: false, FailureReason: "agent exceeded the sanctioned scope-amendment wait-poll bound (31 consecutive polls, limit 30)",
			Events: []agent.Event{{Kind: "amendment_wait_expired"}}}
	}
	invoker := &fakeInvoker{mirrorWorkingTreeFrom: repo, canned: canned, returnErr: invokeErr}
	withFakeInvoker(t, invoker)

	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	fu := newFakeUploader(t)
	p := undecidedVerifyFixPrompt()
	p.VerifyCommand = "touch " + marker
	p.SupportsAmendmentPark = capability
	fu.promptResp = p
	fu.amendments = amendments
	fu.traceStageState = traceStageStateRunning
	up := &amendParkUploader{fakeUploader: fu}
	orig := newUploadClient
	newUploadClient = func(_ string) uploadClient { return up }
	t.Cleanup(func() { newUploadClient = orig })
	fp := &fakePusher{}
	fpr := &fakePROpener{}
	withFakeGitOps(t, fp, fpr)
	return &amendParkFixture{
		repo: repo, bundlePath: filepath.Join(t.TempDir(), "trace.jsonl.gz"), marker: marker,
		fu: fu, up: up, invoker: invoker, fp: fp, fpr: fpr,
	}
}

func (f *amendParkFixture) run(t *testing.T, extra ...string) (int, string) {
	t.Helper()
	var stderr strings.Builder
	got := run(append(verifyFixRunArgs(f.repo, f.bundlePath), extra...), &stderr)
	return got, stderr.String()
}

// prOutcomes returns the recorded /pull-request outcomes, in order.
func (f *amendParkFixture) prOutcomes() []string {
	var out []string
	for _, c := range f.fu.gotPRCalls {
		out = append(out, c.Outcome)
	}
	return out
}

func amendParkManifests(t *testing.T, f *amendParkFixture) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, c := range f.fu.gotShipCalls {
		m, _, _, err := openBundleForTest(c.Bundle)
		if err != nil {
			t.Fatalf("open %s bundle: %v", c.Variant, err)
		}
		out = append(out, map[string]any{
			"variant":                c.Variant,
			"amendment_park_pending": m.AmendmentParkPending,
			"agent_failed":           m.AgentFailed,
			"agent_failure_category": m.AgentFailureCategory,
			"agent_failure_reason":   m.AgentFailureReason,
		})
	}
	return out
}

func amendParkPending() []upload.ScopeAmendment {
	return []upload.ScopeAmendment{undecidedAmendmentRow("pending")}
}

// TestRun_PendingAmendmentAtAgentExit_ParksAfterFlaggedTrace is test (31):
// both flagged traces precede the signed amendment_park report, the committed
// gate never runs (marker absent), nothing is pushed, the dirty tree is pinned
// at <stage>-amendment-park-1 and the run exits OK.
func TestRun_PendingAmendmentAtAgentExit_ParksAfterFlaggedTrace(t *testing.T) {
	f := amendParkSetup(t, true, amendParkPending(), nil)
	// The package's test default makes the pin seam a no-op; this test pins
	// the REAL dirty tree into the temp repo.
	origPin := agentKillCheckpointPin
	agentKillCheckpointPin = pinAgentKillCheckpoint
	t.Cleanup(func() { agentKillCheckpointPin = origPin })
	got, out := f.run(t)
	if got != exitOK {
		t.Errorf("run = %d, want exitOK (parked, not failed):\n%s", got, out)
	}
	if want := "trace:raw,trace:redacted,pr:amendment_park"; strings.Join(f.up.order, ",") != want {
		t.Fatalf("call order = %v, want %s", f.up.order, want)
	}
	for _, m := range amendParkManifests(t, f) {
		if m["amendment_park_pending"] != true || m["agent_failed"] != false {
			t.Errorf("manifest %v: want amendment_park_pending true and no agent_failed", m)
		}
	}
	rep := f.fu.gotPRCalls[0]
	if len(rep.PendingAmendmentIDs) != 1 || rep.PendingAmendmentIDs[0] != "amd-e2e" {
		t.Errorf("park report ids = %v, want [amd-e2e]", rep.PendingAmendmentIDs)
	}
	wantRef := checkpointRef(verifyFixRunID, verifyFixStageID) + "-amendment-park-1"
	if rep.CheckpointRef != wantRef || len(rep.CheckpointSHA) != 40 {
		t.Errorf("park report checkpoint = %q/%q, want %s and a 40-hex sha:\n%s", rep.CheckpointRef, rep.CheckpointSHA, wantRef, out)
	}
	if sha, ok := refTarget(f.repo, wantRef); !ok || sha != rep.CheckpointSHA {
		t.Errorf("ref %s in the repo = %q (exists %v), want %s", wantRef, sha, ok, rep.CheckpointSHA)
	}
	if _, err := os.Stat(f.marker); err == nil {
		t.Error("the committed verify gate ran on a park-bound pass (marker present)")
	}
	if f.fp.gotArgs != nil || f.fpr.gotArgs != nil {
		t.Error("a park-bound pass must not push or open a PR")
	}
	if !strings.Contains(out, `"event":"stage_parked_amendment_pending"`) {
		t.Errorf("missing stage_parked_amendment_pending:\n%s", out)
	}
}

// TestRun_PendingAmendment_CapabilityAbsent_NoFlagNoPark is test (32): without
// supports_amendment_park the manifest carries no flag and no park report is
// sent; today's #2601 path (gate runs, push proceeds) is unchanged.
func TestRun_PendingAmendment_CapabilityAbsent_NoFlagNoPark(t *testing.T) {
	f := amendParkSetup(t, false, amendParkPending(), nil)
	got, out := f.run(t)
	if got != exitOK {
		t.Errorf("run = %d, want exitOK (today's green path):\n%s", got, out)
	}
	for _, m := range amendParkManifests(t, f) {
		if m["amendment_park_pending"] != false {
			t.Errorf("manifest %v carries the park flag without the capability", m)
		}
	}
	for _, o := range f.prOutcomes() {
		if o == upload.OutcomeAmendmentPark {
			t.Errorf("park report sent without the capability: %v", f.prOutcomes())
		}
	}
	if _, err := os.Stat(f.marker); err != nil {
		t.Error("the committed gate must still run without the capability")
	}
}

// TestRun_PendingAmendment_ParkNotPending_ReportsFailedC is test (33).
func TestRun_PendingAmendment_ParkNotPending_ReportsFailedC(t *testing.T) {
	f := amendParkSetup(t, true, amendParkPending(), nil)
	f.fu.prErrSeq = []error{fmt.Errorf("%w: decided meanwhile", upload.ErrAmendmentParkNotPending), nil}
	got, out := f.run(t)
	if got != exitFailure {
		t.Errorf("run = %d, want exitFailure:\n%s", got, out)
	}
	if want := "amendment_park,failed"; strings.Join(f.prOutcomes(), ",") != want {
		t.Fatalf("reports = %v, want %s", f.prOutcomes(), want)
	}
	rep := f.fu.gotPRCalls[1]
	if rep.Category != "C" || !strings.Contains(rep.Reason, "fishhawk_retry_stage") {
		t.Errorf("failed report = %s/%q, want category C naming fishhawk_retry_stage", rep.Category, rep.Reason)
	}
	if f.fp.gotArgs != nil {
		t.Error("nothing may be pushed")
	}
	if _, err := os.Stat(f.marker); err == nil {
		t.Error("the gate ran on a park-bound pass")
	}
}

// TestRun_PendingAmendment_ParkRefusalModes covers the report outcomes after
// approval condition 2: only a POSITIVE refusal on a stage the trace reported
// running is followed by a category-C failed report.
func TestRun_PendingAmendment_ParkRefusalModes(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		traceState string
		wantFailed bool
	}{
		{"refused ineligible", errors.New(`upload: ship pull-request: 409: {"error":"amendment_park_ineligible"}`), traceStageStateRunning, true},
		{"lost: stage left running", errors.New(`upload: ship pull-request: 409: {"error":"amendment_park_lost"}`), traceStageStateRunning, false},
		{"indeterminate 5xx exhausted", errors.New(`upload: ship pull-request: 503: unavailable`), traceStageStateRunning, false},
		{"indeterminate transport", errors.New(`upload: ship pull-request: dial tcp: connection refused`), traceStageStateRunning, false},
		{"refused but trace did not report running", errors.New(`upload: ship pull-request: 409: {"error":"amendment_park_ineligible"}`), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := amendParkSetup(t, true, amendParkPending(), nil)
			f.fu.traceStageState = tc.traceState
			f.fu.prErrSeq = []error{tc.err, nil}
			got, out := f.run(t)
			if got != exitFailure {
				t.Errorf("run = %d, want exitFailure:\n%s", got, out)
			}
			want := "amendment_park"
			if tc.wantFailed {
				want += ",failed"
			}
			if strings.Join(f.prOutcomes(), ",") != want {
				t.Fatalf("reports = %v, want %s", f.prOutcomes(), want)
			}
			if tc.wantFailed {
				rep := f.fu.gotPRCalls[1]
				if rep.Category != "C" || !strings.Contains(rep.Reason, "amendment_park_ineligible") || !strings.Contains(rep.Reason, "amd-e2e") {
					t.Errorf("failed report = %s/%q, want C naming the park error and the undecided id", rep.Category, rep.Reason)
				}
			}
			if f.fp.gotArgs != nil {
				t.Error("nothing may be pushed")
			}
		})
	}
}

// TestRun_AmendmentWaitExpired_EligiblePending_Parks is test (35): the bound's
// sentinel on an eligible pass parks with ONE detect fetch (no settle wait),
// the flagged trace precedes the report, and the run exits OK.
func TestRun_AmendmentWaitExpired_EligiblePending_Parks(t *testing.T) {
	f := amendParkSetup(t, true, amendParkPending(), agent.ErrAmendmentWaitExpired)
	got, out := f.run(t)
	if got != exitOK {
		t.Errorf("run = %d, want exitOK:\n%s", got, out)
	}
	if want := "trace:raw,trace:redacted,pr:amendment_park"; strings.Join(f.up.order, ",") != want {
		t.Fatalf("call order = %v, want %s", f.up.order, want)
	}
	if f.fu.amendmentCalls != 1 {
		t.Errorf("scope-amendment fetches = %d, want exactly 1 (detect only; no settle wait)", f.fu.amendmentCalls)
	}
	for _, m := range amendParkManifests(t, f) {
		if m["amendment_park_pending"] != true || m["agent_failed"] != false {
			t.Errorf("manifest %v: want the park flag and no agent_failed", m)
		}
	}
}

// TestRun_AmendmentWaitExpired_NotParkBound_FailsCategoryC is test (36): a
// wait-expired pass that cannot park (capability absent, nothing pending, a
// decomposition child, a fix-up pass, --no-pr) ships agent_failed + category
// C, sends no park report, never self-retries (agent_self_retry with budget
// left) and is never category A. Counterfactual: drop the cfg.fixup leg of
// amendmentParkEligible; FixupPass parks. The cfg.noPR leg is MASKED here:
// run() skips undecided-amendment detection under --no-pr, so a no-PR pass is
// never park-bound whatever eligibility says; TestAmendmentParkEligible's no-pr
// row pins that leg.
func TestRun_AmendmentWaitExpired_NotParkBound_FailsCategoryC(t *testing.T) {
	cases := []struct {
		name       string
		capability bool
		amendments []upload.ScopeAmendment
		child      bool
		fixup      bool
		noPR       bool
	}{
		{name: "CapabilityAbsent", capability: false, amendments: amendParkPending()},
		{name: "NothingPending", capability: true},
		{name: "DecompositionChild", capability: true, amendments: amendParkPending(), child: true},
		{name: "FixupPass", capability: true, amendments: amendParkPending(), fixup: true},
		{name: "NoPR", capability: true, amendments: amendParkPending(), noPR: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := amendParkSetup(t, tc.capability, tc.amendments, agent.ErrAmendmentWaitExpired)
			p := f.fu.promptResp
			p.AgentSelfRetry = true
			p.MaxRetriesSnapshot = 3
			if tc.child {
				p.DecomposedFromRunID = "99999999-2222-3333-4444-555555555555"
			}
			if tc.fixup {
				p.Fixup = true
				p.FixupBranch = "fishhawk/run-11111111/stage-22222222"
			}
			var extra []string
			if tc.noPR {
				extra = append(extra, "--no-pr")
			}
			got, out := f.run(t, extra...)
			if got != exitFailure {
				t.Errorf("run = %d, want exitFailure:\n%s", got, out)
			}
			ms := amendParkManifests(t, f)
			if len(ms) == 0 {
				t.Fatal("no trace uploaded")
			}
			for _, m := range ms {
				if m["agent_failed"] != true || m["agent_failure_category"] != "C" || m["amendment_park_pending"] != false {
					t.Errorf("manifest %v: want agent_failed true, category C, no park flag", m)
				}
			}
			for _, o := range f.prOutcomes() {
				if o == upload.OutcomeAmendmentPark {
					t.Errorf("park report sent on a pass that is not park-bound: %v", f.prOutcomes())
				}
			}
			if len(f.fu.gotRetryArgs) != 0 {
				t.Errorf("RetryStage called %d time(s); a wait-expired pass never self-retries", len(f.fu.gotRetryArgs))
			}
			if f.invoker.callIdx != 1 {
				t.Errorf("Invoke calls = %d, want 1", f.invoker.callIdx)
			}
			if strings.Contains(out, `"category":"A"`) {
				t.Errorf("a wait-expired pass must never be category A:\n%s", out)
			}
		})
	}
}

// TestRun_AmendmentWaitExpired_ConstraintFailure_NotParkBound_FailsC is
// approval condition 5: a wait-expired, otherwise park-bound pass still runs
// the path-constraint evaluation the res.OK-gated agent loop skipped, and a
// failing evaluation makes it NOT park-bound: no park flag, no park report,
// category C. "violation" is a VALID constraints file the diff violates (the
// enforceConstraints arm, told apart from the diff==nil arm by the violation
// reason on the manifest); "config_invalid" is malformed JSON. The control
// twin, a valid file the diff satisfies, parks, which makes the violation the
// only thing in the path. Counterfactual: drop the `parkBound = false` in the
// enforceConstraints arm; the violation case parks.
func TestRun_AmendmentWaitExpired_ConstraintFailure_NotParkBound_FailsC(t *testing.T) {
	cases := []struct {
		name, config, wantReason string
		wantPark                 bool
	}{
		{name: "violation", config: `{"ForbiddenPaths":["mod/**"]}`, wantReason: "constraint violations:"},
		{name: "config_invalid", config: "{not json", wantReason: "constraints: parse"},
		{name: "control_valid_no_violation", config: `{"ForbiddenPaths":["nowhere/**"]}`, wantPark: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := amendParkSetup(t, true, amendParkPending(), agent.ErrAmendmentWaitExpired)
			cfgPath := filepath.Join(t.TempDir(), "constraints.json")
			if err := os.WriteFile(cfgPath, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			got, out := f.run(t, "--constraints-file", cfgPath, "--check-base-ref", "main")
			ms := amendParkManifests(t, f)
			if len(ms) == 0 {
				t.Fatalf("no trace uploaded:\n%s", out)
			}
			if tc.wantPark {
				if got != exitOK || strings.Join(f.prOutcomes(), ",") != upload.OutcomeAmendmentPark {
					t.Fatalf("control: run = %d, reports = %v; want exitOK and one park report:\n%s", got, f.prOutcomes(), out)
				}
				return
			}
			if got != exitFailure {
				t.Errorf("run = %d, want exitFailure:\n%s", got, out)
			}
			for _, o := range f.prOutcomes() {
				if o == upload.OutcomeAmendmentPark {
					t.Errorf("park report sent although the constraint evaluation failed: %v", f.prOutcomes())
				}
			}
			for _, m := range ms {
				if m["amendment_park_pending"] != false || m["agent_failed"] != true || m["agent_failure_category"] != "C" {
					t.Errorf("manifest %v: want agent_failed C and no park flag", m)
				}
				if r, _ := m["agent_failure_reason"].(string); !strings.Contains(r, tc.wantReason) {
					t.Errorf("manifest reason %q, want it to contain %q", r, tc.wantReason)
				}
			}
		})
	}
}

// TestRun_ParkBound_DiffCoverageDeclared_SkipsGate: a park-bound pass on a
// stage that declares diff coverage never runs the coverage gate, so a fatal
// gate failure (its throwaway commit could not be undone) can never be
// discarded by the park. The pass parks and exits OK with the gate seam
// uncalled. Counterfactual: drop `!parkBound` from the diff-coverage block; the
// seam is called once and its fatal demotion is overwritten by the park.
func TestRun_ParkBound_DiffCoverageDeclared_SkipsGate(t *testing.T) {
	f := amendParkSetup(t, true, amendParkPending(), nil)
	f.fu.promptResp.DiffCoverage = &upload.DiffCoverageConfig{Command: "true", ReportPath: "coverage.lcov", MinNewLineCoverage: 80, BaseRef: "main"}
	calls := 0
	orig := diffCoverageGate
	t.Cleanup(func() { diffCoverageGate = orig })
	diffCoverageGate = func(context.Context, config, *upload.DiffCoverageConfig, string, string) (agent.Event, error) {
		calls++
		return agent.Event{Kind: "diff_coverage"}, errors.New("diff coverage: reset of the throwaway commit failed")
	}
	got, out := f.run(t)
	if calls != 0 {
		t.Errorf("diff-coverage gate calls = %d on a park-bound pass, want 0", calls)
	}
	if got != exitOK || strings.Join(f.prOutcomes(), ",") != upload.OutcomeAmendmentPark {
		t.Errorf("run = %d, reports = %v; want exitOK and one park report:\n%s", got, f.prOutcomes(), out)
	}
}

// TestRun_AmendmentPark_ExpiredStartKey_ReissuesAndParks is test (37): the
// fake rejects every body not signed by the LATEST issued key, so the park
// report succeeds only if it uses the #1182 reissued key.
func TestRun_AmendmentPark_ExpiredStartKey_ReissuesAndParks(t *testing.T) {
	f := amendParkSetup(t, true, amendParkPending(), nil)
	f.fu.freshKeyPerIssue = true
	got, out := f.run(t)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK (park signed by the reissued key):\n%s", got, out)
	}
	if f.fu.gotIssueCount < 2 {
		t.Errorf("signing-key issues = %d, want >= 2 (start + #1182 reissue)", f.fu.gotIssueCount)
	}
	if want := "amendment_park"; strings.Join(f.prOutcomes(), ",") != want {
		t.Errorf("reports = %v, want %s", f.prOutcomes(), want)
	}
}

// TestRun_VerifyFixReinvoke_AmendmentWaitExpired_FailsC is approval
// condition 4's run()-level test: a verify-fix re-invoke stopped at the
// wait-poll bound is NOT retried and fails the stage category C with nothing
// pushed, and against a supports_push_resume backend the category-C report
// carries no reverify checkpoint (no ResumeKind, HeadSHA or Branch) and no
// verify head is pinned. Counterfactual: drop the verifyFixAmendWaitExpired
// withhold in the verify-head pin block; the red head is pinned and armed.
func TestRun_VerifyFixReinvoke_AmendmentWaitExpired_FailsC(t *testing.T) {
	pinAmendmentWatchInterval(t)
	repo := verifyFixBaseRepo(t)
	mustWrite(t, filepath.Join(repo, "mod", "reg.go"), regGetBuggy)
	mustWrite(t, filepath.Join(repo, "mod", "reg_test.go"), regGetTest)
	invoker := &fakeInvoker{
		mirrorWorkingTreeFrom: repo,
		cannedSeq: []agent.Result{
			{OK: true, Events: []agent.Event{{Kind: "invocation_start"}}},
			{OK: false, Events: []agent.Event{{Kind: "amendment_wait_expired"}}},
		},
		errSeq: []error{nil, agent.ErrAmendmentWaitExpired},
	}
	withFakeInvoker(t, invoker)
	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	fu := newFakeUploader(t)
	fu.promptResp = undecidedVerifyFixPrompt()
	fu.promptResp.SupportsAmendmentPark = true
	// A backend that decodes resume_kind: a reverify checkpoint MAY be armed.
	fu.promptResp.SupportsPushResume = true
	fu.traceStageState = traceStageStateRunning
	withFakeUploader(t, fu)
	fp := &fakePusher{}
	fpr := &fakePROpener{}
	withFakeGitOps(t, fp, fpr)

	var stderr strings.Builder
	if got := run(verifyFixRunArgs(repo, filepath.Join(t.TempDir(), "trace.jsonl.gz")), &stderr); got != exitFailure {
		t.Errorf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	// The verify head is RED and the fix never landed: no verify-head pin and
	// no reverify checkpoint on the category-C report (the retry must re-run
	// the agent with the amendment decision folded).
	assertNoReverifyArmed(t, repo, fu, stderr.String(), verifyPinSkipAmendmentWaitExpired)
	if invoker.callIdx != 2 {
		t.Errorf("Invoke calls = %d, want 2 (initial + one fix re-invoke, never retried)", invoker.callIdx)
	}
	if fp.gotArgs != nil || fpr.gotArgs != nil {
		t.Error("nothing may be pushed")
	}
	if !strings.Contains(stderr.String(), `"event":"verify_fix_amendment_wait_expired"`) {
		t.Errorf("missing verify_fix_amendment_wait_expired:\n%s", stderr.String())
	}
	var sawC bool
	for _, c := range fu.gotPRCalls {
		if c.Outcome == upload.OutcomeAmendmentPark {
			t.Error("a re-invoke must never park")
		}
		if c.Outcome == "failed" && c.Category == "C" {
			sawC = true
		}
	}
	if !sawC {
		t.Errorf("want a category-C failed report, got %+v", fu.gotPRCalls)
	}
}

// TestRun_BaseRebaseReinvoke_AmendmentWaitExpired_FailsC is approval
// condition 4's base-rebase arm: the re-land re-invoke stopped at the
// wait-poll bound is attempted EXACTLY once (never infra-retried), the stage
// reports a category-C failure (not the conflict's category B), no park report
// is sent and nothing is pushed past the conflicting first push.
// Counterfactuals: drop the early return in reinvokeOnBaseRebaseConflict; the
// re-invoke is retried. Drop the `prErr = rerr` override; the report is
// category B.
func TestRun_BaseRebaseReinvoke_AmendmentWaitExpired_FailsC(t *testing.T) {
	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	fi := &fakeInvoker{
		cannedSeq: []agent.Result{{OK: true}, {OK: false, Events: []agent.Event{{Kind: "amendment_wait_expired"}}}},
		errSeq:    []error{nil, agent.ErrAmendmentWaitExpired},
	}
	withFakeInvoker(t, fi)
	fu := newFakeUploader(t)
	fu.promptResp = &upload.FetchedPrompt{
		StageID:               "22222222-3333-4444-5555-666666666666",
		StageType:             "implement",
		Prompt:                "implement",
		PromptHash:            "h",
		SupportsAmendmentPark: true,
	}
	withFakeUploader(t, fu)
	fp := &fakePusher{err: gitops.ErrBaseRebaseConflict}
	fpr := &fakePROpener{}
	withFakeGitOps(t, fp, fpr)

	var stderr strings.Builder
	got := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555",
		"--backend-url", "https://api.fishhawk.test",
		"--workflow", "feature_change", "--stage", "implement",
		"--stage-id", "22222222-3333-4444-5555-666666666666",
		"--fetch-prompt", "--upload-trace",
	}, &stderr)
	if got != exitFailure {
		t.Errorf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if fi.callIdx != 2 {
		t.Errorf("Invoke calls = %d, want 2 (agent pass + exactly one re-land re-invoke)", fi.callIdx)
	}
	if fp.calls != 1 || fpr.gotArgs != nil {
		t.Errorf("CommitAndPush calls = %d, PR opened = %v; want 1 (the conflicting push only) and no PR", fp.calls, fpr.gotArgs != nil)
	}
	var failed []upload.ShipPullRequestArgs
	for _, c := range fu.gotPRCalls {
		if c.Outcome == upload.OutcomeAmendmentPark {
			t.Error("a re-invoke must never park")
		}
		if c.Outcome == "failed" {
			failed = append(failed, c)
		}
	}
	if len(failed) != 1 || failed[0].Category != "C" {
		t.Fatalf("failed reports = %+v, want exactly one category C", failed)
	}
}

// TestAmendmentParkEligible is test (38)'s eligibility table.
func TestAmendmentParkEligible(t *testing.T) {
	base := config{}
	cases := []struct {
		name         string
		mut          func(*config)
		stageType    string
		appliedFixup bool
		supports     bool
		want         bool
	}{
		{"standalone implement with capability", nil, "implement", false, true, true},
		{"plan stage", nil, "plan", false, true, false},
		{"no-pr", func(c *config) { c.noPR = true }, "implement", false, true, false},
		{"fix-up pass", func(c *config) { c.fixup = true }, "implement", false, true, false},
		{"decomposition child", func(c *config) { c.decomposedFromRunID = "x" }, "implement", false, true, false},
		{"applied fix-up", nil, "implement", true, true, false},
		{"capability absent", nil, "implement", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			if tc.mut != nil {
				tc.mut(&c)
			}
			if got := amendmentParkEligible(c, tc.stageType, tc.appliedFixup, tc.supports); got != tc.want {
				t.Errorf("amendmentParkEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestParkForPendingAmendment_OutcomeMapping is test (38)'s outcome table.
func TestParkForPendingAmendment_OutcomeMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want amendmentParkOutcome
	}{
		{"parked", nil, amendParkParked},
		{"not pending", fmt.Errorf("%w: x", upload.ErrAmendmentParkNotPending), amendParkNotPending},
		{"lost", errors.New(`upload: ship pull-request: 409: {"error":"amendment_park_lost"}`), amendParkLost},
		{"ineligible", errors.New(`upload: ship pull-request: 409: {"error":"amendment_park_ineligible"}`), amendParkRefused},
		{"400", fmt.Errorf("%w: bad", upload.ErrPullRequestInvalid), amendParkRefused},
		{"401", fmt.Errorf("%w: sig", upload.ErrSignatureRejected), amendParkRefused},
		{"404", upload.ErrNotFound, amendParkRefused},
		{"5xx exhausted", errors.New(`upload: ship pull-request: context deadline exceeded: last error: upload: ship pull-request: 503: x`), amendParkIndeterminate},
		{"transport", errors.New("upload: ship pull-request: dial tcp: refused"), amendParkIndeterminate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fu := newFakeUploader(t)
			fu.prErr = tc.err
			var sink strings.Builder
			got, _ := parkForPendingAmendment(context.Background(), fu, config{runID: verifyFixRunID, stageID: verifyFixStageID},
				&upload.IssuedKey{}, amendParkPending(), amendmentParkPin{}, &sink)
			if got != tc.want {
				t.Errorf("outcome = %v, want %v", got, tc.want)
			}
			if fu.gotPRArgs == nil || fu.gotPRArgs.Outcome != upload.OutcomeAmendmentPark {
				t.Fatalf("report = %+v, want outcome amendment_park", fu.gotPRArgs)
			}
		})
	}
}
