package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// autodrive_e2e_acceptance_test.go is the #5298 cross-boundary proof that the
// host dispatcher dispatches a feature_change acceptance stage, and holds it
// for the implement review ROUND first. It reuses the E88.4 harness
// (autodrive_e2e_test.go) against pgtest Postgres, so every piece below is
// real except the spawn seam:
//
//   - the server's GET /v0/runs/{run_id}/stages, whose implement row carries
//     review_agents_configured from the run's workflow spec;
//   - the host-dispatcher tick loop under a host-dispatcher/<host> token,
//     reading the round through GET /v0/runs/{run_id}/audit (the route the
//     hostdispatcher allowlist admits);
//   - the loop's own status.json (run_refusals), written by the real tick;
//   - the campaign-status overlay, reading that status.json through
//     FISHHAWK_HOST_DISPATCH_STATE_DIR and, before the dispatcher has refused
//     anything, the round itself (the pre-tick check).
//
// The implement emulation writes implement_review_started (configured_agents
// 2) on the implement stage BEFORE the stage succeeds and Advance runs, the
// production trace-time order, or writes no started row at all for the
// expected-but-not-recorded window. The decomposed-parent specifics of that
// window are pinned by the host_dispatcher and drive_run unit tests; this leg
// covers the same window through the same predicate.

// adE2EAcceptanceSpecYAML is the acceptance-leg workflow: the plan-leg plan
// gate, an implement stage declaring TWO agent reviewers, then acceptance
// ahead of a human review gate (the feature_change order).
const adE2EAcceptanceSpecYAML = `version: "2"
workflows:
  feature_change:
    autonomy: high
    actions:
      approve:
        mode: auto
        when: clean_dual_approval
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
            - provider: codex
          human: 1
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvals:
              count: 1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        reviewers:
          agents:
            - provider: anthropic
            - provider: codex
        inputs:
          - artifact: plan
            from_stage: plan
        produces:
          - artifact: pull_request
      - id: acceptance
        type: acceptance
        executor:
          agent: claude-code
        inputs:
          - artifact: plan
            from_stage: plan
          - artifact: pull_request
            from_stage: implement
        produces:
          - artifact: acceptance
      - id: review
        type: review
        executor:
          human: true
        inputs:
          - artifact: pull_request
            from_stage: implement
        gates:
          - type: approval
            approvals:
              count: 1
`

// adE2EAcceptanceConfiguredAgents is the implement agent reviewer count the
// spec above declares, and the configured_agents the started row carries.
const adE2EAcceptanceConfiguredAgents = 2

// adE2EAcceptancePlanJSON is the acceptance-leg plan: ONE drivable criterion
// (no skip_expected), so no acceptance short-circuit settles the stage and the
// dispatcher must spawn it. adE2EAcceptanceSpecYAML declares no target host,
// so the target check passes without a probe; the provisioning legs add one
// (adE2EAcceptanceTargetSpecYAML), which turns the admission into needs_target.
func adE2EAcceptancePlanJSON(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"plan_version": "standard_v1",
		"summary":      "dispatch acceptance after the implement review round",
		"verification": map[string]any{
			"test_strategy": "integration",
			"rollback_plan": "revert the PR",
			"acceptance_criteria": []map[string]any{
				{"id": "acceptance-dispatched", "statement": "the host dispatcher spawns the acceptance stage", "source": "inferred", "rationale": "driven by the acceptance runner"},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal acceptance plan: %v", err)
	}
	return b
}

// emulateImplementReviewRound is an implement runner's end state with the
// implement review round's started row: when started is set,
// implement_review_started (configured_agents 2) is appended on the implement
// stage before it succeeds and Advance runs.
func (h *adE2EHarness) emulateImplementReviewRound(started bool) func(runID, stageID uuid.UUID) {
	return func(runID, stageID uuid.UUID) {
		h.ensureRunRunning(runID)
		h.transitionStage(stageID, runpkg.StageStateRunning)
		if _, err := h.runs.SetRunPullRequestURL(h.ctx, runID, adE2EPRURL); err != nil {
			h.t.Errorf("set PR url: %v", err)
		}
		if started {
			h.appendImplementReviewStarted(runID, stageID)
		}
		h.transitionStage(stageID, runpkg.StageStateSucceeded)
		if _, err := h.orch.Advance(h.ctx, runID); err != nil {
			h.t.Errorf("advance after implement: %v", err)
		}
	}
}

func (h *adE2EHarness) appendImplementReviewStarted(runID, implID uuid.UUID) {
	h.t.Helper()
	sid := implID
	h.appendRunAudit(runID, &sid, "implement_review_started", planreview.ReviewStartedPayload{
		ConfiguredAgents: adE2EAcceptanceConfiguredAgents, Authority: planreview.AuthorityAdvisory,
	})
}

// appendImplementVerdict appends one implement_reviewed row on the implement
// stage and returns it (its sequence anchors a concern row).
func (h *adE2EHarness) appendImplementVerdict(runID, implID uuid.UUID, verdict planreview.Verdict, concerns []planreview.Concern) *audit.Entry {
	h.t.Helper()
	raw, err := json.Marshal(planreview.PlanReviewedPayload{
		ReviewerKind: "agent", Authority: planreview.AuthorityAdvisory, Verdict: verdict, Concerns: concerns,
	})
	if err != nil {
		h.t.Fatalf("marshal implement_reviewed: %v", err)
	}
	sid := implID
	e, err := h.audit.AppendChained(h.ctx, audit.ChainAppendParams{
		RunID: runID, StageID: &sid, Timestamp: time.Now().UTC(), Category: "implement_reviewed", Payload: raw,
	})
	if err != nil {
		h.t.Fatalf("append implement_reviewed: %v", err)
	}
	return e
}

// settleImplementRound lands both configured verdicts. With withConcern, the
// first is approve_with_concerns and its concern is persisted as an OPEN
// concern row, the way the server ingests a verdict.
func (h *adE2EHarness) settleImplementRound(runID, implID uuid.UUID, withConcern bool) {
	h.t.Helper()
	if !withConcern {
		h.appendImplementVerdict(runID, implID, planreview.VerdictApprove, nil)
		h.appendImplementVerdict(runID, implID, planreview.VerdictApprove, nil)
		return
	}
	c := planreview.Concern{Severity: planreview.SeverityMedium, Category: "correctness", Note: "an edge case is untested"}
	e := h.appendImplementVerdict(runID, implID, planreview.VerdictApproveWithConcerns, []planreview.Concern{c})
	if _, err := h.concerns.InsertRaised(h.ctx, concern.InsertRaisedParams{
		RunID: runID, StageID: implID, StageKind: concern.StageKindImplement,
		OriginReviewSequence: e.Sequence,
		Concerns:             []concern.RaisedConcern{{Severity: string(c.Severity), Category: c.Category, Note: c.Note}},
	}); err != nil {
		h.t.Fatalf("insert implement concern: %v", err)
	}
	h.appendImplementVerdict(runID, implID, planreview.VerdictApprove, nil)
	open, err := h.concerns.ListOpenByRun(h.ctx, runID)
	if err != nil {
		h.t.Fatalf("list open concerns: %v", err)
	}
	if len(open) != 1 {
		h.t.Fatalf("open concerns = %d, want 1 (the fixture's open implement concern)", len(open))
	}
}

// dispatcherStatus reads the loop's REAL status.json from its state dir.
func (h *adE2EHarness) dispatcherStatus() HostDispatcherStatus {
	h.t.Helper()
	st, err := ReadHostDispatcherStatus(h.loop.cfg.StateDir)
	if err != nil {
		h.t.Fatalf("read dispatcher status.json: %v", err)
	}
	return st
}

// requireRunRefusal asserts status.json holds run runID's refusal entry with
// code on stageID.
func (h *adE2EHarness) requireRunRefusal(runID, stageID uuid.UUID, code, when string) {
	h.t.Helper()
	ref, ok := h.dispatcherStatus().RunRefusals[runID.String()]
	if !ok || ref.Code != code || ref.StageID != stageID.String() {
		h.t.Fatalf("status.json run_refusals[%s] %s = %+v (present %v), want code %s on the acceptance stage %s",
			runID, when, ref, ok, code, stageID)
	}
}

// overlayStatus reads the campaign status through an overlay-enabled resolver
// (the operator's own stdio posture) pointed at the loop's state dir, and
// returns the item's awaiting block.
func (h *adE2EHarness) overlayStatus() *campaignItemAwaiting {
	h.t.Helper()
	r := h.resolver(h.operatorBearer)
	r.localHostRungs = true
	stateDir := h.loop.cfg.StateDir
	r.getenv = func(k string) string {
		if k == hostDispatchStateDirEnv {
			return stateDir
		}
		return ""
	}
	_, out, err := r.getCampaignStatus(h.ctx, nil, GetCampaignStatusInput{CampaignID: h.campaign.ID.String()})
	if err != nil {
		h.t.Fatalf("get campaign status (overlay): %v", err)
	}
	for i := range out.Items {
		if out.Items[i].IssueRef == h.item.IssueRef {
			return out.Items[i].Awaiting
		}
	}
	h.t.Fatalf("campaign status has no item %s", h.item.IssueRef)
	return nil
}

// requireOverlayRoundHold asserts the overlay reads the acceptance item as
// system/in_flight (the implement review round holds it).
func (h *adE2EHarness) requireOverlayRoundHold(accID uuid.UUID, when string) {
	h.t.Helper()
	blk := h.overlayStatus()
	if blk == nil || blk.Kind != hostDispatchAwaitKindSystem || blk.Reason != hostDispatchReasonInFlight ||
		blk.StageType != "acceptance" || blk.StageID != accID.String() {
		h.t.Fatalf("overlay awaiting %s = %+v, want system/in_flight on the acceptance stage %s", when, blk, accID)
	}
}

// derivedStatus reads GET /v0/runs/{run_id}'s derived_status from the real
// server.
func (h *adE2EHarness) derivedStatus(runID uuid.UUID) string {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.ts.URL+"/v0/runs/"+runID.String(), nil)
	if err != nil {
		h.t.Fatalf("build run read: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.operatorBearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("get run: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("GET /v0/runs/%s = %d %s", runID, resp.StatusCode, body)
	}
	var v struct {
		DerivedStatus string `json:"derived_status"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		h.t.Fatalf("decode run: %v", err)
	}
	return v.DerivedStatus
}

// requireNoAcceptanceSpawn asserts the dispatcher has spawned only plan and
// implement.
func (h *adE2EHarness) requireNoAcceptanceSpawn(when string) {
	h.t.Helper()
	if got := spawnTypes(h.spawner.recorded()); strings.Join(got, ",") != "plan,implement" {
		h.t.Fatalf("spawns %s = %v, want [plan implement] (acceptance held for the implement review round)", when, got)
	}
}

// requireAcceptanceSpawned asserts the acceptance spawn, the absence of any
// injected preview env entry, the cleared refusal entry and the dispatcher's run_auto_driven act.
func (h *adE2EHarness) requireAcceptanceSpawned(runID, accID uuid.UUID) {
	h.t.Helper()
	spawns := h.spawner.recorded()
	if got := spawnTypes(spawns); strings.Join(got, ",") != "plan,implement,acceptance" {
		h.t.Fatalf("spawns after the round settled = %v, want [plan implement acceptance]", got)
	}
	acc := spawns[len(spawns)-1]
	if acc.StageID != accID.String() {
		h.t.Fatalf("acceptance spawn stage = %s, want %s", acc.StageID, accID)
	}
	// #4659: nothing is injected any more. The dispatcher's environ is
	// PATH only, so any FISHHAWK_ACCEPTANCE_PREVIEW_* entry would be an
	// injected built-in default.
	for _, kv := range acc.Env {
		if strings.HasPrefix(kv, "FISHHAWK_ACCEPTANCE_PREVIEW_") {
			h.t.Fatalf("acceptance spawn env carries %q, want no injected preview entry (env %v)", kv, acc.Env)
		}
	}
	if ref, ok := h.dispatcherStatus().RunRefusals[runID.String()]; ok {
		h.t.Fatalf("status.json run_refusals[%s] = %+v after the acceptance spawn, want the entry cleared", runID, ref)
	}
	found := false
	for _, e := range h.auditRows(runID, server.CategoryRunAutoDriven) {
		var p struct {
			Stage  string `json:"stage"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			h.t.Fatalf("decode run_auto_driven: %v", err)
		}
		if p.Stage == "acceptance" && p.Source == hostdispatcher.SourceTag {
			found = true
		}
	}
	if !found {
		h.t.Fatalf("no run_auto_driven row with stage acceptance and source %s", hostdispatcher.SourceTag)
	}
}

// startAcceptanceLeg drives the item to the acceptance stage: the plan gate,
// the human approval, and one round whose implement spawn advances the run.
// It returns the run, implement and acceptance stage ids.
func (h *adE2EHarness) startAcceptanceLeg(started bool) (uuid.UUID, uuid.UUID, uuid.UUID) {
	h.t.Helper()
	h.planJSON = adE2EAcceptancePlanJSON(h.t)
	h.spawner.emulate["implement"] = h.emulateImplementReviewRound(started)
	runID, planID := h.driveToPlanGate()
	if code, ec := h.postApproval(h.operatorBearer, planID); code >= 300 {
		h.t.Fatalf("human plan approval = %d %s, want 2xx", code, ec)
	}
	h.tickBoth(1)

	impl := h.stageOf(runID, runpkg.StageTypeImplement)
	acc := h.stageOf(runID, runpkg.StageTypeAcceptance)
	rev := h.stageOf(runID, runpkg.StageTypeReview)
	if impl.State != runpkg.StageStateSucceeded || acc.State != runpkg.StageStateAwaitingHostDispatch || rev.State != runpkg.StageStatePending {
		h.t.Fatalf("stages after implement = implement %s, acceptance %s, review %s; want succeeded, awaiting_host_dispatch, pending (spawns %v)",
			impl.State, acc.State, rev.State, spawnTypes(h.spawner.recorded()))
	}
	// The pre-#5298 dispatcher could dispatch acceptance only from a
	// derived acceptance_pending, which needs a parked review; this run
	// never has one, so the dispatch below cannot come from that path.
	if ds := h.derivedStatus(runID); ds == derivedAcceptancePending {
		h.t.Fatalf("derived_status = %q, want anything but %s (feature_change parks no review before acceptance)", ds, derivedAcceptancePending)
	}
	h.requireNoAcceptanceSpawn("after implement")
	return runID, impl.ID, acc.ID
}

// TestAutoDriveE2E_AcceptanceDispatchedAfterImplementReview is #5298's
// cross-boundary leg: acceptance is held while the implement review round is
// in flight or expected but unrecorded, the hold reaches status.json and the
// overlay, and the next tick after the round settles spawns acceptance with
// no injected preview env, with and without an open implement concern.
func TestAutoDriveE2E_AcceptanceDispatchedAfterImplementReview(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withConcern bool
	}{
		{name: "no_open_concerns"},
		{name: "open_implement_concerns", withConcern: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAdE2EHarness(t, adE2EAcceptanceSpecYAML)
			runID, implID, accID := h.startAcceptanceLeg(true)

			for range adE2ETicks {
				h.dispatcherTick()
			}
			h.requireNoAcceptanceSpawn("while the round is in flight")
			h.requireRunRefusal(runID, accID, hdRefuseImplementReviewInFlight, "while the round is in flight")
			h.requireOverlayRoundHold(accID, "while the round is in flight")

			h.settleImplementRound(runID, implID, tc.withConcern)
			h.dispatcherTick()
			h.requireAcceptanceSpawned(runID, accID)
		})
	}

	t.Run("round_not_started_then_settles", func(t *testing.T) {
		h := newAdE2EHarness(t, adE2EAcceptanceSpecYAML)
		runID, implID, accID := h.startAcceptanceLeg(false)

		// The real server's stage read carries the workflow-declared implement
		// reviewer count, read under the dispatcher's own token.
		stages, err := h.resolver(h.dispatcherBearer).api.ListRunStages(h.ctx, runID)
		if err != nil {
			t.Fatalf("list stages (dispatcher token): %v", err)
		}
		impl := stageByType(stages, "implement")
		if impl == nil {
			t.Fatal("the stage read has no implement row")
		}
		if impl.ReviewAgentsConfigured == nil || *impl.ReviewAgentsConfigured != adE2EAcceptanceConfiguredAgents {
			got := "absent"
			if impl.ReviewAgentsConfigured != nil {
				got = strconv.Itoa(*impl.ReviewAgentsConfigured)
			}
			t.Fatalf("implement stage review_agents_configured = %s, want %d (the workflow-declared implement agent reviewers)", got, adE2EAcceptanceConfiguredAgents)
		}
		if n := len(h.auditRows(runID, "implement_review_started")); n != 0 {
			t.Fatalf("implement_review_started rows = %d, want 0 (no round recorded yet)", n)
		}

		// Pre-tick: the dispatcher has not evaluated acceptance yet (no
		// run_refusals entry), and the overlay already reads the hold from
		// the round itself.
		if ref, ok := h.dispatcherStatus().RunRefusals[runID.String()]; ok {
			t.Fatalf("status.json run_refusals[%s] = %+v before acceptance was evaluated, want none", runID, ref)
		}
		h.requireOverlayRoundHold(accID, "before the dispatcher's first acceptance tick")

		h.dispatcherTick()
		h.requireNoAcceptanceSpawn("with no round recorded")
		h.requireRunRefusal(runID, accID, hdRefuseImplementReviewNotStarted, "with no round recorded")
		h.requireOverlayRoundHold(accID, "with no round recorded")

		h.appendImplementReviewStarted(runID, implID)
		h.dispatcherTick()
		h.requireNoAcceptanceSpawn("once the round started")
		h.requireRunRefusal(runID, accID, hdRefuseImplementReviewInFlight, "once the round started")

		h.settleImplementRound(runID, implID, false)
		h.dispatcherTick()
		h.requireAcceptanceSpawned(runID, accID)
	})
}

// adE2EAcceptanceHeadSHA is the merge-candidate head the provisioning legs
// seed on the reported-head ledger; adE2EAcceptanceWrongSHA is a build the
// declared leg's target serves instead.
const (
	adE2EAcceptanceHeadSHA  = "abc1234def567890abc1234def567890abc12345"
	adE2EAcceptanceWrongSHA = "9f2c1ab000000000000000000000000000000000"
)

// adE2EAcceptanceTargetSpecYAML is adE2EAcceptanceSpecYAML with the acceptance
// stage declaring an egress target host and, when provisioner is non-empty,
// `target: {provisioner: <provisioner>}` (#4659 / #3796). With the live
// criterion of adE2EAcceptancePlanJSON the admission then reports needs_target.
func adE2EAcceptanceTargetSpecYAML(t *testing.T, host, provisioner string) string {
	t.Helper()
	const anchor = "      - id: acceptance\n        type: acceptance\n"
	if strings.Count(adE2EAcceptanceSpecYAML, anchor) != 1 {
		t.Fatal("fixture precondition: the acceptance stage anchor is not unique in adE2EAcceptanceSpecYAML")
	}
	block := "        egress:\n          target_hosts: [\"" + host + "\"]\n"
	if provisioner != "" {
		block += "        target:\n          provisioner: " + provisioner + "\n"
	}
	return strings.Replace(adE2EAcceptanceSpecYAML, anchor, anchor+block, 1)
}

// seedAcceptanceHead appends the reported-head ledger row the admission
// resolves expected_head_sha from (a PR-open push of adE2EAcceptanceHeadSHA).
func (h *adE2EHarness) seedAcceptanceHead(runID uuid.UUID) {
	h.t.Helper()
	h.appendRunAudit(runID, nil, "pull_request_opened", map[string]any{"head_sha": adE2EAcceptanceHeadSHA})
}

// requireStageReadProvisioner asserts the REAL server's stage read, under the
// dispatcher's own token and decoded through the client mirror, carries the
// acceptance row's declared provisioner (want "" for an undeclared stage).
func (h *adE2EHarness) requireStageReadProvisioner(runID uuid.UUID, want string) {
	h.t.Helper()
	stages, err := h.resolver(h.dispatcherBearer).api.ListRunStages(h.ctx, runID)
	if err != nil {
		h.t.Fatalf("list stages (dispatcher token): %v", err)
	}
	acc := stageByType(stages, "acceptance")
	if acc == nil {
		h.t.Fatal("the stage read has no acceptance row")
	}
	if acc.AcceptanceProvisioner != want {
		h.t.Fatalf("acceptance stage acceptance_provisioner = %q, want %q", acc.AcceptanceProvisioner, want)
	}
}

// TestAutoDriveE2E_AcceptanceProvisioning is the #4659 / #3796 cross-boundary
// pair: spec -> real GET /v0/runs/{id}/stages -> client mirror -> host
// dispatcher tick -> admission (needs_target from the declared egress host and
// the seeded reported head) -> provisioning gate -> status.json or spawn.
//
//   - undeclared: no target.provisioner and no legacy variable on the
//     dispatcher refuses preview_unconfigured into status.json run_refusals,
//     with no probe, act or spawn. The target serves the EXPECTED sha, so were
//     the refusal absent the probe would verify and acceptance would spawn.
//   - declared: `target: {provisioner: dev_preview}` registered on the
//     dispatcher host spawns WITHOUT a probe, inheriting the registry entry
//     (nothing injected). The target serves a WRONG sha, so were the
//     declaration lost anywhere on the path the stage would resolve
//     unconfigured and refuse instead.
func TestAutoDriveE2E_AcceptanceProvisioning(t *testing.T) {
	t.Run("undeclared_refuses_preview_unconfigured", func(t *testing.T) {
		host, hits := countingHealthz(t, adE2EAcceptanceHeadSHA)
		h := newAdE2EHarness(t, adE2EAcceptanceTargetSpecYAML(t, host, ""))
		runID, implID, accID := h.startAcceptanceLeg(true)
		h.requireStageReadProvisioner(runID, "")
		h.settleImplementRound(runID, implID, false)
		h.seedAcceptanceHead(runID)

		h.dispatcherTick()
		h.requireNoAcceptanceSpawn("with no provisioning declared or registered")
		h.requireRunRefusal(runID, accID, hdRefusePreviewUnconfigured, "with no provisioning declared or registered")
		if n := atomic.LoadInt64(hits); n != 0 {
			t.Errorf("target probe requests = %d, want 0 (preview_unconfigured refuses before any probe)", n)
		}
		for _, e := range h.auditRows(runID, server.CategoryRunAutoDriven) {
			var p struct {
				Stage string `json:"stage"`
			}
			if err := json.Unmarshal(e.Payload, &p); err == nil && p.Stage == "acceptance" {
				t.Errorf("run_auto_driven acceptance act recorded on a preview_unconfigured refusal: %s", e.Payload)
			}
		}
	})

	t.Run("declared_registered_spawns_without_probe", func(t *testing.T) {
		host, hits := countingHealthz(t, adE2EAcceptanceWrongSHA)
		h := newAdE2EHarness(t, adE2EAcceptanceTargetSpecYAML(t, host, "dev_preview"))
		const regVar = "FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD"
		const regEntry = regVar + "=SENTINEL-provision-up"
		// The dispatcher host registers the name: its resolver reads the
		// variable, and the spawned runner inherits it from the same environ.
		h.loop.core.r.getenv = func(k string) string {
			if k == regVar {
				return "SENTINEL-provision-up"
			}
			return ""
		}
		h.loop.core.environ = func() []string { return []string{"PATH=/usr/bin", regEntry} }

		runID, implID, accID := h.startAcceptanceLeg(true)
		h.requireStageReadProvisioner(runID, "dev_preview")
		h.settleImplementRound(runID, implID, false)
		h.seedAcceptanceHead(runID)

		h.dispatcherTick()
		h.requireAcceptanceSpawned(runID, accID)
		acc := h.spawner.recorded()[len(h.spawner.recorded())-1]
		inherited := false
		for _, kv := range acc.Env {
			if kv == regEntry {
				inherited = true
			}
		}
		if !inherited {
			t.Errorf("acceptance spawn env = %v, want the inherited %s registry entry", acc.Env, regVar)
		}
		if n := atomic.LoadInt64(hits); n != 0 {
			t.Errorf("target probe requests = %d, want 0 (a registered provisioner proceeds without a probe)", n)
		}
	})
}

// Start with the real pinned declaration and a matching checkout. Only the
// launch is emulated. The dispatcher token sees the stage through the API.
func hdSpecAcceptanceLeg(t *testing.T, entitled bool) (*adE2EHarness, uuid.UUID, uuid.UUID, *int64) {
	t.Helper()
	host, hits := countingHealthz(t, adE2EAcceptanceHeadSHA)
	yaml := adE2EAcceptanceTargetSpecYAML(t, host, "")
	yaml = strings.Replace(yaml, "        egress:", `        target:
          provision:
            argv: ["scripts/dev", "preview", "argv-canary"]
        egress:`, 1)
	h := newAdE2EHarnessWith(t, yaml, func(cfg *server.Config, pool *pgxpool.Pool) {
		if entitled {
			cfg.AcceptanceSpecProvisionerRepos = []string{adE2ERepo}
		}
		cfg.HostDispatcherHeartbeatRepo = dispatcherheartbeat.NewPostgresRepository(pool)
	})
	dir := specProvisionCheckout(t, adE2ERepo)
	h.workDir = filepath.Join(h.root, "local-checkout-canary")
	if err := os.Symlink(dir, h.workDir); err != nil {
		t.Fatal(err)
	}
	h.loop.core.r.allowedRoots = []string{dir}
	runID, implID, accID := h.startAcceptanceLeg(true)
	h.settleImplementRound(runID, implID, false)
	h.seedAcceptanceHead(runID)
	return h, runID, accID, hits
}

func TestAutoDriveE2E_SpecProvision(t *testing.T) {
	for _, tc := range []struct {
		name, verdict, supply, code string
	}{
		{"denied", "not_enabled", "1", "acceptance_provisioner_not_enabled"},
		{"off", "enabled", "0", "spec_provisioner_capability_missing"},
		{"both_missing", "not_enabled", "0", "spec_provisioner_capability_missing"},
		{"success", "enabled", "1", ""},
		{"connection_denied", "not_enabled", "1", "acceptance_provisioner_not_enabled"},
		{"connection_off", "enabled", "0", "spec_provisioner_capability_missing"},
		{"connection_success", "enabled", "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, runID, accID, hits := hdSpecAcceptanceLeg(t, tc.verdict == "enabled")
			core := h.loop.core
			wantEnv := []string{"PATH=/usr/bin", specProvisionersEnv + "=" + tc.supply}
			core.environ = func() []string {
				return append(wantEnv, "FISHHAWK_API_TOKEN="+h.dispatcherBearer, "ALIAS="+h.dispatcherBearer)
			}
			core.r.getenv = func(k string) string {
				if k == specProvisionersEnv && tc.supply == "1" {
					return "0"
				}
				return "1"
			}
			offline := strings.HasPrefix(tc.name, "connection_")
			attempts := 0
			if offline {
				failSpecAdmission(core.r, func() {
					attempts++
					if st := h.stageOf(runID, runpkg.StageTypeAcceptance); st.State != runpkg.StageStateAwaitingHostDispatch {
						t.Errorf("admission attempted in state %s", st.State)
					}
				})
			}
			h.dispatcherTick()
			if (offline && attempts != 1) || atomic.LoadInt64(hits) != 0 {
				t.Fatalf("failed admissions=%d target probes=%d", attempts, atomic.LoadInt64(hits))
			}
			stages, err := core.r.api.ListRunStages(h.ctx, runID)
			row := stageByType(stages, "acceptance")
			if err != nil || row == nil || row.ID != accID.String() || row.AcceptanceProvisionEntitlement != tc.verdict || row.AcceptanceProvisioner != "" {
				t.Fatalf("dispatcher stage read = %+v, %v, want %s", row, err, tc.verdict)
			}
			wantCount := 0
			wantState := runpkg.StageStateAwaitingHostDispatch
			if tc.code == "" {
				wantCount, wantState = 1, runpkg.StageStateDispatched
				h.requireAcceptanceSpawned(runID, accID)
				spawn := h.spawner.recorded()[2]
				dir, err := filepath.EvalSymlinks(h.workDir)
				if err != nil || spawn.RunID != runID.String() || argvValue(spawn.Argv, "--working-dir") != dir ||
					argvValue(spawn.Argv, "--stage-id") != accID.String() || !slices.Equal(spawn.Env, append(slices.Clone(wantEnv), stageExecutionEnv+"=1")) {
					t.Fatalf("wrong acceptance arguments or launch environment (checkout error %v)", err)
				}
			} else {
				h.requireNoAcceptanceSpawn(tc.name)
				h.requireRunRefusal(runID, accID, tc.code, tc.name)
			}
			acc := h.stageOf(runID, runpkg.StageTypeAcceptance)
			anchors := h.auditRows(runID, server.CategoryAcceptanceDispatched)
			if row.State != string(wantState) || acc.State != wantState || (acc.DispatchedAt != nil) != (wantCount == 1) ||
				len(anchors) != wantCount || (len(anchors) == 1 && (anchors[0].StageID == nil || *anchors[0].StageID != accID)) {
				t.Fatalf("stage=%s stored=%s dispatched_at=%v anchors=%d, want %s with %d markers", row.State, acc.State, acc.DispatchedAt, len(anchors), wantState, wantCount)
			}
			acts := 0
			for _, entry := range h.auditRows(runID, server.CategoryRunAutoDriven) {
				var act RecordAutoDriveAct
				if err := json.Unmarshal(entry.Payload, &act); err != nil {
					t.Fatal(err)
				}
				if act.Stage == "acceptance" {
					acts++
				}
			}
			if acts != wantCount {
				t.Fatalf("acceptance acts=%d want %d", acts, wantCount)
			}
		})
	}
}

// Compare the actual tick's refusal on both sides of heartbeat ingest. A
// plausible project path near the start catches even a clipped origin leak.
func TestSpecProvisionSafeSurfaces(t *testing.T) {
	const (
		mismatch = "acceptance_provisioner_checkout_mismatch"
		off      = "spec_provisioner_capability_missing"
	)
	for _, tc := range []struct{ name, origin string }{
		{"nested", "https://forge.invalid/engineering/orchard/pear.git"},
		{"long", "https://forge.invalid/engineering/orchard/" + strings.Repeat("long-segment", 50) + "/pear.git"},
		{"userinfo", "https://alice:password-canary@forge.invalid/engineering/orchard/pear.git"},
		{"control", "https://forge.invalid/engineering/orchard/%0acontrol-canary.git"},
		{"malformed", "file:///engineering/orchard/pear.git"},
		{"switch", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, runID, accID, hits := hdSpecAcceptanceLeg(t, true)
			code, repair, supply := mismatch, "working_dir", "1"
			if tc.origin != "" {
				realGit(t, h.workDir, "remote", "set-url", "origin", tc.origin)
			} else {
				code, repair, supply = off, "FISHHAWK_RUNNER_SPEC_PROVISIONERS=1", "observed-switch-canary"
			}
			h.loop.core.environ = func() []string {
				return []string{specProvisionersEnv + "=" + supply, acceptancePreviewCmdEnv + "=hook-canary"}
			}
			logs := &hdLockedLog{}
			h.loop.cfg.Log = logs
			deliveries, _, _ := hdStartPublisher(t, h.loop)
			h.dispatcherTick()
			// Starting the publisher can also flush the prior implement tick.
			// Wait for the POST that actually corresponds to this status file.
			tick := h.dispatcherStatus().LastTickAt
			var sent hdHeartbeatDelivery
			deadline := time.After(timescale.D(10 * time.Second))
			for !sent.hb.LastTickAt.Equal(tick) {
				select {
				case sent = <-deliveries:
					if sent.err != nil {
						t.Fatal(sent.err)
					}
				case <-deadline:
					t.Fatal("no heartbeat for the acceptance tick")
				}
			}
			h.requireNoAcceptanceSpawn(tc.name)
			h.requireRunRefusal(runID, accID, code, tc.name)
			detail := h.dispatcherStatus().RunRefusals[runID.String()].Detail
			if !strings.HasPrefix(detail, code+": ") || len(detail) > 300 || !strings.HasSuffix(detail, adE2ERepo) ||
				logs.count(detail) != 1 || atomic.LoadInt64(hits) != 0 {
				t.Fatalf("unexpected refusal %q, log matches=%d probes=%d", detail, logs.count(detail), atomic.LoadInt64(hits))
			}
			hdoContainsAll(t, "published repair", detail, "target.provision", repair)
			bad := []string{"engineering", "orchard", "pear.git", "long-segment", "alice", "password-canary", "control-canary",
				"forge.invalid", "local-checkout-canary", h.root, "observed-switch-canary", "hook-canary", "argv-canary",
				"127.0.0.1", adE2EAcceptanceHeadSHA, "could not read", "does not match", "unusable"}
			raw, err := os.ReadFile(filepath.Join(h.loop.cfg.StateDir, hostDispatchStatusFile))
			if err != nil {
				t.Fatal(err)
			}
			hdoContainsNone(t, "status.json", string(raw), bad...)
			for _, fragment := range bad {
				if logs.count(fragment) != 0 {
					t.Errorf("log leaked %q", fragment)
				}
			}
			// The local switch/variable scan belongs only in the status file.
			bad = append(bad, "acceptance_provisioning", "deprecated_variables", "runner_switch_on", acceptancePreviewCmdEnv)
			check := func(label string, value any) {
				t.Helper()
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				hdoContainsNone(t, label, string(data), bad...)
			}
			stored, ok, err := dispatcherheartbeat.NewPostgresRepository(h.pool).Get(h.ctx, "", adE2EHeartbeatHost)
			if err != nil || !ok {
				t.Fatalf("stored heartbeat present=%v err=%v", ok, err)
			}
			for label, hb := range map[string]hostdispatcher.Heartbeat{"sent": sent.hb, "stored": stored.Heartbeat} {
				check(label, hb)
				if len(hb.RunRefusals) != 1 {
					t.Fatalf("%s heartbeat refusals = %+v", label, hb.RunRefusals)
				}
				ref := hb.RunRefusals[0]
				if ref.RunID != runID.String() || ref.StageID != accID.String() || ref.Code != code || ref.Detail != detail || ref.Disposition != hostdispatcher.DispositionRefusing {
					t.Fatalf("%s refusal = %+v", label, ref)
				}
			}
			op := h.resolver(h.operatorBearer)
			op.localHostRungs = true
			op.getenv = envFuncFromMap(map[string]string{hostDispatchStateDirEnv: h.loop.cfg.StateDir})
			_, out, err := op.getRunStatus(h.ctx, nil, GetRunStatusInput{RunID: runID.String()})
			obs := out.HostDispatch
			if err != nil || obs == nil || obs.State != "refusing" || obs.RefusalCode != code || obs.RefusalDetail != detail || obs.RefusalStageID != accID.String() {
				t.Fatalf("get_run_status.host_dispatch = %+v, %v", obs, err)
			}
			check("get_run_status.host_dispatch", obs)
			runToken := h.mint("mcp:run:"+runID.String(), []string{"read:campaigns", "read:runs"})
			for _, bearer := range []string{h.operatorBearer, runToken} {
				rawBlock := h.hdSpecCampaignAwaiting(bearer, bad)
				reader := op
				if bearer == runToken {
					reader = h.resolver(runToken)
					reader.localHostRungs, reader.runBoundToken = true, true
				}
				_, result, err := reader.getCampaignStatus(h.ctx, nil, GetCampaignStatusInput{CampaignID: h.campaign.ID.String()})
				if err != nil || len(result.Items) != 1 {
					t.Fatalf("get_campaign_status items=%d err=%v", len(result.Items), err)
				}
				for label, block := range map[string]*campaignItemAwaiting{"REST": rawBlock, "MCP": result.Items[0].Awaiting} {
					if block == nil || block.StageID != accID.String() || block.HostDispatch != nil || block.NextStep != rawBlock.NextStep {
						t.Fatalf("%s (run-bound=%v) awaiting = %+v", label, bearer == runToken, block)
					}
					check(label, block)
					hdoContainsNone(t, "server next_step", block.NextStep, detail, adE2ERepo)
					// Run-bound callers see the stage without the heartbeat or local overlay.
					if bearer == runToken {
						if !block.DecisionWithheld || block.HostDispatcher != nil || block.Kind != "host_dispatcher" || block.Reason != "host_dispatch" {
							t.Fatalf("%s run-bound awaiting = %+v", label, block)
						}
						hdoContainsNone(t, label, block.NextStep, code, "target.provision", "host_dispatcher.refusal_detail")
						continue
					}
					if block.HostDispatcher == nil || block.Kind != "human" || block.Reason != "host_dispatch_refused" ||
						block.HostDispatcher.State != "refusing" || block.HostDispatcher.RefusalCode != code || block.HostDispatcher.RefusalDetail != detail {
						t.Fatalf("%s operator awaiting = %+v", label, block)
					}
					hdoContainsAll(t, "server next_step", block.NextStep, "target.provision", "host_dispatcher.refusal_detail", "same refusal")
				}
			}
		})
	}
}

func (h *adE2EHarness) hdSpecCampaignAwaiting(bearer string, bad []string) *campaignItemAwaiting {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.ts.URL+"/v0/campaigns/"+h.campaign.ID.String()+"/status", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	// The campaign itself advertises its bound checkout. Permit that one
	// field, and scan all other bytes, including unknown response fields.
	binding := `"working_dir":` + strconv.Quote(filepath.Join(h.root, "checkout"))
	hdoContainsNone(h.t, "raw campaign status", strings.Replace(string(raw), binding, "", 1), bad...)
	var result CampaignStatus
	if err := json.Unmarshal(raw, &result); err != nil || resp.StatusCode != http.StatusOK ||
		len(result.Items) != 1 || result.Items[0].Awaiting == nil {
		h.t.Fatalf("raw campaign status %d, items=%d err=%v", resp.StatusCode, len(result.Items), err)
	}
	return result.Items[0].Awaiting
}
